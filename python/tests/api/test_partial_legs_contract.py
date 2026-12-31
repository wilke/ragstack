"""Step P21 of ``docs/design/go-api-phase1.md``: the contract gained two
``DegradedEntry.component`` values (``vector``, ``text`` — a partial retrieval
leg) and a documented capacity 503 (the tenant's concurrency limit). Both
describe what the Go API may do when an operator opts in. This file pins the
other half of that change: **the Python API's behaviour did not move.**

* The ``Literal`` mirrors the contract enum, so the model accepts every value
  the contract allows (a Python client parsing a Go response must not choke).
* Python never EMITS the two new values: what ``_degrade`` may record is
  ``FALLBACK_COMPONENTS``, which does not list them, and a failed leg of a
  hybrid request is still the store-unavailable 503 — whatever
  ``QUERY_PARTIAL_LEGS`` says in the process environment.
* Python never answers the capacity 503: with a limit set, a request over the
  limit WAITS for a slot and is then served.
"""
from __future__ import annotations

import asyncio
import json
from pathlib import Path
from typing import get_args

import jsonschema
import pytest
import yaml

from ragstack.api.main import app
from ragstack.models import DegradedComponent, DegradedEntry
from ragstack.observability.fallbacks import FALLBACK_COMPONENTS, record_fallback
from ragstack.quota import TenantQuota
from ragstack.stores.errors import KIND_TIMEOUT, STORE_FAILURE_KINDS, StoreUnavailable
from ragstack.tenancy import DEFAULT_TENANT

_CONTRACTS = Path(__file__).resolve().parents[3] / "contracts"
ENTRY_SCHEMA = json.loads((_CONTRACTS / "schemas" / "degraded_entry.json").read_text())
ERROR_SCHEMA = json.loads((_CONTRACTS / "schemas" / "error.json").read_text())

#: The values P21 added. Go-only, and only under QUERY_PARTIAL_LEGS=true.
PARTIAL_LEG_COMPONENTS = ("vector", "text")
CAPACITY_DETAIL_PREFIX = "tenant concurrency limit reached"


# --------------------------------------------------------------------------- #
# 1. One enum, three copies
# --------------------------------------------------------------------------- #


def test_the_literal_the_json_schema_and_openapi_carry_the_same_enum():
    openapi = yaml.safe_load((_CONTRACTS / "openapi.yaml").read_text())
    component = openapi["components"]["schemas"]["DegradedEntry"]
    enum = ENTRY_SCHEMA["properties"]["component"]["enum"]

    assert component["properties"]["component"]["enum"] == enum
    assert list(get_args(DegradedComponent)) == enum
    # Additive: the six values that shipped keep their place, the two new ones
    # are appended.
    assert enum == ["rerank", "generation", "rewrite", "graph", "context", "embedding",
                    *PARTIAL_LEG_COMPONENTS]
    assert component["required"] == ENTRY_SCHEMA["required"] == ["component", "reason"]
    assert component["additionalProperties"] is False
    assert ENTRY_SCHEMA["additionalProperties"] is False
    assert (component["properties"]["reason"]["maxLength"]
            == ENTRY_SCHEMA["properties"]["reason"]["maxLength"] == 200)


@pytest.mark.parametrize("component", PARTIAL_LEG_COMPONENTS)
@pytest.mark.parametrize("reason", STORE_FAILURE_KINDS)
def test_the_model_accepts_a_partial_leg_entry(component, reason):
    """What a Go server with partial legs on sends; a Python model parsing it
    (a client, a comparison tool) must accept it and re-emit it unchanged."""
    wire = {"component": component, "reason": reason}
    jsonschema.validate(instance=wire, schema=ENTRY_SCHEMA)
    assert DegradedEntry.model_validate(wire).model_dump() == wire


def test_the_partial_leg_reasons_are_the_store_failure_kinds():
    """The contract says a `vector`/`text` entry's reason is one of the
    store-unavailable classes of ``Error.reason`` — the first three there."""
    assert tuple(STORE_FAILURE_KINDS) == ("timeout", "unreachable", "error")
    assert ERROR_SCHEMA["properties"]["reason"]["enum"][:3] == list(STORE_FAILURE_KINDS)


# --------------------------------------------------------------------------- #
# 2. Python never emits them
# --------------------------------------------------------------------------- #


def test_python_cannot_record_a_partial_leg_fallback():
    """``_degrade`` — the only place a ``DegradedEntry`` is built in the API —
    ends in ``record_fallback(component)``, which refuses a component outside
    ``FALLBACK_COMPONENTS``. Keeping the two new values out of that tuple is
    what makes "never emitted" a property of the code, not of a comment."""
    enum = ENTRY_SCHEMA["properties"]["component"]["enum"]
    assert list(FALLBACK_COMPONENTS) == [c for c in enum if c not in PARTIAL_LEG_COMPONENTS]
    for component in PARTIAL_LEG_COMPONENTS:
        with pytest.raises(KeyError):
            record_fallback(component)


def _unavailable(store: str):
    async def search(*args: object, **kwargs: object) -> object:
        raise StoreUnavailable(
            store,
            f"{store} search failed — ReadTimeout: timed out",
            kind=KIND_TIMEOUT,
            elapsed_s=30.0,
        )

    return search


@pytest.mark.parametrize("endpoint", ["/v1/query", "/v1/retrieve"])
@pytest.mark.parametrize("failed_leg", PARTIAL_LEG_COMPONENTS)
@pytest.mark.parametrize("flag", [None, "true"])
@pytest.mark.asyncio
async def test_a_failed_leg_of_a_hybrid_request_is_still_a_503(
    client, monkeypatch, endpoint, failed_leg, flag
):
    """ONE leg down, the other healthy, hybrid mode: exactly the case a Go
    server with QUERY_PARTIAL_LEGS=true answers 200 + degraded. Python answers
    the documented store-unavailable 503 — also with the Go setting present in
    its environment, which it must ignore."""
    if flag is not None:
        monkeypatch.setenv("QUERY_PARTIAL_LEGS", flag)
    if failed_leg == "vector":
        monkeypatch.setattr(app.state.vector_store, "search", _unavailable("qdrant"))
    else:
        monkeypatch.setattr(app.state.text_index, "search", _unavailable("elasticsearch"))

    resp = await client.post(endpoint, json={"query": "what is RAG?", "retrieval_mode": "hybrid"})

    assert resp.status_code == 503, resp.text
    body = resp.json()
    jsonschema.validate(instance=body, schema=ERROR_SCHEMA)
    assert body["reason"] == KIND_TIMEOUT
    assert resp.headers["retry-after"] == "5"
    assert "degraded" not in body and "sources" not in body


# --------------------------------------------------------------------------- #
# 3. Python never answers the capacity 503
# --------------------------------------------------------------------------- #


@pytest.mark.parametrize(
    "method,path,kwargs",
    [
        ("POST", "/v1/query", {"json": {"query": "what is RAG?"}}),
        ("POST", "/v1/retrieve", {"json": {"query": "what is RAG?"}}),
        ("GET", "/v1/chunks", {"params": {"ids": "__no_such_chunk__"}}),
    ],
)
@pytest.mark.asyncio
async def test_a_request_over_the_tenant_limit_waits_and_is_served(
    client, monkeypatch, method, path, kwargs
):
    """The three routes the contract documents the capacity 503 on. With the
    tenant's only slot held, a Python request neither fails nor returns: it
    queues, and is answered 200 once the slot frees. No 503, no Retry-After."""
    quota = TenantQuota(1)
    monkeypatch.setattr(app.state, "tenant_quota", quota)
    tenant = DEFAULT_TENANT  # the keyless principal's tenant

    release = asyncio.Event()
    held = asyncio.Event()

    async def hold() -> None:
        async with quota.slot(tenant):
            held.set()
            await release.wait()

    holder = asyncio.create_task(hold())
    await held.wait()
    request = asyncio.create_task(client.request(method, path, **kwargs))
    try:
        done, _ = await asyncio.wait({request}, timeout=0.3)
        assert not done, "the request must queue behind the held slot, not be answered"
    finally:
        release.set()
        await holder
    resp = await asyncio.wait_for(request, timeout=10)

    assert resp.status_code == 200, resp.text
    assert "retry-after" not in resp.headers
    assert CAPACITY_DETAIL_PREFIX not in resp.text
