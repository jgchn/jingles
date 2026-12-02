"""Posting saved reviews to GitHub (DESIGN.md 4.6 and 6.1.1).

Only the controller posts, with its read/write token: on my click in `manual` mode (web)
or right after the run in `auto` mode (launcher). Agents never hold a token that can
write. Each posted body ends with the draft's marker, `<!-- pr-reviewer sha=... draft=N -->`,
so a post whose outcome is unknown (timeout, crash) is looked up instead of sent twice. The
marker is built here from the draft alone, and every HTML comment is stripped from the
body and from each inline comment first (strip_comments), so agent-written text can never
carry a marker (its own or another draft's).
"""

import logging
import re
import sqlite3
from collections.abc import Sequence
from dataclasses import replace
from datetime import datetime

from jingles import db
from jingles.github import GitHubError
from jingles.types import Draft, DraftComment, DraftStatus, GitHubAPI, split_agent_marker

log = logging.getLogger(__name__)

_COMMENT_RE = re.compile(r"<!--.*?-->", re.DOTALL)


def marker(draft: Draft) -> str:
    """The draft's hidden marker, from its commit_id and id only."""
    return f"<!-- pr-reviewer sha={draft.commit_id} draft={draft.id} -->"


def strip_comments(text: str) -> str:
    """text without HTML comments or stray `<!--`/`-->`. Removing one can join the pieces
    around it into a new one, so it repeats until nothing changes; the result never
    contains `<!--`, so it can't carry or hide a marker."""
    while True:
        prev = text
        text = _COMMENT_RE.sub("", text).replace("<!--", "").replace("-->", "")
        if text == prev:
            return text


def review_body(draft: Draft, text: str) -> str:
    """text (my possibly edited body) through strip_comments, followed by the draft's
    marker as its last line."""
    text = strip_comments(text).strip()
    return f"{text}\n\n{marker(draft)}" if text else marker(draft)


def clean_comments(comments: Sequence[DraftComment]) -> list[DraftComment]:
    """Inline comments with strip_comments applied to each body."""
    return [replace(c, body=strip_comments(c.body)) for c in comments]


def post_draft(
    conn: sqlite3.Connection,
    github: GitHubAPI,
    draft: Draft,
    text: str,
    comments: Sequence[DraftComment],
    now: datetime,
) -> str | None:
    """Claim the draft and post text plus marker with comments as one COMMENT review at
    draft.commit_id; returns the review URL, or None if the draft wasn't pending.

    If GitHub rejects the review, the draft is released and the error re-raised. If the
    outcome is unknown, GitHub is checked for the marker first: found means posted.
    """
    if not db.claim_draft_for_posting(conn, draft.id):
        return None
    body, comments = review_body(draft, text), clean_comments(comments)
    try:
        url = github.post_review(draft.repo, draft.number, draft.commit_id, body, comments)
    except Exception as e:
        rejected = isinstance(e, GitHubError) and e.status is not None and e.status < 500
        if rejected:
            db.release_draft(conn, draft.id)
        elif url := _settle(conn, github, draft, body, comments, now):
            return url
        raise
    db.mark_draft_posted(conn, draft.id, url, body, list(comments), now)
    return url


def reconcile_posting(conn: sqlite3.Connection, github: GitHubAPI, now: datetime) -> None:
    """At startup, settle drafts left in POSTING by a crash mid-post.

    What was sent isn't known, so a draft found on GitHub is recorded with its stored
    body and comments, and my edits and dropped-comment feedback from that click are lost.
    """
    for draft in db.list_drafts(conn, DraftStatus.POSTING):
        text, _ = split_agent_marker(draft.body)
        body = review_body(draft, text)
        _settle(conn, github, draft, body, clean_comments(draft.comments), now)


def _settle(
    conn: sqlite3.Connection,
    github: GitHubAPI,
    draft: Draft,
    body: str,
    comments: Sequence[DraftComment],
    now: datetime,
) -> str | None:
    """For a draft in POSTING: mark it posted if GitHub has its marker, else release it.
    If GitHub can't be asked, it stays POSTING until the next startup."""
    try:
        url = github.find_review(draft.repo, draft.number, marker(draft))
    except Exception:
        log.exception("can't tell whether draft %d was posted; it stays claimed", draft.id)
        return None
    if url is None:
        db.release_draft(conn, draft.id)
        return None
    db.mark_draft_posted(conn, draft.id, url, body, list(comments), now)
    return url
