"""controller.main wires everything, serves /healthz, and exits cleanly on SIGTERM."""

import os
import signal
import socket
import threading
import time

import httpx

from conftest import FakeGitHub
from jingles import controller
from jingles.config import Config
from test_jobs_launcher import FakeBatch


def _free_port() -> int:
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def test_main_serves_health_and_stops_on_sigterm(cfg: Config, monkeypatch) -> None:
    web, sandbox = _free_port(), _free_port()
    cluster = cfg.cluster.model_copy(update={"web_port": web, "sandbox_api_port": sandbox})
    cfg = cfg.model_copy(update={"cluster": cluster})
    for name in ("GITHUB_TOKEN", "LITELLM_KEY", "SLACK_BOT_TOKEN", "SLACK_APP_TOKEN"):
        monkeypatch.setenv(name, "dummy")
    dms: list[str] = []
    monkeypatch.setattr(controller.config, "load_config", lambda: cfg)
    monkeypatch.setattr(controller.kube_config, "load_incluster_config", lambda: None)
    monkeypatch.setattr(controller.client, "BatchV1Api", FakeBatch)
    monkeypatch.setattr(controller.client, "CoreV1Api", lambda: None)
    monkeypatch.setattr(controller, "GitHubClient", lambda token, owner: FakeGitHub())
    monkeypatch.setattr(controller.ChimeApp, "start", lambda self: None)
    monkeypatch.setattr(
        controller.ChimeApp, "send_dm", lambda self, text, blocks=None: dms.append(text)
    )

    health: list[str] = []

    def probe_then_terminate() -> None:
        deadline = time.monotonic() + 20
        while time.monotonic() < deadline:
            try:
                health.append(httpx.get(f"http://127.0.0.1:{web}/healthz").text)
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
    assert health == ["ok"]
    assert not dms  # nothing alerted on a clean start
    assert cfg.cluster.db_path.exists()
