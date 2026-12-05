#!/usr/bin/env bash
# Print one agent run's transcript (stream-json, one event per line) from the controller's
# PVC. Usage: engine/deploy/transcript.sh <run-id>. Read-only: it only runs `cat` in the controller.
# The namespace is $NAMESPACE, else NAMESPACE from engine/deploy/jingles.env, else jchen.
set -euo pipefail

DEPLOY_DIR=$(cd "$(dirname "$0")" && pwd)
DATA_DIR=/data # cluster.data_dir: the PVC mount in engine/deploy/base/controller.yaml

[ $# -eq 1 ] || { echo "usage: $0 <run-id>" >&2; exit 2; }
run_id=$1
[[ $run_id =~ ^[0-9]+$ ]] || { echo "$0: run id must be a number, got '$run_id'" >&2; exit 2; }

ns=${NAMESPACE:-}
if [ -z "$ns" ] && [ -f "$DEPLOY_DIR/jingles.env" ]; then
  ns=$(sed -n 's/^NAMESPACE=//p' "$DEPLOY_DIR/jingles.env" | tail -n 1)
fi
ns=${ns:-jchen}

exec kubectl -n "$ns" exec deploy/jingles-controller -c controller -- \
  cat "$DATA_DIR/runs/$run_id/transcript.jsonl"
