"""LLM client wire format and summary caching."""

import json

import httpx
import pytest

from conftest import FakeLLM, add_pr, make_issue
from jingles import db
from jingles.chime.llm import LLMClient, LLMError
from jingles.chime.summaries import (
    issue_summary_key,
    pr_summary_key,
    summarize_issue,
    summarize_pr,
)


def _client(cfg, handler) -> LLMClient:
    return LLMClient(cfg, "sk-test", http=httpx.Client(transport=httpx.MockTransport(handler)))


def test_complete_sends_anthropic_messages_request(cfg):
    cfg = cfg.model_copy(
        update={"llm": cfg.llm.model_copy(update={"litellm_aliases": {"claude-opus-5-5": "op"}})}
    )
    seen = {}

    def handler(req: httpx.Request) -> httpx.Response:
        seen["url"], seen["auth"] = str(req.url), req.headers["authorization"]
        seen["body"] = json.loads(req.content)
        return httpx.Response(200, json={"content": [{"type": "text", "text": "  Adds X. "}]})

    assert _client(cfg, handler).complete("summary", "hi", system="sys") == "Adds X."
    assert seen["url"] == "https://litellm.example.internal/v1/messages"
    assert seen["auth"] == "Bearer sk-test"
    assert seen["body"]["model"] == "op"
    assert seen["body"]["system"] == "sys"
    assert seen["body"]["messages"] == [{"role": "user", "content": "hi"}]


@pytest.mark.parametrize(
    "response",
    [
        httpx.Response(401, text="bad key"),
        httpx.Response(200, json={"content": [{"type": "thinking", "thinking": ""}]}),
        httpx.Response(200, text="not json"),
    ],
)
def test_complete_raises_llm_error(cfg, response):
    with pytest.raises(LLMError):
        _client(cfg, lambda req: response).complete("summary", "hi")


def test_complete_wraps_transport_errors(cfg):
    def handler(req):
        raise httpx.ConnectError("down")

    with pytest.raises(LLMError):
        _client(cfg, handler).complete("summary", "hi")


def test_pr_summary_cached_per_head_sha(conn, cfg, now):
    llm = FakeLLM(cfg)
    pr = add_pr(conn)
    first = summarize_pr(conn, llm, pr, now)
    assert summarize_pr(conn, llm, pr, now) == first
    assert len(llm.prompts) == 1
    assert "+120 -30 across 4 files" in llm.prompts[0]
    assert db.get_summary(conn, pr_summary_key(pr)) == first

    moved = add_pr(conn, head_sha="b" * 40)
    summarize_pr(conn, llm, moved, now)
    assert len(llm.prompts) == 2


def test_issue_summary_key_tracks_edits(conn, cfg, now):
    llm = FakeLLM(cfg)
    issue = make_issue()
    summarize_issue(conn, llm, issue, now)
    summarize_issue(conn, llm, issue, now)
    assert len(llm.prompts) == 1
    edited = make_issue(updated_at=now.replace(hour=14))
    assert issue_summary_key(edited) != issue_summary_key(issue)
    summarize_issue(conn, llm, edited, now)
    assert len(llm.prompts) == 2


def test_failed_summary_is_not_cached(conn, cfg, now):
    pr = add_pr(conn)
    with pytest.raises(LLMError):
        summarize_pr(conn, FakeLLM(cfg, fail=True), pr, now)
    assert db.get_summary(conn, pr_summary_key(pr)) is None
