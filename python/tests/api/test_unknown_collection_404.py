"""One 404 body for an unknown collection and an unreadable one (#1029).

``api/access.enforce_access`` answers a collection the caller may not read with
the 404 an unknown id gets: same status, same body. Both are built in one place
(``api/access.unknown_collection``), and every route that answers "no such
collection" for a caller-named id raises it.

Each case below asks the same route twice as a non-owner who cannot read the
private collection: once naming it, once naming an id that is not registered.
The bodies must match byte for byte once the echoed id is masked (the body
names the id the caller supplied, and nothing else). Both ids are the same
length and need no quoting, so the mask is the only difference allowed.
"""
from __future__ import annotations

import pytest
from fastapi import HTTPException

from ragstack.acl_store import GRANTEE_USER, PERM_OWNER, get_acl_store
from ragstack.api import security
from ragstack.api.access import unknown_collection
from ragstack.api.collections import CollectionEntry, CollectionRegistry
from ragstack.api.main import app
from ragstack.api.security import ROLE_ADMIN, ROLE_USER
from tests.api.conftest import SHARED_ID, upload_text

pytestmark = pytest.mark.asyncio

KEYS = {"owner": "k-owner", "stranger": "k-stranger", "admin": "k-admin"}

#: Registered, owned by ``owner``, shared with nobody: unreadable to ``stranger``.
PRIVATE = "priv-coll"
#: Not registered at all. Same length as PRIVATE, so masking cannot hide a
#: length difference.
UNKNOWN = "nope-coll"
MASK = b"<ID>"


@pytest.fixture(autouse=True)
def _principals(monkeypatch):
    monkeypatch.setattr(security.settings, "api_keys", list(KEYS.values()))
    monkeypatch.setattr(
        security.settings,
        "api_key_tenants",
        {"k-owner": "owner", "k-stranger": "stranger", "k-admin": "admin"},
    )
    monkeypatch.setattr(security.settings, "api_key_roles", {"k-admin": ROLE_ADMIN})
    monkeypatch.setattr(security.settings, "default_role", ROLE_USER)


def _entry(cid: str, default: bool = False) -> CollectionEntry:
    from tests.api.conftest import _StateRetriever

    return CollectionEntry(
        id=cid, label=cid, collection=cid, model="test-model", dim=4,
        chunk_method="fixed", chunk_size=None, chunk_overlap=None, chunk_params={},
        is_shared_surface=default, retriever=_StateRetriever(),
        vector_store=app.state.vector_store, text_index=app.state.text_index,
        owner="",
    )


@pytest.fixture
async def _private_collection(client):
    """Depends on ``client`` because ``_entry`` reads ``app.state``'s stores,
    which only the ``client`` fixture installs — without it this fixture worked
    only after some earlier test had set them up."""
    app.state.kg_extractor = None
    app.state.doi_enricher = None
    app.state.collections = CollectionRegistry(
        [_entry(SHARED_ID, True), _entry(PRIVATE)], default_id=SHARED_ID
    )
    await get_acl_store().grant(
        PRIVATE, GRANTEE_USER, "owner", PERM_OWNER, granted_by="owner"
    )


UPLOAD_PATH = "/v1/ingest/upload"

# (label, method, path template, json body). ``{cid}`` is the collection id.
# Every route here has a registry-miss branch AND a deny branch for a caller who
# cannot read the collection.
ROUTES = [
    ("restore", "POST", "/v1/collections/{cid}/restore", None),
    ("delete", "DELETE", "/v1/collections/{cid}", None),
    ("delete-purge", "DELETE", "/v1/collections/{cid}?purge=true", None),
    ("list-shares", "GET", "/v1/collections/{cid}/shares", None),
    ("create-share", "POST", "/v1/collections/{cid}/shares", {"grantee": "bob"}),
    ("revoke-share", "DELETE", "/v1/collections/{cid}/shares/some-share-id", None),
    ("transfer-owner", "POST", "/v1/collections/{cid}/owner", {"subject": "bob"}),
    ("query", "POST", "/v1/query", {"query": "x", "collection": "{cid}"}),
    ("retrieve", "POST", "/v1/retrieve", {"query": "x", "collection": "{cid}"}),
    ("chunks", "GET", "/v1/chunks?ids=c1&collection={cid}", None),
    # Multipart: ``_ask`` sends this row through ``upload_text``. It is how a
    # non-admin caller ingests, so it is the ingest route that looks the
    # collection up for one.
    ("ingest-upload", "POST", UPLOAD_PATH, {"collection": "{cid}"}),
]

# ``POST /v1/ingest`` with a server-path source takes the admin role and
# answers a non-admin before it looks at ``collection``. It is not a ROUTES row
# (its answer is not the 404); it is held to the same rule separately: one
# answer whatever id is named.
PATH_INGEST = (
    "ingest-path", "POST", "/v1/ingest",
    {"source": "nothing.txt", "collection": "{cid}"},
)


async def _ask(
    client, method: str, path: str, body: dict | None, cid: str, who: str = "stranger"
):
    url = path.format(cid=cid)
    payload = (
        {k: (v.format(cid=cid) if isinstance(v, str) else v) for k, v in body.items()}
        if body is not None
        else None
    )
    headers = {"X-API-Key": KEYS[who]}
    if path == UPLOAD_PATH:
        assert payload is not None
        return await upload_text(client, collection=payload["collection"], headers=headers)
    return await client.request(method, url, json=payload, headers=headers)


@pytest.mark.parametrize(
    "label,method,path,body", ROUTES, ids=[r[0] for r in ROUTES]
)
async def test_unknown_and_unreadable_give_the_same_404_body(
    client, _private_collection, label, method, path, body
):
    unreadable = await _ask(client, method, path, body, PRIVATE)
    unknown = await _ask(client, method, path, body, UNKNOWN)

    assert unreadable.status_code == 404, f"{label}: {unreadable.text}"
    assert unknown.status_code == 404, f"{label}: {unknown.text}"
    masked_unreadable = unreadable.content.replace(PRIVATE.encode(), MASK)
    masked_unknown = unknown.content.replace(UNKNOWN.encode(), MASK)
    assert masked_unreadable == masked_unknown, (
        f"{label}: the two bodies must be identical once the id is masked; "
        f"got {unreadable.content!r} and {unknown.content!r}"
    )
    assert unknown.json() == {
        "detail": f"unknown collection {UNKNOWN!r}; see GET /v1/collections"
    }


async def test_path_ingest_answers_alike_for_an_unknown_and_an_unreadable_id(
    client, _private_collection
):
    """Whatever ``POST /v1/ingest`` answers a non-admin naming a server path,
    it answers it for both ids: same status, same body."""
    _, method, path, body = PATH_INGEST
    unreadable = await _ask(client, method, path, body, PRIVATE)
    unknown = await _ask(client, method, path, body, UNKNOWN)
    assert unreadable.status_code == unknown.status_code, (
        f"{unreadable.status_code} {unreadable.text} / {unknown.status_code} {unknown.text}"
    )
    assert unreadable.content.replace(PRIVATE.encode(), MASK) == (
        unknown.content.replace(UNKNOWN.encode(), MASK)
    )


async def test_graph_extract_unknown_and_unreadable_give_the_same_404_body(
    client, _private_collection, monkeypatch
):
    """``POST /v1/collections/{id}/graph`` refuses a non-bearer caller (401)
    before it looks the id up, so the registry-miss branch is only reachable
    with a Workspace identity; stand one in for the stranger."""
    from ragstack.api.routers import collections as collections_router

    monkeypatch.setattr(
        collections_router, "gowe_caller", lambda principal: ("tok", principal.tenant)
    )
    path = "/v1/collections/{cid}/graph"
    unreadable = await _ask(client, "POST", path, None, PRIVATE)
    unknown = await _ask(client, "POST", path, None, UNKNOWN)
    assert unreadable.status_code == 404, unreadable.text
    assert unknown.status_code == 404, unknown.text
    assert unreadable.content.replace(PRIVATE.encode(), MASK) == (
        unknown.content.replace(UNKNOWN.encode(), MASK)
    )


async def test_unknown_collection_helper_is_the_one_body():
    e = unknown_collection("x", reason="miss")
    assert isinstance(e, HTTPException)
    assert e.status_code == 404
    assert e.detail == "unknown collection 'x'; see GET /v1/collections"


async def test_enforce_access_read_denial_uses_the_helper(_private_collection):
    """The deny path and the registry-miss path build the body in one place."""
    from ragstack.api.access import enforce_access
    from ragstack.api.security import Principal

    stranger = Principal(tenant="stranger", role=ROLE_USER)
    for action in ("read", "write", "owner"):
        with pytest.raises(HTTPException) as ei:
            await enforce_access(stranger, PRIVATE, action, named=PRIVATE)
        assert ei.value.status_code == 404
        assert ei.value.detail == unknown_collection(PRIVATE, reason="miss").detail


@pytest.mark.parametrize("action", ["read", "write", "owner"])
async def test_enforce_access_404_names_the_id_the_caller_named(_private_collection, action):
    """The 404 echoes ``named`` (what the caller supplied), never the resolved id
    the decision ran on: ``default`` resolves to the pointer target, which the
    caller may never have been shown. ``named=None`` (the server picked the id)
    names no id at all."""
    from ragstack.api.access import NO_ACCESSIBLE_COLLECTION, enforce_access
    from ragstack.api.security import Principal

    stranger = Principal(tenant="stranger", role=ROLE_USER)
    with pytest.raises(HTTPException) as ei:
        await enforce_access(stranger, PRIVATE, action, named="default")
    assert ei.value.status_code == 404
    assert ei.value.detail == unknown_collection("default", reason="deny").detail
    assert PRIVATE not in ei.value.detail

    with pytest.raises(HTTPException) as ei:
        await enforce_access(stranger, PRIVATE, action, named=None)
    assert ei.value.status_code == 404
    assert ei.value.detail == NO_ACCESSIBLE_COLLECTION


# --------------------------------------------------------------------------- #
# `default` (the pointer name) never echoes the pointer target
# --------------------------------------------------------------------------- #


@pytest.fixture
async def _private_pointer_target(_private_collection):
    """Repoint the registry pointer at PRIVATE, which ``stranger`` cannot read."""
    app.state.collections = CollectionRegistry(
        [_entry(SHARED_ID, True), _entry(PRIVATE)], default_id=PRIVATE
    )


@pytest.mark.parametrize(
    "label,method,path,body",
    [*ROUTES, PATH_INGEST],
    ids=[r[0] for r in [*ROUTES, PATH_INGEST]],
)
async def test_pointer_name_never_names_the_pointer_target(
    client, _private_pointer_target, label, method, path, body
):
    """Naming ``default`` on any route never puts the pointer target's real id
    into the body. The owner routes refuse the pointer name before resolving it
    (409, names no id). The query and upload rows treat ``default`` as an
    omitted ``collection`` and serve the caller's own default; the path-ingest
    row answers a non-admin before it looks at ``collection``."""
    resp = await _ask(client, method, path, body, "default")
    if path.startswith("/v1/collections/"):
        # Every owner route refuses the pointer name before resolving it.
        assert resp.status_code == 409, f"{label}: {resp.status_code} {resp.text}"
    assert resp.status_code < 500, f"{label}: {resp.text}"
    assert PRIVATE not in resp.text, (
        f"{label}: naming 'default' answered {resp.status_code} {resp.text!r}, "
        f"which names the pointer target {PRIVATE!r} the caller cannot read"
    )


async def test_graph_extract_pointer_name_never_names_the_pointer_target(
    client, _private_pointer_target, monkeypatch
):
    from ragstack.api.routers import collections as collections_router

    monkeypatch.setattr(
        collections_router, "gowe_caller", lambda principal: ("tok", principal.tenant)
    )
    resp = await _ask(client, "POST", "/v1/collections/{cid}/graph", None, "default")
    assert resp.status_code == 409, resp.text
    assert PRIVATE not in resp.text


# --------------------------------------------------------------------------- #
# delete: the owner check runs before the pointer-target and shared-collection
# guards
# --------------------------------------------------------------------------- #

DELETES = [r for r in ROUTES if r[0] in ("delete", "delete-purge")]
#: Not registered; the same length as SHARED_ID.
UNKNOWN_SHARED_LEN = "n" * len(SHARED_ID)
POINTER_TARGET_409 = (
    f"{PRIVATE!r} is the collection requests resolve to when they omit "
    "'collection'; repoint DEFAULT_COLLECTION_ID before deleting it"
)
SHARED_409 = (
    "cannot delete the shared collection: it is the settings-derived corpus "
    "this server was configured to serve, not a collection this API created"
)


@pytest.mark.parametrize("label,method,path,body", DELETES, ids=[r[0] for r in DELETES])
async def test_delete_pointer_target_answers_a_non_reader_as_it_does_an_unknown_id(
    client, _private_pointer_target, label, method, path, body
):
    unreadable = await _ask(client, method, path, body, PRIVATE)
    unknown = await _ask(client, method, path, body, UNKNOWN)
    assert unreadable.status_code == unknown.status_code == 404, (
        f"{label}: {unreadable.status_code} {unreadable.text} / "
        f"{unknown.status_code} {unknown.text}"
    )
    assert unreadable.content.replace(PRIVATE.encode(), MASK) == (
        unknown.content.replace(UNKNOWN.encode(), MASK)
    )


@pytest.fixture
async def _shared_not_public(_private_collection):
    """Withdraw the shared collection's ``public`` read grant: ``stranger`` then
    holds no grant on it at all."""
    store = get_acl_store()
    for share in await store.shares_for(SHARED_ID):
        if share.permission != PERM_OWNER:
            await store.revoke(share.id, revoked_by="legacy:admin")


@pytest.mark.parametrize("label,method,path,body", DELETES, ids=[r[0] for r in DELETES])
async def test_delete_shared_collection_answers_a_non_reader_as_it_does_an_unknown_id(
    client, _shared_not_public, monkeypatch, label, method, path, body
):
    """The caller is a tenant whose allowlist does not include the shared
    collection and who holds no grant on it."""
    monkeypatch.setattr(
        security.settings, "tenant_collections", {"stranger": ["some-other-coll"]}
    )
    unreadable = await _ask(client, method, path, body, SHARED_ID)
    unknown = await _ask(client, method, path, body, UNKNOWN_SHARED_LEN)
    assert unreadable.status_code == unknown.status_code == 404, (
        f"{label}: {unreadable.status_code} {unreadable.text} / "
        f"{unknown.status_code} {unknown.text}"
    )
    assert unreadable.content.replace(SHARED_ID.encode(), MASK) == (
        unknown.content.replace(UNKNOWN_SHARED_LEN.encode(), MASK)
    )


@pytest.mark.parametrize("who", ["owner", "admin"])
@pytest.mark.parametrize("label,method,path,body", DELETES, ids=[r[0] for r in DELETES])
async def test_delete_pointer_target_is_409_for_its_owner_and_an_admin(
    client, _private_pointer_target, who, label, method, path, body
):
    resp = await _ask(client, method, path, body, PRIVATE, who)
    assert resp.status_code == 409, f"{label}/{who}: {resp.text}"
    assert resp.json() == {"detail": POINTER_TARGET_409}
    assert app.state.collections.has(PRIVATE)


@pytest.mark.parametrize("who", ["owner", "admin"])
@pytest.mark.parametrize("label,method,path,body", DELETES, ids=[r[0] for r in DELETES])
async def test_delete_shared_collection_is_409_for_its_owner_and_an_admin(
    client, _private_pointer_target, who, label, method, path, body
):
    """The pointer aims at PRIVATE here, so the shared-collection guard is the
    one that answers. ``owner`` is given the shared collection's owner row."""
    await get_acl_store().transfer_owner(SHARED_ID, "owner", "legacy:admin")
    resp = await _ask(client, method, path, body, SHARED_ID, who)
    assert resp.status_code == 409, f"{label}/{who}: {resp.text}"
    assert resp.json() == {"detail": SHARED_409}
    assert app.state.collections.has(SHARED_ID)


# --------------------------------------------------------------------------- #
# ingest: the build-spec 409 runs only after the access check
# --------------------------------------------------------------------------- #


async def test_ingest_build_spec_409_is_only_for_a_caller_who_may_write(
    client, _private_collection, tmp_path, monkeypatch
):
    """The build-spec check runs after the access decision: its 409 is an
    answer for a caller who may write to the collection, and any other caller
    gets the unknown-collection 404, whatever the recorded build spec says."""
    from ragstack.api import deps
    from ragstack.provenance import make_ingest_manifest, write_manifest

    d = str(tmp_path / "manifests")
    monkeypatch.setattr(deps.settings, "collection_manifest_dir", d)
    monkeypatch.setattr(deps.settings, "collection_spec_guard", True)
    entry = app.state.collections.resolve(PRIVATE)
    write_manifest(
        d,
        make_ingest_manifest(
            collection=entry.collection, model="other-model", dim=entry.dim,
            chunk_method=entry.chunk_method, chunk_size=entry.chunk_size,
            chunk_overlap=entry.chunk_overlap, chunk_params=entry.chunk_params,
        ),
    )
    # Through the upload route: it is the ingest a non-admin caller has, so it
    # is where a ``user`` reaches the access check and the guard at all.
    stranger = await upload_text(
        client, collection=PRIVATE, headers={"X-API-Key": KEYS["stranger"]}
    )
    assert stranger.status_code == 404, stranger.text
    assert stranger.json() == {"detail": unknown_collection(PRIVATE, reason="deny").detail}

    owner = await upload_text(
        client, collection=PRIVATE, headers={"X-API-Key": KEYS["owner"]}
    )
    assert owner.status_code == 409, owner.text
    assert "embedding_model" in owner.text


# --------------------------------------------------------------------------- #
# the server log tells a miss from a deny; the body does not
# --------------------------------------------------------------------------- #


async def test_404_logs_miss_or_deny_server_side_only(client, _private_collection, caplog):
    path = "/v1/collections/{cid}/shares"
    with caplog.at_level("INFO", logger="ragstack.api.access"):
        caplog.clear()
        unreadable = await _ask(client, "GET", path, None, PRIVATE)
        deny_lines = [r.getMessage() for r in caplog.records if "collection 404" in r.getMessage()]
        caplog.clear()
        unknown = await _ask(client, "GET", path, None, UNKNOWN)
        miss_lines = [r.getMessage() for r in caplog.records if "collection 404" in r.getMessage()]

    assert len(deny_lines) == 1 and "reason=deny" in deny_lines[0], deny_lines
    assert repr(PRIVATE) in deny_lines[0]
    assert len(miss_lines) == 1 and "reason=miss" in miss_lines[0], miss_lines
    assert repr(UNKNOWN) in miss_lines[0]
    assert "request_id=" in deny_lines[0] and "request_id=-" not in deny_lines[0]
    for resp in (unreadable, unknown):
        assert "reason" not in resp.text and "deny" not in resp.text and "miss" not in resp.text

