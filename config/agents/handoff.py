#!/usr/bin/env python3
"""pr-handoff, a runtime: script agent: hands the issue implementer's draft PR to people.

DESIGN.md 4.9, as the Python controller's handoff.py did it. The reviewer hands this agent my PRs it
found READY, and the grant keeps only the implementer's drafts. Once CI is green (or
absent) and GitHub reports no conflict, it marks the draft ready for review and requests up
to issues.reviewers people, chosen from evidence rather than by a model: CODEOWNERS users of
the changed paths, then the authors of the lines it changes, then the issue's author; never
me or a bot. A person GitHub won't request (not a collaborator) is skipped. Each head is
handed off once (a state record at the head, written once the draft is marked ready, so
a rerun cut short after that finishes the requests). The evidence comes from assigner.py, which
sits beside this file in the agents ConfigMap. The last line on stdout is the result line:

    HANDOFF: READY_FOR_REVIEW (<who was requested>)
    HANDOFF: NOT_CANDIDATE (<why not>)

When it cannot decide yet (CI still running, mergeable unknown, a read failed) it exits 1
with the reason on stderr, and the engine runs it again later.
"""

import importlib.util
import json
import os
import re
import sys
from datetime import UTC, datetime
from pathlib import Path
from typing import Any


def _load_assigner() -> Any:
    """assigner.py, for its api-proxy client, git, and reviewer evidence."""
    path = Path(__file__).with_name("assigner.py")
    spec = importlib.util.spec_from_file_location("assigner", path)
    assert spec and spec.loader
    module = importlib.util.module_from_spec(spec)
    sys.modules["assigner"] = module  # dataclasses look their module up
    spec.loader.exec_module(module)
    return module


asg = _load_assigner()
ScriptError, GitHubError, GitError = asg.ScriptError, asg.GitHubError, asg.GitError

RESULT_KEY = "HANDOFF"
BRANCH = re.compile(r"^jingles/issue-([1-9][0-9]{0,9})$")
MARKER = "<!-- issue-implementer"
READY_MUTATION = (
    "mutation($id: ID!) { markPullRequestReadyForReview(input: {pullRequestId: $id}) "
    "{ pullRequest { isDraft } } }"
)


def log(message: str) -> None:
    print(f"pr-handoff: {message}", file=sys.stderr)


def result_line(end: str, detail: str) -> str:
    return f"{RESULT_KEY}: {end} ({asg.one_line(detail)})"


def why_not(raw: dict[str, Any], owner: str, repo: str) -> str | None:
    """Why the PR is not the implementer's open draft of mine, or None when it is."""
    head = raw.get("head") or {}
    if raw.get("state") != "open" or not raw.get("draft"):
        return "It is not an open draft."
    if str((raw.get("user") or {}).get("login", "")).lower() != owner.lower():
        return "It is not my PR."
    if not BRANCH.match(head.get("ref") or "") or (head.get("repo") or {}).get("full_name") != repo:
        return "It is not from the implementer's branch."
    if MARKER not in (raw.get("body") or ""):
        return "The implementer did not open it."
    return None


def candidates(ev: Any, issue_author: str | None) -> list[str]:
    """CODEOWNERS users of the changed paths, then the authors of the lines it changes,
    most lines first, then the issue's author: lowercased, never me, a team, a bot, or an
    unresolved email. Empty but for the issue's author when the mirror can't tell."""
    owners: list[str] = []
    authors: list[str] = []
    try:
        head = ev._head()
        ev.base = ev.git("merge-base", f"refs/heads/{ev.pr.base_ref}", head)
        ev.head = head
        files = asg.changed_files(ev.git, ev.base, head)
        diff = ev.git.run(*asg.DIFF, "-U0", ev.base, head)
    except GitError as e:
        log(f"{e}")
        files, diff = None, ""
    if files is not None:
        for name in asg.CODEOWNERS_PATHS:
            if ev.git.ok("cat-file", "-e", f"{ev.base}:{name}"):
                rules = asg.parse_codeowners(ev.git("show", f"{ev.base}:{name}"))
                for path in (p for f in files for p in f.paths):
                    match = next((o for rx, o in reversed(rules) if rx.fullmatch(path)), ())
                    owners += [o[1:].lower() for o in match if o.startswith("@") and "/" not in o]
                break
        blame = ev._signal(lambda: ev._blame(files, diff))
        authors = [a for a, _ in blame["top_other_authors"]] if isinstance(blame, dict) else []
    found = owners + authors + ([issue_author.lower()] if issue_author else [])
    return [
        c
        for c in dict.fromkeys(found)
        if c != ev.me and not c.startswith("<") and not c.endswith("[bot]") and c != "ghost"
    ]


def run(environ: dict[str, str], now: datetime | None = None) -> str:
    """Hand the run's PR off, or say why not, and return the result line."""
    now = now or datetime.now(UTC)
    env = asg.run_env(environ)
    s = asg.load_settings(env.config)
    issues = env.config.get("issues") or {}
    if issues.get("hand_off") is False:
        return result_line("NOT_CANDIDATE", "issues.hand_off is off.")
    limit = int(issues.get("reviewers", 2))
    ctx = json.loads(Path(environ["JINGLES_RUN_CONTEXT"]).read_text())
    proxy = asg.Proxy.from_environ(environ)
    raw = proxy.get(proxy.gh(f"/repos/{env.repo}/pulls/{env.number}"))
    head = (raw.get("head") or {}).get("sha") or ""
    done = proxy.state_get(head) if head == ctx.get("version") else None
    if done is not None and done.get("end"):  # a rerun on a head handed off says the same
        return result_line(str(done.get("end")), str(done.get("detail", "")))
    if done is None:
        if reason := why_not(raw, s.owner, env.repo):
            return result_line("NOT_CANDIDATE", reason)
        if head != ctx.get("version"):
            return result_line("NOT_CANDIDATE", "The head moved since the READY review.")
        who = mark_ready(proxy, env, raw, s, ctx, now)
    else:  # marked ready by a run cut short before its requests
        who = [str(c) for c in done.get("candidates") or []]
    requested = request_reviewers(proxy, env, who, limit)
    names = ", ".join(f"@{r}" for r in requested) or "nobody (no candidate GitHub would request)"
    detail = f"Marked the draft PR ready for review and requested {names}."
    proxy.state_put(head, {"end": "READY_FOR_REVIEW", "detail": detail, "requested": requested,
                           "candidates": who, "decided_at": now.isoformat()})  # fmt: skip
    return result_line("READY_FOR_REVIEW", detail)


def mark_ready(
    proxy: Any, env: Any, raw: dict[str, Any], s: Any, ctx: dict[str, Any], now: datetime
) -> list[str]:
    """Choose the reviewers, mark the draft ready, and record that with them; returns them."""
    head = raw["head"]["sha"]
    ci = ((ctx.get("snapshot") or {}).get("ci") or {}).get("state")
    if ci not in ("success", "none") or raw.get("mergeable") is not True:
        raise ScriptError(f"CI is {ci} and mergeable is {raw.get('mergeable')}; try later")

    issue_number = int(BRANCH.match(raw["head"]["ref"])[1])
    try:
        issue = proxy.get(proxy.gh(f"/repos/{env.repo}/issues/{issue_number}"))
        issue_author = (issue.get("user") or {}).get("login")
    except GitHubError as e:
        log(f"no issue author: {e}")
        issue_author = None
    github = asg.GitHub(proxy, env.repo, env.number, s.owner)
    cache = asg.Cache(proxy, env.repo)
    ev = asg.Evidence(s, github, cache, asg.Git(env.mirror), github.pr(), (), now)
    try:
        who = candidates(ev, issue_author)
    finally:
        cache.save()

    try:
        data = proxy.graphql(READY_MUTATION, {"id": raw["node_id"]})
    except GitHubError as e:
        raise ScriptError(f"marking it ready for review failed: {e}") from e
    pull = (data.get("markPullRequestReadyForReview") or {}).get("pullRequest") or {}
    if pull.get("isDraft") is not False:
        raise ScriptError("marking it ready for review failed: GitHub still has it as a draft")
    proxy.state_put(head, {"marked_ready": True, "candidates": who, "at": now.isoformat()})
    return who


def request_reviewers(proxy: Any, env: Any, who: list[str], limit: int) -> list[str]:
    """Request up to limit of who, one at a time, skipping anyone GitHub won't request."""
    requested: list[str] = []
    for login in who:
        if len(requested) >= limit:
            break
        try:
            proxy.post(
                proxy.gh(f"/repos/{env.repo}/pulls/{env.number}/requested_reviewers"),
                {"reviewers": [login]},
            )
        except GitHubError as e:  # 422: not a collaborator GitHub can request
            log(f"can't request {login}: {e}")
            continue
        requested.append(login)
    return requested


def main() -> int:
    try:
        line = run(dict(os.environ))
    except (ScriptError, GitHubError) as e:
        log(f"no hand-off yet: {e}")
        return 1
    print(line)
    return 0


if __name__ == "__main__":
    sys.exit(main())
