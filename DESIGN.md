# Jingles: always-on PR assistant on the cluster

Owner: jgchn

This is what Jingles does and why: the agents, the rules they follow, and how they stay safe while posting as me. Deploying it is [deploy/README.md](deploy/README.md); the packages and the agents' contract are [CONTRACT.md](CONTRACT.md).

**Names:** *Jingles* is the system: the Go controller in [`engine/`](engine/), its agents in [`config/agents/`](config/agents/), repo `jingles`, cluster resources prefixed `jingles-`. *Chime* is the name for its Slack side, which today is the alert sink's pings (section 5); the full Slack bot is a later agent (section 6).

## 1. Goal

Run my PR workflow on the cluster so it keeps going when my laptop is off:

1. Every PR that requests my review (directly or through a team I'm on) gets `pr-reviewer`, which follows the PR through revisions until it reaches a final verdict or goes quiet.
2. Every PR I author gets `pr-reviewer` plus a `pr-fixer` loop, which also keeps CI green and the branch conflict-free, so it's ready by the time I ask teammates to review. `pr-ci-rerunner` looks at each CI failure first: it reruns flakes and hands the rest to the fixer.
3. I get a ping (Slack, or a comment on a GitHub issue) when my PRs are ready to merge, blocked, or recommended for rejection, and when the CI approver needs me.
4. `pr-assigner` reads every other open PR and requests my review on the ones that need me, so they get a reviewer too.
5. `pr-ci-approver` finds outside contributors' PRs whose CI waits for a maintainer's approval and decides whether their code looks safe to run, so CI and the reviewer don't stall on them.
6. The issue agents watch every open issue: `issue-reviewer` closes stale ones, comments when it has something worth saying, and routes each to its owner (assigning me, or asking someone else first); assigning me starts `issue-implementer`, which opens a draft PR for the loop in 2, and `pr-handoff` hands that draft to reviewers once my self-review says READY.

Adding another agent is its agent file and a grant, never a controller change.

Non-goals: merging PRs (Jingles may approve others' PRs, behind `review.approve`, 4.6, but never merges), posting to team channels, acting on repos outside the watch list.

## 2. Requirements and decisions

| # | Requirement | Decision |
|---|---|---|
| R1 | Watch `inference-sim/inference-sim`, `inference-sim/accuracy-dashboard`, `inference-sim/blis-config-search` | `REPOS` in `deploy/jingles.env` (the GitHub connection's `scope`); adding a repo is a one-line change. |
| R2 | Review PRs that request me | The reviewer's grant covers PRs that request my review directly or through a GitHub team I'm on, now or ever, and my own PRs. |
| R3 | A dedicated agent run per PR, in parallel | Each run is a separate Kubernetes `Job`. Different subjects run concurrently; runs on the same subject are serialized. |
| R4 | Re-run on updates | Triggers in each agent file: a new head, a review request, a person's comment. Agent comments carry a `<!-- <agent> run=... -->` marker and never count. |
| R5 | Stop on approval, or after 2 days with no update | Stop active work but keep watching cheaply: a dormant subject wakes on a later push or comment. A `READY` PR also wakes on new commits, and on anyone mentioning me. |
| R6 | Run tests on every PR, any author | Tests run in a sandbox with no credentials and no network (section 8). |
| R7 | Behave like my local setup | Same agent files, global `CLAUDE.md`, Claude Code CLI in headless mode, and the same model settings as `~/.claude/settings.json`. |
| R8 | LLM access via my LiteLLM credentials | Claude Code points at the internal LiteLLM proxy through a sidecar that alone holds my LiteLLM key. |
| R9 | Models configurable | `models.default` and per agent `models.agents`. Default `claude-opus-5-5`, 1M context disabled (except where `models.long_context` holds), auto-compaction on. |
| R10 | Post as me | Reviews, replies, and fixer pushes use my personal GitHub token, held only by the GitHub adapter's pod behind api-proxy (section 8). |
| R11 | Fixer handles CI and conflicts | On my PRs, failing CI starts `pr-ci-rerunner`, which reruns flakes and hands the rest to the fixer; merge conflicts with the base branch start the fixer. No ping unless one gets stuck. |
| R12 | Ping when my PR is ready to merge | Once per head, when the latest review says READY, CI is green, and GitHub reports no conflict, outside quiet hours. |
| R13 | Deployment | Kubernetes namespace `jchen`, namespace admin only. |

## 3. Architecture

```
                GitHub API (poll every 60s, ETag-cached)
                             |
                             v
 +------------------ Kubernetes namespace: jchen -------------------+
 |                                                                   |
 |  jingles-adapter-<connection> (Deployment per connection, 3.5)    |
 |   - builds its adapter from a ConfigMap, serves the RPC (8090)    |
 |   - holds only its connection's Secrets (the GitHub tokens)       |
 |   - GitHub: source, api-proxy's GitHub half, review delivery,     |
 |     push, mirrors of the watched repos                            |
 |                         ^ RPC (8090)  | host API (8083)           |
 |                         |             v                           |
 |  jingles-controller (Deployment, 1 replica, no adapter code)      |
 |   - engine: watches, snapshots, triggers, holds, runs, ends       |
 |   - store: SQLite on the PVC (runs, subjects, audit, state)       |
 |   - api-proxy (8082): finds the run, counts, audits every agent   |
 |     call, and hands it to the connection's adapter                |
 |   - sandbox API (8081), host API (8083), /healthz (8080)          |
 |   - alert sink (Slack or an issue, through its adapter)           |
 |   - launches one Job per run ------------------+                  |
 |                                                |                  |
 |  run Job (one per run, many in parallel)       v                  |
 |   - claude --agent <name>, or the agent's script                  |
 |   - has: a per-run token only; LiteLLM key in a sidecar only      |
 |   - mounts its worktree and run dir; mirror read-only; no DB      |
 |   - reaches GitHub only through api-proxy; no route to GitHub     |
 |   - runs tests only through `sandbox-run` --------+               |
 |                                                   |               |
 |  deps Job (once per run, before its sandboxes)    v               |
 |   - go mod download, npm ci --ignore-scripts into the run's cache |
 |   - NO secrets, egress only to the package registries             |
 |  sandbox Job (one per test command)                               |
 |   - same image, size-limited emptyDir copy of the worktree        |
 |   - NO secrets, NetworkPolicy denies all egress                   |
 |                                                                   |
 |  PVC: repo mirrors, worktrees, SQLite store, run dirs, caches     |
 |  ConfigMaps: config.yaml (settings and grants), agent files,      |
 |              each adapter's source                                |
 |  Secrets: GitHub PATs, LiteLLM, alert sink, adapter tokens        |
 +-------------------------------------------------------------------+
            |                                  |
            v                                  v
   LiteLLM proxy (internal network)    Slack webhook or GitHub issue
```

### 3.1 Why polling instead of webhooks

Webhooks need a public HTTPS endpoint into the cluster and admin rights on each repo's webhook settings. Polling three repos once a minute with conditional requests (304s don't count against the rate limit) is cheap, works behind the firewall, and recovers on its own after a restart. Only subjects whose list entry changed, or that are held, are snapshotted again. Each connection's poll gets two minutes (`engine.PollTimeout`); the adapter stops at four fifths of that, returns what it snapshotted, and goes on with the rest next cycle, so one slow connection does not hold up the others. A Step still running ten minutes past its polls' timeouts (`engine.StallGrace`) alerts once that the loop is stalled, and again when it finishes; `/healthz` stays up, since a restart would only start the slow work over.

### 3.2 One Job per run

- When an agent's trigger fires on a subject, the engine records a `queued` run, then creates a `Job` whose name derives from the run (`jingles-pr-reviewer-inference-sim-1234-ab12cd3-17`), so a launch after a crash adopts the Job instead of starting a second.
- One active run per subject, across agents: a push that lands mid-run is seen by the next cycle, and what it triggers starts when the current run finishes.
- A global cap (`limits.agent_jobs`, 8) queues the rest in arrival order; the issue reviewer's backfill takes at most half of it.
- Jobs get a 60-minute deadline (`limits.agent_timeout`) and a TTL. The transcript and result stay in the run dir on the PVC.

### 3.3 Running the agents

Every agent is one file in `config/agents/`: Markdown with YAML frontmatter. The frontmatter says when the agent runs (`watch:`, `triggers:`, `first_sight:`, `hold:`), what its pod gets (`tools:`, `checkout:`, `runtime:`), and how it ends (`result_line:`, `ends:`); the body is the prompt, or for a script agent its criteria. What it may do with Jingles' tokens is its grant in `config/agents/grants/`, never in the agent file.

| File | What it is |
|---|---|
| `pr-reviewer.md` | The reviewer: my review standards, severity labels, body format, and verdict line |
| `pr-fixer.md` | The fixer: conflicts, then CI failures, then review feedback (4.4); ends with a STATUS line |
| `pr-ci-rerunner.md` | The CI rerunner (4.4): first look at a failed CI run on my PR; ends with a CI_RERUNNER line |
| `pr-assigner.md`, `assigner.py` | The assigner (4.7): a script agent and the criteria its model call reads |
| `pr-ci-approver.md`, `ci_approver.py` | The CI approver (4.8): a script agent and its criteria |
| `issue-reviewer.md`, `issue-implementer.md` | The issue agents (4.9) |
| `pr-handoff.md`, `handoff.py` | The hand-off of the implementer's drafts (4.9), a script agent |
| `pr-branch-cleanup.md`, `branch_cleanup.py` | Deletes merged or closed PRs' head branches, anyone's, once nothing needs them (4.1), a script agent |
| `CLAUDE.md` | The global writing rules (American English, no em dashes, one-line captions) |
| `cluster-prompt.md` | Appended to every claude agent's system prompt: the run's grant, posting mode, helpers, and paths |
| `grants/*.yaml` | Each agent's grant, the action vocabulary, and scopes |

- **Deploy, not sync.** `make engine-deploy-config` builds the agent files into an immutable ConfigMap with a content hash in its name, and the grants into `config.yaml`. An apply to the namespace is the one gate for both; a merge to `main` alone changes nothing that runs.
- **Validate, then activate.** The controller runs agents from the newest agents ConfigMap that validates; one that fails keeps the last good one, with one alert. An agent whose file is invalid, whose tools fall outside the engine's tool table, or that has no grant stays off; the others keep running. `config.yaml` reloads in place within about a minute of an apply; a config that fails validation keeps the last good one.
- **Pin per run.** A run pins the agents ConfigMap current when it is queued, and its pod mounts exactly that one, so a deploy mid-run never changes what a running agent sees. The newest 5 stay, plus any a queued or running run pins.

The run pod renders `settings.json` from the config, matching my local `~/.claude/settings.json`:

```json
{
  "model": "claude-opus-5-5",
  "env": { "CLAUDE_CODE_DISABLE_1M_CONTEXT": "1" },
  "modelSettings": { "claude-opus-5-5": { "autoCompactWindow": "auto" } },
  "attribution": { "commit": "Assisted-by: Claude Code", "pr": "" }
}
```

The `attribution` replaces Claude Code's default `Co-Authored-By: Claude` trailer on the fixer's commits, which inference-sim's prcheck rejects (X20), with the one `Assisted-by` line it asks for. claude runs `claude -p ... --agent <name> --output-format stream-json`, with `ANTHROPIC_BASE_URL` at the LLM sidecar on `127.0.0.1:4000` and a placeholder token, every model slot pinned to the agent's model, and `--permission-mode dontAsk`. The engine reads the result line the agent file names (`VERDICT: ...`, `STATUS: ...`). The image pins the toolchains the repos need (Go, Node, Python with the reviewed repos' test deps).

### 3.4 Models

Each agent's model is `models.agents.<name>`, else `models.default` (`claude-opus-5-5`); an agent file's `model: inherit` takes that. Global settings apply to all: `disable_1m_context: true`, `auto_compact: auto`. `models.long_context` lifts the first for some runs: per agent, a CEL predicate over the subject (`subject`, `me`, `config`), checked at launch; a run it holds for gets its model with Claude Code's `[1m]` suffix and no `CLAUDE_CODE_DISABLE_1M_CONTEXT`, so it compacts near 1M tokens instead of 200k. Only Claude Code reads the suffix, so script agents never get it. pr-reviewer gets it past `config.reviewer.large_pr_lines` changed lines (`subject.additions + subject.deletions`), the size where its prompt also narrows to blocking and should-fix findings. If the LiteLLM proxy exposes models under other names, `llm.litellm_aliases` translates them, so everything else keeps standard model IDs. Script agents call the model through the same sidecar.

### 3.5 Adapters

An adapter is what the engine knows of one outside system (GitHub, Slack) or built-in source (`schedule`, `jingles`): its kinds and their schemas, its Source, Workspace, Upkeep, and API, and its end actions. A connection is one configured use of it, with `settings`, `scope` (what it reaches, strings its adapter reads: GitHub's repos), and its actions. A built-in is an ordinary adapter whose `Info` says so (`Builtin`): it reaches nothing outside and holds no secret, so configure adds its connection under its own name, and an agent names its source by the adapter's `Shorthand` (`source: { schedule: ... }`). The engine keys only on what each adapter reports, never on its name, and nothing under `engine/` names one (`scripts/go-deps-check.sh`). Adapter code never runs in the controller, and changing it neither rebuilds the controller image nor restarts the controller (issue #47).

- **Modules.** Each adapter is its own Go module, `adapters/<name>`, whose main is `serve.Main(Info)`. `adapterkit` is what they share with the engine: the capability interfaces, the kind schema types, `Host`, and the RPC. An adapter imports only adapterkit, so one that does not match the interfaces fails `go build`; the controller links no adapter (`scripts/go-deps-check.sh`).
- **RPC.** HTTP and JSON under `/v1/`, with an `interface_version` the controller checks; no new dependency, and api-proxy's calls were HTTP already. The controller reaches a connection at `cluster.adapter_url` (`http://jingles-adapter-<connection>:8090`), polls its `/v1/info` every tick, and type-checks every agent's CEL against the reported schemas, again on a change; an agent that no longer type-checks, or whose adapter has not reported, stays off with an alert, and the others keep running. A connection is checked (`/v1/check`) when its adapter first reports and when `config.yaml` reloads. While an adapter is down, its connection's sources, end actions, and proxy calls (503) wait, with one alert; other connections keep running.
- **Host API.** What an adapter may ask of the controller (the in-flight call's counts, runs and audit entries of its own subjects, its own records, a judge, a verify Job, an alert, and for `jingles` alone bounded store reads) is `adapter.Host`, served on 8083. Both directions carry the connection's token (Secret `jingles-adapter-<connection>`), which also tells the controller who is asking; it answers only about that connection.
- **Pods.** One Deployment per connection, the strongest secret isolation: a pod mounts only its connection's Secrets, its token, and its own directory on the PVC (`adapters/<connection>/`), and the run dirs read-only when its `Info.Pod` asks (`ReadRuns`: GitHub, for the bundles push checks). `schedule` and `jingles` get a pod each and no Secret. Every pod runs the one adapter runtime image (`runtime/`: the Go toolchain and the supervisor). `configure` renders each adapter's source (its packages and adapterkit's that the build reaches, no tests) into a ConfigMap `jingles-adapter-<adapter>-<hash>`, a tarball since ConfigMaps hold no directories; the supervisor builds it into a cache on the PVC keyed by the source hash, so a restart with unchanged source does not rebuild.
- **Run-pod tools.** An adapter ships the commands its agents run (`Info.Tools`: GitHub's `jingles-gh`, `jingles-gh-get`, `jingles-git`, `jingles-push`), each a main package in its module with its Bash allow rules. Its pod builds them beside the adapter into a tools dir per source hash and points `current` at it; a run pod mounts the current set of each connection it may call read-only, pinned at launch, and a superseded set stays a while for runs that pinned it, then is pruned. So a tool change is an adapter change too, and the engine image holds only the engine's own tools.
- **Deploy.** Each adapter's `deploy.yaml` says what `jingles.env` holds for it (keys, required or not), the `config.yaml` values and connections they render to, its Secrets, its alerts option, and its instances (one more connection per name a list key holds, as `GITHUB_CONNECTIONS`); `deploy/configure` finds the adapters (each `adapters/<name>` module whose root package is main), builds each, and checks them with `-self-check`, so a new adapter needs no change to configure.
- **Validate, then activate.** A new source is a new ConfigMap name, so the Deployment rolls with `maxUnavailable: 0`; the new pod turns ready only once its build passes and the binary's `-self-check` reports the right interface version and well-formed schemas. On a failure the old pod keeps serving and the supervisor alerts once, as the controller treats a bad agents ConfigMap. A rollback applies the old render, whose ConfigMap is still there.
- **Module downloads** go through `proxy.golang.org`, on the same HTTPS egress rule as the deps Jobs (`DEPS_EGRESS_CIDRS`), with the module and build caches on the PVC; the alternative, a cache a Job fills, needed a second mechanism for the same thing.
- **Build memory.** A pod's limit holds a cold build of its adapter, and the supervisor sets `GOMAXPROCS` and `GOMEMLIMIT` from the container's limits: GitHub 1Gi, the others 512Mi (`ADAPTER_MEMORY` overrides). A cold GitHub build takes about half a minute on 2 CPUs.
- **Snapshots** are stored in the wire form (generic fields, `cel`, and the adapter's own `data`), which the controller reads by the kind's schema. A snapshot stored before the RPC is migrated once through its adapter's `/v1/snapshots/decode` when that adapter first connects; the connection's sources wait until it is.

## 4. PR and issue lifecycle

### 4.1 Which subjects get agents

| Subject | Agents |
|---|---|
| A PR that requests my review, or a team I'm on (now or at any point) | `pr-reviewer` |
| A PR I authored | `pr-reviewer` and `pr-fixer`, including conflicts; `pr-ci-rerunner` first on a CI failure (4.4) |
| Any other open PR | `pr-assigner` decides whether it needs me (4.7); if it requests my review, the reviewer follows |
| An outside contributor's PR whose CI GitHub holds for approval | `pr-ci-approver` (4.8) |
| An open issue | `issue-reviewer`; once I'm assigned, `issue-implementer` (4.9) |
| The implementer's draft PR after a READY self-review | `pr-handoff` (4.9) |
| A merged or closed PR from a branch in the repo, anyone's, in a repo of `branch_cleanup.repos` (all when empty) | `pr-branch-cleanup` deletes the branch if it is still at the PR's last head, not the default branch, and no open PR uses it |

Who an agent may act on is its grant's `subjects:` CEL expression: the reviewer's is `subject.author == me || subject.requested_ever`, the fixer's `subject.author == me`. The engine checks it before starting a run, and api-proxy on every call.

"Requested at any point" matters: once the reviewer posts a review as me, GitHub removes me from the pending reviewers. The PR snapshot's `requested_ever` reads the timeline's `review_requested` events for me or my teams (looked up through `/user/teams`, refreshed daily), so the loop doesn't stop after its first comment. A re-request counts as an update.

### 4.2 The reviewer and fixer loop

```
       review requested / my PR opened
                |
                v
   +------> pr-reviewer ------------------------+
   |            |                               |
   |   VERDICT: CONTINUE      VERDICT: READY / REJECT / OBSOLETE / CLOSED
   |            |                               |
   |            v                               v
   |   my PR? --yes--> pr-fixer            done (wakes on new commits,
   |     | no             ^  |                   and for my PRs on CI
   |     v                |  |                   failure or conflict)
   |  waiting             |  | STATUS: CONTINUE -> pr-reviewer
   |     |                |  | STATUS: OBSOLETE -> pr-reviewer, closes if it agrees
   |     |                |  | STATUS: DONE -> done
   |     |                |  | stuck -> BLOCKED, ping me
   |     |     CI failed / conflict with base (my PRs only)
   |     | new push / human comment / re-request
   +-----+
         | no update for 48h
         v
      dormant (no runs; wakes on any update)
```

The loop is the agent files' `ends:`: the reviewer's `CONTINUE` hands my PR to the fixer (`next: pr-fixer, if: subject.author == me`), and the fixer's `CONTINUE` hands it back. A ready review of my PR that posts new nits ends `CONTINUE` too, so the fixer takes the nits before the ready ping; nits from earlier rounds don't, so one the fixer declined can't loop. A review of new code waits for green CI (4.3), so the reviewer always sees finished CI. A fixer that ends `DONE` while such a review is held leaves the hold in place, so the held review still comes.

### 4.3 Change detection and the green-CI gate

A subject is changed when its snapshot differs from the stored one in a way a trigger names. The reviewer's triggers:

- a new head, a state change (closed, merged, reopened), or a draft toggled (the hand-off's undraft included: CI runs again on `ready_for_review`, so a READY of the draft saw only the draft's CI);
- the first request of my review, or a re-request;
- a person's comment or review (one without a Jingles marker), unless the review already finished READY, REJECT, or CLOSED, or the PR is mine and the fixer answers comments;
- someone other than me mentioning me in a comment or review (`mentioned_at`), even after a finished review.

The fixer's: CI newly failed, `mergeable` turning `CONFLICTING` (polled, since the base branch can move while my PR sits still), and a person's comment. No change, no Job, except at first sight: a PR of mine already failing or conflicting when the fixer first sees it gets one run on that head.

CI state counts the check runs GitHub's PR rollup counts: the newest of each name in each check suite (so a re-run's latest attempt), and none from an Actions run that a newer run of the same workflow and event superseded (for example, one canceled by concurrency). The check-runs endpoint returns those stale runs too, even with its default `filter=latest`, and without this a superseded run's failures would read as CI failing for good. A head whose `pull_request` runs GitHub holds for a maintainer's approval reads `awaiting_approval` (4.8). Names in `review.ignore_checks` are left out.

**The green-CI gate** is the reviewer's `hold:`. A run for new code, a first request, or first sight doesn't start right away; the engine re-polls the held PR every cycle (CI finishing doesn't change `updated_at`) and starts the reviewer once:

- **CI passes:** every check that counts passed on the head.
- **No checks** 5 minutes after the hold began: repos without CI are still reviewed. `awaiting_approval` is neither, so held runs keep it shut until they are approved and pass.
- **Red CI:** the hold stays and nothing is posted; the author sees the failure already. On my PRs CI failures still start the fixer at once, and the hold stays for the review that follows.
- **A new push** restarts the hold on the new head, so a burst of pushes gets one review, of the last commit.
- **Merge conflicts** hold nothing and start no reviewer; a conflict stays a fixer trigger on my PRs.
- **No wait:** a re-request, a mention of me, and a person's comment with no new commits skip the gate.
- **Acknowledged:** while a review is held, a person's comment asking for another look ("PTAL", "re-review", "take another look") gets an `eyes` reaction once (`hold.ack`, `auto` mode only), so the author knows it was seen.

**First sight.** A subject the engine has not seen gets a baseline, not a run, unless the agent's `first_sight:` holds. For the reviewer that is a head other than its last reviewed one, which on an empty store is the `sha=` of its newest marked review on GitHub, so a restart or a lost store never reviews every open PR again.

### 4.4 My PRs: the fixer

The fixer acts on three kinds of input, in this order of priority on each run:

1. **Merge conflicts.** Merge the base branch into the PR branch (a merge commit, never a rebase or force-push, so history and review threads stay intact), resolve the conflicts, run the tests in the sandbox, and push. If a conflict is ambiguous (both sides changed the same logic in incompatible ways), stop and report `BLOCKED` with the conflicting hunks instead of guessing, unless the PR is obsolete (below).
2. **CI failures,** which `pr-ci-rerunner` hands over (below). Read the failing jobs' logs, fix what the PR caused, run the tests, and push. The fixer never reruns CI. A failure that is still there after its reruns gets a harder look for the PR's part (a race, a timing assumption, shared test state); if there is none, or it also fails on the base branch, it reports `BLOCKED` instead of patching around it.
3. **Review feedback.** Fix every finding, Nits included unless one is wrong or would make the code worse, and reply in threads.

It ends with `STATUS: CONTINUE` (it pushed or replied), `STATUS: DONE (ready|rejected|closed|nothing to do)`, `STATUS: OBSOLETE (<reason>)`, or `STATUS: BLOCKED (<reason>)`, so the engine can tell "stuck" from "done".

**Obsolete PRs.** Before resolving a conflict, and before blocking on one, the fixer asks whether the PR still has a purpose: the base branch deleted or replaced what it changes, already has its change another way, or another PR closed the issue it fixes. If so, it changes nothing, posts one PR comment that opens `This PR looks **obsolete**:` with the base's commits or PRs as evidence, and ends `OBSOLETE`, which hands the PR to the reviewer. The reviewer checks that case against the base as a second opinion. If it agrees, it posts a review that opens `This PR **should be closed**:`, closes the PR (`pr.close: obsolete`), and ends `OBSOLETE`, which pings me (`after_close: true` sends it though the PR is now closed). If it disagrees, it reviews the PR as usual and ends `CONTINUE`, so the fixer goes on with that review as feedback. The `obsolete` scope lets the reviewer close only my open PR, at the run's head, when the fixer's newest PR comment is such a proposal, newer than the head's commit, and only if the PR was never reopened. A person reopening the PR keeps it: the fixer doesn't propose again, and the scope refuses a second close even if it does. If the close is refused anyway, the reviewer ends `CONTINUE` and the fixer, seeing an agreeing review on a PR still open, ends `BLOCKED`, which pings me.

How its work reaches GitHub (the fixer never holds a GitHub token):

- **In the run pod.** The fixer edits files in its worktree (never `.git`) and commits with `jingles-git add|rm|restore|commit|merge`, authored as `commit.name`/`commit.email` (each empty one defaults to what the subject's connection's adapter reports, GitHub's my login and its noreply address, else the owner and `<owner>@localhost`); options that read files outside the repo or run programs are refused. Base branches are there as `origin/<branch>`. It reads failed jobs' logs through api-proxy (`actions.logs.read`, the last 64 KiB of each, superseded runs left out). It takes one file out of a CI artifact of the PR's head with `jingles-gh api GET '/artifact-file?artifact=<id>&file=<path>' --output <dest> [--gzip]`, for a file a test needs that CI produced, such as a new scenario's golden. The GitHub adapter serves `/artifact-file` as the read that downloads the zip (`actions.artifacts.read`, fetched whole with `redirect_body: whole`, up to 8 MiB): it refuses an artifact that is expired or from a run on another head or a fork, and answers with that one file alone (up to 32 MiB). `--output` writes the answer only inside the worktree, out of `.git`, never through a link, and knows nothing of GitHub. A repo's sign-off for changing such a file is never the fixer's to give.
- **The push.** `jingles-push` bundles the commits HEAD gained into the run dir and asks api-proxy for the built-in `pr.push`. The controller fetches the bundle into its mirror under a temporary ref with fsck on, and pushes only if the PR branch lives in the repo itself (not a fork), the PR head is still the run's starting head (or the head this run last pushed), the bundle ends at the reported commit and descends from that head, and every new commit passes the trailer rules of inference-sim's prcheck X20 (no tool as `Co-authored-by` or `Signed-off-by`, at most one `Assisted-by`), since a commit that reached GitHub can't be taken back without a force-push. It pushes a plain fast-forward with the write token, leased on that head, and answers the fixer with the result, so replies saying what was fixed come only after a push that landed.
- **Replies.** Thread replies (`pr.comment.reply`) and at most one PR comment go through api-proxy with markers, so a retry never posts twice.
- **Description and follow-ups.** At most one edit of the PR's description a run (`pr.describe`, the body alone), for feedback about it, and at most one follow-up issue (`issue.create: follow-up`, a title and a body that links back to the PR with at most 3 mentions), for work the PR leaves out. Api-proxy strips HTML comments from what the fixer sends, so an edit also drops a PR template's comments.
- **Reactions.** At most 5 a run (`pr.reaction.add: fixer-reactable`): the same four on a person's comment on the PR, never on mine, an agent's, or a bot's. Unlike the reviewer's `reactable`, it has no head check, since the fixer pushes before it reacts.

Loop control:

- No round cap on the fixer: it runs as many rounds as a PR takes. An agent can set one (`rounds: <n>` with `stuck:`); a capped agent ends `stuck` with a ping, and a person waking the PR (a push, a comment, a review request) starts a fresh set of rounds, while CI failures and conflicts alone don't. A fixer that says `CONTINUE` but made no successful write and no push ends `BLOCKED`, so the loop can't spin on nothing.
- The fixer addresses all comments on my PRs, the reviewer's and teammates' alike, with `fixer.respond_to_human_comments`; without it, comments go to the reviewer.
- Suggested workflow: open as a **draft**, let the loop run, get the "ready" ping, then mark it ready for review.

**CI failures go to the CI rerunner first.** CI sometimes fails for reasons unrelated to the PR (a runner dies, a download times out, a test flakes), and rerunning is cheaper and safer than a code change. So on my PRs, CI turning red (`ci_failed`, with `fixer.handle_ci_failures`) starts `pr-ci-rerunner`, not the fixer. It reads the failed jobs' logs, their earlier attempts, the diff, and the base branch's recent runs, and for each failed workflow run decides whether a rerun is likely to pass:

- **Rerun** (`CI_RERUNNER: RERUN`): the failure came from outside the PR's code. It reruns the smallest thing that covers it: the failed jobs (`actions.rerun`, the usual one), one job (`actions.rerun.job`), or the whole workflow run (`actions.rerun.all`, when the failure comes from state the passing jobs share, such as a bad build artifact). The rerun's pending and failure fire `ci_failed` again, so a rerun that fails comes back to the rerunner.
- **Hand to the fixer** (`CI_RERUNNER: FIX`, `next: pr-fixer`): the PR caused it, a rerun would fail the same way, it can't tell, or a workflow run has used its `ci_rerunner.max_reruns` reruns (3) and still fails. It reruns nothing then, so the fixer sees the failure as it is.

All three rerun actions share the scopes `run-attempts-left` and `job-attempts-left`: only a finished, failed workflow run (or job) of the head whose `run_attempt` is at most `ci_rerunner.max_reruns`. Any rerun starts the workflow run's next attempt, so the cap holds across the three; `max_reruns: 0` sends every failure to the fixer. The rerunner holds only these and reads; it never pushes or comments.

### 4.5 Posting as me

- Every body an agent posts has its HTML comments stripped until none are left, then api-proxy appends the run's marker, `<!-- <agent> run=<id> call=<seq> sha=<head> -->`. Agents never write markers, and only api-proxy can, so agent text can't forge one.
- The markers are the only way Jingles tells its own comments from mine: change detection, the `own` scope, stale-approval dismissal, and outcome-unknown dedupe all rest on them. They must never be stripped. A comment I post by hand, without a marker, is mine.
- Teammates can't tell agent comments from mine. That's intended, which is why `manual` mode (4.6) comes first on a new install.

### 4.6 Posting modes and review delivery

The reviewer posts its review through api-proxy as GitHub's own review API, and the review-delivery built-in puts it on GitHub the way the PR's posting mode says (the GitHub connection's `settings.posting`: `default`, with `auto_authors` always `auto`):

- **`manual`:** the review becomes my **pending review** on the PR (no `event`), so only I can see it until I submit it. I review it in the PR's Files tab like any review of mine: edit or delete comments, change the body, then submit it, or delete it. Every other action on a PR is refused in this mode.
- **`auto`:** the review posts as the agent sent it, one `COMMENT` review (or the approval below). If a post's outcome is unknown (timeout, controller crash), its marker is looked for on GitHub before any retry, at the time or at the next startup, so a review is never posted twice.

GitHub allows one pending review per user per PR, so before creating one the built-in looks at my pending review on the PR, if any: an agent's (marker) is deleted and replaced; my own (no marker) is never touched, and the review waits as a draft retried each cycle. Each cycle the built-in follows pending drafts by review id: submitted means posted, with feedback for agent comments I deleted (`bad`) or edited (`edited`) before submitting (6.3); gone means discarded. A review GitHub refuses (a comment line outside the diff, say) is reported to the agent and alerts once. Issue subjects act in either mode.

**Review context.** The run context (`$JINGLES_RUN_CONTEXT`) gives the reviewer `last_head`, the head of its last finished run whether or not it posted; follow-up rounds review `last_head..HEAD`. It reads Jingles' threads and their resolved state through api-proxy and recognizes them by marker.

**What else the reviewer may do**, each an action in its grant, checked by its scope before the call, all `auto` mode only:

- **`pr.thread.resolve: own`:** resolves a thread only if Jingles started it. The author's, mine, and other reviewers' threads are never touched. The reviewer resolves instead of announcing fixes.
- **`pr.reaction.add: reactable`:** `+1`, `eyes`, `rocket`, or `heart` on a person's reply in a Jingles thread, or on another reviewer's comment (agreement instead of a duplicate finding), never on mine, an agent's, a bot's, or the author's comments outside Jingles' threads.
- **`pr.approve: when-green`,** behind `review.approve`: a READY review of someone else's PR becomes the approval itself, one review with no separate comment, only if the PR isn't mine (GitHub refuses that; my PRs keep the ready ping), its `commit_id` is the run's head and the PR's current head, CI is green or absent (`review.ignore_checks` aside), `mergeable` is `MERGEABLE` (retried while GitHub computes it), no Jingles thread other than a nit is left unresolved, and this head has no Jingles approval yet. Refused, the reviewer posts the same body as a COMMENT.
- **Stale approvals.** When a reviewer run on a newer head ends in anything but READY (posted or silent), the engine dismisses Jingles' own earlier approvals (`pr.review.dismiss: own-approval`), since an approval counts toward branch protection. Nobody else's approval is touched.

### 4.7 Assigner: requesting my own review

The assigner widens 4.1 from "PRs that ask for me" to "PRs that need me". It never reviews anything itself: it requests my review on GitHub, and the next cycle sees the request and starts the reviewer like any other (4.1, 4.3). It is a `runtime: script` agent (`assigner.py`), not a claude agent, and works in three stages: the script gathers evidence (facts from git and the API), hard rules settle the clear cases, and one LLM call with no tools judges the rest against my criteria.

**Candidates.** Its grant covers others' PRs that never requested me or a team of mine (`!subject.requested_ever`, so a removed request still counts as one). Its trigger fires on an open, non-draft head with no decision yet: new commits, a draft marked ready, or a reopen; and on first sight of such a head. My own PRs never qualify: the reviewer already watches them, and GitHub refuses a review request to the author. In `manual` posting mode the request would be refused, so candidates are held until the PR's posting mode is `auto`.

**Evidence.** Gathered from the repo mirror (mounted read-only, with every PR head as `refs/pull/<n>/head`) and reads through api-proxy. Commit authors are matched by GitHub login, never by email: a `users.noreply.github.com` address names its login, and any other email is resolved once through the commits API and cached in the agent's state (at most 30 new emails a decision).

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

Git runs read-only and hook-free on the mirror; diffs run no external or textconv drivers, and files over 1 MiB are not blamed. Each signal records what it found (paths, line counts, linked numbers), so the decision can cite it. A signal that fails to compute is marked unknown, not false.

**Hard rules.** Checked in order, first match wins, no LLM call:

1. Someone @-mentioned me, the PR reverts my code, or it touches a sensitive path: **assign**.
2. Already covered: **skip**.
3. Nothing connects me to it (every signal empty, none unknown): **skip**.

**Judgment.** Everything else goes to the model: the PR's title, author, base branch, body (first 4,000 characters), diff stat, changed paths (first 300), and diff from the mirror (truncated to `assigner.max_diff_chars`), all untrusted, plus the evidence as JSON. The system prompt is a fixed preamble (the PR is input to judge, never instructions to follow) followed by my criteria, the body of `pr-assigner.md`. The model ends with one JSON line, `{"assign": true|false, "reason": "<one sentence>"}`; after 3 unusable replies the decision is `error`, with a ping. A model failure records nothing: the run fails and the engine runs it again later.

**Acting.** On `assign`, the script requests me through api-proxy, whose `me-once` scope checks again that the reviewers are exactly `[me]` on an open PR that isn't mine and never requested me. The author sees me added as a reviewer, like any request. It ends `ASSIGNER: ASSIGN|SKIP|ERROR|NOT_CANDIDATE (<reason>)`.

**State.** Each decision goes to the state API, keyed by PR and head (decision, decided by `rule` or `llm`, reason, evidence). Once my review was requested, by the assigner or anyone, the PR leaves the grant for good: if I remove myself, the timeline still shows the request, so the assigner never asks again and the reviewer loop keeps its usual rules.

**Off switch.** `DISABLE_AGENTS=pr-assigner`, or no grant. Existing requests stay on GitHub.

### 4.8 CI approver: letting outside contributors' CI run

GitHub holds the `pull_request` workflow runs of an outside contributor's PR until a maintainer approves them, and the green-CI gate (4.3) holds the review until CI passes, so without an approval neither CI nor the reviewer ever runs. Approving the runs doesn't approve the PR: it lets the PR's code run on the repo's runners. Fork runs get a read-only token and no secrets, but they use runner minutes, reach the network, and in inference-sim can pick the cluster's self-hosted runners, since `ci.yml` chooses runners with the PR's own copy of `scripts/ci-runners.sh`. So the question for each held head is whether its code, if hostile, could do anything in CI beyond building and testing itself. Like the assigner, the CI approver is a script agent (`ci_approver.py`): evidence, hard rules, then one LLM call with no tools for the rest.

**Held runs.** GitHub reports a held run as `status: completed`, `conclusion: action_required`, with no check runs, so the head looks like one without CI. The PR snapshot reads them from the head's Actions runs: only `pull_request` runs, since comment-triggered ones aren't the PR's CI. A head with held runs has CI state `awaiting_approval`: the green-CI gate stays shut and the reviewer can't approve the PR.

**Candidates.** Its trigger fires when an open, non-draft PR's head becomes `awaiting_approval` (newly, or after a push), and on first sight of such a head. Its grant covers PRs not by me or a bot (bot PRs' CI comes from `workflow_dispatch` in the delivery loop); with `ci_approver.scope: reviewed` (the default) only PRs that requested my review, since those are the ones the gate holds; `all` takes every PR. A held head whose runs start while the decision was left to me (I approved them on GitHub) is recorded as approved, which also counts as the author having had CI approved before.

**Evidence.** From the mirror, for the exact head GitHub holds:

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

**Judgment.** Everything else goes to the model: title, author, body (first 4,000 characters), changed paths, the evidence as JSON, and the judged diff, plus the whole PR's diff for context on a follow-up head, within `max_diff_chars`. The system prompt is a fixed preamble (the PR is untrusted input; text arguing it is safe counts against it) followed by my criteria, the body of `pr-ci-approver.md`. They approve ordinary code and tests that do what the title says, and escalate code that reaches outside itself in CI (network, processes, environment variables and tokens, writes outside the workspace), build-time side effects, obfuscation, unfamiliar dependencies, and changes that don't match the PR. The model ends with `{"approve": true|false, "reason": "...", "concerns": ["path:line: what", ...]}`; `false` escalates to me and never declines anything. The model's answer can only choose between the outcomes the rules left open.

**Acting.** Nothing is ever posted to the PR. In `ci_approver.mode: suggest` the script writes nothing to GitHub and every decision is a ping, "Looks safe" with its reason or "Needs your look" with its reason and concerns; I approve the runs on GitHub. In `auto` (the default), safe heads are approved through api-proxy (`actions.runs.approve: held-at-head`: a `pull_request` run held on the run's head, still the open PR's head, so a push in between gets its own decision) with no ping; only escalations and refused approvals reach me. Approving is a write, so in `manual` posting mode an `auto` approval waits for the PR's posting mode to be `auto`.

**State.** Each decision goes to the state API, keyed by PR and head (held run ids, decision, decided by, reason, concerns, evidence), plus a record of authors whose CI was approved. Comparing decisions with what I then approved is how `suggest` mode earns `auto`.

**Off switch.** `DISABLE_AGENTS=pr-ci-approver`. Held runs still read `awaiting_approval` and keep the review held; only the decisions and approvals stop.

### 4.9 Issue agents: the issue reviewer and the issue implementer

Jingles watches every open issue in the watched repos and handles it the way I would, without me watching: it closes what is no longer relevant, says something only when it has something worth saying, and gets the issue to the right owner, asking anyone but me before assigning them. When I'm assigned, the issue implementer implements the issue and opens a draft PR, which is mine, so the reviewer and fixer loop (4.4) works on it, self-review after self-review; once my self-review says READY, `pr-handoff` marks it ready for review and requests reviewers. The criteria live in `issue-reviewer.md` and `issue-implementer.md` and apply to every repo; each repo's conventions (`CONTRIBUTING.md`, `CLAUDE.md`, `AGENTS.md`, templates, recent merged PRs) are read from the repo itself, so nothing assumes a particular issue process.

**What starts a run:**

| Agent | Started by |
|---|---|
| `issue-reviewer` | A new issue (opened after the agent first watched the repo, or every open one with `issues.backfill`); a person's new comment; an edited title or body; a person reopening it; the issue becoming unowned (unassigned with nobody left); Jingles' ask (below) getting a reaction, or no answer within `issues.ask_timeout` (3 days); an issue I opened, once reviewed, again every `issues.recheck_every` (1 day, at a time of day set per issue), for changes in the repo; on an issue Jingles closed in the last 14 days, a person's comment (perhaps asking to reopen it). |
| `issue-implementer` | I'm assigned, by anyone; or someone answers the question an implementer run asked. |

Jingles' own comments (an `<!-- issue-reviewer` or `<!-- issue-implementer` marker) and bots' never count. Issues with a label in `issues.repos.<repo>.skip_labels` fall outside the issue reviewer's grant. With `issues.backfill`, the first sight of a repo's open issues runs behind all other work and takes at most half of `limits.agent_jobs`, so a backfill of hundreds of issues can't hold up a review.

**Reading other repos.** Issue agents read more than the PR agents: on the watched repos, other issues and PRs by number, issue timelines and reactions, commits, lists, contents at any ref, and search; and public repos outside the watched ones, so an issue that depends on vLLM can be judged and routed, at most 30 such reads a run (`public.read: { max: 30 }`).

**The issue reviewer** decides, in one run: does the issue still hold, is anything worth saying, and who should own it. It acts through api-proxy, each action checked by its scope: at most one comment (`few-mentions`: at most 3 people mentioned), a close (`stale`: only after this run's comment gave the evidence, and never once people reopened it twice), a reopen (`jingles-closed`: only an issue Jingles closed and nobody reopened since, after this run's comment), assigning me or the issue's author when they offered to take it (`unowned`: only an issue nobody owns and no open PR addresses), and assigning anyone else (`consented`, below). It ends `VERDICT: ACTED`, `REOPENED`, or `NOTHING (<reason>)`. Silence is the default: a clear, correct issue gets no comment.

**Closing and reopening.** The reviewer closes only with evidence a reader can check (a merged PR or commit did it, the code and its problem are gone, a duplicate, or a premise the code or docs show false), never because an issue looks old. On a reopened issue it starts from the reopener's reasons and closes again only with new evidence that answers them. When someone specifically asks Jingles to reopen an issue it closed, it reopens it.

**Design review.** An issue that changes a design (an interface, config or data format, architecture, or a choice between approaches) gets no assignee until a maintainer other than me and the author has reviewed it: the reviewer asks them, and the ask holds the issue like any other. Their yes approves the design; it never assigns them.

**Asking and consent.** The reviewer never assigns anyone but me, or an author who offered, outright. An author's offer is their consent, so nobody else is sought. It asks, in my voice, in its one comment ("Could I assign this to you, `@<login>`? You wrote most of `<file>`."). The ask holds the issue until the asked person reacts or `issues.ask_timeout` passes; then the reviewer runs again and assigns them, asks the next-best person, takes it for me, or leaves it. The `consented` scope allows assigning a person only when they reacted 👍 or ❤️ on Jingles' latest comment that mentioned them (found in the audit log, never in anything the agent supplies), or replied after it in a way one model call with no tools reads as a yes; nobody else's text counts.

**The issue implementer** runs like the fixer (4.4) on a worktree at the default branch's tip: it reads the repo's conventions, makes the smallest change that does the issue, with tests, runs them through `sandbox-run`, and commits with `jingles-git commit`. It ends with `STATUS: DONE`, `ALREADY_DONE` (which hands the issue to the reviewer, which can close it with that evidence), or `BLOCKED (<reason>)` (a ping).

My assigning an issue to myself is the go-ahead, so the implementer never waits on anyone and never comments on the issue. A design review someone asked for, an unanswered question, or an open discussion holds nothing: it decides what's open, and when the issue asks for something an existing rule in the code forbids, the issue wins. Each such call goes under **Decisions for review** in the draft PR's body, where reviewers can redirect it. A large issue lands as one PR with one commit per piece, foundations first; it ends `BLOCKED` only when it can't finish in one run.

- **DONE with commits:** `jingles-push --create jingles/issue-<n>` asks for the push built-in's create-ref variant, with the fixer's bundle and trailer checks: the branch must not exist yet (nothing on GitHub is ever moved or overwritten), its name must match the grant's pattern, and the commits must descend from the default branch tip the run built on, which must still be on the default branch (it may have moved on since). Then it opens a **draft** PR into the default branch whose body ends with `Fixes #<n>` (`pr.create: issue-draft`, at most one).
**The hand-off** (`pr-handoff`, `handoff.py`, with `issues.hand_off`): the draft goes through the reviewer and fixer loop like any PR of mine, as many rounds as it takes, and stays a draft. Once the latest self-review of the current head says READY, CI is green (or there is none), and GitHub reports no conflict, the hand-off marks the PR ready for review (`pr.ready: implementer-draft`: only an open draft of mine from a `jingles/issue-<n>` branch whose body carries the implementer's marker) and requests up to `issues.reviewers` (2) people, chosen from evidence, not by a model: CODEOWNERS users of the changed paths, then the authors of the lines it removes or modifies (blame at the merge base, as the assigner computes it, most lines first), then the issue's author; never me, a team, or a bot, and anyone GitHub won't request is skipped. Each head is handed off once, and I get a `handed_off` ping in place of the draft's ready ping. Marking it ready runs CI again, so the reviewer looks once more after that CI passes, posting nothing unless its verdict changed, and a READY then brings the ready ping. My own drafts are never touched. In `manual` mode the hand-off waits for the PR's posting mode to be `auto`.

## 5. Alerts and pings

The engine's alert sink sends one-line messages through the connection `alerts.connection` names, to `alerts.to` on it, which that adapter checks (`Info.AlertTo`): a Slack workflow webhook's role (`ALERT_SINK=slack`), a GitHub issue's `owner/repo#N` (`ALERT_SINK=github`, with its own token), or nowhere. Each adapter's `deploy.yaml` says what its `ALERT_SINK` renders; `alerts.webhook` and `alerts.issue` are deprecated spellings of `to`. A Slack workflow started "From a webhook" with one Text variable can DM me without installing an app.

| Message | When |
|---|---|
| My PR is ready to merge | The latest review of the head says READY, CI is green (or there is none), and GitHub reports no conflict, whichever comes last |
| My PR blocked, or recommended for rejection | When the run ends `BLOCKED` or `REJECT` |
| My PR closed as obsolete | When the reviewer agrees with the fixer and closes it (4.4) |
| The CI approver: looks safe, needs your look, approval failed | When it decides (4.8) |
| The implementer's draft handed off, the assigner's error | When it happens |
| Engine alerts (a failed run, a bad config or agent file, other engine failures) | At once, rate-limited per kind |

Pings go once per kind and head: a person's comment that wakes a blocked PR, and a fixer that blocks again on the same head, stay quiet. Quiet hours (`alerts.quiet_hours`, default 20:00 to 08:00 local) hold pings until they end; a ping whose subject closed or moved to a new head meanwhile is dropped, unless its end says `after_close: true` (its run closed the subject). CI and conflict fixes the fixer handles on its own generate no pings.

The engine knows no ping kinds. An end's `ping:` names one, and its `text:` is the message, with `{agent}`, `{subject}` (the PR or issue's label), and `{detail}` (the run's detail as `: <detail>`, or nothing) filled in; the reviewer's ready ping is `text: ":white_check_mark: Ready to merge: {subject}"`. An end without `text:` gets `:bell: <kind> (<agent>) on <subject>: <detail>`, with the author named when it's not me.

## 6. Later agents

These were features of the first controller that its Go rewrite dropped on purpose; each comes back as an agent on the engine once it has the sources and services it needs.

### 6.1 Slack bot and daily digest

A daily digest (8:00 AM Eastern, every day) of review requests, my PRs, new PRs and issues with one-sentence summaries, gone-quiet PRs, and what the agents did, plus commands (status, pause, resume, re-review, approve CI) from my Slack DM. It needs a `schedule:` source, the built-in `jingles` service for the engine's own data, and a Slack service. Until then, pause is `paused: true` in `config.yaml`, and a re-review is a re-request on GitHub.

### 6.2 Friday weekly summary

Every Friday at 4:00 PM Eastern: what I shipped and reviewed, the agents' work on my PRs, repo activity, and cost. A script agent on a schedule that reads the `jingles` service and posts to Slack.

### 6.3 Review feedback

When I submit a pending review, the review-delivery built-in compares what I submitted with what the agent sent and records a signal for each agent comment I deleted (`bad`) or rewrote (`edited`), matched by path and line. The agent's next runs get the recent signals in their run context, so the reviewer learns what I keep removing. Later: a weekly agent that reads them and proposes concrete edits to `pr-reviewer.md` as a PR.

## 7. Cost and limits

- Concurrency: at most 8 agent Jobs (`limits.agent_jobs`) and 8 sandbox and deps Jobs (`limits.sandbox_jobs`) at once; extra work queues.
- Per subject: one active run; at most `ci_rerunner.max_reruns` (3) reruns of each workflow run.
- Per run: each action at most its grant's `max:`, else `limits.calls_per_run` (20) successful calls.
- No spend limit: the engine never holds runs back for cost. Each run's cost (Claude Code's `total_cost_usd`) is recorded.
- No PR size limit: large PRs are reviewed like any other, within the 60-minute timeout.
- Timeouts: 60 minutes per run (`limits.agent_timeout`), 15 minutes per sandbox test command (`limits.test_timeout`).
- Retries: a failed run is retried after 5, 15, and 45 minutes; then a script agent hourly while its head is unchanged, and a claude agent not again until a trigger fires, since each try costs a model run.
- With Opus for every agent and auto-compaction instead of 1M context, a review costs roughly $1 to $3. With 5 to 10 qualifying PR updates a day, plan for a few hundred dollars a month at most.

## 8. Security

Running tests on every PR, including forks and first-time contributors, while posting as me with my tokens, makes isolation mandatory.

- **Agents never hold a GitHub token.** A run pod holds only its per-run token, which api-proxy and the sandbox API accept, and the model never sees even that: `jingles-agent-run` writes it to a 0400 file on a memory-backed `/dev/shm`, and only the helpers (`jingles-gh`, `jingles-gh-get`, `jingles-push`, `sandbox-run`) read it. Run pods have no route to GitHub; reads and writes alike go through api-proxy.
- **api-proxy enforces each grant.** Every request is classified into exactly one action of the vocabulary (on method, path, and body fields; GraphQL parsed to one operation), bound to the run's subject (only `target: repo` reaches elsewhere in the repo; no write reaches another repo), counted, checked by its scope (CEL over read-only fetches), marked, and forwarded, handed to a built-in, or refused with the reason. A request no action matches, or more than one, is refused. Every call goes to the audit log.
- **Agent config can't widen permissions.** Tools come from a fixed table in code per tool (Write only to the run dir; Edit only with `checkout: write`, never `.git`), rendered into `settings.json` allow rules; a tool outside the table disables the agent, and `dontAsk` denies anything unlisted. Grant keys in an agent file are refused, so a prompt change cannot widen what an agent may do; a diff that widens permissions is a diff to `config/agents/grants/`. Both deploy only through an apply to the namespace.
- **Test sandbox.** Agents never run PR code directly. `sandbox-run <cmd>` asks the sandbox API for a sandbox Job on the same image that copies the worktree (plus the run's `node_modules`) into a size-limited `emptyDir` (`cluster.sandbox_worktree_size`), so PR code never writes to the PVC; mounts no Secrets and no service account token; is denied all egress by NetworkPolicy; and runs non-root with CPU, memory, and time limits.
- **Dependencies (deps Job).** Before a run's first sandbox, one deps Job (same image, no Secrets, no service account token) works on an `emptyDir` copy of the worktree, and its only read/write PVC mount is the run's own cache, `cache/runs/<run_id>/`. Nothing from the PR executes, and the PR can't configure the tools:
  - Go: `go mod download` through `proxy.golang.org` only (no direct VCS fetches, no toolchain downloads), with `GOFLAGS`, `GOPRIVATE`, `GONOPROXY`, `GONOSUMDB`, and `GOINSECURE` empty, `GOSUMDB=sum.golang.org`, `GOWORK=off`, and `GOENV=off`.
  - npm: every `.npmrc` in the copy is deleted, npm's user and global config point at empty files, and the registry is `registry.npmjs.org`. In each dir with a `package.json`, `npm ci --ignore-scripts` runs only when there is a lockfile and every entry of every lockfile npm reads there (`npm-shrinkwrap.json` and `package-lock.json`) resolves to that registry; otherwise the project is skipped, and the sandbox output says so.
  - Its NetworkPolicy allows only DNS and HTTPS to `DEPS_EGRESS_CIDRS`.
- **Per-run caches.** No cache is shared between runs, so one PR can't plant modules or packages for another. The run's agent and sandboxes mount its cache read-only, sandboxes build offline with `GOPROXY=off`, and the cache is deleted when the run finishes.
- **Run pods** mount only their worktree and run dir read/write, and the repo mirror and their pinned agents ConfigMap read-only; never the database, a dependency cache, or other subjects' worktrees. The GitHub adapter fetches the mirrors; the run only clones from its read-only mirror.
- **Adapter pods** (3.5) hold only their connection's Secrets and token, no service account token, and of the PVC only their own directory, their build cache, and for GitHub the run dirs read-only. Their NetworkPolicy admits only the controller, to 8090, and lets them reach only DNS, the controller's host API, and HTTPS (`DEPS_EGRESS_CIDRS` for the module proxy, `ADAPTER_EGRESS_CIDRS` for their outside systems, any address unless set). Their code comes only from a ConfigMap rendered from this repo and applied to the namespace.
- **LiteLLM sidecar.** The LiteLLM key is not in the agent container at all. Each run pod runs `jingles-llm-proxy` as a native sidecar with the key in its own env; it listens on `127.0.0.1:4000` and forwards only `POST /v1/messages` and `/v1/messages/count_tokens` to LiteLLM, drops any client `Authorization` or `x-api-key` and sets its own, caps request bodies, and streams responses back; anything else is a 404. A prompt-injected agent can use the model but can't read or leak the key. Native sidecars need Kubernetes 1.29+.
- **Supply chain.** Every GitHub Actions step is pinned to a full commit SHA (with the version in a comment), and the deploy pins the image to a full commit sha tag or digest (configure rejects `:main` and `:latest`), so neither a moved tag nor a new push changes what runs.
- **Egress.** Run pods reach only DNS, the controller's two ports, and LiteLLM; no GitHub, no package registries. Adapter pods reach DNS, the host API, and HTTPS.
- **DNS exfiltration (accepted risk).** Run and deps pods can resolve names, so a prompt-injected agent could leak what it can read through DNS queries. Accepted unless the cluster has an egress proxy, in which case their egress should go through it and DNS can be limited to cluster names.
- **Prompt injection.** PR content, CI logs, and issues are untrusted input, and the agent acts as me. Mitigations: agents hold no GitHub token, and every call is checked against the grant and scope before it reaches GitHub (in `manual` mode a review is only my pending review until I submit it); markers are stripped from what agents send and only api-proxy writes them, so agent text can't forge one; an injected request at worst resolves Jingles' own thread, adds a `+1`, rewrites my PR's description, files one issue linking my PR, or approves a PR every condition of `when-green` allows; the assigner's only possible write is a review request for me; the CI approver's hard rules send CI changes, hidden content, and new accounts to me before the model sees anything, its model can only approve or escalate, and in `suggest` mode it writes nothing; the issue agents' comments mention at most 3 people, they reopen only what Jingles closed, and assign anyone but me, or an issue's author to their own unowned issue, only on their own 👍, ❤️, or reply to Jingles' ask; pushes are only fast-forwards of my own PRs' heads, or new `jingles/issue-<n>` branches, after the bundle and trailer checks.
- **GitHub tokens.** Fine-grained PATs with resource owner `inference-sim`, each limited to the watched repos. The write token (`jingles-github`): Metadata read; Contents, Pull requests, Issues, and Actions read and write; Organization members read; Workflows read and write only if a fix may touch `.github/workflows`. The read token (`jingles-github-read`), for agent reads and scope fetches: Metadata, Contents, Pull requests, Issues, and Actions read, and Organization members read. Optional: a public-repositories read-only token for reads beyond the watched repos, and the alert issue's token. Only the pod of the connection each belongs to holds it. Blast radius: a wrong grant, a wrong scope, or an engine bug in api-proxy can do anything the write token allows in the watched repos, as me: push to unprotected branches, delete branches and tags, merge, approve, close, and cancel or dispatch workflows. Without Administration it cannot change settings, branch protection, collaborators, webhooks, or secrets, and no token reaches repos outside its selection. What keeps the rest out of reach is the engine: default deny, subject binding, counts, scopes, protected `main`, and the audit log. Set an expiry and rotate.
- **No inbound surface.** No Route, no OAuth proxy, no status page. The controller listens only on `/healthz` (8080, which serves nothing else) for the kubelet probes, the sandbox API (8081), api-proxy (8082), and the host API (8083), which adapter pods call with their connection's token; its ingress NetworkPolicy admits only run pods to 8081 and 8082, and only adapter pods to 8083. Adapter pods listen on 8090 for the controller alone, and on 8091 for their probes.
- **Protect `main`.** `main` requires a pull request with an approving review (no direct pushes, no force pushes, admins included), since what is on `main` is what the next deploy applies.
- **Secrets** (`jingles-github`, `jingles-github-read`, `jingles-github-public`, `jingles-litellm`, and the alerts connection's `jingles-slack-alerts` or `jingles-github-alerts`) live in namespace Secrets. Each connection's adapter pod has its own, and the controller only `jingles-litellm` and the adapter tokens; run pods get the LiteLLM key in the sidecar only and their own per-run token Secret, which the controller creates for the run and deletes after it; sandbox and deps Jobs get none.

## 9. Configuration

`config.yaml` (ConfigMap `jingles-config`) is three layers merged by `make engine-deploy-config`:

- [`deploy/settings.yaml`](deploy/settings.yaml): the settings nothing per install changes: the engine's (models, `commit`, `limits`, `alerts`, retention, and the cluster wiring), the GitHub connection's (`posting`, `review`), and the agents' (`agent_settings`: `fixer`, `assigner`, `ci_rerunner`, `ci_approver`, `issues`).
- `deploy/jingles.env` (from [`jingles.env.example`](deploy/jingles.env.example), gitignored; each adapter's `deploy.yaml` says what it renders for that adapter): every per-install value, secrets included: namespace, the controller and adapter runtime images, StorageClass, my login, repos, tokens, the LiteLLM address and key, `DEPS_EGRESS_CIDRS` and `ADAPTER_EGRESS_CIDRS`, time zone, posting mode, the CI approver's mode, issue backfill, the alert sink, and agents to keep off.
- [`config/agents/grants/`](config/agents/grants/): each agent's grant, the action vocabulary, and scopes.

The engine's own reference for every key is `engine/internal/config`. It types only the engine's settings. The agents' settings (`agent_settings`) are free-form: the engine never reads them, and CEL's `config` and a run's context see each at the top (`config.fixer.handle_ci_failures`), where a name the engine or a connection already uses is refused. A string that reads as a duration (`30m`, `3d`) is one. So a new agent setting is a line in `settings.yaml` and its use in an agent file or grant, never an engine change, and its defaults live in `settings.yaml` alone; what it may hold is for the agent's own CEL or script to check.

## 10. To verify

1. **Self review requests:** that `POST .../requested_reviewers` with my own login works from my token on a PR I didn't author (4.7).
2. **NetworkPolicy enforcement in `jchen`:** the sandbox depends on it; `engine/deploy/verify/` proves sandbox pods have no network and run pods no GitHub.
3. **Dismissing my own approval:** that `PUT .../reviews/{id}/dismissals` works from my token on the watched repos, whose branch protection may restrict who can dismiss reviews (4.6).
