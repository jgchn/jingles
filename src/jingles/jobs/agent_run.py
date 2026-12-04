"""In-Job entrypoint `jingles-agent-run` (owner: jobs). DESIGN.md 3.3 and 4.6.

Reads the run from env (jingles.jobs), prepares the PR worktree from the read-only mirror
(or, for an issue run, the default branch's tip, named in its issue-context.json),
installs the run's pinned agent config ($JINGLES_AGENT_CONFIG: agent files and CLAUDE.md
into ~/.claude, cluster-prompt.md appended to the system prompt), renders settings.json,
runs `claude -p ... --agent <agent> --output-format stream-json --verbose`
with the transcript written only to transcript.jsonl in the run dir (never to pod logs),
and always writes result.json there, even on failure. After a fixer or issue implementer
run whose commits moved HEAD past what it checked out, it bundles them into fix.bundle for
the controller to push.
Has no Kubernetes credentials, no database access, and only the read-only GitHub token.
claude's env holds no token: the read token and the sandbox run token go to 0400 files
in a private tmpfs dir that only jingles-gh-get and sandbox-run read (settings.json denies
Read on it), and claude reaches LiteLLM through the llm-proxy sidecar on 127.0.0.1, which
alone has the LiteLLM key.
"""

import json
import logging
import os
import shutil
import signal
import subprocess
import tempfile
import threading
from dataclasses import replace
from pathlib import Path
from string import Template
from typing import IO

from jingles.config import (
    ENV_GITHUB_READ_TOKEN,
    ENV_GITHUB_TOKEN,
    ENV_LITELLM_KEY,
    Config,
    load_config,
)
from jingles.jobs import (
    BUNDLE_FILE,
    CI_LOGS_DIR,
    ENV_AGENT_CONFIG,
    ENV_CI_LOGS,
    ENV_FIX_OUT,
    ENV_GH_TOKEN_FILE,
    ENV_HEAD_SHA,
    ENV_IMPL_OUT,
    ENV_ISSUE_CONTEXT,
    ENV_KIND,
    ENV_MODEL,
    ENV_NUMBER,
    ENV_REPO,
    ENV_REVIEW_CONTEXT,
    ENV_REVIEW_OUT,
    ENV_RUN_ID,
    ENV_RUN_TOKEN,
    ENV_RUN_TOKEN_FILE,
    ENV_TRIAGE_OUT,
    ENV_WORKTREE,
    FIX_FILE,
    IMPL_FILE,
    ISSUE_CONTEXT_FILE,
    RESULT_FILE,
    REVIEW_CONTEXT_FILE,
    REVIEW_FILE,
    TRANSCRIPT_FILE,
    TRIAGE_FILE,
)
from jingles.jobs.claude_config import AGENTS, CLAUDE_MD, CLUSTER_PROMPT
from jingles.jobs.llm_proxy import HOST as PROXY_HOST
from jingles.jobs.llm_proxy import PORT as PROXY_PORT
from jingles.jobs.permissions import PERMISSION_MODE, permissions
from jingles.types import ISSUE_KINDS, RunKind, RunResult, item_url, parse_result_line

log = logging.getLogger(__name__)

# Every claude CLI flag lives here (verified against Claude Code 2.1.x).
CLAUDE_BIN = "claude"
CLAUDE_FLAGS = (
    "--output-format",
    "stream-json",
    "--verbose",  # required by stream-json in print mode
    # Deny every tool call not on the settings.json allowlist instead of prompting.
    "--permission-mode",
    PERMISSION_MODE,
    "--permission-prompts",
    "none",
    # Ignore the PR's .claude/settings*.json (allow rules, hooks) and .mcp.json.
    "--setting-sources",
    "user",
    "--strict-mcp-config",
)
AGENT_NAME = {
    RunKind.REVIEWER: "pr-reviewer",
    RunKind.FIXER: "pr-fixer",
    RunKind.ISSUE_REVIEWER: "issue-reviewer",
    RunKind.ISSUE_IMPLEMENTER: "issue-implementer",
}
PROMPT = {
    RunKind.REVIEWER: "Review {url}",
    RunKind.FIXER: "Address the feedback on {url}",
    RunKind.ISSUE_REVIEWER: "Handle the issue {url}",
    RunKind.ISSUE_IMPLEMENTER: "Implement the issue {url}",
}
# Commits the run makes are bundled for the controller to push (fixing.py, issue_actions.py).
COMMITTING = frozenset({RunKind.FIXER, RunKind.ISSUE_IMPLEMENTER})
# Leave time to write result.json before activeDeadlineSeconds kills the pod.
DEADLINE_MARGIN_S = 60
TIMEOUT_EXIT = 124

# tmpfs in every Linux container; the fallback is for running outside one.
SECRETS_ROOT = Path("/dev/shm")
# Secret env var -> (file env var set for claude's children, file name).
TOKEN_FILES = {
    ENV_GITHUB_READ_TOKEN: (ENV_GH_TOKEN_FILE, "github-read"),
    ENV_RUN_TOKEN: (ENV_RUN_TOKEN_FILE, "run"),
}
# claude's LiteLLM endpoint: the llm-proxy sidecar, which replaces this placeholder token.
PROXY_URL = f"http://{PROXY_HOST}:{PROXY_PORT}"
PROXY_TOKEN = "jingles-sidecar"  # not a secret
# Never in claude's env: claude's tools would see them.
_SECRET_ENV = (ENV_GITHUB_TOKEN, ENV_GITHUB_READ_TOKEN, ENV_LITELLM_KEY, ENV_RUN_TOKEN)
# The trailer claude ends its commit messages with. Repos such as inference-sim reject a
# Co-authored-by line naming a tool (prcheck X20) and want one Assisted-by line instead.
COMMIT_ATTRIBUTION = "Assisted-by: Claude Code"


def render_settings(
    cfg: Config, kind: RunKind, model: str, worktree: Path, run_dir: Path, secrets_dir: Path
) -> dict:
    """settings.json content: model, env CLAUDE_CODE_DISABLE_1M_CONTEXT per
    models.defaults.disable_1m_context, modelSettings.<model>.autoCompactWindow, the
    agent's permissions allowlist (jobs.permissions), and a commit attribution of
    COMMIT_ATTRIBUTION in place of Claude Code's default Co-Authored-By trailer."""
    defaults = cfg.models.defaults
    env = {"CLAUDE_CODE_DISABLE_1M_CONTEXT": "1"} if defaults.disable_1m_context else {}
    return {
        "model": model,
        "env": env,
        "modelSettings": {model: {"autoCompactWindow": defaults.auto_compact}},
        "attribution": {"commit": COMMIT_ATTRIBUTION, "pr": ""},
        "permissions": permissions(kind, worktree, run_dir, cfg.cluster.data_dir, secrets_dir),
    }


def claude_env(cfg: Config, model: str, base: dict[str, str]) -> dict[str, str]:
    """base without any token (_SECRET_ENV) plus ANTHROPIC_BASE_URL=PROXY_URL (the
    llm-proxy sidecar), ANTHROPIC_AUTH_TOKEN=PROXY_TOKEN, ANTHROPIC_MODEL and
    ANTHROPIC_DEFAULT_{OPUS,SONNET,HAIKU}_MODEL=model. GH_TOKEN is empty and no git
    credential helper is configured; the wrappers read their tokens from write_token_files."""
    return {
        **{k: v for k, v in base.items() if k not in _SECRET_ENV},
        "ANTHROPIC_BASE_URL": PROXY_URL,
        "ANTHROPIC_AUTH_TOKEN": PROXY_TOKEN,
        "ANTHROPIC_MODEL": model,
        "ANTHROPIC_DEFAULT_OPUS_MODEL": model,
        "ANTHROPIC_DEFAULT_SONNET_MODEL": model,
        "ANTHROPIC_DEFAULT_HAIKU_MODEL": model,
        "GH_TOKEN": "",
    }


def build_command(kind: RunKind, pr_url: str, settings_path: Path, prompt: str) -> list[str]:
    """argv for claude, with prompt (the rendered cluster-prompt.md) via
    --append-system-prompt."""
    return [
        CLAUDE_BIN,
        "-p",
        PROMPT[kind].format(url=pr_url),
        "--agent",
        AGENT_NAME[kind],
        *CLAUDE_FLAGS,
        "--settings",
        str(settings_path),
        "--append-system-prompt",
        prompt,
    ]


def write_token_files(secrets_dir: Path, env: dict[str, str]) -> dict[str, str]:
    """Write each TOKEN_FILES token set in env to a 0400 file in secrets_dir; returns the
    file env vars for claude (whose children, the wrappers, read them)."""
    files = {}
    for secret, (var, name) in TOKEN_FILES.items():
        if value := env.get(secret):
            path = secrets_dir / name
            with os.fdopen(os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o400), "w") as f:
                f.write(value)
            files[var] = str(path)
    return files


def _git(*args: str | Path) -> str:
    # hooksPath: never run hooks a sandboxed test might have planted. No credentials: the
    # agent only reads the local mirror.
    cmd = ["git", "-c", "core.hooksPath=/dev/null", *map(str, args)]
    env = {**os.environ, "GIT_TERMINAL_PROMPT": "0"}
    out = subprocess.run(cmd, env=env, stdin=subprocess.DEVNULL, capture_output=True, text=True)
    if out.returncode:
        raise RuntimeError(f"git {' '.join(map(str, args))}: {out.stderr.strip()}")
    return out.stdout.strip()


def prepare_worktree(
    cfg: Config, repo: str, number: int, requested: str | None = None
) -> tuple[Path, str]:
    """Check out the PR head from the read-only cluster.mirror_dir(repo) (the controller
    fetched it) into a fresh clone at cluster.worktree_dir(repo, number); returns the
    worktree and the commit checked out. Never writes the mirror.

    The head is refs/pull/<number>/head, or requested (the run's head_sha) when that
    descends from it: GitHub moves refs/pull a moment after a push, so a reviewer started
    right after the fixer's push would otherwise get the commit before it."""
    mirror = cfg.cluster.mirror_dir(repo)
    sha = _git("--git-dir", mirror, "rev-parse", "--verify", f"refs/pull/{number}/head^{{commit}}")
    if requested and requested != sha and _descends(mirror, requested, sha):
        sha = requested
    return _fresh_clone(cfg, repo, number, sha)


def _fresh_clone(cfg: Config, repo: str, number: int, sha: str) -> tuple[Path, str]:
    mirror = cfg.cluster.mirror_dir(repo)
    worktree = cfg.cluster.worktree_dir(repo, number)
    # Start over each run: sandboxed PR code may have changed the old clone, .git included.
    # Only the contents go; the directory itself may be a mount point.
    worktree.mkdir(parents=True, exist_ok=True)
    for child in worktree.iterdir():
        if child.is_dir() and not child.is_symlink():
            shutil.rmtree(child)
        else:
            child.unlink()
    # A standalone clone (a local clone copies every object, PR refs included) rather than
    # `git worktree`, so .git is inside the worktree and readable from sandbox pods. Origin
    # stays the mirror (jingles-git requires it). No symlinks: PR symlinks become plain
    # files, so the agent's Read of the worktree never follows one out of it.
    _git("clone", "-q", "-c", "core.symlinks=false", "--no-checkout", mirror, worktree)
    _git("-C", worktree, "checkout", "-q", "--detach", sha)
    return worktree, sha


def prepare_branch_worktree(cfg: Config, repo: str, number: int, branch: str) -> tuple[Path, str]:
    """For an issue run: check out the tip of branch (the default branch) from the mirror
    into a fresh clone at cluster.worktree_dir(repo, number), the issue's own worktree, as
    prepare_worktree does for a PR head. Returns the worktree and the commit."""
    mirror = cfg.cluster.mirror_dir(repo)
    sha = _git("--git-dir", mirror, "rev-parse", "--verify", f"refs/heads/{branch}^{{commit}}")
    return _fresh_clone(cfg, repo, number, sha)


def _issue_branch(run_dir: Path) -> str:
    """The default branch the controller put in the run's issue-context.json."""
    branch = json.loads((run_dir / ISSUE_CONTEXT_FILE).read_text())["default_branch"]
    if not isinstance(branch, str) or not branch or branch.startswith("-") or ".." in branch:
        raise ValueError(f"bad default branch {branch!r} in {ISSUE_CONTEXT_FILE}")
    return branch


def _descends(mirror: Path, commit: str, ancestor: str) -> bool:
    """Whether commit is in the mirror and descends from ancestor."""
    try:
        _git("--git-dir", mirror, "merge-base", "--is-ancestor", ancestor, commit)
    except RuntimeError:  # not a descendant, or not in the mirror
        return False
    return True


def bundle_fix(worktree: Path, start: str, bundle: Path) -> str | None:
    """If the fixer's commits moved HEAD past start (the PR head checked out), bundle the
    commits that aren't on start or a base branch already (the mirror has those) and
    return the new HEAD; else None. Uncommitted changes are left behind."""
    head = _git("-C", worktree, "rev-parse", "HEAD")
    if head == start:
        return None
    _git("-C", worktree, "bundle", "create", "-q", bundle, "HEAD", "--not", start, "--remotes")
    return head


def _last_result_event(transcript: Path) -> dict | None:
    event = None
    with open(transcript, errors="replace") as f:
        for line in f:
            try:
                parsed = json.loads(line)
            except ValueError:
                continue  # stderr noise or a line cut off by a kill
            if isinstance(parsed, dict) and parsed.get("type") == "result":
                event = parsed
    return event


def parse_transcript(kind: RunKind, run_id: int, transcript: Path, exit_code: int) -> RunResult:
    """Build the RunResult from the final stream-json `result` event: its text goes
    through types.parse_result_line, total_cost_usd becomes cost_usd."""
    base = {"run_id": run_id, "exit_code": exit_code, "transcript_path": str(transcript)}
    event = _last_result_event(transcript) if transcript.exists() else None
    if event is None:
        return RunResult(ok=False, error=f"no result event (claude exit {exit_code})", **base)
    cost = event.get("total_cost_usd")
    cost = float(cost) if isinstance(cost, int | float) else None
    line = parse_result_line(kind, str(event.get("result") or ""))
    error = None
    if exit_code != 0:
        error = f"claude exited {exit_code}"
    elif line is None:
        error = "no valid result line in the final message"
    return RunResult(
        ok=error is None,
        outcome=line.outcome if line else None,
        result_line=line.line if line else None,
        detail=line.detail if line else None,
        cost_usd=cost,
        error=error,
        **base,
    )


def _run_claude(cmd: list[str], env: dict[str, str], cwd: Path, out: IO[str], timeout: float):
    """Run claude with stdout to out only (transcripts hold PR content, so never pod
    logs); returns the exit code."""
    proc = subprocess.Popen(
        cmd, cwd=cwd, env=env, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, text=True
    )
    timer = threading.Timer(timeout, proc.kill)  # the read loop below blocks, so kill async
    timer.start()
    try:
        for line in proc.stdout:
            out.write(line)
            out.flush()
        code = proc.wait()
    finally:
        timer.cancel()
    return TIMEOUT_EXIT if code == -signal.SIGKILL else code


def _install_claude_config(config: Path, settings: dict) -> Path:
    """Copy the pinned agent files and CLAUDE.md into ~/.claude; write settings.json."""
    home = Path(os.environ.get("HOME", "/tmp")) / ".claude"
    (home / "agents").mkdir(parents=True, exist_ok=True)
    for agent in AGENTS:
        shutil.copyfile(config / f"{agent}.md", home / "agents" / f"{agent}.md")
    shutil.copyfile(config / CLAUDE_MD, home / CLAUDE_MD)
    path = home / "settings.json"
    path.write_text(json.dumps(settings, indent=2))
    return path


def render_prompt(config: Path, values: dict[str, str]) -> str:
    """cluster-prompt.md with $NAME replaced by values[NAME] ($$ is a literal $)."""
    return Template((config / CLUSTER_PROMPT).read_text()).safe_substitute(values)


def _execute(cfg: Config, run_id: int, run_dir: Path, secrets_dir: Path) -> RunResult:
    env = os.environ
    kind, model = RunKind(env[ENV_KIND]), env[ENV_MODEL]
    repo, number = env[ENV_REPO], int(env[ENV_NUMBER])
    config = Path(env[ENV_AGENT_CONFIG])
    token_files = write_token_files(secrets_dir, dict(env))
    if kind in ISSUE_KINDS:
        branch = _issue_branch(run_dir)
        worktree, head_sha = prepare_branch_worktree(cfg, repo, number, branch)
    else:
        worktree, head_sha = prepare_worktree(cfg, repo, number, env.get(ENV_HEAD_SHA))
    settings = render_settings(cfg, kind, model, worktree, run_dir, secrets_dir)
    settings_path = _install_claude_config(config, settings)
    paths = {
        ENV_WORKTREE: str(worktree),
        ENV_REVIEW_OUT: str(run_dir / REVIEW_FILE),
        ENV_FIX_OUT: str(run_dir / FIX_FILE),
        ENV_CI_LOGS: str(run_dir / CI_LOGS_DIR),
        ENV_REVIEW_CONTEXT: str(run_dir / REVIEW_CONTEXT_FILE),
        ENV_TRIAGE_OUT: str(run_dir / TRIAGE_FILE),
        ENV_IMPL_OUT: str(run_dir / IMPL_FILE),
        ENV_ISSUE_CONTEXT: str(run_dir / ISSUE_CONTEXT_FILE),
    }
    prompt = render_prompt(config, paths)
    cmd = build_command(kind, item_url(repo, number, kind), settings_path, prompt)
    child_env = {**claude_env(cfg, model, dict(env)), **token_files, **paths}
    timeout = max(cfg.limits.agent_timeout.total_seconds() - DEADLINE_MARGIN_S, 1)
    transcript = run_dir / TRANSCRIPT_FILE
    with open(transcript, "w") as out:
        exit_code = _run_claude(cmd, child_env, worktree, out, timeout)
    result = parse_transcript(kind, run_id, transcript, exit_code)
    fix_commit = None
    if kind in COMMITTING and result.ok:
        fix_commit = bundle_fix(worktree, head_sha, run_dir / BUNDLE_FILE)
    return replace(result, head_sha=head_sha, fix_commit=fix_commit)


def _write_result(run_dir: Path, result: RunResult) -> None:
    tmp = run_dir / (RESULT_FILE + ".tmp")
    tmp.write_text(json.dumps(result.to_dict(), indent=2))
    tmp.replace(run_dir / RESULT_FILE)  # atomic, so the launcher never reads half a file


def main(argv: list[str] | None = None) -> int:
    """Entrypoint; returns 0 when result.ok."""
    logging.basicConfig(level=logging.INFO)
    cfg = load_config()
    run_id = int(os.environ[ENV_RUN_ID])
    run_dir = cfg.cluster.run_dir(run_id)
    run_dir.mkdir(parents=True, exist_ok=True)
    root = SECRETS_ROOT if SECRETS_ROOT.is_dir() else None
    secrets_dir = Path(tempfile.mkdtemp(prefix="jingles-", dir=root))  # 0700
    try:
        result = _execute(cfg, run_id, run_dir, secrets_dir)
    except Exception as e:
        log.exception("agent run %s failed", run_id)
        result = RunResult(run_id=run_id, ok=False, error=f"{type(e).__name__}: {e}")
    finally:
        shutil.rmtree(secrets_dir)
    _write_result(run_dir, result)
    return 0 if result.ok else 1
