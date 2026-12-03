"""End to end in one process: a team review request on fake GitHub flows through the
poller, state machine, launcher (fake Kubernetes), agent_run with a fake claude, the
draft as my pending review, and my submitting it on GitHub; then re-polling behaves."""

import json
import sys
from dataclasses import replace
from datetime import timedelta
from pathlib import Path

import pytest

from conftest import NOW, REPO, FakeGitHub, install_agent_config, make_pr
from jingles import db, statemachine
from jingles.config import Config
from jingles.jobs import agent_run
from jingles.jobs.launcher import JobLauncher
from jingles.poller import Poller
from jingles.types import DraftComment, DraftStatus, RunStatus
from test_jobs_launcher import FakeBatch

TEAM = "inference-sim/reviewers"
COMMENTS = [
    DraftComment(path="sim/router.py", body="Off by one here.", line=42, side="RIGHT"),
    DraftComment(path="sim/cache.py", body="Nit: rename.", line=7, side="RIGHT"),
]
# A manual-mode reviewer: writes the review JSON to $REVIEW_OUT, ends with a verdict.
FAKE_CLAUDE = """#!{python}
import json, os
review = {{"commit_id": "{sha}", "body": "Two findings.", "comments": {comments}}}
with open(os.environ["REVIEW_OUT"], "w") as f:
    json.dump(review, f)
result = "Done.\\nVERDICT: CONTINUE (2 findings)"
print(json.dumps({{"type": "result", "result": result, "total_cost_usd": 0.42}}))
"""


def _run_agent_job(job, cfg: Config, tmp_path: Path, monkeypatch) -> None:
    """What the agent pod does: jingles-agent-run with the Job's env (Secrets faked)."""
    for var in job.spec.template.spec.containers[0].env:
        monkeypatch.setenv(var.name, var.value if var.value_from is None else "dummy")
    monkeypatch.setenv("HOME", str(tmp_path / "home"))
    assert agent_run.main() == 0


def test_team_request_to_submitted_pending_review(
    cfg: Config, db_path: Path, tmp_path: Path, monkeypatch, alert, alerts
) -> None:
    gh = FakeGitHub(teams=[TEAM])
    pr = gh.add_pr(make_pr(requested_reviewers=(), requested_teams=(TEAM,)))
    claude = tmp_path / "claude"
    claude.write_text(
        FAKE_CLAUDE.format(
            python=sys.executable,
            sha=pr.head_sha,
            comments=json.dumps([c.to_dict() for c in COMMENTS]),
        )
    )
    claude.chmod(0o755)
    worktree = tmp_path / "worktree"
    worktree.mkdir()
    monkeypatch.setattr(agent_run, "CLAUDE_BIN", str(claude))
    monkeypatch.setattr(agent_run, "load_config", lambda: cfg)
    monkeypatch.setattr(
        agent_run,
        "prepare_worktree",
        lambda cfg, repo, number, requested=None: (worktree, pr.head_sha),
    )
    install_agent_config(cfg)

    conn = db.connect(db_path)

    def on_finished(run, result) -> None:
        statemachine.on_run_finished(conn, cfg, run, result, launcher, alert, NOW)

    batch = FakeBatch()
    launcher = JobLauncher(
        cfg, db_path, batch, None, on_finished=on_finished, alert=alert, github=gh
    )
    launcher.clock = lambda: NOW
    poller = Poller(cfg, db_path, gh, launcher, alert)

    # Poll: the team request queues a reviewer run; the launcher starts its Job.
    poller.poll_once()
    [run] = db.list_runs(conn, REPO, pr.number)
    assert run.status == RunStatus.QUEUED and run.head_sha == pr.head_sha
    assert launcher.start_ready() == [run.id]
    [job] = batch.jobs.values()

    # The agent pod runs and the Job completes; the launcher stores the draft and
    # creates it as my pending review.
    _run_agent_job(job, cfg, tmp_path, monkeypatch)
    batch.finish(job.metadata.name)
    assert launcher.collect_finished() == [run.id]
    run = db.get_run(conn, run.id)
    assert run.status == RunStatus.SUCCEEDED and run.cost_usd == pytest.approx(0.42)
    [draft] = db.list_drafts(conn, None, repo=REPO, number=pr.number)
    assert draft.status is DraftStatus.ON_GITHUB and list(draft.comments) == COMMENTS
    [pending] = gh.pending
    assert pending.commit_id == pr.head_sha and pending.comments == COMMENTS
    assert pending.body == (
        f"Two findings.\n\n<!-- pr-reviewer sha={pr.head_sha} draft={draft.id} -->"
    )
    assert draft.review_id == pending.id and not gh.posted

    # I drop the second comment and submit the review on GitHub; the next poll sees it.
    pending.comments.pop()
    pending.state = "COMMENTED"
    poller.poll_once()
    draft = db.get_draft(conn, draft.id)
    assert draft.status is DraftStatus.POSTED and draft.posted_review_url == pending.html_url
    [feedback] = db.list_finding_feedback(conn)
    assert (feedback.signal, feedback.source, feedback.path) == (
        "bad",
        "pending_review",
        "sim/cache.py",
    )

    # Re-polling the same head does nothing, even with the request still pending.
    poller.poll_once()
    assert len(db.list_runs(conn, REPO, pr.number)) == 1
    # A new push re-triggers, though GitHub dropped the team request when we reviewed.
    new_sha = "b" * 40
    later = NOW + timedelta(minutes=5)
    gh.add_pr(replace(pr, head_sha=new_sha, updated_at=later, requested_teams=()))
    poller.poll_once()
    runs = db.list_runs(conn, REPO, pr.number)
    assert len(runs) == 2 and runs[0].head_sha == new_sha
    assert runs[0].status == RunStatus.QUEUED
    assert not alerts
    conn.close()
