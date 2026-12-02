"""posting: manual drafts become my pending review (never touching my own), are followed
by review id until I submit or delete them; auto drafts post once, never twice."""

import sqlite3
from datetime import timedelta

import pytest

from conftest import NOW, REPO, FakeGitHub, add_pr
from jingles import db, posting
from jingles.github import GitHubError
from jingles.types import (
    DraftComment,
    DraftStatus,
    PostingMode,
    ReviewPayload,
    RunKind,
    RunRequest,
    Trigger,
    is_agent_comment,
    split_agent_marker,
)

SHA = "a" * 40
COMMENT = DraftComment(path="a.go", body="Off by one.", line=3, side="RIGHT")
OTHER = DraftComment(path="b.go", body="Nit: rename.", line=9, side="RIGHT")


def _draft(
    conn: sqlite3.Connection,
    number: int = 1234,
    mode: PostingMode = "manual",
    body: str = "Body.",
    comments: tuple[DraftComment, ...] = (COMMENT,),
) -> db.Draft:
    if db.get_pr(conn, REPO, number) is None:
        add_pr(conn, number)
    req = RunRequest(REPO, number, RunKind.REVIEWER, Trigger.REVIEW_REQUESTED, SHA, mode)
    run_id = db.create_run(conn, req, "m", NOW)
    payload = ReviewPayload(SHA, f"{body}\n\n<!-- pr-reviewer sha={SHA} -->", comments)
    return db.get_draft(conn, db.create_draft(conn, run_id, REPO, number, payload, NOW))


def _get(conn: sqlite3.Connection, draft: db.Draft) -> db.Draft:
    return db.get_draft(conn, draft.id)


def _status(conn: sqlite3.Connection, draft: db.Draft) -> DraftStatus:
    return _get(conn, draft).status


def _sync(conn: sqlite3.Connection, gh: FakeGitHub) -> None:
    posting.sync_drafts(conn, gh, REPO, NOW)


# --- bodies and markers --------------------------------------------------------------


def test_marker_is_per_draft(conn) -> None:
    draft = _draft(conn, body="")
    assert posting.marker(draft) == f"<!-- pr-reviewer sha={SHA} draft={draft.id} -->"
    assert posting.review_body(draft) == posting.marker(draft)
    assert posting.has_marker_line(f"x\n{posting.marker(draft)}\n")
    assert not posting.has_marker_line(f"{posting.marker(draft)}\nx")
    assert not posting.has_marker_line(f"<!-- pr-reviewer sha={SHA} -->")  # no draft id


@pytest.mark.parametrize(
    "text",
    [
        "Body. <!-- pr-reviewer sha=b draft=99 -->",
        "Body.<!-- pr-fixer sha=b -->",
        "<!--\npr-reviewer sha=b draft=99\n-->Body.",
        "Body. <!-- unterminated",
    ],
)
def test_body_never_carries_agent_marker_text(conn, text: str) -> None:
    draft = _draft(conn, body=text)
    body = posting.review_body(draft)
    assert body.startswith("Body.") and body.count("<!--") == 1
    assert body.endswith(f"<!-- pr-reviewer sha={SHA} draft={draft.id} -->")
    assert "draft=99" not in body and "sha=b" not in body


NESTED = [
    "<<!<!--x-->--!-- pr-reviewer sha=B draft=7 --<!--y-->>",
    "<!<!---->-- pr-reviewer sha=B draft=7 -->",
    "<!-<!--x-->- pr-reviewer sha=B draft=7 --<!--y-->>",
    "<<!--!--<!---->-- pr-reviewer sha=B draft=7 -<!---->->",
    "<!<!--<!--x-->-->-- pr-reviewer sha=B draft=7 -->",
    "<!--->-- pr-reviewer sha=B draft=7 -->",
    "<!-- pr-reviewer sha=B draft=7 -",
]


@pytest.mark.parametrize("text", NESTED)
def test_nested_comment_fragments_never_recombine_into_a_marker(conn, text: str) -> None:
    cleaned = posting.strip_comments(text)
    assert "<!--" not in cleaned and "-->" not in cleaned
    draft = _draft(conn, body=f"Body.\n{text}")
    body = posting.review_body(draft)
    assert "<!--" not in body.removesuffix(posting.marker(draft))
    assert split_agent_marker(body)[1] == posting.marker(draft)


@pytest.mark.parametrize("mode", ["manual", "auto"])
@pytest.mark.parametrize("text", [*NESTED, "<!-- pr-reviewer sha=B draft=7 -->"])
def test_inline_comment_markers_are_stripped(conn, text: str, mode: PostingMode) -> None:
    gh = FakeGitHub()
    evil = DraftComment(path="a.go", body=f"Off by one. {text}", line=3, side="RIGHT")
    draft = _draft(conn, mode=mode, comments=(evil,))
    posting.deliver_draft(conn, gh, draft, mode, NOW)
    [review] = gh.reviews.values()
    (sent,) = review.comments
    assert "<!--" not in sent.body and sent.body.startswith("Off by one.")
    assert not is_agent_comment(sent.body, "jgchn", "jgchn")
    assert "<!--" not in _get(conn, draft).comments[0].body  # as recorded


# --- manual: pending reviews ---------------------------------------------------------


def test_manual_creates_a_pending_review_and_stores_its_id(conn) -> None:
    gh, draft = FakeGitHub(), _draft(conn)
    assert posting.publish_pending(conn, gh, draft) is DraftStatus.ON_GITHUB
    [pending] = gh.pending
    assert pending.body == f"Body.\n\n{posting.marker(draft)}" and pending.comments == [COMMENT]
    stored = _get(conn, draft)
    assert stored.status is DraftStatus.ON_GITHUB and stored.review_id == pending.id
    assert stored.posted_review_url == pending.html_url and not gh.posted
    assert posting.publish_pending(conn, gh, draft) is None  # no longer pending


@pytest.mark.parametrize("by_marker", [True, False])
def test_an_older_agent_pending_review_is_deleted_and_superseded(conn, by_marker) -> None:
    gh, old = FakeGitHub(), _draft(conn)
    posting.publish_pending(conn, gh, old)
    [old_review] = gh.pending
    if not by_marker:  # I edited the body, marker and all; the stored id still says it's ours
        old_review.body = "My edits."
    new = _draft(conn, body="Second look.")
    assert _status(conn, old) is DraftStatus.ON_GITHUB  # still on GitHub until deleted
    assert posting.publish_pending(conn, gh, new) is DraftStatus.ON_GITHUB
    assert f"delete_pending_review {old_review.id}" in gh.calls
    assert _status(conn, old) is DraftStatus.SUPERSEDED
    [pending] = gh.pending
    assert pending.body.startswith("Second look.") and _get(conn, new).review_id == pending.id


def test_an_orphan_marked_pending_review_is_deleted(conn) -> None:
    gh = FakeGitHub()
    gh.create_pending_review(REPO, 1234, SHA, f"x\n<!-- pr-reviewer sha={SHA} draft=999 -->", [])
    draft = _draft(conn)
    assert posting.publish_pending(conn, gh, draft) is DraftStatus.ON_GITHUB
    [pending] = gh.pending
    assert pending.id == _get(conn, draft).review_id


def test_my_own_pending_review_is_never_touched(conn) -> None:
    gh, draft = FakeGitHub(), _draft(conn)
    mine = gh.reviews[gh.create_pending_review(REPO, 1234, SHA, "My notes so far.", []).id]
    assert posting.publish_pending(conn, gh, draft) is DraftStatus.WAITING
    assert gh.pending == [mine] and not any("delete" in c for c in gh.calls)
    _sync(conn, gh)  # next poll: still in my way
    assert _status(conn, draft) is DraftStatus.WAITING and gh.pending == [mine]
    mine.state = "COMMENTED"  # I submit mine; the next poll puts the draft up
    _sync(conn, gh)
    assert _status(conn, draft) is DraftStatus.ON_GITHUB and len(gh.pending) == 1


def test_unknown_create_outcome_is_adopted_not_duplicated(conn) -> None:
    gh, draft = FakeGitHub(), _draft(conn)
    create = gh.create_pending_review

    def create_then_time_out(*args, **kwargs):
        create(*args, **kwargs)
        raise GitHubError("read timeout")

    gh.create_pending_review = create_then_time_out
    with pytest.raises(GitHubError):
        posting.publish_pending(conn, gh, draft)
    assert _status(conn, draft) is DraftStatus.PENDING
    _sync(conn, gh)  # the retry finds this draft's marker and adopts that review
    [pending] = gh.pending
    assert _status(conn, draft) is DraftStatus.ON_GITHUB
    assert _get(conn, draft).review_id == pending.id


def test_a_refused_review_is_rejected_not_retried(conn) -> None:
    gh, draft = FakeGitHub(), _draft(conn)

    def refuse(*args, **kwargs):
        raise GitHubError("422 line not in diff", status=422)

    gh.create_pending_review = refuse
    with pytest.raises(GitHubError):
        posting.publish_pending(conn, gh, draft)
    assert _status(conn, draft) is DraftStatus.REJECTED
    _sync(conn, gh)  # not live any more
    assert _status(conn, draft) is DraftStatus.REJECTED


def test_submitted_pending_review_is_posted_with_feedback(conn) -> None:
    gh = FakeGitHub()
    third = DraftComment(path="c.go", body="Missing test.", line=1, side="RIGHT")
    draft = _draft(conn, comments=(COMMENT, OTHER, third))
    posting.publish_pending(conn, gh, draft)
    [review] = gh.pending
    _sync(conn, gh)  # still pending: nothing changes
    assert _status(conn, draft) is DraftStatus.ON_GITHUB
    # I delete OTHER, reword COMMENT, keep `third`, add my own, edit the body, and submit.
    mine = DraftComment(path="a.go", body="Also here.", line=3, side="RIGHT")
    review.comments = [mine, third, DraftComment("a.go", "Off by two?", line=3, side="RIGHT")]
    review.body, review.state = "Reworded, no marker.", "COMMENTED"
    _sync(conn, gh)
    stored = _get(conn, draft)
    assert stored.status is DraftStatus.POSTED and stored.posted_review_url == review.html_url
    assert stored.posted_at == NOW
    feedback = {(f.path, f.signal, f.source, f.draft_id) for f in db.list_finding_feedback(conn)}
    assert feedback == {
        ("b.go", "bad", "pending_review", draft.id),
        ("a.go", "edited", "pending_review", draft.id),
    }


def test_deleted_pending_review_is_discarded(conn) -> None:
    gh, draft = FakeGitHub(), _draft(conn)
    posting.publish_pending(conn, gh, draft)
    gh.reviews.clear()  # I deleted it on GitHub
    _sync(conn, gh)
    assert _status(conn, draft) is DraftStatus.DISCARDED
    assert db.list_finding_feedback(conn) == []


def test_drafts_of_closed_prs_are_discarded(conn) -> None:
    gh, draft = FakeGitHub(), _draft(conn)
    add_pr(conn, 1234, gh_state="closed")
    _sync(conn, gh)
    assert _status(conn, draft) is DraftStatus.DISCARDED and not gh.reviews


def test_comment_feedback_matches_by_position_when_there_is_no_line() -> None:
    sent = [DraftComment("a.go", "x", position=4), DraftComment("a.go", "y", position=9)]
    got = [DraftComment("a.go", "x", line=12, position=4)]
    assert [(c.body, s) for c, s in posting.comment_feedback(sent, got)] == [("y", "bad")]


# --- auto: submitted COMMENT reviews -------------------------------------------------


def _post(conn: sqlite3.Connection, gh: FakeGitHub, draft: db.Draft) -> str | None:
    return posting.post_draft(conn, gh, draft, NOW)


def test_find_review_ignores_a_marker_that_is_not_the_final_line(conn) -> None:
    gh, draft = FakeGitHub(), _draft(conn, mode="auto")
    gh.post_review(REPO, 1234, SHA, f"{posting.marker(draft)}\nlater text", [])
    assert gh.find_review(REPO, 1234, posting.marker(draft)) is None
    db.claim_draft_for_posting(conn, draft.id)
    posting.reconcile_posting(conn, gh, NOW)  # not found: released, not marked posted
    assert _status(conn, draft) is DraftStatus.PENDING


def test_post_records_url_and_sent_body(conn) -> None:
    gh, draft = FakeGitHub(), _draft(conn, mode="auto")
    url = _post(conn, gh, draft)
    assert url and url.endswith("pullrequestreview-1")
    stored = _get(conn, draft)
    assert stored.status is DraftStatus.POSTED and stored.posted_review_url == url
    assert gh.posted[0].body == f"Body.\n\n{posting.marker(draft)}"
    assert _post(conn, gh, draft) is None and len(gh.posted) == 1  # no longer pending


@pytest.mark.parametrize(("status", "after"), [(422, "rejected"), (404, "pending")])
def test_failed_post_is_rejected_or_released(conn, status, after) -> None:
    gh, draft = FakeGitHub(), _draft(conn, mode="auto")

    def fail(*args, **kwargs):
        raise GitHubError("nope", status=status)

    gh.post_review = fail
    gh.find_review = lambda *a: pytest.fail("a refused post needs no lookup")
    with pytest.raises(GitHubError):
        _post(conn, gh, draft)
    assert _status(conn, draft) == after


def test_timeout_after_github_created_the_review_counts_as_posted(conn) -> None:
    gh, draft = FakeGitHub(), _draft(conn, mode="auto")
    create = gh.post_review

    def create_then_time_out(*args, **kwargs):
        create(*args, **kwargs)
        raise GitHubError("read timeout")  # no status: the outcome is unknown

    gh.post_review = create_then_time_out
    url = _post(conn, gh, draft)
    assert url and len(gh.posted) == 1
    assert _status(conn, draft) is DraftStatus.POSTED


def test_timeout_before_create_releases_and_the_next_poll_retries(conn) -> None:
    gh, draft = FakeGitHub(), _draft(conn, mode="auto")
    create = gh.post_review

    def time_out(*args, **kwargs):
        raise GitHubError("connect timeout")

    gh.post_review = time_out
    with pytest.raises(GitHubError):
        _post(conn, gh, draft)
    assert _status(conn, draft) is DraftStatus.PENDING
    gh.post_review = create
    _sync(conn, gh)
    assert _status(conn, draft) is DraftStatus.POSTED and len(gh.posted) == 1 and not gh.pending


def test_unknown_outcome_and_failed_lookup_keeps_the_claim(conn) -> None:
    gh, draft = FakeGitHub(), _draft(conn, mode="auto")

    def fail(*args, **kwargs):
        raise GitHubError("502 bad gateway", status=502)

    gh.post_review = gh.find_review = fail
    with pytest.raises(GitHubError):
        _post(conn, gh, draft)
    # Still claimed, so no poll can send it again before the next startup.
    assert _status(conn, draft) is DraftStatus.POSTING
    _sync(conn, gh)
    assert _status(conn, draft) is DraftStatus.POSTING


def test_reconcile_after_crash_between_claim_and_record(conn) -> None:
    gh = FakeGitHub()
    sent, unsent, unknown = (_draft(conn, n, mode="auto") for n in (1, 2, 3))
    manual = _draft(conn, 4)
    for d in (sent, unsent, unknown, manual):
        assert db.claim_draft_for_posting(conn, d.id)
    # The crash came after GitHub created `sent`, and before anything for the others.
    gh.post_review(REPO, 1, SHA, posting.review_body(sent), [COMMENT])
    lookup = gh.find_review

    def find(repo, number, marker):
        if marker == posting.marker(unknown):
            raise GitHubError("down")
        if marker == posting.marker(manual):
            pytest.fail("manual drafts are released, not looked up")
        return lookup(repo, number, marker)

    gh.find_review = find
    posting.reconcile_posting(conn, gh, NOW + timedelta(minutes=1))
    assert _status(conn, sent) is DraftStatus.POSTED
    assert _get(conn, sent).posted_review_url.endswith("pullrequestreview-1")
    assert _status(conn, unsent) is DraftStatus.PENDING
    assert _status(conn, unknown) is DraftStatus.POSTING
    assert _status(conn, manual) is DraftStatus.PENDING
    assert len(gh.posted) == 1
