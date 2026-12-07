<h1 align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/jingles-wordmark-dark.svg">
    <img src="assets/jingles-wordmark-light.svg" alt="Jingles & Chime" width="480">
  </picture>
</h1>

Always-on personal PR assistant. **Jingles** is a Go controller on Kubernetes that runs agents defined by files: each agent is a Markdown file in [`config/agents/`](config/agents/) that says when it runs and how it ends, plus a grant that says what it may do with Jingles' GitHub tokens. Adding an agent needs no controller change.

The agents it ships:

- **`pr-reviewer`** reviews PRs that request my review (directly or through a team) and my own PRs, once CI is green, and puts every review on GitHub as my pending review, which only I see until I submit it there (or, in `auto` mode, as a COMMENT review, approving others' PRs when everything is green).
- **`pr-fixer`** keeps my own PRs conflict-free, green, and answered: it commits in its pod, and the controller checks and pushes the commits for it.
- **`pr-assigner`** requests my review on others' PRs that need me (I wrote the lines they change, I'm in their discussion, they touch sensitive paths), so those get a reviewer too.
- **`pr-ci-approver`** judges whether an outside contributor's PR is safe to run in CI when GitHub holds its runs for approval, and tells me (or, in `auto` mode, approves it), so CI and the reviewer don't stall.
- **`issue-reviewer`** handles every open issue as I would: closes what no longer holds, comments when it adds something, and assigns me or asks the right person. Assigning me starts **`issue-implementer`**, which opens a draft PR for the reviewer and fixer, and **`pr-handoff`** hands that draft to reviewers once my self-review says READY.

Agents never hold a GitHub token: they reach GitHub only through api-proxy in the controller, which checks every call against the agent's grant, marks what it posts, and audits it. Tests run in network-isolated sandbox Jobs with no secrets. Each adapter runs in its own pod per connection, built from a ConfigMap and holding only that connection's secrets, so an adapter change is an apply of its ConfigMap, not a new controller. Nothing on the cluster accepts inbound traffic but the kubelet probes, the controller's two ports for run pods and its host API for adapter pods, and the adapter pods' RPC port for the controller. Pings (ready to merge, blocked, the CI approver's verdicts) go to a Slack workflow webhook or a GitHub issue; **Chime** is the name for that Slack side.

- Design: [DESIGN.md](DESIGN.md)
- Packages and the agents' contract: [CONTRACT.md](CONTRACT.md)
- Deploying: [deploy/README.md](deploy/README.md)

## Layout

| Path | What it is |
|---|---|
| `engine/cmd/jingles-controller` | The controller: the engine loop, api-proxy, the sandbox API, the host API for adapter pods, `/healthz` |
| `engine/cmd/jingles-agent-run`, `jingles-save`, `sandbox-run`, `jingles-llm-proxy` | What the engine image runs in a run pod: its entrypoint, the engine's own tools, and the LiteLLM sidecar; the adapters' tools (`adapters/github/cmd/jingles-gh` and the rest) are built by their adapter's pod and mounted |
| `engine/internal/engine` | The generic watch and run loop: triggers, holds, runs, ends, pings |
| `adapterkit/` | The Go module the engine and adapters share: the adapter interfaces and kind schemas, `core` types, the CEL environment, YAML helpers, the RPC between them |
| `adapters/` | The adapters, each its own Go module (`github`, `slack`, `schedule`, `jingles`) that runs in its own pod; the engine links none |
| `engine/internal/proxy`, `adapters/github/ghapi`, `review`, `push` | api-proxy (the core's front half, and the GitHub half), and its two built-ins: review delivery and push |
| `adapters/github/client`, `engine/internal/store`, `k8s`, `sandbox`, `runner` | The GitHub client and snapshots, SQLite on the PVC, run Jobs, the sandbox API, the in-pod runner |
| `engine/harness`, `adapters/<name>/enginetest` | The engine's exported test harness, and each adapter's tests of the engine with that adapter (a module of its own, so the engine's never name an adapter) |
| `integration/` | The tests that run the engine with every real adapter, each over the RPC, on the engine's exported `harness` and `podrun` (a Go module of its own) |
| `engine/deploy/` | The engine's own manifests (`base/`) and verify Jobs (`verify/`), which name no adapter |
| `adapters/<name>/deploy.yaml` | What `jingles.env` holds for that adapter, and its secrets, egress, and pod resources |
| `deploy/` | One install: `settings.yaml`, `jingles.env.example` (your `jingles.env` goes beside it), the renderer `configure/` (`make engine-deploy-config`, which finds the adapters, applies their `deploy.yaml`, packs each one's source, and renders its pods), `transcript.sh <run-id>` |
| `deploy/kind/` | The kind end-to-end deploy `scripts/kind-e2e.sh` applies: its `jingles.env`, the mock connections, and a script agent that needs no LLM |
| `engine/Dockerfile` | One image for the controller, run pods, and sandbox, deps, and verify Jobs |
| `runtime/` | The adapter runtime: the supervisor that builds and runs a connection's adapter from its ConfigMap, and its image (`make runtime-image`) |
| `config/agents/` | The agent files, the script agents' code (`assigner.py`, `ci_approver.py`, `handoff.py`), `CLAUDE.md`, `cluster-prompt.md` |
| `config/agents/grants/` | Each agent's grant, the action vocabulary, and scopes |
| `tests/agents/` | The script agents' tests |
| `docs/` | Saved designs of paused features |
| `assets/` | Chime logo (SVG, rounded and square PNGs, ringing GIF) and the Jingles & Chime wordmark (light and dark) |

## Local development

Requires Go (the version in `engine/go.mod`) and Python 3.12 or newer.

```bash
make go-test       # every Go module's tests, and the module boundaries; no network, cluster, or real credentials needed
make go-vet        # go vet ./... in every Go module
make go-fmt-check  # fail if gofmt would change any file in a Go module
make test-agents   # the script agents' tests, in a .venv with pytest (make venv)
make lint          # ruff check and ruff format --check over the script agents and their tests
make fmt           # auto-fix lint and formatting
make test          # go-test and test-agents
make adapter-test ADAPTER=github   # one adapter: its unit tests and the conformance suite against its mock connection
```

The engine's tests use fakes for GitHub, Kubernetes, LiteLLM, and claude; `integration/e2e` runs the real engine, api-proxy, store, shipped agent files and grants, and the in-pod helpers together. `adapters/github/enginetest/scopetest` runs the shipped grants and scopes through the real api-proxy against recorded GitHub answers.

The controller only runs in-cluster; `make engine-deploy-config` renders the manifests to deploy it, and `make engine-image-check` builds the image and checks it as the cluster runs pods, as described in [deploy/README.md](deploy/README.md).

`scripts/kind-e2e.sh` deploys everything in a kind cluster, with each adapter wired to its mock connection (`fakegithub`, `fakeslack`), runs a script agent through a real trigger, api-proxy, a ping, and an end action, then checks that an adapter-only change leaves the controller alone. It needs kind, kubectl, Go, Python, and docker (or `DOCKER=podman`), and network for the adapters' module downloads; `scripts/kind-e2e.sh render` only renders its overlay (`deploy/kind/`). `KEEP=1` keeps the cluster.

CI runs only what a change can affect: `ci.yml` runs the Python checks always, every Go module on a change to `engine/`, `runtime/`, `adapterkit/`, `integration/`, or `deploy/`, and `make adapter-test` for each adapter changed under `adapters/` (all of them on an `adapterkit/` change); `image.yml` builds the engine image on a change to its inputs in `engine/` or `adapterkit/`, `runtime-image.yml` the runtime image on `runtime/` or `adapterkit/`, and `e2e.yml` runs the kind job on a change to any of `engine/`, `runtime/`, `adapterkit/`, `adapters/`, or `deploy/`. Main always builds both images, retagging an unchanged one.
