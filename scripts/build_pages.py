"""Build the public Jingles PR board for GitHub Pages (DESIGN.md 6.1).

Reads PUBLIC GitHub data only, through GraphQL (the workflow's GITHUB_TOKEN is used just
for its rate limit), and writes one static page: for each watched repo, its open PRs with
title, author, age, requested reviewers, CI state, and the verdict line of the owner's
latest submitted review that carries a Jingles marker; then turnaround metrics. No
drafts, transcripts, costs, or internal hostnames ever reach it, and all text is escaped.

The page then keeps itself current in the browser: live.js (scripts/pages_live.mjs) polls
GitHub's public API and patches the boards in place. It reads the owner, teams, and the
marker and verdict patterns from a config block this script embeds, so both sides parse
reviews the same way. The turnaround metrics only change when the workflow rebuilds.

Turnaround covers the last 30 days against the 30 before, by when each sample ended (a
review submitted or a PR merged inside the window). A PR's start is when it was opened,
or its first ready_for_review event if it started as a draft. Reviews by bots and by the
PR's author never count as a first review.

Usage: python scripts/build_pages.py [out_dir]   (default _site)
Env: GITHUB_TOKEN, JINGLES_OWNER (default jgchn), JINGLES_REPOS (comma-separated),
JINGLES_TEAMS (the owner's teams as org/slug, since team membership isn't public),
JINGLES_TIMEZONE (default America/New_York).
"""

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
MAX_TRIES = 5
MAX_WAIT_S = 300.0
PAGE_SIZE = 25
DEFAULT_REPOS = (
    "inference-sim/inference-sim,inference-sim/accuracy-dashboard,inference-sim/blis-config-search"
)
MARKER_RE = re.compile(r"<!-- pr-reviewer sha=\S+ draft=\d+ -->")
VERDICT_RE = re.compile(
    r"\*\*Verdict:\*\*\s*(Continue|Waiting on CI|Ready to merge|Recommend rejecting)\b"
    r"\s*(?:\((.*)\))?"
)
VERDICTS = {  # verdict text -> (chip class, chip label)
    "Ready to merge": ("v-ready", "Ready to merge"),
    "Continue": ("v-cont", "Changes needed"),
    "Waiting on CI": ("v-cont", "Waiting on CI"),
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
        commits(last: 1) { nodes { commit { statusCheckRollup { state } } } }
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
        reviews.append(Review(login, bot, _dt(r["submittedAt"]), r.get("body") or "", r["url"]))
    commits = node["commits"]["nodes"]
    rollup = commits[0]["commit"].get("statusCheckRollup") if commits else None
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


@dataclass(frozen=True)
class MyReviews:
    reviews: int
    prs: int
    jingles: int
    previous: int


def my_reviews(prs: Iterable[PR], owner: str, w: Windows) -> MyReviews:
    mine = [(pr, r) for pr in prs for r in pr.reviews if r.author.lower() == owner.lower()]
    current = [(pr, r) for pr, r in mine if w.which(r.submitted_at) == 0]
    return MyReviews(
        reviews=len(current),
        prs=len({(pr.repo, pr.number) for pr, _ in current}),
        jingles=sum(has_marker(r.body) for _, r in current),
        previous=sum(w.which(r.submitted_at) == 1 for _, r in mine),
    )


def verdict(pr: PR, owner: str) -> tuple[str, str, str]:
    """(chip class, label, detail) from my latest submitted review with a Jingles marker."""
    marked = [r for r in pr.reviews if r.author.lower() == owner.lower() and has_marker(r.body)]
    if marked:
        m = VERDICT_RE.search(marked[-1].body)
        if m:
            cls, label = VERDICTS[m[1]]
            return cls, label, (m[2] or "").strip()
        return "v-none", "Reviewed", "No verdict line"
    if not pr.requested:
        return "v-none", "Not reviewed yet", "No reviewer requested"
    if owner.lower() not in {r.lower() for r in pr.requested}:
        return "v-none", "Not reviewed yet", f"Not requested from {owner}"
    return "v-none", "Not reviewed yet", ""


# --- rendering ---------------------------------------------------------------------


def fmt_hours(h: float | None) -> str:
    if h is None:
        return "none"
    if h < 24:
        return f"{h:.1f}h" if h < 10 else f"{h:.0f}h"
    return f"{h / 24:.1f}d"


def fmt_change(delta: float | None) -> str:
    """▲ slower (red), ▼ faster (green); empty without a previous window."""
    if delta is None:
        return ""
    if abs(delta) < 0.05:
        return '<span class="trend-flat">no change</span>'
    cls, arrow = ("trend-up", "▲") if delta > 0 else ("trend-down", "▼")
    return f'<span class="{cls}">{arrow} {fmt_hours(abs(delta))}</span>'


def _age(created: datetime, now: datetime) -> str:
    hours = int((now - created).total_seconds() // 3600)
    return f"{hours // 24}d" if hours >= 24 else f"{max(hours, 0)}h"


def _e(text: object) -> str:
    return html.escape(str(text), quote=True)


def _href(url: str) -> str:
    return _e(url) if url.startswith("https://github.com/") else "#"


CI = {
    "SUCCESS": ("pass", "Passing"),
    "FAILURE": ("fail", "Failing"),
    "ERROR": ("fail", "Failing"),
    "PENDING": ("pending", "Running"),
    "EXPECTED": ("pending", "Running"),
}


def _iso(when: datetime) -> str:
    return when.strftime("%Y-%m-%dT%H:%M:%SZ")  # GitHub's own format, so live.js can compare


def _row(pr: PR, owner: str, teams: set[str], now: datetime) -> str:
    cls, label, detail = verdict(pr, owner)
    mine = {owner.lower(), *(f"@{t.split('/')[-1]}".lower() for t in teams)}
    reviewers = (
        "".join(
            f'<span class="rv{" me" if r.lower() in mine else ""}">{_e(r)}</span>'
            for r in pr.requested
        )
        or '<span class="rv">none yet</span>'
    )
    ci_cls, ci_label = CI.get(pr.ci or "", ("none", "No checks"))
    draft = '<span class="draft-tag">Draft</span>' if pr.is_draft else ""
    detail_html = f'<span class="detail">{_e(detail)}</span>' if detail else ""
    title = f'<a href="{_href(pr.url)}">{_e(pr.title)}</a>'
    dot = '<span class="dot"></span>'
    cells = [
        f'<div class="title"><span class="num">#{pr.number}</span>{title}{draft}</div>',
        _labeled("Author", f'<span class="who">{_e(pr.author)}</span>'),
        _labeled("Age", f'<span class="age">{_age(pr.created_at, now)}</span>'),
        _labeled("Review requested", f'<span class="reviewers">{reviewers}</span>'),
        _labeled("CI", f'<span class="ci {ci_cls}">{dot}{ci_label}</span>'),
        f'<div class="verdict"><span class="chip {cls}">{dot}{_e(label)}</span>{detail_html}</div>',
    ]
    inner = "".join(f"\n        {c}" for c in cells)
    attrs = (
        f'data-pr="{_e(pr.repo.lower())}#{pr.number}" data-created="{_iso(pr.created_at)}"'
        f' data-updated="{_iso(pr.updated_at)}"'
    )
    return f'      <div class="row" role="row" {attrs}>{inner}\n      </div>'


def _labeled(label: str, inner: str) -> str:
    return f'<div class="cell"><span class="lbl">{label}</span>{inner}</div>'


def _board(i: int, repo: str, prs: list[PR], owner: str, teams: set[str], now: datetime) -> str:
    org, name = repo.split("/")
    rows = "\n".join(_row(p, owner, teams, now) for p in sorted(prs, key=lambda p: p.created_at))
    if not prs:
        rows = '      <div class="row empty">No open pull requests.</div>'
    head = "".join(
        f'<span role="columnheader">{h}</span>'
        for h in ("Pull request", "Author", "Age", "Review requested", "CI", "Jingles review")
    )
    return f"""  <section aria-labelledby="r{i}" data-repo="{_e(repo.lower())}">
    <div class="repo-head">
      <h2 id="r{i}"><span class="org">{_e(org)} /</span> {_e(name)}</h2>
      <span class="repo-meta">{len(prs)} open</span>
    </div>
    <div class="board" role="table" aria-label="Open PRs in {_e(name)}">
      <div class="row head" role="row">{head}</div>
{rows}
    </div>
  </section>"""


def _stat_card(title: str, stat: Stat, noun: str) -> str:
    n = len(stat.current)
    trend = fmt_change(stat.change)
    count = f"{n} merged" if noun == "merged" else _plural(n, noun)
    detail = f"{trend} · {count}" if trend else count
    avg = (
        f"<small>avg {fmt_hours(stat.mean)}</small>"
        if stat.current
        else "<small>no samples</small>"
    )
    return f"""      <div class="stat">
        <span class="k">{_e(title)}</span>
        <span class="v">{fmt_hours(stat.median)}{avg}</span>
        <span class="d">{detail}</span>
      </div>"""


def _plural(n: int, noun: str) -> str:
    return f"{n} {noun}" if n == 1 else f"{n} {noun}s"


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
        f"<tr{attr}><td>{_e(label)}</td>{_cell(first)}{_cell(merge)}"
        f'<td class="r">{opened}</td><td class="r">{merged}</td></tr>'
    )


def _config(repos: Iterable[str], owner: str, teams: set[str], now: datetime) -> str:
    """JSON for live.js, safe inside a <script> element."""
    config = {
        "owner": owner,
        "teams": sorted(teams),
        "repos": list(repos),
        "snapshot": _iso(now),
        "marker": MARKER_RE.pattern,
        "verdict": VERDICT_RE.pattern,
        "verdicts": VERDICTS,
        "ci": CI,
    }
    return json.dumps(config).replace("<", "\\u003c")


def render(
    repos: dict[str, list[PR]], owner: str, teams: Iterable[str], now: datetime, tz: ZoneInfo
) -> str:
    teams = set(teams)
    w = Windows(now)
    everything = [p for prs in repos.values() for p in prs]
    open_prs = {repo: [p for p in prs if p.state == "OPEN"] for repo, prs in repos.items()}
    chips = {"v-ready": 0, "v-cont": 0, "v-reject": 0, "v-none": 0}
    for p in (p for prs in open_prs.values() for p in prs):
        chips[verdict(p, owner)[0]] += 1
    chip_labels = {
        "v-ready": "ready to merge",
        "v-cont": "changes needed",
        "v-reject": "recommend rejecting",
        "v-none": "not reviewed yet",
    }
    summary = "\n".join(
        f'    <span class="chip {c}"><span class="dot"></span><b>{n}</b> {chip_labels[c]}</span>'
        for c, n in chips.items()
    )
    mine = [p for p in everything if p.author.lower() == owner.lower()]
    you = "\n".join(
        [
            _stat_card(
                "Your first review on others' PRs",
                w.stat(my_first_reviews(everything, owner, teams)),
                "PR",
            ),
            _stat_card("Your PRs: time to first review", w.stat(time_to_first_review(mine)), "PR"),
            _stat_card("Your PRs: time to merge", w.stat(time_to_merge(mine)), "merged"),
        ]
    )
    r = my_reviews(everything, owner, w)
    you += f"""
      <div class="stat">
        <span class="k">Reviews you submitted</span>
        <span class="v">{r.reviews}<small>on {_plural(r.prs, "PR")}</small></span>
        <span class="d">{r.jingles} via Jingles drafts · {r.previous} the 30 days before</span>
      </div>"""
    rows = [_repo_row(repo.split("/")[1], prs, w) for repo, prs in repos.items()]
    all_label = "All three" if len(repos) == 3 else "All repos"
    rows.append(_repo_row(all_label, everything, w, "all"))
    orgs = {repo.split("/")[0] for repo in repos}
    where = f"the {next(iter(orgs))} repos" if len(orgs) == 1 else "the watched repos"
    local = now.astimezone(tz)
    updated = f"{local:%b} {local.day}, {local.year}, {local.hour % 12 or 12}:{local:%M %p %Z}"
    boards = "\n\n".join(
        _board(i, repo, prs, owner, teams, now) for i, (repo, prs) in enumerate(open_prs.items(), 1)
    )
    table_rows = "\n".join(f"          {row}" for row in rows)
    return string.Template(TEMPLATE.read_text()).substitute(
        where=_e(where),
        updated=_e(updated),
        summary=summary,
        owner=_e(owner),
        you=you,
        rows=table_rows,
        boards=boards,
        config=_config(repos, owner, teams, now),
    )


TEMPLATE = Path(__file__).with_name("pages_template.html")
LIVE = Path(__file__).with_name("pages_live.mjs")


def build(
    gql: GraphQL,
    repos: list[str],
    owner: str,
    teams: list[str],
    now: datetime,
    tz: ZoneInfo,
) -> str:
    since = now - 2 * WINDOW
    return render({repo: fetch_prs(gql, repo, since) for repo in repos}, owner, teams, now, tz)


def _list(value: str) -> list[str]:
    return [v.strip() for v in value.split(",") if v.strip()]


def main(argv: list[str] | None = None) -> int:
    argv = sys.argv[1:] if argv is None else argv
    out = Path(argv[0] if argv else "_site")
    env = os.environ
    page = build(
        GraphQL(env.get("GITHUB_TOKEN")),
        _list(env.get("JINGLES_REPOS") or DEFAULT_REPOS),
        env.get("JINGLES_OWNER") or "jgchn",
        _list(env.get("JINGLES_TEAMS", "")),
        datetime.now(UTC),
        ZoneInfo(env.get("JINGLES_TIMEZONE") or "America/New_York"),
    )
    out.mkdir(parents=True, exist_ok=True)
    (out / "index.html").write_text(page)
    (out / "live.js").write_text(LIVE.read_text())
    print(f"wrote {out / 'index.html'}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
