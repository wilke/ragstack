#!/usr/bin/env python3
"""Offline chunking census for the sent1024s head-to-head (PLAN.md step P2).

Chunks the 17 pinned shard files offline under three sentence specs (S,
sent1024s with min_piece 256, sent1024s with min_piece 128) with the chunker
built by the tools commit's own ``scripts/ingest_shard.py`` (``_build_chunker``,
``_structure_markers``) and run through the tools commit's own
``IngestionPipeline.prepare_documents`` (load -> structure -> chunk ->
boilerplate filter; no embed, no store, no network). Writes private per-chunk
files and sorted distinct chunk-id lists, and a public counts summary.

Run inside the stamped tools image the ingest used (``apptainer exec``, its own
Python and ragstack, ``/opt/ragstack/python/scripts`` on ``PYTHONPATH``), with
the hub offline. A host environment with other nltk / tokenizers versions can
move sentence boundaries: a run from a host checkout of the tools commit did,
for one document (Punkt, nltk 3.9 vs the image's 3.10). Three subcommands:

  queries    reranker-tokenizer lengths of the question set (private input,
             public median/max only)
  chunk      the census proper: one worker per (spec, shard), at most --workers
  summarize  aggregate the per-task files into ``census-summary.json``; re-run
             with ``--window W`` once the reranker window W is known (PLAN P1)

Every path is an argument; nothing here names a host, a port or a deployment
path. Example (placeholders)::

  census.py queries --questions <questions.jsonl> --ids <decision ids> \\
      --ids-sha256 <hex> --all-ids <all ids> --reranker-tokenizer <dir> --out <out>
  census.py chunk --main-dir <shard dir> --sentinel <sentinel shard> \\
      --frozen-inputs <h2h frozen-inputs.json> --out <out> --workers 32
  census.py summarize --out <out> --query-lengths <json> [--window W]

The truncation figures are pair lengths in the reranker's tokenizer computed
as ``query tokens + passage tokens + pair specials`` (the tokenizer's own pair
template; checked against ``tokenizer(query, passage)`` on a sample of every
task). They are lower bounds: the census has no symbol glossary.
"""
from __future__ import annotations

import argparse
import gzip
import hashlib
import json
import math
import os
import re
import statistics
import sys
import time
from collections import Counter
from concurrent.futures import ProcessPoolExecutor, as_completed
from pathlib import Path

EMBED_MODEL = "Salesforce/SFR-Embedding-Mistral"
EMBED_DIM = 4096
#: The model window passed as ``--chunk-max-tokens``; the factory subtracts its
#: 16-token specials reserve, giving the 4,080-token budget the h2h receipts record.
MODEL_WINDOW = 4096
WINDOW_BUDGET = 4080
SEGMENTER = "punkt-abbrev-v1"
REF_WINDOWS = (512, 1024, 2048, 4096)
SHARED_FLAG_THRESHOLD = 0.90  # PREREG §5

SPECS: dict[str, dict] = {
    "S": {
        "method": "sentence", "size": 512, "overlap": 0,
        "params": {"size_unit": "tokens", "size_tolerance": 0.25, "min_piece": 128,
                   "structure_cuts": "sections/1"},
        "spec_hash": "29236085", "ceiling": 640, "role": "decision arm (baseline)",
    },
    "sent1024s": {
        "method": "sentence", "size": 1024, "overlap": 0,
        "params": {"size_unit": "tokens", "size_tolerance": 0.25, "min_piece": 256,
                   "structure_cuts": "sections/1"},
        "spec_hash": "334fc35d", "ceiling": 1280, "role": "decision arm (built)",
    },
    "sent1024s-mp128": {
        "method": "sentence", "size": 1024, "overlap": 0,
        "params": {"size_unit": "tokens", "size_tolerance": 0.25, "min_piece": 128,
                   "structure_cuts": "sections/1"},
        "spec_hash": "7a4f09a3", "ceiling": 1280, "role": "description only (not built)",
    },
}
#: Pairs for the shared-id shares: (A, B) -> share of A's ids that are B ids.
OVERLAP_PAIRS = [("sent1024s", "S"), ("S", "sent1024s"),
                 ("sent1024s-mp128", "S"), ("S", "sent1024s-mp128"),
                 ("sent1024s", "sent1024s-mp128"), ("sent1024s-mp128", "sent1024s")]
SHARD_RE = re.compile(r"oa-eval-part-(\d\d)\.jsonl$")
#: A fixed probe question for the per-task check of the additive pair length.
PROBE_QUERY = "Which cellular immune response was observed in seronegative individuals?"

# --------------------------------------------------------------------------- #
# Pure counting logic (unit-tested; no ragstack import)
# --------------------------------------------------------------------------- #


def sha256_file(path: str | Path) -> str:
    h = hashlib.sha256()
    with open(path, "rb") as f:
        for block in iter(lambda: f.read(1 << 20), b""):
            h.update(block)
    return h.hexdigest()


def id_list_text(ids) -> str:
    """Canonical form: sorted distinct ids, one per line, LF-terminated."""
    return "".join(f"{i}\n" for i in sorted(set(ids)))


def id_set_sha256(ids) -> str:
    return hashlib.sha256(id_list_text(ids).encode("utf-8")).hexdigest()


def quantile(sorted_vals: list[int], q: float) -> float:
    """Linear-interpolation quantile (numpy's default) of a sorted list."""
    if not sorted_vals:
        raise ValueError("quantile of an empty list")
    pos = (len(sorted_vals) - 1) * q
    lo, hi = math.floor(pos), math.ceil(pos)
    if lo == hi:
        return float(sorted_vals[lo])
    return sorted_vals[lo] + (sorted_vals[hi] - sorted_vals[lo]) * (pos - lo)


def share_over(vals: list[int], threshold: int) -> float:
    """Share of values strictly above ``threshold``."""
    return sum(1 for v in vals if v > threshold) / len(vals) if vals else 0.0


def length_distribution(vals: list[int], thresholds=(640, 1024, 1280)) -> dict:
    s = sorted(vals)
    out = {
        "n": len(s), "min": s[0], "median": quantile(s, 0.5), "p90": quantile(s, 0.9),
        "p99": quantile(s, 0.99), "max": s[-1], "mean": sum(s) / len(s), "total": sum(s),
    }
    for t in thresholds:
        out[f"share_over_{t}"] = share_over(s, t)
        out[f"n_over_{t}"] = sum(1 for v in s if v > t)
    return out


def pair_length(query_tokens: int, passage_tokens: int, specials: int) -> int:
    return query_tokens + passage_tokens + specials


def truncation(passage_lens: list[int], query_tokens: int, specials: int, window: int) -> dict:
    """Pairs over ``window``. The library truncates ``longest_first``; with the
    passage the longer member, every cut token is a passage token, so the cut
    is ``pair - window`` capped at the passage length."""
    over = 0
    cut_total = 0
    shares: list[float] = []
    for p in passage_lens:
        pl = pair_length(query_tokens, p, specials)
        if pl > window:
            over += 1
            cut = min(pl - window, p)
            cut_total += cut
            shares.append(cut / p if p else 0.0)
    shares.sort()
    n = len(passage_lens)
    return {
        "window": window, "n_pairs": n, "n_over": over, "share_over": over / n if n else 0.0,
        "tokens_cut_total": cut_total,
        "cut_share_of_passage_median": quantile(shares, 0.5) if shares else 0.0,
        "cut_share_of_passage_max": shares[-1] if shares else 0.0,
    }


def overlap_share(a: set, b: set) -> float:
    """Share of ``a``'s ids that are also in ``b``."""
    return len(a & b) / len(a) if a else 0.0


def reproduction_check(observed_main: int, observed_sentinel: int,
                       expected_main: int, expected_sentinel: int) -> dict:
    ok = observed_main == expected_main and observed_sentinel == expected_sentinel
    return {"pass": ok, "observed_main": observed_main, "expected_main": expected_main,
            "observed_sentinel": observed_sentinel, "expected_sentinel": expected_sentinel}


def map_shards(main_dir: str, sentinel: str, frozen: dict) -> dict[str, str]:
    """Shard key -> path, keyed as the h2h ``frozen-inputs.json`` ``shards``."""
    keys = set(frozen["shards"])
    out: dict[str, str] = {}
    for name in sorted(os.listdir(main_dir)):
        m = SHARD_RE.fullmatch(name)
        if m:
            out[f"main-{m.group(1)}"] = os.path.join(main_dir, name)
    out["sentinel"] = sentinel
    if set(out) != keys:
        raise SystemExit(f"shard keys do not match frozen-inputs: missing "
                         f"{sorted(keys - set(out))}, extra {sorted(set(out) - keys)}")
    return out


def verify_hashes(shards: dict[str, str], frozen: dict) -> dict[str, bool]:
    return {k: sha256_file(p) == frozen["shards"][k] for k, p in shards.items()}


# --------------------------------------------------------------------------- #
# ragstack-side (tools commit) helpers
# --------------------------------------------------------------------------- #


def _offline_guard() -> None:
    for var in ("HF_HUB_OFFLINE", "TRANSFORMERS_OFFLINE"):
        if os.environ.get(var) != "1":
            raise SystemExit(f"{var}=1 is required (offline census; never download)")


def computed_spec_hashes() -> dict[str, str]:
    from ragstack.provenance import chunk_descriptor, spec_hash
    return {name: spec_hash(EMBED_MODEL, EMBED_DIM,
                            chunk_descriptor(s["method"], s["size"], s["overlap"], s["params"]))
            for name, s in SPECS.items()}


def build_census_chunker(spec_name: str):
    """The chunker and markers exactly as the tools commit's ``ingest_shard``
    builds them for a collection whose registry entry records ``spec``."""
    from types import SimpleNamespace

    import ingest_shard  # python/scripts of the tools checkout
    from ragstack.ingestion.chunkers import sentence_tolerance_provenance

    s = SPECS[spec_name]
    args = SimpleNamespace(
        chunk_method=s["method"], chunk_size=s["size"], chunk_overlap=s["overlap"],
        embedding_model=EMBED_MODEL, chunk_token_counter="hf",
        chunk_max_tokens=MODEL_WINDOW, embedding_url=None, embedding_api_key=None,
    )
    entry = SimpleNamespace(id=f"census-{spec_name}", chunk_params=dict(s["params"]),
                            chunk_size=s["size"])
    os.environ.pop("OPENAI_API_KEY", None)
    chunker = ingest_shard._build_chunker(args, entry)
    markers = ingest_shard._structure_markers(entry, s["method"])
    prov = sentence_tolerance_provenance(chunker)
    expected = {"v": 1, "method": "sentence", "chunk_size": s["size"], "size_tolerance": 0.25,
                "min_piece": s["params"]["min_piece"], "ceiling": s["ceiling"],
                "window_budget": WINDOW_BUDGET}
    if prov != expected:
        raise SystemExit(f"{spec_name}: chunker provenance {prov} != expected {expected}")
    chunker.token_counter.count("tokenizer load check")  # lazy load: fail now if absent
    return chunker, markers, prov


def chunk_task(spec_name: str, shard_key: str, shard_path: str, out_dir: str,
               rr_tok_dir: str) -> dict:
    """One (spec, shard): chunk, count, write the private per-chunk file."""
    import asyncio

    from transformers import AutoTokenizer

    from ragstack.ingestion.boilerplate import filter_from_mode
    from ragstack.ingestion.chunkers import segmenter_version
    from ragstack.ingestion.loaders import JsonlLoader
    from ragstack.ingestion.pipeline import IngestionPipeline
    from ragstack.ingestion.structure import structure_metadata_enabled

    t0 = time.time()
    if segmenter_version() != SEGMENTER:
        raise SystemExit(f"segmenter is {segmenter_version()!r}, not {SEGMENTER!r}")
    chunker, markers, prov = build_census_chunker(spec_name)
    # The ingest_shard pipeline minus its I/O legs: ingest defaults
    # (--boilerplate flag, --structure-metadata off); no DOI enricher and no
    # glossary attacher (metadata / a separate BM25 field: neither moves a
    # boundary or an id); no embedder, no store.
    pipe = IngestionPipeline(
        loader=JsonlLoader(), chunker=chunker, embedder=None, vector_store=None,
        text_index=None, boilerplate_filter=filter_from_mode("flag", ""),
        glossary_attacher=None, doi_enricher=None,
        structure_metadata=structure_metadata_enabled("off"), structure_markers=markers,
    )
    docs = pipe.loader.load(shard_path)
    n_docs = len(docs)
    chunks, produced = asyncio.run(pipe.prepare_documents(docs, source=shard_path))
    counter = chunker.token_counter
    rr = AutoTokenizer.from_pretrained(rr_tok_dir, local_files_only=True)
    contents = [c.content for c in chunks]
    rr_lens: list[int] = []
    for i in range(0, len(contents), 512):
        enc = rr(contents[i:i + 512], add_special_tokens=False)["input_ids"]
        rr_lens.extend(len(e) for e in enc)
    q_ids = rr(PROBE_QUERY, add_special_tokens=False)["input_ids"]
    specials = rr.num_special_tokens_to_add(pair=True)
    mism = 0
    for c, p in list(zip(contents, rr_lens))[:200]:
        if len(rr(PROBE_QUERY, c)["input_ids"]) != len(q_ids) + p + specials:
            mism += 1
    docs_with_chunks = set()
    ids = []
    rel = Path(out_dir) / "chunks" / spec_name
    rel.mkdir(parents=True, exist_ok=True)
    fpath = rel / f"{shard_key}.tsv.gz"
    with gzip.open(fpath, "wt", encoding="utf-8") as f:
        f.write("chunk_id\tdoc_id\tstart\tend\tchars\temb_tokens\trr_tokens\tboilerplate\n")
        for c, r in zip(chunks, rr_lens):
            n = counter.count(c.content)
            bp = c.metadata.get("boilerplate") or ""
            f.write(f"{c.id}\t{c.doc_id}\t{c.start_char}\t{c.end_char}\t{len(c.content)}"
                    f"\t{n}\t{r}\t{bp}\n")
            docs_with_chunks.add(c.doc_id)
            ids.append(c.id)
    os.chmod(fpath, 0o600)
    cuts = {k: v for k, v in pipe.structure_counts.items() if k.startswith("cuts:")}
    stats = {
        "spec": spec_name, "shard": shard_key, "n_docs": n_docs,
        "n_docs_without_chunks": n_docs - len(docs_with_chunks),
        "n_chunks": len(chunks), "produced": produced, "distinct_ids": len(set(ids)),
        "cuts": cuts, "chunking": prov, "segmenter": SEGMENTER,
        "rr_pair_specials": specials, "rr_pair_check_mismatches": mism,
        "rr_pair_check_n": min(200, len(contents)), "seconds": round(time.time() - t0, 1),
    }
    sp = rel / f"{shard_key}.stats.json"
    sp.write_text(json.dumps(stats, indent=1, sort_keys=True))
    os.chmod(sp, 0o600)
    return stats


# --------------------------------------------------------------------------- #
# Subcommands
# --------------------------------------------------------------------------- #


def _private_dir(p: str) -> Path:
    d = Path(p)
    d.mkdir(parents=True, exist_ok=True)
    os.chmod(d, 0o700)
    return d


def cmd_queries(a) -> int:
    _offline_guard()
    from transformers import AutoTokenizer
    dec = Path(a.ids).read_text(encoding="utf-8")
    if hashlib.sha256(dec.encode()).hexdigest() != a.ids_sha256:
        raise SystemExit("decision id list sha256 mismatch")
    dec_ids = set(dec.split())
    all_ids = set(Path(a.all_ids).read_text(encoding="utf-8").split()) if a.all_ids else None
    rr = AutoTokenizer.from_pretrained(a.reranker_tokenizer, local_files_only=True)
    lens: dict[str, int] = {}
    with open(a.questions, encoding="utf-8") as f:
        for line in f:
            r = json.loads(line)
            lens[r["question_id"]] = len(rr(r["question"], add_special_tokens=False)["input_ids"])
    if not dec_ids <= set(lens):
        raise SystemExit("decision ids missing from the question file")
    d = sorted(lens[i] for i in dec_ids)
    out = {"decision": {"n": len(d), "median": quantile(d, 0.5), "max": d[-1],
                        "ids_sha256": a.ids_sha256}}
    if all_ids is not None:
        al = sorted(lens[i] for i in all_ids)
        out["all"] = {"n": len(al), "median": quantile(al, 0.5), "max": al[-1]}
    out["tokenizer"] = _tokenizer_record(a.reranker_tokenizer)
    Path(a.out).write_text(json.dumps(out, indent=1, sort_keys=True))
    print(json.dumps(out, indent=1))
    return 0


def _tokenizer_record(path: str) -> dict:
    p = Path(path).resolve()
    files = {}
    for name in ("tokenizer.json", "tokenizer_config.json", "special_tokens_map.json",
                 "sentencepiece.bpe.model"):
        if (p / name).exists():
            files[name] = sha256_file(p / name)
    # an HF cache snapshot dir is named by its revision
    return {"revision": p.name, "file_sha256": files}


def cmd_chunk(a) -> int:
    _offline_guard()
    frozen = json.loads(Path(a.frozen_inputs).read_text())
    shards = map_shards(a.main_dir, a.sentinel, frozen)
    ok = verify_hashes(shards, frozen)
    out = _private_dir(a.out)
    (out / "shard-hashes.json").write_text(json.dumps(ok, indent=1, sort_keys=True))
    if not all(ok.values()):
        print(f"STOP: shard hash mismatch: {sorted(k for k, v in ok.items() if not v)}",
              file=sys.stderr)
        return 3
    print(f"[census] 17 shard hashes verified", file=sys.stderr)
    hashes = computed_spec_hashes()
    bad = {n: h for n, h in hashes.items() if h != SPECS[n]["spec_hash"]}
    if bad:
        print(f"STOP: spec hashes do not reproduce: {bad}", file=sys.stderr)
        return 3
    for n in SPECS:  # build each once here: fail fast on provenance / missing tokenizer
        build_census_chunker(n)
    _private_dir(str(out / "chunks"))
    tasks = [(s, k, p) for s in a.specs for k, p in shards.items()]
    # big shards first for better packing
    tasks.sort(key=lambda t: -os.path.getsize(t[2]))
    t0 = time.time()
    failures = []
    with ProcessPoolExecutor(max_workers=min(a.workers, 32)) as ex:
        futs = {ex.submit(chunk_task, s, k, p, str(out), a.reranker_tokenizer): (s, k)
                for s, k, p in tasks}
        for fu in as_completed(futs):
            s, k = futs[fu]
            try:
                st = fu.result()
                print(f"[census] {s} {k}: {st['n_chunks']} chunks, {st['seconds']}s",
                      file=sys.stderr)
            except BaseException as e:  # noqa: BLE001
                failures.append((s, k, repr(e)))
                print(f"[census] FAILED {s} {k}: {e!r}", file=sys.stderr)
    (out / "chunk-run.json").write_text(json.dumps(
        {"wall_seconds": round(time.time() - t0, 1), "workers": min(a.workers, 32),
         "tasks": len(tasks), "failures": failures}, indent=1))
    return 1 if failures else 0


def _read_spec(out: Path, spec: str, shard_keys: list[str]) -> dict:
    rows_main_emb, rows_main_rr, rows_main_chars = [], [], []
    rr_all, emb_all = [], []
    ids_main, ids_sent = [], []
    stats = []
    cuts: Counter = Counter()
    for k in shard_keys:
        st = json.loads((out / "chunks" / spec / f"{k}.stats.json").read_text())
        stats.append(st)
        cuts.update(st["cuts"])
        with gzip.open(out / "chunks" / spec / f"{k}.tsv.gz", "rt", encoding="utf-8") as f:
            next(f)
            for line in f:
                cid, _doc, _s, _e, chars, emb, rr, _bp = line.rstrip("\n").split("\t")
                emb_i, rr_i = int(emb), int(rr)
                emb_all.append(emb_i)
                rr_all.append(rr_i)
                if k == "sentinel":
                    ids_sent.append(cid)
                else:
                    ids_main.append(cid)
                    rows_main_emb.append(emb_i)
                    rows_main_rr.append(rr_i)
                    rows_main_chars.append(int(chars))
    return {"stats": stats, "cuts": cuts, "ids_main": ids_main, "ids_sent": ids_sent,
            "emb_main": rows_main_emb, "rr_main": rows_main_rr, "chars_main": rows_main_chars,
            "emb_all": emb_all, "rr_all": rr_all}


def cmd_summarize(a) -> int:
    out = Path(a.out)
    shard_keys = sorted(json.loads((out / "shard-hashes.json").read_text()))
    hashes_ok = json.loads((out / "shard-hashes.json").read_text())
    ql = json.loads(Path(a.query_lengths).read_text())
    allowances = {"decision_median": ql["decision"]["median"],
                  "decision_max": ql["decision"]["max"]}
    if "all" in ql:
        allowances["all_2437_median"] = ql["all"]["median"]
        allowances["all_2437_max"] = ql["all"]["max"]
    windows = list(REF_WINDOWS) + ([a.window] if a.window else [])
    data = {s: _read_spec(out, s, shard_keys) for s in a.specs}
    idsets = {}
    per_spec = {}
    for s, d in data.items():
        all_ids = d["ids_main"] + d["ids_sent"]
        idsets[s] = set(all_ids)
        id_txt = id_list_text(all_ids)
        ip = out / f"ids-{s}.txt"
        ip.write_text(id_txt)
        os.chmod(ip, 0o600)
        specials = {st["rr_pair_specials"] for st in d["stats"]}
        if len(specials) != 1:
            raise SystemExit(f"{s}: inconsistent pair specials {specials}")
        sp = specials.pop()
        trunc = {}
        for name, q in allowances.items():
            trunc[name] = {str(w): truncation(d["rr_main"], int(q), sp, w) for w in windows}
            if not a.window:
                trunc[name]["W"] = "pending: W from PLAN P1; re-run summarize --window W"
        per_spec[s] = {
            "spec": {k: SPECS[s][k] for k in ("method", "size", "overlap", "params")},
            "spec_hash": SPECS[s]["spec_hash"], "role": SPECS[s]["role"],
            "chunking": d["stats"][0]["chunking"],
            "docs_main": sum(st["n_docs"] for st in d["stats"] if st["shard"] != "sentinel"),
            "docs_sentinel": sum(st["n_docs"] for st in d["stats"] if st["shard"] == "sentinel"),
            "docs_without_chunks": sum(st["n_docs_without_chunks"] for st in d["stats"]),
            "main_chunks": len(d["ids_main"]), "sentinel_chunks": len(d["ids_sent"]),
            "produced_before_boilerplate": sum(st["produced"] for st in d["stats"]),
            "distinct_chunk_ids": len(idsets[s]),
            "chunk_ids_sha256": hashlib.sha256(id_txt.encode()).hexdigest(),
            "sentinel_chunk_ids_sha256": id_set_sha256(d["ids_sent"]),
            "per_shard_chunks": {st["shard"]: st["n_chunks"] for st in d["stats"]},
            "cuts": dict(sorted(d["cuts"].items())),
            "emb_tokens_main": length_distribution(d["emb_main"]),
            "embedded_tokens_total_main": sum(d["emb_main"]),
            "embedded_tokens_total_incl_sentinel": sum(d["emb_all"]),
            "chars_main": length_distribution(d["chars_main"], thresholds=()),
            "rr_passage_tokens_main": length_distribution(d["rr_main"], thresholds=REF_WINDOWS),
            "rr_pair_specials": sp,
            "rr_pair_check_mismatches": sum(st["rr_pair_check_mismatches"] for st in d["stats"]),
            "rr_pair_check_n": sum(st["rr_pair_check_n"] for st in d["stats"]),
            "reranker_truncation_main": trunc,
        }
    cross = {}
    for x, y in OVERLAP_PAIRS:
        if x in idsets and y in idsets:
            cross[f"share_of_{x}_ids_in_{y}"] = overlap_share(idsets[x], idsets[y])
    for x, y in (("sent1024s", "S"), ("sent1024s-mp128", "S"), ("sent1024s", "sent1024s-mp128")):
        if x in per_spec and y in per_spec:
            cross[f"mean_emb_tokens_ratio_{x}_over_{y}"] = (
                per_spec[x]["emb_tokens_main"]["mean"] / per_spec[y]["emb_tokens_main"]["mean"])
    shared = cross.get("share_of_sent1024s_ids_in_S")
    repro = reproduction_check(per_spec["S"]["main_chunks"], per_spec["S"]["sentinel_chunks"],
                               a.expect_s_main, a.expect_s_sentinel) if "S" in per_spec else None
    prov = _provenance(a.tools_checkout)
    summary = {
        "schema": "sent1024s-h2h/census-summary/v1",
        "step": "PLAN P2 (offline census)",
        "experiment_provenance": prov,
        "runtime_versions": _runtime_versions(),
        "inputs": {"shards_verified": all(hashes_ok.values()), "n_shards": len(hashes_ok),
                   "shard_sha256_source": "../adopted-spec-h2h-2026-11/frozen-inputs.json shards"},
        "chunker": {"built_by": "scripts/ingest_shard.py _build_chunker + _structure_markers "
                                "(tools commit), IngestionPipeline.prepare_documents",
                    "pipeline_options": {"boilerplate": "flag", "structure_metadata": "off",
                                         "doi_enricher": None, "glossary": None},
                    "embedding_model": EMBED_MODEL, "token_counter": "hf",
                    "chunk_max_tokens (model window)": MODEL_WINDOW,
                    "window_budget": WINDOW_BUDGET, "segmenter": SEGMENTER,
                    "spec_hashes_reproduced": computed_spec_hashes() if a.check_hashes else None},
        "s_reproduction": repro,
        "specs": per_spec,
        "cross_spec": cross,
        "shared_flag": {"threshold": SHARED_FLAG_THRESHOLD, "share_of_sent1024s_ids_in_S": shared,
                        "flag": shared is not None and shared >= SHARED_FLAG_THRESHOLD},
        "reranker_truncation_method": {
            "reranker_model": "BAAI/bge-reranker-v2-m3",
            "tokenizer": ql["tokenizer"],
            "method": ("HF tokenizer (sentence_transformers not importable in any local env): "
                       "pair length = query tokens + passage tokens + the tokenizer's pair "
                       "specials, checked against tokenizer(query, passage) on <=200 chunks "
                       "per task; truncation longest_first, cut taken from the passage"),
            "query_allowances_tokens": allowances,
            "query_sets": {k: {kk: vv for kk, vv in v.items() if kk != "ids_sha256"}
                           for k, v in ql.items() if k in ("decision", "all")},
            "decision_ids_sha256": ql["decision"]["ids_sha256"],
            "window_W": a.window,
            "lower_bound": "no symbol glossary in the census (PREREG §3.3)",
            "scope": "main-shard chunks (sentinel excluded)",
        },
    }
    if a.window and "S" in per_spec and "sent1024s" in per_spec:
        t1 = per_spec["sent1024s"]["reranker_truncation_main"]["decision_median"][str(a.window)]
        t0 = per_spec["S"]["reranker_truncation_main"]["decision_median"][str(a.window)]
        summary["truncation_rule_inputs"] = {"t1": t1["share_over"], "t0": t0["share_over"],
                                             "t1_minus_t0": t1["share_over"] - t0["share_over"]}
    sp = out / "census-summary.json"
    sp.write_text(json.dumps(summary, indent=1, sort_keys=True) + "\n")
    os.chmod(sp, 0o600)
    print(json.dumps({"s_reproduction": repro, "shared_flag": summary["shared_flag"]}, indent=1))
    if repro is not None and not repro["pass"]:
        print("STOP: S census does not reproduce the ingest counts", file=sys.stderr)
        return 4
    return 0


def _provenance(checkout: str | None) -> dict:
    """From a tools checkout (``--tools-checkout``) or, inside the tools
    image, from its ``RELEASE`` (no checkout argument)."""
    from ragstack.provenance import experiment_provenance
    return experiment_provenance(repo=checkout) if checkout else experiment_provenance()


def _runtime_versions() -> dict:
    """The libraries that set boundaries and counts: Punkt boundaries moved
    between nltk releases, so the census records what it ran on."""
    import importlib.metadata as md
    import platform
    out = {"python": platform.python_version()}
    for name in ("nltk", "transformers", "tokenizers"):
        try:
            out[name] = md.version(name)
        except md.PackageNotFoundError:
            out[name] = None
    return out


def main(argv=None) -> int:
    p = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    sub = p.add_subparsers(dest="cmd", required=True)
    q = sub.add_parser("queries")
    q.add_argument("--questions", required=True)
    q.add_argument("--ids", required=True, help="sorted decision ids, LF-terminated")
    q.add_argument("--ids-sha256", required=True)
    q.add_argument("--all-ids", default="")
    q.add_argument("--reranker-tokenizer", required=True, help="local tokenizer snapshot dir")
    q.add_argument("--out", required=True)
    c = sub.add_parser("chunk")
    c.add_argument("--main-dir", required=True, help="<shard dir> with oa-eval-part-NN.jsonl")
    c.add_argument("--sentinel", required=True)
    c.add_argument("--frozen-inputs", required=True)
    c.add_argument("--reranker-tokenizer", required=True)
    c.add_argument("--out", required=True)
    c.add_argument("--workers", type=int, default=32)
    c.add_argument("--specs", nargs="+", default=list(SPECS), choices=list(SPECS))
    s = sub.add_parser("summarize")
    s.add_argument("--out", required=True)
    s.add_argument("--query-lengths", required=True)
    s.add_argument("--tools-checkout", default=None,
                   help="tools checkout for provenance; omit inside the tools image")
    s.add_argument("--window", type=int, default=None, help="reranker window W (PLAN P1)")
    s.add_argument("--expect-s-main", type=int, default=767816)
    s.add_argument("--expect-s-sentinel", type=int, default=168)
    s.add_argument("--specs", nargs="+", default=list(SPECS), choices=list(SPECS))
    s.add_argument("--no-check-hashes", dest="check_hashes", action="store_false")
    a = p.parse_args(argv)
    return {"queries": cmd_queries, "chunk": cmd_chunk, "summarize": cmd_summarize}[a.cmd](a)


if __name__ == "__main__":
    sys.exit(main())
