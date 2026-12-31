"""Build the Go authorization core's parity matrix with the PYTHON code.

For two "worlds" (a registry database plus an ACL database each, written by
``SqliteCollectionStore`` and ``SqliteGroupStore`` through their own methods)
this asks Python's own functions what every principal may do with every
collection under every configuration, and writes the answers next to the
databases. The Go test opens the same databases through the merged readers
(tenantapi/registry, tenantapi/aclstore) and must agree on every row.

Tables in ``matrix.json`` (integers index the string/tenant tables):

``read``     ``query._resolve_entry(registry, target, principal)`` — the whole
             read pipeline (pointer name, allowlist, registry, enforce_access)
             — then ``scope.shared_scope`` and ``tenancy.scope_filters``. Row:
             [scenario, principal, target, status, detail, entry id,
             via, reason, tenant set]. ``via``/``reason`` come from
             ``authz.resolve_access(tenant, role, entry, "read")``.
``enforce``  ``access.enforce_access(principal, id, action)`` alone, for
             write and owner. Row: [scenario, principal, target, action,
             status, detail].
``listing``  ``default_collection.visible_entries`` + ``pick_default`` +
             ``scope.count_scope_many``. Row: [scenario, principal, status,
             detail, default id, [[entry id, tenant set], ...]].
``many``     ``authz.resolve_read_many`` over every target id. Row:
             [scenario, principal, [[id, via, reason], ...]].
``multi``    ``query._resolve_retrieval`` with ``collections=[...]``. Row:
             [scenario, principal, [ids], status, detail,
             [[entry id, tenant set], ...]].
``reprs``    [text, repr(text)] for every id used.
``bodies``   [detail, the response body FastAPI writes for it].

Usage (from the repository root)::

    PYTHONPATH=python /rag/envs/ragstack/bin/python \
        go/internal/tenantapi/authz/testdata/gen_matrix.py OUT_DIR

To refresh the committed copy, generate into a directory on a LOCAL disk and
copy the five files to ``testdata/fixtures/`` (about half a minute locally;
the ~60k SQLite reads take many minutes on a network file system). The Go
test ``TestMatrixSources`` fails when one of ``SOURCES`` has changed since;
``RAGSTACK_AUTHZ_FRESH=1 go test`` regenerates into a temp dir and compares.

It never touches a deployed file and sends no request: every path is under
OUT_DIR, the stores are SQLite files, and the collection entries carry no
store client. No lifecycle gate is installed, so ``enforce_access`` returns
the authorization outcome alone.
"""
from __future__ import annotations

import asyncio
import itertools
import json
import os
import sqlite3
import sys
from typing import Any

from fastapi import HTTPException
from starlette.responses import JSONResponse

from ragstack import acl_store, authz, tenancy
from ragstack import collection_store as cs
from ragstack.api import access, scope
from ragstack.api import default_collection as dc
from ragstack.api.collections import CollectionEntry, CollectionRegistry
from ragstack.api.routers import query as q
from ragstack.api.security import Principal
from ragstack.collection_store import CollectionSpec, SqliteCollectionStore
from ragstack.config import settings
from ragstack.group_store import SqliteGroupStore
from ragstack.identity import factory as identity_factory


#: The files whose behaviour the table captures. The Go test fails when one
#: of them no longer has the recorded hash (TestMatrixSources).
SOURCES = (
    "python/ragstack/authz.py",
    "python/ragstack/tenancy.py",
    "python/ragstack/api/access.py",
    "python/ragstack/api/scope.py",
    "python/ragstack/api/default_collection.py",
)


def run(coro: Any) -> Any:
    return asyncio.run(coro)


# --------------------------------------------------------------------------- #
# Worlds
# --------------------------------------------------------------------------- #

ALICE, BOB, CAROL, DAVE = "bvbrc:alice", "bvbrc:bob", "bvbrc:carol", "bvbrc:dave"
ERIN, FRANK, MALLORY = "bvbrc:erin", "bvbrc:frank", "bvbrc:mallory"
REVOKED, REGRANT = "bvbrc:revoked", "bvbrc:regrant"
BACKFILL = "system:backfill"
DERIVED = "ragstack_shared"

WEIRD_IDS = ["nope", "C_PRIVATE", "it's", 'say "hi"', "both'\"", "tab\there", "nl\nx",
             "ünï-ß", "nbsp x", "ls x", "del\x7f", "ctl\x01", "back\\slash",
             "emoji-\U0001f600", "zw​j", ""]


def spec(cid: str, owner: str, label: str = "", text_index: str = "") -> CollectionSpec:
    return CollectionSpec(id=cid, label=label or cid, owner=owner, collection=f"phys_{cid}",
                          text_index=text_index, embedding_model="m", embedding_model_dim=8)


def checkpoint(path: str) -> None:
    conn = sqlite3.connect(path)
    conn.execute("PRAGMA wal_checkpoint(TRUNCATE)")
    conn.close()
    for suffix in ("-wal", "-shm"):
        if os.path.exists(path + suffix):
            os.unlink(path + suffix)


def build_main(out: str) -> dict[str, Any]:
    reg_path = os.path.join(out, "main.registry.db")
    acl_path = os.path.join(out, "main.acl.db")
    reg = SqliteCollectionStore(reg_path)
    acl = SqliteGroupStore(acl_path)

    def grant(cid: str, gtype: str, gid: str, perm: str, by: str = ALICE) -> Any:
        return run(acl.grant(cid, gtype, gid, perm, granted_by=by))

    def owned(cid: str, owner: str, **kw: Any) -> None:
        run(reg.put(spec(cid, owner, **kw)))
        grant(cid, "user", owner, "owner", by=owner)

    run(acl.create_service_account("svc-ingest", CAROL, "ingest"))
    run(acl.create_service_account("svc-off", CAROL, "disabled"))
    run(acl.disable_service_account("svc-off", CAROL))

    lab = run(acl.create_group("lab", ALICE)).id
    gone = run(acl.create_group("gone", ALICE)).id
    for g, s in ((lab, DAVE), (lab, ERIN), (gone, FRANK), (lab, "svc-off")):
        run(acl.add_member(g, s, ALICE))
    run(acl.remove_member(lab, ERIN, ALICE))

    owned("c_private", ALICE, label="shared name")
    owned("c_read", ALICE)
    grant("c_read", "user", BOB, "read")
    grant("c_read", "user", "svc-ingest", "read")
    owned("c_write", ALICE)
    grant("c_write", "user", BOB, "write")
    owned("c_group", ALICE)
    grant("c_group", "group", lab, "read")
    owned("c_groupwrite", ALICE)
    grant("c_groupwrite", "group", lab, "write")
    grant("c_groupwrite", "user", DAVE, "read")  # direct + group: Python reports the first
    owned("c_gone", ALICE)
    grant("c_gone", "group", gone, "read")
    owned("c_public", ALICE)
    grant("c_public", "group", "public", "read")
    owned("c_pubdirect", ALICE)
    grant("c_pubdirect", "group", "public", "read")
    grant("c_pubdirect", "user", BOB, "read")
    owned("c_revoked", ALICE)
    r1 = grant("c_revoked", "user", REVOKED, "read")
    r2 = grant("c_revoked", "group", "public", "read")
    r3 = grant("c_revoked", "group", lab, "read")
    for r in (r1, r2, r3):
        run(acl.revoke(r.id, revoked_by=ALICE))
    owned("c_regrant", ALICE)
    r4 = grant("c_regrant", "user", REGRANT, "read")
    run(acl.revoke(r4.id, revoked_by=ALICE))
    grant("c_regrant", "user", REGRANT, "write")
    # Another subject's collection with the same LABEL as c_private.
    owned("c_bob", BOB, label="shared name")
    grant("c_bob", "user", ALICE, "read", by=BOB)
    # Ownership moved: alice's owner row is revoked, bob holds it now.
    owned("c_moved", ALICE)
    run(acl.transfer_owner("c_moved", BOB, ALICE))
    # A registry row with no ACL row at all.
    run(reg.put(spec("c_ownerless", "")))
    # Legacy: backfill owner + public read.
    run(reg.put(spec("c_legacy", "")))
    grant("c_legacy", "user", BACKFILL, "owner", by=BACKFILL)
    grant("c_legacy", "group", "public", "read", by=BACKFILL)
    # Lifecycle states: authorization does not read them.
    for cid, state in (("c_dormant", cs.DORMANT), ("c_archiving", cs.ARCHIVING),
                       ("c_restoring", cs.RESTORING), ("c_lost", cs.LOST)):
        owned(cid, ALICE)
        grant(cid, "group", "public", "read")
        run(reg.set_state(cid, state, reason="matrix"))
    owned("c_svc", "svc-ingest")
    grant("c_svc", "user", MALLORY, "read", by="svc-ingest")
    # ACL rows with no registry row ("ghost"), and rows under the pointer name.
    for cid in ("ghost", "default"):
        grant(cid, "user", MALLORY, "owner", by=MALLORY)
        grant(cid, "group", "public", "read", by=MALLORY)
        grant(cid, "user", BOB, "read", by=MALLORY)
    # The settings-derived shared surface, as the startup backfill leaves it.
    grant(DERIVED, "user", BACKFILL, "owner", by=BACKFILL)
    grant(DERIVED, "group", "public", "read", by=BACKFILL)

    run(reg.close())
    run(acl.close())
    checkpoint(reg_path)
    checkpoint(acl_path)

    principals = [
        (ALICE, "user", "human"), (ALICE, "admin", "human"), (BOB, "user", "human"),
        (CAROL, "admin", "human"), (DAVE, "user", "human"), (ERIN, "user", "human"),
        (FRANK, "user", "human"), (MALLORY, "user", "human"), (MALLORY, "service", "human"),
        (MALLORY, "Admin", "human"), (MALLORY, "", "human"), ("bvbrc:Alice", "user", "human"),
        ("svc-ingest", "user", "service"), ("svc-off", "user", "service"),
        (REVOKED, "user", "human"), (REGRANT, "user", "human"), (BACKFILL, "user", "service"),
        ("public", "user", "human"), ("default", "user", "human"), ("default", "admin", "human"),
        (lab, "user", "human"),  # a subject spelled like a group id is not the group
        ("lab", "user", "human"),
    ]
    allow_b = {
        BOB: ["c_read", "c_public", "nope", "c_private"],
        MALLORY: [],
        ALICE: ["default", "c_group", "c_bob"],
        CAROL: ["c_private", "ghost"],
        "public": ["c_public"],
        "default": ["c_legacy", "c_public"],
        DAVE: ["c_groupwrite", "default"],
    }
    allow_c = {"someone:else": ["c_public"]}
    return {
        "name": "main", "registry": "main.registry.db", "acl": "main.acl.db",
        "principals": principals,
        "allowlists": [{}, allow_b, allow_c],
        "defaults": ["", "c_public", "c_private"],
        "multi": [["c_public", "c_read"], ["c_read", "c_private"], ["c_bob", "c_legacy", "c_group"],
                  ["default", "c_public"], ["c_public", "nope"], [DERIVED, "c_moved", "c_svc"],
                  ["default", DERIVED], ["c_pubdirect", "c_write", "c_regrant", "c_dormant", "c_bob"]],
    }


def build_other(out: str) -> dict[str, Any]:
    """Another tenant's deployment: the SAME collection ids as ``main`` with
    different owners and grants. A decision must follow the databases that
    are open, never the id."""
    reg_path = os.path.join(out, "other.registry.db")
    acl_path = os.path.join(out, "other.acl.db")
    reg = SqliteCollectionStore(reg_path)
    acl = SqliteGroupStore(acl_path)
    for cid, owner in (("c_private", BOB), ("c_public", BOB), ("c_read", MALLORY), ("c_only_here", ALICE)):
        run(reg.put(spec(cid, owner)))
        run(acl.grant(cid, "user", owner, "owner", granted_by=owner))
    run(acl.grant("c_read", "group", "public", "read", granted_by=MALLORY))
    run(acl.grant("c_private", "user", ALICE, "read", granted_by=BOB))
    run(reg.close())
    run(acl.close())
    checkpoint(reg_path)
    checkpoint(acl_path)
    return {
        "name": "other", "registry": "other.registry.db", "acl": "other.acl.db",
        "principals": [(ALICE, "user", "human"), (BOB, "user", "human"), (MALLORY, "user", "human"),
                       (CAROL, "admin", "human")],
        "allowlists": [{}],
        "defaults": ["", "c_only_here"],
        "multi": [["c_private", "c_read"]],
    }


# --------------------------------------------------------------------------- #
# Asking Python
# --------------------------------------------------------------------------- #

class Tables:
    def __init__(self) -> None:
        self.strings: list[str] = []
        self._s: dict[str, int] = {}
        self.tenants: list[list[str]] = []
        self._t: dict[tuple[str, ...], int] = {}

    def s(self, v: str | None) -> int:
        if v is None:
            return -1
        if v not in self._s:
            self._s[v] = len(self.strings)
            self.strings.append(v)
        return self._s[v]

    def t(self, v: list[str] | None) -> int:
        if v is None:
            return -1
        k = tuple(v)
        if k not in self._t:
            self._t[k] = len(self.tenants)
            self.tenants.append(list(v))
        return self._t[k]


def load_specs(reg_path: str) -> list[CollectionSpec]:
    store = SqliteCollectionStore(reg_path)
    specs = run(store.list_specs())
    run(store.close())
    return specs


def python_registry(specs: list[CollectionSpec], default_id: str) -> CollectionRegistry:
    """The serving registry as _build_collection_registry assembles it: the
    settings-derived shared surface first, then one entry per stored spec
    (deps.py:1171-1189, 1300-1310, 1324)."""

    def entry(cid: str, label: str, phys: str, tix: str, shared: bool, owner: str) -> CollectionEntry:
        return CollectionEntry(
            id=cid, label=label, collection=phys, model="m", dim=8, chunk_method="",
            chunk_size=None, chunk_overlap=None, chunk_params={}, is_shared_surface=shared,
            retriever=None, vector_store=None, text_index=None, text_index_name=tix, owner=owner)

    entries = [entry(DERIVED, DERIVED, DERIVED, "", True, "")]
    entries += [entry(s.id, s.label or s.id, s.collection, s.text_index, False, s.owner) for s in specs]
    return CollectionRegistry(entries, default_id=default_id or DERIVED)


async def ask_read(registry: CollectionRegistry, target: str | None, p: Principal, store: Any,
                   tb: Tables) -> list[int]:
    try:
        entry = await q._resolve_entry(registry, target, p)
    except HTTPException as e:
        return [e.status_code, tb.s(e.detail), -1, -1, -1, -1]
    extra = await scope.shared_scope(entry, registry, p)
    tenants = tenancy.scope_filters({}, p.tenant, extra)["tenant_id"]
    d = await authz.resolve_access(p.tenant, p.role, entry.id, "read", store)
    return [200, -1, tb.s(entry.id), tb.s(d.via or ""), tb.s(d.reason), tb.t(tenants)]


async def ask_enforce(cid: str, action: str, p: Principal, tb: Tables) -> list[int]:
    try:
        await access.enforce_access(p, cid, action, named=cid)
    except HTTPException as e:
        return [e.status_code, tb.s(e.detail)]
    return [200, -1]


async def ask_listing(registry: CollectionRegistry, p: Principal, tb: Tables) -> list[Any]:
    try:
        entries = await dc.visible_entries(registry, p)
    except HTTPException as e:
        return [e.status_code, tb.s(e.detail), -1, []]
    chosen = dc.pick_default(entries, registry)
    # count_scope_many is [*readable_tenants(tenant), *shared_scope]; recorded
    # as it is returned.
    scopes = await scope.count_scope_many(entries, registry, p)
    rows = [[tb.s(e.id), tb.t(scopes[e.id])] for e in entries]
    return [200, -1, tb.s(chosen or ""), rows]


async def ask_many(ids: list[str], p: Principal, store: Any, tb: Tables) -> list[Any]:
    ds = await authz.resolve_read_many(p.tenant, p.role, ids, store)
    return [[tb.s(i), tb.s(ds[i].via or ""), tb.s(ds[i].reason)] for i in ids]


async def ask_multi(registry: CollectionRegistry, ids: list[str], p: Principal, tb: Tables) -> list[Any]:
    out: list[CollectionEntry] = []
    try:
        _, _, targets = await q._resolve_retrieval(
            registry, None, list(ids), p, p.tenant, {}, entries_out=out)
    except HTTPException as e:
        return [e.status_code, tb.s(e.detail), []]
    return [200, -1, [[tb.s(e.id), tb.t(targets[e.id][1]["tenant_id"])] for e in out]]


def main() -> None:
    out = os.path.abspath(sys.argv[1])
    os.makedirs(out, exist_ok=True)
    for name in os.listdir(out):
        if name.startswith(("main.", "other.")) or name == "matrix.json":
            os.unlink(os.path.join(out, name))

    settings.identity_provider = "none"
    identity_factory.reset_identity_provider()
    assert identity_factory.get_identity_provider() is None

    tb = Tables()
    doc: dict[str, Any] = {"derived": DERIVED, "worlds": [], "scenarios": [], "principals": [],
                           "targets": [], "read": [], "enforce": [], "listing": [], "many": [],
                           "multi": []}
    pidx: dict[tuple[str, str, str], int] = {}
    tidx: dict[str | None, int] = {}

    def pid(p: tuple[str, str, str]) -> int:
        if p not in pidx:
            pidx[p] = len(doc["principals"])
            doc["principals"].append({"tenant": p[0], "role": p[1], "kind": p[2]})
        return pidx[p]

    def tid(t: str | None) -> int:
        if t not in tidx:
            tidx[t] = len(doc["targets"])
            doc["targets"].append(t)
        return tidx[t]

    async def ask_world(world: dict[str, Any], widx: int, specs: list[CollectionSpec]) -> None:
        store = SqliteGroupStore(os.path.join(out, world["acl"]))
        acl_store.set_acl_store(store)
        ids = [e.id for e in python_registry(specs, "").entries()]
        base = [*ids, "ghost", "nope"]
        weird = [w for w in WEIRD_IDS if w not in base] if world["name"] == "main" else []
        for auth, (ai, allow), default_id in itertools.product(
                (True, False), enumerate(world["allowlists"]), world["defaults"]):
            settings.api_keys = ["matrix-key"] if auth else []
            settings.tenant_collections = allow
            settings.default_collection_id = default_id
            assert access.auth_configured() is auth
            registry = python_registry(specs, default_id)
            sidx = len(doc["scenarios"])
            doc["scenarios"].append({"world": widx, "auth": auth, "allowlist": allow,
                                     "default_id": default_id})
            first = default_id == world["defaults"][0]
            explicit = base + (weird if first else [])
            targets: list[str | None] = [None, "default", *explicit]
            for pt in world["principals"]:
                p = Principal(tenant=pt[0], role=pt[1])
                pi = pid(pt)
                for t in targets:
                    doc["read"].append([sidx, pi, tid(t), *await ask_read(registry, t, p, store, tb)])
                doc["listing"].append([sidx, pi, *await ask_listing(registry, p, tb)])
                for m in world["multi"]:
                    doc["multi"].append([sidx, pi, [tid(x) for x in m], *await ask_multi(registry, m, p, tb)])
                # enforce_access and resolve_read_many read neither the
                # allowlist nor the pointer; one default id is enough.
                if first:
                    for t in explicit:
                        for action in ("write", "owner"):
                            doc["enforce"].append(
                                [sidx, pi, tid(t), action, *await ask_enforce(t, action, p, tb)])
                    if auth and ai == 0:
                        doc["many"].append([sidx, pi, await ask_many(["default", *explicit], p, store, tb)])
        await store.close()
        acl_store.set_acl_store(None)

    for build in (build_main, build_other):
        world = build(out)
        doc["worlds"].append({k: world[k] for k in ("name", "registry", "acl")})
        specs = load_specs(os.path.join(out, world["registry"]))
        asyncio.run(ask_world(world, len(doc["worlds"]) - 1, specs))
        checkpoint(os.path.join(out, world["acl"]))
        checkpoint(os.path.join(out, world["registry"]))

    doc["strings"] = tb.strings
    doc["tenant_sets"] = tb.tenants
    texts = sorted({t for t in doc["targets"] if t is not None} | {"read", "write", "owner"})
    doc["reprs"] = [[t, repr(t)] for t in texts]
    details = sorted({tb.strings[r[4]] for r in doc["read"] if r[4] >= 0}
                     | {tb.strings[r[5]] for r in doc["enforce"] if r[5] >= 0}
                     | {dc.NO_ACCESSIBLE_COLLECTION, access._unavailable().detail,
                        "collections: two ids resolve to the same collection"})
    doc["bodies"] = [[d, JSONResponse({"detail": d}).body.decode("utf-8")] for d in details]
    doc["unavailable"] = access._unavailable().detail
    import hashlib
    repo = os.path.abspath(os.path.join(os.path.dirname(os.path.abspath(__file__)), *[".."] * 5))
    doc["sources"] = {}
    for rel in SOURCES:
        with open(os.path.join(repo, rel), "rb") as f:
            doc["sources"][rel] = hashlib.sha256(f.read()).hexdigest()
    doc["counts"] = {k: len(doc[k]) for k in ("read", "enforce", "listing", "many", "multi")}
    with open(os.path.join(out, "matrix.json"), "w", encoding="utf-8") as f:
        json.dump(doc, f, ensure_ascii=True, separators=(",", ":"))
        f.write("\n")
    print(json.dumps(doc["counts"]))


if __name__ == "__main__":
    main()
