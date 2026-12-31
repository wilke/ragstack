"""List the collections the query API can serve (tenant-scoped read).

Principal-gated (any authenticated caller), like ``/stats/stores`` — the Explore
UI needs it to populate the collection picker, so it must NOT be admin-only. Each
entry's ``count`` is filtered to the caller's readable tenants (own + public),
never a global store total.
"""
from __future__ import annotations

import asyncio
import logging
from pathlib import Path
from typing import Any, NoReturn, cast

from fastapi import APIRouter, Depends, HTTPException, Query, Request, Response
from fastapi.responses import JSONResponse
from pydantic import BaseModel, ConfigDict, Field

from ragstack.acl_store import (
    GRANTEE_GROUP,
    GRANTEE_USER,
    PERM_OWNER,
    PERM_READ,
    PUBLIC_GROUP,
    AclStore,
    OwnerQuotaExceededError,
    ShareInvariantError,
    ShareNotFoundError,
    ShareRecord,
    get_acl_store,
)
from ragstack.api.access import (
    _subject_is_admin,
    can_read,
    in_collection_set,
    owner_quota_exceeded_response,
    resolve_managed,
    revoke_collection_acl,
    unknown_collection,
    write_owner_row,
)
from ragstack.api.collections import (
    RESERVED_COLLECTION_ID,
    CollectionEntry,
    CollectionRegistry,
    CollectionSpec,
    is_reserved_collection_id,
)
from ragstack.api.default_collection import pick_default, visible_entries
from ragstack.api.deps import (
    bound_json_body,
    build_collection_entry,
    default_chunk_method_for,
    get_collection_store,
    get_collections,
    get_graph_extract_runner,
    get_job_store,
    get_model_registry,
    materialize_config_manifest_for_spec,
    probe_tenant_count,
    rate_limited,
    size_unit_from_params,
)
from ragstack.api.eviction import (
    active_count,
    effective_limit,
    insufficient_storage,
    make_room_for_create,
)
from ragstack.api.job_lifecycle import job_lifecycle
from ragstack.api.model_registry import HOT_SWAPPABLE, ModelRegistry
from ragstack.api.scope import count_scope_many
from ragstack.api.security import (
    ROLE_ADMIN,
    ROLE_USER,
    Principal,
    gowe_caller,
    resolve_principal,
)
from ragstack.authz import resolve_access
from ragstack.collection_store import CollectionRecord, CollectionStore, CreateOutcome
from ragstack.config import QDRANT_VECTOR_DATATYPES, settings
from ragstack.embed_input import (
    MAX_INPUT_CHARS_LIMIT,
    NORMALIZE_OPS,
    OVERFLOW_MODES,
    ROLE_FIELDS,
    resolve_policy,
    role_identity,
    set_role_fields,
    tenant_role_fields,
    validate_extra_body,
    validate_normalize,
    validate_output_dim,
    validate_prefix,
)
from ragstack.group_store import get_group_store
from ragstack.ingestion import chunker_config
from ragstack.ingestion.backends import ingest_backend_name
from ragstack.ingestion.chunker_config import (
    BREAKPOINT_CAP_PARAM,
    CAP_SPLIT_PARAM,
    MIN_PIECE_PARAM,
    SEMANTIC_CAP_PARAMS,
    SIZE_CAP_PARAM,
    SIZE_TOLERANCE_PARAM,
    SIZE_TOLERANCE_PARAMS,
    STRUCTURE_CUTS_PARAM,
    STRUCTURE_MARKER_PARAMS,
    STRUCTURE_TOLERANCE_METHODS,
    parse_unsupported_methods,
    semantic_cap_from_params,
    shard_refusal,
    structure_from_params,
)
from ragstack.ingestion.chunker_config import SEMANTIC_METHODS as _SEMANTIC_METHODS
from ragstack.ingestion.chunkers import (
    BREAKPOINT_CAPS,
    CAP_SPLITS,
    CHUNK_METHODS,
    DEFAULT_BREAKPOINT_CAP,
    DEFAULT_CAP_SPLIT,
    DEFAULT_SIZE_TOLERANCE,
    DEFAULT_SIZE_UNIT,
    SIZE_CAP_TOKENS,
    SIZE_CAPS,
    default_min_piece,
    semantic_ceiling,
)
from ragstack.ingestion.tokenization import DEFAULT_TOKEN_RESERVE, TokenCounterUnavailable
from ragstack.jobstore import KIND_GRAPH, JobStore
from ragstack.ops.evict import drop_stores
from ragstack.provenance import chunk_descriptor, delete_manifest, read_manifest
from ragstack.stores.qdrant import collection_name
from ragstack.tenancy import readable_tenants
from ragstack.tool_image import names_marker_capable_image, tool_image_of
from ragstack.user_store import RESERVED_SERVICE_SUBJECTS, UserRecord

log = logging.getLogger(__name__)

router = APIRouter()


class Provenance(BaseModel):
    """Verified build lineage from the collection's manifest (null when no
    manifest exists — e.g. ``COLLECTION_MANIFEST_DIR`` unset, or an out-of-band
    collection that predates manifests).

    Deliberately excludes ``embedding_endpoints``: the manifest records them, but
    they are internal infra URLs and this endpoint is readable by any principal
    (same reasoning as /v1/models/available hiding base_urls)."""

    collection: str = ""  # physical store name the manifest describes
    model: str = ""  # embedding model as *built* — compare against the registry label
    dim: int | None = None
    embedding_api: str = ""
    chunk_method: str | None = None
    chunk_size: int | None = None
    chunk_overlap: int | None = None
    chunk_params: dict[str, Any] = {}
    spec_hash: str = ""
    corpus: str = ""
    chunk_count: int | None = None
    ingested_at: str = ""
    ragstack_version: str = ""
    source: str = ""  # "ingest" (verified) | "config" (materialized from registry)


class CollectionInfo(BaseModel):
    id: str
    label: str
    model: str
    dim: int
    chunk_method: str | None = None  # from the registry label (may be operator-asserted)
    chunk_size: int | None = None
    default: bool
    # The same answer under its explicit name (#276): is this the entry the
    # `default` POINTER currently resolves to? True on exactly one listed entry.
    # `default` itself is never listed — it is not a collection.
    is_default: bool = False
    # Lifecycle (#353/#358), from the registry row; null for a collection the
    # registry does not track (the settings-derived default entry).
    state: str | None = None  # active | archiving | dormant | restoring | lost
    archive_pending: bool | None = None
    versions: list[int] | None = None
    count: int | None = None  # vector-store tenant-filtered count; null when unavailable
    text_count: int | None = None  # text-index (BM25) tenant-filtered count; for a vector↔text parity check
    provenance: Provenance | None = None  # verified lineage from the manifest
    # The EFFECTIVE embedding input policy (the spec's fields over the tenant
    # settings; ragstack/embed_input.py): extra request fields, normalisation
    # of the embedded text, and the input length guard (0 = off).
    embedding_extra_body: dict[str, Any] = {}
    embedding_input_normalize: list[str] = []
    embedding_max_input_chars: int = 0
    embedding_input_overflow: str = "warn"
    # The vector storage type RECORDED for this collection at creation (#1059):
    # "float32" | "float16". Null for a collection whose registry row records
    # none (created before the field existed, or the settings-derived default
    # entry) — such a collection has whatever type it was created with, and
    # this field does not guess it from the current tenant setting.
    vector_datatype: str | None = None
    # Role-aware embedding (#1061), as this collection applies it: the query
    # and passage prefixes ("" = none), the extra fields merged over
    # embedding_extra_body for query calls ({} = none), and the output
    # dimension (null = the model's full dimension).
    embedding_query_prefix: str = ""
    embedding_passage_prefix: str = ""
    embedding_query_extra_body: dict[str, Any] = {}
    embedding_output_dim: int | None = None


class CollectionsResponse(BaseModel):
    collections: list[CollectionInfo]
    default: str


def _collection_info(
    entry: CollectionEntry,
    count: int | None,
    text_count: int | None = None,
    *,
    is_default: bool = False,
    record: CollectionRecord | None = None,
) -> CollectionInfo:
    """Assemble a CollectionInfo from a built entry + its (tenant-scoped) vector
    and text counts, folding in verified provenance from the manifest when
    present. Shared by the list and create paths so their shapes can't drift.

    ``is_default`` is the POINTER question — ``entry.id == registry.default_id``
    — supplied by the caller, deliberately NOT read off the entry. The entry's
    own ``is_shared_surface`` flag answers a different question (legacy
    tenant-stamped surface) and carries authz exemptions with it; see
    ``CollectionEntry.is_shared_surface``.

    ``record`` is the durable registry row, whose lifecycle fields (state /
    archive_pending / versions, #358) are reported when present."""
    m = read_manifest(settings.collection_manifest_dir, entry.collection)
    prov = (
        Provenance(
            collection=m.collection,
            model=m.model,
            dim=m.dim,
            embedding_api=m.embedding_api,
            chunk_method=m.chunk_method or None,
            chunk_size=m.chunk_size,
            chunk_overlap=m.chunk_overlap,
            chunk_params=m.chunk_params,
            spec_hash=m.spec_hash,
            corpus=m.corpus,
            chunk_count=m.chunk_count,
            ingested_at=m.ingested_at,
            ragstack_version=m.ragstack_version,
            source=m.source,
        )
        if m is not None
        else None
    )
    policy = entry.input_policy or resolve_policy(settings)
    return CollectionInfo(
        id=entry.id,
        label=entry.label,
        model=entry.model,
        dim=entry.dim,
        chunk_method=entry.chunk_method or None,
        chunk_size=entry.chunk_size,
        default=is_default,
        is_default=is_default,
        state=record.state if record is not None else None,
        archive_pending=record.archive_pending if record is not None else None,
        versions=list(record.versions) if record is not None else None,
        count=count,
        text_count=text_count,
        provenance=prov,
        embedding_extra_body=dict(policy.extra_body),
        embedding_input_normalize=list(policy.normalize),
        embedding_max_input_chars=policy.max_chars,
        embedding_input_overflow=policy.overflow,
        vector_datatype=entry.vector_datatype,
        embedding_query_prefix=policy.query_prefix,
        embedding_passage_prefix=policy.passage_prefix,
        embedding_query_extra_body=dict(policy.query_extra_body or {}),
        embedding_output_dim=policy.output_dim or None,
    )


async def _records_by_id(store: CollectionStore) -> dict[str, CollectionRecord]:
    """Registry rows keyed by id — ONE read for the whole listing. A store
    that cannot answer degrades to no lifecycle fields rather than failing the
    listing: the state is informational here (the gate on the read paths is
    what enforces it)."""
    try:
        return {r.spec.id: r for r in await store.list_records()}
    except Exception:  # noqa: BLE001 — listing must not depend on lifecycle
        log.warning("collections: registry rows unavailable; omitting lifecycle", exc_info=True)
        return {}


def _refuse_pointer_name(collection_id: str) -> None:
    """409 when a management route is addressed to the literal pointer name
    ``default``. Resolving it through would act on a collection the caller
    never named — the same rule ``DELETE /v1/collections/default`` applies —
    and the ACL rows of share / revoke / transfer / restore are keyed by the
    REAL id, so the caller must say which one (#276).

    The message deliberately names **no** id (#422). It used to echo
    ``registry.default_id`` — the GLOBAL pointer target — to a caller who might
    never have been shown that collection, in an error path that runs before any
    ACL check. Pointing at the caller's own listing is both honest and
    oracle-free: since #419 that listing's ``default`` already answers "what does
    an omitted ``collection`` mean *for me*", and for a caller who cannot see the
    global pointer target it correctly names a different id. No ACL round trip in
    an error path, and no branch whose shape leaks whether the target exists."""
    if is_reserved_collection_id(collection_id):
        raise HTTPException(
            409,
            f"{RESERVED_COLLECTION_ID!r} is the pointer name, not a collection; "
            "name the collection id explicitly (GET /v1/collections lists your "
            "collections and the id an omitted 'collection' resolves to for you)",
        )


@router.get("/collections", response_model=CollectionsResponse)
async def list_collections(
    principal: Principal = Depends(resolve_principal),
    registry: CollectionRegistry = Depends(get_collections),
    store: CollectionStore = Depends(get_collection_store),
) -> CollectionsResponse:
    """Registry collections with tenant-scoped counts and chunk-strategy labels.

    Restricted to the collections the caller's tenant may access (per the
    per-tenant allowlist) INTERSECTED with the ones it may read; unrestricted
    tenants see every registered collection they can read.

    The reported ``default`` is the caller's effective default — and since #419
    it is the *same computation* ``/v1/query``, ``/v1/retrieve`` and
    ``/v1/chunks`` use for an omitted ``collection``
    (:mod:`ragstack.api.default_collection`), not a parallel copy of the rule
    that can drift from it. It is always one of the listed ids, or ``""`` when
    the caller can read no collection at all — in which case ``collections`` is
    empty too and every read endpoint answers 404 "no collection is accessible
    to this caller". It is NOT the same thing as the per-item ``is_default``
    flag, which stays the GLOBAL registry pointer."""
    # allowlist ∩ readable — ownership INTERSECTS confinement, never replaces it
    # (ADR-0003 decision 3). Admin sees all (admin bypass inside resolve_access);
    # keyless dev is a no-op. A store outage here 503s rather than silently hiding
    # a readable collection.
    entries = await visible_entries(registry, principal)
    # Per-collection vector + text counts are independent store round-trips —
    # gather them all concurrently so latency is one round-trip, not 2N (the ops
    # dashboard polls this, and Explore/Compare call it on load). Both probes share
    # deps.probe_tenant_count, which degrades to None rather than raising.
    # Scope is resolved PER ENTRY, not once for the request: a collection reached
    # through a share must count the owner's chunks (exactly what a query over it
    # returns), while an unshared one stays own+public. Counting less reported 0
    # for a corpus the same key could search, which reads as "empty". Resolved in
    # ONE ACL round trip for the whole listing (count_scope_many, issue #314),
    # not one owner lookup per entry.
    scope_map = await count_scope_many(entries, registry, principal)
    scopes = [scope_map[e.id] for e in entries]
    vec_counts, txt_counts = await asyncio.gather(
        asyncio.gather(
            *(probe_tenant_count(e.vector_store, sc) for e, sc in zip(entries, scopes, strict=True))
        ),
        asyncio.gather(
            *(probe_tenant_count(e.text_index, sc) for e, sc in zip(entries, scopes, strict=True))
        ),
    )
    records = await _records_by_id(store)
    infos = [
        _collection_info(
            e, vc, tc, is_default=e.id == registry.default_id, record=records.get(e.id)
        )
        for e, vc, tc in zip(entries, vec_counts, txt_counts, strict=True)
    ]
    # The reported default must be one of the listed ids: the registry default
    # when the caller can actually see it (allowlist AND readable), else its first
    # visible collection. THE SAME CALL the query path makes (#419) — if you are
    # tempted to inline the rule here again, that is the drift this fixed.
    # `""` (not the registry pointer) when nothing is visible: handing back an id
    # that is absent from `collections` and that every read endpoint now refuses
    # to serve is exactly the lie #419 was about.
    return CollectionsResponse(
        collections=infos, default=pick_default(entries, registry) or ""
    )


class ChunkConfig(BaseModel):
    """Chunk strategy for a new collection (build-time; part of its identity)."""

    method: str
    size: int | None = None
    overlap: int | None = None
    params: dict[str, Any] = {}
    model_config = ConfigDict(extra="forbid")


# Chunk methods whose boundaries come from embedding similarity rather than a
# size budget, and the tunables they read out of the free-form ``chunk.params``.
# Re-exported from the library so this module and the ingest tools cannot
# disagree about which methods embed while chunking (#609).
SEMANTIC_METHODS = _SEMANTIC_METHODS
# name -> (numeric kind, inclusive min, inclusive max)
SEMANTIC_PARAM_BOUNDS: dict[str, tuple[type, float, float]] = {
    "buffer_size": (int, 1, 50),
    "breakpoint_percentile_threshold": (float, 1, 100),
    "min_chunk_length": (int, 0, 100_000),
}
# sentence/words read size == -1 as "one chunk per document"; the char/token
# window chunkers have no such mode (and would never terminate on a negative size).
WHOLE_DOC_METHODS = ("sentence", "words")


def _validate_chunk(chunk: ChunkConfig) -> None:
    """Reject a chunk config that cannot chunk, with a message a UI can show.

    An unknown method is a 400: chunking is collection *identity*, so a typo must
    not mint a collection nobody can ingest into. Beyond that, the sizes are
    checked for the two configurations that don't merely produce odd chunks but
    *hang* — a size of zero, and an overlap >= the size — since both leave the
    sliding-window loop advancing by <= 0 units per step. Semantic params are
    range-checked because ``params`` is free-form JSON and lands in the chunker
    unvalidated otherwise.
    """
    method = chunk.method
    if method not in CHUNK_METHODS:
        raise HTTPException(
            400,
            f"unknown chunk method {method!r}; valid: {', '.join(sorted(CHUNK_METHODS))}",
        )
    # `size_unit` (sentence/words; #318) is collection identity, so a bad value is
    # refused here rather than at the first ingest. 400 like every other invalid
    # chunk config (contracts/openapi.yaml), via the same check ingest runs.
    try:
        size_unit_from_params(method, chunk.params)
    except ValueError as e:
        raise HTTPException(400, str(e)) from None
    # The document-structure markers (#828 §7): THE one reader every ingest path
    # uses, so a value accepted here is one ingest applies. 400 for an unknown
    # value and for a marker this build cannot apply yet (refused, never
    # recorded and ignored). Any method accepts them.
    try:
        structure_from_params(method, chunk.params)
    except ValueError as e:
        raise HTTPException(400, str(e)) from None
    params = chunk.params or {}
    if method in STRUCTURE_TOLERANCE_METHODS and params.get(STRUCTURE_CUTS_PARAM) is not None \
            and any(params.get(k) is not None for k in SIZE_TOLERANCE_PARAMS):
        _validate_sentence_tolerance(chunk)
    if method not in SEMANTIC_METHODS:
        tolerant = (method in STRUCTURE_TOLERANCE_METHODS
                    and params.get(STRUCTURE_CUTS_PARAM) is not None)
        for key in (*SEMANTIC_CAP_PARAMS, *SIZE_TOLERANCE_PARAMS):
            if tolerant and key in SIZE_TOLERANCE_PARAMS:
                continue  # #828 PR 7: validated above
            if key in params:
                raise HTTPException(
                    400,
                    f"chunk param {key!r} applies only to "
                    f"{', '.join(SEMANTIC_METHODS)}, not chunk_method={method!r}",
                )
    if method in SEMANTIC_METHODS:
        _validate_semantic_cap(chunk)
        # Semantic chunks do not overlap, but the oversized-document fixed_token
        # fallback does, with the RECORDED size — which for an omitted size is the
        # (possibly clamped) default, not settings.chunk_size. An overlap at or
        # above it would be silently reduced at ingest, so the recorded spec (an
        # identity input) would state an overlap that is never applied.
        overlap = chunk.overlap
        if overlap is not None:
            if overlap < 0:
                raise HTTPException(400, f"chunk overlap cannot be negative; got {overlap}")
            effective = chunk.size if chunk.size is not None else _default_semantic_size()
            if overlap >= effective:
                raise HTTPException(
                    400,
                    f"chunk overlap ({overlap}) must be smaller than the chunk size "
                    f"({effective}); semantic chunks do not overlap, but the size and "
                    f"overlap are recorded and used by the oversized-document fallback",
                )
        for key, value in (chunk.params or {}).items():
            bounds = SEMANTIC_PARAM_BOUNDS.get(key)
            if bounds is None:
                continue  # params is free-form; unrecognised keys ride along untouched
            kind, low, high = bounds
            if isinstance(value, bool) or not isinstance(value, (int, float)):
                raise HTTPException(400, f"chunk param {key!r} must be a number; got {value!r}")
            if kind is int and float(value) != int(value):
                raise HTTPException(400, f"chunk param {key!r} must be a whole number")
            if not (low <= float(value) <= high):
                raise HTTPException(400, f"chunk param {key!r} must be between {low} and {high}")
        return
    size = chunk.size
    if size is not None:
        if size == -1 and method not in WHOLE_DOC_METHODS:
            raise HTTPException(
                400,
                f"chunk size -1 (whole document) is only supported by "
                f"{', '.join(WHOLE_DOC_METHODS)}, not {method!r}",
            )
        if size < 1 and size != -1:
            raise HTTPException(400, f"chunk size must be at least 1; got {size}")
    overlap = chunk.overlap
    if overlap is not None:
        if overlap < 0:
            raise HTTPException(400, f"chunk overlap cannot be negative; got {overlap}")
        # An omitted size falls back to the server default at ingest, so that is
        # what the overlap has to be smaller than.
        effective = size if size is not None else settings.chunk_size
        if effective > 0 and overlap >= effective:
            raise HTTPException(
                400,
                f"chunk overlap ({overlap}) must be smaller than the chunk size "
                f"({effective}); otherwise chunking never advances",
            )


#: Server-default methods whose ``CHUNK_SIZE`` counts CHARACTERS, so it cannot
#: stand in for a semantic token cap (``sentence``/``words`` count chars unless a
#: collection records ``size_unit='tokens'``, which a setting cannot).
_CHAR_SIZED_DEFAULT_METHODS = ("fixed", "sentence", "words")


def _default_semantic_size(*, announce: bool = False) -> int:
    """The token cap a NEW semantic collection gets when the request names no size.

    ``settings.chunk_size`` (``CHUNK_SIZE``, code default 512) — the size of the
    deployment's default method, which is ``fixed_token`` (tokens) unless
    ``CHUNK_METHOD`` says otherwise, and tokens too when ``CHUNK_METHOD`` is a
    semantic one. When ``CHUNK_METHOD`` is a character-sized method, that number
    is characters and is refused as a token cap (400 asking for an explicit
    size) rather than reinterpreted.

    When ``CHUNK_MAX_TOKENS`` names the window, the DEFAULT is clamped to the
    per-chunk budget (window minus the reserve) and the clamped number is what
    gets recorded — so a size-less create (the UI sends none) still works on a
    tight-window deployment. Only the deployment default is clamped: a size the
    caller sends is refused above the budget, never clamped
    (:func:`_validate_semantic_cap`). ``announce`` logs the clamp; only the call
    that records the size passes it, so one create logs it once.
    """
    if settings.chunk_method in _CHAR_SIZED_DEFAULT_METHODS:
        raise HTTPException(
            400,
            f"a semantic collection needs a chunk size (a token cap), and this "
            f"deployment's default CHUNK_SIZE={settings.chunk_size} counts characters "
            f"(CHUNK_METHOD={settings.chunk_method!r}); send chunk.size in tokens",
        )
    size = settings.chunk_size
    if settings.chunk_max_tokens is not None:
        budget = max(1, settings.chunk_max_tokens - DEFAULT_TOKEN_RESERVE)
        if size > budget and announce:
            log.info(
                "collection create: default semantic chunk size %d exceeds the "
                "per-chunk budget %d (CHUNK_MAX_TOKENS=%d); recording %d",
                size, budget, settings.chunk_max_tokens, budget,
            )
        size = min(size, budget)
    return size


def _validate_sentence_tolerance(chunk: ChunkConfig) -> None:
    """400 for a ``sentence`` + ``structure_cuts`` config whose #831 tolerance
    cannot be honoured (#828 PR 7, owner decision 2026-11-04): it needs an
    explicit token ``chunk.size`` (the target, recorded with both keys),
    ``size_unit='tokens'`` and no overlap. Checked by the reader every ingest
    path uses, on the params as :func:`_normalise_chunk` records them."""
    params = chunk.params or {}
    if chunk.size is None or chunk.size < 1:
        raise HTTPException(
            400, "size_tolerance/min_piece on chunk_method='sentence' need an explicit "
                 "chunk.size in tokens (the target the tolerance is about)")
    if chunk.overlap:
        raise HTTPException(
            400, f"size_tolerance on chunk_method='sentence' needs chunk overlap 0; got "
                 f"{chunk.overlap} (merged pieces cannot also overlap)")
    try:
        semantic_cap_from_params(chunk.method, _with_tolerance_defaults(
            params, chunk.size, size_cap=False), recorded_size=chunk.size)
    except ValueError as e:
        raise HTTPException(400, str(e)) from None


def _validate_semantic_cap(chunk: ChunkConfig) -> None:
    """400 for a semantic chunk config whose size cap cannot be honoured.

    A NEW semantic collection's size is a token cap (``_normalise_chunk``
    records ``size_cap='tokens'``); an omitted size is the deployment default
    (:func:`_default_semantic_size`). Either way it has to be a real bound: >= 1,
    and — when ``CHUNK_MAX_TOKENS`` names the window without a network call — no
    larger than the per-chunk budget (window minus the specials reserve).
    Otherwise the window is the embedding endpoint's, known only at ingest, where
    the same refusal (``make_chunker``) answers 400 naming both numbers.
    """
    params = chunk.params or {}
    for key, allowed in ((SIZE_CAP_PARAM, SIZE_CAPS), (CAP_SPLIT_PARAM, CAP_SPLITS),
                         (BREAKPOINT_CAP_PARAM, BREAKPOINT_CAPS)):
        value = params.get(key)
        if value is not None and value not in allowed:
            raise HTTPException(
                400, f"chunk param {key!r} must be one of {', '.join(allowed)}; got {value!r}"
            )
    size = chunk.size if chunk.size is not None else _default_semantic_size()
    if size < 1:
        raise HTTPException(
            400, f"chunk size for {chunk.method!r} is a token cap and must be at least 1; got {size}"
        )
    # The opt-in size tolerance (#831): checked by the SAME reader every ingest
    # path uses, against the spec as _normalise_chunk will record it (marker on,
    # the tolerance filled in when only min_piece was sent), so what is accepted
    # here is exactly what ingest accepts.
    try:
        semantic_cap_from_params(chunk.method, _with_tolerance_defaults(params, size),
                                 recorded_size=size)
    except ValueError as e:
        raise HTTPException(400, str(e)) from None
    if settings.chunk_max_tokens is not None:
        budget = max(1, settings.chunk_max_tokens - DEFAULT_TOKEN_RESERVE)
        if size > budget:
            raise HTTPException(
                400,
                f"chunk size {size} tokens exceeds the embedding model's per-chunk "
                f"budget of {budget} tokens (CHUNK_MAX_TOKENS={settings.chunk_max_tokens} "
                f"minus a {DEFAULT_TOKEN_RESERVE}-token reserve); semantic chunk size "
                f"is a cap, so use a size <= {budget}",
            )


def _with_tolerance_defaults(params: dict, size: int, *, size_cap: bool = True) -> dict:
    """``params`` as a NEW semantic collection records them: the size-cap marker
    set and — when the request opts in to the size tolerance (#831) by sending
    ``size_tolerance`` and/or ``min_piece`` — both recorded as concrete values
    (tolerance :data:`DEFAULT_SIZE_TOLERANCE`, ``min_piece`` a quarter of
    ``size``, when not sent). A key sent as ``null`` is dropped, so it hashes
    like an absent one. Neither sent: the strict cap, no tolerance key at all."""
    out = {k: v for k, v in params.items()
           if not (k in SIZE_TOLERANCE_PARAMS and v is None)}
    if size_cap:  # False: `sentence` under structure_cuts (#828 PR 7) has no cap marker
        out.setdefault(SIZE_CAP_PARAM, SIZE_CAP_TOKENS)
    if any(k in out for k in SIZE_TOLERANCE_PARAMS):
        out.setdefault(SIZE_TOLERANCE_PARAM, DEFAULT_SIZE_TOLERANCE)
        out.setdefault(MIN_PIECE_PARAM, default_min_piece(size))
        tol = out[SIZE_TOLERANCE_PARAM]
        if isinstance(tol, int) and not isinstance(tol, bool):
            out[SIZE_TOLERANCE_PARAM] = float(tol)  # 0 and 0.0 must hash alike
        piece = out[MIN_PIECE_PARAM]
        if isinstance(piece, float) and piece.is_integer():
            out[MIN_PIECE_PARAM] = int(piece)
    return out


def _announce_ceiling_clamp(params: dict, size: int) -> None:
    """Log once, at create, when a recorded ``size_tolerance`` (#831) asks for a
    ceiling above the per-chunk budget that ``CHUNK_MAX_TOKENS`` names: the
    ceiling applied at ingest is clamped to that budget, so the recorded
    tolerance is larger than the effective one. Not refused — the clamp is part
    of the rule (the ceiling is never above the window). Same pattern as the
    default-size clamp log (:func:`_default_semantic_size`). Silent when the
    window is known only at ingest."""
    tol = params.get(SIZE_TOLERANCE_PARAM)
    if tol is None or settings.chunk_max_tokens is None:
        return
    budget = max(1, settings.chunk_max_tokens - DEFAULT_TOKEN_RESERVE)
    wanted = semantic_ceiling(size, float(tol), None)
    if wanted > budget:
        log.info(
            "collection create: size %d with size_tolerance %s asks for a ceiling of "
            "%d tokens, above the per-chunk budget %d (CHUNK_MAX_TOKENS=%d); the "
            "applied ceiling will be clamped to %d (effective tolerance below the "
            "recorded one)",
            size, tol, wanted, budget, settings.chunk_max_tokens, budget,
        )


def _normalise_chunk(chunk: ChunkConfig) -> ChunkConfig:
    """Drop ``size_unit`` when it equals the default (``chars``); on a semantic
    method, record the size cap and its default size (see the branch below).

    ``chunk_params`` feeds ``chunk_descriptor()`` -> ``spec_hash`` -> the physical
    name, so ``{}`` and ``{"size_unit": "chars"}`` would content-address the SAME
    chunking to two stores. Persisting only the non-default unit keeps every
    existing collection's hash unchanged and lets the default never fork the
    namespace. Called after :func:`_validate_chunk`, which has already refused a
    ``size_unit`` on a method that has no such choice.
    """
    params = dict(chunk.params or {})
    # A document-structure marker sent as null is absent (#828 §7): drop it so
    # it content-addresses exactly like a request that never named it.
    nulled = [k for k in STRUCTURE_MARKER_PARAMS if k in params and params[k] is None]
    for key in nulled:
        del params[key]
    if nulled:
        chunk = chunk.model_copy(update={"params": params})
        params = dict(params)
    if params.get("size_unit") == DEFAULT_SIZE_UNIT:
        del params["size_unit"]
        return chunk.model_copy(update={"params": params})
    if (chunk.method in STRUCTURE_TOLERANCE_METHODS
            and params.get(STRUCTURE_CUTS_PARAM) is not None
            and any(k in params for k in SIZE_TOLERANCE_PARAMS)):
        # #828 PR 7: both tolerance keys recorded concretely (validated above:
        # chunk.size is explicit), so a later default change cannot re-chunk.
        # Keys sent only as null are dropped, hashing like absent ones.
        if any(params.get(k) is not None for k in SIZE_TOLERANCE_PARAMS):
            assert chunk.size is not None
            params = _with_tolerance_defaults(params, chunk.size, size_cap=False)
            _announce_ceiling_clamp(params, chunk.size)
            # The tolerance needs overlap 0 (validated above: a non-zero one is
            # a 400). An OMITTED overlap is recorded as 0, the only value it can
            # take: left None, every ingest would fill in the server's
            # CHUNK_OVERLAP (64 by default) and the chunker would refuse it.
            return chunk.model_copy(update={
                "params": params, "overlap": 0 if chunk.overlap is None else chunk.overlap})
        params = {k: v for k, v in params.items() if k not in SIZE_TOLERANCE_PARAMS}
        return chunk.model_copy(update={"params": params})
    if chunk.method in SEMANTIC_METHODS:
        # A NEW semantic collection: its size is a token cap (an omitted size is
        # the deployment default, recorded as a number). Record the marker, the
        # split strategy and the breakpoint bound as concrete values. A collection
        # without the marker keeps the historical window-only chunking forever (no
        # semantic collection created before this recorded it, and their stored
        # chunks were made uncapped), and an unrecorded split, bound or size would
        # follow a later change of default — one collection, two chunkings.
        size = chunk.size if chunk.size is not None else _default_semantic_size(announce=True)
        # Marker, plus the #831 tolerance keys recorded concretely when asked for.
        params = _with_tolerance_defaults(params, size)
        _announce_ceiling_clamp(params, size)
        params.setdefault(CAP_SPLIT_PARAM, DEFAULT_CAP_SPLIT)
        params.setdefault(BREAKPOINT_CAP_PARAM, DEFAULT_BREAKPOINT_CAP)
        return chunk.model_copy(update={"params": params, "size": size})
    return chunk


def _refuse_chunk_this_deployment_cannot_ingest(method: str) -> None:
    """422 when this deployment's ingest backend cannot chunk ``method``.

    Under ``INGEST_BACKEND=gowe`` every ingest leaves this process: uploads go to
    the caller's Workspace and a GoWe scatter runs ``scripts/ingest_shard.py`` per
    shard. That step cannot do the semantic methods yet (#609), so minting a
    semantic collection here promises a build the deployment cannot deliver — the
    reported failure was 20 documents refused on all three attempts, with nothing
    the user could change to make a retry work.

    Called on the **resolved** method, not on ``body.chunk``. An omitted ``chunk``
    takes the server default, so a deployment with ``CHUNK_METHOD=semantic`` and
    ``INGEST_BACKEND=gowe`` would otherwise mint exactly the broken collection
    this refuses — from a request that names no chunk method at all. (The
    default — ``fixed`` until 2026-10-06, ``fixed_token`` since — is a method the
    shard step runs, which is why guarding only the explicit field would have
    looked correct.)

    422 rather than 400: the request is well-formed and the method is a real one
    this server implements in-process. What is missing is a capability of *this
    deployment's* ingest path, which is also why the refusal disappears when the
    bridge is wired rather than needing a contract change.
    """
    if ingest_backend_name(settings) != "gowe":
        return
    # The set comes from the DEPLOYMENT (INGEST_WORKER_UNSUPPORTED_METHODS), not
    # from a constant: which methods this tenant's worker image can run is not a
    # property of this source tree, and it changes when the image is rolled rather
    # than when the API is released.
    refusal = shard_refusal(
        method,
        unsupported=parse_unsupported_methods(settings.ingest_worker_unsupported_methods),
    )
    if refusal is not None:
        raise HTTPException(422, refusal)


def _registered_workflow_text() -> str:
    """The text of ``GOWE_WORKFLOW_CWL``, or ``""`` when unset, unreadable or
    empty — which the marker gate below reads as "not marker-capable" (fail
    closed)."""
    path = settings.gowe_workflow_cwl
    if not path:
        return ""
    try:
        return Path(path).read_text(encoding="utf-8")
    except (OSError, UnicodeDecodeError) as e:
        log.warning("collection create: cannot read GOWE_WORKFLOW_CWL %r (%s); "
                    "refusing structure markers", path, e)
        return ""


def _refuse_markers_before_the_repin(params: dict[str, Any]) -> None:
    """400 when a new collection records any document-structure marker on a
    GoWe deployment whose workers would not apply it (#828 PR 4 review, step R
    review F1). EVERY marker key (:data:`STRUCTURE_MARKER_PARAMS`):
    ``text_render``, and since #828 PR 7 ``structure_cuts`` and
    ``embed_heading_path``. The ``sentence`` tolerance keys are accepted only
    under ``structure_cuts``, so they are refused with it.

    Refused when ``chunker_config.GOWE_STRUCTURE_MARKERS_SUPPORTED`` is
    ``False`` (the kill switch), OR when the workflow text this deployment
    registers (``GOWE_WORKFLOW_CWL``) does not name a stamped tools image at
    or after v1.6.23 (``tool_image.names_marker_capable_image``): an older
    image chunks a marked collection UNMARKED with no error, an unstamped
    ``ragstack-worker.sif`` may resolve to any build, and an unreadable or
    empty file proves nothing (fail closed). The server tree's constant
    cannot know the text: dev and hackathon point ``GOWE_WORKFLOW_CWL`` at a
    checkout. The in-process backend applies the markers itself, so it is
    unaffected."""
    if ingest_backend_name(settings) != "gowe":
        return
    marked = [k for k in STRUCTURE_MARKER_PARAMS if (params or {}).get(k) is not None]
    if not marked:
        return
    if chunker_config.GOWE_STRUCTURE_MARKERS_SUPPORTED:
        text = _registered_workflow_text()
        if text and names_marker_capable_image(text):
            return
        named = (tool_image_of(text) if text else None) or "no single stamped tools image"
    else:
        named = "a tools image this server release does not support markers with"
    raise HTTPException(
        400,
        f"chunk param {marked[0]!r} needs the tools image of #828's repin step R "
        f"(ragstack-tools-v1.6.23 or later), and this deployment ingests through GoWe "
        f"workers whose workflow names {named}: they would ingest the collection "
        f"without the marker. Create it on an in-process deployment, or after the "
        f"repin.",
    )


class CollectionCreateRequest(BaseModel):
    # Both build-spec fields are OPTIONAL (ADR-0003 decision 3): omitted → the
    # server's default build spec is resolved into concrete values at create
    # time. Supplying either is an admin-only override (403 for other roles) —
    # they change what every future ingest into the collection produces.
    embedding: str | None = None  # id of a registered embedding model
    chunk: ChunkConfig | None = None
    # Explicit id → a *named library*: the id is folded into the physical store name
    # so same-spec libraries stay isolated. Omitted → a *corpus*: content-addressed
    # over (model, dim, chunk), so re-creating the same spec is idempotent.
    # max_length: the id is persisted verbatim as the registry key and folded
    # (slugged + hashed) into physical store names — creation is open to any
    # authenticated principal, so an unbounded string here would be an
    # unbounded caller-controlled write into the shared registry.
    id: str | None = Field(default=None, max_length=128)
    label: str = Field(default="", max_length=256)
    # The collection's embedding input policy (ragstack/embed_input.py), the
    # same four optional CollectionSpec fields a registry edit sets. Omitted or
    # null = inherit (the spec field stays None, exactly as before these
    # existed). Setting any of them is ADMIN-ONLY, like `embedding`/`chunk`:
    # they change what is sent to a shared embedding backend. Only the JSON
    # shape is checked here; the values go through embed_input's validators in
    # the handler, AFTER the role check (a non-admin who sends a well-typed
    # value gets the 403, not a validation answer about a field it may not send
    # at all; a wrong JSON type is still pydantic's 422, as for `chunk`). The
    # range of embedding_max_input_chars (0..MAX_INPUT_CHARS_LIMIT) is checked
    # there too, for the same ordering reason, rather than as Field(ge/le).
    embedding_extra_body: dict[str, Any] | None = None
    embedding_input_normalize: list[str] | None = None
    # strict: a JSON integer, as the contract says (lax mode would take `true`
    # as 1 and "7" as 7; the Go mirror refuses both too).
    embedding_max_input_chars: int | None = Field(default=None, strict=True)
    embedding_input_overflow: str | None = None
    # The storage type of the collection's vectors in Qdrant (#1059):
    # "float32" | "float16", exact. Omitted or null = the tenant's
    # QDRANT_VECTOR_DATATYPE at creation, and the RESOLVED value is what the
    # registry records. NOT admin-only, unlike the policy fields above: it is
    # a storage choice inside the caller's own collection, and float16 costs
    # less, not more. Not part of the content address (no id / physical-name
    # change). Only the JSON type is checked here (a non-string is pydantic's
    # 422); the value is checked by _requested_vector_datatype in the handler.
    vector_datatype: str | None = None
    # Role-aware embedding (#1061). ADMIN-ONLY like the policy fields above,
    # and collection IDENTITY (they change the vectors): set ones enter the
    # spec_hash and the physical name. Omitted/null = the tenant's
    # EMBEDDING_QUERY_PREFIX / EMBEDDING_PASSAGE_PREFIX /
    # EMBEDDING_QUERY_EXTRA_BODY when the collection embeds with the tenant's
    # api and model (recorded resolved), else none. embedding_output_dim has
    # no tenant default. Strict JSON types (a number is not a prefix, `true`
    # is not a dimension); values are checked in the handler after the role
    # check (_requested_role_fields).
    embedding_query_prefix: str | None = Field(default=None, strict=True)
    embedding_passage_prefix: str | None = Field(default=None, strict=True)
    embedding_query_extra_body: dict[str, Any] | None = None
    embedding_output_dim: int | None = Field(default=None, strict=True)
    model_config = ConfigDict(extra="forbid")


def _requested_vector_datatype(body: CollectionCreateRequest) -> str:
    """The vector storage type the new collection is created with and the
    registry records (#1059): the request's value, exactly one of
    ``QDRANT_VECTOR_DATATYPES`` (no case folding, no whitespace — the
    contract's enum; the settings path stays lenient), else the tenant's
    ``QDRANT_VECTOR_DATATYPE`` now. Never ``None``: a create always records the
    resolved type, so a later change of the tenant default cannot change what
    a re-created physical collection (restore after eviction, a GoWe job that
    is first to create it) gets. A bad value is a 422 raised before anything
    is reserved or built."""
    if body.vector_datatype is None:
        return settings.qdrant_vector_datatype
    if body.vector_datatype not in QDRANT_VECTOR_DATATYPES:
        raise HTTPException(
            422,
            f"invalid vector_datatype: {body.vector_datatype!r} is not one of "
            f"{'|'.join(QDRANT_VECTOR_DATATYPES)} (exact, case-sensitive)",
        )
    return body.vector_datatype


#: The CollectionCreateRequest fields that set the embedding input policy.
EMBED_POLICY_FIELDS: tuple[str, ...] = (
    "embedding_extra_body",
    "embedding_input_normalize",
    "embedding_max_input_chars",
    "embedding_input_overflow",
)


def _requested_embed_policy(body: CollectionCreateRequest) -> dict[str, Any]:
    """The policy fields the request SETS (not None), validated and in the
    canonical form the CollectionSpec stores — by the same validators the spec
    applies to a registry-edited entry (``ragstack.embed_input``). A bad value
    is a 422 naming the field, raised before anything is reserved or built.
    The sidecar rule (no extra body on ``embedding_api: sidecar``) needs the
    resolved api and is checked by :func:`_refuse_sidecar_extra_body`."""
    out: dict[str, Any] = {}
    try:
        if body.embedding_extra_body is not None:
            out["embedding_extra_body"] = validate_extra_body(body.embedding_extra_body)
        if body.embedding_input_normalize is not None:
            # Exactly the contract's enum values. embed_input's validator is
            # lenient for the settings/env path (strips each op); this route
            # is not: " uppercase" or "UPPERCASE" is a 422, not a silent fix.
            # Duplicates still collapse (validate_normalize de-duplicates and
            # orders them).
            bad = [op for op in body.embedding_input_normalize if op not in NORMALIZE_OPS]
            if bad:
                raise ValueError(
                    f"embedding_input_normalize: {bad[0]!r} is not one of "
                    f"{'|'.join(NORMALIZE_OPS)} (exact, case-sensitive)"
                )
            out["embedding_input_normalize"] = validate_normalize(body.embedding_input_normalize)
        if body.embedding_max_input_chars is not None:
            n = body.embedding_max_input_chars
            if not 0 <= n <= MAX_INPUT_CHARS_LIMIT:
                raise ValueError(
                    f"embedding_max_input_chars must be between 0 (the length guard off) "
                    f"and {MAX_INPUT_CHARS_LIMIT}; got {n}"
                )
            out["embedding_max_input_chars"] = n
        if body.embedding_input_overflow is not None:
            # Exact, like the contract's enum: validate_overflow (settings path)
            # would case-fold and strip " REFUSE " into "refuse".
            if body.embedding_input_overflow not in OVERFLOW_MODES:
                raise ValueError(
                    f"embedding_input_overflow {body.embedding_input_overflow!r} is not "
                    f"one of {'|'.join(OVERFLOW_MODES)} (exact, case-sensitive)"
                )
            out["embedding_input_overflow"] = body.embedding_input_overflow
    except ValueError as e:
        raise HTTPException(422, f"invalid embedding input policy: {e}") from None
    return out


#: The CollectionCreateRequest fields of role-aware embedding (#1061).
EMBED_ROLE_FIELDS: tuple[str, ...] = ROLE_FIELDS


def _requested_role_fields(
    body: CollectionCreateRequest,
    *,
    emb_api: str,
    emb_model: str,
    emb_dim: int,
    embed_policy: dict[str, Any],
) -> dict[str, Any]:
    """The role fields (#1061) the new collection RECORDS, validated: the
    request's value, else the tenant default (EMBEDDING_QUERY_PREFIX …) when
    the collection embeds with the tenant's api AND model (the rule the input
    policy inherits by), else none. Only SET values are returned (an empty
    prefix or ``{}`` is none), so a create that resolves none of them builds
    the spec — and the hash and physical name — it built before the fields
    existed. A bad value is a 422 raised before anything is reserved."""
    inherit = emb_api == settings.embedding_api and emb_model == settings.embedding_model
    tenant = tenant_role_fields(settings) if inherit else {}
    out: dict[str, Any] = {}
    try:
        for name in ("embedding_query_prefix", "embedding_passage_prefix"):
            value = getattr(body, name)
            if value is None:
                value = tenant.get(name) or None
            if value is not None:
                out[name] = validate_prefix(value, name)
        query_extra = body.embedding_query_extra_body
        if query_extra is not None:
            try:
                query_extra = validate_extra_body(query_extra)
            except ValueError as e:
                raise ValueError(str(e).replace("embedding_extra_body",
                                                "embedding_query_extra_body")) from None
            if emb_api == "sidecar" and query_extra:
                raise ValueError(
                    "embedding_query_extra_body cannot be sent to the embedding sidecar "
                    "(its /embed takes no extra fields), and this collection would "
                    "embed with embedding_api 'sidecar'; omit it, or create the "
                    "collection with an OpenAI-style 'embedding' model"
                )
        elif emb_api != "sidecar":
            # The sidecar sends no extra body; an inherited one is dropped
            # there exactly as resolve_policy drops the tenant's.
            query_extra = tenant.get("embedding_query_extra_body")
        if query_extra:
            out["embedding_query_extra_body"] = dict(query_extra)
        if body.embedding_output_dim is not None:
            out["embedding_output_dim"] = validate_output_dim(body.embedding_output_dim, emb_dim)
            # The API slices; a backend asked for `dimensions` would answer
            # vectors the slice then cuts again (or that are already short).
            effective_extra = (
                embed_policy["embedding_extra_body"]
                if "embedding_extra_body" in embed_policy
                else (resolve_policy(settings).extra_body if inherit else {})
            )
            for name, extra in (("embedding_extra_body", effective_extra),
                                ("embedding_query_extra_body",
                                 out.get("embedding_query_extra_body") or {})):
                if "dimensions" in (extra or {}):
                    raise ValueError(
                        f"embedding_output_dim and {name}.dimensions are exclusive: "
                        "with embedding_output_dim the API keeps the first n components "
                        "itself and the service must return full-size vectors; drop "
                        f"one of them"
                    )
    except ValueError as e:
        raise HTTPException(422, f"invalid embedding role fields: {e}") from None
    return set_role_fields(out)


def _refuse_sidecar_extra_body(emb_api: str, policy: dict[str, Any]) -> None:
    """422 for a non-empty extra body on a collection that embeds through the
    sidecar, whose ``/embed`` carries no extra fields — the rule
    ``CollectionSpec`` applies to a registry entry, answered here with a detail
    that names the way out instead of a bare spec-validation message."""
    if emb_api == "sidecar" and policy.get("embedding_extra_body"):
        raise HTTPException(
            422,
            "invalid embedding input policy: embedding_extra_body cannot be sent to "
            "the embedding sidecar (its /embed takes no extra fields), and this "
            "collection would embed with embedding_api 'sidecar'; omit it, or "
            "create the collection with an OpenAI-style 'embedding' model",
        )


async def _raise_id_taken(
    registry: CollectionRegistry, principal: Principal, cid: str
) -> NoReturn:
    """409 for an id that is already taken, worded by what the caller may know.

    "already exists" confirms the id to the caller. Only a caller who can
    already READ the collection is told so — the read path's own rule
    (:func:`~ragstack.api.access.can_read`: inside the caller's tenant
    collection set AND owner / grant / public / admin); to everyone else the id
    is merely "unavailable", matching the read path's leak-safe posture and the
    residual-ACL message in ``write_owner_row``. A store that cannot answer is
    the one authorization 503.

    Shared by the pre-flight registry check, the durable ``create``'s DUPLICATE
    outcome and the in-process registry collision, so every "taken" answer
    says the same thing to the same caller.
    """
    if await can_read(registry, principal, cid):
        raise HTTPException(409, f"collection {cid!r} already exists")
    raise HTTPException(409, f"collection id {cid!r} is unavailable; choose a different id")


def _cap_reached(limit: int) -> HTTPException:
    """The one remaining 403 for capacity: an EFFECTIVE cap of zero (the
    shared-surface pointer charges the only slot). That is a deployment that
    refuses every create, not a full store — evicting a collection for a
    create that would still be refused would be destruction for nothing."""
    return HTTPException(
        403,
        f"collection limit reached ({limit}): the server caps active "
        "collections because each one costs physical Qdrant/Elasticsearch "
        "resources (ADR-0003), and this deployment's effective cap is zero. "
        "Have the operator raise MAX_COLLECTIONS",
    )


@router.post(
    "/collections",
    response_model=CollectionInfo,
    status_code=201,
    dependencies=[Depends(bound_json_body), Depends(rate_limited("collections_create"))],
)
async def create_collection(
    body: CollectionCreateRequest,
    request: Request,
    principal: Principal = Depends(resolve_principal),
    models: ModelRegistry = Depends(get_model_registry),
    registry: CollectionRegistry = Depends(get_collections),
    store: CollectionStore = Depends(get_collection_store),
) -> CollectionInfo:
    """Create a collection bound to an embedding model and a chunk strategy
    (build-time model selection). Open to any authenticated principal
    (ADR-0003: a library *is* a collection, created directly by users); the
    ``embedding``/``chunk`` build-spec overrides are admin-only, and so are the
    four embedding input policy fields (``embedding_extra_body``,
    ``embedding_input_normalize``, ``embedding_max_input_chars``,
    ``embedding_input_overflow``; omitted = inherit). ``vector_datatype``
    (``float32`` | ``float16``; omitted = the tenant's QDRANT_VECTOR_DATATYPE,
    recorded resolved) is open to every creator. The collection
    is created empty; populate it via POST /v1/ingest with the returned id.

    Build-time config *is* collection identity, so this mints a new collection
    rather than editing one — you cannot re-point an index at a new embedder.
    An omitted ``embedding``/``chunk`` is resolved from the server-default build
    spec *before* the identity is derived, so the collection carries concrete
    values: a later change of server defaults never changes an existing
    collection (it mints a new one on the next omitted-spec create).

    Omit ``id`` for a *corpus*: the physical store is content-addressed over
    (model, dim, chunk), so the same spec is idempotent (409 on a repeat). Supply
    ``id`` for a *named library*: the id is part of the physical name, so two
    libraries with identical build specs stay isolated from each other.

    Per-owner quota (issue #290): the creator would own more than
    ``MAX_COLLECTIONS_PER_OWNER`` (default 5) active collections after this one
    → 409 with a structured ``{owned, limit}`` detail, checked atomically with
    the owner-row write. Admin is exempt from this quota (logged), but not from
    ``MAX_COLLECTIONS`` above, which is physical protection for the store
    instances (ADR-0005 decision 5) and applies to admins too.
    """
    # 0. Authorization: creation itself is open by default (ADR-0003), but a
    # deployment can close that plane entirely for non-admins via the
    # ALLOW_USER_COLLECTION_CREATE switch (#287) — e.g. a read-only service
    # account, where every OTHER write already 403s a non-owner but creation is
    # object-less (there is nothing yet to check an ACL against, so the ACL
    # layer cannot express this). Checked first and unconditionally so it fully
    # closes the endpoint regardless of what the body contains; admins are
    # never subject to it.
    if principal.role != ROLE_ADMIN and not settings.allow_user_collection_create:
        raise HTTPException(
            403,
            "collection creation is disabled for non-admin callers "
            "(ALLOW_USER_COLLECTION_CREATE=false); ask an operator to create it "
            "or to enable the switch",
        )

    # 0a. The build-spec fields stay admin-only even when creation itself is
    # open — they change what every future ingest into the collection produces
    # (and `embedding` names admin-registered infra).
    if principal.role != ROLE_ADMIN and (body.embedding is not None or body.chunk is not None):
        raise HTTPException(
            403,
            "build-spec overrides ('embedding', 'chunk') are admin-only; omit both "
            "fields to create a collection from the server-default build spec",
        )

    # 0a, continued. The embedding input policy fields are admin-only too, by the same
    # rule and for the same reason as `embedding`/`chunk` above: they change
    # what is sent to a shared embedding backend for every future ingest and
    # query of the collection. A null counts as omitted (= inherit).
    policy_sent = [f for f in EMBED_POLICY_FIELDS if getattr(body, f) is not None]
    if principal.role != ROLE_ADMIN and policy_sent:
        raise HTTPException(
            403,
            f"embedding input policy fields ({', '.join(repr(f) for f in policy_sent)}) "
            "are admin-only; omit them to create a collection that inherits the "
            "server's embedding input policy",
        )
    # 0a, continued. The role-aware embedding fields (#1061) likewise.
    role_sent = [f for f in EMBED_ROLE_FIELDS if getattr(body, f) is not None]
    if principal.role != ROLE_ADMIN and role_sent:
        raise HTTPException(
            403,
            f"embedding role fields ({', '.join(repr(f) for f in role_sent)}) are "
            "admin-only; omit them to create a collection with the server's defaults",
        )
    embed_policy = _requested_embed_policy(body)
    # Open to every caller who may create (not routed through the admin gate
    # above): a storage choice inside the caller's own collection.
    vector_datatype = _requested_vector_datatype(body)

    # 0b. Capacity. ADR-0003: the collection count is the binding constraint
    # (Qdrant budget ~100-150 per instance; thread exhaustion near ~1000, crash
    # on create ~2000). Creation is open and each create mints a physical Qdrant
    # collection + ES index, so without this cap any caller could loop the
    # endpoint into an instance-wide denial of service. Applies to admins too —
    # the limit is physical, not an authorization tier; raise MAX_COLLECTIONS
    # deliberately if the budget genuinely grows.
    #
    # The check itself is NOT here any more: it is taken against the DURABLE
    # store, atomically with the id reservation, at step 5. Counting
    # `registry.entries()` here counted an in-process dict — blind to a sibling
    # API process sharing the registry, to a hand-edited collections_file, and
    # to the bulk CLI — and sat two network round-trips before the insert it was
    # supposed to authorize (#286).
    limit = settings.max_collections

    # 1. Resolve the embedding backend: an explicit model-ref against the Phase-1
    # registry (admin path), or the server-default embedder when omitted. The
    # default path resolves CONCRETE values from settings here, not at ingest,
    # so the content-address, the persisted spec and the manifest all record what
    # was actually built (and the ingest-time spec guard keeps enforcing).
    if body.embedding is not None:
        entry = models.get(body.embedding)
        if entry is None:
            raise HTTPException(
                404, f"unknown model {body.embedding!r}; see GET /v1/admin/models/registry"
            )
        if entry.task != "embedding":
            raise HTTPException(
                400, f"model {body.embedding!r} is a {entry.task!r} model, not an embedding model"
            )
        if not (entry.dim and entry.dim > 0):
            raise HTTPException(400, f"embedding model {body.embedding!r} has no positive dim")
        # The embedder API/model/urls come from the registered model, SSRF-checked
        # at registration; vLLM speaks the OpenAI embeddings API.
        emb_api = "sidecar" if entry.provider == "sidecar" else "openai"
        emb_model = entry.model
        emb_dim = entry.dim
        emb_endpoints = list(entry.base_urls)
    else:
        emb_api = settings.embedding_api  # already "sidecar" | "openai"
        emb_model = settings.embedding_model
        emb_dim = settings.embedding_model_dim
        # Same fallback as deps.embedding_urls(): fan-out endpoints override the
        # single sidecar URL.
        emb_endpoints = settings.embedding_endpoints or [settings.embedding_sidecar_url]
    _refuse_sidecar_extra_body(emb_api, embed_policy)
    role_fields = _requested_role_fields(
        body, emb_api=emb_api, emb_model=emb_model, emb_dim=emb_dim,
        embed_policy=embed_policy,
    )

    # 2. Resolve the chunk strategy. Supplied → validate it (identity input;
    # unknown method or a size/overlap that can't chunk → 400 with a message the
    # UI can show). Omitted → the server-default chunker, resolved to concrete
    # values NOW so `chunk omitted` and `chunk == explicit server defaults`
    # content-address to the same physical store (chunk_descriptor renders None
    # slots as empty strings, which would otherwise split them).
    if body.chunk is not None:
        _validate_chunk(body.chunk)
        chunk = _normalise_chunk(body.chunk)
    else:
        # settings.chunk_method — `fixed_token` unless CHUNK_METHOD says otherwise
        # (owner decision 2026-10-06), or `fixed` when that unconfigured default
        # cannot load this model's tokenizer (default_chunk_method_for) — recorded
        # in the spec, so this collection keeps it even if the default changes
        # again. NOT unrecorded_chunk_method(): that is for collections that
        # already exist without a recorded method; this one is new.
        try:
            default_method = default_chunk_method_for(emb_model)
        except TokenCounterUnavailable as e:
            # Same answer, same reasoning, as an ingest that hits it (documents.py):
            # a persistent operator-side condition, not something the caller can
            # fix in the payload. Only reached when CHUNK_METHOD=fixed_token was
            # set explicitly; the unconfigured default falls back instead.
            log.error("collection create: %s", e)
            raise HTTPException(503, e.client_detail) from None
        default_chunk = ChunkConfig(
            method=default_method,
            # A semantic default takes its size from _default_semantic_size (via
            # _normalise_chunk): CHUNK_SIZE, clamped to a known budget — it is the
            # deployment's default, not a size the caller chose.
            size=None if default_method in SEMANTIC_METHODS else settings.chunk_size,
            overlap=settings.chunk_overlap,
        )
        if default_method in SEMANTIC_METHODS:
            # The default spec gets the size-cap marker too, so its size must be a
            # cap this deployment can honour — checked here, not at every later
            # ingest. Only the cap check: the other defaults were never validated
            # here and are not re-judged by this change.
            _validate_semantic_cap(default_chunk)
        chunk = _normalise_chunk(default_chunk)
    if chunk.method in SEMANTIC_METHODS and chunk.overlap:
        # Semantic chunks do not overlap (only the oversized-document fixed_token
        # fallback uses it). Below the size, not refused: existing clients send 64 by habit.
        log.warning(
            "collection create: chunk_method=%s ignores chunk_overlap=%s (semantic "
            "chunks do not overlap; it is used only by the oversized-document "
            "fixed_token fallback)",
            chunk.method, chunk.overlap,
        )
    # On the RESOLVED method — see the helper: the omitted-chunk branch above
    # takes the server default, and that default is just as unrunnable under a
    # gowe backend as an explicitly requested one.
    _refuse_chunk_this_deployment_cannot_ingest(chunk.method)
    _refuse_markers_before_the_repin(chunk.params)
    # Deliberately NOT refused here: an embedding input policy on a gowe
    # deployment. Unlike an unrunnable chunk method, such a collection is
    # still useful: it can be created, queried (this API embeds queries
    # itself, under the policy) and filled by loading precomputed embeddings.
    # Only an API ingest into it is refused (422, documents.
    # _refuse_embedding_input_policy_on_gowe) until the GoWe worker carries
    # the policy. A passage prefix / output dimension (#1061) is refused at
    # ingest only while the registered workflow names a tools image older
    # than v1.6.27 (documents._refuse_passage_role_fields_on_gowe).

    # 3. Derive the physical name. With no explicit id this is content-addressed
    # over (model, dim, chunk): the same build spec re-maps to the same store, which
    # is what makes corpus re-ingest idempotent. With an explicit id the caller is
    # naming a *library*, and two libraries that happen to share a build spec are
    # still different data — so the id is folded into the physical name and they get
    # separate Qdrant collections / ES indices instead of aliasing one store.
    desc = chunk_descriptor(chunk.method, chunk.size, chunk.overlap, chunk.params or None)
    # The role fields (#1061) join the content address only when set, so a
    # create that sets none derives the name it derived before.
    physical = collection_name(
        settings.qdrant_collection, emb_model, emb_dim, chunk=desc, name=body.id or None,
        embed=role_identity(role_fields) or None,
    )
    cid = body.id or physical
    # A tenant listed in TENANT_COLLECTIONS creates only ids in its set: the
    # set is the tenant's whole surface on this API, so a collection outside it
    # could be neither read, ingested into nor managed by its creator. An id in
    # the set is one the operator assigned to the tenant, and is created as for
    # anyone else. Decided before the id is looked up anywhere, so the answer is
    # the same for a free id and a taken one. The same 403 family as the
    # creation switch above; like every use of the set it follows the TENANT,
    # whatever role its key carries.
    if not in_collection_set(registry, cid, principal.tenant):
        raise HTTPException(
            403,
            "collection creation is limited to the collection ids assigned to "
            "this tenant (TENANT_COLLECTIONS); supply one of them as 'id', or "
            "ask an operator to create the collection or to add its id to the "
            "tenant's set",
        )
    if is_reserved_collection_id(cid):
        # `default` names the POINTER, not a collection (#276). It used to be
        # unmintable only by accident — a synthetic entry occupied the id, so
        # `registry.has(cid)` below happened to 409. No entry is synthesised any
        # more, so the refusal is explicit: 409, the same answer a taken id
        # gets, because the name is permanently taken — by the pointer.
        raise HTTPException(
            409,
            f"{RESERVED_COLLECTION_ID!r} is reserved: it names the collection a "
            "request resolves to when it omits 'collection' "
            "(DEFAULT_COLLECTION_ID), not a collection you can create. Pick "
            "another id.",
        )
    if registry.has(cid):
        await _raise_id_taken(registry, principal, cid)
    if not body.id:
        # `not body.id`, NOT `body.id is None`: an empty-string id is treated as
        # omitted everywhere else (`cid = body.id or physical` above,
        # `name=body.id or None` in the physical name), so it must also take the
        # content-addressed guard below — otherwise {"id": ""} would skip the
        # alias check this branch exists for.
        # A content-addressed create whose physical store is already served under
        # another registry id (e.g. the default collection, whose derived name
        # folds in the same server defaults) would silently alias that entry's
        # data — refuse instead, and name the way out.
        if any(e.collection == physical for e in registry.entries()):
            # The refusal names only collections the caller already sees — the
            # listing's own rule (collection set ∩ readable). When it sees none
            # of them the answer says the spec is served and names no id.
            sharers = sorted(
                e.id
                for e in await visible_entries(registry, principal)
                if e.collection == physical
            )
            if sharers:
                raise HTTPException(
                    409,
                    f"a collection with this exact build spec already exists as "
                    f"{', '.join(repr(s) for s in sharers)} (content-addressed creates share "
                    f"one physical store per spec); supply an explicit 'id' to mint a "
                    f"separate named library",
                )
            raise HTTPException(
                409,
                "a collection with this exact build spec is already served "
                "(content-addressed creates share one physical store per spec); "
                "supply an explicit 'id' to mint a separate named library",
            )

    # 4. Build the spec from the RESOLVED values (never None for an omitted
    # field), so spec_hash/409 ingest guarding and the manifest stay concrete.
    # A value the spec model refuses is the request's (or the registered
    # model's) problem, answered 422 — never a bare 500.
    try:
        spec = CollectionSpec(
            id=cid,
            label=body.label,
            # The creator, recorded in the SAME durable write as the spec: the
            # startup backfill reads it to repair a lost owner row to THIS subject
            # (private) instead of publishing the collection as legacy.
            owner=principal.tenant,
            collection=physical,
            text_index=physical,
            embedding_api=emb_api,
            embedding_model=emb_model,
            embedding_model_dim=emb_dim,
            embedding_endpoints=emb_endpoints,
            chunk_method=chunk.method,
            chunk_size=chunk.size,
            chunk_overlap=chunk.overlap,
            chunk_params=chunk.params,
            # Only the fields the request set: an omitted one stays None, so
            # the spec (and its JSON registry row) is exactly what it was
            # before these fields existed, and it inherits as before.
            **embed_policy,
            # Always the RESOLVED type (#1059), never "inherit": restores and
            # GoWe loaders re-create the physical collection from this row.
            # Not part of spec_hash or of `physical` above.
            vector_datatype=vector_datatype,
            # Only the role fields that are set (#1061): identity, in
            # spec_hash and `physical` above.
            **role_fields,
        )
    except ValueError as e:  # pydantic ValidationError is a ValueError
        raise HTTPException(status_code=422, detail=f"invalid collection spec: {e}") from None

    # 5. RESERVE the id in the durable store — capacity check and insert as one
    # atomic operation, BEFORE any physical store exists. The store, not this
    # process's registry dict, is the authoritative record: it is what the next
    # startup rebuilds from, what a sibling API process also sees, and what the
    # ingest guard's spec comparison ultimately defends.
    #
    # `reserved`: a shared-surface entry (the synthetic `default` pointer) is a
    # POINTER at a store, not a user-created collection, and it is not a row in
    # the durable registry — so it never shows up in the store's count. Charge it
    # a slot here so the advertised cap still means "this many collections on
    # this instance" (#286 item 4, the other direction of the same off-by-one).
    #
    # The int|None sentinel is load-bearing: MAX_COLLECTIONS=0 means the cap is
    # DISABLED, while a cap fully consumed by reserved slots (MAX_COLLECTIONS=1
    # with a shared surface) must mean REFUSE EVERYTHING. Both would be the int 0.
    #
    # The cap bounds ACTIVE collections (#359): a `dormant` row — evicted to
    # its Workspace archive — holds no slot. At the bound, make room by
    # evicting EXACTLY ONE least-recently-accessed archived collection and
    # reserve again; nothing evictable is 507 (`insufficient_storage` names
    # the per-reason counts). One eviction, one retry, never a loop: a second
    # AT_CAP means a concurrent creator took the freed slot, and evicting
    # again for them would be destruction on someone else's behalf.
    # ONE formula for create and restore admission (#381): `effective_limit`
    # is what `RestoreCapacity.limit()` hands the gate too.
    effective = effective_limit(registry, limit)
    if effective == 0:
        raise _cap_reached(limit)  # refuses everything; eviction would gain nothing
    made_room = False
    while True:
        outcome = await store.create(spec, limit=effective)
        if outcome is CreateOutcome.UNSUPPORTED:
            # No durable store to reserve in (inline/unset collections_json).
            # Fall back to the in-process count — wrong across processes, but
            # so is the registry it is guarding, and refusing to create at all
            # would be worse.
            if limit > 0 and active_count(await store.list_records(), registry) >= limit:
                outcome = CreateOutcome.AT_CAP
        if outcome is not CreateOutcome.AT_CAP:
            break
        if made_room:
            raise insufficient_storage(
                limit, None, why="a concurrent create took the slot the eviction freed; retry",
            )
        await make_room_for_create(request.app.state, registry, store, limit=limit)
        made_room = True
    if outcome is CreateOutcome.DUPLICATE:
        # A sibling process (or the CLI, or a hand-edited file) already holds this
        # id; registry.has(cid) above could not see it. Same leak-safe wording.
        await _raise_id_taken(registry, principal, cid)

    # ...then build the live entry (stores + retriever), register it, and
    # materialize its config manifest.
    #
    # Reserving BEFORE the build inverts the crash window in our favour. Before,
    # a crash between build and put left a PHYSICAL STORE WITH NO SPEC — unowned,
    # un-ACL'd, invisible to the cap, and exactly the orphan ADR-0002 decision 5
    # outlaws. Now a crash leaves a SPEC WITH NO STORE, which the next startup's
    # `build_collection_entry` simply ensures, and whose ownership the backfill
    # repairs from `spec.owner`. Both windows exist; only one of them self-heals.
    #
    # A BUILD FAILURE must withdraw the reservation. Without this the reordering
    # regresses: the spec survives with no owner row, so it consumes a cap slot
    # AND `enforce_access(..., "owner")` refuses everyone but an admin — the
    # creator cannot delete what they just failed to create, until a restart's
    # backfill repairs ownership from `spec.owner`. Repeated failures would let
    # any caller consume the whole budget with collections nobody can remove.
    try:
        built = await build_collection_entry(
            request.app.state.http_client,
            graph_store=request.app.state.graph_store,
            spec=spec,
            # The lifespan's bank of per-collection in-memory stores (#392);
            # absent when the lifespan did not run (in-process tests), in which
            # case a memory-backend store is fresh rather than remembered.
            memory_vector_stores=getattr(
                request.app.state, "memory_vector_stores", None
            ),
        )
    except BaseException:
        # BaseException, not Exception: `asyncio.CancelledError` derives from
        # BaseException, and a cancellation — a client disconnect or a server
        # timeout — is the MOST likely build failure under load, because the
        # build is the slow part (two network round-trips ensuring the Qdrant
        # collection and the ES index). Catching only Exception left exactly the
        # leak this handler exists to prevent.
        if outcome is CreateOutcome.CREATED:
            try:
                # Shielded so the same cancellation cannot also kill the
                # withdrawal it just triggered.
                await asyncio.shield(store.delete(cid))
            except Exception:  # noqa: BLE001 — best-effort; startup rebuilds from the spec
                log.warning(
                    "create %r: the build failed and withdrawing the durable "
                    "reservation also failed; the spec survives and the next "
                    "startup will ensure its stores", cid, exc_info=True,
                )
        raise
    try:
        registry.add(built)
    except KeyError:
        # CREATED proves no durable row existed before us, so the row is ours to
        # withdraw — otherwise this 409 would leave a spec nothing ever claims.
        if outcome is CreateOutcome.CREATED:
            try:
                await store.delete(cid)
            except Exception:  # noqa: BLE001 — the 409 is the caller's answer either way
                log.warning(
                    "create %r: registry collision, and withdrawing the durable "
                    "reservation failed; the spec is orphaned until the next "
                    "startup rebuilds from it", cid, exc_info=True,
                )
        await _raise_id_taken(registry, principal, cid)
    if outcome is CreateOutcome.UNSUPPORTED:
        log.warning(
            "collection %r created in-memory only (no durable collection store); "
            "lost on restart", cid
        )
    materialize_config_manifest_for_spec(spec)

    # 6. Ownership (ADR-0004 decision 4): the creator OWNS the new collection,
    # which is private by default (no public grant — unlike a backfilled legacy
    # one). Written AFTER the durable registry write so the FK-by-convention holds;
    # keyed on principal.tenant (the subject for bearer callers, the deployment
    # tenant for API-key callers). A failure ROLLS THE CREATE BACK (409 residual
    # ACL state / 503 store outage): a 201 whose ownership silently never landed
    # would leave a durable-but-ownerless collection — exactly the shape a later
    # startup could mis-handle. (A crash inside this window self-heals instead:
    # the backfill repairs the owner row from the spec-recorded creator above.)
    try:
        await write_owner_row(
            get_acl_store(), cid, principal.tenant, is_admin=principal.role == ROLE_ADMIN
        )
    except HTTPException:
        registry.remove(cid)
        try:
            await store.delete(cid)
        except Exception:  # noqa: BLE001 — rollback is best-effort; backfill repairs
            log.warning(
                "create %r: rollback of the durable spec failed; the startup "
                "backfill will repair ownership from the recorded creator", cid,
                exc_info=True,
            )
        try:
            delete_manifest(settings.collection_manifest_dir, spec.collection)
        except Exception:  # noqa: BLE001 — a stale config manifest is harmless
            pass
        # ...and drop the physical stores this create just ensured. Without this
        # the rollback leaves exactly the orphan the delete path now refuses to
        # create: `build_collection_entry` ensures the Qdrant collection and the
        # ES index BEFORE the owner row is written, so a 409 (residual owner row
        # for a reused id) or a 503 (ACL store down) left a store pair behind
        # with no registry entry claiming it — and, during an outage, a client
        # loop leaked one pair per attempt while the registry count never moved,
        # which is the same MAX_COLLECTIONS-blind DoS.
        #
        # Guarded by _shared_store_users for the same reason purge is: never
        # destroy a store another entry is serving — and by _routed_store_legs
        # for the same reason again, one scope out: a routed leg may already
        # have held this store before this create touched it, and rolling it
        # back would drop another deployment's data. An orphan store is the
        # cheaper failure than someone else's deleted corpus.
        if not _shared_store_users(registry, built) and not _routed_store_legs(built):
            for obj, op in (
                (built.vector_store, "drop_collection"),
                (built.text_index, "drop_index"),
            ):
                fn = getattr(obj, op, None)
                if fn is None:
                    continue
                try:
                    await fn()
                except Exception:  # noqa: BLE001 — rollback is best-effort
                    log.warning(
                        "create %r: rollback of %s left a physical store behind",
                        cid, op, exc_info=True,
                    )
            # ...and, under vector_backend=memory, the bank entry the build just
            # made — a rolled-back create must not leak one store per attempt.
            _prune_memory_bank(request.app.state, registry, built)
        raise

    # 7. The type Qdrant ACTUALLY stores wins (#1059). The physical collection
    # may already have existed (an operator pre-created it, or a leftover
    # store under this name), and Qdrant cannot convert it, so neither the row
    # nor this response may claim the requested type. The store has already
    # logged the WARNING naming both types (the requested type is explicit);
    # here the row is corrected, best-effort — a failed write leaves the
    # requested type on the row, and the response still reports what is stored.
    stored = getattr(built.vector_store, "stored_vector_datatype", None)
    if stored in QDRANT_VECTOR_DATATYPES and stored != vector_datatype:
        built.vector_datatype = stored
        try:
            ok = await store.set_vector_datatype(cid, stored)
        except Exception as e:  # noqa: BLE001 — the create itself succeeded
            ok = False
            log.warning("create %r: recording the stored vector type %s failed: %s",
                        cid, stored, e)
        log.info(
            "create %r: the physical collection %r already existed and stores %s "
            "vectors, not the requested %s; %s the stored type%s",
            cid, physical, stored, vector_datatype,
            "recorded and returned" if ok else "returned",
            "" if ok else " (the registry row still says the requested type)",
        )

    tenants = readable_tenants(principal.tenant)
    count = await probe_tenant_count(built.vector_store, tenants)
    # A just-created collection is never the pointer target: making it one is a
    # separate, deliberate act (DEFAULT_COLLECTION_ID / a stored preference).
    return _collection_info(
        built, count, is_default=False, record=(await _records_by_id(store)).get(cid)
    )


# --------------------------------------------------------------------------- #
# Restore a dormant collection (#358, phase 2 of #353)
# --------------------------------------------------------------------------- #


class CollectionRestoreResponse(BaseModel):
    collection_id: str
    state: str
    submission_id: str | None = None
    message: str


@router.post(
    "/collections/{collection_id}/restore",
    status_code=202,
    response_model=CollectionRestoreResponse,
)
async def restore_collection(
    collection_id: str,
    principal: Principal = Depends(resolve_principal),
    registry: CollectionRegistry = Depends(get_collections),
    store: CollectionStore = Depends(get_collection_store),
) -> CollectionRestoreResponse:
    """Explicit, owner-or-admin counterpart of the on-access restore.

    A ``dormant`` collection's physical stores are gone; only its archive —
    ``versions/<n>/`` in the owner's Workspace — remains. This lists those
    versions and submits the ``restore-collection`` workflow AS THE CALLER
    (the bearer token authenticates the submission and the engine pre-stages
    every ``ws://`` version directory with it), then watches it: COMPLETED
    flips the row ``restoring → active``; an engine failure returns it to
    ``dormant`` with the error recorded; a verification failure (sha256 /
    ``spec_hash``) marks it ``lost`` with the reason.

    Idempotent — ``restoring`` answers 202 without a second submission (the
    transition is a compare-and-swap, so concurrent callers cannot
    double-submit) and ``active``/``archiving`` answer 202 with nothing to do.
    The swap is the gate's admission (#381): at the active bound one
    least-recently-accessed archived collection is evicted first, exactly as
    for a create, and when nothing can be evicted the answer is **503 +
    Retry-After** ("tenant at capacity") with the row left as it was.
    Unlike the on-access path, which 409s a ``lost`` collection, THIS endpoint
    may retry from ``lost``: it is the owner's way back after repairing the
    archive. A caller without a BV-BRC user token (API key / keyless / another
    issuer) is refused with 400 — a restore is submitted as the user and has no
    other identity to use (``security.gowe_caller``, shared with ingest).
    The ``owner`` action is never lifecycle-gated, so managing a dormant
    collection does not require restoring it first."""
    _refuse_pointer_name(collection_id)
    from ragstack.api.lifecycle import get_lifecycle_gate
    from ragstack.collection_store import (
        ACTIVE,
        ARCHIVING,
        DORMANT,
        LOST,
        RESTORING,
        RestoreAdmission,
    )
    from ragstack.restore import RestoreError

    entry = await resolve_managed(registry, principal, collection_id)

    caller = gowe_caller(principal)  # the one caller rule (api/security.py)
    if caller is None:
        raise HTTPException(
            400,
            "a restore is submitted as the user and needs a BV-BRC bearer (user) "
            "credential; this request carries none (API-key / keyless callers and "
            "other issuers have no Workspace identity)",
        )
    token, _subject = caller
    rec = await store.get(entry.id)
    if rec is None:
        raise HTTPException(
            409,
            f"collection {collection_id!r} is not tracked by the registry "
            "(the settings-derived default has no archive lifecycle)",
        )
    gate = get_lifecycle_gate()
    if gate is None or gate.restorer is None:
        raise HTTPException(503, "restore is not configured on this server (no workflow engine)")

    if rec.state in (ACTIVE, ARCHIVING):
        return CollectionRestoreResponse(
            collection_id=collection_id, state=rec.state,
            message="nothing to restore: the collection's stores are present",
        )
    if rec.state == RESTORING and not gate.is_stale_restore(rec):
        return CollectionRestoreResponse(
            collection_id=collection_id, state=RESTORING,
            message="a restore is already in progress",
        )
    # dormant, lost, or an orphaned `restoring`: CAS from the observed state,
    # within the active bound (the gate's admission — evict one or refuse).
    assert rec.state in (DORMANT, LOST, RESTORING)
    admission = await gate.admit(
        collection_id, expect=rec.state,
        reason=f"restore requested by {principal.tenant} (explicit)",
    )
    if admission.outcome is RestoreAdmission.AT_CAP:
        raise HTTPException(
            503,
            f"collection {collection_id!r} is {rec.state}: tenant at capacity — "
            f"{admission.why}",
            headers={"Retry-After": str(gate.retry_after)},
        )
    if not admission.admitted:
        # Somebody else moved it between our read and our CAS — report what
        # it is now; a concurrent restore is exactly the idempotent case.
        now = await store.get(collection_id)
        return CollectionRestoreResponse(
            collection_id=collection_id, state=now.state if now else rec.state,
            message="state changed concurrently; no new restore submitted",
        )
    try:
        sub_id = await gate.restorer.submit(rec, token)
    except RestoreError as e:
        gate.invalidate(collection_id)
        raise HTTPException(
            502, f"restore of {collection_id!r} could not be submitted: {e} "
                 f"(collection left {e.state})",
        ) from None
    gate.invalidate(collection_id)
    return CollectionRestoreResponse(
        collection_id=collection_id, state=RESTORING, submission_id=sub_id,
        message="restore submitted; reads and ingests answer 503 with Retry-After until it completes",
    )


# --------------------------------------------------------------------------- #
# Graph extraction over an archived version (#350, phase 6 of #201)
# --------------------------------------------------------------------------- #


#: Retry-After (seconds) on the per-owner extraction guard's 429 — the ingest
#: guard's value; a refused caller polls the job it already has.
GRAPH_EXTRACT_RETRY_AFTER = 30


class GraphExtractResponse(BaseModel):
    """Mirror of contracts/schemas/graph_extract_response.json."""

    model_config = ConfigDict(extra="forbid")

    collection_id: str
    version: int
    job_id: str | None = None
    submission_id: str | None = None
    message: str


@router.post(
    "/collections/{collection_id}/graph",
    status_code=202,
    response_model=GraphExtractResponse,
)
async def extract_collection_graph(
    collection_id: str,
    version: int | None = Query(
        default=None, ge=0,
        description="The archived version to extract from (default: the latest chunk version)",
    ),
    principal: Principal = Depends(resolve_principal),
    registry: CollectionRegistry = Depends(get_collections),
    store: CollectionStore = Depends(get_collection_store),
    job_store: JobStore = Depends(get_job_store),
    runner: Any = Depends(get_graph_extract_runner),
) -> GraphExtractResponse:
    """Extract the knowledge graph of ONE archived version of the collection
    (owner or admin): submits ``graph-extract.cwl`` AS THE CALLER over the
    latest chunk version's ``ws://`` directory (or ``?version=n``), which
    extracts triples from its chunks with the LLM, archives them as the
    version's ``triples`` leg (``manifest.graph = true``) and loads them into
    the graph store scoped by ``(tenant, collection)``, within the collection's
    triple budget. Off the ingest critical path by design — one LLM call per
    chunk is ~10x the embed cost — so it never runs unless asked.

    Idempotent per version: a version whose leg already exists (the registry's
    ``graph_archived_versions``, or the archived manifest — trusted only once
    the triples file is stat'ed present at its recorded size, since the engine
    uploads the manifest first and a half-applied delivery says ``graph: true``
    with no file) answers 202 with ``job_id: null`` and no submission. Two
    guards, both **429 + Retry-After**: one extraction per COLLECTION in
    flight, whoever the caller (admins included — two deltas post-staged onto
    the same ``versions/<n>/`` would interleave into an ``ArchiveCorrupt``
    archive), and ``graph_extraction_jobs_per_owner`` per caller (admins
    exempt, logged), like the upload guard. Refusals: no
    BV-BRC bearer (the submission is made as the user) → 401; not the owner →
    403; unknown/unreadable → 404; a collection with no registry row, or one
    not ``active`` (restore it first) → 409; no owner subject / no archive /
    a tombstone or missing version → 400; no engine configured → 503.

    Completion is two-phase: the job completes only once the engine reports
    the leg DELIVERED to ``versions/<n>/`` (post-staging overwrites the
    version's manifest — the one intended overwrite — and adds the triples
    file), and only then is the version recorded in the row's
    ``graph_archived_versions``, the flag eviction's graph drop will be gated
    on (#380). A load refused at the cap fails the job ``graph_cap_exceeded``
    with nothing loaded and nothing archived.
    """
    _refuse_pointer_name(collection_id)
    from ragstack.collection_store import ACTIVE, ARCHIVING
    from ragstack.graph_extract import GraphExtractError

    # The caller rule first (the ingest path's order): a principal that cannot
    # submit as the user is refused before the collection is even looked up —
    # a 401 says nothing about whether the id exists.
    caller = gowe_caller(principal)  # the one caller rule (api/security.py)
    if caller is None:
        raise HTTPException(
            401,
            "graph extraction is submitted as the user and needs a BV-BRC user token "
            "(bearer); API-key / keyless callers and other issuers have no Workspace identity",
        )
    token, _subject = caller
    entry = await resolve_managed(registry, principal, collection_id)
    rec = await store.get(entry.id)
    if rec is None:
        raise HTTPException(
            409,
            f"collection {collection_id!r} is not tracked by the registry "
            "(the settings-derived default has no archive to extract from)",
        )
    if runner is None:
        raise HTTPException(
            503, "graph extraction is not configured on this server (no workflow engine)"
        )
    if rec.state not in (ACTIVE, ARCHIVING):
        raise HTTPException(
            409,
            f"collection {collection_id!r} is {rec.state}: its graph is loaded into a live "
            "collection's scope; restore it first (POST /v1/collections/{id}/restore)",
        )
    try:
        chosen = await runner.choose_version(rec, token, version=version)
    except GraphExtractError as e:
        raise HTTPException(e.status, f"graph extraction of {collection_id!r}: {e}") from None
    if chosen.number in rec.graph_archived_versions or chosen.already_extracted:
        if chosen.number not in rec.graph_archived_versions:
            # The archive REALLY holds the leg (manifest + the triples file at
            # its recorded size — extracted elsewhere, or a watcher that died
            # before recording it): repair the row. A manifest alone never
            # gets here (ChosenVersion.already_extracted), so a half-applied
            # delivery is resubmitted instead of recorded.
            await store.append_graph_version(entry.id, chosen.number)
        return GraphExtractResponse(
            collection_id=collection_id, version=chosen.number,
            message=f"version {chosen.number} already has its graph leg; nothing to do",
        )
    # Per COLLECTION first, no exemption: the archive is the shared resource.
    running = await job_store.active_for_collection(entry.id, kind=KIND_GRAPH)
    if running:
        raise HTTPException(
            429,
            f"a graph extraction of collection {collection_id!r} is already in flight; "
            "poll it (GET /v1/ingest/{job_id}) and retry once it is completed or failed",
            headers={"Retry-After": str(GRAPH_EXTRACT_RETRY_AFTER)},
        )
    if principal.role == ROLE_ADMIN:
        log.info("graph-extract per-owner guard bypassed for admin principal tenant=%r",
                 principal.tenant)
    else:
        active = await job_store.count_active(principal.tenant, kind=KIND_GRAPH)
        if active >= max(1, settings.graph_extraction_jobs_per_owner):
            raise HTTPException(
                429,
                f"a graph extraction of yours is still in flight ({active} of "
                f"{settings.graph_extraction_jobs_per_owner} allowed); poll "
                "GET /v1/ingest/{job_id} and retry once it is completed or failed",
                headers={"Retry-After": str(GRAPH_EXTRACT_RETRY_AFTER)},
            )
    # The residual window (#415). `submit` already fails the job itself on its
    # own two failure paths (a refusing engine, an empty submission id) with
    # better labels, and those STAY — the scope re-reads the row and leaves an
    # already-terminal one alone. What it adds is everything else: the input
    # assembly before submit's own try, the watcher start after it, and a
    # failing `update(status=RUNNING)`. A stranded kind=graph row is worse than
    # a stranded ingest one: it 429s the owner's next extraction of this
    # collection for 6 h AND keeps the collection in `active_collection_ids`,
    # so eviction refuses to touch it.
    async with job_lifecycle(
        job_store, source=f"graph-extract:{entry.id}@{chosen.number}",
        tenant_id=principal.tenant, collection_id=entry.id, kind=KIND_GRAPH,
    ) as job:
        try:
            sub_id = await runner.submit(rec, token, job_id=job.job_id, chosen=chosen)
        except GraphExtractError as e:
            raise HTTPException(
                e.status, f"graph extraction of {collection_id!r} could not be submitted: {e}",
            ) from None
        job.dispatched()  # the watcher `submit` started terminalizes the row
        return GraphExtractResponse(
            collection_id=collection_id, version=chosen.number, job_id=job.job_id,
            submission_id=sub_id,
            message=f"graph extraction of version {chosen.number} submitted; poll "
                    f"GET /v1/ingest/{job.job_id}",
        )


class PurgeFailure(BaseModel):
    """One target the purge could not remove, with the backend's own message.
    Its presence means the physical resource may still exist — the purge does not
    roll back, so this is the operator's to-do list, not a warning to ignore."""

    target: str  # vectors | text_index | graph | manifest
    error: str


class PurgeReport(BaseModel):
    """What a ``purge=true`` delete actually destroyed.

    Deliberately three lists rather than a boolean: a purge touches five
    independent systems (registry, Qdrant, Elasticsearch, the graph store's
    triples for this collection, manifest file) that can each succeed, be
    already-gone, or fail on their own. Reporting them separately is what lets
    a partial failure be *honest* instead of a 500 that hides the deletions
    that did land."""

    collection_id: str
    purged: bool  # false for the default unregister-only delete
    store: str  # the physical Qdrant collection name
    text_index: str  # the physical Elasticsearch index name
    deleted: list[str]  # targets actually removed
    absent: list[str]  # targets that were already gone (idempotent no-op)
    failed: list[PurgeFailure]  # targets that errored — NOT rolled back
    ok: bool  # no failures; the collection and its data are fully gone


# Purge targets, in the order they're attempted. "registry" first because a
# collection whose binding is gone can no longer be queried or ingested into, so
# even a purge that then fails on Qdrant leaves nothing writing new data into the
# store the operator is about to clean up by hand. The store-leg targets
# ("vectors", "text_index", "graph") are named in ops/evict.py (TARGET_*), whose
# drop_stores the purge shares.
_TARGET_REGISTRY = "registry"
_TARGET_MANIFEST = "manifest"


def _shared_store_users(registry: CollectionRegistry, entry: CollectionEntry) -> list[str]:
    """Other registry ids pointing at the same physical Qdrant collection or ES
    index as ``entry``.

    This is the guard that matters (#228): a collection created with an explicit
    id gets its own store, but a *blank*-id (content-addressed) collection shares
    its store with every identically-built collection — and a hand-authored
    ``collections_file`` can alias two ids onto one store deliberately. Purging
    either would silently destroy the other's embeddings, which cost GPU time to
    produce and cannot be recovered from the registry."""
    return sorted(
        e.id
        for e in registry.entries()
        if e.id != entry.id
        and (e.collection == entry.collection or e.es_index() == entry.es_index())
    )


def _routed_store_legs(entry: CollectionEntry) -> list[str]:
    """This entry's legs that live on a ROUTED instance, described for an operator.

    ``_shared_store_users`` one scope out. That guard answers "does another id in
    THIS registry serve this store"; a routing table answers the same question
    across deployments, and answers it "assume yes": ``QDRANT_COLLECTION_ROUTES``
    and ``ES_COLLECTION_ROUTES`` exist precisely to point a collection at an
    instance this deployment does not own — a second Qdrant process holding a
    corpus several tenants read, a cluster that already had the index. A route is
    an operator's statement that the store is somewhere deliberate; nothing in
    the registry records who else is reading it, so a purge cannot be shown to be
    safe and must not be guessed at. The blast radius is the same as #228's and
    strictly larger: another tenant's corpus, unrecoverable from any registry
    here.

    Note what this does NOT refuse: dropping the registry row (``purge=false``).
    That is exactly how a routed collection is meant to be released — the binding
    goes, the shared store stays. This mirrors ``_shared_store_users``: a routed
    leg makes the entry "shared", so it takes the shared branch of BOTH delete
    guards and the pair stays total (see the comment at the call site).

    Keyed the way each table is keyed — the physical collection for Qdrant, the
    physical index for ES — never the registry id.
    """
    legs: list[str] = []
    qroutes = getattr(settings, "qdrant_collection_routes", None) or {}
    eroutes = getattr(settings, "es_collection_routes", None) or {}
    if entry.collection in qroutes:
        legs.append(
            f"its Qdrant collection {entry.collection!r} is routed to "
            f"{qroutes[entry.collection]} by QDRANT_COLLECTION_ROUTES"
        )
    if entry.es_index() in eroutes:
        legs.append(
            f"its Elasticsearch index {entry.es_index()!r} is routed to "
            f"{eroutes[entry.es_index()]} by ES_COLLECTION_ROUTES"
        )
    return legs


def _prune_memory_bank(app_state: Any, registry: CollectionRegistry, entry: CollectionEntry) -> bool:
    """Forget a purged collection's in-memory vector store (#392, #644 review).

    Under ``vector_backend=memory`` every physical collection's store lives in
    ``app.state.memory_vector_stores`` for the process, so that an UNREGISTERED
    collection (``purge=false``) keeps its chunks the way a Qdrant collection
    outlives its registry binding. A PURGED one must not: a purged Qdrant
    collection is gone, and keeping the emptied object around let 200
    create+purge cycles leave 200 dead stores in the bank.

    Pops the entry's physical name only when the bank's object IS this entry's
    store (never a Qdrant entry, never a name someone else re-seeded), when no
    remaining registry entry still claims that name (aliases share the object;
    the purge guard already refuses that case, so this is belt and braces), and
    never the seeded settings-derived store, which ``app.state.vector_store``
    and the default pipeline hold by reference for the process. Returns whether
    an entry was removed. ``app_state`` is duck-typed: without a bank there is
    nothing to prune."""
    bank = getattr(app_state, "memory_vector_stores", None)
    if not bank:
        return False
    name = entry.collection
    if bank.get(name) is not entry.vector_store:
        return False
    if bank[name] is getattr(app_state, "vector_store", None):
        return False
    if any(e.collection == name for e in registry.entries() if e.id != entry.id):
        return False
    del bank[name]
    return True


async def _purge_physical(
    entry: CollectionEntry, report: PurgeReport, *, graph_store: Any = None,
) -> None:
    """Drop this collection's physical stores, its triples + manifest, recording
    each outcome on ``report``. Never raises and never rolls back: a Qdrant drop
    that succeeded cannot be undone by an ES failure, so pretending otherwise
    would be a lie. Each target is independent, so one failure must not skip
    the rest.

    ``graph_store`` is the app's single graph backend (``None`` when disabled,
    and then no ``graph`` target is reported). Its delete is COLLECTION-WIDE —
    every tenant's triples stamped with this collection — because the store
    drops are: a reused collection name must not inherit the previous owner's
    edges (#295), and a co-writer's edges are as gone as their chunks."""
    # The store legs share the eviction path's drop (ops/evict.drop_stores) so
    # "dropped" cannot mean two things; the target names are the same.
    deleted, absent, failed = await drop_stores(entry, graph_store=graph_store)
    report.deleted.extend(deleted)
    report.absent.extend(absent)
    report.failed.extend(PurgeFailure(target=t, error=e) for t, e in failed)
    try:
        removed = delete_manifest(settings.collection_manifest_dir, entry.collection)
    except Exception as e:  # noqa: BLE001 — e.g. a read-only manifest dir
        log.warning("purge %r: manifest delete failed: %s", entry.id, e)
        report.failed.append(PurgeFailure(target=_TARGET_MANIFEST, error=f"{type(e).__name__}: {e}"))
    else:
        (report.deleted if removed else report.absent).append(_TARGET_MANIFEST)


@router.delete(
    "/collections/{collection_id}",
    response_model=None,
    responses={
        200: {"model": PurgeReport, "description": "Purged — see the report for what was removed"},
        204: {"description": "Registry binding removed; physical stores untouched"},
    },
)
async def delete_collection(
    collection_id: str,
    request: Request,
    principal: Principal = Depends(resolve_principal),
    purge: bool = Query(
        False,
        description=(
            "Also delete the physical Qdrant collection, the Elasticsearch index, the "
            "collection's knowledge-graph triples and the provenance manifest. Default "
            "false: unregister only (the binding, not the data)."
        ),
    ),
    registry: CollectionRegistry = Depends(get_collections),
    store: CollectionStore = Depends(get_collection_store),
) -> Response:
    """Remove a collection registry entry (owner or admin).

    ADR-0003: a user manages their own private collections, so this is no longer
    admin-only — the caller must OWN the collection, or be an admin (whose bypass
    is the one logged branch in :func:`resolve_access`). The gate runs through the
    ownership seam like every other, with the ``owner`` action.

    ``purge=false`` (the default) drops the *binding* only — the underlying Qdrant
    collection and ES index survive with all their chunks. 204, no body.

    ``purge=true`` additionally destroys the data: the physical Qdrant collection,
    the Elasticsearch index and the provenance manifest. **Irreversible** — the
    embeddings are gone and re-creating them costs another ingest. 200 with a
    :class:`PurgeReport` of what was removed, what was already absent, and what
    failed; a partial failure is reported, never rolled back and never hidden
    behind a 500.

    Purge is refused (409) for the default collection, and for a collection whose
    physical store is still referenced by another registry entry — that entry's
    data is not this caller's to destroy (owning a registry id is not owning the
    physical store it may share content-addressed with others).

    It is refused (409) for the same reason when either leg is ROUTED — the
    Qdrant collection through ``QDRANT_COLLECTION_ROUTES`` or the ES index
    through ``ES_COLLECTION_ROUTES``. A route names an instance this deployment
    does not own, whose other readers this registry cannot enumerate, so the
    purge cannot be shown to be safe. ``purge=false`` still works and is the
    intended way to release a routed collection: the binding goes, the shared
    store stays.

    Deleting also revokes every ACL row of the collection (the owner row and all
    shares, softly — audit history survives), so a later collection reusing the
    same id starts with a clean slate instead of inheriting the deleted one's
    owner or ``public`` grant.
    """
    if is_reserved_collection_id(collection_id):
        # The pointer's own name. There is nothing to delete under it, and
        # resolving it through to the target would delete a collection the
        # caller never named. Names no id, for the same reason
        # `_refuse_pointer_name` doesn't (#422): this guard fires BEFORE any ACL
        # check, so echoing the global pointer target here told an arbitrary
        # caller which collection it is.
        raise HTTPException(
            409,
            f"{RESERVED_COLLECTION_ID!r} is the pointer name, not a collection; "
            "name the collection id explicitly (GET /v1/collections lists your "
            "collections and the id an omitted 'collection' resolves to for you)",
        )
    # Resolve, then the owner check, then every 409 guard below: a guard's
    # answer is for a caller who may administer the collection, and every
    # other caller gets the one unknown-collection answer (#1029).
    # Owner-or-admin: 403 for a non-owner, 503 if the ACL store can't answer.
    entry = await resolve_managed(registry, principal, collection_id)

    # TWO guards, because this used to be one by accident. The pointer target and
    # the legacy shared surface were always the same entry, so `== default_id`
    # incidentally protected the flagship corpus. Repoint the pointer and that
    # protection moves with it — leaving the shared surface deletable (and
    # purgeable: drop_collection on a multi-million-point Qdrant collection and
    # its ES index).
    if entry.is_shared_surface:
        raise HTTPException(
            409,
            "cannot delete the shared collection: it is the settings-derived "
            "corpus this server was configured to serve, not a collection this "
            "API created",
        )
    if collection_id == registry.default_id:
        # Name the way out. Before the pointer was configurable this could only
        # ever be the synthetic entry; now it can be a real, user-owned
        # collection, and its owner would otherwise have no recourse at all.
        raise HTTPException(
            409,
            f"{collection_id!r} is the collection requests resolve to when they "
            "omit 'collection'; repoint DEFAULT_COLLECTION_ID before deleting it",
        )

    # BOTH guards sit AFTER the owner gate, deliberately: a 409 that fires for a
    # caller who cannot read the collection would be an existence oracle for a
    # stranger's private id (see api/access.py's leak-safe posture).
    #
    # They use the SAME predicate, so they are exact complements and the pair is
    # provably total: whichever way `_shared_store_users` answers, exactly one of
    # the two forms is permitted. An earlier version tested the two legs with
    # `and` here while `_shared_store_users` uses `or`, which left a half-shared
    # entry (one leg claimed, one not) refused BOTH ways and therefore
    # undeletable. Keep these in lockstep.
    #
    # A ROUTED leg counts as shared for both guards, for the same reason and with
    # the same totality requirement: routing points a leg at an instance this
    # deployment does not own, so purge is refused — but the unregister branch
    # must then ACCEPT it, or a routed collection would be refused both ways and
    # become undeletable. Hence `shared` below, used by both tests.
    #
    # Between them they make ADR-0002 decision 5 — "a physical index has exactly
    # one registry entry" — TOTAL. #279 enforced the "not two" half at registry
    # build. This is the "not zero" half: unregistering the last entry for a
    # store leaves data that no entry claims, and therefore that no ACL governs.
    # deps.py already refuses that state at startup ("serving it under NO id is
    # worse"); the delete path used to manufacture it at runtime, on request.
    sharers = _shared_store_users(registry, entry)
    routed = _routed_store_legs(entry)
    shared = bool(sharers) or bool(routed)
    if purge and sharers:
        raise HTTPException(
            409,
            f"cannot purge collection {collection_id!r}: its physical store "
            f"({entry.collection}) is also used by {', '.join(repr(s) for s in sharers)}, "
            f"and purging would destroy their data too. Unregister it instead "
            f"(purge=false), or purge the other collections first.",
        )
    if purge and routed:
        raise HTTPException(
            409,
            f"cannot purge collection {collection_id!r}: {'; '.join(routed)}. A "
            "routed store lives on an instance this deployment does not own and "
            "may be read by other deployments, none of which this registry can "
            "see — so a purge here could destroy a corpus that is not this "
            "collection's to destroy. Unregister it instead (purge=false), which "
            "drops the registry entry and leaves the store; to really delete the "
            "data, remove the route first and purge on the deployment that owns "
            "the instance.",
        )
    if not purge and not shared:
        raise HTTPException(
            409,
            f"cannot unregister collection {collection_id!r} without purging: no "
            f"other registry entry claims its physical store ({entry.collection}) "
            f"or text index ({entry.es_index()}), so dropping the binding would "
            "leave that data with no registry entry — and therefore no ACL "
            "governing who may read it (ADR-0002 decision 5). Delete the data too "
            "with ?purge=true, or leave the collection registered.",
        )

    # Revoke the collection's ACL rows (owner + every share) BEFORE the registry
    # entry goes away: the id namespace is reusable, so a stale active owner row
    # would hand ownership of the NEXT collection minted under this id to today's
    # owner (hijack), and a stale `public read` row would silently publish it.
    # A store outage 503s here and aborts with the registry intact (fail closed);
    # retrying the delete is safe.
    await revoke_collection_acl(get_acl_store(), entry.id, principal.tenant)

    if not registry.remove(collection_id):  # pragma: no cover — resolve() just succeeded
        raise unknown_collection(collection_id, reason="miss")
    await store.delete(collection_id)

    if not purge:
        return Response(status_code=204)

    report = PurgeReport(
        collection_id=collection_id,
        purged=True,
        store=entry.collection,
        text_index=entry.es_index(),
        deleted=[_TARGET_REGISTRY],
        absent=[],
        failed=[],
        ok=True,
    )
    await _purge_physical(
        entry, report, graph_store=getattr(request.app.state, "graph_store", None),
    )
    # The registry row is already gone (removed above), so the alias check in
    # here sees exactly the entries that would still be served by this store.
    _prune_memory_bank(request.app.state, registry, entry)
    report.ok = not report.failed
    log.info(
        "purged collection %r (store=%s): deleted=%s absent=%s failed=%s",
        collection_id, entry.collection, report.deleted, report.absent,
        [f.target for f in report.failed],
    )
    return JSONResponse(status_code=200, content=report.model_dump())


# --------------------------------------------------------------------------- #
# Collection shares (issue #244) — grant / list / revoke, owner-or-admin
# --------------------------------------------------------------------------- #

#: Reserved literals that expand to the built-in world-readable ``public`` group
#: server-side. Sharing with everyone is ``GRANT read TO public`` (ADR-0004
#: decision 4); it is never a user grantee and is never prefixed with an issuer.
_PUBLIC_LITERALS = frozenset({"@public", "public"})

#: Default issuer for a bare (unprefixed) grantee username. A share dialog sends
#: an email-shaped BV-BRC username (e.g. ``alice@patricbrc.org``); the stored
#: subject MUST be ``bvbrc:<username>`` or it will never match the caller's
#: principal at read time. A grantee that already contains ``':'`` is taken to be
#: a full ``issuer:subject`` string as-is — the server does NOT guess an OIDC
#: subject from a bare username (bare names are BV-BRC only).
_DEFAULT_ISSUER = "bvbrc"

#: Reserved prefixes naming a RAGStack group by id as a grantee. Intercepted
#: BEFORE the generic ``':' → user`` branch so a bare ``group:<id>`` cannot be
#: mis-parsed as an ``issuer='group'`` user subject. Mirrors ``@public``.
_GROUP_PREFIXES = ("@group:", "group:")

#: Reserved prefix naming a SERVICE ACCOUNT (issue #258) as a user grantee: the
#: subject after it is kept verbatim and, being colon-free, stays in the machine
#: namespace instead of being qualified to ``bvbrc:<value>``.
#:
#: It has to be explicit. A service subject is colon-free by construction, and a
#: bare colon-free grantee is exactly what the share dialog sends for a BV-BRC
#: username — so without a prefix the two are indistinguishable strings, and the
#: default-issuer rule (which the UI depends on) would qualify every service
#: grant into a federated subject that can never authenticate: an inert grant.
#:
#: Only the ``@``-sigil form is accepted, unlike ``@group:``/``group:``. A bare
#: ``service:x`` would shadow a federated subject whose issuer is literally
#: ``service`` and silently retarget the grant into the machine namespace, and
#: nothing needs the bare spelling.
_SERVICE_PREFIX = "@service:"


class ShareGrantRequest(BaseModel):
    """POST body for granting a share. v1 is deliberately minimal and read-only:
    ``grant_option`` (WITH GRANT OPTION) and ``owner`` grants are NOT exposed —
    ownership is transferred, never granted, through its own flow."""

    model_config = ConfigDict(extra="forbid")

    grantee: str = Field(
        ...,
        min_length=1,
        description=(
            "Who to share with. Either the literal '@public'/'public' (→ the "
            "built-in public group, read-only), '@group:<id>' (a RAGStack group), "
            "'@service:<subject>' (a service account, kept colon-free), a full "
            "'issuer:subject' string (kept verbatim), or a bare BV-BRC username "
            "which is prefixed to 'bvbrc:<username>'. The resolved subject is "
            "echoed back so a typo is visible — a typo'd grantee is otherwise an "
            "unclaimable grant."
        ),
    )
    permission: str = Field(
        PERM_READ,
        description="v1 accepts 'read' only; 'write'/'owner' are rejected.",
    )
    issuer: str = Field(
        _DEFAULT_ISSUER,
        description="Issuer used to qualify a bare username (default 'bvbrc').",
    )


class ShareInfo(BaseModel):
    """One share row, as surfaced by the API. ``grant_option`` is omitted (not
    settable in v1); ``active`` is derived from ``revoked_at``."""

    id: str
    collection_id: str
    grantee_type: str  # 'user' | 'group'
    grantee_id: str  # subject (user) or group id ('public' for the public group)
    permission: str
    granted_by: str
    granted_at: str
    revoked_by: str
    revoked_at: str
    active: bool


class SharesResponse(BaseModel):
    shares: list[ShareInfo]
    owner: str | None = None


def _share_info(rec: ShareRecord) -> ShareInfo:
    return ShareInfo(
        id=rec.id,
        collection_id=rec.collection_id,
        grantee_type=rec.grantee_type,
        grantee_id=rec.grantee_id,
        permission=rec.permission,
        granted_by=rec.granted_by,
        granted_at=rec.granted_at,
        revoked_by=rec.revoked_by,
        revoked_at=rec.revoked_at,
        active=rec.active,
    )


def _resolve_grantee(grantee: str, issuer: str) -> tuple[str, str]:
    """Map a grantee input to ``(grantee_type, grantee_id)``.

    - '@public'/'public' → (group, 'public'); never prefixed.
    - '@group:<id>'/'group:<id>' → (group, '<id>'); a named group by id.
    - '@service:<subject>' → (user, '<subject>'); a service account, kept
      COLON-FREE. This is the only input that yields a colon-free user subject,
      and it is what makes a service account (#258) reachable as a grantee at
      all: its subject IS its API-key tenant, so qualifying it with an issuer
      would produce a federated subject nothing ever authenticates as — a grant
      that silently never applies.
    - contains ':' → (user, <verbatim full subject>).
    - otherwise → (user, '<issuer>:<username>').

    Raises :class:`HTTPException` 422 on an empty/whitespace grantee, an empty
    group id, an empty or colon-bearing service subject, a blank issuer for a
    bare username, or a full 'issuer:subject' whose issuer or subject half is
    empty (':', 'bvbrc:', ':alice' — a degenerate, unclaimable grant). Group
    *existence* is validated by the caller (:func:`create_share`), not here —
    this stays a pure string mapping. Service-account *registration* is NOT
    validated either: registration is opt-in, so an operator may share with a
    configured API-key tenant that was never registered, exactly as a share may
    name a user who has never logged in."""
    g = grantee.strip()
    if not g:
        raise HTTPException(422, "grantee must not be empty or whitespace")
    if g in _PUBLIC_LITERALS:
        return GRANTEE_GROUP, PUBLIC_GROUP
    # A named group by id — intercepted before the generic ':' user branch so a
    # bare 'group:<id>' is never parsed as an issuer='group' user subject.
    for pref in _GROUP_PREFIXES:
        if g.startswith(pref):
            gid = g[len(pref):].strip()
            if not gid:
                raise HTTPException(
                    422, "a '@group:<id>' grantee must name a non-empty group id"
                )
            return GRANTEE_GROUP, gid
    # A service account by subject — also before the ':' branch, and the one
    # place a user subject stays unqualified.
    if g.startswith(_SERVICE_PREFIX):
        svc = g[len(_SERVICE_PREFIX):].strip()
        if not svc:
            raise HTTPException(
                422, f"a '{_SERVICE_PREFIX}<subject>' grantee must name a "
                "non-empty service subject"
            )
        if ":" in svc:
            # Would forge a federated grantee through the machine-namespace
            # door ('@service:bvbrc:alice' → 'bvbrc:alice'). Service subjects
            # are colon-free; say so rather than quietly crossing namespaces.
            raise HTTPException(
                422,
                f"service subject {svc!r} must be colon-free: ':' is reserved for "
                "federated 'issuer:sub' identities; grant to one of those by "
                "passing the full subject instead",
            )
        if svc in RESERVED_SERVICE_SUBJECTS:
            # This branch is the ONLY input that yields a colon-free user
            # grantee, so without this check '@service:default' would grant to
            # the fallback tenant EVERY unmapped API key resolves to — an
            # unrestricted '@public' wearing a single-account name, and one the
            # share dialog would echo back as an innocuous 'default'. Registration
            # refuses these subjects in two places; granting must too.
            raise HTTPException(
                422,
                f"{svc!r} is a reserved tenant, not a service account: "
                f"{sorted(RESERVED_SERVICE_SUBJECTS)} are the shared fallback "
                "tenants unmapped keys resolve to, so granting to one would share "
                "with every such caller. Use '@public' if that is the intent",
            )
        return GRANTEE_USER, svc
    if ":" in g:
        # Already a full 'issuer:subject' string (a UI share dialog may still send
        # a bare username, handled below) — keep it verbatim, but reject a
        # degenerate half: an empty issuer or subject can never match a principal
        # at read time, so it would silently create an unclaimable grant (the exact
        # failure the resolved-subject echo exists to prevent).
        issuer_part, _, subject_part = g.partition(":")
        if not issuer_part.strip() or not subject_part.strip():
            raise HTTPException(
                422,
                "a full 'issuer:subject' grantee must have a non-empty issuer and "
                "subject",
            )
        return GRANTEE_USER, g
    iss = issuer.strip()
    if not iss:
        raise HTTPException(422, "issuer must not be empty for a bare username")
    return GRANTEE_USER, f"{iss}:{g}"


@router.get(
    "/collections/{collection_id}/shares",
    response_model=SharesResponse,
)
async def list_shares(
    collection_id: str,
    principal: Principal = Depends(resolve_principal),
    include_revoked: bool = Query(
        False,
        description="Include soft-revoked rows (audit history). Default: active only.",
    ),
    registry: CollectionRegistry = Depends(get_collections),
) -> SharesResponse:
    """List a collection's shares (owner-or-admin).

    Gated on the ``owner`` action through the ONE seam — only the owner (or an
    admin, whose bypass is logged) may enumerate a collection's grantees, so the
    share list never leaks who a private collection is shared with. A non-owner
    who can read it gets 403; one who cannot gets 404 (existence not leaked); a
    store outage is 503 (fail closed)."""
    _refuse_pointer_name(collection_id)
    entry = await resolve_managed(registry, principal, collection_id)

    store = get_acl_store()
    try:
        rows = await store.shares_for(entry.id, include_revoked=include_revoked)
        owner = await store.owner_of(entry.id)
    except HTTPException:
        raise
    except Exception as e:  # noqa: BLE001 — fail closed on any store outage
        raise HTTPException(
            503, "authorization store unavailable; refusing to serve (fail closed)"
        ) from e
    return SharesResponse(shares=[_share_info(r) for r in rows], owner=owner)


@router.post(
    "/collections/{collection_id}/shares",
    response_model=ShareInfo,
    status_code=201,
    dependencies=[Depends(bound_json_body), Depends(rate_limited("shares"))],
)
async def create_share(
    collection_id: str,
    req: ShareGrantRequest,
    principal: Principal = Depends(resolve_principal),
    registry: CollectionRegistry = Depends(get_collections),
) -> ShareInfo:
    """Grant a share on a collection (owner-or-admin).

    v1 rules, enforced server-side:

    - ``permission`` is ``read`` only. ``owner`` is rejected (ownership is
      transferred, not granted); ``write`` and anything else is rejected too.
    - a user grantee may be a full ``issuer:subject`` string OR a bare BV-BRC
      username (prefixed to ``bvbrc:<username>``); the literal ``@public`` /
      ``public`` maps to the built-in public group (read-only).
    - a **service account** (#258) is named ``@service:<subject>``, which keeps
      the subject colon-free. Without that prefix a bare subject would be
      qualified to ``bvbrc:<subject>`` — a federated identity the machine
      account can never authenticate as, i.e. a grant that silently never
      applies. The echoed ``grantee_id`` shows which namespace it landed in.
    - sharing with a user who has never logged in pre-provisions a users row
      (``ensure_provisional``) so the FK-by-convention holds; there is NO way to
      verify a BV-BRC username exists first, so the grant is best-effort on an
      unverifiable identifier — the resolved subject is echoed back so a typo is
      visible.

    ``grant_option`` is not exposed (defaults false). A duplicate active grant is
    a 409. A 404 hides an unknown/unreadable collection; 403 a readable non-owned
    one; 503 a store outage."""
    _refuse_pointer_name(collection_id)
    entry = await resolve_managed(registry, principal, collection_id)

    perm = (req.permission or PERM_READ).strip()
    if perm == PERM_OWNER:
        raise HTTPException(
            400,
            "ownership is transferred, not granted; use "
            f"POST /v1/collections/{entry.id}/owner",
        )
    if perm != PERM_READ:
        raise HTTPException(
            422, f"v1 shares are read-only; permission {perm!r} is not allowed"
        )

    grantee_type, grantee_id = _resolve_grantee(req.grantee, req.issuer)

    store = get_acl_store()

    if grantee_type == GRANTEE_GROUP and grantee_id != PUBLIC_GROUP:
        # A group grantee is RAGStack-native and therefore verifiable — unlike a
        # BV-BRC username. Validate it exists (and is active) so a typo'd id is a
        # 422 echoing the resolved id, not an unclaimable grant nobody belongs to.
        # (The store keeps group grants read-only via the API perm check above;
        # write/owner resolution is owner-only regardless — authz.py.)
        try:
            group = await get_group_store().get_group(grantee_id)
        except HTTPException:
            raise
        except Exception as e:  # noqa: BLE001 — fail closed on any store outage
            raise HTTPException(
                503, "authorization store unavailable; refusing to serve (fail closed)"
            ) from e
        if group is None or not group.active:
            raise HTTPException(
                422, f"unknown group {grantee_id!r}; create it via POST /v1/groups first"
            )

    if grantee_type == GRANTEE_USER:
        # A read grant to the collection's own owner is a trivial no-op (the owner
        # already holds every permission) — reject it so it isn't a redundant row.
        try:
            owner = await store.owner_of(entry.id)
        except HTTPException:
            raise
        except Exception as e:  # noqa: BLE001 — fail closed
            raise HTTPException(
                503, "authorization store unavailable; refusing to serve (fail closed)"
            ) from e
        if owner is not None and owner == grantee_id:
            raise HTTPException(
                409, f"{grantee_id!r} already owns collection {entry.id!r}"
            )
        # Pre-provision the grantee's users row so shares.grantee/granted_by
        # resolve to a real row (mirror write_owner_row). The issuer is taken from
        # the subject itself (e.g. 'bvbrc' for 'bvbrc:alice@…'); an absent user row
        # is not fatal to the grant. There is NO BV-BRC existence check to reuse —
        # a typo'd username is stored as a provisional user that never matches.
        ep = getattr(store, "ensure_provisional", None)
        if ep is not None:
            # A colon-free subject is a SERVICE account (@service:…): we are its
            # issuer, so the row's issuer is '' — exactly what
            # ``_new_service_account`` writes. Splitting on ':' would otherwise
            # record the subject itself as its own issuer.
            grantee_issuer = (
                (grantee_id.split(":", 1)[0] or _DEFAULT_ISSUER)
                if ":" in grantee_id
                else ""
            )
            try:
                await ep(grantee_id, grantee_issuer)
            except Exception:  # noqa: BLE001 — provisioning is best-effort
                log.warning(
                    "share: ensure_provisional(%s) failed", grantee_id, exc_info=True
                )

    try:
        rec = await store.grant(
            entry.id, grantee_type, grantee_id, perm, granted_by=principal.tenant
        )
    except ShareInvariantError as e:
        # Duplicate active grant / public-write / owner-to-group / unknown
        # vocabulary all surface here as an invariant violation.
        raise HTTPException(409, str(e)) from e
    except HTTPException:
        raise
    except Exception as e:  # noqa: BLE001 — fail closed on any store outage
        raise HTTPException(
            503, "authorization store unavailable; refusing to serve (fail closed)"
        ) from e
    return _share_info(rec)


@router.delete(
    "/collections/{collection_id}/shares/{share_id}",
    status_code=204,
    response_model=None,
)
async def revoke_share(
    collection_id: str,
    share_id: str,
    principal: Principal = Depends(resolve_principal),
    registry: CollectionRegistry = Depends(get_collections),
) -> Response:
    """Revoke a share (owner-or-admin). Soft + recursive via the store.

    The un-publish of a public collection is just DELETE of its ``public`` share.
    Revocation cascades along ``granted_by`` chains (ADR-0004 decision 5); the row
    count revoked is logged, and 204 is returned.

    The store's ``revoke`` looks a share up by id ALONE — it is not scoped to the
    collection — so the share is first verified to belong to ``{collection_id}``;
    a mismatch (or unknown id) is a 404, never a cross-collection revoke. The
    active owner row is not revocable through this endpoint (that would strip
    ownership; use delete/transfer)."""
    _refuse_pointer_name(collection_id)
    entry = await resolve_managed(registry, principal, collection_id)

    store = get_acl_store()
    try:
        history = await store.shares_for(entry.id, include_revoked=True)
    except HTTPException:
        raise
    except Exception as e:  # noqa: BLE001 — fail closed
        raise HTTPException(
            503, "authorization store unavailable; refusing to serve (fail closed)"
        ) from e
    match = next((s for s in history if s.id == share_id), None)
    if match is None:
        # Unknown id, OR a share of a DIFFERENT collection — both 404 so this
        # endpoint can never revoke another collection's share via a mismatched
        # path (the store itself does not scope by collection).
        raise HTTPException(
            404, f"unknown share {share_id!r} on collection {collection_id!r}"
        )
    if match.permission == PERM_OWNER and match.active:
        raise HTTPException(
            409,
            "the owner row is not revocable via the share API; delete the "
            f"collection or transfer it (POST /v1/collections/{entry.id}/owner)",
        )

    try:
        revoked = await store.revoke(share_id, revoked_by=principal.tenant)
    except ShareNotFoundError:
        raise HTTPException(
            404, f"unknown share {share_id!r} on collection {collection_id!r}"
        ) from None
    log.info(
        "revoked share %s on %r (cascade revoked %d row(s)) by %s",
        share_id, entry.id, len(revoked), principal.tenant,
    )
    return Response(status_code=204)


# --------------------------------------------------------------------------- #
# Ownership transfer (issue #280) — the flow the shares endpoint points at
# --------------------------------------------------------------------------- #


class OwnerTransferRequest(BaseModel):
    """POST body for handing a collection to a new owner. ``subject`` takes the
    SAME grantee vocabulary as :class:`ShareGrantRequest.grantee` — one
    resolution rule for both, so ``@service:<subject>`` / a full
    ``issuer:subject`` / a bare BV-BRC username mean here exactly what they mean
    there. Group forms (``@public``, ``@group:<id>``) parse fine and are then
    refused: ownership is a user's, never a group's."""

    model_config = ConfigDict(extra="forbid")

    subject: str = Field(
        ...,
        min_length=1,
        description=(
            "The new owner. A full 'issuer:subject' string (kept verbatim), "
            "'@service:<subject>' (a service account, kept colon-free), or a bare "
            "BV-BRC username prefixed to 'bvbrc:<username>'. Group forms "
            "('@public', '@group:<id>') are rejected — ownership is users only. "
            "The resolved subject is echoed back as 'owner' so a typo is visible "
            "BEFORE it becomes an unreachable collection."
        ),
    )
    issuer: str = Field(
        _DEFAULT_ISSUER,
        description="Issuer used to qualify a bare username (default 'bvbrc').",
    )


class OwnerTransferResponse(BaseModel):
    """What the transfer actually did — deliberately explicit about the OUTGOING
    owner, because both possible policies are surprising when they are silent."""

    collection_id: str
    owner: str  # resolved subject of the new owner (echo — a typo is visible here)
    previous_owner: str  # the outgoing subject, whose owner row was soft-revoked
    revoked_share_id: str  # id of that row; still readable via ?include_revoked=true
    previous_owner_retains_read: bool | None
    share: ShareInfo  # the new, active owner row


async def _get_user_record(store: AclStore, subject: str) -> UserRecord | None:
    """``AclStore`` is documented (``acl_store.py``'s own module docstring) to
    always ALSO satisfy ``UserStore`` — one store object, one database, both
    tables — but ``get`` isn't declared on the narrower ``AclStore`` Protocol
    itself, so mypy can't see it through that type. ``cast``, not a runtime
    ``getattr`` guard: every real backend has it (this is a compile-time
    typing gap, not a genuine "maybe absent" case like ``ensure_provisional``
    elsewhere in this file, which IS optional)."""
    return await cast(Any, store).get(subject)


@router.post(
    "/collections/{collection_id}/owner",
    response_model=OwnerTransferResponse,
)
async def transfer_collection_owner(
    collection_id: str,
    req: OwnerTransferRequest,
    principal: Principal = Depends(resolve_principal),
    registry: CollectionRegistry = Depends(get_collections),
) -> OwnerTransferResponse:
    """Transfer ownership of a collection to another user (owner-or-admin).

    This is the flow ``POST /v1/collections/{id}/shares`` refuses ``permission:
    owner`` in favour of. Ownership is not a grant you add — there is exactly ONE
    active owner row per collection (the ``shares_active_owner`` partial unique
    index), so handing a collection over is a revoke+grant *pair* that must be
    atomic. It runs through :meth:`AclStore.transfer_owner`, which does both
    inside one transaction on every backend; this endpoint never touches SQL.

    **POST, not PATCH.** PATCH means "merge this partial representation into the
    resource", and there is no ``GET /v1/collections/{id}/owner`` document to
    merge into. What happens here is a state *transition* with audit side effects
    — one row soft-revoked, one row appended — and it is not idempotent: replaying
    it is a 409, not a no-op. That is a POST-shaped action, and it matches the
    verb the sibling share-grant endpoint already uses.

    **The outgoing owner loses access** (unless something else grants it back).
    Their owner row is soft-revoked — never deleted, ADR-0004 decision 6, so the
    handover stays in the audit trail — and no consolation ``read`` grant is
    minted for them. Three reasons: (1) a consolation grant would be a SECOND
    write outside ``transfer_owner``'s transaction, and a crash between the two
    would leave a state no invariant describes, with no rollback for an already
    committed transfer; (2) every permission in this system comes from an
    explicit row with a real ``granted_by`` — a row the system invented on the
    actor's behalf would be a grant nobody asked for, still active, that the new
    owner must discover and revoke; and (3) the common reason to transfer
    (offboarding, a mis-assigned collection) is exactly the case where a silent
    residual read is the leak. Re-granting is one explicit, audited call:
    ``POST /v1/collections/{id}/shares {"grantee": "<previous owner>"}``.

    So that this is not *silent* either way, the response states it: the outgoing
    ``previous_owner``, the ``revoked_share_id`` of their now-revoked row, and
    ``previous_owner_retains_read`` — re-evaluated through the ONE authorization
    seam after the transfer, so it accounts for an independent share, group
    membership or a ``public`` grant. It is evaluated as an ordinary user (an
    admin keeps access through the admin bypass regardless), and is ``null`` if
    the store could not answer — the transfer itself had already committed.

    Transfer is deliberately NON-cascading (ADR-0004): every other share on the
    collection survives the handover untouched.

    Statuses: 400 for a group subject; 404 for an unknown collection or one the
    caller cannot read (unreadable == unknown — the same leak-safe posture as the
    share endpoints); 403 for a readable collection the caller does not own; 409
    for a subject that already owns it, a collection with no active owner row to
    transfer from, or the incoming subject already at/over
    ``MAX_COLLECTIONS_PER_OWNER`` (issue #290 — structured ``{owned, limit}``
    detail; the source keeps ownership, and this is what blocks both the
    create-at-limit/transfer-away/create-again evasion and quota-poisoning a
    colleague; the RECIPIENT's admin-ness exempts, not the acting principal's —
    an admin actor cannot use this endpoint to push a non-admin colleague over
    their own quota); 422 for a malformed subject, OR (non-admin actor only,
    issue #290) a recipient who has never signed in and is not a registered
    service account — refused before any row is minted for them, since a
    never-seen subject's owned count is always 0 and would otherwise make the
    quota fully evadable; 503 for a store outage (fail closed).
    """
    _refuse_pointer_name(collection_id)
    # Current-owner OR admin. enforce_access already admits admin (the logged
    # bypass in resolve_access) and already maps a denial to 403-if-readable /
    # 404-otherwise, so an unknown id and an unreadable one are indistinguishable.
    entry = await resolve_managed(registry, principal, collection_id)

    # Same resolution as a share grantee — '@service:', 'issuer:subject', bare
    # username, and every reserved-subject/degenerate-form 422 — so the two
    # endpoints can never disagree about what a subject string means.
    grantee_type, new_owner = _resolve_grantee(req.subject, req.issuer)
    if grantee_type == GRANTEE_GROUP:
        # ``_check_grant`` enforces this too, but as a ShareInvariantError deep
        # inside the store — surface it here as the clean 400 it is, naming the
        # two inputs that get here ('@public' and '@group:<id>').
        raise HTTPException(
            400,
            f"ownership is grantable to users only, never to a group: {req.subject!r} "
            f"resolves to the group {new_owner!r}. Share a group in instead "
            f"(POST /v1/collections/{entry.id}/shares)",
        )

    store = get_acl_store()

    # Read the CURRENT owner row (not just owner_of): its id is what the response
    # points at for the audit trail, and one round-trip answers both.
    try:
        active = await store.shares_for(entry.id)
    except HTTPException:
        raise
    except Exception as e:  # noqa: BLE001 — fail closed on any store outage
        raise HTTPException(
            503, "authorization store unavailable; refusing to serve (fail closed)"
        ) from e
    current = next((s for s in active if s.permission == PERM_OWNER), None)
    if current is None:
        # Nothing to transfer FROM. Only reachable by an admin (a non-admin
        # cannot pass the owner gate on an ownerless collection), and it means
        # the owner row was lost — the startup backfill repairs that from the
        # spec-recorded creator; say so rather than minting an owner here, which
        # would let this endpoint *claim* collections instead of hand them over.
        raise HTTPException(
            409,
            f"collection {entry.id!r} has no active owner row to transfer from; "
            "restart repairs a lost owner row from the recorded creator (ACL "
            "backfill), or re-create the collection",
        )
    if current.grantee_id == new_owner:
        # 409, not a 200 no-op: `transfer_owner` would happily revoke and re-insert
        # an identical owner row, churning the audit trail with a handover that
        # never happened. Mirrors the share endpoint's own "already owns" 409.
        raise HTTPException(
            409, f"{new_owner!r} already owns collection {entry.id!r}"
        )

    # Never-seen-recipient gate (issue #290, HIGH finding 1) — BEFORE
    # ensure_provisional, which would otherwise silently mint the ghost's row
    # as a side effect of a request we are about to refuse. `_resolve_grantee`
    # validates no existence, so an unauthenticated caller could otherwise
    # transfer to a subject nobody has ever logged in as; that subject's owned
    # count is always 0, which makes the per-owner quota fully evadable
    # (create at the limit, transfer to `ghost-0`, create again, transfer to
    # `ghost-1`, ... — bounded only by the create-side RATE limiter, not by
    # any state check). A registered service account (`provisional=False`,
    # possibly `last_seen_at=''` since it authenticates per-request rather
    # than "logging in") always passes. Admin actor is exempt (logged):
    # offboarding a collection to a successor who has not signed in yet is a
    # legitimate admin action, and this is the ACTOR's own admin-ness — the
    # owner-gate exemption above already established that principal may act
    # here at all.
    try:
        recipient_rec = await _get_user_record(store, new_owner)
    except Exception as e:  # noqa: BLE001 — fail closed: an unanswerable store
        # must never let a ghost recipient through unexamined
        raise HTTPException(
            503, "authorization store unavailable; refusing to serve (fail closed)"
        ) from e
    never_seen = recipient_rec is None or (
        recipient_rec.provisional and not recipient_rec.last_seen_at
    )
    if never_seen:
        if principal.role != ROLE_ADMIN:
            raise HTTPException(
                422,
                f"unknown recipient {new_owner!r}: must have signed in at least "
                "once or be a registered service account",
            )
        log.info(
            "owner-quota: admin-actor=%s transferring to never-seen recipient=%s "
            "collection=%r (offboarding to a successor who has not signed in yet)",
            principal.tenant, new_owner, entry.id,
        )

    # Pre-provision the incoming owner's users row (mirrors create_share and
    # write_owner_row): the admin-to-ghost case above still needs a row for the
    # FK-by-convention to hold. A colon-free subject is a SERVICE account — we
    # are its issuer, so the row's issuer is ''.
    ep = getattr(store, "ensure_provisional", None)
    if ep is not None:
        new_owner_issuer = (
            (new_owner.split(":", 1)[0] or _DEFAULT_ISSUER) if ":" in new_owner else ""
        )
        try:
            await ep(new_owner, new_owner_issuer)
        except Exception:  # noqa: BLE001 — provisioning is best-effort
            log.warning(
                "transfer: ensure_provisional(%s) failed", new_owner, exc_info=True
            )

    # Per-owner quota (issue #290) — enforced on ACQUISITION, and transfer is
    # one of the two acquisition points (the other is create's write_owner_row):
    # unchecked, this is exactly how the quota is evaded (create at the limit,
    # transfer one away, create again) and weaponised (transfer junk onto a
    # colleague to fill THEIR quota — that attack is what this check blocks).
    #
    # The exemption is the RECIPIENT's admin-ness, NOT the acting principal's:
    # the quota bounds what a subject OWNS, and an admin actor handing a
    # collection to a non-admin colleague must not be a backdoor around that
    # colleague's own limit (the poisoning case, reachable by admins if this
    # were keyed on the actor). Create keys its own exemption to the owner
    # because there the actor and the acquiring subject are the same principal
    # (`access.py`'s `write_owner_row` call passes `is_admin=principal.role ==
    # ROLE_ADMIN` for exactly that reason) — transfer is the one acquisition
    # site where they can differ. NOT exempt from the per-tenant
    # MAX_COLLECTIONS cap either way (unaffected here: that cap is charged at
    # create, not at transfer, since transfer moves ownership without minting
    # a new physical store).
    recipient_is_admin = await _subject_is_admin(new_owner)
    owner_quota: int | None = None
    if recipient_is_admin:
        log.info(
            "owner-quota admin-bypass: new_owner=%s (recipient is admin) actor=%s "
            "collection=%r", new_owner, principal.tenant, entry.id,
        )
    elif settings.max_collections_per_owner > 0:
        owner_quota = settings.max_collections_per_owner
    if principal.role == ROLE_ADMIN and not recipient_is_admin:
        log.info(
            "owner-quota: admin-actor=%s transferring to non-admin new_owner=%s "
            "collection=%r (quota still applies to the recipient)",
            principal.tenant, new_owner, entry.id,
        )

    try:
        rec = await store.transfer_owner(
            entry.id, new_owner, actor=principal.tenant, owner_quota=owner_quota
        )
    except OwnerQuotaExceededError as e:
        # The source keeps ownership: `transfer_owner` checks the quota BEFORE
        # either write, inside the same transaction as both — nothing changed.
        raise owner_quota_exceeded_response(e) from e
    except ShareInvariantError as e:
        # The owner row vanished between the read above and here, or the incoming
        # subject collides with an invariant. Nothing changed (the store validates
        # against the post-revoke state before mutating, inside the transaction).
        raise HTTPException(409, str(e)) from e
    except HTTPException:
        raise
    except Exception as e:  # noqa: BLE001 — fail closed on any store outage
        raise HTTPException(
            503, "authorization store unavailable; refusing to serve (fail closed)"
        ) from e

    # What the outgoing owner is left with, answered by the seam rather than by
    # this endpoint's own reasoning — it is the same evaluation a later request
    # would make (direct share, group membership, or a `public` grant). Deliberately
    # not fatal: the transfer is already committed, so a store hiccup here reports
    # `null` instead of a 503 that would falsely read as "the transfer failed".
    retains: bool | None
    try:
        retains = (
            await resolve_access(
                current.grantee_id, ROLE_USER, entry.id, "read", store
            )
        ).allowed
    except Exception:  # noqa: BLE001 — unknown, not failed
        log.warning(
            "transfer %r: could not evaluate residual read for %s",
            entry.id, current.grantee_id, exc_info=True,
        )
        retains = None

    log.info(
        "transferred ownership of %r: %s -> %s (by %s; outgoing row %s revoked, "
        "retains_read=%s)",
        entry.id, current.grantee_id, new_owner, principal.tenant, current.id, retains,
    )
    return OwnerTransferResponse(
        collection_id=entry.id,
        owner=new_owner,
        previous_owner=current.grantee_id,
        revoked_share_id=current.id,
        previous_owner_retains_read=retains,
        share=_share_info(rec),
    )


class AvailableModel(BaseModel):
    id: str
    task: str  # llm | reranker
    label: str
    model: str
    provider: str


class AvailableModelsResponse(BaseModel):
    models: list[AvailableModel]


@router.get("/models/available", response_model=AvailableModelsResponse)
async def list_available_models(
    models: ModelRegistry = Depends(get_model_registry),
) -> AvailableModelsResponse:
    """Registered models assignable to a hot-swappable task (llm / reranker), for
    the Compare per-lane model pickers. Authenticated callers only (the router is
    mounted with ``resolve_principal``) — but base_urls are NOT exposed
    (registration is admin-only + SSRF-checked; callers only need to name a
    curated model)."""
    out = [
        AvailableModel(
            id=e.id, task=e.task, label=e.model or e.id, model=e.model, provider=e.provider
        )
        for e in models.entries()
        if e.task in HOT_SWAPPABLE
    ]
    return AvailableModelsResponse(models=out)
