"""Tests for jingles.jobs.gh_get: only GETs of watched read endpoints, with the read token."""

from pathlib import Path

import httpx
import pytest

from conftest import REPO
from jingles.config import Config
from jingles.jobs import gh_get
from jingles.types import RunKind

SHA = "a" * 40
P = f"repos/{REPO}"


@pytest.fixture
def sent(cfg: Config, monkeypatch: pytest.MonkeyPatch, tmp_path: Path) -> list[httpx.Request]:
    """Requests sent through `transport`; the read token file and every token env var are set."""
    monkeypatch.setattr(gh_get, "load_config", lambda: cfg)
    (tmp_path / "token").write_text("ro-token\n")
    monkeypatch.setenv("JINGLES_GH_TOKEN_FILE", str(tmp_path / "token"))
    monkeypatch.setenv("GITHUB_READ_TOKEN", "env-token")
    monkeypatch.setenv("GITHUB_TOKEN", "rw-token")
    return []


@pytest.fixture
def transport(sent: list[httpx.Request]) -> httpx.MockTransport:
    """Answers {"ok": true}; nothing reaches the network."""

    def handle(request: httpx.Request) -> httpx.Response:
        sent.append(request)
        return httpx.Response(200, json={"ok": True})

    return httpx.MockTransport(handle)


@pytest.mark.parametrize(
    "path",
    [
        f"{P}/pulls/7",
        f"/{P}/pulls/7/files?page=2&per_page=100",
        f"{P}/pulls/7/comments",
        f"{P}/pulls/7/reviews?per_page=50",
        f"{P}/issues/7",
        f"{P}/issues/7/comments?page=1",
        f"{P}/commits/{SHA}",
        f"{P}/commits/{SHA}/check-runs",
        f"{P}/check-runs/71234567890",
        f"{P}/check-runs/71234567890/annotations?page=2",
        f"{P}/contents/src/a.go?ref={SHA}",
        f"{P}/contents/.github/workflows/ci.yml?ref={SHA[:12]}",
    ],
)
def test_accepts_read_endpoints_and_sends_get_with_read_token(
    sent: list[httpx.Request], transport: httpx.MockTransport, path: str, capsys
) -> None:
    assert gh_get.main([path], transport) == 0
    (req,) = sent
    assert req.method == "GET" and req.content == b""
    assert req.url.host == "api.github.com"
    assert req.url.raw_path.decode() == "/" + path.lstrip("/")
    assert req.headers["Authorization"] == "Bearer ro-token"
    assert '"ok"' in capsys.readouterr().out


@pytest.mark.parametrize("token_file", [None, "/nonexistent/token"])
def test_refuses_without_the_token_file(
    sent: list[httpx.Request],
    transport: httpx.MockTransport,
    monkeypatch: pytest.MonkeyPatch,
    token_file: str | None,
) -> None:
    if token_file:
        monkeypatch.setenv("JINGLES_GH_TOKEN_FILE", token_file)
    else:
        monkeypatch.delenv("JINGLES_GH_TOKEN_FILE")
    assert gh_get.main([f"{P}/pulls/7"], transport) == gh_get.USAGE_EXIT
    assert sent == []  # never falls back to a token from the environment


@pytest.mark.parametrize(
    "argv",
    [
        [],
        [f"{P}/pulls/7", f"{P}/pulls/8"],
        # Method and body flags in any spelling, alone or alongside a valid path.
        ["-X", "POST", f"{P}/pulls/7/reviews"],
        [f"{P}/pulls/7/reviews", "--method=POST"],
        [f"{P}/pulls/7/reviews", "-f", "body=x"],
        ["-XPOST"],
        ["-iXPOST"],
        ["-ifbody=x"],
        ["-F", "event=APPROVE"],
        ["--input", "review.json"],
        ["--raw-field=body=x"],
        ["--paginate"],
        # Shapes that are not on the list.
        ["graphql"],
        [f"{P}/pulls/7/merge"],
        [f"{P}/pulls/7/reviews/1/events"],
        [f"{P}/hooks"],
        [f"{P}/actions/secrets"],
        [f"{P}/pulls"],
        [f"{P}/pulls/07"],
        [f"{P}/commits/main"],
        [f"{P}/check-runs/1/rerequest"],
        [f"{P}/check-runs/0"],
        [f"{P}/contents/a.go"],
        [f"{P}/contents/a.go?ref=main"],
        ["user"],
        [f"https://api.github.com/{P}/pulls/7"],
        [f"//evil.example/{P}/pulls/7"],
        # Traversal and encodings.
        [f"{P}/contents/../../../user?ref={SHA}"],
        [f"{P}/contents/a/./b?ref={SHA}"],
        [f"{P}/pulls/7/../merge"],
        [f"{P}/contents/a%2F..%2Fb?ref={SHA}"],
        [f"{P}/contents/%2e%2e/x?ref={SHA}"],
        [f"{P}/pulls/7\\..\\merge"],
        [f"{P}/pulls/7#frag"],
        [f"{P}/pulls/7 -X POST"],
        # Unwatched repos.
        ["repos/someone/else/pulls/7"],
        [f"repos/{REPO}x/pulls/7"],
        # Extra or repeated query keys.
        [f"{P}/pulls/7?method=POST"],
        [f"{P}/pulls/7?page=1&page=2"],
        [f"{P}/pulls/7?page=1&x=2"],
        [f"{P}/pulls/7?page=-1"],
        [f"{P}/pulls/7?"],
        [f"{P}/pulls/7?page=1?x=2"],
        [f"{P}/contents/a.go?ref={SHA}&page=1"],
        [f"{P}/contents/a.go?ref={SHA}&ref={SHA}"],
        [f"{P}/commits/{SHA}?ref={SHA}"],
    ],
)
def test_rejects_everything_else(
    sent: list[httpx.Request], transport: httpx.MockTransport, argv: list[str], capsys
) -> None:
    assert gh_get.main(argv, transport) == gh_get.USAGE_EXIT
    assert sent == []
    assert "usage" in capsys.readouterr().err


def test_http_error_exits_1(sent: list[httpx.Request]) -> None:
    transport = httpx.MockTransport(lambda _: httpx.Response(404, json={"message": "nope"}))
    assert gh_get.main([f"{P}/pulls/7"], transport) == 1


# --- issue agents (DESIGN.md 4.9) ----------------------------------------------------

UPSTREAM = "vllm-project/vllm"


@pytest.fixture
def issue_run(cfg: Config, monkeypatch: pytest.MonkeyPatch) -> Path:
    """An issue reviewer run: its kind and run id are set; returns the run dir."""
    monkeypatch.setenv("JINGLES_KIND", "issue_reviewer")
    monkeypatch.setenv("JINGLES_RUN_ID", "9")
    run_dir = cfg.cluster.run_dir(9)
    run_dir.mkdir(parents=True)
    return run_dir


def _github(sent: list[httpx.Request], private: set[str] = frozenset()) -> httpx.MockTransport:
    def handle(request: httpx.Request) -> httpx.Response:
        sent.append(request)
        repo = request.url.path.removeprefix("/repos/")
        return httpx.Response(200, json={"private": repo in private, "ok": True})

    return httpx.MockTransport(handle)


@pytest.mark.parametrize(
    "path",
    [
        f"{P}/issues/7/timeline?per_page=100",
        f"{P}/issues/comments/71234567890/reactions",
        f"{P}/commits?path=sim/workload/phased.go&since=2026-11-01T00:00:00Z",
        f"{P}/pulls?state=closed&per_page=20",
        f"{P}/contents/CONTRIBUTING.md",
        f"{P}/contents/docs?ref=main",
        f"repos/{REPO}",
        f"search/issues?q=repo:{REPO}+is:issue+phased",
    ],
)
def test_issue_runs_read_more_of_the_watched_repos_for_free(
    sent: list[httpx.Request], issue_run: Path, path: str
) -> None:
    assert gh_get.main([path], _github(sent)) == 0
    assert len(sent) == 1 and not (issue_run / "public-reads").exists()


@pytest.mark.parametrize(
    "q",
    [
        f"repo:{REPO}+repo:{UPSTREAM}+foo",  # GitHub ORs repo: qualifiers
        f"repo:{REPO}-evil+foo",
        "foo",
    ],
)
def test_searches_not_scoped_to_watched_repos_are_public(q: str) -> None:
    assert gh_get.check(f"search/code?q={q}", [REPO], RunKind.ISSUE_REVIEWER) == (None, "search")


def test_issue_runs_read_public_repos_within_a_budget(
    cfg: Config, sent: list[httpx.Request], issue_run: Path, monkeypatch: pytest.MonkeyPatch
) -> None:
    budget = cfg.issues.model_copy(update={"public_reads": 2})
    monkeypatch.setattr(gh_get, "load_config", lambda: cfg.model_copy(update={"issues": budget}))
    transport = _github(sent)
    assert gh_get.main([f"repos/{UPSTREAM}/contents/vllm/envs.py?ref=v0.11.0"], transport) == 0
    assert [r.url.path for r in sent] == [
        f"/repos/{UPSTREAM}",
        f"/repos/{UPSTREAM}/contents/vllm/envs.py",
    ]
    assert (
        gh_get.main(["search/code?q=CUDA_LAUNCH_BLOCKING+repo:vllm-project/vllm"], transport) == 0
    )
    assert gh_get.main([f"repos/{UPSTREAM}/issues/1"], transport) == gh_get.USAGE_EXIT
    assert len(sent) == 3  # the repo was checked once, and the third read was refused


def test_issue_runs_never_read_private_repos(sent: list[httpx.Request], issue_run: Path) -> None:
    transport = _github(sent, private={"someone/secret"})
    assert gh_get.main(["repos/someone/secret/contents/a.go"], transport) == gh_get.USAGE_EXIT
    assert [r.url.path for r in sent] == ["/repos/someone/secret"]


@pytest.mark.parametrize(
    "path",
    [
        f"{P}/issues/7/timeline",  # issue endpoints are for issue runs only
        f"{P}/commits?path=a.go",
        f"repos/{UPSTREAM}/contents/a.go?ref={SHA}",
        "search/code?q=x",
    ],
)
def test_pr_agents_keep_the_narrow_list(sent: list[httpx.Request], path: str) -> None:
    assert gh_get.main([path], _github(sent)) == gh_get.USAGE_EXIT
    assert sent == []


@pytest.mark.parametrize(
    "path",
    [
        f"{P}/issues/7/lock",
        f"{P}/commits?path=a.go&x=1",
        f"{P}/pulls?state=merged",
        "search/code?q=a%20b",
        "search/code",
        "user/repos",
        f"repos/{UPSTREAM}/actions/secrets",
    ],
)
def test_issue_runs_are_still_refused_other_shapes(
    sent: list[httpx.Request], issue_run: Path, path: str
) -> None:
    assert gh_get.main([path], _github(sent)) == gh_get.USAGE_EXIT
    assert sent == []
