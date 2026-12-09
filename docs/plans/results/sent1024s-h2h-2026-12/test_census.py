"""Unit tests for census.py's counting logic (no ragstack, no data, no network).

Run: python3 -I -B -m pytest -p no:cacheprovider test_census.py
(from this directory, or with it on sys.path).
"""
from __future__ import annotations

import hashlib
import json
import os
import sys

import pytest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import census  # noqa: E402


def test_id_list_canonical_form_and_hash():
    ids = ["b", "a", "c", "a"]
    assert census.id_list_text(ids) == "a\nb\nc\n"
    assert census.id_set_sha256(ids) == hashlib.sha256(b"a\nb\nc\n").hexdigest()
    # order and duplicates do not move the hash
    assert census.id_set_sha256(["c", "b", "a"]) == census.id_set_sha256(ids)


def test_quantile_matches_linear_interpolation():
    s = [1, 2, 3, 4]
    assert census.quantile(s, 0.5) == 2.5
    assert census.quantile(s, 0.0) == 1
    assert census.quantile(s, 1.0) == 4
    assert census.quantile(list(range(11)), 0.9) == 9.0
    with pytest.raises(ValueError):
        census.quantile([], 0.5)


def test_share_over_is_strict():
    vals = [640, 641, 100, 1024, 1025]
    assert census.share_over(vals, 640) == 3 / 5
    assert census.share_over(vals, 1024) == 1 / 5
    assert census.share_over([], 10) == 0.0


def test_length_distribution_counts():
    d = census.length_distribution([100, 700, 1100, 1300, 50])
    assert d["n"] == 5 and d["max"] == 1300 and d["min"] == 50
    assert d["median"] == 700
    assert d["total"] == 3250
    assert d["n_over_640"] == 3 and d["share_over_640"] == 0.6
    assert d["n_over_1024"] == 2
    assert d["n_over_1280"] == 1


def test_truncation_cut_from_passage():
    # query 10 tokens, 4 pair specials, window 100: passage 86 fits exactly
    t = census.truncation([86, 87, 186, 10], query_tokens=10, specials=4, window=100)
    assert t["n_over"] == 2
    assert t["share_over"] == 0.5
    assert t["tokens_cut_total"] == 1 + 100
    assert t["cut_share_of_passage_max"] == pytest.approx(100 / 186)
    assert t["cut_share_of_passage_median"] == pytest.approx((1 / 87 + 100 / 186) / 2)


def test_truncation_none_over():
    t = census.truncation([1, 2, 3], query_tokens=5, specials=4, window=4096)
    assert t["n_over"] == 0 and t["tokens_cut_total"] == 0
    assert t["cut_share_of_passage_max"] == 0.0


def test_overlap_share_direction():
    a, b = {"x", "y", "z", "w"}, {"x", "y", "q"}
    assert census.overlap_share(a, b) == 0.5
    assert census.overlap_share(b, a) == pytest.approx(2 / 3)
    assert census.overlap_share(set(), b) == 0.0


def test_reproduction_check_passes_on_exact_counts():
    r = census.reproduction_check(767816, 168, 767816, 168)
    assert r["pass"] is True


@pytest.mark.parametrize("main,sent", [(767815, 168), (767817, 168), (767816, 167), (0, 0)])
def test_reproduction_check_mutation_wrong_count_fails(main, sent):
    """Mutation test: any wrong expected count must fail the check."""
    assert census.reproduction_check(767816, 168, main, sent)["pass"] is False


def test_map_shards_and_verify_hashes(tmp_path):
    main = tmp_path / "main"
    main.mkdir()
    frozen = {"shards": {}}
    for i in range(2):
        p = main / f"oa-eval-part-{i:02d}.jsonl"
        p.write_text(f"shard {i}\n")
        frozen["shards"][f"main-{i:02d}"] = census.sha256_file(p)
    (main / "oa-eval-part-00.skips.json").write_text("{}")  # ignored
    sent = tmp_path / "sentinel.jsonl"
    sent.write_text("sentinel\n")
    frozen["shards"]["sentinel"] = census.sha256_file(sent)
    shards = census.map_shards(str(main), str(sent), frozen)
    assert sorted(shards) == ["main-00", "main-01", "sentinel"]
    assert all(census.verify_hashes(shards, frozen).values())
    # mutation: one byte changed -> that shard fails
    (main / "oa-eval-part-01.jsonl").write_text("shard 1!\n")
    ok = census.verify_hashes(shards, frozen)
    assert ok["main-01"] is False and ok["main-00"] is True


def test_map_shards_refuses_missing_key(tmp_path):
    main = tmp_path / "main"
    main.mkdir()
    (main / "oa-eval-part-00.jsonl").write_text("x")
    frozen = {"shards": {"main-00": "", "main-01": "", "sentinel": ""}}
    with pytest.raises(SystemExit):
        census.map_shards(str(main), str(tmp_path / "s.jsonl"), frozen)


def test_specs_are_the_prereg_specs():
    s, a, d = census.SPECS["S"], census.SPECS["sent1024s"], census.SPECS["sent1024s-mp128"]
    assert (s["size"], s["params"]["min_piece"], s["ceiling"]) == (512, 128, 640)
    assert (a["size"], a["params"]["min_piece"], a["ceiling"]) == (1024, 256, 1280)
    assert (d["size"], d["params"]["min_piece"], d["ceiling"]) == (1024, 128, 1280)
    for x in (s, a, d):
        assert x["params"]["size_tolerance"] == 0.25
        assert x["params"]["structure_cuts"] == "sections/1"
        assert x["ceiling"] == int(x["size"] * 1.25)
    assert census.WINDOW_BUDGET == 4080 and census.MODEL_WINDOW - 16 == census.WINDOW_BUDGET


def _write_task(out, spec, shard, rows, cuts=None):
    import gzip
    d = out / "chunks" / spec
    d.mkdir(parents=True, exist_ok=True)
    with gzip.open(d / f"{shard}.tsv.gz", "wt") as f:
        f.write("chunk_id\tdoc_id\tstart\tend\tchars\temb_tokens\trr_tokens\tboilerplate\n")
        for cid, emb, rr in rows:
            f.write(f"{cid}\tdoc\t0\t1\t{emb * 4}\t{emb}\t{rr}\t\n")
    st = {"spec": spec, "shard": shard, "n_docs": 1, "n_docs_without_chunks": 0,
          "n_chunks": len(rows), "produced": len(rows), "distinct_ids": len(rows),
          "cuts": cuts or {}, "chunking": {"v": 1}, "rr_pair_specials": 4,
          "rr_pair_check_mismatches": 0, "rr_pair_check_n": len(rows), "seconds": 0}
    (d / f"{shard}.stats.json").write_text(json.dumps(st))


def test_read_spec_splits_main_and_sentinel(tmp_path):
    _write_task(tmp_path, "S", "main-00", [("a", 100, 120), ("b", 700, 800)],
                {"cuts:sibling_merges": 2})
    _write_task(tmp_path, "S", "sentinel", [("c", 50, 60)], {"cuts:sibling_merges": 1})
    d = census._read_spec(tmp_path, "S", ["main-00", "sentinel"])
    assert d["ids_main"] == ["a", "b"] and d["ids_sent"] == ["c"]
    assert d["emb_main"] == [100, 700] and d["rr_main"] == [120, 800]
    assert d["emb_all"] == [100, 700, 50]
    assert d["cuts"]["cuts:sibling_merges"] == 3
