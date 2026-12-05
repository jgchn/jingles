# Jingles & Chime: always-on PR assistant on the cluster

> This describes the Python controller in `src/jingles/`, which is legacy until the cutover to the Go rewrite. The Go engine's design is [generic-agents.md](generic-agents.md); its deploy and cutover are [engine/deploy/README.md](engine/deploy/README.md).

Status: draft for discussion (revised 2026-12-04, rev 16)
Owner: jgchn

**Names:** *Jingles* is the system (controller, agent Jobs, the public PR board) and the shorthand used everywhere: repo `jingles`, cluster resources prefixed `jingles-`. *Chime* is the Slack bot that reports to me.

Revision notes (rev 16): the issue agents. Jingles watches every open issue in the watched repos: an issue reviewer per issue run closes what no longer holds (with evidence), comments only when it adds something, and finds the issue's owner, assigning me or asking anyone else and assigning them once they agree; when I'm assigned, an issue implementer opens a draft PR that the reviewer and fixer loop takes over. Both are read-only agent Jobs; the controller checks and carries out what they decide (4.9).

Rev 15: the CI approver. GitHub holds an outside contributor's `pull_request` workflow runs until a maintainer approves them, so with the green-CI gate neither CI nor the reviewer would ever run on such a PR, and the gate's 5-minute rule for repos without CI would have reviewed it before its CI ran. A head with held runs now reads `awaiting_approval` and keeps the hold (and blocks the reviewer's approval). The CI approver judges whether a held head's code is safe to run in CI, with hard rules for what a person must see or what is inert and one model call with no tools for the rest, and tells me in Slack; I approve with `/approveci <PR url>`, or in `auto` mode it approves what it finds safe (4.8).

Rev 14: a calmer reviewer. A review of new code waits for green CI on its head (red CI and conflicts are the author's to act on, so nothing is posted meanwhile), and `VERDICT: WAITING_ON_CI` is gone. CI state counts only the newest run and attempt of each check. The reviewer reports only what the author must act on, with evidence for every Blocking and Should fix finding, reviews only the diff since its last review on follow-up rounds, and may write nothing. Before each run the controller writes `review-context.json` (the last reviewed sha, and Jingles' threads with their resolved state); after it, the controller checks and carries out what `review.json` asks beyond the review: resolving fixed threads, `+1` and `eyes` reactions, and, behind `review.approve`, posting a READY review of someone else's PR as the approval, which it dismisses once a newer head isn't ready. Agents keep the read-only token (sections 1, 4.2, 4.3, 4.6, 5.2, 8, 9).

Rev 13: the assigner. Each poll, the controller evaluates every open, non-draft PR in the watched repos that isn't mine and has never requested me or my teams. The controller gathers evidence (blame on the lines the PR changes, reverts of or work built on mine, my part in its discussion and in linked issues and PRs, CODEOWNERS, my past reviews of these files, sensitive paths, callers of changed APIs in my code); hard rules assign on an @-mention, a revert of my code, or a sensitive path, and skip PRs already covered by an approval or a bigger owner of the code, or with nothing connecting me; an `assigner`-role LLM call judges the rest against my criteria in `config/agents/pr-assigner.md`. When the PR needs me, the controller requests my review on GitHub, and the existing review-request path (4.1) starts the reviewer. One decision per PR head, never a second request after I remove myself; off by default (sections 3.3, 3.4, 4.1, 4.7, 5.2, 8, 9).

Rev 12: v2, the fixer. The fixer still holds only the read-only token: it edits its worktree, commits locally with `jingles-git` (`add`, `rm`, `restore`, `commit`, `merge`, fixer runs only), and writes its thread replies, an optional PR comment, and a CI re-run request to `$FIX_OUT`. After claude exits, `jingles-agent-run` bundles the new commits; the controller fetches the bundle into its mirror with fsck on, checks that it descends from the PR head the run started from (still the head on GitHub, on a branch of the repo itself), fast-forwards the branch with its own token (never a force-push), then posts the replies with markers so a retry never posts twice, and re-runs failed CI jobs once. Before a fixer run the controller saves the failed CI jobs' log tails into the run dir, since agents can't reach the log storage. Human comments on my PRs start the fixer, wake a finished loop, and reset its round count; ready, rejected, and blocked pings go to Slack, held during quiet hours. The fixer is opt-in per deploy (`FIXER=on`), since the controller's token needs Contents and Actions write (sections 3.3, 4.4, 5.1, 8, 9).

Rev 11: the status page is gone, and nothing on the cluster accepts inbound traffic except `/healthz` for the kubelet probes and the sandbox API for agent pods (no Route, no oauth-proxy, no status page Service). GitHub-native pieces replace it: in `manual` mode a draft becomes my own **pending review** on the PR, which I edit and submit (or delete) on GitHub, and the controller follows it by review id (section 4.6); pause, resume, on-demand digest, and re-review are comments on a public **control issue** (section 5.4); the digest gains a status line and a "Drafts waiting on GitHub" section (5.2); a scheduled workflow publishes a public **PR board** with turnaround metrics to GitHub Pages (6.1); and `deploy/transcript.sh <run-id>` prints a run's transcript.

Rev 10: Chime gets a webhook mode, now the default, for workspaces where I can't install apps. A Slack Workflow Builder workflow started "From a webhook" DMs me its `message` variable; Chime POSTs plain-text digests (same sections, raw URLs, split into labeled parts under 3,500 characters) and alerts to it, retrying 429 and 5xx, and never logs the URL. There is no Socket Mode or slack_bolt in this mode, so `/pr` commands are app mode only; Pause, Resume, and Send digest now (which doesn't move the scheduled window) are on the status page in both modes (sections 5.4, 5.6, 6.1). The 5.5 manifest enables the Messages tab and fixes the `/pr` usage hint. GitHub tokens are fine-grained PATs owned by `inference-sim` with v0's minimal permissions (section 8).

Rev 9: the LiteLLM key leaves the claude container. A native sidecar in each agent pod (`jingles-llm-proxy`, on `127.0.0.1:4000`) holds the key and forwards only `POST /v1/messages` and `/v1/messages/count_tokens` to LiteLLM, adding its own `Authorization`; claude gets a placeholder token. The deps Job checks every lockfile `npm ci` reads (`npm-shrinkwrap.json` as well as `package-lock.json`) in each dir with a `package.json`, and skips a project without one. Posting strips HTML comments until none are left, from inline comments too, and only a review whose last line is the draft's marker counts as posted. CLAUDE.md and agent files may not use `@` imports, and agent pods no longer mount the Go module cache (sections 3.3, 8).

Rev 8: hardening against untrusted PR content. The deps Job works on an `emptyDir` copy of the worktree and writes only the run's own cache (`cache/runs/<run_id>/`), which carries the Go modules and `node_modules` to that run's sandboxes and is deleted when the run finishes; npm ignores project `.npmrc` files and refuses lockfiles with non-registry sources, and Go always verifies against `sum.golang.org`. Agent frontmatter is limited to `name`, `description`, `tools`, and `model`. Agent tokens reach claude's tools only as 0400 files on a memory-backed `/dev/shm`, never as env vars. Workflow actions are pinned to commit SHAs and the deployed image to a sha tag or digest; the status page checks the proxy's `X-Forwarded-User` against my OpenShift username (sections 3.3, 8).

Rev 7: everything that shapes agent behavior is config in this repo under `config/agents/` (the cluster `pr-reviewer.md` and `pr-fixer.md`, `CLAUDE.md`, and the appended `cluster-prompt.md`). The controller syncs it every 5 minutes into one directory per commit, validates it, and switches a `current` symlink atomically; each run pins the version current when it was created and mounts exactly that one, so updates need no new image or redeploy and never disturb running agents. Tool permissions stay in code and config can't widen them (sections 3.3, 8, 9).

Rev 6: agents never hold a GitHub token that can write. The reviewer always writes its review to `$REVIEW_OUT` and the controller posts it (on my click, or right after the run in `auto` mode); agent pods get a read-only token, subPath mounts instead of the whole PVC, and no package registry access, with dependencies fetched by a per-run deps Job (sections 3, 4.6, 8, 9).

Rev 5: named the project Jingles & Chime; resources use the `jingles-` prefix and the Slack app is named Chime.

Rev 4: Slack bot moves into v0 (digest, alerts, basic commands, no review previews); reviews on others' PRs are drafts by default, posted from the status page with one click, inline comments included (sections 4.6 and 6.1.1).

Rev 3: models configurable per role, default Opus 5.5 everywhere with 1M context disabled and auto-compaction on (mirrors my local settings); the fixer now handles CI failures and merge conflicts automatically; adopted Slack commands, Friday weekly summary, review quality feedback loop, and a status page; dropped stale nudges; team review requests trigger the reviewer; digest runs every day including weekends; deploys to the `jchen` namespace.

Rev 2: one agent run per PR, many PRs in parallel; tests run on every PR regardless of author, so sandboxing is required from day one; LLM access through my LiteLLM credentials; reviews post as me; the reviewer only runs on PRs that request my review, while the digest covers all new PRs and issues; team message tags people in Slack; Slack app install steps added.

## 1. Goal

Run my PR workflow on the cluster so it keeps going when my laptop is off:

1. Every PR that requests my review (directly or through a team I'm on) gets its own `pr-reviewer`, which follows the PR through revisions until it reaches a final verdict or goes quiet.
2. Every PR I author gets its own `pr-reviewer` plus `pr-fixer` loop, which also keeps CI green and the branch conflict-free, so it's ready by the time I ask teammates to review.
3. Chime, my personal Slack bot, sends me a daily digest of everything new (PRs and issues), a Friday weekly summary, and pings me when my PRs are ready to merge. I can also talk to it with `/pr` commands, or comment commands on a control issue.
4. The assigner reads every other open PR and requests my review on the ones that need me, so they get a reviewer too.
5. The CI approver finds outside contributors' PRs whose CI waits for a maintainer's approval and tells me whether their code looks safe to run, so CI and the reviewer don't stall on them.
6. A public PR board on GitHub Pages shows the watched repos' open PRs, the posted verdicts, and turnaround metrics.
7. The issue agents watch every open issue: the issue reviewer closes stale ones, comments when it has something worth saying, and routes each to its owner (assigning me, or asking someone else first); assigning me starts the issue implementer, which opens a draft PR for the loop in 2.

Non-goals for v1: merging PRs (Jingles may approve others' PRs, behind `review.approve`, 4.6, but never merges), posting to team channels without my confirmation, reviewing repos outside the watch list.

## 2. Requirements and decisions

| # | Requirement | Decision |
|---|---|---|
| R1 | Watch `inference-sim/inference-sim`, `inference-sim/accuracy-dashboard`, `inference-sim/blis-config-search` | Repo list lives in config; adding a repo is a one-line change. |
| R2 | Review PRs that request me | The reviewer runs on PRs requesting my review directly or through a GitHub team I'm on, and on my own PRs. Other PRs are summarized in the digest but not reviewed. |
| R3 | A dedicated reviewer (and fixer) per PR, in parallel | Each PR run is a separate Kubernetes `Job`. Different PRs run concurrently; runs on the same PR are serialized. |
| R4 | Re-run on updates | New head sha, or a new review/comment from a human. Agent comments carry `<!-- pr-reviewer -->` / `<!-- pr-fixer -->` markers and never count. |
| R5 | Stop on approval, or after 2 days with no update | Stop active work but keep watching cheaply: a dormant PR wakes up on a later push or comment. A `READY` PR also wakes up on new commits. |
| R6 | Run tests on every PR, any author | Test execution happens in a sandbox with no credentials and no network (section 8). |
| R7 | Behave exactly like my local setup | Same agent files, global `CLAUDE.md`, Claude Code CLI in headless mode, same toolchain, and the same model settings as `~/.claude/settings.json`. |
| R8 | LLM access via my LiteLLM credentials | Claude Code points at the internal LiteLLM proxy with my LiteLLM key. |
| R9 | Models configurable | One model per role in config. Default `claude-opus-5-5` for every role, 1M context disabled, auto-compaction on. |
| R10 | Post as me | Reviews, replies, and fixer pushes use my personal GitHub token, held only by the controller (section 8). |
| R11 | Fixer handles CI and conflicts | On my PRs, failing CI checks and merge conflicts with the base branch trigger the fixer automatically, with no Slack ping unless it gets stuck. |
| R12 | Daily digest at 8:00 AM Eastern, every day | DST-aware, weekends included. Covers review requests, my PRs, and all new PRs and issues, each with a one-sentence summary, plus a team message tagging the right people. |
| R13 | Ping when my PR is ready to merge | Immediately, once the loop reaches `READY` with CI green and no conflicts. |
| R14 | Friday weekly summary | Every Friday (time configurable, default 4:00 PM ET). Section 6.2. |
| R15 | Deployment | OpenShift namespace `jchen`. |

## 3. Architecture

```
                GitHub API (poll every 60s, ETag-cached)
                             |
                             v
 +------------------- OpenShift namespace: jchen -------------------+
 |                                                                   |
 |  jingles-controller (Deployment, 1 replica)                       |
 |   - poller: open PRs, checks, mergeability, new issues            |
 |   - per-PR state machine + per-PR lock (SQLite on PVC)            |
 |   - scheduler: daily digest, Friday summary, 48h staleness sweep  |
 |   - Slack: workflow webhook DMs, or app over Socket Mode (/pr)    |
 |   - control issue commands (public, read-only token)              |
 |   - inbound: only /healthz (kubelet) and the sandbox API (agents) |
 |   - mirrors; reviews, fixer pushes and replies (only GitHub writer)|
 |   - launches one agent Job per PR run ----------+                 |
 |                                                 |                 |
 |  agent Job (one per PR run, many in parallel)   v                 |
 |   - claude -p ... --agent pr-reviewer | pr-fixer                  |
 |   - has: read-only GitHub token; LiteLLM key in a sidecar only    |
 |   - mounts its worktree and run dir; mirror read-only; no DB      |
 |   - writes $REVIEW_OUT or local commits + $FIX_OUT; never posts   |
 |   - runs tests only through `sandbox-run` ---------+              |
 |                                                    |              |
 |  deps Job (once per run, before its sandboxes)     v              |
 |   - go mod download, npm ci --ignore-scripts into the run's cache |
 |   - NO secrets, egress only to the package registries             |
 |  sandbox Job (one per test command)                               |
 |   - same image, size-limited emptyDir copy of the worktree        |
 |   - NO secrets, NetworkPolicy denies all egress                   |
 |   - CPU/memory/time limits                                        |
 |                                                                   |
 |  PVC: repo mirrors, worktrees, SQLite state, transcripts, caches  |
 |  Secrets: GitHub PATs (read/write, read-only), LiteLLM, Slack     |
 +-------------------------------------------------------------------+
            |                                  |
            v                                  v
   LiteLLM proxy (internal network)    Slack DM to me

 GitHub Actions (every 5 min): scripts/build_pages.py -> GitHub Pages PR board (public data)
```

### 3.1 Why polling instead of webhooks

Webhooks need a public HTTPS endpoint into the cluster and admin rights on each repo's webhook settings. Polling three repos once a minute with conditional requests (304s don't count against the rate limit) is cheap, works behind the firewall, and recovers on its own after a restart.

### 3.2 One Job per PR run

- When a PR needs work, the controller creates a `Job` named like `jingles-review-inference-sim-1234-<short-sha>` (or `jingles-fix-...`). Ten PRs mean ten reviewers side by side.
- A per-PR lock ensures only one agent Job is active per PR. A push that lands mid-run marks the PR dirty; a fresh run starts when the current one finishes.
- A global cap (default 8 concurrent agent Jobs, tuned to the `jchen` quota) queues the rest in arrival order.
- Jobs get `activeDeadlineSeconds` (60 minutes, so large PRs fit) and `ttlSecondsAfterFinished`. The controller copies the transcript to the PVC before the Job is cleaned up.

### 3.3 Running the agents

Inside the agent Job, the controller renders a `settings.json` from the config, matching my local `~/.claude/settings.json`:

```json
{
  "model": "claude-opus-5-5",
  "env": { "CLAUDE_CODE_DISABLE_1M_CONTEXT": "1" },
  "modelSettings": { "claude-opus-5-5": { "autoCompactWindow": "auto" } },
  "attribution": { "commit": "Assisted-by: Claude Code", "pr": "" }
}
```

The `attribution` replaces Claude Code's default `Co-Authored-By: Claude` trailer on the fixer's commits, which inference-sim's prcheck rejects (X20), with the one `Assisted-by` line it asks for.

and sets:

```bash
export ANTHROPIC_BASE_URL=http://127.0.0.1:4000  # the llm-proxy sidecar; it forwards to llm.base_url
export ANTHROPIC_AUTH_TOKEN=jingles-sidecar      # placeholder; the sidecar adds the real key
export ANTHROPIC_MODEL=<models.reviewer or models.fixer>
# Pin Claude Code's background/subagent model slots too, so "Opus for everything" really is everything:
export ANTHROPIC_DEFAULT_OPUS_MODEL=<models.reviewer or models.fixer>
export ANTHROPIC_DEFAULT_SONNET_MODEL=<same>
export ANTHROPIC_DEFAULT_HAIKU_MODEL=<same>
export GITHUB_READ_TOKEN=...                    # read-only, for jingles-gh-get; GH_TOKEN is empty

claude -p "Review https://github.com/inference-sim/inference-sim/pull/1234" \
  --agent pr-reviewer --output-format stream-json --verbose \
  --append-system-prompt "<config/agents/cluster-prompt.md, rendered>"
```

(Exact flags and env names to be verified against the installed CLI version.) The controller reads the final `VERDICT: ...` or `STATUS: ...` line.

Agent behavior is config, not code. Everything that shapes it lives in this repo under `config/agents/`:

| File | What it is |
|---|---|
| `pr-reviewer.md` | The cluster reviewer: my local agent's review standards, severity labels, body format, marker, and verdict line, with cluster mechanics (worktree already at `$JINGLES_WORKTREE`, `jingles-gh-get`, `jingles-git`, `sandbox-run`, review written to `$REVIEW_OUT`) |
| `pr-fixer.md` | The cluster fixer: conflicts, then CI failures, then review feedback (4.4); commits with `jingles-git`, writes replies to `$FIX_OUT`, and ends with a STATUS line |
| `CLAUDE.md` | The global writing rules (American English, no em dashes, one-line captions) |
| `pr-assigner.md` | The assigner's criteria (4.7): when a PR I wasn't asked to review needs me, read by one model call with no tools |
| `pr-ci-approver.md` | The CI approver's criteria (4.8): when an outside contributor's code is safe to run in CI, read by one model call with no tools |
| `cluster-prompt.md` | Appended to the system prompt; `$JINGLES_WORKTREE`, `$REVIEW_OUT`, `$FIX_OUT`, `$JINGLES_CI_LOGS`, and `$JINGLES_REVIEW_CONTEXT` are replaced with the run's paths. It says agents never post or push: the reviewer writes to `$REVIEW_OUT`, the fixer commits locally and writes to `$FIX_OUT` |

Updating them is a commit to `main`, with no new image or redeploy:

- **Sync.** Every 5 minutes the controller fetches `cluster.claude_config_ref` (`CLAUDE_CONFIG_REF`, default `main`) of the public `cluster.claude_config_repo` (default this repo; no token needed) and writes `config/agents/` of each new commit into its own directory, `claude-config/<sha>/`.
- **Validate, then activate.** All six files must exist (the four above and the assigner's and CI approver's criteria, `pr-assigner.md` and `pr-ci-approver.md`, 4.7 and 4.8), both agent files' frontmatter must parse with names `pr-reviewer` and `pr-fixer` and set no keys beyond `name`, `description`, `tools`, and `model` (so no `hooks`, `mcpServers`, or `permissionMode`), and every tool they list must be one the permissions allowlist allows (`permissions.allowed_tools()`). Only then does a new `current` symlink replace the old one in a single rename, so a reader sees the old or the new version, never part of one. A bad commit or a failed fetch leaves `current` alone and alerts once per failing commit.
- **Pin per run.** A run records the version `current` points to when it is created (`runs.config_sha`; a run created before the first sync pins when it starts, and waits queued until there is a version). Its pod mounts exactly `claude-config/<config_sha>/` read-only, so a sync mid-run never changes what a running agent sees.
- **Retention.** The last 5 versions stay, plus any a queued or running run still pins.

The image pins the toolchain the repos need (Go from `go.mod`, Python from each repo's requirements).

### 3.4 Models

Every LLM call has a role, and each role's model is set in config (section 9):

| Role | Used for | Default |
|---|---|---|
| `reviewer` | `pr-reviewer` runs | `claude-opus-5-5` |
| `fixer` | `pr-fixer` runs (review feedback, CI, conflicts) | `claude-opus-5-5` |
| `summary` | one-sentence PR and issue summaries | `claude-opus-5-5` |
| `digest` | team message, reviewer suggestions, weekly summary | `claude-opus-5-5` |
| `feedback` | weekly agent-file improvement proposals | `claude-opus-5-5` |
| `assigner` | deciding whether a PR needs my review (4.7) | `claude-opus-5-5` |
| `ci_approver` | deciding whether a PR's code is safe to run in CI (4.8) | `claude-opus-5-5` |

Global settings apply to all roles: `disable_1m_context: true`, `auto_compact: auto`. If the LiteLLM proxy exposes models under different names, a `litellm_aliases` map translates them (for example `claude-opus-5-5: opus-5-5-internal`), so the rest of the config keeps standard model IDs.

Summaries are cached per head sha or issue edit time, so Opus for summaries adds little cost.

## 4. PR lifecycle

### 4.1 Which PRs get agents

| PR | Reviewer | Fixer | In digest |
|---|---|---|---|
| Requests my review, or a team I'm on (now or at any point) | Yes | No | Yes, under "Needs your review" |
| Authored by me | Yes | Yes, including CI and conflicts | Yes, under "Your PRs" |
| Anything else, the assigner says it needs me (4.7) | Yes, once my review is requested | No | Yes, under "Needs your review", with the assigner's reason |
| Anything else | No (unless I ask via `/pr review`) | No | Yes, under "New PRs" |

"Requested at any point" matters: once the reviewer posts a review as me, GitHub removes me from the pending reviewers. The controller records the request the first time it sees it (and checks the PR timeline for `review_requested` events), so the loop doesn't stop after its first comment. A re-request counts as an update.

Team requests: the controller looks up my team memberships (`gh api user/teams`, refreshed daily) and treats a request to any of those teams as a request to me.

### 4.2 State machine (per PR)

```
       review requested / my PR opened
                |
                v
   +------> REVIEWING ------------------------+
   |            |                             |
   |   VERDICT: CONTINUE                VERDICT: READY / REJECT / CLOSED
   |            |                             |
   |            v                             v
   |   my PR? --yes--> FIXING            DONE (wakes on new commits,
   |     | no             ^  |                 and for my PRs on CI
   |     v                |  |                 failure or conflict)
   |  WAITING             |  | STATUS: CONTINUE (pushed) -> REVIEWING
   |     |                |  | STATUS: DONE -> DONE
   |     |                |  | stuck -> BLOCKED, Slack me
   |     |     CI failed / conflict with base (my PRs only)
   |     | new push / human comment / re-request
   +-----+
         | no update for 48h
         v
      DORMANT (no runs; wakes on any update)
```

A review of new code waits in WAITING until CI on its head is green (4.3), so the reviewer always sees finished CI and needs no "waiting on CI" verdict. A fixer that ends `STATUS: DONE` while such a review is held leaves the PR in WAITING rather than DONE, so the held review still comes.

### 4.3 Change detection

A PR is "changed" when any of these differ from the stored snapshot:

- `headRefOid` (new commits)
- a review or comment without an agent marker, newer than the last run (my own manual comments count)
- PR state (closed, merged, reopened, draft toggled) or a new review request
- my PRs only: CI newly failed (a check run failed and every check on the head has finished, so all failures are known, their logs can be saved, and GitHub allows a re-run), or `mergeable` turning `CONFLICTING` (polled because the base branch can move while my PR sits still)

CI state counts the check runs GitHub's PR rollup counts: the newest of each name in each check suite (so a re-run's latest attempt), and none from an Actions run that a newer run of the same workflow and event superseded (for example, one canceled by concurrency). The check-runs endpoint returns those stale runs too, even with its default `filter=latest`, and without this a superseded run's failures would read as CI failing for good.

No change, no Job.

**The green-CI gate.** A reviewer run for new code (new commits, a new PR, reopened or draft toggled, a first review request, the follow-up after the fixer pushed or after commits arrived mid-run) doesn't start right away. The PR gets `prs.review_held_since` instead, and each poll (which fetches held PRs every cycle, since CI finishing doesn't change `updated_at`) starts the reviewer, with trigger `ci_finished`, once every check that counts passed on the head:

- **Red CI:** the hold stays and nothing is posted; the author sees the failure already. A re-run that passes, or a new commit whose CI passes, opens it. On my PRs CI failures still start the fixer at once, and the hold stays for the review that follows.
- **A new push** restarts the hold on the new head, so a burst of pushes gets one review, of the last commit.
- **No checks** 5 minutes after the hold began: the gate opens, so repos without CI are still reviewed. A head whose `pull_request` runs GitHub holds for a maintainer's approval has no checks either, but it isn't a head without CI: it reads `awaiting_approval`, and the hold stays until the runs are approved and pass (4.8).
- **Which checks count:** all of them, except names in `review.ignore_checks` (an optional coverage bot, say).
- **Merge conflicts** hold nothing and start no reviewer; `CONFLICT` stays a fixer trigger on my PRs.
- **No wait:** a re-request, `/rereview`, and a human comment with no new commits (the reviewer answers it now) skip the gate; fixer triggers are unchanged. While a review is held and no run is on its way, a person's comment asking for another look ("PTAL", "re-review") gets an `eyes` reaction from the controller once (`auto` mode), so the author knows it was seen.
- **Visibility:** the digest says "Waiting on green CI.", "CI failed, waiting on the author.", or that CI is waiting for approval (4.8) for a held PR, so a quiet reviewer doesn't look stuck. The public PR board can't see the hold; its "Waiting on CI" lane still shows running checks.

### 4.4 My PRs: reviewer and fixer loop

The fixer acts on three kinds of input, in this order of priority on each run:

1. **Merge conflicts.** Merge the base branch into the PR branch (a merge commit, never a rebase or force-push, so history and review threads stay intact), resolve the conflicts, run the tests in the sandbox, and push. If a conflict is ambiguous (both sides changed the same logic in incompatible ways), stop and report `BLOCKED` with the conflicting hunks instead of guessing.
2. **CI failures.** Read the failing job logs (`gh run view --log-failed`), fix what the PR caused, run the tests, and push. If the failure looks unrelated to the PR (infra flake, runner timeout, a test that also fails on `main`), re-run the failed jobs once (`gh run rerun --failed`); if it fails again, report it instead of patching around it.
3. **Review feedback.** Same as today: fix Blocking and Should fix findings, cheap Nits, and reply in threads.

`config/agents/pr-fixer.md` carries these steps: never rebase or force-push, merge the base branch to resolve conflicts, and end with `STATUS: CONTINUE` (it committed, replied, or asked for a re-run), `STATUS: DONE (ready|rejected|closed|nothing to do)`, or `STATUS: BLOCKED (<reason>)` so the controller can tell "stuck" apart from "done".

How the fixer's work reaches GitHub (the fixer never holds a token that can write):

- **In the agent pod.** The fixer edits files in its worktree (never `.git`) and commits with `jingles-git add|rm|restore|commit|merge`, authored as `fixer.commit_name`/`commit_email` (default my login and its noreply address); options that read files outside the repo or run programs (`commit -F`, `-t`, `--author`, signing, `merge -s`, `--pathspec-from-file`) are refused. Base branches are there as `origin/<branch>`. It writes `{"replies": [{"comment_id", "body"}], "comment", "rerun_failed"}` to `$FIX_OUT`. When claude exits, `jingles-agent-run` bundles the commits HEAD gained over the PR head (minus what the base branches already have) into the run's `fix.bundle` and records the new HEAD in `result.json`.
- **CI logs.** Agents can't reach Actions' log storage, so before a fixer Job starts the controller saves the last 64 KiB of each failed job's log on the head under the run's `ci-logs/` (`$JINGLES_CI_LOGS`), leaving out superseded workflow runs as CI state does (4.3).
- **In the controller,** before the state machine sees the run: it validates `fix.json` (bad JSON fails the run), re-reads the PR, and pushes only if the PR head is still the commit the run started from and the branch lives in the repo itself (not a fork). The bundle is fetched into the controller's mirror under a temporary ref with fsck on, must end at the reported commit and descend from that head, and each commit it adds over the head and the base branch must pass the trailer rules of inference-sim's prcheck X20 (no tool as `Co-authored-by` or `Signed-off-by`, at most one `Assisted-by`), since a commit that reached GitHub can't be taken back without a force-push. Then it is pushed as a plain fast-forward to the PR branch with the controller's token. Then each reply goes into its thread and the comment onto the PR, through the same HTML comment stripping as reviews, each ending with its own marker (`<!-- pr-fixer run=N reply=I -->`); ones GitHub already shows are skipped, so re-applying after a crash never posts twice. Last, if the fixer asked and nothing was pushed, the failed jobs on the head are re-run once (only runs still on their first attempt, and only with `rerun_flaky_once`). The follow-up reviewer is requested for the pushed commit, which becomes the PR's stored head right away (unless the poller already saw the head move), since the poller sees the push a cycle later and GitHub moves `refs/pull/<n>/head` a moment after it; the agent pod checks out the run's head when it descends from `refs/pull/<n>/head`. That follow-up review waits for green CI on the pushed commit (4.3).
- **Outcomes.** A head that moved or a closed PR fails the run quietly (the poller's next look starts what comes next); a refused push, a bad bundle, or a fork fails it with an alert. A fixer that says `CONTINUE` but pushed, replied, and re-ran nothing becomes `BLOCKED (the fixer changed nothing)`, so the loop can't spin. A run whose work a crash left unapplied (`runs.fix_state` still `pending`) is applied at the next startup.

Loop control:

- Round cap: 5 fixer runs per PR (reviews, CI, and conflict fixes all count), then `BLOCKED` with a Slack message. A person waking a `DONE`, `BLOCKED`, or `DORMANT` PR (a push, a comment, a review request) starts a fresh set of rounds; CI failures and conflicts alone don't, so a fix that keeps breaking CI stays capped.
- The fixer addresses all comments on my PRs: the reviewer's and teammates' alike. New human comments trigger a fixer run, and wake a `DONE` or `BLOCKED` loop (configurable via `respond_to_human_comments`; without it, comments go to the reviewer and don't wake a finished loop).
- Suggested workflow: open as a **draft**, let the loop run, get the "ready" ping, then mark it ready for review and send the team message.

### 4.5 Posting as me

- The markers (`<!-- pr-reviewer sha=... -->`, `<!-- pr-fixer -->`) are the only way the system tells its own comments apart from mine. They must never be stripped.
- Teammates can't tell agent comments from mine. That's intended, which is why the shadow phase (section 10) matters.

### 4.6 Posting modes

Agents never post. Every reviewer run gets one cluster-only instruction: write the review payload it would send to `gh api .../reviews` to `$REVIEW_OUT` instead of calling the API. The payload is the same JSON it builds today (`commit_id`, `body`, `comments`), plus the requests below. When the run finishes, the controller validates it (`event` absent, `COMMENT`, or `APPROVE`, `commit_id` equal to the commit the run checked out, well-formed comments, `resolve` and `react` well formed; anything else fails the run) and stores it as a draft, unless it has nothing to post (no comments and an empty body), which is a valid, silent run: the verdict still comes from the VERDICT line. The body it sends is the agent's text with every HTML comment stripped, then the draft's marker (`<!-- pr-reviewer sha=... draft=N -->`) as the last line. Then, set in config:

- **`manual`:** the controller creates the review as my **pending review** on the PR: `POST /repos/{o}/{r}/pulls/{n}/reviews` with `commit_id`, `body`, and `comments` and no `event`, so only I can see it until I submit it. It stores the returned review id on the draft. I review it in the PR's Files tab like any review of mine: edit or delete comments, change the body, then submit it as Comment, Approve, or Request changes, or delete it.
- **`auto`:** the controller posts the draft right after the run as one submitted `COMMENT` review. The draft is claimed first; if a post's outcome is unknown (timeout, controller crash), the controller looks for that marker on GitHub before trying again, at the time or at the next startup, so a review is never posted twice.

GitHub allows one pending review per user per PR, so before creating one the controller looks at my pending review on the PR, if any:

- **An agent's** (its id is stored on a draft, or its body's last line is a Jingles marker): deleted, and that draft marked superseded. A pending review with this draft's own marker is adopted instead, which settles a create whose outcome was unknown.
- **My own** (no marker): never touched. The draft stays local as `waiting`, the next poll retries it, and the digest lists it as "waiting: you have your own pending review".

Each poll of a repo, the controller follows every draft on GitHub by review id, not by marker (I may edit the body):

- Still `PENDING`: nothing to do.
- Any other state (`COMMENTED`, `APPROVED`, `CHANGES_REQUESTED`): the draft is posted, with the review's URL. The controller fetches the submitted review's comments and records feedback (6.3) for agent comments I deleted (`bad`) or edited (`edited`) before submitting, matched by path and line.
- Gone (404): I deleted it, so the draft is discarded.

A submitted review still ending with its marker is the agent's for change detection (4.3); if I edit the marker out, the submitted review counts as mine, like any comment I write.

A draft whose PR closed is discarded. A new reviewer run on the PR replaces an older draft (one not on GitHub yet at once, one on GitHub when its pending review is deleted). A review GitHub refuses (for example a comment line outside the diff) is marked rejected and alerts once; any other failure leaves the draft to the next poll.

Default in the code: `manual` for all PRs. The deployed config uses `auto` for both after the first live reviews held up (2026-12-02), so reviews post as COMMENT reviews without a click; the fixer loop (v2) needs `auto` on my own PRs anyway.

**Review context.** Before a reviewer Job starts, the controller writes `review-context.json` into its run dir (`$JINGLES_REVIEW_CONTEXT`): `last_reviewed_sha`, the head of the PR's latest successful reviewer run whether or not it posted (a silent run leaves the last marker behind), and `threads`, each inline thread a Jingles review started (its first comment belongs to a review of mine ending with a draft marker), by first comment id, with its resolved state, which only GraphQL shows. Follow-up rounds review `last_reviewed_sha..HEAD`.

**Requests.** Like the fixer's `fix.json` (4.4), `review.json` may ask the controller for what the read-only agent can't do; each is checked, and anything not allowed is dropped and logged without failing the run. All of it is `auto` mode only (in `manual` mode nothing may show before I submit) and needs the run's head to still be the PR head. The draft is held until they are carried out, so the poller can't post it before the approval is decided; one a crash left held is released at startup and posts as it stands:

- **`resolve: [<first comment id>]`**, possibly the payload's only field: resolves a thread (GraphQL `resolveReviewThread`) only if it is an open Jingles thread. The author's, mine, and other reviewers' threads are never touched. The reviewer resolves instead of announcing fixes.
- **`react: [{"comment_id", "content"}]`**, `+1` or `eyes` only, one per comment: on a person's reply in a Jingles thread, or on another reviewer's comment (agreement instead of a duplicate finding), never on mine, an agent's, a bot's, or the author's comments outside Jingles' threads. Inline comments use Pull requests write; PR conversation comments need Issues write, and without it the controller logs once and skips them.
- **`event: "APPROVE"`** with a READY verdict, behind `review.approve` (default false): the READY review itself becomes the approval, one review with no separate comment, only if the PR isn't mine (GitHub refuses that; my PRs keep the ready ping), CI is green or absent (`review.ignore_checks` aside), `mergeable` is `MERGEABLE` (GitHub computes it lazily, so an `UNKNOWN` read is retried up to 3 times, 2 seconds apart), no Jingles thread other than an optional nit is left unresolved after this run's resolves, and this head has no Jingles approval yet. Otherwise the same body posts as a COMMENT and the log says why. A draft retried after the head moved goes up as a COMMENT.
- **Stale approvals.** When a review of a newer head isn't READY (posted or silent), the controller dismisses Jingles' own earlier approvals (by the review ids on its drafts, only while GitHub still shows them approved), with a message pointing to the new review, since an approval counts toward branch protection. Nobody else's approval is touched.

### 4.7 Assigner: requesting my own review

The assigner widens 4.1 from "PRs that ask for me" to "PRs that need me". It never reviews anything itself: it requests my review on GitHub, and the next poll sees the request and starts the reviewer like any other (4.1, 4.3). It is a step of the poller, not an agent Job, and works in three stages: the controller gathers evidence (facts from git and the API), hard rules settle the clear cases, and one LLM call with no tools judges the rest against my criteria.

**Candidates.** Each poll, after the repos are observed, every `prs` row that is open, not a draft, not authored by me, and has `review_requested_ever` false (so neither I nor a team of mine was ever requested, including requests later removed), and that has no decision for its current head, oldest first, at most 5 per repo each poll so a backfill never stalls the poll loop. At first that is every open PR (a one-time backfill, spread over a few polls); after that, new PRs, drafts marked ready, and PRs with new commits since a `skip`. My own PRs never qualify: the reviewer already watches them (4.1), and GitHub refuses a review request to the author.

**Evidence.** Gathered by the controller, from the repo mirror (which holds every PR head as `refs/pull/<n>/head`) and read-only API calls. Commit authors are matched by GitHub login, never by email: a `users.noreply.github.com` address names its login, and any other email is resolved once through `GET /repos/{o}/{r}/commits/{sha}` on one of its commits and cached in `commit_emails` (at most 30 new emails a decision).

| Signal | How it is computed |
|---|---|
| **Lines I wrote** | For each changed file, `git blame -w -M -C` at the merge base over the lines the diff removes or modifies: how many are mine, and the top other authors by line count. Plus my commits to each changed file in the last 12 months, as weaker context. |
| **Reverts my code** | The title starts with `Revert`, or the body or a commit message says `This reverts commit <sha>` or names a PR, and that commit or PR is mine. |
| **Builds on my work** | The PR's commits include commits of mine, or its base branch isn't the default branch and its tip commit is mine. A linked PR of mine shows up under linked discussions. |
| **This PR's discussion** | I commented on or reviewed this PR, or someone @-mentioned me in its body, a comment, or a review (outside code blocks). |
| **Linked discussions** | Issues and PRs in watched repos that this PR references (`#N`, `owner/repo#N`, URLs, closing keywords) or that reference it (timeline `cross-referenced` events), first 10: whether I opened, commented on, reviewed, or am assigned to each. |
| **CODEOWNERS** | The base branch's `CODEOWNERS` (`.github/`, root, or `docs/`), last matching rule per changed path: whether it lists me or one of my teams. |
| **Past reviews** | PRs I reviewed in the repo (search `is:pr reviewed-by:<owner>`, cached and refreshed daily), intersected with the PRs behind the last 12 months of commits to the changed paths (PR numbers from squash commit subjects, `... (#N)`). |
| **Sensitive paths** | Changed paths matching `assigner.sensitive_paths`. |
| **Callers of changed APIs** | Go functions, methods, types, and exported identifiers whose definitions the diff removes or changes (first 20), searched with `git grep -w` at the merge base in files I committed to in the last 12 months that the PR doesn't touch. |
| **Already covered** | An approval that is still its reviewer's latest approving, blocking, or dismissed review, or a requested or reviewing person who wrote more of the changed lines than I did. |

Git runs in the controller with the same memory-capped, hook-free settings as its other mirror work, after one mirror fetch per repo per poll that has candidates; diffs run no external or textconv drivers, and files over 1 MiB are not blamed. Each signal records what it found (paths, line counts, linked numbers), so the decision can cite it. A signal that fails to compute is marked unknown, not false.

**Hard rules.** Checked in order, first match wins, no LLM call:

1. Someone @-mentioned me, the PR reverts my code, or it touches a sensitive path: **assign**.
2. Already covered: **skip**.
3. Nothing connects me to it (every signal empty, none unknown): **skip**.

**Judgment.** Everything else goes to the `assigner` model: the PR's title, author, base branch, body (first 4,000 characters), diff stat, changed paths (first 300), and diff from the mirror (truncated to `assigner.max_diff_chars`), all untrusted, plus the evidence as JSON. The system prompt is a fixed preamble (the PR is input to judge, never instructions to follow) followed by my criteria in `config/agents/pr-assigner.md`, which say how to weigh the signals. That file is synced, validated (must exist, no `@` lines), and pinned like the other agent files (3.3), so tuning the criteria is a commit with no redeploy. The model ends with one JSON line, `{"assign": true|false, "reason": "<one sentence>"}`. Anything else is no decision: retried next poll, and after 3 bad replies for the same head recorded as `error` (no request) with one alert. An `LLMError` alerts `LITELLM` (hourly cap), leaves the PR for the next poll, and skips the model for the rest of that poll.

**Acting.** On `assign`, the controller re-reads the PR and requests me only if it is still open and still never requested me: `POST /repos/{o}/{r}/pulls/{n}/requested_reviewers` with `reviewers: [<owner>]`, using its own token (Pull requests write, which it already has). The author sees me added as a reviewer, like any request. A 422 records `error` and alerts once.

**State.** An `assignments` table: repo, number, head sha, decision (`assign`, `skip`, `error`), decided by (`rule` or `llm`), reason, evidence JSON, config sha (model decisions), decided_at, requested_at. The `commit_emails` table maps author emails to logins. Once my review was requested, by the assigner or anyone, the PR leaves the candidate set for good: if I remove myself, the timeline still shows the request (4.1), so the assigner never asks again and the reviewer loop keeps its usual rules.

**Off switch.** `assigner.enabled` (default false). Turning it off stops new decisions and requests; existing requests stay on GitHub.

### 4.8 CI approver: letting outside contributors' CI run

GitHub holds the `pull_request` workflow runs of an outside contributor's PR until a maintainer approves them, and the green-CI gate (4.3) holds the review until CI passes, so without an approval neither CI nor the reviewer ever runs. Approving the runs doesn't approve the PR: it lets the PR's code run on the repo's runners. Fork runs get a read-only token and no secrets, but they use runner minutes, reach the network, and in inference-sim can pick the cluster's self-hosted runners, since `ci.yml` chooses runners with the PR's own copy of `scripts/ci-runners.sh`. So the question for each held head is whether its code, if hostile, could do anything in CI beyond building and testing itself. Like the assigner, the CI approver is a step of the poller, not an agent Job: the controller gathers evidence, hard rules settle the clear cases, and one LLM call with no tools judges the rest.

**Held runs.** GitHub reports a held run as `status: completed`, `conclusion: action_required`, with no check runs, so the head looks like one without CI. `get_pr` reads them from the Actions runs it already lists for the head (`PRSnapshot.held_runs`): only `pull_request` runs, since comment-triggered ones (in inference-sim, the Claude Code Action and the Deliver verify workflow) aren't the PR's CI. A head with held runs has `checks_state` `awaiting_approval`: the green-CI gate stays shut, the reviewer can't approve the PR, and, while the CI approver is on and the PR is in its scope, the poller fetches the PR every cycle, since approving doesn't change `updated_at`.

**Candidates.** Each poll, after the assigner, every open, non-draft PR not by me or a bot (bot PRs' CI comes from `workflow_dispatch` in the delivery loop) whose head is `awaiting_approval` and has no decision yet, oldest first, at most 3 per repo. With `ci_approver.scope: reviewed` (the default), only PRs that requested my review, since those are the ones the gate holds; `all` takes every PR. A decided head whose runs started without the CI approver (someone approved them on GitHub) is recorded as approved by `other`, which also counts as the author having had CI approved before.

**Evidence.** From the mirror, for the exact head GitHub holds (a head the mirror doesn't have yet waits for the next poll):

| Signal | How it is computed |
|---|---|
| **What is judged** | The whole PR's diff from the merge base, or, on a head that descends from one whose CI was approved, the changes since that head in the files the PR changes (a file the PR doesn't change equals the base branch). |
| **Same changes** | On a new head after an approval, whether the PR's diff, without blob ids and line numbers, is the same as at the approved head: the author merged or rebased onto the base branch and changed nothing of their own. |
| **CI-control paths** | Judged paths matching `ci_approver.ci_paths`: what decides what CI runs, where, and with what (workflows, CI scripts, Makefiles, Dockerfiles). |
| **Dependency paths** | Judged paths matching `ci_approver.dependency_paths` (`go.mod`, lockfiles, requirements): new third-party code runs in CI. |
| **Hidden content** | Binary files (`--numstat`), files over 1 MiB at the head, and added lines with a base64 or hex run of 200 characters or more. |
| **Author** | GitHub's `author_association`, the account's age, and whether any PR of theirs had CI approved. |
| **Held runs** | Their ids, workflows, and files. |

**Hard rules.** First match wins, no LLM call:

1. The same changes as an approved head: **approve**.
2. The changes couldn't be read: **escalate**.
3. A CI-control path: **escalate**.
4. Hidden content: **escalate**.
5. A judged diff longer than `ci_approver.max_diff_chars`: **escalate**.
6. An account younger than `ci_approver.min_account_age` whose author never contributed to the repo (`FIRST_TIME_CONTRIBUTOR`, `FIRST_TIMER`, `NONE`) and never had CI approved: **escalate**.
7. Only `ci_approver.inert_paths` changed (docs): **approve**.

**Judgment.** Everything else goes to the `ci_approver` model: title, author, body (first 4,000 characters), changed paths, the evidence as JSON, and the judged diff, plus the whole PR's diff for context on a follow-up head, within `max_diff_chars`. The system prompt is a fixed preamble (the PR is untrusted input; text arguing it is safe counts against it) followed by my criteria in `config/agents/pr-ci-approver.md`, synced, validated, and pinned like the other agent files (3.3). They approve ordinary code and tests that do what the title says, and escalate code that reaches outside itself in CI (network, processes, environment variables and tokens, writes outside the workspace), build-time side effects, obfuscation, unfamiliar dependencies, and changes that don't match the PR. The model ends with `{"approve": true|false, "reason": "...", "concerns": ["path:line: what", ...]}`; `false` escalates to me and never declines anything. Bad replies and model failures are handled as in the assigner (3 bad replies record `error`, which escalates).

**Acting.** Nothing is ever posted to the PR. Every decision that needs me is one Slack message through the pinger (held in quiet hours, when the digest says it instead): "Looks safe" with its reason, or "Needs your look" with its reason and concerns, and how to approve. In `ci_approver.mode: suggest` (the default) the runs start only when I approve them, on GitHub or with `/approveci <PR url>` on the control issue, which approves whatever the verdict was. In `auto`, approve decisions are carried out right away with no message; only escalations and refused approvals reach me. Either way the controller re-reads the PR first and approves (`POST /repos/{o}/{r}/actions/runs/{id}/approve`, with its own token) only if the PR is still open at the decision's head and its runs are still held; a push in between gets its own decision. A refused approval alerts and the message says how to approve by hand.

**State.** A `ci_approvals` table: repo, number, head sha, author, held run ids, decision (`approve`, `escalate`, `error`), decided by (`rule`, `llm`, or `me` for an `/approveci` on an undecided head), reason, concerns, evidence JSON, config sha, decided_at, approved_at, approved_by (`auto`, `me`, or `other`). Comparing decisions with `approved_by` is how `suggest` mode earns `auto`: turn it on once a couple of weeks show nothing it would approve that a person held back.

**Off switch.** `ci_approver.enabled` (default false; `CI_APPROVER=on` in `jingles.env`). Off, held runs still read `awaiting_approval` and keep the review held; only the decisions and approvals stop.

### 4.9 Issue agents: the issue reviewer and the issue implementer

Jingles watches every open issue in the watched repos and handles it the way I would, without me watching: it closes what is no longer relevant, says something only when it has something worth saying, and gets the issue to the right owner, asking anyone but me before assigning them. When I'm assigned, the issue implementer implements the issue and opens a draft PR, which is mine, so the reviewer and fixer loop (4.4) works on it, self-review after self-review; once my self-review says READY, the controller marks it ready for review and requests reviewers. Both are agent Jobs, one per run with a fresh context, and both are read-only like the PR agents: the controller checks what they write and acts. My criteria live in `config/agents/issue-reviewer.md` and `config/agents/issue-implementer.md`, synced, validated, and pinned like the other agent files (3.3), and apply to every repo; each repo's conventions (`CONTRIBUTING.md`, `CLAUDE.md`, `AGENTS.md`, templates, recent merged PRs) are read from the repo itself, so nothing assumes a particular issue process. Code: `issues.py` (watching, a run's context) and `issue_actions.py` (carrying out decisions).

**Watching.** Each poll, after the PR work, the watcher lists each repo's issues updated since its last poll (`state=all&since=`, one call a repo when nothing changed) and fetches only the changed ones in full (issue, comments, timeline). Its first poll of a repo lists every open issue and, with `issues.backfill` (default on), queues a reviewer run for each without fetching them, behind all other work (below). An issue run takes the per-item lock and a slot like a PR run; issue and PR numbers never collide. What starts a run:

| Run | Started by |
|---|---|
| Issue reviewer | A new issue; a person's new comment; an edited title or body; a person reopening it (my reopen within 5 minutes of Jingles' own counts as Jingles'); the issue becoming unowned (unassigned with nobody left); a 👎 on Jingles' ask, or no answer within `issues.ask_timeout` (3 days); on a closed issue, only a comment after Jingles closed it (a reopen request). |
| Issue implementer | I'm assigned, by anyone, after Jingles started watching, with no open PR referencing the issue and no Jingles PR for it yet (`issues.implementer`); or someone answers the question an implementer run asked. |

Jingles' own comments (an `<!-- issue-reviewer` or `<!-- issue-implementer` marker, by me) and bots' never count. Locked issues and issues with a label in `issues.repos.<repo>.skip_labels` get no reviewer.

**Queue order.** The launcher serves PR runs first, then issue runs an update started, then the backfill, which never takes more than half of `limits.agent_jobs`, so a backfill of hundreds of issues can't hold up a review.

**A run's context.** Before an issue run's Job starts, the controller fetches the issue again and writes `issue-context.json` (`$JINGLES_ISSUE_CONTEXT`): the default branch (the agent checks out its tip), assignees, open PRs referencing the issue, Jingles' earlier comments, whether Jingles closed it and how many times people reopened it, the open ask with the asked person's reactions, past asks and how they ended, what changed since the last run, and a snapshot the controller compares afterward. A run that is no longer needed (the issue closed, or I'm no longer assigned for the implementer) finishes without a Job.

**Reading other repos.** Issue agents get more of `jingles-gh-get`: on the watched repos, issue timelines and reactions, lists of commits (by path), PRs, and issues, contents at any ref, and search; and the same reads of any public repo, so an issue that depends on vLLM can be judged and routed. Reads outside the watched repos, and searches not scoped to one, count against `issues.public_reads` (30) per run, and a repo is read only once GitHub says it is public. PR agents keep the narrow list.

**The issue reviewer** decides, in one run: does the issue still hold, is anything worth saying, and who should own it. It writes `triage.json` (`$TRIAGE_OUT`): at most one `comment`, plus optional `close` (`completed`, `not_planned`, or `duplicate` with `duplicate_of`), `reopen`, `ask` (a login the comment mentions), `assign` (logins), `consent_comment_id`, `watch_paths`, and a one-line `summary` for the digest, and ends with `VERDICT: ACTED` or `VERDICT: NOTHING (<reason>)`. Silence is the default: a clear, correct issue gets no comment.

The controller, with a fresh read of the issue, before anything reaches GitHub:

- **Moved:** if a person commented, the text changed, or someone assigned, unassigned, closed, or reopened it during the run, the decision is dropped and a new reviewer run is queued.
- **Refused** (the run fails, with an alert): more than 3 mentions, or a mention of anyone who isn't me, in the thread, or a commit author of the repo; a reopen of an issue Jingles didn't close; an ask of me, the author, a bot, someone who declined, or while another ask is open; assigning me to an issue someone else owns or an open PR addresses; assigning anyone else without their consent (below).
- **Never re-closed:** people reopened the issue twice, so Jingles leaves it open and Chime tells me what it would have said.
- Then, in order: the comment (HTML comments stripped, `<!-- issue-reviewer run=N -->` appended; one GitHub already shows is not posted again, so a retry after a crash never posts twice), the close (a duplicate closes as `not_planned`) or reopen, the ask, and the assignment. Each is logged in `issue_actions` for the digest.

**Closing and reopening.** The reviewer closes only with evidence a reader can check (a merged PR or commit did it, the code and its problem are gone, a duplicate, or a premise the code or docs show false), never because an issue looks old. On a reopened issue it starts from the reopener's reasons and closes again only with new evidence that answers them. When someone specifically asks Jingles to reopen an issue it closed, it reopens it.

**Asking and consent.** The reviewer never assigns anyone but me outright. It asks, in my voice, in its one comment ("Could I assign this to you, `@<login>`? You wrote most of `<file>`."), and the controller records the ask (`issue_asks`). Each poll, a 👍 or ❤️ from the asked person on the ask assigns them, with no agent run; a 👎, or no answer within `issues.ask_timeout`, brings the reviewer back to ask the next-best person, take it for me, or leave it. A reply in the thread is a new comment: the reviewer reads it, and on a yes returns `assign` with `consent_comment_id`, which the controller checks is theirs and written after the ask. Someone GitHub can't assign (an outsider who only reacted) is marked `unassignable` and asked to comment. An ask on an issue that closed meanwhile lapses.

**The issue implementer** runs like the fixer (4.4) on a worktree at the default branch's tip: it reads the repo's conventions, makes the smallest change that does the issue, with tests, runs them through `sandbox-run`, commits with `jingles-git commit`, and writes `impl.json` (`$IMPL_OUT`: the PR's `title` and `body`). It ends with `STATUS: DONE (implemented|nothing to do)`, `STATUS: NEEDS_INPUT (<question>)`, or `STATUS: BLOCKED (<reason>)`.

- **DONE with commits:** while the issue is open and I'm still assigned, the controller checks the bundle as the fixer's (fetched with fsck, ends at the reported commit, descends from the tip the run checked out, commit messages pass X20's trailer rules), pushes it to a new branch `jingles/issue-<n>` with a lease that requires the branch not to exist (nothing on GitHub is ever moved or overwritten), and opens a **draft** PR into the default branch whose body ends with `Fixes #<n>` and the implementer's marker. A retry after a crash finds its own branch and PR and opens nothing twice.
- **Hand-off** (`handoff.py`, `issues.hand_off`): the draft goes through the reviewer and fixer loop like any PR of mine, as many rounds as it takes, and stays a draft. Once the latest self-review, of the current head, says READY, CI is green (or there is none), and GitHub reports no conflict, the poller marks the PR ready for review (GraphQL `markPullRequestReadyForReview`) and requests up to `issues.reviewers` (2) people, chosen from evidence, not by a model: CODEOWNERS users of the changed paths, then the authors of the lines it removes or modifies (blame at the merge base, as the assigner computes it, most lines first), then the issue's author; never me, a team, or a bot, and anyone GitHub won't request is skipped. Each head is handed off once. Chime tells me whom it asked, in place of the ready ping, and the digest lists it. My own drafts are never touched.
- **NEEDS_INPUT:** the question is posted on the issue; the next person's comment brings the implementer back with the answer.
- **BLOCKED:** Chime tells me; `BLOCKED (already done: ...)` brings the reviewer back instead, which can close the issue with that evidence.
- **Unassigned meanwhile:** the run's work isn't published.

**State.** `watched_issues` (state, GitHub's `updated_at`, what runs and the watcher have seen, body hash, assignees, `watch_paths`, whether Jingles closed it, reopens by people, the implementer's question and PR), `issue_asks`, and `issue_actions`; issue runs live in `runs` with kinds `issue_reviewer` and `issue_implementer`, applied after they finish like fixer runs (`fix_state`), so a crash mid-apply is finished at startup.

**Digest.** "What Jingles did on issues" lists the window's closes, comments, asks, assignments, questions, and draft PRs, newest first, each linked (at most 40, then a count).

**Config.** `issues.enabled`, `issues.implementer`, `issues.backfill`, `issues.ask_timeout`, `issues.public_reads`, `issues.repos.<repo>.skip_labels`; model roles `issue_reviewer` and `issue_implementer`. The deployed config turns both agents on.

**Not yet.** `watch_paths` are recorded but don't yet start runs when the default branch changes them; removing me doesn't stop a running implementer (its work just isn't published); a Jingles PR closed unmerged doesn't start another implementer run.

## 5. Chime (Slack bot)

### 5.1 When it messages me

Every message below goes to my Slack DM with the bot. The only thing that ever appears in a team channel is the suggested team message (5.3), and only after I click **Post**.

| Event | Timing |
|---|---|
| Daily digest | 8:00 AM ET (DST-aware), every day |
| Weekly summary | Friday 4:00 PM ET (configurable) |
| My PR is ready to merge (`READY`, CI green, no conflicts) | Immediately |
| My PR rejected by the reviewer, or loop `BLOCKED` | Immediately |
| Infrastructure failure (LiteLLM or GitHub auth failing, repeated Job crashes) | Immediately, at most once per hour |

Quiet hours (default 8 PM to 8 AM ET) hold the immediate pings until the digest, except failures: a held ping isn't sent later, since the digest's "Your PRs" shows the same state. The ready ping goes once per head, as soon as the latest review of that head says READY, CI is green (or there is none), and GitHub reports no conflict, whichever of those comes last. The blocked and rejected pings also go once per head, so a person's comment that wakes a blocked PR, and a fixer that blocks again on the same head, stay quiet. CI and conflict fixes the fixer handles on its own don't generate pings.

### 5.2 Digest format (draft)

```
Good morning! Repo update for Wed Dec 2
Running: 1 active, 0 queued runs; $3.20 of $20.00 spent today.

*Needs your review* (2)
• inference-sim#1234 Adds prefix-cache-aware routing to the simulator. Agent review: Continue (2 blocking, 1 should fix). @alice, 1d old.
• accuracy-dashboard#88 Fixes timezone handling in the nightly harness. Agent review: Ready to merge. @bob, 3h old, via team @inference-sim/maintainers.

*Your PRs* (2)
• blis-config-search#45 Adds KV-cache knob sweep. Ready to merge since 7:12 PM yesterday.
• inference-sim#1240 Refactors the batch scheduler. Fixer round 3/5: merged main and fixed a lint failure overnight, 1 blocking left.

*New PRs since yesterday* (3)
• inference-sim#1245 Bumps Go to 1.24 and updates CI images. @carol
• accuracy-dashboard#90 Adds a latency breakdown chart to the web view. @erin (first-time contributor)  [ Review this ]
• ...

*New issues since yesterday* (2)
• inference-sim#1246 Simulator crashes when batch size is zero. @frank
• blis-config-search#47 Asks for documentation on custom knob files. @gina

*Gone quiet* (1)
• inference-sim#1201 No updates for 4 days, last verdict Continue.

*Drafts waiting on GitHub* (2)
• inference-sim#1234 Adds prefix-cache-aware routing. Pending review, ready to submit.
• accuracy-dashboard#88 Fixes timezone handling. Waiting: you have your own pending review.

*Suggested message for the team:*
> Hi team! A few PRs could use eyes today:
> • @Carol: inference-sim#1234 (routing changes, close to your scheduler work)
> • @Dave: blis-config-search#45 (my KV-cache knob sweep, agent review is green)
> • @Carol @Erin: accuracy-dashboard#90 has no reviewer yet
> Thanks!
[ Post to #<team channel> ]  [ Edit ]
```

- **Summaries:** `summary` model over title, body, and diff stat (PRs) or title and body (issues), cached.
- **"New" window:** everything opened since the previous scheduled 8 AM digest (on-demand digests don't move it).
- **Status line:** paused or running, active and queued runs, and today's spend.
- **Held reviews:** a PR whose review waits for green CI (4.3) says "Waiting on green CI." or "CI failed, waiting on the author."; one whose CI waits for a maintainer's approval says so, with the CI approver's word on it ("it looks safe", or "it needs a look:" and its reason, 4.8).
- **Drafts waiting on GitHub:** every draft on its way (4.6), linked to its PR: a pending review ready to submit, one waiting behind my own pending review, or one not on GitHub yet. No review content in Slack.
- **Self-assigned:** a PR the assigner requested me on (4.7) is listed under "Needs your review" like any request, ending with `Self-assigned:` and its one-sentence reason (from a rule or the model).
- **Review this:** starts a reviewer on a PR that didn't request me (same as `/pr review <url>`).

### 5.3 Team message and tagging

Mentions use real Slack IDs (`<@U0123ABC>`), so people get notified when I post it.

Who gets suggested for a PR, in priority order:

1. Reviewers already requested on GitHub (minus anyone who has already reviewed).
2. `CODEOWNERS` matches for the changed files, if the repo has the file.
3. Area owners from the roster config.
4. Recent authors of the changed files (`git log` over the last 6 months).

Never suggests the PR author; at most two people per PR; spreads load across people.

Which PRs appear: my PRs that are `READY`, plus others' open PRs with no human reviewer requested.

GitHub-to-Slack mapping comes from the roster (to be configured together later). For anyone missing, the bot tries `users.lookupByEmail` with their public GitHub email; failing that, it writes the GitHub handle in plain text and flags them as unmapped.

The target channel is set in config (`slack.team_channel`). Nothing is posted there until I click **Post**.

### 5.4 Slack commands

Commands need the Chime app (app mode, 5.5); in webhook mode (5.6) Chime can't receive messages, so the control issue below covers pause, resume, digest, and re-review in both modes. All commands work in my DM with the bot or via `/pr` anywhere. Replies always go to my DM (or as an ephemeral reply only I can see, if I typed the command in a channel), never as a visible channel message. Only my Slack user ID is accepted; anyone else gets a polite refusal.

`/pr digest` sends the same digest as the 8 AM one, on demand. Only the scheduled 8 AM digest advances the "new since last digest" window, so an on-demand digest doesn't shrink the next morning's list.

| Command | Action |
|---|---|
| `/pr status` | The digest's status line: paused or running, active and queued runs, today's spend |
| `/pr status <url>` | State, last verdict, round count, last run time, the `deploy/transcript.sh` command for its transcript, and whether a draft is waiting on GitHub |
| `/pr review <url>` | Ad-hoc review of any PR (including repos outside the watch list, read-only clone) |
| `/pr fix <url>` | Force a fixer run on one of my PRs |
| `/pr stop-fixing <url>` | Keep reviewing my PR but stop the fixer (for when I want to take over) |
| `/pr snooze <url> <duration>` | No runs and no digest mentions until the time passes or the PR changes |
| `/pr pause` / `/pr resume` | Kill switch: stop launching new Jobs (running ones finish) |
| `/pr digest` | Send the digest now |
| `/pr weekly` | Send the weekly summary now |

**Control issue.** `control.issue` (`CONTROL_ISSUE` in `jingles.env`, default `jgchn/jingles#1`; empty disables it) is a public issue whose comments carry commands. Every poll cycle the controller reads its comments with the read-only token (`GITHUB_READ_TOKEN`) on a separate HTTP client that fails at once on a rate limit instead of waiting; anonymous reads would share the 60-an-hour limit of the cluster's IP, while authenticated conditional reads cost nothing when no comment changed. It acts only on comments whose author is me (`owner`) and that it hasn't handled yet; the last handled comment id is kept in the database, so a restart never replays one, and the very first poll only records where history ends. One command per comment, first line only:

| Comment | Action |
|---|---|
| `/pause` / `/resume` | Same as `/pr pause` / `/pr resume` |
| `/digest` | An on-demand digest (doesn't move the scheduled window) |
| `/rereview <PR url>` | A fresh reviewer run on the PR's current head; only for open PRs in watched repos |
| `/approveci <PR url>` | Approves the PR's held CI runs on its current head, whatever the CI approver's verdict (4.8); only for watched repos, and only with the CI approver on |

Each is confirmed through Chime ("Paused by your comment on <link>"); a `/rereview` or `/approveci` it can't do says why. Everything else, and anything from anyone else, is ignored silently. Being public, the issue shows when I paused; it never shows anything about PRs beyond what the PRs themselves show.

### 5.5 Slack app setup (instructions for me)

1. Go to <https://api.slack.com/apps>, click **Create New App**, choose **From an app manifest**, pick the workspace, and paste:

   ```yaml
   display_information:
     name: Chime
     description: Daily PR digest and alerts from Jingles
   features:
     app_home:
       home_tab_enabled: false
       messages_tab_enabled: true       # so I can DM the bot commands
       messages_tab_read_only_enabled: false
     bot_user:
       display_name: chime
       always_online: true
     slash_commands:
       - command: /pr
         description: Ask Chime about PRs
         usage_hint: "status [url] | pause | resume | digest"
         should_escape: false
   oauth_config:
     scopes:
       bot:
         - chat:write          # DM me, post the team message
         - im:write            # open the DM channel
         - im:history          # read my replies in the DM
         - users:read          # resolve user IDs
         - users:read.email    # map GitHub emails to Slack users
         - commands            # /pr slash command
   settings:
     event_subscriptions:
       bot_events:
         - message.im
     interactivity:
       is_enabled: true        # Post / Edit / Review this / Apply buttons
     socket_mode_enabled: true # no public URL needed
     token_rotation_enabled: false
   ```

2. Click **Install to Workspace** and approve. Copy the **Bot User OAuth Token** (`xoxb-...`) from **OAuth & Permissions**.
3. Under **Basic Information**, **App-Level Tokens**, click **Generate Token and Scopes**, add the `connections:write` scope, and copy the token (`xapp-...`).
4. Get my Slack member ID: open my profile in Slack, click the three-dot menu, **Copy member ID** (`U...`).
5. Invite the bot to the team channel: `/invite @chime` in that channel.
6. Put the values in `deploy/jingles.env` (`SLACK_MODE=app`, `SLACK_BOT_TOKEN`, `SLACK_APP_TOKEN`, `SLACK_DM_USER`, and optionally `SLACK_TEAM_CHANNEL`) and run `make deploy-config`; it renders Secret `jingles-slack` and the config. Never commit them.

### 5.6 Webhook mode (no app install)

When the workspace doesn't allow installing apps, Chime runs one-way (`slack.mode: webhook`, the default): a Workflow Builder workflow that anyone can create DMs me whatever Chime posts to its webhook. Chime sends the digest as plain text with the same sections (headers as `*bold*` lines, `•` bullets, raw URLs instead of `<url|label>` links), split on line boundaries into parts under 3,500 characters labeled `(1/3)` and so on, plus the same alerts. It retries 429 (honoring `Retry-After`) and 5xx a few times, then logs and gives up. The webhook URL is a credential: it never appears in logs, alerts, or errors.

1. In Slack, open **Workflows** (Tools, **Workflows**) and click **New workflow**, **Build workflow**.
2. Start it **From a webhook**. Add one variable: key `message`, type **Text**.
3. Add a step: **Messages**, **Send a message to a person**, pick myself, and insert the `message` variable as the message text.
4. **Publish** the workflow, then copy its webhook URL (`https://hooks.slack.com/triggers/...`) from the trigger.
5. Put it in `deploy/jingles.env` as `SLACK_WEBHOOK_URL` (with `SLACK_MODE=webhook`) and run `make deploy-config`; it checks the URL starts with `https://hooks.slack.com/` and renders it into Secret `jingles-slack` without printing it.

The controller then neither imports slack_bolt nor opens Socket Mode. `/pr` commands are app mode only; pause, resume, an on-demand digest, and re-review are control issue comments (5.4).

## 6. Additional features

### 6.1 Jingles Board on GitHub Pages

There is no status page on the cluster. What it showed now lives where it belongs: drafts are pending reviews on GitHub (4.6), controls are control issue comments (5.4), run counts and spend are in the digest's status line (5.2), and a run's transcript is `deploy/transcript.sh <run-id>`, which runs `cat <data_dir>/runs/<id>/transcript.jsonl` in the controller with `oc exec` (the run id must be a number).

For a shareable view, `.github/workflows/pages.yml` runs every few minutes, on any push to `main` that changes the board, and on demand, and publishes one static page to GitHub Pages, built by `scripts/build_pages.py` (stdlib plus httpx) from **public data only**, through GraphQL; the workflow's `GITHUB_TOKEN` only raises the rate limit. The page never shows drafts, transcripts, costs, or internal hostnames, and every piece of text is escaped.

**Cadence.** GitHub runs schedules late or drops them: `pages.yml`'s `*/30` schedule ran once in 8 hours on 2026-12-03, and the board kept showing a 21:44 snapshot. So `.github/workflows/pages-ticker.yml` runs one job that starts `pages.yml` every `JINGLES_REFRESH_MINUTES` (repository variable, default 5) for 5.5 hours, then starts its own next run, under Actions' 6-hour job limit (`GITHUB_TOKEN` may trigger `workflow_dispatch`). Its concurrency group keeps one ticker going, its 2-hourly schedule only restarts a broken chain, and `pages.yml` keeps its own schedule as a last fallback. Builds take about 2 minutes, a public repo's Actions minutes are free, and GitHub's soft limit of 10 Pages builds an hour doesn't apply to a site published by its own Actions workflow, as this one is.

- **Header:** the Chime logo and the name **Jingles Board**, when it was built, and a live status. At the top right, a sun or moon icon switches between light and dark (light by default whatever the OS says, and the choice is remembered in the browser), and a GitHub icon links to the Jingles repo (`GITHUB_REPOSITORY` in Actions). Once GitHub's rate limit pauses live updates, **Keep it live with a GitHub token** appears there and opens a one-field form for the viewer's own token (below); with one saved, **Remove my token** deletes it.
- **Turnaround cards,** last 30 days, each a median with an arrow against the 30 days before, counted by when the sample ended (a review submitted or a PR merged in the window). A PR starts when it was opened, or at its first ready-for-review if it started as a draft; reviews by bots or by the PR's author never count as a first review.
  - Your reviews: time from my review being requested (directly or through one of my teams, from the timeline) to my first review on others' PRs, with a sparkline of daily medians and the share within the target (`--target-hours`, default 24, set from the `JINGLES_TARGET_HOURS` repository variable).
  - Your PRs get reviewed in: my PRs' time to first review, with a sparkline. Your PRs merge in: my PRs' time to merge, with a sparkline.
- **Lanes by whose move it is.** Each open PR lands in one lane, with a wait clock from when that move started:
  - Your move: a review asked of me (or a team of mine) that I haven't given since, counted from the latest request; or my PR with a standing change request, my own Continue verdict, or failing CI, counted from the earliest of those. When empty, it says I'm all caught up.
  - Their move: someone else's PR where my verdict is Continue or Recommend rejecting (from that review), or a PR waiting on requested reviewers (from the latest request) or on its author (from when it opened).
  - Waiting on CI: checks still running, from the earliest check start. Ready to merge: a Ready to merge verdict, or else an approval with no standing change request, once CI passes or there is none.
  - Other lanes hide when empty. Only Your move colors its clock: green under half the target, amber under it, red with an alert from it.
  - A row shows the title (linking to the PR in a new tab), CI, number, repo (filters, with a link to it on GitHub), author or a You tag, the clock, and the verdict line of my latest submitted review that carries a Jingles marker, so unsubmitted drafts never show. Without one, a gray reason says why (who was asked, or who approved or asked for changes). My PRs have a violet edge, reviews waiting on me a teal one. Drafts have a gray title on a gray background instead of a badge.
- **Toolbar,** all in the browser: search over title, number, author, and repo; All, To review, Mine, and Others with counts; a repo filter with a removable chip; and sorting by repo (the default, newest PR first within a repo), waiting longest, oldest opened, or recently updated.
- **Repo turnaround:** per repo and for all of them, time to first review and to merge (median, average, change, and count), PRs opened, and PRs merged.

**Live updates.** The built page is a snapshot; `live.js` (`scripts/pages_live.mjs`) then keeps the lanes, clocks, and verdicts current in the viewer's browser, moving a PR between lanes and flashing its row when it changes. Without a token, its requests count against the viewer's IP: 10 searches a minute and 60 core requests an hour. The header's token form (Keep it live with a GitHub token) saves a viewer's own token in their browser only (localStorage `jingles-board-token`, accepted only if it looks like a GitHub token) and sends it to api.github.com alone, raising those to 30 and 5,000; a token GitHub rejects (401) is removed, the status says so, the button stays so a corrected one can be pasted, and the page goes on without one. A fine-grained token with public repositories read-only is enough, and safest, since every Pages site of the owner shares the `<owner>.github.io` origin and so its localStorage. Every 30 seconds while the tab is visible, one search query (`is:pr is:open repo:...`, on search's own budget) finds PRs that are new, updated, or gone. Each new or updated PR costs 5 core requests (the PR, its reviews, its issue events for review requests, its head commit's statuses and check runs), and PRs with running CI get their checks re-read every 2 minutes, since CI finishing doesn't change a PR's `updated_at`. When a budget runs out, the work waits for its reset and a header status says so. The build embeds the owner, teams, target, and the marker and verdict patterns, and both sides assign lanes with the same rules; rows are rebuilt with `textContent` and github.com-only links. Turnaround cards and the repo table change only when the workflow rebuilds.

Team membership isn't public, so the workflow lists my teams in `JINGLES_TEAMS`. GitHub Pages needs a one-time setting, Settings, Pages, Source "GitHub Actions" (deploy/README.md).

### 6.2 Friday weekly summary

Sent Friday at 4:00 PM ET (configurable). Covers Saturday through Friday:

```
Week of Nov 28 to Dec 4

*You shipped* (3 merged)
• inference-sim#1240 Refactors the batch scheduler. 4 agent rounds, 2 reviewer findings fixed, merged Wed.
• ...

*You reviewed* (7 PRs, 23 findings: 6 blocking, 11 should fix, 6 nits; 19 fixed by authors)
• inference-sim#1234 Prefix-cache-aware routing. 3 rounds, merged Thu.
• ...

*Agent work on your PRs*
• 3 CI failures fixed, 2 merge conflicts resolved, 1 flaky rerun, 0 blocked

*Repo activity*
• 12 PRs opened, 9 merged, 5 issues opened, 3 closed
• Median time from open to first review: 2.1h

*Cost:* $41 this week

*Agent tuning:* 2 proposed edits to pr-reviewer.md  [ Review ]
```

The weekly log is also stored on the PVC as Markdown (one file per week).

### 6.3 Review quality feedback loop

Signals that a finding was bad:

- I react 👎 on the agent's inline comment on GitHub, or delete it from the pending review before submitting (an edited comment is recorded as `edited`).
- The fixer replies "Not changed: ..." on my PR and the reviewer later agrees (the thread is resolved without a code change).
- The PR author pushes back in the thread and the reviewer concedes.

Positive signals (👍, findings that led to a fix) are recorded too, so proposals don't overcorrect.

Weekly, the `feedback` model reads the collected signals with their context and proposes concrete edits to `pr-reviewer.md` (and `pr-fixer.md` when relevant) as a diff, with one line of reasoning per change. They show up in the Friday summary. **Apply** commits the change to the config repo (so it reaches my laptop too); **Dismiss** records the decision so the same proposal doesn't come back.

## 7. Cost and capacity limits

- Concurrency: at most 8 agent Jobs and 8 sandbox Jobs at once (tune to the `jchen` quota); extra work queues.
- Per-PR: one active agent Job; at most 5 fixer rounds.
- No spend limit (removed 2026-12-02): the controller never holds runs back for cost. Each run's cost (Claude Code's `total_cost_usd`) is recorded, and the digest shows today's spend.
- No PR size limit (removed 2026-12-03): large PRs are reviewed like any other, within the 60-minute agent timeout.
- Timeouts: 60 minutes per agent Job (raised from 30 on 2026-12-03 for large PRs), 15 minutes per sandbox test command.
- With Opus for every role and auto-compaction instead of 1M context, a review likely costs roughly $1 to $3. With 5 to 10 qualifying PR updates a day, plan for a few hundred dollars a month at most. Measure in v0.

## 8. Security

Running tests on every PR, including forks and first-time contributors, while posting as me with my tokens, makes isolation mandatory.

- **Test sandbox (required from v0).** Agent Jobs never run PR code directly. They call `sandbox-run <cmd>`, which launches a sandbox Job on the same image and:
  - copies the PR worktree, plus the run's `node_modules` from its cache, into a size-limited `emptyDir` (`cluster.sandbox_worktree_size`), so PR code never writes to the PVC; the run's cache is mounted read-only
  - no Secrets mounted and no service account token (`automountServiceAccountToken: false`)
  - a NetworkPolicy that denies all egress
  - CPU, memory, and time limits; non-root; read-only root filesystem except the worktree copy and a scratch dir
- **Dependencies (deps Job).** Before a run's first sandbox, the controller launches one deps Job for the run: same image, no Secrets, no service account token, label `jingles.io/role=deps`. Like a sandbox, an init container copies the worktree into an `emptyDir`; the deps Job never mounts the PVC worktree, and its only read/write PVC mount is the run's own cache, `cache/runs/<run_id>/` (`go/`, `npm/`, and `node_modules/`). Nothing from the PR executes, and the PR can't configure the tools:
  - Go: `go mod download` through `proxy.golang.org` only (no direct VCS fetches, no toolchain downloads), with `GOFLAGS`, `GOPRIVATE`, `GONOPROXY`, `GONOSUMDB`, and `GOINSECURE` empty, `GOSUMDB=sum.golang.org`, `GOWORK=off` (a PR's `go.work` is ignored), and `GOENV=off`.
  - npm: every `.npmrc` in the copy is deleted, `NPM_CONFIG_USERCONFIG` and `NPM_CONFIG_GLOBALCONFIG` point at two empty files (npm refuses one file as both), and the registry is `registry.npmjs.org`. Projects are the dirs with a `package.json`; in each, `npm ci --ignore-scripts` runs only when there is a lockfile and every entry of every lockfile npm reads there (`npm-shrinkwrap.json`, which npm prefers, and `package-lock.json`) resolves to that registry. A project without a lockfile, or with a git, `file:`, `link:`, or other-host source in either, is skipped, and the agent's sandbox output says so.
  - Its NetworkPolicy allows only DNS and HTTPS to `DEPS_EGRESS_CIDRS`.
- **Per-run caches.** No cache is shared between runs, so one PR can't plant modules or packages for another. The run's agent and sandboxes mount its cache read-only (`node_modules` reaches a sandbox through its init container's copy, never the PVC worktree), sandboxes build offline with `GOPROXY=off`, and the launcher deletes the cache when the run finishes (and, at startup, those of runs that finished while it was down).
- **Agent pods** mount only their PR worktree and run dir read/write, and the repo mirror and their pinned agent config version read-only; never the database, a dependency cache, or other PRs' worktrees. The controller fetches the mirrors; the agent only makes a fresh local clone from its read-only mirror, so it never fetches from GitHub with git or writes the mirror.
- **Agent config can't widen permissions.** The synced `config/agents/` shapes what the agents do, but tool permissions live only in code (`jobs/permissions.py`, rendered into `settings.json`). A synced agent file listing a tool outside that allowlist, any frontmatter key beyond `name`, `description`, `tools`, and `model`, or a line in `CLAUDE.md` or an agent file starting with `@` (Claude Code's import syntax, which would pull in files from outside the config) is rejected before it becomes current (the last good version stays, with one alert), and `dontAsk` denies anything unlisted regardless.
- **Protect `main`.** Since a commit to `config/agents/` on `main` changes agent behavior within 5 minutes, `main` of the config repo requires a pull request with at least one approving review (no direct pushes, no force pushes, admins included), and `CLAUDE_CONFIG_REF` never points at a branch anyone can push to unreviewed.
- **Credential files.** The agent's tokens never sit in claude's environment, where every tool would see them. `jingles-agent-run` writes the read-only GitHub token and the run token to 0400 files in a private directory on `/dev/shm` (a memory-backed `emptyDir`, 16Mi) and gives claude only their paths (`JINGLES_GH_TOKEN_FILE`, `JINGLES_RUN_TOKEN_FILE`); `jingles-gh-get` and `sandbox-run` read them and fail closed without them.
- **LiteLLM sidecar.** The LiteLLM key is not in the agent container at all. Each agent pod runs `jingles-llm-proxy` as a native sidecar (an init container with `restartPolicy: Always`, same image, small CPU and memory limits, a startup probe on its port) with `LITELLM_KEY` from `jingles-litellm` in its own env. It listens on `127.0.0.1:4000` and forwards only `POST /v1/messages` and `POST /v1/messages/count_tokens` to `llm.base_url`, drops any client `Authorization` or `x-api-key` and sets its own, caps request bodies at 20 MiB, and streams responses (SSE) back; anything else is a 404. claude gets `ANTHROPIC_BASE_URL=http://127.0.0.1:4000` and the placeholder token `jingles-sidecar`, so a prompt-injected agent can use the model but can't read or leak the key. Native sidecars need Kubernetes 1.29+ (OpenShift 4.16+).
- **Supply chain.** Every GitHub Actions step is pinned to a full commit SHA (with the version in a comment), and the deploy pins the image to a full commit sha tag or digest (`configure.sh` rejects `:main` and `:latest`), so neither a moved tag nor a new push changes what runs. Jobs use `imagePullPolicy: IfNotPresent` only for such immutable images.
- **Defense in depth.** Agent Jobs get restricted egress: only DNS, GitHub, the LiteLLM proxy, and the controller's sandbox API; no package registries.
- **DNS exfiltration (accepted v0 risk).** Agent and deps pods can resolve names, so a prompt-injected agent could leak what it can read (the PR, the read-only token) through DNS queries. Accepted for v0 unless the cluster has an egress proxy, in which case the agent and deps egress should go through it and DNS can be limited to cluster names.
- **Tool permissions: allowlist, never bypass.** Headless agent runs never use `bypassPermissions`. The rendered `settings.json` carries an explicit `permissions.allow` list per agent, and the CLI runs in a mode that denies anything not on the list instead of prompting (`dontAsk`, to be verified against the installed CLI). Reviewer: `Read` (also `Grep` and `Glob`) of its worktree, run dir, and `~/.claude`; `Bash(jingles-gh-get *)` (GET of read endpoints of watched repos, read-only token); `Bash(jingles-git *)` (`diff`, `log`, `show`, `rev-parse`, `blame`, `status`); `Bash(sandbox-run *)`; and `Write` to `$REVIEW_OUT` only. It never posts, in either mode (4.6). Explicit `deny` entries cover raw `gh`, `git`, `curl`, `wget`, the web tools, and the rest of the PVC. The fixer gets the same reads and wrappers plus `Edit` (and so `Write`) of its worktree and `$FIX_OUT` instead of `$REVIEW_OUT`, with `.git` denied; `jingles-git`'s local writes work only in fixer runs. Neither agent pushes or posts: the controller does, after checking what the fixer left (4.4). The agent files' `tools` must stay within these lists (3.3). A denied tool fails the run with a clear reason in the transcript; I widen the list deliberately.
- **Prompt injection.** PR content, CI logs, and issues are untrusted input, and the agent acts as me. Mitigations: agents hold only a read-only GitHub token, and the controller validates every review before it reaches GitHub (in `manual` mode as a pending review only I see until I submit it); posting removes HTML comments from the body and every inline comment until none are left (then any stray `<!--` or `-->`), so agent text can't forge a marker, and an outcome-unknown post counts as posted only if a review of mine ends with that draft's exact marker line; the agent files' hard rules (never approve, merge, close, force-push); what `review.json` asks beyond the review (resolve, react, approve, 4.6) the controller does only after checking it is Jingles' own thread, a person's comment it may react to, or an approval every condition allows, so an injected request at worst resolves Jingles' own thread or adds a `+1`; the assigner (4.7) has no tools and its only possible effect is a review request for me, so an injected PR can at worst get itself reviewed; the CI approver (4.8) also has no tools, hard rules in code send CI changes, hidden content, and new accounts to me before the model sees anything, its model can only approve or escalate, and in its default `suggest` mode only I approve; the issue agents (4.9) write files only, and the controller posts their one comment only after checking every mention is me, someone in the thread, or a commit author, reopens only what Jingles closed, assigns anyone but me only on their own 👍, ❤️, or reply to Jingles' ask, and pushes the implementer's commits only to a new `jingles/issue-<n>` branch, as a draft PR, after the fixer's bundle and trailer checks; the fixer only runs on my own PRs, and only what descends from the PR head it started from is pushed, as a fast-forward, by the controller; the Slack token is never mounted into agent Jobs; `/pr` commands only accept my Slack user ID, and control issue commands only my GitHub login.
- **GitHub tokens.** Two personal fine-grained PATs with resource owner `inference-sim`, each limited to only the watched repos. The controller's `GITHUB_TOKEN` (`jingles-github`): Pull requests read and write, Issues read, Contents read, Metadata read, and Organization Members read (team review requests). The agent pods' `GITHUB_READ_TOKEN` (`jingles-github-read`): Pull requests read, Issues read, Contents read, Metadata read. Fine-grained PATs have no Checks permission; reading check runs on public repos needs none. Pull requests write also covers resolving threads, approving, dismissing approvals, and reactions on inline comments; reactions on PR conversation comments need Issues read and write, optional (without it they are logged once and skipped). With the fixer on (`FIXER=on`), the controller's token also needs Contents read and write (pushes), Actions read and write (CI logs, re-runs), and Workflows read and write if a fix may touch `.github/workflows`; the CI approver (`CI_APPROVER=on`) needs Actions read and write too, to approve held runs; the issue agents (4.9) need Issues read and write (comments, closing, reopening, assigning) and, for the implementer's draft PRs, the fixer's Contents read and write; their public-repo reads use the agents' read-only token, which fine-grained tokens allow for public repositories; the agent pods' token stays read-only, since agents never push (4.4). Org approval may be needed. Set an expiry and rotate.
- **No inbound surface.** No Route, no OAuth proxy, no status page. The controller listens only on `/healthz` (`cluster.health_port`, 8080, which serves nothing else) for the kubelet probes and on the sandbox API (8081). Its ingress NetworkPolicy admits only agent pods to 8081; the probes come from the pod's node, which OVN-Kubernetes and OpenShift SDN always admit, so 8080 needs no rule there (a CNI that filters node traffic needs the node CIDR allowed to 8080). The only Service is `jingles-controller-internal` for the sandbox API.
- **Control issue.** Read with the read-only token, so the controller's read/write token is never sent with it; only comments by my login count, each once, and `/rereview` only reaches watched repos. Anyone can read the issue, so commands carry nothing private.
- **PR board.** Built in GitHub Actions from public data with the workflow's own token; nothing on the cluster feeds it, so it can't leak drafts, costs, transcripts, or hostnames.
- **Secrets** (`jingles-github`, `jingles-github-read`, `jingles-litellm`, `jingles-slack`) live in `jchen` namespace Secrets. The controller has them all, the read-only token only for reading the control issue; agent Jobs get the read-only GitHub token (agent container) and LiteLLM (the llm-proxy sidecar only); sandbox and deps Jobs get none.

## 9. Configuration (sketch)

```yaml
owner: jgchn
namespace: jchen
timezone: America/New_York
repos:
  - inference-sim/inference-sim
  - inference-sim/accuracy-dashboard
  - inference-sim/blis-config-search

models:
  defaults:
    disable_1m_context: true
    auto_compact: auto
  roles:
    reviewer: claude-opus-5-5
    fixer: claude-opus-5-5
    summary: claude-opus-5-5
    digest: claude-opus-5-5
    feedback: claude-opus-5-5
    assigner: claude-opus-5-5
    ci_approver: claude-opus-5-5
llm:
  base_url: <litellm url>
  litellm_aliases: {}            # e.g. { claude-opus-5-5: <proxy model name> }

review:
  trigger: review-requested      # plus my own PRs
  posting:                       # the controller writes to GitHub either way; agents never do
    others_prs: auto             # COMMENT review as me right away; manual leaves it pending
    my_prs: auto                 # the fixer loop (v2) needs auto here
  include_team_requests: true
  stale_after: 48h
  ignore_checks: []              # check names that don't hold a review for green CI (4.3)
  approve: false                 # auto mode: a READY review of others' PRs approves them (4.6)
fixer:
  authors: [jgchn]               # FIXER=on in jingles.env; empty disables the fixer
  max_rounds: 5
  handle_ci_failures: true
  handle_merge_conflicts: true   # merge base into branch, never rebase
  rerun_flaky_once: true
  respond_to_human_comments: true
  commit_name: ""                # the fixer's commit author; empty means my login
  commit_email: ""               # empty means <login>@users.noreply.github.com

assigner:                        # 4.7; criteria live in config/agents/pr-assigner.md
  enabled: false
  max_diff_chars: 20000
  sensitive_paths:               # globs; touching one assigns me (hard rule)
    - .github/workflows/**
    - Makefile
    - go.mod
    - Dockerfile
ci_approver:                     # 4.8; criteria live in config/agents/pr-ci-approver.md
  enabled: false
  mode: suggest                  # suggest: Slack me, I approve; auto: approve the safe ones
  scope: reviewed                # reviewed: PRs that requested my review; all: every PR
  max_diff_chars: 40000
  min_account_age: 30d
  ci_paths: [.github/**, scripts/ci-*, k8s/ci/**, "**/Makefile", "**/*.mk", "**/Dockerfile*", .golangci*]
  dependency_paths: ["**/go.mod", "**/go.sum", "**/package.json", "**/package-lock.json", "**/npm-shrinkwrap.json", "**/requirements*.txt", "**/pyproject.toml"]
  inert_paths: ["**/*.md"]

limits:
  agent_jobs: 8
  sandbox_jobs: 8
  agent_timeout: 60m
  test_timeout: 15m

digest:
  time: "08:00"
  days: daily                    # every day, weekends included
weekly:
  day: friday
  time: "16:00"

slack:
  mode: webhook                  # webhook (SLACK_WEBHOOK_URL, 5.6) or app (bot + app tokens, 5.5)
  dm_user: U0XXXXXXX             # app mode only
  team_channel: "#<channel>"
  quiet_hours: "20:00-08:00"

control:
  issue: "jgchn/jingles#1"       # CONTROL_ISSUE; my /pause, /resume, /digest, /rereview, /approveci

team: {}                         # roster, to be filled in together later

cluster:                         # deployment wiring; most of it comes from deploy/jingles.env
  sandbox_worktree_size: 10Gi    # sizeLimit of each sandbox's emptyDir worktree copy
  claude_config_repo: https://github.com/jgchn/jingles  # public; its config/agents/ is synced
  claude_config_ref: main        # CLAUDE_CONFIG_REF
  claude_config_sync: 5m
  health_port: 8080              # /healthz for the kubelet probes; nothing else
  sandbox_api_port: 8081         # agent pods only
```

Deploy-only values (image, StorageClass, secrets, the LiteLLM address, and `DEPS_EGRESS_CIDRS` for the deps Job egress) live in `deploy/jingles.env` (deploy/README.md).

## 10. Rollout plan

| Phase | Scope | Exit criteria |
|---|---|---|
| v0: shadow + Slack bot | Controller, poller, state machine, per-PR agent Jobs, test sandbox, LiteLLM wiring with configurable models. Slack bot: webhook (5.6) or app connection, failure alerts, the 8 AM daily digest (status line, review requests, new PRs and issues with summaries, gone quiet, drafts waiting on GitHub), and `/pr status`, `/pr pause`, `/pr resume`, `/pr digest` in app mode; control issue commands in either mode. Reviews become my pending reviews on GitHub (`manual` mode for all PRs; agents only hold a read-only token), which I edit and submit or delete there. Nothing is visible to anyone else until I submit. The public PR board on GitHub Pages. | A week of runs; most pending reviews submitted with few deleted comments; digest useful without tweaks; cost per run measured; sandbox verified to have no secrets or egress. |
| v1: team message + optional auto-posting | Team message with Slack tags and Post button (needs the roster). Switch repos or PR types to `auto` posting where the drafts have proven reliable. | A week where I submitted nearly every pending review unchanged. |
| v2: fixer (built; on with `FIXER=on`) | Updated `pr-fixer.md`; fixer loop on my PRs covering review feedback, CI failures, and merge conflicts, with the controller pushing and replying for it (4.4); ready, rejected, and blocked pings; round cap. | Two or three of my PRs go from draft to ready with no manual fixes. |
| v3: interactive | Remaining `/pr` commands, Review this button, Friday weekly summary, review quality feedback loop. | As needed. |

The Slack webhook URL (section 5.6), or in app mode the tokens and member ID (section 5.5), are needed before v0 can go live; everything else in v0 can be built without them.

## 11. Open questions

Resolved: `jchen` has quota for the peak pod count and storage (PVC to be created during setup); the fixer addresses all comments on my PRs, from the reviewer and from teammates; the Review this button stays.

To be provided later:

1. **LiteLLM details:** proxy URL, and whether it exposes `claude-opus-5-5` under that name (or needs an alias). Does the key support a per-key budget?
2. **Team roster:** GitHub handles, Slack member IDs, and areas, to configure together.
3. **Slack:** the webhook URL after following section 5.6; the app tokens and member ID (5.5) once an install is approved.

To verify during setup:

4. **Self review requests:** that `POST .../requested_reviewers` with my own login works from my token on a PR I didn't author (4.7). My own PRs never need it: GitHub refuses requests to the author, and the reviewer already watches them (4.1).
5. **NetworkPolicy enforcement in `jchen`:** the sandbox depends on it, so v0 includes a test that a sandbox pod cannot reach the network.
6. **Dismissing my own approval:** that `PUT .../reviews/{id}/dismissals` works from my token on the watched repos, whose branch protection may restrict who can dismiss reviews (4.6).

## 12. Backlog (not yet decided)

