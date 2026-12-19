"""POST /v1/collections sets the collection's vector storage type (#1059 part
2): optional ``vector_datatype`` = ``float32`` | ``float16`` (exact), open to
every creator (not admin-only), defaulting to the tenant's
``QDRANT_VECTOR_DATATYPE``. The RESOLVED value is recorded on the spec (never
"inherit"), handed to the store builder, and reported by the create response
and the listing; a registry row that records none reports ``null``. Not part
of the content address: the id and physical name never depend on it."""
from __future__ import annotations

import json
from typing import Any

import pytest

from ragstack.api import security
from ragstack.api.security import ROLE_ADMIN
from ragstack.config import settings

pytestmark = pytest.mark.asyncio


@pytest.fixture(autouse=True)
def _admin(monkeypatch):
    monkeypatch.setattr(security.settings, "api_keys", [])
    monkeypatch.setattr(security.settings, "default_role", ROLE_ADMIN)


@pytest.fixture
def registry_file(monkeypatch, tmp_path):
    f = tmp_path / "datatype.collections.json"
    monkeypatch.setattr(settings, "collections_file", str(f))
    return f


@pytest.fixture
def store_spy(monkeypatch):
    """Record what the API's per-collection store builder is asked for. The
    store handed back is a plain in-memory one (nothing leaves the process)."""
    from ragstack.api import deps
    from ragstack.stores import InMemoryVectorStore

    calls: list[dict[str, Any]] = []

    def _spy(collection: str, *, dim: int, memory_vector_stores=None,
             vector_datatype: str | None = None):
        calls.append({"collection": collection, "vector_datatype": vector_datatype})
        return InMemoryVectorStore()

    monkeypatch.setattr(deps, "_vector_store_for", _spy)
    return calls


def _rows(f) -> dict[str, dict]:
    return {r["id"]: r for r in json.loads(f.read_text())} if f.exists() else {}


def _has(cid: str) -> bool:
    from ragstack.api.main import app

    return app.state.collections.has(cid)


def _entry(cid: str):
    from ragstack.api.main import app

    return app.state.collections.resolve(cid)


async def _listed(client) -> dict[str, dict]:
    r = await client.get("/v1/collections")
    assert r.status_code == 200, r.text
    return {c["id"]: c for c in r.json()["collections"]}


# --- accepted values: recorded, built, reported ------------------------------ #


@pytest.mark.parametrize("datatype", ["float32", "float16"])
async def test_explicit_value_is_recorded_built_and_reported(
    client, registry_file, store_spy, monkeypatch, datatype
):
    # The tenant default is the OTHER value: the request must win.
    other = "float16" if datatype == "float32" else "float32"
    monkeypatch.setattr(settings, "qdrant_vector_datatype", other)
    r = await client.post("/v1/collections", json={"id": f"vd-{datatype}",
                                                   "vector_datatype": datatype})
    assert r.status_code == 201, r.text
    assert r.json()["vector_datatype"] == datatype
    assert (await _listed(client))[f"vd-{datatype}"]["vector_datatype"] == datatype
    row = _rows(registry_file)[f"vd-{datatype}"]
    assert row["vector_datatype"] == datatype
    assert store_spy[-1] == {"collection": row["collection"], "vector_datatype": datatype}
    assert _entry(f"vd-{datatype}").vector_datatype == datatype


@pytest.mark.parametrize("body", [{}, {"vector_datatype": None}])
@pytest.mark.parametrize("tenant", ["float32", "float16"])
async def test_absent_records_the_tenant_setting_resolved(
    client, registry_file, store_spy, monkeypatch, body, tenant
):
    """Absent/null = QDRANT_VECTOR_DATATYPE at creation, and the RESOLVED value
    is what the row stores — a later change of the tenant default does not
    change what a re-created physical collection gets."""
    monkeypatch.setattr(settings, "qdrant_vector_datatype", tenant)
    r = await client.post("/v1/collections", json={"id": "vd-default", **body})
    assert r.status_code == 201, r.text
    assert r.json()["vector_datatype"] == tenant
    assert _rows(registry_file)["vd-default"]["vector_datatype"] == tenant
    assert store_spy[-1]["vector_datatype"] == tenant

    other = "float16" if tenant == "float32" else "float32"
    monkeypatch.setattr(settings, "qdrant_vector_datatype", other)
    assert (await _listed(client))["vd-default"]["vector_datatype"] == tenant


async def test_tenant_that_sets_nothing_records_float16(
    client, registry_file, store_spy, monkeypatch
):
    """The owner's default: with QDRANT_VECTOR_DATATYPE unset, a create without
    the field records (and builds) float16."""
    from ragstack.config import Settings

    monkeypatch.delenv("QDRANT_VECTOR_DATATYPE", raising=False)
    monkeypatch.setattr(settings, "qdrant_vector_datatype",
                        Settings().qdrant_vector_datatype)
    r = await client.post("/v1/collections", json={"id": "vd-unset"})
    assert r.status_code == 201, r.text
    assert r.json()["vector_datatype"] == "float16"
    assert _rows(registry_file)["vd-unset"]["vector_datatype"] == "float16"
    assert store_spy[-1]["vector_datatype"] == "float16"


async def test_explicit_float32_under_the_float16_default(
    client, registry_file, store_spy, monkeypatch
):
    """The per-collection opt-out still works when the tenant default is float16."""
    monkeypatch.setattr(settings, "qdrant_vector_datatype", "float16")
    r = await client.post("/v1/collections", json={"id": "vd-f32", "vector_datatype": "float32"})
    assert r.status_code == 201, r.text
    assert r.json()["vector_datatype"] == "float32"
    assert _rows(registry_file)["vd-f32"]["vector_datatype"] == "float32"
    assert store_spy[-1]["vector_datatype"] == "float32"


async def test_non_admin_may_set_it(client, registry_file, store_spy, monkeypatch):
    """A storage choice inside the caller's own collection: not admin-only."""
    monkeypatch.setattr(security.settings, "default_role", "user")
    r = await client.post("/v1/collections", json={"id": "vd-user",
                                                   "vector_datatype": "float16"})
    assert r.status_code == 201, r.text
    assert r.json()["vector_datatype"] == "float16"
    assert _rows(registry_file)["vd-user"]["vector_datatype"] == "float16"


# --- validation: 422, nothing left behind ----------------------------------- #


@pytest.mark.parametrize("value", [
    "uint8", "float64", "fp16", "half", "",
    "FLOAT16", "Float32", " float16", "float16 ",  # exact values only on this route
])
async def test_bad_value_is_422_and_leaves_nothing(client, registry_file, store_spy, value):
    before = _rows(registry_file)
    r = await client.post("/v1/collections", json={"id": "vd-bad", "vector_datatype": value})
    assert r.status_code == 422, r.text
    detail = r.json()["detail"]
    assert isinstance(detail, str) and "vector_datatype" in detail, detail
    assert "float32|float16" in detail
    assert not _has("vd-bad")
    assert _rows(registry_file) == before
    assert store_spy == []


@pytest.mark.parametrize("value", [5, 16.0, True, ["float16"], {"type": "float16"}])
async def test_wrong_json_type_is_422(client, registry_file, value):
    r = await client.post("/v1/collections", json={"id": "vd-type", "vector_datatype": value})
    assert r.status_code == 422, r.text
    assert not _has("vd-type")


async def test_non_admin_bad_value_is_422_too(client, registry_file, monkeypatch):
    """No admin gate in front: a non-admin gets the validation answer."""
    monkeypatch.setattr(security.settings, "default_role", "user")
    r = await client.post("/v1/collections", json={"id": "vd-ubad", "vector_datatype": "uint8"})
    assert r.status_code == 422, r.text


# --- identity: not part of the content address or the physical name ---------- #


async def test_physical_name_does_not_depend_on_the_type(client, registry_file, store_spy):
    """Create a named library as float16, delete it (purge: an in-memory store
    here), create the same id as float32: the physical store name is the same, so the type never
    orphans or forks a collection."""
    first = await client.post("/v1/collections", json={"id": "vd-name",
                                                       "vector_datatype": "float16"})
    assert first.status_code == 201, first.text
    phys16 = _rows(registry_file)["vd-name"]["collection"]
    gone = await client.delete("/v1/collections/vd-name?purge=true")
    assert gone.status_code in (200, 204), gone.text
    second = await client.post("/v1/collections", json={"id": "vd-name",
                                                        "vector_datatype": "float32"})
    assert second.status_code == 201, second.text
    row = _rows(registry_file)["vd-name"]
    assert row["collection"] == phys16
    assert row["vector_datatype"] == "float32"


async def test_content_addressed_create_with_other_type_is_the_same_id_409(
    client, registry_file, store_spy
):
    """No explicit id: the id is the content address, which the type is not
    part of — so a repeat naming the other type is the SAME id: 409 by the
    unchanged duplicate rule, and the first create's type stays recorded."""
    first = await client.post("/v1/collections", json={"vector_datatype": "float16"})
    assert first.status_code == 201, first.text
    cid = first.json()["id"]
    dup = await client.post("/v1/collections", json={"vector_datatype": "float32"})
    assert dup.status_code == 409, dup.text
    assert _rows(registry_file)[cid]["vector_datatype"] == "float16"
    assert _entry(cid).vector_datatype == "float16"


async def test_existing_named_id_with_other_type_is_409_and_unchanged(
    client, registry_file, store_spy
):
    first = await client.post("/v1/collections", json={"id": "vd-dup",
                                                       "vector_datatype": "float16"})
    assert first.status_code == 201, first.text
    stored = _rows(registry_file)["vd-dup"]
    n_builds = len(store_spy)
    for body in ({"id": "vd-dup", "vector_datatype": "float32"},
                 {"id": "vd-dup"},
                 {"id": "vd-dup", "vector_datatype": "float16"}):
        dup = await client.post("/v1/collections", json=body)
        assert dup.status_code == 409, dup.text
    assert _rows(registry_file)["vd-dup"] == stored
    assert len(store_spy) == n_builds  # no store built for a refused create


# --- durable rebuild (sqlite) and NULL rows ---------------------------------- #


@pytest.fixture
def memory_stores(monkeypatch):
    monkeypatch.setattr(settings, "vector_backend", "memory")
    monkeypatch.setattr(settings, "text_backend", "memory")
    monkeypatch.setattr(settings, "require_durable_backends", False)
    monkeypatch.setattr(settings, "collection_manifest_dir", "")


async def test_sqlite_round_trip_and_null_row(client, tmp_path, monkeypatch, memory_stores):
    """Create through a SqliteCollectionStore; a second row is written WITHOUT
    a type (a collection from before the field). Rebuilding the registry from
    the store (what the next startup does) keeps the recorded type, reports
    null for the NULL row, and builds the NULL row's store with the tenant
    setting."""
    from ragstack.api import deps
    from ragstack.api.main import app
    from ragstack.api.routers.collections import _collection_info
    from ragstack.collection_store import CollectionSpec, SqliteCollectionStore
    from ragstack.stores import InMemoryTextIndex, InMemoryVectorStore

    store = SqliteCollectionStore(str(tmp_path / "registry.sqlite"))
    monkeypatch.setattr(app.state, "collection_store", store, raising=False)
    monkeypatch.setattr(settings, "collections_file", "")
    monkeypatch.setattr(settings, "collections_json", "")
    monkeypatch.setattr(settings, "default_collection_id", "")
    r = await client.post("/v1/collections", json={"id": "vd-sql", "vector_datatype": "float16"})
    assert r.status_code == 201, r.text
    created = await store.get("vd-sql")
    assert created is not None
    legacy = created.spec.model_copy(update={"id": "vd-legacy", "collection": "vd_legacy_phys",
                                             "text_index": "vd_legacy_phys",
                                             "vector_datatype": None})
    await store.put(CollectionSpec(**legacy.model_dump()))

    specs = {s.id: s for s in await store.list_specs()}
    assert specs["vd-sql"].vector_datatype == "float16"
    assert specs["vd-legacy"].vector_datatype is None

    seen: dict[str, str | None] = {}
    real = deps._vector_store_for

    def _spy(collection, *, dim, memory_vector_stores=None, vector_datatype=None):
        seen[collection] = vector_datatype
        return real(collection, dim=dim, memory_vector_stores=memory_vector_stores,
                    vector_datatype=vector_datatype)

    monkeypatch.setattr(deps, "_vector_store_for", _spy)
    monkeypatch.setattr(settings, "qdrant_vector_datatype", "float32")
    rebuilt = await deps._build_collection_registry(
        app.state.http_client, graph_store=None, default_embedder=app.state.embedder,
        default_vector_store=InMemoryVectorStore(), default_text_index=InMemoryTextIndex(),
        default_retriever=None, default_collection="ragstack", store=store,
        memory_vector_stores={},
    )
    sql, old = rebuilt.resolve("vd-sql"), rebuilt.resolve("vd-legacy")
    assert seen[sql.collection] == "float16"
    assert seen[old.collection] is None  # → QDRANT_VECTOR_DATATYPE in _vector_store_for
    assert sql.vector_datatype == "float16"
    assert old.vector_datatype is None
    assert _collection_info(sql, None).vector_datatype == "float16"
    assert _collection_info(old, None).vector_datatype is None
