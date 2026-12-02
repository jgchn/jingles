"""Tests for jingles.jobs.llm_proxy: a real server on a free port, a mocked upstream."""

import signal
import threading
from collections.abc import Iterator

import httpx
import pytest

from jingles.jobs import llm_proxy

UPSTREAM = "https://litellm.test/"
KEY = "real-litellm-key"


@pytest.fixture
def upstream() -> dict:
    """What the mocked LiteLLM saw, and a hook to script its response."""
    body = httpx.ByteStream(b'{"ok": true}')  # unread, like a real transport's response
    ok = httpx.Response(200, headers={"content-type": "application/json"}, stream=body)
    return {"requests": [], "respond": lambda req: ok}


@pytest.fixture
def proxy(upstream: dict) -> Iterator[str]:
    def handle(req: httpx.Request) -> httpx.Response:
        req.read()
        upstream["requests"].append(req)
        return upstream["respond"](req)

    server = llm_proxy.make_server(UPSTREAM, KEY, port=0, transport=httpx.MockTransport(handle))
    thread = threading.Thread(target=server.serve_forever, args=(0.01,), daemon=True)
    thread.start()
    yield f"http://127.0.0.1:{server.server_address[1]}"
    server.shutdown()
    server.server_close()


@pytest.mark.parametrize("path", ["/v1/messages", "/v1/messages/count_tokens"])
def test_forwards_the_messages_paths_with_its_own_key(proxy: str, upstream: dict, path) -> None:
    headers = {
        "authorization": "Bearer jingles-sidecar",
        "x-api-key": "client-key",
        "anthropic-version": "2023-06-01",
    }
    resp = httpx.post(f"{proxy}{path}?beta=true", content=b'{"m":1}', headers=headers)
    assert resp.status_code == 200 and resp.json() == {"ok": True}
    (req,) = upstream["requests"]
    assert str(req.url) == f"https://litellm.test{path}?beta=true"
    assert req.content == b'{"m":1}'
    assert req.headers["authorization"] == f"Bearer {KEY}"
    assert req.headers.get_list("authorization") == [f"Bearer {KEY}"]
    assert "x-api-key" not in req.headers and req.headers["accept-encoding"] == "identity"
    assert req.headers["anthropic-version"] == "2023-06-01"


@pytest.mark.parametrize(
    ("method", "path"),
    [
        ("GET", "/v1/messages"),
        ("POST", "/v1/models"),
        ("POST", "/v1/messages/batches"),
        ("POST", "/v1/chat/completions"),
        ("POST", "/v1/messages/../models"),
        ("POST", "//evil.example/v1/messages"),
        ("POST", "/"),
        ("DELETE", "/v1/messages"),
    ],
)
def test_refuses_everything_else(proxy: str, upstream: dict, method: str, path: str) -> None:
    with httpx.Client() as client:
        req = client.build_request(method, proxy, content=b"{}")
        req.url = req.url.copy_with(raw_path=path.encode())
        assert client.send(req).status_code == 404
    assert upstream["requests"] == []


def test_refuses_oversize_and_unsized_bodies(proxy: str, upstream: dict) -> None:
    big = b"x" * (llm_proxy.MAX_BODY_BYTES + 1)
    assert httpx.post(f"{proxy}/v1/messages", content=big).status_code == 413
    chunked = httpx.post(f"{proxy}/v1/messages", content=iter([b"{}"]))  # no content-length
    assert chunked.status_code == 411
    assert upstream["requests"] == []


def test_streams_sse_as_it_arrives(proxy: str, upstream: dict) -> None:
    """The second event is only sent once the client has read the first, so a buffering
    proxy would never deliver the first on its own."""
    first_read = threading.Event()

    def events() -> Iterator[bytes]:
        yield b"event: message_start\ndata: {}\n\n"
        first_read.wait(5)
        yield b"event: message_stop\ndata: {}\n\n"

    class Events(httpx.SyncByteStream):
        def __iter__(self) -> Iterator[bytes]:
            return events()

    sse = {"content-type": "text/event-stream"}
    upstream["respond"] = lambda req: httpx.Response(200, headers=sse, stream=Events())
    with httpx.stream("POST", f"{proxy}/v1/messages", content=b"{}") as resp:
        assert resp.headers["content-type"] == "text/event-stream"
        chunks = resp.iter_raw()
        assert next(chunks) == b"event: message_start\ndata: {}\n\n"
        first_read.set()
        assert b"".join(chunks) == b"event: message_stop\ndata: {}\n\n"


def test_upstream_failure_is_a_502(proxy: str, upstream: dict) -> None:
    def fail(req: httpx.Request) -> httpx.Response:
        raise httpx.ConnectError("down")

    upstream["respond"] = fail
    assert httpx.post(f"{proxy}/v1/messages", content=b"{}").status_code == 502


def test_main_requires_the_key_and_upstream(monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.delenv("LITELLM_KEY", raising=False)
    monkeypatch.setenv(llm_proxy.ENV_UPSTREAM, UPSTREAM)
    with pytest.raises(SystemExit, match="LITELLM_KEY"):
        llm_proxy.main()


def test_main_exits_cleanly_on_sigterm(monkeypatch: pytest.MonkeyPatch) -> None:
    """The sidecar stops with exit 0 when the pod ends, instead of being killed."""
    monkeypatch.setenv(llm_proxy.ENV_LITELLM_KEY, KEY)
    monkeypatch.setenv(llm_proxy.ENV_UPSTREAM, UPSTREAM)
    previous = signal.getsignal(signal.SIGTERM)

    class Server:
        def serve_forever(self) -> None:
            signal.raise_signal(signal.SIGTERM)

    monkeypatch.setattr(llm_proxy, "make_server", lambda *a, **k: Server())
    try:
        with pytest.raises(SystemExit) as exit_info:
            llm_proxy.main()
    finally:
        signal.signal(signal.SIGTERM, previous)
    assert exit_info.value.code == 0
