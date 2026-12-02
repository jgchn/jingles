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
| `base/` | The manifests with placeholders; the overlay patches them, so leave them alone |
| `base/serviceaccounts.yaml`, `base/rbac.yaml` | `jingles-controller` (Jobs, pods, pod logs in the namespace) and `jingles-agent` (no permissions, no token) |
| `base/pvc.yaml` | `jingles-data`, 50Gi RWX |
| `base/controller.yaml` | Deployment: controller plus oauth-proxy sidecar |
| `base/services.yaml`, `base/route.yaml` | Status page via the proxy (edge TLS Route); `jingles-controller-internal:8081` for the sandbox API, not routed |
| `base/networkpolicies.yaml` | Sandbox: deny all. Agent: DNS, GitHub, LiteLLM, sandbox API. Deps: DNS and 443 to `DEPS_EGRESS_CIDRS`. Controller: 4180 from the router, 8081 from agents |
| `verify/` | Jobs that prove sandbox pods have no secrets and no network |
| `generated/` | Output of `configure.sh` (gitignored); `secrets/` holds real secrets |

Port 8080 (the status page) is never exposed: the controller binds it to 127.0.0.1, so only the oauth-proxy sidecar reaches it, and the kubelet probes go through the proxy's `/healthz` on 4180. The Services publish only 4180 (oauth-proxy) and 8081 (sandbox API), and the NetworkPolicy admits only the router to 4180 and agent pods to 8081.

Only the controller holds the read/write GitHub token (`jingles-github`); it posts every review. Agent pods get the read-only token (`jingles-github-read`), the LiteLLM key (in the `llm-proxy` sidecar only, never the agent container), and subPath mounts of their own worktree, run dir, the repo mirror, and the agent config version the run pinned (`claude-config/<sha>`, synced from this repo's `config/agents/` every 5 minutes; the last two read-only), never the database. Dependency caches are per run (`cache/runs/<run_id>/` on the PVC), written only by that run's deps Job from an `emptyDir` copy of the worktree, and deleted when the run finishes; the shared `cache/go` and `cache/npm` of older versions are unused and can be removed.

## 0. Prerequisites

```bash
oc login ...                  # as yourself
oc project <namespace>
```

Tools: `oc` (or `kubectl`), `podman` (or `docker`), `openssl`, and `make venv` run once.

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

**Webhook mode** (the default; no app install needed), DESIGN.md 5.6: in Slack, **Workflows**, **New workflow**, start it **From a webhook** with one Text variable `message`, add a step that sends a message to yourself containing that variable, **Publish**, and copy the webhook URL (`https://hooks.slack.com/triggers/...`) into `SLACK_WEBHOOK_URL`. Chime then only sends; pause, resume, and an on-demand digest are buttons on the status page overview.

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

Every `REPLACE_ME` must be filled, including `STORAGE_CLASS` (a ReadWriteMany class, `oc get storageclass`); the other lines have working defaults. The Slack keys depend on `SLACK_MODE`: webhook mode needs `SLACK_WEBHOOK_URL`; app mode needs `SLACK_BOT_TOKEN`, `SLACK_APP_TOKEN`, and `SLACK_DM_USER` instead. Secret `jingles-slack` gets only the chosen mode's keys. The comments in the file say what each value is. `jingles.env` and `generated/` are gitignored and excluded from the image build: never commit or share them.

Two GitHub tokens, both fine-grained PATs with resource owner `inference-sim` and only the watched repos selected (DESIGN.md 8):

- `GITHUB_TOKEN` (Secret `jingles-github`, controller only): Pull requests read and write, Issues read, Contents read, Metadata read, Organization Members read. The controller posts reviews, reads team memberships, and fetches the repo mirrors with it.
- `GITHUB_READ_TOKEN` (Secret `jingles-github-read`, agent pods): Pull requests read, Issues read, Contents read, Metadata read. Nothing an agent does can write to GitHub.

Fine-grained PATs have no Checks permission; reading check runs on public repos needs none. Contents write and Actions are v2 fixer needs, not v0.

## 4. Render the overlay

```bash
make deploy-config
```

It fails with a list of any missing or `REPLACE_ME` values, and on unknown keys (typos). On success it writes:

- `generated/config.yaml`: `config.yaml` for ConfigMap `jingles-config`, validated by `jingles.config`.
- `generated/secrets/` (mode 700, files 600): one file per Secret value; the generated kustomization's `secretGenerator` builds the five Secrets from them, so rendering needs no `oc` or `kubectl` and never contacts a cluster.
- `generated/kustomization.yaml`: namespace, image, the LiteLLM and deps egress rules, the oauth-proxy `--openshift-sar` namespace, the RoleBinding subject namespace, the Route host, and the StorageClass.
- `generated/verify/`: the isolation checks with the same namespace and image.

Re-run it after any change to `jingles.env`.

## 5. Review

```bash
kubectl kustomize deploy/generated | less
oc get networkpolicy
```

Check the GitHub ranges in `jingles-agent-egress` against `curl -s https://api.github.com/meta | jq '.web,.api,.git'`, and `DEPS_EGRESS_CIDRS` (rendered into `jingles-deps-egress`) against `dig +short proxy.golang.org sum.golang.org storage.googleapis.com registry.npmjs.org` (or point it at the cluster's egress proxy if there is one). To change the GitHub ranges, edit `base/networkpolicies.yaml`, keeping the LiteLLM rule fourth.

NetworkPolicies add up: an existing policy that selects every pod and allows traffic widens the jingles policies. An ingress policy such as `allow-from-same-namespace` lets every pod in the namespace reach the controller's 4180 and 8081, so narrow it to exclude pods labeled `app.kubernetes.io/name=jingles` or remove it. Any policy with `policyTypes: [Egress]` and an empty `podSelector` must be removed or narrowed too.

## 6. Apply

```bash
oc apply -k deploy/generated
oc rollout status deployment/jingles-controller
```

Re-running is safe. The ConfigMap has a fixed name, so after a config change run `oc rollout restart deployment/jingles-controller`. To rotate a secret: change it in `jingles.env`, `make deploy-config`, re-apply, and restart.

## 7. Verify

Status page: open `https://<STATUS_PAGE_HOST>` and log in with your cluster account. The oauth-proxy stops anyone who can't `get` the `jingles-controller` Service; the controller returns 403 to anyone whose identity is not in `allowed_users`.

### The identity header

The controller trusts exactly one request header, `status_page.identity_header` (`IDENTITY_HEADER` in `jingles.env`, default `X-Forwarded-User`), and compares it, case-insensitively, against `status_page.allowed_users` (`ALLOWED_USER`, your OpenShift username as `oc whoami` prints it). The oauth-proxy runs with `--pass-user-headers=true`, so for every authenticated request it sets `X-Forwarded-User` to the logged-in username itself, replacing any copy the client sent.

Client-sent `X-Forwarded-*` headers must never reach the upstream on their own. That holds because the controller listens on 8080 only on 127.0.0.1, which only the sidecar shares, so the proxy is the only client the upstream ever sees; never expose 8080 through a Service, Route, or port-forward. The one path the proxy passes through without authenticating is `/healthz`, which serves no data. If you get 403, check the username with `oc whoami`, set `ALLOWED_USER` to it, then re-render, re-apply, and restart.

### Sandbox isolation (DESIGN.md 11, item 4)

`jingles-verify-sandbox` runs with the sandbox label and must find no secret env vars, no service account token, no secret mounts, no DNS, and no route to GitHub, the internet, the Kubernetes API, the sandbox API, or the status page proxy. `jingles-verify-agent` is the control: with the agent label it must resolve and reach GitHub, but not reach 1.1.1.1 or the Kubernetes API, so a passing sandbox check means the policy works rather than the network being down.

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
- [ ] Kubelet probes reach the oauth-proxy's `/healthz` on 4180 under the ingress policy and it passes them to the controller (the pod goes Ready; if not, the cluster's probes come from outside the router namespace and need an allow rule).
- [ ] A deps Job (`oc get jobs -l jingles.io/role=deps` during a run) completes: `DEPS_EGRESS_CIDRS` covers the Go proxy and npm registry.
- [ ] The PVC is writable by the arbitrary UID OpenShift assigns (the controller creates `/data/jingles.db` on first start).
- [ ] The router namespace carries `policy-group.network.openshift.io/ingress` or `network.openshift.io/policy-group=ingress` (`oc get ns --show-labels | grep ingress`), so the status page Route works.
- [ ] The oauth-proxy sends your identity in `IDENTITY_HEADER` with the value in `ALLOWED_USER` (see above).

## Removing everything

```bash
oc delete -k deploy/generated     # includes the Secrets and the PVC with all state on it
oc delete job -l app.kubernetes.io/name=jingles
```
