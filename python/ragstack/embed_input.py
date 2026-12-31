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

**Inheritance follows the embedding backend.** A collection spec inherits the
tenant's four values only when it embeds with the tenant's backend: the same
effective ``embedding_api`` AND the same effective ``embedding_model`` (an
empty spec value means the tenant's). A spec on another api or model gets the
defaults (``{}`` / ``[]`` / ``0`` / ``warn``) for every field it does not set
itself — the tenant's extra fields are a contract with the tenant's service,
not with whatever another collection talks to.

**The sidecar cannot carry an extra body.** A spec that explicitly sets one
with ``embedding_api: "sidecar"`` is invalid. A tenant on
``EMBEDDING_API=sidecar`` with ``EMBEDDING_EXTRA_BODY`` set does NOT fail to
boot: the value is ignored (one ERROR at startup) and the effective extra body
is ``{}`` — which is what ``GET /v1/config`` and the collection listing show.

**Role-aware embedding (#1061).** Every embed call states a role, ``query``
or ``passage`` (:data:`ROLES`). Four per-collection fields ride on the same
policy: ``embedding_query_prefix`` / ``embedding_passage_prefix`` (prepended
to the text sent, after normalisation; the length guard counts them),
``embedding_query_extra_body`` (merged over the extra body for query calls
only) and ``embedding_output_dim`` (the returned vector cut to n components
and re-normalised). Unlike the three knobs above they are IDENTITY — they
change the vectors — so a spec never inherits them at run time
(:func:`resolve_policy`), they enter ``spec_hash`` when set
(:func:`role_identity`), and the create route records the tenant default it
resolved.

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
#: Upper bound of ``embedding_max_input_chars`` (tenant setting, spec field,
#: create request): the largest signed 32-bit integer, so the value fits the
#: registry's INTEGER column on postgres (int4) and sqlite without overflow.
MAX_INPUT_CHARS_LIMIT = 2_147_483_647
#: The reason code of a refused over-long input (HTTP 400 body ``reason``, and
#: the prefix of the ``degraded`` notice under ``warn``).
INPUT_TOO_LONG_REASON = "embedding_input_too_long"


#: The two roles an embed call is made in. Every call site states one:
#: ``query`` (a caller's question, at query/retrieve time) or ``passage`` (a
#: chunk's text, at ingest — and the sentence buffers a semantic chunker
#: embeds to place its breakpoints).
ROLES: tuple[str, ...] = ("query", "passage")
#: Cap on ``embedding_query_prefix`` / ``embedding_passage_prefix``, characters.
PREFIX_MAX_CHARS = 2000


class EmbeddingDimensionError(RuntimeError):
    """The embedding service answered a vector shorter than the collection's
    ``embedding_output_dim``. Never padded: the API answers 502."""

    def __init__(self, got: int, want: int) -> None:
        self.got = got
        self.want = want
        super().__init__(
            f"the embedding service returned a {got}-dimensional vector; this "
            f"collection keeps the first {want} components (embedding_output_dim), "
            "so the answer is too short. Check the collection's embedding model."
        )


def check_role(role: str) -> str:
    """``role`` if it is one of :data:`ROLES`; anything else is a programming
    error at the call site (there is no default role)."""
    if role not in ROLES:
        raise ValueError(f"embed role {role!r} is not one of {'|'.join(ROLES)}")
    return role


#: Control characters a role prefix may carry: tab and newline only. The
#: newline is load-bearing — instruction-style query prefixes put the query on
#: its own line (SFR / E5-Mistral: ``Instruct: <task>\nQuery: ``). Every other
#: C0 control (U+0000–U+001F) and DEL (U+007F) is refused: a NUL or a carriage
#: return in a prefix is never intended and is invisible in every listing.
PREFIX_ALLOWED_CONTROLS = frozenset("\t\n")


def validate_prefix(value: Any, name: str = "embedding prefix") -> str:
    """A role prefix as a string of at most :data:`PREFIX_MAX_CHARS`
    characters with no control character but tab and newline
    (:data:`PREFIX_ALLOWED_CONTROLS`); ``None`` = empty. Sent verbatim: no
    stripping."""
    if value is None:
        return ""
    if not isinstance(value, str):
        raise ValueError(f"{name} must be a string, got {type(value).__name__}")
    if len(value) > PREFIX_MAX_CHARS:
        raise ValueError(
            f"{name} is {len(value)} characters; the cap is {PREFIX_MAX_CHARS}"
        )
    for i, ch in enumerate(value):
        if (ch < "\x20" or ch == "\x7f") and ch not in PREFIX_ALLOWED_CONTROLS:
            raise ValueError(
                f"{name} contains the control character U+{ord(ch):04X} at position "
                f"{i}; only tab and newline are allowed"
            )
    return value


def decode_prefix_setting(value: Any) -> Any:
    """A tenant prefix setting as read from the environment. An env file
    cannot carry surrounding whitespace in a plain value (sh and systemd's
    EnvironmentFile= both drop it, and ``query: `` needs its trailing space),
    so a value written as a JSON string — ``EMBEDDING_QUERY_PREFIX='"query: "'``
    — is decoded; anything else is taken as it is."""
    if isinstance(value, str) and len(value) >= 2 and value[0] == value[-1] == '"':
        try:
            decoded = json.loads(value)
        except json.JSONDecodeError as e:
            raise ValueError(f"embedding prefix is not a valid JSON string: {e}") from None
        if not isinstance(decoded, str):  # pragma: no cover - "…" always decodes to str
            raise ValueError("embedding prefix must be a string")
        return decoded
    return value


def validate_output_dim(value: Any, model_dim: int | None = None) -> int:
    """``embedding_output_dim`` as an int in ``1..model_dim``."""
    if isinstance(value, bool) or not isinstance(value, int):
        raise ValueError(
            f"embedding_output_dim must be an integer, got {type(value).__name__}"
        )
    if value < 1:
        raise ValueError(f"embedding_output_dim must be at least 1; got {value}")
    if model_dim is not None and value > model_dim:
        raise ValueError(
            f"embedding_output_dim {value} is larger than the embedding model's "
            f"dimension {model_dim} (embedding_model_dim); it can only keep the first "
            "n <= model dim components"
        )
    return value


def slice_and_normalize(vector: list[float], n: int) -> list[float]:
    """The first ``n`` components of ``vector`` scaled to unit length. A vector
    shorter than ``n`` is :class:`EmbeddingDimensionError`, never padded; an
    all-zero head stays zero (no division by zero)."""
    if len(vector) < n:
        raise EmbeddingDimensionError(len(vector), n)
    head = [float(x) for x in vector[:n]]
    norm = math.sqrt(sum(x * x for x in head))
    if norm == 0.0:
        return head
    return [x / norm for x in head]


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


def extra_body_size(body: dict[str, Any] | None) -> int:
    """The size the 4 KiB cap is measured on: UTF-8 bytes of compact JSON with
    ``ensure_ascii=False`` — the same measure the ctl rule takes in Go
    (``json.Encoder`` with HTML escaping off), so the two agree on the cap."""
    return len(json.dumps(body or {}, separators=(",", ":"), ensure_ascii=False,
                          allow_nan=False).encode("utf-8"))


def credential_paths(obj: Any, path: str = "") -> list[str]:
    """Paths of credential-like keys anywhere in ``obj``. Unlike the glossary's
    walker there is NO exemption for keys under a ``properties`` object: an
    embedding extra body is not a JSON schema."""
    from ragstack.ingestion.symbol_glossary_llm import _secret_like

    out: list[str] = []
    if isinstance(obj, dict):
        for k, v in obj.items():
            here = f"{path}.{k}" if path else str(k)
            if _secret_like(str(k)):
                out.append(here)
            out += credential_paths(v, here)
    elif isinstance(obj, list):
        for i, v in enumerate(obj):
            out += credential_paths(v, f"{path}[{i}]")
    return out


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
    secret = credential_paths(value)
    if secret:
        raise ValueError(
            f"embedding_extra_body may not carry credential-like keys {sorted(secret)}: "
            "it is shown by GET /v1/config and the collection listing"
        )
    size = extra_body_size(value)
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
    """The effective extra body, normalisation, length guard, role prefixes and
    output dimension of one embedding backend (a tenant's default, or one
    collection's).

    Order of operations for one text (#1061): normalise → length guard on the
    text INCLUDING the role's prefix → prefix → send; the returned vector is
    then cut to ``output_dim`` components and re-normalised (0 = off)."""

    extra_body: dict[str, Any] = field(default_factory=dict)
    normalize: tuple[str, ...] = ()
    max_chars: int = 0
    overflow: str = "warn"
    query_prefix: str = ""
    passage_prefix: str = ""
    #: Merged over ``extra_body`` for ``query`` calls only; ``None`` = none.
    query_extra_body: dict[str, Any] | None = None
    output_dim: int = 0

    def prefix(self, role: str) -> str:
        return self.query_prefix if check_role(role) == "query" else self.passage_prefix

    def normalized(self, texts: list[str]) -> list[str]:
        """``texts`` as normalised for the embedder (no prefix). The same list
        object when no op is configured (byte-for-byte today's behaviour)."""
        if not self.normalize:
            return texts
        return [normalize_text(t, self.normalize) for t in texts]

    def prepared(self, texts: list[str], role: str) -> list[str]:
        """``texts`` exactly as sent for ``role``: normalised, then prefixed.
        The same list object when neither applies."""
        texts = self.normalized(texts)
        prefix = self.prefix(role)
        if not prefix:
            return texts
        return [prefix + t for t in texts]

    def body_for(self, role: str) -> dict[str, Any] | None:
        """The extra body a ``role`` call sends when it differs from the
        client's own (``extra_body``), else ``None`` (send the client's)."""
        if check_role(role) == "query" and self.query_extra_body:
            return {**self.extra_body, **self.query_extra_body}
        return None

    def measure(self, text: str, role: str) -> int:
        """The guard's length of ``text`` AFTER normalisation, counting the
        ``role`` prefix (it is part of what the embedder receives)."""
        body = normalize_text(text, self.normalize) if self.normalize else text
        return count_chars(self.prefix(role)) + count_chars(body)

    def over_limit(self, text: str, role: str) -> int | None:
        """The measured length when the guard is on and ``text`` exceeds it."""
        if self.max_chars <= 0:
            check_role(role)
            return None
        n = self.measure(text, role)
        return n if n > self.max_chars else None

    def finish(self, vectors: list[list[float]]) -> list[list[float]]:
        """The vectors as stored/searched: cut to ``output_dim`` and
        re-normalised when it is set; unchanged (the same list) otherwise."""
        if not self.output_dim:
            return vectors
        return [slice_and_normalize(v, self.output_dim) for v in vectors]

    def role_fields(self) -> dict[str, Any]:
        """The role fields (#1061) this policy applies, set ones only — what
        a provenance manifest records and :func:`role_identity` hashes."""
        return set_role_fields({
            "embedding_query_prefix": self.query_prefix,
            "embedding_passage_prefix": self.passage_prefix,
            "embedding_query_extra_body": self.query_extra_body,
            "embedding_output_dim": self.output_dim or None,
        })

    def signature(self) -> tuple[Any, ...]:
        """Identity part for embedder cache keys and backend signatures."""
        return (
            canonical_extra_body(self.extra_body),
            ",".join(self.normalize),
            int(self.max_chars),
            self.overflow,
            self.query_prefix,
            self.passage_prefix,
            canonical_extra_body(self.query_extra_body),
            int(self.output_dim),
        )


_DEFAULTS: dict[str, Any] = {
    "embedding_extra_body": {},
    "embedding_input_normalize": [],
    "embedding_max_input_chars": 0,
    "embedding_input_overflow": "warn",
}


def inherits_tenant_policy(settings: Any, spec: Any) -> bool:
    """Does ``spec`` embed with the tenant's backend — same effective
    ``embedding_api`` and ``embedding_model`` (an empty spec value = the
    tenant's)? Only then does it inherit the tenant's policy values."""
    if spec is None:
        return True
    api = getattr(spec, "embedding_api", "") or settings.embedding_api
    model = getattr(spec, "embedding_model", "") or settings.embedding_model
    return api == settings.embedding_api and model == settings.embedding_model


def effective_api(settings: Any, spec: Any = None) -> str:
    return (getattr(spec, "embedding_api", "") if spec is not None else "") or settings.embedding_api


def resolve_policy(settings: Any, spec: Any = None) -> EmbedInputPolicy:
    """The effective policy of the tenant (``spec=None``) or of one spec.

    Each spec field that is set (not ``None``) wins; it REPLACES the tenant's
    value (no deep merge). An unset field inherits the tenant setting only when
    the spec embeds with the tenant's backend (:func:`inherits_tenant_policy`),
    else it is the default. With an effective ``sidecar`` api the extra body
    is always ``{}``: the sidecar cannot carry one (a spec that sets one is
    refused at validation; a tenant setting is ignored with an ERROR at
    startup, see ``deps.warn_ignored_sidecar_extra_body``)."""
    inherit = inherits_tenant_policy(settings, spec)

    def pick(name: str) -> Any:
        value = getattr(spec, name, None) if spec is not None else None
        if value is not None:
            return value
        return getattr(settings, name) if inherit else _DEFAULTS[name]

    extra = dict(pick("embedding_extra_body") or {})
    # The role fields (#1061) are collection IDENTITY (they change the
    # vectors and enter spec_hash), so a spec never inherits them at run time:
    # POST /v1/collections resolves the tenant's defaults into the spec it
    # records (resolve_role_fields), and a spec field left None means none —
    # a later change of the tenant setting cannot change an existing
    # collection's vectors. The tenant's own values apply to spec=None (the
    # settings-derived default collection) only.
    if spec is None:
        role = tenant_role_fields(settings)
    else:
        role = spec_role_fields(spec)
    query_extra = role["embedding_query_extra_body"]
    if effective_api(settings, spec) == "sidecar":
        extra = {}
        query_extra = None
    return EmbedInputPolicy(
        extra_body=extra,
        normalize=tuple(validate_normalize(pick("embedding_input_normalize") or [])),
        max_chars=int(pick("embedding_max_input_chars") or 0),
        overflow=str(pick("embedding_input_overflow") or "warn"),
        query_prefix=role["embedding_query_prefix"] or "",
        passage_prefix=role["embedding_passage_prefix"] or "",
        query_extra_body=dict(query_extra) if query_extra else None,
        output_dim=int(role["embedding_output_dim"] or 0),
    )


#: The per-collection fields that make an embedding role-aware (#1061), in
#: the order :func:`role_identity` renders them. All four change the vectors,
#: so all four are collection identity.
ROLE_FIELDS: tuple[str, ...] = (
    "embedding_query_prefix",
    "embedding_passage_prefix",
    "embedding_query_extra_body",
    "embedding_output_dim",
)


def spec_role_fields(spec: Any) -> dict[str, Any]:
    """A spec's four role fields as recorded (``None`` for unset; getattr: a
    duck-typed spec stand-in that predates them has none)."""
    return {name: getattr(spec, name, None) for name in ROLE_FIELDS}


def tenant_role_fields(settings: Any) -> dict[str, Any]:
    """The tenant's defaults for the role fields (there is no tenant-level
    output dimension: it is per collection only)."""
    return {
        "embedding_query_prefix": getattr(settings, "embedding_query_prefix", "") or "",
        "embedding_passage_prefix": getattr(settings, "embedding_passage_prefix", "") or "",
        "embedding_query_extra_body":
            dict(getattr(settings, "embedding_query_extra_body", None) or {}) or None,
        "embedding_output_dim": None,
    }


def set_role_fields(fields: dict[str, Any] | None) -> dict[str, Any]:
    """The role fields of ``fields`` that are SET: an empty prefix or ``{}``
    counts as unset (it sends the same request as no value)."""
    out: dict[str, Any] = {}
    for name in ROLE_FIELDS:
        value = (fields or {}).get(name)
        if value is None or value == "" or value == {}:
            continue
        out[name] = value
    return out


def role_identity(fields: dict[str, Any] | None) -> str:
    """The canonical identity string of the role fields: ``""`` when none is
    set (:func:`set_role_fields`), so a collection that sets none of them
    hashes and is named exactly as before the fields existed. Otherwise
    compact, key-sorted JSON of the fields that ARE set."""
    out = set_role_fields(fields)
    if not out:
        return ""
    return json.dumps(out, sort_keys=True, separators=(",", ":"), ensure_ascii=False,
                      allow_nan=False)
