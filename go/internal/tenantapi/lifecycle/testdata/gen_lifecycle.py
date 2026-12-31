"""Drive the PYTHON collection store and lifecycle gate for the Go lifecycle
package's tests (step P11).

Every registry file is written by ``ragstack.collection_store`` itself; the
gate table is what ``ragstack.api.lifecycle.LifecycleGate.enforce`` really
answers; stamps are parsed by the eviction policy's own reader
(``ragstack.ops.evict.parse_stamp`` / ``lru_stamp``).

Usage (from the repository root)::

    PYTHONPATH=python /rag/envs/ragstack/bin/python \
        go/internal/tenantapi/lifecycle/testdata/gen_lifecycle.py fixtures OUT_DIR

    ... gen_lifecycle.py session --path P          # stdin: one JSON op per line
    ... gen_lifecycle.py writer --path P --seconds S --ids N

``fixtures`` refreshes the committed copy (run by hand) and is run by the Go
tests into a temp dir whenever Python is available. ``session`` is a Python
process the Go tests steer step by step. ``writer`` is the concurrent Python
writer of the stress test; it checks its own invariants and reports them.

It never touches a deployed file: every path is an argument, and the Go tests
pass only paths under t.TempDir().
"""
from __future__ import annotations

import argparse
import asyncio
import json
import os
import random
import shutil
import sqlite3
import sys
import time
from datetime import UTC, datetime
from typing import Any

from fastapi import HTTPException

from ragstack import collection_store as cs
from ragstack.api import lifecycle as lc
from ragstack.api.security import Principal
from ragstack.collection_store import AccessTracker, CollectionSpec, SqliteCollectionStore
from ragstack.ops import evict

FORBIDDEN = (cs.DORMANT, cs.RESTORING, cs.LOST)


def run(coro: Any) -> Any:
    return asyncio.run(coro)


def write_json(path: str, data: Any) -> None:
    with open(path, "w", encoding="utf-8") as f:
        json.dump(data, f, indent=1, ensure_ascii=False, sort_keys=True)
        f.write("\n")


def spec(cid: str, n: int = 0) -> CollectionSpec:
    return CollectionSpec(id=cid, label=f"label {n}", collection=f"ragstack_{abs(hash(cid)) % 10**9}_{n}"
                          if not cid.isidentifier() else f"ragstack_{cid}",
                          embedding_model_dim=384)


def raw(path: str, sql: str, params: list[Any] | None = None) -> list[list[Any]]:
    conn = sqlite3.connect(path)
    try:
        conn.execute("PRAGMA busy_timeout=5000")
        rows = [list(r) for r in conn.execute(sql, params or [])]
        conn.commit()
        return rows
    finally:
        conn.close()


def raw_rows(path: str) -> dict[str, dict[str, Any]]:
    conn = sqlite3.connect(path)
    try:
        conn.execute("PRAGMA busy_timeout=5000")
        conn.row_factory = sqlite3.Row
        return {r["id"]: dict(r) for r in conn.execute("SELECT * FROM collections")}
    finally:
        conn.close()


# --------------------------------------------------------------------------- #
# fixtures: the gate table and the stamp format
# --------------------------------------------------------------------------- #

KEY_CALLER = Principal(tenant="team-a", role="user")
BEARER_CALLER = Principal(tenant="bvbrc:user@bvbrc", role="user", token="not-a-real-token",
                          issuer="bvbrc", subject="user@bvbrc")
RETRY_AFTER = 30


def build_gate_db(path: str) -> None:
    store = SqliteCollectionStore(path)
    for n, cid in enumerate(["active", "archiving", "dormant", "restoring", "restoring-stale",
                             "lost-reason", "lost-bare", "unknown-state", "empty-state", "it's"]):
        run(store.create(CollectionSpec(id=cid, collection=f"ragstack_gate_{n}",
                                        embedding_model_dim=384), limit=None))
    run(store.set_state("archiving", cs.ARCHIVING, reason="archive job 7"))
    run(store.set_state("dormant", cs.DORMANT, reason="evicted"))
    run(store.set_state("restoring", cs.RESTORING, reason="restore requested by team-a (read)"))
    run(store.set_state("restoring-stale", cs.RESTORING, reason="restore requested long ago"))
    run(store.set_state("lost-reason", cs.LOST, reason="sha256 mismatch on versions/3"))
    run(store.set_state("lost-bare", cs.LOST))
    run(store.set_state("it's", cs.DORMANT, reason="evicted"))
    # Shapes the store's own API refuses to write but its reader accepts.
    raw(path, "UPDATE collections SET state = 'purging' WHERE id = 'unknown-state'")
    raw(path, "UPDATE collections SET state = '' WHERE id = 'empty-state'")
    raw(path, "UPDATE collections SET state_changed_at = '2020-01-01T00:00:00+00:00' "
              "WHERE id = 'restoring-stale'")


def gate_table(path: str) -> list[dict[str, Any]]:
    """What Python's gate answers for every row x caller kind, each on a fresh
    copy of the registry (the gate may write)."""
    ids = sorted(raw_rows(path)) + ["missing"]
    out = []
    for cid in ids:
        for bearer in (False, True):
            work = path + ".work"
            for suffix in ("", "-wal", "-shm"):
                if os.path.exists(work + suffix):
                    os.remove(work + suffix)
            shutil.copyfile(path, work)
            store = SqliteCollectionStore(work)
            before = raw_rows(work).get(cid, {})
            tracker = AccessTracker(store)
            gate = lc.LifecycleGate(store, restorer=None, tracker=tracker, cache_seconds=0.0,
                                    retry_after=RETRY_AFTER)
            status, detail, headers = 0, "", {}
            try:
                run(gate.enforce(BEARER_CALLER if bearer else KEY_CALLER, cid, "read"))
            except HTTPException as e:
                status, detail, headers = e.status_code, e.detail, dict(e.headers or {})
            after = raw_rows(work).get(cid, {})
            out.append({
                "id": cid, "bearer": bearer, "status": status, "detail": detail,
                "retry_after": int(headers.get("Retry-After", 0)),
                "touched": tracker.pending > 0,
                "stored_state": before.get("state"),
                "python_wrote": before != after,
                "state_after": after.get("state"),
            })
            for suffix in ("", "-wal", "-shm"):
                if os.path.exists(work + suffix):
                    os.remove(work + suffix)
    return out


def stamp_cases() -> list[dict[str, Any]]:
    rnd = random.Random(11)
    micros = [0, 1, 999_999, 1_000_000, 1_500_000, 1_000_001, 946_684_799_999_999,
              946_684_800_000_000, 1_798_000_000_000_000, 1_798_000_000_000_001,
              1_798_000_000_100_000, 1_798_000_000_999_999, 1_798_000_001_000_000,
              4_102_444_799_999_999, 253_402_300_799_999_999]
    micros += [rnd.randrange(0, 4_102_444_800_000_000) for _ in range(100)]
    micros += [1_798_000_000_000_000 + rnd.randrange(0, 3_000_000) for _ in range(60)]
    out = []
    for us in sorted(set(micros)):
        # Integer arithmetic: fromtimestamp(float) would round.
        dt = datetime.fromtimestamp(us // 1_000_000, UTC).replace(microsecond=us % 1_000_000)
        iso = dt.isoformat()
        parsed = evict.parse_stamp(iso)
        assert parsed is not None and lc._parse_stamp(iso) == parsed
        assert datetime.fromisoformat(iso) == dt
        out.append({"unix_micro": us, "iso": iso})
    return out


def fixtures(out: str) -> None:
    os.makedirs(out, exist_ok=True)
    db = os.path.join(out, "gate.db")
    for suffix in ("", "-wal", "-shm"):
        if os.path.exists(db + suffix):
            os.remove(db + suffix)
    build_gate_db(db)
    write_json(os.path.join(out, "gate_table.json"),
               {"retry_after": RETRY_AFTER, "cases": gate_table(db)})
    write_json(os.path.join(out, "stamps.json"), stamp_cases())
    # Leave ONE file: checkpoint and drop the -wal/-shm of the committed copy.
    conn = sqlite3.connect(db)
    conn.execute("PRAGMA wal_checkpoint(TRUNCATE)")
    conn.close()
    print("ok", flush=True)


# --------------------------------------------------------------------------- #
# session: a Python process steered by the Go test
# --------------------------------------------------------------------------- #

def session(path: str) -> None:
    store = SqliteCollectionStore(path)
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
                res = str(run(store.create(spec(op["id"], op.get("n", 0)), limit=None)))
            elif kind == "touch":
                stamp = op.get("stamp") or cs._now()
                res = {"rows": run(store.touch_accessed(op["ids"], stamp)), "stamp": stamp}
            elif kind == "set_state":
                res = run(store.set_state(op["id"], op["state"], expect=op.get("expect"),
                                          reason=op.get("reason", "")))
            elif kind == "append_version":
                res = run(store.append_version(op["id"], op["version"]))
            elif kind == "dump":
                res = {"records": {r.spec.id: r.model_dump(mode="json")
                                   for r in run(store.list_records())},
                       "raw": raw_rows(path)}
            elif kind == "parse":
                res = [{"evict": evict.parse_stamp(v), "gate": lc._parse_stamp(v)}
                       for v in op["values"]]
            elif kind == "lru":
                recs = run(store.list_records())
                res = [r.spec.id for r in sorted(recs, key=evict.lru_stamp)]
            elif kind == "now":
                res = cs._now()
            elif kind == "raw":
                res = raw(path, op["sql"], op.get("params"))
            elif kind == "integrity":
                res = {"integrity_check": raw(path, "PRAGMA integrity_check"),
                       "journal_mode": raw(path, "PRAGMA journal_mode")[0][0]}
            elif kind == "quit":
                print(json.dumps({"ok": True, "result": None}), flush=True)
                return
            else:
                raise ValueError(f"unknown op {kind!r}")
            print(json.dumps({"ok": True, "result": res}), flush=True)
        except Exception as e:  # noqa: BLE001 - reported to the Go test
            print(json.dumps({"ok": False, "error": repr(e)}), flush=True)


# --------------------------------------------------------------------------- #
# writer: the concurrent Python writer, checking its own invariants
# --------------------------------------------------------------------------- #

def _others(rec: Any) -> dict[str, Any]:
    d = rec.model_dump(mode="json")
    d.pop("last_accessed_at")
    return d


def writer(path: str, seconds: float, n_ids: int, seed: int) -> None:
    store = SqliteCollectionStore(path)
    rnd = random.Random(seed)
    ids = [f"c{i:03d}" for i in range(n_ids)]
    violations: list[str] = []
    errors = 0
    last_error = ""
    lat: list[float] = []
    expected: dict[str, dict[str, Any]] = {}   # every column but last_accessed_at
    last_py: dict[str, str] = {}               # Python's last own stamp per id
    frozen: dict[str, str] = {}                # stamp at the moment a row left the touchable states
    state: dict[str, str] = {}

    def timed(coro_fn: Any) -> Any:
        nonlocal errors, last_error
        t0 = time.perf_counter()
        try:
            return run(coro_fn())
        except Exception as e:  # noqa: BLE001 - the test asserts errors == 0
            errors += 1
            last_error = repr(e)
            return None
        finally:
            lat.append(time.perf_counter() - t0)

    rlat: list[float] = []

    def read(cid: str) -> Any:
        nonlocal errors, last_error
        t0 = time.perf_counter()
        try:
            return run(store.get(cid))
        except Exception as e:  # noqa: BLE001 - the test asserts errors == 0
            errors += 1
            last_error = repr(e)
            raise
        finally:
            rlat.append(time.perf_counter() - t0)

    def note(cid: str) -> Any:
        rec = read(cid)
        expected[cid] = _others(rec)
        return rec

    for i, cid in enumerate(ids):
        if run(store.get(cid)) is None:
            run(store.create(spec(cid, i), limit=None))
        rec = note(cid)
        state[cid] = rec.state
        if rec.state in FORBIDDEN:
            frozen[cid] = rec.last_accessed_at

    def check_frozen(cid: str, where: str) -> None:
        if cid in frozen:
            cur = read(cid).last_accessed_at
            if cur != frozen[cid]:
                violations.append(f"{where}: {cid} in state {state[cid]} had last_accessed_at "
                                  f"{frozen[cid]!r}, now {cur!r}")

    known = {r.spec.id for r in run(store.list_records())}
    print("ready", flush=True)
    deadline = time.monotonic() + seconds
    n = 0
    while time.monotonic() < deadline:
        n += 1
        cid = rnd.choice(ids)
        roll = rnd.random()
        if roll < 0.40:
            batch = sorted({cid, rnd.choice(ids), rnd.choice(ids)})
            for b in batch:
                check_frozen(b, "before python touch")
            stamp = cs._now()
            if timed(lambda: store.touch_accessed(batch, stamp)) is not None:
                for b in batch:
                    last_py[b] = stamp
                    if b in frozen:
                        frozen[b] = stamp  # Python's own statement is unconditional
        elif roll < 0.75:
            new = rnd.choice([cs.ACTIVE, cs.ACTIVE, cs.ARCHIVING, cs.DORMANT, cs.DORMANT,
                              cs.RESTORING, cs.LOST])
            check_frozen(cid, "before python set_state")
            if timed(lambda: store.set_state(cid, new, reason=f"r{n}")) is not None:
                state[cid] = new
                rec = note(cid)
                if new in FORBIDDEN:
                    # Read AFTER the commit: once the row is dormant/restoring/lost
                    # nothing but this process may change the stamp.
                    frozen[cid] = rec.last_accessed_at
                else:
                    frozen.pop(cid, None)
        elif roll < 0.85:
            if timed(lambda: store.append_version(cid, n)) is not None:
                note(cid)
        elif roll < 0.93:
            if timed(lambda: store.set_archive_pending(cid, bool(n % 2))) is not None:
                note(cid)
        else:
            cur = read(cid)
            new_spec = cur.spec.model_copy(update={"label": f"label {n} ✓"})
            if timed(lambda: store.put(new_spec)) is not None:
                note(cid)

    final = {r.spec.id: r for r in run(store.list_records())}
    for cid in ids:
        rec = final.get(cid)
        if rec is None:
            violations.append(f"{cid}: row disappeared")
            continue
        if _others(rec) != expected[cid]:
            diff = {k: (expected[cid].get(k), v) for k, v in _others(rec).items()
                    if expected[cid].get(k) != v}
            violations.append(f"{cid}: columns other than last_accessed_at changed: {diff}")
        if cid in last_py:
            have, want = evict.parse_stamp(rec.last_accessed_at), evict.parse_stamp(last_py[cid])
            if have is None or have < want:
                violations.append(f"{cid}: python stamped {last_py[cid]!r}, row has "
                                  f"{rec.last_accessed_at!r} (lost or lowered)")
        if cid in frozen and rec.last_accessed_at != frozen[cid]:
            violations.append(f"final: {cid} in state {rec.state} had last_accessed_at "
                              f"{frozen[cid]!r}, now {rec.last_accessed_at!r}")
    if set(final) != known:
        violations.append(f"rows appeared or disappeared: {sorted(set(final) ^ known)}")
    lat.sort()
    rlat.sort()

    def pct(p: float, of: list[float] | None = None) -> float:
        xs = lat if of is None else of
        return round(1000 * xs[min(len(xs) - 1, int(p * len(xs)))], 3) if xs else 0.0

    print(json.dumps({
        "ops": len(lat), "errors": errors, "last_error": last_error,
        "p50_ms": pct(0.50), "p99_ms": pct(0.99), "max_ms": pct(1.0),
        "reads": len(rlat), "read_p50_ms": pct(0.50, rlat), "read_p99_ms": pct(0.99, rlat),
        "read_max_ms": pct(1.0, rlat),
        "violations": violations[:20], "violation_count": len(violations),
        "integrity_check": raw(path, "PRAGMA integrity_check"),
        "last_accessed": {c: final[c].last_accessed_at for c in ids if c in final},
        "states": {c: final[c].state for c in ids if c in final},
    }), flush=True)


def main(argv: list[str]) -> None:
    if len(argv) >= 2 and argv[0] == "fixtures":
        fixtures(argv[1])
        return
    p = argparse.ArgumentParser()
    p.add_argument("cmd", choices=("session", "writer"))
    p.add_argument("--path", required=True)
    p.add_argument("--seconds", type=float, default=3.0)
    p.add_argument("--ids", type=int, default=12)
    p.add_argument("--seed", type=int, default=7)
    a = p.parse_args(argv)
    if a.cmd == "session":
        session(a.path)
    else:
        writer(a.path, a.seconds, a.ids, a.seed)


if __name__ == "__main__":
    main(sys.argv[1:])
