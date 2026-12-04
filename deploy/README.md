# Deploying Jingles & Chime

Every deploy detail, secrets included, goes in one file, `deploy/jingles.env`. `make deploy-config` renders it into a kustomize overlay in `deploy/generated/`; you review it and apply it yourself. Nothing here creates cluster-scoped objects, so namespace admin is enough, and nothing in this directory needs hand-editing.

| Path | What it is |
|---|---|
| `../Dockerfile` | One image for the controller, agent Jobs, sandbox Jobs, and deps Jobs |
| `../.github/workflows/image.yml` | Builds the image on every push to `main` and pushes `ghcr.io/jgchn/jingles:<sha>` and `:main` |
| `image/requirements-repos.txt` | Hash-pinned test deps of accuracy-dashboard and blis-config-search |
| `image/constraints.txt` | Exact versions of the jingles package's own deps |
| `jingles.env.example` | Every deploy value with its meaning; copy to `jingles.env` (gitignored) |
| `configure.sh` | Renders `jingles.env` into `generated/`; client-side only, never prints secrets, applies nothing |
| `transcript.sh <run-id>` | Prints a run's transcript from the controller's PVC (`oc exec ... cat`); read-only |
| `base/` | The manifests with placeholders; the overlay patches them, so leave them alone |
| `base/serviceaccounts.yaml`, `base/rbac.yaml` | `jingles-controller` (Jobs, pods, pod logs in the namespace) and `jingles-agent` (no permissions, no token) |
| `base/pvc.yaml` | `jingles-data`, 50Gi RWX |
| `base/controller.yaml` | Deployment: the controller, one container; `/healthz` on 8080 for the probes, sandbox API on 8081 |
| `base/services.yaml` | `jingles-controller-internal:8081` for the sandbox API, not routed; the only Service |
| `base/networkpolicies.yaml` | Sandbox: deny all. Agent: DNS, GitHub, LiteLLM, sandbox API. Deps: DNS and 443 to `DEPS_EGRESS_CIDRS`. Controller: 8081 from agents only |
| `verify/` | Jobs that prove sandbox pods have no secrets and no network |
| `generated/` | Output of `configure.sh` (gitignored); `secrets/` holds real secrets |

Nothing on the cluster accepts inbound traffic except the kubelet probes and the agents' sandbox API: there is no Route, no status page, and no OAuth proxy. Port 8080 serves only `/healthz`; the one Service publishes only 8081, and the ingress NetworkPolicy admits only agent pods to it. The probes come from the pod's own node, which OVN-Kubernetes (the OpenShift 4 default) and OpenShift SDN always admit regardless of NetworkPolicy, so 8080 needs no rule. On a CNI that applies policies to node traffic, the pod won't go Ready; then add an ingress rule to `jingles-controller-ingress` allowing your node CIDR (an `ipBlock`) to TCP 8080.

Drafts live on GitHub as your pending reviews (DESIGN.md 4.6): open the PR's **Files changed** tab, edit or delete the agent's comments, and submit, or delete the pending review to discard it. Pause, resume, an on-demand digest, and re-review are comments on the control issue (`CONTROL_ISSUE`, DESIGN.md 5.4). Run counts and spend are in the digest's status line. A run's transcript: `deploy/transcript.sh <run-id>` (the id is in `/pr status <url>` in app mode, or `oc get jobs` labels).

Only the controller holds the read/write GitHub token (`jingles-github`); it posts every review. Agent pods get the read-only token (`jingles-github-read`), the LiteLLM key (in the `llm-proxy` sidecar only, never the agent container), and subPath mounts of their own worktree, run dir, the repo mirror, and the agent config version the run pinned (`claude-config/<sha>`, synced from this repo's `config/agents/` every 5 minutes; the last two read-only), never the database. Dependency caches are per run (`cache/runs/<run_id>/` on the PVC), written only by that run's deps Job from an `emptyDir` copy of the worktree, and deleted when the run finishes; the shared `cache/go` and `cache/npm` of older versions are unused and can be removed.

## 0. Prerequisites

```bash
oc login ...                  # as yourself
oc project <namespace>
```

Tools: `oc` (or `kubectl`), `podman` (or `docker`), and `make venv` run once.

## 1. The image

`.github/workflows/image.yml` builds the image for `linux/amd64` on every push to `main` and pushes `ghcr.io/jgchn/jingles:<full commit sha>` and `ghcr.io/jgchn/jingles:main`. Pin a sha tag in `IMAGE` so a later push can't change what the cluster runs.

One-time check: the cluster pulls without credentials, so the ghcr package must be public. After the first workflow run, open the package settings on GitHub (your profile, **Packages**, `jingles`, **Package settings**) and confirm **Change visibility** shows **Public**.

To build by hand instead (for example into the cluster's internal registry):

```bash
export IMAGE=<registry host>/<org>/jingles:<tag>
podman build --platform linux/amd64 -t "$IMAGE" .   # from the repo root
podman login "${IMAGE%%/*}"   # internal registry: podman login -u "$(oc whoami)" -p "$(oc whoami -t)" <host>
podman push "$IMAGE"
```

The build compiles golangci-lint from source and takes several minutes the first time. In `jingles.env`, `IMAGE` is the name the cluster pulls, which for the internal registry is `image-registry.openshift-image-registry.svc:5000/<namespace>/jingles:<tag>`.

## 2. Set up Slack

Pick `SLACK_MODE` in `jingles.env`.

**Webhook mode** (the default; no app install needed), DESIGN.md 5.6: in Slack, **Workflows**, **New workflow**, start it **From a webhook** with one Text variable `message`, add a step that sends a message to yourself containing that variable, **Publish**, and copy the webhook URL (`https://hooks.slack.com/triggers/...`) into `SLACK_WEBHOOK_URL`. Chime then only sends; pause, resume, and an on-demand digest are control issue comments.

**App mode** (`SLACK_MODE=app`, adds `/pr` commands), DESIGN.md 5.5:

1. At <https://api.slack.com/apps>, **Create New App**, **From an app manifest**, pick the workspace, and paste the manifest from DESIGN.md 5.5 (Socket Mode on, bot scopes `chat:write`, `im:write`, `im:history`, `users:read`, `users:read.email`, `commands`, the `/pr` command, the `message.im` event, interactivity on).
2. **Install to Workspace**; copy the **Bot User OAuth Token** (`xoxb-...`).
3. **Basic Information**, **App-Level Tokens**, **Generate Token and Scopes** with `connections:write`; copy the `xapp-...` token.
4. Copy your Slack member ID (profile, three-dot menu, **Copy member ID**).
5. `/invite @chime` in the team channel.

## 3. Fill in `jingles.env`

```bash
cp deploy/jingles.env.example deploy/jingles.env
chmod 600 deploy/jingles.env
$EDITOR deploy/jingles.env
```

Every `REPLACE_ME` must be filled, including `STORAGE_CLASS` (a ReadWriteMany class, `oc get storageclass`); the other lines have working defaults. `CONTROL_ISSUE` (default `jgchn/jingles#1`) is the public issue whose comments by `GITHUB_USER` are commands; create it if it doesn't exist, or set it empty to disable. An older `jingles.env` with the status page keys (`STATUS_PAGE_HOST`, `ALLOWED_USER`, `IDENTITY_HEADER`, `OAUTH_PROXY_COOKIE_SECRET`) still renders: `configure.sh` ignores them with a note, so delete them. The Slack keys depend on `SLACK_MODE`: webhook mode needs `SLACK_WEBHOOK_URL`; app mode needs `SLACK_BOT_TOKEN`, `SLACK_APP_TOKEN`, and `SLACK_DM_USER` instead. Secret `jingles-slack` gets only the chosen mode's keys. The comments in the file say what each value is. `jingles.env` and `generated/` are gitignored and excluded from the image build: never commit or share them.

Two GitHub tokens, both fine-grained PATs with resource owner `inference-sim` and only the watched repos selected (DESIGN.md 8):

- `GITHUB_TOKEN` (Secret `jingles-github`, controller only): Pull requests read and write, Issues read, Contents read, Metadata read, Organization Members read. The controller creates, reads, and deletes your pending reviews (and posts COMMENT reviews in `auto` mode), reads team memberships, and fetches the repo mirrors with it. It never reads the control issue, which is fetched with `GITHUB_READ_TOKEN`.
- `GITHUB_READ_TOKEN` (Secret `jingles-github-read`, agent pods and the controller's control issue reads): Pull requests read, Issues read, Contents read, Metadata read. Nothing an agent does can write to GitHub.

Fine-grained PATs have no Checks permission; reading check runs on public repos needs none.

**Reviewer requests** (DESIGN.md 4.6): in `auto` mode the controller resolves the reviewer's fixed threads, adds its `+1` and `eyes` reactions, and with `review.approve: true` posts a READY review of someone else's PR as an approval (and dismisses that approval if a newer head isn't ready). All of it uses Pull requests write, which `GITHUB_TOKEN` has, except reactions on PR conversation comments, which GitHub files under Issues: add Issues read and write to `GITHUB_TOKEN` for those, or the controller logs once and skips them. If branch protection restricts who can dismiss reviews, your login must be on that list for stale approvals to be taken back.

**The fixer** (DESIGN.md 4.4) is off until you set `FIXER=on`; then a `pr-fixer` loop runs on your own PRs and the controller pushes its commits and posts its replies as you. Before turning it on, edit `GITHUB_TOKEN`'s permissions on GitHub (the token value stays the same) to add Contents read and write (pushes), Actions read and write (failed CI logs and one re-run of flaky jobs), and, if a fix may touch `.github/workflows`, Workflows read and write. Then `make deploy-config` and apply. `GITHUB_READ_TOKEN` stays read-only: agents never push. The fixer pushes only to branches in the watched repo itself, so open your PRs from a branch there, not from a fork, and set `review.posting.my_prs` to `auto` (the deployed default) so it can reply in the reviewer's threads.

**The assigner** (DESIGN.md 4.7) is off until you set `ASSIGNER=on`; then each poll it requests your review on others' open PRs that need you, and the reviewer picks them up. It needs no new token permissions (`GITHUB_TOKEN` already has Pull requests write). Its first polls work through every open PR, a few per repo each minute, and each author sees you added as a reviewer. Review `assigner.sensitive_paths` in `deploy/base/jingles-config.yaml` first: touching one assigns you without asking the model. Then `make deploy-config`, apply, and restart.

**The CI approver** (DESIGN.md 4.8) is off until you set `CI_APPROVER=on` (or `auto`); then each poll it finds outside contributors' PRs whose CI waits for a maintainer's approval, judges whether their code is safe to run in CI, and Slacks you the verdict. In the default `ci_approver.mode: suggest` it approves nothing itself: comment `/approveci <PR url>` on the control issue, or approve the runs on GitHub. With `CI_APPROVER=auto` (`mode: auto`) it approves the ones it finds safe without a message, and Slacks you only the rest. Approving needs `GITHUB_TOKEN` with Actions read and write (as with `FIXER=on`); edit the token's permissions on GitHub first. Review `ci_approver.ci_paths` in `deploy/base/jingles-config.yaml` for each repo's CI scripts: touching one always comes to you. Then `make deploy-config`, apply, and restart.

**The issue agents** (DESIGN.md 4.9) are on in `deploy/base/jingles-config.yaml` (`issues.enabled` and `issues.implementer`). Each poll, the issue reviewer looks at every open issue that changed: it closes ones that no longer hold, with the evidence in a comment, comments only when it adds something, and routes each to its owner, assigning you or asking anyone else in the thread first and assigning them once they agree. Assigning you (by anyone) starts the issue implementer, which pushes a `jingles/issue-<n>` branch and opens a draft PR, which the reviewer and fixer loop then works on; once your self-review says READY with green CI, the controller marks it ready for review and requests up to two reviewers (CODEOWNERS, then the authors of the lines it changes, then the issue's author), and Chime tells you whom (`issues.hand_off`, `issues.reviewers`). Before deploying, edit `GITHUB_TOKEN`'s permissions on GitHub to change Issues read to Issues read and write (comments, closing, reopening, assigning); the implementer's branch push uses the Contents read and write that `FIXER=on` already needs. `GITHUB_READ_TOKEN` stays read-only; the agents also use it to read public repos (vLLM, say), which fine-grained tokens allow. The first poll of each repo queues a reviewer run for every open issue (`issues.backfill`), behind PR work and on at most half of `limits.agent_jobs`, so it works through hundreds of issues over a day or so, and that day's digest lists what it did; set `issues.backfill: false` to start from new activity only, or `issues.enabled: false` to turn it off. Then `make deploy-config`, apply, and restart.

## 4. Render the overlay

```bash
make deploy-config
```

It fails with a list of any missing or `REPLACE_ME` values, and on unknown keys (typos). On success it writes:

- `generated/config.yaml`: `config.yaml` for ConfigMap `jingles-config`, validated by `jingles.config`.
- `generated/secrets/` (mode 700, files 600): one file per Secret value; the generated kustomization's `secretGenerator` builds the four Secrets from them, so rendering needs no `oc` or `kubectl` and never contacts a cluster.
- `generated/kustomization.yaml`: namespace, image, the LiteLLM and deps egress rules, the RoleBinding subject namespace, and the StorageClass.
- `generated/verify/`: the isolation checks with the same namespace and image.

Re-run it after any change to `jingles.env`.

## 5. Review

```bash
kubectl kustomize deploy/generated | less
oc get networkpolicy
```

Check the GitHub ranges in `jingles-agent-egress` against `curl -s https://api.github.com/meta | jq '.web,.api,.git'`, and `DEPS_EGRESS_CIDRS` (rendered into `jingles-deps-egress`) against `dig +short proxy.golang.org sum.golang.org storage.googleapis.com registry.npmjs.org` (or point it at the cluster's egress proxy if there is one). To change the GitHub ranges, edit `base/networkpolicies.yaml`, keeping the LiteLLM rule fourth.

NetworkPolicies add up: an existing policy that selects every pod and allows traffic widens the jingles policies. An ingress policy such as `allow-from-same-namespace` lets every pod in the namespace reach the controller's 8080 and 8081, so narrow it to exclude pods labeled `app.kubernetes.io/name=jingles` or remove it. Any policy with `policyTypes: [Egress]` and an empty `podSelector` must be removed or narrowed too.

## 6. Apply

```bash
oc apply -k deploy/generated
oc rollout status deployment/jingles-controller
```

Re-running is safe. The ConfigMap has a fixed name, so after a config change run `oc rollout restart deployment/jingles-controller`. To rotate a secret: change it in `jingles.env`, `make deploy-config`, re-apply, and restart.

## 7. Verify

Controller: `oc rollout status deployment/jingles-controller` reports ready once `/healthz` answers. Within a minute of the first poll, comment `/digest` on the control issue: Chime sends a digest (with the status line) and confirms "Digest sent for your comment on <link>". The first poll after a fresh database only records where the issue's history ends, so comment after the controller has started.

### Sandbox isolation (DESIGN.md 11, item 4)

`jingles-verify-sandbox` runs with the sandbox label and must find no secret env vars, no service account token, no secret mounts, no DNS, and no route to GitHub, the internet, the Kubernetes API, or the sandbox API. `jingles-verify-agent` is the control: with the agent label it must resolve and reach GitHub, but not reach 1.1.1.1 or the Kubernetes API, so a passing sandbox check means the policy works rather than the network being down.

```bash
oc apply -k deploy/generated/verify
oc wait --for=condition=complete --timeout=5m job -l jingles.io/verify=true
oc logs job/jingles-verify-sandbox     # last line: VERIFY: PASS
oc logs job/jingles-verify-agent       # last line: VERIFY: PASS
oc delete -k deploy/generated/verify
```

If `wait` times out, a Job failed: read its log for the `FAIL` lines. Do not let the controller review PRs until both pass.

Spot-check the real pods once runs start:

```bash
oc get pods -l jingles.io/role=sandbox -o jsonpath='{range .items[*]}{.metadata.name}{" automount="}{.spec.automountServiceAccountToken}{" env="}{.spec.containers[0].env[*].name}{"\n"}{end}'
oc get pods -l jingles.io/role=agent -o jsonpath='{range .items[*]}{.metadata.name}{" env="}{.spec.containers[0].env[*].name}{"\n"}{end}' | grep -i slack && echo "SLACK token leaked into an agent pod"
oc get pods -l jingles.io/role=agent -o jsonpath='{range .items[*]}{.spec.containers[0].env[*].name}{"\n"}{end}' | grep -w GITHUB_TOKEN && echo "read/write GitHub token leaked into an agent pod"
```

### To verify on the cluster

These were not testable off-cluster; check each on first deploy:

- [ ] LiteLLM serves the Anthropic `/v1/messages` API (Claude Code needs it, not only `/v1/chat/completions`): `curl -s $LITELLM_BASE_URL/v1/messages -H "x-api-key: ..." ...` from an agent pod returns a message.
- [ ] The GitHub ranges in `jingles-agent-egress` still match `api.github.com/meta`.
- [ ] The cluster supports native sidecars (Kubernetes 1.29+, OpenShift 4.16+): an agent pod's `llm-proxy` init container keeps running (`restartPolicy: Always`) and the agent container starts after its startup probe passes.
- [ ] `LITELLM_IP` is the address agent pods actually connect to (no extra load balancer IPs, no egress proxy in between).
- [ ] Kubelet probes reach `/healthz` on 8080 under the ingress policy (the pod goes Ready; if not, the CNI filters node traffic and needs the node CIDR allowed to 8080, see above).
- [ ] A deps Job (`oc get jobs -l jingles.io/role=deps` during a run) completes: `DEPS_EGRESS_CIDRS` covers the Go proxy and npm registry.
- [ ] The PVC is writable by the arbitrary UID OpenShift assigns (the controller creates `/data/jingles.db` on first start).
- [ ] A pending review the controller creates shows up only for you on the PR's Files changed tab, and submitting it moves the draft out of the digest's "Drafts waiting on GitHub".

## 8. GitHub Pages (the public PR board)

`.github/workflows/pages.yml` builds the board with `scripts/build_pages.py`, from public data only: every few minutes, started by `.github/workflows/pages-ticker.yml` (DESIGN.md 6.1), on any push to `main` that changes the board, and from **Actions**, **Pages**, **Run workflow**. The ticker starts itself every 2 hours if it isn't running; to start it right away, use **Actions**, **Pages ticker**, **Run workflow**. Enable it once: in this repo's **Settings**, **Pages**, set **Source** to **GitHub Actions**. Nothing on the cluster is involved. Configure it with repository variables (**Settings**, **Secrets and variables**, **Actions**, **Variables**), so a fork gets its own board at `<owner>.github.io/<repo>` without editing the workflow:

| Variable | Default | Meaning |
|---|---|---|
| `JINGLES_OWNER` | the repo's owner | Whose reviews and PRs the board follows |
| `JINGLES_REPOS` | the three `inference-sim` repos | Watched repos, `org/name`, comma-separated |
| `JINGLES_TEAMS` | none | Your teams, `org/slug`, comma-separated, so team review requests count toward your turnaround (team membership isn't public) |
| `JINGLES_TIMEZONE` | `America/New_York` | Time zone for the "Updated" time |
| `JINGLES_REFRESH_MINUTES` | `5` | Minutes between board rebuilds while the ticker runs |

Viewers get live updates through GitHub's API without a token, which allows 60 requests an hour per IP. When that runs out, the board offers **Keep it live with a GitHub token**, which saves your own token in your browser for 5,000 an hour. Create a fine-grained token with **Repository access: Public repositories** and no permissions (the form links to GitHub's page for it). The page only accepts text shaped like a GitHub token, and **Remove my token** deletes it.

In a fork, also enable workflows once on the **Actions** tab, since GitHub keeps them off in new forks. Coming from an older deploy, `oc delete route/jingles service/jingles-controller secret/jingles-oauth-proxy` removes what the overlay no longer manages.

## Removing everything

```bash
oc delete -k deploy/generated     # includes the Secrets and the PVC with all state on it
oc delete job -l app.kubernetes.io/name=jingles
```
