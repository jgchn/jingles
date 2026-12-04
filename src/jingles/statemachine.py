"""Per-PR state machine (owner: core). DESIGN.md 4.1 to 4.3.

All functions take an open db connection and an explicit `now` so tests control time.
The state machine is the only writer of prs.state, review_requested_ever, dirty, and
round_count; the poller calls observe(), the launcher calls on_run_finished(). Each
public function holds _LOCK across its read-decide-write, so the poller and launcher
threads can't overwrite each other's update of the same PR row.

A review of new code waits for green CI (4.3): instead of a run, the PR gets
review_held_since, and each poll starts the reviewer once every check that counts passed
on the head (or none showed up within NO_CHECKS_WAIT). Red CI and conflicts are the
author's to act on, so nothing is posted meanwhile; a new push restarts the hold. Runs
GitHub holds for a maintainer's approval keep the hold until they are approved and pass
(the CI approver, DESIGN.md 4.8): a held head has no checks, but it isn't a head without CI.

It also decides the pings about my PRs (DESIGN.md 5.1), sent through notify: ready to
merge (the latest review of the current head says READY, CI is green, and there is no
conflict; once per head), rejected by the reviewer, and the fixer loop blocked.
"""

import hashlib
import json
import logging
import sqlite3
import threading
from collections.abc import Collection
from dataclasses import replace
from datetime import datetime, timedelta

from jingles import db, handoff
from jingles.config import Config
from jingles.db import PRRecord, RunRecord
from jingles.types import (
    AlertFn,
    Launcher,
    NotifyFn,
    Outcome,
    PRSnapshot,
    PRState,
    ReviewRequestEvent,
    RunKind,
    RunRequest,
    RunResult,
    RunStatus,
    Trigger,
    checks_state,
)

log = logging.getLogger(__name__)

# A head without any checks this long after the hold began gets its review anyway, so
# repos without CI are still reviewed.
NO_CHECKS_WAIT = timedelta(minutes=5)
# Triggers only the fixer acts on; on PRs without the fixer they are recorded but not run.
_FIXER_ONLY = frozenset({Trigger.CI_FAILED, Trigger.CONFLICT})
# Reviewer triggers that bring code to review, so the review waits for green CI. A comment
# alone (answer it now) and a re-request (asked for now) don't wait.
_NEW_CODE = frozenset(
    {Trigger.NEW_PR, Trigger.NEW_COMMITS, Trigger.STATE_CHANGE, Trigger.REVIEW_REQUESTED}
)
# One controller process; db.upsert_pr rewrites the whole row, so updates must not interleave.
_LOCK = threading.Lock()
# DONE and BLOCKED PRs wake only on these (4.2): comments alone don't reopen a finished
# review, except on PRs whose fixer answers human comments (_fixer_triggers).
_WAKES_FINISHED = frozenset(
    {Trigger.NEW_COMMITS, Trigger.REVIEW_REQUESTED, Trigger.STATE_CHANGE} | _FIXER_ONLY
)
_FINISHED = (PRState.DONE, PRState.BLOCKED, PRState.DORMANT)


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
    CI_FINISHED is not a change: observe starts a held review with it (_release_hold).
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
    notify: NotifyFn | None = None,
) -> PRRecord:
    """Apply one fetched snapshot: upsert the prs row and enqueue runs as needed.

    - Every open PR gets a row; PRs that don't qualify (4.1) stay UNTRACKED.
    - review_requested_ever is sticky once set.
    - Closed/merged PRs move to DONE with no run.
    - If the PR has an active run (db.active_run), set dirty instead of enqueuing.
    - Snoozed PRs (snoozed_until > now) don't enqueue unless the snapshot changed.
    - A reviewer run for new code (_NEW_CODE, unless a re-request is among the triggers)
      waits for green CI: review_held_since is set (to now on new commits) and the run
      starts, with CI_FINISHED, on the poll that finds the gate open (_ci_passed).
    - Posting mode comes from cfg.posting_mode(author).
    - A DONE PR of mine whose READY review is now green and mergeable pings notify.
    Returns the stored record.
    """
    with _LOCK:
        rec = _observe(conn, cfg, snap, my_teams, launcher, now)
        _ping_ready(conn, cfg, rec, notify)
        return rec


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
    rerequest = requested_before and Trigger.REVIEW_REQUESTED in triggers
    rec = _apply_triggers(conn, cfg, rec, prev, snap, triggers, rerequest, launcher, now)
    rec = _release_hold(conn, cfg, rec, snap, launcher, now)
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
    notify: NotifyFn | None = None,
) -> None:
    """Transition after a run (4.2). Called by the launcher after db.finish_run (and, for a
    fixer, after its work was pushed and posted).

    Reviewer: CONTINUE -> FIXING (my PR, fixer enabled) or WAITING; READY/REJECT/CLOSED -> DONE.
    Fixer: CONTINUE -> REVIEWING (enqueue FOLLOW_UP reviewer); DONE -> DONE, or WAITING
    while a review is held for green CI; BLOCKED -> BLOCKED.
    A fixer run that pushed (run.pushed_sha) makes that commit the PR's head, unless the
    poller already saw the head move.
    Fixer runs increment round_count; past fixer.max_rounds -> BLOCKED.
    Failed run (result.ok False): state unchanged. If the PR is dirty, clear it and
    enqueue a FOLLOW_UP run of the right kind.
    A follow-up reviewer for a head other than the run's (the fixer's push, or commits
    seen during the run) is held for green CI instead (WAITING), as in observe.
    On my PRs, notify gets the ready, rejected, and blocked pings.
    """
    with _LOCK:
        _on_run_finished(conn, cfg, run, result, launcher, now, notify)


def _on_run_finished(
    conn: sqlite3.Connection,
    cfg: Config,
    run: RunRecord,
    result: RunResult,
    launcher: Launcher,
    now: datetime,
    notify: NotifyFn | None = None,
) -> None:
    pr = db.get_pr(conn, run.repo, run.number)
    # Closed PRs stay DONE; manual runs on untracked PRs don't start tracking them.
    if pr is None or pr.gh_state != "open" or pr.state == PRState.UNTRACKED:
        if pr and pr.dirty:
            db.update_pr(conn, pr.repo, pr.number, dirty=False)
        return

    pushed = bool(run.pushed_sha) and pr.head_sha == run.head_sha
    if pushed:
        # The poller sees the fixer's push a cycle later (and GitHub's refs/pull a moment
        # later), so the follow-up targets the pushed commit, not the stale stored head;
        # storing it also keeps the poller from taking the push for new commits. A head
        # the poller already saw move is at least as new, so it stays.
        pr = replace(pr, head_sha=run.pushed_sha)
    rounds = pr.round_count + (run.kind == RunKind.FIXER)
    state, follow_up = _next_state(cfg, pr, run.kind, result, rounds)
    if follow_up is None and pr.dirty and state != PRState.BLOCKED:
        follow_up = RunKind.FIXER if state == PRState.FIXING else RunKind.REVIEWER
        state = PRState.FIXING if follow_up == RunKind.FIXER else PRState.REVIEWING
    held = pr.review_held_since
    reviewed = run.kind == RunKind.REVIEWER and result.ok and pr.head_sha == run.head_sha
    if reviewed and result.outcome != Outcome.CONTINUE:
        held = None  # a final verdict on this head: green CI has nothing to add
    if follow_up == RunKind.REVIEWER and pr.head_sha != run.head_sha:
        # New code since the run started: its review waits for green CI. A push of the
        # fixer's is a head first seen now.
        held, follow_up, state = (now if pushed else held or now), None, PRState.WAITING
    elif run.kind == RunKind.FIXER and state == PRState.DONE and held:
        state = PRState.WAITING  # nothing to fix, but the held review is still to come
    if follow_up:
        launcher.enqueue(_request(cfg, pr, follow_up, Trigger.FOLLOW_UP))
    db.update_pr(
        conn,
        pr.repo,
        pr.number,
        state=state,
        round_count=rounds,
        dirty=False,
        head_sha=pr.head_sha,
        review_held_since=held,
    )
    if notify is None or not cfg.is_mine(pr.author) or not result.ok:
        return
    if state == PRState.BLOCKED and pr.state != PRState.BLOCKED:
        if _first_ping(conn, "blocked", pr):
            reason = result.detail if result.outcome == Outcome.BLOCKED else None
            reason = reason or f"{rounds} of {cfg.fixer.max_rounds} fixer rounds used"
            notify(f":warning: Fixer blocked on {_link(pr)}: {reason}.")
    elif (
        run.kind == RunKind.REVIEWER
        and result.outcome == Outcome.REJECT
        and _first_ping(conn, "rejected", pr)
    ):
        detail = f": {result.detail}" if result.detail else ""
        notify(f":x: The agent review recommends rejecting {_link(pr)}{detail}.")
    _ping_ready(conn, cfg, db.get_pr(conn, pr.repo, pr.number), notify)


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
    rerequest: bool,
    launcher: Launcher,
    now: datetime,
) -> PRRecord:
    """Decide state, dirty, the review hold, and whether to enqueue; returns the record."""
    if snap.gh_state != "open":
        return replace(rec, state=PRState.DONE, review_held_since=None)
    if not (cfg.is_mine(snap.author) or rec.review_requested_ever):
        return replace(rec, state=PRState.UNTRACKED)

    state = rec.state
    if state in (PRState.DONE, PRState.BLOCKED):
        wakes = _WAKES_FINISHED | (_fixer_triggers(cfg, snap.author) & {Trigger.HUMAN_COMMENT})
        triggers = [t for t in triggers if t in wakes]
    newly_tracked = state == PRState.UNTRACKED
    kind = _run_kind(cfg, snap.author, triggers)
    if kind is None:
        # Recorded but nothing to run (e.g. CI failure in v0): just wake or start tracking.
        woke = triggers and state == PRState.DORMANT
        return replace(rec, state=PRState.WAITING) if newly_tracked or woke else rec

    active = db.active_run(conn, rec.repo, rec.number)
    if _NEW_CODE.intersection(triggers) and not rerequest:
        # New code's review waits for green CI, even while the fixer takes the same poll
        # (CI already red, say); a new push restarts the hold on its head.
        if rec.review_held_since is None or Trigger.NEW_COMMITS in triggers:
            rec = replace(rec, review_held_since=now)
        if kind == RunKind.REVIEWER:
            if active or not _ci_passed(cfg, snap, rec.review_held_since, now):
                if state in _FINISHED:  # a person woke the loop: a fresh set of rounds
                    rec = replace(rec, round_count=0)
                if active:
                    return replace(rec, state=PRState.REVIEWING) if newly_tracked else rec
                return replace(rec, state=PRState.WAITING)
            rec = replace(rec, review_held_since=None)
    if active:
        if newly_tracked:  # e.g. a manual run is in flight when the request arrives
            rec = replace(rec, state=PRState.REVIEWING)
        # A queued run of the same kind will see the latest head when it starts.
        pending_same = active.status == RunStatus.QUEUED and active.kind == kind
        return rec if pending_same else replace(rec, dirty=True)
    changed = prev is None or prev.last_snapshot_hash != rec.last_snapshot_hash
    snoozed = rec.snoozed_until is not None and rec.snoozed_until > now
    if snoozed and not changed:
        return replace(rec, state=PRState.WAITING) if newly_tracked else rec

    launcher.enqueue(_request(cfg, rec, kind, _primary(cfg, snap.author, kind, triggers)))
    if state in _FINISHED and any(t not in _FIXER_ONLY for t in triggers):
        # A person woke the loop up (CI or a conflict alone doesn't): a fresh set of rounds.
        rec = replace(rec, round_count=0)
    return replace(rec, state=PRState.FIXING if kind == RunKind.FIXER else PRState.REVIEWING)


def _release_hold(
    conn: sqlite3.Connection,
    cfg: Config,
    rec: PRRecord,
    snap: PRSnapshot,
    launcher: Launcher,
    now: datetime,
) -> PRRecord:
    """Start the held review once its gate opens, when no run is active and the PR isn't
    snoozed; returns the updated record."""
    held = rec.review_held_since
    if held is None or rec.state == PRState.UNTRACKED or rec.gh_state != "open":
        return rec
    if rec.snoozed_until is not None and rec.snoozed_until > now:
        return rec
    if db.active_run(conn, rec.repo, rec.number) or not _ci_passed(cfg, snap, held, now):
        return rec
    log.info("%s#%d: CI passed %s after the hold began", rec.repo, rec.number, now - held)
    launcher.enqueue(_request(cfg, rec, RunKind.REVIEWER, Trigger.CI_FINISHED))
    return replace(rec, review_held_since=None, state=PRState.REVIEWING)


def _ci_passed(cfg: Config, snap: PRSnapshot, held_since: datetime, now: datetime) -> bool:
    """The green-CI gate (4.3): every check that counts passed on the head, or it has gone
    NO_CHECKS_WAIT without any checks since the hold began. Never while runs on the head
    wait for a maintainer's approval."""
    if snap.held_runs:
        return False
    if not snap.checks:
        return now - held_since >= NO_CHECKS_WAIT
    return checks_state(snap.checks, cfg.review.ignore_checks) in (None, "success")


def _fixer_triggers(cfg: Config, author: str) -> frozenset[Trigger]:
    """The triggers the fixer acts on for a PR by author (4.4); none without the fixer."""
    if not cfg.fixer_enabled_for(author):
        return frozenset()
    f = cfg.fixer
    return frozenset(
        t
        for t, on in (
            (Trigger.CONFLICT, f.handle_merge_conflicts),
            (Trigger.CI_FAILED, f.handle_ci_failures),
            (Trigger.HUMAN_COMMENT, f.respond_to_human_comments),
        )
        if on
    )


def _run_kind(cfg: Config, author: str, triggers: list[Trigger]) -> RunKind | None:
    """Which agent these triggers call for (4.1): the fixer if it acts on any of them,
    else the reviewer unless they are all fixer-only."""
    if _fixer_triggers(cfg, author).intersection(triggers):
        return RunKind.FIXER
    if any(t not in _FIXER_ONLY for t in triggers):
        return RunKind.REVIEWER
    return None


def _primary(cfg: Config, author: str, kind: RunKind, triggers: list[Trigger]) -> Trigger:
    """The trigger recorded on the run: the first one that kind of agent acts on."""
    if kind == RunKind.FIXER:
        return next(t for t in triggers if t in _fixer_triggers(cfg, author))
    return next(t for t in triggers if t not in _FIXER_ONLY)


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


def _link(pr: PRRecord) -> str:
    return f"<{pr.url}|{pr.repo.split('/')[-1]}#{pr.number}> {pr.title}"


def _ping_ready(
    conn: sqlite3.Connection, cfg: Config, pr: PRRecord | None, notify: NotifyFn | None
) -> None:
    """Ping once per head that my DONE PR is ready to merge: its latest review, of this
    head, says READY, CI is green (or there is none), and GitHub reports no conflict."""
    if notify is None or pr is None or not cfg.is_mine(pr.author) or pr.state != PRState.DONE:
        return
    if handoff.is_jingles_draft(cfg, pr):  # handoff.hand_off says whom it asked instead
        return
    if pr.gh_state != "open" or pr.checks_state not in (None, "success"):
        return
    if pr.mergeable != "MERGEABLE":
        return
    review = db.latest_review(conn, pr.repo, pr.number)
    if review is None or review.outcome != Outcome.READY or review.head_sha != pr.head_sha:
        return
    if _first_ping(conn, "ready", pr):
        notify(f":white_check_mark: Ready to merge: {_link(pr)}")


def _first_ping(conn: sqlite3.Connection, event: str, pr: PRRecord) -> bool:
    """True, and records it, if no event ping was sent for this head yet. A person's
    comment can wake a blocked PR, and a fixer that blocks again on the same head must
    not ping twice (jgchn/jingles#30)."""
    key = db.ping_kv_key(event, pr.repo, pr.number)
    if db.get_kv(conn, key) == pr.head_sha:
        return False
    db.set_kv(conn, key, pr.head_sha)
    return True


def _request(cfg: Config, pr: PRRecord, kind: RunKind, trigger: Trigger) -> RunRequest:
    return RunRequest(
        repo=pr.repo,
        number=pr.number,
        kind=kind,
        trigger=trigger,
        head_sha=pr.head_sha,
        posting=cfg.posting_mode(pr.author),
    )
