#!/usr/bin/env bash
# The end-to-end job (.github/workflows/e2e.yml): deploy the controller, the adapter
# runtime, and every adapter wired to its mock connection (fakegithub, fakeslack) in a
# kind cluster, then run an agent through real triggers, proxy calls, and end actions.
# The deploy is deploy/kind/: configure renders kind's jingles.env into
# kind/generated/, with config/agents/ plus kind/agents/ (e2e-commenter, a script agent,
# so no LLM is needed). Then it checks that an adapter-only change rolls that adapter's
# pod and leaves the controller alone.
#
# Usage: scripts/kind-e2e.sh [render|run]   (default run)
#   render  only renders deploy/kind/generated/ (no cluster, no images)
#   run     builds the images, creates the cluster, deploys, checks, and deletes it
# Env: DOCKER (docker, or podman), KIND_CLUSTER (jingles-e2e), KEEP=1 keeps the cluster,
#   ENGINE_IMAGE and RUNTIME_IMAGE (default localhost/<name>:<HEAD sha>; with SKIP_BUILD=1
#   they must already be built), JINGLES_ADAPTER_CACHE (a directory kept across runs for
#   the adapters' Go build and module caches; default a temporary one). Needs kind,
#   kubectl, git, go, and python3; render needs only kubectl, git, and go. Adapter pods
#   download any module the seeded cache lacks from proxy.golang.org, so the cluster
#   needs the internet.
set -euo pipefail

mode=${1:-run}
repo=$(cd "$(dirname "$0")/.." && pwd)
kind_dir=$repo/deploy/kind
work=$(mktemp -d) # the env, agents, token key, and the copies the builds take
trap 'rm -rf "$work"' EXIT
docker=${DOCKER:-docker}
cluster=${KIND_CLUSTER:-jingles-e2e}
ns=jingles-e2e # kind/jingles.env's NAMESPACE
tag=$(git -C "$repo" rev-parse HEAD)
engine_image=${ENGINE_IMAGE:-localhost/jingles:$tag}
runtime_image=${RUNTIME_IMAGE:-localhost/jingles-adapter-runtime:$tag}
mocks_image=localhost/jingles-e2e-mocks:e2e # kind/mocks.yaml's
adapter_cache=${JINGLES_ADAPTER_CACHE:-$work/adapter-cache}
node=$cluster-control-plane
data=/var/local/jingles-e2e # kind/pv.yaml's hostPath
repo_slug=jingles-e2e/sim                    # fakegithub's default repo, kind's REPOS
if [ "$docker" = podman ]; then
  export KIND_EXPERIMENTAL_PROVIDER=podman
fi

log() { echo "== $*"; }
fail() {
  echo "FAIL: $*" >&2
  exit 1
}

# tracked copies the tracked files under the given paths into dir, as in the repo.
tracked() {
  local dir=$1
  shift
  (cd "$repo" && git ls-files -- "$@" | while read -r f; do
    mkdir -p "$dir/$(dirname "$f")" && cp "$f" "$dir/$f"
  done)
}

# render runs configure on kind's env into kind/generated/, with the adapters' source
# from $1 (default the repo). The token key stays in $work, so tokens survive a render.
render() {
  local src=${1:-$repo}
  # Quiet hours (settings.yaml) hold pings back: a zone where it is noon now keeps the
  # job's ping out of them. Etc/GMT+N is UTC-N.
  local off tz
  off=$((10#$(date -u +%H) - 12))
  if [ "$off" -gt 0 ]; then tz=Etc/GMT+$off; elif [ "$off" -lt 0 ]; then tz=Etc/GMT$off; else tz=Etc/GMT; fi
  {
    cat "$kind_dir/jingles.env"
    echo "IMAGE=$engine_image"
    echo "RUNTIME_IMAGE=$runtime_image"
    echo "TIMEZONE=$tz"
  } >"$work/jingles.env"
  rm -rf "$work/agents"
  cp -R "$repo/config/agents" "$work/agents"
  cp -R "$kind_dir/agents/." "$work/agents/"
  (cd "$repo/deploy/configure" && GOWORK=off go build -o "$work/configure" .)
  "$work/configure" -env "$work/jingles.env" -deploy "$repo/engine/deploy" \
    -settings "$repo/deploy/settings.yaml" -agents "$work/agents" \
    -out "$kind_dir/generated" -repo "$src" -tokens-key "$work/adapter-tokens.key"
}

if [ "$mode" = render ]; then
  render
  kubectl kustomize "$kind_dir" >/dev/null
  kubectl kustomize "$kind_dir/adapters" >/dev/null
  log "rendered $kind_dir/generated; kubectl kustomize of kind/ and kind/adapters is clean"
  exit 0
fi
[ "$mode" = run ] || fail "usage: $0 [render|run]"
for tool in kind kubectl git go python3 "$docker"; do
  command -v "$tool" >/dev/null || fail "$tool is not installed"
done

# --- Images and the cluster -------------------------------------------------------------
up= # set once the cluster is ready, so a failure before it dumps nothing
kind_pid=
dump() {
  set +e
  log "diagnostics"
  kubectl -n "$ns" get all,pvc,networkpolicy,configmap -o wide
  kubectl -n "$ns" get events --sort-by=.lastTimestamp | tail -60
  echo "---- fakegithub calls"
  kubectl -n "$ns" exec deployment/fakegithub -- curl -fsS localhost:8092/_fake/calls
  echo
  echo "---- fakeslack posts"
  kubectl -n "$ns" exec deployment/fakeslack -- curl -fsS localhost:8091/_fake/posts
  echo
  for p in $(kubectl -n "$ns" get pods -o name); do
    echo "---- $p"
    kubectl -n "$ns" describe "$p" | tail -25
    kubectl -n "$ns" logs "$p" --all-containers --prefix --tail=200
  done
}
finish() {
  local code=$?
  if [ -n "$kind_pid" ]; then wait "$kind_pid" || true; fi
  if [ "$code" != 0 ] && [ -n "$up" ]; then dump; fi
  if [ -z "${KEEP:-}" ]; then
    kind delete cluster --name "$cluster" >/dev/null 2>&1 || true
  else
    log "kept cluster $cluster (kind delete cluster --name $cluster)"
  fi
  rm -rf "$work"
  exit "$code"
}
if [ -z "${SKIP_BUILD:-}" ]; then
  log "building $engine_image and $runtime_image"
  "$docker" build -t "$engine_image" -f "$repo/engine/Dockerfile" "$repo"
  "$docker" build -t "$runtime_image" -f "$repo/runtime/Dockerfile" "$repo"
fi
# The cluster comes up while the mocks, the render, and the caches build.
kind delete cluster --name "$cluster" >/dev/null 2>&1 || true
log "creating kind cluster $cluster in the background"
trap finish EXIT
kind create cluster --name "$cluster" --wait 3m >"$work/kind.log" 2>&1 &
kind_pid=$!

# --- Builds on this host ----------------------------------------------------------------
# The pods' GOARCH, as the runtime image's Go reports it.
arch=$("$docker" run --rm --entrypoint go "$runtime_image" env GOARCH)
log "building $mocks_image"
mkdir -p "$work/mocks"
for main in github/cmd/fakegithub slack/cmd/fakeslack; do
  (cd "$repo/adapters/${main%%/*}" && GOOS=linux GOARCH=$arch CGO_ENABLED=0 GOWORK=off \
    go build -trimpath -o "$work/mocks/${main##*/}" "./${main#*/}")
done
"$docker" build -t "$mocks_image" --build-arg "RUNTIME_IMAGE=$runtime_image" \
  -f "$kind_dir/mocks.Dockerfile" "$work/mocks"

render

# The adapter pods' shared Go caches (kind/adapters/env.yaml): every adapter built here as
# runtime/supervisor builds it (its goEnv; -buildvcs=false, as its source has no .git), so
# the compiled packages match the pods' and their first builds only link. Modules come
# from this host's module cache first. -modcacherw lets the temporary directory go.
log "seeding the adapters' Go caches"
mkdir -p "$adapter_cache"
adapter_cache=$(cd "$adapter_cache" && pwd) # the builds run in each adapter's directory
proxy="file://$(go env GOMODCACHE)/cache/download,$(go env GOPROXY)"
for mod in "$repo"/adapters/*/go.mod; do
  (cd "$(dirname "$mod")" && GOOS=linux GOARCH=$arch CGO_ENABLED=0 GOTOOLCHAIN=local GOWORK=off \
    GOFLAGS="-trimpath -buildvcs=false -modcacherw" GOPROXY=$proxy \
    GOCACHE=$adapter_cache/build GOMODCACHE=$adapter_cache/mod go build -o /dev/null .)
done

# --- Deploy -----------------------------------------------------------------------------
created=0
wait "$kind_pid" || created=$?
kind_pid=
cat "$work/kind.log"
[ "$created" = 0 ] || fail "kind create cluster exited $created"
up=1
kubectl config use-context "kind-$cluster" >/dev/null
# pv.yaml's hostPath, with the seeded caches at cache/go: pods run as non-root UIDs the
# node's root-owned directories would refuse.
log "copying the adapters' Go caches to the node"
"$docker" exec "$node" mkdir -p "$data/cache/go"
COPYFILE_DISABLE=1 tar -C "$adapter_cache" -cf - build mod | "$docker" exec -i "$node" tar -C "$data/cache/go" -xf -
"$docker" exec "$node" chmod -R a+rwX "$data"
# One archive, so the layers the mocks share with the runtime image load once.
log "loading $engine_image, $runtime_image, and $mocks_image"
save=("$docker" save -o "$work/images.tar")
if [ "$docker" = podman ]; then save+=(--multi-image-archive); fi
"${save[@]}" "$engine_image" "$runtime_image" "$mocks_image"
kind load image-archive --name "$cluster" "$work/images.tar"
rm -f "$work/images.tar"

log "applying deploy/kind"
kubectl create namespace "$ns"
kubectl config set-context --current --namespace "$ns" >/dev/null
kubectl apply -k "$kind_dir"
kubectl wait --for=condition=available deployment/fakegithub deployment/fakeslack --timeout=5m
kubectl rollout status deployment/jingles-controller --timeout=10m
# Each adapter pod downloads modules and builds its adapter on its first start.
kubectl wait --for=condition=available deployment -l jingles.io/role=adapter --timeout=15m

# --- Agents -----------------------------------------------------------------------------
# finished waits for the controller to log the end of e2e-commenter's run on PR $1, or fails after $2 seconds.
finished() {
  local pr=$1 limit=$2
  local deadline=$((SECONDS + limit))
  until kubectl logs deployment/jingles-controller | grep -E "msg=finished .*agent=e2e-commenter subject=github/pr/$repo_slug#$pr end=DONE"; do
    if kubectl logs deployment/jingles-controller | grep -E "agent=e2e-commenter subject=github/pr/$repo_slug#$pr .*(why|err)="; then
      fail "e2e-commenter's run on PR $pr failed"
    fi
    [ "$SECONDS" -lt "$deadline" ] || fail "no finished run of e2e-commenter on PR $pr in ${limit}s"
    sleep 1
  done
}
fake() { kubectl exec deployment/fakegithub -- curl -fsS "$@"; }
# expect fails unless the python expression is true of the JSON on stdin (as `j`).
expect() {
  python3 -c 'import json, sys; j = json.load(sys.stdin); sys.exit(0 if eval(sys.argv[1]) else 1)' "$1" ||
    fail "$2"
}

log "PR 1, seeded: first sight"
finished 1 600
calls=$(fake localhost:8092/_fake/calls)
pulls=/repos/$repo_slug/pulls/1
echo "$calls" | expect "any(c['method'] == 'POST' and c['path'] == '/repos/$repo_slug/issues/1/comments' and 'e2e-commenter saw' in json.dumps(c['body']) for c in j)" \
  "the agent's comment did not reach GitHub"
echo "$calls" | expect "not any(c['path'].endswith('/requested_reviewers') for c in j)" \
  "api-proxy let an ungranted call reach GitHub"
echo "$calls" | expect "any(c['method'] == 'PUT' and c['path'].startswith('$pulls/reviews/') and c['path'].endswith('/dismissals') for c in j)" \
  "the end action did not dismiss the stale approval"
fake localhost:8092$pulls/reviews | expect "[r['state'] for r in j] == ['DISMISSED']" "the stale approval is not dismissed"
# The ping goes out on the controller's next flush; 2 minutes for it.
deadline=$((SECONDS + 120))
while [ "$SECONDS" -lt "$deadline" ]; do
  posts=$(kubectl exec deployment/fakeslack -- curl -fsS localhost:8091/_fake/posts)
  if echo "$posts" | python3 -c 'import json, sys; sys.exit(0 if any(p["webhook"] == "triggers/E2E/kind" and "commented (e2e-commenter)" in json.dumps(p["body"]) for p in json.load(sys.stdin)) else 1)'; then
    break
  fi
  sleep 1
done
echo "$posts" | expect "any('commented (e2e-commenter)' in json.dumps(p['body']) for p in j)" "no commented ping reached Slack"
kubectl get jobs -l jingles.io/role=agent -o jsonpath='{range .items[*]}{.metadata.name} {.status.succeeded}{"\n"}{end}'

log "PR 2, opened while watched: a trigger"
fake -X POST -d '{"prs":[{"author":"contrib","title":"Add a metric","branch":"add-metric"}]}' localhost:8092/_fake/seed |
  expect "j['numbers'] == [2]" "seeding PR 2 failed"
finished 2 300
fake localhost:8092/_fake/calls | expect "any(c['method'] == 'POST' and c['path'] == '/repos/$repo_slug/issues/2/comments' for c in j)" \
  "the agent's comment on PR 2 did not reach GitHub"

# --- An adapter-only change -------------------------------------------------------------
log "an adapter-only change: slack's source gains a comment"
pod_state() { kubectl get pods -l "$1" -o jsonpath='{range .items[*]}{.metadata.uid} {.status.containerStatuses[*].restartCount}{"\n"}{end}'; }
controller_before=$(pod_state jingles.io/role=controller)
github_gen=$(kubectl get deployment/jingles-adapter-github -o jsonpath='{.metadata.generation}')
slack_before=$(pod_state jingles.io/connection=slack-alerts)
source_cm() { kubectl get deployment/jingles-adapter-slack-alerts -o jsonpath='{.spec.template.spec.volumes[?(@.configMap)].configMap.name}'; }
cm_before=$(source_cm)
rm -rf "$work/repo"
tracked "$work/repo" adapterkit adapters
echo "// An adapter-only change (scripts/kind-e2e.sh)." >>"$work/repo/adapters/slack/main.go"
render "$work/repo"
kubectl apply -k "$kind_dir/adapters"
kubectl rollout status deployment/jingles-adapter-slack-alerts --timeout=10m
cm_after=$(source_cm)
if [ "$cm_after" = "$cm_before" ] || ! grep -q "name: $cm_after$" "$kind_dir/generated/adapters/kustomization.yaml"; then
  fail "jingles-adapter-slack-alerts mounts $cm_after, not the new source"
fi
[ "$(pod_state jingles.io/connection=slack-alerts)" != "$slack_before" ] || fail "the slack-alerts adapter pod did not roll"
[ "$(pod_state jingles.io/role=controller)" = "$controller_before" ] ||
  fail "the controller pod restarted on an adapter-only change"
[ "$(kubectl get deployment/jingles-adapter-github -o jsonpath='{.metadata.generation}')" = "$github_gen" ] ||
  fail "the github adapter changed on slack's change"

log "PASS"
