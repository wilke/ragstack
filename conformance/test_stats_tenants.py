"""Conformance tests for GET /v1/stats/tenants (black-box over HTTP).

The body is validated against ``TenantsResponse`` in contracts/openapi.yaml.
Beyond the shape the tests assert who the caller is told about:

* any authenticated caller may ask; an unauthenticated one is refused (401);
* the first row is the caller's own tenant (``own: true``), every other row
  is ``own: false``, and ``readable`` starts with the caller's tenant;
* ``policy`` (the TENANT_COLLECTIONS map, which names other tenants) is null
  for a non-admin;
* ``counts=false`` leaves every count null; a value that is not a boolean is
  a 422;
* two tenant-mapped keys are told different tenants.

Implementation-neutral: nothing here depends on a particular store backend
or on data being present.
"""
from __future__ import annotations

import os
from pathlib import Path

import httpx
import jsonschema
import pytest
import yaml

from conftest import skip_no_credential

pytestmark = pytest.mark.asyncio

_CONTRACTS = Path(__file__).resolve().parent.parent / "contracts"


def _key(name: str) -> str | None:
    return os.environ.get(name) or None


@pytest.fixture(scope="module")
def tenants_schema() -> dict:
    doc = yaml.safe_load((_CONTRACTS / "openapi.yaml").read_text())
    components = doc["components"]["schemas"]
    # Resolve the component references in place, for jsonschema.
    return {
        "$ref": "#/components/schemas/TenantsResponse",
        "components": {"schemas": components},
    }


def _validate(body: dict, schema: dict) -> None:
    jsonschema.validate(instance=body, schema=schema, cls=jsonschema.Draft202012Validator)


async def _get(c: httpx.AsyncClient, key: str | None, query: str = "") -> httpx.Response:
    headers = {"X-API-Key": key} if key else {}
    return await c.get("/v1/stats/tenants" + query, headers=headers)


def _check_rows(body: dict) -> None:
    rows = body["tenants"]
    assert rows, "a caller always has its own row"
    assert rows[0]["tenant"] == body["tenant"] and rows[0]["own"] is True, rows[0]
    for row in rows[1:]:
        assert row["own"] is False, row
        assert row["tenant"] != body["tenant"], row
    assert body["readable"] and body["readable"][0] == body["tenant"], body["readable"]
    for row in rows:
        for cell in row["collections"]:
            for k in ("vector_count", "text_count"):
                assert cell.get(k) is None or cell[k] >= 0, cell


async def test_stats_tenants_schema(anon_client: httpx.AsyncClient, tenants_schema: dict) -> None:
    key = _key("RAGSTACK_API_KEY")
    resp = await _get(anon_client, key)
    assert resp.status_code == 200, resp.text
    body = resp.json()
    _validate(body, tenants_schema)
    _check_rows(body)
    if key:
        assert body["auth_enabled"] is True


async def test_stats_tenants_requires_key_when_configured(anon_client: httpx.AsyncClient) -> None:
    if not _key("RAGSTACK_API_KEY"):
        skip_no_credential("server is keyless (no RAGSTACK_API_KEY); nothing to enforce")
    assert (await _get(anon_client, None)).status_code == 401
    assert (await _get(anon_client, "not-a-configured-key-0000")).status_code == 401


async def test_stats_tenants_non_admin_gets_no_policy(
    anon_client: httpx.AsyncClient, tenants_schema: dict
) -> None:
    key = _key("RAGSTACK_API_KEY_NONADMIN")
    if not key:
        skip_no_credential("needs a valid non-admin key (RAGSTACK_API_KEY_NONADMIN)")
    resp = await _get(anon_client, key)
    assert resp.status_code == 200, resp.text
    body = resp.json()
    _validate(body, tenants_schema)
    _check_rows(body)
    assert body["role"] != "admin", body["role"]
    assert body["policy"] is None, "policy names other tenants; a non-admin is not told it"


async def test_stats_tenants_admin(anon_client: httpx.AsyncClient, tenants_schema: dict) -> None:
    key = _key("RAGSTACK_API_KEY_ADMIN")
    if not key:
        skip_no_credential("needs an admin key (RAGSTACK_API_KEY_ADMIN)")
    resp = await _get(anon_client, key)
    assert resp.status_code == 200, resp.text
    body = resp.json()
    _validate(body, tenants_schema)
    _check_rows(body)
    assert body["role"] == "admin"


async def test_stats_tenants_counts_off(anon_client: httpx.AsyncClient, tenants_schema: dict) -> None:
    resp = await _get(anon_client, _key("RAGSTACK_API_KEY"), "?counts=false")
    assert resp.status_code == 200, resp.text
    body = resp.json()
    _validate(body, tenants_schema)
    for row in body["tenants"]:
        for cell in row["collections"]:
            assert cell.get("vector_count") is None and cell.get("text_count") is None, cell


async def test_stats_tenants_counts_must_be_boolean(anon_client: httpx.AsyncClient) -> None:
    resp = await _get(anon_client, _key("RAGSTACK_API_KEY"), "?counts=maybe")
    assert resp.status_code == 422, resp.text


async def test_stats_tenants_two_keys_two_tenants(anon_client: httpx.AsyncClient) -> None:
    a, b = _key("RAGSTACK_API_KEY"), _key("RAGSTACK_API_KEY_B")
    if not (a and b):
        skip_no_credential("needs two tenant-mapped keys (RAGSTACK_API_KEY, RAGSTACK_API_KEY_B)")
    assert a != b, "RAGSTACK_API_KEY and RAGSTACK_API_KEY_B hold the same value (#405)"
    ta = (await _get(anon_client, a)).json()
    tb = (await _get(anon_client, b)).json()
    assert ta["tenant"] != tb["tenant"]
    # Neither is told it owns the other's tenant.
    assert all(r["own"] is False for r in ta["tenants"] if r["tenant"] == tb["tenant"])
    assert all(r["own"] is False for r in tb["tenants"] if r["tenant"] == ta["tenant"])
