# The engine's contract

What each package of the Go engine in [`engine/`](engine/) owns, the interfaces between them, and the contract between the engine and an agent. [DESIGN.md](DESIGN.md) is the source for behavior and [generic-agents.md](generic-agents.md) for the engine's design; where they and a package's doc comment disagree on an interface, the doc comment wins.

## Ground rules

- **Modules.** `adapterkit/` (`github.com/jgchn/jingles/adapterkit`) holds what the engine and adapters share: the adapter boundary, `core`, `policy`, `yamlutil`, and the test adapter. `engine/` (`github.com/jgchn/jingles/engine`) is the controller and the run-pod tools, with its commands in `cmd/` and its packages in `internal/`; it requires adapterkit through a `replace` directive. `runtime/` (`github.com/jgchn/jingles/runtime`) is the adapter pods' supervisor, which imports only adapterkit. The root `go.work` lists every module for editors. `make go-fmt-check go-vet go-test` must pass in every module.
- **No agent in the engine.** Nothing under `engine/` may name an agent or branch on one. What an agent does lives in its agent file, its grant, and, for a script agent, its code file in `config/agents/`. A new agent that needs an engine change means the engine is missing a generic feature.
- **`core` is the hub.** `adapterkit/core` imports nothing else from this repo, so every package can depend on it; the interfaces between packages (below) live there.
- **No real network or cluster in tests.** Packages take their dependencies as `core` interfaces and test against fakes (`core.FakeClock`, `httptest` servers for GitHub and api-proxy, a fake Kubernetes client). `internal/e2e` runs the real pieces together.
- **Time.** Every stored time is UTC. Code reads the clock only through `core.Clock`, so tests control time; the configured time zone is only for quiet hours and display.
- **The store only grows.** `internal/store/schema.go` is ordered migrations: never edit one that has shipped, append a new one.

## Packages

| Package | What it owns |
|---|---|
| `cmd/jingles-controller` | The controller process: watches `config.yaml` and the agents ConfigMaps, runs the engine loop, and serves api-proxy (8082), the sandbox API (8081), the host API for adapter pods (8083, `cluster.host_api_port`), and `/healthz` (8080). If any loop or server dies it exits nonzero, so Kubernetes restarts it. |
| `cmd/jingles-agent-run` | A run pod's entrypoint: prepares the run, runs claude or the agent's script, and always writes `result.json`. |
| `cmd/jingles-gh`, `jingles-gh-get`, `jingles-git`, `jingles-push`, `sandbox-run` | The helpers an agent calls (below); thin wrappers over `internal/runpod/github` (`sandbox-run` over `internal/runner`). |
| `cmd/jingles-llm-proxy` | The run pod's LiteLLM sidecar, the only holder of the LiteLLM key. |
| `cmd/jingles-npm-lock` | Tells the deps Job whether `npm ci` may run in a project dir. |
| `adapterkit/core` | Shared types (subjects and their snapshots as CEL sees them, runs, audit entries, alerts, the run context and result) and the interfaces between packages. |
| `internal/config` | `config.yaml`: settings, connections, and grants, parsed and validated; each connection's actions and scopes are kept as written and checked by its adapter (`Info.Actions`), whose vocabulary grants are checked against. Secrets never live in it. |
| `internal/agentfile` | Agent files: frontmatter parsed and validated, engine keys stripped before claude sees the file; a source's own options (the schedule's cron) are checked by its adapter (`Info.Options`); an agent set is one agents ConfigMap. |
| `adapterkit/adapter` | The boundary between the core and an adapter: the four capability interfaces, the kind schema types, `Host` (what an adapter may ask of the controller), `As` (how the core asks a handle for a capability, which a remote handle reports), and the registry of compiled-in adapters. `internal/adapter` holds the controller's side, `Connections`, which hands an adapter in the controller's process stored snapshots as its own type. |
| `adapterkit/rpc` | The wire between the controller and an adapter in its own process: HTTP+JSON under `/v1/`, `InterfaceVersion`, the error shape, and the wire snapshot the controller reads by its kind's schema. |
| `adapterkit/serve` | The adapter's side of the wire: serves an adapter's `Info` and open connections, reads its mounted Secrets, and gives it a `Host` over the controller's host API; an adapter's main is `serve.Main(info)`. |
| `adapterkit/remote` | The controller's side of the wire: a client whose open handle implements every capability interface and reports those the adapter has (`adapter.As` asks it), and the host API server. |
| `adapterkit/conformance` | Tests only: the suite every adapter's tests run over the real wire (Info, snapshots against schemas, Poll, API decisions, Workspace and Upkeep). |
| `runtime/supervisor` | An adapter pod's entrypoint (`jingles-adapter-runtime`): unpacks the adapter's source tarball, builds it into a PVC cache keyed by the source hash, self-checks its interface version and schemas, and runs it, ready only once it answers; on a failure it alerts once and stays unready. |
| `adapterkit/policy` | The one CEL environment behind triggers, grant subjects, holds, ends, action predicates, and scopes; adapters add their own functions to it. |
| `internal/host` | The controller's side of `adapter.Host`: the store reads only the `jingles` connection is answered on (bounded windows, rows cut to what a summary shows). |
| `internal/engine` | The watch and run loop: snapshots, triggers, first sight, holds, gates, the queue under the shared policy (one active run per subject, the global cap, pause, timeout, rounds, dormancy, retries), ends (`next:`, `ping:`), pings, and the stale-approval hook. |
| `internal/adapter/github/client` | The GitHub client: the transport (tokens, conditional GETs, rate-limit waits), pagination, the per-repo change listing, and the `pr` and `issue` snapshots, CI state included. |
| `internal/adapter/github/markers` | The Jingles marker on every body an agent posts, and `marked()`, which it adds to the CEL environment. |
| `internal/proxy` | api-proxy's front half: finds the run for a token, routes `/<connection>/...` to that connection's adapter API with the agent's grant there, counts calls, and audits every call; at startup hands unknown outcomes to each adapter to settle. Also the state API for script agents. |
| `internal/adapter/github/ghconf` | A GitHub connection's actions (REST and GraphQL routes, built-ins) and scopes (fetch, let, allow, judge, verify): parsed, checked, and compiled, for the adapter's `Info.Actions` at load and for its API when a connection opens. |
| `internal/adapter/github/wire` | Registers the GitHub adapter; its `Open` opens a connection with every part (Source, Workspace, Upkeep, API, review delivery, push, end actions) from the `Connection` alone. Nothing under `internal/adapter/github` reaches the controller but through the connection's `Host`. |
| `internal/adapter/github/ghapi` | api-proxy's GitHub half: classifies every request into one action, binds it to the run's subject (or off the subject's connection, to the connection's repos with `target: repo`), runs its scope, marks it, and forwards it, hands it to a built-in, or refuses it; settles unknown outcomes. |
| `internal/adapter/github/review` | Review delivery behind `pr.review` and `pr.approve`: posting modes, the one-pending-review rules, following drafts by id, feedback from my edits, all kept as the connection's records. |
| `internal/adapter/github/push` | The push behind `pr.push` and `repo.branch.create`: bundle checks, trailer policy, fast-forward or create-ref with the write token. |
| `internal/k8s` | Run Jobs (the launcher), per-run token Secrets, the agents ConfigMaps' discovery and retention, and the labels, paths, and pod settings the sandbox shares. |
| `internal/runner` | The generic part of a run pod: `jingles-agent-run`, `settings.json` and the tool table, the worktree, `sandbox-run`, the api-proxy client the helpers share, and the LLM sidecar. None of it holds a GitHub token. |
| `internal/runpod/github` | The GitHub helpers an agent calls in its pod: `jingles-gh`, `jingles-gh-get`, `jingles-git`, and `jingles-push`. They are no adapter code: they run in run pods from the engine image and reach the adapter only through api-proxy. |
| `internal/adapter/github/enginetest` | Tests only: the engine run through the GitHub adapter over a fake GitHub, on the shipped agent files (the GitHub parity scenarios). The engine's own tests use a fake adapter. |
| `internal/sandbox` | The sandbox API (`POST /v1/exec`): sandbox Jobs and the per-run deps Job. |
| `internal/verify` | `verify:` scopes: a script in a sandbox-style Job over the source the adapter names (`adapter.Verifier`), whose exit code is the answer. |
| `internal/adapter/github/mirror` | Bare mirrors of the watched repos in the connection's `DataDir` on the PVC, fetched by the adapter only. |
| `internal/llm` | One Messages call with no tools, for gates and `judge:` scopes. |
| `internal/alert` | The alert sink: a Slack workflow webhook, a GitHub issue comment, or nowhere, with engine alerts rate-limited. |
| `internal/store` | SQLite on the PVC (`modernc.org/sqlite`): runs, subjects and snapshots (in the wire form, read back with their kind's schema; the engine migrates snapshots stored before it through their adapter before a connection's first poll), holds, pings, the audit log, each connection's records (an adapter's own state, such as GitHub's review drafts and feedback), script agents' state. |
| `internal/host` | The controller's `adapter.Host` for each connection, over the store, the verifier, the LLM judge, and the alerts; it answers only about the connection's own subjects, runs, audit entries, and records. The host API (8083) serves it to adapter pods, each known by its connection's mounted token. |
| `internal/adapter/github/loadtest` | Tests only: the design doc's GitHub config and agent file examples and the shipped `config/agents`, loaded by `config` and `agentfile` with the real adapters, and the GitHub adapter's settings checks at load. |
| `adapterkit/adaptertest` | Test helper only: a fake adapter (`fake`, kinds `item` and `note`, one end action) and its snapshot, so the core packages' tests load config and agent files and store subjects without a real adapter; an unregistered fake with every capability (`full`) and an in-memory `Host`, for the wire's tests. |
| `internal/adapter/github/scopetest` | Tests only: the shipped agent files and grants, loaded as deploy loads them, run through the real api-proxy against recorded GitHub answers. |
| `internal/e2e` | Tests only: the real engine, api-proxy, store, shipped config and agent files, and in-pod runner with the real helpers, together in one process; only GitHub, the Job launcher, the LLM, and claude are fakes. |
| `adapterkit/yamlutil` | Strict YAML decoding, ordered maps, and durations shared by `config` and `agentfile`. |
| `deploy/configure` | The renderer behind `make engine-deploy-config`: `jingles.env`, `settings.yaml`, and `config/agents/` into the kustomize overlays in `engine/deploy/generated/`; client-side only. |

## Interfaces between packages

All in `adapterkit/core`:

- `GitHub`: the transport every GitHub caller goes through (`REST`, `GraphQL`), with the token picked per request (`Token`: write, read, public). Implemented by `internal/adapter/github/client`, faked in tests.
- `Launcher`: starts and stops run pods from a `LaunchSpec` and reports their `JobPhase`. Implemented by `internal/k8s`.
- `AlertSink`: delivers an `Alert`. Quiet hours and once-per-head are the engine's rules, not the sink's. Implemented by `internal/alert`.
- `Clock`: the time. `SystemClock` in production, `FakeClock` in tests.

## The agent's contract

What an agent (a claude agent or a script) can rely on, and must do:

- **Inputs.** `$JINGLES_RUN_CONTEXT` (`run-context.json` in the run dir): the subject and its snapshot, the trigger, `head_sha`, `last_head` (the head of this agent's last finished run on the subject), the rendered grant, the settings of `config.yaml` as CEL sees them (durations in seconds), the calls an earlier run on this head made before a crash cut it short (`earlier`), and my feedback on its recent reviews. Also `$JINGLES_RUN_DIR`, `$JINGLES_WORKTREE` (with `checkout:`), and, for script agents, `$JINGLES_MIRROR` and `$JINGLES_AGENTS_DIR`.
- **Reaching GitHub.** Only through api-proxy, with the per-run token from the 0400 file at `$JINGLES_RUN_TOKEN_FILE`: `jingles-gh-get <path>` for reads, `jingles-gh api <METHOD> <path> --input <file>` and `jingles-gh graphql` for the rest of GitHub's own API, `jingles-push` (or `jingles-push --create <branch>`) after `jingles-git commit`. A refused call exits 3 with the reason; 1 is a GitHub or network failure. A script calls api-proxy's HTTP API directly, the same way (`/<connection>/...`, such as `/github/repos/...`, `/github/graphql`, and `/github/push`, and `/state` for its own records). Both helpers call the run's own connection, `$JINGLES_CONNECTION`, unless `--connection <name>` comes first; `jingles-push` always pushes to it.
- **Code and tests.** git only as `jingles-git <subcommand>`, tests, builds, and linters only as `sandbox-run <cmd>`.
- **Markers.** api-proxy strips HTML comments from every body it posts and appends `<!-- <agent> run=<id> call=<seq> sha=<head> -->`. An agent never writes markers. A body that ends with a marker line, written by the owner, is the agent's own and never counts as human activity.
- **The result line.** The last line the agent prints is its `result_line:` key and an end state its `ends:` names, with an optional detail: `VERDICT: CONTINUE (2 blocking)`, `STATUS: DONE (ready)`. A missing or unknown line fails the run with an alert. The shipped ones:

  | Agent | Result line |
  |---|---|
  | `pr-reviewer` | `VERDICT: CONTINUE\|READY\|REJECT\|CLOSED` |
  | `pr-fixer` | `STATUS: CONTINUE\|DONE\|BLOCKED` |
  | `issue-reviewer` | `VERDICT: ACTED\|REOPENED\|NOTHING` |
  | `issue-implementer` | `STATUS: DONE\|NEEDS_INPUT\|ALREADY_DONE\|BLOCKED` |
  | `pr-assigner` | `ASSIGNER: ASSIGN\|SKIP\|ERROR\|NOT_CANDIDATE` |
  | `pr-ci-approver` | `CI_APPROVER: APPROVED\|LOOKS_SAFE\|NEEDS_LOOK\|APPROVE_FAILED\|NOT_CANDIDATE` |
  | `pr-handoff` | `HANDOFF: READY_FOR_REVIEW\|NOT_CANDIDATE` |

- **Decide later.** A script exits nonzero, with the reason on stderr and nothing recorded, when no decision can be made yet (the model is down, a read failed); the engine retries it.
- **Outputs.** `jingles-agent-run` writes `result.json` (how the run ended, its cost) and keeps the transcript as `transcript.jsonl` in the run dir.

## Who writes to GitHub

Only the controller, with the write token (Secret `jingles-github`), and only through api-proxy, its two built-ins, and the engine's own hooks (the stale-approval dismissal, `hold.ack` reactions), each audited with the run's marker. Run pods hold no GitHub token and have no route to GitHub. In `manual` posting mode every PR write but a review is refused, and the review goes up as my pending review.

## Tests outside the engine

The script agents' code files are tested in `tests/agents/` against fake api-proxy and LLM servers and a real git repo as the mirror (`make test-agents`), with the standard library only, like the scripts.
