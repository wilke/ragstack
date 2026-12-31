"""A PYTHON writer the Go freshness tests steer, one committed operation at a
time: the collection registry, the ACL store and the job store, written by the
store classes the Python API uses.

Usage (the Go tests run it; every path is under t.TempDir())::

    PYTHONPATH=python /rag/envs/ragstack/bin/python \
        go/internal/tenantapi/app/testdata/gen_freshness.py \
        --registry R.db --acl A.db [--jobs J.db]

stdin: one JSON op per line. stdout: ``ready``, then one JSON result per op,
printed AFTER the operation committed.
"""
from __future__ import annotations

import argparse
import asyncio
import json
import sys
from typing import Any

from ragstack.collection_store import CollectionSpec, SqliteCollectionStore
from ragstack.group_store import SqliteGroupStore
from ragstack.jobstore import SqliteJobStore


def run(coro: Any) -> Any:
    return asyncio.run(coro)


def spec(op: dict[str, Any]) -> CollectionSpec:
    cid = op["id"]
    return CollectionSpec(
        id=cid,
        label=op.get("label", f"Label {cid}"),
        owner=op.get("owner", ""),
        collection=op.get("collection", f"phys_{cid}"),
        embedding_api=op.get("api", "sidecar"),
        embedding_model=op.get("model", "fresh-model"),
        embedding_model_dim=op.get("dim", 4),
        embedding_endpoints=op.get("endpoints", []),
        chunk_method="fixed", chunk_size=200, chunk_overlap=20,
    )


def main() -> None:
    p = argparse.ArgumentParser()
    p.add_argument("--registry", required=True)
    p.add_argument("--acl", required=True)
    p.add_argument("--jobs", default="")
    a = p.parse_args()
    reg = SqliteCollectionStore(a.registry)
    acl = SqliteGroupStore(a.acl)
    jobs = SqliteJobStore(a.jobs) if a.jobs else None
    print("ready", flush=True)
    for line in sys.stdin:
        line = line.strip()
        if not line:
            continue
        op = json.loads(line)
        kind = op["op"]
        res: Any = None
        try:
            if kind == "create":
                # The create route: the registry row, then the owner row.
                res = str(run(reg.create(spec(op), limit=None)))
                if op.get("owner") and not op.get("keep_acl"):
                    run(acl.grant(op["id"], "user", op["owner"], "owner", granted_by=op["owner"]))
            elif kind == "put":
                res = run(reg.put(spec(op)))
            elif kind == "delete":
                res = run(reg.delete(op["id"]))
            elif kind == "set_state":
                res = run(reg.set_state(op["id"], op["state"], reason=op.get("reason", "")))
            elif kind == "grant":
                rec = run(acl.grant(op["id"], op.get("type", "user"), op["subject"], op["perm"],
                                    granted_by=op.get("by", "root")))
                res = rec.id
            elif kind == "revoke":
                res = [r.id for r in run(acl.revoke(op["share"], op.get("by", "root")))]
            elif kind == "job":
                assert jobs is not None
                res = run(jobs.create(op["source"], op["tenant"], op.get("collection", ""))).job_id
            else:
                raise ValueError(f"unknown op {kind!r}")
            print(json.dumps({"ok": True, "result": res}), flush=True)
        except Exception as e:  # noqa: BLE001 - reported to the Go test
            print(json.dumps({"ok": False, "error": repr(e)}), flush=True)


if __name__ == "__main__":
    main()
