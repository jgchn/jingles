# Deploying Jingles

Every value specific to one install, secrets included, goes in one file, `deploy/jingles.env`. `make engine-deploy-config` renders it, with `settings.yaml`, `config/agents/`, `config/agents/grants/`, the engine's manifests in `engine/deploy/`, and the adapters' source in `adapters/`, into kustomize overlays in `deploy/generated/`; you review them and apply them yourself. Nothing here creates cluster-scoped objects, so namespace admin is enough.

| Path | What it is |
|---|---|
| `../engine/Dockerfile` | One image for the controller, run pods, their LLM sidecar, and sandbox, deps, and verify Jobs |
| `../runtime/Dockerfile` | The adapter runtime image: Go and the supervisor that builds and runs a connection's adapter from its ConfigMap; no adapter code |
| `../.github/workflows/image.yml` | Builds and checks the image on every push to `main`, then pushes `ghcr.io/jgchn/jingles:<sha>` and `:main` |
| `../.github/workflows/runtime-image.yml` | The same for `runtime/Dockerfile`: `ghcr.io/jgchn/jingles-adapter-runtime:<sha>` and `:main` |
| `kind/` | The kind end-to-end deploy (`scripts/kind-e2e.sh`, run by `e2e.yml`): its `jingles.env`, the mock connections, a hostPath volume as the RWX PVC, and a script agent |
| `../engine/deploy/image/requirements-repos.txt` | Hash-pinned Python test deps of the reviewed repos, for the sandbox |
| `configure/` | The renderer (`make engine-deploy-config`, run from the repo root), a Go module of its own: it finds every adapter in `adapters/` (a module whose root package is main), builds it, reads its Info with `-self-check`, checks `config.yaml` and the agent files with each over the RPC, and packs each adapter's source; client-side only, never prints a secret, applies nothing |
| `../adapters/<name>/deploy.yaml` | What `jingles.env` holds for that adapter and what configure renders from it: its keys, `config.yaml` values, Secrets, connections that need a key, and its alerts sink |
| `jingles.env.example` | Every deploy value with its meaning; copy to `jingles.env` (gitignored) |
| `settings.yaml` | The settings half of `config.yaml`, with nothing per install in it |
| `../engine/deploy/base/` | The engine's manifests; the overlay adds the rest, so leave them alone unless the design changes |
| `../engine/deploy/base/rbac.yaml` | Role `jingles-controller`: Jobs, pods and their logs, ConfigMaps (agents discovery and retention), Secrets (per-run tokens) |
| `../engine/deploy/base/controller.yaml` | Deployment `jingles-controller`: `/healthz` on 8080, sandbox API on 8081, api-proxy on 8082, host API on 8083 |
| `../engine/deploy/base/services.yaml` | `jingles-controller-internal`: 8081, 8082, and 8083, not routed |
| `../engine/deploy/base/serviceaccounts.yaml` | `jingles-controller`; `jingles-agent` and `jingles-adapter`, with no token and no RoleBinding |
| `../engine/deploy/base/networkpolicies.yaml` | Sandbox: deny all. Agent: DNS, the controller's 8081 and 8082, LiteLLM; no outside system. Deps: DNS and 443 to `DEPS_EGRESS_CIDRS`. Adapter: 8090 from the controller only; DNS, the controller's 8083, and 443 to `DEPS_EGRESS_CIDRS` and `ADAPTER_EGRESS_CIDRS`. Controller: 8081 and 8082 from agent pods, 8083 from adapter pods |
| `../engine/deploy/base/pvc.yaml` | `jingles-engine-data`, 100Gi RWX |
| `../engine/deploy/verify/` | Jobs that prove sandbox pods have no secrets and no network, and agent pods no route out but LiteLLM |
| `transcript.sh <run-id>` | Prints a run's transcript from the controller's PVC (`kubectl exec ... cat`); read-only |
| `generated/` | Output of configure (gitignored); `secrets/` holds real secrets; `adapters/` is the adapter pods' own overlay, which the main one includes |
| `adapter-tokens.key` | The key configure derives each connection's adapter token from, made on the first render (gitignored, 0600) |

Before these moved here, `jingles.env`, `adapter-tokens.key`, and `generated/` were under `engine/deploy/`; configure refuses to render until you move the first two here (keep the key, or every adapter token changes).

## What goes where

- **`config.yaml`** (ConfigMap `jingles-config`, mutable, fixed name): `settings.yaml`, then the values from `jingles.env`, then every `config/agents/grants/*.yaml` in name order. Mappings they share are merged down to whole keys (a setting such as `limits.agent_jobs`, an agent setting such as `agent_settings.ci_rerunner.max_reruns`, one agent's grant on one connection such as `agents.pr-fixer.github`, one connection's action or scope such as `connections.github.actions.pr.read`); a key set in two places fails the render and names both. The result is validated as the controller loads it. The controller and run pods mount it as a directory at `/etc/jingles`, so after an apply the kubelet swaps the file in place (within about a minute) and the controller reloads it without a restart; a config that fails validation keeps the last good one and alerts once.
- **Connections** (`connections:` in `config.yaml`): each is one use of an adapter, with its Secrets by role, its `scope:` (what it reaches, which its adapter interprets: a GitHub connection's repos; `repos:` is a deprecated spelling), its settings, and (from the grants files) its actions and scopes. Its name is the origin of its subjects and is the adapter's name alone or with a suffix (`github`, `github-jgchn`), so agent files find the adapter without the config. `settings.yaml` defines `github`, whose scope (its repos) comes from `REPOS` and whose `write` and `read` Secrets (`jingles-github`, `jingles-github-read`) configure renders. Grants are grouped by connection (`agents.pr-reviewer.github`); a grant on a connection other than the agent's source must name its reach (`target: repo` for reads, a scope with a `target:` for writes, or an action that names its own, as `slack.post` and the `jingles` API's reads do), or the render fails. `schedule` and `jingles` (read-only access to the engine's runs and audit log) are built-in adapters (`Builtin` in their Info): configure adds a connection named after each (`connections.schedule: { adapter: schedule }`) unless `settings.yaml` has it, they take no Secrets, and a grant on `jingles` needs no reach. A connection's Secrets are mounted only into its own adapter pod, at `/var/run/jingles/connections/<connection>/<role>/`; never into the controller. A connection with `like: <other>` is another use of the other's adapter: it takes the other's actions, scopes, and settings where it sets none, and each agent's grant there (only those of the agents its `agents:` lists, when set), and an agent whose source is the other watches it too. For repos of another owner, list a name per owner in `GITHUB_CONNECTIONS` (`jgchn`), with its `GITHUB_JGCHN_REPOS`, `GITHUB_JGCHN_TOKEN`, `GITHUB_JGCHN_READ_TOKEN`, and optionally `GITHUB_JGCHN_AGENTS`: configure renders connection `github-jgchn`, like `github`, its Secrets (`jingles-github-jgchn`, `jingles-github-jgchn-read`), and its own adapter pod. Any other connection you add to `settings.yaml` yourself, and create its Secrets (`kubectl create secret generic <name> --from-file=TOKEN=...`): its adapter pod does not start until they exist. Each Secret holds one key, the role's token; a connection with only `write` reads with it too. A Slack connection (adapter `slack`) has no scope or settings: each of its secret roles is a webhook, named by the role, whose Secret holds the URL, and its one action `slack.post: { webhook: <role> }` (or a list of roles) lets agents granted `act: [slack.post]` post there with `POST $JINGLES_PROXY/<connection>/post`. Alerts and pings go through the connection `alerts.connection` names, to `alerts.to`, which its adapter checks (a Slack webhook role, a GitHub issue `owner/repo#N`); configure makes it from `ALERT_SINK`.
- **Adapter pods** (`generated/adapters/`): per adapter a ConfigMap `jingles-adapter-<adapter>-<hash>` (immutable, labeled `jingles.io/adapter-source`), whose `source.tar.gz` is the adapter's Go source and adapterkit's, only the packages its build and its run-pod tools reach, with no tests; per connection, and for the built-ins `schedule` and `jingles`, a Deployment and Service `jingles-adapter-<connection>` on 8090 from `RUNTIME_IMAGE`. The pod builds the source into its cache on the PVC (`cache/adapters/<connection>`, skipped when the source is unchanged), self-checks it, builds the run-pod tools its Info lists (`Info.Tools`, such as GitHub's `jingles-gh`) into `tools/<key>/` there and points `tools/current` at them, and serves; the controller mounts a run's tools read-only at `/opt/jingles/tools/<connection>` and keeps a run queued until they exist; it mounts its source, its own Secrets and token, its data dir (`adapters/<connection>/` on the PVC: the GitHub adapter's mirrors), and, when its Info's `Pod.ReadRuns` says so (GitHub's push reads the bundle a run leaves), the run dirs read-only. A new source is a new pod spec: the Deployment rolls with `maxUnavailable: 0`, and the new pod turns ready only once its build and self-check pass, so on a failure the old pod keeps serving and one alert says why. Builds download modules through `proxy.golang.org`; Each adapter's Info (`Pod`) sets its memory, CPU, and the Secret env it takes (GitHub 512Mi request and 1Gi limit, which a cold build needs; others default to 256Mi and 512Mi); `ADAPTER_MEMORY` overrides the memory. The controller reaches each at `cluster.adapter_url`, and each calls the controller's host API (8083) with its connection's token.
- **Agent files** (ConfigMap `jingles-agents-<hash>`, immutable, labeled `jingles.io/agents: "true"`, annotated with the commit it came from): every file directly in `config/agents/`, the code files included, never `grants/`. Each content change makes a new ConfigMap. The controller runs agents from the newest one that validates, pins one per run, and deletes all but the newest 5 and those a queued or running run pins. **Never apply with `--prune`**: it would delete versions runs still pin. configure fails on an agent file the controller would disable, and notes agents that have no grant (they stay off).
- **Secrets**: `jingles-github` (write token), `jingles-github-read`, `jingles-github-public` (optional), `jingles-litellm`, `jingles-slack-digest` (only with `SLACK_DIGEST_WEBHOOK_URL`), and the alerts connection's Secret: `jingles-slack-alerts` (the Slack webhook, connection `slack-alerts`) or `jingles-github-alerts` (the alert issue's token, connection `github-alerts`). Only each connection's adapter pod gets its tokens and webhooks (the github connection's also takes `jingles-github-public`); the controller gets none. `LITELLM_KEY` goes to the controller and to the LLM sidecar of run pods, never the agent's container. A run pod gets nothing else but its own token Secret, which the controller creates for the run and deletes after it. Each connection and built-in also has `jingles-adapter-<connection>` (key `token`), which its adapter pod and the controller mount and both directions of the RPC carry; configure derives it from `adapter-tokens.key`, so it stays the same across renders. To rotate the tokens, delete that file, render, apply, and restart the controller and the adapter pods.

- **The PVC** (`jingles-engine-data`, 100Gi): the store, mirrors, worktrees, run dirs, and per-run dependency caches. Once a day the controller deletes run dirs (transcripts included) 30 days after the run, audit entries after 90 days (never unsettled ones), a closed subject's snapshots once it closed longer than any agent's `closed_within`, and its pings and agents' state 90 days after the close, then gives the freed pages back with `PRAGMA incremental_vacuum`; it logs what it removed, and `retention:` in `settings.yaml` sets the windows. Nothing of a queued or running run is deleted. Scopes that prove Jingles' own past acts from the audit log (`jingles-closed`, `consented`) can only see back as far as `retention.audit`: an issue Jingles closed, or an ask made, longer ago than that can no longer be proven, so the reopen or assign it would allow is refused. A run's dependency cache is capped at `cluster.run_cache_size` (3Gi). The first start after the upgrade switches the store to `auto_vacuum=INCREMENTAL` with one `VACUUM`, which needs free space about the size of `jingles.db`.

Agent pods hold no GitHub token and have no route to GitHub: they reach GitHub through api-proxy with their per-run token, which forwards to the GitHub adapter's pod. Nothing on the cluster accepts inbound traffic except the kubelet probes, the controller's two ports for agent pods and its host API for adapter pods, and the adapter pods' 8090 for the controller.

## 1. The image

`.github/workflows/image.yml` builds `engine/Dockerfile` for `linux/amd64` on every push to `main`, runs `scripts/engine-image-check.sh` in it as the cluster runs pods, and pushes `ghcr.io/jgchn/jingles:<full commit sha>` and `:main`. Pin a sha tag in `IMAGE`, so a later push can't change what the cluster runs. The package must be public, since the cluster pulls without credentials: after the first workflow run, open the package settings on GitHub (your profile, **Packages**, `jingles`, **Package settings**) and confirm **Change visibility** shows **Public**. To build by hand: `podman build --platform linux/amd64 -t "$IMAGE" -f engine/Dockerfile .` from the repo root (`make engine-image` builds for the local platform).

`RUNTIME_IMAGE` is the adapter runtime, built the same way from `runtime/Dockerfile` (`make runtime-image`; `make runtime-image-check` checks it as the cluster runs adapter pods, the GitHub mirror's memory included). `.github/workflows/runtime-image.yml` builds, checks, and pushes it as `image.yml` does the engine's, to `ghcr.io/jgchn/jingles-adapter-runtime:<sha>` (make that package public too). Pin it to a sha tag or digest too. It holds no adapter code, so it changes only with Go or the supervisor.

`e2e.yml` deploys both on kind, with every adapter wired to its mock connection, on each change to the code they hold (`scripts/kind-e2e.sh`, which also runs locally with kind and docker or podman; the top README.md says how).

## 2. Tokens

All fine-grained PATs, resource owner of the watched repos, only those repos selected:

- `GITHUB_TOKEN` (write): Metadata read; Contents, Pull requests, Issues, and Actions read and write; Organization members read (team review requests); Workflows read and write only if a fix may touch `.github/workflows`. This covers every action the grants can name; the grants and api-proxy decide which are used. Blast radius: see `DESIGN.md`, section 8 (GitHub tokens).
- `GITHUB_READ_TOKEN`: Metadata, Contents, Pull requests, Issues, and Actions read, and Organization members read. api-proxy makes agent reads and scope fetches with it. A private watched repo needs both of the last two: without Actions read its CI runs, jobs, and logs can't be read, and without Organization members read `/user/teams` answers 403, so the assigner runs as if I were on no team (with a warning) and fails a PR that requested a team's review.
- `GITHUB_<NAME>_TOKEN` and `GITHUB_<NAME>_READ_TOKEN`, one pair per `GITHUB_CONNECTIONS` name: as `GITHUB_TOKEN` and `GITHUB_READ_TOKEN`, with that owner as resource owner and only its repos (`GITHUB_<NAME>_REPOS`) selected.
- `GITHUB_PUBLIC_TOKEN` (optional): Public repositories, read-only, for reads beyond the watched repos.
- `GITHUB_ALERTS_TOKEN` (only with `ALERT_SINK=github`): Issues write on the repo of `ALERT_ISSUE`.

## 3. Render, review, apply

```bash
cp deploy/jingles.env.example deploy/jingles.env
chmod 600 deploy/jingles.env
$EDITOR deploy/jingles.env
make engine-deploy-config
kubectl kustomize deploy/generated | less
kubectl get networkpolicy
```

configure fails with a list of missing or `REPLACE_ME` values, on unknown keys, and on the retired switches `FIXER`, `ASSIGNER`, and `CI_APPROVER` (an agent runs when a grant names it; keep one off with `DISABLE_AGENTS`). Other retired keys are ignored with a note.

`DNS_NAMESPACE` (default `kube-system`) is the namespace of the cluster DNS pods, which agent and deps pods may reach on 53 and 5353; find it with `kubectl get pods -A -l k8s-app=kube-dns`, or use the DNS operator's namespace if the cluster has one. Check `DEPS_EGRESS_CIDRS` against `dig +short proxy.golang.org sum.golang.org storage.googleapis.com registry.npmjs.org`. NetworkPolicies add up: a policy that selects every pod and allows traffic (`allow-from-same-namespace`, or one with an empty `podSelector` and `policyTypes: [Egress]`) widens these, so narrow or remove it.

Apply it, and every later change, the same way:

```bash
kubectl apply -k deploy/generated
```

A config change needs no restart. A new image or a manifest change rolls the Deployment; after a Secret change, restart what mounts it (`kubectl rollout restart deployment/jingles-adapter-<connection>`, or `deployment/jingles-controller` for `jingles-litellm`). A new connection adds its token mount, so the controller rolls.

An adapter change (anything under `adapters/` or the adapterkit packages it builds with) needs only the adapters overlay, which leaves the controller alone:

```bash
make engine-deploy-config
kubectl apply -k deploy/generated/adapters
kubectl rollout status deployment/jingles-adapter-github
```

If the new source fails to build or self-check, the new pod stays unready, the old one keeps serving, and the alert names the error. To roll back, render from the old commit and apply its adapters overlay again; its ConfigMap is still there, since applies never delete one. Old source ConfigMaps pile up; delete those no Deployment names with `kubectl get configmap -l jingles.io/adapter-source`.

### The daily digest

`daily-digest` posts one Slack message at 8am New York time about the last 24 hours of runs (runs per agent and their outcomes, PRs that reached READY, failures worth a look, the cost). It is off until you give it a channel:

1. In Slack, add an incoming webhook for the channel (an app with Incoming Webhooks; the URL starts with `https://hooks.slack.com/services/`). It takes `text`, unlike the alerts workflow webhook. Anyone with the URL can post there, so treat it as a secret.
2. Set `SLACK_DIGEST_WEBHOOK_URL` in `jingles.env` and render again. configure keeps the grant and the `slack-digest` connection from `config/agents/grants/digest.yaml` and renders Secret `jingles-slack-digest` with the URL; without the URL it drops both and notes that the digest stays off.
3. Apply as above; the Secret is new, so the Deployment rolls.

To turn it off again, clear the value (or add `daily-digest` to `DISABLE_AGENTS`) and apply.

## 4. First deploy

1. **Render**, and review the overlay (section 3). `POSTING=auto` and `CI_APPROVER_MODE=auto` are the defaults: reviews, approvals, and reactions post, and the fixer, assigner, CI approver, and hand-off act. To try a new install first, render with `POSTING=manual`. In manual mode every agent write is refused except reviews, which stay your pending reviews on GitHub: the assigner's candidates wait (its `hold:` opens once the PR's posting mode is `auto`: `connections.github.settings.posting`, whose `default` is `POSTING` and whose `auto_authors` are always auto), and so do the CI approver's approvals in `CI_APPROVER_MODE=auto` and the hand-off of my drafts. A request api-proxy refuses for the mode, or one GitHub fails with a 401, 409, or 5xx, records no decision: the run fails and a later one tries again, so nothing is lost by leaving them on. Set `ISSUES_BACKFILL=false` when the open issues were already triaged; with it on, every open issue gets a run on an empty store (at most half of `limits.agent_jobs` at once, behind PR work and issue changes).
2. **Apply** and wait for the controller:
   ```bash
   kubectl apply -k deploy/generated
   kubectl get pvc jingles-engine-data    # Bound
   kubectl rollout status deployment/jingles-controller --timeout=10m
   kubectl wait --for=condition=available deployment -l jingles.io/role=adapter --timeout=10m
   kubectl logs deployment/jingles-controller | grep "controller started"
   ```
   Each adapter pod's first start downloads modules and builds its adapter (about half a minute for GitHub); a later start with the same source reuses the build. On its first cycles the GitHub adapter clones the mirrors and the controller gives every subject a first-sight baseline from markers on GitHub (the `sha=` of each agent's newest marked review stands in for its last head), so only what changed since its last review runs, and an empty store never reviews every open PR again.
3. **Verify** (section 5), and spot-check that run pods carry no GitHub token.
4. **If you started with `POSTING=manual`**, once the pending reviews look right: set `POSTING=auto` (or delete the line), then `make engine-deploy-config` and `kubectl apply -k deploy/generated`. The controller reloads the config within a minute or so, and the assigner's held candidates run; no restart.

A run's transcript is `deploy/transcript.sh <run-id>` (the id ends the run's Job name and is its `jingles.io/run-id` label, `kubectl get jobs -L jingles.io/run-id`).

## 5. Verify

```bash
kubectl apply -k deploy/generated/verify
kubectl wait --for=condition=complete --timeout=5m job -l jingles.io/verify=true
kubectl logs job/jingles-verify-sandbox     # last line: VERIFY: PASS
kubectl logs job/jingles-verify-agent       # last line: VERIFY: PASS
kubectl delete -k deploy/generated/verify
```

`jingles-verify-sandbox` must find no secret env vars, no service account token, no secret mounts, no DNS, and no route to the internet, the Kubernetes API, or the controller. `jingles-verify-agent`, labeled like a run pod, must resolve DNS (`example.com`) and reach LiteLLM, but reach neither the address it resolved, the internet, nor the Kubernetes API, so no outside system such as GitHub. If `wait` times out, a Job failed: read its `FAIL` lines.

Run pods once they start:

```bash
kubectl get pods -l jingles.io/role=agent -o jsonpath='{range .items[*]}{.metadata.name}{" "}{.spec.containers[*].env[*].name}{"\n"}{end}' | grep -E 'GITHUB_(READ_)?TOKEN|SLACK' && echo "a secret leaked into a run pod"
```

### To verify on the cluster

- [ ] The cluster supports native sidecars (Kubernetes 1.29+): a run pod's `llm-proxy` init container keeps running and the agent container starts after its startup probe.
- [ ] `LITELLM_IP` is the address run pods connect to (the verify Job reports the address LiteLLM's host resolves to).
- [ ] Kubelet probes reach `/healthz` on 8080 under the ingress policy (the pod goes Ready), and adapter pods' `/readyz` on 8091 under theirs.
- [ ] Every `jingles-adapter-*` Deployment turns ready: its build reaches `proxy.golang.org` (`DEPS_EGRESS_CIDRS`) and the controller's host API, and the controller logs each adapter's first report.
- [ ] A deps Job completes: `DEPS_EGRESS_CIDRS` covers the Go proxy and npm registry.
- [ ] `jingles-engine-data` is writable by an arbitrary non-root UID in group 0 (the controller creates `/data/jingles.db`).
- [ ] An edit to `settings.yaml` applied with `kubectl apply -k` shows up as `config.yaml reloaded` in the controller's log without a restart.
- [ ] A changed agent file applied makes a new `jingles-agents-<hash>` ConfigMap, which new runs pin.

## Removing everything

```bash
kubectl delete -k deploy/generated   # includes the Secrets and the PVC with all Go state on it
kubectl delete configmap -l jingles.io/agents=true
kubectl delete configmap -l jingles.io/adapter-source
kubectl delete job -l app.kubernetes.io/name=jingles
```

## Watching a deploy

To follow the controller and its runs after an apply:

```bash
kubectl -n <namespace> logs deploy/jingles-controller -f   # the controller's log
kubectl -n <namespace> get jobs -w                          # run Jobs as they start and finish
make go-test                                                # every Go module's tests, before you apply
```
