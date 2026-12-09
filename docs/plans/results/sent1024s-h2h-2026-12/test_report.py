"""Tests of the sent1024s head-to-head's report script, config derivation and spec check
(PREREG §3.2, §4.1–§4.5, §6, §9). Synthetic per-question data only: no network, no private
file, no earlier study's per-question result.

    PYTHONPATH=python python -m pytest -p no:cacheprovider docs/plans/results/sent1024s-h2h-2026-12/test_report.py

* every path through §4.1/§4.5 enumerated over the decision inputs, each mapping to exactly
  one row, checked against an oracle written from §4.5's self-check text, and rendered to a
  sentence holding exactly one row's marker phrase;
* the boundary of every threshold (≥ −2.0, > 0, the R band, the 5 % run-out rule, the k*
  tie, touching cost ranges);
* mutations: a flipped gate turns the row to GATE-NOT-EVALUABLE; a CI bound moved across the
  margin changes the row; a dropped input (absent) fails its gate;
* the qualifier table, both would-be decisions, the replication clause's four forms, the
  fixed additions, the cost-saving rule;
* end to end on synthetic score outputs, receipts and pins; the public-file guard; the CLI
  and the PREREG sha256 refusal; the config derivation; the spec check.
"""
from __future__ import annotations

import copy
import hashlib
import importlib.util
import itertools
import json
import sys
from pathlib import Path
from typing import Any

import numpy as np
import pytest

HERE = Path(__file__).resolve().parent
REPO = HERE.parents[3]


def _load(name: str, file: str):
    spec = importlib.util.spec_from_file_location(name, HERE / file)
    mod = importlib.util.module_from_spec(spec)
    sys.modules[name] = mod
    spec.loader.exec_module(mod)
    return mod


R = _load("sent1024s_report", "report.py")
MC = _load("sent1024s_make_configs", "make_configs.py")
SC = _load("sent1024s_spec_check", "spec_check.py")

from h2h import gates as G  # noqa: E402  (on sys.path through report.py)
from h2h.report import ReportError as PublicGuardError  # noqa: E402
from oa_chunk_eval.score import set_rows  # noqa: E402
from oa_chunk_eval.stats import paired_diff  # noqa: E402

ITERS, SEED = 2000, 0
#: the report gates on PREREG §4's 10,000 resamples; the synthetic fixtures use 2,000 for speed, so
#: the pin is lowered here and test_bootstrap_pin_is_prereg_s checks the shipped value
R.BOOTSTRAP = (ITERS, SEED)
COMMIT = "5d65bead" * 5
VERSION = "1.6.26+abcdef0"
CLEAN_PROV = {"version": "v1.6.26", "commit": "8c347f7d" * 5, "dirty": False, "untracked": 0, "citable": True,
              "source": "git", "describe": "v1.6.26-0-g8c347f7", "schema": 1}


def iv(point: float, lo: float, hi: float, n: int = 2035) -> dict[str, Any]:
    return {"point": point, "lo": lo, "hi": hi, "n": n}


# ------------------------------------------------------------------- §4.1 / §4.5: every path

D_CASES = {  # (D, E) consistent pairs: E = S − sent1024s
    "loss": (iv(-1.5, -2.6, -0.4), iv(1.5, 0.4, 2.6)),             # pooled fails, E holds
    "loss_wide": (iv(-0.5, -2.4, 1.4), iv(0.5, -1.4, 2.4)),        # pooled fails, E fails
    "tie": (iv(0.1, -1.2, 1.4), iv(-0.1, -1.4, 1.2)),              # pooled ok, not H2, E fails
    "inside_lower": (iv(-1.1, -1.9, -0.2), iv(1.1, 0.2, 1.9)),     # pooled ok, E holds
    "superior": (iv(1.6, 0.4, 2.8), iv(-1.6, -2.8, -0.4)),         # H2, E fails
}
EQ_CASES = {
    "hb_holds_eb_fails": {"evaluable": True, "HB": True, "E_B": False, "D_B": iv(0.5, -0.8, 1.8), "E_B_iv": iv(-0.5, -1.8, 0.8)},
    "hb_fails_eb_fails": {"evaluable": True, "HB": False, "E_B": False, "D_B": iv(-1.5, -2.9, -0.1), "E_B_iv": iv(1.5, -0.0, 2.9)},
    "hb_fails_eb_holds": {"evaluable": True, "HB": False, "E_B": True, "D_B": iv(-2.9, -4.2, -1.5), "E_B_iv": iv(2.9, 1.5, 4.2)},
    "hb_holds_eb_holds": {"evaluable": True, "HB": True, "E_B": True, "D_B": iv(-1.0, -1.9, -0.2), "E_B_iv": iv(1.0, 0.2, 1.9)},
    "not_evaluable": {"evaluable": False, "HB": None, "E_B": None, "D_B": iv(-1.0, -2.5, 0.5), "E_B_iv": iv(1.0, -0.5, 2.5)},
}
FAILED_STRATUM = [{"dim": "journal_family", "value": "virology", "n": 175, "point": -3.1, "lo": -7.0, "hi": -0.3}]


def oracle(gate: bool, d_case: str, strata: bool, cheaper: bool, eq_case: str) -> int:
    """§4.5's self-check, transcribed: G fails → 9. H1 fails → 7 (8 when only a stratum
    fails). H1 holds: E holds → 5; else not cheaper → 6; else HB not evaluable → 4; E_B holds
    → 3; HB fails and E_B fails → 2; HB holds and E_B fails → 1."""
    D, E = D_CASES[d_case]
    eq = EQ_CASES[eq_case]
    if gate:
        return 9
    pooled = D["lo"] >= -2.0
    if not pooled:
        return 7
    if strata:
        return 8
    if E["lo"] > 0:
        return 5
    if not cheaper:
        return 6
    if not eq["evaluable"]:
        return 4
    if eq["E_B"]:
        return 3
    if not eq["HB"]:
        return 2
    return 1


ROW_MARKERS = {
    1: "it is non-inferior at 2.0 points at equal depth and at equal context",
    2: "at equal context a loss of 2.0 points or more is not ruled out. This is not a finding",
    3: "at equal context S is measurably better (S − sent1024s =",
    4: "per query, and the equal-context comparison could not be made.",
    5: "S stays: sent1024s is inside the 2.0-point margin, but S is measurably better at equal depth",
    6: "but sent1024s does not store fewer chunks (",
    7: "S stays: a loss of 2.0 points or more under sent1024s is not ruled out",
    8: "S stays: sent1024s is within 2.0 points of S on the pooled set but failed the stratum guard",
    9: "GATE-NOT-EVALUABLE: ",
}


def nb_for(D: dict[str, Any], E: dict[str, Any], eq: dict[str, Any], *, pi: float = 0.08, form: str | None = None,
           dt_lo: float = -1.0, dt_eval: bool = True, g1b: dict[str, Any] | None = None, R5: float = 1.98,
           k_star: int = 10, R_: float = 1.0) -> dict[str, Any]:
    bm = {"c": 4000.0, "k_star": k_star, "R": R_, "R5": R5, "form": "depth"}
    eq2 = dict(eq)
    eq2["form"] = form or ("depth" if eq["evaluable"] else "not_evaluable")
    eq2["budget"] = {"ran_out_share": {"S": 1.0, "sent1024s": 0.0}}
    return {"n": 2035, "hit_X": 83.0, "hit_S": 82.9, "D": D, "E": E, "pi": pi, "bm": bm, "eq": eq2,
            "D10": iv(-2.7, -4.0, -1.4),
            "DT2000": {"evaluable": dt_eval, "D_T": iv(dt_lo + 1.0, dt_lo, dt_lo + 2.0),
                       "ran_out_share": {"S": 0.0, "sent1024s": 0.07}},
            "k_strata": 11, "N1": 450_000, "N0": 767_984, "W": 4096,
            "returned_over_W": {"S": 0.0, "sent1024s": 0.011}, "overlap_share_of_X": 0.42,
            "G1b": g1b or {"state": "holds"}}


def run_path(gate: bool, d_case: str, strata: bool, cheaper: bool, eq_case: str) -> tuple[dict[str, Any], str]:
    D, E = D_CASES[d_case]
    eq = EQ_CASES[eq_case]
    res = R.decide(gates=["[chunking] sent1024s/main-03: chunking.window_budget = 4096, expected 4080"] if gate else [],
                   D=D, E=E, strata_failed=FAILED_STRATUM if strata else [], cheaper=cheaper, eq=eq)
    nb = nb_for(D, E, eq)
    z1, z2 = R.gate_form(res, eq), R.order_c(res, R5=1.98, D=D, eq=eq)
    rep = R.replication({"S": {"made": False}, "sent1024s": {"made": False}}, D, res.get("E"), None, None)
    return res, R.sentence(res, nb, z1, z2, rep, [])


ALL_PATHS = list(itertools.product((False, True), D_CASES, (False, True), (False, True), EQ_CASES))


def test_every_path_maps_to_exactly_one_row():
    """All 2 × 5 × 2 × 2 × 5 = 200 input combinations: each gives exactly one row, the row
    the self-check names, and a sentence carrying that row's marker phrase and no other's."""
    rows_seen: dict[int, int] = {}
    variants = set()
    for gate, d_case, strata, cheaper, eq_case in ALL_PATHS:
        res, text = run_path(gate, d_case, strata, cheaper, eq_case)
        want = oracle(gate, d_case, strata, cheaper, eq_case)
        assert res["row"] == want, (gate, d_case, strata, cheaper, eq_case)
        present = [r for r, m in ROW_MARKERS.items() if m in text]
        assert present == [want], (present, want, text)
        rows_seen[want] = rows_seen.get(want, 0) + 1
        # the distinct wordings of §4.5: optional parts of rows 1-4, 6, 7, and row 3's last clause
        h2 = bool(res.get("H2"))
        variants.add((want, h2 if want in (1, 2, 3, 4, 6) else None,
                      EQ_CASES[eq_case]["HB"] if want == 3 else None, strata if want == 7 else None))
    assert set(rows_seen) == set(range(1, 10))
    assert len(ALL_PATHS) == 200
    # rows 1-4 with/without "superior" (8), row 3's last clause (+2), row 6's two alternatives
    # (2), row 7 with/without the stratum clause (2), rows 5, 8, 9 (3) = 17 distinct wordings
    assert len(variants) == 17, sorted(variants, key=str)


def test_decision_labels_and_h_flags():
    res, _ = run_path(False, "superior", False, True, "hb_fails_eb_holds")
    assert res["decision"] == R.CLEARED and res["row"] == 3 and res["H2"] and res["H1"] and not res["E"]
    res, _ = run_path(False, "tie", False, False, "hb_holds_eb_fails")
    assert res["decision"] == R.STAYS and res["row"] == 6 and not res["H2"]
    res, _ = run_path(True, "tie", False, True, "hb_holds_eb_fails")
    assert res["decision"] == R.GNE and res["H1"] is None


def test_row_optional_parts():
    _, t = run_path(False, "superior", False, True, "hb_holds_eb_fails")
    assert ", and superior at equal depth (lower bound > 0), S is not shown better" in t
    _, t = run_path(False, "tie", False, True, "hb_holds_eb_fails")
    assert "superior" not in t.split("; at 2,000")[1].split("Reranker")[0]
    for eq_case in ("hb_fails_eb_fails", "hb_fails_eb_holds", "not_evaluable"):
        _, t = run_path(False, "superior", False, True, eq_case)
        assert "per result slot, even superior, S is not shown better per slot" in t
    _, t = run_path(False, "tie", False, True, "hb_fails_eb_holds")
    assert "(S − sent1024s = +2.90 [+1.50, +4.20], lower bound > 0), and a loss of 2.0 points or more is not ruled out." in t
    _, t = run_path(False, "tie", False, True, "hb_holds_eb_holds")
    assert "(S − sent1024s = +1.00 [+0.20, +1.90], lower bound > 0). This is not a finding" in t
    _, t = run_path(False, "superior", False, False, "hb_holds_eb_fails")
    assert "S stays: sent1024s is superior at equal depth (lower bound > 0), but sent1024s does not store fewer chunks (450,000 against 767,984)" in t
    _, t = run_path(False, "tie", False, False, "hb_holds_eb_fails")
    assert "S stays: the retrieval steps do not separate the arms, but" in t
    _, t = run_path(False, "loss", True, True, "hb_holds_eb_fails")
    assert ("(this is not evidence that sent1024s is worse); and it failed the stratum guard (journal_family = virology, "
            "point -3.10, upper bound -0.30 at 1 − 0.05/11).") in t
    _, t = run_path(False, "loss", False, True, "hb_holds_eb_fails")
    assert "(this is not evidence that sent1024s is worse)." in t
    _, t = run_path(False, "tie", True, True, "hb_holds_eb_fails")
    assert "failed the stratum guard (journal_family = virology, point -3.10, upper bound -0.30 at 1 − 0.05/11)." in t
    _, t = run_path(False, "inside_lower", False, True, "hb_holds_eb_fails")
    assert "(S − sent1024s = +1.10 [+0.20, +1.90], lower bound > 0)." in t
    _, t = run_path(True, "tie", False, True, "hb_holds_eb_fails")
    assert ("GATE-NOT-EVALUABLE: chunking ×1. The contrasts were computed (sent1024s − S = +0.10 [-1.20, +1.40]; at "
            "equal context (S at k = 10, context ratio 1.00), sent1024s − S = +0.50 [-0.80, +1.80]) and decide "
            "nothing; S stays as it is.") in t


def test_counts_clause_and_closing_shape():
    _, t = run_path(False, "tie", False, True, "hb_fails_eb_holds")
    assert t.startswith("In setting (a), hit@5 was 83.00 % under sent1024s against 82.90 % under S (n = 2,035); "
                        "sent1024s − S = +0.10 [-1.20, +1.40], discordance 0.080; sent1024s returned 1.98× S's context "
                        "at k = 5; at equal context (S at k = 10, context ratio 1.00), sent1024s − S = -2.90 [-4.20, -1.50]; "
                        "against S at k = 10 (the nominal pair), -2.70 [-4.00, -1.40]; at 2,000 estimated tokens, "
                        "+0.00 [-1.00, +1.00]; sent1024s is cleared")
    assert ("Reranker window 4,096 tokens; 1.1 % of sent1024s and 0.0 % of S returned passages exceed it. Stored chunks: "
            "450,000 against 767,984 (-41.4 %). All questions are short quotes inside one section; long or "
            "cross-section answers were not tested. Had the equal-context test been a gate, the decision would be "
            "S stays; under cost order C it would be S stays. No second build was made.") in t
    assert t.endswith("No second build was made.")


def test_boundaries_of_every_threshold():
    eq = EQ_CASES["hb_holds_eb_fails"]
    base = {"gates": [], "strata_failed": [], "cheaper": True, "eq": eq}
    assert R.decide(D=iv(-1, -2.0, 0.0), E=iv(1, 0.0, 2.0), **base)["row"] == 1          # lo = −2.0 passes; loE = 0 fails
    assert R.decide(D=iv(-1, -2.0 - 1e-9, 0), E=iv(1, 0, 2), **base)["row"] == 7
    assert R.decide(D=iv(-1, -1.9, -0.1), E=iv(1, 1e-9, 1.9), **base)["row"] == 5
    assert R.decide(D=iv(1, 0.0, 2), E=iv(-1, -2, 0), **base)["H2"] is False             # lo = 0 is not superior
    assert R.decide(D=iv(1, 1e-9, 2), E=iv(-1, -2, 0), **base)["H2"] is True
    eqb = {"evaluable": True, "HB": True, "E_B": False}
    assert R.decide(gates=[], D=iv(0, -1, 1), E=iv(0, -1, 1), strata_failed=[], cheaper=False, eq=eqb)["row"] == 6
    # HB at exactly −2.0 holds, E_B at exactly 0 fails (built by equal_context on vectors below)
    stratum = [{"dim": "j", "value": "x", "n": 40, "point": -2.0, "lo": -6, "hi": -0.1},
               {"dim": "j", "value": "y", "n": 40, "point": -2.0 - 1e-9, "lo": -6, "hi": 0.0},
               {"dim": "j", "value": "z", "n": 40, "point": -2.0 - 1e-9, "lo": -6, "hi": -1e-9}]
    from h2h.rules import stratum_failures
    assert [s["value"] for s in stratum_failures(stratum)] == ["z"]


def test_mutation_ci_bound_across_margin_changes_row():
    eq = EQ_CASES["hb_fails_eb_holds"]
    kw = {"gates": [], "strata_failed": [], "cheaper": True, "eq": eq}
    assert R.decide(D=iv(-0.8, -1.99, 0.4), E=iv(0.8, -0.4, 1.99), **kw)["row"] == 3
    assert R.decide(D=iv(-0.8, -2.01, 0.4), E=iv(0.8, -0.4, 2.01), **kw)["row"] == 7
    # E's lower bound across 0
    assert R.decide(D=iv(-1.0, -1.9, 0.01), E=iv(1.0, -0.01, 1.9), **kw)["row"] == 3
    assert R.decide(D=iv(-1.0, -1.9, -0.01), E=iv(1.0, 0.01, 1.9), **kw)["row"] == 5
    # HB's bound across −2.0 moves row 3 ↔ the qualifier (E_B fails) row 1 / row 2
    t = {"evaluable": True, "E_B": False}
    assert R.decide(D=iv(0, -1, 1), E=iv(0, -1, 1), gates=[], strata_failed=[], cheaper=True, eq={**t, "HB": True})["row"] == 1
    assert R.decide(D=iv(0, -1, 1), E=iv(0, -1, 1), gates=[], strata_failed=[], cheaper=True, eq={**t, "HB": False})["row"] == 2


def test_decide_refuses_incomplete_inputs():
    with pytest.raises(R.RuleError):
        R.decide(gates=[], D={"point": 0, "lo": None, "hi": 1}, E=iv(0, -1, 1), strata_failed=[], cheaper=True, eq=None)
    with pytest.raises(R.RuleError):  # a missing chunk count must be a gate, never a silent "not cheaper"
        R.decide(gates=[], D=iv(0, -1, 1), E=iv(0, -1, 1), strata_failed=[], cheaper=None, eq=None)


# ------------------------------------------------------------------- would-be decisions


def test_gate_form_and_order_c():
    D, E = D_CASES["tie"]
    for eq_case, want in (("hb_holds_eb_fails", R.CLEARED), ("hb_fails_eb_fails", R.STAYS), ("hb_fails_eb_holds", R.STAYS),
                          ("hb_holds_eb_holds", R.STAYS), ("not_evaluable", R.STAYS)):
        eq = EQ_CASES[eq_case]
        res = R.decide(gates=[], D=D, E=E, strata_failed=[], cheaper=True, eq=eq)
        assert R.gate_form(res, eq) == want, eq_case
    # gate form = operative when HB holds and E_B fails: not cheaper → S stays
    res = R.decide(gates=[], D=D, E=E, strata_failed=[], cheaper=False, eq=EQ_CASES["hb_holds_eb_fails"])
    assert R.gate_form(res, EQ_CASES["hb_holds_eb_fails"]) == R.STAYS
    res9 = R.decide(gates=["[x] y"], D=D, E=E, strata_failed=[], cheaper=True, eq=None)
    assert R.gate_form(res9, None) == R.GNE and R.order_c(res9, R5=0.5, D=D, eq=None) == R.GNE
    # order C
    eq = EQ_CASES["hb_holds_eb_fails"]
    res = R.decide(gates=[], D=D, E=E, strata_failed=[], cheaper=True, eq=eq)
    assert R.order_c(res, R5=0.99, D=D, eq=eq) == R.CLEARED
    assert R.order_c(res, R5=1.0, D=D, eq=eq) == R.STAYS                     # R5 = 1: S is cheaper or equal
    Ds, Es = D_CASES["superior"]
    sup = R.decide(gates=[], D=Ds, E=Es, strata_failed=[], cheaper=True, eq=eq)
    good = {"evaluable": True, "HB": True, "E_B": False, "D_B": iv(1.0, 0.1, 2.0)}
    assert R.order_c(sup, R5=1.98, D=Ds, eq=good) == R.CLEARED                # superior both ways
    assert R.order_c(sup, R5=1.98, D=Ds, eq={**good, "D_B": iv(1.0, 0.0, 2.0)}) == R.STAYS
    assert R.order_c(sup, R5=1.98, D=Ds, eq=EQ_CASES["not_evaluable"]) == R.STAYS
    loss = R.decide(gates=[], D=D_CASES["loss"][0], E=D_CASES["loss"][1], strata_failed=[], cheaper=True, eq=eq)
    assert R.order_c(loss, R5=0.5, D=D_CASES["loss"][0], eq=eq) == R.STAYS
    lower = R.decide(gates=[], D=D_CASES["inside_lower"][0], E=D_CASES["inside_lower"][1], strata_failed=[], cheaper=True, eq=eq)
    assert R.order_c(lower, R5=0.5, D=D_CASES["inside_lower"][0], eq=eq) == R.STAYS   # E holds


# ------------------------------------------------------------------- §3.2: k*, R, R5, hit @ l tokens


def test_budget_match_k_star_and_band():
    m = {k: 400.0 * k for k in range(5, 11)}
    bm = R.budget_match(4000.0, m)
    assert bm["k_star"] == 10 and bm["R"] == 1.0 and bm["R5"] == 2.0 and bm["form"] == "depth"
    # a tie takes the larger k: c halfway between m_6 and m_7
    bm = R.budget_match(2600.0, m)
    assert bm["k_star"] == 7 and abs(bm["R"] - 2600 / 2800) < 1e-12
    # the band is inclusive at both ends
    assert R.budget_match(0.80 * 2000.0, {**m, 5: 2000.0})["form"] == "depth"
    assert R.budget_match(1.25 * 4000.0, m)["form"] == "depth"
    assert R.budget_match(1.25 * 4000.0 + 1e-6, m)["form"] == "fallback"
    assert R.budget_match(0.80 * 2000.0 - 1e-6, {**m, 5: 2000.0})["form"] == "fallback"   # from below: k* = 5
    # R > 1.25 with k* < 10 (a gap between m_9 and m_10)
    bm = R.budget_match(1000.0, {5: 300.0, 6: 400.0, 7: 500.0, 8: 600.0, 9: 700.0, 10: 1350.0})
    assert bm["k_star"] == 9 and bm["form"] == "fallback"
    with pytest.raises(R.RuleError):
        R.budget_match(4000.0, {k: 400.0 * k for k in range(5, 10)})


def arm_row(ctx_per_k: list[int], hit_from: int | None) -> dict[str, Any]:
    return {str(k): {"primary": int(hit_from is not None and k >= hit_from), "strict": 0, "coverage": 0.0,
                     "ctx_tokens": ctx_per_k[k - 1]} for k in range(1, 11)}


def test_hit_at_budget():
    row = arm_row([300 * k for k in range(1, 11)], hit_from=4)
    assert R.hit_at_budget(row, 1199) == (0, False, False, 900.0)      # deepest k with ctx ≤ l is 3
    assert R.hit_at_budget(row, 1200) == (1, False, False, 1200.0)     # ≤ l: k = 4 included
    assert R.hit_at_budget(row, 250) == (0, False, True, 0.0)          # top chunk over l: a miss
    assert R.hit_at_budget(row, 3000) == (1, False, False, 3000.0)     # exactly the list: not run out
    assert R.hit_at_budget(row, 3001)[1] is True                        # ran out before l


def make_budget_rows(n: int, s_chunk: int, x_chunk: int, ran_out_x: int = 0) -> list[dict[str, Any]]:
    rows = []
    for i in range(n):
        xs = [x_chunk * k for k in range(1, 11)]
        if i < ran_out_x:
            xs = [x_chunk * min(k, 2) for k in range(1, 11)]  # only two chunks returned
        rows.append({"arms": {"S": arm_row([s_chunk * k for k in range(1, 11)], 3 + i % 5),
                              "sent1024s": arm_row(xs, 1 + i % 6)}})
    return rows


def test_equal_context_forms_and_runout_rule():
    rows = make_budget_rows(200, 400, 800)
    bm = R.budget_match_rows(rows)
    eq = R.equal_context(rows, bm, ITERS, SEED)
    assert eq["form"] == "depth" and eq["k"] == 10 and eq["HB"] is not None
    # fallback: sent1024s at k = 5 returns 1.5× S at k = 10 → l = c = 6,000, S's lists all run out
    rows = make_budget_rows(200, 400, 1200)
    bm = R.budget_match_rows(rows)
    assert bm["form"] == "fallback" and bm["k_star"] == 10
    eq = R.equal_context(rows, bm, ITERS, SEED)
    assert eq["form"] == "not_evaluable" and eq["HB"] is None and eq["E_B"] is None
    # fallback evaluable: S's ctx@10 ≥ c (chunks of 700, c = 6,000 … S@10 = 7,000)
    rows = make_budget_rows(200, 700, 1200)
    bm = R.budget_match_rows(rows)
    if bm["form"] == "fallback":
        eq = R.equal_context(rows, bm, ITERS, SEED)
        assert eq["form"] == "fallback" and eq["HB"] is not None
    # the 5 % rule at the boundary: 10 of 200 = 5 % ran out → evaluable; 11 → not
    rows = make_budget_rows(200, 400, 800, ran_out_x=10)
    assert R.budget_contrast(rows, 2000, ITERS, SEED)["evaluable"] is True
    rows = make_budget_rows(200, 400, 800, ran_out_x=11)
    assert R.budget_contrast(rows, 2000, ITERS, SEED)["evaluable"] is False


def test_equal_context_e_b_is_the_reverse_on_the_same_contrast():
    rows = make_budget_rows(300, 400, 800)
    bm = R.budget_match_rows(rows)
    eq = R.equal_context(rows, bm, ITERS, SEED)
    vx = np.array([r["arms"]["sent1024s"]["5"]["primary"] for r in rows], float)
    vs = np.array([r["arms"]["S"]["10"]["primary"] for r in rows], float)
    want = paired_diff(vs, vx, ITERS, SEED)
    assert eq["E_B_iv"]["lo"] == want["lo"] and eq["E_B"] == (want["lo"] > 0)
    assert abs(eq["D_B"]["point"] + eq["E_B_iv"]["point"]) < 1e-12


# ------------------------------------------------------------------- replication, cost, additions


def test_replication_four_forms():
    D = iv(0.3, -1.0, 1.6)
    ok = {"made": True, "valid": True, "reasons": []}
    r = R.replication({"S": ok, "sent1024s": ok}, D, False, iv(0.1, -1.2, 1.4), iv(-0.1, -1.4, 1.2))
    assert r["state"] == "replicated" and r["agrees"]
    assert r["clause"] == "A second build of both arms gave D₂ +0.10 [-1.20, +1.40]; it agrees with the first."
    r = R.replication({"S": ok, "sent1024s": ok}, D, False, iv(-1.1, -2.3, 0.1), iv(1.1, -0.1, 2.3))
    assert not r["agrees"] and r["clause"].endswith("it does not agree with the first.")
    r = R.replication({"S": ok, "sent1024s": ok}, D, False, iv(-1.1, -1.9, -0.1), iv(1.1, 0.1, 1.9))
    assert not r["agrees"]                                                    # E₂ holds, E did not
    bad = {"made": True, "valid": False, "reasons": ["determinism"]}
    r = R.replication({"S": ok, "sent1024s": bad}, D, False, None, None)
    assert r["clause"] == "The second build is void for sent1024s: determinism; there is no replication figure."
    r = R.replication({"S": bad, "sent1024s": {**bad, "reasons": ["retrieval incomplete"]}}, D, False, None, None)
    assert r["clause"] == ("The second build is void for S and sent1024s: S: determinism; sent1024s: retrieval "
                           "incomplete; there is no replication figure.")
    r = R.replication({"S": {"made": False}, "sent1024s": {"made": False}}, D, False, None, None)
    assert r == {"state": "dropped", "clause": "No second build was made.", "agrees": None}


def test_saving_verdict():
    assert R.saving_verdict([10, 11], [5, 6], "replicated").startswith("sent1024s lower")
    assert R.saving_verdict([10, 11], [12, 13], "replicated").startswith("sent1024s higher")
    assert R.saving_verdict([10, 11], [9, 10], "replicated") == "not separated from the build-to-build spread"  # touching
    assert R.saving_verdict([10, 11], [5, 6], "void") == "single observation; no saving claimed"
    assert R.saving_verdict([10, None], [5, None], "dropped") == "no spread measured"
    assert R.saving_verdict([10, None], [5, 6], "replicated") == "absent"


def test_fixed_additions():
    D, E = D_CASES["tie"]
    eq = EQ_CASES["hb_fails_eb_holds"]
    res = R.decide(gates=[], D=D, E=E, strata_failed=[], cheaper=True, eq=eq)
    adds = R.additions(res, nb_for(D, E, eq, dt_lo=-2.01))
    assert "At today's context size (2,000 tokens) a loss of 2.0 points or more is not ruled out." in adds
    assert not any("today's" in a for a in R.additions(res, nb_for(D, E, eq, dt_lo=-2.0)))
    assert not any("today's" in a for a in R.additions(res, nb_for(D, E, eq, dt_lo=-3.0, dt_eval=False)))
    lowpi = R.additions(res, nb_for(D, E, eq, pi=0.0139))
    assert any("fewer than 1.4 % of questions" in a and "(42.0 %)" in a for a in lowpi)
    assert not any("1.4 %" in a for a in R.additions(res, nb_for(D, E, eq, pi=0.014)))
    Dl, El = D_CASES["loss_wide"]
    fail = R.decide(gates=[], D=Dl, E=El, strata_failed=[], cheaper=True, eq=eq)
    assert any("read as unresolved" in a for a in R.additions(fail, nb_for(Dl, El, eq, pi=0.151)))
    assert not any("unresolved" in a for a in R.additions(fail, nb_for(Dl, El, eq, pi=0.15)))
    assert not any("unresolved" in a for a in R.additions(res, nb_for(D, E, eq, pi=0.2)))     # H1 passed
    flag = {"state": "flag", "D": iv(2.4, 1.1, 3.7)}
    assert "The rebuilt S differs from the h2h's S by +2.40 [+1.10, +3.70]." in R.additions(res, nb_for(D, E, eq, g1b=flag))
    # a row-5 or row-6 S stays never carries the today's-context clause
    res5 = R.decide(gates=[], D=D_CASES["inside_lower"][0], E=D_CASES["inside_lower"][1], strata_failed=[], cheaper=True, eq=eq)
    assert not any("today's" in a for a in R.additions(res5, nb_for(*D_CASES["inside_lower"], eq, dt_lo=-3)))


def test_closing_and_truncation_addition_4():
    D, E = D_CASES["tie"]
    eq = EQ_CASES["hb_fails_eb_holds"]
    rep = {"clause": "No second build was made."}
    nb = nb_for(D, E, eq)
    res = R.decide(gates=[], D=D, E=E, strata_failed=[], cheaper=True, eq=eq)
    nb["returned_over_W"] = None
    c = R.closing(nb, R.STAYS, R.STAYS, rep)
    assert c.startswith("Reranker window 4,096 tokens; the share of returned passages that exceed it is absent.")
    assert not any("reranker window cuts" in a for a in R.additions(res, nb))
    nb["returned_over_W"] = {"S": 0.004, "sent1024s": 0.025}          # 2.1 points: addition 4
    adds = R.additions(res, nb)
    assert ("The reranker window cuts 2.5 % of sent1024s's and 0.4 % of S's returned passages, a difference of more "
            "than 1 percentage point; the reranked result compares the chunkings together with that truncation.") in adds
    nb["returned_over_W"] = {"S": 0.0, "sent1024s": 0.01}             # exactly 1 point: no addition
    assert not any("reranker window cuts" in a for a in R.additions(res, nb))
    nb["returned_over_W"] = {"S": 0.0, "sent1024s": 0.5}
    res9 = R.decide(gates=["[x] y"], D=D, E=E, strata_failed=[], cheaper=True, eq=eq)
    assert not any("reranker window cuts" in a for a in R.additions(res9, nb))   # row 9: additions 5 and 6 only
    nb["N1"] = None
    assert "Stored chunks: absent." in R.closing(nb, R.GNE, R.GNE, rep)


def test_additions_order_and_g1b_absent_and_determinism():
    D, E = iv(0.1, -0.2, 0.4), iv(-0.1, -0.4, 0.2)
    eq = EQ_CASES["hb_fails_eb_holds"]
    res = R.decide(gates=[], D=D, E=E, strata_failed=[], cheaper=True, eq=eq)
    nb = nb_for(D, E, eq, dt_lo=-2.5, pi=0.01, g1b={"state": "absent", "why": ["count", "reembed"]})
    nb["returned_over_W"] = {"S": 0.0, "sent1024s": 0.03}
    det = ["The second build of S did not reproduce the first's chunk ids (3 against 4, 3 shared)."]
    adds = R.additions(res, nb, det)
    assert [a[:12] for a in adds] == ["At today's c", "The arms dif", "The reranker", "Continuity w", "The second b"]
    assert adds[3] == ("Continuity with the h2h's S collection was not checked (its count differs / its re-embed check "
                       "failed).")
    text = R.sentence(res, nb, R.STAYS, R.STAYS, {"clause": "No second build was made."}, det)
    assert text.index("(3 against 4, 3 shared).") < text.index("Reranker window") < text.index("No second build")
    res9 = R.decide(gates=["[x] y"], D=D, E=E, strata_failed=[], cheaper=True, eq=eq)
    adds9 = R.additions(res9, nb, det)
    assert [a[:12] for a in adds9] == ["Continuity w", "The second b"]
    for why, phrase in (("gone", "the collection is gone"), ("retrieval", "its retrieval is incomplete")):
        g = R.additions(res, nb_for(D, E, eq, g1b={"state": "absent", "why": [why]}))
        assert f"Continuity with the h2h's S collection was not checked ({phrase})." in g


def test_row9_counts_clause_with_nothing_computed():
    res = R.decide(gates=["[settings_missing] (a) setting not in the manifest"], D=None, E=None, strata_failed=[],
                   cheaper=None, eq=None)
    t = R.sentence(res, {"G1b": {"state": "holds"}}, R.GNE, R.GNE, {"clause": "No second build was made."}, [])
    assert t.startswith("In setting (a), hit@5 was not computed under sent1024s against not computed under S (n = not "
                        "computed); sent1024s − S = not computed, discordance not computed; sent1024s returned not "
                        "computed S's context at k = 5; the equal-context comparison was not computed; against S at "
                        "k = 10 (the nominal pair), not computed; at 2,000 estimated tokens, not computed; "
                        "GATE-NOT-EVALUABLE: settings_missing ×1. The contrasts were computed (sent1024s − S = not "
                        "computed; the equal-context comparison was not computed) and decide nothing")


def test_token_budget_and_equal_context_clauses():
    dt = {"evaluable": False, "ran_out_share": {"S": 0.0, "sent1024s": 0.072}}
    assert R.token_budget_clause(dt) == ("at 2,000 estimated tokens the comparison was not evaluable (0.0 % of S's "
                                         "lists and 7.2 % of sent1024s's ran out)")
    bm = {"c": 5512.3, "k_star": 9, "R": 1.43, "R5": 2.6}
    eq = {"form": "fallback", "D_B": iv(-1.0, -2.2, 0.2)}
    assert R.equal_context_clause(eq, bm) == ("at equal context (both arms at a budget of 5,512 estimated tokens; the "
                                              "depth pair was not matched: at S's closest depth k = 9 the context ratio "
                                              "was 1.43), sent1024s − S = -1.00 [-2.20, +0.20]")
    eq = {"form": "not_evaluable", "budget": {"ran_out_share": {"S": 0.9, "sent1024s": 0.0}}}
    assert R.equal_context_clause(eq, {**bm, "k_star": 5, "R": 0.71}) == (
        "the equal-context comparison could not be made (at S's closest depth k = 5 the context ratio was 0.71; at a "
        "budget of 5,512 estimated tokens 90.0 % of S's lists and 0.0 % of sent1024s's ran out)")


# ------------------------------------------------------------------- end to end on synthetic files

FAMILIES = ["plos-one", "sci-reports", "virology", "infectious-disease", "microbiology", "molbio-immunology",
            "multidisciplinary", "other"]
BANDS = ["short", "medium", "long"]
SECTIONS = ["results", "discussion", "methods"]
REQUEST = {"a": {"rerank": True, "use_graph": False, "retrieval_mode": "hybrid", "top_k": 10},
           "d": {"rerank": False, "use_graph": False, "retrieval_mode": "hybrid", "top_k": 10},
           "b": {"rerank": False, "use_graph": False, "retrieval_mode": "vector", "top_k": 10},
           "c": {"rerank": False, "use_graph": False, "retrieval_mode": "bm25", "top_k": 10}}
ALL_ARMS = ["S", "sent1024s", "S-prev", "ft1024o0", "ft512o0", "S-b2", "sent1024s-b2"]


def make_rows(n: int, seed: int, shift_x: float, *, x_chunk: int = 800, s_chunk: int = 400,
              stratum_penalty: tuple[str, float] | None = None) -> list[dict[str, Any]]:
    """Per question a latent difficulty u; S hits at depth k when u < p(k) = 0.70 + 0.025 (k − 1)
    (82.5 % at k = 5, 92.5 % at k = 10). sent1024s redraws u for 20 % of questions and hits
    when u' < p(k) + shift_x/100. S-prev and S-b2 copy S with 0.5 % redrawn; sent1024s-b2
    copies sent1024s; the fixed-token arms are S-like with their own shifts. Context per
    depth is ``chunk × k`` estimated tokens (+ a small per-question jitter)."""
    rng = np.random.default_rng(seed)
    u = rng.random(n)
    p = {k: 0.70 + 0.025 * (k - 1) for k in range(1, 11)}

    def redraw(base: np.ndarray, share: float) -> np.ndarray:
        v = base.copy()
        m = rng.random(n) < share
        v[m] = rng.random(int(m.sum()))
        return v
    lat = {"S": u, "sent1024s": redraw(u, 0.20), "S-prev": redraw(u, 0.005), "S-b2": redraw(u, 0.005),
           "ft1024o0": redraw(u, 0.30), "ft512o0": redraw(u, 0.10)}
    lat["sent1024s-b2"] = lat["sent1024s"]
    shift = {"sent1024s": shift_x, "sent1024s-b2": shift_x, "ft1024o0": -0.5}
    chunk = {"S": s_chunk, "S-prev": s_chunk, "S-b2": s_chunk, "sent1024s": x_chunk, "sent1024s-b2": x_chunk,
             "ft1024o0": x_chunk, "ft512o0": s_chunk}
    rows = []
    for i in range(n):
        fam, band = FAMILIES[i % 8], BANDS[i % 3]
        r = {"question_id": f"qid-{i:05d}", "pmcid": f"doc{i}", "ambiguous_gold": i % 50 == 0,
             "noise_subset": i % 7 == 0,
             "strata": {"journal_family": fam, "length_band": band, "section_type": SECTIONS[i % 3], "year_band": "unknown"},
             "arms": {}}
        for a in ALL_ARMS:
            pen = 0.0
            if stratum_penalty and a == "sent1024s" and fam == stratum_penalty[0]:
                pen = stratum_penalty[1]
            r["arms"][a] = {str(k): {"primary": int(lat[a][i] < p[k] + shift.get(a, 0) / 100 - pen),
                                     "strict": int(lat[a][i] < p[k] - 0.1), "coverage": 1.0,
                                     "ctx_tokens": chunk[a] * k + (i % 3) * 5} for k in range(1, 11)}
            r["arms"][a].update({"locate": {"offsets": 5}, "quote_occurrences": 1, "top1_article": f"doc{i}"})
        rows.append(r)
    return rows


def score_json(arms: list[str], n: int, iters: int = ITERS) -> dict[str, Any]:
    return {"arms": arms, "baseline": "S", "primary_set": "clean_excl_noise", "sensitivity_set": "clean",
            "bootstrap": {"iters": iters, "seed": SEED}, "missing_by_arm": dict.fromkeys(arms, 0), "n_questions": n,
            "refusals": [], "request_mismatch_by_arm": dict.fromkeys(arms, 0),
            "request_unverified_by_arm": dict.fromkeys(arms, 0), "server_versions": {a: [VERSION] for a in arms},
            "tokenizer": "chars/4", "tokens_estimated": True}


def decision_json(rows: list[dict[str, Any]]) -> dict[str, Any]:
    rs = set_rows(rows, "clean_excl_noise")
    vx = np.array([r["arms"]["sent1024s"]["5"]["primary"] for r in rs], float)
    vs = np.array([r["arms"]["S"]["5"]["primary"] for r in rs], float)
    d = paired_diff(vx, vs, ITERS, SEED)
    return {"winner": "S", "baseline": "S", "forced_unchecked": [], "tie_break": "paired_ladder",
            "stratum_correction": "bonferroni", "inputs": {"set": "clean_excl_noise", "n": len(rs)},
            "arms": {"sent1024s": {"point": round(d["point"], 4), "lo": round(d["lo"], 4), "hi": round(d["hi"], 4), "pass": True}}}


def write_dir(d: Path, rows: list[dict[str, Any]], arms: list[str], with_decision: bool = False) -> None:
    d.mkdir(parents=True, exist_ok=True)
    sub = [{**r, "arms": {a: r["arms"][a] for a in arms}} for r in rows]
    (d / "per_question.jsonl").write_text("".join(json.dumps(r) + "\n" for r in sub))
    (d / "score.json").write_text(json.dumps(score_json(arms, len(rows))))
    if with_decision:
        (d / "decision.json").write_text(json.dumps(decision_json(sub)))


CHUNKING = {"S": dict(R.EXPECTED_CHUNKING["S"]), "sent1024s": dict(R.EXPECTED_CHUNKING["sent1024s"])}
PARAMS = {"S": {"size_unit": "tokens", "size_tolerance": 0.25, "min_piece": 128, "structure_cuts": "sections/1"},
          "sent1024s": {"size_unit": "tokens", "size_tolerance": 0.25, "min_piece": 256, "structure_cuts": "sections/1"}}
SPEC_HASH = {"S": "29236085", "sent1024s": "334fc35d"}
SENTINEL = {"S": 168, "sent1024s": 120}


def receipts_for(arm: str, n_main_per_shard: int) -> dict[str, dict[str, Any]]:
    """17 receipts; sent1024s shares its first 5 ids per shard with S (a chunk-id overlap)."""
    out = {}
    for i in range(16):
        if arm == "S":
            ids = [f"s{i}-{j}" for j in range(n_main_per_shard)]
        else:
            ids = [f"s{i}-{j}" for j in range(5)] + [f"x{i}-{j}" for j in range(n_main_per_shard - 5)]
        out[f"main-{i:02d}"] = {"status": "completed", "n_docs": 15121 if i < 15 else 15115, "n_docs_failed": 0,
                                "n_chunks": len(ids), "chunk_ids": ids, "chunking": dict(CHUNKING[arm]),
                                "provenance": {"segmenter_version": "punkt-abbrev-v1", "image_commit": COMMIT, "image_build": "1"}}
    sids = [f"{arm[0]}sent-{j}" for j in range(SENTINEL[arm])]
    out["sentinel"] = {"status": "completed", "n_docs": 40, "n_docs_failed": 0, "n_chunks": len(sids), "chunk_ids": sids,
                       "chunking": dict(CHUNKING[arm]),
                       "provenance": {"segmenter_version": "punkt-abbrev-v1", "image_commit": COMMIT, "image_build": "1"}}
    return out


def write_arm(root: Path, name: str, recs: dict[str, dict[str, Any]], spec: str, *, logs: bool = True) -> dict[str, Any]:
    d = root / name
    d.mkdir(parents=True, exist_ok=True)
    rp, sp = {}, {}
    for label, r in recs.items():
        (d / f"{label}.receipt.json").write_text(json.dumps(r))
        rp[label] = str(d / f"{label}.receipt.json")
        (d / f"{label}.ingest-stderr.txt").write_text("[chunker] sentence\n")
        sp[label] = str(d / f"{label}.ingest-stderr.txt")
    (d / "sentinel-logs.json").write_text(json.dumps({"data": {"stderr": "[chunker] sentence\n"}}))
    total = len({i for r in recs.values() for i in r["chunk_ids"]})
    out = {"receipts": rp, "stderr": sp, "qdrant_count": total, "es_count": total,
           "registry": {"spec_hash": SPEC_HASH[spec], "chunk_params": PARAMS[spec]}}
    if logs:
        out["sentinel_logs_json"] = str(d / "sentinel-logs.json")
    return out


def build_fixture(tmp: Path, shift_x: float = 0.0, *, n: int = 2000, x_chunk: int = 800, n_s: int = 30, n_x: int = 20,
                  build2: str = "both", mutate=None, stratum_penalty=None) -> tuple[dict[str, Any], dict[str, Any]]:
    rows = make_rows(n, 1, shift_x, x_chunk=x_chunk, stratum_penalty=stratum_penalty)
    settings, cfg_pins = {}, {}
    for s in "adbc":
        write_dir(tmp / f"dec-{s}", rows, ["S", "sent1024s"], True)
        write_dir(tmp / f"rep-{s}", rows, ["S", "sent1024s", "S-prev", "ft1024o0", "ft512o0"])
        spec = {"decision_dir": str(tmp / f"dec-{s}"), "reporting_dir": str(tmp / f"rep-{s}")}
        cfg_pins[s] = {}
        kinds = ["retrieval", "decision", "reporting"] + (["b2-pair", "b2-s", "b2-sent1024s"] if s == "a" else [])
        for kind in kinds:
            cfg = {"api": {"request_extra": {k: v for k, v in REQUEST[s].items() if k != "top_k"}, "top_k": 10}, "kind": kind}
            p = tmp / f"{kind}-{s}.config.json"
            p.write_text(json.dumps(cfg))
            spec[f"{kind.replace('-', '_')}_config"] = str(p)
            cfg_pins[s][kind] = G.sha256_file(str(p))
        settings[s] = spec
    # build 2 (PREREG §2.4): a two-arm config is run only when both its arms have complete ledgers
    if build2 in ("both", "S"):
        write_dir(tmp / "b2s-a", rows, ["S", "S-b2"])
        settings["a"]["b2_s_dir"] = str(tmp / "b2s-a")
    if build2 in ("both", "sent1024s"):
        write_dir(tmp / "b2x-a", rows, ["sent1024s", "sent1024s-b2"])
        settings["a"]["b2_sent1024s_dir"] = str(tmp / "b2x-a")
    if build2 == "both":
        write_dir(tmp / "b2pair-a", rows, ["S-b2", "sent1024s-b2"])
        settings["a"]["b2_pair_dir"] = str(tmp / "b2pair-a")
    recs = {"S": receipts_for("S", n_s), "sent1024s": receipts_for("sent1024s", n_x)}
    arms = {a: write_arm(tmp / "receipts", a, recs[a], a) for a in ("S", "sent1024s")}
    if build2 in ("both", "S"):
        arms["S-b2"] = write_arm(tmp / "receipts", "S-b2", copy.deepcopy(recs["S"]), "S")
    if build2 in ("both", "sent1024s"):
        arms["sent1024s-b2"] = write_arm(tmp / "receipts", "sent1024s-b2", copy.deepcopy(recs["sent1024s"]), "sent1024s")
    prev = write_arm(tmp / "receipts", "h2h-S", copy.deepcopy(recs["S"]), "S")["receipts"]
    shards = {}
    for label in [f"main-{i:02d}" for i in range(16)] + ["sentinel"]:
        p = tmp / "shards" / f"{label}.jsonl"
        p.parent.mkdir(exist_ok=True)
        p.write_text(f"{label}\n")
        shards[label] = str(p)
    cosines = [{"chunk_id": f"c{i}", "cosine": 0.9999} for i in range(200)]
    (tmp / "cosines.json").write_text(json.dumps(cosines))
    ids = {a: {i for r in recs[a].values() for i in r["chunk_ids"]} for a in recs}
    rs, rs_s = set_rows(rows, "clean_excl_noise"), set_rows(rows, "clean")
    census_prev = {"qdrant": len(ids["S"]), "es": len(ids["S"])}
    frozen = {"cost_order": "B", "hb_role": "qualifier",
              "images": {a: {"commit": COMMIT, "build": "1"} for a in ("S", "sent1024s")},
              "sentinel_chunks": dict(SENTINEL),
              "census": {a: {"n_ids": len(ids[a]), "ids_sha256": G.ids_sha256(ids[a]), "includes_sentinel": True} for a in ids},
              "g1a": {"n": len(ids["S"])},
              "spec": {a: {"spec_hash": SPEC_HASH[a], "chunk_params": PARAMS[a]} for a in ("S", "sent1024s")},
              "shards": {k: G.sha256_file(v) for k, v in shards.items()},
              "sets": {"decision": {"n": len(rs), "sha256": G.ids_sha256(r["question_id"] for r in rs)},
                       "sensitivity": {"n": len(rs_s), "sha256": G.ids_sha256(r["question_id"] for r in rs_s)},
                       "all_rows": n},
              "frozen_request": REQUEST, "configs": cfg_pins,
              "reused_census": {"S-prev": census_prev, "ft1024o0": {"qdrant": 439064, "es": 439064},
                                "ft512o0": {"qdrant": 648660, "es": 648660}},
              "model_ids": {"embedding_model": "SFR-Embedding-Mistral", "reranker_model": "bge-reranker-v2-m3"},
              "reembed": {"n": 200, "cosine_threshold": 0.999, "ids_sha256": G.ids_sha256(c["chunk_id"] for c in cosines)},
              "reranker": {"W": 4096, "truncation": {"corpus": {"t1": 0.004, "t0": 0.0}, "sentinel": {"t1": 0.005, "t0": 0.0}}},
              "versions": {"server": {"commit": "abcdef0" + "1" * 33}}}
    man = {"settings": settings, "arms": arms, "s_prev_receipts": prev,
           "reused_census_live": copy.deepcopy(frozen["reused_census"]), "shard_files": shards,
           "reembed": {"cosines": str(tmp / "cosines.json"), "run_model_ids": dict(frozen["model_ids"])},
           "reranker": {"W_run": 4096, "returned_over_W": {"S": 0.0, "sent1024s": 0.012}},
           "cost": {"S": {"1": {"qdrant_disk_bytes": 100, "ingest_wall_s": 3500}, "2": {"qdrant_disk_bytes": 102, "ingest_wall_s": 3600}},
                    "sent1024s": {"1": {"qdrant_disk_bytes": 60, "ingest_wall_s": 3550}, "2": {"qdrant_disk_bytes": 61, "ingest_wall_s": 3400}}}}
    if mutate:
        mutate(man, frozen, tmp)
    return man, frozen


def build(man, frozen, prov=CLEAN_PROV) -> dict[str, Any]:
    return R.build_report(man, frozen, {"prereg_sha256": "x" * 64, "checked": True}, prov)


@pytest.fixture(scope="module")
def tie_report(tmp_path_factory):
    tmp = tmp_path_factory.mktemp("tie")
    man, frozen = build_fixture(tmp, 0.0)
    return build(man, frozen), man, frozen, tmp


def test_end_to_end_the_likeliest_row_3(tie_report):
    rep, _, _, _ = tie_report
    R.assert_public_report(rep)
    a = rep["settings"]["a"]
    assert list(a)[:3] == ["setting", "budget_match", "budget_match_m"]       # k*, R, R5 written first
    assert a["budget_match"]["k_star"] == 10 and a["budget_match"]["form"] == "depth"
    assert abs(a["budget_match"]["R5"] - 2.0) < 0.01
    assert a["gates"] == [] and rep["arm_gates"] == {}
    assert rep["row"] == 3 and rep["decision"] == R.CLEARED
    assert rep["gate_form_decision"] == R.STAYS and rep["order_C_decision"] == R.STAYS
    s = rep["sentence"]
    assert s.count("sent1024s is cleared to replace S at equal depth only") == 1
    assert "at equal context (S at k = 10, context ratio 1.00)" in s
    assert "Stored chunks: 440 against 648 (-32.1 %)" in s
    assert "1.2 % of sent1024s and 0.0 % of S returned passages exceed it" in s
    assert rep["replication"]["state"] == "replicated" and s.endswith("with the first.")
    assert rep["G1b"]["state"] == "holds"
    assert rep["files"]["G1a"]["holds"] and rep["files"]["chunk_id_overlap"]["shared"] == 80
    # the cross-check matches D; the cost table carries both builds
    assert a["cross_check"]["d_match"] is True
    assert rep["cost"]["stored_chunks"]["S_b1"] == 648 and rep["cost"]["stored_chunks"]["S_b2"] == 648
    assert rep["cost"]["qdrant_disk_bytes"]["verdict"].startswith("sent1024s lower")
    assert rep["cost"]["ingest_wall_s"]["verdict"] == "not separated from the build-to-build spread"
    assert rep["cost"]["stored_chunks"]["verdict"].startswith("sent1024s lower")
    # the secondary settings each have their own k* and a sequence; C1 and C2 are Holm-adjusted
    for st in "dbc":
        assert rep["settings"][st]["budget_match"]["k_star"] == 10
        assert "p_holm" in rep["settings"][st]["contrasts"]["C1"]
    assert "p_holm" in a["contrasts"]["C2"] and a["contrasts"]["C3"]["descriptive"]
    # §4.3: the Holm family is exactly {C1, C2} in every setting; nothing else carries p_holm
    for st in "adbc":
        assert {c for c, v in rep["settings"][st]["contrasts"].items() if "p_holm" in v} == {"C1", "C2"}
    assert set(a["token_budget"]) == {str(x) for x in range(1000, 4001, 500)}
    assert a["section_type_D"]["section_type"].keys() == {"results", "discussion", "methods"}


def test_end_to_end_provenance_and_public(tie_report, tmp_path):
    rep, man, frozen, tmp = tie_report
    assert rep["harness_provenance"] == CLEAN_PROV
    dirty = build(man, frozen, {**CLEAN_PROV, "dirty": True})
    assert dirty["row"] == 9 and "[provenance]" in " ".join(dirty["settings"]["a"]["gates"])
    with pytest.raises(PublicGuardError):
        R.assert_public_report({**rep, "files": {"leak": "https://host.invalid/x"}})
    with pytest.raises(PublicGuardError):
        R.assert_public_report({**rep, "sentence": rep["sentence"] + " see /srv/scratch/x/"})


@pytest.mark.parametrize("what,code", [
    ("window_budget", "chunking"), ("segmenter", "segmenter"), ("store_count", "counts"), ("census", "census_ids"),
    ("g1a", "G1a"), ("registry", "registry"), ("stderr", "stderr_lines"), ("W", "reranker_window"),
    ("model", "model_ids"), ("shard", "shards"), ("config", "config_pin"), ("logs_missing", "stderr_agree"),
    ("version", "version_freeze"), ("rows", "rows"), ("sets", "sets"), ("cross_check", "cross_check"),
])
def test_mutation_flip_a_gate_and_see_it_fail(tmp_path, what, code):
    def mutate(man, frozen, tmp):
        if what == "window_budget":
            p = man["arms"]["sent1024s"]["receipts"]["main-03"]
            r = json.loads(Path(p).read_text())
            r["chunking"]["window_budget"] = 4096
            Path(p).write_text(json.dumps(r))
        elif what == "segmenter":
            p = man["arms"]["S"]["receipts"]["main-07"]
            r = json.loads(Path(p).read_text())
            r["provenance"]["segmenter_version"] = "regex-abbrev-v1"
            Path(p).write_text(json.dumps(r))
        elif what == "store_count":
            man["arms"]["sent1024s"]["es_count"] -= 1
        elif what == "census":
            frozen["census"]["sent1024s"]["ids_sha256"] = "0" * 64
        elif what == "g1a":
            p = man["s_prev_receipts"]["main-00"]
            r = json.loads(Path(p).read_text())
            r["chunk_ids"] = r["chunk_ids"][:-1]
            Path(p).write_text(json.dumps(r))
        elif what == "registry":
            man["arms"]["sent1024s"]["registry"]["spec_hash"] = "deadbeef"
        elif what == "stderr":
            Path(man["arms"]["S"]["stderr"]["main-02"]).write_text("NLTK Punkt is unavailable; regex\n")
        elif what == "W":
            man["reranker"]["W_run"] = 2048
        elif what == "model":
            man["reembed"]["run_model_ids"]["reranker_model"] = "other"
        elif what == "shard":
            Path(man["shard_files"]["main-05"]).write_text("changed\n")
        elif what == "config":
            Path(man["settings"]["d"]["decision_config"]).write_text(json.dumps({"api": {}, "x": 1}))
        elif what == "logs_missing":
            del man["arms"]["S"]["sentinel_logs_json"]
        elif what == "version":
            frozen["versions"]["server"]["commit"] = "1234567" + "0" * 33
        elif what == "rows":
            p = Path(man["settings"]["a"]["decision_dir"]) / "score.json"
            sc = json.loads(p.read_text())
            sc["missing_by_arm"]["sent1024s"] = 2
            p.write_text(json.dumps(sc))
        elif what == "sets":
            frozen["sets"]["decision"]["sha256"] = "f" * 64
        elif what == "cross_check":
            p = Path(man["settings"]["a"]["decision_dir"]) / "decision.json"
            d = json.loads(p.read_text())
            d["arms"]["sent1024s"]["lo"] += 0.001
            p.write_text(json.dumps(d))
    man, frozen = build_fixture(tmp_path, 0.0, mutate=mutate, build2="none")
    rep = build(man, frozen)
    assert rep["row"] == 9 and rep["decision"] == R.GNE, what
    a = rep["settings"]["a"]
    assert code in a["gate_counts"], (what, a["gate_counts"])
    assert rep["sentence"].count("GATE-NOT-EVALUABLE: ") == 1 and f"{code} ×" in rep["sentence"]
    assert rep["gate_form_decision"] == R.GNE and rep["order_C_decision"] == R.GNE
    assert "D_B" in a["equal_context"] and a["D"]["point"] is not None     # numbers still computed


def test_absent_inputs_fail_their_gates(tmp_path):
    def mutate(man, frozen, tmp):
        del man["s_prev_receipts"]
        del frozen["reranker"]["W"]
        del man["arms"]["sent1024s"]
    man, frozen = build_fixture(tmp_path, 0.0, mutate=mutate, build2="none")
    rep = build(man, frozen)
    gc = rep["settings"]["a"]["gate_counts"]
    assert rep["row"] == 9 and {"G1a", "reranker_window", "arm_missing", "cost"} <= set(gc)
    assert "Stored chunks: absent." in rep["sentence"]


def test_end_to_end_ci_moved_across_the_margin_changes_the_row(tmp_path):
    ok = build(*build_fixture(tmp_path / "ok", 0.0, build2="none"))
    lost = build(*build_fixture(tmp_path / "lost", -4.0, build2="none"))
    assert ok["row"] == 3
    assert ok["settings"]["a"]["D"]["lo"] >= -2.0 > lost["settings"]["a"]["D"]["lo"]
    assert lost["row"] == 7 and lost["decision"] == R.STAYS
    assert "a loss of 2.0 points or more under sent1024s is not ruled out" in lost["sentence"]


def test_end_to_end_stratum_only_row_8(tmp_path):
    rep = build(*build_fixture(tmp_path, 3.0, build2="none", stratum_penalty=("virology", 0.15)))
    a = rep["settings"]["a"]
    assert a["D"]["lo"] >= -2.0 and a["stratum_guard"]["failed"], a["D"]
    assert rep["row"] == 8 and "journal_family = virology" in rep["sentence"]


def test_end_to_end_not_cheaper_row_6(tmp_path):
    rep = build(*build_fixture(tmp_path, 0.0, n_s=20, n_x=31, build2="none"))
    assert rep["row"] == 6 and "does not store fewer chunks (" in rep["sentence"]
    assert rep["gate_form_decision"] == R.STAYS


def test_end_to_end_superior_unqualified_row_1(tmp_path):
    rep = build(*build_fixture(tmp_path, 13.5, build2="none"))
    a = rep["settings"]["a"]
    assert a["equal_context"]["HB"] and not a["equal_context"]["E_B"]
    assert rep["row"] == 1 and ", and superior at equal depth (lower bound > 0)" in rep["sentence"]
    assert rep["gate_form_decision"] == R.CLEARED


def test_end_to_end_fallback_not_evaluable_row_4(tmp_path):
    rep = build(*build_fixture(tmp_path, 0.0, x_chunk=1200, build2="none"))
    a = rep["settings"]["a"]
    assert a["budget_match"]["form"] == "fallback" and a["equal_context"]["form"] == "not_evaluable"
    assert rep["row"] == 4
    assert ("the equal-context comparison could not be made (at S's closest depth k = 10 the context ratio was 1.50; "
            "at a budget of 6,005 estimated tokens 100.0 % of S's lists") in rep["sentence"]
    assert rep["sentence"].endswith("No second build was made.")


def test_end_to_end_build2_void_and_determinism(tmp_path):
    def mutate(man, frozen, tmp):
        p = man["arms"]["sent1024s-b2"]["receipts"]["main-04"]
        r = json.loads(Path(p).read_text())
        r["chunk_ids"] = r["chunk_ids"][:-1] + ["new-id"]
        Path(p).write_text(json.dumps(r))
    rep = build(*build_fixture(tmp_path, 0.0, mutate=mutate))
    assert rep["row"] == 3                                                     # build 2 never voids the decision
    assert rep["replication"]["state"] == "void"
    s = rep["sentence"]
    det = "The second build of sent1024s did not reproduce the first's chunk ids (440 against 440, 439 shared)."
    assert s.count(det) == 1 and s.index(det) < s.index("Reranker window")       # addition 6, before the closing
    assert s.endswith("The second build is void for sent1024s: determinism; there is no replication figure.")
    assert rep["cost"]["qdrant_disk_bytes"]["verdict"] == "single observation; no saving claimed"


def test_end_to_end_build2_one_arm_not_made_and_dropped(tmp_path):
    rep = build(*build_fixture(tmp_path / "one", 0.0, build2="S"))
    assert rep["replication"]["state"] == "void" and "void for sent1024s: not made" in rep["sentence"]
    assert rep["build2"]["discordance_b1_vs_b2"]["S"] < 0.02
    rep = build(*build_fixture(tmp_path / "none", 0.0, build2="none"))
    assert rep["replication"]["state"] == "dropped" and rep["cost"]["ingest_wall_s"]["verdict"] == "no spread measured"


def test_g1b_absent_and_flag(tmp_path):
    def gone(man, frozen, tmp):
        man["reused_census_live"]["S-prev"] = {"qdrant": 5, "es": 5}
    rep = build(*build_fixture(tmp_path / "gone", 0.0, mutate=gone, build2="none"))
    assert rep["G1b"]["state"] == "absent" and rep["row"] == 3                 # a flag, never a gate
    assert "Continuity with the h2h's S collection was not checked (its count differs)." in rep["sentence"]
    assert "C1" in rep["settings"]["a"]["contrasts"]

    def reembed(man, frozen, tmp):
        cos = json.loads(Path(man["reembed"]["cosines"]).read_text())
        cos[0]["cosine"] = 0.99
        Path(man["reembed"]["cosines"]).write_text(json.dumps(cos))
    rep = build(*build_fixture(tmp_path / "re", 0.0, mutate=reembed, build2="none"))
    assert rep["G1b"]["state"] == "absent" and rep["row"] == 3
    assert "was not checked (its re-embed check failed)." in rep["sentence"]

    def no_live(man, frozen, tmp):
        del man["reused_census_live"]["S-prev"]
    rep = build(*build_fixture(tmp_path / "nl", 0.0, mutate=no_live, build2="none"))
    assert "was not checked (the collection is gone)." in rep["sentence"]


def test_secondary_arm_gate_voids_only_its_contrasts(tmp_path):
    def mutate(man, frozen, tmp):
        man["reused_census_live"]["ft512o0"] = {"qdrant": 1, "es": 1}
    rep = build(*build_fixture(tmp_path, 0.0, mutate=mutate, build2="none"))
    a = rep["settings"]["a"]
    assert rep["row"] == 3 and "voided_by" in a["contrasts"]["C2"] and "voided_by" not in a["contrasts"]["C1"]
    assert "p_holm" not in a["contrasts"]["C2"]


def test_refusals(tmp_path):
    man, frozen = build_fixture(tmp_path, 0.0, build2="none")
    with pytest.raises(R.ReportError):
        build(man, {**frozen, "cost_order": "C"})
    with pytest.raises(R.ReportError):
        build(man, {**frozen, "hb_role": "gate"})
    bad = copy.deepcopy(man)
    del bad["settings"]["a"]
    with pytest.raises(R.ReportError):
        build(bad, frozen)


def test_cli_writes_report_and_refuses_wrong_prereg(tmp_path, monkeypatch, capsys):
    man, frozen = build_fixture(tmp_path, 0.0, build2="none")
    (tmp_path / "man.json").write_text(json.dumps(man))
    (tmp_path / "fz.json").write_text(json.dumps(frozen))
    pre = tmp_path / "PREREG.md"
    pre.write_text("frozen text\n")
    sha = hashlib.sha256(pre.read_bytes()).hexdigest()
    monkeypatch.setattr(R, "harness_provenance", lambda repo=None: dict(CLEAN_PROV))
    out = tmp_path / "out" / "report.json"
    assert R.main(["--manifest", str(tmp_path / "man.json"), "--frozen-inputs", str(tmp_path / "fz.json"),
                   "--prereg", str(pre), "--prereg-sha256", sha, "--out", str(out)]) == 0
    rep = json.loads(out.read_text())
    assert rep["harness_provenance"] == CLEAN_PROV and rep["prereg"]["prereg_sha256"] == sha
    assert capsys.readouterr().out.strip() == rep["sentence"]
    with pytest.raises(PublicGuardError, match="PREREG sha256"):
        R.main(["--manifest", str(tmp_path / "man.json"), "--frozen-inputs", str(tmp_path / "fz.json"),
                "--prereg", str(pre), "--prereg-sha256", "0" * 64, "--out", str(out)])


# ------------------------------------------------------------------- configs and spec check


H2H_CFG = {"out_dir": "/x/out-h2h-dec-a", "api": {"base_url": "<base-url>", "top_k": 10,
                                                  "request_extra": {"rerank": True, "use_graph": False, "retrieval_mode": "hybrid"}},
           "arms": [{"name": "ft512o64", "collection_id": "oa-eval-ft512o64", "cost_class": "cheap", "baseline": True, "cost_rank": 1},
                    {"name": "S", "collection_id": "oa-eval-s", "cost_class": "cheap", "baseline": False, "cost_rank": 2}],
           "decide": {"k": 5, "min_stratum_n": 30, "stratum_correction": "bonferroni", "tie_break": "paired_ladder"},
           "margins": {"M_ni": 2.0, "M_mid": 2.0, "M_high": 4.0}, "score": {"exclude_noise_subset": True},
           "noise": {"n_questions": 300}, "_comment": "x"}
H2H_DIFF = {"settings": {s: {"decision": {"diff": {"/arms": {"addendum_c": [
    {"name": "ft1024o0", "collection_id": "oa-eval-ft1024o0", "cost_class": "mid"},
    {"name": "ft512o0", "collection_id": "oa-eval-ft512o0", "cost_class": "cheap"}]}}}} for s in "adbc"}}


def test_make_configs(tmp_path):
    srcs = []
    for s in "adbc":
        p = tmp_path / f"h2h-{s}.json"
        p.write_text(json.dumps(H2H_CFG))
        srcs.append(f"{s}={p}")
    (tmp_path / "diff.json").write_text(json.dumps(H2H_DIFF))
    assert MC.main(["--h2h", *srcs, "--h2h-config-diff", str(tmp_path / "diff.json"), "--out-root", "/run",
                    "--config-dir", str(tmp_path / "cfg"), "--public-diff", str(tmp_path / "pub.json"),
                    "--harness-changes", "[]"]) == 0
    ret = json.loads((tmp_path / "cfg" / "a" / "retrieval.config.json").read_text())
    assert [a["name"] for a in ret["arms"]] == ["S", "sent1024s", "S-prev", "ft1024o0", "ft512o0", "S-b2", "sent1024s-b2"]
    assert {a["name"]: a["collection_id"] for a in ret["arms"]} == {
        "S": "oa-eval-s-r2", "sent1024s": "oa-eval-sent1024s", "S-prev": "oa-eval-s", "ft1024o0": "oa-eval-ft1024o0",
        "ft512o0": "oa-eval-ft512o0", "S-b2": "oa-eval-s-r3", "sent1024s-b2": "oa-eval-sent1024s-r2"}
    assert [a["name"] for a in ret["arms"] if a["baseline"]] == ["S"] and not any("cost_rank" in a for a in ret["arms"])
    assert ret["score"]["ks"] == list(range(1, 11)) and ret["out_dir"] == "/run/out-ret-a"
    assert ret["api"] == H2H_CFG["api"] and ret["decide"] == H2H_CFG["decide"] and ret["noise"] == H2H_CFG["noise"]
    d = json.loads((tmp_path / "cfg" / "d" / "retrieval.config.json").read_text())
    assert "S-b2" not in [a["name"] for a in d["arms"]] and not list((tmp_path / "cfg" / "d").glob("b2-*"))
    for kind, arms, base in (("b2-pair", ["S-b2", "sent1024s-b2"], "S-b2"), ("b2-s", ["S", "S-b2"], "S"),
                             ("b2-sent1024s", ["sent1024s", "sent1024s-b2"], "sent1024s")):
        b2 = json.loads((tmp_path / "cfg" / "a" / f"{kind}.config.json").read_text())
        assert [a["name"] for a in b2["arms"]] == arms and [a["name"] for a in b2["arms"] if a["baseline"]] == [base]
    sha = json.loads((tmp_path / "cfg" / "sha256.json").read_text())
    assert len(sha) == 15 and not (tmp_path / "cfg" / "a" / "build2.config.json").exists()
    dec = json.loads((tmp_path / "cfg" / "a" / "decision.config.json").read_text())
    assert [a["name"] for a in dec["arms"]] == ["S", "sent1024s"]
    pub = json.loads((tmp_path / "pub.json").read_text())
    assert set(pub["settings"]["a"]["decision"]["diff"]) == {"arms", "out_dir_basename", "score.ks"}
    assert pub["settings"]["a"]["decision"]["diff"]["out_dir_basename"]["sent1024s_h2h"] == "out-dec-a"
    R.assert_public(pub)
    with pytest.raises(ValueError):
        MC.derive({**H2H_CFG, "decide": {**H2H_CFG["decide"], "stratum_correction": "none"}}, "a", "decision", "/r", "sha",
                  MC.reused_from_diff(H2H_DIFF, "a"))
    with pytest.raises(ValueError):
        MC.reused_from_diff({"settings": {}}, "a")


def test_committed_config_diff_is_public_and_complete():
    pub = json.loads((HERE / "config-diff.json").read_text())
    R.assert_public(pub)
    assert set(pub["settings"]) == set("adbc")
    assert set(pub["settings"]["a"]) == {"h2h_decision_config_sha256", "retrieval", "decision", "reporting", "b2-pair",
                                         "b2-s", "b2-sent1024s"}
    assert sum(isinstance(x, dict) for v in pub["settings"].values() for x in v.values()) == 15
    for s in "dbc":
        assert set(pub["settings"][s]) == {"h2h_decision_config_sha256", "retrieval", "decision", "reporting"}
    for s, v in pub["settings"].items():
        for kind, x in v.items():
            if isinstance(x, dict):
                assert set(x["diff"]) == {"arms", "out_dir_basename", "score.ks"}, (s, kind)
    assert pub["harness_changes_since_h2h_freeze"]["commits"] == []


def test_spec_check(tmp_path):
    import ragstack
    # whichever ragstack this interpreter imports (PYTHONPATH, or the env's under -I), name its checkout
    repo = Path(ragstack.__file__).resolve().parents[2]
    out = SC.run(repo)
    assert out["ragstack_imported_from"] == "python/ragstack/__init__.py"
    with pytest.raises(SystemExit, match="outside --repo"):
        SC.run(tmp_path)
    assert out["ok"]
    assert out["specs"]["S"]["spec_hash"] == "29236085" and out["specs"]["sent1024s"]["spec_hash"] == "334fc35d"
    assert out["specs"]["sent1024s"]["descriptor"] == ('sentence/1024/0/{"min_piece":256,"size_tolerance":0.25,'
                                                       '"size_unit":"tokens","structure_cuts":"sections/1"}')
    assert out["specs"]["sent1024s"]["chunker_provenance"]["ceiling"] == 1280
    assert out["specs"]["S"]["chunker_provenance"]["window_budget"] == 4080
    assert set(out["experiment_provenance"]) == set(SC.PROVENANCE_KEYS)


def test_committed_frozen_inputs_has_every_pin_report_reads():
    fz = json.loads((HERE / "frozen-inputs.json").read_text())
    R.assert_public(fz)

    def nulls(o):
        if o is None:
            return 1
        if isinstance(o, dict):
            return sum(nulls(v) for v in o.values())
        if isinstance(o, list):
            return sum(nulls(v) for v in o)
        return 0
    assert nulls(fz) == 0
    assert fz["cost_order"] == "B" and fz["hb_role"] == "qualifier"
    for a in ("S", "sent1024s"):
        assert fz["images"][a]["build"] == "1" and len(fz["images"][a]["commit"]) == 40
        assert fz["census"][a]["includes_sentinel"] is True and len(fz["census"][a]["ids_sha256"]) == 64
        assert fz["spec"][a]["chunk_params"]["min_piece"] == R.EXPECTED_CHUNKING[a]["min_piece"]
        assert fz["chunk_spec"]["receipt_chunking"][a] == R.EXPECTED_CHUNKING[a]
    assert fz["sentinel_chunks"] == {"S": 168, "sent1024s": 120}
    assert fz["census"]["S"]["n_ids"] == fz["g1a"]["n"] == 767984 == fz["reused_census"]["S-prev"]["qdrant"]
    # the census reproduces the h2h's S ingest as a set, not only as a count, and ran inside the image
    assert fz["census"]["S"]["ids_sha256"] == fz["g1a"]["population_sha256"] == fz["reembed"]["population_sha256"]
    assert fz["census"]["experiment_provenance"]["in_image"] is True
    assert fz["census"]["experiment_provenance"]["image"]["commit"] == fz["images"]["S"]["commit"]
    assert set(fz["chunk_spec"]["chunk_object_sha256"]) == {"S", "sent1024s"}
    assert all(fz["spec_check"][t_]["ragstack_imported_from"] == "python/ragstack/__init__.py"
               for t_ in ("main_clean_tree", "tools_commit_clean_tree"))
    assert fz["spec"]["S"]["spec_hash"] == "29236085" and fz["spec"]["sent1024s"]["spec_hash"] == "334fc35d"
    assert fz["reranker"]["W"] == 4096 and fz["reembed"]["n"] == 200 and fz["reembed"]["seed"] == 20261111
    assert len(fz["shards"]) == 17 and fz["sets"]["decision"]["n"] == 2035 and fz["sets"]["all_rows"] == 2437
    assert set(fz["frozen_request"]) == set("adbc") and len(fz["versions"]["server"]["commit"]) == 40
    assert all(fz["model_ids"][k] for k in ("embedding_model", "reranker_model"))
    # the 15 config pins equal the public diff's, and the diff's own sha256 is pinned
    pub = json.loads((HERE / "config-diff.json").read_text())
    pins = {(s, k): v for s, d in fz["configs"].items() for k, v in d.items()}
    assert len(pins) == 15
    assert pins == {(s, k): x["sha256"] for s, v in pub["settings"].items() for k, x in v.items() if isinstance(x, dict)}
    assert fz["config_diff"]["sha256"] == hashlib.sha256((HERE / "config-diff.json").read_bytes()).hexdigest()
    assert fz["spec_check"]["main_clean_tree"]["ok"] and fz["spec_check"]["tools_commit_clean_tree"]["ok"]


# ------------------------------------------------------------------- review round: thresholds


def test_bootstrap_pin_is_prereg_s():
    fresh = _load("sent1024s_report_pin", "report.py")
    assert fresh.BOOTSTRAP == (10_000, 0) and fresh.BUDGET_PRIMARY == 2000 and fresh.TRUNC_DIFF_PP == 1.0
    sys.modules["sent1024s_report"] = R  # _load registered the fresh copy; keep R the module under test


def test_bootstrap_mismatch_is_a_gate(tmp_path):
    def mutate(man, frozen, tmp):
        p = Path(man["settings"]["a"]["decision_dir"]) / "score.json"
        sc = json.loads(p.read_text())
        sc["bootstrap"]["seed"] = 1
        p.write_text(json.dumps(sc))
    rep = build(*build_fixture(tmp_path, 0.0, mutate=mutate, build2="none"))
    assert rep["row"] == 9 and "bootstrap" in rep["settings"]["a"]["gate_counts"]


def fixed_paired_diff(table):
    """A stand-in for paired_diff returning pinned intervals in call order (with a _dist)."""
    calls = iter(table)

    def f(a, b, iters=0, seed=0, alpha=0.05):
        p, lo, hi = next(calls)
        return {"n": len(a), "point": p, "lo": lo, "hi": hi, "_dist": np.array([lo, hi])}
    return f


def test_hb_at_exactly_minus_2_and_e_b_at_0(monkeypatch):
    rows = make_budget_rows(50, 400, 800)
    bm = R.budget_match_rows(rows)
    monkeypatch.setattr(R, "paired_diff", fixed_paired_diff([(-1.0, -2.0, 0.0), (1.0, 0.0, 2.0)]))
    eq = R.equal_context(rows, bm, ITERS, SEED)
    assert eq["HB"] is True and eq["E_B"] is False                       # ≥ −2.0 holds; > 0 fails at 0
    monkeypatch.setattr(R, "paired_diff", fixed_paired_diff([(-1.0, -2.0 - 1e-9, 0.0), (1.0, 1e-9, 2.0)]))
    eq = R.equal_context(rows, bm, ITERS, SEED)
    assert eq["HB"] is False and eq["E_B"] is True


def test_cost_check_equal_counts_is_not_cheaper(tmp_path):
    # stored = 16 × per-shard + sentinel (S 168, sent1024s 120): n_x = n_s + 3 gives equal counts
    eq = build(*build_fixture(tmp_path / "eq", 0.0, n_s=20, n_x=23, build2="none"))
    assert eq["cost"]["stored_chunks"]["S_b1"] == eq["cost"]["stored_chunks"]["sent1024s_b1"] == 488
    assert eq["row"] == 6
    one_less = build(*build_fixture(tmp_path / "lt", 0.0, n_s=20, n_x=22, build2="none"))
    assert one_less["row"] == 3


def test_budget_primary_is_the_counts_clause_figure(tie_report):
    rep, _, _, _ = tie_report
    dt = rep["settings"]["a"]["token_budget"]["2000"]
    assert R.BUDGET_PRIMARY == 2000
    assert f"at 2,000 estimated tokens, {R.ivs(dt['D_T'])};" in rep["sentence"]
    other = rep["settings"]["a"]["token_budget"]["2500"]
    assert R.ivs(other["D_T"]) != R.ivs(dt["D_T"])


def test_truncation_addition_threshold_1_point():
    D, E = D_CASES["tie"]
    eq = EQ_CASES["hb_fails_eb_holds"]
    res = R.decide(gates=[], D=D, E=E, strata_failed=[], cheaper=True, eq=eq)
    nb = nb_for(D, E, eq)
    nb["returned_over_W"] = {"S": 0.0, "sent1024s": 0.0105}             # 1.05 points: fires at 1.0, not at 1.1
    assert any("reranker window cuts" in a for a in R.additions(res, nb))


def test_additions_2_and_3_rows():
    eq = EQ_CASES["hb_fails_eb_holds"]
    D, E = D_CASES["tie"]
    r8 = R.decide(gates=[], D=D, E=E, strata_failed=FAILED_STRATUM, cheaper=True, eq=eq)
    assert r8["row"] == 8 and not any("unresolved" in a for a in R.additions(r8, nb_for(D, E, eq, pi=0.2)))
    Dl, El = D_CASES["loss_wide"]
    r7 = R.decide(gates=[], D=Dl, E=El, strata_failed=[], cheaper=True, eq=eq)
    assert r7["row"] == 7 and not any("1.4 %" in a for a in R.additions(r7, nb_for(Dl, El, eq, pi=0.01)))
    r5 = R.decide(gates=[], D=D_CASES["inside_lower"][0], E=D_CASES["inside_lower"][1], strata_failed=[], cheaper=True, eq=eq)
    assert any("1.4 %" in a for a in R.additions(r5, nb_for(*D_CASES["inside_lower"], eq, pi=0.01)))
    r6 = R.decide(gates=[], D=D, E=E, strata_failed=[], cheaper=False, eq=eq)
    assert any("1.4 %" in a for a in R.additions(r6, nb_for(D, E, eq, pi=0.01)))


def test_order_c_needs_lower_d_above_0():
    D, E = D_CASES["tie"]                                                # lower(D) = −1.2
    eq = {"evaluable": True, "HB": True, "E_B": False, "D_B": iv(1.0, 0.1, 2.0)}
    res = R.decide(gates=[], D=D, E=E, strata_failed=[], cheaper=True, eq=eq)
    assert R.order_c(res, R5=1.5, D=D, eq=eq) == R.STAYS
    assert R.order_c(res, R5=1.5, D=iv(1.0, 1e-9, 2.0), eq=eq) == R.CLEARED


def test_agrees_boundaries():
    ok = {"made": True, "valid": True, "reasons": []}
    b2 = {"S": ok, "sent1024s": ok}
    D = iv(0.0, -1.0, 1.0)
    assert R.replication(b2, D, False, iv(0, -2.0, 1), iv(0, -1, 0.0))["agrees"] is True
    assert R.replication(b2, D, False, iv(0, -2.0 - 1e-9, 1), iv(0, -1, 0.0))["agrees"] is False
    assert R.replication(b2, D, False, iv(0, -1, 1), iv(0, 1e-9, 1))["agrees"] is False
    assert R.replication(b2, iv(0, -2.5, 1), True, iv(0, -2.6, 1), iv(0, 0.1, 1))["agrees"] is True


def test_saving_touching_on_the_high_side():
    assert R.saving_verdict([10, 11], [11, 12], "replicated") == "not separated from the build-to-build spread"
    assert R.saving_verdict([10, 11], [11.0001, 12], "replicated").startswith("sent1024s higher")
    assert R.saving_verdict([10, 11], [9, 9.9999], "replicated").startswith("sent1024s lower")


def test_g1b_band_is_closed_and_needs_both_bounds():
    assert R.g1b_state(iv(0, -2.0, 2.0)) == "holds"
    assert R.g1b_state(iv(0, -1.0, 2.0 + 1e-9)) == "flag"
    assert R.g1b_state(iv(0, -2.0 - 1e-9, 1.0)) == "flag"


def _rows_of(man):
    return set_rows(R.read_jsonl(Path(man["settings"]["a"]["decision_dir"]) / "per_question.jsonl"), "clean_excl_noise")


def test_d10_is_against_s_at_k10_and_hb_depth_at_k_star_8(tmp_path):
    man, frozen = build_fixture(tmp_path, 0.0, x_chunk=640, build2="none")
    rep = build(man, frozen)
    a = rep["settings"]["a"]
    assert a["budget_match"]["k_star"] == 8 and a["budget_match"]["form"] == "depth"
    rs = _rows_of(man)
    vx = np.array([r["arms"]["sent1024s"]["5"]["primary"] for r in rs], float)
    for k, key in ((10, "D10"),):
        vs = np.array([r["arms"]["S"][str(k)]["primary"] for r in rs], float)
        assert a[key]["lo"] == round(paired_diff(vx, vs, ITERS, SEED)["lo"], 4)
    vs8 = np.array([r["arms"]["S"]["8"]["primary"] for r in rs], float)
    want = paired_diff(vx, vs8, ITERS, SEED)
    assert a["equal_context"]["D_B"]["lo"] == round(want["lo"], 4) and a["equal_context"]["k"] == 8
    assert "at equal context (S at k = 8, context ratio" in rep["sentence"]


def test_fallback_hb_is_tested_when_s_does_not_run_out():
    """R > 1.25 with k* = 9 (a long chunk at S's tenth rank) and S's ctx@10 above c: the
    fallback at l = c is evaluable and HB is a real test."""
    rows = []
    for i in range(300):
        s_ctx = [400 * k for k in range(1, 10)] + [400 * 9 + 3000]
        rows.append({"arms": {"S": arm_row(s_ctx, 3 + i % 5), "sent1024s": arm_row([1000 * k for k in range(1, 11)], 1 + i % 6)}})
    bm = R.budget_match_rows(rows)
    assert bm["k_star"] == 9 and bm["R"] > 1.25 and bm["form"] == "fallback"
    eq = R.equal_context(rows, bm, ITERS, SEED)
    assert eq["form"] == "fallback" and eq["HB"] is not None and eq["E_B"] is not None
    assert eq["budget"]["ran_out_share"] == {"S": 0.0, "sent1024s": 0.0}


def test_returned_over_w_must_be_a_share(tmp_path):
    def mutate(man, frozen, tmp):
        man["reranker"]["returned_over_W"]["sent1024s"] = 1.2
    with pytest.raises(R.ReportError, match="not a share"):
        build(*build_fixture(tmp_path, 0.0, mutate=mutate, build2="none"))


# ------------------------------------------------------------------- review round: gates


def _edit_receipt(man, arm, label, fn):
    p = man["arms"][arm]["receipts"][label]
    r = json.loads(Path(p).read_text())
    fn(r)
    Path(p).write_text(json.dumps(r))


def _setkey(k, v):
    return lambda r: r.__setitem__(k, v)


def _ch(fn):
    return lambda r: fn(r["chunking"])


def _prov(k, v):
    return lambda r: r["provenance"].__setitem__(k, v)


RECEIPT_MUTATIONS = {
    "status": (lambda m, f, t: _edit_receipt(m, "S", "main-01", _setkey("status", "failed")), "receipt_status"),
    "failed_docs": (lambda m, f, t: _edit_receipt(m, "S", "main-01", _setkey("n_docs_failed", 1)), "docs_failed"),
    "failed_docs_absent": (lambda m, f, t: _edit_receipt(m, "S", "main-01", lambda r: r.pop("n_docs_failed")), "docs_failed"),
    "chunking_object": (lambda m, f, t: _edit_receipt(m, "sent1024s", "main-02", lambda r: r.pop("chunking")), "chunking"),
    "chunking_key": (lambda m, f, t: _edit_receipt(m, "sent1024s", "main-02", _ch(lambda c: c.pop("structure_cuts"))), "chunking"),
    "chunking_value": (lambda m, f, t: _edit_receipt(m, "sent1024s", "main-02", _ch(lambda c: c.__setitem__("min_piece", 128))), "chunking"),
    "image_commit": (lambda m, f, t: _edit_receipt(m, "S", "main-03", _prov("image_commit", "1" * 40)), "image_commit"),
    "image_commit_null": (lambda m, f, t: _edit_receipt(m, "S", "main-03", _prov("image_commit", None)), "image_commit"),
    "image_build": (lambda m, f, t: _edit_receipt(m, "S", "main-03", _prov("image_build", "2")), "image_build"),
    "main_docs": (lambda m, f, t: _edit_receipt(m, "S", "main-04", _setkey("n_docs", 15120)), "docs"),
    "sentinel_docs": (lambda m, f, t: _edit_receipt(m, "S", "sentinel", _setkey("n_docs", 39)), "docs"),
    "sentinel_pin_S": (lambda m, f, t: f["sentinel_chunks"].__setitem__("S", 167), "sentinel_chunks"),
    "sentinel_pin_X": (lambda m, f, t: f["sentinel_chunks"].__setitem__("sent1024s", 121), "sentinel_chunks"),
    "sentinel_pin_absent": (lambda m, f, t: f["sentinel_chunks"].pop("sent1024s"), "sentinel_chunks"),
    "receipts_16": (lambda m, f, t: m["arms"]["S"]["receipts"].pop("main-09"), "receipts"),
    "sentinel_missing": (lambda m, f, t: m["arms"]["S"]["receipts"].pop("sentinel"), "receipts"),
    "receipt_file_missing": (lambda m, f, t: Path(m["arms"]["S"]["receipts"]["main-05"]).unlink(), "receipts"),
    "n_chunks": (lambda m, f, t: _edit_receipt(m, "sent1024s", "main-06", _setkey("n_chunks", 999)), "chunk_id_count"),
    "stderr_missing": (lambda m, f, t: m["arms"]["S"]["stderr"].pop("main-08"), "stderr_missing"),
    "stderr_file_missing": (lambda m, f, t: Path(m["arms"]["S"]["stderr"]["main-08"]).unlink(), "stderr_missing"),
    "logs_disagree": (lambda m, f, t: Path(m["arms"]["S"]["sentinel_logs_json"]).write_text(json.dumps(
        {"data": {"stderr": "NLTK Punkt is unavailable\n"}})), "stderr_agree"),
    "registry_params": (lambda m, f, t: m["arms"]["sent1024s"]["registry"].__setitem__(
        "chunk_params", {**m["arms"]["sent1024s"]["registry"]["chunk_params"], "min_piece": 128}), "registry"),
    "registry_absent": (lambda m, f, t: m["arms"]["S"].pop("registry"), "registry"),
    "segmenter_X": (lambda m, f, t: _edit_receipt(m, "sent1024s", "sentinel", _prov("segmenter_version", "regex-abbrev-v1")), "segmenter"),
    "qdrant_count": (lambda m, f, t: m["arms"]["S"].__setitem__("qdrant_count", 1), "counts"),
}


def _g1a_one_id(m, f, t):
    p = m["s_prev_receipts"]["main-00"]
    r = json.loads(Path(p).read_text())
    r["chunk_ids"] = r["chunk_ids"][:-1] + ["other-id"]          # same count, different set: the real case
    Path(p).write_text(json.dumps(r))


def _two_versions(m, f, t):
    p = Path(m["settings"]["b"]["reporting_dir"]) / "score.json"
    sc = json.loads(p.read_text())
    sc["server_versions"]["ft512o0"] = ["1.6.26+fedcba9"]
    p.write_text(json.dumps(sc))


def _request(m, f, t):
    p = Path(m["settings"]["a"]["decision_config"])
    cfg = json.loads(p.read_text())
    cfg["api"]["request_extra"]["retrieval_mode"] = "vector"
    p.write_text(json.dumps(cfg))


def _version_substring(m, f, t):
    f["versions"]["server"]["commit"] = "0abcdef0" + "1" * 32       # contains the run's sha, but not as a prefix


RUN_MUTATIONS = {
    "g1a_same_count": (_g1a_one_id, "G1a"),
    "one_server_version": (_two_versions, "version"),
    "request_fields": (_request, "request"),
    "setting_missing": (lambda m, f, t: m["settings"].pop("c"), "settings_missing"),
    "version_prefix": (_version_substring, "version_freeze"),
    "census_set": (lambda m, f, t: f["census"]["S"].__setitem__("n_ids", f["census"]["S"]["n_ids"] + 1), "census_ids"),
}


@pytest.mark.parametrize("name", sorted(RECEIPT_MUTATIONS) + sorted(RUN_MUTATIONS))
def test_review_gate_mutations(tmp_path, name):
    fn, code = {**RECEIPT_MUTATIONS, **RUN_MUTATIONS}[name]
    man, frozen = build_fixture(tmp_path, 0.0, mutate=fn, build2="none")
    rep = build(man, frozen)
    assert rep["row"] == 9 and code in rep["settings"]["a"]["gate_counts"], (name, rep["settings"]["a"]["gate_counts"])


# ------------------------------------------------------------------- review round: build 2 never voids the decision


def _row_and_gates(rep):
    return rep["row"], rep["settings"]["a"]["gates"]


def test_build2_dropped_with_b2_configs_absent_leaves_the_decision(tmp_path):
    base = build(*build_fixture(tmp_path / "base", 0.0, build2="none"))

    def no_b2_cfg(man, frozen, tmp):
        for k in ("b2_pair_config", "b2_s_config", "b2_sent1024s_config"):
            man["settings"]["a"].pop(k)
        for k in ("b2-pair", "b2-s", "b2-sent1024s"):
            frozen["configs"]["a"].pop(k)
    rep = build(*build_fixture(tmp_path / "nocfg", 0.0, build2="none", mutate=no_b2_cfg))
    assert _row_and_gates(rep) == _row_and_gates(base) == (3, [])
    assert rep["replication"]["state"] == "dropped"




# ------------------------------------------------------------------- build 2 (PREREG §2.4, v9): validity by ingest only


def _b2_score_edit(key, fn):
    def m(man, frozen, tmp):
        p = Path(man["settings"]["a"][key]) / "score.json"
        sc = json.loads(p.read_text())
        p.write_text(json.dumps(fn(sc)))
    return m


def _b2_rows_drop_arm(key, arm):
    def m(man, frozen, tmp):
        p = Path(man["settings"]["a"][key]) / "per_question.jsonl"
        rows = [json.loads(x) for x in p.read_text().splitlines() if x.strip()]
        for r in rows:
            r["arms"].pop(arm)
        p.write_text("".join(json.dumps(r) + "\n" for r in rows))
    return m


def _b2_rows_half(key):
    def m(man, frozen, tmp):
        p = Path(man["settings"]["a"][key]) / "per_question.jsonl"
        lines = [x for x in p.read_text().splitlines() if x.strip()]
        p.write_text("".join(x + "\n" for x in lines[: len(lines) // 2]))
    return m


def _write(path_fn, text):
    def m(man, frozen, tmp):
        Path(path_fn(man)).write_text(text)
    return m


def _unlink(path_fn):
    def m(man, frozen, tmp):
        Path(path_fn(man)).unlink()
    return m


#: case → (mutation, replication state, void arms, withheld figures {key: reason})
B2_CASES = {
    "edited_b2s_config": (_write(lambda m: m["settings"]["a"]["b2_s_config"], '{"api": {}, "edited": true}'),
                          "replicated", [], {"discordance_S": "the b2-s config is not the pinned one"}),
    "edited_b2pair_config": (_write(lambda m: m["settings"]["a"]["b2_pair_config"], '{"edited": 1}'),
                             "not_computed", [], {"D2": "the b2-pair config is not the pinned one"}),
    "b2pair_config_absent": (lambda m, f, t: m["settings"]["a"].pop("b2_pair_config"),
                             "not_computed", [], {"D2": "the b2-pair config is not the pinned one"}),
    "b2pair_dir_missing": (lambda m, f, t: m["settings"]["a"].__setitem__("b2_pair_dir", str(t / "nowhere")),
                           "not_computed", [], {"D2": "b2-pair was not scored"}),
    "b2pair_missing_by_arm": (_b2_score_edit("b2_pair_dir", lambda sc: {**sc, "missing_by_arm": {"S-b2": 3, "sent1024s-b2": 0}}),
                              "not_computed", [], {"D2": "retrieval incomplete"}),
    "b2pair_half_rows": (_b2_rows_half("b2_pair_dir"), "not_computed", [], {"D2": "retrieval incomplete"}),
    "b2s_dir_absent": (lambda m, f, t: m["settings"]["a"].pop("b2_s_dir"), "replicated", [],
                       {"discordance_S": "b2-s was not scored"}),
    "b2x_rows_empty": (_write(lambda m: Path(m["settings"]["a"]["b2_sent1024s_dir"]) / "per_question.jsonl", ""),
                       "replicated", [], {"discordance_sent1024s": "retrieval incomplete"}),
    "b2s_score_wrong_arms": (_b2_score_edit("b2_s_dir", lambda sc: {**sc, "arms": ["S"]}), "replicated", [],
                             {"discordance_S": "the b2-s score output is unreadable"}),
    "b2s_score_wrong_type": (_write(lambda m: Path(m["settings"]["a"]["b2_s_dir"]) / "score.json", "[1, 2]"), "replicated", [],
                             {"discordance_S": "the b2-s score output is unreadable"}),
    "b2s_rows_lack_b2_arm": (_b2_rows_drop_arm("b2_s_dir", "S-b2"), "replicated", [],
                             {"discordance_S": "the b2-s score output is unreadable"}),
    "b2_receipt_missing": (_unlink(lambda m: m["arms"]["sent1024s-b2"]["receipts"]["main-07"]), "void", ["sent1024s"], {}),
    "b2_receipt_wrong_type": (_write(lambda m: m["arms"]["sent1024s-b2"]["receipts"]["main-07"], "[]"), "void", ["sent1024s"], {}),
    "b2_logs_missing": (_unlink(lambda m: m["arms"]["S-b2"]["sentinel_logs_json"]), "void", ["S"], {}),
    "b2_logs_corrupt": (_write(lambda m: m["arms"]["S-b2"]["sentinel_logs_json"], "{not json"), "void", ["S"], {}),
    "b2_logs_wrong_type": (_write(lambda m: m["arms"]["S-b2"]["sentinel_logs_json"], '"text"'), "void", ["S"], {}),
    "b2_segmenter": (lambda m, f, t: _edit_receipt(m, "S-b2", "main-01", _prov("segmenter_version", "regex-abbrev-v1")),
                     "void", ["S"], {}),
    "b2pair_config_file_missing": (_unlink(lambda m: m["settings"]["a"]["b2_pair_config"]), "not_computed", [],
                                   {"D2": "the b2-pair config is not the pinned one"}),
    "b2pair_config_is_dir": (lambda m, f, t: m["settings"]["a"].__setitem__("b2_pair_config", str(t)), "not_computed", [],
                             {"D2": "the b2-pair config is not the pinned one"}),
    "b2pair_config_not_str": (lambda m, f, t: m["settings"]["a"].__setitem__("b2_pair_config", 7), "not_computed", [],
                              {"D2": "the b2-pair config is not the pinned one"}),
    "b2pair_dir_not_str": (lambda m, f, t: m["settings"]["a"].__setitem__("b2_pair_dir", ["x"]), "not_computed", [],
                           {"D2": "b2-pair was not scored"}),
    "b2pair_missing_by_arm_absent": (_b2_score_edit("b2_pair_dir", lambda sc: {k: v for k, v in sc.items() if k != "missing_by_arm"}),
                                     "not_computed", [], {"D2": "retrieval incomplete"}),
    "b2pair_duplicate_question": (lambda m, f, t: _b2_rows_dup(m, "b2_pair_dir"), "not_computed", [],
                                  {"D2": "the b2-pair question set is not the decision set"}),
    "b2pair_other_questions": (lambda m, f, t: _b2_rows_rename(m, "b2_pair_dir"), "not_computed", [],
                               {"D2": "the b2-pair question set is not the decision set"}),
    "b2pair_hit_none": (lambda m, f, t: _b2_hit_none(m, "b2_pair_dir", "sent1024s-b2"), "not_computed", [],
                        {"D2": "the b2-pair score output is unreadable"}),
    "b2pair_refusal": (_b2_score_edit("b2_pair_dir", lambda sc: {**sc, "refusals": ["S-b2: unlocated_share=0.02 > 0.01"]}),
                       "not_computed", [], {"D2": "the b2-pair scores were refused or fetched with another request"}),
    "b2pair_request_mismatch": (_b2_score_edit("b2_pair_dir", lambda sc: {**sc, "request_mismatch_by_arm": {"S-b2": 1}}),
                                "not_computed", [], {"D2": "the b2-pair scores were refused or fetched with another request"}),
    "b2pair_other_version": (_b2_score_edit("b2_pair_dir", lambda sc: {**sc, "server_versions": {"S-b2": ["1.6.27+1234567"],
                                                                                              "sent1024s-b2": [VERSION]}}),
                             "not_computed", [], {"D2": "the b2-pair rows come from another server version"}),
    "b2_chunk_ids_not_list": (lambda m, f, t: _edit_receipt(m, "S-b2", "main-02", _setkey("chunk_ids", "abc")),
                              "void", ["S"], {}),
}


def _b2_rows(m, key):
    p = Path(m["settings"]["a"][key]) / "per_question.jsonl"
    return p, [json.loads(x) for x in p.read_text().splitlines() if x.strip()]


def _b2_rows_dup(m, key):
    p, rows = _b2_rows(m, key)
    clean = next(r for r in rows if not r["noise_subset"] and not r["ambiguous_gold"])
    p.write_text("".join(json.dumps(r) + "\n" for r in rows[:-1] + [clean]))


def _b2_rows_rename(m, key):
    p, rows = _b2_rows(m, key)
    clean = next(r for r in rows if not r["noise_subset"] and not r["ambiguous_gold"])
    clean["question_id"] = "qid-other"
    p.write_text("".join(json.dumps(r) + "\n" for r in rows))


def _b2_hit_none(m, key, arm):
    p, rows = _b2_rows(m, key)
    clean = next(r for r in rows if not r["noise_subset"] and not r["ambiguous_gold"])
    clean["arms"][arm]["5"]["primary"] = None
    p.write_text("".join(json.dumps(r) + "\n" for r in rows))


@pytest.mark.parametrize("case", sorted(B2_CASES))
def test_build2_fault_injection(tmp_path, case):
    fn, state, void, withheld = B2_CASES[case]
    rep = build(*build_fixture(tmp_path, 0.0, mutate=fn))           # never raises
    assert _row_and_gates(rep) == (3, []), case                     # never touches the decision
    assert rep["replication"]["state"] == state, (case, rep["replication"])
    assert rep["replication"].get("void_arms", []) == void
    assert rep["build2"]["withheld"] == withheld, (case, rep["build2"]["withheld"])
    per = rep["build2"]["per_arm"]
    assert [x for x in ("S", "sent1024s") if not per[x]["valid"]] == void
    # a withheld figure is absent; every other figure of a valid arm is still reported
    disc = rep["build2"]["discordance_b1_vs_b2"]
    want_disc = {x for x in ("S", "sent1024s") if per[x]["valid"] and f"discordance_{x}" not in withheld}
    assert set(disc) == want_disc, (case, disc)
    if state == "not_computed":
        assert rep["replication"]["reason"] == withheld["D2"]
        assert rep["sentence"].endswith(f"A second build of both arms was made; its replication figure was not computed "
                                        f"({withheld['D2']}).")
        assert rep["build2"]["D2"] is None
    # cost wording follows ingest validity only
    assert rep["build2"]["cost_state"] == ("void" if void else "replicated")
    for x in ("S", "sent1024s"):
        incomplete = {"b2_receipt_missing": "sent1024s", "b2_receipt_wrong_type": "sent1024s", "b2_chunk_ids_not_list": "S"}
        assert (rep["cost"]["stored_chunks"][f"{x}_b2"] is None) == (incomplete.get(case) == x)
    if case.startswith("b2_receipt") or case == "b2_chunk_ids_not_list":
        assert "did not reproduce" not in rep["sentence"]                  # unreadable build 2: no determinism claim
    assert "nan" not in rep["sentence"]


def test_build2_void_reason_strings(tmp_path):
    rep = build(*build_fixture(tmp_path / "seg", 0.0, mutate=B2_CASES["b2_segmenter"][0]))
    assert rep["sentence"].endswith("The second build is void for S: segmenter; there is no replication figure.")
    rep = build(*build_fixture(tmp_path / "rc", 0.0, mutate=B2_CASES["b2_receipt_missing"][0]))
    assert rep["build2"]["per_arm"]["sent1024s"]["reasons"] == ["counts", "docs", "receipts"]
    assert rep["sentence"].endswith("The second build is void for sent1024s: counts; docs; receipts; there is no "
                                    "replication figure.")


def test_build2_replicated_agrees_and_d2_at_k5(tie_report):
    rep, man, _, _ = tie_report
    assert rep["replication"]["state"] == "replicated" and rep["replication"]["agrees"] is True
    rows = set_rows(R.read_jsonl(Path(man["settings"]["a"]["b2_pair_dir"]) / "per_question.jsonl"), "clean_excl_noise")
    vx = np.array([r["arms"]["sent1024s-b2"]["5"]["primary"] for r in rows], float)
    for k, equal in ((5, True), (6, False)):
        vs = np.array([r["arms"]["S-b2"][str(k)]["primary"] for r in rows], float)
        assert (rep["build2"]["D2"]["lo"] == round(paired_diff(vx, vs, ITERS, SEED)["lo"], 4)) is equal, k


def test_build1_sentinel_logs_missing_is_a_gate(tmp_path):
    for i, fn in enumerate((_unlink(lambda m: m["arms"]["S"]["sentinel_logs_json"]),
                            _write(lambda m: m["arms"]["S"]["sentinel_logs_json"], "{bad"))):
        rep = build(*build_fixture(tmp_path / str(i), 0.0, mutate=fn, build2="none"))
        assert rep["row"] == 9 and "stderr_agree" in rep["settings"]["a"]["gate_counts"]


# ------------------------------------------------------------------- review round 3: gate gaps


def _decjson(fn):
    def m(man, frozen, tmp):
        p = Path(man["settings"]["a"]["decision_dir"]) / "decision.json"
        d = json.loads(p.read_text())
        fn(d)
        p.write_text(json.dumps(d))
    return m


GAP_MUTATIONS = {
    "dj_forced": (_decjson(lambda d: d.__setitem__("forced_unchecked", ["x"])), "decision_json"),
    "dj_tie_break": (_decjson(lambda d: d.__setitem__("tie_break", "cheapest")), "decision_json"),
    "dj_stratum_corr": (_decjson(lambda d: d.__setitem__("stratum_correction", "none")), "decision_json"),
    "dj_set": (_decjson(lambda d: d["inputs"].__setitem__("set", "clean")), "decision_json"),
    "dj_n": (_decjson(lambda d: d["inputs"].__setitem__("n", 5)), "decision_json"),
    "dj_baseline": (_decjson(lambda d: d.__setitem__("baseline", "sent1024s")), "decision_json"),
    "dj_absent": (_unlink(lambda m: Path(m["settings"]["a"]["decision_dir"]) / "decision.json"), "cross_check"),
    "receipt_error": (lambda m, f, t: _edit_receipt(m, "S", "main-02", _setkey("error", "boom")), "receipt_error"),
    "chunk_ids_missing": (lambda m, f, t: _edit_receipt(m, "S", "main-02", lambda r: r.pop("chunk_ids")), "chunk_id_count"),
    "stderr_tail": (_write(lambda m: m["arms"]["S"]["sentinel_logs_json"],
                           json.dumps({"data": {"stderr": "x" * (256 * 1024)}})), "stderr_tail"),
    "logs_without_stderr": (_write(lambda m: m["arms"]["S"]["sentinel_logs_json"], json.dumps({"data": {"exit": 0}})),
                            "stderr_agree"),
    "census_pin_absent": (lambda m, f, t: f["census"].pop("sent1024s"), "census_ids"),
    "spec_pin_absent": (lambda m, f, t: f["spec"].pop("S"), "registry"),
    "image_pin_absent": (lambda m, f, t: f["images"].pop("sent1024s"), "image_commit"),
    "image_commit_uniformly_wrong": (lambda m, f, t: f["images"]["S"].__setitem__("commit", "9" * 40), "image_commit"),
    "build1_config_absent": (lambda m, f, t: m["settings"]["b"].pop("reporting_config"), "config_pin"),
    "reembed_pin_absent": (lambda m, f, t: f["reembed"].pop("cosine_threshold"), "reembed"),
    "reporting_row_decision_arm": (_b2_score_edit("reporting_dir", lambda sc: {**sc, "missing_by_arm": {**sc["missing_by_arm"], "S": 2}}),
                                   "rows"),
}


@pytest.mark.parametrize("name", sorted(GAP_MUTATIONS))
def test_gap_gate_mutations(tmp_path, name):
    fn, code = GAP_MUTATIONS[name]
    rep = build(*build_fixture(tmp_path, 0.0, mutate=fn, build2="none"))
    assert rep["row"] == 9 and code in rep["settings"]["a"]["gate_counts"], (name, rep["settings"]["a"]["gate_counts"])


def test_reporting_row_failure_on_a_reused_arm_is_an_arm_gate(tmp_path):
    fn = _b2_score_edit("reporting_dir", lambda sc: {**sc, "missing_by_arm": {**sc["missing_by_arm"], "ft512o0": 2}})
    rep = build(*build_fixture(tmp_path, 0.0, mutate=fn, build2="none"))
    a = rep["settings"]["a"]
    assert rep["row"] == 3 and a["gates"] == []
    assert "ft512o0" in a["arm_gates"] and "voided_by" in a["contrasts"]["C2"] and "p_holm" not in a["contrasts"]["C2"]


def test_s_side_runout_boundary():
    def rows(k_short):
        out = []
        for i in range(200):
            s = [400 * k for k in range(1, 11)] if i >= k_short else [150 * k for k in range(1, 11)]   # 1,500 < 2,000
            out.append({"arms": {"S": arm_row(s, 3), "sent1024s": arm_row([800 * k for k in range(1, 11)], 2)}})
        return out
    assert R.budget_contrast(rows(10), 2000, ITERS, SEED)["evaluable"] is True       # 5 % of S ran out
    assert R.budget_contrast(rows(11), 2000, ITERS, SEED)["evaluable"] is False


def test_order_c_lower_d_exactly_0_is_not_superior():
    eq = {"evaluable": True, "HB": True, "E_B": False, "D_B": iv(1.0, 0.1, 2.0)}
    D = iv(1.0, 0.0, 2.0)
    res = R.decide(gates=[], D=D, E=iv(-1.0, -2.0, 0.0), strata_failed=[], cheaper=True, eq=eq)
    assert R.order_c(res, R5=1.5, D=D, eq=eq) == R.STAYS


def test_agrees_boundaries_on_the_lower_bounds():
    ok = {"made": True, "valid": True, "reasons": []}
    b2 = {"S": ok, "sent1024s": ok}
    D = iv(0.0, -1.0, 1.0)
    assert R.replication(b2, D, False, iv(0, -2.0, 1), iv(0, 0.0, 1))["agrees"] is True          # ≥ −2.0; E₂ lo 0 fails
    assert R.replication(b2, D, False, iv(0, -2.0 - 1e-9, 1), iv(0, -1, 1))["agrees"] is False
    assert R.replication(b2, D, False, iv(0, -1, 1), iv(0, 1e-9, 1))["agrees"] is False
    assert R.replication(b2, iv(0, -2.0, 1), True, iv(0, -1, 1), iv(0, 1e-9, 1))["agrees"] is True
    assert R.replication(b2, iv(0, -2.0 - 1e-9, 1), True, iv(0, -2.0, 1), iv(0, 0.1, 1))["agrees"] is False


def test_holm_alpha_and_addition_1_rows():
    assert R.HOLM_ALPHA == 0.05
    for eq_case, row in (("hb_holds_eb_fails", 1), ("hb_fails_eb_fails", 2), ("hb_fails_eb_holds", 3), ("not_evaluable", 4)):
        D, E = D_CASES["tie"]
        eq = EQ_CASES[eq_case]
        res = R.decide(gates=[], D=D, E=E, strata_failed=[], cheaper=True, eq=eq)
        assert res["row"] == row
        assert any("today's" in a for a in R.additions(res, nb_for(D, E, eq, dt_lo=-2.5))), row
    res6 = R.decide(gates=[], D=D, E=E, strata_failed=[], cheaper=False, eq=EQ_CASES["hb_holds_eb_fails"])
    assert not any("today's" in a for a in R.additions(res6, nb_for(D, E, EQ_CASES["hb_holds_eb_fails"], dt_lo=-2.5)))


def test_secondary_setting_disagreement_is_listed(tmp_path):
    def worse_d(man, frozen, tmp):
        rows = make_rows(2000, 1, -6.0)
        write_dir(Path(man["settings"]["d"]["decision_dir"]), rows, ["S", "sent1024s"], True)
    rep = build(*build_fixture(tmp_path, 0.0, mutate=worse_d, build2="none"))
    assert rep["row"] == 3 and rep["settings"]["d"]["sequence"]["row"] == 7
    assert rep["secondary_settings_disagreeing_with_a"] == ["d"]
    ok = build(*build_fixture(tmp_path / "ok", 0.0, build2="none"))
    assert ok["secondary_settings_disagreeing_with_a"] == []


# ------------------------------------------------------------------- review round 3: mutation-sweep gaps


def test_budget_match_refuses_nonpositive_context():
    m = {k: 400.0 * k for k in range(5, 11)}
    with pytest.raises(R.RuleError):
        R.budget_match(4000.0, {**m, 5: 0.0})
    with pytest.raises(R.RuleError):
        R.budget_match(0.0, m)
    assert R.budget_match(1e-9, m)["k_star"] == 5


def test_descriptives_are_the_recomputed_figures(tie_report):
    rep, man, _, _ = tie_report
    a = rep["settings"]["a"]
    rs = _rows_of(man)
    iters, seed = ITERS, SEED

    def v(arm, k, metric="primary"):
        return np.array([r["arms"][arm][str(k)][metric] for r in rs], float)
    for arm in ("S", "sent1024s"):
        assert a["hit5"][arm] == round(float(v(arm, 5).mean() * 100), 4)
        assert a["descriptive"]["hit1"][arm] == round(float(v(arm, 1).mean() * 100), 4)
        assert a["descriptive"]["hit10"][arm] == round(float(v(arm, 10).mean() * 100), 4)
        assert a["descriptive"]["strict5"][arm] == round(float(v(arm, 5, "strict").mean() * 100), 4)
        assert a["descriptive"]["ctx5"][arm] == round(float(np.mean([r["arms"][arm]["5"]["ctx_tokens"] for r in rs])), 2)
        assert a["descriptive"]["ctx10"][arm] == round(float(np.mean([r["arms"][arm]["10"]["ctx_tokens"] for r in rs])), 2)
    assert a["descriptive"]["hit1"] != a["hit5"] and a["descriptive"]["strict5"] != a["hit5"]
    sens = set_rows(R.read_jsonl(Path(man["settings"]["a"]["decision_dir"]) / "per_question.jsonl"), "clean")
    vs = {x: np.array([r["arms"][x]["5"]["primary"] for r in sens], float) for x in ("S", "sent1024s")}
    assert a["sensitivity"]["D"]["lo"] == round(paired_diff(vs["sent1024s"], vs["S"], iters, seed)["lo"], 4)
    disc = [r for r in rs if r["strata"]["section_type"] == "discussion"]
    dd = paired_diff(np.array([r["arms"]["sent1024s"]["5"]["primary"] for r in disc], float),
                     np.array([r["arms"]["S"]["5"]["primary"] for r in disc], float), iters, seed)
    assert a["section_type_D"]["section_type"]["discussion"]["lo"] == round(dd["lo"], 4)
    vir = [r for r in rs if r["strata"]["journal_family"] == "virology"]
    db = paired_diff(np.array([r["arms"]["sent1024s"]["5"]["primary"] for r in vir], float),
                     np.array([r["arms"]["S"]["10"]["primary"] for r in vir], float), iters, seed)
    assert a["strata_D_B"]["journal_family"]["virology"]["lo"] == round(db["lo"], 4)
    r5 = set_rows(R.read_jsonl(Path(man["settings"]["a"]["reporting_dir"]) / "per_question.jsonl"), "clean_excl_noise")
    w = {x: np.array([r["arms"][x]["5"]["primary"] for r in r5], float) for x in ("sent1024s", "ft1024o0", "S")}
    assert a["contrasts"]["C1"]["lo"] == round(paired_diff(w["sent1024s"], w["ft1024o0"], iters, seed)["lo"], 4)
    assert a["reporting_hit5"]["ft1024o0"] == round(float(w["ft1024o0"].mean() * 100), 4)
    assert all(isinstance(x, float) for x in a["reporting_discordance5"].values())
    assert a["reporting_discordance5"]["S|sent1024s"] == round(float(np.mean(w["S"] != w["sent1024s"])), 6)
    tb = a["token_budget"]["2000"]
    bx = R.budget_arm(rs, "sent1024s", 2000)
    assert tb["hit"]["sent1024s"] == round(float(bx["vec"].mean() * 100), 4)
    assert a["stratum_guard"]["k"] == 11 and rep["settings"]["a"]["sequence"]["cheaper"] is True


@pytest.mark.parametrize("eq_case,row", [("hb_fails_eb_fails", 2), ("hb_fails_eb_holds", 3), ("not_evaluable", 4)])
def test_rows_2_to_4_print_r5(eq_case, row):
    res, text = run_path(False, "tie", False, True, eq_case)
    assert res["row"] == row and "returns 1.98× the text per query" in text


ADD_PREFIX = {1: "At today's c", 2: "At this disc", 3: "The arms dif", 4: "The reranker", 5: "The rebuilt ", 6: "The second b"}
ROW_INPUTS = {1: (False, "tie", False, True, "hb_holds_eb_fails"), 2: (False, "tie", False, True, "hb_fails_eb_fails"),
              3: (False, "tie", False, True, "hb_fails_eb_holds"), 4: (False, "tie", False, True, "not_evaluable"),
              5: (False, "inside_lower", False, True, "hb_holds_eb_fails"), 6: (False, "tie", False, False, "hb_holds_eb_fails"),
              7: (False, "loss_wide", False, True, "hb_holds_eb_fails"), 8: (False, "tie", True, True, "hb_holds_eb_fails"),
              9: (True, "tie", False, True, "hb_holds_eb_fails")}


@pytest.mark.parametrize("row", range(1, 10))
@pytest.mark.parametrize("pi", [0.01, 0.2])
def test_every_addition_applies_to_exactly_its_rows(row, pi):
    gate, d_case, strata, cheaper, eq_case = ROW_INPUTS[row]
    D, E = D_CASES[d_case]
    eq = EQ_CASES[eq_case]
    res = R.decide(gates=["[x] y"] if gate else [], D=D, E=E, strata_failed=FAILED_STRATUM if strata else [],
                   cheaper=cheaper, eq=eq)
    assert res["row"] == row
    nb = nb_for(D, E, eq, pi=pi, dt_lo=-2.5, g1b={"state": "flag", "D": iv(2.5, 2.1, 2.9)})
    nb["returned_over_W"] = {"S": 0.0, "sent1024s": 0.03}
    adds = R.additions(res, nb, ["The second build of S did not reproduce the first's chunk ids (1 against 2, 1 shared)."])
    got = {n for n, p in ADD_PREFIX.items() if any(a.startswith(p) for a in adds)}
    want = {5, 6}
    if row <= 4:
        want.add(1)
    if row == 7 and pi > 0.15:
        want.add(2)
    if row <= 6 and pi < 0.014:
        want.add(3)
    if row <= 8:
        want.add(4)
    assert got == want, (row, pi, got)


def test_census_main_only_rule_and_partial_pins(tmp_path):
    def main_only(man, frozen, tmp):
        recs = {lab: json.loads(Path(p).read_text()) for lab, p in man["arms"]["sent1024s"]["receipts"].items()}
        ids = {i for lab, r in recs.items() if lab != "sentinel" for i in r["chunk_ids"]}
        frozen["census"]["sent1024s"] = {"n_ids": len(ids), "ids_sha256": G.ids_sha256(ids), "includes_sentinel": False}
    assert build(*build_fixture(tmp_path / "ok", 0.0, mutate=main_only, build2="none"))["row"] == 3

    def flag_wrong(man, frozen, tmp):
        frozen["census"]["sent1024s"]["includes_sentinel"] = False
    assert "census_ids" in build(*build_fixture(tmp_path / "bad", 0.0, mutate=flag_wrong, build2="none"))["settings"]["a"]["gate_counts"]
    for i, fn in enumerate((lambda m, f, t: f["spec"]["S"].pop("chunk_params"),
                            lambda m, f, t: f["census"]["S"].pop("n_ids"))):
        rep = build(*build_fixture(tmp_path / f"p{i}", 0.0, mutate=fn, build2="none"))
        assert rep["row"] == 9 and ({"registry"} if i == 0 else {"census_ids"}) <= set(rep["settings"]["a"]["gate_counts"])


def test_unreadable_logs_message(tmp_path):
    rep = build(*build_fixture(tmp_path, 0.0, mutate=_write(lambda m: m["arms"]["S"]["sentinel_logs_json"], "{bad"),
                               build2="none"))
    assert any("logs-endpoint capture missing or unreadable" in g for g in rep["settings"]["a"]["gates"])


def test_one_arm_build2_cost_state_and_no_d2(tmp_path):
    rep = build(*build_fixture(tmp_path, 0.0, build2="S"))
    assert rep["build2"]["cost_state"] == "void" and rep["build2"]["withheld"] == {}
    assert rep["cost"]["qdrant_disk_bytes"]["verdict"] == "single observation; no saving claimed"
    assert rep["build2"]["per_arm"]["sent1024s"] == {"made": False, "valid": False, "reasons": ["not made"]}


def test_cost_table_derived_rows(tie_report, tmp_path):
    def pts(man, frozen, tmp):
        for arm, n in (("S", 648), ("sent1024s", 440)):
            for b in ("1", "2"):
                man["cost"][arm][b]["qdrant_points"] = n
    rep = build(*build_fixture(tmp_path, 0.0, mutate=pts))
    c = rep["cost"]
    assert c["raw_vector_bytes"]["S_b1"] == 648 * 4096 * 4 and c["raw_vector_bytes"]["sent1024s_b2"] == 440 * 4096 * 4
    assert c["qdrant_disk_bytes"]["diff_b1"] == -40.0 and c["qdrant_disk_bytes"]["diff_b2"] == -41.0
    assert c["qdrant_disk_bytes"]["spread_S"] == 2.0 and c["qdrant_disk_bytes"]["spread_sent1024s"] == 1.0
    assert c["qdrant_disk_bytes"]["ratio_b1"] == 0.6 and c["stored_chunks"]["spread_S"] == 0
    assert c["es_store_bytes"]["diff_b1"] is None and c["es_store_bytes"]["spread_S"] is None


def test_reporting_without_a_reused_arm(tmp_path):
    def drop(man, frozen, tmp):
        rows = make_rows(2000, 1, 0.0)
        write_dir(Path(man["settings"]["a"]["reporting_dir"]), rows, ["S", "sent1024s", "S-prev", "ft1024o0"])
    rep = build(*build_fixture(tmp_path, 0.0, mutate=drop, build2="none"))
    con = rep["settings"]["a"]["contrasts"]
    assert con["C2"] == {"pair": "ft1024o0 − ft512o0", "absent": True} and con["C3"] == {"absent": True}
    assert "lo" in con["C1"] and "p_holm" in con["C1"]


def test_returned_share_bounds(tmp_path):
    ok = build(*build_fixture(tmp_path / "one", 0.0, build2="none",
                              mutate=lambda m, f, t: m["reranker"]["returned_over_W"].__setitem__("sent1024s", 1.0)))
    assert "100.0 % of sent1024s" in ok["sentence"]
    with pytest.raises(R.ReportError):
        build(*build_fixture(tmp_path / "neg", 0.0, build2="none",
                             mutate=lambda m, f, t: m["reranker"]["returned_over_W"].__setitem__("S", -0.01)))


def test_version_pin_absent_and_short_sha(tmp_path):
    rep = build(*build_fixture(tmp_path / "a", 0.0, build2="none",
                               mutate=lambda m, f, t: f["versions"]["server"].pop("commit")))
    assert "version_freeze" in rep["settings"]["a"]["gate_counts"]


def test_g1b_absent_for_incomplete_s_prev_retrieval(tmp_path):
    fn = _b2_score_edit("reporting_dir", lambda sc: {**sc, "missing_by_arm": {**sc["missing_by_arm"], "S-prev": 4}})
    rep = build(*build_fixture(tmp_path, 0.0, mutate=fn, build2="none"))
    assert rep["row"] == 3 and rep["G1b"]["why"] == ["retrieval"]
    assert "Continuity with the h2h's S collection was not checked (its retrieval is incomplete)." in rep["sentence"]


def test_s_prev_live_count_must_equal_g1a(tmp_path):
    def m(man, frozen, tmp):
        frozen["reused_census"]["S-prev"] = {"qdrant": 7, "es": 7}
        man["reused_census_live"]["S-prev"] = {"qdrant": 7, "es": 7}
    rep = build(*build_fixture(tmp_path, 0.0, mutate=m, build2="none"))
    assert rep["G1b"]["why"] == ["count"] and rep["row"] == 3


def test_last_sweep_gaps(tie_report, tmp_path):
    rep, man, _, _ = tie_report
    rs = _rows_of(man)
    assert rep["settings"]["a"]["token_budget"]["2000"]["hit"]["S"] == round(float(R.budget_arm(rs, "S", 2000)["vec"].mean() * 100), 4)
    D, E = D_CASES["tie"]
    assert R.decide(gates=[], D=D, E=E, strata_failed=[], cheaper=True, eq=EQ_CASES["hb_holds_eb_fails"])["stratum_ok"] is True
    assert R.decide(gates=[], D=D, E=E, strata_failed=FAILED_STRATUM, cheaper=True, eq=None)["stratum_ok"] is False
    m = {k: 400.0 * k for k in range(5, 11)}
    assert R.budget_match(4000.0, {**m, 5: 0.5})["k_star"] == 10                  # positive below 1 is a context

    def no_sprev(man_, frozen, tmp):
        write_dir(Path(man_["settings"]["a"]["reporting_dir"]), make_rows(2000, 1, 0.0), ["S", "sent1024s", "ft1024o0", "ft512o0"])
    r2 = build(*build_fixture(tmp_path / "ns", 0.0, mutate=no_sprev, build2="none"))
    assert r2["G1b"]["why"] == ["retrieval"] and r2["row"] == 3
    r3 = build(*build_fixture(tmp_path / "nw", 0.0, mutate=lambda m_, f, t: m_["reranker"].pop("W_run"), build2="none"))
    assert r3["row"] == 9 and "Reranker window absent tokens" in r3["sentence"]


def test_e_holds_is_strict_and_feeds_agrees(tmp_path, monkeypatch):
    assert R.e_holds(iv(1.0, 0.0, 2.0)) is False and R.e_holds(iv(1.0, 1e-9, 2.0)) is True
    assert R.e_holds(iv(1.0, 0.5, 2.0)) is True
    # the replication clause receives e_holds(E) of build 1: spy on it end to end
    seen = []
    real = R.replication

    def spy(b2, D, E_holds, *a, **k):
        seen.append(E_holds)
        return real(b2, D, E_holds, *a, **k)
    monkeypatch.setattr(R, "replication", spy)
    rep = build(*build_fixture(tmp_path, 0.0))
    want = R.e_holds({"lo": rep["settings"]["a"]["E"]["lo"]})
    assert seen == [want] and want is False and rep["replication"]["agrees"] is True


# ------------------------------------------------------------------- final review round


def test_chunk_id_count_gate_is_reported_end_to_end(tmp_path):
    fn = lambda m, f, t: _edit_receipt(m, "S", "main-06", _setkey("n_chunks", 999))  # noqa: E731
    rep = build(*build_fixture(tmp_path, 0.0, mutate=fn, build2="none"))
    R.assert_public_report(rep)                                  # the gate code is not a private key
    assert rep["row"] == 9 and "GATE-NOT-EVALUABLE: chunk_id_count ×1." in rep["sentence"]


def test_k1_is_the_only_depth_inside_the_budget():
    """Fallback at l = c where S fits only its top chunk: hit @ l uses k = 1 (K_ALL starts at 1)."""
    row = arm_row([500 * k for k in range(1, 11)], 1)
    assert R.hit_at_budget(row, 600) == (1, False, False, 500.0)
    rows = []
    for i in range(300):
        rows.append({"arms": {"S": arm_row([500 * k for k in range(1, 11)], 1 + i % 3),
                              "sent1024s": arm_row([120 * k for k in range(1, 11)], 1 + i % 7)}})
    bm = R.budget_match_rows(rows)
    assert bm["form"] == "fallback" and bm["k_star"] == 5 and bm["R"] < 0.80
    eq = R.equal_context(rows, bm, ITERS, SEED)
    assert eq["form"] == "fallback" and eq["HB"] is not None
    vx = np.array([r["arms"]["sent1024s"]["5"]["primary"] for r in rows], float)
    vs = np.array([r["arms"]["S"]["1"]["primary"] for r in rows], float)
    assert eq["D_B"]["lo"] == paired_diff(vx, vs, ITERS, SEED)["lo"]
    for eq_case_row in (1, 2, 3, 4):
        D, E = D_CASES["tie"]
        res = R.decide(gates=[], D=D, E=E, strata_failed=[], cheaper=True,
                       eq={"evaluable": True, "HB": eq_case_row in (1,), "E_B": eq_case_row == 3}
                       if eq_case_row != 4 else {"evaluable": False, "HB": None, "E_B": None})
        assert res["row"] == eq_case_row


FINAL_GATES = {
    "build1_config_pin_absent": (lambda m, f, t: f["configs"]["a"].pop("decision"), "config_pin"),
    "image_commit_null_everywhere": (lambda m, f, t: [_edit_receipt(m, "S", lab, _prov("image_commit", None))
                                                      for lab in list(m["arms"]["S"]["receipts"])], "image_commit"),
    "stderr_block_absent": (lambda m, f, t: m["arms"]["S"].pop("stderr"), "stderr_missing"),
    "build1_config_not_str": (lambda m, f, t: m["settings"]["a"].__setitem__("decision_config", 7), "config_pin"),
}


@pytest.mark.parametrize("name", sorted(FINAL_GATES))
def test_final_gate_cases(tmp_path, name):
    fn, code = FINAL_GATES[name]
    rep = build(*build_fixture(tmp_path, 0.0, mutate=fn, build2="none"))
    assert rep["row"] == 9 and code in rep["settings"]["a"]["gate_counts"], (name, rep["settings"]["a"]["gate_counts"])
    if name == "stderr_block_absent":
        assert rep["settings"]["a"]["gate_counts"]["stderr_missing"] == 17


def test_addition_5_absent_when_g1b_holds():
    D, E = D_CASES["tie"]
    eq = EQ_CASES["hb_holds_eb_fails"]
    res = R.decide(gates=[], D=D, E=E, strata_failed=[], cheaper=True, eq=eq)
    adds = R.additions(res, nb_for(D, E, eq, g1b={"state": "holds", "D": iv(0.1, -0.5, 0.7)}))
    assert not any(a.startswith(("The rebuilt", "Continuity")) for a in adds)
