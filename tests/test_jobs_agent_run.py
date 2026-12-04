"""Tests for jingles.jobs.agent_run with a fake claude binary and a local git mirror."""

import json
import os
import stat
import subprocess
import sys
from pathlib import Path

import pytest

from conftest import REPO, install_agent_config
from jingles.config import Config
from jingles.jobs import BUNDLE_FILE, RESULT_FILE, REVIEW_FILE, agent_run, git_ro
from jingles.types import Outcome, RunKind, RunResult

# Prints a stream-json transcript; records its argv/env; writes $REVIEW_OUT when asked.
FAKE_CLAUDE = """#!{python}
import json, os, sys
files = [os.environ[v] for v in ("JINGLES_GH_TOKEN_FILE", "JINGLES_RUN_TOKEN_FILE")]
tokens = [[open(f).read(), os.stat(f).st_mode & 0o777] for f in files]
open(os.environ["FAKE_LOG"], "w").write(json.dumps({{"argv": sys.argv, "env": dict(os.environ),
    "cwd": os.getcwd(), "tokens": tokens}}))
if os.environ.get("REVIEW_OUT"):
    review = {{"commit_id": "c" * 40, "body": "Looks good <!-- pr-reviewer sha=c -->",
        "comments": [{{"path": "a.go", "line": 3, "body": "nit"}}]}}
    json.dump(review, open(os.environ["REVIEW_OUT"], "w"))
if os.environ.get("FAKE_COMMIT"):  # a fixer committing in its worktree
    import subprocess
    open("a.go", "a").write("// fixed\\n")
    ident = ["-c", "user.name=f", "-c", "user.email=f@f"]
    subprocess.run(["git", *ident, "commit", "-qam", "Fix"], check=True)
print(json.dumps({{"type": "system", "subtype": "init"}}))
print("not json")
print(json.dumps({{"type": "result", "subtype": "success", "total_cost_usd": 1.25,
    "result": os.environ.get("FAKE_RESULT", "Review posted.\\n**VERDICT: READY (clean)**")}}))
sys.exit(int(os.environ.get("FAKE_EXIT", "0")))
"""


def _git(*args: str | Path) -> str:
    out = subprocess.run(["git", *map(str, args)], check=True, capture_output=True, text=True)
    return out.stdout.strip()


@pytest.fixture
def mirror(cfg: Config, tmp_path: Path) -> str:
    """A mirror of a local repo with refs/pull/7/head; returns that head's sha."""
    src = tmp_path / "src"
    _git("init", "-q", "-b", "main", src)
    (src / "a.go").write_text("package a\n")
    _git("-C", src, "add", ".")
    _git("-C", src, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-qm", "init")
    _git("-C", src, "update-ref", "refs/pull/7/head", "HEAD")
    mirror = cfg.cluster.mirror_dir(REPO)
    mirror.parent.mkdir(parents=True)
    _git("clone", "-q", "--mirror", src, mirror)
    return _git("-C", src, "rev-parse", "HEAD")


@pytest.fixture
def fake_claude(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> Path:
    bin_dir = tmp_path / "bin"
    bin_dir.mkdir()
    script = bin_dir / "claude"
    script.write_text(FAKE_CLAUDE.format(python=sys.executable))
    script.chmod(0o755)
    log = tmp_path / "claude-call.json"
    monkeypatch.setenv("PATH", f"{bin_dir}:/usr/bin:/bin")
    monkeypatch.setenv("FAKE_LOG", str(log))
    return log


@pytest.fixture
def run_env(cfg: Config, monkeypatch: pytest.MonkeyPatch, tmp_path: Path) -> Path:
    run_dir = cfg.cluster.run_dir(5)
    env = {
        "JINGLES_RUN_ID": "5",
        "JINGLES_REPO": REPO,
        "JINGLES_PR_NUMBER": "7",
        "JINGLES_KIND": "reviewer",
        "JINGLES_MODEL": "opus-internal",
        "JINGLES_POSTING": "manual",
        "GITHUB_TOKEN": "gh-test",
        "GITHUB_READ_TOKEN": "gh-read-test",
        "LITELLM_KEY": "llm-test",
        "JINGLES_RUN_TOKEN": "run-test",
        "HOME": str(tmp_path / "home"),
        "JINGLES_AGENT_CONFIG": str(install_agent_config(cfg)),
    }
    for k, v in env.items():
        monkeypatch.setenv(k, v)
    monkeypatch.setattr(agent_run, "load_config", lambda: cfg)
    monkeypatch.setattr(agent_run, "SECRETS_ROOT", tmp_path / "shm")
    (tmp_path / "shm").mkdir()
    return run_dir


def _result(run_dir: Path) -> RunResult:
    return RunResult.from_dict(json.loads((run_dir / RESULT_FILE).read_text()))


def test_render_settings(cfg: Config, tmp_path: Path) -> None:
    run_dir, wt = cfg.cluster.run_dir(5), cfg.cluster.worktree_dir(REPO, 7)
    secrets = tmp_path / "secrets"
    settings = agent_run.render_settings(cfg, RunKind.REVIEWER, "m", wt, run_dir, secrets)
    assert settings["model"] == "m"
    assert settings["env"] == {"CLAUDE_CODE_DISABLE_1M_CONTEXT": "1"}
    assert settings["modelSettings"] == {"m": {"autoCompactWindow": "auto"}}
    assert settings["attribution"] == {"commit": "Assisted-by: Claude Code", "pr": ""}
    perms = settings["permissions"]
    assert perms["defaultMode"] == "dontAsk"
    assert perms["disableBypassPermissionsMode"] == "disable"
    assert f"Edit(/{run_dir / REVIEW_FILE})" in perms["allow"]
    assert f"Read(/{wt}/**)" in perms["allow"]
    assert f"Read(/{tmp_path / 'secrets'}/**)" in perms["deny"]


def test_claude_env_holds_no_token(cfg: Config) -> None:
    base = {
        "LITELLM_KEY": "k",
        "GITHUB_TOKEN": "rw",
        "GITHUB_READ_TOKEN": "ro",
        "JINGLES_RUN_TOKEN": "run",
        "X": "1",
    }
    env = agent_run.claude_env(cfg, "m", base)
    # LiteLLM only through the sidecar, with a placeholder; the real key never reaches claude.
    assert env["ANTHROPIC_BASE_URL"] == "http://127.0.0.1:4000"
    assert env["ANTHROPIC_AUTH_TOKEN"] == "jingles-sidecar"
    assert env["X"] == "1" and env["GH_TOKEN"] == ""
    assert not set(base) - {"X"} & set(env)
    assert not {"k", "rw", "ro", "run"} & set(env.values())
    assert not any(k.startswith("GIT_CONFIG") for k in env)  # no credential helper
    for slot in ("", "_DEFAULT_OPUS", "_DEFAULT_SONNET", "_DEFAULT_HAIKU"):
        assert env[f"ANTHROPIC{slot}_MODEL"] == "m"


def test_build_command(tmp_path: Path) -> None:
    url = f"https://github.com/{REPO}/pull/7"
    cmd = agent_run.build_command(RunKind.REVIEWER, url, tmp_path / "s.json", "PROMPT")
    assert cmd[:5] == ["claude", "-p", f"Review {url}", "--agent", "pr-reviewer"]
    assert "stream-json" in cmd and str(tmp_path / "s.json") in cmd
    assert cmd[cmd.index("--permission-mode") + 1] == "dontAsk"
    assert cmd[cmd.index("--permission-prompts") + 1] == "none"
    assert cmd[cmd.index("--setting-sources") + 1] == "user"
    assert "--strict-mcp-config" in cmd
    assert not any("bypass" in arg.lower() for arg in cmd)
    assert cmd[cmd.index("--append-system-prompt") + 1] == "PROMPT"
    fixer = agent_run.build_command(RunKind.FIXER, url, tmp_path / "s.json", "PROMPT")
    assert "--agent" in fixer and "pr-fixer" in fixer


def test_cluster_prompt_is_rendered_from_config(cfg: Config) -> None:
    config = install_agent_config(cfg)
    values = {"JINGLES_WORKTREE": "/wt", "REVIEW_OUT": "/run/review.json"}
    prompt = agent_run.render_prompt(config, values)
    for tool in ("jingles-gh-get", "jingles-git", "sandbox-run", "`/run/review.json`"):
        assert tool in prompt
    assert "`$REVIEW_OUT` is `/run/review.json`" in prompt  # $$ stays a literal $
    assert "every posting mode" in prompt
    assert "$FIX_OUT" in prompt and "$JINGLES_CI_LOGS" in prompt  # unset here: left as is
    (config / "cluster-prompt.md").write_text("Write to $REVIEW_OUT. Cost: $$5, $OTHER.")
    assert agent_run.render_prompt(config, values) == "Write to /run/review.json. Cost: $5, $OTHER."


def test_parse_transcript(tmp_path: Path) -> None:
    t = tmp_path / "t.jsonl"
    t.write_text(json.dumps({"type": "result", "result": "STATUS: BLOCKED (conflict)"}) + "\n")
    r = agent_run.parse_transcript(RunKind.FIXER, 1, t, 0)
    assert r.ok and r.outcome == Outcome.BLOCKED and r.detail == "conflict" and r.cost_usd is None
    assert not agent_run.parse_transcript(RunKind.REVIEWER, 1, t, 0).ok  # wrong keyword
    assert agent_run.parse_transcript(RunKind.FIXER, 1, t, 2).error == "claude exited 2"
    missing = agent_run.parse_transcript(RunKind.FIXER, 1, tmp_path / "none", 1)
    assert not missing.ok and "no result event" in missing.error


def _tree(root: Path) -> dict[str, float]:
    return {str(p): p.stat().st_mtime for p in [root, *root.rglob("*")]}


def test_prepare_worktree_clones_from_a_read_only_mirror(cfg: Config, mirror: str) -> None:
    path = cfg.cluster.mirror_dir(REPO)
    for p in [path, *path.rglob("*")]:  # as mounted in the agent pod
        p.chmod(p.stat().st_mode & ~(stat.S_IWUSR | stat.S_IWGRP | stat.S_IWOTH))
    before, siblings = _tree(path), set(os.listdir(path.parent))
    try:
        wt, sha = agent_run.prepare_worktree(cfg, REPO, 7)
        assert sha == mirror and _git("-C", wt, "rev-parse", "HEAD") == mirror
        assert (wt / ".git").is_dir()  # standalone clone, mountable alone in a sandbox
        assert _git("-C", wt, "remote", "get-url", "origin") == str(path)
        (wt / "junk").write_text("x")
        _git("-C", wt, "config", "core.fsmonitor", "evil")  # what sandboxed code could do
        assert agent_run.prepare_worktree(cfg, REPO, 7) == (wt, mirror)  # starts over
        assert not (wt / "junk").exists() and "fsmonitor" not in (wt / ".git/config").read_text()
        assert _tree(path) == before and set(os.listdir(path.parent)) == siblings  # no lock file
    finally:
        for p in [path, *path.rglob("*")]:
            p.chmod(p.stat().st_mode | stat.S_IWUSR)


def test_prepare_worktree_takes_a_requested_head_github_has_not_caught_up_with(
    cfg: Config, mirror: str
) -> None:
    """Right after the fixer's push, refs/pull/N/head is still the commit before it."""
    path = cfg.cluster.mirror_dir(REPO)
    tree = _git("--git-dir", path, "rev-parse", f"{mirror}^{{tree}}")
    ident = ["-c", "user.name=t", "-c", "user.email=t@t"]
    pushed = _git(*ident, "--git-dir", path, "commit-tree", "-p", mirror, "-m", "fix", tree)
    other = _git(*ident, "--git-dir", path, "commit-tree", "-m", "unrelated", tree)
    wt, sha = agent_run.prepare_worktree(cfg, REPO, 7, pushed)
    assert sha == pushed and _git("-C", wt, "rev-parse", "HEAD") == pushed
    # A head that moved on past the request, or one not descended from refs/pull, loses.
    _git("--git-dir", path, "update-ref", "refs/pull/7/head", pushed)
    assert agent_run.prepare_worktree(cfg, REPO, 7, mirror)[1] == pushed
    assert agent_run.prepare_worktree(cfg, REPO, 7, other)[1] == pushed
    assert agent_run.prepare_worktree(cfg, REPO, 7, "f" * 40)[1] == pushed


def test_worktree_symlinks_are_plain_files(cfg: Config, tmp_path: Path) -> None:
    src = tmp_path / "src"
    _git("init", "-q", "-b", "main", src)
    (src / "link").symlink_to("/etc/hostname")
    _git("-C", src, "add", ".")
    _git("-C", src, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "-qm", "link")
    _git("-C", src, "update-ref", "refs/pull/7/head", "HEAD")
    _git("clone", "-q", "--mirror", src, cfg.cluster.mirror_dir(REPO))
    wt, _ = agent_run.prepare_worktree(cfg, REPO, 7)
    assert not (wt / "link").is_symlink() and (wt / "link").read_text() == "/etc/hostname"


def test_jingles_git_accepts_a_prepared_worktree(
    cfg: Config, mirror: str, monkeypatch: pytest.MonkeyPatch, capfd: pytest.CaptureFixture
) -> None:
    wt, sha = agent_run.prepare_worktree(cfg, REPO, 7)
    monkeypatch.setenv("JINGLES_WORKTREE", str(wt))
    monkeypatch.setenv("JINGLES_REPO", REPO)
    monkeypatch.setattr(git_ro, "load_config", lambda: cfg)
    assert git_ro.main(["rev-parse", "HEAD"]) == 0
    assert capfd.readouterr().out.strip() == sha


def test_write_token_files(tmp_path: Path) -> None:
    env = {"GITHUB_READ_TOKEN": "ro", "JINGLES_RUN_TOKEN": "run", "LITELLM_KEY": "k"}
    files = agent_run.write_token_files(tmp_path, env)
    assert set(files) == {"JINGLES_GH_TOKEN_FILE", "JINGLES_RUN_TOKEN_FILE"}
    for var, value in (("JINGLES_GH_TOKEN_FILE", "ro"), ("JINGLES_RUN_TOKEN_FILE", "run")):
        path = Path(files[var])
        assert path.read_text() == value and stat.S_IMODE(path.stat().st_mode) == 0o400


def test_main_end_to_end(
    cfg: Config, mirror: str, fake_claude: Path, run_env: Path, capfd: pytest.CaptureFixture
) -> None:
    assert agent_run.main() == 0
    assert "total_cost_usd" not in capfd.readouterr().out  # transcript is not in pod logs
    result = _result(run_env)
    assert result.ok and result.outcome == Outcome.READY and result.detail == "clean"
    assert result.cost_usd == 1.25 and result.head_sha == mirror
    assert result.review is None  # the launcher reads review.json itself
    assert (run_env / REVIEW_FILE).exists()
    call = json.loads(fake_claude.read_text())
    assert call["env"]["ANTHROPIC_MODEL"] == "opus-internal"
    assert call["env"]["ANTHROPIC_AUTH_TOKEN"] == "jingles-sidecar"
    assert call["env"]["GH_TOKEN"] == "" and "llm-test" not in call["env"].values()
    for var in ("GITHUB_TOKEN", "GITHUB_READ_TOKEN", "LITELLM_KEY", "JINGLES_RUN_TOKEN"):
        assert var not in call["env"]
    assert call["tokens"] == [["gh-read-test", 0o400], ["run-test", 0o400]]
    secrets = Path(call["env"]["JINGLES_GH_TOKEN_FILE"]).parent
    assert secrets.parent == run_env.parents[1] / "shm" and not secrets.exists()  # removed
    assert call["env"]["REVIEW_OUT"] == str(run_env / REVIEW_FILE)
    assert Path(call["cwd"]).samefile(call["env"]["JINGLES_WORKTREE"])
    settings = json.loads(Path(call["argv"][call["argv"].index("--settings") + 1]).read_text())
    assert settings["model"] == "opus-internal"
    assert settings["permissions"]["defaultMode"] == "dontAsk"
    assert f"Edit(/{run_env / REVIEW_FILE})" in settings["permissions"]["allow"]
    assert f"Read(/{secrets}/**)" in settings["permissions"]["deny"]
    assert (run_env / "transcript.jsonl").read_text().count("\n") == 3
    prompt = call["argv"][call["argv"].index("--append-system-prompt") + 1]
    assert f"`{run_env / REVIEW_FILE}`" in prompt and "$REVIEW_OUT`" in prompt
    home = Path(call["env"]["HOME"]) / ".claude"
    config = Path(call["env"]["JINGLES_AGENT_CONFIG"])
    assert (home / "agents/pr-reviewer.md").read_text() == (config / "pr-reviewer.md").read_text()
    assert (home / "CLAUDE.md").exists() and not (home / "cluster-prompt.md").exists()


def test_main_writes_result_on_failure(
    cfg: Config, mirror: str, fake_claude: Path, run_env: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.setenv("FAKE_EXIT", "1")
    assert agent_run.main() == 1
    assert _result(run_env).error == "claude exited 1"


def test_main_writes_result_when_setup_fails(
    run_env: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    def broken(*_: object) -> Path:
        raise subprocess.CalledProcessError(128, "git fetch")

    monkeypatch.setattr(agent_run, "prepare_worktree", broken)
    assert agent_run.main() == 1
    result = _result(run_env)
    assert not result.ok and result.run_id == 5 and "CalledProcessError" in result.error


def test_timeout_kills_claude(tmp_path: Path) -> None:
    out = tmp_path / "out"
    with open(out, "w") as f:
        code = agent_run._run_claude(["sleep", "10"], {}, tmp_path, f, timeout=0.2)
    assert code == agent_run.TIMEOUT_EXIT


def test_main_fixer_bundles_its_commits(
    cfg: Config, mirror: str, fake_claude: Path, run_env: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.setenv("JINGLES_KIND", "fixer")
    monkeypatch.setenv("FAKE_RESULT", "Fixed.\nSTATUS: CONTINUE")
    monkeypatch.setenv("FAKE_COMMIT", "1")
    assert agent_run.main() == 0
    result = _result(run_env)
    assert result.head_sha == mirror and result.fix_commit not in (None, mirror)
    bundle = run_env / BUNDLE_FILE
    heads = _git("bundle", "list-heads", bundle).split()
    assert heads[0] == result.fix_commit
    call = json.loads(fake_claude.read_text())
    assert call["env"]["FIX_OUT"] == str(run_env / "fix.json")
    assert call["env"]["JINGLES_CI_LOGS"] == str(run_env / "ci-logs")
    assert call["env"]["JINGLES_REVIEW_CONTEXT"] == str(run_env / "review-context.json")


def test_main_fixer_without_commits_has_no_bundle(
    cfg: Config, mirror: str, fake_claude: Path, run_env: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.setenv("JINGLES_KIND", "fixer")
    monkeypatch.setenv("FAKE_RESULT", "STATUS: DONE (nothing to do)")
    assert agent_run.main() == 0
    assert _result(run_env).fix_commit is None and not (run_env / BUNDLE_FILE).exists()


def test_issue_runs_check_out_the_default_branch_tip(cfg: Config, mirror: str) -> None:
    wt, sha = agent_run.prepare_branch_worktree(cfg, REPO, 2819, "main")
    assert sha == _git("--git-dir", cfg.cluster.mirror_dir(REPO), "rev-parse", "refs/heads/main")
    assert _git("-C", wt, "rev-parse", "HEAD") == sha
    assert wt == cfg.cluster.worktree_dir(REPO, 2819)


def test_issue_runs_are_prompted_with_the_issue(tmp_path: Path) -> None:
    url = f"https://github.com/{REPO}/issues/2819"
    cmd = agent_run.build_command(RunKind.ISSUE_REVIEWER, url, tmp_path / "s.json", "P")
    assert cmd[2] == f"Handle the issue {url}" and "issue-reviewer" in cmd
    cmd = agent_run.build_command(RunKind.ISSUE_IMPLEMENTER, url, tmp_path / "s.json", "P")
    assert cmd[2] == f"Implement the issue {url}" and "issue-implementer" in cmd
