"""Tests for jingles.jobs.launcher with an in-memory Kubernetes batch API."""

import json
import shutil
import threading
from dataclasses import dataclass, field, replace
from datetime import timedelta
from pathlib import Path

import pytest
from kubernetes.client import ApiClient, V1Job, V1JobCondition, V1JobList, V1JobStatus
from kubernetes.client.exceptions import ApiException

from conftest import CONFIG_SHA, NOW, REPO, FakeGitHub, install_agent_config, make_pr
from jingles import db, fixing, reviewing
from jingles.config import Config
from jingles.github import GitHubError
from jingles.jobs import (
    CI_LOGS_DIR,
    FIX_FILE,
    RESULT_FILE,
    REVIEW_CONTEXT_FILE,
    REVIEW_FILE,
    _k8s,
)
from jingles.jobs.launcher import JobLauncher, build_agent_job, job_name
from jingles.types import (
    LABEL_ROLE,
    LABEL_RUN_ID,
    AlertKind,
    DraftStatus,
    FixPayload,
    FixReply,
    Outcome,
    ReviewPayload,
    ReviewThread,
    RunKind,
    RunRequest,
    RunResult,
    RunStatus,
    Trigger,
)


@dataclass
class FakeBatch:
    """The BatchV1Api calls the launcher and sandbox API make, backed by a dict."""

    jobs: dict[str, V1Job] = field(default_factory=dict)
    deleted: list[str] = field(default_factory=list)
    fail_create: int | None = None  # HTTP status to raise from create

    def create_namespaced_job(self, namespace: str, body: V1Job) -> V1Job:
        if self.fail_create:
            raise ApiException(status=self.fail_create)
        if body.metadata.name in self.jobs:
            raise ApiException(status=409)
        body.status = V1JobStatus()
        self.jobs[body.metadata.name] = body
        return body

    def read_namespaced_job(self, name: str, namespace: str) -> V1Job:
        if name not in self.jobs:
            raise ApiException(status=404)
        return self.jobs[name]

    def list_namespaced_job(self, namespace: str, label_selector: str) -> V1JobList:
        want = dict(kv.split("=") for kv in label_selector.split(","))
        items = [j for j in self.jobs.values() if want.items() <= j.metadata.labels.items()]
        return V1JobList(items=items)

    def delete_namespaced_job(self, name: str, namespace: str, **_: object) -> None:
        self.deleted.append(name)
        self.jobs.pop(name, None)

    def finish(self, name: str, kind: str = "Complete", reason: str | None = None) -> None:
        cond = V1JobCondition(type=kind, status="True", reason=reason)
        self.jobs[name].status = V1JobStatus(conditions=[cond])


SHA = "abcdef1234" * 4


def _req(
    number: int = 1234, kind: RunKind = RunKind.REVIEWER, posting: str = "manual"
) -> RunRequest:
    return RunRequest(REPO, number, kind, Trigger.REVIEW_REQUESTED, SHA, posting)


@pytest.fixture(autouse=True)
def agent_config(cfg: Config) -> Path:
    return install_agent_config(cfg)


@pytest.fixture
def batch() -> FakeBatch:
    return FakeBatch()


@pytest.fixture
def finished() -> list[tuple[int, RunResult]]:
    return []


@pytest.fixture
def launcher(cfg: Config, db_path: Path, batch: FakeBatch, alert, finished) -> JobLauncher:
    jl = JobLauncher(
        cfg,
        db_path,
        batch,
        None,
        on_finished=lambda r, res: finished.append((r.id, res)),
        alert=alert,
    )
    jl.clock = lambda: NOW
    return jl


def _write_result(cfg: Config, result: RunResult, review: dict | None = None) -> None:
    run_dir = cfg.cluster.run_dir(result.run_id)
    run_dir.mkdir(parents=True, exist_ok=True)
    (run_dir / RESULT_FILE).write_text(json.dumps(result.to_dict()))
    if review is not None:
        (run_dir / REVIEW_FILE).write_text(json.dumps(review))


def _finish_with_review(launcher: JobLauncher, batch: FakeBatch, cfg: Config, conn, review):
    """Start the queued run, finish it with VERDICT CONTINUE and review.json; return its id."""
    [run_id] = launcher.start_ready()
    result = RunResult(run_id, True, Outcome.CONTINUE, "VERDICT: CONTINUE", cost_usd=1.0)
    _write_result(cfg, result, review)
    batch.finish(db.get_run(conn, run_id).job_name)
    assert launcher.collect_finished() == [run_id]
    return run_id


# --- job_name and spec -------------------------------------------------------------


def test_job_name_format() -> None:
    assert job_name(RunKind.REVIEWER, REPO, 1234, "AB12CD3999", 17) == (
        "jingles-review-inference-sim-1234-ab12cd3-17"
    )
    assert job_name(RunKind.FIXER, "o/x", 1, "abc", 2) == "jingles-fix-x-1-abc-2"


def test_job_name_truncates_and_sanitizes() -> None:
    name = job_name(RunKind.REVIEWER, "org/My_Very.Long" + "-repo" * 20, 98765, "f" * 40, 123456)
    assert len(name) <= 63
    assert name.endswith("-98765-fffffff-123456")
    assert all(c.isalnum() and c.islower() or c.isdigit() or c == "-" for c in name)
    assert "--" not in name and not name.endswith("-")


def test_build_agent_job_spec(cfg: Config, conn) -> None:
    run = db.get_run(conn, db.create_run(conn, _req(), "opus-internal", NOW, CONFIG_SHA))
    job = build_agent_job(cfg, run)
    spec, pod = job.spec, job.spec.template.spec
    assert spec.active_deadline_seconds == 3600
    assert spec.ttl_seconds_after_finished == 3600
    assert spec.backoff_limit == 0
    assert pod.automount_service_account_token is False
    assert pod.service_account_name == "jingles-agent"
    assert job.metadata.labels[LABEL_ROLE] == "agent"
    assert job.metadata.labels[LABEL_RUN_ID] == str(run.id)
    assert pod.volumes[0].persistent_volume_claim.claim_name == "jingles-data"
    env = {e.name: e for e in pod.containers[0].env}
    assert env["JINGLES_MODEL"].value == "opus-internal"
    assert env["JINGLES_RUN_TOKEN"].value == run.run_token
    assert env["JINGLES_HEAD_SHA"].value == run.head_sha
    assert env["JINGLES_AGENT_CONFIG"].value == str(cfg.cluster.claude_config_dir / CONFIG_SHA)
    secrets = {e.value_from.secret_key_ref.name for e in env.values() if e.value_from}
    assert secrets == {"jingles-github-read"}
    assert "GITHUB_READ_TOKEN" in env and "GITHUB_TOKEN" not in env
    assert "GOMODCACHE" not in env
    assert not any("SLACK" in name for name in env)
    assert pod.volumes[1].config_map.name == cfg.cluster.config_map
    res = pod.containers[0].resources
    assert res.requests == cfg.cluster.agent_resources.requests and res.limits["memory"] == "4Gi"
    shm = {v.name: v for v in pod.volumes}["shm"].empty_dir  # agent_run's token files
    assert (shm.medium, shm.size_limit) == ("Memory", "16Mi")
    assert {m.mount_path: m.name for m in pod.containers[0].volume_mounts}["/dev/shm"] == "shm"
    assert pod.containers[0].image_pull_policy == "Always"  # config.example.yaml uses :main


def test_agent_job_mounts_only_its_paths(cfg: Config, conn) -> None:
    run = db.get_run(conn, db.create_run(conn, _req(), "m", NOW, CONFIG_SHA))
    mounts = build_agent_job(cfg, run).spec.template.spec.containers[0].volume_mounts
    pvc = {m.sub_path: m.read_only for m in mounts if m.name == "data"}
    assert pvc == {
        f"worktrees/{REPO}/1234": False,
        f"runs/{run.id}": False,
        f"mirrors/{REPO}.git": True,
        f"claude-config/{CONFIG_SHA}": True,
    }
    assert all(m.sub_path for m in mounts if m.name == "data")  # never the whole PVC
    assert all(m.mount_path == str(cfg.cluster.data_dir / m.sub_path) for m in mounts if m.sub_path)


def test_litellm_key_is_only_in_the_proxy_sidecar(cfg: Config, conn) -> None:
    run = db.get_run(conn, db.create_run(conn, _req(), "m", NOW, CONFIG_SHA))
    pod = build_agent_job(cfg, run).spec.template.spec
    (proxy,) = pod.init_containers
    assert proxy.restart_policy == "Always"  # a native sidecar
    assert proxy.command == ["jingles-llm-proxy"] and proxy.image == cfg.cluster.image
    assert proxy.startup_probe._exec.command[:2] == ["python3", "-I"]
    assert "4000" in proxy.startup_probe._exec.command[-1]
    assert proxy.resources.limits == {"cpu": "500m", "memory": "256Mi"}
    assert proxy.security_context.read_only_root_filesystem is True
    assert not proxy.volume_mounts
    env = {e.name: e for e in proxy.env}
    assert env["JINGLES_LLM_UPSTREAM"].value == cfg.llm.base_url
    assert env["LITELLM_KEY"].value_from.secret_key_ref.name == "jingles-litellm"
    # The agent container, where claude runs, has no LiteLLM secret at all.
    (agent,) = pod.containers
    serialized = json.dumps(ApiClient().sanitize_for_serialization(agent))
    assert "LITELLM_KEY" not in serialized and "jingles-litellm" not in serialized
    assert not agent.env_from


# --- queue, lock, cap, gates -------------------------------------------------------


def test_enqueue_dedupes_queued_same_kind(launcher: JobLauncher, conn) -> None:
    a = launcher.enqueue(_req())
    assert launcher.enqueue(_req()) == a
    assert launcher.enqueue(_req(kind=RunKind.FIXER)) != a
    assert db.get_run(conn, a).model == "claude-opus-5-5"


def test_start_ready_respects_per_pr_lock_and_cap(
    cfg: Config, db_path: Path, batch: FakeBatch, alert, conn
) -> None:
    cfg = cfg.model_copy(update={"limits": cfg.limits.model_copy(update={"agent_jobs": 2})})
    jl = JobLauncher(cfg, db_path, batch, None, on_finished=lambda *a: None, alert=alert)
    first = jl.enqueue(_req(1))
    same_pr = jl.enqueue(_req(1, RunKind.FIXER))
    second = jl.enqueue(_req(2))
    third = jl.enqueue(_req(3))
    assert jl.start_ready() == [first, second]
    assert len(batch.jobs) == 2
    assert jl.start_ready() == []  # cap reached
    batch.finish(db.get_run(conn, first).job_name)
    jl.collect_finished()
    assert jl.start_ready() == [same_pr]  # FIFO: PR 1's queued fixer goes before PR 3
    assert db.get_run(conn, third).status == RunStatus.QUEUED


def test_pause_blocks_starting_not_enqueuing(launcher: JobLauncher, conn) -> None:
    db.set_paused(conn, True)
    run_id = launcher.enqueue(_req())
    assert launcher.start_ready() == []
    db.set_paused(conn, False)
    assert launcher.start_ready() == [run_id]


def test_spend_never_blocks_a_launch(launcher: JobLauncher, conn, alerts) -> None:
    """There is no daily cap: a costly day still starts the next run, with no alert."""
    spent = launcher.enqueue(_req(1))
    launcher.start_ready()
    db.finish_run(conn, RunResult(run_id=spent, ok=True, cost_usd=1000.0), NOW)
    queued = launcher.enqueue(_req(2))
    assert launcher.start_ready() == [queued] and alerts == []


def test_create_failure_keeps_run_queued(launcher: JobLauncher, batch: FakeBatch, conn) -> None:
    batch.fail_create = 403
    run_id = launcher.enqueue(_req())
    assert launcher.start_ready() == []
    assert db.get_run(conn, run_id).status == RunStatus.QUEUED


def test_mirror_synced_before_start_and_failure_keeps_queued(
    launcher: JobLauncher, batch: FakeBatch, conn, alerts
) -> None:
    synced: list[str] = []

    def sync(repo: str) -> None:
        synced.append(repo)
        if len(synced) == 1:
            raise RuntimeError("fetch failed")

    launcher.sync_mirror = sync
    a, b = launcher.enqueue(_req(1)), launcher.enqueue(_req(2))
    assert launcher.start_ready() == [] and not batch.jobs
    assert [k for k, _ in alerts] == [AlertKind.GITHUB_ERROR]
    assert launcher.start_ready() == [a, b]
    assert synced == [REPO, REPO]  # once per repo per tick


def _mounted_config(batch: FakeBatch, conn, run_id: int) -> str:
    job = batch.jobs[db.get_run(conn, run_id).job_name]
    mounts = job.spec.template.spec.containers[0].volume_mounts
    [sub] = [m.sub_path for m in mounts if (m.sub_path or "").startswith("claude-config/")]
    return sub.removeprefix("claude-config/")


def test_run_pins_config_at_creation_and_keeps_it_across_syncs(
    launcher: JobLauncher, batch: FakeBatch, cfg: Config, conn
) -> None:
    run_id = launcher.enqueue(_req())
    assert db.get_run(conn, run_id).config_sha == CONFIG_SHA
    install_agent_config(cfg, "d" * 40)  # a sync activates a newer version before it starts
    assert launcher.start_ready() == [run_id]
    assert _mounted_config(batch, conn, run_id) == CONFIG_SHA
    assert db.get_run(conn, launcher.enqueue(_req(2))).config_sha == "d" * 40


def test_run_waits_for_the_first_config_then_pins_at_start(
    launcher: JobLauncher, batch: FakeBatch, cfg: Config, conn
) -> None:
    (cfg.cluster.claude_config_dir / "current").unlink()
    run_id = launcher.enqueue(_req())
    assert db.get_run(conn, run_id).config_sha is None
    assert launcher.start_ready() == [] and not batch.jobs
    install_agent_config(cfg, "e" * 40)
    assert launcher.start_ready() == [run_id]
    assert db.get_run(conn, run_id).config_sha == "e" * 40
    assert _mounted_config(batch, conn, run_id) == "e" * 40


def test_run_whose_version_is_gone_repins_current(
    launcher: JobLauncher, batch: FakeBatch, cfg: Config, conn
) -> None:
    run_id = launcher.enqueue(_req())
    shutil.rmtree(cfg.cluster.claude_config_dir / CONFIG_SHA)
    install_agent_config(cfg, "e" * 40)
    assert launcher.start_ready() == [run_id]
    assert _mounted_config(batch, conn, run_id) == "e" * 40
    assert not (cfg.cluster.claude_config_dir / CONFIG_SHA).exists()  # never an empty version


# --- collecting results ------------------------------------------------------------


def test_collect_reads_result_and_stores_draft(
    launcher: JobLauncher, batch: FakeBatch, cfg: Config, conn, finished
) -> None:
    run_id = launcher.enqueue(_req())
    launcher.start_ready()
    assert launcher.collect_finished() == []  # still running
    # A review in result.json is ignored; only review.json, validated, becomes the draft.
    stray = ReviewPayload(commit_id=SHA, body="from result.json")
    _write_result(
        cfg,
        RunResult(run_id, True, Outcome.READY, "VERDICT: READY", None, 1.5, review=stray),
        {"commit_id": SHA, "body": "LGTM <!-- pr-reviewer sha=a -->", "extra": 1},
    )
    cache = cfg.cluster.data_dir / "cache" / "runs" / str(run_id)
    (cache / "go" / "m@v1").mkdir(parents=True)
    (cache / "go" / "m@v1" / "f.go").touch(mode=0o444)
    (cache / "go" / "m@v1").chmod(0o555)  # Go writes its module cache read-only
    worktree = cfg.cluster.worktree_dir(REPO, 1234)
    (worktree / ".git").mkdir(parents=True)
    (worktree / "a.go").touch(mode=0o444)
    batch.finish(db.get_run(conn, run_id).job_name)
    assert launcher.collect_finished() == [run_id]
    assert not cache.exists()  # a run's cache goes when it finishes
    assert not worktree.exists()  # and so does its worktree: the next run clones afresh
    run = db.get_run(conn, run_id)
    assert run.status == RunStatus.SUCCEEDED and run.cost_usd == 1.5
    [draft] = db.list_drafts(conn)
    assert draft.body == "LGTM <!-- pr-reviewer sha=a -->" and draft.status is DraftStatus.PENDING
    assert finished[0][0] == run_id and finished[0][1].outcome == Outcome.READY


def test_remove_run_cache_never_chmods_through_a_symlink(cfg: Config, tmp_path: Path) -> None:
    """A symlink in a read-only cache dir is unlinked; its target's mode is untouched."""
    outside = tmp_path / "outside"
    outside.write_text("x")
    outside.chmod(0o400)
    cache = _k8s.run_cache(cfg, 99)
    (cache / "go" / "m@v1").mkdir(parents=True)
    (cache / "go" / "m@v1" / "link").symlink_to(outside)
    (cache / "go" / "m@v1").chmod(0o555)
    _k8s.remove_run_cache(cfg, 99)
    assert not cache.exists()
    assert outside.read_text() == "x" and outside.stat().st_mode & 0o777 == 0o400


@pytest.mark.parametrize(
    "review",
    [
        {"commit_id": SHA, "body": "x", "event": "REQUEST_CHANGES"},
        {"commit_id": SHA, "react": [{"comment_id": 5, "content": "-1"}]},
        {"commit_id": SHA, "resolve": ["5"]},
        {"commit_id": "f" * 40, "body": "x"},  # not the commit the run reviewed
        {"commit_id": SHA, "comments": [{"path": "a.go", "body": "x", "line": "3"}]},
        [],
    ],
)
def test_invalid_review_fails_the_run(
    launcher: JobLauncher, batch: FakeBatch, cfg: Config, conn, review
) -> None:
    gh = launcher.github = FakeGitHub()
    launcher.enqueue(_req(posting="auto"))
    run_id = _finish_with_review(launcher, batch, cfg, conn, review)
    run = db.get_run(conn, run_id)
    assert run.status == RunStatus.FAILED and "invalid review.json" in run.error
    assert db.list_drafts(conn) == [] and gh.posted == []


def test_auto_mode_posts_validated_review(
    launcher: JobLauncher, batch: FakeBatch, cfg: Config, conn
) -> None:
    gh = launcher.github = FakeGitHub()
    launcher.enqueue(_req(posting="auto"))
    comment = {"path": "a.go", "body": "Off by one.", "line": 3, "side": "RIGHT", "x": 1}
    review = {"commit_id": SHA, "body": "One finding.", "comments": [comment]}
    _finish_with_review(launcher, batch, cfg, conn, review)
    [draft] = db.list_drafts(conn, None)
    [posted] = gh.posted
    assert posted.commit_id == SHA and posted.comments == list(draft.comments)
    assert posted.body == f"One finding.\n\n<!-- pr-reviewer sha={SHA} draft={draft.id} -->"
    assert db.get_draft(conn, draft.id).status is DraftStatus.POSTED


def test_manual_mode_creates_my_pending_review(
    launcher: JobLauncher, batch: FakeBatch, cfg: Config, conn
) -> None:
    gh = launcher.github = FakeGitHub()
    launcher.enqueue(_req())
    _finish_with_review(launcher, batch, cfg, conn, {"commit_id": SHA, "body": "x"})
    [draft] = db.list_drafts(conn, None)
    [pending] = gh.pending
    assert draft.status is DraftStatus.ON_GITHUB and draft.review_id == pending.id
    assert pending.body == f"x\n\n<!-- pr-reviewer sha={SHA} draft={draft.id} -->"
    assert gh.posted == []


def test_failed_requests_still_release_and_deliver_the_draft(
    launcher: JobLauncher, batch: FakeBatch, cfg: Config, conn, alerts, monkeypatch
) -> None:
    gh = launcher.github = FakeGitHub()

    def down(*_):
        raise GitHubError("GraphQL: down")

    monkeypatch.setattr(reviewing, "apply_requests", down)
    launcher.enqueue(_req(posting="auto"))
    _finish_with_review(launcher, batch, cfg, conn, {"commit_id": SHA, "body": "x"})
    assert db.list_drafts(conn, None)[0].status is DraftStatus.POSTED and len(gh.posted) == 1
    assert [k for k, _ in alerts] == [AlertKind.GITHUB_ERROR]


def test_without_github_the_draft_waits_for_the_poller(
    launcher: JobLauncher, batch: FakeBatch, cfg: Config, conn
) -> None:
    launcher.enqueue(_req())
    _finish_with_review(launcher, batch, cfg, conn, {"commit_id": SHA, "body": "x"})
    assert db.list_drafts(conn)[0].status is DraftStatus.PENDING


def test_auto_post_failure_leaves_draft_pending_and_alerts(
    launcher: JobLauncher, batch: FakeBatch, cfg: Config, conn, alerts
) -> None:
    gh = launcher.github = FakeGitHub()

    def reject(*args, **kwargs):
        raise RuntimeError("boom")

    gh.post_review = reject
    launcher.enqueue(_req(posting="auto"))
    _finish_with_review(launcher, batch, cfg, conn, {"commit_id": SHA, "body": "x"})
    assert db.list_drafts(conn)[0].status is DraftStatus.PENDING
    assert [k for k, _ in alerts] == [AlertKind.GITHUB_ERROR]


def test_collect_missing_result_is_failure_and_alerts_on_repeats(
    launcher: JobLauncher, batch: FakeBatch, conn, alerts, finished
) -> None:
    for n in range(3):
        run_id = launcher.enqueue(_req(n))
        launcher.start_ready()
        batch.finish(db.get_run(conn, run_id).job_name, "Failed", "DeadlineExceeded")
        launcher.collect_finished()
    run = db.get_run(conn, run_id)
    assert run.status == RunStatus.FAILED and "deadline" in run.error
    assert [k for k, _ in alerts] == [AlertKind.JOB_CRASHES]
    assert all(not res.ok for _, res in finished)


def test_on_finished_may_enqueue(cfg: Config, db_path: Path, batch: FakeBatch, alert, conn):
    def follow_up(run, result):
        jl.enqueue(_req(run.number, RunKind.FIXER))

    jl = JobLauncher(cfg, db_path, batch, None, on_finished=follow_up, alert=alert)
    run_id = jl.enqueue(_req())
    jl.start_ready()
    batch.jobs.clear()  # Job vanished (TTL) before collection
    assert jl.collect_finished() == [run_id]
    assert len(db.list_runs(conn, statuses=[RunStatus.QUEUED])) == 1


# --- restart -----------------------------------------------------------------------


def test_reconcile_after_restart(
    cfg: Config, db_path: Path, batch: FakeBatch, alert, conn, finished
) -> None:
    old = JobLauncher(cfg, db_path, batch, None, on_finished=lambda *a: None, alert=alert)
    alive = old.enqueue(_req(1))
    gone = old.enqueue(_req(2))
    done = old.enqueue(_req(3))
    old.start_ready()
    batch.jobs.pop(db.get_run(conn, gone).job_name)
    batch.finish(db.get_run(conn, done).job_name)
    _write_result(cfg, RunResult(done, True, Outcome.CONTINUE, "VERDICT: CONTINUE"))
    # A queued run whose Job was created just before the crash.
    adopted = old.enqueue(_req(4))
    batch.create_namespaced_job("jchen", build_agent_job(cfg, db.get_run(conn, adopted)))
    sandbox = build_agent_job(cfg, db.get_run(conn, alive))
    sandbox.metadata.name, sandbox.metadata.labels = (
        "sb",
        {**sandbox.metadata.labels, LABEL_ROLE: "sandbox"},
    )
    batch.jobs["sb"] = sandbox
    caches = cfg.cluster.data_dir / "cache" / "runs"
    for run_id in (alive, gone, done, 99):  # 99 finished while the controller was down
        (caches / str(run_id)).mkdir(parents=True, exist_ok=True)
    for number in (1, 2, 3, 77):  # 77: a worktree left by a run from before the restart
        (cfg.cluster.worktree_dir(REPO, number) / ".git").mkdir(parents=True, exist_ok=True)

    new = JobLauncher(
        cfg,
        db_path,
        batch,
        None,
        on_finished=lambda r, res: finished.append((r.id, res)),
        alert=alert,
    )
    new.reconcile()
    status = {i: db.get_run(conn, i).status for i in (alive, gone, done, adopted)}
    assert status == {
        alive: RunStatus.RUNNING,
        gone: RunStatus.FAILED,
        done: RunStatus.SUCCEEDED,
        adopted: RunStatus.RUNNING,
    }
    assert sorted(i for i, _ in finished) == [gone, done]
    assert batch.deleted == ["sb"]
    # Only the caches of runs still running survive a restart.
    assert sorted(p.name for p in caches.iterdir()) == [str(alive)]
    # And only the worktrees of PRs with a run on them.
    assert sorted(p.name for p in cfg.cluster.worktree_dir(REPO, 1).parent.iterdir()) == ["1"]


def test_missing_cost_alerts_once_per_day(
    launcher: JobLauncher, batch: FakeBatch, cfg: Config, conn, alerts
) -> None:
    for n in range(2):
        run_id = launcher.enqueue(_req(n))
        launcher.start_ready()
        _write_result(
            cfg, RunResult(run_id, True, Outcome.CONTINUE, "VERDICT: CONTINUE", exit_code=0)
        )
        batch.finish(db.get_run(conn, run_id).job_name)
        launcher.collect_finished()
    assert db.get_run(conn, run_id).cost_usd is None
    assert [k for k, _ in alerts] == [AlertKind.COST_UNKNOWN]
    launcher.clock = lambda: NOW + timedelta(days=1)
    launcher._alert_cost_unknown(conn, db.get_run(conn, run_id), launcher.clock())
    assert len(alerts) == 2


def test_on_finished_runs_without_the_queue_lock(
    cfg: Config, db_path: Path, batch: FakeBatch, alert
) -> None:
    """The state machine enqueues while holding its own lock; if on_finished ran under
    the launcher's lock, the poller (state machine lock, then enqueue) could deadlock."""
    enqueued_from_other_thread = []

    def on_finished(run, result):
        t = threading.Thread(target=lambda: enqueued_from_other_thread.append(jl.enqueue(_req(9))))
        t.start()
        t.join(timeout=2)

    jl = JobLauncher(cfg, db_path, batch, None, on_finished=on_finished, alert=alert)
    jl.enqueue(_req())
    jl.start_ready()
    batch.jobs.clear()
    jl.collect_finished()
    assert len(enqueued_from_other_thread) == 1


# --- v2: fixer runs ------------------------------------------------------------------


@pytest.fixture
def applied() -> list[tuple[int, RunResult]]:
    return []


def _fixer_launcher(cfg, db_path, batch, alert, finished, applied, outcome=None, error=None):
    """A launcher whose apply_fix records calls and returns outcome (or raises error)."""

    def apply_fix(run, result):
        applied.append((run.id, result))
        if error:
            raise error
        return fixing.Applied(replace(result, outcome=outcome or result.outcome), "c" * 40)

    jl = JobLauncher(
        cfg,
        db_path,
        batch,
        None,
        on_finished=lambda r, res: finished.append((r.id, res)),
        alert=alert,
        github=FakeGitHub(ci_logs={(REPO, SHA): {"ci": "FAIL\n"}}),
        apply_fix=apply_fix,
    )
    jl.clock = lambda: NOW
    return jl


def _finish_fixer(jl: JobLauncher, batch: FakeBatch, cfg: Config, conn, fix: dict | None) -> int:
    [run_id] = jl.start_ready()
    result = RunResult(run_id, True, Outcome.CONTINUE, "STATUS: CONTINUE", head_sha=SHA)
    _write_result(cfg, replace(result, fix_commit="b" * 40))
    if fix is not None:
        (cfg.cluster.run_dir(run_id) / FIX_FILE).write_text(json.dumps(fix))
    batch.finish(db.get_run(conn, run_id).job_name)
    jl.collect_finished()
    return run_id


def test_fixer_run_gets_ci_logs_and_its_fix_applied_before_on_finished(
    cfg, db_path, batch, alert, finished, applied, conn
) -> None:
    jl = _fixer_launcher(cfg, db_path, batch, alert, finished, applied, Outcome.BLOCKED)
    jl.enqueue(_req(kind=RunKind.FIXER))
    fix = {"replies": [{"comment_id": 5, "body": "Fixed."}], "rerun_failed": False}
    run_id = _finish_fixer(jl, batch, cfg, conn, fix)
    assert (cfg.cluster.run_dir(run_id) / CI_LOGS_DIR / "ci.log").read_text() == "FAIL\n"
    [(_, given)] = applied
    assert given.fix == FixPayload((FixReply(5, "Fixed."),)) and given.fix_commit == "b" * 40
    [(_, seen)] = finished
    assert seen.outcome == Outcome.BLOCKED  # on_finished sees what applying came to
    run = db.get_run(conn, run_id)
    assert (run.fix_state, run.pushed_sha, run.outcome) == ("applied", "c" * 40, Outcome.BLOCKED)


def test_invalid_fix_json_fails_the_run_unapplied(
    cfg, db_path, batch, alert, finished, applied, conn
) -> None:
    jl = _fixer_launcher(cfg, db_path, batch, alert, finished, applied)
    jl.enqueue(_req(kind=RunKind.FIXER))
    run_id = _finish_fixer(jl, batch, cfg, conn, {"replies": [{"comment_id": "x"}]})
    run = db.get_run(conn, run_id)
    assert run.status == RunStatus.FAILED and "fix.json" in run.error
    assert applied == [] and run.fix_state is None


def test_apply_crash_leaves_fix_pending_for_the_next_startup(
    cfg, db_path, batch, alert, alerts, finished, applied, conn
) -> None:
    jl = _fixer_launcher(cfg, db_path, batch, alert, finished, applied, error=RuntimeError("x"))
    jl.enqueue(_req(kind=RunKind.FIXER))
    run_id = _finish_fixer(jl, batch, cfg, conn, None)
    assert db.get_run(conn, run_id).fix_state == "pending"
    assert finished[0][1].ok is False and alerts[-1][0] == AlertKind.GITHUB_ERROR

    restarted = _fixer_launcher(cfg, db_path, batch, alert, finished, applied)
    restarted.reconcile()
    assert [r for r, _ in applied] == [run_id, run_id]
    assert db.get_run(conn, run_id).fix_state == "applied"
    assert finished[-1][0] == run_id and finished[-1][1].ok


def test_reviewer_run_never_reaches_apply_fix(
    cfg, db_path, batch, alert, finished, applied, conn
) -> None:
    jl = _fixer_launcher(cfg, db_path, batch, alert, finished, applied)
    jl.enqueue(_req())
    _finish_with_review(jl, batch, cfg, conn, None)
    assert applied == [] and not (cfg.cluster.run_dir(1) / CI_LOGS_DIR).exists()


# --- reviewer context and requests (DESIGN.md 4.6) ------------------------------------


def test_reviewer_run_gets_its_review_context(
    launcher: JobLauncher, batch: FakeBatch, cfg: Config, conn
) -> None:
    launcher.enqueue(_req())
    _finish_with_review(launcher, batch, cfg, conn, None)  # silent: posted nothing
    run_id = launcher.enqueue(_req())
    launcher.start_ready()
    context = json.loads((cfg.cluster.run_dir(run_id) / REVIEW_CONTEXT_FILE).read_text())
    assert context == {"last_reviewed_sha": SHA}  # no GitHub here: no threads


def test_review_with_nothing_to_post_makes_no_draft(
    launcher: JobLauncher, batch: FakeBatch, cfg: Config, conn
) -> None:
    gh = launcher.github = FakeGitHub()
    launcher.enqueue(_req(posting="auto"))
    review = {"commit_id": SHA, "body": " \n<!-- pr-reviewer sha=abc -->\n"}
    run_id = _finish_with_review(launcher, batch, cfg, conn, review)
    assert db.get_run(conn, run_id).status == RunStatus.SUCCEEDED
    assert db.list_drafts(conn, None) == [] and gh.posted == []


def test_resolve_alone_is_carried_out_and_failures_alert(
    launcher: JobLauncher, batch: FakeBatch, cfg: Config, conn, alerts
) -> None:
    gh = launcher.github = FakeGitHub()
    gh.add_pr(make_pr(head_sha=SHA))
    marker = "<!-- pr-reviewer sha=abc draft=1 -->"
    gh.threads[(REPO, 1234)] = [ReviewThread("T1", False, 7, "a.go", "jgchn", marker)]
    launcher.enqueue(_req(posting="auto"))
    run_id = _finish_with_review(launcher, batch, cfg, conn, {"resolve": [7]})
    assert gh.resolved == ["T1"] and db.list_drafts(conn, None) == []
    assert db.get_run(conn, run_id).status == RunStatus.SUCCEEDED

    def down(*_):
        raise GitHubError("GraphQL: down")

    gh.resolve_review_thread = down
    gh.threads[(REPO, 1234)] = [ReviewThread("T2", False, 8, "a.go", "jgchn", marker)]
    launcher.enqueue(_req(posting="auto"))
    run_id = _finish_with_review(launcher, batch, cfg, conn, {"resolve": [8]})
    assert db.get_run(conn, run_id).status == RunStatus.SUCCEEDED  # the run stands
    assert alerts[-1][0] == AlertKind.GITHUB_ERROR
