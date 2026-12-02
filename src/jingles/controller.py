"""Controller entrypoint (owner: integrator).

Wires everything in one process: load_config, db.connect (schema), GitHubClient (the
only holder of the read/write token: it posts reviews, and settles drafts a crash left
mid-post with posting.reconcile_posting), JobLauncher (on_finished bound to
statemachine.on_run_finished; mirrors synced with jobs.mirror), Alerter, Poller, digest
Scheduler, ChimeApp, the status page on 127.0.0.1:cluster.web_port (reachable only
through the oauth-proxy sidecar, whose /healthz on 4180 is the probe), and the sandbox
API on cluster.sandbox_api_port. Background loops run
in threads sharing one stop Event; SIGTERM sets it. If any loop dies, the process exits
nonzero so Kubernetes restarts it.
"""

import logging
import os
import signal
import threading
from collections.abc import Callable

import uvicorn
from kubernetes import client
from kubernetes import config as kube_config

from jingles import config, db, posting, statemachine
from jingles.chime.alerts import Alerter
from jingles.chime.app import ChimeApp
from jingles.chime.llm import LLMClient
from jingles.chime.scheduler import Scheduler
from jingles.github import GitHubClient
from jingles.jobs import mirror, sandbox_api
from jingles.jobs.claude_config import ClaudeConfigSync
from jingles.jobs.launcher import JobLauncher
from jingles.poller import Poller
from jingles.types import RunResult, RunStatus, utcnow
from jingles.web.app import create_app

log = logging.getLogger("jingles.controller")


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

    # Alerter DMs through chime, and chime alerts through the Alerter.
    alerter = Alerter(db_path, lambda text, blocks=None: chime.send_dm(text, blocks))
    alert = alerter.send_alert
    chime = ChimeApp(
        cfg, db_path, env[config.ENV_SLACK_BOT_TOKEN], env[config.ENV_SLACK_APP_TOKEN], llm, alert
    )

    def on_finished(run: db.RunRecord, result: RunResult) -> None:
        conn = db.connect(db_path)
        try:
            statemachine.on_run_finished(conn, cfg, run, result, launcher, alert, utcnow())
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
    )
    launcher.reconcile()
    conn = db.connect(db_path)
    try:
        posting.reconcile_posting(conn, github, utcnow())
    finally:
        conn.close()
    poller = Poller(cfg, db_path, github, launcher, alert)
    scheduler = Scheduler(cfg, lambda now: chime.send_digest(now, scheduled=True))

    def pinned_configs() -> set[str]:
        conn = db.connect(db_path)
        try:
            active = db.list_runs(conn, statuses=[RunStatus.QUEUED, RunStatus.RUNNING], limit=1000)
        finally:
            conn.close()
        return {r.config_sha for r in active if r.config_sha}

    sync = ClaudeConfigSync(cfg, alert, in_use=pinned_configs)

    servers = [
        uvicorn.Server(uvicorn.Config(app, host=host, port=port, log_level="warning"))
        for app, host, port in [
            # The status page trusts the identity header, so only the sidecar may reach it.
            (create_app(cfg, db_path, github, launcher), "127.0.0.1", cfg.cluster.web_port),
            (
                sandbox_api.create_app(cfg, db_path, batch, core),
                "0.0.0.0",
                cfg.cluster.sandbox_api_port,
            ),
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
    chime.start()
    log.info("controller started")

    while not stop.wait(1):  # a timed wait lets the signal handlers run promptly
        pass
    log.info("shutting down")
    chime.stop()
    for s in servers:
        s.should_exit = True
    for t in threads:
        t.join(timeout=10)
    return 1 if failed.is_set() else 0
