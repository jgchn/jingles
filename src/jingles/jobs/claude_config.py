"""Sync of the agent config from cluster.claude_config_repo onto the PVC (owner: jobs).

Every cluster.claude_config_sync (5 minutes) the controller fetches CONFIG_PATH of
cluster.claude_config_ref from the public repo, no token needed. Each new commit gets its
own directory claude_config_dir/<sha>/, written beside it and validated (all FILES exist,
the agent frontmatter parses with the expected names, and every listed tool is in
that agent's permissions.allowed_tools(kind)) before `current` is atomically switched to it.
Runs pin `current` when they are created (runs.config_sha) and mount that exact version
read-only, so a sync never changes what a running agent sees. The last VERSIONS_KEPT
versions, plus any a queued or running run pins, are kept. On failure `current` keeps the
last good version and a CLAUDE_CONFIG alert goes out once per failing commit.
"""

import logging
import os
import re
import shutil
import subprocess
import threading
import uuid
from collections.abc import Callable, Iterable
from pathlib import Path

import yaml

from jingles.config import Config
from jingles.jobs.permissions import allowed_tools
from jingles.types import AlertFn, AlertKind, RunKind

log = logging.getLogger(__name__)

CONFIG_PATH = "config/agents"
AGENT_KINDS = {
    "pr-reviewer": RunKind.REVIEWER,
    "pr-fixer": RunKind.FIXER,
    "issue-reviewer": RunKind.ISSUE_REVIEWER,
    "issue-implementer": RunKind.ISSUE_IMPLEMENTER,
}
AGENTS = tuple(AGENT_KINDS)
CLAUDE_MD = "CLAUDE.md"
CLUSTER_PROMPT = "cluster-prompt.md"
ASSIGNER_CRITERIA = "pr-assigner.md"  # the assigner's criteria (DESIGN.md 4.7), no frontmatter
CI_APPROVER_CRITERIA = "pr-ci-approver.md"  # the CI approver's criteria (DESIGN.md 4.8)
CRITERIA = (ASSIGNER_CRITERIA, CI_APPROVER_CRITERIA)
FILES = (*(f"{a}.md" for a in AGENTS), CLAUDE_MD, CLUSTER_PROMPT, *CRITERIA)
FRONTMATTER_KEYS = frozenset({"name", "description", "tools", "model"})
CURRENT = "current"
VERSIONS_KEPT = 5
GIT_TIMEOUT_S = 120
_SHA = re.compile(r"[0-9a-f]{40}")
# Claude Code's import syntax: a line `@path` pulls that file into the memory/agent prompt.
_IMPORT = re.compile(r"^\s*@\S", re.MULTILINE)
_CACHE = ".git-cache"  # bare repo the commits are fetched into


class ConfigError(ValueError):
    """A synced commit's config/agents/ is not usable."""


def current_sha(cfg: Config) -> str | None:
    """The commit `current` points to, or None before the first successful sync."""
    root = cfg.cluster.claude_config_dir
    try:
        sha = os.readlink(root / CURRENT)
    except OSError:
        return None
    return sha if _SHA.fullmatch(sha) and (root / sha).is_dir() else None


def version_dir(cfg: Config, sha: str) -> Path:
    return cfg.cluster.claude_config_dir / sha


def commit_url(cfg: Config, sha: str) -> str:
    """The commit's page on GitHub."""
    return f"{cfg.cluster.claude_config_repo.removesuffix('.git').rstrip('/')}/commit/{sha}"


def _frontmatter(text: str) -> dict:
    head, sep, _ = text.removeprefix("---\n").partition("\n---\n")
    if not (text.startswith("---\n") and sep):
        raise ConfigError("missing --- frontmatter")
    try:
        meta = yaml.safe_load(head)
    except yaml.YAMLError as e:
        raise ConfigError(f"bad frontmatter: {e}") from None
    if not isinstance(meta, dict):
        raise ConfigError("frontmatter is not a mapping")
    return meta


def validate(version: Path) -> None:
    """Raise ConfigError unless version holds a usable config. Agent frontmatter may set
    only FRONTMATTER_KEYS: hooks, mcpServers, permissionMode and the like would let a
    config commit run commands or widen permissions. CLAUDE.md, the agent files, and the
    assigner's and CI approver's criteria may not hold a line starting with `@` (an
    import, which would read files outside the config)."""
    for name in FILES:
        if not (version / name).is_file():
            raise ConfigError(f"{name} is missing")
    for name in (CLAUDE_MD, *(f"{a}.md" for a in AGENTS), *CRITERIA):
        text = (version / name).read_text()
        if m := _IMPORT.search(text):
            line = text.count("\n", 0, m.start()) + 1
            raise ConfigError(f"{name}:{line}: @ imports are not allowed")
    for agent, kind in AGENT_KINDS.items():
        allowed = allowed_tools(kind)
        meta = _frontmatter((version / f"{agent}.md").read_text())
        if extra := sorted(map(str, meta.keys() - FRONTMATTER_KEYS)):
            raise ConfigError(f"{agent}.md: frontmatter keys not allowed: {', '.join(extra)}")
        if meta.get("name") != agent:
            raise ConfigError(f"{agent}.md: name is {meta.get('name')!r}, expected {agent!r}")
        tools = meta.get("tools")
        tools = tools.split(",") if isinstance(tools, str) else tools
        if not isinstance(tools, list) or not tools:
            raise ConfigError(f"{agent}.md: tools must list the agent's tools")
        if extra := sorted({str(t).strip() for t in tools} - allowed):
            raise ConfigError(f"{agent}.md: tools not allowed: {', '.join(extra)}")


class ClaudeConfigSync:
    def __init__(
        self, cfg: Config, alert: AlertFn, in_use: Callable[[], Iterable[str]] = tuple
    ) -> None:
        """in_use returns the config shas queued or running runs pin (never pruned)."""
        self.cfg = cfg
        self.alert = alert
        self.in_use = in_use
        self.root = cfg.cluster.claude_config_dir
        self._failed: str | None = None  # what the last alert was about

    def _git(self, *args: str) -> str:
        env = {**os.environ, "GIT_TERMINAL_PROMPT": "0"}  # public repo: no credentials
        return subprocess.run(
            ["git", "-c", "core.hooksPath=/dev/null", "-C", str(self.root / _CACHE), *args],
            check=True,
            capture_output=True,
            text=True,
            env=env,
            stdin=subprocess.DEVNULL,
            timeout=GIT_TIMEOUT_S,
        ).stdout

    def _fetch(self) -> str:
        """Fetch the configured ref into the cache; returns its commit sha."""
        cache = self.root / _CACHE
        if not (cache / "HEAD").exists():
            shutil.rmtree(cache, ignore_errors=True)
            cache.mkdir(parents=True)
            self._git("init", "-q", "--bare")
        c = self.cfg.cluster
        self._git("fetch", "-q", "--depth", "1", c.claude_config_repo, c.claude_config_ref)
        return self._git("rev-parse", "FETCH_HEAD^{commit}").strip()

    def _install(self, sha: str) -> None:
        """Write and validate <sha>/ unless it already exists (versions are immutable)."""
        final = self.root / sha
        if final.is_dir():
            return
        tmp = self.root / f".{sha}.tmp"
        shutil.rmtree(tmp, ignore_errors=True)
        tmp.mkdir()
        try:
            for name in FILES:
                try:
                    text = self._git("cat-file", "blob", f"{sha}:{CONFIG_PATH}/{name}")
                except subprocess.CalledProcessError:
                    raise ConfigError(f"{CONFIG_PATH}/{name} is missing") from None
                (tmp / name).write_text(text)
            validate(tmp)
            tmp.rename(final)
        finally:
            shutil.rmtree(tmp, ignore_errors=True)

    def _activate(self, sha: str) -> None:
        """Point `current` at sha in one rename, so readers see the old or the new version."""
        os.utime(self.root / sha)  # most recently activated sorts first in _prune
        link = self.root / f".{CURRENT}-{uuid.uuid4().hex}"
        os.symlink(sha, link)
        os.replace(link, self.root / CURRENT)

    def _prune(self) -> None:
        versions = sorted(
            (d for d in self.root.iterdir() if _SHA.fullmatch(d.name) and d.is_dir()),
            key=lambda d: d.stat().st_mtime,
            reverse=True,
        )
        keep = {current_sha(self.cfg), *self.in_use()}
        for d in versions[VERSIONS_KEPT:]:
            if d.name not in keep:
                shutil.rmtree(d, ignore_errors=True)

    def sync(self) -> bool:
        """Fetch, validate, and activate the latest commit; True on success."""
        sha = None
        try:
            self.root.mkdir(parents=True, exist_ok=True)
            sha = self._fetch()
            if sha != current_sha(self.cfg):
                self._install(sha)
                self._activate(sha)
                log.info("agent config now at %s", sha)
            self._prune()
        except (ConfigError, subprocess.SubprocessError, OSError) as e:
            detail = (getattr(e, "stderr", None) or str(e)).strip()
            log.warning("agent config sync failed: %s", detail)
            if self._failed != (sha or "fetch"):
                self._failed = sha or "fetch"
                where = f"commit {sha[:7]}" if sha else self.cfg.cluster.claude_config_repo
                self.alert(
                    AlertKind.CLAUDE_CONFIG,
                    f"Agent config from {where} not activated; runs keep using"
                    f" {(current_sha(self.cfg) or 'none')[:7]}. {detail}",
                )
            return False
        self._failed = None
        return True

    def run_forever(self, stop: threading.Event) -> None:
        if not self.cfg.cluster.claude_config_repo:
            log.info("cluster.claude_config_repo is unset; agent runs wait for a config")
            return
        interval = self.cfg.cluster.claude_config_sync.total_seconds()
        while not stop.is_set():
            self.sync()
            stop.wait(interval)
