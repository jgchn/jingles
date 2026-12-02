"""Fires the 8 AM digest in cfg.timezone, DST-aware, every day (owner: chime). DESIGN.md 5.1."""

import logging
import threading
from collections.abc import Callable
from datetime import UTC, date, datetime, timedelta

from jingles import db
from jingles.config import Config
from jingles.types import utcnow

log = logging.getLogger(__name__)

MAX_SLEEP_S = 60.0  # wake at least every minute so clock jumps can't delay a digest long
RETRY_AFTER = timedelta(minutes=15)  # after a failed scheduled digest


def next_digest_at(cfg: Config, after: datetime) -> datetime:
    """Next digest.time in cfg.tz strictly after `after`, returned in UTC."""
    local_day = after.astimezone(cfg.tz).date()
    slot = _slot(cfg, local_day)
    return slot if slot > after else _slot(cfg, local_day + timedelta(days=1))


def last_digest_slot(cfg: Config, now: datetime) -> datetime:
    """The most recent digest.time in cfg.tz at or before now, in UTC."""
    local_day = now.astimezone(cfg.tz).date()
    slot = _slot(cfg, local_day)
    return slot if slot <= now else _slot(cfg, local_day - timedelta(days=1))


def _slot(cfg: Config, day: date) -> datetime:
    # Wall-clock combine (not UTC arithmetic) is what keeps 8 AM local across DST.
    return datetime.combine(day, cfg.digest.time, tzinfo=cfg.tz).astimezone(UTC)


class Scheduler:
    def __init__(self, cfg: Config, fire_digest: Callable[[datetime], None]) -> None:
        """fire_digest(now) is bound by the controller to send_digest(..., scheduled=True)."""
        self.cfg = cfg
        self._fire_digest = fire_digest

    def run_forever(self, stop: threading.Event) -> None:
        """Sleep until each next_digest_at and fire; a digest missed while the controller
        was down (KV_LAST_DIGEST_AT before today's slot) fires once at startup. A failed
        digest is retried every RETRY_AFTER until it succeeds or the next slot comes."""
        now = utcnow()
        due = now if self.missed_digest(now) else next_digest_at(self.cfg, now)
        while not stop.is_set():
            while (left := (due - utcnow()).total_seconds()) > 0:
                if stop.wait(min(left, MAX_SLEEP_S)):
                    return
            now = utcnow()
            next_slot = next_digest_at(self.cfg, now)
            due = next_slot if self._fire(now) else min(now + RETRY_AFTER, next_slot)

    def missed_digest(self, now: datetime) -> bool:
        """True if a scheduled digest ran before but not since the latest slot.

        A fresh install (no digest ever) waits for the next slot instead of firing.
        """
        conn = db.connect(self.cfg.cluster.db_path)
        try:
            last = db.get_kv_time(conn, db.KV_LAST_DIGEST_AT)
        finally:
            conn.close()
        return last is not None and last < last_digest_slot(self.cfg, now)

    def _fire(self, now: datetime) -> bool:
        """True if the digest went out. A failure must not kill the scheduler; the window
        stays put, so the retry (or tomorrow's digest) still covers the same items."""
        try:
            self._fire_digest(now)
        except Exception:
            log.exception("scheduled digest failed")
            return False
        return True
