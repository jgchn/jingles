#!/usr/bin/env python3
"""daily-digest, a runtime: script agent: one Slack message a day about what Jingles did.

It runs on a schedule, so its subject is a time slot, not a PR. It reads the last 24
hours of runs from the jingles API (GET /jingles/runs, the engine's own record) and posts
one message to the slack-digest connection: runs per agent and their outcomes, PRs that
reached READY, runs worth a look (failed, blocked, rejected), and the total cost. With
nothing to report it still posts a one-line "nothing ran", so a silent day means the
digest itself did not run. The last line on stdout is the result line:

    STATUS: DONE (<what was posted>)

When the runs cannot be read or the post fails it exits 1 with the reason on stderr, and
the engine runs it again; the grant posts at most once per run.
"""

import importlib.util
import os
import sys
from collections import Counter, defaultdict
from datetime import UTC, datetime, timedelta
from pathlib import Path
from typing import Any


def _load_assigner() -> Any:
    """assigner.py, for its api-proxy client."""
    path = Path(__file__).with_name("assigner.py")
    spec = importlib.util.spec_from_file_location("assigner", path)
    assert spec and spec.loader
    module = importlib.util.module_from_spec(spec)
    sys.modules["assigner"] = module  # dataclasses look their module up
    spec.loader.exec_module(module)
    return module


asg = _load_assigner()
ScriptError, GitHubError = asg.ScriptError, asg.GitHubError

AGENT = "daily-digest"
SLACK = "slack-digest"  # the connection the grant posts to
WINDOW = timedelta(hours=24)
MAX_PAGES = 20  # 20 pages of 200 rows: far more than a day of runs
MAX_LISTED = 8  # READY PRs and runs worth a look, each
# End states that ask for a person, beside runs that failed outright.
LOOK_STATES = {"BLOCKED", "REJECT", "OBSOLETE", "ERROR", "APPROVE_FAILED", "NEEDS_LOOK"}


def log(message: str) -> None:
    print(f"{AGENT}: {message}", file=sys.stderr)


def stamp(t: datetime) -> str:
    return t.astimezone(UTC).strftime("%Y-%m-%dT%H:%M:%SZ")


def read_runs(proxy: Any, since: datetime, until: datetime) -> list[dict[str, Any]]:
    """Every run queued in the window, page by page, but the digest's own."""
    runs: list[dict[str, Any]] = []
    params = {"since": stamp(since), "until": stamp(until)}
    for _ in range(MAX_PAGES):
        doc = proxy.get("/jingles/runs", params)
        runs += doc.get("runs") or []
        if not doc.get("next"):
            break
        params["after"] = doc["next"]
    return [r for r in runs if r.get("agent") != AGENT]


def esc(text: str) -> str:
    """Slack's mrkdwn escapes, so a PR title cannot make a link or a mention."""
    return text.replace("&", "&amp;").replace("<", "&lt;").replace(">", "&gt;")


def name(run: dict[str, Any]) -> str:
    label = esc(run.get("label") or run.get("subject") or "?")
    return f"<{run['url']}|{label}>" if run.get("url") else label


def outcome(run: dict[str, Any]) -> str:
    """READY, DONE, ... for a run that ended with its result line; else its state."""
    return run.get("end_state") or run.get("state") or "unknown"


def summarize(runs: list[dict[str, Any]]) -> str:
    """The message: a headline, a line per agent, then what reached READY and what failed."""
    if not runs:
        return "Jingles, last 24 hours: nothing ran."
    cost = sum(float(r.get("cost_usd") or 0) for r in runs)
    head = f"Jingles, last 24 hours: {len(runs)} run{'s' if len(runs) != 1 else ''}"
    lines = [head + (f", ${cost:.2f}" if cost else "") + "."]
    by_agent: dict[str, Counter[str]] = defaultdict(Counter)
    for r in runs:
        by_agent[r.get("agent") or "?"][outcome(r)] += 1
    for agent in sorted(by_agent):
        counts = by_agent[agent]
        parts = ", ".join(
            f"{n} {state}" for state, n in sorted(counts.items(), key=lambda kv: (-kv[1], kv[0]))
        )
        lines.append(f"• *{agent}*: {sum(counts.values())} ({parts})")
    ready: dict[str, dict[str, Any]] = {}
    for r in runs:
        if r.get("end_state") == "READY":
            ready.setdefault(r.get("subject", ""), r)
    if ready:
        shown = list(ready.values())[:MAX_LISTED]
        more = len(ready) - len(shown)
        lines.append(
            "Reached READY: "
            + ", ".join(name(r) for r in shown)
            + (f", and {more} more" if more else "")
        )
    look = [r for r in runs if r.get("state") == "failed" or r.get("end_state") in LOOK_STATES]
    if look:
        lines.append("Worth a look:")
        for r in look[:MAX_LISTED]:
            why = asg.one_line(r.get("error") or r.get("detail") or "")
            lines.append(
                f"• {r.get('agent')} on {name(r)}: {outcome(r)}" + (f" ({esc(why)})" if why else "")
            )
        if len(look) > MAX_LISTED:
            lines.append(f"• and {len(look) - MAX_LISTED} more")
    return "\n".join(lines)


def run(environ: dict[str, str], now: datetime | None = None) -> str:
    """Read the day's runs, post the digest, and return the result line."""
    now = now or datetime.now(UTC)
    proxy = asg.Proxy.from_environ(environ)
    runs = read_runs(proxy, now - WINDOW, now)
    proxy.call("POST", f"/{SLACK}/post", {"text": summarize(runs)})
    return f"STATUS: DONE (posted a digest of {len(runs)} runs)"


def main() -> int:
    try:
        line = run(dict(os.environ))
    except (ScriptError, GitHubError) as e:
        log(f"no digest posted: {e}")
        return 1
    print(line)
    return 0


if __name__ == "__main__":
    sys.exit(main())
