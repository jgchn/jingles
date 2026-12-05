#!/usr/bin/env bash
# Check the Go engine's image (engine/Dockerfile) the way a restricted cluster runs pods, so
# problems that only show up on the cluster fail CI instead: an arbitrary UID in group
# 0, a read-only root filesystem, a memory limit with no swap, and (JINGLES_UNOWNED_DIR)
# a root-owned writable mount standing in for an emptyDir root. First the tools and the
# script agents, under the controller's limit; then the image-only tests, under a sandbox
# pod's limit, since tmpfs counts toward it and Go's caches live there. Those are the
# packages whose tests JINGLES_IMAGE_TEST turns on, the ones that only mean something here
# (engine's internal/sandbox and adapters/github's mirror image_test.go: copies into an
# unowned mount root, real npm and go, git's memory); ci.yml runs the whole suite. A
# package that gates a test on JINGLES_IMAGE_TEST joins the list below.
# Usage: scripts/engine-image-check.sh IMAGE. Needs docker (or DOCKER=podman) and
# network for Go module downloads. JINGLES_GOCACHE names a directory that seeds the
# tests' Go build cache and gets what they add, so CI compiles only what changed; the
# cache is copied into the tmpfs rather than mounted, so it still counts toward the
# limit, and -count=1 keeps test results from coming out of it.
set -euo pipefail

image=${1:?usage: $0 IMAGE}
docker=${DOCKER:-docker}
repo=$(cd "$(dirname "$0")/.." && pwd)
uid=1000770000            # an arbitrary non-root UID with no passwd entry

gocache=()
if [ -n "${JINGLES_GOCACHE:-}" ]; then
  mkdir -p "$JINGLES_GOCACHE"
  # Writable by the arbitrary UID. Entries an earlier check wrote are its own already.
  chmod -R a+rwX "$JINGLES_GOCACHE" 2>/dev/null || true
  gocache=(-v "$(cd "$JINGLES_GOCACHE" && pwd -P):/gocache")
fi

run() { # MEMORY SCRIPT
  "$docker" run --rm \
    --user "$uid:0" \
    --read-only \
    --memory "$1" --memory-swap "$1" \
    --cap-drop ALL --security-opt no-new-privileges \
    --tmpfs /tmp:rw,exec,mode=1777,size=4g \
    --tmpfs /home/jingles:rw,mode=1777,size=256m \
    --tmpfs /work:rw,mode=1777,size=1g \
    -v "$repo:/src:ro" \
    ${gocache[@]+"${gocache[@]}"} \
    -e JINGLES_IMAGE_TEST=1 \
    -e JINGLES_UNOWNED_DIR=/work \
    -w /tmp \
    "$image" \
    sh -ec "$2"
}

# engine/deploy/base/controller.yaml limits.memory
run 2g '
  echo "== tools"
  for tool in jingles-controller jingles-agent-run jingles-gh jingles-gh-get jingles-git \
      jingles-push sandbox-run jingles-llm-proxy jingles-npm-lock \
      claude git go gofmt golangci-lint node npm python3 make; do
    command -v "$tool" >/dev/null || { echo "missing: $tool"; exit 1; }
  done
  claude --version; git --version; go version; golangci-lint version; node --version
  python3 -c "import sys; assert sys.version_info[:2] == (3, 12), sys.version; print(sys.version)"
  if python3 -c "import jingles" 2>/dev/null; then echo "the Python controller is in the image"; exit 1; fi

  echo "== script agents under python3 -I -S"
  for f in /src/config/agents/*.py; do
    [ -e "$f" ] || continue
    python3 -I -S -c "import ast, sys; ast.parse(open(sys.argv[1]).read(), sys.argv[1])" "$f"
    echo "parses: $f"
  done
'

# cluster.sandbox_resources limits.memory (engine/internal/config)
run 8g '
  echo "== image-only tests as UID $(id -u)"
  # A copy this UID owns: git refuses to work in a checkout another user owns, which
  # the cluster never asks of it.
  mkdir -p /tmp/repo
  cp -r /src/adapterkit /src/adapters /src/engine /src/config /tmp/repo/
  export GOPATH=/tmp/go GOCACHE=/tmp/gocache GOFLAGS=-mod=readonly
  if [ -d /gocache ]; then mkdir -p "$GOCACHE" && cp -r --preserve=timestamps /gocache/. "$GOCACHE"/; fi
  (cd /tmp/repo/engine && go test -count=1 ./internal/sandbox/...)
  (cd /tmp/repo/adapters/github && go test -count=1 ./mirror/...)
  if [ -d /gocache ]; then cp -ru "$GOCACHE"/. /gocache/; fi
'
