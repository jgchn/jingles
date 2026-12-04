"""`jingles-gh-get API_PATH` (owner: jobs). DESIGN.md 4.9 and 8.

The agent's only way to call the GitHub API: one GET of a read endpoint, authenticated
with the read-only token in the file $JINGLES_GH_TOKEN_FILE (agent_run writes it; claude's
env holds no GitHub token). Prints the response body. Exits 2 on any argument it does not
accept, 1 on HTTP errors.

PR agents read a few endpoints of the watched repos only. Issue agents ($JINGLES_KIND an
issue kind) also read issue timelines and reactions, lists of commits, PRs, and issues,
contents at any ref, and search, and may read those of any public repo: to judge an issue
that depends on code elsewhere (vLLM, say) and to see who owns it. Reads outside the
watched repos, and searches that aren't scoped to one of them, count against
issues.public_reads per run (the count lives in the run dir), and a repo outside the
watched ones is read only once GitHub says it is public.
"""

import json
import os
import re
import sys
from pathlib import Path

import httpx

from jingles.config import Config, load_config
from jingles.jobs import ENV_GH_TOKEN_FILE, ENV_KIND, ENV_RUN_ID, PUBLIC_READS_FILE
from jingles.types import ISSUE_KINDS, RunKind

API_URL = "https://api.github.com"
USAGE_EXIT = 2
USAGE = (
    "usage: jingles-gh-get repos/OWNER/REPO/(pulls|issues|commits|check-runs|contents)/...[?page=N]"
)

_NAME = r"[A-Za-z0-9_.-]+"
_NUM = r"[1-9][0-9]{0,9}"
_ID = r"[1-9][0-9]{0,19}"  # check run ids are past 10 digits
_SHA = r"[0-9a-f]{7,40}"
_PREFIX = rf"/?repos/(?P<repo>{_NAME}/{_NAME})/"
_PAGED = (
    rf"{_PREFIX}(?:pulls/{_NUM}(?:/files|/comments|/reviews)?"
    rf"|issues/{_NUM}(?:/comments)?|commits/{_SHA}(?:/check-runs)?"
    rf"|check-runs/{_ID}(?:/annotations)?)"
)
_PAGE = {"page": r"[0-9]{1,4}", "per_page": r"[0-9]{1,3}"}
# (route, allowed query parameters by name, the required ones)
_Shape = tuple[re.Pattern[str], dict[str, str], frozenset[str]]
_PR_SHAPES: tuple[_Shape, ...] = (
    (re.compile(_PAGED), _PAGE, frozenset()),
    (re.compile(rf"{_PREFIX}contents(?:/{_NAME})+"), {"ref": _SHA}, frozenset({"ref"})),
)
_REF = r"[A-Za-z0-9_.-]+(?:/[A-Za-z0-9_.-]+)*"
_DATE = r"[0-9]{4}-[0-9]{2}-[0-9]{2}(?:T[0-9]{2}:[0-9]{2}:[0-9]{2}Z)?"
_ISSUE_SHAPES: tuple[_Shape, ...] = (
    (re.compile(_PAGED), _PAGE, frozenset()),
    (
        re.compile(rf"{_PREFIX}issues/(?:{_NUM}/(?:timeline|reactions)|comments/{_ID}/reactions)"),
        _PAGE,
        frozenset(),
    ),
    (re.compile(rf"{_PREFIX}contents(?:/{_NAME})*"), {"ref": _REF}, frozenset()),
    (
        re.compile(rf"{_PREFIX}commits"),
        {**_PAGE, "path": _REF, "sha": _REF, "since": _DATE, "until": _DATE, "author": _NAME},
        frozenset(),
    ),
    (
        re.compile(rf"{_PREFIX}(?:pulls|issues)"),
        {
            **_PAGE,
            "state": r"open|closed|all",
            "sort": r"created|updated|popularity|long-running|comments",
            "direction": r"asc|desc",
            "base": _REF,
            "labels": r"[A-Za-z0-9_.:,+-]+",
            "since": _DATE,
        },
        frozenset(),
    ),
    (re.compile(rf"/?repos/(?P<repo>{_NAME}/{_NAME})"), {}, frozenset()),
    (
        re.compile(r"/?search/(?:issues|code|commits)"),
        {**_PAGE, "q": r"[A-Za-z0-9_./:+,\"-]{1,256}", "sort": r"[a-z-]+", "order": r"asc|desc"},
        frozenset({"q"}),
    ),
)


def _kind() -> RunKind | None:
    try:
        return RunKind(os.environ.get(ENV_KIND, ""))
    except ValueError:
        return None


def check(path: str, repos: list[str], kind: RunKind | None = None) -> tuple[str | None, str]:
    """(why path is not an allowed read endpoint for kind, or None; the public repo or
    search it reads outside the watched repos, or "" when it reads a watched repo only)."""
    issue = kind in ISSUE_KINDS
    allowed = r"[^A-Za-z0-9_./?=&:+,\"-]" if issue else r"[^A-Za-z0-9_./?=&-]"
    if re.search(allowed, path):  # no %, backslash, #, or whitespace
        return "unexpected characters", ""
    route, _, query = path.partition("?")
    if "?" in path and not query:
        return "empty query", ""
    if any(seg in (".", "..") for seg in route.split("/")):
        return "path traversal", ""
    params = [p.partition("=") for p in query.split("&")] if query else []
    keys = [k for k, _, _ in params]
    for shape, allowed_params, required in _ISSUE_SHAPES if issue else _PR_SHAPES:
        if not (m := shape.fullmatch(route)):
            continue
        if len(set(keys)) != len(keys) or not all(
            k in allowed_params and re.fullmatch(allowed_params[k], v) for k, _, v in params
        ):
            return "unsupported query", ""
        if missing := required - set(keys):
            return f"missing ?{'&'.join(sorted(missing))}=", ""
        repo = m.groupdict().get("repo")
        if repo is None:  # search: public unless scoped to a watched repo
            q = dict((k, v) for k, _, v in params)["q"]
            scopes = {s.lower() for s in re.findall(r"(?i)repo:([^+\s]+)", q)}
            scoped = bool(scopes) and scopes <= {r.lower() for r in repos}
            return None, "" if scoped else "search"
        if repo in repos:
            return None, ""
        if not issue:
            return f"repo {repo} is not watched", ""
        return None, repo
    return "not an allowed endpoint", ""


def validate(path: str, repos: list[str], kind: RunKind | None = None) -> str | None:
    """Return why path is not an allowed read endpoint, or None if it is."""
    return check(path, repos, kind)[0]


def fetch(path: str, token: str, transport: httpx.BaseTransport | None = None):
    headers = {
        "Accept": "application/vnd.github+json",
        "X-GitHub-Api-Version": "2022-11-28",
        "Authorization": f"Bearer {token}",
    }
    with httpx.Client(base_url=API_URL, transport=transport, timeout=30) as client:
        return client.get("/" + path.lstrip("/"), headers=headers)


def _public_read(
    cfg: Config, public: str, token: str, transport: httpx.BaseTransport | None
) -> str | None:
    """Count one read outside the watched repos against the run's budget; returns why it
    is refused (over budget, or a repo GitHub doesn't show as public), or None."""
    try:
        state_file = cfg.cluster.run_dir(int(os.environ[ENV_RUN_ID])) / PUBLIC_READS_FILE
    except (KeyError, ValueError):
        return f"no ${ENV_RUN_ID} to count public reads against"
    try:
        state = json.loads(state_file.read_text())
    except (OSError, ValueError):
        state = {"count": 0, "public": []}
    if state["count"] >= cfg.issues.public_reads:
        return f"used this run's {cfg.issues.public_reads} reads outside the watched repos"
    if public != "search" and public not in state["public"]:
        resp = fetch(f"repos/{public}", token, transport)
        if resp.is_error or resp.json().get("private") is not False:
            return f"repo {public} is not watched and not public"
        state["public"].append(public)
    state["count"] += 1
    state_file.write_text(json.dumps(state))
    return None


def main(argv: list[str] | None = None, transport: httpx.BaseTransport | None = None) -> int:
    args = sys.argv[1:] if argv is None else argv
    if len(args) != 1:
        print(USAGE, file=sys.stderr)
        return USAGE_EXIT
    cfg = load_config()
    reason, public = check(args[0], cfg.repos, _kind())
    if reason:
        print(f"jingles-gh-get: rejected ({reason}). {USAGE}", file=sys.stderr)
        return USAGE_EXIT
    try:
        token = Path(os.environ[ENV_GH_TOKEN_FILE]).read_text().strip()
    except (KeyError, OSError) as e:
        print(f"jingles-gh-get: no read token (${ENV_GH_TOKEN_FILE}): {e}", file=sys.stderr)
        return USAGE_EXIT
    try:
        if public and (reason := _public_read(cfg, public, token, transport)):
            print(f"jingles-gh-get: rejected ({reason})", file=sys.stderr)
            return USAGE_EXIT
        resp = fetch(args[0], token, transport)
    except httpx.HTTPError as e:
        print(f"jingles-gh-get: {e}", file=sys.stderr)
        return 1
    print(resp.text)
    if resp.is_error:
        print(f"jingles-gh-get: HTTP {resp.status_code}", file=sys.stderr)
        return 1
    return 0
