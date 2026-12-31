"""Generate the read routes' golden answers from the PYTHON API.

The Go test ``TestReadGolden`` (go/internal/tenantapi/app) serves the same
state through the Go handlers and compares every status, the selected
headers and the JSON body with what the Python routes answered here.

State (all under OUT_DIR, nothing else is read or written):

``registry.db``   ``SqliteCollectionStore`` — the collections below
``acl.db``        ``SqliteGroupStore`` — owner rows and grants
``golden.json``   the corpus, every store ranking and the cases

    golden_shared   the settings-derived shared surface (no registry row);
                    read-granted to the public group; chunks of three tenants
    pub             owner alice; read-granted to the public group
    team            owner alice; read-granted to bob
    solo            owner bob; no grant
    dorm, rest,     owner alice; lifecycle state dormant / restoring / lost
    gone

Principals are four API keys: an admin, alice, bob and carol (no grant).

The Python app runs in-process over ``httpx.ASGITransport`` with in-memory
vector and text stores and a deterministic embedder: nothing is sent
anywhere. ``rankings`` records, per collection and query, the UNFILTERED
order and scores each store leg returns; the Go test's stores replay them
under the scope and filters the Go handler hands them.

Usage (from the repository root, in a clean environment)::

    env -i PATH=/usr/bin:/bin HOME="$(mktemp -d)" PYTHONPATH=python \
        /rag/envs/ragstack/bin/python \
        go/internal/tenantapi/app/testdata/gen_read_golden.py \
        go/internal/tenantapi/app/testdata/read
"""
from __future__ import annotations

import asyncio
import hashlib
import json
import os
import sqlite3
import sys
from typing import Any

import httpx
from httpx import ASGITransport, AsyncClient

from ragstack import acl_store
from ragstack.api import lifecycle
from ragstack.api.collections import CollectionEntry, CollectionRegistry
from ragstack.api.deps import build_rate_limiters
from ragstack.api.main import app
from ragstack.api.model_registry import ModelRegistry
from ragstack.api.security import reset_disabled_cache, reset_role_cache
from ragstack.collection_store import CollectionSpec, SqliteCollectionStore
from ragstack.config import settings
from ragstack.group_store import SqliteGroupStore
from ragstack.identity import factory as identity_factory
from ragstack.models import Chunk
from ragstack.quota import TenantQuota
from ragstack.retrieval.retriever import HybridRetriever
from ragstack.rewriting.rewriters import PassthroughRewriter
from ragstack.stores import InMemoryGraphStore, InMemoryTextIndex, InMemoryVectorStore

DERIVED = "golden_shared"
DIM = 4
KEYS = {"admin": "gk-admin", "alice": "gk-alice", "bob": "gk-bob", "carol": "gk-carol"}
TENANTS = {"gk-admin": "root", "gk-alice": "alice", "gk-bob": "bob", "gk-carol": "carol"}
ROLES = {"gk-admin": "admin"}

QUERIES = [
    "What is RAG?",
    "spike protein receptor",
    "mitochondria ATP",
    "dengue serotypes",
    "genome editing",
    "nothing matches this zzzz",
]

SENTENCES = [
    "RAG is retrieval augmented generation: what is retrieved grounds the answer.",
    "The spike protein binds the ACE2 receptor on the host cell.",
    "Mitochondria produce most of the ATP of the cell.",
    "Dengue virus has four serotypes that circulate together.",
    "CRISPR enables targeted genome editing in many organisms.",
    "What is known: results were consistent across all three cohorts.",
    "The receptor protein is expressed in the airway epithelium.",
    "References. 1. Smith et al. 2. Jones et al. 3. Brown et al.",
]


def vec(text: str) -> list[float]:
    h = hashlib.sha256(text.encode()).digest()
    return [(b - 127.5) / 127.5 for b in h[:DIM]]


class Embedder:
    async def embed(self, texts: list[str]) -> list[list[float]]:
        return [vec(t) for t in texts]


def corpus(cid: str, tenants: list[str]) -> list[Chunk]:
    """Two documents per tenant, four chunks each, linked prev/next."""
    out: list[Chunk] = []
    for ti, tenant in enumerate(tenants):
        for d in range(2):
            doc = f"{cid}-{tenant}-doc{d}"
            ids = [f"{cid}-{tenant}-d{d}-c{i}" for i in range(4)]
            for i, chunk_id in enumerate(ids):
                content = f"{SENTENCES[(ti * 3 + d * 4 + i) % len(SENTENCES)]} [{cid}/{tenant}/{d}/{i}]"
                meta: dict[str, Any] = {
                    "tenant_id": tenant, "source": f"/corpus/{doc}.txt", "chunk_index": i,
                    "year": 2020 + d, "tags": ["bio", f"t{i % 2}"], "peer_reviewed": i % 2 == 0,
                }
                if i > 0:
                    meta["prev_chunk_id"] = ids[i - 1]
                if i < 3:
                    meta["next_chunk_id"] = ids[i + 1]
                if "References." in content:
                    meta["is_boilerplate"] = True
                out.append(Chunk(
                    id=chunk_id, doc_id=doc, content=content, embedding=vec(content), metadata=meta,
                    start_char=i * 100, end_char=i * 100 + len(content),
                    symbol_glossary=("ATP — adenosine triphosphate" if "ATP" in content else ""),
                ))
    return out


COLLECTIONS: dict[str, list[str]] = {
    DERIVED: ["alice", "bob", "public"],
    "pub": ["alice", "bob"],
    "team": ["alice", "bob", "carol"],
    "solo": ["bob", "alice"],
    "dorm": ["alice"],
    "rest": ["alice"],
    "gone": ["alice"],
}
OWNERS = {"pub": "alice", "team": "alice", "solo": "bob", "dorm": "alice", "rest": "alice", "gone": "alice"}


def checkpoint(path: str) -> None:
    conn = sqlite3.connect(path)
    conn.execute("PRAGMA wal_checkpoint(TRUNCATE)")
    conn.close()
    for suffix in ("-wal", "-shm"):
        if os.path.exists(path + suffix):
            os.unlink(path + suffix)


def cases() -> list[dict[str, Any]]:
    out: list[dict[str, Any]] = []

    def post(name: str, who: str | None, body: Any, raw: str | None = None, **kw: Any) -> None:
        out.append({"name": name, "method": "POST", "path": "/v1/retrieve", "who": who,
                    "body": raw if raw is not None else json.dumps(body), **kw})

    def get(name: str, who: str | None, query: str) -> None:
        out.append({"name": name, "method": "GET", "path": "/v1/chunks" + query, "who": who, "body": None})

    people = ["admin", "alice", "bob", "carol"]
    targets = [None, "default", DERIVED, "pub", "team", "solo", "dorm", "rest", "gone", "nope", ""]
    # every principal x every target x mode
    for who in people:
        for t in targets:
            for mode in ("hybrid", "vector", "bm25"):
                body: dict[str, Any] = {"query": QUERIES[1], "top_k": 4, "retrieval_mode": mode}
                if t is not None:
                    body["collection"] = t
                post(f"single/{who}/{t}/{mode}", who, body)
    # queries, top_k, context window
    for who in ("alice", "bob"):
        for qi, query in enumerate(QUERIES):
            for top_k in (1, 3, 10):
                for cw in (0, 1, 3):
                    post(f"shape/{who}/q{qi}/k{top_k}/cw{cw}", who,
                         {"query": query, "top_k": top_k, "context_window": cw, "collection": "team"})
            post(f"shared/{who}/q{qi}", who, {"query": query, "context_window": 2})
            post(f"glossary/{who}/q{qi}", who,
                 {"query": query, "collection": "pub", "include_symbol_glossary": True, "top_k": 8})
            post(f"noboiler/{who}/q{qi}", who,
                 {"query": query, "collection": "pub", "exclude_boilerplate": True, "top_k": 16,
                  "context_window": 1})
    # multi-collection
    multis = [["pub"], ["pub", "team"], ["team", "pub"], ["pub", "solo"], ["solo", "team", "pub"],
              ["pub", "nope"], ["nope", "pub"], ["pub", "dorm"], ["dorm", "pub"], ["gone", "rest"],
              ["default", DERIVED], [DERIVED, "pub"], ["default", "pub", "team"], ["solo", "dorm"],
              ["dorm", "solo"], ["pub", "pub"], [], ["a", "b", "c", "d", "e", "f"],
              ["pub", "team", "solo", DERIVED, "default"], ["pub", ""]]
    for who in people:
        for ids in multis:
            for mode in ("hybrid", "bm25"):
                post(f"multi/{who}/{'+'.join(ids)}/{mode}", who,
                     {"query": QUERIES[0], "top_k": 6, "collections": ids, "retrieval_mode": mode,
                      "context_window": 1})
    post("multi/both-forms", "alice", {"query": "x", "collection": "pub", "collections": ["team"]})
    post("multi/null", "alice", {"query": QUERIES[0], "collections": None})
    # filters
    good = [{"year": 2020}, {"year": [2020, 2021]}, {"tags": "t1"}, {"tags": ["t0", "nope"]},
            {"peer_reviewed": True}, {"source": "/corpus/pub-alice-doc0.txt"}, {"year": []},
            {"doc_id": "pub-bob-doc1"}, {"tenant_id": "bob"}, {"tenant_id": "alice"},
            {"year": 2021, "tags": "t0"}, {"missing_field": "x"}, {"chunk_index": [0, 3]},
            {"year": True}, {}]
    bad = [{"year": {"gte": 2020}}, {"year": 2020.5}, {"year": None}, {"tags": [["a"]]},
           {"tags": [True, "a"]}, {"tags": ["a", 1]}, {"tenant_id": ["alice", "bob"]},
           {"year": 1.0}, {"a": {"b": 1}, "c": None}, {"": "x"}]
    for who in ("alice", "bob", "carol"):
        for i, f in enumerate(good + bad):
            post(f"filters/{who}/{i}", who,
                 {"query": QUERIES[1], "collection": "pub", "top_k": 16, "filters": f,
                  "context_window": 1})
            post(f"filters-multi/{who}/{i}", who,
                 {"query": QUERIES[1], "collections": ["pub", DERIVED], "top_k": 16, "filters": f})
    # a refused filter is answered before the collection is looked at
    post("filters/bad-then-unknown", "alice", {"query": "x", "collection": "nope", "filters": {"y": None}})
    post("filters/bad-then-dormant", "alice", {"query": "x", "collection": "dorm", "filters": {"y": 1.5}})
    post("filters/not-an-object", "alice", {"query": "x", "filters": [1]})
    post("filters/null", "alice", {"query": QUERIES[1], "filters": None})
    # request validation
    invalid: list[tuple[str, Any]] = [
        ("no-query", {}), ("query-null", {"query": None}), ("query-int", {"query": 3}),
        ("query-empty", {"query": ""}), ("top_k-0", {"query": "x", "top_k": 0}),
        ("top_k-neg", {"query": "x", "top_k": -1}), ("top_k-101", {"query": "x", "top_k": 101}),
        ("top_k-100", {"query": QUERIES[1], "top_k": 100}), ("top_k-str", {"query": "x", "top_k": "5"}),
        ("top_k-strx", {"query": "x", "top_k": "five"}), ("top_k-float", {"query": "x", "top_k": 2.5}),
        ("top_k-float-int", {"query": QUERIES[1], "top_k": 2.0}), ("top_k-bool", {"query": "x", "top_k": True}),
        ("top_k-null", {"query": "x", "top_k": None}),
        ("cw-4", {"query": "x", "context_window": 4}), ("cw-neg", {"query": "x", "context_window": -1}),
        ("cw-str", {"query": "x", "context_window": "1"}),
        ("mode-bad", {"query": "x", "retrieval_mode": "nonsense"}),
        ("mode-null", {"query": "x", "retrieval_mode": None}),
        ("mode-case", {"query": "x", "retrieval_mode": "BM25"}),
        ("collection-int", {"query": "x", "collection": 5}),
        ("collection-null", {"query": QUERIES[1], "collection": None}),
        ("collections-str", {"query": "x", "collections": "pub"}),
        ("collections-ints", {"query": "x", "collections": [1, 2]}),
        ("rerank-str", {"query": "x", "rerank": "yes"}), ("rerank-int", {"query": QUERIES[1], "rerank": 1}),
        ("rerank-true", {"query": QUERIES[1], "rerank": True}),
        ("rerank-false", {"query": QUERIES[1], "rerank": False}),
        ("rerank-required", {"query": QUERIES[1], "rerank_required": True}),
        ("rerank-required-off", {"query": QUERIES[1], "rerank_required": True, "rerank": False}),
        ("rerank-candidates-0", {"query": "x", "rerank_candidates": 0}),
        ("rerank-candidates-5", {"query": QUERIES[1], "rerank_candidates": 5}),
        ("rerank-candidates-big", {"query": "x", "rerank_candidates": 100000}),
        ("reranker-unknown", {"query": "x", "reranker": "no-such-model"}),
        ("reranker-empty", {"query": QUERIES[1], "reranker": ""}),
        ("reranker-int", {"query": "x", "reranker": 5}),
        ("use_graph", {"query": QUERIES[1], "use_graph": True}),
        ("use_graph-str", {"query": "x", "use_graph": "maybe"}),
        ("strategies-unknown", {"query": QUERIES[1], "rewrite_strategies": ["nonexistent"]}),
        ("strategies-hyde", {"query": QUERIES[1], "rewrite_strategies": ["hyde", "passthrough"]}),
        ("strategies-empty", {"query": QUERIES[1], "rewrite_strategies": []}),
        ("strategies-str", {"query": "x", "rewrite_strategies": "hyde"}),
        ("unknown-field", {"query": QUERIES[1], "no_such_field": 1}),
        ("several", {"top_k": 0, "context_window": 9, "retrieval_mode": "x"}),
        ("body-array", [1, 2]), ("body-string", "x"), ("body-null", None), ("body-number", 5),
        ("glossary-str", {"query": "x", "include_symbol_glossary": "x"}),
        ("boiler-null", {"query": "x", "exclude_boilerplate": None}),
        ("unicode", {"query": "protéine ß   spike 🧬", "collection": "pub"}),
        ("long-query", {"query": ("spike " * 400).strip(), "collection": "pub"}),
        ("validation-then-unknown", {"query": "x", "top_k": 0, "collection": "nope"}),
    ]
    for name, body in invalid:
        post(f"validate/{name}", "alice", body)
    for name, raw in [("empty", ""), ("garbage", "{not json"), ("trailing", '{"query": "x"} x'),
                      ("dup-key", '{"query": "a", "query": "spike protein receptor", "collection": "pub"}'),
                      ("nan", '{"query": "x", "top_k": NaN}'), ("bom", '﻿{"query": "x"}'),
                      ("big-int", '{"query": "x", "top_k": 100000000000000000000000}'),
                      ("exp", '{"query": "spike protein receptor", "top_k": 1e1}')]:
        post(f"raw/{name}", "alice", None, raw=raw)
    post("raw/text-plain", "alice", {"query": QUERIES[1]}, content_type="text/plain")
    post("raw/no-content-type", "alice", {"query": QUERIES[1]}, content_type="")
    # authentication
    post("auth/none", None, {"query": "x"})
    post("auth/bad", "nobody", {"query": "x"})
    post("auth/none-invalid-body", None, {})
    get("auth/chunks-none", None, "?ids=x")

    # chunks
    probe = ["pub-alice-d0-c1", "pub-bob-d1-c2", "team-alice-d0-c0", "team-carol-d1-c3",
             "solo-bob-d0-c0", "solo-alice-d0-c0", f"{DERIVED}-alice-d0-c0", f"{DERIVED}-bob-d0-c1",
             f"{DERIVED}-public-d1-c3", "dorm-alice-d0-c0", "no-such-id"]
    joined = ",".join(probe)
    for who in people:
        for t in targets:
            qs = f"?ids={joined}" + ("" if t is None else f"&collection={t}")
            get(f"chunks/{who}/{t}", who, qs)
    for name, qs in [
        ("no-ids", ""), ("empty-ids", "?ids="), ("only-commas", "?ids=,,%20,"),
        ("empty-ids-unknown-collection", "?ids=&collection=nope"),
        ("spaces", "?ids=%20pub-alice-d0-c1%20,%09pub-bob-d0-c0&collection=pub"),
        ("duplicates", "?ids=pub-alice-d0-c1,pub-alice-d0-c0,pub-alice-d0-c1&collection=pub"),
        ("order", "?ids=pub-bob-d1-c3,pub-alice-d0-c0,pub-bob-d0-c0&collection=pub"),
        ("repeated-param", "?ids=pub-alice-d0-c0&ids=pub-alice-d0-c2&collection=nope&collection=pub"),
        ("200-ids", "?ids=" + ",".join(f"x{i}" for i in range(200)) + "&collection=pub"),
        ("201-ids", "?ids=" + ",".join(f"x{i}" for i in range(201)) + "&collection=pub"),
        ("201-ids-unknown", "?ids=" + ",".join(f"x{i}" for i in range(201)) + "&collection=nope"),
        ("unknown-param", "?ids=pub-alice-d0-c0&collection=pub&nope=1"),
        ("unicode", "?ids=%C3%BCn%C3%AF,pub-alice-d0-c0&collection=pub"),
        ("default-pointer", f"?ids={DERIVED}-alice-d0-c0&collection=default"),
    ]:
        for who in ("alice", "carol"):
            get(f"chunks-shape/{who}/{name}", who, qs)
    return out


async def main(out_dir: str) -> None:
    os.makedirs(out_dir, exist_ok=True)
    reg_path, acl_path = os.path.join(out_dir, "registry.db"), os.path.join(out_dir, "acl.db")
    for p in (reg_path, acl_path):
        if os.path.exists(p):
            os.unlink(p)

    # ---- the state, written by the Python stores ---------------------------
    reg = SqliteCollectionStore(reg_path)
    acl = SqliteGroupStore(acl_path)
    for cid, owner in OWNERS.items():
        await reg.put(CollectionSpec(
            id=cid, label=cid, owner=owner, collection=f"phys_{cid}", embedding_api="sidecar",
            embedding_model="golden-model", embedding_model_dim=DIM, chunk_method="fixed",
            chunk_size=200, chunk_overlap=20))
        await acl.grant(cid, "user", owner, "owner", granted_by=owner)
    await acl.grant("pub", "group", "public", "read", granted_by="alice")
    await acl.grant("team", "user", "bob", "read", granted_by="alice")
    await acl.grant(DERIVED, "user", "legacy:admin", "owner", granted_by="system:backfill")
    await acl.grant(DERIVED, "group", "public", "read", granted_by="system:backfill")
    await reg.set_state("dorm", "dormant", reason="evicted for capacity")
    await reg.set_state("rest", "restoring", reason="restore requested")
    await reg.set_state("gone", "lost", reason="archive checksum mismatch")

    # ---- the Python app over in-memory stores ------------------------------
    settings.api_keys = list(TENANTS)
    settings.api_key_tenants = dict(TENANTS)
    settings.api_key_roles = dict(ROLES)
    settings.identity_provider = "none"
    settings.tenant_collections = {}
    settings.default_collection_id = ""
    identity_factory.reset_identity_provider()
    reset_disabled_cache()
    reset_role_cache()
    acl_store.set_acl_store(acl)
    lifecycle.set_lifecycle_gate(lifecycle.LifecycleGate(reg, cache_seconds=0))

    embedder = Embedder()
    stores: dict[str, tuple[InMemoryVectorStore, InMemoryTextIndex]] = {}
    entries: list[CollectionEntry] = []
    doc_collections: list[dict[str, Any]] = []
    for cid, tenants in COLLECTIONS.items():
        vs, ti = InMemoryVectorStore(), InMemoryTextIndex()
        chunks = corpus(cid, tenants)
        await vs.upsert(chunks)
        await ti.index(chunks)
        stores[cid] = (vs, ti)
        shared = cid == DERIVED
        entries.append(CollectionEntry(
            id=cid, label=cid, collection=cid if shared else f"phys_{cid}", model="golden-model",
            dim=DIM, chunk_method="fixed", chunk_size=200, chunk_overlap=20, chunk_params={},
            is_shared_surface=shared, retriever=HybridRetriever(vs, ti, embedder),
            vector_store=vs, text_index=ti, owner="" if shared else OWNERS[cid]))
        rank_v, rank_t = {}, {}
        for query in sorted({c_["query"] for c_ in _queries()}):
            rank_v[query] = [[s.chunk.id, s.score] for s in await vs.search(vec(query), top_k=10_000)]
            rank_t[query] = [[s.chunk.id, s.score] for s in await ti.search(query, top_k=10_000)]
        doc_collections.append({
            "id": cid, "physical": cid if shared else f"phys_{cid}",
            "chunks": [{"id": c.id, "doc_id": c.doc_id, "content": c.content, "metadata": c.metadata,
                        "start_char": c.start_char, "end_char": c.end_char,
                        "symbol_glossary": c.symbol_glossary} for c in chunks],
            "vector": rank_v, "text": rank_t,
        })

    app.state.embedder = embedder
    app.state.vector_store, app.state.text_index = stores[DERIVED]
    app.state.graph_store = InMemoryGraphStore()
    app.state.generator = None
    app.state.tenant_quota = TenantQuota(0)
    app.state.rate_limiters = build_rate_limiters()
    app.state.retriever = entries[0].retriever
    app.state.rewriters = {"passthrough": PassthroughRewriter()}
    app.state.reranker = None
    app.state.collections = CollectionRegistry(entries, default_id=DERIVED)
    app.state.http_client = httpx.AsyncClient()
    app.state.model_registry = ModelRegistry([], {}, allowlist=["http://localhost"])

    recorded: list[dict[str, Any]] = []
    transport = ASGITransport(app=app, raise_app_exceptions=False)
    async with AsyncClient(transport=transport, base_url="http://test") as client:
        for case in cases():
            headers: dict[str, str] = {}
            who = case["who"]
            if who is not None:
                headers["X-API-Key"] = KEYS.get(who, "gk-not-a-key")
            content = None
            if case["method"] == "POST":
                content = case["body"].encode()
                ct = case.get("content_type", "application/json")
                if ct:
                    headers["Content-Type"] = ct
            resp = await client.request(case["method"], case["path"], headers=headers, content=content)
            try:
                body: Any = resp.json()
            except ValueError:
                body = {"__not_json__": resp.text}
            recorded.append({
                "name": case["name"], "method": case["method"], "path": case["path"], "who": who,
                "body": case["body"], "content_type": case.get("content_type", "application/json"),
                "status": resp.status_code,
                "headers": {h: resp.headers[h] for h in ("retry-after", "www-authenticate", "content-type")
                            if h in resp.headers},
                "response": body,
            })
    await app.state.http_client.aclose()
    await reg.close()
    await acl.close()
    lifecycle.set_lifecycle_gate(None)
    acl_store.set_acl_store(None)
    checkpoint(reg_path)
    checkpoint(acl_path)

    doc = {
        "derived": DERIVED, "dim": DIM, "keys": KEYS, "tenants": TENANTS, "roles": ROLES,
        "max_top_k": settings.max_top_k, "max_chunk_ids": settings.max_chunk_ids,
        "collections": doc_collections, "cases": recorded,
    }
    with open(os.path.join(out_dir, "golden.json"), "w", encoding="utf-8") as f:
        json.dump(doc, f, ensure_ascii=True, sort_keys=True, indent=0, separators=(",", ":"))
        f.write("\n")
    by: dict[int, int] = {}
    for r in recorded:
        by[r["status"]] = by.get(r["status"], 0) + 1
    print(f"{len(recorded)} cases; statuses {dict(sorted(by.items()))}")


def _queries() -> list[dict[str, str]]:
    """Every query text a POST case sends (parsed from the bodies that parse)."""
    out: list[dict[str, str]] = []
    for case in cases():
        if case["method"] != "POST":
            continue
        try:
            body = json.loads(case["body"])
        except ValueError:
            continue
        if isinstance(body, dict) and isinstance(body.get("query"), str):
            out.append({"query": body["query"]})
    return out


if __name__ == "__main__":
    if len(sys.argv) != 2:
        sys.exit(__doc__)
    asyncio.run(main(sys.argv[1]))
