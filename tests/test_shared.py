"""Tests for the shared modules: config, db, types (owner: integrator)."""

import re
import sqlite3
from dataclasses import replace
from datetime import time, timedelta

import pytest
from pydantic import ValidationError

from conftest import NOW, REPO, FakeGitHub, make_issue, make_pr
from jingles import db
from jingles.config import Config, load_config
from jingles.types import (
    DraftComment,
    DraftStatus,
    Outcome,
    PRState,
    ReviewPayload,
    RunKind,
    RunRequest,
    RunResult,
    RunStatus,
    Trigger,
    parse_result_line,
    parse_review,
    split_agent_marker,
)


def _req(kind: RunKind = RunKind.REVIEWER) -> RunRequest:
    return RunRequest(REPO, 1234, kind, Trigger.REVIEW_REQUESTED, "a" * 40, "manual")


# --- config ------------------------------------------------------------------------


def test_example_config_parses(cfg: Config) -> None:
    assert cfg.limits.agent_timeout == timedelta(minutes=60)
    assert cfg.review.stale_after == timedelta(hours=48)
    assert cfg.digest.time == time(8, 0)
    assert cfg.slack.quiet_window() == (time(20, 0), time(8, 0))
    assert cfg.posting_mode("alice") == "manual"
    assert not cfg.fixer_enabled_for("jgchn")


def test_model_aliases(cfg: Config) -> None:
    aliased = cfg.model_copy(
        update={
            "llm": cfg.llm.model_copy(update={"litellm_aliases": {"claude-opus-5-5": "opus-int"}})
        }
    )
    assert aliased.model_for("reviewer") == "opus-int"
    assert cfg.model_for("summary") == "claude-opus-5-5"


def test_config_rejects_typos(tmp_path) -> None:
    path = tmp_path / "c.yaml"
    path.write_text("owner: x\nrepos: [a/b]\nllm: {base_url: u}\nslack: {dm_user: U}\nlimitz: {}\n")
    with pytest.raises(ValidationError):
        load_config(path)


def test_load_config_from_env(monkeypatch, tmp_path) -> None:
    path = tmp_path / "c.yaml"
    path.write_text("owner: x\nrepos: [a/b]\nllm: {base_url: u}\nslack: {dm_user: U}\n")
    monkeypatch.setenv("JINGLES_CONFIG", str(path))
    assert load_config().owner == "x"


# --- types -------------------------------------------------------------------------


@pytest.mark.parametrize(
    ("kind", "text", "outcome", "detail"),
    [
        (RunKind.REVIEWER, "notes\nVERDICT: CONTINUE (2 blocking)", Outcome.CONTINUE, "2 blocking"),
        (RunKind.REVIEWER, "**VERDICT: READY**", Outcome.READY, None),
        (
            RunKind.FIXER,
            "STATUS: BLOCKED (ambiguous conflict)\n",
            Outcome.BLOCKED,
            "ambiguous conflict",
        ),
        (RunKind.FIXER, "STATUS: DONE\nVERDICT: READY", Outcome.DONE, None),
    ],
)
def test_parse_result_line(kind, text, outcome, detail) -> None:
    line = parse_result_line(kind, text)
    assert line and line.outcome == outcome and line.detail == detail


def test_parse_result_line_rejects_wrong_kind() -> None:
    assert parse_result_line(RunKind.REVIEWER, "STATUS: DONE") is None
    assert parse_result_line(RunKind.FIXER, "STATUS: READY") is None
    assert parse_result_line(RunKind.REVIEWER, "VERDICT: WAITING_ON_CI") is None  # retired


def test_split_agent_marker() -> None:
    body = "Looks good overall.\n\n<!-- pr-reviewer sha=abc -->"
    assert split_agent_marker(body) == ("Looks good overall.", "<!-- pr-reviewer sha=abc -->")
    assert split_agent_marker("plain") == ("plain", "")


def test_run_result_round_trip() -> None:
    comments = (DraftComment("x.go", "nit", line=3, side="RIGHT"),)
    review = ReviewPayload("a" * 40, "body", comments, "APPROVE", (7,), ((8, "+1"),))
    result = RunResult(1, True, Outcome.CONTINUE, "VERDICT: CONTINUE", cost_usd=1.5, review=review)
    assert RunResult.from_dict(result.to_dict()) == result
    assert review.to_dict()["comments"] == [
        {"path": "x.go", "body": "nit", "line": 3, "side": "RIGHT"}
    ]


def test_fake_github_satisfies_interface() -> None:
    gh = FakeGitHub()
    gh.add_pr(make_pr())
    assert [p.number for p in gh.list_open_prs(REPO)] == [1234]
    assert gh.post_review(REPO, 1234, "a" * 40, "b", []).html_url.endswith("-1")


# --- db ----------------------------------------------------------------------------


def _pr_record(**overrides) -> db.PRRecord:
    snap = make_pr()
    rec = db.PRRecord(
        repo=snap.repo,
        number=snap.number,
        author=snap.author,
        title=snap.title,
        url=snap.url,
        state=PRState.REVIEWING,
        gh_state="open",
        head_sha=snap.head_sha,
        last_activity_at=NOW,
        created_at=NOW,
        first_seen_at=NOW,
        review_requested_ever=True,
    )
    return replace(rec, **overrides)


def test_pr_round_trip(conn) -> None:
    rec = _pr_record(snoozed_until=NOW + timedelta(hours=1))
    db.upsert_pr(conn, rec)
    assert db.get_pr(conn, REPO, 1234) == rec
    db.update_pr(conn, REPO, 1234, state=PRState.WAITING, dirty=True)
    got = db.get_pr(conn, REPO, 1234)
    assert got.state is PRState.WAITING and got.dirty is True
    assert db.list_prs(conn, states=[PRState.WAITING]) == [got]
    with pytest.raises(ValueError):
        db.update_pr(conn, REPO, 1234, number=5)


def test_connect_adds_config_sha_to_an_old_runs_table(tmp_path) -> None:
    path = tmp_path / "old.db"
    old = sqlite3.connect(path)
    old.executescript(re.sub(r"\n *config_sha TEXT,[^\n]*", "", db.SCHEMA))  # version 1
    old.close()
    conn = db.connect(path)
    run_id = db.create_run(conn, _req(), "m", NOW, config_sha="a" * 40)
    assert db.get_run(conn, run_id).config_sha == "a" * 40
    conn.close()


def test_connect_adds_fix_columns_to_a_v3_runs_table(tmp_path) -> None:
    path = tmp_path / "v3.db"
    old = sqlite3.connect(path)
    v3 = re.sub(r",\n *fix_state TEXT[^\n]*\n *pushed_sha TEXT[^\n]*", "", db.SCHEMA)
    assert "fix_state" not in v3
    old.executescript(v3)
    old.close()
    conn = db.connect(path)
    run_id = db.create_run(conn, replace(_req(), kind=RunKind.FIXER), "m", NOW)
    db.finish_run(conn, RunResult(run_id, True, Outcome.CONTINUE), NOW)
    assert [r.id for r in db.list_pending_fixes(conn)] == [run_id]
    db.settle_fix(conn, RunResult(run_id, True, Outcome.BLOCKED, detail="x"), "b" * 40)
    run = db.get_run(conn, run_id)
    assert (run.fix_state, run.pushed_sha, run.outcome) == ("applied", "b" * 40, Outcome.BLOCKED)
    assert db.list_pending_fixes(conn) == []
    conn.close()


def test_failed_or_reviewer_runs_have_no_pending_fix(conn) -> None:
    fixer = db.create_run(conn, replace(_req(), kind=RunKind.FIXER), "m", NOW)
    db.finish_run(conn, RunResult(fixer, False, error="boom"), NOW)
    reviewer = db.create_run(conn, _req(), "m", NOW)
    db.finish_run(conn, RunResult(reviewer, True, Outcome.READY), NOW)
    assert db.list_pending_fixes(conn) == []


def test_run_lifecycle(conn) -> None:
    run_id = db.create_run(conn, _req(), "claude-opus-5-5", NOW)
    run = db.get_run(conn, run_id)
    assert run.status is RunStatus.QUEUED and db.get_run_by_token(conn, run.run_token) == run
    assert db.active_run(conn, REPO, 1234).id == run_id
    db.mark_run_started(conn, run_id, "jingles-review-x", NOW)
    db.finish_run(conn, RunResult(run_id, True, Outcome.READY, "VERDICT: READY", cost_usd=2.0), NOW)
    run = db.get_run(conn, run_id)
    assert run.status is RunStatus.SUCCEEDED and run.outcome is Outcome.READY
    assert db.active_run(conn, REPO, 1234) is None
    assert db.spend_since(conn, NOW - timedelta(hours=1)) == 2.0


def test_schema_6_migration_retires_waiting_on_ci(db_path) -> None:
    """A version 5 database gains the hold and draft event columns, and its WAITING_ON_CI
    runs, which no Outcome reads any more, become CONTINUE."""
    conn = db.connect(db_path)
    run_id = db.create_run(conn, _req(), "m", NOW)
    with conn:
        conn.execute("ALTER TABLE prs DROP COLUMN review_held_since")
        conn.execute("ALTER TABLE drafts DROP COLUMN event")
        conn.execute("UPDATE runs SET outcome='WAITING_ON_CI', status='succeeded'")
        conn.execute("INSERT INTO kv VALUES ('ci_finished:x#1', 'abc')")
    conn.close()
    conn = db.connect(db_path)
    assert db.get_run(conn, run_id).outcome is Outcome.CONTINUE
    assert db.get_kv(conn, "ci_finished:x#1") is None
    assert {"review_held_since"} <= {r["name"] for r in conn.execute("PRAGMA table_info(prs)")}
    assert {"event"} <= {r["name"] for r in conn.execute("PRAGMA table_info(drafts)")}
    conn.close()


def test_latest_review_counts_silent_runs_only_if_they_succeeded(conn) -> None:
    first = db.create_run(conn, _req(), "m", NOW)
    db.finish_run(conn, RunResult(first, True, Outcome.CONTINUE, head_sha="1" * 40), NOW)
    failed = db.create_run(conn, _req(), "m", NOW)
    db.finish_run(conn, RunResult(failed, False, error="crash", head_sha="2" * 40), NOW)
    assert db.latest_review(conn, REPO, 1234).head_sha == "1" * 40


def test_parse_review_requests() -> None:
    sha = "a" * 40
    raw = {
        "commit_id": sha,
        "body": "Ready.",
        "event": "APPROVE",
        "resolve": [3, 3, 4],
        "react": [{"comment_id": 5, "content": "+1"}, {"comment_id": 5, "content": "eyes"}],
    }
    review = parse_review(raw, sha)
    assert (review.event, review.resolve, review.react) == ("APPROVE", (3, 4), ((5, "+1"),))
    alone = parse_review({"resolve": [3]}, sha)  # nothing to post: commit_id may be left out
    assert alone.is_empty and alone.commit_id == sha and alone.resolve == (3,)
    with pytest.raises(ValueError, match="commit_id"):
        parse_review({"body": "x"}, sha)
    assert ReviewPayload(sha, "<!-- pr-reviewer sha=x -->").is_empty


def test_drafts_supersede(conn) -> None:
    payload = ReviewPayload("a" * 40, "body", (DraftComment("x.go", "nit", line=3),))
    first = db.create_draft(conn, db.create_run(conn, _req(), "m", NOW), REPO, 1234, payload, NOW)
    second = db.create_draft(conn, db.create_run(conn, _req(), "m", NOW), REPO, 1234, payload, NOW)
    assert db.get_draft(conn, first).status is DraftStatus.SUPERSEDED
    assert [d.id for d in db.list_drafts(conn)] == [second]
    assert db.get_draft(conn, second).comments == payload.comments
    assert not db.mark_draft_posted(conn, second, "u", "edited", [], NOW)  # not claimed
    assert db.claim_draft_for_posting(conn, second)
    assert not db.claim_draft_for_posting(conn, second)  # a second claim loses
    assert not db.mark_draft_discarded(conn, second)
    assert db.mark_draft_posted(conn, second, "https://x/review", "edited", [], NOW)
    posted = db.get_draft(conn, second)
    assert posted.status is DraftStatus.POSTED and posted.body == "edited" and posted.comments == ()
    assert db.list_drafts(conn) == []
    assert not db.release_draft(conn, second)  # posted stays posted


def test_draft_pending_review_lifecycle(conn) -> None:
    payload = ReviewPayload("a" * 40, "body")
    first = db.create_draft(conn, db.create_run(conn, _req(), "m", NOW), REPO, 1234, payload, NOW)
    assert db.claim_draft_for_posting(conn, first) and db.mark_draft_waiting(conn, first)
    # A waiting draft never reached GitHub, so a newer one supersedes it at once.
    second = db.create_draft(conn, db.create_run(conn, _req(), "m", NOW), REPO, 1234, payload, NOW)
    assert db.get_draft(conn, first).status is DraftStatus.SUPERSEDED
    assert db.claim_draft_for_posting(conn, second)
    assert db.mark_draft_on_github(conn, second, 77, "https://x#pullrequestreview-77", "b", [])
    assert db.get_draft_by_review_id(conn, 77).id == second
    third = db.create_draft(conn, db.create_run(conn, _req(), "m", NOW), REPO, 1234, payload, NOW)
    assert db.get_draft(conn, second).status is DraftStatus.ON_GITHUB  # until it's deleted
    live = [DraftStatus.PENDING, DraftStatus.ON_GITHUB]
    assert [d.id for d in db.list_drafts(conn, live)] == [third, second]
    assert db.mark_draft_submitted(conn, second, "https://x#pullrequestreview-77", NOW)
    assert not db.mark_draft_superseded(conn, second)  # already posted
    assert db.mark_draft_discarded(conn, third)
    assert db.get_draft(conn, second).posted_at == NOW


def test_issues_feedback_summaries_kv_teams(conn) -> None:
    db.upsert_issue(conn, make_issue(), NOW)
    db.upsert_issue(conn, make_issue(title="edited"), NOW + timedelta(hours=1))
    assert [i.title for i in db.list_issues_created_since(conn, NOW)] == ["edited"]

    db.add_finding_feedback(conn, REPO, 1234, "nit", "bad", "pending_review", NOW, path="x.go")
    assert db.list_finding_feedback(conn)[0].path == "x.go"

    db.put_summary(conn, "pr:k", "A summary.", "m", NOW)
    assert db.get_summary(conn, "pr:k") == "A summary."

    assert not db.is_paused(conn)
    db.set_paused(conn, True)
    assert db.is_paused(conn)
    db.set_kv_time(conn, db.KV_LAST_DIGEST_AT, NOW)
    assert db.get_kv_time(conn, db.KV_LAST_DIGEST_AT) == NOW

    db.replace_teams(conn, ["inference-sim/maintainers"], NOW)
    assert db.list_teams(conn) == ["inference-sim/maintainers"]
    assert db.teams_refreshed_at(conn) == NOW


def test_naive_datetime_rejected(conn) -> None:
    with pytest.raises(ValueError):
        db.set_kv_time(conn, "x", NOW.replace(tzinfo=None))
