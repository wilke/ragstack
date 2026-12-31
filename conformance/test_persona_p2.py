"""Conformance: the P2 persona — a caller who cannot read the tenant default (#405).

Every conformance principal before this file could read the collection the
registry pointer names. That is why #419 ("omitting ``collection`` 404s for a
caller whose readable set excludes the pointer target") and #420 shipped: the
branch was unreachable from any suite, so no amount of green proved anything
about it. The matrix (``docs/testing/use-case-matrix.md``) marks rows **B6a**,
**F1**, **F6** ⚠️ with the note *"P2 is inexpressible in conformance"*. This
file is that note being retired.

The persona and its vacuity guard live in ``conftest.py`` /
``personas.py``; read those first — the assertions here are only meaningful
because the fixture proved, over HTTP, that the caller really is P2.

**Python-authoritative in phase 1.** The persona's collection is made through
the write path, which in phase 1 only Python serves; the fixture skips when the
write implementation (``write_impl``) is not Python.

Still blocked, and deliberately not faked here:

* **A4** (job status is not readable across tenants) is no longer blocked: every
  keyed principal maps to its own subject, so P2 and B are both foreign to P1.
  It lives in ``test_job_scope.py`` (#628).
* **C7** (an oversized/wrong-type upload is refused) needs C1: conformance
  still never uploads a file.
* **E1** (an evicted collection answers 503 + Retry-After) needs a real
  eviction; ``test_collections.py``'s only eviction call is ``dry_run``.
"""

from __future__ import annotations

import httpx
import pytest

from conftest import skip_no_credential
from personas import P2_COLLECTION_PREFIX

pytestmark = pytest.mark.asyncio


# --------------------------------------------------------------------------- #
# B6a / F6 — the listing and the implicit query target agree, for a caller who
# cannot read the pointer
# --------------------------------------------------------------------------- #
@pytest.mark.needs_write
async def test_p2_advertised_default_is_readable_and_is_not_the_pointer(
    caller_without_default_access,
) -> None:
    """``GET /v1/collections`` must advertise a ``default`` P2 can actually use.

    The #419 lie in one assertion: the field is contract-documented as *"the id
    served when a request omits ``collection``"*, so advertising the tenant
    pointer to a caller who gets a 404 when they use it is a conformance
    violation, not an open semantic question.
    """
    p2 = caller_without_default_access
    resp = await p2.client.get("/v1/collections", headers=p2.headers)
    assert resp.status_code == 200, resp.text
    body = resp.json()
    ids = [c["id"] for c in body["collections"]]

    assert body["default"] != p2.default_id, (
        f"P2's advertised default is the registry pointer {p2.default_id!r}, "
        "which P2 cannot read — the #419 defect exactly"
    )
    assert body["default"] in ids, (
        f"advertised default {body['default']!r} is not among the collections "
        f"P2 was shown ({ids}); the caller is being pointed at something they "
        "cannot select"
    )


#: A chunk id no corpus holds. ``GET /v1/chunks`` returns an empty list for an
#: EMPTY ``ids`` **without resolving a collection at all** (query.py's early
#: return), so a probe with no ids would 200 on any server and prove nothing —
#: the vacuity trap this issue is about, one endpoint down. A non-empty ids list
#: forces the resolution and keeps the response empty.
_PROBE_CHUNK_ID = "___conformance_p2_probe___"


#: The 404 detail a caller with an EMPTY readable set gets
#: (``api/default_collection.py::NO_ACCESSIBLE_COLLECTION``). P2's readable set
#: is not empty, so seeing this phrase means the resolution went down the wrong
#: branch — which is #419 exactly.
_NO_ACCESSIBLE = "no collection is accessible to this caller"


@pytest.mark.needs_write
async def test_p2_naming_the_pointer_target_is_a_404(
    caller_without_default_access,
) -> None:
    """The control arm for everything below: P2 really cannot read ``D``.

    ``GET /v1/chunks`` with an explicit ``collection`` refuses at the ownership
    seam, before any store is touched, so this holds whether or not the run has
    a live vector backend. If it ever returned 200 the persona would be a P1 and
    every other assertion in this file would be passing for free.
    """
    p2 = caller_without_default_access
    resp = await p2.client.get(
        f"/v1/chunks?ids={_PROBE_CHUNK_ID}&collection={p2.default_id}",
        headers=p2.headers,
    )
    assert resp.status_code == 404, (
        f"P2 named the pointer target {p2.default_id!r} explicitly and got "
        f"{resp.status_code}, not 404 — so P2 CAN read it, and this file's "
        f"other assertions prove nothing: {resp.text}"
    )


@pytest.mark.needs_write
async def test_p2_omitted_collection_is_not_the_419_404(
    caller_without_default_access,
) -> None:
    """#419's regression test at the C layer: ``POST /v1/query`` with no
    ``collection`` must not refuse a caller who *has* a readable collection.

    The defect was that the query path resolved the GLOBAL registry pointer and
    then 404'd on the ownership seam — telling the caller, by id, that a
    collection they had never been shown did not exist. The assertion is about
    the **resolution**, not about retrieval quality: a self-booted in-memory
    run has a stub embedder, so nothing here says what the hits are. But the
    query must ANSWER (200): P2's own collection is served by the configured
    backends like every other, so a 5xx from the store is a real failure. (It
    used to be hedged as "the backend may be unreachable" because a user
    collection on the in-memory boot got a Qdrant client at a dead URL — #392.)
    What must never happen is a refusal that says P2 has nothing to read, or
    that names ``D``.
    """
    p2 = caller_without_default_access
    resp = await p2.client.post(
        "/v1/query", json={"query": "conformance p2 implicit-target probe"},
        headers=p2.headers,
    )
    assert resp.status_code != 404, (
        "POST /v1/query with `collection` omitted 404'd a caller who owns "
        f"{p2.readable_id!r} — the #419 defect: {resp.text}"
    )
    assert resp.status_code == 200, (
        f"POST /v1/query with `collection` omitted resolved to P2's own "
        f"{p2.readable_id!r} but answered {resp.status_code}: the collection's "
        f"store could not serve a read (#392): {resp.text[:400]}"
    )
    assert _NO_ACCESSIBLE not in resp.text, (
        f"the server answered {resp.status_code} with the empty-readable-set "
        f"refusal, but P2 can read {p2.readable_id!r}: {resp.text}"
    )
    assert p2.default_id not in resp.text, (
        f"the response names {p2.default_id!r}, an id P2 was never shown by "
        f"GET /v1/collections: {resp.text[:400]}"
    )


# --------------------------------------------------------------------------- #
# F1 — a collection I cannot read is refused, leak-safely
# --------------------------------------------------------------------------- #
@pytest.mark.needs_write
async def test_p2_query_naming_the_pointer_target_is_refused(
    caller_without_default_access,
) -> None:
    """Create as A, call as B: the read denial is a **404**, never a 403.

    ``api/access.py`` makes this explicit — a 403 would be an existence oracle
    for private collections (403 = exists, 404 = does not), so a read the caller
    may not perform is indistinguishable from an unknown id.
    """
    p2 = caller_without_default_access
    resp = await p2.client.post(
        "/v1/query",
        json={"query": "conformance p2 probe", "collection": p2.default_id},
        headers=p2.headers,
    )
    assert resp.status_code == 404, (
        f"querying {p2.default_id!r} as a caller with no grant on it returned "
        f"{resp.status_code}, expected 404: {resp.text}"
    )


@pytest.mark.needs_write
async def test_p2_private_collection_is_invisible_to_another_non_admin(
    caller_without_default_access, nonadmin_headers: dict[str, str],
) -> None:
    """P2's own collection must be neither listed nor queryable by another
    authenticated non-admin.

    The second half of the same seam: the first test proves P2 is kept out of
    somebody else's collection, this one proves somebody else is kept out of
    P2's. Both arms matter — a filter that is applied in one direction only
    reads as working right up until the day it does not.
    """
    p2 = caller_without_default_access
    if not nonadmin_headers:
        skip_no_credential(
            "needs a SECOND authenticated non-admin (RAGSTACK_API_KEY_NONADMIN) "
            "to prove P2's collection is private FROM somebody"
        )
    other_headers = nonadmin_headers
    assert other_headers != p2.headers, (
        "RAGSTACK_API_KEY_NONADMIN and RAGSTACK_API_KEY_P2 hold the SAME value; "
        "this test would be asking whether P2 can see P2's own collection. That "
        "collapse — two names for one principal — is the #405 defect itself."
    )

    listing = await p2.client.get("/v1/collections", headers=other_headers)
    assert listing.status_code == 200, listing.text
    assert p2.readable_id not in {c["id"] for c in listing.json()["collections"]}, (
        f"{p2.readable_id!r} is owned by P2 and shared with nobody, yet it "
        "appears in another non-admin's listing"
    )

    named = await p2.client.post(
        "/v1/query",
        json={"query": "conformance cross-principal probe", "collection": p2.readable_id},
        headers=other_headers,
    )
    assert named.status_code == 404, (
        f"a non-owner naming {p2.readable_id!r} got {named.status_code}, "
        f"expected 404: {named.text}"
    )


#: An id no server registers. Prefixed like the rest of this file's litter so a
#: body naming it is recognisably the suite's probe.
_UNKNOWN_COLLECTION = f"{P2_COLLECTION_PREFIX}no-such-collection"

#: (label, method, path, json body); ``{cid}`` is the collection id. Each route
#: answers a caller-named collection it cannot see with a 404, and none of them
#: acts on a 404: the owner routes resolve the id and run the ownership check
#: before they touch anything.
_COLLECTION_404_ROUTES = [
    ("query", "POST", "/v1/query", {"query": "conformance 404 probe", "collection": "{cid}"}),
    ("chunks", "GET", f"/v1/chunks?ids={_PROBE_CHUNK_ID}&collection={{cid}}", None),
    ("list-shares", "GET", "/v1/collections/{cid}/shares", None),
    ("revoke-share", "DELETE", "/v1/collections/{cid}/shares/conf-p2-no-such-share", None),
    ("transfer-owner", "POST", "/v1/collections/{cid}/owner", {"subject": "conf-p2-nobody"}),
]


@pytest.mark.needs_write
@pytest.mark.parametrize(
    "label,method,path,body",
    _COLLECTION_404_ROUTES,
    ids=[r[0] for r in _COLLECTION_404_ROUTES],
)
async def test_p2_unknown_and_unreadable_collections_have_one_404_body(
    caller_without_default_access, label, method, path, body,
) -> None:
    """An unknown id and an existing id P2 cannot read give the SAME 404 body
    (#1029), byte for byte once the echoed id is masked.

    The status alone is not enough: the owner routes used to answer a registry
    miss with ``unknown collection 'x'`` and an unreadable collection with
    ``unknown collection 'x'; see GET /v1/collections``, so the text told P2
    which private ids exist. The body names the id the caller supplied and
    nothing else, so masking that id must leave two identical byte strings.
    """
    p2 = caller_without_default_access

    async def ask(cid: str) -> httpx.Response:
        payload = (
            {k: v.format(cid=cid) if isinstance(v, str) else v for k, v in body.items()}
            if body is not None
            else None
        )
        return await p2.client.request(
            method, path.format(cid=cid), json=payload, headers=p2.headers
        )

    unreadable = await ask(p2.default_id)
    unknown = await ask(_UNKNOWN_COLLECTION)
    assert unreadable.status_code == 404, (
        f"{label}: P2 naming {p2.default_id!r} got {unreadable.status_code}, "
        f"expected 404: {unreadable.text}"
    )
    assert unknown.status_code == 404, (
        f"{label}: naming the unknown id {_UNKNOWN_COLLECTION!r} got "
        f"{unknown.status_code}, expected 404: {unknown.text}"
    )
    mask = b"<COLLECTION>"
    assert unreadable.content.replace(p2.default_id.encode(), mask) == (
        unknown.content.replace(_UNKNOWN_COLLECTION.encode(), mask)
    ), (
        f"{label}: the 404 for a collection P2 cannot read ({unreadable.content!r}) "
        f"differs from the 404 for an unknown id ({unknown.content!r}) — the "
        "body is an existence oracle for private collections"
    )


#: The owner routes addressed by the pointer name. Each refuses ``default``
#: before resolving it (409 naming no id); none acts on the refusal.
_POINTER_NAME_OWNER_ROUTES = [
    ("list-shares", "GET", "/v1/collections/default/shares", None),
    ("revoke-share", "DELETE", "/v1/collections/default/shares/conf-p2-no-such-share", None),
    ("transfer-owner", "POST", "/v1/collections/default/owner", {"subject": "conf-p2-nobody"}),
]


@pytest.mark.needs_write
@pytest.mark.parametrize(
    "label,method,path,body",
    _POINTER_NAME_OWNER_ROUTES,
    ids=[r[0] for r in _POINTER_NAME_OWNER_ROUTES],
)
async def test_p2_pointer_name_on_owner_routes_never_names_the_target(
    caller_without_default_access, label, method, path, body,
) -> None:
    """``GET /v1/collections/default/shares`` resolved ``default`` to the
    pointer target and ran the ownership check on it, so P2 (who cannot read
    the target) got ``unknown collection '<target id>'; ...`` — the real id of
    a collection P2 was never shown. Every owner route must refuse the pointer
    name instead, with a body that names no id."""
    p2 = caller_without_default_access
    resp = await p2.client.request(method, path, json=body, headers=p2.headers)
    assert resp.status_code == 409, (
        f"{label}: P2 addressing the pointer name got {resp.status_code}, "
        f"expected the 409 refusal: {resp.text}"
    )
    assert p2.default_id not in resp.text, (
        f"{label}: the response names the pointer target {p2.default_id!r}, an id "
        f"P2 cannot read: {resp.text}"
    )


# --------------------------------------------------------------------------- #
# F6, the documents surface — the drift this persona found, now closed
# --------------------------------------------------------------------------- #
@pytest.mark.needs_write
async def test_p2_can_list_documents(caller_without_default_access) -> None:
    """A caller with a readable collection can list its documents.

    This landed as a ``strict`` xfail: on this persona's first run it exposed
    #450 — ``GET /v1/documents`` resolved the GLOBAL registry pointer instead of
    the caller-aware default that ``GET /v1/collections``, ``/v1/query``,
    ``/v1/retrieve`` and ``/v1/chunks`` have shared since #419, so P2, who owns
    a perfectly readable collection, could not list documents at all and was
    told about an id it was never shown.

    **The xfail was removed by #422 PR-2, which fixed it.** ``list_documents``
    (and ``DELETE /v1/documents/{doc_id}``) now call ``resolve_default_entry``,
    the same symbol as the other implicit paths. ``strict=True`` is exactly what
    made this a handoff rather than a stale note: the day the defect died, this
    file went red and the marker had to go. This is now a plain regression test
    — the C-layer proof that the documents surface is caller-aware."""
    p2 = caller_without_default_access
    resp = await p2.client.get("/v1/documents?limit=1", headers=p2.headers)
    assert resp.status_code == 200, (
        f"P2 owns {p2.readable_id!r} but GET /v1/documents returned "
        f"{resp.status_code}: {resp.text}"
    )
    assert p2.default_id not in resp.text, (
        "the response names the registry pointer target, an id P2 was never "
        "shown by GET /v1/collections"
    )


# --------------------------------------------------------------------------- #
# The stats surface, as P2
# --------------------------------------------------------------------------- #
@pytest.mark.needs_write
async def test_p2_tenant_scope_is_its_own(caller_without_default_access) -> None:
    """``GET /v1/stats/tenants`` reports P2's own scope, unconfined.

    ``restricted_to: null`` is the black-box observation the fixture uses to
    prove no ``TENANT_COLLECTIONS`` allowlist is what makes P2 look restricted
    (plan amendment A4). Asserted here as well as in the fixture so the
    *contract* — null means unconfined — is pinned by a named test and not only
    by a precondition somebody could relax.
    """
    p2 = caller_without_default_access
    resp = await p2.client.get("/v1/stats/tenants", headers=p2.headers)
    assert resp.status_code == 200, resp.text
    body = resp.json()
    assert body["restricted_to"] is None, (
        f"restricted_to={body['restricted_to']!r}; P2 must be limited by "
        "OWNERSHIP, not by a TENANT_COLLECTIONS allowlist"
    )
    assert body["role"] != "admin", "P2 must not be admin"
    assert body["auth_enabled"] is True, "the server must be key-protected"


@pytest.mark.needs_write
async def test_p2_is_refused_the_admin_surface(
    caller_without_default_access,
) -> None:
    """403, not 404 and not 200: P2 is authenticated, just not admin."""
    p2 = caller_without_default_access
    resp = await p2.client.get("/v1/config", headers=p2.headers)
    assert resp.status_code == 403, f"expected 403, got {resp.status_code}: {resp.text}"


@pytest.mark.needs_write
async def test_httpx_client_defaults_do_not_mask_the_persona(
    caller_without_default_access,
) -> None:
    """The persona's client must not be carrying the suite's default key.

    Not paranoia: the bug this whole issue is about was two env vars holding one
    value, and the near-miss while fixing it was httpx MERGING the shared
    ``client`` fixture's ``X-API-Key`` into requests that passed
    ``headers={}``. If the persona's client ever inherited the admin key, every
    assertion in this file would pass through the admin bypass and prove
    nothing.
    """
    p2 = caller_without_default_access
    assert "x-api-key" not in {h.lower() for h in p2.client.headers}, (
        "the persona client has a default X-API-Key; httpx merges client "
        "headers into every request, so the persona's own key may not be the "
        "one that authenticated"
    )
    resp = await p2.client.get("/v1/collections")
    assert resp.status_code == 401, (
        f"the persona client sent no key and got {resp.status_code}, not 401 — "
        "it is authenticating as somebody"
    )
    assert isinstance(p2.client, httpx.AsyncClient)
