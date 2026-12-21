"""#1061 on the GoWe path, at the tools: the steps the shipped workflows run
apply a collection's passage prefix and output dimension from the entry they
resolve (``--collection-id``), the same way the local path does, and the load
step refuses an embedding file that does not show them applied.

* ``ingest_shard.py`` (the API's ``pdf-ingest-scatter.cwl`` and
  ``ingest-bulk.cwl``): embeds and writes in one step.
* ``embed_shard.py`` → ``load_embeddings.py`` (``jats-ingest.cwl``,
  ``pdf-ingest.cwl``, ``embed-bulk.cwl`` + ``load-embeddings.cwl``): the header's
  ``chunking`` object carries the applied fields and the load step compares.
* The shipped CWL binds ``collection_id`` to ``--collection-id`` on every step
  that embeds — the wiring these tools need.

No network, no store: fake embedders and in-memory stores.
"""
from __future__ import annotations

import asyncio
import json
import math
import sys
from pathlib import Path

import pytest
import yaml

from ragstack.ingestion.embedding_file import read_header
from ragstack.ops import ingest_target
from ragstack.stores import InMemoryTextIndex, InMemoryVectorStore
from tests.unit.test_embed_role_fields import DIM, _spec

sys.path.insert(0, str(Path(__file__).resolve().parents[2] / "scripts"))
import embed_shard  # noqa: E402
import ingest_shard  # noqa: E402

CWL_DIR = Path(__file__).resolve().parents[3] / "cwl"
PASSAGE = {"embedding_passage_prefix": "passage: ", "embedding_output_dim": 2}


class _Recording:
    """A model-sized (``DIM``) embedder that records every text it is sent."""

    def __init__(self) -> None:
        self.sent: list[str] = []

    async def embed(self, texts):  # noqa: ANN001
        self.sent.extend(texts)
        return [[3.0, 4.0, 1.0, 1.0][:DIM] for _ in texts]


def _target(**kw) -> ingest_target.IngestTarget:
    spec = _spec("oa", chunk_method="fixed", chunk_size=200, chunk_overlap=20, **kw)
    return ingest_target.IngestTarget(collection_id=spec.id, spec=spec, qdrant_url="http://q",
                                      collection=spec.collection, es_index=spec.collection)


def _shard(tmp_path: Path) -> Path:
    shard = tmp_path / "s0.jsonl"
    shard.write_text(json.dumps({"text": "alpha beta gamma " * 20, "path": "/corpus/d1.pdf",
                                 "metadata": {"title": "T"}}) + "\n", encoding="utf-8")
    return shard


def _unit(v) -> bool:  # noqa: ANN001
    return math.isclose(math.sqrt(sum(x * x for x in v)), 1.0, rel_tol=1e-6)


# --------------------------------------------------------------------------- #
# embed_shard.py → the load step's header check
# --------------------------------------------------------------------------- #
def _embed(tmp_path: Path, monkeypatch, target) -> tuple[Path, _Recording]:  # noqa: ANN001
    emb = _Recording()
    monkeypatch.setattr(embed_shard, "make_embedder_auto", lambda **kw: emb)
    out = tmp_path / "s0.emb.jsonl"
    args = embed_shard.parse_args([
        str(_shard(tmp_path)), "--out", str(out), "--receipt", str(tmp_path / "r.json"),
        "--chunk-method", "fixed", "--chunk-size", "200", "--chunk-overlap", "20",
        "--embedding-model", "m", "--chunk-token-counter", "estimate",
        "--symbol-glossary", "off"])
    assert asyncio.run(embed_shard.amain(args, target)) == 0
    return out, emb


def test_a_resolved_embed_step_applies_and_records_the_fields(tmp_path, monkeypatch):
    t = _target(**PASSAGE)
    out, emb = _embed(tmp_path, monkeypatch, t)
    assert emb.sent and all(s.startswith("passage: ") for s in emb.sent)
    header = read_header(out)
    assert header["chunking"]["embedding_passage_prefix"] == "passage: "
    assert header["chunking"]["embedding_output_dim"] == 2
    rows = [json.loads(x) for x in out.read_text(encoding="utf-8").splitlines()[1:] if x.strip()]
    assert rows and all(len(r["embedding"]) == 2 and _unit(r["embedding"]) for r in rows)
    assert not any(r["content"].startswith("passage: ") for r in rows), "prefix is not stored"
    # The load step admits it.
    ingest_target.check_header_chunking(header, t)
    t.check_vector_dim(int(header["dim"]))


def test_an_unresolved_embed_step_is_refused_at_load(tmp_path, monkeypatch):
    """What an unwired step (or an image that predates the fields) produces:
    no applied fields in the header → the load step refuses before any write."""
    out, emb = _embed(tmp_path, monkeypatch, None)
    assert not any(s.startswith("passage: ") for s in emb.sent)
    with pytest.raises(ingest_target.TargetError, match="passage prefix"):
        ingest_target.check_header_chunking(read_header(out), _target(**PASSAGE))


def test_a_header_with_different_fields_is_refused_at_load(tmp_path, monkeypatch):
    out, _ = _embed(tmp_path, monkeypatch, _target(**PASSAGE))
    header = read_header(out)
    for other in ({"embedding_passage_prefix": "doc: ", "embedding_output_dim": 2},
                  {"embedding_passage_prefix": "passage: ", "embedding_output_dim": 3},
                  {"embedding_passage_prefix": "passage: "}):
        with pytest.raises(ingest_target.TargetError):
            ingest_target.check_header_chunking(header, _target(**other))


def test_an_entry_without_fields_embeds_as_before(tmp_path, monkeypatch):
    out, emb = _embed(tmp_path, monkeypatch, _target())
    assert not any(s.startswith("passage: ") for s in emb.sent)
    chunking = read_header(out)["chunking"]
    assert "embedding_passage_prefix" not in chunking and "embedding_output_dim" not in chunking
    assert read_header(out)["dim"] == DIM


# --------------------------------------------------------------------------- #
# ingest_shard.py (the API's scatter step): embed + write in one task
# --------------------------------------------------------------------------- #
class _Vectors(InMemoryVectorStore):
    made: list[dict] = []

    def __init__(self, **kw) -> None:  # noqa: ANN003
        super().__init__()
        _Vectors.made.append(kw)

    async def ensure_collection(self) -> None:
        return None


class _Text(InMemoryTextIndex):
    def __init__(self, **kw) -> None:  # noqa: ANN003
        super().__init__()

    async def ensure_index(self) -> None:
        return None


def _ingest(tmp_path: Path, monkeypatch, target) -> tuple[_Recording, list]:  # noqa: ANN001
    emb = _Recording()
    _Vectors.made = []
    monkeypatch.setattr(ingest_shard, "_build_embedder", lambda args, http: emb)
    monkeypatch.setattr(ingest_shard, "QdrantVectorStore", _Vectors)
    monkeypatch.setattr(ingest_shard, "ElasticsearchTextIndex", _Text)
    stores: list = []
    real = ingest_shard._build_pipeline

    async def _capture(*a, **kw):  # noqa: ANN002, ANN003
        pipe = await real(*a, **kw)
        stores.append(pipe.vector_store)
        return pipe

    monkeypatch.setattr(ingest_shard, "_build_pipeline", _capture)
    args = ingest_shard.parse_args([
        str(_shard(tmp_path)), "--out", str(tmp_path / "r.json"),
        "--qdrant-url", "http://127.0.0.1:1", "--es-url", "http://127.0.0.1:1",
        "--chunk-method", "fixed", "--chunk-size", "200", "--chunk-overlap", "20",
        "--embedding-model", "m", "--chunk-token-counter", "estimate",
        "--symbol-glossary", "off"])
    assert asyncio.run(ingest_shard.amain(args, target)) == 0
    return emb, stores


def test_ingest_shard_applies_the_fields_and_creates_the_store_at_the_stored_size(
        tmp_path, monkeypatch):
    emb, stores = _ingest(tmp_path, monkeypatch, _target(**PASSAGE))
    assert _Vectors.made[0]["vector_size"] == 2
    # The dimension probe goes to the bare embedder (it checks the MODEL's
    # dimension); every passage goes through the role embedder.
    passages = [s for s in emb.sent if s != "dimension probe"]
    assert passages and all(s.startswith("passage: ") for s in passages)
    vectors = _stored_vectors(stores[0])
    assert vectors and all(len(v) == 2 and _unit(v) for v in vectors)


def test_ingest_shard_without_fields_is_unchanged(tmp_path, monkeypatch):
    emb, stores = _ingest(tmp_path, monkeypatch, _target())
    assert _Vectors.made[0]["vector_size"] == DIM
    assert not any(s.startswith("passage: ") for s in emb.sent)
    assert all(len(v) == DIM for v in _stored_vectors(stores[0]))


def _stored_vectors(store: InMemoryVectorStore) -> list[list[float]]:
    return [list(c.embedding or []) for c in store._chunks]


# --------------------------------------------------------------------------- #
# The shipped CWL hands every embedding step the collection id
# --------------------------------------------------------------------------- #
SHIPPED = ["pdf-ingest-scatter.cwl", "ingest-bulk.cwl", "jats-ingest.cwl", "pdf-ingest.cwl",
           "embed-bulk.cwl"]


@pytest.mark.parametrize("name", SHIPPED)
def test_every_shipped_embedding_step_binds_collection_id(name):
    """Each step running ``ingest_shard.py`` or ``embed_shard.py`` takes
    ``collection_id`` from the workflow and binds it to ``--collection-id``,
    plus a registry (``--registry`` by name, or ``registry_db`` →
    ``COLLECTION_STORE_PATH``) — what the tools resolve the role fields from."""
    path = CWL_DIR / name
    if not path.exists():
        pytest.skip("no cwl/ in this checkout")
    doc = yaml.safe_load(path.read_text(encoding="utf-8"))
    seen = 0
    for step_id, step in (doc.get("steps") or {}).items():
        run = step.get("run") or {}
        base = " ".join(map(str, run.get("baseCommand") or []))
        if "ingest_shard.py" not in base and "embed_shard.py" not in base:
            continue
        seen += 1
        assert "collection_id" in (step.get("in") or {}), (name, step_id)
        bound = (run.get("inputs") or {}).get("collection_id") or {}
        assert (bound.get("inputBinding") or {}).get("prefix") == "--collection-id", (name, step_id)
        ins = step.get("in") or {}
        env = json.dumps(run.get("requirements") or {})
        assert "registry" in ins or ("registry_db" in ins and "COLLECTION_STORE_PATH" in env), \
            (name, step_id)
    assert seen, f"{name}: no ingest_shard/embed_shard step found"
