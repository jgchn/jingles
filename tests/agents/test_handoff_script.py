"""config/agents/handoff.py (pr-handoff): the cases of tests/test_handoff.py, against fake
api-proxy and a real git repo as the mirror."""

import pytest
from script_fakes import ALICE, OWNER, REPO, Run, config, load_script, pr_json

hof = load_script("handoff.py")

NOTES = "\n".join(f"line {i}" for i in range(1, 11)) + "\n"
MARKER = "\n\n<!-- issue-implementer run=3 call=2 -->"


@pytest.fixture
def run(tmp_path):
    r = Run(tmp_path, "pr-handoff")
    r.mirror.commit({".github/CODEOWNERS": "*.txt @carol @inference-sim/sim\n"}, "Owners")
    base = r.mirror.commit({"notes.txt": NOTES}, "Add notes", ALICE)
    r.proxy.commit_logins[base] = "alice"
    r.proxy.issues[4] = {"number": 4, "user": {"login": "frank"}}
    r.snapshot = {"ci": {"state": "success"}}
    yield r
    r.close()


def publish(run, head=None, **fields) -> str:
    """My draft from jingles/issue-4, changing alice's lines, as the implementer opens it."""
    sha = run.mirror.pull(7, {"notes.txt": NOTES.replace("line 3", "LINE 3")})
    mine = {"user": {"login": OWNER, "type": "User"}, "draft": True, "body": "Fixes #4" + MARKER}
    pr = pr_json(7, sha, **{"node_id": "PR_7", "mergeable": True, **mine, **fields})
    pr["head"] = {"sha": sha, "ref": "jingles/issue-4", "repo": {"full_name": REPO}, **(head or {})}
    run.proxy.prs[7] = pr
    run.head_sha = sha
    return sha


def test_a_ready_draft_is_marked_ready_and_people_are_requested(run):
    head = publish(run)

    line = hof.run(run.environ())

    assert line == (
        "HANDOFF: READY_FOR_REVIEW (Marked the draft PR ready for review and requested "
        "@carol, @alice.)"
    )
    assert run.proxy.marked_ready == [{"id": "PR_7"}]
    # CODEOWNERS users first (never a team), then line authors; issues.reviewers caps it.
    assert [r["reviewers"] for r in run.proxy.review_requests] == [["carol"], ["alice"]]
    assert run.proxy.state[head]["candidates"] == ["carol", "alice", "frank"]


def test_someone_github_refuses_is_skipped_and_the_issue_author_fills_in(run):
    publish(run)
    run.proxy.request_errors["carol"] = (
        422,
        {"message": "Reviews may only be requested from collaborators"},
    )

    hof.run(run.environ())

    assert [r["reviewers"] for r in run.proxy.review_requests] == [["alice"], ["frank"]]


def test_reviewers_comes_from_config(run):
    publish(run)
    run.config(config(issues={"reviewers": 1}))

    hof.run(run.environ())

    assert [r["reviewers"] for r in run.proxy.review_requests] == [["carol"]]


@pytest.mark.parametrize(
    ("fields", "reason"),
    [
        ({"draft": False}, "It is not an open draft."),
        ({"user": {"login": "alice"}}, "It is not my PR."),
        ({"body": "Fixes #4"}, "The implementer did not open it."),
        ({"head": {"ref": "fix-it"}}, "It is not from the implementer's branch."),
    ],
)
def test_only_the_implementers_draft_is_handed_off(run, fields, reason):
    publish(run, **fields)

    assert hof.run(run.environ()) == f"HANDOFF: NOT_CANDIDATE ({reason})"
    assert run.proxy.wrote() == []


def test_it_waits_for_green_ci_and_no_conflict(run):
    publish(run, mergeable=None)
    with pytest.raises(hof.ScriptError, match="try later"):
        hof.run(run.environ())
    run.proxy.prs[7]["mergeable"] = True
    run.snapshot = {"ci": {"state": "pending"}}
    with pytest.raises(hof.ScriptError, match="CI is pending"):
        hof.run(run.environ())
    assert run.proxy.wrote() == []


def test_a_head_is_handed_off_once(run):
    publish(run)
    first = hof.run(run.environ())

    assert hof.run(run.environ()) == first and len(run.proxy.marked_ready) == 1


def test_a_moved_head_is_left_alone(run):
    publish(run)
    run.head_sha = "f" * 40

    assert (
        hof.run(run.environ()) == "HANDOFF: NOT_CANDIDATE (The head moved since the READY review.)"
    )


@pytest.mark.parametrize(
    "reply",
    [
        {"data": None, "errors": [{"message": "Pull request is not a draft"}]},
        {"data": {"markPullRequestReadyForReview": {"pullRequest": {"isDraft": True}}}},
    ],
)
def test_a_draft_github_did_not_mark_ready_is_not_handed_off(run, reply):
    head = publish(run)
    run.proxy.ready_reply = reply

    with pytest.raises(hof.ScriptError, match="marking it ready for review failed"):
        hof.run(run.environ())
    assert head not in run.proxy.state and run.proxy.review_requests == []


def test_a_rerun_after_marking_it_ready_requests_the_reviewers(run, monkeypatch):
    head = publish(run)
    post = hof.asg.Proxy.post

    def cut_short(self, path, body):
        raise hof.ScriptError("api-proxy POST: connection reset")

    monkeypatch.setattr(hof.asg.Proxy, "post", cut_short)
    with pytest.raises(hof.ScriptError, match="connection reset"):
        hof.run(run.environ())
    assert run.proxy.state[head]["marked_ready"] is True
    monkeypatch.setattr(hof.asg.Proxy, "post", post)

    line = hof.run(run.environ())  # the PR is no draft any more

    assert line.startswith("HANDOFF: READY_FOR_REVIEW (") and len(run.proxy.marked_ready) == 1
    assert [r["reviewers"] for r in run.proxy.review_requests] == [["carol"], ["alice"]]


def test_a_failed_read_exits_with_one_line(run):
    publish(run)
    del run.proxy.prs[7]

    out = run.subprocess("handoff.py")

    assert out.returncode == 1 and out.stdout == ""
    assert out.stderr.strip().splitlines() == ["pr-handoff: no hand-off yet: HTTP 404: Not Found"]


def test_hand_off_can_be_turned_off(run):
    publish(run)
    run.config(config(issues={"hand_off": False}))

    assert hof.run(run.environ()) == "HANDOFF: NOT_CANDIDATE (issues.hand_off is off.)"


def test_the_script_runs_on_the_standard_library_alone(run):
    publish(run)

    out = run.subprocess("handoff.py")

    assert out.returncode == 0, out.stderr
    assert out.stdout.strip().splitlines()[-1].startswith("HANDOFF: READY_FOR_REVIEW")
