"""Conformance: partial retrieval legs (``docs/design/go-api-phase1.md`` 5.2, step P21).

The contract: ``DegradedEntry.component`` may be ``vector`` or ``text`` — on a
``hybrid`` request one retrieval leg was unavailable or late and ``sources``
were built from the other. ONLY a server whose operator set
``QUERY_PARTIAL_LEGS=true`` (default false; the Python implementation has no
such mode) emits them. Everywhere else a failed leg fails the request with the
store-unavailable 503.

.. rubric:: What a black-box suite can and cannot pin

A healthy server loses no leg, and the suite cannot break a store (the reasons
are in ``test_error_shape.py``'s docstring). So, in three layers:

* **Static, always:** the enum in ``contracts/schemas/degraded_entry.json``,
  in ``openapi.yaml`` and in this suite's ``DEGRADED_COMPONENTS`` agree; the
  new entries validate inside both response schemas; the enum stays closed.
* **Black-box, always:** on every retrieval mode, both endpoints, whatever the
  server answers obeys the rule — a 200 from a server in the default
  configuration carries no ``vector`` / ``text`` entry; a ``vector`` or
  ``bm25`` request never carries one under any configuration (its only leg
  failing is a 503); an entry that is legitimately present has a reason out of
  ``timeout | unreachable | error`` and appears once per component; a 503
  validates as an ``Error``. An implementation that degraded by default, or
  invented a reason, fails here the first time a store hiccups under it.
* **Deterministic, in-process:** ``python/tests/api/test_partial_legs_contract.py``
  breaks one leg and proves Python answers 503 (never a partial 200), and
  ``go/internal/tenantapi/retrieval`` proves the Go pipeline's entries for
  each failure kind. Those are the proofs; this file is the cross-implementation
  rule.

A server booted with the mode on is declared to the suite with
``RAGSTACK_CONFORMANCE_PARTIAL_LEGS=1`` (see ``conftest.partial_legs_enabled``);
nothing here needs a write route.
"""

from __future__ import annotations

from pathlib import Path

import httpx
import jsonschema
import pytest
import yaml

from conftest import (
    DEGRADED_COMPONENTS,
    PARTIAL_LEG_COMPONENTS,
    PARTIAL_LEG_REASONS,
    assert_degraded_valid,
    partial_legs_enabled,
)

pytestmark = pytest.mark.asyncio

_CONTRACTS = Path(__file__).resolve().parent.parent / "contracts"
ENDPOINTS = ["/v1/query", "/v1/retrieve"]
MODES = ["hybrid", "vector", "bm25"]


def _resolver(schemas: dict[str, dict]) -> jsonschema.RefResolver:
    store = {s.get("$id", name): s for name, s in schemas.items()}
    return jsonschema.RefResolver.from_schema({}, store=store)


# --------------------------------------------------------------------------- #
# Static: the contract itself
# --------------------------------------------------------------------------- #


async def test_the_component_enum_is_the_same_in_every_copy(schemas: dict[str, dict]) -> None:
    enum = schemas["degraded_entry"]["properties"]["component"]["enum"]
    assert set(enum) == DEGRADED_COMPONENTS and len(enum) == len(DEGRADED_COMPONENTS)
    assert PARTIAL_LEG_COMPONENTS <= set(enum)
    # Additive (P21): the values that shipped keep their position.
    assert enum[:6] == ["rerank", "generation", "rewrite", "graph", "context", "embedding"]

    doc = yaml.safe_load((_CONTRACTS / "openapi.yaml").read_text())
    component = doc["components"]["schemas"]["DegradedEntry"]
    assert component["properties"]["component"]["enum"] == enum
    assert component["required"] == schemas["degraded_entry"]["required"]
    assert component["additionalProperties"] is False


@pytest.mark.parametrize("component", sorted(PARTIAL_LEG_COMPONENTS))
@pytest.mark.parametrize("reason", sorted(PARTIAL_LEG_REASONS))
async def test_a_partial_leg_entry_is_valid_in_both_responses(
    schemas: dict[str, dict], component: str, reason: str
) -> None:
    entry = {"component": component, "reason": reason}
    resolver = _resolver(schemas)
    jsonschema.validate(
        {"sources": [], "degraded": [entry]}, schemas["retrieve_response"], resolver=resolver
    )
    jsonschema.validate(
        {"answer": "a", "sources": [], "rewritten_queries": ["q"], "degraded": [entry]},
        schemas["query_response"],
        resolver=resolver,
    )


async def test_the_component_enum_stays_closed(schemas: dict[str, dict]) -> None:
    """Two values were added, not a free-form string: a leg name the contract
    does not list (`bm25`, `embedding_leg`, …) is still invalid."""
    with pytest.raises(jsonschema.ValidationError):
        jsonschema.validate({"component": "bm25", "reason": "timeout"}, schemas["degraded_entry"])
    with pytest.raises(jsonschema.ValidationError):
        jsonschema.validate(
            {"component": "vector", "reason": "timeout", "collection": "c"},
            schemas["degraded_entry"],
        )


# --------------------------------------------------------------------------- #
# Black-box: whatever the server answers obeys the rule
# --------------------------------------------------------------------------- #


@pytest.mark.parametrize("endpoint", ENDPOINTS)
@pytest.mark.parametrize("mode", MODES)
async def test_partial_leg_entries_only_where_the_contract_allows(
    client: httpx.AsyncClient, schemas: dict[str, dict], endpoint: str, mode: str
) -> None:
    resp = await client.post(
        endpoint, json={"query": "conformance partial legs", "retrieval_mode": mode}
    )
    if resp.status_code == 503:
        # The documented answer to a failed leg when it is not (or cannot be)
        # answered around. Its shape is the contract's; nothing partial leaks.
        body = resp.json()
        jsonschema.validate(instance=body, schema=schemas["error"])
        assert "degraded" not in body and "sources" not in body
        return
    assert resp.status_code == 200, resp.text
    body = resp.json()
    # Shape, enum, and — for a server in the default configuration — no
    # `vector` / `text` entry at all (see conftest.assert_degraded_valid).
    assert_degraded_valid(body, schemas)

    components = [e["component"] for e in body.get("degraded", [])]
    partial = [c for c in components if c in PARTIAL_LEG_COMPONENTS]
    if mode != "hybrid":
        assert not partial, (
            f"retrieval_mode={mode} has one leg; when it fails the request is a 503, "
            f"never a degraded 200: {body['degraded']}"
        )
    assert len(partial) == len(set(partial)), f"one entry per component: {body.get('degraded')}"
    if not partial_legs_enabled():
        assert not partial


async def test_the_python_implementation_never_reports_a_partial_leg(served_by) -> None:
    """The mode is Go-only. A runner that declares it for a Python server is
    misconfigured, and would switch off the default-behaviour assertion above.
    The question is about whoever answers query and retrieve."""
    if served_by("POST", "/v1/retrieve") != "python":
        pytest.skip("only the Python implementation is defined to have no partial-legs mode")
    assert not partial_legs_enabled(), (
        "RAGSTACK_CONFORMANCE_PARTIAL_LEGS is set for RAGSTACK_IMPL=python: Python has "
        "no QUERY_PARTIAL_LEGS and must be tested in the default configuration"
    )
