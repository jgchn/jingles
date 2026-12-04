"""Assigner tests (owner: core), DESIGN.md 4.7, over a real git repo as the mirror."""

import json
import os
import subprocess
from dataclasses import replace
from datetime import timedelta
from pathlib import Path

import pytest

from conftest import OWNER, REPO, FakeLauncher, add_pr, install_agent_config, make_pr
from jingles import assigner as asg
from jingles import db
from jingles.chime.digest import build_digest
from jingles.chime.llm import LLMError
from jingles.github import GitHubError
from jingles.poller import Poller
from jingles.types import (
    AlertKind,
    Discussion,
    PRActivity,
    PRState,
    ReviewRequestEvent,
    RunKind,
)

ME = f"123+{OWNER}@users.noreply.github.com"  # resolves to my login without the API
ALICE = "alice@example.com"
BOB = "bob@example.com"
SCHED = "\n".join(f"line {i}" for i in range(1, 11)) + "\n"


class Mirror:
    """A non-bare repo at the mirror path: main, plus PR heads as refs/pull/<n>/head."""

    def __init__(self, path: Path) -> None:
        self.path = path
        path.mkdir(parents=True)
        self.git("init", "-q", "-b", "main")

    def git(self, *args: str, email: str = ALICE) -> str:
        env = {
            **os.environ,
            "GIT_AUTHOR_NAME": email.split("@")[0],
            "GIT_AUTHOR_EMAIL": email,
            "GIT_COMMITTER_NAME": "ci",
            "GIT_COMMITTER_EMAIL": "ci@example.com",
            "GIT_CONFIG_GLOBAL": os.devnull,
        }
        cmd = ["git", "-C", str(self.path), "-c", "commit.gpgsign=false", *args]
        return subprocess.run(
            cmd, check=True, capture_output=True, text=True, env=env
        ).stdout.strip()

    def commit(self, files: dict[str, str | None], message: str, email: str = ALICE) -> str:
        for name, text in files.items():
            path = self.path / name
            if text is None:
                path.unlink()
                continue
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(text)
        self.git("add", "-A")
        self.git("commit", "-q", "-m", message, email=email)
        return self.git("rev-parse", "HEAD")

    def pull(self, number: int, files: dict[str, str | None], message: str = "Change") -> str:
        """Commit files on a branch off main as alice, publish it as PR number's head."""
        self.git("checkout", "-q", "-b", f"pr-{number}", "main")
        sha = self.commit(files, message)
        self.git("update-ref", f"refs/pull/{number}/head", sha)
        self.git("checkout", "-q", "main")
        return sha


class ScriptedLLM:
    """The assigner's model: replies in order; an exception in the list is raised."""

    def __init__(self, *replies: str | Exception) -> None:
        self.replies = list(replies)
        self.calls: list[tuple[str, str]] = []

    def complete(self, role, prompt, *, system=None, max_tokens=300) -> str:
        assert role == "assigner"
        self.calls.append((prompt, system or ""))
        reply = self.replies.pop(0)
        if isinstance(reply, Exception):
            raise reply
        return reply


ASSIGN = (
    'Strong ownership.\n{"assign": true, "reason": "You wrote the scheduler lines it rewrites."}'
)
SKIP = '{"assign": false, "reason": "Only a passing link."}'


@pytest.fixture
def mirror(cfg) -> Mirror:
    m = Mirror(cfg.cluster.mirror_dir(REPO))
    m.commit({"sched.go": "package sim\n\nfunc Schedule() int {\n\treturn 1\n}\n"}, "Add sched", ME)
    m.commit({"user.go": "package sim\n\nfunc use() int { return Schedule() }\n"}, "Use it", ME)
    m.commit({"notes.txt": SCHED}, "Add notes", ALICE)
    return m


@pytest.fixture
def setup(cfg, conn, fake_github, alert, mirror):
    install_agent_config(cfg)

    def make(llm=None, **pr_fields):
        number = pr_fields.pop("number", 7)
        files = pr_fields.pop("files", {"notes.txt": SCHED.replace("line 3", "LINE 3")})
        message = pr_fields.pop("message", "Change")
        sha = mirror.pull(number, files, message)
        snap = make_pr(number, **{"requested_reviewers": (), "head_sha": sha, **pr_fields})
        fake_github.add_pr(snap)
        add_pr(conn, number, state=PRState.UNTRACKED, head_sha=sha, author=snap.author)
        a = asg.Assigner(cfg, fake_github, llm or ScriptedLLM(), lambda repo: None, alert)
        return a, db.get_pr(conn, REPO, number)

    return make


def test_lines_i_wrote_go_to_the_model_and_assign_requests_my_review(setup, conn, now, fake_github):
    llm = ScriptedLLM(ASSIGN)
    a, pr = setup(
        llm, files={"sched.go": "package sim\n\nfunc Schedule(n int) int {\n\treturn n\n}\n"}
    )

    rec = a.decide(conn, pr, [], now)

    assert rec.decision == "assign" and rec.decided_by == "llm" and rec.requested_at == now
    assert rec.reason == "You wrote the scheduler lines it rewrites."
    assert fake_github.review_requests == [(REPO, 7, OWNER)]
    ev = json.loads(rec.evidence_json)
    assert ev["lines_i_wrote"]["mine"] == 2 and ev["lines_i_wrote"]["changed_lines"] == 2
    assert ev["callers_of_changed_apis"]["used_in_my_files"] == {"Schedule": ["user.go"]}
    assert ev["my_recent_commits"] == {"sched.go": 1}
    prompt, system = llm.calls[0]
    assert system.startswith(asg.PREAMBLE) and "When a PR needs my review" in system
    assert '"mine": 2' in prompt and "func Schedule(n int)" in prompt
    assert rec.config_sha is not None
    assert a.candidates(conn, REPO) == []  # decided for this head


def test_model_skip_is_recorded_without_a_request(setup, conn, now, fake_github):
    a, pr = setup(ScriptedLLM(SKIP), files={"user.go": "package sim\n"})

    rec = a.decide(conn, pr, [], now)

    assert (rec.decision, rec.decided_by, rec.requested_at) == ("skip", "llm", None)
    assert fake_github.review_requests == []


def test_nothing_connecting_me_skips_without_the_model(setup, conn, now, fake_github):
    llm = ScriptedLLM()
    a, pr = setup(llm)

    rec = a.decide(conn, pr, [], now)

    assert (rec.decision, rec.decided_by) == ("skip", "rule")
    assert rec.reason == "Nothing connects you to this PR."
    assert llm.calls == [] and fake_github.review_requests == []


def test_a_mention_assigns_without_the_model(setup, conn, now, fake_github):
    llm = ScriptedLLM()
    a, pr = setup(llm, body="cc @jgchn for the routing bits, not `@nobody`")

    rec = a.decide(conn, pr, [], now)

    assert (rec.decision, rec.decided_by) == ("assign", "rule")
    assert llm.calls == [] and fake_github.review_requests == [(REPO, 7, OWNER)]


def test_a_mention_in_code_does_not_count(setup, conn, now):
    a, pr = setup(body="Run `ping @jgchn` and\n```\n@jgchn\n```")

    assert a.decide(conn, pr, [], now).reason == "Nothing connects you to this PR."


def test_a_sensitive_path_assigns(setup, conn, now):
    a, pr = setup(files={".github/workflows/ci.yml": "on: push\n"})

    rec = a.decide(conn, pr, [], now)

    assert rec.decided_by == "rule" and "sensitive paths (.github/workflows/ci.yml)" in rec.reason


def test_reverting_my_commit_assigns(setup, conn, now, mirror):
    mine = mirror.git("log", "-1", "--format=%H", "--", "user.go")
    a, pr = setup(
        files={"user.go": None}, message=f'Revert "Use it"\n\nThis reverts commit {mine}.'
    )

    rec = a.decide(conn, pr, [], now)

    assert rec.decided_by == "rule" and rec.reason.startswith("It reverts your work")


def test_reverting_my_pr_assigns(setup, conn, now, fake_github):
    fake_github.discussions[(REPO, 3)] = Discussion(REPO, 3, True, OWNER)
    a, pr = setup(title='Revert "Add routing"', body=f"Reverts {REPO}#3")

    rec = a.decide(conn, pr, [], now)

    assert rec.reason == f"It reverts your work ({REPO}#3)."


def test_an_approval_covers_it(setup, conn, now, fake_github):
    approval = PRActivity("review", "bob", now, "LGTM", False, review_state="APPROVED")
    a, pr = setup(files={"sched.go": "package sim\n"}, activity=(approval,))

    rec = a.decide(conn, pr, [], now)

    assert (rec.decision, rec.reason) == ("skip", "Already covered by bob.")


def test_a_bot_approval_does_not_cover_it(setup, conn, now, fake_github):
    approval = PRActivity("review", "auto", now, "", False, review_state="APPROVED", is_bot=True)
    a, pr = setup(ScriptedLLM(SKIP), files={"sched.go": "package sim\n"}, activity=(approval,))

    rec = a.decide(conn, pr, [], now)

    assert rec.decided_by == "llm"


def test_a_bigger_owner_reviewing_covers_it(setup, conn, now, mirror, fake_github):
    bobs = "package sim\n\nfunc Other() int {\n\tx := 2\n\treturn x * 3\n}\n"
    mirror.commit({"sched.go": bobs}, "Bob", BOB)  # 3 of the 5 lines it removes are bob's
    db.put_email_login(conn, BOB, "bob")
    a, pr = setup(files={"sched.go": "package sim\n"}, requested_reviewers=("bob",))

    rec = a.decide(conn, pr, [], now)

    assert rec.reason == "Already covered by bob."


def test_the_default_branch_comes_from_github_not_the_mirror_head(setup, conn, now, mirror):
    a, pr = setup()
    # As two of the cluster's mirror clones have it; git won't set this name itself.
    (mirror.path / ".git" / "HEAD").write_text("ref: refs/heads/.invalid\n")

    rec = a.decide(conn, pr, [], now)

    ev = json.loads(rec.evidence_json)
    assert ev["builds_on_my_work"] == {
        "base_branch_is_mine": False,
        "mine": False,
        "my_commits_in_pr": [],
    }
    assert rec.reason == "Nothing connects you to this PR."


def test_a_base_branch_of_mine_is_building_on_my_work(setup, conn, now, mirror):
    mirror.git("checkout", "-q", "-b", "stack", "main")
    mirror.commit({"stack.txt": "base\n"}, "My base", ME)  # the branch's tip is mine
    mirror.git("checkout", "-q", "main")
    a, pr = setup(ScriptedLLM(SKIP), base_ref="stack")

    ev = json.loads(a.decide(conn, pr, [], now).evidence_json)

    assert ev["builds_on_my_work"]["base_branch_is_mine"] is True


def test_linked_discussion_i_took_part_in_is_evidence(setup, conn, now, fake_github):
    fake_github.discussions[(REPO, 5)] = Discussion(REPO, 5, False, "frank", (), (OWNER,))
    fake_github.xrefs[(REPO, 7)] = [("other/repo", 9)]  # not watched: never fetched
    llm = ScriptedLLM(SKIP)
    a, pr = setup(llm, body="Fixes #5, see https://github.com/other/repo/issues/9")

    rec = a.decide(conn, pr, [], now)

    ev = json.loads(rec.evidence_json)
    assert ev["linked_discussions"] == [
        {"ref": f"{REPO}#5", "is_pr": False, "my_roles": ["participant"]}
    ]
    assert "get_discussion other/repo#9" not in fake_github.calls
    assert len(llm.calls) == 1


def test_a_reference_to_nothing_is_skipped_not_unknown(setup, conn, now, fake_github):
    a, pr = setup(body="See #404 and #405")  # neither exists on fake GitHub

    rec = a.decide(conn, pr, [], now)

    assert json.loads(rec.evidence_json)["linked_discussions"] == []
    assert rec.reason == "Nothing connects you to this PR."


def test_a_bot_mention_does_not_assign(setup, conn, now):
    bot = PRActivity("comment", "ci-bot", now, "@jgchn coverage dropped", False, is_bot=True)
    a, pr = setup(activity=(bot,))

    assert a.decide(conn, pr, [], now).reason == "Nothing connects you to this PR."


def test_codeowners_and_past_reviews_are_evidence(setup, conn, now, mirror, fake_github):
    mirror.commit({".github/CODEOWNERS": "* @someone\n*.txt @inference-sim/sim\n"}, "Owners")
    mirror.commit({"notes.txt": SCHED + "more\n"}, "Grow notes (#41)")
    fake_github.reviewed[REPO] = {41, 99}
    a, pr = setup(ScriptedLLM(SKIP))

    rec = a.decide(conn, pr, ["inference-sim/sim"], now)

    ev = json.loads(rec.evidence_json)
    assert ev["codeowners"] == ["notes.txt"]
    assert ev["past_reviews"] == [41]


def test_commit_emails_resolve_once_through_the_api(setup, conn, now, mirror, fake_github):
    sha = mirror.commit({"notes.txt": SCHED.replace("line 3", "mine 3")}, "Mine", "j@corp.com")
    fake_github.commit_logins[sha] = OWNER
    a, pr = setup(ScriptedLLM(SKIP, SKIP), files={"notes.txt": SCHED.replace("line 3", "x")})

    ev = json.loads(a.decide(conn, pr, [], now).evidence_json)

    assert ev["lines_i_wrote"]["mine"] == 1
    assert db.get_email_login(conn, "j@corp.com") == OWNER
    assert db.get_email_login(conn, ALICE) == ""  # GitHub links it to no account
    lookups = [c for c in fake_github.calls if c.startswith("commit_login")]
    assert len(lookups) == 2  # each email once, mine by noreply address without a call


def test_an_email_github_cant_resolve_is_tried_once_per_decision(setup, conn, now, fake_github):
    fake_github.commit_logins = MissingCommits()
    a, pr = setup(files={"notes.txt": SCHED.replace("line", "row")})

    a.decide(conn, pr, [], now)

    assert len([c for c in fake_github.calls if c.startswith("commit_login")]) == 1
    assert db.get_email_login(conn, ALICE) is None  # not cached: another commit may resolve


class MissingCommits(dict):
    """commit_logins where GitHub has none of the commits."""

    def get(self, key, default=None):
        return None


def test_candidates_leave_out_drafts_mine_requested_and_decided(setup, conn, now):
    a, pr = setup()
    add_pr(conn, 8, state=PRState.UNTRACKED, is_draft=True)
    add_pr(conn, 9, state=PRState.UNTRACKED, author=OWNER)
    add_pr(conn, 10, state=PRState.REVIEWING, review_requested_ever=True)
    assert [p.number for p in a.candidates(conn, REPO)] == [7]

    a.decide(conn, pr, [], now)
    assert a.candidates(conn, REPO) == []

    db.update_pr(conn, REPO, 7, head_sha="b" * 40)  # a push after a skip: decide again
    assert [p.number for p in a.candidates(conn, REPO)] == [7]


def test_a_pr_that_requested_me_before_is_no_candidate(setup, conn, now, fake_github):
    removed = ReviewRequestEvent(OWNER, False, now)  # requested, then I removed myself
    a, pr = setup(review_requests=(removed,))

    assert a.decide(conn, pr, [], now) is None
    assert db.latest_assignment(conn, REPO, 7) is None


def test_bad_replies_record_an_error_after_three_tries(setup, conn, now, alerts):
    a, pr = setup(ScriptedLLM("no json", "{}", '{"assign": "yes"}'), files={"sched.go": "x\n"})

    assert a.decide(conn, pr, [], now) is None
    assert a.decide(conn, pr, [], now) is None
    rec = a.decide(conn, pr, [], now)

    assert rec.decision == "error"
    assert [k for k, _ in alerts] == [AlertKind.LITELLM]


def test_llm_failure_alerts_and_skips_the_model_for_the_cycle(setup, conn, now, alerts):
    llm = ScriptedLLM(LLMError("down"))
    a, pr = setup(llm, files={"sched.go": "x\n"})

    assert a.decide(conn, pr, [], now) is None
    assert a.decide(conn, pr, [], now) is None  # same cycle: no second call
    assert len(llm.calls) == 1 and alerts[0][0] == AlertKind.LITELLM
    assert db.latest_assignment(conn, REPO, 7) is None


def test_a_refused_request_records_an_error(setup, conn, now, fake_github, alerts):
    fake_github.request_error = GitHubError("Review cannot be requested", 422)
    a, pr = setup(body="@jgchn")

    rec = a.decide(conn, pr, [], now)

    assert rec.decision == "error" and rec.requested_at is None
    assert "GitHub refused the review request" in rec.reason
    assert alerts[0][0] == AlertKind.GITHUB_ERROR


def test_poller_requests_and_the_next_poll_starts_the_reviewer(
    cfg, setup, db_path, conn, now, fake_github, alert
):
    a, _ = setup(body="@jgchn")
    launcher = FakeLauncher(db_path)
    poller = Poller(cfg, db_path, fake_github, launcher, alert, assigner=a)

    poller.poll_once()
    assert fake_github.review_requests == [(REPO, 7, OWNER)]
    fake_github.prs[(REPO, 7)] = replace(
        fake_github.prs[(REPO, 7)], updated_at=now + timedelta(minutes=1)
    )
    poller.poll_once()

    assert [(r.number, r.kind) for r in launcher.requests] == [(7, RunKind.REVIEWER)]
    assert db.get_pr(conn, REPO, 7).review_requested_ever
    assert len(fake_github.review_requests) == 1


def test_digest_says_why_i_was_self_assigned(cfg, setup, conn, now):
    from conftest import FakeLLM

    a, pr = setup(body="@jgchn")
    a.decide(conn, pr, [], now)
    db.update_pr(conn, REPO, 7, review_requested_ever=True, state=PRState.REVIEWING)

    digest = build_digest(conn, cfg, FakeLLM(cfg), now, plain=True)

    assert "Self-assigned: You were @-mentioned in the PR." in digest.text


# --- parsing helpers --------------------------------------------------------------------


def test_parse_reply_takes_the_last_line():
    assert asg.parse_reply('think\n```\n{"assign": true, "reason": " Owns it. "}\n```') == (
        asg.Verdict("assign", "llm", "Owns it.")
    )
    assert asg.parse_reply('{"assign": true}') is None
    assert asg.parse_reply('{"assign": 1, "reason": "x"}') is None
    assert asg.parse_reply("") is None


def test_no_rule_skip_when_the_lookup_budget_runs_out(setup, conn, now, monkeypatch):
    monkeypatch.setattr(asg, "MAX_EMAIL_LOOKUPS", 0)
    a, pr = setup(ScriptedLLM())

    assert a.decide(conn, pr, [], now) is None  # alice's email unresolved: retry next poll
    assert db.latest_assignment(conn, REPO, pr.number) is None


def test_glob_regex():
    rx = asg.glob_regex(".github/workflows/**")
    assert rx.fullmatch(".github/workflows/ci.yml") and rx.fullmatch(".github/workflows/a/b.yml")
    assert not asg.glob_regex("Makefile").fullmatch("sub/Makefile")
    assert asg.glob_regex("**/*.go").fullmatch("a/b/c.go")
    assert asg.glob_regex("**/*.go").fullmatch("c.go")
    assert not asg.glob_regex("*.go").fullmatch("a/c.go")


def test_codeowners_last_match_wins_and_gitignore_anchoring():
    rules = asg.parse_codeowners(
        "# owners\n* @all\n/docs/ @docs\nsim/*.go @sim  # inline comment\nREADME @me\n"
    )

    def owners(path):
        return next((o for rx, o in reversed(rules) if rx.fullmatch(path)), ())

    assert owners("x.py") == ("@all",)
    assert owners("docs/a/b.md") == ("@docs",)
    assert owners("sub/docs/a.md") == ("@all",)  # leading / anchors
    assert owners("sim/a.go") == ("@sim",)
    assert owners("sim/x/a.go") == ("@all",)  # * stays within a directory
    assert owners("pkg/README") == ("@me",)  # no slash: any depth
    nested = asg.parse_codeowners("docs/* @me\n")
    assert nested[0][0].fullmatch("docs/a.md") and not nested[0][0].fullmatch("docs/x/b.md")


def test_references_and_mentions_skip_code():
    text = "Fixes #5 and o/r#6, see https://github.com/a/b/pull/7 `#8` &#9; @Bob @org/team x@y"
    assert asg.references(text, REPO) == [("a/b", 7), ("o/r", 6), (REPO, 5)]
    assert asg.mentioned(text) == ["Bob", "org/team"]


def test_old_ranges_and_go_symbols():
    diff = "\n".join(
        [
            "--- a/sim/s.go",
            "+++ b/sim/s.go",
            "@@ -3,2 +3,2 @@",
            "-func (s *S) Run(n int) {",
            "-type Queue struct{}",
            "+func (s *S) Run() {",
            "@@ -10 +9,0 @@",
            "-func TestX(t *testing.T) {",
            "@@ -20,0 +20,3 @@",
            "--- /dev/null",
            "+++ b/new.go",
            "@@ -0,0 +1 @@",
        ]
    )
    assert asg.old_ranges(diff) == {"sim/s.go": [(3, 2), (10, 1)]}
    assert asg.changed_go_symbols(diff) == ["Run", "Queue"]
