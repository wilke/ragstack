"""Conformance tests for GET /v1/graph/stats (black-box over HTTP)."""
from __future__ import annotations

import os

import httpx
import jsonschema
import pytest

from conftest import skip_no_credential, skip_unless_route_is_served

pytestmark = pytest.mark.asyncio


@pytest.fixture(autouse=True)
def _python_only() -> None:
    # Not a Go phase-1 operation: skipped against Go alone (no route, 404), run
    # behind the split front, where Python answers it.
    skip_unless_route_is_served("GET", "/v1/graph/stats")


def _validate(data, schemas: dict[str, dict], name: str) -> None:
    store = {s.get("$id", n): s for n, s in schemas.items()}
    resolver = jsonschema.RefResolver.from_schema({}, store=store)
    jsonschema.validate(instance=data, schema=schemas[name], resolver=resolver)


async def test_graph_stats_schema(client: httpx.AsyncClient, schemas: dict[str, dict]) -> None:
    headers = {}
    if k := (os.environ.get("RAGSTACK_API_KEY") or None):
        headers["X-API-Key"] = k
    resp = await client.get("/v1/graph/stats", headers=headers)
    assert resp.status_code == 200, resp.text
    body = resp.json()
    _validate(body, schemas, "graph_stats_response")
    # available=false → null counts; available=true → non-negative integers.
    if body["available"]:
        assert body["entities"] >= 0 and body["relationships"] >= 0
    else:
        assert body["entities"] is None and body["relationships"] is None


async def test_graph_stats_requires_key_when_configured(
    anon_client: httpx.AsyncClient,
) -> None:
    """``anon_client``, not ``client``: the shared client carries
    ``$RAGSTACK_API_KEY`` since #405, and httpx merges its headers in."""
    if not (os.environ.get("RAGSTACK_API_KEY") or None):
        skip_no_credential("server is keyless (no RAGSTACK_API_KEY); nothing to enforce")
    assert (await anon_client.get("/v1/graph/stats")).status_code == 401
