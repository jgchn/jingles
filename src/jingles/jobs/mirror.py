"""Repo mirrors on the PVC (owner: jobs).

The controller clones or fetches cluster.mirror_dir(repo) from GitHub with its own token
before a run's Job starts. Agent pods mount the mirror read-only and check the PR out
from it, so they never fetch from GitHub with git.
"""

import os
import shutil
import subprocess

from jingles.config import Config
from jingles.jobs import GIT_AUTH_ENV

GIT_TIMEOUT_S = 600
# Fetches run inside the controller's memory limit. A repo of large delta-compressed files
# (accuracy-dashboard's 50 MB snapshots) made index-pack's default threads and delta cache
# use more than 1 GiB, so the controller was OOM-killed mid-fetch and retried on every start.
LOW_MEMORY_GIT = (
    "-c",
    "pack.threads=1",
    "-c",
    "core.deltaBaseCacheLimit=32m",
    "-c",
    "core.bigFileThreshold=16m",
)


def sync_mirror(cfg: Config, repo: str, token: str) -> None:
    """Clone the mirror on first use, else fetch it; raises CalledProcessError on failure."""
    mirror = cfg.cluster.mirror_dir(repo)
    env = {**os.environ, **GIT_AUTH_ENV, "GH_TOKEN": token}
    if (mirror / "HEAD").exists():
        args = ["-C", str(mirror), "fetch", "--prune", "origin"]
    else:  # first use, or a clone that died partway
        shutil.rmtree(mirror, ignore_errors=True)
        mirror.parent.mkdir(parents=True, exist_ok=True)
        args = ["clone", "--mirror", f"https://github.com/{repo}.git", str(mirror)]
    subprocess.run(
        ["git", "-c", "core.hooksPath=/dev/null", *LOW_MEMORY_GIT, *args],
        check=True,
        capture_output=True,
        text=True,
        env=env,
        stdin=subprocess.DEVNULL,
        timeout=GIT_TIMEOUT_S,
    )
