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


def test_hand_off_can_be_turned_off(run):
    publish(run)
    run.config(config(issues={"hand_off": False}))

    assert hof.run(run.environ()) == "HANDOFF: NOT_CANDIDATE (issues.hand_off is off.)"


def test_the_script_runs_on_the_standard_library_alone(run):
    publish(run)

    out = run.subprocess("handoff.py")

    assert out.returncode == 0, out.stderr
    assert out.stdout.strip().splitlines()[-1].startswith("HANDOFF: READY_FOR_REVIEW")
