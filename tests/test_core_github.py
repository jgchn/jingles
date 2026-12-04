"""GitHub client tests (owner: core) over httpx.MockTransport."""

import json
from collections.abc import Callable
from datetime import UTC, datetime

import httpx
import pytest

from jingles.github import API_URL, GitHubAuthError, GitHubClient, GitHubError
from jingles.types import DraftComment, HeldRun, ReviewRequestEvent

REPO = "inference-sim/inference-sim"
Handler = Callable[[httpx.Request], httpx.Response]


def client(handler: Handler) -> tuple[GitHubClient, list[float]]:
    gh = GitHubClient(
        "tok", owner="jgchn", http=httpx.Client(transport=httpx.MockTransport(handler))
    )
    slept: list[float] = []
    gh._sleep = slept.append
    gh._clock = lambda: 1000.0
    return gh, slept


def user(login: str, kind: str = "User") -> dict:
    return {"login": login, "type": kind}


def pull(number: int = 7, **kw) -> dict:
    return {
        "number": number,
        "title": "Add routing",
        "body": None,
        "user": user("alice"),
        "html_url": f"https://github.com/{REPO}/pull/{number}",
        "created_at": "2026-12-01T10:00:00Z",
        "updated_at": "2026-12-02T10:00:00Z",
        "state": "open",
        "merged_at": None,
        "draft": False,
        "head": {"sha": "abc", "ref": "routing", "repo": {"full_name": REPO}},
        "base": {"ref": "main", "repo": {"default_branch": "main"}},
        "requested_reviewers": [user("jgchn")],
        "requested_teams": [{"slug": "core"}],
        "mergeable": None,
        "additions": 10,
        "deletions": 2,
        "changed_files": 1,
        **kw,
    }


def test_list_open_prs_follows_pagination_and_sends_auth() -> None:
    seen = []

    def handler(req: httpx.Request) -> httpx.Response:
        seen.append(req)
        if req.url.params.get("page") == "2":
            return httpx.Response(200, json=[pull(2, draft=True)])
        nxt = f'<{API_URL}/repos/{REPO}/pulls?state=open&per_page=100&page=2>; rel="next"'
        return httpx.Response(200, json=[pull(1)], headers={"Link": nxt})

    gh, _ = client(handler)
    items = gh.list_open_prs(REPO)
    assert [(i.number, i.is_draft) for i in items] == [(1, False), (2, True)]
    assert items[0].updated_at == datetime(2026, 12, 2, 10, tzinfo=UTC)
    assert seen[0].headers["authorization"] == "Bearer tok"
    assert seen[0].url.params["state"] == "open"


def test_etag_304_reuses_cached_body_and_pages() -> None:
    calls = []

    def handler(req: httpx.Request) -> httpx.Response:
        calls.append(req.headers.get("if-none-match"))
        if req.headers.get("if-none-match") == '"v1"':
            return httpx.Response(304)
        return httpx.Response(200, json=[pull(1)], headers={"ETag": '"v1"'})

    gh, _ = client(handler)
    first = gh.list_open_prs(REPO)
    assert gh.list_open_prs(REPO) == first
    assert calls == [None, '"v1"']


def _detail_handler(req: httpx.Request) -> httpx.Response:
    path = req.url.path
    base = f"/repos/{REPO}"
    marked = {
        "id": 11,
        "user": user("jgchn"),
        "body": "Summary\n<!-- pr-reviewer sha=abc -->",
        "state": "COMMENTED",
        "submitted_at": "2026-12-02T11:00:00Z",
    }
    routes = {
        f"{base}/pulls/7": pull(merged_at="2026-12-02T12:00:00Z", state="closed", mergeable=False),
        f"{base}/pulls/7/reviews": [
            marked,
            {"id": 12, "user": user("bob"), "body": "", "state": "PENDING", "submitted_at": None},
        ],
        f"{base}/issues/7/comments": [
            {
                "user": user("ci-bot", "Bot"),
                "body": "coverage",
                "created_at": "2026-12-02T09:00:00Z",
            }
        ],
        f"{base}/pulls/7/comments": [
            {
                "user": user("jgchn"),
                "body": "nit",
                "created_at": "2026-12-02T11:00:00Z",
                "pull_request_review_id": 11,
            },
            {
                "id": 31,
                "user": user("jgchn"),
                "body": "my own note",
                "created_at": "2026-12-02T11:30:00Z",
                "pull_request_review_id": 99,
                "in_reply_to_id": 30,
            },
        ],
        f"{base}/issues/7/timeline": [
            {"event": "committed"},
            {
                "event": "review_requested",
                "requested_team": {"slug": "core"},
                "created_at": "2026-12-01T12:00:00Z",
            },
            {
                "event": "review_requested",
                "requested_reviewer": user("jgchn"),
                "created_at": "2026-12-01T11:00:00Z",
            },
        ],
        f"{base}/commits/abc/check-runs": {
            "total_count": 1,
            "check_runs": [
                {"id": 1, "name": "test", "status": "completed", "conclusion": "failure"}
            ],
        },
        f"{base}/actions/runs": {"workflow_runs": []},
    }
    return httpx.Response(200, json=routes[path])


def test_get_pr_builds_full_snapshot() -> None:
    gh, _ = client(_detail_handler)
    snap = gh.get_pr(REPO, 7)
    assert snap.gh_state == "merged" and snap.body == "" and snap.mergeable == "CONFLICTING"
    assert snap.requested_reviewers == ("jgchn",)
    assert (snap.head_ref, snap.head_repo) == ("routing", REPO)
    assert snap.default_branch == "main"
    assert snap.requested_teams == ("inference-sim/core",)
    assert snap.review_requests == (
        ReviewRequestEvent("jgchn", False, datetime(2026, 12, 1, 11, tzinfo=UTC)),
        ReviewRequestEvent("inference-sim/core", True, datetime(2026, 12, 1, 12, tzinfo=UTC)),
    )
    summary = [(a.kind, a.author, a.is_agent, a.is_bot) for a in snap.activity]
    assert summary == [  # oldest first; the PENDING review is skipped
        ("comment", "ci-bot", False, True),
        ("review", "jgchn", True, False),
        ("review_comment", "jgchn", True, False),  # belongs to the marked review
        ("review_comment", "jgchn", False, False),
    ]
    assert (snap.activity[-1].id, snap.activity[-1].reply_to) == (31, 30)
    assert snap.checks_state == "failure"
    assert (snap.additions, snap.deletions, snap.changed_files) == (10, 2, 1)


@pytest.mark.parametrize(("value", "expected"), [(None, "UNKNOWN"), (True, "MERGEABLE")])
def test_mergeable_mapping(value, expected) -> None:
    def handler(req: httpx.Request) -> httpx.Response:
        if req.url.path.endswith("/pulls/7"):
            return httpx.Response(200, json=pull(mergeable=value))
        if req.url.path.endswith("/check-runs"):
            return httpx.Response(200, json={"check_runs": []})
        if req.url.path.endswith("/actions/runs"):
            return httpx.Response(200, json={"workflow_runs": []})
        return httpx.Response(200, json=[])

    gh, _ = client(handler)
    snap = gh.get_pr(REPO, 7)
    assert snap.mergeable == expected and snap.checks_state is None


def _checks_handler(check_runs: list[dict], runs: list[dict] | None) -> Handler:
    """get_pr with these check runs on head abc; runs None answers the Actions runs list
    with 403, as for a token without Actions read."""

    def handler(req: httpx.Request) -> httpx.Response:
        path = req.url.path
        if path.endswith("/pulls/7"):
            return httpx.Response(200, json=pull())
        if path.endswith("/commits/abc/check-runs"):
            return httpx.Response(200, json={"check_runs": check_runs})
        if path.endswith("/actions/runs"):
            if runs is None:
                return httpx.Response(403, json={"message": "Resource not accessible"})
            return httpx.Response(200, json={"workflow_runs": runs})
        return httpx.Response(200, json=[])

    return handler


def _check(id: int, name: str, conclusion: str, suite: int) -> dict:
    return {
        "id": id,
        "name": name,
        "status": "completed",
        "conclusion": conclusion,
        "check_suite": {"id": suite},
    }


def _workflow_run(id: int, workflow: int, suite: int) -> dict:
    return {"id": id, "workflow_id": workflow, "event": "pull_request", "check_suite_id": suite}


# inference-sim#2781: CI run 10 (suite 100) was canceled when CI run 20 (suite 200)
# started on the same head; run 20 failed `required` on attempt 1 and passed on attempt 2.
_STALE_CHECKS = [
    _check(1, "required", "failure", 100),
    _check(2, "oracle-sglang / oracle", "failure", 100),
    _check(3, "oracle-sglang / oracle-checks", "cancelled", 100),
    _check(4, "required", "failure", 200),
    _check(5, "oracle-sglang / oracle", "success", 200),
    _check(6, "oracle-sglang / oracle-checks", "success", 200),
    _check(7, "required", "success", 200),
]
_CI_RUNS = [_workflow_run(20, 1, 200), _workflow_run(10, 1, 100)]


def test_get_pr_reads_pull_request_runs_awaiting_approval() -> None:
    """Held runs are completed with conclusion action_required and have no check runs;
    only the head's pull_request runs count, not comment-triggered ones."""
    held = {**_workflow_run(30, 2, 300), "name": "CI", "path": ".github/workflows/ci.yml"}
    held["status"], held["conclusion"] = "completed", "action_required"
    comment = {**held, "id": 31, "workflow_id": 3, "event": "pull_request_review_comment"}
    gh, _ = client(_checks_handler([], [held, comment]))
    snap = gh.get_pr(REPO, 7)
    assert snap.held_runs == (HeldRun(30, "CI", ".github/workflows/ci.yml"),)
    assert snap.checks_state == "awaiting_approval"


def test_get_pr_without_actions_read_has_no_held_runs() -> None:
    gh, _ = client(_checks_handler([], None))
    assert gh.get_pr(REPO, 7).held_runs == ()


def test_approve_workflow_run_posts_to_the_run() -> None:
    seen = []

    def handler(req: httpx.Request) -> httpx.Response:
        seen.append((req.method, req.url.path))
        return httpx.Response(201)

    gh, _ = client(handler)
    gh.approve_workflow_run(REPO, 30)
    assert seen == [("POST", f"/repos/{REPO}/actions/runs/30/approve")]


def test_get_pr_ignores_superseded_runs_and_earlier_attempts() -> None:
    gh, _ = client(_checks_handler(_STALE_CHECKS, _CI_RUNS))
    snap = gh.get_pr(REPO, 7)
    assert snap.checks_state == "success"
    assert sorted(c.name for c in snap.checks) == [
        "oracle-sglang / oracle",
        "oracle-sglang / oracle-checks",
        "required",
    ]


def test_get_pr_keeps_same_named_checks_of_other_workflows() -> None:
    checks = [*_STALE_CHECKS, _check(8, "required", "failure", 300)]
    gh, _ = client(_checks_handler(checks, [*_CI_RUNS, _workflow_run(30, 2, 300)]))
    assert gh.get_pr(REPO, 7).checks_state == "failure"


def test_get_pr_without_actions_access_still_drops_earlier_attempts() -> None:
    checks = [_check(4, "required", "failure", 200), _check(7, "required", "success", 200)]
    gh, _ = client(_checks_handler(checks, None))
    assert gh.get_pr(REPO, 7).checks_state == "success"


def test_get_pr_diff_uses_diff_media_type() -> None:
    def handler(req: httpx.Request) -> httpx.Response:
        assert req.headers["accept"] == "application/vnd.github.diff"
        return httpx.Response(200, text="diff --git a/x b/x\n")

    gh, _ = client(handler)
    assert gh.get_pr_diff(REPO, 7).startswith("diff --git")


def test_list_issues_skips_prs_and_sends_since() -> None:
    def handler(req: httpx.Request) -> httpx.Response:
        assert req.url.params["since"] == "2026-12-01T08:00:00Z"
        assert req.url.params["state"] == "all"
        issue = {
            "number": 5,
            "title": "Crash",
            "body": None,
            "user": user("frank"),
            "html_url": "u",
            "state": "open",
            "created_at": "2026-12-01T09:00:00Z",
            "updated_at": "2026-12-01T09:00:00Z",
        }
        return httpx.Response(200, json=[issue, {**issue, "number": 6, "pull_request": {}}])

    gh, _ = client(handler)
    issues = gh.list_issues(REPO, datetime(2026, 12, 1, 8, tzinfo=UTC))
    assert [i.number for i in issues] == [5] and issues[0].body == ""


def test_get_user_teams() -> None:
    teams = [{"slug": "core", "organization": {"login": "inference-sim"}}]
    gh, _ = client(lambda req: httpx.Response(200, json=teams))
    assert gh.get_user_teams() == ["inference-sim/core"]


def test_post_review_sends_one_review() -> None:
    sent = []

    def handler(req: httpx.Request) -> httpx.Response:
        sent.append((req.method, req.url.path, json.loads(req.content)))
        review = {"id": 1, "user": user("jgchn"), "html_url": "https://github.com/r#review-1"}
        return httpx.Response(200, json=review)

    gh, _ = client(handler)
    review = gh.post_review(REPO, 7, "abc", "body", [DraftComment("a.py", "fix", line=3)])
    assert (review.id, review.html_url) == (1, "https://github.com/r#review-1")
    gh.post_review(REPO, 7, "abc", "ok", [], "APPROVE")
    assert sent == [
        (
            "POST",
            f"/repos/{REPO}/pulls/7/reviews",
            {
                "commit_id": "abc",
                "body": "body",
                "event": "COMMENT",
                "comments": [{"path": "a.py", "body": "fix", "line": 3}],
            },
        ),
        (
            "POST",
            f"/repos/{REPO}/pulls/7/reviews",
            {"commit_id": "abc", "body": "ok", "event": "APPROVE", "comments": []},
        ),
    ]


def test_dismiss_review_and_reactions_use_rest() -> None:
    sent = []

    def handler(req: httpx.Request) -> httpx.Response:
        sent.append((req.method, req.url.path, json.loads(req.content)))
        return httpx.Response(200, json={})  # 200: the reaction was there already

    gh, _ = client(handler)
    gh.dismiss_review(REPO, 7, 9, "stale")
    gh.add_reaction(REPO, "review_comment", 11, "+1")
    gh.add_reaction(REPO, "comment", 12, "eyes")
    assert sent == [
        (
            "PUT",
            f"/repos/{REPO}/pulls/7/reviews/9/dismissals",
            {"message": "stale", "event": "DISMISS"},
        ),
        ("POST", f"/repos/{REPO}/pulls/comments/11/reactions", {"content": "+1"}),
        ("POST", f"/repos/{REPO}/issues/comments/12/reactions", {"content": "eyes"}),
    ]


def _thread(id: str, resolved: bool, comment_id: int, author: str = "jgchn") -> dict:
    review = {"author": {"login": author}, "body": "b"}
    first = {"databaseId": comment_id, "body": f"c{comment_id}", "pullRequestReview": review}
    return {"id": id, "isResolved": resolved, "path": "a.go", "comments": {"nodes": [first]}}


def test_review_threads_pages_through_graphql_and_resolves() -> None:
    pages = [
        {"pageInfo": {"hasNextPage": True, "endCursor": "c1"}, "nodes": [_thread("T1", False, 1)]},
        {
            "pageInfo": {"hasNextPage": False, "endCursor": None},
            "nodes": [
                _thread("T2", True, 2, "bob"),
                {"id": "T3", "isResolved": False, "comments": {"nodes": []}},
            ],
        },
    ]
    sent = []

    def handler(req: httpx.Request) -> httpx.Response:
        assert req.url.path == "/graphql" and req.method == "POST"
        body = json.loads(req.content)
        sent.append(body["variables"])
        if "resolveReviewThread" in body["query"]:
            return httpx.Response(200, json={"data": {"resolveReviewThread": {}}})
        page = pages[len(sent) - 1]
        return httpx.Response(
            200, json={"data": {"repository": {"pullRequest": {"reviewThreads": page}}}}
        )

    gh, _ = client(handler)
    threads = gh.review_threads(REPO, 7)
    assert [(t.id, t.is_resolved, t.comment_id, t.review_author, t.body) for t in threads] == [
        ("T1", False, 1, "jgchn", "c1"),
        ("T2", True, 2, "bob", "c2"),
    ]
    assert [v["cursor"] for v in sent] == [None, "c1"]
    assert sent[0]["owner"] == REPO.split("/")[0] and sent[0]["number"] == 7
    gh.resolve_review_thread("T1")
    assert sent[-1] == {"id": "T1"}


def test_graphql_errors_raise() -> None:
    errors = {"errors": [{"message": "Resource not accessible by integration"}]}
    gh, _ = client(lambda req: httpx.Response(200, json=errors))
    with pytest.raises(GitHubError, match="not accessible"):
        gh.resolve_review_thread("T1")


MARKER = "<!-- pr-reviewer sha=abc draft=7 -->"


@pytest.mark.parametrize(
    ("body", "author", "found"),
    [
        (f"Looks good.\n\n{MARKER}", "jgchn", True),
        (f"Looks good.\n\n{MARKER}\n", "jgchn", True),
        (MARKER, "jgchn", True),
        (f"Looks good.\n\n{MARKER}", "mallory", False),  # not mine
        (f"{MARKER}\nmore text after it", "jgchn", False),  # not the final line
        (f"Quoting: {MARKER}", "jgchn", False),  # not a line of its own
        (f"x\n{MARKER} trailing", "jgchn", False),
        ("Looks good.", "jgchn", False),
    ],
)
def test_find_review_matches_only_a_final_marker_line(body: str, author: str, found) -> None:
    review = {
        "id": 9,
        "body": body,
        "user": user(author),
        "html_url": "https://github.com/r#review-9",
    }
    gh, _ = client(lambda req: httpx.Response(200, json=[review]))
    assert (gh.find_review(REPO, 7, MARKER) is not None) == found


def test_post_review_rejection_raises_without_retry() -> None:
    calls = []

    def handler(req: httpx.Request) -> httpx.Response:
        calls.append(req)
        return httpx.Response(502 if len(calls) == 1 else 422)

    gh, _ = client(handler)
    with pytest.raises(GitHubError) as e:
        gh.post_review(REPO, 7, "abc", "b", [])
    assert e.value.status == 502 and len(calls) == 1


@pytest.mark.parametrize(
    ("status", "error"), [(401, GitHubAuthError), (403, GitHubAuthError), (404, GitHubError)]
)
def test_error_mapping(status, error) -> None:
    gh, slept = client(lambda req: httpx.Response(status, text="nope"))
    with pytest.raises(error) as e:
        gh.list_open_prs(REPO)
    assert e.value.status == status and slept == []
    if status == 404:
        assert not isinstance(e.value, GitHubAuthError)


@pytest.mark.parametrize(
    ("headers", "status", "wait"),
    [
        ({"x-ratelimit-remaining": "0", "x-ratelimit-reset": "1030"}, 403, 31.0),
        ({"retry-after": "5"}, 403, 5.0),  # secondary rate limit
        ({}, 429, 60.0),
    ],
)
def test_rate_limit_backs_off_then_retries(headers, status, wait) -> None:
    responses = [httpx.Response(status, headers=headers), httpx.Response(200, json=[])]
    gh, slept = client(lambda req: responses.pop(0))
    assert gh.list_open_prs(REPO) == []
    assert slept == [wait]


def test_rate_limit_too_long_raises_not_auth() -> None:
    headers = {"x-ratelimit-remaining": "0", "x-ratelimit-reset": "99999"}
    gh, slept = client(lambda req: httpx.Response(403, headers=headers))
    with pytest.raises(GitHubError) as e:
        gh.list_open_prs(REPO)
    assert not isinstance(e.value, GitHubAuthError) and slept == []


def test_server_errors_and_transport_errors_are_retried_for_get() -> None:
    attempts = []

    def handler(req: httpx.Request) -> httpx.Response:
        attempts.append(req)
        if len(attempts) == 1:
            raise httpx.ConnectError("boom")
        if len(attempts) == 2:
            return httpx.Response(503)
        return httpx.Response(200, json=[])

    gh, slept = client(handler)
    assert gh.list_open_prs(REPO) == []
    assert slept == [1, 2]


def test_persistent_server_error_raises() -> None:
    gh, _ = client(lambda req: httpx.Response(500))
    with pytest.raises(GitHubError) as e:
        gh.list_open_prs(REPO)
    assert e.value.status == 500


# --- pending reviews and the control issue -----------------------------------------


def _review(id: int, state: str, login: str = "jgchn", body: str = "b") -> dict:
    url = f"https://github.com/{REPO}/pull/7#pullrequestreview-{id}"
    return {"id": id, "user": user(login), "state": state, "body": body, "html_url": url}


def test_create_pending_review_sends_no_event() -> None:
    sent = []

    def handler(req: httpx.Request) -> httpx.Response:
        sent.append((req.method, req.url.path, json.loads(req.content)))
        return httpx.Response(200, json=_review(5, "PENDING", body="body"))

    gh, _ = client(handler)
    review = gh.create_pending_review(REPO, 7, "abc", "body", [DraftComment("a.py", "x", line=3)])
    assert (review.id, review.state, review.author) == (5, "PENDING", "jgchn")
    [(method, path, payload)] = sent
    assert (method, path) == ("POST", f"/repos/{REPO}/pulls/7/reviews")
    assert payload == {
        "commit_id": "abc",
        "body": "body",
        "comments": [{"path": "a.py", "body": "x", "line": 3}],
    }


def test_my_pending_review_is_mine_and_pending() -> None:
    reviews = [_review(1, "COMMENTED"), _review(2, "PENDING", "mallory"), _review(3, "PENDING")]
    gh, _ = client(lambda req: httpx.Response(200, json=reviews))
    assert gh.my_pending_review(REPO, 7).id == 3
    gh, _ = client(lambda req: httpx.Response(200, json=reviews[:2]))
    assert gh.my_pending_review(REPO, 7) is None


def test_get_review_and_a_deleted_one() -> None:
    def handler(req: httpx.Request) -> httpx.Response:
        if req.url.path.endswith("/reviews/9"):
            return httpx.Response(200, json=_review(9, "APPROVED"))
        return httpx.Response(404, json={"message": "Not Found"})

    gh, _ = client(handler)
    assert gh.get_review(REPO, 7, 9).state == "APPROVED"
    assert gh.get_review(REPO, 7, 10) is None


@pytest.mark.parametrize(("status", "raises"), [(200, False), (404, False), (422, True)])
def test_delete_pending_review(status: int, raises: bool) -> None:
    seen = []

    def handler(req: httpx.Request) -> httpx.Response:
        seen.append((req.method, req.url.path))
        return httpx.Response(status, json={})

    gh, _ = client(handler)
    if raises:  # a submitted review can't be deleted
        with pytest.raises(GitHubError):
            gh.delete_pending_review(REPO, 7, 9)
    else:
        gh.delete_pending_review(REPO, 7, 9)
    assert seen == [("DELETE", f"/repos/{REPO}/pulls/7/reviews/9")]


def test_list_review_comments_falls_back_to_original_line() -> None:
    comments = [
        {"path": "a.py", "body": "x", "line": 3, "side": "RIGHT", "position": 2},
        {"path": "b.py", "body": "y", "line": None, "original_line": 8, "position": None},
    ]
    gh, _ = client(lambda req: httpx.Response(200, json=comments))
    got = gh.list_review_comments(REPO, 7, 9)
    assert [(c.path, c.line, c.position) for c in got] == [("a.py", 3, 2), ("b.py", 8, None)]


def test_anonymous_client_sends_no_token_and_fails_fast_on_rate_limit() -> None:
    headers = []

    def handler(req: httpx.Request) -> httpx.Response:
        headers.append(req.headers)
        if len(headers) > 1:
            return httpx.Response(403, headers={"x-ratelimit-remaining": "0"})
        body = [{"id": 11, "user": user("jgchn"), "body": "/pause", "html_url": "u"}]
        return httpx.Response(200, json=body)

    http = httpx.Client(transport=httpx.MockTransport(handler))
    gh = GitHubClient(None, owner="jgchn", http=http, max_wait_s=0)
    gh._sleep = lambda s: pytest.fail("must not wait")
    [c] = gh.list_issue_comments("jgchn/jingles", 1)
    assert (c.id, c.author, c.body) == (11, "jgchn", "/pause")
    assert "authorization" not in headers[0]
    with pytest.raises(GitHubError):
        gh.list_issue_comments("jgchn/jingles", 2)


# --- fixer writes and CI (v2) ----------------------------------------------------------


def test_reply_and_pr_comment() -> None:
    sent = []

    def handler(req: httpx.Request) -> httpx.Response:
        sent.append((req.method, req.url.path, json.loads(req.content)))
        return httpx.Response(201, json={"html_url": f"https://x/{len(sent)}"})

    gh, _ = client(handler)
    assert gh.reply_to_review_comment(REPO, 7, 99, "Fixed.") == "https://x/1"
    assert gh.post_issue_comment(REPO, 7, "Done.") == "https://x/2"
    assert sent == [
        ("POST", f"/repos/{REPO}/pulls/7/comments/99/replies", {"body": "Fixed."}),
        ("POST", f"/repos/{REPO}/issues/7/comments", {"body": "Done."}),
    ]


def _actions(req: httpx.Request, seen: list) -> httpx.Response | None:
    """Runs on the head: CI failed on its first attempt, Lint succeeded, E2E failed on
    its second attempt, and Slow is still going, with a job that failed already. Run 0,
    the CI run that run 1 superseded, failed too."""
    seen.append((req.method, req.url.path, req.headers.get("authorization")))
    path = req.url.path
    if path == f"/repos/{REPO}/actions/runs":
        assert req.url.params["head_sha"] == "abc"
        runs = [
            {
                "id": i,
                "name": name,
                "workflow_id": workflow,
                "event": "pull_request",
                "check_suite_id": 100 + i,
                "status": status,
                "conclusion": conclusion,
                "run_attempt": n,
            }
            for i, name, workflow, status, conclusion, n in [
                (1, "CI", 1, "completed", "failure", 1),
                (0, "CI", 1, "completed", "failure", 1),
                (2, "Lint", 2, "completed", "success", 1),
                (3, "E2E", 3, "completed", "failure", 2),
                (4, "Slow", 4, "in_progress", None, 1),
            ]
        ]
        return httpx.Response(200, json={"workflow_runs": runs})
    return None


def test_failed_job_logs_follow_the_redirect_without_the_token() -> None:
    seen: list = []

    def handler(req: httpx.Request) -> httpx.Response:
        if resp := _actions(req, seen):
            return resp
        if req.url.path.endswith("/jobs"):
            jobs = [
                {"id": 10, "name": "test", "conclusion": "failure"},
                {"id": 11, "name": "build", "conclusion": "success"},
            ]
            return httpx.Response(200, json={"jobs": jobs})
        if req.url.path.endswith("/logs"):
            return httpx.Response(302, headers={"location": "https://blob.example/log?sig=s"})
        assert req.url.host == "blob.example"
        return httpx.Response(200, content=b"x" * 70_000 + b"FAIL TestRoute\n")

    gh, _ = client(handler)
    logs = gh.failed_job_logs(REPO, "abc")
    assert set(logs) == {"CI / test", "E2E / test", "Slow / test"}
    assert logs["CI / test"].endswith("FAIL TestRoute\n") and len(logs["CI / test"]) == 64 * 1024
    assert ("GET", "/log", None) in seen  # the signed URL never gets the token
    assert not [p for _, p, _ in seen if p.startswith(f"/repos/{REPO}/actions/runs/0/")]


def test_rerun_failed_jobs_only_once_per_run() -> None:
    seen: list = []

    def handler(req: httpx.Request) -> httpx.Response:
        return _actions(req, seen) or httpx.Response(201)

    gh, _ = client(handler)
    assert gh.rerun_failed_jobs(REPO, "abc") == 1
    posts = [p for m, p, _ in seen if m == "POST"]
    assert posts == [f"/repos/{REPO}/actions/runs/1/rerun-failed-jobs"]


def test_request_review_posts_the_login() -> None:
    sent = []

    def handler(req: httpx.Request) -> httpx.Response:
        sent.append((req.method, req.url.path, json.loads(req.content)))
        return httpx.Response(201, json={})

    gh, _ = client(handler)
    gh.request_review(REPO, 7, "jgchn")
    assert sent == [
        ("POST", f"/repos/{REPO}/pulls/7/requested_reviewers", {"reviewers": ["jgchn"]})
    ]


def test_request_review_raises_when_github_refuses() -> None:
    gh, _ = client(lambda req: httpx.Response(422, json={"message": "Review cannot be requested"}))
    with pytest.raises(GitHubError) as e:
        gh.request_review(REPO, 7, "jgchn")
    assert e.value.status == 422


@pytest.mark.parametrize(
    "response, login",
    [
        (httpx.Response(200, json={"author": {"login": "alice"}}), "alice"),
        (httpx.Response(200, json={"author": None}), ""),  # no linked account
        (httpx.Response(422, json={"message": "No commit found"}), None),
        (httpx.Response(404, json={"message": "Not Found"}), None),
    ],
)
def test_commit_login(response: httpx.Response, login: str | None) -> None:
    gh, _ = client(lambda req: response)
    assert gh.commit_login(REPO, "abc") == login


def test_get_discussion_collects_pr_participants() -> None:
    base = f"/repos/{REPO}"
    routes = {
        f"{base}/issues/5": {
            "user": user("frank"),
            "assignees": [user("jgchn")],
            "pull_request": {},
        },
        f"{base}/issues/5/comments": [{"user": user("carol")}],
        f"{base}/pulls/5/reviews": [{"user": user("bob")}],
        f"{base}/pulls/5/comments": [{"user": None}],
    }
    gh, _ = client(lambda req: httpx.Response(200, json=routes[req.url.path]))
    d = gh.get_discussion(REPO, 5)
    assert (d.is_pr, d.author, d.assignees) == (True, "frank", ("jgchn",))
    assert d.participants == ("bob", "carol", "ghost")


def test_get_discussion_of_an_issue_skips_review_endpoints() -> None:
    paths = []

    def handler(req: httpx.Request) -> httpx.Response:
        paths.append(req.url.path)
        body = [] if req.url.path.endswith("comments") else {"user": user("frank")}
        return httpx.Response(200, json=body)

    gh, _ = client(handler)
    assert not gh.get_discussion(REPO, 5).is_pr
    assert paths == [f"/repos/{REPO}/issues/5", f"/repos/{REPO}/issues/5/comments"]


def test_cross_references_read_the_timeline() -> None:
    timeline = [
        {"event": "committed"},
        {
            "event": "cross-referenced",
            "source": {"issue": {"number": 3, "repository": {"full_name": "o/r"}}},
        },
        {"event": "cross-referenced", "source": {"issue": {"number": 4}}},
    ]
    gh, _ = client(lambda req: httpx.Response(200, json=timeline))
    assert gh.cross_references(REPO, 7) == [("o/r", 3), (REPO, 4)]


def test_reviewed_prs_searches_reviewed_by() -> None:
    seen = []

    def handler(req: httpx.Request) -> httpx.Response:
        seen.append(req.url.params["q"])
        return httpx.Response(200, json={"items": [{"number": 2}, {"number": 9}]})

    gh, _ = client(handler)
    assert gh.reviewed_prs(REPO, "jgchn") == {2, 9}
    assert seen == [f"repo:{REPO} is:pr reviewed-by:jgchn"]
