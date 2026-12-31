"""QDRANT_SEARCH_HNSW_EF: the query-time HNSW search depth of every vector search.

Unset must leave ``query_points`` exactly as it was (no ``search_params`` key at
all); set sends ``SearchParams(hnsw_ef=N)``. The setting is an integer in
1..QDRANT_SEARCH_HNSW_EF_MAX, an empty string meaning unset. Both API-side store
builders carry it. No real Qdrant: the client is a fake.
"""
from __future__ import annotations

import asyncio
from types import SimpleNamespace
from typing import Any

import pytest

pytest.importorskip("qdrant_client")

from qdrant_client.models import SearchParams  # noqa: E402

from ragstack.config import QDRANT_SEARCH_HNSW_EF_MAX, Settings  # noqa: E402
from ragstack.stores.qdrant import _SEARCH_HNSW_EF_MAX, QdrantVectorStore  # noqa: E402

DEAD = "http://127.0.0.1:1"


class _FakeClient:
    """Records every vector-query call; answers with no points."""

    def __init__(self) -> None:
        self.query_calls: list[dict[str, Any]] = []

    async def query_points(self, **kwargs: Any) -> Any:
        self.query_calls.append(kwargs)
        return SimpleNamespace(points=[])


def _store(**kw: Any) -> tuple[QdrantVectorStore, _FakeClient]:
    s = QdrantVectorStore(url=DEAD, collection="c", vector_size=4, **kw)
    client = _FakeClient()
    s._client = client  # type: ignore[assignment]  # no network
    return s, client


def _search(s: QdrantVectorStore, filters: dict[str, Any] | None = None) -> None:
    # These tests pin the search params, not the scope: unscoped=True.
    asyncio.run(s.search([0.1, 0.2, 0.3, 0.4], top_k=3, filters=filters, unscoped=True))


# --------------------------------------------------------------------------- #
# the store
# --------------------------------------------------------------------------- #

@pytest.mark.parametrize("filters", [None, {"doc_id": "d1"}, {"tenant_id": "t"}])
def test_unset_sends_no_search_params(filters) -> None:
    s, client = _store()
    assert s.search_hnsw_ef is None
    _search(s, filters)
    [call] = client.query_calls
    # Byte-for-byte the pre-setting call: the same keys, nothing more.
    assert "search_params" not in call
    assert set(call) == {"collection_name", "query", "limit", "query_filter", "with_payload"}


@pytest.mark.parametrize("filters", [None, {"doc_id": "d1"}, {"tenant_id": "t"}])
@pytest.mark.parametrize("ef", [1, 128, 512, 4096])
def test_set_sends_search_params_on_every_vector_query(filters, ef) -> None:
    s, client = _store(search_hnsw_ef=ef)
    assert s.search_hnsw_ef == ef
    _search(s, filters)
    _search(s, filters)  # every call, not just the first
    assert len(client.query_calls) == 2
    for call in client.query_calls:
        assert call["search_params"] == SearchParams(hnsw_ef=ef)
        # Only hnsw_ef: no quantization / exact params ride along.
        assert call["search_params"].model_dump(exclude_unset=True) == {"hnsw_ef": ef}
        assert call["limit"] == 3 and call["collection_name"] == "c"


@pytest.mark.parametrize("bad", [0, -1, 4097, 100_000, True, 12.5, "128"])
def test_store_refuses_out_of_range_or_non_int(bad) -> None:
    with pytest.raises(ValueError, match="search_hnsw_ef"):
        QdrantVectorStore(url=DEAD, collection="c", vector_size=4, search_hnsw_ef=bad)


def test_bounds_agree() -> None:
    assert QDRANT_SEARCH_HNSW_EF_MAX == _SEARCH_HNSW_EF_MAX == 4096


# --------------------------------------------------------------------------- #
# the setting
# --------------------------------------------------------------------------- #

def test_setting_defaults_to_unset(monkeypatch) -> None:
    monkeypatch.delenv("QDRANT_SEARCH_HNSW_EF", raising=False)
    assert Settings().qdrant_search_hnsw_ef is None


@pytest.mark.parametrize("raw", ["", " ", "\t"])
def test_empty_setting_is_unset(monkeypatch, raw) -> None:
    monkeypatch.setenv("QDRANT_SEARCH_HNSW_EF", raw)
    assert Settings().qdrant_search_hnsw_ef is None


@pytest.mark.parametrize(("raw", "want"), [("1", 1), ("128", 128), ("512", 512), ("4096", 4096)])
def test_setting_accepts_the_range(monkeypatch, raw, want) -> None:
    monkeypatch.setenv("QDRANT_SEARCH_HNSW_EF", raw)
    assert Settings().qdrant_search_hnsw_ef == want


@pytest.mark.parametrize(
    ("raw", "want"),
    [("1", 1), ("64", 64), ("128", 128), ("512", 512), ("1_024", 1024), ("+256", 256), ("4096", 4096)],
)
def test_setting_accepts_every_string_the_ctl_rule_accepts(monkeypatch, raw, want) -> None:
    # The accept list of go/internal/ctl/settings (TestQdrantSearchHNSWEF...):
    # a value `env set` lets through must never stop the API from booting.
    monkeypatch.setenv("QDRANT_SEARCH_HNSW_EF", raw)
    assert Settings().qdrant_search_hnsw_ef == want


@pytest.mark.parametrize("bad", ["0", "-1", "-128", "4097", "100000"])
def test_setting_refuses_out_of_range_naming_the_key(monkeypatch, bad) -> None:
    monkeypatch.setenv("QDRANT_SEARCH_HNSW_EF", bad)
    with pytest.raises(ValueError) as e:
        Settings()
    assert "QDRANT_SEARCH_HNSW_EF" in str(e.value)
    assert "1..4096" in str(e.value)


@pytest.mark.parametrize("bad", ["12.5", "x", "128ms", "1e3"])
def test_setting_refuses_non_integer(monkeypatch, bad) -> None:
    monkeypatch.setenv("QDRANT_SEARCH_HNSW_EF", bad)
    with pytest.raises(ValueError) as e:
        Settings()
    assert "qdrant_search_hnsw_ef" in str(e.value)


# --------------------------------------------------------------------------- #
# wiring: both API-side builders
# --------------------------------------------------------------------------- #

def _qdrant_settings(monkeypatch, ef: int | None):
    from ragstack.api import deps

    monkeypatch.setattr(deps.settings, "vector_backend", "qdrant")
    monkeypatch.setattr(deps.settings, "qdrant_url", DEAD)
    monkeypatch.setattr(deps.settings, "qdrant_collection_routes", {})
    monkeypatch.setattr(deps.settings, "qdrant_search_hnsw_ef", ef)
    return deps


@pytest.mark.parametrize("ef", [None, 256])
def test_api_default_collection_store_carries_the_setting(monkeypatch, ef) -> None:
    deps = _qdrant_settings(monkeypatch, ef)
    vs = deps._build_vector_store()
    assert isinstance(vs, QdrantVectorStore)
    assert vs.search_hnsw_ef == ef


@pytest.mark.parametrize("ef", [None, 256])
def test_api_registry_collection_store_carries_the_setting(monkeypatch, ef) -> None:
    """``_vector_store_for`` builds every non-default collection's store
    (registry entries, routed/shared collections, POST /v1/collections)."""
    deps = _qdrant_settings(monkeypatch, ef)
    vs = deps._vector_store_for("phys_x", dim=4)
    assert isinstance(vs, QdrantVectorStore)
    assert vs.search_hnsw_ef == ef


def test_routed_collection_store_carries_the_setting(monkeypatch) -> None:
    deps = _qdrant_settings(monkeypatch, 512)
    monkeypatch.setattr(deps.settings, "qdrant_collection_routes", {"phys_x": "http://127.0.0.1:2"})
    vs = deps._vector_store_for("phys_x", dim=4)
    assert isinstance(vs, QdrantVectorStore)
    assert vs._url == "http://127.0.0.1:2"
    assert vs.search_hnsw_ef == 512
