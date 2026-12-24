"""Conformance: POST /v1/collections sets the vector storage type (#1059).

``vector_datatype`` in ``collection_create_request.json``: exactly ``float32``
or ``float16``, omitted/null = the tenant's ``QDRANT_VECTOR_DATATYPE``, open to
every creator (not admin-only). The create response and the listing report the
RECORDED value (``collection_info.json``).

Both impls: an accepted value is answered 201 and echoed; a value outside the
enum, or of the wrong JSON type, is a 422. Python-authoritative: a concrete default
(one of the two values; exactly CONFORMANCE_EXPECT_VECTOR_DATATYPE when that
is set) reported back when the field is absent (the Go scaffold reads no tenant
setting) and the field on the listing (the Go scaffold has no registry).
"""
from __future__ import annotations

import os

import httpx
import jsonschema
import pytest

pytestmark = pytest.mark.asyncio

_ID = "conf-vdtype"
_BAD_ID = "conf-vdtype-bad"


def _validate_info(info: dict, schemas: dict[str, dict]) -> None:
    store = {s.get("$id", n): s for n, s in schemas.items()}
    resolver = jsonschema.RefResolver.from_schema({}, store=store)
    jsonschema.validate(
        instance={"collections": [info], "default": info["id"]},
        schema=schemas["collections_response"], resolver=resolver,
    )


def _creator(admin_headers: dict[str, str], auth_headers: dict[str, str]) -> dict[str, str]:
    """Any creator may set the field; prefer the admin key when one is
    configured only because admins are exempt from the create rate limit and
    the per-owner quota, which this file would otherwise spend."""
    return admin_headers or auth_headers


async def _listed(client: httpx.AsyncClient, headers: dict) -> dict[str, dict]:
    resp = await client.get("/v1/collections", headers=headers)
    assert resp.status_code == 200, resp.text
    return {c["id"]: c for c in resp.json()["collections"]}


async def _create(client: httpx.AsyncClient, body: dict, headers: dict) -> httpx.Response:
    resp = await client.post("/v1/collections", json=body, headers=headers)
    if resp.status_code == 403 and "ALLOW_USER_COLLECTION_CREATE" in resp.text:
        pytest.skip("user collection creation is closed on this server for this caller")
    return resp


@pytest.mark.needs_write
@pytest.mark.parametrize("datatype", ["float32", "float16"])
async def test_accepted_value_is_reported_and_listed(
    client: httpx.AsyncClient, admin_headers: dict[str, str], auth_headers: dict[str, str],
    write_impl: str, schemas: dict[str, dict], datatype: str,
) -> None:
    headers = _creator(admin_headers, auth_headers)
    cid = f"{_ID}-{datatype}"
    created = await _create(client, {"id": cid, "vector_datatype": datatype}, headers)
    try:
        assert created.status_code == 201, created.text
        info = created.json()
        _validate_info(info, schemas)
        assert info["vector_datatype"] == datatype
        if write_impl == "python":
            listed = await _listed(client, headers)
            assert listed[cid]["vector_datatype"] == datatype
    finally:
        if created.status_code == 201 and write_impl == "python":
            await client.delete(f"/v1/collections/{cid}?purge=true", headers=headers)


@pytest.mark.needs_write
async def test_absent_reports_the_resolved_default(
    client: httpx.AsyncClient, admin_headers: dict[str, str], auth_headers: dict[str, str],
    write_impl: str, schemas: dict[str, dict],
) -> None:
    """Omitted → the tenant default, RECORDED resolved: the response and the
    listing carry a concrete type, never null, for a collection created now.

    The server's default is its own setting (float16 unless the tenant opted
    out), which this client cannot see — a suite pointed at a deployed tenant
    does not share its environment. So any enum value is accepted, unless
    CONFORMANCE_EXPECT_VECTOR_DATATYPE names the one expected."""
    if write_impl != "python":
        pytest.skip("the resolved default is python-authoritative (the Go scaffold "
                    "reads no QDRANT_VECTOR_DATATYPE)")
    headers = _creator(admin_headers, auth_headers)
    cid = f"{_ID}-default"
    created = await _create(client, {"id": cid}, headers)
    try:
        assert created.status_code == 201, created.text
        info = created.json()
        _validate_info(info, schemas)
        expected = os.environ.get("CONFORMANCE_EXPECT_VECTOR_DATATYPE", "").strip().lower()
        if expected:
            assert info["vector_datatype"] == expected, info
        else:
            assert info["vector_datatype"] in ("float32", "float16"), info
        listed = await _listed(client, headers)
        assert listed[cid]["vector_datatype"] == info["vector_datatype"]
    finally:
        if created.status_code == 201:
            await client.delete(f"/v1/collections/{cid}?purge=true", headers=headers)


@pytest.mark.needs_write
@pytest.mark.parametrize("value", ["uint8", "float64", "FLOAT16", " float16", ""])
async def test_value_outside_the_enum_is_422(
    client: httpx.AsyncClient, admin_headers: dict[str, str], auth_headers: dict[str, str],
    write_impl: str, value: str,
) -> None:
    headers = _creator(admin_headers, auth_headers)
    resp = await _create(client, {"id": _BAD_ID, "vector_datatype": value}, headers)
    assert resp.status_code == 422, resp.text
    assert "vector_datatype" in resp.text, resp.text
    if write_impl == "python":
        assert _BAD_ID not in await _listed(client, headers)


@pytest.mark.needs_write
@pytest.mark.parametrize("value", [5, True, ["float16"]])
async def test_wrong_json_type_is_422(
    client: httpx.AsyncClient, admin_headers: dict[str, str], auth_headers: dict[str, str],
    value: object,
) -> None:
    """Both impls decode the field as a string."""
    headers = _creator(admin_headers, auth_headers)
    resp = await _create(client, {"id": _BAD_ID, "vector_datatype": value}, headers)
    if resp.status_code in (401, 403):
        pytest.skip("caller lacks access to the create surface")
    assert resp.status_code == 422, resp.text
