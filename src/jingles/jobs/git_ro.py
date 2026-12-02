"""`jingles-git SUBCOMMAND [ARGS...]` (owner: jobs). DESIGN.md 8.

The agent's only way to run git: read-only subcommands in $JINGLES_WORKTREE, with hooks,
external diff and textconv programs, fsmonitor, pagers, and submodule recursion turned
off, and with options that write or read files outside the repo rejected. git refuses to
run unless the worktree's .git/config is exactly what prepare_worktree writes (filter
drivers would run commands, and remote settings such as a promisor could make reads
fetch). Sandbox and deps Jobs work on an emptyDir copy and never write the PVC worktree,
so this check is defense in depth. Fetching is off regardless. Exits 2 on anything it
rejects.
"""

import os
import re
import subprocess
import sys
from pathlib import Path

from jingles.config import load_config
from jingles.jobs import ENV_REPO, ENV_WORKTREE

USAGE_EXIT = 2
SUBCOMMANDS = ("diff", "log", "show", "rev-parse", "blame", "status")
FORBIDDEN = (
    "-c",
    "--output",
    "-o",
    "--ext-diff",
    "--textconv",
    "--upload-pack",
    "--exec",
    "--git-dir",
    "--work-tree",
    "--config-env",
    "--no-index",
    # Read files outside the repo (blame --contents /proc/self/environ, for example).
    "--contents",
    "--ignore-revs-file",
    "--orderfile",
    "-O",
    # Recursing into a nested repo would use its own unchecked config.
    "--submodule",
    "--ignore-submodules",
)
FORBIDDEN_BY_SUBCOMMAND = {"blame": ("-S",)}  # blame -S reads a revs file
SAFE_CONFIG = (
    "-c",
    "core.hooksPath=/dev/null",
    "-c",
    "diff.external=",
    "-c",
    "core.fsmonitor=false",
    "-c",
    "diff.ignoreSubmodules=all",
    "-c",
    "protocol.allow=never",
)
DIFF_FLAGS = ("--no-ext-diff", "--no-textconv")
_BOOL = frozenset({"true", "false"})
# The repo config prepare_worktree's clone writes: these core keys with these values...
CORE_CONFIG = {
    "core.repositoryformatversion": {"0"},
    "core.filemode": _BOOL,
    "core.bare": {"false"},
    "core.logallrefupdates": {"true"},
    "core.ignorecase": _BOOL,
    "core.precomposeunicode": _BOOL,
    "core.symlinks": {"false"},
}
DEFAULT_FETCH = "+refs/heads/*:refs/remotes/origin/*"
# ...plus optional branch.<name>.remote=origin and branch.<name>.merge=refs/heads/<name>.
_BRANCH = re.compile(r"branch\.(?P<name>.+)\.(?P<var>remote|merge)")


def rejected(subcommand: str, args: list[str]) -> str | None:
    """Return the first argument that is not allowed, or None."""
    forbidden = FORBIDDEN + FORBIDDEN_BY_SUBCOMMAND.get(subcommand, ())
    long_names = [f[2:] for f in forbidden if f.startswith("--")]
    for arg in args:
        if arg.startswith(forbidden):
            return arg
        name = arg[2:].partition("=")[0]
        # git accepts unambiguous abbreviations of long options (--outp for --output).
        if arg.startswith("--") and name and any(n.startswith(name) for n in long_names):
            return arg
        # Bundled short flags (-pc, -po): refuse any that contain a forbidden letter.
        if arg.startswith("-") and not arg.startswith("--") and set(arg[1:]) & set("co"):
            return arg
    return None


def safe_env(worktree: Path) -> dict[str, str]:
    env = {k: v for k, v in os.environ.items() if not k.startswith("GIT_")}
    return {
        **env,
        "GIT_CONFIG_NOSYSTEM": "1",
        "GIT_CONFIG_GLOBAL": "/dev/null",
        "GIT_TERMINAL_PROMPT": "0",
        "GIT_CEILING_DIRECTORIES": str(worktree.parent),  # never use a parent repo
        "GIT_PAGER": "cat",
        "GIT_NO_LAZY_FETCH": "1",
    }


def _expected(key: str, value: str, mirror: str) -> bool:
    if key in CORE_CONFIG:
        return value in CORE_CONFIG[key]
    if m := _BRANCH.fullmatch(key):
        return value == ("origin" if m["var"] == "remote" else f"refs/heads/{m['name']}")
    return (key, value) in (("remote.origin.url", mirror), ("remote.origin.fetch", DEFAULT_FETCH))


def unsafe_config(worktree: Path, env: dict[str, str], mirror: str) -> list[str]:
    """Problems with the repo config (includes followed): keys or values prepare_worktree
    does not write, repeated keys, or a missing origin remote (url mirror)."""
    out = subprocess.run(
        ["git", "config", "--list", "--includes", "--null"],
        cwd=worktree,
        env=env,
        stdin=subprocess.DEVNULL,
        capture_output=True,
        text=True,
        check=True,
    ).stdout
    keys, problems = [], []
    for entry in filter(None, out.split("\0")):
        key, _, value = entry.partition("\n")
        if not _expected(key, value, mirror) or key in keys:
            problems.append(key)
        keys.append(key)
    problems += [f"no {k}" for k in ("remote.origin.url", "remote.origin.fetch") if k not in keys]
    return problems


def build_argv(subcommand: str, args: list[str]) -> list[str]:
    extra = DIFF_FLAGS if subcommand in ("diff", "show", "log") else ()
    return ["git", "--no-pager", *SAFE_CONFIG, subcommand, *extra, *args]


def main(argv: list[str] | None = None) -> int:
    args = sys.argv[1:] if argv is None else argv
    if not args or args[0] not in SUBCOMMANDS:
        print(f"usage: jingles-git {{{','.join(SUBCOMMANDS)}}} [ARGS...]", file=sys.stderr)
        return USAGE_EXIT
    if bad := rejected(args[0], args[1:]):
        print(f"jingles-git: option not allowed: {bad} (pass values separately)", file=sys.stderr)
        return USAGE_EXIT
    if not os.environ.get(ENV_WORKTREE):
        print(f"jingles-git: ${ENV_WORKTREE} is not set", file=sys.stderr)
        return USAGE_EXIT
    if not os.environ.get(ENV_REPO):
        print(f"jingles-git: ${ENV_REPO} is not set", file=sys.stderr)
        return USAGE_EXIT
    worktree = Path(os.environ[ENV_WORKTREE])
    mirror = str(load_config().cluster.mirror_dir(os.environ[ENV_REPO]))
    env = safe_env(worktree)
    try:
        if keys := unsafe_config(worktree, env, mirror):
            print(f"jingles-git: refusing, repo config sets {', '.join(keys)}", file=sys.stderr)
            return USAGE_EXIT
    except subprocess.CalledProcessError as e:
        print(f"jingles-git: cannot read repo config: {e.stderr.strip()}", file=sys.stderr)
        return USAGE_EXIT
    cmd = build_argv(args[0], args[1:])
    return subprocess.run(cmd, cwd=worktree, env=env, stdin=subprocess.DEVNULL).returncode
