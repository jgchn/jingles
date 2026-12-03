"""Tests for types.parse_fix and the fixer fields of RunResult (DESIGN.md 4.4)."""

import pytest

from jingles.types import MAX_COMMENT_CHARS, FixPayload, FixReply, RunResult, parse_fix


def test_parse_fix_keeps_known_fields_only() -> None:
    raw = {
        "replies": [{"comment_id": 7, "body": "Fixed in abc: x.", "extra": 1}],
        "comment": "Thanks.",
        "rerun_failed": True,
        "push": "force",
    }
    assert parse_fix(raw) == FixPayload((FixReply(7, "Fixed in abc: x."),), "Thanks.", True)
    assert parse_fix({}) == FixPayload()


@pytest.mark.parametrize(
    "raw",
    [
        [],
        {"replies": {}},
        {"replies": [{"comment_id": "7", "body": "x"}]},
        {"replies": [{"comment_id": True, "body": "x"}]},
        {"replies": [{"comment_id": 0, "body": "x"}]},
        {"replies": [{"comment_id": 7, "body": " "}]},
        {"comment": 3},
        {"rerun_failed": "yes"},
        {"comment": "x" * (MAX_COMMENT_CHARS + 1)},
        {"replies": [{"comment_id": 1, "body": "x"}] * 101},
    ],
)
def test_parse_fix_rejects(raw) -> None:
    with pytest.raises(ValueError):
        parse_fix(raw)


def test_run_result_round_trips_fix_fields() -> None:
    result = RunResult(1, True, fix_commit="b" * 40, fix=FixPayload(comment="hi"))
    assert RunResult.from_dict(result.to_dict()) == result
