#!/usr/bin/env python
"""Prepare registry, ACL and job-store state for a READ-ONLY implementation.

A read-only API (the Go phase-1 API, docs/design/go-api-phase1.md section 6.1,
Tier A) cannot be provisioned over HTTP: collection creation, sharing and
ingest are write routes it does not have. This script builds the state those
routes would have produced by calling the PYTHON stores' own code once, so the
on-disk schema comes from Python and not from a second implementation's guess
(SQLite only; Postgres is out of scope).

Output, all under ``--out`` (created mode 700, must be empty or absent):

    registry.db   SqliteCollectionStore  (``collections`` table)
    acl.db        SqliteGroupStore       (``users``, ``shares``, ``groups``,
                                          ``group_members`` tables)
    jobs.db       SqliteJobStore         (``jobs``, ``job_items`` tables)
    state.env     the settings that point a server at those files
    state.json    what was written (ids, subjects, job ids) for tests to read

``state.env`` holds ``KEY=value`` lines only (no keys, no secrets) and can be
sourced or passed to ``env``. The subjects match the keyed runner's four
principals (conf-admin, conf-nonadmin, conf-p2, conf-b), so the same
``API_KEY_TENANTS`` mapping applies.

Topology written (deterministic apart from the job ids, which Python mints):

    conf-ro-shared   owner conf-admin; read grant to conf-nonadmin; read grant
                     to group conf-readers (member: conf-b)
    conf-ro-private  owner conf-nonadmin; no grants
    conf-ro-admin    owner conf-admin; no grants (readable by neither P2 nor B)

    users            conf-admin (role admin), conf-nonadmin, conf-p2, conf-b
    jobs             one completed job (2 items) owned by conf-nonadmin on
                     conf-ro-private, one failed job owned by conf-b

conf-p2 owns and can read nothing, which is the persona the suite calls P2.
The registry pointer's target (the settings-derived default collection) is not
a row and is not created here; whoever boots the server decides it.

Usage:  python conformance/build_readonly_state.py --out DIR
Needs ``ragstack`` importable (PYTHONPATH=<checkout>/python).
"""

from __future__ import annotations

import argparse
import asyncio
import json
import os
import sys
from pathlib import Path

# The stub embedder the keyed runner boots (dimension 8) is what these
# collections claim to have been built with.
EMBED_DIM = 8
ADMIN, NONADMIN, P2, B = "conf-admin", "conf-nonadmin", "conf-p2", "conf-b"
ISSUER = "conformance"


def _spec(cid: str, owner: str):
    from ragstack.collection_store import CollectionSpec

    return CollectionSpec(
        id=cid,
        label=cid,
        owner=owner,
        collection=cid.replace("-", "_"),
        embedding_api="sidecar",
        embedding_model="conformance-stub",
        embedding_model_dim=EMBED_DIM,
        chunk_method="fixed",
        chunk_size=200,
        chunk_overlap=20,
    )


async def build(out: Path) -> dict:
    from ragstack.collection_store import SqliteCollectionStore
    from ragstack.group_store import SqliteGroupStore
    from ragstack.jobstore import COMPLETED, FAILED, SqliteJobStore

    registry = SqliteCollectionStore(str(out / "registry.db"))
    specs = [
        _spec("conf-ro-shared", ADMIN),
        _spec("conf-ro-private", NONADMIN),
        _spec("conf-ro-admin", ADMIN),
    ]
    for spec in specs:
        await registry.put(spec)

    acl = SqliteGroupStore(str(out / "acl.db"))
    try:
        for subject in (ADMIN, NONADMIN, P2, B):
            await acl.upsert_seen(subject, ISSUER)
        await acl.set_role(ADMIN, "admin", "build_readonly_state")
        # Ownership rows: what the create route writes beside the registry row.
        for spec in specs:
            await acl.grant(spec.id, "user", spec.owner, "owner", spec.owner)
        group = await acl.create_group("conf-readers", ADMIN)
        await acl.add_member(group.id, B, ADMIN)
        await acl.grant("conf-ro-shared", "user", NONADMIN, "read", ADMIN)
        await acl.grant("conf-ro-shared", "group", group.id, "read", ADMIN)
        group_id = group.id
    finally:
        await acl.close()

    jobs = SqliteJobStore(str(out / "jobs.db"))
    done = await jobs.create("conf-ro-doc.txt", NONADMIN, "conf-ro-private")
    await jobs.add_items(done.job_id, [("item-1", "a.txt"), ("item-2", "b.txt")])
    for item in ("item-1", "item-2"):
        await jobs.mark_item(done.job_id, item, "completed", chunk_ids=[f"{item}-c1"])
    await jobs.update(done.job_id, status=COMPLETED, chunk_ids=["item-1-c1", "item-2-c1"])
    failed = await jobs.create("conf-ro-bad.txt", B, "conf-ro-shared")
    await jobs.update(failed.job_id, status=FAILED, error="conformance fixture")
    await jobs.close()

    return {
        "collections": [s.id for s in specs],
        "subjects": {"admin": ADMIN, "nonadmin": NONADMIN, "p2": P2, "b": B},
        "group_id": group_id,
        "jobs": {"completed": done.job_id, "failed": failed.job_id},
    }


def main() -> int:
    ap = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    ap.add_argument("--out", required=True, help="directory to create the state in")
    args = ap.parse_args()
    out = Path(args.out).resolve()
    if out.exists() and any(out.iterdir()):
        print(f"[build_readonly_state] refusing: {out} is not empty", file=sys.stderr)
        return 1
    out.mkdir(parents=True, mode=0o700, exist_ok=True)
    out.chmod(0o700)

    facts = asyncio.run(build(out))

    env = {
        "COLLECTION_STORE_BACKEND": "sqlite",
        "COLLECTION_STORE_PATH": str(out / "registry.db"),
        "USER_STORE_BACKEND": "sqlite",
        "USER_STORE_PATH": str(out / "acl.db"),
        "JOB_STORE_BACKEND": "sqlite",
        "JOB_STORE_PATH": str(out / "jobs.db"),
    }
    (out / "state.env").write_text("".join(f"{k}={v}\n" for k, v in env.items()))
    (out / "state.json").write_text(json.dumps({**facts, "env": env}, indent=2) + "\n")
    for name in ("registry.db", "acl.db", "jobs.db", "state.env", "state.json"):
        os.chmod(out / name, 0o600)
    print(f"[build_readonly_state] wrote {out}")
    for line in (out / "state.env").read_text().splitlines():
        print(line)
    return 0


if __name__ == "__main__":
    sys.exit(main())
