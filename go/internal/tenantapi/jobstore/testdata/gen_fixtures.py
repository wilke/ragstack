"""Build the Go job store reader's test fixtures with the PYTHON job store code.

Every job database under ``fixtures/`` is written by ``ragstack.jobstore``
itself (the legacy shapes by the job store of an older release, read out of
git with ``git show <tag>:python/ragstack/jobstore.py``), never by
hand-written INSERTs. The one exception is ``jobs_odd.db``: rows Python READS
but never writes (a damaged chunk_ids column, an empty warnings column),
made by an UPDATE on a file the current store wrote, to pin how Python
decodes them.

Next to each database is ``<name>.cases.json``: Python's own answers for a
table of calls, produced by calling the FastAPI route functions
(``ingest_status``, ``list_jobs``) and rendering the result the way FastAPI
does (``jsonable_encoder`` + Starlette ``JSONResponse.render``), plus the
store-level answers (``JobStore.get``, ``list_jobs``, ``item_counts``) as
``model_dump(mode="json")``. A call that raises records the exception class.

Usage (from anywhere; the Go test runs it with cwd set to a temp dir)::

    PYTHONPATH=<checkout>/python /rag/envs/ragstack/bin/python \
        go/internal/tenantapi/jobstore/testdata/gen_fixtures.py fixtures OUT_DIR

    ... gen_fixtures.py writer --path P --seconds S

``fixtures`` is run by hand to refresh the committed copy and by the Go test
(into a temp dir) whenever Python is available. ``writer`` is the concurrent
writer of the WAL test: it creates jobs and marks items through
``SqliteJobStore`` for S seconds and prints the number of jobs it created.

Determinism: job ids and the ``updated_at`` clock are made deterministic by
replacing ``uuid4`` and ``_now`` in the jobstore module; everything else is
the real store code. It never touches a deployed file: every path is an
argument.
"""
from __future__ import annotations

import asyncio
import importlib.util
import itertools
import json
import os
import shutil
import sqlite3
import subprocess
import sys
import tempfile
import time
import uuid as _uuid
from types import SimpleNamespace
from typing import Any

from fastapi.encoders import jsonable_encoder
from fastapi.responses import JSONResponse

from ragstack import jobstore as js
from ragstack.api.routers import documents as docs_router
from ragstack.api.routers import jobs as jobs_router
from ragstack.api.security import ROLE_ADMIN, ROLE_USER, Principal

HERE = os.path.dirname(os.path.abspath(__file__))
REPO = os.path.abspath(os.path.join(HERE, "..", "..", "..", "..", ".."))

TENANT_A = "tenant-a"
TENANT_B = "bvbrc:ünï-数据@patricbrc.org"
TENANT_OTHER = "tenant-other"


def run(coro: Any) -> Any:
    return asyncio.run(coro)


def write_json(path: str, data: Any) -> None:
    with open(path, "w", encoding="utf-8") as f:
        json.dump(data, f, indent=1, ensure_ascii=False, sort_keys=True)
        f.write("\n")


# --------------------------------------------------------------------------- #
# Determinism
# --------------------------------------------------------------------------- #

def deterministic(module: Any, prefix: int) -> None:
    """Replace the module's uuid4 and _now with counters (ids sort with
    creation order only by accident; the listing order is rowid)."""
    ids = itertools.count(1)
    clock = itertools.count(0)

    def uuid4() -> _uuid.UUID:
        n = next(ids)
        # Not monotonic in the string: listing order must come from rowid.
        return _uuid.UUID(int=(prefix << 96) | ((n * 2654435761) % (1 << 32)) << 32 | n)

    def now() -> str:
        s = next(clock)
        return f"2026-12-23T{10 + s // 3600 % 10:02d}:{s // 60 % 60:02d}:{s % 60:02d}+00:00"

    module.uuid = SimpleNamespace(uuid4=uuid4)
    if hasattr(module, "_now"):
        module._now = now


def load_release_jobstore(tag: str, name: str) -> Any:
    """The jobstore module of an older release, imported under ``name``."""
    src = subprocess.run(
        ["git", "-C", REPO, "show", f"{tag}:python/ragstack/jobstore.py"],
        check=True, capture_output=True, text=True,
    ).stdout
    tmp = tempfile.mkdtemp(prefix="jobstore-release-")
    path = os.path.join(tmp, f"{name}.py")
    with open(path, "w", encoding="utf-8") as f:
        f.write(src)
    spec = importlib.util.spec_from_file_location(name, path)
    mod = importlib.util.module_from_spec(spec)
    sys.modules[name] = mod
    spec.loader.exec_module(mod)
    shutil.rmtree(tmp)
    return mod


# --------------------------------------------------------------------------- #
# Python's answers
# --------------------------------------------------------------------------- #

def render(model: Any) -> str:
    """The response body FastAPI sends for a route returning ``model``."""
    return JSONResponse(content=jsonable_encoder(model)).body.decode("utf-8")


def outcome(fn: Any) -> dict[str, Any]:
    try:
        return {"ok": True, "value": fn()}
    except Exception as e:  # noqa: BLE001 - the class IS the answer
        return {"ok": False, "error": type(e).__name__}


CALLERS = [
    # (label, tenant, role)
    ("a-user", TENANT_A, ROLE_USER),
    ("a-admin", TENANT_A, ROLE_ADMIN),
    ("b-user", TENANT_B, ROLE_USER),
    ("other-user", TENANT_OTHER, ROLE_USER),
    ("other-researcher", TENANT_OTHER, "researcher"),
    ("other-admin", TENANT_OTHER, ROLE_ADMIN),
]

LIMITS = [1, 2, 3, 25, 100]


def cases_for(path: str, job_ids: list[str], detailed: int = 11) -> dict[str, Any]:
    """Python's answers over the database at ``path``. The first ``detailed``
    jobs (and the absent ids) are asked by every caller and scope; the rest
    (filler) by two, to keep the committed file small."""
    store = js.SqliteJobStore(path)
    brief = set(job_ids[detailed:])
    probe_ids = list(job_ids) + [
        "00000000-0000-0000-0000-000000000000",  # absent
        "absent-ünïcødé-🧬",
        "__healthcheck__",
    ]
    http: list[dict[str, Any]] = []
    for jid in probe_ids:
        for label, tenant, role in (CALLERS[:2] if jid in brief else CALLERS):
            p = Principal(tenant=tenant, role=role)
            res = outcome(lambda jid=jid, p=p: render(run(docs_router.ingest_status(
                jid, principal=p, job_store=store))))
            http.append({"op": "ingest_status", "job_id": jid, "caller": label,
                         "tenant": tenant, "admin": role == ROLE_ADMIN, **res})
    for limit in LIMITS:
        res = outcome(lambda limit=limit: render(run(jobs_router.list_jobs(
            limit=limit, job_store=store))))
        http.append({"op": "list_jobs", "limit": limit, **res})

    def dump(job: Any) -> Any:
        return None if job is None else job.model_dump(mode="json")

    store_cases: list[dict[str, Any]] = []
    for jid in probe_ids:
        scopes: list[tuple[str, str | None, bool]] = [
            ("unscoped", None, False), ("empty-tenant", "", False),
            ("empty-tenant-admin", "", True),
            ("a", TENANT_A, False), ("b", TENANT_B, False), ("other-admin", TENANT_OTHER, True),
        ]
        for label, tenant, admin in ([scopes[0], scopes[3]] if jid in brief else scopes):
            res = outcome(lambda jid=jid, tenant=tenant, admin=admin: dump(run(
                store.get(jid, tenant_id=tenant, is_admin=admin))))
            store_cases.append({"op": "get", "job_id": jid, "scope": label,
                                "tenant": tenant, "admin": admin, **res})
        res = outcome(lambda jid=jid: run(store.item_counts(jid)))
        store_cases.append({"op": "item_counts", "job_id": jid, **res})
    for limit in LIMITS:
        res = outcome(lambda limit=limit: [dump(j) for j in run(store.list_jobs(limit=limit))])
        store_cases.append({"op": "list_jobs", "limit": limit, **res})
    return {"http": http, "store": store_cases}


# --------------------------------------------------------------------------- #
# Fixtures
# --------------------------------------------------------------------------- #

def populate_current(store: Any) -> list[str]:
    """Every status, two tenants plus a legacy unstamped row, items with
    errors, unicode, graph kind, interrupted sweep, >25 jobs. Returns the
    job ids in creation order."""
    ids: list[str] = []

    async def go() -> None:
        # 1. A job in flight when the process "died": swept to failed/interrupted.
        j = await store.create("upload", tenant_id=TENANT_A, collection_id="col-a")
        await store.update(j.job_id, status=js.RUNNING)
        ids.append(j.job_id)
        await store.fail_interrupted()
        # 2. A legacy-style unstamped row (tenant_id ""), completed.
        j = await store.create("/ingest/legacy.pdf")
        await store.update(j.job_id, status=js.COMPLETED, chunk_ids=["legacy-1"])
        ids.append(j.job_id)
        # 3. Accepted, nothing else.
        j = await store.create("upload", tenant_id=TENANT_A, collection_id="col-a")
        ids.append(j.job_id)
        # 4. Running manifest run with items: pending, completed, failed.
        j = await store.create("manifest:/ingest/batch.jsonl", tenant_id=TENANT_A,
                               collection_id="col-a")
        await store.update(j.job_id, status=js.RUNNING)
        await store.add_items(j.job_id, [("doc-1", "/a/1.pdf"), ("doc-2", "/a/2.pdf"),
                                         ("doc-3", "/a/3.pdf"), ("doc-4", "/a/4.pdf"),
                                         ("doc-5", "/a/5.pdf")])
        await store.mark_item(j.job_id, "doc-1", js.COMPLETED, ["c-1a", "c-1b"])
        await store.mark_item(j.job_id, "doc-2", js.FAILED, error="LoaderError")
        await store.mark_item(j.job_id, "doc-3", js.FAILED, error="HTTPStatusError")
        ids.append(j.job_id)
        # 5. Completed with unicode chunk ids, a warning, an archive ref.
        j = await store.create("/ingest/données/数据-🧬.pdf", tenant_id=TENANT_A,
                               collection_id="bibliothèque-数据")
        await store.update(
            j.job_id, status=js.COMPLETED, chunk_ids=["c1", "c2", "数据-🧬-3"],
            warnings=["symbol_glossary_degraded: 1 of 2 document(s) (timeout=1) "
                      "endpoint mango:8011", "ünïcödé ✓ \"quoted\" <tag> & amp"],
            archive_ref="ws:///awilke@bvbrc/home/ragstack/col-a/versions/3/",
        )
        ids.append(j.job_id)
        # 6. Failed with an error label.
        j = await store.create("upload", tenant_id=TENANT_A, collection_id="col-a")
        await store.update(j.job_id, status=js.FAILED, error="HTTPStatusError")
        ids.append(j.job_id)
        # 7. Tenant B graph extraction, running.
        j = await store.create("graph:col-b", tenant_id=TENANT_B, collection_id="col-b",
                               kind=js.KIND_GRAPH)
        await store.update(j.job_id, status=js.RUNNING)
        ids.append(j.job_id)
        # 8. Tenant B completed manifest, every item completed.
        j = await store.create("manifest:/ingest/b.jsonl", tenant_id=TENANT_B,
                               collection_id="col-b")
        await store.add_items(j.job_id, [("b-1", "/b/1"), ("b-2", "/b/2")])
        await store.mark_item(j.job_id, "b-1", js.COMPLETED, ["b-c1"])
        await store.mark_item(j.job_id, "b-2", js.COMPLETED, [])
        await store.update(j.job_id, status=js.COMPLETED)
        ids.append(j.job_id)
        # 9. An item status outside pending|completed|failed (mark_item takes
        #    any string): counted in the poll's total, absent from /v1/jobs.
        j = await store.create("manifest:/ingest/c.jsonl", tenant_id=TENANT_A)
        await store.add_items(j.job_id, [("x-1", "/x/1"), ("x-2", "/x/2")])
        await store.mark_item(j.job_id, "x-1", "skipped")
        await store.update(j.job_id, status=js.RUNNING)
        ids.append(j.job_id)
        # 10. A status string Python never writes today (update takes any):
        #     reported verbatim.
        j = await store.create("upload", tenant_id=TENANT_B)
        await store.update(j.job_id, status="cancelled", error="Cancelled")
        ids.append(j.job_id)
        # 11. Items registered but none attempted: all pending.
        j = await store.create("manifest:/ingest/d.jsonl", tenant_id=TENANT_B)
        await store.add_items(j.job_id, [("p-1", "/p/1"), ("p-2", "/p/2"), ("p-3", "/p/3")])
        ids.append(j.job_id)
        # 12-31. Filler, so the default limit (25) and the cap (100) both cut
        #        or not as Python does.
        statuses = [js.ACCEPTED, js.RUNNING, js.COMPLETED, js.FAILED]
        for n in range(20):
            tenant = TENANT_A if n % 2 == 0 else TENANT_B
            j = await store.create(f"/ingest/filler-{n:02d}.md", tenant_id=tenant)
            st = statuses[n % 4]
            if st != js.ACCEPTED:
                await store.update(j.job_id, status=st,
                                   chunk_ids=[f"f{n}-{k}" for k in range(n % 3)],
                                   error="RuntimeError" if st == js.FAILED else "")
            ids.append(j.job_id)

    run(go())
    return ids


def make_current(out: str) -> None:
    deterministic(js, 0xA)
    path = os.path.join(out, "jobs_current.db")
    store = js.SqliteJobStore(path)
    ids = populate_current(store)
    write_json(path + ".cases.json", {"job_ids": ids, **cases_for(path, ids)})


def make_wal_pending(out: str) -> None:
    """Commits that exist only in the -wal (a live or crashed writer's image):
    a holding connection keeps the WAL from being checkpointed while the store
    writes, and the pair is copied while it is still held."""
    deterministic(js, 0xB)
    work = tempfile.mkdtemp(prefix="jobs-wal-")
    src = os.path.join(work, "jobs.db")
    store = js.SqliteJobStore(src)
    ids: list[str] = []

    async def base() -> None:
        j = await store.create("upload", tenant_id=TENANT_A)
        await store.update(j.job_id, status=js.COMPLETED, chunk_ids=["w-1"])
        ids.append(j.job_id)

    run(base())
    holder = sqlite3.connect(src)
    holder.execute("PRAGMA wal_autocheckpoint=0")
    holder.execute("SELECT COUNT(*) FROM jobs").fetchone()

    async def pending() -> None:
        j = await store.create("upload", tenant_id=TENANT_A)
        await store.add_items(j.job_id, [("w-a", "/w/a"), ("w-b", "/w/b")])
        await store.mark_item(j.job_id, "w-a", js.FAILED, error="LoaderError")
        await store.update(j.job_id, status=js.RUNNING)
        ids.append(j.job_id)
        await store.update(ids[0], status=js.FAILED, error="interrupted")
        j = await store.create("upload", tenant_id=TENANT_B)
        ids.append(j.job_id)

    run(pending())
    dst = os.path.join(out, "jobs_wal_pending.db")
    shutil.copyfile(src, dst)
    shutil.copyfile(src + "-wal", dst + "-wal")
    if os.path.getsize(dst + "-wal") == 0:
        raise SystemExit("wal fixture: the -wal is empty")
    cases = cases_for(src, ids)  # Python reads the live pair, not the copy
    holder.close()
    shutil.rmtree(work)
    write_json(dst + ".cases.json", {"job_ids": ids, **cases})


def make_legacy(out: str) -> None:
    """A v0.5.0 job file (jobs without tenant_id..warnings) written by that
    release's store, and the same file after the current store migrated it."""
    old = load_release_jobstore("v0.5.0", "jobstore_v0_5_0")
    deterministic(old, 0xC)
    path = os.path.join(out, "jobs_v0_5_0.db")
    store = old.SqliteJobStore(path)
    ids: list[str] = []

    async def go() -> None:
        j = await store.create("/ingest/old.pdf")
        await store.update(j.job_id, status="completed", chunk_ids=["o-1", "o-2"])
        ids.append(j.job_id)
        j = await store.create("manifest:/ingest/old.jsonl")
        await store.add_items(j.job_id, [("o-a", "/o/a"), ("o-b", "/o/b")])
        await store.mark_item(j.job_id, "o-a", "completed", ["o-a-1"])
        await store.update(j.job_id, status="running")
        ids.append(j.job_id)

    run(go())
    migrated = os.path.join(out, "jobs_v0_5_0_migrated.db")
    shutil.copyfile(path, migrated)
    deterministic(js, 0xD)
    js.SqliteJobStore(migrated)  # the current store's boot migration
    write_json(migrated + ".cases.json", {"job_ids": ids, **cases_for(migrated, ids)})


def make_v1_6_20(out: str) -> None:
    """The last release before the warnings column (#847, v1.6.21)."""
    old = load_release_jobstore("v1.6.20", "jobstore_v1_6_20")
    deterministic(old, 0xE)
    path = os.path.join(out, "jobs_v1_6_20.db")
    store = old.SqliteJobStore(path)
    run(store.create("upload", tenant_id=TENANT_A))


def make_odd(out: str) -> None:
    """Rows Python reads but never writes. Python's answers pin the decode:
    warnings '' reads as [] (``warnings or "[]"``); a chunk_ids that is not
    a JSON list of strings makes every read of the row raise."""
    deterministic(js, 0xF)
    path = os.path.join(out, "jobs_odd.db")
    store = js.SqliteJobStore(path)
    ids: list[str] = []

    async def go() -> None:
        for n in range(5):
            j = await store.create(f"/odd/{n}", tenant_id=TENANT_A)
            ids.append(j.job_id)

    run(go())
    with sqlite3.connect(path) as conn:
        conn.execute("UPDATE jobs SET warnings = '' WHERE job_id = ?", (ids[0],))
        conn.execute("UPDATE jobs SET chunk_ids = 'not json' WHERE job_id = ?", (ids[1],))
        conn.execute("UPDATE jobs SET chunk_ids = '{\"a\": 1}' WHERE job_id = ?", (ids[2],))
        conn.execute("UPDATE jobs SET chunk_ids = '[1, 2]' WHERE job_id = ?", (ids[3],))
        conn.execute("UPDATE jobs SET warnings = 'null' WHERE job_id = ?", (ids[4],))
    conn.close()
    write_json(path + ".cases.json", {"job_ids": ids, **cases_for(path, ids)})


def make_shapes(out: str) -> None:
    """Files the Go reader must refuse: no jobs table, a view, no job_items."""
    with sqlite3.connect(os.path.join(out, "jobs_no_table.db")) as c:
        c.execute("CREATE TABLE unrelated (x TEXT)")
    c.close()
    deterministic(js, 0x1)
    view = os.path.join(out, "jobs_view.db")
    js.SqliteJobStore(view)
    with sqlite3.connect(view) as c:
        c.execute("ALTER TABLE jobs RENAME TO jobs_real")
        c.execute("CREATE VIEW jobs AS SELECT * FROM jobs_real")
    c.close()
    noitems = os.path.join(out, "jobs_no_items.db")
    js.SqliteJobStore(noitems)
    with sqlite3.connect(noitems) as c:
        c.execute("DROP TABLE job_items")
    c.close()


def drop_sidecars(out: str) -> None:
    """Every fixture but the wal one is a single file (Python's last close
    checkpointed it; the files stay in WAL mode, as on a tenant). No -shm is
    committed: it is a per-host index the reader rebuilds."""
    for name in os.listdir(out):
        if name.endswith("-shm") or (name.endswith("-wal")
                                     and name != "jobs_wal_pending.db-wal"):
            os.remove(os.path.join(out, name))


def fixtures(out: str) -> None:
    os.makedirs(out, exist_ok=True)
    for name in os.listdir(out):
        if name.startswith("jobs_"):
            os.remove(os.path.join(out, name))
    make_current(out)
    make_wal_pending(out)
    make_legacy(out)
    make_v1_6_20(out)
    make_odd(out)
    make_shapes(out)
    drop_sidecars(out)


# --------------------------------------------------------------------------- #
# Concurrent writer
# --------------------------------------------------------------------------- #

def writer(path: str, seconds: float) -> None:
    store = js.SqliteJobStore(path)
    deadline = time.monotonic() + seconds
    n = 0

    async def go() -> None:
        nonlocal n
        while time.monotonic() < deadline:
            j = await store.create("upload", tenant_id=TENANT_A)
            await store.add_items(j.job_id, [(f"i-{k}", f"/w/{k}") for k in range(3)])
            await store.mark_item(j.job_id, "i-0", js.COMPLETED, ["c"])
            await store.update(j.job_id, status=js.COMPLETED, chunk_ids=["c"])
            n += 1

    run(go())
    print(n)


def main(argv: list[str]) -> None:
    if len(argv) == 2 and argv[0] == "fixtures":
        fixtures(argv[1])
        return
    if len(argv) == 5 and argv[0] == "writer" and argv[1] == "--path" and argv[3] == "--seconds":
        writer(argv[2], float(argv[4]))
        return
    raise SystemExit(__doc__)


if __name__ == "__main__":
    main(sys.argv[1:])
