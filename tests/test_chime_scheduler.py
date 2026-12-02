"""Digest scheduling: DST-aware 8 AM ET, catch-up after downtime."""

import threading
from datetime import UTC, datetime, timedelta

import pytest

from jingles import db
from jingles.chime import scheduler
from jingles.chime.scheduler import Scheduler, last_digest_slot, next_digest_at


def utc(*args) -> datetime:
    return datetime(*args, tzinfo=UTC)


@pytest.mark.parametrize(
    ("after", "expected"),
    [
        (utc(2026, 12, 2, 12, 0), utc(2026, 12, 2, 13, 0)),  # EST: 8 AM = 13:00 UTC
        (utc(2026, 12, 2, 13, 0), utc(2026, 12, 3, 13, 0)),  # strictly after
        (utc(2026, 7, 1, 11, 59), utc(2026, 7, 1, 12, 0)),  # EDT: 8 AM = 12:00 UTC
        # Fall back (Sun Nov 1 2026): Saturday's slot is EDT, Sunday's is EST.
        (utc(2026, 10, 31, 12, 0), utc(2026, 11, 1, 13, 0)),
        # Spring forward (Sun Mar 8 2026): Saturday 8 AM EST, Sunday 8 AM EDT.
        (utc(2026, 3, 7, 13, 0), utc(2026, 3, 8, 12, 0)),
        # Late evening ET is already the next UTC day; still the next local morning.
        (utc(2026, 12, 3, 3, 0), utc(2026, 12, 3, 13, 0)),
    ],
)
def test_next_digest_at_dst(cfg, after, expected):
    assert next_digest_at(cfg, after) == expected


def test_last_digest_slot(cfg):
    assert last_digest_slot(cfg, utc(2026, 12, 2, 13, 0)) == utc(2026, 12, 2, 13, 0)
    assert last_digest_slot(cfg, utc(2026, 12, 2, 12, 59)) == utc(2026, 12, 1, 13, 0)
    assert last_digest_slot(cfg, utc(2026, 11, 1, 12, 30)) == utc(2026, 10, 31, 12, 0)


@pytest.mark.parametrize(
    ("last", "now", "missed"),
    [
        (None, utc(2026, 12, 2, 15, 0), False),  # fresh install waits for the next slot
        (utc(2026, 12, 1, 13, 0), utc(2026, 12, 2, 15, 0), True),  # down at 8 AM today
        (utc(2026, 12, 2, 13, 0), utc(2026, 12, 2, 15, 0), False),  # already sent today
        (utc(2026, 12, 1, 13, 0), utc(2026, 12, 2, 12, 0), False),  # today's slot not yet
    ],
)
def test_missed_digest(cfg, conn, last, now, missed):
    if last:
        db.set_kv_time(conn, db.KV_LAST_DIGEST_AT, last)
    assert Scheduler(cfg, lambda now: None).missed_digest(now) is missed


class FakeClock:
    """Drives run_forever: stop.wait advances time instead of sleeping."""

    def __init__(self, start: datetime, stop_after: datetime) -> None:
        self.now, self.stop_after = start, stop_after

    def wait(self, seconds: float) -> bool:
        self.now += timedelta(seconds=seconds)
        return self.now >= self.stop_after


class FakeStop(threading.Event):
    def __init__(self, clock: FakeClock) -> None:
        super().__init__()
        self.clock = clock

    def wait(self, timeout=None) -> bool:
        return self.clock.wait(timeout)


def _run(cfg, monkeypatch, start, stop_after, fire=None) -> list[datetime]:
    clock = FakeClock(start, stop_after)
    monkeypatch.setattr(scheduler, "utcnow", lambda: clock.now)
    fired: list[datetime] = []
    Scheduler(cfg, fire or fired.append).run_forever(FakeStop(clock))
    return fired


def test_run_forever_fires_daily_across_dst(cfg, monkeypatch):
    fired = _run(cfg, monkeypatch, utc(2026, 10, 30, 20, 0), utc(2026, 11, 2, 20, 0))
    assert fired == [utc(2026, 10, 31, 12, 0), utc(2026, 11, 1, 13, 0), utc(2026, 11, 2, 13, 0)]


def test_run_forever_catches_up_once(cfg, conn, monkeypatch):
    db.set_kv_time(conn, db.KV_LAST_DIGEST_AT, utc(2026, 11, 30, 13, 0))  # down two days
    fired = _run(cfg, monkeypatch, utc(2026, 12, 2, 15, 0), utc(2026, 12, 3, 12, 0))
    assert fired == [utc(2026, 12, 2, 15, 0)]


def test_failed_digest_retries_every_15_minutes(cfg, monkeypatch):
    calls = []

    def fire(now):
        calls.append(now)
        if len(calls) <= 2:
            raise RuntimeError("boom")

    _run(cfg, monkeypatch, utc(2026, 12, 2, 0, 0), utc(2026, 12, 3, 20, 0), fire)
    slot = utc(2026, 12, 2, 13, 0)
    retries = [slot + timedelta(minutes=15 * i) for i in range(3)]
    assert calls == [*retries, utc(2026, 12, 3, 13, 0)]


def test_failed_digest_retries_stop_at_next_slot(cfg, monkeypatch):
    calls = []

    def fire(now):
        calls.append(now)
        raise RuntimeError("boom")

    _run(cfg, monkeypatch, utc(2026, 12, 2, 0, 0), utc(2026, 12, 3, 13, 1), fire)
    assert calls[-2:] == [utc(2026, 12, 3, 12, 45), utc(2026, 12, 3, 13, 0)]
    assert len(calls) == 24 * 4 + 1
