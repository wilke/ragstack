"""Conformance: the capacity refusal (``docs/design/go-api-phase1.md`` 5.3, step P21).

The contract: a server MAY bound a tenant's concurrent query / retrieve / chunks
requests (``TENANT_MAX_CONCURRENCY``) and the time one waits for a slot
(``TENANT_QUEUE_WAIT_SECONDS``). A request that waited that long is refused
with **503**, a ``detail``-only body whose text starts with ``tenant
concurrency limit reached``, and a ``Retry-After`` of at least 1 second. It is
documented on exactly three operations — ``POST /v1/query``,
``POST /v1/retrieve``, ``GET /v1/chunks`` — and an implementation that waits
without bound (Python) never answers it.

.. rubric:: What is pinned

* **Static:** the three operations, and no other, document the cause, and all
  three declare ``Retry-After`` on their 503.
* **Black-box:** a small concurrent burst on each of the three routes. The
  burst is far below any sane limit, so a healthy server serves all of it; the
  point is the rule applied to whatever comes back — every answer is a 200 or
  a contract-shaped 503, a capacity refusal has exactly the documented shape,
  and the Python implementation produces none (it queues). Saturating a limit
  on purpose needs a server booted with a tiny limit and a slow backend; that
  is the implementation's own test (Go: ``internal/tenantapi/quota`` and the
  ``httpapi`` slot middleware; Python:
  ``python/tests/api/test_partial_legs_contract.py``, which holds the only
  slot and shows the request waits).

Read-only: nothing here needs a write route.
"""

from __future__ import annotations

import asyncio
from pathlib import Path

import httpx
import jsonschema
import pytest
import yaml

pytestmark = pytest.mark.asyncio

_CONTRACTS = Path(__file__).resolve().parent.parent / "contracts"

#: How `detail` starts on a capacity refusal — the one stable marker the
#: contract gives (the body carries no `reason`).
CAPACITY_DETAIL_PREFIX = "tenant concurrency limit reached"

#: (method, path, request kwargs): the operations behind the tenant's slots.
ROUTES = [
    ("POST", "/v1/query", {"json": {"query": "conformance capacity"}}),
    ("POST", "/v1/retrieve", {"json": {"query": "conformance capacity"}}),
    ("GET", "/v1/chunks", {"params": {"ids": "__no_such_chunk_id__"}}),
]
CAPACITY_OPERATIONS = {("post", "/v1/query"), ("post", "/v1/retrieve"), ("get", "/v1/chunks")}
BURST = 6


def is_capacity_refusal(resp: httpx.Response) -> bool:
    if resp.status_code != 503:
        return False
    try:
        detail = resp.json().get("detail")
    except ValueError:
        return False
    return isinstance(detail, str) and detail.startswith(CAPACITY_DETAIL_PREFIX)


def assert_capacity_refusal_shape(resp: httpx.Response, schemas: dict[str, dict]) -> None:
    body = resp.json()
    jsonschema.validate(instance=body, schema=schemas["error"])
    assert set(body) == {"detail"}, f"a capacity refusal is detail-only: {body}"
    retry_after = resp.headers.get("Retry-After")
    assert retry_after is not None, "a capacity refusal always carries Retry-After"
    assert retry_after.isdigit() and int(retry_after) >= 1, retry_after


# --------------------------------------------------------------------------- #
# Static: where the contract documents it
# --------------------------------------------------------------------------- #


async def test_the_capacity_503_is_documented_on_exactly_three_operations() -> None:
    doc = yaml.safe_load((_CONTRACTS / "openapi.yaml").read_text())
    documented = set()
    for path, item in doc["paths"].items():
        for method, op in item.items():
            if not isinstance(op, dict) or "responses" not in op:
                continue
            r503 = op["responses"].get("503")
            if r503 and CAPACITY_DETAIL_PREFIX in " ".join(r503.get("description", "").split()):
                documented.add((method, path))
                assert "Retry-After" in r503.get("headers", {}), (method, path)
    assert documented == CAPACITY_OPERATIONS


# --------------------------------------------------------------------------- #
# Black-box
# --------------------------------------------------------------------------- #


@pytest.mark.parametrize("method,path,kwargs", ROUTES, ids=[r[1] for r in ROUTES])
async def test_a_concurrent_burst_is_served_or_refused_as_documented(
    client: httpx.AsyncClient,
    schemas: dict[str, dict],
    served_by,
    method: str,
    path: str,
    kwargs: dict,
) -> None:
    responses = await asyncio.gather(
        *(client.request(method, path, timeout=60.0, **kwargs) for _ in range(BURST))
    )
    refused = [r for r in responses if is_capacity_refusal(r)]
    for resp in refused:
        assert_capacity_refusal_shape(resp, schemas)
    for resp in responses:
        if resp in refused:
            continue
        if resp.status_code == 503:
            # Another documented 503 cause (a store hiccup, a restoring
            # collection): still an Error body.
            jsonschema.validate(instance=resp.json(), schema=schemas["error"])
            continue
        assert resp.status_code == 200, f"{method} {path}: {resp.status_code} {resp.text[:200]}"

    if served_by(method, path) == "python":
        assert not refused, (
            "the Python implementation queues without bound and must never answer "
            f"the capacity 503: {refused[0].text}"
        )
    # A burst this small must not be refused wholesale by any implementation:
    # the limit is admission control, not an outage.
    assert len(refused) < BURST, "every request of a 6-request burst was refused"
