"""#1059: the Qdrant vector storage type a NEW collection is created with.

``QDRANT_VECTOR_DATATYPE`` = ``float32`` (default) | ``float16``. The default
must leave the create request exactly as it was (no ``datatype`` key); float16
sends ``Datatype.FLOAT16``; an existing collection of another type is used as it
is, with ONE warning per store instance. No real Qdrant: the client is a fake.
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

def test_default_create_sends_no_datatype() -> None:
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

def test_setting_defaults_to_float32(monkeypatch) -> None:
    monkeypatch.delenv("QDRANT_VECTOR_DATATYPE", raising=False)
    assert Settings().qdrant_vector_datatype == "float32"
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
def test_api_registry_collection_store_carries_the_setting(monkeypatch, datatype) -> None:
    """``_vector_store_for`` builds the store for registry entries at startup
    AND for ``POST /v1/collections`` — the API's create path."""
    from ragstack.api import deps

    monkeypatch.setattr(deps.settings, "vector_backend", "qdrant")
    monkeypatch.setattr(deps.settings, "qdrant_url", DEAD)
    monkeypatch.setattr(deps.settings, "qdrant_collection_routes", {})
    monkeypatch.setattr(deps.settings, "qdrant_vector_datatype", datatype)
    vs = deps._vector_store_for("phys_x", dim=4)
    assert isinstance(vs, QdrantVectorStore)
    assert vs.vector_datatype == datatype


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


def test_target_carries_the_setting() -> None:
    from ragstack.ops import ingest_target as it

    t = it.target_from_spec(_cspec(), _target_settings(qdrant_vector_datatype="float16"))
    assert t.qdrant_vector_datatype == "float16"


def test_target_without_the_setting_defaults_to_float32() -> None:
    """A settings stand-in that predates #1059 (or a positional IngestTarget)."""
    from ragstack.ops import ingest_target as it

    assert it.target_from_spec(_cspec(), _target_settings()).qdrant_vector_datatype == "float32"
    assert it.IngestTarget("c", _cspec(), DEAD, "store_a", "idx").qdrant_vector_datatype == "float32"


def test_target_reads_the_real_settings_object(monkeypatch) -> None:
    from ragstack.ops import ingest_target as it

    monkeypatch.setenv("QDRANT_VECTOR_DATATYPE", "FLOAT16")
    s = Settings(qdrant_url=DEAD, elasticsearch_url=DEAD)
    assert it.target_from_spec(_cspec(), s).qdrant_vector_datatype == "float16"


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
    from ragstack.ops import ingest_target as it

    return it.target_from_spec(_cspec(), _target_settings(qdrant_vector_datatype=datatype))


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
