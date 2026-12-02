"""Digest sections, Block Kit output, and the scheduled-only window rule."""

from datetime import timedelta

import pytest

from conftest import OWNER, REPO, FakeLLM, add_finished_run, add_pr, make_issue
from jingles import db
from jingles.chime.digest import build_digest, send_digest, window_start
from jingles.types import (
    AlertKind,
    Outcome,
    PRState,
    ReviewPayload,
)


def _text(msg) -> str:
    return "\n".join(b["text"]["text"] for b in msg.blocks)


def test_sections_and_block_kit(conn, cfg, now):
    add_pr(conn, 1, review_requested_ever=True, requested_via="inference-sim/maintainers")
    add_finished_run(conn, 1, Outcome.CONTINUE, "2 blocking")
    add_pr(conn, 2, author=OWNER)
    add_finished_run(conn, 2, Outcome.READY)
    add_pr(conn, 3, author="carol", created_at=now - timedelta(hours=2))
    add_pr(conn, 4, author="dave")  # old and not mine: in no section
    add_pr(conn, 5, state=PRState.DORMANT, last_activity_at=now - timedelta(days=4))
    db.upsert_issue(conn, make_issue(created_at=now - timedelta(hours=1)), now)
    run = add_finished_run(conn, 1, Outcome.CONTINUE, "2 blocking")
    db.create_draft(conn, run, REPO, 1, ReviewPayload("a" * 40, "body"), now)

    msg = build_digest(conn, cfg, FakeLLM(cfg), now)
    text = _text(msg)

    assert msg.blocks[0]["text"]["text"] == "*Good morning! Repo update for Wed Dec 2*"
    assert all(b["type"] == "section" for b in msg.blocks)
    assert (
        "*Needs your review* (1)\n• <https://github.com/inference-sim/inference-sim/pull/1|"
        "inference-sim#1> Summary of PR 1. Agent review: Continue (2 blocking). @alice, 3d old,"
        " via team @inference-sim/maintainers." in text
    )
    assert (
        "*Your PRs* (1)\n• <" in text and "Summary of PR 2. Agent review: Ready to merge." in text
    )
    assert "*New PRs since yesterday* (1)" in text and "Summary of PR 3. @carol" in text
    assert "*New issues since yesterday* (1)" in text
    assert "Summary of Simulator crashes when batch size is zero. @frank" in text
    assert "*Gone quiet* (1)" in text and "No updates for 4 days." in text
    assert "<https://jingles-jchen.apps.example.com/drafts|1 review waiting to post>" in text
    assert "PR 4" not in text
    assert msg.text.startswith("Good morning! Repo update for Wed Dec 2: Needs your review (1)")


def test_empty_sections_omitted(conn, cfg, now):
    msg = build_digest(conn, cfg, FakeLLM(cfg), now)
    assert _text(msg).endswith("Nothing new today.")
    assert "Needs your review" not in _text(msg) and "waiting to post" not in _text(msg)


def test_snoozed_and_closed_prs_left_out(conn, cfg, now):
    add_pr(conn, 1, review_requested_ever=True, snoozed_until=now + timedelta(hours=1))
    add_pr(conn, 2, review_requested_ever=True, gh_state="merged")
    add_pr(conn, 3, review_requested_ever=True, snoozed_until=now - timedelta(hours=1))
    text = _text(build_digest(conn, cfg, FakeLLM(cfg), now))
    assert "#1>" not in text and "#2>" not in text and "#3>" in text


def test_llm_failure_falls_back_to_titles_once(conn, cfg, now, alert, alerts):
    add_pr(conn, 1, review_requested_ever=True, title="Fix <b>&co")
    add_pr(conn, 2, review_requested_ever=True)
    llm = FakeLLM(cfg, fail=True)
    text = _text(build_digest(conn, cfg, llm, now, alert))
    assert "Fix &lt;b&gt;&amp;co." in text and "PR 2." in text
    assert len(llm.prompts) == 1  # stopped calling the LLM after the first failure
    assert [k for k, _ in alerts] == [AlertKind.LITELLM]


def test_window_defaults_to_24h_then_follows_scheduled_digest(conn, cfg, now):
    assert window_start(conn, cfg, now) == now - timedelta(hours=24)
    sent = []
    send_dm = lambda text, blocks: sent.append(text)  # noqa: E731

    send_digest(conn, cfg, FakeLLM(cfg), send_dm, now, scheduled=False)
    assert db.get_kv_time(conn, db.KV_LAST_DIGEST_AT) is None

    send_digest(conn, cfg, FakeLLM(cfg), send_dm, now, scheduled=True)
    assert db.get_kv_time(conn, db.KV_LAST_DIGEST_AT) == now
    assert len(sent) == 2


def test_on_demand_digest_does_not_shrink_next_window(conn, cfg, now):
    yesterday = now - timedelta(days=1)
    db.set_kv_time(conn, db.KV_LAST_DIGEST_AT, yesterday)
    add_pr(conn, 7, author="erin", created_at=now - timedelta(hours=3))
    llm = FakeLLM(cfg)
    send_dm = lambda text, blocks: None  # noqa: E731

    send_digest(conn, cfg, llm, send_dm, now - timedelta(hours=1), scheduled=False)
    assert db.get_kv_time(conn, db.KV_LAST_DIGEST_AT) == yesterday
    assert "#7>" in _text(build_digest(conn, cfg, llm, now))


def test_failed_send_keeps_window(conn, cfg, now):
    def send_dm(text, blocks):
        raise RuntimeError("slack down")

    with pytest.raises(RuntimeError):
        send_digest(conn, cfg, FakeLLM(cfg), send_dm, now, scheduled=True)
    assert db.get_kv_time(conn, db.KV_LAST_DIGEST_AT) is None


def test_long_sections_split_under_slack_limit(conn, cfg, now):
    for n in range(60):
        add_pr(conn, n + 1, review_requested_ever=True, title="x" * 200)
    msg = build_digest(conn, cfg, FakeLLM(cfg), now)
    assert len(msg.blocks) > 2
    assert all(len(b["text"]["text"]) <= 3000 for b in msg.blocks)


def test_too_large_pr_says_skipped(conn, cfg, now):
    add_pr(conn, 1, review_requested_ever=True, additions=2900, deletions=200)
    add_pr(conn, 2, author=OWNER, additions=5000)
    add_finished_run(conn, 2, Outcome.READY)  # a manual review of the current head
    text = _text(build_digest(conn, cfg, FakeLLM(cfg), now))
    assert "Summary of PR 1. Agent review: too large, skipped (3,100 changed lines)." in text
    assert "Summary of PR 2. Agent review: Ready to merge." in text
