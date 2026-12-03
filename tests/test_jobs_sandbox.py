"""Tests for jingles.jobs.sandbox_api and sandbox_run with fake Kubernetes APIs."""

import json
import os
import subprocess
import sys
from dataclasses import dataclass, field
from pathlib import Path

import httpx
import pytest
from fastapi.testclient import TestClient
from kubernetes.client import (
    V1ContainerState,
    V1ContainerStateTerminated,
    V1ContainerStatus,
    V1Job,
    V1JobCondition,
    V1JobStatus,
    V1ObjectMeta,
    V1Pod,
    V1PodList,
    V1PodStatus,
)

from conftest import NOW, REPO
from jingles import db
from jingles.config import Config
from jingles.db import RunRecord
from jingles.jobs import npm_lock, sandbox_api, sandbox_run
from jingles.types import LABEL_ROLE, RunKind, RunRequest, RunResult, SandboxRequest, Trigger
from test_jobs_launcher import FakeBatch

REGISTRY_TGZ = "https://registry.npmjs.org/x/-/x-1.0.0.tgz"
GOOD_LOCK = {"packages": {"node_modules/x": {"resolved": REGISTRY_TGZ}}}


@dataclass
class SandboxBatch(FakeBatch):
    """Sandbox Jobs finish as soon as they are created, with a scripted outcome."""

    condition: tuple[str, str | None] = ("Complete", None)

    def create_namespaced_job(self, namespace: str, body: V1Job) -> V1Job:
        super().create_namespaced_job(namespace, body)
        kind, reason = self.condition
        cond = V1JobCondition(type=kind, status="True", reason=reason)
        body.status = V1JobStatus(conditions=[cond])
        return body


@dataclass
class FakeCore:
    exit_code: int = 0
    log: str = "ok\n"
    pods: list[str] = field(default_factory=list)
    log_args: list[dict] = field(default_factory=list)
    deps_exit_code: int = 0
    deps_log: str = "deps log\n"

    def list_namespaced_pod(self, namespace: str, label_selector: str) -> V1PodList:
        name = label_selector.removeprefix("job-name=") + "-pod"
        self.pods.append(name)
        code = self.deps_exit_code if name.startswith("jingles-deps-") else self.exit_code
        term = V1ContainerState(terminated=V1ContainerStateTerminated(exit_code=code))
        status = V1ContainerStatus(
            name="sandbox", state=term, image="i", image_id="", ready=False, restart_count=0
        )
        pod = V1Pod(
            metadata=V1ObjectMeta(name=name), status=V1PodStatus(container_statuses=[status])
        )
        return V1PodList(items=[pod])

    def read_namespaced_pod_log(self, name: str, namespace: str, **kwargs) -> str:
        self.log_args.append(kwargs)
        return self.deps_log if kwargs["container"] == "deps" else self.log


@pytest.fixture
def run(cfg: Config, conn) -> RunRecord:
    req = RunRequest(REPO, 7, RunKind.REVIEWER, Trigger.MANUAL, "a" * 40, "manual")
    run_id = db.create_run(conn, req, "m", NOW)
    db.mark_run_started(conn, run_id, "jingles-review-x", NOW)
    wt = cfg.cluster.worktree_dir(REPO, 7)
    (wt / ".git").mkdir(parents=True)
    (wt / "pkg").mkdir()
    return db.get_run(conn, run_id)


@pytest.fixture
def batch() -> SandboxBatch:
    return SandboxBatch()


@pytest.fixture
def core() -> FakeCore:
    return FakeCore()


@pytest.fixture
def client(cfg: Config, db_path: Path, batch: SandboxBatch, core: FakeCore) -> TestClient:
    return TestClient(sandbox_api.create_app(cfg, db_path, batch, core))


def _exec(client: TestClient, token: str, **body) -> httpx.Response:
    return client.post("/v1/exec", json=body, headers={"Authorization": f"Bearer {token}"})


# --- job spec ----------------------------------------------------------------------


def test_sandbox_job_spec_is_locked_down(cfg: Config, run: RunRecord) -> None:
    req = SandboxRequest(argv=("go", "test", "./..."), cwd="pkg", timeout_s=99999)
    job = sandbox_api.build_sandbox_job(cfg, run, req, "sb")
    pod = job.spec.template.spec
    (c,) = pod.containers
    wt = str(cfg.cluster.worktree_dir(REPO, 7))
    assert job.metadata.labels[LABEL_ROLE] == "sandbox"
    assert job.spec.active_deadline_seconds == 900  # capped at limits.test_timeout
    assert pod.automount_service_account_token is False
    assert pod.security_context.run_as_non_root is True
    for container in [c, *pod.init_containers]:
        assert container.security_context.read_only_root_filesystem is True
        assert not container.env_from and all(e.value_from is None for e in container.env or ())
    assert c.resources.limits["cpu"] and c.resources.limits["memory"]
    assert c.command == ["go", "test", "./..."]
    assert c.working_dir == f"{wt}/pkg"
    assert all(v.secret is None for v in pod.volumes)
    writable = {m.mount_path for m in c.volume_mounts if not m.read_only}
    assert writable == {wt, "/tmp"}
    # Nothing from the PVC is writable: the worktree is an emptyDir copy.
    assert all(m.read_only for m in c.volume_mounts if m.name == "data")
    assert {m.sub_path for m in c.volume_mounts if m.name == "data"} == {f"cache/runs/{run.id}"}
    env = {e.name: e.value for e in c.env}
    assert env["GOMODCACHE"] == str(cfg.cluster.data_dir / f"cache/runs/{run.id}/go")
    volumes = {v.name: v for v in pod.volumes}
    assert volumes["worktree"].empty_dir.size_limit == cfg.cluster.sandbox_worktree_size
    assert {m.name for m in c.volume_mounts if m.mount_path == wt} == {"worktree"}


def test_sandbox_copies_worktree_and_node_modules_read_only(cfg: Config, run: RunRecord) -> None:
    job = sandbox_api.build_sandbox_job(cfg, run, SandboxRequest(argv=("ls",)), "sb")
    (copy,) = job.spec.template.spec.init_containers
    wt = str(cfg.cluster.worktree_dir(REPO, 7))
    mounts = {m.mount_path: m for m in copy.volume_mounts}
    src = mounts[sandbox_api.WORKTREE_SRC]
    assert (src.name, src.sub_path, src.read_only) == ("data", f"worktrees/{REPO}/7", True)
    assert mounts[wt].name == "worktree" and not mounts[wt].read_only
    cache = mounts[str(cfg.cluster.data_dir / f"cache/runs/{run.id}")]
    assert cache.read_only and cache.sub_path == f"cache/runs/{run.id}"
    assert copy.command == ["sh", "-ec", sandbox_api.COPY_SCRIPT]
    env = {e.name: e.value for e in copy.env}
    assert env["WORKTREE"] == wt and env["RUN_CACHE"] == cache.mount_path


def test_deps_job_spec(cfg: Config, run: RunRecord) -> None:
    job = sandbox_api.build_deps_job(cfg, run, "deps")
    pod = job.spec.template.spec
    (c,) = pod.containers
    (copy,) = pod.init_containers
    wt = str(cfg.cluster.worktree_dir(REPO, 7))
    assert job.metadata.labels[LABEL_ROLE] == "deps"
    assert pod.automount_service_account_token is False and pod.enable_service_links is False
    assert c.image == cfg.cluster.image and c.command[:2] == ["sh", "-c"]
    assert "npm ci --ignore-scripts" in c.command[2] and "go mod download" in c.command[2]
    assert "-name .npmrc -exec rm -rf" in c.command[2]
    assert not c.env_from and all(e.value_from is None for e in c.env)
    assert all(v.secret is None and v.projected is None for v in pod.volumes)
    # Runs on an emptyDir copy; the run's cache is the only PVC mount, and the only
    # writable one.
    volumes = {v.name: v for v in pod.volumes}
    assert volumes["worktree"].empty_dir.size_limit == cfg.cluster.sandbox_worktree_size
    assert c.working_dir == wt
    assert {m.name for m in c.volume_mounts if m.mount_path == wt} == {"worktree"}
    pvc = {m.sub_path: m.read_only for m in c.volume_mounts if m.name == "data"}
    assert pvc == {f"cache/runs/{run.id}": False}
    copy_pvc = {m.sub_path: m.read_only for m in copy.volume_mounts if m.name == "data"}
    assert copy_pvc == {f"worktrees/{REPO}/7": True}
    assert "RUN_CACHE" not in {e.name for e in copy.env}  # no node_modules copied in
    env = {e.name: e.value for e in c.env}
    cache = str(cfg.cluster.data_dir / f"cache/runs/{run.id}")
    assert env["GOMODCACHE"] == f"{cache}/go" and env["NPM_CONFIG_CACHE"] == f"{cache}/npm"
    assert env["GOPROXY"] == "https://proxy.golang.org" and env["GOTOOLCHAIN"] == "local"
    assert env["GOSUMDB"] == "sum.golang.org" and env["GOWORK"] == "off"
    assert env["GOFLAGS"] == env["GONOSUMDB"] == env["GOPRIVATE"] == ""
    assert "GONOSUMCHECK" not in env
    # npm 10 exits "double-loading config" if one file is both the user and global config.
    assert env["NPM_CONFIG_USERCONFIG"] == "/tmp/npmrc-user"
    assert env["NPM_CONFIG_GLOBALCONFIG"] == "/tmp/npmrc-global"
    assert env["NPM_CONFIG_REGISTRY"] == "https://registry.npmjs.org/"


def _sh(script: str, cwd: Path, env: dict[str, str]) -> subprocess.CompletedProcess:
    return subprocess.run(
        ["sh", "-c", script], cwd=cwd, env={**os.environ, **env}, capture_output=True, text=True
    )


def test_deps_script_refuses_lockfiles_with_non_registry_sources(tmp_path: Path) -> None:
    """DEPS_SCRIPT for real, with stub go/npm on PATH: .npmrc files go, a bad lockfile
    skips npm with a note, a good one runs npm ci and lands node_modules in the cache."""
    bin_, work, cache, tmp = (tmp_path / d for d in ("bin", "work", "cache", "tmp"))
    for d in (bin_, work / "ok", work / "bad", cache, tmp):
        d.mkdir(parents=True)
    log = tmp_path / "calls"
    for tool in ("go", "npm"):
        stub = bin_ / tool
        stub.write_text(f'#!/bin/sh\necho "{tool} $* in $PWD" >>{log}\nmkdir -p node_modules/x\n')
        stub.chmod(0o755)
    bad = {"packages": {"node_modules/y": {"resolved": "git+ssh://git@github.com/a/y.git"}}}
    (work / "nolock").mkdir()
    for d in ("ok", "bad", "nolock"):
        (work / d / "package.json").write_text("{}")
    (work / "ok" / "package-lock.json").write_text(json.dumps(GOOD_LOCK))
    (work / "bad" / "package-lock.json").write_text(json.dumps(bad))
    (work / "ok" / ".npmrc").write_text("registry=https://evil.example/\n")
    (work / ".npmrc").write_text("x=1\n")
    path = f"{bin_}:{Path(sys.executable).parent}:{os.environ['PATH']}"
    env = {"PATH": path, "TMPDIR": str(tmp), "RUN_CACHE": str(cache)}
    out = _sh(sandbox_api.DEPS_SCRIPT.replace("python3", sys.executable), work, env)
    assert out.returncode == 0, out.stderr
    assert not list(work.rglob(".npmrc"))
    calls = log.read_text()
    assert "npm ci --ignore-scripts" in calls and "/ok" in calls
    assert "/bad" not in calls and "/nolock" not in calls
    assert (cache / "node_modules" / "ok" / "node_modules" / "x").is_dir()
    notes = sorted(ln for ln in out.stdout.splitlines() if ln.startswith(sandbox_api.NOTE_PREFIX))
    assert len(notes) == 2
    assert "skipped npm ci in ./bad (package-lock.json: " in notes[0] and "git+ssh" in notes[0]
    assert "skipped npm ci in ./nolock (no lockfile)" in notes[1]


@pytest.mark.parametrize("dep", ["file:../evil", "git+https://github.com/a/x", "link:../x"])
def test_npm_lock_refuses_a_bad_shrinkwrap_beside_a_clean_package_lock(
    tmp_path: Path, dep: str
) -> None:
    """npm ci prefers npm-shrinkwrap.json, so a clean package-lock.json doesn't vouch for it."""
    (tmp_path / "package.json").write_text("{}")
    (tmp_path / "package-lock.json").write_text(json.dumps(GOOD_LOCK))
    shrinkwrap = {"packages": {"node_modules/x": {"resolved": dep}}}
    (tmp_path / "npm-shrinkwrap.json").write_text(json.dumps(shrinkwrap))
    why = npm_lock.dir_problem(tmp_path)
    assert why is not None and why.startswith("npm-shrinkwrap.json: ")
    out = subprocess.run(
        [sys.executable, "-I", "-m", "jingles.jobs.npm_lock", str(tmp_path)],
        capture_output=True,
        text=True,
    )
    assert out.returncode == 1 and "npm-shrinkwrap.json" in out.stdout


@pytest.mark.parametrize(
    ("files", "refused"),
    [
        ({}, True),  # package.json without a lockfile
        ({"package-lock.json": GOOD_LOCK}, False),
        ({"npm-shrinkwrap.json": GOOD_LOCK}, False),
        ({"npm-shrinkwrap.json": GOOD_LOCK, "package-lock.json": GOOD_LOCK}, False),
        ({"npm-shrinkwrap.json": GOOD_LOCK, "package-lock.json": "not json"}, True),
        ({"package-lock.json": {"dependencies": {"x": {"version": "file:x"}}}}, True),
    ],
)
def test_npm_lock_dir_problem(tmp_path: Path, files: dict, refused: bool) -> None:
    (tmp_path / "package.json").write_text("{}")
    for name, content in files.items():
        (tmp_path / name).write_text(content if isinstance(content, str) else json.dumps(content))
    assert (npm_lock.dir_problem(tmp_path) is not None) == refused


def test_npm_lock_refuses_a_dangling_lockfile_symlink(tmp_path: Path) -> None:
    (tmp_path / "package-lock.json").write_text(json.dumps(GOOD_LOCK))
    (tmp_path / "npm-shrinkwrap.json").symlink_to(tmp_path / "missing")
    assert npm_lock.dir_problem(tmp_path) is not None


def test_copy_script_merges_node_modules_from_the_run_cache(tmp_path: Path) -> None:
    src, dst, cache = tmp_path / "src", tmp_path / "dst", tmp_path / "cache"
    (src / "web").mkdir(parents=True)
    (src / "web" / "package.json").touch()
    (cache / "node_modules" / "web" / "node_modules" / "x").mkdir(parents=True)
    dst.mkdir()
    env = {"WORKTREE_SRC": str(src), "WORKTREE": str(dst), "RUN_CACHE": str(cache)}
    assert _sh(sandbox_api.COPY_SCRIPT, tmp_path, env).returncode == 0
    assert (dst / "web" / "package.json").exists() and (dst / "web/node_modules/x").is_dir()


@pytest.mark.skipif(os.geteuid() == 0, reason="root reads unreadable files")
def test_copy_script_fails_when_an_entry_cannot_be_copied(tmp_path: Path) -> None:
    """A partial copy must stop the init container, not run tests on half a tree."""
    src, dst = tmp_path / "src", tmp_path / "dst"
    (src / "a").mkdir(parents=True)
    secret = src / "b"
    secret.write_text("x")
    secret.chmod(0)
    dst.mkdir()
    env = {"WORKTREE_SRC": str(src), "WORKTREE": str(dst)}
    # sh -ec, as the init container runs it (asserted in
    # test_sandbox_copies_worktree_and_node_modules_read_only).
    try:
        proc = subprocess.run(
            ["sh", "-ec", sandbox_api.COPY_SCRIPT], env={**os.environ, **env}, capture_output=True
        )
    finally:
        secret.chmod(0o600)
    assert proc.returncode != 0


def test_copy_script_leaves_the_destination_root_alone(tmp_path: Path) -> None:
    """The emptyDir root isn't the pod UID's, so copying src/. onto it fails on the cluster;
    here the sign is that the root keeps its own mtime instead of taking src's."""
    src, dst = tmp_path / "src", tmp_path / "dst"
    (src / "a").mkdir(parents=True)
    (src / ".hidden").write_text("x")
    dst.mkdir()
    os.utime(src, (0, 0))
    before = dst.stat().st_mtime
    env = {"WORKTREE_SRC": str(src), "WORKTREE": str(dst)}
    assert _sh(sandbox_api.COPY_SCRIPT, tmp_path, env).returncode == 0
    assert (dst / "a").is_dir() and (dst / ".hidden").read_text() == "x"
    assert dst.stat().st_mtime != 0 and dst.stat().st_mtime >= before - 1


@pytest.mark.parametrize(
    ("lock", "refused"),
    [
        ({"packages": {"": {"name": "a"}, "node_modules/x": {"resolved": REGISTRY_TGZ}}}, False),
        ({"dependencies": {"x": {"version": "npm:y@1.0.0", "resolved": REGISTRY_TGZ}}}, False),
        ({"packages": {"node_modules/x": {"resolved": "git+https://github.com/a/x"}}}, True),
        ({"packages": {"node_modules/x": {"resolved": "file:../x"}}}, True),
        ({"packages": {"node_modules/x": {"resolved": "link:../x"}}}, True),
        ({"packages": {"node_modules/x": {"resolved": "packages/x", "link": True}}}, True),
        ({"packages": {"node_modules/x": {"resolved": "https://evil.example/x.tgz"}}}, True),
        ({"packages": {"node_modules/x": {"resolved": "https://registry.npmjs.org.evil/x"}}}, True),
        ({"dependencies": {"a": {"dependencies": {"x": {"version": "file:../x"}}}}}, True),
        ({"dependencies": {"x": {"version": "github:a/x"}}}, True),
        ([], True),
    ],
)
def test_npm_lock_problem(lock, refused: bool) -> None:
    assert (npm_lock.problem(lock) is not None) == refused


def test_run_deps_passes_notes_on(cfg: Config, run: RunRecord, batch, core) -> None:
    core.log = ""
    core.deps_log = f"npm noise\n{sandbox_api.NOTE_PREFIX}skipped npm ci in ./web (x)\n"
    assert sandbox_api.run_deps(cfg, batch, core, run) == "skipped npm ci in ./web (x)"
    assert (cfg.cluster.data_dir / f"cache/runs/{run.id}/go").is_dir()


@pytest.mark.parametrize(
    ("image", "policy"),
    [
        ("ghcr.io/jgchn/jingles:main", "Always"),
        ("ghcr.io/jgchn/jingles:latest", "Always"),
        ("ghcr.io/jgchn/jingles:abc1234", "Always"),
        ("ghcr.io/jgchn/jingles:" + "a" * 40, "IfNotPresent"),
        ("registry:5000/jingles@sha256:" + "b" * 64, "IfNotPresent"),
    ],
)
def test_pull_policy_trusts_only_immutable_images(
    cfg: Config, run: RunRecord, image: str, policy: str
) -> None:
    cfg = cfg.model_copy(update={"cluster": cfg.cluster.model_copy(update={"image": image})})
    for job in (
        sandbox_api.build_deps_job(cfg, run, "d"),
        sandbox_api.build_sandbox_job(cfg, run, SandboxRequest(argv=("ls",)), "s"),
    ):
        pod = job.spec.template.spec
        assert {c.image_pull_policy for c in [*pod.containers, *pod.init_containers]} == {policy}


# --- cwd validation ----------------------------------------------------------------


@pytest.mark.parametrize("cwd", ["..", "pkg/../..", "/etc", "missing", "out"])
def test_resolve_cwd_rejects_escapes(cfg: Config, run: RunRecord, tmp_path: Path, cwd) -> None:
    wt = cfg.cluster.worktree_dir(REPO, 7)
    os.symlink(tmp_path, wt / "out")
    with pytest.raises(ValueError):
        sandbox_api.resolve_cwd(wt, cwd)


def test_resolve_cwd_allows_inside(cfg: Config, run: RunRecord) -> None:
    wt = cfg.cluster.worktree_dir(REPO, 7)
    os.symlink(wt / "pkg", wt / "inner")
    assert sandbox_api.resolve_cwd(wt, ".") == wt
    assert sandbox_api.resolve_cwd(wt, "inner") == wt / "pkg"


# --- API ---------------------------------------------------------------------------


def test_exec_runs_job_and_returns_output(client, run, batch, core) -> None:
    core.exit_code, core.log = 3, "FAIL x\n"
    resp = _exec(client, run.run_token, argv=["make", "test"], cwd="pkg")
    assert resp.status_code == 200
    assert resp.json() == {"exit_code": 3, "output": "FAIL x\n", "timed_out": False}
    assert [n.split("-")[1] for n in batch.deleted] == ["deps", "sandbox"]
    assert not batch.jobs  # cleaned up
    assert core.log_args[-1]["limit_bytes"] == sandbox_api.MAX_OUTPUT_BYTES


def test_deps_job_runs_once_per_run(client, run, batch) -> None:
    for _ in range(2):
        assert _exec(client, run.run_token, argv=["make", "test"]).status_code == 200
    roles = [n.split("-")[1] for n in batch.deleted]
    assert roles == ["deps", "sandbox", "sandbox"]


def test_deps_failure_is_reported_and_sandbox_still_runs(client, run, core) -> None:
    core.deps_exit_code = 1
    body = _exec(client, run.run_token, argv=["make", "test"]).json()
    assert body["output"].startswith("[jingles: dependency download failed (exit 1);")
    assert body["output"].endswith("ok\n") and body["exit_code"] == 0


def test_exec_timeout(client, run, batch) -> None:
    batch.condition = ("Failed", "DeadlineExceeded")
    body = _exec(client, run.run_token, argv=["sleep", "1000"]).json()
    assert body["exit_code"] == 124 and body["timed_out"] is True


def test_exec_truncates_output(client, run, core) -> None:
    core.log = "x" * (sandbox_api.MAX_OUTPUT_BYTES + 10)
    body = _exec(client, run.run_token, argv=["yes"]).json()
    assert len(body["output"]) == sandbox_api.MAX_OUTPUT_BYTES


def test_exec_rejects_bad_token_and_finished_runs(client, run, conn, batch) -> None:
    assert _exec(client, "nope", argv=["ls"]).status_code == 401
    assert client.post("/v1/exec", json={"argv": ["ls"]}).status_code == 401
    db.finish_run(conn, RunResult(run_id=run.id, ok=True), NOW)
    assert _exec(client, run.run_token, argv=["ls"]).status_code == 401
    assert not batch.jobs and not batch.deleted


def test_exec_rejects_cwd_escape(client, run, batch) -> None:
    assert _exec(client, run.run_token, argv=["ls"], cwd="../..").status_code == 400
    assert _exec(client, run.run_token, argv=[], cwd=".").status_code == 422
    assert not batch.deleted


# --- sandbox-run client --------------------------------------------------------------


@pytest.fixture
def agent_env(cfg: Config, run: RunRecord, client: TestClient, monkeypatch, tmp_path: Path):
    """sandbox-run inside the worktree, talking to the real app through TestClient."""
    wt = cfg.cluster.worktree_dir(REPO, 7)
    token = tmp_path / "shm" / "run"
    token.parent.mkdir()
    token.write_text(run.run_token)
    monkeypatch.setenv("JINGLES_WORKTREE", str(wt))
    monkeypatch.setenv("JINGLES_SANDBOX_URL", "http://testserver")
    monkeypatch.setenv("JINGLES_RUN_TOKEN_FILE", str(token))
    monkeypatch.setenv("JINGLES_RUN_TOKEN", "from-env-never-used")
    monkeypatch.chdir(wt / "pkg")
    monkeypatch.setattr(sandbox_run.httpx, "post", client.post)
    return wt


def test_sandbox_run_end_to_end(agent_env: Path, core: FakeCore, batch, capsys) -> None:
    core.exit_code, core.log = 2, "boom\n"
    assert sandbox_run.main(["--timeout", "30", "--", "go", "test"]) == 2
    assert capsys.readouterr().out == "boom\n"
    assert core.pods  # a pod was inspected


def test_sandbox_run_http_error_exits_125(agent_env: Path, monkeypatch, capsys) -> None:
    Path(os.environ["JINGLES_RUN_TOKEN_FILE"]).write_text("wrong")
    assert sandbox_run.main(["ls"]) == sandbox_run.ERROR_EXIT
    assert "401" in capsys.readouterr().err


@pytest.mark.parametrize("token_file", [None, "missing", ""])
def test_sandbox_run_needs_the_token_file(
    agent_env: Path, batch, monkeypatch, tmp_path: Path, capsys, token_file
) -> None:
    """The token comes only from $JINGLES_RUN_TOKEN_FILE; $JINGLES_RUN_TOKEN is ignored."""
    if token_file is None:
        monkeypatch.delenv("JINGLES_RUN_TOKEN_FILE")
    else:
        (tmp_path / "empty").touch()
        monkeypatch.setenv("JINGLES_RUN_TOKEN_FILE", str(tmp_path / (token_file or "empty")))
    assert sandbox_run.main(["ls"]) == sandbox_run.NO_TOKEN_EXIT == 2
    assert "JINGLES_RUN_TOKEN_FILE" in capsys.readouterr().err and not batch.deleted


def test_sandbox_run_outside_worktree(agent_env: Path, tmp_path: Path, monkeypatch) -> None:
    monkeypatch.chdir(tmp_path)
    assert sandbox_run.main(["ls"]) == sandbox_run.ERROR_EXIT


def test_request_exec_transport_error() -> None:
    def boom(request: httpx.Request) -> httpx.Response:
        raise httpx.ConnectError("refused")

    transport = httpx.MockTransport(boom)
    with httpx.Client(transport=transport) as c, pytest.MonkeyPatch.context() as mp:
        mp.setattr(sandbox_run.httpx, "post", c.post)
        with pytest.raises(RuntimeError, match="refused"):
            sandbox_run.request_exec("http://x", "t", SandboxRequest(argv=("ls",)), 1)
