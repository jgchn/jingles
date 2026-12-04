"""Poller tests (owner: core) with FakeGitHub."""

import threading
from datetime import timedelta

import pytest

from conftest import NOW, OWNER, REPO, make_issue, make_pr
from jingles import db, poller
from jingles.github import GitHubAuthError, GitHubError
from jingles.types import (
    AlertKind,
    CheckRun,
    HeldRun,
    PRActivity,
    PRState,
    RunKind,
    RunResult,
    Trigger,
)

OTHER = "inference-sim/accuracy-dashboard"


@pytest.fixture
def clock(monkeypatch):
    """Mutable poll time: set clock[0]."""
    t = [NOW]
    monkeypatch.setattr(poller, "utcnow", lambda: t[0])
    return t


@pytest.fixture
def make_poller(cfg, db_path, fake_github, fake_launcher, alert):
    return lambda: poller.Poller(cfg, db_path, fake_github, fake_launcher, alert)


def get_calls(fake_github) -> list[str]:
    calls = [c for c in fake_github.calls if c.startswith("get_pr")]
    fake_github.calls.clear()
    return calls


def test_poll_observes_prs_and_upserts_issues(
    clock, make_poller, fake_github, fake_launcher, conn
) -> None:
    fake_github.add_pr(make_pr())
    fake_github.add_pr(make_pr(5, requested_reviewers=()))
    fake_github.issues = [
        make_issue(),
        make_issue(9, created_at=NOW - timedelta(days=3), updated_at=NOW - timedelta(days=3)),
    ]
    make_poller().poll_once()
    assert db.get_pr(conn, REPO, 1234).state == PRState.REVIEWING
    assert db.get_pr(conn, REPO, 5).state == PRState.UNTRACKED
    assert [(r.kind, r.trigger) for r in fake_launcher.requests] == [
        (RunKind.REVIEWER, Trigger.NEW_PR)
    ]
    # First cycle without a digest backfills one day of issues.
    assert [i.number for i in db.list_issues_created_since(conn, NOW - timedelta(days=7))] == [1246]


def test_refetches_only_changed_prs_but_mine_every_cycle(clock, make_poller, fake_github) -> None:
    fake_github.add_pr(make_pr(1))
    fake_github.add_pr(make_pr(2, author=OWNER, requested_reviewers=()))
    p = make_poller()
    p.poll_once()
    assert sorted(get_calls(fake_github)) == [f"get_pr {REPO}#1", f"get_pr {REPO}#2"]
    clock[0] = NOW + timedelta(minutes=1)
    p.poll_once()
    assert get_calls(fake_github) == [f"get_pr {REPO}#2"]
    fake_github.add_pr(make_pr(1, updated_at=NOW + timedelta(minutes=1)))
    p.poll_once()
    assert sorted(get_calls(fake_github)) == [f"get_pr {REPO}#1", f"get_pr {REPO}#2"]


def test_held_review_is_polled_until_ci_passes_and_ptal_gets_eyes(
    clock, cfg, db_path, fake_github, fake_launcher, alert, conn
) -> None:
    """CI finishing doesn't change updated_at, so a held PR is fetched every cycle; a
    "PTAL" while it waits gets an eyes reaction (auto mode)."""
    auto = cfg.review.posting.model_copy(update={"others_prs": "auto"})
    cfg = cfg.model_copy(update={"review": cfg.review.model_copy(update={"posting": auto})})
    pending = (CheckRun("ci", "in_progress", None),)
    fake_github.add_pr(make_pr(checks=pending))
    p = poller.Poller(cfg, db_path, fake_github, fake_launcher, alert)
    p.poll_once()
    assert fake_launcher.requests == [] and fake_github.reactions == []
    get_calls(fake_github)
    ptal = PRActivity("comment", "alice", NOW + timedelta(seconds=30), "PTAL", False, id=41)
    fake_github.add_pr(make_pr(head_sha="b" * 40, checks=pending, activity=(ptal,)))
    for minutes in (1, 2):  # the second cycle: unchanged, yet fetched
        clock[0] = NOW + timedelta(minutes=minutes)
        p.poll_once()
        assert get_calls(fake_github) == [f"get_pr {REPO}#1234"]
    assert fake_launcher.requests == [] and fake_github.reactions == [("comment", 41, "eyes")]
    fake_github.add_pr(make_pr(head_sha="b" * 40, activity=(ptal,)))  # green, same updated_at
    p.poll_once()
    assert [r.trigger for r in fake_launcher.requests] == [Trigger.CI_FINISHED]
    assert len(fake_github.reactions) == 1


def test_held_runs_are_not_refetched_without_the_ci_approver(
    clock, make_poller, fake_github
) -> None:
    held = (HeldRun(9, "CI", ".github/workflows/ci.yml"),)
    fake_github.add_pr(make_pr(requested_reviewers=(), checks=(), held_runs=held))
    p = make_poller()
    p.poll_once()
    assert get_calls(fake_github) == [f"get_pr {REPO}#1234"]
    clock[0] = NOW + timedelta(minutes=1)
    p.poll_once()
    assert get_calls(fake_github) == []


def test_pr_missing_from_open_list_is_refetched_and_done(
    clock, make_poller, fake_github, conn
) -> None:
    fake_github.add_pr(make_pr())
    p = make_poller()
    p.poll_once()
    fake_github.add_pr(make_pr(gh_state="merged"))
    p.poll_once()
    assert db.get_pr(conn, REPO, 1234).state == PRState.DONE
    get_calls(fake_github)
    p.poll_once()  # DONE rows are no longer open, so no more refetches
    assert get_calls(fake_github) == []


def test_teams_refreshed_daily_and_used(clock, make_poller, fake_github, conn) -> None:
    fake_github.teams = ["inference-sim/core"]
    fake_github.add_pr(make_pr(requested_reviewers=(), requested_teams=("inference-sim/core",)))
    p = make_poller()
    p.poll_once()
    assert db.get_pr(conn, REPO, 1234).requested_via == "inference-sim/core"
    fake_github.teams = []
    clock[0] = NOW + timedelta(hours=23)
    p.poll_once()
    assert db.list_teams(conn) == ["inference-sim/core"]
    clock[0] = NOW + timedelta(hours=24)
    p.poll_once()
    assert db.list_teams(conn) == []


def test_issues_since_last_cycle(clock, make_poller, fake_github, conn) -> None:
    db.set_kv_time(conn, db.KV_LAST_DIGEST_AT, NOW - timedelta(hours=5))
    seen = []
    fake_github.list_issues = lambda repo, since: seen.append((repo, since)) or []
    p = make_poller()
    p.poll_once()
    clock[0] = NOW + timedelta(minutes=1)
    p.poll_once()
    assert seen[0] == (REPO, NOW - timedelta(hours=5))
    assert seen[len(p._cfg.repos)] == (REPO, NOW)


def test_auth_error_alerts_and_other_repos_continue(
    clock, make_poller, fake_github, alerts, conn
) -> None:
    fake_github.add_pr(make_pr(repo=OTHER, url="u"))
    real = fake_github.list_open_prs

    def list_open_prs(repo):
        if repo == REPO:
            raise GitHubAuthError("bad credentials", 401)
        return real(repo)

    fake_github.list_open_prs = list_open_prs
    make_poller().poll_once()
    assert [k for k, _ in alerts] == [AlertKind.GITHUB_AUTH]
    assert db.get_pr(conn, OTHER, 1234) is not None


def test_one_pr_error_alerts_and_continues(clock, make_poller, fake_github, alerts, conn) -> None:
    fake_github.add_pr(make_pr(1))
    fake_github.add_pr(make_pr(2))
    real = fake_github.get_pr

    def get_pr(repo, number):
        if number == 1:
            raise GitHubError("boom", 502)
        return real(repo, number)

    fake_github.get_pr = get_pr
    p = make_poller()
    p.poll_once()
    assert [k for k, _ in alerts] == [AlertKind.GITHUB_ERROR]
    assert db.get_pr(conn, REPO, 1) is None and db.get_pr(conn, REPO, 2) is not None
    fake_github.get_pr = real  # the failed PR is retried next cycle
    p.poll_once()
    assert db.get_pr(conn, REPO, 1) is not None


def test_poll_sweeps_dormant(clock, make_poller, fake_github, fake_launcher, conn) -> None:
    fake_github.add_pr(make_pr())
    p = make_poller()
    p.poll_once()
    db.update_pr(conn, REPO, 1234, state=PRState.WAITING)
    for run in db.list_runs(conn):
        db.finish_run(conn, RunResult(run_id=run.id, ok=False, error="test"), NOW)
    clock[0] = NOW + timedelta(hours=49)
    p.poll_once()
    assert db.get_pr(conn, REPO, 1234).state == PRState.DORMANT


def test_run_forever_survives_errors_and_stops(make_poller, monkeypatch) -> None:
    p = make_poller()
    stop = threading.Event()
    calls = []

    def poll_once():
        calls.append(1)
        if len(calls) == 2:
            stop.set()
        raise RuntimeError("bug")

    monkeypatch.setattr(p, "poll_once", poll_once)
    p.run_forever(stop, interval_s=0)
    assert len(calls) == 2


def test_unexpected_pr_error_is_isolated_and_alerts_after_three_cycles(
    clock, make_poller, fake_github, alerts, conn, monkeypatch
) -> None:
    fake_github.add_pr(make_pr(1))
    fake_github.add_pr(make_pr(2))
    real = poller.statemachine.observe

    def observe(conn, cfg, snap, *args):
        if snap.number == 1:
            raise ValueError("bug")
        return real(conn, cfg, snap, *args)

    monkeypatch.setattr(poller.statemachine, "observe", observe)
    swept = []
    monkeypatch.setattr(poller.statemachine, "sweep_dormant", lambda *a: swept.append(1))
    p = make_poller()
    for cycle in range(3):
        clock[0] = NOW + timedelta(minutes=cycle)
        p.poll_once()
        assert db.get_pr(conn, REPO, 2) is not None and len(swept) == cycle + 1
        assert len(alerts) == (cycle == 2)
    assert alerts[0][0] == AlertKind.POLLER and f"{REPO}#1" in alerts[0][1]
    monkeypatch.setattr(poller.statemachine, "observe", real)
    p.poll_once()  # recovers, and the failure count resets
    assert db.get_pr(conn, REPO, 1) is not None and not p._failures


def test_failing_repo_does_not_stop_other_repos_or_sweep(
    clock, make_poller, fake_github, alerts, conn, monkeypatch
) -> None:
    fake_github.add_pr(make_pr(repo=OTHER, url="u"))
    real = fake_github.list_open_prs

    def list_open_prs(repo):
        if repo == REPO:
            raise KeyError("unexpected payload")
        return real(repo)

    fake_github.list_open_prs = list_open_prs
    swept = []
    monkeypatch.setattr(poller.statemachine, "sweep_dormant", lambda *a: swept.append(1))
    make_poller().poll_once()
    assert db.get_pr(conn, OTHER, 1234) is not None and swept == [1]
