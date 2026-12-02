"""Per-agent tool allowlists rendered into settings.json (owner: jobs). DESIGN.md 8.

The CLI runs with --permission-mode dontAsk, so any tool call not matched by `allow` is
denied instead of prompting, and `deny` wins over `allow`. PR content is untrusted, so
the agent gets no raw gh, git, or curl: GitHub reads go through jingles-gh-get (GET only,
watched repos, read token), git through jingles-git (read-only subcommands), and code
through sandbox-run. The reviewer never posts; the controller posts what it writes to
$REVIEW_OUT. In rules, "//" starts an absolute path; Read rules also cover Grep and Glob.
"""

from pathlib import Path

from jingles.jobs import REVIEW_FILE

PERMISSION_MODE = "dontAsk"

_WRAPPERS = ("Bash(jingles-gh-get *)", "Bash(jingles-git *)", "Bash(sandbox-run *)")

# v2 designs the fixer's write path (push and reply wrappers). Not used until then: a
# fixer run gets the reviewer's lists, so it can read and test but not change anything.
_FIXER = ("Edit", "Write")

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


def permissions(worktree: Path, run_dir: Path, data_dir: Path, secrets_dir: Path) -> dict:
    """The settings.json `permissions` block for one run of either kind (see _FIXER);
    $REVIEW_OUT is run_dir/REVIEW_FILE, and secrets_dir holds the wrappers' token files."""
    allow = [
        f"Read({_abs(worktree)}/**)",
        f"Read({_abs(run_dir)}/**)",
        "Read(~/.claude/**)",
        *_WRAPPERS,
        # Claude Code checks Write (and Edit) against Edit rules; a Write(path) rule never
        # matches. This is the only file the agent may create or change.
        f"Edit({_abs(run_dir / REVIEW_FILE)})",
    ]
    deny = [
        *_ALWAYS_DENY,
        *(f"Read({_abs(data_dir)}/{p})" for p in _DATA_DENY),
        f"Read({_abs(secrets_dir)})",
        f"Read({_abs(secrets_dir)}/**)",
        *(f"Read(~/{p})" for p in _HOME_DENY),
    ]
    return {
        "allow": allow,
        "deny": deny,
        "defaultMode": PERMISSION_MODE,
        "disableBypassPermissionsMode": "disable",
    }


def allowed_tools() -> frozenset[str]:
    """Tool names some allow rule matches: the most an agent file's `tools` may list.
    Agent files come from synced config (jobs.claude_config), which can never widen this."""
    allow = permissions(Path(), Path(), Path(), Path())["allow"]
    names = {rule.partition("(")[0] for rule in allow}
    if "Edit" in names:  # Edit rules govern the Write tool too
        names.add("Write")
    return frozenset(names | set(_READ_TOOLS) if "Read" in names else names)
