#!/usr/bin/env python3
"""The report script of the sent1024s head-to-head (PREREG §9 "Code needed", item 3).

    PYTHONPATH=python python3 -B report.py --manifest <private manifest.json>
        --frozen-inputs frozen-inputs.json --prereg PREREG.md --prereg-sha256 <frozen>
        --out <outside the checkout>/report.json

It reads the harness's ``score`` outputs (``per_question.jsonl`` + ``score.json``) of the
decision, reporting and build-2 configs, the decision config's ``decision.json``, the arms'
shard receipts and staged stderr, and the run-time reads named in the manifest; applies the
gates of PREREG §6, the §4.1 sequence (G → H1 with the stratum guard → E → cost check under
order B) and the §4.1 qualifier table (HB / E_B on the §3.2 contrast: depth form, the
l = c fallback, or not evaluable); prints exactly one §4.5 row with the fixed clauses, and
writes a public JSON report (aggregates only) embedding ``experiment_provenance()``.

Where each number comes from (no statistic is new here):

* every interval: ``oa_chunk_eval.stats.paired_diff`` — paired bootstrap over questions,
  10,000 resamples, seed 0, percentile 95 % (PREREG §4; the h2h's ``h2h/report.py`` and
  ``decide``), iters and seed read from ``score.json``'s ``bootstrap`` block;
* the stratum guard: ``h2h.report.strata_test`` — per stratum with n ≥ 30, the same
  bootstrap at two-sided 1 − 0.05/k, failing on point < −2.0 and upper < 0 (PREREG §4.1,
  ``h2h/rules.stratum_failures``);
* discordance: ``oa_chunk_eval.stats.discordance``; two-sided p for Holm:
  ``h2h.report.two_sided_p`` (from ``stats.p_greater``); Holm: ``stats.holm_bonferroni``;
* G1b equivalence: both bounds inside [−2.0, +2.0] (``power.py`` ``equiv_power``'s rule);
* k\\*, R, R₅, hit @ l tokens, the R band and the 5 % run-out rule: PREREG §3.2, computed
  from the harness's per-question ``ctx_tokens`` (chars/4) and ``primary`` at k = 1…10;
* the cost-saving rule: PREREG §4.4 (ranges of two builds; no interval is computed on cost).

The manifest (private, never committed) names inputs by path::

    {"settings": {"a": {"decision_dir", "reporting_dir",
                        "b2_pair_dir", "b2_s_dir", "b2_sent1024s_dir" (each only when run),
                        "decision_config", "reporting_config", "retrieval_config",
                        "b2_pair_config", "b2_s_config", "b2_sent1024s_config"},
                  "d": {...}, "b": {...}, "c": {...}},       # all four settings required
     "arms": {"S" | "sent1024s" | "S-b2" | "sent1024s-b2": {
                  "receipts": {"main-00": path, ..., "sentinel": path},
                  "stderr":   {"main-00": path, ..., "sentinel": path},
                  "sentinel_logs_json": path, "qdrant_count": int, "es_count": int,
                  "registry": {"spec_hash": str, "chunk_params": {...}}}},
              # a build-2 arm absent from "arms" was not made
     "s_prev_receipts": {"main-00": path, ..., "sentinel": path},   # the h2h's S receipts (G1a)
     "reused_census_live": {"S-prev": {"qdrant", "es"}, "ft1024o0": {...}, "ft512o0": {...}},
     "shard_files": {"main-00": path, ..., "sentinel": path},
     "reembed": {"cosines": path, "run_model_ids": {"embedding_model", "reranker_model"}},
     "reranker": {"W_run": int, "returned_over_W": {"S": share, "sent1024s": share}},  # (a), top 10
     "cost": {"S": {"1": {quantity: value}, "2": {...}}, "sent1024s": {...}}}

``frozen-inputs.json`` (public) supplies the pins: ``cost_order`` ("B"), ``hb_role``
("qualifier"), ``images.{S,sent1024s}.{commit,build}``, ``sentinel_chunks.{S,sent1024s}``,
``census.{S,sent1024s}.{n_ids,ids_sha256,includes_sentinel}``, ``g1a.n`` (767,984),
``spec.{S,sent1024s}.{spec_hash,chunk_params}``, ``shards``, ``sets``, ``frozen_request``,
``configs.<setting>.{retrieval,decision,reporting[,b2-pair,b2-s,b2-sent1024s]}`` (sha256, 15 in all),
``reused_census.{S-prev,ft1024o0,ft512o0}``, ``model_ids``, ``reembed``,
``reranker.W`` and ``versions.server.commit``.
**Absent is not passed**: a gate whose input is missing fails with its own code.
"""
from __future__ import annotations

import argparse
import itertools
import json
import sys
from collections import defaultdict
from pathlib import Path
from typing import Any

import numpy as np

HERE = Path(__file__).resolve().parent
REPO = HERE.parents[3]
_EVAL = REPO / "python" / "scripts" / "eval"
if str(_EVAL) not in sys.path:
    sys.path.insert(0, str(_EVAL))

from h2h import gates as G  # noqa: E402
from h2h.report import (  # noqa: E402
    _scan,
    assert_public,
    check_prereg,
    harness_provenance,
    out_inside_repo,
    read_json,
    read_jsonl,
    strata_test,
    two_sided_p,
)
from oa_chunk_eval.score import by_stratum, set_rows  # noqa: E402
from oa_chunk_eval.stats import discordance, holm_bonferroni, paired_diff  # noqa: E402

# ------------------------------------------------------------------- constants (PREREG)

M_NI = 2.0                       # §1.2, the margin
R_BAND = (0.80, 1.25)            # §3.2, depth form of HB when 0.80 ≤ R ≤ 1.25
K_ALL = tuple(range(1, 11))      # §1.3, scoring depths
K_STAR_RANGE = tuple(range(5, 11))  # §3.2, k* ∈ 5…10
BUDGET_PRIMARY = 2000            # §3.2, D_T reported at l = 2,000
BUDGET_CURVE = tuple(range(1000, 4001, 500))  # §3.2, descriptive curve
RUNOUT_MAX = 0.05                # §3.2, > 5 % of either arm ran out → not evaluable
HOLM_ALPHA = 0.05                # §4.3, Holm across {C1, C2} per setting
PI_UNRESOLVED = 0.15             # §4.5 fixed addition, failed H1
PI_LOW = 0.014                   # §4.5 fixed addition, passed H1
TRUNC_DIFF_PP = 1.0              # §3.3, t1 − t0 above 1 point → stated in the sentence
DECISION_SET = "clean_excl_noise"
#: §4: 10,000 resamples, seed 0; score.json's bootstrap block must say so (a gate otherwise)
BOOTSTRAP = (10_000, 0)
SETTINGS = ("a", "d", "b", "c")

S, X, SPREV, F1, F0, SB2, XB2 = "S", "sent1024s", "S-prev", "ft1024o0", "ft512o0", "S-b2", "sent1024s-b2"
DECISION_ARMS = (S, X)
REUSED = (SPREV, F1, F0)
BUILD2_OF = {S: SB2, X: XB2}
#: PREREG §2.4 / PLAN P4: the three two-arm build-2 scoring configs of setting (a)
B2_KINDS = ("b2-pair", "b2-s", "b2-sent1024s")
GNE = "GATE-NOT-EVALUABLE"
STAYS = "S stays"
CLEARED = "sent1024s is cleared to replace S"
N_MAIN_DOCS, N_SENTINEL_DOCS, N_MAIN_SHARDS = 241_930, 40, 16
SEGMENTER = "punkt-abbrev-v1"
#: §6 "Spec, on every receipt's chunking object", window_budget included for both arms
EXPECTED_CHUNKING = {
    S: {"v": 1, "method": "sentence", "chunk_size": 512, "size_tolerance": 0.25, "min_piece": 128,
        "ceiling": 640, "structure_cuts": "sections/1", "window_budget": 4080},
    X: {"v": 1, "method": "sentence", "chunk_size": 1024, "size_tolerance": 0.25, "min_piece": 256,
        "ceiling": 1280, "structure_cuts": "sections/1", "window_budget": 4080},
}
#: §4.3: the Holm family per setting is exactly {C1, C2}; C3 is descriptive
CONTRASTS = {"C1": (X, F1), "C2": (F1, F0)}
#: §4.4 cost quantities read from the manifest per arm and build
COST_KEYS = ("qdrant_points", "qdrant_disk_bytes", "es_store_bytes", "es_docs", "ingest_wall_s",
             "ingest_task_run_s", "embedding_tokens", "reranker_input_tokens")
PROVENANCE_KEYS = ("version", "commit", "dirty", "untracked", "citable", "source", "describe", "schema")


class ReportError(RuntimeError):
    pass


class RuleError(ValueError):
    pass


def log(msg: str) -> None:
    print(msg, file=sys.stderr, flush=True)


# ------------------------------------------------------------------- formatting


def fs(x: float | None, places: int = 2) -> str:
    """Signed number as the h2h's sentences print it (``h2h/rules._f`` with sign)."""
    return "n/a" if x is None else f"{x:+.{places}f}"


def ivs(iv: dict[str, Any] | None) -> str:
    if not iv or iv.get("point") is None:
        return "not computed"
    return f"{fs(iv['point'])} [{fs(iv['lo'])}, {fs(iv['hi'])}]"


def pct(x: float | None, places: int = 2) -> str:
    return "n/a" if x is None else f"{x:.{places}f} %"


def pub(d: dict[str, Any] | None) -> dict[str, Any] | None:
    """An interval for the public file: no ``_dist``, floats rounded to 4 places."""
    if d is None:
        return None
    return {k: (round(v, 4) if isinstance(v, float) else v) for k, v in d.items() if not k.startswith("_")}


def raw(d: dict[str, Any]) -> dict[str, Any]:
    return {k: v for k, v in d.items() if not k.startswith("_")}


# ------------------------------------------------------------------- per-question vectors


def hits(rows: list[dict[str, Any]], arm: str, k: int, metric: str = "primary") -> np.ndarray:
    return np.array([r["arms"][arm][str(k)][metric] for r in rows], dtype=float)


def ctx(rows: list[dict[str, Any]], arm: str, k: int) -> np.ndarray:
    return np.array([r["arms"][arm][str(k)]["ctx_tokens"] for r in rows], dtype=float)


# ------------------------------------------------------------------- §3.2 budget match


def budget_match(c: float, m: dict[int, float]) -> dict[str, Any]:
    """§3.2 from context lengths only: c = mean ctx@5 of sent1024s, m_k = mean ctx@k of S
    (k = 5…10). k* minimises |m_k − c|, a tie takes the larger k; R = c / m_k*;
    R₅ = c / m_5; the depth form of HB applies when 0.80 ≤ R ≤ 1.25, else the fallback."""
    for k in K_STAR_RANGE:
        if k not in m or m[k] is None or m[k] <= 0:
            raise RuleError(f"budget match: m_{k} missing or not positive")
    if c is None or c <= 0:
        raise RuleError("budget match: c missing or not positive")
    best = min(abs(m[k] - c) for k in K_STAR_RANGE)
    k_star = max(k for k in K_STAR_RANGE if abs(m[k] - c) == best)
    R = c / m[k_star]
    R5 = c / m[5]
    form = "depth" if R_BAND[0] <= R <= R_BAND[1] else "fallback"
    return {"c": c, "m": {str(k): m[k] for k in K_STAR_RANGE}, "k_star": k_star, "R": R, "R5": R5, "form": form}


def budget_match_rows(rows: list[dict[str, Any]]) -> dict[str, Any]:
    c = float(ctx(rows, X, 5).mean())
    m = {k: float(ctx(rows, S, k).mean()) for k in K_STAR_RANGE}
    return budget_match(c, m)


def hit_at_budget(arm_row: dict[str, Any], budget: float) -> tuple[int, bool, bool, float]:
    """§3.2 *hit @ l tokens* for one question and arm: the deepest k in 1…10 whose
    ``ctx_tokens`` at k is ≤ l; a hit if the harness's hit at that k is 1, a miss if even
    the top chunk is over l. Returns (hit, ran_out, top_over, tokens_used). ``ran_out``:
    the list of 10 ran out before l (ctx@10 < l)."""
    chosen = None
    for k in K_ALL:
        if arm_row[str(k)]["ctx_tokens"] <= budget:
            chosen = k
    ran_out = arm_row["10"]["ctx_tokens"] < budget
    if chosen is None:
        return 0, ran_out, True, 0.0
    return int(arm_row[str(chosen)]["primary"]), ran_out, False, float(arm_row[str(chosen)]["ctx_tokens"])


def budget_arm(rows: list[dict[str, Any]], arm: str, budget: float) -> dict[str, Any]:
    out = [hit_at_budget(r["arms"][arm], budget) for r in rows]
    n = len(out) or 1
    return {"vec": np.array([o[0] for o in out], dtype=float),
            "ran_out_share": sum(o[1] for o in out) / n, "top_over_share": sum(o[2] for o in out) / n,
            "mean_tokens_used": float(np.mean([o[3] for o in out])) if out else None}


def budget_contrast(rows: list[dict[str, Any]], budget: float, iters: int, seed: int) -> dict[str, Any]:
    """D_T(l) = hit@l(sent1024s) − hit@l(S), paired bootstrap; *not evaluable* when more than
    5 % of either arm's questions ran out of list before l (§3.2)."""
    a, b = budget_arm(rows, X, budget), budget_arm(rows, S, budget)
    evaluable = a["ran_out_share"] <= RUNOUT_MAX and b["ran_out_share"] <= RUNOUT_MAX
    d = paired_diff(a["vec"], b["vec"], iters, seed)
    e = paired_diff(b["vec"], a["vec"], iters, seed)
    return {"l": budget, "evaluable": evaluable, "D_T": d, "E_T": e,
            "hit": {X: float(a["vec"].mean() * 100), S: float(b["vec"].mean() * 100)},
            "ran_out_share": {X: a["ran_out_share"], S: b["ran_out_share"]},
            "top_over_share": {X: a["top_over_share"], S: b["top_over_share"]},
            "mean_tokens_used": {X: a["mean_tokens_used"], S: b["mean_tokens_used"]},
            "_vec": {X: a["vec"], S: b["vec"]}}


def equal_context(rows: list[dict[str, Any]], bm: dict[str, Any], iters: int, seed: int) -> dict[str, Any]:
    """HB and E_B on the contrast §3.2 selects. Depth form: D_B = hit@5(sent1024s) −
    hit@k*(S). Fallback: both arms at a budget of l = c (hit @ l tokens); if that budget is
    not evaluable, HB and E_B are both not evaluable. E_B = lower(S − sent1024s) > 0 on the
    same contrast, always."""
    if bm["form"] == "depth":
        vx, vs = hits(rows, X, 5), hits(rows, S, bm["k_star"])
        out = {"form": "depth", "k": bm["k_star"], "l": None, "evaluable": True, "budget": None}
    else:
        bc = budget_contrast(rows, bm["c"], iters, seed)
        out = {"form": "fallback" if bc["evaluable"] else "not_evaluable", "k": None, "l": bm["c"],
               "evaluable": bc["evaluable"], "budget": {k: v for k, v in bc.items() if not k.startswith("_")
                                                         and k not in ("D_T", "E_T")}}
        vx, vs = bc["_vec"][X], bc["_vec"][S]
    D_B = paired_diff(vx, vs, iters, seed)
    E_B = paired_diff(vs, vx, iters, seed)
    out.update(D_B=D_B, E_B_iv=E_B, _vx=vx, _vs=vs)
    if out["evaluable"]:
        out["HB"] = D_B["lo"] >= -M_NI
        out["E_B"] = E_B["lo"] > 0
    else:
        out["HB"] = None
        out["E_B"] = None
    return out


# ------------------------------------------------------------------- §4.1 sequence, §4.2 order C


def _need(iv: dict[str, Any] | None, name: str) -> dict[str, Any]:
    if not iv or any(iv.get(k) is None for k in ("point", "lo", "hi")):
        raise RuleError(f"{name}: interval incomplete")
    return iv


def e_holds(E: dict[str, Any]) -> bool:
    """E (§1.2, §4.1): lower(S − sent1024s) > 0 at hit@5; strictly above 0. One definition, used by
    the sequence and by the replication clause's *agrees* (§2.4)."""
    return E["lo"] > 0


def decide(*, gates: list[str], D: dict[str, Any] | None, E: dict[str, Any] | None,
           strata_failed: list[dict[str, Any]], cheaper: bool | None,
           eq: dict[str, Any] | None) -> dict[str, Any]:
    """PREREG §4.1 (operative: ``HB_ROLE`` = qualifier, cost order B) → exactly one §4.5 row.

    ``gates``: every §6 gate failure that voids the decision; ``D`` = sent1024s − S and
    ``E`` = S − sent1024s at hit@5; ``strata_failed`` from the guard on D; ``cheaper`` = build
    1's sent1024s stores fewer distinct chunks than S's; ``eq`` = {evaluable, HB, E_B}."""
    out: dict[str, Any] = {"gates": list(gates)}
    if gates:
        out.update(row=9, decision=GNE, H1=None, H2=None, E=None)
        return out
    _need(D, "D")
    _need(E, "E")
    pooled_ok = D["lo"] >= -M_NI
    h1 = pooled_ok and not strata_failed
    h2 = D["lo"] > 0
    e = e_holds(E)
    out.update(pooled_ok=pooled_ok, stratum_ok=not strata_failed, H1=h1, H2=h2, E=e,
               strata_failed=[dict(s) for s in strata_failed])
    if not h1:
        out.update(row=8 if pooled_ok else 7, decision=STAYS)
        return out
    if e:
        out.update(row=5, decision=STAYS)
        return out
    if cheaper is None:
        raise RuleError("the cost check needs build 1's stored chunks (a missing count must be a gate)")
    out["cheaper"] = cheaper
    if not cheaper:
        out.update(row=6, decision=STAYS)
        return out
    if eq is None:
        raise RuleError("a clearing needs the equal-context result")
    out.update(HB=eq.get("HB"), E_B=eq.get("E_B"), HB_evaluable=eq.get("evaluable"))
    if not eq.get("evaluable"):
        row = 4
    elif eq["E_B"]:
        row = 3
    elif not eq["HB"]:
        row = 2
    else:
        row = 1
    out.update(row=row, decision=CLEARED)
    return out


def gate_form(res: dict[str, Any], eq: dict[str, Any] | None) -> str:
    """§4.1 *what HB_ROLE = gate would have decided*: with HB and E_B between H1 and E, S
    stays when HB fails, when HB is not evaluable or when E_B holds; otherwise the same as
    the operative decision."""
    if res["row"] == 9:
        return GNE
    if not res["H1"]:
        return STAYS
    if eq is None or not eq.get("evaluable") or not eq.get("HB") or eq.get("E_B"):
        return STAYS
    return res["decision"]


def order_c(res: dict[str, Any], *, R5: float | None, D: dict[str, Any] | None, eq: dict[str, Any] | None) -> str:
    """§4.2's order C sequence on the same numbers: gate → GNE; H1 fails → S stays; E holds →
    S stays; R₅ < 1 → cleared; else cleared only if lower(D) > 0 and HB is evaluable and
    lower(D_B) > 0 on the contrast HB uses; else S stays."""
    if res["row"] == 9:
        return GNE
    if not res["H1"] or res["E"]:
        return STAYS
    if R5 is None:
        raise RuleError("order C needs R5")
    if R5 < 1:
        return CLEARED
    if D["lo"] > 0 and eq is not None and eq.get("evaluable") and eq["D_B"]["lo"] > 0:
        return CLEARED
    return STAYS


SHORT = {GNE: GNE, STAYS: "S stays", CLEARED: "sent1024s is cleared"}


def g1b_state(d: dict[str, Any]) -> str:
    """G1b (§6, a flag): S − S-prev at hit@5, both bounds inside [−2.0, +2.0] (``power.py``
    ``equiv_power``'s closed band) → "holds", else "flag"."""
    _need(d, "G1b")
    return "holds" if (d["lo"] >= -M_NI and d["hi"] <= M_NI) else "flag"


# ------------------------------------------------------------------- §2.4 replication clause


def replication(b2: dict[str, dict[str, Any]], D: dict[str, Any] | None, E_holds: bool | None,
                D2: dict[str, Any] | None, E2: dict[str, Any] | None,
                withheld: str | None = None) -> dict[str, Any]:
    """The four replication-clause strings of §2.4 (replicated, void, dropped, and both valid
    with the figure not computed). ``b2`` per decision arm: {"made": bool, "valid": bool,
    "reasons": [..]}. *Agrees* = (lower(D₂) ≥ −2.0) == (lower(D) ≥ −2.0) and
    (E₂ holds) == (E holds); the stratum guard is not part of it."""
    made = {a: bool(b2.get(a, {}).get("made")) for a in DECISION_ARMS}
    if not any(made.values()):
        return {"state": "dropped", "clause": "No second build was made.", "agrees": None}
    void = [a for a in DECISION_ARMS if not (made[a] and b2[a].get("valid"))]
    if void:
        reasons = []
        for a in void:
            why = "not made" if not made[a] else "; ".join(b2[a].get("reasons") or ["invalid"])
            reasons.append(f"{a}: {why}" if len(void) > 1 else why)
        arms = " and ".join(void)
        return {"state": "void", "void_arms": void,
                "clause": f"The second build is void for {arms}: {'; '.join(reasons)}; there is no replication figure.",
                "agrees": None}
    if withheld is not None or D2 is None or E2 is None:  # §2.4: both valid, the figure withheld
        return {"state": "not_computed", "agrees": None, "reason": withheld or "not computed",
                "clause": f"A second build of both arms was made; its replication figure was not computed "
                          f"({withheld or 'not computed'})."}
    _need(D2, "D2")
    _need(E2, "E2")
    agrees = ((D2["lo"] >= -M_NI) == (D["lo"] >= -M_NI)) and ((E2["lo"] > 0) == bool(E_holds))
    word = "agrees" if agrees else "does not agree"
    return {"state": "replicated", "agrees": agrees,
            "clause": f"A second build of both arms gave D₂ {ivs(D2)}; it {word} with the first."}


# ------------------------------------------------------------------- §4.4 saving rule


def saving_verdict(s_vals: list[float | None], x_vals: list[float | None], state: str) -> str:
    """sent1024s saves (or costs more) only if both its builds lie strictly on the same side
    of both of S's builds; touching ranges overlap. Void → single observation; dropped → no
    spread measured; in neither case is anything called a saving."""
    if state == "dropped":
        return "no spread measured"
    if state == "void":
        return "single observation; no saving claimed"
    if any(v is None for v in list(s_vals) + list(x_vals)) or len(s_vals) != 2 or len(x_vals) != 2:
        return "absent"
    if max(x_vals) < min(s_vals):
        return "sent1024s lower (separated from the build-to-build spread)"
    if min(x_vals) > max(s_vals):
        return "sent1024s higher (separated from the build-to-build spread)"
    return "not separated from the build-to-build spread"


# ------------------------------------------------------------------- §4.5 sentence


def _strata_detail(failed: list[dict[str, Any]], k: int) -> str:
    return "; ".join(f"{s['dim']} = {s['value']}, point {fs(s['point'])}, upper bound {fs(s['hi'])} at 1 − 0.05/{k}"
                     for s in failed)


def equal_context_clause(eq: dict[str, Any] | None, bm: dict[str, Any] | None) -> str:
    """§4.5 equal-context clause, one of three; k* and R are the computed values in all three."""
    if not eq or not bm:
        return "the equal-context comparison was not computed"
    R, k = f"{bm['R']:.2f}", bm["k_star"]
    if eq["form"] == "depth":
        return f"at equal context (S at k = {k}, context ratio {R}), sent1024s − S = {ivs(eq['D_B'])}"
    c = f"{bm['c']:,.0f}"
    if eq["form"] == "fallback":
        return (f"at equal context (both arms at a budget of {c} estimated tokens; the depth pair was not matched: at "
                f"S's closest depth k = {k} the context ratio was {R}), sent1024s − S = {ivs(eq['D_B'])}")
    ro = eq["budget"]["ran_out_share"]
    return (f"the equal-context comparison could not be made (at S's closest depth k = {k} the context ratio was {R}; "
            f"at a budget of {c} estimated tokens {pct(ro[S] * 100, 1)} of S's lists and {pct(ro[X] * 100, 1)} of "
            "sent1024s's ran out)")


def token_budget_clause(dt: dict[str, Any] | None) -> str:
    """§4.5 token-budget clause, one of two."""
    if not dt:
        return "at 2,000 estimated tokens, not computed"
    if dt["evaluable"]:
        return f"at 2,000 estimated tokens, {ivs(dt['D_T'])}"
    ro = dt["ran_out_share"]
    return (f"at 2,000 estimated tokens the comparison was not evaluable ({pct(ro[S] * 100, 1)} of S's lists and "
            f"{pct(ro[X] * 100, 1)} of sent1024s's ran out)")


def _num(x: float | None, fmt: str) -> str:
    return "not computed" if x is None else format(x, fmt)


def counts_clause(nb: dict[str, Any]) -> str:
    """§4.5 counts clause; anything missing is written *not computed* (row 9)."""
    n = nb.get("n")
    bm = nb.get("bm") or {}
    r5 = f"{bm['R5']:.2f}×" if bm.get("R5") is not None else "not computed"
    hx = pct(nb["hit_X"]) if nb.get("hit_X") is not None else "not computed"
    hs = pct(nb["hit_S"]) if nb.get("hit_S") is not None else "not computed"
    return (f"In setting (a), hit@5 was {hx} under sent1024s against {hs} under S "
            f"(n = {_num(n, ',')}); sent1024s − S = {ivs(nb.get('D'))}, discordance {_num(nb.get('pi'), '.3f')}; "
            f"sent1024s returned {r5} S's context at k = 5; {equal_context_clause(nb.get('eq'), nb.get('bm'))}; "
            f"against S at k = 10 (the nominal pair), {ivs(nb.get('D10'))}; {token_budget_clause(nb.get('DT2000'))};")


def row_body(res: dict[str, Any], nb: dict[str, Any]) -> str:
    row = res["row"]
    sup1 = ", and superior at equal depth (lower bound > 0)" if res.get("H2") else ""
    sup = ", even superior" if res.get("H2") else ""
    r5 = f"{nb['bm']['R5']:.2f}×" if row in (2, 3, 4) else ""
    not_finding = ("This is not a finding that sent1024s retrieves as well as S, and it is not evidence against "
                   "sent1024s for a reader that takes a fixed number of chunks whatever their length.")
    head = (f"sent1024s is cleared to replace S at equal depth only: it is non-inferior at 2.0 points per result "
            f"slot{sup}, S is not shown better per slot, and it stores fewer chunks")
    if row == 1:
        return (f"sent1024s is cleared to replace S: it is non-inferior at 2.0 points at equal depth and at equal "
                f"context{sup1}, S is not shown better, and it stores fewer chunks.")
    if row == 2:
        return (f"{head}; but it returns {r5} the text per query, and at equal context a loss of 2.0 points or more "
                f"is not ruled out. {not_finding}")
    if row == 3:
        tail = ", and a loss of 2.0 points or more is not ruled out" if not nb["eq"]["HB"] else ""
        return (f"{head}; but it returns {r5} the text per query, and at equal context S is measurably better "
                f"(S − sent1024s = {ivs(nb['eq']['E_B_iv'])}, lower bound > 0){tail}. {not_finding}")
    if row == 4:
        return f"{head}; it returns {r5} the text per query, and the equal-context comparison could not be made."
    if row == 5:
        return (f"S stays: sent1024s is inside the 2.0-point margin, but S is measurably better at equal depth "
                f"(S − sent1024s = {ivs(nb['E'])}, lower bound > 0).")
    if row == 6:
        why = ("sent1024s is superior at equal depth (lower bound > 0)" if res.get("H2")
               else "the retrieval steps do not separate the arms")
        return (f"S stays: {why}, but sent1024s does not store fewer chunks ({nb['N1']:,} against {nb['N0']:,}), "
                "and this study clears it only as the cheaper arm.")
    if row == 7:
        st = res.get("strata_failed") or []
        tail = f"; and it failed the stratum guard ({_strata_detail(st, nb['k_strata'])})" if st else ""
        return (f"S stays: a loss of 2.0 points or more under sent1024s is not ruled out (this is not evidence that "
                f"sent1024s is worse){tail}.")
    if row == 8:
        return (f"S stays: sent1024s is within 2.0 points of S on the pooled set but failed the stratum guard "
                f"({_strata_detail(res['strata_failed'], nb['k_strata'])}).")
    if row == 9:
        return (f"{GNE}: {gate_clause(res['gates'])}. The contrasts were computed (sent1024s − S = {ivs(nb.get('D'))}; "
                f"{equal_context_clause(nb.get('eq'), nb.get('bm'))}) and decide nothing; S stays as it is.")
    raise RuleError(f"unknown row {row}")


def gate_clause(gates: list[str]) -> str:
    counts = G.gate_counts(gates)
    return ", ".join(f"{code} ×{n}" for code, n in counts.items()) if counts else "(none listed)"


#: §4.5 addition 5, G1b absent: the reason phrases, in this order
G1B_ABSENT = {"gone": "the collection is gone", "count": "its count differs",
              "reembed": "its re-embed check failed", "retrieval": "its retrieval is incomplete"}


def additions(res: dict[str, Any], nb: dict[str, Any], determinism: list[str] | None = None) -> list[str]:
    """§4.5 fixed additions 1 to 6, in the table's order, each its own sentence. Row 9: only 5 and 6."""
    out = []
    row = res["row"]
    dt = nb.get("DT2000")
    pi = nb.get("pi")
    if row in (1, 2, 3, 4) and dt and dt["evaluable"] and dt["D_T"]["lo"] < -M_NI:                       # 1
        out.append("At today's context size (2,000 tokens) a loss of 2.0 points or more is not ruled out.")
    if row == 7 and pi is not None and pi > PI_UNRESOLVED:                                                # 2
        out.append("At this discordance the test had power below 0.65 to pass even if the arms were equal; read as "
                   "unresolved.")
    if row in (1, 2, 3, 4, 5, 6) and pi is not None and pi < PI_LOW:                                      # 3
        ov = nb.get("overlap_share_of_X")
        ov_s = pct(ov * 100, 1) if ov is not None else "not computed"
        out.append("The arms differ on fewer than 1.4 % of questions, so the pooled bound could not have fallen below "
                   f"−2.0 points; the chunk-id overlap ({ov_s}) carries the finding.")
    tr = nb.get("returned_over_W") or {}
    if (row in range(1, 9) and tr.get(X) is not None and tr.get(S) is not None
            and (tr[X] - tr[S]) * 100 > TRUNC_DIFF_PP):                                                 # 4
        out.append(f"The reranker window cuts {pct(tr[X] * 100, 1)} of sent1024s's and {pct(tr[S] * 100, 1)} of S's "
                   "returned passages, a difference of more than 1 percentage point; the reranked result compares the "
                   "chunkings together with that truncation.")
    g1b = nb.get("G1b") or {}
    if g1b.get("state") == "flag":                                                                       # 5
        out.append(f"The rebuilt S differs from the h2h's S by {ivs(g1b['D'])}.")
    elif g1b.get("state") == "absent":
        why = " / ".join(G1B_ABSENT[r] for r in G1B_ABSENT if r in (g1b.get("why") or [])) or G1B_ABSENT["gone"]
        out.append(f"Continuity with the h2h's S collection was not checked ({why}).")
    out += list(determinism or [])                                                                       # 6
    return out


def closing(nb: dict[str, Any], z1: str, z2: str, rep: dict[str, Any]) -> str:
    W = nb.get("W")
    w_s = f"{W:,}" if isinstance(W, int) else "absent"
    tr = nb.get("returned_over_W")
    if tr and tr.get(X) is not None and tr.get(S) is not None:
        trunc = (f"Reranker window {w_s} tokens; {pct(tr[X] * 100, 1)} of sent1024s and {pct(tr[S] * 100, 1)} of S "
                 "returned passages exceed it.")
    else:  # §3.3: "If it cannot be computed, the sentence says absent"
        trunc = f"Reranker window {w_s} tokens; the share of returned passages that exceed it is absent."
    if nb.get("N1") is not None and nb.get("N0"):
        p = (nb["N1"] / nb["N0"] - 1) * 100
        stored = f"Stored chunks: {nb['N1']:,} against {nb['N0']:,} ({fs(p, 1)} %)."
    else:
        stored = "Stored chunks: absent."
    return (f"{trunc} {stored} All questions are short quotes inside one section; long or cross-section answers were "
            f"not tested. Had the equal-context test been a gate, the decision would be {SHORT[z1]}; under cost order C "
            f"it would be {SHORT[z2]}. {rep['clause']}")


def sentence(res: dict[str, Any], nb: dict[str, Any], z1: str, z2: str, rep: dict[str, Any],
             determinism: list[str]) -> str:
    """§4.5 order: counts clause; the row's sentence; fixed additions 1-6; the closing clause."""
    parts = [counts_clause(nb), row_body(res, nb)] + additions(res, nb, determinism) + [closing(nb, z1, z2, rep)]
    return " ".join(parts)


# ------------------------------------------------------------------- gates on files


def check_receipts(receipts: dict[str, dict[str, Any]], arm: str, spec: str, frozen: dict[str, Any],
                   tag: str | None = None) -> tuple[list[str], dict[str, Any]]:
    """§6 Collections, Spec, Segmenter and image, on one arm-build's 17 receipts (adapted
    from ``h2h/gates.check_receipt`` / ``check_arm_receipts`` with this study's chunking
    object, ``window_budget`` included, and both arms on Punkt)."""
    w = tag or arm
    bad: list[str] = []
    img = (frozen.get("images") or {}).get(spec) or {}
    want_commit, want_build = img.get("commit"), img.get("build")
    want_sent = (frozen.get("sentinel_chunks") or {}).get(spec)
    main = {k: v for k, v in receipts.items() if k != "sentinel"}
    if len(main) != N_MAIN_SHARDS:
        bad.append(f"[receipts] {w}: {len(main)} main-shard receipts, expected {N_MAIN_SHARDS}")
    if "sentinel" not in receipts:
        bad.append(f"[receipts] {w}: no sentinel receipt")
    for label, r in receipts.items():
        x = f"{w}/{label}"
        if r.get("status") != "completed":
            bad.append(f"[receipt_status] {x}: status {r.get('status')!r}")
        if r.get("n_docs_failed") is None:
            bad.append(f"[docs_failed] {x}: n_docs_failed missing (absent)")
        elif r.get("n_docs_failed") != 0:
            bad.append(f"[docs_failed] {x}: n_docs_failed {r.get('n_docs_failed')}")
        if r.get("error"):
            bad.append(f"[receipt_error] {x}: error recorded")
        ch = r.get("chunking")
        if not isinstance(ch, dict):
            bad.append(f"[chunking] {x}: no chunking object on the receipt")
        else:
            for k, v in EXPECTED_CHUNKING[spec].items():
                if k not in ch:
                    bad.append(f"[chunking] {x}: chunking.{k} missing")
                elif ch[k] != v:
                    bad.append(f"[chunking] {x}: chunking.{k} = {ch[k]!r}, expected {v!r}")
        prov = r.get("provenance") or {}
        if prov.get("segmenter_version") != SEGMENTER:
            bad.append(f"[segmenter] {x}: segmenter_version {prov.get('segmenter_version')!r}, expected {SEGMENTER!r}")
        commit = prov.get("image_commit")
        if not commit:
            bad.append(f"[image_commit] {x}: image_commit is null")
        elif not want_commit:
            bad.append(f"[image_commit] {x}: no pinned image commit (absent)")
        elif commit != want_commit:
            bad.append(f"[image_commit] {x}: image_commit {commit[:12]} != pinned {want_commit[:12]}")
        if want_build is None:
            bad.append(f"[image_build] {x}: no pinned build (absent)")
        elif str(prov.get("image_build")) != str(want_build):
            bad.append(f"[image_build] {x}: image_build {prov.get('image_build')!r}, expected {want_build!r}")
        ids = r.get("chunk_ids")
        if not isinstance(ids, list):
            bad.append(f"[chunk_id_count] {x}: receipt carries no chunk_ids list")
        elif len(set(ids)) != r.get("n_chunks"):
            bad.append(f"[chunk_id_count] {x}: n_chunks {r.get('n_chunks')} != distinct chunk_ids {len(set(ids))}")
    n_main_docs = sum(int(r.get("n_docs") or 0) for r in main.values())
    if n_main_docs != N_MAIN_DOCS:
        bad.append(f"[docs] {w}: {n_main_docs:,} main documents, expected {N_MAIN_DOCS:,}")
    sent = receipts.get("sentinel") or {}
    if sent and sent.get("n_docs") != N_SENTINEL_DOCS:
        bad.append(f"[docs] {w}: sentinel n_docs {sent.get('n_docs')}, expected {N_SENTINEL_DOCS}")
    if want_sent is None:
        bad.append(f"[sentinel_chunks] {w}: no pinned sentinel chunk count (absent)")
    elif sent and sent.get("n_chunks") != want_sent:
        bad.append(f"[sentinel_chunks] {w}: sentinel n_chunks {sent.get('n_chunks')}, pinned {want_sent}")
    commits = {(r.get("provenance") or {}).get("image_commit") for r in receipts.values()}
    if len(commits) != 1:
        bad.append(f"[image_commit] {w}: {len(commits)} distinct image_commit values")
    def _ids(r: dict[str, Any]) -> list[Any]:
        v = r.get("chunk_ids")
        return v if isinstance(v, list) else []
    ids_all = {i for r in receipts.values() for i in _ids(r)}
    ids_main = {i for k, r in receipts.items() if k != "sentinel" for i in _ids(r)}
    return bad, {"n_receipts": len(receipts), "n_docs_main": n_main_docs, "sentinel_n_chunks": sent.get("n_chunks"),
                 "distinct_chunk_ids": len(ids_all), "_ids": ids_all, "_ids_main": ids_main}


def check_stderr(spec: dict[str, Any], labels: list[str], w: str) -> tuple[list[str], dict[str, Any]]:
    """§6: every ingest task's staged stderr holds zero 'NLTK Punkt is unavailable' lines; the
    sentinel task's file and the logs endpoint agree (``h2h/gates.check_stderr`` rules)."""
    bad: list[str] = []
    paths = spec.get("stderr") or {}
    counts: dict[str, int | None] = {}
    for label in labels:
        p = paths.get(label)
        if not p:
            bad.append(f"[stderr_missing] {w}/{label}: worker stderr not captured")
            counts[label] = None
            continue
        try:
            n = G.punkt_lines(Path(p).read_text(encoding="utf-8", errors="replace"))
        except OSError:
            bad.append(f"[stderr_missing] {w}/{label}: staged stderr file missing")
            counts[label] = None
            continue
        counts[label] = n
        if n:
            bad.append(f"[stderr_lines] {w}/{label}: {n} warning line(s) (expected 0)")
    if spec.get("sentinel_logs_json"):
        try:
            data = read_json(spec["sentinel_logs_json"])
            body = data.get("data") or data if isinstance(data, dict) else None
            tail = body.get("stderr") if isinstance(body, dict) else None
            readable = isinstance(body, dict)
        except (OSError, ValueError):
            readable, tail = False, None
        if not readable:
            bad.append(f"[stderr_agree] {w}: logs-endpoint capture missing or unreadable (absent)")
        elif not isinstance(tail, str):
            bad.append(f"[stderr_agree] {w}: logs endpoint capture has no stderr")
        elif len(tail.encode("utf-8")) >= G.GOWE_TAIL_BYTES:
            bad.append(f"[stderr_tail] {w}: logs endpoint tail at the 256 KB limit")
        elif G.punkt_lines(tail) != counts.get("sentinel"):
            bad.append(f"[stderr_agree] {w}: sentinel warning lines differ between the staged file and the logs endpoint")
    else:
        bad.append(f"[stderr_agree] {w}: no logs-endpoint capture of the sentinel task (absent)")
    return bad, {"warning_lines": counts}


def check_registry(spec_name: str, got: dict[str, Any] | None, frozen: dict[str, Any], w: str) -> list[str]:
    want = (frozen.get("spec") or {}).get(spec_name) or {}
    if not want.get("spec_hash") or want.get("chunk_params") is None:
        return [f"[registry] {w}: no pinned spec_hash / chunk_params (absent)"]
    if not got:
        return [f"[registry] {w}: registry entry not read (absent)"]
    bad = []
    if got.get("spec_hash") != want["spec_hash"]:
        bad.append(f"[registry] {w}: spec_hash {got.get('spec_hash')!r} != pinned {want['spec_hash']!r}")
    if got.get("chunk_params") != want["chunk_params"]:
        bad.append(f"[registry] {w}: chunk_params differ from the pin")
    return bad


def check_census_set(ids_all: set[str], ids_main: set[str], spec_name: str, frozen: dict[str, Any], w: str) -> list[str]:
    """§6: the set of distinct chunk ids of build 1 equals the set the offline census produced
    for that spec (compared by the sha256 of the sorted set, ``h2h/gates.ids_sha256``)."""
    c = (frozen.get("census") or {}).get(spec_name) or {}
    if not c.get("ids_sha256") or c.get("n_ids") is None:
        return [f"[census_ids] {w}: no pinned census id set (absent)"]
    ids = ids_all if c.get("includes_sentinel", True) else ids_main
    bad = []
    if len(ids) != int(c["n_ids"]):
        bad.append(f"[census_ids] {w}: {len(ids):,} distinct ids, census {int(c['n_ids']):,}")
    if G.ids_sha256(ids) != c["ids_sha256"]:
        bad.append(f"[census_ids] {w}: id set differs from the census set")
    return bad


def arm_build_checks(name: str, spec_name: str, spec: dict[str, Any] | None, frozen: dict[str, Any]) -> tuple[list[str], dict[str, Any]]:
    """Receipts, stderr, registry, store counts and census set of one arm-build."""
    if not spec:
        return [f"[arm_missing] {name}: not run (no receipts in the manifest)"], {"absent": True, "_ids": set(), "_ids_main": set()}
    receipts: dict[str, dict[str, Any]] = {}
    unreadable: list[str] = []
    for label, p in (spec.get("receipts") or {}).items():
        try:
            r = read_json(p)
        except (OSError, ValueError):
            r = None
        if isinstance(r, dict):
            receipts[label] = r
        else:
            unreadable.append(f"[receipts] {name}/{label}: receipt file missing, unreadable or not an object (absent)")
    bad, info = check_receipts(receipts, name, spec_name, frozen)
    bad = unreadable + bad
    info["complete"] = (not unreadable and len(receipts) == N_MAIN_SHARDS + 1
                        and all(isinstance(r.get("chunk_ids"), list) for r in receipts.values()))
    sb, sinfo = check_stderr(spec, sorted(set(receipts) | {f"main-{i:02d}" for i in range(N_MAIN_SHARDS)} | {"sentinel"}), name)
    bad += sb
    info["stderr"] = sinfo
    bad += check_registry(spec_name, spec.get("registry"), frozen, name)
    bad += G.check_store_counts(name, info["distinct_chunk_ids"] if receipts else None,
                                spec.get("qdrant_count"), spec.get("es_count"))
    info["qdrant"], info["es"] = spec.get("qdrant_count"), spec.get("es_count")
    return bad, info


def id_overlap(a: set[str], b: set[str], na: str, nb_: str) -> dict[str, Any]:
    inter = len(a & b)
    return {f"n_{na}": len(a), f"n_{nb_}": len(b), "shared": inter,
            f"share_of_{na}": round(inter / len(a), 6) if a else None,
            f"share_of_{nb_}": round(inter / len(b), 6) if b else None}


def check_decision_json(dec: dict[str, Any] | None, D: dict[str, Any], n: int) -> tuple[list[str], dict[str, Any]]:
    """§6 cross-check: ``decision.json`` (S as baseline) ``arms.sent1024s.{point, lo, hi}``
    equals D to 4 decimals, decided by the frozen rule on the decision set. Its pass/fail and
    winner are reported and decide nothing."""
    if not dec:
        return ["[cross_check] decision.json absent"], {}
    bad = []
    if dec.get("forced_unchecked"):
        bad.append("[decision_json] decide ran with --force-unchecked")
    if dec.get("tie_break") != "paired_ladder" or dec.get("stratum_correction") != "bonferroni":
        bad.append("[decision_json] decide did not run the frozen tie_break / stratum_correction")
    inputs = dec.get("inputs") or {}
    if inputs.get("set") != DECISION_SET or inputs.get("n") != n:
        bad.append(f"[decision_json] decided on {inputs.get('set')!r} n = {inputs.get('n')}, expected {DECISION_SET} n = {n}")
    if dec.get("baseline") not in (None, S):
        bad.append(f"[decision_json] baseline {dec.get('baseline')!r}, expected S")
    arm = (dec.get("arms") or {}).get(X) or {}
    want = {k: round(float(D[k]), 4) for k in ("point", "lo", "hi")}
    got = {k: arm.get(k) for k in ("point", "lo", "hi")}
    match = all(got[k] is not None and abs(float(got[k]) - want[k]) < 5e-5 for k in want)
    if not match:
        bad.append(f"[cross_check] decision.json sent1024s {got} != D {want}")
    return bad, {"d_match": match, "harness_winner": dec.get("winner"),
                 "harness_pass": {a: r.get("pass") for a, r in (dec.get("arms") or {}).items()},
                 "note": "the harness's class and ctx@5 rules are not this study's; reported, decide nothing"}


def config_pins(setting: str, spec: dict[str, Any], frozen: dict[str, Any],
                kinds: tuple[str, ...] = ("retrieval", "decision", "reporting")) -> list[str]:
    """§9: the configs the run used are the pinned ones. Called with the build-1 kinds for the
    gates and with each build-2 kind separately: a build-2 config that differs from its pin
    voids that build-2 arm only (§2.4), it is never a gate."""
    pins = (frozen.get("configs") or {}).get(setting) or {}
    bad = []
    for kind in kinds:
        path = spec.get(f"{kind.replace('-', '_')}_config")
        if not path:
            bad.append(f"[config_pin] ({setting}) no {kind} config in the manifest (absent)")
            continue
        want = pins.get(kind)
        if not want:
            bad.append(f"[config_pin] ({setting}) no pinned sha256 for the {kind} config (absent)")
            continue
        try:
            got = G.sha256_file(path) if isinstance(path, str) and Path(path).is_file() else None
        except OSError:
            got = None
        if got is None:
            bad.append(f"[config_pin] ({setting}) {kind} config path is not a readable file (absent)")
        elif got != want:
            bad.append(f"[config_pin] ({setting}) {kind} config differs from the pin")
    return bad


def load_dir(d: str | Path, arms: tuple[str, ...], optional: tuple[str, ...] = ()) -> dict[str, Any]:
    d = Path(d)
    score = read_json(d / "score.json")
    rows = read_jsonl(d / "per_question.jsonl")
    present = list(score.get("arms") or [])
    missing = [a for a in arms if a not in present]
    if missing:
        raise ReportError(f"{d.name}: arms missing from score.json: {missing}")
    extra = [a for a in present if a not in arms + optional]
    if extra:
        raise ReportError(f"{d.name}: unexpected arms in score.json: {extra}")
    if score.get("primary_set") != DECISION_SET:
        raise ReportError(f"{d.name}: primary set {score.get('primary_set')!r}, not {DECISION_SET}")
    dec = read_json(d / "decision.json") if (d / "decision.json").exists() else None
    return {"score": score, "rows": rows, "decision": dec, "arms": tuple(a for a in arms + optional if a in present)}


def _tag(setting: str, msgs: list[str]) -> list[str]:
    out = []
    for m in msgs:
        head, _, rest = m.partition("] ")
        out.append(f"{head}] ({setting}) {rest}" if rest else f"({setting}) {m}")
    return out


# ------------------------------------------------------------------- per setting


def analyse_setting(setting: str, dec: dict[str, Any], rep: dict[str, Any], frozen: dict[str, Any],
                    api: dict[str, Any] | None, run_gates: list[str], run_arm_gates: dict[str, list[str]],
                    cheaper: bool | None) -> dict[str, Any]:
    # §6: a failed row is a gate scoped to its arm and setting, so arm gates are per setting
    arm_gates: dict[str, list[str]] = {k: list(v) for k, v in run_arm_gates.items()}
    score = dec["score"]
    iters, seed = int(score["bootstrap"]["iters"]), int(score["bootstrap"]["seed"])
    rows = dec["rows"]
    rs = set_rows(rows, DECISION_SET)
    sens_name = score.get("sensitivity_set") or "clean"
    rs_sens = set_rows(rows, sens_name)
    if not rs:
        raise ReportError(f"({setting}) the decision set is empty")
    # §3.2 / §6: k*, R and R5 first, from context lengths only, before any hit is compared
    bm = budget_match_rows(rs)
    out: dict[str, Any] = {"setting": setting, "budget_match": {k: (round(v, 4) if isinstance(v, float) else v)
                                                                for k, v in bm.items() if k != "m"},
                           "budget_match_m": {k: round(v, 2) for k, v in bm["m"].items()},
                           "n_decision": len(rs), "n_sensitivity": len(rs_sens),
                           "bootstrap": {"iters": iters, "seed": seed},
                           "tokenizer": score.get("tokenizer"), "tokens_estimated": score.get("tokens_estimated")}
    gates: list[str] = list(run_gates)
    if (iters, seed) != tuple(BOOTSTRAP):
        gates.append(f"[bootstrap] ({setting}) score.json bootstrap iters {iters}, seed {seed}; PREREG §4 fixes "
                     f"{BOOTSTRAP[0]:,} and {BOOTSTRAP[1]}")
    # setting-level gates on the decision rows
    n_all = int((frozen.get("sets") or {}).get("all_rows") or 0)
    if not n_all:
        gates.append(f"[rows] ({setting}) frozen-inputs has no sets.all_rows (absent)")
    gates += _tag(setting, G.check_sets([r["question_id"] for r in rs], [r["question_id"] for r in rs_sens],
                                        frozen.get("sets") or {}))
    rb, rinfo = G.check_retrieval(score, DECISION_ARMS, n_all)
    gates += _tag(setting, [m for _, m in rb])
    rb5, rinfo5 = G.check_retrieval(rep["score"], rep["arms"], n_all)
    for arm, m in rb5:
        if arm in DECISION_ARMS or arm is None:
            gates += _tag(f"{setting}, reporting", [m])
        else:
            arm_gates.setdefault(arm, []).extend(_tag(f"{setting}, reporting", [m]))
    gates += _tag(setting, G.check_request_fields(api, (frozen.get("frozen_request") or {}).get(setting)))
    out["server_versions"] = {"decision": rinfo["server_versions"], "reporting": rinfo5["server_versions"]}
    # the decision contrasts
    v5 = {a: hits(rs, a, 5) for a in DECISION_ARMS}
    D = paired_diff(v5[X], v5[S], iters, seed)
    E = paired_diff(v5[S], v5[X], iters, seed)
    D10 = paired_diff(v5[X], hits(rs, S, 10), iters, seed)
    pi = discordance(v5[X], v5[S])
    if pi is None:
        raise ReportError(f"({setting}) discordance of the decision set not computable")
    strata = strata_test(rs, X, S, iters, seed)
    eq = equal_context(rs, bm, iters, seed)
    dts = {l_: budget_contrast(rs, l_, iters, seed) for l_ in sorted(set(BUDGET_CURVE) | {BUDGET_PRIMARY})}
    dt2000 = dts[BUDGET_PRIMARY]
    xc, xg = check_decision_json(dec["decision"], D, len(rs))
    gates += _tag(setting, xc)
    out["cross_check"] = xg
    # a missing build-1 chunk count is already a run-level gate ([cost]), so ``cheaper`` is
    # None only when the sequence stops at G
    res = decide(gates=sorted(set(gates)), D=raw(D), E=raw(E), strata_failed=strata["_failed_raw"],
                 cheaper=cheaper, eq=eq)
    out["gates"] = sorted(set(res["gates"]))
    out["gate_counts"] = G.gate_counts(out["gates"])
    z1, z2 = gate_form(res, eq), order_c(res, R5=bm["R5"], D=raw(D), eq=eq)
    hit = {a: float(v5[a].mean() * 100) for a in DECISION_ARMS}
    out.update(hit5={a: round(h, 4) for a, h in hit.items()}, D=pub(D), E=pub(E), D10=pub(D10),
               discordance=round(pi, 6), H1=res.get("H1"), H2=res.get("H2"), E_holds=res.get("E"),
               stratum_guard={k: v for k, v in strata.items() if not k.startswith("_")},
               equal_context={"form": eq["form"], "k": eq["k"], "l": (round(eq["l"], 2) if eq["l"] else None),
                              "D_B": pub(eq["D_B"]), "E_B_interval": pub(eq["E_B_iv"]), "HB": eq["HB"],
                              "E_B": eq["E_B"], "budget": _pub_budget(eq["budget"])},
               token_budget={str(l_): _pub_dt(d) for l_, d in dts.items()},
               sequence={"row": res["row"], "decision": res["decision"], "gate_form": z1, "order_C": z2,
                         "cheaper": res.get("cheaper")})
    # per-stratum D_B (reported, not tested; §3.2) and section-type cells of D (§3.1)
    def db_fn(g: list[dict[str, Any]]) -> dict[str, Any]:
        if eq["form"] == "depth":
            return pub(paired_diff(hits(g, X, 5), hits(g, S, eq["k"]), iters, seed))
        return pub(paired_diff(budget_arm(g, X, eq["l"])["vec"], budget_arm(g, S, eq["l"])["vec"], iters, seed))
    out["strata_D_B"] = by_stratum(rs, ["journal_family", "length_band"], db_fn)
    out["section_type_D"] = by_stratum(rs, ["section_type"],
                                       lambda g: pub(paired_diff(hits(g, X, 5), hits(g, S, 5), iters, seed)))
    vs = {a: hits(rs_sens, a, 5) for a in DECISION_ARMS}
    out["sensitivity"] = {"set": sens_name, "n": len(rs_sens), "label": "SENSITIVITY: noise subset included; not the decision",
                          "D": pub(paired_diff(vs[X], vs[S], iters, seed))}
    out["descriptive"] = {
        "hit1": {a: round(float(hits(rs, a, 1).mean() * 100), 4) for a in DECISION_ARMS},
        "hit10": {a: round(float(hits(rs, a, 10).mean() * 100), 4) for a in DECISION_ARMS},
        "strict5": {a: round(float(hits(rs, a, 5, "strict").mean() * 100), 4) for a in DECISION_ARMS},
        "ctx5": {a: round(float(ctx(rs, a, 5).mean()), 2) for a in DECISION_ARMS},
        "ctx10": {a: round(float(ctx(rs, a, 10).mean()), 2) for a in DECISION_ARMS}}
    # the reporting rows: G1b (a), C1, C2, C3 (§4.3)
    rs5 = set_rows(rep["rows"], DECISION_SET)
    out["n_reporting"] = len(rs5)
    v5r = {a: hits(rs5, a, 5) for a in rep["arms"]}
    out["reporting_hit5"] = {a: round(float(v.mean() * 100), 4) for a, v in v5r.items()}
    out["reporting_discordance5"] = {f"{x}|{y}": (None if (dd := discordance(v5r[x], v5r[y])) is None else round(dd, 6))
                                     for x, y in itertools.combinations(rep["arms"], 2)}
    pv: dict[str, float] = {}
    con: dict[str, Any] = {}
    for c, (x, y) in CONTRASTS.items():
        if x not in v5r or y not in v5r:
            con[c] = {"pair": f"{x} − {y}", "absent": True}
            continue
        d = paired_diff(v5r[x], v5r[y], iters, seed)
        con[c] = {"pair": f"{x} − {y}", **pub(d), "p_two_sided": round(two_sided_p(d["_dist"]), 6)}
        voided = sorted(set(arm_gates.get(x, []) + arm_gates.get(y, [])))
        if voided:
            con[c]["voided_by"] = voided
        else:
            pv[c] = two_sided_p(d["_dist"])
    if all(a in v5r for a in (X, S, F1, F0)):
        d3 = paired_diff(v5r[X] - v5r[S], v5r[F1] - v5r[F0], iters, seed)
        con["C3"] = {"pair": "(sent1024s − S) − (ft1024o0 − ft512o0)", **pub(d3), "descriptive": True}
        v3 = sorted(set(arm_gates.get(F1, []) + arm_gates.get(F0, [])))
        if v3:
            con["C3"]["voided_by"] = v3
    else:
        con["C3"] = {"absent": True}
    # §4.3: the Holm family per setting is exactly {C1, C2} (what remains of it when a reused arm
    # is missing or gated); C3, D, D_B, D_10 and D_T are reported unadjusted
    if pv:
        for c, (adj, rej) in holm_bonferroni(pv, alpha=HOLM_ALPHA).items():
            con.setdefault(c, {})
            con[c].update(p_holm=round(adj, 6), holm_sig=bool(rej))
    out["contrasts"] = con
    out["arm_gates"] = {k: sorted(set(v)) for k, v in arm_gates.items() if v}
    out["_internal"] = {"res": res, "eq": eq, "bm": bm, "D": raw(D), "E": raw(E), "D10": raw(D10), "pi": pi,
                        "hit": hit, "dt2000": dt2000, "k_strata": strata["k"], "z1": z1, "z2": z2, "v5r": v5r,
                        "iters": iters, "seed": seed, "rs": rs}
    return out


def _pub_budget(b: dict[str, Any] | None) -> dict[str, Any] | None:
    if b is None:
        return None
    return json.loads(json.dumps(b, default=float), parse_float=lambda s: round(float(s), 6))


def _pub_dt(d: dict[str, Any]) -> dict[str, Any]:
    return {"l": d["l"], "evaluable": d["evaluable"], "D_T": pub(d["D_T"]),
            "hit": {a: round(v, 4) for a, v in d["hit"].items()},
            "ran_out_share": {a: round(v, 6) for a, v in d["ran_out_share"].items()},
            "top_over_share": {a: round(v, 6) for a, v in d["top_over_share"].items()},
            "mean_tokens_used": {a: (round(v, 2) if v is not None else None) for a, v in d["mean_tokens_used"].items()}}


# ------------------------------------------------------------------- run-level


def build2_state(man: dict[str, Any], frozen: dict[str, Any],
                 b1_ids: dict[str, set[str]]) -> tuple[dict[str, dict[str, Any]], list[str], dict[str, Any]]:
    """§2.4 per decision arm: made, and **valid by the ingest checks alone** (receipts, stderr,
    registry and store counts as build 1's; determinism). Retrieval and scoring never touch
    validity: they withhold a figure (see :func:`b2_score_output`). Every read is guarded:
    anything unreadable voids that build-2 arm and nothing else. Also returns §4.5 addition 6
    for each arm whose complete receipts do not reproduce build 1's ids."""
    arms = man.get("arms") or {}
    state: dict[str, dict[str, Any]] = {}
    det_lines: list[str] = []
    info: dict[str, Any] = {}
    for a in DECISION_ARMS:
        name = BUILD2_OF[a]
        spec = arms.get(name)
        if not spec:
            state[a] = {"made": False, "valid": False, "reasons": ["not made"]}
            continue
        try:
            bad, binfo = arm_build_checks(name, a, spec, frozen)
        except Exception as exc:  # noqa: BLE001 - build 2 can void its arm, never block the report
            bad, binfo = [f"[unreadable] {name}: {type(exc).__name__}"], {"_ids": set(), "complete": False}
        reasons = sorted({b.split("]")[0].lstrip("[") for b in bad})
        ids2, ids1 = binfo["_ids"], b1_ids.get(a) or set()
        det: bool | None = ids2 == ids1 and bool(ids1)
        if not binfo.get("complete"):
            det = None  # receipts incomplete: the determinism check cannot be made (void for "receipts")
        elif not det:
            reasons.append("determinism")
            det_lines.append(f"The second build of {a} did not reproduce the first's chunk ids ({len(ids2):,} against "
                             f"{len(ids1):,}, {len(ids2 & ids1):,} shared).")
        state[a] = {"made": True, "valid": not reasons, "reasons": reasons, "deterministic": det}
        info[name] = {"checks_failed": sorted(set(bad)), "distinct_chunk_ids": len(ids2), "deterministic": det,
                      "complete": bool(binfo.get("complete"))}
    return state, det_lines, info


def b2_score_output(sa: dict[str, Any], frozen: dict[str, Any], kind: str, arms_: tuple[str, str],
                    server_version: str | None = None) -> tuple[list[dict[str, Any]] | None, str | None]:
    """One build-2 scoring config's decision-set rows, or the reason its figure is withheld
    (§2.4: a retrieval or scoring problem withholds that config's figure and nothing else; it
    never raises). Withheld unless: the config is the pinned one; the score output reads; its
    ``missing_by_arm`` is present and 0 for both arms; it has no refusal and no request
    mismatch; its rows come from the run's one server version; the decision-set question ids
    are exactly the frozen decision set (``sets.decision`` n and sha256, no duplicate); and
    every hit at k = 5 is 0 or 1."""
    dec = (frozen.get("sets") or {}).get("decision") or {}
    try:
        if config_pins("a", sa, frozen, (kind,)):
            return None, f"the {kind} config is not the pinned one"
        d = sa.get(f"{kind.replace('-', '_')}_dir")
        if not isinstance(d, str) or not d or not Path(d, "score.json").is_file():
            return None, f"{kind} was not scored"
        out = load_dir(d, arms_)
        score = out["score"]
        miss = score.get("missing_by_arm")
        rs = set_rows(out["rows"], DECISION_SET)
        qids = [r["question_id"] for r in rs]
        vals = [r["arms"][a]["5"]["primary"] for r in rs for a in arms_]
    except Exception:  # noqa: BLE001 - wrong type, missing key, bad path, malformed file: withheld, never a raise
        return None, f"the {kind} score output is unreadable"
    if not isinstance(miss, dict) or any(miss.get(a) for a in arms_) or not rs:
        return None, "retrieval incomplete"
    if any(v is None or v not in (0, 1) for v in vals):  # a None hit would print "+nan"
        return None, f"the {kind} score output is unreadable"
    if score.get("refusals") or any((score.get(k) or {}).get(a) for k in ("request_mismatch_by_arm",)
                                    for a in arms_):
        return None, f"the {kind} scores were refused or fetched with another request"
    versions = score.get("server_versions") or {}
    if server_version is not None and any(versions.get(a) != [server_version] for a in arms_):
        return None, f"the {kind} rows come from another server version"
    if len(qids) != len(set(qids)):
        return None, f"the {kind} question set is not the decision set"
    if dec.get("n") is None or len(qids) < int(dec["n"]):
        return None, "retrieval incomplete"
    if len(qids) != int(dec["n"]) or G.ids_sha256(qids) != dec.get("sha256"):
        return None, f"the {kind} question set is not the decision set"
    return rs, None


def cost_table(man: dict[str, Any], stored: dict[str, dict[str, int | None]], b2state: str,
               per_setting_ctx: dict[str, Any]) -> dict[str, Any]:
    """§4.4: per arm and build, ratio sent1024s/S and difference on build 1 and build 2, the
    between-build spread per arm and the saving verdict (§4.4 rule)."""
    cost = man.get("cost") or {}
    table: dict[str, Any] = {}

    def val(arm: str, build: str, key: str) -> float | None:
        if key == "stored_chunks":
            return stored.get(arm, {}).get(build)
        if key == "raw_vector_bytes":
            p = val(arm, build, "qdrant_points")
            return p * 4096 * 4 if p is not None else None
        v = ((cost.get(arm) or {}).get(build) or {}).get(key)
        return float(v) if isinstance(v, (int, float)) else None

    for key in ("stored_chunks",) + COST_KEYS[:2] + ("raw_vector_bytes",) + COST_KEYS[2:]:
        row: dict[str, Any] = {}
        for b in ("1", "2"):
            s, x = val(S, b, key), val(X, b, key)
            row[f"S_b{b}"], row[f"sent1024s_b{b}"] = s, x
            row[f"ratio_b{b}"] = round(x / s, 6) if s and x is not None else None
            row[f"diff_b{b}"] = (x - s) if s is not None and x is not None else None
        for a in DECISION_ARMS:
            v1, v2 = row[f"{a}_b1"], row[f"{a}_b2"]
            row[f"spread_{a}"] = abs(v1 - v2) if v1 is not None and v2 is not None else None
        row["verdict"] = saving_verdict([row["S_b1"], row["S_b2"]], [row["sent1024s_b1"], row["sent1024s_b2"]], b2state)
        table[key] = row
    table["context_per_query"] = per_setting_ctx
    table["retrieval_latency"] = "absent (not recorded by the frozen harness)"
    return table


def build_report(man: dict[str, Any], frozen: dict[str, Any], prereg: dict[str, Any],
                 provenance: dict[str, Any] | None) -> dict[str, Any]:
    if frozen.get("cost_order") != "B":
        raise ReportError(f"frozen-inputs cost_order {frozen.get('cost_order')!r} is not B (PREREG §4.2): refusing")
    if frozen.get("hb_role") != "qualifier":
        raise ReportError(f"frozen-inputs hb_role {frozen.get('hb_role')!r} is not 'qualifier' (PREREG §1.2): refusing")
    run_gates: list[str] = []
    arm_gates: dict[str, list[str]] = defaultdict(list)
    files: dict[str, Any] = {}
    arms = man.get("arms") or {}
    # build 1 of both decision arms
    b1_ids: dict[str, set[str]] = {}
    stored: dict[str, dict[str, int | None]] = {S: {}, X: {}}
    for a in DECISION_ARMS:
        bad, info = arm_build_checks(a, a, arms.get(a), frozen)
        run_gates += bad
        if not info.get("absent"):
            run_gates += check_census_set(info["_ids"], info["_ids_main"], a, frozen, a)
        b1_ids[a] = info["_ids"]
        stored[a]["1"] = len(info["_ids"]) if not info.get("absent") else None
        files.setdefault("arms", {})[a] = {k: v for k, v in info.items() if not k.startswith("_")}
    # G1a: the rebuilt S has the h2h's S chunk ids, 767,984 of 767,984
    g1a_n = (frozen.get("g1a") or {}).get("n")
    prev = man.get("s_prev_receipts") or {}
    if not prev:
        run_gates.append("[G1a] the h2h's S receipts not in the manifest (absent)")
        files["G1a"] = None
    else:
        prev_ids = {i for p in prev.values() for i in (read_json(p).get("chunk_ids") or [])}
        ok = prev_ids == b1_ids.get(S) and g1a_n is not None and len(prev_ids) == int(g1a_n)
        if not ok:
            run_gates.append(f"[G1a] rebuilt S ids {len(b1_ids.get(S) or ()):,} vs the h2h's S {len(prev_ids):,} "
                             f"(shared {len(prev_ids & (b1_ids.get(S) or set())):,}; pinned {g1a_n})")
        files["G1a"] = {"holds": ok, "n_h2h_S": len(prev_ids), "n_rebuilt_S": len(b1_ids.get(S) or ())}
    files["chunk_id_overlap"] = id_overlap(b1_ids[X], b1_ids[S], X, S) if b1_ids[X] and b1_ids[S] else None
    # reused arms' census
    live = man.get("reused_census_live") or {}
    fz_census = frozen.get("reused_census") or {}
    for a in REUSED:
        cb = G.check_reused_census(a, fz_census.get(a), live.get(a))
        arm_gates[a] += cb
    if g1a_n is not None and (live.get(SPREV) or {}).get("qdrant") not in (None, int(g1a_n)):
        arm_gates[SPREV].append(f"[census] S-prev live {live[SPREV]['qdrant']:,} != {int(g1a_n):,}")
    files["reused_census"] = {"frozen": {a: fz_census.get(a) for a in REUSED}, "live": {a: live.get(a) for a in REUSED}}
    # same input, models, provenance, reranker window
    shard_files = man.get("shard_files") or {}
    run_gates += G.check_shard_hashes(frozen.get("shards") or {}, {k: G.sha256_file(p) for k, p in shard_files.items()})
    re_ = man.get("reembed") or {}
    run_gates += G.check_model_ids(frozen.get("model_ids") or {}, re_.get("run_model_ids") or {})
    reembed_bad: list[str] = []
    fr = frozen.get("reembed") or {}
    if fr.get("cosine_threshold") is None or fr.get("n") is None:
        run_gates.append("[reembed] no pinned re-embed n / cosine threshold (absent)")
    elif re_.get("cosines"):
        reembed_bad, files["reembed"] = G.check_reembed(read_json(re_["cosines"]), float(fr["cosine_threshold"]),
                                                        int(fr["n"]), fr.get("ids_sha256"))
    else:
        reembed_bad = ["[reembed] S-prev re-embed cosines absent"]
    run_gates += G.check_provenance(provenance)
    rr = man.get("reranker") or {}
    for arm_, share in (rr.get("returned_over_W") or {}).items():
        if share is not None and not (isinstance(share, (int, float)) and 0.0 <= float(share) <= 1.0):
            raise ReportError(f"manifest reranker.returned_over_W.{arm_} = {share!r} is not a share in [0, 1]")
    W_freeze = (frozen.get("reranker") or {}).get("W")
    if W_freeze is None or rr.get("W_run") is None:
        run_gates.append(f"[reranker_window] W at the freeze {W_freeze!r}, at the run {rr.get('W_run')!r} (absent)")
    elif int(rr["W_run"]) != int(W_freeze):
        run_gates.append(f"[reranker_window] W at the run {rr['W_run']} != W at the freeze {W_freeze}")
    # load the four settings
    settings = man.get("settings") or {}
    loaded: dict[str, tuple[dict[str, Any], dict[str, Any], dict[str, Any] | None]] = {}
    for s in SETTINGS:
        spec = settings.get(s)
        if not spec:
            run_gates.append(f"[settings_missing] ({s}) setting not in the manifest")
            continue
        run_gates += config_pins(s, spec, frozen)
        dc = spec.get("decision_config")
        try:  # a bad path is already a config_pin gate; here it only means "no api block" (request gate: absent)
            api = read_json(dc).get("api") if isinstance(dc, str) and Path(dc).is_file() else None
        except (OSError, ValueError, AttributeError):
            api = None
        loaded[s] = (load_dir(spec["decision_dir"], DECISION_ARMS),
                     load_dir(spec["reporting_dir"], DECISION_ARMS, REUSED), api)
    if "a" not in loaded:
        raise ReportError("setting (a) is required (the decision)")
    versions = {f"{s}/dec": d["score"].get("server_versions") or {} for s, (d, _, _) in loaded.items()}
    versions.update({f"{s}/rep": r["score"].get("server_versions") or {} for s, (_, r, _) in loaded.items()})
    vb, one_version = G.check_one_version(versions)
    run_gates += vb
    want_sha = ((frozen.get("versions") or {}).get("server") or {}).get("commit")
    got_sha = one_version.split("+", 1)[-1] if one_version else ""
    if one_version and (not want_sha or len(got_sha) < 7 or not want_sha.startswith(got_sha)):
        run_gates.append(f"[version_freeze] server {one_version} is not the freeze statement's version (or none pinned)")
    # cost check, order B (§4.2): build 1's distinct chunk counts
    N1, N0 = stored[X].get("1"), stored[S].get("1")
    cheaper = (N1 < N0) if (N1 is not None and N0 is not None) else None
    if cheaper is None:
        run_gates.append("[cost] build 1's stored chunks not computable (absent)")
    per: dict[str, Any] = {}
    for s, (d, r, api) in loaded.items():
        per[s] = analyse_setting(s, d, r, frozen, api, list(run_gates), arm_gates, cheaper)
    a = per["a"]
    ai = a.pop("_internal")
    for s in per:
        per[s].pop("_internal", None)
    # G1b (flag) in (a): S − S-prev at hit@5, both bounds inside ±2.0; absent when S-prev is
    # gone, its census is wrong or its re-embed check failed
    g1b: dict[str, Any]
    a_gates = a.get("arm_gates") or {}
    sp_gates = a_gates.get(SPREV, [])
    why: list[str] = []
    if not (live.get(SPREV) or {}).get("qdrant"):
        why.append("gone")
    elif any(g.startswith("[census]") for g in sp_gates):
        why.append("count")
    if reembed_bad:
        why.append("reembed")
    if SPREV not in ai["v5r"] and "gone" not in why or any("reporting)" in g for g in sp_gates):
        why.append("retrieval")
    if why:
        g1b = {"state": "absent", "why": why, "reasons": sorted(set(sp_gates + reembed_bad)) or why}
    else:
        d = paired_diff(ai["v5r"][S], ai["v5r"][SPREV], ai["iters"], ai["seed"])
        g1b = {"state": g1b_state(d), "D": raw(d)}
    a["G1b"] = {"state": g1b["state"], "D": pub(g1b.get("D")), "reasons": g1b.get("reasons"), "why": g1b.get("why")}
    # build 2 (§2.4): validity by the ingest checks alone; each b2-* scoring config gives one figure,
    # which a retrieval or scoring problem withholds. Nothing here can void or block the decision.
    sa = settings["a"]
    b2, det_lines, b2info = build2_state(man, frozen, b1_ids)
    withheld: dict[str, str] = {}
    b2_disc: dict[str, float] = {}
    for x, kind in ((S, "b2-s"), (X, "b2-sent1024s")):
        if not b2[x]["valid"]:
            continue
        rs2, why = b2_score_output(sa, frozen, kind, (x, BUILD2_OF[x]), one_version)
        if why:
            withheld[f"discordance_{x}"] = why
        else:
            b2_disc[x] = round(float(discordance(hits(rs2, x, 5), hits(rs2, BUILD2_OF[x], 5))), 6)
    D2 = E2 = None
    d2_why = None
    if all(b2[x]["valid"] for x in DECISION_ARMS):
        rs2, d2_why = b2_score_output(sa, frozen, "b2-pair", (SB2, XB2), one_version)
        if d2_why:
            withheld["D2"] = d2_why
        else:
            vx2, vs2 = hits(rs2, XB2, 5), hits(rs2, SB2, 5)
            D2 = raw(paired_diff(vx2, vs2, ai["iters"], ai["seed"]))
            E2 = raw(paired_diff(vs2, vx2, ai["iters"], ai["seed"]))
    repl = replication(b2, ai["D"], e_holds(ai["E"]), D2, E2, d2_why)
    for x in DECISION_ARMS:
        if b2[x]["made"] and b2info[BUILD2_OF[x]]["complete"]:
            stored[x]["2"] = b2info[BUILD2_OF[x]]["distinct_chunk_ids"]
    # §4.4 cost wording follows ingest validity: both valid → spreads; any made-but-void or not-made arm
    # beside a made one → single observation; none made → no spread
    made = [b2[x]["made"] for x in DECISION_ARMS]
    b2state = ("dropped" if not any(made) else
               "replicated" if all(b2[x]["valid"] for x in DECISION_ARMS) else "void")
    # the sentence
    nb = {"n": a["n_decision"], "hit_X": ai["hit"][X], "hit_S": ai["hit"][S], "D": ai["D"], "E": ai["E"],
          "pi": ai["pi"], "bm": ai["bm"], "eq": ai["eq"], "D10": ai["D10"], "DT2000": ai["dt2000"],
          "k_strata": ai["k_strata"], "N1": N1, "N0": N0, "W": int(rr["W_run"]) if rr.get("W_run") is not None else None,
          "returned_over_W": rr.get("returned_over_W"),
          "overlap_share_of_X": (files["chunk_id_overlap"] or {}).get(f"share_of_{X}"), "G1b": g1b}
    res = ai["res"]
    text = sentence(res, nb, ai["z1"], ai["z2"], repl, det_lines)
    per_ctx = {s: {"ctx5": p["descriptive"]["ctx5"], "ctx10": p["descriptive"]["ctx10"]} for s, p in per.items()}
    disagreements = [s for s, p in per.items() if s != "a" and p["sequence"]["decision"] != a["sequence"]["decision"]]
    return {"schema": "sent1024s-h2h-report/1", "prereg": prereg, "cost_order": "B", "hb_role": "qualifier",
            "server_version": one_version, "decision": res["decision"], "row": res["row"],
            "gate_form_decision": ai["z1"], "order_C_decision": ai["z2"], "sentence": text,
            "replication": dict(repl), "build2": {"per_arm": b2, "checks": b2info, "cost_state": b2state,
                                                  "discordance_b1_vs_b2": b2_disc, "withheld": withheld,
                                                  "D2": pub(D2), "E2": pub(E2)},
            "determinism_lines": det_lines, "G1b": a["G1b"],
            "returned_over_W": rr.get("returned_over_W"), "W": nb["W"],
            "cost": cost_table(man, stored, b2state, per_ctx),
            "secondary_settings_disagreeing_with_a": disagreements,
            "settings": per, "files": files, "arm_gates": {k: sorted(set(v)) for k, v in arm_gates.items() if v},
            "harness_provenance": provenance}


def assert_public_report(rep: dict[str, Any]) -> None:
    """``h2h.report.assert_public`` on everything; the §4.5 sentence alone is exempt from its
    1,500-character cap (this study's sentence carries more fixed clauses) but is scanned
    for hosts and paths the same way."""
    body = {k: v for k, v in rep.items() if k != "sentence"}
    assert_public(body)
    _scan(rep["sentence"], "$.sentence")


def main(argv: list[str] | None = None) -> int:
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--manifest", required=True)
    ap.add_argument("--frozen-inputs", required=True)
    ap.add_argument("--prereg", required=True)
    ap.add_argument("--prereg-sha256", required=True)
    ap.add_argument("--repo", help="the checkout to record provenance for (default: this file's repo)")
    ap.add_argument("--out", required=True, help="the public report JSON (aggregates only)")
    args = ap.parse_args(argv)
    prereg = check_prereg(args.prereg, args.prereg_sha256)
    repo = args.repo or REPO
    if out_inside_repo(args.out, repo):
        log("report: WARNING: --out is inside the checkout; a rerun with it uncommitted fails the provenance gate")
    rep = build_report(read_json(args.manifest), read_json(args.frozen_inputs), prereg, harness_provenance(repo))
    assert_public_report(rep)
    Path(args.out).parent.mkdir(parents=True, exist_ok=True)
    Path(args.out).write_text(json.dumps(rep, indent=1, sort_keys=True, ensure_ascii=False) + "\n", encoding="utf-8")
    print(rep["sentence"])
    log(f"report: wrote {args.out}; row {rep['row']}: {rep['decision']}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
