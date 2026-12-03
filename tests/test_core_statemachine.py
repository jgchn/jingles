"""State machine tests (owner: core): DESIGN.md 4.1 to 4.3."""

import threading
from dataclasses import replace
from datetime import datetime, timedelta

import pytest

from conftest import NOW, OWNER, REPO, FakeLauncher, make_pr
from jingles import db, statemachine
from jingles.config import Config
from jingles.types import (
    CheckRun,
    Outcome,
    PRActivity,
    PRSnapshot,
    PRState,
    ReviewRequestEvent,
    RunKind,
    RunRequest,
    RunResult,
    Trigger,
)

LATER = NOW + timedelta(minutes=5)
MARKED = "Looks good.\n<!-- pr-reviewer sha=aaaa -->"


def comment(author: str, when: datetime, body: str = "hm?", **kw) -> PRActivity:
    return PRActivity("comment", author, when, body, is_agent="<!-- pr-" in body, **kw)


def mine(**overrides) -> PRSnapshot:
    return make_pr(author=OWNER, requested_reviewers=(), **overrides)


def untracked(**overrides) -> PRSnapshot:
    return make_pr(requested_reviewers=(), **overrides)


@pytest.fixture
def fixer_cfg(cfg: Config) -> Config:
    return cfg.model_copy(update={"fixer": cfg.fixer.model_copy(update={"authors": [OWNER]})})


def observe(conn, cfg, launcher, snap, now=NOW, teams=(), notify=None):
    return statemachine.observe(conn, cfg, snap, list(teams), launcher, now, notify)


def finish(conn, cfg, launcher, outcome: Outcome | None, ok: bool = True, now=LATER, **kw) -> None:
    """Start and finish the PR's active run with outcome, then call on_run_finished.
    kw: detail for the result, notify for on_run_finished."""
    run = db.active_run(conn, REPO, 1234)
    assert run is not None
    db.mark_run_started(conn, run.id, f"job-{run.id}", now)
    result = RunResult(run_id=run.id, ok=ok, outcome=outcome, detail=kw.get("detail"))
    db.finish_run(conn, result, now)
    run = db.get_run(conn, run.id)
    notify = kw.get("notify")
    statemachine.on_run_finished(conn, cfg, run, result, launcher, lambda *_: None, now, notify)


def state(conn) -> PRState:
    return db.get_pr(conn, REPO, 1234).state


def kinds(launcher: FakeLauncher) -> list[tuple[RunKind, Trigger]]:
    return [(r.kind, r.trigger) for r in launcher.requests]


# --- snapshot_hash and review_request_source ----------------------------------------


def test_hash_ignores_agent_and_bot_activity() -> None:
    base = make_pr()
    agent = replace(base, activity=(comment(OWNER, LATER, MARKED),))
    bot = replace(base, activity=(comment("ci-bot", LATER, is_bot=True),))
    human = replace(base, activity=(comment("bob", LATER),))
    h = statemachine.snapshot_hash
    assert h(base) == h(agent) == h(bot)
    assert h(base) != h(human)
    assert h(base) == h(make_pr())  # stable


@pytest.mark.parametrize(
    ("snap", "include_teams", "expected"),
    [
        (make_pr(), True, OWNER),
        (make_pr(requested_reviewers=("JGCHN",)), True, OWNER),
        (untracked(requested_teams=("inference-sim/core",)), True, "inference-sim/core"),
        (untracked(requested_teams=("inference-sim/core",)), False, None),
        (untracked(requested_teams=("inference-sim/other",)), True, None),
        # Cleared from pending reviewers, but the timeline remembers.
        (untracked(review_requests=(ReviewRequestEvent(OWNER, False, NOW),)), True, OWNER),
        (
            untracked(review_requests=(ReviewRequestEvent("inference-sim/core", True, NOW),)),
            True,
            "inference-sim/core",
        ),
        (untracked(review_requests=(ReviewRequestEvent("bob", False, NOW),)), True, None),
        (untracked(), True, None),
    ],
)
def test_review_request_source(snap: PRSnapshot, include_teams: bool, expected) -> None:
    teams = ["inference-sim/core"]
    assert statemachine.review_request_source(snap, OWNER, teams, include_teams) == expected


# --- which PRs get agents (4.1) -----------------------------------------------------


def test_review_requested_pr_gets_reviewer(conn, cfg, fake_launcher) -> None:
    rec = observe(conn, cfg, fake_launcher, make_pr())
    assert rec.state == PRState.REVIEWING
    assert rec.review_requested_ever and rec.requested_via == OWNER
    assert kinds(fake_launcher) == [(RunKind.REVIEWER, Trigger.NEW_PR)]
    assert fake_launcher.requests[0].posting == "manual"
    assert db.get_pr(conn, REPO, 1234) == rec


def test_other_pr_without_request_is_untracked(conn, cfg, fake_launcher) -> None:
    rec = observe(conn, cfg, fake_launcher, untracked())
    assert rec.state == PRState.UNTRACKED and not rec.review_requested_ever
    observe(conn, cfg, fake_launcher, untracked(head_sha="b" * 40), LATER)
    assert fake_launcher.requests == []


def test_my_pr_gets_reviewer_with_configured_posting(conn, cfg, fake_launcher) -> None:
    posting = cfg.review.posting.model_copy(update={"my_prs": "auto"})
    cfg = cfg.model_copy(update={"review": cfg.review.model_copy(update={"posting": posting})})
    assert observe(conn, cfg, fake_launcher, mine()).state == PRState.REVIEWING
    assert fake_launcher.requests[0].posting == "auto"


def test_request_arriving_later_starts_tracking(conn, cfg, fake_launcher) -> None:
    observe(conn, cfg, fake_launcher, untracked())
    rec = observe(conn, cfg, fake_launcher, make_pr(updated_at=LATER), LATER)
    assert rec.state == PRState.REVIEWING
    assert kinds(fake_launcher) == [(RunKind.REVIEWER, Trigger.REVIEW_REQUESTED)]


def test_team_request_counts_after_teams_refresh(conn, cfg, fake_launcher) -> None:
    snap = untracked(requested_teams=("inference-sim/core",))
    observe(conn, cfg, fake_launcher, snap)  # not on the team yet
    assert state(conn) == PRState.UNTRACKED
    rec = observe(conn, cfg, fake_launcher, snap, LATER, teams=["inference-sim/core"])
    assert rec.state == PRState.REVIEWING and rec.requested_via == "inference-sim/core"
    assert kinds(fake_launcher) == [(RunKind.REVIEWER, Trigger.REVIEW_REQUESTED)]


def test_review_requested_ever_is_sticky(conn, cfg, fake_launcher) -> None:
    observe(conn, cfg, fake_launcher, make_pr())
    finish(conn, cfg, fake_launcher, Outcome.CONTINUE)
    # GitHub drops me from pending reviewers once "I" review; a reply still wakes it.
    snap = untracked(activity=(comment("alice", LATER + timedelta(minutes=1)),))
    rec = observe(conn, cfg, fake_launcher, snap, LATER + timedelta(minutes=2))
    assert rec.review_requested_ever and rec.requested_via == OWNER
    assert rec.state == PRState.REVIEWING
    assert kinds(fake_launcher)[-1] == (RunKind.REVIEWER, Trigger.HUMAN_COMMENT)


# --- change detection (4.3) ---------------------------------------------------------


def test_unchanged_snapshot_does_nothing(conn, cfg, fake_launcher) -> None:
    observe(conn, cfg, fake_launcher, make_pr())
    finish(conn, cfg, fake_launcher, Outcome.CONTINUE)
    rec = observe(conn, cfg, fake_launcher, make_pr(), LATER + timedelta(hours=1))
    assert len(fake_launcher.requests) == 1
    assert rec.last_activity_at == NOW and rec.state == PRState.WAITING


def test_detect_changes_first_sighting(cfg) -> None:
    assert statemachine.detect_changes(None, make_pr(), None, cfg) == [Trigger.NEW_PR]


def _waiting(conn, cfg, launcher, snap=None) -> None:
    observe(conn, cfg, launcher, snap or make_pr())
    finish(conn, cfg, launcher, Outcome.CONTINUE)
    assert state(conn) == PRState.WAITING


T2 = LATER + timedelta(minutes=10)


@pytest.mark.parametrize(
    ("snap", "trigger"),
    [
        (make_pr(head_sha="b" * 40), Trigger.NEW_COMMITS),
        (make_pr(activity=(comment("bob", T2),)), Trigger.HUMAN_COMMENT),
        (make_pr(is_draft=True), Trigger.STATE_CHANGE),
        (
            make_pr(review_requests=(ReviewRequestEvent(OWNER, False, T2),)),
            Trigger.REVIEW_REQUESTED,
        ),
    ],
)
def test_waiting_wakes_on_update(conn, cfg, fake_launcher, snap, trigger) -> None:
    _waiting(conn, cfg, fake_launcher)
    rec = observe(conn, cfg, fake_launcher, snap, T2)
    assert rec.state == PRState.REVIEWING and rec.last_activity_at == T2
    assert kinds(fake_launcher)[-1] == (RunKind.REVIEWER, trigger)


def test_marker_loop_guard(conn, cfg, fake_launcher) -> None:
    """The agent's own review and inline comments never retrigger it."""
    _waiting(conn, cfg, fake_launcher)
    own = (
        PRActivity("review", OWNER, T2, MARKED, is_agent=True, review_state="COMMENTED"),
        PRActivity("review_comment", OWNER, T2, "nit: rename", is_agent=True),
        comment(OWNER, T2, "Fixed.\n<!-- pr-fixer -->"),
        comment("dependabot", T2, "bump", is_bot=True),
    )
    observe(conn, cfg, fake_launcher, make_pr(activity=own), T2)
    assert len(fake_launcher.requests) == 1 and state(conn) == PRState.WAITING


def test_my_own_unmarked_comment_counts(conn, cfg, fake_launcher) -> None:
    _waiting(conn, cfg, fake_launcher)
    observe(conn, cfg, fake_launcher, make_pr(activity=(comment(OWNER, T2, "why?"),)), T2)
    assert kinds(fake_launcher)[-1] == (RunKind.REVIEWER, Trigger.HUMAN_COMMENT)


def test_comment_older_than_last_run_is_not_new(conn, cfg, fake_launcher) -> None:
    old = comment("bob", NOW - timedelta(hours=1))
    _waiting(conn, cfg, fake_launcher, make_pr(activity=(old,)))
    prev = db.get_pr(conn, REPO, 1234)
    snap = make_pr(activity=(old,), checks=(CheckRun("ci", "in_progress", None),))
    assert statemachine.detect_changes(prev, snap, NOW, cfg) == []


def test_closed_moves_to_done_and_reopen_wakes(conn, cfg, fake_launcher) -> None:
    _waiting(conn, cfg, fake_launcher)
    rec = observe(conn, cfg, fake_launcher, make_pr(gh_state="merged"), T2)
    assert rec.state == PRState.DONE and len(fake_launcher.requests) == 1
    observe(conn, cfg, fake_launcher, make_pr(gh_state="closed"), T2)
    assert state(conn) == PRState.DONE
    observe(conn, cfg, fake_launcher, make_pr(), T2 + timedelta(minutes=1))
    assert state(conn) == PRState.REVIEWING
    assert kinds(fake_launcher)[-1] == (RunKind.REVIEWER, Trigger.STATE_CHANGE)


def test_closed_untracked_pr_moves_to_done(conn, cfg, fake_launcher) -> None:
    observe(conn, cfg, fake_launcher, untracked())
    assert observe(conn, cfg, fake_launcher, untracked(gh_state="closed")).state == PRState.DONE


def test_large_pr_is_reviewed(conn, cfg, fake_launcher) -> None:
    rec = observe(conn, cfg, fake_launcher, make_pr(additions=3137, deletions=75))
    assert rec.state == PRState.REVIEWING and kinds(fake_launcher) == [
        (RunKind.REVIEWER, Trigger.NEW_PR)
    ]


def test_snoozed_pr_enqueues_only_on_real_change(conn, cfg, fake_launcher) -> None:
    snap = untracked(requested_teams=("inference-sim/core",))
    observe(conn, cfg, fake_launcher, snap)
    db.update_pr(conn, REPO, 1234, snoozed_until=NOW + timedelta(days=1))
    # Joining the team makes it qualify, but nothing on the PR changed: stay quiet.
    observe(conn, cfg, fake_launcher, snap, LATER, teams=["inference-sim/core"])
    assert fake_launcher.requests == [] and state(conn) == PRState.WAITING
    observe(conn, cfg, fake_launcher, replace(snap, head_sha="b" * 40), T2, ["inference-sim/core"])
    assert kinds(fake_launcher) == [(RunKind.REVIEWER, Trigger.NEW_COMMITS)]


# --- my PRs: CI and conflicts are recorded, acted on only with the fixer (v2) -------


def test_my_pr_ci_failure_and_conflict_recorded_not_run_in_v0(conn, cfg, fake_launcher) -> None:
    _waiting(conn, cfg, fake_launcher, mine(mergeable="MERGEABLE"))
    snap = mine(mergeable="CONFLICTING", checks=(CheckRun("ci", "completed", "failure"),))
    prev = db.get_pr(conn, REPO, 1234)
    assert statemachine.detect_changes(prev, snap, NOW, cfg) == [
        Trigger.CI_FAILED,
        Trigger.CONFLICT,
    ]
    rec = observe(conn, cfg, fake_launcher, snap, T2)
    assert rec.checks_state == "failure" and rec.mergeable == "CONFLICTING"
    assert rec.last_activity_at == T2 and rec.state == PRState.WAITING
    assert len(fake_launcher.requests) == 1


def test_others_pr_ci_failure_is_not_a_trigger(conn, cfg, fake_launcher) -> None:
    _waiting(conn, cfg, fake_launcher)
    prev = db.get_pr(conn, REPO, 1234)
    snap = make_pr(mergeable="CONFLICTING", checks=(CheckRun("ci", "completed", "failure"),))
    assert statemachine.detect_changes(prev, snap, NOW, cfg) == []


def test_mergeable_unknown_keeps_last_known_value(conn, cfg, fake_launcher) -> None:
    observe(conn, cfg, fake_launcher, mine(mergeable="CONFLICTING"))
    assert observe(conn, cfg, fake_launcher, mine(), LATER).mergeable == "CONFLICTING"
    prev = db.get_pr(conn, REPO, 1234)
    assert Trigger.CONFLICT not in statemachine.detect_changes(
        prev, mine(mergeable="CONFLICTING"), NOW, cfg
    )


def test_ci_failure_runs_fixer_when_enabled(conn, fixer_cfg, fake_launcher) -> None:
    observe(conn, fixer_cfg, fake_launcher, mine())
    finish(conn, fixer_cfg, fake_launcher, Outcome.READY)
    snap = mine(checks=(CheckRun("ci", "completed", "failure"),))
    assert observe(conn, fixer_cfg, fake_launcher, snap, T2).state == PRState.FIXING
    assert kinds(fake_launcher)[-1] == (RunKind.FIXER, Trigger.CI_FAILED)


def test_ci_failure_waits_for_every_check_and_wakes_blocked_after_a_rerun(
    conn, fixer_cfg, fake_launcher
) -> None:
    """A job that fails while the rest of CI runs starts no fixer yet: its workflow run
    can't be re-run and its log isn't saved until the run finishes (issue #11)."""
    observe(conn, fixer_cfg, fake_launcher, mine())
    finish(conn, fixer_cfg, fake_launcher, Outcome.READY)
    failed, running = CheckRun("test", "completed", "failure"), CheckRun("e2e", "in_progress", None)
    early = observe(conn, fixer_cfg, fake_launcher, mine(checks=(failed, running)), T2)
    assert early.checks_state == "pending" and early.state == PRState.DONE
    done = (failed, CheckRun("e2e", "completed", "success"))
    later = T2 + timedelta(minutes=30)
    assert observe(conn, fixer_cfg, fake_launcher, mine(checks=done), later).state == PRState.FIXING
    assert kinds(fake_launcher)[-1] == (RunKind.FIXER, Trigger.CI_FAILED)
    finish(conn, fixer_cfg, fake_launcher, Outcome.BLOCKED, now=later)
    # The failed job is re-run (by me or the fixer) and fails again: the fixer looks again.
    rerun = (CheckRun("test", "in_progress", None), done[1])
    observe(conn, fixer_cfg, fake_launcher, mine(checks=rerun), later + timedelta(minutes=1))
    again = observe(conn, fixer_cfg, fake_launcher, mine(checks=done), later + timedelta(minutes=9))
    assert again.state == PRState.FIXING
    assert kinds(fake_launcher)[-1] == (RunKind.FIXER, Trigger.CI_FAILED)


# --- transitions after a run (4.2) --------------------------------------------------


@pytest.mark.parametrize(
    ("outcome", "expected"),
    [
        (Outcome.CONTINUE, PRState.WAITING),
        (Outcome.WAITING_ON_CI, PRState.WAITING),
        (Outcome.READY, PRState.DONE),
        (Outcome.REJECT, PRState.DONE),
        (Outcome.CLOSED, PRState.DONE),
    ],
)
def test_reviewer_outcomes(conn, cfg, fake_launcher, outcome, expected) -> None:
    observe(conn, cfg, fake_launcher, make_pr())
    finish(conn, cfg, fake_launcher, outcome)
    assert state(conn) == expected and len(fake_launcher.requests) == 1


def test_my_pr_reviewer_continue_waits_when_fixer_disabled(conn, cfg, fake_launcher) -> None:
    observe(conn, cfg, fake_launcher, mine())
    finish(conn, cfg, fake_launcher, Outcome.CONTINUE)
    assert state(conn) == PRState.WAITING and len(fake_launcher.requests) == 1


def test_failed_run_keeps_state(conn, cfg, fake_launcher) -> None:
    observe(conn, cfg, fake_launcher, make_pr())
    finish(conn, cfg, fake_launcher, None, ok=False)
    assert state(conn) == PRState.REVIEWING and len(fake_launcher.requests) == 1


def test_done_wakes_on_commits_not_comments(conn, cfg, fake_launcher) -> None:
    observe(conn, cfg, fake_launcher, make_pr())
    finish(conn, cfg, fake_launcher, Outcome.READY)
    observe(conn, cfg, fake_launcher, make_pr(activity=(comment("bob", T2),)), T2)
    assert state(conn) == PRState.DONE and len(fake_launcher.requests) == 1
    snap = make_pr(head_sha="b" * 40, activity=(comment("bob", T2),))
    observe(conn, cfg, fake_launcher, snap, T2 + timedelta(minutes=1))
    assert state(conn) == PRState.REVIEWING
    assert kinds(fake_launcher)[-1] == (RunKind.REVIEWER, Trigger.NEW_COMMITS)


def test_fixer_loop(conn, fixer_cfg, fake_launcher) -> None:
    observe(conn, fixer_cfg, fake_launcher, mine())
    finish(conn, fixer_cfg, fake_launcher, Outcome.CONTINUE)
    assert state(conn) == PRState.FIXING
    assert kinds(fake_launcher)[-1] == (RunKind.FIXER, Trigger.FOLLOW_UP)
    finish(conn, fixer_cfg, fake_launcher, Outcome.CONTINUE)
    assert state(conn) == PRState.REVIEWING
    assert kinds(fake_launcher)[-1] == (RunKind.REVIEWER, Trigger.FOLLOW_UP)
    assert db.get_pr(conn, REPO, 1234).round_count == 1
    finish(conn, fixer_cfg, fake_launcher, Outcome.CONTINUE)
    finish(conn, fixer_cfg, fake_launcher, Outcome.DONE)
    assert state(conn) == PRState.DONE and db.get_pr(conn, REPO, 1234).round_count == 2


def _finish_fixer_push(conn, cfg, launcher, pushed: str, poll=None) -> None:
    """The active fixer run, started on the stored head, finishes having pushed pushed;
    poll(), if given, is a poller cycle between the push and on_run_finished."""
    run = db.active_run(conn, REPO, 1234)
    assert run.kind == RunKind.FIXER
    db.mark_run_started(conn, run.id, f"job-{run.id}", LATER)
    result = RunResult(run.id, True, Outcome.CONTINUE, head_sha=run.head_sha, fix_commit=pushed)
    db.finish_run(conn, result, LATER)
    db.settle_fix(conn, result, pushed)
    if poll:
        poll()
    run = db.get_run(conn, run.id)
    statemachine.on_run_finished(conn, cfg, run, result, launcher, lambda *_: None, LATER)


def test_follow_up_after_a_push_targets_the_pushed_commit(conn, fixer_cfg, fake_launcher) -> None:
    observe(conn, fixer_cfg, fake_launcher, mine())
    finish(conn, fixer_cfg, fake_launcher, Outcome.CONTINUE)
    # The poller hasn't seen the push yet: the stored head is still the fixer's start.
    _finish_fixer_push(conn, fixer_cfg, fake_launcher, "b" * 40)
    assert kinds(fake_launcher)[-1] == (RunKind.REVIEWER, Trigger.FOLLOW_UP)
    assert fake_launcher.requests[-1].head_sha == "b" * 40
    assert db.active_run(conn, REPO, 1234).head_sha == "b" * 40
    assert db.get_pr(conn, REPO, 1234).head_sha == "b" * 40
    _start_active(conn)
    # When the poller sees the pushed head, it isn't new commits for another run.
    rec = observe(conn, fixer_cfg, fake_launcher, mine(head_sha="b" * 40), LATER)
    assert not rec.dirty and len(fake_launcher.requests) == 3


def test_push_never_rolls_back_a_newer_head(conn, fixer_cfg, fake_launcher) -> None:
    observe(conn, fixer_cfg, fake_launcher, mine())
    finish(conn, fixer_cfg, fake_launcher, Outcome.CONTINUE)
    # Someone pushed again right after the fixer, and the poller saw it first.
    newer = mine(head_sha="c" * 40)
    poll = lambda: observe(conn, fixer_cfg, fake_launcher, newer, LATER)  # noqa: E731
    _finish_fixer_push(conn, fixer_cfg, fake_launcher, "b" * 40, poll)
    assert db.get_pr(conn, REPO, 1234).head_sha == "c" * 40
    assert {r.head_sha for r in fake_launcher.requests[2:]} == {"c" * 40}


def test_fixer_blocked(conn, fixer_cfg, fake_launcher) -> None:
    observe(conn, fixer_cfg, fake_launcher, mine())
    finish(conn, fixer_cfg, fake_launcher, Outcome.CONTINUE)
    finish(conn, fixer_cfg, fake_launcher, Outcome.BLOCKED)
    assert state(conn) == PRState.BLOCKED and len(fake_launcher.requests) == 2


def test_fixer_round_cap(conn, fixer_cfg, fake_launcher) -> None:
    observe(conn, fixer_cfg, fake_launcher, mine())
    for _ in range(fixer_cfg.fixer.max_rounds):
        finish(conn, fixer_cfg, fake_launcher, Outcome.CONTINUE)  # reviewer
        finish(conn, fixer_cfg, fake_launcher, Outcome.CONTINUE)  # fixer
    assert state(conn) == PRState.BLOCKED
    assert db.get_pr(conn, REPO, 1234).round_count == fixer_cfg.fixer.max_rounds
    assert db.active_run(conn, REPO, 1234) is None


# --- dirty flag ----------------------------------------------------------------------


def _start_active(conn) -> None:
    run = db.active_run(conn, REPO, 1234)
    db.mark_run_started(conn, run.id, "job", NOW)


def test_change_during_run_sets_dirty_and_reruns(conn, cfg, fake_launcher) -> None:
    observe(conn, cfg, fake_launcher, make_pr())
    _start_active(conn)
    rec = observe(conn, cfg, fake_launcher, make_pr(head_sha="b" * 40), LATER)
    assert rec.dirty and len(fake_launcher.requests) == 1
    finish(conn, cfg, fake_launcher, Outcome.READY)
    rec = db.get_pr(conn, REPO, 1234)
    assert not rec.dirty and rec.state == PRState.REVIEWING
    assert kinds(fake_launcher)[-1] == (RunKind.REVIEWER, Trigger.FOLLOW_UP)
    assert fake_launcher.requests[-1].head_sha == "b" * 40


def test_dirty_failed_run_still_reruns(conn, cfg, fake_launcher) -> None:
    observe(conn, cfg, fake_launcher, make_pr())
    _start_active(conn)
    observe(conn, cfg, fake_launcher, make_pr(head_sha="b" * 40), LATER)
    finish(conn, cfg, fake_launcher, None, ok=False)
    assert kinds(fake_launcher)[-1] == (RunKind.REVIEWER, Trigger.FOLLOW_UP)


def test_change_while_queued_does_not_set_dirty(conn, cfg, fake_launcher) -> None:
    observe(conn, cfg, fake_launcher, make_pr())
    rec = observe(conn, cfg, fake_launcher, make_pr(head_sha="b" * 40), LATER)
    assert not rec.dirty and len(fake_launcher.requests) == 1


def test_dirty_with_fixer_follow_up_enqueues_once(conn, fixer_cfg, fake_launcher) -> None:
    observe(conn, fixer_cfg, fake_launcher, mine())
    _start_active(conn)
    observe(conn, fixer_cfg, fake_launcher, mine(head_sha="b" * 40), LATER)
    finish(conn, fixer_cfg, fake_launcher, Outcome.CONTINUE)
    assert kinds(fake_launcher)[1:] == [(RunKind.FIXER, Trigger.FOLLOW_UP)]
    assert not db.get_pr(conn, REPO, 1234).dirty


def test_pr_closed_during_run_gets_no_follow_up(conn, cfg, fake_launcher) -> None:
    observe(conn, cfg, fake_launcher, make_pr())
    _start_active(conn)
    observe(conn, cfg, fake_launcher, make_pr(gh_state="closed"), LATER)
    finish(conn, cfg, fake_launcher, Outcome.CONTINUE)
    assert state(conn) == PRState.DONE and len(fake_launcher.requests) == 1


def test_manual_run_on_untracked_pr_keeps_it_untracked(conn, cfg, fake_launcher) -> None:
    observe(conn, cfg, fake_launcher, untracked())
    fake_launcher.enqueue(RunRequest(REPO, 1234, RunKind.REVIEWER, Trigger.MANUAL, "a", "manual"))
    finish(conn, cfg, fake_launcher, Outcome.CONTINUE)
    assert state(conn) == PRState.UNTRACKED


def test_request_during_manual_run_tracks_and_reruns(conn, cfg, fake_launcher) -> None:
    observe(conn, cfg, fake_launcher, untracked())
    fake_launcher.enqueue(RunRequest(REPO, 1234, RunKind.REVIEWER, Trigger.MANUAL, "a", "manual"))
    _start_active(conn)
    rec = observe(conn, cfg, fake_launcher, make_pr(), LATER)
    assert rec.state == PRState.REVIEWING and rec.dirty
    finish(conn, cfg, fake_launcher, Outcome.CONTINUE)
    assert kinds(fake_launcher)[-1] == (RunKind.REVIEWER, Trigger.FOLLOW_UP)


# --- dormancy (48h) ------------------------------------------------------------------


def test_sweep_dormant_and_wake(conn, cfg, fake_launcher) -> None:
    _waiting(conn, cfg, fake_launcher)
    assert statemachine.sweep_dormant(conn, cfg, NOW + timedelta(hours=47)) == []
    later = NOW + timedelta(hours=48)
    assert statemachine.sweep_dormant(conn, cfg, later) == [(REPO, 1234)]
    assert state(conn) == PRState.DORMANT
    observe(conn, cfg, fake_launcher, make_pr(head_sha="b" * 40), later)
    assert state(conn) == PRState.REVIEWING
    assert kinds(fake_launcher)[-1] == (RunKind.REVIEWER, Trigger.NEW_COMMITS)


def test_dormant_wakes_to_waiting_on_v0_ci_failure(conn, cfg, fake_launcher) -> None:
    _waiting(conn, cfg, fake_launcher, mine())
    later = NOW + timedelta(days=3)
    statemachine.sweep_dormant(conn, cfg, later)
    snap = mine(checks=(CheckRun("ci", "completed", "failure"),))
    assert observe(conn, cfg, fake_launcher, snap, later).state == PRState.WAITING


def test_sweep_skips_untracked_done_and_active(conn, cfg, fake_launcher) -> None:
    observe(conn, cfg, fake_launcher, make_pr(1))  # REVIEWING, queued run
    observe(conn, cfg, fake_launcher, untracked(number=2))
    observe(conn, cfg, fake_launcher, make_pr(3, gh_state="closed"))
    assert statemachine.sweep_dormant(conn, cfg, NOW + timedelta(days=5)) == []


# --- review request filtering and concurrency -----------------------------------------


@pytest.mark.parametrize(
    ("event", "triggers"),
    [
        (ReviewRequestEvent(OWNER.upper(), False, LATER), True),
        (ReviewRequestEvent("inference-sim/core", True, LATER), True),
        (ReviewRequestEvent("bob", False, LATER), False),  # someone else's request
        (ReviewRequestEvent("inference-sim/other", True, LATER), False),  # not my team
    ],
)
def test_only_requests_for_me_or_my_teams_trigger(conn, cfg, fake_launcher, event, triggers):
    observe(conn, cfg, fake_launcher, make_pr())
    finish(conn, cfg, fake_launcher, Outcome.CONTINUE)
    snap = make_pr(requested_reviewers=(), review_requests=(event,), updated_at=LATER)
    observe(conn, cfg, fake_launcher, snap, LATER + timedelta(minutes=1), ["inference-sim/core"])
    expected = [(RunKind.REVIEWER, Trigger.REVIEW_REQUESTED)] if triggers else []
    assert kinds(fake_launcher)[1:] == expected


def test_team_requests_ignored_when_disabled(conn, cfg, fake_launcher) -> None:
    review = cfg.review.model_copy(update={"include_team_requests": False})
    cfg = cfg.model_copy(update={"review": review})
    observe(conn, cfg, fake_launcher, make_pr())
    finish(conn, cfg, fake_launcher, Outcome.CONTINUE)
    event = ReviewRequestEvent("inference-sim/core", True, LATER)
    snap = make_pr(requested_reviewers=(), review_requests=(event,), updated_at=LATER)
    observe(conn, cfg, fake_launcher, snap, LATER + timedelta(minutes=1), ["inference-sim/core"])
    assert len(fake_launcher.requests) == 1


def test_run_finishing_mid_observe_is_not_lost(
    conn, cfg, fake_launcher, db_path, monkeypatch
) -> None:
    """The launcher thread finishing a run while the poller thread is between reading and
    writing the PR row must see the poller's dirty flag, not overwrite it."""
    observe(conn, cfg, fake_launcher, make_pr())
    run = db.active_run(conn, REPO, 1234)
    db.mark_run_started(conn, run.id, "job", NOW)
    real_upsert = statemachine.db.upsert_pr
    finisher_blocked = []

    def finish_on_other_thread() -> None:
        other = db.connect(db_path)
        try:
            result = RunResult(run_id=run.id, ok=True, outcome=Outcome.CONTINUE)
            db.finish_run(other, result, LATER)
            statemachine.on_run_finished(
                other, cfg, db.get_run(other, run.id), result, fake_launcher, lambda *_: None, LATER
            )
        finally:
            other.close()

    def upsert_mid_observe(c, rec):
        monkeypatch.setattr(statemachine.db, "upsert_pr", real_upsert)
        t = threading.Thread(target=finish_on_other_thread)
        t.start()
        t.join(timeout=0.3)
        finisher_blocked.append(t.is_alive())  # waits for observe to finish its write
        real_upsert(c, rec)
        threads.append(t)

    threads: list[threading.Thread] = []
    monkeypatch.setattr(statemachine.db, "upsert_pr", upsert_mid_observe)
    new_head = make_pr(head_sha="b" * 40, updated_at=LATER)
    assert observe(conn, cfg, fake_launcher, new_head, LATER).dirty
    threads[0].join(timeout=5)
    assert finisher_blocked == [True]
    pr = db.get_pr(conn, REPO, 1234)
    assert not pr.dirty and pr.state == PRState.REVIEWING
    assert kinds(fake_launcher)[-1] == (RunKind.REVIEWER, Trigger.FOLLOW_UP)
    assert fake_launcher.requests[-1].head_sha == "b" * 40


# --- v2: the fixer on my PRs, and pings (4.4, 5.1) ------------------------------------

GREEN = (CheckRun("ci", "completed", "success"),)


def test_human_comment_on_my_pr_runs_the_fixer(conn, fixer_cfg, fake_launcher) -> None:
    observe(conn, fixer_cfg, fake_launcher, mine())
    finish(conn, fixer_cfg, fake_launcher, Outcome.CONTINUE)  # reviewer -> fixer
    finish(conn, fixer_cfg, fake_launcher, Outcome.DONE)
    snap = mine(activity=(comment("bob", T2, "Please rename this."),))
    assert observe(conn, fixer_cfg, fake_launcher, snap, T2).state == PRState.FIXING
    assert kinds(fake_launcher)[-1] == (RunKind.FIXER, Trigger.HUMAN_COMMENT)


def test_human_comment_goes_to_reviewer_when_fixer_ignores_comments(
    conn, fixer_cfg, fake_launcher
) -> None:
    fixer = fixer_cfg.fixer.model_copy(update={"respond_to_human_comments": False})
    cfg = fixer_cfg.model_copy(update={"fixer": fixer})
    observe(conn, cfg, fake_launcher, mine())
    finish(conn, cfg, fake_launcher, Outcome.CONTINUE)
    finish(conn, cfg, fake_launcher, Outcome.CONTINUE)  # fixer -> reviewer
    finish(conn, cfg, fake_launcher, Outcome.CONTINUE)  # reviewer -> fixer
    finish(conn, cfg, fake_launcher, Outcome.BLOCKED)
    observe(conn, cfg, fake_launcher, mine(activity=(comment("bob", T2),)), T2)
    assert state(conn) == PRState.BLOCKED  # comments don't wake it without the fixer


def test_person_waking_finished_pr_resets_rounds(conn, fixer_cfg, fake_launcher) -> None:
    observe(conn, fixer_cfg, fake_launcher, mine())
    finish(conn, fixer_cfg, fake_launcher, Outcome.CONTINUE)
    finish(conn, fixer_cfg, fake_launcher, Outcome.BLOCKED)
    assert db.get_pr(conn, REPO, 1234).round_count == 1
    observe(conn, fixer_cfg, fake_launcher, mine(activity=(comment(OWNER, T2, "Try X."),)), T2)
    pr = db.get_pr(conn, REPO, 1234)
    assert (pr.state, pr.round_count) == (PRState.FIXING, 0)


def test_ci_failure_waking_done_pr_keeps_rounds(conn, fixer_cfg, fake_launcher) -> None:
    observe(conn, fixer_cfg, fake_launcher, mine())
    finish(conn, fixer_cfg, fake_launcher, Outcome.CONTINUE)
    finish(conn, fixer_cfg, fake_launcher, Outcome.CONTINUE)
    finish(conn, fixer_cfg, fake_launcher, Outcome.READY)
    snap = mine(checks=(CheckRun("ci", "completed", "failure"),))
    observe(conn, fixer_cfg, fake_launcher, snap, T2)
    pr = db.get_pr(conn, REPO, 1234)
    assert (pr.state, pr.round_count) == (PRState.FIXING, 1)


def test_ready_ping_waits_for_green_ci_and_fires_once(conn, fixer_cfg, fake_launcher) -> None:
    pings: list[str] = []
    observe(conn, fixer_cfg, fake_launcher, mine(mergeable="MERGEABLE"), notify=pings.append)
    pending = mine(mergeable="MERGEABLE", checks=(CheckRun("ci", "in_progress", None),))
    observe(conn, fixer_cfg, fake_launcher, pending, NOW, notify=pings.append)
    finish(conn, fixer_cfg, fake_launcher, Outcome.READY, notify=pings.append)
    assert pings == []  # CI still running
    green = mine(mergeable="MERGEABLE", checks=GREEN)
    observe(conn, fixer_cfg, fake_launcher, green, T2, notify=pings.append)
    observe(conn, fixer_cfg, fake_launcher, green, T2, notify=pings.append)
    assert len(pings) == 1 and "Ready to merge" in pings[0] and "#1234" in pings[0]


def test_ready_ping_right_after_review_when_green(conn, fixer_cfg, fake_launcher) -> None:
    pings: list[str] = []
    observe(conn, fixer_cfg, fake_launcher, mine(mergeable="MERGEABLE", checks=GREEN))
    finish(conn, fixer_cfg, fake_launcher, Outcome.READY, notify=pings.append)
    assert len(pings) == 1


PENDING = (CheckRun("ci", "in_progress", None),)


def test_waiting_on_ci_reruns_reviewer_once_when_ci_goes_green(
    conn, fixer_cfg, fake_launcher
) -> None:
    """Issue #13: a review that only waited on CI skips the fixer, and CI finishing green
    brings the reviewer back once for its merge verdict and the ready ping."""
    pings: list[str] = []
    snap = mine(mergeable="MERGEABLE", checks=PENDING)
    observe(conn, fixer_cfg, fake_launcher, snap, notify=pings.append)
    finish(conn, fixer_cfg, fake_launcher, Outcome.WAITING_ON_CI, notify=pings.append)
    assert state(conn) == PRState.WAITING and len(fake_launcher.requests) == 1
    green = replace(snap, checks=GREEN)
    assert observe(conn, fixer_cfg, fake_launcher, green, T2).state == PRState.REVIEWING
    assert kinds(fake_launcher)[1:] == [(RunKind.REVIEWER, Trigger.CI_FINISHED)]
    finish(conn, fixer_cfg, fake_launcher, Outcome.READY, now=T2, notify=pings.append)
    assert len(pings) == 1 and "Ready to merge" in pings[0]
    # A flaky job re-run on the same head that ends green again posts nothing new.
    later = T2 + timedelta(minutes=10)
    observe(conn, fixer_cfg, fake_launcher, snap, later)
    observe(conn, fixer_cfg, fake_launcher, green, later + timedelta(minutes=5))
    assert len(fake_launcher.requests) == 2


def test_waiting_on_ci_catches_ci_finishing_during_the_review(conn, cfg, fake_launcher) -> None:
    observe(conn, cfg, fake_launcher, make_pr(checks=PENDING))
    observe(conn, cfg, fake_launcher, make_pr(checks=GREEN), LATER)  # mid-run: only dirty
    db.update_pr(conn, REPO, 1234, dirty=False)
    finish(conn, cfg, fake_launcher, Outcome.WAITING_ON_CI)
    observe(conn, cfg, fake_launcher, make_pr(checks=GREEN), T2)  # snapshot unchanged
    assert kinds(fake_launcher)[1:] == [(RunKind.REVIEWER, Trigger.CI_FINISHED)]
    observe(conn, cfg, fake_launcher, make_pr(checks=GREEN), T2 + timedelta(minutes=1))
    assert len(fake_launcher.requests) == 2


def test_waiting_on_ci_claim_survives_a_snooze(conn, cfg, fake_launcher) -> None:
    observe(conn, cfg, fake_launcher, make_pr(checks=PENDING))
    observe(conn, cfg, fake_launcher, make_pr(checks=GREEN), LATER)  # mid-run: only dirty
    db.update_pr(conn, REPO, 1234, dirty=False)
    finish(conn, cfg, fake_launcher, Outcome.WAITING_ON_CI)
    db.update_pr(conn, REPO, 1234, snoozed_until=T2 + timedelta(hours=1))
    observe(conn, cfg, fake_launcher, make_pr(checks=GREEN), T2)  # snoozed, unchanged
    assert len(fake_launcher.requests) == 1
    observe(conn, cfg, fake_launcher, make_pr(checks=GREEN), T2 + timedelta(hours=2))
    assert kinds(fake_launcher)[1:] == [(RunKind.REVIEWER, Trigger.CI_FINISHED)]


def test_waiting_on_ci_red_goes_to_the_fixer(conn, fixer_cfg, fake_launcher) -> None:
    observe(conn, fixer_cfg, fake_launcher, mine(checks=PENDING))
    finish(conn, fixer_cfg, fake_launcher, Outcome.WAITING_ON_CI)
    red = mine(checks=(CheckRun("ci", "completed", "failure"),))
    assert observe(conn, fixer_cfg, fake_launcher, red, T2).state == PRState.FIXING
    assert kinds(fake_launcher)[1:] == [(RunKind.FIXER, Trigger.CI_FAILED)]


def test_no_ready_ping_with_a_conflict_or_for_others(conn, fixer_cfg, fake_launcher) -> None:
    pings: list[str] = []
    observe(conn, fixer_cfg, fake_launcher, mine(mergeable="CONFLICTING", checks=GREEN))
    finish(conn, fixer_cfg, fake_launcher, Outcome.READY, notify=pings.append)
    assert pings == []
    other = make_pr(number=7, mergeable="MERGEABLE", checks=GREEN)
    rec = observe(conn, fixer_cfg, fake_launcher, other, notify=pings.append)
    assert rec.state == PRState.REVIEWING and pings == []


def test_blocked_and_rejected_pings(conn, fixer_cfg, fake_launcher) -> None:
    pings: list[str] = []
    observe(conn, fixer_cfg, fake_launcher, mine())
    finish(conn, fixer_cfg, fake_launcher, Outcome.CONTINUE, notify=pings.append)
    finish(
        conn,
        fixer_cfg,
        fake_launcher,
        Outcome.BLOCKED,
        detail="ambiguous conflict",
        notify=pings.append,
    )
    assert len(pings) == 1 and "Fixer blocked" in pings[0] and "ambiguous conflict" in pings[0]
    observe(conn, fixer_cfg, fake_launcher, mine(head_sha="b" * 40), T2)
    finish(conn, fixer_cfg, fake_launcher, Outcome.REJECT, detail="duplicate", notify=pings.append)
    assert "recommends rejecting" in pings[1] and "duplicate" in pings[1]


def test_round_cap_ping(conn, fixer_cfg, fake_launcher) -> None:
    pings: list[str] = []
    observe(conn, fixer_cfg, fake_launcher, mine())
    for _ in range(fixer_cfg.fixer.max_rounds):
        finish(conn, fixer_cfg, fake_launcher, Outcome.CONTINUE, notify=pings.append)
        finish(conn, fixer_cfg, fake_launcher, Outcome.CONTINUE, notify=pings.append)
    assert len(pings) == 1 and "5 of 5 fixer rounds used" in pings[0]
