"""`sandbox-run [--timeout SECONDS] [--] CMD [ARGS...]` (owner: jobs). DESIGN.md 8.

Called by the agent inside its Job. Sends a types.SandboxRequest (cwd relative to the
worktree root) to $JINGLES_SANDBOX_URL/v1/exec with `Authorization: Bearer <token>`, the
run token read from the file $JINGLES_RUN_TOKEN_FILE (never from the env), prints the
returned output, and exits with its exit_code. Without a readable token file it exits 2;
on transport or HTTP errors it prints the error to stderr and exits 125.
"""

import argparse
import os
import sys
from dataclasses import asdict
from pathlib import Path

import httpx

from jingles.jobs import ENV_RUN_TOKEN_FILE, ENV_SANDBOX_URL, ENV_WORKTREE
from jingles.types import SandboxRequest, SandboxResponse

ERROR_EXIT = 125
NO_TOKEN_EXIT = 2
# Requests may queue behind other sandboxes, so wait well past the test timeout.
DEFAULT_HTTP_TIMEOUT_S = 3600.0


def request_exec(
    base_url: str, token: str, req: SandboxRequest, timeout_s: float
) -> SandboxResponse:
    """POST the request and parse the response; raises RuntimeError on any failure."""
    body = {**asdict(req), "argv": list(req.argv)}
    try:
        resp = httpx.post(
            f"{base_url.rstrip('/')}/v1/exec",
            json=body,
            headers={"Authorization": f"Bearer {token}"},
            timeout=httpx.Timeout(timeout_s, connect=10),
        )
        resp.raise_for_status()
        data = resp.json()
        return SandboxResponse(
            exit_code=int(data["exit_code"]),
            output=str(data["output"]),
            timed_out=bool(data.get("timed_out", False)),
        )
    except httpx.HTTPStatusError as e:
        status, text = e.response.status_code, e.response.text
        raise RuntimeError(f"sandbox API returned {status}: {text}") from e
    except (httpx.HTTPError, ValueError, KeyError, TypeError) as e:
        raise RuntimeError(f"sandbox API request failed: {e}") from e


def _relative_cwd(worktree: Path) -> str:
    rel = os.path.relpath(Path.cwd().resolve(), worktree.resolve())
    if rel == ".." or rel.startswith("../"):
        raise RuntimeError(f"run sandbox-run from inside the worktree {worktree}")
    return rel


def _parse_args(argv: list[str] | None) -> argparse.Namespace:
    parser = argparse.ArgumentParser(prog="sandbox-run", description=__doc__.splitlines()[0])
    parser.add_argument("--timeout", type=int, help="seconds; capped by the controller")
    parser.add_argument("cmd", nargs=argparse.REMAINDER)
    args = parser.parse_args(argv)
    if args.cmd[:1] == ["--"]:
        args.cmd = args.cmd[1:]
    if not args.cmd:
        parser.error("missing command")
    return args


def _run_token() -> str | None:
    try:
        return Path(os.environ[ENV_RUN_TOKEN_FILE]).read_text().strip() or None
    except (KeyError, OSError, UnicodeError):
        return None


def main(argv: list[str] | None = None) -> int:
    args = _parse_args(argv)
    if (token := _run_token()) is None:
        print(f"sandbox-run: ${ENV_RUN_TOKEN_FILE} is unset or unreadable", file=sys.stderr)
        return NO_TOKEN_EXIT
    try:
        env = os.environ
        req = SandboxRequest(
            argv=tuple(args.cmd),
            cwd=_relative_cwd(Path(env[ENV_WORKTREE])),
            timeout_s=args.timeout,
        )
        http_timeout = DEFAULT_HTTP_TIMEOUT_S + (args.timeout or 0)
        resp = request_exec(env[ENV_SANDBOX_URL], token, req, http_timeout)
    except (RuntimeError, KeyError) as e:
        print(f"sandbox-run: {e}", file=sys.stderr)
        return ERROR_EXIT
    sys.stdout.write(resp.output)
    if resp.timed_out:
        print("sandbox-run: command timed out", file=sys.stderr)
    return resp.exit_code
