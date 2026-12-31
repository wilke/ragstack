"""The split front itself (split_front.py): its routing table and its relaying.

No server under test, no network beyond 127.0.0.1 sockets this file opens on
port 0: fake upstreams record exactly what reached them. These run in every
invocation, like test_persona_meta.py, because the front is a property of this
suite, not of the implementation under test.

What is held:

* the routing table is complete against the contract: every operation in
  contracts/openapi.yaml is routed to exactly one side, every Go entry is a
  contract operation, and the Go entries are exactly the Go router's
  ``Operations`` (go/internal/tenantapi/httpapi/router.go) and the 16 rows of
  docs/design/go-api-phase1.md section 4.2;
* a write route never reaches Go, a phase-1 read never reaches Python, and no
  request reaches both;
* method, path, query, headers (X-API-Key, Authorization, X-Request-Id) and
  body arrive byte for byte; the response comes back byte for byte, streamed;
  a redirect is relayed, not followed;
* an upstream that is down is a 502 with the contract's error shape, fast.
"""

from __future__ import annotations

import asyncio
import json
import re
import socket
import time
from pathlib import Path

import pytest
import yaml

from split_front import GO, GO_OPERATIONS, PYTHON, SplitFront, Upstream, side_for

# asyncio_mode = auto (pyproject.toml) runs the async tests; no module mark,
# so the sync table tests carry none.
ROOT = Path(__file__).resolve().parent.parent
HTTP_METHODS = {"get", "post", "put", "patch", "delete", "head", "options"}


def _contract_operations() -> list[tuple[str, str]]:
    doc = yaml.safe_load((ROOT / "contracts" / "openapi.yaml").read_text(encoding="utf-8"))
    return [
        (m.upper(), p)
        for p, ops in doc["paths"].items()
        for m in ops
        if m in HTTP_METHODS
    ]


def _sample(template: str) -> str:
    return re.sub(r"\{([^/{}]+)\}", lambda m: f"probe-{m.group(1)}", template)


# --------------------------------------------------------------------------- #
# The table
# --------------------------------------------------------------------------- #
def test_every_contract_operation_is_routed_to_exactly_one_side() -> None:
    ops = _contract_operations()
    assert len(ops) > len(GO_OPERATIONS)
    for method, template in ops:
        sides = {side_for(method, _sample(template))}
        assert sides <= {GO, PYTHON} and len(sides) == 1, (method, template, sides)
        expected = GO if (method, template) in GO_OPERATIONS else PYTHON
        assert side_for(method, _sample(template)) == expected, (
            f"{method} {template}: routed to {side_for(method, _sample(template))}, "
            f"the table says {expected}"
        )


def test_every_go_entry_is_a_contract_operation_and_unique() -> None:
    ops = set(_contract_operations())
    assert len(set(GO_OPERATIONS)) == len(GO_OPERATIONS) == 16
    missing = [op for op in GO_OPERATIONS if op not in ops]
    assert not missing, f"Go-routed operations absent from contracts/openapi.yaml: {missing}"


def test_go_entries_are_the_go_routers_operations() -> None:
    src = (ROOT / "go" / "internal" / "tenantapi" / "httpapi" / "router.go").read_text(encoding="utf-8")
    table = src.split("var Operations = []Operation{", 1)[1].split("\n}\n", 1)[0]
    go_ops = {
        (m.upper(), p)
        for m, p in re.findall(r'Method:\s*http\.Method(\w+),\s*Pattern:\s*"([^"]+)"', table)
    }
    assert len(go_ops) == 16, go_ops
    assert go_ops == set(GO_OPERATIONS), (
        f"only in router.go: {sorted(go_ops - set(GO_OPERATIONS))}; "
        f"only in split_front.py: {sorted(set(GO_OPERATIONS) - go_ops)}"
    )


def test_go_entries_are_the_plans_sixteen_operations() -> None:
    plan = (ROOT / "docs" / "design" / "go-api-phase1.md").read_text(encoding="utf-8")
    section = plan.split("### 4.2 The 16 operations", 1)[1].split("\n### ", 1)[0]
    rows = {
        (m, p) for m, p in re.findall(r"^\| \d+ \| `(GET|POST|PUT|PATCH|DELETE) (/[^`]*)` \|", section, re.M)
    }
    assert rows == set(GO_OPERATIONS)


@pytest.mark.parametrize(
    "method,path,side",
    [
        ("GET", "/v1/collections", GO),
        ("POST", "/v1/collections", PYTHON),  # same path, the write
        ("GET", "/v1/ingest/abc123", GO),
        ("POST", "/v1/ingest/upload", PYTHON),
        ("GET", "/v1/ingest/upload", GO),  # the job-status template (Python 404s it too)
        ("POST", "/v1/ingest", PYTHON),
        ("GET", "/v1/ingest", PYTHON),
        ("GET", "/v1/ingest/a/b", PYTHON),  # a template is ONE segment
        ("GET", "/v1/collections/", PYTHON),  # exact match, no slash folding
        ("GET", "/v1/chunks?ids=a,b", GO),
        ("HEAD", "/v1/version", GO),
        ("HEAD", "/v1/groups", PYTHON),
        ("GET", "/v1/graph/stats", PYTHON),
        ("GET", "/v1/admin/log-level", PYTHON),
        ("DELETE", "/v1/documents/x", PYTHON),
        ("GET", "/v1/documents", GO),
        ("GET", "/__conformance/anything", PYTHON),
    ],
)
def test_side_for(method: str, path: str, side: str) -> None:
    assert side_for(method, path) == side


def test_preflight_routes_as_the_announced_method() -> None:
    assert side_for("OPTIONS", "/v1/query", "POST") == GO
    assert side_for("OPTIONS", "/v1/collections", "POST") == PYTHON
    assert side_for("OPTIONS", "/v1/collections", "get") == GO
    assert side_for("OPTIONS", "/v1/query") == PYTHON


# --------------------------------------------------------------------------- #
# Fake upstreams
# --------------------------------------------------------------------------- #
class FakeUpstream:
    """Reads one request per connection (head + Content-Length body), records
    the raw bytes, and answers with ``respond(raw) -> list[bytes | Event]``:
    bytes are written in order, an asyncio.Event is awaited in between."""

    def __init__(self, name: str, respond=None) -> None:
        self.name = name
        self.requests: list[bytes] = []
        self.respond = respond or self._default
        self.server: asyncio.base_events.Server | None = None
        self.port = 0

    def _default(self, raw: bytes) -> list:
        body = json.dumps({"served_by": self.name}).encode()
        return [
            b"HTTP/1.1 200 OK\r\nContent-Type: application/json\r\n"
            + f"Content-Length: {len(body)}\r\nX-Upstream: {self.name}\r\n\r\n".encode()
            + body
        ]

    async def start(self) -> "FakeUpstream":
        self.server = await asyncio.start_server(self._handle, "127.0.0.1", 0)
        self.port = self.server.sockets[0].getsockname()[1]
        return self

    async def close(self) -> None:
        assert self.server is not None
        self.server.close()
        await self.server.wait_closed()

    async def _handle(self, r: asyncio.StreamReader, w: asyncio.StreamWriter) -> None:
        try:
            head = await r.readuntil(b"\r\n\r\n")
            n = 0
            for line in head.decode("latin-1").split("\r\n"):
                if line.lower().startswith("content-length:"):
                    n = int(line.split(":", 1)[1])
            body = await r.readexactly(n) if n else b""
            raw = head + body
            self.requests.append(raw)
            for piece in self.respond(raw):
                if isinstance(piece, asyncio.Event):
                    await w.drain()
                    await piece.wait()
                else:
                    w.write(piece)
            await w.drain()
        except (asyncio.IncompleteReadError, ConnectionError):
            pass
        finally:
            w.close()


def _dead_port() -> int:
    s = socket.socket()
    s.bind(("127.0.0.1", 0))
    port = s.getsockname()[1]
    s.close()  # nothing listens here now
    return port


async def _front(go_port: int, py_port: int, **kw) -> tuple[SplitFront, int]:
    front = SplitFront(Upstream("127.0.0.1", go_port), Upstream("127.0.0.1", py_port), **kw)
    port = await front.start(0)
    return front, port


async def _raw_exchange(port: int, request: bytes, timeout: float = 10.0) -> bytes:
    r, w = await asyncio.open_connection("127.0.0.1", port)
    w.write(request)
    await w.drain()
    out = await asyncio.wait_for(r.read(), timeout)  # front closes: Connection: close
    w.close()
    return out


@pytest.fixture
async def pair():
    go, py = await FakeUpstream("go").start(), await FakeUpstream("python").start()
    front, port = await _front(go.port, py.port)
    yield go, py, front, port
    await front.close()
    await go.close()
    await py.close()


# --------------------------------------------------------------------------- #
# Relaying
# --------------------------------------------------------------------------- #
async def test_binds_loopback_only(pair) -> None:
    _go, _py, front, _port = pair
    assert front._server is not None
    assert {s.getsockname()[0] for s in front._server.sockets} == {"127.0.0.1"}


async def test_request_reaches_upstream_byte_for_byte(pair) -> None:
    go, py, _front_, port = pair
    body = b'{"query": "x", "collection": "c"}'
    request = (
        b"POST /v1/retrieve?trace=1&x=%2F HTTP/1.1\r\nHost: front.example\r\n"
        b"X-API-Key: conf-key-123\r\nAuthorization: Bearer tok|sig=abc\r\n"
        b"X-Request-Id: 0123456789abcdef\r\nx-odd-Case: Kept As Sent\r\n"
        b"Content-Type: application/json\r\n"
        + f"Content-Length: {len(body)}\r\nConnection: close\r\n\r\n".encode()
        + body
    )
    resp = await _raw_exchange(port, request)
    assert go.requests == [request], "the request must arrive exactly as sent"
    assert py.requests == []
    assert resp == go._default(request)[0], "the response must come back exactly as sent"


async def test_write_never_reaches_go_and_read_never_reaches_python(pair) -> None:
    go, py, front, port = pair
    ops = _contract_operations()
    for method, template in ops:
        if method in ("HEAD", "OPTIONS"):
            continue
        path = _sample(template)
        req = f"{method} {path} HTTP/1.1\r\nHost: x\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"
        await _raw_exchange(port, req.encode())
    sent = [(m, _sample(t)) for m, t in ops if m not in ("HEAD", "OPTIONS")]

    def seen(up: FakeUpstream) -> list[tuple[str, str]]:
        return [tuple(r.split(b"\r\n", 1)[0].decode().split(" ")[:2]) for r in up.requests]

    go_seen, py_seen = seen(go), seen(py)
    # Every request reached exactly one upstream, once.
    assert sorted(go_seen + py_seen) == sorted(sent)
    assert not set(go_seen) & set(py_seen)
    assert len(front.routes) == len(sent)
    go_ops = {(m, _sample(t)) for m, t in GO_OPERATIONS}
    assert set(go_seen) == go_ops, "a phase-1 read reached Python or a non-phase-1 route reached Go"
    for method, _path in go_seen:
        assert method == "GET" or _path in ("/v1/query", "/v1/retrieve"), (
            f"a write reached Go: {method} {_path}"
        )


async def test_keep_alive_connection_alternates_sides(pair) -> None:
    import httpx

    go, py, _front_, port = pair
    async with httpx.AsyncClient(base_url=f"http://127.0.0.1:{port}") as c:
        a = await c.get("/v1/collections", headers={"X-API-Key": "k"})
        b = await c.post("/v1/collections", json={"id": "x"}, headers={"X-API-Key": "k"})
        d = await c.get("/v1/version")
    assert [a.json(), b.json(), d.json()] == [
        {"served_by": "go"}, {"served_by": "python"}, {"served_by": "go"},
    ]
    assert len(go.requests) == 2 and len(py.requests) == 1
    assert b'{"id":"x"}' in py.requests[0] or b'{"id": "x"}' in py.requests[0]


async def test_redirect_is_relayed_not_followed() -> None:
    redirect = (
        b"HTTP/1.1 307 Temporary Redirect\r\nLocation: http://127.0.0.1:1/v1/collections\r\n"
        b"Content-Length: 0\r\n\r\n"
    )
    go = await FakeUpstream("go").start()
    py = await FakeUpstream("python", respond=lambda raw: [redirect]).start()
    front, port = await _front(go.port, py.port)
    try:
        resp = await _raw_exchange(
            port, b"POST /v1/collections HTTP/1.1\r\nHost: x\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"
        )
        assert resp == redirect
        assert len(py.requests) == 1 and go.requests == []
    finally:
        await front.close()
        await go.close()
        await py.close()


async def test_response_is_streamed_not_buffered() -> None:
    release = asyncio.Event()
    head = b"HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nTransfer-Encoding: chunked\r\n\r\n"
    first, second, last = b"5\r\nfirst\r\n", b"6\r\nsecond\r\n", b"0\r\nX-Trailer: t\r\n\r\n"
    go = await FakeUpstream("go", respond=lambda raw: [head, first, release, second, last]).start()
    py = await FakeUpstream("python").start()
    front, port = await _front(go.port, py.port)
    try:
        r, w = await asyncio.open_connection("127.0.0.1", port)
        w.write(b"POST /v1/query HTTP/1.1\r\nHost: x\r\nContent-Length: 2\r\n\r\n{}")
        await w.drain()
        got = b""
        while not got.endswith(first):
            got += await asyncio.wait_for(r.read(1024), 5.0)
        assert got == head + first, "the first chunk must reach the client before the upstream sends more"
        release.set()
        while not got.endswith(last):
            got += await asyncio.wait_for(r.read(1024), 5.0)
        assert got == head + first + second + last
        w.close()
    finally:
        release.set()
        await front.close()
        await go.close()
        await py.close()


async def test_head_request_relays_no_body(pair) -> None:
    go, _py, _front_, port = pair
    go.respond = lambda raw: [b"HTTP/1.1 200 OK\r\nContent-Length: 42\r\n\r\n"]
    resp = await _raw_exchange(port, b"HEAD /v1/version HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n")
    assert resp == b"HTTP/1.1 200 OK\r\nContent-Length: 42\r\n\r\n"
    assert len(go.requests) == 1


@pytest.mark.parametrize("which", [GO, PYTHON])
async def test_upstream_down_is_a_fast_502(which: str) -> None:
    live = await FakeUpstream("live").start()
    dead = _dead_port()
    go_port, py_port = (dead, live.port) if which == GO else (live.port, dead)
    front, port = await _front(go_port, py_port)
    path = b"/v1/version" if which == GO else b"/v1/groups"
    try:
        t0 = time.monotonic()
        resp = await _raw_exchange(port, b"GET " + path + b" HTTP/1.1\r\nHost: x\r\n\r\n", timeout=5.0)
        assert time.monotonic() - t0 < 3.0
        head, _, body = resp.partition(b"\r\n\r\n")
        assert head.startswith(b"HTTP/1.1 502 "), resp
        detail = json.loads(body)["detail"]
        assert set(json.loads(body)) == {"detail"} and which in detail and str(dead) in detail
        assert live.requests == [], "a request for the dead side must not be retried on the other"
    finally:
        await front.close()
        await live.close()


async def test_upstream_closing_without_a_response_is_a_502() -> None:
    go = await FakeUpstream("go", respond=lambda raw: []).start()
    py = await FakeUpstream("python").start()
    front, port = await _front(go.port, py.port)
    try:
        resp = await _raw_exchange(port, b"GET /v1/jobs HTTP/1.1\r\nHost: x\r\n\r\n", timeout=5.0)
        assert resp.startswith(b"HTTP/1.1 502 "), resp
        assert py.requests == []
    finally:
        await front.close()
        await go.close()
        await py.close()


async def test_connect_timeout_is_bounded() -> None:
    """An upstream whose accept queue never answers within the bound: 502, not
    a hang. Simulated with a connect timeout of zero."""
    py = await FakeUpstream("python").start()
    front, port = await _front(_dead_port(), py.port, connect_timeout=0.0)
    try:
        t0 = time.monotonic()
        resp = await _raw_exchange(port, b"GET /v1/config HTTP/1.1\r\nHost: x\r\n\r\n", timeout=5.0)
        assert time.monotonic() - t0 < 3.0
        assert resp.startswith(b"HTTP/1.1 502 "), resp
    finally:
        await front.close()
        await py.close()


async def test_route_log_names_side_method_and_path_only(tmp_path: Path) -> None:
    go, py = await FakeUpstream("go").start(), await FakeUpstream("python").start()
    log = tmp_path / "routes.log"
    front, port = await _front(go.port, py.port, route_log=log)
    try:
        await _raw_exchange(
            port, b"GET /v1/chunks?ids=secret HTTP/1.1\r\nX-API-Key: k-secret\r\nConnection: close\r\n\r\n"
        )
        await _raw_exchange(
            port, b"DELETE /v1/groups/g1 HTTP/1.1\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"
        )
    finally:
        await front.close()
        await go.close()
        await py.close()
    assert log.read_text() == "go GET /v1/chunks\npython DELETE /v1/groups/g1\n"
