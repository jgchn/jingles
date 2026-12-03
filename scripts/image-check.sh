#!/usr/bin/env bash
# Run the tests inside a built image the way OpenShift runs its pods, so problems that
# only show up on the cluster fail CI instead: an arbitrary UID in group 0, a read-only
# root filesystem, the controller's memory limit with no swap, and (JINGLES_UNOWNED_DIR)
# a root-owned writable mount standing in for an emptyDir root.
# Usage: scripts/image-check.sh IMAGE. Needs docker and network (git, npm, and Go fetches).
set -euo pipefail

image=${1:?usage: $0 IMAGE}
repo=$(cd "$(dirname "$0")/.." && pwd)
uid=1000770000            # an OpenShift-style arbitrary UID with no passwd entry
memory=2g                 # deploy/base/controller.yaml limits.memory
pytest_version=9.2.0      # the version CI's `make test` resolves today

docker run --rm \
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
  sh -ec "
    pip install --quiet --target /tmp/py pytest==$pytest_version
    export PYTHONPATH=/tmp/py
    run() { python -m pytest -p no:cacheprovider --rootdir /src -c /src/pyproject.toml \"\$@\"; }
    echo '== image checks (tests/test_image.py)'
    run /src/tests/test_image.py -v -rP
    echo '== full test suite as UID $uid'
    run /src/tests
  "
