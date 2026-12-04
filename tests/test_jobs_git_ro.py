"""Tests for jingles.jobs.git_ro: read-only git that runs no hooks or repo-configured programs."""

import os
import subprocess
from pathlib import Path

import pytest

from conftest import REPO
from jingles.config import Config
from jingles.jobs import git_ro

CLEAN_ENV = {"GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": "/dev/null"}


def _git(repo: Path, *args: str) -> str:
    env = {**os.environ, **CLEAN_ENV}
    out = subprocess.run(["git", *args], cwd=repo, env=env, check=True, capture_output=True)
    return out.stdout.decode().strip()


def _commit(repo: Path, msg: str) -> None:
    _git(repo, "add", "-A")
    _git(repo, "-c", "user.name=t", "-c", "user.email=t@t", "commit", "-qm", msg)


def _plant(path: Path, marker: Path) -> Path:
    """An executable script that records that it ran."""
    path.write_text(f"#!/bin/sh\ntouch {marker}\nexit 1\n")
    path.chmod(0o755)
    return path


@pytest.fixture
def repo(cfg: Config, tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> Path:
    """A repo whose config is what prepare_worktree's clone writes."""
    wt = tmp_path / "wt"
    wt.mkdir()
    _git(wt, "init", "-q", "-b", "main")
    _git(wt, "remote", "add", "origin", str(cfg.cluster.mirror_dir(REPO)))
    _git(wt, "config", "branch.main.remote", "origin")
    _git(wt, "config", "branch.main.merge", "refs/heads/main")
    (wt / "a.go").write_text("package a\n")
    _commit(wt, "init")
    monkeypatch.setenv("JINGLES_WORKTREE", str(wt))
    monkeypatch.setenv("JINGLES_REPO", REPO)
    monkeypatch.setattr(git_ro, "load_config", lambda: cfg)
    return wt


@pytest.fixture
def marker(tmp_path: Path) -> Path:
    return tmp_path / "RAN"


def _dirty_stat(repo: Path) -> None:
    """Make the index stale, so status rewrites it (and fires post-index-change)."""
    os.utime(repo / "a.go", (0, 0))


def test_planted_hook_does_not_run(repo: Path, marker: Path) -> None:
    _plant(repo / ".git" / "hooks" / "post-index-change", marker)
    _dirty_stat(repo)
    _git(repo, "status")
    assert marker.exists()  # control: plain git runs it
    marker.unlink()
    _dirty_stat(repo)
    assert git_ro.main(["status"]) == 0
    assert not marker.exists()


def test_nested_repo_config_does_not_run(repo: Path, marker: Path) -> None:
    sub = repo.parent / "sub"
    _git(repo.parent, "init", "-q", str(sub))
    (sub / "s").write_text("s\n")
    _commit(sub, "sub")
    head = _git(sub, "rev-parse", "HEAD")
    _git(repo, "update-index", "--add", "--cacheinfo", f"160000,{head},sub")
    sub.rename(repo / "sub")
    _commit(repo, "gitlink")
    _git(repo / "sub", "config", "core.fsmonitor", str(_plant(repo.parent / "fsm", marker)))
    _git(repo, "status")
    assert marker.exists()  # control: plain git status recurses into it
    marker.unlink()
    assert git_ro.main(["status"]) == 0
    assert git_ro.main(["diff", "HEAD"]) == 0
    assert not marker.exists()


@pytest.mark.parametrize(
    "key,value",
    [
        ("filter.x.clean", "touch {m}"),
        ("diff.x.textconv", "touch {m}"),
        ("core.pager", "touch {m}"),
        ("core.fsmonitor", "{m}"),
        ("include.path", "/elsewhere"),
    ],
)
def test_refuses_unsafe_repo_config(repo: Path, marker: Path, key: str, value: str) -> None:
    (repo / ".gitattributes").write_text("* filter=x diff=x\n")
    _git(repo, "config", key, value.format(m=marker))
    _dirty_stat(repo)
    assert git_ro.main(["diff"]) == git_ro.USAGE_EXIT
    assert not marker.exists()


@pytest.mark.parametrize(
    "args",
    [
        ["remote.origin.promisor", "true"],
        ["remote.origin.partialclonefilter", "blob:none"],
        ["remote.origin.uploadpack", "x"],
        ["--add", "remote.origin.fetch", "+refs/pull/*:refs/pull/*"],
        ["remote.origin.url", "https://github.com/x/y.git"],
        ["remote.other.url", "/elsewhere"],
        ["url./elsewhere.insteadOf", "/"],
        ["includeIf.gitdir:/.path", "/elsewhere"],
        ["branch.main.merge", "refs/heads/other"],
        ["branch.main.remote", "other"],
        ["core.symlinks", "true"],
        ["core.sshCommand", "x"],
        ["extensions.partialclone", "origin"],
        ["--unset", "remote.origin.url"],
    ],
)
def test_refuses_config_prepare_worktree_does_not_write(
    repo: Path, monkeypatch: pytest.MonkeyPatch, args: list[str]
) -> None:
    _git(repo, "config", *args)
    run = git_ro.subprocess.run
    ran = []
    monkeypatch.setattr(git_ro.subprocess, "run", lambda cmd, **k: ran.append(cmd) or run(cmd, **k))
    assert git_ro.main(["log", "-1"]) == git_ro.USAGE_EXIT
    assert [cmd[1] for cmd in ran] == ["config"]  # only the config check ran


def test_refuses_without_repo(repo: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.delenv("JINGLES_REPO")
    assert git_ro.main(["log", "-1"]) == git_ro.USAGE_EXIT


def test_never_fetches(repo: Path) -> None:
    argv = git_ro.build_argv("log", [])
    assert argv[argv.index("protocol.allow=never") - 1] == "-c"
    assert git_ro.safe_env(repo)["GIT_NO_LAZY_FETCH"] == "1"


def test_runs_read_only_subcommands(repo: Path, capfd: pytest.CaptureFixture) -> None:
    (repo / "a.go").write_text("package b\n")
    assert git_ro.main(["diff", "--stat"]) == 0
    assert git_ro.main(["log", "--oneline", "-1"]) == 0
    assert git_ro.main(["blame", "-L", "1,1", "a.go"]) == 0
    assert git_ro.main(["rev-parse", "HEAD"]) == 0
    out = capfd.readouterr().out
    assert "a.go" in out and "init" in out and _git(repo, "rev-parse", "HEAD") in out


def test_ignores_caller_git_env(
    repo: Path, tmp_path: Path, monkeypatch: pytest.MonkeyPatch, capfd: pytest.CaptureFixture
) -> None:
    other = tmp_path / "other"
    _git(tmp_path, "init", "-q", str(other))
    monkeypatch.setenv("GIT_DIR", str(other / ".git"))
    monkeypatch.setenv("GIT_CONFIG_PARAMETERS", "'core.hookspath'='/x'")
    assert git_ro.main(["rev-parse", "--show-toplevel"]) == 0
    assert capfd.readouterr().out.strip() == str(repo.resolve())


def test_build_argv_prepends_safe_options() -> None:
    argv = git_ro.build_argv("diff", ["HEAD"])
    assert argv[:2] == ["git", "--no-pager"]
    for pair in ("core.hooksPath=/dev/null", "diff.external=", "core.fsmonitor=false"):
        assert argv[argv.index(pair) - 1] == "-c"
    assert argv[argv.index("diff") :] == ["diff", "--no-ext-diff", "--no-textconv", "HEAD"]
    assert "--no-ext-diff" not in git_ro.build_argv("blame", ["a.go"])


FORBIDDEN_ARGS = [
    "-c",
    "-ccore.pager=x",
    "--output=/tmp/x",
    "--output",
    "--outp=/tmp/x",
    "-o",
    "-pc",
    "-po",
    "--ext-diff",
    "--ext",
    "--textconv",
    "--upload-pack=x",
    "--exec=x",
    "--git-dir=/x",
    "--work-tree=/x",
    "--config-env=core.pager=X",
    "--no-index",
    "--contents=/proc/self/environ",
    "--ignore-revs-file=/etc/passwd",
    "-O/etc/passwd",
    "--orderfile=/etc/passwd",
    "--submodule=diff",
    "--ignore-submodules=none",
]


@pytest.mark.parametrize("sub", git_ro.SUBCOMMANDS)
@pytest.mark.parametrize("bad", FORBIDDEN_ARGS)
def test_rejects_forbidden_options_in_every_position(
    repo: Path, sub: str, bad: str, tmp_path: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    ran = []
    monkeypatch.setattr(git_ro.subprocess, "run", lambda *a, **k: ran.append(a))
    for args in ([bad], [bad, "HEAD"], ["HEAD", bad], ["HEAD", "--", bad], ["-p", bad, "a.go"]):
        assert git_ro.main([sub, *args]) == git_ro.USAGE_EXIT, args
    assert ran == []


@pytest.mark.parametrize(
    "argv",
    [[], ["push"], ["fetch"], ["config", "core.pager"], ["-c", "x=y", "log"], ["--git-dir=/x"]],
)
def test_rejects_other_subcommands(argv: list[str]) -> None:
    assert git_ro.main(argv) == git_ro.USAGE_EXIT


def test_blame_revs_file_rejected(repo: Path) -> None:
    assert git_ro.main(["blame", "-S", "/etc/passwd", "a.go"]) == git_ro.USAGE_EXIT
    assert git_ro.rejected("log", ["-S", "needle"]) is None  # pickaxe stays usable


# --- fixer writes (v2) ---------------------------------------------------------------


@pytest.mark.parametrize("kind", ["reviewer", "issue_reviewer"])
def test_writes_are_only_for_fixer_and_implementer_runs(
    repo: Path, monkeypatch: pytest.MonkeyPatch, kind: str
) -> None:
    (repo / "a.go").write_text("package a // x\n")
    monkeypatch.setenv("JINGLES_KIND", kind)
    assert git_ro.main(["add", "a.go"]) == git_ro.USAGE_EXIT
    monkeypatch.delenv("JINGLES_KIND")
    assert git_ro.main(["commit", "-am", "x"]) == git_ro.USAGE_EXIT
    assert _git(repo, "status", "--porcelain") == "M a.go"


@pytest.mark.parametrize("kind", ["fixer", "issue_implementer"])
def test_fixer_commits_as_the_configured_identity(
    repo: Path, cfg: Config, monkeypatch: pytest.MonkeyPatch, marker: Path, kind: str
) -> None:
    monkeypatch.setenv("JINGLES_KIND", kind)
    _plant(repo / ".git" / "hooks" / "pre-commit", marker)
    (repo / "a.go").write_text("package a // fixed\n")
    assert git_ro.main(["add", "a.go"]) == 0
    assert git_ro.main(["commit", "-m", "Fix a"]) == 0
    assert not marker.exists()
    name, email = cfg.commit_identity()
    assert (name, email) == ("jgchn", "jgchn@users.noreply.github.com")
    assert _git(repo, "log", "-1", "--format=%an <%ae>|%cn|%s") == f"{name} <{email}>|{name}|Fix a"


def test_fixer_merges_without_an_editor(repo: Path, monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setenv("JINGLES_KIND", "fixer")
    _git(repo, "checkout", "-qb", "base")
    (repo / "b.go").write_text("package b\n")
    _commit(repo, "base change")
    _git(repo, "checkout", "-q", "main")
    (repo / "c.go").write_text("package c\n")
    _commit(repo, "pr change")
    assert git_ro.main(["merge", "base"]) == 0
    assert _git(repo, "log", "-1", "--format=%p").count(" ") == 1  # a merge commit


@pytest.mark.parametrize(
    "argv",
    [
        ["commit", "-F", "/proc/self/environ"],
        ["commit", "--file=/etc/passwd"],
        ["commit", "-t", "/etc/passwd"],
        ["commit", "--author=x <x@x>", "-m", "x"],
        ["commit", "-S", "-m", "x"],
        ["commit", "--gpg-sign", "-m", "x"],
        ["merge", "-s", "evil", "base"],
        ["merge", "--strategy=evil", "base"],
        ["merge", "-F", "/etc/passwd", "base"],
        ["add", "--pathspec-from-file=/etc/passwd"],
        ["rm", "--pathspec-from=/etc/passwd"],
    ],
)
def test_fixer_write_options_that_read_files_or_run_programs_are_refused(
    repo: Path, argv: list[str], monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.setenv("JINGLES_KIND", "fixer")
    assert git_ro.main(argv) == git_ro.USAGE_EXIT
