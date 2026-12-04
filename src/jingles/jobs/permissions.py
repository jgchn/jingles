"""Per-agent tool allowlists rendered into settings.json (owner: jobs). DESIGN.md 8.

The CLI runs with --permission-mode dontAsk, so any tool call not matched by `allow` is
denied instead of prompting, and `deny` wins over `allow`. PR content is untrusted, so
the agent gets no raw gh, git, or curl: GitHub reads go through jingles-gh-get (GET only,
watched repos, read token), git through jingles-git, and code through sandbox-run.
Neither agent posts or pushes: the controller posts the review the reviewer writes to
$REVIEW_OUT, and pushes the fixer's local commits and posts the replies it writes to
$FIX_OUT. The fixer may also edit its worktree (never .git) and commit with jingles-git.
In rules, "//" starts an absolute path; Read rules also cover Grep and Glob.
"""

from pathlib import Path

from jingles.jobs import FIX_FILE, IMPL_FILE, REVIEW_FILE, TRIAGE_FILE
from jingles.types import RunKind

PERMISSION_MODE = "dontAsk"

_WRAPPERS = ("Bash(jingles-gh-get *)", "Bash(jingles-git *)", "Bash(sandbox-run *)")

_ALWAYS_DENY = (
    "Read(//proc/**)",
    "Read(//etc/**)",
    "Read(//var/run/**)",
    "Read(//run/**)",
    "Read(//dev/shm/**)",  # agent_run's token files
    "Bash(gh *)",
    "Bash(git *)",
    "Bash(curl *)",
    "Bash(wget *)",
    "WebFetch",
    "WebSearch",
)

# Everything under data_dir except runs/ and worktrees/ (other runs and other PRs'
# worktrees are outside the allow list, so dontAsk denies them).
_DATA_DENY = ("jingles.db*", "mirrors/**", "claude-config/**", "weekly/**")

# The agent home outside ~/.claude. deny wins over allow, so "all of ~ but ~/.claude" can't
# be one rule; these are what claude and common tools write there, and dontAsk denies the rest.
_HOME_DENY = (
    ".claude.json*",
    ".config/**",
    ".cache/**",
    ".local/**",
    ".npm/**",
    ".ssh/**",
    ".gitconfig",
    ".git-credentials",
    ".netrc",
    ".bash_history",
)


# Read rules also govern Grep and Glob.
_READ_TOOLS = ("Grep", "Glob")


def _abs(path: Path) -> str:
    return "/" + str(path)


def _writable(kind: RunKind, worktree: Path, run_dir: Path) -> list[str]:
    """Edit rules (Claude Code checks Write against Edit rules too; a Write(path) rule never
    matches): the reviewer's $REVIEW_OUT or the issue reviewer's $TRIAGE_OUT, or the
    worktree plus the fixer's $FIX_OUT or the issue implementer's $IMPL_OUT."""
    if kind == RunKind.REVIEWER:
        return [f"Edit({_abs(run_dir / REVIEW_FILE)})"]
    if kind == RunKind.ISSUE_REVIEWER:
        return [f"Edit({_abs(run_dir / TRIAGE_FILE)})"]
    out = FIX_FILE if kind == RunKind.FIXER else IMPL_FILE
    return [f"Edit({_abs(worktree)}/**)", f"Edit({_abs(run_dir / out)})"]


def permissions(
    kind: RunKind, worktree: Path, run_dir: Path, data_dir: Path, secrets_dir: Path
) -> dict:
    """The settings.json `permissions` block for one run of kind; secrets_dir holds the
    wrappers' token files. Nobody may edit the worktree's .git: jingles-git commits, and
    the controller pushes only what descends from the PR head."""
    allow = [
        f"Read({_abs(worktree)}/**)",
        f"Read({_abs(run_dir)}/**)",
        "Read(~/.claude/**)",
        *_WRAPPERS,
        *_writable(kind, worktree, run_dir),
    ]
    deny = [
        *_ALWAYS_DENY,
        *(f"Read({_abs(data_dir)}/{p})" for p in _DATA_DENY),
        f"Read({_abs(secrets_dir)})",
        f"Read({_abs(secrets_dir)}/**)",
        *(f"Read(~/{p})" for p in _HOME_DENY),
        f"Edit({_abs(worktree)}/.git)",
        f"Edit({_abs(worktree)}/.git/**)",
    ]
    return {
        "allow": allow,
        "deny": deny,
        "defaultMode": PERMISSION_MODE,
        "disableBypassPermissionsMode": "disable",
    }


def allowed_tools(kind: RunKind) -> frozenset[str]:
    """Tool names some allow rule for kind matches: the most its agent file's `tools` may
    list. Agent files come from synced config (jobs.claude_config), which can never widen this."""
    allow = permissions(kind, Path(), Path(), Path(), Path())["allow"]
    names = {rule.partition("(")[0] for rule in allow}
    if "Edit" in names:  # Edit rules govern the Write tool too
        names.add("Write")
    return frozenset(names | set(_READ_TOOLS) if "Read" in names else names)
