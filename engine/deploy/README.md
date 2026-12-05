# Deploying Jingles

Every value specific to one install, secrets included, goes in one file, `engine/deploy/jingles.env`. `make engine-deploy-config` renders it, with `settings.yaml`, `config/agents/`, and `config/agents/grants/`, into kustomize overlays in `engine/deploy/generated/`; you review them and apply them yourself. Nothing here creates cluster-scoped objects, so namespace admin is enough.

| Path | What it is |
|---|---|
| `../Dockerfile` | One image for the controller, run pods, their LLM sidecar, and sandbox, deps, and verify Jobs |
| `../../.github/workflows/image.yml` | Builds and checks the image on every push to `main`, then pushes `ghcr.io/jgchn/jingles:<sha>` and `:main` |
| `image/requirements-repos.txt` | Hash-pinned Python test deps of the reviewed repos, for the sandbox |
| `jingles.env.example` | Every deploy value with its meaning; copy to `jingles.env` (gitignored) |
| `settings.yaml` | The settings half of `config.yaml`, with nothing per install in it |
| `configure/` | The renderer (`go run ./deploy/configure` from `engine/`); client-side only, never prints a secret, applies nothing |
| `base/` | The manifests; the overlay adds the rest, so leave them alone unless the design changes |
| `base/rbac.yaml` | Role `jingles-controller`: Jobs, pods and their logs, ConfigMaps (agents discovery and retention), Secrets (per-run tokens) |
| `base/controller.yaml` | Deployment `jingles-controller`: `/healthz` on 8080, sandbox API on 8081, api-proxy on 8082 |
| `base/services.yaml` | `jingles-controller-internal`: 8081 and 8082, not routed |
| `base/networkpolicies.yaml` | Sandbox: deny all. Agent: DNS, the controller's 8081 and 8082, LiteLLM; no GitHub. Deps: DNS and 443 to `DEPS_EGRESS_CIDRS`. Controller: 8081 and 8082 from agent pods only |
| `base/pvc.yaml` | `jingles-engine-data`, 100Gi RWX |
| `verify/` | Jobs that prove sandbox pods have no secrets and no network, and agent pods no GitHub |
| `transcript.sh <run-id>` | Prints a run's transcript from the controller's PVC (`kubectl exec ... cat`); read-only |
| `generated/` | Output of configure (gitignored); `secrets/` holds real secrets |

## What goes where

- **`config.yaml`** (ConfigMap `jingles-config`, mutable, fixed name): `settings.yaml`, then the values from `jingles.env`, then every `config/agents/grants/*.yaml` in name order. Mappings they share are merged down to whole keys (a setting such as `fixer.rerun_flaky_once`, one agent's grant on one connection such as `agents.pr-fixer.github`, one connection's action or scope such as `connections.github.actions.pr.read`); a key set in two places fails the render and names both. The result is validated as the controller loads it. The controller and run pods mount it as a directory at `/etc/jingles`, so after an apply the kubelet swaps the file in place (within about a minute) and the controller reloads it without a restart; a config that fails validation keeps the last good one and alerts once.
- **Connections** (`connections:` in `config.yaml`): each is one use of an adapter, with its Secrets by role, its repos, its settings, and (from the grants files) its actions and scopes. Its name is the origin of its subjects and is the adapter's name alone or with a suffix (`github`, `github-jgchn`), so agent files find the adapter without the config. `settings.yaml` defines `github`, whose repos come from `REPOS` and whose `write` and `read` Secrets (`jingles-github`, `jingles-github-read`) configure renders. Grants are grouped by connection (`agents.pr-reviewer.github`); a grant on a connection other than the agent's source must name its reach (`target: repo` for reads, a scope with a `target:` for writes, or an action that names its own, as `slack.post` and the `jingles` API's reads do), or the render fails. `schedule` and `jingles` (read-only access to the engine's runs and audit log) are built in: no connection, and a grant on `jingles` needs none. Every connection Secret is mounted into the controller only, at `/var/run/jingles/connections/<connection>/<role>/`. For a second connection, add it to `settings.yaml` and create its Secrets yourself (`kubectl create secret generic jingles-github-jgchn --from-file=GITHUB_TOKEN=...`): the controller does not start until they exist. Each Secret holds one key, the role's token; a connection with only `write` reads with it too. Every connection's agents are watched, but api-proxy, review delivery, and pushes still serve only the `github` connection until that code moves behind the adapter. A Slack connection (adapter `slack`) has no repos or settings: each of its secret roles is a webhook, named by the role, whose Secret holds the URL, and its one action `slack.post: { webhook: <role> }` (or a list of roles) lets agents granted `act: [slack.post]` post there with `POST $JINGLES_PROXY/<connection>/post`. Alerts and pings go through the connection `alerts.connection` names, with `alerts.webhook` (Slack) or `alerts.issue` (GitHub); configure makes it from `ALERT_SINK`.
- **Agent files** (ConfigMap `jingles-agents-<hash>`, immutable, labeled `jingles.io/agents: "true"`, annotated with the commit it came from): every file directly in `config/agents/`, the code files included, never `grants/`. Each content change makes a new ConfigMap. The controller runs agents from the newest one that validates, pins one per run, and deletes all but the newest 5 and those a queued or running run pins. **Never apply with `--prune`**: it would delete versions runs still pin. configure fails on an agent file the controller would disable, and notes agents that have no grant (they stay off).
- **Secrets**: `jingles-github` (write token), `jingles-github-read`, `jingles-github-public` (optional), `jingles-litellm`, `jingles-slack-digest` (only with `SLACK_DIGEST_WEBHOOK_URL`), and the alerts connection's Secret: `jingles-slack-alerts` (the Slack webhook, connection `slack-alerts`) or `jingles-github-alerts` (the alert issue's token, connection `github-alerts`). Only the controller gets the GitHub tokens and alert secrets. `LITELLM_KEY` goes to the controller and to the LLM sidecar of run pods, never the agent's container. A run pod gets nothing else but its own token Secret, which the controller creates for the run and deletes after it.

- **The PVC** (`jingles-engine-data`, 100Gi): the store, mirrors, worktrees, run dirs, and per-run dependency caches. Once a day the controller deletes run dirs (transcripts included) 30 days after the run, audit entries after 90 days (never unsettled ones), a closed subject's snapshots once it closed longer than any agent's `closed_within`, and its pings and agents' state 90 days after the close, then gives the freed pages back with `PRAGMA incremental_vacuum`; it logs what it removed, and `retention:` in `settings.yaml` sets the windows. Nothing of a queued or running run is deleted. Scopes that prove Jingles' own past acts from the audit log (`jingles-closed`, `consented`) can only see back as far as `retention.audit`: an issue Jingles closed, or an ask made, longer ago than that can no longer be proven, so the reopen or assign it would allow is refused. A run's dependency cache is capped at `cluster.run_cache_size` (5Gi). The first start after the upgrade switches the store to `auto_vacuum=INCREMENTAL` with one `VACUUM`, which needs free space about the size of `jingles.db`.

Agent pods hold no GitHub token and have no route to GitHub: they reach GitHub through api-proxy with their per-run token. Nothing on the cluster accepts inbound traffic except the kubelet probes and the controller's two ports, which only agent pods may reach.

## 1. The image

`.github/workflows/image.yml` builds `engine/Dockerfile` for `linux/amd64` on every push to `main`, runs `scripts/engine-image-check.sh` in it as the cluster runs pods, and pushes `ghcr.io/jgchn/jingles:<full commit sha>` and `:main`. Pin a sha tag in `IMAGE`, so a later push can't change what the cluster runs. The package must be public, since the cluster pulls without credentials: after the first workflow run, open the package settings on GitHub (your profile, **Packages**, `jingles`, **Package settings**) and confirm **Change visibility** shows **Public**. To build by hand: `podman build --platform linux/amd64 -t "$IMAGE" -f engine/Dockerfile .` from the repo root (`make engine-image` builds for the local platform).

## 2. Tokens

All fine-grained PATs, resource owner of the watched repos, only those repos selected:

- `GITHUB_TOKEN` (write): Metadata read; Contents, Pull requests, Issues, and Actions read and write; Organization members read (team review requests); Workflows read and write only if a fix may touch `.github/workflows`. This covers every action the grants can name; the grants and api-proxy decide which are used. Blast radius: see `generic-agents.md`, Part 3.
- `GITHUB_READ_TOKEN`: Metadata, Contents, Pull requests, Issues, and Actions read, and Organization members read. api-proxy makes agent reads and scope fetches with it. A private watched repo needs both of the last two: without Actions read its CI runs, jobs, and logs can't be read, and without Organization members read `/user/teams` answers 403, so the assigner runs as if I were on no team (with a warning) and fails a PR that requested a team's review.
- `GITHUB_PUBLIC_TOKEN` (optional): Public repositories, read-only, for reads beyond the watched repos.
- `GITHUB_ALERTS_TOKEN` (only with `ALERT_SINK=github`): Issues write on the repo of `ALERT_ISSUE`.

## 3. Render, review, apply

```bash
cp engine/deploy/jingles.env.example engine/deploy/jingles.env
chmod 600 engine/deploy/jingles.env
$EDITOR engine/deploy/jingles.env
make engine-deploy-config
kubectl kustomize engine/deploy/generated | less
kubectl get networkpolicy
```

configure fails with a list of missing or `REPLACE_ME` values, on unknown keys, and on the retired switches `FIXER`, `ASSIGNER`, and `CI_APPROVER` (an agent runs when a grant names it; keep one off with `DISABLE_AGENTS`). Other retired keys are ignored with a note.

`DNS_NAMESPACE` (default `kube-system`) is the namespace of the cluster DNS pods, which agent and deps pods may reach on 53 and 5353; find it with `kubectl get pods -A -l k8s-app=kube-dns`, or use the DNS operator's namespace if the cluster has one. Check `DEPS_EGRESS_CIDRS` against `dig +short proxy.golang.org sum.golang.org storage.googleapis.com registry.npmjs.org`. NetworkPolicies add up: a policy that selects every pod and allows traffic (`allow-from-same-namespace`, or one with an empty `podSelector` and `policyTypes: [Egress]`) widens these, so narrow or remove it.

Apply it, and every later change, the same way:

```bash
kubectl apply -k engine/deploy/generated
```

A config change needs no restart. A new image, a Secret change, or a manifest change rolls the Deployment (Secrets: `kubectl rollout restart deployment/jingles-controller`).

### The daily digest

`daily-digest` posts one Slack message at 8am New York time about the last 24 hours of runs (runs per agent and their outcomes, PRs that reached READY, failures worth a look, the cost). It is off until you give it a channel:

1. In Slack, add an incoming webhook for the channel (an app with Incoming Webhooks; the URL starts with `https://hooks.slack.com/services/`). It takes `text`, unlike the alerts workflow webhook. Anyone with the URL can post there, so treat it as a secret.
2. Set `SLACK_DIGEST_WEBHOOK_URL` in `jingles.env` and render again. configure keeps the grant and the `slack-digest` connection from `config/agents/grants/digest.yaml` and renders Secret `jingles-slack-digest` with the URL; without the URL it drops both and notes that the digest stays off.
3. Apply as above; the Secret is new, so the Deployment rolls.

To turn it off again, clear the value (or add `daily-digest` to `DISABLE_AGENTS`) and apply.

## 4. First deploy

1. **Render** with `POSTING=manual` (the default), and review the overlay (section 3). In manual mode every agent write is refused except reviews, which stay your pending reviews on GitHub: the assigner's candidates wait (its `hold:` opens once the PR's posting mode is `auto`: `connections.github.settings.posting`, whose `default` is `POSTING` and whose `auto_authors` are always auto), and so do the CI approver's approvals in `CI_APPROVER_MODE=auto` and the hand-off of my drafts. A request api-proxy refuses for the mode, or one GitHub fails with a 401, 409, or 5xx, records no decision: the run fails and a later one tries again, so nothing is lost by leaving them on. Set `ISSUES_BACKFILL=false` when the open issues were already triaged; with it on, every open issue gets a run on an empty store (at most half of `limits.agent_jobs` at once, behind PR work and issue changes).
2. **Apply** and wait for the controller:
   ```bash
   kubectl apply -k engine/deploy/generated
   kubectl get pvc jingles-engine-data    # Bound
   kubectl rollout status deployment/jingles-controller --timeout=10m
   kubectl logs deployment/jingles-controller | grep "controller started"
   ```
   On its first cycles it clones the mirrors and gives every subject a first-sight baseline from markers on GitHub (the `sha=` of each agent's newest marked review stands in for its last head), so only what changed since its last review runs, and an empty store never reviews every open PR again.
3. **Verify** (section 5), and spot-check that run pods carry no GitHub token.
4. **The next day**, if the pending reviews look right: set `POSTING=auto`, then `make engine-deploy-config` and `kubectl apply -k engine/deploy/generated`. The controller reloads the config within a minute or so, and the assigner's held candidates run; no restart.

A run's transcript is `engine/deploy/transcript.sh <run-id>` (the id ends the run's Job name and is its `jingles.io/run-id` label, `kubectl get jobs -L jingles.io/run-id`).

## 5. Verify

```bash
kubectl apply -k engine/deploy/generated/verify
kubectl wait --for=condition=complete --timeout=5m job -l jingles.io/verify=true
kubectl logs job/jingles-verify-sandbox     # last line: VERIFY: PASS
kubectl logs job/jingles-verify-agent       # last line: VERIFY: PASS
kubectl delete -k engine/deploy/generated/verify
```

`jingles-verify-sandbox` must find no secret env vars, no service account token, no secret mounts, no DNS, and no route to GitHub, the internet, the Kubernetes API, or the controller. `jingles-verify-agent`, labeled like a run pod, must resolve DNS and reach LiteLLM, but reach neither GitHub, the internet, nor the Kubernetes API. If `wait` times out, a Job failed: read its `FAIL` lines.

Run pods once they start:

```bash
kubectl get pods -l jingles.io/role=agent -o jsonpath='{range .items[*]}{.metadata.name}{" "}{.spec.containers[*].env[*].name}{"\n"}{end}' | grep -E 'GITHUB_(READ_)?TOKEN|SLACK' && echo "a secret leaked into a run pod"
```

### To verify on the cluster

- [ ] The cluster supports native sidecars (Kubernetes 1.29+): a run pod's `llm-proxy` init container keeps running and the agent container starts after its startup probe.
- [ ] `LITELLM_IP` is the address run pods connect to (the verify Job reports the address LiteLLM's host resolves to).
- [ ] Kubelet probes reach `/healthz` on 8080 under the ingress policy (the pod goes Ready).
- [ ] A deps Job completes: `DEPS_EGRESS_CIDRS` covers the Go proxy and npm registry.
- [ ] `jingles-engine-data` is writable by an arbitrary non-root UID in group 0 (the controller creates `/data/jingles.db`).
- [ ] An edit to `settings.yaml` applied with `kubectl apply -k` shows up as `config.yaml reloaded` in the controller's log without a restart.
- [ ] A changed agent file applied makes a new `jingles-agents-<hash>` ConfigMap, which new runs pin.

## Removing everything

```bash
kubectl delete -k engine/deploy/generated   # includes the Secrets and the PVC with all Go state on it
kubectl delete configmap -l jingles.io/agents=true
kubectl delete job -l app.kubernetes.io/name=jingles
```
