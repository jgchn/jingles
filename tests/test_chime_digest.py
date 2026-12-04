"""Digest sections, Block Kit output, and the scheduled-only window rule."""

from datetime import timedelta

import pytest

from conftest import OWNER, REPO, FakeLLM, FakeSender, add_finished_run, add_pr, make_issue
from jingles import db
from jingles.chime.digest import build_digest, send_digest, window_start
from jingles.types import (
    AlertKind,
    Outcome,
    PRState,
    ReviewPayload,
    RunKind,
    RunRequest,
    Trigger,
)

STATUS = "Running: 0 active, 0 queued runs. $0.00 spent today."


def _text(msg) -> str:
    return "\n".join(b["text"]["text"] for b in msg.blocks)


def test_held_reviews_say_what_they_wait_for(conn, cfg, now):
    add_pr(conn, 1, review_requested_ever=True, review_held_since=now, checks_state="pending")
    add_finished_run(conn, 1, Outcome.CONTINUE)
    add_pr(conn, 2, author=OWNER, review_held_since=now, checks_state="failure")
    text = _text(build_digest(conn, cfg, FakeLLM(cfg), now))
    assert "Agent review: Continue. Waiting on green CI. @alice" in text
    assert "Summary of PR 2. CI failed, waiting on the author." in text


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
    draft = db.create_draft(conn, run, REPO, 1, ReviewPayload("a" * 40, "body"), now)
    db.claim_draft_for_posting(conn, draft)
    db.mark_draft_on_github(conn, draft, 9, "https://github.com/x#pullrequestreview-9", "b", [])

    msg = build_digest(conn, cfg, FakeLLM(cfg), now)
    text = _text(msg)

    assert msg.blocks[0]["text"]["text"] == "*Good morning! Repo update for Wed Dec 2*"
    assert msg.blocks[1]["text"]["text"] == STATUS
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
    assert (
        "*Drafts waiting on GitHub* (1)\n• <https://github.com/inference-sim/inference-sim/pull/1|"
        "inference-sim#1> PR 1. Pending review, ready to submit." in text
    )
    assert "PR 4" not in text
    assert msg.text.startswith("Good morning! Repo update for Wed Dec 2: Needs your review (1)")


def test_empty_sections_omitted(conn, cfg, now):
    msg = build_digest(conn, cfg, FakeLLM(cfg), now)
    assert _text(msg).endswith(f"{STATUS}\nNothing new today.")
    assert "Needs your review" not in _text(msg) and "Drafts waiting" not in _text(msg)


def test_status_line_counts_runs_spend_and_pause(conn, cfg, now):
    req = RunRequest(REPO, 1, RunKind.REVIEWER, Trigger.NEW_PR, "a" * 40, "manual")
    db.mark_run_started(conn, db.create_run(conn, req, "m", now), "job", now)
    db.create_run(conn, req, "m", now)
    db.create_run(conn, req, "m", now)
    db.set_paused(conn, True)
    msg = build_digest(conn, cfg, FakeLLM(cfg), now, plain=True)
    assert "Paused: 1 active, 2 queued runs. $0.00 spent today." in msg.text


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
    sender = FakeSender()

    send_digest(conn, cfg, FakeLLM(cfg), sender, now, scheduled=False)
    assert db.get_kv_time(conn, db.KV_LAST_DIGEST_AT) is None

    send_digest(conn, cfg, FakeLLM(cfg), sender, now, scheduled=True)
    assert db.get_kv_time(conn, db.KV_LAST_DIGEST_AT) == now
    assert len(sender.sent) == 2 and sender.sent[0][1]  # Block Kit for a rich sender


def test_on_demand_digest_does_not_shrink_next_window(conn, cfg, now):
    yesterday = now - timedelta(days=1)
    db.set_kv_time(conn, db.KV_LAST_DIGEST_AT, yesterday)
    add_pr(conn, 7, author="erin", created_at=now - timedelta(hours=3))
    llm = FakeLLM(cfg)
    send_digest(conn, cfg, llm, FakeSender(), now - timedelta(hours=1), scheduled=False)
    assert db.get_kv_time(conn, db.KV_LAST_DIGEST_AT) == yesterday
    assert "#7>" in _text(build_digest(conn, cfg, llm, now))


def test_failed_send_keeps_window(conn, cfg, now):
    sender = FakeSender(error=RuntimeError("slack down"))
    with pytest.raises(RuntimeError):
        send_digest(conn, cfg, FakeLLM(cfg), sender, now, scheduled=True)
    assert db.get_kv_time(conn, db.KV_LAST_DIGEST_AT) is None


def test_long_sections_split_under_slack_limit(conn, cfg, now):
    for n in range(60):
        add_pr(conn, n + 1, review_requested_ever=True, title="x" * 200)
    msg = build_digest(conn, cfg, FakeLLM(cfg), now)
    assert len(msg.blocks) > 2
    assert all(len(b["text"]["text"]) <= 3000 for b in msg.blocks)


def test_plain_digest_has_same_sections_without_block_kit(conn, cfg, now):
    add_pr(conn, 1, review_requested_ever=True, title="Fix <b>&co")
    add_pr(conn, 2, author=OWNER)
    add_pr(conn, 3, author="carol", created_at=now - timedelta(hours=2))
    add_pr(conn, 5, state=PRState.DORMANT, last_activity_at=now - timedelta(days=4))
    db.upsert_issue(conn, make_issue(created_at=now - timedelta(hours=1)), now)
    run = add_finished_run(conn, 1, Outcome.CONTINUE, "2 blocking")
    draft = db.create_draft(conn, run, REPO, 1, ReviewPayload("a" * 40, "body"), now)
    db.claim_draft_for_posting(conn, draft)
    db.mark_draft_waiting(conn, draft)

    msg = build_digest(conn, cfg, FakeLLM(cfg, fail=True), now, plain=True)

    assert msg.blocks == []
    url = f"https://github.com/{REPO}/pull"
    header = "Good morning! Repo update for Wed Dec 2"
    assert msg.text.startswith(f"{header}\n{STATUS}\n\nNeeds your review (1)\n• ")
    link = f"<{url}/1|inference-sim#1>"
    assert f"• {link} Fix &lt;b&gt;&amp;co. Agent review: Continue" in msg.text
    headers = [line for line in msg.text.splitlines() if line.endswith(")") and "•" not in line]
    assert headers == [
        "Needs your review (1)",
        "Your PRs (1)",
        "New PRs since yesterday (1)",
        "New issues since yesterday (1)",
        "Gone quiet (1)",
        "Drafts waiting on GitHub (1)",
    ]
    assert f"• {link} Fix &lt;b&gt;&amp;co. Waiting: you have your own pending review." in msg.text
    assert "*" not in msg.text  # a Workflow Builder message shows bold markers literally
    assert f" {url}" not in msg.text  # every URL is inside a <url|label> link


def test_plain_sender_gets_plain_digest(conn, cfg, now):
    add_pr(conn, 2, author=OWNER)
    sender = FakeSender(rich=False)
    send_digest(conn, cfg, FakeLLM(cfg), sender, now, scheduled=False)
    [(text, blocks)] = sender.sent
    assert blocks is None and "Your PRs (1)\n• <https://" in text and "|inference-sim#2>" in text


def test_plain_empty_digest(conn, cfg, now):
    text = build_digest(conn, cfg, FakeLLM(cfg), now, plain=True).text
    assert text == f"Good morning! Repo update for Wed Dec 2\n{STATUS}\n\nNothing new today."


def test_lists_what_jingles_did_on_issues(conn, cfg, now):
    url = f"https://github.com/{REPO}/issues/2819"
    db.add_issue_action(
        conn, REPO, 2819, None, "close", "Closed: fixed by <#2791>.", url, now - timedelta(hours=1)
    )
    db.add_issue_action(conn, REPO, 2820, None, "ask", "Too old.", url, now - timedelta(days=9))
    text = _text(build_digest(conn, cfg, FakeLLM(cfg), now))
    assert "What Jingles did on issues" in text
    assert f"<{url}|inference-sim#2819>" in text and "Closed: fixed by &lt;#2791&gt;." in text
    assert "Too old." not in text


def test_a_backfill_day_of_issue_actions_is_counted_past_the_cap(conn, cfg, now):
    url = f"https://github.com/{REPO}/issues/1"
    for i in range(45):
        db.add_issue_action(
            conn, REPO, i, None, "comment", f"Note {i}.", url, now - timedelta(minutes=50 - i)
        )
    text = _text(build_digest(conn, cfg, FakeLLM(cfg), now))
    assert "Note 44." in text and "Note 4." not in text and "and 5 more." in text
