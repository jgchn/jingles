"""Fakes for the script agents' tests: api-proxy and the LLM sidecar as in-process HTTP
servers, a git repo as the mirror, and the run's environment. Standard library only, like
the scripts, so these tests need nothing of the jingles package."""

import importlib.util
import json
import os
import re
import subprocess
import sys
import threading
from dataclasses import dataclass, field
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from types import ModuleType
from typing import Any
from urllib.parse import parse_qs, urlencode, urlsplit

REPO_ROOT = Path(__file__).resolve().parents[2]
AGENTS_DIR = REPO_ROOT / "config" / "agents"
OWNER = "jgchn"
REPO = "inference-sim/inference-sim"
# Not the default, github, so the scripts are seen to call $JINGLES_CONNECTION.
CONNECTION = "github-b"
ALICE = "alice@example.com"  # commit email of the default PR author
TOKEN = "run-token-for-tests"
PAGE = 2  # list endpoints page at this size, so every reader follows Link headers


def load_script(name: str) -> ModuleType:
    """A script agent's code file as a module, for its helpers and run()."""
    spec = importlib.util.spec_from_file_location(name.removesuffix(".py"), AGENTS_DIR / name)
    assert spec and spec.loader
    module = importlib.util.module_from_spec(spec)
    sys.modules[spec.name] = module  # dataclasses look their module up
    spec.loader.exec_module(module)
    return module


def config(**sections: dict[str, Any]) -> dict[str, Any]:
    """The run context's config, as the engine writes it (config.yaml's settings), with only
    what a test sets: the scripts fall back to the engine's defaults for the rest."""
    return {
        "owner": OWNER,
        "repos": [REPO, "inference-sim/accuracy-dashboard"],
        "llm": {"base_url": "https://litellm.example.internal"},
        **sections,
    }


# --- api-proxy ---------------------------------------------------------------------------


@dataclass
class FakeProxy:
    """api-proxy as the scripts see it: GitHub-shaped reads, the two writes, and the state
    API. Unknown paths answer 403 with a refusal, as default deny does."""

    prs: dict[int, dict[str, Any]] = field(default_factory=dict)
    reviews: dict[int, list[dict[str, Any]]] = field(default_factory=dict)
    comments: dict[int, list[dict[str, Any]]] = field(default_factory=dict)
    inline: dict[int, list[dict[str, Any]]] = field(default_factory=dict)
    timeline: dict[int, list[dict[str, Any]]] = field(default_factory=dict)
    commit_logins: dict[str, str] = field(default_factory=dict)  # sha -> login ("" none)
    missing_commits: bool = False  # GitHub has none of the commits
    discussions: dict[tuple[str, int], dict[str, Any]] = field(default_factory=dict)
    reviewed: list[int] = field(default_factory=list)
    teams: list[str] = field(default_factory=list)  # org/slug
    teams_error: tuple[int, dict[str, Any]] | None = None
    accounts: dict[str, str] = field(default_factory=dict)  # login -> created_at
    runs: dict[str, list[dict[str, Any]]] = field(default_factory=dict)  # head -> runs
    state: dict[str, dict[str, Any]] = field(default_factory=dict)  # head -> value
    keys: dict[str, dict[str, Any]] = field(default_factory=dict)  # keyed records, across PRs
    request_error: tuple[int, dict[str, Any]] | None = None
    request_errors: dict[str, tuple[int, dict[str, Any]]] = field(default_factory=dict)  # by login
    issues: dict[int, dict[str, Any]] = field(default_factory=dict)
    marked_ready: list[dict[str, Any]] = field(default_factory=list)
    ready_reply: dict[str, Any] | None = None  # the mutation's answer, if not a success
    approve_error: tuple[int, dict[str, Any]] | None = None
    heads: list[str] = field(default_factory=list)  # PR heads to answer in turn, if set
    calls: list[str] = field(default_factory=list)
    review_requests: list[dict[str, Any]] = field(default_factory=list)
    approved_runs: list[int] = field(default_factory=list)
    graphql_vars: list[dict[str, Any]] = field(default_factory=list)
    jingles_runs: list[dict[str, Any]] = field(default_factory=list)  # GET /jingles/runs
    slack_posts: list[dict[str, Any]] = field(default_factory=list)  # POST /slack-digest/post

    def handle(self, method: str, url: str, body: Any) -> tuple[int, Any, dict[str, str]]:
        parts = urlsplit(url)
        path, query = parts.path, {k: v[0] for k, v in parse_qs(parts.query).items()}
        self.calls.append(f"{method} {path}")
        if path == "/state":
            return self._state(method, query, body)
        if path == f"/{CONNECTION}/graphql":
            return self._graphql(body)
        if method == "GET" and path == "/jingles/runs":
            assert query.get("since"), query
            # Pages of PAGE rows, by the after cursor, as the jingles API pages.
            after = int(query.get("after", "0"))
            rest = [r for r in self.jingles_runs if r["id"] > after]
            more = len(rest) > PAGE
            rest = rest[:PAGE]
            return 200, {"runs": rest, "next": str(rest[-1]["id"]) if more else ""}, {}
        if method == "POST" and path == "/slack-digest/post":
            self.slack_posts.append(body)
            return 200, {"ok": True, "webhook": "digest"}, {}
        gh = path.removeprefix(f"/{CONNECTION}")
        repo = re.escape(REPO)
        for pattern, fn in [
            (rf"^/repos/{repo}/pulls/(\d+)$", self._pr),
            (rf"^/repos/{repo}/pulls/(\d+)/reviews$", lambda n: self.reviews.get(n, [])),
            (rf"^/repos/{repo}/issues/(\d+)/comments$", lambda n: self.comments.get(n, [])),
            (rf"^/repos/{repo}/pulls/(\d+)/comments$", lambda n: self.inline.get(n, [])),
            (rf"^/repos/{repo}/issues/(\d+)/timeline$", lambda n: self.timeline.get(n, [])),
        ]:
            if method == "GET" and (m := re.match(pattern, gh)):
                return self._page(path, query, fn(int(m[1])))
        if method == "GET" and (m := re.match(rf"^/repos/{repo}/commits/([0-9a-f]+)$", gh)):
            if self.missing_commits:
                return 422, {"message": "No commit found"}, {}
            login = self.commit_logins.get(m[1], "")  # "": GitHub links it to no account
            return 200, {"sha": m[1], "author": {"login": login} if login else None}, {}
        if method == "GET" and (m := re.match(rf"^/repos/{repo}/issues/(\d+)$", gh)):
            issue = self.issues.get(int(m[1]))
            return (200, issue, {}) if issue else (404, {"message": "Not Found"}, {})
        if method == "GET" and gh == "/search/issues":
            assert query["q"] == f"repo:{REPO} is:pr reviewed-by:{OWNER}", query
            items = [{"number": n} for n in self.reviewed]
            return self._page(path, query, items, "items")
        if method == "GET" and gh == "/user/teams" and self.teams_error:
            return self.teams_error[0], self.teams_error[1], {}
        if method == "GET" and gh == "/user/teams":
            teams = [
                {"organization": {"login": t.split("/")[0]}, "slug": t.split("/")[1]}
                for t in self.teams
            ]
            return self._page(path, query, teams)
        if method == "GET" and (m := re.match(r"^/users/([\w-]+)$", gh)):
            return (
                200,
                {"login": m[1], "created_at": self.accounts.get(m[1], "2020-01-01T00:00:00Z")},
                {},
            )
        if method == "GET" and (m := re.match(rf"^/repos/{repo}/actions/runs/(\d+)$", gh)):
            found = [r for rs in self.runs.values() for r in rs if r["id"] == int(m[1])]
            return (200, found[0], {}) if found else (404, {"message": "Not Found"}, {})
        if method == "GET" and gh == f"/repos/{REPO}/actions/runs":
            return self._page(path, query, self.runs.get(query["head_sha"], []), "workflow_runs")
        if method == "POST" and (
            m := re.match(rf"^/repos/{repo}/pulls/(\d+)/requested_reviewers$", gh)
        ):
            if self.request_error:
                return self.request_error[0], self.request_error[1], {}
            if err := self.request_errors.get(body["reviewers"][0]):
                return err[0], err[1], {}
            self.review_requests.append({"number": int(m[1]), **body})
            return 201, {"number": int(m[1])}, {}
        if method == "POST" and (m := re.match(rf"^/repos/{repo}/actions/runs/(\d+)/approve$", gh)):
            if self.approve_error:
                return self.approve_error[0], self.approve_error[1], {}
            run_id = int(m[1])
            self.approved_runs.append(run_id)
            for runs in self.runs.values():
                for r in runs:
                    if r["id"] == run_id:
                        r.update(status="queued", conclusion=None)
            return 201, None, {}
        return 403, {"refused": f"{method} {gh} is no action in the vocabulary"}, {}

    def _pr(self, number: int) -> Any:
        pr = self.prs.get(number)
        if pr is not None and self.heads:
            pr = {**pr, "head": {**pr["head"], "sha": self.heads.pop(0)}}
        return pr

    def _page(self, path: str, query: dict[str, str], items: Any, key: str | None = None):
        if items is None:
            return 404, {"message": "Not Found"}, {}
        if not isinstance(items, list):
            return 200, items, {}
        page = int(query.get("page", "1"))
        chunk = items[(page - 1) * PAGE : page * PAGE]
        headers = {}
        if page * PAGE < len(items):
            q = urlencode({**query, "page": page + 1})
            headers["Link"] = f'<{path}?{q}>; rel="next"'
        return 200, ({key: chunk, "total_count": len(items)} if key else chunk), headers

    def _graphql(self, body: dict[str, Any]):
        v = body["variables"]
        self.graphql_vars.append(v)
        if "markPullRequestReadyForReview" in body["query"]:
            if self.ready_reply is not None:
                return 200, self.ready_reply, {}
            self.marked_ready.append(v)
            for pr in self.prs.values():
                if pr.get("node_id") == v["id"]:
                    pr["draft"] = False
            return (
                200,
                {"data": {"markPullRequestReadyForReview": {"pullRequest": {"isDraft": False}}}},
                {},
            )
        assert "repository(owner: $owner, name: $name)" in body["query"]
        item = self.discussions.get((f"{v['owner']}/{v['name']}", v["number"]))
        doc: dict[str, Any] = {"data": {"repository": {"issueOrPullRequest": item}}}
        if item is None:
            doc["errors"] = [{"type": "NOT_FOUND", "message": "Could not resolve to an issue"}]
        return 200, doc, {}

    def _state(self, method: str, query: dict[str, str], body: Any):
        if method == "GET":
            assert len(query) <= 1, query  # a head or a key, never both
            records, name = (
                (self.keys, query["key"]) if "key" in query else (self.state, query.get("head", ""))
            )
            if name not in records:
                return 404, {"refused": "no such state"}, {}
            return 200, {**query, "value": records[name], "at": "2026-12-04T00:00:00Z"}, {}
        assert set(body) in ({"head", "value"}, {"key", "value"}), body
        records, name = (self.keys, body["key"]) if "key" in body else (self.state, body["head"])
        records[name] = json.loads(json.dumps(body["value"]))
        return 200, body, {}

    def wrote(self) -> list[str]:
        """The calls that change something: GitHub writes and state writes."""
        return [c for c in self.calls if not c.startswith("GET")]


def discussion(
    author: str, *, is_pr: bool = False, assignees=(), participants=()
) -> dict[str, Any]:
    return {
        "__typename": "PullRequest" if is_pr else "Issue",
        "author": {"login": author},
        "assignees": {"nodes": [{"login": a} for a in assignees]},
        "participants": {"nodes": [{"login": p} for p in participants]},
    }


class _Server:
    """A ThreadingHTTPServer on a free loopback port, serving handle(method, url, body)."""

    def __init__(self, handle, check_token: bool) -> None:
        outer = self

        class Handler(BaseHTTPRequestHandler):
            def _serve(self) -> None:
                if check_token and self.headers.get("Authorization") != f"Bearer {TOKEN}":
                    self._send(401, {"refused": "unknown run token"}, {})
                    return
                n = int(self.headers.get("Content-Length") or 0)
                raw = self.rfile.read(n) if n else b""
                try:
                    status, doc, headers = handle(
                        self.command, self.path, json.loads(raw) if raw else None
                    )
                except Exception as e:  # a failed assertion in a fake shows in the test
                    outer.errors.append(e)
                    status, doc, headers = 500, {"message": str(e)}, {}
                self._send(status, doc, headers)

            def _send(self, status: int, doc: Any, headers: dict[str, str]) -> None:
                data = b"" if doc is None else json.dumps(doc).encode()
                self.send_response(status)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(data)))
                for k, v in headers.items():
                    self.send_header(k, v)
                self.end_headers()
                self.wfile.write(data)

            do_GET = do_POST = do_PUT = do_DELETE = _serve

            def log_message(self, *args: Any) -> None:
                pass

        self.errors: list[Exception] = []
        self.httpd = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.url = f"http://127.0.0.1:{self.httpd.server_address[1]}"
        threading.Thread(target=self.httpd.serve_forever, args=(0.02,), daemon=True).start()

    def close(self) -> None:
        self.httpd.shutdown()
        self.httpd.server_close()
        if self.errors:
            raise self.errors[0]


# --- the LLM sidecar ---------------------------------------------------------------------


@dataclass
class FakeLLM:
    """POST /v1/messages: replies in order; an int in the list is an HTTP error status."""

    replies: list[str | int] = field(default_factory=list)
    requests: list[dict[str, Any]] = field(default_factory=list)

    def handle(self, method: str, url: str, body: Any):
        assert (method, url) == ("POST", "/v1/messages"), (method, url)
        self.requests.append(body)
        reply = self.replies.pop(0)
        if isinstance(reply, int):
            return reply, {"error": "down"}, {}
        return 200, {"content": [{"type": "text", "text": reply}]}, {}

    @property
    def prompts(self) -> list[tuple[str, str]]:
        """(user message, system prompt) of each call."""
        return [(r["messages"][0]["content"], r["system"]) for r in self.requests]


# --- the mirror --------------------------------------------------------------------------


class Mirror:
    """A repo at the mirror path: main, plus PR heads as refs/pull/<n>/head."""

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

    def commit(self, files: dict[str, str | bytes | None], message: str, email: str = ALICE) -> str:
        for name, content in files.items():
            path = self.path / name
            if content is None:
                path.unlink()
                continue
            path.parent.mkdir(parents=True, exist_ok=True)
            if isinstance(content, bytes):
                path.write_bytes(content)
            else:
                path.write_text(content)
        self.git("add", "-A")
        self.git("commit", "-q", "-m", message, email=email)
        return self.git("rev-parse", "HEAD")

    def pull(
        self, number: int, files: dict[str, str | bytes | None], message: str = "Change"
    ) -> str:
        """Commit files on a branch off main as alice, publish it as PR number's head."""
        self.git("checkout", "-q", "-b", f"pr-{number}", "main")
        sha = self.commit(files, message)
        self.git("update-ref", f"refs/pull/{number}/head", sha)
        self.git("checkout", "-q", "main")
        return sha


def pr_json(number: int, head: str, **fields: Any) -> dict[str, Any]:
    """A GET /pulls/{n} answer for alice's open PR into main."""
    base = fields.pop("base_ref", "main")
    return {
        "number": number,
        "html_url": f"https://github.com/{REPO}/pull/{number}",
        "title": "Change routing",
        "body": "",
        "user": {"login": "alice", "type": "User"},
        "state": "open",
        "draft": False,
        "merged_at": None,
        "head": {"sha": head, "ref": f"pr-{number}"},
        "base": {"ref": base, "repo": {"full_name": REPO, "default_branch": "main"}},
        "requested_reviewers": [],
        "requested_teams": [],
        "author_association": "CONTRIBUTOR",
        "additions": 3,
        "deletions": 1,
        "changed_files": 1,
        **fields,
    }


# --- the run -----------------------------------------------------------------------------


@dataclass
class Run:
    """The pod a script agent runs in: its servers, mirror, config, and environment."""

    tmp: Path
    agent: str
    proxy: FakeProxy = field(default_factory=FakeProxy)
    llm: FakeLLM = field(default_factory=FakeLLM)
    number: int = 7
    posting: str = "auto"
    head_sha: str = ""
    snapshot: dict[str, Any] = field(default_factory=dict)

    def __post_init__(self) -> None:
        self.mirror = Mirror(self.tmp / "mirror")
        self._servers = [_Server(self.proxy.handle, True), _Server(self.llm.handle, False)]
        self.settings = config()

    def config(self, settings: dict[str, Any]) -> None:
        self.settings = settings

    def environ(self) -> dict[str, str]:
        ctx = {
            "run_id": 1,
            "agent": self.agent,
            "subject": f"github/pr/{REPO}#{self.number}",
            "kind": "pr",
            "trigger": "first_sight",
            "vars": {"posting": self.posting},
            "config": self.settings,
            "version": self.head_sha,
            "snapshot": self.snapshot,
        }
        (self.tmp / "run-context.json").write_text(json.dumps(ctx))
        token = self.tmp / "token"
        if not token.exists():
            token.write_text(TOKEN + "\n")
            token.chmod(0o400)
        return {
            "PATH": os.environ.get("PATH", ""),
            "HOME": str(self.tmp),
            "JINGLES_RUN_CONTEXT": str(self.tmp / "run-context.json"),
            "JINGLES_RUN_DIR": str(self.tmp),
            "JINGLES_RUN_TOKEN_FILE": str(token),
            "JINGLES_PROXY_URL": self._servers[0].url,
            "JINGLES_CONNECTION": CONNECTION,
            "JINGLES_MIRROR": str(self.mirror.path),
            "JINGLES_AGENTS_DIR": str(AGENTS_DIR),
            "ANTHROPIC_BASE_URL": self._servers[1].url,
            "ANTHROPIC_AUTH_TOKEN": "jingles-sidecar",
            "ANTHROPIC_MODEL": "claude-test",
        }

    def subprocess(self, script: str) -> subprocess.CompletedProcess[str]:
        """The script as jingles-agent-run starts it, with no site-packages (-S): only
        the standard library is there."""
        return subprocess.run(
            [sys.executable, "-I", "-S", str(AGENTS_DIR / script)],
            env=self.environ(),
            cwd=self.tmp,
            capture_output=True,
            text=True,
            timeout=120,
        )

    def close(self) -> None:
        for s in self._servers:
            s.close()
