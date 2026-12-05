#!/usr/bin/env python3
"""e2e-commenter, the kind end-to-end job's script agent (scripts/kind-e2e.sh).

Through api-proxy with its run token, it reads its PR, makes a call its grant does not
allow (which must be refused), and comments on the PR with the head it saw. The last
line on stdout is the result line, RESULT: DONE. Any surprise exits 1, which fails the run.
"""

import json
import os
import sys
import urllib.error
import urllib.request
from pathlib import Path


def call(method: str, path: str, body: object = None) -> object:
    """One api-proxy call on the run's connection; raises HTTPError on a non-2xx answer."""
    token = Path(os.environ["JINGLES_RUN_TOKEN_FILE"]).read_text().strip()
    base = os.environ["JINGLES_PROXY_URL"].rstrip("/")
    url = f"{base}/{os.environ['JINGLES_CONNECTION']}{path}"
    data = None if body is None else json.dumps(body).encode()
    req = urllib.request.Request(url, data=data, method=method)
    req.add_header("Authorization", f"Bearer {token}")
    req.add_header("Content-Type", "application/json")
    with urllib.request.urlopen(req, timeout=60) as resp:
        return json.loads(resp.read() or b"null")


def main() -> int:
    ctx = json.loads(Path(os.environ["JINGLES_RUN_CONTEXT"]).read_text())
    # github/pr/<owner>/<name>#<number>
    repo, _, number = ctx["subject"].split("/", 2)[2].rpartition("#")
    head = call("GET", f"/repos/{repo}/pulls/{number}")["head"]["sha"]
    try:
        call("POST", f"/repos/{repo}/pulls/{number}/requested_reviewers", {"reviewers": ["x"]})
    except urllib.error.HTTPError as e:
        if not 400 <= e.code < 500:
            raise
    else:
        print("api-proxy let through a call the grant does not allow", file=sys.stderr)
        return 1
    call("POST", f"/repos/{repo}/issues/{number}/comments", {"body": f"e2e-commenter saw {head}"})
    print(f"RESULT: DONE (commented on {repo}#{number} at {head[:7]})")
    return 0


if __name__ == "__main__":
    sys.exit(main())
