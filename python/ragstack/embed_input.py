"""What the API sends to the embedder, and what it checks first.

Three generic, off-by-default knobs about the TEXT and the REQUEST an embedding
call carries — settable per tenant (``Settings``) and per collection
(``CollectionSpec``, absent = inherit):

``embedding_extra_body`` (``EMBEDDING_EXTRA_BODY``)
    Extra JSON fields merged into an OpenAI-style ``/v1/embeddings`` request
    body. ragstack does not know what they mean; ``model`` and ``input`` always
    win and may not be set here. A spec's object REPLACES the tenant's (no deep
    merge); ``{}`` on a spec sends none.
``embedding_input_normalize`` (``EMBEDDING_INPUT_NORMALIZE``)
    Ops applied to the text SENT to the embedder only — never to stored chunk
    content, the BM25 text, or anything returned to a caller. Always applied in
    the fixed order :data:`NORMALIZE_OPS` (``strip_whitespace`` then
    ``uppercase``), whatever order the setting lists them in.
``embedding_max_input_chars`` / ``embedding_input_overflow``
    The length guard: an input whose NORMALISED text has more than N
    non-whitespace characters is either refused (``refuse``) or let through
    with a notice (``warn``: ragstack never cuts; the embedding service does).
    0 = off.

The three travel together as an :class:`EmbedInputPolicy`, which the API's
embedder (``BatchingEmbedder.input_policy``) carries, so every construction
site that builds an embedder for a collection carries the collection's policy
with it, and the routes and the ingest pipeline read it from there.
"""
from __future__ import annotations

import json
import math
from collections.abc import Iterable
from dataclasses import dataclass, field
from typing import Any

#: Normalisation ops, in the ORDER they are applied.
NORMALIZE_OPS: tuple[str, ...] = ("strip_whitespace", "uppercase")
#: ``embedding_input_overflow`` values.
OVERFLOW_MODES: tuple[str, ...] = ("warn", "refuse")
#: Keys an extra body may not set: the client sets them itself.
RESERVED_BODY_KEYS: frozenset[str] = frozenset({"model", "input"})
#: Cap on the canonical (compact, key-sorted) JSON of an extra body, bytes.
EXTRA_BODY_MAX_BYTES = 4096
#: The reason code of a refused over-long input (HTTP 400 body ``reason``, and
#: the prefix of the ``degraded`` notice under ``warn``).
INPUT_TOO_LONG_REASON = "embedding_input_too_long"


class EmbeddingInputTooLong(ValueError):
    """A caller's query is over the embedder's input limit under ``refuse``.

    The API answers 400 with ``reason: embedding_input_too_long``."""

    def __init__(self, chars: int, limit: int, collection: str = "") -> None:
        self.chars = chars
        self.limit = limit
        self.collection = collection
        where = f" (collection {collection!r})" if collection else ""
        super().__init__(
            f"{INPUT_TOO_LONG_REASON}: the query has {chars} non-whitespace characters; "
            f"the embedding input limit{where} is {limit} "
            "(EMBEDDING_MAX_INPUT_CHARS, overflow=refuse). Shorten the query."
        )


def _check_json_value(value: Any, path: str) -> None:
    """JSON scalars, lists and objects only; no NaN/inf; string keys."""
    if value is None or isinstance(value, (bool, str, int)):
        return
    if isinstance(value, float):
        if not math.isfinite(value):
            raise ValueError(f"embedding_extra_body: {path} is not a finite number")
        return
    if isinstance(value, list):
        for i, v in enumerate(value):
            _check_json_value(v, f"{path}[{i}]")
        return
    if isinstance(value, dict):
        for k, v in value.items():
            if not isinstance(k, str):
                raise ValueError(f"embedding_extra_body: {path} has a non-string key")
            _check_json_value(v, f"{path}.{k}")
        return
    raise ValueError(f"embedding_extra_body: {path} is not a JSON value ({type(value).__name__})")


def canonical_extra_body(body: dict[str, Any] | None) -> str:
    """Compact, key-sorted JSON — the identity form (cache keys, signatures)."""
    return json.dumps(body or {}, sort_keys=True, separators=(",", ":"), allow_nan=False)


def validate_extra_body(value: Any) -> dict[str, Any]:
    """An extra body as a validated dict. A string is parsed as JSON (empty =
    ``{}``). Refuses: a non-object, the reserved keys ``model``/``input``,
    non-JSON values, NaN/inf, credential-like keys (the value is shown by
    ``GET /v1/config`` and the collection listing, so it must never carry a
    key — the ``glossary_llm_extra_body`` rule), and more than
    :data:`EXTRA_BODY_MAX_BYTES` of canonical JSON."""
    if value is None:
        return {}
    if isinstance(value, (bytes, bytearray)):
        value = value.decode()
    if isinstance(value, str):
        text = value.strip()
        if not text:
            return {}
        try:
            value = json.loads(text)
        except json.JSONDecodeError as e:
            raise ValueError(f"embedding_extra_body is not valid JSON: {e}") from None
    if not isinstance(value, dict):
        raise ValueError(
            f"embedding_extra_body must be a JSON object, got {type(value).__name__}"
        )
    reserved = sorted(RESERVED_BODY_KEYS & set(value))
    if reserved:
        raise ValueError(
            f"embedding_extra_body may not set {reserved}: the embedding client sets "
            "`model` and `input` itself"
        )
    _check_json_value(value, "$")
    from ragstack.ingestion.symbol_glossary_llm import _secret_paths

    secret = _secret_paths(value)
    if secret:
        raise ValueError(
            f"embedding_extra_body may not carry credential-like keys {sorted(secret)}: "
            "it is shown by GET /v1/config and the collection listing"
        )
    size = len(canonical_extra_body(value).encode())
    if size > EXTRA_BODY_MAX_BYTES:
        raise ValueError(
            f"embedding_extra_body is {size} bytes of JSON; the cap is {EXTRA_BODY_MAX_BYTES}"
        )
    return dict(value)


def validate_normalize(value: Any) -> list[str]:
    """Normalisation ops as a canonical list (deduplicated, in application
    order). Accepts a list, a JSON array string or a comma-separated string;
    empty = none. An unknown op is an error."""
    if value is None:
        return []
    if isinstance(value, str):
        text = value.strip()
        if not text:
            return []
        if text.startswith("["):
            try:
                value = json.loads(text)
            except json.JSONDecodeError as e:
                raise ValueError(f"embedding_input_normalize is not valid JSON: {e}") from None
        else:
            value = [item.strip() for item in text.split(",") if item.strip()]
    if not isinstance(value, (list, tuple)):
        raise ValueError("embedding_input_normalize must be a list of ops")
    ops: set[str] = set()
    for op in value:
        if not isinstance(op, str) or op.strip() not in NORMALIZE_OPS:
            raise ValueError(
                f"embedding_input_normalize: {op!r} is not one of {'|'.join(NORMALIZE_OPS)}"
            )
        ops.add(op.strip())
    return [op for op in NORMALIZE_OPS if op in ops]


def validate_overflow(value: Any) -> str:
    text = str(value).strip().lower()
    if text not in OVERFLOW_MODES:
        raise ValueError(
            f"embedding_input_overflow {value!r} is not one of {'|'.join(OVERFLOW_MODES)}"
        )
    return text


def normalize_text(text: str, ops: Iterable[str]) -> str:
    """``text`` under ``ops``, applied in :data:`NORMALIZE_OPS` order.
    ``strip_whitespace`` removes EVERY whitespace character, not just the ends."""
    ops = set(ops)
    if "strip_whitespace" in ops:
        text = "".join(text.split())
    if "uppercase" in ops:
        text = text.upper()
    return text


def count_chars(text: str) -> int:
    """The guard's length: non-whitespace characters."""
    return sum(1 for ch in text if not ch.isspace())


@dataclass(frozen=True)
class EmbedInputPolicy:
    """The effective extra body, normalisation and length guard of one
    embedding backend (a tenant's default, or one collection's)."""

    extra_body: dict[str, Any] = field(default_factory=dict)
    normalize: tuple[str, ...] = ()
    max_chars: int = 0
    overflow: str = "warn"

    def normalized(self, texts: list[str]) -> list[str]:
        """``texts`` as the embedder receives them. The same list object when
        no op is configured (byte-for-byte today's behaviour)."""
        if not self.normalize:
            return texts
        return [normalize_text(t, self.normalize) for t in texts]

    def measure(self, text: str) -> int:
        """The guard's length of ``text`` AFTER normalisation."""
        return count_chars(normalize_text(text, self.normalize) if self.normalize else text)

    def over_limit(self, text: str) -> int | None:
        """The measured length when the guard is on and ``text`` exceeds it."""
        if self.max_chars <= 0:
            return None
        n = self.measure(text)
        return n if n > self.max_chars else None

    def signature(self) -> tuple[str, str, int, str]:
        """Identity part for embedder cache keys and backend signatures."""
        return (
            canonical_extra_body(self.extra_body),
            ",".join(self.normalize),
            int(self.max_chars),
            self.overflow,
        )


def resolve_policy(settings: Any, spec: Any = None) -> EmbedInputPolicy:
    """The effective policy: each of the spec's fields when set (not ``None``),
    else the tenant setting. A spec's extra body / ops REPLACE the tenant's."""

    def pick(name: str) -> Any:
        value = getattr(spec, name, None) if spec is not None else None
        return getattr(settings, name) if value is None else value

    return EmbedInputPolicy(
        extra_body=dict(pick("embedding_extra_body") or {}),
        normalize=tuple(validate_normalize(pick("embedding_input_normalize") or [])),
        max_chars=int(pick("embedding_max_input_chars") or 0),
        overflow=str(pick("embedding_input_overflow") or "warn"),
    )


def refuse_sidecar_extra_body(api: str, policy: EmbedInputPolicy, where: str) -> None:
    """``embedding_api == "sidecar"`` cannot carry an extra body (the sidecar's
    ``/embed`` is not an OpenAI-style request): refuse rather than drop it."""
    if api == "sidecar" and policy.extra_body:
        raise ValueError(
            f"{where}: embedding_api 'sidecar' cannot send embedding_extra_body "
            f"{canonical_extra_body(policy.extra_body)} — the sidecar's /embed has no "
            "such fields. Use embedding_api 'openai' or set the extra body to {}."
        )
