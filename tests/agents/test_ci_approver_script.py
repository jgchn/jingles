"""config/agents/ci_approver.py (pr-ci-approver), DESIGN.md 4.8: the cases of
tests/test_ci_approver.py about evidence, hard rules, the model, and suggest and auto mode,
against fake api-proxy and LLM servers and a real git repo as the mirror."""

from datetime import UTC, datetime, timedelta

import pytest
from script_fakes import OWNER, REPO, Run, config, load_script, pr_json

cia = load_script("ci_approver.py")

ROUTER = "package sim\n\nfunc Route(n int) int {\n\treturn n\n}\n"
SAFE = '{"approve": true, "reason": "Ordinary routing change with tests.", "concerns": []}'
LOOK = (
    'Reads env.\n{"approve": false, "reason": "A test reads GITHUB_TOKEN.", '
    '"concerns": ["route_test.go:3: os.Getenv(\\"GITHUB_TOKEN\\")"]}'
)
AUTO = config(ci_approver={"mode": "auto"})


def held(run_id: int, name: str, workflow_id: int | None = None, **fields):
    return {
        "id": run_id,
        "name": name,
        "path": f".github/workflows/{name.lower()}.yml",
        "workflow_id": workflow_id or run_id,
        "event": "pull_request",
        "status": "completed",
        "conclusion": "action_required",
        **fields,
    }


@pytest.fixture
def run(tmp_path):
    r = Run(tmp_path, "pr-ci-approver")
    r.mirror.commit({"route.go": ROUTER, "README.md": "# sim\n"}, "Add router")
    yield r
    r.close()


def publish(run, files=None, sha=None, runs=None, **fields) -> str:
    """PR 7 from outside at a head committed with files (or sha), its runs held."""
    sha = sha or run.mirror.pull(7, files)
    run.proxy.prs[7] = pr_json(7, sha, **fields)
    run.proxy.runs[sha] = [held(41, "CI"), held(42, "gofmt")] if runs is None else runs
    run.head_sha = sha  # the head the engine started the run for
    return sha


def decide(run, *replies):
    """The result line and the recorded decision for the PR's head."""
    run.llm.replies = list(replies)
    line = cia.run(run.environ())
    assert run.llm.replies == [], "unused model replies"
    return line, run.proxy.state.get(run.proxy.prs[7]["head"]["sha"])


# --- the model's cases -------------------------------------------------------------------


def test_ordinary_code_goes_to_the_model_and_suggest_mode_only_tells_me(run):
    publish(run, {"route.go": ROUTER.replace("return n", "return n + 1")})

    line, rec = decide(run, SAFE)

    assert line == (
        "CI_APPROVER: LOOKS_SAFE (Looks safe: Ordinary routing change with tests. "
        "Approve it on GitHub.)"
    )
    assert (rec["decision"], rec["decided_by"], rec["approved_by"]) == ("approve", "llm", None)
    assert rec["run_ids"] == [41, 42]
    assert run.proxy.approved_runs == [] and run.proxy.wrote() == ["PUT /state", "PUT /state"]
    prompt, system = run.llm.prompts[0]
    assert system.startswith(cia.PREAMBLE) and "When a PR's CI can run" in system
    assert "kind: agent" not in system
    assert "return n + 1" in prompt and '"judged": "the whole PR"' in prompt


def test_auto_mode_approves_what_the_model_finds_safe(run):
    run.config(AUTO)
    publish(run, {"route.go": ROUTER.replace("return n", "return n + 1")})

    line, rec = decide(run, SAFE)

    assert line == "CI_APPROVER: APPROVED (Ordinary routing change with tests.)"
    assert run.proxy.approved_runs == [41, 42] and rec["approved_by"] == "auto"


def test_not_safe_escalates_with_the_concerns_even_in_auto_mode(run):
    run.config(AUTO)
    publish(run, {"route_test.go": 'package sim\n\nvar t = os.Getenv("GITHUB_TOKEN")\n'})

    line, rec = decide(run, LOOK)

    assert line == (
        "CI_APPROVER: NEEDS_LOOK (Needs your look: A test reads GITHUB_TOKEN. "
        'Concerns: route_test.go:3: os.Getenv("GITHUB_TOKEN").)'
    )
    assert rec["concerns"] == ['route_test.go:3: os.Getenv("GITHUB_TOKEN")']
    assert run.proxy.approved_runs == []


def test_a_dependency_change_is_pointed_out_to_the_model(run):
    publish(run, {"go.mod": "module sim\n\nrequire golang.org/x/sync v0.8.0\n"})

    decide(run, SAFE)

    assert '"dependency_paths": [\n  "go.mod"\n ]' in run.llm.prompts[0][0]


@pytest.mark.parametrize(
    "reply", ["no json", '{"approve": "yes", "reason": "x"}', '{"approve": true}']
)
def test_bad_replies_record_an_error_that_needs_my_look(run, reply):
    publish(run, {"route.go": ROUTER.replace("n int", "m int").replace("return n", "return m")})

    line, rec = decide(run, reply, reply, reply)

    assert (
        line
        == "CI_APPROVER: NEEDS_LOOK (Needs your look: No usable answer from the model in 3 tries.)"
    )
    assert (rec["decision"], rec["decided_by"]) == ("error", "llm")


def test_a_model_failure_leaves_the_head_undecided(run):
    head = publish(run, {"route.go": ROUTER.replace("return n", "return 2 * n")})

    with pytest.raises(cia.ScriptError, match="model call failed"):
        decide(run, 503)
    assert head not in run.proxy.state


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
        ({"build/Dockerfile": "FROM alpine\n"}, "It changes what CI runs (build/Dockerfile)."),
        (
            {"blob.go": 'package sim\n\nvar b = "' + "QUJD" * 60 + '"\n'},
            "long encoded strings (blob.go:3)",
        ),
        ({"logo.png": b"\x89PNG\x00\x01"}, "binary files (logo.png)"),
        ({"big.txt": "x" * ((1 << 20) + 1)}, "files over 1 MiB (big.txt)"),
    ],
)
def test_what_a_person_must_see_escalates_without_the_model(run, files, reason):
    run.config(AUTO)
    publish(run, files)

    line, rec = decide(run)

    assert line.startswith("CI_APPROVER: NEEDS_LOOK (Needs your look: ") and reason in line
    assert (rec["decision"], rec["decided_by"]) == ("escalate", "rule")
    assert run.llm.requests == [] and run.proxy.approved_runs == []


def test_a_diff_too_long_to_judge_escalates(run):
    run.config(config(ci_approver={"max_diff_chars": 100}))
    publish(run, {"route.go": ROUTER + "// " + "x" * 120 + "\n"})

    _, rec = decide(run)

    assert rec["decided_by"] == "rule" and "too long to judge" in rec["reason"]


def _created(days: int) -> str:
    return (datetime.now(UTC) - timedelta(days=days)).strftime("%Y-%m-%dT%H:%M:%SZ")


def test_a_new_account_with_no_contributions_escalates(run):
    run.proxy.accounts["alice"] = _created(3)
    publish(
        run,
        {"route.go": ROUTER.replace("return n", "return 3")},
        author_association="FIRST_TIME_CONTRIBUTOR",
    )

    _, rec = decide(run)

    assert rec["decided_by"] == "rule"
    assert rec["reason"] == "@alice's account is 3 days old, with no earlier contributions."


def test_min_account_age_comes_from_config(run):
    run.config(config(ci_approver={"min_account_age": 48 * 3600}))  # seconds
    run.proxy.accounts["alice"] = _created(3)
    publish(run, {"route.go": ROUTER.replace("return n", "return 3")}, author_association="NONE")
    assert decide(run, SAFE)[1]["decided_by"] == "llm"


def test_a_new_account_that_contributed_goes_to_the_model(run):
    run.proxy.accounts["alice"] = _created(3)
    publish(run, {"route.go": ROUTER.replace("return n", "return 3")})  # CONTRIBUTOR
    assert decide(run, SAFE)[1]["decided_by"] == "llm"


def test_ci_approved_on_another_of_the_authors_prs_counts(run):
    run.proxy.keys["ci_approved:alice"] = {
        "repo": REPO,
        "number": 3,
        "head": "a" * 40,
        "by": "auto",
    }
    run.proxy.accounts["alice"] = _created(3)
    publish(
        run,
        {"route.go": ROUTER.replace("return n", "return 3")},
        author_association="FIRST_TIME_CONTRIBUTOR",
    )

    _, rec = decide(run, SAFE)

    assert rec["decided_by"] == "llm" and rec["evidence"]["author"]["ci_approved_before"] is True


def test_an_approval_is_remembered_for_the_authors_next_prs(run):
    run.config(AUTO)
    head = publish(run, {"route.go": ROUTER.replace("return n", "return n + 1")})

    decide(run, SAFE)

    assert run.proxy.keys["ci_approved:alice"] == {
        "repo": REPO, "number": 7, "head": head, "by": "auto"
    }  # fmt: skip


def test_runs_i_approved_on_github_are_recorded_when_they_leave_the_hold(run):
    head = publish(run, {"route.go": ROUTER.replace("return n", "return n + 1")})
    decide(run, SAFE)  # suggest mode: I approve on GitHub
    for r in run.proxy.runs[head]:
        r.update(status="queued", conclusion=None)

    line, rec = decide(run)

    assert line == "CI_APPROVER: NOT_CANDIDATE (Its CI was approved on GitHub.)"
    assert rec["approved_by"] == "other" and run.proxy.keys["ci_approved:alice"]["by"] == "other"


def test_docs_only_are_approved_without_the_model(run):
    run.config(AUTO)
    publish(run, {"README.md": "# sim\n\nRoutes requests.\n"})

    line, rec = decide(run)

    assert line == "CI_APPROVER: APPROVED (It changes only files CI never runs (docs).)"
    assert (rec["decision"], rec["decided_by"], rec["approved_by"]) == ("approve", "rule", "auto")
    assert run.llm.requests == [] and run.proxy.approved_runs == [41, 42]


# --- follow-up heads ---------------------------------------------------------------------


def _approved_head(run) -> str:
    run.config(AUTO)
    head = publish(run, {"route.go": ROUTER.replace("return n", "return n + 1")})
    decide(run, SAFE)
    return head


def test_merging_the_base_branch_keeps_the_approval_without_the_model(run):
    approved = _approved_head(run)
    run.mirror.commit({"other.go": "package sim\n"}, "Main moves on")
    run.mirror.git("checkout", "-q", "pr-7")
    run.mirror.git("merge", "-q", "--no-edit", "main")
    head = run.mirror.git("rev-parse", "HEAD")
    run.mirror.git("checkout", "-q", "main")
    publish(run, sha=head, runs=[held(51, "CI")])

    line, rec = decide(run)

    assert (rec["decision"], rec["decided_by"]) == ("approve", "rule") and len(
        run.llm.requests
    ) == 1
    assert rec["reason"].startswith(f"Its changes are the same as at {approved[:7]}")
    assert line.startswith("CI_APPROVER: APPROVED (") and run.proxy.approved_runs[-1] == 51
    assert run.proxy.state[""]["heads"] == [approved, head]


def test_a_new_push_is_judged_on_what_changed_since_the_approval(run):
    approved = _approved_head(run)
    run.mirror.git("checkout", "-q", "pr-7")
    head = run.mirror.commit({"route_test.go": "package sim\n\n// covers Route\n"}, "Add a test")
    run.mirror.git("checkout", "-q", "main")
    run.config(config())
    publish(run, sha=head, runs=[held(51, "CI")])

    decide(run, SAFE)

    prompt = run.llm.prompts[-1][0]
    judged = prompt.split("Diff to judge")[1].split("The whole PR's diff")[0]
    assert f"changes since {approved[:12]}" in prompt
    assert "covers Route" in judged and "return n + 1" not in judged
    assert "return n + 1" in prompt.split("The whole PR's diff")[1]  # context


def test_a_new_push_that_touches_ci_escalates_again(run):
    _approved_head(run)
    run.mirror.git("checkout", "-q", "pr-7")
    head = run.mirror.commit({".github/workflows/ci.yml": "on: push\n"}, "Tweak CI")
    run.mirror.git("checkout", "-q", "main")
    publish(run, sha=head)

    _, rec = decide(run)

    assert rec["decision"] == "escalate" and ".github/workflows/ci.yml" in rec["reason"]


def test_runs_approved_on_github_count_as_someone_elses_approval(run):
    first = publish(run, {"route.go": ROUTER.replace("return n", "return n - 1")})
    decide(run, LOOK)  # suggest mode: I look, and approve on GitHub
    for r in run.proxy.runs[first]:
        r.update(status="completed", conclusion="success")
    run.mirror.commit({"other.go": "package sim\n"}, "Main moves on")
    run.mirror.git("checkout", "-q", "pr-7")
    run.mirror.git("merge", "-q", "--no-edit", "main")
    head = run.mirror.git("rev-parse", "HEAD")
    run.mirror.git("checkout", "-q", "main")
    publish(run, sha=head, runs=[held(51, "CI")])

    line, rec = decide(run)

    assert run.proxy.state[first]["approved_by"] == "other"
    assert line.startswith("CI_APPROVER: LOOKS_SAFE (Looks safe: Its changes are the same as at")
    assert rec["evidence"]["author"]["ci_approved_before"] is True


def test_a_reopen_that_holds_new_runs_is_no_approval(run):
    run.config(AUTO)
    first = publish(run, {"route.go": ROUTER.replace("return n", "return n - 1")})
    decide(run, LOOK)
    # A close and reopen holds new runs at the same head; the recorded ones never ran.
    run.proxy.runs[first] += [held(61, "CI", workflow_id=41), held(62, "gofmt", workflow_id=42)]

    line, rec = decide(run)

    assert line.startswith("CI_APPROVER: NEEDS_LOOK") and rec["approved_by"] is None
    assert "ci_approved:alice" not in run.proxy.keys
    # A rebase onto main is no follow-up of an approval either.
    run.mirror.commit({"other.go": "package sim\n"}, "Main moves on")
    run.mirror.git("checkout", "-q", "pr-7")
    run.mirror.git("merge", "-q", "--no-edit", "main")
    head = run.mirror.git("rev-parse", "HEAD")
    run.mirror.git("checkout", "-q", "main")
    publish(run, sha=head, runs=[held(71, "CI")])

    _, rec = decide(run, LOOK)

    assert run.proxy.state[first]["approved_by"] is None and run.proxy.approved_runs == []
    assert rec["evidence"]["follow_up"] is None


def test_recorded_runs_that_are_gone_are_no_approval(run):
    first = publish(run, {"route.go": ROUTER.replace("return n", "return n - 1")})
    decide(run, LOOK)
    run.proxy.runs[first] = [held(61, "CI", workflow_id=41)]  # 41 and 42 were deleted

    line, rec = decide(run)

    assert line.startswith("CI_APPROVER: NEEDS_LOOK") and rec["approved_by"] is None


def test_runs_approved_on_github_at_the_head_are_recorded(run):
    head = publish(run, {"route.go": ROUTER.replace("return n", "return n - 1")})
    decide(run, LOOK)
    for r in run.proxy.runs[head]:
        r.update(status="in_progress", conclusion=None)

    line, rec = decide(run)

    assert line == "CI_APPROVER: NOT_CANDIDATE (Its CI was approved on GitHub.)"
    assert rec["approved_by"] == "other" and run.proxy.keys["ci_approved:alice"]["by"] == "other"


def test_runs_still_held_on_an_earlier_head_are_no_approval(run):
    first = publish(run, {"route.go": ROUTER.replace("return n", "return n - 1")})
    decide(run, LOOK)
    run.mirror.git("checkout", "-q", "pr-7")
    head = run.mirror.commit({"route_test.go": "package sim\n"}, "More")
    run.mirror.git("checkout", "-q", "main")
    publish(run, sha=head, runs=[held(51, "CI")])

    _, rec = decide(run, SAFE)

    assert run.proxy.state[first]["approved_by"] is None
    assert rec["evidence"]["judged"] == "the whole PR" and rec["evidence"]["follow_up"] is None


# --- candidates and acting ---------------------------------------------------------------


@pytest.mark.parametrize(
    ("fields", "runs"),
    [
        ({}, []),  # CI runs already
        ({"draft": True}, None),
        ({"user": {"login": "dependabot[bot]"}}, None),
        ({"user": {"login": OWNER}}, None),
        ({"state": "closed"}, None),
        ({}, [held(41, "CI", event="issue_comment")]),  # not the PR's CI
        ({}, [held(41, "CI"), held(43, "CI", workflow_id=41, conclusion="success")]),  # superseded
    ],
)
def test_no_candidate_is_decided(run, fields, runs):
    head = publish(run, {"a.go": "package sim\n"}, runs=runs, **fields)

    line, _ = decide(run)

    assert line == "CI_APPROVER: NOT_CANDIDATE (Nothing on its head waits for approval.)"
    assert head not in run.proxy.state


def test_a_decided_head_says_the_same_again(run):
    publish(run, {"route.go": ROUTER.replace("return n", "return n + 1")})
    first, _ = decide(run, SAFE)
    assert decide(run)[0] == first and len(run.llm.requests) == 1


def test_a_head_newer_than_the_runs_is_left_for_its_own_run(run):
    publish(run, {"route.go": ROUTER.replace("return n", "return n + 1")})
    run.head_sha = "e" * 40  # the engine started this run for an older head

    line, _ = decide(run)

    assert line == "CI_APPROVER: NOT_CANDIDATE (The head moved since this run started.)"
    assert run.proxy.wrote() == []


def test_a_head_the_mirror_lacks_waits_for_a_later_run(run):
    publish(run, sha="f" * 40)
    with pytest.raises(cia.ScriptError, match="not in the mirror yet"):
        decide(run)


def test_a_push_before_the_approval_leaves_the_runs_held(run):
    run.config(AUTO)
    head = publish(run, {"route.go": ROUTER.replace("return n", "return n + 1")})
    run.proxy.heads = [head, "e" * 40]

    line, rec = decide(run, SAFE)

    assert line.startswith(
        "CI_APPROVER: APPROVE_FAILED (Couldn't approve CI: the author pushed again"
    )
    assert rec["approved_by"] is None and run.proxy.approved_runs == []


@pytest.mark.parametrize(
    ("error", "problem"),
    [
        (
            (403, {"message": "Resource not accessible"}),
            "GitHub refused it (the token needs Actions write)",
        ),
        (
            (403, {"refused": "pr-7 is in its grant's no-go list"}),
            "api-proxy refused it (pr-7 is in its grant's no-go list)",
        ),
        ((500, {"message": "oops"}), "GitHub returned an error (500)"),
    ],
)
def test_a_refused_approval_tells_me(run, error, problem):
    run.config(AUTO)
    run.proxy.approve_error = error
    publish(run, {"README.md": "# docs\n"})

    line, rec = decide(run)

    assert (
        line
        == f"CI_APPROVER: APPROVE_FAILED (Couldn't approve CI: {problem}. Approve it on GitHub.)"
    )
    assert rec["approved_by"] is None


def test_manual_posting_mode_leaves_the_head_undecided(run):
    run.config(AUTO)
    run.proxy.approve_error = (
        403,
        {"refused": "o/r#7 is in manual posting mode: only a review goes up"},
    )
    head = publish(run, {"README.md": "# docs\n"})

    with pytest.raises(cia.ScriptError, match="manual posting mode"):
        decide(run)
    assert head not in run.proxy.state and "" not in run.proxy.state


def test_a_failed_read_exits_with_one_line(run):
    publish(run, {"README.md": "# docs\n"})
    del run.proxy.prs[7]

    out = run.subprocess("ci_approver.py")

    assert out.returncode == 1 and out.stdout == ""
    assert out.stderr.strip().splitlines() == ["pr-ci-approver: no decision: HTTP 404: Not Found"]


def test_the_script_runs_on_the_standard_library_alone(run):
    publish(run, {"README.md": "# docs\n"})

    out = run.subprocess("ci_approver.py")

    assert out.returncode == 0, out.stderr
    assert out.stdout.strip().splitlines()[-1] == (
        "CI_APPROVER: LOOKS_SAFE (Looks safe: It changes only files CI never runs (docs). "
        "Approve it on GitHub.)"
    )


# --- parsing -----------------------------------------------------------------------------


def test_parse_reply_reads_the_last_line():
    v = cia.parse_reply(
        'thinking\n```\n{"approve": false, "reason": " a  b ", "concerns": ["x", " "]}\n```'
    )
    assert (v.decision, v.reason, v.concerns) == ("escalate", "a b", ("x",))
    assert cia.parse_reply('{"approve": true, "reason": "ok", "concerns": "x"}') is None


def test_settings_default_as_the_engine_does():
    s = cia.load_settings(config())
    assert (s.owner, s.mode, s.max_diff_chars, s.min_account_age) == (
        OWNER,
        "suggest",
        40000,
        timedelta(days=30),
    )
    assert s.ci_paths == cia.Settings(owner=OWNER).ci_paths and s.inert_paths == ("**/*.md",)


def test_min_account_age_is_seconds():
    assert cia.load_settings(config(ci_approver={"min_account_age": 90})).min_account_age == (
        timedelta(seconds=90)
    )
    with pytest.raises(cia.ScriptError, match="must be seconds"):
        cia.load_settings(config(ci_approver={"min_account_age": "30d"}))
