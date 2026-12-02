"""Alerts, /pr commands, and the Slack app with a fake Slack client."""

from datetime import timedelta

import pytest

from conftest import NOW, OWNER, REPO, FakeLLM, FakeSender, add_finished_run, add_pr
from jingles import db
from jingles.chime import alerts as alerts_mod
from jingles.chime.alerts import Alerter
from jingles.chime.app import ChimeApp
from jingles.chime.commands import REFUSAL, handle_command
from jingles.types import (
    AlertKind,
    Outcome,
    ReviewPayload,
    RunKind,
    RunRequest,
    RunResult,
    Trigger,
)

ME = "U0XXXXXXX"  # slack.dm_user in config.example.yaml


class FakeSlackClient:
    def __init__(self) -> None:
        self.posts: list[dict] = []

    def chat_postMessage(self, **kwargs) -> dict:
        self.posts.append(kwargs)
        return {"ok": True}


# --- alerts --------------------------------------------------------------------------


def test_alert_rate_limited_per_kind_per_hour(db_path, monkeypatch):
    clock = [NOW]
    monkeypatch.setattr(alerts_mod, "utcnow", lambda: clock[0])
    sender = FakeSender(rich=False)
    alerter = Alerter(db_path, sender)

    alerter.send_alert(AlertKind.GITHUB_AUTH, "401 from GitHub")
    alerter.send_alert(AlertKind.GITHUB_AUTH, "401 again")
    alerter.send_alert(AlertKind.BUDGET, "$20 reached")
    clock[0] = NOW + timedelta(minutes=59)
    alerter.send_alert(AlertKind.GITHUB_AUTH, "still 401")
    clock[0] = NOW + timedelta(hours=1)
    alerter.send_alert(AlertKind.GITHUB_AUTH, "401 an hour later")

    sent = sender.texts
    assert len(sent) == 3
    assert "GitHub auth failing" in sent[0] and "401 from GitHub" in sent[0]
    assert "$20 reached" in sent[1] and "401 an hour later" in sent[2]


def test_alert_never_raises_and_retries_after_failed_send(db_path):
    calls = []

    class Flaky(FakeSender):
        def send(self, text, blocks=None):
            calls.append(text)
            if len(calls) == 1:
                raise RuntimeError("slack down")

    alerter = Alerter(db_path, Flaky())
    alerter.send_alert(AlertKind.LITELLM, "proxy 502")
    alerter.send_alert(AlertKind.LITELLM, "proxy 502")
    assert len(calls) == 2  # the failed send didn't stamp the rate limit


# --- commands ------------------------------------------------------------------------


def _cmd(conn, cfg, text, user=ME, digest=None):
    return handle_command(conn, cfg, user, text, send_digest_now=digest or (lambda: None), now=NOW)


def test_only_owner_may_run_commands(conn, cfg):
    assert _cmd(conn, cfg, "pause", user="U0OTHER") == REFUSAL
    assert not db.is_paused(conn)


def test_pause_resume(conn, cfg):
    assert "Paused" in _cmd(conn, cfg, "pause")
    assert db.is_paused(conn)
    assert "Resumed" in _cmd(conn, cfg, "/pr resume")
    assert not db.is_paused(conn)


def test_status_counts_and_spend(conn, cfg):
    req = RunRequest(REPO, 1, RunKind.REVIEWER, Trigger.NEW_PR, "a" * 40, "manual")
    running = db.create_run(conn, req, "m", NOW)
    db.mark_run_started(conn, running, "job", NOW)
    db.create_run(conn, req, "m", NOW)
    done = db.create_run(conn, req, "m", NOW)
    db.finish_run(conn, RunResult(done, True, Outcome.READY, cost_usd=2.5), NOW)
    old = db.create_run(conn, req, "m", NOW)  # finished before local midnight
    db.finish_run(conn, RunResult(old, True, cost_usd=9.0), NOW - timedelta(hours=10))
    db.set_paused(conn, True)

    reply = _cmd(conn, cfg, "status")
    assert reply == "Paused: 1 active, 1 queued runs. $2.50 spent today (daily cap $20.00)."


def test_status_for_pr(conn, cfg):
    add_pr(conn, 1234, round_count=2)
    run = add_finished_run(conn, 1234, Outcome.CONTINUE, "2 blocking")
    conn.execute("UPDATE runs SET transcript_path='/data/runs/x' WHERE id=?", (run,))
    conn.commit()
    url = f"<https://github.com/{REPO}/pull/1234|{REPO}#1234>"
    reply = _cmd(conn, cfg, f"status {url}")
    assert "State: WAITING" in reply
    assert "Last verdict: CONTINUE (2 blocking)" in reply
    assert "Fixer rounds: 2/5" in reply
    assert "Last run: reviewer succeeded, Wed Dec 2 8:00 AM EST" in reply
    assert f"Transcript: `deploy/transcript.sh {run}`" in reply
    assert "Draft waiting on GitHub" not in reply
    db.create_draft(conn, run, REPO, 1234, ReviewPayload("a" * 40, "body"), NOW)
    reply = _cmd(conn, cfg, f"status {url}")
    assert f"Draft waiting on GitHub: https://github.com/{REPO}/pull/1234" in reply


def test_status_for_unknown_or_bad_url(conn, cfg):
    assert "not tracking" in _cmd(conn, cfg, f"status https://github.com/{REPO}/pull/9")
    assert "Usage" in _cmd(conn, cfg, "status nope")


def test_digest_command_and_unavailable(conn, cfg):
    calls = []
    assert "sent" in _cmd(conn, cfg, "digest", digest=lambda: calls.append(1))
    assert calls == [1]
    assert "isn't available yet" in _cmd(conn, cfg, "review https://x")
    assert "Commands:" in _cmd(conn, cfg, "")
    assert "don't know" in _cmd(conn, cfg, "dance")


# --- app -----------------------------------------------------------------------------


@pytest.fixture
def chime(cfg, db_path):
    app = ChimeApp(cfg, db_path, "xoxb-test", "xapp-test", FakeLLM(cfg))
    app._client = FakeSlackClient()
    return app


def test_send_dm_goes_to_owner(chime):
    assert chime.rich
    chime.send("hi", [{"type": "section"}])
    assert chime._client.posts == [{"channel": ME, "text": "hi", "blocks": [{"type": "section"}]}]


def test_slash_command_replies_ephemeral(chime, db_path):
    acks, replies = [], []
    chime._on_command(
        lambda: acks.append(1),
        {"user_id": ME, "text": "pause"},
        lambda **kw: replies.append(kw),
    )
    assert acks == [1]
    assert replies[0]["response_type"] == "ephemeral" and "Paused" in replies[0]["text"]
    assert db.is_paused(db.connect(db_path))

    chime._on_command(
        lambda: None, {"user_id": "U0OTHER", "text": "resume"}, lambda **kw: replies.append(kw)
    )
    assert replies[1] == {"text": REFUSAL, "response_type": "ephemeral"}
    assert chime._client.posts == []  # nothing visible anywhere


def test_dm_digest_command_sends_digest_without_moving_window(chime, db_path):
    add_pr(db.connect(db_path), 1, author=OWNER)
    chime._on_message({"channel_type": "im", "user": ME, "text": "digest"})
    texts = [p["text"] for p in chime._client.posts]
    assert len(texts) == 2 and "Your PRs (1)" in texts[0] and texts[1] == "Digest sent to your DM."
    assert all(p["channel"] == ME for p in chime._client.posts)
    assert db.get_kv_time(db.connect(db_path), db.KV_LAST_DIGEST_AT) is None


def test_dm_from_others_and_bot_echoes_ignored(chime):
    chime._on_message({"channel_type": "im", "user": "U0OTHER", "text": "status"})
    chime._on_message({"channel_type": "im", "user": ME, "bot_id": "B1", "text": "x"})
    chime._on_message({"channel_type": "channel", "user": ME, "text": "status"})
    assert chime._client.posts == []


class FlakyHandler:
    def __init__(self, attempts: list[str], fail: bool) -> None:
        self.attempts, self.fail = attempts, fail

    def connect(self) -> None:
        self.attempts.append("fail" if self.fail else "ok")
        if self.fail:
            raise ConnectionError("slack down")

    def close(self) -> None:
        self.attempts.append("closed")


def test_connect_retries_with_backoff(chime):
    attempts, waits = [], []
    chime._new_handler = lambda: FlakyHandler(attempts, fail=len(attempts) < 3)
    chime._wait = lambda s: waits.append(s) or False
    chime.start()
    chime._connector.join(timeout=5)
    assert attempts == ["fail", "fail", "fail", "ok"]
    assert waits == [5.0, 10.0, 20.0]
    chime.stop()
    assert attempts[-1] == "closed"


def test_stop_ends_connect_retries(chime):
    attempts = []
    chime._new_handler = lambda: FlakyHandler(attempts, fail=True)
    chime.start()
    chime.stop()
    assert not chime._connector.is_alive() and chime._handler is None
