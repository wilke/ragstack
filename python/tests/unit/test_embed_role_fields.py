"""Role-aware embedding (#1061 parts A and B): per-collection query/passage
prefixes, a query-only extra body, and an output dimension (slice + unit
re-normalisation) — the policy, the embedders that apply it, the spec and its
identity (spec_hash / physical name, unchanged when nothing is set), the
registry stores, the ingest pipeline (prefix sent, never stored), the offline
tools' target, and the load step's header check. No network: every HTTP call
goes to an ``httpx.MockTransport``."""
from __future__ import annotations

import hashlib
import json
import math
import sqlite3
from pathlib import Path
from types import SimpleNamespace

import httpx
import pytest

from ragstack.api import deps
from ragstack.collection_store import (
    CollectionSpec,
    JsonFileCollectionStore,
    SqliteCollectionStore,
    parse_specs,
    spec_row,
)
from ragstack.config import Settings
from ragstack.embed_input import (
    PREFIX_MAX_CHARS,
    EmbeddingDimensionError,
    EmbedInputPolicy,
    decode_prefix_setting,
    resolve_policy,
    role_identity,
    slice_and_normalize,
    validate_output_dim,
    validate_prefix,
)
from ragstack.embed_pool import make_pooled_embedder
from ragstack.embedders import (
    BatchingEmbedder,
    OpenAIEmbedder,
    RoleEmbedder,
    embed_as,
    make_embedder,
)
from ragstack.ingestion.pipeline import IngestionPipeline
from ragstack.models import Chunk
from ragstack.ops import ingest_target
from ragstack.provenance import chunk_descriptor, make_ingest_manifest
from ragstack.stores import InMemoryTextIndex, InMemoryVectorStore
from ragstack.stores.qdrant import collection_name

REPO = Path(__file__).resolve().parents[3]
DIM = 4
#: What the recorder answers for every input: |v| = 13, head(2) = (3, 4) -> |.| = 5.
VEC = [3.0, 4.0, 12.0, 0.0]


class _Recorder:
    """Every /v1/embeddings body; answers VEC (or ``dim`` components of it)."""

    def __init__(self, dim: int = DIM) -> None:
        self.bodies: list[dict] = []
        self.dim = dim

    def __call__(self, request: httpx.Request) -> httpx.Response:
        if request.url.path.endswith("/health"):
            return httpx.Response(200, json={"ok": True})
        body = json.loads(request.content)
        self.bodies.append(body)
        return httpx.Response(200, json={"data": [
            {"index": i, "embedding": VEC[: self.dim]} for i in range(len(body["input"]))
        ]})


def _http(rec: _Recorder) -> httpx.AsyncClient:
    return httpx.AsyncClient(transport=httpx.MockTransport(rec))


def _spec(id_: str = "c", **kw) -> CollectionSpec:
    base: dict = {"id": id_, "collection": f"phys_{id_}", "embedding_api": "openai",
                  "embedding_model": "m", "embedding_model_dim": DIM,
                  "embedding_endpoints": ["http://emb.test:8000"], "chunk_method": "fixed"}
    base.update(kw)
    return CollectionSpec(**base)


ROLES = {
    "embedding_query_prefix": "query: ",
    "embedding_passage_prefix": "passage: ",
    "embedding_query_extra_body": {"input_type": "query"},
    "embedding_output_dim": 2,
}


# --------------------------------------------------------------------------- #
# The policy
# --------------------------------------------------------------------------- #
def test_prepared_normalises_then_prefixes_per_role():
    p = EmbedInputPolicy(normalize=("uppercase",), query_prefix="query: ",
                         passage_prefix="passage: ")
    assert p.prepared(["a b"], "query") == ["query: A B"]  # the prefix is not normalised
    assert p.prepared(["a b"], "passage") == ["passage: A B"]


def test_prepared_is_the_same_list_when_nothing_applies():
    texts = ["x"]
    assert EmbedInputPolicy().prepared(texts, "query") is texts


def test_an_unknown_or_missing_role_is_a_programming_error():
    with pytest.raises(ValueError, match="role"):
        EmbedInputPolicy().prepared(["x"], "document")
    with pytest.raises(TypeError):
        EmbedInputPolicy().over_limit("x")  # type: ignore[call-arg]
    with pytest.raises(ValueError, match="role"):
        EmbedInputPolicy().over_limit("x", "doc")  # even with the guard off


def test_length_guard_counts_the_prefix():
    p = EmbedInputPolicy(max_chars=10, overflow="refuse", query_prefix="query: ")
    # "query:" is 6 non-whitespace characters, "abcde" 5 -> 11 > 10
    assert p.over_limit("abcde", "query") == 11
    assert p.over_limit("abcde", "passage") is None


def test_query_body_merges_over_the_extra_body_for_queries_only():
    p = EmbedInputPolicy(extra_body={"a": 1, "input_type": "passage"},
                         query_extra_body={"input_type": "query"})
    assert p.body_for("query") == {"a": 1, "input_type": "query"}
    assert p.body_for("passage") is None  # the client's own body
    assert EmbedInputPolicy(extra_body={"a": 1}).body_for("query") is None


def test_slice_and_normalize():
    out = slice_and_normalize(VEC, 2)
    assert out == [0.6, 0.8]
    assert math.isclose(sum(x * x for x in out), 1.0)
    assert slice_and_normalize([0.0, 0.0, 1.0], 2) == [0.0, 0.0]  # no division by zero
    with pytest.raises(EmbeddingDimensionError, match="3-dimensional"):
        slice_and_normalize([1.0, 2.0, 3.0], 4)  # never padded


def test_finish_is_identity_without_output_dim():
    vecs = [[1.0, 2.0]]
    assert EmbedInputPolicy().finish(vecs) is vecs


def test_validators():
    assert validate_prefix(None) == ""
    assert validate_prefix(" query: ") == " query: "  # verbatim
    assert validate_prefix("é" * PREFIX_MAX_CHARS) == "é" * PREFIX_MAX_CHARS
    with pytest.raises(ValueError, match="cap"):
        validate_prefix("x" * (PREFIX_MAX_CHARS + 1))
    with pytest.raises(ValueError, match="string"):
        validate_prefix(5)
    assert validate_output_dim(1024, 4096) == 1024
    for bad in (0, -1, True, 1.5, "8"):
        with pytest.raises(ValueError):
            validate_output_dim(bad, 4096)
    with pytest.raises(ValueError, match="larger"):
        validate_output_dim(4097, 4096)


@pytest.mark.parametrize("bad", ["q\x00: ", "q:\r", "\x1b[1mq", "q\x7f", "\x0b", "\x1f"])
def test_a_prefix_refuses_control_characters(bad):
    with pytest.raises(ValueError, match="control character"):
        validate_prefix(bad, "embedding_query_prefix")
    with pytest.raises(ValueError, match="control character"):
        Settings(_env_file=None, embedding_query_prefix=bad)
    with pytest.raises(ValueError, match="control character"):
        _spec(embedding_passage_prefix=bad)


def test_a_prefix_allows_tab_and_newline():
    """An instruction prefix (SFR / E5-Mistral) puts the query on its own line."""
    assert validate_prefix("Instruct: retrieve\nQuery:\t") == "Instruct: retrieve\nQuery:\t"


@pytest.mark.parametrize("field,value", [
    ("embedding_query_prefix", "query: "),
    ("embedding_passage_prefix", "passage: "),
    ("embedding_query_extra_body", {"input_type": "query"}),
])
def test_role_defaults_are_refused_with_an_explicit_collection(field, value):
    """#1061 review: a pinned QDRANT_COLLECTION_EXPLICIT keeps its name, so a
    tenant role default would embed queries/passages differently from the
    vectors already stored there. Refused at settings load (API boot and
    every offline tool), naming both settings."""
    from pydantic import ValidationError

    with pytest.raises(ValidationError) as e:
        Settings(_env_file=None, qdrant_collection_explicit="pinned", **{field: value})
    assert field.upper() in str(e.value) and "QDRANT_COLLECTION_EXPLICIT" in str(e.value)
    # Either alone is fine.
    assert Settings(_env_file=None, qdrant_collection_explicit="pinned")
    assert Settings(_env_file=None, **{field: value})


def test_the_offline_inventory_hits_the_same_refusal():
    """``store_inventory.settings_from_env`` resolves a deployment's default
    collection offline; it builds Settings the API's way, so it refuses too."""
    from pydantic import ValidationError

    from ragstack.ops import store_inventory

    with pytest.raises(ValidationError, match="QDRANT_COLLECTION_EXPLICIT"):
        store_inventory.settings_from_env({"QDRANT_COLLECTION_EXPLICIT": "pinned",
                                           "EMBEDDING_PASSAGE_PREFIX": "passage:"})


def test_an_offline_loader_refuses_role_defaults_with_an_explicit_collection(tmp_path):
    """The bulk loader resolving its target reads the same settings: it exits
    non-zero with the refusal before touching any store (dead URLs)."""
    import os
    import subprocess
    import sys

    chunks = tmp_path / "c.json"
    chunks.write_text("[]")
    env = {"PATH": os.environ.get("PATH", ""), "HOME": str(tmp_path),
           "PYTHONPATH": str(REPO / "python"),
           "QDRANT_URL": "http://127.0.0.1:1", "ELASTICSEARCH_URL": "http://127.0.0.1:1",
           "QDRANT_COLLECTION_EXPLICIT": "pinned", "EMBEDDING_QUERY_PREFIX": "query:"}
    r = subprocess.run(
        [sys.executable, str(REPO / "python" / "scripts" / "ingest_chunks.py"),
         "--collection", "x", str(chunks)],
        env=env, cwd=tmp_path, capture_output=True, text=True, timeout=120)
    assert r.returncode != 0
    assert "EMBEDDING_QUERY_PREFIX cannot be set together with QDRANT_COLLECTION_EXPLICIT" \
        in r.stderr, r.stderr[-2000:]


def test_prefix_setting_json_string_keeps_whitespace():
    assert decode_prefix_setting('"query: "') == "query: "
    assert decode_prefix_setting("query:") == "query:"
    s = Settings(_env_file=None, embedding_query_prefix='"query: "',
                 embedding_passage_prefix="passage:")
    assert s.embedding_query_prefix == "query: "
    assert s.embedding_passage_prefix == "passage:"
    with pytest.raises(ValueError):
        Settings(_env_file=None, embedding_query_extra_body='{"model": "x"}')


# --------------------------------------------------------------------------- #
# The embedders
# --------------------------------------------------------------------------- #
async def test_batching_embedder_applies_roles_and_output_dim():
    rec = _Recorder()
    policy = EmbedInputPolicy(extra_body={"base": 1}, query_prefix="query: ",
                              passage_prefix="passage: ",
                              query_extra_body={"input_type": "query"}, output_dim=2)
    async with _http(rec) as http:
        base = make_embedder("openai", http, "http://e.test", model="m", extra_body={"base": 1})
        emb = BatchingEmbedder(base, input_policy=policy)
        q = await emb.embed(["what"], role="query")
        p, quarantined = await emb.embed_isolated(["text"], role="passage")
    assert rec.bodies == [
        {"base": 1, "input_type": "query", "model": "m", "input": ["query: what"]},
        {"base": 1, "model": "m", "input": ["passage: text"]},
    ]
    assert q == [[0.6, 0.8]] and p == [[0.6, 0.8]] and quarantined == 0


async def test_batching_embedder_requires_a_role():
    emb = BatchingEmbedder(SimpleNamespace())
    with pytest.raises(TypeError):
        await emb.embed(["x"])  # type: ignore[call-arg]
    with pytest.raises(ValueError, match="role"):
        await emb.embed(["x"], role="document")


async def test_short_backend_answer_is_an_error_not_padding():
    rec = _Recorder(dim=3)
    async with _http(rec) as http:
        base = make_embedder("openai", http, "http://e.test", model="m")
        emb = BatchingEmbedder(base, input_policy=EmbedInputPolicy(output_dim=4))
        with pytest.raises(EmbeddingDimensionError):
            await emb.embed(["x"], role="query")


async def test_pooled_query_body_reaches_every_endpoint_client():
    rec = _Recorder()
    async with _http(rec) as http:
        pool = make_pooled_embedder("openai", http, ["http://a.test", "http://b.test"],
                                    model="m", extra_body={"x": 1})
        await pool.embed(["q"], extra_body={"x": 1, "input_type": "query"})
        await pool.embed(["p"])
    assert rec.bodies[0]["input_type"] == "query"
    assert rec.bodies[1] == {"x": 1, "model": "m", "input": ["p"]}


async def test_embed_as_passes_the_role_only_to_a_role_aware_embedder():
    class _Plain:
        async def embed(self, texts):
            return [[1.0] for _ in texts]

    assert await embed_as(_Plain(), ["x"], role="query") == [[1.0]]
    with pytest.raises(ValueError):
        await embed_as(_Plain(), ["x"], role="nope")


async def test_embed_as_refuses_a_plain_embedder_carrying_role_fields():
    """#1061 review: a non-role-aware embedder whose ``input_policy`` carries
    role fields would silently embed without them."""
    from ragstack.embedders import embed_isolated_as

    class _PlainWithPolicy:
        input_policy = EmbedInputPolicy(passage_prefix="passage: ")

        async def embed(self, texts):
            return [[1.0] for _ in texts]

        async def embed_isolated(self, texts):
            return [[1.0] for _ in texts], 0

    with pytest.raises(TypeError, match="embedding_passage_prefix"):
        await embed_as(_PlainWithPolicy(), ["x"], role="passage")
    with pytest.raises(TypeError, match="does not take a role"):
        await embed_isolated_as(_PlainWithPolicy(), ["x"], role="query")
    # A plain one whose policy sets no role field is called as before.
    plain = _PlainWithPolicy()
    plain.input_policy = EmbedInputPolicy(extra_body={"x": 1})
    assert await embed_as(plain, ["x"], role="passage") == [[1.0]]


async def test_role_embedder_refuses_a_query_call_with_a_query_extra_body():
    """Its policy carries no client extra body, so merging would REPLACE the
    wrapped client's own: refused rather than sent wrong. Passages, and a
    query without a query extra body, still work."""
    rec = _Recorder()
    async with _http(rec) as http:
        base = OpenAIEmbedder("http://a.test", "m", http=http, extra_body={"x": 1})
        emb = RoleEmbedder(base, EmbedInputPolicy(query_prefix="query: ",
                                                  query_extra_body={"input_type": "query"}))
        with pytest.raises(ValueError, match="embedding_query_extra_body"):
            await emb.embed(["q"], role="query")
        with pytest.raises(ValueError, match="embedding_query_extra_body"):
            await emb.embed_isolated(["q"], role="query")
        await emb.embed(["p"], role="passage")
        plain_q = RoleEmbedder(base, EmbedInputPolicy(query_prefix="query: "))
        await plain_q.embed(["q"], role="query")
    assert rec.bodies == [{"x": 1, "model": "m", "input": ["p"]},
                          {"x": 1, "model": "m", "input": ["query: q"]}]


async def test_role_embedder_wraps_a_bulk_embedder():
    rec = _Recorder()
    async with _http(rec) as http:
        pool = make_pooled_embedder("openai", http, ["http://a.test"], model="m")
        emb = RoleEmbedder(pool, EmbedInputPolicy(passage_prefix="passage: ", output_dim=2))
        vecs, q = await emb.embed_isolated(["t1", "t2"], role="passage")
        single = RoleEmbedder(OpenAIEmbedder("http://a.test", "m", http=http),
                              EmbedInputPolicy(passage_prefix="passage: ", output_dim=2))
        vecs2, q2 = await single.embed_isolated(["t3"], role="passage")  # no isolation: embed
    assert [b["input"] for b in rec.bodies] == [["passage: t1", "passage: t2"], ["passage: t3"]]
    assert vecs == [[0.6, 0.8], [0.6, 0.8]] and q == 0
    assert vecs2 == [[0.6, 0.8]] and q2 == 0


# --------------------------------------------------------------------------- #
# The spec: validation, inheritance, identity
# --------------------------------------------------------------------------- #
@pytest.mark.parametrize("kw,needle", [
    ({"embedding_output_dim": DIM + 1}, "larger"),
    ({"embedding_output_dim": 0}, "at least 1"),
    ({"embedding_output_dim": 2, "embedding_extra_body": {"dimensions": 2}}, "exclusive"),
    ({"embedding_output_dim": 2, "embedding_query_extra_body": {"dimensions": 2}}, "exclusive"),
    ({"embedding_query_extra_body": {"input": "x"}}, "embedding_query_extra_body"),
    ({"embedding_api": "sidecar", "embedding_query_extra_body": {"t": 1}}, "sidecar"),
    ({"embedding_query_prefix": "x" * (PREFIX_MAX_CHARS + 1)}, "embedding_query_prefix"),
])
def test_spec_refusals(kw, needle):
    with pytest.raises(ValueError, match=needle):
        _spec(**kw)


def test_spec_never_inherits_the_tenant_role_fields():
    """They are identity: a spec field left None is none, whatever the tenant
    setting says — only the settings-derived default (spec=None) applies them."""
    s = Settings(_env_file=None, embedding_api="openai", embedding_model="m",
                 embedding_query_prefix="q: ", embedding_passage_prefix="p: ",
                 embedding_query_extra_body={"t": "q"})
    legacy = resolve_policy(s, _spec())
    assert (legacy.query_prefix, legacy.passage_prefix, legacy.query_extra_body) == ("", "", None)
    tenant = resolve_policy(s)
    assert (tenant.query_prefix, tenant.passage_prefix, tenant.query_extra_body) == (
        "q: ", "p: ", {"t": "q"})
    own = resolve_policy(s, _spec(**ROLES))
    assert own.role_fields() == ROLES and own.output_dim == 2


def test_sidecar_tenant_drops_the_query_extra_body():
    s = Settings(_env_file=None, embedding_api="sidecar",
                 embedding_query_extra_body={"t": "q"})
    assert resolve_policy(s).query_extra_body is None


def test_role_fields_change_the_backend_signature():
    s = Settings(_env_file=None)
    assert _spec().emb_signature(s) != _spec(embedding_query_prefix="q: ").emb_signature(s)


def _legacy_hash(spec: CollectionSpec) -> str:
    """spec_hash as computed before #1061 (provenance.spec_hash, unchanged formula)."""
    desc = chunk_descriptor(spec.chunk_method, spec.chunk_size, spec.chunk_overlap,
                            spec.chunk_params or None)
    return hashlib.sha1(f"{spec.embedding_model}|{spec.embedding_model_dim}|{desc}"
                        .encode()).hexdigest()[:8]


def test_existing_fixture_specs_keep_their_hash():
    """The checked-in registry example (deploy/collections.example.json): every
    entry hashes exactly as before — pinned values computed on main at
    bf1b8ae9, and the pre-#1061 formula."""
    specs = parse_specs((REPO / "deploy" / "collections.example.json").read_text())
    pinned = {"bge": "4d368dbb", "sfr-semantic": "b2edb53e"}
    assert {s.id: s.spec_hash() for s in specs} == pinned
    for s in specs:
        assert s.spec_hash() == _legacy_hash(s)
        assert s.role_fields() == {}
        assert "embedding_query_prefix" not in spec_row(s)


def test_existing_physical_names_are_unchanged():
    """Names pinned on main at bf1b8ae9: corpus, named library, legacy (no chunk)."""
    m = "BAAI/bge-base-en-v1.5"
    assert collection_name("ragstack", m, 768, chunk="fixed_token/512/64") == \
        "ragstack_baai_bge_base_en_v1_5_768_fixed_token_512_64_a3c446b1"
    assert collection_name("ragstack", m, 768, chunk="fixed_token/512/64", name="mylib") == \
        "ragstack_lib_mylib_baai_bge_base_en_v1_5_768_fixed_token_512_64_d30244d6"
    assert collection_name("ragstack", m, 768) == "ragstack_baai_bge_base_en_v1_5_768_0896d168"
    assert collection_name("ragstack", m, 768, chunk="fixed_token/512/64", embed="") == \
        "ragstack_baai_bge_base_en_v1_5_768_fixed_token_512_64_a3c446b1"


def test_set_role_fields_change_hash_and_name():
    base = _spec()
    for k, v in ROLES.items():
        other = _spec(**{k: v})
        assert other.spec_hash() != base.spec_hash(), k
    ident = role_identity(ROLES)
    assert collection_name("r", "m", DIM, chunk="fixed//", embed=ident) != \
        collection_name("r", "m", DIM, chunk="fixed//")
    # an empty prefix / {} is "none", not a new identity
    assert _spec(embedding_query_prefix="", embedding_query_extra_body={}).spec_hash() == \
        base.spec_hash()


def test_vector_dim():
    assert _spec().vector_dim() == DIM
    assert _spec(embedding_output_dim=2).vector_dim() == 2


# --------------------------------------------------------------------------- #
# The registry stores
# --------------------------------------------------------------------------- #
async def test_json_store_round_trip_and_absent_fields(tmp_path):
    s = Settings(_env_file=None, collection_store_backend="json",
                 collections_file=str(tmp_path / "c.json"))
    store = JsonFileCollectionStore(s)
    await store.put(_spec("plain"))
    await store.put(_spec("roles", **ROLES))
    rows = {r["id"]: r for r in json.loads((tmp_path / "c.json").read_text())}
    assert not any(k in rows["plain"] for k in ROLES)
    got = {x.id: x for x in await store.list_specs()}
    assert got["roles"].role_fields() == ROLES
    assert got["roles"].spec_hash() == _spec("roles", **ROLES).spec_hash()


async def test_sqlite_store_round_trip_and_migration(tmp_path):
    """A table created before the columns existed is migrated; its row reads
    back with no role fields and the hash it was stored with."""
    db = tmp_path / "reg.db"
    conn = sqlite3.connect(db)
    conn.execute(
        "CREATE TABLE collections (id TEXT PRIMARY KEY, label TEXT NOT NULL DEFAULT '',"
        " collection TEXT NOT NULL, embedding_model_dim INTEGER NOT NULL DEFAULT 0,"
        " embedding_model TEXT NOT NULL DEFAULT '', chunk_method TEXT NOT NULL DEFAULT '',"
        " spec_hash TEXT NOT NULL DEFAULT '')")
    legacy = _spec("old")
    conn.execute("INSERT INTO collections (id, collection, embedding_model_dim, embedding_model,"
                 " chunk_method, spec_hash) VALUES (?,?,?,?,?,?)",
                 ("old", "phys_old", DIM, "m", "fixed", legacy.spec_hash()))
    conn.commit()
    conn.close()
    store = SqliteCollectionStore(str(db))
    recs = {r.spec.id: r for r in await store.list_records()}
    assert recs["old"].spec.role_fields() == {}
    assert recs["old"].spec_hash == recs["old"].spec.spec_hash() == _legacy_hash(legacy)
    await store.put(_spec("roles", **ROLES))
    got = {x.id: x for x in await store.list_specs()}
    assert got["roles"].role_fields() == ROLES


# --------------------------------------------------------------------------- #
# Construction paths and the ingest pipeline
# --------------------------------------------------------------------------- #
async def test_spec_embedder_carries_the_role_fields(monkeypatch):
    monkeypatch.setattr(deps, "settings", Settings(_env_file=None))
    rec = _Recorder()
    async with _http(rec) as http:
        emb = deps._embedder_for_spec(http, _spec(**ROLES))
        assert await emb.embed(["q"], role="query") == [[0.6, 0.8]]
    assert rec.bodies == [{"input_type": "query", "model": "m", "input": ["query: q"]}]


async def test_ingest_sends_the_passage_prefix_and_stores_the_text_unchanged():
    rec = _Recorder()
    async with _http(rec) as http:
        emb = BatchingEmbedder(
            make_embedder("openai", http, "http://e.test", model="m"),
            input_policy=EmbedInputPolicy(passage_prefix="passage: ", output_dim=2))
        pipe = IngestionPipeline(loader=None, chunker=None, embedder=emb,  # type: ignore[arg-type]
                                 vector_store=InMemoryVectorStore(),
                                 text_index=InMemoryTextIndex())
        chunks = [Chunk(id="c1", doc_id="d", content="the text")]
        kept, quarantined = await pipe._embed_and_link(chunks, "t")
    assert rec.bodies[0]["input"] == ["passage: the text"]
    assert kept[0].content == "the text" and kept[0].embedding == [0.6, 0.8]
    assert quarantined == 0


def test_default_collection_name_follows_the_tenant_prefix(monkeypatch):
    s = Settings(_env_file=None, collection_name_include_chunk=True)
    monkeypatch.setattr(deps, "settings", s)
    before = deps._derived_collection_name()
    monkeypatch.setattr(s, "embedding_query_prefix", "query: ")
    assert deps._derived_collection_name() != before


# --------------------------------------------------------------------------- #
# Offline tools: the target and the load step's header check
# --------------------------------------------------------------------------- #
def _target(**kw) -> ingest_target.IngestTarget:
    spec = _spec(**kw)
    return ingest_target.IngestTarget(collection_id=spec.id, spec=spec, qdrant_url="http://q",
                                      collection=spec.collection, es_index=spec.collection)


def test_target_without_role_fields_returns_the_embedder_itself():
    t = _target()
    sentinel = object()
    assert t.role_embedder(sentinel) is sentinel
    assert t.vector_dim == DIM and t.applied_role_fields() == {}


def test_target_applies_the_entry_fields():
    t = _target(**ROLES)
    emb = t.role_embedder(object())
    assert isinstance(emb, RoleEmbedder)
    assert emb.input_policy.passage_prefix == "passage: " and emb.input_policy.output_dim == 2
    assert t.vector_dim == 2
    assert t.applied_role_fields() == {"embedding_passage_prefix": "passage: ",
                                       "embedding_output_dim": 2}


def test_target_vector_dim_check():
    _target().check_vector_dim(DIM)
    _target(embedding_output_dim=2).check_vector_dim(2)
    with pytest.raises(ingest_target.TargetError, match="embedding_output_dim"):
        _target(embedding_output_dim=2).check_vector_dim(DIM)
    with pytest.raises(ingest_target.TargetError):
        _target().check_vector_dim(DIM + 1)


def test_load_header_must_show_the_entry_role_fields():
    t = _target(**ROLES)
    ok = {"collection_id": "c", "method": "fixed", "embedding_passage_prefix": "passage: ",
          "embedding_output_dim": 2}
    ingest_target.check_header_chunking({"chunking": ok}, t)
    for header in ({}, {"chunking": {"collection_id": "c", "method": "fixed"}},
                   {"chunking": {**ok, "embedding_output_dim": 3}}):
        with pytest.raises(ingest_target.TargetError, match="passage prefix"):
            ingest_target.check_header_chunking(header, t)
    # The reverse: a header showing fields the entry does not set.
    with pytest.raises(ingest_target.TargetError):
        ingest_target.check_header_chunking({"chunking": ok}, _target())
    # An entry without role fields loads a header without them, as before.
    ingest_target.check_header_chunking({}, _target())


def test_manifest_records_and_hashes_the_role_fields():
    plain = make_ingest_manifest(collection="c", model="m", dim=DIM, chunk_method="fixed")
    assert "embedding" not in json.loads(plain.model_dump_json())
    assert plain.spec_hash == _legacy_hash(_spec(chunk_size=None, chunk_overlap=None))
    roles = make_ingest_manifest(collection="c", model="m", dim=DIM, chunk_method="fixed",
                                 embedding=ROLES)
    assert roles.embedding == ROLES and roles.spec_hash != plain.spec_hash
    assert roles.spec_hash == _spec(chunk_size=None, chunk_overlap=None, **ROLES).spec_hash()
