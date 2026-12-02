"""Webhook mode: the Workflow Builder sender, message splitting, and config checks."""

import json
import logging

import httpx
import pytest
from pydantic import ValidationError

from jingles.chime.sender import MESSAGE_LIMIT, WebhookError, WebhookSender, split_message
from jingles.config import SlackConfig, check_webhook_url

URL = "https://hooks.slack.com/triggers/T0TEST/123/SECRETPATH"


def _sender(handler, sleeps: list[float] | None = None) -> WebhookSender:
    client = httpx.Client(transport=httpx.MockTransport(handler))
    return WebhookSender(URL, client=client, sleep=(sleeps if sleeps is not None else []).append)


def _ok(seen: list[httpx.Request]):
    def handler(request: httpx.Request) -> httpx.Response:
        seen.append(request)
        return httpx.Response(200, json={"ok": True})

    return handler


def test_posts_message_variable_as_json() -> None:
    seen: list[httpx.Request] = []
    _sender(_ok(seen)).send("hello *there*", [{"type": "section"}])  # blocks are ignored
    [req] = seen
    assert req.method == "POST" and str(req.url) == URL
    assert json.loads(req.content) == {"message": "hello *there*"}


def test_long_message_split_on_lines_in_order() -> None:
    lines = [f"line {i:04d} " + "x" * 90 for i in range(100)]  # about 10,000 characters
    seen: list[httpx.Request] = []
    _sender(_ok(seen)).send("\n".join(lines))
    parts = [json.loads(r.content)["message"] for r in seen]
    assert len(parts) == 3
    assert [p.split(" ", 1)[0] for p in parts] == ["(1/3)", "(2/3)", "(3/3)"]
    assert all(len(p) <= MESSAGE_LIMIT for p in parts)
    rejoined = "\n".join(p.split(" ", 1)[1] for p in parts)
    assert rejoined.splitlines() == lines  # no line was cut, nothing reordered


def test_short_message_has_no_label_and_overlong_line_is_cut() -> None:
    assert split_message("short") == ["short"]
    parts = split_message("y" * 8000)
    assert len(parts) == 3 and all(len(p) <= MESSAGE_LIMIT for p in parts)
    assert "".join(p.split(" ", 1)[1] for p in parts) == "y" * 8000


def test_retries_429_and_5xx_respecting_retry_after() -> None:
    replies = iter([httpx.Response(429, headers={"Retry-After": "7"}), httpx.Response(503)])

    def handler(request: httpx.Request) -> httpx.Response:
        return next(replies, httpx.Response(200))

    sleeps: list[float] = []
    _sender(handler, sleeps).send("hi")
    assert sleeps == [7.0, 4.0]  # Retry-After, then the doubled backoff


def test_gives_up_after_a_few_tries_without_leaking_url(caplog) -> None:
    calls = []

    def handler(request: httpx.Request) -> httpx.Response:
        calls.append(1)
        raise httpx.ConnectError(f"cannot reach {request.url}", request=request)

    caplog.set_level(logging.DEBUG)
    sleeps: list[float] = []
    with pytest.raises(WebhookError) as err:
        _sender(handler, sleeps).send("hi")
    assert len(calls) == 4 and sleeps == [2.0, 4.0, 8.0]
    assert "ConnectError" in str(err.value)
    assert err.value.__cause__ is None and err.value.__context__ is None
    for text in (str(err.value), caplog.text):
        assert "SECRETPATH" not in text and "/triggers/" not in text


def test_client_error_is_not_retried() -> None:
    calls = []

    def handler(request: httpx.Request) -> httpx.Response:
        calls.append(1)
        return httpx.Response(404, text=f"no trigger at {request.url}")

    with pytest.raises(WebhookError, match="HTTP 404") as err:
        _sender(handler).send("hi")
    assert len(calls) == 1 and "SECRETPATH" not in str(err.value)


def test_httpx_request_logs_are_redacted(caplog) -> None:
    caplog.set_level(logging.INFO, logger="httpx")
    _sender(_ok([])).send("hi")
    assert "HTTP Request" in caplog.text  # httpx logged the request...
    assert "SECRETPATH" not in caplog.text and "<webhook url>" in caplog.text  # ...redacted


@pytest.mark.parametrize(
    "url", ["", "http://hooks.slack.com/triggers/x", "https://hooks.slack.com.evil.test/x"]
)
def test_webhook_url_must_be_slack(url: str) -> None:
    with pytest.raises(ValueError, match="must start with https://hooks.slack.com/") as err:
        check_webhook_url(url)
    assert not url or url not in str(err.value)


def test_slack_mode_defaults_to_webhook_and_app_needs_dm_user() -> None:
    assert SlackConfig().mode == "webhook"
    assert SlackConfig(mode="app", dm_user="U1").dm_user == "U1"
    with pytest.raises(ValidationError, match="dm_user is required"):
        SlackConfig(mode="app")
    with pytest.raises(ValidationError):
        SlackConfig(mode="email")
