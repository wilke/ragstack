"""Build the Go ACL store reader's test fixtures with the PYTHON store code.

Every ACL database under ``fixtures/`` is written by ``ragstack.group_store``
(``SqliteGroupStore``, the store the Python API installs as user, ACL and
group store at once, api/deps.py:2831-2857) through its own methods. A few
rows are then changed with plain SQL to produce states only a legacy build
or a hand edit can leave (each is marked HAND EDIT below); Python's readers
are then asked about them like any other row.

Next to each database is ``<name>.answers.json``: a table of questions and
the answers PYTHON's own functions give over that file:

    owner_of, owners_of, shares_for(include_revoked=False/True),
    grants_for_subject (the GroupStore override that expands groups), get,
    ragstack.api.security._service_account_disabled_strict and
    ragstack.api.security._stored_role_is_admin

and ``<name>.dump.json``: every row, decoded by the store's own row readers
(_row_to_share/_row_to_group/_row_to_member/_row_to_record), which the Go
test loads into its in-memory store. The generator checks that Python's
InMemoryGroupStore, loaded with the same rows, gives the same answers.

Usage (from the repository root)::

    PYTHONPATH=python /rag/envs/ragstack/bin/python \
        go/internal/tenantapi/aclstore/testdata/gen_fixtures.py fixtures OUT_DIR

It never touches a deployed file: every path is an argument, and the Go test
passes only paths under a temporary directory.
"""
from __future__ import annotations

import asyncio
import json
import os
import shutil
import sqlite3
import sys
import unicodedata
from typing import Any

from ragstack import group_store as gs
from ragstack.acl_store import _SHARE_SELECT, _row_to_share
from ragstack.group_store import (
    _GROUP_SELECT,
    _MEMBER_SELECT,
    GroupInvariantError,
    InMemoryGroupStore,
    SqliteGroupStore,
    _row_to_group,
    _row_to_member,
)
from ragstack.user_store import _SELECT as _USER_SELECT
from ragstack.user_store import _row_to_record


def run(coro: Any) -> Any:
    return asyncio.run(coro)


def write_json(path: str, data: Any) -> None:
    with open(path, "w", encoding="utf-8") as f:
        json.dump(data, f, indent=1, ensure_ascii=False, sort_keys=True)
        f.write("\n")


def hand_edit(path: str, sql: str, args: tuple = ()) -> None:
    conn = sqlite3.connect(path)
    with conn:
        conn.execute(sql, args)
    conn.close()


# --------------------------------------------------------------------------- #
# Content
# --------------------------------------------------------------------------- #

NFC = "oidc:ümlaut-ß"  # 'oidc:ümlaut-ß', precomposed
NFD = unicodedata.normalize("NFD", NFC)  # the same text, decomposed: a DIFFERENT subject


def populate_main(path: str) -> dict[str, str]:
    """Users, groups and shares through the store's own methods. Returns the
    generated group ids by name."""
    st = SqliteGroupStore(path)
    # Users. Case variants and unicode are distinct subjects.
    for subject, issuer in (
        ("bvbrc:alice", "bvbrc"), ("bvbrc:Alice", "bvbrc"), ("bvbrc:bob", "bvbrc"),
        (NFC, "oidc"), ("bvbrc:carol", "bvbrc"), ("bvbrc:dave", "bvbrc"),
        ("bvbrc:legacyhuman", "bvbrc"), ("bvbrc:capadmin", "bvbrc"),
    ):
        run(st.upsert_seen(subject, issuer, email=subject.split(":")[1] + "@example.org"))
    run(st.set_role("bvbrc:carol", "admin", "bootstrap"))
    run(st.set_role("bvbrc:dave", "admin", "bvbrc:carol"))
    run(st.set_role("bvbrc:dave", "user", "bvbrc:carol"))  # demoted again
    run(st.ensure_provisional("bvbrc:erin", "bvbrc"))
    run(st.create_service_account("svc-ingest", "bvbrc:carol", "ingest"))
    run(st.create_service_account("svc-off", "bvbrc:carol", "revoked"))
    run(st.disable_service_account("svc-off", "bvbrc:carol"))
    run(st.create_service_account("svc-back", "bvbrc:carol", "revoked then restored"))
    run(st.disable_service_account("svc-back", "bvbrc:carol"))
    run(st.enable_service_account("svc-back", "bvbrc:carol"))
    run(st.create_service_account("svc-legacy", "bvbrc:carol", "legacy disable"))
    run(st.create_service_account("Svc-Ingest", "bvbrc:carol", "case variant"))

    # Groups. Membership is flat; nesting is refused by the store.
    lab = run(st.create_group("lab", "bvbrc:alice")).id
    readers = run(st.create_group("readers", "bvbrc:bob")).id
    gone = run(st.create_group("gone", "bvbrc:alice")).id
    for g, s in ((lab, "bvbrc:alice"), (lab, "bvbrc:bob"), (lab, NFC), (lab, "bvbrc:erin"),
                 (readers, "bvbrc:alice"), (readers, "bvbrc:Alice"), (gone, "bvbrc:bob"),
                 (readers, "svc-ingest")):
        run(st.add_member(g, s, "bvbrc:alice"))
    run(st.remove_member(lab, "bvbrc:erin", "bvbrc:alice"))
    run(st.delete_group(gone, "bvbrc:alice"))
    try:
        run(st.add_member(lab, readers, "bvbrc:alice"))
        raise SystemExit("expected the store to refuse a nested group")
    except GroupInvariantError:
        pass

    # Shares.
    def grant(cid: str, gtype: str, gid: str, perm: str, by: str = "bvbrc:alice",
              opt: bool = False) -> str:
        return run(st.grant(cid, gtype, gid, perm, by, opt)).id

    grant("c-alpha", "user", "bvbrc:alice", "owner", "system:backfill")
    tie1 = grant("c-alpha", "user", "bvbrc:bob", "read", opt=True)
    grant("c-alpha", "group", lab, "read")
    tie2 = grant("c-alpha", "user", "bvbrc:dave", "write")
    grant("c-beta", "user", "bvbrc:bob", "owner", "bvbrc:bob")
    grant("c-beta", "group", readers, "read", "bvbrc:bob")
    grant("c-beta", "user", "bvbrc:Alice", "write", "bvbrc:bob")
    grant("c-gamma", "user", "bvbrc:carol", "owner", "bvbrc:carol")
    grant("c-gamma", "group", "public", "read", "bvbrc:carol")
    grant("c-delta", "user", NFC, "owner", NFC)
    grant("c-delta", "group", gone, "read", NFC)  # a deleted group: inert
    rv = grant("c-delta", "user", "bvbrc:alice", "read", NFC)
    run(st.revoke(rv, NFC))
    grant("C-ALPHA", "user", "bvbrc:Alice", "owner", "bvbrc:Alice")
    grant("c-ünï", "user", "svc-ingest", "owner", "svc-ingest")
    grant("c-ünï", "user", "svc-off", "read", "svc-ingest")
    grant("c-moved", "user", "bvbrc:bob", "owner", "bvbrc:bob")
    run(st.transfer_owner("c-moved", "bvbrc:alice", "bvbrc:carol"))
    grant("c-noowner", "user", "bvbrc:bob", "read", "system:backfill")
    grant("c-pub2", "user", "bvbrc:dave", "owner", "bvbrc:dave")
    grant("c-pub2", "group", "public", "read", "bvbrc:dave")
    grant("c-pub2", "user", "bvbrc:bob", "read", "bvbrc:dave")
    # A cascade: bob (grant option) grants erin; revoking bob revokes erin.
    grant("c-cascade", "user", "bvbrc:alice", "owner")
    bob_c = grant("c-cascade", "user", "bvbrc:bob", "read", opt=True)
    grant("c-cascade", "user", "bvbrc:erin", "read", "bvbrc:bob")
    run(st.revoke(bob_c, "bvbrc:alice"))

    # HAND EDIT: equal granted_at on two c-alpha rows, so (granted_at, id)
    # must break the tie by id.
    for sid in (tie1, tie2):
        hand_edit(path, "UPDATE shares SET granted_at = '2026-01-01T00:00:00+00:00' WHERE id = ?",
                  (sid,))
    # HAND EDIT (legacy build): a disable stamp with the flag still 0 and no
    # re-enable. _row_to_record reads it DISABLED (user_store.py:965).
    for subj in ("svc-legacy", "bvbrc:legacyhuman"):
        hand_edit(path, "UPDATE users SET disabled = 0, disabled_at = '2025-06-01T00:00:00+00:00', "
                  "enabled_at = '' WHERE subject = ?", (subj,))
    # HAND EDIT: a role value outside the vocabulary. Python does not coerce
    # it: 'Admin' is not admin.
    hand_edit(path, "UPDATE users SET role = 'Admin' WHERE subject = 'bvbrc:capadmin'")
    # HAND EDIT: rows the store refuses to write. A member row naming a group
    # id (nesting) expands nothing; a member row in the built-in public group
    # is ignored (built_in = 0 in the join).
    hand_edit(path, "INSERT INTO group_members (id, group_id, subject, added_by, added_at, "
              "removed_by, removed_at) VALUES ('hand-nest', ?, ?, 'hand', '2026-01-02', '', '')",
              (lab, readers))
    hand_edit(path, "INSERT INTO group_members (id, group_id, subject, added_by, added_at, "
              "removed_by, removed_at) VALUES ('hand-pub', 'public', 'bvbrc:zed', 'hand', "
              "'2026-01-02', '', '')")
    # HAND EDIT: a member row whose group has no groups row (dangling).
    hand_edit(path, "INSERT INTO group_members (id, group_id, subject, added_by, added_at, "
              "removed_by, removed_at) VALUES ('hand-dangle', 'no-such-group', 'bvbrc:bob', "
              "'hand', '2026-01-02', '', '')")
    hand_edit(path, "INSERT INTO shares (id, collection_id, grantee_type, grantee_id, permission, "
              "grant_option, granted_by, granted_at, revoked_by, revoked_at) VALUES "
              "('hand-dangle-share', 'c-dangle', 'group', 'no-such-group', 'read', 0, 'hand', "
              "'2026-01-03', '', '')")
    return {"lab": lab, "readers": readers, "gone": gone}


# --------------------------------------------------------------------------- #
# Questions and Python's answers
# --------------------------------------------------------------------------- #

def dump_rows(path: str) -> dict[str, Any]:
    conn = sqlite3.connect(path)
    try:
        return {
            "shares": [_row_to_share(r).model_dump() for r in
                       conn.execute(_SHARE_SELECT + " ORDER BY rowid").fetchall()],
            "groups": [_row_to_group(r).model_dump() for r in
                       conn.execute(_GROUP_SELECT + " ORDER BY rowid").fetchall()],
            "group_members": [_row_to_member(r).model_dump() for r in
                              conn.execute(_MEMBER_SELECT + " ORDER BY rowid").fetchall()],
            "users": [_row_to_record(r).model_dump() for r in
                      conn.execute(_USER_SELECT + " ORDER BY rowid").fetchall()],
        }
    finally:
        conn.close()


def memory_store(rows: dict[str, Any]) -> InMemoryGroupStore:
    """Python's InMemoryGroupStore holding exactly the rows of the file."""
    from ragstack.acl_store import ShareRecord
    from ragstack.group_store import GroupMemberRecord, GroupRecord
    from ragstack.user_store import UserRecord

    m = InMemoryGroupStore()
    m._groups.clear()
    for g in rows["groups"]:
        m._groups[g["id"]] = GroupRecord(**g)
    for r in rows["shares"]:
        m._shares[r["id"]] = ShareRecord(**r)
    for r in rows["group_members"]:
        m._members[r["id"]] = GroupMemberRecord(**r)
    for u in rows["users"]:
        m._records[u["subject"]] = UserRecord(**u)
    return m


def questions(rows: dict[str, Any], groups: dict[str, str]) -> dict[str, Any]:
    cids = sorted({r["collection_id"] for r in rows["shares"]})
    collections = cids + ["nope", "c-ALPHA", "C-alpha", "", "c-alpha ", "ü"]
    subjects = sorted({u["subject"] for u in rows["users"]}
                      | {m["subject"] for m in rows["group_members"]})
    subjects += sorted(groups.values()) + [
        "public", "nobody", "", "BVBRC:alice", "bvbrc:alice ", " bvbrc:alice", "bvbrc:ALICE",
        NFD, "svc-ingest\x00", "system:backfill",
    ]
    owner_lists = [cids, [], ["nope"], ["c-alpha", "c-alpha", "nope", "C-ALPHA"],
                   ["c-moved", "c-noowner", "c-delta"]]
    return {"collections": collections, "subjects": subjects, "owner_lists": owner_lists}


async def answers(store: Any, q: dict[str, Any]) -> dict[str, Any]:
    from ragstack.api import security
    from ragstack.user_store import set_user_store

    set_user_store(store)
    security.reset_role_cache()
    dump = lambda rs: [r.model_dump() for r in rs]  # noqa: E731
    out: dict[str, Any] = {"owner_of": {}, "shares_for": {}, "shares_for_all": {},
                           "grants_for_subject": {}, "get": {},
                           "service_account_disabled": {}, "stored_role_is_admin": {},
                           "owners_of": []}
    for cid in q["collections"]:
        out["owner_of"][cid] = await store.owner_of(cid)
        out["shares_for"][cid] = dump(await store.shares_for(cid))
        out["shares_for_all"][cid] = dump(await store.shares_for(cid, include_revoked=True))
    for ids in q["owner_lists"]:
        out["owners_of"].append({"ids": ids, "owners": await store.owners_of(ids)})
    for s in q["subjects"]:
        out["grants_for_subject"][s] = dump(await store.grants_for_subject(s))
        rec = await store.get(s)
        out["get"][s] = rec.model_dump() if rec is not None else None
        out["service_account_disabled"][s] = await security._service_account_disabled_strict(s)
        out["stored_role_is_admin"][s] = await security._stored_role_is_admin(s)
    security.reset_role_cache()
    set_user_store(None)
    return out


def emit(path: str, groups: dict[str, str]) -> None:
    rows = dump_rows(path)
    q = questions(rows, groups)
    st = SqliteGroupStore.__new__(SqliteGroupStore)  # read-only use: no DDL on reopen
    st._path = path
    got = asyncio.run(answers(st, q))
    mem = asyncio.run(answers(memory_store(rows), q))
    if got != mem:
        for k in got:
            if got[k] != mem[k]:
                raise SystemExit(f"python sqlite and memory stores disagree on {k}")
    write_json(path + ".answers.json", {"questions": q, "answers": got})
    write_json(path + ".dump.json", rows)


# --------------------------------------------------------------------------- #
# Fixtures
# --------------------------------------------------------------------------- #

def acl_main(out: str) -> None:
    path = os.path.join(out, "acl_main.db")
    groups = populate_main(path)
    emit(path, groups)


def acl_empty(out: str) -> None:
    """A fresh ACL database: what a Python boot creates (the public group
    row only)."""
    path = os.path.join(out, "acl_empty.db")
    SqliteGroupStore(path)
    emit(path, {})


def acl_wal_pending(out: str) -> None:
    """A database whose last commits exist only in its -wal file: the image a
    crashed writer leaves. A reader must see those rows without changing the
    database or the -wal."""
    path = os.path.join(out, "acl_wal_pending.db")
    st = SqliteGroupStore(path)
    run(st.upsert_seen("bvbrc:alice", "bvbrc"))
    run(st.grant("c-one", "user", "bvbrc:alice", "owner", "bvbrc:alice"))
    holder = sqlite3.connect(path)  # keeps the WAL from being checkpointed on close
    holder.execute("PRAGMA wal_autocheckpoint=0")
    holder.execute("SELECT count(*) FROM shares").fetchall()
    run(st.create_service_account("svc-late", "bvbrc:alice", "only in the wal"))
    run(st.disable_service_account("svc-late", "bvbrc:alice"))
    g = run(st.create_group("late", "bvbrc:alice")).id
    run(st.add_member(g, "bvbrc:bob", "bvbrc:alice"))
    run(st.grant("c-one", "group", g, "read", "bvbrc:alice"))
    run(st.grant("c-two", "user", "bvbrc:bob", "owner", "bvbrc:bob"))
    emit(path, {"late": g})
    snap = os.path.join(out, "snap")
    os.makedirs(snap, exist_ok=True)
    shutil.copyfile(path, os.path.join(snap, "acl_wal_pending.db"))
    shutil.copyfile(path + "-wal", os.path.join(snap, "acl_wal_pending.db-wal"))
    holder.close()
    os.unlink(path)
    for suffix in ("-wal", "-shm"):
        if os.path.exists(path + suffix):
            os.unlink(path + suffix)
    shutil.move(os.path.join(snap, "acl_wal_pending.db"), path)
    shutil.move(os.path.join(snap, "acl_wal_pending.db-wal"), path + "-wal")
    os.rmdir(snap)
    with open(path + "-wal", "rb") as f:
        if len(f.read()) <= 32:
            raise SystemExit("wal_pending: the -wal file holds no frames")


def fixtures(out: str) -> None:
    os.makedirs(out, exist_ok=True)
    for name in ("acl_main.db", "acl_empty.db", "acl_wal_pending.db"):
        for suffix in ("", "-wal", "-shm", ".answers.json", ".dump.json"):
            if os.path.exists(os.path.join(out, name + suffix)):
                os.unlink(os.path.join(out, name + suffix))
    acl_main(out)
    acl_empty(out)
    acl_wal_pending(out)
    for name in ("acl_main.db", "acl_empty.db"):
        for suffix in ("-wal", "-shm"):
            if os.path.exists(os.path.join(out, name + suffix)):
                raise SystemExit(f"{name}{suffix} left behind")
    if os.path.exists(os.path.join(out, "acl_wal_pending.db-shm")):
        os.unlink(os.path.join(out, "acl_wal_pending.db-shm"))
    _ = gs  # the module under test, imported for its side-effect-free names


def main(argv: list[str]) -> None:
    if len(argv) == 2 and argv[0] == "fixtures":
        fixtures(argv[1])
    else:
        raise SystemExit(__doc__)


if __name__ == "__main__":
    main(sys.argv[1:])
