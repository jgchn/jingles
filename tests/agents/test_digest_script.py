"""config/agents/digest.py (daily-digest): one Slack post summarizing the day's runs,
read from the jingles API through fake api-proxy."""

import pytest
from script_fakes import Run, load_script

dig = load_script("digest.py")


@pytest.fixture
def run(tmp_path):
    r = Run(tmp_path, "daily-digest")
    yield r
    r.close()


def row(id, agent, state="succeeded", end="", **fields):
    return {"id": id, "agent": agent, "subject": f"github/pr/o/r#{id}", "state": state,
            "end_state": end, **fields}  # fmt: skip


def test_the_days_runs_are_one_post_with_counts_per_agent(run):
    run.proxy.jingles_runs = [
        row(
            1,
            "pr-reviewer",
            end="READY",
            label="r#1 Fix <it>",
            url="https://github.com/o/r/pull/1",
            cost_usd=1.25,
        ),  # fmt: skip
        row(2, "pr-reviewer", end="CONTINUE", cost_usd=0.5),
        row(3, "pr-fixer", state="failed", error="timed out"),
        row(4, "daily-digest", end="DONE"),  # its own runs are left out
    ]

    line = dig.run(run.environ())

    assert line == "STATUS: DONE (posted a digest of 3 runs)"
    assert len(run.proxy.slack_posts) == 1
    text = run.proxy.slack_posts[0]["text"]
    assert text.startswith("Jingles, last 24 hours: 3 runs, $1.75.")
    assert "*pr-reviewer*: 2 (1 CONTINUE, 1 READY)" in text
    assert "*pr-fixer*: 1 (1 failed)" in text
    assert "Reached READY: <https://github.com/o/r/pull/1|r#1 Fix &lt;it&gt;>" in text
    assert "pr-fixer on github/pr/o/r#3: failed (timed out)" in text
    assert "daily-digest" not in text and chr(0x2014) not in text  # no em dash


def test_a_day_with_no_runs_still_posts(run):
    assert dig.run(run.environ()) == "STATUS: DONE (posted a digest of 0 runs)"
    assert run.proxy.slack_posts == [{"text": "Jingles, last 24 hours: nothing ran."}]
