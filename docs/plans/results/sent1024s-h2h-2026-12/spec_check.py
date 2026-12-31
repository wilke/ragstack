#!/usr/bin/env python3
"""The offline spec check of PREREG §2.1 (recorded as ``frozen-inputs.json`` ``spec_check``
from a clean tree; PLAN P4). No service, no network, no tokenizer download.

    PYTHONPATH=<clean checkout>/python python3 -B spec_check.py --repo <clean checkout> [--out <file>]

(not ``-I``: isolated mode ignores PYTHONPATH, and the script refuses when ``ragstack`` is not
imported from ``--repo``; the relative path it was imported from is recorded)

Prints, for the three specs the census chunks (S; sent1024s with ``min_piece`` 256, the arm;
sent1024s with ``min_piece`` 128, description only):

* the chunk descriptor and ``spec_hash`` from ``ragstack.provenance.chunk_descriptor`` and
  ``ragstack.provenance.spec_hash`` with the embedding model and dimension of §2.1;
* the chunker provenance: ``SentenceChunker`` constructed as §2.1 states (window budget
  4,080, ``size_unit`` tokens, ``structure_cuts`` sections/1, the tolerance and ``min_piece``)
  and ``chunkers.sentence_tolerance_provenance`` of it. ``size_unit="tokens"`` needs a token
  counter; as in the §2.1 check a stand-in counter is used (``EstimatingTokenCounter``): it
  does not enter the descriptor, the hash or the provenance dict, which are counter-free;
* ``segmenter_version()`` of this process and the checkout's ``experiment_provenance()``.

It exits 1 when a hash differs from the value PREREG §2.1 states (S ``29236085``, the h2h's
registry entry; sent1024s ``334fc35d``) or a provenance dict differs from the expected one.
"""
from __future__ import annotations

import argparse
import json
import sys
from pathlib import Path
from typing import Any

HERE = Path(__file__).resolve().parent
REPO = HERE.parents[3]

MODEL = "Salesforce/SFR-Embedding-Mistral"
DIM = 4096
WINDOW = 4080
SPECS: dict[str, dict[str, Any]] = {
    "S": {"method": "sentence", "size": 512, "overlap": 0,
          "params": {"size_unit": "tokens", "size_tolerance": 0.25, "min_piece": 128, "structure_cuts": "sections/1"}},
    "sent1024s": {"method": "sentence", "size": 1024, "overlap": 0,
                  "params": {"size_unit": "tokens", "size_tolerance": 0.25, "min_piece": 256, "structure_cuts": "sections/1"}},
    "sent1024s-mp128": {"method": "sentence", "size": 1024, "overlap": 0,
                        "params": {"size_unit": "tokens", "size_tolerance": 0.25, "min_piece": 128,
                                   "structure_cuts": "sections/1"}},
}
#: PREREG §2.1; the third spec is not built, so it has no pinned hash
EXPECTED_HASH = {"S": "29236085", "sent1024s": "334fc35d"}
EXPECTED_CEILING = {"S": 640, "sent1024s": 1280, "sent1024s-mp128": 1280}
PROVENANCE_KEYS = ("version", "commit", "dirty", "untracked", "citable", "source", "describe", "schema")


def check(spec_name: str) -> dict[str, Any]:
    from ragstack.ingestion.chunkers import (
        SentenceChunker,
        sentence_tolerance_provenance,
    )
    from ragstack.ingestion.tokenization import EstimatingTokenCounter
    from ragstack.provenance import chunk_descriptor, spec_hash

    sp = SPECS[spec_name]
    desc = chunk_descriptor(sp["method"], sp["size"], sp["overlap"], sp["params"])
    p = sp["params"]
    chunker = SentenceChunker(sp["size"], sp["overlap"], max_tokens=WINDOW, token_counter=EstimatingTokenCounter(),
                              size_unit=p["size_unit"], structure_cuts=p["structure_cuts"],
                              size_tolerance=p["size_tolerance"], min_piece_tokens=p["min_piece"])
    prov = sentence_tolerance_provenance(chunker)
    expected_prov = {"v": 1, "method": "sentence", "chunk_size": sp["size"], "size_tolerance": p["size_tolerance"],
                     "min_piece": p["min_piece"], "ceiling": EXPECTED_CEILING[spec_name], "window_budget": WINDOW}
    h = spec_hash(MODEL, DIM, desc)
    return {"create_body_chunk": sp, "descriptor": desc, "spec_hash": h,
            "spec_hash_expected": EXPECTED_HASH.get(spec_name),
            "spec_hash_ok": EXPECTED_HASH.get(spec_name) in (None, h),
            "chunker_provenance": prov, "chunker_provenance_ok": prov == expected_prov,
            "token_counter": "EstimatingTokenCounter (stand-in; enters neither the hash nor the provenance)"}


def run(repo: str | Path | None = None) -> dict[str, Any]:
    import ragstack
    from ragstack.ingestion.chunkers import segmenter_version
    from ragstack.provenance import experiment_provenance

    root = Path(repo or REPO).resolve()
    ragstack_file = Path(ragstack.__file__).resolve()
    try:  # the code that computed the hashes must be the checkout the provenance names
        ragstack_rel = str(ragstack_file.relative_to(root))
    except ValueError:
        raise SystemExit(f"spec_check: ragstack is imported from outside --repo ({ragstack_file.parent.name}); "
                         "run with PYTHONPATH=<repo>/python and without -I (it ignores PYTHONPATH)") from None
    rec = experiment_provenance(repo=root)
    out = {"schema": "sent1024s-h2h-spec-check/1", "model": MODEL, "dim": DIM, "window_budget": WINDOW,
           "hash_rule": "spec_hash = sha1('<model>|<dim>|<chunk descriptor>')[:8] (ragstack.provenance.spec_hash)",
           "specs": {name: check(name) for name in SPECS},
           "segmenter_version": segmenter_version(),
           "ragstack_imported_from": ragstack_rel,
           "experiment_provenance": {k: rec.get(k) for k in PROVENANCE_KEYS}}
    out["ok"] = all(s["spec_hash_ok"] and s["chunker_provenance_ok"] for s in out["specs"].values())
    return out


def main(argv: list[str] | None = None) -> int:
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--out", help="also write the JSON here")
    ap.add_argument("--repo", help="the checkout whose ragstack is on PYTHONPATH, for the provenance record (default: "
                    "this file's checkout); run with PYTHONPATH=<repo>/python from a clean tree")
    args = ap.parse_args(argv)
    out = run(args.repo)
    text = json.dumps(out, indent=1, sort_keys=True) + "\n"
    sys.stdout.write(text)
    if args.out:
        Path(args.out).write_text(text, encoding="utf-8")
    return 0 if out["ok"] else 1


if __name__ == "__main__":
    sys.exit(main())
