# The engine's contract

What each package of the Go engine in [`engine/`](engine/) owns, the interfaces between them, and the contract between the engine and an agent. [DESIGN.md](DESIGN.md) is the source for behavior; where it and a package's doc comment disagree on an interface, the doc comment wins.

## Ground rules

- **Modules.** `adapterkit/` (`github.com/jgchn/jingles/adapterkit`) holds what the engine and adapters share: the adapter boundary, `core`, `policy`, `yamlutil`, the RPC, and the test adapters. Each adapter is a module of its own, `adapters/<name>` (`github.com/jgchn/jingles/adapters/<name>`: `github`, `slack`, `schedule`, `jingles`), whose root package is its process (`serve.Main` of its `Info`) and which imports only adapterkit, the standard library, and third-party modules. `engine/` (`github.com/jgchn/jingles/engine`) is the controller and the run-pod tools, with its commands in `cmd/` and its packages in `internal/`; it links no adapter and reaches each over the RPC. Nothing under `engine/` imports or requires an adapter, holds a module of its own, or names an adapter at all, in code, tests, comments, or manifests (`scripts/go-deps-check.sh` greps for the names, with a short allowlist of frozen store migrations and their tests); a test needs an adapter's name only for a made-up fixture. `integration/` (`github.com/jgchn/jingles/integration`) is the tests that run the engine with every real adapter together, on the engine's exported `engine/harness` and `engine/podrun`, never `engine/internal`; its `all` lists every adapter, generated (`go generate ./all`) from each adapter's process along with its `go.mod` requirements. `deploy/configure` (`github.com/jgchn/jingles/deploy/configure`) is the renderer, which imports only adapterkit and the engine's exported `engine/check`: it finds the adapters in `adapters/` (each module whose root package is main), builds each and reads its `Info` with `-self-check`, checks `config.yaml` with each over the RPC as its own process, applies each adapter's `deploy.yaml` (the `jingles.env` keys, `config.yaml` values, Secrets, alerts, and per-name instances it renders), and packs each adapter's source, the packages its build reaches, into its ConfigMap. `runtime/` (`github.com/jgchn/jingles/runtime`) is the adapter pods' supervisor, which imports only adapterkit. Each module requires the others through `replace` directives; the root `go.work` lists every module for editors. `make go-fmt-check go-vet go-test` must pass in every module, and `go-test` checks the boundaries (`scripts/go-deps-check.sh`).
- **No agent in the engine.** Nothing under `engine/` may name an agent or branch on one. What an agent does lives in its agent file, its grant, and, for a script agent, its code file in `config/agents/`. A new agent that needs an engine change means the engine is missing a generic feature.
- **`core` is the hub.** `adapterkit/core` imports nothing else from this repo, so every package can depend on it; the interfaces between packages (below) live there.
- **No real network or cluster in tests.** Packages take their dependencies as `core` interfaces and test against fakes (`core.FakeClock`, `httptest` servers for GitHub and api-proxy, a fake Kubernetes client). `integration/e2e` runs the real pieces together.
- **Time.** Every stored time is UTC. Code reads the clock only through `core.Clock`, so tests control time; the configured time zone is only for quiet hours and display.
- **The store only grows.** `internal/store/schema.go` is ordered migrations: never edit one that has shipped, append a new one.

## Packages

| Package | What it owns |
|---|---|
| `cmd/jingles-controller` | The controller process: watches `config.yaml` and the agents ConfigMaps, runs the engine loop, and serves api-proxy (8082), the sandbox API (8081), the host API for adapter pods (8083, `cluster.host_api_port`), and `/healthz` (8080). If any loop or server dies it exits nonzero, so Kubernetes restarts it. |
| `cmd/jingles-agent-run` | A run pod's entrypoint: prepares the run, runs claude or the agent's script, and always writes `result.json`. |
| `cmd/jingles-save`, `sandbox-run` | The engine's own tools an agent calls (below); thin wrappers over `internal/runner`, on `adapterkit/podkit`. |
| `cmd/jingles-llm-proxy` | The run pod's LiteLLM sidecar, the only holder of the LiteLLM key. |
| `cmd/jingles-npm-lock` | Tells the deps Job whether `npm ci` may run in a project dir. |
| `adapterkit/core` | Shared types (subjects and their snapshots as CEL sees them, runs, audit entries, alerts, the run context and result) and the interfaces between packages. |
| `internal/config` | `config.yaml`: the engine's settings, the agents' (free-form, `agent_settings`), connections, and grants, parsed and validated; each connection's actions and scopes are kept as written and checked by its adapter (`Info.Actions`), whose vocabulary grants are checked against. Secrets never live in it. |
| `internal/agentfile` | Agent files: frontmatter parsed and validated, engine keys stripped before claude sees the file; a source's own options (the schedule's cron) are checked by its adapter (`Info.Options`); an agent set is one agents ConfigMap. |
| `adapterkit/adapter` | The boundary between the core and an adapter: the four capability interfaces, the kind schema types, `Host` (what an adapter may ask of the controller), `As` (how the core asks a handle for a capability, which a remote handle reports), and `Info`, what an adapter reports of itself: besides its kinds, actions, settings, and options, the run-pod `Tools` it ships, the `Reactions` holds may name, a source `Shorthand`, `Builtin` (nothing to reach and no secret, so configure connects it under its own name), `AlertTo` (it can take alerts at `alerts.to`), `HostReads` beyond its own data, its `Pod` needs (resources, run dirs read-only, Secret env), the `SecretEnv` run pods strip, and its `ScopeLabel`. `internal/adapter` holds the controller's side: the `Registry` of what each adapter reported and `Connections`, which reaches each connection's adapter over the wire. |
| `adapterkit/rpc` | The wire between the controller and an adapter in its own process: HTTP+JSON under `/v1/`, `InterfaceVersion`, the error shape, the wire snapshot the controller reads by its kind's schema, and `DecodeJSON`, JSON as CEL sees it (whole numbers as int64). |
| `adapterkit/serve` | The adapter's side of the wire: serves an adapter's `Info` and open connections, reads its mounted Secrets, and gives it a `Host` over the controller's host API; an adapter's main is `serve.Main(info)`. |
| `adapterkit/remote` | The controller's side of the wire: a client whose open handle implements every capability interface and reports those the adapter has (`adapter.As` asks it), and the host API server. |
| `adapterkit/conformance` | Tests only: the suite every adapter's tests run over the real wire (Info, snapshots against schemas, Poll, API decisions, Workspace and Upkeep). |
| `runtime/supervisor` | An adapter pod's entrypoint (`jingles-adapter-runtime`): unpacks the adapter's source tarball, builds it into a PVC cache keyed by the source hash, self-checks its interface version and schemas, builds its `Info.Tools` into a tools dir beside it (keeping a superseded set a while for runs that pinned it, then pruning it), and runs it, ready only once it answers; on a failure it alerts once and stays unready. |
| `adapterkit/policy` | The one CEL environment behind triggers, grant subjects, holds, ends, action predicates, and scopes; adapters add their own functions to it. |
| `internal/host` | The controller's side of `adapter.Host`: the store reads only the `jingles` connection is answered on (bounded windows, rows cut to what a summary shows). |
| `internal/engine` | The watch and run loop: snapshots, triggers, first sight, holds, gates, the queue under the shared policy (one active run per subject, the global cap, pause, timeout, rounds, dormancy, retries), ends (`next:`, `ping:`), pings, and the stale-approval hook. |
| `adapters/github/ghcore` | What the GitHub adapter's packages share: the `pr` and `issue` kinds, the push request and its bundle file, the tokens, and the `GitHub` transport interface (below). |
| `adapters/github/client` | The GitHub client: the transport (tokens, conditional GETs, rate-limit waits), pagination, the per-repo change listing, and the `pr` and `issue` snapshots, CI state included. |
| `adapters/github/markers` | The Jingles marker on every body an agent posts, and `marked()`, which it adds to the CEL environment. |
| `internal/proxy` | api-proxy's front half: finds the run for a token, routes `/<connection>/...` to that connection's adapter API with the agent's grant there, counts calls, and audits every call; at startup hands unknown outcomes to each adapter to settle. Also the state API for script agents. |
| `adapters/github/ghconf` | A GitHub connection's actions (REST and GraphQL routes, built-ins) and scopes (fetch, let, allow, judge, verify): parsed, checked, and compiled, for the adapter's `Info.Actions` at load and for its API when a connection opens. |
| `adapters/github/wire` | The GitHub adapter's `Info`, which `adapters/github`'s main serves; its `Open` opens a connection with every part (Source, Workspace, Upkeep, API, review delivery, push, end actions) from the `Connection` alone. Nothing under `adapters/github` reaches the controller but through the connection's `Host`. |
| `adapters/github/ghapi` | api-proxy's GitHub half: classifies every request into one action, binds it to the run's subject (or off the subject's connection, to the connection's repos with `target: repo`), runs its scope, marks it, and forwards it, hands it to a built-in, or refuses it; settles unknown outcomes. |
| `adapters/github/review` | Review delivery behind `pr.review` and `pr.approve`: posting modes, the one-pending-review rules, following drafts by id, feedback from my edits, all kept as the connection's records. |
| `adapters/github/push` | The push behind `pr.push` and `repo.branch.create`: bundle checks, trailer policy, fast-forward or create-ref with the write token. |
| `internal/k8s` | Run Jobs (the launcher, which mounts each tool connection's built tools read-only, pinned to the set current at launch), per-run token Secrets, the agents ConfigMaps' discovery and retention, and the labels, paths, and pod settings the sandbox shares. |
| `internal/runner` | The generic part of a run pod: `jingles-agent-run`, `settings.json` and the tool table, the worktree, `sandbox-run`, and the LLM sidecar. None of it holds an adapter's token. |
| `adapterkit/podkit` | What every tool in a run pod shares: the api-proxy client (the caller sets the headers its adapter wants), the run token, required env, and the exit codes. |
| `adapters/github/runpod` | The GitHub adapter's run-pod tools (`adapters/github/cmd/jingles-gh`, `jingles-gh-get`, `jingles-git`, `jingles-push`), listed in its `Info.Tools`: the adapter's pod builds them, run pods mount them read-only, and they reach the adapter only through api-proxy, on `adapterkit/podkit`. |
| `internal/sandbox` | The sandbox API (`POST /v1/exec`): sandbox Jobs and the per-run deps Job. |
| `internal/verify` | `verify:` scopes: a script in a sandbox-style Job over the source the adapter names (`adapter.Verifier`), whose exit code is the answer. |
| `adapters/github/mirror` | Bare mirrors of the watched repos in the connection's `DataDir` on the PVC, fetched by the adapter only. |
| `internal/llm` | One Messages call with no tools, for gates and `judge:` scopes. |
| `internal/alert` | The alert sink: the `Notifier` of the connection `alerts.connection` names, at `alerts.to` (which that connection's `Info.AlertTo` checks), or nowhere, with engine alerts rate-limited. It holds no credential. |
| `internal/store` | SQLite on the PVC (`modernc.org/sqlite`): runs, subjects and snapshots (in the wire form, read back with their kind's schema; the engine migrates snapshots stored before it through their adapter before a connection's first poll), holds, pings, the audit log, each connection's records (an adapter's own state, such as GitHub's review drafts and feedback), script agents' state. |
| `internal/host` | The controller's `adapter.Host` for each connection, over the store, the verifier, the LLM judge, and the alerts; it answers only about the connection's own subjects, runs, audit entries, and records. The host API (8083) serves it to adapter pods, each known by its connection's mounted token. |
| `adapterkit/adaptertest` | Test helper only: a fake adapter (`Info`: `fake`, kinds `item` and `note`, one end action) and its snapshot, so the core packages' tests load config and agent files and store subjects without a real adapter; a fake with every capability (`FullInfo`: `full`) and an in-memory `Host`, for the wire's tests. |
| `internal/adapter/loopback` | Runs given adapters in the process as their pods run them (each connection's through `serve` on a loopback listener), reached over the wire: for tests, never the controller. |
| `internal/adapter/localtest` | Test helper only: a test's `config.yaml` connections on loopback adapters, checked as the controller checks them. |
| `adapters/slack/slack`, `adapters/schedule/schedule`, `adapters/jingles/jingles` | The Slack adapter (`slack.post` and alerts through webhooks), the built-in `schedule:` source, and the built-in `jingles` API (bounded reads of the engine's own data through its `Host`). |
| `adapters/github/github` | The GitHub adapter's connection: its Source (PRs and issues), Workspace (a mirror checkout), Upkeep (review delivery), settings, and end actions. |
| `harness` | Test helper only, exported so modules outside the engine may use it: given adapters behind the real config and agent-file loading, loopback connections, store, Hosts, api-proxy, and engine loop, on a fake launcher (or the test's own), clock, gate, and alert and ping sinks (or the alerts connection). It names no adapter. |
| `adapters/<name>/enginetest` | Tests only, a module of their own per adapter (`slack`, `jingles`, `schedule`) on `engine/harness`: the adapter behind the engine's real pieces, over fakes of what it reaches. Each imports no other adapter, and nothing in its adapter imports it. |
| `adapters/github/enginetest` | Tests only, on `engine/harness`: `scenarios` (the engine through the GitHub adapter over a fake GitHub, on the shipped agent files: the GitHub parity scenarios), `ghapitest` (the adapter's API behind the real api-proxy, store, and Hosts), `loadtest` (the example GitHub config and agent file, `testdata/doc-*`, and the shipped GitHub agents, loaded with the adapter), and `scopetest` (the shipped GitHub agent files and grants run through the real api-proxy against recorded GitHub answers). `shipped` cuts what ships to its GitHub parts. |
| `integration/all` | Every adapter's `Info`, generated from `adapters/*/main.go`; a test fails when it is stale. |
| `integration/shipped` | What ships, assembled as deploy assembles it, and a test that every shipped agent file and grant loads with every adapter. |
| `integration/e2e` | Tests only, on `engine/harness` and `engine/podrun`: the real engine, api-proxy, store, shipped config and agent files, and in-pod runner with the real helpers, together in one process; only GitHub, the Job launcher, the LLM, and claude are fakes. |
| `adapterkit/yamlutil` | Strict YAML decoding, ordered maps, and durations shared by `config` and `agentfile`. |
| `podrun` | Test helper only, exported so modules outside the engine may use it: a run pod's runner (`jingles-agent-run`'s logic), its worktree, and its result file, for a test that runs a launched run's pod in process. It names no adapter. |
| `check` | The controller's checks of `config.yaml` and the agent files, exported for `deploy/configure`: each connection checked by its adapter through a client it is given, never linked. |

## Interfaces between packages

All in `adapterkit/core`, which names no adapter, kind, or API:

- `Launcher`: starts and stops run pods from a `LaunchSpec` and reports their `JobPhase`. Implemented by `internal/k8s`.
- `AlertSink`: delivers an `Alert`. Quiet hours and once-per-head are the engine's rules, not the sink's. Implemented by `internal/alert`.
- `Clock`: the time. `SystemClock` in production, `FakeClock` in tests.

The GitHub adapter's own interface lives in `adapters/github/ghcore`: `GitHub`, the transport every GitHub caller goes through (`REST`, `GraphQL`), with the token picked per request (`Token`: write, read, public). Implemented by `adapters/github/client`, faked in tests.

## Adding an adapter

Nothing outside `adapters/<name>/` changes:

- **Module.** `adapters/<name>`, whose root package is `serve.Main(Info)`, importing only adapterkit; its tests run `adapterkit/conformance` against a mock of its outside system (`make adapter-test ADAPTER=<name>`).
- **Info.** Its kinds, actions, settings and scope, options, and end actions, plus whatever of `Tools`, `Reactions`, `Shorthand`, `Builtin`, `AlertTo`, `HostReads`, `Pod`, `SecretEnv`, and `ScopeLabel` it needs. A Workspace may report the commit `Identity` (`PodPatch.Identity`), which `commit:` overrides.
- **deploy.yaml.** What `jingles.env` holds for it and what configure renders from it; configure and `integration/all` (`go generate ./all`) find it on their own.
- **Engine tests.** `adapters/<name>/enginetest`, a module of its own on `engine/harness`, if it needs the engine's real pieces.

## The agent's contract

What an agent (a claude agent or a script) can rely on, and must do:

- **Inputs.** `$JINGLES_RUN_CONTEXT` (`run-context.json` in the run dir): the subject and its snapshot, the trigger, `head_sha`, `last_head` (the head of this agent's last finished run on the subject), the rendered grant, the settings of `config.yaml` as CEL sees them, the agents' at the top (durations in seconds), the calls an earlier run on this head made before a crash cut it short (`earlier`), and my feedback on its recent reviews. Also `$JINGLES_RUN_DIR`, `$JINGLES_WORKTREE` (with `checkout:`), and, for script agents, `$JINGLES_MIRROR` and `$JINGLES_AGENTS_DIR`.
- **Reaching GitHub.** Only through api-proxy, with the per-run token from the 0400 file at `$JINGLES_RUN_TOKEN_FILE`: `jingles-gh-get <path>` for reads, `jingles-gh api <METHOD> <path> --input <file>` and `jingles-gh graphql` for the rest of GitHub's own API, `jingles-push` (or `jingles-push --create <branch>`) after `jingles-git commit`. A refused call exits 3 with the reason; 1 is a GitHub or network failure. A script calls api-proxy's HTTP API directly, the same way (`/<connection>/...`, such as `/github/repos/...`, `/github/graphql`, and `/github/push`, and `/state` for its own records). Both helpers call the run's own connection, `$JINGLES_CONNECTION`, unless `--connection <name>` comes first; `jingles-push` always pushes to it.
- **Code and tests.** git only as `jingles-git <subcommand>`, tests, builds, and linters only as `sandbox-run <cmd>`.
- **Markers.** api-proxy strips HTML comments from every body it posts and appends `<!-- <agent> run=<id> call=<seq> sha=<head> -->`. An agent never writes markers. A body that ends with a marker line, written by the owner, is the agent's own and never counts as human activity.
- **The result line.** The last line the agent prints is its `result_line:` key and an end state its `ends:` names, with an optional detail: `VERDICT: CONTINUE (2 blocking)`, `STATUS: DONE (ready)`. A missing or unknown line fails the run with an alert. The shipped ones:

  | Agent | Result line |
  |---|---|
  | `pr-reviewer` | `VERDICT: CONTINUE\|READY\|REJECT\|OBSOLETE\|CLOSED` |
  | `pr-fixer` | `STATUS: CONTINUE\|DONE\|OBSOLETE\|BLOCKED` |
  | `pr-ci-rerunner` | `CI_RERUNNER: RERUN\|FIX\|DONE` |
  | `issue-reviewer` | `VERDICT: ACTED\|REOPENED\|NOTHING` |
  | `issue-implementer` | `STATUS: DONE\|NEEDS_INPUT\|ALREADY_DONE\|BLOCKED` |
  | `pr-assigner` | `ASSIGNER: ASSIGN\|SKIP\|ERROR\|NOT_CANDIDATE` |
  | `pr-ci-approver` | `CI_APPROVER: APPROVED\|LOOKS_SAFE\|NEEDS_LOOK\|APPROVE_FAILED\|NOT_CANDIDATE` |
  | `pr-handoff` | `HANDOFF: READY_FOR_REVIEW\|NOT_CANDIDATE` |

- **Decide later.** A script exits nonzero, with the reason on stderr and nothing recorded, when no decision can be made yet (the model is down, a read failed); the engine retries it.
- **Outputs.** `jingles-agent-run` writes `result.json` (how the run ended, its cost) and keeps the transcript as `transcript.jsonl` in the run dir.

## Who writes to GitHub

Only the GitHub connection's adapter pod, with the write token (Secret `jingles-github`), and only for api-proxy's calls, its two built-ins, and the engine's hooks it asks the adapter for (the stale-approval dismissal, `hold.ack` reactions), each audited with the run's marker. The controller and run pods hold no GitHub token, and run pods have no route to GitHub. In `manual` posting mode every PR write but a review is refused, and the review goes up as my pending review.

## Tests outside the engine

An adapter's tests of the engine with it live in `adapters/<name>/enginetest`, and those of every adapter together in `integration/`, both on `engine/harness`, so the engine's own tests use made-up adapters only. [docs/parity.md](docs/parity.md) maps the first controller's tests to the ones that cover them now.

The script agents' code files are tested in `tests/agents/` against fake api-proxy and LLM servers and a real git repo as the mirror (`make test-agents`), with the standard library only, like the scripts.
