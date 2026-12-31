"""HTTP enforcement of the ONE authorization seam (issue #243 part 2).

Routers call :func:`resolve_access` (:mod:`ragstack.authz`) *through* the helpers
here — never inline SQL or ad-hoc ownership checks. authz.py is sterile (it
imports nothing from ``ragstack.api``); this module owns the HTTP mapping it
deliberately leaves out:

- :class:`~ragstack.authz.AuthzUnavailable` (the store could not answer) → **503**.
  Fail closed — never 200 (the #196 lesson).
- ``read`` denied → **404**, indistinguishable from an unknown id, so a caller
  with no access can't probe collection existence. This matches the tenant
  allowlist's own 404 convention (``query.py`` / ``documents.py``).
- ``write`` / ``owner`` denied → **403** only when the caller can READ the
  collection (it is public or shared to them): "you can't do that" is then
  honest and leaks nothing new. When the caller cannot read it either, the
  denial is the same **404** as the read path — otherwise the write endpoints
  would be an existence oracle for private collections (probe POST /v1/ingest
  with a guessed id: 403 = exists, 404 = doesn't), defeating the read path's
  leak-avoidance.

Read/write enforcement is active only when auth is *configured* (API keys or an
identity provider). Keyless-with-no-identity is the open dev/test path the rest
of the stack already treats as unauthenticated (``resolve_tenant``: "the API is
open"), and production forbids it (``require_durable_backends`` demands
``api_keys``). The owner-gated ``DELETE /v1/collections`` is **always** enforced:
it replaced a route-level ``require_role(admin)`` that already gated keyless
callers, so dropping the gate there would be a regression. The per-chunk
``tenant_id`` filter and the ``TENANT_COLLECTIONS`` allowlist stay in force
underneath, unchanged — defence in depth (ADR-0003 decision 3).

The tenant collection set (``TENANT_COLLECTIONS``) comes BEFORE the ACL on every
route that takes a collection id, read or management: ownership and grants
INTERSECT the set, they never widen it. :func:`check_collection_set` is the one
gate for a caller-named id, and :func:`resolve_managed` is the one resolver of
the owner-gated management routes (set → registry → owner decision), so a
listed tenant gets the unknown-collection answer for every id outside its set
whatever the ACL says about that id.
"""
from __future__ import annotations

import logging
from typing import Any, Literal

from fastapi import HTTPException

from ragstack.acl_store import (
    GRANTEE_GROUP,
    GRANTEE_USER,
    PERM_OWNER,
    PERM_READ,
    PUBLIC_GROUP,
    AclStore,
    OwnerQuotaExceededError,
    ShareInvariantError,
    get_acl_store,
)
from ragstack.api.collections import CollectionEntry, CollectionRegistry
from ragstack.api.lifecycle import enforce_lifecycle
from ragstack.api.security import Principal
from ragstack.authz import (
    Action,
    AuthzUnavailable,
    resolve_access,
    resolve_read_many,
    resolve_write_many,
)
from ragstack.collection_store import RESERVED_COLLECTION_ID
from ragstack.config import settings
from ragstack.identity import get_identity_provider
from ragstack.observability.context import current_context
from ragstack.tenancy import allowed_collection_ids

log = logging.getLogger(__name__)

_DENY_STATUS: dict[str, int] = {"read": 404, "write": 403, "owner": 403}


def auth_configured() -> bool:
    """True when the deployment authenticates callers — API keys are set, or an
    identity provider is on. Keyless-and-no-identity is the open dev/test path;
    read/write ownership enforcement is a no-op there, exactly as tenant auth is
    (``resolve_tenant``)."""
    return bool(settings.api_keys) or get_identity_provider() is not None


#: The 404 for a collection the SERVER chose (an omitted ``collection`` or the
#: pointer name, resolved for the caller) that the caller turns out not to be
#: able to see. It names no collection: echoing an id the caller never named
#: would tell them about a collection they were never shown. Defined here so
#: :func:`enforce_access` can raise it; :mod:`ragstack.api.default_collection`
#: re-exports it for its own empty-readable-set 404.
NO_ACCESSIBLE_COLLECTION = "no collection is accessible to this caller"

#: Why a collection 404 was raised, for the server log only (#1029): ``miss``
#: the registry does not know the id, ``deny`` it exists (or may) but the caller
#: may not see it (ACL or the tenant allowlist).
NotFoundReason = Literal["miss", "deny"]


def _log_not_found(reason: NotFoundReason, named: str | None, resolved: str | None) -> None:
    """One server-side line per collection 404, so support can tell a typo
    (``reason=miss``) from lost access (``reason=deny``). The response body is
    the same for both by design; this line is the only place they differ."""
    ctx = current_context()
    log.info(
        "collection 404: reason=%s collection=%r resolved=%r request_id=%s",
        reason,
        named,
        resolved if resolved is not None else named,
        ctx.request_id if ctx is not None else "-",
    )


def unknown_collection(
    collection_id: str, *, reason: NotFoundReason, resolved: str | None = None
) -> HTTPException:
    """The ONE 404 for a collection the caller may not see (#1029).

    Raised for an id the registry does not know AND for one the caller cannot
    read (:func:`enforce_access`). The two must be byte-identical: the same
    status with different text would tell a caller which private ids exist.
    Every route that answers "no such collection" for a caller-named id raises
    this rather than formatting its own message.

    ``collection_id`` is the id the CALLER named, never a resolved canonical id
    (``default`` resolves to the pointer target, which the caller may never have
    been shown). ``reason`` and ``resolved`` go to the server log only."""
    _log_not_found(reason, collection_id, resolved)
    return HTTPException(
        status_code=404,
        detail=f"unknown collection {collection_id!r}; see GET /v1/collections",
    )


def _unavailable() -> HTTPException:
    return HTTPException(
        status_code=503,
        detail="authorization store unavailable; refusing to serve (fail closed)",
    )


def in_collection_set(
    registry: CollectionRegistry, collection_id: str, tenant: str
) -> bool:
    """Is ``collection_id`` inside ``tenant``'s collection set?

    Always true for a tenant ``TENANT_COLLECTIONS`` does not list (and when the
    mapping is empty). A listed tenant's set is its listed ids, with the pointer
    name expanded to the id it currently points at
    (:meth:`CollectionRegistry.permitted`). The rule is about the TENANT, not
    its role: a listed tenant is confined whatever role its key carries."""
    allowed = registry.permitted(
        allowed_collection_ids(tenant, settings.tenant_collections)
    )
    return allowed is None or collection_id in allowed


def check_collection_set(
    registry: CollectionRegistry, collection: str, tenant: str
) -> None:
    """The per-tenant ``TENANT_COLLECTIONS`` gate for an EXPLICITLY NAMED id.

    Unrestricted tenants pass. A restricted tenant may only name a collection in
    its set — else 404, the same body an unknown id gets, so membership isn't
    leaked. It runs BEFORE the registry lookup and the ACL decision on every
    route that takes a collection id, so an id outside the set answers the same
    whether or not it exists and whoever owns it.

    Explicit only: the implicit default is not this function's business. The
    one rule for an omitted ``collection`` lives in
    :mod:`ragstack.api.default_collection`."""
    if not in_collection_set(registry, collection, tenant):
        raise unknown_collection(collection, reason="deny")


def owner_quota_exceeded_response(e: OwnerQuotaExceededError) -> HTTPException:
    """The one 409 shape for the per-owner quota (issue #290), shared by
    ``write_owner_row`` (create) and ``transfer_collection_owner`` (transfer)
    so the two acquisition sites can never disagree about what the caller sees.
    Structured ``detail`` (``owned``/``limit``), not just a message, so a caller
    can act on the numbers without parsing prose."""
    return HTTPException(
        status_code=409,
        detail={
            "error": "owner_quota_exceeded",
            "owned": e.owned,
            "limit": e.limit,
            "message": (
                f"already owns {e.owned} collection(s), at the quota of {e.limit} "
                "(MAX_COLLECTIONS_PER_OWNER); free one up (delete or transfer it "
                "away) before acquiring another"
            ),
        },
    )


async def _decide(
    principal: Principal, collection_id: str, action: Action, store: AclStore
):
    """resolve_access, mapping the fail-closed store error to a 503."""
    try:
        return await resolve_access(
            principal.tenant, principal.role, collection_id, action, store
        )
    except AuthzUnavailable as e:
        raise _unavailable() from e


async def enforce_access(
    principal: Principal,
    collection_id: str,
    action: Action,
    store: AclStore | None = None,
    *,
    named: str | None,
    lifecycle: bool = True,
) -> None:
    """Authorize ``action`` on ``collection_id`` for ``principal`` or raise.

    ``collection_id`` is the RESOLVED registry id the decision runs on;
    ``named`` is the id the CALLER supplied, which is all a 404 may echo
    (#1029). The two differ when the caller named the pointer (``default``) or
    omitted ``collection`` and the server picked one: pass ``named=None`` there,
    and a 404 then names no id at all (:data:`NO_ACCESSIBLE_COLLECTION`).
    Required, so a new caller has to decide which case it is.

    Raises :class:`HTTPException` — 404 (read denied, or a write/owner denial on
    a collection the caller can't read either), 403 (write/owner denied on a
    readable collection), or 503 (store unavailable). Returns ``None`` on allow.
    Read/write are skipped when auth is unconfigured; ``owner`` is always
    enforced (see the module docstring).

    An ALLOWED ``read``/``write`` then passes the collection LIFECYCLE gate
    (:mod:`ragstack.api.lifecycle`, #358): a ``dormant`` collection triggers
    one restore and answers 503 + ``Retry-After``, ``restoring`` is 503,
    ``lost`` is 409. It runs AFTER authorization on purpose — a lifecycle
    answer for a collection the caller may not read would be an existence
    oracle — and on both allow paths, including the keyless/open one, since
    dormancy is a property of the stores, not of who is asking. ``owner``
    actions (delete, share, transfer, the explicit restore) are never gated:
    managing a dormant collection must not require restoring it.

    ``lifecycle=False`` returns on allow WITHOUT running the gate, on both
    allow paths. It is for a caller that has a check of its own to run between
    the decision and the lifecycle step, and that caller must then call
    :func:`~ragstack.api.lifecycle.enforce_lifecycle` itself. The decision and
    every denial are the same either way."""
    gated = lifecycle and action != "owner"
    if action != "owner" and not auth_configured():
        if gated:
            await enforce_lifecycle(principal, collection_id, action)
        return
    store = store if store is not None else get_acl_store()
    decision = await _decide(principal, collection_id, action, store)
    if decision.allowed:
        if gated:
            await enforce_lifecycle(principal, collection_id, action)
        return
    if action != "read":
        # A write/owner denial is only reported as 403 when the caller could
        # read the collection anyway — otherwise 403-vs-404 is an existence
        # oracle for private collections (module docstring). With auth
        # unconfigured (the always-enforced `owner` action reaches here in
        # keyless dev) read enforcement is a no-op, i.e. everything is
        # readable — so the denial is the honest 403, never a fake 404.
        readable = (
            not auth_configured()
            or (await _decide(principal, collection_id, "read", store)).allowed
        )
        if readable:
            raise HTTPException(
                status_code=_DENY_STATUS[action],
                detail=f"you do not have {action} access to collection {collection_id!r}",
            )
    if named is None:
        _log_not_found("deny", None, collection_id)
        raise HTTPException(status_code=404, detail=NO_ACCESSIBLE_COLLECTION)
    raise unknown_collection(named, reason="deny", resolved=collection_id)


async def resolve_managed(
    registry: CollectionRegistry,
    principal: Principal,
    collection_id: str,
    store: AclStore | None = None,
) -> CollectionEntry:
    """The registry entry a MANAGEMENT route (restore, graph extraction, delete,
    list/create/revoke share, owner transfer) acts on, or raise.

    One order for all of them, applied to the id the caller named:

    1. the tenant collection set (:func:`check_collection_set`) — outside it,
       the unknown-collection 404;
    2. the registry — an unregistered id, the same 404;
    3. the ``owner`` decision (:func:`enforce_access`) — 404 when the caller
       cannot read the collection, 403 when it can read but does not own it,
       503 when the store cannot answer.

    Ownership INTERSECTS the collection set (ADR-0003 decision 3): a listed
    tenant manages only collections that are both in its set and owned by it.
    The pointer name is the route's own refusal and is expected to have been
    made before this call — this function is given a real id."""
    check_collection_set(registry, collection_id, principal.tenant)
    try:
        entry = registry.resolve(collection_id)
    except KeyError:
        raise unknown_collection(collection_id, reason="miss") from None
    await enforce_access(principal, entry.id, "owner", store, named=collection_id)
    return entry


async def can_read(
    registry: CollectionRegistry,
    principal: Principal,
    collection_id: str,
    store: AclStore | None = None,
) -> bool:
    """May ``principal`` READ ``collection_id`` — inside its tenant collection
    set AND allowed by the ACL? The yes/no form of the read path's rule, for a
    route that words an answer by what the caller may already know instead of
    refusing. An id outside the set is not readable and costs no store round
    trip; a store that cannot answer is the one 503."""
    if not in_collection_set(registry, collection_id, principal.tenant):
        return False
    store = store if store is not None else get_acl_store()
    return (await _decide(principal, collection_id, "read", store)).allowed


async def filter_readable(
    principal: Principal, entries: list[Any], store: AclStore | None = None
) -> list[Any]:
    """Keep only the ``entries`` (anything with an ``.id``) the principal may
    READ. A no-op when auth is unconfigured (the allowlist the caller already
    applied is the only filter in dev). Raises 503 if the store can't answer —
    a listing that silently dropped a readable collection would be a lie in the
    same family as failing open.

    Uses the seam's batch resolver (:func:`~ragstack.authz.resolve_read_many`):
    ONE ``grants_for_subject`` round-trip decides the whole listing, instead of
    ``owner_of`` + an identical grants query per entry (2·N store calls for the
    polled ``GET /v1/collections`` / ``GET /v1/stats/tenants``)."""
    if not auth_configured():
        return list(entries)
    store = store if store is not None else get_acl_store()
    try:
        decisions = await resolve_read_many(
            principal.tenant, principal.role, [e.id for e in entries], store
        )
    except AuthzUnavailable as e:
        raise _unavailable() from e
    return [e for e in entries if decisions[e.id].allowed]


async def filter_writable(
    principal: Principal, entries: list[Any], store: AclStore | None = None
) -> list[Any]:
    """Keep only the ``entries`` an implicit ingest may land in: those the
    principal may WRITE (today: owns, or is admin), plus any entry flagged
    ``is_shared_surface``.

    The mirror of :func:`filter_readable`, and it must stay one: a **no-op when
    auth is unconfigured** (keyless dev would otherwise start refusing every
    implicit upload the moment this landed), and a **503** when the store cannot
    answer — a picker that silently dropped a writable collection would route
    the caller's upload elsewhere, which is the #422 defect family rather than
    graceful degradation.

    THE SHARED-SURFACE EXEMPTION IS APPLIED HERE, not in ``authz.py``, and it
    keys on the ENTRY FLAG — never on "is this what the ``default`` pointer aims
    at". On the legacy shared surface, per-chunk ``tenant_id`` stamping is the
    write isolation and every caller writes into their own stripe, so demanding
    ownership there would lock every non-admin out of the flagship corpus. Point
    the pointer at a genuinely OWNED collection and the same exemption, keyed on
    the pointer instead, would let any reader of it ingest into somebody else's
    corpus just by omitting ``collection``. Hence the flag (#276, #422).

    Feed this the caller's VISIBLE entries (allowlist ∩ readable), not the whole
    registry: writability narrows visibility, it never widens it."""
    if not auth_configured():
        return list(entries)
    store = store if store is not None else get_acl_store()
    needs_acl = [e for e in entries if not getattr(e, "is_shared_surface", False)]
    decisions: dict[str, Any] = {}
    if needs_acl:
        try:
            decisions = await resolve_write_many(
                principal.tenant, principal.role, [e.id for e in needs_acl], store
            )
        except AuthzUnavailable as e:
            raise _unavailable() from e
    return [
        e
        for e in entries
        if getattr(e, "is_shared_surface", False) or decisions[e.id].allowed
    ]


async def write_owner_row(
    store: AclStore, collection_id: str, owner_subject: str, *, is_admin: bool = False
) -> None:
    """Grant ``owner`` of ``collection_id`` to ``owner_subject`` (also its own
    grantor). Called AFTER the registry entry is durably persisted, so the FK-by-
    convention holds.

    Raises rather than swallowing failure — a 201 whose owner row silently never
    landed is what used to leave a durable-but-ownerless collection for the next
    startup backfill to mis-classify. The caller (``POST /v1/collections``) rolls
    the create back and surfaces the error:

    - the id already has an active owner row for a DIFFERENT subject → **409**
      (residual ACL state / a concurrent claim — the id is not this caller's);
      the same subject already owning it is the idempotent success (a concurrent
      startup backfill repairing from the spec-recorded creator got there first);
    - the subject is already at or over ``MAX_COLLECTIONS_PER_OWNER`` → **409**
      with ``{owned, limit}`` (issue #290) — checked atomically, in the SAME
      transaction as the grant, by ``AclStore.grant(..., owner_quota=...)``, so
      it is not evadable by a caller racing this same code path. ``is_admin``
      exempts the caller from this quota only — ADR-0005 decision 5's per-tenant
      ``MAX_COLLECTIONS`` still applies to admins (that is physical protection
      for the store instances, not an authorization tier; this quota is);
    - any other store failure → **503** (fail closed, the #196 lesson)."""
    ep = getattr(store, "ensure_provisional", None)
    if ep is not None:
        try:
            # 'local' issuer for API-key / keyless subjects: a bearer subject
            # already got its users row on the auth path; this covers the rest so
            # the shares.granted_by / owner subject resolves to a real users row.
            await ep(owner_subject, "local")
        except Exception:  # noqa: BLE001 — an absent user row is not fatal to the grant
            log.warning(
                "owner-row: ensure_provisional(%s) failed", owner_subject, exc_info=True
            )
    owner_quota: int | None = None
    if is_admin:
        log.info(
            "owner-quota admin-bypass: subject=%s collection=%r", owner_subject, collection_id
        )
    elif settings.max_collections_per_owner > 0:
        owner_quota = settings.max_collections_per_owner
    try:
        await store.grant(
            collection_id, GRANTEE_USER, owner_subject, PERM_OWNER,
            granted_by=owner_subject, owner_quota=owner_quota,
        )
        return
    except OwnerQuotaExceededError as e:
        raise owner_quota_exceeded_response(e) from e
    except ShareInvariantError:
        try:
            existing = await store.owner_of(collection_id)
        except Exception as e:  # noqa: BLE001 — can't tell whose row it is → 503
            raise _unavailable() from e
        if existing == owner_subject:
            return  # already owned by the creator (idempotent) — success
        log.warning(
            "owner-row: %r already has an active owner (%s) != creator %s; "
            "refusing the create",
            collection_id, existing, owner_subject,
        )
        # Do not reveal WHO owns the residual state, nor that it belonged to a
        # since-deleted collection — that would turn create into an ownership
        # oracle. The caller only learns the id is unavailable to them.
        raise HTTPException(
            status_code=409,
            detail=(
                f"collection id {collection_id!r} is unavailable; choose a "
                "different id"
            ),
        ) from None
    except Exception as e:  # noqa: BLE001 — store outage: fail the create, closed
        log.warning(
            "owner-row: could not grant owner of %r to %s",
            collection_id, owner_subject, exc_info=True,
        )
        raise _unavailable() from e


async def revoke_collection_acl(
    store: AclStore, collection_id: str, actor: str
) -> int:
    """Soft-revoke EVERY active share of ``collection_id`` (owner row included).

    Run by ``DELETE /v1/collections`` *before* the registry entry goes away: the
    collection-id namespace is reusable, so ACL rows left behind would be
    inherited by whoever mints the same id next — a stale owner row hijacks the
    new collection, a stale ``public read`` row silently publishes it. Raises
    503 (fail closed) if the store can't answer; the delete then aborts with the
    registry entry intact, and a retry is safe (revocation is idempotent).
    Returns the number of rows revoked."""
    try:
        revoked = 0
        # revoke() cascades along granted_by chains, so later roots may already
        # be gone by the time we reach them — re-check via the returned rows
        # rather than assuming one revoke per share.
        for share in await store.shares_for(collection_id):
            revoked += len(await store.revoke(share.id, revoked_by=actor))
        return revoked
    except HTTPException:
        raise
    except Exception as e:  # noqa: BLE001 — any store failure: abort the delete
        raise _unavailable() from e


async def _try_grant(
    store: AclStore, collection_id: str, grantee_type: str, grantee_id: str, permission: str
) -> None:
    """Idempotent backfill grant: a duplicate active grant / second owner is the
    concurrency-safe no-op the partial unique indexes turn a race into, not a
    crash. Any other error is logged and skipped so one bad row can't abort boot."""
    try:
        await store.grant(
            collection_id, grantee_type, grantee_id, permission,
            granted_by="system:backfill",
        )
    except ShareInvariantError:
        pass  # already granted (or a concurrent backfill won) — nothing to do
    except Exception:  # noqa: BLE001 — backfill is best-effort per collection
        log.warning(
            "backfill: grant %s:%s %s on %r failed",
            grantee_type, grantee_id, permission, collection_id, exc_info=True,
        )


async def _warn_if_over_owner_quota(store: AclStore, subject: str, collection_id: str) -> None:
    """Backfill NEVER refuses (it repairs existing state at boot; failing here
    would fail the boot), but the per-owner quota's existence would otherwise be
    silently defeated by whatever ownership the backfill repairs or assigns —
    log instead, per issue #290's task spec. Best-effort: a count failure is not
    worth aborting startup over."""
    limit = settings.max_collections_per_owner
    if limit <= 0:
        return
    try:
        owned = await store.count_owned(subject)
    except Exception:  # noqa: BLE001 — accounting only, never fatal to boot
        log.warning("backfill: count_owned(%s) failed", subject, exc_info=True)
        return
    if owned > limit:
        log.warning(
            "acl backfill: owner %s now owns %d collection(s) (quota %d) after "
            "granting owner of %r; backfill never refuses",
            subject, owned, limit, collection_id,
        )


async def _legacy_surface_unpublished(store: AclStore) -> bool | None:
    """Was the settings-derived surface UN-published under the pointer name
    ``default`` — the id a pre-#276 registry kept its ACL rows under?

    Decided on the LATEST public-read row under the old id: revoked → the
    owner's last word was to un-publish (``True``); active → it was public
    (``False``); no such row → no opinion (``False``). Soft revocation keeps
    every row, so "any revoked row exists" would misread un-publish → re-publish
    as un-published. ``None`` means the lookback itself FAILED: the caller must
    not publish on that boot — defaulting to publish on the error path would be
    the #275 leak by way of a store hiccup on exactly the first post-upgrade
    boot."""
    try:
        rows = await store.shares_for(RESERVED_COLLECTION_ID, include_revoked=True)
    except Exception:  # noqa: BLE001 — never abort startup; but never publish blind
        log.warning("backfill: legacy %r history unavailable", RESERVED_COLLECTION_ID,
                    exc_info=True)
        return None
    public = [
        r for r in rows
        if r.grantee_type == GRANTEE_GROUP
        and r.grantee_id == PUBLIC_GROUP
        and r.permission == PERM_READ
    ]
    if not public:
        return False
    latest = max(public, key=lambda r: (r.granted_at, r.id))
    return bool(latest.revoked_at)


async def backfill_collection_owners(
    registry: Any, store: AclStore, owner_subject: str
) -> int:
    """Reconcile the ACL rows of every registry collection at startup
    (ADR-0004 decision 4). Idempotent and concurrency-safe — run on every boot.

    The registry entry's spec-recorded creator (``CollectionSpec.owner``,
    surfaced as ``entry.owner``) is the positive marker that decides what an
    *ownerless* collection is — absence of an owner row alone cannot, because a
    collection whose owner-row write was lost (crash window, memory ACL backend
    restart) is also ownerless, and publishing it would be a fail-open:

    - ``entry.owner`` **set** (created via ``POST /v1/collections`` after
      ownership existed): if no owner row was ever written, REPAIR it — grant
      ``owner`` back to the recorded creator. Never granted ``public`` read:
      the collection was private by default and stays private.
    - ``entry.owner`` **empty** (legacy: predates ownership, hand-authored, or
      the settings-derived default entry): it was world-readable before
      ownership existed, so it gets ``owner`` = ``owner_subject`` (the
      configured ``acl_backfill_owner``, reassignable later) and ``read`` to
      ``public``.

    Each grant is keyed on its own row's FULL history (``include_revoked``),
    not on the owner row's presence: a crash between the owner grant and the
    public-read grant is retried on the next boot, while a *deliberately
    revoked* row (un-publishing is revoking the public row; ownership moves by
    transfer) is never resurrected. Returns the number of collections whose
    rows were touched."""
    ep = getattr(store, "ensure_provisional", None)
    if ep is not None:
        try:
            await ep(owner_subject, "system")
        except Exception:  # noqa: BLE001
            log.warning(
                "backfill: ensure_provisional(%s) failed", owner_subject, exc_info=True
            )
    backfilled = 0
    for entry in registry.entries():
        try:
            history = await store.shares_for(entry.id, include_revoked=True)
        except Exception:  # noqa: BLE001 — a store hiccup must not abort startup
            log.warning(
                "backfill: shares_for(%r) failed; skipping", entry.id, exc_info=True
            )
            continue
        ever_owner = any(r.permission == PERM_OWNER for r in history)
        ever_public_read = any(
            r.grantee_type == GRANTEE_GROUP
            and r.grantee_id == PUBLIC_GROUP
            and r.permission == PERM_READ
            for r in history
        )
        if not ever_public_read and getattr(entry, "is_shared_surface", False):
            # #276 moved the settings-derived surface from the synthetic id
            # `default` to its real (physical) id, so its ACL history starts
            # over under the new id — and "never granted public read" would
            # then re-publish a corpus whose owner deliberately UN-published it
            # under the old id (#276's hazard 4, mirrored). Only the publish
            # decision looks back, at the LATEST public-read row under the old
            # id; the owner row is written under the new id as usual, and
            # moving the old rows themselves is the merge script's job. A
            # failed lookback skips the publish for this boot (retried next
            # boot) rather than publishing blind.
            unpublished = await _legacy_surface_unpublished(store)
            if unpublished is None:
                log.warning(
                    "acl backfill: NOT publishing %r this boot — the legacy %r "
                    "history could not be read, so whether it was un-published "
                    "is unknown; retried on the next boot (#276)",
                    entry.id, RESERVED_COLLECTION_ID,
                )
                ever_public_read = True  # treat as decided: no grant this boot
            elif unpublished:
                log.info(
                    "acl backfill: NOT publishing %r — its public-read grant was "
                    "revoked under the legacy %r id; un-publishing survives the "
                    "rename (#276)",
                    entry.id, RESERVED_COLLECTION_ID,
                )
                ever_public_read = True
        touched = False
        creator = getattr(entry, "owner", "") or ""
        if creator:
            # Post-ownership collection: repair a lost owner row to the recorded
            # creator; NEVER publish it.
            if not ever_owner:
                await _try_grant(store, entry.id, GRANTEE_USER, creator, PERM_OWNER)
                log.info(
                    "acl backfill: repaired lost owner row of %r → %s (private)",
                    entry.id, creator,
                )
                await _warn_if_over_owner_quota(store, creator, entry.id)
                touched = True
        else:
            # No recorded creator. Distinguish a genuinely pre-ownership legacy
            # collection from an owned one whose spec.owner was lost: a REAL
            # subject actively owning it (anyone other than the backfill owner)
            # means the collection is owned, not legacy — publishing it would be a
            # fail-open, so leave it entirely alone.
            active_owner = next(
                (r.grantee_id for r in history
                 if r.permission == PERM_OWNER and not r.revoked_at),
                None,
            )
            is_legacy = active_owner in (None, owner_subject)
            if is_legacy:
                # World-readable before ownership existed. Grant the backfill owner
                # if it has none yet, and (re)grant public read unless it was ever
                # granted — the `history`-over-all-rows check never resurrects a
                # deliberately revoked (un-published) grant.
                if not ever_owner:
                    await _try_grant(
                        store, entry.id, GRANTEE_USER, owner_subject, PERM_OWNER
                    )
                    await _warn_if_over_owner_quota(store, owner_subject, entry.id)
                    touched = True
                if not ever_public_read:
                    await _try_grant(
                        store, entry.id, GRANTEE_GROUP, PUBLIC_GROUP, PERM_READ
                    )
                    touched = True
        if touched:
            backfilled += 1
    if backfilled:
        log.info(
            "acl backfill: reconciled ACL rows of %d collection(s) (legacy → "
            "owner=%s + public read; spec-owned → repaired private owner)",
            backfilled, owner_subject,
        )
    return backfilled


# --------------------------------------------------------------------------- #
# Chunk cap (#291): is this collection USER-CREATED? (read-only helper)
# --------------------------------------------------------------------------- #


async def _subject_is_admin(subject: str) -> bool:
    """Does ``subject`` hold the admin role by any of the deployment's role
    sources — ``ADMIN_SUBJECTS``, an admin API key mapped to this tenant (or
    the keyless default tenant under an admin ``default_role``), or a stored
    ``users.role`` grant? The stored lookup fails CLOSED (``False``), which for
    the chunk cap is the safe direction: an owner that cannot be confirmed as
    admin is treated as a user and the cap applies (refusal is recoverable;
    unbounded growth is not)."""
    from ragstack.api.security import (
        ROLE_ADMIN,
        _stored_role_is_admin,
        admin_subject_allowlist,
        normalize_role,
    )
    from ragstack.tenancy import DEFAULT_TENANT

    if subject in admin_subject_allowlist():
        return True
    if not settings.api_keys:
        if subject == DEFAULT_TENANT and normalize_role(settings.default_role) == ROLE_ADMIN:
            return True
    else:
        # Mirrors _principal_from_key: a key absent from api_key_roles gets
        # default_role, so under default_role=admin every mapped tenant is admin.
        for key in settings.api_keys:
            role = settings.api_key_roles.get(key, settings.default_role)
            if (
                normalize_role(role) == ROLE_ADMIN
                and settings.api_key_tenants.get(key, DEFAULT_TENANT) == subject
            ):
                return True
    return await _stored_role_is_admin(subject)


async def is_user_created(collection_id: str, store: AclStore | None = None) -> bool:
    """Is ``collection_id`` a USER-CREATED collection for the per-collection
    chunk cap (#291)? True when it has an active owner row (the row
    :func:`write_owner_row` grants at create) AND that owner is not an admin:
    not the backfill owner (``acl_backfill_owner`` — a legacy/curated corpus),
    and not an admin by any role source (:func:`_subject_is_admin`). Ownership
    is read live, so a transfer to a user brings the cap with it.

    Read-only, and it fails TOWARD the cap: an ACL store that cannot answer
    makes the collection count as user-created (the job is refused only if it
    would actually cross the cap — nothing is lost, and a retry succeeds once
    the store is back), because the alternative — an outage silently lifting a
    quota — is the fail-open the rest of this module refuses."""
    store = store if store is not None else get_acl_store()
    try:
        owner = await store.owner_of(collection_id)
    except Exception:  # noqa: BLE001 — unknown ownership: the cap applies
        log.warning(
            "chunk cap: owner_of(%r) failed; treating the collection as user-created",
            collection_id, exc_info=True,
        )
        return True
    if not owner or owner == settings.acl_backfill_owner:
        return False
    return not await _subject_is_admin(owner)
