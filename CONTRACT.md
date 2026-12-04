# v0 build contract

Four owners build v0 in parallel against the scaffold on `main`: **core**, **jobs**, **chime**, **deploy**. (The status page and its **web** owner are gone since DESIGN.md rev 11.) They can't talk to each other, so this file plus the docstrings in the stub modules are the whole agreement. DESIGN.md is the source for behavior; where it and a docstring disagree on an interface, the docstring wins.

## Ground rules

- **Shared files belong to the integrator.** `pyproject.toml`, `Makefile`, `src/jingles/config.py`, `src/jingles/db.py`, `src/jingles/types.py`, `src/jingles/controller.py`, `tests/conftest.py`, `tests/test_shared.py`, `config.example.yaml`, and this file. Parallel agents must not edit them. If you need a change (a new column, field, dependency, fixture), keep working against the current version and list the exact change you need in your final report.
- Edit only the files you own (listed below). Add tests as `tests/test_<owner>_*.py`.
- Keep the stub signatures exactly as written. You may add private helpers (`_name`) inside your files; public additions need a note in your report.
- No real network or cluster calls in tests: use `FakeGitHub`, `FakeLauncher`, `httpx.MockTransport`, and mocked kubernetes API objects.
- `make test` and `make lint` must pass before you finish.
- Never stage or commit files outside your ownership; never push.

## Shared modules (everyone may import)

| Module | What it gives you |
|---|---|
| `jingles.config` | `Config` (all of DESIGN.md section 9 plus `cluster`; `control.issue` and its `repo_and_number`), `load_config(path=None)` (falls back to `$JINGLES_CONFIG`), `Config.model_for(role)` (alias-translated), `Config.posting_mode(author)`, `Config.is_mine(author)`, `Config.fixer_enabled_for(author)`, `Config.tz`, `ClusterConfig.run_dir/worktree_dir/mirror_dir/db_path`, `ENV_*` secret env names. |
| `jingles.db` | `connect(path)` (creates or migrates the schema, WAL), record types `PRRecord`, `RunRecord`, `FindingFeedback`, and typed accessors for prs, runs, drafts, finding_feedback, issues, summaries, kv, team memberships. |
| `jingles.types` | Enums (`PRState`, `RunKind`, `RunStatus`, `DraftStatus`, `Trigger`, `Outcome`, `AlertKind`), GitHub data (`PRSnapshot`, `PRActivity`, `ReviewRequestEvent`, `CheckRun`, `PRListItem`, `IssueSnapshot`, `Review`, `IssueComment`), runs (`RunRequest`, `RunResult` (with the fixer's `fix_commit` and `fix`), `ReviewPayload`, `FixPayload`, `FixReply`, `Draft` (with `review_id`), `DraftComment`), sandbox wire format (`SandboxRequest`, `SandboxResponse`), pod labels (`LABEL_*`), helpers (`parse_result_line`, `parse_review`, `parse_fix`, `is_agent_comment`, `split_agent_marker`, `utcnow`), and interfaces (`GitHubAPI`, `Launcher`, `AlertFn`, `NotifyFn`). |
| `jingles.posting` | The only code that puts reviews on GitHub. `deliver_draft(conn, github, draft, mode, now)`: `manual` -> `publish_pending` (my PENDING review, no event; an older agent pending review, by stored id or a final Jingles marker line, is deleted and its draft superseded; my own pending review is never touched and the draft becomes `waiting`; a pending review with this draft's marker is adopted), `auto` -> `post_draft` (one `COMMENT` review; an outcome-unknown post is settled with `GitHubAPI.find_review` instead of resent). `sync_drafts(conn, github, repo, now)` each poll: follow `on_github` drafts by review id (submitted -> posted plus `pending_review` feedback for deleted (`bad`) or edited (`edited`) agent comments via `comment_feedback`; gone -> discarded), retry `pending`/`waiting` ones, discard those of closed PRs. A refused review (400/422) is `rejected`. `strip_comments` removes HTML comments from the body and every inline comment until none are left, so agent text never carries a marker. `reconcile_posting` settles drafts a crash left in `posting`. |
| `jingles.fixing` | The only code that pushes. `apply_fix(cfg, github, token, run, result) -> Applied` for a finished fixer run (DESIGN.md 4.4): fetches the run's `fix.bundle` into the mirror (fsck on) and fast-forwards the PR branch to `result.fix_commit` only if it descends from `run.head_sha`, still the PR head, on a branch of the repo itself, and its new commits pass `commit_policy` (prcheck X20's trailer rules); posts `result.fix` replies and comment with `reply_marker`/`comment_marker` (skipping ones already on GitHub); re-runs failed CI once on request. `CONTINUE` with nothing done becomes `BLOCKED`. `write_ci_logs` saves failed job logs (of finished and unfinished workflow runs) into a fixer's run dir before it starts. |
| `jingles.assigner` | `Assigner(cfg, github, llm, sync_mirror, alert)` (DESIGN.md 4.7): `candidates(conn, repo)` (open, non-draft PRs not by me, never requesting me or my teams, no decision for their head; oldest 5) and `decide(conn, pr, teams, now)`, which gathers `Evidence` from the repo mirror and read-only GitHub calls, applies `rule_verdict`, else asks the `assigner` model with the synced `pr-assigner.md`, requests my review on `assign` (`GitHubAPI.request_review`), and records the decision in `db` `assignments`. The poller calls it per repo when `assigner.enabled`. |
| `jingles.control` | `ControlIssue(cfg, github, launcher, notify, send_digest_now).poll_once(conn, now)`: reads `control.issue` comments with `controller.control_github`'s client (the read-only `GITHUB_READ_TOKEN`, its own httpx client, `max_wait_s=0`; anonymous if the token is unset), acts on my new comments only (`/pause`, `/resume`, `/digest`, `/rereview <url>` for watched repos), first line only, last handled id in kv `KV_CONTROL_LAST_COMMENT`, confirmed through `notify` (the Chime sender). |

Conventions:

- **Time:** every datetime is timezone-aware UTC (`types.utcnow()`); db rejects naive datetimes. Functions take `now` explicitly instead of reading the clock, so tests control time. Convert to `cfg.tz` only for display and scheduling.
- **DB access:** one connection per thread (`db.connect(cfg.cluster.db_path)`); long-lived components take `db_path` and open their own. Every db write commits.
- **VERDICT/STATUS contract:** the reviewer's last line is `VERDICT: CONTINUE|WAITING_ON_CI|READY|REJECT|CLOSED (detail)`, the fixer's is `STATUS: CONTINUE|DONE|BLOCKED (detail)`. Only `types.parse_result_line(kind, text)` parses it. `RunResult.ok` is True only when claude exited 0 and a valid line was found.
- **Agent markers:** bodies containing `<!-- pr-reviewer` or `<!-- pr-fixer`, written by the owner (agents post as me), are the agent's own and never count as human activity (`types.is_agent_comment`). Never strip them.
- **Who writes to GitHub:** only the controller, with `GITHUB_TOKEN` (Secret `jingles-github`). Agent pods get `GITHUB_READ_TOKEN` (Secret `jingles-github-read`) and never post or push: the fixer commits locally and writes `$FIX_OUT`, and the launcher hands the run to `fixing.apply_fix` before `on_finished`; the reviewer writes its review to `$REVIEW_OUT` in both posting modes, and the launcher validates it (`types.parse_review`), stores the draft, and delivers it with `posting.deliver_draft` (my pending review in `manual` mode, a `COMMENT` review in `auto`); the poller retries and follows it with `posting.sync_drafts`.

## Owners

### core

Files: `src/jingles/github.py`, `src/jingles/poller.py`, `src/jingles/statemachine.py`, `src/jingles/posting.py`, `src/jingles/control.py`.

Implement:
- `github.GitHubClient(token, *, owner)` (implements `types.GitHubAPI`): ETag-conditional GETs with an in-memory cache, Link pagination, `list_open_prs`, `get_pr` (PR + reviews + issue comments + review comments + timeline `review_requested` events + check runs + mergeable), `get_pr_diff`, `list_issues`, `get_user_teams`, `post_review` (event `COMMENT`, returns html_url), `find_review` (my review whose last line is exactly the marker), `my_pending_review`, `create_pending_review` (no event), `get_review` (None on 404), `delete_pending_review` (404 is fine), `list_review_comments`, `list_issue_comments`, `close`. `token=None` makes an anonymous client (no Authorization header); `max_wait_s` caps rate-limit waits. Raise `GitHubAuthError` on 401/403-not-rate-limit, `GitHubError` otherwise.
- `statemachine.snapshot_hash`, `review_request_source`, `detect_changes`, `observe`, `on_run_finished`, `sweep_dormant`: DESIGN.md 4.1 to 4.3, rules in the docstrings. The state machine is the only writer of `prs.state`, `review_requested_ever`, `requested_via`, `dirty`, `round_count`, and `last_activity_at`; a process-wide lock serializes `observe`, `on_run_finished`, and `sweep_dormant` so the poller and launcher threads never interleave a PR row update. Only timeline requests for me or my teams count as `REVIEW_REQUESTED`.
- `poller.Poller(cfg, db_path, github, launcher, alert, control=None).poll_once` and `run_forever`; each cycle also runs `posting.sync_drafts` per repo and `control.poll_once`. A failure in one PR or repo never stops the others or the dormancy sweep; a non-GitHub failure of the same PR or repo three cycles in a row alerts `AlertKind.POLLER`.

### jobs

Files: `src/jingles/jobs/` (all of it) and `config/agents/` (the agent config the cluster syncs, DESIGN.md 3.3).

Implement:
- `launcher.JobLauncher(cfg, db_path, batch, core, *, on_finished, alert, github=None, sync_mirror=None)` (implements `types.Launcher`): `enqueue`, `start_ready`, `collect_finished`, `reconcile`, `run_forever`; plus `job_name`, `agent_paths`, and `build_agent_job`. The runs table is the queue and the per-PR lock (one running run per PR); the global cap is `limits.agent_jobs`; pause and daily budget (today's spend plus `db.average_run_cost` per running run) gate starting, not enqueuing. `sync_mirror(repo)` (the controller binds `jobs.mirror.sync_mirror`) runs before a repo's runs start. On finish it reads `review.json` itself (any review in `result.json` is ignored), validates it with `types.parse_review` (invalid fails the run), saves the draft in `db.finish_run`, and delivers it with `posting.deliver_draft`.
- `mirror.sync_mirror(cfg, repo, token)`: controller-side clone or fetch of `cluster.mirror_dir(repo)`.
- `agent_run`: `render_settings`, `claude_env`, `build_command(kind, pr_url, settings_path, prompt)`, `render_prompt`, `prepare_worktree` (returns the worktree and the commit checked out: a fresh local clone from the read-only mirror, never a fetch into it, at the PR head or at the run's `JINGLES_HEAD_SHA` when that descends from it), `parse_transcript`, `main` (the `jingles-agent-run` script). Installs the run's pinned config from `$JINGLES_AGENT_CONFIG` (agent files and `CLAUDE.md` into `~/.claude`, `cluster-prompt.md` rendered into `--append-system-prompt`; nothing about agent behavior is hardcoded). Always writes `result.json`, with `head_sha` set.
- `sandbox_run`: `request_exec`, `main` (the `sandbox-run` script).
- `sandbox_api`: `build_sandbox_job` (an init container copies the worktree into an `emptyDir` sized `cluster.sandbox_worktree_size`; nothing on the PVC is writable), `build_deps_job` and `run_deps` (once per run before its first sandbox, on an `emptyDir` copy of the worktree: `go mod download` and `npm ci --ignore-scripts` into the run's own cache `_k8s.run_cache` (`cache/runs/<run_id>/`, the only read/write PVC mount; project `.npmrc` deleted, npm user/global config an empty file, projects are dirs with a `package.json`, skipped per `npm_lock.dir_problem` unless they have a lockfile and every lockfile npm reads (`npm-shrinkwrap.json`, `package-lock.json`) is registry-only, `GOWORK=off`, `GOSUMDB=sum.golang.org`), label `jingles.io/role=deps`, no secrets; the sandbox's init container copies the run's `node_modules` from that cache and the sandbox mounts it read-only; the launcher deletes it when the run finishes), `run_sandbox`, `create_app` (POST `/v1/exec`).
- `llm_proxy` (the `jingles-llm-proxy` script): the agent pod's native sidecar on 127.0.0.1:4000 with `LITELLM_KEY` (Secret `jingles-litellm`) in its env only; forwards only `POST /v1/messages` and `/v1/messages/count_tokens` to `$JINGLES_LLM_UPSTREAM` (`llm.base_url`) with its own `Authorization`, drops client auth headers, caps bodies at 20 MiB, streams responses, 404 otherwise. claude's env has `ANTHROPIC_BASE_URL=http://127.0.0.1:4000` and the placeholder `ANTHROPIC_AUTH_TOKEN=jingles-sidecar`.
- `permissions.permissions(kind, worktree, run_dir, data_dir, secrets_dir)`: the allow/deny rules `render_settings(cfg, kind, model, worktree, run_dir, secrets_dir)` writes into settings.json (the fixer may also Edit its worktree, never `.git`, and `$FIX_OUT`); `permissions.allowed_tools(kind)` is the set of tool names those rules allow, checked per agent file. claude runs with `--permission-mode dontAsk` (anything not allowed is denied) and bypass mode disabled. Tool permissions live only in code; synced config can never widen them.
- `claude_config.ClaudeConfigSync(cfg, alert, in_use)`: every `cluster.claude_config_sync` (5m), fetches `config/agents/` at `cluster.claude_config_ref` of the public `cluster.claude_config_repo` (no token) into `claude_config_dir/<sha>/`, validates it (`validate`: `pr-reviewer.md`, `pr-fixer.md`, `CLAUDE.md`, `cluster-prompt.md` exist; agent frontmatter parses with those names and only the keys `FRONTMATTER_KEYS` (`name`, `description`, `tools`, `model`); `tools` a subset of `allowed_tools()`; no line in `CLAUDE.md` or an agent file starts with `@`, Claude Code's import syntax), then switches the `current` symlink atomically (temp symlink plus `os.replace`). Keeps the last 5 versions plus those `in_use()` returns (shas pinned by queued or running runs). On failure `current` stays and one `CLAUDE_CONFIG` alert goes out per failing commit. `current_sha(cfg)`, `version_dir(cfg, sha)`, and `commit_url(cfg, sha)` are public.

`JobLauncher.enqueue` pins `claude_config.current_sha` on the run (`runs.config_sha`); a run created before the first sync pins at start and waits queued until a version exists. The agent pod mounts exactly that version, so a sync mid-run never changes what it sees.

Pod environment and run-dir files are defined in `src/jingles/jobs/__init__.py`. Run dir is `cfg.cluster.run_dir(run_id)` with `transcript.jsonl`, `review.json` (`$REVIEW_OUT`), `result.json` (`RunResult.to_dict()`, with `head_sha` the commit checked out). The agent container has the read-only GitHub token only (the LiteLLM key is in the llm-proxy sidecar alone), no Kubernetes credentials, and subPath mounts of `launcher.agent_paths` only: its worktree and run dir read/write; the mirror and its pinned `claude-config/<config_sha>` read-only; never the DB or a dependency cache; plus a memory-backed `emptyDir` at `/dev/shm` where `agent_run` writes the tokens as 0400 files (`ENV_GH_TOKEN_FILE`, `ENV_RUN_TOKEN_FILE`), so claude's env holds no token and `sandbox-run` reads the run token only from its file. It does not fetch from GitHub with git. Containers use `imagePullPolicy: IfNotPresent` only for a digest or full commit sha tag (`_k8s.pull_policy`).

### chime

Files: `src/jingles/chime/` (all of it).

Implement: `llm.LLMClient.complete`; `summaries.*` (cache via `db.get_summary/put_summary`); `digest.window_start`, `build_digest`, `send_digest` (only `scheduled=True` moves `db.KV_LAST_DIGEST_AT`); `scheduler.next_digest_at`, `Scheduler.run_forever`; `alerts.Alerter.send_alert` (one DM per `AlertKind` per hour via `db.alert_kv_key`); `digest.status_line` (paused or running, active and queued runs, today's spend vs budget; also `/pr status`) and the digest's "Drafts waiting on GitHub" section; `commands.handle_command` (v0: `status`, `status <url>`, `pause`, `resume`, `digest`; only `cfg.slack.dm_user`); `sender.Sender` (`rich`, `send(text, blocks=None)`), the one interface the digest, alerts, and replies send through: `sender.WebhookSender(url)` for `slack.mode: webhook` (plain text POSTed as `{"message": text}` to a Workflow Builder trigger, split into labeled parts under 3,500 characters, 429/5xx retried, URL never logged) and `app.ChimeApp(cfg, db_path, bot_token, app_token, llm, alert=None)` for `app` (Socket Mode via slack_bolt, `send`, `send_digest(now, *, scheduled)`, `start`, `stop`; imported only in app mode); `build_digest(..., plain=)`/`send_digest(conn, cfg, llm, sender, ...)`/`deliver_digest(db_path, ...)` take `alert` and report `LLMError` as `AlertKind.LITELLM`, and render plain text for a sender that isn't `rich`. Chime only reads PR and run state from the db; it never calls GitHub or the launcher in v0.

### deploy

Files: `Dockerfile`, `.dockerignore`, `deploy/` (all of it), `.github/workflows/`, and `scripts/build_pages.py` with its template. No modules under `src/`.

Layout: `deploy/base/` holds the manifests; `deploy/configure.sh` (`make deploy-config`) renders `deploy/jingles.env` into the overlay `deploy/generated/` (gitignored, Secrets included). See deploy/README.md.

Deliver (manifests only; nothing is applied):
- `Dockerfile`: Python 3.12 slim base, the Claude Code CLI, `gh`, `git`, Go toolchain, `pip install .`, non-root user. One image for controller, agent, and sandbox.
- Controller `Deployment` (1 replica, `Recreate`, one container), command `jingles-controller`, PVC `jingles-data` at `/data`, config ConfigMap at `/etc/jingles/config.yaml`, env from Secrets `jingles-github` (`GITHUB_TOKEN`), `jingles-litellm` (`LITELLM_KEY`), `jingles-slack` (`SLACK_WEBHOOK_URL`, or `SLACK_BOT_TOKEN` and `SLACK_APP_TOKEN` in app mode; all optional keys); probes `/healthz` on `cluster.health_port` (8080, nothing else served there). Secret `jingles-github-read` (`GITHUB_READ_TOKEN`) is for agent pods only.
- One `Service`, `jingles-controller-internal` on 8081 (sandbox API), not routed. No Route, no oauth-proxy.
- `ServiceAccount` `jingles-controller` with a Role allowing create/get/list/watch/delete on `jobs` and get/list/watch on `pods` and `pods/log` in `jchen`. `ServiceAccount` `jingles-agent` with no RoleBinding and `automountServiceAccountToken: false`.
- `NetworkPolicy`: pods labeled `jingles.io/role=sandbox` deny all ingress and egress; `jingles.io/role=agent` egress only to DNS, GitHub, the LiteLLM proxy, and `jingles-controller-internal:8081`; `jingles.io/role=deps` egress only to DNS and 443 on `DEPS_EGRESS_CIDRS`; the controller accepts only agent pods, on 8081 (the kubelet probes on 8080 come from the node; deploy/README.md says when they need a rule).
- `PersistentVolumeClaim` `jingles-data` (RWX, since agent and sandbox pods mount it alongside the controller).
- A verification Job manifest that checks a sandbox-labeled pod has no secrets mounted and cannot reach the network (DESIGN.md 11, item 4).
- `deploy/README.md` with the apply order for me to run by hand, and `deploy/transcript.sh <run-id>` (numeric id) to print a run's transcript with `oc exec`.
- `.github/workflows/ci.yml` (`make test`, `make lint`), `image.yml` (pushes `ghcr.io/jgchn/jingles:<sha>`, plus `:main` only for `refs/heads/main`), and `pages.yml` (every 30 minutes: `scripts/build_pages.py` builds the public PR board from public data and deploys it to GitHub Pages), every action pinned to a full commit SHA with the version in a comment. `configure.sh` accepts `IMAGE` only as a full commit sha tag or a digest.

### integrator (after the five owners)

Owns the shared files and `controller.main()`: wire config, db, `GitHubClient(token, owner=cfg.owner)`, `posting.reconcile_posting` at startup, a `ControlIssue` on `controller.control_github` passed to the `Poller`, `JobLauncher(on_finished=statemachine.on_run_finished bound with conn/cfg/launcher/alert/now, github=..., sync_mirror=jobs.mirror.sync_mirror bound with the token)`, `Alerter`, `Poller`, `Scheduler(fire_digest=send_digest(..., scheduled=True))`, the Slack sender for `slack.mode` (`WebhookSender`, or `ChimeApp`, whose Socket Mode connect retries with backoff), `/healthz` on `cluster.health_port`, and the sandbox API on `cluster.sandbox_api_port`; apply the shared-file changes owners reported.

## How modules interact

```
Poller.poll_once --GitHubAPI--> PRSnapshot --> statemachine.observe --> Launcher.enqueue(RunRequest)
                                                     |                         |
                                                     v                         v
                                                db prs rows            db runs (queued)
JobLauncher.start_ready --> mirror.sync_mirror --> agent Job: jingles-agent-run --> claude --agent pr-reviewer|pr-fixer
                                          |                         |
                                          |                  sandbox-run --HTTP+run token--> sandbox_api
                                          |                                     --> deps Job (once per run) --> sandbox Job
                                          v
                                 run_dir/result.json (+ review.json from the reviewer)
JobLauncher.collect_finished --> parse_review, db.finish_run (+ draft), posting.deliver_draft
                             --> on_finished(run, result) = statemachine.on_run_finished
Poller.poll_once --> posting.sync_drafts (follow pending reviews by id, retry, feedback)
                 --> ControlIssue.poll_once --read-only token--> pause/resume/digest/Launcher.enqueue
chime: reads db (prs, runs, drafts, issues, summaries, kv); writes summaries and kv (paused, digest window, alert stamps)
alerts: Poller and JobLauncher call AlertFn = chime.alerts.Alerter.send_alert
```

## Test fixtures (`tests/conftest.py`)

`cfg` (config.example.yaml with `cluster.data_dir` = `tmp_path`), `db_path`, `conn`, `now` (fixed UTC time), `fake_github` (`FakeGitHub`: set `prs`/`issues`/`teams`/`issue_comments`, and for the assigner `commit_logins`/`discussions`/`xrefs`/`reviewed`/`request_error` (requests land in `review_requests`); reviews live in `reviews` by id, `posted` are the submitted ones, `pending` the PENDING ones, which tests submit, edit, or delete like I would), `fake_launcher` (`FakeLauncher(db_path)`: records `requests` and creates queued runs on its own connection; `FakeLauncher()` only records), `alert` + `alerts` (an `AlertFn` that records calls). `FakeSender(rich=True, error=None)` records `sent`. Factories `make_pr(**overrides)`, `make_issue(**overrides)`, `add_pr(conn, ...)`, `add_finished_run(conn, ...)` and `FakeLLM` are importable: `from conftest import make_pr`.
