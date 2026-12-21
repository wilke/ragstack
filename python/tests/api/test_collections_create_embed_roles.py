"""POST /v1/collections with the role-aware embedding fields (#1061 parts A
and B): ``embedding_query_prefix``, ``embedding_passage_prefix``,
``embedding_query_extra_body``, ``embedding_output_dim``. Admin-only,
validated (422) before anything is reserved, recorded on the spec only when
set, part of the content address (spec_hash + physical name) only when set,
tenant defaults recorded at create on the tenant's backend, reported by the
create response and the listing, and applied by the built entry's embedder
and vector store. No network."""
from __future__ import annotations

import json
from pathlib import Path

import jsonschema
import pytest

from ragstack.api import security
from ragstack.api.security import ROLE_ADMIN
from ragstack.collection_store import CollectionSpec
from ragstack.config import settings
from ragstack.embedders import BatchingEmbedder

pytestmark = pytest.mark.asyncio

_SCHEMAS = Path(__file__).resolve().parents[3] / "contracts" / "schemas"

EMB = {
    "id": "emb-roles", "task": "embedding", "provider": "vllm",
    "base_urls": ["http://localhost:9100"], "model": "test/roles", "dim": 8,
}
ROLES = {
    "embedding_query_prefix": "query: ",
    "embedding_passage_prefix": "passage: ",
    "embedding_query_extra_body": {"input_type": "query"},
    "embedding_output_dim": 4,
}


@pytest.fixture(autouse=True)
def _admin(monkeypatch):
    monkeypatch.setattr(security.settings, "api_keys", [])
    monkeypatch.setattr(security.settings, "default_role", ROLE_ADMIN)


@pytest.fixture
def registry_file(monkeypatch, tmp_path):
    f = tmp_path / "roles.collections.json"
    monkeypatch.setattr(settings, "collections_file", str(f))
    return f


def _rows(f) -> dict[str, dict]:
    return {r["id"]: r for r in json.loads(f.read_text())} if f.exists() else {}


def _entry(cid: str):
    from ragstack.api.main import app

    return app.state.collections.resolve(cid)


async def _register(client) -> None:
    r = await client.post("/v1/admin/models/registry", json=EMB)
    assert r.status_code == 201, r.text


def _validate_info(body: dict) -> None:
    schema = json.loads((_SCHEMAS / "collection_info.json").read_text())
    jsonschema.Draft202012Validator(schema).validate(body)


async def test_admin_create_records_reports_and_applies(client, registry_file):
    await _register(client)
    r = await client.post("/v1/collections",
                          json={"embedding": "emb-roles", "id": "roles", **ROLES})
    assert r.status_code == 201, r.text
    info = r.json()
    _validate_info(info)
    for k, v in ROLES.items():
        assert info[k] == v, k
    assert info["dim"] == 8  # the model's dimension; the stored size is the output dim
    listed = {c["id"]: c for c in (await client.get("/v1/collections")).json()["collections"]}
    for k, v in ROLES.items():
        assert listed["roles"][k] == v, k

    row = _rows(registry_file)["roles"]
    for k, v in ROLES.items():
        assert row[k] == v, k
    spec = CollectionSpec(**row)
    assert spec.vector_dim() == 4

    entry = _entry("roles")
    assert isinstance(entry.embedder, BatchingEmbedder)
    policy = entry.embedder.input_policy
    assert (policy.query_prefix, policy.passage_prefix, policy.output_dim) == (
        "query: ", "passage: ", 4)
    assert policy.query_extra_body == {"input_type": "query"}
    # The physical collection is created with the STORED vector size.
    assert entry.vector_store._vector_size == 4, type(entry.vector_store)


async def test_role_fields_enter_the_content_address(client, registry_file):
    """Same model + chunk, with and without a role field: different physical
    stores (two corpora that differ only by a prefix must not share one)."""
    await _register(client)
    a = await client.post("/v1/collections", json={"embedding": "emb-roles"})
    b = await client.post("/v1/collections", json={"embedding": "emb-roles",
                                                    "embedding_passage_prefix": "passage: "})
    assert a.status_code == 201 and b.status_code == 201, (a.text, b.text)
    rows = _rows(registry_file)
    ra, rb = rows[a.json()["id"]], rows[b.json()["id"]]
    assert ra["collection"] != rb["collection"]
    assert CollectionSpec(**ra).spec_hash() != CollectionSpec(**rb).spec_hash()


async def test_absent_fields_leave_row_and_name_as_before(client, registry_file):
    await _register(client)
    r = await client.post("/v1/collections", json={
        "embedding": "emb-roles", "id": "plain",
        **dict.fromkeys(ROLES)})
    assert r.status_code == 201, r.text
    row = _rows(registry_file)["plain"]
    assert not any(k in row for k in ROLES)
    info = r.json()
    assert info["embedding_query_prefix"] == "" and info["embedding_output_dim"] is None
    assert info["embedding_query_extra_body"] == {}


async def test_tenant_defaults_are_recorded_on_the_tenant_backend(
        client, registry_file, monkeypatch):
    monkeypatch.setattr(settings, "embedding_query_prefix", "q: ")
    monkeypatch.setattr(settings, "embedding_passage_prefix", "p: ")
    r = await client.post("/v1/collections", json={"id": "inherit"})
    assert r.status_code == 201, r.text
    row = _rows(registry_file)["inherit"]
    assert row["embedding_query_prefix"] == "q: " and row["embedding_passage_prefix"] == "p: "
    # A request value wins over the tenant default.
    r = await client.post("/v1/collections",
                          json={"id": "own", "embedding_query_prefix": "mine: "})
    assert _rows(registry_file)["own"]["embedding_query_prefix"] == "mine: "
    # Another model does not inherit the tenant's prefixes.
    await _register(client)
    r = await client.post("/v1/collections", json={"embedding": "emb-roles", "id": "other"})
    assert r.status_code == 201, r.text
    assert "embedding_query_prefix" not in _rows(registry_file)["other"]


@pytest.mark.parametrize("field,value", list(ROLES.items()))
async def test_non_admin_setting_a_role_field_is_403(client, registry_file, monkeypatch,
                                                     field, value):
    monkeypatch.setattr(security.settings, "default_role", "user")
    r = await client.post("/v1/collections", json={"id": "u", field: value})
    assert r.status_code == 403, r.text
    assert "admin-only" in r.json()["detail"] and field in r.json()["detail"]


@pytest.mark.parametrize("body,needle", [
    ({"embedding_output_dim": 9}, "larger"),
    ({"embedding_output_dim": 0}, "at least 1"),
    ({"embedding_output_dim": 4, "embedding_extra_body": {"dimensions": 4}}, "exclusive"),
    ({"embedding_output_dim": 4, "embedding_query_extra_body": {"dimensions": 4}}, "exclusive"),
    ({"embedding_query_prefix": "x" * 2001}, "cap is 2000"),
    ({"embedding_passage_prefix": "y" * 2001}, "embedding_passage_prefix"),
    ({"embedding_query_extra_body": {"model": "m"}}, "embedding_query_extra_body"),
    ({"embedding_query_extra_body": {"api_key": "k"}}, "credential"),
])
async def test_bad_values_are_422_before_anything_is_reserved(client, registry_file,
                                                              body, needle):
    await _register(client)
    r = await client.post("/v1/collections",
                          json={"embedding": "emb-roles", "id": "bad", **body})
    assert r.status_code == 422, r.text
    assert needle in r.json()["detail"]
    assert "bad" not in _rows(registry_file)


@pytest.mark.parametrize("body", [
    {"embedding_output_dim": "4"}, {"embedding_output_dim": 4.0},
    {"embedding_output_dim": True}, {"embedding_query_prefix": 5},
    {"embedding_query_extra_body": [1]},
])
async def test_wrong_json_types_are_422(client, registry_file, body):
    r = await client.post("/v1/collections", json={"id": "t", **body})
    assert r.status_code == 422, r.text


async def test_query_extra_body_on_a_sidecar_collection_is_422(client, registry_file,
                                                                monkeypatch):
    monkeypatch.setattr(settings, "embedding_api", "sidecar")
    r = await client.post("/v1/collections",
                          json={"id": "sc", "embedding_query_extra_body": {"t": 1}})
    assert r.status_code == 422, r.text
    assert "sidecar" in r.json()["detail"]


class _RecordingBase:
    """Stands in for the entry's OpenAI client: records what it is sent."""

    def __init__(self) -> None:
        self.calls: list[tuple[list[str], dict | None]] = []

    async def embed(self, texts, *, extra_body=None):
        self.calls.append((list(texts), extra_body))
        return [[1.0] * 8 for _ in texts]


async def test_retrieve_embeds_the_query_with_its_prefix_and_body(
        client, registry_file, monkeypatch):
    from ragstack.api import deps

    monkeypatch.setattr(deps.settings, "vector_backend", "memory")
    await _register(client)
    r = await client.post("/v1/collections",
                          json={"embedding": "emb-roles", "id": "rq", **ROLES})
    assert r.status_code == 201, r.text
    entry = _entry("rq")
    base = _RecordingBase()
    entry.embedder._base = base
    r = await client.post("/v1/retrieve", json={"query": "hello", "collection": "rq"})
    assert r.status_code == 200, r.text
    assert base.calls == [(["query: hello"], {"input_type": "query"})]


async def test_a_short_backend_vector_is_502(client, registry_file, monkeypatch):
    from ragstack.api import deps

    class _Short(_RecordingBase):
        async def embed(self, texts, *, extra_body=None):
            return [[1.0] * 2 for _ in texts]

    monkeypatch.setattr(deps.settings, "vector_backend", "memory")
    await _register(client)
    r = await client.post("/v1/collections",
                          json={"embedding": "emb-roles", "id": "short", **ROLES})
    assert r.status_code == 201, r.text
    _entry("short").embedder._base = _Short()
    r = await client.post("/v1/retrieve", json={"query": "hello", "collection": "short"})
    assert r.status_code == 502, r.text
    assert "embedding_output_dim" in r.json()["detail"]


def _role_entry(**kw):
    from ragstack.api.collections import CollectionEntry
    from ragstack.embed_input import EmbedInputPolicy

    return CollectionEntry(id="g", label="g", collection="g", model="m", dim=8,
                           chunk_method="fixed", chunk_size=1, chunk_overlap=0,
                           chunk_params={}, is_shared_surface=False, retriever=None,
                           vector_store=None, text_index=None,
                           input_policy=EmbedInputPolicy(**kw))


_ROLE_KW = {"embedding_passage_prefix": {"passage_prefix": "passage: "},
            "embedding_output_dim": {"output_dim": 4}}


def _text_naming(image: str) -> str:
    """A minimal workflow text whose one tool names ``image`` (no embed step)."""
    return ("cwlVersion: v1.2\nclass: Workflow\ninputs: {}\noutputs: {}\nsteps:\n"
            "  ingest:\n    in: {}\n    out: []\n    run:\n      class: CommandLineTool\n"
            "      requirements:\n        DockerRequirement:\n"
            f"          dockerPull: {image}\n          dockerImageId: {image}\n"
            "      baseCommand: [python, /opt/ragstack/scripts/ingest_shard.py]\n"
            "      inputs: {}\n      outputs: {}\n")


@pytest.mark.parametrize("field", list(_ROLE_KW))
@pytest.mark.parametrize("image", ["ragstack-tools-v1.6.24-b1.sif",
                                   "ragstack-tools-v1.6.26-b1.sif",
                                   "ragstack-worker.sif"])
async def test_gowe_ingest_with_passage_fields_on_an_older_image_is_422(field, image):
    """#1061: only a tools image from v1.6.27 applies the passage prefix /
    output dimension (an older one stores vectors without them, with no
    error), so a text naming an older or an unstamped image is refused, and
    the refusal names the image. MUTATION: drop the image gate → no raise."""
    from fastapi import HTTPException

    from ragstack.api.routers import documents

    entry = _role_entry(**_ROLE_KW[field])
    with pytest.raises(HTTPException) as e:
        documents._refuse_passage_role_fields_on_gowe(entry, _text_naming(image))
    assert e.value.status_code == 422 and field in e.value.detail
    assert image in e.value.detail and "v1.6.27" in e.value.detail


@pytest.mark.parametrize("field", list(_ROLE_KW))
async def test_gowe_ingest_with_passage_fields_on_a_capable_image_is_admitted(field):
    """MUTATION: raise ``FIRST_TOOLS_TAG_WITH_ROLE_FIELDS`` past 1.6.27 → raises."""
    from ragstack.api.routers import documents

    entry = _role_entry(**_ROLE_KW[field])
    for image in ("ragstack-tools-v1.6.27-b1.sif", "ragstack-tools-v1.7.0+abc1234-b1.sif"):
        documents._refuse_passage_role_fields_on_gowe(entry, _text_naming(image))
    # The pre-existing policy refusal no longer covers the passage fields.
    documents._refuse_embedding_input_policy_on_gowe(entry)


async def test_passage_fields_on_an_unwired_embed_workflow_are_422():
    """A capable image is not enough when the workflow's embed_shard.py step
    does not bind collection_id: that step embeds unresolved."""
    from fastapi import HTTPException

    from ragstack.api.routers import documents

    image = "ragstack-tools-v1.6.27-b1.sif"
    text = _text_naming(image).replace("ingest_shard.py", "embed_shard.py")
    with pytest.raises(HTTPException) as e:
        documents._refuse_passage_role_fields_on_gowe(_role_entry(output_dim=4), text)
    assert e.value.status_code == 422 and "collection_id" in e.value.detail


async def test_query_fields_and_the_other_policies_are_unchanged_on_gowe():
    """The query-side fields never block a GoWe ingest, whatever the image;
    the pre-existing refusals (extra body etc.) still fire, whatever the
    image."""
    from fastapi import HTTPException

    from ragstack.api.routers import documents

    query_only = _role_entry(query_prefix="query: ", query_extra_body={"t": 1})
    documents._refuse_passage_role_fields_on_gowe(query_only, _text_naming("ragstack-worker.sif"))
    documents._refuse_embedding_input_policy_on_gowe(query_only)
    with pytest.raises(HTTPException) as e:
        documents._refuse_embedding_input_policy_on_gowe(
            _role_entry(extra_body={"input_type": "passage"}, output_dim=4))
    assert "embedding_extra_body" in e.value.detail
    assert "embedding_output_dim" not in e.value.detail


async def test_http_ingest_sends_the_passage_prefix_and_stores_cut_unit_vectors(
        client, registry_file, monkeypatch, tmp_path):
    """POST /v1/ingest into a collection with a passage prefix and an output
    dimension: the embedder is sent ``passage: <chunk>``, the stored chunk
    text is the chunk without the prefix, and the stored vector has the
    output dimension and unit norm (the backend answers 8-d vectors)."""
    import math

    from ragstack.api.main import app

    monkeypatch.setattr(settings, "vector_backend", "memory")
    monkeypatch.setattr(settings, "text_backend", "memory")
    monkeypatch.setattr(settings, "require_durable_backends", False)
    monkeypatch.setattr(settings, "collection_manifest_dir", "")
    monkeypatch.setattr(settings, "chunk_max_tokens", 4096)
    monkeypatch.setattr(settings, "chunk_token_counter", "estimate")
    monkeypatch.setattr(app.state, "kg_extractor", None, raising=False)
    await _register(client)
    r = await client.post("/v1/collections", json={
        "embedding": "emb-roles", "id": "ing", **ROLES,
        "chunk": {"method": "fixed", "size": 500, "overlap": 0}})
    assert r.status_code == 201, r.text
    entry = _entry("ing")
    base = _RecordingBase()
    entry.embedder._base = base

    text = "Marmalade is a fruit preserve made from the juice and peel of citrus fruits."
    src = tmp_path / "doc.txt"
    src.write_text(text, encoding="utf-8")
    r = await client.post("/v1/ingest", json={"source": str(src), "collection": "ing"})
    assert r.status_code == 200, r.text

    stored = entry.vector_store._chunks
    assert stored, "nothing was stored"
    sent = [t for texts, _body in base.calls for t in texts]
    assert sent == ["passage: " + c.content for c in stored]
    assert all(body is None for _texts, body in base.calls)  # passages: the client's body
    for c in stored:
        assert not c.content.startswith("passage: ")
        assert "Marmalade" in c.content
        assert len(c.embedding) == ROLES["embedding_output_dim"]
        assert math.isclose(math.sqrt(sum(x * x for x in c.embedding)), 1.0, rel_tol=1e-9)


async def test_a_control_character_in_a_prefix_is_422(client, registry_file):
    await _register(client)
    for value in ("query\x00: ", "query:\r", "\x1b[1mq", "q\x7f"):
        r = await client.post("/v1/collections", json={
            "embedding": "emb-roles", "id": "ctl", "embedding_query_prefix": value})
        assert r.status_code == 422, (value, r.text)
        assert "control character" in r.json()["detail"]
    # Tab and newline are allowed (an instruction prefix ends its line).
    r = await client.post("/v1/collections", json={
        "embedding": "emb-roles", "id": "instr",
        "embedding_query_prefix": "Instruct: retrieve\nQuery:\t"})
    assert r.status_code == 201, r.text
