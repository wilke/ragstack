"""Shared data models for RAGStack."""
from __future__ import annotations

from typing import Any, Literal

from pydantic import (
    BaseModel,
    Field,
    SerializerFunctionWrapHandler,
    model_serializer,
    model_validator,
)
from pydantic.json_schema import SkipJsonSchema


class Section(BaseModel):
    """One section of a document's structure (#828, design note §3).

    ``start``/``end`` are a half-open range of Unicode code points into
    ``Document.content`` — the coordinates ``Chunk.start_char``/``end_char``
    use — so stamping a chunk is an offset-overlap computation, never a string
    search. ``level`` is TREE DEPTH (1 = top level), not the heading rank the
    source wrote; that is ``rank``, kept for debugging only and never stamped.
    ``path`` holds the titles of the titled ancestors and this section,
    outermost first (an untitled ancestor contributes nothing). ``roles`` are
    this section's OWN ``roles/1`` tags — sorted, distinct, never empty, or
    ``None`` while unclassified; the tags a chunk inherits from the sections
    above it are added by the stamp, never written back here. The invariants
    are checked by :func:`ragstack.ingestion.structure.validate_structure`.
    """

    start: int
    end: int
    level: int
    title: str | None
    path: list[str]
    roles: list[str] | None
    role_source: str | None
    rank: int | None = None
    locator: str | None = None


#: The block kinds a :class:`Block` may carry (#828 §3).
BLOCK_KINDS = (
    "prose", "heading", "code", "list", "quote", "table", "figure",
    "figure_caption", "table_caption", "math", "front_matter",
)


class Block(BaseModel):
    """One block of a document's structure: a sequence element, not a tree
    node. Blocks do not overlap, are sorted by ``start`` and need not cover the
    text. ``label`` is set on captions only — the normalised label
    (``Figure 3``, ``Table S1``)."""

    start: int
    end: int
    kind: str
    label: str | None = None


#: ``DocumentStructure.schema_version`` this code writes and accepts.
STRUCTURE_SCHEMA_VERSION = "ragstack.structure/1"


class DocumentStructure(BaseModel):
    """A document's structure as data (#828 §3): a section tree in document
    pre-order (a container before its first child), a block sequence, where it
    came from (``structure_source``: ``parsed`` | ``inferred``; ``adapter``: the
    fine identity, ``markdown/1`` …) and the binding to ONE text
    (``content_sha256``, the sha256 of the UTF-8 encoding of
    ``Document.content``). ``model_dump()`` is the serialisation the JSONL
    ``structure`` key carries and a later Shock series can store unchanged
    (§4.1); ``schema_version`` versions it."""

    schema_version: str = STRUCTURE_SCHEMA_VERSION
    content_sha256: str
    sections: list[Section]
    blocks: list[Block]
    structure_source: str
    adapter: str


class Document(BaseModel):
    """A source document before chunking.

    ``structure`` (#828) is the document's own structure, or ``None`` =
    *unknown* (never "one big section"). A ``None`` is OMITTED from
    ``model_dump()`` — the ``Chunk.symbol_glossary`` / ``ScoredChunk.collection``
    precedent — so every document dumped without structure is byte-identical to
    one dumped before the field existed."""

    id: str
    content: str
    metadata: dict[str, Any] = Field(default_factory=dict)
    source: str = ""
    structure: DocumentStructure | SkipJsonSchema[None] = None

    @model_serializer(mode="wrap")
    def _omit_absent_structure(self, handler: SerializerFunctionWrapHandler):
        data = handler(self)
        if data.get("structure") is None:
            data.pop("structure", None)
        return data


class Chunk(BaseModel):
    """A passage-level fragment of a Document."""

    id: str
    doc_id: str
    content: str
    embedding: list[float] | None = None
    metadata: dict[str, Any] = Field(default_factory=dict)
    start_char: int = 0
    end_char: int = 0
    #: Definitions, copied from this chunk's own document, of the symbols that
    #: occur in this chunk (#754): one ``"<symbol> — <definition>"`` line each.
    #: Indexed as its own BM25 field (``symbol_glossary`` in Elasticsearch),
    #: never embedded and never part of ``content``. ``""`` = none / not built.
    symbol_glossary: str = ""

    @model_serializer(mode="wrap")
    def _omit_empty_symbol_glossary(self, handler: SerializerFunctionWrapHandler):
        """An empty glossary is omitted from ``model_dump()`` so an embedding
        file or archive written with the step off is byte-identical to one
        written before the field existed (the ``ScoredChunk.collection``
        precedent below)."""
        data = handler(self)
        if not data.get("symbol_glossary"):
            data.pop("symbol_glossary", None)
        return data


# Trust ladder bounds for ``Triple.confidence`` (#347). ``LLM_MAX_CONFIDENCE`` is
# the no-launder cap: an LLM can propose (1) but never corroborate (2) or verify (3).
CONFIDENCE_MAX = 3
LLM_MAX_CONFIDENCE = 1
DERIVED_BY_LLM = "llm"


class Triple(BaseModel):
    """A knowledge-graph (subject, predicate, object) triple.

    A triple carries **two** provenance stamps, both set server-side at ingest:
    ``tenant_id`` (who owns it) and ``collection`` (which corpus it was derived
    from). They are independent isolation axes — ``tenant_id`` scopes rows within
    a corpus, ``collection`` is the boundary a multi-collection deployment uses to
    serve several orgs (see ``tenancy.allowed_collection_ids``). Both are honoured
    on read and delete; a triple with an empty ``collection`` (legacy data written
    before #209) is invisible to any collection-scoped caller — fail closed.

    A third, independent axis is **epistemic provenance** (#347): *why should you
    believe this*. ``evidence`` is the verbatim span the triple was read from,
    ``chunk_id`` points back at the chunk that produced it, ``derived_by`` names
    the producer (``"llm"``, ``"tool:<source>"``, or ``""`` when unknown) and
    ``confidence`` is a 0–3 trust ladder: 0 unknown/proposed, 1 LLM-plausible,
    2 corroborated by a real tool call, 3 verified against a structured source.
    ``subject_id`` / ``object_id`` are optional typed identifiers (e.g.
    ``bvbrc:genome:<id>``) that make a tool-verified triple checkable; the
    free-text ``subject`` / ``object`` stay the display form.

    All six default empty/zero and, unlike the two scope stamps, **fail open**: an
    unstamped triple is *unfiltered*, not invisible (see
    ``HybridRetriever._graph_context`` for why). The one hard rule is
    no-laundering — belief must never self-assert as evidence — so an
    ``"llm"``-derived triple can never carry ``confidence > 1``; that is enforced
    here at the model so no write path can bypass it.

    The field set is also the record shape of the archive's reserved ``triples``
    role (#353): ``model_dump()`` must stay JSON-serialisable.
    """

    subject: str
    predicate: str
    object: str
    doc_id: str = ""
    tenant_id: str = ""
    collection: str = ""
    # --- epistemic provenance (#347); all optional, all default-empty ---
    evidence: str = ""
    chunk_id: str = ""
    derived_by: str = ""
    confidence: int = Field(default=0, ge=0, le=CONFIDENCE_MAX)
    subject_id: str = ""
    object_id: str = ""

    @model_validator(mode="after")
    def _no_laundering(self) -> Triple:
        """An LLM-derived triple is at most ``LLM_MAX_CONFIDENCE``: levels 2 and 3
        have to be *earned* by a tool/structured source, never self-asserted."""
        if self.derived_by == DERIVED_BY_LLM and self.confidence > LLM_MAX_CONFIDENCE:
            raise ValueError(
                f"derived_by={DERIVED_BY_LLM!r} caps confidence at {LLM_MAX_CONFIDENCE}; "
                f"got {self.confidence}"
            )
        return self


class ScoredChunk(BaseModel):
    """A Chunk annotated with a relevance score.

    ``collection`` is the registry collection id the chunk was retrieved from,
    stamped only by multi-collection fan-out (``collections``, issue #253);
    ``None`` everywhere else. It is part of the chunk's identity in RRF fusion
    (:meth:`~ragstack.scoring.scorers.RRFScorer.fuse` keys on
    ``(collection, chunk.id)``), which is what lets a document present in two
    collections appear once per collection instead of being merged — the two
    copies share a chunk id but not a collection. Never persisted: stores take
    ``Chunk``, not ``ScoredChunk``.
    """

    chunk: Chunk
    score: float
    retrieval_method: str = "hybrid"  # vector | bm25 | graph | hybrid
    collection: str | None = None

    @model_serializer(mode="wrap")
    def _omit_absent_collection(self, handler: SerializerFunctionWrapHandler):
        """An absent stamp is omitted from ``model_dump()`` so every dump made
        before the field existed (eval goldens, the #347 graph-leg golden) is
        byte-identical; only a stamped chunk shows the key."""
        data = handler(self)
        if data.get("collection") is None:
            data.pop("collection", None)
        return data


class ContextChunk(BaseModel):
    """One neighbouring chunk attached to a :class:`Source` by server-side
    context expansion (``context_window``, issue #322). ``position`` is the
    offset from the source in chunks: ``-1`` is the immediately preceding chunk,
    ``1`` the following one. Carries no score — the score belongs to the
    matched chunk only."""

    chunk_id: str
    position: int
    content: str


class Source(BaseModel):
    """A source reference returned in query responses.

    ``context`` is the source's document neighbours (``context_window > 0``),
    ordered by position, or ``None`` — and a ``None`` is OMITTED from the
    serialized form rather than emitted as ``"context": null``, so a request
    that did not ask for expansion gets a response byte-identical to the one it
    got before the field existed (the contract lists ``context`` as optional,
    not nullable). Only the ``context`` key is touched: ``metadata`` values that
    are ``None`` (``prev_chunk_id`` on a document's first chunk) still serialize
    as ``null``, exactly as before — which is why this is a targeted serializer
    and not ``exclude_none``.

    ``collection`` (issue #253) is the registry collection id the source came
    from, stamped only by a multi-collection request (``collections``) and
    omitted from the serialized form when ``None`` under the same rule — so a
    single-collection request's response is byte-identical to before.

    ``symbol_glossary`` (#754) is the chunk's symbol glossary, set by
    ``/v1/retrieve`` only when the request asked for it
    (``include_symbol_glossary: true``) — and then on EVERY source, as ``""``
    when the chunk has none, so "none" and "not requested" stay
    distinguishable. ``None`` (not requested) is omitted under the same rule.
    """

    doc_id: str
    chunk_id: str
    content: str
    score: float
    metadata: dict[str, Any] = Field(default_factory=dict)
    # ``SkipJsonSchema[None]``: the served OpenAPI shows ``context`` (and
    # ``collection``, ``symbol_glossary``) as optional — not nullable —
    # matching contracts/schemas/source.json.
    context: list[ContextChunk] | SkipJsonSchema[None] = None
    collection: str | SkipJsonSchema[None] = None
    symbol_glossary: str | SkipJsonSchema[None] = None

    # Deliberately no return annotation: with one, pydantic replaces the model's
    # serialization JSON schema (what /openapi.json shows for Source) by the
    # annotation's — an opaque ``{"type": "object"}``. Unannotated, it keeps the
    # field-level schema.
    @model_serializer(mode="wrap")
    def _omit_absent_context(self, handler: SerializerFunctionWrapHandler):
        data = handler(self)
        for key in ("context", "collection", "symbol_glossary"):
            if data.get(key) is None:
                data.pop(key, None)
        return data


#: The stages a query/retrieve request can fall back on — the ``component``
#: enum of ``contracts/schemas/degraded_entry.json``. ``graph`` and ``context``
#: are reserved: no fallback exists for them today and none is invented.
#: ``vector`` and ``text`` (a partial retrieval leg, go-api-phase1 step P21) are
#: in the enum so this model accepts every value the contract allows; this
#: implementation never emits them — a failed leg is a 503 here, and
#: ``observability.fallbacks.FALLBACK_COMPONENTS`` (what ``_degrade`` may
#: record) deliberately does not list them.
DegradedComponent = Literal[
    "rerank", "generation", "rewrite", "graph", "context", "embedding", "vector", "text"
]


class DegradedEntry(BaseModel):
    """One stage of a request that fell back to a lower-quality path (#748).

    Carried on ``QueryResponse.degraded`` / ``RetrieveResponse.degraded``, and
    only when non-empty: the request still succeeded and every result in it is
    real, but the ranking (``rerank``: RRF order and RRF scores instead of
    cross-encoder relevance), the answer (``generation``: the retrieval-only
    placeholder), the variant set (``rewrite``: a strategy that raised) or the
    query vector (``embedding``: the query was over the embedder's input limit
    under ``EMBEDDING_INPUT_OVERFLOW=warn``, so the service embedded a cut
    query) is not what this server normally produces. ``reason`` is the exception class
    and first message line, at most 200 characters, credentials scrubbed — see
    ``observability.fallbacks.degraded_reason``.
    """

    component: DegradedComponent
    reason: str = Field(max_length=200)
