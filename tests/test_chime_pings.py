"""Tests for jingles.chime.pings: pings about my PRs, held during quiet hours."""

from datetime import UTC, datetime

import pytest

from conftest import FakeSender
from jingles.chime.pings import Pinger, in_quiet_hours
from jingles.config import Config


@pytest.mark.parametrize(
    ("utc_hour", "quiet"),
    [(13, False), (0, False), (1, True), (12, True), (12.99, True), (13.01, False), (23, False)],
)
def test_quiet_hours_wrap_midnight(cfg: Config, utc_hour: float, quiet: bool) -> None:
    # 20:00-08:00 America/New_York is 01:00-13:00 UTC in December.
    hour, minute = int(utc_hour), round(utc_hour % 1 * 60)
    assert in_quiet_hours(cfg, datetime(2026, 12, 2, hour, minute, tzinfo=UTC)) is quiet


def test_quiet_hours_disabled(cfg: Config) -> None:
    slack = cfg.slack.model_copy(update={"quiet_hours": ""})
    cfg = cfg.model_copy(update={"slack": slack})
    assert not in_quiet_hours(cfg, datetime(2026, 12, 2, 5, tzinfo=UTC))


def test_ping_sends_outside_quiet_hours_and_holds_inside(cfg: Config) -> None:
    sender = FakeSender()
    pinger = Pinger(cfg, sender)
    pinger.ping("ready", datetime(2026, 12, 2, 15, tzinfo=UTC))
    pinger.ping("held", datetime(2026, 12, 2, 5, tzinfo=UTC))
    assert sender.texts == ["ready"]


def test_ping_never_raises(cfg: Config) -> None:
    pinger = Pinger(cfg, FakeSender(error=RuntimeError("slack down")))
    pinger.ping("x", datetime(2026, 12, 2, 15, tzinfo=UTC))
