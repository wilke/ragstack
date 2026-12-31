"""Conformance: POST /v1/collections with the role-aware embedding fields
(#1061): ``embedding_query_prefix``, ``embedding_passage_prefix``,
``embedding_query_extra_body`` and ``embedding_output_dim``.

Admin-only; a bad value is a 422; the create response and the listing report
them. Python-authoritative except the wrong-JSON-type and bound 422s, which
are not gated on the implementation (collection create is a write, outside the
Go tenant API's phase-1 routes, so in phase 1 Python answers all of it).

What the prefixes and the slice do to the vectors is covered by the Python
unit/API suites (tests/unit/test_embed_role_fields.py,
tests/api/test_collections_create_embed_roles.py): a black-box client cannot
observe what the server sends its embedding service.
"""
from __future__ import annotations

import httpx
import jsonschema
import pytest

from conftest import skip_no_credential

pytestmark = pytest.mark.asyncio

_MODEL_ID = "conf-emb-roles"
_ADMIN_ID = "conf-embroles-admin"
_USER_ID = "conf-embroles-user"
_BAD_ID = "conf-embroles-bad"
_ROLES = {
    "embedding_query_prefix": "query: ",
    "embedding_passage_prefix": "passage: ",
    "embedding_query_extra_body": {"input_type": "query"},
    "embedding_output_dim": 4,
}


def _validate_info(info: dict, schemas: dict[str, dict]) -> None:
    store = {s.get("$id", n): s for n, s in schemas.items()}
    resolver = jsonschema.RefResolver.from_schema({}, store=store)
    jsonschema.validate(
        instance={"collections": [info], "default": info["id"]},
        schema=schemas["collections_response"], resolver=resolver,
    )


async def _register_openai_style_model(client: httpx.AsyncClient, headers: dict) -> None:
    """An OpenAI-style (vllm) 8-d embedding model. Registration makes no
    network call; localhost is in the default SSRF allowlist."""
    resp = await client.post(
        "/v1/admin/models/registry",
        json={
            "id": _MODEL_ID, "task": "embedding", "provider": "vllm",
            "base_urls": ["http://localhost:9100"], "model": "conformance/emb-roles",
            "dim": 8,
        },
        headers=headers,
    )
    assert resp.status_code == 201 or (
        resp.status_code == 400 and "already exists" in resp.text
    ), resp.text


async def _listed_ids(client: httpx.AsyncClient, headers: dict) -> dict[str, dict]:
    resp = await client.get("/v1/collections", headers=headers)
    assert resp.status_code == 200, resp.text
    return {c["id"]: c for c in resp.json()["collections"]}


@pytest.mark.needs_write
async def test_admin_create_with_role_fields_is_reported_and_listed(
    client: httpx.AsyncClient, admin_headers: dict[str, str], write_impl: str,
    schemas: dict[str, dict],
) -> None:
    if write_impl != "python":
        pytest.skip("collection creation is python-authoritative")
    if not admin_headers:
        skip_no_credential("needs RAGSTACK_API_KEY_ADMIN to set the admin-only role fields")
    await _register_openai_style_model(client, admin_headers)
    created = await client.post(
        "/v1/collections",
        json={"id": _ADMIN_ID, "embedding": _MODEL_ID, **_ROLES},
        headers=admin_headers,
    )
    try:
        assert created.status_code == 201, created.text
        info = created.json()
        _validate_info(info, schemas)
        for key, value in _ROLES.items():
            assert info[key] == value, (key, info[key])
        listed = await _listed_ids(client, admin_headers)
        for key, value in _ROLES.items():
            assert listed[_ADMIN_ID][key] == value, (key, listed[_ADMIN_ID][key])
    finally:
        if created.status_code == 201:
            await client.delete(f"/v1/collections/{_ADMIN_ID}?purge=true", headers=admin_headers)


@pytest.mark.needs_write
async def test_non_admin_setting_a_role_field_is_403(
    client: httpx.AsyncClient, admin_headers: dict[str, str],
    nonadmin_headers: dict[str, str], write_impl: str,
) -> None:
    if write_impl != "python":
        pytest.skip("the role gate on create is python-authoritative")
    if not nonadmin_headers or not admin_headers:
        skip_no_credential(
            "needs RAGSTACK_API_KEY_NONADMIN (the refused caller) and "
            "RAGSTACK_API_KEY_ADMIN (to prove nothing was created)"
        )
    resp = await client.post(
        "/v1/collections",
        json={"id": _USER_ID, "embedding_query_prefix": "query: "},
        headers=nonadmin_headers,
    )
    assert resp.status_code == 403, resp.text
    assert _USER_ID not in await _listed_ids(client, admin_headers)
    if "ALLOW_USER_COLLECTION_CREATE" in resp.text:
        pytest.skip("user collection creation is closed on this server; the role-field 403 "
                    "is not reachable for a non-admin")
    assert "admin-only" in resp.text and "embedding_query_prefix" in resp.text, resp.text


@pytest.mark.parametrize("body", [
    {"embedding_output_dim": 9},                                        # above the model dim
    {"embedding_output_dim": 4, "embedding_extra_body": {"dimensions": 4}},  # exclusive
    {"embedding_query_extra_body": {"model": "x"}},                     # reserved key
    {"embedding_query_extra_body": {"api_key": "x"}},                   # credential-like
])
@pytest.mark.needs_write
async def test_bad_role_value_is_422(
    client: httpx.AsyncClient, admin_headers: dict[str, str], write_impl: str, body: dict,
) -> None:
    if write_impl != "python":
        pytest.skip("role value validation against the model is python-authoritative")
    if not admin_headers:
        skip_no_credential("needs RAGSTACK_API_KEY_ADMIN: a non-admin is refused 403 first")
    await _register_openai_style_model(client, admin_headers)
    resp = await client.post(
        "/v1/collections",
        json={"id": _BAD_ID, "embedding": _MODEL_ID, **body},
        headers=admin_headers,
    )
    assert resp.status_code == 422, resp.text
    assert "embedding_" in resp.text, resp.text
    assert _BAD_ID not in await _listed_ids(client, admin_headers)


@pytest.mark.parametrize("field,value", [
    ("embedding_query_prefix", 5),
    ("embedding_passage_prefix", ["passage: "]),
    ("embedding_query_extra_body", "input_type=query"),
    ("embedding_output_dim", "1024"),
    ("embedding_output_dim", 0),
    ("embedding_query_prefix", "x" * 2001),
])
@pytest.mark.needs_write
async def test_wrong_type_or_bound_is_422(
    client: httpx.AsyncClient, field: str, value: object, auth_headers: dict[str, str],
) -> None:
    """Both impls decode the fields with their contract types and bounds. A
    non-admin may get the 403 first on Python for a well-typed value; the
    wrong-type ones are refused before the role check on both."""
    resp = await client.post(
        "/v1/collections", json={"id": _BAD_ID, field: value}, headers=auth_headers
    )
    if resp.status_code in (401, 403):
        pytest.skip("caller lacks access to the create surface (or the admin gate answers first)")
    assert resp.status_code == 422, resp.text
