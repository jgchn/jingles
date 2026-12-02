"""`/pr` command handling (owner: chime). DESIGN.md 5.4; v0: status, status <url>,
pause, resume, digest. Other subcommands reply "not available yet"."""

import logging
import re
import sqlite3
from collections.abc import Callable
from datetime import datetime, time

from jingles import db
from jingles.config import Config
from jingles.db import RunRecord
from jingles.types import RunStatus

log = logging.getLogger(__name__)

REFUSAL = "Sorry, I only take commands from my owner."
LATER = {"review", "fix", "stop-fixing", "snooze", "weekly"}
HELP = (
    "Commands: `status`, `status <PR url>`, `pause`, `resume`, `digest`. "
    "Coming later: " + ", ".join(f"`{c}`" for c in sorted(LATER)) + "."
)
# Slack wraps pasted links as <url> or <url|label>.
_PR_URL = re.compile(r"<?https://github\.com/([\w.-]+/[\w.-]+)/pull/(\d+)[^\s>|]*(?:\|[^>]*)?>?")


def handle_command(
    conn: sqlite3.Connection,
    cfg: Config,
    user_id: str,
    text: str,
    *,
    send_digest_now: Callable[[], None],
    now: datetime,
) -> str:
    """Return the reply text for `/pr <text>` (or the same text in my DM).

    user_id != cfg.slack.dm_user -> REFUSAL. pause/resume -> db.set_paused.
    status -> running and queued run counts, today's spend (db.spend_since local
    midnight) vs budget, paused flag, status_page.url. status <url> -> that PR's state,
    last outcome, round count, last run time, transcript link. digest ->
    send_digest_now() (not scheduled, so the window doesn't move).
    """
    if user_id != cfg.slack.dm_user:
        return REFUSAL
    words = text.strip().removeprefix("/pr").split()
    cmd, args = (words[0].lower(), words[1:]) if words else ("help", [])
    if cmd == "status":
        return _pr_status(conn, cfg, args[0]) if args else _status(conn, cfg, now)
    if cmd == "pause":
        db.set_paused(conn, True)
        return "Paused: no new Jobs will start. Running Jobs will finish."
    if cmd == "resume":
        db.set_paused(conn, False)
        return "Resumed: Jobs will start again."
    if cmd == "digest":
        return _digest(send_digest_now)
    if cmd in LATER:
        return f"`/pr {cmd}` isn't available yet."
    if cmd == "help":
        return HELP
    return f"I don't know `{cmd}`. {HELP}"


def _status(conn: sqlite3.Connection, cfg: Config, now: datetime) -> str:
    running = len(db.list_runs(conn, statuses=[RunStatus.RUNNING], limit=10_000))
    queued = len(db.list_runs(conn, statuses=[RunStatus.QUEUED], limit=10_000))
    midnight = datetime.combine(now.astimezone(cfg.tz).date(), time(0), tzinfo=cfg.tz)
    spend = db.spend_since(conn, midnight)
    lines = [
        f"*{'Paused' if db.is_paused(conn) else 'Running'}*",
        f"Active Jobs: {running}, queued: {queued}",
        f"Today's spend: ${spend:.2f} of ${cfg.limits.daily_budget_usd:.2f}",
    ]
    if cfg.status_page.url:
        lines.append(f"Status page: {cfg.status_page.url}")
    return "\n".join(lines)


def _pr_status(conn: sqlite3.Connection, cfg: Config, arg: str) -> str:
    m = _PR_URL.fullmatch(arg)
    if not m:
        return "Usage: `status https://github.com/<owner>/<repo>/pull/<number>`"
    repo, number = m[1], int(m[2])
    pr = db.get_pr(conn, repo, number)
    if pr is None:
        return f"I'm not tracking {repo}#{number}."
    lines = [f"*<{pr.url}|{repo}#{number}>* {pr.title}", f"State: {pr.state.value}"]
    runs = db.list_runs(conn, repo, number, limit=1)
    finished = db.list_runs(conn, repo, number, [RunStatus.SUCCEEDED], limit=1)
    if finished and finished[0].outcome:
        detail = f" ({finished[0].detail})" if finished[0].detail else ""
        lines.append(f"Last verdict: {finished[0].outcome.value}{detail}")
    lines.append(f"Fixer rounds: {pr.round_count}/{cfg.fixer.max_rounds}")
    if runs:
        lines += _run_lines(cfg, runs[0])
    if db.list_drafts(conn, repo=repo, number=number):
        lines.append(f"Draft waiting to post: {_page(cfg, '/drafts')}")
    return "\n".join(lines)


def _run_lines(cfg: Config, run: RunRecord) -> list[str]:
    when = run.finished_at or run.started_at or run.created_at
    lines = [f"Last run: {run.kind.value} {run.status.value}, {_local(cfg, when)}"]
    if run.transcript_path and cfg.status_page.url:
        lines.append(f"Transcript: {_page(cfg, f'/runs/{run.id}/transcript')}")
    return lines


def _digest(send_digest_now: Callable[[], None]) -> str:
    try:
        send_digest_now()
    except Exception as e:
        log.exception("on-demand digest failed")
        return f"Couldn't send the digest: {e}"
    return "Digest sent to your DM."


def _page(cfg: Config, path: str) -> str:
    return cfg.status_page.url.rstrip("/") + path


def _local(cfg: Config, when: datetime) -> str:
    local = when.astimezone(cfg.tz)
    return f"{local:%a %b} {local.day} {local.hour % 12 or 12}:{local:%M %p %Z}"
