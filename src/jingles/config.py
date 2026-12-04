"""Controller configuration (DESIGN.md section 9) and the YAML loader.

Secrets never live in the config file; they come from the environment variables
named by the ENV_* constants below (populated from the jingles-* Secrets).
"""

import datetime as dt
import os
import re
from datetime import timedelta
from pathlib import Path
from typing import Annotated, Literal
from zoneinfo import ZoneInfo

import yaml
from pydantic import (
    BaseModel,
    BeforeValidator,
    ConfigDict,
    Field,
    field_validator,
    model_validator,
)

from jingles.types import PostingMode

ENV_CONFIG = "JINGLES_CONFIG"  # path to config.yaml
DEFAULT_CONFIG_PATH = "/etc/jingles/config.yaml"
ENV_GITHUB_TOKEN = "GITHUB_TOKEN"  # Secret jingles-github, read/write; controller only
ENV_GITHUB_READ_TOKEN = "GITHUB_READ_TOKEN"  # Secret jingles-github-read; agent pods, control issue
ENV_LITELLM_KEY = "LITELLM_KEY"  # Secret jingles-litellm
ENV_SLACK_BOT_TOKEN = "SLACK_BOT_TOKEN"  # Secret jingles-slack, app mode
ENV_SLACK_APP_TOKEN = "SLACK_APP_TOKEN"  # Secret jingles-slack, app mode
ENV_SLACK_WEBHOOK_URL = "SLACK_WEBHOOK_URL"  # Secret jingles-slack, webhook mode
SLACK_WEBHOOK_PREFIX = "https://hooks.slack.com/"  # Workflow Builder: .../triggers/...

Role = Literal[
    "reviewer",
    "fixer",
    "summary",
    "digest",
    "feedback",
    "assigner",
    "ci_approver",
    "issue_reviewer",
    "issue_implementer",
]
Weekday = Literal["monday", "tuesday", "wednesday", "thursday", "friday", "saturday", "sunday"]

_DURATION_RE = re.compile(r"^(\d+)([smhd])$")
_UNIT_SECONDS = {"s": 1, "m": 60, "h": 3600, "d": 86400}


def parse_duration(value: object) -> object:
    """Accept "90s", "30m", "48h", "2d", or a number of seconds."""
    if isinstance(value, int | float) and not isinstance(value, bool):
        return timedelta(seconds=value)
    if isinstance(value, str):
        m = _DURATION_RE.match(value.strip())
        if not m:
            raise ValueError(f"invalid duration {value!r}; use e.g. 30m, 48h, 2d")
        return timedelta(seconds=int(m[1]) * _UNIT_SECONDS[m[2]])
    return value


Duration = Annotated[timedelta, BeforeValidator(parse_duration)]


class _Model(BaseModel):
    # Typos in the YAML should fail loudly, not silently fall back to defaults.
    model_config = ConfigDict(extra="forbid", frozen=True)


class ModelDefaults(_Model):
    disable_1m_context: bool = True
    auto_compact: str = "auto"


class ModelRoles(_Model):
    reviewer: str = "claude-opus-5-5"
    fixer: str = "claude-opus-5-5"
    summary: str = "claude-opus-5-5"
    digest: str = "claude-opus-5-5"
    feedback: str = "claude-opus-5-5"
    assigner: str = "claude-opus-5-5"
    ci_approver: str = "claude-opus-5-5"
    issue_reviewer: str = "claude-opus-5-5"
    issue_implementer: str = "claude-opus-5-5"


class ModelsConfig(_Model):
    defaults: ModelDefaults = ModelDefaults()
    roles: ModelRoles = ModelRoles()


class LLMConfig(_Model):
    base_url: str  # LiteLLM proxy root, e.g. https://litellm.example.internal
    litellm_aliases: dict[str, str] = {}


class PostingConfig(_Model):
    others_prs: PostingMode = "manual"
    my_prs: PostingMode = "manual"


class ReviewConfig(_Model):
    trigger: Literal["review-requested"] = "review-requested"
    posting: PostingConfig = PostingConfig()
    include_team_requests: bool = True
    stale_after: Duration = timedelta(hours=48)
    # Check names that don't hold a review back (the green-CI gate, DESIGN.md 4.3) or an
    # approval, e.g. an optional coverage bot.
    ignore_checks: list[str] = []
    # Let a READY review of someone else's PR be an approval (auto mode only, 4.6).
    approve: bool = False


class FixerConfig(_Model):
    authors: list[str] = []  # PR authors whose PRs get the fixer; empty disables it
    max_rounds: int = Field(5, ge=1)
    # Author of the fixer's commits; empty means the owner login and its GitHub noreply email.
    commit_name: str = ""
    commit_email: str = ""
    handle_ci_failures: bool = True
    handle_merge_conflicts: bool = True
    rerun_flaky_once: bool = True
    respond_to_human_comments: bool = True


class AssignerConfig(_Model):
    """Requests my review on others' PRs that need me (DESIGN.md 4.7)."""

    enabled: bool = False
    max_diff_chars: int = Field(20_000, ge=0)  # of the diff the model sees
    # Globs over repo paths (`*` within a directory, `**` across them); a PR touching one
    # gets my review without asking the model.
    sensitive_paths: list[str] = [".github/workflows/**", "Makefile", "go.mod", "Dockerfile"]


class CIApproverConfig(_Model):
    """Finds PRs whose CI waits for a maintainer's approval and judges whether their code is
    safe to run in CI (DESIGN.md 4.8). Globs as in assigner.sensitive_paths."""

    enabled: bool = False
    # suggest: Slack me the verdict and approve only on my command; auto: approve the PRs
    # the rules or the model find safe, and Slack me the rest.
    mode: Literal["suggest", "auto"] = "suggest"
    # reviewed: only PRs the reviewer runs on (my review was requested); all: every PR.
    scope: Literal["reviewed", "all"] = "reviewed"
    max_diff_chars: int = Field(40_000, ge=0)  # a longer diff goes to me, not the model
    # Younger accounts that never contributed to the repo go to me.
    min_account_age: Duration = timedelta(days=30)
    # What decides what CI runs, where, and with what: a PR touching one goes to me.
    ci_paths: list[str] = [
        ".github/**",
        "scripts/ci-*",
        "k8s/ci/**",
        "**/Makefile",
        "**/*.mk",
        "**/Dockerfile*",
        ".golangci*",
    ]
    # New third-party code that runs in CI; the model is told to look at it.
    dependency_paths: list[str] = [
        "**/go.mod",
        "**/go.sum",
        "**/package.json",
        "**/package-lock.json",
        "**/npm-shrinkwrap.json",
        "**/requirements*.txt",
        "**/pyproject.toml",
    ]
    # Files CI never executes: a PR changing only these is approved without the model.
    inert_paths: list[str] = ["**/*.md"]


class IssuesRepoConfig(_Model):
    """Per-repo overrides of the issue agents (DESIGN.md 4.9)."""

    skip_labels: list[str] = []  # issues with one of these labels are never triaged


class IssuesConfig(_Model):
    """The issue reviewer and issue implementer (DESIGN.md 4.9). My criteria live in
    config/agents/issue-reviewer.md and issue-implementer.md."""

    enabled: bool = False  # watch every open issue and run the issue reviewer on it
    implementer: bool = False  # assigning me to an issue starts the issue implementer
    backfill: bool = True  # triage the issues already open, behind every other run
    ask_timeout: Duration = timedelta(days=3)  # an unanswered ask brings the reviewer back
    public_reads: int = Field(30, ge=0)  # jingles-gh-get calls per run outside watched repos
    # Once my self-review of an implementer draft is READY (CI green, no conflict), mark it
    # ready for review and request up to `reviewers` people (handoff.py).
    hand_off: bool = True
    reviewers: int = Field(2, ge=0, le=10)
    repos: dict[str, IssuesRepoConfig] = {}

    def skip_labels(self, repo: str) -> list[str]:
        return self.repos[repo].skip_labels if repo in self.repos else []


class LimitsConfig(_Model):
    agent_jobs: int = Field(8, ge=1)
    sandbox_jobs: int = Field(8, ge=1)
    agent_timeout: Duration = timedelta(minutes=60)
    test_timeout: Duration = timedelta(minutes=15)


class DigestConfig(_Model):
    time: dt.time = dt.time(8, 0)
    days: Literal["daily"] = "daily"


class WeeklyConfig(_Model):
    day: Weekday = "friday"
    time: dt.time = dt.time(16, 0)


class SlackConfig(_Model):
    # webhook: one-way DMs through a Workflow Builder webhook (SLACK_WEBHOOK_URL), no /pr
    # commands. app: the Chime app over Socket Mode (SLACK_BOT_TOKEN, SLACK_APP_TOKEN).
    mode: Literal["webhook", "app"] = "webhook"
    dm_user: str = ""  # app mode only: my Slack member ID
    team_channel: str = ""
    quiet_hours: str = "20:00-08:00"

    @model_validator(mode="after")
    def _check_mode(self) -> "SlackConfig":
        if self.mode == "app" and not self.dm_user:
            raise ValueError("slack.dm_user is required in app mode")
        return self

    @field_validator("quiet_hours")
    @classmethod
    def _check_quiet_hours(cls, v: str) -> str:
        if v:
            parse_time_range(v)
        return v

    def quiet_window(self) -> tuple[dt.time, dt.time] | None:
        """(start, end) local times; the window may wrap past midnight. None if disabled."""
        return parse_time_range(self.quiet_hours) if self.quiet_hours else None


_CONTROL_ISSUE_RE = re.compile(r"^[\w.-]+/[\w.-]+#\d+$")


class ControlConfig(_Model):
    # Public issue whose comments carry my commands (/pause, /resume, /digest, /rereview),
    # as "owner/repo#number"; empty disables it. Read anonymously (DESIGN.md 5.4).
    issue: str = "jgchn/jingles#1"

    @field_validator("issue")
    @classmethod
    def _check_issue(cls, v: str) -> str:
        if v and not _CONTROL_ISSUE_RE.match(v):
            raise ValueError(f"control.issue must be owner/repo#number, got {v!r}")
        return v

    @property
    def repo_and_number(self) -> tuple[str, int] | None:
        if not self.issue:
            return None
        repo, number = self.issue.split("#")
        return repo, int(number)


class TeamMember(_Model):
    slack_id: str | None = None
    areas: list[str] = []  # path globs or area names this person owns


class Resources(_Model):
    """Kubernetes container requests and limits, e.g. {"cpu": "500m", "memory": "1Gi"}."""

    requests: dict[str, str]
    limits: dict[str, str]


class ClusterConfig(_Model):
    """Deployment wiring shared by the controller, the Jobs it creates, and deploy/."""

    image: str = "ghcr.io/jgchn/jingles:main"
    pvc: str = "jingles-data"
    data_dir: Path = Path("/data")  # PVC mount path in every pod
    agent_service_account: str = "jingles-agent"
    controller_internal_url: str = "http://jingles-controller-internal:8081"
    health_port: int = 8080  # /healthz for the kubelet probes; nothing else is served there
    sandbox_api_port: int = 8081
    job_ttl: Duration = timedelta(hours=1)
    # Public repo whose config/agents/ holds the agent files, CLAUDE.md, and cluster prompt.
    claude_config_repo: str = "https://github.com/jgchn/jingles"
    claude_config_ref: str = "main"
    claude_config_sync: Duration = timedelta(minutes=5)
    config_map: str = "jingles-config"  # mounted at /etc/jingles in agent pods
    agent_resources: Resources = Resources(
        requests={"cpu": "500m", "memory": "1Gi"}, limits={"cpu": "2", "memory": "4Gi"}
    )
    sandbox_resources: Resources = Resources(
        requests={"cpu": "1", "memory": "2Gi"}, limits={"cpu": "4", "memory": "8Gi"}
    )
    # sizeLimit of the emptyDir each sandbox gets its own copy of the worktree in.
    sandbox_worktree_size: str = "10Gi"

    @property
    def db_path(self) -> Path:
        return self.data_dir / "jingles.db"

    def run_dir(self, run_id: int) -> Path:
        """Holds transcript.jsonl, review.json ($REVIEW_OUT) and result.json for one run."""
        return self.data_dir / "runs" / str(run_id)

    def mirror_dir(self, repo: str) -> Path:
        return self.data_dir / "mirrors" / f"{repo}.git"

    def worktree_dir(self, repo: str, number: int) -> Path:
        return self.data_dir / "worktrees" / repo / str(number)

    @property
    def claude_config_dir(self) -> Path:
        """Holds one directory per synced commit and the `current` symlink (jobs.claude_config)."""
        return self.data_dir / "claude-config"

    @property
    def weekly_dir(self) -> Path:
        return self.data_dir / "weekly"


class Config(_Model):
    owner: str
    namespace: str = "jchen"
    timezone: str = "America/New_York"
    repos: list[str]
    models: ModelsConfig = ModelsConfig()
    llm: LLMConfig
    review: ReviewConfig = ReviewConfig()
    fixer: FixerConfig = FixerConfig()
    assigner: AssignerConfig = AssignerConfig()
    ci_approver: CIApproverConfig = CIApproverConfig()
    issues: IssuesConfig = IssuesConfig()
    limits: LimitsConfig = LimitsConfig()
    digest: DigestConfig = DigestConfig()
    weekly: WeeklyConfig = WeeklyConfig()
    slack: SlackConfig
    control: ControlConfig = ControlConfig()
    team: dict[str, TeamMember] = {}  # keyed by GitHub login
    cluster: ClusterConfig = ClusterConfig()

    @field_validator("timezone")
    @classmethod
    def _check_timezone(cls, v: str) -> str:
        ZoneInfo(v)  # raises for unknown zones
        return v

    @field_validator("repos")
    @classmethod
    def _check_repos(cls, v: list[str]) -> list[str]:
        for repo in v:
            if repo.count("/") != 1:
                raise ValueError(f"repo must be owner/name, got {repo!r}")
        return v

    @property
    def tz(self) -> ZoneInfo:
        return ZoneInfo(self.timezone)

    def model_for(self, role: Role) -> str:
        """Model name to send to LiteLLM for a role, after alias translation."""
        model = getattr(self.models.roles, role)
        return self.llm.litellm_aliases.get(model, model)

    def posting_mode(self, pr_author: str) -> PostingMode:
        return (
            self.review.posting.my_prs
            if self.is_mine(pr_author)
            else self.review.posting.others_prs
        )

    def is_mine(self, pr_author: str) -> bool:
        return pr_author.lower() == self.owner.lower()

    def fixer_enabled_for(self, pr_author: str) -> bool:
        return any(pr_author.lower() == a.lower() for a in self.fixer.authors)

    def commit_identity(self) -> tuple[str, str]:
        """(name, email) the fixer's commits are authored with."""
        name = self.fixer.commit_name or self.owner
        return name, self.fixer.commit_email or f"{self.owner}@users.noreply.github.com"


def check_webhook_url(url: str) -> str:
    """Return url if it is a Slack webhook URL. The error never includes the URL."""
    if not url.startswith(SLACK_WEBHOOK_PREFIX):
        raise ValueError(f"{ENV_SLACK_WEBHOOK_URL} must start with {SLACK_WEBHOOK_PREFIX}")
    return url


def parse_time_range(value: str) -> tuple[dt.time, dt.time]:
    """Parse "HH:MM-HH:MM"."""
    try:
        start, end = value.split("-")
        return dt.time.fromisoformat(start.strip()), dt.time.fromisoformat(end.strip())
    except ValueError as e:
        raise ValueError(f"invalid time range {value!r}; use HH:MM-HH:MM") from e


def load_config(path: str | Path | None = None) -> Config:
    """Load and validate YAML from path, else $JINGLES_CONFIG, else DEFAULT_CONFIG_PATH."""
    path = path or os.environ.get(ENV_CONFIG, DEFAULT_CONFIG_PATH)
    with open(path) as f:
        return Config.model_validate(yaml.safe_load(f))
