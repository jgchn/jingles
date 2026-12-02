"""npm lockfile check run by the deps Job before `npm ci` (DESIGN.md 8).

npm ci fetches only from the registry when every entry resolves to it. A git, file:,
link:, or other-host source would make npm clone or copy something outside the controlled
registry, so such a lockfile is refused and npm is skipped for its project.

Usage: python3 -I -m jingles.jobs.npm_lock <project dir>; exit 0 if npm ci may run there,
else exit 1 with the reason on stdout.
"""

import json
import os
import sys
from collections.abc import Iterator
from pathlib import Path

REGISTRY = "https://registry.npmjs.org/"
# Every lockfile npm ci may read; it prefers npm-shrinkwrap.json, so both are checked.
LOCKFILES = ("npm-shrinkwrap.json", "package-lock.json")


def _entries(node: object) -> Iterator[dict]:
    """Every package entry: lockfile v2/v3 `packages` and v1 nested `dependencies`."""
    if not isinstance(node, dict):
        return
    for key in ("packages", "dependencies"):
        children = node.get(key)
        if isinstance(children, dict):
            for child in children.values():
                if isinstance(child, dict):
                    yield child
                    yield from _entries(child)


def problem(lock: object) -> str | None:
    """Why the parsed lockfile is refused, or None if every source is the registry."""
    if not isinstance(lock, dict):
        return "not a JSON object"
    for entry in _entries(lock):
        resolved, version = entry.get("resolved"), entry.get("version")
        if entry.get("link"):
            return f"link entry {resolved!r}"
        if resolved is not None and not (
            isinstance(resolved, str) and resolved.startswith(REGISTRY)
        ):
            return f"non-registry source {resolved!r}"
        # v1 lockfiles put git, file: and link: specs in `version`; npm: is an alias.
        if isinstance(version, str) and ":" in version and not version.startswith("npm:"):
            return f"non-registry version {version!r}"
    return None


def dir_problem(project: Path) -> str | None:
    """Why npm ci is refused in the project dir (one with a package.json), or None if it
    has a lockfile and every lockfile there passes `problem`."""
    found = [project / name for name in LOCKFILES if os.path.lexists(project / name)]
    if not found:
        return "no lockfile"
    for path in found:
        try:
            with open(path, encoding="utf-8") as f:
                why = problem(json.load(f))
        except (OSError, ValueError, RecursionError) as e:
            why = f"unreadable: {e}"
        if why:
            return f"{path.name}: {why}"
    return None


def main() -> None:
    if why := dir_problem(Path(sys.argv[1])):
        print(why)
        sys.exit(1)


if __name__ == "__main__":
    main()
