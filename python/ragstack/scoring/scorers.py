"""Scoring and reranking of retrieved chunks."""
from __future__ import annotations

import asyncio
import logging
import math
import time
from collections.abc import Awaitable, Callable, Mapping
from dataclasses import dataclass
from types import MappingProxyType
from typing import TYPE_CHECKING, Any
from urllib.parse import quote

import httpx

from ragstack.models import Chunk, ScoredChunk
from ragstack.observability.fallbacks import degraded_reason, rate_limited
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
        model: str | None = None,
    ) -> None:
        self._client = SidecarClient(base_url, http, timeout=timeout)
        #: The model this sidecar is expected to serve, as configured
        #: (``RERANKER_MODEL`` / ``RERANKER_FALLBACK_MODEL`` / a registry
        #: entry's ``model``). Echoed as ``reranker_model`` on a response it
        #: reranked; ``None`` (a library caller) omits the echo. The sidecar
        #: picks its own model, so the startup check compares the two.
        self.model = model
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


#: vLLM's ``/v1/rerank`` truncation (the spec's ``truncate_prompt_tokens``).
#: -1 asks vLLM to cut an over-long query+document pair to the served
#: ``max_model_len`` (a deployment setting, not a property of the weights), so
#: one value works for every reranker behind the router (on 2026-12-19:
#: Nemotron served at 8192, bge-reranker-v2-m3 at 4096). A positive value above
#: that limit is refused with HTTP 400, which is why a fixed number is not used;
#: omitting the field makes vLLM refuse an over-long pair with 400.
VLLM_RERANK_TRUNCATE_PROMPT_TOKENS = -1
#: Sent on every call: the router must not answer from another model when the
#: reranker is unavailable — ragstack does its own falling back.
VLLM_RERANK_FALLBACK_HEADER = ("X-Model-Router-Fallback", "off")
#: Non-200 statuses that mean the deployment is misconfigured (body too large,
#: bad/missing key, a key not allowed to use this model, unknown model id, a
#: request the served vLLM refuses) rather than a transient outage: logged at
#: ERROR. Every other non-200 is logged at WARNING. 400 and 422 are here
#: because the client sends ``truncate_prompt_tokens: -1`` (an over-long input
#: is cut, not refused), so a 400/422 is almost always a configuration or
#: request-shape problem (a parameter the served vLLM version does not know, a
#: truncation value the model refuses) that a retry will not fix. Membership
#: only sets the log level: the breaker and the chain treat these as before
#: (:data:`BREAKER_IGNORED_STATUSES` still skips 400, not 422).
VLLM_RERANK_CONFIG_ERROR_STATUSES = frozenset({400, 401, 403, 404, 413, 422})
#: Bound (characters) on the response-body excerpt added to a config-error log.
VLLM_RERANK_LOG_BODY_MAX = 200
#: Whole-call and connect bounds (seconds) for :class:`VllmReranker`. Well
#: below the sidecar's 120 s: the router answers 429 itself once its line is
#: full, and a search request must not wait for a model to load.
VLLM_RERANK_DEFAULT_TIMEOUT = 30.0
VLLM_RERANK_CONNECT_TIMEOUT = 2.0
#: Whole-call bound (seconds) on :meth:`VllmReranker.ready`'s ``GET /setup``.
VLLM_READY_TIMEOUT = 3.0

#: ``X-Model-Router-Config`` fingerprint last logged per router base URL. Module
#: level, not per client: the API builds a new client for every hot swap and
#: every per-request override, and the INFO line is about the ROUTER's serving
#: configuration, which those clients share.
_ROUTER_CONFIG_SEEN: dict[str, str] = {}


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
        self,
        status_code: int,
        error_type: str | None = None,
        request_id: str | None = None,
        retry_after: int | None = None,
    ) -> None:
        self.status_code = status_code
        self.error_type = error_type
        self.request_id = request_id
        #: The answer's ``Retry-After`` in whole seconds (the router never
        #: sends a date), or ``None`` when absent or unparseable. Read by the
        #: strict-mode wait (:func:`score_strict`); not part of the message.
        self.retry_after = retry_after
        msg = f"reranker answered HTTP {status_code}"
        if error_type:
            msg += f" ({error_type})"
        if request_id:
            msg += f" request_id={request_id}"
        super().__init__(msg)


def parse_retry_after(value: str | None) -> int | None:
    """``Retry-After`` as whole seconds, or ``None`` for a missing, empty,
    non-integer or negative value. The model router only ever sends whole
    seconds (429 always 5; 503 ``model_starting`` 5 s .. 5 min); an HTTP date
    or anything else is treated as absent, so the caller's default applies."""
    if value is None:
        return None
    v = value.strip()
    if not v.isdigit():
        return None
    try:
        return int(v)
    except ValueError:  # pragma: no cover - isdigit() admits only ASCII-ish digits
        return None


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


def _error_message_excerpt(response: httpx.Response) -> str | None:
    """A bounded, single-line excerpt of ``error.message`` (or a string
    ``detail``) from a JSON error body, for the ERROR log line ONLY (never the
    exception, which reaches API callers). None for any other body, so an HTML
    error page or a body echoing the request is never logged."""
    try:
        body = response.json()
    except ValueError:
        return None
    if not isinstance(body, dict):
        return None
    err = body.get("error")
    msg = err.get("message") if isinstance(err, dict) else body.get("detail")
    if not isinstance(msg, str) or not msg.strip():
        return None
    return " ".join(msg.split())[:VLLM_RERANK_LOG_BODY_MAX]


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

    * the request names a ``model`` and sends ``truncate_prompt_tokens``
      (default ``-1``: vLLM cuts to the served model's own limit; an explicit
      positive int is sent as given; ``0``, other negatives, ``bool`` and
      non-ints raise ``ValueError``); it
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
    raises :class:`RerankerHTTPError` (logged first: ERROR for 400/401/403/404/413/422,
    which are configuration errors, WARNING otherwise; never the key);
    transport errors and the whole-call timeout propagate as raised. No
    retry here: the query path chains to the fallback or degrades to the
    fused order (``routers/query.py::_maybe_rerank``); only a
    ``rerank_required`` request waits through 429/503 (:func:`score_strict`,
    reading :attr:`RerankerHTTPError.retry_after`).

    :meth:`ready` asks the router whether the model has a running backend
    (``GET <base>/setup?model=…``); deep health uses it instead of the
    router's ``/healthz``, which proves only that the router process is up.

    :attr:`last_response_meta` holds which reranker answered the most recent
    call (``model``, router ``config`` fingerprint, ``request_id``,
    ``backend``, ``status``). It is per client, and the API shares one client
    across concurrent requests, so it is "the last answer seen", not a
    per-request record."""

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
        if (
            isinstance(truncate_prompt_tokens, bool)
            or not isinstance(truncate_prompt_tokens, int)
            or (truncate_prompt_tokens != -1 and truncate_prompt_tokens < 1)
        ):
            raise ValueError(
                "truncate_prompt_tokens must be -1 (cut to the model's own "
                f"limit) or a positive int, got {truncate_prompt_tokens!r}"
            )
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
        this PROCESS sees it for this base URL and whenever it changes there,
        DEBUG otherwise — one line per change, not per query and not per
        client instance (:data:`_ROUTER_CONFIG_SEEN`)."""
        fingerprint = response.headers.get("X-Model-Router-Config")
        if not fingerprint:
            return
        backend = response.headers.get("X-Model-Router-Backend")
        if fingerprint != _ROUTER_CONFIG_SEEN.get(self._base_url):
            _ROUTER_CONFIG_SEEN[self._base_url] = fingerprint
            log.info(
                "reranker %s @ %s: router config %s (backend %s)",
                self.model, self._base_url, fingerprint, backend,
            )
        else:
            log.debug("reranker router config %s (backend %s)", fingerprint, backend)

    def describe(self) -> dict[str, Any]:
        """What this client is, for deep health / model status / startup logs.
        Never the key — only whether one is set."""
        return {
            "provider": "vllm",
            "model": self.model,
            "base_url": self._base_url,
            "timeout": self.timeout,
            "api_key_set": self._api_key is not None,
        }

    async def ready(self) -> ReadyResult:
        """Whether the router has the model RUNNING: ``GET <base>/setup?model=<id>``.

        200 with ``models[0].backends[]`` holding at least one entry whose
        ``state`` is ``running`` → ready (``partial`` is ignored; a backend
        with a non-empty ``mismatch`` list still counts, with one rate-limited
        WARNING). ``starting``/``registered``/``down``/``unknown``, an empty
        list or no ``backends`` key → not ready. 404 ``model_not_found`` →
        not ready and a CONFIGURATION error (ERROR log: ``RERANKER_MODEL`` names
        a model the router does not serve). Anything else — another status,
        a transport error, the :data:`VLLM_READY_TIMEOUT` bound — → not ready.
        Never raises except on cancellation; the key is sent and never logged."""
        where = f"{self.model} @ {self._base_url}"
        headers = {"Authorization": f"Bearer {self._api_key}"} if self._api_key else {}
        url = f"{self._base_url}/setup?model={quote(self.model, safe='')}"
        try:
            async with asyncio.timeout(VLLM_READY_TIMEOUT):
                r = await self._http.get(
                    url,
                    headers=headers,
                    timeout=httpx.Timeout(
                        VLLM_READY_TIMEOUT, connect=min(VLLM_READY_TIMEOUT, VLLM_RERANK_CONNECT_TIMEOUT)
                    ),
                )
        except asyncio.CancelledError:
            raise
        except Exception as e:  # transport error / the whole-call bound
            return ReadyResult(False, f"{where}: {type(e).__name__}: {e}".rstrip(": "))
        if r.status_code == 404 and _router_error_type(r) == "model_not_found":
            log.error(
                "reranker %s: the router does not serve this model (404 model_not_found) — "
                "check RERANKER_MODEL / the registry entry's model",
                where,
            )
            return ReadyResult(
                False, f"{where}: model_not_found (configuration error)", config_error=True
            )
        if r.status_code != 200:
            etype = _router_error_type(r)
            return ReadyResult(
                False, f"{where}: /setup answered HTTP {r.status_code}" + (f" ({etype})" if etype else "")
            )
        try:
            body = r.json()
        except ValueError:
            return ReadyResult(False, f"{where}: /setup answer is not JSON")
        models = body.get("models") if isinstance(body, dict) else None
        first = models[0] if isinstance(models, list) and models else None
        backends = first.get("backends") if isinstance(first, dict) else None
        if not isinstance(backends, list):
            backends = []
        entries = [b for b in backends if isinstance(b, dict)]
        running = [b for b in entries if b.get("state") == "running"]
        mismatched = [b for b in entries if b.get("mismatch")]
        if mismatched:
            rate_limited.warning(
                log,
                f"rerank.ready.mismatch:{self._base_url}",
                "reranker %s: backend %s reports a configuration mismatch %s",
                where,
                mismatched[0].get("name"),
                mismatched[0].get("mismatch"),
            )
        if running:
            names = ",".join(str(b.get("name") or "?") for b in running)
            return ReadyResult(True, f"{where}: running on {names}")
        states = ",".join(sorted({str(b.get("state")) for b in entries})) or "no backends"
        return ReadyResult(False, f"{where}: not running ({states})")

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
                r.status_code,
                _router_error_type(r),
                r.headers.get("X-Model-Router-Request-Id"),
                parse_retry_after(r.headers.get("Retry-After")),
            )
            if r.status_code in VLLM_RERANK_CONFIG_ERROR_STATUSES:
                excerpt = _error_message_excerpt(r)
                log.error(
                    "reranker %s @ %s: %s (configuration error%s)",
                    self.model,
                    self._base_url,
                    err,
                    f": {excerpt}" if excerpt else "",
                )
            else:
                log.warning("reranker %s @ %s: %s", self.model, self._base_url, err)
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


@dataclass(frozen=True)
class ReadyResult:
    """A reranker's readiness, as deep health and the startup check read it.

    ``ready``: the reranker can answer now. ``degraded``: it can, but not as
    configured (a chain whose primary is not ready and whose fallback is).
    ``config_error``: not ready because of the configuration (an unknown
    model), not an outage. ``detail`` is admin-facing text; never a key."""

    ready: bool
    detail: str
    config_error: bool = False
    degraded: bool = False


# --------------------------------------------------------------------------- #
# Chain + circuit breaker + strict mode (the configured default reranker)
# --------------------------------------------------------------------------- #

#: Statuses a ``rerank_required`` request waits through (Retry-After).
STRICT_RETRY_STATUSES = frozenset({429, 503})
#: Wait used when a 429/503 carries no usable ``Retry-After``.
STRICT_DEFAULT_RETRY_AFTER = 5
#: Clamp on one strict wait, seconds.
STRICT_RETRY_AFTER_MIN = 1
STRICT_RETRY_AFTER_MAX = 30

#: The sleep strict mode uses between retries. A module attribute so a test can
#: replace it with a fake that records the waits instead of taking them.
_strict_sleep: Callable[[float], Awaitable[None]] = asyncio.sleep


def _check_top_k(top_k: int | None) -> None:
    """The caller-bug rule :class:`VllmReranker` applies, checked BEFORE any
    call so a bad argument is never counted as a reranker failure."""
    if top_k is not None and (isinstance(top_k, bool) or not isinstance(top_k, int) or top_k < 0):
        raise ValueError(f"top_k must be None or an int >= 0, got {top_k!r}")


def reranker_id(reranker: Any) -> str | None:
    """The model id a reranker reports as ``reranker_model``: its ``model``
    attribute when that is a non-empty string, else ``None`` (no echo)."""
    model = getattr(reranker, "model", None)
    return model if isinstance(model, str) and model.strip() else None


#: The error envelope's ``reason`` for a failed ``rerank_required`` request
#: (contracts/schemas/error.json; NOT one of the store-failure kinds).
RERANK_UNAVAILABLE_REASON = "rerank_unavailable"


class RerankUnavailable(RuntimeError):
    """A ``rerank_required`` request could not be reranked by the first-choice
    reranker. The API answers 503 with ``reason: rerank_unavailable``
    (``api/main.py``); nothing is served from the fused order.

    ``message`` carries the scrubbed reason (:func:`degraded_reason`), the
    time spent waiting through 429/503, and the router's request id when the
    upstream answer had one. Never a key: the reason is built from the
    exception, which never holds request headers."""

    def __init__(
        self,
        reranker: str,
        reason: str,
        *,
        request_id: str | None = None,
        waited: float = 0.0,
    ) -> None:
        self.reranker = reranker
        self.reason = reason
        self.request_id = request_id
        self.waited = waited
        msg = f"reranker {reranker} unavailable: {reason}"
        if waited:
            msg += f"; waited {waited:g}s through 429/503"
        if request_id and f"request_id={request_id}" not in reason:
            msg += f"; upstream request_id={request_id}"
        super().__init__(msg)


async def score_strict(
    scorer: Any,
    query: str,
    candidates: list[Chunk],
    top_k: int | None = None,
    *,
    max_wait: float,
    scorer_id: str | None = None,
    sleep: Callable[[float], Awaitable[None]] | None = None,
    on_failure: Callable[[BaseException], None] | None = None,
    on_success: Callable[[], None] | None = None,
) -> list[ScoredChunk]:
    """Rerank with ``scorer`` and nothing else (``rerank_required``).

    A :class:`RerankerHTTPError` 429 or 503 sleeps ``Retry-After`` seconds
    (default :data:`STRICT_DEFAULT_RETRY_AFTER` when absent, clamped to
    [:data:`STRICT_RETRY_AFTER_MIN`, :data:`STRICT_RETRY_AFTER_MAX`]) and
    tries again, as long as the TOTAL of the waits stays within ``max_wait``.
    Any other error, or a wait that would cross the bound, raises
    :class:`RerankUnavailable`. Cancellation propagates (the sleep is a
    cancellation point). ``on_failure`` is called at most once per call and ``on_success`` on success
    (the chain's breaker counts every primary failure)."""
    do_sleep = sleep if sleep is not None else _strict_sleep
    name = scorer_id or reranker_id(scorer) or type(scorer).__name__
    waited = 0.0
    reported = False
    while True:
        try:
            results = await scorer.score(query, candidates, top_k=top_k)
        except asyncio.CancelledError:
            raise
        except Exception as e:
            # One strict request counts as at most ONE failure, however many
            # 429s it waits through: an evaluation run against a busy router
            # must not open the breaker for everyone else on its own.
            if on_failure is not None and not reported:
                reported = True
                on_failure(e)
            rid = getattr(e, "request_id", None)
            if isinstance(e, RerankerHTTPError) and e.status_code in STRICT_RETRY_STATUSES:
                delay = e.retry_after if e.retry_after is not None else STRICT_DEFAULT_RETRY_AFTER
                delay = max(STRICT_RETRY_AFTER_MIN, min(STRICT_RETRY_AFTER_MAX, delay))
                if waited + delay <= max_wait:
                    await do_sleep(float(delay))
                    waited += delay
                    continue
                raise RerankUnavailable(
                    name,
                    f"{degraded_reason(e)} (wait bound {max_wait:g}s reached)",
                    request_id=rid,
                    waited=waited,
                ) from e
            raise RerankUnavailable(
                name, degraded_reason(e), request_id=rid if isinstance(rid, str) else None,
                waited=waited,
            ) from e
        if on_success is not None:
            on_success()
        return results


#: Statuses that say THIS request was wrong (bad body, body over the router's
#: size limit), not that the reranker is unwell: they still fall back, but do
#: not count toward the breaker — three oversized requests must not move every
#: other request to the fallback.
BREAKER_IGNORED_STATUSES = frozenset({400, 413})


def counts_for_breaker(exc: BaseException) -> bool:
    """Whether a primary failure says something about the primary's health."""
    return not (
        isinstance(exc, RerankerHTTPError) and exc.status_code in BREAKER_IGNORED_STATUSES
    )


#: Breaker states, as deep health / ``/v1/config`` / model status report them.
BREAKER_CLOSED = "closed"
BREAKER_OPEN = "open"
BREAKER_HALF_OPEN = "half-open"
#: ``RERANKER_BREAKER_THRESHOLD=0``: no breaker, the primary is always called.
BREAKER_DISABLED = "disabled"

#: :meth:`CircuitBreaker.acquire` decisions.
CALL, TRIAL, SKIP = "call", "trial", "skip"


class CircuitBreaker:
    """Consecutive-failure breaker for the chain's primary.

    * closed → ``threshold`` consecutive primary failures → open (one WARNING);
    * open: the primary is skipped for ``cooldown`` seconds;
    * then half-open: exactly ONE trial call goes to the primary — concurrent
      requests during the trial keep skipping; success closes (one INFO),
      failure re-opens for another ``cooldown``;
    * every primary failure counts (429 included); a success resets the count;
    * ``threshold == 0`` disables it (always call).

    Single event loop, synchronous transitions: no lock needed. ``clock`` is
    injectable for tests (monotonic seconds)."""

    def __init__(
        self,
        threshold: int = 3,
        cooldown: float = 60.0,
        *,
        clock: Callable[[], float] = time.monotonic,
        name: str = "reranker",
    ) -> None:
        self.threshold = threshold
        self.cooldown = cooldown
        self.name = name
        self._clock = clock
        self._failures = 0
        self._opened_at: float | None = None
        self._trial_in_flight = False

    @property
    def consecutive_failures(self) -> int:
        return self._failures

    @property
    def state(self) -> str:
        if self.threshold <= 0:
            return BREAKER_DISABLED
        if self._opened_at is None:
            return BREAKER_CLOSED
        if self._trial_in_flight or self._clock() - self._opened_at >= self.cooldown:
            return BREAKER_HALF_OPEN
        return BREAKER_OPEN

    def acquire(self) -> str:
        """Decide this request's route: :data:`CALL` (closed), :data:`TRIAL`
        (the one half-open probe — the caller MUST report its outcome, or
        :meth:`release_trial` on cancellation) or :data:`SKIP` (open)."""
        if self.threshold <= 0 or self._opened_at is None:
            return CALL
        if self._trial_in_flight or self._clock() - self._opened_at < self.cooldown:
            return SKIP
        self._trial_in_flight = True
        return TRIAL

    def release_trial(self) -> None:
        """A trial that ended without an outcome (cancelled): let the next
        request take the trial instead."""
        self._trial_in_flight = False

    def record_success(self) -> None:
        was_open = self._opened_at is not None
        self._failures = 0
        self._opened_at = None
        self._trial_in_flight = False
        if was_open:
            log.info("reranker circuit closed: %s answered again", self.name)

    def record_failure(self, *, trial: bool = False) -> None:
        self._failures += 1
        if self.threshold <= 0:
            return
        if trial and self._opened_at is None:
            # The breaker was closed while this trial was in flight (a strict
            # request or an older call succeeded): the late failure is an
            # ordinary one, not a reason to re-open after a single failure.
            trial = False
        if trial:
            self._trial_in_flight = False
            self._opened_at = self._clock()
            log.info(
                "reranker circuit re-opened: %s failed its trial call; next trial in %gs",
                self.name, self.cooldown,
            )
            return
        if self._opened_at is None and self._failures >= self.threshold:
            self._opened_at = self._clock()
            log.warning(
                "reranker circuit OPEN: %s failed %d times in a row; skipping it for %gs "
                "(the fallback reranks meanwhile)",
                self.name, self._failures, self.cooldown,
            )


@dataclass(frozen=True)
class RerankOutcome:
    """Which reranker answered ONE call (returned, never stored on the shared
    chain — concurrent requests). ``primary_error`` is set when the primary
    was tried and failed; ``breaker_open`` when it was skipped."""

    used: str
    primary_error: BaseException | None = None
    breaker_open: bool = False

    @property
    def fell_back(self) -> bool:
        return self.primary_error is not None or self.breaker_open


class ChainReranker:
    """The configured default with ``RERANKER_PROVIDER=vllm``: ``primary``
    (a :class:`VllmReranker`) first, ``fallback`` (the crossencoder sidecar)
    when the primary fails or its breaker is open; when both fail the
    fallback's error is raised (``from`` the primary's, with a note naming
    it) and the query path degrades to the fused order, as before.

    A failure is any exception except cancellation; a bad ``top_k`` is
    refused with ``ValueError`` before either is called. ``strict=True`` (a
    ``rerank_required`` request) uses only the primary, bypassing the breaker
    (a success still closes it) — see :func:`score_strict`.

    Only the configured default is a chain: a hot-swapped or per-request
    registry reranker stays a single client (``api/deps.py``)."""

    def __init__(
        self,
        primary: Any,
        fallback: Any,
        *,
        primary_id: str,
        fallback_id: str,
        breaker: CircuitBreaker,
        strict_max_wait: float = 120.0,
        sleep: Callable[[float], Awaitable[None]] | None = None,
    ) -> None:
        self.primary = primary
        self.fallback = fallback
        self.primary_id = primary_id
        self.fallback_id = fallback_id
        self.breaker = breaker
        self.strict_max_wait = strict_max_wait
        self._sleep = sleep

    def __repr__(self) -> str:
        return f"ChainReranker(primary={self.primary!r}, fallback={self.fallback!r})"

    # The surface the API reads off "a reranker": the router hydrates the
    # glossary when ``include_symbol_glossary`` is on; deep health reads
    # ``base_url``; the response echo reads ``model`` (the first choice).
    @property
    def include_symbol_glossary(self) -> bool:
        return bool(
            getattr(self.primary, "include_symbol_glossary", False)
            or getattr(self.fallback, "include_symbol_glossary", False)
        )

    @property
    def model(self) -> str:
        return self.primary_id

    @property
    def base_url(self) -> str | None:
        return getattr(self.primary, "base_url", None)

    @property
    def http(self) -> Any:
        return getattr(self.primary, "http", None)

    def describe(self) -> dict[str, Any]:
        primary = self.primary.describe() if hasattr(self.primary, "describe") else {}
        return {
            **primary,
            "model": self.primary_id,
            "fallback_model": self.fallback_id,
            "fallback_base_url": getattr(self.fallback, "base_url", None),
            "breaker": self.breaker.state,
            "breaker_threshold": self.breaker.threshold,
            "breaker_cooldown": self.breaker.cooldown,
            "strict_max_wait": self.strict_max_wait,
        }

    async def score(
        self,
        query: str,
        candidates: list[Chunk],
        top_k: int | None = None,
        *,
        strict: bool = False,
    ) -> list[ScoredChunk]:
        results, _ = await self.score_with_outcome(query, candidates, top_k, strict=strict)
        return results

    def _strict_failure(self, exc: BaseException) -> None:
        if counts_for_breaker(exc):
            self.breaker.record_failure()

    async def score_with_outcome(
        self,
        query: str,
        candidates: list[Chunk],
        top_k: int | None = None,
        *,
        strict: bool = False,
    ) -> tuple[list[ScoredChunk], RerankOutcome]:
        _check_top_k(top_k)
        if strict:
            results = await score_strict(
                self.primary, query, candidates, top_k,
                max_wait=self.strict_max_wait,
                scorer_id=self.primary_id,
                sleep=self._sleep,
                on_failure=self._strict_failure,
                on_success=self.breaker.record_success,
            )
            return results, RerankOutcome(used=self.primary_id)
        decision = self.breaker.acquire()
        if decision == SKIP:
            results = await self.fallback.score(query, candidates, top_k=top_k)
            return results, RerankOutcome(used=self.fallback_id, breaker_open=True)
        try:
            results = await self.primary.score(query, candidates, top_k=top_k)
        except (asyncio.CancelledError, KeyboardInterrupt, SystemExit, GeneratorExit):
            # No verdict on the primary: never leave the trial slot held.
            if decision == TRIAL:
                self.breaker.release_trial()
            raise
        except Exception as e:
            if counts_for_breaker(e):
                self.breaker.record_failure(trial=decision == TRIAL)
            elif decision == TRIAL:
                # A request-specific refusal is no verdict on the primary:
                # hand the trial to the next request.
                self.breaker.release_trial()
            primary_error: BaseException = e
        else:
            self.breaker.record_success()
            return results, RerankOutcome(used=self.primary_id)
        try:
            results = await self.fallback.score(query, candidates, top_k=top_k)
        except asyncio.CancelledError:
            raise
        except Exception as fb_error:
            fb_error.add_note(
                f"primary reranker {self.primary_id} failed first: {degraded_reason(primary_error)}"
            )
            raise fb_error from primary_error
        return results, RerankOutcome(used=self.fallback_id, primary_error=primary_error)

    async def ready(self) -> ReadyResult:
        """Ready when the primary OR the fallback is; ``degraded`` when only
        the fallback is. The detail names both, and the breaker state."""
        p, f = await asyncio.gather(_ready_of(self.primary), _ready_of(self.fallback))
        detail = (
            f"primary {'ready' if p.ready else 'NOT ready'} ({p.detail}); "
            f"fallback {'ready' if f.ready else 'NOT ready'} ({f.detail}); "
            f"breaker {self.breaker.state}"
        )
        return ReadyResult(
            ready=p.ready or f.ready,
            detail=detail,
            config_error=p.config_error,
            degraded=(not p.ready) and f.ready,
        )


async def _ready_of(reranker: Any) -> ReadyResult:
    """A reranker's own :meth:`ready`, or — for the crossencoder sidecar —
    ``GET <base>/ready`` (#760: 200 when the model is loaded)."""
    ready = getattr(reranker, "ready", None)
    if callable(ready):
        result: ReadyResult = await ready()
        return result
    base = getattr(reranker, "base_url", None)
    http = getattr(reranker, "http", None)
    model = reranker_id(reranker)
    where = f"{model} @ {base}" if model else str(base)
    if not base or http is None:
        return ReadyResult(True, f"{type(reranker).__name__}: in-process, nothing to probe")
    try:
        async with asyncio.timeout(VLLM_READY_TIMEOUT):
            r = await http.get(f"{base.rstrip('/')}/ready", timeout=VLLM_READY_TIMEOUT)
    except asyncio.CancelledError:
        raise
    except Exception as e:
        return ReadyResult(False, f"{where}: {type(e).__name__}: {e}".rstrip(": "))
    if 200 <= r.status_code < 300:
        return ReadyResult(True, f"{where}: ready")
    return ReadyResult(False, f"{where}: /ready answered HTTP {r.status_code}")
