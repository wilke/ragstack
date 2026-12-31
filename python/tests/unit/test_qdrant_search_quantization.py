"""#1078 Part A: QDRANT_SEARCH_QUANTIZATION_RESCORE / _OVERSAMPLING.

How every vector search treats a collection with quantized vectors: rescore the
candidates against the original vectors, and oversample them first. Unset (with
QDRANT_SEARCH_HNSW_EF also unset) must leave ``query_points`` exactly as it was
(no ``search_params`` key); otherwise ONE ``SearchParams`` carries ``hnsw_ef``
and/or ``quantization=QuantizationSearchParams(...)`` with only the set fields.
Both API-side store builders carry the settings. No real Qdrant: the client is
a fake.
"""
from __future__ import annotations

import asyncio
import math
from types import SimpleNamespace
from typing import Any

import pytest

pytest.importorskip("qdrant_client")

from qdrant_client.models import QuantizationSearchParams, SearchParams  # noqa: E402

from ragstack.config import (  # noqa: E402
    QDRANT_SEARCH_QUANTIZATION_OVERSAMPLING_MAX,
    QDRANT_SEARCH_QUANTIZATION_OVERSAMPLING_MIN,
    Settings,
)
from ragstack.stores.qdrant import (  # noqa: E402
    _SEARCH_OVERSAMPLING_MAX,
    _SEARCH_OVERSAMPLING_MIN,
    QdrantVectorStore,
)

DEAD = "http://127.0.0.1:1"
RESCORE = "QDRANT_SEARCH_QUANTIZATION_RESCORE"
OVERSAMPLING = "QDRANT_SEARCH_QUANTIZATION_OVERSAMPLING"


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
# the store: the exact query_points kwargs
# --------------------------------------------------------------------------- #

@pytest.mark.parametrize("filters", [None, {"doc_id": "d1"}])
def test_nothing_set_sends_no_search_params(filters) -> None:
    s, client = _store()
    assert s.search_quantization_rescore is None
    assert s.search_quantization_oversampling is None
    _search(s, filters)
    [call] = client.query_calls
    assert set(call) == {"collection_name", "query", "limit", "query_filter", "with_payload"}


def test_only_hnsw_ef_sends_no_quantization() -> None:
    s, client = _store(search_hnsw_ef=512)
    _search(s)
    [call] = client.query_calls
    assert call["search_params"] == SearchParams(hnsw_ef=512)
    assert call["search_params"].model_dump(exclude_unset=True) == {"hnsw_ef": 512}


@pytest.mark.parametrize("rescore", [True, False])
def test_only_rescore(rescore) -> None:
    s, client = _store(search_quantization_rescore=rescore)
    assert s.search_quantization_rescore is rescore
    _search(s)
    _search(s)  # every call, not just the first
    assert len(client.query_calls) == 2
    for call in client.query_calls:
        sp = call["search_params"]
        assert sp == SearchParams(quantization=QuantizationSearchParams(rescore=rescore))
        assert sp.hnsw_ef is None
        assert sp.quantization.oversampling is None
        assert sp.model_dump(exclude_unset=True) == {"quantization": {"rescore": rescore}}


def test_only_oversampling() -> None:
    s, client = _store(search_quantization_oversampling=16)
    assert s.search_quantization_oversampling == 16.0
    assert isinstance(s.search_quantization_oversampling, float)
    _search(s)
    [call] = client.query_calls
    sp = call["search_params"]
    assert sp == SearchParams(quantization=QuantizationSearchParams(oversampling=16.0))
    assert sp.hnsw_ef is None and sp.quantization.rescore is None
    assert sp.model_dump(exclude_unset=True) == {"quantization": {"oversampling": 16.0}}


@pytest.mark.parametrize("filters", [None, {"doc_id": "d1"}, {"tenant_id": "t"}])
def test_all_three(filters) -> None:
    s, client = _store(
        search_hnsw_ef=512, search_quantization_rescore=True, search_quantization_oversampling=64.0
    )
    _search(s, filters)
    [call] = client.query_calls
    sp = call["search_params"]
    assert sp == SearchParams(
        hnsw_ef=512, quantization=QuantizationSearchParams(rescore=True, oversampling=64.0)
    )
    assert sp.model_dump(exclude_unset=True) == {
        "hnsw_ef": 512,
        "quantization": {"rescore": True, "oversampling": 64.0},
    }
    assert call["limit"] == 3 and call["collection_name"] == "c"


@pytest.mark.parametrize("bad", [1, 0, 1.0, "true", ""])
def test_store_refuses_non_bool_rescore(bad) -> None:
    with pytest.raises(ValueError, match="search_quantization_rescore"):
        QdrantVectorStore(url=DEAD, collection="c", vector_size=4, search_quantization_rescore=bad)


@pytest.mark.parametrize(
    "bad", [0, 0.5, 0.999, 256.001, 1000, -1, True, False, math.nan, math.inf, -math.inf, "16"]
)
def test_store_refuses_bad_oversampling(bad) -> None:
    with pytest.raises(ValueError, match="search_quantization_oversampling"):
        QdrantVectorStore(
            url=DEAD, collection="c", vector_size=4, search_quantization_oversampling=bad
        )


@pytest.mark.parametrize("ok", [1, 1.0, 2.5, 64, 256, 256.0])
def test_store_accepts_the_oversampling_range(ok) -> None:
    s, _ = _store(search_quantization_oversampling=ok)
    assert s.search_quantization_oversampling == float(ok)


def test_bounds_agree() -> None:
    assert QDRANT_SEARCH_QUANTIZATION_OVERSAMPLING_MIN == _SEARCH_OVERSAMPLING_MIN == 1.0
    assert QDRANT_SEARCH_QUANTIZATION_OVERSAMPLING_MAX == _SEARCH_OVERSAMPLING_MAX == 256.0


# --------------------------------------------------------------------------- #
# the settings
# --------------------------------------------------------------------------- #

def test_settings_default_to_unset(monkeypatch) -> None:
    monkeypatch.delenv(RESCORE, raising=False)
    monkeypatch.delenv(OVERSAMPLING, raising=False)
    s = Settings()
    assert s.qdrant_search_quantization_rescore is None
    assert s.qdrant_search_quantization_oversampling is None


@pytest.mark.parametrize("key", [RESCORE, OVERSAMPLING])
@pytest.mark.parametrize("raw", ["", " ", "\t"])
def test_empty_setting_is_unset(monkeypatch, key, raw) -> None:
    monkeypatch.setenv(key, raw)
    assert getattr(Settings(), key.lower()) is None


@pytest.mark.parametrize(
    ("raw", "want"),
    # The accept list of go/internal/ctl/settings (TestValidatePublic...): a
    # value `env set` lets through must never stop the API from booting.
    [("true", True), ("false", False), ("1", True), ("0", False), ("yes", True), ("Off", False),
     ("TRUE", True), ("on", True), ("n", False)],
)
def test_rescore_accepts_every_string_the_ctl_rule_accepts(monkeypatch, raw, want) -> None:
    monkeypatch.setenv(RESCORE, raw)
    assert Settings().qdrant_search_quantization_rescore is want


@pytest.mark.parametrize("bad", ["maybe", "2", "rescore"])
def test_rescore_refuses_non_bool_naming_the_key(monkeypatch, bad) -> None:
    monkeypatch.setenv(RESCORE, bad)
    with pytest.raises(ValueError) as e:
        Settings()
    assert "qdrant_search_quantization_rescore" in str(e.value)


@pytest.mark.parametrize(
    ("raw", "want"),
    [("1", 1.0), ("1.0", 1.0), ("16", 16.0), ("64", 64.0), ("2.5", 2.5), ("256", 256.0),
     ("+64", 64.0), ("1_6", 16.0), ("6.4e1", 64.0), ("5.", 5.0)],
)
def test_oversampling_accepts_every_string_the_ctl_rule_accepts(monkeypatch, raw, want) -> None:
    monkeypatch.setenv(OVERSAMPLING, raw)
    assert Settings().qdrant_search_quantization_oversampling == want


@pytest.mark.parametrize("bad", ["0", "0.5", "-1", "256.5", "1000", "1e3", "nan", "NaN", "inf", "-inf"])
def test_oversampling_refuses_out_of_range_naming_the_key(monkeypatch, bad) -> None:
    monkeypatch.setenv(OVERSAMPLING, bad)
    with pytest.raises(ValueError) as e:
        Settings()
    assert OVERSAMPLING in str(e.value)
    assert "1..256" in str(e.value)


@pytest.mark.parametrize("bad", ["x", "16x", "true"])
def test_oversampling_refuses_non_number(monkeypatch, bad) -> None:
    monkeypatch.setenv(OVERSAMPLING, bad)
    with pytest.raises(ValueError) as e:
        Settings()
    assert "qdrant_search_quantization_oversampling" in str(e.value)


@pytest.mark.parametrize("bad", [True, False])
def test_oversampling_refuses_bool(bad) -> None:
    with pytest.raises(ValueError) as e:
        Settings(qdrant_search_quantization_oversampling=bad)
    assert OVERSAMPLING in str(e.value)


# --------------------------------------------------------------------------- #
# wiring: both API-side builders
# --------------------------------------------------------------------------- #

def _qdrant_settings(monkeypatch, rescore: bool | None, oversampling: float | None):
    from ragstack.api import deps

    monkeypatch.setattr(deps.settings, "vector_backend", "qdrant")
    monkeypatch.setattr(deps.settings, "qdrant_url", DEAD)
    monkeypatch.setattr(deps.settings, "qdrant_collection_routes", {})
    monkeypatch.setattr(deps.settings, "qdrant_search_quantization_rescore", rescore)
    monkeypatch.setattr(deps.settings, "qdrant_search_quantization_oversampling", oversampling)
    return deps


@pytest.mark.parametrize(("rescore", "oversampling"), [(None, None), (True, 64.0), (False, None)])
def test_api_default_collection_store_carries_the_settings(monkeypatch, rescore, oversampling) -> None:
    deps = _qdrant_settings(monkeypatch, rescore, oversampling)
    vs = deps._build_vector_store()
    assert isinstance(vs, QdrantVectorStore)
    assert vs.search_quantization_rescore is rescore
    assert vs.search_quantization_oversampling == oversampling


@pytest.mark.parametrize(("rescore", "oversampling"), [(None, None), (True, 64.0), (None, 16.0)])
def test_api_registry_collection_store_carries_the_settings(monkeypatch, rescore, oversampling) -> None:
    deps = _qdrant_settings(monkeypatch, rescore, oversampling)
    vs = deps._vector_store_for("phys_x", dim=4)
    assert isinstance(vs, QdrantVectorStore)
    assert vs.search_quantization_rescore is rescore
    assert vs.search_quantization_oversampling == oversampling


def test_routed_collection_store_carries_the_settings(monkeypatch) -> None:
    deps = _qdrant_settings(monkeypatch, True, 64.0)
    monkeypatch.setattr(deps.settings, "qdrant_collection_routes", {"phys_x": "http://127.0.0.1:2"})
    vs = deps._vector_store_for("phys_x", dim=4)
    assert isinstance(vs, QdrantVectorStore)
    assert vs._url == "http://127.0.0.1:2"
    assert vs.search_quantization_rescore is True
    assert vs.search_quantization_oversampling == 64.0


# --------------------------------------------------------------------------- #
# startup warning: oversampling without rescore re-ranks nothing
# --------------------------------------------------------------------------- #

@pytest.mark.parametrize(
    ("rescore", "oversampling", "warned"),
    [
        (False, 64.0, True),
        (False, 1.0, True),
        (True, 64.0, False),
        (None, 64.0, False),  # rescore unset: Qdrant's own default applies
        (False, None, False),
        (None, None, False),
    ],
)
def test_oversampling_without_rescore_warns_once(monkeypatch, caplog, rescore, oversampling, warned) -> None:
    import logging

    deps = _qdrant_settings(monkeypatch, rescore, oversampling)
    with caplog.at_level(logging.WARNING, logger=deps.log.name):
        deps._warn_quantization_config()
    warnings = [r for r in caplog.records if r.levelno == logging.WARNING]
    if warned:
        assert len(warnings) == 1
        msg = warnings[0].getMessage()
        assert OVERSAMPLING in msg and RESCORE in msg and "not re-ranked" in msg
    else:
        assert warnings == []


def test_lifespan_calls_the_quantization_warning_once() -> None:
    import inspect

    from ragstack.api import deps

    assert inspect.getsource(deps.lifespan).count("_warn_quantization_config()") == 1
