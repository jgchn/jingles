"""Infrastructure failure alerts (owner: chime). DESIGN.md 5.1.

Alerter.send_alert matches types.AlertFn; the controller passes it to the poller and
launcher. At most one DM per AlertKind per hour (db alert_kv_key stamps); failures
ignore quiet hours. Never raises: an alert that can't be sent is logged.
"""

import logging
import threading
from collections.abc import Callable
from datetime import timedelta
from pathlib import Path

from jingles import db
from jingles.types import AlertKind, utcnow

log = logging.getLogger(__name__)

RATE_LIMIT_S = 3600

TITLES = {
    AlertKind.GITHUB_AUTH: "GitHub auth failing",
    AlertKind.GITHUB_ERROR: "GitHub API errors",
    AlertKind.LITELLM: "LiteLLM failing",
    AlertKind.JOB_CRASHES: "Agent Jobs crashing",
    AlertKind.BUDGET: "Daily budget reached",
    AlertKind.SANDBOX: "Sandbox failing",
    AlertKind.CLAUDE_CONFIG: "Agent config sync failing",
    AlertKind.COST_UNKNOWN: "Run cost missing",
    AlertKind.BLOCKED: "Fixer blocked",
    AlertKind.POLLER: "Polling failing",
}


class Alerter:
    def __init__(self, db_path: Path, send_dm: Callable[[str, list[dict] | None], None]) -> None:
        self._db_path = db_path
        self._send_dm = send_dm
        self._lock = threading.Lock()  # check-send-stamp must be atomic across threads

    def send_alert(self, kind: AlertKind, message: str) -> None:
        """Thread-safe; opens its own db connection."""
        try:
            with self._lock:
                self._send_if_due(kind, message)
        except Exception:
            log.exception("could not send %s alert: %s", kind, message)

    def _send_if_due(self, kind: AlertKind, message: str) -> None:
        now = utcnow()
        conn = db.connect(self._db_path)
        try:
            last = db.get_kv_time(conn, db.alert_kv_key(kind))
            if last and now - last < timedelta(seconds=RATE_LIMIT_S):
                log.info("suppressed %s alert (rate limited): %s", kind, message)
                return
            self._send_dm(f":rotating_light: *{TITLES.get(kind, kind)}*: {message}", None)
            # Stamp only after a successful send, so a Slack failure doesn't mute the next one.
            db.set_kv_time(conn, db.alert_kv_key(kind), now)
        finally:
            conn.close()
