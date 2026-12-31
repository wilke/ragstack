"""The split front: a test-only reverse proxy that sends each request to the Go
API or to the Python API by method and path, the way the production gateway
will while a tenant is half switched (docs/design/go-api-phase1.md 6.1 "Tier B,
split front", step P22; the gateway side is risk R1 / question Q16).

Phase 1 of the Go tenant API serves the 16 read operations of plan section 4.2
and nothing else. The Python API serves every other operation. Both run on the
SAME state (registry, ACL and job stores on disk, the same Qdrant and
Elasticsearch), so a conformance run through this front tests Go reads of data
Python wrote: registry reload, share changes, lifecycle transitions.

What it does, and what it must never do:

* routes on ``(method, path)`` only, from :data:`GO_OPERATIONS` (the one table;
  everything not in it goes to Python). ``HEAD`` routes as ``GET`` (both APIs
  answer HEAD on their GET routes); a CORS preflight ``OPTIONS`` routes as the
  method it announces in ``Access-Control-Request-Method``;
* forwards the request line, every header (``X-API-Key``, ``Authorization``,
  ``X-Request-Id``, ``Connection`` ... byte for byte, in order) and the body
  unchanged, and relays the response the same way, streaming: each piece is
  written to the client as it arrives. It adds no header (no ``Via``, no
  ``X-Forwarded-For``), rewrites no ``Location`` and follows no redirect;
* sends each request to exactly ONE upstream, over a fresh connection that is
  closed after the response;
* an upstream it cannot reach within :data:`CONNECT_TIMEOUT` is a 502 with the
  contract's error shape (``{"detail": ...}``), never a hang;
* binds 127.0.0.1 only.

Stdlib only: the suite must not grow a dependency on what it tests.

Usage::

    python split_front.py --go http://127.0.0.1:PORT --python http://127.0.0.1:PORT \\
        --port PORT [--port-file FILE] [--route-log FILE]

``--port 0`` picks a free port; the chosen one is written to ``--port-file``
(and to stderr). ``--route-log`` appends one ``<side> <METHOD> <path>`` line per
request (no query string, no header: nothing secret).
"""

from __future__ import annotations

import argparse
import asyncio
import json
import re
import signal
import sys
from dataclasses import dataclass
from pathlib import Path
from urllib.parse import urlsplit

GO = "go"
PYTHON = "python"

#: The phase-1 operations: what the Go API serves; every other request goes to
#: Python. Source of truth: docs/design/go-api-phase1.md section 4.2 ("The 16
#: operations"), mirrored by ``Operations`` in
#: go/internal/tenantapi/httpapi/router.go. test_split_front.py holds this table
#: to both: every entry must be a contract operation (contracts/openapi.yaml)
#: and an entry of the Go router's table, and the Go table must have no entry
#: missing here. Templates use the contract's ``{name}`` = one path segment.
GO_OPERATIONS: tuple[tuple[str, str], ...] = (
    ("GET", "/health"),
    ("GET", "/v1/health/deep"),
    ("GET", "/v1/version"),
    ("POST", "/v1/query"),
    ("POST", "/v1/retrieve"),
    ("GET", "/v1/collections"),
    ("GET", "/v1/chunks"),
    ("GET", "/v1/prompt-templates"),
    ("GET", "/v1/models/available"),
    ("GET", "/v1/documents"),
    ("GET", "/v1/ingest/{job_id}"),
    ("GET", "/v1/jobs"),
    ("GET", "/v1/config"),
    ("GET", "/v1/stats/stores"),
    ("GET", "/v1/stats/tenants"),
    ("GET", "/v1/stats/models"),
)

CONNECT_TIMEOUT = 5.0
#: A request head larger than this is refused (431) rather than buffered.
MAX_HEAD_BYTES = 64 * 1024
_COPY = 64 * 1024


def _template_regex(template: str) -> re.Pattern[str]:
    parts = re.split(r"(\{[^/{}]+\})", template)
    body = "".join("[^/]+" if p.startswith("{") else re.escape(p) for p in parts)
    return re.compile(f"^{body}$")


_GO_MATCHERS = tuple((m, _template_regex(t)) for m, t in GO_OPERATIONS)


def side_for(method: str, path: str, preflight_method: str | None = None) -> str:
    """Which upstream serves ``method path``: :data:`GO` or :data:`PYTHON`.

    *path* is the request path without the query string. ``HEAD`` is routed as
    ``GET``; ``OPTIONS`` as *preflight_method* when one is given (a CORS
    preflight is answered by whoever serves the real request), else Python.
    """
    m = method.upper()
    if m == "HEAD":
        m = "GET"
    elif m == "OPTIONS":
        if not preflight_method:
            return PYTHON
        m = preflight_method.strip().upper()
    path = path.split("?", 1)[0]
    for op_method, rx in _GO_MATCHERS:
        if op_method == m and rx.match(path):
            return GO
    return PYTHON


# --------------------------------------------------------------------------- #
# HTTP/1.1 framing, just enough to relay one exchange without re-encoding it
# --------------------------------------------------------------------------- #
class _BadRequest(Exception):
    def __init__(self, status: int, detail: str) -> None:
        super().__init__(detail)
        self.status = status
        self.detail = detail


class _NoResponse(Exception):
    """The upstream closed (or broke) before sending a response head."""


@dataclass
class _Head:
    raw: bytes  # the head exactly as received, CRLFCRLF included
    start: str  # request line or status line
    headers: list[tuple[str, str]]  # (lower-cased name, value)

    def get(self, name: str) -> str | None:
        for k, v in self.headers:
            if k == name:
                return v
        return None

    def tokens(self, name: str) -> set[str]:
        out: set[str] = set()
        for k, v in self.headers:
            if k == name:
                out.update(t.strip().lower() for t in v.split(",") if t.strip())
        return out


async def _read_head(reader: asyncio.StreamReader) -> _Head | None:
    """One message head, or None on a clean EOF before any byte."""
    try:
        raw = await reader.readuntil(b"\r\n\r\n")
    except asyncio.IncompleteReadError as e:
        if not e.partial.strip():
            return None
        raise _BadRequest(400, "incomplete message head") from e
    except asyncio.LimitOverrunError as e:
        raise _BadRequest(431, "message head too large") from e
    lines = raw[:-4].decode("latin-1").split("\r\n")
    headers: list[tuple[str, str]] = []
    for line in lines[1:]:
        if ":" not in line:
            raise _BadRequest(400, "malformed header line")
        name, _, value = line.partition(":")
        headers.append((name.strip().lower(), value.strip()))
    return _Head(raw=raw, start=lines[0], headers=headers)


def _content_length(head: _Head) -> int | None:
    values = {v for k, v in head.headers if k == "content-length"}
    if not values:
        return None
    if len(values) != 1:
        raise _BadRequest(400, "conflicting Content-Length")
    value = values.pop()
    if not value.isdigit():
        raise _BadRequest(400, "malformed Content-Length")
    return int(value)


async def _copy_exact(src: asyncio.StreamReader, dst: asyncio.StreamWriter, n: int) -> None:
    while n > 0:
        chunk = await src.read(min(n, _COPY))
        if not chunk:
            raise ConnectionError("peer closed inside a body")
        dst.write(chunk)
        await dst.drain()
        n -= len(chunk)


async def _copy_chunked(src: asyncio.StreamReader, dst: asyncio.StreamWriter) -> None:
    """Relay a chunked body verbatim (sizes, extensions, trailers)."""
    while True:
        line = await src.readuntil(b"\r\n")
        dst.write(line)
        size_txt = line.split(b";", 1)[0].strip()
        try:
            size = int(size_txt, 16)
        except ValueError as e:
            raise ConnectionError("malformed chunk size") from e
        if size == 0:
            while True:  # trailer section, ends with an empty line
                t = await src.readuntil(b"\r\n")
                dst.write(t)
                if t == b"\r\n":
                    await dst.drain()
                    return
        await _copy_exact(src, dst, size + 2)  # data + CRLF


async def _copy_body(head: _Head, src: asyncio.StreamReader, dst: asyncio.StreamWriter) -> bool:
    """Relay the body *head* announces. Returns False when the body is
    delimited by connection close (so the connection cannot be reused)."""
    if "chunked" in head.tokens("transfer-encoding"):
        await _copy_chunked(src, dst)
        return True
    n = _content_length(head)
    if n is not None:
        await _copy_exact(src, dst, n)
        return True
    return False


def _error_response(status: int, detail: str) -> bytes:
    reason = {400: "Bad Request", 431: "Request Header Fields Too Large",
              502: "Bad Gateway"}.get(status, "Error")
    body = json.dumps({"detail": detail}).encode("utf-8")
    return (
        f"HTTP/1.1 {status} {reason}\r\nContent-Type: application/json\r\n"
        f"Content-Length: {len(body)}\r\nConnection: close\r\n\r\n"
    ).encode("latin-1") + body


# --------------------------------------------------------------------------- #
# The proxy
# --------------------------------------------------------------------------- #
@dataclass(frozen=True)
class Upstream:
    host: str
    port: int

    @classmethod
    def parse(cls, url: str) -> "Upstream":
        u = urlsplit(url)
        if u.scheme != "http" or not u.hostname or not u.port or u.path not in ("", "/"):
            raise ValueError(f"upstream must be http://HOST:PORT, got {url!r}")
        return cls(u.hostname, u.port)


class SplitFront:
    """The proxy. ``routes`` records ``(side, method, path)`` per request."""

    def __init__(self, go: Upstream, python: Upstream, route_log: Path | None = None,
                 connect_timeout: float = CONNECT_TIMEOUT) -> None:
        self.upstreams = {GO: go, PYTHON: python}
        self.route_log = route_log
        self.connect_timeout = connect_timeout
        self.routes: list[tuple[str, str, str]] = []
        self._server: asyncio.base_events.Server | None = None

    async def start(self, port: int) -> int:
        self._server = await asyncio.start_server(
            self._client, host="127.0.0.1", port=port, limit=MAX_HEAD_BYTES
        )
        return self._server.sockets[0].getsockname()[1]

    async def close(self) -> None:
        if self._server is not None:
            self._server.close()
            await self._server.wait_closed()

    def _record(self, side: str, method: str, path: str) -> None:
        self.routes.append((side, method, path))
        if self.route_log is not None:
            with self.route_log.open("a", encoding="utf-8") as fh:
                fh.write(f"{side} {method} {path}\n")

    async def _client(self, reader: asyncio.StreamReader, writer: asyncio.StreamWriter) -> None:
        try:
            while await self._exchange(reader, writer):
                pass
        except _BadRequest as e:
            writer.write(_error_response(e.status, f"split front: {e.detail}"))
        except (ConnectionError, asyncio.IncompleteReadError, asyncio.LimitOverrunError):
            pass  # a peer went away mid-message; nothing sensible to answer
        finally:
            try:
                await writer.drain()
            except ConnectionError:
                pass
            writer.close()

    async def _exchange(self, reader: asyncio.StreamReader, writer: asyncio.StreamWriter) -> bool:
        """Relay one request/response. Returns whether the client connection
        may carry another request."""
        req = await _read_head(reader)
        if req is None:
            return False
        parts = req.start.split(" ")
        if len(parts) != 3 or not parts[2].startswith("HTTP/1."):
            raise _BadRequest(400, "malformed request line")
        method, target, version = parts
        path = target.split("?", 1)[0]
        side = side_for(method, path, req.get("access-control-request-method"))
        self._record(side, method, path)
        up = self.upstreams[side]

        try:
            ur, uw = await asyncio.wait_for(
                asyncio.open_connection(up.host, up.port, limit=MAX_HEAD_BYTES),
                self.connect_timeout,
            )
        except (OSError, asyncio.TimeoutError) as e:
            why = "timed out" if isinstance(e, asyncio.TimeoutError) else (e.strerror or type(e).__name__)
            writer.write(_error_response(
                502, f"split front: the {side} upstream at {up.host}:{up.port} is unavailable ({why})"
            ))
            return False  # the request body (if any) was not read: close

        try:
            uw.write(req.raw)
            # The request body is relayed concurrently with the response, so an
            # upstream that answers early (413, 401 before reading) is relayed
            # rather than deadlocked.
            body_task = asyncio.ensure_future(self._request_body(req, reader, uw))
            try:
                reusable = await self._response(ur, writer, method)
            except _NoResponse:
                body_task.cancel()
                writer.write(_error_response(
                    502, f"split front: the {side} upstream closed without a response"
                ))
                return False
            except (ConnectionError, asyncio.IncompleteReadError, asyncio.LimitOverrunError):
                body_task.cancel()  # mid-response: the client sees a cut stream
                return False
            if not body_task.done():
                body_task.cancel()  # response done before the body: framing is lost
                return False
            if body_task.exception() is not None:
                return False
        finally:
            uw.close()

        if not reusable:
            return False
        conn = req.tokens("connection")
        if version == "HTTP/1.0":
            return "keep-alive" in conn
        return "close" not in conn

    async def _request_body(self, req: _Head, reader: asyncio.StreamReader,
                            uw: asyncio.StreamWriter) -> None:
        if "chunked" in req.tokens("transfer-encoding"):
            await _copy_chunked(reader, uw)
            return
        n = _content_length(req)
        if n:
            await _copy_exact(reader, uw, n)
        else:
            await uw.drain()

    async def _response(self, ur: asyncio.StreamReader, writer: asyncio.StreamWriter,
                        method: str) -> bool:
        first = True
        while True:
            try:
                resp = await _read_head(ur)
            except (_BadRequest, ConnectionError, asyncio.IncompleteReadError) as e:
                if first:
                    raise _NoResponse from e
                raise ConnectionError("upstream sent a malformed head") from e
            if resp is None:
                if first:
                    raise _NoResponse
                raise ConnectionError("upstream closed after an interim response")
            first = False
            writer.write(resp.raw)
            await writer.drain()
            try:
                status = int(resp.start.split(" ", 2)[1])
            except (IndexError, ValueError) as e:
                raise ConnectionError("malformed status line") from e
            if 100 <= status < 200 and status != 101:
                continue  # interim (100 Continue): the final response follows
            break
        if method.upper() == "HEAD" or status in (204, 304) or 100 <= status < 200:
            return "close" not in resp.tokens("connection")
        delimited = await _copy_body(resp, ur, writer)
        if not delimited:
            # Close-delimited: relay to EOF, then the client connection ends too.
            while chunk := await ur.read(_COPY):
                writer.write(chunk)
                await writer.drain()
            return False
        return "close" not in resp.tokens("connection")


async def _serve(args: argparse.Namespace) -> int:
    front = SplitFront(
        Upstream.parse(args.go), Upstream.parse(args.python),
        Path(args.route_log) if args.route_log else None,
    )
    port = await front.start(args.port)
    if args.port_file:
        Path(args.port_file).write_text(f"{port}\n", encoding="utf-8")
    print(f"[split-front] listening on 127.0.0.1:{port} (go={args.go} python={args.python})",
          file=sys.stderr, flush=True)
    stop = asyncio.Event()
    loop = asyncio.get_running_loop()
    for sig in (signal.SIGTERM, signal.SIGINT):
        loop.add_signal_handler(sig, stop.set)
    await stop.wait()
    await front.close()
    return 0


def main(argv: list[str] | None = None) -> int:
    ap = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    ap.add_argument("--go", required=True, help="Go API base URL, http://127.0.0.1:PORT")
    ap.add_argument("--python", required=True, help="Python API base URL, http://127.0.0.1:PORT")
    ap.add_argument("--port", type=int, required=True, help="port to listen on (127.0.0.1); 0 = any free one")
    ap.add_argument("--port-file", help="write the bound port here")
    ap.add_argument("--route-log", help="append '<side> <METHOD> <path>' per request")
    args = ap.parse_args(argv)
    return asyncio.run(_serve(args))


if __name__ == "__main__":
    sys.exit(main())
