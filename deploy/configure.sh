#!/usr/bin/env bash
# Render deploy/jingles.env into the kustomize overlay deploy/generated/ (and
# deploy/generated/verify/). Client-side only: it never contacts or changes the cluster,
# and never prints a secret value. Usage: deploy/configure.sh, or `make deploy-config`.
# JINGLES_ENV overrides the env file; PYTHON the interpreter with the jingles package.
set -euo pipefail

DEPLOY_DIR=$(cd "$(dirname "$0")" && pwd)
ENV_FILE=${JINGLES_ENV:-$DEPLOY_DIR/jingles.env}
OUT=$DEPLOY_DIR/generated
PYTHON=${PYTHON:-$DEPLOY_DIR/../.venv/bin/python}

REQUIRED=(NAMESPACE IMAGE STORAGE_CLASS GITHUB_TOKEN GITHUB_READ_TOKEN GITHUB_USER REPOS
  LITELLM_KEY LITELLM_BASE_URL LITELLM_IP LITELLM_PORT DEPS_EGRESS_CIDRS
  SLACK_BOT_TOKEN SLACK_APP_TOKEN SLACK_DM_USER SLACK_TEAM_CHANNEL STATUS_PAGE_HOST
  ALLOWED_USER IDENTITY_HEADER OAUTH_PROXY_COOKIE_SECRET TIMEZONE)
KNOWN=" ${REQUIRED[*]} LITELLM_MODEL_ALIAS CLAUDE_CONFIG_REPO CLAUDE_CONFIG_REF "
# The placeholders in the base manifests that the overlay patches replace.
BASE_LITELLM_CIDR=203.0.113.10/32
BASE_DEPS_CIDR=198.51.100.0/24
BASE_SAR='--openshift-sar={"namespace":"jchen","resource":"services","resourceName":"jingles-controller","verb":"get"}'

die() {
  echo "configure.sh: $*" >&2
  exit 1
}

[ -f "$ENV_FILE" ] || die "$ENV_FILE not found; copy deploy/jingles.env.example to it and fill it in"
[ -x "$PYTHON" ] || die "$PYTHON not found; run make venv first, or set PYTHON"
if command -v oc >/dev/null; then KUBE=oc; elif command -v kubectl >/dev/null; then KUBE=kubectl
else die "need oc or kubectl to render the Secrets"; fi

# Parse KEY=value lines without sourcing the file, so nothing in it is executed.
lineno=0
while IFS= read -r line || [ -n "$line" ]; do
  lineno=$((lineno + 1))
  case "$line" in '' | '#'*) continue ;; esac
  case "$line" in *=*) ;; *) die "$ENV_FILE line $lineno: expected KEY=value" ;; esac
  key=${line%%=*}
  val=${line#*=}
  case "$KNOWN" in
    *" $key "*) ;;
    *) die "$ENV_FILE line $lineno: unknown key '$key'" ;;
  esac
  val=${val%\"}
  val=${val#\"}
  export "JCFG_$key=$val"
done <"$ENV_FILE"

missing=()
for key in "${REQUIRED[@]}"; do
  name=JCFG_$key
  case "${!name:-}" in '' | *REPLACE_ME*) missing+=("$key") ;; esac
done
[ ${#missing[@]} -eq 0 ] || die "fill in these values in $ENV_FILE:$(printf '\n  %s' "${missing[@]}")"
v() {
  local name=JCFG_$1
  printf '%s' "${!name:-}"
}

case "$(v LITELLM_PORT)" in *[!0-9]*) die "LITELLM_PORT must be a number" ;; esac
case ${#JCFG_OAUTH_PROXY_COOKIE_SECRET} in
  16 | 24 | 32) ;;
  *) die "OAUTH_PROXY_COOKIE_SECRET must be 16, 24, or 32 characters" ;;
esac
# Only immutable images: a full commit sha tag (what CI pushes) or a digest, so a new push
# can't change a running deploy and imagePullPolicy IfNotPresent is safe.
image=$(v IMAGE)
image_hint="pin registry/repo:<full 40-character commit sha> or registry/repo@sha256:<digest>"
case "$image" in
  */*@sha256:*)
    image_name=${image%@*}
    digest=${image#*@sha256:}
    [ ${#digest} -eq 64 ] && [[ $digest != *[!0-9a-f]* ]] || die "IMAGE has a bad digest; $image_hint"
    image_ref="digest: \"sha256:$digest\""
    ;;
  */*:*)
    image_name=${image%:*}
    image_tag=${image##*:}
    case "$image_tag" in
      main | latest) die "IMAGE must not use the moving :$image_tag tag; $image_hint" ;;
    esac
    [ ${#image_tag} -eq 40 ] && [[ $image_tag != *[!0-9a-f]* ]] || die "IMAGE tag '$image_tag' is not a commit sha; $image_hint"
    image_ref="newTag: \"$image_tag\""
    ;;
  *) die "IMAGE must be registry/repo with a sha tag or digest; $image_hint" ;;
esac
litellm_cidr=$(v LITELLM_IP)
case "$litellm_cidr" in */*) ;; *:*) litellm_cidr=$litellm_cidr/128 ;; *) litellm_cidr=$litellm_cidr/32 ;; esac
deps_peers=
IFS=, read -r -a deps_cidrs <<<"$(v DEPS_EGRESS_CIDRS)"
for cidr in "${deps_cidrs[@]}"; do
  cidr=${cidr// /}
  [ -n "$cidr" ] || continue
  case "$cidr" in */*) ;; *) die "DEPS_EGRESS_CIDRS: '$cidr' is not a CIDR (add /32 or /128)" ;; esac
  deps_peers="$deps_peers${deps_peers:+, }{ ipBlock: { cidr: \"$cidr\" } }"
done
[ -n "$deps_peers" ] || die "DEPS_EGRESS_CIDRS must list at least one CIDR"
ns=$(v NAMESPACE)
sar="--openshift-sar={\"namespace\":\"$ns\",\"resource\":\"services\",\"resourceName\":\"jingles-controller\",\"verb\":\"get\"}"

rm -rf "$OUT"
mkdir -p "$OUT/verify"
umask 077
secrets_dir=$(mktemp -d)
trap 'rm -rf "$secrets_dir"' EXIT

# config.yaml: the base ConfigMap with the env values, validated by jingles.config.
"$PYTHON" - "$DEPLOY_DIR/base/jingles-config.yaml" "$OUT/config.yaml" <<'EOF'
import os, sys, yaml
from jingles.config import load_config

env = lambda key: os.environ[f"JCFG_{key}"]
base, out = sys.argv[1], sys.argv[2]
with open(base) as f:
    cfg = yaml.safe_load(f)
cfg["owner"] = env("GITHUB_USER")
cfg["namespace"] = env("NAMESPACE")
cfg["timezone"] = env("TIMEZONE")
cfg["repos"] = [r.strip() for r in env("REPOS").split(",") if r.strip()]
cfg["llm"]["base_url"] = env("LITELLM_BASE_URL")
if alias := os.environ.get("JCFG_LITELLM_MODEL_ALIAS"):
    cfg["llm"]["litellm_aliases"] = {m: alias for m in set(cfg["models"]["roles"].values())}
cfg["slack"]["dm_user"] = env("SLACK_DM_USER")
cfg["slack"]["team_channel"] = env("SLACK_TEAM_CHANNEL")
cfg["status_page"]["url"] = "https://" + env("STATUS_PAGE_HOST")
cfg["status_page"]["allowed_users"] = [env("ALLOWED_USER")]
cfg["status_page"]["identity_header"] = env("IDENTITY_HEADER")
cfg["cluster"]["image"] = env("IMAGE")
for key in ("CLAUDE_CONFIG_REPO", "CLAUDE_CONFIG_REF"):  # optional; empty keeps the default
    if value := os.environ.get(f"JCFG_{key}"):
        cfg["cluster"][key.lower()] = value
with open(out, "w") as f:
    f.write("# Generated by deploy/configure.sh from deploy/jingles.env; do not edit.\n")
    yaml.safe_dump(cfg, f, sort_keys=False)
load_config(out)
EOF

# Secrets: rendered client-side from files, so no value is on a command line or printed.
# A throwaway kubeconfig pointing nowhere guarantees the CLI never talks to a cluster.
cat >"$secrets_dir/kubeconfig" <<EOF
apiVersion: v1
kind: Config
clusters: [{ name: none, cluster: { server: "https://127.0.0.1:1" } }]
contexts: [{ name: none, context: { cluster: none, user: none, namespace: $ns } }]
users: [{ name: none, user: {} }]
current-context: none
EOF
secret() {
  local name=$1 args=() pair
  shift
  for pair in "$@"; do # SECRET_KEY=ENV_KEY
    v "${pair#*=}" >"$secrets_dir/${pair%%=*}"
    args+=("--from-file=${pair%%=*}=$secrets_dir/${pair%%=*}")
  done
  echo "---"
  KUBECONFIG=$secrets_dir/kubeconfig \
    "$KUBE" create secret generic "$name" -n "$ns" "${args[@]}" --dry-run=client -o yaml
}
{
  echo "# Generated by deploy/configure.sh. Holds real secrets: never commit or share."
  secret jingles-github GITHUB_TOKEN=GITHUB_TOKEN
  secret jingles-github-read GITHUB_READ_TOKEN=GITHUB_READ_TOKEN
  secret jingles-litellm LITELLM_KEY=LITELLM_KEY
  secret jingles-slack SLACK_BOT_TOKEN=SLACK_BOT_TOKEN SLACK_APP_TOKEN=SLACK_APP_TOKEN
  secret jingles-oauth-proxy session_secret=OAUTH_PROXY_COOKIE_SECRET
} >"$OUT/secrets.yaml"

cat >"$OUT/kustomization.yaml" <<EOF
# Generated by deploy/configure.sh from deploy/jingles.env; do not edit, re-run it.
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
namespace: $ns
labels:
  - pairs:
      app.kubernetes.io/name: jingles
      app.kubernetes.io/part-of: jingles
    includeSelectors: false
resources:
  - ../base
  - secrets.yaml
configMapGenerator:
  - name: jingles-config
    behavior: replace
    files:
      - config.yaml
    options:
      disableNameSuffixHash: true
images:
  - name: jingles
    newName: $image_name
    $image_ref
patches:
  - target: { kind: NetworkPolicy, name: jingles-agent-egress }
    patch: |-
      - { op: test, path: /spec/egress/3/to/0/ipBlock/cidr, value: "$BASE_LITELLM_CIDR" }
      - op: replace
        path: /spec/egress/3
        value:
          to: [{ ipBlock: { cidr: "$litellm_cidr" } }]
          ports: [{ protocol: TCP, port: $(v LITELLM_PORT) }]
  - target: { kind: NetworkPolicy, name: jingles-deps-egress }
    patch: |-
      - { op: test, path: /spec/egress/1/to/0/ipBlock/cidr, value: "$BASE_DEPS_CIDR" }
      - { op: replace, path: /spec/egress/1/to, value: [$deps_peers] }
  - target: { kind: Deployment, name: jingles-controller }
    patch: |-
      - { op: test, path: /spec/template/spec/containers/1/args/5, value: '$BASE_SAR' }
      - { op: replace, path: /spec/template/spec/containers/1/args/5, value: '$sar' }
  - target: { kind: RoleBinding, name: jingles-controller }
    patch: |-
      - { op: replace, path: /subjects/0/namespace, value: "$ns" }
  - target: { kind: Route, name: jingles }
    patch: |-
      - { op: add, path: /spec/host, value: "$(v STATUS_PAGE_HOST)" }
  - target: { kind: PersistentVolumeClaim, name: jingles-data }
    patch: |-
      - { op: replace, path: /spec/storageClassName, value: "$(v STORAGE_CLASS)" }
EOF

cat >"$OUT/verify/kustomization.yaml" <<EOF
# Generated by deploy/configure.sh; the isolation checks, applied after the main overlay.
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
namespace: $ns
resources:
  - ../../verify
images:
  - name: jingles
    newName: $image_name
    $image_ref
EOF

echo "Rendered $OUT (secrets in secrets.yaml, gitignored). Review it with:"
echo "  kubectl kustomize deploy/generated | less"
echo "Then apply it yourself:"
echo "  oc apply -k deploy/generated"
