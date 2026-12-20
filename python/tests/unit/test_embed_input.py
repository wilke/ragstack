"""Embedding input policy (ragstack/embed_input.py): extra request body fields,
input normalisation and the input length guard — validation, precedence
(tenant setting vs collection spec), every embedder construction path, the
embedder cache/identity key, the registry store round trip, and the ingest-
time guard. No network: every HTTP call goes to an ``httpx.MockTransport``."""
from __future__ import annotations

import json
import logging
from pathlib import Path

import httpx
import pytest

from ragstack.api import deps
from ragstack.collection_store import (
    CollectionSpec,
    SqliteCollectionStore,
    spec_row,
)
from ragstack.config import Settings
from ragstack.embed_input import (
    EmbedInputPolicy,
    canonical_extra_body,
    count_chars,
    credential_paths,
    extra_body_size,
    normalize_text,
    resolve_policy,
    validate_extra_body,
    validate_normalize,
)
from ragstack.embed_pool import make_embedder_auto, make_pooled_embedder
from ragstack.embedders import BatchingEmbedder, OpenAIEmbedder, make_embedder
from ragstack.ingestion.pipeline import IngestionPipeline
from ragstack.models import Chunk
from ragstack.stores import InMemoryTextIndex, InMemoryVectorStore

DIM = 4


# --------------------------------------------------------------------------- #
# A recording OpenAI-style embeddings endpoint
# --------------------------------------------------------------------------- #
class _Recorder:
    """Every /v1/embeddings body, by host. /health answers 200."""

    def __init__(self) -> None:
        self.bodies: list[tuple[str, dict]] = []

    def __call__(self, request: httpx.Request) -> httpx.Response:
        if request.url.path.endswith("/health"):
            return httpx.Response(200, json={"ok": True})
        body = json.loads(request.content)
        self.bodies.append((request.url.host, body))
        return httpx.Response(200, json={"data": [
            {"index": i, "embedding": [float(i)] * DIM} for i in range(len(body["input"]))
        ]})

    def hosts(self) -> set[str]:
        return {h for h, _ in self.bodies}


def _http(rec: _Recorder) -> httpx.AsyncClient:
    return httpx.AsyncClient(transport=httpx.MockTransport(rec))


def _spec(id_: str, **kw) -> CollectionSpec:
    base: dict = {"id": id_, "collection": f"phys_{id_}", "embedding_api": "openai",
                  "embedding_model": "m", "embedding_model_dim": DIM,
                  "embedding_endpoints": ["http://emb.test:8000"], "chunk_method": "fixed"}
    base.update(kw)
    return CollectionSpec(**base)


# --------------------------------------------------------------------------- #
# Validation
# --------------------------------------------------------------------------- #
def test_extra_body_accepts_json_objects():
    assert validate_extra_body('{"modality": "codon"}') == {"modality": "codon"}
    assert validate_extra_body("") == {}
    assert validate_extra_body(None) == {}
    nested = {"a": [1, 2.5, None, True], "b": {"c": "d"}}
    assert validate_extra_body(nested) == nested


@pytest.mark.parametrize("value,needle", [
    ('{"model": "x"}', "model"),
    ('{"input": ["x"]}', "input"),
    ('{"model": "x", "input": "y"}', "input"),
    ("[1, 2]", "JSON object"),
    ('"codon"', "JSON object"),
    ("{not json", "not valid JSON"),
    ('{"x": NaN}', "finite"),
    ('{"x": Infinity}', "finite"),
    ('{"api_key": "sk-1"}', "credential-like"),
    ('{"opts": {"accessToken": "t"}}', "credential-like"),
])
def test_extra_body_refusals(value, needle):
    with pytest.raises(ValueError, match=needle):
        validate_extra_body(value)


def test_extra_body_refuses_non_json_values():
    with pytest.raises(ValueError, match="not a JSON value"):
        validate_extra_body({"x": object()})


def test_extra_body_size_cap_is_utf8_bytes_of_unescaped_json():
    validate_extra_body({"p": "x" * 4088})  # exactly 4096 bytes
    validate_extra_body({"p": "é" * 1500})  # 3008 UTF-8 bytes (9008 if ASCII-escaped)
    assert extra_body_size({"p": "é" * 1500}) == 3008
    for over in ({"p": "x" * 4089}, {"p": "é" * 2045}):
        with pytest.raises(ValueError, match="cap is 4096"):
            validate_extra_body(over)


_PARITY = (Path(__file__).resolve().parents[3] / "go" / "internal" / "ctl" / "settings"
           / "testdata" / "embedding_extra_body_cases.json")


def _parity_cases() -> list[dict]:
    return json.loads(_PARITY.read_text(encoding="utf-8"))["cases"]


@pytest.mark.parametrize("case", _parity_cases(), ids=lambda c: c["name"])
def test_extra_body_parity_table_shared_with_the_ctl_rule(case):
    """The same table drives go/internal/ctl/settings TestEmbeddingExtraBodyParity."""
    if case["accepted"]:
        validate_extra_body(case["body"])
    else:
        with pytest.raises(ValueError):
            validate_extra_body(case["body"])


def test_credential_under_properties_is_refused_here_but_not_by_the_glossary_rule():
    from ragstack.ingestion.symbol_glossary_llm import _secret_paths

    body = {"properties": {"api_key": {"type": "string"}}}
    assert _secret_paths(body) == []  # the glossary's JSON-schema exemption is unchanged
    assert credential_paths(body) == ["properties.api_key"]
    with pytest.raises(ValueError, match="credential-like"):
        validate_extra_body(body)


def test_canonical_json_is_key_order_independent():
    assert canonical_extra_body({"b": 1, "a": 2}) == canonical_extra_body({"a": 2, "b": 1})
    assert canonical_extra_body({}) == canonical_extra_body(None) == "{}"


def test_normalize_validation_and_canonical_order():
    assert validate_normalize("uppercase,strip_whitespace") == ["strip_whitespace", "uppercase"]
    assert validate_normalize('["uppercase"]') == ["uppercase"]
    assert validate_normalize(" uppercase , uppercase ") == ["uppercase"]
    assert validate_normalize("") == [] == validate_normalize(None) == validate_normalize([])
    for bad in ("lowercase", "uppercase,trim", '["uppercase", 1]', "[oops"):
        with pytest.raises(ValueError):
            validate_normalize(bad)


def test_normalize_ops_and_order():
    text = " acg\tt\nGa  c "
    assert normalize_text(text, []) == text
    assert normalize_text(text, ["strip_whitespace"]) == "acgtGac"
    assert normalize_text(text, ["uppercase"]) == " ACG\tT\nGA  C "
    # Both, whatever order they are listed in: strip, then upper.
    assert normalize_text(text, ["uppercase", "strip_whitespace"]) == "ACGTGAC"
    assert normalize_text("a b c", ["strip_whitespace"]) == "abc"  # all Unicode whitespace


def test_count_is_non_whitespace():
    assert count_chars(" a b\tc\n") == 3
    assert count_chars("") == 0


# --------------------------------------------------------------------------- #
# Settings (env) and spec precedence
# --------------------------------------------------------------------------- #
def test_settings_parse_env(monkeypatch):
    monkeypatch.setenv("EMBEDDING_API", "openai")
    monkeypatch.setenv("EMBEDDING_EXTRA_BODY", '{"modality": "codon"}')
    monkeypatch.setenv("EMBEDDING_INPUT_NORMALIZE", "uppercase, strip_whitespace")
    monkeypatch.setenv("EMBEDDING_MAX_INPUT_CHARS", "1000")
    monkeypatch.setenv("EMBEDDING_INPUT_OVERFLOW", "REFUSE")
    s = Settings()
    assert s.embedding_extra_body == {"modality": "codon"}
    assert s.embedding_input_normalize == ["strip_whitespace", "uppercase"]
    assert s.embedding_max_input_chars == 1000
    assert s.embedding_input_overflow == "refuse"


def test_settings_defaults_are_off():
    s = Settings()
    assert s.embedding_extra_body == {}
    assert s.embedding_input_normalize == []
    assert s.embedding_max_input_chars == 0
    assert s.embedding_input_overflow == "warn"
    assert resolve_policy(s) == EmbedInputPolicy()


@pytest.mark.parametrize("env,needle", [
    ({"EMBEDDING_API": "openai", "EMBEDDING_EXTRA_BODY": '{"model": "x"}'}, "may not set"),
    ({"EMBEDDING_API": "openai", "EMBEDDING_INPUT_NORMALIZE": "lowercase"}, "not one of"),
    ({"EMBEDDING_INPUT_OVERFLOW": "truncate"}, "not one of"),
    ({"EMBEDDING_MAX_INPUT_CHARS": "-1"}, "greater than or equal"),
])
def test_settings_refusals(monkeypatch, env, needle):
    for k, v in env.items():
        monkeypatch.setenv(k, v)
    with pytest.raises(ValueError, match=needle):
        Settings()


def test_sidecar_tenant_with_extra_body_boots_and_ignores_it(monkeypatch, caplog):
    """Not a refused boot: the value is ignored with one ERROR, and the
    effective extra body (what /v1/config and the listing show) is {}."""
    monkeypatch.setenv("EMBEDDING_API", "sidecar")
    monkeypatch.setenv("EMBEDDING_EXTRA_BODY", '{"modality": "codon"}')
    s = Settings()
    assert s.embedding_extra_body == {"modality": "codon"}  # the raw setting
    assert resolve_policy(s).extra_body == {}
    monkeypatch.setattr(deps, "settings", s)
    with caplog.at_level(logging.ERROR, logger="ragstack.api.deps"):
        deps.warn_ignored_sidecar_extra_body()
    errors = [r for r in caplog.records if r.levelno == logging.ERROR]
    assert len(errors) == 1 and "IGNORED" in errors[0].getMessage()
    # and the default embedder builds (no extra body reaches the sidecar)
    emb = deps._build_embedder(httpx.AsyncClient())
    assert emb.input_policy.extra_body == {}


def _tenant(**kw) -> Settings:
    s = Settings(embedding_api="openai", embedding_model="m")
    for k, v in kw.items():
        object.__setattr__(s, k, v)
    return s


def test_spec_on_another_backend_does_not_inherit():
    tenant = _tenant(embedding_model="m", embedding_extra_body={"modality": "codon"},
                     embedding_input_normalize=["uppercase"],
                     embedding_max_input_chars=100, embedding_input_overflow="refuse")
    # other model, same api
    assert resolve_policy(tenant, _spec("a", embedding_model="other")) == EmbedInputPolicy()
    # other api (sidecar), same model
    assert resolve_policy(tenant, _spec("b", embedding_api="sidecar")) == EmbedInputPolicy()
    # ...but its own values still apply
    own = resolve_policy(tenant, _spec("c", embedding_model="other",
                                       embedding_extra_body={"x": 1}))
    assert own == EmbedInputPolicy(extra_body={"x": 1})
    # an EMPTY spec model means the tenant's: it inherits
    assert resolve_policy(tenant, _spec("d", embedding_model="")).extra_body == {
        "modality": "codon"}


def test_spec_inherits_when_absent():
    tenant = _tenant(embedding_extra_body={"modality": "codon"},
                     embedding_input_normalize=["uppercase"],
                     embedding_max_input_chars=100, embedding_input_overflow="refuse")
    p = resolve_policy(tenant, _spec("a"))
    assert p == EmbedInputPolicy({"modality": "codon"}, ("uppercase",), 100, "refuse")


def test_spec_empty_values_turn_things_off():
    tenant = _tenant(embedding_extra_body={"modality": "codon"},
                     embedding_input_normalize=["uppercase"], embedding_max_input_chars=100)
    p = resolve_policy(tenant, _spec("a", embedding_extra_body={}, embedding_input_normalize=[],
                                     embedding_max_input_chars=0))
    assert p.extra_body == {} and p.normalize == () and p.max_chars == 0


def test_spec_replaces_without_deep_merge():
    tenant = _tenant(embedding_extra_body={"modality": "codon", "keep": 1})
    p = resolve_policy(tenant, _spec("a", embedding_extra_body={"modality": "aminoacid"},
                                     embedding_input_overflow="refuse"))
    assert p.extra_body == {"modality": "aminoacid"}  # `keep` is NOT merged in
    assert p.overflow == "refuse"


@pytest.mark.parametrize("kw,needle", [
    ({"embedding_extra_body": {"model": "x"}}, "may not set"),
    ({"embedding_input_normalize": ["lower"]}, "not one of"),
    ({"embedding_input_overflow": "cut"}, "not one of"),
    ({"embedding_max_input_chars": -1}, "greater than or equal"),
    ({"embedding_api": "sidecar", "embedding_extra_body": {"modality": "codon"}}, "sidecar"),
])
def test_spec_refusals(kw, needle):
    with pytest.raises(ValueError, match=needle):
        _spec("a", **kw)


# --------------------------------------------------------------------------- #
# The client: body merge and precedence
# --------------------------------------------------------------------------- #
async def test_openai_body_merge_model_and_input_win():
    rec = _Recorder()
    async with _http(rec) as http:
        emb = OpenAIEmbedder("http://e.test", "m", http=http,
                             extra_body={"modality": "codon", "model": "evil", "input": "evil"})
        await emb.embed(["x"])
    (_, body), = rec.bodies
    assert body == {"modality": "codon", "model": "m", "input": ["x"]}


async def test_openai_without_extra_body_is_unchanged():
    rec = _Recorder()
    async with _http(rec) as http:
        await OpenAIEmbedder("http://e.test", "m", http=http).embed(["x"])
    assert rec.bodies[0][1] == {"model": "m", "input": ["x"]}


async def test_extra_body_is_copied_at_construction():
    rec = _Recorder()
    extra = {"modality": "codon"}
    async with _http(rec) as http:
        emb = OpenAIEmbedder("http://e.test", "m", http=http, extra_body=extra)
        extra["modality"] = "changed"
        await emb.embed(["x"])
    assert rec.bodies[0][1]["modality"] == "codon"


async def test_make_embedder_sidecar_refuses_extra_body():
    async with httpx.AsyncClient() as http:
        with pytest.raises(ValueError, match="sidecar"):
            make_embedder(api="sidecar", http=http, base_url="http://s", extra_body={"a": 1})
        make_embedder(api="sidecar", http=http, base_url="http://s", extra_body={})


async def test_pooled_path_sends_extra_body_from_every_endpoint():
    rec = _Recorder()
    async with _http(rec) as http:
        pool = make_pooled_embedder("openai", http, ["http://a.test", "http://b.test"],
                                    model="m", extra_body={"modality": "codon"}, request_batch=1)
        # Every replica's client carries it (routing is least-loaded, so a
        # sequential test would only ever reach the first)...
        assert [ep.embedder.extra_body for ep in pool._eps] == [{"modality": "codon"}] * 2
        # ...and each sends it.
        for ep in pool._eps:
            await ep.embedder.embed(["t"])
        await pool.embed(["u"])
        auto = make_embedder_auto(api="openai", http=http, base_urls=["http://c.test"],
                                  model="m", extra_body={"modality": "aminoacid"})
        await auto.embed(["x"])
    assert rec.hosts() == {"a.test", "b.test", "c.test"}
    for host, body in rec.bodies:
        assert body["modality"] == ("aminoacid" if host == "c.test" else "codon")


async def test_batching_embedder_normalises_what_it_sends_only():
    rec = _Recorder()
    texts = ["ac g\nt", "Gg c"]
    async with _http(rec) as http:
        emb = BatchingEmbedder(
            OpenAIEmbedder("http://e.test", "m", http=http),
            input_policy=EmbedInputPolicy(normalize=("strip_whitespace", "uppercase")),
        )
        await emb.embed(texts, role="passage")
        await emb.embed_isolated(texts, role="passage")
    assert [b["input"] for _, b in rec.bodies] == [["ACGT", "GGC"]] * 2
    assert texts == ["ac g\nt", "Gg c"]  # the caller's strings are untouched


# --------------------------------------------------------------------------- #
# deps: every construction site carries the policy
# --------------------------------------------------------------------------- #
@pytest.fixture
def tenant(monkeypatch):
    monkeypatch.setattr(deps.settings, "embedding_api", "openai")
    monkeypatch.setattr(deps.settings, "embedding_model", "m")
    monkeypatch.setattr(deps.settings, "embedding_model_dim", DIM)
    monkeypatch.setattr(deps.settings, "embedding_endpoints", ["http://emb.test:8000"])
    monkeypatch.setattr(deps.settings, "embedding_extra_body", {"modality": "codon"})
    monkeypatch.setattr(deps.settings, "embedding_input_normalize", [])
    monkeypatch.setattr(deps.settings, "embedding_max_input_chars", 0)
    monkeypatch.setattr(deps.settings, "embedding_input_overflow", "warn")
    monkeypatch.setattr(deps.settings, "openai_api_key", "")
    return deps.settings


async def test_default_embedder_sends_tenant_extra_body(tenant):
    rec = _Recorder()
    async with _http(rec) as http:
        emb = deps._build_embedder(http)
        await emb.embed(["x"], role="passage")
    assert rec.bodies[0][1]["modality"] == "codon"
    assert emb.input_policy.extra_body == {"modality": "codon"}


async def test_multi_endpoint_default_embedder_sends_it_everywhere(tenant, monkeypatch):
    monkeypatch.setattr(tenant, "embedding_endpoints", ["http://a.test", "http://b.test"])
    rec = _Recorder()
    async with _http(rec) as http:
        emb = deps._build_embedder(http)
        for ep in emb.base._eps:
            await ep.embedder.embed(["t"])
    assert rec.hosts() == {"a.test", "b.test"}
    assert all(b["modality"] == "codon" for _, b in rec.bodies)


async def test_spec_embedder_uses_spec_override(tenant):
    rec = _Recorder()
    async with _http(rec) as http:
        await deps._embedder_for_spec(http, _spec("aa", embedding_extra_body={
            "modality": "aminoacid"})).embed(["x"], role="passage")
        await deps._embedder_for_spec(http, _spec("none", embedding_extra_body={})).embed(["x"], role="passage")
        await deps._embedder_for_spec(http, _spec("inherit")).embed(["x"], role="passage")
    assert [b.get("modality") for _, b in rec.bodies] == ["aminoacid", None, "codon"]


def test_signature_separates_extra_body_and_normalisation(tenant):
    a = _spec("a", embedding_extra_body={"modality": "codon"})
    b = _spec("b", embedding_extra_body={"modality": "aminoacid"})
    c = _spec("c")  # inherits {"modality": "codon"}
    d = _spec("d", embedding_input_normalize=["uppercase"])
    sigs = {s.id: s.emb_signature(tenant) for s in (a, b, c, d)}
    assert sigs["a"] != sigs["b"]
    assert sigs["a"] == sigs["c"] == deps._default_emb_signature()
    assert sigs["d"] != sigs["a"]
    assert canonical_extra_body({"modality": "codon"}) in repr(sigs["a"])


async def test_registry_gives_two_specs_two_clients_each_sending_its_own_field(
    tenant, monkeypatch,
):
    """Same endpoint, same model, different extra body → two embedders, never
    one shared client; each sends its own field. A third spec equal to the
    tenant default shares the default embedder."""
    monkeypatch.setattr(tenant, "vector_backend", "memory")
    monkeypatch.setattr(tenant, "text_backend", "memory")
    monkeypatch.setattr(tenant, "require_durable_backends", False)
    monkeypatch.setattr(tenant, "qdrant_url", "http://127.0.0.1:1")
    monkeypatch.setattr(tenant, "elasticsearch_url", "http://127.0.0.1:1")
    monkeypatch.setattr(tenant, "collection_manifest_dir", "")
    monkeypatch.setattr(tenant, "default_collection_id", "")
    monkeypatch.setattr(tenant, "collections_file", "")
    rows = [
        spec_row(_spec("codon", embedding_extra_body={"modality": "codon"})),
        spec_row(_spec("aa", embedding_extra_body={"modality": "aminoacid"})),
        spec_row(_spec("inherit")),
        # Neither of these inherits the tenant's extra body; the registry boots.
        spec_row(_spec("side", embedding_api="sidecar", embedding_endpoints=[],
                       embedding_sidecar_url="http://side.test")),
        spec_row(_spec("bge", embedding_model="other/model")),
    ]
    monkeypatch.setattr(tenant, "collections_json", json.dumps(rows))
    rec = _Recorder()
    async with _http(rec) as http:
        default = deps._build_embedder(http)
        registry = await deps._build_collection_registry(
            http, graph_store=None, default_embedder=default,
            default_vector_store=InMemoryVectorStore(), default_text_index=InMemoryTextIndex(),
            default_retriever=None, default_collection="ragstack", memory_vector_stores={},
        )
        codon, aa, inherit = (registry.resolve(i) for i in ("codon", "aa", "inherit"))
        assert codon.embedder is not aa.embedder
        assert codon.embedder is default and inherit.embedder is default
        await aa.embedder.embed(["x"], role="passage")
        await codon.embedder.embed(["y"], role="passage")
        side, bge = registry.resolve("side"), registry.resolve("bge")
        await bge.embedder.embed(["z"], role="passage")
    assert [b.get("modality") for _, b in rec.bodies] == ["aminoacid", "codon", None]
    assert aa.input_policy.extra_body == {"modality": "aminoacid"}
    assert inherit.input_policy.extra_body == {"modality": "codon"}
    assert side.input_policy == EmbedInputPolicy() == bge.input_policy


async def test_semantic_bridge_carries_the_collection_policy(tenant):
    """The boundary-detection embedder the bridge builds on its own loop sends
    the COLLECTION's extra body / normalisation, not the tenant's."""
    from types import SimpleNamespace

    policy = EmbedInputPolicy(extra_body={"modality": "aminoacid"}, normalize=("uppercase",))
    entry = SimpleNamespace(id="aa", embedding_api="openai", model="m",
                            embedding_endpoints=["http://emb.test:8000"], input_policy=policy)
    bridge = deps._embed_bridge_for(SimpleNamespace(), entry)
    rec = _Recorder()
    try:
        async with _http(rec) as http:
            emb = bridge._factory(http)  # what the bridge runs on its own loop
            await emb.embed(["acg"], role="passage")
    finally:
        bridge.close()
    assert emb.input_policy == policy
    assert rec.bodies[0][1] == {"modality": "aminoacid", "model": "m", "input": ["ACG"]}


def test_sidecar_spec_in_an_extra_body_tenant_builds_without_it(tenant):
    """A sidecar spec does not inherit the openai tenant's extra body, so it
    neither stops the build nor reaches make_embedder's internal assertion."""
    spec = _spec("s", embedding_api="sidecar", embedding_endpoints=[],
                 embedding_sidecar_url="http://side.test")
    emb = deps._embedder_for_spec(httpx.AsyncClient(), spec)
    assert emb.input_policy == EmbedInputPolicy()


# --------------------------------------------------------------------------- #
# Registry persistence
# --------------------------------------------------------------------------- #
def test_json_row_omits_unset_fields_and_keeps_set_ones():
    plain = spec_row(_spec("a"))
    for k in ("embedding_extra_body", "embedding_input_normalize",
              "embedding_max_input_chars", "embedding_input_overflow", "max_chunks"):
        assert k not in plain
    row = spec_row(_spec("b", embedding_extra_body={}, embedding_input_normalize=["uppercase"],
                         embedding_max_input_chars=0, embedding_input_overflow="refuse"))
    assert row["embedding_extra_body"] == {} and row["embedding_input_normalize"] == ["uppercase"]
    assert row["embedding_max_input_chars"] == 0 and row["embedding_input_overflow"] == "refuse"
    assert CollectionSpec.model_validate(row) == _spec(
        "b", embedding_extra_body={}, embedding_input_normalize=["uppercase"],
        embedding_max_input_chars=0, embedding_input_overflow="refuse")


async def test_sqlite_round_trip_keeps_null_vs_empty(tmp_path):
    store = SqliteCollectionStore(str(tmp_path / "c.db"))
    a = _spec("a")
    b = _spec("b", embedding_extra_body={}, embedding_input_normalize=[])
    c = _spec("c", embedding_extra_body={"modality": "codon"},
              embedding_input_normalize=["strip_whitespace", "uppercase"],
              embedding_max_input_chars=1000, embedding_input_overflow="refuse")
    for s in (a, b, c):
        await store.put(s)
    got = {s.id: s for s in await store.list_specs()}
    assert got["a"].embedding_extra_body is None and got["a"].embedding_input_normalize is None
    assert got["b"].embedding_extra_body == {} and got["b"].embedding_input_normalize == []
    assert got["c"] == c


def test_sqlite_migrates_an_older_table(tmp_path):
    """A table created before these columns gains them (NULL = inherit)."""
    import sqlite3

    path = tmp_path / "old.db"
    conn = sqlite3.connect(path)
    conn.execute("CREATE TABLE collections (id TEXT PRIMARY KEY, collection TEXT NOT NULL)")
    conn.commit()
    conn.close()
    SqliteCollectionStore(str(path))
    cols = {r[1] for r in sqlite3.connect(path).execute("PRAGMA table_info(collections)")}
    assert {"embedding_extra_body", "embedding_input_normalize",
            "embedding_max_input_chars", "embedding_input_overflow"} <= cols


# --------------------------------------------------------------------------- #
# Ingest-time length guard (the pipeline)
# --------------------------------------------------------------------------- #
class _CapturingEmbedder:
    def __init__(self, policy: EmbedInputPolicy) -> None:
        self.input_policy = policy
        self.sent: list[str] = []

    async def embed(self, texts):
        texts = self.input_policy.normalized(texts)
        self.sent.extend(texts)
        return [[0.0] * DIM for _ in texts]

    async def embed_isolated(self, texts):
        return await self.embed(texts), 0


def _pipeline(policy: EmbedInputPolicy) -> tuple[IngestionPipeline, _CapturingEmbedder]:
    emb = _CapturingEmbedder(policy)
    p = IngestionPipeline(loader=None, chunker=None, embedder=emb,  # type: ignore[arg-type]
                          vector_store=InMemoryVectorStore(), text_index=InMemoryTextIndex())
    return p, emb


def _chunks() -> list[Chunk]:
    return [
        Chunk(id="d1-0", doc_id="d1", content="a c g t"),          # 4 chars
        Chunk(id="d1-1", doc_id="d1", content="acgtacgtac gt"),    # 12 chars
        Chunk(id="d2-0", doc_id="d2", content="ac"),               # 2
    ]


async def test_ingest_guard_off_sends_everything_unchanged():
    p, emb = _pipeline(EmbedInputPolicy())
    kept, quarantined = await p._embed_and_link(_chunks(), "t")
    assert len(kept) == 3 and quarantined == 0
    assert emb.sent == ["a c g t", "acgtacgtac gt", "ac"]


async def test_ingest_guard_warn_sends_unchanged_and_logs_once_per_document(caplog):
    p, emb = _pipeline(EmbedInputPolicy(max_chars=10, overflow="warn"))
    with caplog.at_level(logging.WARNING, logger="ragstack.ingestion.pipeline"):
        kept, quarantined = await p._embed_and_link(_chunks(), "t")
    assert len(kept) == 3 and quarantined == 0
    assert emb.sent == ["a c g t", "acgtacgtac gt", "ac"]
    lines = [r.getMessage() for r in caplog.records if "over limit" in r.getMessage()]
    assert len(lines) == 1
    assert "doc d1: 1 of 2 chunk(s) exceed 10" in lines[0] and "longest 12" in lines[0]
    assert "acgt" not in lines[0]  # never the text


async def test_ingest_guard_refuse_quarantines_like_poison():
    p, emb = _pipeline(EmbedInputPolicy(max_chars=10, overflow="refuse"))
    chunks = _chunks()
    kept, quarantined = await p._embed_and_link(chunks, "t")
    assert [c.id for c in kept] == ["d1-0", "d2-0"]
    assert quarantined == 1
    assert emb.sent == ["a c g t", "ac"]  # the over-long one was never sent


async def test_ingest_guard_all_refused_makes_no_call():
    p, emb = _pipeline(EmbedInputPolicy(max_chars=1, overflow="refuse"))
    kept, quarantined = await p._embed_and_link(_chunks(), "t")
    assert kept == [] and quarantined == 3 and emb.sent == []


async def test_normalisation_applies_before_the_count_and_never_to_stored_content():
    # "a b c d e" is 5 non-whitespace chars either way; uppercase does not
    # change the count, strip_whitespace does not either (whitespace is not
    # counted) — but a policy measures the NORMALISED text, which this pins
    # with a character whose upper-case form is two characters (ß -> SS).
    policy = EmbedInputPolicy(normalize=("strip_whitespace", "uppercase"), max_chars=5,
                              overflow="refuse")
    assert policy.measure("ß ß ß", "passage") == 6  # "SSSSSS" — counted after normalisation
    p, emb = _pipeline(policy)
    chunks = [Chunk(id="x", doc_id="d", content="a c g"), Chunk(id="y", doc_id="d", content="ß ß ß")]
    kept, quarantined = await p._embed_and_link(chunks, "t")
    assert [c.id for c in kept] == ["x"] and quarantined == 1
    assert emb.sent == ["ACG"]
    assert kept[0].content == "a c g"  # stored content untouched


# --------------------------------------------------------------------------- #
# The gowe ingest path cannot apply the policy: refused at submit time
# --------------------------------------------------------------------------- #
@pytest.mark.parametrize("policy,refused", [
    (EmbedInputPolicy(), None),
    (EmbedInputPolicy(overflow="refuse"), None),  # guard off: overflow alone is inert
    (EmbedInputPolicy(extra_body={"modality": "codon"}), "embedding_extra_body"),
    (EmbedInputPolicy(normalize=("uppercase",)), "embedding_input_normalize"),
    (EmbedInputPolicy(max_chars=10), None),  # warn-only: the worker's vectors are the same
    (EmbedInputPolicy(max_chars=10, overflow="refuse"), "embedding_max_input_chars"),
])
def test_gowe_ingest_refuses_a_policy_the_worker_cannot_apply(policy, refused):
    from types import SimpleNamespace

    from fastapi import HTTPException

    from ragstack.api.routers.documents import _refuse_embedding_input_policy_on_gowe

    entry = SimpleNamespace(id="c", input_policy=policy)
    if refused is None:
        _refuse_embedding_input_policy_on_gowe(entry)  # type: ignore[arg-type]
        return
    with pytest.raises(HTTPException) as exc:
        _refuse_embedding_input_policy_on_gowe(entry)  # type: ignore[arg-type]
    assert exc.value.status_code == 422 and refused in exc.value.detail
