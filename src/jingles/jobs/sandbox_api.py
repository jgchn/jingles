"""Controller-side sandbox API (owner: jobs). DESIGN.md 8.

Served on cluster.sandbox_api_port, reachable only from agent pods (NetworkPolicy),
never through the OAuth-proxied Route. POST /v1/exec:
- 401 unless the bearer token matches db.get_run_by_token for a run with status running
- 400 if cwd escapes the worktree
- otherwise run a sandbox Job and return types.SandboxResponse as JSON
At most limits.sandbox_jobs sandbox and deps Jobs run at once; extra requests wait.

Before a run's first sandbox, a deps Job (no secrets, egress only to the package
registries) downloads the PR's Go modules and npm packages into the run's own cache
(_k8s.run_cache), so sandboxes, which have no network, build offline.
"""

import logging
import secrets
import threading
import time
from dataclasses import asdict, replace
from pathlib import Path, PurePosixPath

from fastapi import FastAPI, Header, HTTPException
from kubernetes.client import (
    BatchV1Api,
    CoreV1Api,
    V1Container,
    V1EmptyDirVolumeSource,
    V1EnvVar,
    V1Job,
    V1JobSpec,
    V1ObjectMeta,
    V1PodSpec,
    V1PodTemplateSpec,
    V1ResourceRequirements,
    V1Volume,
    V1VolumeMount,
)
from kubernetes.client.exceptions import ApiException
from pydantic import BaseModel, Field

from jingles import db
from jingles.config import Config
from jingles.db import RunRecord
from jingles.jobs import _k8s, npm_lock
from jingles.types import RunStatus, SandboxRequest, SandboxResponse

log = logging.getLogger(__name__)

SCRATCH = "/tmp"
SCRATCH_LIMIT = "4Gi"
WORKTREE_SRC = "/worktree-src"  # the PVC worktree, read-only, in the sandbox's copy step
MAX_OUTPUT_BYTES = 1 << 20
MAX_OUTPUT_LINES = 20000  # the log is read from this many lines from the end, then capped
TIMEOUT_EXIT = 124
POLL_S = 1.0
WAIT_GRACE_S = 120  # beyond activeDeadlineSeconds, for scheduling and log collection
GO_PROXY = "https://proxy.golang.org"  # no ",direct": modules never come from VCS hosts
NPM_REGISTRY = npm_lock.REGISTRY
NOTE_PREFIX = "jingles-note: "  # deps output lines passed on to the agent
# Runs in the deps Job on its emptyDir copy of the worktree, so nothing it does reaches
# the PVC except the run's cache. Nothing from the PR executes: `go mod download` runs no
# package code and npm skips lifecycle scripts. Project .npmrc files are deleted (npm
# reads only the empty $TMPDIR/npmrc-user and npmrc-global), and a project (a dir with
# package.json) is skipped unless it has a lockfile and every lockfile npm reads there is
# registry-only.
# node_modules goes to the run cache, where the run's sandboxes pick it up.
DEPS_SCRIPT = r"""
: >"$TMPDIR/npmrc-user"
: >"$TMPDIR/npmrc-global"
: >"$TMPDIR/notes"
find . -name .npmrc -exec rm -rf {} +
find . \( -name .git -o -name node_modules -o -name vendor \) -prune -o \
  -type f \( -name go.mod -o -name package.json \) -print >"$TMPDIR/manifests"
status=0
while IFS= read -r f; do
  dir=$(dirname "$f")
  case "$f" in
    */go.mod) (cd "$dir" && go mod download </dev/null) || status=1 ;;
    *)
      if ! why=$(python3 -I -m jingles.jobs.npm_lock "$dir"); then
        echo "skipped npm ci in $dir ($why)" >>"$TMPDIR/notes"
        continue
      fi
      (cd "$dir" && npm ci --ignore-scripts --no-audit --no-fund </dev/null) || status=1
      if [ -d "$dir/node_modules" ]; then
        mkdir -p "$RUN_CACHE/node_modules/$dir" &&
          cp -a "$dir/node_modules" "$RUN_CACHE/node_modules/$dir/" || status=1
      fi ;;
  esac
done <"$TMPDIR/manifests"
sed "s/^/NOTE_PREFIX/" "$TMPDIR/notes"
exit $status
""".replace("NOTE_PREFIX", NOTE_PREFIX)
# The sandbox's and deps Job's init container: the PR worktree (read-only on the PVC) into
# the pod's emptyDir, then (sandbox only) the run's node_modules from its cache.
# Each top-level entry is copied into $WORKTREE, never "src/." onto it: $WORKTREE is an
# emptyDir mount root the pod's arbitrary UID doesn't own, so `cp -a src/. dst/` fails
# setting dst's times and mode. `-exec ... +` (not `\;`) makes find exit nonzero when a cp
# fails, so `sh -e` stops instead of testing a partial copy; `sh -c` keeps it portable to
# BSD cp, which has no -t.
COPY_SCRIPT = r"""
copy_into() { find "$1" -mindepth 1 -maxdepth 1 -exec sh -c 'cp -a "$@" "$0"' "$2" {} +; }
copy_into "$WORKTREE_SRC" "$WORKTREE/"
if [ -n "${RUN_CACHE:-}" ] && [ -d "$RUN_CACHE/node_modules" ]; then
  copy_into "$RUN_CACHE/node_modules" "$WORKTREE/"
fi
"""


def _worktree(cfg: Config, run: RunRecord) -> Path:
    return cfg.cluster.worktree_dir(run.repo, run.number)


def resolve_cwd(worktree: Path, cwd: str) -> Path:
    """Absolute working dir inside worktree; ValueError if cwd escapes it (.., absolute
    paths, or symlinks pointing outside)."""
    rel = PurePosixPath(cwd)
    if rel.is_absolute() or ".." in rel.parts:
        raise ValueError(f"cwd must be relative to the worktree without '..': {cwd!r}")
    root = worktree.resolve()
    target = (root / rel).resolve()
    if not target.is_relative_to(root):
        raise ValueError(f"cwd resolves outside the worktree: {cwd!r}")
    if not target.is_dir():
        raise ValueError(f"cwd is not a directory: {cwd!r}")
    return worktree / target.relative_to(root)


def _deadline_s(cfg: Config, req: SandboxRequest) -> int:
    cap = int(cfg.limits.test_timeout.total_seconds())
    return max(1, min(req.timeout_s or cap, cap))


def _pod_spec(cfg: Config, containers: list[V1Container], volumes: list[V1Volume], **kw):
    """Pod with no Secrets, no service account token, and no service env vars."""
    return V1PodSpec(
        containers=containers,
        restart_policy="Never",
        service_account_name=cfg.cluster.agent_service_account,
        automount_service_account_token=False,
        enable_service_links=False,
        security_context=_k8s.pod_security(),
        volumes=[
            _k8s.data_volume(cfg),
            V1Volume(name="scratch", empty_dir=V1EmptyDirVolumeSource(size_limit=SCRATCH_LIMIT)),
            *volumes,
        ],
        **kw,
    )


def _job(cfg: Config, name: str, role: _k8s.Role, run: RunRecord, pod: V1PodSpec, deadline: int):
    labels = _k8s.labels(role, run.id)
    return V1Job(
        api_version="batch/v1",
        kind="Job",
        metadata=V1ObjectMeta(name=name, labels=labels),
        spec=V1JobSpec(
            backoff_limit=0,
            active_deadline_seconds=deadline,
            ttl_seconds_after_finished=int(cfg.cluster.job_ttl.total_seconds()),
            template=V1PodTemplateSpec(metadata=V1ObjectMeta(labels=labels), spec=pod),
        ),
    )


def _env(values: dict[str, str]) -> list[V1EnvVar]:
    return [V1EnvVar(name=k, value=v) for k, v in values.items()]


def _copy_container(cfg: Config, worktree: Path, run_cache: Path | None) -> V1Container:
    """Init container running COPY_SCRIPT: the PR worktree (read-only on the PVC) into the
    pod's "worktree" emptyDir, plus run_cache's node_modules (read-only) when given."""
    env = {"WORKTREE_SRC": WORKTREE_SRC, "WORKTREE": str(worktree)}
    mounts = [
        _k8s.pvc_mount(cfg, worktree, read_only=True, mount_path=WORKTREE_SRC),
        V1VolumeMount(name="worktree", mount_path=str(worktree)),
    ]
    if run_cache is not None:
        env["RUN_CACHE"] = str(run_cache)
        mounts.append(_k8s.pvc_mount(cfg, run_cache, read_only=True))
    return V1Container(
        name="copy-worktree",
        image=cfg.cluster.image,
        image_pull_policy=_k8s.pull_policy(cfg.cluster.image),
        command=["sh", "-ec", COPY_SCRIPT],
        env=_env(env),
        volume_mounts=mounts,
        resources=V1ResourceRequirements(**cfg.cluster.sandbox_resources.model_dump()),
        security_context=_k8s.container_security(read_only_root=True),
    )


def _worktree_volume(cfg: Config) -> V1Volume:
    size = cfg.cluster.sandbox_worktree_size
    return V1Volume(name="worktree", empty_dir=V1EmptyDirVolumeSource(size_limit=size))


def build_sandbox_job(cfg: Config, run: RunRecord, req: SandboxRequest, name: str) -> V1Job:
    """Fixed spec: cluster.image; an init container copies the PR worktree and the run's
    node_modules (from its cache) into a size-limited emptyDir
    (cluster.sandbox_worktree_size), so PR code never writes to the PVC; the copy and an
    emptyDir scratch are the only writable mounts and the run's cache is read-only. No
    Secrets, no env from Secrets, automountServiceAccountToken false, non-root,
    readOnlyRootFilesystem, CPU/memory limits, activeDeadlineSeconds
    min(req.timeout_s, limits.test_timeout), backoffLimit 0, labels LABEL_APP=jingles,
    LABEL_ROLE=sandbox, LABEL_RUN_ID."""
    worktree, cache = _worktree(cfg, run), _k8s.run_cache(cfg, run.id)
    env = {
        "HOME": SCRATCH,
        "TMPDIR": SCRATCH,
        "XDG_CACHE_HOME": f"{SCRATCH}/cache",
        "GOCACHE": f"{SCRATCH}/go-build",
        "GOMODCACHE": str(_k8s.go_mod_cache(cfg, run.id)),
        "GOPROXY": "off",  # no network: fail fast instead of hanging on DNS
        "GOTOOLCHAIN": "local",
    }
    container = V1Container(
        name="sandbox",
        image=cfg.cluster.image,
        image_pull_policy=_k8s.pull_policy(cfg.cluster.image),
        command=list(req.argv),
        working_dir=str(resolve_cwd(worktree, req.cwd)),
        env=_env(env),
        volume_mounts=[
            V1VolumeMount(name="worktree", mount_path=str(worktree)),
            _k8s.pvc_mount(cfg, cache, read_only=True),
            V1VolumeMount(name="scratch", mount_path=SCRATCH),
        ],
        resources=V1ResourceRequirements(**cfg.cluster.sandbox_resources.model_dump()),
        security_context=_k8s.container_security(read_only_root=True),
    )
    init = [_copy_container(cfg, worktree, cache)]
    pod = _pod_spec(cfg, [container], [_worktree_volume(cfg)], init_containers=init)
    return _job(cfg, name, "sandbox", run, pod, _deadline_s(cfg, req))


def build_deps_job(cfg: Config, run: RunRecord, name: str) -> V1Job:
    """The run's dependency pre-fetch: DEPS_SCRIPT on an emptyDir copy of the PR worktree
    (never the PVC worktree), writing only the run's own cache (_k8s.run_cache), the one
    read/write PVC mount. npm and Go config come only from this env: project .npmrc files
    are deleted and the user and global npmrc are empty files, GOWORK=off ignores a go.work,
    and checksums are always verified against sum.golang.org. Same image and lockdown as a
    sandbox (no Secrets, no service account token), label LABEL_ROLE=deps, whose
    NetworkPolicy allows only DNS and HTTPS to the registries."""
    worktree, cache = _worktree(cfg, run), _k8s.run_cache(cfg, run.id)
    # Two files, created empty by DEPS_SCRIPT: npm refuses one file loaded as both.
    npmrc = f"{SCRATCH}/npmrc"
    env = {
        "HOME": SCRATCH,
        "TMPDIR": SCRATCH,
        "XDG_CACHE_HOME": f"{SCRATCH}/cache",
        "RUN_CACHE": str(cache),
        "GOCACHE": f"{SCRATCH}/go-build",
        "GOMODCACHE": str(_k8s.go_mod_cache(cfg, run.id)),
        "GOPROXY": GO_PROXY,
        "GOSUMDB": "sum.golang.org",
        "GOFLAGS": "",
        "GONOSUMDB": "",
        "GONOPROXY": "",
        "GOPRIVATE": "",
        "GOINSECURE": "",
        "GOWORK": "off",
        "GOENV": "off",
        "GOTOOLCHAIN": "local",
        "NPM_CONFIG_USERCONFIG": f"{npmrc}-user",
        "NPM_CONFIG_GLOBALCONFIG": f"{npmrc}-global",
        "NPM_CONFIG_REGISTRY": NPM_REGISTRY,
        "NPM_CONFIG_IGNORE_SCRIPTS": "true",
        "NPM_CONFIG_CACHE": str(cache / "npm"),
        "NPM_CONFIG_UPDATE_NOTIFIER": "false",
    }
    container = V1Container(
        name="deps",
        image=cfg.cluster.image,
        image_pull_policy=_k8s.pull_policy(cfg.cluster.image),
        command=["sh", "-c", DEPS_SCRIPT],
        working_dir=str(worktree),
        env=_env(env),
        volume_mounts=[
            V1VolumeMount(name="worktree", mount_path=str(worktree)),
            _k8s.pvc_mount(cfg, cache, read_only=False),
            V1VolumeMount(name="scratch", mount_path=SCRATCH),
        ],
        resources=V1ResourceRequirements(**cfg.cluster.sandbox_resources.model_dump()),
        security_context=_k8s.container_security(read_only_root=True),
    )
    init = [_copy_container(cfg, worktree, None)]
    pod = _pod_spec(cfg, [container], [_worktree_volume(cfg)], init_containers=init)
    deadline = int(cfg.limits.test_timeout.total_seconds())
    return _job(cfg, name, "deps", run, pod, deadline)


def _wait(batch: BatchV1Api, name: str, ns: str, limit_s: float) -> _k8s.JobState:
    end = time.monotonic() + limit_s
    while True:
        state = _k8s.job_state(batch.read_namespaced_job(name, ns))
        if state != "running":
            return state
        if time.monotonic() >= end:
            return "deadline"
        time.sleep(POLL_S)


def _pod_result(core: CoreV1Api, name: str, ns: str, container: str) -> tuple[int | None, str]:
    """(container exit code, at most MAX_OUTPUT_BYTES of its log's tail) of the Job's pod,
    or of its first failed init container."""
    pods = core.list_namespaced_pod(ns, label_selector=f"job-name={name}").items
    if not pods:
        return None, ""
    pod = pods[-1]
    code = None
    for status in (pod.status and pod.status.container_statuses) or ():
        if status.state and status.state.terminated:
            code = status.state.terminated.exit_code
    # A failed init container (the worktree copy) means the main one never ran: report it.
    for status in (pod.status and pod.status.init_container_statuses) or ():
        term = status.state and status.state.terminated
        if term and term.exit_code != 0:
            code, container = term.exit_code, status.name
            break
    try:
        # Bounded server-side, so a chatty test can't exhaust the controller's memory.
        log_text = core.read_namespaced_pod_log(
            pod.metadata.name,
            ns,
            container=container,
            tail_lines=MAX_OUTPUT_LINES,
            limit_bytes=MAX_OUTPUT_BYTES,
        )
    except ApiException as e:
        log_text = f"[sandbox log unavailable: {e.reason}]"
    tail = (log_text or "").encode()[-MAX_OUTPUT_BYTES:]
    return code, tail.decode(errors="replace")


def _run_job(
    cfg: Config, batch: BatchV1Api, core: CoreV1Api, job: V1Job, container: str
) -> tuple[_k8s.JobState, int | None, str]:
    """Create the Job, wait for it, read its pod's result, delete the Job; blocks."""
    ns, name = cfg.namespace, job.metadata.name
    batch.create_namespaced_job(ns, job)
    try:
        state = _wait(batch, name, ns, job.spec.active_deadline_seconds + WAIT_GRACE_S)
        code, output = _pod_result(core, name, ns, container)
    finally:
        try:
            batch.delete_namespaced_job(name, ns, propagation_policy="Background")
        except ApiException as e:
            log.warning("deleting Job %s failed: %s", name, e)
    return state, code, output


def run_sandbox(
    cfg: Config, batch: BatchV1Api, core: CoreV1Api, run: RunRecord, req: SandboxRequest
) -> SandboxResponse:
    """Run one sandbox Job and return its exit code and output; blocks."""
    name = f"jingles-sandbox-{run.id}-{secrets.token_hex(4)}"
    job = build_sandbox_job(cfg, run, req, name)
    state, code, output = _run_job(cfg, batch, core, job, "sandbox")
    if state == "deadline":
        return SandboxResponse(exit_code=TIMEOUT_EXIT, output=output, timed_out=True)
    if code is None:
        code = 0 if state == "succeeded" else 1
    return SandboxResponse(exit_code=code, output=output)


def run_deps(cfg: Config, batch: BatchV1Api, core: CoreV1Api, run: RunRecord) -> str | None:
    """Run the run's deps Job; None on success, else a one-line note for the agent."""
    job = build_deps_job(cfg, run, f"jingles-deps-{run.id}-{secrets.token_hex(4)}")
    _k8s.go_mod_cache(cfg, run.id).mkdir(parents=True, exist_ok=True)
    try:
        state, code, output = _run_job(cfg, batch, core, job, "deps")
    except ApiException as e:
        log.error("deps Job for run %s failed: %s", run.id, e)
        return f"dependency download could not start ({e.reason})"
    lines = output.splitlines()
    notes = [ln.removeprefix(NOTE_PREFIX) for ln in lines if ln.startswith(NOTE_PREFIX)]
    if not (state == "succeeded" and code in (0, None)):
        tail = output[-2000:]
        log.warning("deps Job for run %s ended %s (exit %s): %s", run.id, state, code, tail)
        why = f"failed (exit {code})" if code else "timed out" if state == "deadline" else "failed"
        notes.append(f"dependency download {why}; offline builds may fail")
    return "; ".join(notes) or None


class _ExecBody(BaseModel):
    argv: list[str] = Field(min_length=1)
    cwd: str = "."
    timeout_s: int | None = Field(None, ge=1)


def _authorize(db_path: Path, authorization: str | None) -> RunRecord:
    scheme, _, token = (authorization or "").partition(" ")
    if scheme.lower() != "bearer" or not token:
        raise HTTPException(401, "missing bearer token")
    conn = db.connect(db_path)
    try:
        run = db.get_run_by_token(conn, token)
    finally:
        conn.close()
    if run is None or run.status != RunStatus.RUNNING:
        raise HTTPException(401, "token does not match a running run")
    return run


def create_app(cfg: Config, db_path: Path, batch: BatchV1Api, core: CoreV1Api) -> FastAPI:
    app = FastAPI(title="jingles sandbox API", docs_url=None, redoc_url=None, openapi_url=None)
    slots = threading.BoundedSemaphore(cfg.limits.sandbox_jobs)
    deps_notes: dict[int, str | None] = {}  # run id -> run_deps result, once per run
    deps_locks: dict[int, threading.Lock] = {}
    guard = threading.Lock()

    def ensure_deps(run: RunRecord) -> str | None:
        with guard:
            lock = deps_locks.setdefault(run.id, threading.Lock())
        with lock:  # a run's concurrent sandboxes wait for its one deps Job
            if run.id not in deps_notes:
                with slots:
                    deps_notes[run.id] = run_deps(cfg, batch, core, run)
            return deps_notes[run.id]

    # Sync handler: FastAPI runs it in a worker thread, so blocking on the Job is fine.
    @app.post("/v1/exec")
    def exec_(body: _ExecBody, authorization: str | None = Header(None)) -> dict:
        run = _authorize(db_path, authorization)
        try:
            resolve_cwd(_worktree(cfg, run), body.cwd)
        except ValueError as e:
            raise HTTPException(400, str(e)) from e
        req = SandboxRequest(argv=tuple(body.argv), cwd=body.cwd, timeout_s=body.timeout_s)
        note = ensure_deps(run)
        with slots:
            try:
                resp = run_sandbox(cfg, batch, core, run, req)
            except ApiException as e:
                log.error("sandbox Job for run %s failed: %s", run.id, e)
                raise HTTPException(502, f"sandbox Job failed: {e.reason}") from e
        if note:
            resp = replace(resp, output=f"[jingles: {note}]\n{resp.output}")
        return asdict(resp)

    return app
