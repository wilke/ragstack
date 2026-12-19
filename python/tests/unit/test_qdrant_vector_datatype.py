"""#1059: the Qdrant vector storage type a NEW collection is created with.

``QDRANT_VECTOR_DATATYPE`` = ``float16`` (the SETTING's default) | ``float32``
(the opt-out). The STORE's constructor default stays ``float32`` and leaves the
create request exactly as it was (no ``datatype`` key) for direct callers;
float16 sends ``Datatype.FLOAT16``. An existing collection of another type is
used as it is: ONE warning per store instance when the configured type is
explicit (recorded on the registry row), one INFO line when it is only the
process fallback (a row recording none). No real Qdrant: the client is a fake.
"""
from __future__ import annotations

import asyncio
import logging
from types import SimpleNamespace
from typing import Any

import pytest

pytest.importorskip("qdrant_client")

from qdrant_client.models import Datatype, Distance, VectorParams  # noqa: E402

from ragstack.config import QDRANT_VECTOR_DATATYPES, Settings  # noqa: E402
from ragstack.stores.errors import VectorDimMismatch  # noqa: E402
from ragstack.stores.qdrant import (  # noqa: E402
    _CREATE_DATATYPES,
    QdrantVectorStore,
    _existing_vector_datatype,
)

DEAD = "http://127.0.0.1:1"
QLOG = "ragstack.stores.qdrant"


class _FakeClient:
    """Just what ensure_collection touches. ``existing`` maps a collection name
    to its ``vectors`` config object as Qdrant's get_collection reports it."""

    def __init__(self, existing: dict[str, Any] | None = None) -> None:
        self.existing = dict(existing or {})
        self.create_calls: list[dict[str, Any]] = []

    async def get_collections(self):
        return SimpleNamespace(collections=[SimpleNamespace(name=n) for n in self.existing])

    async def get_collection(self, name):
        return SimpleNamespace(config=SimpleNamespace(params=SimpleNamespace(
            vectors=self.existing[name])))

    async def create_collection(self, **kwargs):
        self.create_calls.append(kwargs)
        self.existing[kwargs["collection_name"]] = kwargs["vectors_config"]

    async def create_payload_index(self, **_kw):
        return None


def _store(client: _FakeClient, **kw: Any) -> QdrantVectorStore:
    s = QdrantVectorStore(url=DEAD, collection="c", vector_size=4, **kw)
    s._client = client  # no network
    return s


def _vectors(size: int = 4, datatype: Any = None) -> SimpleNamespace:
    """A single unnamed vectors config; ``datatype=None`` = the field absent,
    which is how Qdrant reports a collection created without one."""
    if datatype is None:
        return SimpleNamespace(size=size)
    return SimpleNamespace(size=size, datatype=datatype)


# --------------------------------------------------------------------------- #
# create path
# --------------------------------------------------------------------------- #

def test_constructor_default_sends_no_datatype() -> None:
    """The STORE's own default (scratch / eval callers that pass nothing) is
    Qdrant's default: float32, no `datatype` key. Production paths always pass
    the resolved value (see the wiring tests below)."""
    client = _FakeClient()
    s = _store(client)
    assert s.vector_datatype == "float32"
    asyncio.run(s.ensure_collection())
    [call] = client.create_calls
    cfg = call["vectors_config"]
    # Byte-for-byte the pre-#1059 request: the same model, no `datatype` set, and
    # nothing about it on the wire.
    assert cfg == VectorParams(size=4, distance=Distance.COSINE)
    assert "datatype" not in cfg.model_fields_set
    assert cfg.datatype is None
    assert "datatype" not in cfg.model_dump(exclude_unset=True)
    assert set(call) == {"collection_name", "vectors_config"}
    assert s.stored_vector_datatype == "float32"


def test_explicit_float32_is_the_default_request() -> None:
    client = _FakeClient()
    asyncio.run(_store(client, vector_datatype="float32").ensure_collection())
    assert client.create_calls[0]["vectors_config"] == VectorParams(
        size=4, distance=Distance.COSINE)


def test_float16_create_sends_datatype_float16() -> None:
    client = _FakeClient()
    s = _store(client, vector_datatype="float16")
    asyncio.run(s.ensure_collection())
    [call] = client.create_calls
    cfg = call["vectors_config"]
    assert cfg.datatype == Datatype.FLOAT16
    assert cfg.size == 4 and cfg.distance == Distance.COSINE
    assert cfg.model_dump(exclude_unset=True)["datatype"] == Datatype.FLOAT16
    assert s.stored_vector_datatype == "float16"


def test_store_normalises_case() -> None:
    assert _store(_FakeClient(), vector_datatype="FLOAT16").vector_datatype == "float16"


@pytest.mark.parametrize("bad", ["uint8", "float64", "half", ""])
def test_store_refuses_an_unknown_datatype(bad: str) -> None:
    with pytest.raises(ValueError, match="float32|float16"):
        _store(_FakeClient(), vector_datatype=bad)


# --------------------------------------------------------------------------- #
# existing collection
# --------------------------------------------------------------------------- #

def test_absent_datatype_reads_as_float32_and_matches_the_default(caplog) -> None:
    client = _FakeClient({"c": _vectors()})
    s = _store(client)
    with caplog.at_level(logging.WARNING, logger=QLOG):
        asyncio.run(s.ensure_collection())
    assert client.create_calls == []
    assert s.stored_vector_datatype == "float32"
    assert not [r for r in caplog.records if "QDRANT_VECTOR_DATATYPE" in r.getMessage()]


def test_matching_float16_collection_does_not_warn(caplog) -> None:
    client = _FakeClient({"c": _vectors(datatype=Datatype.FLOAT16)})
    s = _store(client, vector_datatype="float16")
    with caplog.at_level(logging.WARNING, logger=QLOG):
        asyncio.run(s.ensure_collection())
    assert s.stored_vector_datatype == "float16"
    assert not [r for r in caplog.records if "QDRANT_VECTOR_DATATYPE" in r.getMessage()]


@pytest.mark.parametrize(("stored", "stored_name", "configured"), [
    (None, "float32", "float16"),                  # absent → float32, configured half
    (Datatype.FLOAT16, "float16", "float32"),      # the genslm case: pre-created half
    (Datatype.UINT8, "uint8", "float32"),          # a type we never create still reads
])
def test_mismatch_warns_once_and_does_not_raise(caplog, stored, stored_name, configured) -> None:
    client = _FakeClient({"c": _vectors(datatype=stored)})
    s = _store(client, vector_datatype=configured)
    with caplog.at_level(logging.WARNING, logger=QLOG):
        asyncio.run(s.ensure_collection())
        asyncio.run(s.ensure_collection())  # called again: still one warning
    assert client.create_calls == []  # never re-created or converted
    assert s.stored_vector_datatype == stored_name
    warnings = [r for r in caplog.records
                if r.levelno == logging.WARNING and "QDRANT_VECTOR_DATATYPE" in r.getMessage()]
    assert len(warnings) == 1
    msg = warnings[0].getMessage()
    assert "'c'" in msg and stored_name in msg and configured in msg
    assert "in place" in msg and "re-create" in msg


def test_a_second_instance_warns_again(caplog) -> None:
    """Once per INSTANCE, not per process: a rebuilt store says it again."""
    client = _FakeClient({"c": _vectors(datatype=Datatype.FLOAT16)})
    with caplog.at_level(logging.WARNING, logger=QLOG):
        asyncio.run(_store(client).ensure_collection())
        asyncio.run(_store(client).ensure_collection())
    assert len([r for r in caplog.records if "QDRANT_VECTOR_DATATYPE" in r.getMessage()]) == 2


def test_dim_mismatch_is_still_fatal_whatever_the_datatype() -> None:
    client = _FakeClient({"c": _vectors(size=8, datatype=Datatype.FLOAT16)})
    with pytest.raises(VectorDimMismatch):
        asyncio.run(_store(client, vector_datatype="float16").ensure_collection())


def test_stored_datatype_is_none_before_ensure_collection() -> None:
    assert _store(_FakeClient()).stored_vector_datatype is None


@pytest.mark.parametrize(("vectors", "want"), [
    (None, None),                                               # no config at all
    (SimpleNamespace(), None),                                  # no size: unknown shape
    (_vectors(), "float32"),                                    # absent field
    (_vectors(datatype=Datatype.FLOAT16), "float16"),
    (_vectors(datatype="float16"), "float16"),                  # a raw string
    ({"": _vectors(datatype=Datatype.FLOAT16)}, "float16"),     # one named vector
    ({"a": _vectors(), "b": _vectors()}, None),                 # several: not guessed
    (VectorParams(size=4, distance=Distance.COSINE), "float32"),
    (VectorParams(size=4, distance=Distance.COSINE, datatype=Datatype.FLOAT16), "float16"),
])
def test_existing_vector_datatype_shapes(vectors, want) -> None:
    info = SimpleNamespace(config=SimpleNamespace(params=SimpleNamespace(vectors=vectors)))
    assert _existing_vector_datatype(info) == want


def test_existing_vector_datatype_tolerates_a_partial_reply() -> None:
    assert _existing_vector_datatype(SimpleNamespace()) is None
    assert _existing_vector_datatype(None) is None


# --------------------------------------------------------------------------- #
# the setting
# --------------------------------------------------------------------------- #

def test_setting_defaults_to_float16(monkeypatch) -> None:
    """Owner decision: the embedders in use compute in half precision, so a
    tenant that sets nothing creates float16 collections; float32 is the opt-out."""
    monkeypatch.delenv("QDRANT_VECTOR_DATATYPE", raising=False)
    assert Settings().qdrant_vector_datatype == "float16"
    # The two spellings of the allowed set (config stays qdrant-client-free).
    assert QDRANT_VECTOR_DATATYPES == _CREATE_DATATYPES == ("float32", "float16")


@pytest.mark.parametrize(("raw", "want"), [
    ("float16", "float16"), ("FLOAT16", "float16"), ("Float32", "float32"), (" float16 ", "float16"),
])
def test_setting_from_env_is_case_insensitive(monkeypatch, raw, want) -> None:
    monkeypatch.setenv("QDRANT_VECTOR_DATATYPE", raw)
    assert Settings().qdrant_vector_datatype == want


@pytest.mark.parametrize("bad", ["uint8", "float64", "fp16", ""])
def test_setting_refuses_other_values_naming_the_allowed_ones(monkeypatch, bad) -> None:
    monkeypatch.setenv("QDRANT_VECTOR_DATATYPE", bad)
    with pytest.raises(ValueError) as e:
        Settings()
    assert "QDRANT_VECTOR_DATATYPE" in str(e.value)
    assert "float32|float16" in str(e.value)


# --------------------------------------------------------------------------- #
# wiring: every API-side QdrantVectorStore that may create a collection
# --------------------------------------------------------------------------- #

@pytest.mark.parametrize("datatype", ["float32", "float16"])
def test_api_default_collection_store_carries_the_setting(monkeypatch, datatype) -> None:
    from ragstack.api import deps

    monkeypatch.setattr(deps.settings, "vector_backend", "qdrant")
    monkeypatch.setattr(deps.settings, "qdrant_url", DEAD)
    monkeypatch.setattr(deps.settings, "qdrant_collection_routes", {})
    monkeypatch.setattr(deps.settings, "qdrant_vector_datatype", datatype)
    vs = deps._build_vector_store()
    assert isinstance(vs, QdrantVectorStore)
    assert vs.vector_datatype == datatype


@pytest.mark.parametrize("datatype", ["float32", "float16"])
def test_api_registry_store_for_a_null_row_ignores_the_setting(monkeypatch, datatype) -> None:
    """``_vector_store_for`` builds the store for registry entries at startup
    AND for ``POST /v1/collections``. A row recording no type predates the
    field, so a create uses float32 (legacy), never the tenant setting."""
    from ragstack.api import deps

    monkeypatch.setattr(deps.settings, "vector_backend", "qdrant")
    monkeypatch.setattr(deps.settings, "qdrant_url", DEAD)
    monkeypatch.setattr(deps.settings, "qdrant_collection_routes", {})
    monkeypatch.setattr(deps.settings, "qdrant_vector_datatype", datatype)
    vs = deps._vector_store_for("phys_x", dim=4)
    assert isinstance(vs, QdrantVectorStore)
    assert vs.vector_datatype == "float32"
    assert vs.vector_datatype_explicit is False


# --------------------------------------------------------------------------- #
# wiring: the bulk loaders read the setting through their resolved target
# --------------------------------------------------------------------------- #

def _target_settings(**over: Any) -> SimpleNamespace:
    base = {
        "qdrant_url": DEAD, "qdrant_collection_routes": {},
        "elasticsearch_url": DEAD, "es_collection_routes": {},
    }
    base.update(over)
    return SimpleNamespace(**base)


def _cspec():
    from ragstack.collection_store import CollectionSpec

    return CollectionSpec(id="corpus", collection="store_a", embedding_model="m",
                          embedding_model_dim=4, chunk_method="fixed_token",
                          chunk_size=256, chunk_overlap=32)


def test_target_null_row_ignores_the_process_setting() -> None:
    """A row recording no type is legacy: float32, non-explicit, whatever the
    resolving process's QDRANT_VECTOR_DATATYPE says."""
    from ragstack.ops import ingest_target as it

    t = it.target_from_spec(_cspec(), _target_settings(qdrant_vector_datatype="float16"))
    assert t.qdrant_vector_datatype == "float32"
    assert t.qdrant_vector_datatype_explicit is False


def test_target_without_the_setting_defaults_to_float32() -> None:
    """A settings stand-in that predates #1059 (or a positional IngestTarget)."""
    from ragstack.ops import ingest_target as it

    assert it.target_from_spec(_cspec(), _target_settings()).qdrant_vector_datatype == "float32"
    assert it.IngestTarget("c", _cspec(), DEAD, "store_a", "idx").qdrant_vector_datatype == "float32"


def test_target_reads_the_real_settings_object(monkeypatch) -> None:
    from ragstack.ops import ingest_target as it

    monkeypatch.setenv("QDRANT_VECTOR_DATATYPE", "FLOAT16")
    s = Settings(qdrant_url=DEAD, elasticsearch_url=DEAD)
    assert it.target_from_spec(_cspec(), s).qdrant_vector_datatype == "float32"
    typed = _cspec_typed("float16")
    assert it.target_from_spec(typed, s).qdrant_vector_datatype == "float16"


class _Stop(Exception):
    """Raised by the store spy: the loader got as far as building the store."""


def _load_script(name: str, monkeypatch):
    import importlib.util
    import sys
    from pathlib import Path

    path = Path(__file__).resolve().parents[2] / "scripts" / f"{name}.py"
    modname = f"_t1059_{name}"
    spec = importlib.util.spec_from_file_location(modname, path)
    assert spec is not None and spec.loader is not None
    mod = importlib.util.module_from_spec(spec)
    monkeypatch.setitem(sys.modules, modname, mod)
    spec.loader.exec_module(mod)
    return mod


def _spy(seen: list[dict[str, Any]]):
    def _make(*_a: Any, **kw: Any) -> Any:
        seen.append(kw)
        raise _Stop
    return _make


class _Embedder:
    async def embed(self, texts: list[str]) -> list[list[float]]:
        return [[0.1, 0.2, 0.3, 0.4] for _ in texts]


def _target(datatype: str):
    """A target whose registry row RECORDS ``datatype``; the process setting
    is the other type, to prove it is not what the loader uses."""
    from ragstack.ops import ingest_target as it

    other = "float32" if datatype == "float16" else "float16"
    return it.target_from_spec(_cspec_typed(datatype),
                               _target_settings(qdrant_vector_datatype=other))


@pytest.mark.parametrize("datatype", ["float32", "float16"])
def test_ingest_shard_creates_with_the_target_datatype(monkeypatch, tmp_path, datatype) -> None:
    import httpx

    mod = _load_script("ingest_shard", monkeypatch)
    seen: list[dict[str, Any]] = []
    monkeypatch.setattr(mod, "QdrantVectorStore", _spy(seen))
    monkeypatch.setattr(mod, "_build_embedder", lambda args, http: _Embedder())
    shard = tmp_path / "s.jsonl"
    shard.write_text("")
    args = mod.parse_args([str(shard), "--qdrant-url", DEAD, "--es-url", DEAD,
                           "--chunk-method", "fixed_token", "--chunk-size", "256",
                           "--chunk-overlap", "32"])

    async def _go() -> None:
        async with httpx.AsyncClient() as http:
            await mod._build_pipeline(args, http, target=_target(datatype))

    with pytest.raises(_Stop):
        asyncio.run(_go())
    assert seen[0]["vector_datatype"] == datatype


@pytest.mark.parametrize("datatype", ["float32", "float16"])
def test_load_embeddings_creates_with_the_target_datatype(monkeypatch, tmp_path, datatype) -> None:
    import json

    mod = _load_script("load_embeddings", monkeypatch)
    seen: list[dict[str, Any]] = []
    monkeypatch.setattr(mod, "QdrantVectorStore", _spy(seen))
    emb = tmp_path / "e.jsonl"
    emb.write_text(json.dumps({"schema": "ragstack.embedding_file/v1", "tenant": "public",
                               "dim": 4, "count": 0}) + "\n")
    args = mod.parse_args([str(emb), "--qdrant-url", DEAD, "--es-url", DEAD])
    with pytest.raises(_Stop):
        asyncio.run(mod._build_pipeline(args, target=_target(datatype)))
    assert seen[0]["vector_datatype"] == datatype


@pytest.mark.parametrize("datatype", ["float32", "float16"])
def test_ingest_chunks_creates_with_the_target_datatype(monkeypatch, datatype) -> None:
    import argparse
    from pathlib import Path

    mod = _load_script("ingest_chunks", monkeypatch)
    seen: list[dict[str, Any]] = []
    monkeypatch.setattr(mod, "QdrantVectorStore", _spy(seen))
    monkeypatch.setattr(mod, "make_embedder", lambda **kw: _Embedder())
    example = Path(__file__).resolve().parents[2] / "scripts" / "example_chunks.json"
    args = argparse.Namespace(input=example, tenant="public", embedding_url=[DEAD],
                              embedding_api="openai", embedding_model="m", batch_size=8,
                              embedding_max_concurrency=1)
    with pytest.raises(_Stop):
        asyncio.run(mod.run(args, _target(datatype)))
    assert seen[0]["vector_datatype"] == datatype


@pytest.mark.parametrize("datatype", ["float32", "float16"])
def test_ingest_jsonl_creates_with_the_target_datatype(monkeypatch, tmp_path, datatype) -> None:
    from tests.unit.test_ingest_jsonl_reingest import _args, ingest_jsonl

    seen: list[dict[str, Any]] = []
    monkeypatch.setattr(ingest_jsonl, "QdrantVectorStore", _spy(seen))
    monkeypatch.setattr(ingest_jsonl, "make_embedder", lambda **kw: _Embedder())
    corpus = tmp_path / "c.jsonl"
    corpus.write_text("")
    with pytest.raises(_Stop):
        asyncio.run(ingest_jsonl.run(_args(corpus), _target(datatype)))
    assert seen[0]["vector_datatype"] == datatype


# --------------------------------------------------------------------------- #
# per-collection type (#1059 part 2): the registry entry's recorded
# `vector_datatype` wins over the process setting; NULL rows fall back
# --------------------------------------------------------------------------- #

def _cspec_typed(datatype: str | None, **over: Any):
    from ragstack.collection_store import CollectionSpec

    base: dict[str, Any] = {"id": "corpus", "collection": "store_a", "embedding_model": "m",
                            "embedding_model_dim": 4, "chunk_method": "fixed_token",
                            "chunk_size": 256, "chunk_overlap": 32}
    base.update(over)
    return CollectionSpec(**base, vector_datatype=datatype)


@pytest.mark.parametrize(("recorded", "process", "want"), [
    ("float16", "float32", "float16"),   # the GoWe worker case: env has no tenant setting
    ("float32", "float16", "float32"),   # the registry wins in both directions
    ("float16", "float16", "float16"),
    (None, "float16", "float32"),        # NULL row: legacy float32, never the setting
    (None, "float32", "float32"),
])
def test_target_takes_the_registry_value_over_the_process_setting(recorded, process, want) -> None:
    from ragstack.ops import ingest_target as it

    t = it.target_from_spec(_cspec_typed(recorded),
                            _target_settings(qdrant_vector_datatype=process))
    assert t.qdrant_vector_datatype == want


def test_target_null_row_and_settings_without_the_field_default_to_float32() -> None:
    from ragstack.ops import ingest_target as it

    assert it.target_from_spec(_cspec_typed(None), _target_settings()).qdrant_vector_datatype \
        == "float32"
    # a duck-typed spec that predates the field entirely
    spec = SimpleNamespace(id="corpus", collection="store_a", es_index=lambda: "store_a")
    t = it.target_from_spec(spec, _target_settings(qdrant_vector_datatype="float16"))
    assert t.qdrant_vector_datatype == "float32"
    assert t.qdrant_vector_datatype_explicit is False


@pytest.mark.parametrize("process", ["float16", "float32", None])
def test_vector_datatype_for_null_row_is_legacy_float32(process) -> None:
    """The loader rule: the recorded value wins; a NULL row is float32 and not
    explicit, whatever the resolving process's QDRANT_VECTOR_DATATYPE says."""
    from ragstack.ops import ingest_target as it

    over = {} if process is None else {"qdrant_vector_datatype": process}
    s = _target_settings(**over)
    assert it._vector_datatype_for(_cspec_typed(None), s) == "float32"
    assert it._vector_datatype_for(_cspec_typed("float16"), s) == "float16"
    t = it.target_from_spec(_cspec_typed(None), s)
    assert (t.qdrant_vector_datatype, t.qdrant_vector_datatype_explicit) == ("float32", False)


@pytest.mark.parametrize("raw,want", [("float16", "float16"), ("FLOAT16", "float16"),
                                      (" float32 ", "float32"), (None, None)])
def test_spec_normalises_a_hand_edited_value(raw, want) -> None:
    assert _cspec_typed(raw).vector_datatype == want


@pytest.mark.parametrize("bad", ["uint8", "float64", "", "fp16", 16])
def test_spec_refuses_other_values(bad) -> None:
    from pydantic import ValidationError

    with pytest.raises(ValidationError, match="vector_datatype"):
        _cspec_typed(bad)


def test_vector_datatype_is_not_identity() -> None:
    """Same vectors, different storage width: the content address and the
    physical name do not move (renaming would orphan existing collections)."""
    a, b, n = _cspec_typed("float32"), _cspec_typed("float16"), _cspec_typed(None)
    assert a.spec_hash() == b.spec_hash() == n.spec_hash()
    assert a.collection == b.collection == n.collection
    assert a.es_index() == b.es_index()


def _sqlite_registry(tmp_path, *specs) -> str:
    from ragstack.collection_store import SqliteCollectionStore

    path = str(tmp_path / "registry.sqlite")
    store = SqliteCollectionStore(path)

    async def _put() -> None:
        for s in specs:
            await store.put(s)
        await store.close()

    asyncio.run(_put())
    return path


def _worker_settings(monkeypatch, path: str, process: str | None = "float32") -> Settings:
    """A GoWe worker's view: it reads the tenant's registry, but its env carries
    none of the tenant's settings. ``process`` is the worker's own
    QDRANT_VECTOR_DATATYPE — float32 by default here (an opt-out env, or the
    pre-flip default) so that a float16 registry value is visibly the winner;
    ``None`` = unset, i.e. the code default (float16)."""
    if process is None:
        monkeypatch.delenv("QDRANT_VECTOR_DATATYPE", raising=False)
    else:
        monkeypatch.setenv("QDRANT_VECTOR_DATATYPE", process)
    s = Settings(collection_store_backend="sqlite", collection_store_path=path,
                 qdrant_url=DEAD, elasticsearch_url=DEAD)
    assert s.qdrant_vector_datatype == (process or "float16")
    return s


def test_sqlite_registry_round_trips_the_type_and_null(tmp_path) -> None:
    from ragstack.collection_store import SqliteCollectionStore

    path = _sqlite_registry(tmp_path, _cspec_typed("float16", id="half", collection="p_half"),
                            _cspec_typed(None, id="legacy", collection="p_legacy"))

    async def _read():
        store = SqliteCollectionStore(path)
        try:
            return {s.id: s for s in await store.list_specs()}
        finally:
            await store.close()

    specs = asyncio.run(_read())
    assert specs["half"].vector_datatype == "float16"
    assert specs["legacy"].vector_datatype is None


def test_sqlite_table_from_before_the_column_is_widened_and_reads_null(tmp_path) -> None:
    """The additive migration: an older `collections` table gains the nullable
    column; its existing rows read as "not recorded"."""
    import sqlite3

    from ragstack.collection_store import _COLLECTIONS_DDL, SqliteCollectionStore

    path = str(tmp_path / "old.sqlite")
    old_ddl = _COLLECTIONS_DDL.replace("  vector_datatype TEXT,", "")
    assert old_ddl != _COLLECTIONS_DDL
    with sqlite3.connect(path) as conn:
        conn.execute(old_ddl)
        conn.execute("INSERT INTO collections (id, collection, embedding_model_dim) "
                     "VALUES ('old', 'p_old', 4)")

    async def _go():
        store = SqliteCollectionStore(path)
        try:
            return await store.list_specs()
        finally:
            await store.close()

    [spec] = asyncio.run(_go())
    assert spec.id == "old" and spec.vector_datatype is None
    with sqlite3.connect(path) as conn:
        cols = {r[1] for r in conn.execute("PRAGMA table_info(collections)")}
    assert "vector_datatype" in cols


def test_json_registry_row_carries_the_type_only_when_set() -> None:
    from ragstack.collection_store import spec_row

    assert spec_row(_cspec_typed("float16"))["vector_datatype"] == "float16"
    assert "vector_datatype" not in spec_row(_cspec_typed(None))


def test_resolve_through_the_registry_takes_the_recorded_type(monkeypatch, tmp_path) -> None:
    from ragstack.ops import ingest_target as it

    path = _sqlite_registry(tmp_path, _cspec_typed("float16", id="half", collection="p_half"),
                            _cspec_typed(None, id="legacy", collection="p_legacy"))
    s = _worker_settings(monkeypatch, path)
    assert it.resolve("half", settings=s).qdrant_vector_datatype == "float16"
    assert it.resolve("half", settings=s).qdrant_vector_datatype_explicit is True
    assert it.resolve_by_store_name("p_half", settings=s).qdrant_vector_datatype == "float16"
    assert it.resolve("legacy", settings=s).qdrant_vector_datatype == "float32"
    assert it.resolve("legacy", settings=s).qdrant_vector_datatype_explicit is False


def test_recorded_float32_survives_a_float16_worker_default(monkeypatch, tmp_path) -> None:
    """The other direction under the new default: a collection created float32
    (an opted-out tenant, or an explicit request) is re-created float32 by a
    worker whose env has nothing set (code default float16)."""
    from ragstack.ops import ingest_target as it

    path = _sqlite_registry(tmp_path, _cspec_typed("float32", id="full", collection="c"))
    target = it.resolve("full", settings=_worker_settings(monkeypatch, path, process=None))
    assert target.qdrant_vector_datatype == "float32"
    client = _FakeClient()
    asyncio.run(_store(client, vector_datatype=target.qdrant_vector_datatype,
                       vector_datatype_explicit=target.qdrant_vector_datatype_explicit)
                .ensure_collection())
    assert client.create_calls[0]["vectors_config"] == VectorParams(
        size=4, distance=Distance.COSINE)


def test_restore_after_eviction_recreates_with_the_registry_type(monkeypatch, tmp_path) -> None:
    """Addendum case A: evict dropped the Qdrant collection; restore-collection
    runs ``load_embeddings.py --replay`` in a worker whose env has no tenant
    setting. The store it builds (whose ensure_collection re-creates the
    collection) must carry the registry's float16, not float32."""
    import ragstack.config as config_mod

    mod = _load_script("load_embeddings", monkeypatch)
    monkeypatch.setattr(config_mod.settings, "graph_backend", "memory")  # no graph leg
    seen: list[dict[str, Any]] = []
    monkeypatch.setattr(mod, "QdrantVectorStore", _spy(seen))
    path = _sqlite_registry(tmp_path, _cspec_typed("float16", id="half", collection="p_half"))
    s = _worker_settings(monkeypatch, path)
    target = mod.ingest_target.resolve("half", settings=s)
    version = tmp_path / "versions" / "1"
    version.mkdir(parents=True)
    # _replay verified the version before this runs; a tombstone-only manifest
    # carries no geometry, so the registry entry's dim applies.
    monkeypatch.setattr("ragstack.ingestion.archive.read_manifest", lambda vdir: {})
    args = mod.parse_args(["--replay", str(version), "--qdrant-url", DEAD, "--es-url", DEAD])
    with pytest.raises(_Stop):
        asyncio.run(mod._build_pipeline(args, target=target))
    assert seen[0]["collection"] == "p_half"
    assert seen[0]["vector_datatype"] == "float16"


def test_restore_recreates_the_physical_collection_as_float16(monkeypatch, tmp_path) -> None:
    """Case A at the store: the collection is gone, the store built from the
    resolved target creates it with Datatype.FLOAT16."""
    from ragstack.ops import ingest_target as it

    path = _sqlite_registry(tmp_path, _cspec_typed("float16", id="half", collection="c"))
    target = it.resolve("half", settings=_worker_settings(monkeypatch, path))
    client = _FakeClient()  # evicted: no collection
    s = _store(client, vector_datatype=target.qdrant_vector_datatype)
    asyncio.run(s.ensure_collection())
    [call] = client.create_calls
    assert call["vectors_config"].datatype == Datatype.FLOAT16


def test_first_gowe_ingest_creates_with_the_registry_type(monkeypatch, tmp_path) -> None:
    """Addendum case B: POST /v1/collections recorded float16 but its
    best-effort physical create failed; the first GoWe ingest (ingest_shard in
    a worker without the tenant setting) is the one that creates it."""
    import httpx

    mod = _load_script("ingest_shard", monkeypatch)
    seen: list[dict[str, Any]] = []
    monkeypatch.setattr(mod, "QdrantVectorStore", _spy(seen))
    monkeypatch.setattr(mod, "_build_embedder", lambda args, http: _Embedder())
    path = _sqlite_registry(tmp_path, _cspec_typed("float16", id="half", collection="p_half"))
    target = mod.ingest_target.resolve("half", settings=_worker_settings(monkeypatch, path))
    shard = tmp_path / "s.jsonl"
    shard.write_text("")
    args = mod.parse_args([str(shard), "--qdrant-url", DEAD, "--es-url", DEAD,
                           "--chunk-method", "fixed_token", "--chunk-size", "256",
                           "--chunk-overlap", "32"])

    async def _go() -> None:
        async with httpx.AsyncClient() as http:
            await mod._build_pipeline(args, http, target=target)

    with pytest.raises(_Stop):
        asyncio.run(_go())
    assert seen[0]["vector_datatype"] == "float16"


def test_job_into_an_existing_float16_collection_does_not_warn(
    monkeypatch, tmp_path, caplog
) -> None:
    """Addendum case C: a worker without the tenant setting writes into an
    existing float16 collection the registry says is float16 — no mismatch
    warning. A NULL row in the same situation (its type is only the worker's
    fallback) gets one INFO line, not a warning."""
    from ragstack.ops import ingest_target as it

    path = _sqlite_registry(tmp_path, _cspec_typed("float16", id="half", collection="c"),
                            _cspec_typed(None, id="legacy", collection="c_legacy"))
    s = _worker_settings(monkeypatch, path)
    half = it.resolve("half", settings=s)
    client = _FakeClient({"c": _vectors(datatype=Datatype.FLOAT16)})
    store = _store(client, vector_datatype=half.qdrant_vector_datatype,
                   vector_datatype_explicit=half.qdrant_vector_datatype_explicit)
    with caplog.at_level(logging.INFO, logger=QLOG):
        asyncio.run(store.ensure_collection())
    assert client.create_calls == []
    assert store.stored_vector_datatype == "float16"
    assert not [r for r in caplog.records if "QDRANT_VECTOR_DATATYPE" in r.getMessage()]

    legacy = it.resolve("legacy", settings=s)
    assert legacy.qdrant_vector_datatype == "float32"
    assert legacy.qdrant_vector_datatype_explicit is False
    client2 = _FakeClient({"c": _vectors(datatype=Datatype.FLOAT16)})
    caplog.clear()
    with caplog.at_level(logging.INFO, logger=QLOG):
        asyncio.run(_store(client2, vector_datatype=legacy.qdrant_vector_datatype,
                           vector_datatype_explicit=legacy.qdrant_vector_datatype_explicit)
                    .ensure_collection())
    assert not [r for r in caplog.records if r.levelno >= logging.WARNING]
    assert len([r for r in caplog.records if "no type recorded" in r.getMessage()]) == 1
    assert client2.create_calls == []


# --------------------------------------------------------------------------- #
# per-collection type: the API's store builder
# --------------------------------------------------------------------------- #

@pytest.mark.parametrize(("recorded", "process", "want"), [
    ("float16", "float32", "float16"),
    ("float32", "float16", "float32"),
    (None, "float16", "float32"),   # NULL row: legacy float32, never the setting
    (None, "float32", "float32"),
])
def test_api_store_builder_takes_the_entry_value(monkeypatch, recorded, process, want) -> None:
    from ragstack.api import deps

    monkeypatch.setattr(deps.settings, "vector_backend", "qdrant")
    monkeypatch.setattr(deps.settings, "qdrant_url", DEAD)
    monkeypatch.setattr(deps.settings, "qdrant_collection_routes", {})
    monkeypatch.setattr(deps.settings, "qdrant_vector_datatype", process)
    vs = deps._vector_store_for("phys_x", dim=4, vector_datatype=recorded)
    assert isinstance(vs, QdrantVectorStore)
    assert vs.vector_datatype == want


@pytest.mark.parametrize(("recorded", "process", "want"), [
    ("float16", "float32", "float16"),
    (None, "float16", "float32"),
])
def test_build_collection_entry_passes_the_spec_value(monkeypatch, recorded, process, want) -> None:
    """``build_collection_entry`` (startup registry AND POST /v1/collections)
    hands the spec's recorded type to the store; the entry reports the
    RECORDED value (None for a NULL row), never the fallback."""
    from ragstack.api import deps

    monkeypatch.setattr(deps.settings, "vector_backend", "qdrant")
    monkeypatch.setattr(deps.settings, "text_backend", "memory")
    monkeypatch.setattr(deps.settings, "require_durable_backends", False)
    monkeypatch.setattr(deps.settings, "qdrant_url", DEAD)
    monkeypatch.setattr(deps.settings, "qdrant_collection_routes", {})
    monkeypatch.setattr(deps.settings, "qdrant_vector_datatype", process)

    created: list[QdrantVectorStore] = []

    async def _no_network(self) -> None:  # ensure_collection is best-effort anyway
        created.append(self)

    monkeypatch.setattr(QdrantVectorStore, "ensure_collection", _no_network)
    spec = _cspec_typed(recorded, collection="phys_entry")
    entry = asyncio.run(deps.build_collection_entry(
        None, graph_store=None, spec=spec, embedder=_Embedder()))
    assert isinstance(entry.vector_store, QdrantVectorStore)
    assert entry.vector_store.vector_datatype == want
    assert created == [entry.vector_store]
    assert entry.vector_datatype == recorded


# --------------------------------------------------------------------------- #
# float16 default: explicit vs fallback type (WARNING vs INFO)
# --------------------------------------------------------------------------- #

def _levels(caplog, needle: str) -> list[int]:
    return [r.levelno for r in caplog.records if needle in r.getMessage()]


def test_fallback_mismatch_is_info_once_and_never_modifies(caplog) -> None:
    """A pre-existing float32 collection whose type was never recorded, under
    the float16 default: one INFO line per instance, no WARNING, no create."""
    client = _FakeClient({"c": _vectors()})  # float32 (no datatype field)
    s = _store(client, vector_datatype="float16", vector_datatype_explicit=False)
    with caplog.at_level(logging.DEBUG, logger=QLOG):
        asyncio.run(s.ensure_collection())
        asyncio.run(s.ensure_collection())
    assert client.create_calls == []
    assert s.stored_vector_datatype == "float32"
    assert _levels(caplog, "no type recorded") == [logging.INFO]
    msg = next(r.getMessage() for r in caplog.records if "no type recorded" in r.getMessage())
    assert "'c'" in msg and "float32" in msg and "float16" in msg
    assert not [r for r in caplog.records if r.levelno >= logging.WARNING]


def test_explicit_mismatch_still_warns(caplog) -> None:
    client = _FakeClient({"c": _vectors()})
    s = _store(client, vector_datatype="float16", vector_datatype_explicit=True)
    with caplog.at_level(logging.DEBUG, logger=QLOG):
        asyncio.run(s.ensure_collection())
    assert _levels(caplog, "QDRANT_VECTOR_DATATYPE") == [logging.WARNING]
    assert not _levels(caplog, "no type recorded")


def test_store_explicit_flag_defaults_to_true() -> None:
    """Direct callers keep #1060's behaviour (a difference is a warning)."""
    assert _store(_FakeClient()).vector_datatype_explicit is True


def test_api_null_row_float16_collection_under_the_new_default_is_info(
    monkeypatch, caplog
) -> None:
    """The upgrade case at the API: a registry row with no recorded type, a
    float16 collection in Qdrant (pre-created by hand), the tenant on the
    float16 default → the store's fallback is float32 (legacy); the difference
    is INFO, not WARNING; the collection is not touched."""
    from ragstack.api import deps

    monkeypatch.setattr(deps.settings, "vector_backend", "qdrant")
    monkeypatch.setattr(deps.settings, "qdrant_url", DEAD)
    monkeypatch.setattr(deps.settings, "qdrant_collection_routes", {})
    monkeypatch.setattr(deps.settings, "qdrant_vector_datatype", "float16")
    vs = deps._vector_store_for("c", dim=4, vector_datatype=None)
    assert vs.vector_datatype == "float32" and vs.vector_datatype_explicit is False
    client = _FakeClient({"c": _vectors(datatype=Datatype.FLOAT16)})
    vs._client = client
    with caplog.at_level(logging.DEBUG, logger=QLOG):
        asyncio.run(vs.ensure_collection())
    assert client.create_calls == []
    assert _levels(caplog, "no type recorded") == [logging.INFO]
    assert not [r for r in caplog.records if r.levelno >= logging.WARNING]

    recorded = deps._vector_store_for("c", dim=4, vector_datatype="float32")
    assert recorded.vector_datatype == "float32" and recorded.vector_datatype_explicit is True


def test_api_default_collection_store_is_a_fallback(monkeypatch) -> None:
    from ragstack.api import deps

    monkeypatch.setattr(deps.settings, "vector_backend", "qdrant")
    monkeypatch.setattr(deps.settings, "qdrant_url", DEAD)
    monkeypatch.setattr(deps.settings, "qdrant_collection_routes", {})
    monkeypatch.setattr(deps.settings, "qdrant_vector_datatype", "float16")
    vs = deps._build_vector_store()
    assert vs.vector_datatype == "float16" and vs.vector_datatype_explicit is False


def test_settings_default_store_creates_float16(monkeypatch) -> None:
    """A tenant that sets nothing: the store the settings build creates
    float16 (the create request now carries `datatype`)."""
    monkeypatch.delenv("QDRANT_VECTOR_DATATYPE", raising=False)
    client = _FakeClient()
    asyncio.run(_store(client, vector_datatype=Settings().qdrant_vector_datatype)
                .ensure_collection())
    assert client.create_calls[0]["vectors_config"].datatype == Datatype.FLOAT16


@pytest.mark.parametrize("name", ["ingest_shard", "load_embeddings"])
def test_loaders_pass_the_explicit_bit(monkeypatch, tmp_path, name) -> None:
    import json

    import httpx

    mod = _load_script(name, monkeypatch)
    seen: list[dict[str, Any]] = []
    monkeypatch.setattr(mod, "QdrantVectorStore", _spy(seen))
    for recorded, explicit in (("float16", True), (None, False)):
        target = mod.ingest_target.target_from_spec(
            _cspec_typed(recorded), _target_settings(qdrant_vector_datatype="float16"))
        if name == "ingest_shard":
            monkeypatch.setattr(mod, "_build_embedder", lambda args, http: _Embedder())
            shard = tmp_path / "s.jsonl"
            shard.write_text("")
            args = mod.parse_args([str(shard), "--qdrant-url", DEAD, "--es-url", DEAD,
                                   "--chunk-method", "fixed_token", "--chunk-size", "256",
                                   "--chunk-overlap", "32"])

            async def _go(args=args, target=target) -> None:
                async with httpx.AsyncClient() as http:
                    await mod._build_pipeline(args, http, target=target)
        else:
            emb = tmp_path / "e.jsonl"
            emb.write_text(json.dumps({"schema": "ragstack.embedding_file/v1",
                                       "tenant": "public", "dim": 4, "count": 0}) + "\n")
            args = mod.parse_args([str(emb), "--qdrant-url", DEAD, "--es-url", DEAD])

            async def _go(args=args, target=target) -> None:
                await mod._build_pipeline(args, target=target)
        with pytest.raises(_Stop):
            asyncio.run(_go())
        assert seen[-1]["vector_datatype_explicit"] is explicit
