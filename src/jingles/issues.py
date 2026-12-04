"""The issue watcher (DESIGN.md 4.9): which issue runs start, and what they start from.

Every open issue in a watched repo is a watched issue (db watched_issues). Each poll,
IssueWatcher.poll_repo lists the repo's issues updated since the last poll (the first
poll lists every open one: the backfill), fetches the changed ones in full, and starts:

- an issue reviewer for a new issue, a person's new comment, an edited title or body, a
  person reopening it, or the issue becoming unowned again (I or the last assignee was
  unassigned); on a closed issue, only for a comment after Jingles closed it (a reopen
  request);
- the issue implementer when I'm assigned (by anyone) and issues.implementer is on, or
  when someone answers the question an implementer run asked.

Jingles' own comments (an issue marker, by me) and bots' never count. Asks ("could I
assign this to you?") are followed by the controller alone: a thumbs-up or heart from the
asked person on the ask assigns them, with no agent run; a thumbs-down, or no answer
within issues.ask_timeout, starts the reviewer. A reply in the thread is a new comment.

Before an issue run's Job starts, write_issue_context fetches the issue again and writes
its issue-context.json: what Jingles already did there, the open ask, what changed since
the last run, and the default branch the agent checks out. The comments and events it
read are marked seen, and its snapshot lets issue_actions tell whether the issue moved
during the run.
"""

import hashlib
import json
import logging
import sqlite3
from datetime import UTC, datetime, timedelta
from pathlib import Path

from jingles import db
from jingles.config import Config
from jingles.db import RunRecord, WatchedIssue
from jingles.jobs import ISSUE_CONTEXT_FILE
from jingles.types import (
    AlertFn,
    GitHubAPI,
    IssueDetail,
    IssueEvent,
    IssueListItem,
    Launcher,
    RunKind,
    RunRequest,
    Trigger,
)

log = logging.getLogger(__name__)

EPOCH = datetime(1970, 1, 1, tzinfo=UTC)
LIST_OVERLAP = timedelta(minutes=2)  # re-list a little before the cursor: clocks and races
CONSENT = frozenset({"+1", "heart"})
DECLINE = frozenset({"-1"})
OWN_REOPEN_WINDOW = timedelta(minutes=5)  # a reopen by me this soon after Jingles' is Jingles'
_MOVES = frozenset({"assigned", "unassigned", "closed", "reopened"})  # events that stale a run


def body_hash(title: str, body: str) -> str:
    return hashlib.sha256(f"{title}\n{body}".encode()).hexdigest()[:16]


def is_bot(login: str) -> bool:
    return login.endswith("[bot]")


class IssueWatcher:
    def __init__(self, cfg: Config, github: GitHubAPI, launcher: Launcher, alert: AlertFn) -> None:
        self.cfg = cfg
        self.github = github
        self.launcher = launcher
        self.alert = alert

    def poll_repo(self, conn: sqlite3.Connection, repo: str, now: datetime) -> None:
        """One poll of repo's issues and open asks (module docstring)."""
        key = db.issues_cursor_kv_key(repo)
        cursor = db.get_kv_time(conn, key)
        since = cursor - LIST_OVERLAP if cursor else None
        for item in self.github.list_issue_items(repo, since):
            row = db.get_watched_issue(conn, repo, item.number)
            if row is None and item.state != "open":
                continue  # closed before Jingles saw it
            if row is None and cursor is None:
                self._backfill(conn, item, now)
            elif row is None or row.updated_at != item.updated_at:
                self._observe(conn, repo, item.number, row, now)
        db.set_kv(conn, key, now.isoformat())
        self._follow_asks(conn, repo, now)

    # --- change detection --------------------------------------------------------------

    def _backfill(self, conn: sqlite3.Connection, item: IssueListItem, now: datetime) -> None:
        """An issue open before Jingles watched the repo, from the list alone (no fetch: the
        first poll lists hundreds). With issues.backfill it gets a reviewer run behind all
        other work; without it, only its later changes start runs. Either way, assignments
        and comments from before today never start one, and the body is hashed when the
        first run (or change) reads it."""
        seen = EPOCH if self.cfg.issues.backfill else now
        row = WatchedIssue(
            repo=item.repo,
            number=item.number,
            state=item.state,
            updated_at=item.updated_at,
            seen_at=seen,
            first_seen_at=now,
            events_at=now,  # reopens from before Jingles watched never count
            implemented_at=now,
        )
        db.upsert_watched_issue(conn, row)
        skip = set(self.cfg.issues.skip_labels(item.repo))
        if self.cfg.issues.backfill and not item.locked and not (skip & set(item.labels)):
            req = RunRequest(
                item.repo, item.number, RunKind.ISSUE_REVIEWER, Trigger.BACKFILL, "", "auto"
            )
            self.launcher.enqueue(req)

    def _observe(
        self,
        conn: sqlite3.Connection,
        repo: str,
        number: int,
        row: WatchedIssue | None,
        now: datetime,
    ) -> None:
        issue = self.github.get_issue(repo, number)
        runs: list[tuple[RunKind, Trigger]] = []
        if row is None:  # a new issue: everything on it is new
            row = WatchedIssue(repo, number, issue.state, issue.updated_at, EPOCH, now)
            db.upsert_watched_issue(conn, row)
            if self._triaged(issue):
                runs.append((RunKind.ISSUE_REVIEWER, Trigger.NEW_ISSUE))
        runs += self._triggers(conn, row, issue)
        db.update_watched_issue(
            conn,
            repo,
            number,
            state=issue.state,
            updated_at=issue.updated_at,
            assignees_json=json.dumps(list(issue.assignees)),
        )
        for kind, trigger in runs:
            self._enqueue(kind, issue, trigger)

    def _triaged(self, issue: IssueDetail) -> bool:
        """Whether the issue reviewer looks at the issue at all."""
        skip = set(self.cfg.issues.skip_labels(issue.repo))
        return not issue.locked and not (skip & set(issue.labels))

    def _triggers(
        self, conn: sqlite3.Connection, row: WatchedIssue, issue: IssueDetail
    ) -> list[tuple[RunKind, Trigger]]:
        """The runs the issue's changes since the row call for, at most one per kind."""
        me = self.cfg.owner.lower()
        human = [
            c
            for c in issue.comments
            if c.created_at > row.seen_at
            and not c.is_agent
            and not c.is_bot
            and not is_bot(c.author)
        ]
        events = [e for e in issue.events if e.created_at > row.seen_at]
        runs: dict[RunKind, Trigger] = {}
        if issue.state == "closed":
            if row.closed_by_jingles and human:  # perhaps asking Jingles to reopen it
                runs[RunKind.ISSUE_REVIEWER] = Trigger.HUMAN_COMMENT
            return list(runs.items())

        assigned_me = [
            e
            for e in issue.events
            if e.event == "assigned"
            and e.assignee.lower() == me
            and e.created_at > (row.implemented_at or EPOCH)
        ]
        mine = me in map(str.lower, issue.assignees)
        unclaimed = not issue.open_prs and not row.pr_url
        if self.cfg.issues.implementer and assigned_me and mine and unclaimed:
            runs[RunKind.ISSUE_IMPLEMENTER] = Trigger.ASSIGNED
            db.update_watched_issue(
                conn, row.repo, row.number, implemented_at=assigned_me[-1].created_at
            )
        answers = [c for c in human if row.question_at and c.created_at > row.question_at]
        if answers and me in map(str.lower, issue.assignees):
            runs[RunKind.ISSUE_IMPLEMENTER] = Trigger.HUMAN_COMMENT
            db.update_watched_issue(conn, row.repo, row.number, question_at=None)
            human = [c for c in human if c not in answers]

        if not self._triaged(issue):
            return list(runs.items())
        counted = row.events_at or row.seen_at
        reopened = [
            e
            for e in issue.events
            if e.event == "reopened" and e.created_at > counted and not self._own_reopen(row, e)
        ]
        if issue.events:  # count each reopen once, even if its run hasn't started yet
            latest = max(e.created_at for e in issue.events)
            db.update_watched_issue(conn, row.repo, row.number, events_at=max(latest, counted))
        if reopened:
            db.update_watched_issue(
                conn,
                row.repo,
                row.number,
                human_reopens=row.human_reopens + len(reopened),
                closed_by_jingles=False,
            )
            runs[RunKind.ISSUE_REVIEWER] = Trigger.STATE_CHANGE
        elif human:
            runs[RunKind.ISSUE_REVIEWER] = Trigger.HUMAN_COMMENT
        elif any(e.event == "unassigned" for e in events) and not issue.assignees:
            runs[RunKind.ISSUE_REVIEWER] = Trigger.STATE_CHANGE
        elif row.body_hash and row.body_hash != body_hash(issue.title, issue.body):
            runs[RunKind.ISSUE_REVIEWER] = Trigger.ISSUE_EDITED
        return list(runs.items())

    def _own_reopen(self, row: WatchedIssue, event: IssueEvent) -> bool:
        """Jingles reopens as me: my reopen right after Jingles reopened it is Jingles'."""
        if event.actor.lower() != self.cfg.owner.lower() or row.jingles_reopened_at is None:
            return False
        return abs(event.created_at - row.jingles_reopened_at) <= OWN_REOPEN_WINDOW

    def _enqueue(self, kind: RunKind, issue: IssueDetail, trigger: Trigger) -> None:
        if kind == RunKind.ISSUE_IMPLEMENTER and not self.cfg.issues.implementer:
            return
        self.launcher.enqueue(RunRequest(issue.repo, issue.number, kind, trigger, "", "auto"))

    # --- asks ----------------------------------------------------------------------

    def _follow_asks(self, conn: sqlite3.Connection, repo: str, now: datetime) -> None:
        """A thumbs-up or heart from the asked person assigns them; a thumbs-down, or no
        answer within issues.ask_timeout, brings the reviewer back."""
        for ask in db.list_issue_asks(conn, repo, outcome="open"):
            row = db.get_watched_issue(conn, repo, ask.number)
            if row is None or row.state != "open":  # closed meanwhile: nothing to take
                db.settle_issue_ask(conn, ask.id, "lapsed", now)
                continue
            reactions = {
                content
                for login, content in self.github.comment_reactions(repo, ask.comment_id)
                if login.lower() == ask.login.lower()
            }
            if reactions & CONSENT:
                assignees = self.github.add_assignees(repo, ask.number, [ask.login])
                if ask.login.lower() in map(str.lower, assignees):
                    db.settle_issue_ask(conn, ask.id, "accepted", now)
                    url = f"https://github.com/{repo}/issues/{ask.number}"
                    db.add_issue_action(
                        conn,
                        repo,
                        ask.number,
                        ask.run_id,
                        "assign",
                        f"Assigned {ask.login}, who agreed.",
                        url,
                        now,
                    )
                else:  # GitHub can't assign them (not a collaborator, never commented)
                    db.settle_issue_ask(conn, ask.id, "unassignable", now)
                    self._wake(conn, repo, ask.number, Trigger.FOLLOW_UP)
            elif reactions & DECLINE:
                db.settle_issue_ask(conn, ask.id, "declined", now)
                self._wake(conn, repo, ask.number, Trigger.ASK_DECLINED)
            elif now - ask.asked_at >= self.cfg.issues.ask_timeout:
                db.settle_issue_ask(conn, ask.id, "lapsed", now)
                self._wake(conn, repo, ask.number, Trigger.ASK_LAPSED)

    def _wake(self, conn: sqlite3.Connection, repo: str, number: int, trigger: Trigger) -> None:
        row = db.get_watched_issue(conn, repo, number)
        if row and row.state == "open":
            req = RunRequest(repo, number, RunKind.ISSUE_REVIEWER, trigger, "", "auto")
            self.launcher.enqueue(req)


# --- the run's context -------------------------------------------------------------


def write_issue_context(
    conn: sqlite3.Connection,
    cfg: Config,
    github: GitHubAPI,
    run: RunRecord,
    run_dir: Path,
    now: datetime,
) -> bool:
    """Before an issue run starts: write run_dir/issue-context.json from a fresh read of the
    issue, and mark what it read as seen. False when the run is no longer needed: the issue
    closed (unless Jingles closed it, and someone may be asking to reopen it), or, for the
    implementer, I'm no longer assigned."""
    issue = github.get_issue(run.repo, run.number)
    row = db.get_watched_issue(conn, run.repo, run.number)
    if row is None:  # a manual run on an issue the watcher hasn't seen
        row = WatchedIssue(run.repo, run.number, issue.state, issue.updated_at, EPOCH, now)
        db.upsert_watched_issue(conn, row)
    me = cfg.owner.lower()
    mine = me in map(str.lower, issue.assignees)
    if issue.state == "closed" and not (
        run.kind == RunKind.ISSUE_REVIEWER and row.closed_by_jingles
    ):
        return False
    if run.kind == RunKind.ISSUE_IMPLEMENTER and not mine:
        return False
    asks = db.list_issue_asks(conn, run.repo, run.number)
    open_ask = next((a for a in asks if a.outcome == "open"), None)
    ask_reactions = []
    if open_ask:
        ask_reactions = [
            content
            for login, content in github.comment_reactions(run.repo, open_ask.comment_id)
            if login.lower() == open_ask.login.lower()
        ]
    latest = max(
        [c.created_at for c in issue.comments] + [e.created_at for e in issue.events], default=EPOCH
    )
    context = {
        "issue": {
            "repo": issue.repo,
            "number": issue.number,
            "url": issue.url,
            "state": issue.state,
            "author": issue.author,
            "title": issue.title,
        },
        "default_branch": github.default_branch(run.repo),
        "me": cfg.owner,
        "assignees": list(issue.assignees),
        "assigned_to_me": mine,
        "linked_open_prs": [f"{r}#{n}" for r, n in issue.open_prs],
        "jingles_comments": [
            {"id": c.id, "at": c.created_at.isoformat()} for c in issue.comments if c.is_agent
        ],
        "closed_by_jingles": row.closed_by_jingles,
        "reopened_by_people": row.human_reopens,
        "open_ask": None
        if open_ask is None
        else {
            "login": open_ask.login,
            "comment_id": open_ask.comment_id,
            "asked_at": open_ask.asked_at.isoformat(),
            "their_reactions": ask_reactions,
        },
        "past_asks": [
            {"login": a.login, "outcome": a.outcome} for a in asks if a.outcome != "open"
        ],
        "since_last_run": {
            "comments": [
                c.id for c in issue.comments if c.created_at > row.seen_at and not c.is_agent
            ],
            "edited": bool(row.body_hash) and row.body_hash != body_hash(issue.title, issue.body),
            "events": [
                {"event": e.event, "actor": e.actor, "at": e.created_at.isoformat()}
                for e in issue.events
                if e.created_at > row.seen_at
            ],
        },
        "implementer": {"question_open": row.question_at is not None, "pr_url": row.pr_url},
        # issue_actions compares these with GitHub after the run: did the issue move?
        "snapshot": {
            "latest_at": latest.isoformat(),
            "body_hash": body_hash(issue.title, issue.body),
            "state": issue.state,
        },
    }
    (run_dir / ISSUE_CONTEXT_FILE).write_text(json.dumps(context, indent=2))
    db.update_watched_issue(
        conn,
        run.repo,
        run.number,
        seen_at=max(latest, row.seen_at),
        body_hash=body_hash(issue.title, issue.body),
        updated_at=issue.updated_at,
        state=issue.state,
    )
    return True


def read_context(run_dir: Path) -> dict:
    return json.loads((run_dir / ISSUE_CONTEXT_FILE).read_text())


def issue_moved(context: dict, issue: IssueDetail) -> bool:
    """Whether a person commented, an event happened, or the text changed on the issue
    since the run's context was written (Jingles' own comments don't count)."""
    snap = context["snapshot"]
    since = datetime.fromisoformat(snap["latest_at"])
    newer = [c for c in issue.comments if c.created_at > since and not c.is_agent]
    events = [e for e in issue.events if e.created_at > since and e.event in _MOVES]
    return bool(newer or events) or snap["body_hash"] != body_hash(issue.title, issue.body)
