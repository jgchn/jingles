"""Per-PR state machine (owner: core). DESIGN.md 4.1 to 4.3.

All functions take an open db connection and an explicit `now` so tests control time.
The state machine is the only writer of prs.state, review_requested_ever, dirty, and
round_count; the poller calls observe(), the launcher calls on_run_finished(). Each
public function holds _LOCK across its read-decide-write, so the poller and launcher
threads can't overwrite each other's update of the same PR row.
"""

import hashlib
import json
import sqlite3
import threading
from collections.abc import Collection
from dataclasses import replace
from datetime import datetime

from jingles import db
from jingles.config import Config
from jingles.db import PRRecord, RunRecord
from jingles.types import (
    AlertFn,
    Launcher,
    Outcome,
    PRSnapshot,
    PRState,
    ReviewRequestEvent,
    RunKind,
    RunRequest,
    RunResult,
    RunStatus,
    Trigger,
)

# Triggers that only the fixer acts on (my PRs, v2); in v0 they are recorded but not run.
_FIXER_TRIGGERS = frozenset({Trigger.CI_FAILED, Trigger.CONFLICT})
# One controller process; db.upsert_pr rewrites the whole row, so updates must not interleave.
_LOCK = threading.Lock()
# DONE and BLOCKED PRs wake only on these (4.2): comments alone don't reopen a finished review.
_WAKES_FINISHED = frozenset(
    {Trigger.NEW_COMMITS, Trigger.REVIEW_REQUESTED, Trigger.STATE_CHANGE} | _FIXER_TRIGGERS
)


def snapshot_hash(snap: PRSnapshot) -> str:
    """Stable hash of the fields change detection compares (4.3); stored as last_snapshot_hash."""
    fields = {
        "head": snap.head_sha,
        "state": snap.gh_state,
        "draft": snap.is_draft,
        "reviewers": sorted(r.lower() for r in snap.requested_reviewers),
        "teams": sorted(t.lower() for t in snap.requested_teams),
        "requests": [(e.reviewer, e.created_at.isoformat()) for e in snap.review_requests],
        # Agent and bot activity is left out, so the agent's own comments never look like a change.
        "human": [
            (a.kind, a.author, a.created_at.isoformat())
            for a in snap.activity
            if not a.is_agent and not a.is_bot
        ],
        "mergeable": snap.mergeable,
        "checks": snap.checks_state,
    }
    return hashlib.sha256(json.dumps(fields, sort_keys=True).encode()).hexdigest()


def review_request_source(
    snap: PRSnapshot, owner: str, my_teams: list[str], include_teams: bool
) -> str | None:
    """Who requested my review: owner login (direct), "org/slug" (team), or None.

    Looks at pending requested_reviewers/requested_teams and the timeline
    review_request events, so a request that GitHub already cleared still counts (4.1).
    Team matches only when include_teams.
    """
    me = owner.lower()
    teams = {t.lower(): t for t in my_teams} if include_teams else {}
    if any(r.lower() == me for r in snap.requested_reviewers):
        return owner
    for team in snap.requested_teams:
        if team.lower() in teams:
            return team
    for event in reversed(snap.review_requests):  # newest first
        if _requests_me(event, me, teams):
            return owner if not event.is_team else event.reviewer
    return None


def _requests_me(event: ReviewRequestEvent, me: str, teams: Collection[str]) -> bool:
    """A timeline request for me (lowercased login) or one of teams (lowercased)."""
    return event.reviewer.lower() in teams if event.is_team else event.reviewer.lower() == me


def detect_changes(
    prev: PRRecord | None,
    snap: PRSnapshot,
    last_run_at: datetime | None,
    cfg: Config,
    my_teams: Collection[str] = (),
) -> list[Trigger]:
    """Triggers per 4.3, empty if nothing changed. prev None means first sighting (NEW_PR).

    - NEW_COMMITS: head sha differs
    - HUMAN_COMMENT: activity with is_agent False and is_bot False newer than last_run_at
    - STATE_CHANGE: reopened or draft toggled
    - REVIEW_REQUESTED: a new or repeated request for me or one of my_teams
    - my PRs only: CI_FAILED (checks newly failure), CONFLICT (mergeable newly CONFLICTING)
    """
    if prev is None:
        return [Trigger.NEW_PR]
    if prev.last_snapshot_hash == snapshot_hash(snap):
        return []
    # Without a run yet, "newer" means newer than the last change we already saw.
    since = last_run_at or prev.last_activity_at
    triggers = []
    if snap.head_sha != prev.head_sha:
        triggers.append(Trigger.NEW_COMMITS)
    me = cfg.owner.lower()
    teams = {t.lower() for t in my_teams} if cfg.review.include_team_requests else set()
    mine = [e for e in snap.review_requests if _requests_me(e, me, teams)]
    if any(e.created_at > since for e in mine) or (
        not prev.review_requested_ever and any(cfg.is_mine(r) for r in snap.requested_reviewers)
    ):
        triggers.append(Trigger.REVIEW_REQUESTED)
    if (prev.gh_state != "open" and snap.gh_state == "open") or prev.is_draft != snap.is_draft:
        triggers.append(Trigger.STATE_CHANGE)
    if any(not a.is_agent and not a.is_bot and a.created_at > since for a in snap.activity):
        triggers.append(Trigger.HUMAN_COMMENT)
    if cfg.is_mine(snap.author):
        if snap.checks_state == "failure" and prev.checks_state != "failure":
            triggers.append(Trigger.CI_FAILED)
        if snap.mergeable == "CONFLICTING" and prev.mergeable != "CONFLICTING":
            triggers.append(Trigger.CONFLICT)
    return triggers


def observe(
    conn: sqlite3.Connection,
    cfg: Config,
    snap: PRSnapshot,
    my_teams: list[str],
    launcher: Launcher,
    now: datetime,
) -> PRRecord:
    """Apply one fetched snapshot: upsert the prs row and enqueue runs as needed.

    - Every open PR gets a row; PRs that don't qualify (4.1) stay UNTRACKED.
    - review_requested_ever is sticky once set.
    - Closed/merged PRs move to DONE with no run.
    - If the PR has an active run (db.active_run), set dirty instead of enqueuing.
    - Snoozed PRs (snoozed_until > now) don't enqueue unless the snapshot changed.
    - PRs over limits.max_pr_lines are not enqueued automatically.
    - Posting mode comes from cfg.posting_mode(author).
    Returns the stored record.
    """
    with _LOCK:
        return _observe(conn, cfg, snap, my_teams, launcher, now)


def _observe(
    conn: sqlite3.Connection,
    cfg: Config,
    snap: PRSnapshot,
    my_teams: list[str],
    launcher: Launcher,
    now: datetime,
) -> PRRecord:
    prev = db.get_pr(conn, snap.repo, snap.number)
    source = review_request_source(snap, cfg.owner, my_teams, cfg.review.include_team_requests)
    requested_before = bool(prev and prev.review_requested_ever)
    triggers = detect_changes(prev, snap, _last_run_at(conn, snap), cfg, my_teams)
    if source and not requested_before and Trigger.REVIEW_REQUESTED not in triggers:
        triggers.append(Trigger.REVIEW_REQUESTED)  # e.g. a team request seen after a refresh

    rec = _record_from_snapshot(prev, snap, now)
    rec = replace(
        rec,
        review_requested_ever=requested_before or source is not None,
        requested_via=source or (prev.requested_via if prev else None),
        last_activity_at=now if triggers else rec.last_activity_at,
    )
    rec = _apply_triggers(conn, cfg, rec, prev, snap, triggers, launcher, now)
    db.upsert_pr(conn, rec)
    return rec


def on_run_finished(
    conn: sqlite3.Connection,
    cfg: Config,
    run: RunRecord,
    result: RunResult,
    launcher: Launcher,
    alert: AlertFn,
    now: datetime,
) -> None:
    """Transition after a run (4.2). Called by the launcher after db.finish_run.

    Reviewer: CONTINUE -> FIXING (my PR, fixer enabled) or WAITING; READY/REJECT/CLOSED -> DONE.
    Fixer: CONTINUE -> REVIEWING (enqueue FOLLOW_UP reviewer); DONE -> DONE; BLOCKED -> BLOCKED.
    Fixer runs increment round_count; past fixer.max_rounds -> BLOCKED.
    Failed run (result.ok False): state unchanged. If the PR is dirty, clear it and
    enqueue a FOLLOW_UP run of the right kind.
    """
    with _LOCK:
        _on_run_finished(conn, cfg, run, result, launcher)


def _on_run_finished(
    conn: sqlite3.Connection, cfg: Config, run: RunRecord, result: RunResult, launcher: Launcher
) -> None:
    pr = db.get_pr(conn, run.repo, run.number)
    # Closed PRs stay DONE; manual runs on untracked PRs don't start tracking them.
    if pr is None or pr.gh_state != "open" or pr.state == PRState.UNTRACKED:
        if pr and pr.dirty:
            db.update_pr(conn, pr.repo, pr.number, dirty=False)
        return

    rounds = pr.round_count + (run.kind == RunKind.FIXER)
    state, follow_up = _next_state(cfg, pr, run.kind, result, rounds)
    if follow_up is None and pr.dirty and state != PRState.BLOCKED:
        follow_up = RunKind.FIXER if state == PRState.FIXING else RunKind.REVIEWER
        state = PRState.FIXING if follow_up == RunKind.FIXER else PRState.REVIEWING
    if follow_up:
        launcher.enqueue(_request(cfg, pr, follow_up, Trigger.FOLLOW_UP))
    db.update_pr(conn, pr.repo, pr.number, state=state, round_count=rounds, dirty=False)


def sweep_dormant(conn: sqlite3.Connection, cfg: Config, now: datetime) -> list[tuple[str, int]]:
    """Move PRs idle for review.stale_after (48h) to DORMANT; returns (repo, number) moved.

    Skips UNTRACKED, DONE, and PRs with an active run.
    """
    cutoff = now - cfg.review.stale_after
    awake = [PRState.REVIEWING, PRState.WAITING, PRState.FIXING, PRState.BLOCKED]
    moved = []
    with _LOCK:
        for pr in db.list_prs(conn, states=awake, open_only=True):
            if pr.last_activity_at <= cutoff and not db.active_run(conn, pr.repo, pr.number):
                db.update_pr(conn, pr.repo, pr.number, state=PRState.DORMANT)
                moved.append((pr.repo, pr.number))
    return moved


# --- helpers -----------------------------------------------------------------------


def _last_run_at(conn: sqlite3.Connection, snap: PRSnapshot) -> datetime | None:
    runs = db.list_runs(conn, snap.repo, snap.number, limit=1)
    return runs[0].created_at if runs else None


def _record_from_snapshot(prev: PRRecord | None, snap: PRSnapshot, now: datetime) -> PRRecord:
    """The new row: GitHub fields from snap, state-machine fields carried over from prev."""
    base = prev or PRRecord(
        repo=snap.repo,
        number=snap.number,
        author=snap.author,
        title=snap.title,
        url=snap.url,
        state=PRState.UNTRACKED,
        gh_state=snap.gh_state,
        head_sha=snap.head_sha,
        last_activity_at=now,
        created_at=snap.created_at,
        first_seen_at=now,
    )
    # Keep the last known mergeable while GitHub recomputes, so CONFLICT doesn't re-fire.
    mergeable = base.mergeable if snap.mergeable == "UNKNOWN" else snap.mergeable
    return replace(
        base,
        author=snap.author,
        title=snap.title,
        body=snap.body,
        url=snap.url,
        gh_state=snap.gh_state,
        is_draft=snap.is_draft,
        head_sha=snap.head_sha,
        base_ref=snap.base_ref,
        mergeable=mergeable,
        checks_state=snap.checks_state,
        additions=snap.additions,
        deletions=snap.deletions,
        changed_files=snap.changed_files,
        last_snapshot_hash=snapshot_hash(snap),
    )


def _apply_triggers(
    conn: sqlite3.Connection,
    cfg: Config,
    rec: PRRecord,
    prev: PRRecord | None,
    snap: PRSnapshot,
    triggers: list[Trigger],
    launcher: Launcher,
    now: datetime,
) -> PRRecord:
    """Decide state, dirty, and whether to enqueue; returns the updated record."""
    if snap.gh_state != "open":
        return replace(rec, state=PRState.DONE)
    if not (cfg.is_mine(snap.author) or rec.review_requested_ever):
        return replace(rec, state=PRState.UNTRACKED)

    state = rec.state
    if state in (PRState.DONE, PRState.BLOCKED):
        triggers = [t for t in triggers if t in _WAKES_FINISHED]
    newly_tracked = state == PRState.UNTRACKED
    kind = _run_kind(cfg, snap.author, triggers)
    if kind is None:
        # Recorded but nothing to run (e.g. CI failure in v0): just wake or start tracking.
        woke = triggers and state == PRState.DORMANT
        return replace(rec, state=PRState.WAITING) if newly_tracked or woke else rec

    active = db.active_run(conn, rec.repo, rec.number)
    if active:
        if newly_tracked:  # e.g. a manual run is in flight when the request arrives
            rec = replace(rec, state=PRState.REVIEWING)
        # A queued run of the same kind will see the latest head when it starts.
        pending_same = active.status == RunStatus.QUEUED and active.kind == kind
        return rec if pending_same else replace(rec, dirty=True)
    changed = prev is None or prev.last_snapshot_hash != rec.last_snapshot_hash
    snoozed = rec.snoozed_until is not None and rec.snoozed_until > now
    too_big = snap.changed_lines > cfg.limits.max_pr_lines
    if (snoozed and not changed) or too_big:
        return replace(rec, state=PRState.WAITING) if newly_tracked else rec

    launcher.enqueue(_request(cfg, rec, kind, _primary(kind, triggers)))
    return replace(rec, state=PRState.FIXING if kind == RunKind.FIXER else PRState.REVIEWING)


def _run_kind(cfg: Config, author: str, triggers: list[Trigger]) -> RunKind | None:
    """Which agent these triggers call for (4.1); fixer triggers need the fixer enabled."""
    if cfg.fixer_enabled_for(author) and (
        (Trigger.CI_FAILED in triggers and cfg.fixer.handle_ci_failures)
        or (Trigger.CONFLICT in triggers and cfg.fixer.handle_merge_conflicts)
    ):
        return RunKind.FIXER
    if any(t not in _FIXER_TRIGGERS for t in triggers):
        return RunKind.REVIEWER
    return None


def _primary(kind: RunKind, triggers: list[Trigger]) -> Trigger:
    """The trigger recorded on the run: the first one that kind of agent acts on."""
    fixer_kind = kind == RunKind.FIXER
    return next(t for t in triggers if (t in _FIXER_TRIGGERS) == fixer_kind)


def _next_state(
    cfg: Config, pr: PRRecord, kind: RunKind, result: RunResult, rounds: int
) -> tuple[PRState, RunKind | None]:
    """(new state, follow-up run kind or None) for a finished run, per 4.2."""
    if not result.ok:
        return pr.state, None
    out = result.outcome
    if kind == RunKind.REVIEWER:
        if out != Outcome.CONTINUE:
            return PRState.DONE, None
        if not (cfg.is_mine(pr.author) and cfg.fixer_enabled_for(pr.author)):
            return PRState.WAITING, None
        if rounds >= cfg.fixer.max_rounds:
            return PRState.BLOCKED, None
        return PRState.FIXING, RunKind.FIXER
    if out == Outcome.DONE:
        return PRState.DONE, None
    if out == Outcome.BLOCKED or rounds >= cfg.fixer.max_rounds:
        return PRState.BLOCKED, None
    return PRState.REVIEWING, RunKind.REVIEWER


def _request(cfg: Config, pr: PRRecord, kind: RunKind, trigger: Trigger) -> RunRequest:
    return RunRequest(
        repo=pr.repo,
        number=pr.number,
        kind=kind,
        trigger=trigger,
        head_sha=pr.head_sha,
        posting=cfg.posting_mode(pr.author),
    )
