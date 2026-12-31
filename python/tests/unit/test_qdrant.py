"""Unit tests for Qdrant collection naming and dimension reconciliation.

No real Qdrant: the AsyncQdrantClient is replaced with a fake exposing only the
methods ensure_collection uses.
"""
import re
from types import SimpleNamespace
from typing import Any

import httpx
import pytest

pytest.importorskip("qdrant_client")

from qdrant_client.http.exceptions import (  # noqa: E402
    ResponseHandlingException,
    UnexpectedResponse,
)

from ragstack.stores.elasticsearch import _build_query  # noqa: E402
from ragstack.stores.errors import VectorDimMismatch  # noqa: E402
from ragstack.stores.memory import InMemoryVectorStore  # noqa: E402
from ragstack.stores.qdrant import (  # noqa: E402
    _COUNT_TIMEOUT_S,
    QdrantVectorStore,
    _build_filter,
    collection_name,
)

#: The exact count timing out in the client (httpx ReadTimeout, wrapped by
#: qdrant-client the way it wraps every transport error).
_READ_TIMEOUT = ResponseHandlingException(httpx.ReadTimeout("timed out"))


#: Qdrant 1.18.0's answer (HTTP 500) to an exact count past its ?timeout=.
QDRANT_COUNT_TIMEOUT_BODY = (
    b'{"status":{"error":"Service internal error: 1 of 1 read operations failed:\\n'
    b'  Timeout error: Operation \'count\' timed out after 1s"},"time":1.079449299}'
)


def _answer(status: int, content: bytes = b'{"status":{"error":"x"}}') -> UnexpectedResponse:
    return UnexpectedResponse(
        status_code=status, reason_phrase="", content=content, headers=httpx.Headers(),
    )


class _FakeClient:
    """Minimal async stand-in for AsyncQdrantClient."""

    def __init__(
        self,
        existing: dict[str, int] | None = None,
        *,
        exact_raises: BaseException | None = None,
        counts: tuple[int, int] = (7, 5),  # (exact, estimate)
    ) -> None:
        self.existing = dict(existing or {})  # name -> vector size
        self.created: list[tuple[str, int]] = []
        self.indexed: list[tuple[str, str]] = []  # (collection, field)
        self.exact_raises = exact_raises
        self._exact_count, self._approx_count = counts
        self.last_query_filter: Any = "unset"
        self.count_calls: list[dict[str, Any]] = []

    async def query_points(
        self, collection_name, query, limit, query_filter, with_payload
    ):
        self.last_query_filter = query_filter
        return SimpleNamespace(points=[])

    async def count(self, collection_name, exact, count_filter=None, timeout=None):
        self.count_calls.append(
            {"collection_name": collection_name, "count_filter": count_filter,
             "exact": exact, "timeout": timeout}
        )
        if exact:
            if self.exact_raises is not None:
                raise self.exact_raises
            return SimpleNamespace(count=self._exact_count)
        return SimpleNamespace(count=self._approx_count)

    async def get_collections(self):
        return SimpleNamespace(
            collections=[SimpleNamespace(name=n) for n in self.existing]
        )

    async def get_collection(self, name):
        size = self.existing[name]
        return SimpleNamespace(
            config=SimpleNamespace(params=SimpleNamespace(
                vectors=SimpleNamespace(size=size)
            ))
        )

    async def create_collection(self, collection_name, vectors_config):
        self.created.append((collection_name, vectors_config.size))
        self.existing[collection_name] = vectors_config.size

    async def create_payload_index(self, collection_name, field_name, field_schema):
        self.indexed.append((collection_name, field_name))


def _store(client: _FakeClient, *, collection: str = "c", size: int = 768):
    store = QdrantVectorStore(collection=collection, vector_size=size)
    store._client = client  # swap in the fake (no network)
    return store


# --- collection_name ---------------------------------------------------------

def test_collection_name_scopes_by_model_and_dim():
    a = collection_name("ragstack", "BAAI/bge-base-en-v1.5", 768)
    b = collection_name("ragstack", "BAAI/bge-base-en-v1.5", 768)
    assert a == b  # deterministic
    assert "768" in a and a.startswith("ragstack_")


def test_collection_name_differs_by_model_and_by_dim():
    base = collection_name("ragstack", "model-a", 768)
    assert base != collection_name("ragstack", "model-b", 768)   # different model
    assert base != collection_name("ragstack", "model-a", 1024)  # different dim


def test_collection_name_disambiguates_slug_collisions():
    # Two distinct model names slugify to the same string but must not collide.
    assert collection_name("r", "a/b", 8) != collection_name("r", "a-b", 8)


# --- collection_name: named libraries (isolation) ---------------------------

CHUNK = "fixed_token/512/64"


def test_named_libraries_with_identical_build_specs_are_isolated():
    """The bug: user-named libraries built from the same (model, dim, chunk) all
    mapped to ONE physical collection, so they were aliases over one store."""
    a = collection_name("ragstack", "test/sfr", 8, chunk=CHUNK, name="andy")
    b = collection_name("ragstack", "test/sfr", 8, chunk=CHUNK, name="open-access")
    c = collection_name("ragstack", "test/sfr", 8, chunk=CHUNK, name="test2")
    assert len({a, b, c}) == 3


def test_named_collection_name_is_deterministic():
    args = ("ragstack", "test/sfr", 8)
    kw = {"chunk": CHUNK, "name": "andy"}
    assert collection_name(*args, **kw) == collection_name(*args, **kw)


def test_named_collection_survives_slug_collisions_and_empty_slugs():
    # Names that slugify identically, and names that slugify to nothing at all,
    # must still get distinct stores — the hash covers the raw name.
    def n(name: str) -> str:
        return collection_name("ragstack", "test/sfr", 8, chunk=CHUNK, name=name)

    assert n("open access") != n("open-access")
    assert n("!!!") != n("???")


def test_named_collection_name_is_store_safe_and_diagnosable():
    name = collection_name(
        "ragstack", "BAAI/bge-base-en-v1.5", 768, chunk=CHUNK, name="Open Access"
    )
    # Qdrant + ES safe: lowercase [a-z0-9_], no leading "_", well under ES's 255-byte
    # index-name limit.
    assert re.fullmatch(r"[a-z0-9_]+", name)
    assert not name.startswith("_") and len(name) < 200
    # ...and still carries enough build spec to diagnose from the store listing.
    assert "lib" in name.split("_") and "open_access" in name
    assert "768" in name and "fixed_token" in name


def test_named_collection_never_equals_the_content_addressed_one():
    spec = ("ragstack", "test/sfr", 8)
    assert collection_name(*spec, chunk=CHUNK) != collection_name(
        *spec, chunk=CHUNK, name="andy"
    )


def test_unnamed_collection_names_are_byte_for_byte_unchanged():
    """Pin the content-addressed (corpus) names exactly. Changing them would
    orphan every already-built collection, so a regression must fail loudly."""
    assert (
        collection_name("ragstack", "BAAI/bge-base-en-v1.5", 768)
        == "ragstack_baai_bge_base_en_v1_5_768_0896d168"
    )
    assert (
        collection_name("ragstack", "BAAI/bge-base-en-v1.5", 768, chunk=CHUNK)
        == "ragstack_baai_bge_base_en_v1_5_768_fixed_token_512_64_a3c446b1"
    )
    # name=None and name="" both mean "no explicit id" → content-addressed.
    assert collection_name("ragstack", "BAAI/bge-base-en-v1.5", 768, chunk=CHUNK, name="") == (
        collection_name("ragstack", "BAAI/bge-base-en-v1.5", 768, chunk=CHUNK)
    )


# --- ensure_collection dimension reconciliation ------------------------------

@pytest.mark.asyncio
async def test_ensure_collection_creates_when_absent():
    client = _FakeClient()
    store = _store(client, collection="new", size=256)
    await store.ensure_collection()
    assert ("new", 256) in client.created


@pytest.mark.asyncio
async def test_ensure_collection_noop_when_dim_matches():
    client = _FakeClient(existing={"c": 768})
    store = _store(client, collection="c", size=768)
    await store.ensure_collection()  # must not raise, must not recreate
    assert client.created == []


@pytest.mark.asyncio
async def test_ensure_collection_raises_on_dim_mismatch():
    client = _FakeClient(existing={"c": 1024})
    store = _store(client, collection="c", size=768)
    with pytest.raises(VectorDimMismatch):
        await store.ensure_collection()


@pytest.mark.asyncio
async def test_ensure_collection_indexes_tenant_field_on_create():
    client = _FakeClient()
    store = _store(client, collection="new", size=256)
    await store.ensure_collection()
    assert ("new", "tenant_id") in client.indexed  # tenant field indexed at create


@pytest.mark.asyncio
async def test_ensure_collection_backfills_tenant_index_on_existing():
    # a collection built before this fix (dim matches, no recreate) still gets the
    # tenant index back-filled so tenant-filtered counts stop full-scanning
    client = _FakeClient(existing={"c": 768})
    store = _store(client, collection="c", size=768)
    await store.ensure_collection()
    assert client.created == [] and ("c", "tenant_id") in client.indexed


@pytest.mark.asyncio
async def test_ensure_collection_indexes_doc_id():
    """delete() filters on doc_id, and every re-ingest/bulk load delete-priors
    per document — without this index each delete is a full collection scan.
    Measured on the OA pilot: ~1 delete/s past 150k points (the 'hung' load),
    ~125/s the moment the index existed."""
    client = _FakeClient()
    store = _store(client, collection="new", size=256)
    await store.ensure_collection()
    assert ("new", "doc_id") in client.indexed
    # and back-filled on a pre-existing collection too
    client2 = _FakeClient(existing={"old": 768})
    store2 = _store(client2, collection="old", size=768)
    await store2.ensure_collection()
    assert ("old", "doc_id") in client2.indexed


# --- count_tenants: exact where affordable, estimate on timeout --------------

@pytest.mark.asyncio
async def test_count_tenants_empty_scope_is_zero():
    store = _store(_FakeClient(), collection="c")
    assert await store.count_tenants([]) == 0  # fail-closed, no global count


@pytest.mark.asyncio
async def test_count_tenants_uses_exact_when_affordable():
    store = _store(_FakeClient(counts=(7, 5)), collection="c")
    assert await store.count_tenants(["public"]) == 7


@pytest.mark.asyncio
async def test_count_tenants_falls_back_to_estimate_on_timeout():
    # exact count times out on a huge match set → fast segment estimate
    store = _store(_FakeClient(exact_raises=_READ_TIMEOUT, counts=(7, 5)), collection="c")
    assert await store.count_tenants(["public"]) == 5


# --- _build_filter: empty multi-value list fails closed (#196) ---------------

def _conditions(f):
    return {c.key: c.match for c in f.must}


def test_build_filter_no_keys_is_unfiltered():
    # An absent constraint is still an absent constraint — only None/{} means
    # "no filter". This is the case the fail-closed change must NOT break.
    assert _build_filter(None) is None
    assert _build_filter({}) is None


def test_build_filter_non_empty_list_is_match_any():
    f = _build_filter({"tenant_id": ["alice", "public"]})
    assert f is not None
    assert _conditions(f)["tenant_id"].any == ["alice", "public"]


def test_build_filter_scalar_is_match_value():
    f = _build_filter({"doc_id": "d1"})
    assert f is not None
    assert _conditions(f)["doc_id"].value == "d1"


def test_build_filter_empty_list_matches_nothing_not_everything():
    # `value in []` is false: keep the key as an unsatisfiable MatchAny rather
    # than dropping it (which would return an unfiltered, cross-tenant read).
    f = _build_filter({"tenant_id": []})
    assert f is not None, "empty scope must not degrade to an unfiltered read"
    assert _conditions(f)["tenant_id"].any == []


def test_build_filter_empty_second_scope_key_still_constrains():
    # The dangerous shape once a second scope dimension exists: a DB lookup
    # returns no visible libraries → the whole library constraint must not vanish.
    f = _build_filter({"library_id": [], "tenant_id": ["alice", "public"]})
    assert f is not None
    conds = _conditions(f)
    assert set(conds) == {"library_id", "tenant_id"}
    assert conds["library_id"].any == []


@pytest.mark.asyncio
async def test_search_with_empty_scope_sends_a_filter():
    # End-to-end at the store boundary: an explicitly unscoped read with an
    # empty scope key still carries a filter.
    client = _FakeClient()
    store = _store(client, collection="c")
    await store.search([1.0, 0.0], top_k=5, filters={"doc_id": []}, unscoped=True)
    assert client.last_query_filter is not None


# --- search: a read carries its tenant scope ---------------------------------

_UNSCOPED_FILTERS = [None, {}, {"tenant_id": []}, {"tenant_id": None}, {"tenant_id": ""},
                     {"doc_id": "d1"}]


@pytest.mark.asyncio
@pytest.mark.parametrize("filters", _UNSCOPED_FILTERS)
async def test_search_requires_a_tenant_scope(filters):
    client = _FakeClient()
    store = _store(client, collection="c")
    with pytest.raises(ValueError, match="tenant_id"):
        await store.search([1.0, 0.0], top_k=5, filters=filters)
    assert client.last_query_filter == "unset"  # nothing was sent


@pytest.mark.asyncio
async def test_scoped_search_sends_the_tenant_filter():
    client = _FakeClient()
    store = _store(client, collection="c")
    await store.search([1.0, 0.0], top_k=5, filters={"tenant_id": ["acme", "public"]})
    assert _conditions(client.last_query_filter)["tenant_id"].any == ["acme", "public"]


@pytest.mark.asyncio
async def test_unscoped_search_is_an_explicit_argument():
    client = _FakeClient()
    store = _store(client, collection="c")
    await store.search([1.0, 0.0], top_k=5, unscoped=True)
    assert client.last_query_filter is None
    with pytest.raises(TypeError):
        await store.search([1.0, 0.0], 5, None, True)  # keyword-only


@pytest.mark.asyncio
@pytest.mark.parametrize("filters", _UNSCOPED_FILTERS)
async def test_vector_and_text_legs_refuse_the_same_filters(filters):
    # The Elasticsearch leg (_build_query), the Qdrant leg and the in-memory
    # vector store refuse exactly the same unscoped filters.
    with pytest.raises(ValueError, match="tenant_id"):
        _build_query("q", filters)
    with pytest.raises(ValueError, match="tenant_id"):
        await _store(_FakeClient()).search([1.0, 0.0], top_k=5, filters=filters)
    with pytest.raises(ValueError, match="tenant_id"):
        await InMemoryVectorStore().search([1.0, 0.0], top_k=5, filters=filters)
    scoped = {**(filters or {}), "tenant_id": ["acme"]}
    _build_query("q", scoped)
    await _store(_FakeClient()).search([1.0, 0.0], top_k=5, filters=scoped)
    await InMemoryVectorStore().search([1.0, 0.0], top_k=5, filters=scoped)


# --- count: only a timeout of the exact count takes the estimate -------------

@pytest.mark.asyncio
@pytest.mark.parametrize(
    "exc",
    [
        _READ_TIMEOUT,
        httpx.ReadTimeout("t"),
        _answer(408),
        _answer(500, QDRANT_COUNT_TIMEOUT_BODY),
        _answer(503, b'{"status":{"error":"Operation \'count\' TIMED OUT"}}'),
    ],
)
async def test_exact_count_timeout_uses_the_estimate(exc):
    client = _FakeClient(exact_raises=exc, counts=(7, 5))
    store = _store(client, collection="c")
    assert await store.count_tenants(["public"]) == 5
    assert [c["exact"] for c in client.count_calls] == [True, False]
    client.count_calls.clear()
    assert await store.count() == 5
    assert [c["exact"] for c in client.count_calls] == [True, False]


@pytest.mark.asyncio
@pytest.mark.parametrize(
    "exc",
    [
        _answer(500), _answer(503), _answer(401), _answer(403), _answer(400),
        _answer(404), _answer(429),
        _answer(500, b'{"status":{"error":"Service internal error: 1 of 1 read '
                     b'operations failed:\\n  Wrong input: bad filter"},"time":0.01}'),
        _answer(400, b'{"status":{"error":"Operation timed out"}}'),  # not a 5xx
        ResponseHandlingException(httpx.ConnectError("refused")),
        ResponseHandlingException(httpx.ConnectTimeout("dial")),
        TimeoutError("not the client's timeout"),
        RuntimeError("a bug"),
    ],
)
async def test_other_count_errors_propagate(exc):
    client = _FakeClient(exact_raises=exc, counts=(7, 5))
    store = _store(client, collection="c")
    with pytest.raises(type(exc)):
        await store.count_tenants(["public"])
    with pytest.raises(type(exc)):
        await store.count()
    assert [c["exact"] for c in client.count_calls] == [True, True]  # no estimate


@pytest.mark.asyncio
async def test_estimate_call_is_bounded():
    client = _FakeClient(exact_raises=_READ_TIMEOUT, counts=(7, 5))
    store = _store(client, collection="c")
    await store.count_tenants(["public"])
    await store.count()
    assert [c["timeout"] for c in client.count_calls] == [_COUNT_TIMEOUT_S] * 4


@pytest.mark.asyncio
async def test_cap_count_on_an_estimate_is_logged_at_warning(caplog):
    store = _store(_FakeClient(exact_raises=_READ_TIMEOUT, counts=(7, 5)), collection="c")
    with caplog.at_level("WARNING", logger="ragstack.stores.qdrant"):
        assert await store.count() == 5
    assert any(r.levelname == "WARNING" and "estimate" in r.getMessage() for r in caplog.records)


def test_the_measured_qdrant_timeout_body_is_the_fixture():
    # The fixture is the exact bytes Qdrant 1.18.0 sent; it must stay JSON.
    import json

    error = json.loads(QDRANT_COUNT_TIMEOUT_BODY)["status"]["error"]
    assert error == ("Service internal error: 1 of 1 read operations failed:\n"
                     "  Timeout error: Operation 'count' timed out after 1s")
