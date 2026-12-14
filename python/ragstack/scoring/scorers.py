"""Scoring and reranking of retrieved chunks."""
from __future__ import annotations

import asyncio
import logging
import math
from collections.abc import Mapping
from types import MappingProxyType
from typing import TYPE_CHECKING, Any

import httpx

from ragstack.models import Chunk, ScoredChunk
from ragstack.sidecar_http import DEFAULT_TIMEOUT, SidecarClient

if TYPE_CHECKING:
    from sentence_transformers import CrossEncoder

log = logging.getLogger(__name__)


def rerank_passage(chunk: Chunk, include_symbol_glossary: bool) -> str:
    """The passage text a cross-encoder scores for ``chunk``.

    ``content``, a newline, then ``symbol_glossary`` when ``include_symbol_glossary`` is on
    and the chunk carries a non-empty glossary (#754, owner decision
    2026-10-22: RERANK_INCLUDE_SYMBOL_GLOSSARY, default on); otherwise exactly
    ``content``, byte-identical to the pre-glossary reranker input. Only the
    scored TEXT changes — the reranker returns the original chunk, so a
    response's ``content`` never carries the glossary.

    One helper for both cross-encoder scorers (local and sidecar), so the two
    cannot disagree on what a passage is."""
    if include_symbol_glossary and chunk.symbol_glossary:
        return f"{chunk.content}\n{chunk.symbol_glossary}"
    return chunk.content


class RRFScorer:
    """
    Reciprocal Rank Fusion (RRF) — combine multiple ranked lists into one.

    Given several lists of ScoredChunks (e.g. from vector search and BM25),
    fuse them into a single ranked list without requiring score normalisation.
    """

    def __init__(self, k: int = 60) -> None:
        self.k = k

    async def score(
        self, query: str, candidates: list[Chunk], top_k: int | None = None  # noqa: ARG002
    ) -> list[ScoredChunk]:
        # Trivial case: assign uniform score when no ranking information available.
        scored = [ScoredChunk(chunk=c, score=1.0 / (self.k + i + 1)) for i, c in enumerate(candidates)]
        return scored if top_k is None else scored[:top_k]

    def fuse(self, ranked_lists: list[list[ScoredChunk]]) -> list[ScoredChunk]:
        """Fuse multiple ranked lists using RRF.

        Identity is ``(collection, chunk id)``: a chunk that several lists rank
        is one candidate whose reciprocal ranks add up — unless the lists come
        from different collections (``ScoredChunk.collection``, stamped by the
        multi-collection fan-out of issue #253), in which case the same chunk
        id from two collections is two candidates, each keeping its own stamp.
        With no stamps (every ``collection`` ``None`` — the single-collection
        path, and the vector/BM25/graph legs inside one retriever) this is
        exactly the chunk-id keyed fusion it always was.
        """
        scores: dict[tuple[str | None, str], float] = {}
        chunks: dict[tuple[str | None, str], Chunk] = {}
        for ranked in ranked_lists:
            for rank, scored in enumerate(ranked):
                key = (scored.collection, scored.chunk.id)
                scores[key] = scores.get(key, 0.0) + 1.0 / (self.k + rank + 1)
                chunks[key] = scored.chunk
        fused = [
            ScoredChunk(
                chunk=chunks[key], score=score, retrieval_method="hybrid",
                collection=key[0],
            )
            for key, score in sorted(scores.items(), key=lambda x: x[1], reverse=True)
        ]
        return fused


class CrossEncoderScorer:
    """
    Reranker using a cross-encoder model (HuggingFace sentence-transformers).

    Requires `sentence-transformers` to be installed.
    Falls back gracefully if the library is not available.
    """

    def __init__(
        self,
        model_name: str | None = None,
        *,
        include_symbol_glossary: bool | None = None,
    ) -> None:
        # Default to config.reranker_model so the reranker model has ONE Python
        # source of truth (config.py) rather than a re-literal here. The
        # glossary flag follows the same rule: unset reads
        # rerank_include_symbol_glossary (default on), as the API's reranker does.
        if model_name is None or include_symbol_glossary is None:
            from ragstack.config import Settings

            cfg = Settings()
            if model_name is None:
                model_name = cfg.reranker_model
            if include_symbol_glossary is None:
                include_symbol_glossary = cfg.rerank_include_symbol_glossary
        self.model_name = model_name
        #: Score content plus the chunk's symbol glossary (see :func:`rerank_passage`).
        self.include_symbol_glossary = include_symbol_glossary
        self._model: CrossEncoder | None = None

    def _load_model(self) -> None:
        if self._model is not None:
            return
        try:
            from sentence_transformers import CrossEncoder  # type: ignore[import]

            self._model = CrossEncoder(self.model_name)
        except ImportError as exc:
            raise RuntimeError(
                "sentence-transformers is required for CrossEncoderScorer. "
                "Install it with: pip install sentence-transformers"
            ) from exc

    async def score(
        self, query: str, candidates: list[Chunk], top_k: int | None = None
    ) -> list[ScoredChunk]:
        self._load_model()
        assert self._model is not None  # _load_model guarantees this or raises
        pairs = [
            (query, rerank_passage(c, self.include_symbol_glossary)) for c in candidates
        ]
        raw_scores: list[float] = self._model.predict(pairs).tolist()
        scored = [
            ScoredChunk(chunk=c, score=float(s), retrieval_method="reranked")
            for c, s in zip(candidates, raw_scores, strict=True)
        ]
        ranked = sorted(scored, key=lambda x: x.score, reverse=True)
        # Mirror SidecarReranker: honor the caller's cut so implementers of the
        # Scorer protocol are interchangeable (top_k=None → the full ranked pool).
        return ranked if top_k is None else ranked[:top_k]


class SidecarReranker:
    """Cross-encoder reranker backed by the crossencoder sidecar (POST ``/rerank``).

    Mirrors :class:`~ragstack.embedders.SidecarEmbedder`: it keeps the heavy
    model out of the API process and behind an HTTP boundary that can scale or
    swap models independently. Implements the ``Scorer`` protocol so it drops in
    wherever ``CrossEncoderScorer`` would, without pulling sentence-transformers
    into the API environment.

    The sidecar scores the whole pool and truncates to its ``top_k``. ``top_k``
    defaults to the full pool (caller decides the cut); pass a smaller value when
    only the top results are kept to shrink the response payload. Returns
    ``ScoredChunk``s in the sidecar's ranked order.
    """

    def __init__(
        self,
        base_url: str,
        http: httpx.AsyncClient,
        *,
        timeout: float = DEFAULT_TIMEOUT,
        include_symbol_glossary: bool = False,
    ) -> None:
        self._client = SidecarClient(base_url, http, timeout=timeout)
        #: Score content plus the chunk's symbol glossary (see
        #: :func:`rerank_passage`). The API passes
        #: ``settings.rerank_include_symbol_glossary`` (default ON) from
        #: ``api/deps.py``; the constructor default is OFF so a library caller
        #: — the eval scripts build their own ``SidecarReranker`` — keeps
        #: scoring exactly ``content`` unless it opts in (their
        #: ``--rerank-symbol-glossary``, which also hydrates via
        #: ``retrieval.glossary.hydrate_chunks``). The router reads this
        #: attribute to decide whether to hydrate candidates' glossaries before
        #: the rerank (``retrieval/glossary.py``).
        self.include_symbol_glossary = include_symbol_glossary

    @property
    def base_url(self) -> str:
        return self._client.base_url

    @property
    def http(self) -> httpx.AsyncClient:
        return self._client.http

    async def score(
        self, query: str, candidates: list[Chunk], top_k: int | None = None
    ) -> list[ScoredChunk]:
        if not candidates:
            return []
        data = await self._client.post_json(
            "rerank",
            {
                "query": query,
                "documents": [
                    rerank_passage(c, self.include_symbol_glossary) for c in candidates
                ],
                "top_k": len(candidates) if top_k is None else min(top_k, len(candidates)),
            },
        )
        # The sidecar returns parallel `scores`/`indices` arrays already sorted
        # by descending score; `indices` point back into the documents we sent.
        scores, indices = data["scores"], data["indices"]
        # Validate the indices are a clean subset of what we sent before using them
        # to index `candidates`: an out-of-range index would raise IndexError and a
        # duplicate would silently duplicate one chunk while dropping another. Raise
        # on any violation so _maybe_rerank degrades to the fused order rather than
        # returning a corrupted result set.
        n = len(candidates)
        if len(scores) != len(indices):
            raise ValueError(f"rerank returned {len(scores)} scores for {len(indices)} indices")
        if any(not isinstance(i, int) or not (0 <= i < n) for i in indices):
            raise ValueError(f"rerank returned an out-of-range index (pool size {n})")
        if len(set(indices)) != len(indices):
            raise ValueError("rerank returned duplicate indices")
        return [
            ScoredChunk(
                chunk=candidates[i], score=float(s), retrieval_method="reranked"
            )
            for s, i in zip(scores, indices, strict=True)
        ]


#: vLLM's ``/v1/rerank`` truncation, as the model router's reranker is called
#: (the spec's ``truncate_prompt_tokens``): a passage longer than this many
#: tokens is cut by the server instead of refused.
VLLM_RERANK_TRUNCATE_PROMPT_TOKENS = 8192
#: Sent on every call: the router must not answer from another model when the
#: reranker is unavailable — ragstack does its own falling back.
VLLM_RERANK_FALLBACK_HEADER = ("X-Model-Router-Fallback", "off")
#: Non-200 statuses that mean the deployment is misconfigured (body too large,
#: bad/missing key, a key not allowed to use this model, unknown model id)
#: rather than a transient outage: logged at
#: ERROR. Every other non-200 is logged at WARNING.
VLLM_RERANK_CONFIG_ERROR_STATUSES = frozenset({401, 403, 404, 413})
#: Whole-call and connect bounds (seconds) for :class:`VllmReranker`. Well
#: below the sidecar's 120 s: the router answers 429 itself once its line is
#: full, and a search request must not wait for a model to load.
VLLM_RERANK_DEFAULT_TIMEOUT = 30.0
VLLM_RERANK_CONNECT_TIMEOUT = 2.0


class RerankerHTTPError(RuntimeError):
    """A reranker endpoint answered with a non-200 status.

    Carries the HTTP ``status_code`` and, when the body has the model router's
    ``{"error": {"type": ...}}`` shape, its ``error_type`` (``busy``,
    ``model_starting``, ``model_not_running``, ``authentication_error``, ...)
    so the degrade log says WHY the fused order was used. The message holds
    only those two facts (and the router's request id when present) — never
    the request headers, so the bearer key cannot reach a log line or a
    ``degraded`` reason. Not a ``ValueError``: ``_maybe_rerank`` files it as
    the reranker being *down*, not as a malformed answer."""

    def __init__(
        self, status_code: int, error_type: str | None = None, request_id: str | None = None
    ) -> None:
        self.status_code = status_code
        self.error_type = error_type
        self.request_id = request_id
        msg = f"reranker answered HTTP {status_code}"
        if error_type:
            msg += f" ({error_type})"
        if request_id:
            msg += f" request_id={request_id}"
        super().__init__(msg)


def _router_error_type(response: httpx.Response) -> str | None:
    """``error.type`` of a model-router error body, or None for any other body."""
    try:
        body = response.json()
    except ValueError:
        return None
    err = body.get("error") if isinstance(body, dict) else None
    etype = err.get("type") if isinstance(err, dict) else None
    # Bounded and single-line: it goes into an exception message.
    return etype.strip().splitlines()[0][:64] if isinstance(etype, str) and etype.strip() else None


def _is_finite_number(v: Any) -> bool:
    if not isinstance(v, (int, float)) or isinstance(v, bool):
        return False
    try:
        return math.isfinite(v)
    except OverflowError:  # an int too large for a float
        return False


class VllmReranker:
    """Cross-encoder reranker reached through vLLM's rerank API
    (``POST <base>/v1/rerank``), e.g. behind the model router.

    Same public surface as :class:`SidecarReranker` (``score``,
    ``include_symbol_glossary``, ``base_url``, ``http``) so it drops in
    wherever the API holds a reranker. Differences from the sidecar contract:

    * the request names a ``model`` and sends ``truncate_prompt_tokens``; it
      never sends ``top_n``/``top_k`` — the whole pool is scored and this
      client cuts to ``top_k`` itself after sorting;
    * the answer is ``results[]`` of ``{index, relevance_score}`` in no
      guaranteed order: they are sorted by score descending, ties by index
      ascending (the ``rerank_adapter.py`` rule, so both paths agree);
    * scores are returned unchanged — raw logits, which may be negative and
      are NOT on the bge reranker's scale;
    * ``api_key`` (from ``settings.reranker_api_key``, never from a registry
      entry) is sent as ``Authorization: Bearer``; empty sends no header.

    Validation is stricter than the sidecar's: every result must name a
    distinct in-range ``int`` index with a finite number as its score, and
    the result count must EQUAL the pool size. A short list is refused
    (``ValueError``) whatever ``top_k`` is: nothing is asked to be cut
    server-side, so a missing index is a document whose score is unknown and
    which might have ranked first — the caller degrades to the fused order
    rather than serve a ranking that silently skipped it.

    ``top_k``: ``None`` keeps the whole ranked pool, ``0`` returns ``[]``
    (no call); a negative value or a ``bool`` is a caller bug and raises
    ``ValueError`` before any HTTP call.

    Every request carries ``X-Model-Router-Fallback: off``. Every non-200
    raises :class:`RerankerHTTPError` (logged first: ERROR for 401/403/404/413,
    which are configuration errors, WARNING otherwise; never the key);
    transport errors and the whole-call timeout propagate as raised. No
    retry: the query path degrades to the fused order
    (``routers/query.py::_maybe_rerank``).

    :attr:`last_response_meta` holds which reranker answered the most recent
    call (``model``, router ``config`` fingerprint, ``request_id``,
    ``backend``, ``status``). It is per client, and the API shares one client
    across concurrent requests, so it is "the last answer seen", not a
    per-request record."""

    #: Path deep health GETs when the request path's verdict is stale
    #: (``routers/health_deep.py``). The router's ``/healthz`` needs no key and
    #: proves only that the router is up — not that the model is running.
    ready_path = "/healthz"

    def __init__(
        self,
        base_url: str,
        http: httpx.AsyncClient,
        *,
        model: str,
        api_key: str | None = None,
        timeout: float = VLLM_RERANK_DEFAULT_TIMEOUT,
        connect_timeout: float = VLLM_RERANK_CONNECT_TIMEOUT,
        include_symbol_glossary: bool = False,
        truncate_prompt_tokens: int = VLLM_RERANK_TRUNCATE_PROMPT_TOKENS,
    ) -> None:
        if not model or not model.strip():
            raise ValueError("VllmReranker needs a model id")
        self._base_url = base_url.rstrip("/")
        self._http = http
        self.model = model
        self._api_key = api_key or None
        #: Whole call, enforced by ``asyncio.timeout`` on top of httpx's
        #: per-phase bounds (an httpx read timeout is per chunk, not total).
        self.timeout = timeout
        self._httpx_timeout = httpx.Timeout(timeout, connect=connect_timeout)
        self.truncate_prompt_tokens = truncate_prompt_tokens
        #: See :attr:`SidecarReranker.include_symbol_glossary`.
        self.include_symbol_glossary = include_symbol_glossary
        self._last_router_config: str | None = None
        self._last_response_meta: dict[str, Any] = {}

    def __repr__(self) -> str:
        # Never the key.
        return f"VllmReranker(base_url={self._base_url!r}, model={self.model!r})"

    @property
    def base_url(self) -> str:
        return self._base_url

    @property
    def http(self) -> httpx.AsyncClient:
        return self._http

    @property
    def last_response_meta(self) -> Mapping[str, Any]:
        """Read-only view of the most recent answer's identity (see class doc)."""
        return MappingProxyType(self._last_response_meta)

    def _record_response(self, response: httpx.Response, answered_model: Any) -> None:
        h = response.headers
        self._last_response_meta = {
            "status": response.status_code,
            "model": answered_model if isinstance(answered_model, str) else None,
            "config": h.get("X-Model-Router-Config"),
            "request_id": h.get("X-Model-Router-Request-Id"),
            "backend": h.get("X-Model-Router-Backend"),
        }
        log.debug("reranker response %s", self._last_response_meta)

    def _note_router_config(self, response: httpx.Response) -> None:
        """Log ``X-Model-Router-Config`` (the serving copy's configuration
        fingerprint) so a run can pin the reranker build: INFO the first time
        and whenever it changes, DEBUG otherwise — one line per change, not
        per query."""
        fingerprint = response.headers.get("X-Model-Router-Config")
        if not fingerprint:
            return
        backend = response.headers.get("X-Model-Router-Backend")
        if fingerprint != self._last_router_config:
            self._last_router_config = fingerprint
            log.info(
                "reranker %s @ %s: router config %s (backend %s)",
                self.model, self._base_url, fingerprint, backend,
            )
        else:
            log.debug("reranker router config %s (backend %s)", fingerprint, backend)

    async def score(
        self, query: str, candidates: list[Chunk], top_k: int | None = None
    ) -> list[ScoredChunk]:
        if top_k is not None:
            # bool is an int subclass: refuse it explicitly, as a negative cut.
            if isinstance(top_k, bool) or not isinstance(top_k, int) or top_k < 0:
                raise ValueError(f"top_k must be None or an int >= 0, got {top_k!r}")
            if top_k == 0:
                return []
        if not candidates:
            return []
        headers = dict([VLLM_RERANK_FALLBACK_HEADER])
        if self._api_key:
            headers["Authorization"] = f"Bearer {self._api_key}"
        body = {
            "model": self.model,
            "query": query,
            "documents": [rerank_passage(c, self.include_symbol_glossary) for c in candidates],
            "truncate_prompt_tokens": self.truncate_prompt_tokens,
        }
        async with asyncio.timeout(self.timeout):
            r = await self._http.post(
                f"{self._base_url}/v1/rerank",
                json=body,
                headers=headers,
                timeout=self._httpx_timeout,
            )
        if r.status_code != 200:
            self._record_response(r, None)
            err = RerankerHTTPError(
                r.status_code, _router_error_type(r), r.headers.get("X-Model-Router-Request-Id")
            )
            level = (
                logging.ERROR
                if r.status_code in VLLM_RERANK_CONFIG_ERROR_STATUSES
                else logging.WARNING
            )
            log.log(level, "reranker %s @ %s: %s", self.model, self._base_url, err)
            raise err
        data = r.json()
        self._record_response(r, data.get("model") if isinstance(data, dict) else None)
        self._note_router_config(r)
        if not isinstance(data, dict):
            raise ValueError("rerank answer is not a JSON object")
        results = data["results"]
        n = len(candidates)
        if not isinstance(results, list):
            raise ValueError("rerank results is not a list")
        if len(results) > n:
            raise ValueError(f"rerank returned {len(results)} results for a pool of {n}")
        pairs: list[tuple[float, int]] = []
        for item in results:
            if not isinstance(item, dict):
                raise ValueError("rerank returned a result that is not an object")
            i, s = item["index"], item["relevance_score"]
            if not isinstance(i, int) or isinstance(i, bool) or not (0 <= i < n):
                raise ValueError(f"rerank returned an out-of-range index (pool size {n})")
            if not _is_finite_number(s):
                raise ValueError("rerank returned a non-numeric relevance_score")
            pairs.append((float(s), i))
        if len({i for _, i in pairs}) != len(pairs):
            raise ValueError("rerank returned duplicate indices")
        if len(pairs) != n:
            raise ValueError(f"rerank returned {len(pairs)} results for a pool of {n}")
        pairs.sort(key=lambda p: (-p[0], p[1]))
        if top_k is not None:
            pairs = pairs[:top_k]
        return [
            ScoredChunk(chunk=candidates[i], score=s, retrieval_method="reranked")
            for s, i in pairs
        ]
