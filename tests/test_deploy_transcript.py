"""deploy/transcript.sh: validates the run id and only cats the transcript (fake oc)."""

import os
import shutil
import subprocess
from pathlib import Path

import pytest

from conftest import REPO_ROOT


@pytest.fixture
def run(tmp_path: Path):
    deploy = tmp_path / "deploy"
    deploy.mkdir()
    shutil.copy(REPO_ROOT / "deploy" / "transcript.sh", deploy)
    bin_dir = tmp_path / "bin"
    bin_dir.mkdir()
    (bin_dir / "oc").write_text('#!/bin/sh\nprintf "%s\\n" "$@"\n')
    (bin_dir / "oc").chmod(0o755)
    env = {**os.environ, "PATH": f"{bin_dir}:{os.environ['PATH']}"}
    env.pop("NAMESPACE", None)

    def run(*args: str, **extra: str) -> subprocess.CompletedProcess:
        return subprocess.run(
            [str(deploy / "transcript.sh"), *args],
            capture_output=True,
            text=True,
            env={**env, **extra},
            timeout=30,
        )

    run.deploy = deploy
    return run


def test_cats_the_run_transcript_in_the_controller(run) -> None:
    proc = run("42")
    assert proc.returncode == 0, proc.stderr
    assert proc.stdout.split("\n")[:-1] == [
        "-n",
        "jchen",
        "exec",
        "deploy/jingles-controller",
        "-c",
        "controller",
        "--",
        "cat",
        "/data/runs/42/transcript.jsonl",
    ]


def test_namespace_from_env_file_or_variable(run) -> None:
    (run.deploy / "jingles.env").write_text("# x\nNAMESPACE=team-ns\n")
    assert run("7").stdout.split("\n")[1] == "team-ns"
    assert run("7", NAMESPACE="other").stdout.split("\n")[1] == "other"


@pytest.mark.parametrize("arg", ["abc", "1;rm -rf /", "../1", "", "-1"])
def test_rejects_a_non_numeric_run_id(run, arg: str) -> None:
    proc = run(arg)
    assert proc.returncode == 2 and proc.stdout == ""


def test_needs_exactly_one_argument(run) -> None:
    assert run().returncode == 2 and run("1", "2").returncode == 2
