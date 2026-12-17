"""The embedding input policy at the HTTP surface: the query-time length guard
(400 ``embedding_input_too_long`` under ``refuse``; a ``degraded`` notice under
``warn``), tenant vs collection level, normalisation before the count, and the
effective values on ``GET /v1/config`` and ``GET /v1/collections``. In-process
app, stub retriever — no network."""
from __future__ import annotations

import json
from pathlib import Path

import jsonschema
import pytest

from ragstack.api import security
from ragstack.api.main import app
from ragstack.api.security import ROLE_ADMIN, ROLE_USER
from ragstack.config import settings
from ragstack.embed_input import EmbedInputPolicy
from ragstack.models import Chunk, ScoredChunk

pytestmark = pytest.mark.asyncio

_SCHEMAS = Path(__file__).resolve().parents[3] / "contracts" / "schemas"
PATHS = [("/v1/retrieve", "retrieve_response.json"), ("/v1/query", "query_response.json")]


def _schema(name: str) -> dict:
    return json.loads((_SCHEMAS / name).read_text())


def _validate(body: dict, name: str) -> None:
    from referencing import Registry, Resource

    registry = Registry().with_resources(
        (s, Resource.from_contents(_schema(s)))
        for s in ("source.json", "degraded_entry.json", "collection_info.json", name)
    )
    jsonschema.Draft202012Validator(_schema(name), registry=registry).validate(body)


class _RecordingRetriever:
    def __init__(self) -> None:
        self.queries: list[tuple[str, str]] = []

    async def retrieve(self, query, top_k=5, filters=None, use_graph=True,
                       mode="hybrid", tenant_id=None):
        self.queries.append((query, mode))
        return [ScoredChunk(chunk=Chunk(id="c0", doc_id="d", content="t"), score=1.0)]


@pytest.fixture
def retriever(client):
    prev = app.state.retriever
    app.state.retriever = _RecordingRetriever()
    try:
        yield app.state.retriever
    finally:
        app.state.retriever = prev


@pytest.fixture
def guard(monkeypatch):
    def _set(limit: int, overflow: str, normalize: list[str] | None = None) -> None:
        monkeypatch.setattr(settings, "embedding_max_input_chars", limit)
        monkeypatch.setattr(settings, "embedding_input_overflow", overflow)
        monkeypatch.setattr(settings, "embedding_input_normalize", normalize or [])
    return _set


def _entry():
    return app.state.collections.resolve(None)


@pytest.mark.parametrize("path,schema", PATHS)
async def test_off_by_default_is_unchanged(client, retriever, path, schema):
    body = (await client.post(path, json={"query": "x" * 10_000})).json()
    assert "degraded" not in body
    assert retriever.queries == [("x" * 10_000, "hybrid")]


@pytest.mark.parametrize("path,schema", PATHS)
async def test_refuse_is_a_400_with_the_reason_code(client, retriever, guard, path, schema):
    guard(5, "refuse")
    resp = await client.post(path, json={"query": "abc def gh"})  # 8 non-whitespace
    assert resp.status_code == 400, resp.text
    body = resp.json()
    assert body["reason"] == "embedding_input_too_long"
    assert "8 non-whitespace characters" in body["detail"] and "is 5" in body["detail"]
    jsonschema.validate(body, _schema("error.json"))
    assert retriever.queries == []  # nothing embedded or retrieved


@pytest.mark.parametrize("path,schema", PATHS)
async def test_warn_proceeds_unchanged_with_a_degraded_notice(
    client, retriever, guard, path, schema,
):
    guard(5, "warn")
    query = "abc def gh"
    resp = await client.post(path, json={"query": query})
    assert resp.status_code == 200
    body = resp.json()
    (entry,) = body["degraded"]
    assert entry["component"] == "embedding"
    assert entry["reason"].startswith("embedding_input_too_long: chars=8 limit=5;")
    assert retriever.queries == [(query, "hybrid")]  # not cut by ragstack
    _validate(body, schema)


async def test_at_the_limit_and_whitespace_do_not_count(client, retriever, guard):
    guard(5, "refuse")
    resp = await client.post("/v1/retrieve", json={"query": " a b\tc\nd e "})
    assert resp.status_code == 200 and "degraded" not in resp.json()


async def test_bm25_mode_embeds_nothing_and_is_not_checked(client, retriever, guard):
    guard(5, "refuse")
    resp = await client.post("/v1/retrieve",
                             json={"query": "abcdefghij", "retrieval_mode": "bm25"})
    assert resp.status_code == 200
    assert "degraded" not in resp.json()


async def test_collection_level_policy_wins_over_the_tenant(client, retriever, guard,
                                                             monkeypatch):
    guard(0, "warn")  # tenant: off
    monkeypatch.setattr(_entry(), "input_policy", EmbedInputPolicy(max_chars=3,
                                                                   overflow="refuse"))
    resp = await client.post("/v1/retrieve", json={"query": "abcd"})
    assert resp.status_code == 400 and resp.json()["reason"] == "embedding_input_too_long"
    # and the other way round: tenant refuses, the collection turned it off
    guard(3, "refuse")
    monkeypatch.setattr(_entry(), "input_policy", EmbedInputPolicy())
    assert (await client.post("/v1/retrieve", json={"query": "abcd"})).status_code == 200


async def test_the_count_is_taken_after_normalisation(client, retriever, guard):
    # "ß" upper-cases to "SS": 3 characters as sent become 6 as embedded.
    guard(5, "warn", normalize=["strip_whitespace", "uppercase"])
    body = (await client.post("/v1/retrieve", json={"query": "ß ß ß"})).json()
    assert body["degraded"][0]["reason"].startswith("embedding_input_too_long: chars=6 limit=5")
    # the caller's query reaches the retriever unchanged (the embedder
    # normalises what it sends; the BM25 leg sees the original text)
    assert retriever.queries == [("ß ß ß", "hybrid")]


# --------------------------------------------------------------------------- #
# Visibility
# --------------------------------------------------------------------------- #
def _admin(monkeypatch):
    monkeypatch.setattr(security.settings, "api_keys", ["adm", "usr"])
    monkeypatch.setattr(security.settings, "api_key_roles", {"adm": ROLE_ADMIN, "usr": ROLE_USER})
    monkeypatch.setattr(security.settings, "default_role", ROLE_USER)
    return {"X-API-Key": "adm"}


async def test_config_shows_the_tenant_policy(client, monkeypatch):
    headers = _admin(monkeypatch)
    monkeypatch.setattr(settings, "embedding_api", "openai")
    monkeypatch.setattr(settings, "embedding_extra_body", {"modality": "codon"})
    monkeypatch.setattr(settings, "embedding_input_normalize", ["strip_whitespace"])
    monkeypatch.setattr(settings, "embedding_max_input_chars", 1000)
    monkeypatch.setattr(settings, "embedding_input_overflow", "refuse")
    body = (await client.get("/v1/config", headers=headers)).json()
    assert body["embedding_extra_body"] == {"modality": "codon"}
    assert body["embedding_input_normalize"] == ["strip_whitespace"]
    assert body["embedding_max_input_chars"] == 1000
    assert body["embedding_input_overflow"] == "refuse"
    jsonschema.validate({k: v for k, v in body.items() if k != "doi_enrichment_enabled"},
                        _schema("config_response.json"))


async def test_collection_listing_shows_the_effective_policy(client, monkeypatch):
    monkeypatch.setattr(settings, "embedding_api", "openai")
    monkeypatch.setattr(settings, "embedding_extra_body", {"modality": "codon"})
    body = (await client.get("/v1/collections")).json()
    (info,) = body["collections"]
    assert info["embedding_extra_body"] == {"modality": "codon"}  # inherited
    assert info["embedding_input_normalize"] == [] and info["embedding_max_input_chars"] == 0
    assert info["embedding_input_overflow"] == "warn"
    jsonschema.validate(info, _schema("collection_info.json"))

    monkeypatch.setattr(_entry(), "input_policy", EmbedInputPolicy(
        extra_body={"modality": "aminoacid"}, normalize=("uppercase",), max_chars=7,
        overflow="refuse"))
    (info,) = (await client.get("/v1/collections")).json()["collections"]
    assert info["embedding_extra_body"] == {"modality": "aminoacid"}
    assert info["embedding_input_normalize"] == ["uppercase"]
    assert info["embedding_max_input_chars"] == 7 and info["embedding_input_overflow"] == "refuse"


async def test_config_shows_the_effective_extra_body_under_a_sidecar_tenant(client, monkeypatch):
    """EMBEDDING_API=sidecar ignores the extra body; /v1/config shows what is
    really sent ({}), not the raw setting."""
    headers = _admin(monkeypatch)
    monkeypatch.setattr(settings, "embedding_api", "sidecar")
    monkeypatch.setattr(settings, "embedding_extra_body", {"modality": "codon"})
    body = (await client.get("/v1/config", headers=headers)).json()
    assert body["embedding_extra_body"] == {}
    (info,) = (await client.get("/v1/collections", headers=headers)).json()["collections"]
    assert info["embedding_extra_body"] == {}


async def test_create_on_a_registered_sidecar_model_with_a_tenant_extra_body(client, monkeypatch):
    """Review fix 1: the created sidecar collection does not inherit the
    openai tenant's extra body, so the create succeeds (it used to 500)."""
    monkeypatch.setattr(security.settings, "api_keys", [])
    monkeypatch.setattr(security.settings, "default_role", ROLE_ADMIN)
    monkeypatch.setattr(settings, "embedding_api", "openai")
    monkeypatch.setattr(settings, "embedding_model", "tenant/model")
    monkeypatch.setattr(settings, "embedding_extra_body", {"modality": "codon"})
    r = await client.post("/v1/admin/models/registry", json={
        "id": "emb-side", "task": "embedding", "provider": "sidecar",
        "base_urls": ["http://localhost:9102"], "model": "BAAI/bge-base-en-v1.5", "dim": 8,
    })
    assert r.status_code == 201, r.text
    r = await client.post("/v1/collections", json={
        "embedding": "emb-side", "chunk": {"method": "fixed_token", "size": 256, "overlap": 32},
    })
    assert r.status_code == 201, r.text
    info = r.json()
    assert info["embedding_extra_body"] == {}
    entry = app.state.collections.resolve(info["id"])
    assert entry.input_policy == EmbedInputPolicy()
    jsonschema.validate(info, _schema("collection_info.json"))


async def test_create_with_an_invalid_spec_is_a_422_not_a_500(client, monkeypatch):
    """A spec the model refuses (here forced through a patched constructor)
    answers 422 with a clear detail."""
    from ragstack.api.routers import collections as collections_router

    monkeypatch.setattr(security.settings, "api_keys", [])
    monkeypatch.setattr(security.settings, "default_role", ROLE_ADMIN)

    def boom(**kw):
        raise ValueError("embedding_api 'sidecar' cannot send embedding_extra_body")

    monkeypatch.setattr(collections_router, "CollectionSpec", boom)
    r = await client.post("/v1/collections", json={
        "chunk": {"method": "fixed", "size": 256, "overlap": 32}})
    assert r.status_code == 422, r.text
    assert "invalid collection spec" in r.json()["detail"]
