# Design: new agents without controller changes

Adding an agent should mean adding its file to `config/agents/`, plus a config change that says what it may do with Jingles' tokens. The controller image and logic should not change for a new agent. Today every agent forces controller changes: `RunKind.REVIEWER` and `RunKind.FIXER` branch in about 40 places (17 in `statemachine.py`), and each agent has its own output file, posting code, and permission rules.

This was built as a Go rewrite of the whole controller, the engine in `engine/`, which is now the controller. It was written before the rewrite, so "today" below means the Python controller it replaced, which is gone since [#44](https://github.com/jgchn/jingles/issues/44); its code, the files named here, is at [`4c6369e`](https://github.com/jgchn/jingles/tree/4c6369e).

## Decisions so far

| Question | Decision |
|---|---|
| Goal | A new agent is at most three things: its `.md` file, a config change (grants, and the service and its secrets if new), and one code file for what it does when that is not an LLM's job (Part 6). Never a controller image change. Where this holds and where it does not is in Part 5. |
| Language and shape | A Go rewrite in its own folder, in one PR limited to parity plus the `script` runtime; deployed, then the Python controller deleted once it worked. Everything else in Part 6 ships after. |
| What survives | Only the generic Go controller, the agent files, per-agent code files (`verify:` scripts and `script` agents), and config. Every agent-specific Python module goes; what an agent needs is re-expressed as its agent file, grant, scopes, and for the assigner and CI approver a code file (Part 2). |
| Cutover (done) | Straight replace: the Python Deployment scaled to zero and the Go one started. It rebuilds key state from markers on GitHub before acting, and runs its first day in `manual` posting mode before switching to `auto` (Order and size). |
| Alerts and Slack | A minimal built-in alert sink in the engine (a Slack workflow webhook, or a comment on a GitHub issue) for alerts and pings only: ready, blocked, rejected, and the CI approver's "Needs your look". Chime's Python went with the rest; the full Slack bot (digest, commands) is a later agent (Part 6). |
| Control issue | Dropped in the rewrite. `/pause`, `/resume`, `/rereview`, and `/approveci` come back later as Slack bot commands; until then, `kubectl` and config changes. |
| State with no trace on GitHub | Imported once at cutover, by a one-time importer since removed: assigner `skip` decisions and CI approver decisions (`assignments`, `ci_approvals`) from the Python database. |
| Stale-approval dismissal | An end action the agent file declares (`do: github.dismiss_stale_approvals` on the reviewer's CONTINUE and REJECT ends) and the grant allows (`pr.review.dismiss`): Jingles' own approvals of older heads are dismissed, posted review or not. |
| Script agent language | Any language the agent's image provides. The assigner and CI approver are ported as Python scripts first; rewriting them later is optional. |
| Where agents and permissions live | Both in ConfigMaps on the cluster, under one gate: agent files in hash-named, immutable ConfigMaps built from `config/agents/` on deploy, grants in `config.yaml` (Part 2, Part 3). Not synced from the public repo. |
| Permission granularity | Finer than GitHub's read and write: per action, bound to the run's subject, with scopes and per-run counts (Part 3). |
| Controller's token | Broad, but not admin; its blast radius is stated in Part 3. |
| How actions reach GitHub | `api-proxy`, one GitHub-shaped proxy running centrally next to the controller; agent pods reach it with their per-run token and never hold a GitHub token (Part 4). |
| Push | Today's controller-side bundle push with today's checks, as one built-in engine action (`pr.push`), plus a create-ref variant for a new branch (Part 4). |
| Assigner and CI approver | `runtime: script` agents: their deterministic hard rules stay code and run before any model call, which comes after them and cannot override them (Part 2). |

## Why: what two agents cost today

[jgchn/jingles#37](https://github.com/jgchn/jingles/pull/37) added the issue reviewer and issue implementer (merged 2026-12-04): 34 files, about 3,100 lines. Only 2 of those files are the agents themselves.

| Files in #37 | Lines added | What they do | Under this design |
|---|---|---|---|
| `config/agents/issue-reviewer.md`, `issue-implementer.md` | 189 | The agents | Same 2 files, with frontmatter |
| `config.example.yaml`, `deploy/base/jingles-config.yaml`, `deploy/jingles.env.example` | 23 | Settings | One grant per agent in `config.yaml` |
| `issues.py` | 388 | Watching issues | A watch in each agent file over the engine's issue snapshot |
| `issue_actions.py`, `github.py`, `fixing.py` | 526 | Acting on GitHub: comments, labels, assignment, closing, a new branch and draft PR | New actions and scopes in config, enforced by `api-proxy`; the new branch is the built-in push's create-ref variant |
| `types.py`, `db.py` | 546 | Output schemas and per-agent state | Nothing: no per-agent output, generic run state |
| `jobs/gh_get.py`, `jobs/git_ro.py`, `jobs/permissions.py`, `jobs/__init__.py` | 156 | New read paths, git subcommands, tools, env vars | Read actions in config; tools from frontmatter |
| `jobs/launcher.py`, `jobs/agent_run.py`, `jobs/claude_config.py`, `poller.py`, `controller.py`, `config.py` | 223 | Registering and wiring the new kinds | Nothing: discovery from the agent files |
| `config/agents/cluster-prompt.md` | 6 | Telling agents about `$TRIAGE_OUT` and friends | Nothing: the grant is rendered into the prompt |
| `chime/digest.py` | 17 | Slack digest entries | Out of scope |
| `pyproject.toml` | 1 | Packaging | Nothing |
| 6 test files | 951 | Testing the above | Scope tests for every new scope |
| 4 docs | 62 | Documenting the above | The agent files document themselves |

Under this design the same change is the 2 agent files, two grants, the new actions (`issue.close`, `issue.assign`, `issue.label`, `issue.create`, `pr.create` as a draft), the new scopes (`consented`, and `stale`, which has to be defined: no activity for a configured time, say, and no linked open PR), and scope tests that run the CEL against recorded GitHub responses. That is roughly 6 to 10 files and a few hundred lines of config and tests, none of it controller code, and the create-ref push is already in the engine, because #37 is merged and so part of parity.

## Part 1: what ties an agent to the controller today

For each agent, the controller hardcodes:

1. **When it runs:** triggers in `statemachine.py`, the CI hold, the reviewer to fixer loop.
2. **What it may do in its pod:** tools and writable paths (`jobs/permissions.py`), `jingles-git` subcommands (`jobs/git_ro.py`), read paths (`jobs/gh_get.py`).
3. **What its output means:** `$REVIEW_OUT` becomes a review, resolves, reactions, and an approval (`reviewing.py`, `posting.py`); `$FIX_OUT` becomes a push and replies (`fixing.py`).
4. **How it ends:** the `VERDICT` or `STATUS` line, which the state machine reads to decide what comes next.

Items 1, 2, and 4 become declarations in the agent file (Part 2). Item 3 is the permission story (Parts 3 and 4).

## Part 2: the generic engine

### Agent files

- **Where they come from.** The renderer (`engine/deploy/configure`) copies `config/agents/` into the generated overlay, and a `configMapGenerator` builds one immutable ConfigMap from it, with a content hash in its name and a label. Per-generator `options` rather than kustomization-wide `generatorOptions`, because `jingles-config` must stay mutable and unhashed:

  ```yaml
  configMapGenerator:
    - name: jingles-agents
      files:
        - agents/CLAUDE.md
        - agents/cluster-prompt.md
        - agents/pr-reviewer.md
        - agents/pr-fixer.md
        - agents/pr-assigner.md
        - agents/pr-ci-approver.md
        - agents/assigner.py
        - agents/ci_approver.py
      options:
        immutable: true
        labels:
          jingles.io/agents: "true"
        annotations:
          jingles.io/source-commit: COMMIT   # the renderer fills in the commit it was built from
  ```

- **Discovery.** The controller lists and watches ConfigMaps labeled `jingles.io/agents` (its Role gains `get`, `list`, `watch`, and `delete` on `configmaps`). The newest one that validates becomes current; one that fails keeps the last good one current, with one alert. Each run pins one ConfigMap by name when it is queued, and its pod mounts that ConfigMap, which is immutable, so nothing changes under a running agent. Retention: the controller keeps the newest 5 plus every one a queued or running run pins, and deletes the rest itself. `kubectl apply --prune` must not cover this label, since it would delete pinned versions.
- **Validation.** Every file whose frontmatter has `kind: agent` is an agent. Files without frontmatter are criteria (gate and judge criteria, shared prompt parts). Each agent name must be defined by exactly one file; a duplicate disables every file claiming it, with an alert. `pr-assigner.md` and `pr-ci-approver.md` have no frontmatter today, so they gain it (`kind: agent`, `runtime: script`, `run:`), and their bodies stay the criteria their scripts send to the model; without it, discovery would skip them. An invalid agent is disabled with an alert; the others keep running. An agent with no grant (Part 3) stays disabled. Engine keys (`source`, `hold`, `ends`, and so on) are removed before the file is installed for `claude --agent`.
- **Grants reload in place.** `jingles-config` is mounted as a directory at `/etc/jingles` (no `subPath`), so the kubelet replaces `config.yaml` in place after an apply. The Go controller watches the file and reloads it; a config that fails validation keeps the last good one, with one alert. No restart.

### What is enforced where

| What | Declared in | Enforced by |
|---|---|---|
| Tools | Agent frontmatter `tools:` | The engine renders `settings.json` allow rules from a fixed table in code per tool (Write only to the run dir; Edit only with `checkout: write`, never `.git`); a tool outside the table disables the agent; claude runs `dontAsk` |
| Runtime image | `images:` in `config.yaml`; the agent file names a key | The engine, at pod creation; no image reference comes from an agent file |
| Which subjects an agent may act on | The grant's `subjects:` (CEL), for example `subject.author == me` for the fixer (today's `fixer.authors`) | The engine before starting a run, and `api-proxy` on every call; the watch only narrows what is fetched |
| Which agent a pod is | Nothing the pod says | The per-run token, which maps to one run: agent, subject, pinned ConfigMap, grant |
| Reads and writes | The grant's `read:` and `act:` | `api-proxy` (Part 4); `jingles-gh-get` becomes a client of it |

### Watching and change detection

- **Sources.** An agent's `source:` names a connection (only `github` for now), a subject kind, and how often to look: `source: { connection: github, kind: pr, every: 1m }`, plus `ignore_checks:` and `closed_within:` for GitHub. Unknown keys fail the file at load.
- **The schedule source.** Built in, so it has no connection in `config.yaml` and no grant entry: `source: { schedule: "0 8 * * *", tz: America/New_York, catch_up: 3h }`. `schedule:` is a 5-field cron, `tz:` an IANA zone (required; `EST` and the like are refused, as they ignore daylight saving), `catch_up:` how late a slot may still run (default `1h`, at least `every:`, at most `7d`), and `every:` how often the engine looks (default `1m`). Each due slot is a subject, `schedule/slot/<agent>@<local time>` such as `schedule/slot/daily-digest@2026-12-05T08:00`, whose `version` is that local time; CEL sees `agent`, `slot` (a timestamp), `tz`, `version`, `state`, and `closed_at`. Each look reports the most recent slot within `catch_up:`, and its first sight queues the run (the agent takes no `triggers:` or `first_sight:`); whether it ran is read from the store, so a 5s loop or a restart runs it once. Only the newest missed slot runs after downtime, and a slot older than `catch_up:` is skipped. The window decides only whether a slot is queued: once it has a run, the slot stays open until that run and its retries are final (a run the global cap holds past the window still starts), then closes, so retention forgets it. The key leaves out the UTC offset, so the hour that repeats when clocks fall back runs once, and a time that spring-forward skips does not run that day. Every grant entry of a schedule agent is off its subject's connection, so reads need `target: repo` and writes a scope that names its target, unless the action names its target itself (`slack.post` its webhooks, the `jingles` API's reads the engine's own data). `daily-digest` (Part 6) is the worked example.
- **Subjects.** The engine has built-in snapshots for the subjects that exist today, `pr` and `issue`: `version` (a PR's head commit; an issue has none), state, draft, author, base, `mergeable`, CI state, review requests, and human activity. CI state is computed as DESIGN 4.3 does (newest check run per name per suite, superseded Actions runs left out, held `pull_request` runs as `awaiting_approval`, which needs the REST Actions runs endpoint), minus the agent's `ignore_checks`. `requested_ever` reads the timeline's review request events for me or my teams (Organization members read, refreshed daily), so "requested at any point" survives GitHub dropping me from pending reviewers. Later subject kinds can be a GraphQL query with an `item:` path.
- **Cost.** The watch is per repo: the engine runs it once for each repo in the grant's `repos:` (default: the connection's `repos`) and binds `{repo}` (and `$owner`, `$repo` for GraphQL). The cheap signal is the REST list (`GET /repos/{repo}/pulls?state=open&sort=updated`), ETag-cached so a 304 is free as in DESIGN 3.1; only subjects whose list entry changed, or that are held, are re-snapshotted. GraphQL has no ETag or 304, and its point cost grows with agents, repos, and nested connections, so a GraphQL watch is charged against a per-agent points budget, and the engine records each query's `rateLimit.cost`. Agents watching the same subject kind share one snapshot per cycle.
- **Marker-aware triggers.** `triggers:` are named CEL expressions over `old` and `new` snapshots, plus `ends`, each agent's last successful run on the subject as `{end, version}`, so one agent can follow another's verdict. `activity_at` counts only comments and reviews without a Jingles marker, so an agent's own comment, which bumps `updatedAt`, never triggers anything. CI finishing does not change `updatedAt` either, which is why held subjects are re-snapshotted every cycle.
- **Closed subjects.** A watch sees open subjects only, unless it sets `closed_within:` (say `14d`, for the issue reviewer's reopen requests): then the engine also lists subjects closed within that window, and the agent's triggers run on them (snapshots carry `closed_at`, and an issue's `closed_by`). A subject first seen closed gets a baseline only.
- **First sight.** A subject the engine has not seen gets a baseline, not a run, unless the agent's `first_sight:` expression holds (for the reviewer: the version differs from `last_version`, the head of its last marked review). After a restart this keeps the engine from re-running everything. `watched_since` (when this agent first listed this repo, kept across restarts) lets `first_sight:` still run on what is new, such as an issue opened after the agent started watching, and a `first_sight` listed in `hold.for` starts a hold, so an ask found open waits for its answer.
- **Loop limits, built in.** At most `rounds:` runs of an agent per subject (5 for the fixer) until a person wakes the subject (a push, an unmarked comment, a review request; CI failures and conflicts alone do not reset it), then the agent's `stuck:` end. A run whose result says to hand off but that made no successful write and no push also ends `stuck:` (today's "`CONTINUE` with nothing done becomes `BLOCKED`"). A subject with no human activity for 48h goes dormant until it changes; a dormant subject keeps its hold (acks stop), so a review held for CI still runs when CI goes green.
- **Holds.** `hold:` delays a run that some triggers start until a CEL predicate holds, re-polled each cycle; it is a trigger-time hold, never a held action. A new version restarts the hold (`held_for` resets), so a burst of pushes gets one run. Triggers not listed in `hold.for` skip it. While held, `hold.ack` reacts once to a comment matching its pattern. In `manual` mode the ack is skipped like every other action.

### Runs and how they end

- **Run.** Today's pod: `claude --agent <name>`, with a checkout only when the agent asks for one (`checkout: read` or `write`) and the sandbox only when it lists that tool. The engine writes `$JINGLES_RUN_CONTEXT`: the subject, the trigger, `last_version` (the subject's version at this agent's last successful run, which replaces `review-context.json`'s `last_reviewed_sha`), the rendered grant, the settings of `config.yaml` (what CEL sees as `config`, durations in seconds), so a script reads them there and parses no YAML, and the audit entries of an earlier run on this head that a crash cut short, so a rerun knows what is already done.
- **Ends.** The agent file names its result line (`VERDICT`, `STATUS`) and maps each end state to what follows: `next:` hands the subject to another agent, `ping:` sends one alert per version through the alert sink, `if:` limits either when the run ends, and `until:` holds the ping back until it is true on the same version (green CI, say), dropping it if the version moves on or the subject closes. `do:` names an end action, carried out on every run that ends in that state whatever `if:` says; the file fails at load when the action is unknown or does not fit the source, and deploy fails when the grant does not list the action's grant entry (`github.dismiss_stale_approvals` needs `pr.review.dismiss`). A missing or unknown line fails the run with an alert. `next:` is the reviewer to fixer loop: the next agent runs on the same subject (one active run per subject keeps them serial), and its own hold applies, so the review after a fixer push waits for green CI. A fixer `DONE` while a review is held leaves that hold in place.
- **Retries.** A run that fails (a nonzero exit, no or an invalid result line, a timeout) is run again on the same subject, head, and trigger after 5, 15, and 45 minutes, then, for a script agent, hourly while its head is unchanged and its subject open (alerting at most once a day), and for a `claude` agent not again until a trigger fires, since each try costs a model run. Each failure alerts. A rerun uses no round and asks no gate, and a newer run, a new head, or a closed subject ends the retries. A script exits nonzero to mean "decide later" (the model is down).
- **Gate.** Optional: one cheap LLM call with no tools against a criteria file, given the subject snapshot, so a pod starts only when the gate says the subject needs attention. A gate filters; it never replaces hard rules that code must keep.
- **Shared policy.** One active run per subject, the global cap (16), the 60 minute timeout, config pinning, pause, quiet hours for pings, an audit log of every call. None of it depends on what the agent does.
- **Retention.** Once a day (the last pass is recorded in the store, so restarts do not repeat it), beside the hourly ConfigMap prune: run dirs and their transcripts go 30 days after the run, audit entries after 90 days (unsettled ones stay for startup to settle), a closed subject's snapshots once it closed longer than the longest `closed_within` (its `last_version` and rounds stay), and its pings and agents' state 90 days after the close. Runs rows stay. Nothing of a queued or running run is touched. The windows are `retention:` in `config.yaml`, and the store runs `auto_vacuum=INCREMENTAL`, so freed pages go back to the volume.

The reviewer, as it would be declared:

```yaml
---
kind: agent
name: pr-reviewer
description: "Reviews a GitHub PR on the Jingles cluster and posts what the author must act on as one review. Ends with a VERDICT line."
model: inherit
tools: Bash, Read, Grep, Glob, Write
checkout: read
source:
  connection: github
  kind: pr
  every: 1m
  ignore_checks: review.ignore_checks    # a key of config.yaml
triggers:
  new_code: old.version != new.version || old.state != new.state || old.draft != new.draft
  requested: new.last_requested_at > old.last_requested_at
  human: new.activity_at > old.activity_at
first_sight: new.version != last_version
hold:
  for: [new_code, first_sight]
  until: >
    new.ci.state == "success" ||
    (new.ci.state == "none" && held_for >= duration("5m"))
  ack:
    match: '(?i)\b(ptal|re-?review|take another look)\b'
    reaction: eyes
result_line: VERDICT
ends:
  CONTINUE: { next: pr-fixer, if: subject.author == me, do: github.dismiss_stale_approvals }
  READY:
    ping: ready
    if: subject.author == me
    until: new.ci.state in ["success", "none"] && new.mergeable == "MERGEABLE"
  REJECT: { ping: rejected, if: subject.author == me, do: github.dismiss_stale_approvals }
  CLOSED: {}
---
```

`awaiting_approval` is neither `success` nor `none`, so held CI keeps the hold shut. The `ready` ping keeps today's rule (my PR, green and mergeable after a READY review) in the agent file: `if:` picks my PR when the run ends, and `until:` waits for green CI and no conflict, so the engine has no rule of its own for any ping kind.

### Assigner and CI approver: script agents

Both keep their hard rules as code. Each becomes a `runtime: script` agent: a code file (`assigner.py`, `ci_approver.py`, in a language the runtime image provides) that the engine runs per candidate, with the repo mirror mounted read-only, reads through `api-proxy`, the LLM through the same sidecar agent pods use, and a state API through `api-proxy` (`state.read`, `state.write`, its own decisions table keyed by subject and head, replacing `assignments` and `ci_approvals`, plus records of its own keyed by a name alone, `GET`/`PUT /state?key=<name>`, for what spans PRs: the assigner's commit email cache, the CI approver's "CI approved before for this author"). The script gathers evidence, applies the hard rules in DESIGN 4.7 and 4.8 in order, and calls the model with its criteria file only when no rule matched; the model's answer can only choose between the outcomes the rules left open, so an escalation by rule can never become an approval. Its writes are still grants: the assigner gets `pr.review.request: me-once` (reviewers exactly `[me]`, never requested before), the CI approver `actions.runs.approve: held-at-head` in `auto` mode and no write at all in `suggest` mode, where its "Needs your look" and "Looks safe" go through the alert sink.

## Part 3: permissions

### Agents never hold a GitHub token

The agent pod holds only its per-run token, which `api-proxy` and the sandbox API accept; the model never sees even that (it sits in a 0400 file that `jingles-gh-get`, `jingles-gh`, `jingles-push`, and `sandbox-run` read). Reads go through `api-proxy` too, so the read token leaves agent pods, and their egress no longer needs GitHub. An agent's permissions therefore say what may be done **on its behalf** with Jingles' tokens, not what a token of its own can do.

### Granted in the config, per action, with scopes

The tokens grant more than any one agent should use, and GitHub's permissions are too coarse to narrow them: `pull_requests: write` covers resolving a thread, but also approving, editing the title, and requesting changes. So each agent's grant in `config.yaml` selects a subset, as `resource.action`, optionally narrowed by a scope that is checked before each call. A grant is grouped by connection (a configured use of an adapter, under `connections:`), since one agent may use several and each adapter sees only its own part. An entry is an action, `action: scope`, or `action: {scope, max, target}`:

```yaml
agents:
  pr-reviewer:
    github:
      subjects: subject.author == me || subject.requested_ever
      read: [pr.read, pr.files.read, pr.comments.read, pr.reviews.read, checks.read, code.read]
      act:
        - pr.review: { max: 1 }
        - pr.thread.resolve: own          # only threads Jingles started
        - pr.reaction.add: reactable      # people's replies in those threads, other reviewers' comments
        - pr.approve: { scope: when-green, max: 1 }
        - pr.review.dismiss: own-approval
  pr-fixer:
    github:
      subjects: subject.author == me
      read: [pr.read, pr.comments.read, pr.reviews.read, checks.read, actions.logs.read, code.read]
      act:
        - pr.push                         # built-in: fast-forward of the PR head only (Part 4)
        - pr.comment.reply
        - pr.comment: { max: 1 }
        - actions.rerun: { scope: once, max: 1 }
```

- **Bound to the subject.** Every action is implicitly scoped to the run's subject: the repo and number in the path, or the PR or issue a node id resolves to, must be the run's. Only a grant entry with `target: repo` (say, `issue.create`, or a read of another issue by number) may reach elsewhere in the subject's repo. A read action marked `token: public` in `actions:` goes out with the public token to repos outside the watched ones, any number in them, and never to a watched repo; no write reaches another repo. Read entries take `target` and `max`, never a scope.
- **Off the subject's connection, the reach is declared.** An action is bound to the subject only on the subject's own connection (its origin, the agent file's `source.connection`). A grant on any other connection has no subject to bind to, so each read there needs `target: repo` (the connection's repos; a grant-level `target:` is its entries' default) and each write a scope that names its `target:`; otherwise the agent fails to load. Only the source's connection has `subjects:`.
- **Counted.** `max:` caps successful calls per run; without it the engine's default (20) applies.
- **Default deny.** A request no action matches, or more than one matches, is refused.

The grant is the single source of truth. The agent file does not repeat it; instead, the run's grant is rendered into `cluster-prompt.md`, so the agent knows what it may do without the two drifting apart.

Agent files and grants now sit behind the same gate: an apply to the `jchen` namespace. A merge to `jgchn/jingles` `main` alone changes nothing that runs, so branch protection on `main` is no longer the review gate for prompts; the deploy is. Grants still live apart from agent files, for a narrower reason: a prompt change cannot widen what an agent may do, because the engine refuses grant keys in an agent file, and a diff that widens permissions is a diff to `config.yaml` that is easy to see. It is a separation of concerns under one gate, not a second security boundary.

### The tokens

`api-proxy` holds the tokens; nothing else does. Fine-grained PATs have one resource owner, so the `inference-sim` tokens cannot write to `jgchn` repos.

| Token | Resource owner and repos | Permissions |
|---|---|---|
| Write (`jingles-github`) | `inference-sim`, watched repos | Below |
| Read (`jingles-github-read`) | `inference-sim`, watched repos | Metadata, Contents, Pull requests, Issues: read. Agent reads and scope fetches |
| Public read (optional) | Public repositories, read-only | For `token: public` reads beyond the watched repos (the issue agents' `public.read`); anonymous works at 60 requests an hour |
| `jgchn` (optional) | `jgchn`, `jgchn/jingles` | Issues write, only if the alert sink comments on a GitHub issue there |

The write token covers the union of the vocabulary, not admin:

| Permission | Needed for | Also allows |
|---|---|---|
| Metadata: read | Every PAT | |
| Contents: write | `pr.push`, the create-ref push | Pushing to any unprotected branch, deleting branches and tags, creating releases; with Pull requests write, merging |
| Pull requests: write | Reviews, approvals, dismissals, resolves, replies, review requests | Approving or requesting changes on any PR, editing titles and bodies, closing PRs |
| Issues: write | Conversation comments (also on PRs), labels, assignment, closing | Editing, closing, and locking any issue or PR conversation |
| Actions: write | `actions.rerun`, approving held runs | Canceling and deleting runs and logs, dispatching workflows |
| Workflows: write | Only if a fix may touch `.github/workflows` | Changing what CI runs on pushes to the repo |
| Organization members: read | Team review requests | |
| Discussions: write | Discussion agents, later | |

Fine-grained PATs have no Checks permission, and the check suite rerequest endpoint is App-only, so reruns use the Actions endpoints (`POST /repos/{o}/{r}/actions/runs/{id}/rerun-failed-jobs`), and the action is `actions.rerun`, not `checks.rerun`.

Blast radius, honestly: a wrong grant, a wrong scope, or an engine bug in `api-proxy` can do anything in the last two columns in the watched repos, as me: push to unprotected branches, delete branches and tags, merge, approve, close, and cancel or dispatch workflows. Without Administration it cannot change settings, branch protection, collaborators, webhooks, or secrets, and no token reaches repos outside its selection. What keeps the rest out of reach is the engine: default deny, subject binding, counts, scopes, protected `main`, and the audit log.

## Part 4: how an agent's actions reach GitHub

Since the agent never holds a write token, something with the token has to act for it. The question is whether that has to be the controller, through a Jingles-specific output file.

### Option A: controller delegation (today)

The agent writes a Jingles-specific file (`$REVIEW_OUT`, `$FIX_OUT`); after the run, the controller validates it and makes the calls.

- Validation sees the whole output at once, after the run.
- Every agent needs its own output schema and its own posting code. This is the coupling this design removes.
- The agent never learns whether an action was refused.

### Option B: a central, GitHub-shaped proxy

`api-proxy` runs next to the controller (a second container in its pod, on port 8082 of `jingles-controller-internal`; its NetworkPolicy admits agent and script pods only). It alone holds the tokens. Agent pods call GitHub's own API through it (`jingles-gh` for REST and GraphQL, `jingles-gh-get` for reads), authenticated with the per-run token the sandbox API already uses. The proxy looks up the run, its agent, subject, pinned config, and grant, classifies the request, runs its scope, and forwards it or answers 403 with the reason. Every call goes to one audit log.

- The contract between agent and controller becomes GitHub's API: no per-agent schema and no posting code.
- The agent sees refusals and can adapt in the same run.
- The write token never enters an agent pod, there is one audit point, and the proxy outlives any one pod, so it can settle calls a killed pod left behind.

What the engine does to every request, whatever the agent:

- **Classification.** On method, path, and body fields, not method and path alone: `POST /pulls/{n}/reviews` is `pr.review` with `event` absent or `COMMENT` and `pr.approve` with `APPROVE`; `PATCH /issues/{n}` is `issue.close` for `state`, `issue.edit` for `title` or `body`, and so on, so a body touching two is refused. An issue comment endpoint whose number is a PR is a `pr.comment` action. Node ids (`subjectId`, `threadId`, `pullRequestReviewId`) are resolved to their `__typename` and parent subject before matching. GraphQL is parsed: exactly one operation, one top-level field, no aliases; inline literals are moved into variables so scopes see one shape. A mutation goes up with a fixed result selection per mutation (the ids of what it made or changed), never the agent's, which GitHub would resolve with the write token from the result out to anything that token reads. Submitting a pending review (`submitPullRequestReview`, `POST .../reviews/{id}/events`) is no action: it takes no commit and could submit any pending review of mine, so an approval is only a new review with `commit_id`. A write takes no query string, where GitHub reads parameters no predicate saw.
- **Normalized inputs.** Scopes see `request` (action, repo, number, `node` with type and subject, `body`, `commit_id` from REST `commit_id` or GraphQL `commitOID`), `subject` (the snapshot at run start), `run` (id, agent, head at start, `pushed`), `me` (the owner's login), and `config` (values from `config.yaml`).
- **Markers.** Every body-bearing field the vocabulary declares (REST `body` and `comments[].body`, GraphQL `body` variables) has its HTML comments stripped until none are left, then the run's marker appended: `<!-- <agent> run=<id> call=<seq> sha=<head> -->`. The `<!-- pr-reviewer` and `<!-- pr-fixer` prefixes stay, so markers from before the rewrite are still recognized as Jingles' own. Change detection, `own`, stale-approval dismissal, and outcome-unknown dedupe all rest on this.
- **Idempotency.** The marker is the call's idempotency key. A create whose outcome is unknown (timeout, 5xx, a crash) is settled by looking for its marker on the subject, in an item I wrote (anyone can paste a marker), before any retry, at the time or at startup (today's `reconcile_posting`). A rerun after a killed pod gets the earlier run's audit entries in its context, and the proxy refuses a create whose normalized body this agent already posted on this subject at this head. Resolves, reactions, and run approvals are idempotent on GitHub already.
- **Posting modes.** Per PR from config (`manual` or `auto`, by author as today); issue subjects act in either mode, as today's issue agents do. In `manual` mode every action on a PR is refused except `pr.review`, which is forced to my pending review (no `event`). GitHub allows one pending review per user per PR: an older agent pending review (marker) is deleted and replaced, my own (no marker) is never touched, and the review is kept as a waiting draft the engine retries each cycle, which the agent is told. Each cycle the engine follows pending drafts by review id (today's `sync_drafts`): submitted means posted, with feedback for agent comments I deleted or edited (DESIGN 6.3); gone means discarded. A review GitHub refuses (400, 422) is reported to the agent and alerts once.
- **Approvals bind to the head.** `pr.approve` requires `commit_id`, and the scope checks it equals the run's head and the PR's current head, so GitHub binds the approval to that commit and a push between the check and the call cannot get approved.
- **Reads.** Read actions are in the same vocabulary, with the read token, which therefore needs Actions read and Organization members read too (`engine/deploy/README.md`, "Tokens"). A read is bound as a write is: by its path's repo and number, a GraphQL read by its declared node, a search by its one `repo:` qualifier (`org:`, `user:`, and `owner:` are refused), and a GraphQL `repository` root to the watched repos; a read that names no repo needs a grant entry with `target: repo`. A GraphQL read starts at `node` or `repository` and selects below it only allowlisted fields: scalars, connections that stay on the node (its comments, reviews, threads), and actors, which end at a login, so no field walks to another PR or repo. A read action may follow redirects to declared hosts (`actions.logs.read` redirects to Actions' blob storage, outside agent egress), with a size cap that keeps the last 64 KiB.
- **Agent input stays out of answers.** Refusals name the field that was wrong, never the agent's value, since the audit log keeps them. A request that carries the run's own token anywhere but its `Authorization` header is refused unsent, and the helpers read files only under the run dir and the worktree, never the token's.

**Push** is the one write that does not go to GitHub as the agent sent it. `jingles-push` writes a bundle of the commits HEAD gained into the run dir and asks `api-proxy` for the built-in `pr.push`, which runs today's checks in the controller: fetch into the mirror with fsck, the PR branch lives in the repo itself (not a fork), the PR head is still the run's starting head (or the head this run last pushed), the bundle ends at the reported commit and descends from that head, a fast-forward only, leased on that head so a force-push meanwhile fails it rather than being undone, and every new commit passes the trailer policy (prcheck X20). Then the controller pushes with the write token and answers the agent with the result, so replies saying what was fixed come after a push that landed. The create-ref variant (`repo.branch.create`, for the issue implementer) differs only in the ref: it must not exist yet, its name must match the grant's pattern, and the commits must descend from the default branch's tip. Git over the proxy is not offered, and no CEL scope can check a push: the new commits are not on GitHub until the push.

### Option C: a scoped token per agent

Each agent gets its own token (a GitHub App installation token minted per run with only the permissions it needs).

- No proxy and no delegation: the agent calls GitHub directly.
- Tokens can only be scoped as finely as GitHub's permissions, so the reviewer that can resolve threads can also approve. Scopes like `own` and `when-green` are lost.
- App tokens act as the App's bot, not as me, so reviews would no longer be mine.
- The write token sits in the model's environment, where a prompt injection in a PR can reach it.

### Recommendation

Option B, centrally. Delegation itself is needed, because only something holding the token can enforce finer limits than GitHub's, and the token must stay out of the model's reach. But delegation does not have to go through a Jingles-specific contract. With the proxy, the controller launches the pod with the agent's name and its pinned config, and the proxy enforces the agent's grant. The controller no longer knows what any agent does, except for the two hardened built-ins: the push and review delivery.

## Part 5: what a new agent costs

The proxy's checks are code, but generic code: it knows how to check a permission, not what any agent does. One image runs the controller, `api-proxy`, the agent pod, and its sidecars, so any proxy code change is an image change. To keep those rare, the parts that grow with new agents are data, in `config.yaml` beside the grants:

- **The vocabulary** (each connection's `actions:`): each `resource.action` lists the REST method, path, and body predicate, or the GraphQL mutation and the node types it takes, plus its body fields.
- **Scopes** (each connection's `scopes:`): read-only fetches (GraphQL queries, REST `GET`s, the subject snapshot, the audit log) plus a CEL expression over their results and the request. CEL is the expression language Kubernetes uses for `ValidatingAdmissionPolicy`, the same move Kubernetes made from admission webhook code to policy as config. It is side-effect free and always terminates, so a policy can refuse a call but never make one. A fetch may `paginate:` connections (all pages up to 10; more refuses), `retry_while:` an expression (`mergeable` is computed lazily); a missing field is null, and an expression error refuses. The GitHub adapter adds one function, `marked(comment)`: true when the comment is mine and its body, or its review's body, ends with a Jingles marker line; null is false. Since Jingles posts as me, the author alone cannot tell its comments from mine; the marker can, and only the proxy writes markers.

```yaml
connections:
  github:
    actions:
      pr.review:
        rest:
          - { method: POST, path: "/repos/{repo}/pulls/{number}/reviews", when: '!has(request.body.event) || request.body.event == "COMMENT"' }
        body_fields: [body, "comments[].body"]
        builtin: review-delivery
      pr.approve:
        rest:
          - { method: POST, path: "/repos/{repo}/pulls/{number}/reviews", when: 'request.body.event == "APPROVE"', require: [commit_id] }
        body_fields: [body, "comments[].body"]
        builtin: review-delivery
      pr.thread.resolve:
        graphql:
          - { mutation: resolveReviewThread, node: { threadId: PullRequestReviewThread } }
    scopes:
      own:                    # pr.thread.resolve: own
        fetch:
          thread:
            graphql: |
              query($id:ID!){ node(id:$id){ ... on PullRequestReviewThread {
                comments(first:1){ nodes { author { login } body pullRequestReview { body } } } } } }
            vars: { id: request.node.id }
        allow: thread.comments.nodes.size() == 1 && marked(thread.comments.nodes[0])
      when-green:             # pr.approve: when-green
        fetch:
          pr:
            graphql: |
              query($id:ID!){ node(id:$id){ ... on PullRequest {
                headRefOid mergeable author { login }
                reviewThreads(first:100){ pageInfo { hasNextPage endCursor }
                  nodes { isResolved comments(first:1){ nodes { author { login } body pullRequestReview { body } } } } }
                reviews(first:100, states:[APPROVED]){ pageInfo { hasNextPage endCursor }
                  nodes { author { login } body commit { oid } } } } } }
            vars: { id: subject.node_id }
            paginate: [reviewThreads, reviews]
            retry_while: { expr: 'pr.mergeable == "UNKNOWN"', times: 3, every: 2s }
          ci: { snapshot: ci, ignore_checks: review.ignore_checks }
        allow: >
          config.review.approve && pr.author.login != me &&
          request.commit_id == run.head_sha && pr.headRefOid == run.head_sha &&
          ci.state in ["success", "none"] && pr.mergeable == "MERGEABLE" &&
          pr.reviewThreads.nodes.all(t, t.isResolved || !marked(t.comments.nodes[0]) ||
            t.comments.nodes[0].body.matches('(?i)^\\s*\\**\\s*nit\\b')) &&
          !pr.reviews.nodes.exists(r, marked(r) && r.commit.oid == pr.headRefOid)
```

`when-green` keeps today's rules: `review.approve` on, not my PR, CI green or absent (no checks is `none`; held runs are `awaiting_approval`, which fails), `mergeable` retried while `UNKNOWN`, no open Jingles thread except a nit (this run's resolves already happened through the proxy), and no Jingles approval of this head yet. Every page of threads and reviews is read, not the first 100.

Not code inside the proxy. Loading Python (or any plugin) from a ConfigMap into the proxy would also avoid an image change, but that code would run next to the write token: whoever can edit the ConfigMap gets arbitrary code with Jingles' write access. Code from config runs only where it cannot reach a token: `verify:` below and `script` agents.

| A new agent needs | Change |
|---|---|
| Only existing actions and scopes | Its agent file and its grant |
| A new action (`discussion.comment` is `addDiscussionComment`) | Its agent file, its grant, and the action in `actions:` |
| A new scope that GitHub's API can answer | Its agent file, its grant, and the scope in `scopes:`, with tests |
| A check that needs real code (git ancestry on the mirror, parsing) | Its agent file, its grant, and a `verify:` scope with its script |
| A check that needs judgment (is this reply a yes?) | Its agent file, its grant, and a `judge:` scope with its criteria file |
| Deterministic rules and its own state (the assigner, the CI approver) | A `runtime: script` agent file, its code file, and its grant |

For checks CEL cannot express, a scope can hand off to one of two kinds of checker, the way Kubernetes admission hands off to a webhook when policy is not enough:

- **`verify:`** runs a script in a sandbox pod: the run's mirror mounted read-only, no network (the sandbox NetworkPolicy), no token, no service account. Its inputs are declared with a shape (`sha` is 40 hex characters, `int`, `login`) and passed as env vars only after they match, so no value can start with `-` and turn into a git option. Its exit code is the answer, so the worst a wrong or malicious script can do is give a wrong yes or no, like a wrong CEL expression. A Job per call adds seconds, so the engine keeps a small warm pool of verify pods, each used once.
- **`judge:`** is one LLM call with no tools against a criteria file. It runs only after `allow:` holds, so it can narrow a CEL decision but never stand alone, and it sees only text the CEL selected.

```yaml
connections:
  github:
    scopes:
      descends-from-base:
        inputs: { base: sha, new: sha }
        verify:
          image: sandbox
          script: |
            git -C /mirror merge-base --is-ancestor "$BASE" "$NEW"
      consented:              # issue.assign: consented
        fetch:
          ask:
            audit: { agent: run.agent, action: issue.comment, mentions: request.body.assignees, latest: true }
          reactions:
            rest: "GET /repos/{subject.repo}/issues/comments/{ask.comment_id}/reactions"
            paginate: true
          replies:
            rest: "GET /repos/{subject.repo}/issues/{subject.number}/comments?since={ask.created_at}"
            paginate: true
        let:
          who: request.body.assignees[0]
          reacted: reactions.exists(r, r.user.login == who && r.content in ["+1", "heart"])
          said: replies.filter(c, c.user.login == who && c.id != ask.comment_id)
        allow: request.body.assignees.size() == 1 && ask != null && (reacted || said.size() > 0)
        judge:
          skip_if: reacted
          criteria: consent-criteria.md
          input: said.map(c, c.body)
```

In `consented`, the ask comes from the engine's audit log (the agent's own latest comment that mentioned the assignee), not from anything the agent supplies, only the assignee's reactions and replies count, and the judge reads only that person's replies, so nobody else's text can inject a yes.

The only changes left that need an image are to the engine itself: the proxy protocol, the CEL evaluator and its one function, the built-ins (push, review delivery), and how `verify:`, `judge:`, and runtimes work. Like upgrading a Kubernetes API server, those should be rare, and they never come from a particular agent or scope.

Where the three-files goal holds: any LLM agent on GitHub whose actions and scopes the vocabulary can express, including new actions and new scopes. Where it holds with more work: the assigner and CI approver are script agents with substantial code and state, which needs the engine's state API. Where it does not, until the engine grows once: a new kind of built-in (another push variant), a Slack bot (a WebSocket relay, Part 6), and anything that must redact what it reads (a response transform, Part 6).

## Part 6: beyond GitHub, and agents that are code (after the rewrite)

Parts 2 to 5 assume an agent watches GitHub and acts on GitHub. A Slack bot listens to Slack and posts to Slack; a weekly summary is plain code that reads Jingles' data on a schedule. Both fit if the engine generalizes a few things once. None of this is in the rewrite PR except the `script` runtime.

### Services, not just GitHub

`api-proxy` serves any HTTP API declared in config. A service names its base URL, the Secret holding its token, and its actions and scopes, exactly like GitHub's:

```yaml
services:
  slack:
    base_url: https://slack.com/api
    secret: jingles-slack            # key: token (the bot token)
    values: { dm_channel: D0123456789, dm_user: U0123456789 }
    actions:
      slack.post: { rest: [{ method: POST, path: /chat.postMessage }, { method: POST, path: /chat.update }] }
      slack.react: { rest: [{ method: POST, path: /reactions.add }] }
    scopes:
      my-dm: { allow: request.body.channel == config.slack.dm_channel }
```

GitHub is the built-in service. The token rule holds for every service: only the proxy holds it.

### Sources

A GitHub `source:` (Part 2) is one kind of source. Two more:

- **`schedule:`** built (Part 2, "The schedule source"): a cron expression and an IANA time zone, for a digest or a summary. Each due slot is the subject.
- **`listen:`** a code file the engine runs as a long-lived pod, restarted if it dies, whose stdout lines are events. Slack's Socket Mode needs the app-level `xapp` token and a long-lived, bidirectional WebSocket in which every envelope is acknowledged; request and response proxying cannot carry that, so either the listener holds the app-level token itself (it can receive events and acknowledge them, but not post, which needs the bot token in the proxy) or the engine grows a WebSocket relay. The listener acknowledges an envelope only after the engine has recorded the event durably, and the engine drops duplicates by event id, so a restart neither loses nor repeats one. It drops events from anyone but `dm_user`, and the engine checks again. The subject key is the Slack thread (`channel:thread_ts`). A `claude` pod per message costs 30 to 60 seconds before the first reply.

Listener and script pods get their own role labels, no service account token, and NetworkPolicies: egress to `api-proxy`, LiteLLM (from the LLM sidecar only), and DNS (plus Slack's WebSocket hosts for a listener holding its token).

### Runtimes: LLM or code

- **`runtime: claude`** (the default): today's pod, `claude --agent <name>`.
- **`runtime: script`** (in the rewrite): the engine runs the agent's code file in a pod (image from `images:`, default the sandbox image) with the event as input, the mirror read-only when asked, and only `api-proxy` and the LLM sidecar for reaching anything. Its permissions are the same grants, actions, and scopes as an LLM agent's.

### The engine's own data

Built in as the `jingles` API (`adapters/jingles/jingles`): read-only, through `api-proxy`, with no connection in `config.yaml` (it reaches nothing outside and needs no secret; it reads the engine's store through its Host, a bounded read-only window that only the `jingles` connection is answered on). It serves two actions:

| Path | Action | Each row |
|---|---|---|
| `GET /jingles/runs?since=&until=&agent=&after=&limit=` | `jingles.runs.read` | run id, agent, subject key with its label and URL, trigger, state, end state and detail (the result line), error, queued, started, and ended times, duration, cost |
| `GET /jingles/audit?since=&until=&agent=&after=&limit=` | `jingles.audit.read` | run id and seq, time, agent, subject, action, outcome, reason, summary, the URL of what it created |

Rows never carry a transcript, a prompt, a token, a request body, a path, or a header. `since` is required (RFC 3339), `until` defaults to now, and the window is at most 31 days; a page is at most 500 rows (default 200), and `next` is the `after` of the following page. Runs are windowed by when they were queued.

A grant names it like a connection: `jingles: { read: [jingles.runs.read] }`. Config accepts a grant on a built-in API with no `connections:` entry, and checks its actions against what the adapter declares. Off the subject's connection (always, as no subject comes from it), its reads need no `target: repo`: the action is its own target, the engine's data as a whole, as `slack.post` names its webhook. The data has no repo to bind a read to, and what bounds it is the API's window and row limit, not the subject. A CEL `allow:` is a yes or no and cannot remove fields, so the API returns only fields fit for any agent granted it; a response transform for finer views is still later.

### The two examples

A daily digest (built): `config/agents/daily-digest.md`, its code `digest.py`, and `config/agents/grants/digest.yaml`. It is the first agent with no GitHub subject, and the check that the interfaces fit a second user: a schedule source, a read of the engine's own data, and a post to another system, each through the same grants.

```yaml
# config/agents/daily-digest.md
---
kind: agent
name: daily-digest
runtime: script
run: digest.py
source: { schedule: "0 8 * * *", tz: America/New_York, catch_up: 3h }
result_line: STATUS
ends: { DONE: {} }
---
# config/agents/grants/digest.yaml
agents:
  daily-digest:
    jingles:      { read: [jingles.runs.read] }
    slack-digest: { act: [slack.post: { max: 1 }] }
connections:
  slack-digest:
    adapter: slack
    secrets: { digest: jingles-slack-digest }   # an incoming webhook URL
    actions: { slack.post: { webhook: digest } }
```

Each morning it reads the last 24 hours of runs (paging through `next`), leaves out its own, and posts one message: runs per agent and their outcomes, the PRs that reached READY, runs that failed or ended BLOCKED or REJECT, and the total cost. A day with no runs posts "nothing ran", so a silent morning means the digest did not run. It reads no GitHub: the runs already name the PRs that reached READY, with their labels and URLs. A deploy turns it on by setting `SLACK_DIGEST_WEBHOOK_URL` (engine/deploy/README.md); without it configure drops the grant and the connection.

A Slack bot (later): the agent file, a config change, and a listener.

```yaml
# config/agents/slackbot.md
---
kind: agent
name: slackbot
runtime: claude
listen: slack-listener.py     # one Slack message to me becomes one event
tools: Bash, Read, Write
result_line: STATUS
ends: { DONE: {} }
---
# config.yaml: a Slack connection with a bot token, plus
agents:
  slackbot:
    jingles: { read: [jingles.runs.read] }
    github:  { read: [pr.read, issue.read], target: repo }
    slack:   { act: [slack.post: my-dm, slack.react] }
```

### What the engine must have for this

Built: connections of the adapters in `adapters/`, each in its own pod, in `api-proxy` (GitHub, Slack webhooks), the `jingles` API, and the `schedule:` source. Still to build: response transforms, the `listen:` source, Slack's Web API for a bot, and the Slack WebSocket choice above. After that, each agent like these is its three files. What would still need an image: a service that is not an HTTP API with a token (a message queue, a database protocol), or an inbound endpoint.

## Parity

Each behavior of the Python controller and where it lives in the engine. [engine/PARITY.md](engine/PARITY.md) lists each of its tests against this table.

| Behavior today | Where it lives |
|---|---|
| Which PRs get agents: mine, requested of me or my teams now or ever (timeline) | Engine: `pr` snapshot (`requested_ever`, team lookup); grant `subjects:` |
| Change detection, marker-aware, no change no Job | Engine: snapshots and `triggers:` in the agent file |
| Green-CI gate: hold, new push restarts, 5 minutes without checks, `awaiting_approval` keeps it shut, `ignore_checks`, skips | Engine `hold:`; agent file |
| PTAL `eyes` once while held | Engine `hold.ack`; agent file |
| Reviewer to fixer loop, fixer back to reviewer, `DONE` with a held review | Engine `ends:` and `next:`; agent files |
| Round cap 5, wakes reset it, `CONTINUE` with nothing done is `BLOCKED`, 48h dormancy | Engine |
| Ready, blocked, rejected pings once per head, quiet hours | Engine `ping:` and the alert sink |
| Review delivery: modes, pending review rules, waiting drafts, outcome-unknown dedupe, `sync_drafts` and feedback, refused reviews | Built-in review delivery behind `pr.review` and `pr.approve` |
| HTML comment stripping, markers | Engine (`api-proxy`) |
| `review-context.json`: `last_reviewed_sha` | Engine: `last_version` in `$JINGLES_RUN_CONTEXT` |
| `review-context.json`: Jingles threads | Agent file: the reviewer reads threads through `api-proxy` and recognizes markers |
| Resolve own threads, react, approve when green | Actions and scopes (`own`, `reactable`, `when-green`) |
| Dismiss stale approvals after a non-READY review of a newer head | End action `do: github.dismiss_stale_approvals` on the reviewer's CONTINUE and REJECT end states, allowed by `pr.review.dismiss: own-approval` |
| Fixer push and its checks | Built-in `pr.push` |
| Fixer replies and comment, never twice | Actions; `api-proxy` markers and idempotency |
| Fixer CI logs (last 64 KiB, superseded runs left out) | Read action `actions.logs.read` following redirects; superseded runs from the `ci` snapshot |
| Rerun failed CI once, only if nothing was pushed | Action `actions.rerun: once` (`!run.pushed`, first attempt), `max: 1` |
| Fixer only on `fixer.authors` | Grant `subjects:` |
| Assigner: candidates, evidence, hard rules, model, request, state | Script agent: code file, criteria, `pr.review.request: me-once`, state API |
| CI approver: candidates, evidence, hard rules, model, suggest and auto, pings | Script agent: code file, criteria, `actions.runs.approve: held-at-head`, state API, alert sink |
| Hand-off of the implementer's drafts after a READY self-review: undraft, request reviewers from evidence, ping | Script agent `pr-handoff` (`handoff.py`, which reuses `assigner.py`'s evidence): `pr.ready: implementer-draft`, `pr.review.request: handoff-reviewer`; triggered by the reviewer's READY through `ends` |
| Control issue `/pause`, `/resume`, `/rereview`, `/approveci` | Dropped; later Slack bot commands |
| Control issue `/digest`, Chime digest, Slack commands, weekly summary, team message | Dropped on purpose; later agents |
| Tool permissions, `jingles-git` subcommands | Engine tool table; agent frontmatter |
| `jingles-gh-get` read allowlist | `api-proxy` read actions |
| Sandbox, deps Job, per-run caches, LLM sidecar | Engine, unchanged |
| Config pinning per run | Engine: the run's ConfigMap name |
| Mirror sync, transcript copy, global cap, timeout, pause | Engine |
| Crash recovery: `reconcile_posting`, unapplied fixes | Engine reconcile of audit entries and built-ins at startup |

## Order and size

1. **One PR: parity plus the `script` runtime, in its own folder.** The generic controller (controller-runtime), `api-proxy` for GitHub with the two built-ins, the engine features Part 2 lists (snapshots, triggers, holds, ends, loop limits, the alert sink, ConfigMap discovery, config reload), the `script` runtime with the state API, the in-pod agent runner, the sandbox API, its own image, and its own deploy manifests (with the Role and NetworkPolicy changes). The agents on `main` when the rewrite starts come along: pr-reviewer and pr-fixer as agent files, grants, and scopes; the assigner and CI approver as script agents whose hard rules move from Python to their code files unchanged. The issue reviewer and implementer (#37, merged) are part of parity like the rest. The Python is untouched in this PR. Its tests are the parity checklist: each behavior they cover is kept (as a Go test of the engine, or a scope or script test) or dropped on purpose, against the table above.
2. **Straight replace on the cluster (done).** The Python Deployment scaled to zero, then the Go one started; the two never ran at once. Before acting, the Go controller rebuilds from GitHub: the last reviewed head per PR (the `sha=` of its latest marked review), Jingles' own approvals and threads (marked reviews and threads), fixer replies already posted (markers), review requests of me (timeline), and approved CI (runs no longer held). Assigner and CI approver decisions, which leave no trace on GitHub, were imported once from the Python database. Then every subject gets a first-sight baseline, so nothing reruns unless it changed. It runs its first day in `manual` mode, which also keeps the fixer, CI approver, and assigner from acting, then switches to `auto` by a config change.
3. **Delete the Python controller (done, #44)** (everything but the script agents' code files) once the Go controller had handled real PRs without regressions, in a second PR.
4. **Next:** the rest of Part 6 (services, `listen:`, `schedule:`, the `jingles` service), then the Slack bot.

## Later: a Helm chart anyone can install

Once the controller is generic, a Helm chart can let anyone run their own Jingles: `helm install jingles` with their values. This is not part of the rewrite PR, but the rewrite should not block it:

- **Nothing personal in code or manifests.** The Python deploy wrote `owner: jgchn`, `namespace: jchen`, the control issue, and the image into its manifests and patched them with a shell script. In the engine they are values: owner, namespace, repos, models, LiteLLM endpoint, egress CIDRs.
- **Agents as chart defaults.** The chart ships the stock agent files, grants, actions, and scopes as defaults; an install overrides or adds its own in values, and never edits the chart.
- **Bring your own tokens.** Each install references its own Secrets (its own PATs, so reviews post as that person) and its own LLM endpoint.
- **No cluster-scoped rights by default.** Everything works inside one namespace with a Role, so a user without cluster admin can install it. CRDs (`Agent`, `AgentGrant`) would fit better than ConfigMaps but need cluster-scoped rights to install, so they are an optional part of the chart.
- **Portable networking.** NetworkPolicies and security contexts that work on plain Kubernetes, with cluster-specific settings (DNS namespace, security context) behind values.
- **A released image.** Versioned tags on GHCR, with the chart's `appVersion` pinned to one.

## Open questions

- **Slack listener token** (later). Let the listener hold the app-level token, or build a WebSocket relay into `api-proxy`?
