"""Shared fixtures (owner: integrator). Owners add tests in their own test files."""

import os
import shutil
import sqlite3
import subprocess
from collections.abc import Iterator, Sequence
from dataclasses import dataclass, field, replace
from datetime import UTC, datetime, timedelta
from pathlib import Path

import pytest

from jingles import db
from jingles.chime.llm import LLMClient, LLMError
from jingles.config import Config, load_config
from jingles.db import PRRecord
from jingles.github import GitHubError, ends_with_line
from jingles.types import (
    AlertKind,
    CheckRun,
    Discussion,
    DraftComment,
    IssueComment,
    IssueSnapshot,
    Outcome,
    PRListItem,
    PRSnapshot,
    PRState,
    Review,
    ReviewThread,
    RunKind,
    RunRequest,
    RunResult,
    Trigger,
)

REPO_ROOT = Path(__file__).resolve().parent.parent
# The agent files as the Python controller validates them. config/agents/ now holds the
# Go engine's versions, whose frontmatter the Python validator rejects by design.
PYTHON_AGENTS = REPO_ROOT / "tests" / "fixtures" / "python-agents"
NOW = datetime(2026, 12, 2, 13, 0, tzinfo=UTC)
OWNER = "jgchn"
REPO = "inference-sim/inference-sim"
ALICE = "alice@example.com"  # commit email of the default PR author


@pytest.fixture
def now() -> datetime:
    return NOW


@pytest.fixture
def cfg(tmp_path: Path) -> Config:
    """config.example.yaml with cluster.data_dir pointed at tmp_path and no agent config
    repo (tests never reach GitHub; see install_agent_config)."""
    base = load_config(REPO_ROOT / "config.example.yaml")
    cluster = base.cluster.model_copy(update={"data_dir": tmp_path, "claude_config_repo": ""})
    return base.model_copy(update={"cluster": cluster})


CONFIG_SHA = "c0f1" * 10


def install_agent_config(cfg: Config, sha: str = CONFIG_SHA) -> Path:
    """Activate the Python-era agent files as agent config version sha, as a sync would."""
    root = cfg.cluster.claude_config_dir
    shutil.copytree(PYTHON_AGENTS, root / sha)
    (root / "current").unlink(missing_ok=True)
    (root / "current").symlink_to(sha)
    return root / sha


@pytest.fixture
def db_path(tmp_path: Path) -> Path:
    path = tmp_path / "jingles.db"
    db.connect(path).close()
    return path


@pytest.fixture
def conn(db_path: Path) -> Iterator[sqlite3.Connection]:
    c = db.connect(db_path)
    yield c
    c.close()


GREEN_CI = (CheckRun("ci", "completed", "success"),)


def make_pr(number: int = 1234, **overrides) -> PRSnapshot:
    """An open PR by alice requesting my review, with green CI (so a review isn't held
    for it); override any PRSnapshot field."""
    pr = PRSnapshot(
        repo=REPO,
        number=number,
        title="Add prefix-cache-aware routing",
        body="Routes requests by prefix cache hit rate.",
        author="alice",
        url=f"https://github.com/{REPO}/pull/{number}",
        created_at=NOW,
        updated_at=NOW,
        gh_state="open",
        is_draft=False,
        head_sha="a" * 40,
        base_ref="main",
        default_branch="main",
        head_ref=f"feature-{number}",
        head_repo=REPO,
        requested_reviewers=(OWNER,),
        checks=GREEN_CI,
        additions=120,
        deletions=30,
        changed_files=4,
    )
    return replace(pr, **overrides)


def make_issue(number: int = 1246, **overrides) -> IssueSnapshot:
    issue = IssueSnapshot(
        repo=REPO,
        number=number,
        title="Simulator crashes when batch size is zero",
        body="Steps to reproduce: ...",
        author="frank",
        url=f"https://github.com/{REPO}/issues/{number}",
        state="open",
        created_at=NOW,
        updated_at=NOW,
    )
    return replace(issue, **overrides)


@dataclass
class FakeReview:
    """A review on fake GitHub. post_review makes COMMENTED ones, create_pending_review
    PENDING ones; tests submit, edit, or delete them like I would."""

    id: int
    repo: str
    number: int
    commit_id: str
    body: str
    comments: list[DraftComment]
    state: str = "COMMENTED"
    author: str = OWNER

    @property
    def html_url(self) -> str:
        return f"https://github.com/{self.repo}/pull/{self.number}#pullrequestreview-{self.id}"

    def as_review(self) -> Review:
        return Review(self.id, self.author, self.state, self.body, self.html_url)


@dataclass
class FakeGitHub:
    """In-memory types.GitHubAPI. Tests set prs/issues/teams/issue_comments and review
    `threads`; reviews are kept in `reviews` by id (`posted` lists the submitted ones made
    by post_review). Resolved thread ids, dismissals, and reactions are recorded."""

    prs: dict[tuple[str, int], PRSnapshot] = field(default_factory=dict)
    diffs: dict[tuple[str, int], str] = field(default_factory=dict)
    issues: list[IssueSnapshot] = field(default_factory=list)
    teams: list[str] = field(default_factory=list)
    reviews: dict[int, FakeReview] = field(default_factory=dict)
    issue_comments: list[IssueComment] = field(default_factory=list)
    calls: list[str] = field(default_factory=list)
    # Fixer writes: (repo, number, comment_id or None for a PR comment, body), in order.
    replies: list[tuple[str, int, int | None, str]] = field(default_factory=list)
    ci_logs: dict[tuple[str, str], dict[str, str]] = field(default_factory=dict)
    reruns: list[tuple[str, str]] = field(default_factory=list)
    # Assigner reads and its one write.
    commit_logins: dict[str, str] = field(default_factory=dict)  # sha -> login ("" unlinked)
    discussions: dict[tuple[str, int], Discussion] = field(default_factory=dict)
    xrefs: dict[tuple[str, int], list[tuple[str, int]]] = field(default_factory=dict)
    reviewed: dict[str, set[int]] = field(default_factory=dict)
    review_requests: list[tuple[str, int, str]] = field(default_factory=list)
    request_error: GitHubError | None = None
    # Reviewer requests the controller carries out.
    threads: dict[tuple[str, int], list[ReviewThread]] = field(default_factory=dict)
    resolved: list[str] = field(default_factory=list)  # thread ids
    dismissed: list[tuple[int, str]] = field(default_factory=list)  # (review id, message)
    reactions: list[tuple[str, int, str]] = field(default_factory=list)  # (kind, id, content)
    reaction_error: GitHubError | None = None
    # The CI approver's reads and its one write: approving a held run starts it.
    account_created: dict[str, datetime] = field(default_factory=dict)  # default: 2 years ago
    approved_runs: list[tuple[str, int]] = field(default_factory=list)  # (repo, run id)
    approve_error: GitHubError | None = None

    def add_pr(self, pr: PRSnapshot) -> PRSnapshot:
        self.prs[(pr.repo, pr.number)] = pr
        return pr

    @property
    def posted(self) -> list[FakeReview]:
        return [r for r in self.reviews.values() if r.state in ("COMMENTED", "APPROVED")]

    @property
    def pending(self) -> list[FakeReview]:
        return [r for r in self.reviews.values() if r.state == "PENDING"]

    def list_open_prs(self, repo: str) -> list[PRListItem]:
        self.calls.append(f"list_open_prs {repo}")
        return [
            PRListItem(p.repo, p.number, p.author, p.title, p.head_sha, p.updated_at, p.is_draft)
            for p in self.prs.values()
            if p.repo == repo and p.gh_state == "open"
        ]

    def get_pr(self, repo: str, number: int) -> PRSnapshot:
        self.calls.append(f"get_pr {repo}#{number}")
        return self.prs[(repo, number)]

    def get_pr_diff(self, repo: str, number: int) -> str:
        return self.diffs.get((repo, number), "")

    def list_issues(self, repo: str, since: datetime) -> list[IssueSnapshot]:
        return [i for i in self.issues if i.repo == repo and i.updated_at >= since]

    def get_user_teams(self) -> list[str]:
        return list(self.teams)

    def _add(self, repo, number, commit_id, body, comments, state) -> FakeReview:
        review = FakeReview(len(self.reviews) + 1, repo, number, commit_id, body, list(comments))
        self.reviews[review.id] = replace(review, state=state)
        return self.reviews[review.id]

    def post_review(
        self,
        repo: str,
        number: int,
        commit_id: str,
        body: str,
        comments: Sequence[DraftComment],
        event: str = "COMMENT",
    ) -> Review:
        state = "APPROVED" if event == "APPROVE" else "COMMENTED"
        return self._add(repo, number, commit_id, body, comments, state).as_review()

    def find_review(self, repo: str, number: int, marker: str) -> Review | None:
        for r in self.reviews.values():
            if (r.repo, r.number) == (repo, number) and ends_with_line(r.body, marker):
                return r.as_review()
        return None

    def dismiss_review(self, repo: str, number: int, review_id: int, message: str) -> None:
        self.reviews[review_id].state = "DISMISSED"
        self.dismissed.append((review_id, message))

    def review_threads(self, repo: str, number: int) -> list[ReviewThread]:
        self.calls.append(f"review_threads {repo}#{number}")
        return list(self.threads.get((repo, number), []))

    def resolve_review_thread(self, thread_id: str) -> None:
        self.resolved.append(thread_id)
        for key, threads in self.threads.items():
            self.threads[key] = [
                replace(t, is_resolved=True) if t.id == thread_id else t for t in threads
            ]

    def add_reaction(self, repo: str, kind: str, comment_id: int, content: str) -> None:
        if self.reaction_error and kind == "comment":
            raise self.reaction_error
        self.reactions.append((kind, comment_id, content))

    def my_pending_review(self, repo: str, number: int) -> Review | None:
        return next(
            (
                r.as_review()
                for r in self.pending
                if (r.repo, r.number) == (repo, number) and r.author == OWNER
            ),
            None,
        )

    def create_pending_review(
        self, repo: str, number: int, commit_id: str, body: str, comments: Sequence[DraftComment]
    ) -> Review:
        if self.my_pending_review(repo, number):
            raise AssertionError("GitHub allows one pending review per user per PR")
        return self._add(repo, number, commit_id, body, comments, "PENDING").as_review()

    def get_review(self, repo: str, number: int, review_id: int) -> Review | None:
        r = self.reviews.get(review_id)
        return r.as_review() if r else None

    def delete_pending_review(self, repo: str, number: int, review_id: int) -> None:
        self.calls.append(f"delete_pending_review {review_id}")
        self.reviews.pop(review_id, None)

    def list_review_comments(self, repo: str, number: int, review_id: int) -> list[DraftComment]:
        return list(self.reviews[review_id].comments)

    def list_issue_comments(self, repo: str, number: int) -> list[IssueComment]:
        self.calls.append(f"list_issue_comments {repo}#{number}")
        return list(self.issue_comments)

    def reply_to_review_comment(self, repo: str, number: int, comment_id: int, body: str) -> str:
        self.replies.append((repo, number, comment_id, body))
        return f"https://github.com/{repo}/pull/{number}#discussion_r{len(self.replies)}"

    def post_issue_comment(self, repo: str, number: int, body: str) -> str:
        self.replies.append((repo, number, None, body))
        return f"https://github.com/{repo}/pull/{number}#issuecomment-{len(self.replies)}"

    def failed_job_logs(self, repo: str, head_sha: str) -> dict[str, str]:
        return dict(self.ci_logs.get((repo, head_sha), {}))

    def rerun_failed_jobs(self, repo: str, head_sha: str) -> int:
        self.reruns.append((repo, head_sha))
        return 1

    def request_review(self, repo: str, number: int, login: str) -> None:
        if self.request_error:
            raise self.request_error
        self.review_requests.append((repo, number, login))
        pr = self.prs[(repo, number)]
        self.prs[(repo, number)] = replace(pr, requested_reviewers=(*pr.requested_reviewers, login))

    def commit_login(self, repo: str, sha: str) -> str | None:
        self.calls.append(f"commit_login {sha[:7]}")
        return self.commit_logins.get(sha, "")  # GitHub has it; "" means no linked account

    def get_discussion(self, repo: str, number: int) -> Discussion:
        self.calls.append(f"get_discussion {repo}#{number}")
        if (repo, number) in self.discussions:
            return self.discussions[(repo, number)]
        if (repo, number) in self.prs:
            return Discussion(repo, number, True, self.prs[(repo, number)].author)
        raise GitHubError(f"no {repo}#{number}", 404)

    def cross_references(self, repo: str, number: int) -> list[tuple[str, int]]:
        return list(self.xrefs.get((repo, number), []))

    def reviewed_prs(self, repo: str, login: str) -> set[int]:
        self.calls.append(f"reviewed_prs {repo}")
        return set(self.reviewed.get(repo, set()))

    def user_created_at(self, login: str) -> datetime:
        return self.account_created.get(login, NOW - timedelta(days=730))

    def approve_workflow_run(self, repo: str, run_id: int) -> None:
        """Approve a held run: it leaves its PR's held_runs, as if it started."""
        if self.approve_error:
            raise self.approve_error
        self.approved_runs.append((repo, run_id))
        for key, pr in self.prs.items():
            if key[0] == repo and any(r.id == run_id for r in pr.held_runs):
                held = tuple(r for r in pr.held_runs if r.id != run_id)
                self.prs[key] = replace(pr, held_runs=held)


class Mirror:
    """A non-bare repo at the mirror path: main, plus PR heads as refs/pull/<n>/head."""

    def __init__(self, path: Path) -> None:
        self.path = path
        path.mkdir(parents=True)
        self.git("init", "-q", "-b", "main")

    def git(self, *args: str, email: str = ALICE) -> str:
        env = {
            **os.environ,
            "GIT_AUTHOR_NAME": email.split("@")[0],
            "GIT_AUTHOR_EMAIL": email,
            "GIT_COMMITTER_NAME": "ci",
            "GIT_COMMITTER_EMAIL": "ci@example.com",
            "GIT_CONFIG_GLOBAL": os.devnull,
        }
        cmd = ["git", "-C", str(self.path), "-c", "commit.gpgsign=false", *args]
        return subprocess.run(
            cmd, check=True, capture_output=True, text=True, env=env
        ).stdout.strip()

    def commit(self, files: dict[str, str | None], message: str, email: str = ALICE) -> str:
        for name, text in files.items():
            path = self.path / name
            if text is None:
                path.unlink()
                continue
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_text(text)
        self.git("add", "-A")
        self.git("commit", "-q", "-m", message, email=email)
        return self.git("rev-parse", "HEAD")

    def pull(self, number: int, files: dict[str, str | None], message: str = "Change") -> str:
        """Commit files on a branch off main as alice, publish it as PR number's head."""
        self.git("checkout", "-q", "-b", f"pr-{number}", "main")
        sha = self.commit(files, message)
        self.git("update-ref", f"refs/pull/{number}/head", sha)
        self.git("checkout", "-q", "main")
        return sha


@dataclass
class FakeLauncher:
    """types.Launcher that records requests. With db_path set, it also creates queued runs,
    on a connection of its own, so it is safe to call from any thread."""

    db_path: Path | None = None
    requests: list[RunRequest] = field(default_factory=list)

    def enqueue(self, req: RunRequest) -> int:
        self.requests.append(req)
        if self.db_path is None:
            return len(self.requests)
        conn = db.connect(self.db_path)
        try:
            return db.create_run(conn, req, "claude-opus-5-5", NOW)
        finally:
            conn.close()


class FakeLLM(LLMClient):
    """Records prompts and answers "Summary of <first line>."; fail=True raises."""

    def __init__(self, cfg, fail: bool = False) -> None:
        self.cfg, self.fail, self.prompts = cfg, fail, []

    def complete(self, role, prompt, *, system=None, max_tokens=300) -> str:
        self.prompts.append(prompt)
        if self.fail:
            raise LLMError("down")
        return f"Summary of {prompt.splitlines()[0].split(': ', 1)[1]}."


class FakeSender:
    """A chime Sender that records (text, blocks); rich=False acts like webhook mode."""

    def __init__(self, rich: bool = True, error: Exception | None = None) -> None:
        self.rich, self.error, self.sent = rich, error, []

    def send(self, text: str, blocks: list[dict] | None = None) -> None:
        if self.error:
            raise self.error
        self.sent.append((text, blocks))

    @property
    def texts(self) -> list[str]:
        return [t for t, _ in self.sent]


def add_pr(conn: sqlite3.Connection, number: int = 1234, **overrides) -> PRRecord:
    """Insert a tracked PR record (WAITING, by alice); override any PRRecord field."""
    pr = PRRecord(
        repo=REPO,
        number=number,
        author="alice",
        title=f"PR {number}",
        url=f"https://github.com/{REPO}/pull/{number}",
        state=PRState.WAITING,
        gh_state="open",
        head_sha="a" * 40,
        last_activity_at=NOW - timedelta(hours=1),
        created_at=NOW - timedelta(days=3),
        first_seen_at=NOW - timedelta(days=3),
        additions=120,
        deletions=30,
        changed_files=4,
    )
    pr = replace(pr, **overrides)
    db.upsert_pr(conn, pr)
    return pr


def add_finished_run(
    conn: sqlite3.Connection, number: int, outcome: Outcome, detail: str | None = None
) -> int:
    req = RunRequest(REPO, number, RunKind.REVIEWER, Trigger.NEW_PR, "a" * 40, "manual")
    run_id = db.create_run(conn, req, "claude-opus-5-5", NOW)
    db.finish_run(conn, RunResult(run_id, True, outcome, detail=detail), NOW)
    return run_id


@pytest.fixture
def fake_github() -> FakeGitHub:
    return FakeGitHub()


@pytest.fixture
def fake_launcher(db_path: Path) -> FakeLauncher:
    return FakeLauncher(db_path)


@pytest.fixture
def alerts() -> list[tuple[AlertKind, str]]:
    """Alerts recorded by the alert fixture."""
    return []


@pytest.fixture
def alert(alerts: list[tuple[AlertKind, str]]):
    """An AlertFn that records (kind, message) into the alerts fixture."""
    return lambda kind, message: alerts.append((kind, message))
