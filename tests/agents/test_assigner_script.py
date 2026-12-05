"""config/agents/assigner.py (pr-assigner), DESIGN.md 4.7: the cases of tests/test_assigner.py
about evidence, hard rules, the model, and acting, against fake api-proxy and LLM servers
and a real git repo as the mirror."""

import pytest
from script_fakes import (
    ALICE,
    CONNECTION,
    OWNER,
    REPO,
    Run,
    config,
    discussion,
    load_script,
    pr_json,
)

asg = load_script("assigner.py")

ME = f"123+{OWNER}@users.noreply.github.com"  # resolves to my login without the API
BOB = "bob@example.com"
SCHED = "\n".join(f"line {i}" for i in range(1, 11)) + "\n"
ASSIGN = (
    'Strong ownership.\n{"assign": true, "reason": "You wrote the scheduler lines it rewrites."}'
)
SKIP = '{"assign": false, "reason": "Only a passing link."}'
AT = "2026-12-01T10:00:00Z"


@pytest.fixture
def run(tmp_path):
    r = Run(tmp_path, "pr-assigner")
    r.mirror.commit(
        {"sched.go": "package sim\n\nfunc Schedule() int {\n\treturn 1\n}\n"}, "Add sched", ME
    )
    r.mirror.commit(
        {"user.go": "package sim\n\nfunc use() int { return Schedule() }\n"}, "Use it", ME
    )
    r.mirror.commit({"notes.txt": SCHED}, "Add notes", ALICE)
    yield r
    r.close()


def publish(run, files=None, message="Change", **fields) -> str:
    files = files or {"notes.txt": SCHED.replace("line 3", "LINE 3")}
    sha = run.mirror.pull(7, files, message)
    run.proxy.prs[7] = pr_json(7, sha, **fields)
    return sha


def decide(run, *replies):
    """The result line and the recorded decision for the PR's head."""
    run.llm.replies = list(replies)
    line = asg.run(run.environ())
    assert run.llm.replies == [], "unused model replies"
    return line, run.proxy.state.get(run.proxy.prs[7]["head"]["sha"])


def review(login, state, body="", **user):
    return {
        "id": hash(login) % 1000,
        "user": {"login": login, "type": "User", **user},
        "state": state,
        "body": body,
        "submitted_at": AT,
    }


def comment(login, body, **user):
    return {"id": 1, "user": {"login": login, "type": "User", **user}, "body": body}


# --- the model's cases -------------------------------------------------------------------


def test_lines_i_wrote_go_to_the_model_and_assign_requests_my_review(run):
    publish(run, {"sched.go": "package sim\n\nfunc Schedule(n int) int {\n\treturn n\n}\n"})

    line, rec = decide(run, ASSIGN)

    assert line == "ASSIGNER: ASSIGN (You wrote the scheduler lines it rewrites.)"
    assert (rec["decision"], rec["decided_by"], rec["requested"]) == ("assign", "llm", True)
    assert run.proxy.review_requests == [{"number": 7, "reviewers": [OWNER]}]
    ev = rec["evidence"]
    assert ev["lines_i_wrote"]["mine"] == 2 and ev["lines_i_wrote"]["changed_lines"] == 2
    assert ev["callers_of_changed_apis"]["used_in_my_files"] == {"Schedule": ["user.go"]}
    assert ev["my_recent_commits"] == {"sched.go": 1}
    prompt, system = run.llm.prompts[0]
    assert system.startswith(asg.PREAMBLE) and "When a PR needs my review" in system
    assert "kind: agent" not in system  # the criteria, not the agent's frontmatter
    assert '"mine": 2' in prompt and "func Schedule(n int)" in prompt
    assert run.llm.requests[0]["model"] == "claude-test"


def test_model_skip_is_recorded_without_a_request(run):
    publish(run, {"user.go": "package sim\n"})

    line, rec = decide(run, SKIP)

    assert line == "ASSIGNER: SKIP (Only a passing link.)"
    assert (rec["decision"], rec["decided_by"], rec["requested"]) == ("skip", "llm", False)
    assert run.proxy.review_requests == []


def test_a_decided_head_says_the_same_again_without_deciding(run):
    publish(run, body="cc @jgchn")
    first, _ = decide(run)
    calls = len(run.proxy.calls)

    again, _ = decide(run)

    assert again == first and len(run.proxy.review_requests) == 1
    assert run.proxy.calls[calls:] == [
        f"GET /{CONNECTION}/repos/inference-sim/inference-sim/pulls/7",
        *[
            f"GET /{CONNECTION}/repos/{REPO}/{p}"
            for p in (
                "pulls/7/reviews",
                "issues/7/comments",
                "pulls/7/comments",
                "issues/7/timeline",
            )
        ],
        "GET /state",
    ]


# --- the hard rules ----------------------------------------------------------------------


def test_nothing_connecting_me_skips_without_the_model(run):
    publish(run)

    line, rec = decide(run)

    assert line == "ASSIGNER: SKIP (Nothing connects you to this PR.)"
    assert rec["decided_by"] == "rule" and run.llm.requests == []
    assert run.proxy.review_requests == []


def test_a_mention_assigns_without_the_model(run):
    publish(run, body="cc @jgchn for the routing bits, not `@nobody`")

    line, rec = decide(run)

    assert line == "ASSIGNER: ASSIGN (You were @-mentioned in the PR.)"
    assert rec["decided_by"] == "rule" and run.llm.requests == []
    assert run.proxy.review_requests == [{"number": 7, "reviewers": [OWNER]}]


def test_a_mention_in_code_does_not_count(run):
    publish(run, body="Run `ping @jgchn` and\n```\n@jgchn\n```")
    assert decide(run)[1]["reason"] == "Nothing connects you to this PR."


def test_a_bot_mention_does_not_assign(run):
    publish(run)
    run.proxy.comments[7] = [comment("ci-bot", "@jgchn coverage dropped", type="Bot")]
    assert decide(run)[1]["reason"] == "Nothing connects you to this PR."


def test_a_marked_comment_of_mine_is_no_part_in_the_discussion(run):
    publish(run)
    run.proxy.comments[7] = [
        comment(OWNER, "Fixed.\n\n<!-- pr-fixer run=3 call=1 sha=" + "a" * 40 + " -->")
    ]
    assert decide(run)[1]["reason"] == "Nothing connects you to this PR."


def test_a_sensitive_path_assigns(run):
    publish(run, {".github/workflows/ci.yml": "on: push\n"})

    _, rec = decide(run)

    assert (
        rec["decided_by"] == "rule"
        and "sensitive paths (.github/workflows/ci.yml)" in rec["reason"]
    )


def test_sensitive_paths_come_from_config(run):
    run.config(config(assigner={"sensitive_paths": ["docs/**"]}))
    publish(run, {"docs/a.md": "x\n"})
    assert "sensitive paths (docs/a.md)" in decide(run)[1]["reason"]


def test_reverting_my_commit_assigns(run):
    mine = run.mirror.git("log", "-1", "--format=%H", "--", "user.go")
    publish(run, {"user.go": None}, message=f'Revert "Use it"\n\nThis reverts commit {mine}.')

    _, rec = decide(run)

    assert rec["decided_by"] == "rule" and rec["reason"].startswith("It reverts your work")


def test_reverting_my_pr_assigns(run):
    run.proxy.discussions[(REPO, 3)] = discussion(OWNER, is_pr=True)
    publish(run, title='Revert "Add routing"', body=f"Reverts {REPO}#3")

    assert decide(run)[1]["reason"] == f"It reverts your work ({REPO}#3)."


def test_an_approval_covers_it(run):
    publish(run, {"sched.go": "package sim\n"})
    run.proxy.reviews[7] = [review("bob", "APPROVED", "LGTM")]

    line, rec = decide(run)

    assert line == "ASSIGNER: SKIP (Already covered by bob.)" and rec["decided_by"] == "rule"


def test_a_bot_approval_does_not_cover_it(run):
    publish(run, {"sched.go": "package sim\n"})
    run.proxy.reviews[7] = [review("auto", "APPROVED", type="Bot")]
    assert decide(run, SKIP)[1]["decided_by"] == "llm"


def test_a_bigger_owner_reviewing_covers_it(run):
    bobs = "package sim\n\nfunc Other() int {\n\tx := 2\n\treturn x * 3\n}\n"
    run.mirror.commit({"sched.go": bobs}, "Bob", BOB)  # 3 of the 5 lines it removes are bob's
    run.proxy.keys["commit_emails"] = {BOB: "bob"}  # cached by an earlier run, on any PR
    publish(run, {"sched.go": "package sim\n"}, requested_reviewers=[{"login": "bob"}])

    assert decide(run)[1]["reason"] == "Already covered by bob."


# --- evidence ----------------------------------------------------------------------------


def test_the_default_branch_comes_from_github_not_the_mirror_head(run):
    publish(run)
    # As two of the cluster's mirror clones have it; git won't set this name itself.
    (run.mirror.path / ".git" / "HEAD").write_text("ref: refs/heads/.invalid\n")

    _, rec = decide(run)

    assert rec["evidence"]["builds_on_my_work"] == {
        "base_branch_is_mine": False,
        "mine": False,
        "my_commits_in_pr": [],
    }
    assert rec["reason"] == "Nothing connects you to this PR."


def test_a_base_branch_of_mine_is_building_on_my_work(run):
    run.mirror.git("checkout", "-q", "-b", "stack", "main")
    run.mirror.commit({"stack.txt": "base\n"}, "My base", ME)  # the branch's tip is mine
    run.mirror.git("checkout", "-q", "main")
    publish(run, base_ref="stack")

    assert decide(run, SKIP)[1]["evidence"]["builds_on_my_work"]["base_branch_is_mine"] is True


def test_linked_discussion_i_took_part_in_is_evidence(run):
    run.proxy.discussions[(REPO, 5)] = discussion("frank", participants=(OWNER,))
    publish(run, body="Fixes #5, see https://github.com/other/repo/issues/9")
    run.proxy.timeline[7] = [
        {
            "event": "cross-referenced",
            "source": {"issue": {"number": 9, "repository": {"full_name": "other/repo"}}},
        }
    ]

    _, rec = decide(run, SKIP)

    assert rec["evidence"]["linked_discussions"] == [
        {"ref": f"{REPO}#5", "is_pr": False, "my_roles": ["participant"]}
    ]
    assert [(v["owner"], v["name"], v["number"]) for v in run.proxy.graphql_vars] == [
        ("inference-sim", "inference-sim", 5)  # other/repo is not watched: never fetched
    ]
    assert len(run.llm.requests) == 1


def test_a_reference_to_nothing_is_skipped_not_unknown(run):
    publish(run, body="See #404 and #405")  # neither exists on fake GitHub

    _, rec = decide(run)

    assert rec["evidence"]["linked_discussions"] == []
    assert rec["reason"] == "Nothing connects you to this PR."


def test_codeowners_and_past_reviews_are_evidence(run):
    run.mirror.commit({".github/CODEOWNERS": "* @someone\n*.txt @inference-sim/sim\n"}, "Owners")
    run.mirror.commit({"notes.txt": SCHED + "more\n"}, "Grow notes (#41)")
    run.proxy.reviewed = [41, 99, 100]  # two pages
    run.proxy.teams = ["inference-sim/sim"]
    publish(run)

    _, rec = decide(run, SKIP)

    assert rec["evidence"]["codeowners"] == ["notes.txt"]
    assert rec["evidence"]["past_reviews"] == [41]
    assert run.proxy.keys[f"reviewed:{REPO}"]["numbers"] == [41, 99, 100]  # cached for a day


def test_commit_emails_resolve_once_through_the_api_and_are_kept(run):
    sha = run.mirror.commit({"notes.txt": SCHED.replace("line 3", "mine 3")}, "Mine", "j@corp.com")
    run.proxy.commit_logins[sha] = OWNER
    publish(run, {"notes.txt": SCHED.replace("line 3", "x")})

    _, rec = decide(run, SKIP)

    assert rec["evidence"]["lines_i_wrote"]["mine"] == 1
    # Kept across PRs, as today's commit_emails; "": no account.
    assert run.proxy.keys["commit_emails"] == {"j@corp.com": OWNER, ALICE: ""}
    assert "" not in run.proxy.state
    lookups = [c for c in run.proxy.calls if "/commits/" in c]
    assert len(lookups) == 2  # each email once, mine by noreply address without a call


def test_an_email_github_cant_resolve_is_tried_once_per_decision(run):
    run.proxy.missing_commits = True
    publish(run, {"notes.txt": SCHED.replace("line", "row")})

    decide(run)

    assert len([c for c in run.proxy.calls if "/commits/" in c]) == 1
    assert ALICE not in run.proxy.keys.get("commit_emails", {})  # another commit may resolve


def test_no_rule_skip_when_the_lookup_budget_runs_out(run, monkeypatch):
    monkeypatch.setattr(asg, "MAX_EMAIL_LOOKUPS", 0)
    head = publish(run)

    with pytest.raises(asg.ScriptError, match="undercounted"):
        decide(run)
    assert head not in run.proxy.state  # no decision: a later run retries


# --- candidates and acting ---------------------------------------------------------------


@pytest.mark.parametrize(
    "fields",
    [
        {"draft": True},
        {"state": "closed"},
        {"user": {"login": OWNER, "type": "User"}},
        {"requested_reviewers": [{"login": OWNER}]},
        {"requested_teams": [{"slug": "sim"}]},
    ],
)
def test_no_candidate_is_decided(run, fields):
    run.proxy.teams = ["inference-sim/sim"]
    head = publish(run, body="@jgchn", **fields)

    line, _ = decide(run)

    assert line.startswith("ASSIGNER: NOT_CANDIDATE (")
    assert head not in run.proxy.state and run.proxy.review_requests == []


def test_a_pr_that_requested_me_before_is_no_candidate(run):
    publish(run, body="@jgchn")
    run.proxy.timeline[7] = [  # requested, then I removed myself
        {"event": "review_requested", "requested_reviewer": {"login": OWNER}},
        {"event": "review_request_removed", "requested_reviewer": {"login": OWNER}},
    ]

    assert decide(run)[0].startswith("ASSIGNER: NOT_CANDIDATE")


def test_team_requests_count_only_with_include_team_requests(run):
    run.config(config(review={"include_team_requests": False}))
    run.proxy.teams = ["inference-sim/sim"]
    publish(run, body="@jgchn", requested_teams=[{"slug": "sim"}])
    assert decide(run)[0].startswith("ASSIGNER: ASSIGN")


NO_TEAMS = (403, {"message": "Resource not accessible by personal access token"})


def test_teams_github_wont_show_count_as_none(run, capsys):
    run.proxy.teams_error = NO_TEAMS
    publish(run, body="@jgchn")

    assert decide(run)[0].startswith("ASSIGNER: ASSIGN")
    assert "can't read my teams, so I have none" in capsys.readouterr().err


def test_teams_github_wont_show_fail_the_run_when_a_team_was_requested(run):
    run.proxy.teams_error = NO_TEAMS
    head = publish(run, body="@jgchn", requested_teams=[{"slug": "sim"}])

    with pytest.raises(asg.ScriptError, match="cannot read my teams"):
        decide(run)
    assert head not in run.proxy.state


def test_bad_replies_record_an_error_after_three_tries(run):
    publish(run, {"sched.go": "x\n"})

    line, rec = decide(run, "no json", "{}", '{"assign": "yes"}')

    assert line == "ASSIGNER: ERROR (No usable answer from the model in 3 tries.)"
    assert rec["decision"] == "error" and run.proxy.review_requests == []


def test_a_model_failure_leaves_the_head_undecided(run):
    head = publish(run, {"sched.go": "x\n"})

    with pytest.raises(asg.ScriptError, match="model call failed"):
        decide(run, 500)
    assert head not in run.proxy.state


@pytest.mark.parametrize(
    ("error", "reason"),
    [
        (
            (422, {"message": "Review cannot be requested"}),
            "GitHub refused the review request: HTTP 422: Review cannot be requested",
        ),
        (
            (403, {"refused": "scope me-once does not allow this", "action": "pr.review.request"}),
            "api-proxy refused the review request: scope me-once does not allow this",
        ),
    ],
)
def test_a_refused_request_records_an_error(run, error, reason):
    run.proxy.request_error = error
    publish(run, body="@jgchn")

    line, rec = decide(run)

    assert line == f"ASSIGNER: ERROR ({reason})"
    assert (rec["decision"], rec["requested"]) == ("error", False)


@pytest.mark.parametrize(
    "error",
    [
        (409, {"message": "Conflict"}),
        (502, {"message": "Bad Gateway"}),
        (401, {"message": "Bad credentials"}),
        (403, {"refused": "o/r#7 is in manual posting mode: only a review goes up"}),
    ],
)
def test_a_request_that_may_work_later_leaves_the_head_undecided(run, error):
    run.proxy.request_error = error
    head = publish(run, body="@jgchn")

    with pytest.raises(asg.ScriptError, match="requesting my review failed"):
        decide(run)
    assert head not in run.proxy.state


def test_a_failed_read_exits_with_one_line(run):
    publish(run, body="@jgchn")
    del run.proxy.prs[7]

    out = run.subprocess("assigner.py")

    assert out.returncode == 1 and out.stdout == ""
    assert out.stderr.strip().splitlines() == ["pr-assigner: no decision: HTTP 404: Not Found"]


def test_manual_posting_mode_leaves_the_head_undecided(run):
    head = publish(run, body="@jgchn")
    run.posting = "manual"

    with pytest.raises(asg.ScriptError, match="manual posting mode"):
        decide(run)
    assert head not in run.proxy.state and run.proxy.review_requests == []


def test_a_pr_that_stopped_qualifying_is_not_requested(run):
    head = publish(run, body="@jgchn")
    run.proxy.heads = [head, head]
    reads = iter([False, True])
    real = run.proxy._pr

    def drafted_on_the_second_read(n):
        pr = real(n)
        return {**pr, "draft": next(reads)}

    run.proxy._pr = drafted_on_the_second_read

    assert decide(run)[0].startswith("ASSIGNER: NOT_CANDIDATE")
    assert run.proxy.review_requests == [] and head not in run.proxy.state


def test_the_script_runs_on_the_standard_library_alone(run):
    publish(run, body="cc @jgchn")

    out = run.subprocess("assigner.py")

    assert out.returncode == 0, out.stderr
    assert (
        out.stdout.strip().splitlines()[-1] == "ASSIGNER: ASSIGN (You were @-mentioned in the PR.)"
    )


def test_no_decision_exits_nonzero_with_the_reason(run):
    run.config({"repos": ["a/b"]})  # no owner

    out = run.subprocess("assigner.py")

    assert out.returncode == 1 and out.stdout == ""
    assert "needs owner and repos" in out.stderr


# --- parsing helpers ---------------------------------------------------------------------


def test_parse_reply_takes_the_last_line():
    assert asg.parse_reply('think\n```\n{"assign": true, "reason": " Owns it. "}\n```') == (
        asg.Verdict("assign", "llm", "Owns it.")
    )
    assert asg.parse_reply('{"assign": true}') is None
    assert asg.parse_reply('{"assign": 1, "reason": "x"}') is None
    assert asg.parse_reply("") is None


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


def test_marked_bodies_are_mine_and_end_in_a_marker():
    marker = "<!-- pr-reviewer run=4 call=2 sha=" + "b" * 40 + " -->"
    assert asg.is_agent_text(f"Looks good.\n\n{marker}\n", OWNER, OWNER)
    assert not asg.is_agent_text(f"Looks good.\n\n{marker}", "mallory", OWNER)
    assert not asg.is_agent_text(f"{marker}\nthen my own words", OWNER, OWNER)


def test_settings_default_as_the_engine_does():
    s = asg.load_settings(config())
    assert (s.owner, s.include_team_requests, s.max_diff_chars) == (OWNER, True, 20000)
    assert s.sensitive_paths == (".github/workflows/**", "Makefile", "go.mod", "Dockerfile")


def test_a_setting_of_the_wrong_type_is_an_error():
    with pytest.raises(asg.ScriptError, match="max_diff_chars must be a int"):
        asg.load_settings(config(assigner={"max_diff_chars": "lots"}))


def test_the_criteria_are_the_agent_files_body():
    criteria = asg.read_criteria(asg.Path(__file__).resolve().parents[2] / "config" / "agents")
    assert criteria.startswith("# When a PR needs my review\n")
