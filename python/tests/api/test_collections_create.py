"""Phase 3 Step 3: POST /v1/collections (build-time model selection) + DELETE.

Create binds an embedding model + chunk strategy into a new content-addressed
collection; the physical name is derived from (model, dim, chunk) so the same
spec is idempotent (409) and a different chunker mints a distinct collection.
Creation is open to any authenticated principal (ADR-0003 decision 3) — the
``embedding``/``chunk`` build-spec overrides are admin-only, and an omitted
field is resolved from the server-default build spec at create time. Delete
drops the registry binding (still admin-only).
"""
import asyncio
import json

import pytest

from ragstack.api import security
from ragstack.api.security import ROLE_ADMIN
from ragstack.config import settings

pytestmark = pytest.mark.asyncio

EMB = {
    "id": "emb-sfr", "task": "embedding", "provider": "vllm",
    "base_urls": ["http://localhost:9100"], "model": "test/sfr", "dim": 8,
}
LLM = {
    "id": "an-llm", "task": "llm", "provider": "vllm",
    "base_urls": ["http://localhost:9101"], "model": "test/llm",
}
CHUNK = {"method": "fixed_token", "size": 256, "overlap": 32}


@pytest.fixture(autouse=True)
def _admin(monkeypatch):
    # keyless dev → admin, so both the model-registry and create surfaces are reachable
    monkeypatch.setattr(security.settings, "api_keys", [])
    monkeypatch.setattr(security.settings, "default_role", ROLE_ADMIN)


async def _register(client, entry):
    r = await client.post("/v1/admin/models/registry", json=entry)
    assert r.status_code == 201, r.text


async def test_create_then_listed(client):
    await _register(client, EMB)
    r = await client.post(
        "/v1/collections", json={"embedding": "emb-sfr", "chunk": CHUNK, "label": "SFR 256"}
    )
    assert r.status_code == 201, r.text
    info = r.json()
    assert info["model"] == "test/sfr" and info["dim"] == 8
    assert info["chunk_method"] == "fixed_token" and info["chunk_size"] == 256
    assert info["default"] is False and info["label"] == "SFR 256"
    cid = info["id"]
    listed = (await client.get("/v1/collections")).json()["collections"]
    assert cid in {c["id"] for c in listed}


async def test_created_entry_retriever_is_collection_scoped(client):
    """#209: a runtime-created collection's retriever must be bound to its own
    physical collection, or its graph leg would fuse every other collection's
    triples (the graph store is shared; only the vector/text stores are not)."""
    await _register(client, EMB)
    r = await client.post("/v1/collections", json={"embedding": "emb-sfr", "chunk": CHUNK})
    assert r.status_code == 201, r.text

    from ragstack.api.main import app

    entry = app.state.collections.resolve(r.json()["id"])
    assert entry.retriever.collection == entry.collection


async def test_create_unknown_model_404(client):
    r = await client.post("/v1/collections", json={"embedding": "ghost", "chunk": CHUNK})
    assert r.status_code == 404


async def test_create_wrong_task_400(client):
    await _register(client, LLM)  # an llm, not an embedding model
    r = await client.post("/v1/collections", json={"embedding": "an-llm", "chunk": CHUNK})
    assert r.status_code == 400


async def test_create_bad_chunk_method_400(client):
    await _register(client, EMB)
    r = await client.post(
        "/v1/collections", json={"embedding": "emb-sfr", "chunk": {"method": "nope"}}
    )
    assert r.status_code == 400


async def test_create_is_content_addressed_and_idempotent(client):
    await _register(client, EMB)
    a = await client.post("/v1/collections", json={"embedding": "emb-sfr", "chunk": CHUNK})
    assert a.status_code == 201
    # same (model, dim, chunk) → same derived id → 409
    dup = await client.post("/v1/collections", json={"embedding": "emb-sfr", "chunk": CHUNK})
    assert dup.status_code == 409
    # a different chunker → a distinct collection → 201
    other = await client.post(
        "/v1/collections",
        json={"embedding": "emb-sfr", "chunk": {"method": "fixed_token", "size": 512, "overlap": 64}},
    )
    assert other.status_code == 201
    assert other.json()["id"] != a.json()["id"]


# --- named libraries must not share a physical store ------------------------ #


async def test_named_collections_with_same_spec_get_distinct_stores(
    client, monkeypatch, tmp_path
):
    """The isolation bug: `andy`, `open-access` and `test2` were all created with
    the same embedding model + chunker, so all three derived the SAME physical
    Qdrant collection / ES index and reported identical counts — aliases over one
    store. An explicit id must mint its own store."""
    from ragstack.api.collections import CollectionSpec
    from ragstack.api.main import app

    f = tmp_path / "libs.collections.json"
    monkeypatch.setattr(settings, "collections_file", str(f))
    await _register(client, EMB)
    ids = ["andy", "open-access", "test2"]
    for cid in ids:
        r = await client.post(
            "/v1/collections", json={"embedding": "emb-sfr", "chunk": CHUNK, "id": cid}
        )
        assert r.status_code == 201, r.text
        assert r.json()["id"] == cid

    physicals = [app.state.collections.resolve(cid).collection for cid in ids]
    assert len(set(physicals)) == 3, physicals
    # ...and each name is still diagnosable back to its library + build spec.
    for p in physicals:
        assert p.startswith("ragstack_lib_") and "fixed_token" in p and "_8_" in p

    # The ES index rides on the same name (CollectionSpec.es_index() is
    # `text_index or collection`, and create pins text_index to the physical name),
    # so the text side is isolated by the same fix. Read it back off the persisted
    # specs rather than the built entry, which doesn't carry the index name.
    specs = [CollectionSpec.model_validate(d) for d in json.loads(f.read_text())]
    indices = [s.es_index() for s in specs if s.id in ids]
    assert len(indices) == 3 and len(set(indices)) == 3, indices
    assert set(indices) == set(physicals)


async def test_named_collection_differs_from_content_addressed_one(client):
    """An id'd library and the anonymous content-addressed corpus built from the
    same spec are different data and must not land in the same store."""
    from ragstack.api.main import app

    await _register(client, EMB)
    anon = await client.post("/v1/collections", json={"embedding": "emb-sfr", "chunk": CHUNK})
    named = await client.post(
        "/v1/collections", json={"embedding": "emb-sfr", "chunk": CHUNK, "id": "andy"}
    )
    assert anon.status_code == 201 and named.status_code == 201
    a = app.state.collections.resolve(anon.json()["id"])
    b = app.state.collections.resolve("andy")
    assert a.collection != b.collection


async def test_named_collection_duplicate_id_is_still_409(client):
    await _register(client, EMB)
    first = await client.post(
        "/v1/collections", json={"embedding": "emb-sfr", "chunk": CHUNK, "id": "andy"}
    )
    assert first.status_code == 201
    dup = await client.post(
        "/v1/collections", json={"embedding": "emb-sfr", "chunk": CHUNK, "id": "andy"}
    )
    assert dup.status_code == 409
    # ...even with a *different* build spec: the registry id is the unique key.
    dup2 = await client.post(
        "/v1/collections",
        json={
            "embedding": "emb-sfr",
            "chunk": {"method": "fixed_token", "size": 512, "overlap": 64},
            "id": "andy",
        },
    )
    assert dup2.status_code == 409


# --- ADR-0003: creation open to `user`; build-spec overrides admin-only ----- #


async def test_user_creates_with_server_default_spec(client, monkeypatch):
    """A non-admin creating with only {id, label} gets a 201 whose spec IS the
    server-default build spec — resolved to concrete values at create time, not
    left as Nones for ingest-time fallback."""
    monkeypatch.setattr(security.settings, "default_role", "user")
    r = await client.post("/v1/collections", json={"id": "mylib", "label": "My lib"})
    assert r.status_code == 201, r.text
    info = r.json()
    assert info["id"] == "mylib" and info["label"] == "My lib"
    assert info["model"] == settings.embedding_model
    assert info["dim"] == settings.embedding_model_dim
    assert info["chunk_method"] == settings.chunk_method
    assert info["chunk_size"] == settings.chunk_size

    from ragstack.api.main import app

    entry = app.state.collections.resolve("mylib")
    assert entry.chunk_overlap == settings.chunk_overlap


async def test_user_supplying_chunk_is_403(client, monkeypatch):
    monkeypatch.setattr(security.settings, "default_role", "user")
    r = await client.post("/v1/collections", json={"chunk": CHUNK, "id": "nope"})
    assert r.status_code == 403
    detail = r.json()["detail"]
    assert "admin-only" in detail and "server-default" in detail


async def test_user_supplying_embedding_is_403(client, monkeypatch):
    monkeypatch.setattr(security.settings, "default_role", "user")
    r = await client.post("/v1/collections", json={"embedding": "emb-sfr"})
    assert r.status_code == 403


async def test_admin_supplying_chunk_still_works(client):
    await _register(client, EMB)
    r = await client.post("/v1/collections", json={"embedding": "emb-sfr", "chunk": CHUNK})
    assert r.status_code == 201, r.text
    assert r.json()["chunk_method"] == "fixed_token" and r.json()["chunk_size"] == 256


async def test_omitted_chunk_content_addresses_like_explicit_defaults(client):
    """Defaults are resolved BEFORE the content-address is computed, so `chunk
    omitted` and `chunk == the explicit server defaults` are the SAME collection
    (409), not two physical stores for one effective build."""
    a = await client.post("/v1/collections", json={})
    assert a.status_code == 201, a.text
    explicit = {
        "method": settings.chunk_method,
        "size": settings.chunk_size,
        "overlap": settings.chunk_overlap,
    }
    dup = await client.post("/v1/collections", json={"chunk": explicit})
    assert dup.status_code == 409, dup.text


async def test_recreate_named_default_spec_with_different_explicit_spec_is_409(client):
    """The dup guard keeps firing across the default/explicit boundary: a named
    collection minted from the server-default spec cannot be re-created under the
    same id with a different explicit spec."""
    await _register(client, EMB)
    first = await client.post("/v1/collections", json={"id": "andy3"})
    assert first.status_code == 201, first.text
    dup = await client.post(
        "/v1/collections", json={"id": "andy3", "embedding": "emb-sfr", "chunk": CHUNK}
    )
    assert dup.status_code == 409


async def test_empty_string_id_takes_the_content_addressed_alias_guard(client):
    """``{"id": ""}`` is treated as *omitted* everywhere else (``cid``, the
    physical name), so it must also take the content-addressed sharers guard —
    it previously checked ``body.id is None`` and let an empty-string id
    register a second entry over another collection's physical store (silent
    aliasing: ingest writes into the other collection, purge destroys it)."""
    import dataclasses

    from ragstack.api.main import app

    first = await client.post("/v1/collections", json={})
    assert first.status_code == 201, first.text
    physical = first.json()["id"]
    registry = app.state.collections
    # Re-register the same physical store under a DIFFERENT registry id — the
    # shape the guard defends against (e.g. a seeded default entry whose id
    # differs from the derived store name).
    entry = registry.resolve(physical)
    assert registry.remove(physical)
    registry.add(dataclasses.replace(entry, id="seeded-alias"))

    for body in ({}, {"id": ""}):
        dup = await client.post("/v1/collections", json=body)
        assert dup.status_code == 409, (body, dup.text)
        assert "seeded-alias" in dup.json()["detail"]


async def test_collection_cap_is_enforced(client, monkeypatch):
    """ADR-0003 calls the collection count the binding physical constraint, so
    POST /v1/collections *enforces* ``max_collections`` (creation is open to any
    authenticated principal — without a cap, looping the endpoint mints physical
    Qdrant/ES stores until the instance fails). Applies to admins too.

    Since #359 the cap bounds ACTIVE collections and is normally met by
    evicting an archived one; here nothing was ever archived, so the create
    is 507 naming why (``no_archive``), never a silent eviction."""
    from ragstack.api.main import app

    n = len(app.state.collections.entries())
    monkeypatch.setattr(settings, "max_collections", n + 1)
    ok = await client.post("/v1/collections", json={"id": "under-cap"})
    assert ok.status_code == 201, ok.text
    blocked = await client.post("/v1/collections", json={"id": "over-cap"})
    assert blocked.status_code == 507
    assert "active collection bound reached" in blocked.json()["detail"]
    assert "needed 1, found 0" in blocked.json()["detail"]
    # 0 disables the cap.
    monkeypatch.setattr(settings, "max_collections", 0)
    open_again = await client.post("/v1/collections", json={"id": "over-cap"})
    assert open_again.status_code == 201, open_again.text


# --- the cap counts the DURABLE registry (#286) ----------------------------- #


def _seed_durable(monkeypatch, tmp_path, n: int, name: str = "seeded.collections.json"):
    """Point ``collections_file`` at a registry that already holds ``n`` specs —
    the state a sibling API process, the bulk CLI, or a hand edit would leave.
    This process's ``app.state.collections`` knows about none of them."""
    from ragstack.collection_store import CollectionSpec as StoreSpec

    f = tmp_path / name
    rows = [
        StoreSpec(
            id=f"sibling-{i}", collection=f"phys_{i}", embedding_model_dim=8,
            chunk_method="fixed_token", chunk_size=256,
        ).model_dump()
        for i in range(n)
    ]
    f.write_text(json.dumps(rows, indent=2))
    monkeypatch.setattr(settings, "collections_file", str(f))
    return f


async def test_cap_counts_the_durable_store_not_the_in_process_registry(
    client, monkeypatch, tmp_path
):
    """The cross-process bug in one assertion: three specs are already registered
    durably while this process's registry holds exactly one entry. Counting
    ``len(registry.entries())`` sees 1 and creates happily — which is how two APIs
    over one Qdrant permitted ~2x the advertised cap (#286 item 2)."""
    from ragstack.api.main import app

    assert len(app.state.collections.entries()) == 1
    _seed_durable(monkeypatch, tmp_path, 3)
    monkeypatch.setattr(settings, "max_collections", 3)

    r = await client.post("/v1/collections", json={"id": "one-too-many"})
    assert r.status_code == 507, r.text
    assert "active collection bound reached" in r.json()["detail"]
    # The three siblings are the only rows: never archived, and not served by
    # this process either — both are named, nothing is evicted.
    assert "no_archive=3" in r.json()["detail"]


async def test_concurrent_creates_cannot_exceed_the_cap(client, monkeypatch, tmp_path):
    """The TOCTOU: ten concurrent creates with ONE slot left → exactly one 201.

    Before the fix the capacity check sat two network round-trips
    (``ensure_collection`` + ``ensure_index``) before the insert it authorized, so
    every in-flight request saw the same pre-create count and all ten passed. The
    check now happens *inside* the durable insert, so nine must be refused."""
    _seed_durable(monkeypatch, tmp_path, 2)
    # One shared-surface entry (`default`) reserves a slot, so 4 - 1 = 3 durable
    # slots against 2 seeded specs: exactly one free.
    monkeypatch.setattr(settings, "max_collections", 4)

    results = await asyncio.gather(
        *(client.post("/v1/collections", json={"id": f"racer-{i}"}) for i in range(10))
    )
    codes = sorted(r.status_code for r in results)
    # The nine losers each look for an archived collection to evict and find
    # none (the seeded specs were never archived) -> 507, not a second slot.
    assert codes == [201] + [507] * 9, [(r.status_code, r.text) for r in results]


async def test_a_lost_race_does_not_overwrite_the_winners_spec(
    client, monkeypatch, tmp_path
):
    """``put`` upserted, so a second creator racing one id silently re-pointed the
    first one's registry entry at its own physical store — leaving the first
    store claimed by nobody (ADR-0002 decision 5). ``create`` refuses instead."""
    from ragstack.api.main import app
    from ragstack.collection_store import CollectionSpec as StoreSpec

    f = _seed_durable(monkeypatch, tmp_path, 0)
    monkeypatch.setattr(settings, "max_collections", 0)  # cap disabled; this is about the id
    ok = await client.post("/v1/collections", json={"id": "contested"})
    assert ok.status_code == 201, ok.text
    winner = [d for d in json.loads(f.read_text()) if d["id"] == "contested"][0]

    # A sibling process's attempt at the same id: the registry entry this process
    # holds is invisible to it, so it reaches the durable insert.
    app.state.collections.remove("contested")
    dup = await client.post("/v1/collections", json={"id": "contested"})
    assert dup.status_code == 409, dup.text
    rows = [d for d in json.loads(f.read_text()) if d["id"] == "contested"]
    assert len(rows) == 1
    assert StoreSpec.model_validate(rows[0]) == StoreSpec.model_validate(winner)


async def test_shared_surface_reserves_a_slot(client, monkeypatch, tmp_path):
    """The synthetic ``default`` pointer is not a durable row, so the durable
    count cannot see it — charge it a slot explicitly, or the advertised cap
    would silently be one higher than it says (#286 item 4, inverted)."""
    from ragstack.api.main import app

    assert all(e.is_shared_surface for e in app.state.collections.entries())
    _seed_durable(monkeypatch, tmp_path, 2)
    monkeypatch.setattr(settings, "max_collections", 3)  # 3 - 1 reserved = 2 = full
    blocked = await client.post("/v1/collections", json={"id": "nope"})
    assert blocked.status_code == 507, blocked.text

    monkeypatch.setattr(settings, "max_collections", 4)  # 4 - 1 = 3 > 2 = room
    ok = await client.post("/v1/collections", json={"id": "yes"})
    assert ok.status_code == 201, ok.text


async def test_max_collections_1_with_a_shared_surface_refuses_everything(
    client, monkeypatch, tmp_path
):
    """The sentinel edge case. ``MAX_COLLECTIONS=0`` means DISABLED, but
    ``limit - reserved == 0`` must mean REFUSE EVERYTHING — collapsing the two
    into one int turns the tightest possible cap into an unlimited one.

    Still 403, not 507 (#359): an effective cap of zero refuses every create,
    so evicting a collection for it would be destruction for nothing."""
    _seed_durable(monkeypatch, tmp_path, 0)  # an EMPTY durable registry
    monkeypatch.setattr(settings, "max_collections", 1)
    r = await client.post("/v1/collections", json={"id": "only-one"})
    assert r.status_code == 403, r.text
    assert "collection limit reached (1)" in r.json()["detail"]

    # ...while 0 really is "no cap", against the same empty store.
    monkeypatch.setattr(settings, "max_collections", 0)
    assert (await client.post("/v1/collections", json={"id": "only-one"})).status_code == 201


async def test_cap_falls_back_to_the_registry_without_a_durable_store(
    client, monkeypatch
):
    """No ``collections_file`` → the store cannot hold a reservation, so the cap
    degrades to today's in-process count rather than failing open. With no
    durable rows there is nothing archived to evict either: 507."""
    from ragstack.api.main import app

    monkeypatch.setattr(settings, "collections_file", "")
    monkeypatch.setattr(settings, "collections_json", "")
    n = len(app.state.collections.entries())
    monkeypatch.setattr(settings, "max_collections", n + 1)
    assert (await client.post("/v1/collections", json={"id": "under-cap"})).status_code == 201
    r = await client.post("/v1/collections", json={"id": "over-cap"})
    assert r.status_code == 507, r.text
    assert "needed 1, found 0" in r.json()["detail"]


async def test_create_persists_to_collections_file(client, monkeypatch, tmp_path):
    f = tmp_path / "acme.collections.json"
    monkeypatch.setattr(settings, "collections_file", str(f))
    await _register(client, EMB)
    cid = (
        await client.post("/v1/collections", json={"embedding": "emb-sfr", "chunk": CHUNK})
    ).json()["id"]
    data = json.loads(f.read_text())
    match = [d for d in data if d["id"] == cid]
    assert match and match[0]["embedding_model"] == "test/sfr"
    assert match[0]["chunk_overlap"] == 32 and match[0]["embedding_model_dim"] == 8


async def test_delete_drops_binding(client):
    await _register(client, EMB)
    cid = (
        await client.post("/v1/collections", json={"embedding": "emb-sfr", "chunk": CHUNK})
    ).json()["id"]
    d = await client.delete(f"/v1/collections/{cid}?purge=true")
    assert d.status_code == 200
    listed = {c["id"] for c in (await client.get("/v1/collections")).json()["collections"]}
    assert cid not in listed


async def test_delete_default_is_409(client):
    r = await client.delete("/v1/collections/default")
    assert r.status_code == 409


async def test_delete_unknown_is_404(client):
    r = await client.delete("/v1/collections/nope")
    assert r.status_code == 404


async def test_a_build_failure_withdraws_the_durable_reservation(
    client, monkeypatch, tmp_path
):
    """Reserving before the build inverts the crash window deliberately — but a
    build that RAISES must not leave the spec behind. It would consume a cap slot
    and, having no owner row yet, `enforce_access(..., "owner")` would refuse
    everyone but an admin: the creator could not delete what they just failed to
    create. Repeated failures would let any caller eat the whole budget with
    collections nobody can remove."""
    import json as _json

    from ragstack.api.routers import collections as router_mod

    f = _seed_durable(monkeypatch, tmp_path, 0, name="buildfail.collections.json")

    async def _boom(*a, **k):
        raise RuntimeError("qdrant unreachable")

    monkeypatch.setattr(router_mod, "build_collection_entry", _boom)
    with pytest.raises(RuntimeError):
        await client.post("/v1/collections", json={"id": "build-fails"})

    rows = _json.loads(f.read_text())
    assert not any(r["id"] == "build-fails" for r in rows), (
        "the durable reservation survived a failed build — it consumes a cap slot "
        "and has no owner row, so nobody but an admin can remove it"
    )


async def test_a_cancelled_build_withdraws_the_reservation(client, monkeypatch, tmp_path):
    """`asyncio.CancelledError` is a BaseException, so `except Exception` around
    the build did not catch it — and a cancellation (client disconnect, server
    timeout) is the MOST likely build failure under load, because the build is
    the slow part: two network round-trips ensuring the Qdrant collection and the
    ES index. Catching only Exception left exactly the leak the handler exists to
    prevent: a spec with no owner row, holding a cap slot nobody but an admin can
    reclaim."""
    import json as _json

    from ragstack.api.routers import collections as router_mod

    f = _seed_durable(monkeypatch, tmp_path, 0, name="cancelled.collections.json")

    async def _cancel(*a, **k):
        raise asyncio.CancelledError()

    monkeypatch.setattr(router_mod, "build_collection_entry", _cancel)
    with pytest.raises(asyncio.CancelledError):
        await client.post("/v1/collections", json={"id": "cancelled-build"})

    rows = _json.loads(f.read_text())
    assert not any(r["id"] == "cancelled-build" for r in rows), (
        "a cancelled build leaked the durable reservation"
    )


# --- #609: refuse a collection this deployment's ingest cannot populate -------

SEMANTIC = {"method": "semantic", "size": 512, "overlap": 0}


async def test_semantic_create_is_422_under_gowe(client, monkeypatch):
    """Creating it would promise a build the deployment cannot deliver.

    Under INGEST_BACKEND=gowe the ingest runs out of process, and the shard step
    cannot chunk semantically yet (#609). The reported failure was 20 documents
    refused on all three attempts, with nothing the user could change — the
    collection was already the wrong shape by the time they uploaded.
    """
    await _register(client, EMB)
    monkeypatch.setattr(settings, "ingest_backend", "gowe")
    r = await client.post("/v1/collections", json={"embedding": "emb-sfr", "chunk": SEMANTIC})
    assert r.status_code == 422, r.text
    detail = r.json()["detail"]
    assert "semantic" in detail and "fixed_token" in detail and "609" in detail
    # Refused, not created: the id must not appear in the registry.
    listed = (await client.get("/v1/collections")).json()["collections"]
    assert not any(c["chunk_method"] == "semantic" for c in listed)


async def test_semantic_create_is_allowed_on_a_local_backend(client, monkeypatch):
    """The control. Same body, same server, backend flipped — 201.

    Without this the test above passes just as well against a guard that refuses
    semantic everywhere, which would break every in-process semantic deployment.
    """
    await _register(client, EMB)
    monkeypatch.setattr(settings, "ingest_backend", "local")
    r = await client.post("/v1/collections", json={"embedding": "emb-sfr", "chunk": SEMANTIC})
    assert r.status_code == 201, r.text
    assert r.json()["chunk_method"] == "semantic"


async def test_omitted_chunk_is_guarded_on_the_resolved_default(client, monkeypatch):
    """The case a guard on `body.chunk` alone would miss.

    An omitted `chunk` resolves to CHUNK_METHOD before the collection's identity
    is derived, so on a deployment whose default is semantic this request — which
    names no chunk method at all — mints exactly the broken collection. Today's
    default is `fixed`, which is why guarding only the explicit field would have
    looked correct in every existing test.
    """
    await _register(client, EMB)
    monkeypatch.setattr(settings, "ingest_backend", "gowe")
    monkeypatch.setattr(settings, "chunk_method", "semantic")
    r = await client.post("/v1/collections", json={"embedding": "emb-sfr"})
    assert r.status_code == 422, r.text
    assert "semantic" in r.json()["detail"]

    # Control: the same omitted-chunk request under a supported default is fine.
    monkeypatch.setattr(settings, "chunk_method", "fixed_token")
    assert (await client.post("/v1/collections", json={"embedding": "emb-sfr"})).status_code == 201


async def test_unknown_method_is_still_400_not_422_under_gowe(client, monkeypatch):
    """The new guard must not take over the existing refusal's job.

    An unknown method is a 400 from `_validate_chunk`; reporting it as "this
    backend cannot run it" would send the caller after a capability problem when
    they have a typo.
    """
    await _register(client, EMB)
    monkeypatch.setattr(settings, "ingest_backend", "gowe")
    r = await client.post(
        "/v1/collections",
        json={"embedding": "emb-sfr", "chunk": {"method": "semantik", "size": 512, "overlap": 0}},
    )
    assert r.status_code == 400, r.text
    assert "unknown chunk method" in r.json()["detail"]


async def test_backend_name_is_normalised_before_the_guard(client, monkeypatch):
    """`INGEST_BACKEND=" GoWe "` is the same deployment as `gowe`.

    This is why the normalisation moved into one function: it was inlined in the
    backend factory and in the documents router, and this guard was the third
    caller. A copy that forgot `.strip().lower()` guards nothing while looking
    identical in review.
    """
    await _register(client, EMB)
    monkeypatch.setattr(settings, "ingest_backend", "  GoWe  ")
    r = await client.post("/v1/collections", json={"embedding": "emb-sfr", "chunk": SEMANTIC})
    assert r.status_code == 422, r.text


async def test_nonadmin_still_gets_403_before_the_422(client, monkeypatch):
    """Ordering: the build-spec override is admin-only, and that check comes first.

    A non-admin supplying `chunk` at all is a 403 regardless of the method, so the
    new guard must not intercept it and report a capability problem to someone who
    has an authorization one. The commit claimed this ordering; nothing asserted
    it until now.
    """
    from ragstack.api.security import ROLE_USER

    await _register(client, EMB)
    monkeypatch.setattr(settings, "ingest_backend", "gowe")
    monkeypatch.setattr(security.settings, "default_role", ROLE_USER)
    r = await client.post("/v1/collections", json={"embedding": "emb-sfr", "chunk": SEMANTIC})
    assert r.status_code == 403, r.text


async def test_flipping_the_setting_admits_semantic(client, monkeypatch):
    """The deploy interlock: the guard is a per-tenant setting, not a constant.

    Emptying a code constant was the wrong lever — it also gated the shard tool's
    own refusal, so a rolled image would still refuse and the roll could never be
    verified before flipping; and it assumes one worker fleet when this host has
    two image directories. With a setting, ragstack-ctl flips the tenant whose
    image carries the wiring, and flips it back with no release if the load check
    says no.
    """
    await _register(client, EMB)
    monkeypatch.setattr(settings, "ingest_backend", "gowe")
    monkeypatch.setattr(settings, "ingest_worker_unsupported_methods", "")
    r = await client.post("/v1/collections", json={"embedding": "emb-sfr", "chunk": SEMANTIC})
    assert r.status_code == 201, r.text
    assert r.json()["chunk_method"] == "semantic"


async def test_a_typo_in_the_setting_fails_the_boot(monkeypatch):
    """A guard that silently guards nothing is worse than no guard — and the place
    to say so is startup, not the first user's request.

    An operator who mistypes this during a rollout would otherwise believe
    semantic was blocked while every submission sailed through to a worker image
    that cannot run it.
    """
    from ragstack.api.deps import _validate_production_settings

    monkeypatch.setattr(settings, "ingest_worker_unsupported_methods", "semantik")
    with pytest.raises(ValueError, match="semantik"):
        _validate_production_settings()

    # Control: the real values boot fine, so the assertion is about the typo.
    monkeypatch.setattr(settings, "ingest_worker_unsupported_methods", "semantic,semantic_pooled")
    _validate_production_settings()


async def test_one_method_can_be_admitted_without_the_other(client, monkeypatch):
    """Per-method, so `semantic_pooled` can open while the 7x legacy path stays shut."""
    await _register(client, EMB)
    monkeypatch.setattr(settings, "ingest_backend", "gowe")
    monkeypatch.setattr(settings, "ingest_worker_unsupported_methods", "semantic")
    pooled = await client.post(
        "/v1/collections",
        json={"embedding": "emb-sfr", "chunk": {"method": "semantic_pooled", "size": 512, "overlap": 0}},
    )
    assert pooled.status_code == 201, pooled.text
    legacy = await client.post("/v1/collections", json={"embedding": "emb-sfr", "chunk": SEMANTIC})
    assert legacy.status_code == 422, legacy.text


# --- the tenant collection set and the "taken" answers ---------------------- #
#
# Keyed principals (the rest of this file is keyless-admin): `owner` and
# `stranger` are users, `admin` is an admin. A tenant listed in
# TENANT_COLLECTIONS creates only ids in its set, and every "this id is taken"
# answer is worded by what the caller can read — its set AND the ACL.

KEYS = {"owner": "k-owner", "stranger": "k-stranger", "admin": "k-admin"}
ACL_503 = "authorization store unavailable; refusing to serve (fail closed)"


@pytest.fixture
def _keyed(monkeypatch):
    from ragstack.api.security import ROLE_USER

    monkeypatch.setattr(security.settings, "api_keys", list(KEYS.values()))
    monkeypatch.setattr(
        security.settings,
        "api_key_tenants",
        {"k-owner": "owner", "k-stranger": "stranger", "k-admin": "admin"},
    )
    monkeypatch.setattr(security.settings, "api_key_roles", {"k-admin": ROLE_ADMIN})
    monkeypatch.setattr(security.settings, "default_role", ROLE_USER)
    monkeypatch.setattr(security.settings, "allow_user_collection_create", True)
    monkeypatch.setattr(security.settings, "tenant_collections", {})


def _h(who: str) -> dict:
    return {"X-API-Key": KEYS[who]}


def _bare_entry(cid: str, collection: str | None = None):
    from ragstack.api.collections import CollectionEntry
    from ragstack.api.main import app
    from tests.api.conftest import _StateRetriever

    return CollectionEntry(
        id=cid, label=cid, collection=collection or cid, model="test-model", dim=4,
        chunk_method="fixed", chunk_size=None, chunk_overlap=None, chunk_params={},
        is_shared_surface=False, retriever=_StateRetriever(),
        vector_store=app.state.vector_store, text_index=app.state.text_index,
    )


async def _owned_by(cid: str, subject: str, *, public: bool = False) -> None:
    from ragstack.acl_store import (
        GRANTEE_GROUP,
        GRANTEE_USER,
        PERM_OWNER,
        PERM_READ,
        PUBLIC_GROUP,
        get_acl_store,
    )

    store = get_acl_store()
    await store.grant(cid, GRANTEE_USER, subject, PERM_OWNER, granted_by=subject)
    if public:
        await store.grant(cid, GRANTEE_GROUP, PUBLIC_GROUP, PERM_READ, granted_by=subject)


async def test_confined_tenant_creates_only_ids_in_its_set(client, _keyed, monkeypatch):
    """A listed tenant is refused (403, the creation switch's status) for every
    id outside its set — the same body whether the id is free, taken by a
    public collection, or derived from the build spec — and creates an id in
    its set as anyone else would."""
    from ragstack.acl_store import get_acl_store
    from ragstack.api.main import app

    app.state.collections.add(_bare_entry("taken-lib"))
    await _owned_by("taken-lib", "owner", public=True)
    monkeypatch.setattr(
        security.settings, "tenant_collections", {"stranger": ["mine-lib"]}
    )

    free = await client.post("/v1/collections", json={"id": "other-lib"}, headers=_h("stranger"))
    taken = await client.post("/v1/collections", json={"id": "taken-lib"}, headers=_h("stranger"))
    derived = await client.post("/v1/collections", json={}, headers=_h("stranger"))
    for resp in (free, taken, derived):
        assert resp.status_code == 403, resp.text
        assert "TENANT_COLLECTIONS" in resp.json()["detail"]
    assert free.content == taken.content == derived.content
    assert not app.state.collections.has("other-lib")
    assert await get_acl_store().owner_of("other-lib") is None
    assert await get_acl_store().owner_of("taken-lib") == "owner"

    inside = await client.post("/v1/collections", json={"id": "mine-lib"}, headers=_h("stranger"))
    assert inside.status_code == 201, inside.text
    assert await get_acl_store().owner_of("mine-lib") == "stranger"

    # The set follows the tenant, not the role; an unlisted tenant is unaffected.
    unlisted = await client.post("/v1/collections", json={"id": "free-lib"}, headers=_h("owner"))
    assert unlisted.status_code == 201, unlisted.text
    monkeypatch.setattr(security.settings, "tenant_collections", {"admin": ["adm-lib"]})
    listed_admin = await client.post(
        "/v1/collections", json={"id": "else-lib"}, headers=_h("admin")
    )
    assert listed_admin.status_code == 403, listed_admin.text


async def test_taken_id_wording_follows_what_the_caller_can_read(client, _keyed, monkeypatch):
    """"already exists" is said only to a caller who can read the collection:
    inside its tenant collection set AND allowed by the ACL. Everyone else is
    told the id is unavailable."""
    from fastapi import HTTPException

    from ragstack.api.main import app
    from ragstack.api.routers.collections import _raise_id_taken
    from ragstack.api.security import ROLE_USER, Principal

    app.state.collections.add(_bare_entry("open-lib"))
    await _owned_by("open-lib", "owner", public=True)
    app.state.collections.add(_bare_entry("shut-lib"))
    await _owned_by("shut-lib", "owner")

    async def answer(who: str, cid: str) -> str:
        r = await client.post("/v1/collections", json={"id": cid}, headers=_h(who))
        assert r.status_code == 409, r.text
        return r.json()["detail"]

    assert "already exists" in await answer("stranger", "open-lib")  # public
    assert "already exists" in await answer("owner", "shut-lib")  # its owner
    assert "already exists" in await answer("admin", "shut-lib")
    private = await answer("stranger", "shut-lib")
    assert "already exists" not in private and "is unavailable" in private

    # Listed, with both ids in the set: the ACL decides, as above.
    monkeypatch.setattr(
        security.settings, "tenant_collections", {"stranger": ["open-lib", "shut-lib"]}
    )
    assert "already exists" in await answer("stranger", "open-lib")
    assert "is unavailable" in await answer("stranger", "shut-lib")

    # Listed, with the public id outside the set: not readable, so the shared
    # "taken" answer words it as unavailable.
    monkeypatch.setattr(security.settings, "tenant_collections", {"stranger": ["shut-lib"]})
    with pytest.raises(HTTPException) as exc:
        await _raise_id_taken(
            app.state.collections, Principal(tenant="stranger", role=ROLE_USER), "open-lib"
        )
    assert exc.value.status_code == 409
    assert "already exists" not in exc.value.detail
    assert "is unavailable" in exc.value.detail


async def test_registry_collision_uses_the_same_answer(client, _keyed, monkeypatch):
    """An id that turns out to be registered only when the built entry is added
    gets the pre-flight check's answer: "already exists" for a caller who can
    read it, "unavailable" for one who cannot."""
    from ragstack.api.main import app

    def collide(_entry):
        raise KeyError("racy-lib")

    monkeypatch.setattr(app.state.collections, "add", collide)

    user = await client.post("/v1/collections", json={"id": "racy-lib"}, headers=_h("stranger"))
    assert user.status_code == 409, user.text
    assert "already exists" not in user.text
    assert "is unavailable" in user.json()["detail"]

    admin = await client.post("/v1/collections", json={"id": "racy-lib"}, headers=_h("admin"))
    assert admin.status_code == 409, admin.text
    assert "already exists" in admin.json()["detail"]


async def test_same_spec_refusal_names_only_readable_collections(client, _keyed, monkeypatch):
    """A content-addressed create whose physical store is already served is
    refused; the refusal names the serving collections the caller can see and
    names none when it can see none of them."""
    from ragstack.api.main import app
    from ragstack.api.routers import collections as collections_router

    # Learn the physical name the server-default build spec derives (recorded
    # on a create that a tenant with an empty set is refused), then serve that
    # store under a private named id.
    derived: list[str] = []
    real_name = collections_router.collection_name

    def recording_name(*args, **kwargs):
        derived.append(real_name(*args, **kwargs))
        return derived[-1]

    monkeypatch.setattr(collections_router, "collection_name", recording_name)
    monkeypatch.setattr(security.settings, "tenant_collections", {"stranger": []})
    probe = await client.post("/v1/collections", json={}, headers=_h("stranger"))
    assert probe.status_code == 403, probe.text
    monkeypatch.setattr(security.settings, "tenant_collections", {})
    physical = derived[-1]
    app.state.collections.add(_bare_entry("hidden-lib", collection=physical))
    await _owned_by("hidden-lib", "owner")

    seen = await client.post("/v1/collections", json={}, headers=_h("owner"))
    assert seen.status_code == 409, seen.text
    assert "'hidden-lib'" in seen.json()["detail"]

    unseen = await client.post("/v1/collections", json={}, headers=_h("stranger"))
    assert unseen.status_code == 409, unseen.text
    detail = unseen.json()["detail"]
    assert "hidden-lib" not in detail
    assert "already served" in detail and "explicit 'id'" in detail

    # A listed tenant whose set holds the derived id but not the serving
    # collection sees none of them either, even when that collection is public.
    from ragstack.acl_store import GRANTEE_GROUP, PERM_READ, PUBLIC_GROUP, get_acl_store

    await get_acl_store().grant(
        "hidden-lib", GRANTEE_GROUP, PUBLIC_GROUP, PERM_READ, granted_by="owner"
    )
    public = await client.post("/v1/collections", json={}, headers=_h("stranger"))
    assert "'hidden-lib'" in public.json()["detail"]
    monkeypatch.setattr(security.settings, "tenant_collections", {"stranger": [physical]})
    confined = await client.post("/v1/collections", json={}, headers=_h("stranger"))
    assert confined.status_code == 409, confined.text
    assert "hidden-lib" not in confined.json()["detail"]
    assert "already served" in confined.json()["detail"]


async def test_taken_id_answers_503_when_the_acl_store_cannot_answer(
    client, _keyed, monkeypatch
):
    """A store that cannot answer is the one authorization 503, with the text
    every other route uses; an admin's answer needs no store."""
    from ragstack.acl_store import get_acl_store
    from ragstack.api.main import app

    app.state.collections.add(_bare_entry("shut-lib"))
    await _owned_by("shut-lib", "owner")

    async def boom(*_a, **_k):
        raise ConnectionError("acl db down")

    monkeypatch.setattr(get_acl_store(), "owner_of", boom)
    monkeypatch.setattr(get_acl_store(), "grants_for_subject", boom)

    user = await client.post("/v1/collections", json={"id": "shut-lib"}, headers=_h("stranger"))
    assert user.status_code == 503, user.text
    assert user.json()["detail"] == ACL_503
    admin = await client.post("/v1/collections", json={"id": "shut-lib"}, headers=_h("admin"))
    assert admin.status_code == 409, admin.text
    assert "already exists" in admin.json()["detail"]
