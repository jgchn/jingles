#!/usr/bin/env python3
"""pr-branch-cleanup, a runtime: script agent: deletes a merged or closed PR's head branch.

The grant keeps only PRs (anyone's) from a branch in the repo itself, and its closed-head scope
checks again on the delete what this script checks first: the PR is not open, the branch
is its head branch and not the default branch, it still points at the PR's last head
(nothing pushed after the close is lost), and no open PR uses it as head or base. The api-proxy
client comes from assigner.py, which sits beside this file in the agents ConfigMap. The
last line on stdout is the result line:

    CLEANUP: DELETED (<branch>)
    CLEANUP: KEPT (<why>)
    CLEANUP: GONE (<branch> was already deleted)

When a read fails it exits 1 with the reason on stderr, and the engine runs it again later.
"""

import importlib.util
import json
import os
import re
import sys
from pathlib import Path
from typing import Any


def _load_assigner() -> Any:
    """assigner.py, for its api-proxy client and errors."""
    path = Path(__file__).with_name("assigner.py")
    spec = importlib.util.spec_from_file_location("assigner", path)
    assert spec and spec.loader
    module = importlib.util.module_from_spec(spec)
    sys.modules["assigner"] = module  # dataclasses look their module up
    spec.loader.exec_module(module)
    return module


asg = _load_assigner()
ScriptError, GitHubError = asg.ScriptError, asg.GitHubError

RESULT_KEY = "CLEANUP"
# api-proxy passes only plain path segments, so a branch named otherwise can't be deleted.
PLAIN_BRANCH = re.compile(r"^[A-Za-z0-9_.-]+(/[A-Za-z0-9_.-]+)*$")


def log(message: str) -> None:
    print(f"pr-branch-cleanup: {message}", file=sys.stderr)


def result_line(end: str, detail: str) -> str:
    return f"{RESULT_KEY}: {end} ({asg.one_line(detail)})"


def subject(environ: dict[str, str]) -> tuple[str, int]:
    """The run's repo and PR number, from $JINGLES_RUN_CONTEXT."""
    path = environ.get("JINGLES_RUN_CONTEXT") or ""
    try:
        ctx = json.loads(Path(path).read_text())
    except (OSError, ValueError) as e:
        raise ScriptError(f"cannot read the run context {path!r}: {e}") from e
    if not isinstance(ctx, dict) or ctx.get("kind") != "pr":
        raise ScriptError("the run context names no PR")
    repo, number = asg.github_ref(ctx.get("subject"))
    if not repo:
        raise ScriptError("the run context names no PR")
    return repo, number


def users(prs: list[dict[str, Any]], repo: str, branch: str) -> list[int]:
    """The open PRs that have branch as their head (in repo) or their base."""
    return [
        int(p["number"])
        for p in prs
        if (p.get("base") or {}).get("ref") == branch
        or (
            (p.get("head") or {}).get("ref") == branch
            and ((p.get("head") or {}).get("repo") or {}).get("full_name") == repo
        )
    ]


def run(environ: dict[str, str]) -> str:
    """Delete the run's PR's head branch, or say why not, and return the result line."""
    repo, number = subject(environ)
    proxy = asg.Proxy.from_environ(environ)
    pr = proxy.get(proxy.gh(f"/repos/{repo}/pulls/{number}"))
    head = pr.get("head") or {}
    branch, sha = str(head.get("ref") or ""), str(head.get("sha") or "")
    if pr.get("state") == "open":
        return result_line("KEPT", "The PR is open again.")
    if (head.get("repo") or {}).get("full_name") != repo:
        return result_line("KEPT", "Its branch is not in the repo (a fork, or deleted with it).")
    default = (proxy.get(proxy.gh(f"/repos/{repo}")) or {}).get("default_branch")
    if branch == default:
        return result_line("KEPT", f"{branch} is the default branch.")

    if not PLAIN_BRANCH.match(branch) or any(s in (".", "..") for s in branch.split("/")):
        return result_line("KEPT", f"api-proxy can't name the branch {branch!r} in a path.")

    try:
        tip = proxy.get(proxy.gh(f"/repos/{repo}/git/ref/heads/{branch}"))
    except GitHubError as e:
        if e.status == 404 and not e.refused:
            return result_line("GONE", f"{branch} was already deleted.")
        raise
    if ((tip or {}).get("object") or {}).get("sha") != sha:
        return result_line("KEPT", f"{branch} has commits pushed after the PR closed.")
    open_prs = proxy.get_all(proxy.gh(f"/repos/{repo}/pulls"), {"state": "open", "per_page": 100})
    if others := users(open_prs, repo, branch):
        return result_line("KEPT", f"{branch} is used by open PR #{others[0]}.")

    try:
        proxy.call("DELETE", proxy.gh(f"/repos/{repo}/git/refs/heads/{branch}"))
    except GitHubError as e:
        if e.refused:  # the grant's closed-head scope said no, a final answer
            return result_line("KEPT", f"api-proxy refused the delete: {e}")
        if e.status == 422:  # protected, or deleted meanwhile
            return result_line("KEPT", f"GitHub would not delete {branch}: {e}")
        raise
    return result_line("DELETED", branch)


def main() -> int:
    try:
        line = run(dict(os.environ))
    except (ScriptError, GitHubError) as e:
        log(f"no cleanup yet: {e}")
        return 1
    print(line)
    return 0


if __name__ == "__main__":
    sys.exit(main())
