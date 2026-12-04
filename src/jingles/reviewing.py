"""Carrying out a reviewer run's requests on GitHub (DESIGN.md 4.6).

The reviewer holds only the read-only token, so what it can't see or do itself goes
through its run dir, in the fixer's pattern (fixing.py):

- Before the run, write_review_context saves review-context.json: the head of the PR's
  latest successful review, posted or not (a run with nothing to say posts nothing, so the
  marker of the last posted review can be older), and the threads Jingles started on the
  PR with their resolved state, which REST doesn't show.
- After the run and before its draft is delivered, apply_requests checks what review.json
  asks for and does what is allowed: it resolves threads and lets a READY review post as
  an approval. Anything else is dropped and logged; the run doesn't fail over it.
- After delivery, dismiss_stale_approvals takes back Jingles' own approval of an older
  head once a review of a newer head isn't READY.

Jingles' threads are those whose first comment belongs to a review of mine that ends with
a draft marker (posting.has_marker_line), so the author's, mine, and other reviewers'
threads are never touched.
"""

import json
import logging
import re
import sqlite3
import time
from collections.abc import Callable
from pathlib import Path

from jingles import db, posting
from jingles.config import Config
from jingles.db import PRRecord, RunRecord
from jingles.github import GitHubAuthError
from jingles.jobs import REVIEW_CONTEXT_FILE
from jingles.types import (
    DraftStatus,
    GitHubAPI,
    Outcome,
    PRActivity,
    PRSnapshot,
    ReactionContent,
    ReviewThread,
    RunResult,
    checks_state,
)

log = logging.getLogger(__name__)

# A person asking for another look. Narrow on purpose: a reaction should never surprise.
_ANOTHER_LOOK = re.compile(r"\b(ptal|re-?review|take another look)\b", re.IGNORECASE)
# An optional nit's first comment (pr-reviewer.md); an open one never holds an approval.
_NIT = re.compile(r"\s*\**\s*nit\b", re.IGNORECASE)
_issue_reactions_refused = False  # logged once: the token lacks Issues write
# GitHub computes mergeable lazily, so a fresh read can say UNKNOWN; ask again this often.
MERGEABLE_RETRIES, MERGEABLE_RETRY_S = 3, 2.0


def jingles_threads(github: GitHubAPI, owner: str, repo: str, number: int) -> list[ReviewThread]:
    """The PR's review threads that a Jingles review started."""
    return [
        t
        for t in github.review_threads(repo, number)
        if t.review_author.lower() == owner.lower() and posting.has_marker_line(t.review_body)
    ]


def write_review_context(
    conn: sqlite3.Connection, github: GitHubAPI | None, owner: str, run: RunRecord, run_dir: Path
) -> None:
    """Before a reviewer run: save run_dir/review-context.json. Without github, or if the
    threads can't be read, it holds the last reviewed sha alone."""
    last = db.latest_review(conn, run.repo, run.number)
    context: dict = {"last_reviewed_sha": last.head_sha if last else None}
    if github is not None:
        try:
            threads = jingles_threads(github, owner, run.repo, run.number)
            context["threads"] = [
                {"comment_id": t.comment_id, "path": t.path, "resolved": t.is_resolved}
                for t in threads
            ]
        except Exception:
            log.warning("reading the threads of %s#%d failed", run.repo, run.number, exc_info=True)
    (run_dir / REVIEW_CONTEXT_FILE).write_text(json.dumps(context, indent=2))


def apply_requests(
    conn: sqlite3.Connection,
    cfg: Config,
    github: GitHubAPI,
    run: RunRecord,
    result: RunResult,
    draft_id: int | None,
    *,
    sleep: Callable[[float], None] = time.sleep,
) -> None:
    """For a finished reviewer run with a review: resolve the open Jingles threads it names,
    add the reactions it asks for where allowed (_reaction_target), and let its draft post
    as an approval if every condition holds; else the draft stays a COMMENT. Only in auto
    mode, and only while the run's head is still the PR head. An UNKNOWN mergeable is read
    again up to MERGEABLE_RETRIES times, sleep(MERGEABLE_RETRY_S) apart, before it blocks;
    a head that moved meanwhile blocks the approval."""
    review = result.review
    approve = draft_id is not None and review.event == "APPROVE"
    if approve and (reason := _approval_off(cfg, run, result)):
        _no_approval(run, reason)
        approve = False
    if not (approve or review.resolve or review.react):
        return
    if run.posting != "auto":  # nothing may show before I submit the pending review
        log.info("run %d: dropped resolve and react requests in manual mode", run.id)
        return
    pr = github.get_pr(run.repo, run.number)
    if pr.gh_state != "open" or pr.head_sha != run.head_sha:
        log.info("run %d: %s#%d moved on; dropped its requests", run.id, run.repo, run.number)
        return
    threads = jingles_threads(github, cfg.owner, run.repo, run.number)
    resolved = _resolve(github, run, review.resolve, threads)
    roots = {t.comment_id for t in threads}
    for comment_id, content in review.react:
        if target := _reaction_target(cfg, pr, roots, comment_id):
            _add_reaction(github, run.repo, target, content)
        else:
            log.info("run %d: %d is no comment Jingles may react to; skipped", run.id, comment_id)
    if not approve:
        return
    for _ in range(MERGEABLE_RETRIES):
        if pr.mergeable != "UNKNOWN":
            break
        sleep(MERGEABLE_RETRY_S)
        pr = github.get_pr(run.repo, run.number)
        if pr.head_sha != run.head_sha:
            _no_approval(run, "the head moved")
            return
    if reason := _blocks_approval(conn, cfg, run, pr, threads, resolved):
        _no_approval(run, reason)
    else:
        db.set_draft_event(conn, draft_id, "APPROVE")


def acknowledge_held(
    conn: sqlite3.Connection, cfg: Config, github: GitHubAPI, rec: PRRecord, snap: PRSnapshot
) -> None:
    """While a review is held for green CI (auto mode) and no run is on its way, react eyes
    once to each person's comment since the last review that asks for another look
    ("PTAL", "re-review"), so its author knows it was seen. Comments from before Jingles
    first saw the PR are left alone."""
    if rec.review_held_since is None or cfg.posting_mode(rec.author) != "auto":
        return
    if db.active_run(conn, rec.repo, rec.number):
        return
    key = db.eyes_kv_key(rec.repo, rec.number)
    last = db.latest_review(conn, rec.repo, rec.number)
    times = (rec.first_seen_at, db.get_kv_time(conn, key), last.created_at if last else None)
    since = max(t for t in times if t)
    for a in snap.activity:
        if a.kind == "review" or a.is_agent or a.is_bot or cfg.is_mine(a.author):
            continue
        if a.created_at > since and _ANOTHER_LOOK.search(a.body):
            _add_reaction(github, rec.repo, a, "eyes")
            db.set_kv_time(conn, key, a.created_at)


def dismiss_stale_approvals(
    conn: sqlite3.Connection,
    github: GitHubAPI,
    run: RunRecord,
    result: RunResult,
    draft_id: int | None,
) -> None:
    """A review of a newer head that isn't READY takes back Jingles' approvals of older
    heads, since they count toward branch protection. Only approvals Jingles posted (by the
    review ids on its drafts) that GitHub still shows as approved are dismissed."""
    if result.outcome not in (Outcome.CONTINUE, Outcome.REJECT):
        return
    stale = [
        d
        for d in db.list_drafts(conn, DraftStatus.POSTED, run.repo, run.number)
        if d.event == "APPROVE" and d.commit_id != run.head_sha and d.review_id
    ]
    if not stale:
        return
    draft = db.get_draft(conn, draft_id) if draft_id is not None else None
    link = f": {draft.posted_review_url}" if draft and draft.status == DraftStatus.POSTED else ""
    message = f"A newer commit ({run.head_sha[:7]}) isn't ready to merge yet{link}"
    for d in stale:
        review = github.get_review(run.repo, run.number, d.review_id)
        if review and review.state == "APPROVED":
            github.dismiss_review(run.repo, run.number, d.review_id, message)


# --- internals ---------------------------------------------------------------------


def _resolve(
    github: GitHubAPI, run: RunRecord, ids: tuple[int, ...], threads: list[ReviewThread]
) -> set[int]:
    """Resolve each named thread that is an open Jingles thread; returns the ids resolved."""
    open_threads = {t.comment_id: t for t in threads if not t.is_resolved}
    done = set()
    for comment_id in ids:
        if (thread := open_threads.get(comment_id)) is None:
            log.info("run %d: %d is not an open Jingles thread; not resolved", run.id, comment_id)
            continue
        github.resolve_review_thread(thread.id)
        done.add(comment_id)
    return done


def _approval_off(cfg: Config, run: RunRecord, result: RunResult) -> str | None:
    """Why the approval can't happen, from what is known without asking GitHub."""
    if not cfg.review.approve:
        return "review.approve is off"
    if result.outcome != Outcome.READY:
        return f"the verdict is {result.outcome}, not READY"
    if run.posting != "auto":
        return "manual mode leaves the event to me"
    return None


def _blocks_approval(
    conn: sqlite3.Connection,
    cfg: Config,
    run: RunRecord,
    pr: PRSnapshot,
    threads: list[ReviewThread],
    resolved: set[int],
) -> str | None:
    """Why the PR as GitHub has it now can't be approved, or None."""
    if cfg.is_mine(pr.author):
        return "GitHub refuses approving your own PR"
    if pr.held_runs:
        return "CI is waiting for a maintainer to approve its runs"
    if checks_state(pr.checks, cfg.review.ignore_checks) not in (None, "success"):
        return "CI isn't green"
    if pr.mergeable != "MERGEABLE":
        return f"mergeable is {pr.mergeable}"
    if any(
        not t.is_resolved and t.comment_id not in resolved and not _NIT.match(t.body)
        for t in threads
    ):
        return "a Jingles thread is still unresolved"
    live = (DraftStatus.POSTING, DraftStatus.POSTED)
    if any(
        d.event == "APPROVE" and d.commit_id == run.head_sha
        for d in db.list_drafts(conn, live, run.repo, run.number)
    ):
        return "this head is approved already"
    return None


def _no_approval(run: RunRecord, reason: str) -> None:
    pr = f"{run.repo}#{run.number}"
    log.info("run %d asked to approve %s; posting a comment: %s", run.id, pr, reason)


def _reaction_target(
    cfg: Config, pr: PRSnapshot, roots: set[int], comment_id: int
) -> PRActivity | None:
    """The comment a reaction may go on: a person's (not mine, an agent's, or a bot's)
    reply in a thread Jingles started, or a comment by another reviewer (anyone but the
    author), for agreement. An id that names no such comment, or two, gets none."""
    found = [a for a in pr.activity if a.id == comment_id and a.kind != "review"]
    if len(found) != 1:
        return None
    a = found[0]
    if a.is_agent or a.is_bot or cfg.is_mine(a.author):
        return None
    in_our_thread = a.kind == "review_comment" and a.reply_to in roots
    return a if in_our_thread or a.author.lower() != pr.author.lower() else None


def _add_reaction(
    github: GitHubAPI, repo: str, comment: PRActivity, content: ReactionContent
) -> None:
    """React; a token without Issues write can't react to PR conversation comments, which
    is logged once and skipped."""
    try:
        github.add_reaction(repo, comment.kind, comment.id, content)
    except GitHubAuthError:
        if comment.kind != "comment":
            raise
        global _issue_reactions_refused
        if not _issue_reactions_refused:
            _issue_reactions_refused = True
            log.warning("reacting to PR comments needs Issues write on GITHUB_TOKEN; skipped")
