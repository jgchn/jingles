"""Reviewer requests the controller carries out (DESIGN.md 4.6): the review context,
resolving threads, reactions, approving, and dismissing stale approvals."""

import json
import logging
from dataclasses import replace
from datetime import timedelta
from pathlib import Path

import pytest

from conftest import NOW, OWNER, REPO, FakeGitHub, add_pr, make_pr
from jingles import db, posting, reviewing
from jingles.config import Config
from jingles.github import GitHubAuthError
from jingles.jobs import REVIEW_CONTEXT_FILE
from jingles.types import (
    CheckRun,
    DraftStatus,
    HeldRun,
    Outcome,
    PRActivity,
    ReviewPayload,
    ReviewThread,
    RunKind,
    RunRequest,
    RunResult,
    Trigger,
)

SHA, OLD = "a" * 40, "0" * 40
MARK = "<!-- pr-reviewer sha=0000000 draft=1 -->"


def thread(id: str, comment_id: int, resolved: bool = False, author: str = OWNER, body=None):
    body = f"Review.\n\n{MARK}" if body is None else body
    return ReviewThread(id, resolved, comment_id, "a.go", author, body)


def activity(kind: str, author: str, id: int, body: str = "Done.", **kw) -> PRActivity:
    return PRActivity(kind, author, NOW + timedelta(minutes=1), body, False, id=id, **kw)


@pytest.fixture
def auto_cfg(cfg: Config) -> Config:
    posting_cfg = cfg.review.posting.model_copy(update={"others_prs": "auto", "my_prs": "auto"})
    review = cfg.review.model_copy(update={"posting": posting_cfg, "approve": True})
    return cfg.model_copy(update={"review": review})


@pytest.fixture
def gh() -> FakeGitHub:
    gh = FakeGitHub()
    gh.add_pr(make_pr(head_sha=SHA, mergeable="MERGEABLE"))
    gh.threads[(REPO, 1234)] = [
        thread("T1", 1),  # an open Jingles thread
        thread("T2", 2, resolved=True),
        thread("T3", 3, author="bob"),  # another reviewer's
        thread("T4", 4, body="My own review, no marker."),  # mine
    ]
    return gh


def finished_run(conn, payload: ReviewPayload | None, outcome=Outcome.READY, posting="auto"):
    """A finished reviewer run of SHA on PR 1234, with its draft held like the launcher's."""
    if db.get_pr(conn, REPO, 1234) is None:
        add_pr(conn, head_sha=SHA)
    req = RunRequest(REPO, 1234, RunKind.REVIEWER, Trigger.NEW_COMMITS, SHA, posting)
    run_id = db.create_run(conn, req, "claude-opus-5-5", NOW)
    result = RunResult(run_id, True, outcome, head_sha=SHA, review=payload)
    draft_id = db.finish_run(conn, result, NOW, pr=(REPO, 1234))
    return db.get_run(conn, run_id), result, draft_id


def apply(conn, cfg, gh, payload, outcome=Outcome.READY, posting="auto", sleeps=None):
    run, result, draft_id = finished_run(conn, payload, outcome, posting)
    sleep = (sleeps if sleeps is not None else []).append
    reviewing.apply_requests(conn, cfg, gh, run, result, draft_id, sleep=sleep)
    if draft_id:
        db.release_held_draft(conn, draft_id)  # as the launcher does next
    return db.get_draft(conn, draft_id) if draft_id else None


# --- review-context.json -------------------------------------------------------------


def test_context_has_the_last_reviewed_sha_and_jingles_threads(conn, cfg, gh, tmp_path) -> None:
    finished_run(conn, None, Outcome.CONTINUE)  # silent, but it still reviewed SHA
    req = RunRequest(REPO, 1234, RunKind.REVIEWER, Trigger.NEW_COMMITS, "b" * 40, "auto")
    run = db.get_run(conn, db.create_run(conn, req, "m", NOW))
    reviewing.write_review_context(conn, gh, OWNER, run, tmp_path)
    context = json.loads((tmp_path / REVIEW_CONTEXT_FILE).read_text())
    assert context == {
        "last_reviewed_sha": SHA,
        "threads": [
            {"comment_id": 1, "path": "a.go", "resolved": False},
            {"comment_id": 2, "path": "a.go", "resolved": True},
        ],
    }


def test_context_without_github_or_reviews(conn, cfg, tmp_path: Path) -> None:
    add_pr(conn)
    req = RunRequest(REPO, 1234, RunKind.REVIEWER, Trigger.NEW_PR, SHA, "auto")
    run = db.get_run(conn, db.create_run(conn, req, "m", NOW))
    reviewing.write_review_context(conn, None, OWNER, run, tmp_path)
    assert json.loads((tmp_path / REVIEW_CONTEXT_FILE).read_text()) == {"last_reviewed_sha": None}


# --- resolving threads --------------------------------------------------------------


def test_resolves_only_open_jingles_threads(conn, auto_cfg, gh) -> None:
    payload = ReviewPayload(SHA, "", resolve=(1, 2, 3, 4, 99))
    assert apply(conn, auto_cfg, gh, payload, Outcome.CONTINUE) is None  # nothing to post
    assert gh.resolved == ["T1"]


@pytest.mark.parametrize("moved", [{"head_sha": "b" * 40}, {"gh_state": "closed"}])
def test_requests_are_dropped_once_the_pr_moved(conn, auto_cfg, gh, moved) -> None:
    gh.add_pr(replace(gh.prs[(REPO, 1234)], **moved))
    apply(conn, auto_cfg, gh, ReviewPayload(SHA, "", resolve=(1,), react=((11, "+1"),)))
    assert gh.resolved == [] and gh.reactions == []


def test_manual_mode_resolves_nothing(conn, auto_cfg, gh) -> None:
    apply(conn, auto_cfg, gh, ReviewPayload(SHA, "", resolve=(1,)), posting="manual")
    assert gh.resolved == [] and "review_threads" not in " ".join(gh.calls)


# --- reactions ------------------------------------------------------------------------


def test_reacts_only_where_allowed(conn, auto_cfg, gh) -> None:
    pr = gh.prs[(REPO, 1234)]
    gh.add_pr(
        replace(
            pr,
            activity=(
                activity("review_comment", "alice", 11, reply_to=1),  # author, our thread
                activity("review_comment", "alice", 12, reply_to=3),  # author, bob's thread
                activity("comment", "carol", 13, "Agreed, this leaks."),  # another reviewer
                activity("comment", "alice", 14),  # the author, outside our threads
                activity("comment", OWNER, 15),  # mine
                activity("comment", "ci-bot", 16, is_bot=True),
                replace(activity("comment", OWNER, 17, MARK), is_agent=True),
                activity("review", "carol", 18),  # reviews take no reactions here
            ),
        )
    )
    ids = (11, 12, 13, 14, 15, 16, 17, 18, 99)
    apply(conn, auto_cfg, gh, ReviewPayload(SHA, "", react=tuple((i, "+1") for i in ids)))
    assert gh.reactions == [("review_comment", 11, "+1"), ("comment", 13, "+1")]


def test_a_token_without_issues_write_skips_comment_reactions(conn, auto_cfg, gh) -> None:
    pr = gh.prs[(REPO, 1234)]
    gh.add_pr(
        replace(
            pr,
            activity=(
                activity("comment", "carol", 13),
                activity("review_comment", "alice", 11, reply_to=1),
            ),
        )
    )
    gh.reaction_error = GitHubAuthError("403", 403)
    apply(conn, auto_cfg, gh, ReviewPayload(SHA, "", react=((13, "+1"), (11, "+1"))))
    assert gh.reactions == [("review_comment", 11, "+1")]


def test_acknowledges_a_request_for_another_look_once_while_held(conn, auto_cfg, gh) -> None:
    rec = add_pr(conn, head_sha=SHA, review_held_since=NOW)
    ptal = activity("comment", "alice", 21, "Fixed the leak, PTAL")
    snap = replace(gh.prs[(REPO, 1234)], activity=(ptal, activity("comment", "alice", 22, "ok")))
    reviewing.acknowledge_held(conn, auto_cfg, gh, rec, snap)
    reviewing.acknowledge_held(conn, auto_cfg, gh, rec, snap)
    assert gh.reactions == [("comment", 21, "eyes")]


@pytest.mark.parametrize("held_in_manual_mode", [False, True])
def test_no_acknowledgment_unless_held_in_auto_mode(
    conn, cfg, auto_cfg, gh, held_in_manual_mode
) -> None:
    """Not held (auto mode), or held in manual mode: no reaction."""
    rec = add_pr(conn, head_sha=SHA, review_held_since=NOW if held_in_manual_mode else None)
    snap = replace(gh.prs[(REPO, 1234)], activity=(activity("comment", "alice", 21, "PTAL"),))
    reviewing.acknowledge_held(conn, cfg if held_in_manual_mode else auto_cfg, gh, rec, snap)
    assert gh.reactions == []


# --- approving ------------------------------------------------------------------------


def approval(**kw) -> ReviewPayload:
    return ReviewPayload(SHA, "**Verdict:** Ready to merge", event="APPROVE", **kw)


def test_ready_review_posts_as_the_approval(conn, auto_cfg, gh) -> None:
    gh.threads[(REPO, 1234)][0] = thread("T1", 1, resolved=True)
    draft = apply(conn, auto_cfg, gh, approval())
    assert draft.event == "APPROVE"
    posting.post_draft(conn, gh, draft, NOW)
    [review] = gh.posted
    assert review.state == "APPROVED" and "Ready to merge" in review.body
    assert db.get_draft(conn, draft.id).review_id == review.id


def test_resolving_the_last_open_thread_allows_the_approval(conn, auto_cfg, gh) -> None:
    assert apply(conn, auto_cfg, gh, approval(resolve=(1,))).event == "APPROVE"
    assert gh.resolved == ["T1"]


def _setting(cfg: Config, **kw) -> Config:
    return cfg.model_copy(update={"review": cfg.review.model_copy(update=kw)})


@pytest.mark.parametrize(
    ("why", "outcome", "posting_mode", "pr", "cfg_change"),
    [
        ("approve off", Outcome.READY, "auto", {}, {"approve": False}),
        ("not READY", Outcome.CONTINUE, "auto", {}, {}),
        ("manual", Outcome.READY, "manual", {}, {}),
        ("my PR", Outcome.READY, "auto", {"author": OWNER}, {}),
        (
            "red CI",
            Outcome.READY,
            "auto",
            {"checks": (CheckRun("ci", "completed", "failure"),)},
            {},
        ),
        (
            "CI awaiting approval",
            Outcome.READY,
            "auto",
            {"checks": (), "held_runs": (HeldRun(9, "CI", ".github/workflows/ci.yml"),)},
            {},
        ),
        ("conflict", Outcome.READY, "auto", {"mergeable": "CONFLICTING"}, {}),
        ("open thread", Outcome.READY, "auto", {"_open_thread": True}, {}),
    ],
)
def test_anything_short_of_ready_posts_a_comment(
    conn, auto_cfg, gh, why, outcome, posting_mode, pr, cfg_change
) -> None:
    if not pr.pop("_open_thread", False):
        gh.threads[(REPO, 1234)][0] = thread("T1", 1, resolved=True)
    gh.add_pr(replace(gh.prs[(REPO, 1234)], **pr))
    draft = apply(conn, _setting(auto_cfg, **cfg_change), gh, approval(), outcome, posting_mode)
    assert draft.event == "COMMENT", why


def _mergeable_reads(gh: FakeGitHub, *values: str) -> None:
    """get_pr answers with these mergeable values in turn, then the last one for good."""
    pr, reads = gh.prs[(REPO, 1234)], list(values)
    gh.get_pr = lambda repo, number: replace(
        pr, mergeable=reads.pop(0) if len(reads) > 1 else reads[0]
    )


def test_an_unknown_mergeable_is_read_again_before_approving(conn, auto_cfg, gh) -> None:
    gh.threads[(REPO, 1234)] = []
    _mergeable_reads(gh, "UNKNOWN", "UNKNOWN", "MERGEABLE")
    sleeps: list[float] = []
    assert apply(conn, auto_cfg, gh, approval(), sleeps=sleeps).event == "APPROVE"
    assert sleeps == [reviewing.MERGEABLE_RETRY_S] * 2


def test_a_mergeable_still_unknown_after_the_retries_posts_a_comment(
    conn, auto_cfg, gh, caplog
) -> None:
    caplog.set_level(logging.INFO, "jingles.reviewing")
    gh.threads[(REPO, 1234)] = []
    _mergeable_reads(gh, "UNKNOWN")
    sleeps: list[float] = []
    assert apply(conn, auto_cfg, gh, approval(), sleeps=sleeps).event == "COMMENT"
    assert len(sleeps) == reviewing.MERGEABLE_RETRIES
    assert "posting a comment: mergeable is UNKNOWN" in caplog.text


def test_a_head_moved_during_the_retries_posts_a_comment(conn, auto_cfg, gh, caplog) -> None:
    caplog.set_level(logging.INFO, "jingles.reviewing")
    gh.threads[(REPO, 1234)] = []
    pr = gh.prs[(REPO, 1234)]
    moved = replace(pr, head_sha="f" * 40, checks=(), mergeable="MERGEABLE")
    reads = [replace(pr, mergeable="UNKNOWN"), moved]
    gh.get_pr = lambda repo, number: reads.pop(0) if len(reads) > 1 else reads[0]
    assert apply(conn, auto_cfg, gh, approval()).event == "COMMENT"
    assert "posting a comment: the head moved" in caplog.text


def test_a_conflict_isnt_read_again(conn, auto_cfg, gh) -> None:
    gh.threads[(REPO, 1234)] = []
    _mergeable_reads(gh, "CONFLICTING", "MERGEABLE")
    sleeps: list[float] = []
    assert apply(conn, auto_cfg, gh, approval(), sleeps=sleeps).event == "COMMENT"
    assert sleeps == []


def test_an_ignored_check_doesnt_block_the_approval(conn, auto_cfg, gh) -> None:
    gh.threads[(REPO, 1234)] = []
    coverage = CheckRun("coverage", "completed", "failure")
    gh.add_pr(replace(gh.prs[(REPO, 1234)], checks=(*gh.prs[(REPO, 1234)].checks, coverage)))
    cfg = _setting(auto_cfg, ignore_checks=["coverage"])
    assert apply(conn, cfg, gh, approval()).event == "APPROVE"


def test_an_open_nit_doesnt_block_the_approval(conn, auto_cfg, gh) -> None:
    nit = replace(thread("T1", 1), body="**Nit (optional):** `slices.Contains` reads better.")
    gh.threads[(REPO, 1234)][0] = nit
    assert apply(conn, auto_cfg, gh, approval()).event == "APPROVE"


def test_the_poller_never_posts_a_held_draft(conn, auto_cfg, gh) -> None:
    """The poller runs between a run's finish and its requests: the draft stays held, and
    after the requests it goes up as the approval."""
    gh.threads[(REPO, 1234)] = []
    run, result, draft_id = finished_run(conn, approval())
    posting.sync_drafts(conn, gh, REPO, NOW)
    assert gh.posted == [] and db.get_draft(conn, draft_id).status is DraftStatus.HELD
    reviewing.apply_requests(conn, auto_cfg, gh, run, result, draft_id)
    db.release_held_draft(conn, draft_id)
    posting.sync_drafts(conn, gh, REPO, NOW)
    assert [r.state for r in gh.posted] == ["APPROVED"]


def test_startup_releases_a_draft_a_crash_left_held(conn, gh) -> None:
    _, _, draft_id = finished_run(conn, approval())
    posting.reconcile_posting(conn, gh, NOW)
    draft = db.get_draft(conn, draft_id)
    assert draft.status is DraftStatus.PENDING and draft.event == "COMMENT"


def test_one_approval_per_head(conn, auto_cfg, gh) -> None:
    gh.threads[(REPO, 1234)] = []
    first = apply(conn, auto_cfg, gh, approval())
    posting.post_draft(conn, gh, first, NOW)
    assert apply(conn, auto_cfg, gh, approval()).event == "COMMENT"


def test_retried_approval_of_a_moved_head_goes_up_as_a_comment(conn, auto_cfg, gh) -> None:
    gh.threads[(REPO, 1234)] = []
    draft = apply(conn, auto_cfg, gh, approval())
    db.update_pr(conn, REPO, 1234, head_sha="b" * 40)
    posting.sync_drafts(conn, gh, REPO, NOW)
    assert [r.state for r in gh.posted] == ["COMMENTED"]
    assert db.get_draft(conn, draft.id).event == "COMMENT"


# --- dismissing stale approvals ----------------------------------------------------------


def _approved_old_head(conn, gh) -> int:
    """A posted Jingles approval of OLD; returns its review id."""
    add_pr(conn, head_sha=SHA)
    req = RunRequest(REPO, 1234, RunKind.REVIEWER, Trigger.NEW_COMMITS, OLD, "auto")
    run_id = db.create_run(conn, req, "m", NOW)
    result = RunResult(run_id, True, Outcome.READY, review=ReviewPayload(OLD, "Ready."))
    draft_id = db.finish_run(conn, result, NOW, pr=(REPO, 1234))
    db.set_draft_event(conn, draft_id, "APPROVE")
    db.release_held_draft(conn, draft_id)
    posting.post_draft(conn, gh, db.get_draft(conn, draft_id), NOW)
    return db.get_draft(conn, draft_id).review_id


def test_a_newer_head_that_isnt_ready_dismisses_our_approval(conn, gh) -> None:
    review_id = _approved_old_head(conn, gh)
    run, result, draft_id = finished_run(conn, ReviewPayload(SHA, "1 blocking"), Outcome.CONTINUE)
    db.release_held_draft(conn, draft_id)
    posting.post_draft(conn, gh, db.get_draft(conn, draft_id), NOW)
    reviewing.dismiss_stale_approvals(conn, gh, run, result, draft_id)
    [(dismissed, message)] = gh.dismissed
    assert dismissed == review_id and db.get_draft(conn, draft_id).posted_review_url in message
    reviewing.dismiss_stale_approvals(conn, gh, run, result, draft_id)
    assert len(gh.dismissed) == 1  # GitHub shows it dismissed now


@pytest.mark.parametrize("outcome", [Outcome.READY, Outcome.CLOSED])
def test_ready_or_closed_keeps_the_approval(conn, gh, outcome) -> None:
    _approved_old_head(conn, gh)
    run, result, draft_id = finished_run(conn, None, outcome)
    reviewing.dismiss_stale_approvals(conn, gh, run, result, draft_id)
    assert gh.dismissed == []


def test_someone_elses_approval_is_never_dismissed(conn, gh) -> None:
    add_pr(conn, head_sha=SHA)
    gh.post_review(REPO, 1234, OLD, "LGTM", [], "APPROVE")  # mine, not a Jingles draft
    run, result, draft_id = finished_run(conn, None, Outcome.CONTINUE)
    reviewing.dismiss_stale_approvals(conn, gh, run, result, draft_id)
    assert gh.dismissed == [] and db.list_drafts(conn, DraftStatus.POSTED) == []
