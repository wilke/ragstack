"""Generate the admin and statistics routes' golden answers from the PYTHON API.

The Go test ``TestAdminGolden`` (go/internal/tenantapi/app) serves the same
state and the same settings through the Go handlers and compares every
status and JSON body with what the Python routes answered here:

    GET /v1/config, /v1/stats/stores, /v1/stats/tenants (counts on, off,
    bad), /v1/stats/models, /v1/health/deep

for an admin key, two user keys (one confined by TENANT_COLLECTIONS), a
service account's key, an unknown key and no key, under two
configurations:

``full``     every setting a response could echo is set, every credential
             is a FAKE value (``FAKE-...``), and URLs carry fake userinfo;
             reranking through a vLLM router with the sidecar fallback, an
             LLM, an OpenAI-style embedder, GoWe ingest, a SQLite job store.
``minimal``  reranking, LLM and graph off.

The dependencies are one stub HTTP server on 127.0.0.1 (an ephemeral port,
recorded as ``stub_port``) that answers by path prefix:

    /emb   /health 200, /v1/models 503 {"status": "loading"}
    /llm   /v1/models 503 {}
    /rr    /setup 200, one backend running
    /ce    /health 200, /ready 200
    /gowe  /api/v1/health 200

Nothing else is contacted: the stores are in-memory, the stub is local and
the DOI resolver is built but never called.

State (all under OUT_DIR): ``registry.db`` (SqliteCollectionStore),
``acl.db`` (SqliteGroupStore and SqliteUserStore), ``jobs.db``
(SqliteJobStore), ``golden.json``.

Usage (from the repository root, in a clean environment)::

    env -i PATH=/usr/bin:/bin HOME="$(mktemp -d)" PYTHONPATH=python \\
        /rag/envs/ragstack/bin/python \\
        go/internal/tenantapi/app/testdata/gen_admin_golden.py \\
        go/internal/tenantapi/app/testdata/admin
"""
from __future__ import annotations

import asyncio
import json
import os
import sqlite3
import sys
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import Any

import httpx
from httpx import ASGITransport, AsyncClient

from ragstack import acl_store, user_store
from ragstack.api import deps, lifecycle
from ragstack.api.collections import CollectionEntry, CollectionRegistry
from ragstack.api.main import app
from ragstack.api.model_registry import ModelRegistry
from ragstack.api.security import reset_disabled_cache, reset_role_cache
from ragstack.collection_store import CollectionSpec, SqliteCollectionStore
from ragstack.config import Settings, settings
from ragstack.group_store import SqliteGroupStore
from ragstack.identity import factory as identity_factory
from ragstack.jobstore import make_job_store
from ragstack.llm import RagGenerator
from ragstack.models import Chunk
from ragstack.observability.dependencies import dependency_health
from ragstack.quota import TenantQuota
from ragstack.retrieval.retriever import HybridRetriever
from ragstack.stores import InMemoryGraphStore, InMemoryTextIndex, InMemoryVectorStore

DERIVED = "golden_shared"
DIM = 4
KEYS = {
    "admin": "gk-admin-FAKE-KEY-0001", "alice": "gk-alice-FAKE-KEY-0002",
    "carol": "gk-carol-FAKE-KEY-0003", "svc": "gk-svc-FAKE-KEY-0004",
}
TENANTS = {KEYS["admin"]: "root", KEYS["alice"]: "alice", KEYS["carol"]: "carol", KEYS["svc"]: "svc-bot"}
ROLES = {KEYS["admin"]: "admin"}

# Chunks per collection: tenant -> (vector chunks, text chunks).
CORPUS: dict[str, dict[str, tuple[int, int]]] = {
    DERIVED: {"alice": (1, 1), "bob": (1, 1), "public": (3, 2)},
    "pub": {"alice": (3, 3), "public": (2, 2)},
    "team": {"alice": (4, 3), "carol": (1, 1)},
    "solo": {"bob": (2, 2)},
    "empty": {},
}
OWNERS = {"pub": "alice", "team": "alice", "solo": "bob", "empty": "dave"}


class Stub(BaseHTTPRequestHandler):
    def log_message(self, *args: Any) -> None:
        pass

    def _answer(self, code: int, body: Any) -> None:
        raw = json.dumps(body).encode()
        self.send_response(code)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def do_GET(self) -> None:  # noqa: N802
        p = self.path.split("?", 1)[0]
        table = {
            "/emb/health": (200, {"status": "ok"}),
            "/emb/v1/models": (503, {"status": "loading"}),
            "/llm/v1/models": (503, {}),
            "/rr/setup": (200, {"models": [{"backends": [{"name": "gpu-a", "state": "running"},
                                                          {"name": "gpu-b", "state": "starting"}]}]}),
            "/ce/health": (200, {"status": "ok"}),
            "/ce/ready": (200, {"status": "ready"}),
            "/gowe/api/v1/health": (200, {"status": "ok"}),
        }
        code, body = table.get(p, (404, {"detail": "Not Found"}))
        self._answer(code, body)


def environments(port: int, out_dir: str) -> dict[str, dict[str, str]]:
    stub = f"127.0.0.1:{port}"
    common = {
        "API_KEYS": json.dumps(list(TENANTS)),
        "API_KEY_TENANTS": json.dumps(TENANTS),
        "API_KEY_ROLES": json.dumps(ROLES),
        "IDENTITY_PROVIDER": "none",
        "QDRANT_COLLECTION_EXPLICIT": DERIVED,
        "COLLECTION_STORE_BACKEND": "sqlite",
        "USER_STORE_BACKEND": "sqlite",
        "VECTOR_BACKEND": "qdrant",
        "TEXT_BACKEND": "elasticsearch",
        "TENANT_MAX_CONCURRENCY": "0",
        "MODEL_URL_ALLOWLIST": json.dumps([f"http://{stub}"]),
    }
    full = {
        **common,
        "OPENAI_API_KEY": "FAKE-openai-key-7d1c",
        "RERANKER_API_KEY": "FAKE-reranker-key-91aa",
        "QDRANT_API_KEY": "FAKE-qdrant-key-5e02",
        "ELASTICSEARCH_API_KEY": "FAKE-es-key-c3f0",
        "NEO4J_PASSWORD": "FAKE-neo4j-password-11",
        "POSTGRES_DSN": "postgresql://pguser:FAKE-pg-dsn-pass@db.invalid:5432/rag",
        "COLLECTION_STORE_DSN": "postgresql://reg:FAKE-registry-dsn-pass@db.invalid/reg",
        "USER_STORE_DSN": "postgresql://usr:FAKE-user-dsn-pass@db.invalid/usr",
        "GOWE_TOKEN": "FAKE-gowe-token-0b7e",
        "QDRANT_URL": f"http://qd:FAKE-qdrant-url-pass@{stub}/qd",
        "ELASTICSEARCH_URL": f"http://es:FAKE-es-url-pass@{stub}/es?api_key=FAKE-es-query-key",
        "NEO4J_URI": "bolt://neo4j:FAKE-neo4j-uri-pass@graph.invalid:7687",
        "EMBEDDING_API": "openai",
        "EMBEDDING_MODEL": "golden-embed",
        "EMBEDDING_MODEL_DIM": str(DIM),
        "EMBEDDING_ENDPOINTS": json.dumps([f"http://emb:FAKE-embed-url-pass@{stub}/emb"]),
        "EMBEDDING_EXTRA_BODY": json.dumps({"truncate_prompt_tokens": 512}),
        "EMBEDDING_INPUT_NORMALIZE": json.dumps(["strip_whitespace"]),
        "EMBEDDING_MAX_INPUT_CHARS": "4000",
        "LLM_ENDPOINT": f"http://llm:FAKE-llm-url-pass@{stub}/llm",
        "LLM_MODEL": "golden-llm",
        "RERANK_ENABLED": "true",
        "RERANKER_PROVIDER": "vllm",
        "RERANKER_BASE_URL": f"http://{stub}/rr",
        "RERANKER_MODEL": "golden-rerank",
        "RERANKER_FALLBACK": "sidecar",
        "RERANKER_FALLBACK_MODEL": "golden-ce",
        "CROSSENCODER_SIDECAR_URL": f"http://ce:FAKE-ce-url-pass@{stub}/ce",
        "INGEST_BACKEND": "gowe",
        "GOWE_URL": f"http://gowe:FAKE-gowe-url-pass@{stub}/gowe",
        "JOB_STORE_BACKEND": "sqlite",
        "JOB_STORE_PATH": os.path.join(out_dir, "jobs.db"),
        "GRAPH_BACKEND": "memory",
        "REQUIRE_DURABLE_BACKENDS": "false",
        "KG_EXTRACTION_ENABLED": "false",
        "DOI_ENRICHMENT_ENABLED": "true",
        "TENANT_COLLECTIONS": json.dumps({"carol": ["team", "default", "nope"]}),
        "CHUNK_MAX_TOKENS": "384",
        "LOG_LEVEL": "WARNING",
        "TOP_K": "7",
    }
    minimal = {
        **common,
        "QDRANT_URL": f"http://{stub}/qd",
        "ELASTICSEARCH_URL": f"http://{stub}/es",
        "EMBEDDING_API": "sidecar",
        "EMBEDDING_SIDECAR_URL": f"http://{stub}/emb",
        "EMBEDDING_MODEL_DIM": str(DIM),
        "RERANK_ENABLED": "false",
        "GRAPH_BACKEND": "disabled",
        "JOB_STORE_BACKEND": "memory",
        "DOI_ENRICHMENT_ENABLED": "false",
        "REQUIRE_DURABLE_BACKENDS": "true",
    }
    return {"full": full, "minimal": minimal}


def chunks_for(cid: str) -> tuple[list[Chunk], list[Chunk]]:
    vec: list[Chunk] = []
    txt: list[Chunk] = []
    for tenant, (nv, nt) in CORPUS[cid].items():
        for i in range(max(nv, nt)):
            c = Chunk(id=f"{cid}-{tenant}-{i}", doc_id=f"{cid}-{tenant}-doc", content=f"text {cid} {tenant} {i}",
                      embedding=[0.1, 0.2, 0.3, 0.4], metadata={"tenant_id": tenant},
                      start_char=0, end_char=10)
            if i < nv:
                vec.append(c)
            if i < nt:
                txt.append(c)
    return vec, txt


def checkpoint(path: str) -> None:
    conn = sqlite3.connect(path)
    conn.execute("PRAGMA wal_checkpoint(TRUNCATE)")
    conn.close()
    for suffix in ("-wal", "-shm"):
        if os.path.exists(path + suffix):
            os.unlink(path + suffix)


def cases() -> list[dict[str, Any]]:
    out: list[dict[str, Any]] = []
    people: list[str | None] = ["admin", "alice", "carol", "svc", "nobody", None]
    paths = [
        ("health", "/v1/health/deep"), ("config", "/v1/config"), ("stores", "/v1/stats/stores"),
        ("tenants", "/v1/stats/tenants"), ("tenants-nocounts", "/v1/stats/tenants?counts=false"),
        ("models", "/v1/stats/models"),
    ]
    for name, path in paths:
        for who in people:
            out.append({"name": f"{name}/{who}", "path": path, "who": who})
    for q in ("counts=no", "counts=bogus", "counts=0&counts=1", "counts=", "counts=TRUE"):
        out.append({"name": f"tenants-q/{q}", "path": f"/v1/stats/tenants?{q}", "who": "alice"})
    out.append({"name": "tenants-q/bogus-noauth", "path": "/v1/stats/tenants?counts=bogus", "who": None})
    return out


def apply_settings(env: dict[str, str]) -> None:
    for k in list(os.environ):
        if k.upper() in Settings.model_fields or k.lower() in Settings.model_fields:
            del os.environ[k]
    os.environ.update(env)
    fresh = Settings()
    for name in Settings.model_fields:
        object.__setattr__(settings, name, getattr(fresh, name))
    for k in env:
        del os.environ[k]


async def run_config(name: str, env: dict[str, str], out_dir: str) -> list[dict[str, Any]]:
    apply_settings(env)
    identity_factory.reset_identity_provider()
    reset_disabled_cache()
    reset_role_cache()
    dependency_health.reset()

    reg = SqliteCollectionStore(os.path.join(out_dir, "registry.db"))
    acl = SqliteGroupStore(os.path.join(out_dir, "acl.db"))
    users = user_store.SqliteUserStore(os.path.join(out_dir, "acl.db"))
    acl_store.set_acl_store(acl)
    user_store.set_user_store(users)
    lifecycle.set_lifecycle_gate(lifecycle.LifecycleGate(reg, cache_seconds=0))

    http = httpx.AsyncClient()
    embedder = deps._build_embedder(http)
    entries: list[CollectionEntry] = []
    derived_stores = None
    for cid in CORPUS:
        vs, ti = InMemoryVectorStore(), InMemoryTextIndex()
        vchunks, tchunks = chunks_for(cid)
        if vchunks:
            await vs.upsert(vchunks)
        if tchunks:
            await ti.index(tchunks)
        shared = cid == DERIVED
        if shared:
            derived_stores = (vs, ti)
        entries.append(CollectionEntry(
            id=cid, label=cid if shared else f"Label of {cid}", collection=cid if shared else f"phys_{cid}",
            model="golden-model", dim=DIM, chunk_method="fixed", chunk_size=200, chunk_overlap=20,
            chunk_params={}, is_shared_surface=shared, retriever=HybridRetriever(vs, ti, embedder),
            vector_store=vs, text_index=ti, owner="" if shared else OWNERS[cid]))
    llm = deps._build_llm(http)

    app.state.embedder = embedder
    app.state.vector_store, app.state.text_index = derived_stores
    app.state.graph_store = InMemoryGraphStore() if settings.graph_backend == "memory" else None
    app.state.generator = RagGenerator(llm, max_context_chars=settings.llm_max_context_chars) if llm else None
    app.state.reranker = deps._build_reranker(http)
    app.state.doi_enricher = deps._build_doi_enricher(http)
    app.state.job_store = make_job_store(settings.job_store_backend, settings.job_store_path)
    app.state.tenant_quota = TenantQuota(0)
    app.state.collections = CollectionRegistry(entries, default_id=DERIVED)
    app.state.http_client = http
    app.state.model_registry = ModelRegistry([], {}, allowlist=list(settings.model_url_allowlist))

    recorded: list[dict[str, Any]] = []
    transport = ASGITransport(app=app, raise_app_exceptions=False)
    async with AsyncClient(transport=transport, base_url="http://test") as client:
        for case in cases():
            headers: dict[str, str] = {}
            who = case["who"]
            if who is not None:
                headers["X-API-Key"] = KEYS.get(who, "gk-not-a-key")
            resp = await client.get(case["path"], headers=headers)
            recorded.append({**case, "config": name, "status": resp.status_code,
                             "response": resp.text})
    await http.aclose()
    return recorded


async def main(out_dir: str) -> None:
    os.makedirs(out_dir, exist_ok=True)
    for n in ("registry.db", "acl.db", "jobs.db"):
        p = os.path.join(out_dir, n)
        if os.path.exists(p):
            os.unlink(p)

    server = ThreadingHTTPServer(("127.0.0.1", 0), Stub)
    port = server.server_address[1]
    threading.Thread(target=server.serve_forever, daemon=True).start()

    # ---- the state, written by the Python stores ---------------------------
    reg = SqliteCollectionStore(os.path.join(out_dir, "registry.db"))
    acl = SqliteGroupStore(os.path.join(out_dir, "acl.db"))
    users = user_store.SqliteUserStore(os.path.join(out_dir, "acl.db"))
    for cid, owner in OWNERS.items():
        await reg.put(CollectionSpec(
            id=cid, label=f"Label of {cid}", owner=owner, collection=f"phys_{cid}", embedding_api="sidecar",
            embedding_model="golden-model", embedding_model_dim=DIM, chunk_method="fixed",
            chunk_size=200, chunk_overlap=20))
        await acl.grant(cid, "user", owner, "owner", granted_by=owner)
    await acl.grant("pub", "group", "public", "read", granted_by="alice")
    await acl.grant("team", "user", "carol", "read", granted_by="alice")
    await acl.grant("empty", "user", "alice", "read", granted_by="dave")
    await acl.grant(DERIVED, "user", "legacy:admin", "owner", granted_by="system:backfill")
    await acl.grant(DERIVED, "group", "public", "read", granted_by="system:backfill")
    await users.create_service_account("svc-bot", created_by="root", purpose="golden")
    make_job_store("sqlite", os.path.join(out_dir, "jobs.db"))

    envs = environments(port, out_dir)
    recorded: list[dict[str, Any]] = []
    for name, env in envs.items():
        recorded.extend(await run_config(name, env, out_dir))
    server.shutdown()

    for n in ("registry.db", "acl.db", "jobs.db"):
        checkpoint(os.path.join(out_dir, n))
    # The settings are stored with the stub address and the output directory
    # as placeholders; the Go test substitutes its own.
    def placeholders(env: dict[str, str]) -> dict[str, str]:
        return {k: v.replace(f"127.0.0.1:{port}", "127.0.0.1:{stub}").replace(out_dir, "{dir}")
                for k, v in env.items()}

    golden = {
        "derived": DERIVED, "keys": KEYS, "stub_port": port,
        "corpus": {cid: {t: list(n) for t, n in m.items()} for cid, m in CORPUS.items()},
        "physical": {cid: (cid if cid == DERIVED else f"phys_{cid}") for cid in CORPUS},
        "configs": {n: placeholders(e) for n, e in envs.items()},
        "cases": recorded,
    }
    with open(os.path.join(out_dir, "golden.json"), "w") as f:
        json.dump(golden, f, indent=1, sort_keys=False)
        f.write("\n")
    print(f"wrote {len(recorded)} cases to {out_dir}", file=sys.stderr)


if __name__ == "__main__":
    asyncio.run(main(sys.argv[1]))
