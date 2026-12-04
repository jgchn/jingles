"""Build the public Jingles Board for GitHub Pages (DESIGN.md 6.1).

Reads PUBLIC GitHub data only, through GraphQL (the workflow's GITHUB_TOKEN is used just
for its rate limit), and writes one static page: three turnaround cards, then the open PRs
of the watched repos in lanes by whose move it is (Your move, Their move, Waiting on CI,
Ready to merge), each with a wait clock since its move started, its CI state, and the
verdict line of the owner's latest submitted review that carries a Jingles marker; then
per-repo turnaround. No drafts, transcripts, costs, or internal hostnames ever reach it,
and all text is escaped.

The page then keeps itself current in the browser: live.js (scripts/pages_live.mjs) polls
GitHub's public API, patches rows in place, and moves them between lanes; it also runs the
search, filter, and sort. It reads the owner, teams, target, and the marker and verdict
patterns from a config block this script embeds, so both sides read reviews the same way.
The turnaround cards only change when the workflow rebuilds.

Turnaround covers the last 30 days against the 30 before, by when each sample ended (a
review submitted or a PR merged inside the window). A PR's start is when it was opened,
or its first ready_for_review event if it started as a draft. Reviews by bots and by the
PR's author never count as a first review. The review card's sparkline is the median of
each day (24h slice) of the window, and its share is how many of my reviews came within
the target (--target-hours, default 24).

Usage: python scripts/build_pages.py [out_dir] [--target-hours N]   (default _site, 24)
Env: GITHUB_TOKEN, JINGLES_OWNER (default jgchn), JINGLES_REPOS (comma-separated),
JINGLES_TEAMS (the owner's teams as org/slug, since team membership isn't public),
JINGLES_TIMEZONE (default America/New_York).
"""

import argparse
import hashlib
import html
import json
import os
import re
import statistics
import string
import sys
import time
from collections.abc import Callable, Iterable
from dataclasses import dataclass
from datetime import UTC, datetime, timedelta
from pathlib import Path
from zoneinfo import ZoneInfo

import httpx

GRAPHQL_URL = "https://api.github.com/graphql"
WINDOW = timedelta(days=30)
DEFAULT_TARGET = 24.0  # hours; the review turnaround target (--target-hours)
MAX_TRIES = 5
MAX_WAIT_S = 300.0
PAGE_SIZE = 25
DEFAULT_SOURCE = "jgchn/jingles"  # the header's GitHub link; GITHUB_REPOSITORY in Actions
DEFAULT_REPOS = (
    "inference-sim/inference-sim,inference-sim/accuracy-dashboard,inference-sim/blis-config-search"
)
MARKER_RE = re.compile(r"<!-- pr-reviewer sha=\S+ draft=\d+ -->")
VERDICT_RE = re.compile(
    r"\*\*Verdict:\*\*\s*(Continue|Ready to merge|Recommend rejecting)\b\s*(?:\((.*)\))?"
)
VERDICTS = {  # verdict text -> (chip class, chip label)
    "Ready to merge": ("v-ready", "Ready to merge"),
    "Continue": ("v-cont", "Changes needed"),
    "Recommend rejecting": ("v-reject", "Recommend rejecting"),
}

QUERY = """
query($owner: String!, $name: String!, $first: Int!, $after: String) {
  repository(owner: $owner, name: $name) {
    pullRequests(first: $first, after: $after, orderBy: {field: UPDATED_AT, direction: DESC}) {
      pageInfo { hasNextPage endCursor }
      nodes {
        number title url state isDraft createdAt updatedAt mergedAt
        author { __typename login }
        reviewRequests(first: 20) {
          nodes { requestedReviewer { __typename ... on User { login } ... on Team { slug } } }
        }
        timelineItems(first: 100, itemTypes: [READY_FOR_REVIEW_EVENT, REVIEW_REQUESTED_EVENT]) {
          nodes {
            __typename
            ... on ReadyForReviewEvent { createdAt }
            ... on ReviewRequestedEvent {
              createdAt
              requestedReviewer {
                __typename
                ... on User { login }
                ... on Team { slug organization { login } }
              }
            }
          }
        }
        reviews(first: 100) {
          nodes { author { __typename login } state submittedAt body url }
        }
        commits(last: 1) {
          nodes {
            commit {
              statusCheckRollup {
                state
                contexts(first: 100) {
                  nodes {
                    __typename
                    ... on CheckRun { startedAt }
                    ... on StatusContext { createdAt }
                  }
                }
              }
            }
          }
        }
      }
    }
  }
}
"""


# --- data --------------------------------------------------------------------------


@dataclass(frozen=True)
class Review:
    author: str
    is_bot: bool
    submitted_at: datetime
    body: str
    url: str
    state: str = "COMMENTED"  # APPROVED | CHANGES_REQUESTED | COMMENTED | DISMISSED


@dataclass(frozen=True)
class PR:
    repo: str
    number: int
    title: str
    url: str
    author: str
    is_bot: bool
    state: str  # OPEN | CLOSED | MERGED
    is_draft: bool
    created_at: datetime
    updated_at: datetime
    merged_at: datetime | None
    ready_at: datetime | None  # first ready_for_review event
    requested: tuple[str, ...]  # pending user logins and team slugs (as "@slug")
    requests: tuple[tuple[str, datetime], ...]  # (login or "org/slug", when), from the timeline
    reviews: tuple[Review, ...]  # submitted only, oldest first
    ci: str | None  # statusCheckRollup state
    ci_started: datetime | None = None  # earliest check or status on the head commit

    @property
    def start(self) -> datetime | None:
        """Opened, or ready for review if it started as a draft; None while still a draft."""
        if self.ready_at:
            return self.ready_at
        return None if self.is_draft else self.created_at


def _dt(value: str | None) -> datetime | None:
    return datetime.fromisoformat(value.replace("Z", "+00:00")).astimezone(UTC) if value else None


def _actor(node: dict | None) -> tuple[str, bool]:
    if not node:
        return "ghost", False
    login = node.get("login") or "ghost"
    return login, node.get("__typename") == "Bot" or login.endswith("[bot]")


def parse_pr(repo: str, node: dict) -> PR:
    author, is_bot = _actor(node.get("author"))
    events = node["timelineItems"]["nodes"]
    ready = [_dt(e["createdAt"]) for e in events if e["__typename"] == "ReadyForReviewEvent"]
    requests = []
    for e in events:
        who = e.get("requestedReviewer") or {}
        if e["__typename"] != "ReviewRequestedEvent" or not who:
            continue
        if who.get("__typename") == "Team":
            requests.append((f"{who['organization']['login']}/{who['slug']}", _dt(e["createdAt"])))
        elif who.get("login"):
            requests.append((who["login"], _dt(e["createdAt"])))
    requested = []
    for r in node["reviewRequests"]["nodes"]:
        who = r.get("requestedReviewer") or {}
        if who.get("__typename") == "Team":
            requested.append(f"@{who['slug']}")
        elif who.get("login"):
            requested.append(who["login"])
    reviews = []
    for r in node["reviews"]["nodes"]:
        if r.get("state") == "PENDING" or not r.get("submittedAt"):
            continue
        login, bot = _actor(r.get("author"))
        reviews.append(
            Review(
                login,
                bot,
                _dt(r["submittedAt"]),
                r.get("body") or "",
                r["url"],
                r.get("state") or "COMMENTED",
            )
        )
    commits = node["commits"]["nodes"]
    rollup = commits[0]["commit"].get("statusCheckRollup") if commits else None
    contexts = ((rollup or {}).get("contexts") or {}).get("nodes") or []
    ci_times = [_dt(c.get("startedAt") or c.get("createdAt")) for c in contexts]
    ci_times = [t for t in ci_times if t]
    return PR(
        repo=repo,
        number=node["number"],
        title=node["title"],
        url=node["url"],
        author=author,
        is_bot=is_bot,
        state=node["state"],
        is_draft=bool(node["isDraft"]),
        created_at=_dt(node["createdAt"]),
        updated_at=_dt(node["updatedAt"]),
        merged_at=_dt(node.get("mergedAt")),
        ready_at=min(ready) if ready else None,
        requested=tuple(requested),
        requests=tuple(sorted(requests, key=lambda r: r[1])),
        reviews=tuple(sorted(reviews, key=lambda r: r.submitted_at)),
        ci=rollup["state"] if rollup else None,
        ci_started=min(ci_times) if ci_times else None,
    )


# --- fetching ----------------------------------------------------------------------


class GraphQL:
    def __init__(
        self,
        token: str | None,
        http: httpx.Client | None = None,
        sleep: Callable[[float], None] = time.sleep,
        clock: Callable[[], float] = time.time,
    ) -> None:
        self._http = http or httpx.Client(timeout=60)
        self._headers = {"Authorization": f"Bearer {token}"} if token else {}
        self._sleep, self._clock = sleep, clock

    def query(self, query: str, variables: dict) -> dict:
        """POST one query, waiting out rate limits (403/429 or a RATE_LIMITED error)."""
        for attempt in range(MAX_TRIES):
            resp = self._http.post(
                GRAPHQL_URL, json={"query": query, "variables": variables}, headers=self._headers
            )
            body = (
                resp.json()
                if resp.headers.get("content-type", "").startswith("application/json")
                else {}
            )
            limited = resp.status_code in (403, 429) or any(
                e.get("type") == "RATE_LIMITED" for e in body.get("errors") or []
            )
            if limited and attempt < MAX_TRIES - 1:
                self._sleep(self._wait(resp, attempt))
                continue
            if resp.status_code >= 500 and attempt < MAX_TRIES - 1:
                self._sleep(2**attempt)
                continue
            if not resp.is_success or body.get("errors"):
                raise RuntimeError(f"GraphQL failed: {resp.status_code} {body.get('errors')}")
            return body["data"]
        raise RuntimeError("GraphQL failed: still rate limited")

    def _wait(self, resp: httpx.Response, attempt: int) -> float:
        if retry := resp.headers.get("retry-after"):
            return min(float(retry), MAX_WAIT_S)
        if resp.headers.get("x-ratelimit-remaining") == "0":
            reset = float(resp.headers.get("x-ratelimit-reset", 0))
            return min(max(reset - self._clock(), 0) + 1, MAX_WAIT_S)
        return min(60.0 * (attempt + 1), MAX_WAIT_S)


def fetch_prs(gql: GraphQL, repo: str, since: datetime) -> list[PR]:
    """Every PR of repo updated at or after since (open ones always), newest update first."""
    owner, name = repo.split("/")
    prs, after = [], None
    while True:
        data = gql.query(QUERY, {"owner": owner, "name": name, "first": PAGE_SIZE, "after": after})
        page = data["repository"]["pullRequests"]
        nodes = page["nodes"]
        prs += [
            parse_pr(repo, n) for n in nodes if n["state"] == "OPEN" or _dt(n["updatedAt"]) >= since
        ]
        older = nodes and _dt(nodes[-1]["updatedAt"]) < since
        if not page["pageInfo"]["hasNextPage"] or older:
            return prs
        after = page["pageInfo"]["endCursor"]


# --- metrics -----------------------------------------------------------------------


@dataclass(frozen=True)
class Stat:
    """Durations (hours) of the samples in the current and previous window."""

    current: list[float]
    previous: list[float]

    @property
    def median(self) -> float | None:
        return statistics.median(self.current) if self.current else None

    @property
    def mean(self) -> float | None:
        return statistics.fmean(self.current) if self.current else None

    @property
    def change(self) -> float | None:
        if not (self.current and self.previous):
            return None
        return statistics.median(self.current) - statistics.median(self.previous)


@dataclass(frozen=True)
class Windows:
    now: datetime

    def which(self, when: datetime | None) -> int | None:
        """0 for the current window, 1 for the previous one, else None."""
        if when is None or when >= self.now:
            return None
        age = self.now - when
        return 0 if age <= WINDOW else 1 if age <= 2 * WINDOW else None

    def stat(self, samples: Iterable[tuple[datetime, float]]) -> Stat:
        out: tuple[list[float], list[float]] = ([], [])
        for end, hours in samples:
            i = self.which(end)
            if i is not None:
                out[i].append(hours)
        return Stat(*out)

    def count(self, times: Iterable[datetime | None]) -> tuple[int, int]:
        idx = [self.which(t) for t in times]
        return idx.count(0), idx.count(1)


def _hours(start: datetime, end: datetime) -> float:
    return max((end - start).total_seconds(), 0) / 3600


def first_review(pr: PR, exclude: str | None = None) -> datetime | None:
    """When the first review by someone other than the author (and exclude), not a bot,
    was submitted."""
    skip = {pr.author.lower(), (exclude or "").lower()}
    return next(
        (r.submitted_at for r in pr.reviews if not r.is_bot and r.author.lower() not in skip),
        None,
    )


def time_to_first_review(prs: Iterable[PR]) -> Iterable[tuple[datetime, float]]:
    for pr in prs:
        end = first_review(pr)
        if pr.start and end:
            yield end, _hours(pr.start, end)


def time_to_merge(prs: Iterable[PR]) -> Iterable[tuple[datetime, float]]:
    for pr in prs:
        if pr.start and pr.merged_at:
            yield pr.merged_at, _hours(pr.start, pr.merged_at)


def my_first_reviews(
    prs: Iterable[PR], owner: str, teams: Iterable[str]
) -> Iterable[tuple[datetime, float]]:
    """On others' PRs: from my review being requested (me or one of my teams) to my first
    review submitted after it."""
    me = {owner.lower(), *(t.lower() for t in teams)}
    for pr in prs:
        if pr.author.lower() == owner.lower():
            continue
        asked = next((when for who, when in pr.requests if who.lower() in me), None)
        if asked is None:
            continue
        done = next(
            (
                r.submitted_at
                for r in pr.reviews
                if r.author.lower() == owner.lower() and r.submitted_at >= asked
            ),
            None,
        )
        if done:
            yield done, _hours(asked, done)


def has_marker(body: str) -> bool:
    lines = body.rstrip().splitlines()
    return bool(lines) and MARKER_RE.fullmatch(lines[-1].strip()) is not None


def marked_review(pr: PR, owner: str) -> Review | None:
    """My latest submitted review that carries a Jingles marker."""
    marked = [r for r in pr.reviews if r.author.lower() == owner.lower() and has_marker(r.body)]
    return marked[-1] if marked else None


def decisions(pr: PR) -> dict[str, Review]:
    """Each reviewer's latest approval or change request, leaving out bots and the author."""
    out: dict[str, Review] = {}
    for r in pr.reviews:
        human = not r.is_bot and r.author.lower() != pr.author.lower()
        if human and r.state in ("APPROVED", "CHANGES_REQUESTED"):
            out[r.author.lower()] = r
    return out


def changes_requested(pr: PR) -> list[Review]:
    """Change requests still standing: the reviewer hasn't been asked to look again."""
    again = {r.lower() for r in pr.requested}
    return [
        r for who, r in decisions(pr).items() if r.state == "CHANGES_REQUESTED" and who not in again
    ]


def approval(pr: PR) -> Review | None:
    """The latest approval, unless a change request still stands."""
    if changes_requested(pr):
        return None
    approved = [r for r in decisions(pr).values() if r.state == "APPROVED"]
    return max(approved, key=lambda r: r.submitted_at, default=None)


def _mine(owner: str, teams: Iterable[str]) -> set[str]:
    """How a pending request names me: my login, or "@slug" for each of my teams."""
    return {owner.lower(), *(f"@{t.split('/')[-1]}".lower() for t in teams)}


def my_request(pr: PR, owner: str, teams: Iterable[str]) -> datetime | None:
    """When my review was asked for (me or one of my teams), if that request is still pending
    and I haven't reviewed since. GitHub clears my direct request when I review, so a pending
    one came after my last review even when its event isn't among those loaded."""
    teams = list(teams)
    if not {r.lower() for r in pr.requested} & _mine(owner, teams):
        return None
    me = {owner.lower(), *(t.lower() for t in teams)}
    asked = max((when for who, when in pr.requests if who.lower() in me), default=None)
    asked = asked or pr.start or pr.created_at
    reviewed = max(
        (r.submitted_at for r in pr.reviews if r.author.lower() == owner.lower()), default=None
    )
    if reviewed is None or reviewed < asked:
        return asked
    return reviewed if owner.lower() in {r.lower() for r in pr.requested} else None


def verdict(pr: PR, owner: str, teams: Iterable[str] = ()) -> tuple[str, str, str]:
    """(chip class, label, detail) from my latest submitted review with a Jingles marker.
    Without one the class is v-none and the detail says why."""
    marked = marked_review(pr, owner)
    if marked:
        m = VERDICT_RE.search(marked.body)
        if m:
            cls, label = VERDICTS[m[1]]
            return cls, label, (m[2] or "").strip()
        return "v-none", "Reviewed", "No verdict line"
    none = "v-none", "Not reviewed yet"
    if changes := changes_requested(pr):
        return *none, f"Changes requested by {changes[-1].author}"
    if ok := approval(pr):
        return *none, f"Approved by {ok.author}"
    if not pr.requested:
        return *none, "No reviewer requested"
    if pr.author.lower() == owner.lower():
        return *none, f"Waiting on {', '.join(pr.requested)}"
    if owner.lower() in {r.lower() for r in pr.requested}:
        return *none, "Requested directly"
    via = [r for r in pr.requested if r.lower() in _mine(owner, teams)]
    return *none, f"Requested via {via[0]}" if via else f"Not requested from {owner}"


LANES = (  # (key, heading, icon), in page order
    ("me", "Your move", "i-hand"),
    ("them", "Their move", "i-hourglass"),
    ("ci", "Waiting on CI", "i-pending"),
    ("ready", "Ready to merge", "i-merge"),
)
WAITS = {  # why the move is where it is -> wait clock text, {} being the duration
    "review": "{} waiting on you",
    "feedback": "{} since feedback",
    "ci-failed": "{} with failing CI",
    "author": "{} with author",
    "reviewers": "{} awaiting review",
    "ci": "{} with CI",
    "ready": "ready {}",
}


@dataclass(frozen=True)
class Move:
    lane: str  # a LANES key
    since: datetime  # when the current move started
    why: str  # a WAITS key
    role: str  # review (waiting on my review) | mine | other


def move(pr: PR, owner: str, teams: Iterable[str]) -> Move:
    """Which lane an open PR goes in, and since when (scripts/pages_live.mjs mirrors this).

    Your move: my review is pending, or my PR has feedback to address or failing CI. Their
    move: my verdict sent it back to the author, or it waits on reviewers. Waiting on CI: CI
    is running and nobody has a move yet. Ready to merge: a Ready to merge verdict, or an
    approval without one, with CI passing or absent."""
    teams = list(teams)
    mine = pr.author.lower() == owner.lower()
    role = "mine" if mine else "other"
    opened = pr.start or pr.created_at
    marked = marked_review(pr, owner)
    m = VERDICT_RE.search(marked.body) if marked else None
    said = m[1] if m else None
    ci = CI.get(pr.ci or "", ("none", ""))[0]
    ci_since = pr.ci_started or opened
    if mine:
        reasons = [(r.submitted_at, "feedback") for r in changes_requested(pr)]
        if said == "Continue":
            reasons.append((marked.submitted_at, "feedback"))
        if ci == "fail":
            reasons.append((ci_since, "ci-failed"))
        if reasons:
            since, why = min(reasons)
            return Move("me", since, why, role)
    else:
        if asked := my_request(pr, owner, teams):
            return Move("me", asked, "review", "review")
        if said in ("Continue", "Recommend rejecting"):
            return Move("them", marked.submitted_at, "author", role)
    ready = marked if said == "Ready to merge" else None if said else approval(pr)
    if ready and ci in ("pass", "none"):
        return Move("ready", ready.submitted_at, "ready", role)
    if ci == "pending":
        return Move("ci", ci_since, "ci", role)
    if pr.requested:
        asked = max((when for _, when in pr.requests), default=opened)
        return Move("them", max(asked, opened), "reviewers", role)
    return Move("them", opened, "author", role)


def fmt_wait(h: float) -> str:
    """A wait clock's duration: minutes under an hour, hours under two days, then days."""
    if h < 1:
        return f"{int(h * 60)}m"
    if h < 10:
        return f"{int(h * 10) / 10:.1f}h"
    return f"{int(h)}h" if h < 48 else f"{int(h / 2.4) / 10:.1f}d"


def clock_class(lane: str, h: float, target: float) -> str:
    """Only Your move is colored: ok under half the target, warn under it, late from it."""
    if lane != "me":
        return "idle"
    return "late" if h >= target else "warn" if h >= target / 2 else "ok"


def daily_medians(
    samples: Iterable[tuple[datetime, float]], now: datetime, days: int = 30
) -> list[float | None]:
    """The median of each 24h slice of the last `days` days, oldest first; None if empty."""
    buckets: list[list[float]] = [[] for _ in range(days)]
    for end, hours in samples:
        if end >= now or now - end > timedelta(days=days):
            continue
        back = min(int((now - end) / timedelta(days=1)), days - 1)
        buckets[days - 1 - back].append(hours)
    return [statistics.median(b) if b else None for b in buckets]


def within_target(stat: Stat, target: float) -> int | None:
    """The percentage of the current window's samples at or under target."""
    if not stat.current:
        return None
    return round(100 * sum(h <= target for h in stat.current) / len(stat.current))


# --- rendering ---------------------------------------------------------------------


def fmt_hours(h: float | None) -> str:
    if h is None:
        return "none"
    if h < 24:
        return f"{h:.1f}h" if h < 10 else f"{h:.0f}h"
    return f"{h / 24:.1f}d"


def fmt_target(target: float) -> str:
    return f"{target:g}h"


def _icon(name: str, cls: str = "i sm") -> str:
    return f'<svg class="{cls}" aria-hidden="true"><use href="#{name}"/></svg>'


def fmt_change(delta: float | None, tag: str = "span") -> str:
    """An up arrow when slower (red), down when faster (green); empty without a previous
    window."""
    if delta is None:
        return ""
    if abs(delta) < 0.05:
        return f'<{tag} class="trend-flat">no change</{tag}>'
    up, down = ("trend-up", "i-up", "slower"), ("trend-down", "i-down", "faster")
    cls, icon, word = up if delta > 0 else down
    amount = fmt_hours(abs(delta))
    return f'<{tag} class="{cls}" title="{amount} {word}">{_icon(icon)}{amount}</{tag}>'


def _e(text: object) -> str:
    return html.escape(str(text), quote=True)


def _href(url: str) -> str:
    return _e(url) if url.startswith("https://github.com/") else "#"


def _link(url: str, inner: str, cls: str, extra: str = "") -> str:
    """Every PR and repo link opens in a new tab, without handing GitHub this page."""
    return (
        f'<a class="{cls}" href="{_href(url)}" target="_blank" rel="noopener noreferrer"{extra}>'
        f"{inner}</a>"
    )


CI = {
    "SUCCESS": ("pass", "Passing"),
    "FAILURE": ("fail", "Failing"),
    "ERROR": ("fail", "Failing"),
    "PENDING": ("pending", "Running"),
    "EXPECTED": ("pending", "Running"),
}
ICONS = {  # CI class or verdict chip class -> icon
    "pass": "i-check",
    "fail": "i-x",
    "pending": "i-pending",
    "none": "i-pending",
    "v-ready": "i-check",
    "v-cont": "i-chat",
    "v-reject": "i-x",
}
FILTERS = (("all", "All"), ("review", "To review"), ("mine", "Mine"), ("other", "Others"))
SORTS = (  # the first is the default, as in live.js setupView
    ("repo", "Repo"),
    ("clock", "Waiting longest"),
    ("age", "Oldest opened"),
    ("updated", "Recently updated"),
)


def _iso(when: datetime) -> str:
    return when.strftime("%Y-%m-%dT%H:%M:%SZ")  # GitHub's own format, so live.js can compare


def _row(pr: PR, mv: Move, owner: str, teams: set[str], now: datetime, target: float) -> str:
    """One PR: title and details, the wait clock, and the verdict (live.js renderRow matches)."""
    cls, label, detail = verdict(pr, owner, teams)
    ci_cls, ci_label = CI.get(pr.ci or "", ("none", "No checks"))
    name = pr.repo.split("/")[1]
    h = _hours(mv.since, now)
    clock = clock_class(mv.lane, h, target)
    who = (
        f'<span class="you-tag">{_icon("i-user")}You</span>'
        if mv.role == "mine"
        else f'<span class="who">{_e(pr.author)}</span>'
    )
    ci_text = f"CI {ci_label.lower()}"
    meta = (
        f'<span class="ci {ci_cls}" role="img" title="{ci_text}" aria-label="{ci_text}">'
        f"{_icon(ICONS[ci_cls])}</span>"
        f'<span class="num">#{pr.number}</span>'
        f'<span class="b-repo"><button type="button" class="repo-btn" data-repo-filter="'
        f'{_e(pr.repo.lower())}" title="Show only {_e(name)}">{_icon("i-repo")}{_e(name)}</button>'
        + _link(
            f"https://github.com/{pr.repo}",
            _icon("i-ext"),
            "repo-ext",
            f' title="Open {_e(name)} on GitHub" aria-label="Open {_e(name)} on GitHub"',
        )
        + f"</span>{who}"
    )
    if cls == "v-none":
        said = f'<span class="reason">{_e(detail or label)}</span>'
    else:
        small = f"<small>{_e(detail)}</small>" if detail else ""
        said = f'<span class="chip {cls}">{_icon(ICONS[cls])}{_e(label)}</span>{small}'
    icon = "i-alert" if clock == "late" else "i-clock"
    wait = WAITS[mv.why].format(fmt_wait(h))
    text = f"{pr.title} #{pr.number} {pr.author} {pr.repo}".lower()
    attrs = (
        f'data-pr="{_e(pr.repo.lower())}#{pr.number}" data-repo="{_e(pr.repo.lower())}"'
        f' data-number="{pr.number}" data-created="{_iso(pr.created_at)}"'
        f' data-updated="{_iso(pr.updated_at)}" data-since="{_iso(mv.since)}"'
        f' data-lane="{mv.lane}" data-why="{mv.why}" data-role="{mv.role}" data-text="{_e(text)}"'
    )
    edge = {"mine": " r-mine", "review": " r-review"}.get(mv.role, "")
    # A draft is told by its gray title; screen readers get the word.
    draft = ' <span class="sr-only">(Draft)</span>' if pr.is_draft else ""
    edge += " is-draft" if pr.is_draft else ""
    tab = ' title="Opens in a new tab"'
    title = _link(pr.url, f"{_e(pr.title)}{draft}{_icon('i-ext')}", "prlink", tab)
    return f"""        <div class="s-row{edge}" {attrs}>
          <div class="t">{title}<div class="s-meta">{meta}</div></div>
          <div class="wait"><span class="clock {clock}">{_icon(icon)}{_e(wait)}</span></div>
          <div class="s-v">{said}</div>
        </div>"""


def _lanes(prs: list[PR], owner: str, teams: set[str], now: datetime, target: float) -> str:
    """Every lane is on the page, so live.js can move rows into it; empty ones start hidden,
    except Your move, which says so."""
    moves = [(p, move(p, owner, teams)) for p in prs]
    out = []
    for key, heading, icon in LANES:
        here = sorted(
            ((p, m) for p, m in moves if m.lane == key),
            key=lambda pm: (pm[0].repo.lower(), -pm[0].number),  # by repo, newest first
        )
        rows = "\n".join(_row(p, m, owner, teams, now, target) for p, m in here)
        empty = ""
        if key == "me":
            done = f"{_icon('i-check')} You're all caught up."
            empty = f'\n        <div class="d-empty"{" hidden" if here else ""}>{done}</div>'
        hidden = " hidden" if not here and key != "me" else ""
        out.append(
            f"""  <section class="d-lane {key}" data-lane="{key}" aria-labelledby="lane-{key}"{
                hidden
            }>
    <h2 id="lane-{key}">{_icon(icon, "i")}{heading} <span class="count">{len(here)}</span></h2>
    <div class="card list">
{rows}{empty}
    </div>
  </section>"""
        )
    return "\n\n".join(out)


def _toolbar(prs: list[PR], repos: Iterable[str], owner: str, teams: set[str]) -> str:
    roles = [move(p, owner, teams).role for p in prs]
    counts = {"all": len(roles), **{k: roles.count(k) for k, _ in FILTERS[1:]}}
    seg = "".join(
        f'<button type="button" data-role="{k}" aria-pressed="{str(k == "all").lower()}">'
        f'{label} <span class="n">{counts[k]}</span></button>'
        for k, label in FILTERS
    )
    options = "".join(
        f'<option value="{_e(r.lower())}">{_e(r.split("/")[1])}</option>' for r in repos
    )
    sorts = "".join(f'<option value="{k}">{label}</option>' for k, label in SORTS)
    search = (
        '<input id="q" type="search" placeholder="Search title, #number, author, repo"'
        ' aria-label="Search PRs" autocomplete="off">'
    )
    options = f'<option value="all">All repos</option>{options}'
    repo = f'<select id="repo" aria-label="Repo">{options}</select>'
    sort = f'<select id="sort" aria-label="Sort by">{sorts}</select>'
    return f"""  <div class="toolbar" id="toolbar">
    <label class="search">{_icon("i-search", "i")}{search}</label>
    <div class="seg" role="group" aria-label="Show">{seg}</div>
    <div class="sel">{_icon("i-repo", "i")}{repo}</div>
    <div class="sel">{_icon("i-sort", "i")}{sort}</div>
    <button type="button" class="active-filter" id="clear-repo" hidden></button>
  </div>"""


def spark(values: list[float | None], cls: str) -> str:
    """A line through the days that have a median, skipping empty ones."""
    pts = [(i, v) for i, v in enumerate(values) if v is not None]
    if not pts:
        return '<div class="spark-empty"></div>'
    w, h = 200, 30
    top = max(v for _, v in pts) * 1.1 or 1.0
    xy = [(i / max(len(values) - 1, 1) * w, h - v / top * h) for i, v in pts]
    line = "".join(f"{'L' if n else 'M'}{x:.1f} {y:.1f}" for n, (x, y) in enumerate(xy))
    area = f"{line}L{xy[-1][0]:.1f} {h}L{xy[0][0]:.1f} {h}Z"
    x, y = xy[-1]
    return (
        f'<svg class="spark {cls}" viewBox="0 0 {w} {h}" preserveAspectRatio="none"'
        ' aria-hidden="true">'
        f'<path class="area" d="{area}"/><path class="line" d="{line}"/>'
        f'<circle cx="{x:.1f}" cy="{y:.1f}" r="2.5"/></svg>'
    )


def _kpi(title: str, stat: Stat, chart: str, detail: str, cls: str = "") -> str:
    attr = f" {cls}" if cls else ""
    return f"""    <div class="card b-kpi{attr}">
      <span class="k">{_e(title)}</span>
      <span class="big">{fmt_hours(stat.median)} {fmt_change(stat.change, "small")}</span>{chart}
      <span class="d">{_e(detail)}</span>
    </div>"""


def _plural(n: int, noun: str) -> str:
    return f"{n} {noun}" if n == 1 else f"{n} {noun}s"


def _kpis(everything: list[PR], owner: str, teams: set[str], now: datetime, target: float) -> str:
    w = Windows(now)
    mine = [p for p in everything if p.author.lower() == owner.lower()]
    reviews = list(my_first_reviews(everything, owner, teams))
    reviewed = list(time_to_first_review(mine))
    merges = list(time_to_merge(mine))
    you, got, merged = w.stat(reviews), w.stat(reviewed), w.stat(merges)
    share = within_target(you, target)
    within = f" · {share}% within {fmt_target(target)}" if share is not None else ""
    return "\n".join(
        [
            _kpi(
                "Your reviews",
                you,
                spark(daily_medians(reviews, now), "you"),
                f"Median to first review{within}",
                "you",
            ),
            _kpi(
                "Your PRs get reviewed in",
                got,
                spark(daily_medians(reviewed, now), "mine"),
                f"Median over {_plural(len(got.current), 'PR')}",
                "mine",
            ),
            _kpi(
                "Your PRs merge in",
                merged,
                spark(daily_medians(merges, now), "merged"),
                f"Median over {len(merged.current)} merged",
                "merged",
            ),
        ]
    )


def _cell(stat: Stat) -> str:
    if not stat.current:
        return '<td class="r">none</td>'
    trend = fmt_change(stat.change)
    extra = (
        f'<span class="avg">{trend} · {len(stat.current)}</span>'
        if trend
        else (f'<span class="avg">{len(stat.current)}</span>')
    )
    return (
        f'<td class="r">{fmt_hours(stat.median)}<span class="avg">avg {fmt_hours(stat.mean)}</span>'
        f"{extra}</td>"
    )


def _repo_row(label: str, prs: list[PR], w: Windows, cls: str = "") -> str:
    opened, _ = w.count(p.created_at for p in prs)
    merged, _ = w.count(p.merged_at for p in prs)
    first = w.stat(time_to_first_review(prs))
    merge = w.stat(time_to_merge(prs))
    attr = f' class="{cls}"' if cls else ""
    return (
        f"<tr{attr}><td>{label}</td>{_cell(first)}{_cell(merge)}"
        f'<td class="r">{opened}</td><td class="r">{merged}</td></tr>'
    )


def _config(repos: Iterable[str], owner: str, teams: set[str], now: datetime, target: float) -> str:
    """JSON for live.js, safe inside a <script> element."""
    config = {
        "owner": owner,
        "teams": sorted(teams),
        "repos": list(repos),
        "snapshot": _iso(now),
        "target": target,
        "marker": MARKER_RE.pattern,
        "verdict": VERDICT_RE.pattern,
        "verdicts": VERDICTS,
        "ci": CI,
        "icons": ICONS,
        "waits": WAITS,
    }
    return json.dumps(config).replace("<", "\\u003c")


def render(
    repos: dict[str, list[PR]],
    owner: str,
    teams: Iterable[str],
    now: datetime,
    tz: ZoneInfo,
    target: float = DEFAULT_TARGET,
    source: str = DEFAULT_SOURCE,
) -> str:
    teams = set(teams)
    w = Windows(now)
    everything = [p for prs in repos.values() for p in prs]
    open_prs = [p for p in everything if p.state == "OPEN"]
    rows = []
    for repo, prs in repos.items():
        name = _e(repo.split("/")[1])
        rows.append(_repo_row(_link(f"https://github.com/{repo}", name, "repo-link"), prs, w))
    rows.append(_repo_row("All three" if len(repos) == 3 else "All repos", everything, w, "all"))
    local = now.astimezone(tz)
    updated = f"{local:%b} {local.day}, {local.year}, {local.hour % 12 or 12}:{local:%M %p %Z}"
    return string.Template(TEMPLATE.read_text()).substitute(
        updated=_e(updated),
        kpis=_kpis(everything, owner, teams, now, target),
        toolbar=_toolbar(open_prs, repos, owner, teams),
        lanes=_lanes(open_prs, owner, teams, now, target),
        owner=_e(owner),
        rows="\n".join(f"          {row}" for row in rows),
        config=_config(repos, owner, teams, now, target),
        source=_e(source),
        live_v=_version(LIVE),
        logo_v=_version(LOGO),
    )


TEMPLATE = Path(__file__).with_name("pages_template.html")
LIVE = Path(__file__).with_name("pages_live.mjs")
LOGO = Path(__file__).parent.parent / "assets/chime-logo.svg"


def _version(path: Path) -> str:
    """A short hash of a file the page loads, for its URL: GitHub Pages lets browsers cache
    files for 10 minutes, so a new page must not get yesterday's live.js."""
    return hashlib.sha256(path.read_bytes()).hexdigest()[:10]


def build(
    gql: GraphQL,
    repos: list[str],
    owner: str,
    teams: list[str],
    now: datetime,
    tz: ZoneInfo,
    target: float = DEFAULT_TARGET,
    source: str = DEFAULT_SOURCE,
) -> str:
    since = now - 2 * WINDOW
    prs = {repo: fetch_prs(gql, repo, since) for repo in repos}
    return render(prs, owner, teams, now, tz, target, source)


def _list(value: str) -> list[str]:
    return [v.strip() for v in value.split(",") if v.strip()]


def _positive(value: str) -> float:
    hours = float(value)
    if not hours > 0:
        raise argparse.ArgumentTypeError("must be a positive number of hours")
    return hours


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="Build the public Jingles Board.")
    parser.add_argument("out_dir", nargs="?", default="_site")
    parser.add_argument(
        "--target-hours",
        type=_positive,
        default=DEFAULT_TARGET,
        help=f"review turnaround target (default {DEFAULT_TARGET:g})",
    )
    args = parser.parse_args(sys.argv[1:] if argv is None else argv)
    out = Path(args.out_dir)
    env = os.environ
    page = build(
        GraphQL(env.get("GITHUB_TOKEN")),
        _list(env.get("JINGLES_REPOS") or DEFAULT_REPOS),
        env.get("JINGLES_OWNER") or "jgchn",
        _list(env.get("JINGLES_TEAMS", "")),
        datetime.now(UTC),
        ZoneInfo(env.get("JINGLES_TIMEZONE") or "America/New_York"),
        args.target_hours,
        env.get("GITHUB_REPOSITORY") or DEFAULT_SOURCE,
    )
    out.mkdir(parents=True, exist_ok=True)
    (out / "index.html").write_text(page)
    (out / "live.js").write_text(LIVE.read_text())
    (out / "logo.svg").write_text(LOGO.read_text())
    print(f"wrote {out / 'index.html'}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
