<h1 align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="assets/jingles-wordmark-dark.svg">
    <img src="assets/jingles-wordmark-light.svg" alt="Jingles & Chime" width="480">
  </picture>
</h1>

## The Go rewrite

The controller is being rewritten in Go as a generic engine that runs agents defined by files: the engine is in [`engine/`](engine/), its design is [generic-agents.md](generic-agents.md), the agents and their grants are in [`config/agents/`](config/agents/), and deploying it, with the cutover from the Python controller and the rollback, is [engine/deploy/README.md](engine/deploy/README.md). Until that cutover, the Python controller this README describes is what runs, and it is legacy: it goes once the Go controller has replaced it.

## The Python controller

Always-on personal PR assistant. **Jingles** is a single controller process that polls GitHub for PRs that request my review (directly or through a team) and my own PRs, runs one Claude Code agent Job per PR, runs the agent's tests in network-isolated sandbox Jobs, and puts every review on GitHub as my pending review, which only I see until I submit it there (or, in `auto` mode, as a COMMENT review). With `FIXER=on`, a fixer loop keeps my own PRs conflict-free, green, and answered: the agent commits locally and the controller pushes for it. With `assigner.enabled`, the assigner requests my review on others' PRs that need me (I wrote the lines they change, I'm in their discussion, they touch sensitive paths), so those get a reviewer too. With `ci_approver.enabled`, the CI approver judges whether an outside contributor's PR is safe to run in CI when GitHub holds its runs for approval, and tells me (or, in `auto` mode, approves it), so CI and the reviewer don't stall. With `issues.enabled`, an issue reviewer handles every open issue as I would (closes what no longer holds, comments when it adds something, assigns me or asks the right person), and assigning me starts an issue implementer that opens a draft PR for the reviewer and fixer. Nothing on the cluster accepts inbound traffic but the kubelet probes and the agents' sandbox API. **Chime** is its Slack bot: a daily digest with a status line, `/pr` commands, and alerts; pause, resume, digest, and re-review also work as comments on a public control issue. A GitHub Actions workflow publishes a public PR board, the Jingles Board, with turnaround metrics to GitHub Pages.

- Design: [DESIGN.md](DESIGN.md)
- Module ownership and interfaces: [CONTRACT.md](CONTRACT.md)
- Example config: [config.example.yaml](config.example.yaml)
- Deploying: [deploy/README.md](deploy/README.md)

## Layout

| Path | What it is |
|---|---|
| `src/jingles/controller.py` | `jingles-controller`: wires everything and runs the loops |
| `src/jingles/github.py`, `poller.py`, `statemachine.py` | GitHub client, polling, PR state transitions |
| `src/jingles/posting.py` | Drafts to GitHub: pending reviews (manual) or COMMENT reviews (auto), followed by review id |
| `src/jingles/fixing.py` | The fixer's work to GitHub: checks and fast-forwards its local commits, posts its replies, re-runs flaky CI |
| `src/jingles/reviewing.py` | A reviewer run's requests, checked and carried out by the controller: review context, resolving threads, reactions, approving, dismissing stale approvals |
| `src/jingles/assigner.py` | The assigner: requests my review on others' PRs that need me, from git and GitHub evidence, hard rules, and `config/agents/pr-assigner.md` |
| `src/jingles/ci_approver.py` | The CI approver: finds outside contributors' PRs whose CI waits for approval, judges whether their code is safe to run in CI (hard rules and `config/agents/pr-ci-approver.md`), and tells me or approves it |
| `src/jingles/issues.py`, `issue_actions.py` | The issue agents: watching issues and writing each run's context, then checking and carrying out what the issue reviewer and implementer decide (comments, closes, asks, assignments, draft PRs) |
| `src/jingles/control.py` | Control issue commands (`/pause`, `/resume`, `/digest`, `/rereview`) |
| `src/jingles/jobs/` | Agent Job launcher, `jingles-agent-run` (in the agent pod), the sandbox API and `sandbox-run`, permission rules |
| `src/jingles/chime/` | Slack senders (workflow webhook or app), digest, scheduler, alerts, LiteLLM summaries |
| `src/jingles/db.py` | SQLite (WAL) on the PVC; one connection per thread |
| `deploy/` | Kustomize base, `configure.sh`, verification Jobs, `transcript.sh <run-id>` |
| `scripts/build_pages.py` | The public PR board for GitHub Pages (`.github/workflows/pages.yml`) |
| `assets/` | Chime logo (SVG, rounded and square PNGs, ringing GIF) and the Jingles & Chime wordmark (light and dark) |

## Local development

Requires Python 3.12 or newer.

```bash
make venv          # create .venv and install the package with dev deps
make test          # pytest; no network, cluster, or real credentials needed
make lint          # ruff check and ruff format --check
make fmt           # auto-fix lint and formatting
make test-agents   # pytest for the script agents' code in config/agents/
make go-test       # go test ./... for the Go engine in engine/
make go-vet        # go vet ./... for the Go engine in engine/
make go-fmt-check  # fail if gofmt would change any file in engine/
```

Tests use in-memory fakes (`FakeGitHub`, `FakeLauncher`, a fake Kubernetes batch API, a fake `claude`), so nothing calls GitHub, Slack, LiteLLM, or a cluster. `tests/test_e2e.py` runs one PR from a team review request through the poller, launcher, agent run, pending review, and my submitting it on GitHub. `tests/test_deploy_configure.py` renders the deploy overlay with dummy values and is skipped without `oc` or `kubectl`.

The controller itself only runs in-cluster (it loads the in-cluster Kubernetes config); `make deploy-config` renders the manifests to deploy it, as described in [deploy/README.md](deploy/README.md).
