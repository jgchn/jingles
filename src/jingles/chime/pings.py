"""Immediate pings about my PRs (owner: chime). DESIGN.md 5.1.

The state machine decides when my PR is ready to merge, rejected by the reviewer, or its
fixer loop is blocked, and calls Pinger.ping (a types.NotifyFn). During quiet hours the
ping is held: it isn't sent, and the next digest's "Your PRs" section shows the same
state. Unlike alerts, pings aren't rate-limited. Never raises: a ping that can't be sent
is logged.
"""

import logging
from datetime import datetime

from jingles.chime.sender import Sender
from jingles.config import Config
from jingles.types import utcnow

log = logging.getLogger(__name__)


def in_quiet_hours(cfg: Config, now: datetime) -> bool:
    """True if now falls in slack.quiet_hours (local time; the window may wrap midnight)."""
    window = cfg.slack.quiet_window()
    if window is None:
        return False
    start, end = window
    local = now.astimezone(cfg.tz).time()
    return start <= local < end if start <= end else local >= start or local < end


class Pinger:
    def __init__(self, cfg: Config, sender: Sender) -> None:
        self._cfg = cfg
        self._sender = sender

    def ping(self, message: str, now: datetime | None = None) -> None:
        now = now or utcnow()
        if in_quiet_hours(self._cfg, now):
            log.info("quiet hours, leaving it to the digest: %s", message)
            return
        try:
            self._sender.send(message)
        except Exception:
            log.exception("could not send ping: %s", message)
