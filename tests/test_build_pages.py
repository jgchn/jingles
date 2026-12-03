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


def test_my_prs_time_to_merge_and_review_counts(prs) -> None:
    w = bp.Windows(NOW)
    mine = [p for p in prs.values() if p.author == OWNER]
    assert w.stat(bp.time_to_merge(mine)).current == [48.0]
    r = bp.my_reviews(prs.values(), OWNER, w)
    assert (r.reviews, r.prs, r.jingles, r.previous) == (2, 2, 1, 1)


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
    assert bp.verdict(prs[103], OWNER) == ("v-none", "Not reviewed yet", "")
    unmarked = replace(prs[101], reviews=prs[101].reviews[:1], requested=())
    assert bp.verdict(unmarked, OWNER) == ("v-none", "Not reviewed yet", "No reviewer requested")
    forged = bp.Review("mallory", False, NOW, prs[101].reviews[-1].body, "https://github.com/x")
    assert bp.verdict(replace(prs[103], reviews=(forged,)), OWNER)[0] == "v-none"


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
    assert page.count('class="row" role="row"') == 2  # only open PRs on the boards
    assert (
        '<span class="rv me">jgchn</span>' in page
        and '<span class="draft-tag">Draft</span>' in page
    )
    assert '<span class="ci fail"><span class="dot"></span>Failing</span>' in page
    assert "<b>1</b> changes needed" in page and "<b>1</b> not reviewed yet" in page
    assert "Updated <strong>Dec 2, 2026, 8:00 AM EST</strong>" in page
    assert "All three" in page and "<td>accuracy-dashboard</td>" in page
    assert "5.0h<small>avg 5.0h</small>" in page  # my first review, from the team request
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
    assert (
        'data-pr="inference-sim/inference-sim#101" data-created="2026-11-20T09:00:00Z"'
        ' data-updated="2026-11-30T09:00:00Z"' in page
    )
    assert 'data-repo="inference-sim/accuracy-dashboard"' in page
    assert '<script type="module" src="live.js"></script>' in page
    assert '<span class="live" id="live" role="status" hidden>' in page


def test_live_tests_mirror_the_embedded_patterns() -> None:
    js = (REPO_ROOT / "tests/test_pages_live.mjs").read_text()
    assert f"String.raw`{bp.MARKER_RE.pattern}`" in js
    assert f"String.raw`{bp.VERDICT_RE.pattern}`" in js


def test_main_writes_index(tmp_path, monkeypatch) -> None:
    gql = _gql(_recorded([]))
    monkeypatch.setattr(bp, "GraphQL", lambda token: gql)
    monkeypatch.setenv("JINGLES_REPOS", REPO)
    assert bp.main([str(tmp_path / "site")]) == 0
    assert "Jingles <span>PR board</span>" in (tmp_path / "site/index.html").read_text()
    assert (tmp_path / "site/live.js").read_text() == bp.LIVE.read_text()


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
