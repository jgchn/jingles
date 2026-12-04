"""Tests for the issue agents (DESIGN.md 4.9): the watcher (jingles.issues), what the
controller does with their decisions (jingles.issue_actions), and their payloads."""

import json
import subprocess
from dataclasses import dataclass, field, replace
from datetime import datetime, timedelta
from pathlib import Path

import pytest

from conftest import NOW, OWNER, REPO, FakeGitHub, FakeLauncher, install_agent_config
from jingles import db, fixing, issue_actions, issues
from jingles.config import Config
from jingles.jobs import BUNDLE_FILE, ISSUE_CONTEXT_FILE, agent_run
from jingles.jobs.launcher import JobLauncher
from jingles.types import (
    IssueComment,
    IssueDetail,
    IssueEvent,
    IssueListItem,
    IssueThreadComment,
    Outcome,
    RunKind,
    RunRequest,
    RunResult,
    RunStatus,
    Trigger,
    is_agent_comment,
    parse_impl,
    parse_triage,
)
from test_jobs_launcher import FakeBatch

N = 2819
URL = f"https://github.com/{REPO}/issues/{N}"


@dataclass
class IssueHub(FakeGitHub):
    """FakeGitHub plus the issue endpoints, over IssueDetail objects tests edit."""

    details: dict[int, IssueDetail] = field(default_factory=dict)
    reacted: dict[int, list[tuple[str, str]]] = field(default_factory=dict)
    states: list[tuple[int, str, str | None]] = field(default_factory=list)
    assigned: list[tuple[int, tuple[str, ...]]] = field(default_factory=list)
    unassignable: set[str] = field(default_factory=set)
    committers: set[str] = field(default_factory=set)
    branches: dict[str, str] = field(default_factory=dict)
    pulls: list[dict] = field(default_factory=list)
    clock: datetime = NOW

    def add_issue(self, number: int = N, **overrides) -> IssueDetail:
        issue = IssueDetail(
            repo=REPO,
            number=number,
            title="Stream phased workloads",
            body="GeneratePhased builds every request up front.",
            author="sriumcp",
            url=f"https://github.com/{REPO}/issues/{number}",
            state="open",
            created_at=NOW - timedelta(days=1),
            updated_at=NOW - timedelta(days=1),
        )
        self.details[number] = replace(issue, **overrides)
        return self.details[number]

    def tick(self) -> datetime:
        """Now, a minute after the last change: when the next poll happens."""
        self.clock += timedelta(minutes=1)
        return self.clock

    def update(self, number: int = N, **changes) -> IssueDetail:
        self.clock += timedelta(minutes=1)
        issue = replace(self.details[number], updated_at=self.clock, **changes)
        self.details[number] = issue
        return issue

    def comment(self, author: str, body: str, number: int = N) -> IssueThreadComment:
        issue = self.details[number]
        c = IssueThreadComment(
            id=1000 + len(issue.comments),
            author=author,
            body=body,
            created_at=self.clock + timedelta(minutes=1),
            is_agent=is_agent_comment(body, author, OWNER),
        )
        self.update(number, comments=(*issue.comments, c))
        return c

    def event(self, kind: str, actor: str, number: int = N, **fields) -> None:
        issue = self.details[number]
        e = IssueEvent(kind, actor, self.clock + timedelta(minutes=1), **fields)
        self.update(number, events=(*issue.events, e))

    # --- types.GitHubAPI ---------------------------------------------------------------

    def list_issue_items(self, repo: str, since: datetime | None) -> list[IssueListItem]:
        return [
            IssueListItem(repo, i.number, i.state, i.updated_at, i.locked, i.labels)
            for i in self.details.values()
            if (i.state == "open" if since is None else i.updated_at >= since)
        ]

    def get_issue(self, repo: str, number: int) -> IssueDetail:
        self.calls.append(f"get_issue {number}")
        return self.details[number]

    def comment_reactions(self, repo: str, comment_id: int) -> list[tuple[str, str]]:
        return list(self.reacted.get(comment_id, []))

    def create_issue_comment(self, repo: str, number: int, body: str) -> IssueComment:
        c = self.comment(OWNER, body, number)
        return IssueComment(c.id, OWNER, body, f"{self.details[number].url}#issuecomment-{c.id}")

    def set_issue_state(self, repo: str, number: int, state: str, reason: str | None = None):
        self.states.append((number, state, reason))
        self.update(number, state=state)

    def add_assignees(self, repo: str, number: int, logins) -> tuple[str, ...]:
        ok = tuple(lg for lg in logins if lg not in self.unassignable)
        self.assigned.append((number, ok))
        issue = self.details[number]
        self.update(number, assignees=tuple(dict.fromkeys((*issue.assignees, *ok))))
        return self.details[number].assignees

    def default_branch(self, repo: str) -> str:
        return "main"

    def has_commits_by(self, repo: str, login: str) -> bool:
        return login in self.committers

    def branch_sha(self, repo: str, branch: str) -> str | None:
        return self.branches.get(branch)

    def pull_for_branch(self, repo: str, branch: str) -> str | None:
        return next((p["url"] for p in self.pulls if p["head"] == branch), None)

    def create_pull(self, repo, head, base, title, body, draft=True) -> str:
        url = f"https://github.com/{repo}/pull/{9000 + len(self.pulls)}"
        self.pulls.append(dict(head=head, base=base, title=title, body=body, draft=draft, url=url))
        return url


@pytest.fixture
def hub() -> IssueHub:
    return IssueHub()


@pytest.fixture
def issues_cfg(cfg: Config) -> Config:
    on = cfg.issues.model_copy(update={"enabled": True, "implementer": True})
    return cfg.model_copy(update={"issues": on})


@pytest.fixture
def watcher(issues_cfg: Config, hub: IssueHub, fake_launcher: FakeLauncher, alert):
    return issues.IssueWatcher(issues_cfg, hub, fake_launcher, alert)


def _kinds(launcher: FakeLauncher) -> list[tuple[RunKind, Trigger]]:
    return [(r.kind, r.trigger) for r in launcher.requests]


def _start(conn, cfg: Config, hub: IssueHub, kind: RunKind = RunKind.ISSUE_REVIEWER, n: int = N):
    """A run of kind on issue n whose context was written, as the launcher does at start."""
    req = RunRequest(REPO, n, kind, Trigger.HUMAN_COMMENT, "", "auto")
    run = db.get_run(conn, db.create_run(conn, req, "m", NOW))
    run_dir = cfg.cluster.run_dir(run.id)
    run_dir.mkdir(parents=True, exist_ok=True)
    assert issues.write_issue_context(conn, cfg, hub, run, run_dir, NOW)
    return run


def _result(run, triage: dict | None = None, outcome: Outcome = Outcome.ACTED, **kw) -> RunResult:
    parsed = parse_triage(triage) if triage is not None else None
    return RunResult(run.id, True, outcome, triage=parsed, **kw)


def _apply(conn, cfg, hub, run, result, launcher=None, pings=None):
    notify = pings.append if pings is not None else None
    return issue_actions.apply_issue(
        conn, cfg, hub, "token", launcher or FakeLauncher(), run, result, notify, NOW
    )


# --- payloads ----------------------------------------------------------------------


def test_parse_triage_accepts_a_full_decision() -> None:
    t = parse_triage(
        {
            "comment": "Could I assign this to you, @susiejojo? You wrote most of cache.go.",
            "ask": "susiejojo",
            "watch_paths": ["sim/kv/cache.go"],
            "summary": "Asked susiejojo.",
            "extra": "ignored",
        }
    )
    assert (t.ask, t.watch_paths, t.acts) == ("susiejojo", ("sim/kv/cache.go",), True)
    assert parse_triage(t.to_dict()) == t


@pytest.mark.parametrize(
    "raw",
    [
        [],
        {"close": {"reason": "completed"}, "summary": "s"},  # a close needs its evidence
        {"comment": "x", "close": {"reason": "stale"}, "summary": "s"},
        {"comment": "x", "close": {"reason": "duplicate"}, "summary": "s"},
        {"comment": "x", "close": {"reason": "completed"}, "reopen": True, "summary": "s"},
        {"comment": "x", "close": {"reason": "completed"}, "assign": ["jgchn"], "summary": "s"},
        {"comment": "Could you take this?", "ask": "bob", "summary": "s"},  # not mentioned
        {"comment": "@bob?", "ask": "bob; rm -rf", "summary": "s"},
        {"comment": "x"},  # acts without a summary
        {"assign": "jgchn", "summary": "s"},
        {"watch_paths": ["../etc/passwd"]},
        {"consent_comment_id": -1},
    ],
)
def test_parse_triage_refuses_bad_decisions(raw) -> None:
    with pytest.raises(ValueError):
        parse_triage(raw)


def test_parse_impl() -> None:
    assert parse_impl({"title": " Stream phased workloads ", "body": "b"}).title == (
        "Stream phased workloads"
    )
    for raw in ({"title": ""}, {"title": "a\nb"}, {"title": "t", "body": 3}, "x"):
        with pytest.raises(ValueError):
            parse_impl(raw)


# --- watching ------------------------------------------------------------------------


def test_first_poll_backfills_open_issues_without_fetching_them(
    watcher, conn, hub: IssueHub, fake_launcher: FakeLauncher
) -> None:
    hub.add_issue()
    hub.add_issue(N + 1, state="closed")
    hub.add_issue(N + 2, labels=("tracking",), locked=True)
    watcher.poll_repo(conn, REPO, NOW)
    assert _kinds(fake_launcher) == [(RunKind.ISSUE_REVIEWER, Trigger.BACKFILL)]
    assert not [c for c in hub.calls if c.startswith("get_issue")]
    assert db.get_watched_issue(conn, REPO, N + 1) is None
    # Nothing changed: the next poll fetches and starts nothing.
    watcher.poll_repo(conn, REPO, hub.tick())
    assert len(fake_launcher.requests) == 1 and not hub.calls


def test_backfill_never_counts_reopens_from_before_jingles_watched(
    watcher, conn, hub: IssueHub, fake_launcher: FakeLauncher
) -> None:
    old = NOW - timedelta(days=30)
    hub.add_issue(events=(IssueEvent("reopened", "bob", old), IssueEvent("reopened", "bob", old)))
    watcher.poll_repo(conn, REPO, NOW)
    hub.comment("bob", "Any news?")
    watcher.poll_repo(conn, REPO, hub.tick())
    assert db.get_watched_issue(conn, REPO, N).human_reopens == 0
    assert _kinds(fake_launcher)[-1] == (RunKind.ISSUE_REVIEWER, Trigger.HUMAN_COMMENT)


def test_without_backfill_old_issues_wait_for_a_change(
    issues_cfg: Config, conn, hub: IssueHub, fake_launcher: FakeLauncher, alert
) -> None:
    cfg = issues_cfg.model_copy(
        update={"issues": issues_cfg.issues.model_copy(update={"backfill": False})}
    )
    watcher = issues.IssueWatcher(cfg, hub, fake_launcher, alert)
    hub.add_issue(comments=(IssueThreadComment(1, "bob", "old", NOW - timedelta(days=1)),))
    watcher.poll_repo(conn, REPO, NOW)
    assert fake_launcher.requests == []
    hub.comment("bob", "Any news?")
    watcher.poll_repo(conn, REPO, hub.tick())
    assert _kinds(fake_launcher) == [(RunKind.ISSUE_REVIEWER, Trigger.HUMAN_COMMENT)]


def test_new_issue_and_human_comments_start_the_reviewer_but_jingles_comments_dont(
    watcher, conn, hub: IssueHub, fake_launcher: FakeLauncher, issues_cfg: Config
) -> None:
    watcher.poll_repo(conn, REPO, NOW)  # nothing open: the cursor is set
    hub.add_issue(updated_at=NOW + timedelta(minutes=1))
    watcher.poll_repo(conn, REPO, hub.tick())
    assert _kinds(fake_launcher) == [(RunKind.ISSUE_REVIEWER, Trigger.NEW_ISSUE)]
    _start(conn, issues_cfg, hub)  # the run reads the issue: all of it is seen now

    hub.comment(OWNER, "Looks fixed.\n\n<!-- issue-reviewer run=1 -->")
    hub.comment("dependabot[bot]", "Bump")
    watcher.poll_repo(conn, REPO, hub.tick())
    assert len(fake_launcher.requests) == 1

    hub.comment("bob", "It isn't, see #2900.")
    watcher.poll_repo(conn, REPO, hub.tick())
    assert _kinds(fake_launcher)[-1] == (RunKind.ISSUE_REVIEWER, Trigger.HUMAN_COMMENT)


def test_edits_and_reopens_by_people_start_the_reviewer(
    watcher, conn, hub: IssueHub, fake_launcher: FakeLauncher, issues_cfg: Config
) -> None:
    hub.add_issue()
    watcher.poll_repo(conn, REPO, NOW)
    _start(conn, issues_cfg, hub)
    hub.update(body="Now with a reproducer.")
    watcher.poll_repo(conn, REPO, hub.tick())
    assert _kinds(fake_launcher)[-1] == (RunKind.ISSUE_REVIEWER, Trigger.ISSUE_EDITED)

    db.update_watched_issue(conn, REPO, N, closed_by_jingles=True)
    _start(conn, issues_cfg, hub)
    hub.event("reopened", "sriumcp")
    watcher.poll_repo(conn, REPO, hub.tick())
    row = db.get_watched_issue(conn, REPO, N)
    assert (row.human_reopens, row.closed_by_jingles) == (1, False)
    assert _kinds(fake_launcher)[-1] == (RunKind.ISSUE_REVIEWER, Trigger.STATE_CHANGE)


def test_a_comment_on_an_issue_jingles_closed_starts_the_reviewer(
    watcher, conn, hub: IssueHub, fake_launcher: FakeLauncher, issues_cfg: Config
) -> None:
    hub.add_issue()
    watcher.poll_repo(conn, REPO, NOW)
    _start(conn, issues_cfg, hub)
    hub.update(state="closed")
    db.update_watched_issue(conn, REPO, N, closed_by_jingles=True)
    hub.comment("sriumcp", "This isn't fixed, please reopen.")
    watcher.poll_repo(conn, REPO, hub.tick())
    assert _kinds(fake_launcher)[-1] == (RunKind.ISSUE_REVIEWER, Trigger.HUMAN_COMMENT)
    # Someone else's close: comments after it start nothing.
    db.update_watched_issue(conn, REPO, N, closed_by_jingles=False)
    hub.comment("bob", "+1")
    watcher.poll_repo(conn, REPO, hub.tick())
    assert len(fake_launcher.requests) == 2


def test_assigning_me_starts_the_implementer_once(
    watcher, conn, hub: IssueHub, fake_launcher: FakeLauncher, issues_cfg: Config
) -> None:
    hub.add_issue()
    watcher.poll_repo(conn, REPO, NOW)
    _start(conn, issues_cfg, hub)
    hub.event("assigned", "bob", assignee=OWNER)
    hub.update(assignees=(OWNER,))
    watcher.poll_repo(conn, REPO, hub.tick())
    assert (RunKind.ISSUE_IMPLEMENTER, Trigger.ASSIGNED) in _kinds(fake_launcher)
    count = len(fake_launcher.requests)
    hub.update(title="Retitled")
    watcher.poll_repo(conn, REPO, hub.tick())
    assert RunKind.ISSUE_IMPLEMENTER not in [k for k, _ in _kinds(fake_launcher)[count:]]


def test_an_old_assignment_doesnt_start_the_implementer(
    watcher, conn, hub: IssueHub, fake_launcher: FakeLauncher
) -> None:
    hub.add_issue(
        assignees=(OWNER,),
        events=(IssueEvent("assigned", OWNER, NOW - timedelta(days=5), assignee=OWNER),),
    )
    watcher.poll_repo(conn, REPO, NOW)  # backfill
    hub.comment("bob", "ping")
    watcher.poll_repo(conn, REPO, hub.tick())
    assert RunKind.ISSUE_IMPLEMENTER not in [k for k, _ in _kinds(fake_launcher)]


def test_an_answer_to_the_implementers_question_brings_it_back(
    watcher, conn, hub: IssueHub, fake_launcher: FakeLauncher, issues_cfg: Config
) -> None:
    hub.add_issue(assignees=(OWNER,))
    watcher.poll_repo(conn, REPO, NOW)
    _start(conn, issues_cfg, hub, RunKind.ISSUE_IMPLEMENTER)
    db.update_watched_issue(conn, REPO, N, question_at=hub.clock)
    hub.comment("sriumcp", "Use the lazy path.")
    watcher.poll_repo(conn, REPO, hub.tick())
    assert _kinds(fake_launcher)[-1] == (RunKind.ISSUE_IMPLEMENTER, Trigger.HUMAN_COMMENT)
    assert db.get_watched_issue(conn, REPO, N).question_at is None


def _ask(conn, hub: IssueHub, login: str = "susiejojo") -> db.IssueAsk:
    c = hub.comment(OWNER, f"Could I assign this to you, @{login}?\n\n<!-- issue-reviewer -->")
    db.add_issue_ask(conn, REPO, N, login, c.id, None, hub.clock)
    return db.list_issue_asks(conn, REPO, N)[-1]


def test_a_thumbs_up_on_the_ask_assigns_them_without_a_run(
    watcher, conn, hub: IssueHub, fake_launcher: FakeLauncher
) -> None:
    hub.add_issue()
    watcher.poll_repo(conn, REPO, NOW)
    ask = _ask(conn, hub)
    hub.reacted[ask.comment_id] = [("bob", "+1")]  # only the asked person counts
    watcher.poll_repo(conn, REPO, hub.tick())
    assert hub.assigned == []
    hub.reacted[ask.comment_id].append(("susiejojo", "heart"))
    watcher.poll_repo(conn, REPO, hub.tick())
    assert hub.assigned == [(N, ("susiejojo",))]
    assert db.list_issue_asks(conn, REPO, N)[0].outcome == "accepted"
    (action,) = db.list_issue_actions(conn, NOW - timedelta(days=1))
    assert action.action == "assign"
    assert len(fake_launcher.requests) == 1  # the backfill run only


@pytest.mark.parametrize(
    ("reaction", "later", "outcome", "trigger"),
    [
        ("-1", timedelta(minutes=1), "declined", Trigger.ASK_DECLINED),
        (None, timedelta(days=4), "lapsed", Trigger.ASK_LAPSED),
    ],
)
def test_a_declined_or_unanswered_ask_brings_the_reviewer_back(
    watcher, conn, hub: IssueHub, fake_launcher: FakeLauncher, reaction, later, outcome, trigger
) -> None:
    hub.add_issue()
    watcher.poll_repo(conn, REPO, NOW)
    ask = _ask(conn, hub)
    if reaction:
        hub.reacted[ask.comment_id] = [("susiejojo", reaction)]
    watcher.poll_repo(conn, REPO, NOW + later)
    assert db.list_issue_asks(conn, REPO, N)[0].outcome == outcome
    assert _kinds(fake_launcher)[-1] == (RunKind.ISSUE_REVIEWER, trigger)


def test_context_says_what_jingles_did_and_skips_runs_no_longer_needed(
    conn, hub: IssueHub, issues_cfg: Config
) -> None:
    hub.add_issue()
    hub.comment("bob", "Repro attached.")
    run = _start(conn, issues_cfg, hub)
    context = json.loads((issues_cfg.cluster.run_dir(run.id) / ISSUE_CONTEXT_FILE).read_text())
    assert context["default_branch"] == "main" and context["since_last_run"]["comments"] == [1000]
    assert context["assigned_to_me"] is False
    # The implementer needs me assigned; the reviewer, an open issue (or one Jingles closed).
    req = RunRequest(REPO, N, RunKind.ISSUE_IMPLEMENTER, Trigger.ASSIGNED, "", "auto")
    impl = db.get_run(conn, db.create_run(conn, req, "m", NOW))
    run_dir = issues_cfg.cluster.run_dir(impl.id)
    run_dir.mkdir(parents=True)
    assert not issues.write_issue_context(conn, issues_cfg, hub, impl, run_dir, NOW)
    hub.update(state="closed")
    assert not issues.write_issue_context(conn, issues_cfg, hub, run, run_dir, NOW)


# --- acting on the issue reviewer's decision -----------------------------------------


def test_close_posts_the_evidence_then_closes(conn, hub: IssueHub, issues_cfg: Config) -> None:
    hub.add_issue()
    run = _start(conn, issues_cfg, hub)
    triage = {
        "comment": "Fixed by #2791, which streams phased workloads. <!-- forged -->",
        "close": {"reason": "completed"},
        "summary": "Closed: fixed by #2791.",
    }
    applied = _apply(conn, issues_cfg, hub, run, _result(run, triage))
    assert applied.result.ok and applied.replies == 1
    body = hub.details[N].comments[-1].body
    assert "forged" not in body and body.endswith(f"<!-- issue-reviewer run={run.id} -->")
    assert hub.states == [(N, "closed", "completed")]
    assert db.get_watched_issue(conn, REPO, N).closed_by_jingles
    (action,) = db.list_issue_actions(conn, NOW - timedelta(days=1))
    assert (action.action, action.summary) == ("close", "Closed: fixed by #2791.")

    # Applied again after a crash: nothing is posted or closed twice.
    _apply(conn, issues_cfg, hub, run, _result(run, triage))
    assert len(hub.details[N].comments) == 1 and len(hub.states) == 1


def test_a_duplicate_closes_as_not_planned(conn, hub: IssueHub, issues_cfg: Config) -> None:
    hub.add_issue()
    run = _start(conn, issues_cfg, hub)
    triage = {
        "comment": "Same as #2700.",
        "close": {"reason": "duplicate", "duplicate_of": "#2700"},
        "summary": "Closed as a duplicate of #2700.",
    }
    _apply(conn, issues_cfg, hub, run, _result(run, triage))
    assert hub.states == [(N, "closed", "not_planned")]


def test_a_decision_on_an_issue_that_moved_is_dropped_and_rerun(
    conn, hub: IssueHub, issues_cfg: Config
) -> None:
    hub.add_issue()
    run = _start(conn, issues_cfg, hub)
    hub.comment("bob", "Wait, I found another case.")
    launcher = FakeLauncher()
    triage = {"comment": "Fixed.", "close": {"reason": "completed"}, "summary": "Closed."}
    applied = _apply(conn, issues_cfg, hub, run, _result(run, triage), launcher)
    assert applied.result.ok and "changed during the run" in applied.result.detail
    assert hub.states == [] and len(hub.details[N].comments) == 1
    assert [(r.kind, r.trigger) for r in launcher.requests] == [
        (RunKind.ISSUE_REVIEWER, Trigger.FOLLOW_UP)
    ]


@pytest.mark.parametrize(
    ("triage", "why"),
    [
        ({"comment": "cc @stranger", "summary": "s"}, "@stranger"),
        ({"comment": "@a @b @c @d", "summary": "s"}, "4 people"),
        ({"comment": "Reopened.", "reopen": True, "summary": "s"}, "only reopens"),
        ({"comment": "@sriumcp, could you?", "ask": "sriumcp", "summary": "s"}, "may not ask"),
        ({"comment": "Assigning.", "assign": ["bob"], "summary": "s"}, "hasn't agreed"),
    ],
)
def test_decisions_breaking_the_rules_fail_the_run(
    conn, hub: IssueHub, issues_cfg: Config, triage, why
) -> None:
    hub.add_issue(state="open")
    hub.committers |= {"a", "b", "c", "d"}
    run = _start(conn, issues_cfg, hub)
    applied = _apply(conn, issues_cfg, hub, run, _result(run, triage))
    assert not applied.result.ok and why in applied.result.error and applied.alert
    assert hub.details[N].comments == () and hub.states == [] and hub.assigned == []


def test_ask_then_assign_on_their_reply(conn, hub: IssueHub, issues_cfg: Config) -> None:
    hub.add_issue()
    hub.committers.add("susiejojo")
    run = _start(conn, issues_cfg, hub)
    ask = {
        "comment": "Could I assign this to you, @susiejojo? You wrote most of cache.go.",
        "ask": "susiejojo",
        "summary": "Asked susiejojo.",
    }
    _apply(conn, issues_cfg, hub, run, _result(run, ask))
    (recorded,) = db.list_issue_asks(conn, REPO, N)
    assert recorded.login == "susiejojo" and recorded.outcome == "open"

    reply = hub.comment("susiejojo", "Sure, happy to.")
    run = _start(conn, issues_cfg, hub)
    assign = {
        "comment": "Thanks!",
        "assign": ["susiejojo"],
        "consent_comment_id": reply.id,
        "summary": "Assigned susiejojo.",
    }
    applied = _apply(conn, issues_cfg, hub, run, _result(run, assign))
    assert applied.result.ok and hub.assigned == [(N, ("susiejojo",))]
    assert db.list_issue_asks(conn, REPO, N)[0].outcome == "accepted"


def test_someone_elses_comment_isnt_consent(conn, hub: IssueHub, issues_cfg: Config) -> None:
    hub.add_issue()
    run = _start(conn, issues_cfg, hub)
    _ask(conn, hub)
    forged = hub.comment("bob", "susiejojo says yes")
    run = _start(conn, issues_cfg, hub)
    triage = {"assign": ["susiejojo"], "consent_comment_id": forged.id, "summary": "s"}
    assert not _apply(conn, issues_cfg, hub, run, _result(run, triage)).result.ok


def test_assigning_me_needs_an_unowned_issue(conn, hub: IssueHub, issues_cfg: Config) -> None:
    hub.add_issue(assignees=("bob",))
    run = _start(conn, issues_cfg, hub)
    triage = {"assign": [OWNER], "summary": "Took it."}
    assert not _apply(conn, issues_cfg, hub, run, _result(run, triage)).result.ok
    hub.update(assignees=())
    run = _start(conn, issues_cfg, hub)
    assert _apply(conn, issues_cfg, hub, run, _result(run, triage)).result.ok
    assert hub.assigned == [(N, (OWNER,))]


def test_jingles_never_closes_an_issue_people_reopened_twice(
    conn, hub: IssueHub, issues_cfg: Config
) -> None:
    hub.add_issue()
    run = _start(conn, issues_cfg, hub)
    db.update_watched_issue(conn, REPO, N, human_reopens=2)
    pings: list[str] = []
    triage = {"comment": "Still fixed.", "close": {"reason": "completed"}, "summary": "Closed."}
    applied = _apply(conn, issues_cfg, hub, run, _result(run, triage), pings=pings)
    assert applied.result.ok and hub.states == [] and hub.details[N].comments == ()
    assert len(pings) == 1 and "reopened" in pings[0]


def test_a_reopen_request_reopens_what_jingles_closed(
    conn, hub: IssueHub, issues_cfg: Config
) -> None:
    hub.add_issue(state="closed")
    db.upsert_watched_issue(
        conn, db.WatchedIssue(REPO, N, "closed", NOW, issues.EPOCH, NOW, closed_by_jingles=True)
    )
    hub.comment("sriumcp", "Please reopen, still broken on main.")
    run = _start(conn, issues_cfg, hub)
    triage = {"comment": "Reopened, thanks.", "reopen": True, "summary": "Reopened."}
    assert _apply(conn, issues_cfg, hub, run, _result(run, triage)).result.ok
    assert hub.states == [(N, "open", None)]
    row = db.get_watched_issue(conn, REPO, N)
    assert not row.closed_by_jingles and row.jingles_reopened_at == NOW


# --- acting on the issue implementer's work ------------------------------------------


def git(repo: Path, *args: str) -> str:
    env = {"GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": "/dev/null", "PATH": "/usr/bin:/bin"}
    cmd = ["git", "-c", "user.name=t", "-c", "user.email=t@t", *args]
    return subprocess.run(
        cmd, cwd=repo, env=env, check=True, capture_output=True, text=True
    ).stdout.strip()


@pytest.fixture
def origin(issues_cfg: Config, tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> Path:
    """A bare origin standing in for GitHub, and the controller's mirror of it."""
    seed = tmp_path / "seed"
    seed.mkdir()
    git(seed, "init", "-q", "-b", "main")
    (seed / "a.go").write_text("package a\n")
    git(seed, "add", "a.go")
    git(seed, "commit", "-qm", "Start")
    origin = tmp_path / "origin.git"
    git(tmp_path, "clone", "-q", "--bare", str(seed), str(origin))
    mirror = issues_cfg.cluster.mirror_dir(REPO)
    mirror.parent.mkdir(parents=True)
    git(mirror.parent, "clone", "-q", "--mirror", str(origin), str(mirror))
    monkeypatch.setattr(fixing, "PUSH_URL", str(origin))
    return origin


def _implemented(conn, cfg: Config, hub: IssueHub, message: str) -> tuple:
    """An implementer run that checked out main's tip and committed one change."""
    run = _start(conn, cfg, hub, RunKind.ISSUE_IMPLEMENTER)
    worktree, tip = agent_run.prepare_branch_worktree(cfg, REPO, N, "main")
    db.finish_run(conn, RunResult(run.id, True, head_sha=tip), NOW)
    (worktree / "a.go").write_text("package a\n\n// streamed\n")
    git(worktree, "commit", "-qam", message)
    commit = agent_run.bundle_fix(worktree, tip, cfg.cluster.run_dir(run.id) / BUNDLE_FILE)
    return db.get_run(conn, run.id), commit


def test_implementer_pushes_a_new_branch_and_opens_a_draft_pr(
    conn, hub: IssueHub, issues_cfg: Config, origin: Path
) -> None:
    hub.add_issue(assignees=(OWNER,))
    run, commit = _implemented(
        conn, issues_cfg, hub, "Stream phased workloads\n\nAssisted-by: Claude Code"
    )
    impl = parse_impl({"title": "Stream phased workloads", "body": "Generates each phase lazily."})
    result = RunResult(run.id, True, Outcome.DONE, fix_commit=commit, impl=impl)
    applied = _apply(conn, issues_cfg, hub, run, result)
    assert applied.result.ok and applied.pushed_sha == commit
    assert git(origin, "rev-parse", f"refs/heads/jingles/issue-{N}") == commit
    (pull,) = hub.pulls
    assert (pull["head"], pull["base"], pull["draft"]) == (f"jingles/issue-{N}", "main", True)
    assert f"Fixes #{N}" in pull["body"] and "<!-- issue-implementer run=" in pull["body"]
    assert db.get_watched_issue(conn, REPO, N).pr_url == pull["url"]

    # A retry after the push: the branch is ours, so only the PR is (re)checked.
    hub.branches[f"jingles/issue-{N}"] = commit
    assert _apply(conn, issues_cfg, hub, run, result).result.ok and len(hub.pulls) == 1


def test_implementer_never_overwrites_a_branch_or_breaks_trailer_policy(
    conn, hub: IssueHub, issues_cfg: Config, origin: Path
) -> None:
    hub.add_issue(assignees=(OWNER,))
    run, commit = _implemented(conn, issues_cfg, hub, "Change\n\nCo-authored-by: Claude <c@a.com>")
    result = RunResult(
        run.id, True, Outcome.DONE, fix_commit=commit, impl=parse_impl({"title": "t"})
    )
    applied = _apply(conn, issues_cfg, hub, run, result)
    assert not applied.result.ok and "trailer policy" in applied.result.error
    hub.branches[f"jingles/issue-{N}"] = "f" * 40
    applied = _apply(conn, issues_cfg, hub, run, result)
    assert not applied.result.ok and "already exists" in applied.result.error
    assert hub.pulls == []


def test_implementer_publishes_nothing_once_im_unassigned(
    conn, hub: IssueHub, issues_cfg: Config, origin: Path
) -> None:
    hub.add_issue(assignees=(OWNER,))
    run, commit = _implemented(conn, issues_cfg, hub, "Change")
    hub.update(assignees=())
    result = RunResult(
        run.id, True, Outcome.DONE, fix_commit=commit, impl=parse_impl({"title": "t"})
    )
    applied = _apply(conn, issues_cfg, hub, run, result)
    assert applied.result.ok and "not published" in applied.result.detail
    assert hub.pulls == [] and hub.branches == {}


def test_implementer_question_is_posted_and_blocked_pings_me(
    conn, hub: IssueHub, issues_cfg: Config
) -> None:
    hub.add_issue(assignees=(OWNER,))
    run = _start(conn, issues_cfg, hub, RunKind.ISSUE_IMPLEMENTER)
    q = RunResult(run.id, True, Outcome.NEEDS_INPUT, detail="Lazy per phase, or per request?")
    _apply(conn, issues_cfg, hub, run, q)
    assert hub.details[N].comments[-1].body.startswith("Lazy per phase, or per request?")
    assert db.get_watched_issue(conn, REPO, N).question_at == NOW

    pings: list[str] = []
    blocked = RunResult(run.id, True, Outcome.BLOCKED, detail="needs a GPU")
    _apply(conn, issues_cfg, hub, run, blocked, pings=pings)
    assert pings and "needs a GPU" in pings[0]
    launcher = FakeLauncher()
    done = RunResult(run.id, True, Outcome.BLOCKED, detail="already done: #2791")
    _apply(conn, issues_cfg, hub, run, done, launcher)
    assert launcher.requests[0].kind == RunKind.ISSUE_REVIEWER


# --- the launcher ---------------------------------------------------------------------


def test_queue_serves_pr_runs_then_issue_updates_then_a_capped_backfill(
    issues_cfg: Config, db_path: Path, alert
) -> None:
    install_agent_config(issues_cfg)
    cfg = issues_cfg.model_copy(
        update={"limits": issues_cfg.limits.model_copy(update={"agent_jobs": 4})}
    )
    batch = FakeBatch()
    launcher = JobLauncher(
        cfg,
        db_path,
        batch,
        None,
        on_finished=lambda *_: None,
        alert=alert,
        issue_context=lambda conn, run, run_dir: True,
    )
    launcher.clock = lambda: NOW
    issue = lambda n, t: RunRequest(REPO, n, RunKind.ISSUE_REVIEWER, t, "", "auto")  # noqa: E731
    backfill = [launcher.enqueue(issue(n, Trigger.BACKFILL)) for n in (1, 2, 3)]
    update = launcher.enqueue(issue(4, Trigger.HUMAN_COMMENT))
    review = launcher.enqueue(
        RunRequest(REPO, 5, RunKind.REVIEWER, Trigger.NEW_PR, "a" * 40, "auto")
    )
    started = launcher.start_ready()
    assert started == [review, update, *backfill[:2]]  # backfill gets half the slots at most
    assert any("-tip-" in name for name in batch.jobs)
    conn = db.connect(db_path)
    assert db.get_run(conn, backfill[2]).status == RunStatus.QUEUED


def test_an_update_promotes_a_queued_backfill_run(issues_cfg: Config, db_path: Path, alert) -> None:
    install_agent_config(issues_cfg)
    launcher = JobLauncher(
        issues_cfg, db_path, FakeBatch(), None, on_finished=lambda *_: None, alert=alert
    )
    issue = lambda t: RunRequest(REPO, N, RunKind.ISSUE_REVIEWER, t, "", "auto")  # noqa: E731
    run_id = launcher.enqueue(issue(Trigger.BACKFILL))
    assert launcher.enqueue(issue(Trigger.HUMAN_COMMENT)) == run_id
    assert launcher.enqueue(issue(Trigger.BACKFILL)) == run_id
    assert db.get_run(db.connect(db_path), run_id).trigger == Trigger.HUMAN_COMMENT


def test_each_reopen_counts_once_even_before_its_run(
    watcher, conn, hub: IssueHub, fake_launcher: FakeLauncher, issues_cfg: Config
) -> None:
    hub.add_issue()
    watcher.poll_repo(conn, REPO, NOW)
    _start(conn, issues_cfg, hub)
    hub.event("reopened", "sriumcp")
    watcher.poll_repo(conn, REPO, hub.tick())
    hub.update(title="Still broken")  # before the reviewer run reads it
    watcher.poll_repo(conn, REPO, hub.tick())
    assert db.get_watched_issue(conn, REPO, N).human_reopens == 1


def test_asks_on_an_issue_closed_meanwhile_lapse(
    watcher, conn, hub: IssueHub, fake_launcher: FakeLauncher
) -> None:
    hub.add_issue()
    watcher.poll_repo(conn, REPO, NOW)
    ask = _ask(conn, hub)
    hub.update(state="closed")
    watcher.poll_repo(conn, REPO, hub.tick())
    hub.reacted[ask.comment_id] = [("susiejojo", "+1")]
    watcher.poll_repo(conn, REPO, hub.tick())
    assert hub.assigned == [] and db.list_issue_asks(conn, REPO, N)[0].outcome == "lapsed"


def test_issue_runs_link_to_the_issue(conn) -> None:
    req = RunRequest(REPO, N, RunKind.ISSUE_REVIEWER, Trigger.NEW_ISSUE, "", "auto")
    assert req.pr_url == URL
    assert db.get_run(conn, db.create_run(conn, req, "m", NOW)).pr_url == URL
