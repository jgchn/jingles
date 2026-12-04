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
  LITELLM_KEY LITELLM_BASE_URL LITELLM_IP LITELLM_PORT DEPS_EGRESS_CIDRS TIMEZONE)
# Required only in their SLACK_MODE (default webhook).
SLACK_WEBHOOK_KEYS=(SLACK_WEBHOOK_URL)
SLACK_APP_KEYS=(SLACK_BOT_TOKEN SLACK_APP_TOKEN SLACK_DM_USER)
OPTIONAL=(SLACK_MODE SLACK_TEAM_CHANNEL LITELLM_MODEL_ALIAS CLAUDE_CONFIG_REPO CLAUDE_CONFIG_REF
  CONTROL_ISSUE FIXER ASSIGNER CI_APPROVER)
# Keys of the removed status page: ignored with a note, so an older jingles.env still renders.
RETIRED=" STATUS_PAGE_HOST ALLOWED_USER IDENTITY_HEADER OAUTH_PROXY_COOKIE_SECRET "
KNOWN=" ${REQUIRED[*]} ${SLACK_WEBHOOK_KEYS[*]} ${SLACK_APP_KEYS[*]} ${OPTIONAL[*]} "
# The placeholders in the base manifests that the overlay patches replace.
BASE_LITELLM_CIDR=203.0.113.10/32
BASE_DEPS_CIDR=198.51.100.0/24

die() {
  echo "configure.sh: $*" >&2
  exit 1
}

[ -f "$ENV_FILE" ] || die "$ENV_FILE not found; copy deploy/jingles.env.example to it and fill it in"
[ -x "$PYTHON" ] || die "$PYTHON not found; run make venv first, or set PYTHON"

# Parse KEY=value lines without sourcing the file, so nothing in it is executed.
lineno=0
while IFS= read -r line || [ -n "$line" ]; do
  lineno=$((lineno + 1))
  case "$line" in '' | '#'*) continue ;; esac
  case "$line" in *=*) ;; *) die "$ENV_FILE line $lineno: expected KEY=value" ;; esac
  key=${line%%=*}
  val=${line#*=}
  case "$RETIRED" in
    *" $key "*)
      echo "configure.sh: ignoring $key (the status page is gone); delete it from $ENV_FILE" >&2
      continue
      ;;
  esac
  case "$KNOWN" in
    *" $key "*) ;;
    *) die "$ENV_FILE line $lineno: unknown key '$key'" ;;
  esac
  val=${val%\"}
  val=${val#\"}
  export "JCFG_$key=$val"
done <"$ENV_FILE"

# Secret jingles-slack holds only the keys the chosen mode uses.
export JCFG_SLACK_MODE=${JCFG_SLACK_MODE:-webhook}
case "$JCFG_SLACK_MODE" in
  webhook)
    REQUIRED+=("${SLACK_WEBHOOK_KEYS[@]}")
    slack_secret=(SLACK_WEBHOOK_URL=SLACK_WEBHOOK_URL)
    ;;
  app)
    REQUIRED+=("${SLACK_APP_KEYS[@]}")
    slack_secret=(SLACK_BOT_TOKEN=SLACK_BOT_TOKEN SLACK_APP_TOKEN=SLACK_APP_TOKEN)
    ;;
  *) die "SLACK_MODE must be webhook or app" ;;
esac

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

if [ "$JCFG_SLACK_MODE" = webhook ]; then
  # Never echo the URL: it is a credential.
  case "$(v SLACK_WEBHOOK_URL)" in
    https://hooks.slack.com/*) ;;
    *) die "SLACK_WEBHOOK_URL must start with https://hooks.slack.com/" ;;
  esac
fi
case "$(v LITELLM_PORT)" in *[!0-9]*) die "LITELLM_PORT must be a number" ;; esac
if [ -n "${JCFG_CONTROL_ISSUE:-}" ]; then
  [[ $JCFG_CONTROL_ISSUE =~ ^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+#[0-9]+$ ]] ||
    die "CONTROL_ISSUE must be owner/repo#number, or empty to disable it"
fi
case "${JCFG_FIXER:-off}" in on | off) ;; *) die "FIXER must be on or off" ;; esac
case "${JCFG_ASSIGNER:-off}" in on | off) ;; *) die "ASSIGNER must be on or off" ;; esac
case "${JCFG_CI_APPROVER:-off}" in on | auto | off) ;; *) die "CI_APPROVER must be on, auto, or off" ;; esac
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

rm -rf "$OUT"
mkdir -p "$OUT/verify"
umask 077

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
cfg["slack"]["mode"] = env("SLACK_MODE")
cfg["slack"]["dm_user"] = env("SLACK_DM_USER") if env("SLACK_MODE") == "app" else ""
cfg["slack"]["team_channel"] = os.environ.get("JCFG_SLACK_TEAM_CHANNEL", "")
# The fixer pushes to my PRs, so it needs GITHUB_TOKEN with Contents and Actions write.
cfg["fixer"]["authors"] = [env("GITHUB_USER")] if os.environ.get("JCFG_FIXER") == "on" else []
cfg["assigner"]["enabled"] = os.environ.get("JCFG_ASSIGNER") == "on"
# Approving held runs needs GITHUB_TOKEN with Actions write (deploy/README.md).
cfg["ci_approver"]["enabled"] = os.environ.get("JCFG_CI_APPROVER") in ("on", "auto")
if os.environ.get("JCFG_CI_APPROVER") == "auto":
    cfg["ci_approver"]["mode"] = "auto"
if "JCFG_CONTROL_ISSUE" in os.environ:  # optional; set but empty disables the control issue
    cfg["control"]["issue"] = env("CONTROL_ISSUE")
cfg["cluster"]["image"] = env("IMAGE")
for key in ("CLAUDE_CONFIG_REPO", "CLAUDE_CONFIG_REF"):  # optional; empty keeps the default
    if value := os.environ.get(f"JCFG_{key}"):
        cfg["cluster"][key.lower()] = value
with open(out, "w") as f:
    f.write("# Generated by deploy/configure.sh from deploy/jingles.env; do not edit.\n")
    yaml.safe_dump(cfg, f, sort_keys=False)
load_config(out)
EOF

# Secrets: each value goes to a 0600 file under generated/secrets/ and kustomize's
# secretGenerator builds the Secrets, so no value is on a command line or printed and no
# kubectl/oc is needed here.
secret_files() { # NAME SECRET_KEY=ENV_KEY...
  local name=$1 pair
  shift
  mkdir -p "$OUT/secrets/$name"
  echo "  - name: $name"
  echo "    files:"
  for pair in "$@"; do
    v "${pair#*=}" >"$OUT/secrets/$name/${pair%%=*}"
    echo "      - ${pair%%=*}=secrets/$name/${pair%%=*}"
  done
  echo "    options:"
  echo "      disableNameSuffixHash: true"
}
secret_generator=$(
  secret_files jingles-github GITHUB_TOKEN=GITHUB_TOKEN
  secret_files jingles-github-read GITHUB_READ_TOKEN=GITHUB_READ_TOKEN
  secret_files jingles-litellm LITELLM_KEY=LITELLM_KEY
  secret_files jingles-slack "${slack_secret[@]}"
)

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
configMapGenerator:
  - name: jingles-config
    behavior: replace
    files:
      - config.yaml
    options:
      disableNameSuffixHash: true
secretGenerator:
$secret_generator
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
  - target: { kind: RoleBinding, name: jingles-controller }
    patch: |-
      - { op: replace, path: /subjects/0/namespace, value: "$ns" }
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

echo "Rendered $OUT (secrets under secrets/, gitignored). Review it with:"
echo "  kubectl kustomize deploy/generated | less"
echo "Then apply it yourself:"
echo "  oc apply -k deploy/generated"
