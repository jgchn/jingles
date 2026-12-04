"""Tests for jingles.handoff: a READY self-review hands the implementer's draft to people."""

from dataclasses import dataclass, field, replace

import pytest

from conftest import NOW, OWNER, REPO, FakeGitHub, FakeLauncher, Mirror, add_pr, make_pr
from jingles import assigner, db, handoff, statemachine
from jingles.config import Config
from jingles.github import GitHubError
from jingles.types import Outcome, PRState, RunKind, RunRequest, RunResult, Trigger

N, ISSUE = 2831, 2823
HEAD = "c" * 40
BODY = "Reflows the line.\n\nFixes #2823\n\n<!-- issue-implementer run=7 -->"


@dataclass
class Hub(FakeGitHub):
    readied: list[int] = field(default_factory=list)
    unrequestable: set[str] = field(default_factory=set)
    issue_author: str = "namasl"

    def mark_ready_for_review(self, repo: str, number: int) -> None:
        self.readied.append(number)

    def request_review(self, repo: str, number: int, login: str) -> None:
        if login in self.unrequestable:
            raise GitHubError("not a collaborator", 422)
        self.review_requests.append((repo, number, login))

    def get_issue(self, repo: str, number: int):
        assert number == ISSUE

        class Issue:
            author = self.issue_author

        return Issue()


@pytest.fixture
def hub() -> Hub:
    return Hub()


@pytest.fixture
def candidates(monkeypatch: pytest.MonkeyPatch) -> list[str]:
    """What reviewer_candidates finds in the mirror (tested on its own below)."""
    found: list[str] = []
    monkeypatch.setattr(assigner, "reviewer_candidates", lambda *a: list(found))
    return found


def _pr(conn, **overrides):
    fields = dict(
        author=OWNER,
        is_draft=True,
        body=BODY,
        head_sha=HEAD,
        checks_state="success",
        mergeable="MERGEABLE",
        state=PRState.DONE,
    )
    rec = add_pr(conn, N, **{**fields, **overrides})
    snap = make_pr(
        N,
        author=OWNER,
        is_draft=rec.is_draft,
        head_sha=HEAD,
        head_ref=f"jingles/issue-{ISSUE}",
        mergeable=rec.mergeable,
        body=rec.body,
    )
    return rec, snap


def _review(conn, outcome: Outcome = Outcome.READY, head: str = HEAD) -> None:
    req = RunRequest(REPO, N, RunKind.REVIEWER, Trigger.FOLLOW_UP, head, "auto")
    run_id = db.create_run(conn, req, "m", NOW)
    db.finish_run(conn, RunResult(run_id, True, outcome, head_sha=head), NOW)


def test_a_ready_self_review_marks_the_draft_ready_and_requests_reviewers(
    conn, cfg: Config, hub: Hub, candidates: list[str]
) -> None:
    candidates += ["carol", OWNER, "dependabot[bot]", "dave", "erin"]
    hub.unrequestable.add("dave")
    rec, snap = _pr(conn)
    _review(conn)
    pings: list[str] = []
    assert handoff.hand_off(conn, cfg, hub, rec, snap, pings.append, NOW) == ["carol", "erin"]
    assert hub.readied == [N]
    assert [login for _, _, login in hub.review_requests] == ["carol", "erin"]
    assert pings == [
        f":white_check_mark: Ready for review, requested @carol, @erin: <{snap.url}|{snap.title}>"
    ]
    (action,) = db.list_issue_actions(conn, NOW)
    assert (action.number, action.action) == (ISSUE, "ready")
    # Once per head: the next poll does nothing.
    assert handoff.hand_off(conn, cfg, hub, rec, snap, pings.append, NOW) is None
    assert hub.readied == [N] and len(pings) == 1


def test_the_issue_author_fills_in_when_the_mirror_finds_nobody(
    conn, cfg: Config, hub: Hub, candidates: list[str]
) -> None:
    rec, snap = _pr(conn)
    _review(conn)
    assert handoff.hand_off(conn, cfg, hub, rec, snap, None, NOW) == ["namasl"]
    hub.issue_author = OWNER  # my own issue, no other candidate: ready, nobody requested
    db.set_kv(conn, db.ping_kv_key("handoff", REPO, N), "")
    assert handoff.hand_off(conn, cfg, hub, rec, snap, None, NOW) == []
    assert hub.readied == [N, N]


@pytest.mark.parametrize(
    "case",
    ["not_ready", "older_head", "ci_pending", "conflict", "not_draft", "my_own_draft", "off"],
)
def test_it_waits_for_a_ready_self_review_of_the_head_with_green_ci(
    conn, cfg: Config, hub: Hub, candidates: list[str], case: str
) -> None:
    overrides = {
        "ci_pending": {"checks_state": "pending"},
        "conflict": {"mergeable": "CONFLICTING"},
        "not_draft": {"is_draft": False},
        "my_own_draft": {"body": "My own draft."},
    }.get(case, {})
    rec, snap = _pr(conn, **overrides)
    _review(
        conn,
        Outcome.CONTINUE if case == "not_ready" else Outcome.READY,
        "d" * 40 if case == "older_head" else HEAD,
    )
    if case == "off":
        cfg = cfg.model_copy(update={"issues": cfg.issues.model_copy(update={"hand_off": False})})
    assert handoff.hand_off(conn, cfg, hub, rec, snap, None, NOW) is None
    assert hub.readied == [] and hub.review_requests == []


def test_the_undraft_after_a_hand_off_is_not_a_new_review_or_a_ready_ping(
    conn, cfg: Config, hub: Hub, candidates: list[str]
) -> None:
    rec, snap = _pr(conn)
    snap = replace(snap, requested_reviewers=())
    launcher = FakeLauncher()
    statemachine.observe(conn, cfg, snap, [], launcher, NOW)
    _review(conn)
    pings: list[str] = []
    assert handoff.hand_off(conn, cfg, hub, rec, snap, pings.append, NOW) == ["namasl"]
    undrafted = replace(snap, is_draft=False)
    rec = statemachine.observe(conn, cfg, undrafted, [], launcher, NOW, pings.append)
    assert launcher.requests == []
    statemachine._ping_ready(conn, cfg, rec, pings.append)
    assert len(pings) == 1 and "Ready for review" in pings[0]


def test_the_ready_ping_is_left_to_the_hand_off(conn, cfg: Config) -> None:
    rec, _ = _pr(conn)
    _review(conn)
    pings: list[str] = []
    statemachine._ping_ready(conn, cfg, rec, pings.append)
    assert pings == []
    mine = add_pr(conn, N + 1, author=OWNER, head_sha=HEAD, checks_state="success",
                  mergeable="MERGEABLE", state=PRState.DONE)  # fmt: skip
    req = RunRequest(REPO, N + 1, RunKind.REVIEWER, Trigger.FOLLOW_UP, HEAD, "auto")
    run_id = db.create_run(conn, req, "m", NOW)
    db.finish_run(conn, RunResult(run_id, True, Outcome.READY, head_sha=HEAD), NOW)
    statemachine._ping_ready(conn, cfg, mine, pings.append)
    assert len(pings) == 1 and "Ready to merge" in pings[0]


def test_reviewer_candidates_are_codeowners_then_line_authors(cfg: Config, conn) -> None:
    bob = "bob@users.noreply.github.com"
    me = f"1+{OWNER}@users.noreply.github.com"
    m = Mirror(cfg.cluster.mirror_dir(REPO))
    m.commit(
        {
            ".github/CODEOWNERS": "* @carol\nsched.go @Dave @inference-sim/sim jane@example.com\n",
            "sched.go": "a\nb\nc\n",
            "mine.go": "x\n",
        },
        "Start",
        bob,
    )
    m.commit({"mine.go": "y\n"}, "Mine", me)
    head = m.pull(N, {"sched.go": "a\nB\nc\n", "mine.go": "z\n"})
    snap = make_pr(N, author=OWNER, head_sha=head, base_ref="main")
    got = assigner.reviewer_candidates(cfg, conn, FakeGitHub(), snap, NOW)
    assert got == ["carol", "dave", "bob"]  # in changed-path order; never me, a team, or an email
