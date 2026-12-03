"""`jingles-gh-get API_PATH` (owner: jobs). DESIGN.md 8.

The agent's only way to call the GitHub API: one GET of a read endpoint of a watched
repo, authenticated with the read-only token in the file $JINGLES_GH_TOKEN_FILE (agent_run
writes it; claude's env holds no GitHub token). Prints the response body. Exits 2 on any
argument it does not accept, 1 on HTTP errors.
"""

import os
import re
import sys
from pathlib import Path

import httpx

from jingles.config import load_config
from jingles.jobs import ENV_GH_TOKEN_FILE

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
# (route, allowed query parameter, whether that parameter is required)
_SHAPES = (
    (re.compile(_PAGED), r"(?:page|per_page)=[0-9]{1,4}", False),
    (re.compile(rf"{_PREFIX}contents(?:/{_NAME})+"), rf"ref={_SHA}", True),
)


def validate(path: str, repos: list[str]) -> str | None:
    """Return why path is not an allowed read endpoint, or None if it is."""
    if re.search(r"[^A-Za-z0-9_./?=&-]", path):  # no %, backslash, #, or whitespace
        return "unexpected characters"
    route, _, query = path.partition("?")
    if "?" in path and not query:
        return "empty query"
    if any(seg in (".", "..") for seg in route.split("/")):
        return "path traversal"
    params = query.split("&") if query else []
    keys = [p.partition("=")[0] for p in params]
    for shape, param, required in _SHAPES:
        if not (m := shape.fullmatch(route)):
            continue
        if m["repo"] not in repos:
            return f"repo {m['repo']} is not watched"
        if len(set(keys)) != len(keys) or not all(re.fullmatch(param, p) for p in params):
            return "unsupported query"
        if required and not params:
            return "missing ?ref=SHA"
        return None
    return "not an allowed endpoint"


def fetch(path: str, token: str, transport: httpx.BaseTransport | None = None):
    headers = {
        "Accept": "application/vnd.github+json",
        "X-GitHub-Api-Version": "2022-11-28",
        "Authorization": f"Bearer {token}",
    }
    with httpx.Client(base_url=API_URL, transport=transport, timeout=30) as client:
        return client.get("/" + path.lstrip("/"), headers=headers)


def main(argv: list[str] | None = None, transport: httpx.BaseTransport | None = None) -> int:
    args = sys.argv[1:] if argv is None else argv
    if len(args) != 1:
        print(USAGE, file=sys.stderr)
        return USAGE_EXIT
    if reason := validate(args[0], load_config().repos):
        print(f"jingles-gh-get: rejected ({reason}). {USAGE}", file=sys.stderr)
        return USAGE_EXIT
    try:
        token = Path(os.environ[ENV_GH_TOKEN_FILE]).read_text().strip()
    except (KeyError, OSError) as e:
        print(f"jingles-gh-get: no read token (${ENV_GH_TOKEN_FILE}): {e}", file=sys.stderr)
        return USAGE_EXIT
    try:
        resp = fetch(args[0], token, transport)
    except httpx.HTTPError as e:
        print(f"jingles-gh-get: {e}", file=sys.stderr)
        return 1
    print(resp.text)
    if resp.is_error:
        print(f"jingles-gh-get: HTTP {resp.status_code}", file=sys.stderr)
        return 1
    return 0
