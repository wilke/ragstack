"""Query and retrieve endpoints."""
from __future__ import annotations

import asyncio
import functools
import logging
from collections.abc import AsyncIterator, Awaitable, Callable, Mapping
from dataclasses import dataclass
from typing import Any, Literal

from fastapi import APIRouter, Depends, HTTPException
from pydantic import (
    BaseModel,
    Field,
    SerializerFunctionWrapHandler,
    field_validator,
    model_serializer,
    model_validator,
)
from pydantic.json_schema import SkipJsonSchema

from ragstack.api.access import enforce_access
from ragstack.api.collections import (
    CollectionEntry,
    CollectionRegistry,
    is_reserved_collection_id,
)
from ragstack.api.default_collection import resolve_default_entry
from ragstack.api.deps import (
    build_generator_for,
    build_reranker_for,
    get_collections,
    get_generator,
    get_http_client,
    get_model_registry,
    get_prompt_templates,
    get_reranker,
    get_rewriters,
    get_tenant_quota,
)
from ragstack.api.model_registry import ModelRegistry, RegistryError
from ragstack.api.scope import shared_scope
from ragstack.api.security import Principal, resolve_principal, resolve_tenant
from ragstack.config import settings
from ragstack.embed_input import INPUT_TOO_LONG_REASON, EmbeddingInputTooLong, resolve_policy
from ragstack.ingestion.boilerplate import BOILERPLATE_KEY
from ragstack.models import ContextChunk, DegradedComponent, DegradedEntry, ScoredChunk, Source
from ragstack.observability.context import current_context
from ragstack.observability.dependencies import (
    STATE_DEGRADED,
    STATE_DOWN,
    STATE_OK,
    dependency_health,
)
from ragstack.observability.fallbacks import degraded_reason, rate_limited, record_fallback
from ragstack.observability.stages import note, note_query_sha, stage
from ragstack.prompts import PromptTemplate, TemplateRenderError, render, to_wire
from ragstack.protocols import QueryRewriter
from ragstack.retrieval.glossary import hydrate_symbol_glossary
from ragstack.retrieval.retriever import (
    STAMP_KEY,
    CollectionLeg,
    MultiCollectionRetriever,
    expand_context,
)
from ragstack.scoring.scorers import (
    RerankOutcome,
    RerankUnavailable,
    RRFScorer,
    reranker_id,
    score_strict,
)
from ragstack.stores.filters import (
    InvalidFilterValue,
    Not,
    UnknownFilterKey,
    validate_filter_values,
)
from ragstack.tenancy import allowed_collection_ids, scope_filters

log = logging.getLogger(__name__)
router = APIRouter()

# Stateless RRF fusion for combining per-rewrite ranked lists.
_RRF = RRFScorer(k=settings.rrf_k)

# Hard cap on ``context_window`` (issue #322): each hop is one batched store
# round trip, and three chunks either side is already more than an answer
# prompt can use. Part of the contract (contracts/schemas/*_request.json).
MAX_CONTEXT_WINDOW = 3

# Hard cap on ``collections`` (issue #253): one retrieval leg per member, so N
# bounds the fan-out (N × per-leg depth candidates into ONE rerank). Five is
# the per-owner collection quota (#290) — what one user can own. Part of the
# contract (``maxItems`` in contracts/schemas/*_request.json).
MAX_QUERY_COLLECTIONS = 5


def _exclude_boilerplate(filters: dict[str, Any]) -> dict[str, Any]:
    """``filters`` plus the store-side condition for ``exclude_boilerplate`` (#597).

    **Why a store filter and not a Python post-filter.** Both stores support
    negation natively and agree on it exactly — measured on dev's ``oa-dev``
    (24,263 chunks, 67 stamped): Qdrant ``must_not [is_boilerplate=true]`` and
    Elasticsearch ``bool.must_not [term metadata.is_boilerplate=true]`` each
    return 24,196. So the store prunes before scoring, ``top_k`` is honoured
    exactly with no over-fetch guesswork, and the dense and BM25 legs behave
    identically because each store does the work itself.

    **Why ``Not(True)`` and not ``{"is_boilerplate": False}``.** The stamp is a
    PRESENCE flag: ``BoilerplateFilter.apply`` writes the key only for a chunk
    it classified as non-body, and across three live collections every stamp
    present was ``True`` (oa-dev 67/67, Dengue 133/133, asm-semantic 0 of
    6.7M). An equality term on ``False`` therefore matches NOTHING — verified,
    not assumed: ``is_boilerplate=false`` counts 0 on both dev stores — and
    would exclude the whole corpus. Only "not stamped true" is correct, and a
    chunk with no stamp is kept, so a collection carrying no flags at all is
    untouched.

    **Why this cannot widen tenant scope.** ``Not`` has no wire syntax (see its
    docstring): a client's ``filters`` is JSON and every value outside the
    scalar/list grammar is already a 400, so the caller supplies a BOOLEAN here
    and the server builds the condition. This adds one key to an
    already-scoped dict and can only ever add ``is_boilerplate``; ``tenant_id``
    is not reachable from it. Below that, ``NEGATION_FORBIDDEN_KEYS`` refuses a
    ``Not`` on ``tenant_id`` inside every interpreter.
    """
    return {**filters, BOILERPLATE_KEY: Not(True)}


def _degrade(
    degraded: list[DegradedEntry] | None,
    component: DegradedComponent,
    exc: BaseException,
    *,
    prefix: str = "",
    reason: str | None = None,
) -> None:
    """Record one fallback (#748, #751 principle 4): on the response (the
    ``degraded`` list the handler emits), on the per-request summary line
    (``degraded=rerank,…`` via :func:`note`) and on the process counter
    (``observability.fallbacks.record_fallback``). ``degraded`` is ``None`` for a
    caller outside a request (none today; the parameter is optional so the
    helpers stay callable from tests without a list)."""
    if reason is None:
        reason = degraded_reason(exc)
    reason = reason[:200]
    if prefix:
        reason = f"{prefix}: {reason}"[:200]
    if degraded is not None:
        degraded.append(DegradedEntry(component=component, reason=reason))
    note("degraded", component)
    record_fallback(component)


async def _expand_query(
    query: str,
    strategies: list[str],
    rewriters: dict[str, QueryRewriter],
    degraded: list[DegradedEntry] | None = None,
) -> list[str]:
    """Expand the query into retrieval variants per the requested strategies.

    Always includes the original query. Unknown or unavailable strategies (e.g.
    an LLM strategy with no LLM configured) are skipped, and a rewriter that
    raises is skipped too — so retrieval degrades to the plain query rather than
    failing the request. Variants are de-duplicated, original first.

    Only the raise is a *fallback* and recorded on ``degraded`` (component
    ``rewrite``): a strategy this server does not offer is a documented skip,
    not a lower-quality run of something it normally does.

    Repeated strategy names collapse to one run (first occurrence wins the
    order), so ``["hyde"] * 3`` costs one LLM call, not three — silently, not
    as an error.
    """
    variants: list[str] = [query]
    seen = {query}
    for name in dict.fromkeys(strategies):
        rewriter = rewriters.get(name)
        if rewriter is None:
            continue
        try:
            produced = await rewriter.rewrite(query)
        except asyncio.CancelledError:
            raise  # never swallow cancellation (client disconnect / timeout)
        except Exception as e:
            log.warning("query rewriter %r failed; skipping", name, exc_info=True)
            _degrade(degraded, "rewrite", e, prefix=name)
            continue
        for v in produced:
            v = (v or "").strip()
            if v and v not in seen:
                seen.add(v)
                variants.append(v)
    return variants


#: Cap on ``rewrite_strategies`` entries (#750 review): each LLM-backed strategy
#: is one sequential LLM call per request, so the list length bounds the cost.
#: Repeated names are collapsed in _expand_query, not rejected. Mirrors
#: ``maxItems`` on RewriteStrategies in contracts/openapi.yaml.
MAX_REWRITE_STRATEGIES = 8


def _bound_top_k(v: int) -> int:
    """Shared ``top_k`` ceiling for :class:`QueryRequest` and
    :class:`RetrieveRequest` (issue #87): an unbounded ``top_k`` lets one
    request force an arbitrarily large fusion/rerank pool. Reads
    ``settings.max_top_k`` at VALIDATION time, not import time, so it tracks a
    settings override made after these classes were defined (module import is
    long since done by the time a request arrives) — unlike the ``limit``
    bounds declared as ``Query(..., le=settings.max_list_limit)`` elsewhere
    (documents.py, service_accounts.py, graph.py), which ARE baked in at
    import/route-registration time. ``max_top_k <= 0`` disables the bound."""
    limit = settings.max_top_k
    if limit > 0 and v > limit:
        raise ValueError(f"top_k must be <= {limit} (got {v})")
    return v


def _check_collections(collection: str | None, collections: list[str] | None) -> None:
    """Shared ``collections`` rules for both request models (issue #253),
    beyond what the field bounds (1–5 items) already enforce: it is mutually
    exclusive with the singular ``collection``, and its ids are unique
    (``uniqueItems`` in the contract) — a duplicate would be the same leg
    twice, double-counting every hit in the fusion. Each violation is a 422."""
    if collections is None:
        return
    if collection is not None:
        raise ValueError(
            "collection and collections are mutually exclusive; pass one id as "
            "collection or several as collections"
        )
    if len(set(collections)) != len(collections):
        raise ValueError("collections must not contain duplicates")


class QueryRequest(BaseModel):
    query: str
    top_k: int = Field(default=5, ge=1)
    rewrite_strategies: list[str] = Field(
        default_factory=lambda: ["passthrough"],
        max_length=MAX_REWRITE_STRATEGIES,
        json_schema_extra={"default": ["passthrough"]},
    )
    filters: dict[str, Any] = Field(default_factory=dict)
    use_graph: bool = True
    stream: bool = False
    # Per-request rerank control. ``None`` preserves the server-wide default
    # (rerank iff a reranker is wired). ``False`` forces a rerank skip even when
    # one is available; ``True`` is a no-op when none is wired (graceful).
    rerank: bool | None = None
    # Override for the candidate-pool depth fed to the reranker. ``None`` uses
    # the server default (``max(top_k, settings.rerank_candidates)``).
    rerank_candidates: int | None = Field(default=None, ge=1)
    # Which registry collection to query. ``None`` uses the default collection.
    # An unknown id is a 404 (explicit selection fails loudly). See GET /v1/collections.
    collection: str | None = None
    # Multi-collection fused retrieval (issue #253): 1–5 unique registry ids,
    # one single-collection leg each, RRF-fused, reranked once. Mutually
    # exclusive with ``collection`` (both → 422); see _validate_collections.
    collections: list[str] | None = Field(
        default=None, min_length=1, max_length=MAX_QUERY_COLLECTIONS
    )
    # Retrieval legs: hybrid (dense + BM25, RRF-fused), vector (dense only), or
    # bm25 (sparse only). The graph leg is orthogonal (see use_graph).
    retrieval_mode: Literal["hybrid", "vector", "bm25"] = "hybrid"
    # Server-side context expansion (issue #322): after fusion, rerank and the
    # top_k cut, walk each source's prev/next links up to this many hops each
    # way and attach the neighbours as ``Source.context`` (ranking unchanged).
    # 0 (default) leaves the response exactly as before; the cap is a 422.
    context_window: int = Field(default=0, ge=0, le=MAX_CONTEXT_WINDOW)
    # Exclude reference-list / licence / acknowledgement chunks from retrieval
    # (issue #597) — a store-side negation, see _exclude_boilerplate. A plain
    # BOOLEAN, deliberately: the caller does not get to write the condition, so
    # the request grammar is unchanged and no client expression can reach the
    # tenant scope. Defaults OFF — flipping it is a one-line change here and in
    # RetrieveRequest, but it changes what every existing caller gets back and
    # is a product decision, not this issue's.
    exclude_boilerplate: bool = False
    # Per-request model overrides (Phase 2): a registered model id to use for THIS
    # request only, without touching the global assignment. ``llm`` overrides the
    # answer generator (retrieval, incl. rewriting, is unchanged — a clean A/B of
    # generation); ``reranker`` overrides the cross-encoder. Unknown id → 404;
    # wrong-task id → 400. See GET /v1/models/available.
    llm: str | None = None
    # ADR-0008. `template` names a server-side template; `template_vars` fills the
    # slots it declares.
    #
    # NOT a second query. `query` is what gets embedded and BM25'd; the template
    # renders the GENERATION prompt only, and the server never derives one from
    # the other. Putting an instruction block in `query` would embed the
    # instructions and retrieve noise.
    #
    # Absent `template` leaves generation byte-identical to a server with no
    # templates configured.
    template: str | None = None
    template_vars: dict[str, str] = Field(default_factory=dict)
    reranker: str | None = None
    # Strict rerank (evaluation runs): only the first-choice reranker may rank
    # this response — the configured chain's primary, or the hot-swapped /
    # per-request client. No fallback reranker, no fused order: it waits
    # through 429/503 (Retry-After, bounded by RERANKER_STRICT_MAX_WAIT) and
    # otherwise fails with 503 `rerank_unavailable`. With no active reranker
    # (disabled server-side, or `rerank: false`) it is a 400.
    rerank_required: bool = False

    @field_validator("top_k")
    @classmethod
    def _validate_top_k(cls, v: int) -> int:
        return _bound_top_k(v)

    @model_validator(mode="after")
    def _validate_collections(self) -> QueryRequest:
        _check_collections(self.collection, self.collections)
        return self


class QueryResponse(BaseModel):
    """The answer, its sources, and what produced it.

    The four provenance fields are OMITTED from the serialized form when unset
    rather than emitted as ``null`` — the same rule, and the same mechanism, as
    ``Source.context``/``Source.collection`` (see ragstack/models.py). An
    untemplated request against a server with no templates configured therefore
    gets a response byte-identical to the one it got before these fields existed,
    which is the compatibility guarantee ADR-0008 states and
    test_query_context_window's golden already enforces.

    ``SkipJsonSchema[None]``: the served OpenAPI shows them as optional, not
    nullable, matching contracts/schemas/query_response.json.
    """

    answer: str
    sources: list[Source]
    rewritten_queries: list[str]
    template: str | SkipJsonSchema[None] = None
    template_version: int | SkipJsonSchema[None] = None
    template_hash: str | SkipJsonSchema[None] = None
    # The model that ACTUALLY generated, after the per-request `llm` override and
    # the server default resolve. Echoed rather than assumed: a template
    # deliberately does not pin a model (ADR-0008 decision 5), so this is what
    # lets a degraded result be attributed to a swapped default instead of being
    # read as a prompt regression.
    model: str | SkipJsonSchema[None] = None
    # True when the model hit its token ceiling mid-answer. Omitted otherwise, so
    # an untemplated response is unchanged. A truncated TSV table has lost ROWS,
    # and nothing in the text says so — the row count silently tracks how verbose
    # the model was, which is what made a 25-source query return fewer rows than
    # a 10-source one.
    truncated: bool | SkipJsonSchema[None] = None
    # The stages that fell back on this request (#748): omitted — never an
    # empty list — when nothing did, by the same rule as the provenance fields,
    # so an undegraded response is byte-identical to one from before the field.
    degraded: list[DegradedEntry] | SkipJsonSchema[None] = None
    # The model that actually RERANKED this response: the configured primary,
    # the fallback sidecar's model when it stood in (then `degraded` says so),
    # or the per-request / hot-swapped registry reranker's model. Omitted when
    # no rerank happened (disabled, `rerank: false`, empty pool, or the fused
    # order after a failure) — so a response without reranking is
    # byte-identical to one from before the field.
    reranker_model: str | SkipJsonSchema[None] = None

    @model_serializer(mode="wrap")
    def _omit_absent_provenance(self, handler: SerializerFunctionWrapHandler):
        data = handler(self)
        for key in (
            "template", "template_version", "template_hash", "model", "truncated",
            "reranker_model",
        ):
            if data.get(key) is None:
                data.pop(key, None)
        if not data.get("degraded"):
            data.pop("degraded", None)
        return data


class RetrieveRequest(BaseModel):
    query: str
    top_k: int = Field(default=5, ge=1)
    # See QueryRequest — same strategies, same skip semantics (#750): an unknown
    # or unavailable strategy, or a rewriter that raises, is skipped rather than
    # failing the request. The default leaves the response byte-identical.
    rewrite_strategies: list[str] = Field(
        default_factory=lambda: ["passthrough"],
        max_length=MAX_REWRITE_STRATEGIES,
        json_schema_extra={"default": ["passthrough"]},
    )
    filters: dict[str, Any] = Field(default_factory=dict)
    use_graph: bool = True
    # See QueryRequest for semantics — same per-request rerank control.
    rerank: bool | None = None
    rerank_candidates: int | None = Field(default=None, ge=1)
    # See QueryRequest — which registry collection to retrieve from.
    collection: str | None = None
    # See QueryRequest — multi-collection fused retrieval (#253).
    collections: list[str] | None = Field(
        default=None, min_length=1, max_length=MAX_QUERY_COLLECTIONS
    )
    # See QueryRequest — hybrid | vector | bm25.
    retrieval_mode: Literal["hybrid", "vector", "bm25"] = "hybrid"
    # See QueryRequest — same server-side context expansion.
    context_window: int = Field(default=0, ge=0, le=MAX_CONTEXT_WINDOW)
    # See QueryRequest — exclude ingest-flagged boilerplate from retrieval (#597).
    exclude_boilerplate: bool = False
    # See QueryRequest — per-request cross-encoder override (no generation here).
    reranker: str | None = None
    # Return each source's symbol glossary (#754) as ``Source.symbol_glossary``
    # — on EVERY source, ``""`` when the chunk has none. /v1/retrieve only; the
    # default leaves the response byte-identical. See _glossary_for_sources.
    include_symbol_glossary: bool = False
    # See QueryRequest — strict rerank (no fallback reranker, no fused order).
    rerank_required: bool = False

    @field_validator("top_k")
    @classmethod
    def _validate_top_k(cls, v: int) -> int:
        return _bound_top_k(v)

    @model_validator(mode="after")
    def _validate_collections(self) -> RetrieveRequest:
        _check_collections(self.collection, self.collections)
        return self


class RetrieveResponse(BaseModel):
    sources: list[Source]
    # See QueryResponse.degraded — same field, same omit-when-empty rule.
    degraded: list[DegradedEntry] | SkipJsonSchema[None] = None
    # See QueryResponse.reranker_model — same field, same omit-when-absent rule.
    reranker_model: str | SkipJsonSchema[None] = None

    @model_serializer(mode="wrap")
    def _omit_absent_degraded(self, handler: SerializerFunctionWrapHandler):
        data = handler(self)
        if not data.get("degraded"):
            data.pop("degraded", None)
        if data.get("reranker_model") is None:
            data.pop("reranker_model", None)
        return data


class ChunkOut(BaseModel):
    """A chunk fetched directly by id (no retrieval score) — used for context
    expansion around a retrieved source."""

    doc_id: str
    chunk_id: str
    content: str
    metadata: dict[str, Any] = Field(default_factory=dict)


class ChunksResponse(BaseModel):
    chunks: list[ChunkOut]


def _shaping_active(retriever: Any) -> bool:
    """Does ``retriever`` apply post-fusion shaping (per-doc cap / boilerplate
    demotion)? Duck-typed: tests and library callers inject retrievers that
    predate ``shape``, and a missing attribute must mean "no shaping", never an
    AttributeError mid-request."""
    if not callable(getattr(retriever, "shape", None)):
        return False
    return bool(getattr(retriever, "max_per_doc", 0) > 0) or bool(
        getattr(retriever, "demote_boilerplate", False)
    )


def _fans_out(retriever: Any) -> bool:
    """Is ``retriever`` a multi-collection fan-out over more than one leg (#253)
    — i.e. does its ``retrieve`` return a fused UNION wider than the depth it
    was asked for? One leg returns the leg's own list, exactly ``depth``."""
    return isinstance(retriever, MultiCollectionRetriever) and len(retriever.legs) > 1


#: The dependency-health name the reranker's verdict is filed under — the same
#: key ``routers/health_deep.py`` reads, which is the whole point.
RERANKER_DEPENDENCY = "reranker"

#: Rate-limit key for the "rerank unavailable" warning. One line per 60 s per
#: process; #748 wrote it 231 times in 90 minutes on one tenant.
_RERANK_WARN_KEY = "rerank.unavailable"


async def _maybe_rerank(
    reranker,
    query: str,
    scored: list[ScoredChunk],
    top_k: int | None,
    degraded: list[DegradedEntry] | None = None,
    *,
    shared: bool = True,
    hydrate: Callable[[list[ScoredChunk]], Awaitable[list[ScoredChunk]]] | None = None,
    strict: bool = False,
    report: RerankReport | None = None,
) -> list[ScoredChunk]:
    """Rescore the fused candidate pool with the cross-encoder, if one is wired.

    Only the top ``top_k`` are kept downstream, so we ask the sidecar to return
    just those — it scores the whole pool either way, but the response payload
    shrinks from the full pool to ``top_k``. ``top_k=None`` asks for the whole
    ranked pool instead, which is what the caller needs when a post-rerank
    shaping pass still has to choose from it.

    Degrades gracefully: a reranker outage / bad response falls back to the
    fused order rather than failing the request (same contract as the LLM and
    rewriter stages) — and SAYS so (#748): the fallback is appended to
    ``degraded`` as ``{component: "rerank", reason}``, counted, put on the
    summary line, and — when ``shared`` (this is the server's own reranker, not
    a per-request ``reranker`` override) — recorded as the reranker's verdict
    in :data:`dependency_health`, which is what ``/v1/health/deep`` serves. One
    fact, four projections. A successful rerank records ``ok`` the same way, so
    while traffic flows deep health never has to probe. Cancellation is never
    swallowed.

    ``hydrate`` (when the reranker reads the symbol glossary, #754) fills in
    the glossary of candidates that arrived without one — one batched text-index
    read per collection, ``retrieval/glossary.py`` — and runs only when a rerank
    actually happens. It is timed inside the ``rerank`` stage: it is part of what
    reranking costs, and an ES round trip, so it belongs with the external time
    ADR-0006 subtracts. It never raises and is bounded by
    ``RERANK_GLOSSARY_TIMEOUT``; a failed lookup reranks without it.

    A reranker with ``score_with_outcome`` (the configured
    :class:`~ragstack.scoring.scorers.ChainReranker`) says which reranker
    answered: when its fallback stood in, the response still gets a
    ``degraded`` rerank entry (``"<primary reason>; reranked by <fallback>"``,
    or ``"primary reranker skipped (circuit open); …"``) and the shared
    reranker's verdict is ``degraded``; both failing is the fused order and
    ``down``. ``report.model`` receives the model that actually reranked
    (omitted from the response when nothing did).

    ``strict`` (``rerank_required``): only the first-choice reranker, waiting
    through 429/503; a failure raises
    :class:`~ragstack.scoring.scorers.RerankUnavailable` (→ 503) instead of
    degrading."""
    if reranker is None or not scored:
        return scored
    if strict:
        return await _rerank_strict(reranker, query, scored, top_k, shared, hydrate, report)
    chained = hasattr(reranker, "score_with_outcome")
    outcome: RerankOutcome | None = None
    try:
        with stage("rerank"):
            pool = await hydrate(scored) if hydrate is not None else scored
            chunks = [s.chunk for s in pool]
            if chained:
                reranked, outcome = await reranker.score_with_outcome(query, chunks, top_k=top_k)
            else:
                reranked = await reranker.score(query, chunks, top_k=top_k)
    except asyncio.CancelledError:
        raise
    except (KeyError, ValueError) as e:
        # A malformed/invalid sidecar response is a contract bug, not a transient
        # outage — log it distinctly (ERROR) so it isn't lost among flaky-network
        # warnings. Still degrade to the fused order.
        log.error("rerank response invalid (%s); using fused order", e, exc_info=True)
        _degrade(degraded, "rerank", e)
        if shared:
            # A chain only raises when BOTH rerankers failed: that is `down`.
            state = STATE_DOWN if chained else STATE_DEGRADED
            dependency_health.record(RERANKER_DEPENDENCY, state, degraded_reason(e))
        return scored
    except Exception as e:
        rate_limited.warning(
            log, _RERANK_WARN_KEY, "rerank unavailable; using fused order", exc_info=True
        )
        _degrade(degraded, "rerank", e)
        if shared:
            dependency_health.record(RERANKER_DEPENDENCY, STATE_DOWN, degraded_reason(e))
        return scored
    if outcome is not None and outcome.fell_back:
        reason = _fallback_reason(outcome)
        rate_limited.warning(log, _RERANK_WARN_KEY, "rerank fell back: %s", reason)
        _degrade(degraded, "rerank", outcome.primary_error or RuntimeError(reason), reason=reason)
        if shared:
            dependency_health.record(RERANKER_DEPENDENCY, STATE_DEGRADED, reason)
    elif shared:
        dependency_health.record(RERANKER_DEPENDENCY, STATE_OK, "last rerank call succeeded")
    if report is not None:
        report.model = outcome.used if outcome is not None else reranker_id(reranker)
    return _restamp(pool, reranked)


@dataclass
class RerankReport:
    """Out-parameter of :func:`_maybe_rerank`: the model that actually
    reranked this request (``reranker_model`` on the response), ``None`` when
    nothing did. A per-request object, never shared state."""

    model: str | None = None


def _fallback_reason(outcome: RerankOutcome) -> str:
    """The ``degraded`` reason for a rerank the chain's FALLBACK answered,
    bounded to the contract's 200 characters with the "reranked by" suffix
    kept whole (the primary's reason is what gets cut)."""
    suffix = f"; reranked by {outcome.used}"
    if outcome.breaker_open or outcome.primary_error is None:
        return f"primary reranker skipped (circuit open){suffix}"[:200]
    primary = degraded_reason(outcome.primary_error)
    room = max(0, 200 - len(suffix))
    if len(primary) > room:
        primary = primary[: max(0, room - 1)] + "…"
    return f"{primary}{suffix}"[:200]


async def _rerank_strict(
    reranker: Any,
    query: str,
    scored: list[ScoredChunk],
    top_k: int | None,
    shared: bool,
    hydrate: Callable[[list[ScoredChunk]], Awaitable[list[ScoredChunk]]] | None,
    report: RerankReport | None,
) -> list[ScoredChunk]:
    """``rerank_required``: the first-choice reranker or a 503. No fallback
    reranker, no fused order, no ``degraded`` entry on success."""
    try:
        with stage("rerank"):
            pool = await hydrate(scored) if hydrate is not None else scored
            chunks = [s.chunk for s in pool]
            if hasattr(reranker, "score_with_outcome"):
                reranked, outcome = await reranker.score_with_outcome(
                    query, chunks, top_k=top_k, strict=True
                )
                used = outcome.used
            else:
                used = reranker_id(reranker)
                reranked = await score_strict(
                    reranker, query, chunks, top_k,
                    max_wait=settings.reranker_strict_max_wait, scorer_id=used,
                )
    except RerankUnavailable as e:
        log.warning("rerank_required: %s", e)
        if shared:
            dependency_health.record(RERANKER_DEPENDENCY, STATE_DOWN, degraded_reason(e))
        raise
    if shared:
        dependency_health.record(RERANKER_DEPENDENCY, STATE_OK, "last rerank call succeeded")
    if report is not None:
        report.model = used
    return _restamp(pool, reranked)


def _restamp(pool: list[ScoredChunk], reranked: list[ScoredChunk]) -> list[ScoredChunk]:
    """Carry each candidate's ``collection`` stamp (issue #253) across a
    rerank, which rebuilds ``ScoredChunk``s from the bare chunks it was handed.
    The stamp is read from the chunk's own metadata (``STAMP_KEY``, written on
    the per-leg copy by the multi-collection wrapper), so it survives a scorer
    that copies or rebuilds its chunks — the ``Scorer`` protocol does not
    promise the same objects back — and is unambiguous for a document present
    in two collections (each copy carries its own key). Object identity is
    only the fallback for a chunk that somehow lost its metadata. A pool with
    no stamps at all (the single-collection path) is returned untouched."""
    if not any(s.collection is not None for s in pool):
        return reranked
    by_obj = {id(s.chunk): s.collection for s in pool}
    out = []
    for r in reranked:
        cid = r.chunk.metadata.get(STAMP_KEY) or by_obj.get(id(r.chunk))
        out.append(r if r.collection == cid else r.model_copy(update={"collection": cid}))
    return out


async def _retrieve_fused(
    retriever,
    reranker,
    query: str,
    variants: list[str],
    top_k: int,
    filters: dict[str, Any],
    use_graph: bool,
    rerank: bool | None = None,
    rerank_candidates: int | None = None,
    tenant_id: str | None = None,
    mode: str = "hybrid",
    degraded: list[DegradedEntry] | None = None,
    rerank_shared: bool = True,
    rerank_required: bool = False,
    rerank_report: RerankReport | None = None,
) -> list[ScoredChunk]:
    """Hybrid-retrieve each query variant, RRF-fuse, optionally rerank, truncate.

    ``degraded`` collects the fallbacks the request takes (#748) and
    ``rerank_shared`` says whether ``reranker`` is the server's own (its
    verdict then feeds deep health) or a per-request override (it does not) —
    see :func:`_maybe_rerank`.

    When a reranker is active the per-variant retrievals fetch a deeper pool
    (``rerank_candidates``) so the cross-encoder has real recall to work with;
    the final cut to ``top_k`` happens after reranking. With no reranker this is
    exactly the previous behaviour (retrieve top_k, fuse, slice).

    Per-request overrides (issue #27):
      * ``rerank=False`` skips reranking even when a reranker is wired — the
        pool is then a shallow ``top_k`` (no deep fetch). ``rerank=True`` is a
        no-op when none is wired (graceful: can't conjure a reranker).
      * ``rerank_candidates`` overrides the pool depth used when reranking.
      * Both ``None`` (the default) preserve the prior server-wide behaviour.
    """
    active = reranker if rerank is not False else None
    if active is not None:
        pool = rerank_candidates if rerank_candidates is not None else settings.rerank_candidates
        depth = max(top_k, pool)
    else:
        depth = top_k
    if len(variants) == 1:
        scored = await retriever.retrieve(
            variants[0], top_k=depth, filters=filters, use_graph=use_graph,
            tenant_id=tenant_id, mode=mode,
        )
    else:
        # Independent retrievals run concurrently — latency is one retrieve, not N.
        ranked = await asyncio.gather(
            *(
                retriever.retrieve(
                    v, top_k=depth, filters=filters, use_graph=use_graph,
                    tenant_id=tenant_id, mode=mode,
                )
                for v in variants
            )
        )
        with stage("fuse"):
            scored = _RRF.fuse(list(ranked))
    # Multi-collection fan-out (#253): the wrapper returns the fused UNION of
    # its legs (up to N × depth candidates). The rerank pool is a cost the
    # caller budgets with ``rerank_candidates`` (the pool "fed to the
    # reranker", per the contract), so the union is cut to ``depth`` here —
    # after fusion, before the one rerank. A no-op at N=1 (the leg returned
    # exactly ``depth``) and on the singular path, and skipped without a
    # reranker, where shaping still gets the whole union to promote from and
    # the final cut is ``top_k`` below. Per-collection recall into the pool is
    # roughly depth/N under RRF interleaving; raise ``rerank_candidates`` for
    # more. Only the fan-out is cut: a single retriever's pool is whatever it
    # returned for ``depth`` (test stubs may hand back more), exactly as before.
    if active is not None and _fans_out(retriever):
        scored = scored[:depth]
    # Post-fusion shaping (per-document cap / boilerplate demotion) has to be the
    # LAST step before the top_k cut: reranking re-sorts the whole pool and would
    # otherwise undo it. When shaping is active we therefore keep the reranker's
    # full ranked pool instead of its top_k, so the shaping has candidates to
    # promote from; with shaping off this is byte-for-byte the previous path.
    shaping = _shaping_active(retriever)
    # The reranker reads the chunk's symbol glossary (#754,
    # RERANK_INCLUDE_SYMBOL_GLOSSARY): vector-only candidates — and, under
    # HyDE/multi-query, candidates whose last-fused copy came from a vector hit —
    # carry none, so fetch theirs from the text index first. The flag is read
    # off the reranker itself, so a per-request override reranker follows the
    # same setting and a stub without it never triggers a read.
    hydrate = (
        functools.partial(
            hydrate_symbol_glossary, retriever, filters=filters, tenant_id=tenant_id,
            timeout=settings.rerank_glossary_timeout,
        )
        if getattr(active, "include_symbol_glossary", False)
        else None
    )
    scored = await _maybe_rerank(
        active, query, scored, None if shaping else top_k, degraded,
        shared=rerank_shared, hydrate=hydrate,
        strict=rerank_required, report=rerank_report,
    )
    if shaping:
        scored = retriever.shape(scored)
    return scored[:top_k]


#: Context-expansion key: (collection stamp, chunk id) — the same identity RRF
#: fusion uses, so a document present in two collections keeps its neighbours
#: apart per collection. ``None`` stamp on the single-collection path.
_SourceKey = tuple[str | None, str]


def _to_sources(
    scored: list[ScoredChunk],
    context: dict[_SourceKey, list[ContextChunk]] | None = None,
    *,
    include_symbol_glossary: bool = False,
) -> list[Source]:
    """Sources in ``scored`` order. ``context`` (from :func:`_expand_sources`)
    is keyed by (collection, chunk id); a source with no entry gets no
    ``context`` key at all (omitted from the response — see ``Source``), never
    an empty list. ``collection`` is the multi-collection stamp (#253), omitted
    the same way when absent.

    ``include_symbol_glossary`` (#754, ``/v1/retrieve`` only) puts the chunk's
    ``symbol_glossary`` on EVERY source — ``""`` when it has none — and is the
    only way the key appears: ``False`` leaves it ``None``, which the
    serializer omits, so the response is byte-identical to before the field
    existed. Hydrate ``scored`` first (:func:`_glossary_for_sources`); this
    only copies what the chunk carries."""
    context = context or {}
    return [
        Source(
            doc_id=r.chunk.doc_id,
            chunk_id=r.chunk.id,
            content=r.chunk.content,
            score=r.score,
            metadata=_source_metadata(r.chunk),
            context=context.get((r.collection, r.chunk.id)),
            collection=r.collection,
            symbol_glossary=(r.chunk.symbol_glossary or "") if include_symbol_glossary else None,
        )
        for r in scored
    ]


async def _glossary_for_sources(
    retriever: Any,
    scored: list[ScoredChunk],
    filters: dict[str, Any],
    tenant_id: str | None,
) -> list[ScoredChunk]:
    """``scored`` — the FINAL, already reranked and ``top_k``-cut list — with
    every chunk's ``symbol_glossary`` filled in from its own collection's text
    index, for ``include_symbol_glossary`` (#754).

    The same machinery the reranker uses (``retrieval/glossary.py``,
    :func:`hydrate_symbol_glossary`), applied once more at the end so it
    holds whether or not a reranker ran and whether or not
    ``RERANK_INCLUDE_SYMBOL_GLOSSARY`` is on: a BM25 hit already carries its
    glossary and is not looked up; a vector-only hit (Qdrant stores none) is;
    a graph pseudo-chunk never is. One batched, tenant-scoped request per
    collection — on a multi-collection request each source is looked up in
    ITS collection's index with that leg's scope — over the returned sources
    only, never the candidate pool: this runs after the cut. Bounded by
    ``RERANK_GLOSSARY_TIMEOUT`` and never raises: an unreachable or slow text
    index, or a collection without one, leaves the chunk's glossary ``""``
    (the module logs one rate-limited warning per collection per minute and
    counts the failure) and the request still answers 200. Timed as the
    ``glossary`` stage: it is an Elasticsearch round trip, so it belongs with
    the external time ADR-0006 subtracts."""
    if not scored:
        return scored
    with stage("glossary"):
        return await hydrate_symbol_glossary(
            retriever, scored, filters=filters, tenant_id=tenant_id,
            timeout=settings.rerank_glossary_timeout,
        )


async def _expand_sources(
    targets: dict[str | None, tuple[Any, dict[str, Any]]],
    scored: list[ScoredChunk],
    window: int,
) -> dict[_SourceKey, list[ContextChunk]]:
    """Server-side context expansion (issue #322) for the final, already
    reranked and truncated ``scored`` list: the neighbours to attach, per
    (collection, chunk id). Runs AFTER ``_retrieve_fused`` so it can't touch
    the ranking. ``targets`` maps each collection stamp — ``None`` on the
    single-collection path, the registry id per member on a multi-collection
    one (#253) — to ``(vector_store, scoped filters)``: the SAME store and the
    SAME scoped filter dict that collection's retrieval leg used, so a
    neighbour outside the caller's scope in that collection is never returned
    (#197), and a source's neighbours are only ever looked up in the
    collection it came from. One ``expand_context`` per collection, run
    concurrently: at most ``N × window`` batched ``get_chunks`` calls
    (``≤ 5 × 3``). ``window=0`` (the default) is a no-op with no store call.
    A refused filter key is a 400, exactly as ``GET /v1/chunks`` answers it."""
    if window <= 0 or not scored:
        return {}
    jobs: list[tuple[str | None, Any]] = []
    for cid, (store, filters) in targets.items():
        subset = [s for s in scored if s.collection == cid]
        if store is None or not subset:
            continue
        jobs.append((cid, expand_context(store, subset, window, filters)))
    try:
        results = await asyncio.gather(*(job for _, job in jobs))
    except (UnknownFilterKey, InvalidFilterValue) as e:
        raise HTTPException(status_code=400, detail=str(e)) from e
    out: dict[_SourceKey, list[ContextChunk]] = {}
    for (cid, _), found in zip(jobs, results, strict=True):
        for chunk_id, ctx in found.items():
            out[(cid, chunk_id)] = ctx
    return out


def _source_metadata(chunk: Any) -> dict[str, Any]:
    """The chunk's metadata plus its char offsets into the ORIGINAL document.

    ``start_char``/``end_char`` live as fields on the Chunk (popped out of the
    stored payload), not in ``metadata`` — but the UI needs them to measure
    cross-chunker *passage-span overlap* (whether two lanes with different
    chunkers surfaced the same region of a document, which doc_id matching can't
    tell). Attach them only when meaningful (``end > start``); chunks/stores
    without offsets leave them absent."""
    md = dict(chunk.metadata)
    # The multi-collection stamp (#253) rides on the chunk copy's metadata only
    # to survive the reranker; it is reported as ``Source.collection``, never
    # as a metadata key (the single-collection golden guards this).
    md.pop(STAMP_KEY, None)
    if chunk.end_char > chunk.start_char:
        md.setdefault("start_char", chunk.start_char)
        md.setdefault("end_char", chunk.end_char)
    return md


async def tenant_slot(
    tenant: str = Depends(resolve_tenant),
    quota=Depends(get_tenant_quota),
) -> AsyncIterator[str]:
    """Resolve the caller's tenant and hold one of its concurrency slots for the
    whole request — admission control so one tenant can't monopolize the shared
    embedding fleet. Yields the tenant for read-scoping."""
    async with quota.slot(tenant):
        yield tenant


def _check_allowlist(
    registry: CollectionRegistry, collection: str, tenant: str
) -> None:
    """The per-tenant ``TENANT_COLLECTIONS`` gate for an EXPLICITLY NAMED id.

    Unrestricted tenants pass. A restricted tenant may only name a collection in
    its set — else 404, the same body an unknown id gets, so membership isn't
    leaked.

    Explicit only: the implicit default is not this function's business any more.
    It used to be, and the copy of the rule it kept here (registry default if
    permitted, else ``sorted(allowed)[0]``) drifted from the listing's on TWO
    axes — visibility (this one never consulted the readable set) and order
    (lexicographic vs. the listing's insertion order). That drift is #419. The
    one remaining rule lives in :mod:`ragstack.api.default_collection`."""
    allowed = registry.permitted(allowed_collection_ids(tenant, settings.tenant_collections))
    if allowed is not None and collection not in allowed:
        raise HTTPException(
            status_code=404,
            detail=f"unknown collection {collection!r}; see GET /v1/collections",
        )


# `_resolve_entry` is the ONLY place /v1/query, /v1/retrieve, /v1/chunks and
# every member of the multi-collection path decide which collection to serve —
# and, for an omitted `collection`, it must agree with what GET /v1/collections
# advertised as `default`. It does so by CALLING the same symbol the listing
# does (`default_collection.resolve_default_entry` / `pick_default`), not by
# re-implementing the rule. That equivalence is pinned by
# tests/api/test_default_collection_resolution.py — the two used to be separate
# expressions and drifted, which is #419. Do not inline a fourth copy.
async def _resolve_entry(
    registry: CollectionRegistry, collection: str | None, principal: Principal
):
    """The registry entry for the selected collection, after the per-tenant
    allowlist AND the ownership check.

    **Explicitly named** (unchanged): an unknown or out-of-scope id is a 404 —
    explicit selection fails loudly rather than serving the wrong corpus — and a
    collection the caller may not READ is the *same* 404 (the ownership seam,
    :func:`enforce_access`), so "you can't read it" is indistinguishable from
    "it doesn't exist".

    **Omitted** (``collection is None``, and naming the pointer ``"default"`` is
    the same thing — ``default`` is not a collection, it is the name of the
    resolution, #276): the caller's OWN default, resolved against the allowlist
    ∩ their readable set exactly as ``GET /v1/collections`` computes the
    ``default`` it advertises. No readable collection at all is a 404 that names
    no id.

    So a 404 body can only ever name a collection the CALLER named: after this
    split the ``unknown collection {id!r}`` message is unreachable from the
    implicit branch. That property is now a consequence of the control flow
    rather than a rule someone has to remember."""
    if is_reserved_collection_id(collection):
        collection = None
    if collection is None:
        entry = await resolve_default_entry(registry, principal)
    else:
        _check_allowlist(registry, collection, principal.tenant)
        try:
            entry = registry.resolve(collection)
        except KeyError:
            raise HTTPException(
                status_code=404,
                detail=f"unknown collection {collection!r}; see GET /v1/collections",
            ) from None
    # Kept on BOTH branches, including after the readable-set pick: the
    # collection LIFECYCLE gate (dormant → 503 + restore) lives inside
    # enforce_access and filter_readable does not run it. It can never
    # contradict the pick — resolve_read_many and resolve_access are
    # semantically identical for `read`.
    await enforce_access(principal, entry.id, "read")
    # Stamp the registry id onto the request context so every log line this
    # request produces — the summary line included — names the collection. Every
    # collection-scoped route funnels through here, so this is the one place it
    # has to go. On a multi-collection request this loop runs once per member
    # and the LAST one wins; `collections=N` below says how many there were and
    # the summary line's `by_coll` carries the per-leg timings.
    ctx = current_context()
    if ctx is not None:
        ctx.collection = entry.id
    return entry


async def _resolve_retrieval(
    registry: CollectionRegistry,
    collection: str | None,
    collections: list[str] | None,
    principal: Principal,
    tenant: str,
    filters: dict[str, Any],
    exclude_boilerplate: bool = False,
    entries_out: list[CollectionEntry] | None = None,
) -> tuple[Any, dict[str, Any], dict[str | None, tuple[Any, dict[str, Any]]]]:
    """What a retrieve/query request runs over: ``(retriever, filters,
    expansion targets)``.

    Single collection (``collections`` absent): exactly the pre-#253 path —
    the entry's own retriever and one scoped filter dict, keyed ``None``.

    Multi-collection (``collections`` given): EVERY id is resolved through the
    registry, the tenant allowlist and ``enforce_access(read)`` — in request
    order, BEFORE any retrieval leg runs. The first refusal is the answer for
    the whole request: unknown / unreadable → 404 (the read seam never
    distinguishes the two, so membership is not leaked — same as the singular
    path), a dormant or restoring member → 503 + ``Retry-After`` (the
    lifecycle gate inside ``enforce_access`` submits that member's restore
    exactly as a single-collection read would; nothing else runs, no partial
    answer), a lost member → 409. Two ids that resolve to the same entry (the
    ``default`` pointer next to its target) are the same leg twice → 422.
    Share-based scope widening (:func:`shared_scope`) is computed ONCE per
    member and reused for both its retrieval leg and its context expansion.
    The result is a :class:`MultiCollectionRetriever` over the members' own
    retrievers — one single-collection leg each — and the caller's UNSCOPED
    filters (the wrapper scopes them per leg); the graph leg, when a graph
    store is wired, is one neighbourhood query across the members' physical
    collections.

    ``entries_out``, when given, receives the resolved entries in request
    order (one for the singular path) — the embedding input guard reads each
    one's policy."""
    # The one boundary both /v1/query and /v1/retrieve pass through, and it
    # runs BEFORE `scope_filters` merges the tenant keys — so what is checked
    # is exactly what the caller sent (#471). A value outside the grammar used
    # to reach the stores and become a 500 (Qdrant), a search error (ES) or a
    # silent zero-hit read (in-memory); it is a 400 here instead. The
    # interpreters re-check defensively for non-API callers.
    try:
        validate_filter_values(filters)
    except InvalidFilterValue as e:
        raise HTTPException(status_code=400, detail=str(e)) from e
    # ONLY after the caller's own dict has been validated (#597): the negation
    # is server-constructed, so validating it here would validate our own work
    # and blur the boundary the check above exists to police. Added once, at the
    # single seam both endpoints pass through, so it reaches every leg — dense,
    # BM25, each member of a multi-collection fan-out — AND the per-collection
    # filters that scope context expansion, so a `context_window` neighbour that
    # is itself a reference list is not attached either.
    if exclude_boilerplate:
        filters = _exclude_boilerplate(filters)
    if collections is None:
        entry = await _resolve_entry(registry, collection, principal)
        if entries_out is not None:
            entries_out.append(entry)
        scoped = scope_filters(filters, tenant, await shared_scope(entry, registry, principal))
        return entry.retriever, scoped, {None: (entry.vector_store, scoped)}
    entries: list[CollectionEntry] = []
    for cid in collections:
        entries.append(await _resolve_entry(registry, cid, principal))
    if len({e.id for e in entries}) != len(entries):
        raise HTTPException(
            status_code=422,
            detail="collections: two ids resolve to the same collection",
        )
    if entries_out is not None:
        entries_out.extend(entries)
    ctx = current_context()
    if ctx is not None:
        ctx.collections = len(entries)
    legs: list[CollectionLeg] = []
    targets: dict[str | None, tuple[Any, dict[str, Any]]] = {}
    for entry in entries:
        extra = await shared_scope(entry, registry, principal)
        legs.append(
            CollectionLeg(
                id=entry.id,
                retriever=entry.retriever,
                physical=entry.collection,
                vector_store=entry.vector_store,
                extra_tenants=extra,
            )
        )
        targets[entry.id] = (entry.vector_store, scope_filters(filters, tenant, extra))
    first = entries[0].retriever
    retriever = MultiCollectionRetriever(
        legs,
        graph_store=getattr(first, "graph_store", None),
        rrf_scorer=RRFScorer(k=settings.rrf_k),
        graph_context_score=getattr(first, "graph_context_score", settings.graph_context_score),
        graph_context_depth=getattr(first, "graph_context_depth", settings.graph_context_depth),
    )
    return retriever, filters, targets


def _check_embedding_input(
    entries: list[CollectionEntry],
    query: str,
    mode: str,
    degraded: list[DegradedEntry],
) -> None:
    """The embedding input length guard on the caller's query
    (``EMBEDDING_MAX_INPUT_CHARS``, per collection; ragstack/embed_input.py).

    Measured on the text the embedder will receive (after the collection's
    normalisation), in non-whitespace characters, per resolved collection —
    before any rewrite or retrieval runs, so a refusal costs nothing. Skipped
    for ``retrieval_mode: bm25``, which embeds nothing. Over the limit:
    ``refuse`` → 400 ``reason: embedding_input_too_long``; ``warn`` → the
    request runs unchanged (ragstack does not cut; the service does) and the
    response carries a ``degraded`` entry with component ``embedding`` whose
    reason starts ``embedding_input_too_long: chars=N limit=M``. Rewrite
    variants are server-generated and not checked here."""
    if mode == "bm25":
        return
    multi = len(entries) > 1
    for entry in entries:
        policy = entry.input_policy or resolve_policy(settings)
        n = policy.over_limit(query, role="query")
        if n is None:
            continue
        if policy.overflow == "refuse":
            raise EmbeddingInputTooLong(n, policy.max_chars, entry.id if multi else "")
        where = f" collection={entry.id}" if multi else ""
        reason = (
            f"{INPUT_TOO_LONG_REASON}: chars={n} limit={policy.max_chars}{where}; "
            "the query was embedded unchanged and the embedder will have cut it"
        )
        _degrade(degraded, "embedding", EmbeddingInputTooLong(n, policy.max_chars), reason=reason)


def _check_rerank_required(required: bool, reranker: Any, rerank: bool | None) -> None:
    """``rerank_required`` with no reranker to require is the caller's error
    (400), knowable before any retrieval runs."""
    if not required:
        return
    if reranker is None:
        raise HTTPException(
            status_code=400,
            detail="rerank_required: this server has no reranker (RERANK_ENABLED=false); "
            "drop rerank_required or name a registered `reranker`",
        )
    if rerank is False:
        raise HTTPException(
            status_code=400,
            detail="rerank_required contradicts rerank=false in the same request",
        )


def _override_model(builder, models: ModelRegistry, http, model_id: str | None, default):
    """Per-request model override: build from the registered ``model_id`` when
    given (via ``builder`` — build_generator_for / build_reranker_for), else return
    the server default. Resolution errors carry their HTTP status on the
    ``RegistryError`` (unknown id → 404, wrong-task model → 400), so the taxonomy
    stays single-sourced in the registry rather than re-derived here."""
    if not model_id:
        return default
    try:
        return builder(models, http, model_id)
    except RegistryError as e:
        detail = str(e)
        if e.status_code == 404:
            detail += "; see GET /v1/models/available"
        raise HTTPException(status_code=e.status_code, detail=detail) from None


@router.post("/retrieve", response_model=RetrieveResponse)
async def retrieve(
    request: RetrieveRequest,
    tenant: str = Depends(tenant_slot),
    principal: Principal = Depends(resolve_principal),
    registry: CollectionRegistry = Depends(get_collections),
    rewriters=Depends(get_rewriters),
    reranker=Depends(get_reranker),
    models: ModelRegistry = Depends(get_model_registry),
    http=Depends(get_http_client),
) -> RetrieveResponse:
    """Retrieve relevant chunks (caller's tenant + public) via hybrid
    vector + BM25 retrieval (+ optional cross-encoder rerank), without
    generating an answer.

    ``rewrite_strategies`` (#750) runs the same pre-generation pipeline as
    /v1/query: expand the query (HyDE / multi-query), retrieve each variant,
    RRF-fuse across variants, rerank ONCE against the original query, cut to
    ``top_k``. It never generates, and the response carries no
    ``rewritten_queries``."""
    # The query TEXT is never logged (#114); its 8-hex fingerprint is, so two
    # occurrences of the same query can be correlated across requests. Computed
    # here because the middleware cannot read the request body.
    note_query_sha(request.query)
    # `authz` is not an optional stage: since #419 _resolve_retrieval is a
    # batched ACL round trip to Postgres plus the lifecycle gate, i.e. an
    # EXTERNAL call. ADR-0006 makes the Go trigger a residual over "everything
    # not attributable to an external call", so leaving this untimed would
    # inflate the Python layer's apparent cost (#427 W3).
    resolved: list[CollectionEntry] = []
    with stage("authz"):
        retriever, filters, targets = await _resolve_retrieval(
            registry, request.collection, request.collections, principal, tenant,
            request.filters, request.exclude_boilerplate, entries_out=resolved,
        )
    shared_reranker = reranker
    reranker = _override_model(build_reranker_for, models, http, request.reranker, reranker)
    _check_rerank_required(request.rerank_required, reranker, request.rerank)
    rerank_report = RerankReport()
    # The fallbacks this request takes (#748). Emitted only when non-empty.
    degraded: list[DegradedEntry] = []
    _check_embedding_input(resolved, request.query, request.retrieval_mode, degraded)
    # Same expansion as /query, after authz so a refused request costs no LLM
    # call. The default ["passthrough"] yields [request.query] — the exact
    # single-variant path this endpoint always took.
    with stage("rewrite"):
        variants = await _expand_query(
            request.query, request.rewrite_strategies, rewriters, degraded
        )
    scored = await _retrieve_fused(
        retriever,
        reranker,
        request.query,
        variants,
        request.top_k,
        filters,
        request.use_graph,
        rerank=request.rerank,
        rerank_candidates=request.rerank_candidates,
        tenant_id=tenant,
        mode=request.retrieval_mode,
        degraded=degraded,
        rerank_shared=reranker is shared_reranker,
        rerank_required=request.rerank_required,
        rerank_report=rerank_report,
    )
    # The glossary read (#754) is one more batched text-index round trip over
    # the FINAL sources — after the rerank and the top_k cut, so it can touch
    # neither the ranking nor the pool, and only when asked for.
    if request.include_symbol_glossary:
        scored = await _glossary_for_sources(retriever, scored, filters, tenant)
    # `expand` likewise: N batched get_chunks round trips to the vector store.
    # Recorded even when context_window=0 makes it a no-op — "we timed it and it
    # was zero" is a fact; a missing field is an unanswered question.
    with stage("expand"):
        context = await _expand_sources(targets, scored, request.context_window)
    return RetrieveResponse(
        sources=_to_sources(
            scored, context, include_symbol_glossary=request.include_symbol_glossary
        ),
        degraded=degraded or None,
        reranker_model=rerank_report.model,
    )


class PromptTemplatesResponse(BaseModel):
    templates: list[dict[str, Any]]


@router.get("/prompt-templates", response_model=PromptTemplatesResponse)
async def list_prompt_templates(
    templates: Mapping[str, PromptTemplate] = Depends(get_prompt_templates),
) -> PromptTemplatesResponse:
    """The templates this tenant offers for /v1/query generation (ADR-0008).

    Read-only, and it returns each template's DECLARATION — id, version, hash,
    label, output shape, columns, slots — never its `system`/`user` bodies. The
    prompt text is operator configuration; a caller needs to know which knobs
    exist and what they accept, not what the server will say to the model.

    A tenant with none configured answers 200 with an empty list rather than 404:
    the capability being unconfigured is a normal state, and an empty list lets a
    client hide its template picker without a version check. Ordered by id so the
    response is stable across restarts.
    """
    return PromptTemplatesResponse(
        templates=[to_wire(templates[k]) for k in sorted(templates)]
    )


@router.get("/chunks", response_model=ChunksResponse)
async def get_chunks(
    ids: str = "",
    collection: str | None = None,
    tenant: str = Depends(tenant_slot),
    principal: Principal = Depends(resolve_principal),
    registry: CollectionRegistry = Depends(get_collections),
) -> ChunksResponse:
    """Fetch chunks by id from a collection's vector store (tenant-scoped).

    ``ids`` is a comma-separated list — typically the ``prev_chunk_id`` /
    ``next_chunk_id`` carried in a Source's metadata — so a client can expand a
    retrieved chunk's neighbouring context. Unknown or out-of-scope ids are
    silently omitted; order follows the request. More than ``max_chunk_ids``
    entries is a 422 (issue #87) — rejected outright rather than silently
    truncated, so a caller relying on the tail of a long list finds out instead
    of getting a quietly incomplete response. ``collection`` selects the
    registry collection (default when omitted); an unknown id 404s."""
    id_list = [x for x in (i.strip() for i in ids.split(",")) if x]
    max_ids = settings.max_chunk_ids
    if max_ids > 0 and len(id_list) > max_ids:
        raise HTTPException(
            status_code=422,
            detail=f"ids: at most {max_ids} allowed (got {len(id_list)})",
        )
    if not id_list:
        return ChunksResponse(chunks=[])
    entry = await _resolve_entry(registry, collection, principal)
    store = entry.vector_store
    if store is None:  # pragma: no cover - all wired entries carry a store
        return ChunksResponse(chunks=[])
    try:
        chunks = await store.get_chunks(
            id_list, scope_filters({}, tenant, await shared_scope(entry, registry, principal))
        )
    except (UnknownFilterKey, InvalidFilterValue) as e:
        # Refuse rather than silently ignore an unsupported scope key (#197) or
        # an unrepresentable value (#471) — a store's shared predicate rejected
        # it before any filtering happened.
        raise HTTPException(status_code=400, detail=str(e)) from e
    return ChunksResponse(
        chunks=[
            ChunkOut(doc_id=c.doc_id, chunk_id=c.id, content=c.content, metadata=c.metadata)
            for c in chunks
        ]
    )


def _resolve_template(
    templates: Mapping[str, PromptTemplate], name: str | None
) -> PromptTemplate | None:
    """The requested template, or None when the request named none.

    An unknown id is a 404, matching how an unknown collection is answered: the
    caller named something that does not exist here. A server with no templates
    configured therefore answers 404 for every id, which is how a client learns
    the capability is absent without a version check.
    """
    if name is None:
        return None
    template = templates.get(name)
    if template is None:
        raise HTTPException(status_code=404, detail=f"unknown prompt template: {name!r}")
    return template


def _validate_template_vars(template: PromptTemplate, vars: Mapping[str, str]) -> None:
    """Refuse bad slot values as a 422, before any work is done.

    Renders against a placeholder context purely to exercise the slot rules —
    undeclared key, missing required slot, over-length value. The real render
    happens later with the actual passages; doing it twice is cheap (string
    building) and buys the fail-fast ordering above.
    """
    try:
        render(template, vars, "")
    except TemplateRenderError as exc:
        raise HTTPException(status_code=422, detail=str(exc)) from exc


def _resolved_model(generator: Any) -> str | None:
    """The model id that generation would actually use, for the response echo.

    Read off the live client rather than from the request, because the request's
    `llm` is optional and the server default is what applies when it is absent —
    and that default is exactly what can change under a template without anyone
    noticing (ADR-0008 decision 5).
    """
    llm = getattr(generator, "llm", None)
    model = getattr(llm, "model", None)
    return model if isinstance(model, str) else None


def _fallback_answer(prefix: str, query_text: str, sources: list[Source]) -> str:
    """A non-generated answer (no LLM configured, or generation failed) that still
    surfaces what was retrieved so the caller gets the sources, not just an error."""
    if sources:
        return (
            f"{prefix} retrieved {len(sources)} chunks for query "
            f"{query_text!r}; top score {sources[0].score:.4f}"
        )
    return f"{prefix} no relevant chunks found for query {query_text!r}"


@router.post("/query", response_model=QueryResponse)
async def query(
    request: QueryRequest,
    tenant: str = Depends(tenant_slot),
    principal: Principal = Depends(resolve_principal),
    registry: CollectionRegistry = Depends(get_collections),
    generator=Depends(get_generator),
    templates: Mapping[str, PromptTemplate] = Depends(get_prompt_templates),
    rewriters=Depends(get_rewriters),
    reranker=Depends(get_reranker),
    models: ModelRegistry = Depends(get_model_registry),
    http=Depends(get_http_client),
) -> QueryResponse:
    """Full RAG flow: optionally rewrite the query (HyDE / multi-query), hybrid-
    retrieve for each variant (caller's tenant + public), fuse with RRF,
    optionally cross-encoder rerank, and generate a grounded answer. When no LLM
    endpoint is configured the answer is a retrieval-only placeholder.

    Per-request ``llm`` / ``reranker`` overrides swap those clients for this
    request only (the global assignment is untouched) — the corpus and, for the
    llm override, the retrieval path stay fixed, so it's a clean A/B.
    """
    note_query_sha(request.query)  # fingerprint only, never the text (#114)
    generator = _override_model(build_generator_for, models, http, request.llm, generator)
    # Resolve and VALIDATE the template before any retrieval leg runs. A bad
    # request should cost nothing: an unknown id or an undeclared slot is a fact
    # about the request, knowable up front, and answering it after a full
    # retrieval would burn embedding and store work to return an error. Same
    # order the collection checks already use (see _resolve_retrieval).
    template = _resolve_template(templates, request.template)
    if template is not None:
        _validate_template_vars(template, request.template_vars)
    shared_reranker = reranker
    reranker = _override_model(build_reranker_for, models, http, request.reranker, reranker)
    _check_rerank_required(request.rerank_required, reranker, request.rerank)
    rerank_report = RerankReport()
    # The fallbacks this request takes (#748). Emitted only when non-empty.
    degraded: list[DegradedEntry] = []
    # `authz` is not an optional stage: since #419 _resolve_retrieval is a
    # batched ACL round trip to Postgres plus the lifecycle gate, i.e. an
    # EXTERNAL call. ADR-0006 makes the Go trigger a residual over "everything
    # not attributable to an external call", so leaving this untimed would
    # inflate the Python layer's apparent cost (#427 W3).
    resolved: list[CollectionEntry] = []
    with stage("authz"):
        retriever, filters, targets = await _resolve_retrieval(
            registry, request.collection, request.collections, principal, tenant,
            request.filters, request.exclude_boilerplate, entries_out=resolved,
        )
    _check_embedding_input(resolved, request.query, request.retrieval_mode, degraded)
    with stage("rewrite"):
        variants = await _expand_query(
            request.query, request.rewrite_strategies, rewriters, degraded
        )
    scored = await _retrieve_fused(
        retriever,
        reranker,
        request.query,
        variants,
        request.top_k,
        filters,
        request.use_graph,
        rerank=request.rerank,
        rerank_candidates=request.rerank_candidates,
        tenant_id=tenant,
        mode=request.retrieval_mode,
        degraded=degraded,
        rerank_shared=reranker is shared_reranker,
        rerank_required=request.rerank_required,
        rerank_report=rerank_report,
    )

    # Context expansion is strictly post-rank: it reads the final ``scored``
    # list and only decorates the sources. The generator sees the decorated
    # sources, so with ``context_window > 0`` the answer is grounded in each
    # passage plus its neighbours (see RagGenerator._format_context).
    # `expand` likewise: N batched get_chunks round trips to the vector store.
    # Recorded even when context_window=0 makes it a no-op — "we timed it and it
    # was zero" is a fact; a missing field is an unanswered question.
    with stage("expand"):
        context = await _expand_sources(targets, scored, request.context_window)
    sources = _to_sources(scored, context)
    # Provenance describes what PRODUCED the answer, so it is set only where a
    # templated generation actually succeeded. A request that named a template
    # but fell back — no LLM wired, or the transport failed — must not claim the
    # template generated the text it did not generate.
    used_template: PromptTemplate | None = None
    truncated = False
    if generator is None:
        answer = _fallback_answer("[LLM not configured]", request.query, sources)
    else:
        try:
            with stage("generate"):
                if template is None:
                    # The server setting applies here too. It previously did not:
                    # llm_max_output_tokens was read at exactly ONE site and only
                    # when a template omitted its own ceiling, so the untemplated
                    # answer kept the hardcoded 512 the fix was written to remove,
                    # while the setting's own comment claimed to be "the floor
                    # everything else uses". Default is still 512, so a deployment
                    # that does not raise it is unchanged.
                    answer = await generator.generate(
                        request.query, sources, max_tokens=settings.llm_max_output_tokens
                    )
                else:
                    used_template = template
                    # Render with the SAME context text the default path builds,
                    # so a templated answer is grounded identically — same budget,
                    # same passage-first fitting.
                    system, user = render(
                        template, request.template_vars, generator.format_context(sources)
                    )
                    # A template may raise its own ceiling; otherwise the server's.
                    answer, truncated = await generator.generate_with(
                        system,
                        user,
                        max_tokens=template.max_output_tokens or settings.llm_max_output_tokens,
                    )
        except Exception as e:
            # Retrieval already succeeded — don't fail the whole query on an LLM
            # outage or a malformed/empty response. Return the sources with a note
            # — and a `degraded` entry (#748), so a caller can tell this
            # placeholder from a generated answer without parsing the text.
            #
            # A TemplateRenderError cannot reach here: bad `template_vars` are
            # refused as a 422 BEFORE retrieval runs, so this branch only ever
            # covers the transport.
            log.warning("answer generation failed; returning sources only", exc_info=True)
            _degrade(degraded, "generation", e)
            answer = _fallback_answer("[answer generation failed]", request.query, sources)
            used_template = None
            truncated = False
    return QueryResponse(
        answer=answer,
        sources=sources,
        rewritten_queries=variants,
        template=used_template.id if used_template else None,
        template_version=used_template.version if used_template else None,
        template_hash=used_template.hash if used_template else None,
        # Only on the templated path. Echoing the model on EVERY response would
        # add a key to untemplated answers that they did not carry before
        # ADR-0008, which is precisely the byte-identity that decision 2
        # guarantees and this endpoint's golden test enforces. The field exists
        # to attribute a templated result to the model that produced it; there is
        # no such question to answer when no template was used.
        model=_resolved_model(generator) if used_template else None,
        truncated=True if (used_template and truncated) else None,
        degraded=degraded or None,
        reranker_model=rerank_report.model,
    )
