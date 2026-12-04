"""Tests for jingles.jobs.claude_config against a local git repo (never GitHub)."""

import os
import shutil
import subprocess
import threading
from pathlib import Path

import pytest

from conftest import REPO_ROOT
from jingles.config import Config
from jingles.jobs import claude_config
from jingles.jobs.claude_config import ClaudeConfigSync, ConfigError, current_sha, validate
from jingles.types import AlertKind

AGENTS = Path("config/agents")


def _git(repo: Path, *args: str) -> str:
    cmd = ["git", "-C", str(repo), "-c", "user.email=t@t", "-c", "user.name=t", *args]
    return subprocess.run(cmd, check=True, capture_output=True, text=True).stdout.strip()


def _commit(repo: Path, files: dict[str, str | None]) -> str:
    """Write (or, for None, delete) files under config/agents/ and commit; returns the sha."""
    for name, text in files.items():
        path = repo / AGENTS / name
        if text is None:
            path.unlink()
        else:
            path.write_text(text)
    _git(repo, "add", "-A")
    _git(repo, "commit", "-qm", "update")
    return _git(repo, "rev-parse", "HEAD")


@pytest.fixture
def src(tmp_path: Path) -> Path:
    """A local repo holding a copy of this repo's config/agents/."""
    repo = tmp_path / "src"
    _git(tmp_path, "init", "-q", "-b", "main", str(repo))
    shutil.copytree(REPO_ROOT / AGENTS, repo / AGENTS)
    _git(repo, "add", ".")
    _git(repo, "commit", "-qm", "init")
    return repo


@pytest.fixture
def alerts_seen() -> list:
    return []


def _sync(cfg: Config, src: Path, alerts: list, in_use=tuple) -> ClaudeConfigSync:
    cluster = cfg.cluster.model_copy(update={"claude_config_repo": str(src)})
    cfg = cfg.model_copy(update={"cluster": cluster})
    return ClaudeConfigSync(cfg, lambda kind, msg: alerts.append((kind, msg)), in_use)


def _reviewer(cfg: Config) -> str:
    return (cfg.cluster.claude_config_dir / "current" / "pr-reviewer.md").read_text()


def test_sync_activates_each_commit_in_its_own_directory(
    cfg: Config, src: Path, alerts_seen: list
) -> None:
    sync = _sync(cfg, src, alerts_seen)
    assert sync.sync()
    first = _git(src, "rev-parse", "HEAD")
    assert current_sha(cfg) == first
    assert os.readlink(cfg.cluster.claude_config_dir / "current") == first  # relative link
    text = (src / AGENTS / "pr-reviewer.md").read_text()
    second = _commit(src, {"pr-reviewer.md": text + "\nBe kind.\n"})
    assert sync.sync() and current_sha(cfg) == second
    assert _reviewer(cfg).endswith("Be kind.\n")
    assert (cfg.cluster.claude_config_dir / first / "pr-reviewer.md").read_text() == text
    assert sync.sync() and alerts_seen == []  # unchanged: nothing to do


def test_switch_is_atomic_for_readers(cfg: Config, src: Path, alerts_seen: list) -> None:
    sync = _sync(cfg, src, alerts_seen)
    assert sync.sync()
    versions = {current_sha(cfg)}
    for i in range(3):
        text = (src / AGENTS / "CLAUDE.md").read_text()
        versions.add(_commit(src, {"CLAUDE.md": text + f"\nrule {i}\n"}))
    seen, stop = [], threading.Event()

    def read() -> None:
        while not stop.is_set():
            version = (cfg.cluster.claude_config_dir / "current").resolve()
            seen.append((version.name, sorted(p.name for p in version.iterdir())))

    reader = threading.Thread(target=read)
    reader.start()
    try:
        for _ in range(3):
            assert sync.sync()
    finally:
        stop.set()
        reader.join()
    assert seen and all(
        name in versions and files == sorted(claude_config.FILES) for name, files in seen
    )
    assert not any(
        p.name.startswith(".") and p.name != ".git-cache"
        for p in cfg.cluster.claude_config_dir.iterdir()
    )  # no temp leftovers


@pytest.mark.parametrize(
    "change, reason",
    [
        ({"cluster-prompt.md": None}, "cluster-prompt.md is missing"),
        ({"pr-assigner.md": None}, "pr-assigner.md is missing"),
        ({"pr-ci-approver.md": None}, "pr-ci-approver.md is missing"),
        ({"pr-fixer.md": "no frontmatter\n"}, "frontmatter"),
        ({"pr-reviewer.md": "---\nname: [unclosed\n---\nbody\n"}, "bad frontmatter"),
        ({"pr-reviewer.md": "---\nname: reviewer\ntools: Read\n---\nbody\n"}, "name is"),
        ({"pr-reviewer.md": "---\nname: pr-reviewer\n---\nbody\n"}, "tools must list"),
        (
            {"pr-reviewer.md": "---\nname: pr-reviewer\ntools: Read\nhooks: {}\n---\nbody\n"},
            "frontmatter keys not allowed: hooks",
        ),
    ],
)
def test_invalid_commit_keeps_previous_version_and_alerts_once(
    cfg: Config, src: Path, alerts_seen: list, change: dict, reason: str
) -> None:
    sync = _sync(cfg, src, alerts_seen)
    assert sync.sync()
    good = current_sha(cfg)
    bad = _commit(src, change)
    assert not sync.sync() and not sync.sync()
    assert current_sha(cfg) == good and not (cfg.cluster.claude_config_dir / bad).exists()
    [(kind, msg)] = alerts_seen  # once per failing commit, not every 5 minutes
    assert kind == AlertKind.CLAUDE_CONFIG and reason in msg and bad[:7] in msg and good[:7] in msg


def test_tool_outside_the_allowlist_is_rejected(cfg: Config, src: Path, alerts_seen: list) -> None:
    sync = _sync(cfg, src, alerts_seen)
    assert sync.sync()
    good = current_sha(cfg)
    text = (src / AGENTS / "pr-reviewer.md").read_text()
    _commit(
        src, {"pr-reviewer.md": text.replace("tools: Bash, Read", "tools: Bash, Read, WebFetch")}
    )
    assert not sync.sync() and current_sha(cfg) == good
    assert "tools not allowed: WebFetch" in alerts_seen[0][1]
    fixed = _commit(src, {"pr-reviewer.md": text})
    assert sync.sync() and current_sha(cfg) == fixed  # recovers on the next good commit


def test_validate_accepts_the_repo_config_and_tool_lists() -> None:
    validate(REPO_ROOT / AGENTS)


def test_validate_rejects_web_tools(tmp_path: Path) -> None:
    shutil.copytree(REPO_ROOT / AGENTS, tmp_path / "v")
    path = tmp_path / "v" / "pr-fixer.md"
    path.write_text(path.read_text().replace("tools: Bash, Read,", "tools: WebFetch, Bash, Read,"))
    with pytest.raises(ConfigError, match="WebFetch"):
        validate(tmp_path / "v")


@pytest.mark.parametrize("key", ["hooks", "mcpServers", "permissionMode", "color"])
def test_validate_rejects_frontmatter_outside_the_allowlist(tmp_path: Path, key: str) -> None:
    shutil.copytree(REPO_ROOT / AGENTS, tmp_path / "v")
    path = tmp_path / "v" / "pr-reviewer.md"
    path.write_text(path.read_text().replace("model: inherit\n", f"model: inherit\n{key}: x\n"))
    with pytest.raises(ConfigError, match=f"frontmatter keys not allowed: {key}"):
        validate(tmp_path / "v")


@pytest.mark.parametrize(
    "name", ["CLAUDE.md", "pr-reviewer.md", "pr-fixer.md", "pr-assigner.md", "pr-ci-approver.md"]
)
@pytest.mark.parametrize("line", ["@/dev/shm/jingles-x/run", "  @~/.ssh/id_rsa", "@./notes.md"])
def test_validate_rejects_import_lines(tmp_path: Path, name: str, line: str) -> None:
    shutil.copytree(REPO_ROOT / AGENTS, tmp_path / "v")
    path = tmp_path / "v" / name
    path.write_text(f"{path.read_text()}\n{line}\n")
    with pytest.raises(ConfigError, match=f"{name}:[0-9]+: @ imports are not allowed"):
        validate(tmp_path / "v")


def test_validate_allows_an_at_sign_inside_a_line(tmp_path: Path) -> None:
    shutil.copytree(REPO_ROOT / AGENTS, tmp_path / "v")
    path = tmp_path / "v" / "CLAUDE.md"
    path.write_text(f"{path.read_text()}\nMention me as jgchn@ or email a@b.c.\n")
    validate(tmp_path / "v")


def test_fetch_failure_keeps_last_version_and_alerts_once(
    cfg: Config, src: Path, alerts_seen: list
) -> None:
    sync = _sync(cfg, src, alerts_seen)
    assert sync.sync()
    good = current_sha(cfg)
    shutil.rmtree(src)  # the remote goes away
    assert not sync.sync() and not sync.sync()
    assert current_sha(cfg) == good and "pr-reviewer" in _reviewer(cfg)
    assert [k for k, _ in alerts_seen] == [AlertKind.CLAUDE_CONFIG]


def test_first_sync_failure_alerts(cfg: Config, tmp_path: Path, alerts_seen: list) -> None:
    assert not _sync(cfg, tmp_path / "missing", alerts_seen).sync()
    assert [k for k, _ in alerts_seen] == [AlertKind.CLAUDE_CONFIG]
    assert current_sha(cfg) is None


def test_keeps_last_five_and_pinned_versions(cfg: Config, src: Path, alerts_seen: list) -> None:
    pinned: set[str] = set()
    sync = _sync(cfg, src, alerts_seen, in_use=lambda: pinned)
    assert sync.sync()
    pinned.add(current_sha(cfg))  # a queued or running run uses the first version
    shas = [current_sha(cfg)]
    for i in range(7):
        text = (src / AGENTS / "CLAUDE.md").read_text()
        shas.append(_commit(src, {"CLAUDE.md": text + f"\nrule {i}\n"}))
        os.utime(cfg.cluster.claude_config_dir / shas[-2], (i, i))  # older activations
        assert sync.sync()
    kept = {p.name for p in cfg.cluster.claude_config_dir.iterdir() if len(p.name) == 40}
    assert kept == {shas[0], *shas[-claude_config.VERSIONS_KEPT :]}


def test_commit_url(cfg: Config) -> None:
    cluster = cfg.cluster.model_copy(update={"claude_config_repo": "https://github.com/o/r.git"})
    cfg = cfg.model_copy(update={"cluster": cluster})
    assert claude_config.commit_url(cfg, "abc") == "https://github.com/o/r/commit/abc"
