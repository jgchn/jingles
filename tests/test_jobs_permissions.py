"""Tests for jingles.jobs.permissions: the rendered allowlist is narrow and never bypasses."""

import json
from pathlib import Path

import pytest

from conftest import REPO
from jingles.config import Config
from jingles.jobs import FIX_FILE, IMPL_FILE, REVIEW_FILE, TRIAGE_FILE, agent_run
from jingles.jobs.permissions import allowed_tools, permissions
from jingles.types import RunKind

DATA = Path("/data")
RUN_DIR = DATA / "runs" / "5"
WORKTREE = DATA / "worktrees" / REPO / "7"
SECRETS = Path("/dev/shm/jingles-x")
PERMS = permissions(RunKind.REVIEWER, WORKTREE, RUN_DIR, DATA, SECRETS)
FIXER_PERMS = permissions(RunKind.FIXER, WORKTREE, RUN_DIR, DATA, SECRETS)


def test_allow_is_exactly_the_wrappers_and_scoped_paths() -> None:
    assert PERMS["allow"] == [
        f"Read(//data/worktrees/{REPO}/7/**)",
        "Read(//data/runs/5/**)",
        "Read(~/.claude/**)",
        "Bash(jingles-gh-get *)",
        "Bash(jingles-git *)",
        "Bash(sandbox-run *)",
        f"Edit(//data/runs/5/{REVIEW_FILE})",
    ]


def test_deny_covers_raw_tools_and_sensitive_paths() -> None:
    for rule in (
        "Read(//proc/**)",
        "Read(//etc/**)",
        "Read(//var/run/**)",
        "Read(//run/**)",
        "Read(//dev/shm/jingles-x)",
        "Read(//dev/shm/jingles-x/**)",
        "Read(~/.claude.json*)",
        "Read(~/.config/**)",
        "Read(//data/jingles.db*)",
        "Read(//data/mirrors/**)",
        "Read(//data/claude-config/**)",
        "Bash(gh *)",
        "Bash(git *)",
        "Bash(curl *)",
        "Bash(wget *)",
        "WebFetch",
        "WebSearch",
    ):
        assert rule in PERMS["deny"]
    assert not set(PERMS["allow"]) & set(PERMS["deny"])
    assert not any(r.startswith("Read(~/.claude/") for r in PERMS["deny"])  # agent config stays


@pytest.mark.parametrize("raw", ["gh ", "git ", "curl", "wget", "WebFetch", "Write", "Edit"])
def test_no_raw_allow(raw: str) -> None:
    review_rule = f"Edit(//data/runs/5/{REVIEW_FILE})"
    rules = [r for r in PERMS["allow"] if r != review_rule]
    assert not any(rule.removeprefix("Bash(").startswith(raw) for rule in rules)


def test_only_file_the_agent_may_write_is_its_review() -> None:
    assert [r for r in PERMS["allow"] if r.startswith(("Edit", "Write"))] == [
        f"Edit(//data/runs/5/{REVIEW_FILE})"
    ]


def test_fixer_may_write_its_worktree_and_fix_file_but_never_git() -> None:
    assert [r for r in FIXER_PERMS["allow"] if r.startswith("Edit")] == [
        f"Edit(//data/worktrees/{REPO}/7/**)",
        f"Edit(//data/runs/5/{FIX_FILE})",
    ]
    git = f"//data/worktrees/{REPO}/7/.git"
    assert {f"Edit({git})", f"Edit({git}/**)"} <= set(FIXER_PERMS["deny"])
    assert FIXER_PERMS["allow"][:6] == PERMS["allow"][:6]  # same reads and wrappers
    assert FIXER_PERMS["deny"] == PERMS["deny"]


@pytest.mark.parametrize("kind", list(RunKind))
def test_rendered_settings_never_bypass(cfg: Config, kind: RunKind) -> None:
    settings = agent_run.render_settings(cfg, kind, "m", WORKTREE, RUN_DIR, SECRETS)
    text = json.dumps(settings).lower()
    assert "bypass" not in text.replace("disablebypasspermissionsmode", "")
    assert settings["permissions"]["defaultMode"] == "dontAsk"
    assert settings["permissions"]["disableBypassPermissionsMode"] == "disable"
    assert not any(" -X" in r or "--method" in r for r in settings["permissions"]["allow"])


@pytest.mark.parametrize("kind", list(RunKind))
def test_allowed_tools_are_the_allow_rules_tools(kind: RunKind) -> None:
    assert allowed_tools(kind) == {"Read", "Grep", "Glob", "Bash", "Edit", "Write"}


def test_issue_agents_write_only_their_own_files() -> None:
    triage = permissions(RunKind.ISSUE_REVIEWER, WORKTREE, RUN_DIR, DATA, SECRETS)
    impl = permissions(RunKind.ISSUE_IMPLEMENTER, WORKTREE, RUN_DIR, DATA, SECRETS)
    assert [r for r in triage["allow"] if r.startswith("Edit")] == [
        f"Edit(//data/runs/5/{TRIAGE_FILE})"
    ]
    assert [r for r in impl["allow"] if r.startswith("Edit")] == [
        f"Edit(//data/worktrees/{REPO}/7/**)",
        f"Edit(//data/runs/5/{IMPL_FILE})",
    ]
    assert triage["deny"] == impl["deny"] == PERMS["deny"]  # .git included
