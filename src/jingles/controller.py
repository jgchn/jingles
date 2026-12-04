"""Controller entrypoint (owner: integrator).

Wires everything in one process: load_config, db.connect (schema), GitHubClient (the
only holder of the read/write token: it puts reviews on GitHub, and settles drafts a
crash left mid-post with posting.reconcile_posting), JobLauncher (on_finished bound to
statemachine.on_run_finished; mirrors synced with jobs.mirror; fixer runs' commits and
replies applied with fixing.apply_fix), Alerter, Pinger (my PRs' ready, rejected, and
blocked pings, held in quiet hours), Poller (with the control issue, read with the
read-only token by its own GitHubClient, with assigner.enabled the Assigner, and with
ci_approver.enabled the CIApprover, which /approveci on the control issue also reaches,
and with issues.enabled the IssueWatcher; issue runs' context and decisions go through
issues.write_issue_context and issue_actions.apply_issue),
digest Scheduler, the Slack sender (slack.mode: a WebhookSender, or ChimeApp over Socket
Mode, whose slack_bolt is imported only in app mode), /healthz on cluster.health_port for
the kubelet probes, and the sandbox API on cluster.sandbox_api_port (agent pods only).
Nothing else accepts inbound traffic. Background loops run in threads sharing one stop
Event; SIGTERM sets it. If any loop dies, the process exits nonzero so Kubernetes
restarts it.
"""

import logging
import os
import signal
import threading
from collections.abc import Callable, Mapping
from datetime import datetime

import httpx
import uvicorn
from fastapi import FastAPI
from fastapi.responses import PlainTextResponse
from kubernetes import client
from kubernetes import config as kube_config

from jingles import config, db, fixing, issue_actions, issues, posting, statemachine
from jingles.assigner import Assigner
from jingles.chime.alerts import Alerter
from jingles.chime.digest import deliver_digest
from jingles.chime.llm import LLMClient
from jingles.chime.pings import Pinger
from jingles.chime.scheduler import Scheduler
from jingles.chime.sender import Sender, WebhookSender
from jingles.ci_approver import CIApprover
from jingles.control import ControlIssue
from jingles.github import GitHubClient
from jingles.jobs import mirror, sandbox_api
from jingles.jobs.claude_config import ClaudeConfigSync
from jingles.jobs.launcher import JobLauncher
from jingles.poller import Poller
from jingles.types import AlertKind, RunResult, RunStatus, utcnow

log = logging.getLogger("jingles.controller")


def health_app() -> FastAPI:
    """Only /healthz, for the kubelet probes; it serves no data."""
    app = FastAPI(docs_url=None, redoc_url=None, openapi_url=None)

    @app.get("/healthz")
    def healthz() -> PlainTextResponse:
        return PlainTextResponse("ok")

    return app


def control_github(
    cfg: config.Config, env: Mapping[str, str], http: httpx.Client | None = None
) -> GitHubClient:
    """The control issue's client: the read-only token, so its conditional reads (one a
    poll cycle) are free when nothing changed, where anonymous ones would use up the
    60-an-hour limit of the cluster's IP. Its own httpx client and max_wait_s=0, so a
    rate limit there fails the read at once instead of stalling the poll cycle; without
    the token it reads anonymously."""
    token = env.get(config.ENV_GITHUB_READ_TOKEN) or None
    http = http or httpx.Client(timeout=30)
    return GitHubClient(token, owner=cfg.owner, http=http, max_wait_s=0)


def main() -> int:
    logging.basicConfig(level=logging.INFO, format="%(asctime)s %(levelname)s %(name)s %(message)s")
    cfg = config.load_config()
    env = os.environ
    db_path = cfg.cluster.db_path
    db.connect(db_path).close()  # create or migrate the schema before any thread opens it

    kube_config.load_incluster_config()
    batch, core = client.BatchV1Api(), client.CoreV1Api()
    token = env[config.ENV_GITHUB_TOKEN]
    github = GitHubClient(token, owner=cfg.owner)
    llm = LLMClient(cfg, env[config.ENV_LITELLM_KEY])

    # The Alerter DMs through the sender, and app mode's sender alerts through the Alerter.
    def alert(kind: AlertKind, message: str) -> None:
        alerter.send_alert(kind, message)

    chime = None
    if cfg.slack.mode == "app":
        from jingles.chime.app import ChimeApp  # slack_bolt and Socket Mode: app mode only

        bot_token, app_token = env[config.ENV_SLACK_BOT_TOKEN], env[config.ENV_SLACK_APP_TOKEN]
        chime = ChimeApp(cfg, db_path, bot_token, app_token, llm, alert)
    sender: Sender = chime or WebhookSender(env[config.ENV_SLACK_WEBHOOK_URL])
    alerter = Alerter(db_path, sender)
    pinger = Pinger(cfg, sender)

    def send_digest(now: datetime, *, scheduled: bool) -> None:
        deliver_digest(db_path, cfg, llm, sender, now, scheduled=scheduled, alert=alert)

    def on_finished(run: db.RunRecord, result: RunResult) -> None:
        conn = db.connect(db_path)
        try:
            now = utcnow()
            statemachine.on_run_finished(conn, cfg, run, result, launcher, alert, now, pinger.ping)
        finally:
            conn.close()

    launcher = JobLauncher(
        cfg,
        db_path,
        batch,
        core,
        on_finished=on_finished,
        alert=alert,
        github=github,
        sync_mirror=lambda repo: mirror.sync_mirror(cfg, repo, token),
        apply_fix=lambda run, result: fixing.apply_fix(cfg, github, token, run, result),
        issue_context=lambda conn, run, run_dir: issues.write_issue_context(
            conn, cfg, github, run, run_dir, utcnow()
        ),
        apply_issue=lambda conn, run, result: issue_actions.apply_issue(
            conn, cfg, github, token, launcher, run, result, pinger.ping
        ),
    )
    launcher.reconcile()
    conn = db.connect(db_path)
    try:
        posting.reconcile_posting(conn, github, utcnow())
    finally:
        conn.close()

    def sync(repo: str) -> None:
        mirror.sync_mirror(cfg, repo, token)

    assigner = Assigner(cfg, github, llm, sync, alert) if cfg.assigner.enabled else None
    ci_approver = None
    if cfg.ci_approver.enabled:
        ci_approver = CIApprover(cfg, github, llm, sync, alert, pinger.ping)
    control = ControlIssue(
        cfg,
        control_github(cfg, env),
        launcher,
        notify=sender.send,
        send_digest_now=lambda: send_digest(utcnow(), scheduled=False),
        approve_ci=ci_approver.approve_command if ci_approver else None,
    )
    watcher = issues.IssueWatcher(cfg, github, launcher, alert) if cfg.issues.enabled else None
    poller = Poller(
        cfg, db_path, github, launcher, alert, control, pinger.ping, assigner, ci_approver, watcher
    )
    scheduler = Scheduler(cfg, lambda now: send_digest(now, scheduled=True))

    def pinned_configs() -> set[str]:
        conn = db.connect(db_path)
        try:
            active = db.list_runs(conn, statuses=[RunStatus.QUEUED, RunStatus.RUNNING], limit=1000)
        finally:
            conn.close()
        return {r.config_sha for r in active if r.config_sha}

    sync = ClaudeConfigSync(cfg, alert, in_use=pinned_configs)

    servers = [
        uvicorn.Server(uvicorn.Config(app, host="0.0.0.0", port=port, log_level="warning"))
        for app, port in [
            (health_app(), cfg.cluster.health_port),
            (sandbox_api.create_app(cfg, db_path, batch, core), cfg.cluster.sandbox_api_port),
        ]
    ]

    stop = threading.Event()
    failed = threading.Event()

    def guarded(name: str, target: Callable[[], None], required: bool = True) -> threading.Thread:
        def run() -> None:
            try:
                target()
            except BaseException:
                log.exception("%s crashed", name)
                failed.set()
            else:
                if required and not stop.is_set():
                    log.error("%s exited", name)
                    failed.set()
            if failed.is_set():
                stop.set()

        return threading.Thread(target=run, name=name, daemon=True)

    threads = [
        guarded("launcher", lambda: launcher.run_forever(stop)),
        guarded("poller", lambda: poller.run_forever(stop)),
        guarded("scheduler", lambda: scheduler.run_forever(stop)),
        guarded("claude-config", lambda: sync.run_forever(stop), required=False),  # no repo set
        *(guarded(f"http-{s.config.port}", s.run) for s in servers),
    ]
    signal.signal(signal.SIGTERM, lambda *_: stop.set())
    signal.signal(signal.SIGINT, lambda *_: stop.set())
    for t in threads:
        t.start()
    if chime:
        chime.start()
    log.info("controller started (Slack %s mode)", cfg.slack.mode)

    while not stop.wait(1):  # a timed wait lets the signal handlers run promptly
        pass
    log.info("shutting down")
    if chime:
        chime.stop()
    for s in servers:
        s.should_exit = True
    for t in threads:
        t.join(timeout=10)
    return 1 if failed.is_set() else 0
