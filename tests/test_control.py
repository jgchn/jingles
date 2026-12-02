"""Control issue commands: only mine, each once (across restarts), confirmed via Chime."""

import pytest

from conftest import NOW, OWNER, REPO, FakeGitHub, FakeLauncher, FakeSender, add_pr
from jingles import db
from jingles.config import Config
from jingles.control import ControlIssue
from jingles.types import IssueComment, RunKind, Trigger

ISSUE_URL = "https://github.com/jgchn/jingles/issues/1"


def _comment(id: int, body: str, author: str = OWNER) -> IssueComment:
    return IssueComment(id, author, body, f"{ISSUE_URL}#issuecomment-{id}")


class Harness:
    def __init__(self, cfg: Config) -> None:
        self.gh, self.launcher, self.sender = FakeGitHub(), FakeLauncher(), FakeSender()
        self.digests: list[int] = []
        self.cfg = cfg

    def control(self) -> ControlIssue:
        """A fresh ControlIssue, as after a controller restart."""
        return ControlIssue(
            self.cfg,
            self.gh,
            self.launcher,
            notify=self.sender.send,
            send_digest_now=lambda: self.digests.append(1),
        )

    def poll(self, conn, *comments: IssueComment) -> list[str]:
        self.gh.issue_comments += comments
        before = len(self.sender.texts)
        self.control().poll_once(conn, NOW)
        return self.sender.texts[before:]


@pytest.fixture
def h(cfg: Config, conn) -> Harness:
    h = Harness(cfg)
    h.poll(conn, _comment(1, "/pause"))  # history before the first poll is never replayed
    assert not db.is_paused(conn) and not h.sender.texts
    return h


def test_reads_the_configured_issue(h: Harness, conn) -> None:
    h.poll(conn)
    assert h.gh.calls[-1] == "list_issue_comments jgchn/jingles#1"


def test_pause_and_resume_are_confirmed_with_a_link(h: Harness, conn) -> None:
    [msg] = h.poll(conn, _comment(2, "/pause\nheading out for the week"))
    assert db.is_paused(conn)
    assert msg == f"Paused by your comment on {ISSUE_URL}#issuecomment-2. Running Jobs will finish."
    assert h.poll(conn, _comment(3, "/resume")) == [
        f"Resumed by your comment on {ISSUE_URL}#issuecomment-3."
    ]
    assert not db.is_paused(conn)


def test_digest_is_on_demand_and_keeps_the_window(h: Harness, conn) -> None:
    [msg] = h.poll(conn, _comment(2, "/digest"))
    assert h.digests == [1] and msg.startswith("Digest sent for your comment on")
    assert db.get_kv_time(conn, db.KV_LAST_DIGEST_AT) is None


def test_only_my_comments_count(h: Harness, conn) -> None:
    assert h.poll(conn, _comment(2, "/pause", author="mallory")) == []
    assert not db.is_paused(conn)
    h.poll(conn, _comment(3, "/pause", author=OWNER.upper()))  # logins are case-insensitive
    assert db.is_paused(conn)


@pytest.mark.parametrize(
    "body", ["pause", "please /pause", "Thanks!\n/pause", "/pause-all", "", "/rereview"]
)
def test_anything_else_is_ignored_silently(h: Harness, conn, body: str) -> None:
    assert h.poll(conn, _comment(2, body)) == []
    assert not db.is_paused(conn) and not h.digests and not h.launcher.requests


def test_each_comment_acts_once_across_restarts(h: Harness, conn) -> None:
    h.poll(conn, _comment(2, "/digest"))
    h.poll(conn)  # a new ControlIssue each poll, like after a restart
    h.poll(conn)
    assert h.digests == [1]
    assert db.get_kv(conn, db.KV_CONTROL_LAST_COMMENT) == "2"


def test_rereview_queues_a_manual_reviewer_run(h: Harness, conn) -> None:
    pr = add_pr(conn, 42, head_sha="c" * 40)
    [msg] = h.poll(conn, _comment(2, f"/rereview https://github.com/{REPO}/pull/42"))
    [req] = h.launcher.requests
    assert (req.repo, req.number, req.kind, req.trigger) == (
        REPO,
        42,
        RunKind.REVIEWER,
        Trigger.MANUAL,
    )
    assert req.head_sha == pr.head_sha and req.posting == "manual"
    assert msg.startswith(f"Re-review of {REPO}#42 queued by your comment on")


@pytest.mark.parametrize(
    ("url", "reason"),
    [
        ("https://github.com/someone/else/pull/1", "someone/else isn't watched"),
        (f"https://github.com/{REPO}/pull/99", "isn't an open PR I track"),
        (f"https://github.com/{REPO}/issues/42", "Not a PR URL"),
    ],
)
def test_rereview_is_refused_outside_watched_open_prs(h: Harness, conn, url, reason) -> None:
    add_pr(conn, 42)
    [msg] = h.poll(conn, _comment(2, f"/rereview {url}"))
    assert reason in msg and not h.launcher.requests


def test_empty_issue_disables_polling(cfg: Config, conn) -> None:
    h = Harness(cfg.model_copy(update={"control": cfg.control.model_copy(update={"issue": ""})}))
    h.poll(conn, _comment(1, "/pause"))
    assert h.gh.calls == [] and db.get_kv(conn, db.KV_CONTROL_LAST_COMMENT) is None


def test_bad_issue_is_rejected_by_config(cfg: Config) -> None:
    with pytest.raises(ValueError, match="owner/repo#number"):
        cfg.control.model_validate({"issue": "jgchn/jingles"})


def test_the_poller_reads_the_control_issue_every_cycle(cfg: Config, db_path, conn, alert) -> None:
    from jingles.poller import Poller

    h = Harness(cfg)
    poller = Poller(cfg, db_path, h.gh, h.launcher, alert, h.control())
    poller.poll_once()  # baseline
    h.gh.issue_comments.append(_comment(5, "/pause"))
    poller.poll_once()
    assert db.is_paused(conn) and h.sender.texts[0].startswith("Paused by your comment")
