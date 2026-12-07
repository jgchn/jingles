#!/usr/bin/env bash
# Check the module boundaries Go itself cannot: each adapter in adapters/ imports only
# adapterkit, its own packages, the standard library, and third-party modules (never the
# engine, another adapter, or a test module), tests included; each adapter's engine tests
# (adapters/<name>/enginetest, a module of their own) import no other adapter; and nothing
# under engine/ (its binaries, the controller's among them, its exported packages, and its
# tests) imports or requires an adapter, nor holds a module of its own that could, so an
# adapter change never rebuilds the engine image or needs a change under engine/. Nor does
# any file under engine/ name an adapter (github.com module paths aside), save the few in
# named_ok, each with its reason.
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

for dir in "$repo"/adapters/*/enginetest/; do
  [ -f "$dir/go.mod" ] || continue
  own=$(cd "$dir/.." && go list -m)
  mod=$(cd "$dir" && go list -m)
  bad=$(cd "$dir" && { go list -deps -test -f '{{.ImportPath}}' ./... | cut -d' ' -f1; go list -m -f '{{.Path}}' all; } | sort -u \
    | grep '^github.com/jgchn/jingles/adapters/' \
    | grep -v "^$own\(/.*\)\{0,1\}\(\.test\)\{0,1\}\$" || true)
  if [ -n "$bad" ]; then
    echo "$mod imports another adapter:"; echo "$bad"; status=1
  fi
done

bad=$(cd "$repo/engine" && { go list -deps -test -f '{{.ImportPath}}' ./...; go list -m all; } | grep 'github.com/jgchn/jingles/adapters/' || true)
if [ -n "$bad" ]; then
  echo "the engine imports or requires adapter code:"; echo "$bad"; status=1
fi
bad=$(cd "$repo/engine" && find . -name go.mod ! -path ./go.mod ! -path "*/testdata/*")
if [ -n "$bad" ]; then
  echo "modules under engine/ (move them out, as integration/ is):"; echo "$bad"; status=1
fi

# file<TAB>why it may name an adapter
named_ok=$(printf '%s\t%s\n' \
  engine/internal/store/subjectkeys.go "migration 11 is frozen: it rewrites the github and slack rows it found" \
  engine/internal/store/subjectkeys_test.go "tests migration 11 on such rows" \
  engine/internal/store/schemas_test.go "seeds the rows of the schemas before migration 11" \
  engine/internal/store/schema.go "migration 1's SQL is frozen" \
  engine/internal/sandbox/npmlock_test.go "npm's github: dependency syntax, which the lock check refuses")
named='github|slack|jingles-(gh|git|push)|\bschedule\b'
bad=$(cd "$repo" && git grep --untracked -nIiE "$named" -- engine \
  | sed -E 's#(api\.)?github\.com##gI; s#\.github/##g' | grep -iE "$named" \
  | grep -vF -f <(printf '%s\n' "$named_ok" | cut -f1 | sed 's/$/:/') || true)
if [ -n "$bad" ]; then
  echo "files under engine/ name an adapter (move it to the adapter, or make it generic):"; echo "$bad"; status=1
fi

[ "$status" = 0 ] && echo "module boundaries ok"
exit "$status"
