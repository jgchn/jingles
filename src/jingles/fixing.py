"""Carrying out a fixer run's work on GitHub (DESIGN.md 4.4 and 8).

The fixer never holds a token that can write. It commits in its own worktree with
jingles-git and writes its replies to $FIX_OUT; agent_run bundles the new commits into the
run dir. When the run finishes, the controller (the only holder of the read/write token)
does the rest here, in this order:

1. Push. The bundle is untrusted input: it is fetched into the controller's mirror with
   fsck on, under a temporary ref, and pushed only if its tip is the commit agent_run
   reported and descends from the PR head the run started from, which must still be the
   PR head on GitHub, on a branch of the watched repo itself (not a fork), and if each
   new commit's message passes commit_policy (the trailers prcheck X20 refuses). The push
   is a plain fast-forward to refs/heads/<head_ref>: never a force-push, so a commit that
   reached GitHub can't be taken back, and a bad one would fail CI on every later head.
2. Replies and the PR comment, each through strip_comments with a hidden marker naming
   the run and reply as its last line. Ones whose marker GitHub already shows are skipped,
   so applying the same run again (after a crash) never posts twice.
3. A re-run of CI's failed jobs, when the fixer asks for it, nothing was pushed, and
   fixer.rerun_flaky_once allows it; GitHub's run_attempt keeps it to once per head.

A fixer that says CONTINUE but pushed, replied, and re-ran nothing would loop the
reviewer and fixer for nothing, so its outcome becomes BLOCKED.
"""

import logging
import os
import re
import subprocess
from dataclasses import dataclass, replace
from pathlib import Path

from jingles.config import Config
from jingles.db import RunRecord
from jingles.github import GitHubError
from jingles.jobs import BUNDLE_FILE, CI_LOGS_DIR, GIT_AUTH_ENV
from jingles.jobs.mirror import CAPPED_GIT, GIT_TIMEOUT_S, LOW_MEMORY_GIT
from jingles.posting import strip_comments
from jingles.types import FixPayload, GitHubAPI, Outcome, PRSnapshot, RunKind, RunResult

log = logging.getLogger(__name__)

MAX_BUNDLE_BYTES = 100 << 20
PUSH_URL = "https://github.com/{repo}.git"  # the controller's token authenticates the push
NO_CHANGE = "the fixer changed nothing"
_LOG_NAME_CHARS = frozenset("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-")
# commit_policy, as inference-sim's prcheck (substrate/tools/prcheck/commits.go) has them.
_TRAILER = re.compile(r"^([A-Za-z][A-Za-z-]*):\s*(.*)$")
_TOOL = re.compile(
    r"\b(claude|copilot|chatgpt|gpt-?\d|codex|cursor|gemini|aider|devin|anthropic|openai|bot)\b",
    re.IGNORECASE,
)
_PERSON = re.compile(r"^[^<>]+ <[^<>@\s]+@[^<>\s]+>$")


class FixError(Exception):
    """The fix can't be applied as is (a bad bundle, a fork, a refused push)."""


class PRMoved(FixError):
    """The PR closed or got a new head during the run: expected now and then, and the
    poller's next look at the PR starts what comes next, so nobody is alerted."""


@dataclass(frozen=True)
class Applied:
    """apply_fix's outcome: the run's result as it now stands, and what reached GitHub."""

    result: RunResult
    pushed_sha: str | None = None
    replies: int = 0  # replies and the PR comment posted
    reruns: int = 0
    alert: str | None = None  # why the fix failed, when it is worth a Slack alert


def reply_marker(run_id: int, index: int) -> str:
    return f"<!-- pr-fixer run={run_id} reply={index} -->"


def comment_marker(run_id: int) -> str:
    return f"<!-- pr-fixer run={run_id} -->"


def marked(text: str, marker: str) -> str:
    """text with every HTML comment stripped, then marker as its last line."""
    return f"{strip_comments(text).strip()}\n\n{marker}"


def apply_fix(
    cfg: Config, github: GitHubAPI, token: str, run: RunRecord, result: RunResult
) -> Applied:
    """Push, reply, and re-run for a finished fixer run (module docstring). run.head_sha is
    the commit agent_run checked out. A failure to push fails the run; a reply GitHub
    refuses is logged and skipped, since the push it describes already happened."""
    if run.kind != RunKind.FIXER or not result.ok:
        return Applied(result)
    fix = result.fix or FixPayload()
    try:
        snap = github.get_pr(run.repo, run.number)
        if snap.gh_state != "open":
            raise PRMoved(f"the PR is {snap.gh_state}")
        pushed = None
        if result.fix_commit:
            pushed = _push(cfg, token, run, result.fix_commit, snap)
        replies = _post_replies(github, run, fix, snap)
        reruns = 0
        if fix.rerun_failed and pushed is None and cfg.fixer.rerun_flaky_once:
            reruns = github.rerun_failed_jobs(run.repo, snap.head_sha)
    except (FixError, GitHubError, subprocess.SubprocessError, OSError) as e:
        log.warning("applying fixer run %s failed: %s", run.id, e)
        error = f"applying the fix failed: {e}"
        alert = None if isinstance(e, PRMoved) else f"{run.repo}#{run.number}: {error}"
        return Applied(replace(result, ok=False, error=error), alert=alert)
    if result.outcome == Outcome.CONTINUE and not (pushed or replies or reruns):
        line = f"STATUS: BLOCKED ({NO_CHANGE})"
        result = replace(result, outcome=Outcome.BLOCKED, detail=NO_CHANGE, result_line=line)
    return Applied(result, pushed, replies, reruns)


def commit_policy(message: str) -> list[str]:
    """What is wrong with a commit message's trailers, per prcheck X20: a Co-authored-by
    naming a tool, a Signed-off-by that isn't a person, more than one Assisted-by line, or
    an empty one. The trailers are the last paragraph, when every line of it is a
    "Key: value" line."""
    paras = message.replace("\r\n", "\n").rstrip("\n").split("\n\n")
    matches = [_TRAILER.match(line) for line in paras[-1].split("\n")] if len(paras) > 1 else []
    trailers = [(m[1].lower(), m[2].strip()) for m in matches] if all(matches) else []
    bad = [
        f"Co-authored-by: {value} names a tool"
        for key, value in trailers
        if key == "co-authored-by" and _TOOL.search(value)
    ]
    bad += [
        f"Signed-off-by: {value} is not a person"
        for key, value in trailers
        if key == "signed-off-by" and (_TOOL.search(value) or not _PERSON.match(value))
    ]
    assisted = [value for key, value in trailers if key == "assisted-by"]
    if len(assisted) > 1:
        bad.append(f"{len(assisted)} Assisted-by lines")
    if "" in assisted:
        bad.append("an empty Assisted-by line")
    return bad


def write_ci_logs(github: GitHubAPI, repo: str, head_sha: str, run_dir: Path) -> int:
    """Before a fixer run: save each failed CI job's log tail as run_dir/ci-logs/<job>.log,
    since the agent can't reach the log storage itself. Returns how many were written."""
    logs = github.failed_job_logs(repo, head_sha)
    if not logs:
        return 0
    out = run_dir / CI_LOGS_DIR
    out.mkdir(parents=True, exist_ok=True)
    for name, text in logs.items():
        safe = "".join(c if c in _LOG_NAME_CHARS else "_" for c in name).strip("._")[:100]
        (out / f"{safe or 'job'}.log").write_text(text)
    return len(logs)


# --- internals ---------------------------------------------------------------------


def _git(mirror: Path, *args: str, token: str | None = None) -> str:
    env = {**os.environ, "GIT_TERMINAL_PROMPT": "0"}
    if token:
        env.update({**GIT_AUTH_ENV, "GH_TOKEN": token})
    cmd = [*CAPPED_GIT, "git", "-C", str(mirror), "-c", "core.hooksPath=/dev/null", *LOW_MEMORY_GIT]
    out = subprocess.run(
        [*cmd, *args],
        check=False,
        capture_output=True,
        text=True,
        env=env,
        stdin=subprocess.DEVNULL,
        timeout=GIT_TIMEOUT_S,
    )
    if out.returncode:
        raise FixError(f"git {args[0]}: {out.stderr.strip()[-500:]}")
    return out.stdout.strip()


def _push(cfg: Config, token: str, run: RunRecord, commit: str, snap: PRSnapshot) -> str:
    """Check the run's bundle and fast-forward the PR branch to commit; returns commit."""
    if snap.head_sha != run.head_sha:
        raise PRMoved(f"the PR head moved to {snap.head_sha[:7]} during the run")
    if snap.head_repo != run.repo or not snap.head_ref:
        raise FixError("the PR branch is not in the repo itself (a fork?)")
    bundle = cfg.cluster.run_dir(run.id) / BUNDLE_FILE
    if not bundle.is_file():
        raise FixError(f"{BUNDLE_FILE} is missing")
    if bundle.stat().st_size > MAX_BUNDLE_BYTES:
        raise FixError(f"{BUNDLE_FILE} is larger than {MAX_BUNDLE_BYTES} bytes")
    mirror = cfg.cluster.mirror_dir(run.repo)
    ref = f"refs/jingles/fix/{run.id}"
    try:
        _git(mirror, "-c", "fetch.fsckObjects=true", "fetch", "-q", str(bundle), f"+HEAD:{ref}")
        if _git(mirror, "rev-parse", "--verify", f"{ref}^{{commit}}") != commit:
            raise FixError(f"{BUNDLE_FILE} does not end at {commit[:7]}")
        try:
            _git(mirror, "merge-base", "--is-ancestor", run.head_sha, ref)
        except FixError:
            raise FixError(f"{commit[:7]} does not descend from {run.head_sha[:7]}") from None
        _check_messages(mirror, ref, run.head_sha, snap.base_ref)
        url = PUSH_URL.format(repo=run.repo)
        _git(mirror, "push", "-q", url, f"{ref}:refs/heads/{snap.head_ref}", token=token)
    finally:
        try:
            _git(mirror, "update-ref", "-d", ref)
        except FixError:
            log.warning("could not delete %s in %s", ref, mirror)
    log.info("pushed %s to %s:%s for run %s", commit[:7], run.repo, snap.head_ref, run.id)
    return commit


def push_new_branch(
    cfg: Config, token: str, run: RunRecord, commit: str, base_ref: str, branch: str
) -> str:
    """For the issue implementer (DESIGN.md 4.9): check the run's bundle as _push does, then
    push commit to branch, which must not exist yet, so nothing on GitHub is ever moved or
    overwritten. run.head_sha is the base branch tip the run checked out. Returns commit."""
    bundle = cfg.cluster.run_dir(run.id) / BUNDLE_FILE
    if not bundle.is_file():
        raise FixError(f"{BUNDLE_FILE} is missing")
    if bundle.stat().st_size > MAX_BUNDLE_BYTES:
        raise FixError(f"{BUNDLE_FILE} is larger than {MAX_BUNDLE_BYTES} bytes")
    mirror = cfg.cluster.mirror_dir(run.repo)
    ref = f"refs/jingles/impl/{run.id}"
    try:
        _git(mirror, "-c", "fetch.fsckObjects=true", "fetch", "-q", str(bundle), f"+HEAD:{ref}")
        if _git(mirror, "rev-parse", "--verify", f"{ref}^{{commit}}") != commit:
            raise FixError(f"{BUNDLE_FILE} does not end at {commit[:7]}")
        try:
            _git(mirror, "merge-base", "--is-ancestor", run.head_sha, ref)
        except FixError:
            raise FixError(f"{commit[:7]} does not descend from {run.head_sha[:7]}") from None
        _check_messages(mirror, ref, run.head_sha, base_ref)
        # --force-with-lease=<ref>: (empty expected value) refuses if the branch exists.
        url = PUSH_URL.format(repo=run.repo)
        lease = f"--force-with-lease=refs/heads/{branch}:"
        _git(mirror, "push", "-q", lease, url, f"{ref}:refs/heads/{branch}", token=token)
    finally:
        try:
            _git(mirror, "update-ref", "-d", ref)
        except FixError:
            log.warning("could not delete %s in %s", ref, mirror)
    log.info("pushed %s to %s:%s for run %s", commit[:7], run.repo, branch, run.id)
    return commit


def _check_messages(mirror: Path, ref: str, head_sha: str, base_ref: str) -> None:
    """Refuse the push if a commit ref adds over the PR head and its base branch (what
    prcheck reads: base..head) breaks commit_policy."""
    log_args = ["log", "-z", "--format=%H%n%B", ref, "--not", head_sha, f"refs/heads/{base_ref}"]
    bad = []
    for entry in filter(None, _git(mirror, *log_args).split("\0")):
        sha, _, message = entry.strip("\n").partition("\n")
        bad += [f"{sha[:7]}: {problem}" for problem in commit_policy(message)]
    if bad:
        raise FixError(f"commit messages break the repo's trailer policy (X20): {'; '.join(bad)}")


def _post_replies(github: GitHubAPI, run: RunRecord, fix: FixPayload, snap: PRSnapshot) -> int:
    """Post the replies and PR comment not on GitHub yet; returns how many were posted."""
    seen = "\n".join(a.body for a in snap.activity)
    posted = 0
    for i, reply in enumerate(fix.replies):
        marker = reply_marker(run.id, i)
        if marker in seen:
            continue
        try:
            body = marked(reply.body, marker)
            github.reply_to_review_comment(run.repo, run.number, reply.comment_id, body)
        except GitHubError as e:
            if e.status is None or e.status >= 500:
                raise  # unknown outcome: a retry sees the marker if it was posted
            log.warning("reply to comment %s refused: %s", reply.comment_id, e)
            continue
        posted += 1
    if fix.comment.strip() and comment_marker(run.id) not in seen:
        github.post_issue_comment(run.repo, run.number, marked(fix.comment, comment_marker(run.id)))
        posted += 1
    return posted
