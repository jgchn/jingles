"""scripts/build_pages.py over recorded GraphQL responses (httpx.MockTransport, no network)."""

import importlib.util
import json
import re
import sys
from dataclasses import replace
from datetime import UTC, datetime, timedelta
from zoneinfo import ZoneInfo

import httpx
import pytest

from conftest import REPO_ROOT

spec = importlib.util.spec_from_file_location("build_pages", REPO_ROOT / "scripts/build_pages.py")
bp = importlib.util.module_from_spec(spec)
sys.modules["build_pages"] = bp
spec.loader.exec_module(bp)

FIXTURES = REPO_ROOT / "tests/fixtures/pages"
NOW = datetime(2026, 12, 2, 13, 0, tzinfo=UTC)
TZ = ZoneInfo("America/New_York")
REPO = "inference-sim/inference-sim"
OTHERS = ["inference-sim/accuracy-dashboard", "inference-sim/blis-config-search"]
OWNER, TEAMS = "jgchn", ["inference-sim/maintainers"]


def _fixture(name: str) -> dict:
    return json.loads((FIXTURES / name).read_text())


def _gql(handler) -> "bp.GraphQL":
    slept: list[float] = []
    gql = bp.GraphQL("tok", httpx.Client(transport=httpx.MockTransport(handler)), slept.append)
    gql.slept = slept
    return gql


def _recorded(requests: list[dict]):
    def handler(req: httpx.Request) -> httpx.Response:
        body = json.loads(req.content)
        requests.append(body["variables"])
        if body["variables"]["name"] != "inference-sim":
            return httpx.Response(200, json=_fixture("empty.json"))
        page = "page2" if body["variables"]["after"] else "page1"
        return httpx.Response(200, json=_fixture(f"inference-sim_{page}.json"))

    return handler


@pytest.fixture
def prs() -> dict[int, "bp.PR"]:
    requests: list[dict] = []
    got = bp.fetch_prs(_gql(_recorded(requests)), REPO, NOW - 2 * bp.WINDOW)
    return {p.number: p for p in got}


# --- fetching ----------------------------------------------------------------------


def test_fetch_pages_until_older_than_the_window(prs) -> None:
    requests: list[dict] = []
    bp.fetch_prs(_gql(_recorded(requests)), REPO, NOW - 2 * bp.WINDOW)
    assert [r["after"] for r in requests] == [None, "Y3Vyc29yOjM="]  # page 2 was old enough
    assert sorted(prs) == [90, 101, 102, 103]  # #80 was last updated before the window


def test_token_is_sent_and_rate_limits_are_waited_out() -> None:
    calls: list[httpx.Request] = []

    def handler(req: httpx.Request) -> httpx.Response:
        calls.append(req)
        if len(calls) == 1:
            return httpx.Response(403, headers={"retry-after": "7"}, json={"message": "slow"})
        if len(calls) == 2:
            return httpx.Response(200, json={"errors": [{"type": "RATE_LIMITED"}]})
        return httpx.Response(200, json=_fixture("empty.json"))

    gql = _gql(handler)
    assert bp.fetch_prs(gql, REPO, NOW) == []
    assert gql.slept == [7.0, 120.0] and calls[0].headers["authorization"] == "Bearer tok"


def test_graphql_errors_fail_the_build() -> None:
    gql = _gql(lambda req: httpx.Response(200, json={"errors": [{"message": "bad field"}]}))
    with pytest.raises(RuntimeError, match="bad field"):
        bp.fetch_prs(gql, REPO, NOW)


# --- metric definitions ------------------------------------------------------------


def test_start_is_ready_for_review_for_a_draft_start(prs) -> None:
    assert prs[102].start == datetime(2026, 11, 26, tzinfo=UTC)  # was a draft until then
    assert prs[101].start == prs[101].created_at
    assert prs[103].start is None  # still a draft


def test_first_review_skips_bots_and_the_author(prs) -> None:
    assert bp.first_review(prs[101]) == datetime(2026, 11, 20, 15, tzinfo=UTC)  # bot skipped
    assert bp.first_review(prs[102]) == datetime(2026, 11, 26, 12, tzinfo=UTC)  # self skipped
    w = bp.Windows(NOW)
    stat = w.stat(bp.time_to_first_review(prs.values()))
    assert sorted(stat.current) == [6.0, 12.0] and stat.previous == [24.0]


def test_my_first_review_counts_from_a_team_request(prs) -> None:
    w = bp.Windows(NOW)
    stat = w.stat(bp.my_first_reviews(prs.values(), OWNER, TEAMS))
    assert stat.current == [5.0]  # team request 10:00, my review 15:00
    assert stat.previous == [51.0]  # #90: a direct request
    assert w.stat(bp.my_first_reviews(prs.values(), OWNER, [])).current == []  # no team, no #101
    assert stat.change == 5.0 - 51.0


def test_my_prs_time_to_merge(prs) -> None:
    mine = [p for p in prs.values() if p.author == OWNER]
    assert bp.Windows(NOW).stat(bp.time_to_merge(mine)).current == [48.0]


@pytest.mark.parametrize(
    ("age", "window"),
    [
        (timedelta(0), None),  # not before now
        (timedelta(seconds=1), 0),
        (bp.WINDOW, 0),
        (bp.WINDOW + timedelta(seconds=1), 1),
        (2 * bp.WINDOW, 1),
        (2 * bp.WINDOW + timedelta(seconds=1), None),
    ],
)
def test_window_boundaries(age: timedelta, window) -> None:
    assert bp.Windows(NOW).which(NOW - age) == window


def test_verdict_is_from_my_latest_marked_review(prs) -> None:
    assert bp.verdict(prs[101], OWNER) == ("v-cont", "Changes needed", "2 blocking, 1 should fix")
    assert bp.verdict(prs[103], OWNER) == ("v-none", "Not reviewed yet", "Requested directly")
    unmarked = replace(prs[101], reviews=prs[101].reviews[:1], requested=())
    assert bp.verdict(unmarked, OWNER) == ("v-none", "Not reviewed yet", "No reviewer requested")
    forged = bp.Review("mallory", False, NOW, prs[101].reviews[-1].body, "https://github.com/x")
    assert bp.verdict(replace(prs[103], reviews=(forged,)), OWNER)[0] == "v-none"


@pytest.mark.parametrize(
    ("changes", "detail"),
    [
        ({"requested": ("@maintainers",)}, "Requested via @maintainers"),
        ({"requested": ("carol",)}, "Not requested from jgchn"),
        ({"author": OWNER, "requested": ("carol", "dave")}, "Waiting on carol, dave"),
        ({"reviews": ("bob", 2, "", "APPROVED")}, "Approved by bob"),
        ({"reviews": ("bob", 2, "", "CHANGES_REQUESTED")}, "Changes requested by bob"),
    ],
)
def test_without_a_verdict_the_detail_says_why(changes, detail) -> None:
    if "reviews" in changes:
        changes = {**changes, "reviews": (_review(*changes["reviews"]),)}
    assert bp.verdict(_pr(**changes), OWNER, TEAMS) == ("v-none", "Not reviewed yet", detail)


# --- lanes -------------------------------------------------------------------------

T0 = datetime(2026, 12, 1, 9, tzinfo=UTC)
MARK = "<!-- pr-reviewer sha=abc123 draft=1 -->"


def _pr(**changes) -> "bp.PR":
    base = {
        "repo": REPO,
        "number": 7,
        "title": "Tune the scheduler",
        "url": f"https://github.com/{REPO}/pull/7",
        "author": "alice",
        "is_bot": False,
        "state": "OPEN",
        "is_draft": False,
        "created_at": T0,
        "updated_at": T0,
        "merged_at": None,
        "ready_at": None,
        "requested": (),
        "requests": (),
        "reviews": (),
        "ci": "SUCCESS",
        "ci_started": None,
    }
    return bp.PR(**{**base, **changes})


def _review(author: str, hours: float, body: str = "", state: str = "COMMENTED") -> "bp.Review":
    return bp.Review(author, False, _at(hours), body, "https://github.com/x", state)


def _said(verdict: str) -> str:
    return f"**Verdict:** {verdict} (details)\n\n{MARK}"


def _at(hours: float) -> datetime:
    return T0 + timedelta(hours=hours)


def test_a_team_review_request_is_my_move() -> None:
    pr = _pr(requested=("@maintainers",), requests=(("inference-sim/maintainers", _at(2)),))
    assert bp.move(pr, OWNER, TEAMS) == bp.Move("me", _at(2), "review", "review")
    assert bp.move(pr, OWNER, []).lane == "them"  # not my team
    reviewed = replace(pr, reviews=(_review(OWNER, 3),))
    assert bp.move(reviewed, OWNER, TEAMS).lane == "them"  # I reviewed since
    again = replace(reviewed, requests=(*pr.requests, ("jgchn", _at(5))), requested=("jgchn",))
    assert bp.move(again, OWNER, TEAMS) == bp.Move("me", _at(5), "review", "review")
    unseen = replace(reviewed, requested=("jgchn",))  # the re-request's event wasn't loaded
    assert bp.move(unseen, OWNER, TEAMS) == bp.Move("me", _at(3), "review", "review")


def test_my_pr_with_a_continue_verdict_is_my_move() -> None:
    pr = _pr(author=OWNER, requested=("bob",), reviews=(_review(OWNER, 3, _said("Continue")),))
    assert bp.move(pr, OWNER, TEAMS) == bp.Move("me", _at(3), "feedback", "mine")
    failing = replace(pr, ci="FAILURE", ci_started=_at(1))
    assert bp.move(failing, OWNER, TEAMS) == bp.Move("me", _at(1), "ci-failed", "mine")
    asked = _pr(author=OWNER, reviews=(_review("bob", 4, "", "CHANGES_REQUESTED"),))
    assert bp.move(asked, OWNER, TEAMS) == bp.Move("me", _at(4), "feedback", "mine")
    rerequested = replace(asked, requested=("bob",), requests=(("bob", _at(6)),))
    assert bp.move(rerequested, OWNER, TEAMS) == bp.Move("them", _at(6), "reviewers", "mine")


def test_my_changes_needed_verdict_on_their_pr_is_their_move() -> None:
    pr = _pr(reviews=(_review(OWNER, 5, _said("Continue")),))
    assert bp.move(pr, OWNER, TEAMS) == bp.Move("them", _at(5), "author", "other")
    rejected = _pr(reviews=(_review(OWNER, 6, _said("Recommend rejecting")),), ci="PENDING")
    assert bp.move(rejected, OWNER, TEAMS) == bp.Move("them", _at(6), "author", "other")


def test_running_ci_without_a_verdict_is_waiting_on_ci() -> None:
    pr = _pr(ci="PENDING", ci_started=_at(1), requested=("carol",))
    assert bp.move(pr, OWNER, TEAMS) == bp.Move("ci", _at(1), "ci", "other")
    assert bp.move(replace(pr, ci_started=None), OWNER, TEAMS).since == T0  # opened
    draft = replace(pr, author=OWNER, is_draft=True, ci_started=None, ready_at=None)
    assert bp.move(draft, OWNER, TEAMS) == bp.Move("ci", T0, "ci", "mine")


def test_a_ready_to_merge_verdict_is_ready_to_merge() -> None:
    pr = _pr(reviews=(_review(OWNER, 4, _said("Ready to merge")),))
    assert bp.move(pr, OWNER, TEAMS) == bp.Move("ready", _at(4), "ready", "other")
    assert bp.move(replace(pr, ci=None), OWNER, TEAMS).lane == "ready"  # no checks
    assert bp.move(replace(pr, ci="PENDING", ci_started=_at(5)), OWNER, TEAMS).lane == "ci"
    approved = _pr(author=OWNER, reviews=(_review("bob", 7, "", "APPROVED"),))
    assert bp.move(approved, OWNER, TEAMS) == bp.Move("ready", _at(7), "ready", "mine")


def test_prs_waiting_on_reviewers_are_their_move() -> None:
    requests = (("bob", _at(2)), ("carol", _at(8)))
    mine = _pr(author=OWNER, requested=("bob", "carol"), requests=requests)
    assert bp.move(mine, OWNER, TEAMS) == bp.Move("them", _at(8), "reviewers", "mine")
    ready = _at(10)
    drafted = replace(mine, ready_at=ready, requests=(("bob", _at(2)),))
    assert bp.move(drafted, OWNER, TEAMS).since == ready  # asked while still a draft
    assert bp.move(_pr(), OWNER, TEAMS) == bp.Move("them", T0, "author", "other")
    nobody = replace(mine, requested=())
    assert bp.move(nobody, OWNER, TEAMS) == bp.Move("them", T0, "author", "mine")


@pytest.mark.parametrize(
    ("hours", "text"),
    [(0.5, "30m"), (7.56, "7.5h"), (26.9, "26h"), (47.9, "47h"), (70, "2.9d")],
)
def test_wait_clock_durations(hours, text) -> None:
    assert bp.fmt_wait(hours) == text


def test_only_my_move_colors_the_clock() -> None:
    assert [bp.clock_class("me", h, 24) for h in (11.9, 12, 23.9, 24)] == [
        "ok",
        "warn",
        "warn",
        "late",
    ]
    assert bp.clock_class("them", 100, 24) == "idle"


# --- sparklines and target ---------------------------------------------------------


def _asked(number: int, asked_ago: float, took: float) -> "bp.PR":
    """Someone else's PR whose review was asked of me asked_ago hours ago, done in took."""
    asked = NOW - timedelta(hours=asked_ago)
    review = bp.Review(OWNER, False, asked + timedelta(hours=took), "", "https://github.com/x")
    return _pr(number=number, requests=((OWNER, asked),), reviews=(review,))


def test_daily_medians_and_share_within_target() -> None:
    prs = [
        _asked(1, 5, 2),  # ended 3h ago: today
        _asked(2, 10, 4),  # ended 6h ago: today
        _asked(3, 40, 30),  # ended 10h ago: today, over a 24h target
        _asked(4, 60, 1),  # ended 59h ago: two days back
        _asked(5, 24 * 40, 1),  # ended in the previous window
    ]
    samples = list(bp.my_first_reviews(prs, OWNER, TEAMS))
    days = bp.daily_medians(samples, NOW)
    assert len(days) == 30 and days[-1] == 4.0 and days[-3] == 1.0
    assert days[-2] is None and days.count(None) == 28  # days without samples stay empty
    stat = bp.Windows(NOW).stat(samples)
    assert bp.within_target(stat, 24) == 75 and bp.within_target(stat, 48) == 100
    assert bp.within_target(bp.Stat([], []), 24) is None


def test_sparkline_skips_empty_days() -> None:
    svg = bp.spark([None, 2.0, None, 4.0], "you")
    assert 'class="spark you"' in svg and svg.count("L") >= 1
    line = re.search(r'class="line" d="([^"]+)"', svg)[1]
    assert line.startswith("M66.7 ") and "L200.0 " in line and line.count("L") == 1
    assert bp.spark([None, None], "you") == '<div class="spark-empty"></div>'


@pytest.mark.parametrize(
    ("hours", "text"),
    [(None, "none"), (5.24, "5.2h"), (11.4, "11h"), (23.9, "24h"), (38.4, "1.6d")],
)
def test_durations(hours, text) -> None:
    assert bp.fmt_hours(hours) == text


# --- the page ----------------------------------------------------------------------


def test_page_shows_public_data_escaped_and_theme_toggle() -> None:
    page = bp.build(_gql(_recorded([])), [REPO, *OTHERS], OWNER, TEAMS, NOW, TZ)
    assert page.startswith("<!doctype html>") and '<html lang="en" data-theme="light">' in page
    assert "prefers-color-scheme" not in page and 'localStorage.setItem("jingles-theme"' in page
    assert "Add &lt;prefix&gt; cache &amp; routing" in page and "<prefix>" not in page
    assert page.count('<div class="s-row') == 2  # only open PRs on the board
    lanes = dict(re.findall(r'<section class="d-lane (\w+)"[^>]*?( hidden)?>', page))
    assert lanes == {"me": "", "them": "", "ci": " hidden", "ready": " hidden"}  # empty lanes hide
    assert '<div class="d-empty" hidden>' in page and "You're all caught up." in page
    late = '<span class="clock late"><svg class="i sm" aria-hidden="true"><use href="#i-alert"/>'
    assert late in page and "2.5d waiting on you</span>" in page  # only Your move is colored
    assert '<span class="clock idle">' in page and "11.9d with author</span>" in page
    assert '<span class="reason">Requested directly</span>' in page
    assert '<span class="chip v-cont">' in page and "<small>2 blocking, 1 should fix<" in page
    assert 'title="CI failing" aria-label="CI failing"' in page
    assert '<span class="sr-only">(Draft)</span>' in page
    assert 'class="draft"' not in page and page.count(" is-draft") == 1  # a gray title, no badge
    assert '<div class="s-row r-review is-draft"' in page  # #103 waits on my review
    assert '<span class="n">2</span>' in page and '<option value="clock">Waiting longest<' in page
    assert "Updated <strong>Dec 2, 2026, 8:00 AM EST</strong>" in page
    assert ">Your reviews<" in page and "5.0h <small" in page  # from the team request
    assert "100% within 24h" in page and page.count('<svg class="spark ') == 3
    assert "All three" in page and ">accuracy-dashboard</a></td>" in page
    assert not bp.MARKER_RE.search(page) and not re.search(r"draft=\d", page)  # no markers
    assert "—" not in page and "–" not in page


def test_page_carries_what_the_live_layer_needs() -> None:
    page = bp.build(_gql(_recorded([])), [REPO, *OTHERS], OWNER, TEAMS, NOW, TZ)
    raw = re.search(r'<script type="application/json" id="board-config">(.*?)</script>', page)[1]
    assert "<" not in raw  # can't close the script element
    config = json.loads(raw)
    assert config["marker"] == bp.MARKER_RE.pattern and config["verdict"] == bp.VERDICT_RE.pattern
    assert config["verdicts"] == {k: list(v) for k, v in bp.VERDICTS.items()}
    assert config["ci"] == {k: list(v) for k, v in bp.CI.items()}
    assert (config["owner"], config["teams"], config["repos"]) == (OWNER, TEAMS, [REPO, *OTHERS])
    assert config["snapshot"] == "2026-12-02T13:00:00Z"
    assert (config["target"], config["waits"]["review"]) == (24.0, "{} waiting on you")
    assert set(config["icons"]) >= {"v-ready", "v-cont", "fail", "pass"}
    assert (
        'data-pr="inference-sim/inference-sim#101" data-repo="inference-sim/inference-sim"'
        ' data-number="101" data-created="2026-11-20T09:00:00Z" data-updated="2026-11-30T09:00:00Z"'
        ' data-since="2026-11-20T15:00:00Z" data-lane="them" data-why="author" data-role="other"'
        in page
    )
    assert '<option value="inference-sim/accuracy-dashboard">accuracy-dashboard</option>' in page
    assert f'<script type="module" src="live.js?v={bp._version(bp.LIVE)}"></script>' in page
    assert '<span class="live" id="live" role="status" hidden>' in page


def test_every_link_opens_in_a_new_tab() -> None:
    page = bp.build(_gql(_recorded([])), [REPO, *OTHERS], OWNER, TEAMS, NOW, TZ)
    links = re.findall(r"<a [^>]*>", page)
    assert len(links) >= 2 + 2 + 3  # two PRs, their repos, the repo table
    assert all('target="_blank" rel="noopener noreferrer"' in a for a in links)


def test_the_target_is_configurable() -> None:
    page = bp.build(_gql(_recorded([])), [REPO], OWNER, TEAMS, NOW, TZ, target=4)
    assert "100% within 4h" not in page and "0% within 4h" in page  # the 5h review missed it
    raw = re.search(r'id="board-config">(.*?)</script>', page)[1]
    assert json.loads(raw)["target"] == 4
    assert bp.fmt_target(36) == "36h" and bp.fmt_target(1.5) == "1.5h"


def test_live_tests_mirror_the_embedded_patterns() -> None:
    js = (REPO_ROOT / "tests/test_pages_live.mjs").read_text()
    assert f"String.raw`{bp.MARKER_RE.pattern}`" in js
    assert f"String.raw`{bp.VERDICT_RE.pattern}`" in js


def test_main_writes_index(tmp_path, monkeypatch) -> None:
    gql = _gql(_recorded([]))
    monkeypatch.setattr(bp, "GraphQL", lambda token: gql)
    monkeypatch.setenv("JINGLES_REPOS", REPO)
    monkeypatch.setenv("JINGLES_TEAMS", TEAMS[0])
    monkeypatch.delenv("GITHUB_REPOSITORY", raising=False)  # CI sets it; the default is under test
    assert bp.main([str(tmp_path / "site"), "--target-hours", "12"]) == 0
    page = (tmp_path / "site/index.html").read_text()
    assert "Jingles <span>Board</span>" in page and "within 12h" in page
    assert 'href="https://github.com/jgchn/jingles"' in page
    with pytest.raises(SystemExit):
        bp.main([str(tmp_path / "site"), "--target-hours", "0"])
    assert (tmp_path / "site/live.js").read_text() == bp.LIVE.read_text()
    assert (tmp_path / "site/logo.svg").read_text() == bp.LOGO.read_text()


def test_pages_workflow_is_pinned_and_scoped() -> None:
    import yaml

    text = (REPO_ROOT / ".github/workflows/pages.yml").read_text()
    flow = yaml.safe_load(text)
    assert flow["permissions"] == {"contents": "read", "pages": "write", "id-token": "write"}
    assert {"schedule", "workflow_dispatch"} <= set(flow[True])  # YAML reads `on` as True
    uses = re.findall(r"uses: (\S+)", text)
    assert {u.split("@")[0] for u in uses} >= {
        "actions/configure-pages",
        "actions/upload-pages-artifact",
        "actions/deploy-pages",
    }
    assert all(re.fullmatch(r"[\w./-]+@[0-9a-f]{40}", u) for u in uses)
    assert "scripts/build_pages.py _site --target-hours" in text


def test_pages_ticker_keeps_one_self_renewing_rebuild_loop() -> None:
    import yaml

    text = (REPO_ROOT / ".github/workflows/pages-ticker.yml").read_text()
    flow = yaml.safe_load(text)
    assert flow["permissions"] == {"actions": "write"}  # only to start workflow runs
    assert {"schedule", "workflow_dispatch"} <= set(flow[True])
    assert flow["concurrency"] == {"group": "pages-ticker", "cancel-in-progress": False}
    (job,) = flow["jobs"].values()
    assert "uses" not in text  # no third-party actions to pin
    script = job["steps"][0]["run"]
    assert 'gh workflow run pages.yml --ref "$REF"' in script
    assert script.rstrip().endswith('gh workflow run pages-ticker.yml --ref "$REF"')
    loop_minutes = int(re.search(r"\+ (\d+) \* 60 \)\)", script)[1])
    assert loop_minutes + 10 < job["timeout-minutes"] < 360  # hands off before Actions' 6 h cap
    assert "left < EVERY * 60" in script  # the last sleep stops at the loop's end, for any interval
