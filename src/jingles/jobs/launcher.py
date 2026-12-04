"""Agent Job launcher (owner: jobs). Implements types.Launcher. DESIGN.md 3.2, 4.6 and 7.

The runs table is the queue and the per-PR lock, so both survive controller restarts:
a queued run starts only when its PR has no running run, fewer than limits.agent_jobs
runs are running, and the system isn't paused (db.is_paused). There is no spend limit;
the digest reports today's spend. Queue order is run id.

Each run pins the active agent config (claude_config.current_sha) when it is created and
mounts that version read-only, so a config sync never changes a run in flight; a run
created before the first sync (or whose version is gone) pins at start, and waits in the
queue until there is one.

Before a run's Job starts, the controller syncs the repo mirror the agent checks out from.
Before a reviewer run's Job starts, the launcher saves its review-context.json (the last
reviewed sha and Jingles' threads, reviewing.write_review_context). When it finishes, the
launcher reads its review.json, validates it with types.parse_review, saves it as a held
draft unless it has nothing to post, carries out its allowed requests
(reviewing.apply_requests: resolve threads, approve), then releases the draft and delivers
it right away with posting.deliver_draft: my pending review in manual mode, a COMMENT (or
approving) review in auto mode. Holding it keeps the poller from posting it as a COMMENT
before the approval is decided. Then
reviewing.dismiss_stale_approvals takes back Jingles' approvals of older heads.
Before a fixer run's Job starts, the launcher saves the PR's failed CI job logs into the
run dir; when it finishes, it reads and validates fix.json (types.parse_fix), then hands
the run to apply_fix (fixing.apply_fix: push, replies, CI re-run) before on_finished, so
the state machine sees what the fix came to. Agents never post or push.

Issue runs (DESIGN.md 4.9) take a slot like any other run, but the queue serves PR runs
first, then issue runs an update started, then the backfill of issues that were already
open, which never takes more than half of limits.agent_jobs, so it can't hold up reviews.
Before an issue run starts, issue_context writes its issue-context.json (and may find the
run is no longer needed: it then finishes as failed without a Job); when it finishes, the
launcher reads its triage.json or impl.json (types.parse_triage, parse_impl) and hands the
run to apply_issue (issue_actions.apply_issue), like a fixer's.
"""

import json
import logging
import re
import sqlite3
import threading
from collections.abc import Callable
from dataclasses import replace
from datetime import datetime
from pathlib import Path
from typing import Any

from kubernetes.client import (
    BatchV1Api,
    CoreV1Api,
    V1ConfigMapVolumeSource,
    V1Container,
    V1EmptyDirVolumeSource,
    V1EnvVar,
    V1EnvVarSource,
    V1ExecAction,
    V1Job,
    V1JobSpec,
    V1ObjectMeta,
    V1PodSpec,
    V1PodTemplateSpec,
    V1Probe,
    V1ResourceRequirements,
    V1SecretKeySelector,
    V1Volume,
    V1VolumeMount,
)
from kubernetes.client.exceptions import ApiException

from jingles import db, fixing, posting, reviewing
from jingles.config import ENV_CONFIG, ENV_GITHUB_READ_TOKEN, ENV_LITELLM_KEY, Config
from jingles.db import RunRecord
from jingles.jobs import (
    ENV_AGENT_CONFIG,
    ENV_HEAD_SHA,
    ENV_KIND,
    ENV_MODEL,
    ENV_NUMBER,
    ENV_POSTING,
    ENV_REPO,
    ENV_REVIEW_OUT,
    ENV_RUN_ID,
    ENV_RUN_TOKEN,
    ENV_SANDBOX_URL,
    FIX_FILE,
    IMPL_FILE,
    RESULT_FILE,
    REVIEW_FILE,
    TRANSCRIPT_FILE,
    TRIAGE_FILE,
    _k8s,
    claude_config,
    llm_proxy,
)
from jingles.types import (
    ISSUE_KINDS,
    LABEL_RUN_ID,
    AlertFn,
    AlertKind,
    GitHubAPI,
    RunKind,
    RunRequest,
    RunResult,
    RunStatus,
    Trigger,
    parse_fix,
    parse_impl,
    parse_review,
    parse_triage,
    utcnow,
)

log = logging.getLogger(__name__)

OnFinished = Callable[[RunRecord, RunResult], None]
_Finished = tuple[RunRecord, RunResult, int | None]  # run, result, draft id
SyncMirror = Callable[[str], None]  # repo -> clone or fetch cluster.mirror_dir(repo)
ApplyFix = Callable[[RunRecord, RunResult], fixing.Applied]  # fixing.apply_fix, bound
# issues.write_issue_context, bound: writes the run's issue-context.json; False if the run
# is no longer needed (the issue closed, say), so it finishes without a Job.
IssueContext = Callable[[sqlite3.Connection, RunRecord, Path], bool]
# issue_actions.apply_issue, bound: carries out a finished issue run's decision.
ApplyIssue = Callable[[sqlite3.Connection, RunRecord, RunResult], fixing.Applied]

# Read-only token for agents; the read/write jingles-github never leaves the controller.
GITHUB_READ_SECRET = "jingles-github-read"
LITELLM_SECRET = "jingles-litellm"
CONFIG_PATH = "/etc/jingles/config.yaml"
AGENT_HOME = "/home/jingles"  # emptyDir; agent_run installs the claude config here
SHM_PATH = "/dev/shm"  # agent_run.SECRETS_ROOT
SHM_SIZE = "16Mi"
# The LiteLLM sidecar (llm_proxy): the only container with the LiteLLM key.
PROXY_RESOURCES = {
    "requests": {"cpu": "50m", "memory": "64Mi"},
    "limits": {"cpu": "500m", "memory": "256Mi"},
}
# It listens on 127.0.0.1 only, which the kubelet can't reach, so the probe runs in the pod.
PROXY_PROBE = (
    f"import socket; socket.create_connection(({llm_proxy.HOST!r}, {llm_proxy.PORT}), 2).close()"
)
CRASH_ALERT_AFTER = 3  # consecutive crashed runs before a JOB_CRASHES alert
MAX_REVIEW_BYTES = 1 << 20  # review.json or fix.json larger than this is rejected unread
_KIND_WORD = {
    RunKind.REVIEWER: "review",
    RunKind.FIXER: "fix",
    RunKind.ISSUE_REVIEWER: "triage",
    RunKind.ISSUE_IMPLEMENTER: "impl",
}
# The agent's output file and its parser, by kind.
_OUTPUTS = {
    RunKind.FIXER: (FIX_FILE, parse_fix),
    RunKind.ISSUE_REVIEWER: (TRIAGE_FILE, parse_triage),
    RunKind.ISSUE_IMPLEMENTER: (IMPL_FILE, parse_impl),
}
_MAX_NAME = 63


def job_name(kind: RunKind, repo: str, number: int, head_sha: str, run_id: int) -> str:
    """DNS-1123 name like jingles-review-inference-sim-1234-ab12cd3-17 (max 63 chars). An
    issue run has no head yet (it checks out the default branch's tip): "tip" stands in."""
    prefix = f"jingles-{_KIND_WORD[kind]}-"
    suffix = f"-{number}-{head_sha[:7].lower() or 'tip'}-{run_id}"
    # Only the repo part is shortened, so the name stays unique per run.
    name = re.sub(r"[^a-z0-9]+", "-", repo.split("/")[-1].lower()).strip("-")
    name = name[: _MAX_NAME - len(prefix) - len(suffix)].strip("-")
    return f"{prefix}{name}{suffix}" if name else f"{prefix}{suffix[1:]}"


def _env(name: str, value: str) -> V1EnvVar:
    return V1EnvVar(name=name, value=value)


def _secret_env(name: str, secret: str) -> V1EnvVar:
    ref = V1SecretKeySelector(name=secret, key=name)
    return V1EnvVar(name=name, value_from=V1EnvVarSource(secret_key_ref=ref))


def agent_paths(cfg: Config, run: RunRecord) -> dict[Path, bool]:
    """The PVC paths an agent pod mounts, each mapped to whether it is read-only. The
    agent sees its PR's worktree and its own run dir read/write; the repo mirror, its
    pinned agent config version read-only; nothing else (never the DB or a cache). Go
    and npm run only in sandboxes, which get the run's cache. run.config_sha must be set."""
    c = cfg.cluster
    return {
        c.worktree_dir(run.repo, run.number): False,
        c.run_dir(run.id): False,
        c.mirror_dir(run.repo): True,
        claude_config.version_dir(cfg, run.config_sha): True,
    }


def _proxy_sidecar(cfg: Config) -> V1Container:
    """llm_proxy as a native sidecar (an init container with restartPolicy Always): it
    starts, and passes its startup probe, before the agent container, and stops after it.
    LITELLM_KEY from Secret jingles-litellm is in this container's env only."""
    probe = V1Probe(
        _exec=V1ExecAction(command=["python3", "-I", "-c", PROXY_PROBE]),
        period_seconds=1,
        failure_threshold=30,
        timeout_seconds=3,
    )
    return V1Container(
        name="llm-proxy",
        image=cfg.cluster.image,
        image_pull_policy=_k8s.pull_policy(cfg.cluster.image),
        command=["jingles-llm-proxy"],
        restart_policy="Always",
        env=[
            _env(llm_proxy.ENV_UPSTREAM, cfg.llm.base_url),
            _secret_env(ENV_LITELLM_KEY, LITELLM_SECRET),
        ],
        startup_probe=probe,
        resources=V1ResourceRequirements(**PROXY_RESOURCES),
        security_context=_k8s.container_security(read_only_root=True),
    )


def build_agent_job(cfg: Config, run: RunRecord) -> V1Job:
    """Agent Job spec: `jingles-agent-run` on cluster.image, the agent_paths subPath mounts
    of the PVC, env per jingles.jobs (GITHUB_READ_TOKEN from Secret jingles-github-read;
    never the read/write GITHUB_TOKEN or the LiteLLM key, which only the llm-proxy sidecar
    gets from Secret jingles-litellm),
    serviceAccount cluster.agent_service_account with automountServiceAccountToken
    false, activeDeadlineSeconds limits.agent_timeout, ttlSecondsAfterFinished
    cluster.job_ttl, backoffLimit 0, labels LABEL_APP=jingles, LABEL_ROLE=agent,
    LABEL_RUN_ID.
    """
    c = cfg.cluster
    env = [
        _env(ENV_RUN_ID, str(run.id)),
        _env(ENV_REPO, run.repo),
        _env(ENV_NUMBER, str(run.number)),
        _env(ENV_HEAD_SHA, run.head_sha),
        _env(ENV_KIND, run.kind.value),
        _env(ENV_MODEL, run.model),
        _env(ENV_POSTING, run.posting),
        _env(ENV_RUN_TOKEN, run.run_token),
        _env(ENV_SANDBOX_URL, c.controller_internal_url),
        _env(ENV_REVIEW_OUT, str(c.run_dir(run.id) / REVIEW_FILE)),
        _env(ENV_AGENT_CONFIG, str(claude_config.version_dir(cfg, run.config_sha))),
        _env(ENV_CONFIG, CONFIG_PATH),
        _env("HOME", AGENT_HOME),
        _env("GOPROXY", "off"),  # no module downloads from the agent; sandboxes build
        _secret_env(ENV_GITHUB_READ_TOKEN, GITHUB_READ_SECRET),
    ]
    mounts = [_k8s.pvc_mount(cfg, path, read_only=ro) for path, ro in agent_paths(cfg, run).items()]
    container = V1Container(
        name="agent",
        image=c.image,
        image_pull_policy=_k8s.pull_policy(c.image),
        command=["jingles-agent-run"],
        env=env,
        volume_mounts=[
            *mounts,
            V1VolumeMount(name="config", mount_path=str(Path(CONFIG_PATH).parent), read_only=True),
            V1VolumeMount(name="home", mount_path=AGENT_HOME),
            V1VolumeMount(name="shm", mount_path=SHM_PATH),
        ],
        resources=V1ResourceRequirements(**c.agent_resources.model_dump()),
        security_context=_k8s.container_security(read_only_root=False),
    )
    pod = V1PodSpec(
        init_containers=[_proxy_sidecar(cfg)],
        containers=[container],
        restart_policy="Never",
        service_account_name=c.agent_service_account,
        automount_service_account_token=False,
        enable_service_links=False,
        security_context=_k8s.pod_security(),
        volumes=[
            _k8s.data_volume(cfg),
            V1Volume(name="config", config_map=V1ConfigMapVolumeSource(name=c.config_map)),
            V1Volume(name="home", empty_dir=V1EmptyDirVolumeSource()),
            # agent_run's token files: memory-backed, so they never touch a disk.
            V1Volume(
                name="shm", empty_dir=V1EmptyDirVolumeSource(medium="Memory", size_limit=SHM_SIZE)
            ),
        ],
    )
    meta_labels = _k8s.labels("agent", run.id)
    name = job_name(run.kind, run.repo, run.number, run.head_sha, run.id)
    return V1Job(
        api_version="batch/v1",
        kind="Job",
        metadata=V1ObjectMeta(name=name, labels=meta_labels),
        spec=V1JobSpec(
            backoff_limit=0,
            active_deadline_seconds=int(cfg.limits.agent_timeout.total_seconds()),
            ttl_seconds_after_finished=int(c.job_ttl.total_seconds()),
            template=V1PodTemplateSpec(metadata=V1ObjectMeta(labels=meta_labels), spec=pod),
        ),
    )


def _rank(run: RunRecord) -> int:
    """Queue order: PR runs, then issue runs an update started, then the backfill."""
    if run.kind not in ISSUE_KINDS:
        return 0
    return 2 if run.trigger == Trigger.BACKFILL else 1


class JobLauncher:
    def __init__(
        self,
        cfg: Config,
        db_path: Path,
        batch: BatchV1Api,
        core: CoreV1Api,
        *,
        on_finished: OnFinished,
        alert: AlertFn,
        github: GitHubAPI | None = None,
        sync_mirror: SyncMirror | None = None,
        apply_fix: ApplyFix | None = None,
        issue_context: IssueContext | None = None,
        apply_issue: ApplyIssue | None = None,
    ) -> None:
        """github delivers drafts (without it they wait for the poller's next sync) and
        fetches CI logs for fixer runs; sync_mirror refreshes a repo's mirror before its
        runs start and apply_fix carries out a finished fixer run's work (the controller
        binds jobs.mirror.sync_mirror and fixing.apply_fix with its token; tests may leave
        them out, and a fix not applied stays pending for the next startup). issue_context
        and apply_issue do the same for issue runs (issues.py, issue_actions.py)."""
        self.cfg = cfg
        self.db_path = db_path
        self.batch = batch
        self.core = core
        self.on_finished = on_finished
        self.alert = alert
        self.github = github
        self.sync_mirror = sync_mirror
        self.apply_fix = apply_fix
        self.issue_context = issue_context
        self.apply_issue = apply_issue
        self.clock: Callable[[], datetime] = utcnow  # tests replace this
        # Guards the queue. on_finished and posting run after it is released: the
        # state machine holds its own lock while it enqueues, so holding both here would
        # deadlock against the poller.
        self._lock = threading.RLock()
        self._local = threading.local()

    @property
    def _ns(self) -> str:
        return self.cfg.namespace

    def _conn(self) -> sqlite3.Connection:
        """One connection per thread (db convention); enqueue runs on caller threads."""
        conn = getattr(self._local, "conn", None)
        if conn is None:
            conn = self._local.conn = db.connect(self.db_path)
        return conn

    def enqueue(self, req: RunRequest) -> int:
        """db.create_run (model = cfg.model_for(req.kind), config_sha =
        claude_config.current_sha) and return the run id.

        If the PR already has a queued run of the same kind, return that id instead.
        Thread-safe; never touches Kubernetes.
        """
        with self._lock:
            conn = self._conn()
            for run in db.list_runs(conn, req.repo, req.number, [RunStatus.QUEUED]):
                if run.kind == req.kind:
                    if run.trigger == Trigger.BACKFILL and req.trigger != Trigger.BACKFILL:
                        db.set_run_trigger(conn, run.id, req.trigger)  # updates go first
                    return run.id
            model, sha = self.cfg.model_for(req.kind.value), claude_config.current_sha(self.cfg)
            return db.create_run(conn, req, model, self.clock(), sha)

    def start_ready(self) -> list[int]:
        """Create Jobs for queued runs allowed to start (see module docstring) and
        db.mark_run_started each. Returns run ids.
        """
        with self._lock:
            conn = self._conn()
            queued = db.list_runs(conn, statuses=[RunStatus.QUEUED], limit=5000, oldest_first=True)
            if not queued or db.is_paused(conn):
                return []
            queued.sort(key=lambda r: (_rank(r), r.id))
            now = self.clock()
            running = db.list_runs(conn, statuses=[RunStatus.RUNNING], limit=1000)
            busy = {(r.repo, r.number) for r in running}
            free = self.cfg.limits.agent_jobs - len(running)
            backfill_free = self.cfg.limits.agent_jobs // 2 - sum(_rank(r) == 2 for r in running)
            mirrors: dict[str, bool] = {}  # repo -> synced this tick
            started: list[int] = []
            for run in queued:
                if free <= 0:
                    break
                if (run.repo, run.number) in busy:
                    continue
                if _rank(run) == 2 and backfill_free <= 0:
                    break  # only backfill is left in the queue
                if (run := self._pin_config(conn, run)) is None:
                    continue
                if run.repo not in mirrors:
                    mirrors[run.repo] = self._sync_mirror(run.repo)
                if not mirrors[run.repo]:
                    continue  # this repo's runs retry on the next tick
                if run.kind in ISSUE_KINDS and not self._issue_ready(conn, run):
                    continue
                name = self._create_job(run)
                if name is None:
                    break  # quota or API trouble: retry on the next tick
                db.mark_run_started(conn, run.id, name, now)
                busy.add((run.repo, run.number))
                free -= 1
                backfill_free -= _rank(run) == 2
                started.append(run.id)
            return started

    def _issue_ready(self, conn: sqlite3.Connection, run: RunRecord) -> bool:
        """Write an issue run's issue-context.json. False if it can't start this tick (a
        GitHub error; it retries) or at all (it is finished as failed, without a Job)."""
        if self.issue_context is None:
            return True
        run_dir = self.cfg.cluster.run_dir(run.id)
        run_dir.mkdir(parents=True, exist_ok=True)
        try:
            needed = self.issue_context(conn, run, run_dir)
        except Exception as e:
            log.warning("writing the issue context of run %s failed: %s", run.id, e)
            return False
        if not needed:
            result = RunResult(run_id=run.id, ok=False, error="no longer needed")
            db.finish_run(conn, result, self.clock())
        return needed

    def _pin_config(self, conn: sqlite3.Connection, run: RunRecord) -> RunRecord | None:
        """run with an existing config version pinned, or None while there is none yet. A
        run created before the first sync (or whose version is gone) pins `current` now."""
        if run.config_sha and claude_config.version_dir(self.cfg, run.config_sha).is_dir():
            return run
        if (sha := claude_config.current_sha(self.cfg)) is None:
            log.info("run %s waits for the first agent config sync", run.id)
            return None
        db.set_run_config_sha(conn, run.id, sha)
        return replace(run, config_sha=sha)

    def _sync_mirror(self, repo: str) -> bool:
        """Fetch the repo's mirror so the agent checks out the current head; False on failure."""
        if self.sync_mirror is None:
            return True
        try:
            self.sync_mirror(repo)
        except Exception as e:
            log.exception("mirror sync for %s failed", repo)
            self.alert(AlertKind.GITHUB_ERROR, f"Fetching the {repo} mirror failed: {e}")
            return False
        return True

    def _create_job(self, run: RunRecord) -> str | None:
        """Create the agent Job; returns its name, or None if the API refused."""
        config = claude_config.version_dir(self.cfg, run.config_sha)
        for path in agent_paths(self.cfg, run):  # subPath mounts need existing dirs
            if path != config:  # only the sync creates versions (_pin_config checked it)
                path.mkdir(parents=True, exist_ok=True)
        if run.kind == RunKind.FIXER:
            self._save_ci_logs(run)
        elif run.kind == RunKind.REVIEWER:
            run_dir = self.cfg.cluster.run_dir(run.id)
            reviewing.write_review_context(self._conn(), self.github, self.cfg.owner, run, run_dir)
        job = build_agent_job(self.cfg, run)
        try:
            self.batch.create_namespaced_job(self._ns, job)
        except ApiException as e:
            if e.status != 409:  # 409: created before a controller crash; adopt it
                log.error("creating Job for run %s failed: %s", run.id, e)
                return None
        return job.metadata.name

    def _save_ci_logs(self, run: RunRecord) -> None:
        """The fixer reads failed CI logs from its run dir; without them it still runs."""
        if self.github is None:
            return
        try:
            run_dir = self.cfg.cluster.run_dir(run.id)
            fixing.write_ci_logs(self.github, run.repo, run.head_sha, run_dir)
        except Exception:
            log.warning("fetching CI logs for run %s failed", run.id, exc_info=True)

    def collect_finished(self) -> list[int]:
        """For running runs whose Job succeeded, failed, or vanished: read result.json
        from cluster.run_dir (or build RunResult(ok=False, error=...) when missing) and,
        for reviewers, review.json; db.finish_run (which saves the draft), deliver it to
        GitHub, then on_finished(run, result). Repeated crashes ->
        alert(AlertKind.JOB_CRASHES, ...). Returns run ids.
        """
        with self._lock:
            conn = self._conn()
            finished = []
            for run in db.list_runs(conn, statuses=[RunStatus.RUNNING], limit=1000):
                state = self._job_state(run)
                if state != "running":
                    finished.append(self._finish(run, state))
        self._after_finish(finished)
        return [run.id for run, _, _ in finished]

    def _job_state(self, run: RunRecord) -> _k8s.JobState | None:
        """Job state, or None when the Job no longer exists."""
        try:
            return _k8s.job_state(self.batch.read_namespaced_job(run.job_name, self._ns))
        except ApiException as e:
            if _k8s.is_not_found(e):
                return None
            raise

    def _finish(self, run: RunRecord, state: _k8s.JobState | None) -> _Finished:
        """Record the run's result (under the lock); _after_finish does the rest."""
        conn = self._conn()
        result = self._read_outputs(run, self._read_result(run, state))
        now = self.clock()
        draft_id = db.finish_run(conn, result, now, pr=(run.repo, run.number))
        _k8s.remove_run_cache(self.cfg, run.id)
        _k8s.remove_worktree(self.cfg, run.repo, run.number)  # the next run clones afresh
        if result.error and not result.ok:
            self._check_crashes(conn)
        if result.cost_usd is None and result.exit_code is not None:
            self._alert_cost_unknown(conn, run, now)
        return db.get_run(conn, run.id), result, draft_id

    def _after_finish(self, finished: list[_Finished]) -> None:
        """Without the lock: carry out reviews (requests, then the draft, then dismissing
        stale approvals) and fixes, then on_finished for each run."""
        conn = self._conn()
        gh = self.github
        for run, result, draft_id in finished:
            if result.review is not None and gh is not None:
                args = (conn, self.cfg, gh, run, result, draft_id)
                self._review_step(run, reviewing.apply_requests, *args)
            if draft_id is not None:
                db.release_held_draft(conn, draft_id)  # even if apply_requests failed
                if gh is not None:
                    self._deliver(conn, run, draft_id, self.clock())
            if run.kind == RunKind.REVIEWER and result.ok and gh is not None:
                args = (conn, gh, run, result, draft_id)
                self._review_step(run, reviewing.dismiss_stale_approvals, *args)
            if run.fix_state == "pending" and self._applier(run) is not None:
                run, result = self._apply(conn, run, result)
            try:
                self.on_finished(run, result)
            except Exception:
                log.exception("on_finished failed for run %s", run.id)

    def _read_result(self, run: RunRecord, state: _k8s.JobState | None) -> RunResult:
        run_dir = self.cfg.cluster.run_dir(run.id)
        transcript = run_dir / TRANSCRIPT_FILE
        transcript_path = str(transcript) if transcript.exists() else None
        try:
            result = RunResult.from_dict(json.loads((run_dir / RESULT_FILE).read_text()))
            if result.run_id == run.id:
                return result
            error = f"result.json is for run {result.run_id}"
        except FileNotFoundError:
            error = {
                None: "Job vanished",
                "deadline": "Job hit its deadline",
                "failed": "Job failed",
                "succeeded": "Job succeeded",
            }[state] + " without writing result.json"
        except (ValueError, KeyError, TypeError) as e:
            error = f"unreadable result.json: {e}"
        return RunResult(run_id=run.id, ok=False, transcript_path=transcript_path, error=error)

    def _read_outputs(self, run: RunRecord, result: RunResult) -> RunResult:
        """result with review (reviewer), fix (fixer), triage (issue reviewer), or impl
        (issue implementer) set from the run dir's review.json, fix.json, triage.json, or
        impl.json, validated by types.parse_review against the commit the agent reviewed or
        by the kind's other parser. Any of them in result.json is ignored, and an invalid
        file fails the run."""
        result = replace(result, review=None, fix=None, triage=None, impl=None)
        name, parse = _OUTPUTS.get(run.kind, (REVIEW_FILE, None))
        path = self.cfg.cluster.run_dir(run.id) / name
        if not result.ok or not path.is_file():
            return result
        try:
            if path.stat().st_size > MAX_REVIEW_BYTES:
                raise ValueError(f"larger than {MAX_REVIEW_BYTES} bytes")
            raw = json.loads(path.read_text())
            if parse is not None:
                field = {FIX_FILE: "fix", TRIAGE_FILE: "triage", IMPL_FILE: "impl"}[name]
                return replace(result, **{field: parse(raw)})
            return replace(result, review=parse_review(raw, result.head_sha or run.head_sha))
        except (OSError, ValueError) as e:  # JSONDecodeError and UnicodeError are ValueErrors
            log.warning("run %s wrote an invalid %s: %s", run.id, name, e)
            return replace(result, ok=False, error=f"invalid {name}: {e}")

    def _apply(
        self, conn: sqlite3.Connection, run: RunRecord, result: RunResult
    ) -> tuple[RunRecord, RunResult]:
        """Carry out a fixer or issue run's work and record what it came to. An unexpected
        error leaves it pending, so the next startup tries again."""
        try:
            applied = self._applier(run)(run, result)
        except Exception as e:
            log.exception("applying %s run %s failed", run.kind, run.id)
            what = "the fix" if run.kind == RunKind.FIXER else f"the {run.kind} run"
            where = f"{run.repo}#{run.number}"
            self.alert(AlertKind.GITHUB_ERROR, f"Applying {what} for {where} failed: {e}")
            return run, replace(result, ok=False, error=f"applying {what} failed: {e}")
        db.settle_fix(conn, applied.result, applied.pushed_sha)
        if applied.alert:
            self.alert(AlertKind.GITHUB_ERROR, applied.alert)
        return db.get_run(conn, run.id), applied.result

    def _applier(self, run: RunRecord) -> ApplyFix | None:
        """What carries out run's finished work, or None if nothing is bound for its kind."""
        if run.kind in ISSUE_KINDS:
            if self.apply_issue is None:
                return None
            return lambda r, res: self.apply_issue(self._conn(), r, res)
        return self.apply_fix

    def _deliver(self, conn: sqlite3.Connection, run: RunRecord, draft_id: int, now: datetime):
        """Put the run's draft on GitHub. On failure the poller retries it (unless GitHub
        refused it), and I get an alert."""
        try:
            posting.deliver_draft(conn, self.github, db.get_draft(conn, draft_id), run.posting, now)
        except Exception as e:
            log.exception("delivering draft %s failed", draft_id)
            self.alert(
                AlertKind.GITHUB_ERROR,
                f"Putting the review of {run.repo}#{run.number} on GitHub failed: {e}",
            )

    def _review_step(self, run: RunRecord, step: Callable[..., None], *args: Any) -> None:
        """step(*args), for what a review asks of GitHub beyond its draft: it never fails
        the run, and a failure alerts."""
        try:
            step(*args)
        except Exception as e:
            log.exception("acting on review run %s failed", run.id)
            pr = f"{run.repo}#{run.number}"
            self.alert(AlertKind.GITHUB_ERROR, f"Acting on the review of {pr} failed: {e}")

    def _check_crashes(self, conn: sqlite3.Connection) -> None:
        done = [RunStatus.SUCCEEDED, RunStatus.FAILED]
        recent = db.list_runs(conn, statuses=done, limit=CRASH_ALERT_AFTER)
        if len(recent) == CRASH_ALERT_AFTER and all(
            r.status == RunStatus.FAILED and r.error for r in recent
        ):
            self.alert(
                AlertKind.JOB_CRASHES,
                f"The last {CRASH_ALERT_AFTER} agent runs failed; latest: {recent[0].error}",
            )

    def _alert_cost_unknown(self, conn: sqlite3.Connection, run: RunRecord, now: datetime) -> None:
        """claude ran but reported no cost, so today's spend undercounts; alert once per day."""
        today = now.astimezone(self.cfg.tz).date().isoformat()
        if db.get_kv(conn, db.KV_COST_UNKNOWN_ALERTED_ON) == today:
            return
        db.set_kv(conn, db.KV_COST_UNKNOWN_ALERTED_ON, today)
        self.alert(
            AlertKind.COST_UNKNOWN,
            f"Run {run.id} ({run.repo}#{run.number}) reported no cost; today's spend undercounts.",
        )

    def reconcile(self) -> None:
        """At startup: match running runs to existing Jobs by LABEL_RUN_ID; runs without
        a Job are finished as failed."""
        finished = []
        with self._lock:
            conn = self._conn()
            jobs = self.batch.list_namespaced_job(self._ns, label_selector=_k8s.selector("agent"))
            by_run = {int(j.metadata.labels[LABEL_RUN_ID]): j for j in jobs.items}
            for run in db.list_runs(conn, statuses=[RunStatus.QUEUED], limit=1000):
                if run.id in by_run:  # crashed between create and mark_run_started
                    db.mark_run_started(conn, run.id, by_run[run.id].metadata.name, self.clock())
            for run in db.list_runs(conn, statuses=[RunStatus.RUNNING], limit=1000):
                job = by_run.get(run.id)
                if job is None:
                    finished.append(self._finish(run, None))
                elif (state := _k8s.job_state(job)) != "running":
                    finished.append(self._finish(run, state))
            for run in db.list_pending_fixes(conn):  # finished, but a crash came before the push
                if all(r.id != run.id for r, _, _ in finished):
                    result = self._read_outputs(run, self._read_result(run, "succeeded"))
                    finished.append((run, result, None))
            self._delete_orphan_sandboxes()
            self._remove_stale_caches(conn)
            self._remove_stale_worktrees(conn)
        self._after_finish(finished)

    def _remove_stale_caches(self, conn: sqlite3.Connection) -> None:
        """Caches of runs that finished while the controller was down."""
        running = {r.id for r in db.list_runs(conn, statuses=[RunStatus.RUNNING], limit=1000)}
        root = _k8s.run_cache(self.cfg, 0).parent
        for path in root.iterdir() if root.is_dir() else ():
            if path.name.isdigit() and int(path.name) not in running:
                _k8s.remove_run_cache(self.cfg, int(path.name))

    def _remove_stale_worktrees(self, conn: sqlite3.Connection) -> None:
        """Worktrees with no run on them: of runs that finished while the controller was
        down, or from before runs removed their worktree when they finished."""
        running = db.list_runs(conn, statuses=[RunStatus.RUNNING], limit=1000)
        busy = {(r.repo, r.number) for r in running}
        root = self.cfg.cluster.data_dir / "worktrees"
        for repo_dir in root.glob("*/*") if root.is_dir() else ():
            repo = f"{repo_dir.parent.name}/{repo_dir.name}"
            for path in repo_dir.iterdir():
                if path.name.isdigit() and (repo, int(path.name)) not in busy:
                    _k8s.remove_worktree(self.cfg, repo, int(path.name))

    def _delete_orphan_sandboxes(self) -> None:
        # Nobody waits on sandbox or deps Jobs from before the restart.
        for role in ("sandbox", "deps"):
            jobs = self.batch.list_namespaced_job(self._ns, label_selector=_k8s.selector(role))
            for job in jobs.items:
                try:
                    self.batch.delete_namespaced_job(
                        job.metadata.name, self._ns, propagation_policy="Background"
                    )
                except ApiException as e:
                    log.warning("deleting %s Job %s failed: %s", role, job.metadata.name, e)

    def run_forever(self, stop: threading.Event, interval_s: float = 5) -> None:
        """Loop collect_finished + start_ready until stop is set; never raises."""
        while not stop.is_set():
            try:
                self.collect_finished()
                self.start_ready()
            except Exception:
                log.exception("launcher tick failed")
            stop.wait(interval_s)
