"""Daily digest (owner: chime). DESIGN.md 5.2; v0 has no team message section.

A status line (paused or running, active and queued runs, today's spend), then
sections: Needs your review (review_requested_ever, not mine, open; a PR the assigner
requested me on says so, with its reason, DESIGN.md 4.7), Your PRs (mine,
open), New PRs since the window start (created_at >= since, neither of the above), New
issues (db.list_issues_created_since), What Jingles did on issues (db.list_issue_actions:
the issue agents' closes, comments, asks, assignments, and draft PRs, DESIGN.md 4.9,
newest first, at most MAX_ISSUE_ACTIONS), Gone quiet (DORMANT), and Drafts waiting on
GitHub (live drafts, linked to their PRs; "waiting" when my own pending review is in the
way). Snoozed PRs are left out. Agent review text comes from the PR's latest finished run;
a review held for CI says why, with the CI approver's word when CI waits for approval (4.8).

A DORMANT PR is listed only under Gone quiet, so no PR appears twice. Empty sections
are omitted.

Rich senders (app mode) get Block Kit; plain senders (webhook mode) get the same sections
as one text. Both use <url|label> links, which a Workflow Builder message renders as links;
it shows *bold* literally, so plain headers have no markers.
"""

import logging
import sqlite3
from dataclasses import dataclass, field
from datetime import datetime, time, timedelta
from pathlib import Path

from jingles import db
from jingles.chime.llm import LLMClient, LLMError
from jingles.chime.sender import Sender
from jingles.chime.summaries import summarize_issue, summarize_pr
from jingles.config import Config
from jingles.db import PRRecord, RunRecord
from jingles.types import (
    AlertFn,
    AlertKind,
    Draft,
    DraftStatus,
    IssueSnapshot,
    Outcome,
    PRState,
    RunStatus,
)

log = logging.getLogger(__name__)

SECTION_CHAR_LIMIT = 2900  # Slack caps section text at 3000 chars
MAX_ISSUE_ACTIONS = 40  # lines of "What Jingles did on issues"; the rest are counted
DRAFT_TEXT = {
    DraftStatus.ON_GITHUB: "Pending review, ready to submit.",
    DraftStatus.WAITING: "Waiting: you have your own pending review.",
    DraftStatus.PENDING: "Not on GitHub yet, retrying.",
}
OUTCOME_TEXT = {
    Outcome.CONTINUE: "Continue",
    Outcome.READY: "Ready to merge",
    Outcome.REJECT: "Reject",
    Outcome.CLOSED: "Closed",
    Outcome.DONE: "Done",
    Outcome.BLOCKED: "Blocked",
}


@dataclass(frozen=True)
class DigestMessage:
    text: str  # rich: notification preview; plain: the whole digest
    blocks: list[dict]  # Slack Block Kit; empty when plain


def window_start(conn: sqlite3.Connection, cfg: Config, now: datetime) -> datetime:
    """db KV_LAST_DIGEST_AT, or 24h before now if no scheduled digest ran yet."""
    return db.get_kv_time(conn, db.KV_LAST_DIGEST_AT) or now - timedelta(hours=24)


def status_line(conn: sqlite3.Connection, cfg: Config, now: datetime) -> str:
    """Paused or running, active and queued runs, and today's spend."""
    running = len(db.list_runs(conn, statuses=[RunStatus.RUNNING], limit=10_000))
    queued = len(db.list_runs(conn, statuses=[RunStatus.QUEUED], limit=10_000))
    midnight = datetime.combine(now.astimezone(cfg.tz).date(), time(0), tzinfo=cfg.tz)
    spend = db.spend_since(conn, midnight)
    state = "Paused" if db.is_paused(conn) else "Running"
    return f"{state}: {running} active, {queued} queued runs. ${spend:.2f} spent today."


def build_digest(
    conn: sqlite3.Connection,
    cfg: Config,
    llm: LLMClient,
    now: datetime,
    alert: AlertFn | None = None,
    *,
    plain: bool = False,
) -> DigestMessage:
    """Render the digest for the window [window_start, now). Does not write the window.

    If the LLM fails, the rest of the digest uses titles and alert gets a LITELLM alert.
    """
    since = window_start(conn, cfg, now)
    ctx = _Ctx(conn, cfg, llm, now, alert, plain)
    prs = [
        p
        for p in db.list_prs(conn, open_only=True)
        if not (p.snoozed_until and p.snoozed_until > now)
    ]
    quiet = [p for p in prs if p.state == PRState.DORMANT]
    active = [p for p in prs if p.state != PRState.DORMANT]
    needs = [p for p in active if p.review_requested_ever and not cfg.is_mine(p.author)]
    mine = [p for p in active if cfg.is_mine(p.author)]
    listed = {(p.repo, p.number) for p in needs + mine + quiet}
    new = [p for p in prs if since <= p.created_at < now and (p.repo, p.number) not in listed]
    issues = [
        i
        for i in db.list_issues_created_since(conn, since)
        if i.state == "open" and i.created_at < now
    ]
    when = _since_label(cfg, since, now)
    sections = [
        ("Needs your review", [ctx.needs_line(p) for p in _oldest_first(needs)]),
        ("Your PRs", [ctx.mine_line(p) for p in _oldest_first(mine)]),
        (f"New PRs {when}", [ctx.new_pr_line(p) for p in _oldest_first(new)]),
        (f"New issues {when}", [ctx.issue_line(i) for i in issues]),
        (f"What Jingles did on issues {when}", ctx.issue_action_lines(since)),
        ("Gone quiet", [ctx.quiet_line(p) for p in _oldest_first(quiet)]),
        ("Drafts waiting on GitHub", [ctx.draft_line(d) for d in _waiting_drafts(conn)]),
    ]
    render = _render_plain if plain else _render
    return render(cfg, now, status_line(conn, cfg, now), sections)


def send_digest(
    conn: sqlite3.Connection,
    cfg: Config,
    llm: LLMClient,
    sender: Sender,
    now: datetime,
    *,
    scheduled: bool,
    alert: AlertFn | None = None,
) -> None:
    """Build and DM the digest. Only scheduled=True advances KV_LAST_DIGEST_AT to now."""
    msg = build_digest(conn, cfg, llm, now, alert, plain=not sender.rich)
    sender.send(msg.text, msg.blocks or None)
    # Advance only after a successful send, so a failed digest's items carry over.
    if scheduled:
        db.set_kv_time(conn, db.KV_LAST_DIGEST_AT, now)


def deliver_digest(
    db_path: Path,
    cfg: Config,
    llm: LLMClient,
    sender: Sender,
    now: datetime,
    *,
    scheduled: bool,
    alert: AlertFn | None = None,
) -> None:
    """send_digest on its own connection, for the scheduler, /pr digest, and /digest."""
    conn = db.connect(db_path)
    try:
        send_digest(conn, cfg, llm, sender, now, scheduled=scheduled, alert=alert)
    finally:
        conn.close()


# --- line rendering ------------------------------------------------------------------


@dataclass
class _Ctx:
    conn: sqlite3.Connection
    cfg: Config
    llm: LLMClient
    now: datetime
    alert: AlertFn | None = None
    plain: bool = False
    llm_down: bool = field(default=False)  # after one failure, fall back to titles

    def link(self, url: str, label: str) -> str:
        return f"<{url}|{label}>"

    def summary(self, item: PRRecord | IssueSnapshot) -> str:
        if not self.llm_down:
            try:
                if isinstance(item, PRRecord):
                    return summarize_pr(self.conn, self.llm, item, self.now)
                return summarize_issue(self.conn, self.llm, item, self.now)
            except LLMError as e:
                log.warning("summary failed, using titles for this digest: %s", e)
                self.llm_down = True
                if self.alert:  # the Alerter rate-limits this to one DM an hour
                    self.alert(AlertKind.LITELLM, f"Digest summaries failed, using titles: {e}")
        return _sentence(item.title)

    def review_text(self, pr: PRRecord) -> str:
        run = _latest_finished(self.conn, pr)
        active = db.active_run(self.conn, pr.repo, pr.number)
        text = ""
        if run and run.outcome:
            verdict = OUTCOME_TEXT.get(run.outcome, run.outcome.value)
            text = f"Agent review: {verdict}{f' ({run.detail})' if run.detail else ''}."
        elif active:
            text = "Agent review: in progress."
        if pr.review_held_since and not active:  # the green-CI gate (DESIGN.md 4.3)
            if pr.checks_state == "awaiting_approval":
                hold = self.approval_text(pr)
            elif pr.checks_state == "failure":
                hold = "CI failed, waiting on the author."
            else:
                hold = "Waiting on green CI."
            text = f"{text} {hold}".strip()
        return text

    def approval_text(self, pr: PRRecord) -> str:
        """A held head's CI waits for a maintainer's approval, with the CI approver's word
        on it (DESIGN.md 4.8) when it judged this head."""
        decision = db.latest_ci_decision(self.conn, pr.repo, pr.number)
        if decision is None or decision.head_sha != pr.head_sha:
            return "CI is waiting for a maintainer's approval."
        if decision.decision == "approve":
            return "CI is waiting for your approval; it looks safe."
        return f"CI is waiting for your approval; it needs a look: {decision.reason}"

    def needs_line(self, pr: PRRecord) -> str:
        parts = [self.pr_link(pr), _esc(self.summary(pr)), _esc(self.review_text(pr))]
        tail = f"@{pr.author}, {_age(pr.created_at, self.now)} old"
        if pr.requested_via and "/" in pr.requested_via:
            tail += f", via team @{pr.requested_via}"
        parts.append(_esc(tail) + ".")
        if assigned := db.requested_assignment(self.conn, pr.repo, pr.number):
            parts.append(_esc(f"Self-assigned: {assigned.reason}"))
        return _bullet(*parts)

    def mine_line(self, pr: PRRecord) -> str:
        parts = [self.pr_link(pr), _esc(self.summary(pr)), _esc(self.review_text(pr))]
        if pr.round_count:
            parts.append(f"Fixer round {pr.round_count}/{self.cfg.fixer.max_rounds}.")
        if pr.state == PRState.BLOCKED:
            parts.append("Blocked.")
        return _bullet(*parts)

    def new_pr_line(self, pr: PRRecord) -> str:
        return _bullet(self.pr_link(pr), _esc(self.summary(pr)), _esc(f"@{pr.author}"))

    def issue_line(self, issue: IssueSnapshot) -> str:
        link = self.link(issue.url, f"{_short(issue.repo)}#{issue.number}")
        return _bullet(link, _esc(self.summary(issue)), _esc(f"@{issue.author}"))

    def issue_action_lines(self, since: datetime) -> list[str]:
        """The issue agents' closes, comments, asks, assignments, questions, and draft PRs,
        newest first; past MAX_ISSUE_ACTIONS (a backfill day), a count of the rest."""
        actions = [a for a in db.list_issue_actions(self.conn, since) if a.created_at < self.now]
        lines = [
            _bullet(self.link(a.url, f"{_short(a.repo)}#{a.number}"), _esc(a.summary))
            for a in reversed(actions[-MAX_ISSUE_ACTIONS:])
        ]
        if len(actions) > MAX_ISSUE_ACTIONS:
            lines.append(_bullet(f"and {len(actions) - MAX_ISSUE_ACTIONS} more."))
        return lines

    def quiet_line(self, pr: PRRecord) -> str:
        days = max(1, (self.now - pr.last_activity_at).days)
        run = _latest_finished(self.conn, pr)
        text = f"No updates for {days} day{'s' if days != 1 else ''}"
        if run and run.outcome:
            text += f", last verdict {OUTCOME_TEXT.get(run.outcome, run.outcome.value)}"
        return _bullet(self.pr_link(pr), _esc(text) + ".")

    def draft_line(self, draft: Draft) -> str:
        pr = db.get_pr(self.conn, draft.repo, draft.number)
        url = pr.url if pr else f"https://github.com/{draft.repo}/pull/{draft.number}"
        link = self.link(url, f"{_short(draft.repo)}#{draft.number}")
        title = _esc(_sentence(pr.title)) if pr else ""
        return _bullet(link, title, DRAFT_TEXT[draft.status])

    def pr_link(self, pr: PRRecord) -> str:
        return self.link(pr.url, f"{_short(pr.repo)}#{pr.number}")


def _header(cfg: Config, now: datetime) -> str:
    local = now.astimezone(cfg.tz)
    greeting = "Good morning!" if local.hour < 12 else "Hi!"
    return f"{greeting} Repo update for {local:%a %b} {local.day}"


def _render(
    cfg: Config, now: datetime, status: str, sections: list[tuple[str, list[str]]]
) -> DigestMessage:
    header = _header(cfg, now)
    blocks: list[dict] = [_mrkdwn(f"*{header}*"), _mrkdwn(status)]
    counts = []
    for title, lines in sections:
        if not lines:
            continue
        counts.append(f"{title} ({len(lines)})")
        blocks += [_mrkdwn(chunk) for chunk in _chunks(f"*{title}* ({len(lines)})", lines)]
    if not counts:
        blocks.append(_mrkdwn("Nothing new today."))
    text = f"{header}: {', '.join(counts)}" if counts else f"{header}: nothing new"
    return DigestMessage(text=text, blocks=blocks)


def _render_plain(
    cfg: Config, now: datetime, status: str, sections: list[tuple[str, list[str]]]
) -> DigestMessage:
    """The same digest as one text; the sender splits it if it's long."""
    paras = [f"{_header(cfg, now)}\n{status}"]
    paras += ["\n".join([f"{t} ({len(lines)})", *lines]) for t, lines in sections if lines]
    if len(paras) == 1:
        paras.append("Nothing new today.")
    return DigestMessage(text="\n\n".join(paras), blocks=[])


def _chunks(title: str, lines: list[str]) -> list[str]:
    """Split a section into Slack-sized texts; the title heads the first one."""
    out, cur = [], title
    for line in lines:
        if len(cur) + len(line) + 1 > SECTION_CHAR_LIMIT:
            out.append(cur)
            cur = line
        else:
            cur += "\n" + line
    return [*out, cur]


# --- helpers -------------------------------------------------------------------------


def _waiting_drafts(conn: sqlite3.Connection) -> list[Draft]:
    live = (DraftStatus.ON_GITHUB, DraftStatus.WAITING, DraftStatus.PENDING)
    return sorted(db.list_drafts(conn, live), key=lambda d: d.id)


def _latest_finished(conn: sqlite3.Connection, pr: PRRecord) -> RunRecord | None:
    runs = db.list_runs(conn, pr.repo, pr.number, [RunStatus.SUCCEEDED], limit=1)
    return runs[0] if runs else None


def _oldest_first(prs: list[PRRecord]) -> list[PRRecord]:
    return sorted(prs, key=lambda p: p.created_at)


def _since_label(cfg: Config, since: datetime, now: datetime) -> str:
    since_day, today = since.astimezone(cfg.tz).date(), now.astimezone(cfg.tz).date()
    if since_day == today:
        return "today"
    if since_day == today - timedelta(days=1):
        return "since yesterday"
    return f"since {since_day:%a %b} {since_day.day}"


def _age(created: datetime, now: datetime) -> str:
    hours = int((now - created).total_seconds() // 3600)
    return f"{hours // 24}d" if hours >= 24 else f"{max(hours, 0)}h"


def _short(repo: str) -> str:
    return repo.split("/", 1)[1]


def _sentence(title: str) -> str:
    title = title.strip()
    return title if title.endswith((".", "!", "?")) else title + "."


def _bullet(*parts: str) -> str:
    return "• " + " ".join(p for p in parts if p)


def _esc(text: str) -> str:
    # Slack mrkdwn control characters; PR text is untrusted and must not inject links,
    # so plain (webhook) digests escape it too.
    return text.replace("&", "&amp;").replace("<", "&lt;").replace(">", "&gt;")


def _mrkdwn(text: str) -> dict:
    return {"type": "section", "text": {"type": "mrkdwn", "text": text}}
