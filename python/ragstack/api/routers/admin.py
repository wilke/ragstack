"""Admin surface for the dashboard (role: ``admin``).

Every route here is gated by ``require_role(ROLE_ADMIN)`` at include time
(``api/main.py``), so authorization is enforced server-side — a UI route-gate is
never the only check.

``GET /config`` exposes the *effective operational* configuration for the
sysadmin config viewer. It is built from an explicit **allowlist** of
non-sensitive fields (the :class:`ConfigResponse` model fields): secrets
(``*_api_key``, ``*_password``, ``postgres_dsn``, ``api_keys``, the
``api_key_tenants``/``api_key_roles`` maps) are never read, so they can never
leak even as new settings are added.
"""
from __future__ import annotations

from typing import Any
from urllib.parse import urlsplit, urlunsplit

from fastapi import APIRouter, Request
from pydantic import BaseModel

from ragstack.config import settings
from ragstack.embed_input import resolve_policy

router = APIRouter()

# Endpoint URLs are operational config, but a URL can carry inline credentials
# (e.g. ``bolt://neo4j:secret@host:7687``). Redact userinfo from these before
# returning so the allowlist can't leak a password via the connection string.
_URL_FIELDS = frozenset(
    {
        "qdrant_url", "elasticsearch_url", "neo4j_uri", "crossencoder_sidecar_url",
        "reranker_base_url",
    }
)


def _redact_url(value: str) -> str:
    """Strip any ``user:pass@`` userinfo from a URL, keeping scheme/host/port/path."""
    try:
        parts = urlsplit(value)
    except ValueError:
        return value
    if not (parts.username or parts.password):
        return value
    host = parts.hostname or ""
    netloc = host if parts.port is None else f"{host}:{parts.port}"
    return urlunsplit((parts.scheme, netloc, parts.path, parts.query, parts.fragment))


class ConfigResponse(BaseModel):
    """Allowlisted, non-sensitive operational config. Adding a field here opts it
    into the response; nothing else is ever serialized."""

    # backends
    vector_backend: str
    text_backend: str
    graph_backend: str
    job_store_backend: str
    require_durable_backends: bool
    # vector / text / graph endpoints (URLs only — credentials are separate fields
    # and deliberately excluded)
    qdrant_url: str
    qdrant_collection: str
    qdrant_collection_explicit: str
    elasticsearch_url: str
    elasticsearch_index: str
    neo4j_uri: str
    # embedding
    embedding_api: str
    embedding_model: str
    embedding_model_dim: int
    embedding_endpoints: list[str]
    embedding_max_concurrency: int
    # What every embedding request carries / is checked against
    # (ragstack/embed_input.py). Not secrets: credential-like keys are refused
    # in the extra body at config load.
    embedding_extra_body: dict[str, Any]
    embedding_input_normalize: list[str]
    embedding_max_input_chars: int
    embedding_input_overflow: str
    # chunking
    chunk_method: str
    chunk_size: int
    chunk_overlap: int
    chunk_max_tokens: int | None
    chunk_token_counter: str
    # retrieval / rerank / graph extraction
    top_k: int
    rerank_enabled: bool
    rerank_candidates: int
    reranker_model: str
    crossencoder_sidecar_url: str
    # The configured default reranker (provider vllm = model router primary,
    # sidecar fallback, circuit breaker). Never the key: only whether it is set.
    reranker_provider: str
    reranker_base_url: str
    reranker_fallback: str
    reranker_fallback_model: str
    reranker_timeout: float
    reranker_breaker_threshold: int
    reranker_breaker_cooldown: float
    reranker_strict_max_wait: float
    reranker_auth_configured: bool
    # The live breaker of the wired reranker (closed | open | half-open |
    # disabled), or null when the wired reranker has none (sidecar provider,
    # RERANKER_FALLBACK=none, a hot-swapped registry reranker, or disabled).
    reranker_breaker_state: str | None
    kg_extraction_enabled: bool
    # ingest / quotas
    ingest_concurrency: int
    ingest_shard_size: int
    tenant_max_concurrency: int
    max_document_bytes: int
    # per-collection chunk cap for user-created collections (#291)
    max_chunks_per_collection: int
    # POST /v1/ingest/upload bounds (#202)
    max_upload_files: int
    max_upload_bytes_per_request: int
    upload_content_types: list[str]
    # ingest enrichment: whether ingest reaches the public internet at all (#596)
    doi_enrichment_enabled: bool
    # authorization capability switches
    allow_user_collection_create: bool
    max_collections_per_owner: int
    # observability
    log_level: str


@router.get("/config", response_model=ConfigResponse)
async def get_config(request: Request) -> ConfigResponse:
    """Effective operational config (admin). Allowlisted — no secrets, and any
    inline credentials in endpoint URLs are redacted."""
    values: dict[str, Any] = {}
    for name in ConfigResponse.model_fields:
        if name in _DERIVED_FIELDS:
            continue
        val = getattr(settings, name)
        if name in _URL_FIELDS and isinstance(val, str):
            val = _redact_url(val)
        elif name == "embedding_endpoints" and isinstance(val, list):
            val = [_redact_url(u) if isinstance(u, str) else u for u in val]
        values[name] = val
    # What is really sent (an EMBEDDING_EXTRA_BODY ignored under the sidecar
    # API shows as {}), not the raw setting.
    values["embedding_extra_body"] = dict(resolve_policy(settings).extra_body)
    values["reranker_auth_configured"] = bool(settings.reranker_api_key)
    breaker = getattr(getattr(request.app.state, "reranker", None), "breaker", None)
    values["reranker_breaker_state"] = getattr(breaker, "state", None)
    return ConfigResponse(**values)


#: ConfigResponse fields that are not a Settings attribute: computed above.
_DERIVED_FIELDS = frozenset({"reranker_auth_configured", "reranker_breaker_state"})
