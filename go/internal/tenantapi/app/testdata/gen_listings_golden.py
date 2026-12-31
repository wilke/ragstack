"""Generate the listing routes' golden answers from the PYTHON API.

The Go test ``TestListingsGolden`` (go/internal/tenantapi/app) serves the same
state through the Go handlers and compares every status, the selected headers
and the JSON body with what the Python routes answered here:

    GET /v1/collections   GET /v1/documents   GET /v1/ingest/{job_id}   GET /v1/jobs

State (all under OUT_DIR, nothing else is read or written):

``registry.db``  ``SqliteCollectionStore``: the collections below
``acl.db``       ``SqliteGroupStore``: users, owner rows, grants, one group
``jobs.db``      ``SqliteJobStore``: jobs of several tenants
``manifests/``   collection manifests: written here before the boot, then
                 the ones Python's own startup materializes
``golden.json``  the corpus of every collection and the cases

Collections, in registry order (the settings-derived entry first):

    golden_shared  settings-derived shared surface; read granted to carol only
    solo           owner bob; no grant
    team           owner alice; read: bob, svc-bot
    dorm           owner alice; dormant; read: frank, bob; archive pending
    pub            owner alice; read: the public group; versions [1, 2]
    grp            owner alice; read: group g1 (carol); openai policy fields
    rest           owner alice; restoring; read: ivan
    gone           owner alice; lost; read: gina
    flaky          owner alice; read: judy; its stores fail every call
    orphan         no owner row, no grant (only the administrator reads it)

Principals: admin (tenant root), alice, bob, carol, dave (no grant), eve
(TENANT_COLLECTIONS: pub, solo), svc (service account svc-bot), svcoff
(disabled service account), frank, gina (allowlist: gone), hank (allowlist:
solo; reads nothing), ivan (allowlist: rest), judy (allowlist: flaky).

The Python app runs in-process over ``httpx.ASGITransport`` with in-memory
stores; its collection registry is built by its own startup function
(``_build_collection_registry``). Nothing is sent anywhere.

Usage (from the repository root, in a clean environment)::

    env -i PATH=/usr/bin:/bin HOME="$(mktemp -d)" PYTHONPATH=python \\
        /rag/envs/ragstack/bin/python \\
        go/internal/tenantapi/app/testdata/gen_listings_golden.py \\
        go/internal/tenantapi/app/testdata/listings
"""
from __future__ import annotations

import asyncio
import base64
import json
import os
import shutil
import sqlite3
import sys
from typing import Any
from urllib.parse import quote

import httpx
from httpx import ASGITransport, AsyncClient

from ragstack import acl_store, user_store
from ragstack.api import deps, lifecycle
from ragstack.api.deps import build_rate_limiters
from ragstack.api.main import app
from ragstack.api.model_registry import ModelRegistry
from ragstack.api.security import reset_disabled_cache, reset_role_cache
from ragstack.collection_store import CollectionSpec, SqliteCollectionStore
from ragstack.config import settings
from ragstack.group_store import SqliteGroupStore
from ragstack.identity import factory as identity_factory
from ragstack.jobstore import COMPLETED, FAILED, RUNNING, SqliteJobStore
from ragstack.models import Chunk
from ragstack.provenance import make_ingest_manifest, write_manifest
from ragstack.quota import TenantQuota
from ragstack.retrieval.retriever import HybridRetriever
from ragstack.rewriting.rewriters import PassthroughRewriter
from ragstack.stores import InMemoryGraphStore, InMemoryTextIndex, InMemoryVectorStore

DERIVED = "golden_shared"
DIM = 4
MODEL = "golden-model"
PEOPLE = ["admin", "alice", "bob", "carol", "dave", "eve", "svc", "svcoff", "frank", "gina",
          "hank", "ivan", "judy"]
KEYS = {p: f"lk-{p}" for p in PEOPLE}
TENANTS = {
    "lk-admin": "root", "lk-alice": "alice", "lk-bob": "bob", "lk-carol": "carol",
    "lk-dave": "dave", "lk-eve": "eve", "lk-svc": "svc-bot", "lk-svcoff": "svc-off",
    "lk-frank": "frank", "lk-gina": "gina", "lk-hank": "hank", "lk-ivan": "ivan",
    "lk-judy": "judy",
}
ROLES = {"lk-admin": "admin"}
ALLOWLIST = {"eve": ["pub", "solo"], "gina": ["gone"], "hank": ["solo"], "ivan": ["rest"],
             "judy": ["flaky"]}

ROWS = ["solo", "team", "dorm", "pub", "grp", "rest", "gone", "flaky", "orphan"]
OWNERS = {"solo": "bob", "team": "alice", "dorm": "alice", "pub": "alice", "grp": "alice",
          "rest": "alice", "gone": "alice", "flaky": "alice", "orphan": ""}
# Writer tenants of each collection's chunks (documents per tenant: DOCS).
CORPUS = {
    DERIVED: ["root", "alice", "carol", "public", "bob"],
    "solo": ["bob", "alice", "public"],
    "team": ["alice", "bob", "svc-bot", "public", "carol"],
    "dorm": ["alice", "frank"],
    "pub": ["alice", "bob", "carol", "dave", "eve", "public"],
    "grp": ["alice", "carol"],
    "rest": ["alice", "ivan"],
    "gone": ["alice", "gina"],
    "flaky": ["alice", "judy"],
    "orphan": ["root", "alice"],
}
DOCS = 3
FAILING = {"flaky"}


def corpus(cid: str) -> list[Chunk]:
    out: list[Chunk] = []
    for tenant in CORPUS[cid]:
        for d in range(DOCS):
            doc = f"{cid}-{tenant}-doc{d}"
            if d == 2 and cid in ("pub", "team"):
                doc = f"{cid}-{tenant}-ünï/+?{d}"  # non-ASCII and URL-hostile id
            n = 1 + (d % 3)
            ids = [f"{doc}#c{i}" for i in range(n)]
            for i, chunk_id in enumerate(ids):
                meta: dict[str, Any] = {
                    "tenant_id": tenant, "chunk_index": i, "title": f"Title {doc}",
                    "year": 2020 + d, "tags": ["bio", f"t{d}"],
                }
                if d == 0:
                    meta["source_path"] = f"/corpus/{doc}.pdf"
                elif d == 1:
                    meta["filename"] = f"{doc}.txt"
                if i > 0:
                    meta["prev_chunk_id"] = ids[i - 1]
                if i < n - 1:
                    meta["next_chunk_id"] = ids[i + 1]
                out.append(Chunk(id=chunk_id, doc_id=doc, content=f"text of {chunk_id}",
                                 embedding=[0.5] * DIM, metadata=meta))
    return out


class FailingVectors(InMemoryVectorStore):
    async def count_tenants(self, tenants: list[str]) -> int:
        raise RuntimeError("vector store unreachable")


class FailingText(InMemoryTextIndex):
    async def count_tenants(self, tenants: list[str]) -> int:
        raise RuntimeError("text index unreachable")

    async def list_documents(self, tenants, limit=100, cursor=None):
        raise RuntimeError("text index unreachable")


class Embedder:
    async def embed(self, texts: list[str]) -> list[list[float]]:
        return [[0.5] * DIM for _ in texts]


def checkpoint(path: str) -> None:
    conn = sqlite3.connect(path)
    conn.execute("PRAGMA wal_checkpoint(TRUNCATE)")
    conn.close()
    for suffix in ("-wal", "-shm"):
        if os.path.exists(path + suffix):
            os.unlink(path + suffix)


def b64(s: str) -> str:
    return base64.urlsafe_b64encode(s.encode()).decode()


TAMPERED = {
    "garbage": "!!!", "pads": "====", "foo": b64("foo"), "unpadded": "YQ", "nonascii": "é",
    "bad-utf8": "_w==", "nul": "\x00", "space": " ", "long": "A" * 4000,
    "foreign-anchor": b64("team-bob-doc1"), "past-end": b64("zzzz"), "before-start": b64(""),
    "std-alphabet": base64.b64encode("pub-alice-ünï/+?2".encode()).decode(),
    "trailing-junk": b64("pub-alice-doc0") + "!!", "after-pad": b64("pub-alice-doc0") + "QUJD",
    "padded-twice": b64("pub-bob-doc1") + "==",
}
LIMITS = ["0", "1", "500", "501", "-1", "abc", "5.0", " 7 ", "1_0", "", "1e1", "2&limit=0",
          "0&limit=2", "99999999999999999999"]


async def main(out_dir: str) -> None:
    os.makedirs(out_dir, exist_ok=True)
    paths = {n: os.path.join(out_dir, n) for n in ("registry.db", "acl.db", "jobs.db")}
    for p in paths.values():
        if os.path.exists(p):
            os.unlink(p)
    mdir = os.path.join(out_dir, "manifests")
    shutil.rmtree(mdir, ignore_errors=True)
    os.makedirs(mdir)

    # ---- settings the Go side mirrors in its environment ---------------------
    settings.api_keys = list(TENANTS)
    settings.api_key_tenants = dict(TENANTS)
    settings.api_key_roles = dict(ROLES)
    settings.identity_provider = "none"
    settings.tenant_collections = {k: list(v) for k, v in ALLOWLIST.items()}
    settings.default_collection_id = ""
    settings.qdrant_collection_explicit = DERIVED
    settings.embedding_model = MODEL
    settings.embedding_model_dim = DIM
    settings.embedding_api = "sidecar"
    settings.vector_backend = "memory"
    settings.text_backend = "memory"
    settings.require_durable_backends = False
    settings.collection_manifest_dir = mdir
    identity_factory.reset_identity_provider()
    reset_disabled_cache()
    reset_role_cache()

    # ---- manifests written before the boot ----------------------------------
    write_manifest(mdir, make_ingest_manifest(
        collection="phys_pub", model=MODEL, dim=DIM, embedding_api="sidecar",
        chunk_method="fixed", chunk_size=200, chunk_overlap=20, chunk_params={"a": 1},
        corpus="/corpus/pub", chunk_count=42, ragstack_version="1.6.28"))
    with open(os.path.join(mdir, "phys_solo.json"), "w") as f:
        json.dump({"collection": "phys_solo", "model": MODEL, "dim": "4", "chunk_size": 200.0,
                   "chunk_overlap": True, "chunk_count": "1_000", "source": "ingest",
                   "unknown_key": [1, 2], "enrichment": {"doi": True}}, f)

    # ---- the state, written by the Python stores ----------------------------
    reg = SqliteCollectionStore(paths["registry.db"])
    acl = SqliteGroupStore(paths["acl.db"])
    for cid in ROWS:
        extra: dict[str, Any] = {}
        if cid == "grp":
            extra = dict(
                embedding_api="openai", embedding_model="other-model",
                embedding_extra_body={"truncate": "END"},
                embedding_input_normalize=["uppercase", "strip_whitespace"],
                embedding_max_input_chars=2000, embedding_input_overflow="refuse",
                embedding_query_prefix="query: ", embedding_passage_prefix="passage: ",
                embedding_query_extra_body={"input_type": "query"}, embedding_output_dim=2,
                vector_datatype="float16")
        else:
            extra = dict(embedding_api="sidecar", embedding_model=MODEL)
        if cid == "orphan":
            extra["label"] = ""
        else:
            extra["label"] = f"Label {cid}"
        await reg.put(CollectionSpec(
            id=cid, owner=OWNERS[cid], collection=f"phys_{cid}", embedding_model_dim=DIM,
            chunk_method="" if cid == "orphan" else "fixed", chunk_size=200, chunk_overlap=20,
            **extra))
        if OWNERS[cid]:
            await acl.grant(cid, "user", OWNERS[cid], "owner", granted_by=OWNERS[cid])
    for subject in TENANTS.values():
        if not subject.startswith("svc-"):
            await acl.upsert_seen(subject, "golden")
    await acl.set_role("root", "admin", "golden")
    await acl.create_service_account("svc-bot", "root", "golden listings")
    await acl.create_service_account("svc-off", "root", "golden listings")
    await acl.disable_service_account("svc-off", "root")
    g1 = await acl.create_group("g1", "alice")
    await acl.add_member(g1.id, "carol", "alice")
    grants = [
        (DERIVED, "user", "legacy:admin", "owner"), (DERIVED, "user", "carol", "read"),
        ("team", "user", "bob", "read"), ("team", "user", "svc-bot", "read"),
        ("dorm", "user", "frank", "read"), ("dorm", "user", "bob", "read"),
        ("pub", "group", "public", "read"), ("grp", "group", g1.id, "read"),
        ("rest", "user", "ivan", "read"), ("gone", "user", "gina", "read"),
        ("flaky", "user", "judy", "read"),
    ]
    for cid, gtype, grantee, perm in grants:
        await acl.grant(cid, gtype, grantee, perm, granted_by="golden")
    await reg.set_state("dorm", "dormant", reason="evicted for capacity")
    await reg.set_state("rest", "restoring", reason="restore requested")
    await reg.set_state("gone", "lost", reason="archive checksum mismatch")
    await reg.set_archive_pending("dorm", True)
    await reg.append_version("pub", 1)
    await reg.append_version("pub", 2)

    jobs = SqliteJobStore(paths["jobs.db"])
    jdone = await jobs.create("/ingest/alice/a.pdf", "alice", "team")
    await jobs.add_items(jdone.job_id, [("i1", "a.txt"), ("i2", "b.txt"), ("i3", "c.txt")])
    await jobs.mark_item(jdone.job_id, "i1", "completed", chunk_ids=["c1"])
    await jobs.mark_item(jdone.job_id, "i2", "completed", chunk_ids=["c2"])
    await jobs.mark_item(jdone.job_id, "i3", "failed", error="bad pdf")
    await jobs.update(jdone.job_id, status=COMPLETED, chunk_ids=["c1", "c2"],
                      warnings=["symbol_glossary_degraded: 1 of 3 document(s)"])
    jbob = await jobs.create("/ingest/bob/x.txt", "bob", "solo")
    await jobs.update(jbob.job_id, status=FAILED, error="boom")
    jcarol = await jobs.create("upload", "carol", "pub")
    await jobs.add_items(jcarol.job_id, [("p1", "p1.txt"), ("p2", "p2.txt")])
    await jobs.update(jcarol.job_id, status=RUNNING)
    jroot = await jobs.create("/srv/corpus", "root", DERIVED)
    jlegacy = await jobs.create("/legacy/path", "", "")
    jsvc = await jobs.create("svc upload", "svc-bot", "team")
    await jobs.update(jsvc.job_id, status=COMPLETED, chunk_ids=["s1"])
    jaccepted = await jobs.create("/ingest/alice/b.pdf", "alice", "")
    job_ids = {"alice-done": jdone.job_id, "bob-failed": jbob.job_id, "carol-running": jcarol.job_id,
               "root": jroot.job_id, "legacy": jlegacy.job_id, "svc": jsvc.job_id,
               "alice-accepted": jaccepted.job_id}

    # ---- the Python app over in-memory stores ------------------------------
    user_store.set_user_store(acl)
    acl_store.set_acl_store(acl)
    lifecycle.set_lifecycle_gate(lifecycle.LifecycleGate(reg, cache_seconds=0))

    embedder = Embedder()
    bank: dict[str, InMemoryVectorStore] = {}
    texts: dict[str, InMemoryTextIndex] = {}
    doc_collections: list[dict[str, Any]] = []
    for cid in [DERIVED, *ROWS]:
        physical = cid if cid == DERIVED else f"phys_{cid}"
        vs = FailingVectors() if cid in FAILING else InMemoryVectorStore()
        ti = FailingText() if cid in FAILING else InMemoryTextIndex()
        chunks = corpus(cid)
        await InMemoryVectorStore.upsert(vs, chunks)
        await InMemoryTextIndex.index(ti, chunks)
        bank[physical], texts[physical] = vs, ti
        doc_collections.append({
            "id": cid, "physical": physical, "failing": cid in FAILING,
            "chunks": [{"id": c.id, "doc_id": c.doc_id, "metadata": c.metadata} for c in chunks],
        })
    deps._build_text_index_for = lambda name: texts[name]  # noqa: SLF001 — the in-memory bank
    graph = InMemoryGraphStore()
    http = httpx.AsyncClient()
    default_retriever = HybridRetriever(bank[DERIVED], texts[DERIVED], embedder)
    registry = await deps._build_collection_registry(  # noqa: SLF001 — Python's own startup
        http, graph_store=graph, default_embedder=embedder, default_vector_store=bank[DERIVED],
        default_text_index=texts[DERIVED], default_retriever=default_retriever,
        default_collection=DERIVED, store=reg, memory_vector_stores=bank)
    order = [e.id for e in registry.entries()]

    # Manifests replaced after the boot (Python reads them per request):
    # corrupt, invalid and lax-typed files.
    with open(os.path.join(mdir, "phys_team.json"), "w") as f:
        f.write("{not json")
    with open(os.path.join(mdir, "phys_grp.json"), "w") as f:
        json.dump({"collection": "phys_grp", "model": MODEL, "dim": 4, "chunk_method": 7}, f)
    with open(os.path.join(mdir, "phys_orphan.json"), "w") as f:
        json.dump({"collection": "phys_orphan", "model": MODEL, "dim": 4.0, "chunk_size": " 8 ",
                   "chunk_count": False, "chunk_params": {"x": [1, {"y": None}]},
                   "ingested_at": "2026-01-01T00:00:00+00:00", "collection": "phys_orphan2"}, f)
    with open(os.path.join(mdir, "phys_rest.json"), "w") as f:
        json.dump({"collection": "phys_rest", "model": MODEL}, f)  # no dim: invalid

    app.state.embedder = embedder
    app.state.vector_store, app.state.text_index = bank[DERIVED], texts[DERIVED]
    app.state.graph_store = graph
    app.state.generator = None
    app.state.tenant_quota = TenantQuota(0)
    app.state.rate_limiters = build_rate_limiters()
    app.state.retriever = default_retriever
    app.state.rewriters = {"passthrough": PassthroughRewriter()}
    app.state.reranker = None
    app.state.collections = registry
    app.state.collection_store = reg
    app.state.job_store = jobs
    app.state.http_client = http
    app.state.model_registry = ModelRegistry([], {}, allowlist=["http://localhost"])

    recorded: list[dict[str, Any]] = []
    transport = ASGITransport(app=app, raise_app_exceptions=False)
    async with AsyncClient(transport=transport, base_url="http://test") as client:

        async def get(name: str, who: str | None, path: str) -> httpx.Response:
            headers = {}
            if who is not None:
                headers["X-API-Key"] = KEYS.get(who, "lk-not-a-key")
            resp = await client.get(path, headers=headers)
            try:
                body: Any = resp.json()
            except ValueError:
                body = {"__not_json__": resp.text}
            recorded.append({
                "name": name, "path": path, "who": who, "status": resp.status_code,
                "headers": {h: resp.headers[h] for h in
                            ("retry-after", "content-type", "x-next-cursor") if h in resp.headers},
                "response": body,
            })
            return resp

        # authentication, every route
        for route in ("/v1/collections", "/v1/documents", f"/v1/ingest/{jdone.job_id}", "/v1/jobs"):
            await get(f"auth/none{route}", None, route)
            await get(f"auth/bad{route}", "nobody", route)
            await get(f"auth/disabled{route}", "svcoff", route)

        # GET /v1/collections
        for who in PEOPLE:
            await get(f"collections/{who}", who, "/v1/collections")
        for who in ("alice", "eve"):
            await get(f"collections-params/{who}", who, "/v1/collections?counts=false&collection=solo&limit=0")

        # GET /v1/documents: every principal, every limit paged to exhaustion
        for who in PEOPLE:
            await get(f"documents/{who}", who, "/v1/documents")
            for limit in (1, 2, 3, 7, 500):
                path, page = f"/v1/documents?limit={limit}", 0
                while True:
                    resp = await get(f"documents-page/{who}/l{limit}/p{page}", who, path)
                    nxt = resp.headers.get("x-next-cursor")
                    if resp.status_code != 200 or not nxt or page > 200:
                        break
                    page += 1
                    path = f"/v1/documents?limit={limit}&cursor={quote(nxt, safe='')}"
        for who in ("alice", "carol", "bob", "dave"):
            for lim in LIMITS:
                await get(f"documents-limit/{who}/{lim}", who, f"/v1/documents?limit={quote(lim, safe='&=')}")
            for tname, cur in TAMPERED.items():
                await get(f"documents-cursor/{who}/{tname}", who,
                          f"/v1/documents?limit=2&cursor={quote(cur, safe='')}")
            await get(f"documents-cursor/{who}/empty", who, "/v1/documents?limit=2&cursor=")
            await get(f"documents-cursor/{who}/repeated", who,
                      f"/v1/documents?limit=2&cursor=!!!&cursor={quote(b64('pub-alice-doc0'))}")
            await get(f"documents-cursor/{who}/bad-limit-and-cursor", who, "/v1/documents?limit=0&cursor=!!!")
            await get(f"documents-params/{who}", who, "/v1/documents?collection=solo&tenant=bob&limit=3")
        # a cursor issued to one caller, replayed by another
        for owner in ("alice", "carol"):
            resp = await client.get("/v1/documents?limit=2", headers={"X-API-Key": KEYS[owner]})
            nxt = resp.headers.get("x-next-cursor", "")
            for who in PEOPLE:
                await get(f"documents-replay/{owner}->{who}", who,
                          f"/v1/documents?limit=2&cursor={quote(nxt, safe='')}")

        # GET /v1/ingest/{job_id}
        odd = ["no-such-job", "a%20b", "%C3%A9t%C3%A9", "a%2Fb", "x" * 300, "...", "%00",
               jdone.job_id.upper(), jdone.job_id + "%20"]
        for who in PEOPLE:
            for jname, jid in job_ids.items():
                await get(f"ingest/{who}/{jname}", who, f"/v1/ingest/{jid}")
            for i, jid in enumerate(odd):
                await get(f"ingest-odd/{who}/{i}", who, f"/v1/ingest/{jid}")
            await get(f"ingest-params/{who}", who, f"/v1/ingest/{jdone.job_id}?tenant=alice&admin=true")

        # GET /v1/jobs
        for who in PEOPLE:
            for lim in [None, "1", "2", "3", "25", "100", "0", "101", "x", "2.0", "", " 3 ", "4&limit=101"]:
                q = "" if lim is None else f"?limit={quote(lim, safe='&=')}"
                await get(f"jobs/{who}/{lim}", who, f"/v1/jobs{q}")
        await get("jobs-params/admin", "admin", "/v1/jobs?tenant=bob")

    await http.aclose()
    await reg.close()
    await acl.close()
    await jobs.close()
    lifecycle.set_lifecycle_gate(None)
    acl_store.set_acl_store(None)
    user_store.set_user_store(None)
    for p in paths.values():
        checkpoint(p)

    doc = {
        "derived": DERIVED, "dim": DIM, "model": MODEL, "keys": KEYS, "tenants": TENANTS,
        "roles": ROLES, "allowlist": ALLOWLIST, "order": order, "jobs": job_ids,
        "max_list_limit": settings.max_list_limit, "collections": doc_collections,
        "cases": recorded,
    }
    with open(os.path.join(out_dir, "golden.json"), "w", encoding="utf-8") as f:
        json.dump(doc, f, ensure_ascii=True, sort_keys=True, indent=0, separators=(",", ":"))
        f.write("\n")
    by: dict[int, int] = {}
    for r in recorded:
        by[r["status"]] = by.get(r["status"], 0) + 1
    print(f"{len(recorded)} cases; statuses {dict(sorted(by.items()))}; registry order {order}")


if __name__ == "__main__":
    if len(sys.argv) != 2:
        sys.exit(__doc__)
    asyncio.run(main(sys.argv[1]))
