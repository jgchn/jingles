#!/usr/bin/env bash
# Check the module boundaries Go itself cannot: each adapter in adapters/ imports only
# adapterkit, its own packages, the standard library, and third-party modules (never the
# engine, another adapter, or a test module), tests included; and the engine's binaries,
# the controller's among them, link no adapter, so an adapter change never rebuilds the
# engine image.
# Usage: scripts/go-deps-check.sh, from anywhere. Needs only the module cache.
set -euo pipefail

repo=$(cd "$(dirname "$0")/.." && pwd)
export GOWORK=off
status=0

for dir in "$repo"/adapters/*/; do
  mod=$(cd "$dir" && go list -m)
  bad=$(cd "$dir" && go list -deps -test -f '{{.ImportPath}}' ./... | cut -d' ' -f1 | sort -u \
    | grep '^github.com/jgchn/jingles/' \
    | grep -v -e '^github.com/jgchn/jingles/adapterkit/' -e "^$mod\(/.*\)\{0,1\}\(\.test\)\{0,1\}\$" || true)
  if [ -n "$bad" ]; then
    echo "$mod imports what an adapter may not:"; echo "$bad"; status=1
  fi
done

bad=$(cd "$repo/engine" && { go list -deps ./cmd/...; go list -m all; } | grep 'github.com/jgchn/jingles/adapters/' || true)
if [ -n "$bad" ]; then
  echo "the engine's binaries link adapter code:"; echo "$bad"; status=1
fi

[ "$status" = 0 ] && echo "module boundaries ok"
exit "$status"
