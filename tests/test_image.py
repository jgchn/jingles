"""Checks that run inside the built image under cluster-like conditions (owner: integrator).

Skipped unless JINGLES_IMAGE_TEST=1. CI's image job (.github/workflows/ci.yml, via
scripts/image-check.sh) runs this file in the image as an arbitrary non-root UID in group 0,
with a read-only root filesystem and the controller's memory limit, and sets
JINGLES_UNOWNED_DIR to a root-owned, world-writable mount: a stand-in for an emptyDir root
the pod's UID can write into but doesn't own. Each check runs the exact command and env the
Job builders give the cluster, with real git, npm, and go against the network, so the
problems that unit tests' stubs hide show up here: a mount root the UID doesn't own, npm
config rules, and git's memory on a large repo.
"""

import os
import resource
import shutil
import subprocess
from pathlib import Path

import pytest

from conftest import NOW, REPO_ROOT
from jingles import db
from jingles.config import Config
from jingles.db import RunRecord
from jingles.jobs import mirror, sandbox_api
from jingles.types import RunKind, RunRequest, SandboxRequest, Trigger

pytestmark = pytest.mark.skipif(
    os.environ.get("JINGLES_IMAGE_TEST") != "1", reason="runs in the image (scripts/image-check.sh)"
)

FIXTURE = REPO_ROOT / "tests" / "fixtures" / "deps-project"
LARGE_REPO = "inference-sim/accuracy-dashboard"  # 50 MB delta-compressed snapshots


@pytest.fixture
def unowned() -> Path:
    """The emptyDir-root stand-in, emptied after each test."""
    root = Path(os.environ["JINGLES_UNOWNED_DIR"])
    assert root.stat().st_uid != os.getuid(), "the stand-in must not be owned by this UID"
    # It's emptied after each test, so only a dedicated empty mount will do.
    assert not any(root.iterdir()), f"{root} must start empty"
    yield root
    for entry in root.iterdir():
        shutil.rmtree(entry) if entry.is_dir() and not entry.is_symlink() else entry.unlink()


@pytest.fixture
def run(cfg: Config, conn) -> RunRecord:
    req = RunRequest(
        "inference-sim/inference-sim", 7, RunKind.REVIEWER, Trigger.MANUAL, "a" * 40, "m"
    )
    run = db.get_run(conn, db.create_run(conn, req, "m", NOW))
    cfg.cluster.worktree_dir(run.repo, run.number).mkdir(parents=True)  # the builders need it
    return run


def _env(container) -> dict[str, str]:
    return {e.name: e.value for e in container.env or []}


def _run(container, env_overrides: dict[str, str], cwd: Path) -> subprocess.CompletedProcess:
    """A Job container's own command and env, run here, with paths remapped."""
    env = {"PATH": os.environ["PATH"], **_env(container), **env_overrides}
    return subprocess.run(
        container.command, cwd=cwd, env=env, capture_output=True, text=True, timeout=600
    )


def _copy(cfg: Config, run: RunRecord, src: Path, dst: Path) -> subprocess.CompletedProcess:
    """The sandbox's copy-worktree init container, from build_sandbox_job."""
    job = sandbox_api.build_sandbox_job(cfg, run, SandboxRequest(argv=("true",)), "check")
    (copy,) = job.spec.template.spec.init_containers
    return _run(copy, {"WORKTREE_SRC": str(src), "WORKTREE": str(dst)}, cwd=dst)


def test_worktree_copy_into_an_unowned_mount_root(cfg, run, unowned, tmp_path) -> None:
    src = tmp_path / "src"
    shutil.copytree(FIXTURE, src)
    (src / ".hidden").write_text("x")
    proc = _copy(cfg, run, src, unowned)
    assert proc.returncode == 0, proc.stderr
    assert (unowned / "web" / "package.json").exists() and (unowned / ".hidden").exists()


def test_worktree_copy_fails_on_an_unreadable_entry(cfg, run, unowned, tmp_path) -> None:
    src = tmp_path / "src"
    (src / "a").mkdir(parents=True)
    (src / "b").write_text("x")
    (src / "b").chmod(0)
    try:
        proc = _copy(cfg, run, src, unowned)
    finally:
        (src / "b").chmod(0o600)
    assert proc.returncode != 0


def test_deps_prefetch_with_real_npm_and_go(cfg, run, unowned, tmp_path) -> None:
    """build_deps_job's init container and deps script, as the cluster runs them."""
    job = sandbox_api.build_deps_job(cfg, run, "check")
    (copy,) = job.spec.template.spec.init_containers
    (deps,) = job.spec.template.spec.containers
    assert (
        _run(copy, {"WORKTREE_SRC": str(FIXTURE), "WORKTREE": str(unowned)}, unowned).returncode
        == 0
    )
    scratch = tmp_path / "scratch"
    scratch.mkdir()
    # The Job's scratch mount moves to this test's dir; the run cache (under the cfg's
    # data_dir, which is itself in /tmp here) stays where the test looks for it.
    data_dir = str(cfg.cluster.data_dir)
    remap = {
        k: str(scratch) + v[len(sandbox_api.SCRATCH) :]
        for k, v in _env(deps).items()
        if (v == sandbox_api.SCRATCH or v.startswith(sandbox_api.SCRATCH + "/"))
        and not v.startswith(data_dir)
    }
    proc = _run(deps, remap, cwd=unowned)
    assert proc.returncode == 0, proc.stdout + proc.stderr
    cache, out = Path(_env(deps)["RUN_CACHE"]), proc.stdout + proc.stderr
    npm_pkg = cache / "node_modules" / "web" / "node_modules" / "is-number" / "package.json"
    assert npm_pkg.exists(), out
    assert list((cache / "go").glob("github.com/google/go-cmp@v0.6.0")), out


# git's peak RSS on the LARGE_REPO clone: about 430 MiB with mirror.LOW_MEMORY_GIT, over
# 1.1 GiB with git's defaults (which OOM-killed a 1Gi controller). Well under the cap, so
# losing the settings fails here even on a runner whose fewer CPUs mean fewer git threads.
MIRROR_PEAK_MIB = 700


def test_mirror_clone_of_a_large_repo_stays_small(cfg) -> None:
    """The controller's sync_mirror of a large repo, inside the controller's memory limit."""
    mirror.sync_mirror(cfg, LARGE_REPO, token="")
    assert (cfg.cluster.mirror_dir(LARGE_REPO) / "HEAD").exists()
    # The largest RSS of any finished descendant: on Linux, git's index-pack. Earlier tests'
    # npm and go children are far smaller.
    peak_mib = resource.getrusage(resource.RUSAGE_CHILDREN).ru_maxrss / 1024
    print(f"git peak RSS on {LARGE_REPO}: {peak_mib:.0f} MiB")  # shown by image-check.sh
    assert peak_mib < MIRROR_PEAK_MIB, f"git peaked at {peak_mib:.0f} MiB"
