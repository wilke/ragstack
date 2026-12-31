"""FastAPI application — entry point."""
from __future__ import annotations

import json
import logging
import re

from fastapi import Depends, FastAPI, Request
from fastapi.middleware.cors import CORSMiddleware
from fastapi.responses import JSONResponse

from ragstack.api.deps import lifespan
from ragstack.api.root_path import RootPathMiddleware
from ragstack.api.routers import (
    admin,
    admin_collections,
    admin_log_level,
    admin_users,
    collections,
    documents,
    grading,
    graph,
    groups,
    health,
    health_deep,
    jobs,
    models,
    models_registry,
    query,
    service_accounts,
    stats,
    version,
)
from ragstack.api.security import (
    ROLE_ADMIN,
    require_role,
    resolve_principal,
    resolve_tenant,
)
from ragstack.api.upload_guard import UploadContentLengthMiddleware
from ragstack.config import settings
from ragstack.embed_input import (
    INPUT_TOO_LONG_REASON,
    EmbeddingDimensionError,
    EmbeddingInputTooLong,
)
from ragstack.observability import (
    RequestContextMiddleware,
    configure_logging,
    current_context,
)
from ragstack.observability.middleware import stamp_request_id
from ragstack.scoring.scorers import RERANK_UNAVAILABLE_REASON, RerankUnavailable
from ragstack.stores.errors import STORE_FAILURE_KINDS, StoreUnavailable

# Before the app is built, and before any module-level log call: until #427 the
# API installed no root handler and set no level, so every log.info() under
# ragstack.* was discarded and every warning printed through logging.lastResort
# with no timestamp, level or logger name. This also makes LOG_LEVEL — which
# GET /v1/config has always echoed — actually do something.
configure_logging()

log = logging.getLogger(__name__)

app = FastAPI(
    title="RAGStack API",
    description="Production-grade Retrieval-Augmented Generation platform.",
    version="0.1.0",
    docs_url="/docs",
    redoc_url="/redoc",
    lifespan=lifespan,
)


#: The store names a 503 body may carry; any other value is reported as "store".
_STORE_NAMES = frozenset({"qdrant", "elasticsearch", "neo4j", "postgres", "memory"})

#: The operation word(s) at the head of a store's own failure sentence
#: (``"<store> <op> on '<collection>' ..."``). Only lower-case words of this
#: shape are taken; anything else leaves the operation out.
_STORE_OP_RE = re.compile(r"^[a-z]+ ([a-z_]{1,32}(?: [a-z_]{1,32})?) on ")


def store_unavailable_detail(exc: StoreUnavailable, collection: str | None) -> str:
    """The ``detail`` of a store 503, composed from a fixed vocabulary: the
    store name, the operation, the collection's registry id (when the request
    resolved one) and the failure kind, in the shape the Go tenant API
    answers::

        qdrant unavailable: qdrant search on "sfr_tok256" failed: timeout

    The store's own sentence (endpoint URL, client-library error text, the
    applied timeout and its setting) goes to the log line only.
    """
    store = exc.store if exc.store in _STORE_NAMES else "store"
    kind = exc.kind if exc.kind in STORE_FAILURE_KINDS else "error"
    m = _STORE_OP_RE.match(str(exc))
    what = f"{store} {m.group(1)}" if m else store
    if collection:
        what += f" on {json.dumps(collection, ensure_ascii=False)}"
    return f"{store} unavailable: {what} failed: {kind}"


@app.exception_handler(StoreUnavailable)
async def _store_unavailable(_: Request, exc: StoreUnavailable) -> JSONResponse:
    """A backing store didn't answer (timeout, unreachable, 5xx). That is the
    deployment's problem, not the caller's request — 503 with the reason and a
    Retry-After, never a bare 500 (which reads as a bug and hides the cause).

    The log line carries the store's full sentence: it names the collection,
    the URL, the error type, the applied timeout *and* the setting that
    governs it, and it is what an operator greps (#427). The response carries
    a sentence the server composes from the store name, operation, collection
    id and failure kind (:func:`store_unavailable_detail`), plus the same
    failure in machine-readable form (``reason``).

    ``rid``, ``tenant`` and ``role`` are deliberately NOT passed as ``extra``:
    ``RequestContextFilter`` writes them onto every record from the contextvar,
    and passing them here would be redundant *and* ignored (the filter
    overwrites unconditionally).
    """
    ctx = current_context()
    fields: dict[str, object] = {"store": exc.store, "reason": exc.kind}
    if exc.elapsed_s is not None:
        # Not inferable from the timeout: a ReadTimeout burns the whole bound,
        # a ConnectError fails in milliseconds against the same one.
        fields["elapsed_ms"] = round(exc.elapsed_s * 1000)
    # Populated by the query path since #427 W3 (`routers.query._resolve_entry`
    # stamps the registry id), so a store failure now names the collection it
    # failed on. Still omitted rather than logged as a placeholder on the routes
    # that resolve no collection.
    if ctx is not None and ctx.collection:
        fields["coll"] = ctx.collection
    log.warning("%s unavailable: %s", exc.store, exc, extra=fields)

    body: dict[str, object] = {
        "detail": store_unavailable_detail(exc, ctx.collection if ctx is not None else None),
        # The discriminator the UI needs to tell "retry, it'll be warm" from
        # "the backend is down" (#427 item D / W6). An enum, not prose — W6's
        # ErrorBanner renders its own copy and must keep never echoing `detail`.
        "reason": exc.kind,
    }
    if ctx is not None:
        # Redundant with the X-Request-Id header W1 already stamps, on purpose:
        # a user who pastes the raw JSON body into a ticket carries the id with
        # it, and a response header does not survive a copy-paste.
        body["request_id"] = ctx.request_id
    return JSONResponse(status_code=503, content=body, headers={"Retry-After": "5"})


@app.exception_handler(RerankUnavailable)
async def _rerank_unavailable(_: Request, exc: RerankUnavailable) -> JSONResponse:
    """A ``rerank_required`` request whose first-choice reranker could not
    rank it (an error other than 429/503, or the RERANKER_STRICT_MAX_WAIT
    bound reached). 503 in the error envelope with ``reason:
    rerank_unavailable``; nothing is served from the fused order. ``detail``
    carries the scrubbed reason and the router's request id when it sent one;
    ``request_id`` is OUR correlation id, as on the store 503. The full error
    of the reranker call (its endpoint included) goes to the log line only."""
    cause = exc.__cause__
    if cause is not None:
        log.warning("rerank_required: %s failed: %s: %s", exc.reranker, type(cause).__name__, cause)
    ctx = current_context()
    body: dict[str, object] = {"detail": str(exc), "reason": RERANK_UNAVAILABLE_REASON}
    if ctx is not None:
        body["request_id"] = ctx.request_id
    return JSONResponse(status_code=503, content=body)


@app.exception_handler(EmbeddingInputTooLong)
async def _embedding_input_too_long(_: Request, exc: EmbeddingInputTooLong) -> JSONResponse:
    """A caller's query over the embedder's input limit under
    ``EMBEDDING_INPUT_OVERFLOW=refuse`` (ragstack/embed_input.py): 400 in the
    error envelope with ``reason: embedding_input_too_long``; ``detail`` states
    the measured length and the limit. Nothing was embedded or retrieved."""
    ctx = current_context()
    body: dict[str, object] = {"detail": str(exc), "reason": INPUT_TOO_LONG_REASON}
    if ctx is not None:
        body["request_id"] = ctx.request_id
    return JSONResponse(status_code=400, content=body)


@app.exception_handler(EmbeddingDimensionError)
async def _embedding_dimension_short(_: Request, exc: EmbeddingDimensionError) -> JSONResponse:
    """The embedding service answered a vector shorter than the collection's
    ``embedding_output_dim`` (#1061): the backend's answer is wrong for this
    collection, so 502 (bad gateway) — never padded. ``detail`` names both
    lengths; nothing was retrieved."""
    log.error("embedding: %s", exc)
    ctx = current_context()
    body: dict[str, object] = {"detail": str(exc)}
    if ctx is not None:
        body["request_id"] = ctx.request_id
    return JSONResponse(status_code=502, content=body)


@app.exception_handler(Exception)
async def _unhandled(_: Request, exc: Exception) -> JSONResponse:
    """The bare-500 path — and the ONLY place ``X-Request-Id`` can be stamped
    on it.

    Starlette's ``ServerErrorMiddleware`` sits above every middleware
    ``add_middleware`` can install, and it renders its 500 with the *original*
    ``send``. So ``RequestContextMiddleware``'s ``send`` wrapper never sees that
    response and cannot stamp it. Registering this handler moves the response
    generation *inside* ``ServerErrorMiddleware`` — where the contextvar is
    still set — so the header can be attached here by hand.

    The body stays exactly what Starlette's default 500 carries — this exists to
    stamp the header and log the id, not to expose internals, and putting the id
    in the body is a schema change this work item deliberately does not make
    (that is #427 W6's ``error.json``). Note ``ServerErrorMiddleware`` re-raises
    after sending, so the traceback still reaches the server log and a test that
    wants to observe this response needs
    ``ASGITransport(..., raise_app_exceptions=False)``.
    """
    headers: dict[str, str] = {}
    stamp_request_id(headers)
    log.exception("unhandled %s", type(exc).__name__)
    return JSONResponse(
        status_code=500,
        content={"detail": "Internal Server Error"},
        headers=headers,
    )


# Upload ingress guard (#202): refuse POST /v1/ingest/upload from its headers
# alone — Content-Length over max_upload_bytes_per_request (+ framing) → 413,
# no Content-Length → 411 — before FastAPI's multipart parser can drain the
# body into the spool. Added FIRST so it sits INSIDE CORSMiddleware (its
# refusals still carry the CORS headers a browser upload needs) and inside
# RootPathMiddleware (the prefix is in the scope when it matches the route).
# See api/upload_guard.py for what it can and cannot stop.
app.add_middleware(UploadContentLengthMiddleware)

app.add_middleware(
    CORSMiddleware,
    allow_origins=settings.allowed_origins,
    # Credentials cannot be combined with a wildcard origin (browsers reject it
    # and it's unsafe); only allow credentials when origins are explicitly set.
    allow_credentials="*" not in settings.allowed_origins,
    allow_methods=["*"],
    allow_headers=["*"],
    # A cross-origin browser client can only READ a response header that is
    # explicitly exposed. X-Request-Id is the whole point of #427 W1 — the id a
    # user reads off the UI and an operator greps for — so without this the
    # frontend cannot see it. Retry-After is listed for the same reason: it has
    # been documented on the 429/503 responses all along and has been
    # unreadable cross-origin the entire time. That is a latent bug this fixes
    # in passing.
    expose_headers=["X-Request-Id", "Retry-After"],
)

# Mounted-under-a-prefix support. The gateway serves this app at
# /ragstack/<tenant>/api/ and strips the prefix, so /docs used to emit a
# root-absolute `url: '/openapi.json'` and 404 there. This restores the prefix
# into scope["root_path"], which is what FastAPI builds the docs/redoc URLs and
# the schema's `servers` entry from; absent a prefix nothing changes, so
# direct-port /docs still works. See api/root_path.py.
#
# Must sit OUTSIDE CORSMiddleware and the upload guard — the value has to be in
# the scope before routing (add_middleware inserts at the front of the stack).
# It is no longer the outermost, RequestContextMiddleware below is; that is
# harmless because root_path.py only ever sets scope["root_path"] and never
# scope["path"], so nothing the request-context middleware reads is affected.
app.add_middleware(RootPathMiddleware)

# Request correlation (#427). Added LAST so it is the OUTERMOST middleware this
# application installs, which is load-bearing rather than tidy: the upload guard
# hand-builds its 411/413 response and returns without calling the app at all,
# so only a send-wrapper outside it can stamp those with X-Request-Id.
# tests/api/test_request_id_upload_guard.py pins this ordering and fails if the
# add_middleware calls are reordered.
#
# It still cannot be outermost in absolute terms — Starlette's
# ServerErrorMiddleware is above everything here and renders its 500 with the
# original send. The _unhandled handler above covers that path; see
# observability/middleware.py for the probe that established it.
app.add_middleware(RequestContextMiddleware)

# Health stays open for liveness probes; the data/v1 surface requires an API key
# when keys are configured (always, in production). resolve_tenant both enforces
# auth here and provides the tenant to handlers (cached per request).
_secured = [Depends(resolve_tenant)]
app.include_router(health.router, tags=["Health"])
app.include_router(query.router, prefix="/v1", tags=["Query"], dependencies=_secured)
app.include_router(documents.router, prefix="/v1", tags=["Documents"], dependencies=_secured)
app.include_router(graph.router, prefix="/v1/graph", tags=["Graph"], dependencies=_secured)
# /v1/version (ADR-0007): which code this process runs. "Any credential" — the
# same resolve_tenant gate as the data routes (401 without a key on a keyed
# server), and deliberately NOT the admin group: the control plane reads it with
# a tenant's own key and its viewers see the same fields. Python-only in v1.
app.include_router(version.router, prefix="/v1", tags=["Health"], dependencies=_secured)
# Stats/aggregation reads: any authenticated caller, tenant-scoped in the handlers.
# Enforce auth with resolve_principal (not resolve_tenant) so it matches the handler
# dependency and FastAPI caches it — the API key is verified once, not twice.
app.include_router(
    stats.router, prefix="/v1", tags=["Stats"], dependencies=[Depends(resolve_principal)]
)
app.include_router(
    collections.router, prefix="/v1", tags=["Query"], dependencies=[Depends(resolve_principal)]
)
# Groups: RAGStack-native named groups of users, share targets (issue #245).
# Any authenticated caller creates/lists; owner-or-admin manages; membership is
# unioned into read authorization through the ONE seam (grants_for_subject).
app.include_router(
    groups.router, prefix="/v1", tags=["Query"], dependencies=[Depends(resolve_principal)]
)
# Grading (docs/plans/grading-ui.md phase 2): the study's two-independent-reader
# evidence read. Any authenticated caller may reach it; the router itself decides
# admin-vs-reader per route, because a reader-only gate would make GET
# /v1/grading/batches — the endpoint a client probes to learn whether a server
# implements grading at all — answer 403 instead of an empty list, and a
# router-level admin gate would lock the readers out of their own read.
app.include_router(
    grading.router, prefix="/v1", tags=["Grading"], dependencies=[Depends(resolve_principal)]
)
# Admin surface: gated at the router level by the ``admin`` role (require_role also
# performs auth), so every route under it is admin-only by construction. /v1/health/deep
# joins this group so its backend-detail responses are admin-only by the same gate.
_admin = [Depends(require_role(ROLE_ADMIN))]
app.include_router(admin.router, prefix="/v1", tags=["Admin"], dependencies=_admin)
app.include_router(health_deep.router, prefix="/v1", tags=["Health"], dependencies=_admin)
app.include_router(models.router, prefix="/v1", tags=["Stats"], dependencies=_admin)
app.include_router(jobs.router, prefix="/v1", tags=["Stats"], dependencies=_admin)
app.include_router(
    models_registry.router, prefix="/v1/admin", tags=["Admin"], dependencies=_admin
)
# Service accounts (issue #258): register/list/disable machine identities. Admin
# only by the same include-time gate. Manages the account RECORD, never the key —
# API_KEYS is env, so rotation stays an operator edit plus a restart; disabling is
# what makes a leaked key stoppable without one.
app.include_router(
    service_accounts.router, prefix="/v1/admin", tags=["Admin"], dependencies=_admin
)
# Bearer admin grants: PATCH /v1/admin/users/{subject}/role. The only in-API way
# a federated identity becomes admin — the bearer path never inherits
# DEFAULT_ROLE and no token can elevate itself. Admin-gated at include time like
# the rest of /v1/admin; the ADMIN_SUBJECTS env allowlist is the other (and
# outage-proof) admin source, and it is not writable from here.
app.include_router(
    admin_users.router, prefix="/v1/admin", tags=["Admin"], dependencies=_admin
)
# Eviction (#359): POST /v1/admin/collections/evict — the operator's handle on
# the active-collection bound; the create path runs the same policy at the
# bound. Admin-gated at include time like the rest of /v1/admin.
app.include_router(
    admin_collections.router, prefix="/v1/admin", tags=["Admin"], dependencies=_admin
)
# Runtime log level (#427): GET/PUT/DELETE /v1/admin/log-level. Raise or lower
# this process's log level without restarting it — "set-able on demand via api
# call so we don't have to reload the service". Process-local and reset on
# restart by design; every change is audited at WARNING with the principal.
# Admin-gated at include time like the rest of /v1/admin.
app.include_router(
    admin_log_level.router, prefix="/v1/admin", tags=["Admin"], dependencies=_admin
)
