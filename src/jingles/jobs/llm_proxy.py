"""`jingles-llm-proxy`: the agent pod's LiteLLM sidecar (owner: jobs). DESIGN.md 8.

Keeps the LiteLLM key out of the claude container: claude talks to this proxy on
127.0.0.1:4000 with a placeholder token, and the proxy, which alone has LITELLM_KEY in its
env, forwards POST /v1/messages and /v1/messages/count_tokens to the upstream
($JINGLES_LLM_UPSTREAM, cfg.llm.base_url) with its own Authorization header. Client auth
headers are dropped, request bodies are capped at MAX_BODY_BYTES, responses (SSE included)
stream back as they arrive, and every other method or path gets 404.
"""

import os
import signal
import sys
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import urlsplit

import httpx

from jingles.config import ENV_LITELLM_KEY

HOST, PORT = "127.0.0.1", 4000
ENV_UPSTREAM = "JINGLES_LLM_UPSTREAM"
PATHS = frozenset({"/v1/messages", "/v1/messages/count_tokens"})
MAX_BODY_BYTES = 20 << 20
# Never forwarded upstream: client credentials, hop-by-hop headers, and ones httpx sets.
_HOP_BY_HOP = {"connection", "keep-alive", "te", "trailer", "transfer-encoding", "upgrade"}
_DROP_REQUEST = _HOP_BY_HOP | {
    "authorization",
    "x-api-key",
    "proxy-authorization",
    "cookie",
    "host",
    "content-length",
    "accept-encoding",
}


def _handler(client: httpx.Client, upstream: str, key: str) -> type[BaseHTTPRequestHandler]:
    class Handler(BaseHTTPRequestHandler):
        # HTTP/1.0: the response ends when the connection closes, so a stream of unknown
        # length needs no chunked encoding.
        protocol_version = "HTTP/1.0"

        def log_message(self, *args) -> None:  # request lines would only be noise
            pass

        def do_POST(self) -> None:
            url = urlsplit(self.path)
            if url.path not in PATHS:
                return self.send_error(404, "not found")
            if "transfer-encoding" in self.headers:
                return self.send_error(411, "chunked request bodies are not accepted")
            try:
                length = int(self.headers.get("content-length", ""))
            except ValueError:
                return self.send_error(411, "content-length required")
            if not 0 <= length <= MAX_BODY_BYTES:
                return self.send_error(413, f"request body over {MAX_BODY_BYTES} bytes")
            body = self.rfile.read(length)
            headers = {k: v for k, v in self.headers.items() if k.lower() not in _DROP_REQUEST}
            headers["authorization"] = f"Bearer {key}"
            headers["accept-encoding"] = "identity"  # so SSE chunks pass straight on
            target = upstream + url.path + (f"?{url.query}" if url.query else "")
            req = client.build_request("POST", target, headers=headers, content=body)
            try:
                resp = client.send(req, stream=True)
            except httpx.HTTPError as e:
                return self.send_error(502, f"upstream unreachable: {type(e).__name__}")
            try:
                self.send_response(resp.status_code)
                for k, v in resp.headers.multi_items():
                    if k.lower() not in _HOP_BY_HOP:
                        self.send_header(k, v)
                self.end_headers()
                for chunk in resp.iter_raw():  # no chunk_size: that would buffer
                    self.wfile.write(chunk)
                    self.wfile.flush()
            except (httpx.HTTPError, OSError):
                pass  # upstream or client went away mid-stream; the connection closes
            finally:
                resp.close()

        def do_GET(self) -> None:
            self.send_error(404, "not found")

        do_PUT = do_DELETE = do_PATCH = do_HEAD = do_OPTIONS = do_GET

    return Handler


def make_server(
    upstream: str, key: str, *, host: str = HOST, port: int = PORT, transport=None
) -> ThreadingHTTPServer:
    """The proxy server, not yet serving (tests pass an httpx transport and port 0)."""
    timeout = httpx.Timeout(600, connect=10)  # a long generation may stream for minutes
    client = httpx.Client(timeout=timeout, transport=transport)
    server = ThreadingHTTPServer((host, port), _handler(client, upstream.rstrip("/"), key))
    server.daemon_threads = True
    return server


def main() -> None:
    key, upstream = os.environ.get(ENV_LITELLM_KEY), os.environ.get(ENV_UPSTREAM)
    if not key or not upstream:
        sys.exit(f"{ENV_LITELLM_KEY} and {ENV_UPSTREAM} are required")
    # PID 1 in its container gets no default SIGTERM action, so without this the kubelet
    # waits out the grace period when the agent finishes, then kills the sidecar (exit 137).
    signal.signal(signal.SIGTERM, lambda *_: sys.exit(0))
    make_server(upstream, key).serve_forever()
