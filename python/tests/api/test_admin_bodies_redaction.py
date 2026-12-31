"""Admin response bodies show endpoints in their public form and never a
configured credential.

Every admin GET without a path parameter is called with credential-bearing
endpoint URLs configured (userinfo and query keys), secret settings set, and
every dependency failing in a way whose own text quotes the URL and echoes the
secrets back. No body may carry any of those values.
"""
from __future__ import annotations

import httpx
import pytest

from ragstack.api import security
from ragstack.api.main import app
from ragstack.api.security import ROLE_ADMIN, ROLE_USER
from ragstack.config import settings
from ragstack.observability.dependencies import dependency_health
from ragstack.observability.fallbacks import rate_limited

pytestmark = pytest.mark.asyncio

ADMIN_KEY = "adm-fake-key-0001"

#: Every fake credential configured below; none may appear in an admin body.
SECRETS = (
    ADMIN_KEY,
    "fake-qdrant-pw",
    "FAKEQDRANTQUERY",
    "fake-es-pw",
    "fake-neo4j-pw",
    "fake-emb-pw",
    "FAKEEMBQUERY",
    "fake-xenc-pw",
    "FAKEXENCQUERY",
    "fake-llm-pw",
    "FAKELLMQUERY",
    "sk-fake-openai-0001",
    "sk-fake-reranker-0002",
    "fake-es-api-key-0003",
    "fake-qdrant-api-key-0004",
)


#: The admin-gated routers' GET paths outside ``/v1/admin/``.
_ADMIN_PATHS = ("/v1/config", "/v1/health/deep", "/v1/stats/models", "/v1/jobs")


def _admin_get_paths() -> list[str]:
    """Every admin-gated GET route that takes no path parameter."""
    return sorted(
        path
        for path, ops in app.openapi()["paths"].items()
        if "get" in ops and "{" not in path and (path.startswith("/v1/admin/") or path in _ADMIN_PATHS)
    )


def _echo_handler(request: httpx.Request) -> httpx.Response:
    """Every dependency fails: health paths with a transport error quoting the
    URL, readiness paths with a 503 echoing every secret and the URL."""
    if str(request.url).endswith("/health"):
        raise httpx.ConnectError(f"connect to {request.url} failed", request=request)
    return httpx.Response(
        503,
        json={"status": "fail", "error": " ".join(SECRETS), "detail": str(request.url)},
    )


class _LLM:
    base_url = "http://lsvc:fake-llm-pw@llm.test:9001/?key=FAKELLMQUERY"
    api_key = "sk-fake-openai-0001"


class _Generator:
    llm = _LLM()


class _Sidecar:
    base_url = "http://xsvc:fake-xenc-pw@xenc.test:50052/?k=FAKEXENCQUERY"

    async def score(self, query, candidates, top_k=None):  # pragma: no cover - not used
        raise RuntimeError("not used")


@pytest.fixture
def configured(monkeypatch):
    monkeypatch.setattr(security.settings, "api_keys", [ADMIN_KEY])
    monkeypatch.setattr(security.settings, "api_key_roles", {ADMIN_KEY: ROLE_ADMIN})
    monkeypatch.setattr(security.settings, "default_role", ROLE_USER)
    for name, value in {
        "qdrant_url": "http://qsvc:fake-qdrant-pw@qdrant.test:6333/?api_key=FAKEQDRANTQUERY",
        "elasticsearch_url": "http://esvc:fake-es-pw@es.test:9200",
        "neo4j_uri": "bolt://neo4j:fake-neo4j-pw@graph.test:7687",
        "embedding_endpoints": ["http://msvc:fake-emb-pw@embed.test:50053/?k=FAKEEMBQUERY"],
        "crossencoder_sidecar_url": "http://xsvc:fake-xenc-pw@xenc.test:50052/?k=FAKEXENCQUERY",
        "llm_endpoint": "http://lsvc:fake-llm-pw@llm.test:9001/?key=FAKELLMQUERY",
        "openai_api_key": "sk-fake-openai-0001",
        "reranker_api_key": "sk-fake-reranker-0002",
        "elasticsearch_api_key": "fake-es-api-key-0003",
        "qdrant_api_key": "fake-qdrant-api-key-0004",
        "rerank_enabled": True,
    }.items():
        monkeypatch.setattr(settings, name, value)
    monkeypatch.setattr(app.state, "generator", _Generator())
    monkeypatch.setattr(app.state, "reranker", _Sidecar())
    dependency_health.reset()
    rate_limited.reset()
    yield
    dependency_health.reset()


async def test_the_admin_get_set_is_not_empty():
    paths = _admin_get_paths()
    assert {"/v1/config", "/v1/health/deep", "/v1/stats/models"} <= set(paths)


@pytest.mark.parametrize("path", _admin_get_paths())
async def test_configured_secrets_never_appear_in_admin_bodies(client, configured, monkeypatch, path):
    async with httpx.AsyncClient(transport=httpx.MockTransport(_echo_handler)) as http:
        monkeypatch.setattr(app.state, "http_client", http)
        resp = await client.get(path, headers={"X-API-Key": ADMIN_KEY})
    assert resp.status_code < 500, resp.text
    for secret in SECRETS:
        assert secret not in resp.text, f"{path} carries {secret!r}"
    # No endpoint is shown with a query string or userinfo.
    for marker in ("?api_key=", "?key=", "?k=", "svc:", "neo4j:"):
        assert marker not in resp.text, f"{path} carries {marker!r}"


async def test_stats_models_reports_public_urls_and_closed_failures(client, configured, monkeypatch):
    async with httpx.AsyncClient(transport=httpx.MockTransport(_echo_handler)) as http:
        monkeypatch.setattr(app.state, "http_client", http)
        body = (await client.get("/v1/stats/models", headers={"X-API-Key": ADMIN_KEY})).json()
    by_role = {m["role"]: m for m in body["models"]}
    emb = by_role["embedding"]["endpoints"][0]
    assert emb["url"] == "http://embed.test:50053/"
    assert emb["reachable"] is False
    assert emb["detail"] == "ConnectError: All connection attempts failed"
    llm = by_role["llm"]["endpoints"][0]
    assert llm["url"] == "http://llm.test:9001/"
    assert llm["detail"] == "HTTP 503"
