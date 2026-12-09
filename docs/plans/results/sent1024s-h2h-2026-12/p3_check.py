#!/usr/bin/env python3
"""PLAN P3.4: the sentinel checks per arm, from saved files only (no live call).

Adapted from ``python/scripts/eval/h2h/dryrun_check.py`` (the h2h's ``h2h_report.py dryrun``),
which hard-codes the 512 spec; that script is not edited. The arm-agnostic pieces (stderr
warning count, store-count comparison, id hash) are imported from ``h2h.gates`` unchanged;
the per-arm expectations are those of PREREG §2.1 and §6.

    p3_check.py --arm S|sent1024s --dir <capture dir> --expect-ids <file of ids or receipt.json>
        [--census-sha256 <hex>] --out <check.json>

Exit 0 when every check passes, 1 otherwise.
"""
from __future__ import annotations

import argparse
import gzip
import json
import sys
from pathlib import Path
from typing import Any

_REPO = Path(__file__).resolve().parents[4]
sys.path.insert(0, str(_REPO / "python" / "scripts" / "eval"))
from h2h import gates as G  # noqa: E402

IMAGE_COMMIT = "5d65bead84e65e5fb96f46c3a0d95cd73fa6cad7"  # [H2H-FI] images.S.commit
IMAGE_BUILD = "1"
IMAGE_VERSION = "v1.6.24"
SEGMENTER = "punkt-abbrev-v1"
N_DOCS = 40

ARMS: dict[str, dict[str, Any]] = {
    "S": {
        "chunking": {"v": 1, "method": "sentence", "chunk_size": 512, "size_tolerance": 0.25, "min_piece": 128,
                     "ceiling": 640, "structure_cuts": "sections/1", "window_budget": 4080},
        "chunk_params": {"size_unit": "tokens", "size_tolerance": 0.25, "min_piece": 128,
                         "structure_cuts": "sections/1"},
        "spec_hash": "29236085", "size": 512, "n_chunks": 168,
    },
    "sent1024s": {
        "chunking": {"v": 1, "method": "sentence", "chunk_size": 1024, "size_tolerance": 0.25, "min_piece": 256,
                     "ceiling": 1280, "structure_cuts": "sections/1", "window_budget": 4080},
        "chunk_params": {"size_unit": "tokens", "size_tolerance": 0.25, "min_piece": 256,
                         "structure_cuts": "sections/1"},
        "spec_hash": "334fc35d", "size": 1024, "n_chunks": 120,
    },
}


def load_ids(path: str) -> list[str]:
    p = Path(path)
    if p.name.endswith(".json"):
        return list(json.loads(p.read_text())["chunk_ids"])
    opener = gzip.open if p.name.endswith(".gz") else open
    with opener(p, "rt", encoding="utf-8") as f:
        lines = [ln.rstrip("\n") for ln in f if ln.strip()]
    if lines and lines[0].startswith("chunk_id\t"):
        return [ln.split("\t", 1)[0] for ln in lines[1:]]
    return lines


def run(arm: str, d: Path, expect_ids: list[str], census_sha: str | None) -> tuple[list[str], dict[str, Any]]:
    exp = ARMS[arm]
    bad: list[str] = []
    r = json.loads((d / "oa-eval-part-00.receipt.json").read_text())
    summ = json.loads((d / "summary.json").read_text())
    entry = json.loads((d / "entry.json").read_text())
    logs = json.loads((d / "logs.json").read_text())
    counts = dict(kv.split("=") for kv in (d / "counts.txt").read_text().split()[1:])
    # documents
    if r.get("status") != "completed":
        bad.append(f"receipt status {r.get('status')!r}")
    if r.get("n_docs") != N_DOCS:
        bad.append(f"n_docs {r.get('n_docs')} != {N_DOCS}")
    if r.get("n_docs_failed") != 0:
        bad.append(f"n_docs_failed {r.get('n_docs_failed')}")
    if r.get("error"):
        bad.append(f"receipt error {r.get('error')!r}")
    if summ.get("failed_shards") or summ.get("n_shards_failed") or summ.get("n_docs_failed"):
        bad.append("summary reports failures")
    if summ.get("n_shards_without_provenance"):
        bad.append("summary n_shards_without_provenance")
    if summ.get("n_chunks") != r.get("n_chunks") or summ.get("n_docs") != N_DOCS:
        bad.append("summary n_chunks/n_docs disagree with receipt")
    # chunking object: exact equality, every key
    if r.get("chunking") != exp["chunking"]:
        bad.append(f"chunking {r.get('chunking')} != {exp['chunking']}")
    prov = r.get("provenance") or {}
    if prov.get("segmenter_version") != SEGMENTER:
        bad.append(f"segmenter_version {prov.get('segmenter_version')!r}")
    if prov.get("image_commit") != IMAGE_COMMIT:
        bad.append(f"image_commit {prov.get('image_commit')!r}")
    if str(prov.get("image_build")) != IMAGE_BUILD:
        bad.append(f"image_build {prov.get('image_build')!r}")
    if prov.get("image_version") != IMAGE_VERSION:
        bad.append(f"image_version {prov.get('image_version')!r}")
    # stderr: staged file and logs endpoint
    sf = d / "oa-eval-part-00.ingest-stderr.txt"
    info: dict[str, Any] = {}
    if not sf.exists():
        bad.append("staged stderr file missing")
        stext = None
    else:
        stext = sf.read_text(encoding="utf-8", errors="replace")
        sb, si = G.check_stderr({"sentinel": stext}, "S")  # "S" = expect 0 warning lines
        bad += sb
        info["stderr_file"] = si
    ldata = logs.get("data") or logs
    lb, li = G.check_stderr({"sentinel": ldata.get("stderr")}, "S", tail_limited=True)
    bad += lb
    info["logs_endpoint"] = {**li, "exit_code": ldata.get("exit_code")}
    if ldata.get("exit_code") != 0:
        bad.append(f"ingest exit_code {ldata.get('exit_code')}")
    if stext is not None:
        if li["warning_lines"]["sentinel"] != info["stderr_file"]["warning_lines"]["sentinel"]:
            bad.append("warning-line count differs between staged file and logs endpoint")
        info["stderr_file_equals_logs_endpoint_text"] = stext == ldata.get("stderr")
    # stores = receipt = distinct ids
    ids = r.get("chunk_ids") or []
    distinct = len(set(ids))
    if distinct != r.get("n_chunks"):
        bad.append(f"distinct ids {distinct} != n_chunks {r.get('n_chunks')}")
    bad += G.check_store_counts(arm, distinct, int(counts["q"]), int(counts["e"]))
    if entry.get("count") != distinct or entry.get("text_count") != distinct:
        bad.append(f"registry count/text_count {entry.get('count')}/{entry.get('text_count')} != {distinct}")
    # registry spec
    ep = entry.get("provenance") or {}
    if ep.get("spec_hash") != exp["spec_hash"]:
        bad.append(f"spec_hash {ep.get('spec_hash')} != {exp['spec_hash']}")
    if ep.get("chunk_params") != exp["chunk_params"]:
        bad.append(f"chunk_params {ep.get('chunk_params')} != {exp['chunk_params']}")
    if (entry.get("chunk_method"), entry.get("chunk_size"), ep.get("chunk_overlap")) != ("sentence", exp["size"], 0):
        bad.append("registry method/size/overlap")
    if (entry.get("model"), entry.get("dim")) != ("Salesforce/SFR-Embedding-Mistral", 4096):
        bad.append(f"registry model/dim {entry.get('model')}/{entry.get('dim')}")
    # chunk count and id set
    if r.get("n_chunks") != exp["n_chunks"]:
        bad.append(f"n_chunks {r.get('n_chunks')} != expected {exp['n_chunks']}")
    se, sr = set(expect_ids), set(ids)
    if se != sr:
        bad.append(f"chunk id set differs from expected: {len(sr - se)} extra, {len(se - sr)} missing")
    got_sha = G.ids_sha256(ids)
    if census_sha is not None and got_sha != census_sha:
        bad.append(f"chunk id sha256 {got_sha} != census {census_sha}")
    info.update({"n_chunks": r.get("n_chunks"), "distinct_ids": distinct, "qdrant": int(counts["q"]),
                 "es": int(counts["e"]), "registry_count": entry.get("count"), "chunking": r.get("chunking"),
                 "provenance": prov, "registry": {"spec_hash": ep.get("spec_hash"), "chunk_params": ep.get("chunk_params"),
                                                 "model": entry.get("model"), "dim": entry.get("dim"),
                                                 "embedding_api": ep.get("embedding_api")},
                 "ids_sha256": got_sha, "expected_ids_n": len(se), "ids_equal_expected": se == sr,
                 "census_sha256": census_sha})
    return bad, info


def main() -> int:
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--arm", required=True, choices=sorted(ARMS))
    ap.add_argument("--dir", required=True)
    ap.add_argument("--expect-ids", required=True)
    ap.add_argument("--census-sha256")
    ap.add_argument("--out", required=True)
    a = ap.parse_args()
    bad, info = run(a.arm, Path(a.dir), load_ids(a.expect_ids), a.census_sha256)
    res = {"arm": a.arm, "ok": not bad, "failures": bad, "info": info}
    Path(a.out).write_text(json.dumps(res, indent=1, default=str) + "\n")
    print(json.dumps({"arm": a.arm, "ok": not bad, "failures": bad}, indent=1))
    return 0 if not bad else 1


if __name__ == "__main__":
    sys.exit(main())
