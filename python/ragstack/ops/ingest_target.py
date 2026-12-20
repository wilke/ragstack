"""Resolve a bulk ingest's target through the collection registry (#263).

The bulk writers exist because routing millions of chunks through the API would
defeat the point. But they have been choosing their *physical* store name
themselves, and that is a different thing entirely — it produces a Qdrant
collection and an ES index that:

* no registry entry names, so they are invisible to ``GET /v1/collections``, to
  the per-tenant cap, and to :mod:`ragstack.ops.store_inventory`;
* no owner row governs, so they can never be listed, shared or revoked
  (ADR-0004); and
* worst, **have no provenance manifest** — and
  ``check_ingest_build_spec`` early-returns when ``read_manifest()`` is ``None``
  ("no manifest yet — nothing to contradict"). So the ADR-0002 409 guard is
  permanently disarmed for every subsequent API ingest into that store, which is
  the exact failure ADR-0002 was written to prevent: same model, 256/32 vs
  512/64, silent interleave, slow quality decay.

The decision (ADR-0005 decision 6, recorded on #263) is that **the bulk data path
stays direct to the stores; only the registration moves**. A bulk writer takes a
``--collection-id`` that already exists in the registry and refuses an
unregistered one, optionally creating it through the API first so the spec, the
cap and the owner row all come from the normal path.

Everything physical then comes from the registry entry rather than the command
line: the vector collection, its Qdrant instance (a routed collection lives
elsewhere), the ES index, and that index's Elasticsearch cluster (a routed index
likewise lives elsewhere). The CLI's own build parameters are *checked* against
the entry, never used to name anything.

WHICH registry (#563). All of the above presumes the process knows where the
registry is, and on the GoWe ingest plane it did not: the worker read
``COLLECTION_STORE_*`` from its own environment, which ``gowe-worker`` is given
once per worker GROUP — so one group served exactly one tenant, and a shared
group pointed at the wrong tenant's registry failed every task after the extract
stage had already run. :func:`registry_settings` adds the missing piece as a
NAME (``--registry hackathon``) resolved against per-registry environment
variables, so one worker can serve many tenants. A name and never coordinates:
a GoWe submission's ``submitted_inputs`` is an immutable, UI-rendered,
plaintext-stored snapshot, so a DSN placed there would be permanent. See
``docs/adr/0009-registry-selection-for-bulk-workers.md``.
"""
from __future__ import annotations

import asyncio
import json
import logging
import os
import re
from dataclasses import dataclass
from typing import Any

log = logging.getLogger(__name__)


class TargetError(RuntimeError):
    """An ingest target that must not be written to. Message is operator-facing."""


@dataclass(frozen=True)
class IngestTarget:
    """Where a bulk ingest may write, resolved from one registry entry."""

    collection_id: str
    spec: Any  # CollectionSpec
    qdrant_url: str
    collection: str  # physical vector store name — from the spec, not the CLI
    es_index: str
    # The cluster serving `es_index`, resolved the same way `qdrant_url` resolves
    # the instance serving `collection`: a route wins over the command line, and
    # otherwise the command line wins over the ambient setting. Defaulted so a
    # caller that constructs a target positionally (tests, older callers) is
    # unchanged; `target_from_spec` always fills it.
    es_url: str = ""
    # #1059: the vector storage type a loader creates `collection` with when it
    # does not exist yet, and the type its mismatch warning compares against —
    # the registry entry's recorded `vector_datatype`, else float32 for an
    # entry that records none (a row from before the field: every such
    # collection was created float32; config.LEGACY_VECTOR_DATATYPE). Never the
    # process's QDRANT_VECTOR_DATATYPE. The registry value is what makes a
    # GoWe worker, whose env carries no tenant settings, re-create an evicted
    # collection or first-create a new one with the right type. Never changes
    # an existing collection. Defaulted for the same reason as `es_url`;
    # float32 because a target without a recorded type is a legacy row.
    qdrant_vector_datatype: str = "float32"
    # Whether `qdrant_vector_datatype` is the entry's RECORDED type (True) or
    # only the process fallback (False: a NULL row). A loader hands it to
    # QdrantVectorStore, which then warns about a stored-type difference only
    # for a recorded type and logs INFO for a fallback.
    qdrant_vector_datatype_explicit: bool = False

    @property
    def model(self) -> str:
        return self.spec.embedding_model or ""

    @property
    def dim(self) -> int:
        """The embedding MODEL's dimension (what a probe of the service
        returns; what :meth:`check_build` compares)."""
        return int(self.spec.embedding_model_dim)

    @property
    def vector_dim(self) -> int:
        """The size of the vectors this collection STORES (#1061): its
        ``embedding_output_dim`` when set, else the model's dimension. What a
        loader creates the Qdrant collection with."""
        return int(getattr(self.spec, "embedding_output_dim", None) or self.dim)

    def role_policy(self) -> Any:
        """The entry's role fields (#1061) as an ``EmbedInputPolicy`` — the
        prefixes, the query extra body and the output dimension, read from the
        REGISTRY ENTRY, never from this process's environment — or ``None``
        when it sets none. Only those four: the bulk tools do not apply the
        rest of the input policy (the API refuses a GoWe ingest that would
        need it). ``extra_body`` stays ``{}`` — the wrapped client keeps its
        own — so the :class:`~ragstack.embedders.RoleEmbedder` built from this
        refuses a query call with a query extra body rather than replacing the
        client's body (the tools embed passages only)."""
        from ragstack.embed_input import EmbedInputPolicy, spec_role_fields

        role = spec_role_fields(self.spec)
        policy = EmbedInputPolicy(
            query_prefix=role["embedding_query_prefix"] or "",
            passage_prefix=role["embedding_passage_prefix"] or "",
            query_extra_body=dict(role["embedding_query_extra_body"] or {}) or None,
            output_dim=int(role["embedding_output_dim"] or 0),
        )
        return policy if policy.role_fields() else None

    def role_embedder(self, embedder: Any) -> Any:
        """``embedder`` with the entry's role fields applied (a
        :class:`~ragstack.embedders.RoleEmbedder`), or ``embedder`` itself when
        the entry sets none — byte-for-byte what the tool did before."""
        policy = self.role_policy()
        if policy is None:
            return embedder
        from ragstack.embedders import RoleEmbedder

        return RoleEmbedder(embedder, policy)

    def applied_role_fields(self) -> dict[str, Any]:
        """What an embed step for this entry applies to PASSAGES (the passage
        prefix, the output dimension; set ones only) — recorded in an
        embedding file's header and checked by the load step."""
        policy = self.role_policy()
        if policy is None:
            return {}
        out: dict[str, Any] = {}
        if policy.passage_prefix:
            out["embedding_passage_prefix"] = policy.passage_prefix
        if policy.output_dim:
            out["embedding_output_dim"] = policy.output_dim
        return out

    def check_vector_dim(self, dim: int) -> None:
        """Refuse vectors of a size the entry does not store (a pre-embedded
        load). With no ``embedding_output_dim`` this is :meth:`check_build`'s
        ``embedding_dim`` comparison; with one, the vectors must already be cut
        to it — a loader applies nothing (#1061)."""
        out_dim = getattr(self.spec, "embedding_output_dim", None)
        if not out_dim:
            self.check_build(dim=dim)
            return
        if int(dim) != int(out_dim):
            raise TargetError(
                f"refusing to load into collection {self.collection_id!r}: its vectors "
                f"are {out_dim}-dimensional (embedding_output_dim; the model's dimension "
                f"is {self.dim}), but these are {dim}-dimensional. A load applies "
                "nothing: embed for this collection (embed_shard.py --collection-id) "
                "so the vectors are cut and re-normalised, or load into a collection "
                f"of dimension {dim}."
            )

    def check_build(
        self,
        *,
        model: str | None = None,
        dim: int | None = None,
        chunk_method: str | None = None,
        chunk_size: int | None = None,
        chunk_overlap: int | None = None,
    ) -> None:
        """Refuse a write whose build spec differs from the registry entry's.

        This is ADR-0002's 409 guard, applied where the bulk path actually is.
        The API's version compares against the provenance manifest and gives up
        when there is none; here the registry entry is the record, and there is
        always one — that is the point of resolving through it.

        Unset on **either** side is not a mismatch, and the comparison is
        field-by-field rather than over the whole chunk descriptor. Both rules
        are load-bearing:

        * A script that never learns the chunker (it ingests pre-chunked JSON)
          must be prevented from contradicting the entry, not blocked by silence.
        * A registry entry that records nothing for a field cannot be
          contradicted by one — the same "nothing to contradict" rule
          ``check_ingest_build_spec`` applies to a missing manifest, at field
          granularity. This is what keeps a semantic corpus re-ingestable:
          ``asm-semantic`` records ``chunk_size=None`` because the semantic
          chunker does not use one, while argparse still hands us its ``512``
          default. Comparing whole descriptors made ``semantic//`` vs
          ``semantic/512/64`` a fatal difference and refused a legitimate
          rebuild of a production corpus.

        A value that both sides state, and state differently, is fatal.
        """
        diffs: list[str] = []

        def cmp(field: str, want: Any, got: Any) -> None:
            if got is None or got == "" or want is None or want == "":
                return
            if str(want) != str(got):
                diffs.append(f"{field}: registry={want!r} ingest={got!r}")

        cmp("embedding_model", self.spec.embedding_model, model)
        cmp("embedding_dim", self.spec.embedding_model_dim, dim)
        cmp("chunk_method", self.spec.chunk_method, chunk_method)
        cmp("chunk_size", self.spec.chunk_size, chunk_size)
        cmp("chunk_overlap", self.spec.chunk_overlap, chunk_overlap)
        if diffs:
            raise TargetError(
                f"refusing to ingest into collection {self.collection_id!r}: this "
                "ingest's build spec differs from the registry entry's, and mixing "
                "them inside one index produces retrievable, plausible-looking, "
                "wrong results (ADR-0002).\n  "
                + "\n  ".join(diffs)
                + f"\nEither match the entry, or create a new collection for this "
                f"spec instead of writing into {self.collection_id!r}."
            )

    def write_manifest(
        self,
        manifest_dir: str,
        *,
        embedding_api: str = "",
        embedding_endpoints: list[str] | None = None,
        corpus: str = "",
        chunk_count: int | None = None,
        enrichment: dict[str, Any] | None = None,
        limits: dict[str, Any] | None = None,
    ) -> str:
        """Record verified provenance for this store, arming ADR-0002's guard.
        ``enrichment`` is the manifest's hash-excluded step record (ADR-0011),
        e.g. the glossary file a load rendered from (#847). ``limits`` is the
        hash-excluded record of the limits the writing step applied, e.g. the
        load's ``chunk_cap`` (#849).

        Written from the **registry entry**, so a store built by the bulk path
        and one built by the API are described identically — and so a later API
        ingest has something to be refused by.
        """
        if not manifest_dir:
            return ""
        from ragstack.provenance import make_ingest_manifest, write_manifest

        manifest = make_ingest_manifest(
            collection=self.collection,
            model=self.spec.embedding_model or "",
            dim=self.dim,
            embedding_api=embedding_api or self.spec.embedding_api,
            embedding_endpoints=list(
                embedding_endpoints or self.spec.embedding_endpoints
            ),
            chunk_method=self.spec.chunk_method,
            chunk_size=self.spec.chunk_size,
            chunk_overlap=self.spec.chunk_overlap,
            chunk_params=self.spec.chunk_params,
            corpus=corpus,
            chunk_count=chunk_count,
            enrichment=enrichment,
            limits=limits,
            # #1061: the role fields are identity — in the manifest's hash.
            embedding=self.spec.role_fields() if hasattr(self.spec, "role_fields") else None,
        )
        write_manifest(manifest_dir, manifest)
        return manifest.spec_hash


# ---------------------------------------------------------------------------
# registry access
# ---------------------------------------------------------------------------


def _settings() -> Any:
    from ragstack.config import settings

    return settings


#: A registry NAME, as it travels on a workflow input (``registry: hackathon``).
#: It arrives from a submission and is used to BUILD AN ENVIRONMENT VARIABLE
#: NAME, so it is validated before any lookup rather than after: no path
#: separator, no ``=``, no shell metacharacter, no leading punctuation, nothing
#: empty.
#:
#: **Lowercase and underscore only, and that is load-bearing.** The name is
#: mapped to an env-var suffix by uppercasing, so a character set that also
#: admitted ``-``/``.``/uppercase would map ``dev``, ``Dev``, ``DEV``, ``a-b``,
#: ``a.b`` and ``a_b`` onto the SAME variables — two tenants whose names differ
#: only by case or punctuation would silently share one registry, which is the
#: very failure this module exists to prevent, reintroduced one level up.
#: Restricting the input makes the map injective at no cost: every registry has
#: exactly one spelling, and a second spelling is refused at validation instead
#: of colliding at lookup.
_REGISTRY_NAME_RE = re.compile(r"^[a-z0-9][a-z0-9_]{0,63}$")


def registry_env_suffix(name: str) -> str:
    """``hackathon`` -> ``HACKATHON``, the suffix of this registry's variables.

    Uppercasing is the whole transform, and because
    :data:`_REGISTRY_NAME_RE` admits only ``[a-z0-9_]`` the map is INJECTIVE:
    distinct valid names have distinct suffixes. The substitution below is a
    no-op for any name that passed validation and exists only so an unvalidated
    caller cannot produce a syntactically impossible variable name — it is not
    the collision-avoidance mechanism, the character set is.
    """
    return re.sub(r"[^A-Z0-9_]", "_", name.strip().upper())


def validate_registry_name(value: str) -> str:
    """Return a clean registry name, or raise ``ValueError`` saying why not.

    Split out from :func:`registry_settings` so ``Settings`` can reject a typo at
    config load (a ``ValueError`` is what pydantic turns into a readable
    ``ValidationError``) instead of letting it surface as a refused ingest after
    the extract stage has already run. An empty value is valid and means "no
    registry named".
    """
    name = (value or "").strip()
    if not name:
        return ""
    if not _REGISTRY_NAME_RE.match(name):
        raise ValueError(
            f"registry name {name!r} is invalid. Use lowercase letters, digits "
            "and '_' only, starting with a letter or digit, at most 64 "
            f"characters (e.g. 'hackathon', 'prod_eu') — the pattern is "
            f"{_REGISTRY_NAME_RE.pattern}. Uppercase, '-' and '.' are refused "
            "rather than folded, because the name becomes an environment "
            "variable SUFFIX by uppercasing: folding them would let 'dev' and "
            "'Dev', or 'a-b' and 'a_b', name the same registry while reading as "
            "two. The name selects a REGISTRY, never a path, a DSN or any other "
            "coordinate."
        )
    return name


def _registry_env_names(name: str) -> dict[str, str]:
    s = registry_env_suffix(name)
    return {
        "backend": f"COLLECTION_STORE_BACKEND_{s}",
        "path": f"COLLECTION_STORE_PATH_{s}",
        "dsn": f"COLLECTION_STORE_DSN_{s}",
        "file": f"COLLECTIONS_FILE_{s}",
        "inline": f"COLLECTIONS_JSON_{s}",
    }


class _RegistryView:
    """``settings`` as seen by one NAMED registry.

    Everything unrelated to the registry (``qdrant_url``, the routes table)
    delegates to the real settings object; every coordinate of *which registry*
    comes from the per-name environment and from nowhere else. That "nowhere
    else" is the whole point — see :func:`registry_settings`.
    """

    __slots__ = ("_base", "_over", "registry_name")

    def __init__(self, base: Any, name: str, over: dict[str, Any]) -> None:
        self._base = base
        self._over = over
        self.registry_name = name

    def __getattr__(self, item: str) -> Any:
        try:
            return self._over[item]
        except KeyError:
            return getattr(self._base, item)


def registry_settings(name: str, settings: Any | None = None) -> Any:
    """Resolve a registry NAME to the settings that read that registry.

    The bug this exists for (#563). A GoWe ingest submission carries nearly all
    of a tenant's physical state as visible workflow inputs — ``qdrant_url``,
    ``es_url``, ``collection``, ``embedding_url``, ``tenant`` — seeded per job by
    that tenant's API. The one piece that did not travel was the COLLECTION
    REGISTRY: the worker read it from its own process environment, set once per
    worker GROUP. So a group served exactly one tenant, and pointing the shared
    group at the dev tenant's sqlite registry made every ``hackathon`` ingest
    resolve against the wrong database and exit 2 *after* extract had already
    succeeded — every job dead half-done.

    A name, not coordinates, and emphatically not a credential: ``inputs`` and
    ``submitted_inputs`` on ``GET /api/v1/submissions/{id}`` are an immutable
    snapshot the UI renders and SQLite stores in plaintext, so a DSN placed there
    is permanent. The name selects a per-registry suffix
    (``COLLECTION_STORE_BACKEND_HACKATHON`` and friends); the DSN reaches the
    container through the worker's ``--secret-file``, which GoWe injects as
    container env and redacts from captured task output. When GoWe#260 (named
    secret references) lands, this env convention is swapped for a ``secret://``
    input and nothing else here changes.

    **An unconfigured name is fatal, and never falls back.** Falling back to the
    unsuffixed ``COLLECTION_STORE_*`` is precisely the outage: it is how a
    hackathon ingest silently consulted the dev tenant's registry. An empty name
    is the *other* contract — "no registry was named" — and gives back today's
    behaviour, the unsuffixed vars, byte for byte.
    """
    base = settings or _settings()
    # Validated BEFORE any lookup: the name builds an environment variable name
    # and arrives from a submission.
    try:
        name = validate_registry_name(name)
    except ValueError as e:
        raise TargetError(f"--registry: {e}") from None
    if not name:
        return base

    env = _registry_env_names(name)
    backend = (os.getenv(env["backend"], "") or "").strip().lower()
    over: dict[str, Any] = {
        "collection_store_backend": backend,
        # Blank every unsuffixed coordinate: a named registry inherits NOTHING.
        # `make_collection_store` falls back from `collection_store_dsn` to
        # `postgres_dsn`, and that fallback across tenants is the bug.
        "collection_store_path": "",
        "collection_store_dsn": "",
        "postgres_dsn": "",
        "collections_file": "",
        "collections_json": "",
    }

    def _refuse(why: str, looked: list[str]) -> TargetError:
        # Names only — never a value. A DSN read from a worker secret must not
        # be reachable through an error message.
        return TargetError(
            f"registry {name!r} {why}.\n"
            f"Looked for: {', '.join(looked)}\n"
            "Refusing to fall back to the unsuffixed COLLECTION_STORE_* "
            "variables: those name whichever tenant's registry this worker group "
            "was configured for, and resolving one tenant's collection against "
            "another tenant's registry is the failure this input exists to "
            "prevent (#563). Configure the registry on the worker (the DSN "
            "belongs in --secret-file, never in a workflow input), or drop "
            "--registry to use this process's own COLLECTION_STORE_* settings."
        )

    if not backend:
        raise _refuse(
            "is not configured on this worker", [env["backend"]]
        )
    if backend == "sqlite":
        path = (os.getenv(env["path"], "") or "").strip()
        if not path:
            raise _refuse(
                f"is configured as {backend!r} but names no database file",
                [env["backend"], env["path"]],
            )
        over["collection_store_path"] = path
    elif backend == "postgres":
        dsn = (os.getenv(env["dsn"], "") or "").strip()
        if not dsn:
            raise _refuse(
                f"is configured as {backend!r} but names no DSN",
                [env["backend"], env["dsn"]],
            )
        over["collection_store_dsn"] = dsn
        over["postgres_dsn"] = dsn
    elif backend == "json":
        file = (os.getenv(env["file"], "") or "").strip()
        inline = os.getenv(env["inline"], "") or ""
        if not file and not inline.strip():
            raise _refuse(
                f"is configured as {backend!r} but names no registry file",
                [env["backend"], env["file"], env["inline"]],
            )
        over["collections_file"] = file
        over["collections_json"] = inline
    elif backend != "memory":
        # `make_collection_store` warns and falls back to `json` for an unknown
        # backend. Here that would quietly read an unconfigured json registry,
        # so say what was set instead.
        raise _refuse(
            f"names an unknown backend {backend!r} "
            "(use json, sqlite, postgres or memory)",
            [env["backend"]],
        )
    return _RegistryView(base, name, over)


#: ``scheme://user:PASSWORD@host`` — the shape of every DSN this module can be
#: pointed at, matched structurally so a value the driver rewrote on its way to
#: the exception (asyncpg normalises the URL it failed on) is still caught.
_DSN_PASSWORD_RE = re.compile(r"(?i)\b([a-z][a-z0-9+.\-]*://[^\s/@:]+:)[^\s/@]*(@)")


def _secret_values(settings: Any) -> list[str]:
    """Values that must never appear in an operator-facing message.

    The registry DSN reaches a worker container as a secret (#563); a driver
    exception that embeds it — asyncpg and SQLAlchemy both quote the URL they
    failed on — would otherwise print it to task stderr under the eyes of
    whoever is reading the job that failed.

    Three spellings per DSN, because a driver need not echo the string it was
    given: the whole URL, the password as configured, and the password
    percent-DECODED. That last one is the non-obvious case — a password written
    ``p%40ss`` in the DSN is ``p@ss`` by the time a library that parsed the URL
    reports it, and a scrub that only knew the encoded form would print the
    plaintext. No leak from asyncpg 0.31 was reproducible today (refused
    connection, bad port, bad scheme, garbage DSN, bad sslmode were all probed);
    this is hardening against the next driver, not a repair.
    """
    from urllib.parse import unquote, urlsplit

    out: list[str] = []
    for field in ("collection_store_dsn", "postgres_dsn"):
        value = (getattr(settings, field, "") or "").strip()
        if not value:
            continue
        out.append(value)
        try:
            password = urlsplit(value).password
        except ValueError:  # a DSN too malformed to split is still scrubbed whole
            password = None
        for form in (password, unquote(password) if password else None):
            # One-character passwords are skipped: scrubbing every "a" out of an
            # error message destroys the diagnosis and protects nothing real.
            if form and len(form) > 1 and form not in out:
                out.append(form)
    return out


def _redact(text: str, settings: Any) -> str:
    """Scrub credentials out of third-party error text.

    Several passes, because no one of them is enough: the exact configured value
    (which catches a DSN with no password in it, e.g. a unix-socket URL), the
    password on its own in both its encoded and decoded spellings (a library
    that parsed the URL reports the decoded one), and the structural
    ``user:password@`` form (which catches the same DSN after a driver
    normalised it — ``postgresql+asyncpg://`` becomes ``postgresql://`` before
    asyncpg ever quotes it).

    Longest first, so scrubbing the bare password cannot leave a mangled URL
    behind that the whole-value pass would then fail to recognise.
    """
    for secret in sorted(_secret_values(settings), key=len, reverse=True):
        text = text.replace(secret, "<redacted>")
    return _DSN_PASSWORD_RE.sub(r"\1<redacted>\2", text)


def load_specs(settings: Any | None = None) -> list[Any]:
    """Every spec in the configured collection registry.

    Reads the durable store the API reads (``COLLECTION_STORE_BACKEND``), not a
    running API — a bulk load routinely runs while the API is down.

    Synchronous, and therefore **must not be called from inside a running event
    loop**. That is deliberate: resolving the target belongs in ``main()``,
    before any embedding or connecting happens, so a refusal costs nothing.
    """
    from ragstack.collection_store import make_collection_store

    store = make_collection_store(settings or _settings())

    async def _run() -> list[Any]:
        try:
            return await store.list_specs()
        finally:
            await store.close()

    return asyncio.run(_run())


def _qdrant_url_for(collection: str, settings: Any, override: str = "") -> str:
    """The Qdrant instance serving ``collection``.

    A **routed** collection lives on its own instance and that routing wins over
    any command-line URL: writing it to the default instance would silently build
    a second, invisible copy of a store that already exists elsewhere. For
    everything else an explicit ``--qdrant-url`` beats the ambient setting, since
    the operator naming an instance is the more specific statement.
    """
    routes = getattr(settings, "qdrant_collection_routes", None) or {}
    if collection in routes:
        return routes[collection]
    return override or settings.qdrant_url


def _es_url_for(index: str, settings: Any, override: str = "") -> str:
    """The Elasticsearch cluster serving ``index``.

    :func:`_qdrant_url_for` one leg over, and for the same reason: a **routed**
    index already lives on another cluster, so the route wins over ``--es-url``
    — writing the text leg to the default cluster would build a second,
    invisible half of a corpus whose vectors are elsewhere, and leave the API
    reading the routed index it never filled. Unrouted, the operator's explicit
    ``--es-url`` beats the ambient setting.

    Keyed by the physical INDEX name (``spec.es_index()``), not the collection
    id — see ``config.es_collection_routes``.
    """
    routes = getattr(settings, "es_collection_routes", None) or {}
    if index in routes:
        return routes[index]
    return override or settings.elasticsearch_url


def configured_explicitly(settings: Any, field: str) -> bool:
    """Was ``field`` set by configuration rather than left at its code default?

    "Configuration" is whatever pydantic-settings read: the process environment
    (``QDRANT_URL``), the ``.env`` file, or a constructor argument — exactly the
    fields pydantic records in ``model_fields_set``. A field absent from that set
    holds the literal default written in ``config.py``, and for the store URLs
    that default is ``localhost``: the PRODUCTION stores on the deployment host
    (#636). An object that does not record what was set (a test double, an older
    caller) counts as NOT explicit — the safe answer for a write path.
    A named registry's view delegates this to the real settings object."""
    fields_set = getattr(settings, "model_fields_set", None) or ()
    return field in fields_set


#: (flag, Settings field, routes field, env var, what) per store leg.
_STORE_LEGS = {
    "vector": ("--qdrant-url", "qdrant_url", "qdrant_collection_routes",
               "QDRANT_URL", "Qdrant instance"),
    "text": ("--es-url", "elasticsearch_url", "es_collection_routes",
             "ELASTICSEARCH_URL", "Elasticsearch cluster"),
}


def require_store_urls(
    target: IngestTarget,
    *,
    qdrant_url: str = "",
    es_url: str = "",
    settings: Any | None = None,
    vector: bool = True,
    text: bool = True,
) -> None:
    """Refuse a write whose store URL would come from a code default (#636).

    Per leg, the URL may come from — in the order :func:`_qdrant_url_for` and
    :func:`_es_url_for` already apply — the collection's ROUTE in the registry
    settings, the explicit flag, or the settings' URL **only if that setting
    was explicitly configured** (:func:`configured_explicitly`) — and in every
    case the resolved URL must be non-empty: an exported but empty
    ``QDRANT_URL=`` is "configured" to pydantic yet means localhost to the
    client (#454). If none applies, the resolver would have fallen through to ``localhost``, which on
    the deployment host is production, so this raises instead of guessing.

    Call it with the same settings the target was resolved with (``None`` =
    the process settings, which is what ``resolve_or_exit`` uses by default)."""
    s = settings or _settings()
    missing: list[str] = []
    for leg, wanted, override, name, resolved in (
        ("vector", vector, qdrant_url, target.collection, target.qdrant_url),
        ("text", text, es_url, target.es_index, target.es_url),
    ):
        if not wanted:
            continue
        flag, field, routes_field, env, what = _STORE_LEGS[leg]
        routes = getattr(s, routes_field, None) or {}
        decided = name in routes or override or configured_explicitly(s, field)
        # An EMPTY value is not a decision: ``QDRANT_URL=`` exported is "set"
        # to pydantic, and ``QdrantClient(url="")`` falls back to localhost —
        # production on the deployment host (#454).
        if decided and (resolved or "").strip():
            continue
        if decided:
            missing.append(
                f"{flag} is required: collection {target.collection_id!r} "
                f"({name!r}) resolved to an EMPTY {what} URL (an empty {env} or "
                f"route counts as unset), and an empty URL falls back to the "
                f"conventional localhost one — the PRODUCTION store on the "
                f"deployment host (#454, #636)."
            )
            continue
        missing.append(
            f"{flag} is required: collection {target.collection_id!r} "
            f"({name!r}) is not routed and {env} is not configured, so pass the "
            f"{what} to write to — there is no default, because the conventional "
            f"localhost one is the PRODUCTION store on the deployment host "
            f"(#454, #636)."
        )
    if missing:
        raise TargetError("\n".join(missing))


def target_from_spec(
    spec: Any, settings: Any | None = None, *, qdrant_url: str = "", es_url: str = ""
) -> IngestTarget:
    s = settings or _settings()
    return IngestTarget(
        collection_id=spec.id,
        spec=spec,
        qdrant_url=_qdrant_url_for(spec.collection, s, qdrant_url),
        collection=spec.collection,
        es_index=spec.es_index(),
        es_url=_es_url_for(spec.es_index(), s, es_url),
        qdrant_vector_datatype=_vector_datatype_for(spec, s),
        qdrant_vector_datatype_explicit=bool(getattr(spec, "vector_datatype", None)),
    )


def _vector_datatype_for(spec: Any, settings: Any) -> str:
    """The type a loader creates ``spec.collection`` with (#1059): the
    registry entry's recorded ``vector_datatype`` — set by every
    ``POST /v1/collections`` since the field exists, so it is right in a GoWe
    worker whose env carries none of the tenant's settings — else ``float32``
    (:data:`ragstack.config.LEGACY_VECTOR_DATATYPE`): a row that records none
    predates the field, and every such collection was created float32. The
    process's ``QDRANT_VECTOR_DATATYPE`` is deliberately NOT consulted: a
    restore after eviction must not turn a float32 collection into float16.
    The caller marks that fallback non-explicit, so an existing collection of
    either type is used as it is with one INFO line. The loader never writes
    the registry (a worker may hold it read-only); the API backfills the row.

    ``settings`` is unused, kept for the call signature. getattr: a duck-typed
    spec stand-in (tests, older callers) that predates the field is a legacy
    row too."""
    del settings
    from ragstack.config import LEGACY_VECTOR_DATATYPE

    recorded = getattr(spec, "vector_datatype", None)
    if recorded:
        return str(recorded)
    return LEGACY_VECTOR_DATATYPE


def _specs_or_raise(settings: Any, specs: list[Any] | None) -> list[Any]:
    """Load the registry, turning any failure into an operator-facing refusal.

    A corrupt or unreachable registry must never read as an empty one: "no entry
    claims this" and "we could not look" are different answers, and only the
    first is a reason to stop. Both stop the load here, but the message has to
    say which."""
    if specs is not None:
        return specs
    try:
        return load_specs(settings)
    except Exception as e:  # noqa: BLE001 — every failure is the same refusal
        # The driver's message quotes the URL it failed on, and for a named
        # registry that URL is a worker secret (#563) — redact it before it
        # reaches task stderr.
        raise TargetError(
            f"could not read the collection registry ({_registry_description(settings)}): "
            f"{type(e).__name__}: {_redact(str(e), settings)}\n"
            "Refusing to ingest: an unreadable registry is not an empty one, and "
            "guessing would write into a store nothing claims (#263)."
        ) from e


def _registry_description(settings: Any) -> str:
    """Which registry was consulted, in one line, with no credential in it.

    This string ends up in every refusal, so it names the registry by NAME when
    one is in play (#563) — "sqlite:/rag/data/tenants/dev/state/..." was a true
    but useless answer to "why did the hackathon tenant's ingest fail?". The
    postgres branch names the *variables* rather than the DSN for the same
    reason the DSN is not a workflow input: this text is read by people who are
    not entitled to the credential.
    """
    name = (getattr(settings, "registry_name", "") or "").strip()
    env = _registry_env_names(name) if name else {}
    backend = (getattr(settings, "collection_store_backend", "json") or "json").lower()
    if backend == "sqlite":
        where = f"sqlite:{settings.collection_store_path}"
    elif backend == "postgres":
        where = (
            f"postgres ({env['dsn']})" if name
            else "postgres (COLLECTION_STORE_DSN / POSTGRES_DSN)"
        )
    elif backend == "json":
        where = f"json:{settings.collections_file or '<COLLECTIONS_JSON inline>'}"
    else:
        where = backend
    return f"registry {name!r}: {where}" if name else where


def resolve(
    collection_id: str,
    *,
    settings: Any | None = None,
    specs: list[Any] | None = None,
    qdrant_url: str = "",
    es_url: str = "",
    registry: str = "",
) -> IngestTarget:
    """Resolve an id to its registry entry, or refuse.

    The refusal names the registry that was consulted and both ways to create the
    entry. An unhelpful "not found" here is what tempts an operator into reaching
    for the old ``--collection <name>`` behaviour, which is the hole this closes.

    ``registry`` names WHICH registry to consult (#563); empty is today's
    behaviour, the process's own ``COLLECTION_STORE_*`` settings. See
    :func:`registry_settings`.
    """
    s = registry_settings(registry, settings)
    entries = _specs_or_raise(s, specs)
    for spec in entries:
        if spec.id == collection_id:
            return target_from_spec(spec, s, qdrant_url=qdrant_url, es_url=es_url)
    known = ", ".join(sorted(e.id for e in entries)) or "<registry is empty>"
    raise TargetError(
        f"collection {collection_id!r} is not in the registry "
        f"({_registry_description(s)}).\n"
        f"Known ids: {known}\n"
        "A bulk load may not mint a store the registry has never seen: it would "
        "be invisible to GET /v1/collections and to the collection cap, governed "
        "by no owner row, and — with no provenance manifest — it would disarm "
        "ADR-0002's build-spec guard for every later API ingest into it.\n"
        "Create it first, either through the API (POST /v1/collections, which is "
        "also what --create-via-api does) so the cap and the owner row come from "
        "the normal path, or by adding the entry to the registry above."
    )


def resolve_by_store_name(
    name: str,
    *,
    settings: Any | None = None,
    specs: list[Any] | None = None,
    qdrant_url: str = "",
    es_url: str = "",
    registry: str = "",
) -> IngestTarget:
    """Resolve a *physical* store name to the registry entry that claims it.

    The migration path for the existing ``--collection <name>`` flag. An
    invocation that already targets a registered store keeps working (and now
    gets its manifest written); one that would have minted an invisible store is
    refused. That split is deliberate: a flag day would strand running pipelines,
    while a warning would be ignored by exactly the callers that matter.

    ``registry`` selects which registry claims it (#563), exactly as in
    :func:`resolve`.
    """
    s = registry_settings(registry, settings)
    entries = _specs_or_raise(s, specs)
    matches = [e for e in entries if e.collection == name]
    if len(matches) == 1:
        return target_from_spec(matches[0], s, qdrant_url=qdrant_url, es_url=es_url)
    if len(matches) > 1:
        # ADR-0002 decision 5 broken the other way; the API refuses to start in
        # this state, so do not guess which entry's ACLs govern the write.
        raise TargetError(
            f"physical store {name!r} is claimed by {len(matches)} registry "
            f"entries ({', '.join(sorted(e.id for e in matches))}), which "
            "violates ADR-0002 decision 5. Pass --collection-id to say which one "
            "this ingest belongs to, and fix the registry."
        )
    raise TargetError(
        f"physical store {name!r} is claimed by no registry entry "
        f"({_registry_description(s)}).\n"
        "Writing to it would create a store that GET /v1/collections cannot see, "
        "the collection cap does not count, and no owner row governs — and with "
        "no provenance manifest it would disarm ADR-0002's build-spec guard for "
        "every later API ingest into it (#263).\n"
        "Pass --collection-id <id> for an existing entry, or "
        "--collection-id <id> --create-via-api http://<api> to create one."
    )


def create_via_api(
    api_url: str,
    collection_id: str,
    *,
    api_key: str = "",
    bearer: str = "",
    label: str = "",
    embedding: str | None = None,
    chunk: dict[str, Any] | None = None,
    timeout: float = 30.0,
) -> None:
    """Create the collection through ``POST /v1/collections``.

    Deliberately the API and not a direct registry write: the cap, the owner row
    and the server-default build spec are all applied there. The CLI does not
    get to choose the spec — it verifies afterwards, via
    :meth:`IngestTarget.check_build`, that what the server created is what this
    ingest is about to produce, and refuses if not.
    """
    import httpx

    body: dict[str, Any] = {"id": collection_id}
    if label:
        body["label"] = label
    if embedding is not None:
        body["embedding"] = embedding
    if chunk is not None:
        body["chunk"] = chunk
    headers = {}
    if api_key:
        headers["X-API-Key"] = api_key
    if bearer:
        headers["Authorization"] = f"Bearer {bearer}"

    r = httpx.post(f"{api_url.rstrip('/')}/v1/collections", json=body,
                   headers=headers, timeout=timeout)
    if r.status_code == 201:
        log.info("created collection %r via %s", collection_id, api_url)
        return
    if r.status_code == 409:
        # Someone else created it, or it already existed. Either way the entry
        # now exists, which is all this call was for.
        log.info("collection %r already exists", collection_id)
        return
    detail = ""
    try:
        detail = json.dumps(r.json())
    except Exception:  # noqa: BLE001
        detail = r.text[:500]
    raise TargetError(
        f"could not create collection {collection_id!r} via {api_url}: "
        f"HTTP {r.status_code} {detail}"
    )


# ---------------------------------------------------------------------------
# argparse wiring
# ---------------------------------------------------------------------------


def add_arguments(parser: Any) -> None:
    """Add the registry-target flags to a bulk writer's parser."""
    g = parser.add_argument_group(
        "collection target (#263)",
        "A bulk load writes into a store named by a REGISTRY ENTRY. The physical "
        "Qdrant collection and ES index come from that entry, not from the "
        "command line.",
    )
    g.add_argument("--collection-id", default=os.getenv("RAGSTACK_COLLECTION_ID", ""),
                   help="registry id to ingest into (env RAGSTACK_COLLECTION_ID). "
                        "Must already exist unless --create-via-api is given.")
    g.add_argument("--create-via-api", default="", metavar="URL",
                   help="create the id first via POST <URL>/v1/collections, so the "
                        "cap, the owner row and the build spec come from the normal "
                        "path. Uses --api-key / --api-bearer.")
    g.add_argument("--api-key", default=os.getenv("RAGSTACK_API_KEY", ""),
                   help="X-API-Key for --create-via-api (env RAGSTACK_API_KEY)")
    g.add_argument("--api-bearer", default=os.getenv("RAGSTACK_BEARER", ""),
                   help="bearer token for --create-via-api (env RAGSTACK_BEARER)")
    # NO env default, deliberately — unlike every other flag in this group.
    # An ambient RAGSTACK_COLLECTION_REGISTRY would be set in a worker group's
    # env-file, and the whole point of #563 is that ONE shared group serves many
    # tenants: an ambient default there would mean "absent on the submission" no
    # longer restores the pre-#563 behaviour but silently selects one tenant's
    # registry for every job that omitted the input. It would also override
    # jats-ingest.cwl's exemption, whose tool binds no --registry precisely
    # because it pins COLLECTION_STORE_* itself per submission. WHICH registry
    # is a per-JOB fact and must arrive on the command line or not at all.
    g.add_argument("--registry", default="", metavar="NAME",
                   help="WHICH collection registry to resolve --collection-id "
                        "against, by NAME (e.g. 'hackathon'); read from "
                        "COLLECTION_STORE_BACKEND_<NAME> and "
                        "COLLECTION_STORE_{PATH,DSN}_<NAME> in THIS process's "
                        "environment. A name, never coordinates and never a "
                        "credential, so it is safe as a visible workflow input "
                        "(#563). Has no env default on purpose: it is a per-job "
                        "fact, and an ambient one on a shared worker group would "
                        "silently pick a tenant. Omitted = the unsuffixed "
                        "COLLECTION_STORE_* settings. A name nothing is "
                        "configured for is refused, never silently fallen back "
                        "from.")


def resolve_from_args(args: Any, *, settings: Any | None = None) -> IngestTarget:
    """Resolve :func:`add_arguments`' flags into a target, creating it first if
    ``--create-via-api`` was given and the id is absent."""
    cid = getattr(args, "collection_id", "") or ""
    physical = getattr(args, "collection", "") or ""
    url = getattr(args, "qdrant_url", "") or ""
    esurl = getattr(args, "es_url", "") or ""
    # Resolve the NAMED registry once, here, so every path below — including the
    # re-resolve after --create-via-api — consults the same one, and so an
    # unconfigured name is refused before the registry is read rather than after
    # (#563).
    s = registry_settings(getattr(args, "registry", "") or "", settings)

    if not cid:
        if physical:
            return _checked(
                resolve_by_store_name(physical, settings=s, qdrant_url=url,
                                     es_url=esurl),
                args,
            )
        raise TargetError(
            "--collection-id is required: a bulk load writes into a store named "
            "by a registry entry (#263). Pass the id of an existing collection, "
            "or --collection-id NEW --create-via-api http://<api> to create it "
            "through the normal path first."
        )

    try:
        target = resolve(cid, settings=s, qdrant_url=url, es_url=esurl)
    except TargetError:
        if not getattr(args, "create_via_api", ""):
            raise
        target = None  # type: ignore[assignment]
    if target is not None:
        return _checked(target, args)

    create_via_api(
        args.create_via_api, cid,
        api_key=getattr(args, "api_key", "") or "",
        bearer=getattr(args, "api_bearer", "") or "",
    )
    # Re-resolve from the registry rather than trusting the response body: the
    # durable entry is what every later reader sees, and if the API wrote to a
    # different registry than this CLI reads, that is exactly the misconfiguration
    # worth failing on here instead of after a 500k-row load.
    return _checked(resolve(cid, settings=s, qdrant_url=url, es_url=esurl), args)


def resolve_or_exit(args: Any, *, settings: Any | None = None, **build: Any) -> IngestTarget:
    """Resolve, check the build spec, and exit 2 with a readable message on
    refusal — the entry point every bulk writer calls from ``main()``.

    A traceback is the wrong output here: every :class:`TargetError` is a
    complete, actionable sentence aimed at an operator who is about to load a
    corpus, and burying it under a stack trace is how it gets ignored.
    """
    import sys

    try:
        target = resolve_from_args(args, settings=settings)
        if build:
            target.check_build(**build)
    except TargetError as e:
        print(f"error: {e}", file=sys.stderr)
        raise SystemExit(2) from None
    return target


def refuse_size_unit_mismatch(args: Any, target: IngestTarget | None) -> None:
    """Refuse a ``--chunk-size-unit`` that contradicts the registry entry (#318).

    ``size_unit`` is collection identity (same method/size/overlap, ~8x different
    chunks on a path that always resolves a token budget), and the entry records
    it in ``chunk_params["size_unit"]`` — which ``ingest_shard.py`` reads as its
    one source. :meth:`IngestTarget.check_build` compares method/size/overlap
    only, so without this a ``tokens`` run would pass the ADR-0002 guard into a
    ``chars`` collection (or the reverse) and mix two chunkings in one index.

    Only ``sentence``/``words`` read the unit
    (:func:`~ragstack.ingestion.chunker_config.size_unit_from_params`). An entry
    that records none means ``chars`` — the historical behaviour every existing
    collection was built with — so on an existing entry ``--chunk-size-unit
    tokens`` is refused unless the entry says ``tokens``. Exits 2 like
    :func:`resolve_or_exit`. ``target is None`` (nothing resolved) has nothing to
    contradict.

    Shared by ``ingest_jsonl.py`` (where it was written) and ``embed_shard.py``
    (#828 PR 3), the two tools that keep the flag beside a registry entry.
    """
    import sys

    from ragstack.ingestion.chunker_config import size_unit_from_params

    if target is None:
        return
    method = getattr(args, "chunk_method", None)
    params = getattr(target.spec, "chunk_params", None)
    try:
        entry_unit = size_unit_from_params(method, params)
    except ValueError as e:
        print(f"error: collection {target.collection_id!r} {e}", file=sys.stderr)
        raise SystemExit(2) from None
    if method not in ("sentence", "words"):
        return
    recorded = dict(params or {}).get("size_unit")
    flag = getattr(args, "chunk_size_unit", "chars")
    if flag != entry_unit:
        print(
            f"error: refusing to ingest into collection {target.collection_id!r}: "
            f"--chunk-size-unit {flag} contradicts the registry entry, which records "
            f"size_unit={entry_unit!r}"
            f"{'' if recorded is not None else ' (none recorded, so chars)'}. "
            f"The unit is part of the collection's identity (ADR-0002); match the "
            f"entry, or create a collection whose chunk params say "
            f"size_unit={flag!r}.",
            file=sys.stderr,
        )
        raise SystemExit(2)


def check_header_chunking(header: dict[str, Any], target: IngestTarget, *,
                          path: str = "") -> None:
    """Refuse an embedding file whose header contradicts the registry entry
    (#828 PR 3) — ADR-0002's build-spec guard extended by one object.

    ``embed_shard.py`` writes a ``chunking`` object into the header: the
    ``collection_id`` it resolved (only when it resolved one) and the method,
    ``chunk_size``, ``chunk_overlap`` and ``size_unit`` it applied (a key it did
    not apply is absent). The load step refuses, before any write:

    * a ``collection_id`` other than the entry's — the embed and load steps
      resolved different entries;
    * an applied method/size/overlap the entry contradicts, by
      :meth:`IngestTarget.check_build`'s rule (unset on either side is not a
      mismatch);
    * an applied ``size_unit`` the entry contradicts, read method-conditionally
      by :func:`~ragstack.ingestion.chunker_config.size_unit_from_params`: only a
      ``sentence``/``words`` entry has a unit to contradict, and one that records
      none means ``chars``. ``check_build`` never compared the unit, so this
      closes the hole where a ``--chunk-size-unit tokens`` embed run loaded into
      a ``chars`` entry.

    * (#828 PR 4) a document-structure marker (``text_render``,
      ``structure_cuts``, ``embed_heading_path``, ``structure_infer``) the entry
      records and the header does not show as applied, or the reverse, or the
      two with different values — read on the entry side by
      :func:`~ragstack.ingestion.chunker_config.structure_from_params`, the
      reader every ingest path uses.

    A header with no ``chunking`` object (an image older than #828 PR 3) loads
    exactly as before into an UNMARKED entry, and is refused by a marked one:
    nothing in it shows the markers were applied (the old-image backstop of
    §7). Raises :class:`TargetError`.
    """
    from ragstack.ingestion.chunker_config import size_unit_from_params

    chunking = header.get("chunking")
    where = f"{path}: " if path else ""
    if chunking is None:
        _check_header_markers(None, target, where)
        _check_header_role_fields(None, target, where)
        return
    if not isinstance(chunking, dict):
        raise TargetError(
            f"{where}embedding-file header 'chunking' must be an object; got "
            f"{type(chunking).__name__}"
        )
    cid = chunking.get("collection_id")
    if cid is not None and cid != target.collection_id:
        raise TargetError(
            f"{where}refusing to load into collection {target.collection_id!r}: "
            f"the embedding file was built for collection {cid!r} (its header's "
            "chunking.collection_id). The embed and load steps resolved different "
            "registry entries; point both at the same collection id and registry."
        )
    try:
        target.check_build(
            chunk_method=chunking.get("method"),
            chunk_size=chunking.get("chunk_size"),
            chunk_overlap=chunking.get("chunk_overlap"),
        )
    except TargetError as e:
        raise TargetError(f"{where}embedding-file header: {e}") from None
    applied_unit = chunking.get("size_unit")
    method = target.spec.chunk_method or chunking.get("method")
    try:
        entry_unit = size_unit_from_params(method, target.spec.chunk_params)
    except ValueError as e:
        raise TargetError(f"collection {target.collection_id!r} {e}") from None
    if method in ("sentence", "words") and applied_unit is not None \
            and applied_unit != entry_unit:
        recorded = dict(target.spec.chunk_params or {}).get("size_unit")
        raise TargetError(
            f"{where}refusing to load into collection {target.collection_id!r}: "
            f"the embedding file was chunked with size_unit={applied_unit!r}, but "
            f"the registry entry records size_unit={entry_unit!r}"
            f"{'' if recorded is not None else ' (none recorded, so chars)'}. "
            "The unit is part of the collection's identity (ADR-0002); re-embed "
            "under the entry's unit, or load into a collection that records "
            f"size_unit={applied_unit!r}."
        )
    _check_header_markers(chunking, target, where)
    _check_header_role_fields(chunking, target, where)


def _check_header_role_fields(chunking: Any, target: IngestTarget, where: str) -> None:
    """The role half of :func:`check_header_chunking` (#1061): the passage
    prefix and output dimension the entry records must be the ones the embed
    step shows as applied in the header's ``chunking`` object
    (``embedding_passage_prefix`` / ``embedding_output_dim``, absent = none),
    and the reverse. A header with no ``chunking`` object (an older image)
    shows none, so it loads into an entry that sets none — as before — and is
    refused by one that sets either: nothing in it shows they were applied."""
    want = target.applied_role_fields()
    shown = {
        k: chunking[k]
        for k in ("embedding_passage_prefix", "embedding_output_dim")
        if isinstance(chunking, dict) and chunking.get(k) not in (None, "")
    }
    if shown != want:
        raise TargetError(
            f"{where}refusing to load into collection {target.collection_id!r}: the "
            f"registry entry embeds passages with {want or 'no role fields'}, but the "
            f"embedding file shows {shown or 'none'} applied (its header's chunking "
            "object). Vectors embedded without the collection's passage prefix or "
            "output dimension do not match its queries; re-embed with embed_shard.py "
            "--collection-id for this collection."
        )


def _check_header_markers(chunking: Any, target: IngestTarget, where: str) -> None:
    """The marker half of :func:`check_header_chunking` (#828 §7 backstop 1).

    Every marker the entry records must appear in the header's ``chunking``
    object with the same value, and the header must show no marker the entry
    does not record. The entry is read with ``unapplied=()``: this compares,
    it applies nothing, so a marker this build could not apply is still named
    in the mismatch rather than reported as unsupported."""
    from ragstack.ingestion.chunker_config import (
        STRUCTURE_MARKER_PARAMS,
        structure_from_params,
    )

    try:
        entry = structure_from_params(target.spec.chunk_method, target.spec.chunk_params,
                                      unapplied=()).applied()
    except ValueError as e:
        raise TargetError(f"collection {target.collection_id!r} {e}") from None
    if not isinstance(chunking, dict):
        if entry:
            raise TargetError(
                f"{where}refusing to load into collection {target.collection_id!r}: its "
                f"registry entry records document-structure markers "
                f"({_markers_text(entry)}), but the embedding file's header has no "
                "'chunking' object, so nothing shows they were applied — an embed "
                "image older than #828 PR 3/4, or an embed step that did not resolve "
                "the entry (an unwired workflow text). Re-embed through an embed "
                "step that resolves this collection (--collection-id)."
            )
        return
    applied = {k: chunking[k] for k in STRUCTURE_MARKER_PARAMS if chunking.get(k) is not None}
    if applied != entry:
        raise TargetError(
            f"{where}refusing to load into collection {target.collection_id!r}: the "
            f"embedding file was built with document-structure markers "
            f"{_markers_text(applied) or 'none'}, but the registry entry records "
            f"{_markers_text(entry) or 'none'}. The markers are part of the "
            "collection's identity (#828 §7, ADR-0002): content, chunks or vectors "
            "differ under them. Re-embed through an embed step that resolves this "
            "collection (--collection-id), or load into the collection the file "
            "was built for."
        )


def _markers_text(markers: dict[str, Any]) -> str:
    return ", ".join(f"{k}={v!r}" for k, v in markers.items())


def _checked(target: IngestTarget, args: Any) -> IngestTarget:
    """Refuse a physical name on the command line that contradicts the entry.

    Both legs, and refusing rather than ignoring. Silently preferring the entry
    would be worse than failing — the operator named a store, and writing to a
    different one is the failure mode this module exists to remove. And silently
    preferring the *flag* is worse still: ``--es-index`` used to let a bulk load
    put the text leg in an index no registry entry claims, which is the same hole
    as ``--collection``, one leg over.
    """
    for flag, given, resolved in (
        ("--collection", getattr(args, "collection", "") or "", target.collection),
        ("--es-index", getattr(args, "es_index", "") or "", target.es_index),
    ):
        if given and given != resolved:
            raise TargetError(
                f"{flag} {given!r} contradicts collection "
                f"{target.collection_id!r}, whose registry entry names "
                f"{resolved!r}. Physical names come from the entry; drop {flag}."
            )
    return target
