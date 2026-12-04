"""Commands from comments on the control issue (DESIGN.md 5.4).

Every poll cycle the controller reads control.issue's comments with the read-only
token and acts on new ones that I wrote, one command per comment, first line
only: /pause, /resume, /digest (on demand, so the scheduled window doesn't move),
/rereview <PR url>, and /approveci <PR url> (the CI approver approves the PR's held
runs, DESIGN.md 4.8), both for watched repos only. Each is confirmed through the Chime
sender.
Anything else, and anything from anyone else, is ignored silently.

The id of the last comment looked at is kept in kv, so a restart never replays one. On
the very first poll, existing comments only set that mark.
"""

import logging
import re
import sqlite3
from collections.abc import Callable
from datetime import datetime

from jingles import db
from jingles.config import Config
from jingles.github import GitHubClient
from jingles.types import IssueComment, Launcher, RunKind, RunRequest, Trigger

log = logging.getLogger(__name__)

_PR_URL = re.compile(r"https://github\.com/([\w.-]+/[\w.-]+)/pull/(\d+)/?")
Notify = Callable[[str], None]  # DMs me through the Chime sender
# CIApprover.approve_command: approves a PR's held runs with the controller's token.
ApproveCI = Callable[[sqlite3.Connection, str, int, datetime], str]


class ControlIssue:
    def __init__(
        self,
        cfg: Config,
        github: GitHubClient,
        launcher: Launcher,
        notify: Notify,
        send_digest_now: Callable[[], None],
        approve_ci: ApproveCI | None = None,
    ) -> None:
        """github is controller.control_github's client: the read-only token, its own httpx
        client, so the control issue never sees the controller's read/write token. Without
        approve_ci (the CI approver is off), /approveci says so."""
        self._cfg = cfg
        self._github = github
        self._launcher = launcher
        self._notify = notify
        self._send_digest_now = send_digest_now
        self._approve_ci = approve_ci

    def poll_once(self, conn: sqlite3.Connection, now: datetime) -> None:
        """Handle my new comments on the control issue, oldest first."""
        issue = self._cfg.control.repo_and_number
        if issue is None:
            return
        comments = sorted(self._github.list_issue_comments(*issue), key=lambda c: c.id)
        last = db.get_kv(conn, db.KV_CONTROL_LAST_COMMENT)
        if last is None:  # first poll: don't replay history
            db.set_kv(conn, db.KV_CONTROL_LAST_COMMENT, str(comments[-1].id if comments else 0))
            return
        for c in comments:
            if c.id <= int(last):
                continue
            # Mark it first, so a command that fails is logged by the poller, not retried.
            db.set_kv(conn, db.KV_CONTROL_LAST_COMMENT, str(c.id))
            if c.author.lower() == self._cfg.owner.lower():
                self._handle(conn, c, now)

    def _handle(self, conn: sqlite3.Connection, c: IssueComment, now: datetime) -> None:
        words = (c.body.strip().splitlines() or [""])[0].split()
        cmd, args = (words[0], words[1:]) if words else ("", [])
        link = f"<{c.html_url}|your comment>"
        if cmd == "/pause":
            db.set_paused(conn, True)
            self._notify(f"Paused by {link}. Running Jobs will finish.")
        elif cmd == "/resume":
            db.set_paused(conn, False)
            self._notify(f"Resumed by {link}.")
        elif cmd == "/digest":
            self._send_digest_now()
            self._notify(f"Digest sent for {link}.")
        elif cmd == "/rereview" and len(args) == 1:
            self._notify(self._rereview(conn, args[0], link))
        elif cmd == "/approveci" and len(args) == 1:
            self._notify(self._approve(conn, args[0], link, now))

    def _watched_pr(self, url: str, what: str, link: str) -> tuple[str, int] | str:
        """(repo, number) of a PR URL in a watched repo, else the reply refusing it."""
        m = _PR_URL.fullmatch(url)
        if not m:
            return f"Not a PR URL, so no {what} for {link}."
        repo = {r.lower(): r for r in self._cfg.repos}.get(m[1].lower())
        if repo is None:
            return f"{m[1]} isn't watched, so no {what} for {link}."
        return repo, int(m[2])

    def _approve(self, conn: sqlite3.Connection, url: str, link: str, now: datetime) -> str:
        if self._approve_ci is None:
            return f"The CI approver is off, so no CI approval for {link}."
        target = self._watched_pr(url, "CI approval", link)
        if isinstance(target, str):
            return target
        return f"{self._approve_ci(conn, *target, now)} (for {link})"

    def _rereview(self, conn: sqlite3.Connection, url: str, link: str) -> str:
        target = self._watched_pr(url, "re-review", link)
        if isinstance(target, str):
            return target
        repo, number = target
        pr = db.get_pr(conn, repo, number)
        if pr is None or pr.gh_state != "open":
            return f"{repo}#{number} isn't an open PR I track, so no re-review for {link}."
        self._launcher.enqueue(
            RunRequest(
                pr.repo,
                pr.number,
                RunKind.REVIEWER,
                Trigger.MANUAL,
                pr.head_sha,
                self._cfg.posting_mode(pr.author),
            )
        )
        return f"Re-review of {pr.repo}#{pr.number} queued by {link}."
