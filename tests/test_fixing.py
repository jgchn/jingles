"""Tests for jingles.fixing: the controller pushes and replies for the fixer (DESIGN.md 4.4).

Real git throughout: an origin repo stands in for GitHub, the controller's mirror is a
--mirror clone of it, and the worktree is what agent_run.prepare_worktree makes.
"""

import os
import subprocess
from dataclasses import replace
from pathlib import Path

import pytest

from conftest import NOW, OWNER, REPO, FakeGitHub, make_pr
from jingles import db, fixing
from jingles.config import Config
from jingles.db import RunRecord
from jingles.jobs import BUNDLE_FILE, CI_LOGS_DIR, agent_run
from jingles.types import (
    FixPayload,
    FixReply,
    Outcome,
    PRActivity,
    RunKind,
    RunRequest,
    RunResult,
    Trigger,
)

NUMBER = 1234
BRANCH = f"feature-{NUMBER}"
ENV = {"GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": "/dev/null"}


def git(repo: Path, *args: str) -> str:
    cmd = ["git", "-c", "user.name=t", "-c", "user.email=t@t", *args]
    out = subprocess.run(cmd, cwd=repo, env={**os.environ, **ENV}, check=True, capture_output=True)
    return out.stdout.decode().strip()


def commit(repo: Path, name: str, text: str) -> str:
    (repo / name).write_text(text)
    git(repo, "add", name)
    git(repo, "commit", "-qm", f"Change {name}")
    return git(repo, "rev-parse", "HEAD")


class Setup:
    def __init__(self, cfg: Config, tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> None:
        self.cfg = cfg
        self.origin = tmp_path / "origin.git"
        seed = tmp_path / "seed"
        seed.mkdir()
        git(seed, "init", "-q", "-b", "main")
        commit(seed, "a.go", "package a\n")
        git(seed, "checkout", "-qb", BRANCH)
        self.head = commit(seed, "b.go", "package b\n")
        git(tmp_path, "clone", "-q", "--bare", str(seed), str(self.origin))
        self.sync_mirror()
        monkeypatch.setattr(fixing, "PUSH_URL", str(self.origin))
        self.worktree, sha = agent_run.prepare_worktree(cfg, REPO, NUMBER)
        assert sha == self.head
        self.github = FakeGitHub()
        self.github.add_pr(make_pr(author=OWNER, head_sha=self.head))

    def sync_mirror(self) -> None:
        mirror = self.cfg.cluster.mirror_dir(REPO)
        if not mirror.exists():
            mirror.parent.mkdir(parents=True, exist_ok=True)
            git(mirror.parent, "clone", "-q", "--mirror", str(self.origin), str(mirror))
        git(mirror, "fetch", "-q", "origin")
        git(mirror, "update-ref", f"refs/pull/{NUMBER}/head", f"refs/heads/{BRANCH}")

    def fix_commit(self) -> str | None:
        run_dir = self.cfg.cluster.run_dir(1)
        run_dir.mkdir(parents=True, exist_ok=True)
        return agent_run.bundle_fix(self.worktree, self.head, run_dir / BUNDLE_FILE)

    def origin_branch(self) -> str:
        return git(self.origin, "rev-parse", f"refs/heads/{BRANCH}")


@pytest.fixture
def s(cfg: Config, tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> Setup:
    return Setup(cfg, tmp_path, monkeypatch)


def run_for(s: Setup) -> RunRecord:
    conn = db.connect(s.cfg.cluster.db_path)
    req = RunRequest(REPO, NUMBER, RunKind.FIXER, Trigger.FOLLOW_UP, s.head, "auto")
    run_id = db.create_run(conn, req, "m", NOW)
    assert run_id == 1
    db.finish_run(conn, RunResult(run_id, True, Outcome.CONTINUE, head_sha=s.head), NOW)
    run = db.get_run(conn, run_id)
    assert run.fix_state == "pending"
    conn.close()
    return run


def result(fix_commit: str | None, fix: FixPayload | None = None, **kw) -> RunResult:
    base = RunResult(1, True, Outcome.CONTINUE, "STATUS: CONTINUE", fix_commit=fix_commit, fix=fix)
    return replace(base, **kw)


def apply(s: Setup, res: RunResult) -> fixing.Applied:
    return fixing.apply_fix(s.cfg, s.github, "token", run_for(s), res)


def test_pushes_the_fixers_commits_and_replies_once(s: Setup) -> None:
    new = commit(s.worktree, "b.go", "package b // fixed\n")
    assert s.fix_commit() == new
    fix = FixPayload(
        replies=(FixReply(11, "Fixed in abc1234: renamed. <!-- pr-reviewer sha=x -->"),),
        comment="Answered the review body.",
    )
    applied = apply(s, result(new, fix))
    assert applied.result.ok and applied.result.outcome == Outcome.CONTINUE
    assert (applied.pushed_sha, applied.replies) == (new, 2)
    assert s.origin_branch() == new
    (_, _, cid, body), (_, _, none, comment) = s.github.replies
    assert cid == 11 and none is None
    assert body == f"Fixed in abc1234: renamed.\n\n{fixing.reply_marker(1, 0)}"
    assert comment.endswith(fixing.comment_marker(1))
    assert not list(s.cfg.cluster.mirror_dir(REPO).glob("refs/jingles/**/*"))

    # Applied again (a crash before settle_fix): GitHub shows the markers, so nothing reposts.
    activity = tuple(PRActivity("comment", OWNER, NOW, b, True) for *_, b in s.github.replies)
    s.github.add_pr(make_pr(author=OWNER, head_sha=new, activity=activity))
    conn = db.connect(s.cfg.cluster.db_path)
    run = db.get_run(conn, 1)
    conn.close()
    again = fixing.apply_fix(s.cfg, s.github, "token", run, result(None, fix))
    assert again.replies == 0 and len(s.github.replies) == 2


def test_merge_of_the_base_branch_is_pushed(s: Setup) -> None:
    seed = s.origin.parent / "seed"
    git(seed, "checkout", "-q", "main")
    commit(seed, "c.go", "package c\n")
    git(seed, "push", "-q", str(s.origin), "main")
    s.sync_mirror()
    s.worktree, _ = agent_run.prepare_worktree(s.cfg, REPO, NUMBER)
    git(s.worktree, "merge", "-q", "--no-edit", "origin/main")
    merged = s.fix_commit()
    applied = apply(s, result(merged))
    assert applied.pushed_sha == merged and s.origin_branch() == merged


def test_head_moved_during_the_run_is_not_pushed_or_alerted(s: Setup) -> None:
    new = commit(s.worktree, "b.go", "package b // fixed\n")
    s.fix_commit()
    s.github.add_pr(make_pr(author=OWNER, head_sha="c" * 40))
    applied = apply(s, result(new))
    assert not applied.result.ok and "moved" in applied.result.error
    assert applied.alert is None and s.origin_branch() == s.head


def test_non_fast_forward_push_is_refused(s: Setup) -> None:
    new = commit(s.worktree, "b.go", "package b // fixed\n")
    s.fix_commit()
    seed = s.origin.parent / "seed"
    git(seed, "checkout", "-q", BRANCH)
    other = commit(seed, "d.go", "package d\n")  # I pushed meanwhile; GitHub's PR data lags
    git(seed, "push", "-q", str(s.origin), BRANCH)
    applied = apply(s, result(new))
    assert not applied.result.ok and applied.alert and s.origin_branch() == other


def test_fork_branch_is_refused(s: Setup) -> None:
    new = commit(s.worktree, "b.go", "package b // fixed\n")
    s.fix_commit()
    s.github.add_pr(make_pr(author=OWNER, head_sha=s.head, head_repo=f"{OWNER}/fork"))
    applied = apply(s, result(new))
    assert not applied.result.ok and "fork" in applied.result.error and applied.alert


def test_commit_not_matching_the_bundle_is_refused(s: Setup) -> None:
    commit(s.worktree, "b.go", "package b // fixed\n")
    s.fix_commit()
    applied = apply(s, result("f" * 40))
    assert not applied.result.ok and "does not end at" in applied.result.error
    assert s.origin_branch() == s.head


def test_rewritten_history_is_refused(s: Setup) -> None:
    git(s.worktree, "checkout", "-q", "--detach", "origin/main")
    rewritten = commit(s.worktree, "b.go", "package b // rewritten\n")
    assert s.fix_commit() == rewritten
    applied = apply(s, result(rewritten))
    assert not applied.result.ok and "does not descend" in applied.result.error


def test_continue_without_any_change_becomes_blocked(s: Setup) -> None:
    assert s.fix_commit() is None
    applied = apply(s, result(None))
    assert applied.result.ok and applied.result.outcome == Outcome.BLOCKED
    assert applied.result.detail == fixing.NO_CHANGE


def test_rerun_requested_without_a_push(s: Setup) -> None:
    applied = apply(s, result(None, FixPayload(rerun_failed=True)))
    assert applied.reruns == 1 and s.github.reruns == [(REPO, s.head)]
    assert applied.result.outcome == Outcome.CONTINUE


def test_rerun_disabled_by_config(s: Setup) -> None:
    fixer = s.cfg.fixer.model_copy(update={"rerun_flaky_once": False})
    s.cfg = s.cfg.model_copy(update={"fixer": fixer})
    applied = apply(s, result(None, FixPayload(rerun_failed=True)))
    assert s.github.reruns == [] and applied.result.outcome == Outcome.BLOCKED


def test_closed_pr_is_left_alone(s: Setup) -> None:
    s.github.add_pr(make_pr(author=OWNER, head_sha=s.head, gh_state="closed"))
    applied = apply(s, result(None, FixPayload(comment="hi")))
    assert not applied.result.ok and applied.alert is None and s.github.replies == []


def test_failed_or_reviewer_runs_are_untouched(s: Setup) -> None:
    res = result(None, ok=False, error="boom")
    assert fixing.apply_fix(s.cfg, s.github, "t", run_for(s), res).result is res


def test_write_ci_logs(tmp_path: Path) -> None:
    github = FakeGitHub(ci_logs={(REPO, "a" * 40): {"CI / test (go 1.24)": "FAIL x\n"}})
    assert fixing.write_ci_logs(github, REPO, "a" * 40, tmp_path) == 1
    assert (tmp_path / CI_LOGS_DIR / "CI___test__go_1.24.log").read_text() == "FAIL x\n"
    assert fixing.write_ci_logs(github, REPO, "b" * 40, tmp_path / "none") == 0


def commit_with(repo: Path, name: str, message: str) -> str:
    (repo / name).write_text(message)
    git(repo, "add", name)
    git(repo, "commit", "-q", "-m", message)
    return git(repo, "rev-parse", "HEAD")


TOOL_COAUTHOR = "Fix b\n\nCo-Authored-By: Claude Opus 5.5 <noreply@anthropic.com>\n"


def test_commit_with_a_tool_trailer_is_not_pushed(s: Setup) -> None:
    commit(s.worktree, "b.go", "package b // fixed\n")
    bad = commit_with(s.worktree, "c.go", TOOL_COAUTHOR)
    assert s.fix_commit() == bad
    applied = apply(s, result(bad))
    assert not applied.result.ok and applied.alert and s.origin_branch() == s.head
    assert f"{bad[:7]}: Co-authored-by: Claude Opus 5.5" in applied.result.error
    assert "X20" in applied.result.error


def test_base_branch_commits_are_not_checked(s: Setup) -> None:
    """Merging the base brings in commits the repo already accepted, as prcheck reads base..head."""
    seed = s.origin.parent / "seed"
    git(seed, "checkout", "-q", "main")
    commit_with(seed, "c.go", TOOL_COAUTHOR)
    git(seed, "push", "-q", str(s.origin), "main")
    s.sync_mirror()
    s.worktree, _ = agent_run.prepare_worktree(s.cfg, REPO, NUMBER)
    git(s.worktree, "merge", "-q", "--no-edit", "origin/main")
    merged = s.fix_commit()
    assert apply(s, result(merged)).pushed_sha == merged


@pytest.mark.parametrize(
    ("message", "problem"),
    [
        ("Add\n\nBody.\n\nAssisted-by: Claude Code\nSigned-off-by: Ada <a@b.c>\n", None),
        ("Add a thing\n", None),
        ("Add\n\nCo-authored-by: Ada P <ada@example.com>\n", None),
        # Not a trailer block: one line of the last paragraph isn't "Key: value".
        ("Add\n\nCo-authored-by: Claude <noreply@anthropic.com>\nand more\n", None),
        ("Add\n\nCo-Authored-By: Claude <noreply@anthropic.com>\n", "names a tool"),
        ("Add\r\n\r\nco-authored-by: GitHub Copilot <x@y.z>\r\n", "names a tool"),
        ("Add\n\nSigned-off-by: Claude <noreply@anthropic.com>\n", "is not a person"),
        ("Add\n\nSigned-off-by: Ada\n", "is not a person"),
        ("Add\n\nAssisted-by: Claude Code\nAssisted-by: Claude Code\n", "2 Assisted-by lines"),
        ("Add\n\nAssisted-by:\n", "an empty Assisted-by line"),
    ],
)
def test_commit_policy(message: str, problem: str | None) -> None:
    bad = fixing.commit_policy(message)
    assert len(bad) == (problem is not None) and all(problem in b for b in bad)
