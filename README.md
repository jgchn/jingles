# Jingles & Chime

Always-on PR review assistant for OpenShift. **Jingles** is a single controller process that polls GitHub for PRs that request my review (directly or through a team) and my own PRs, runs one Claude Code agent Job per PR, runs the agent's tests in network-isolated sandbox Jobs, and keeps every review as a draft on a status page until I click Post. **Chime** is its Slack bot: a daily digest, `/pr` commands, and alerts.

- Design: [DESIGN.md](DESIGN.md)
- Module ownership and interfaces: [CONTRACT.md](CONTRACT.md)
- Example config: [config.example.yaml](config.example.yaml)
- Deploying: [deploy/README.md](deploy/README.md)

## Layout

| Path | What it is |
|---|---|
| `src/jingles/controller.py` | `jingles-controller`: wires everything and runs the loops |
| `src/jingles/github.py`, `poller.py`, `statemachine.py` | GitHub client, polling, PR state transitions |
| `src/jingles/jobs/` | Agent Job launcher, `jingles-agent-run` (in the agent pod), the sandbox API and `sandbox-run`, permission rules |
| `src/jingles/chime/` | Slack senders (workflow webhook or app), digest, scheduler, alerts, LiteLLM summaries |
| `src/jingles/web/` | Status page: runs, drafts, Post/Discard/Re-review |
| `src/jingles/db.py` | SQLite (WAL) on the PVC; one connection per thread |
| `deploy/` | Kustomize base, `configure.sh`, verification Jobs |

## Local development

Requires Python 3.12 or newer.

```bash
make venv   # create .venv and install the package with dev deps
make test   # pytest; no network, cluster, or real credentials needed
make lint   # ruff check and ruff format --check
make fmt    # auto-fix lint and formatting
```

Tests use in-memory fakes (`FakeGitHub`, `FakeLauncher`, a fake Kubernetes batch API, a fake `claude`), so nothing calls GitHub, Slack, LiteLLM, or a cluster. `tests/test_e2e.py` runs one PR from a team review request through the poller, launcher, agent run, draft, and Post. `tests/test_deploy_configure.py` renders the deploy overlay with dummy values and is skipped without `oc` or `kubectl`.

The controller itself only runs in-cluster (it loads the in-cluster Kubernetes config); `make deploy-config` renders the manifests to deploy it, as described in [deploy/README.md](deploy/README.md).
