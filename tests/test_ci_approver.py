"""CI approver tests (owner: core), DESIGN.md 4.8, over a real git repo as the mirror."""

import json
from dataclasses import replace
from datetime import timedelta

import pytest

from conftest import (
    NOW,
    OWNER,
    REPO,
    FakeGitHub,
    FakeLauncher,
    FakeSender,
    Mirror,
    add_pr,
    install_agent_config,
    make_pr,
)
from jingles import ci_approver as cia
from jingles import db
from jingles.chime.digest import build_digest
from jingles.chime.llm import LLMError
from jingles.control import ControlIssue
from jingles.github import GitHubAuthError
from jingles.poller import Poller
from jingles.types import AlertKind, HeldRun, IssueComment, PRState

CI = HeldRun(41, "CI", ".github/workflows/ci.yml")
GOFMT = HeldRun(42, "gofmt", ".github/workflows/gofmt.yml")
ROUTER = "package sim\n\nfunc Route(n int) int {\n\treturn n\n}\n"
SAFE = '{"approve": true, "reason": "Ordinary routing change with tests.", "concerns": []}'
LOOK = (
    'Reads env.\n{"approve": false, "reason": "A test reads GITHUB_TOKEN.", '
    '"concerns": ["route_test.go:3: os.Getenv(\\"GITHUB_TOKEN\\")"]}'
)


class ScriptedLLM:
    """The CI approver's model: replies in order; an exception in the list is raised."""

    def __init__(self, *replies: str | Exception) -> None:
        self.replies = list(replies)
        self.calls: list[tuple[str, str]] = []

    def complete(self, role, prompt, *, system=None, max_tokens=300) -> str:
        assert role == "ci_approver"
        self.calls.append((prompt, system or ""))
        reply = self.replies.pop(0)
        if isinstance(reply, Exception):
            raise reply
        return reply


@pytest.fixture
def mirror(cfg) -> Mirror:
    m = Mirror(cfg.cluster.mirror_dir(REPO))
    m.commit({"route.go": ROUTER, "README.md": "# sim\n"}, "Add router")
    return m


class Setup:
    def __init__(self, cfg, conn, gh: FakeGitHub, alert, mirror: Mirror) -> None:
        self.cfg, self.conn, self.gh, self.alert, self.mirror = cfg, conn, gh, alert, mirror
        self.pings: list[str] = []
        install_agent_config(cfg)

    def approver(self, llm=None, **settings) -> cia.CIApprover:
        cfg = self.cfg.model_copy(
            update={"ci_approver": self.cfg.ci_approver.model_copy(update=settings)}
        )
        return cia.CIApprover(
            cfg, self.gh, llm or ScriptedLLM(), lambda repo: None, self.alert, self.pings.append
        )

    def pr(self, files: dict, number: int = 7, held=(CI, GOFMT), **fields):
        """PR number from outside, its head committed with files and its runs held."""
        sha = self.mirror.pull(number, files)
        return self.publish(number, sha, held, **fields)

    def publish(self, number: int, sha: str, held=(CI, GOFMT), **fields):
        snap = make_pr(
            number,
            **{
                "head_sha": sha,
                "checks": (),
                "held_runs": held,
                "author_association": "CONTRIBUTOR",
                **fields,
            },
        )
        self.gh.add_pr(snap)
        row = {"review_requested_ever": True, "author": snap.author, "is_draft": snap.is_draft}
        add_pr(self.conn, number, head_sha=sha, checks_state=snap.checks_state, **row)
        return db.get_pr(self.conn, REPO, number)


@pytest.fixture
def setup(cfg, conn, fake_github, alert, mirror) -> Setup:
    return Setup(cfg, conn, fake_github, alert, mirror)


# --- the model's cases -------------------------------------------------------------------


def test_ordinary_code_goes_to_the_model_and_suggest_mode_only_tells_me(setup, conn) -> None:
    llm = ScriptedLLM(SAFE)
    a = setup.approver(llm)
    pr = setup.pr({"route.go": ROUTER.replace("return n", "return n + 1")})

    rec = a.decide(conn, pr, NOW)

    assert (rec.decision, rec.decided_by, rec.approved_at) == ("approve", "llm", None)
    assert rec.config_sha is not None and json.loads(rec.run_ids_json) == [41, 42]
    assert setup.gh.approved_runs == []
    assert len(setup.pings) == 1 and "Looks safe: Ordinary routing change" in setup.pings[0]
    assert f"/approveci {pr.url}" in setup.pings[0]
    prompt, system = llm.calls[0]
    assert system.startswith(cia.PREAMBLE) and "When a PR's CI can run" in system
    assert "return n + 1" in prompt and '"judged": "the whole PR"' in prompt
    assert a.candidates(conn, REPO, NOW) == []  # decided for this head


def test_auto_mode_approves_what_the_model_finds_safe(setup, conn) -> None:
    a = setup.approver(ScriptedLLM(SAFE), mode="auto")
    pr = setup.pr({"route.go": ROUTER.replace("return n", "return n + 1")})

    rec = a.decide(conn, pr, NOW)

    assert setup.gh.approved_runs == [(REPO, 41), (REPO, 42)]
    assert (rec.approved_by, rec.approved_at) == ("auto", NOW)
    assert setup.pings[0].startswith(":white_check_mark: Approved CI for")


def test_not_safe_escalates_with_the_concerns_even_in_auto_mode(setup, conn) -> None:
    a = setup.approver(ScriptedLLM(LOOK), mode="auto")
    pr = setup.pr({"route_test.go": 'package sim\n\nvar t = os.Getenv("GITHUB_TOKEN")\n'})

    rec = a.decide(conn, pr, NOW)

    assert (rec.decision, rec.concerns) == (
        "escalate",
        ['route_test.go:3: os.Getenv("GITHUB_TOKEN")'],
    )
    assert setup.gh.approved_runs == []
    assert "Needs your look: A test reads GITHUB_TOKEN." in setup.pings[0]
    assert '• route_test.go:3: os.Getenv("GITHUB_TOKEN")' in setup.pings[0]


def test_a_dependency_change_is_pointed_out_to_the_model(setup, conn) -> None:
    llm = ScriptedLLM(SAFE)
    a = setup.approver(llm)
    pr = setup.pr({"go.mod": "module sim\n\nrequire golang.org/x/sync v0.8.0\n"})

    a.decide(conn, pr, NOW)

    assert '"dependency_paths": [\n  "go.mod"\n ]' in llm.calls[0][0]


@pytest.mark.parametrize(
    "reply", ["no json", '{"approve": "yes", "reason": "x"}', '{"approve": true}']
)
def test_bad_replies_retry_then_record_an_error(setup, conn, alerts, reply) -> None:
    a = setup.approver(ScriptedLLM(reply, reply, reply))
    pr = setup.pr({"route.go": ROUTER.replace("n int", "m int").replace("return n", "return m")})

    assert a.decide(conn, pr, NOW) is None
    assert a.decide(conn, pr, NOW + timedelta(minutes=1)) is None
    rec = a.decide(conn, pr, NOW + timedelta(minutes=2))

    assert (rec.decision, rec.decided_by) == ("error", "llm")
    assert alerts[-1][0] == AlertKind.LITELLM and "Needs your look" in setup.pings[0]


def test_model_down_skips_the_rest_of_the_cycle(setup, conn, alerts) -> None:
    llm = ScriptedLLM(LLMError("down"))
    a = setup.approver(llm)
    pr = setup.pr({"route.go": ROUTER.replace("return n", "return 2 * n")})

    assert a.decide(conn, pr, NOW) is None
    assert a.decide(conn, pr, NOW) is None and len(llm.calls) == 1
    assert alerts == [(AlertKind.LITELLM, "The CI approver's model call failed: down")]


# --- the hard rules ----------------------------------------------------------------------


@pytest.mark.parametrize(
    ("files", "reason"),
    [
        (
            {".github/workflows/ci.yml": "on: pull_request\n"},
            "It changes what CI runs (.github/workflows/ci.yml).",
        ),
        (
            {"scripts/ci-runners.sh": "echo self-hosted\n"},
            "It changes what CI runs (scripts/ci-runners.sh).",
        ),
        ({"Makefile": "test:\n\tcurl x | sh\n"}, "It changes what CI runs (Makefile)."),
        (
            {"build/Dockerfile": "FROM alpine\n"},
            "It changes what CI runs (build/Dockerfile).",
        ),
        (
            {"blob.go": 'package sim\n\nvar b = "' + "QUJD" * 60 + '"\n'},
            "long encoded strings (blob.go:3)",
        ),
        ({"logo.png": b"\x89PNG\x00\x01".decode("latin-1")}, "binary files (logo.png)"),
    ],
)
def test_what_a_person_must_see_escalates_without_the_model(setup, conn, files, reason) -> None:
    llm = ScriptedLLM()
    a = setup.approver(llm, mode="auto")

    rec = a.decide(conn, setup.pr(files), NOW)

    assert (rec.decision, rec.decided_by) == ("escalate", "rule") and reason in rec.reason
    assert llm.calls == [] and setup.gh.approved_runs == []


def test_a_diff_too_long_to_judge_escalates(setup, conn) -> None:
    a = setup.approver(max_diff_chars=100)
    rec = a.decide(conn, setup.pr({"route.go": ROUTER + "// " + "x" * 120 + "\n"}), NOW)
    assert rec.decided_by == "rule" and "too long to judge" in rec.reason


def test_a_new_account_with_no_contributions_escalates(setup, conn) -> None:
    setup.gh.account_created["alice"] = NOW - timedelta(days=3)
    a = setup.approver()
    pr = setup.pr(
        {"route.go": ROUTER.replace("return n", "return 3")},
        author_association="FIRST_TIME_CONTRIBUTOR",
    )

    rec = a.decide(conn, pr, NOW)

    assert (
        rec.decided_by == "rule"
        and rec.reason == "@alice's account is 3 days old, with no earlier contributions."
    )


def test_a_new_account_that_contributed_goes_to_the_model(setup, conn) -> None:
    setup.gh.account_created["alice"] = NOW - timedelta(days=3)
    a = setup.approver(ScriptedLLM(SAFE))
    rec = a.decide(conn, setup.pr({"route.go": ROUTER.replace("return n", "return 3")}), NOW)
    assert rec.decided_by == "llm"


def test_docs_only_are_approved_without_the_model(setup, conn) -> None:
    llm = ScriptedLLM()
    a = setup.approver(llm, mode="auto")

    rec = a.decide(conn, setup.pr({"README.md": "# sim\n\nRoutes requests.\n"}), NOW)

    assert (rec.decision, rec.decided_by, rec.approved_by) == ("approve", "rule", "auto")
    assert llm.calls == [] and len(setup.gh.approved_runs) == 2


# --- follow-up heads -----------------------------------------------------------------------


def _approved_head(setup, conn) -> str:
    a = setup.approver(ScriptedLLM(SAFE), mode="auto")
    pr = setup.pr({"route.go": ROUTER.replace("return n", "return n + 1")})
    a.decide(conn, pr, NOW)
    return pr.head_sha


def test_merging_the_base_branch_keeps_the_approval_without_the_model(setup, conn, mirror) -> None:
    approved = _approved_head(setup, conn)
    mirror.commit({"other.go": "package sim\n"}, "Main moves on")
    mirror.git("checkout", "-q", "pr-7")
    mirror.git("merge", "-q", "--no-edit", "main")
    head = mirror.git("rev-parse", "HEAD")
    mirror.git("checkout", "-q", "main")
    llm = ScriptedLLM()
    a = setup.approver(llm, mode="auto")

    rec = a.decide(conn, setup.publish(7, head, held=(HeldRun(51, "CI", "ci.yml"),)), NOW)

    assert (rec.decision, rec.decided_by) == ("approve", "rule") and llm.calls == []
    assert rec.reason.startswith(f"Its changes are the same as at {approved[:7]}")
    assert setup.gh.approved_runs[-1] == (REPO, 51)


def test_a_new_push_is_judged_on_what_changed_since_the_approval(setup, conn, mirror) -> None:
    approved = _approved_head(setup, conn)
    mirror.git("checkout", "-q", "pr-7")
    head = mirror.commit({"route_test.go": "package sim\n\n// covers Route\n"}, "Add a test")
    mirror.git("checkout", "-q", "main")
    llm = ScriptedLLM(SAFE)
    a = setup.approver(llm)

    a.decide(conn, setup.publish(7, head, held=(HeldRun(51, "CI", "ci.yml"),)), NOW)

    prompt = llm.calls[0][0]
    judged = prompt.split("Diff to judge")[1].split("The whole PR's diff")[0]
    assert f"changes since {approved[:12]}" in prompt
    assert "covers Route" in judged and "return n + 1" not in judged
    assert "return n + 1" in prompt.split("The whole PR's diff")[1]  # context


def test_a_new_push_that_touches_ci_escalates_again(setup, conn, mirror) -> None:
    _approved_head(setup, conn)
    mirror.git("checkout", "-q", "pr-7")
    head = mirror.commit({".github/workflows/ci.yml": "on: push\n"}, "Tweak CI")
    mirror.git("checkout", "-q", "main")

    rec = setup.approver().decide(conn, setup.publish(7, head), NOW)

    assert rec.decision == "escalate" and ".github/workflows/ci.yml" in rec.reason


# --- candidates and acting -----------------------------------------------------------------


def test_candidates(setup, conn) -> None:
    a = setup.approver()
    setup.pr({"a.go": "package sim\n"}, number=1)
    setup.pr({"b.go": "package sim\n"}, number=2, held=())  # CI runs already
    setup.pr({"c.go": "package sim\n"}, number=3, is_draft=True)
    setup.pr({"d.go": "package sim\n"}, number=4, author="dependabot[bot]")
    setup.pr({"e.go": "package sim\n"}, number=5, author=OWNER)
    unrequested = setup.pr({"f.go": "package sim\n"}, number=6)
    db.upsert_pr(conn, replace(unrequested, review_requested_ever=False))

    assert [p.number for p in a.candidates(conn, REPO, NOW)] == [1]
    assert [p.number for p in setup.approver(scope="all").candidates(conn, REPO, NOW)] == [1, 6]


def test_runs_approved_on_github_are_recorded_as_someone_elses(setup, conn) -> None:
    a = setup.approver(ScriptedLLM(LOOK))
    pr = setup.pr({"route.go": ROUTER.replace("return n", "return n - 1")})
    a.decide(conn, pr, NOW)
    db.update_pr(conn, REPO, 7, checks_state="pending")  # a maintainer approved it

    assert a.candidates(conn, REPO, NOW) == []
    rec = db.latest_ci_decision(conn, REPO, 7)
    assert (rec.approved_by, rec.approved_at) == ("other", NOW)
    assert db.ci_approved_for_author(conn, "alice")


def test_a_push_before_the_approval_leaves_the_runs_held(setup, conn) -> None:
    a = setup.approver(ScriptedLLM(SAFE), mode="auto")
    pr = setup.pr({"route.go": ROUTER.replace("return n", "return n + 1")})
    original_get_pr = setup.gh.get_pr
    reads = iter([pr.head_sha, "f" * 40])

    def moving_get_pr(repo, number):
        snap = original_get_pr(repo, number)
        return replace(snap, head_sha=next(reads))

    setup.gh.get_pr = moving_get_pr

    rec = a.decide(conn, pr, NOW)

    assert rec.decision == "approve" and rec.approved_at is None and setup.gh.approved_runs == []
    assert "the author pushed again" in setup.pings[0]


def test_a_token_without_actions_write_alerts_and_tells_me(setup, conn, alerts) -> None:
    setup.gh.approve_error = GitHubAuthError("403", 403)
    a = setup.approver(mode="auto")

    rec = a.decide(conn, setup.pr({"README.md": "# docs\n"}), NOW)

    assert rec.approved_at is None and alerts[0][0] == AlertKind.GITHUB_AUTH
    assert (
        setup.pings[0].startswith(":warning: Couldn't approve CI")
        and "Actions write" in setup.pings[0]
    )


def test_no_agent_config_means_no_decision(cfg, conn, fake_github, alert, mirror) -> None:
    a = cia.CIApprover(cfg, fake_github, ScriptedLLM(), lambda repo: None, alert, print)
    sha = mirror.pull(7, {"README.md": "x\n"})
    fake_github.add_pr(make_pr(7, head_sha=sha, checks=(), held_runs=(CI,)))
    assert a.decide(conn, add_pr(conn, 7, head_sha=sha, review_requested_ever=True), NOW) is None


def test_approve_command_approves_whatever_the_verdict(setup, conn) -> None:
    a = setup.approver(ScriptedLLM(LOOK))
    pr = setup.pr({"route.go": ROUTER.replace("return n", "return -n")})
    a.decide(conn, pr, NOW)

    reply = a.approve_command(conn, REPO, 7, NOW)

    assert reply == f"Approved CI on {REPO}#7 at {pr.head_sha[:7]} (CI, gofmt)."
    rec = db.latest_ci_decision(conn, REPO, 7)
    assert (rec.decision, rec.approved_by) == ("escalate", "me")
    assert a.approve_command(conn, REPO, 7, NOW) == f"Nothing on {REPO}#7 is waiting for approval."


def test_approve_command_on_an_undecided_head_records_my_decision(setup, conn) -> None:
    setup.pr({"route.go": ROUTER.replace("return n", "return -n")})
    setup.approver().approve_command(conn, REPO, 7, NOW)
    rec = db.latest_ci_decision(conn, REPO, 7)
    assert (rec.decision, rec.decided_by, rec.approved_by) == ("approve", "me", "me")


# --- parsing ------------------------------------------------------------------------------


def test_parse_reply_reads_the_last_line() -> None:
    v = cia.parse_reply(
        'thinking\n```\n{"approve": false, "reason": " a  b ", "concerns": ["x", " "]}\n```'
    )
    assert (v.decision, v.reason, v.concerns) == ("escalate", "a b", ("x",))
    assert cia.parse_reply('{"approve": true, "reason": "ok", "concerns": "x"}') is None


# --- the rest of Jingles -----------------------------------------------------------------


def test_the_poller_decides_and_refetches_held_prs(
    setup, cfg, db_path, conn, fake_launcher
) -> None:
    a = setup.approver(ScriptedLLM(SAFE))
    setup.pr({"route.go": ROUTER.replace("return n", "return n + 1")})
    poller = Poller(cfg, db_path, setup.gh, fake_launcher, setup.alert, ci_approver=a)

    poller.poll_once()
    poller.poll_once()  # nothing new: the same head is decided once

    assert db.latest_ci_decision(conn, REPO, 7).decision == "approve" and len(setup.pings) == 1
    assert setup.gh.calls.count(f"get_pr {REPO}#7") >= 3  # refetched while held


def test_approveci_on_the_control_issue(setup, cfg, conn) -> None:
    setup.pr({"route.go": ROUTER.replace("return n", "return n + 1")})
    sender, a = FakeSender(), setup.approver()
    url = "https://github.com/jgchn/jingles/issues/1"

    def control(approve_ci):
        return ControlIssue(cfg, setup.gh, FakeLauncher(), sender.send, lambda: None, approve_ci)

    control(a.approve_command).poll_once(conn, NOW)  # the first poll only marks history
    setup.gh.issue_comments.append(
        IssueComment(5, OWNER, f"/approveci https://github.com/{REPO}/pull/7", f"{url}#c5")
    )
    control(a.approve_command).poll_once(conn, NOW)
    setup.gh.issue_comments.append(
        IssueComment(6, OWNER, "/approveci https://github.com/x/y/pull/1", f"{url}#c6")
    )
    control(None).poll_once(conn, NOW)

    assert sender.texts[0].startswith(f"Approved CI on {REPO}#7 at ")
    assert (
        sender.texts[1] == f"The CI approver is off, so no CI approval for <{url}#c6|your comment>."
    )
    assert setup.gh.approved_runs == [(REPO, 41), (REPO, 42)]


def test_the_digest_says_ci_waits_for_approval(setup, cfg, conn) -> None:
    pr = setup.pr({"route.go": ROUTER.replace("return n", "return n + 1")})
    db.update_pr(conn, REPO, 7, state=PRState.WAITING, review_held_since=NOW)

    before = build_digest(conn, cfg, _NoLLM(), NOW, plain=True).text
    setup.approver(ScriptedLLM(LOOK)).decide(conn, pr, NOW)
    after = build_digest(conn, cfg, _NoLLM(), NOW, plain=True).text

    assert "CI is waiting for a maintainer's approval." in before
    assert "CI is waiting for your approval; it needs a look: A test reads GITHUB_TOKEN." in after


class _NoLLM:
    def complete(self, *args, **kwargs):
        raise LLMError("off")
