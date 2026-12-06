"""config/agents/branch_cleanup.py (pr-branch-cleanup), against a fake api-proxy."""

from dataclasses import dataclass, field
from typing import Any
from urllib.parse import parse_qs, urlsplit

import pytest
from script_fakes import CONNECTION, OWNER, REPO, FakeProxy, Run, load_script, pr_json

bc = load_script("branch_cleanup.py")

BRANCH = "jingles/issue-4"
HEAD = "a" * 40


@dataclass
class BranchProxy(FakeProxy):
    """FakeProxy plus the repo, its branches, the open PR list, and branch deletes."""

    branches: dict[str, str] = field(default_factory=dict)  # name -> tip sha
    open_prs: list[dict[str, Any]] = field(default_factory=list)
    deleted: list[str] = field(default_factory=list)
    delete_error: tuple[int, dict[str, Any]] | None = None

    def handle(self, method: str, url: str, body: Any) -> tuple[int, Any, dict[str, str]]:
        path = url.split("?", 1)[0]
        gh = path.removeprefix(f"/{CONNECTION}")
        if method == "GET" and gh == f"/repos/{REPO}":
            self.calls.append(f"{method} {path}")
            return 200, {"default_branch": "main"}, {}
        if method == "GET" and gh == f"/repos/{REPO}/pulls":
            self.calls.append(f"{method} {path}")
            query = {k: v[0] for k, v in parse_qs(urlsplit(url).query).items()}
            return self._page(path, query, self.open_prs)
        if (name := gh.removeprefix(f"/repos/{REPO}/git/ref/heads/")) != gh and method == "GET":
            self.calls.append(f"{method} {path}")
            sha = self.branches.get(name)
            return (
                (200, {"object": {"sha": sha}}, {}) if sha else (404, {"message": "Not Found"}, {})
            )
        if (name := gh.removeprefix(f"/repos/{REPO}/git/refs/heads/")) != gh and method == "DELETE":
            self.calls.append(f"{method} {path}")
            if self.delete_error:
                return self.delete_error[0], self.delete_error[1], {}
            self.deleted.append(name)
            self.branches.pop(name, None)
            return 204, None, {}
        return super().handle(method, url, body)


@pytest.fixture
def run(tmp_path):
    r = Run(tmp_path, "pr-branch-cleanup", proxy=BranchProxy())
    r.proxy.branches[BRANCH] = HEAD
    r.proxy.prs[7] = merged()
    yield r
    r.close()


def merged(**fields: Any) -> dict[str, Any]:
    """My merged PR #7 from jingles/issue-4 in the repo itself."""
    pr = pr_json(7, HEAD, state="closed", merged_at="2026-12-05T00:00:00Z",
                 user={"login": OWNER, "type": "User"})  # fmt: skip
    pr["head"] = {"sha": HEAD, "ref": BRANCH, "repo": {"full_name": REPO}}
    for k, v in fields.items():
        pr[k] = {**pr[k], **v} if isinstance(v, dict) and isinstance(pr.get(k), dict) else v
    return pr


def other(number: int, head: str, base: str) -> dict[str, Any]:
    return {
        "number": number,
        "head": {"ref": head, "repo": {"full_name": REPO}},
        "base": {"ref": base},
    }


def test_a_merged_prs_branch_is_deleted(run):
    run.proxy.open_prs = [other(8, "fix", "main"), other(9, "docs", "main"), other(10, "x", "main")]

    assert bc.run(run.environ()) == f"CLEANUP: DELETED ({BRANCH})"
    assert run.proxy.deleted == [BRANCH]


def test_someone_elses_prs_branch_is_deleted_too(run):
    run.proxy.prs[7] = merged(user={"login": "alice", "type": "User"})

    assert bc.run(run.environ()) == f"CLEANUP: DELETED ({BRANCH})"


def test_a_closed_unmerged_prs_branch_is_deleted_too(run):
    run.proxy.prs[7] = merged(merged_at=None)

    assert bc.run(run.environ()) == f"CLEANUP: DELETED ({BRANCH})"


def test_a_branch_already_gone(run):
    run.proxy.branches.clear()

    assert bc.run(run.environ()) == f"CLEANUP: GONE ({BRANCH} was already deleted.)"
    assert run.proxy.deleted == []


@pytest.mark.parametrize(
    ("setup", "reason"),
    [
        (lambda r: r.proxy.prs.update({7: merged(state="open")}), "The PR is open again."),
        (
            lambda r: r.proxy.prs.update({7: merged(head={"repo": {"full_name": "alice/fork"}})}),
            "Its branch is not in the repo (a fork, or deleted with it).",
        ),
        (
            lambda r: r.proxy.prs.update({7: merged(head={"ref": "main"})}),
            "main is the default branch.",
        ),
        (
            lambda r: r.proxy.branches.update({BRANCH: "b" * 40}),
            f"{BRANCH} has commits pushed after the PR closed.",
        ),
        (
            lambda r: r.proxy.open_prs.append(other(8, "fix", BRANCH)),
            f"{BRANCH} is used by open PR #8.",
        ),
        (
            lambda r: r.proxy.open_prs.append(other(9, BRANCH, "main")),
            f"{BRANCH} is used by open PR #9.",
        ),
        (
            lambda r: r.proxy.prs.update({7: merged(head={"ref": "a+b"})}),
            "api-proxy can't name the branch 'a+b' in a path.",
        ),
    ],
)
def test_a_branch_something_still_needs_is_kept(run, setup, reason):
    setup(run)

    assert bc.run(run.environ()) == f"CLEANUP: KEPT ({reason})"
    assert run.proxy.deleted == []


def test_a_branch_of_the_same_name_in_a_fork_does_not_keep_it(run):
    fork = other(8, BRANCH, "main")
    fork["head"]["repo"] = {"full_name": "alice/fork"}
    run.proxy.open_prs = [fork]

    assert bc.run(run.environ()) == f"CLEANUP: DELETED ({BRANCH})"


def test_a_protected_branch_is_kept(run):
    run.proxy.delete_error = (422, {"message": "Cannot delete this protected branch"})

    line = bc.run(run.environ())

    assert line.startswith(f"CLEANUP: KEPT (GitHub would not delete {BRANCH}: HTTP 422")


def test_a_refused_delete_is_kept(run):
    run.proxy.delete_error = (403, {"refused": "scope closed-head: not allowed"})

    assert bc.run(run.environ()) == (
        "CLEANUP: KEPT (api-proxy refused the delete: scope closed-head: not allowed)"
    )


def test_a_failed_read_exits_1_to_try_again(run):
    run.proxy.prs.clear()  # GET /pulls/7 answers 404

    done = run.subprocess("branch_cleanup.py")

    assert done.returncode == 1, done.stderr
    assert "no cleanup yet" in done.stderr


def test_the_script_runs_as_the_pod_starts_it(run):
    done = run.subprocess("branch_cleanup.py")

    assert done.returncode == 0, done.stderr
    assert done.stdout.strip().splitlines()[-1] == f"CLEANUP: DELETED ({BRANCH})"
