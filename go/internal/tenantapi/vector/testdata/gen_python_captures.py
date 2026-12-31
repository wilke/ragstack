"""Regenerate python_captures.json from the Python Qdrant store (P13).

    cd <checkout>
    PYTHONPATH=python python go/internal/tenantapi/vector/testdata/gen_python_captures.py

Runs the REAL ragstack.stores.qdrant.QdrantVectorStore (and so the real
qdrant-client REST path) against two throwaway recording HTTP servers bound to
127.0.0.1 on port 0, started and stopped by this script. Nothing else is
contacted. Each server answers with canned, empty-but-valid replies and
records method, path, query string, the api-key header and the raw body bytes
of every request the client sends. The Go tests replay each row and must
produce the same method, path, query and body bytes.

Rows:

* search: QdrantVectorStore.search over the filters package's golden SCOPE
  rows (same tenant "acme", extra ["owner-t"], _exclude_boilerplate then
  scope_filters, exactly as the query router builds them), extra filter
  shapes (int lists, empty lists, bools, non-ASCII and escape-heavy strings,
  a big integer), each QDRANT_SEARCH_HNSW_EF value, several top_k values, and
  a vector of awkward floats (exponent boundaries, subnormals, -0.0);
* retrieve: get_chunks (ids x readable tenants -> point ids);
* count: count_tenants, including the exact -> estimate fallback (the server
  answers the exact count of one collection the way Qdrant 1.18 does when the
  count's ?timeout= expires: HTTP 500, "... Timeout error: Operation 'count'
  timed out after 1s");
* routed: a collection served by the second server (QDRANT_COLLECTION_ROUTES
  semantics: same request, other base URL);
* healthcheck: GET /collections.
* point_ids: _point_id over a table of (chunk_id, tenant) pairs.
"""
from __future__ import annotations

import asyncio
import json
import threading
import warnings
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from urllib.parse import urlsplit

from ragstack.api.routers.query import _exclude_boilerplate
from ragstack.stores.qdrant import QdrantVectorStore, _point_id
from ragstack.tenancy import scope_filters

HERE = Path(__file__).parent
TENANT = "acme"
EXTRA = ["owner-t"]
API_KEY = "test-api-key-not-a-secret"
FAIL_EXACT_COUNT = "count_fallback"
#: Qdrant 1.18.0's answer (HTTP 500) to an exact count past its ?timeout=.
QDRANT_COUNT_TIMEOUT = {
    "status": {"error": "Service internal error: 1 of 1 read operations failed:\n"
                        "  Timeout error: Operation 'count' timed out after 1s"},
    "time": 1.079449299,
}

# The filters package's golden SCOPE rows (filters/testdata/gen_python_golden.py),
# verbatim, plus vector-specific shapes.
SCOPE = [
    ('{}', False),
    ('{}', True),
    ('{"a": 1, "b": "x"}', False),
    ('{"a": 1, "b": "x"}', True),
    ('{"tenant_id": "victim", "a": 1}', False),
    ('{"a": 1, "tenant_id": ["victim", "public"], "b": []}', True),
    ('{"is_boilerplate": true, "a": 1}', True),
    ('{"a": 1, "is_boilerplate": false, "tenant_id": "x", "b": 2}', True),
    ('{"tenant_id": "x", "is_boilerplate": true}', True),
    ('{"is_boilerplate": false}', False),
    # vector-specific
    ('{"year": [2024, 2025], "doc_type": ["article", "review"]}', False),
    ('{"year": [], "doc_type": []}', False),
    ('{"is_oa": true, "flag": false, "n": -0, "m": 0}', False),
    ('{"title": "caf\\u00e9 \\u2028 \\u0001 <a&b> \\"q\\" \\\\ / \\ud83d\\ude00"}', False),
    ('{"k\\u00e9y": "v", "tab\\tkey": ["x\\ny"]}', True),
    ('{"big": 9223372036854775807, "neg": -9223372036854775808}', False),
    ('{"collection": "lib-1", "doc_id": "d1"}', True),
]

VECTORS = {
    "simple": [0.1, -0.2, 0.3, 1.0, 0.0, -1.0],
    "awkward": [
        1e-05, 9.99e-06, -1e-05, 1e-07, 1.5e-07, 1e15, 9999999999999998.0, 1e16,
        1.5e16, -2.5e20, 5e-324, 2.2250738585072014e-308, 1.7976931348623157e308,
        0.30000000000000004, 123456.789, -0.0, 0.1000000014901161193847656,
        3.4028234663852886e38, 1.401298464324817e-45, 100.0, 12345678901234567.0,
        0.0001, 0.001, 1e21, 1e22, 1.0000000000000002,
    ],
}

HNSW = [None, 1, 128, 4096]
TOPK = [1, 5, 50, 300]

POINT_IDS = [
    ("c1", "acme"), ("c1", "public"), ("c1", "default"), ("", "acme"), ("c1", ""),
    ("doc-1:0", "acme"), ("doc-1:0:tok512", "owner-t"), ("a:b:c", "x:y"),
    ("café", "acme"), ("chunk ", "public"), ("😀", "t"), ("sha1:" + "0" * 40, "public"),
    ("x" * 300, "acme"), (" leading", "acme"), ("trailing ", "acme"), ("tab\tchunk", "acme"),
    ("newline\nchunk", "acme"), ("quote\"chunk", "acme"), ("backslash\\chunk", "acme"),
    ("10.1016/j.cell.2020.01.001#p3", "asm"), ("1", "1"), ("ÄÖÜß", "münchen"),
]


class Recorder:
    def __init__(self, name: str):
        self.name = name
        self.log: list[dict] = []
        rec = self

        class H(BaseHTTPRequestHandler):
            def log_message(self, *a):  # silence
                pass

            def _answer(self, status: int, obj: dict) -> None:
                data = json.dumps(obj).encode()
                self.send_response(status)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(data)))
                self.end_headers()
                self.wfile.write(data)

            def _handle(self):
                n = int(self.headers.get("Content-Length") or 0)
                body = self.rfile.read(n) if n else b""
                u = urlsplit(self.path)
                if u.path == "/":
                    return self._answer(200, {"title": "qdrant - vector search engine",
                                              "version": "1.13.0"})
                rec.log.append({
                    "server": rec.name,
                    "method": self.command,
                    "path": u.path,
                    "query": u.query,
                    "api_key": self.headers.get("api-key"),
                    "content_type": self.headers.get("Content-Type"),
                    "body": body.decode("utf-8"),
                })
                ok = {"status": "ok", "time": 0.0}
                if u.path.endswith("/points/query"):
                    return self._answer(200, {**ok, "result": {"points": []}})
                if u.path.endswith("/points/count"):
                    if FAIL_EXACT_COUNT in u.path and json.loads(body).get("exact") is True:
                        return self._answer(500, QDRANT_COUNT_TIMEOUT)
                    return self._answer(200, {**ok, "result": {"count": 7}})
                if u.path.endswith("/points"):
                    return self._answer(200, {**ok, "result": []})
                if u.path == "/collections":
                    return self._answer(200, {**ok, "result": {"collections": []}})
                return self._answer(404, {"status": {"error": "not found"}, "time": 0.0})

            do_GET = do_POST = do_PUT = _handle

        self.srv = ThreadingHTTPServer(("127.0.0.1", 0), H)
        self.url = f"http://127.0.0.1:{self.srv.server_address[1]}"
        self.t = threading.Thread(target=self.srv.serve_forever, daemon=True)
        self.t.start()

    def take(self) -> list[dict]:
        out, self.log = self.log, []
        return out

    def close(self):
        self.srv.shutdown()
        self.srv.server_close()


def scoped(raw: str, exclude: bool) -> dict:
    f = json.loads(raw)
    if exclude:
        f = _exclude_boilerplate(f)
    return scope_filters(f, TENANT, EXTRA)


def store(url: str, collection: str, hnsw=None) -> QdrantVectorStore:
    return QdrantVectorStore(url=url, collection=collection, vector_size=6,
                             api_key=API_KEY, timeout=30, search_hnsw_ef=hnsw)


def one(rec: Recorder) -> dict:
    got = rec.take()
    assert len(got) == 1, got
    return got[0]


async def run(a: Recorder, b: Recorder) -> dict:
    out: dict = {"tenant": TENANT, "extra": EXTRA, "api_key": API_KEY,
                 "search": [], "retrieve": [], "count": [], "routed": [],
                 "healthcheck": [], "point_ids": []}

    for raw, exclude in SCOPE:
        s = store(a.url, "coll_a")
        await s.search(VECTORS["simple"], top_k=5, filters=scoped(raw, exclude))
        out["search"].append({"filters": raw, "exclude_boilerplate": exclude,
                              "vector": "simple", "top_k": 5, "hnsw_ef": None,
                              "collection": "coll_a", "request": one(a)})
    for h in HNSW:
        for k in TOPK:
            s = store(a.url, "coll_a", hnsw=h)
            await s.search(VECTORS["simple"], top_k=k, filters=scoped("{}", True))
            out["search"].append({"filters": "{}", "exclude_boilerplate": True,
                                  "vector": "simple", "top_k": k, "hnsw_ef": h,
                                  "collection": "coll_a", "request": one(a)})
    s = store(a.url, "coll_a", hnsw=64)
    await s.search(VECTORS["awkward"], top_k=10, filters=scoped('{"a": 1}', False))
    out["search"].append({"filters": '{"a": 1}', "exclude_boilerplate": False,
                          "vector": "awkward", "top_k": 10, "hnsw_ef": 64,
                          "collection": "coll_a", "request": one(a)})
    # A physical name that needs path escaping is not a real case (names are
    # slugs), but the dot and dash are.
    s = store(a.url, "ragstack_bge.v1-768")
    await s.search(VECTORS["simple"], top_k=3, filters=scoped("{}", False))
    out["search"].append({"filters": "{}", "exclude_boilerplate": False,
                          "vector": "simple", "top_k": 3, "hnsw_ef": None,
                          "collection": "ragstack_bge.v1-768", "request": one(a)})

    for ids, raw in [(["c1"], "{}"), (["c1", "c2", "c1"], '{"collection": "lib"}'),
                     (["doc-1:0", "café"], '{"is_oa": true}')]:
        s = store(a.url, "coll_a")
        await s.get_chunks(ids, scoped(raw, False))
        out["retrieve"].append({"ids": ids, "filters": raw, "collection": "coll_a",
                                "request": one(a)})

    for tenants, coll in [([TENANT, "public", "owner-t"], "coll_a"), (["public"], "coll_a"),
                          ([TENANT, "public"], FAIL_EXACT_COUNT)]:
        s = store(a.url, coll)
        n = await s.count_tenants(tenants)
        out["count"].append({"tenants": tenants, "collection": coll, "result": n,
                             "requests": a.take()})

    # Routed: the store for a routed collection is built on the route's URL
    # (store_routing.qdrant_url_for), with the same API key (deps._vector_store_for).
    s = store(b.url, "routed_coll", hnsw=128)
    await s.search(VECTORS["simple"], top_k=5, filters=scoped('{"a": 1}', True))
    await s.get_chunks(["c1"], scoped("{}", False))
    await s.count_tenants([TENANT, "public"])
    assert not a.take()
    out["routed"].append({"collection": "routed_coll", "hnsw_ef": 128, "requests": b.take()})

    s = store(a.url, "coll_a")
    await s.healthcheck()
    out["healthcheck"].append(one(a))

    for cid, t in POINT_IDS:
        out["point_ids"].append({"chunk_id": cid, "tenant": t, "id": _point_id(cid, t)})
    return out


def main() -> None:
    warnings.simplefilter("ignore")  # api key over http
    a, b = Recorder("default"), Recorder("routed")
    try:
        out = asyncio.run(run(a, b))
    finally:
        a.close()
        b.close()
    # Ports are random: strip nothing (the recorded path never carries the host).
    path = HERE / "python_captures.json"
    path.write_text(json.dumps(out, indent=1, ensure_ascii=False) + "\n")
    print(f"wrote {path}: {len(out['search'])} search, {len(out['retrieve'])} retrieve, "
          f"{len(out['count'])} count, {len(out['routed'])} routed, "
          f"{len(out['point_ids'])} point ids")


if __name__ == "__main__":
    main()
