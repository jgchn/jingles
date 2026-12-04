"""Agent and sandbox Jobs (owner: jobs).

Environment of an agent Job pod, set by the launcher and read by agent_run. agent_run
keeps every token out of claude's env: it writes each to a 0400 file in a private dir under
/dev/shm (a memory-backed emptyDir) and gives claude only the *_TOKEN_FILE paths, which the
wrappers (sandbox-run, jingles-gh-get) read.
"""

ENV_RUN_ID = "JINGLES_RUN_ID"
ENV_REPO = "JINGLES_REPO"  # owner/name
ENV_NUMBER = "JINGLES_PR_NUMBER"
# runs.head_sha: the head the run was requested for, e.g. the commit the fixer just pushed
ENV_HEAD_SHA = "JINGLES_HEAD_SHA"
ENV_KIND = "JINGLES_KIND"  # types.RunKind value
ENV_MODEL = "JINGLES_MODEL"  # runs.model, already alias-translated
ENV_POSTING = "JINGLES_POSTING"  # manual | auto
ENV_RUN_TOKEN = "JINGLES_RUN_TOKEN"  # bearer token for the sandbox API, unique per run
ENV_RUN_TOKEN_FILE = "JINGLES_RUN_TOKEN_FILE"  # file holding it, read by sandbox-run
ENV_GH_TOKEN_FILE = "JINGLES_GH_TOKEN_FILE"  # file holding GITHUB_READ_TOKEN, for jingles-gh-get
ENV_SANDBOX_URL = "JINGLES_SANDBOX_URL"  # cluster.controller_internal_url
ENV_REVIEW_OUT = "REVIEW_OUT"  # the reviewer writes its review JSON here; the controller posts
ENV_FIX_OUT = "FIX_OUT"  # the fixer writes its replies JSON here; the controller posts them
ENV_CI_LOGS = "JINGLES_CI_LOGS"  # dir of failed CI job logs the controller fetched for the fixer
ENV_REVIEW_CONTEXT = "JINGLES_REVIEW_CONTEXT"  # the reviewer's review-context.json
ENV_TRIAGE_OUT = "TRIAGE_OUT"  # the issue reviewer's decision JSON; the controller acts on it
ENV_IMPL_OUT = "IMPL_OUT"  # the issue implementer's PR title and body
ENV_ISSUE_CONTEXT = "JINGLES_ISSUE_CONTEXT"  # issue runs' issue-context.json
# claude_config_dir/<runs.config_sha>, mounted read-only: agent files, CLAUDE.md, cluster prompt
ENV_AGENT_CONFIG = "JINGLES_AGENT_CONFIG"
ENV_WORKTREE = "JINGLES_WORKTREE"  # set by agent_run for claude; sandbox-run resolves cwd from it
# Also set: JINGLES_CONFIG (mounted ConfigMap) and GITHUB_READ_TOKEN (Secret; in
# agent_run's env only, never claude's). LITELLM_KEY is only in the llm-proxy sidecar's env,
# never the agent container's. Never set in agent pods: GITHUB_TOKEN (read/write,
# controller only), SLACK_* tokens, or a service account token.

# Files in cluster.run_dir(run_id), on the PVC.
TRANSCRIPT_FILE = "transcript.jsonl"  # claude --output-format stream-json, one event per line
REVIEW_FILE = "review.json"  # $REVIEW_OUT, a types.ReviewPayload
RESULT_FILE = "result.json"  # types.RunResult.to_dict()
FIX_FILE = "fix.json"  # $FIX_OUT, a types.FixPayload
BUNDLE_FILE = "fix.bundle"  # the fixer's new commits, bundled by agent_run for the controller
CI_LOGS_DIR = "ci-logs"  # $JINGLES_CI_LOGS: <job>.log tails, written before a fixer run starts
# $JINGLES_REVIEW_CONTEXT, written before a reviewer run starts (reviewing.write_review_context)
REVIEW_CONTEXT_FILE = "review-context.json"
TRIAGE_FILE = "triage.json"  # $TRIAGE_OUT, a types.TriagePayload
IMPL_FILE = "impl.json"  # $IMPL_OUT, a types.ImplPayload
# $JINGLES_ISSUE_CONTEXT, written before an issue run starts (issues.write_issue_context);
# agent_run also reads its default_branch to check out the branch's tip.
ISSUE_CONTEXT_FILE = "issue-context.json"
PUBLIC_READS_FILE = "public-reads"  # jingles-gh-get's count of reads outside watched repos

# Let git authenticate to GitHub with GH_TOKEN, without writing credentials to disk. The
# helper is a shell function, not `gh auth git-credential`: git runs under CAPPED_GIT's
# ulimit -v, which the Go runtime in gh can't start under on a many-core node.
GIT_AUTH_ENV = {
    "GIT_CONFIG_COUNT": "1",
    "GIT_CONFIG_KEY_0": "credential.https://github.com.helper",
    "GIT_CONFIG_VALUE_0": '!f() { echo username=x-access-token; echo "password=$GH_TOKEN"; }; f',
    "GIT_TERMINAL_PROMPT": "0",
}
