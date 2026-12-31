"""API-level tests for GET /v1/documents (#86) — the router path: tenant
resolution, the DocumentInfo projection, and the X-Next-Cursor pagination header.

Chunks are injected straight into the in-memory text index the ``client`` fixture
wired onto ``app.state`` (mirroring what an ingest would produce), so the test
exercises the endpoint without standing up ES.
"""
from __future__ import annotations

from typing import Any

import pytest
from httpx import ASGITransport, AsyncClient

from ragstack.api.main import app
from ragstack.api.routers.documents import LISTING_REJECTED_DETAIL
from ragstack.models import Chunk


def _chunk(doc_id: str, idx: int, tenant: str = "public") -> Chunk:
    return Chunk(
        id=f"{doc_id}:{idx}",
        doc_id=doc_id,
        content=f"c{idx}",
        metadata={
            "tenant_id": tenant,
            "chunk_index": idx,
            "source_path": f"/corpus/{doc_id}.pdf",
            "title": f"Title {doc_id}",
        },
    )


@pytest.mark.asyncio
async def test_list_documents_projects_and_counts(client) -> None:
    await app.state.text_index.index([_chunk("d1", 0), _chunk("d1", 1), _chunk("d2", 0)])
    resp = await client.get("/v1/documents")
    assert resp.status_code == 200
    body = {d["doc_id"]: d for d in resp.json()}
    assert set(body) == {"d1", "d2"}
    assert body["d1"]["source"] == "/corpus/d1.pdf"
    assert body["d1"]["metadata"]["chunk_count"] == 2
    assert body["d1"]["metadata"]["title"] == "Title d1"
    # chunk-level keys don't leak into the document record
    assert "chunk_index" not in body["d1"]["metadata"]


@pytest.mark.asyncio
async def test_list_documents_pagination_header(client) -> None:
    await app.state.text_index.index([_chunk(f"d{i}", 0) for i in range(3)])
    first = await client.get("/v1/documents", params={"limit": 2})
    assert first.status_code == 200
    assert len(first.json()) == 2
    cursor = first.headers.get("X-Next-Cursor")
    assert cursor  # more remain

    second = await client.get("/v1/documents", params={"limit": 2, "cursor": cursor})
    assert second.status_code == 200
    assert len(second.json()) == 1
    assert "X-Next-Cursor" not in second.headers  # last page


@pytest.mark.asyncio
async def test_list_documents_malformed_cursor_is_400(client) -> None:
    resp = await client.get("/v1/documents", params={"cursor": "!!!not-base64!!!"})
    assert resp.status_code == 400


# --------------------------------------------------------------------------- #
# A failed listing answers by failure kind. The real Elasticsearch adapter
# classifies the client's exception; its client is a fake that raises.
# --------------------------------------------------------------------------- #


class _RaisingES:
    def __init__(self, exc: BaseException) -> None:
        self.exc = exc

    async def search(self, **_: Any) -> dict:
        raise self.exc


def _es_listing(monkeypatch, exc: BaseException) -> None:
    pytest.importorskip("elasticsearch")
    from ragstack.stores.elasticsearch import ElasticsearchTextIndex

    ix = ElasticsearchTextIndex(url="http://es.test:9200", index="ragstack_test")
    ix._es = _RaisingES(exc)  # type: ignore[assignment]
    monkeypatch.setattr(app.state.text_index, "list_documents", ix.list_documents)


def _api_error(status: int, error_type: str = "security_exception") -> BaseException:
    from elastic_transport import ApiResponseMeta, HttpHeaders
    from elasticsearch import ApiError

    meta = ApiResponseMeta(
        status=status, http_version="1.1", headers=HttpHeaders(), duration=0.0, node=None
    )
    body = {"error": {"type": error_type, "root_cause": [{"type": error_type}]}, "status": status}
    return ApiError(message=error_type, meta=meta, body=body)


@pytest.mark.asyncio
async def test_listing_is_empty_for_an_empty_collection(client) -> None:
    resp = await client.get("/v1/documents")
    assert resp.status_code == 200
    assert resp.json() == []


@pytest.mark.asyncio
@pytest.mark.parametrize("kind", ["timeout", "unreachable", "error"])
async def test_listing_is_empty_when_the_index_is_unreachable(client, monkeypatch, kind) -> None:
    pytest.importorskip("elasticsearch")
    from elasticsearch import ConnectionError as EsConnectionError
    from elasticsearch import ConnectionTimeout

    exc = {
        "timeout": ConnectionTimeout("Connection timed out"),
        "unreachable": EsConnectionError("Connection refused"),
        "error": _api_error(503, "unavailable_shards_exception"),
    }[kind]
    _es_listing(monkeypatch, exc)
    resp = await client.get("/v1/documents")
    assert resp.status_code == 200
    assert resp.json() == []


@pytest.mark.asyncio
async def test_listing_is_empty_when_the_index_does_not_exist(client, monkeypatch) -> None:
    _es_listing(monkeypatch, _api_error(404, "index_not_found_exception"))
    resp = await client.get("/v1/documents")
    assert resp.status_code == 200
    assert resp.json() == []


@pytest.mark.asyncio
@pytest.mark.parametrize(
    ("status", "error_type"),
    [(401, "security_exception"), (403, "security_exception"),
     (404, "resource_not_found_exception"), (409, "version_conflict_engine_exception"),
     (429, "es_rejected_execution_exception")],
)
async def test_listing_is_503_when_the_index_refuses_the_request(
    client, monkeypatch, status, error_type
) -> None:
    _es_listing(monkeypatch, _api_error(status, error_type))
    resp = await client.get("/v1/documents")
    assert resp.status_code == 503
    # Fixed text: never the index name, URL or the store's own words.
    assert resp.json() == {"detail": LISTING_REJECTED_DETAIL}


async def _get_without_raising() -> Any:
    transport = ASGITransport(app=app, raise_app_exceptions=False)
    async with AsyncClient(transport=transport, base_url="http://test") as c:
        return await c.get("/v1/documents")


@pytest.mark.asyncio
async def test_listing_bad_request_is_500(client, monkeypatch) -> None:
    _es_listing(monkeypatch, _api_error(400, "search_phase_execution_exception"))
    resp = await _get_without_raising()
    assert resp.status_code == 500


@pytest.mark.asyncio
async def test_listing_parse_error_is_500(client, monkeypatch) -> None:
    async def broken(*_: Any, **__: Any) -> Any:
        raise KeyError("aggregations")

    monkeypatch.setattr(app.state.text_index, "list_documents", broken)
    resp = await _get_without_raising()
    assert resp.status_code == 500
    assert resp.json() != []
