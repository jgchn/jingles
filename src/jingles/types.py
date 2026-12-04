"""Dataclasses and interfaces shared across modules.

Everything here is plain data plus the small parsing rules every owner must agree on
(agent markers, the VERDICT/STATUS line, result.json and $REVIEW_OUT formats).
All datetimes are timezone-aware UTC.
"""

import re
from collections.abc import Callable, Collection, Sequence
from dataclasses import asdict, dataclass
from datetime import UTC, datetime
from enum import StrEnum
from typing import Any, Literal, Protocol

PostingMode = Literal["manual", "auto"]
ReviewEvent = Literal["COMMENT", "APPROVE"]
ReactionContent = Literal["+1", "eyes"]  # the only reactions Jingles ever adds
GitHubState = Literal["open", "closed", "merged"]
Mergeable = Literal["MERGEABLE", "CONFLICTING", "UNKNOWN"]
# awaiting_approval: GitHub holds the head's pull_request workflow runs for a maintainer's
# approval (an outside contributor's PR), so its CI hasn't started.
ChecksState = Literal["success", "failure", "pending", "awaiting_approval"]


def utcnow() -> datetime:
    return datetime.now(UTC)


class PRState(StrEnum):
    """Per-PR state (DESIGN.md 4.2). UNTRACKED: watched for the digest only, no agents."""

    UNTRACKED = "UNTRACKED"
    REVIEWING = "REVIEWING"
    WAITING = "WAITING"
    FIXING = "FIXING"
    BLOCKED = "BLOCKED"
    DONE = "DONE"
    DORMANT = "DORMANT"


class RunKind(StrEnum):
    REVIEWER = "reviewer"
    FIXER = "fixer"
    ISSUE_REVIEWER = "issue_reviewer"  # judges and routes one issue (DESIGN.md 4.9)
    ISSUE_IMPLEMENTER = "issue_implementer"  # implements an issue assigned to me


# Issue runs: (repo, number) is an issue, which never shares a number with a PR.
ISSUE_KINDS = frozenset({RunKind.ISSUE_REVIEWER, RunKind.ISSUE_IMPLEMENTER})
# Runs whose finished work the controller still has to carry out (runs.fix_state).
APPLIED_KINDS = frozenset({RunKind.FIXER, *ISSUE_KINDS})


class RunStatus(StrEnum):
    QUEUED = "queued"
    RUNNING = "running"
    SUCCEEDED = "succeeded"
    FAILED = "failed"


class DraftStatus(StrEnum):
    """A saved review's way onto GitHub (DESIGN.md 4.6). Live: HELD, PENDING, WAITING,
    POSTING, ON_GITHUB; the rest are final."""

    HELD = "held"  # saved by its run; nothing posts it until the run's requests are done
    PENDING = "pending"  # saved; not on GitHub yet (a failed attempt is retried next poll)
    WAITING = "waiting"  # manual: I have my own pending review on the PR; retried next poll
    POSTING = "posting"  # claimed; a GitHub call is in flight
    ON_GITHUB = "on_github"  # manual: my PENDING review on GitHub, waiting for me to submit it
    POSTED = "posted"  # submitted (auto mode, or I submitted the pending review)
    DISCARDED = "discarded"  # I deleted the pending review, or the PR closed first
    SUPERSEDED = "superseded"  # a newer run's draft replaced it
    REJECTED = "rejected"  # GitHub refused the review (e.g. a comment line not in the diff)


class Trigger(StrEnum):
    """Why a run was requested (DESIGN.md 4.3)."""

    NEW_PR = "new_pr"
    REVIEW_REQUESTED = "review_requested"
    NEW_COMMITS = "new_commits"
    HUMAN_COMMENT = "human_comment"
    STATE_CHANGE = "state_change"  # reopened, draft toggled
    CI_FAILED = "ci_failed"
    CONFLICT = "conflict"
    CI_FINISHED = "ci_finished"  # CI passed on a head whose review was held for it
    FOLLOW_UP = "follow_up"  # reviewer -> fixer -> reviewer loop, or a dirty re-run
    MANUAL = "manual"  # /pr command or a /rereview comment on the control issue
    # Issues (DESIGN.md 4.9)
    NEW_ISSUE = "new_issue"
    BACKFILL = "backfill"  # an issue open before Jingles watched it; runs behind other work
    ISSUE_EDITED = "issue_edited"  # title or body changed
    ASSIGNED = "assigned"  # I was assigned: the implementer runs
    ASK_DECLINED = "ask_declined"  # the person Jingles asked reacted with a thumbs-down
    ASK_LAPSED = "ask_lapsed"  # the person Jingles asked didn't answer in issues.ask_timeout


class Outcome(StrEnum):
    CONTINUE = "CONTINUE"
    READY = "READY"
    REJECT = "REJECT"
    CLOSED = "CLOSED"
    DONE = "DONE"
    BLOCKED = "BLOCKED"
    ACTED = "ACTED"  # issue reviewer: it wrote a decision to $TRIAGE_OUT
    NOTHING = "NOTHING"  # issue reviewer: nothing to do
    NEEDS_INPUT = "NEEDS_INPUT"  # issue implementer: a question only a person can answer


class AlertKind(StrEnum):
    """Infrastructure failures (DESIGN.md 5.1); rate-limited to one Slack ping per kind per hour."""

    GITHUB_AUTH = "github_auth"
    GITHUB_ERROR = "github_error"
    LITELLM = "litellm"
    JOB_CRASHES = "job_crashes"
    SANDBOX = "sandbox"
    CLAUDE_CONFIG = "claude_config"  # agent config sync or validation failing; last good kept
    COST_UNKNOWN = "cost_unknown"  # a run finished without a cost, so today's spend undercounts
    POLLER = "poller"  # a PR or repo keeps failing to poll for a reason other than GitHub


# The final line keyword and the outcomes each agent may emit.
RESULT_KEYWORD: dict[RunKind, str] = {
    RunKind.REVIEWER: "VERDICT",
    RunKind.FIXER: "STATUS",
    RunKind.ISSUE_REVIEWER: "VERDICT",
    RunKind.ISSUE_IMPLEMENTER: "STATUS",
}
ALLOWED_OUTCOMES: dict[RunKind, frozenset[Outcome]] = {
    RunKind.REVIEWER: frozenset({Outcome.CONTINUE, Outcome.READY, Outcome.REJECT, Outcome.CLOSED}),
    RunKind.FIXER: frozenset({Outcome.CONTINUE, Outcome.DONE, Outcome.BLOCKED}),
    RunKind.ISSUE_REVIEWER: frozenset({Outcome.ACTED, Outcome.NOTHING}),
    RunKind.ISSUE_IMPLEMENTER: frozenset({Outcome.DONE, Outcome.NEEDS_INPUT, Outcome.BLOCKED}),
}

AGENT_MARKERS = (
    "<!-- pr-reviewer",
    "<!-- pr-fixer",
    "<!-- issue-reviewer",
    "<!-- issue-implementer",
)
_MARKER_RE = re.compile(
    r"\s*<!-- (?:pr-(?:reviewer|fixer)|issue-(?:reviewer|implementer))\b[^>]*-->\s*"
)
_RESULT_RE = re.compile(r"^(VERDICT|STATUS):\s*([A-Z_]+)\b\s*(?:\((.*)\))?")


def is_agent_comment(body: str | None, author: str | None, owner: str) -> bool:
    """True if a review/comment body carries an agent marker and the owner wrote it
    (DESIGN.md 4.5): agents post as the owner, so a marker from anyone else is human text."""
    return (
        bool(body)
        and (author or "").lower() == owner.lower()
        and any(m in body for m in AGENT_MARKERS)
    )


def split_agent_marker(body: str) -> tuple[str, str]:
    """Split a review body into (editable text, marker). Web re-appends the marker on post.

    Returns ("...", "") when there is no marker.
    """
    m = _MARKER_RE.search(body)
    if not m:
        return body, ""
    return (body[: m.start()] + body[m.end() :]).strip(), m.group().strip()


@dataclass(frozen=True)
class ResultLine:
    outcome: Outcome
    line: str  # the line as written, minus Markdown decoration
    detail: str | None  # text in the trailing parentheses, e.g. the BLOCKED reason


def parse_result_line(kind: RunKind, text: str) -> ResultLine | None:
    """Find the last `VERDICT: X (...)` (reviewer) or `STATUS: X (...)` (fixer) line in text.

    Markdown emphasis/backticks around the line are ignored. Lines with the other
    agent's keyword or an outcome not allowed for this kind are skipped.
    """
    keyword = RESULT_KEYWORD[kind]
    for raw in reversed(text.splitlines()):
        line = raw.strip().strip("*_`> ").strip()
        m = _RESULT_RE.match(line)
        if not m or m[1] != keyword or m[2] not in Outcome.__members__:
            continue
        outcome = Outcome(m[2])
        if outcome in ALLOWED_OUTCOMES[kind]:
            return ResultLine(outcome, line, m[3].strip() if m[3] else None)
    return None


# --- GitHub data -----------------------------------------------------------------


@dataclass(frozen=True)
class PRActivity:
    """A review, PR conversation comment, or inline review comment."""

    kind: Literal["review", "comment", "review_comment"]
    author: str
    created_at: datetime
    body: str
    is_agent: bool  # marker in body, or an inline comment belonging to a marked review
    is_bot: bool = False  # GitHub App / bot account; never counts as human activity
    review_state: str | None = None  # APPROVED | CHANGES_REQUESTED | COMMENTED | DISMISSED
    id: int = 0  # GitHub's id, in the id space of its kind
    reply_to: int | None = None  # review_comment: the first comment of its thread, if a reply


@dataclass(frozen=True)
class ReviewRequestEvent:
    """A `review_requested` timeline event. Team reviewers are "org/slug"."""

    reviewer: str
    is_team: bool
    created_at: datetime


@dataclass(frozen=True)
class CheckRun:
    name: str
    status: str  # queued | in_progress | completed
    conclusion: str | None  # success | failure | timed_out | cancelled | neutral | skipped | ...


_FAILED_CONCLUSIONS = frozenset({"failure", "timed_out", "cancelled", "action_required"})


@dataclass(frozen=True)
class HeldRun:
    """An Actions run GitHub holds for a maintainer's approval (conclusion action_required)
    before it starts. Only pull_request runs on the PR head are kept: comment-triggered runs
    aren't the PR's CI."""

    id: int
    name: str  # the workflow's name
    path: str  # its file, e.g. .github/workflows/ci.yml


def checks_state(checks: Sequence[CheckRun], ignore: Collection[str] = ()) -> ChecksState | None:
    """Aggregate CI state of checks, leaving out those named in ignore; None when none are
    left. A failed check reads "pending" until every check has finished, so CI_FAILED
    waits for the workflow runs to complete: only then are all failures known, their logs
    saved, and a re-run allowed."""
    counted = [c for c in checks if c.name not in ignore]
    if not counted:
        return None
    if any(c.status != "completed" for c in counted):
        return "pending"
    if any(c.conclusion in _FAILED_CONCLUSIONS for c in counted):
        return "failure"
    return "success"


@dataclass(frozen=True)
class PRListItem:
    """One row of the open-PR list; cheap to fetch, used to decide what to refetch."""

    repo: str
    number: int
    author: str
    title: str
    head_sha: str
    updated_at: datetime
    is_draft: bool


@dataclass(frozen=True)
class PRSnapshot:
    """Full PR detail as fetched by the GitHub client."""

    repo: str  # "owner/name"
    number: int
    title: str
    body: str
    author: str
    url: str  # html URL
    created_at: datetime
    updated_at: datetime
    gh_state: GitHubState
    is_draft: bool
    head_sha: str
    base_ref: str
    head_ref: str = ""  # the PR branch, in head_repo
    head_repo: str = ""  # "owner/name" the branch lives in; "" if that repo was deleted
    default_branch: str = ""  # the base repo's default branch, e.g. "main"
    requested_reviewers: tuple[str, ...] = ()  # pending user logins
    requested_teams: tuple[str, ...] = ()  # pending teams, "org/slug"
    review_requests: tuple[ReviewRequestEvent, ...] = ()  # from the timeline, oldest first
    activity: tuple[PRActivity, ...] = ()  # oldest first
    mergeable: Mergeable = "UNKNOWN"
    checks: tuple[CheckRun, ...] = ()
    held_runs: tuple[HeldRun, ...] = ()  # the head's pull_request runs awaiting approval
    author_association: str = ""  # GitHub's, e.g. FIRST_TIME_CONTRIBUTOR, CONTRIBUTOR, MEMBER
    additions: int = 0
    deletions: int = 0
    changed_files: int = 0

    @property
    def checks_state(self) -> ChecksState | None:
        """CI state of all the head's checks (types.checks_state), or awaiting_approval
        while any of its runs waits for a maintainer; None without either."""
        return "awaiting_approval" if self.held_runs else checks_state(self.checks)


@dataclass(frozen=True)
class IssueSnapshot:
    repo: str
    number: int
    title: str
    body: str
    author: str
    url: str
    state: Literal["open", "closed"]
    created_at: datetime
    updated_at: datetime


@dataclass(frozen=True)
class Discussion:
    """Who took part in an issue or PR, for the assigner's linked-discussion evidence."""

    repo: str
    number: int
    is_pr: bool
    author: str
    assignees: tuple[str, ...] = ()
    participants: tuple[str, ...] = ()  # commenters, and reviewers on a PR


@dataclass(frozen=True)
class IssueListItem:
    """One row of a repo's issue list (no PRs): enough to decide what to fetch in full."""

    repo: str
    number: int
    state: Literal["open", "closed"]
    updated_at: datetime
    locked: bool = False
    labels: tuple[str, ...] = ()


@dataclass(frozen=True)
class IssueThreadComment:
    """One comment on a watched issue. is_agent: one of Jingles' own (a marker, by me)."""

    id: int
    author: str
    body: str
    created_at: datetime
    is_bot: bool = False
    is_agent: bool = False


@dataclass(frozen=True)
class IssueEvent:
    """One timeline event of a watched issue: assigned, unassigned, closed, reopened, or
    cross-referenced (source_* set, for a PR or issue whose text mentions this one)."""

    event: str
    actor: str
    created_at: datetime
    assignee: str = ""  # assigned and unassigned
    source_repo: str = ""  # cross-referenced
    source_number: int = 0
    source_is_pr: bool = False
    source_state: str = ""  # open | closed | merged


@dataclass(frozen=True)
class IssueDetail:
    """A watched issue with its comments and timeline, as the issue watcher reads it."""

    repo: str
    number: int
    title: str
    body: str
    author: str
    url: str
    state: Literal["open", "closed"]
    created_at: datetime
    updated_at: datetime
    author_is_bot: bool = False
    locked: bool = False
    assignees: tuple[str, ...] = ()
    labels: tuple[str, ...] = ()
    comments: tuple[IssueThreadComment, ...] = ()  # oldest first
    events: tuple[IssueEvent, ...] = ()  # oldest first

    @property
    def open_prs(self) -> tuple[tuple[str, int], ...]:
        """Open PRs whose text references the issue (they may be working on it)."""
        return tuple(
            dict.fromkeys(
                (e.source_repo, e.source_number)
                for e in self.events
                if e.event == "cross-referenced" and e.source_is_pr and e.source_state == "open"
            )
        )


# --- Runs and drafts -------------------------------------------------------------


@dataclass(frozen=True)
class DraftComment:
    """One inline comment, using GitHub's create-review comment fields."""

    path: str
    body: str
    line: int | None = None
    side: str | None = None  # LEFT | RIGHT
    start_line: int | None = None
    start_side: str | None = None
    position: int | None = None  # legacy diff position, only if the agent used it

    def to_dict(self) -> dict[str, Any]:
        """GitHub API shape: unset optional fields are omitted."""
        return {k: v for k, v in asdict(self).items() if v is not None}

    @classmethod
    def from_dict(cls, d: dict[str, Any]) -> "DraftComment":
        return cls(
            path=d["path"],
            body=d["body"],
            line=d.get("line"),
            side=d.get("side"),
            start_line=d.get("start_line"),
            start_side=d.get("start_side"),
            position=d.get("position"),
        )


@dataclass(frozen=True)
class ReviewPayload:
    """What the reviewer writes to $REVIEW_OUT: the create-review body (DESIGN.md 4.6),
    plus requests the controller checks before carrying them out (reviewing.py): event
    APPROVE, the threads to resolve (by their first comment's id), and reactions to add
    (comment id -> content). Agents never post. Build one from untrusted agent output with
    parse_review.
    """

    commit_id: str
    body: str
    comments: tuple[DraftComment, ...] = ()
    event: ReviewEvent = "COMMENT"
    resolve: tuple[int, ...] = ()
    react: tuple[tuple[int, ReactionContent], ...] = ()

    @property
    def is_empty(self) -> bool:
        """Nothing to post: no inline comments and no body beyond a marker."""
        return not self.comments and not split_agent_marker(self.body)[0].strip()

    def to_dict(self) -> dict[str, Any]:
        return {
            "commit_id": self.commit_id,
            "body": self.body,
            "comments": [c.to_dict() for c in self.comments],
            "event": self.event,
            "resolve": list(self.resolve),
            "react": [{"comment_id": i, "content": c} for i, c in self.react],
        }

    @classmethod
    def from_dict(cls, d: dict[str, Any]) -> "ReviewPayload":
        comments = tuple(DraftComment.from_dict(c) for c in d.get("comments") or ())
        return cls(
            commit_id=d["commit_id"],
            body=d.get("body", ""),
            comments=comments,
            event=d.get("event") or "COMMENT",
            resolve=tuple(d.get("resolve") or ()),
            react=tuple((r["comment_id"], r["content"]) for r in d.get("react") or ()),
        )


MAX_RESOLVES = 100  # and reactions


def parse_review(raw: Any, commit_id: str) -> ReviewPayload:
    """Validate the reviewer's $REVIEW_OUT JSON for the run that reviewed commit_id.

    event, if present, must be COMMENT or APPROVE; commit_id must match, and only a payload
    with no body or comments (resolve alone, say) may leave it out; resolve is a list of
    positive comment ids, react a list of {comment_id, content "+1" or "eyes"} (the first
    per comment counts). Every other top-level or comment field is dropped. Raises
    ValueError on anything else.
    """
    if not isinstance(raw, dict):
        raise ValueError("review must be a JSON object")
    event = raw.get("event", "COMMENT")
    if event not in ("COMMENT", "APPROVE"):
        raise ValueError(f"review event must be COMMENT or APPROVE, got {event!r}")
    body, comments = raw.get("body", ""), raw.get("comments") or []
    if not isinstance(body, str) or not isinstance(comments, list):
        raise ValueError("review body must be a string and comments a list")
    if raw.get("commit_id", None if body or comments else commit_id) != commit_id:
        raise ValueError(f"review commit_id {raw.get('commit_id')!r} is not the run's {commit_id}")
    resolve = raw.get("resolve") or []
    if not isinstance(resolve, list) or len(resolve) > MAX_RESOLVES:
        raise ValueError(f"review resolve must be a list of at most {MAX_RESOLVES} comment ids")
    if any(type(i) is not int or i <= 0 for i in resolve):
        raise ValueError(f"review resolve ids must be positive integers: {resolve!r}")
    react = raw.get("react") or []
    if not isinstance(react, list) or len(react) > MAX_RESOLVES:
        raise ValueError(f"review react must be a list of at most {MAX_RESOLVES} reactions")
    reactions: dict[int, ReactionContent] = {}
    for r in react:
        if not (isinstance(r, dict) and type(r.get("comment_id")) is int and r["comment_id"] > 0):
            raise ValueError(f"bad review reaction: {r!r}")
        if r.get("content") not in ("+1", "eyes"):
            raise ValueError(f"review reactions may only be +1 or eyes: {r!r}")
        reactions.setdefault(r["comment_id"], r["content"])
    parsed = []
    for c in comments:
        if not (isinstance(c, dict) and isinstance(c.get("path"), str)):
            raise ValueError(f"bad review comment: {c!r}")
        if not isinstance(c.get("body"), str):
            raise ValueError(f"bad review comment: {c!r}")
        for key in ("line", "start_line", "position"):
            if c.get(key) is not None and type(c[key]) is not int:
                raise ValueError(f"review comment {key} must be an integer: {c!r}")
        for key in ("side", "start_side"):
            if c.get(key) not in (None, "LEFT", "RIGHT"):
                raise ValueError(f"review comment {key} must be LEFT or RIGHT: {c!r}")
        parsed.append(DraftComment.from_dict(c))
    return ReviewPayload(
        commit_id,
        body,
        tuple(parsed),
        event,
        tuple(dict.fromkeys(resolve)),
        tuple(reactions.items()),
    )


@dataclass(frozen=True)
class FixReply:
    """One threaded reply to an inline review comment (the thread's first comment id)."""

    comment_id: int
    body: str


@dataclass(frozen=True)
class FixPayload:
    """What the fixer writes to $FIX_OUT (DESIGN.md 4.4): replies and requests for the
    controller to carry out. Its commits travel separately, as a git bundle agent_run
    makes after claude exits. Build one from untrusted agent output with parse_fix."""

    replies: tuple[FixReply, ...] = ()
    comment: str = ""  # one PR conversation comment, e.g. answers to non-inline feedback
    rerun_failed: bool = False  # CI failure looks unrelated to the PR: re-run it once

    def to_dict(self) -> dict[str, Any]:
        return {
            "replies": [asdict(r) for r in self.replies],
            "comment": self.comment,
            "rerun_failed": self.rerun_failed,
        }

    @classmethod
    def from_dict(cls, d: dict[str, Any]) -> "FixPayload":
        return parse_fix(d)


MAX_FIX_REPLIES = 100
MAX_COMMENT_CHARS = 65_000  # GitHub refuses comment bodies over 65,536 characters


def parse_fix(raw: Any) -> FixPayload:
    """Validate the fixer's $FIX_OUT JSON. Unknown fields are dropped; raises ValueError on
    a malformed reply, a body that is too long, or more than MAX_FIX_REPLIES replies."""
    if not isinstance(raw, dict):
        raise ValueError("fix must be a JSON object")
    replies, comment = raw.get("replies"), raw.get("comment")
    replies, comment = [] if replies is None else replies, "" if comment is None else comment
    rerun = raw.get("rerun_failed", False)
    if not isinstance(replies, list) or not isinstance(comment, str) or type(rerun) is not bool:
        raise ValueError("fix replies must be a list, comment a string, rerun_failed a bool")
    if len(replies) > MAX_FIX_REPLIES:
        raise ValueError(f"more than {MAX_FIX_REPLIES} replies")
    parsed = []
    for r in replies:
        if not (isinstance(r, dict) and type(r.get("comment_id")) is int and r["comment_id"] > 0):
            raise ValueError(f"bad fix reply: {r!r}")
        if not isinstance(r.get("body"), str) or not r["body"].strip():
            raise ValueError(f"bad fix reply: {r!r}")
        parsed.append(FixReply(r["comment_id"], r["body"]))
    if any(len(t) > MAX_COMMENT_CHARS for t in [comment, *(r.body for r in parsed)]):
        raise ValueError(f"a fix reply or comment is longer than {MAX_COMMENT_CHARS} characters")
    return FixPayload(tuple(parsed), comment, rerun)


CloseReason = Literal["completed", "not_planned", "duplicate"]
CLOSE_REASONS = ("completed", "not_planned", "duplicate")
_LOGIN = re.compile(r"[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})")
_ISSUE_REF = re.compile(r"(?:[\w.-]+/[\w.-]+)?#[1-9][0-9]{0,9}")
MAX_WATCH_PATHS = 20
MAX_ASSIGNEES = 10


@dataclass(frozen=True)
class TriagePayload:
    """What the issue reviewer writes to $TRIAGE_OUT (DESIGN.md 4.9): at most one comment
    and the requests the controller checks before carrying them out (issue_actions.py).
    Build one from untrusted agent output with parse_triage."""

    comment: str = ""
    close: CloseReason | None = None
    duplicate_of: str = ""  # "owner/repo#N" or "#N", for a duplicate close
    reopen: bool = False
    ask: str = ""  # the login the comment asks to take the issue
    assign: tuple[str, ...] = ()
    consent_comment_id: int | None = None  # their yes, when assigning anyone but me
    watch_paths: tuple[str, ...] = ()
    summary: str = ""  # one line for my digest

    @property
    def acts(self) -> bool:
        return bool(self.comment or self.close or self.reopen or self.ask or self.assign)

    def to_dict(self) -> dict[str, Any]:
        d = asdict(self)
        close = {"reason": self.close, "duplicate_of": self.duplicate_of}
        d["close"] = close if self.close else None
        del d["duplicate_of"]
        return {**d, "assign": list(self.assign), "watch_paths": list(self.watch_paths)}

    @classmethod
    def from_dict(cls, d: dict[str, Any]) -> "TriagePayload":
        return parse_triage(d)


def parse_triage(raw: Any) -> TriagePayload:
    """Validate the issue reviewer's $TRIAGE_OUT JSON. Unknown fields are dropped; raises
    ValueError on wrong types, a bad login or close reason, a close or reopen without a
    comment, both or with an ask or assignment, an ask the comment doesn't mention, or no
    summary for a decision that acts."""
    if not isinstance(raw, dict):
        raise ValueError("triage must be a JSON object")

    def text(key: str, limit: int = MAX_COMMENT_CHARS) -> str:
        value = raw.get(key) or ""
        if not isinstance(value, str) or len(value) > limit:
            raise ValueError(f"triage {key} must be a string of at most {limit} characters")
        return value.strip()

    def login(value: Any) -> str:
        if not isinstance(value, str) or not _LOGIN.fullmatch(value.removeprefix("@")):
            raise ValueError(f"bad GitHub login {value!r}")
        return value.removeprefix("@")

    comment, summary = text("comment"), text("summary", 500)
    close, duplicate_of = None, ""
    if (c := raw.get("close")) is not None:
        if not isinstance(c, dict) or c.get("reason") not in CLOSE_REASONS:
            raise ValueError(f"triage close needs a reason in {CLOSE_REASONS}: {c!r}")
        close = c["reason"]
        duplicate_of = c.get("duplicate_of") or ""
        if close == "duplicate" and not (
            isinstance(duplicate_of, str) and _ISSUE_REF.fullmatch(duplicate_of)
        ):
            raise ValueError(f"a duplicate close needs duplicate_of owner/repo#N: {c!r}")
        duplicate_of = duplicate_of if close == "duplicate" else ""
    reopen = raw.get("reopen") or False
    if type(reopen) is not bool:
        raise ValueError("triage reopen must be true or false")
    ask = login(raw["ask"]) if raw.get("ask") else ""
    assign = raw.get("assign") or []
    if not isinstance(assign, list) or len(assign) > MAX_ASSIGNEES:
        raise ValueError(f"triage assign must be a list of at most {MAX_ASSIGNEES} logins")
    assign = tuple(dict.fromkeys(login(a) for a in assign))
    consent = raw.get("consent_comment_id")
    if consent is not None and (type(consent) is not int or consent <= 0):
        raise ValueError(f"triage consent_comment_id must be a positive integer: {consent!r}")
    paths = raw.get("watch_paths") or []
    if not isinstance(paths, list) or len(paths) > MAX_WATCH_PATHS:
        raise ValueError(f"triage watch_paths must be a list of at most {MAX_WATCH_PATHS} paths")
    for path in paths:
        if not isinstance(path, str) or not path or ".." in path.split("/") or path.startswith("/"):
            raise ValueError(f"bad watch path {path!r}")
    if (close or reopen) and not comment:
        raise ValueError("a close or reopen needs a comment saying why")
    if close and reopen:
        raise ValueError("triage can't both close and reopen")
    if close and (ask or assign):
        raise ValueError("a closed issue is not asked about or assigned")
    if ask and not re.search(rf"@{re.escape(ask)}\b", comment, re.IGNORECASE):
        raise ValueError(f"the ask's comment must mention @{ask}")
    payload = TriagePayload(
        comment, close, duplicate_of, reopen, ask, assign, consent, tuple(paths), summary
    )
    if payload.acts and not summary:
        raise ValueError("triage needs a summary when it acts")
    return payload


@dataclass(frozen=True)
class ImplPayload:
    """What the issue implementer writes to $IMPL_OUT: the draft PR's title and body. Its
    commits travel as a git bundle, like the fixer's. Build one with parse_impl."""

    title: str
    body: str = ""

    def to_dict(self) -> dict[str, Any]:
        return asdict(self)

    @classmethod
    def from_dict(cls, d: dict[str, Any]) -> "ImplPayload":
        return parse_impl(d)


MAX_TITLE_CHARS = 256


def parse_impl(raw: Any) -> ImplPayload:
    """Validate the implementer's $IMPL_OUT JSON: a one-line title, a body that fits."""
    if not isinstance(raw, dict):
        raise ValueError("impl must be a JSON object")
    title, body = raw.get("title"), raw.get("body") or ""
    if not isinstance(title, str) or not title.strip() or "\n" in title.strip():
        raise ValueError("impl title must be a non-empty single line")
    if len(title) > MAX_TITLE_CHARS or not isinstance(body, str) or len(body) > MAX_COMMENT_CHARS:
        raise ValueError("impl title or body is too long, or body is not a string")
    return ImplPayload(title.strip(), body.strip())


@dataclass(frozen=True)
class Draft:
    """A saved review on its way to GitHub (DESIGN.md 4.6). Mirrors the drafts table."""

    id: int
    run_id: int
    repo: str
    number: int
    commit_id: str
    body: str
    comments: tuple[DraftComment, ...]
    status: DraftStatus
    created_at: datetime
    posted_review_url: str | None = None  # the pending review's URL until I submit it
    posted_at: datetime | None = None
    review_id: int | None = None  # the GitHub review it became, tracked by id (not marker)
    event: ReviewEvent = "COMMENT"  # APPROVE only once the controller allowed the request


@dataclass(frozen=True)
class Review:
    """One PR review as GitHub lists it. state: PENDING (unsubmitted, visible only to its
    author), COMMENTED, APPROVED, CHANGES_REQUESTED, or DISMISSED."""

    id: int
    author: str
    state: str
    body: str
    html_url: str


@dataclass(frozen=True)
class ReviewThread:
    """One inline review thread, from GraphQL (REST shows no resolved state), with the
    author and body of the review its first comment belongs to."""

    id: str  # GraphQL node id, for resolveReviewThread
    is_resolved: bool
    comment_id: int  # the first comment's REST id
    path: str
    review_author: str
    review_body: str
    body: str = ""  # the first comment's


@dataclass(frozen=True)
class IssueComment:
    """One comment on an issue (the control issue, DESIGN.md 5.4)."""

    id: int
    author: str
    body: str
    html_url: str


@dataclass(frozen=True)
class RunRequest:
    """Ask the launcher for one agent run. The launcher picks the model from config by kind."""

    repo: str
    number: int
    kind: RunKind
    trigger: Trigger
    head_sha: str  # head at request time; the Job works on whatever head is current
    posting: PostingMode  # reviewer only; fixer always pushes

    @property
    def pr_url(self) -> str:
        """The PR's page, or the issue's for issue runs."""
        return item_url(self.repo, self.number, self.kind)


def item_url(repo: str, number: int, kind: RunKind) -> str:
    """A run's PR or (issue runs) issue page."""
    return f"https://github.com/{repo}/{'issues' if kind in ISSUE_KINDS else 'pull'}/{number}"


@dataclass(frozen=True)
class RunResult:
    """Outcome of one agent run; agent_run writes it as <run_dir>/result.json.

    ok is True only when claude exited 0 and a valid result line was found. When the
    Job dies without writing result.json, the launcher builds ok=False with error set.
    """

    run_id: int
    ok: bool
    outcome: Outcome | None = None
    result_line: str | None = None
    detail: str | None = None
    cost_usd: float | None = None
    transcript_path: str | None = None
    review: ReviewPayload | None = None  # set by the launcher from a reviewer's review.json
    exit_code: int | None = None
    error: str | None = None
    head_sha: str | None = None  # the commit agent_run checked out and the agent reviewed
    # Fixer: the worktree's HEAD after claude exited, when it moved past head_sha (the
    # commits are in the run's fix.bundle); fix is set by the launcher from fix.json.
    fix_commit: str | None = None
    fix: FixPayload | None = None
    # Issue runs, set by the launcher from triage.json or impl.json; the implementer's
    # commits are in fix_commit and the bundle, as the fixer's.
    triage: TriagePayload | None = None
    impl: ImplPayload | None = None

    def to_dict(self) -> dict[str, Any]:
        d = asdict(self)
        d["review"] = self.review.to_dict() if self.review else None
        d["fix"] = self.fix.to_dict() if self.fix else None
        d["triage"] = self.triage.to_dict() if self.triage else None
        d["impl"] = self.impl.to_dict() if self.impl else None
        return d

    @classmethod
    def from_dict(cls, d: dict[str, Any]) -> "RunResult":
        return cls(
            run_id=d["run_id"],
            ok=d["ok"],
            outcome=Outcome(d["outcome"]) if d.get("outcome") else None,
            result_line=d.get("result_line"),
            detail=d.get("detail"),
            cost_usd=d.get("cost_usd"),
            transcript_path=d.get("transcript_path"),
            review=ReviewPayload.from_dict(d["review"]) if d.get("review") else None,
            exit_code=d.get("exit_code"),
            error=d.get("error"),
            head_sha=d.get("head_sha"),
            fix_commit=d.get("fix_commit"),
            fix=FixPayload.from_dict(d["fix"]) if d.get("fix") else None,
            triage=TriagePayload.from_dict(d["triage"]) if d.get("triage") else None,
            impl=ImplPayload.from_dict(d["impl"]) if d.get("impl") else None,
        )


@dataclass(frozen=True)
class SandboxRequest:
    """POST body of the controller's internal sandbox API (sandbox-run -> sandbox_api).

    Sent as JSON to {JINGLES_SANDBOX_URL}/v1/exec with `Authorization: Bearer <run token>`.
    cwd is relative to the run's PR worktree and must stay inside it.
    """

    argv: tuple[str, ...]
    cwd: str = "."
    timeout_s: int | None = None  # capped at limits.test_timeout


@dataclass(frozen=True)
class SandboxResponse:
    """200 response of /v1/exec. exit_code is 124 on timeout, like coreutils timeout."""

    exit_code: int
    output: str  # combined stdout+stderr of the sandbox pod, truncated to the last 1 MiB
    timed_out: bool = False


# Labels on every Job and pod the launcher creates; deploy/ NetworkPolicies select on them.
LABEL_APP = "app.kubernetes.io/name"  # value: "jingles"
LABEL_ROLE = "jingles.io/role"  # value: "agent" | "sandbox"
LABEL_RUN_ID = "jingles.io/run-id"  # value: str(run id)


# --- Interfaces between owners ---------------------------------------------------

AlertFn = Callable[[AlertKind, str], None]
"""send_alert(kind, message): bound by the controller to chime.alerts.Alerter.send_alert."""

NotifyFn = Callable[[str], None]
"""ping(message): my PR is ready, blocked, or rejected (DESIGN.md 5.1). Bound by the
controller to chime.pings.Pinger.ping, which holds pings during quiet hours."""


class Launcher(Protocol):
    def enqueue(self, req: RunRequest) -> int:
        """Persist a queued run and return its id. Thread-safe and non-blocking."""
        ...


class GitHubAPI(Protocol):
    """Implemented by jingles.github.GitHubClient and tests' FakeGitHub."""

    def list_open_prs(self, repo: str) -> list[PRListItem]: ...

    def get_pr(self, repo: str, number: int) -> PRSnapshot: ...

    def get_pr_diff(self, repo: str, number: int) -> str: ...

    def list_issues(self, repo: str, since: datetime) -> list[IssueSnapshot]: ...

    def get_user_teams(self) -> list[str]: ...

    def post_review(
        self,
        repo: str,
        number: int,
        commit_id: str,
        body: str,
        comments: Sequence[DraftComment],
        event: ReviewEvent = "COMMENT",
    ) -> Review:
        """Submit one review, event COMMENT or APPROVE."""
        ...

    def find_review(self, repo: str, number: int, marker: str) -> Review | None:
        """My review on the PR whose last line is marker, else None."""
        ...

    def dismiss_review(self, repo: str, number: int, review_id: int, message: str) -> None:
        """Dismiss an approval; Jingles only ever dismisses its own."""
        ...

    def review_threads(self, repo: str, number: int) -> list[ReviewThread]:
        """The PR's inline review threads, with their resolved state."""
        ...

    def resolve_review_thread(self, thread_id: str) -> None: ...

    def add_reaction(
        self,
        repo: str,
        kind: Literal["comment", "review_comment"],
        comment_id: int,
        content: ReactionContent,
    ) -> None:
        """React to a PR conversation comment or an inline comment; an existing one is fine."""
        ...

    def my_pending_review(self, repo: str, number: int) -> Review | None:
        """My unsubmitted (PENDING) review on the PR; GitHub allows at most one."""
        ...

    def create_pending_review(
        self, repo: str, number: int, commit_id: str, body: str, comments: Sequence[DraftComment]
    ) -> Review:
        """Create a review with no event, so it stays PENDING until I submit it."""
        ...

    def get_review(self, repo: str, number: int, review_id: int) -> Review | None:
        """The review, or None if it no longer exists (I deleted the pending review)."""
        ...

    def delete_pending_review(self, repo: str, number: int, review_id: int) -> None:
        """Delete a pending review; one that is already gone is not an error."""
        ...

    def list_review_comments(self, repo: str, number: int, review_id: int) -> list[DraftComment]:
        """The review's inline comments (line falls back to original_line)."""
        ...

    def reply_to_review_comment(self, repo: str, number: int, comment_id: int, body: str) -> str:
        """Reply in the thread of inline comment comment_id; returns the reply's html_url."""
        ...

    def post_issue_comment(self, repo: str, number: int, body: str) -> str:
        """A PR conversation comment; returns its html_url."""
        ...

    def failed_job_logs(self, repo: str, head_sha: str) -> dict[str, str]:
        """Job name -> the tail of its log, for each failed Actions job on head_sha."""
        ...

    def rerun_failed_jobs(self, repo: str, head_sha: str) -> int:
        """Re-run the failed jobs of each failed Actions run on head_sha that has not been
        re-run yet (run_attempt 1); returns how many runs were restarted."""
        ...

    def request_review(self, repo: str, number: int, login: str) -> None:
        """Add login to the PR's requested reviewers."""
        ...

    def commit_login(self, repo: str, sha: str) -> str | None:
        """The GitHub login of the commit's author: "" when GitHub has the commit but links
        its author to no account, None when GitHub doesn't have the commit."""
        ...

    def get_discussion(self, repo: str, number: int) -> Discussion:
        """An issue's or PR's author, assignees, commenters, and (PRs) reviewers."""
        ...

    def cross_references(self, repo: str, number: int) -> list[tuple[str, int]]:
        """(repo, number) of the issues and PRs whose text references this one (timeline
        cross-referenced events), oldest first."""
        ...

    def reviewed_prs(self, repo: str, login: str) -> set[int]:
        """Numbers of the repo's PRs login reviewed (search; GitHub returns at most 1,000)."""
        ...

    def user_created_at(self, login: str) -> datetime:
        """When the GitHub account was created."""
        ...

    def approve_workflow_run(self, repo: str, run_id: int) -> None:
        """Let an Actions run that waits for a maintainer's approval start."""
        ...

    # Issues (DESIGN.md 4.9)

    def list_issue_items(self, repo: str, since: datetime | None) -> list[IssueListItem]:
        """Issues (not PRs) updated at or after since, any state; every open one if None."""
        ...

    def get_issue(self, repo: str, number: int) -> IssueDetail:
        """The issue with its comments and timeline."""
        ...

    def comment_reactions(self, repo: str, comment_id: int) -> list[tuple[str, str]]:
        """(login, content) of each reaction on an issue comment."""
        ...

    def create_issue_comment(self, repo: str, number: int, body: str) -> IssueComment:
        """Comment on an issue or PR; returns the comment."""
        ...

    def set_issue_state(
        self, repo: str, number: int, state: Literal["open", "closed"], reason: str | None = None
    ) -> None:
        """Close (reason completed or not_planned) or reopen an issue."""
        ...

    def add_assignees(self, repo: str, number: int, logins: Sequence[str]) -> tuple[str, ...]:
        """Assign logins; returns the issue's assignees after, which leave out anyone
        GitHub can't assign."""
        ...

    def default_branch(self, repo: str) -> str: ...

    def has_commits_by(self, repo: str, login: str) -> bool:
        """Whether login authored any commit on the repo's default branch."""
        ...

    def branch_sha(self, repo: str, branch: str) -> str | None:
        """The branch's head commit, or None if there is no such branch."""
        ...

    def pull_for_branch(self, repo: str, branch: str) -> str | None:
        """The html_url of an open PR from the repo's own branch, else None."""
        ...

    def create_pull(
        self, repo: str, head: str, base: str, title: str, body: str, draft: bool = True
    ) -> str:
        """Open a PR from branch head into base; returns its html_url."""
        ...

    def mark_ready_for_review(self, repo: str, number: int) -> None:
        """Take a draft PR out of draft."""
        ...
