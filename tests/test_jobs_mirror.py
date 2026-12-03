"""jobs.mirror: the controller clones or fetches mirrors; no network in tests."""

import os
import subprocess
import sys

import pytest

from conftest import REPO
from jingles.config import Config
from jingles.jobs import GIT_AUTH_ENV, mirror


def _record(monkeypatch) -> list[dict]:
    calls: list[dict] = []
    monkeypatch.setattr(
        mirror.subprocess, "run", lambda args, **kw: calls.append({"args": args, **kw})
    )
    return calls


def test_clones_on_first_use_and_after_a_partial_clone(cfg: Config, monkeypatch) -> None:
    calls = _record(monkeypatch)
    path = cfg.cluster.mirror_dir(REPO)
    path.mkdir(parents=True)
    (path / "junk").write_text("left by a clone that died")
    mirror.sync_mirror(cfg, REPO, "tok")
    [call] = calls
    url = f"https://github.com/{REPO}.git"
    assert call["args"][-4:] == ["clone", "--mirror", url, str(path)]
    assert not path.exists()  # the partial clone was removed first
    assert call["env"]["GH_TOKEN"] == "tok" and call["check"] is True


def test_fetches_an_existing_mirror(cfg: Config, monkeypatch) -> None:
    calls = _record(monkeypatch)
    path = cfg.cluster.mirror_dir(REPO)
    path.mkdir(parents=True)
    (path / "HEAD").write_text("ref: refs/heads/main\n")
    mirror.sync_mirror(cfg, REPO, "tok")
    assert calls[0]["args"][-5:] == ["-C", str(path), "fetch", "--prune", "origin"]


def test_git_runs_with_low_memory_settings_under_a_cap(cfg: Config, monkeypatch) -> None:
    calls = _record(monkeypatch)
    mirror.sync_mirror(cfg, REPO, "tok")
    args = calls[0]["args"]
    assert args[:4] == mirror.CAPPED_GIT and args[4] == "git"
    for setting in ("pack.threads=1", "core.deltaBaseCacheLimit=32m", "core.packedGitLimit=256m"):
        assert setting in args


@pytest.mark.skipif(sys.platform != "linux", reason="ulimit -v is enforced on Linux only")
def test_the_cap_turns_a_runaway_child_into_a_failure() -> None:
    """Past GIT_MEMORY_KIB the child's allocation fails; the controller isn't OOM-killed."""
    hog = [sys.executable, "-c", "x = bytearray(2 * 1024**3)"]
    proc = subprocess.run([*mirror.CAPPED_GIT, *hog], capture_output=True)
    assert proc.returncode != 0 and b"MemoryError" in proc.stderr


def test_the_cap_wrapper_passes_arguments_through() -> None:
    proc = subprocess.run([*mirror.CAPPED_GIT, "echo", "a b", "c"], capture_output=True, text=True)
    assert proc.returncode == 0 and proc.stdout == "a b c\n"


def test_git_gets_the_token_under_the_cap() -> None:
    """The credential helper runs inside the cap; gh's Go runtime couldn't start there."""
    no_user_config = {"GIT_CONFIG_GLOBAL": os.devnull, "GIT_CONFIG_NOSYSTEM": "1"}
    env = {**os.environ, **no_user_config, **GIT_AUTH_ENV, "GH_TOKEN": "tok"}
    proc = subprocess.run(
        [*mirror.CAPPED_GIT, "git", "credential", "fill"],
        input="protocol=https\nhost=github.com\n\n",
        capture_output=True,
        text=True,
        env=env,
    )
    assert proc.returncode == 0, proc.stderr
    assert "username=x-access-token\npassword=tok\n" in proc.stdout
