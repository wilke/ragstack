"""Regenerate python_requests.json from the Python implementation (P14).

    cd <checkout>
    PYTHONPATH=python python go/internal/tenantapi/text/testdata/gen_python_requests.py

Runs the REAL ``ragstack.stores.elasticsearch.ElasticsearchTextIndex`` (and so
the real elasticsearch-py client and its serializer) against a throwaway
recording HTTP server bound to 127.0.0.1 on an ephemeral port, started and
stopped by this script. No other server is contacted. Every request the client
sends is captured: method, path, raw query string, the content-type and accept
headers, whether an Authorization header was sent (its scheme and the fake key
below), and the exact body bytes. The Go tests replay each call and must send
the same bytes.

Sections:

* search: ``search(query, top_k, scope_filters(f, tenant, extra))`` for every
  accepted row of the filters golden ``validate`` section, each with and
  without ``_exclude_boilerplate``, the golden ``scope`` rows, the public
  tenant, query texts that exercise JSON escaping, several top_k values, and a
  table of glossary boosts;
* count: ``count_tenants``;
* list: ``list_documents`` first page, page sizes, and with cursors;
* glossary: ``get_symbol_glossaries`` with and without its own timeout;
* index: index names that exercise path quoting (a routed index is the same
  request on another base URL; the routing itself is tested in Go);
* cursor: ``encode_cursor`` / ``decode_cursor`` outcomes for a table of
  inputs, so both languages accept and refuse the same tokens.
"""
from __future__ import annotations

import asyncio
import json
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

from ragstack.api.routers.query import _exclude_boilerplate
from ragstack.documents import decode_cursor, encode_cursor
from ragstack.stores.elasticsearch import ElasticsearchTextIndex
from ragstack.stores.filters import validate_filter_values
from ragstack.tenancy import scope_filters

HERE = Path(__file__).parent
FILTERS_GOLDEN = HERE.parent.parent / "filters" / "testdata" / "python_golden.json"

API_KEY = "fake-test-key"  # not a credential: the recorder accepts anything
TENANT = "acme"
EXTRA = ["owner-t"]
INDEX = "ragstack"

CAPTURED: list[dict] = []
LOCK = threading.Lock()

SEARCH_RESPONSE = {
    "took": 1, "timed_out": False,
    "hits": {"total": {"value": 0, "relation": "eq"}, "max_score": None, "hits": []},
}
LIST_RESPONSE = {
    "took": 1, "timed_out": False,
    "hits": {"hits": []},
    "aggregations": {"docs": {"buckets": []}},
}


class Recorder(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def _handle(self) -> None:
        n = int(self.headers.get("content-length") or 0)
        body = self.rfile.read(n) if n else b""
        path, _, query = self.path.partition("?")
        auth = self.headers.get("authorization")
        rec = {
            "method": self.command,
            "path": path,
            "query": query,
            "content_type": self.headers.get("content-type"),
            "accept": self.headers.get("accept"),
            "authorization": auth,
            "body": body.decode("utf-8", "surrogateescape"),
        }
        with LOCK:
            CAPTURED.append(rec)
        if path.endswith("/_count"):
            out = {"count": 0, "_shards": {"total": 1}}
        elif b'"aggs"' in body:
            out = LIST_RESPONSE
        else:
            out = SEARCH_RESPONSE
        data = json.dumps(out).encode()
        self.send_response(200)
        self.send_header("content-type", "application/vnd.elasticsearch+json;compatible-with=8")
        self.send_header("x-elastic-product", "Elasticsearch")
        self.send_header("content-length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)

    do_GET = do_POST = do_PUT = do_HEAD = _handle

    def log_message(self, *a):  # noqa: D401 — quiet
        pass


def take() -> dict:
    with LOCK:
        assert len(CAPTURED) == 1, f"expected one request, got {len(CAPTURED)}"
        rec = CAPTURED.pop()
    return rec


QUERIES = [
    "breathing rate",
    'say "hi" \\ back',
    "tab\tnl\ncr\r bs\b ff\f nul\u0000 us\u001f del\u007f",
    "<html> & 'x' </html>",
    "line para  nbsp  bom﻿",
    "café 中文 \U0001F600",
    "",
]
TOP_KS = [5, 1, 50, 100]
BOOSTS = [0, -1, 1, 2.0, 1.5, 0.25, 0.1, 1e-5, 0.0001, 100, 123456, 1234567, 1e21,
          float("nan")]


async def main() -> None:
    server = ThreadingHTTPServer(("127.0.0.1", 0), Recorder)
    threading.Thread(target=server.serve_forever, daemon=True).start()
    url = f"http://127.0.0.1:{server.server_address[1]}"
    golden = json.loads(FILTERS_GOLDEN.read_text(encoding="utf-8"))

    def store(index=INDEX, boost=0.0, timeout=30.0, api_key=API_KEY):
        return ElasticsearchTextIndex(url, index, api_key, timeout=timeout,
                                      symbol_glossary_boost=boost)

    out: dict[str, list] = {"search": [], "count": [], "list": [], "glossary": [],
                            "index": [], "cursor": []}
    default = store()

    async def search(name, raw, exclude=False, tenant=TENANT, extra=EXTRA,
                     query="breathing rate", top_k=10, boost=None, es=None):
        f = json.loads(raw)
        validate_filter_values(f)
        if exclude:
            f = _exclude_boilerplate(f)
        s = scope_filters(f, tenant, extra)
        await (es or default).search(query, top_k=top_k, filters=s)
        out["search"].append({
            "name": name, "filters": raw, "exclude_boilerplate": exclude,
            "tenant": tenant, "extra": extra, "query": query, "top_k": top_k,
            "boost": boost, "request": take(),
        })

    rows = [r["in"] for r in golden["validate"] if r["ok"]]
    for i, raw in enumerate(rows):
        await search(f"validate/{i}", raw)
        await search(f"validate/{i}/exclude", raw, exclude=True)
    for i, r in enumerate(golden["scope"]):
        await search(f"scope/{i}", r["in"], exclude=r["exclude_boilerplate"])
    await search("public-tenant", '{"doc_type": "article"}', tenant="public", extra=[])
    await search("public-tenant-extra", "{}", tenant="public", extra=["public", "b", "b"])
    await search("no-extra", "{}", extra=[])
    for i, q in enumerate(QUERIES):
        await search(f"query/{i}", '{"year": 2025}', query=q)
    for k in TOP_KS:
        await search(f"top_k/{k}", "{}", top_k=k)
    for b in BOOSTS:
        es = store(boost=b)
        label = "nan" if b != b else repr(b)
        await search(f"boost/{label}", '{"doc_type": ["a", "b"]}', boost=label, es=es,
                     exclude=True)
        await search(f"boost/{label}/query", "{}", boost=label, es=es,
                     query='"quoted" <b>')
        await es.close()

    # counts
    for name, tenants in [("own+public", ["acme", "public"]),
                          ("three", ["acme", "public", "owner-t"]),
                          ("public", ["public"])]:
        await default.count_tenants(tenants)
        out["count"].append({"name": name, "tenants": tenants, "request": take()})

    # listings
    for name, tenants, limit, cursor in [
        ("first", ["acme", "public"], 100, None),
        ("limit1", ["acme", "public"], 1, None),
        ("limit1000", ["acme", "public", "owner-t"], 1000, None),
        ("cursor", ["acme", "public"], 100, encode_cursor("doc-0042")),
        ("cursor-unicode", ["acme", "public"], 25, encode_cursor("café/中 \U0001F600")),
        ("cursor-empty-id", ["acme", "public"], 25, encode_cursor("")),
        ("cursor-empty-token", ["acme", "public"], 25, ""),
        ("cursor-std-alphabet", ["acme", "public"], 25, "Pz8/Pz4+"),
        ("public", ["public"], 10, None),
    ]:
        await default.list_documents(tenants, limit=limit, cursor=cursor)
        out["list"].append({"name": name, "tenants": tenants, "limit": limit,
                            "cursor": cursor, "request": take()})

    # glossary hydration
    for name, ids, tenants, timeout in [
        ("one", ["c1"], ["acme", "public"], None),
        ("dupes", ["c1", "c2", "c1"], ["acme", "public", "acme"], None),
        ("timeout", ["c1", "cé"], ["acme"], 2.0),
    ]:
        await default.get_symbol_glossaries(ids, tenants, timeout=timeout)
        out["glossary"].append({"name": name, "ids": ids, "tenants": tenants,
                                "timeout": timeout, "request": take()})

    # index names / path quoting / no api key
    for name, index, key in [
        ("routed", "ragstack_sfr_semantic_full", API_KEY),
        ("quoted", "a b+c/d%e,f*gé", API_KEY),
        ("no-key", "ragstack", None),
    ]:
        es = store(index=index, api_key=key)
        await es.search("x", top_k=3, filters=scope_filters({}, TENANT))
        rec = take()
        await es.count_tenants(["acme"])
        rec2 = take()
        await es.list_documents(["acme"], limit=2)
        rec3 = take()
        out["index"].append({"name": name, "index": index, "api_key": key is not None,
                             "requests": [rec, rec2, rec3]})
        await es.close()
    for es_ in (default,):
        await es_.close()

    # cursor codec
    for token in ["ZG9jLTAwNDI=", "ZG9jLTAwNDI", "ZG9j", "", "Pz8/Pz4+", "Pz8_Pz4-",
                  "ZG9j\nLTAw", "ZG9jLTAwNDI==", "ZG9jLTAwNDI===", "Z", "ZG", "ZG9",
                  "ZG9j====", "!!!!", "ZG9j!", "Zm9v YmFy", "_w==", "_-8=", "gA==",
                  "7aCA", "w6k=", "ZG9jLTAwNDI=ZG9j", "ZG==", "ZH==", "Zm8=Zm8=",
                  "Yé", "=ZG9j", "ZG9j="]:
        try:
            out["cursor"].append({"token": token, "ok": True, "doc_id": decode_cursor(token)})
        except ValueError:
            out["cursor"].append({"token": token, "ok": False})
    for doc_id in ["doc-0042", "", "café", "??>>", "\U0001F600", "a" * 100]:
        out["cursor"].append({"encode": doc_id, "token": encode_cursor(doc_id)})

    server.shutdown()
    (HERE / "python_requests.json").write_text(
        json.dumps(out, ensure_ascii=False, indent=1) + "\n", encoding="utf-8")


if __name__ == "__main__":
    asyncio.run(main())
