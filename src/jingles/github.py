"""GitHub REST client (owner: core). Implements types.GitHubAPI.

Every GET is conditional: the client caches (ETag, parsed body) per URL and sends
If-None-Match, so unchanged resources come back 304 and don't count against the rate
limit (DESIGN.md 3.1). Pagination follows Link headers. All datetimes returned are UTC.
"""

import time
from collections.abc import Callable, Iterator, Sequence
from dataclasses import dataclass, replace
from datetime import UTC, datetime
from typing import Any, Literal

import httpx

from jingles.types import (
    CheckRun,
    Discussion,
    DraftComment,
    HeldRun,
    IssueComment,
    IssueDetail,
    IssueEvent,
    IssueListItem,
    IssueSnapshot,
    IssueThreadComment,
    Mergeable,
    PRActivity,
    PRListItem,
    PRSnapshot,
    ReactionContent,
    Review,
    ReviewEvent,
    ReviewRequestEvent,
    ReviewThread,
    is_agent_comment,
)

API_URL = "https://api.github.com"
_JSON = "application/vnd.github+json"
_DIFF = "application/vnd.github.diff"
_MAX_ATTEMPTS = 4
_MAX_WAIT_S = 900.0  # longer rate-limit waits fail the call; the next poll retries
LOG_TAIL_BYTES = 64 * 1024  # per failed CI job: the end of a log is where the error is
_FAILED = frozenset({"failure", "timed_out"})
_THREADS_QUERY = """
query($owner: String!, $name: String!, $number: Int!, $cursor: String) {
  repository(owner: $owner, name: $name) {
    pullRequest(number: $number) {
      reviewThreads(first: 100, after: $cursor) {
        pageInfo { hasNextPage endCursor }
        nodes {
          id isResolved path
          comments(first: 1) {
            nodes { databaseId body pullRequestReview { author { login } body } }
          }
        }
      }
    }
  }
}
"""
_RESOLVE_MUTATION = """
mutation($id: ID!) { resolveReviewThread(input: {threadId: $id}) { thread { id } } }
"""


_MARK_READY = """
mutation($id: ID!) {
  markPullRequestReadyForReview(input: {pullRequestId: $id}) { clientMutationId }
}
"""


class GitHubError(Exception):
    """Any non-2xx/304 response or transport failure."""

    def __init__(self, message: str, status: int | None = None) -> None:
        super().__init__(message)
        self.status = status


class GitHubAuthError(GitHubError):
    """401, or 403 that is not a rate limit: the token is bad or lacks scopes."""


@dataclass(frozen=True)
class _Cached:
    etag: str
    body: Any
    next_url: str | None


class GitHubClient:
    def __init__(
        self,
        token: str | None,
        *,
        owner: str,
        base_url: str = API_URL,
        http: httpx.Client | None = None,
        max_wait_s: float = _MAX_WAIT_S,
    ):
        """owner is the login the agents post as (Config.owner): only its marked comments
        count as agent activity. token=None makes an anonymous client (public data only,
        no Authorization header). Rate-limit waits longer than max_wait_s fail the call.
        http is injectable so tests can pass httpx.Client(transport=httpx.MockTransport(...))."""
        self._owner = owner
        self._base = base_url.rstrip("/")
        self._auth = {"X-GitHub-Api-Version": "2022-11-28"}
        if token is not None:
            self._auth["Authorization"] = f"Bearer {token}"
        self._max_wait_s = max_wait_s
        self._owns_http = http is None
        self._http = http or httpx.Client(timeout=30)
        self._cache: dict[tuple[str, str], _Cached] = {}
        # Injectable so tests don't actually wait out rate limits.
        self._sleep: Callable[[float], None] = time.sleep
        self._clock: Callable[[], float] = time.time

    # --- public API ----------------------------------------------------------------

    def list_open_prs(self, repo: str) -> list[PRListItem]:
        """GET /repos/{repo}/pulls?state=open, all pages."""
        pulls = self._paginate(f"/repos/{repo}/pulls", {"state": "open", "per_page": 100})
        return [
            PRListItem(
                repo=repo,
                number=p["number"],
                author=_login(p["user"]),
                title=p["title"],
                head_sha=p["head"]["sha"],
                updated_at=_dt(p["updated_at"]),
                is_draft=bool(p.get("draft")),
            )
            for p in pulls
        ]

    def get_pr(self, repo: str, number: int) -> PRSnapshot:
        """Full detail: the PR, its reviews, issue comments, review comments, timeline
        review_requested events, the latest check runs for the head sha (_latest_check_runs),
        its pull_request Actions runs awaiting approval (_held_runs), and mergeable.

        PRActivity.is_agent is True for bodies with an agent marker and for inline
        comments that belong to a marked review. mergeable is "UNKNOWN" while GitHub
        is still computing it (null in the REST response).
        """
        pr, _ = self._get(f"/repos/{repo}/pulls/{number}")
        org = repo.split("/")[0]
        reviews = list(self._paginate(f"/repos/{repo}/pulls/{number}/reviews", {"per_page": 100}))
        comments = self._paginate(f"/repos/{repo}/issues/{number}/comments", {"per_page": 100})
        inline = self._paginate(f"/repos/{repo}/pulls/{number}/comments", {"per_page": 100})
        timeline = self._paginate(f"/repos/{repo}/issues/{number}/timeline", {"per_page": 100})
        try:
            runs, superseded = self._workflow_runs(repo, pr["head"]["sha"])
        except GitHubAuthError:  # no Actions read access: no suite is left out, none held
            runs, superseded = [], set()
        checks = self._latest_check_runs(repo, pr["head"]["sha"], superseded)

        me = self._owner
        marked_reviews = {
            r["id"] for r in reviews if is_agent_comment(r.get("body"), _author(r), me)
        }
        activity = [
            _activity("review", r, r["submitted_at"], me, review_state=r.get("state"))
            for r in reviews
            if r.get("submitted_at")  # pending (unsubmitted) reviews have none
        ]
        activity += [_activity("comment", c, c["created_at"], me) for c in comments]
        activity += [
            _activity(
                "review_comment",
                c,
                c["created_at"],
                me,
                in_marked_review=c.get("pull_request_review_id") in marked_reviews,
            )
            for c in inline
        ]
        activity.sort(key=lambda a: a.created_at)

        return PRSnapshot(
            repo=repo,
            number=number,
            title=pr["title"],
            body=pr.get("body") or "",
            author=_login(pr["user"]),
            url=pr["html_url"],
            created_at=_dt(pr["created_at"]),
            updated_at=_dt(pr["updated_at"]),
            gh_state="merged" if pr.get("merged_at") else pr["state"],
            is_draft=bool(pr.get("draft")),
            head_sha=pr["head"]["sha"],
            base_ref=pr["base"]["ref"],
            default_branch=(pr["base"].get("repo") or {}).get("default_branch", ""),
            head_ref=pr["head"]["ref"],
            head_repo=(pr["head"].get("repo") or {}).get("full_name", ""),
            requested_reviewers=tuple(_login(u) for u in pr.get("requested_reviewers") or ()),
            requested_teams=tuple(f"{org}/{t['slug']}" for t in pr.get("requested_teams") or ()),
            review_requests=_review_requests(timeline, org),
            activity=tuple(activity),
            mergeable=_mergeable(pr.get("mergeable")),
            checks=tuple(CheckRun(c["name"], c["status"], c.get("conclusion")) for c in checks),
            held_runs=_held_runs(runs),
            author_association=pr.get("author_association") or "",
            additions=pr.get("additions", 0),
            deletions=pr.get("deletions", 0),
            changed_files=pr.get("changed_files", 0),
        )

    def get_pr_diff(self, repo: str, number: int) -> str:
        """Unified diff (Accept: application/vnd.github.diff)."""
        body, _ = self._get(f"/repos/{repo}/pulls/{number}", accept=_DIFF)
        return body

    def list_issues(self, repo: str, since: datetime) -> list[IssueSnapshot]:
        """Issues (not PRs) updated at or after since, any state."""
        params = {
            "state": "all",
            "since": since.astimezone(UTC).strftime("%Y-%m-%dT%H:%M:%SZ"),
            "per_page": 100,
        }
        return [
            IssueSnapshot(
                repo=repo,
                number=i["number"],
                title=i["title"],
                body=i.get("body") or "",
                author=_login(i["user"]),
                url=i["html_url"],
                state=i["state"],
                created_at=_dt(i["created_at"]),
                updated_at=_dt(i["updated_at"]),
            )
            for i in self._paginate(f"/repos/{repo}/issues", params)
            if "pull_request" not in i  # the issues endpoint also returns PRs
        ]

    def get_user_teams(self) -> list[str]:
        """GET /user/teams as "org/slug" strings."""
        teams = self._paginate("/user/teams", {"per_page": 100})
        return [f"{t['organization']['login']}/{t['slug']}" for t in teams]

    def post_review(
        self,
        repo: str,
        number: int,
        commit_id: str,
        body: str,
        comments: Sequence[DraftComment],
        event: ReviewEvent = "COMMENT",
    ) -> Review:
        """POST /repos/{repo}/pulls/{number}/reviews as one submitted review (COMMENT or
        APPROVE). Raises GitHubError if GitHub rejects it (e.g. a comment line not in the
        diff); nothing is partially posted in that case.
        """
        payload = {
            "commit_id": commit_id,
            "body": body,
            "event": event,
            "comments": [c.to_dict() for c in comments],
        }
        resp = self._send("POST", self._url(f"/repos/{repo}/pulls/{number}/reviews"), json=payload)
        _raise_for_status(resp)
        return _review(resp.json())

    def find_review(self, repo: str, number: int, marker: str) -> Review | None:
        """My review on the PR whose body ends with marker as its own last line, else None
        (a marker anywhere else is not the one posting appends). Used to settle a post whose
        outcome is unknown (timeout, crash), so it is never sent twice."""
        reviews = self._paginate(f"/repos/{repo}/pulls/{number}/reviews", {"per_page": 100})
        mine = (r for r in reviews if _author(r).lower() == self._owner.lower())
        return next((_review(r) for r in mine if ends_with_line(r.get("body") or "", marker)), None)

    def dismiss_review(self, repo: str, number: int, review_id: int, message: str) -> None:
        url = self._url(f"/repos/{repo}/pulls/{number}/reviews/{review_id}/dismissals")
        _raise_for_status(self._send("PUT", url, json={"message": message, "event": "DISMISS"}))

    def review_threads(self, repo: str, number: int) -> list[ReviewThread]:
        """Every review thread on the PR, through GraphQL: REST has no resolved state."""
        owner, name = repo.split("/")
        threads, cursor = [], None
        while True:
            variables = {"owner": owner, "name": name, "number": number, "cursor": cursor}
            data = self._graphql(_THREADS_QUERY, variables)
            page = data["repository"]["pullRequest"]["reviewThreads"]
            for t in page["nodes"]:
                if not (first := t["comments"]["nodes"]):
                    continue
                review = first[0].get("pullRequestReview") or {}
                threads.append(
                    ReviewThread(
                        id=t["id"],
                        is_resolved=t["isResolved"],
                        comment_id=first[0]["databaseId"],
                        path=t.get("path") or "",
                        review_author=_login(review.get("author")),
                        review_body=review.get("body") or "",
                        body=first[0].get("body") or "",
                    )
                )
            if not page["pageInfo"]["hasNextPage"]:
                return threads
            cursor = page["pageInfo"]["endCursor"]

    def resolve_review_thread(self, thread_id: str) -> None:
        self._graphql(_RESOLVE_MUTATION, {"id": thread_id})

    def add_reaction(
        self,
        repo: str,
        kind: Literal["comment", "review_comment"],
        comment_id: int,
        content: ReactionContent,
    ) -> None:
        """POST .../{pulls|issues}/comments/{id}/reactions. GitHub answers 200 for a
        reaction that is there already. Issue comments need Issues write on the token
        (inline ones Pull requests write), so without it this raises GitHubAuthError."""
        where = "pulls" if kind == "review_comment" else "issues"
        url = self._url(f"/repos/{repo}/{where}/comments/{comment_id}/reactions")
        _raise_for_status(self._send("POST", url, json={"content": content}))

    def my_pending_review(self, repo: str, number: int) -> Review | None:
        """My unsubmitted review on the PR (GitHub lists it only to its author)."""
        reviews = self._paginate(f"/repos/{repo}/pulls/{number}/reviews", {"per_page": 100})
        return next(
            (
                _review(r)
                for r in reviews
                if r.get("state") == "PENDING" and _author(r).lower() == self._owner.lower()
            ),
            None,
        )

    def create_pending_review(
        self, repo: str, number: int, commit_id: str, body: str, comments: Sequence[DraftComment]
    ) -> Review:
        """POST .../reviews without an event: the review stays PENDING, visible only to me,
        until I submit it on GitHub."""
        payload = {
            "commit_id": commit_id,
            "body": body,
            "comments": [c.to_dict() for c in comments],
        }
        resp = self._send("POST", self._url(f"/repos/{repo}/pulls/{number}/reviews"), json=payload)
        _raise_for_status(resp)
        return _review(resp.json())

    def get_review(self, repo: str, number: int, review_id: int) -> Review | None:
        try:
            body, _ = self._get(f"/repos/{repo}/pulls/{number}/reviews/{review_id}")
        except GitHubError as e:
            if e.status == 404:
                return None
            raise
        return _review(body)

    def delete_pending_review(self, repo: str, number: int, review_id: int) -> None:
        url = self._url(f"/repos/{repo}/pulls/{number}/reviews/{review_id}")
        resp = self._send("DELETE", url)
        if resp.status_code != 404:
            _raise_for_status(resp)

    def list_review_comments(self, repo: str, number: int, review_id: int) -> list[DraftComment]:
        path = f"/repos/{repo}/pulls/{number}/reviews/{review_id}/comments"
        return [
            DraftComment(
                path=c["path"],
                body=c.get("body") or "",
                line=c.get("line") or c.get("original_line"),
                side=c.get("side"),
                start_line=c.get("start_line") or c.get("original_start_line"),
                position=c.get("position") or c.get("original_position"),
            )
            for c in self._paginate(path, {"per_page": 100})
        ]

    def list_issue_comments(self, repo: str, number: int) -> list[IssueComment]:
        """GET /repos/{repo}/issues/{number}/comments, all pages, oldest first."""
        comments = self._paginate(f"/repos/{repo}/issues/{number}/comments", {"per_page": 100})
        return [
            IssueComment(c["id"], _author(c), c.get("body") or "", c["html_url"]) for c in comments
        ]

    def reply_to_review_comment(self, repo: str, number: int, comment_id: int, body: str) -> str:
        """POST .../pulls/{number}/comments/{comment_id}/replies (comment_id must start the
        thread; GitHub has no replies to replies)."""
        url = self._url(f"/repos/{repo}/pulls/{number}/comments/{comment_id}/replies")
        resp = self._send("POST", url, json={"body": body})
        _raise_for_status(resp)
        return resp.json()["html_url"]

    def post_issue_comment(self, repo: str, number: int, body: str) -> str:
        url = self._url(f"/repos/{repo}/issues/{number}/comments")
        resp = self._send("POST", url, json={"body": body})
        _raise_for_status(resp)
        return resp.json()["html_url"]

    def failed_job_logs(self, repo: str, head_sha: str) -> dict[str, str]:
        """Job name -> the last LOG_TAIL_BYTES of its log, for every failed job of the
        latest attempt of each Actions run on head_sha that failed or hasn't finished (a
        job can fail while the rest of its run goes on). Runs a newer run of the same
        workflow superseded are left out, as in get_pr's checks. The log download redirects
        to a short-lived signed URL, fetched without the token."""
        logs = {}
        for run in self._failed_runs(repo, head_sha, unfinished=True):
            jobs = self._paginate(
                f"/repos/{repo}/actions/runs/{run['id']}/jobs",
                {"filter": "latest", "per_page": 100},
                items_key="jobs",
            )
            for job in jobs:
                if job.get("conclusion") not in _FAILED:
                    continue
                resp = self._send("GET", self._url(f"/repos/{repo}/actions/jobs/{job['id']}/logs"))
                if resp.is_redirect and (location := resp.headers.get("location")):
                    resp = self._http.get(location)
                _raise_for_status(resp)
                name = f"{run.get('name') or 'workflow'} / {job.get('name') or job['id']}"
                logs[name] = resp.content[-LOG_TAIL_BYTES:].decode(errors="replace")
        return logs

    def rerun_failed_jobs(self, repo: str, head_sha: str) -> int:
        reruns = 0
        for run in self._failed_runs(repo, head_sha):
            if run.get("run_attempt", 1) != 1:
                continue  # already re-run once (by me or the fixer)
            url = self._url(f"/repos/{repo}/actions/runs/{run['id']}/rerun-failed-jobs")
            _raise_for_status(self._send("POST", url))
            reruns += 1
        return reruns

    def _latest_check_runs(self, repo: str, sha: str, superseded: set[int]) -> list[dict[str, Any]]:
        """The check runs on sha that count, as in GitHub's PR rollup: the newest (highest
        id, so the latest attempt) of each name in each check suite, leaving out the
        superseded suites, those of Actions runs a newer run replaced (_workflow_runs). The
        check-runs endpoint returns those too, even with its default filter=latest, and
        their failures and cancellations must not read as CI failing."""
        latest: dict[tuple[Any, str], dict[str, Any]] = {}
        path = f"/repos/{repo}/commits/{sha}/check-runs"
        for c in self._paginate(path, {"per_page": 100}, items_key="check_runs"):
            suite = (c.get("check_suite") or {}).get("id")
            if suite in superseded:
                continue
            key = (suite, c["name"])
            if key not in latest or c["id"] > latest[key]["id"]:
                latest[key] = c
        return list(latest.values())

    def _workflow_runs(self, repo: str, head_sha: str) -> tuple[list[dict[str, Any]], set[int]]:
        """(the current Actions runs on head_sha, the check suite ids of the superseded
        ones). The current run of each workflow and event is its newest (highest id); an
        older one was superseded (say, canceled by concurrency) and no longer counts on
        GitHub. Re-run attempts stay in their run."""
        runs = self._paginate(
            f"/repos/{repo}/actions/runs",
            {"head_sha": head_sha, "per_page": 100},
            items_key="workflow_runs",
        )
        newest: dict[tuple[Any, Any], dict[str, Any]] = {}
        superseded = set()
        for r in sorted(runs, key=lambda r: r["id"]):
            key = (r.get("workflow_id"), r.get("event"))
            if key in newest:
                superseded.add(newest[key].get("check_suite_id"))
            newest[key] = r
        return list(newest.values()), superseded

    def _failed_runs(
        self, repo: str, head_sha: str, *, unfinished: bool = False
    ) -> list[dict[str, Any]]:
        """The current Actions runs on head_sha (_workflow_runs) that failed, plus the
        unfinished ones if unfinished. GitHub re-runs only finished runs, so
        rerun_failed_jobs leaves those out."""
        current, _ = self._workflow_runs(repo, head_sha)
        return [
            r
            for r in current
            if r.get("conclusion") in _FAILED or (unfinished and r.get("status") != "completed")
        ]

    def request_review(self, repo: str, number: int, login: str) -> None:
        url = self._url(f"/repos/{repo}/pulls/{number}/requested_reviewers")
        _raise_for_status(self._send("POST", url, json={"reviewers": [login]}))

    def commit_login(self, repo: str, sha: str) -> str | None:
        try:
            commit, _ = self._get(f"/repos/{repo}/commits/{sha}")
        except GitHubError as e:
            if e.status in (404, 422):  # not on GitHub (any more)
                return None
            raise
        return (commit.get("author") or {}).get("login") or ""

    def get_discussion(self, repo: str, number: int) -> Discussion:
        issue, _ = self._get(f"/repos/{repo}/issues/{number}")
        is_pr = "pull_request" in issue
        paths = [f"/repos/{repo}/issues/{number}/comments"]
        if is_pr:
            paths += [f"/repos/{repo}/pulls/{number}/{kind}" for kind in ("reviews", "comments")]
        participants = {
            _author(c) for path in paths for c in self._paginate(path, {"per_page": 100})
        }
        return Discussion(
            repo=repo,
            number=number,
            is_pr=is_pr,
            author=_author(issue),
            assignees=tuple(_login(u) for u in issue.get("assignees") or ()),
            participants=tuple(sorted(participants)),
        )

    def cross_references(self, repo: str, number: int) -> list[tuple[str, int]]:
        timeline = self._paginate(f"/repos/{repo}/issues/{number}/timeline", {"per_page": 100})
        refs = []
        for e in timeline:
            if e.get("event") != "cross-referenced":
                continue
            if source := (e.get("source") or {}).get("issue"):
                full = (source.get("repository") or {}).get("full_name") or repo
                refs.append((full, source["number"]))
        return refs

    def reviewed_prs(self, repo: str, login: str) -> set[int]:
        params = {"q": f"repo:{repo} is:pr reviewed-by:{login}", "per_page": 100}
        return {i["number"] for i in self._paginate("/search/issues", params, items_key="items")}

    def user_created_at(self, login: str) -> datetime:
        user, _ = self._get(f"/users/{login}")
        return _dt(user["created_at"])

    def approve_workflow_run(self, repo: str, run_id: int) -> None:
        """POST .../actions/runs/{id}/approve: needs Actions write on the token."""
        url = self._url(f"/repos/{repo}/actions/runs/{run_id}/approve")
        _raise_for_status(self._send("POST", url))

    # --- issues (DESIGN.md 4.9) -------------------------------------------------------

    def list_issue_items(self, repo: str, since: datetime | None) -> list[IssueListItem]:
        """GET /repos/{repo}/issues: every open issue, or with since any updated since."""
        params: dict[str, Any] = {"state": "open", "per_page": 100}
        if since is not None:
            params = {**params, "state": "all", "since": _ts(since)}
        return [
            IssueListItem(
                repo,
                i["number"],
                i["state"],
                _dt(i["updated_at"]),
                locked=bool(i.get("locked")),
                labels=tuple(lbl["name"] for lbl in i.get("labels") or () if lbl.get("name")),
            )
            for i in self._paginate(f"/repos/{repo}/issues", params)
            if "pull_request" not in i
        ]

    def get_issue(self, repo: str, number: int) -> IssueDetail:
        """The issue, its comments, and its timeline (assignments, closes, reopens, and
        cross-references), all pages."""
        issue, _ = self._get(f"/repos/{repo}/issues/{number}")
        comments = self._paginate(f"/repos/{repo}/issues/{number}/comments", {"per_page": 100})
        timeline = self._paginate(f"/repos/{repo}/issues/{number}/timeline", {"per_page": 100})
        return IssueDetail(
            repo=repo,
            number=number,
            title=issue["title"],
            body=issue.get("body") or "",
            author=_author(issue),
            url=issue["html_url"],
            state=issue["state"],
            created_at=_dt(issue["created_at"]),
            updated_at=_dt(issue["updated_at"]),
            author_is_bot=_is_bot(issue.get("user")),
            locked=bool(issue.get("locked")),
            assignees=tuple(_login(u) for u in issue.get("assignees") or ()),
            labels=tuple(lbl["name"] for lbl in issue.get("labels") or () if lbl.get("name")),
            comments=tuple(
                IssueThreadComment(
                    id=c["id"],
                    author=_author(c),
                    body=c.get("body") or "",
                    created_at=_dt(c["created_at"]),
                    is_bot=_is_bot(c.get("user")),
                    is_agent=is_agent_comment(c.get("body"), _author(c), self._owner),
                )
                for c in comments
            ),
            events=tuple(e for e in map(_issue_event, timeline) if e is not None),
        )

    def comment_reactions(self, repo: str, comment_id: int) -> list[tuple[str, str]]:
        path = f"/repos/{repo}/issues/comments/{comment_id}/reactions"
        return [(_author(r), r["content"]) for r in self._paginate(path, {"per_page": 100})]

    def create_issue_comment(self, repo: str, number: int, body: str) -> IssueComment:
        url = self._url(f"/repos/{repo}/issues/{number}/comments")
        resp = self._send("POST", url, json={"body": body})
        _raise_for_status(resp)
        c = resp.json()
        return IssueComment(c["id"], _author(c), c.get("body") or "", c["html_url"])

    def set_issue_state(
        self, repo: str, number: int, state: Literal["open", "closed"], reason: str | None = None
    ) -> None:
        payload: dict[str, Any] = {"state": state}
        if reason:
            payload["state_reason"] = reason
        resp = self._send("PATCH", self._url(f"/repos/{repo}/issues/{number}"), json=payload)
        _raise_for_status(resp)

    def add_assignees(self, repo: str, number: int, logins: Sequence[str]) -> tuple[str, ...]:
        url = self._url(f"/repos/{repo}/issues/{number}/assignees")
        resp = self._send("POST", url, json={"assignees": list(logins)})
        _raise_for_status(resp)
        return tuple(_login(u) for u in resp.json().get("assignees") or ())

    def default_branch(self, repo: str) -> str:
        info, _ = self._get(f"/repos/{repo}")
        return info["default_branch"]

    def has_commits_by(self, repo: str, login: str) -> bool:
        commits, _ = self._get(f"/repos/{repo}/commits", {"author": login, "per_page": 1})
        return bool(commits)

    def branch_sha(self, repo: str, branch: str) -> str | None:
        try:
            ref, _ = self._get(f"/repos/{repo}/git/ref/heads/{branch}")
        except GitHubError as e:
            if e.status == 404:
                return None
            raise
        return ref["object"]["sha"]

    def pull_for_branch(self, repo: str, branch: str) -> str | None:
        owner = repo.split("/")[0]
        params = {"head": f"{owner}:{branch}", "state": "open", "per_page": 1}
        pulls, _ = self._get(f"/repos/{repo}/pulls", params)
        return pulls[0]["html_url"] if pulls else None

    def mark_ready_for_review(self, repo: str, number: int) -> None:
        """Take a draft PR out of draft (GraphQL: REST can't); a non-draft is fine."""
        pr, _ = self._get(f"/repos/{repo}/pulls/{number}")
        if pr.get("draft"):
            self._graphql(_MARK_READY, {"id": pr["node_id"]})

    def create_pull(
        self, repo: str, head: str, base: str, title: str, body: str, draft: bool = True
    ) -> str:
        payload = {"title": title, "head": head, "base": base, "body": body, "draft": draft}
        resp = self._send("POST", self._url(f"/repos/{repo}/pulls"), json=payload)
        _raise_for_status(resp)
        return resp.json()["html_url"]

    def close(self) -> None:
        if self._owns_http:
            self._http.close()

    # --- transport -----------------------------------------------------------------

    def _url(self, path: str) -> str:
        return path if path.startswith("http") else f"{self._base}{path}"

    def _get(
        self, path: str, params: dict[str, Any] | None = None, accept: str = _JSON
    ) -> tuple[Any, str | None]:
        """Conditional GET; returns (body, next page URL). 304 reuses the cached body."""
        request = self._http.build_request("GET", self._url(path), params=params)
        key = (str(request.url), accept)
        cached = self._cache.get(key)
        headers = {"Accept": accept}
        if cached:
            headers["If-None-Match"] = cached.etag
        resp = self._send("GET", key[0], headers=headers)
        if resp.status_code == 304 and cached:
            return cached.body, cached.next_url
        _raise_for_status(resp)
        body = resp.text if accept == _DIFF else resp.json()
        next_url = resp.links.get("next", {}).get("url")
        if etag := resp.headers.get("etag"):
            self._cache[key] = _Cached(etag, body, next_url)
        return body, next_url

    def _graphql(self, query: str, variables: dict[str, Any]) -> dict[str, Any]:
        """POST /graphql; GitHub answers errors with a 200, so those raise GitHubError too."""
        payload = {"query": query, "variables": variables}
        resp = self._send("POST", self._url("/graphql"), json=payload)
        _raise_for_status(resp)
        body = resp.json()
        if errors := body.get("errors"):
            raise GitHubError(f"GraphQL: {errors[0].get('message', errors[0])}")
        return body["data"]

    def _paginate(
        self, path: str, params: dict[str, Any], items_key: str | None = None
    ) -> Iterator[dict[str, Any]]:
        url: str | None = path
        while url:
            body, url = self._get(url, params)
            params = None  # the next link already carries the query
            yield from body[items_key] if items_key else body

    def _send(self, method: str, url: str, **kwargs: Any) -> httpx.Response:
        """Send with retries on rate limits (any method) and 5xx/transport errors (GET only)."""
        headers = {**self._auth, "Accept": _JSON, **kwargs.pop("headers", {})}
        for attempt in range(_MAX_ATTEMPTS):
            last = attempt == _MAX_ATTEMPTS - 1
            try:
                resp = self._http.request(method, url, headers=headers, **kwargs)
            except httpx.TransportError as e:
                if method != "GET" or last:
                    raise GitHubError(f"{method} {url}: {e}") from e
                self._sleep(2**attempt)
                continue
            wait = self._rate_limit_wait(resp)
            if wait is not None:
                if last or wait > self._max_wait_s:
                    raise GitHubError(f"rate limited on {url}", resp.status_code)
                self._sleep(wait)
            elif resp.status_code >= 500 and method == "GET" and not last:
                self._sleep(2**attempt)
            else:
                return resp
        raise AssertionError("unreachable")

    def _rate_limit_wait(self, resp: httpx.Response) -> float | None:
        """Seconds to wait if resp is a primary or secondary rate limit, else None."""
        if resp.status_code not in (403, 429):
            return None
        if retry_after := resp.headers.get("retry-after"):
            return float(retry_after)
        if resp.headers.get("x-ratelimit-remaining") == "0":
            reset = float(resp.headers.get("x-ratelimit-reset", 0))
            return max(reset - self._clock(), 0) + 1
        return 60.0 if resp.status_code == 429 else None


# --- parsing helpers ---------------------------------------------------------------


def ends_with_line(body: str, line: str) -> bool:
    """True if body's last line (ignoring trailing whitespace) is exactly line."""
    return body.rstrip().splitlines()[-1:] == [line]


def _raise_for_status(resp: httpx.Response) -> None:
    if resp.is_success:
        return
    msg = f"{resp.request.method} {resp.request.url}: {resp.status_code} {resp.text[:200]}"
    if resp.status_code in (401, 403):  # rate-limit 403s were retried away in _send
        raise GitHubAuthError(msg, resp.status_code)
    raise GitHubError(msg, resp.status_code)


def _dt(value: str) -> datetime:
    return datetime.fromisoformat(value).astimezone(UTC)


def _ts(when: datetime) -> str:
    return when.astimezone(UTC).strftime("%Y-%m-%dT%H:%M:%SZ")


def _is_bot(user: dict[str, Any] | None) -> bool:
    return bool(user) and (user.get("type") == "Bot" or user["login"].endswith("[bot]"))


_ISSUE_EVENTS = frozenset({"assigned", "unassigned", "closed", "reopened", "cross-referenced"})


def _issue_event(e: dict[str, Any]) -> IssueEvent | None:
    """A timeline entry the issue watcher acts on, or None for every other kind."""
    kind = e.get("event")
    if kind not in _ISSUE_EVENTS or not e.get("created_at"):
        return None
    event = IssueEvent(kind, _login(e.get("actor")), _dt(e["created_at"]))
    if kind in ("assigned", "unassigned"):
        return replace(event, assignee=_login(e.get("assignee")))
    if kind == "cross-referenced":
        source = (e.get("source") or {}).get("issue") or {}
        if not source:
            return None
        state = "merged" if (source.get("pull_request") or {}).get("merged_at") else source["state"]
        return replace(
            event,
            source_repo=(source.get("repository") or {}).get("full_name", ""),
            source_number=source["number"],
            source_is_pr="pull_request" in source,
            source_state=state,
        )
    return event


def _login(user: dict[str, Any] | None) -> str:
    return user["login"] if user else "ghost"  # deleted accounts come back as null


def _author(item: dict[str, Any]) -> str:
    return _login(item.get("user"))


def _review(r: dict[str, Any]) -> Review:
    return Review(
        id=r["id"],
        author=_author(r),
        state=r.get("state") or "",
        body=r.get("body") or "",
        html_url=r.get("html_url") or "",
    )


def _activity(
    kind: str,
    item: dict[str, Any],
    created_at: str,
    owner: str,
    *,
    review_state: str | None = None,
    in_marked_review: bool = False,
) -> PRActivity:
    body = item.get("body") or ""
    user = item.get("user")
    return PRActivity(
        kind=kind,  # type: ignore[arg-type]
        author=_login(user),
        created_at=_dt(created_at),
        body=body,
        is_agent=in_marked_review or is_agent_comment(body, _login(user), owner),
        is_bot=bool(user) and user.get("type") == "Bot",
        review_state=review_state,
        id=item.get("id", 0),
        reply_to=item.get("in_reply_to_id"),
    )


def _review_requests(
    timeline: Iterator[dict[str, Any]], org: str
) -> tuple[ReviewRequestEvent, ...]:
    events = []
    for e in timeline:
        if e.get("event") != "review_requested":
            continue
        if team := e.get("requested_team"):
            events.append(ReviewRequestEvent(f"{org}/{team['slug']}", True, _dt(e["created_at"])))
        elif user := e.get("requested_reviewer"):
            events.append(ReviewRequestEvent(user["login"], False, _dt(e["created_at"])))
    return tuple(sorted(events, key=lambda e: e.created_at))


def _held_runs(runs: list[dict[str, Any]]) -> tuple[HeldRun, ...]:
    """The current pull_request runs that wait for a maintainer's approval. GitHub reports
    them as completed with conclusion action_required, and they have no check runs yet."""
    return tuple(
        HeldRun(r["id"], r.get("name") or "", r.get("path") or "")
        for r in sorted(runs, key=lambda r: r["id"])
        if r.get("event") == "pull_request" and r.get("conclusion") == "action_required"
    )


def _mergeable(value: bool | None) -> Mergeable:
    if value is None:
        return "UNKNOWN"  # GitHub computes it in the background
    return "MERGEABLE" if value else "CONFLICTING"
