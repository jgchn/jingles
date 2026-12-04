"""Kubernetes helpers shared by the agent launcher and the sandbox API."""

import logging
import os
import re
import shutil
from pathlib import Path
from typing import Literal

from kubernetes.client import (
    V1Capabilities,
    V1Job,
    V1PersistentVolumeClaimVolumeSource,
    V1PodSecurityContext,
    V1SeccompProfile,
    V1SecurityContext,
    V1Volume,
    V1VolumeMount,
)
from kubernetes.client.exceptions import ApiException

from jingles.config import Config
from jingles.types import LABEL_APP, LABEL_ROLE, LABEL_RUN_ID

log = logging.getLogger(__name__)

APP = "jingles"
DATA_VOLUME = "data"

JobState = Literal["running", "succeeded", "failed", "deadline"]
Role = Literal["agent", "sandbox", "deps"]


def labels(role: Role, run_id: int) -> dict[str, str]:
    return {LABEL_APP: APP, LABEL_ROLE: role, LABEL_RUN_ID: str(run_id)}


def selector(role: Role) -> str:
    return f"{LABEL_APP}={APP},{LABEL_ROLE}={role}"


def data_volume(cfg: Config) -> V1Volume:
    return V1Volume(
        name=DATA_VOLUME,
        persistent_volume_claim=V1PersistentVolumeClaimVolumeSource(claim_name=cfg.cluster.pvc),
    )


def sub_path(cfg: Config, path: Path) -> str:
    """Path relative to the PVC root, for volumeMounts.subPath."""
    return str(path.relative_to(cfg.cluster.data_dir))


def pvc_mount(
    cfg: Config, path: Path, *, read_only: bool, mount_path: str | None = None
) -> V1VolumeMount:
    """Mount only `path` of the PVC (a subPath), at the same path in the pod by default."""
    return V1VolumeMount(
        name=DATA_VOLUME,
        mount_path=mount_path or str(path),
        sub_path=sub_path(cfg, path),
        read_only=read_only,
    )


def run_cache(cfg: Config, run_id: int) -> Path:
    """The run's own dependency cache: go/ (GOMODCACHE), npm/ (npm's download cache),
    and node_modules/<dir>/node_modules for each npm project. Only the run's deps Job
    writes it; its agent and sandboxes mount it read-only. Removed when the run finishes."""
    return cfg.cluster.data_dir / "cache" / "runs" / str(run_id)


def go_mod_cache(cfg: Config, run_id: int) -> Path:
    return run_cache(cfg, run_id) / "go"


def remove_run_cache(cfg: Config, run_id: int) -> None:
    """Delete the run's cache."""
    _remove(run_cache(cfg, run_id), f"the cache of run {run_id}")


def remove_worktree(cfg: Config, repo: str, number: int) -> None:
    """Delete a PR's or issue's worktree once no run is on it: every run clones a fresh
    one (agent_run.prepare_worktree), and a finished run's commits are in its bundle, so
    nothing is lost. Each holds a full clone, so keeping them filled the PVC once issue
    runs made one per issue."""
    _remove(cfg.cluster.worktree_dir(repo, number), f"the worktree of {repo}#{number}")


def _remove(path: Path, what: str) -> None:
    """rmtree that gets through read-only files: Go writes its module cache read-only,
    so chmod first. A symlink is never chmodded (that would change its target);
    unlinking needs only its parent writable."""

    def writable(func, path, _exc) -> None:
        os.chmod(Path(path).parent, 0o700)  # a real dir: rmtree never follows symlinks
        if not os.path.islink(path):
            os.chmod(path, 0o700)
        func(path)

    if not path.exists():
        return
    try:
        shutil.rmtree(path, onexc=writable)
    except OSError as e:
        log.warning("removing %s failed: %s", what, e)


def pull_policy(image: str) -> str:
    """IfNotPresent only for an immutable image (a digest or a full commit sha tag); a
    moving tag like :main must be pulled every time or nodes run stale images."""
    immutable = re.search(r"@sha256:[0-9a-f]{64}$|:[0-9a-f]{40}$", image)
    return "IfNotPresent" if immutable else "Always"


def pod_security() -> V1PodSecurityContext:
    return V1PodSecurityContext(
        run_as_non_root=True, seccomp_profile=V1SeccompProfile(type="RuntimeDefault")
    )


def container_security(read_only_root: bool) -> V1SecurityContext:
    return V1SecurityContext(
        allow_privilege_escalation=False,
        read_only_root_filesystem=read_only_root,
        capabilities=V1Capabilities(drop=["ALL"]),
    )


def job_state(job: V1Job) -> JobState:
    status = job.status
    for cond in (status and status.conditions) or ():
        if cond.status != "True":
            continue
        if cond.type == "Complete":
            return "succeeded"
        if cond.type == "Failed":
            return "deadline" if cond.reason == "DeadlineExceeded" else "failed"
    if status and status.succeeded:
        return "succeeded"
    if status and status.failed:
        return "failed"
    return "running"


def is_not_found(e: ApiException) -> bool:
    return e.status == 404
