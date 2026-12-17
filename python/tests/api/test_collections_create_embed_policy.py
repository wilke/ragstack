"""POST /v1/collections sets the embedding input policy (PR #1057's four
CollectionSpec fields) at creation: admin-only, validated by the same
``embed_input`` validators a registry-edited entry goes through, persisted on
the spec, driving the entry's ``input_policy`` through ``resolve_policy``, and
reported by the create response and the listing. Absent = inherit, with the
spec (and its JSON registry row) exactly as before the fields existed."""
from __future__ import annotations

import json

import pytest

from ragstack.api import security
from ragstack.api.security import ROLE_ADMIN
from ragstack.config import settings
from ragstack.embed_input import EXTRA_BODY_MAX_BYTES, EmbedInputPolicy, resolve_policy

pytestmark = pytest.mark.asyncio

# An OpenAI-style (vllm) embedding model: the sidecar cannot carry an extra body.
EMB = {
    "id": "emb-policy", "task": "embedding", "provider": "vllm",
    "base_urls": ["http://localhost:9100"], "model": "test/policy", "dim": 8,
}
POLICY = {
    "embedding_extra_body": {"input_type": "query", "truncate": "END"},
    "embedding_input_normalize": ["uppercase", "strip_whitespace"],
    "embedding_max_input_chars": 512,
    "embedding_input_overflow": "refuse",
}


@pytest.fixture(autouse=True)
def _admin(monkeypatch):
    monkeypatch.setattr(security.settings, "api_keys", [])
    monkeypatch.setattr(security.settings, "default_role", ROLE_ADMIN)


@pytest.fixture
def registry_file(monkeypatch, tmp_path):
    f = tmp_path / "policy.collections.json"
    monkeypatch.setattr(settings, "collections_file", str(f))
    return f


def _rows(f) -> dict[str, dict]:
    return {r["id"]: r for r in json.loads(f.read_text())} if f.exists() else {}


async def _register(client) -> None:
    r = await client.post("/v1/admin/models/registry", json=EMB)
    assert r.status_code == 201, r.text


def _entry(cid: str):
    from ragstack.api.main import app

    return app.state.collections.resolve(cid)


def _has(cid: str) -> bool:
    from ragstack.api.main import app

    return app.state.collections.has(cid)


# --- admin create: persisted, effective, reported ---------------------------- #


async def test_admin_create_with_policy_is_persisted_and_reported(client, registry_file):
    await _register(client)
    r = await client.post(
        "/v1/collections", json={"embedding": "emb-policy", "id": "pol-all", **POLICY}
    )
    assert r.status_code == 201, r.text
    info = r.json()
    # canonical forms: normalisation ops in application order
    assert info["embedding_extra_body"] == {"input_type": "query", "truncate": "END"}
    assert info["embedding_input_normalize"] == ["strip_whitespace", "uppercase"]
    assert info["embedding_max_input_chars"] == 512
    assert info["embedding_input_overflow"] == "refuse"

    listed = {c["id"]: c for c in (await client.get("/v1/collections")).json()["collections"]}
    for k in ("embedding_extra_body", "embedding_input_normalize",
              "embedding_max_input_chars", "embedding_input_overflow"):
        assert listed["pol-all"][k] == info[k], k

    row = _rows(registry_file)["pol-all"]
    assert row["embedding_extra_body"] == {"input_type": "query", "truncate": "END"}
    assert row["embedding_input_normalize"] == ["strip_whitespace", "uppercase"]
    assert row["embedding_max_input_chars"] == 512
    assert row["embedding_input_overflow"] == "refuse"


async def test_the_entry_policy_is_the_registry_edit_path(client, registry_file):
    """The built entry's policy is resolve_policy over the persisted spec — the
    same path a registry-edited entry takes — and it rides on the embedder."""
    from ragstack.collection_store import CollectionSpec

    await _register(client)
    r = await client.post(
        "/v1/collections", json={"embedding": "emb-policy", "id": "pol-path", **POLICY}
    )
    assert r.status_code == 201, r.text
    spec = CollectionSpec(**_rows(registry_file)["pol-path"])
    entry = _entry("pol-path")
    expected = resolve_policy(settings, spec)
    assert entry.input_policy == expected
    assert expected == EmbedInputPolicy(
        extra_body={"input_type": "query", "truncate": "END"},
        normalize=("strip_whitespace", "uppercase"),
        max_chars=512,
        overflow="refuse",
    )
    assert getattr(entry.embedder, "input_policy", expected) == expected


async def test_absent_fields_leave_the_row_as_before(client, registry_file, monkeypatch):
    """Omitted (or null) = inherit: no key in the JSON row, None on the spec,
    and the listing shows the tenant's effective values."""
    monkeypatch.setattr(settings, "embedding_max_input_chars", 99)
    r = await client.post(
        "/v1/collections",
        json={"id": "pol-none", "embedding_input_overflow": None},
    )
    assert r.status_code == 201, r.text
    row = _rows(registry_file)["pol-none"]
    for k in ("embedding_extra_body", "embedding_input_normalize",
              "embedding_max_input_chars", "embedding_input_overflow"):
        assert k not in row, k
    assert r.json()["embedding_max_input_chars"] == 99  # inherited tenant value


async def test_one_field_set_the_rest_inherit(client, registry_file, monkeypatch):
    monkeypatch.setattr(settings, "embedding_max_input_chars", 77)
    monkeypatch.setattr(settings, "embedding_input_normalize", ["uppercase"])
    r = await client.post(
        "/v1/collections", json={"id": "pol-one", "embedding_input_overflow": "refuse"}
    )
    assert r.status_code == 201, r.text
    info = r.json()
    assert info["embedding_input_overflow"] == "refuse"
    assert info["embedding_max_input_chars"] == 77
    assert info["embedding_input_normalize"] == ["uppercase"]
    row = _rows(registry_file)["pol-one"]
    assert row["embedding_input_overflow"] == "refuse"
    assert "embedding_max_input_chars" not in row


async def test_explicit_empty_values_replace_the_tenant(client, registry_file, monkeypatch):
    """`[]` / `0` on the spec REPLACE the tenant's values (no inheritance)."""
    monkeypatch.setattr(settings, "embedding_max_input_chars", 77)
    monkeypatch.setattr(settings, "embedding_input_normalize", ["uppercase"])
    r = await client.post(
        "/v1/collections",
        json={"id": "pol-zero", "embedding_max_input_chars": 0,
              "embedding_input_normalize": []},
    )
    assert r.status_code == 201, r.text
    assert r.json()["embedding_max_input_chars"] == 0
    assert r.json()["embedding_input_normalize"] == []
    row = _rows(registry_file)["pol-zero"]
    assert row["embedding_max_input_chars"] == 0 and row["embedding_input_normalize"] == []


# --- authorization ---------------------------------------------------------- #


@pytest.mark.parametrize("field,value", list(POLICY.items()) + [
    ("embedding_extra_body", {}),
    ("embedding_max_input_chars", 0),
])
async def test_non_admin_setting_a_policy_field_is_403(
    client, registry_file, monkeypatch, field, value
):
    monkeypatch.setattr(security.settings, "default_role", "user")
    r = await client.post("/v1/collections", json={"id": "pol-user", field: value})
    assert r.status_code == 403, r.text
    detail = r.json()["detail"]
    assert "admin-only" in detail and field in detail
    assert not _has("pol-user") and "pol-user" not in _rows(registry_file)


async def test_non_admin_403_comes_before_the_422(client, registry_file, monkeypatch):
    monkeypatch.setattr(security.settings, "default_role", "user")
    r = await client.post(
        "/v1/collections",
        json={"id": "pol-user", "embedding_extra_body": {"model": "x"}},
    )
    assert r.status_code == 403, r.text


async def test_non_admin_may_send_null_policy_fields(client, registry_file, monkeypatch):
    monkeypatch.setattr(security.settings, "default_role", "user")
    r = await client.post(
        "/v1/collections",
        json={"id": "pol-user-null", **dict.fromkeys(POLICY)},
    )
    assert r.status_code == 201, r.text


# --- validation: 422, nothing left behind ----------------------------------- #


_BAD = [
    ("embedding_extra_body", {"model": "x"}, "may not set"),
    ("embedding_extra_body", {"input": "x"}, "may not set"),
    ("embedding_extra_body", {"api_key": "x"}, "credential-like"),
    ("embedding_extra_body", {"nested": {"Authorization": "x"}}, "credential-like"),
    ("embedding_extra_body", {"pad": "x" * (EXTRA_BODY_MAX_BYTES + 1)}, "the cap is"),
    ("embedding_input_normalize", ["lowercase"], "is not one of"),
    ("embedding_max_input_chars", -1, ">= 0"),
    ("embedding_input_overflow", "truncate", "is not one of"),
]


@pytest.mark.parametrize("field,value,needle", _BAD)
async def test_bad_policy_value_is_422_and_leaves_nothing(
    client, registry_file, field, value, needle
):
    await _register(client)
    before = _rows(registry_file)
    r = await client.post(
        "/v1/collections", json={"embedding": "emb-policy", "id": "pol-bad", field: value}
    )
    assert r.status_code == 422, r.text
    detail = r.json()["detail"]
    assert isinstance(detail, str) and needle in detail and field in detail, detail
    assert not _has("pol-bad")
    assert _rows(registry_file) == before


@pytest.mark.parametrize("field,value", [
    ("embedding_extra_body", "not-an-object"),
    ("embedding_extra_body", [1, 2]),
    ("embedding_input_normalize", "uppercase"),
    ("embedding_max_input_chars", "many"),
    ("embedding_max_input_chars", "7"),
    ("embedding_max_input_chars", True),
    ("embedding_max_input_chars", 1.5),
    ("embedding_input_overflow", 5),
])
async def test_wrong_json_type_is_422(client, registry_file, field, value):
    r = await client.post("/v1/collections", json={"id": "pol-type", field: value})
    assert r.status_code == 422, r.text
    assert not _has("pol-type")


async def test_sidecar_with_extra_body_is_422(client, registry_file, monkeypatch):
    """The server-default backend here is the sidecar: a non-empty extra body
    cannot be sent to it, so the create is refused before any reservation."""
    monkeypatch.setattr(settings, "embedding_api", "sidecar")
    r = await client.post(
        "/v1/collections",
        json={"id": "pol-sidecar", "embedding_extra_body": {"input_type": "query"}},
    )
    assert r.status_code == 422, r.text
    assert "sidecar" in r.json()["detail"]
    assert not _has("pol-sidecar") and "pol-sidecar" not in _rows(registry_file)


async def test_sidecar_with_empty_extra_body_is_allowed(client, registry_file, monkeypatch):
    monkeypatch.setattr(settings, "embedding_api", "sidecar")
    r = await client.post(
        "/v1/collections", json={"id": "pol-sidecar-empty", "embedding_extra_body": {}}
    )
    assert r.status_code == 201, r.text
    assert r.json()["embedding_extra_body"] == {}
    assert _rows(registry_file)["pol-sidecar-empty"]["embedding_extra_body"] == {}


# --- conflict: an existing id is 409, the stored values are untouched -------- #


async def test_existing_named_id_with_different_policy_is_409(client, registry_file):
    await _register(client)
    first = await client.post(
        "/v1/collections", json={"embedding": "emb-policy", "id": "pol-dup", **POLICY}
    )
    assert first.status_code == 201, first.text
    stored = _rows(registry_file)["pol-dup"]
    for body in (
        {"embedding": "emb-policy", "id": "pol-dup", **POLICY,
         "embedding_max_input_chars": 1024},
        {"embedding": "emb-policy", "id": "pol-dup"},  # policy dropped
        {"embedding": "emb-policy", "id": "pol-dup", **POLICY},  # identical
    ):
        dup = await client.post("/v1/collections", json=body)
        assert dup.status_code == 409, dup.text
    assert _rows(registry_file)["pol-dup"] == stored
    assert _entry("pol-dup").input_policy.max_chars == 512


async def test_content_addressed_create_with_different_policy_is_409(client, registry_file):
    """The policy is not part of the content address (no spec_hash/name change),
    so a corpus create with the same build spec and a different policy is the
    same id: 409, and the first create's values stay."""
    await _register(client)
    chunk = {"method": "fixed_token", "size": 256, "overlap": 32}
    first = await client.post(
        "/v1/collections",
        json={"embedding": "emb-policy", "chunk": chunk, "embedding_max_input_chars": 10},
    )
    assert first.status_code == 201, first.text
    cid = first.json()["id"]
    dup = await client.post(
        "/v1/collections",
        json={"embedding": "emb-policy", "chunk": chunk, "embedding_max_input_chars": 20},
    )
    assert dup.status_code == 409, dup.text
    assert _rows(registry_file)[cid]["embedding_max_input_chars"] == 10
