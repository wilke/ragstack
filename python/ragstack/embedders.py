"""HTTP-backed embedder clients.

Two flavors share the same async interface (``embed(texts) -> vectors``):

- ``SidecarEmbedder`` talks to the RAGStack embedding sidecar
  (``POST /embed`` with ``{"texts": [...]}``).
- ``OpenAIEmbedder`` talks to anything that implements the OpenAI
  embeddings API (``POST /v1/embeddings`` with ``{"model": ..., "input": [...]}``)
  — vLLM ``--runner pooling``, OpenAI itself, Together, etc.

``make_embedder()`` is the typical entry point.
"""
from __future__ import annotations

import logging
from typing import Any

import httpx

from ragstack.embed_input import EmbedInputPolicy, check_role
from ragstack.sidecar_http import DEFAULT_TIMEOUT, SidecarClient

log = logging.getLogger(__name__)


class SidecarEmbedder:
    """RAGStack embedding sidecar client (``POST <base>/embed``)."""

    def __init__(
        self,
        base_url: str,
        http: httpx.AsyncClient,
        *,
        timeout: float = DEFAULT_TIMEOUT,
    ) -> None:
        self._client = SidecarClient(base_url, http, timeout=timeout)

    @property
    def base_url(self) -> str:
        return self._client.base_url

    @property
    def http(self) -> httpx.AsyncClient:
        return self._client.http

    async def embed(self, texts: list[str]) -> list[list[float]]:
        if not texts:
            # Nothing to embed is a valid request with an empty answer, never
            # an HTTP call: a backend may reject an empty batch with a 4xx
            # (vLLM does), which a poison-isolating caller would then bisect
            # forever (#768).
            return []
        body = await self._client.post_json("embed", {"texts": texts})
        return body["embeddings"]


class OpenAIEmbedder:
    """OpenAI-compatible embeddings client (``POST <base>/v1/embeddings``).

    Works against any server that speaks the OpenAI embeddings API, including
    vLLM's pooling runner (``vllm serve <model> --runner pooling``).
    """

    def __init__(
        self,
        base_url: str,
        model: str,
        http: httpx.AsyncClient,
        api_key: str | None = None,
        *,
        timeout: float = DEFAULT_TIMEOUT,
        extra_body: dict[str, Any] | None = None,
    ) -> None:
        self._client = SidecarClient(base_url, http, timeout=timeout)
        self.model = model
        self.api_key = api_key
        # Extra request fields (EMBEDDING_EXTRA_BODY / a collection's
        # embedding_extra_body). Copied, so a caller mutating its dict later
        # cannot change what this client sends.
        self.extra_body: dict[str, Any] = dict(extra_body or {})

    @property
    def base_url(self) -> str:
        return self._client.base_url

    @property
    def http(self) -> httpx.AsyncClient:
        return self._client.http

    async def embed(
        self, texts: list[str], *, extra_body: dict[str, Any] | None = None
    ) -> list[list[float]]:
        """``extra_body`` replaces this client's own for one call (a query
        call's, #1061); ``None`` sends the client's."""
        if not texts:
            # vLLM answers an empty ``input`` with HTTP 400 (#768); an empty
            # request has an empty answer and needs no round-trip.
            return []
        headers = {"Content-Type": "application/json"}
        if self.api_key:
            headers["Authorization"] = f"Bearer {self.api_key}"
        extra = self.extra_body if extra_body is None else extra_body
        # The extra fields first, so `model` and `input` always win (the
        # settings refuse those keys anyway).
        body = await self._client.post_json(
            "v1/embeddings",
            {**extra, "model": self.model, "input": texts},
            headers=headers,
        )
        # Sort by the returned index: not every OpenAI-compatible server (e.g.
        # some vLLM builds) preserves input order, and a silent reordering would
        # bind embeddings to the wrong chunks.
        data = sorted(body["data"], key=lambda item: item["index"])
        return [item["embedding"] for item in data]


class BatchingEmbedder:
    """Wrap an embedder with bounded batching and poison-input isolation.

    A bare ``embed`` sends every text in one request, which overflows the
    backend's max-batch / context window on large documents and fails the whole
    call on a single bad input. This splits work into batches bounded by item
    count and an estimated-token budget. ``embed_isolated`` additionally bisects
    a failing batch to quarantine the offending input rather than losing the
    document; infrastructure failures (5xx / network) are re-raised, never
    silently quarantined.

    Token estimation is deliberately crude (``len(text) // chars_per_token``) —
    it only needs to bound request size, not be exact.
    """

    def __init__(
        self,
        base,
        *,
        max_batch_items: int = 64,
        max_batch_tokens: int = 8192,
        chars_per_token: int = 4,
        input_policy: EmbedInputPolicy | None = None,
    ) -> None:
        self._base = base
        # The backend's extra body / normalisation / length guard. Normalisation
        # is applied HERE, to the texts sent (callers keep their own strings, so
        # stored content and BM25 text are untouched); the extra body is the
        # base client's; the guard is read by the routes and the pipeline.
        self.input_policy = input_policy or EmbedInputPolicy()
        self._max_items = max(1, max_batch_items)
        self._max_tokens = max(1, max_batch_tokens)
        self._chars_per_token = max(1, chars_per_token)

    @property
    def base(self):
        """The wrapped embedder (single client or PooledEmbedder) — used by the
        Ops model-status probe to read live per-endpoint load."""
        return self._base

    def _est_tokens(self, text: str) -> int:
        return len(text) // self._chars_per_token + 1

    def _batches(self, texts: list[str]) -> list[list[int]]:
        """Group input indices into item- and token-bounded batches."""
        groups: list[list[int]] = []
        current: list[int] = []
        tokens = 0
        for i, text in enumerate(texts):
            t = self._est_tokens(text)
            if current and (len(current) >= self._max_items or tokens + t > self._max_tokens):
                groups.append(current)
                current, tokens = [], 0
            current.append(i)
            tokens += t
        if current:
            groups.append(current)
        return groups

    #: This embedder takes ``role=`` (#1061); see :func:`embed_as`.
    role_aware = True

    async def _base_embed(self, texts: list[str], role: str) -> list[list[float]]:
        """One request for ``role``, its vectors cut to the output dimension."""
        body = self.input_policy.body_for(role)
        vecs = await (self._base.embed(texts) if body is None
                      else self._base.embed(texts, extra_body=body))
        return self.input_policy.finish(vecs)

    async def embed(self, texts: list[str], *, role: str) -> list[list[float]]:
        """Bounded batching, order-preserving, all-or-nothing (raises on failure).

        ``role`` (``query`` | ``passage``, no default: a call without one is a
        programming error) selects the prefix and the extra body; the returned
        vectors are cut to the policy's output dimension (#1061)."""
        texts = self.input_policy.prepared(texts, check_role(role))
        out: list[list[float]] = []
        for group in self._batches(texts):
            out.extend(await self._base_embed([texts[i] for i in group], role))
        return out

    async def embed_isolated(
        self, texts: list[str], *, role: str
    ) -> tuple[list[list[float] | None], int]:
        """Like ``embed`` but isolates poison inputs.

        Returns ``(vectors, quarantined)`` where ``vectors`` is aligned to
        ``texts`` with ``None`` for quarantined entries. Caller drops the
        ``None`` slots. Infrastructure errors propagate.
        """
        texts = self.input_policy.prepared(texts, check_role(role))
        out: list[list[float] | None] = [None] * len(texts)
        quarantined = 0
        for group in self._batches(texts):
            quarantined += await self._embed_group(texts, group, out, role)
        return out, quarantined

    async def _embed_group(
        self, texts: list[str], indices: list[int], out: list[list[float] | None],
        role: str,
    ) -> int:
        if not indices:
            # Nothing to embed: no call, nothing quarantined. Without this an
            # empty group that 4xx'd would bisect into itself forever (#768).
            return 0
        try:
            vecs = await self._base_embed([texts[i] for i in indices], role)
        except httpx.HTTPStatusError as e:
            status = e.response.status_code if e.response is not None else None
            # 4xx = the input is the problem (too long / malformed): bisect to
            # find and quarantine it. Anything else (5xx, network) is the backend
            # failing — re-raise so we don't silently drop the whole corpus.
            if status is None or not 400 <= status < 500:
                raise
            if len(indices) == 1:
                log.warning(
                    "quarantining unembeddable input #%d (HTTP %d)", indices[0], status
                )
                return 1
            mid = len(indices) // 2
            return await self._embed_group(
                texts, indices[:mid], out, role
            ) + await self._embed_group(texts, indices[mid:], out, role)
        for i, v in zip(indices, vecs, strict=True):
            out[i] = v
        return 0


class RoleEmbedder:
    """A bulk embedder (a pooled fleet, a single client) with a collection's
    role fields applied around it (#1061): the role prefix on what is sent and
    the output dimension on what comes back; a query call with a query extra
    body is refused (``_check_query_body``). No batching of its own — the wrapped embedder keeps its fan-out —
    and no normalisation (the offline tools have never applied the input
    policy; see ``IngestTarget.role_embedder``). Built only when the
    collection sets something, so an embedder for any other collection is
    the one it always was."""

    role_aware = True

    def __init__(self, base: Any, policy: EmbedInputPolicy) -> None:
        self._base = base
        self.input_policy = policy

    @property
    def base(self) -> Any:
        return self._base

    def _check_query_body(self, role: str) -> None:
        """The policy carries no client extra body (``IngestTarget.role_policy``
        builds it with ``{}``), so a query call's merged body would REPLACE the
        wrapped client's own instead of merging over it. The offline tools only
        embed passages; a query call with a query extra body is refused rather
        than sent with the client's extra body dropped."""
        if check_role(role) == "query" and self.input_policy.query_extra_body:
            raise ValueError(
                "RoleEmbedder cannot embed in the query role with an "
                "embedding_query_extra_body: it would replace the wrapped client's "
                "extra body instead of merging over it (the offline tools embed "
                "passages only)"
            )

    async def embed(self, texts: list[str], *, role: str) -> list[list[float]]:
        self._check_query_body(role)
        sent = self.input_policy.prepared(texts, role)
        vecs = await self._base.embed(sent)
        return self.input_policy.finish(vecs)

    async def embed_isolated(
        self, texts: list[str], *, role: str
    ) -> tuple[list[list[float] | None], int]:
        """``embed_isolated`` of the wrapped embedder, or a plain ``embed``
        (nothing quarantined) when it has none — what every caller does with
        an embedder that cannot isolate."""
        self._check_query_body(role)
        isolated = getattr(self._base, "embed_isolated", None)
        if isolated is None:
            return list(await self.embed(texts, role=role)), 0
        vecs, quarantined = await isolated(self.input_policy.prepared(texts, role))
        n = self.input_policy.output_dim
        if n:
            vecs = [None if v is None else self.input_policy.finish([v])[0] for v in vecs]
        return vecs, quarantined


async def embed_as(embedder: Any, texts: list[str], *, role: str) -> list[list[float]]:
    """``embedder.embed(texts)`` in ``role`` (``query`` | ``passage``).

    Every call site states its role (#1061). A role-aware embedder (the API's
    :class:`BatchingEmbedder`, which carries a collection's prefixes, query
    extra body and output dimension) gets it; a plain one (a bare client, a
    test double) has no policy to apply and is called as before. A plain one
    whose ``input_policy`` DOES carry role fields is refused
    (:func:`_refuse_dropped_roles`): calling it would silently drop them."""
    check_role(role)
    if getattr(embedder, "role_aware", False):
        return await embedder.embed(texts, role=role)
    _refuse_dropped_roles(embedder)
    return await embedder.embed(texts)


async def embed_isolated_as(
    embedder: Any, texts: list[str], *, role: str
) -> tuple[list[list[float] | None], int]:
    """``embedder.embed_isolated(texts)`` in ``role``; see :func:`embed_as`."""
    check_role(role)
    if getattr(embedder, "role_aware", False):
        return await embedder.embed_isolated(texts, role=role)
    _refuse_dropped_roles(embedder)
    return await embedder.embed_isolated(texts)


def _refuse_dropped_roles(embedder: Any) -> None:
    """Raise when a NOT role-aware ``embedder`` carries an ``input_policy``
    with role fields (#1061): it cannot apply them, and calling it anyway
    would embed without the prefix / at the full dimension, with no error."""
    policy = getattr(embedder, "input_policy", None)
    fields = policy.role_fields() if isinstance(policy, EmbedInputPolicy) else {}
    if fields:
        raise TypeError(
            f"{type(embedder).__name__} carries role-aware embedding fields "
            f"({', '.join(sorted(fields))}) but does not take a role; wrap it in a "
            "role-aware embedder (BatchingEmbedder / RoleEmbedder) instead of "
            "dropping them"
        )


def make_embedder(
    api: str,
    http: httpx.AsyncClient,
    base_url: str,
    model: str | None = None,
    api_key: str | None = None,
    extra_body: dict[str, Any] | None = None,
):
    """Construct an embedder by name. Returns either a SidecarEmbedder
    or an OpenAIEmbedder. Raises ValueError on bad inputs — including a
    non-empty ``extra_body`` for the sidecar, which has nowhere to send it."""
    if api == "sidecar":
        if extra_body:
            raise ValueError(
                "embedding api 'sidecar' cannot send an extra request body "
                "(embedding_extra_body); use api 'openai' or an empty extra body"
            )
        return SidecarEmbedder(base_url, http=http)
    if api == "openai":
        if not model:
            raise ValueError(
                "embedding api 'openai' requires --embedding-model "
                "(e.g. Salesforce/SFR-Embedding-Mistral for vLLM)"
            )
        return OpenAIEmbedder(base_url, model, http=http, api_key=api_key,
                              extra_body=extra_body)
    raise ValueError(f"unknown embedding api: {api!r} (use 'sidecar' or 'openai')")
