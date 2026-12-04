#!/usr/bin/env bash
# Check the Go engine's image (engine/Dockerfile) the way OpenShift runs its pods, so
# problems that only show up on the cluster fail CI instead: an arbitrary UID in group
# 0, a read-only root filesystem, the controller's memory limit with no swap, and
# (JINGLES_UNOWNED_DIR) a root-owned writable mount standing in for an emptyDir root.
# It checks the tools are there, the script agents parse under the image's Python, and
# the engine's tests pass inside the image.
# Usage: scripts/engine-image-check.sh IMAGE. Needs docker (or DOCKER=podman) and
# network for Go module downloads.
set -euo pipefail

image=${1:?usage: $0 IMAGE}
docker=${DOCKER:-docker}
repo=$(cd "$(dirname "$0")/.." && pwd)
uid=1000770000            # an OpenShift-style arbitrary UID with no passwd entry
memory=2g                 # engine/deploy/base/controller.yaml limits.memory

"$docker" run --rm \
  --user "$uid:0" \
  --read-only \
  --memory "$memory" --memory-swap "$memory" \
  --cap-drop ALL --security-opt no-new-privileges \
  --tmpfs /tmp:rw,exec,mode=1777,size=4g \
  --tmpfs /home/jingles:rw,mode=1777,size=256m \
  --tmpfs /work:rw,mode=1777,size=1g \
  -v "$repo:/src:ro" \
  -e JINGLES_IMAGE_TEST=1 \
  -e JINGLES_UNOWNED_DIR=/work \
  -w /tmp \
  "$image" \
  sh -ec '
    echo "== tools"
    for tool in jingles-controller jingles-agent-run jingles-gh jingles-gh-get jingles-git \
        jingles-push sandbox-run jingles-llm-proxy jingles-npm-lock jingles-import \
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

    echo "== engine tests as UID $(id -u)"
    export GOPATH=/tmp/go GOCACHE=/tmp/gocache GOFLAGS=-mod=readonly
    # One package at a time: parallel compiles of client-go exceed the memory limit.
    cd /src/engine && go test -p 1 ./...
  '
