# Deploying the Go controller

Every value specific to one install, secrets included, goes in one file, `engine/deploy/jingles.env`. `make engine-deploy-config` renders it, with `settings.yaml`, `config/agents/`, and `config/agents/grants/`, into kustomize overlays in `engine/deploy/generated/`; you review them and apply them yourself. Nothing here creates cluster-scoped objects, so namespace admin is enough. The Python deploy in `deploy/` stays as it is until the Python controller is deleted.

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
| `base/pvc.yaml` | `jingles-engine-data`, 100Gi RWX, a new volume beside the Python controller's `jingles-data` |
| `verify/` | Jobs that prove sandbox pods have no secrets and no network, and agent pods no GitHub |
| `cutover/` | The one-time `jingles-import` Job |
| `generated/` | Output of configure (gitignored); `secrets/` holds real secrets |

## What goes where

- **`config.yaml`** (ConfigMap `jingles-config`, mutable, fixed name): `settings.yaml`, then the values from `jingles.env`, then every `config/agents/grants/*.yaml` in name order. Sections they share (`agents`, `actions`, `scopes`) are merged; a key set in two places fails the render and names both. The result is validated as the controller loads it. The controller and run pods mount it as a directory at `/etc/jingles`, so after an apply the kubelet swaps the file in place (within about a minute) and the controller reloads it without a restart; a config that fails validation keeps the last good one and alerts once.
- **Agent files** (ConfigMap `jingles-agents-<hash>`, immutable, labeled `jingles.io/agents: "true"`, annotated with the commit it came from): every file directly in `config/agents/`, the code files included, never `grants/`. Each content change makes a new ConfigMap. The controller runs agents from the newest one that validates, pins one per run, and deletes all but the newest 5 and those a queued or running run pins. **Never apply with `--prune`**: it would delete versions runs still pin. configure fails on an agent file the controller would disable, and notes agents that have no grant (they stay off).
- **Secrets**: `jingles-github` (write token), `jingles-github-read`, `jingles-github-public` (optional), `jingles-litellm`, and `jingles-alerts` (the Slack webhook or the alert issue's token). Only the controller gets the GitHub tokens and alert secrets. `LITELLM_KEY` goes to the controller and to the LLM sidecar of run pods, never the agent's container. A run pod gets nothing else but its own token Secret, which the controller creates for the run and deletes after it.

- **The PVC** (`jingles-engine-data`, 100Gi): the store, mirrors, worktrees, run dirs, and per-run dependency caches. Once a day the controller deletes run dirs (transcripts included) 30 days after the run, audit entries after 90 days (never unsettled ones), a closed subject's snapshots once it closed longer than any agent's `closed_within`, and its pings and agents' state 90 days after the close, then gives the freed pages back with `PRAGMA incremental_vacuum`; it logs what it removed, and `retention:` in `settings.yaml` sets the windows. Nothing of a queued or running run is deleted. A run's dependency cache is capped at `cluster.run_cache_size` (5Gi). The first start after the upgrade switches the store to `auto_vacuum=INCREMENTAL` with one `VACUUM`, which needs free space about the size of `jingles.db`.

Agent pods hold no GitHub token and have no route to GitHub: they reach GitHub through api-proxy with their per-run token. Nothing on the cluster accepts inbound traffic except the kubelet probes and the controller's two ports, which only agent pods may reach.

## 1. The image

`.github/workflows/image.yml` builds `engine/Dockerfile` for `linux/amd64` on every push to `main`, runs `scripts/engine-image-check.sh` in it as the cluster runs pods, and pushes `ghcr.io/jgchn/jingles:<full commit sha>` and `:main`. Pin a sha tag in `IMAGE`. The package must be public, since the cluster pulls without credentials (the Python deploy's README, section 1). To build by hand: `podman build --platform linux/amd64 -t "$IMAGE" engine` (`make engine-image` builds for the local platform).

## 2. Tokens

All fine-grained PATs, resource owner of the watched repos, only those repos selected:

- `GITHUB_TOKEN` (write): Metadata read; Contents, Pull requests, Issues, and Actions read and write; Organization members read (team review requests); Workflows read and write only if a fix may touch `.github/workflows`. This covers every action the grants can name; the grants and api-proxy decide which are used. Blast radius: see `generic-agents.md`, Part 3.
- `GITHUB_READ_TOKEN`: Metadata, Contents, Pull requests, Issues, and Actions read, and Organization members read. api-proxy makes agent reads and scope fetches with it. A private watched repo needs both of the last two: without Actions read its CI runs, jobs, and logs can't be read, and without Organization members read `/user/teams` answers 403, so the assigner runs as if I were on no team (with a warning) and fails a PR that requested a team's review.
- `GITHUB_PUBLIC_TOKEN` (optional): Public repositories, read-only, for reads beyond the watched repos.
- `GITHUB_ALERTS_TOKEN` (only with `ALERT_SINK=github`): Issues write on the repo of `ALERT_ISSUE`.

The Python deploy's `GITHUB_TOKEN` and `GITHUB_READ_TOKEN` can be reused; widen either first if it lacks a permission above (the Python read token had no Actions or Organization members read).

## 3. Render, review, apply

```bash
cp engine/deploy/jingles.env.example engine/deploy/jingles.env
chmod 600 engine/deploy/jingles.env
$EDITOR engine/deploy/jingles.env
make engine-deploy-config
kubectl kustomize engine/deploy/generated | less
oc get networkpolicy
```

configure fails with a list of missing or `REPLACE_ME` values, on unknown keys, and on the Python switches `FIXER`, `ASSIGNER`, and `CI_APPROVER` (an agent now runs when a grant names it; keep one off with `DISABLE_AGENTS`). Other keys of the Python `jingles.env` are ignored with a note, so the old file can be copied and trimmed.

Check `DEPS_EGRESS_CIDRS` against `dig +short proxy.golang.org sum.golang.org storage.googleapis.com registry.npmjs.org`. NetworkPolicies add up: a policy that selects every pod and allows traffic (`allow-from-same-namespace`, or one with an empty `podSelector` and `policyTypes: [Egress]`) widens these, so narrow or remove it.

After the cutover, apply every change the same way:

```bash
oc apply -k engine/deploy/generated
```

A config change needs no restart. A new image, a Secret change, or a manifest change rolls the Deployment (Secrets: `oc rollout restart deployment/jingles-controller`).

## 4. Cutover from the Python controller

A straight replace: the two never run at once. The Go controller keeps its state on its own volume, so the Python controller's volume and database stay as they were for a rollback.

0. **Before the Go rewrite merges to `main`**, pin the Python controller's agent config to the last commit before the merge. It syncs `config/agents/` from `main` every 5 minutes, and would reject the Go agent files and alert; pinned, it stays quiet, and a rollback gets the files it ran with.
   ```bash
   git tag python-last <the main commit before the merge> && git push origin python-last
   # in deploy/jingles.env: CLAUDE_CONFIG_REF=python-last
   make deploy-config && oc apply -k deploy/generated
   oc rollout restart deployment/jingles-controller
   ```
1. **Render** with `POSTING=manual` (the default) and `ISSUES_BACKFILL=false`, and review the overlay (section 3):
   - In manual mode the assigner's candidates wait (its `hold:` opens once `posting.others_prs` is `auto`), and so do the CI approver's approvals in `CI_APPROVER_MODE=auto` and the hand-off of my drafts (until `posting.my_prs` is `auto`). A request api-proxy refuses for the mode, or one GitHub fails with a 401, 409, or 5xx, records no decision: the run fails and a later one tries again. Nothing is lost by leaving them on.
   - With `ISSUES_BACKFILL=false` the issue reviewer's first sight runs only for an issue opened after the Go controller first watched its repo, and for an open issue with an ask Python made, which waits for a reaction or `issues.ask_timeout` like any other ask. With it on, every open issue gets a run on an empty store (at most half of `limits.agent_jobs` at once, behind PR work and issue changes), but the Python controller already triaged them, and in manual mode those runs could post nothing, so leave it off.
2. **Stop the Python controller**, wait for its pod to go, then delete the Jobs it left running (agent runs, and their sandbox and deps Jobs), which would otherwise finish with no controller to read them:
   ```bash
   oc scale deployment/jingles-controller --replicas=0
   oc wait --for=delete pod -l app.kubernetes.io/name=jingles,jingles.io/role=controller --timeout=5m
   oc delete job -l 'app.kubernetes.io/name=jingles,jingles.io/role in (agent,sandbox,deps)'
   ```
3. **Apply everything but the Deployment**: the Go `jingles-config`, the agents ConfigMap, Secrets, Role, Service, NetworkPolicies, and the new PVC. Nothing starts yet.
   ```bash
   oc apply -k engine/deploy/generated -l 'jingles.io/role!=controller'
   oc get pvc jingles-engine-data    # Bound
   ```
4. **Dry run the import** and read what it would write, and the GitHub report: for each open PR, the newest head each agent's marked reviews name, which the engine reads as that agent's last head at first sight. A PR whose reviewer head is current is not reviewed again; one at an older head gets a review once its CI is green. If every PR says `no marked review`, today's markers did not parse: stop and fix that first, or every open PR gets reviewed again.
   ```bash
   oc apply -k engine/deploy/generated/cutover/plan
   oc wait --for=condition=complete --timeout=10m job/jingles-import-plan
   oc logs job/jingles-import-plan
   ```
5. **Import**: the assigner's and CI approver's decisions from the Python `assignments` and `ci_approvals`, the commit email cache, and those agents' last heads, into the Go store on `jingles-engine-data`. Not carried: the fixer's round counts (the engine counts anew), review drafts Python never posted, and Python's open issue asks (the issue reviewer finds them on GitHub at first sight). It refuses a Go store that already tracks subjects, since it never replaces what is there, and a paused Python controller, since the Go one starts unpaused: resume it before step 2, or add `--force` to the Job's command in `engine/deploy/cutover/import.yaml` and render again.
   ```bash
   oc apply -k engine/deploy/generated/cutover/run
   oc wait --for=condition=complete --timeout=10m job/jingles-import
   oc logs job/jingles-import     # ends with "imported: ..." and the GitHub report
   ```
6. **Start the Go controller**: applying the whole overlay replaces the Python Deployment's spec with the Go one (same name and selector).
   ```bash
   oc apply -k engine/deploy/generated
   oc rollout status deployment/jingles-controller --timeout=10m
   oc logs deployment/jingles-controller | grep "controller started"
   ```
   On its first cycles it clones the mirrors into the new volume and gives every subject a first-sight baseline from markers on GitHub, so only what changed since its last review runs. Reviews stay your pending reviews; every other write is refused.
7. **Verify** (section 5), and spot-check that run pods carry no GitHub token.
8. **The next day**, if the pending reviews look right: set `POSTING=auto` (leave `ISSUES_BACKFILL=false`: new issues are triaged without it, and backfill only acts at first sight), then `make engine-deploy-config` and `oc apply -k engine/deploy/generated`. The controller reloads the config within a minute or so, and the assigner's held candidates run; no restart.
9. **Clean up** once nothing needs the logs: `oc delete job jingles-import jingles-import-plan`.

**Rollback** (any time before the Python controller is deleted):

1. Stop the Go controller and delete the Jobs it left running:
   ```bash
   oc scale deployment/jingles-controller --replicas=0
   oc wait --for=delete pod -l app.kubernetes.io/name=jingles,jingles.io/role=controller --timeout=5m
   oc delete job -l 'app.kubernetes.io/name=jingles,jingles.io/role in (agent,sandbox,deps)'
   ```
2. Discard the Go controller's pending reviews. Python's marker is `<!-- pr-reviewer sha=... draft=N -->` and Go's is `<!-- pr-reviewer run=N call=K sha=... -->`, so Python would not know them as its own. Only I see my pending reviews, so run this logged in to `gh` as `GITHUB_USER`, for each watched repo:
   ```bash
   repo=inference-sim/inference-sim
   for n in $(gh api "repos/$repo/pulls?state=open&per_page=100" --paginate --jq '.[].number'); do
     gh api "repos/$repo/pulls/$n/reviews?per_page=100" --paginate        --jq '.[] | select(.state == "PENDING" and (.body | test("<!-- pr-reviewer run=[0-9]+ call=[0-9]+ "))) | .id' |
     while read -r id; do gh api -X DELETE "repos/$repo/pulls/$n/reviews/$id" --silent && echo "deleted $repo#$n review $id"; done
   done
   ```
   Reviews the Go controller submitted (in `auto` mode) stay. Python does not recognize them or their threads as its own: it reviews those PRs as if it had never reviewed them, and leaves their threads alone.
3. Start the Python controller: `oc apply -k deploy/generated` (the Python overlay: its Deployment, `jingles-config`, Role, Service, and NetworkPolicies come back) and `oc rollout status deployment/jingles-controller`. Its database on `jingles-data` is as it was at step 2.

A second cutover after a rollback starts from an empty `jingles-engine-data` (`oc delete pvc jingles-engine-data` once the Go controller is stopped; step 3 makes a new one), since the Go store's state from the first one is older than what Python decided since. `jingles-import --force` imports over it instead, keeping the Go state wherever both have a head; use it only knowing that.

## 5. Verify

```bash
oc apply -k engine/deploy/generated/verify
oc wait --for=condition=complete --timeout=5m job -l jingles.io/verify=true
oc logs job/jingles-verify-sandbox     # last line: VERIFY: PASS
oc logs job/jingles-verify-agent       # last line: VERIFY: PASS
oc delete -k engine/deploy/generated/verify
```

`jingles-verify-sandbox` must find no secret env vars, no service account token, no secret mounts, no DNS, and no route to GitHub, the internet, the Kubernetes API, or the controller. `jingles-verify-agent`, labeled like a run pod, must resolve DNS and reach LiteLLM, but reach neither GitHub, the internet, nor the Kubernetes API. If `wait` times out, a Job failed: read its `FAIL` lines.

Run pods once they start:

```bash
oc get pods -l jingles.io/role=agent -o jsonpath='{range .items[*]}{.metadata.name}{" "}{.spec.containers[*].env[*].name}{"\n"}{end}' | grep -E 'GITHUB_(READ_)?TOKEN|SLACK' && echo "a secret leaked into a run pod"
```

### To verify on the cluster

- [ ] The cluster supports native sidecars (Kubernetes 1.29+, OpenShift 4.16+): a run pod's `llm-proxy` init container keeps running and the agent container starts after its startup probe.
- [ ] `LITELLM_IP` is the address run pods connect to (the verify Job reports the address LiteLLM's host resolves to).
- [ ] Kubelet probes reach `/healthz` on 8080 under the ingress policy (the pod goes Ready).
- [ ] A deps Job completes: `DEPS_EGRESS_CIDRS` covers the Go proxy and npm registry.
- [ ] `jingles-engine-data` is writable by the arbitrary UID OpenShift assigns (the controller creates `/data/jingles.db`).
- [ ] An edit to `settings.yaml` applied with `oc apply -k` shows up as `config.yaml reloaded` in the controller's log without a restart.
- [ ] A changed agent file applied makes a new `jingles-agents-<hash>` ConfigMap, which new runs pin.

## Removing everything

```bash
oc delete -k engine/deploy/generated   # includes the Secrets and the PVC with all Go state on it
oc delete configmap -l jingles.io/agents=true
oc delete job -l app.kubernetes.io/name=jingles
```
