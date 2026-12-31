"""Conformance: POST /v1/collections sets the embedding input policy.

The four optional fields of ``collection_create_request.json``
(``embedding_extra_body``, ``embedding_input_normalize``,
``embedding_max_input_chars``, ``embedding_input_overflow``) set a new
collection's policy at creation. Setting any of them is admin-only; a bad value
is a 422; the create response and the listing report the values.

Python-authoritative except the wrong-JSON-type 422, which is not gated on the
implementation (collection create is a write, outside the Go tenant API's
phase-1 routes, so in phase 1 Python answers all of it).
"""
from __future__ import annotations

import httpx
import jsonschema
import pytest

from conftest import skip_no_credential

pytestmark = pytest.mark.asyncio

_MODEL_ID = "conf-emb-policy"
_ADMIN_ID = "conf-embpolicy-admin"
_USER_ID = "conf-embpolicy-user"
_BAD_ID = "conf-embpolicy-bad"
_POLICY = {
    "embedding_extra_body": {"input_type": "query"},
    "embedding_input_normalize": ["strip_whitespace", "uppercase"],
    "embedding_max_input_chars": 4096,
    "embedding_input_overflow": "refuse",
}


def _validate_info(info: dict, schemas: dict[str, dict]) -> None:
    store = {s.get("$id", n): s for n, s in schemas.items()}
    resolver = jsonschema.RefResolver.from_schema({}, store=store)
    jsonschema.validate(
        instance={"collections": [info], "default": info["id"]},
        schema=schemas["collections_response"], resolver=resolver,
    )


async def _register_openai_style_model(client: httpx.AsyncClient, headers: dict) -> None:
    """An OpenAI-style (vllm) embedding model: the extra body cannot go to a
    sidecar, and the server-default backend may be one. Registration makes no
    network call; localhost is in the default SSRF allowlist."""
    resp = await client.post(
        "/v1/admin/models/registry",
        json={
            "id": _MODEL_ID, "task": "embedding", "provider": "vllm",
            "base_urls": ["http://localhost:9100"], "model": "conformance/emb-policy",
            "dim": 8,
        },
        headers=headers,
    )
    # 400 "already exists": registered by an earlier test of this file or run.
    assert resp.status_code == 201 or (
        resp.status_code == 400 and "already exists" in resp.text
    ), resp.text


async def _listed_ids(client: httpx.AsyncClient, headers: dict) -> dict[str, dict]:
    resp = await client.get("/v1/collections", headers=headers)
    assert resp.status_code == 200, resp.text
    return {c["id"]: c for c in resp.json()["collections"]}


@pytest.mark.needs_write
async def test_admin_create_with_policy_is_reported_and_listed(
    client: httpx.AsyncClient, admin_headers: dict[str, str], write_impl: str,
    schemas: dict[str, dict],
) -> None:
    if write_impl != "python":
        pytest.skip("collection creation is python-authoritative")
    if not admin_headers:
        skip_no_credential("needs RAGSTACK_API_KEY_ADMIN to set the admin-only policy fields")
    await _register_openai_style_model(client, admin_headers)
    created = await client.post(
        "/v1/collections",
        json={"id": _ADMIN_ID, "embedding": _MODEL_ID, **_POLICY},
        headers=admin_headers,
    )
    try:
        assert created.status_code == 201, created.text
        info = created.json()
        _validate_info(info, schemas)
        for key, value in _POLICY.items():
            assert info[key] == value, (key, info[key])
        listed = await _listed_ids(client, admin_headers)
        assert _ADMIN_ID in listed
        for key, value in _POLICY.items():
            assert listed[_ADMIN_ID][key] == value, (key, listed[_ADMIN_ID][key])
    finally:
        if created.status_code == 201:
            await client.delete(f"/v1/collections/{_ADMIN_ID}?purge=true", headers=admin_headers)


@pytest.mark.needs_write
async def test_non_admin_setting_policy_is_403(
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
        json={"id": _USER_ID, "embedding_input_overflow": "refuse"},
        headers=nonadmin_headers,
    )
    assert resp.status_code == 403, resp.text
    assert _USER_ID not in await _listed_ids(client, admin_headers)
    if "ALLOW_USER_COLLECTION_CREATE" in resp.text:
        # A deployment with user creation closed answers the switch's 403
        # first (test_create_gate.py asserts that one); the policy gate behind
        # it is unreachable for a non-admin here. Not a credential skip: the
        # server simply is not configured for this assertion. Under the keyed
        # harness's main boot creation is open, so the assertion below runs.
        pytest.skip("user collection creation is closed on this server; the policy 403 "
                    "is not reachable for a non-admin")
    assert "admin-only" in resp.text and "embedding_input_overflow" in resp.text, resp.text


@pytest.mark.parametrize("field,value", [
    ("embedding_extra_body", {"model": "x"}),      # reserved key
    ("embedding_extra_body", {"api_key": "x"}),    # credential-like key
    ("embedding_input_normalize", ["lowercase"]),  # unknown op
    ("embedding_input_normalize", [" uppercase"]),  # not exactly an enum value
    ("embedding_max_input_chars", -1),
    ("embedding_max_input_chars", 2**31),          # above 2147483647
    ("embedding_input_overflow", "truncate"),
    ("embedding_input_overflow", "WARN"),          # no case folding
])
@pytest.mark.needs_write
async def test_bad_policy_value_is_422(
    client: httpx.AsyncClient, admin_headers: dict[str, str], write_impl: str,
    field: str, value: object,
) -> None:
    if write_impl != "python":
        pytest.skip("policy value validation is python-authoritative")
    if not admin_headers:
        skip_no_credential("needs RAGSTACK_API_KEY_ADMIN: a non-admin is refused 403 first")
    await _register_openai_style_model(client, admin_headers)
    resp = await client.post(
        "/v1/collections",
        json={"id": _BAD_ID, "embedding": _MODEL_ID, field: value},
        headers=admin_headers,
    )
    assert resp.status_code == 422, resp.text
    assert field in resp.text, resp.text
    assert _BAD_ID not in await _listed_ids(client, admin_headers)


@pytest.mark.parametrize("field,value", [
    ("embedding_extra_body", "not-an-object"),
    ("embedding_input_normalize", "uppercase"),
    ("embedding_max_input_chars", "many"),
    ("embedding_input_overflow", 5),
])
@pytest.mark.needs_write
async def test_wrong_json_type_is_422(
    client: httpx.AsyncClient, field: str, value: object, auth_headers: dict[str, str],
) -> None:
    """Both impls decode the fields with their contract types."""
    resp = await client.post(
        "/v1/collections", json={"id": _BAD_ID, field: value}, headers=auth_headers
    )
    if resp.status_code in (401, 403):
        pytest.skip("caller lacks access to the create surface")
    assert resp.status_code == 422, resp.text
