"""controller.main wires everything, serves only /healthz and the sandbox API, and exits
cleanly on SIGTERM."""

import os
import signal
import socket
import subprocess
import sys
import threading
import time

import httpx
import pytest

from conftest import FakeGitHub, FakeSender
from jingles import controller
from jingles.config import Config
from test_jobs_launcher import FakeBatch


def _free_port() -> int:
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


WEBHOOK_URL = "https://hooks.slack.com/triggers/T0TEST/1/dummy"


@pytest.mark.parametrize("mode", ["webhook", "app"])
def test_main_serves_health_and_stops_on_sigterm(cfg: Config, monkeypatch, mode: str) -> None:
    health_port, sandbox = _free_port(), _free_port()
    cluster = cfg.cluster.model_copy(
        update={"health_port": health_port, "sandbox_api_port": sandbox}
    )
    slack = cfg.slack.model_copy(update={"mode": mode})
    cfg = cfg.model_copy(update={"cluster": cluster, "slack": slack})
    for name in ("GITHUB_TOKEN", "LITELLM_KEY", "SLACK_BOT_TOKEN", "SLACK_APP_TOKEN"):
        monkeypatch.setenv(name, "dummy")
    monkeypatch.setenv("GITHUB_READ_TOKEN", "ro")
    monkeypatch.setenv("SLACK_WEBHOOK_URL", WEBHOOK_URL)
    monkeypatch.setattr(controller.config, "load_config", lambda: cfg)
    monkeypatch.setattr(controller.kube_config, "load_incluster_config", lambda: None)
    monkeypatch.setattr(controller.client, "BatchV1Api", FakeBatch)
    monkeypatch.setattr(controller.client, "CoreV1Api", lambda: None)
    clients: list[str | None] = []

    def github_client(token, *, owner, **kwargs):
        clients.append(token)
        return FakeGitHub()

    monkeypatch.setattr(controller, "GitHubClient", github_client)
    sender, started = FakeSender(rich=mode == "app"), []
    monkeypatch.setattr(controller, "WebhookSender", lambda url: sender)
    if mode == "webhook":
        monkeypatch.setitem(sys.modules, "jingles.chime.app", None)  # any import fails
    else:
        from jingles.chime.app import ChimeApp

        monkeypatch.setattr(ChimeApp, "start", lambda self: started.append(1))
        monkeypatch.setattr(ChimeApp, "send", lambda self, text, blocks=None: sender.send(text))

    health: list[str] = []

    def probe_then_terminate() -> None:
        deadline = time.monotonic() + 20
        while time.monotonic() < deadline:
            try:
                base = f"http://127.0.0.1:{health_port}"
                health.extend(
                    [httpx.get(f"{base}/healthz").text, httpx.get(f"{base}/").status_code]
                )
                break
            except httpx.TransportError:
                time.sleep(0.1)
        if signal.getsignal(signal.SIGTERM) is not handlers[signal.SIGTERM]:  # main's handler
            os.kill(os.getpid(), signal.SIGTERM)

    handlers = {s: signal.getsignal(s) for s in (signal.SIGTERM, signal.SIGINT)}
    prober = threading.Thread(target=probe_then_terminate)
    try:
        prober.start()
        assert controller.main() == 0
    finally:
        prober.join()
        for s, h in handlers.items():
            signal.signal(s, h)
    assert health == ["ok", 404]  # nothing but /healthz
    assert clients == ["dummy", "ro"]  # the control issue is read with the read-only token
    assert not sender.sent  # nothing alerted on a clean start
    assert started == ([1] if mode == "app" else [])  # Socket Mode only in app mode
    assert cfg.cluster.db_path.exists()


def test_controller_module_does_not_load_slack_bolt() -> None:
    code = "import sys, jingles.controller; assert 'slack_bolt' not in sys.modules"
    subprocess.run([sys.executable, "-c", code], check=True, timeout=60)


@pytest.mark.parametrize(("env", "auth"), [({"GITHUB_READ_TOKEN": "ro"}, "Bearer ro"), ({}, None)])
def test_control_issue_is_read_with_the_read_only_token(cfg: Config, env, auth) -> None:
    seen: list[str | None] = []

    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(request.headers.get("Authorization"))
        return httpx.Response(200, json=[])

    http = httpx.Client(transport=httpx.MockTransport(handler))
    gh = controller.control_github(cfg, {"GITHUB_TOKEN": "rw", **env}, http=http)
    assert gh.list_issue_comments("jgchn/jingles", 1) == []
    assert seen == [auth]
