"""Status page tests (owner: web)."""

import re
import sqlite3
from dataclasses import replace
from datetime import timedelta

import pytest
from fastapi.testclient import TestClient

from conftest import NOW, REPO, FakeGitHub, FakeLauncher, FakeLLM, FakeSender
from jingles import db
from jingles.chime.digest import deliver_digest
from jingles.config import Config, StatusPageConfig
from jingles.types import (
    DraftComment,
    DraftStatus,
    PRState,
    ReviewPayload,
    RunKind,
    RunRequest,
    RunResult,
    Trigger,
)
from jingles.web.app import create_app
from jingles.web.auth import Csrf

ME = "your-openshift-username"  # status_page.allowed_users in config.example.yaml
SHA = "a" * 40
MARKER = f"<!-- pr-reviewer sha={SHA} -->"


def posted_marker(draft_id: int) -> str:
    return f"<!-- pr-reviewer sha={SHA} draft={draft_id} -->"


DIFF = """diff --git a/sim/router.go b/sim/router.go
index 111..222 100644
--- a/sim/router.go
+++ b/sim/router.go
@@ -10,6 +10,7 @@ func route() {
     a := 1
     b := 2
     c := 3
-    d := old()
+    d := pick()
+    e := hit()
     f := 5
     g := 6
     h := 7
"""
COMMENTS = (
    DraftComment(
        path="sim/router.go",
        body="**Blocking:** <script>alert(1)</script> pick() ignores the cache.\n\n"
        "```suggestion\n\td := pickCached()\n```",
        line=13,
        side="RIGHT",
    ),
    DraftComment(path="sim/router.go", body="Nit: rename e.", line=14, start_line=13),
)


def _pr(conn: sqlite3.Connection, **overrides) -> db.PRRecord:
    pr = db.PRRecord(
        repo=REPO,
        number=1234,
        author="alice",
        title="Add <b>routing</b>",
        url=f"https://github.com/{REPO}/pull/1234",
        state=PRState.WAITING,
        gh_state="open",
        head_sha=SHA,
        last_activity_at=NOW,
        created_at=NOW,
        first_seen_at=NOW,
    )
    pr = replace(pr, **overrides)
    db.upsert_pr(conn, pr)
    return pr


def _run(conn: sqlite3.Connection, cost: float | None = 2.5, finish: bool = True) -> int:
    req = RunRequest(REPO, 1234, RunKind.REVIEWER, Trigger.REVIEW_REQUESTED, SHA, "manual")
    run_id = db.create_run(conn, req, "claude-opus-5-5", NOW)
    if finish:
        db.mark_run_started(conn, run_id, f"job-{run_id}", NOW)
        result = RunResult(run_id, ok=True, outcome="CONTINUE", cost_usd=cost)
        db.finish_run(conn, result, NOW)
    return run_id


def _draft(conn: sqlite3.Connection, body: str = f"Two findings.\n\n{MARKER}") -> int:
    payload = ReviewPayload(SHA, body, COMMENTS)
    return db.create_draft(conn, _run(conn), REPO, 1234, payload, NOW)


@pytest.fixture
def gh() -> FakeGitHub:
    fake = FakeGitHub()
    fake.diffs[(REPO, 1234)] = DIFF
    return fake


@pytest.fixture
def launcher() -> FakeLauncher:
    return FakeLauncher()  # no conn: the app calls it from a worker thread


@pytest.fixture
def client(cfg: Config, db_path, gh: FakeGitHub, launcher: FakeLauncher) -> TestClient:
    app = create_app(cfg, db_path, gh, launcher)
    app.state.clock = lambda: NOW
    return TestClient(app, headers={"X-Forwarded-User": ME})


def _csrf(client: TestClient, path: str) -> str:
    return re.search(r'name="csrf" value="([0-9a-f]+)"', client.get(path).text)[1]


def _post(client: TestClient, draft_id: int, **form: str):
    data = {"csrf": _csrf(client, f"/drafts/{draft_id}"), **form}
    return client.post(f"/drafts/{draft_id}/post", data=data, follow_redirects=False)


# --- auth ----------------------------------------------------------------------------


def test_healthz_needs_no_auth(cfg: Config, db_path, gh, launcher) -> None:
    anon = TestClient(create_app(cfg, db_path, gh, launcher))
    assert anon.get("/healthz").text == "ok"
    assert anon.get("/").status_code == 403


@pytest.mark.parametrize(
    "headers,status",
    [
        ({"X-Forwarded-User": "mallory"}, 403),
        ({"X-Forwarded-User": ME.upper()}, 200),
        ({"X-Forwarded-Email": ME}, 403),  # only the configured header counts
    ],
)
def test_identity_check(client: TestClient, headers: dict, status: int) -> None:
    client.headers.clear()
    assert client.get("/drafts", headers=headers).status_code == status


def test_identity_defaults_to_the_proxy_username_header() -> None:
    assert StatusPageConfig().identity_header == "X-Forwarded-User"


def test_identity_header_is_configurable(cfg: Config, db_path, gh, launcher) -> None:
    page = cfg.status_page.model_copy(
        update={"identity_header": "X-Forwarded-Email", "allowed_users": ["jchen@cluster.local"]}
    )
    app = create_app(cfg.model_copy(update={"status_page": page}), db_path, gh, launcher)
    anon = TestClient(app)
    assert anon.get("/drafts", headers={"X-Forwarded-Email": "jchen@cluster.local"}).is_success
    assert anon.get("/drafts", headers={"X-Forwarded-User": ME}).status_code == 403


def test_post_requires_csrf(client: TestClient, conn, gh: FakeGitHub) -> None:
    _pr(conn)
    draft_id = _draft(conn)
    for token in ("", "0" * 64):
        resp = client.post(f"/drafts/{draft_id}/post", data={"csrf": token, "include_0": "1"})
        assert resp.status_code == 403
    assert gh.posted == []
    assert db.get_draft(conn, draft_id).status is DraftStatus.PENDING


def test_csrf_token_is_bound_to_user() -> None:
    csrf = Csrf(b"secret")
    assert csrf.check("Me@x.com", csrf.token("me@x.com"))
    assert not csrf.check("other@x.com", csrf.token("me@x.com"))
    assert not Csrf().check("me@x.com", csrf.token("me@x.com"))  # new process, new secret


# --- list pages -------------------------------------------------------------------


def test_overview_shows_runs_spend_and_pause(client: TestClient, conn) -> None:
    _pr(conn)
    _run(conn, cost=3.0)
    _run(conn, finish=False)
    db.set_paused(conn, True)
    page = client.get("/").text
    assert "$3.00" in page and "of $20.00" in page and "of $140.00" in page
    assert "Paused" in page and "Queued (1)" in page
    assert 'http-equiv="refresh" content="30"' in page


def test_week_spend_starts_saturday(client: TestClient, conn) -> None:
    # NOW is Wednesday Dec 2; a run finished on Sunday Nov 29 counts for the week, not today.
    _pr(conn)
    run_id = _run(conn, finish=False)
    db.finish_run(conn, RunResult(run_id, ok=True, cost_usd=7.0), NOW - timedelta(days=3))
    page = client.get("/").text
    assert "$7.00 <span" in page and "$0.00 <span" in page


def test_pr_table_filters_and_escapes(client: TestClient, conn) -> None:
    _pr(conn)
    _pr(conn, number=99, repo="inference-sim/accuracy-dashboard", state=PRState.DONE)
    _pr(conn, number=7, state=PRState.UNTRACKED)
    page = client.get("/prs").text
    assert "#1234" in page and "#99" in page and "#7<" not in page
    assert "&lt;b&gt;routing&lt;/b&gt;" in page and "<b>routing" not in page
    assert "#99" not in client.get(f"/prs?repo={REPO}").text
    assert "#1234" not in client.get("/prs?state=DONE").text
    assert "#7<" in client.get("/prs?state=UNTRACKED").text


def test_pr_detail_and_transcript(client: TestClient, conn, cfg: Config) -> None:
    _pr(conn)
    run_id = _run(conn)
    req = RunRequest(REPO, 1234, RunKind.REVIEWER, Trigger.REVIEW_REQUESTED, SHA, "manual")
    db.create_run(conn, req, "m", NOW, config_sha="f00d" * 10)
    run_dir = cfg.cluster.run_dir(run_id)
    run_dir.mkdir(parents=True)
    (run_dir / "transcript.jsonl").write_text('{"type": "result"}\n')
    page = client.get(f"/prs/{REPO}/1234").text
    assert f"/runs/{run_id}/transcript" in page and "CONTINUE" in page and "$2.50" in page
    assert f'title="{"f00d" * 10}"><code>f00df00</code>' in page  # links via commit_url
    resp = client.get(f"/runs/{run_id}/transcript")
    assert resp.status_code == 200 and resp.headers["content-type"].startswith("text/plain")
    assert client.get(f"/prs/{REPO}/1").status_code == 404


@pytest.mark.parametrize("stored", ["/etc/passwd", "jingles.db", "../../jingles.db"])
def test_transcript_ignores_the_stored_path(client: TestClient, conn, cfg: Config, stored) -> None:
    _pr(conn)
    run_id = _run(conn, finish=False)
    db.finish_run(conn, RunResult(run_id, ok=False, transcript_path=stored), NOW)
    assert client.get(f"/runs/{run_id}/transcript").status_code == 404
    run_dir = cfg.cluster.run_dir(run_id)
    run_dir.mkdir(parents=True)
    (run_dir / "transcript.jsonl").symlink_to(cfg.cluster.db_path)
    assert client.get(f"/runs/{run_id}/transcript").status_code == 404
    (run_dir / "transcript.jsonl").unlink()
    (run_dir / "transcript.jsonl").write_text('{"type": "result"}\n')
    resp = client.get(f"/runs/{run_id}/transcript")
    assert resp.status_code == 200 and resp.text == '{"type": "result"}\n'


def test_drafts_list(client: TestClient, conn) -> None:
    _pr(conn, head_sha="b" * 40)
    draft_id = _draft(conn)
    page = client.get("/drafts").text
    assert f"/drafts/{draft_id}" in page and "1 blocking" in page and "1 nit" in page
    assert "PR changed" in page and 'content="30"' in page


# --- draft view -------------------------------------------------------------------


def test_draft_view_renders_safely_with_context(client: TestClient, conn) -> None:
    _pr(conn)
    draft_id = _draft(conn, body=f"See <img src=x onerror=alert(1)> below.\n\n{MARKER}")
    page = client.get(f"/drafts/{draft_id}").text
    assert "<script>" not in page and "&lt;script&gt;" in page
    assert "<img" not in page
    assert "pr-reviewer sha" not in page  # marker never reaches the edit box
    assert "sim/router.go:13" in page and "sim/router.go:13-14" in page
    assert "Blocking</span>" in page and "Nit</span>" in page
    assert "d := pick()" in page and "c := 3" in page  # commented line plus context
    assert "pickCached()" in page and "Before" in page
    assert 'name="include_0" value="1" checked' in page
    assert "http-equiv" not in page  # no auto-refresh while editing
    assert "PR changed since this review" not in page


def test_stale_banner(client: TestClient, conn) -> None:
    _pr(conn, head_sha="b" * 40)
    page = client.get(f"/drafts/{_draft(conn)}").text
    assert "PR changed since this review" in page


def test_diff_failure_still_renders(client: TestClient, conn, gh: FakeGitHub) -> None:
    def boom(repo: str, number: int) -> str:
        raise RuntimeError("diff down")

    gh.get_pr_diff = boom
    _pr(conn)
    page = client.get(f"/drafts/{_draft(conn)}").text
    assert "load the PR diff" in page and "pick() ignores" in page


# --- actions ----------------------------------------------------------------------


def test_post_review_sends_checked_comments(client: TestClient, conn, gh: FakeGitHub) -> None:
    _pr(conn)
    draft_id = _draft(conn)
    resp = _post(client, draft_id, body="Edited body.\r\n", include_0="1", comment_0="Fixed.\r\n")
    assert resp.status_code == 303
    (posted,) = gh.posted
    assert posted.commit_id == SHA and posted.number == 1234
    assert posted.body == f"Edited body.\n\n{posted_marker(draft_id)}"
    assert [c.body for c in posted.comments] == ["Fixed."]
    assert posted.comments[0].line == 13 and posted.comments[0].side == "RIGHT"

    draft = db.get_draft(conn, draft_id)
    assert draft.status is DraftStatus.POSTED and draft.posted_review_url.endswith("review-1")
    (fb,) = db.list_finding_feedback(conn)
    assert (fb.signal, fb.source, fb.line, fb.draft_id) == ("bad", "dropped_comment", 14, draft_id)
    assert fb.finding == COMMENTS[1].body
    page = client.get(f"/drafts/{draft_id}").text
    assert "View the review on GitHub" in page and "pullrequestreview-1" in page


def test_double_post_sends_once(client: TestClient, conn, gh: FakeGitHub) -> None:
    _pr(conn)
    draft_id = _draft(conn)
    token = _csrf(client, f"/drafts/{draft_id}")
    for _ in range(2):
        client.post(f"/drafts/{draft_id}/post", data={"csrf": token, "include_0": "1"})
    assert len(gh.posted) == 1


def test_post_skips_draft_claimed_elsewhere(client: TestClient, conn, gh: FakeGitHub) -> None:
    _pr(conn)
    draft_id = _draft(conn)
    assert db.claim_draft_for_posting(conn, draft_id)  # another worker is posting it
    assert _post(client, draft_id, include_0="1").status_code == 303
    assert gh.posted == []


def test_marker_synthesized_when_missing(client: TestClient, conn, gh: FakeGitHub) -> None:
    _pr(conn)
    draft_id = _draft(conn, body="No marker here.")
    _post(client, draft_id)
    assert gh.posted[0].body == f"No marker here.\n\n{posted_marker(draft_id)}"


def test_post_failure_keeps_draft_and_edits(client: TestClient, conn, gh: FakeGitHub) -> None:
    def reject(*args, **kwargs) -> str:
        raise RuntimeError("422 line not in diff")

    gh.post_review = reject
    _pr(conn)
    draft_id = _draft(conn)
    resp = _post(client, draft_id, body="My <edit>", comment_0="kept text")
    assert resp.status_code == 502
    assert "line not in diff" in resp.text and "My &lt;edit&gt;" in resp.text
    assert 'name="include_0" value="1" >' in resp.text  # unchecked stays unchecked
    assert db.get_draft(conn, draft_id).status is DraftStatus.PENDING
    assert db.list_finding_feedback(conn) == []


def test_discard(client: TestClient, conn, gh: FakeGitHub) -> None:
    _pr(conn)
    draft_id = _draft(conn)
    token = _csrf(client, f"/drafts/{draft_id}")
    client.post(f"/drafts/{draft_id}/discard", data={"csrf": token})
    assert db.get_draft(conn, draft_id).status is DraftStatus.DISCARDED
    assert _post(client, draft_id).status_code == 303 and gh.posted == []


def test_rereview_discards_and_enqueues(client: TestClient, conn, launcher) -> None:
    _pr(conn, head_sha="c" * 40)
    draft_id = _draft(conn)
    token = _csrf(client, f"/drafts/{draft_id}")
    for _ in range(2):  # a double click enqueues once
        resp = client.post(f"/drafts/{draft_id}/rereview", data={"csrf": token})
    assert resp.status_code == 200
    assert db.get_draft(conn, draft_id).status is DraftStatus.DISCARDED
    (req,) = launcher.requests
    assert (req.kind, req.trigger, req.head_sha, req.posting) == (
        RunKind.REVIEWER,
        Trigger.MANUAL,
        "c" * 40,
        "manual",
    )


def test_feedback_marks(client: TestClient, conn) -> None:
    _pr(conn)
    draft_id = _draft(conn)
    token = _csrf(client, f"/drafts/{draft_id}")
    url = f"/drafts/{draft_id}/comments/1/feedback"
    for signal in ("bad", "bad", "good"):
        resp = client.post(url, data={"csrf": token, "signal": signal, "comment_0": "draft edit"})
    assert resp.status_code == 200 and "marked good" in resp.text and "draft edit" in resp.text
    assert [f.signal for f in db.list_finding_feedback(conn)] == ["good", "bad"]
    assert client.post(url, data={"csrf": token, "signal": "meh"}).status_code == 400
    bad_index = f"/drafts/{draft_id}/comments/9/feedback"
    assert client.post(bad_index, data={"csrf": token, "signal": "good"}).status_code == 404


# --- controls (the status page's /pr pause, resume, digest) --------------------------


@pytest.fixture
def digests() -> list[int]:
    return []


@pytest.fixture
def controls(cfg: Config, db_path, gh, launcher, digests) -> TestClient:
    app = create_app(cfg, db_path, gh, launcher, send_digest_now=lambda: digests.append(1))
    app.state.clock = lambda: NOW
    return TestClient(app, headers={"X-Forwarded-User": ME})


def test_pause_and_resume_need_csrf(controls: TestClient, conn) -> None:
    for path in ("/pause", "/resume", "/digest"):
        assert controls.post(path, data={"csrf": "0" * 64}).status_code == 403
    assert not db.is_paused(conn)

    resp = controls.post("/pause", data={"csrf": _csrf(controls, "/")}, follow_redirects=False)
    assert resp.status_code == 303 and db.is_paused(conn)
    page = controls.get(resp.headers["location"]).text
    assert "Paused: no new Jobs will start" in page and 'formaction="/resume"' in page

    controls.post("/resume", data={"csrf": _csrf(controls, "/")})
    assert not db.is_paused(conn)


def test_send_digest_now_does_not_move_window(controls: TestClient, conn, digests) -> None:
    yesterday = NOW - timedelta(days=1)
    db.set_kv_time(conn, db.KV_LAST_DIGEST_AT, yesterday)
    assert controls.post("/digest", data={"csrf": ""}).status_code == 403
    assert digests == []

    page = controls.post("/digest", data={"csrf": _csrf(controls, "/")}).text
    assert digests == [1] and "Digest sent to your Slack DM." in page
    assert db.get_kv_time(conn, db.KV_LAST_DIGEST_AT) == yesterday


def test_end_to_end_digest_button_keeps_window(cfg: Config, db_path, gh, launcher, conn) -> None:
    sender = FakeSender(rich=False)
    app = create_app(
        cfg,
        db_path,
        gh,
        launcher,
        send_digest_now=lambda: deliver_digest(
            db_path, cfg, FakeLLM(cfg), sender, NOW, scheduled=False
        ),
    )
    ui = TestClient(app, headers={"X-Forwarded-User": ME})
    ui.post("/digest", data={"csrf": _csrf(ui, "/")})
    assert sender.texts[0].startswith("*Good morning!")
    assert db.get_kv_time(conn, db.KV_LAST_DIGEST_AT) is None


def test_failed_digest_shows_error(cfg: Config, db_path, gh, launcher) -> None:
    def boom() -> None:
        raise RuntimeError("secret detail")

    ui = TestClient(
        create_app(cfg, db_path, gh, launcher, send_digest_now=boom),
        headers={"X-Forwarded-User": ME},
    )
    resp = ui.post("/digest", data={"csrf": _csrf(ui, "/")})
    assert resp.status_code == 502 and "send the digest" in resp.text
    assert "secret detail" not in resp.text


def test_overview_shows_slack_mode_and_digest_times(controls: TestClient, cfg, db_path, gh):
    page = controls.get("/").text
    assert "Slack: webhook mode" in page and "Send digest now" in page
    assert "none yet" in page and "next: Dec 3 08:00" in page
    slack = cfg.slack.model_copy(update={"mode": "app"})
    app = create_app(cfg.model_copy(update={"slack": slack}), db_path, gh, FakeLauncher())
    page = TestClient(app, headers={"X-Forwarded-User": ME}).get("/").text
    assert "Slack: app mode" in page and "Send digest now" not in page  # no sender wired
