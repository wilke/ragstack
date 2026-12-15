"""Reranker step 2 at the HTTP surface: ``reranker_model`` on query/retrieve
responses, the ``degraded`` texts of the fallback chain, ``rerank_required``
(400 / strict success / 503 ``rerank_unavailable``), the reranker verdict in
deep health, and the config echo. In-process app, scripted rerankers, mocked
HTTP — no network."""
from __future__ import annotations

import json
from pathlib import Path

import httpx
import jsonschema
import pytest

from ragstack.api import security
from ragstack.api.main import app
from ragstack.api.model_registry import ModelEntry
from ragstack.api.security import ROLE_ADMIN, ROLE_USER
from ragstack.config import settings
from ragstack.models import Chunk, ScoredChunk
from ragstack.observability.dependencies import dependency_health
from ragstack.scoring import scorers
from ragstack.scoring.scorers import (
    ChainReranker,
    CircuitBreaker,
    RerankerHTTPError,
    SidecarReranker,
    VllmReranker,
)

pytestmark = pytest.mark.asyncio

_SCHEMAS = Path(__file__).resolve().parents[3] / "contracts" / "schemas"
BASE = "http://router.test:8100"
MODEL = "nvidia/Nemotron-3.5-Rerank-8B-BF16"
FALLBACK = "BAAI/bge-reranker-v2-m3"
KEY = "sk-router-SECRET-do-not-leak"


def _schema(name: str) -> dict:
    return json.loads((_SCHEMAS / name).read_text())


def _validate(body: dict, name: str) -> None:
    from referencing import Registry, Resource

    registry = Registry().with_resources(
        (s, Resource.from_contents(_schema(s)))
        for s in ("source.json", "degraded_entry.json", name)
    )
    jsonschema.Draft202012Validator(_schema(name), registry=registry).validate(body)


class _StubRetriever:
    def __init__(self, n: int) -> None:
        self.chunks = [Chunk(id=f"c{i}", doc_id="d", content=f"text {i}") for i in range(n)]

    async def retrieve(self, query, top_k=5, filters=None, use_graph=True,
                       mode="hybrid", tenant_id=None):
        return [ScoredChunk(chunk=c, score=1.0 / (i + 1)) for i, c in enumerate(self.chunks)]


class _Scripted:
    """Reverses the pool, or raises the next scripted error."""

    def __init__(self, model: str | None, script=None, default=None) -> None:
        self.model = model
        self.script = list(script or [])
        self.default = default
        self.calls = 0

    async def score(self, query, candidates, top_k=None):
        self.calls += 1
        err = self.script.pop(0) if self.script else self.default
        if err is not None:
            raise err
        out = [ScoredChunk(chunk=c, score=float(i), retrieval_method="reranked")
               for i, c in enumerate(reversed(candidates))]
        return out if top_k is None else out[:top_k]


def _chain(primary, fallback, threshold=3) -> ChainReranker:
    return ChainReranker(primary, fallback, primary_id=MODEL, fallback_id=FALLBACK,
                         breaker=CircuitBreaker(threshold, 60.0), strict_max_wait=120.0)


@pytest.fixture
def _state():
    prev = (app.state.retriever, app.state.reranker)
    app.state.retriever = _StubRetriever(5)
    try:
        yield
    finally:
        app.state.retriever, app.state.reranker = prev


@pytest.fixture
def _no_sleep(monkeypatch):
    waits: list[float] = []

    async def fake(s: float) -> None:
        waits.append(s)

    monkeypatch.setattr(scorers, "_strict_sleep", fake)
    return waits


def _validate_config(body: dict) -> None:
    # `doi_enrichment_enabled` (#596) is emitted by GET /v1/config but missing
    # from config_response.json on main (pre-existing drift, not this change):
    # validate everything else.
    jsonschema.validate(
        {k: v for k, v in body.items() if k != "doi_enrichment_enabled"},
        _schema("config_response.json"),
    )


def _ids(body) -> list[str]:
    return [s["chunk_id"] for s in body["sources"]]


# --- reranker_model presence / absence ----------------------------------------


@pytest.mark.parametrize("path,schema", [("/v1/retrieve", "retrieve_response.json"),
                                         ("/v1/query", "query_response.json")])
async def test_primary_answer_names_the_primary(client, _state, path, schema):
    app.state.reranker = _chain(_Scripted(MODEL), _Scripted(FALLBACK))
    resp = await client.post(path, json={"query": "q", "top_k": 2})
    body = resp.json()
    assert resp.status_code == 200
    assert body["reranker_model"] == MODEL
    assert "degraded" not in body
    assert _ids(body) == ["c4", "c3"]
    _validate(body, schema)
    assert dependency_health.get("reranker").state == "ok"


async def test_no_rerank_means_no_field(client, _state):
    app.state.reranker = _chain(_Scripted(MODEL), _Scripted(FALLBACK))
    body = (await client.post("/v1/retrieve", json={"query": "q", "rerank": False})).json()
    assert "reranker_model" not in body
    app.state.reranker = None
    body = (await client.post("/v1/retrieve", json={"query": "q"})).json()
    assert "reranker_model" not in body
    app.state.retriever = _StubRetriever(0)  # empty pool
    app.state.reranker = _chain(_Scripted(MODEL), _Scripted(FALLBACK))
    body = (await client.post("/v1/query", json={"query": "q"})).json()
    assert "reranker_model" not in body


async def test_reranker_without_a_model_name_adds_no_field(client, _state):
    """A reranker that does not say what it is (a test double, a library
    caller's client) adds no key: byte-identical to before."""
    app.state.reranker = _Scripted(None)
    body = (await client.post("/v1/retrieve", json={"query": "q", "top_k": 2})).json()
    assert _ids(body) == ["c4", "c3"] and set(body) == {"sources"}


async def test_override_reranker_names_the_registry_model(client, _state, monkeypatch):
    from ragstack.api.routers import query as query_router

    app.state.reranker = _chain(_Scripted(MODEL), _Scripted(FALLBACK))
    monkeypatch.setattr(
        query_router, "build_reranker_for",
        lambda models, http, model_id: _Scripted("my-registry-model"),
    )
    body = (await client.post("/v1/retrieve", json={"query": "q", "reranker": "rr"})).json()
    assert body["reranker_model"] == "my-registry-model"


# --- degraded texts / dependency health ----------------------------------------


async def test_fallback_answer_is_degraded_and_names_the_fallback(client, _state):
    primary = _Scripted(MODEL, [RerankerHTTPError(503, "model_not_running", "rid-7")])
    app.state.reranker = _chain(primary, _Scripted(FALLBACK))
    resp = await client.post("/v1/retrieve", json={"query": "q", "top_k": 2})
    body = resp.json()
    assert _ids(body) == ["c4", "c3"]  # still reranked — by the fallback
    assert body["reranker_model"] == FALLBACK
    (entry,) = body["degraded"]
    assert entry["component"] == "rerank"
    assert entry["reason"].startswith("RerankerHTTPError: reranker answered HTTP 503")
    assert entry["reason"].endswith(f"; reranked by {FALLBACK}")
    assert len(entry["reason"]) <= 200
    _validate(body, "retrieve_response.json")
    v = dependency_health.get("reranker")
    assert v.state == "degraded" and FALLBACK in v.detail


async def test_long_primary_reason_is_cut_but_the_suffix_survives(client, _state):
    primary = _Scripted(MODEL, [RuntimeError("x" * 500)])
    app.state.reranker = _chain(primary, _Scripted(FALLBACK))
    body = (await client.post("/v1/retrieve", json={"query": "q"})).json()
    reason = body["degraded"][0]["reason"]
    assert len(reason) == 200 and reason.endswith(f"; reranked by {FALLBACK}")


async def test_open_breaker_text(client, _state):
    primary = _Scripted(MODEL, default=RerankerHTTPError(429, "busy"))
    app.state.reranker = _chain(primary, _Scripted(FALLBACK), threshold=1)
    await client.post("/v1/retrieve", json={"query": "q"})  # opens it
    body = (await client.post("/v1/retrieve", json={"query": "q"})).json()
    assert body["degraded"] == [{
        "component": "rerank",
        "reason": f"primary reranker skipped (circuit open); reranked by {FALLBACK}",
    }]
    assert primary.calls == 1


async def test_both_failing_is_todays_fused_order_entry(client, _state):
    primary = _Scripted(MODEL, [RerankerHTTPError(503)])
    fallback = _Scripted(FALLBACK, [RuntimeError("sidecar down")])
    app.state.reranker = _chain(primary, fallback)
    body = (await client.post("/v1/retrieve", json={"query": "q", "top_k": 3})).json()
    assert _ids(body) == ["c0", "c1", "c2"]  # fused order
    assert "reranker_model" not in body
    assert body["degraded"] == [{"component": "rerank", "reason": "RuntimeError: sidecar down"}]
    assert dependency_health.get("reranker").state == "down"


# --- rerank_required ------------------------------------------------------------


@pytest.mark.parametrize("path", ["/v1/retrieve", "/v1/query"])
async def test_rerank_required_without_a_reranker_is_400(client, _state, path):
    app.state.reranker = None
    resp = await client.post(path, json={"query": "q", "rerank_required": True})
    assert resp.status_code == 400 and "rerank_required" in resp.json()["detail"]
    app.state.reranker = _chain(_Scripted(MODEL), _Scripted(FALLBACK))
    resp = await client.post(path, json={"query": "q", "rerank_required": True, "rerank": False})
    assert resp.status_code == 400


async def test_rerank_required_success_has_no_degraded(client, _state, _no_sleep):
    primary = _Scripted(MODEL, [RerankerHTTPError(429, "busy", retry_after=5)])
    fallback = _Scripted(FALLBACK)
    app.state.reranker = _chain(primary, fallback)
    resp = await client.post("/v1/query", json={"query": "q", "top_k": 2,
                                                "rerank_required": True})
    body = resp.json()
    assert resp.status_code == 200
    assert body["reranker_model"] == MODEL and "degraded" not in body
    assert _no_sleep == [5.0] and fallback.calls == 0


@pytest.mark.parametrize("path", ["/v1/retrieve", "/v1/query"])
async def test_rerank_required_failure_is_503_rerank_unavailable(client, _state, path, _no_sleep):
    primary = _Scripted(MODEL, [RerankerHTTPError(401, "authentication_error", "rid-42")])
    fallback = _Scripted(FALLBACK)
    app.state.reranker = _chain(primary, fallback)
    resp = await client.post(path, json={"query": "q", "rerank_required": True})
    assert resp.status_code == 503
    body = resp.json()
    assert body["reason"] == "rerank_unavailable"
    assert "401" in body["detail"] and "rid-42" in body["detail"] and MODEL in body["detail"]
    assert "request_id" in body
    jsonschema.validate(body, _schema("error.json"))
    assert fallback.calls == 0 and _no_sleep == []
    assert dependency_health.get("reranker").state == "down"


async def test_rerank_required_wait_bound(client, _state, _no_sleep, monkeypatch):
    monkeypatch.setattr(settings, "reranker_strict_max_wait", 12.0)
    app.state.reranker = _Scripted(MODEL, default=RerankerHTTPError(503, "model_starting",
                                                                    retry_after=5))
    resp = await client.post("/v1/retrieve", json={"query": "q", "rerank_required": True})
    assert resp.status_code == 503 and resp.json()["reason"] == "rerank_unavailable"
    assert _no_sleep == [5.0, 5.0]  # a third 5 s wait would cross 12 s


async def test_rerank_required_bare_reranker_override(client, _state, _no_sleep, monkeypatch):
    """A per-request registry reranker is used alone in strict mode too."""
    from ragstack.api.routers import query as query_router

    app.state.reranker = None
    monkeypatch.setattr(query_router, "build_reranker_for",
                        lambda models, http, model_id: _Scripted("reg-model"))
    body = (await client.post("/v1/retrieve", json={
        "query": "q", "reranker": "rr", "rerank_required": True})).json()
    assert body["reranker_model"] == "reg-model"


async def test_requests_validate_against_the_contract():
    for name in ("query_request.json", "retrieve_request.json"):
        schema = _schema(name)
        jsonschema.validate({"query": "q", "rerank_required": True}, schema)
        with pytest.raises(jsonschema.ValidationError):
            jsonschema.validate({"query": "q", "rerank_required": "yes"}, schema)


# --- deep health / config / model status ------------------------------------------


def _admin(monkeypatch):
    monkeypatch.setattr(security.settings, "api_keys", ["adm", "usr"])
    monkeypatch.setattr(security.settings, "api_key_roles", {"adm": ROLE_ADMIN, "usr": ROLE_USER})
    monkeypatch.setattr(security.settings, "default_role", ROLE_USER)
    return {"X-API-Key": "adm"}


def _router_and_sidecar(primary_state: str, sidecar_status: int):
    def handler(request: httpx.Request) -> httpx.Response:
        if request.url.path == "/setup":
            return httpx.Response(200, json={"models": [{"backends": [{"state": primary_state}]}]})
        if request.url.path in ("/ready", "/health"):
            return httpx.Response(sidecar_status, json={"model": FALLBACK})
        raise AssertionError(str(request.url))
    return handler


@pytest.mark.parametrize("primary,sidecar,state", [
    ("running", 200, "ok"), ("starting", 200, "degraded"), ("down", 503, "down"),
])
async def test_deep_health_reports_the_chain(client, _state, monkeypatch, primary, sidecar, state):
    headers = _admin(monkeypatch)
    async with httpx.AsyncClient(transport=httpx.MockTransport(
            _router_and_sidecar(primary, sidecar))) as http:
        app.state.reranker = ChainReranker(
            VllmReranker(BASE, http, model=MODEL, api_key=KEY),
            SidecarReranker("http://sidecar.test:50052", http, model=FALLBACK),
            primary_id=MODEL, fallback_id=FALLBACK, breaker=CircuitBreaker(),
        )
        resp = await client.get("/v1/health/deep", headers=headers)
    check = next(c for c in resp.json()["checks"] if c["name"] == "reranker")
    assert check["state"] == state
    for needle in ("provider=vllm", MODEL, BASE, f"fallback={FALLBACK}", "breaker=closed",
                   "timeout=30.0s", "api_key=set"):
        assert needle in check["detail"], needle
    assert KEY not in resp.text
    jsonschema.validate(resp.json(), _schema("deep_health_response.json"))


async def test_models_status_reports_the_chain(client, _state, monkeypatch):
    headers = _admin(monkeypatch)
    monkeypatch.setattr(settings, "rerank_enabled", True)
    async with httpx.AsyncClient(transport=httpx.MockTransport(
            _router_and_sidecar("running", 200))) as http:
        prev_http = app.state.http_client
        app.state.http_client = http
        try:
            app.state.reranker = ChainReranker(
                VllmReranker(BASE, http, model=MODEL, api_key=KEY),
                SidecarReranker("http://sidecar.test:50052", http, model=FALLBACK),
                primary_id=MODEL, fallback_id=FALLBACK, breaker=CircuitBreaker(),
            )
            resp = await client.get("/v1/stats/models", headers=headers)
        finally:
            app.state.http_client = prev_http
    assert resp.status_code == 200, resp.text
    rr = next(m for m in resp.json()["models"] if m["role"] == "reranker")
    assert rr["model"] == MODEL and rr["backend"] == "vllm" and rr["reachable"]
    assert [e["url"] for e in rr["endpoints"]] == [BASE, "http://sidecar.test:50052"]
    assert "breaker=closed" in rr["note"] and KEY not in resp.text
    jsonschema.validate(resp.json(), _schema("models_status_response.json"))


async def test_config_echo_without_the_key(client, _state, monkeypatch):
    headers = _admin(monkeypatch)
    for k, v in {"reranker_provider": "vllm", "reranker_base_url": BASE,
                 "reranker_api_key": KEY, "reranker_model": MODEL}.items():
        monkeypatch.setattr(settings, k, v)
    app.state.reranker = _chain(_Scripted(MODEL), _Scripted(FALLBACK))
    resp = await client.get("/v1/config", headers=headers)
    body = resp.json()
    assert resp.status_code == 200
    assert body["reranker_provider"] == "vllm" and body["reranker_base_url"] == BASE
    assert body["reranker_auth_configured"] is True
    assert body["reranker_breaker_state"] == "closed"
    assert body["reranker_fallback_model"] == FALLBACK
    for k in ("reranker_timeout", "reranker_breaker_threshold", "reranker_breaker_cooldown",
              "reranker_strict_max_wait", "reranker_fallback"):
        assert k in body
    assert KEY not in resp.text
    _validate_config(body)


async def test_config_echo_sidecar_default(client, _state, monkeypatch):
    headers = _admin(monkeypatch)
    app.state.reranker = None
    body = (await client.get("/v1/config", headers=headers)).json()
    assert body["reranker_provider"] == "sidecar"
    assert body["reranker_breaker_state"] is None
    _validate_config(body)


async def test_registry_entry_is_one_client_not_a_chain(monkeypatch):
    from ragstack.api import deps

    entry = ModelEntry(id="rr", task="reranker", provider="vllm", base_urls=[BASE], model=MODEL)
    async with httpx.AsyncClient() as http:
        rr = deps._reranker_from_entry(entry, http)
    assert type(rr) is VllmReranker
