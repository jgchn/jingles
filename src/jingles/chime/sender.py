"""How Chime's DMs reach me (owner: chime). DESIGN.md 5.

Sender is the one interface the digest, alerts, and command replies use. App mode's
ChimeApp sends Block Kit through the bot token; webhook mode's WebhookSender posts
plain text to a Slack Workflow Builder webhook trigger, which DMs it to me.

The webhook URL is a credential (anyone holding it can message me), so it never
appears in a log line, an alert, or an exception message.
"""

import logging
import time
from collections.abc import Callable
from typing import Protocol
from urllib.parse import urlsplit

import httpx

from jingles.config import check_webhook_url

log = logging.getLogger(__name__)

MESSAGE_LIMIT = 3500  # characters per webhook message, well under Slack's limits
TRIES = 4
BACKOFF_S = 2.0  # first wait between tries, doubled after each
MAX_WAIT_S = 60.0  # cap on a server-requested Retry-After
REDACTED = "<webhook url>"
LABEL_ROOM = len("(99/99) ")


class Sender(Protocol):
    rich: bool  # True: shows Block Kit and <url|label> links; False: plain text only

    def send(self, text: str, blocks: list[dict] | None = None) -> None:
        """DM me. Raises if the message couldn't be delivered."""


class WebhookError(RuntimeError):
    """A webhook send failed. The message never contains the URL."""


def _redact(text: str, url: str) -> str:
    # The path alone (e.g. in an httpx URL error) is as secret as the whole URL.
    text, path = text.replace(url, REDACTED), urlsplit(url).path
    return text.replace(path, REDACTED) if len(path) > 1 else text


class _Redact(logging.Filter):
    def __init__(self, url: str) -> None:
        super().__init__()
        self._url = url

    def filter(self, record: logging.LogRecord) -> bool:
        msg = record.getMessage()
        if (clean := _redact(msg, self._url)) != msg:
            record.msg, record.args = clean, None
        return True


class WebhookSender:
    """POSTs {"message": text} to a Workflow Builder trigger, split into labeled parts."""

    rich = False

    def __init__(
        self,
        url: str,
        *,
        client: httpx.Client | None = None,
        sleep: Callable[[float], None] = time.sleep,
    ) -> None:
        self._url = check_webhook_url(url)
        self._client = client or httpx.Client(timeout=30)
        self._sleep = sleep
        # httpx logs every request URL at INFO; keep the trigger path out of the logs.
        logging.getLogger("httpx").addFilter(_Redact(url))

    def send(self, text: str, blocks: list[dict] | None = None) -> None:
        for part in split_message(text):
            self._post(part)

    def _post(self, text: str) -> None:
        delay = BACKOFF_S
        for attempt in range(1, TRIES + 1):
            try:
                resp = self._client.post(self._url, json={"message": text})
            except httpx.HTTPError as e:
                problem, wait = _redact(f"{type(e).__name__}: {e}", self._url), delay
            else:
                if resp.is_success:
                    return
                problem = f"HTTP {resp.status_code}"
                if resp.status_code != 429 and resp.status_code < 500:
                    raise WebhookError(f"Slack webhook rejected the message ({problem})")
                wait = _retry_after(resp) or delay
            if attempt == TRIES:
                break
            log.warning("Slack webhook failed (%s), retrying in %.0fs", problem, wait)
            self._sleep(wait)
            delay *= 2
        log.error("Slack webhook failed %d times (%s), giving up", TRIES, problem)
        raise WebhookError(f"Slack webhook failed {TRIES} times ({problem})")


def _retry_after(resp: httpx.Response) -> float | None:
    try:
        return min(float(resp.headers["Retry-After"]), MAX_WAIT_S)
    except (KeyError, ValueError):
        return None


def split_message(text: str, limit: int = MESSAGE_LIMIT) -> list[str]:
    """Split on line boundaries into parts of at most `limit` characters, each labeled
    "(i/n) " when there is more than one. A single overlong line is cut."""
    if len(text) <= limit:
        return [text]
    room = limit - LABEL_ROOM
    parts: list[str] = []
    cur = ""
    for line in text.split("\n"):
        while len(line) > room:
            if cur:
                parts.append(cur)
                cur = ""
            parts.append(line[:room])
            line = line[room:]
        if cur and len(cur) + 1 + len(line) > room:
            parts.append(cur)
            cur = line
        else:
            cur = f"{cur}\n{line}" if cur else line
    if cur:
        parts.append(cur)
    return [f"({i}/{len(parts)}) {p}" for i, p in enumerate(parts, 1)]
