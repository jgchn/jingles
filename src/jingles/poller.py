"""GitHub poller (owner: core): every 60s, fetch watched repos and feed the state machine."""

import logging
import sqlite3
import threading
from collections.abc import Iterator
from contextlib import contextmanager
from datetime import datetime, timedelta
from pathlib import Path

from jingles import db, handoff, posting, reviewing, statemachine
from jingles.assigner import Assigner
from jingles.ci_approver import CIApprover
from jingles.config import Config
from jingles.control import ControlIssue
from jingles.github import GitHubAuthError, GitHubError
from jingles.issues import IssueWatcher
from jingles.types import AlertFn, AlertKind, GitHubAPI, Launcher, NotifyFn, PRListItem, utcnow

log = logging.getLogger(__name__)

TEAMS_TTL = timedelta(hours=24)
FAILURES_BEFORE_ALERT = 3  # consecutive failed cycles of one PR or repo before a POLLER alert
FIRST_ISSUES_WINDOW = timedelta(days=1)  # without a digest yet, backfill one day of issues


class Poller:
    def __init__(
        self,
        cfg: Config,
        db_path: Path,
        github: GitHubAPI,
        launcher: Launcher,
        alert: AlertFn,
        control: ControlIssue | None = None,
        notify: NotifyFn | None = None,
        assigner: Assigner | None = None,
        ci_approver: CIApprover | None = None,
        issues: IssueWatcher | None = None,
    ) -> None:
        """notify gets the state machine's pings about my PRs (chime.pings.Pinger.ping)."""
        self._cfg = cfg
        self._issues = issues
        self._assigner = assigner
        self._ci_approver = ci_approver
        self._notify = notify
        self._control = control
        self._db_path = db_path
        self._github = github
        self._launcher = launcher
        self._alert = alert
        # In memory on purpose: after a restart every PR is refetched once (cheap with ETags).
        self._seen_updated: dict[tuple[str, int], datetime] = {}
        self._issues_since: dict[str, datetime] = {}
        self._failures: dict[str, int] = {}  # consecutive non-GitHub failures by PR or repo

    def poll_once(self) -> None:
        """One cycle over cfg.repos.

        - Refresh my teams (db.replace_teams) when older than 24h.
        - list_open_prs; get_pr only for PRs whose head sha or updated_at differs from the
          db row, plus my open PRs, PRs whose review waits for green CI, and PRs whose
          CI waits for approval every cycle (checks and mergeable change without
          updated_at).
        - Re-fetch db rows still open on GitHub's list but missing from it (closed/merged).
        - statemachine.observe() each fetched snapshot, then reviewing.acknowledge_held,
          then (with the issue watcher) handoff.hand_off for the implementer's drafts.
        - list_issues since the last cycle; db.upsert_issue each.
        - posting.sync_drafts: follow pending reviews, retry drafts not on GitHub yet.
        - With an assigner, decide its candidates in each repo after observing it (4.7),
          then with a CI approver its candidates (4.8), then with the issue watcher the
          repo's changed issues and open asks (4.9).
        - statemachine.sweep_dormant(), then the control issue's new commands.
        GitHubAuthError -> alert(AlertKind.GITHUB_AUTH, ...); other GitHubError ->
        alert(AlertKind.GITHUB_ERROR, ...); any other exception for a PR or repo is logged,
        and alert(AlertKind.POLLER, ...) once it fails FAILURES_BEFORE_ALERT cycles in a
        row. One PR or repo failing doesn't stop the others or the dormancy sweep.
        """
        # One connection per call: run_forever runs on a different thread than __init__.
        conn = db.connect(self._db_path)
        try:
            now = utcnow()
            teams = self._teams(conn, now)
            for repo in self._cfg.repos:
                with self._guard(repo):
                    self._poll_repo(conn, repo, teams, now)
            with self._guard("dormancy sweep"):
                statemachine.sweep_dormant(conn, self._cfg, now)
            if self._control:
                with self._guard("control issue"):
                    self._control.poll_once(conn, now)
        finally:
            conn.close()

    def run_forever(self, stop: threading.Event, interval_s: float = 60) -> None:
        """Call poll_once every interval_s until stop is set; never raises."""
        while not stop.is_set():
            try:
                self.poll_once()
            except Exception:  # keep polling through bugs and db hiccups
                log.exception("poll cycle failed")
            stop.wait(interval_s)

    # --- internals -----------------------------------------------------------------

    def _teams(self, conn: sqlite3.Connection, now: datetime) -> list[str]:
        refreshed = db.teams_refreshed_at(conn)
        if refreshed is None or now - refreshed >= TEAMS_TTL:
            try:
                db.replace_teams(conn, self._github.get_user_teams(), now)
            except GitHubError as e:
                self._report("teams", e)  # keep using the cached list
        return db.list_teams(conn)

    def _poll_repo(
        self, conn: sqlite3.Connection, repo: str, teams: list[str], now: datetime
    ) -> None:
        listed = {item.number: item for item in self._github.list_open_prs(repo)}
        gone = [
            pr.number for pr in db.list_prs(conn, repo, open_only=True) if pr.number not in listed
        ]
        to_fetch = [n for n, item in listed.items() if self._needs_fetch(conn, item)] + gone
        for number in to_fetch:
            with self._guard(f"{repo}#{number}", auth_stops_repo=True):
                snap = self._github.get_pr(repo, number)
                rec = statemachine.observe(
                    conn, self._cfg, snap, teams, self._launcher, now, self._notify
                )
                self._seen_updated[(repo, number)] = snap.updated_at
                reviewing.acknowledge_held(conn, self._cfg, self._github, rec, snap)
                if self._issues:
                    handoff.hand_off(conn, self._cfg, self._github, rec, snap, self._notify, now)
        if self._assigner:
            for pr in self._assigner.candidates(conn, repo):
                with self._guard(f"{repo}#{pr.number} assigner", auth_stops_repo=True):
                    self._assigner.decide(conn, pr, teams, now)
        if self._ci_approver:
            for pr in self._ci_approver.candidates(conn, repo, now):
                with self._guard(f"{repo}#{pr.number} CI approver", auth_stops_repo=True):
                    self._ci_approver.decide(conn, pr, now)
        if self._issues:
            with self._guard(f"{repo} issues", auth_stops_repo=True):
                self._issues.poll_repo(conn, repo, now)
        self._poll_issues(conn, repo, now)
        with self._guard(f"{repo} drafts", auth_stops_repo=True):
            posting.sync_drafts(conn, self._github, repo, now)

    def _needs_fetch(self, conn: sqlite3.Connection, item: PRListItem) -> bool:
        if self._cfg.is_mine(item.author):
            return True
        row = db.get_pr(conn, item.repo, item.number)
        seen = self._seen_updated.get((item.repo, item.number))
        if row is None or row.review_held_since is not None:  # CI moves without updated_at
            return True
        in_scope = self._cfg.ci_approver.scope == "all" or row.review_requested_ever
        if self._ci_approver and in_scope and row.checks_state == "awaiting_approval":
            return True  # so is approving it
        return row.head_sha != item.head_sha or seen != item.updated_at

    def _poll_issues(self, conn: sqlite3.Connection, repo: str, now: datetime) -> None:
        since = self._issues_since.get(repo) or (
            db.get_kv_time(conn, db.KV_LAST_DIGEST_AT) or now - FIRST_ISSUES_WINDOW
        )
        for issue in self._github.list_issues(repo, since):
            db.upsert_issue(conn, issue, now)
        self._issues_since[repo] = now  # only after success, so a failed cycle is retried

    @contextmanager
    def _guard(self, where: str, auth_stops_repo: bool = False) -> Iterator[None]:
        """Report and swallow a failure of one PR, repo, or step. With auth_stops_repo,
        GitHubAuthError propagates to the repo's guard: a bad token fails the rest too."""
        try:
            yield
        except GitHubAuthError as e:
            if auth_stops_repo:
                raise
            self._report(where, e)
        except GitHubError as e:
            self._report(where, e)
        except Exception as e:
            log.exception("polling %s failed", where)
            count = self._failures[where] = self._failures.get(where, 0) + 1
            if count >= FAILURES_BEFORE_ALERT:  # the Alerter sends at most one an hour
                self._alert(AlertKind.POLLER, f"Polling {where} failed {count} times: {e!r}")
        else:
            self._failures.pop(where, None)

    def _report(self, where: str, e: GitHubError) -> None:
        log.warning("GitHub error at %s: %s", where, e)
        if isinstance(e, GitHubAuthError):
            self._alert(AlertKind.GITHUB_AUTH, f"GitHub auth failed ({where}): {e}")
        else:
            self._alert(AlertKind.GITHUB_ERROR, f"GitHub error ({where}): {e}")
