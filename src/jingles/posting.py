"""Getting saved reviews onto GitHub (DESIGN.md 4.6).

Only the controller writes to GitHub, with its read/write token (mine). A reviewer run's
validated review is saved as a draft, then delivered by posting mode:

- manual: publish_pending creates it as my PENDING review (no event), which only I can
  see until I submit it from the PR's Files tab. GitHub allows one pending review per
  user per PR, so an older agent pending review (a stored review id, or a body whose last
  line is a Jingles marker) is deleted first and its draft superseded. My own pending
  review is never touched: the draft waits and is retried on the next poll.
- auto: post_draft posts it as a submitted COMMENT review, or APPROVE where reviewing.py
  allowed the agent's request. A post whose outcome is unknown (timeout, crash) is looked
  up by its marker instead of sent twice.

Each poll, sync_drafts follows the pending reviews by id (I may edit the body and its
marker): submitted means posted, with feedback for agent comments I deleted (bad) or
edited (edited) first; gone means discarded.

Every body ends with the draft's marker, `<!-- pr-reviewer sha=... draft=N -->`, built
here from the draft alone, and every HTML comment is stripped from the body and each
inline comment first (strip_comments), so agent text can never carry a marker.
"""

import logging
import re
import sqlite3
from collections.abc import Iterator, Sequence
from dataclasses import replace
from datetime import datetime

from jingles import db
from jingles.github import GitHubError, ends_with_line
from jingles.types import (
    Draft,
    DraftComment,
    DraftStatus,
    GitHubAPI,
    PostingMode,
    Review,
    split_agent_marker,
)

log = logging.getLogger(__name__)

_COMMENT_RE = re.compile(r"<!--.*?-->", re.DOTALL)
_MARKER_LINE_RE = re.compile(r"<!-- pr-reviewer sha=\S+ draft=\d+ -->")
_REJECTED = (400, 422)  # GitHub refused the review itself; retrying can't help
LIVE = (DraftStatus.PENDING, DraftStatus.WAITING, DraftStatus.ON_GITHUB)


def marker(draft: Draft) -> str:
    """The draft's hidden marker, from its commit_id and id only."""
    return f"<!-- pr-reviewer sha={draft.commit_id} draft={draft.id} -->"


def has_marker_line(body: str) -> bool:
    """True if body's last line is a Jingles draft marker (any draft's)."""
    lines = body.rstrip().splitlines()
    return bool(lines) and _MARKER_LINE_RE.fullmatch(lines[-1]) is not None


def strip_comments(text: str) -> str:
    """text without HTML comments or stray `<!--`/`-->`. Removing one can join the pieces
    around it into a new one, so it repeats until nothing changes; the result never
    contains `<!--`, so it can't carry or hide a marker."""
    while True:
        prev = text
        text = _COMMENT_RE.sub("", text).replace("<!--", "").replace("-->", "")
        if text == prev:
            return text


def review_body(draft: Draft) -> str:
    """The draft's body without its agent marker, through strip_comments, followed by the
    draft's own marker as its last line."""
    text = strip_comments(split_agent_marker(draft.body)[0]).strip()
    return f"{text}\n\n{marker(draft)}" if text else marker(draft)


def clean_comments(comments: Sequence[DraftComment]) -> list[DraftComment]:
    """Inline comments with strip_comments applied to each body."""
    return [replace(c, body=strip_comments(c.body)) for c in comments]


def deliver_draft(
    conn: sqlite3.Connection, github: GitHubAPI, draft: Draft, mode: PostingMode, now: datetime
) -> None:
    """Put a pending or waiting draft on GitHub the way its run's posting mode says."""
    if mode == "auto":
        post_draft(conn, github, draft, now)
    else:
        publish_pending(conn, github, draft)


def publish_pending(
    conn: sqlite3.Connection, github: GitHubAPI, draft: Draft
) -> DraftStatus | None:
    """Manual mode: create the draft as my pending review. Returns the new status, or None
    if the draft wasn't pending or waiting (someone else claimed it).

    A failed attempt is retried on the next poll; if its outcome was unknown, the retry
    finds the pending review by this draft's marker and adopts it instead of making another.
    """
    if not db.claim_draft_for_posting(conn, draft.id):
        return None
    body, comments = review_body(draft), clean_comments(draft.comments)
    try:
        review = github.my_pending_review(draft.repo, draft.number)
        if review and not ends_with_line(review.body, marker(draft)) and _is_agents(conn, review):
            github.delete_pending_review(draft.repo, draft.number, review.id)
            if old := db.get_draft_by_review_id(conn, review.id):
                db.mark_draft_superseded(conn, old.id)
            review = None
        if review and not ends_with_line(review.body, marker(draft)):
            db.mark_draft_waiting(conn, draft.id)  # my own pending review; never touched
            return DraftStatus.WAITING
        review = review or github.create_pending_review(
            draft.repo, draft.number, draft.commit_id, body, comments
        )
    except Exception as e:
        _failed(conn, draft, e)
        raise
    db.mark_draft_on_github(conn, draft.id, review.id, review.html_url, body, comments)
    return DraftStatus.ON_GITHUB


def post_draft(
    conn: sqlite3.Connection, github: GitHubAPI, draft: Draft, now: datetime
) -> str | None:
    """Auto mode: claim the draft and post it as one review at draft.commit_id, with the
    draft's event (COMMENT, or APPROVE where reviewing.py allowed it); returns the review
    URL, or None if the draft wasn't pending.

    If GitHub refuses the review, the draft is rejected; on another 4xx it is released for
    the next poll. If the outcome is unknown (timeout, 5xx), GitHub is checked for the
    marker first: found means posted, and not found or unknown keeps it from going twice.
    """
    if not db.claim_draft_for_posting(conn, draft.id):
        return None
    body, comments = review_body(draft), clean_comments(draft.comments)
    try:
        review = github.post_review(
            draft.repo, draft.number, draft.commit_id, body, comments, draft.event
        )
    except Exception as e:
        status = e.status if isinstance(e, GitHubError) else None
        if status is not None and status < 500:
            _failed(conn, draft, e)
        elif url := _settle(conn, github, draft, body, comments, now):
            return url
        raise
    db.mark_draft_posted(conn, draft.id, review.html_url, body, comments, now, review.id)
    return review.html_url


def sync_drafts(conn: sqlite3.Connection, github: GitHubAPI, repo: str, now: datetime) -> None:
    """Each poll, for repo's live drafts, oldest first: drop those whose PR closed, follow
    the pending reviews on GitHub, and retry the ones not up yet (pending or waiting). An
    approval retried after the PR's head moved goes up as a comment instead."""
    for draft in reversed(db.list_drafts(conn, LIVE, repo=repo)):
        pr = db.get_pr(conn, draft.repo, draft.number)
        if pr is None or pr.gh_state != "open":
            db.mark_draft_discarded(conn, draft.id)
        elif draft.status is DraftStatus.ON_GITHUB:
            _follow(conn, github, draft, now)
        else:
            if draft.event == "APPROVE" and pr.head_sha != draft.commit_id:
                db.set_draft_event(conn, draft.id, "COMMENT")
                draft = replace(draft, event="COMMENT")
            run = db.get_run(conn, draft.run_id)
            deliver_draft(conn, github, draft, run.posting if run else "manual", now)


def reconcile_posting(conn: sqlite3.Connection, github: GitHubAPI, now: datetime) -> None:
    """At startup, release drafts a crash left HELD (db.release_held_drafts), and settle
    those it left in POSTING: auto ones by looking for their marker, manual ones by
    releasing them (the retry adopts a pending review it made)."""
    if held := db.release_held_drafts(conn):
        log.info("released %d held drafts", held)
    for draft in db.list_drafts(conn, DraftStatus.POSTING):
        run = db.get_run(conn, draft.run_id)
        if run and run.posting == "auto":
            _settle(conn, github, draft, review_body(draft), clean_comments(draft.comments), now)
        else:
            db.release_draft(conn, draft.id)


def comment_feedback(
    sent: Sequence[DraftComment], submitted: Sequence[DraftComment]
) -> Iterator[tuple[DraftComment, str]]:
    """(agent comment, "bad" or "edited") for each sent comment that I deleted, or whose
    text I changed, before submitting. Comments match by path and line (or position)."""
    left = list(submitted)
    for c in sent:
        here = [g for g in left if _same_spot(c, g)]
        same = next((g for g in here if g.body.strip() == c.body.strip()), None)
        match = same or (here[0] if here else None)
        if match is None:
            yield c, "bad"
            continue
        left.remove(match)
        if same is None:
            yield c, "edited"


# --- internals ---------------------------------------------------------------------


def _is_agents(conn: sqlite3.Connection, review: Review) -> bool:
    return db.get_draft_by_review_id(conn, review.id) is not None or has_marker_line(review.body)


def _failed(conn: sqlite3.Connection, draft: Draft, e: Exception) -> None:
    """After a failed attempt: a refused review is final, anything else is retried."""
    if isinstance(e, GitHubError) and e.status in _REJECTED:
        db.mark_draft_rejected(conn, draft.id)
    else:
        db.release_draft(conn, draft.id)


def _follow(conn: sqlite3.Connection, github: GitHubAPI, draft: Draft, now: datetime) -> None:
    """A draft on GitHub as my pending review: did I submit it, delete it, or neither?"""
    review = github.get_review(draft.repo, draft.number, draft.review_id)
    if review is None:
        db.mark_draft_discarded(conn, draft.id)
    elif review.state != "PENDING":
        submitted = github.list_review_comments(draft.repo, draft.number, review.id)
        if db.mark_draft_submitted(conn, draft.id, review.html_url, now):
            for c, signal in comment_feedback(draft.comments, submitted):
                db.add_finding_feedback(
                    conn,
                    draft.repo,
                    draft.number,
                    c.body,
                    signal,
                    "pending_review",
                    now,
                    run_id=draft.run_id,
                    draft_id=draft.id,
                    path=c.path,
                    line=c.line,
                )


def _same_spot(sent: DraftComment, got: DraftComment) -> bool:
    if sent.path != got.path:
        return False
    return got.line == sent.line if sent.line is not None else got.position == sent.position


def _settle(
    conn: sqlite3.Connection,
    github: GitHubAPI,
    draft: Draft,
    body: str,
    comments: Sequence[DraftComment],
    now: datetime,
) -> str | None:
    """For an auto draft in POSTING: mark it posted if GitHub has its marker, else release
    it. If GitHub can't be asked, it stays POSTING until the next startup."""
    try:
        review = github.find_review(draft.repo, draft.number, marker(draft))
    except Exception:
        log.exception("can't tell whether draft %d was posted; it stays claimed", draft.id)
        return None
    if review is None:
        db.release_draft(conn, draft.id)
        return None
    url = review.html_url or f"https://github.com/{draft.repo}/pull/{draft.number}"
    db.mark_draft_posted(conn, draft.id, url, body, list(comments), now, review.id)
    return url
