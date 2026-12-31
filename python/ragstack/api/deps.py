"""API dependency wiring.

Builds the embedder, vector store, and ingestion pipeline at FastAPI
startup, hangs them off ``app.state``, and exposes ``Depends()``
providers for the routers. Qdrant is used when available; the in-memory
fallback keeps unit tests and demo runs functional without infra.
"""
from __future__ import annotations

import asyncio
import json
import logging
import math
import os
import threading
from contextlib import asynccontextmanager, suppress
from datetime import timedelta
from pathlib import Path
from typing import Any, TypedDict

import httpx
from fastapi import Depends, FastAPI, HTTPException, Request

from ragstack.api.collections import (
    RESERVED_COLLECTION_ID,
    CollectionEntry,
    CollectionRegistry,
    CollectionSpec,
)
from ragstack.api.lifecycle import LifecycleGate, reset_lifecycle_gate, set_lifecycle_gate
from ragstack.api.model_registry import ModelEntry, ModelRegistry, RegistryError
from ragstack.api.security import ROLE_ADMIN, Principal, resolve_principal
from ragstack.collection_store import (
    CollectionStore,
    JsonFileCollectionStore,
    make_collection_store,
    seed_from_json,
)
from ragstack.config import (
    LEGACY_CHUNK_METHOD,
    LEGACY_VECTOR_DATATYPE,
    QDRANT_VECTOR_DATATYPES,
    settings,
)
from ragstack.embed_input import (
    EmbedInputPolicy,
    canonical_extra_body,
    resolve_policy,
    role_identity,
    set_role_fields,
)
from ragstack.embed_pool import make_pooled_embedder
from ragstack.embedders import BatchingEmbedder, make_embedder
from ragstack.grading.store import make_grading_store
from ragstack.graph.extractor import LLMKGExtractor
from ragstack.ingestion.backends import IngestBackend, make_ingest_backend
from ragstack.ingestion.boilerplate import BoilerplateFilter, config_from_json
from ragstack.ingestion.chunker_config import (
    ModelWindowUnavailable,
    build_chunker,
    cached_token_counter,
    needs_embed_fn,
    parse_unsupported_methods,
    semantic_cap_from_params,
    structure_from_params,
)
from ragstack.ingestion.chunkers import CHUNK_METHODS, SIZE_UNITS
from ragstack.ingestion.doi_metadata import DoiEnricher, build_resolver
from ragstack.ingestion.embed_bridge import SyncEmbedBridge
from ragstack.ingestion.enrich import resolve_profile
from ragstack.ingestion.loaders import default_loader_registry
from ragstack.ingestion.pipeline import IngestionPipeline
from ragstack.ingestion.sharded import ShardedIngestor
from ragstack.ingestion.structure import (
    StructureBackendUnavailable,
    require_structure_backends,
    structure_metadata_enabled,
)
from ragstack.ingestion.symbol_glossary import SymbolGlossaryAttacher, attacher_from_mode
from ragstack.ingestion.tokenization import (
    TokenCounterUnavailable,
    make_token_counter,
)
from ragstack.jobstore import KIND_INGEST, make_job_store
from ragstack.llm import OpenAILLM, RagGenerator
from ragstack.prompts import PromptTemplate, load_templates
from ragstack.protocols import QueryRewriter
from ragstack.quota import TenantQuota
from ragstack.ratelimit import TokenBucketLimiter
from ragstack.retrieval.retriever import HybridRetriever
from ragstack.rewriting.rewriters import (
    HyDERewriter,
    MultiQueryRewriter,
    PassthroughRewriter,
)
from ragstack.scoring.scorers import (
    ChainReranker,
    CircuitBreaker,
    RRFScorer,
    SidecarReranker,
    VllmReranker,
)
from ragstack.store_routing import es_url_for, qdrant_url_for
from ragstack.stores import InMemoryGraphStore, InMemoryTextIndex, InMemoryVectorStore
from ragstack.stores.errors import VectorDimMismatch
from ragstack.workspace import WorkspaceClient

log = logging.getLogger(__name__)


def _qdrant_url_for(collection: str) -> str:
    """The Qdrant base URL serving ``collection`` — see
    :func:`ragstack.store_routing.qdrant_url_for`, which holds the logic.

    Kept as a name here because ``ops/store_inventory.py`` and this module's
    tests reach for it at this path. The logic was hoisted out of ``api.deps``
    so the ingest router can seed the same URL into a GoWe submission (#407)
    without importing the API's dependency graph.

    Reads this module's ``settings`` global on purpose — ``ops.store_inventory``
    swaps it to audit another deployment's config through the serving code."""
    return qdrant_url_for(collection, settings)


def _es_url_for(index: str) -> str:
    """The Elasticsearch base URL serving ``index`` — see
    :func:`ragstack.store_routing.es_url_for`, which holds the logic.

    The text leg's twin of :func:`_qdrant_url_for`, and a delegate for the same
    reasons: one implementation, and a name at this path that
    ``ops/store_inventory.py`` can call under swapped settings to answer for
    ANOTHER deployment. Keyed by the physical index name, not the collection id.
    """
    return es_url_for(index, settings)


def _derived_collection_name() -> str:
    """The collection the API serves: the explicit override if set, else derived
    from the build spec. Content-addressed over (model, dim, chunk) when
    collection_name_include_chunk is on, so a re-ingest with a different chunker
    routes to a new collection instead of overwriting the old one."""
    from ragstack.provenance import chunk_descriptor
    from ragstack.stores.qdrant import collection_name

    if settings.qdrant_collection_explicit:
        return settings.qdrant_collection_explicit
    # unrecorded_chunk_method(), NOT chunk_method: the settings-derived collection
    # records no method of its own, and its name must not move when the default
    # for NEW collections changes (2026-10-06: fixed -> fixed_token) — that would
    # repoint a live default at a new, empty store (ADR-0002).
    chunk = (
        chunk_descriptor(
            settings.unrecorded_chunk_method(), settings.chunk_size, settings.chunk_overlap
        )
        if settings.collection_name_include_chunk
        else None
    )
    # #1061: the tenant's role prefixes / query extra body are part of the
    # default collection's identity like the model is: setting one re-points
    # the derived name at a new store (embedded under them) instead of mixing
    # vector spaces in the old one. None set = the name is unchanged.
    return collection_name(
        settings.qdrant_collection,
        settings.embedding_model,
        settings.embedding_model_dim,
        chunk=chunk,
        embed=role_identity(resolve_policy(settings).role_fields()) or None,
    )


def write_ingest_manifest(
    *, source: str, chunk_count: int | None = None, enrichment: dict[str, Any] | None = None
) -> None:
    """Write a verified (source='ingest') provenance manifest for the served
    collection after an ingest, overwriting any earlier config-materialized one.
    No-op when manifests are disabled. Best-effort — never raises into the caller."""
    if not settings.collection_manifest_dir:
        return
    try:
        from ragstack.provenance import make_ingest_manifest, write_manifest

        eps = settings.embedding_endpoints or (
            [settings.embedding_sidecar_url] if settings.embedding_sidecar_url else []
        )
        manifest = make_ingest_manifest(
            collection=_derived_collection_name(),
            model=settings.embedding_model, dim=settings.embedding_model_dim,
            embedding_api=settings.embedding_api, embedding_endpoints=eps,
            chunk_method=settings.unrecorded_chunk_method(), chunk_size=settings.chunk_size,
            chunk_overlap=settings.chunk_overlap,
            corpus=source, chunk_count=chunk_count,
            enrichment=enrichment,
            embedding=resolve_policy(settings).role_fields(),
        )
        write_manifest(settings.collection_manifest_dir, manifest)
    except Exception:  # noqa: BLE001 — provenance must never fail an ingest
        log.warning("provenance: ingest manifest write failed", exc_info=True)


def _build_vector_store():
    """Return the configured VectorStore.

    In dev/tests an unavailable Qdrant degrades to InMemory so the API still
    boots. When ``require_durable_backends`` is set (production), an in-memory
    store is refused: a 500k ingest must not silently land in RAM and vanish on
    restart, so a missing/unusable durable backend is a fatal startup error.
    """
    if settings.vector_backend == "qdrant":
        try:
            from ragstack.stores.qdrant import QdrantVectorStore
        except ImportError as e:
            if settings.require_durable_backends:
                raise RuntimeError(
                    "vector_backend='qdrant' but qdrant-client is not installed "
                    "and require_durable_backends is set. Install ragstack[vector]."
                ) from e
            log.warning(
                "qdrant-client not installed — falling back to InMemoryVectorStore. "
                "Install ragstack[vector] to use Qdrant."
            )
            return InMemoryVectorStore()
        # An explicit override serves that literal collection verbatim; otherwise
        # derive the name (content-addressed over the build spec when
        # collection_name_include_chunk is on — see _derived_collection_name).
        collection = _derived_collection_name()
        # Route this collection to its Qdrant instance (a second process for a
        # VMA-heavy collection like semantic), defaulting to qdrant_url.
        url = _qdrant_url_for(collection)
        if url != settings.qdrant_url:
            log.info("qdrant: collection %r routed to instance %s", collection, url)
        return QdrantVectorStore(
            url=url,
            collection=collection,
            vector_size=settings.embedding_model_dim,
            api_key=settings.qdrant_api_key or None,
            timeout=settings.qdrant_timeout,
            upsert_batch_size=settings.qdrant_upsert_batch_size,
            upsert_concurrency=settings.qdrant_upsert_concurrency,
            upsert_max_bytes=settings.qdrant_upsert_max_bytes,
            postmortem_probe=settings.qdrant_postmortem_probe,
            vector_datatype=settings.qdrant_vector_datatype,
            # The settings-derived default collection has no registry row, so
            # its type is never recorded: the setting is a fallback here, and a
            # pre-existing collection of another type is an INFO, not a warning.
            vector_datatype_explicit=False,
            search_hnsw_ef=settings.qdrant_search_hnsw_ef,
            search_quantization_rescore=settings.qdrant_search_quantization_rescore,
            search_quantization_oversampling=settings.qdrant_search_quantization_oversampling,
        )

    if settings.require_durable_backends:
        raise RuntimeError(
            f"vector_backend={settings.vector_backend!r} is not durable but "
            "require_durable_backends is set; use 'qdrant'. The in-memory vector "
            "store is for tests only — set REQUIRE_DURABLE_BACKENDS=false to opt "
            "out explicitly."
        )
    return InMemoryVectorStore()


class _CommonEmbedderKwargs(TypedDict):
    api: str
    http: httpx.AsyncClient
    model: str | None
    api_key: str | None
    extra_body: dict[str, Any]


def _make_embedder(
    http: httpx.AsyncClient,
    *,
    api: str,
    model: str,
    urls: list[str],
    policy: EmbedInputPolicy | None = None,
):
    """Build a BatchingEmbedder over ``urls`` for the given api/model — the shared
    core of both the default embedder and each registry collection's embedder.

    ``policy`` is the backend's input policy (extra body, normalisation, length
    guard — :mod:`ragstack.embed_input`); ``None`` = the tenant settings. The
    extra body goes to every endpoint client (single or pooled); the policy
    itself rides on the returned embedder (``input_policy``), which is where the
    routes and the ingest pipeline read the guard from."""
    if policy is None:
        policy = resolve_policy(settings)
    common: _CommonEmbedderKwargs = {
        "api": api,
        "http": http,
        "model": model or None,
        "api_key": settings.openai_api_key or None,
        "extra_body": dict(policy.extra_body),
    }
    if len(urls) > 1:
        base = make_pooled_embedder(
            base_urls=urls,
            max_concurrency=settings.embedding_max_concurrency,
            health_path=settings.embedding_health_path,
            **common,
        )
        log.info("embedding fan-out across %d endpoints", len(urls))
    else:
        base = make_embedder(base_url=urls[0], **common)
    return BatchingEmbedder(
        base,
        max_batch_items=settings.embedding_max_batch_items,
        max_batch_tokens=settings.embedding_max_batch_tokens,
        chars_per_token=settings.embedding_chars_per_token,
        input_policy=policy,
    )


def embedding_urls() -> list[str]:
    """The configured embedding endpoint URLs — fan-out ``embedding_endpoints``
    override the single ``embedding_sidecar_url``. Single source of truth for both
    the embedder build and the /v1/stats/models status probe, so they can't drift."""
    return settings.embedding_endpoints or [settings.embedding_sidecar_url]


async def probe_tenant_count(store: Any, tenants: list[str]) -> int | None:
    """Tenant-FILTERED chunk count for a store, degrading to ``None`` (never
    raising). Shared by /v1/collections and /v1/stats/stores so a store that is
    missing the method or errors degrades identically in both."""
    if store is None or not hasattr(store, "count_tenants"):
        return None
    try:
        return int(await store.count_tenants(tenants))
    except Exception:
        log.warning("count_tenants probe failed", exc_info=True)
        return None


def _build_embedder(http: httpx.AsyncClient):
    """The default embedder from top-level settings (single-collection path)."""
    return _make_embedder(http, api=settings.embedding_api,
                          model=settings.embedding_model, urls=embedding_urls(),
                          policy=resolve_policy(settings))


def _default_emb_signature() -> tuple:
    """The settings-derived backend's identity — same shape as
    ``CollectionSpec.emb_signature`` (which a spec's is compared against), so it
    carries the tenant's input policy (extra body as canonical JSON, ops, guard)."""
    eps = tuple(sorted(settings.embedding_endpoints)) or (settings.embedding_sidecar_url,)
    return (settings.embedding_api, settings.embedding_model, eps,
            str(settings.embedding_model_dim), resolve_policy(settings).signature())


def _materialize_config_manifest(
    collection: str, *, model: str, dim: int, api: str, endpoints: list[str],
    chunk_method: str, chunk_size: int | None, chunk_overlap: int | None,
    chunk_params: dict[str, Any] | None = None,
    embedding: dict[str, Any] | None = None,
) -> None:
    """Write a source='config' manifest for a registry collection that has none,
    so pre-existing corpora (ingested before manifests, or out-of-band) still
    report provenance. Never clobbers a source='ingest' (verified) manifest."""
    if not settings.collection_manifest_dir:
        return
    from ragstack.provenance import (
        CollectionManifest,
        chunk_descriptor,
        ragstack_version,
        read_manifest,
        spec_hash,
        write_manifest,
    )

    if read_manifest(settings.collection_manifest_dir, collection) is not None:
        return
    # params belong in the descriptor: they are part of the chunk strategy's
    # identity, so omitting them would hash a config manifest differently from the
    # ingest manifest of the very same build (a spurious "drift").
    params = dict(chunk_params or {})
    desc = chunk_descriptor(chunk_method, chunk_size, chunk_overlap, params or None)
    write_manifest(settings.collection_manifest_dir, CollectionManifest(
        collection=collection, model=model, dim=dim, embedding_api=api,
        embedding_endpoints=endpoints, chunk_method=chunk_method, chunk_size=chunk_size,
        chunk_overlap=chunk_overlap, chunk_params=params,
        spec_hash=spec_hash(model or "", dim, desc, role_identity(embedding)),
        ragstack_version=ragstack_version(),
        source="config",
        embedding=set_role_fields(embedding),
    ))


def _embedder_for_spec(http: httpx.AsyncClient, spec: CollectionSpec) -> Any:
    """The embedder a spec needs (fan-out endpoints or the single sidecar URL)."""
    urls = spec.embedding_endpoints or [spec.embedding_sidecar_url or settings.embedding_sidecar_url]
    return _make_embedder(http, api=spec.embedding_api, model=spec.embedding_model, urls=urls,
                          policy=resolve_policy(settings, spec))


def _hybrid_retriever(
    vs: Any, ti: Any, emb: Any, *, graph_store: Any, collection: str
) -> Any:
    """A HybridRetriever over one collection's stores — shared by the startup
    builder and the runtime create path so their retriever wiring can't drift.

    ``collection`` is the physical collection name this retriever serves. The
    vector store and text index are already bound to it; the graph store is the
    single process-wide instance shared by every collection, so the name has to
    be handed to the retriever for the graph leg to be scoped at all (#209)."""
    return HybridRetriever(
        vs, ti, emb,
        graph_store=graph_store,
        rrf_scorer=RRFScorer(k=settings.rrf_k),
        candidate_multiplier=settings.retrieval_candidate_multiplier,
        graph_context_score=settings.graph_context_score,
        graph_context_depth=settings.graph_context_depth,
        graph_query_entity_max=settings.graph_query_entity_max,
        graph_query_ngram_max=settings.graph_query_ngram_max,
        collection=collection,
        max_per_doc=settings.retrieval_max_per_doc,
        demote_boilerplate=settings.retrieval_demote_boilerplate,
        boilerplate_config=config_from_json(settings.boilerplate_config_json),
    )


def _vector_store_for(
    collection: str,
    *,
    dim: int,
    memory_vector_stores: dict[str, InMemoryVectorStore] | None = None,
    vector_datatype: str | None = None,
) -> Any:
    """The vector store bound to one physical ``collection`` — the per-collection
    twin of :func:`_build_vector_store`, and the ONLY place a non-default
    collection's vector store is constructed.

    Honours ``vector_backend`` exactly as the default collection does (#392).
    Before this existed, every spec entry got a real ``QdrantVectorStore``
    regardless of the backend switch, so a ``VECTOR_BACKEND=memory`` test
    server given a ``COLLECTIONS_JSON`` — or asked to create a collection over
    HTTP — opened a client at ``qdrant_url``, which on the dev host is the
    production instance; and with that URL dead-pinned, every ingest into a
    user-created collection ended ``failed`` while the default collection's
    completed, so the keyed conformance suite was only ever exercising the
    metadata path of the collections it "ingested" into.

    ``qdrant`` → a ``QdrantVectorStore`` at the collection's routed URL, built
    exactly as before (no fallback to memory: a misconfigured production must
    still fail loudly, at ``ensure_collection`` or the first write).
    ``vector_datatype`` is the registry entry's recorded storage type (#1059);
    ``None`` (a row that records none, i.e. from before the field) falls back
    to :data:`LEGACY_VECTOR_DATATYPE` (``float32``), never to
    ``QDRANT_VECTOR_DATATYPE``. It decides the type only when this store
    CREATES the collection, and is what the mismatch warning compares against.

    ``memory`` → one ``InMemoryVectorStore`` PER PHYSICAL COLLECTION, looked up
    in ``memory_vector_stores`` (``app.state.memory_vector_stores``, created at
    startup and living for the process) so that a collection unregistered and
    re-registered under the same physical name keeps its chunks, just as a
    Qdrant collection would, and ``purge`` (``drop_collection``) empties that
    one store and no other. Two collections never share an instance. Without a
    bank (a caller that has no ``app.state``) the store is simply fresh — still
    isolated, just not remembered.
    """
    if settings.vector_backend == "qdrant":
        from ragstack.stores.qdrant import QdrantVectorStore

        url = _qdrant_url_for(collection)
        if url != settings.qdrant_url:
            log.info("qdrant: collection %r routed to instance %s", collection, url)
        return QdrantVectorStore(
            url=url,
            collection=collection,
            vector_size=dim,
            api_key=settings.qdrant_api_key or None,
            timeout=settings.qdrant_timeout,
            postmortem_probe=settings.qdrant_postmortem_probe,
            # A safety limit, not a tuning knob, so it is passed here even
            # though batch size/concurrency still are not (#445): registry and
            # user-created collections must honour a lowered server limit (#177).
            upsert_max_bytes=settings.qdrant_upsert_max_bytes,
            # #1059: the type a collection created here (POST /v1/collections,
            # a registry entry at startup) gets: the entry's recorded type, else
            # float32 — a row that records none predates the field, and every
            # such collection was created float32, so a re-create (after an
            # eviction or a loss) must not silently become the float16 tenant
            # default. An existing collection is unchanged.
            vector_datatype=vector_datatype or LEGACY_VECTOR_DATATYPE,
            # Explicit only when the row recorded it; a NULL row's fallback that
            # differs from the stored type is logged at INFO, and the startup
            # loop then records the stored type on the row (backfill).
            vector_datatype_explicit=vector_datatype is not None,
            # Query-time search depth: every collection's searches honour it.
            search_hnsw_ef=settings.qdrant_search_hnsw_ef,
            search_quantization_rescore=settings.qdrant_search_quantization_rescore,
            search_quantization_oversampling=settings.qdrant_search_quantization_oversampling,
        )

    if settings.require_durable_backends:
        raise RuntimeError(
            f"vector_backend={settings.vector_backend!r} is not durable but "
            "require_durable_backends is set; use 'qdrant'. The in-memory vector "
            "store is for tests only — set REQUIRE_DURABLE_BACKENDS=false to opt "
            "out explicitly."
        )
    if memory_vector_stores is None:
        log.info(
            "collection %r: in-memory vector store (vector_backend=%s), not "
            "retained across rebuilds — no store bank was supplied",
            collection, settings.vector_backend,
        )
        return InMemoryVectorStore()
    store = memory_vector_stores.get(collection)
    if store is None:
        store = memory_vector_stores[collection] = InMemoryVectorStore()
        log.info(
            "collection %r: in-memory vector store (vector_backend=%s); lost on restart",
            collection, settings.vector_backend,
        )
    return store


#: Registry ids whose missing ``vector_datatype`` this process has already
#: tried to backfill (#1059): at most one registry write per row per process,
#: whether it succeeded or not.
_vector_datatype_backfill_tried: set[str] = set()


async def backfill_vector_datatype(store: Any, entry: CollectionEntry) -> str | None:
    """Record on ``entry``'s registry row the type its Qdrant collection
    actually stores, when the row records none (#1059). Returns the recorded
    type, else ``None``.

    Such a row is from before the field existed. ``build_collection_entry``
    has just ensured its store with the legacy fallback (float32, created only
    if the collection was missing), so ``stored_vector_datatype`` is what
    Qdrant holds either way; once recorded, a later re-create (restore after
    eviction, a GoWe loader) uses exactly that type, and the listing shows it.

    Best-effort: a failed or refused write is logged at WARNING and never
    raised — it must not stop startup. Only the API writes here; loaders never
    write the registry. A type ragstack does not create (uint8) is left
    unrecorded."""
    if entry.vector_datatype is not None or entry.id in _vector_datatype_backfill_tried:
        return None
    stored = getattr(entry.vector_store, "stored_vector_datatype", None)
    if stored not in QDRANT_VECTOR_DATATYPES:
        return None
    setter = getattr(store, "set_vector_datatype", None)
    if setter is None:
        return None
    _vector_datatype_backfill_tried.add(entry.id)
    try:
        ok = await setter(entry.id, stored)
    except Exception as e:  # noqa: BLE001 — best-effort; the next start retries
        log.warning(
            "collection %r: recording its stored vector type %s in the registry "
            "failed (%s); the row still records none — a re-create would use "
            "%s. Retried at the next API start.",
            entry.id, stored, e, LEGACY_VECTOR_DATATYPE,
        )
        return None
    if not ok:
        # Inline/unset JSON registry (nothing to persist) or a row that went
        # away meanwhile: nothing to record, nothing wrong.
        return None
    entry.vector_datatype = stored
    return stored


async def build_collection_entry(
    http: httpx.AsyncClient,
    *,
    graph_store: Any,
    spec: CollectionSpec,
    embedder: Any = None,
    memory_vector_stores: dict[str, InMemoryVectorStore] | None = None,
) -> CollectionEntry:
    """Build one ready-to-serve, non-default ``CollectionEntry`` from a spec:
    its embedder (unless a shared one is passed), vector store and text index
    (both per the configured backends — see :func:`_vector_store_for` and
    :func:`_build_text_index_for` — and both best-effort ensured), and hybrid
    retriever. Used by the startup loop (with a shared embedder from the cache)
    and by ``POST /v1/collections`` (fresh).

    ``memory_vector_stores`` is the process-lifetime bank of in-memory vector
    stores keyed by physical collection name (``app.state.memory_vector_stores``);
    it is consulted only under ``vector_backend=memory``."""
    emb = embedder if embedder is not None else _embedder_for_spec(http, spec)
    vs = _vector_store_for(
        spec.collection,
        # #1061: the stored vector size (embedding_output_dim when set).
        dim=spec.vector_dim(),
        memory_vector_stores=memory_vector_stores,
        vector_datatype=spec.vector_datatype,
    )
    ti = _build_text_index_for(spec.es_index())
    # Best-effort readiness — a collection that isn't reachable yet shouldn't abort
    # startup or the create call (the default collection already gated real outages).
    for store, op in ((vs, "ensure_collection"), (ti, "ensure_index")):
        fn = getattr(store, op, None)
        if fn is not None:
            try:
                await fn()
            except Exception as e:  # noqa: BLE001 — non-fatal for a registry entry
                log.warning("collection %r: %s failed: %s", spec.id, op, e)
    return CollectionEntry(
        id=spec.id,
        label=spec.label or spec.id,
        collection=spec.collection,
        model=spec.embedding_model,
        dim=spec.embedding_model_dim,
        chunk_method=spec.chunk_method,
        chunk_size=spec.chunk_size,
        chunk_overlap=spec.chunk_overlap,
        chunk_params=spec.chunk_params,
        is_shared_surface=False,
        retriever=_hybrid_retriever(
            vs, ti, emb, graph_store=graph_store, collection=spec.collection
        ),
        vector_store=vs,
        text_index=ti,
        text_index_name=spec.es_index(),
        embedder=emb,
        embedding_api=spec.embedding_api,
        embedding_endpoints=list(
            spec.embedding_endpoints
            or ([spec.embedding_sidecar_url] if spec.embedding_sidecar_url else [])
        ),
        owner=spec.owner,
        input_policy=resolve_policy(settings, spec),
        vector_datatype=spec.vector_datatype,
    )


def _semantic_param(params: dict[str, Any], key: str, default: Any, cast: Any) -> Any:
    """Read one semantic tunable out of a collection's ``chunk_params``.

    ``chunk_params`` is free-form in the contract, so a value can be anything JSON
    can hold. A bad one is raised as ``ValueError`` — which the ingest router turns
    into a 400 carrying this message — rather than a ``TypeError`` surfacing as a
    500 mid-ingest.
    """
    if key not in params or params[key] is None:
        return default
    try:
        return cast(params[key])
    except (TypeError, ValueError):
        raise ValueError(f"chunk param {key!r} must be a number; got {params[key]!r}") from None


#: ``chunk_params`` keys -> the :func:`build_chunker` kwarg each one sets, for the
#: SEMANTIC methods only, with the setting that is its default and its cast. These
#: are exactly the tunables ``POST /v1/collections`` range-checks
#: (``routers/collections.py`` ``SEMANTIC_PARAM_BOUNDS``); the contract spells the
#: percentile ``breakpoint_percentile_threshold`` where the factory says
#: ``breakpoint_percentile``. Read only for the semantic methods, as
#: ``scripts/ingest_shard.py`` does: ``create_collection`` persists ``params`` for
#: any method, so a ``fixed`` collection may legitimately carry a value here that
#: means nothing to it.
_SEMANTIC_PARAM_KWARGS: tuple[tuple[str, str, str, Any], ...] = (
    ("buffer_size", "buffer_size", "chunk_buffer_size", int),
    ("breakpoint_percentile_threshold", "breakpoint_percentile",
     "chunk_breakpoint_percentile", float),
    ("min_chunk_length", "min_chunk_length", "chunk_min_length", int),
)

#: The methods whose ``chunk_size`` can be counted in either unit (#318, #802):
#: ``size_unit`` in ``chunk_params`` says which. It is collection identity — it
#: rides in ``chunk_params``, so it is already folded into ``chunk_descriptor()``
#: and ``spec_hash`` — and the GoWe shard tool reads it from the same place.
SIZE_UNIT_METHODS: tuple[str, ...] = ("sentence", "words")
# SIZE_UNITS (and the default, ``chars``) come from ragstack.ingestion.chunkers (#802).


def size_unit_from_params(method: str, params: dict[str, Any] | None) -> str | None:
    """The ``size_unit`` a collection's ``chunk_params`` records, validated.

    ``None`` when the key is absent or null (the factory default, ``chars``, then
    applies). Raises ``ValueError`` — the create router's 400 and the ingest
    router's 400 — for a value outside :data:`SIZE_UNITS`, and for ANY
    ``size_unit`` on a method that has no such choice: a ``fixed`` collection
    recording ``size_unit='tokens'`` would otherwise be chunked by characters
    while its identity says tokens. Same rule as #802's shard tool, which reads
    ``spec.chunk_params["size_unit"]`` for sentence/words, default ``chars``.
    """
    value = (params or {}).get("size_unit")
    if value is None:
        return None
    if not isinstance(value, str) or value not in SIZE_UNITS:
        raise ValueError(
            f"chunk param 'size_unit' must be one of {', '.join(SIZE_UNITS)}; got {value!r}"
        )
    if method not in SIZE_UNIT_METHODS:
        # Even "chars": the key is meaningless here, and persisting it would
        # change the collection's spec_hash for nothing.
        raise ValueError(
            f"chunk param 'size_unit' applies only to {', '.join(SIZE_UNIT_METHODS)}, "
            f"not chunk_method={method!r}"
        )
    return value


def _chunk_param_kwargs(
    method: str, params: dict[str, Any], collection_id: str, *, recorded_size: int | None = None
) -> dict[str, Any]:
    """The :func:`build_chunker` kwargs a collection's ``chunk_params`` set.

    ``chunk_params`` is free-form in the contract, so keys this server does not
    use are ignored — but logged once at DEBUG so a misspelt tunable is findable.
    """
    out: dict[str, Any] = {}
    used: set[str] = set()
    if needs_embed_fn(method):
        for key, kwarg, setting, cast in _SEMANTIC_PARAM_KWARGS:
            out[kwarg] = _semantic_param(params, key, getattr(settings, setting), cast)
            used.add(key)
    size_unit = size_unit_from_params(method, params)
    if size_unit is not None:
        used.add("size_unit")
        out["size_unit"] = size_unit  # validated above: sentence/words only
    # The semantic size cap (size_cap / cap_split): read through the SAME
    # function scripts/ingest_shard.py uses, so a recorded spec is capped one way
    # on both paths. {} for a collection that records no cap -> unchanged chunking.
    cap = semantic_cap_from_params(method, params, recorded_size=recorded_size)
    if cap:
        # The cap keys, plus size_tolerance/min_piece when the entry opts in (#831).
        used.update(("size_cap", "cap_split", "breakpoint_cap"))
        used.update(cap)
        out.update(cap)
    # The document-structure markers (#828 §7), validated here by the one
    # reader — an unknown value, or one this build cannot apply, is the
    # ingest's 400 — and handed to the pipeline by build_ingestor_for.
    # structure_cuts is also a chunker kwarg (#828 PR 7); only when set, so an
    # unmarked collection's kwargs are unchanged.
    markers = structure_from_params(method, params)
    used.update(markers.applied())
    if markers.structure_cuts is not None:
        out["structure_cuts"] = markers.structure_cuts
    ignored = sorted(set(params) - used)
    if ignored:
        log.debug(
            "collection %r (chunk_method=%s): chunk_params %s not used by this chunker",
            collection_id, method, ignored,
        )
    return out


def _chunker_for(entry: CollectionEntry, *, embed_fn: Any = None) -> Any:
    """Build a chunker from a *target collection's* own chunk config, falling back
    to the server defaults for any unset field — through the SAME factory the bulk
    tools use (:func:`~ragstack.ingestion.chunker_config.build_chunker`), so one
    collection spec is chunked one way whichever path ingests it (#647).

    Every method is token-budgeted: the counter is the collection embedding
    model's HF tokenizer (``fixed_token`` always; otherwise when
    ``CHUNK_TOKEN_COUNTER=hf``, the default), and ``max_tokens`` is
    ``CHUNK_MAX_TOKENS`` when set, else the window the collection's OWN embedding
    endpoint reports. When neither yields a window this REFUSES
    (:class:`ModelWindowUnavailable` -> the ingest router's 503) instead of
    assuming one: a guessed window silently sizes the whole collection. The
    trade-off is that a transient endpoint hiccup fails the ingest request.

    The semantic methods embed sentence buffers synchronously, so they need an
    ``embed_fn``; ``build_ingestor_for`` supplies one bound to *this collection's*
    embedding backend (see :func:`_embed_bridge_for`). Called without one for a
    semantic collection this raises, which the ingest router surfaces as a 400 —
    never a silent fall back to a different chunking.

    A collection's ``chunk_params`` (the free-form ``params`` object on
    ``POST /v1/collections``) are honoured here, so a library created with e.g.
    ``buffer_size=5`` is ingested with 5 rather than the server default.
    """
    # A spec with no recorded method keeps the one it was built under — never the
    # current default for new collections (see Settings.unrecorded_chunk_method).
    method = entry.chunk_method or settings.unrecorded_chunk_method()
    size = entry.chunk_size if entry.chunk_size is not None else settings.chunk_size
    overlap = entry.chunk_overlap if entry.chunk_overlap is not None else settings.chunk_overlap
    params = dict(entry.chunk_params or {})
    if needs_embed_fn(method) and embed_fn is None:
        raise ValueError(
            f"chunk_method={method!r} needs an embedding backend for this collection, "
            "but none could be built"
        )
    # The collection's own endpoints, exactly as _embed_bridge_for picks them: the
    # window must be the one of the model that stores THIS collection's vectors.
    urls = list(entry.embedding_endpoints) or embedding_urls()
    try:
        chunker, _counter, _max_tokens = build_chunker(
            method,
            chunk_size=size,
            chunk_overlap=overlap,
            model=entry.model or settings.embedding_model or None,
            token_backend=settings.chunk_token_counter,
            max_tokens=settings.chunk_max_tokens,
            base_url=urls[0] if urls else None,
            api_key=settings.openai_api_key or None,
            embed_fn=embed_fn,
            on_warn=log.warning,
            require_window=True,
            **_chunk_param_kwargs(method, params, entry.id, recorded_size=entry.chunk_size),
        )
    except ModelWindowUnavailable as e:
        raise ModelWindowUnavailable(
            f"collection {entry.id!r}: {e}", transient=e.transient
        ) from None
    except ValueError as e:  # neither *Unavailable is one: both stay the router's 503
        raise ValueError(f"collection {entry.id!r}: {e}") from None
    return chunker


#: Models whose HF tokenizer has loaded in this process (value always ``None``).
#: Only SUCCESSES are cached. Once a tokenizer loads, it stays loadable for the
#: life of the process, so caching keeps the method a create resolves stable
#: (same request -> same physical store). A failure is NOT cached: it may be
#: transient (a Hub or NFS hiccup), and caching it would pin every later
#: default-spec create on that model to the `fixed` fallback until restart.
_HF_TOKENIZER_PROBES: dict[str, None] = {}


def _hf_tokenizer_error(model: str) -> TokenCounterUnavailable | None:
    """``None`` if ``model``'s HF tokenizer loads (probed until the first success,
    then cached), else the :class:`TokenCounterUnavailable` it raised."""
    if model in _HF_TOKENIZER_PROBES:
        return None
    try:
        make_token_counter("hf", model=model, api_key=settings.openai_api_key or None)
    except TokenCounterUnavailable as exc:
        return exc  # deliberately not cached, see _HF_TOKENIZER_PROBES
    _HF_TOKENIZER_PROBES[model] = None
    return None


def default_chunk_method_for(model: str) -> str:
    """The chunk method a NEW collection embedding with ``model`` gets when the
    create request names no chunk strategy.

    Normally ``settings.chunk_method`` — ``fixed_token`` by default (owner
    decision 2026-10-06). ``fixed_token`` sizes its window with the model's HF
    tokenizer, which not every model has (the code-default
    ``text-embedding-3-small`` is an OpenAI model with none) and not every
    deployment can load (no ``[chunking]`` extra). Minting a ``fixed_token``
    collection there would build one no ingest can populate, so this decides up
    front, deliberately:

    * the operator CHOSE the method (``CHUNK_METHOD`` set, see
      ``Settings.chunk_method_configured``) → raise
      :class:`TokenCounterUnavailable`; the create router answers 503 with the
      remediation. Their explicit choice is not overridden.
    * the method is only the code default → fall back to
      :data:`~ragstack.config.LEGACY_CHUNK_METHOD` (``fixed``), with a WARNING.
      The fallback is RECORDED in the new spec, so the collection's identity is
      honest about how it is chunked. Without this, a deployment that configures
      no chunking — and whose non-admin callers cannot pass ``chunk`` at all —
      could not create a usable collection.
    """
    method = settings.chunk_method
    if method != "fixed_token":
        return method
    error = _hf_tokenizer_error(model) if model else TokenCounterUnavailable(
        "hf", model, ValueError("no embedding model")
    )
    if error is None:
        return method
    if settings.chunk_method_configured():
        raise error
    log.warning(
        "default chunk method 'fixed_token' needs the HF tokenizer for %r, which "
        "cannot load (%s); this new collection gets %r instead. Set CHUNK_METHOD "
        "explicitly to choose (fixed_token then refuses instead of falling back).",
        model, error, LEGACY_CHUNK_METHOD,
    )
    return LEGACY_CHUNK_METHOD


def _embed_bridge_for(app_state: Any, entry: CollectionEntry) -> SyncEmbedBridge:
    """The sync embed bridge a *semantic* per-collection ingest needs, cached per
    collection id on ``app_state``.

    Each bridge owns a background event loop + httpx client, so one is built per
    collection and reused — a fresh bridge per ``/v1/ingest`` call would leak a
    thread per request. Its factory rebuilds THIS collection's embedding backend on
    the bridge's own loop: an httpx client binds to the loop it is first used on,
    so the entry's main-loop embedder cannot be reused, and using the server
    default instead would detect boundaries with a different model than the one
    storing the vectors. ``lifespan`` closes every cached bridge at shutdown.
    """
    bridges = getattr(app_state, "collection_embed_bridges", None)
    if bridges is None:
        bridges = {}
        # app_state is duck-typed in tests; a namespace that refuses attributes
        # just means the bridge isn't cached, not that the ingest fails.
        try:
            app_state.collection_embed_bridges = bridges
        except (AttributeError, TypeError):  # pragma: no cover - defensive
            pass
    bridge = bridges.get(entry.id)
    if bridge is None:
        api = entry.embedding_api or settings.embedding_api
        model = entry.model or settings.embedding_model
        # Only fall back to the server-wide endpoints when the entry records none
        # (a spec with neither `embedding_endpoints` nor `embedding_sidecar_url`);
        # the collection's own endpoints always win.
        urls = list(entry.embedding_endpoints) or embedding_urls()
        # The collection's own input policy (extra body / normalisation): the
        # boundary-detection embedder must send what the storing one sends.
        policy = entry.input_policy or resolve_policy(settings)
        bridge = SyncEmbedBridge(
            lambda http: _make_embedder(http, api=api, model=model, urls=urls, policy=policy)
        )
        bridges[entry.id] = bridge
    return bridge


def _embed_fn_for(app_state: Any, entry: CollectionEntry) -> Any:
    """The sync ``embed_fn`` a collection's chunker needs, or ``None``. Only the
    semantic methods embed during chunking, so nothing else pays for a bridge."""
    method = entry.chunk_method or settings.unrecorded_chunk_method()
    if not needs_embed_fn(method):
        return None
    return _embed_bridge_for(app_state, entry)


def warn_ignored_sidecar_extra_body() -> None:
    """EMBEDDING_API=sidecar with EMBEDDING_EXTRA_BODY set: the sidecar's
    ``/embed`` cannot carry extra fields, so the value is ignored (the effective
    extra body is ``{}``, :func:`ragstack.embed_input.resolve_policy`). One
    ERROR at startup instead of a refused boot."""
    if settings.embedding_api == "sidecar" and settings.embedding_extra_body:
        log.error(
            "EMBEDDING_EXTRA_BODY=%s is IGNORED: EMBEDDING_API=sidecar cannot carry extra "
            "request fields. Nothing extra is sent (GET /v1/config shows {}). Use "
            "EMBEDDING_API=openai or unset EMBEDDING_EXTRA_BODY.",
            canonical_extra_body(settings.embedding_extra_body),
        )


def _warn_missing_structure_backend() -> None:
    """#828: STRUCTURE_METADATA=on without a parser surfaces at BOOT as a
    WARNING, not only as the first ingest's 503. The server still starts (the
    rest of it works) and the local ingest still refuses with 503."""
    if not structure_metadata_enabled(settings.structure_metadata):
        return
    try:
        require_structure_backends()
    except StructureBackendUnavailable as e:
        log.warning("%s; local ingests will be refused with 503", e)


def build_ingestor_for(app_state: Any, entry: CollectionEntry) -> ShardedIngestor:
    """A ShardedIngestor that writes into ``entry``'s collection using that
    collection's bound embedder/chunker/stores (so vectors match its model and
    land in its index), while sharing the app's loader, graph store, KG extractor,
    job store, and ingest backend. Used when ``/v1/ingest`` targets a non-default
    ``collection``; the default collection keeps using the prebuilt app ingestor.

    The graph store is shared, so the pipeline is told which collection it writes
    into: triples get stamped with it, and delete-prior is scoped by it so a
    re-ingest here can't drop another collection's triples for the same doc_id
    (#209)."""
    pipeline = IngestionPipeline(
        loader=default_loader_registry(
            ingest_root=settings.ingest_root or None,
            max_bytes=settings.max_document_bytes,
            profile=resolve_profile(settings.publisher_profile),
        ),
        # The target collection's OWN chunker (method/size/overlap/params from its
        # build spec), not the server default. Semantic methods additionally get a
        # per-collection sync embed bridge so boundary detection uses the same
        # model that stores the vectors.
        chunker=_chunker_for(entry, embed_fn=_embed_fn_for(app_state, entry)),
        embedder=entry.embedder,
        vector_store=entry.vector_store,
        text_index=entry.text_index,
        graph_store=app_state.graph_store,
        kg_extractor=app_state.kg_extractor,
        collection=entry.collection,
        # Share the app's enricher (and therefore its cache and its concurrency
        # budget) so per-collection ingests can't multiply the load on Crossref.
        # getattr: app_state is duck-typed in tests, and a missing enricher must
        # mean "disabled", never an AttributeError mid-ingest.
        doi_enricher=getattr(app_state, "doi_enricher", None),
        boilerplate_filter=_build_boilerplate_filter(),
        glossary_attacher=_build_glossary_attacher(),
        # #828: STRUCTURE_METADATA (payload only; "on" exactly, else off).
        structure_metadata=structure_metadata_enabled(settings.structure_metadata),
        # #828 §7: the target collection's own document-structure markers, read
        # by the one reader from its build spec (text_render is applied at
        # ingest; a ValueError here is the ingest router's 400).
        structure_markers=structure_from_params(
            entry.chunk_method or settings.unrecorded_chunk_method(), entry.chunk_params),
    )
    return ShardedIngestor(
        pipeline,
        make_ingest_backend(settings, http=app_state.http_client),
        shard_size=settings.ingest_shard_size,
        job_store=app_state.job_store,
        quota=_tenant_quota_of(app_state),
    )


def _tenant_quota_of(app_state: Any) -> TenantQuota:
    """The app's ONE tenant quota (#1025). The limit is per tenant, so every
    per-collection ingester must share the quota the lifespan built (the same
    one the default ingester and queries hold); a fresh one per call let a
    tenant run N x TENANT_MAX_CONCURRENCY shards across N collections.

    A duck-typed ``app_state`` with no lifespan behind it gets one built from
    the setting and stored on it, so its later ingesters share it too."""
    quota = getattr(app_state, "tenant_quota", None)
    if quota is None:
        quota = TenantQuota(settings.tenant_max_concurrency)
        app_state.tenant_quota = quota
    return quota


def write_ingest_manifest_for(
    entry: CollectionEntry, *, source: str, chunk_count: int | None = None,
    enrichment: dict[str, Any] | None = None,
) -> None:
    """Verified (source='ingest') manifest for a *specific* collection after a
    targeted ingest — the per-collection analogue of ``write_ingest_manifest``
    (which targets the default derived collection). Best-effort, never raises.

    Records the entry's OWN ``chunk_params`` and embedding backend, not the server
    defaults. Dropping the params here used to re-hash the very same build as a
    different ``spec_hash`` the moment a semantic collection was ingested into —
    an ingest manifest that disagreed with the config manifest of the identical
    spec, i.e. fake drift, which is exactly what the ingest guard reads."""
    if not settings.collection_manifest_dir:
        return
    try:
        from ragstack.provenance import make_ingest_manifest, write_manifest

        manifest = make_ingest_manifest(
            collection=entry.collection,
            model=entry.model, dim=entry.dim,
            embedding_api=entry.embedding_api or settings.embedding_api,
            embedding_endpoints=list(entry.embedding_endpoints),
            chunk_method=entry.chunk_method, chunk_size=entry.chunk_size,
            chunk_overlap=entry.chunk_overlap, chunk_params=entry.chunk_params,
            corpus=source, chunk_count=chunk_count,
            enrichment=enrichment,
            embedding=_entry_role_fields(entry),
        )
        write_manifest(settings.collection_manifest_dir, manifest)
    except Exception:  # noqa: BLE001 — provenance must never fail an ingest
        log.warning("provenance: targeted ingest manifest write failed", exc_info=True)


class BuildSpecMismatch(Exception):
    """An ingest would write into a collection built with a different spec.

    Carries the per-field differences so the router can name what differs instead
    of quoting two opaque hashes at the operator."""

    def __init__(self, cid: str, collection: str, differences: list[str],
                 recorded_hash: str, requested_hash: str) -> None:
        self.cid = cid
        self.collection = collection
        self.differences = differences
        self.recorded_hash = recorded_hash
        self.requested_hash = requested_hash
        super().__init__(
            f"ingest refused: collection {cid!r} (index {collection!r}) was built with "
            + "; ".join(differences)
            + f". Recorded spec_hash {recorded_hash or '?'} != this ingest's "
            f"{requested_hash}. A different build spec is a different corpus — create a "
            f"new collection instead of mixing specs (set COLLECTION_SPEC_GUARD=false to "
            f"override)."
        )


def _entry_role_fields(entry: CollectionEntry) -> dict[str, Any]:
    """The role fields (#1061) ``entry`` embeds with: its policy's (``None`` —
    a test double, or a duck-typed entry without the attribute — is the
    tenant's)."""
    return (getattr(entry, "input_policy", None) or resolve_policy(settings)).role_fields()


def _differs(field: str, recorded: Any, requested: Any) -> str | None:
    """One field's difference, or ``None`` when there is no *provable* conflict.

    A missing value on either side (empty string, ``None``, empty params) means
    "not stated", not "differs": manifests predate several of these fields, and a
    corpus whose provenance never recorded a chunker must not become un-ingestable
    the moment this guard ships. Only a concrete-vs-concrete disagreement — the
    kind that actually produces mismatched vectors or chunk boundaries — counts."""
    if recorded in (None, "", {}) or requested in (None, "", {}):
        return None
    if recorded == requested:
        return None
    return f"{field}={recorded!r} but this ingest would use {field}={requested!r}"


def check_ingest_build_spec(entry: CollectionEntry) -> None:
    """Refuse an ingest into a collection whose recorded build spec differs.

    The collection's provenance manifest is the durable record of how the corpus
    was built; ``entry`` is what this ingest is about to build with (its embedder
    and ``_chunker_for``'s chunker come from exactly these fields). If they
    disagree the write would mix embedding spaces and/or chunk boundaries inside
    one index — retrievable, plausible-looking, and wrong — so raise instead.

    Skipped when the guard is off, when manifests are disabled, or when the
    collection has no manifest yet (nothing to contradict)."""
    if not settings.collection_spec_guard or not settings.collection_manifest_dir:
        return
    from ragstack.provenance import chunk_descriptor, read_manifest, spec_hash

    recorded = read_manifest(settings.collection_manifest_dir, entry.collection)
    if recorded is None:
        return
    diffs = [
        d for d in (
            _differs("embedding_model", recorded.model, entry.model),
            _differs("embedding_dim", recorded.dim, entry.dim),
            _differs("chunk_method", recorded.chunk_method, entry.chunk_method),
            _differs("chunk_size", recorded.chunk_size, entry.chunk_size),
            _differs("chunk_overlap", recorded.chunk_overlap, entry.chunk_overlap),
            _differs("chunk_params", recorded.chunk_params, entry.chunk_params),
        ) if d is not None
    ]
    # #1061: the role fields are compared STRICTLY (absent = none, not "not
    # stated"): a manifest written before they existed records none, and so
    # does every collection that cannot have them, so the two agree; a
    # difference means the registry entry was edited under an existing store.
    role = _entry_role_fields(entry)
    if dict(recorded.embedding or {}) != role:
        diffs.append(
            f"embedding role fields={dict(recorded.embedding or {})!r} but this ingest "
            f"would use {role!r}"
        )
    if not diffs:
        return
    requested = spec_hash(
        entry.model or "", entry.dim,
        chunk_descriptor(
            entry.chunk_method, entry.chunk_size, entry.chunk_overlap,
            entry.chunk_params or None,
        ),
        role_identity(role),
    )
    raise BuildSpecMismatch(entry.id, entry.collection, diffs, recorded.spec_hash, requested)


def materialize_config_manifest_for_spec(spec: CollectionSpec) -> None:
    """Write a source='config' manifest for a spec's collection (public wrapper
    over ``_materialize_config_manifest`` for the create path)."""
    _materialize_config_manifest(
        spec.collection, model=spec.embedding_model, dim=spec.embedding_model_dim,
        api=spec.embedding_api,
        endpoints=spec.embedding_endpoints
        or ([spec.embedding_sidecar_url] if spec.embedding_sidecar_url else []),
        chunk_method=spec.chunk_method, chunk_size=spec.chunk_size,
        chunk_overlap=spec.chunk_overlap, chunk_params=spec.chunk_params,
        embedding=spec.role_fields(),
    )


async def _build_collection_registry(
    http: httpx.AsyncClient,
    *,
    graph_store: Any,
    default_embedder: Any,
    default_vector_store: Any,
    default_text_index: Any,
    default_retriever: Any,
    default_collection: str,
    store: CollectionStore | None = None,
    memory_vector_stores: dict[str, InMemoryVectorStore] | None = None,
) -> CollectionRegistry:
    """Build the collection registry. The top-level pinned/derived collection is
    the settings-derived entry (reusing the already-built objects), registered
    under its OWN real id — its physical collection name, the same rule
    ``POST /v1/collections`` applies to a corpus created without an explicit
    id; each spec from the durable collection store adds a self-contained entry
    with its own Qdrant collection + ES index + embedder (shared by signature).
    No specs → a one-entry registry, so single-collection mode is unchanged.

    ``default`` is a POINTER, never an entry (#276, ADR-0002 decision 5): no
    synthetic row is created for it. It resolves — at request time, one dict
    lookup — to ``DEFAULT_COLLECTION_ID`` when set, else to the settings-derived
    entry (or the spec that claims its stores). Repointing it moves nothing:
    the data, the ACL rows and the ``is_shared_surface`` exemptions all stay
    with the real entries.

    ``store`` is the authoritative registry (``collection_store_backend``); it
    defaults to the JSON-file backend, which reads exactly the
    ``collections_file``/``collections_json`` this used to read directly.

    ``memory_vector_stores`` is the process-lifetime bank each spec's in-memory
    vector store is drawn from under ``vector_backend=memory`` (#392); the
    lifespan seeds it with the settings-derived store under its physical name,
    so a spec that CLAIMS the default's stores serves the same object."""
    derived = CollectionEntry(
        id=default_collection,
        label=default_collection,
        collection=default_collection,
        model=settings.embedding_model,
        dim=settings.embedding_model_dim,
        chunk_method=settings.unrecorded_chunk_method(),
        chunk_size=settings.chunk_size,
        chunk_overlap=settings.chunk_overlap,
        chunk_params={},
        is_shared_surface=True,
        retriever=default_retriever,
        vector_store=default_vector_store,
        text_index=default_text_index,
        text_index_name=_es_index_name(),
        embedder=default_embedder,
        embedding_api=settings.embedding_api,
        embedding_endpoints=list(embedding_urls()),
        input_policy=resolve_policy(settings),
    )

    # Specs FIRST, so we can tell whether one already claims the physical store
    # the settings-derived entry would serve.
    registry_store: Any = store or JsonFileCollectionStore(settings)
    specs = await registry_store.list_specs()
    entries: list[CollectionEntry] = []
    backfilled: dict[str, str] = {}

    # Reuse the default embedder for specs that share its backend signature.
    emb_cache: dict[tuple, Any] = {_default_emb_signature(): default_embedder}

    seen_physical: dict[str, str] = {}
    for spec in specs:
        if spec.id == RESERVED_COLLECTION_ID:
            # A durable store already drops this row on read and removes it on
            # its next write (collection_store.py, #276). Belt and braces for a
            # store that does not — the pointer name never becomes an entry.
            log.warning(
                "collection registry: ignoring the legacy %r row — that id names "
                "the POINTER (which collection a request resolves to when it omits "
                "'collection'), not a collection; a durable registry removes the "
                "row on its next write (#276)",
                RESERVED_COLLECTION_ID,
            )
            continue
        if spec.id == derived.id and (
            spec.collection != derived.collection or spec.es_index() != derived.es_index()
        ):
            # The settings-derived entry's id IS its physical name; a spec that
            # takes that id over other stores would be two ids' worth of data
            # under one name (the dict would keep one and drop the other).
            raise RuntimeError(
                f"collection registry: spec {spec.id!r} takes the id of the "
                f"settings-derived collection (its physical name) but serves "
                f"other stores (vectors={spec.collection!r}, text index="
                f"{spec.es_index()!r}). Give the spec another id."
            )
        # ADR-0002, stated positively: a physical index has exactly one registry
        # entry. Two ids over one store are two independent ACLs over one dataset
        # (#275) — true whether the second id comes from the synthesised default
        # or, as here, from another spec.
        for leg in (spec.collection, spec.es_index()):
            prior = seen_physical.get(leg)
            if prior is not None and prior != spec.id:
                raise RuntimeError(
                    f"collection registry: {spec.id!r} and {prior!r} both serve "
                    f"{leg!r}. Two registry ids over one physical store are two "
                    "independent ACLs over one dataset: revoking a grant on one "
                    "leaves the same bytes readable through the other."
                )
            seen_physical[leg] = spec.id
        sig = spec.emb_signature(settings)
        emb = emb_cache.get(sig)
        if emb is None:
            emb = _embedder_for_spec(http, spec)
            emb_cache[sig] = emb
        entry = await build_collection_entry(
            http, graph_store=graph_store, spec=spec, embedder=emb,
            memory_vector_stores=memory_vector_stores,
        )
        entries.append(entry)
        # #1059: a row that records no type gets the type Qdrant stores.
        recorded = await backfill_vector_datatype(registry_store, entry)
        if recorded is not None:
            backfilled[entry.id] = recorded
        # Materialized BEFORE the derived entry's manifest below, deliberately:
        # manifests are keyed by PHYSICAL collection, and
        # `_materialize_config_manifest` early-returns when one already exists.
        # Writing the settings-derived spec first meant it always won, so a named
        # spec's real build spec was never recorded and the ADR-0002 409 guard was
        # armed with a value describing a different entry (#273).
        materialize_config_manifest_for_spec(spec)
    if backfilled:
        by_type: dict[str, int] = {}
        for dt in backfilled.values():
            by_type[dt] = by_type.get(dt, 0) + 1
        log.info(
            "collection registry: recorded the stored Qdrant vector type on %d "
            "row(s) that recorded none (%s): %s",
            len(backfilled),
            ", ".join(f"{dt}={n}" for dt, n in sorted(by_type.items())),
            ", ".join(f"{cid}={dt}" for cid, dt in backfilled.items()),
        )

    # THE #275 FIX. Access control is asserted at the collection (ADR-0003), so
    # two registry ids over one physical store are two INDEPENDENT ACLs over one
    # dataset: revoking a grant on one leaves the same bytes readable through the
    # other. An owner who un-publishes a corpus has not un-published it.
    #
    # `POST /v1/collections` already refuses this for created collections (the
    # content-addressed alias guard); the config/implicit path needs the same
    # rule. Compared on BOTH legs — a shared ES index aliases just as effectively
    # as a shared Qdrant collection.
    vec_claim = next((e for e in entries if e.collection == derived.collection), None)
    es_claim = next((e for e in entries if e.es_index() == derived.es_index()), None)
    if (vec_claim is None) != (es_claim is None) or (
        vec_claim is not None and es_claim is not None and vec_claim.id != es_claim.id
    ):
        # A spec claims ONE of the derived entry's two legs. Suppressing the
        # derived entry would close the ACL hole on the claimed leg while
        # stranding the other: app.state's vector_store/ingestor keep serving a
        # physical store that no registry entry covers, so nothing authorizes
        # access to it. Serving it under two ids is the bug we are fixing; serving
        # it under NO id is worse. This is a misconfiguration, not something to
        # resolve silently.
        raise RuntimeError(
            "collection registry: a configured collection claims only one leg of "
            f"the server default (vectors={derived.collection!r} claimed by "
            f"{vec_claim.id if vec_claim else None!r}; text index="
            f"{derived.es_index()!r} claimed by {es_claim.id if es_claim else None!r}). "
            "Give the collection BOTH of the default's stores or neither — a "
            "half-shared default leaves one store served by no registry entry, "
            "and therefore governed by no ACL."
        )
    claimed_by = vec_claim
    if claimed_by is None:
        entries.insert(0, derived)
        _materialize_config_manifest(
            default_collection, model=settings.embedding_model, dim=settings.embedding_model_dim,
            api=settings.embedding_api, endpoints=settings.embedding_endpoints,
            chunk_method=settings.unrecorded_chunk_method(), chunk_size=settings.chunk_size,
            chunk_overlap=settings.chunk_overlap,
            embedding=resolve_policy(settings).role_fields(),
        )
    else:
        log.info(
            "collection registry: no separate entry for the settings-derived "
            "stores (%r) — they are already served as %r. Two ids over one store "
            "would be two ACLs over one dataset (#275).",
            derived.collection,
            claimed_by.id,
        )

    default_id = _resolve_default_id(entries, fallback=(claimed_by or derived).id)
    log.info(
        "collection registry: %d collections (%s); 'default' is a pointer → %r "
        "(%s)",
        len(entries),
        ", ".join(e.id for e in entries),
        default_id,
        "DEFAULT_COLLECTION_ID" if (settings.default_collection_id or "").strip()
        else "settings-derived; set DEFAULT_COLLECTION_ID to repoint",
    )
    return CollectionRegistry(entries, default_id=default_id)


def derived_default_stores() -> tuple[str, str]:
    """The settings-derived collection's two physical legs: ``(Qdrant
    collection, ES index)``. This is the legacy shared surface — every tenant's
    data, isolated only by the per-chunk ``tenant_id`` — and it is what eviction
    (#359, ``ops/evict.protected``) must never drop. Exposed as NAMES, never
    via the ``default`` pointer: the pointer can be repointed at any owned
    collection and protection must not move with it; and when a configured
    spec CLAIMS these stores (ADR-0002 decision 5, the ``claimed_by`` branch
    above) no shared-surface entry exists and nothing else in the registry
    says which spec is sitting on the shared data."""
    return _derived_collection_name(), _es_index_name()


def _resolve_default_id(entries: list[CollectionEntry], *, fallback: str) -> str:
    """Which id a request that omits ``collection`` resolves to.

    ``DEFAULT_COLLECTION_ID`` wins when set. An unresolvable value is FATAL
    rather than a silent fallback: it is an operator typo, and quietly serving a
    different corpus than the one configured is precisely the class of bug this
    change exists to remove."""
    configured = (settings.default_collection_id or "").strip()
    if not configured:
        return fallback
    if configured == RESERVED_COLLECTION_ID:
        # The pointer naming itself. Not a typo, but not a collection either —
        # and a deployment that set it in the days when `default` WAS an entry
        # should hear why it no longer starts rather than be silently rerouted.
        raise RuntimeError(
            f"DEFAULT_COLLECTION_ID={configured!r} is the pointer name, not a "
            "collection: 'default' is what a request that omits 'collection' "
            "resolves THROUGH, never TO. Leave it unset to resolve to the "
            f"settings-derived collection ({fallback!r}), or name a real "
            f"collection id (have: {sorted(e.id for e in entries)})."
        )
    if not any(e.id == configured for e in entries):
        raise RuntimeError(
            f"DEFAULT_COLLECTION_ID={configured!r} names no registered collection "
            f"(have: {sorted(e.id for e in entries)}). It is the collection every "
            "request that omits 'collection' resolves to, so a typo here would "
            "serve the wrong corpus or 404 every such request."
        )
    return configured


def _es_index_name() -> str:
    """The Elasticsearch (BM25) index the API serves.

    When a pre-built collection is pinned via ``qdrant_collection_explicit``, the
    BM25 leg must read the SAME corpus or hybrid retrieval silently fuses two
    different indices (the vector leg on the pinned collection, BM25 on the default
    ``ragstack``). So default the ES index to the explicit collection name, unless
    the operator set ``elasticsearch_index`` to a non-default value of its own.
    """
    es_index = settings.elasticsearch_index
    default_es = type(settings).model_fields["elasticsearch_index"].default
    if settings.qdrant_collection_explicit and es_index == default_es:
        return settings.qdrant_collection_explicit
    return es_index


def _build_text_index_for(index: str):
    """The text index bound to a specific ES index name — the shared core of the
    default builder and each registry collection's BM25 leg.

    The cluster is resolved from the index through ``es_collection_routes``
    (:func:`_es_url_for`), the mirror of what ``_build_vector_store`` does with
    ``qdrant_collection_routes``. Empty routes → ``elasticsearch_url``, so a
    single-instance deployment builds exactly the client it built before."""
    if settings.text_backend == "elasticsearch":
        try:
            from ragstack.stores.elasticsearch import ElasticsearchTextIndex
        except ImportError as e:
            if settings.require_durable_backends:
                raise RuntimeError(
                    "text_backend='elasticsearch' but the elasticsearch client is "
                    "not installed. Install ragstack[text]."
                ) from e
            log.warning("elasticsearch client not installed — using in-memory text index")
            return InMemoryTextIndex()
        url = _es_url_for(index)
        if url != settings.elasticsearch_url:
            log.info("elasticsearch: index %r routed to instance %s", index, url)
        return ElasticsearchTextIndex(
            url,
            index,
            settings.elasticsearch_api_key or None,
            timeout=settings.elasticsearch_timeout,
            symbol_glossary_boost=settings.text_symbol_glossary_boost,
        )

    if settings.require_durable_backends:
        raise RuntimeError(
            f"text_backend={settings.text_backend!r} is not durable but "
            "require_durable_backends is set; use 'elasticsearch'. The in-memory "
            "text index is for tests only — set REQUIRE_DURABLE_BACKENDS=false to "
            "opt out explicitly."
        )
    return InMemoryTextIndex()


def _build_text_index():
    """The default text index (top-level ES index name)."""
    return _build_text_index_for(_es_index_name())


def _build_graph_store():
    """Return the configured GraphStore (knowledge graph), or ``None`` when graph
    support is disabled.

    ``graph_backend=neo4j`` selects the durable Neo4j property-graph backend.
    The ``except ImportError`` below can never fire: ``ragstack.stores.neo4j``
    only imports the real ``neo4j`` package lazily, inside
    ``Neo4jGraphStore.__init__`` (``from neo4j import AsyncDriver`` at module
    scope is ``TYPE_CHECKING``-only), so the module import always succeeds
    whether or not the driver is installed. A missing driver instead surfaces
    from the ``Neo4jGraphStore(...)`` call just below, as a ``RuntimeError``
    naming the ``graph`` extra (see ``stores/neo4j.py``) — unconditionally, not
    only under ``require_durable_backends``. That failure happens here, at
    startup (``lifespan`` calls this), never lazily on the first graph call
    (#404). The dead branch is left in place (harmless, ``# pragma: no cover``)
    rather than restructured, since fixing dev-mode graceful-degrade behaviour
    — if that's still wanted — is a separate decision from #404's scope.
    """
    if settings.graph_backend == "neo4j":
        try:
            from ragstack.stores.neo4j import Neo4jGraphStore
        except ImportError as e:  # pragma: no cover - unreachable, see docstring
            if settings.require_durable_backends:
                raise RuntimeError(
                    "graph_backend='neo4j' but the neo4j driver is not installed "
                    "and require_durable_backends is set. Install ragstack[graph]."
                ) from e
            log.warning(
                "neo4j driver not installed — falling back to InMemoryGraphStore. "
                "Install ragstack[graph] to use Neo4j."
            )
            return InMemoryGraphStore()
        return Neo4jGraphStore(
            uri=settings.neo4j_uri,
            user=settings.neo4j_user,
            password=settings.neo4j_password,
            database=settings.neo4j_database or None,
        )

    if settings.graph_backend == "disabled":
        return None

    # "disabled" (above) builds no store, so it is allowed under durability;
    # the in-memory graph is test-only and is not.
    if settings.require_durable_backends:
        raise RuntimeError(
            f"graph_backend={settings.graph_backend!r} is not durable but "
            "require_durable_backends is set; use 'neo4j', or 'disabled' to turn "
            "the knowledge graph off. The in-memory graph is for tests only — set "
            "REQUIRE_DURABLE_BACKENDS=false to opt out explicitly."
        )
    return InMemoryGraphStore()


def load_prompt_templates(path: str) -> dict[str, PromptTemplate]:
    """Load and validate the tenant's templates, or {} when unconfigured.

    Deliberately NOT tolerant of a bad file: a TemplateValidationError propagates
    and stops the boot. The alternative — logging and continuing — means the
    operator learns their template is broken from whichever user selects it
    first, and the ADR's rule 5 exists to prevent exactly that.
    """
    if not path:
        return {}
    templates = load_templates(path)
    log.info("loaded %d prompt template(s) from %s", len(templates), path)
    return templates


def _build_llm(http: httpx.AsyncClient) -> OpenAILLM | None:
    """The shared OpenAI-compatible LLM client (answer generation + rewriters), or
    None when no endpoint is configured."""
    if not settings.llm_endpoint:
        return None
    log.info("LLM enabled: %s @ %s", settings.llm_model, settings.llm_endpoint)
    return OpenAILLM(
        base_url=settings.llm_endpoint,
        model=settings.llm_model,
        http=http,
        api_key=settings.openai_api_key or None,
    )


def _build_kg_extractor(llm: OpenAILLM | None) -> LLMKGExtractor | None:
    """The LLM knowledge-graph triple extractor, or ``None`` when disabled.

    Built only when ``kg_extraction_enabled`` is set AND an LLM is configured —
    extraction is an LLM cost, so it's opt-in and a no-op without an endpoint.
    The pipeline only runs it when a graph store is also present, so an enabled
    extractor with ``graph_backend=disabled`` is harmless."""
    if not settings.kg_extraction_enabled or llm is None:
        return None
    log.info(
        "kg extraction enabled (max_chunks=%d, max_triples_per_chunk=%d)",
        settings.kg_extraction_max_chunks,
        settings.kg_extraction_max_triples_per_chunk,
    )
    return LLMKGExtractor(
        llm,
        max_chunks=settings.kg_extraction_max_chunks,
        max_triples_per_chunk=settings.kg_extraction_max_triples_per_chunk,
    )


def _build_doi_enricher(http: httpx.AsyncClient) -> DoiEnricher | None:
    """The Crossref/DataCite/ID-Converter metadata enricher, or ``None`` when off.

    ON by default (#634, ``doi_enrichment_enabled``): off is what made every
    upload-built collection arrive without a title. It is still the only part of
    ingest that reaches the public internet, so it remains one switch —
    ``DOI_ENRICHMENT_ENABLED=false`` restores exactly the behaviour ingest had
    before enrichment existed, which only offline/air-gapped deployments need.
    :func:`_warn_on_doi_enrichment_settings` warns at boot when it is off.

    This wires the **local** ingest backend (``INGEST_BACKEND=local``), where the
    pipeline runs in this process. On ``INGEST_BACKEND=gowe`` the work happens in
    a CWL step in another container, which this app state cannot reach; those
    settings travel on the submission instead — see
    ``api/routers/documents.py::_gowe_inputs``.

    Shares the app's HTTP client (deps owns its lifecycle) and the app's
    publisher profile, so DOI discovery here uses the same filename->DOI rule as
    the local ``enrich`` leg. Builds without a contact address too; the missing
    ``DOI_ENRICHMENT_MAILTO`` is warned about once, at boot, by
    :func:`_warn_on_doi_enrichment_settings`.
    """
    if not settings.doi_enrichment_enabled:
        return None
    log.info(
        "doi enrichment enabled (concurrency=%d, timeout=%.1fs, cache=%s, pubmed_ids=%s)",
        settings.doi_enrichment_concurrency,
        settings.doi_enrichment_timeout,
        settings.doi_enrichment_cache_dir or "memory-only",
        settings.doi_enrichment_pubmed_ids,
    )
    resolver = build_resolver(
        http,
        mailto=settings.doi_enrichment_mailto,
        user_agent=settings.doi_enrichment_user_agent,
        cache_dir=settings.doi_enrichment_cache_dir,
        timeout=settings.doi_enrichment_timeout,
        concurrency=settings.doi_enrichment_concurrency,
        datacite_fallback=settings.doi_enrichment_datacite_fallback,
        pubmed_ids=settings.doi_enrichment_pubmed_ids,
    )
    return DoiEnricher(resolver, profile=resolve_profile(settings.publisher_profile))


def _build_glossary_attacher() -> SymbolGlossaryAttacher | None:
    """The per-document symbol glossary step (#754), or ``None`` when off.
    ``rules`` is the default since #783. ``rules`` prefers an offline LLM glossary from
    ``SYMBOL_GLOSSARY_CACHE_PATH`` when it holds one for the document's exact
    text. A bad mode is logged and treated as off: a typo in an env var must not
    take the API down.

    ``llm`` (#847 G2b) reads as ``rules`` here: the model step exists only as
    a workflow step (INGEST_BACKEND=gowe), and the in-process ingest renders
    the rules half, as the workflow does for a degraded document. Before G2b
    ``attacher_from_mode`` raised on it and the glossary was OFF. The one
    WARNING is :func:`_log_glossary_config`'s (this runs per collection)."""
    from ragstack.ingestion.glossary_inputs import in_process_glossary_mode

    try:
        attacher = attacher_from_mode(
            in_process_glossary_mode(settings.symbol_glossary_extraction),
            settings.symbol_glossary_config_json,
            settings.symbol_glossary_cache_path,
        )
    except ValueError as e:
        log.warning("symbol glossary disabled: %s", e)
        return None
    if attacher is not None:
        log.info("symbol glossary enabled (mode=%s, llm cache=%s)",
                 settings.symbol_glossary_extraction,
                 settings.symbol_glossary_cache_path or "none")
    return attacher


def _log_glossary_config() -> None:
    """One startup line with the EFFECTIVE symbol-glossary config (#754, #775).

    ``_build_glossary_attacher`` logs only when extraction is on, and the boost
    was logged nowhere, so a tenant whose ``env set`` had not been applied by a
    restart looked the same in its log as one where it had. This line is
    printed every boot, on or off. An unknown mode is shown as the ``off`` it
    becomes. It names settings, never values from secrets.env."""
    from ragstack.ingestion.backends import ingest_backend_name
    from ragstack.ingestion.glossary_step import endpoint_name

    mode = settings.symbol_glossary_extraction
    extraction = mode if mode in ("off", "rules", "llm") else f"off (unknown mode {mode!r})"
    if mode == "llm":
        # #847 G2b. Names the endpoint as host:port and the key by its
        # variable NAME — never a value.
        knobs = (settings.symbol_glossary_llm_inputs_json or "").strip()
        log.info(
            "symbol glossary llm step: endpoint=%s model=%s api_key_env=%s knobs=%s",
            endpoint_name(settings.symbol_glossary_llm_endpoint)
            if settings.symbol_glossary_llm_endpoint else "unset",
            settings.symbol_glossary_llm_model or "unset",
            settings.symbol_glossary_llm_api_key_env,
            "SYMBOL_GLOSSARY_LLM_INPUTS_JSON" if knobs not in ("", "{}") else "defaults",
        )
        if ingest_backend_name(settings) != "gowe":
            log.warning(
                "SYMBOL_GLOSSARY_EXTRACTION=llm on INGEST_BACKEND=%s: the model step exists "
                "only as a workflow step (INGEST_BACKEND=gowe); this API's in-process "
                "ingest uses the rules glossary", ingest_backend_name(settings))
    log.info(
        "symbol glossary config: extraction=%s boost=%g llm_cache=%s config_json=%s rerank=%s",
        extraction,
        settings.text_symbol_glossary_boost,
        settings.symbol_glossary_cache_path or "none",
        "set" if settings.symbol_glossary_config_json.strip() else "default",
        # RERANK_INCLUDE_SYMBOL_GLOSSARY: whether the cross-encoder reads the
        # glossary. Printed as configured; it acts only while a reranker is wired.
        "on" if settings.rerank_include_symbol_glossary else "off",
    )


def _warn_quantization_config() -> None:
    """One startup warning when QDRANT_SEARCH_QUANTIZATION_OVERSAMPLING is set
    while QDRANT_SEARCH_QUANTIZATION_RESCORE is explicitly false (#1078).

    Both values pass config.py's validators, and Qdrant accepts the pair, but
    without rescoring the oversampled quantized candidates are not re-ranked
    against the original vectors: the query reads more candidates for no
    recall gain. Called once from ``lifespan``, not per collection store."""
    if (
        settings.qdrant_search_quantization_oversampling is not None
        and settings.qdrant_search_quantization_rescore is False
    ):
        log.warning(
            "QDRANT_SEARCH_QUANTIZATION_OVERSAMPLING=%g is set but "
            "QDRANT_SEARCH_QUANTIZATION_RESCORE=false: the oversampled quantized "
            "candidates are not re-ranked against the original vectors, so the "
            "oversampling buys no recall; set RESCORE=true or unset OVERSAMPLING",
            settings.qdrant_search_quantization_oversampling,
        )


def _build_boilerplate_filter() -> BoilerplateFilter | None:
    """The chunk-level boilerplate filter, or ``None`` when detection is off.

    Detection defaults ON because it only *adds* ``metadata["section"]`` /
    ``metadata["is_boilerplate"]`` to non-body chunks — nothing is removed, so it
    cannot lose data, and it makes the licence/reference/acknowledgement mass in
    a scholarly corpus both measurable and filterable. Dropping those chunks
    (``boilerplate_drop``) is the opt-in half, because a false positive there is
    permanent for that ingest.
    """
    if not settings.boilerplate_detection_enabled:
        return None
    config = config_from_json(settings.boilerplate_config_json)
    log.info(
        "boilerplate detection enabled (action=%s, sections=%s)",
        "drop" if settings.boilerplate_drop else "flag",
        ",".join(sorted(config.boilerplate_sections)),
    )
    return BoilerplateFilter(config, drop=settings.boilerplate_drop)


def _build_rewriters(llm: OpenAILLM | None) -> dict[str, QueryRewriter]:
    """Query-rewriter registry keyed by strategy name. Passthrough is always
    available; the LLM-backed strategies only when an LLM is configured."""
    rewriters: dict[str, QueryRewriter] = {"passthrough": PassthroughRewriter()}
    if llm is not None:
        rewriters["multiquery"] = MultiQueryRewriter(llm, n=settings.multiquery_n)
        rewriters["hyde"] = HyDERewriter(llm)
    return rewriters


def _build_reranker(
    http: httpx.AsyncClient,
) -> SidecarReranker | VllmReranker | ChainReranker | None:
    """The configured default reranker, or None when disabled.

    Opt-in via ``rerank_enabled``; an unreachable reranker is *not* fatal here —
    the query path catches rerank failures and falls back to the fused order, so
    a reranker outage degrades quality rather than availability.

    ``RERANKER_PROVIDER=sidecar`` (default): the crossencoder sidecar, exactly
    as before the setting existed. ``vllm``: a :class:`VllmReranker` at
    ``RERANKER_BASE_URL`` asking for ``RERANKER_MODEL``, wrapped in a
    :class:`ChainReranker` whose fallback is the sidecar (expected to serve
    ``RERANKER_FALLBACK_MODEL``) — or the bare client with
    ``RERANKER_FALLBACK=none``. Only this configured default is a chain: a
    hot-swapped or per-request registry reranker is a single client
    (:func:`_reranker_from_entry`)."""
    if not settings.rerank_enabled:
        return None
    if settings.reranker_provider != "vllm":
        log.info(
            "reranker enabled: %s @ %s", settings.reranker_model, settings.crossencoder_sidecar_url
        )
        return SidecarReranker(
            base_url=settings.crossencoder_sidecar_url,
            http=http,
            include_symbol_glossary=settings.rerank_include_symbol_glossary,
            model=settings.reranker_model,
        )
    if not settings.reranker_api_key:
        log.warning(
            "RERANKER_API_KEY is unset: the vllm reranker at %s is called without an "
            "Authorization header (fine for a router without auth; a keyed router answers 401)",
            settings.reranker_base_url,
        )
    primary = VllmReranker(
        base_url=settings.reranker_base_url,
        http=http,
        model=settings.reranker_model,
        api_key=settings.reranker_api_key or None,
        timeout=settings.reranker_timeout,
        include_symbol_glossary=settings.rerank_include_symbol_glossary,
    )
    if settings.reranker_fallback == "none":
        log.info(
            "reranker enabled: vllm %s @ %s, no fallback (RERANKER_FALLBACK=none)",
            settings.reranker_model, settings.reranker_base_url,
        )
        return primary
    fallback = SidecarReranker(
        base_url=settings.crossencoder_sidecar_url,
        http=http,
        include_symbol_glossary=settings.rerank_include_symbol_glossary,
        model=settings.reranker_fallback_model,
    )
    log.info(
        "reranker enabled: vllm %s @ %s, fallback %s @ %s, breaker %d failures / %gs",
        settings.reranker_model, settings.reranker_base_url,
        settings.reranker_fallback_model, settings.crossencoder_sidecar_url,
        settings.reranker_breaker_threshold, settings.reranker_breaker_cooldown,
    )
    return ChainReranker(
        primary,
        fallback,
        primary_id=settings.reranker_model,
        fallback_id=settings.reranker_fallback_model,
        breaker=CircuitBreaker(
            settings.reranker_breaker_threshold,
            settings.reranker_breaker_cooldown,
            name=f"{settings.reranker_model} @ {settings.reranker_base_url}",
        ),
        strict_max_wait=settings.reranker_strict_max_wait,
    )


def _llm_from_entry(entry: Any, http: httpx.AsyncClient) -> OpenAILLM:
    return OpenAILLM(
        base_url=entry.base_urls[0],
        model=entry.model,
        http=http,
        api_key=settings.openai_api_key or None,
        # A registered model's free-form params become the chat request's extra_body
        # (e.g. a reasoning model's chat_template_kwargs to answer into `content`).
        extra_body=dict(entry.params or {}),
    )


def _reranker_from_entry(
    entry: Any, http: httpx.AsyncClient
) -> SidecarReranker | VllmReranker:
    """The reranker client a registered entry describes (hot swap or
    per-request override), dispatched on ``entry.provider``: ``vllm`` → vLLM's
    ``/v1/rerank`` (e.g. through the model router) with ``entry.model``;
    anything else → the crossencoder sidecar's ``/rerank``, as before. Both
    read the glossary under the same setting as the default reranker.

    The vllm key is ``settings.reranker_api_key`` — never ``entry.params``,
    because the registry is served by ``GET /v1/admin/models/registry``. An
    entry without a model is refused by ``ModelRegistry._validate``; the
    ``RegistryError`` here catches one that bypassed it (a hand-edited
    registry file is loaded without validation).

    Always ONE client, never a :class:`ChainReranker`: choosing a registry
    reranker is an operator's explicit choice, so it is not silently replaced
    by the sidecar when it fails (the request degrades to the fused order and
    says so). ``model`` is the entry's served model id, else its id — what a
    response it reranked echoes as ``reranker_model``."""
    if getattr(entry, "provider", None) == "vllm":
        if not (entry.model or "").strip():
            raise RegistryError(
                f"model {entry.id!r}: a vllm reranker needs 'model' (the served model id)"
            )
        return VllmReranker(
            base_url=entry.base_urls[0],
            http=http,
            model=entry.model,
            api_key=settings.reranker_api_key or None,
            timeout=settings.reranker_timeout,
            include_symbol_glossary=settings.rerank_include_symbol_glossary,
        )
    return SidecarReranker(
        base_url=entry.base_urls[0],
        http=http,
        include_symbol_glossary=settings.rerank_include_symbol_glossary,
        model=(getattr(entry, "model", "") or "").strip() or getattr(entry, "id", None),
    )


def apply_assignment(app: Any, task: str, entry: ModelEntry | None) -> None:
    """Rebuild and atomically swap the ``app.state`` singleton for a hot-swappable
    task (llm / reranker). ``entry`` is a ``ModelEntry`` to apply, or ``None`` to
    revert the task to its settings-configured default (which may itself be None →
    the task disabled; for the reranker with ``RERANKER_PROVIDER=vllm`` it is the
    configured chain, with a fresh breaker). Attribute assignment is atomic in CPython; in-flight
    requests already captured the prior object via Depends, so the swap needs no
    lock.

    Phase 1 uses only ``base_urls[0]``: the hot-swappable clients (OpenAILLM,
    SidecarReranker) are single-endpoint. Multi-endpoint fan-out/failover for a
    task belongs in the Go embedding-router sidecar (ADR-0001), not a hand-rolled
    pool here — so extra ``base_urls`` are ignored for now and we warn rather than
    pretend to use them."""
    if entry is not None and len(entry.base_urls) > 1:
        log.warning(
            "model %r registers %d base_urls but the %s hot-swap uses only the first (%s); "
            "multi-endpoint fan-out is deferred to the Go router (ADR-0001)",
            entry.id,
            len(entry.base_urls),
            task,
            entry.base_urls[0],
        )
    http = app.state.http_client
    if task == "llm":
        llm = _llm_from_entry(entry, http) if entry is not None else _build_llm(http)
        # The LLM feeds both answer generation and the LLM-backed rewriters, so a
        # swap rebuilds both from the same client.
        app.state.generator = (
            RagGenerator(llm, max_context_chars=settings.llm_max_context_chars)
            if llm is not None
            else None
        )
        app.state.rewriters = _build_rewriters(llm)
    elif task == "reranker":
        app.state.reranker = (
            _build_reranker(http) if entry is None else _reranker_from_entry(entry, http)
        )
    else:  # pragma: no cover - guarded by the registry (HOT_SWAPPABLE) upstream
        raise ValueError(f"task {task!r} is not hot-swappable")


def build_generator_for(
    registry: ModelRegistry, http: httpx.AsyncClient, model_id: str
) -> RagGenerator:
    """A one-off generator for a per-request ``llm`` override — resolve the model
    ref from the registry and build an ephemeral RagGenerator (construction is
    cheap: it just wraps the shared http client). Does NOT touch app.state or the
    rewriters, so the override affects only this request's answer generation.
    Raises ``RegistryError`` (unknown id → 404, non-llm model → 400) — the registry
    owns that taxonomy, so the router maps it via its ``status_code``."""
    entry = registry.resolve_assignment("llm", model_id)
    assert entry is not None  # non-None model_id → resolve returns the entry or raises
    return RagGenerator(_llm_from_entry(entry, http), max_context_chars=settings.llm_max_context_chars)


def build_reranker_for(
    registry: ModelRegistry, http: httpx.AsyncClient, model_id: str
) -> SidecarReranker | VllmReranker:
    """A one-off reranker for a per-request ``reranker`` override. Raises
    ``RegistryError`` (unknown id → 404, non-reranker model or a vllm entry
    without a model → 400)."""
    entry = registry.resolve_assignment("reranker", model_id)
    assert entry is not None  # non-None model_id → resolve returns the entry or raises
    return _reranker_from_entry(entry, http)


class _LazyChunker:
    """A chunker built on first use — the server-default chunker's boot property.

    :func:`_build_chunker` runs in ``lifespan``. Resolving the token budget there
    would GET the embedding endpoint's ``/v1/models`` at boot (and refuse to boot
    if it is down), and building the default ``hf`` counter would load an HF
    tokenizer at boot — both things a deployment that never set ``CHUNK_METHOD`` /
    ``CHUNK_MAX_TOKENS`` has never done. So the build is deferred to the first
    ``chunk()``: through the same factory, with the same refusal, but failing that
    ingest job rather than the boot. A failed build is not cached, so the next
    ingest retries it (a transient endpoint outage heals without a restart).

    The pipeline only ever calls ``chunk`` (from a worker thread, hence the lock).
    """

    def __init__(self, build: Any) -> None:
        self._build = build
        self._chunker: Any = None
        self._lock = threading.Lock()

    def resolve(self) -> Any:
        if self._chunker is None:
            with self._lock:
                if self._chunker is None:
                    self._chunker = self._build()
        return self._chunker

    def chunk(self, doc: Any) -> Any:
        return self.resolve().chunk(doc)


def _build_chunker():
    """Build the configured (server-default collection's) chunker.

    Returns ``(chunker, embed_bridge)``. ``embed_bridge`` is non-None only for
    the semantic methods: that chunker embeds sentence buffers synchronously
    from inside the (async) ingestion pipeline, so we hand it a sync bridge. The
    bridge builds its *own* embedder + httpx client on its background loop (via
    ``_build_embedder``) — not the app's main-loop client, which would otherwise
    raise a cross-loop error — and is closed at shutdown.

    The chunker is built through the same factory as every per-collection one
    (:func:`~ragstack.ingestion.chunker_config.build_chunker`), so it is token-
    budgeted for every method. When ``CHUNK_MAX_TOKENS`` is set the window needs no
    network and the build is eager (a bad tokenizer refuses the boot, as before);
    otherwise it is a :class:`_LazyChunker`, resolved on first ingest.
    """
    # This is the settings-derived default collection's chunker, so it takes that
    # collection's method — unrecorded_chunk_method() (CHUNK_METHOD, else the
    # legacy `fixed`), not the `fixed_token` default a NEW collection is created
    # with. A deployment that never set CHUNK_METHOD therefore boots exactly as
    # before: no HF tokenizer is loaded and no endpoint is probed at startup (the
    # budget is resolved lazily, see below).
    method = settings.unrecorded_chunk_method()
    # Validate against the canonical set, not a hand-copied literal: an out-of-date
    # literal here silently dropped `fixed_token` (and `semantic_pooled`) to `fixed`,
    # turning a token-window request into char-budget chunking before the
    # method-specific handling below could run.
    if method not in CHUNK_METHODS:
        log.warning("unknown chunk_method %r — falling back to 'fixed'", method)
        method = "fixed"
    bridge: SyncEmbedBridge | None = None
    embed_fn = None
    # BOTH semantic variants embed while chunking — ``semantic_pooled`` embeds each
    # sentence once and mean-pools, but it still needs the bridge. Testing only for
    # 'semantic' here meant CHUNK_METHOD=semantic_pooled died at startup with
    # make_chunker's "requires an embed_fn".
    if needs_embed_fn(method):
        bridge = SyncEmbedBridge(_build_embedder)
        embed_fn = bridge

    base_url = embedding_urls()[0]
    api_key = settings.openai_api_key or None
    model = settings.embedding_model or None

    def build() -> Any:
        chunker, _counter, max_tokens = build_chunker(
            method,
            chunk_size=settings.chunk_size,
            chunk_overlap=settings.chunk_overlap,
            model=model,
            token_backend=settings.chunk_token_counter,
            max_tokens=settings.chunk_max_tokens,
            base_url=base_url,
            api_key=api_key,
            embed_fn=embed_fn,
            buffer_size=settings.chunk_buffer_size,
            breakpoint_percentile=settings.chunk_breakpoint_percentile,
            min_chunk_length=settings.chunk_min_length,
            on_warn=log.warning,
            require_window=True,
        )
        log.info("default chunker: chunk_method=%s max_tokens=%d", method, max_tokens)
        return chunker

    if settings.chunk_max_tokens is not None:
        # An explicit window: no network, so build now and let a bad tokenizer
        # refuse the boot rather than the first ingest.
        chunker: Any = build()
    else:
        if method == "fixed_token":
            # fixed_token has always loaded its tokenizer at boot, so an unloadable
            # one refuses to start (TokenCounterUnavailable) instead of failing every
            # ingest. Keep that: load (and cache) the counter now; only the window,
            # which needs the network, waits for the first chunk.
            if not model:
                raise ValueError(
                    "chunk_method='fixed_token' requires embedding_model (its sliding "
                    "token window is built from that model's HF tokenizer)"
                )
            cached_token_counter("hf", model=model, base_url=base_url, api_key=api_key)
        chunker = _LazyChunker(build)
    log.info("chunker: chunk_method=%s", method)
    return chunker, bridge


def _validate_ingest_root() -> None:
    """Check the *shape* of ingest_root — and announce it when it is unset.

    An empty ingest_root is not fatal here: ``POST /v1/ingest`` fails closed with
    503 at request time (see ``api/routers/documents.py``), so a deployment that
    never ingests keeps serving. It is logged at WARNING so an operator sees the
    disabled capability at boot instead of discovering it from a 503.

    A *set* root, though, must actually confine something. ``INGEST_ROOT=/``
    passes any non-emptiness test while being identical in effect to leaving it
    unset (every path resolves inside "/"), so it is refused outright — nobody
    should be able to "fix" a complaint about ingest_root by pointing it at the
    filesystem root. A root that does not exist, or is not a directory, is also
    refused: every ingest would fail against it, so it is a misconfiguration
    worth catching at boot rather than per request.
    """
    raw = settings.ingest_root.strip()
    if not raw:
        log.warning(
            "ingest_root is unset: POST /v1/ingest is DISABLED (503). Without a "
            "root, request.source would be an arbitrary server-side file read "
            "whose text is readable back through /v1/retrieve. Set INGEST_ROOT "
            "to the directory holding ingestable documents to enable ingest."
        )
        return
    resolved = Path(raw).resolve()
    if resolved == Path(resolved.anchor):
        raise RuntimeError(
            f"ingest_root={settings.ingest_root!r} resolves to the filesystem root "
            f"({resolved}), which confines nothing: POST /v1/ingest would still be "
            "an arbitrary server-side file read. Point INGEST_ROOT at the directory "
            "holding ingestable documents, or leave it unset to disable ingest "
            "entirely (the endpoint then returns 503)."
        )
    if not resolved.is_dir():
        raise RuntimeError(
            f"ingest_root={settings.ingest_root!r} is not an existing directory "
            f"(resolved to {resolved}); every ingest would fail against it. Create "
            "it, or leave INGEST_ROOT unset to disable ingest entirely — do not set "
            "it to '/', which disables the confinement instead of the endpoint."
        )


def _warn_on_doi_enrichment_settings() -> None:
    """Warn — never refuse — at boot about a weakened DOI-enrichment setup (#634).

    Enrichment is the minimum metadata contract and ships ON. Off is legitimate
    only on an air-gapped deployment, and on without a contact address it runs
    in Crossref's anonymous pool, which is the first to be throttled or blocked.
    Neither breaks ingest, so neither stops the boot; both are worth a line an
    operator sees. Runs on every boot, not only under require_durable_backends.
    """
    if not settings.doi_enrichment_enabled:
        log.warning(
            "DOI_ENRICHMENT_ENABLED=false: ingested documents will get no title, "
            "authors, journal, pmid or pmcid from their DOI. Disable enrichment "
            "only on an air-gapped deployment."
        )
    elif not settings.doi_enrichment_mailto:
        log.warning(
            "DOI enrichment is on without DOI_ENRICHMENT_MAILTO: requests will use "
            "Crossref's anonymous pool. Set a contact address."
        )


def _refuse_retired_tool_image_override() -> None:
    """``GOWE_TOOL_IMAGE`` is retired (ADR-0010 decision 5, #655 step 5).

    The owner's rule: workflows may be pinned, images are not — an image is
    pinned through the CWL tool/workflow specification, stamped at release. A
    config-time override is the three-places problem in miniature (git tag,
    tenant env, GoWe row), so a stale environment must not keep it silently
    alive: refuse the BOOT, loudly, naming what to remove. The setting stays
    declared in ``config.py`` only so this refusal can read it.
    """
    if (settings.gowe_tool_image or "").strip():
        raise RuntimeError(
            f"GOWE_TOOL_IMAGE={settings.gowe_tool_image.strip()!r} is set, and the setting is "
            "retired (ADR-0010 decision 5, #655): there is no image override. The tool image "
            "is fixed by the release — stamped into every dockerPull of cwl/*.cwl — and a "
            "tenant changes it by checking out a different tag. Remove GOWE_TOOL_IMAGE from "
            "tenant.env and restart."
        )


def _registered_cwl_paths() -> list[tuple[str, str]]:
    """``(setting name, path)`` for the three CWL documents this API registers
    with GoWe — the ingest scatter, graph-extract and restore workflows —
    with the two repo-copy defaults resolved the way their runners do."""
    from ragstack.graph_extract import DEFAULT_CWL as GRAPH_DEFAULT
    from ragstack.restore import DEFAULT_CWL as RESTORE_DEFAULT

    return [
        ("GOWE_WORKFLOW_CWL", settings.gowe_workflow_cwl or ""),
        ("GRAPH_EXTRACT_CWL", settings.graph_extract_cwl or str(GRAPH_DEFAULT)),
        ("COLLECTION_RESTORE_CWL", settings.collection_restore_cwl or str(RESTORE_DEFAULT)),
    ]


def _verify_tool_images_at_boot() -> None:
    """The identity check (ADR-0010 decision 7, #655 step 4), at boot.

    GoWe resolves a ``dockerPull`` as ``<image-dir>/<name>`` at task time and
    never checks ``dockerImageId``, so this is the ONLY place the image behind
    a stamped name is held to the build the release stamped. Every CWL this
    API registers goes through :func:`ragstack.tool_image.verify_cwl_file` —
    the same call ``ragstack-ctl gowe render`` makes, so the boot and the ctl
    cannot disagree — against ``GOWE_IMAGE_DIRS``, and the verdict's ``state``
    decides: ``problem`` REFUSES the boot (the image, the path tried and each
    finding are named; a document naming more than one image is a problem
    too); ``unstamped`` (the bare ``ragstack-worker.sif``) is nothing to
    verify, at info; ``unchecked`` (a STAMPED name with ``GOWE_IMAGE_DIRS``
    unset — an image is named and nothing would verify it) also REFUSES, with
    a message naming exactly what to set (#673 F3: it used to warn and boot,
    which let a misconfigured tenant run unverified bytes under a stamped
    name).
    Only when ``INGEST_BACKEND=gowe`` — a local backend registers nothing.
    The sha256 and the labels are cached per image file, so three registrars
    naming one image cost one hash and one inspect; the committed receipt is
    compared per CWL (each lives beside its own ``tool-image.receipt.json``).
    """
    from ragstack.tool_image import parse_image_dirs, verify_cwl_file

    if (settings.ingest_backend or "local").lower() != "gowe":
        return
    dirs = parse_image_dirs(settings.gowe_image_dirs)
    # Identical findings from several registrars naming one image are
    # reported once, with every setting that led there.
    failures: dict[str, list[str]] = {}
    unchecked: list[str] = []
    for setting_name, path in _registered_cwl_paths():
        if not path:
            continue  # make_ingest_backend refuses a missing GOWE_WORKFLOW_CWL itself
        cwl_path = Path(path).expanduser()
        try:
            record = verify_cwl_file(cwl_path, dirs)
        except OSError as e:
            # The registrar that owns the path refuses (ingest) or 503s
            # (graph/restore) on its own; the identity check has no text to read.
            log.warning("tool image check: %s=%r unreadable (%s); skipped", setting_name, path, e)
            continue
        verdict = record["verdict"]
        name = record["tool_image"] or "(no single image)"
        state = verdict["state"]
        if state == "unstamped":
            log.info("tool image check: %s names %s — unstamped tree, identity check skipped",
                     setting_name, name)
            continue
        if state == "unchecked":
            unchecked.append(f"{setting_name}={cwl_path} names stamped image {name}")
            continue
        for w in verdict["warnings"]:
            log.warning("tool image check: %s: %s", name, w)
        if verdict["problems"]:
            where = verdict["path"] or (
                "not found in " + ", ".join(verdict["dirs"]) if verdict["dirs"] else "no store dirs"
            )
            summary = "\n".join(
                [f"{name}: {state} ({where})"]
                + [f"  problem: {p}" for p in verdict["problems"]]
                + [f"  warning: {w}" for w in verdict["warnings"]]
            )
            failures.setdefault(summary, []).append(f"{setting_name}={cwl_path}")
        else:
            log.info("tool image check: %s (%s) verified at %s: sha256 ok, labels %s",
                     name, setting_name, verdict["path"],
                     "ok" if verdict["labels_ok"] else "not checked")
    if failures:
        raise RuntimeError(
            "tool image identity check FAILED (ADR-0010 decision 7, #655): the image a "
            "registered workflow names is not the build its receipt describes, so the engine "
            "would run unverified bytes under a stamped name. Refusing to boot.\n"
            + "\n".join(", ".join(sources) + "\n" + summary for summary, sources in failures.items())
            + "\nFix the store (copy the image AND its receipt from the build), or check out "
            "the release whose CWL names the image that is there."
        )
    if unchecked:
        raise RuntimeError(
            "tool image identity check NOT RUN (ADR-0010 decision 7, #655): not verified: "
            "GOWE_IMAGE_DIRS unset. A registered workflow names a stamped tools image and "
            "nothing would verify the bytes behind that name. Refusing to boot.\n"
            + "\n".join(unchecked)
            + "\nSet GOWE_IMAGE_DIRS=<the dir the tenant's workers resolve --image-dir against> "
            "in the tenant's tenant.env (comma-separated when there is more than one: the shared "
            "release store and/or the worker group's own dir), then restart the tenant."
        )


def _validate_production_settings() -> None:
    """Refuse to start in production without the security-critical settings.

    Without auth, the data API is open; without an ingest_root, request.source
    would be an unconfined arbitrary-file read — which is why ``POST /v1/ingest``
    is gated at request time (503) on every configuration, keyed or keyless. Here
    we only validate the *shape* of a configured root, and additionally require
    one to be present when durability (the production marker) is required.
    """
    _validate_ingest_root()
    # A typo in INGEST_WORKER_UNSUPPORTED_METHODS must stop the BOOT, not 500 on
    # the first user's create (#609). The setting is a safety guard, and a guard
    # whose value is a misspelling refuses nothing while looking exactly like one
    # that works — so an operator who mistypes it during a rollout would believe
    # semantic was still blocked while every submission sailed through to a worker
    # image that cannot run it. Loud, immediate, and before any traffic.
    parse_unsupported_methods(settings.ingest_worker_unsupported_methods)
    _refuse_retired_tool_image_override()
    _verify_tool_images_at_boot()
    _warn_on_doi_enrichment_settings()
    if not settings.require_durable_backends:
        return
    missing = []
    if not settings.api_keys:
        missing.append("api_keys")
    if not settings.ingest_root:
        missing.append("ingest_root")
    if missing:
        raise RuntimeError(
            "require_durable_backends is set but these production settings are "
            f"unset: {', '.join(missing)}"
        )
    # The ACL database (users + shares) must survive a restart in production —
    # an in-memory store loses every owner row and share on the next boot, which
    # would silently re-open (via backfill) or lock out (no owners) every
    # collection. The user_store_* triple governs both tables (issue #243).
    if (settings.user_store_backend or "memory").lower() == "memory":
        raise RuntimeError(
            "require_durable_backends is set but user_store_backend='memory'; the "
            "ACL database (users + shares) must be durable — set USER_STORE_BACKEND "
            "to 'sqlite' or 'postgres'."
        )
    # The COLLECTION registry must be durable too, and for a second reason beyond
    # losing collections on restart: MAX_COLLECTIONS is enforced as an atomic
    # reservation against that registry (#286). A json store with nowhere to
    # write cannot hold a reservation, so the cap silently degrades to a
    # per-process count of the in-memory registry — blind to sibling workers, to
    # the bulk CLI, and to the concurrent creates it exists to bound. That
    # degradation is invisible except in a per-create log line, so refuse it here.
    if (settings.collection_store_backend or "json").lower() == "json" and not (
        settings.collections_file or settings.collections_json
    ):
        raise RuntimeError(
            "require_durable_backends is set but collection_store_backend='json' "
            "with no COLLECTIONS_FILE: created collections are lost on restart, and "
            "MAX_COLLECTIONS degrades to a per-process count instead of an atomic "
            "reservation. Set COLLECTIONS_FILE, or COLLECTION_STORE_BACKEND="
            "'sqlite'|'postgres'."
        )
    # A RELATIVE sqlite path resolves against the process working directory, so two
    # servers launched from the same checkout silently SHARE a registry / ACL / job
    # database no matter what their env says — observed live: a demo server's
    # collection registry landed in the repo tree and seeded another tenant's ACL
    # database with a foreign collection. In production the path must be absolute.
    #
    # Only checked for stores actually selected as sqlite; postgres carries its
    # location in the DSN, and memory is already refused above.
    _relative = [
        (name, path)
        for name, backend, path in (
            ("COLLECTION_STORE_PATH", settings.collection_store_backend,
             settings.collection_store_path),
            ("USER_STORE_PATH", settings.user_store_backend, settings.user_store_path),
            ("JOB_STORE_PATH", settings.job_store_backend, settings.job_store_path),
        )
        if (backend or "").lower() == "sqlite" and not os.path.isabs(path or "")
    ]
    if _relative:
        raise RuntimeError(
            "require_durable_backends is set but these sqlite store paths are "
            "RELATIVE, so they resolve against the working directory and two "
            "servers started from one checkout would share them: "
            + ", ".join(f"{n}={v!r}" for n, v in _relative)
            + ". Set an absolute path per tenant (see ADR-0005)."
        )

    # Fail closed on a partial tenant map: if any key→tenant mapping is set, every
    # configured key must be mapped. Otherwise an unmapped key silently collapses
    # into the shared "default" tenant and loses isolation. (Keys are not logged.)
    if settings.api_key_tenants:
        unmapped = sum(1 for k in settings.api_keys if k not in settings.api_key_tenants)
        if unmapped:
            raise RuntimeError(
                f"api_key_tenants is set but {unmapped} configured api_key(s) have no "
                "tenant mapping; map every key (unmapped keys would share the "
                "'default' tenant and break isolation)"
            )


def _restore_store_urls(rec: Any) -> dict[str, str]:
    """Where a restore of ``rec`` writes, on both legs (#442): the instances the
    API itself reads that collection from. Keyed exactly as the ingest path
    keys them (``documents._gowe_inputs``) — the physical Qdrant collection and
    the physical ES index, never the registry id. Reads ``settings`` at call
    time, so a route is honoured as configured when the restore is submitted."""
    return {
        "qdrant_url": _qdrant_url_for(rec.spec.collection),
        "es_url": _es_url_for(rec.spec.es_index()),
    }


def _build_lifecycle_gate(store: CollectionStore, http: httpx.AsyncClient) -> LifecycleGate:
    """The collection lifecycle gate (#358): registry-state enforcement on the
    resolution path, the batched last-accessed tracker, and the restorer.

    The restorer submits ``restore-collection`` AS THE USER: one tokenless
    GoWe client over the app's shared http client, the caller's token passed
    per call (no server identity, no token retained — the #203 ingest shape),
    and the owner's version directories listed through the Workspace client
    with the same token.
    The store URLs are resolved per record (:func:`_restore_store_urls`,
    #442); other extra static workflow inputs come from
    ``collection_restore_inputs_json``, which may not set the store URLs.
    """
    from ragstack.collection_store import AccessTracker
    from ragstack.ingestion.gowe_client import GoWeClient
    from ragstack.restore import STORE_URL_INPUTS, CollectionRestorer
    from ragstack.workspace import WorkspaceClient

    # A malformed blob refuses the boot, as GOWE_WORKFLOW_INPUTS_JSON does: a
    # restore built from half the operator's intent is not a safe default.
    try:
        extra = json.loads(settings.collection_restore_inputs_json or "{}")
    except json.JSONDecodeError as e:
        raise ValueError(f"collection_restore_inputs_json is not valid JSON: {e}") from e
    if not isinstance(extra, dict):
        raise ValueError("collection_restore_inputs_json must be a JSON object")
    # #442: the store targets are per COLLECTION, not per deployment. They are
    # resolved for each record inside `CollectionRestorer.inputs_for` through
    # the same `store_routing` functions the ingest path uses (so
    # `qdrant_collection_routes` / `es_collection_routes` are honoured on both
    # legs) and applied over these static inputs. A blob key could therefore
    # never steer a write — refuse it at boot rather than leave inert config an
    # operator believes is live (the GOWE_WORKFLOW_INPUTS_JSON rule, #407).
    reserved = sorted(k for k in STORE_URL_INPUTS if k in extra)
    if reserved:
        raise ValueError(
            f"collection_restore_inputs_json may not set {', '.join(reserved)}: restore "
            "store targets are resolved per collection from the QDRANT_URL / "
            "ELASTICSEARCH_URL settings (and QDRANT_COLLECTION_ROUTES / "
            "ES_COLLECTION_ROUTES), exactly as for ingest. Remove them from "
            "COLLECTION_RESTORE_INPUTS_JSON; the blob remains for other worker-side "
            "inputs."
        )
    static_inputs: dict[str, Any] = dict(extra)
    # Which registry the replay resolves `collection_id` against (#563). Same
    # reasoning as the ingest path: a NAME, never coordinates, and only when
    # this deployment has adopted the convention.
    if settings.collection_registry_name:
        static_inputs["registry"] = settings.collection_registry_name
    workspace = WorkspaceClient(
        settings.workspace_url, http, timeout=settings.workspace_timeout
    )
    tracker = AccessTracker(store, flush_seconds=settings.collection_access_flush_seconds)
    gate = LifecycleGate(
        store,
        tracker=tracker,
        cache_seconds=settings.collection_state_cache_seconds,
        retry_after=settings.collection_restore_retry_after,
        restore_timeout=settings.collection_restore_timeout,
    )
    gate.restorer = CollectionRestorer(
        store,
        workspace=workspace,
        gowe=GoWeClient(settings.gowe_url, token="", http=http),
        cwl_path=settings.collection_restore_cwl,
        workflow_name=settings.collection_restore_workflow_name,
        static_inputs=static_inputs,
        store_urls=_restore_store_urls,
        worker_group=settings.gowe_worker_group,
        poll_interval=settings.collection_restore_poll_interval,
        timeout=settings.collection_restore_timeout,
        on_change=gate.invalidate,
    )
    return gate


def _build_graph_extract_runner(
    job_store: Any, store: CollectionStore, http: httpx.AsyncClient,
    on_change: Any = None,
) -> Any:
    """The graph-extraction runner (#350): submits ``graph-extract`` AS THE
    USER over the app's shared http client (a tokenless GoWe client, the
    caller's token per call — the restorer's shape) and watches it to
    delivery. Static workflow inputs: the LLM endpoint/model and the graph
    store URI as the WORKER sees them (``llm_endpoint`` / ``llm_model`` /
    ``neo4j_uri``, overridable through ``graph_extract_inputs_json``)."""
    from ragstack.graph_extract import GraphExtractRunner
    from ragstack.ingestion.gowe_client import GoWeClient
    from ragstack.workspace import WorkspaceClient

    try:
        extra = json.loads(settings.graph_extract_inputs_json or "{}")
        if not isinstance(extra, dict):
            raise ValueError("not a JSON object")
    except ValueError as e:
        log.warning("graph_extract_inputs_json is invalid (%s); ignoring", e)
        extra = {}
    static_inputs = {
        "llm_endpoint": settings.llm_endpoint,
        "llm_model": settings.llm_model,
        "neo4j_uri": settings.neo4j_uri,
        "graph_backend": settings.graph_backend if settings.graph_backend in ("neo4j", "memory")
        else "neo4j",
        "max_triples_per_chunk": settings.kg_extraction_max_triples_per_chunk,
        "max_failed_fraction": settings.graph_extraction_max_failed_fraction,
        **extra,
    }
    # The load leg resolves `collection_id` through the registry too (#563).
    if settings.collection_registry_name:
        static_inputs["registry"] = settings.collection_registry_name
    return GraphExtractRunner(
        job_store, store,
        workspace=WorkspaceClient(settings.workspace_url, http, timeout=settings.workspace_timeout),
        gowe=GoWeClient(settings.gowe_url, token="", http=http),
        cwl_path=settings.graph_extract_cwl,
        workflow_name=settings.graph_extract_workflow_name,
        static_inputs=static_inputs,
        worker_group=settings.gowe_worker_group,
        poll_interval=settings.gowe_poll_interval,
        timeout=settings.gowe_timeout,
        output_wait_timeout=settings.gowe_output_wait_timeout,
        concurrency=settings.graph_extract_concurrency,
        max_triples=settings.graph_max_triples_per_collection,
        on_change=on_change,
    )


#: How long shutdown waits for the fire-and-forget `/v1/version` warm-up to
#: notice it has been cancelled. It cannot be interrupted mid-`git` (see the
#: `finally` below), and each of its at most three subprocesses is capped at
#: ``version.GIT_TIMEOUT_S``; this is the bound on how long a warm-up nobody
#: wants may delay a shutdown.
VERSION_WARMUP_DRAIN_S = 2.0


#: Wide enough that no in-flight row is "stale" for the interruption sweep.
_SWEEP_HORIZON = timedelta(days=36500)


async def interrupted_gowe_ingest_collections(job_store: Any, cfg: Any) -> set[str]:
    """Registry ids of the INGEST jobs the startup sweep is about to fail, when
    this deployment ingests through GoWe — read BEFORE the sweep (#632).

    A process killed outright (SIGKILL, OOM) runs no handler, so a GoWe run it
    had submitted is still writing to the stores with nothing flagged. Those
    collections are flagged ``archive_pending`` at startup. Graph-extraction
    jobs write no Qdrant/ES chunks and are left out. A job that died before
    its submit is flagged too (it cannot be told apart): a conservative false
    positive that costs the collection its evictability, never data."""
    if getattr(cfg, "ingest_backend", "local") != "gowe":
        return set()
    if not getattr(job_store, "sweeps_interrupted", True):
        # Postgres (#7): nothing is swept, its in-flight rows may be live jobs
        # of sibling workers — and reading them would open the pool at boot.
        return set()
    out: set[str] = set()
    for cid in await job_store.active_collection_ids(stale_after=_SWEEP_HORIZON):
        if await job_store.active_for_collection(cid, stale_after=_SWEEP_HORIZON,
                                                 kind=KIND_INGEST):
            out.add(cid)
    return out


async def flag_interrupted_collections(collection_store: Any, ids: set[str]) -> bool:
    """Flag each of ``ids`` ``archive_pending``. Returns True when every write
    succeeded (an id the registry no longer has counts as done: there is no row
    to protect). A failed write is logged, never raised — startup must not die
    on it — and the caller must then NOT sweep the jobs, or the flag is lost."""
    ok = True
    for cid in sorted(ids):
        try:
            if await collection_store.set_archive_pending(cid, True):
                log.warning("collection %r: an interrupted GoWe ingest may have written; "
                            "flagged archive_pending", cid)
        except Exception:  # noqa: BLE001
            ok = False
            log.warning("collection %r: could not flag archive_pending", cid, exc_info=True)
    return ok


@asynccontextmanager
async def lifespan(app: FastAPI):
    """Construct singletons at startup; tear them down at shutdown."""
    _validate_production_settings()
    # Same hazard OUTSIDE production, where the guard above does not run: the
    # documented local recipe starts uvicorn from the repo checkout, so a relative
    # sqlite path lands in the source tree and a second server started the same way
    # silently shares it. Only ONE side of a collision has to be unguarded, which is
    # how the observed cross-tenant seeding happened. Warn rather than refuse — dev
    # convenience is the point of the relative default.
    if not settings.require_durable_backends:
        for _name, _backend, _path in (
            ("COLLECTION_STORE_PATH", settings.collection_store_backend,
             settings.collection_store_path),
            ("USER_STORE_PATH", settings.user_store_backend, settings.user_store_path),
            ("JOB_STORE_PATH", settings.job_store_backend, settings.job_store_path),
        ):
            if (_backend or "").lower() == "sqlite" and not os.path.isabs(_path or ""):
                log.warning(
                    "%s=%r is RELATIVE — it resolves against the working directory "
                    "(%s), so another server started from here shares this database. "
                    "Set an absolute path.",
                    _name, _path, os.getcwd(),
                )
    # Fail fast on a misconfigured RBAC setup (unknown default_role / api_key_roles)
    # rather than silently 403-ing affected callers at runtime.
    from ragstack.api.security import (
        validate_admin_role_cache_settings,
        validate_admin_subjects_settings,
        validate_rate_limit_settings,
        validate_role_settings,
        validate_service_account_settings,
    )

    validate_role_settings()
    # Not a hard failure like the checks above — default_role=admin plus a
    # configured rate_limit_*_per_hour is a valid (if unusual) deployment
    # shape, just one where the limiter quietly does nothing (issue #87: admin
    # is exempt from the bucket).
    validate_rate_limit_settings()
    # The bearer admin allowlist lives in the same vocabulary and the same
    # namespace rules, and it is the break-glass path: an entry that can never
    # match (colon-free, padded, reserved) is an operator who believes they have
    # an admin and does not. Must fail before any request is served. Its cache
    # TTL is the DEMOTION lag, so it is capped just like the disabled check's.
    validate_admin_subjects_settings()
    validate_admin_role_cache_settings()
    # And the one runtime revocation lever there is (#258): its cache TTL is the
    # revocation lag, so it is capped at startup exactly like the identity
    # cache's — an uncapped value silently keeps a leaked key working.
    validate_service_account_settings()
    # Same idea for the identity layer: an unknown provider name, an empty
    # BV-BRC issuer allowlist or an OIDC client with no pinned `aud` are all
    # silent-and-permanent failures (the last one being a silent *acceptance*).
    from ragstack.identity import validate_identity_settings

    validate_identity_settings()
    # And the user-profile store (ADR-0004): a typo'd backend would silently
    # record users in memory and lose them on restart.
    from ragstack.user_store import validate_user_store_settings

    validate_user_store_settings()
    # Warm the build-identity cache (`GET /v1/version`, ADR-0007) OFF the event
    # loop AND off the startup path: it shells out to `git` once per process,
    # and the control plane polls that endpoint right after a restart — exactly
    # when the cache is cold.
    #
    # `await asyncio.to_thread(...)` did not do what its comment claimed. It
    # kept the subprocesses off the event loop but still made startup WAIT for
    # them — up to three bounded `git` runs (2 s each) before the next line, on
    # a host where the worktree is on NFS. Nothing is waiting on a warm-up, by
    # definition, so it becomes a task and startup carries on. The reference is
    # kept (the loop holds only a weak one, so a bare `create_task(...)` result
    # can be garbage-collected mid-flight) and the task is cancelled in the
    # `finally` below, so a shutdown during startup leaves nothing pending.
    #
    # `warm_cache()` rather than `version_info()`: a warm-up must not arm the
    # 60 s failure back-off. Losing one race with a cold page cache would
    # otherwise hand the first real request a minute of guaranteed nulls that
    # nobody asked for (see version.py).
    from ragstack.version import warm_cache

    async def _warm_version_cache() -> None:
        try:
            await asyncio.to_thread(warm_cache)
        except asyncio.CancelledError:
            raise
        except Exception:  # pragma: no cover — defensive; warm_cache never raises
            log.debug("version cache warm-up failed", exc_info=True)

    version_warmup: asyncio.Task[None] = asyncio.create_task(
        _warm_version_cache(), name="version-cache-warmup"
    )
    http_client = httpx.AsyncClient(timeout=120.0)
    embedder = _build_embedder(http_client)
    vector_store = _build_vector_store()
    _warn_quantization_config()
    text_index = _build_text_index()
    _log_glossary_config()
    graph_store = _build_graph_store()
    # Resolved up front (not just where the registry is built) because the default
    # pipeline and retriever below need it to scope the shared graph store: the
    # "default" collection is a collection like any other on the graph axis (#209).
    default_collection = _derived_collection_name()

    # Qdrant: make sure the collection exists at startup so the first request doesn't race.
    if hasattr(vector_store, "ensure_collection"):
        try:
            await vector_store.ensure_collection()
            log.info(
                "qdrant collection ready: %s (vector_size=%d, search_hnsw_ef=%s, "
                "search_quantization_rescore=%s, search_quantization_oversampling=%s)",
                getattr(
                    vector_store,
                    "_collection",
                    settings.qdrant_collection_explicit or settings.qdrant_collection,
                ),
                settings.embedding_model_dim,
                # None = no search params sent; Qdrant's own default applies.
                settings.qdrant_search_hnsw_ef or "qdrant-default",
                # None = not sent (#1078); Qdrant ignores both on a collection
                # without quantized vectors.
                "unset"
                if settings.qdrant_search_quantization_rescore is None
                else settings.qdrant_search_quantization_rescore,
                settings.qdrant_search_quantization_oversampling or "unset",
            )
        except VectorDimMismatch:
            # Fatal misconfiguration — refuse to start rather than write mixed
            # vectors into the wrong collection.
            raise
        except Exception as e:
            # Readiness gate: in production, refuse to start (and thus accept
            # ingests we can't persist) if the durable store isn't reachable.
            if settings.require_durable_backends:
                raise
            log.warning("qdrant ensure_collection failed: %s", e)

    # Neo4j: create the entity uniqueness constraint at startup; same readiness
    # gate as Qdrant/Elasticsearch (fatal under require_durable_backends).
    if graph_store is not None and hasattr(graph_store, "ensure_schema"):
        try:
            await graph_store.ensure_schema()
            log.info("neo4j graph schema ready")
        except Exception as e:
            if settings.require_durable_backends:
                raise
            log.warning("neo4j ensure_schema failed: %s", e)

    # Elasticsearch: create the index at startup; same readiness gate as Qdrant.
    if hasattr(text_index, "ensure_index"):
        try:
            await text_index.ensure_index()
            log.info("elasticsearch index ready: %s", _es_index_name())
        except Exception as e:
            if settings.require_durable_backends:
                raise
            log.warning("elasticsearch ensure_index failed: %s", e)

    # One LLM client, shared by answer generation, the query rewriters, and the
    # knowledge-graph extractor. Built before the pipeline so the (optional)
    # extractor can be wired into ingestion.
    llm = _build_llm(http_client)
    kg_extractor = _build_kg_extractor(llm)

    chunker, embed_bridge = _build_chunker()
    doi_enricher = _build_doi_enricher(http_client)
    pipeline = IngestionPipeline(
        loader=default_loader_registry(
            ingest_root=settings.ingest_root or None,
            max_bytes=settings.max_document_bytes,
            profile=resolve_profile(settings.publisher_profile),
        ),
        chunker=chunker,
        embedder=embedder,
        vector_store=vector_store,
        text_index=text_index,
        graph_store=graph_store,
        kg_extractor=kg_extractor,
        collection=default_collection,
        doi_enricher=doi_enricher,
        boilerplate_filter=_build_boilerplate_filter(),
        glossary_attacher=_build_glossary_attacher(),
        # #828: STRUCTURE_METADATA (payload only; "on" exactly, else off).
        structure_metadata=structure_metadata_enabled(settings.structure_metadata),
    )
    _warn_missing_structure_backend()
    warn_ignored_sidecar_extra_body()

    job_store = make_job_store(
        settings.job_store_backend, settings.job_store_path, settings.postgres_dsn
    )
    # The grading store (docs/plans/grading-ui.md phase 2) — same backend switch,
    # built here so the router never constructs one per request. Nothing sweeps
    # it at startup: a batch has no in-flight worker to reap, and a half-finished
    # read is exactly the state a restart must preserve.
    grading_store = make_grading_store(
        settings.grading_store_backend,
        settings.grading_store_path,
        settings.postgres_dsn,
    )
    # Ingestion runs as in-process background tasks, so any job left non-terminal
    # in a durable store belongs to a worker that died with the previous process.
    # Mark them failed at startup rather than leaving them stuck "running" forever.
    # Each store decides whether the sweep is safe: the multi-process Postgres
    # store no-ops it (an unscoped sweep would reap sibling workers' live jobs).
    #
    # #632: the collections of interrupted GoWe ingests are flagged
    # archive_pending FIRST, so a crash anywhere later in this boot leaves the
    # flags written — while the jobs are still in flight, the next boot finds
    # them again (flagging twice is harmless). That needs the registry here.
    #
    # The durable collection registry. Defaults to the JSON-file backend, i.e.
    # exactly the shipped `collections_file` behaviour; sqlite/postgres are seeded
    # once from that file so switching backends needs no hand-transcription.
    collection_store = make_collection_store(settings)
    await seed_from_json(collection_store, settings)
    app.state.collection_store = collection_store
    flagged = await flag_interrupted_collections(
        collection_store, await interrupted_gowe_ingest_collections(job_store, settings)
    )
    if flagged:
        interrupted = await job_store.fail_interrupted()
    else:
        # Sweeping now would fail the jobs with their collections unflagged, and
        # the next boot would find nothing in flight to flag: keep them running.
        interrupted = 0
        log.warning(
            "interrupted GoWe ingest job(s) left running at startup: an "
            "archive_pending write failed; the next boot re-flags and sweeps them"
        )
    if interrupted:
        log.warning(
            "marked %d interrupted ingest job(s) as failed at startup", interrupted
        )

    tenant_quota = TenantQuota(settings.tenant_max_concurrency)
    if 0 < settings.embedding_max_concurrency <= settings.tenant_max_concurrency:
        log.warning(
            "tenant_max_concurrency (%d) >= embedding_max_concurrency (%d): the "
            "per-tenant quota won't isolate tenants on the shared embedder pool; "
            "set it lower for real fairness.",
            settings.tenant_max_concurrency,
            settings.embedding_max_concurrency,
        )
    # Select the distribution backend by config: in-process (local) or GoWe.
    # The GoWe client shares the app's http_client (deps owns its lifecycle).
    ingest_backend = make_ingest_backend(settings, http=http_client)
    log.info("ingest backend: %s", type(ingest_backend).__name__)
    ingestor = ShardedIngestor(
        pipeline,
        ingest_backend,
        shard_size=settings.ingest_shard_size,
        job_store=job_store,
        quota=tenant_quota,
    )

    # Hybrid retrieval: fuse dense (vector) + BM25 (text) + optional graph context
    # via RRF. With the in-memory text index the BM25 leg still works (Jaccard),
    # but it's the Elasticsearch backend that makes it real; the graph leg is
    # active only when a graph store is configured.
    retriever = _hybrid_retriever(
        vector_store, text_index, embedder,
        graph_store=graph_store, collection=default_collection,
    )

    # Prompt templates (ADR-0008). Loaded and validated HERE, at startup, so a
    # malformed file fails the boot loudly; an empty setting yields {} and the
    # capability simply reads as absent.
    app.state.prompt_templates = load_prompt_templates(settings.prompt_templates_file)
    app.state.http_client = http_client
    app.state.embedder = embedder
    app.state.vector_store = vector_store
    # The process-lifetime bank of in-memory vector stores, one per physical
    # collection name (#392). Seeded with the settings-derived store under its
    # own name so a spec claiming the default's stores serves the same object,
    # exactly as two Qdrant clients on one collection name would. Consulted by
    # `_vector_store_for` only under vector_backend=memory; empty otherwise.
    memory_vector_stores: dict[str, InMemoryVectorStore] = {}
    if isinstance(vector_store, InMemoryVectorStore):
        memory_vector_stores[default_collection] = vector_store
    app.state.memory_vector_stores = memory_vector_stores
    app.state.text_index = text_index
    app.state.graph_store = graph_store
    app.state.kg_extractor = kg_extractor
    # Hung off app.state so build_ingestor_for can share the one enricher (and
    # its cache + concurrency budget) across per-collection ingests.
    app.state.doi_enricher = doi_enricher
    app.state.pipeline = pipeline
    app.state.embed_bridge = embed_bridge
    # Per-collection sync embed bridges for semantic chunking on a targeted
    # ingest, built lazily by _embed_bridge_for and closed below at shutdown.
    collection_embed_bridges: dict[str, SyncEmbedBridge] = {}
    app.state.collection_embed_bridges = collection_embed_bridges
    app.state.job_store = job_store
    app.state.grading_store = grading_store
    app.state.ingestor = ingestor
    # The distribution backend by itself (#203): the user ingest path under
    # ingest_backend=gowe drives GoWeBackend.run_submission directly (per-job
    # token + output_destination), bypassing ShardedIngestor.
    app.state.ingest_backend = ingest_backend
    # The BV-BRC Workspace client (#356/#353). Holds no credential — every call
    # takes the caller's token; shares the app's http client.
    app.state.workspace = WorkspaceClient(
        settings.workspace_url, http_client, timeout=settings.workspace_timeout
    )
    app.state.generator = (
        RagGenerator(llm, max_context_chars=settings.llm_max_context_chars)
        if llm is not None
        else None
    )
    app.state.tenant_quota = tenant_quota
    app.state.rate_limiters = build_rate_limiters()
    app.state.retriever = retriever
    app.state.rewriters = _build_rewriters(llm)
    app.state.reranker = _build_reranker(http_client)

    # (The collection registry was built before the job sweep, above.)

    # Collection lifecycle (#358): the gate every collection-scoped read/ingest
    # passes through after authorization (dormant → one restore + 503,
    # restoring → 503, lost → 409), the batched last-accessed tracker, and the
    # restorer that submits `restore-collection` AS THE USER over the app's
    # shared http client. Installed as a module singleton the way the ACL store
    # is, because `enforce_access` has no request handle.
    lifecycle_gate = _build_lifecycle_gate(collection_store, http_client)
    # Restore admission at the active bound (#381): the gate evicts one LRU
    # archived collection, or 503s "at capacity", before it flips a row
    # `dormant → restoring`. Reads app.state per call (registry + job store),
    # so it is wired here, where app.state is the authority; imported lazily
    # because api.eviction imports this module.
    from ragstack.api.eviction import RestoreCapacity

    lifecycle_gate.capacity = RestoreCapacity(app.state)
    set_lifecycle_gate(lifecycle_gate)
    if lifecycle_gate.tracker is not None:
        lifecycle_gate.tracker.start()
    app.state.lifecycle_gate = lifecycle_gate
    # Graph extraction (#350): the runner behind POST /v1/collections/{id}/graph
    # — same engine + Workspace clients, the caller's token per call.
    graph_extract = _build_graph_extract_runner(
        job_store, collection_store, http_client, lifecycle_gate.invalidate
    )
    app.state.graph_extract = graph_extract

    # The user-profile + ACL store (ADR-0004 decisions 1/4-6). ONE object, ONE
    # database: every ACL store also satisfies the UserStore protocol (shares live
    # in the same tenant DB as users), so we build the ACL store here and install
    # it as BOTH the user-store singleton (the auth hook's profile upserts) and the
    # acl-store singleton (the authorization seam). Built here — not lazily on the
    # auth path — so the sqlite backend's synchronous DDL never blocks the request
    # loop.
    from typing import cast

    from ragstack.acl_store import AclStore, reset_acl_store, set_acl_store
    from ragstack.group_store import get_group_store, reset_group_store, set_group_store
    from ragstack.user_store import UserStore, set_user_store

    # ONE store object governs FOUR tables (users + shares + groups +
    # group_members): a GroupStore is-an AclStore is-a UserStore over the same
    # sqlite file / asyncpg pool. Build it once and install it as all three
    # singletons so the group a share names, the membership authz expands, and
    # the profile the auth hook upserts are the same rows in one database — one
    # close(), no drift (issue #245 part 2 / group_store.get_group_store note).
    # The three protocols are declared separately but coincide on the concrete
    # object, so cast to each view for the type checker.
    group_store = get_group_store()
    set_group_store(group_store)
    acl_store = cast(AclStore, group_store)
    set_acl_store(acl_store)
    user_view = cast(UserStore, group_store)
    set_user_store(user_view)
    # Probe the backend NOW and fail startup on error. validate_user_store_settings
    # only catches backend-name typos, and the postgres store creates its pool
    # lazily on first use — so a mistyped/unreachable USER_STORE_DSN would
    # otherwise boot clean while every auth-path profile write fails silently
    # (they are fire-and-forget). This keeps postgres on the same fail-fast
    # footing as sqlite, whose DDL already runs synchronously right here. list_users
    # touches the users table; owner_of exercises the shares table + its indexes.
    await user_view.list_users(limit=1)
    await acl_store.owner_of("__startup_probe__")
    app.state.user_store = acl_store
    app.state.acl_store = acl_store

    # Multi-collection registry: the pinned/derived collection is an entry under
    # its physical name; the store's specs add cross-model / per-chunker entries.
    # `default` is a pointer into it (DEFAULT_COLLECTION_ID), not an entry. With
    # no config this is a one-entry registry (unchanged).
    app.state.collections = await _build_collection_registry(
        http_client,
        graph_store=graph_store,
        default_embedder=embedder,
        default_vector_store=vector_store,
        default_text_index=text_index,
        default_retriever=retriever,
        default_collection=default_collection,
        store=collection_store,
        memory_vector_stores=memory_vector_stores,
    )

    # ACL backfill (issue #243 / ADR-0004 decision 4): reconcile every registry
    # collection's ACL rows. LEGACY collections (spec records no creator) get
    # owner=acl_backfill_owner + public read, so pre-existing corpora stay
    # world-readable exactly as before ownership existed; a collection whose spec
    # records its creator has a lost owner row repaired to that creator and stays
    # private (absence-of-owner alone must never publish anything — fail closed).
    # Idempotent and concurrency-safe (each row keyed on its own history; the
    # partial unique indexes turn a double-grant into a no-op), so it runs on
    # every boot.
    from ragstack.api.access import backfill_collection_owners

    await backfill_collection_owners(
        app.state.collections, acl_store, settings.acl_backfill_owner
    )

    # Runtime model registry (Phase 1): load persisted models + assignments, then
    # apply the hot-swappable assignments over the settings-built defaults so a
    # prior /v1/admin/config/assignments survives restart.
    app.state.model_registry = ModelRegistry.load(
        settings.models_registry_file, allowlist=settings.model_url_allowlist
    )
    for task, model_id in list(app.state.model_registry.assignments.items()):
        entry = app.state.model_registry.get(model_id)
        if entry is None:
            continue
        try:
            apply_assignment(app, task, entry)
            log.info("applied persisted assignment %s -> %s", task, model_id)
        except Exception:
            log.warning("failed to apply assignment %s -> %s", task, model_id, exc_info=True)

    # Best-effort: the sidecar picks its own model from MODEL_NAME, so a mismatched
    # deploy would silently rerank with a different model than config advertises.
    # Probe /health at startup and warn loudly on a mismatch (don't fail — the
    # sidecar may still be warming up).
    if app.state.reranker is not None and settings.reranker_provider == "vllm":
        await _check_vllm_reranker_at_startup(app.state.reranker, http_client)
    elif app.state.reranker is not None:
        try:
            resp = await http_client.get(
                f"{settings.crossencoder_sidecar_url.rstrip('/')}/health", timeout=5.0
            )
            actual = resp.json().get("model")
            if actual and actual != settings.reranker_model:
                log.warning(
                    "reranker model mismatch: sidecar loaded %r but config.reranker_model "
                    "is %r — rerank scores will not reflect the advertised model",
                    actual,
                    settings.reranker_model,
                )
            else:
                log.info("reranker model confirmed: %s", actual)
        except Exception as e:
            log.warning("could not verify reranker model at startup: %s", e)

    # Start the latency rollup (#427 W4): every LATENCY_ROLLUP_SECONDS, one
    # INFO line per (route, collection) carrying n / errors / p50 / p95 / max,
    # so "is p95 creeping toward QDRANT_TIMEOUT?" is answered by grepping the
    # log rather than by adding instrumentation after the next incident.
    # `LATENCY_ROLLUP_SECONDS=0` starts no task at all. Stopped in the `finally`
    # below, beside the other thing this issue started.
    from ragstack.observability import histogram as _latency

    if _latency.start_rollup():
        log.info(
            "latency rollup every %ss", settings.latency_rollup_seconds
        )

    try:
        yield
    finally:
        # The version warm-up is fire-and-forget, so shutdown is where it is
        # collected: a process that comes up and goes down inside two seconds
        # (a failed readiness gate, a systemd restart loop) must not leave a
        # pending task behind for the loop to complain about.
        version_warmup.cancel()
        # `asyncio.to_thread` cannot interrupt a thread that is already running,
        # so the cancellation lands only once the (bounded — GIT_TIMEOUT_S each)
        # git calls return. Wait briefly so the common case is collected
        # cleanly, then stop waiting: shutdown must not be held up by a warm-up
        # nobody is waiting on in the first place.
        with suppress(asyncio.CancelledError, TimeoutError):
            await asyncio.wait_for(version_warmup, timeout=VERSION_WARMUP_DRAIN_S)
        # Stop the latency rollup before anything it might describe is torn
        # down. Cancels and awaits, so no pending task survives into shutdown.
        await _latency.stop_rollup()
        # Disarm any pending log-level auto-revert (#427). A `call_later` timer
        # handle cannot keep the loop alive and is dropped when the loop closes,
        # so this is not load-bearing for a clean shutdown — but whatever starts
        # background work stops it here (see the tracker below), and the process
        # restarting reverts the level anyway, so a timer firing mid-teardown
        # would only write a confusing audit line. Sync, and never raises.
        from ragstack.observability import log_control

        log_control.cancel_pending_revert()
        # Lifecycle first, while the http client and the registry are still
        # open: in-flight restore submissions/watchers finish (or are logged),
        # and the last-accessed dirty set is flushed in ONE write.
        try:
            await lifecycle_gate.drain()
            if lifecycle_gate.tracker is not None:
                await lifecycle_gate.tracker.stop()
        except Exception:  # noqa: BLE001 — shutdown must not raise
            log.warning("lifecycle gate shutdown failed", exc_info=True)
        reset_lifecycle_gate()
        try:
            await graph_extract.drain()
        except Exception:  # noqa: BLE001 — shutdown must not raise
            log.warning("graph-extract runner shutdown failed", exc_info=True)
        await http_client.aclose()
        # Release the job store's resources (PostgresJobStore's asyncpg pool;
        # a no-op for the in-memory / sqlite stores).
        await job_store.close()
        # Same for the grading store (only the postgres backend holds a pool).
        await grading_store.close()
        # Same for the collection store (only the postgres backend holds a pool).
        await collection_store.close()
        # And the ACL/user store (one object) — but FIRST drain any in-flight
        # fire-and-forget profile upserts: one that outlived its request would
        # otherwise run against a closed store, or rebuild a fresh one via
        # get_user_store()/get_acl_store() after the reset below (an asyncpg pool
        # nobody ever closes). Then reset BOTH module singletons so nothing
        # resolves a closed store after shutdown (tests re-enter the lifespan).
        from ragstack.api.security import (
            drain_profile_upserts,
            reset_disabled_cache,
            reset_role_cache,
        )
        from ragstack.user_store import reset_user_store

        await drain_profile_upserts()
        await acl_store.close()
        reset_user_store()
        # The auth path memoizes "is this subject a disabled service account?"
        # against the store we just closed (#258). Drop it with the singleton so
        # a re-entered lifespan (tests) starts from the new store's answers.
        reset_disabled_cache()
        # Same for "does this subject's row say admin?" — a verdict memoized
        # against a closed store must not decide a re-entered lifespan's first
        # request.
        reset_role_cache()
        reset_acl_store()
        reset_group_store()
        # Close the ES client if the text index holds one.
        if hasattr(text_index, "close"):
            await text_index.close()
        # Close the Neo4j driver if the graph store holds one.
        if graph_store is not None and hasattr(graph_store, "close"):
            await graph_store.close()
        # Stop the semantic chunker's background embed loop, if any — the default
        # pipeline's, plus one per collection that ran a semantic targeted ingest.
        if embed_bridge is not None:
            embed_bridge.close()
        for cid, b in list(collection_embed_bridges.items()):
            try:
                b.close()
            except Exception:  # noqa: BLE001 — shutdown must not raise
                log.warning("collection %r: embed bridge close failed", cid, exc_info=True)
        collection_embed_bridges.clear()


def get_pipeline(request: Request) -> IngestionPipeline:
    return request.app.state.pipeline


def get_vector_store(request: Request):
    return request.app.state.vector_store


def get_text_index(request: Request):
    return request.app.state.text_index


def get_graph_store(request: Request):
    """The configured GraphStore, or ``None`` when graph support is disabled."""
    return request.app.state.graph_store


def get_kg_extractor(request: Request):
    """The configured KGExtractor, or ``None`` when KG extraction is disabled."""
    return request.app.state.kg_extractor


def get_embedder(request: Request):
    return request.app.state.embedder


def get_prompt_templates(request: Request) -> dict[str, Any]:
    """This tenant's templates by id, or {} when none are configured.

    Falls back to {} rather than raising when the app was assembled without a
    lifespan (tests mount routers directly), matching how the other optional
    state accessors behave.
    """
    return getattr(request.app.state, "prompt_templates", {})


def get_generator(request: Request):
    return request.app.state.generator


def get_retriever(request: Request):
    return request.app.state.retriever


def get_collections(request: Request) -> CollectionRegistry:
    return request.app.state.collections


def get_collection_store(request: Request) -> CollectionStore:
    """The durable registry behind ``app.state.collections``. Falls back to the
    JSON-file backend when the app was assembled without a lifespan (duck-typed
    ``app.state`` in tests), so the create/delete paths always have a store."""
    store = getattr(request.app.state, "collection_store", None)
    if store is None:
        return JsonFileCollectionStore(settings)
    return store


def get_ingest_backend(request: Request) -> IngestBackend | None:
    """The configured distribution backend (``None`` when the app was assembled
    without a lifespan and nothing installed one — the gowe ingest path then
    reports 503 rather than guessing)."""
    return getattr(request.app.state, "ingest_backend", None)


def get_workspace(request: Request) -> WorkspaceClient:
    """The Workspace client; built lazily over ``app.state.http_client`` when the
    lifespan did not run (duck-typed ``app.state`` in tests)."""
    ws = getattr(request.app.state, "workspace", None)
    if ws is None:
        ws = WorkspaceClient(
            settings.workspace_url, request.app.state.http_client,
            timeout=settings.workspace_timeout,
        )
        request.app.state.workspace = ws
    return ws


def get_model_registry(request: Request) -> ModelRegistry:
    return request.app.state.model_registry


async def _check_vllm_reranker_at_startup(reranker: Any, http: httpx.AsyncClient) -> None:
    """Startup check for ``RERANKER_PROVIDER=vllm``. Never fatal.

    One readiness call to the primary (``VllmReranker.ready``: is the model
    RUNNING behind the router) and one log line saying so; then — when the
    chain has the sidecar fallback — the sidecar's ``/health`` model compared
    with ``RERANKER_FALLBACK_MODEL``, as the sidecar provider's check does
    with ``RERANKER_MODEL``. A persisted registry assignment may have replaced
    the chain already; whatever is wired is what gets checked."""
    primary = getattr(reranker, "primary", reranker)
    ready = getattr(primary, "ready", None)
    if callable(ready):
        try:
            result = await ready()
            log.info(
                "reranker primary %s: %s @ %s%s",
                "ready" if result.ready else "not ready",
                getattr(primary, "model", "?"),
                getattr(primary, "base_url", "?"),
                "" if result.ready else f" ({result.detail})",
            )
        except Exception as e:  # ready() does not raise; belt and braces
            log.warning("could not check the reranker primary at startup: %s", e)
    fallback = getattr(reranker, "fallback", None)
    base = getattr(fallback, "base_url", None)
    if fallback is None or not base:
        return
    try:
        resp = await http.get(f"{base.rstrip('/')}/health", timeout=5.0)
        actual = resp.json().get("model")
        if actual and actual != settings.reranker_fallback_model:
            log.warning(
                "reranker fallback model mismatch: sidecar loaded %r but "
                "RERANKER_FALLBACK_MODEL is %r — fallback scores will not reflect the "
                "advertised model",
                actual,
                settings.reranker_fallback_model,
            )
        else:
            log.info("reranker fallback model confirmed: %s", actual)
    except Exception as e:
        log.warning("could not verify the reranker fallback model at startup: %s", e)


def get_http_client(request: Request) -> httpx.AsyncClient:
    return request.app.state.http_client


def get_rewriters(request: Request):
    return request.app.state.rewriters


def get_reranker(request: Request):
    return request.app.state.reranker


def get_job_store(request: Request):
    return request.app.state.job_store


def get_grading_store(request: Request):
    """The grading store, or ``None`` when the app was assembled without a
    lifespan (some unit tests do). The router answers 503 in that case rather
    than building a second, process-local store nobody else can see."""
    return getattr(request.app.state, "grading_store", None)


def get_graph_extract_runner(request: Request):
    """The graph-extraction runner (#350), or ``None`` when the app was
    assembled without a lifespan and nothing installed one — the endpoint
    then answers 503 rather than guessing an engine."""
    return getattr(request.app.state, "graph_extract", None)


def get_ingestor(request: Request):
    return request.app.state.ingestor


def get_tenant_quota(request: Request):
    return request.app.state.tenant_quota


# --------------------------------------------------------------------------- #
# Per-principal rate limits + request bounds (issue #87)
# --------------------------------------------------------------------------- #


def build_rate_limiters() -> dict[str, TokenBucketLimiter]:
    """Build the per-bucket token-bucket limiters from current settings.

    One entry per named bucket used by :func:`rate_limited`. ``"ingest"``
    covers BOTH ``POST /v1/ingest`` and ``POST /v1/ingest/upload`` — the spec
    gives them one shared hourly rate (same write path, two transports), not
    one bucket each. Called once at app startup (the lifespan, below) and
    again by any test fixture that builds its own ``app.state``
    (``tests/api/conftest.py``), so a settings override via monkeypatch always
    lands in a freshly-built set of limiters rather than buckets already
    populated under the old value.
    """
    return {
        "ingest": TokenBucketLimiter(settings.rate_limit_ingest_per_hour),
        "collections_create": TokenBucketLimiter(
            settings.rate_limit_collections_create_per_hour
        ),
        "shares": TokenBucketLimiter(settings.rate_limit_shares_per_hour),
    }


def get_rate_limiters(request: Request) -> dict[str, TokenBucketLimiter]:
    return request.app.state.rate_limiters


def rate_limited(bucket: str):
    """FastAPI dependency factory: 429 the caller once ``bucket``'s per-principal
    hourly budget (``request.app.state.rate_limiters[bucket]``) is spent.

    Keyed on ``principal.tenant`` — the same identity :class:`TenantQuota` keys
    its concurrency slots on (``f"{issuer}:{subject}"`` for a bearer principal,
    the configured tenant for an API key, ``DEFAULT_TENANT`` for the keyless dev
    path). An ``admin`` principal is exempt from the bucket — logged, so the
    exemption is visible in an access-anomaly review — but NOT from the request
    bounds enforced elsewhere (:func:`bound_json_body`, ``top_k``, ``ids``,
    ``limit``): those cap the SHAPE of one request and apply to every caller.

    A 429 carries ``Retry-After`` (integer seconds, rounded up, floored at 1) so
    a well-behaved client backs off instead of retrying straight into the same
    wall.
    """

    async def _check(
        request: Request,
        principal: Principal = Depends(resolve_principal),
    ) -> None:
        limiter = request.app.state.rate_limiters[bucket]
        if principal.role == ROLE_ADMIN:
            log.info(
                "rate limit bucket=%r bypassed for admin principal tenant=%r",
                bucket,
                principal.tenant,
            )
            return
        allowed, retry_after = limiter.allow(principal.tenant)
        if not allowed:
            raise HTTPException(
                status_code=429,
                detail=f"rate limit exceeded for {bucket!r}; retry later",
                headers={"Retry-After": str(max(1, math.ceil(retry_after)))},
            )

    return _check


# Retry-After (seconds) on the one-in-flight-job 429 below: a poll hint for a
# well-behaved client, not a lease — the job it waits on may take much longer.
INFLIGHT_RETRY_AFTER_SECONDS = 30


async def single_inflight_ingest(
    request: Request,
    principal: Principal = Depends(resolve_principal),
) -> None:
    """FastAPI dependency: 429 + ``Retry-After`` while the caller already has
    an ingest job in flight — one whose ``tenant_id`` is ``principal.tenant``
    and whose status is ``accepted`` or ``running`` in the job store (#202).

    One running ingest job per principal is the spec's admission rule for
    ``POST /v1/ingest/upload``: the per-request bounds cap the shape of ONE
    request, and the hourly bucket caps how many — this is what stops a user
    from stacking N 500 MB runs on the fleet at once. It is a job-store query
    (``JobStore.count_active``, indexed on the SQL stores), not a bucket: the
    slot frees itself the moment the job reaches a terminal state, with no
    lease to leak. An ``admin`` principal is exempt — logged, so the exemption
    is visible in an access-anomaly review — exactly like :func:`rate_limited`.

    A rejected upload (415/413) is marked ``failed`` before the error is
    re-raised on both upload branches, so a refusal never blocks the retry.

    Known edges, accepted for an abuse guard: (1) count-then-create with no
    lock — two uploads from one principal arriving simultaneously can both
    pass the check (TOCTOU) and both run. (2) The count is per tenant over
    every job source, so a running ``POST /v1/ingest`` job blocks this
    principal's uploads, while an upload never blocks ``POST /v1/ingest``
    (that endpoint does not carry this dependency). (3) Staleness: an
    in-flight job that has not been written to for ``jobstore.STALE_AFTER``
    (6 h; ``updated_at`` moves on every job/item write) stops counting — the
    Postgres store's ``fail_interrupted`` is a no-op (#7), so without this a
    worker that died mid-run would pin its principal at 429 until an operator
    intervened.
    """
    if principal.role == ROLE_ADMIN:
        log.info(
            "single-inflight ingest check bypassed for admin principal tenant=%r",
            principal.tenant,
        )
        return
    # Ingest jobs only (#350): a graph-extraction job of the same principal —
    # hours long over a big collection — is counted by its own guard and must
    # not freeze the owner's uploads. KIND_INGEST is "" — every legacy row.
    active = await request.app.state.job_store.count_active(
        principal.tenant, kind=KIND_INGEST
    )
    if active:
        raise HTTPException(
            status_code=429,
            detail=(
                "an ingest job of yours is still in flight; poll "
                "GET /v1/ingest/{job_id} and retry once it is completed or failed"
            ),
            headers={"Retry-After": str(INFLIGHT_RETRY_AFTER_SECONDS)},
        )


async def bound_json_body(request: Request) -> None:
    """413 when a JSON request body exceeds ``settings.max_json_body_bytes``.

    Checks ``Content-Length`` first (cheap, no body read) and falls back to the
    actual body length otherwise (a request without the header, or one that
    understates it) — Starlette caches ``request.body()`` internally, so the
    route's own Pydantic model parse re-reads the same cached bytes rather than
    the stream a second time. ``max_json_body_bytes <= 0`` disables the check.

    Applies to the JSON-bodied write endpoints (``POST /v1/ingest``,
    ``POST /v1/collections``, ``POST /v1/collections/{id}/shares``) — NOT
    ``POST /v1/ingest/upload``, which is multipart and bounded per-file by
    ``max_document_bytes`` instead (see ``documents._stage_upload``).
    """
    max_bytes = settings.max_json_body_bytes
    if max_bytes <= 0:
        return
    content_length = request.headers.get("content-length")
    if content_length is not None and content_length.isdigit():
        if int(content_length) > max_bytes:
            raise HTTPException(
                status_code=413, detail=f"request body exceeds {max_bytes} bytes"
            )
    body = await request.body()
    if len(body) > max_bytes:
        raise HTTPException(
            status_code=413, detail=f"request body exceeds {max_bytes} bytes"
        )
