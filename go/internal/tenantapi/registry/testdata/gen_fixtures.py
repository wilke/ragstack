"""Build the Go registry reader's test fixtures with the PYTHON store code.

Every registry file under ``fixtures/`` is written by ``ragstack.collection_store``
itself (or, for the legacy shapes, by the collection store of an older release
extracted with ``git archive``), never by hand-written SQL, so the Go reader is
tested against what Python really writes. Next to each file is the
``*.expected.json`` that Python's own ``list_records()`` returns for it.

Usage (from the repository root)::

    PYTHONPATH=python /rag/envs/ragstack/bin/python \
        go/internal/tenantapi/registry/testdata/gen_fixtures.py fixtures OUT_DIR

    ... gen_fixtures.py writer --backend sqlite|json --path P --seconds S
    ... gen_fixtures.py hold --path P             # stdin: write | quit

``fixtures`` is run by hand to refresh the committed copy and by the Go test
(into a temp dir) whenever Python is available. ``writer`` is the concurrent
writer of the WAL test. ``hold`` keeps a SQLite registry open with commits
pending in its -wal (a live Python process), for the byte-identity test.

It never touches a deployed file: every path is an argument, and the Go test
passes only paths under t.TempDir().
"""
from __future__ import annotations

import asyncio
import json
import os
import shutil
import sqlite3
import subprocess
import sys
import tarfile
import tempfile
import time
from types import SimpleNamespace
from typing import Any

from ragstack import collection_store as cs
from ragstack.collection_store import (
    CollectionRecord,
    CollectionSpec,
    JsonFileCollectionStore,
    SqliteCollectionStore,
    with_lifecycle,
)
from ragstack.embed_input import role_identity
from ragstack.provenance import chunk_descriptor, spec_hash
from ragstack.stores.qdrant import collection_name

HERE = os.path.dirname(os.path.abspath(__file__))
REPO = os.path.abspath(os.path.join(HERE, "..", "..", "..", "..", ".."))


def run(coro: Any) -> Any:
    return asyncio.run(coro)


def dump_records(records: list[CollectionRecord]) -> list[dict[str, Any]]:
    return [r.model_dump(mode="json") for r in records]


def write_json(path: str, data: Any) -> None:
    with open(path, "w", encoding="utf-8") as f:
        json.dump(data, f, indent=1, ensure_ascii=False, sort_keys=True)
        f.write("\n")


# --------------------------------------------------------------------------- #
# Specs
# --------------------------------------------------------------------------- #

def minimal_spec() -> CollectionSpec:
    """Every optional field at its default / None."""
    return CollectionSpec(id="minimal", collection="ragstack_minimal", embedding_model_dim=384)


def full_spec() -> CollectionSpec:
    """Every optional field set."""
    return CollectionSpec(
        id="full",
        label="Full spec",
        owner="bvbrc:alice@patricbrc.org",
        collection="ragstack_full_vec",
        text_index="ragstack_full_text",
        embedding_api="openai",
        embedding_model="nvidia/llama-embed-nemotron-8b",
        embedding_model_dim=4096,
        embedding_endpoints=["http://b:8000/v1", "http://a:8000/v1"],
        embedding_sidecar_url="http://sidecar:50053",
        chunk_method="semantic",
        chunk_size=512,
        chunk_overlap=0,
        chunk_params={"buffer_size": 2, "breakpoint_percentile_threshold": 95.0,
                      "min_chunk_length": 0, "nested": {"z": [1, 2.5, 1e-05, 1e16, True, None]}},
        max_chunks=0,
        embedding_extra_body={"encoding_format": "float", "truncate": "END"},
        embedding_input_normalize=["uppercase", "strip_whitespace"],
        embedding_max_input_chars=8000,
        embedding_input_overflow="refuse",
        vector_datatype="float16",
        embedding_query_prefix="Instruct: retrieve passages\nQuery: ",
        embedding_passage_prefix="passage: ",
        embedding_query_extra_body={"input_type": "query"},
        embedding_output_dim=1024,
    )


def empty_values_spec() -> CollectionSpec:
    """Optional fields set to their EMPTY values ({} / [] / "" / 0), which are
    values ("send none"), not NULL ("inherit")."""
    return CollectionSpec(
        id="empties",
        collection="ragstack_empties",
        embedding_api="sidecar",
        embedding_model_dim=768,
        embedding_extra_body={},
        embedding_input_normalize=[],
        embedding_max_input_chars=0,
        embedding_query_prefix="",
        embedding_passage_prefix="",
        embedding_query_extra_body={},
        vector_datatype="float32",
        max_chunks=250000,
    )


def unicode_spec() -> CollectionSpec:
    return CollectionSpec(
        id="bibliothèque-数据-🧬",
        label="Ünïcödé label ✓",
        owner="oidc:https://issuer.example/ünï",
        collection="ragstack_lib_biblioth_que_768_1a2b3c4d",
        embedding_model="modèle/ü",
        embedding_model_dim=768,
        chunk_method="sentence",
        chunk_size=-1,
        chunk_params={"clé": "välue", "size_unit": "tokens"},
        embedding_query_prefix="requête : ",
    )


# --------------------------------------------------------------------------- #
# Fixtures
# --------------------------------------------------------------------------- #

def sqlite_current(out: str) -> None:
    path = os.path.join(out, "sqlite_current.db")
    store = SqliteCollectionStore(path)
    for spec in (minimal_spec(), full_spec(), empty_values_spec(), unicode_spec()):
        run(store.put(spec))
    # Lifecycle bookkeeping through the store's own methods.
    run(store.set_state("full", cs.DORMANT, reason="evicted: idle 30d"))
    run(store.append_version("full", 1))
    run(store.append_version("full", 2))
    run(store.append_graph_version("full", 1))
    run(store.set_archive_pending("empties", True))
    run(store.touch_accessed(["minimal", "full"], stamp="2026-12-01T00:00:00+00:00"))
    run(store.next_version("minimal"))  # archive_version: bookkeeping, never read
    # A legacy `default` row (#276): every store drops it on read and deletes it
    # on its next write, so it can only be produced by bypassing put(). The row
    # itself is the store's own row tuple and INSERT statement.
    rec = cs.make_record(CollectionSpec(id="default", collection="ragstack_default_x",
                                        embedding_model_dim=8))
    with sqlite3.connect(path) as conn:
        conn.execute(cs._INSERT_SQLITE, cs._record_to_row(rec))
    conn.close()
    write_json(path + ".expected.json", dump_records(run(store.list_records())))


def sqlite_wal_pending(out: str) -> None:
    """A database whose last commits exist only in its -wal file: the image a
    crashed writer leaves. A reader must see those rows without changing the
    database or the -wal (the Go reader opens it mode=ro)."""
    path = os.path.join(out, "sqlite_wal_pending.db")
    store = SqliteCollectionStore(path)
    run(store.put(minimal_spec()))
    holder = sqlite3.connect(path)  # keeps the WAL from being checkpointed on close
    holder.execute("PRAGMA wal_autocheckpoint=0")
    holder.execute("SELECT count(*) FROM collections").fetchall()
    run(store.put(full_spec()))
    run(store.set_state("minimal", cs.LOST, reason="archive missing"))
    expected = dump_records(run(store.list_records()))
    snap = os.path.join(out, "snap")
    os.makedirs(snap, exist_ok=True)
    shutil.copyfile(path, os.path.join(snap, "sqlite_wal_pending.db"))
    shutil.copyfile(path + "-wal", os.path.join(snap, "sqlite_wal_pending.db-wal"))
    holder.close()
    os.unlink(path)
    for suffix in ("-wal", "-shm"):
        if os.path.exists(path + suffix):
            os.unlink(path + suffix)
    shutil.move(os.path.join(snap, "sqlite_wal_pending.db"), path)
    shutil.move(os.path.join(snap, "sqlite_wal_pending.db-wal"), path + "-wal")
    os.rmdir(snap)
    with open(path + "-wal", "rb") as f:
        if len(f.read()) <= 32:
            raise SystemExit("wal_pending: the -wal file holds no frames")
    write_json(path + ".expected.json", expected)


def sqlite_empty(out: str) -> None:
    """A fresh schema with no rows: what a Python boot creates."""
    SqliteCollectionStore(os.path.join(out, "sqlite_empty.db"))


def sqlite_no_table(out: str) -> None:
    """A SQLite file that is not a registry (no collections table)."""
    with sqlite3.connect(os.path.join(out, "sqlite_no_table.db")) as conn:
        conn.execute("PRAGMA journal_mode=WAL")
        conn.execute("CREATE TABLE something_else (x INTEGER)")
    conn.close()


_LEGACY_SCRIPT = r"""
import asyncio, inspect, sys
from ragstack.collection_store import CollectionSpec, SqliteCollectionStore
store = SqliteCollectionStore(sys.argv[1])
fields = set(CollectionSpec.model_fields)
spec = {"id": "legacy", "collection": "ragstack_legacy", "embedding_model_dim": 384,
        "label": "Legacy", "embedding_model": "BAAI/bge-small-en-v1.5"}
if "owner" in fields:
    spec["owner"] = "bvbrc:bob"
r = store.put(CollectionSpec(**spec))
if inspect.iscoroutine(r):
    asyncio.run(r)
"""


def sqlite_legacy(out: str, tag: str) -> None:
    """A registry written by the collection store of release ``tag``: a table
    shape the current Python migrates in place on boot and Go must refuse."""
    name = f"sqlite_{tag.replace('.', '_')}.db"
    with tempfile.TemporaryDirectory() as tmp:
        archive = os.path.join(tmp, "src.tar")
        with open(archive, "wb") as f:
            subprocess.run(["git", "-C", REPO, "archive", tag, "python/ragstack"],
                           stdout=f, check=True)
        with tarfile.open(archive) as t:
            t.extractall(tmp, filter="data")
        env = dict(os.environ, PYTHONPATH=os.path.join(tmp, "python"))
        subprocess.run([sys.executable, "-c", _LEGACY_SCRIPT, os.path.join(out, name)],
                       env=env, check=True, cwd=tmp)


def json_registry(out: str) -> None:
    path = os.path.join(out, "registry.json")
    store = JsonFileCollectionStore(SimpleNamespace(collections_file=path, collections_json=""))
    for spec in (minimal_spec(), full_spec(), empty_values_spec(), unicode_spec()):
        assert run(store.create(spec, limit=None)) == cs.CreateOutcome.CREATED
    run(store.set_state("full", cs.RESTORING, reason="restore submitted"))
    run(store.append_version("full", 3))
    run(store.set_archive_pending("unicode-missing", True))  # no row: no-op
    run(store.set_archive_pending("empties", True))
    run(store.touch_accessed(["minimal"], stamp="2026-12-02T00:00:00+00:00"))
    # A hand-authored comment key (prod's `_alias_note`) and a legacy `default`
    # row, both of which the store keeps in the file and ignores on read.
    rows = cs.read_json_file(path)
    rows[0]["_alias_note"] = "kept verbatim, ignored on read"
    rows.append({"id": "default", "collection": "ragstack_x", "embedding_model_dim": 8})
    cs.write_json_file(path, rows)
    write_json(path + ".expected.json", dump_records(run(store.list_records())))


# Rows exercising CollectionSpec's validation and coercion, and the lifecycle
# sidecar's tolerance. Each is fed to the same functions the JSON backend
# uses; Python's answer (the record, or "error") is the expectation.
def json_cases(out: str) -> None:
    base = {"id": "c", "collection": "q", "embedding_model_dim": 8}
    rows: list[tuple[str, dict[str, Any], Any]] = []

    def add(name: str, lifecycle: Any = None, **kw: Any) -> None:
        row = dict(base)
        for k, v in kw.items():
            if v is _DROP:
                row.pop(k, None)
            else:
                row[k] = v
        rows.append((name, row, lifecycle))

    add("plain")
    add("missing_id", id=_DROP)
    add("missing_collection", collection=_DROP)
    add("missing_dim", embedding_model_dim=_DROP)
    add("dim_str", embedding_model_dim="8")
    add("dim_str_ws", embedding_model_dim=" 8 ")
    add("dim_str_plus", embedding_model_dim="+8")
    add("dim_str_float", embedding_model_dim="8.0")
    add("dim_str_underscore", embedding_model_dim="1_000")
    add("dim_float_integral", embedding_model_dim=8.0)
    add("dim_float_frac", embedding_model_dim=8.5)
    add("dim_bool", embedding_model_dim=True)
    add("dim_null", embedding_model_dim=None)
    add("dim_negative", embedding_model_dim=-3)
    add("dim_list", embedding_model_dim=[8])
    add("id_int", id=5)
    add("label_null", label=None)
    add("owner_null", owner=None)
    add("text_index_set", text_index="t")
    add("api_sidecar", embedding_api="sidecar")
    add("endpoints_str", embedding_endpoints="x")
    add("endpoints_int_item", embedding_endpoints=[1])
    add("endpoints_ok", embedding_endpoints=["b", "a"])
    add("chunk_size_str", chunk_size="512")
    add("chunk_size_null", chunk_size=None)
    add("chunk_overlap_float", chunk_overlap=64.0)
    add("chunk_params_null", chunk_params=None)
    add("chunk_params_list", chunk_params=[1])
    add("chunk_params_floats", chunk_params={"a": 1.0, "b": 1e-07, "c": 12345678901234567890,
                                             "d": 1.5e300, "é": "ü", "z": [None, False]})
    add("max_chunks_neg", max_chunks=-1)
    add("max_chunks_str", max_chunks="3")
    add("max_chunks_zero", max_chunks=0)
    add("extra_body_str", embedding_extra_body='{"a": 1}')
    add("extra_body_blank_str", embedding_extra_body="   ")
    add("extra_body_list", embedding_extra_body=[1])
    add("extra_body_reserved", embedding_extra_body={"model": "x"})
    add("extra_body_secret_camel", embedding_extra_body={"accessToken": "x"})
    add("extra_body_secret_nested", embedding_extra_body={"opts": [{"api-key": "x"}]})
    add("extra_body_secret_upper", embedding_extra_body={"APIKey": "x"})
    add("extra_body_not_secret", embedding_extra_body={"keyboard": 1, "monkey": 2, "tokens": 3})
    add("extra_body_big", embedding_extra_body={"x": "y" * 5000})
    add("extra_body_at_cap", embedding_extra_body={"x": "y" * 4088})
    add("extra_body_over_cap_unicode", embedding_extra_body={"x": "é" * 2045})
    add("extra_body_sidecar", embedding_api="sidecar", embedding_extra_body={"a": 1})
    add("extra_body_sidecar_empty", embedding_api="sidecar", embedding_extra_body={})
    add("normalize_csv", embedding_input_normalize=" uppercase , strip_whitespace ")
    add("normalize_json_str", embedding_input_normalize='["uppercase"]')
    add("normalize_dupes", embedding_input_normalize=["uppercase", "uppercase", " uppercase"])
    add("normalize_unknown", embedding_input_normalize=["lower"])
    add("normalize_empty_str", embedding_input_normalize="")
    add("normalize_int", embedding_input_normalize=5)
    add("max_input_chars_str", embedding_max_input_chars="7")
    add("max_input_chars_over", embedding_max_input_chars=2_147_483_648)
    add("max_input_chars_neg", embedding_max_input_chars=-1)
    add("overflow_upper", embedding_input_overflow=" WARN ")
    add("overflow_bad", embedding_input_overflow="drop")
    add("overflow_int", embedding_input_overflow=5)
    add("datatype_upper", vector_datatype=" FLOAT16 ")
    add("datatype_bad", vector_datatype="int8")
    add("datatype_int", vector_datatype=16)
    add("prefix_ok", embedding_query_prefix="Instruct: x\n\tQuery: ")
    add("prefix_empty", embedding_query_prefix="")
    add("prefix_cr", embedding_query_prefix="a\rb")
    add("prefix_del", embedding_passage_prefix="a\x7fb")
    add("prefix_long", embedding_query_prefix="é" * 2001)
    add("prefix_at_cap", embedding_query_prefix="é" * 2000)
    add("prefix_int", embedding_query_prefix=5)
    add("query_extra_body_ok", embedding_query_extra_body={"input_type": "query"})
    add("query_extra_body_reserved", embedding_query_extra_body={"input": "x"})
    add("output_dim_ok", embedding_output_dim=4)
    add("output_dim_eq", embedding_output_dim=8)
    add("output_dim_over", embedding_output_dim=9)
    add("output_dim_zero", embedding_output_dim=0)
    add("output_dim_float", embedding_output_dim=4.0)
    add("output_dim_str", embedding_output_dim="4")
    add("output_dim_bool", embedding_output_dim=True)
    add("output_dim_dimensions", embedding_output_dim=4, embedding_extra_body={"dimensions": 4})
    add("output_dim_q_dimensions", embedding_output_dim=4,
        embedding_query_extra_body={"dimensions": 4})
    add("dimensions_without_output_dim", embedding_extra_body={"dimensions": 4})
    add("unknown_key", _note="x")
    # Lifecycle sidecar entries (with_lifecycle).
    add("lc_dormant", lifecycle={"state": "dormant", "state_reason": "r",
                                 "state_changed_at": "t", "versions": [1, "2", 3.9],
                                 "archive_pending": 1, "last_accessed_at": "a",
                                 "graph_archived_versions": [2]})
    add("lc_unknown_state", lifecycle={"state": "frozen"})
    add("lc_pending_str", lifecycle={"archive_pending": "false"})
    add("lc_pending_zero", lifecycle={"archive_pending": 0})
    add("lc_versions_null", lifecycle={"versions": None})
    add("lc_versions_bad", lifecycle={"versions": ["x"]})
    add("lc_partial", lifecycle={"last_accessed_at": "2026-01-01"})
    add("lc_empty", lifecycle={})
    add("lc_not_dict", lifecycle=[1])

    cases = []
    for name, row, lifecycle in rows:
        try:
            spec = CollectionSpec.model_validate(row)
            data = lifecycle if isinstance(lifecycle, dict) else None
            rec = with_lifecycle(CollectionRecord(spec=spec, spec_hash=spec.spec_hash()), data)
            expect: Any = rec.model_dump(mode="json")
        except Exception as e:  # noqa: BLE001 - recorded as the expectation
            expect = {"error": f"{type(e).__name__}: {str(e).splitlines()[0]}"}
        cases.append({"name": name, "row": row, "lifecycle": lifecycle, "expect": expect})
    write_json(os.path.join(out, "json_cases.json"), cases)


class _Drop:
    pass


_DROP = _Drop()


def naming_golden(out: str) -> None:
    """collection_name / chunk_descriptor / role_identity / spec_hash over a
    fixed grid of inputs (plan 4.3.1: the naming golden table)."""
    descs = [
        None, "", chunk_descriptor("fixed_token", 512, 64),
        chunk_descriptor("fixed", 1000, 200),
        chunk_descriptor("semantic", None, None, {"buffer_size": 2,
                                                  "breakpoint_percentile_threshold": 95.0}),
        chunk_descriptor("sentence", -1, None, {"size_unit": "tokens", "clé": "ü"}),
        chunk_descriptor("words", 300, 30, {"f": 1e-05, "g": 1234567.0, "h": 1e16,
                                            "i": [True, None, 0.1], "j": {"b": 1, "a": 2}}),
    ]
    roles = [
        None, "",
        role_identity({"embedding_query_prefix": "query: "}),
        role_identity({"embedding_query_prefix": "Instruct: é\nQuery: ",
                       "embedding_passage_prefix": "passage: ",
                       "embedding_query_extra_body": {"input_type": "query", "n": 1.0},
                       "embedding_output_dim": 1024}),
    ]
    models = [None, "", "text-embedding-3-small", "BAAI/bge-base-en-v1.5",
              "nvidia/llama-embed-nemotron-8b", "Ünïcode Model ✓", "x" * 60,
              "__under__score__", "A-B.C/D"]
    names = [None, "", "open access", "open-access", "Bibliothèque", "数据",
             "a" * 31 + "_b" * 10, "___"]
    bases = ["ragstack", "rs-tenant.A"]
    dims = [384, 768, 4096, 0]
    names_out = []
    i = 0
    for base in bases:
        for model in models:
            for dim in dims:
                for chunk in descs:
                    for name in names:
                        for embed in roles:
                            i += 1
                            if i % 79:  # a deterministic ~1.3% sample of the grid
                                continue
                            names_out.append({
                                "base": base, "model": model, "dim": dim, "chunk": chunk,
                                "name": name, "embed": embed,
                                "out": collection_name(base, model, dim, chunk=chunk,
                                                       name=name, embed=embed),
                            })
    # The settings-derived default's three shapes, always present.
    for model in models:
        for chunk in (None, descs[2]):
            for embed in (None, roles[2]):
                names_out.append({"base": "ragstack", "model": model, "dim": 768,
                                  "chunk": chunk, "name": None, "embed": embed,
                                  "out": collection_name("ragstack", model, 768, chunk=chunk,
                                                         embed=embed)})
    chunks = []
    for method, size, overlap, params in [
        ("", None, None, None), ("fixed", 1000, 200, None), ("fixed", 1000, 200, {}),
        ("semantic", None, None, {"buffer_size": 2, "breakpoint_percentile_threshold": 95.0}),
        ("sentence", -1, 0, {"clé": "ü", "emoji": "🧬", "ctl": "a\x01\x7f\"\\"}),
        ("words", 300, 30, {"f": 1e-05, "g": 1234567.0, "h": 1e16, "k": -0.0,
                            "l": 12345678901234567890, "m": 2.5e-300, "n": 0.30000000000000004}),
    ]:
        chunks.append({"method": method, "size": size, "overlap": overlap, "params": params,
                       "out": chunk_descriptor(method, size, overlap, params)})
    role_cases = []
    for fields in [
        None, {}, {"embedding_query_prefix": ""}, {"embedding_query_extra_body": {}},
        {"embedding_query_prefix": "query: "},
        {"embedding_passage_prefix": "passage: ", "embedding_output_dim": 512},
        {"embedding_query_prefix": "é\n🧬\t\"", "embedding_query_extra_body": {"b": [1, 2.0], "a": None}},
    ]:
        role_cases.append({"fields": fields, "out": role_identity(fields)})
    hashes = []
    for model, dim, chunk, embed in [
        ("", 0, "//", ""), ("text-embedding-3-small", 1536, "fixed/1000/200", ""),
        ("modèle", 768, descs[5], roles[3]),
    ]:
        hashes.append({"model": model, "dim": dim, "chunk": chunk, "embed": embed,
                       "out": spec_hash(model, dim, chunk, embed)})
    write_json(os.path.join(out, "naming_golden.json"), {
        "collection_name": names_out, "chunk_descriptor": chunks,
        "role_identity": role_cases, "spec_hash": hashes,
    })


def fixtures(out: str) -> None:
    out = os.path.abspath(out)
    os.makedirs(out, exist_ok=True)
    sqlite_current(out)
    sqlite_wal_pending(out)
    sqlite_empty(out)
    sqlite_no_table(out)
    for tag in ("v1.3.0", "v1.6.26"):
        sqlite_legacy(out, tag)
    json_registry(out)
    json_cases(out)
    naming_golden(out)


# --------------------------------------------------------------------------- #
# Concurrent writer (the WAL test) and the live holder (the byte-identity test)
# --------------------------------------------------------------------------- #

def writer(backend: str, path: str, seconds: float) -> None:
    if backend == "sqlite":
        store: Any = SqliteCollectionStore(path)
    else:
        store = JsonFileCollectionStore(SimpleNamespace(collections_file=path, collections_json=""))
    deadline = time.monotonic() + seconds
    ops = errors = 0
    n = 0
    last_error = ""
    print("ready", flush=True)
    while time.monotonic() < deadline:
        n += 1
        cid = f"w{n:05d}"
        try:
            spec = CollectionSpec(id=cid, label=f"writer {n} ✓", collection=f"ragstack_{cid}",
                                  embedding_model_dim=384, chunk_params={"i": n})
            run(store.create(spec, limit=None))
            run(store.set_state(cid, cs.DORMANT, reason=f"r{n}"))
            run(store.touch_accessed([cid, "w00001"]))
            run(store.put(spec.model_copy(update={"label": f"writer {n} updated"})))
            ops += 4
        except Exception as e:  # noqa: BLE001 - the test asserts errors == 0
            errors += 1
            last_error = repr(e)
    print(json.dumps({"created": n, "ops": ops, "errors": errors, "last_error": last_error}),
          flush=True)


def hold(path: str) -> None:
    """A live Python process with commits pending in the -wal: a holder
    connection with autocheckpoint off keeps every store connection from being
    the last to close, so nothing is checkpointed. ``write`` on stdin commits
    once more (prints ``wrote``); ``quit`` (or EOF) closes and prints
    ``done``."""
    store = SqliteCollectionStore(path)
    run(store.put(minimal_spec()))
    holder = sqlite3.connect(path)
    holder.execute("PRAGMA wal_autocheckpoint=0")
    holder.execute("SELECT count(*) FROM collections").fetchall()
    run(store.put(full_spec()))
    print("ready", flush=True)
    while True:
        line = sys.stdin.readline()
        cmd = line.strip()
        if cmd == "write":
            run(store.set_state("minimal", cs.LOST, reason="held"))
            print("wrote", flush=True)
        elif cmd == "quit" or not line:
            break
    holder.close()
    print("done", flush=True)


def main(argv: list[str]) -> None:
    if len(argv) >= 2 and argv[0] == "fixtures":
        fixtures(argv[1])
    elif argv and argv[0] == "writer":
        import argparse

        p = argparse.ArgumentParser()
        p.add_argument("--backend", choices=("sqlite", "json"), required=True)
        p.add_argument("--path", required=True)
        p.add_argument("--seconds", type=float, default=3.0)
        a = p.parse_args(argv[1:])
        writer(a.backend, a.path, a.seconds)
    elif len(argv) == 3 and argv[0] == "hold" and argv[1] == "--path":
        hold(argv[2])
    else:
        raise SystemExit(__doc__)


if __name__ == "__main__":
    main(sys.argv[1:])
