"""Generate the request-path dependency verdict sequences from the PYTHON API.

The Go test ``TestHealthRecordsGolden`` (go/internal/tenantapi/app) replays
every sequence against the Go handlers and compares each step's status code
and, for GET /v1/health/deep, the overall ``status`` and every check's
``name``, ``ok``, ``state`` and ``detail`` with what the Python routes
answered here.

Each sequence takes one dependency (reranker, embedder, vector, text, llm)
through an outage and a recovery, with real calls (POST /v1/retrieve; POST
/v1/query for the LLM) and deep-health reads in between, on a clock the
generator moves (``dependency_health._clock``; the Go test sets the same
offsets on its own clock):

    t=0    health                     (every probe runs, all up)
    (a) t=11  X down; real call; health
    (b) t=12  X up;   real call; health
    (c) t=13  X down; real call; t=14 X up; t=15 health; t=25 health
    (d) t=40  health (fresh probes, all up); t=41 X down; real call; health

The dependencies are one stub HTTP server on 127.0.0.1 (an ephemeral port):
``/ce`` the crossencoder sidecar (POST /rerank, GET /ready), ``/emb`` the
embedding sidecar (POST /embed, GET /ready), ``/llm`` an OpenAI-style LLM
(POST /v1/chat/completions, GET /v1/models). A dependency that is "down"
answers HTTP 500 with ``{}`` on every path of its prefix. The stores are
in-memory; a "down" store raises StoreUnavailable(kind="unreachable") from
search and from its healthcheck.

The collections, grants and principals are gen_admin_golden.py's (its
databases are read from OUT_DIR and copied, never written).

Usage (from the repository root, in a clean environment)::

    env -i PATH=/usr/bin:/bin HOME="$(mktemp -d)" PYTHONPATH=python \\
        /rag/envs/ragstack/bin/python \\
        go/internal/tenantapi/app/testdata/gen_health_records_golden.py \\
        go/internal/tenantapi/app/testdata/admin
"""
from __future__ import annotations

import asyncio
import importlib.util
import json
import os
import shutil
import sys
import tempfile
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from typing import Any

sys.dont_write_bytecode = True  # no __pycache__ beside the fixtures
HERE = os.path.dirname(os.path.abspath(__file__))
_spec = importlib.util.spec_from_file_location("gen_admin_golden", os.path.join(HERE, "gen_admin_golden.py"))
A = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(A)  # type: ignore[union-attr]

import httpx  # noqa: E402
from httpx import ASGITransport, AsyncClient  # noqa: E402

from ragstack import acl_store, user_store  # noqa: E402
from ragstack.api import deps, lifecycle  # noqa: E402
from ragstack.api.collections import CollectionEntry, CollectionRegistry  # noqa: E402
from ragstack.api.main import app  # noqa: E402
from ragstack.api.model_registry import ModelRegistry  # noqa: E402
from ragstack.api.security import reset_disabled_cache, reset_role_cache  # noqa: E402
from ragstack.collection_store import SqliteCollectionStore  # noqa: E402
from ragstack.config import settings  # noqa: E402
from ragstack.group_store import SqliteGroupStore  # noqa: E402
from ragstack.identity import factory as identity_factory  # noqa: E402
from ragstack.jobstore import make_job_store  # noqa: E402
from ragstack.llm import RagGenerator  # noqa: E402
from ragstack.observability.dependencies import dependency_health  # noqa: E402
from ragstack.quota import TenantQuota  # noqa: E402
from ragstack.retrieval.retriever import HybridRetriever  # noqa: E402
from ragstack.stores import InMemoryTextIndex, InMemoryVectorStore  # noqa: E402
from ragstack.stores.errors import StoreUnavailable  # noqa: E402

DERIVED = A.DERIVED
DOWN: set[str] = set()  # "ce", "emb", "llm", "vector", "text"
DEP_SWITCH = {"reranker": "ce", "embedder": "emb", "llm": "llm", "vector": "vector", "text": "text"}
RETRIEVE = {"collection": DERIVED, "query": "text public", "top_k": 3}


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

    def _route(self, method: str, body: Any) -> tuple[int, Any]:
        p = self.path.split("?", 1)[0]
        prefix = p.split("/")[1] if p.count("/") >= 1 else ""
        if prefix in DOWN:
            return 500, {}
        if method == "GET" and p in ("/ce/ready", "/emb/ready"):
            return 200, {"status": "ready"}
        if method == "GET" and p == "/llm/v1/models":
            return 200, {"object": "list", "data": [{"id": "golden-llm", "object": "model"}]}
        if method == "POST" and p == "/ce/rerank":
            n = int(body.get("top_k") or len(body.get("documents") or []))
            return 200, {"scores": [1.0 - 0.1 * i for i in range(n)], "indices": list(range(n))}
        if method == "POST" and p == "/emb/embed":
            return 200, {"embeddings": [[0.1, 0.2, 0.3, 0.4] for _ in body.get("texts") or []]}
        if method == "POST" and p == "/llm/v1/chat/completions":
            return 200, {"id": "stub", "object": "chat.completion", "model": "golden-llm",
                         "choices": [{"index": 0, "finish_reason": "stop",
                                      "message": {"role": "assistant", "content": "stub answer"}}]}
        return 404, {"detail": "Not Found"}

    def do_GET(self) -> None:  # noqa: N802
        self._answer(*self._route("GET", None))

    def do_POST(self) -> None:  # noqa: N802
        n = int(self.headers.get("Content-Length") or 0)
        try:
            body = json.loads(self.rfile.read(n) or b"{}")
        except ValueError:
            body = {}
        self._answer(*self._route("POST", body if isinstance(body, dict) else {}))


class Vectors(InMemoryVectorStore):
    async def search(self, *a: Any, **k: Any):
        if "vector" in DOWN:
            raise StoreUnavailable("qdrant", "stub outage", kind="unreachable")
        return await super().search(*a, **k)

    async def healthcheck(self) -> None:
        if "vector" in DOWN:
            raise StoreUnavailable("qdrant", "stub outage", kind="unreachable")


class Texts(InMemoryTextIndex):
    async def search(self, *a: Any, **k: Any):
        if "text" in DOWN:
            raise StoreUnavailable("elasticsearch", "stub outage", kind="unreachable")
        return await super().search(*a, **k)

    async def healthcheck(self) -> None:
        if "text" in DOWN:
            raise StoreUnavailable("elasticsearch", "stub outage", kind="unreachable")


def environment(port: int) -> dict[str, str]:
    stub = f"127.0.0.1:{port}"
    return {
        "API_KEYS": json.dumps(list(A.TENANTS)),
        "API_KEY_TENANTS": json.dumps(A.TENANTS),
        "API_KEY_ROLES": json.dumps(A.ROLES),
        "IDENTITY_PROVIDER": "none",
        "QDRANT_COLLECTION_EXPLICIT": DERIVED,
        "COLLECTION_STORE_BACKEND": "sqlite",
        "USER_STORE_BACKEND": "sqlite",
        "VECTOR_BACKEND": "qdrant",
        "TEXT_BACKEND": "elasticsearch",
        "TENANT_MAX_CONCURRENCY": "0",
        "QDRANT_URL": f"http://{stub}/qd",
        "ELASTICSEARCH_URL": f"http://{stub}/es",
        "EMBEDDING_API": "sidecar",
        "EMBEDDING_SIDECAR_URL": f"http://{stub}/emb",
        "EMBEDDING_MODEL_DIM": str(A.DIM),
        "RERANK_ENABLED": "true",
        "RERANKER_PROVIDER": "sidecar",
        "RERANKER_MODEL": "golden-ce",
        "CROSSENCODER_SIDECAR_URL": f"http://{stub}/ce",
        "LLM_ENDPOINT": f"http://{stub}/llm",
        "LLM_MODEL": "golden-llm",
        "GRAPH_BACKEND": "disabled",
        "JOB_STORE_BACKEND": "memory",
        "DOI_ENRICHMENT_ENABLED": "false",
        "REQUIRE_DURABLE_BACKENDS": "false",
        "LOG_LEVEL": "CRITICAL",
    }


def sequence(dep: str) -> list[dict[str, Any]]:
    call = {"op": "call", "path": "/v1/query" if dep == "llm" else "/v1/retrieve"}
    sw = DEP_SWITCH[dep]

    def at(t: float) -> dict[str, Any]:
        return {"op": "clock", "t": t}

    health = {"op": "health"}
    down, up = {"op": "down", "dep": sw}, {"op": "up", "dep": sw}
    return [
        at(0), health,
        at(11), down, call, health,                      # (a)
        at(12), up, call, health,                        # (b)
        at(13), down, call, at(14), up, at(15), health,  # (c)
        at(25), health,
        at(40), health, at(41), down, call, health, up,  # (d)
    ]


async def run(out_dir: str, port: int) -> tuple[dict[str, str], list[dict[str, Any]]]:
    work = tempfile.mkdtemp()
    for n in ("registry.db", "acl.db"):
        shutil.copy(os.path.join(out_dir, n), os.path.join(work, n))
    env = environment(port)
    A.apply_settings(env)
    identity_factory.reset_identity_provider()
    reset_disabled_cache()
    reset_role_cache()

    reg = SqliteCollectionStore(os.path.join(work, "registry.db"))
    acl_store.set_acl_store(SqliteGroupStore(os.path.join(work, "acl.db")))
    user_store.set_user_store(user_store.SqliteUserStore(os.path.join(work, "acl.db")))
    lifecycle.set_lifecycle_gate(lifecycle.LifecycleGate(reg, cache_seconds=0))

    http = httpx.AsyncClient()
    embedder = deps._build_embedder(http)
    entries: list[CollectionEntry] = []
    derived_stores = None
    for cid in A.CORPUS:
        vs, ti = Vectors(), Texts()
        vchunks, tchunks = A.chunks_for(cid)
        if vchunks:
            await vs.upsert(vchunks)
        if tchunks:
            await ti.index(tchunks)
        shared = cid == DERIVED
        if shared:
            derived_stores = (vs, ti)
        entries.append(CollectionEntry(
            id=cid, label=cid if shared else f"Label of {cid}", collection=cid if shared else f"phys_{cid}",
            model="golden-model", dim=A.DIM, chunk_method="fixed", chunk_size=200, chunk_overlap=20,
            chunk_params={}, is_shared_surface=shared, retriever=HybridRetriever(vs, ti, embedder),
            vector_store=vs, text_index=ti, owner="" if shared else A.OWNERS[cid]))
    llm = deps._build_llm(http)
    app.state.embedder = embedder
    app.state.vector_store, app.state.text_index = derived_stores
    app.state.graph_store = None
    app.state.generator = RagGenerator(llm, max_context_chars=settings.llm_max_context_chars) if llm else None
    app.state.rewriters = deps._build_rewriters(llm)
    app.state.reranker = deps._build_reranker(http)
    app.state.prompt_templates = deps.load_prompt_templates("")
    app.state.doi_enricher = None
    app.state.job_store = make_job_store("memory", None)
    app.state.tenant_quota = TenantQuota(0)
    app.state.collections = CollectionRegistry(entries, default_id=DERIVED)
    app.state.http_client = http
    app.state.model_registry = ModelRegistry([], {}, allowlist=[])

    clock = [1000.0]
    dependency_health._clock = lambda: clock[0]  # noqa: SLF001
    out: list[dict[str, Any]] = []
    headers = {"X-API-Key": A.KEYS["admin"]}
    transport = ASGITransport(app=app, raise_app_exceptions=False)
    async with AsyncClient(transport=transport, base_url="http://test") as client:
        for dep in DEP_SWITCH:
            dependency_health.reset()
            DOWN.clear()
            steps = sequence(dep)
            results: list[dict[str, Any]] = []
            for i, step in enumerate(steps):
                op = step["op"]
                if op == "clock":
                    clock[0] = 1000.0 + step["t"]
                elif op == "down":
                    DOWN.add(step["dep"])
                elif op == "up":
                    DOWN.discard(step["dep"])
                elif op == "call":
                    resp = await client.post(step["path"], json=RETRIEVE, headers=headers)
                    body: Any = None
                    try:
                        body = resp.json()
                    except ValueError:
                        pass
                    degraded = [d.get("component") for d in (body or {}).get("degraded") or []] \
                        if isinstance(body, dict) else None
                    results.append({"step": i, "status": resp.status_code, "degraded": degraded,
                                    "sources": len(body.get("sources") or []) if isinstance(body, dict) else None})
                elif op == "health":
                    resp = await client.get("/v1/health/deep", headers=headers)
                    results.append({"step": i, "status": resp.status_code, "response": resp.text})
            out.append({"dep": dep, "steps": steps, "results": results})
    await http.aclose()
    shutil.rmtree(work, ignore_errors=True)
    return env, out


async def main(out_dir: str) -> None:
    server = ThreadingHTTPServer(("127.0.0.1", 0), Stub)
    port = server.server_address[1]
    threading.Thread(target=server.serve_forever, daemon=True).start()
    env, seqs = await run(out_dir, port)
    server.shutdown()
    golden = {
        "stub_port": port,
        "config": {k: v.replace(f"127.0.0.1:{port}", "127.0.0.1:{stub}") for k, v in env.items()},
        "retrieve": RETRIEVE,
        "sequences": seqs,
    }
    with open(os.path.join(out_dir, "health_records.json"), "w") as f:
        json.dump(golden, f, indent=1)
        f.write("\n")
    print(f"wrote {len(seqs)} sequences to {out_dir}/health_records.json", file=sys.stderr)


if __name__ == "__main__":
    asyncio.run(main(sys.argv[1]))
