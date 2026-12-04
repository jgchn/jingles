"""SQLite state on the PVC: plain sqlite3 in WAL mode, no ORM.

Conventions every caller relies on:
- Open one connection per thread with connect(); never share a connection across threads.
- Every write function commits before returning.
- Datetimes are stored as ISO-8601 UTC text and returned as aware UTC datetimes.
"""

import json
import secrets
import sqlite3
from collections.abc import Collection
from dataclasses import asdict, dataclass, fields, replace
from datetime import UTC, datetime
from enum import Enum
from functools import cache
from pathlib import Path
from typing import Any, Literal, get_type_hints

from jingles.types import (
    APPLIED_KINDS,
    AlertKind,
    Draft,
    DraftComment,
    DraftStatus,
    IssueSnapshot,
    Outcome,
    PRState,
    ReviewEvent,
    ReviewPayload,
    RunKind,
    RunRequest,
    RunResult,
    RunStatus,
    Trigger,
    item_url,
)

SCHEMA_VERSION = 8
_APPLIED = sorted(APPLIED_KINDS)  # fixed order for the SQL parameters

SCHEMA = """
CREATE TABLE IF NOT EXISTS prs (
    repo TEXT NOT NULL,
    number INTEGER NOT NULL,
    author TEXT NOT NULL,
    title TEXT NOT NULL,
    body TEXT NOT NULL DEFAULT '',
    url TEXT NOT NULL,
    state TEXT NOT NULL,                 -- types.PRState
    gh_state TEXT NOT NULL,              -- open | closed | merged
    is_draft INTEGER NOT NULL DEFAULT 0,
    head_sha TEXT NOT NULL,
    base_ref TEXT NOT NULL DEFAULT '',
    review_requested_ever INTEGER NOT NULL DEFAULT 0,
    requested_via TEXT,                  -- my login (direct) or "org/slug" of the team
    mergeable TEXT NOT NULL DEFAULT 'UNKNOWN',
    checks_state TEXT,                   -- success | failure | pending | awaiting_approval | NULL
    additions INTEGER NOT NULL DEFAULT 0,
    deletions INTEGER NOT NULL DEFAULT 0,
    changed_files INTEGER NOT NULL DEFAULT 0,
    last_snapshot_hash TEXT,
    last_activity_at TEXT NOT NULL,      -- last detected change (4.3); drives 48h dormancy
    round_count INTEGER NOT NULL DEFAULT 0,
    dirty INTEGER NOT NULL DEFAULT 0,    -- changed while a run was active; re-run on finish
    snoozed_until TEXT,
    review_held_since TEXT,              -- a review waits for green CI on the head (4.3)
    created_at TEXT NOT NULL,            -- GitHub created_at
    first_seen_at TEXT NOT NULL,
    PRIMARY KEY (repo, number)
);

CREATE TABLE IF NOT EXISTS runs (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    repo TEXT NOT NULL,
    number INTEGER NOT NULL,
    kind TEXT NOT NULL,                  -- reviewer | fixer
    trigger TEXT NOT NULL,               -- types.Trigger
    model TEXT NOT NULL,                 -- after litellm alias translation
    posting TEXT NOT NULL,               -- manual | auto
    head_sha TEXT NOT NULL,
    config_sha TEXT,                     -- agent config commit pinned at creation (claude_config)
    status TEXT NOT NULL,                -- queued | running | succeeded | failed
    outcome TEXT,                        -- types.Outcome from the VERDICT/STATUS line
    result_line TEXT,
    detail TEXT,
    cost_usd REAL,
    run_token TEXT NOT NULL UNIQUE,      -- authenticates sandbox-run calls from this run
    job_name TEXT,
    transcript_path TEXT,
    error TEXT,
    created_at TEXT NOT NULL,
    started_at TEXT,
    finished_at TEXT,
    fix_state TEXT,                      -- fixer: pending (to push and reply) | applied
    pushed_sha TEXT                      -- fixer: the commit the controller pushed
);
CREATE INDEX IF NOT EXISTS runs_by_pr ON runs (repo, number, id);
CREATE INDEX IF NOT EXISTS runs_by_status ON runs (status, id);

CREATE TABLE IF NOT EXISTS drafts (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    run_id INTEGER NOT NULL UNIQUE REFERENCES runs (id),
    repo TEXT NOT NULL,
    number INTEGER NOT NULL,
    commit_id TEXT NOT NULL,
    body TEXT NOT NULL,
    comments_json TEXT NOT NULL,         -- JSON list of DraftComment.to_dict()
    status TEXT NOT NULL,                -- types.DraftStatus
    created_at TEXT NOT NULL,
    posted_review_url TEXT,
    posted_at TEXT,
    review_id INTEGER,                   -- the GitHub review it became (manual: pending first)
    event TEXT NOT NULL DEFAULT 'COMMENT' -- COMMENT | APPROVE, once reviewing.py allowed it
);
CREATE INDEX IF NOT EXISTS drafts_by_status ON drafts (status, id);

CREATE TABLE IF NOT EXISTS finding_feedback (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    repo TEXT NOT NULL,
    number INTEGER NOT NULL,
    run_id INTEGER REFERENCES runs (id),
    draft_id INTEGER REFERENCES drafts (id),
    path TEXT,
    line INTEGER,
    finding TEXT NOT NULL,               -- the comment body the signal is about
    signal TEXT NOT NULL,                -- good | bad | edited
    source TEXT NOT NULL,                -- pending_review | github_reaction | thread
    created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS issues (
    repo TEXT NOT NULL,
    number INTEGER NOT NULL,
    title TEXT NOT NULL,
    body TEXT NOT NULL DEFAULT '',
    author TEXT NOT NULL,
    url TEXT NOT NULL,
    state TEXT NOT NULL,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    first_seen_at TEXT NOT NULL,
    PRIMARY KEY (repo, number)
);

CREATE TABLE IF NOT EXISTS summaries (
    key TEXT PRIMARY KEY,                -- see chime.summaries for the key format
    text TEXT NOT NULL,
    model TEXT NOT NULL,
    created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS kv (
    key TEXT PRIMARY KEY,
    value TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS assignments (   -- the assigner's decisions (DESIGN.md 4.7)
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    repo TEXT NOT NULL,
    number INTEGER NOT NULL,
    head_sha TEXT NOT NULL,
    decision TEXT NOT NULL,              -- assign | skip | error
    decided_by TEXT NOT NULL,            -- rule | llm
    reason TEXT NOT NULL,
    evidence_json TEXT NOT NULL,
    config_sha TEXT,                     -- agent config whose pr-assigner.md the model read
    decided_at TEXT NOT NULL,
    requested_at TEXT                    -- when my review was requested on GitHub
);
CREATE INDEX IF NOT EXISTS assignments_by_pr ON assignments (repo, number, id);

CREATE TABLE IF NOT EXISTS ci_approvals (  -- the CI approver's decisions (DESIGN.md 4.8)
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    repo TEXT NOT NULL,
    number INTEGER NOT NULL,
    head_sha TEXT NOT NULL,
    author TEXT NOT NULL,
    run_ids_json TEXT NOT NULL,          -- the held runs the decision is about
    decision TEXT NOT NULL,              -- approve | escalate | error
    decided_by TEXT NOT NULL,            -- rule | llm | me
    reason TEXT NOT NULL,
    concerns_json TEXT NOT NULL DEFAULT '[]',
    evidence_json TEXT NOT NULL,
    config_sha TEXT,                     -- agent config whose pr-ci-approver.md the model read
    decided_at TEXT NOT NULL,
    approved_at TEXT,                    -- when the head's held runs were approved
    approved_by TEXT                     -- auto | me (through Jingles) | other (on GitHub)
);
CREATE INDEX IF NOT EXISTS ci_approvals_by_pr ON ci_approvals (repo, number, id);

CREATE TABLE IF NOT EXISTS commit_emails (  -- commit author email -> GitHub login
    email TEXT PRIMARY KEY,              -- lowercased
    login TEXT NOT NULL                  -- '' when GitHub links the email to no account
);

CREATE TABLE IF NOT EXISTS watched_issues (  -- the issue agents' view of an issue (DESIGN.md 4.9)
    repo TEXT NOT NULL,
    number INTEGER NOT NULL,
    state TEXT NOT NULL,                 -- open | closed
    updated_at TEXT NOT NULL,            -- GitHub's updated_at when last looked at
    seen_at TEXT NOT NULL,               -- comments and events up to here were handled
    events_at TEXT NOT NULL,             -- the watcher counted reopens up to here
    body_hash TEXT NOT NULL DEFAULT '',  -- of the title and body the last run read
    assignees_json TEXT NOT NULL DEFAULT '[]',
    watch_paths_json TEXT NOT NULL DEFAULT '[]',
    closed_by_jingles INTEGER NOT NULL DEFAULT 0,
    human_reopens INTEGER NOT NULL DEFAULT 0,
    jingles_reopened_at TEXT,            -- tells Jingles' own reopen event from a person's
    implemented_at TEXT,                 -- the assigned event the implementer last ran for
    question_at TEXT,                    -- the implementer's open question, awaiting an answer
    pr_url TEXT,                         -- the implementer's draft PR
    first_seen_at TEXT NOT NULL,
    PRIMARY KEY (repo, number)
);

CREATE TABLE IF NOT EXISTS issue_asks (  -- "can I assign this to you?" (DESIGN.md 4.9)
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    repo TEXT NOT NULL,
    number INTEGER NOT NULL,
    login TEXT NOT NULL,
    comment_id INTEGER NOT NULL,         -- the ask; their reaction on it is consent
    run_id INTEGER,
    asked_at TEXT NOT NULL,
    outcome TEXT NOT NULL DEFAULT 'open', -- open | accepted | declined | lapsed | unassignable
    decided_at TEXT
);
CREATE INDEX IF NOT EXISTS issue_asks_by_issue ON issue_asks (repo, number, id);

CREATE TABLE IF NOT EXISTS issue_actions (  -- what Jingles did on issues, for the digest
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    repo TEXT NOT NULL,
    number INTEGER NOT NULL,
    run_id INTEGER,
    action TEXT NOT NULL,                -- comment | close | reopen | ask | assign | question | pr
    summary TEXT NOT NULL,
    url TEXT NOT NULL,
    created_at TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS issue_actions_by_time ON issue_actions (created_at);

CREATE TABLE IF NOT EXISTS team_memberships (
    team TEXT PRIMARY KEY,               -- "org/slug"
    refreshed_at TEXT NOT NULL
);
"""

# kv keys
KV_PAUSED = "paused"  # "1" while /pr pause is in effect
KV_LAST_DIGEST_AT = "last_scheduled_digest_at"  # only the scheduled digest advances it
KV_TEAMS_REFRESHED_AT = "teams_refreshed_at"
KV_COST_UNKNOWN_ALERTED_ON = "cost_unknown_alerted_on"  # local date of the last alert
KV_CONTROL_LAST_COMMENT = "control_last_comment_id"  # last control issue comment handled


def issues_cursor_kv_key(repo: str) -> str:
    """kv key holding when the issue watcher last listed the repo's issues."""
    return f"issues_cursor:{repo}"


def ping_kv_key(event: str, repo: str, number: int) -> str:
    """kv key holding the head sha a ready/blocked/rejected ping was last sent for."""
    return f"ping:{event}:{repo}#{number}"


def eyes_kv_key(repo: str, number: int) -> str:
    """kv key holding when the last comment Jingles reacted eyes to was written."""
    return f"eyes:{repo}#{number}"


def alert_kv_key(kind: AlertKind) -> str:
    """kv key holding the last time an alert of this kind was sent (hourly rate limit)."""
    return f"alert:{kind}"


# --- records ---------------------------------------------------------------------


@dataclass(frozen=True)
class PRRecord:
    """One row of prs. Every open PR in a watched repo has a row (UNTRACKED if no agents)."""

    repo: str
    number: int
    author: str
    title: str
    url: str
    state: PRState
    gh_state: str
    head_sha: str
    last_activity_at: datetime
    created_at: datetime
    first_seen_at: datetime
    body: str = ""
    is_draft: bool = False
    base_ref: str = ""
    review_requested_ever: bool = False
    requested_via: str | None = None
    mergeable: str = "UNKNOWN"
    checks_state: str | None = None
    additions: int = 0
    deletions: int = 0
    changed_files: int = 0
    last_snapshot_hash: str | None = None
    round_count: int = 0
    dirty: bool = False
    snoozed_until: datetime | None = None
    review_held_since: datetime | None = None  # a review waits for green CI on the head


FixState = Literal["pending", "applied"]


@dataclass(frozen=True)
class RunRecord:
    """One row of runs."""

    id: int
    repo: str
    number: int
    kind: RunKind
    trigger: Trigger
    model: str
    posting: str
    head_sha: str
    status: RunStatus
    run_token: str
    created_at: datetime
    outcome: Outcome | None = None
    result_line: str | None = None
    detail: str | None = None
    cost_usd: float | None = None
    job_name: str | None = None
    transcript_path: str | None = None
    error: str | None = None
    started_at: datetime | None = None
    finished_at: datetime | None = None
    config_sha: str | None = None
    fix_state: FixState | None = None
    pushed_sha: str | None = None

    @property
    def pr_url(self) -> str:
        """The PR's page, or the issue's for issue runs."""
        return item_url(self.repo, self.number, self.kind)


Signal = Literal["good", "bad", "edited"]
# pending_review: I deleted (bad) or edited (edited) an agent comment before submitting.
FeedbackSource = Literal["pending_review", "github_reaction", "thread"]


@dataclass(frozen=True)
class FindingFeedback:
    """One row of finding_feedback (DESIGN.md 6.3)."""

    id: int
    repo: str
    number: int
    finding: str
    signal: Signal
    source: FeedbackSource
    created_at: datetime
    run_id: int | None = None
    draft_id: int | None = None
    path: str | None = None
    line: int | None = None


Decision = Literal["assign", "skip", "error"]


@dataclass(frozen=True)
class AssignmentRecord:
    """One row of assignments: the assigner's decision for one PR head."""

    id: int
    repo: str
    number: int
    head_sha: str
    decision: Decision
    decided_by: Literal["rule", "llm"]
    reason: str
    evidence_json: str
    decided_at: datetime
    config_sha: str | None = None
    requested_at: datetime | None = None


CIDecision = Literal["approve", "escalate", "error"]
CIDecidedBy = Literal["rule", "llm", "me"]
CIApprovedBy = Literal["auto", "me", "other"]


@dataclass(frozen=True)
class CIApprovalRecord:
    """One row of ci_approvals: the CI approver's decision for one PR head."""

    id: int
    repo: str
    number: int
    head_sha: str
    author: str
    run_ids_json: str
    decision: CIDecision
    decided_by: CIDecidedBy
    reason: str
    concerns_json: str
    evidence_json: str
    decided_at: datetime
    config_sha: str | None = None
    approved_at: datetime | None = None
    approved_by: CIApprovedBy | None = None

    @property
    def concerns(self) -> list[str]:
        return json.loads(self.concerns_json)


# --- row conversion --------------------------------------------------------------


def _iso(when: datetime) -> str:
    # Normalized UTC text so SQL string comparisons order correctly.
    if when.tzinfo is None:
        raise ValueError("naive datetime; use timezone-aware UTC")
    return when.astimezone(UTC).isoformat()


def _to_db(value: Any) -> Any:
    if isinstance(value, datetime):
        return _iso(value)
    if isinstance(value, Enum):
        return value.value
    if isinstance(value, bool):
        return int(value)
    return value


@cache
def _hints(cls: type) -> dict[str, Any]:
    return get_type_hints(cls)


def _convert(hint: Any, value: Any) -> Any:
    """Convert a column value to the field's annotated type (datetime, bool, or an Enum)."""
    if value is None:
        return None
    for t in getattr(hint, "__args__", None) or (hint,):
        if t is datetime:
            return datetime.fromisoformat(value)
        if t is bool:
            return bool(value)
        if isinstance(t, type) and issubclass(t, Enum):
            return t(value)
    return value


def _from_db(cls: type, row: sqlite3.Row) -> Any:
    hints = _hints(cls)
    return cls(**{f.name: _convert(hints[f.name], row[f.name]) for f in fields(cls)})


def _draft_from_row(row: sqlite3.Row) -> Draft:
    return Draft(
        id=row["id"],
        run_id=row["run_id"],
        repo=row["repo"],
        number=row["number"],
        commit_id=row["commit_id"],
        body=row["body"],
        comments=_comments_from_json(row["comments_json"]),
        status=DraftStatus(row["status"]),
        created_at=_convert(datetime, row["created_at"]),
        posted_review_url=row["posted_review_url"],
        posted_at=_convert(datetime, row["posted_at"]),
        review_id=row["review_id"],
        event=row["event"],
    )


def _comments_to_json(comments: tuple[DraftComment, ...] | list[DraftComment]) -> str:
    return json.dumps([c.to_dict() for c in comments])


def _comments_from_json(text: str) -> tuple[DraftComment, ...]:
    return tuple(DraftComment.from_dict(c) for c in json.loads(text))


# --- connection --------------------------------------------------------------------


def connect(path: str | Path) -> sqlite3.Connection:
    """Open (and create or migrate) the database. Use ":memory:" in tests."""
    conn = sqlite3.connect(path, timeout=30)
    conn.row_factory = sqlite3.Row
    conn.execute("PRAGMA journal_mode=WAL")
    conn.execute("PRAGMA foreign_keys=ON")
    conn.execute("PRAGMA busy_timeout=30000")
    with conn:
        conn.executescript(SCHEMA)
        columns = {r["name"] for r in conn.execute("PRAGMA table_info(runs)")}
        if "config_sha" not in columns:  # added in schema version 2
            conn.execute("ALTER TABLE runs ADD COLUMN config_sha TEXT")
        columns = {r["name"] for r in conn.execute("PRAGMA table_info(drafts)")}
        if "review_id" not in columns:  # added in schema version 3
            conn.execute("ALTER TABLE drafts ADD COLUMN review_id INTEGER")
        columns = {r["name"] for r in conn.execute("PRAGMA table_info(runs)")}
        for column in ("fix_state", "pushed_sha"):  # added in schema version 4
            if column not in columns:
                conn.execute(f"ALTER TABLE runs ADD COLUMN {column} TEXT")
        columns = {r["name"] for r in conn.execute("PRAGMA table_info(prs)")}
        if "review_held_since" not in columns:  # schema version 6: the green-CI gate
            conn.execute("ALTER TABLE prs ADD COLUMN review_held_since TEXT")
            conn.execute("ALTER TABLE drafts ADD COLUMN event TEXT NOT NULL DEFAULT 'COMMENT'")
            # WAITING_ON_CI is gone: such a review found nothing to fix but wasn't READY.
            conn.execute("UPDATE runs SET outcome='CONTINUE' WHERE outcome='WAITING_ON_CI'")
            conn.execute("DELETE FROM kv WHERE key LIKE 'ci_finished:%'")
        conn.execute(f"PRAGMA user_version={SCHEMA_VERSION}")
    return conn


# --- prs ---------------------------------------------------------------------------

_PR_COLUMNS = tuple(f.name for f in fields(PRRecord))


def get_pr(conn: sqlite3.Connection, repo: str, number: int) -> PRRecord | None:
    row = conn.execute("SELECT * FROM prs WHERE repo=? AND number=?", (repo, number)).fetchone()
    return _from_db(PRRecord, row) if row else None


def upsert_pr(conn: sqlite3.Connection, pr: PRRecord) -> None:
    """Insert or fully replace a PR row."""
    values = [_to_db(v) for v in asdict(pr).values()]
    marks = ",".join("?" * len(_PR_COLUMNS))
    with conn:
        conn.execute(
            f"INSERT OR REPLACE INTO prs ({','.join(_PR_COLUMNS)}) VALUES ({marks})", values
        )


def update_pr(conn: sqlite3.Connection, repo: str, number: int, /, **changes: Any) -> None:
    """Update some PRRecord fields, e.g. update_pr(conn, r, n, state=PRState.WAITING)."""
    bad = set(changes) - (set(_PR_COLUMNS) - {"repo", "number"})
    if bad:
        raise ValueError(f"cannot update prs columns {sorted(bad)}")
    sets = ",".join(f"{k}=?" for k in changes)
    args = [_to_db(v) for v in changes.values()] + [repo, number]
    with conn:
        cur = conn.execute(f"UPDATE prs SET {sets} WHERE repo=? AND number=?", args)
    if cur.rowcount != 1:
        raise KeyError(f"no PR {repo}#{number}")


def list_prs(
    conn: sqlite3.Connection,
    repo: str | None = None,
    states: list[PRState] | None = None,
    open_only: bool = False,
) -> list[PRRecord]:
    """PRs ordered by most recent activity first."""
    where, args = ["1=1"], []
    if repo:
        where.append("repo=?")
        args.append(repo)
    if states:
        where.append(f"state IN ({','.join('?' * len(states))})")
        args += [s.value for s in states]
    if open_only:
        where.append("gh_state='open'")
    sql = f"SELECT * FROM prs WHERE {' AND '.join(where)} ORDER BY last_activity_at DESC"
    return [_from_db(PRRecord, r) for r in conn.execute(sql, args)]


# --- runs --------------------------------------------------------------------------


def create_run(
    conn: sqlite3.Connection,
    req: RunRequest,
    model: str,
    now: datetime,
    config_sha: str | None = None,
) -> int:
    """Insert a queued run with a fresh random run_token; returns the run id."""
    with conn:
        cur = conn.execute(
            "INSERT INTO runs (repo, number, kind, trigger, model, posting, head_sha, status,"
            " run_token, created_at, config_sha) VALUES (?,?,?,?,?,?,?,?,?,?,?)",
            (
                req.repo,
                req.number,
                req.kind.value,
                req.trigger.value,
                model,
                req.posting,
                req.head_sha,
                RunStatus.QUEUED.value,
                secrets.token_urlsafe(32),
                _iso(now),
                config_sha,
            ),
        )
    return cur.lastrowid


def set_run_config_sha(conn: sqlite3.Connection, run_id: int, config_sha: str) -> None:
    """Pin a queued run's agent config version (see JobLauncher._pin_config)."""
    with conn:
        conn.execute("UPDATE runs SET config_sha=? WHERE id=?", (config_sha, run_id))


def set_run_trigger(conn: sqlite3.Connection, run_id: int, trigger: Trigger) -> None:
    """Re-label a queued run, e.g. promote a backfill run a later update joined."""
    with conn:
        conn.execute("UPDATE runs SET trigger=? WHERE id=?", (trigger.value, run_id))


def get_run(conn: sqlite3.Connection, run_id: int) -> RunRecord | None:
    row = conn.execute("SELECT * FROM runs WHERE id=?", (run_id,)).fetchone()
    return _from_db(RunRecord, row) if row else None


def get_run_by_token(conn: sqlite3.Connection, token: str) -> RunRecord | None:
    row = conn.execute("SELECT * FROM runs WHERE run_token=?", (token,)).fetchone()
    return _from_db(RunRecord, row) if row else None


def list_runs(
    conn: sqlite3.Connection,
    repo: str | None = None,
    number: int | None = None,
    statuses: list[RunStatus] | None = None,
    limit: int = 100,
    oldest_first: bool = False,
) -> list[RunRecord]:
    """Runs filtered by PR and/or status, newest first unless oldest_first (queue order)."""
    where, args = ["1=1"], []
    if repo:
        where.append("repo=?")
        args.append(repo)
    if number is not None:
        where.append("number=?")
        args.append(number)
    if statuses:
        where.append(f"status IN ({','.join('?' * len(statuses))})")
        args += [s.value for s in statuses]
    order = "ASC" if oldest_first else "DESC"
    sql = f"SELECT * FROM runs WHERE {' AND '.join(where)} ORDER BY id {order} LIMIT ?"
    return [_from_db(RunRecord, r) for r in conn.execute(sql, [*args, limit])]


def active_run(conn: sqlite3.Connection, repo: str, number: int) -> RunRecord | None:
    """The oldest queued or running run for a PR, if any."""
    runs = list_runs(conn, repo, number, [RunStatus.QUEUED, RunStatus.RUNNING], 1, True)
    return runs[0] if runs else None


def latest_review(conn: sqlite3.Connection, repo: str, number: int) -> RunRecord | None:
    """The PR's latest succeeded reviewer run, whether or not it posted a review."""
    row = conn.execute(
        "SELECT * FROM runs WHERE repo=? AND number=? AND kind=? AND status=?"
        " ORDER BY id DESC LIMIT 1",
        (repo, number, RunKind.REVIEWER.value, RunStatus.SUCCEEDED.value),
    ).fetchone()
    return _from_db(RunRecord, row) if row else None


def mark_run_started(conn: sqlite3.Connection, run_id: int, job_name: str, now: datetime) -> None:
    with conn:
        conn.execute(
            "UPDATE runs SET status=?, job_name=?, started_at=? WHERE id=?",
            (RunStatus.RUNNING.value, job_name, _iso(now), run_id),
        )


def finish_run(
    conn: sqlite3.Connection,
    result: RunResult,
    now: datetime,
    pr: tuple[str, int] | None = None,
) -> int | None:
    """Record a run's result: succeeded if result.ok, else failed. result.head_sha, when
    set, replaces the run's head_sha with the commit actually reviewed.

    With pr (repo, number) and a result.review with something to post, also saves it as
    a held draft in the same transaction (see create_draft) and returns the draft id; the
    caller releases it once the run's requests are carried out (release_held_draft). A
    successful fixer or issue run gets fix_state pending until settle_fix records what was
    applied.
    """
    status = RunStatus.SUCCEEDED if result.ok else RunStatus.FAILED
    with conn:
        conn.execute(
            "UPDATE runs SET status=?, outcome=?, result_line=?, detail=?, cost_usd=?,"
            " transcript_path=?, error=?, finished_at=?, head_sha=COALESCE(?, head_sha),"
            " fix_state=CASE WHEN kind IN (?,?,?) AND ? THEN 'pending' END WHERE id=?",
            (
                status.value,
                _to_db(result.outcome),
                result.result_line,
                result.detail,
                result.cost_usd,
                result.transcript_path,
                result.error,
                _iso(now),
                result.head_sha,
                *(k.value for k in _APPLIED),
                result.ok,
                result.run_id,
            ),
        )
        if pr and result.review and not result.review.is_empty:
            return _insert_draft(conn, result.run_id, *pr, result.review, now, DraftStatus.HELD)
    return None


def settle_fix(conn: sqlite3.Connection, result: RunResult, pushed_sha: str | None) -> None:
    """Record what applying a fixer run's work came to (fixing.apply_fix): its possibly
    changed outcome or failure, and the pushed commit. fix_state becomes applied."""
    status = RunStatus.SUCCEEDED if result.ok else RunStatus.FAILED
    with conn:
        conn.execute(
            "UPDATE runs SET status=?, outcome=?, result_line=?, detail=?, error=?,"
            " fix_state='applied', pushed_sha=? WHERE id=?",
            (
                status.value,
                _to_db(result.outcome),
                result.result_line,
                result.detail,
                result.error,
                pushed_sha,
                result.run_id,
            ),
        )


def list_pending_fixes(conn: sqlite3.Connection) -> list[RunRecord]:
    """Finished fixer and issue runs whose work a crash left unapplied, oldest first."""
    rows = conn.execute("SELECT * FROM runs WHERE fix_state='pending' ORDER BY id")
    return [_from_db(RunRecord, r) for r in rows]


def spend_since(conn: sqlite3.Connection, since: datetime) -> float:
    """Total agent-run cost in USD for runs finished at or after since."""
    row = conn.execute(
        "SELECT COALESCE(SUM(cost_usd), 0) FROM runs WHERE finished_at >= ?", (_iso(since),)
    ).fetchone()
    return float(row[0])


# --- drafts ------------------------------------------------------------------------


def create_draft(
    conn: sqlite3.Connection,
    run_id: int,
    repo: str,
    number: int,
    payload: ReviewPayload,
    now: datetime,
) -> int:
    """Save a pending draft and mark older drafts on the same PR that never reached GitHub
    (held, pending, or waiting) superseded. One already on GitHub is superseded when posting
    deletes its pending review."""
    with conn:
        return _insert_draft(conn, run_id, repo, number, payload, now)


def _insert_draft(
    conn: sqlite3.Connection,
    run_id: int,
    repo: str,
    number: int,
    payload: ReviewPayload,
    now: datetime,
    status: DraftStatus = DraftStatus.PENDING,
) -> int:
    """create_draft without the commit, for use inside a caller's transaction."""
    conn.execute(
        "UPDATE drafts SET status=? WHERE repo=? AND number=? AND status IN (?,?,?)",
        (
            DraftStatus.SUPERSEDED.value,
            repo,
            number,
            DraftStatus.HELD.value,
            DraftStatus.PENDING.value,
            DraftStatus.WAITING.value,
        ),
    )
    cur = conn.execute(
        "INSERT INTO drafts (run_id, repo, number, commit_id, body, comments_json, status,"
        " created_at) VALUES (?,?,?,?,?,?,?,?)",
        (
            run_id,
            repo,
            number,
            payload.commit_id,
            payload.body,
            _comments_to_json(payload.comments),
            status.value,
            _iso(now),
        ),
    )
    return cur.lastrowid


def get_draft(conn: sqlite3.Connection, draft_id: int) -> Draft | None:
    row = conn.execute("SELECT * FROM drafts WHERE id=?", (draft_id,)).fetchone()
    return _draft_from_row(row) if row else None


def get_draft_by_review_id(conn: sqlite3.Connection, review_id: int) -> Draft | None:
    row = conn.execute("SELECT * FROM drafts WHERE review_id=?", (review_id,)).fetchone()
    return _draft_from_row(row) if row else None


def list_drafts(
    conn: sqlite3.Connection,
    status: DraftStatus | Collection[DraftStatus] | None = DraftStatus.PENDING,
    repo: str | None = None,
    number: int | None = None,
) -> list[Draft]:
    """Drafts newest first, in one status or any of several; status=None returns all."""
    where, args = ["1=1"], []
    if status:
        statuses = [status] if isinstance(status, DraftStatus) else list(status)
        where.append(f"status IN ({','.join('?' * len(statuses))})")
        args += [s.value for s in statuses]
    if repo:
        where.append("repo=?")
        args.append(repo)
    if number is not None:
        where.append("number=?")
        args.append(number)
    sql = f"SELECT * FROM drafts WHERE {' AND '.join(where)} ORDER BY id DESC"
    return [_draft_from_row(r) for r in conn.execute(sql, args)]


def _move_draft(
    conn: sqlite3.Connection,
    draft_id: int,
    src: DraftStatus | tuple[DraftStatus, ...],
    dst: DraftStatus,
    **cols: Any,
) -> bool:
    """Set status dst (and cols) only if the draft is in src; True if it was.

    The WHERE on status makes every draft transition atomic across threads and processes.
    """
    srcs = (src,) if isinstance(src, DraftStatus) else src
    sets = ",".join(["status=?", *(f"{k}=?" for k in cols)])
    args = [dst.value, *(_to_db(v) for v in cols.values()), draft_id, *(s.value for s in srcs)]
    sql = f"UPDATE drafts SET {sets} WHERE id=? AND status IN ({','.join('?' * len(srcs))})"
    with conn:
        cur = conn.execute(sql, args)
    return cur.rowcount == 1


def release_held_draft(conn: sqlite3.Connection, draft_id: int) -> bool:
    """held -> pending: its run's requests are carried out, so it may be delivered."""
    return _move_draft(conn, draft_id, DraftStatus.HELD, DraftStatus.PENDING)


def release_held_drafts(conn: sqlite3.Connection) -> int:
    """Every held draft -> pending, at startup: a crash came after its run finished and
    before its requests were carried out, so it posts with the event it has (COMMENT unless
    an approval was already allowed). Returns how many."""
    with conn:
        cur = conn.execute(
            "UPDATE drafts SET status=? WHERE status=?",
            (DraftStatus.PENDING.value, DraftStatus.HELD.value),
        )
    return cur.rowcount


def claim_draft_for_posting(conn: sqlite3.Connection, draft_id: int) -> bool:
    """pending or waiting -> posting. Only the caller that gets True may call GitHub."""
    return _move_draft(
        conn, draft_id, (DraftStatus.PENDING, DraftStatus.WAITING), DraftStatus.POSTING
    )


def release_draft(conn: sqlite3.Connection, draft_id: int) -> bool:
    """posting -> pending, after a failed attempt; the next poll retries it."""
    return _move_draft(conn, draft_id, DraftStatus.POSTING, DraftStatus.PENDING)


def mark_draft_waiting(conn: sqlite3.Connection, draft_id: int) -> bool:
    """posting -> waiting: I have my own pending review on the PR, so it can't go up yet."""
    return _move_draft(conn, draft_id, DraftStatus.POSTING, DraftStatus.WAITING)


def mark_draft_rejected(conn: sqlite3.Connection, draft_id: int) -> bool:
    """posting -> rejected: GitHub refused the review, so retrying can't help."""
    return _move_draft(conn, draft_id, DraftStatus.POSTING, DraftStatus.REJECTED)


def _sent(review_url: str, body: str, comments: list[DraftComment]) -> dict[str, Any]:
    return {
        "posted_review_url": review_url,
        "body": body,
        "comments_json": _comments_to_json(comments),
    }


def mark_draft_on_github(
    conn: sqlite3.Connection,
    draft_id: int,
    review_id: int,
    review_url: str,
    body: str,
    comments: list[DraftComment],
) -> bool:
    """posting -> on_github: created as my pending review, recording what was sent."""
    return _move_draft(
        conn,
        draft_id,
        DraftStatus.POSTING,
        DraftStatus.ON_GITHUB,
        review_id=review_id,
        **_sent(review_url, body, comments),
    )


def mark_draft_posted(
    conn: sqlite3.Connection,
    draft_id: int,
    review_url: str,
    body: str,
    comments: list[DraftComment],
    now: datetime,
    review_id: int | None = None,
) -> bool:
    """posting -> posted (auto mode), recording what was actually sent."""
    return _move_draft(
        conn,
        draft_id,
        DraftStatus.POSTING,
        DraftStatus.POSTED,
        posted_at=now,
        review_id=review_id,
        **_sent(review_url, body, comments),
    )


def set_draft_event(conn: sqlite3.Connection, draft_id: int, event: ReviewEvent) -> None:
    """The event the draft posts with (auto mode): APPROVE once reviewing.py allowed it."""
    with conn:
        conn.execute("UPDATE drafts SET event=? WHERE id=?", (event, draft_id))


def mark_draft_submitted(
    conn: sqlite3.Connection, draft_id: int, review_url: str, now: datetime
) -> bool:
    """on_github -> posted: I submitted the pending review."""
    return _move_draft(
        conn,
        draft_id,
        DraftStatus.ON_GITHUB,
        DraftStatus.POSTED,
        posted_review_url=review_url,
        posted_at=now,
    )


def mark_draft_superseded(conn: sqlite3.Connection, draft_id: int) -> bool:
    """on_github -> superseded, once a newer draft's posting deleted its pending review."""
    return _move_draft(conn, draft_id, DraftStatus.ON_GITHUB, DraftStatus.SUPERSEDED)


def mark_draft_discarded(conn: sqlite3.Connection, draft_id: int) -> bool:
    """Any live state but posting -> discarded: I deleted the pending review, or the PR
    closed. False if the draft is claimed or already final."""
    live = (DraftStatus.PENDING, DraftStatus.WAITING, DraftStatus.ON_GITHUB)
    return _move_draft(conn, draft_id, live, DraftStatus.DISCARDED)


# --- finding feedback --------------------------------------------------------------


def add_finding_feedback(
    conn: sqlite3.Connection,
    repo: str,
    number: int,
    finding: str,
    signal: Signal,
    source: FeedbackSource,
    now: datetime,
    *,
    run_id: int | None = None,
    draft_id: int | None = None,
    path: str | None = None,
    line: int | None = None,
) -> int:
    with conn:
        cur = conn.execute(
            "INSERT INTO finding_feedback (repo, number, run_id, draft_id, path, line, finding,"
            " signal, source, created_at) VALUES (?,?,?,?,?,?,?,?,?,?)",
            (repo, number, run_id, draft_id, path, line, finding, signal, source, _iso(now)),
        )
    return cur.lastrowid


def list_finding_feedback(
    conn: sqlite3.Connection, since: datetime | None = None
) -> list[FindingFeedback]:
    """Feedback newest first, optionally only entries created at or after since."""
    sql, args = "SELECT * FROM finding_feedback", []
    if since:
        sql += " WHERE created_at >= ?"
        args.append(_iso(since))
    return [_from_db(FindingFeedback, r) for r in conn.execute(sql + " ORDER BY id DESC", args)]


# --- issues ------------------------------------------------------------------------


def upsert_issue(conn: sqlite3.Connection, issue: IssueSnapshot, now: datetime) -> None:
    """Insert or update an issue; first_seen_at is kept from the first insert."""
    with conn:
        conn.execute(
            "INSERT INTO issues (repo, number, title, body, author, url, state, created_at,"
            " updated_at, first_seen_at) VALUES (?,?,?,?,?,?,?,?,?,?)"
            " ON CONFLICT (repo, number) DO UPDATE SET title=excluded.title, body=excluded.body,"
            " state=excluded.state, updated_at=excluded.updated_at",
            (
                issue.repo,
                issue.number,
                issue.title,
                issue.body,
                issue.author,
                issue.url,
                issue.state,
                _iso(issue.created_at),
                _iso(issue.updated_at),
                _iso(now),
            ),
        )


def list_issues_created_since(conn: sqlite3.Connection, since: datetime) -> list[IssueSnapshot]:
    """Issues opened at or after since, oldest first (the digest's "New issues")."""
    rows = conn.execute(
        "SELECT * FROM issues WHERE created_at >= ? ORDER BY created_at", (_iso(since),)
    )
    return [
        IssueSnapshot(
            repo=r["repo"],
            number=r["number"],
            title=r["title"],
            body=r["body"],
            author=r["author"],
            url=r["url"],
            state=r["state"],
            created_at=datetime.fromisoformat(r["created_at"]),
            updated_at=datetime.fromisoformat(r["updated_at"]),
        )
        for r in rows
    ]


# --- summaries ---------------------------------------------------------------------


def get_summary(conn: sqlite3.Connection, key: str) -> str | None:
    row = conn.execute("SELECT text FROM summaries WHERE key=?", (key,)).fetchone()
    return row[0] if row else None


def put_summary(conn: sqlite3.Connection, key: str, text: str, model: str, now: datetime) -> None:
    with conn:
        conn.execute(
            "INSERT OR REPLACE INTO summaries (key, text, model, created_at) VALUES (?,?,?,?)",
            (key, text, model, _iso(now)),
        )


# --- kv ----------------------------------------------------------------------------


def get_kv(conn: sqlite3.Connection, key: str) -> str | None:
    row = conn.execute("SELECT value FROM kv WHERE key=?", (key,)).fetchone()
    return row[0] if row else None


def set_kv(conn: sqlite3.Connection, key: str, value: str) -> None:
    with conn:
        conn.execute("INSERT OR REPLACE INTO kv (key, value) VALUES (?,?)", (key, value))


def get_kv_time(conn: sqlite3.Connection, key: str) -> datetime | None:
    value = get_kv(conn, key)
    return datetime.fromisoformat(value) if value else None


def set_kv_time(conn: sqlite3.Connection, key: str, when: datetime) -> None:
    set_kv(conn, key, _iso(when))


def is_paused(conn: sqlite3.Connection) -> bool:
    return get_kv(conn, KV_PAUSED) == "1"


def set_paused(conn: sqlite3.Connection, paused: bool) -> None:
    set_kv(conn, KV_PAUSED, "1" if paused else "0")


# --- assignments -------------------------------------------------------------------


def add_assignment(
    conn: sqlite3.Connection,
    repo: str,
    number: int,
    head_sha: str,
    decision: Decision,
    decided_by: Literal["rule", "llm"],
    reason: str,
    evidence: dict[str, Any],
    now: datetime,
    config_sha: str | None = None,
) -> int:
    with conn:
        cur = conn.execute(
            "INSERT INTO assignments (repo, number, head_sha, decision, decided_by, reason,"
            " evidence_json, config_sha, decided_at) VALUES (?,?,?,?,?,?,?,?,?)",
            (
                repo,
                number,
                head_sha,
                decision,
                decided_by,
                reason,
                json.dumps(evidence, sort_keys=True),
                config_sha,
                _iso(now),
            ),
        )
    return int(cur.lastrowid)


def latest_assignment(conn: sqlite3.Connection, repo: str, number: int) -> AssignmentRecord | None:
    row = conn.execute(
        "SELECT * FROM assignments WHERE repo=? AND number=? ORDER BY id DESC LIMIT 1",
        (repo, number),
    ).fetchone()
    return _from_db(AssignmentRecord, row) if row else None


def requested_assignment(
    conn: sqlite3.Connection, repo: str, number: int
) -> AssignmentRecord | None:
    """The decision that requested my review on the PR, if the assigner did."""
    row = conn.execute(
        "SELECT * FROM assignments WHERE repo=? AND number=? AND requested_at IS NOT NULL"
        " ORDER BY id DESC LIMIT 1",
        (repo, number),
    ).fetchone()
    return _from_db(AssignmentRecord, row) if row else None


def mark_assignment_requested(conn: sqlite3.Connection, assignment_id: int, now: datetime) -> None:
    with conn:
        conn.execute("UPDATE assignments SET requested_at=? WHERE id=?", (_iso(now), assignment_id))


# --- CI approvals ------------------------------------------------------------------


def add_ci_decision(
    conn: sqlite3.Connection,
    repo: str,
    number: int,
    head_sha: str,
    author: str,
    run_ids: Collection[int],
    decision: CIDecision,
    decided_by: CIDecidedBy,
    reason: str,
    evidence: dict[str, Any],
    now: datetime,
    concerns: Collection[str] = (),
    config_sha: str | None = None,
) -> int:
    with conn:
        cur = conn.execute(
            "INSERT INTO ci_approvals (repo, number, head_sha, author, run_ids_json, decision,"
            " decided_by, reason, concerns_json, evidence_json, config_sha, decided_at)"
            " VALUES (?,?,?,?,?,?,?,?,?,?,?,?)",
            (
                repo,
                number,
                head_sha,
                author,
                json.dumps(sorted(run_ids)),
                decision,
                decided_by,
                reason,
                json.dumps(list(concerns)),
                json.dumps(evidence, sort_keys=True),
                config_sha,
                _iso(now),
            ),
        )
    return int(cur.lastrowid)


def latest_ci_decision(conn: sqlite3.Connection, repo: str, number: int) -> CIApprovalRecord | None:
    row = conn.execute(
        "SELECT * FROM ci_approvals WHERE repo=? AND number=? ORDER BY id DESC LIMIT 1",
        (repo, number),
    ).fetchone()
    return _from_db(CIApprovalRecord, row) if row else None


def approved_ci_head(conn: sqlite3.Connection, repo: str, number: int) -> CIApprovalRecord | None:
    """The PR's newest head whose held runs were approved, by anyone."""
    row = conn.execute(
        "SELECT * FROM ci_approvals WHERE repo=? AND number=? AND approved_at IS NOT NULL"
        " ORDER BY id DESC LIMIT 1",
        (repo, number),
    ).fetchone()
    return _from_db(CIApprovalRecord, row) if row else None


def ci_approved_for_author(conn: sqlite3.Connection, author: str) -> bool:
    """Whether any PR of author's had its held runs approved."""
    row = conn.execute(
        "SELECT 1 FROM ci_approvals WHERE lower(author)=lower(?) AND approved_at IS NOT NULL",
        (author,),
    ).fetchone()
    return row is not None


def mark_ci_approved(
    conn: sqlite3.Connection, decision_id: int, by: CIApprovedBy, now: datetime
) -> None:
    with conn:
        conn.execute(
            "UPDATE ci_approvals SET approved_at=?, approved_by=? WHERE id=?",
            (_iso(now), by, decision_id),
        )


def get_email_login(conn: sqlite3.Connection, email: str) -> str | None:
    """The login cached for a commit email ('' for no account), None if not cached."""
    row = conn.execute("SELECT login FROM commit_emails WHERE email=?", (email.lower(),)).fetchone()
    return row[0] if row else None


def put_email_login(conn: sqlite3.Connection, email: str, login: str) -> None:
    with conn:
        conn.execute(
            "INSERT OR REPLACE INTO commit_emails (email, login) VALUES (?,?)",
            (email.lower(), login),
        )


# --- team memberships --------------------------------------------------------------


def replace_teams(conn: sqlite3.Connection, teams: list[str], now: datetime) -> None:
    """Replace the cached list of my GitHub teams ("org/slug")."""
    with conn:
        conn.execute("DELETE FROM team_memberships")
        conn.executemany(
            "INSERT INTO team_memberships (team, refreshed_at) VALUES (?,?)",
            [(t, _iso(now)) for t in teams],
        )
        conn.execute(
            "INSERT OR REPLACE INTO kv (key, value) VALUES (?,?)",
            (KV_TEAMS_REFRESHED_AT, _iso(now)),
        )


def list_teams(conn: sqlite3.Connection) -> list[str]:
    return [r[0] for r in conn.execute("SELECT team FROM team_memberships ORDER BY team")]


def teams_refreshed_at(conn: sqlite3.Connection) -> datetime | None:
    """When replace_teams last ran (even with an empty list); None if never."""
    return get_kv_time(conn, KV_TEAMS_REFRESHED_AT)


# --- watched issues (DESIGN.md 4.9) ------------------------------------------------


@dataclass(frozen=True)
class WatchedIssue:
    """One row of watched_issues."""

    repo: str
    number: int
    state: str
    updated_at: datetime
    seen_at: datetime
    first_seen_at: datetime
    events_at: datetime | None = None  # None: from seen_at
    body_hash: str = ""
    assignees_json: str = "[]"
    watch_paths_json: str = "[]"
    closed_by_jingles: bool = False
    human_reopens: int = 0
    jingles_reopened_at: datetime | None = None
    implemented_at: datetime | None = None
    question_at: datetime | None = None
    pr_url: str | None = None

    @property
    def assignees(self) -> list[str]:
        return json.loads(self.assignees_json)

    @property
    def watch_paths(self) -> list[str]:
        return json.loads(self.watch_paths_json)


_ISSUE_COLUMNS = tuple(f.name for f in fields(WatchedIssue))


def get_watched_issue(conn: sqlite3.Connection, repo: str, number: int) -> WatchedIssue | None:
    row = conn.execute(
        "SELECT * FROM watched_issues WHERE repo=? AND number=?", (repo, number)
    ).fetchone()
    return _from_db(WatchedIssue, row) if row else None


def upsert_watched_issue(conn: sqlite3.Connection, issue: WatchedIssue) -> None:
    if issue.events_at is None:
        issue = replace(issue, events_at=issue.seen_at)
    values = [_to_db(v) for v in asdict(issue).values()]
    marks = ",".join("?" * len(_ISSUE_COLUMNS))
    with conn:
        conn.execute(
            f"INSERT OR REPLACE INTO watched_issues ({','.join(_ISSUE_COLUMNS)}) VALUES ({marks})",
            values,
        )


def update_watched_issue(conn: sqlite3.Connection, repo: str, number: int, /, **changes: Any):
    """Update some WatchedIssue fields, e.g. update_watched_issue(conn, r, n, state="closed")."""
    bad = set(changes) - (set(_ISSUE_COLUMNS) - {"repo", "number"})
    if bad:
        raise ValueError(f"cannot update watched_issues columns {sorted(bad)}")
    sets = ",".join(f"{k}=?" for k in changes)
    args = [_to_db(v) for v in changes.values()] + [repo, number]
    with conn:
        cur = conn.execute(f"UPDATE watched_issues SET {sets} WHERE repo=? AND number=?", args)
    if cur.rowcount != 1:
        raise KeyError(f"no watched issue {repo}#{number}")


AskOutcome = Literal["open", "accepted", "declined", "lapsed", "unassignable"]


@dataclass(frozen=True)
class IssueAsk:
    """One row of issue_asks: Jingles asked login to take the issue."""

    id: int
    repo: str
    number: int
    login: str
    comment_id: int
    asked_at: datetime
    outcome: AskOutcome = "open"
    run_id: int | None = None
    decided_at: datetime | None = None


def add_issue_ask(
    conn: sqlite3.Connection,
    repo: str,
    number: int,
    login: str,
    comment_id: int,
    run_id: int | None,
    now: datetime,
) -> int:
    """Record an ask; one already recorded for comment_id (an apply retried) is kept."""
    row = conn.execute("SELECT id FROM issue_asks WHERE comment_id=?", (comment_id,)).fetchone()
    if row:
        return row[0]
    with conn:
        cur = conn.execute(
            "INSERT INTO issue_asks (repo, number, login, comment_id, run_id, asked_at)"
            " VALUES (?,?,?,?,?,?)",
            (repo, number, login, comment_id, run_id, _iso(now)),
        )
    return cur.lastrowid


def list_issue_asks(
    conn: sqlite3.Connection,
    repo: str | None = None,
    number: int | None = None,
    outcome: AskOutcome | None = None,
) -> list[IssueAsk]:
    """Asks, oldest first, filtered by repo, issue, and outcome."""
    where, args = ["1=1"], []
    for column, value in (("repo", repo), ("number", number), ("outcome", outcome)):
        if value is not None:
            where.append(f"{column}=?")
            args.append(value)
    sql = f"SELECT * FROM issue_asks WHERE {' AND '.join(where)} ORDER BY id"
    return [_from_db(IssueAsk, r) for r in conn.execute(sql, args)]


def settle_issue_ask(
    conn: sqlite3.Connection, ask_id: int, outcome: AskOutcome, now: datetime
) -> None:
    with conn:
        conn.execute(
            "UPDATE issue_asks SET outcome=?, decided_at=? WHERE id=?", (outcome, _iso(now), ask_id)
        )


@dataclass(frozen=True)
class IssueAction:
    """One row of issue_actions: something Jingles did on an issue, for the digest."""

    id: int
    repo: str
    number: int
    action: str
    summary: str
    url: str
    created_at: datetime
    run_id: int | None = None


def add_issue_action(
    conn: sqlite3.Connection,
    repo: str,
    number: int,
    run_id: int | None,
    action: str,
    summary: str,
    url: str,
    now: datetime,
) -> None:
    with conn:
        conn.execute(
            "INSERT INTO issue_actions (repo, number, run_id, action, summary, url, created_at)"
            " VALUES (?,?,?,?,?,?,?)",
            (repo, number, run_id, action, summary, url, _iso(now)),
        )


def list_issue_actions(conn: sqlite3.Connection, since: datetime) -> list[IssueAction]:
    """Actions at or after since, oldest first."""
    rows = conn.execute(
        "SELECT * FROM issue_actions WHERE created_at >= ? ORDER BY id", (_iso(since),)
    )
    return [_from_db(IssueAction, r) for r in rows]
