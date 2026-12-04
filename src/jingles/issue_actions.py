"""Carrying out the issue agents' decisions on GitHub (DESIGN.md 4.9 and 8).

Neither issue agent holds a token that can write. When a run finishes, the controller
checks what it wrote and acts as me:

The issue reviewer's triage.json. Dropped, with a new reviewer run queued, if a person
commented or the issue changed during the run. Refused (the run fails, with an alert) if
it mentions anyone who isn't me, in the thread, or a commit author of the repo, or more
than MAX_MENTIONS people; reopens an issue Jingles didn't close; asks someone it may not
(me, the author, a bot, someone who declined, while another ask is open); or assigns
anyone but me without their consent (a thumbs-up or heart on Jingles' ask, or the reply
it cites, written by them after the ask). A close of an issue people reopened twice is
never carried out: Chime tells me instead. Otherwise, in order: the one comment (with an
`<!-- issue-reviewer run=N -->` marker, and skipped if GitHub already shows it, so a retry
after a crash never posts twice), then the close or reopen, the ask, and the assignment.

The issue implementer's commits and impl.json: pushed to a new branch jingles/issue-<n>
(fixing.push_new_branch: the bundle descends from the default branch tip the run checked
out, its commit messages pass the trailer policy, and the branch must not exist), then a
draft PR from it whose body ends with `Fixes #<n>`, only while the issue is open and still
assigned to me. A question (NEEDS_INPUT) is posted on the issue, and the answer brings the
implementer back; BLOCKED goes to Chime, and "already done" brings the reviewer back.

Every action is logged in db issue_actions for the digest.
"""

import json
import logging
import re
import sqlite3
import subprocess
from dataclasses import replace
from datetime import datetime

from jingles import db, issues
from jingles.config import Config
from jingles.db import RunRecord, WatchedIssue
from jingles.fixing import Applied, FixError, marked, push_new_branch
from jingles.github import GitHubError
from jingles.types import (
    GitHubAPI,
    IssueDetail,
    Launcher,
    NotifyFn,
    Outcome,
    RunKind,
    RunRequest,
    RunResult,
    TriagePayload,
    Trigger,
    utcnow,
)

log = logging.getLogger(__name__)

MAX_MENTIONS = 3
BRANCH = "jingles/issue-{number}"
_MENTION = re.compile(r"(?<![\w`/])@([A-Za-z0-9](?:[A-Za-z0-9-]{0,38}))\b")


class Refused(Exception):
    """The decision breaks a rule an agent can't override; the run fails with an alert."""


def reviewer_marker(run_id: int) -> str:
    return f"<!-- issue-reviewer run={run_id} -->"


def implementer_marker(run_id: int) -> str:
    return f"<!-- issue-implementer run={run_id} -->"


def mentions(text: str) -> list[str]:
    """The @logins text mentions, in order, once each (case-insensitively)."""
    seen: dict[str, str] = {}
    for login in _MENTION.findall(text):
        seen.setdefault(login.lower(), login)
    return list(seen.values())


def apply_issue(
    conn: sqlite3.Connection,
    cfg: Config,
    github: GitHubAPI,
    token: str,
    launcher: Launcher,
    run: RunRecord,
    result: RunResult,
    notify: NotifyFn | None = None,
    now: datetime | None = None,
) -> Applied:
    """Carry out a finished issue run's decision (module docstring). A refused decision or
    a failed push or GitHub error fails the run, with an alert; only an unexpected
    exception is left to the caller."""
    if not result.ok:
        return Applied(result)
    now = now or utcnow()
    try:
        if run.kind == RunKind.ISSUE_REVIEWER:
            return _apply_triage(conn, cfg, github, launcher, run, result, notify, now)
        return _apply_impl(conn, cfg, github, token, launcher, run, result, notify, now)
    except (Refused, FixError, GitHubError, subprocess.SubprocessError, OSError) as e:
        log.warning("applying %s run %s failed: %s", run.kind, run.id, e)
        error = f"applying the decision failed: {e}"
        return Applied(replace(result, ok=False, error=error), alert=f"{_where(run)}: {error}")


# --- the issue reviewer --------------------------------------------------------------


def _apply_triage(
    conn: sqlite3.Connection,
    cfg: Config,
    github: GitHubAPI,
    launcher: Launcher,
    run: RunRecord,
    result: RunResult,
    notify: NotifyFn | None,
    now: datetime,
) -> Applied:
    triage = result.triage
    if triage is None or result.outcome == Outcome.NOTHING:
        return Applied(result)
    context = issues.read_context(cfg.cluster.run_dir(run.id))
    issue = github.get_issue(run.repo, run.number)
    marker = reviewer_marker(run.id)
    posted = next((c for c in issue.comments if marker in c.body), None)
    if posted is None and issues.issue_moved(context, issue):
        launcher.enqueue(_rerun(run, RunKind.ISSUE_REVIEWER))
        note = "the issue changed during the run; a new run looks again"
        return Applied(replace(result, detail=note))
    row = db.get_watched_issue(conn, run.repo, run.number)
    if row is None:
        raise Refused("the issue is not watched")
    if triage.watch_paths:
        db.update_watched_issue(
            conn, run.repo, run.number, watch_paths_json=_json(triage.watch_paths)
        )
    if not triage.acts:
        return Applied(result)
    if triage.close and row.human_reopens >= 2:
        if notify:
            notify(
                f"People reopened {issue.url} twice, so Jingles left it open, but it would close"
                f" it again: {triage.summary}"
            )
        return Applied(replace(result, detail="not closed: people reopened it twice"))
    asks = db.list_issue_asks(conn, run.repo, run.number)
    if posted is None:  # a retry after a crash has passed these checks already
        _check(cfg, github, issue, row, asks, triage)

    url = issue.url
    if triage.comment and posted is None:
        comment = github.create_issue_comment(run.repo, run.number, marked(triage.comment, marker))
        url, comment_id = comment.html_url, comment.id
    elif posted is not None:
        url, comment_id = f"{issue.url}#issuecomment-{posted.id}", posted.id
    else:
        comment_id = None
    actions = []
    if triage.close:  # already closed: an earlier attempt of this same run closed it
        if issue.state == "open":
            reason = "not_planned" if triage.close == "duplicate" else triage.close
            github.set_issue_state(run.repo, run.number, "closed", reason)
        db.update_watched_issue(conn, run.repo, run.number, state="closed", closed_by_jingles=True)
        actions.append("close")
    if triage.reopen and issue.state == "closed":
        github.set_issue_state(run.repo, run.number, "open")
        db.update_watched_issue(
            conn,
            run.repo,
            run.number,
            state="open",
            closed_by_jingles=False,
            jingles_reopened_at=now,
        )
        actions.append("reopen")
    if triage.ask and comment_id is not None:
        db.add_issue_ask(conn, run.repo, run.number, triage.ask, comment_id, run.id, now)
        actions.append("ask")
    if triage.assign:
        _assign(conn, github, run, issue, asks, triage.assign, now)
        actions.append("assign")
    action = actions[0] if actions else "comment"
    db.add_issue_action(conn, run.repo, run.number, run.id, action, triage.summary, url, now)
    return Applied(result, replies=1 if comment_id else 0)


def _check(
    cfg: Config,
    github: GitHubAPI,
    issue: IssueDetail,
    row: WatchedIssue,
    asks: list[db.IssueAsk],
    triage: TriagePayload,
) -> None:
    """Raise Refused if the decision breaks a rule (module docstring)."""
    me = cfg.owner.lower()
    people = {issue.author.lower(), *(a.lower() for a in issue.assignees)}
    people |= {c.author.lower() for c in issue.comments}
    named = mentions(triage.comment)
    if len(named) > MAX_MENTIONS:
        raise Refused(f"the comment mentions {len(named)} people, more than {MAX_MENTIONS}")
    for login in named:
        known = login.lower() in (me, *people)
        if not known and not github.has_commits_by(issue.repo, login):
            raise Refused(f"@{login} isn't in the thread or a commit author of {issue.repo}")
    if triage.close and issue.state != "open":
        raise Refused("the issue is not open")
    if triage.reopen and not (issue.state == "closed" and row.closed_by_jingles):
        raise Refused("Jingles only reopens issues it closed")
    if triage.ask:
        who = triage.ask.lower()
        declined = {a.login.lower() for a in asks if a.outcome == "declined"}
        if who in (me, issue.author.lower()) or issues.is_bot(who) or who in declined:
            raise Refused(f"Jingles may not ask @{triage.ask} (me, the author, a bot, or declined)")
        if any(a.outcome == "open" for a in asks):
            raise Refused("another ask on the issue is still open")
    for login in triage.assign:
        if login.lower() == me:
            others = [a for a in issue.assignees if a.lower() != me]
            if others or issue.open_prs:
                raise Refused("the issue already has an owner or an open PR")
        elif not _consented(github, issue, asks, login, triage.consent_comment_id):
            raise Refused(f"@{login} hasn't agreed to take the issue")


def _consented(
    github: GitHubAPI,
    issue: IssueDetail,
    asks: list[db.IssueAsk],
    login: str,
    consent_comment_id: int | None,
) -> bool:
    """Whether login said yes to an ask of Jingles': a thumbs-up or heart on it, or the
    comment the reviewer cites, written by them after the ask."""
    for ask in asks:
        if ask.login.lower() != login.lower() or ask.outcome not in ("open", "lapsed"):
            continue
        reactions = github.comment_reactions(issue.repo, ask.comment_id)
        if any(who.lower() == login.lower() and c in issues.CONSENT for who, c in reactions):
            return True
        for c in issue.comments:
            theirs = c.id == consent_comment_id and c.author.lower() == login.lower()
            if theirs and c.created_at > ask.asked_at:
                return True
    return False


def _assign(
    conn: sqlite3.Connection,
    github: GitHubAPI,
    run: RunRecord,
    issue: IssueDetail,
    asks: list[db.IssueAsk],
    logins: tuple[str, ...],
    now: datetime,
) -> None:
    after = {a.lower() for a in github.add_assignees(run.repo, run.number, list(logins))}
    for ask in asks:
        if ask.login.lower() in {lg.lower() for lg in logins} and ask.outcome in ("open", "lapsed"):
            outcome = "accepted" if ask.login.lower() in after else "unassignable"
            db.settle_issue_ask(conn, ask.id, outcome, now)
    db.update_watched_issue(conn, run.repo, run.number, assignees_json=_json(sorted(after)))


# --- the issue implementer -----------------------------------------------------------


def _apply_impl(
    conn: sqlite3.Connection,
    cfg: Config,
    github: GitHubAPI,
    token: str,
    launcher: Launcher,
    run: RunRecord,
    result: RunResult,
    notify: NotifyFn | None,
    now: datetime,
) -> Applied:
    issue_url = f"https://github.com/{run.repo}/issues/{run.number}"
    marker = implementer_marker(run.id)
    if result.outcome == Outcome.NEEDS_INPUT:
        question = (result.detail or "").strip()
        if not question:
            raise Refused("NEEDS_INPUT without a question")
        issue = github.get_issue(run.repo, run.number)
        if not any(marker in c.body for c in issue.comments):
            comment = github.create_issue_comment(run.repo, run.number, marked(question, marker))
            issue_url = comment.html_url
        db.update_watched_issue(conn, run.repo, run.number, question_at=now)
        db.add_issue_action(
            conn, run.repo, run.number, run.id, "question", f"Asked: {question}", issue_url, now
        )
        return Applied(result, replies=1)
    if result.outcome == Outcome.BLOCKED:
        detail = result.detail or "no reason given"
        if detail.lower().startswith("already done"):
            launcher.enqueue(_rerun(run, RunKind.ISSUE_REVIEWER))
        elif notify:
            notify(f"The implementer is blocked on {issue_url}: {detail}")
        return Applied(result)
    if not result.fix_commit:
        return Applied(result)  # DONE with nothing to publish
    if result.impl is None:
        raise Refused("the implementer committed but wrote no impl.json (title and body)")
    issue = github.get_issue(run.repo, run.number)
    if issue.state != "open" or cfg.owner.lower() not in map(str.lower, issue.assignees):
        note = "not published: the issue closed or I'm no longer assigned"
        return Applied(replace(result, detail=note))
    context = issues.read_context(cfg.cluster.run_dir(run.id))
    base = context["default_branch"]
    branch = BRANCH.format(number=run.number)
    existing = github.branch_sha(run.repo, branch)
    if existing is None:
        push_new_branch(cfg, token, run, result.fix_commit, base, branch)
    elif existing != result.fix_commit:  # someone's, or an earlier run's: never overwritten
        raise FixError(f"branch {branch} already exists")
    url = github.pull_for_branch(run.repo, branch)
    if url is None:
        body = marked(f"{result.impl.body}\n\nFixes #{run.number}", marker)
        url = github.create_pull(run.repo, branch, base, result.impl.title, body, draft=True)
    db.update_watched_issue(conn, run.repo, run.number, pr_url=url)
    summary = f"Opened a draft PR: {result.impl.title}"
    db.add_issue_action(conn, run.repo, run.number, run.id, "pr", summary, url, now)
    return Applied(result, pushed_sha=result.fix_commit)


# --- helpers -----------------------------------------------------------------------


def _rerun(run: RunRecord, kind: RunKind) -> RunRequest:
    return RunRequest(run.repo, run.number, kind, Trigger.FOLLOW_UP, "", "auto")


def _where(run: RunRecord) -> str:
    return f"{run.repo}#{run.number}"


def _json(values: list[str] | tuple[str, ...]) -> str:
    return json.dumps(list(values))
