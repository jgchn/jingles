#!/usr/bin/env bash
# Check the adapter runtime image (runtime/Dockerfile) the way the cluster runs an adapter
# pod: an arbitrary UID in group 0, a read-only root filesystem, and a memory limit with no
# swap, with the source tarball mounted as its ConfigMap would be and a tmpfs for the PVC.
# The source is adapterkit/ (non-test Go, go.mod, go.sum, as configure packs it) and a
# one-line adapter on serve.Main; the check passes when the pod turns ready and exits 0 on
# SIGTERM. Then the image-only tests of adapters (JINGLES_IMAGE_TEST: the GitHub mirror's
# git memory), under the GitHub adapter pod's memory limit.
# Usage: scripts/runtime-image-check.sh IMAGE. Needs docker (or DOCKER=podman) and network
# for the module proxy (the adapter's go.mod graph).
set -euo pipefail

image=${1:?usage: $0 IMAGE}
docker=${DOCKER:-docker}
repo=$(cd "$(dirname "$0")/.." && pwd)
uid=1000770000            # an arbitrary non-root UID with no passwd entry
name=jingles-runtime-check-$$

work=$(mktemp -d)
trap '"$docker" rm -f "$name" >/dev/null 2>&1 || true; rm -rf "$work"' EXIT

src=$work/src
mkdir -p "$src/adapters/check" "$work/mount"
(cd "$repo" && git ls-files adapterkit | grep -Ev '(_test\.go$|/testdata/)' | grep -E '(\.go|/go\.mod|/go\.sum)$' \
  | while read -r f; do mkdir -p "$src/$(dirname "$f")" && cp "$f" "$src/$f"; done)
cp "$repo/adapterkit/go.sum" "$src/adapters/check/go.sum"
cat > "$src/adapters/check/go.mod" <<'EOF'
module github.com/jgchn/jingles/adapters/check

go 1.27

require github.com/jgchn/jingles/adapterkit v0.0.0

replace github.com/jgchn/jingles/adapterkit => ../../adapterkit
EOF
cat > "$src/adapters/check/main.go" <<'EOF'
package main

import (
	"github.com/jgchn/jingles/adapterkit/adapter"
	"github.com/jgchn/jingles/adapterkit/serve"
)

func main() { serve.Main(adapter.Info{Name: "check", Capabilities: []adapter.Capability{adapter.CapAPI}}) }
EOF
COPYFILE_DISABLE=1 tar -czf "$work/mount/source.tar.gz" -C "$src" adapterkit adapters
echo check-token > "$work/mount/token"
chmod -R a+rX "$work/mount"

"$docker" run -d --name "$name" \
  --user "$uid:0" \
  --read-only \
  --memory 768m --memory-swap 768m \
  --cap-drop ALL --security-opt no-new-privileges \
  --tmpfs /tmp:rw,exec,mode=1777,size=512m \
  --tmpfs /cache:rw,exec,mode=1777,size=2g \
  -v "$work/mount:/etc/jingles/adapter:ro" \
  -e JINGLES_RUNTIME_ADAPTER=check \
  -e JINGLES_RUNTIME_CACHE=/cache \
  -e JINGLES_ADAPTER_TOKEN_FILE=/etc/jingles/adapter/token \
  "$image" >/dev/null

ready=
for _ in $(seq 180); do
  if "$docker" exec "$name" curl -fsS localhost:8091/readyz >/dev/null 2>&1; then
    ready=1
    break
  fi
  if [ "$("$docker" inspect -f '{{.State.Running}}' "$name")" != true ]; then
    break
  fi
  sleep 1
done
if [ -z "$ready" ]; then
  echo "the adapter did not turn ready"
  "$docker" logs "$name" 2>&1 | tail -40
  exit 1
fi
echo "== ready"
"$docker" stop -t 30 "$name" >/dev/null
code=$("$docker" inspect -f '{{.State.ExitCode}}' "$name")
"$docker" logs "$name" 2>&1 | tail -5
[ "$code" = 0 ] || { echo "exit $code after SIGTERM, want 0"; exit 1; }

# The GitHub adapter pod's limits.memory (engine/deploy/configure, pods.go).
echo "== image-only adapter tests as UID $uid"
(cd "$repo" && git ls-files adapterkit adapters/github \
  | while read -r f; do mkdir -p "$work/test/$(dirname "$f")" && cp "$f" "$work/test/$f"; done)
chmod -R a+rX "$work/test"
"$docker" run --rm \
  --user "$uid:0" \
  --read-only \
  --memory 1g --memory-swap 1g \
  --cap-drop ALL --security-opt no-new-privileges \
  --tmpfs /tmp:rw,exec,mode=1777,size=2g \
  --tmpfs /home/jingles:rw,mode=1777,size=64m \
  -v "$work/test:/src:ro" \
  -e JINGLES_IMAGE_TEST=1 \
  -w /tmp \
  --entrypoint sh \
  "$image" -ec '
    mkdir -p /tmp/repo/adapters
    cp -r /src/adapterkit /tmp/repo/
    cp -r /src/adapters/github /tmp/repo/adapters/
    export GOPATH=/tmp/go GOCACHE=/tmp/gocache GOFLAGS=-mod=readonly
    cd /tmp/repo/adapters/github && go test -count=1 ./mirror/...
  '
