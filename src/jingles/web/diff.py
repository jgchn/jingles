"""Unified-diff parsing and inline-comment presentation for the draft view."""

import re
from dataclasses import dataclass
from typing import Literal

from jingles.types import DraftComment

CONTEXT_LINES = 3

_HUNK_RE = re.compile(r"^@@ -(\d+)(?:,\d+)? \+(\d+)(?:,\d+)? @@")
_SUGGESTION_RE = re.compile(r"```suggestion[^\n]*\n(.*?)^```[ \t]*$", re.DOTALL | re.MULTILINE)
# The reviewer leads each finding with its severity, e.g. "**Blocking:**" or "[Nit]".
_SEVERITY_RE = re.compile(r"^\W*(blocking|should[ -]fix|nit(?:pick)?s?|question)\b", re.I)


@dataclass(frozen=True)
class DiffLine:
    kind: Literal["context", "add", "del"]
    old: int | None
    new: int | None
    text: str


Hunk = list[DiffLine]


def _target_path(header: str) -> str | None:
    """Path from a '--- a/x' or '+++ b/x' header; None for /dev/null."""
    name = header[4:].split("\t")[0].strip()
    if name == "/dev/null":
        return None
    return name[2:] if name[:2] in ("a/", "b/") else name


def parse_diff(text: str) -> dict[str, list[Hunk]]:
    """Map each file path (new name, or old name for deletions) to its hunks."""
    files: dict[str, list[Hunk]] = {}
    old_path: str | None = None
    hunks: list[Hunk] | None = None
    old = new = 0
    for raw in text.splitlines():
        if raw.startswith("diff --git"):
            hunks = None
        elif raw.startswith("--- ") and hunks is None:
            old_path = _target_path(raw)
        elif raw.startswith("+++ ") and hunks is None:
            path = _target_path(raw) or old_path
            hunks = files.setdefault(path or "", [])
        elif (m := _HUNK_RE.match(raw)) and hunks is not None:
            old, new = int(m[1]), int(m[2])
            hunks.append([])
        elif hunks and raw[:1] in (" ", "+", "-", ""):
            sign = raw[:1]
            if sign == "+":
                hunks[-1].append(DiffLine("add", None, new, raw[1:]))
                new += 1
            elif sign == "-":
                hunks[-1].append(DiffLine("del", old, None, raw[1:]))
                old += 1
            else:
                hunks[-1].append(DiffLine("context", old, new, raw[1:]))
                old, new = old + 1, new + 1
    return files


def comment_context(
    files: dict[str, list[Hunk]], c: DraftComment, n: int = CONTEXT_LINES
) -> list[tuple[DiffLine, bool]]:
    """The commented lines plus n lines around them, each flagged True if commented on."""
    if c.line is None:
        return []
    left = (c.side or "RIGHT").upper() == "LEFT"
    hi, lo = c.line, c.start_line or c.line

    def num(d: DiffLine) -> int | None:
        return d.old if left else d.new

    for hunk in files.get(c.path, []):
        idx = [i for i, d in enumerate(hunk) if num(d) is not None and lo <= num(d) <= hi]
        if idx:
            first, last = idx[0], idx[-1]
            start = max(0, first - n)
            return [
                (d, first <= start + j <= last) for j, d in enumerate(hunk[start : last + n + 1])
            ]
    return []


def severity(body: str) -> str:
    """Normalized severity label from the comment's first words; "Comment" if none."""
    m = _SEVERITY_RE.match(body)
    if not m:
        return "Comment"
    word = m[1].lower()
    if word.startswith("nit"):
        return "Nit"
    return "Should fix" if word.startswith("should") else word.capitalize()


def split_suggestion(body: str) -> tuple[str, str | None]:
    """(body without the first suggestion block, the suggested replacement text or None)."""
    m = _SUGGESTION_RE.search(body)
    if not m:
        return body, None
    return (body[: m.start()] + body[m.end() :]).strip(), m[1].rstrip("\n")
