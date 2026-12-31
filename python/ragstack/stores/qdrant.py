"""Qdrant-backed VectorStore adapter."""
from __future__ import annotations

import asyncio
import hashlib
import json
import logging
import re
import time
import uuid
from dataclasses import dataclass
from time import perf_counter
from typing import Any

# httpx is a hard dependency of qdrant-client (which this module imports
# unconditionally), so this adds no new install requirement. Needed at module
# scope because _failure_kind classifies the transport exception types.
import httpx
from qdrant_client import AsyncQdrantClient
from qdrant_client.http.exceptions import ApiException, UnexpectedResponse
from qdrant_client.models import (
    Condition,
    Datatype,
    Distance,
    FieldCondition,
    Filter,
    MatchAny,
    MatchValue,
    PayloadSchemaType,
    PointIdsList,
    PointStruct,
    QuantizationSearchParams,
    SearchParams,
    VectorParams,
)

from ragstack.models import Chunk, ScoredChunk
from ragstack.stores.errors import (
    KIND_ERROR,
    KIND_TIMEOUT,
    KIND_UNREACHABLE,
    OversizedPointError,
    StoreUnavailable,
    VectorDimMismatch,
)
from ragstack.stores.filters import PAYLOAD_RESERVED as _PAYLOAD_RESERVED
from ragstack.stores.filters import (
    Not,
    payload_matches,
    validate_filter_values,
    validate_filters,
)
from ragstack.tenancy import DEFAULT_TENANT, OWNER_FIELD, tenant_of

log = logging.getLogger(__name__)

# Payload field carrying the tenant on every point. Indexed so tenant-filtered
# counts and searches use the index instead of scanning the whole collection.
# The payload key records the chunk's writer/owner — see tenancy.OWNER_FIELD
# and ADR-0003 decision 1; access is decided at the collection (resolve_access),
# this filter is defence in depth.
_TENANT_FIELD = OWNER_FIELD

# Upsert request sizing (#177). Qdrant rejects a request body over
# ``service.max_request_size_mb`` (32 MiB by default) and rejects the WHOLE
# request — every point in it, not just the oversized one. A count-only batch
# of 256 points is fine for ordinary chunks, but a handful of poison rows (a
# paper's ~1 MB reference list mis-extracted into ``title``/``citation``, copied
# onto many chunks) push one batch over the limit and the whole file's upsert
# fails. So batches are bounded by estimated bytes as well as by count.
#
# The estimate is an UPPER bound on what qdrant-client's REST path sends:
# - vector: 25 bytes per dimension. pydantic-core writes a float with
#   1e-5 <= |x| < 1e16 in plain decimal, so the longest form is e.g.
#   ``-0.000012345678901234568`` (24 chars) plus a comma; exponent forms
#   (``-2.2250738585072014e-308``) are no longer. Typical embeddings measure
#   ~20-21.5 bytes/dim, so this over-counts ordinary vectors by ~20%.
# - payload: ``len(json.dumps(payload))`` with ``ensure_ascii=True``, whose
#   ``\uXXXX`` escapes are never shorter than the UTF-8 the client sends.
# - a fixed per-point allowance for the id and the JSON keys/brackets.
# The default cap (28 MiB) is chosen so an ordinary 256-point batch of 4096-d
# vectors (25 MiB of vector at the worst-case per-dim bound, plus a few KB of
# payload per point: ~25.6 MiB estimated) still goes as ONE request —
# behaviour for normal data is unchanged — and because the estimate is an
# upper bound, a request it admits is at most 28 MiB on the wire, ~12% under
# the server's 32 MiB.
UPSERT_MAX_BYTES_DEFAULT = 28 * 1024 * 1024
_VECTOR_BYTES_PER_DIM = 25
_POINT_OVERHEAD_BYTES = 128


def _point_bytes_estimate(point: PointStruct) -> int:
    """Upper-bound estimate of ``point``'s share of an upsert request body."""
    vector = point.vector
    dims = len(vector) if isinstance(vector, list) else 0
    payload_bytes = len(json.dumps(point.payload or {}, default=str))
    return _POINT_OVERHEAD_BYTES + dims * _VECTOR_BYTES_PER_DIM + payload_bytes


def _largest_payload_field(payload: dict[str, Any]) -> tuple[str, int]:
    """The payload key with the longest JSON-serialized value, and that length."""
    best, best_len = "", 0
    for k, v in payload.items():
        n = len(json.dumps(v, default=str))
        if n > best_len:
            best, best_len = k, n
    return best, best_len


# Upper bound (seconds) on a tenant-filtered count, so an unindexed large
# collection degrades to "unavailable" fast instead of hanging the read.
_COUNT_TIMEOUT_S = 5
# Upper bound (seconds) on the opt-in post-mortem probe (#427 W9). It CANNOT be
# left to the client's own timeout: that is `qdrant_timeout`, 30 s by default and
# 60 s on the two tenants serving the collection from the incident, so an
# unbounded probe would add a minute to a request that has already failed.
_PROBE_TIMEOUT_S = 2.0
# One probe per collection per this many seconds. A store having a bad minute
# must not earn a probe per failed request.
_PROBE_MIN_INTERVAL_S = 60.0
# Module-level alias, deliberately: it is the seam tests drive the rate limiter
# through (monkeypatch a controllable clock) — same style as the existing
# `monkeypatch.setattr(qdrant_mod, "AsyncQdrantClient", ...)`. Monotonic, so a
# system clock step cannot open or wedge the window.
_monotonic = time.monotonic

__all__ = [
    "QdrantVectorStore",
    "VectorDimMismatch",
    "collection_name",
    "CollectionHealth",
]


def _failure_kind(e: Exception) -> str:
    """Classify a qdrant-client failure into a :data:`STORE_FAILURE_KINDS` value.

    Lives here rather than in ``stores/errors.py`` on purpose: ``errors.py`` is
    documented dependency-free so a caller can catch ``StoreUnavailable``
    without importing an optional backend, and this mapping needs ``httpx``.

    .. rubric:: The ordering is load-bearing

    ``httpx.ConnectTimeout`` **is a subclass of** ``httpx.TimeoutException``, so
    the connect branch must be checked FIRST. Get it the other way round and a
    connect timeout is reported as ``timeout``, which tells the user "retry, the
    second read is warm" about a store they never reached. See
    ``stores/errors.py`` for why that distinction is worth a comment this long.
    """
    # `source` is what ResponseHandlingException carries the transport error on;
    # __cause__ covers a plain `raise ... from`. Deliberately duplicated from
    # `_describe_failure` rather than factored out — that method's sentence is
    # the one artefact that made the #427 incident diagnosable and it is left
    # byte-for-byte alone.
    cause = getattr(e, "source", None) or getattr(e, "__cause__", None)
    inner = cause if cause is not None else e
    if isinstance(inner, (httpx.ConnectTimeout, httpx.ConnectError)):
        return KIND_UNREACHABLE
    if isinstance(inner, httpx.TimeoutException):
        # ReadTimeout / WriteTimeout / PoolTimeout — connected, then too slow.
        return KIND_TIMEOUT
    return KIND_ERROR


def _count_timed_out(e: Exception) -> bool:
    """Whether an exact count failed by running out of time:

    * the client's own timeout (``_failure_kind`` == ``KIND_TIMEOUT``);
    * Qdrant answering 408;
    * Qdrant answering a 5xx whose error text says "timed out" (matched
      case-insensitively), which is how it reports the ``?timeout=`` the count
      was sent with expiring server-side, e.g. a 500 with ``"... Timeout error:
      Operation 'count' timed out after 5s"``.

    The async REST client does not derive its HTTP timeout from that
    parameter, so with ``QDRANT_TIMEOUT`` above ``_COUNT_TIMEOUT_S`` the
    server's answer is the usual form."""
    if isinstance(e, UnexpectedResponse) and isinstance(e.status_code, int):
        if e.status_code == 408:
            return True
        if e.status_code >= 500:
            text = bytes(e.content or b"").decode("utf-8", errors="replace")
            return "timed out" in text.lower()
        return False
    return _failure_kind(e) == KIND_TIMEOUT


@dataclass(frozen=True)
class CollectionHealth:
    """A point-in-time read of a Qdrant collection's optimizer state, for
    backpressure (#141). ``status`` is Qdrant's collection status
    (``green`` = idle/indexed, ``yellow`` = optimizing, ``grey`` = pending,
    ``red`` = error); ``optimizer_ok`` is False when the optimizer reports an
    error; ``segments_count`` is the current segment count (a coarse progress
    signal). See :class:`ragstack.stores.backpressure.BackpressuredVectorStore`."""

    status: str
    optimizer_ok: bool
    segments_count: int
    #: Points stored vs. vectors actually indexed, as OBSERVABILITY only — do not
    #: derive a backlog from their difference. Measured on live collections, that
    #: difference is unsound in both regimes:
    #:
    #: - below Qdrant's ``indexing_threshold`` no HNSW is built, so
    #:   ``indexed_vectors_count`` is 0 *by design, forever* — a permanent phantom
    #:   backlog exactly during the ramp-up of every bulk load;
    #: - on a mature collection ``indexed`` routinely EXCEEDS ``points`` (observed
    #:   +125,051 on a 24.8M-point production collection), so any clamped
    #:   difference pins to 0 precisely where a backlog signal would matter.
    #:
    #: Both default to 0, so every existing constructor call stays valid.
    points_count: int = 0
    indexed_vectors_count: int = 0


def _slug(s: str, n: int = 40) -> str:
    return re.sub(r"[^a-zA-Z0-9]+", "_", s or "").strip("_").lower()[:n]


def collection_name(
    base: str, model: str | None, dim: int, *, chunk: str | None = None, name: str | None = None,
    embed: str | None = None,
) -> str:
    """Derive a collection name scoped to the corpus's build spec.

    Models of different dimensions are physically incompatible in one collection,
    so the name is scoped to ``(model, dim)`` and a short hash disambiguates
    models that slugify to the same string.

    ``chunk`` is a *canonical chunk descriptor* (e.g. ``"fixed_token/512/64"``).
    When given, the collection is **content-addressed over the full build spec**:
    the name gains a chunk slug and the hash covers ``model|dim|chunk`` — so the
    SAME spec always maps to the SAME collection (idempotent) and DIFFERENT
    chunkers on the same model get DIFFERENT collections instead of silently
    overwriting each other. ``chunk=None`` keeps the legacy ``(model, dim)``-only
    name byte-for-byte unchanged (back-compat for callers that don't opt in).

    ``name`` switches from *corpus* semantics to *named-library* semantics. Content
    addressing is right for a corpus (re-ingesting the same build spec is
    idempotent) but WRONG for a user-named library: two libraries built with the
    same embedding model + chunker are different data and MUST NOT share a physical
    store, or content uploaded to one shows up in the other and a delete hits both.
    When ``name`` is given the name gains a ``lib`` marker + a slug of the name, and
    the hash covers ``name|model|dim|chunk`` — so distinct names always yield
    distinct collections, including names that slugify identically ("open access"
    vs "open-access") or slugify to nothing at all. The result stays deterministic,
    lowercase ``[a-z0-9_]``, never leading-``_``, and short enough for both Qdrant
    and Elasticsearch (≲110 chars vs ES's 255-byte index-name limit).

    ``embed`` is the embedding role identity (#1061,
    :func:`ragstack.embed_input.role_identity`): role prefixes, query extra
    body, output dimension. It changes the vectors, so it joins the hash —
    only when given, so every name derived without it is byte-identical to
    before. It adds no slug (the name's length is unchanged).
    """
    tail = f"|{embed}" if embed else ""
    if name:
        # ``.strip("_")`` because _slug truncates *after* stripping, so a cut mid-slug
        # can leave a trailing "_" and a doubled separator. Stripping here (not inside
        # _slug) keeps every already-built content-addressed name byte-identical.
        parts = [
            base,
            "lib",
            _slug(name, 32).strip("_"),
            _slug(model or "default", 24).strip("_"),
            str(dim),
        ]
        if chunk is not None:
            parts.append(_slug(chunk, 20).strip("_"))
        digest = hashlib.sha1(
            f"{name}|{model or ''}|{dim}|{chunk or ''}{tail}".encode()).hexdigest()[:8]
        parts.append(digest)
        return "_".join(p for p in parts if p)
    slug = _slug(model or "default")
    if chunk is None:
        digest = hashlib.sha1(f"{model or ''}{tail}".encode()).hexdigest()[:8]
        return f"{base}_{slug}_{dim}_{digest}"
    digest = hashlib.sha1(f"{model or ''}|{dim}|{chunk}{tail}".encode()).hexdigest()[:8]
    return f"{base}_{slug}_{dim}_{_slug(chunk, 24)}_{digest}"


def _existing_vector_size(info: Any) -> int | None:
    """Best-effort extraction of an existing collection's vector size."""
    # Defensive: the dimension check is best-effort, so an unexpected or partial
    # config shape must yield None (skip the check), never raise — an
    # AttributeError here would turn an optional reconciliation into a hard
    # startup failure.
    vectors = getattr(getattr(getattr(info, "config", None), "params", None), "vectors", None)
    if vectors is None:
        return None
    size = getattr(vectors, "size", None)
    if size is not None:
        return int(size)
    # Named-vectors config is a {name: VectorParams} mapping.
    if isinstance(vectors, dict) and len(vectors) == 1:
        only = next(iter(vectors.values()))
        only_size = getattr(only, "size", None)
        return int(only_size) if only_size is not None else None
    return None


def _datatype_str(datatype: Any) -> str:
    """Qdrant's ``datatype`` as a plain lower-case string; absent = float32."""
    if datatype is None:
        # Qdrant omits the field for a collection created without one, and its
        # storage default is float32 (#1059).
        return "float32"
    return str(getattr(datatype, "value", datatype)).lower()


def _existing_vector_datatype(info: Any) -> str | None:
    """Best-effort extraction of an existing collection's vector storage type.

    Same defensive shape as :func:`_existing_vector_size`: an unexpected config
    yields ``None`` (unknown — skip the comparison), never an exception. A
    vectors config WITHOUT a ``datatype`` reads as ``"float32"``, Qdrant's
    default, because that is what Qdrant stored. A named-vectors mapping is read
    only when it has exactly one entry, as the size check does."""
    vectors = getattr(getattr(getattr(info, "config", None), "params", None), "vectors", None)
    if vectors is None:
        return None
    if isinstance(vectors, dict):
        if len(vectors) != 1:
            return None
        vectors = next(iter(vectors.values()))
    if getattr(vectors, "size", None) is None:
        return None
    return _datatype_str(getattr(vectors, "datatype", None))


#: Vector storage types this store may create with (#1059). Mirrors
#: ``ragstack.config.QDRANT_VECTOR_DATATYPES``; uint8 is out of scope.
_CREATE_DATATYPES = ("float32", "float16")

#: Upper bound on ``search_hnsw_ef``. Mirrors
#: ``ragstack.config.QDRANT_SEARCH_HNSW_EF_MAX``: Qdrant has no hard cap, the
#: bound is ours, so a typo cannot make every query crawl.
_SEARCH_HNSW_EF_MAX = 4096

#: Bounds of ``search_quantization_oversampling``. Mirror
#: ``ragstack.config.QDRANT_SEARCH_QUANTIZATION_OVERSAMPLING_MIN/_MAX`` (#1078).
#: Below 1 Qdrant fetches fewer candidates than asked for; the upper bound is
#: ours, so a typo cannot make every rescoring query read thousands of vectors.
_SEARCH_OVERSAMPLING_MIN = 1.0
_SEARCH_OVERSAMPLING_MAX = 256.0


class QdrantVectorStore:
    """VectorStore protocol implementation backed by Qdrant.

    Point IDs are UUID5-hashes of the chunk ID, so re-ingesting the same
    chunk overwrites in place. The original chunk ID is preserved in the
    payload as ``chunk_id`` and re-emitted in search results.
    """

    def __init__(
        self,
        url: str = "http://localhost:6333",
        collection: str = "ragstack",
        vector_size: int = 768,
        distance: Distance = Distance.COSINE,
        api_key: str | None = None,
        timeout: int | None = None,
        upsert_batch_size: int = 256,
        upsert_concurrency: int = 1,
        postmortem_probe: bool = False,
        upsert_max_bytes: int = UPSERT_MAX_BYTES_DEFAULT,
        vector_datatype: str = "float32",
        vector_datatype_explicit: bool = True,
        search_hnsw_ef: int | None = None,
        search_quantization_rescore: bool | None = None,
        search_quantization_oversampling: float | None = None,
    ) -> None:
        # `timeout` (seconds) bounds each request; raise it for heavy ops (large
        # filtered deletes) so they fail fast/explicitly instead of hanging.
        # None leaves qdrant-client on httpx's 5 s default — the API passes
        # settings.qdrant_timeout so a slow search is not mistaken for an outage.
        self._client = AsyncQdrantClient(url=url, api_key=api_key or None, timeout=timeout)
        self._url = url
        self._timeout = timeout
        self._collection = collection
        self._vector_size = vector_size
        self._distance = distance
        # Upserts are chunked so a single request never carries the whole shard:
        # one all-at-once upsert of a large shard (e.g. 6000×4096-d ≈ 98 MB) makes
        # the Qdrant client raise ResponseHandlingException (see the #144 A/B
        # benchmark). ``upsert_concurrency`` > 1 pipelines the batches (bounded) to
        # recover throughput on a healthy collection; the default 1 is serial (safe
        # under a capped/optimizing collection).
        self._upsert_batch_size = max(1, upsert_batch_size)
        self._upsert_concurrency = max(1, upsert_concurrency)
        # ... and by estimated request bytes (#177): a few metadata-heavy points
        # must not push a 256-point request over Qdrant's request size limit.
        self._upsert_max_bytes = max(1, upsert_max_bytes)
        # #427 W9, opt-in and default off — see _postmortem_probe. The rate-limit
        # state lives on the instance because an instance is bound to exactly one
        # collection (``self._collection`` is fixed at construction), so
        # per-instance IS per-collection, with no module-global to leak between
        # requests, processes or tests.
        self._postmortem_enabled = postmortem_probe
        self._probe_last: float | None = None
        # #1059: the storage type a collection this instance CREATES gets. It
        # never changes an existing collection (see ensure_collection).
        datatype = vector_datatype.strip().lower()
        if datatype not in _CREATE_DATATYPES:
            raise ValueError(
                f"vector_datatype={vector_datatype!r} is not one of {'|'.join(_CREATE_DATATYPES)}"
            )
        self._vector_datatype = datatype
        # Whether `vector_datatype` was CHOSEN for this collection (recorded on
        # its registry row, or passed deliberately) or is merely the process
        # FALLBACK (a row that records no type, the settings-derived default
        # collection). Only an explicit type that differs from the stored one is
        # worth a WARNING; a fallback that differs is expected for every
        # collection created before the default changed (float32 → float16) and
        # gets one INFO line. The constructor default (explicit) keeps direct
        # callers' behaviour unchanged.
        self._vector_datatype_explicit = vector_datatype_explicit
        # What the collection actually stores, as last read by ensure_collection
        # (None until then, or when the config shape was unreadable), and the
        # one-warning-per-instance latch for a mismatch.
        self._stored_vector_datatype: str | None = None
        self._datatype_mismatch_warned = False
        # QDRANT_SEARCH_HNSW_EF: the HNSW search depth every vector query asks
        # for. None = send no search params, so Qdrant's own default applies
        # and the request is exactly what it was before the setting existed.
        # Query-time only: no reindex, nothing stored changes.
        if search_hnsw_ef is not None and (
            isinstance(search_hnsw_ef, bool)
            or not isinstance(search_hnsw_ef, int)
            or not 1 <= search_hnsw_ef <= _SEARCH_HNSW_EF_MAX
        ):
            raise ValueError(
                f"search_hnsw_ef={search_hnsw_ef!r} is not an integer in 1..{_SEARCH_HNSW_EF_MAX}"
            )
        self._search_hnsw_ef = search_hnsw_ef
        # #1078 QDRANT_SEARCH_QUANTIZATION_RESCORE / _OVERSAMPLING: how a
        # collection with quantized vectors (binary / int8) is searched —
        # rescore the candidates against the original vectors, and fetch
        # `oversampling` x limit candidates first. None = not sent. Qdrant
        # ignores both on a collection without quantized vectors.
        if search_quantization_rescore is not None and not isinstance(
            search_quantization_rescore, bool
        ):
            raise ValueError(
                f"search_quantization_rescore={search_quantization_rescore!r} is not a boolean"
            )
        self._search_quantization_rescore = search_quantization_rescore
        oversampling = search_quantization_oversampling
        if oversampling is not None:
            if (
                isinstance(oversampling, bool)
                or not isinstance(oversampling, (int, float))
                # NaN fails both comparisons; +-inf fails the range.
                or not _SEARCH_OVERSAMPLING_MIN <= oversampling <= _SEARCH_OVERSAMPLING_MAX
            ):
                raise ValueError(
                    f"search_quantization_oversampling={oversampling!r} is not a number in "
                    f"{_SEARCH_OVERSAMPLING_MIN:g}..{_SEARCH_OVERSAMPLING_MAX:g}"
                )
            oversampling = float(oversampling)
        self._search_quantization_oversampling = oversampling

    @property
    def vector_datatype(self) -> str:
        """The configured storage type for a collection this store creates."""
        return self._vector_datatype

    @property
    def vector_datatype_explicit(self) -> bool:
        """True when :attr:`vector_datatype` was chosen for this collection
        (recorded / passed deliberately), False when it is the process
        fallback. Decides WARNING vs INFO on a stored-type difference."""
        return self._vector_datatype_explicit

    @property
    def search_hnsw_ef(self) -> int | None:
        """The HNSW search depth sent with every vector query, or ``None`` when
        none is sent (Qdrant's default applies)."""
        return self._search_hnsw_ef

    @property
    def search_quantization_rescore(self) -> bool | None:
        """Whether vector queries ask Qdrant to rescore quantized candidates
        against the original vectors, or ``None`` when not sent."""
        return self._search_quantization_rescore

    @property
    def search_quantization_oversampling(self) -> float | None:
        """The quantization oversampling factor sent with every vector query,
        or ``None`` when not sent."""
        return self._search_quantization_oversampling

    def _search_kwargs(self) -> dict[str, Any]:
        """Extra ``query_points`` arguments for a vector query: empty when
        ``search_hnsw_ef`` and both quantization options are unset, so the call
        is unchanged. Only the options that are set are put on the params."""
        rescore = self._search_quantization_rescore
        oversampling = self._search_quantization_oversampling
        if self._search_hnsw_ef is None and rescore is None and oversampling is None:
            return {}
        params: dict[str, Any] = {}
        if self._search_hnsw_ef is not None:
            params["hnsw_ef"] = self._search_hnsw_ef
        if rescore is not None or oversampling is not None:
            quant: dict[str, Any] = {}
            if rescore is not None:
                quant["rescore"] = rescore
            if oversampling is not None:
                quant["oversampling"] = oversampling
            params["quantization"] = QuantizationSearchParams(**quant)
        return {"search_params": SearchParams(**params)}

    @property
    def stored_vector_datatype(self) -> str | None:
        """The collection's ACTUAL vector storage type (``"float32"`` /
        ``"float16"`` / ``"uint8"``) as last observed by :meth:`ensure_collection`,
        or ``None`` before that call or when Qdrant's reply had no readable
        vectors config. Reported, not enforced — a seam for health (#1059)."""
        return self._stored_vector_datatype

    async def ensure_collection(self) -> None:
        """Create the collection if absent; if present, verify its vector size
        matches the configured embedding dimension. Safe to call repeatedly.

        Raises ``VectorDimMismatch`` when an existing collection's size differs —
        writing mismatched vectors would silently corrupt the index, so this is
        a fatal startup error rather than a warning.

        A new collection is created with the configured ``vector_datatype``
        (#1059). An existing collection's storage type is read and recorded
        (:attr:`stored_vector_datatype`); a type that differs from the
        configured one is logged once per instance and is NOT an error.
        """
        collections = await self._client.get_collections()
        if any(c.name == self._collection for c in collections.collections):
            info = await self._client.get_collection(self._collection)
            existing = _existing_vector_size(info)
            if existing is not None and existing != self._vector_size:
                raise VectorDimMismatch(
                    f"collection {self._collection!r} has vector size {existing}, "
                    f"but the configured embedding dimension is {self._vector_size}. "
                    f"Use a different collection or embedding model."
                )
            self._check_stored_datatype(_existing_vector_datatype(info))
        else:
            # Only a non-default type adds `datatype`: with float32 the request is
            # exactly what it was before #1059 (Qdrant's own default applies).
            params: dict[str, Any] = {"size": self._vector_size, "distance": self._distance}
            if self._vector_datatype == "float16":
                params["datatype"] = Datatype.FLOAT16
            await self._client.create_collection(
                collection_name=self._collection,
                vectors_config=VectorParams(**params),
            )
            self._stored_vector_datatype = self._vector_datatype
        # Index the fields our filters actually use, so filtered operations hit
        # an index rather than a full scan. Runs for pre-existing collections too
        # (back-fills a missing index; Qdrant builds it in the background).
        await self._ensure_payload_indexes()

    def _check_stored_datatype(self, stored: str | None) -> None:
        """Record an existing collection's storage type; when it differs from
        the configured one, WARN once per instance if the configured type is
        explicit (recorded / chosen), else log one INFO line (the type is only
        the process fallback, e.g. a pre-#1059 float32 collection under the
        float16 default). Never raises:
        operators pre-create collections with a type on purpose, and Qdrant
        converts nothing in place, so refusing would only stop service."""
        self._stored_vector_datatype = stored
        if stored is None or stored == self._vector_datatype:
            return
        if self._datatype_mismatch_warned:
            return
        self._datatype_mismatch_warned = True
        if not self._vector_datatype_explicit:
            # A collection from before its type was recorded: nothing to fix,
            # nothing is converted — say so once, quietly.
            log.info(
                "qdrant collection %r stores %s vectors; no type recorded for "
                "it (%s would apply only if it had to be created). Using the "
                "collection as it is.",
                self._collection, stored, self._vector_datatype,
            )
            return
        log.warning(
            "qdrant collection %r stores %s vectors but this store is configured "
            "for %s (the registry entry's vector_datatype, else "
            "QDRANT_VECTOR_DATATYPE); using the collection as it is. The type "
            "applies only when a collection is created — Qdrant cannot convert an "
            "existing collection in place (re-create it and reload to change its "
            "type).",
            self._collection, stored, self._vector_datatype,
        )

    async def _ensure_payload_indexes(self) -> None:
        """Keyword payload indexes on ``tenant_id`` AND ``doc_id``. Idempotent and
        best-effort: a pre-existing index (or transient failure) is non-fatal —
        operations just fall back to the scan path until it is built.

        ``doc_id`` is not optional at ingest scale: ``delete()`` (the per-document
        delete-prior every re-ingest and bulk load performs) filters on it, and
        without the index each delete is a full collection scan. Measured on the
        OA pilot: a 64-shard load ground to ~1 delete/s once the store passed
        ~150k points — the "hung" container load was this — and jumped to
        ~125/s the moment the index was created live."""
        for field in (_TENANT_FIELD, "doc_id"):
            try:
                await self._client.create_payload_index(
                    collection_name=self._collection,
                    field_name=field,
                    field_schema=PayloadSchemaType.KEYWORD,
                )
            except Exception as e:  # noqa: BLE001 — already-exists / transient; non-fatal
                log.debug("%s index on %r not (re)created: %s", field, self._collection, e)

    async def upsert(self, chunks: list[Chunk]) -> None:
        if not chunks:
            return
        points: list[PointStruct] = []
        for c in chunks:
            if c.embedding is None:
                raise ValueError(f"chunk {c.id!r} has no embedding")
            tenant = tenant_of(c)
            payload: dict[str, Any] = {
                "chunk_id": c.id,
                "doc_id": c.doc_id,
                "content": c.content,
                "start_char": c.start_char,
                "end_char": c.end_char,
                **{k: v for k, v in c.metadata.items() if k not in _PAYLOAD_RESERVED},
            }
            points.append(
                PointStruct(
                    # Scope the point id by tenant so two tenants ingesting the same
                    # source (same chunk_id) don't overwrite each other's points.
                    id=_point_id(c.id, tenant),
                    vector=c.embedding,
                    payload=payload,
                )
            )
        await self._upsert_points(points)

    async def _upsert_points(self, points: list[PointStruct]) -> None:
        """Upsert in bounded batches so one request never carries an oversized
        payload; pipeline the batches when ``upsert_concurrency`` > 1. Idempotent
        (deterministic point ids), so batch order and partial retries are safe.

        A batch closes at ``upsert_batch_size`` points OR when the next point
        would push its estimated body past ``upsert_max_bytes`` (#177). A point
        whose estimate alone exceeds the cap goes in a request of its own: it
        may still be accepted (the cap sits under the server limit). If the
        server rejects it with a 4xx, ``OversizedPointError`` names it, and
        the batches already sent before it are written rather than lost with
        it. ``upsert`` still raises: on the serial path the batches after it
        are NOT sent, and on the concurrent path ``gather`` raises once the
        in-flight batches settle — the caller sees a failed upsert either way,
        just a correctly attributed one."""
        batches = self._batches(points)
        if len(batches) <= 1 or self._upsert_concurrency == 1:
            for batch in batches:
                await self._upsert_batch(batch)
            return
        sem = asyncio.Semaphore(self._upsert_concurrency)

        async def _one(batch: list[PointStruct]) -> None:
            async with sem:
                await self._upsert_batch(batch)

        await asyncio.gather(*(_one(b) for b in batches))

    def _batches(self, points: list[PointStruct]) -> list[list[PointStruct]]:
        bs, cap = self._upsert_batch_size, self._upsert_max_bytes
        batches: list[list[PointStruct]] = []
        batch: list[PointStruct] = []
        nbytes = 0
        for p in points:
            approx = _point_bytes_estimate(p)
            if batch and (len(batch) >= bs or nbytes + approx > cap):
                batches.append(batch)
                batch, nbytes = [], 0
            batch.append(p)
            nbytes += approx
        if batch:
            batches.append(batch)
        return batches

    async def _upsert_batch(self, batch: list[PointStruct]) -> None:
        try:
            await self._client.upsert(collection_name=self._collection, points=batch)
        except Exception as e:
            if len(batch) != 1:
                raise
            point = batch[0]
            approx = _point_bytes_estimate(point)
            if approx <= self._upsert_max_bytes:
                raise
            # Only a store-side 4xx is "rejected": a timeout or a 5xx on a big
            # point is not evidence the point is the problem, and rewrapping it
            # would hide a transient fault behind a non-transient error type.
            status = getattr(e, "status_code", None)
            if not (isinstance(e, UnexpectedResponse) and isinstance(status, int)
                    and 400 <= status < 500):
                raise
            # The poison row: name it, its size and its heaviest field, so the
            # failure is attributable without a scroll-diff of the collection.
            payload = point.payload or {}
            field, field_len = _largest_payload_field(payload)
            raise OversizedPointError(
                f"qdrant rejected an oversized point sent alone: "
                f"chunk_id={payload.get('chunk_id')!r} doc_id={payload.get('doc_id')!r} "
                f"estimated_bytes={approx} (cap {self._upsert_max_bytes}); "
                f"largest payload field {field!r} is {field_len} bytes serialized: "
                f"{type(e).__name__}: {str(e)[:500]}"
            ) from e

    async def search(
        self,
        query_vector: list[float],
        top_k: int = 5,
        filters: dict[str, Any] | None = None,
        *,
        unscoped: bool = False,
    ) -> list[ScoredChunk]:
        """Nearest neighbours of ``query_vector`` under ``filters``.

        A read carries its tenant scope: ``filters`` must hold a non-empty
        ``tenant_id`` (the readable tenants ``scope_filters`` produces), the
        same rule the Elasticsearch leg applies in ``_build_query``, or the call
        raises ``ValueError`` before any request is sent. A caller that means to
        read across every tenant (a script, a test) says so with
        ``unscoped=True``; the API never does. The rule lives here and not in
        ``_build_filter``, which also serves the unscoped delete paths."""
        if not unscoped and not (filters or {}).get("tenant_id"):
            raise ValueError(
                "QdrantVectorStore.search requires a non-empty tenant_id filter "
                "(or unscoped=True); an unscoped search would return chunks across "
                "all tenants"
            )
        q_filter = _build_filter(filters)
        # qdrant-client >= 1.10 deprecated `search()` in favour of `query_points()`.
        #
        # Timed, and the elapsed time is NOT inferable from the timeout setting:
        # a ReadTimeout burns the whole bound while a ConnectError fails in
        # milliseconds against the same one. #427's incident could not answer
        # "how much of the 30s did this consume?" — this is that answer.
        started = perf_counter()
        try:
            response = await self._client.query_points(
                collection_name=self._collection,
                query=query_vector,
                limit=top_k,
                query_filter=q_filter,
                with_payload=True,
                **self._search_kwargs(),
            )
        except ApiException as e:
            # ResponseHandlingException wraps the transport error (ReadTimeout,
            # ConnectError); UnexpectedResponse is a Qdrant-side non-2xx. Both are
            # "the store didn't answer", not a bug in this request — surface them
            # as StoreUnavailable so the API answers 503 with the reason instead
            # of a bare 500 and a 40-frame httpx traceback.
            kind = _failure_kind(e)
            # Captured BEFORE the probe, deliberately: `elapsed_s` is the STORE's
            # own latency — the measurement #427 could not make — and letting the
            # probe's up-to-2 s ride into it would corrupt the number this field
            # exists to report.
            elapsed_s = perf_counter() - started
            if kind == KIND_TIMEOUT:
                await self._postmortem_probe()
            raise StoreUnavailable(
                "qdrant",
                self._describe_failure(e),
                kind=kind,
                elapsed_s=elapsed_s,
            ) from e
        return [
            ScoredChunk(
                chunk=_chunk_from_payload(r.payload, r.id),
                score=r.score,
                retrieval_method="vector",
            )
            for r in response.points
        ]

    def _describe_failure(self, e: Exception) -> str:
        """One readable line: what failed, where, and the knob that bounds it."""
        cause = getattr(e, "source", None) or getattr(e, "__cause__", None)
        inner = cause if cause is not None else e
        reason = f"{type(inner).__name__}: {inner}".rstrip(": ")
        bound = (
            f"{self._timeout}s (QDRANT_TIMEOUT)"
            if self._timeout is not None
            else "client default 5s (QDRANT_TIMEOUT unset)"
        )
        return (
            f"qdrant search on {self._collection!r} at {self._url} failed — {reason}; "
            f"per-request timeout is {bound}"
        )

    async def _postmortem_probe(self) -> None:
        """After a search TIMED OUT, read this collection's optimizer state once
        and log the raw counters (#427 W9). Opt-in, default off, never raises.

        .. rubric:: What this buys that the shipped fields do not

        W2a already puts ``elapsed_s`` and ``reason`` on every store failure, so
        the log answers *how long* the store took and *which failure class* it
        was. Neither can see **optimizer or indexing churn**: a collection
        mid-optimize is a genuinely different candidate cause from the cold page
        cache everyone assumes, and today the two are indistinguishable after the
        fact. ``status`` (``yellow``/``grey``/``red``), ``optimizer_ok`` and the
        segment count are the only evidence in this repo's reach that separates
        them. That distinction is the entire justification for this method.

        .. rubric:: What it does NOT buy

        It does **not** distinguish a cold page cache — the incident's other
        leading hypothesis. Host-level cache state is Qdrant-side telemetry and
        is not observable from this process at all. Do not read a green, idle
        probe as "so it must have been the cache"; read it as "not optimizer
        churn", which is a smaller claim and the only one it supports.

        .. rubric:: Why it is opt-in, bounded and rate-limited

        It sends a request to a store that has just failed to answer one. So:
        off unless ``QDRANT_POSTMORTEM_PROBE`` is set; bounded at
        ``_PROBE_TIMEOUT_S`` by ``asyncio.wait_for`` rather than by the client's
        own 30–60 s ``QDRANT_TIMEOUT``; and at most one per collection per
        ``_PROBE_MIN_INTERVAL_S``, so a store having a bad minute cannot earn a
        probe per failed request. Only ``kind="timeout"`` reaches here — a store
        that was never reached (``unreachable``) will not answer a probe either,
        and trying costs the caller 2 s for nothing.

        .. rubric:: Raw counters only

        ``points_count`` and ``indexed_vectors_count`` are logged as read. No
        backlog is derived from their difference: :class:`CollectionHealth`
        records, from live measurement, that the difference is meaningless in
        both regimes (0 by design below the indexing threshold; routinely
        NEGATIVE on a mature collection). A human reads the two numbers.

        .. rubric:: It must never make the failure worse

        Every ``Exception`` the probe raises — including its own timeout — is
        swallowed to one log line, and the original ``StoreUnavailable`` then
        propagates unchanged. The one deliberate exception is
        ``asyncio.CancelledError``: it is a ``BaseException``, it means the
        caller went away mid-probe, and swallowing a cancellation to keep
        answering a request nobody is waiting for is the wrong trade (W1's
        middleware already records that case as ``client_disconnected``).

        The line is emitted at WARNING, matching the store-failure line it
        explains: an operator who has set ``LOG_LEVEL=WARNING`` (or flipped it at
        runtime via ``PUT /v1/admin/log-level``) keeps both lines or neither.
        Keeping the failure and losing its explanation would defeat the point.
        No ``rid`` is passed: ``RequestContextFilter`` stamps it on every record
        from the contextvar, so this line already carries the id of the request
        whose failure it explains — that correlation is what makes it usable.
        """
        if not self._postmortem_enabled:
            return
        now = _monotonic()
        last = self._probe_last
        if last is not None and (now - last) < _PROBE_MIN_INTERVAL_S:
            return
        # Check and set with NO await in between: on a single-threaded event loop
        # that makes the gate atomic, so N concurrent timeouts on this collection
        # yield exactly one probe rather than N in flight together.
        self._probe_last = now
        started = perf_counter()
        try:
            health = await asyncio.wait_for(self.collection_health(), _PROBE_TIMEOUT_S)
        except Exception as e:  # noqa: BLE001 — see "never make the failure worse"
            # Same shape as _describe_failure's sentence, and it names the bound:
            # the commonest case here is our own TimeoutError, whose str() is
            # empty, which would otherwise log a reason of nothing at all.
            reason = f"{type(e).__name__}: {e}".rstrip(": ")
            log.warning(
                "qdrant post-mortem probe failed on %r — %s; probe bound is %ss",
                self._collection, reason, _PROBE_TIMEOUT_S,
                extra={
                    "store": "qdrant",
                    # The PHYSICAL Qdrant collection, which is not necessarily the
                    # failure line's `coll` (that one is the registry id).
                    "probe_collection": self._collection,
                    "probe_ms": round((perf_counter() - started) * 1000),
                },
            )
            return
        log.warning(
            "qdrant post-mortem probe on %r", self._collection,
            extra={
                "store": "qdrant",
                "probe_collection": self._collection,
                "status": health.status,
                "optimizer_ok": health.optimizer_ok,
                "segments": health.segments_count,
                "points": health.points_count,
                "indexed_vectors": health.indexed_vectors_count,
                "probe_ms": round((perf_counter() - started) * 1000),
            },
        )

    async def count_tenants(self, tenants: list[str]) -> int:
        """Count points visible to ``tenants`` (own + public) via a FILTERED
        count.

        Uses ``client.count(count_filter=..., exact=True)`` — never
        ``get_collection().points_count``, which is the *whole shared
        collection* total and would leak every tenant's chunk count to a
        non-admin. Fails closed on an empty ``tenants`` list — ``_build_filter``
        now fails closed too (an empty list matches nothing, #196), so this guard
        is belt-and-braces: it just skips a round trip that can only return 0.

        Exact where affordable, estimate where not. The tenant field is indexed
        (see ``_ensure_payload_indexes``) so *filtering* is fast — but an EXACT count
        still enumerates every matching point, which on a huge, largely
        single-tenant collection (e.g. 24.8M points all ``public``) is O(matches)
        and blows past ``_COUNT_TIMEOUT_S``. On that timeout we fall back to
        Qdrant's segment-based ESTIMATE (``exact=False``), which is ~instant, so
        the /collections + /stats reads always return a number (approximate for
        the giants, exact for everything small enough) instead of hanging or
        degrading to null.

        Only a TIMEOUT of the exact count (:func:`_count_timed_out`: the
        client's timeout, or Qdrant reporting its own) takes the estimate; every other
        failure (unreachable, a store-side error, an auth refusal, a bug)
        propagates unchanged, and the listing probe (``probe_tenant_count``)
        shows it as ``null``. The estimate call is bounded by the same
        ``_COUNT_TIMEOUT_S``.
        """
        if not tenants:
            return 0
        count_filter = _build_filter({"tenant_id": list(tenants)})
        try:
            resp = await self._client.count(
                collection_name=self._collection,
                count_filter=count_filter,
                exact=True,
                timeout=_COUNT_TIMEOUT_S,
            )
        except Exception as e:
            if not _count_timed_out(e):
                raise
            log.debug(
                "exact tenant count on %r timed out; using the estimate: %s",
                self._collection, e,
            )
            resp = await self._client.count(
                collection_name=self._collection,
                count_filter=count_filter,
                exact=False,
                timeout=_COUNT_TIMEOUT_S,
            )
        return int(resp.count)

    async def count(self) -> int:
        """Every point in the collection — the live figure the per-collection
        chunk cap compares against, ONCE per ingest job (#291). Unfiltered on
        purpose (the cap bounds the collection, not a tenant's stripe), so it is
        for the ingest path only — a reader gets ``count_tenants``. Same exact-
        with-estimate-fallback pattern as ``count_tenants``: an exact count of
        a capped (<= 50k) collection is instant, and a curated giant under an
        explicit override falls back to Qdrant's segment estimate rather than
        hanging the job.

        As in ``count_tenants``, only a timeout of the exact count takes the
        (bounded) estimate, and that is logged at WARNING because the chunk cap
        is then checked against an estimate; any other failure propagates and
        fails the cap check."""
        try:
            resp = await self._client.count(
                collection_name=self._collection, exact=True, timeout=_COUNT_TIMEOUT_S,
            )
        except Exception as e:
            if not _count_timed_out(e):
                raise
            log.warning(
                "exact count on %r timed out after %ss; the chunk cap is checked "
                "against Qdrant's estimate: %s",
                self._collection, _COUNT_TIMEOUT_S, e,
            )
            resp = await self._client.count(
                collection_name=self._collection, exact=False, timeout=_COUNT_TIMEOUT_S,
            )
        return int(resp.count)

    async def get_chunks(
        self, chunk_ids: list[str], filters: dict[str, Any] | None = None
    ) -> list[Chunk]:
        """Fetch chunks by id, tenant-scoped via ``filters`` (the ``tenant_id``
        read scope produced by ``scope_filters``, same as ``search``). Preserves
        request order; missing/invisible ids are omitted.

        Point ids are deterministic (``_point_id(chunk_id, tenant)``), so this
        resolves by point id — an O(1) ``retrieve`` per ``(id, tenant)`` — rather
        than filtering the (unindexed) ``chunk_id`` payload, which would scan the
        collection. Only ids under a readable tenant are ever computed, so the
        lookup is tenant-scoped by construction; with no readable scope it fails
        closed (empty), mirroring ``count_tenants``.

        The ``retrieve`` only narrows by (id, tenant) — it cannot express the
        *rest* of ``filters`` (e.g. ``collection``, #197) server-side, so every
        returned record is re-checked against the full ``filters`` dict via the
        shared ``payload_matches`` predicate (stores/filters.py) before being
        kept. This also re-asserts ``tenant_id`` against the actual payload
        rather than trusting the point-id derivation alone, matching what
        ``InMemoryVectorStore.get_chunks`` has always done. That re-check
        assumes every writer stamps ``tenant_id`` on the chunk it ingests —
        true today (``ingestion/pipeline.py``, ``ingestion/load_embeddings.py``,
        ``scripts/ingest_chunks.py`` all set ``chunk.metadata["tenant_id"]``
        before the chunk reaches a store) — an unstamped chunk would simply
        never match and would be omitted, not raise.

        ``filters`` is validated FIRST, before the ids/tenants early return —
        an unsupported key must refuse the call outright, not just get silently
        skipped when the (id, tenant) narrowing happens to come back empty."""
        validate_filters(filters)
        validate_filter_values(filters)
        ids = list(dict.fromkeys(chunk_ids))  # de-dup, keep order
        tenants = (filters or {}).get("tenant_id")
        if not ids or not isinstance(tenants, (list, tuple, set)) or not tenants:
            return []
        records = await self._client.retrieve(
            collection_name=self._collection,
            ids=[_point_id(cid, str(t)) for cid in ids for t in tenants],
            with_payload=True,
            with_vectors=False,
        )
        found: dict[str, Chunk] = {}
        for r in records:
            ch = _chunk_from_payload(r.payload, r.id)
            if payload_matches(ch.metadata, filters):
                found.setdefault(ch.id, ch)
        return [found[c] for c in ids if c in found]

    async def healthcheck(self) -> None:
        """Read-only liveness probe: a connectivity check that never mutates state.

        Uses ``get_collections`` (a plain list) rather than ``ensure_collection``,
        which would *create* the collection as a side effect — a health probe must
        not provision infrastructure. Raises on an unreachable server."""
        await self._client.get_collections()

    async def collection_health(self) -> CollectionHealth:
        """Read this collection's optimizer state for backpressure (#141).

        Wraps ``get_collection`` and normalizes the two shapes qdrant-client
        returns for status/optimizer across versions (enum vs. bare string;
        ``optimizer_status == "ok"`` vs. an object with an ``error``). Read-only —
        never provisions or mutates."""
        info = await self._client.get_collection(self._collection)
        # status may be a CollectionStatus enum ("CollectionStatus.GREEN" → "green")
        # or already a bare string; normalize to a lowercase name either way.
        raw_status = getattr(info, "status", "green")
        status = str(getattr(raw_status, "value", raw_status)).lower()
        # optimizer_status is "ok" (string/enum) when healthy, or an object with a
        # truthy ``error`` when it has failed.
        opt = getattr(info, "optimizer_status", "ok")
        optimizer_ok = not bool(getattr(opt, "error", None))
        segments = int(getattr(info, "segments_count", 0) or 0)
        points = int(getattr(info, "points_count", 0) or 0)
        indexed = int(getattr(info, "indexed_vectors_count", 0) or 0)
        return CollectionHealth(status=status, optimizer_ok=optimizer_ok,
                                segments_count=segments, points_count=points,
                                indexed_vectors_count=indexed)

    async def drop_collection(self) -> bool:
        """Delete the entire physical collection — every vector, every tenant.

        The nuclear counterpart to :meth:`ensure_collection`, and the only method
        on this class that is NOT tenant-scoped: dropping a collection is a
        registry/ops operation (``DELETE /v1/collections/{id}?purge=true``), never
        something a query-path caller reaches.

        Idempotent: returns ``True`` when a collection was actually removed and
        ``False`` when there was nothing there, so a purge can report "already
        gone" honestly instead of inventing a deletion. Only *errors* raise.
        """
        if not await self._client.collection_exists(self._collection):
            return False
        await self._client.delete_collection(collection_name=self._collection)
        return True

    async def delete(self, doc_id: str, tenant_id: str | None = None) -> None:
        # Tenant-scoped: a caller can only delete its own documents, even if it
        # knows another tenant's doc_id. tenant_id=None deletes across tenants.
        selector: dict[str, Any] = {"doc_id": doc_id}
        if tenant_id is not None:
            selector["tenant_id"] = tenant_id
        points_filter = _build_filter(selector)
        # selector always contains doc_id, so _build_filter never returns None here.
        assert points_filter is not None
        await self._client.delete(
            collection_name=self._collection,
            points_selector=points_filter,
        )

    async def delete_except(
        self, doc_id: str, keep_chunk_ids: set[str], tenant_id: str | None = None
    ) -> None:
        """Prune a document's *orphan* points — those whose chunk is no longer
        produced (e.g. an edited doc shifted offsets → new chunk ids). Scrolls the
        doc's existing point ids and deletes only the stale remainder **by id**
        (cost O(stale), not O(collection)), so it avoids the filtered-delete-at-
        scale timeout. Caller must upsert the kept chunks first, so a failure here
        can never lose data."""
        keep = {_point_id(cid, tenant_id or DEFAULT_TENANT) for cid in keep_chunk_ids}
        selector: dict[str, Any] = {"doc_id": doc_id}
        if tenant_id is not None:
            selector["tenant_id"] = tenant_id
        scroll_filter = _build_filter(selector)
        stale: list[str] = []
        offset: Any = None
        while True:
            points, offset = await self._client.scroll(
                collection_name=self._collection,
                scroll_filter=scroll_filter,
                with_payload=False,
                with_vectors=False,
                limit=1024,
                offset=offset,
            )
            stale.extend(str(p.id) for p in points if str(p.id) not in keep)
            if offset is None:
                break
        if stale:
            await self._client.delete(
                collection_name=self._collection,
                points_selector=PointIdsList(points=stale),  # type: ignore[arg-type]
            )


def _point_id(chunk_id: str, tenant_id: str = DEFAULT_TENANT) -> str:
    """Deterministic UUID point id, scoped by tenant so the same chunk under two
    tenants maps to two distinct points."""
    return str(uuid.uuid5(uuid.NAMESPACE_URL, f"{tenant_id}:{chunk_id}"))


def _chunk_from_payload(payload: Any, fallback_id: Any) -> Chunk:
    """Reconstruct a Chunk from a Qdrant point payload (reserved keys back into
    their fields, the remainder as metadata)."""
    p = dict(payload or {})
    return Chunk(
        id=str(p.pop("chunk_id", fallback_id)),
        doc_id=str(p.pop("doc_id", "")),
        content=str(p.pop("content", "")),
        start_char=int(p.pop("start_char", 0) or 0),
        end_char=int(p.pop("end_char", 0) or 0),
        metadata=p,
    )


def _build_filter(filters: dict[str, Any] | None) -> Filter | None:
    """Build a Qdrant filter from a flat dict. A list value matches *any* of its
    entries (MatchAny) — used for tenant reads (own + public); a scalar is an
    exact match.

    An **empty** list matches nothing, it is not "no constraint" (#196):
    membership in the empty set is false, and treating it as unconstrained would
    silently drop a scope key — with every key empty the read would go out
    unfiltered, across all tenants. ``MatchAny(any=[])`` is unsatisfiable
    server-side, so the fail-closed reading needs no special condition type.
    Only ``None`` or a dict with *no keys at all* means unfiltered; a key that is
    present with an empty list is a real (unsatisfiable) constraint. Keep this in
    sync with ``_matches`` in stores/memory.py and ``_build_query`` in
    stores/elasticsearch.py. (``get_chunks`` uses ``payload_matches`` in
    stores/filters.py instead of this builder — same bare-key grammar, plus a
    refusal for the handful of keys that can never address a real chunk field;
    see that module's docstring for why.)

    Why match-nothing rather than raising as ``_build_query`` does for its tenant
    key: this builder also serves the deliberately unscoped delete paths
    (``delete``/``delete_except`` with ``tenant_id=None``), so it cannot require
    a tenant key — and every caller then gets fail-closed behaviour for free
    instead of needing its own guard."""
    if not filters:
        return None
    # Values are validated BEFORE any condition is built (#471). Handing an
    # object/float/None straight to MatchValue raised a bare pydantic
    # ValidationError that escaped as a 500; this raises the same typed
    # InvalidFilterValue the other three interpreters raise, so the answer
    # doesn't depend on which leg ran. Keep in sync with stores/filters.py.
    validate_filter_values(filters)
    conditions: list[Condition] = []
    excluded: list[Condition] = []
    for key, value in filters.items():
        if isinstance(value, Not):
            # Server-constructed negation (#597) — into ``must_not``, never
            # ``must``. ``validate_filter_values`` has already refused a ``Not``
            # on the tenant field (NEGATION_FORBIDDEN_KEYS), so this cannot
            # invert the isolation scope. A point WITHOUT the key satisfies a
            # Qdrant ``must_not`` and is kept: measured 24,196 of 24,263 on
            # dev's oa-dev for ``must_not is_boilerplate=true`` (67 stamped),
            # agreeing exactly with the Elasticsearch leg.
            excluded.append(FieldCondition(key=key, match=MatchValue(value=value.value)))
        elif isinstance(value, (list, tuple, set)):
            conditions.append(FieldCondition(key=key, match=MatchAny(any=list(value))))
        else:
            conditions.append(FieldCondition(key=key, match=MatchValue(value=value)))
    # Every key contributes a condition, so a non-empty ``filters`` can never
    # collapse to ``None`` (an unfiltered read) — a negation-only dict yields a
    # ``must_not``-only Filter, which is still a real constraint, not ``None``.
    # ``or None`` on both arms so an empty side is OMITTED from the wire rather
    # than sent as ``[]``, whose reading is the server's business, not ours.
    return Filter(must=conditions or None, must_not=excluded or None)
