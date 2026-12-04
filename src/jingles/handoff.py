"""Handing the issue implementer's draft PRs to people (DESIGN.md 4.9).

The implementer opens its PRs as drafts from jingles/issue-<n> branches, and the PR
reviewer and fixer loop runs on them like any PR of mine: my self-review, the fixer's
answer, again, as many rounds as it takes. Once the self-review of the current head says
READY, CI is green (or there is none, review.ignore_checks aside), and GitHub reports no
conflict, the poller hands the PR off: the controller marks it ready for review and
requests up to issues.reviewers people, chosen from evidence rather than by a model:
CODEOWNERS users of the changed paths, then the authors of the lines it changes, then the
issue's author; never me or a bot. Chime tells me whom it asked, in place of the ready
ping. Each head is handed off once (a kv stamp), and a person GitHub won't request (not a
collaborator) is skipped. My own drafts are never touched.
"""

import logging
import re
import sqlite3
from datetime import datetime

from jingles import db
from jingles.config import Config
from jingles.db import PRRecord
from jingles.github import GitHubAuthError, GitHubError
from jingles.types import GitHubAPI, NotifyFn, Outcome, PRSnapshot

log = logging.getLogger(__name__)

BRANCH = re.compile(r"^jingles/issue-([1-9][0-9]{0,9})$")
MARKER = "<!-- issue-implementer"


def issue_number(snap: PRSnapshot) -> int | None:
    """The issue a Jingles implementer PR is for, from its branch; None for other PRs."""
    m = BRANCH.match(snap.head_ref)
    return int(m[1]) if m and snap.head_repo == snap.repo else None


def is_jingles_draft(cfg: Config, pr: PRRecord) -> bool:
    """A draft of mine the implementer opened (its body carries the implementer's marker):
    the ready ping is left to hand_off."""
    return cfg.issues.hand_off and pr.is_draft and cfg.is_mine(pr.author) and MARKER in pr.body


def hand_off(
    conn: sqlite3.Connection,
    cfg: Config,
    github: GitHubAPI,
    rec: PRRecord,
    snap: PRSnapshot,
    notify: NotifyFn | None,
    now: datetime,
) -> list[str] | None:
    """Mark a ready implementer draft ready for review and request its reviewers (module
    docstring). Returns who was requested, or None when it isn't time."""
    number = issue_number(snap)
    if not cfg.issues.hand_off or number is None or not is_jingles_draft(cfg, rec):
        return None
    if snap.gh_state != "open" or rec.checks_state not in (None, "success"):
        return None
    if snap.mergeable != "MERGEABLE":
        return None
    review = db.latest_review(conn, rec.repo, rec.number)
    if review is None or review.outcome != Outcome.READY or review.head_sha != snap.head_sha:
        return None
    key = db.ping_kv_key("handoff", rec.repo, rec.number)
    if db.get_kv(conn, key) == snap.head_sha:
        return None
    from jingles import assigner  # here: assigner imports statemachine, which imports this

    candidates = assigner.reviewer_candidates(cfg, conn, github, snap, now)
    try:
        candidates.append(github.get_issue(rec.repo, number).author.lower())
    except GitHubAuthError:
        raise
    except GitHubError as e:
        log.warning("hand-off of %s#%s: no issue author: %s", rec.repo, rec.number, e)
    me = cfg.owner.lower()
    candidates = [
        c for c in dict.fromkeys(candidates) if c != me and not c.endswith("[bot]") and c != "ghost"
    ]
    github.mark_ready_for_review(rec.repo, rec.number)
    requested: list[str] = []
    for login in candidates:
        if len(requested) >= cfg.issues.reviewers:
            break
        try:
            github.request_review(rec.repo, rec.number, login)
        except GitHubAuthError:
            raise
        except GitHubError as e:  # 422: not a collaborator GitHub can request
            log.info("hand-off of %s#%s: can't request %s: %s", rec.repo, rec.number, login, e)
            continue
        requested.append(login)
    db.set_kv(conn, key, snap.head_sha)
    # Undrafting would read as a STATE_CHANGE next poll (a re-review of this head), and
    # this hand-off replaces the ready ping.
    db.update_pr(conn, rec.repo, rec.number, is_draft=False)
    db.set_kv(conn, db.ping_kv_key("ready", rec.repo, rec.number), snap.head_sha)
    who = ", ".join(f"@{r}" for r in requested) or "nobody (no candidate GitHub would request)"
    summary = f"Marked the draft PR ready for review and requested {who}."
    db.add_issue_action(conn, rec.repo, number, None, "ready", summary, snap.url, now)
    if notify:
        notify(f":white_check_mark: Ready for review, requested {who}: <{snap.url}|{snap.title}>")
    return requested
