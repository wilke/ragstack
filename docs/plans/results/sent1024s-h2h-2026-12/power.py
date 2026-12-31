#!/usr/bin/env python3
"""Planning power for the sent1024s head-to-head (PREREG.md §5). Standard library only,
deterministic (closed-form normal approximation; nothing is simulated).

    python3 -I -B power.py [--out power.json]

Adapted from ``../adopted-spec-h2h-2026-11/power.py`` (that file is frozen record and is
not edited). Same model: a paired binary outcome per question on the decision set,
n = 2,035. With discordance pi (the share of questions on which the two compared outcomes
differ) and true difference d (as a proportion), the paired mean difference D in hit
points has SE(D) = 100*sqrt((pi - d^2)/n). A test on the paired-bootstrap lower bound at
two-sided 95 % is approximated by D - z*SE with z = 1.96:

* non-inferiority at the margin M = 2.0 passes when D - z*SE >= -M,
  power = Phi((d*100 + M)/SE - z);
* superiority passes when D - z*SE > 0, power = Phi(d*100/SE - z);
* equivalence at M (G1b, a flag and not a gate) holds when both bounds are inside [-M, +M].

What differs from the template:

* The discordance of this study's contrast (sent1024s vs S) has no committed proxy: the
  only 1,024-vs-512 pair measured so far (ft1024o0 vs ft512o0) has its k = 5 discordance
  in a private score file, not in a committed artifact. The tables therefore span a range
  of pi, and the committed discordances of the neighbouring pairs are read from the two
  artifacts below and printed as reference points, each with its path and key.
* Two more tests: HB, the budget-matched non-inferiority test (hit@5 of sent1024s against
  hit@k* of S), and G1b, the continuity flag (the rebuilt S against the earlier S).
* A joint table: the chance that sent1024s is cleared when the budget-matched test is a
  gate (option A) and when it only qualifies the sentence (option B). D and D_B are
  computed on the same questions and are strongly dependent, so the joint probability
  is given as Frechet bounds, not as a product.

The script reads two committed artifacts for the reference values only (no private file,
no network) and records their sha256, so ``power.json`` is a function of this file and
those two files.
"""
from __future__ import annotations

import argparse
import hashlib
import json
import math
import sys
from pathlib import Path

HERE = Path(__file__).resolve().parent
H2H = "docs/plans/results/adopted-spec-h2h-2026-11/artifacts/h2h-report.json"
OA = "docs/plans/results/oa-chunking-eval-2026-10/artifacts/oa-eval-aggregates.json"
REPO = HERE.parents[3]

N = 2035
M = 2.0
Z = 1.959964
Z_POWER = {"0.80": 0.841621, "0.90": 1.281552}
#: the planning value for the discordance of sent1024s vs S at k = 5, setting (a), and the
#: range the tables span (PREREG §5 says why no single committed proxy exists)
PI_PLAN = 0.10
PI_RANGE = (0.05, 0.08, 0.10, 0.12, 0.15, 0.20)


def phi(x: float) -> float:
    return 0.5 * (1 + math.erf(x / math.sqrt(2)))


def se(pi: float, d_pts: float, n: int = N) -> float:
    d = d_pts / 100
    return 100 * math.sqrt(max(pi - d * d, 1e-12) / n)


def feasible(pi: float, d_pts: float) -> bool:
    """Two outcomes cannot differ by more than their discordance: |d| <= pi."""
    return abs(d_pts) / 100 <= pi + 1e-12


def ni_power(pi: float, d_pts: float, margin: float = M, z: float = Z, n: int = N) -> float | None:
    if not feasible(pi, d_pts):
        return None
    return phi((d_pts + margin) / se(pi, d_pts, n) - z)


def sup_power(pi: float, d_pts: float, z: float = Z, n: int = N) -> float | None:
    if not feasible(pi, d_pts):
        return None
    return phi(d_pts / se(pi, d_pts, n) - z)


def equiv_power(pi: float, d_pts: float, margin: float = M, z: float = Z, n: int = N) -> float | None:
    """Both bounds inside [-M, +M] (normal approximation, the two events' overlap)."""
    if not feasible(pi, d_pts):
        return None
    s = se(pi, d_pts, n)
    return max(0.0, phi((margin - d_pts) / s - z) + phi((d_pts + margin) / s - z) - 1.0)


def half_width(pi: float, z: float = Z, n: int = N) -> float:
    return z * se(pi, 0.0, n)


def mde(pi: float, power: str, z: float = Z, n: int = N) -> float:
    """Minimal superiority detectable with the given power (points)."""
    return (z + Z_POWER[power]) * se(pi, 0.0, n)


def _r(x: float | None, nd: int = 3) -> float | None:
    return None if x is None else round(x, nd)


def _key(pi: float) -> str:
    return f"{pi:.2f}" if pi >= 0.01 else f"{pi:.3f}"


def _load(rel: str) -> tuple[dict, str]:
    raw = (REPO / rel).read_bytes()
    return json.loads(raw), hashlib.sha256(raw).hexdigest()


def references() -> dict:
    """Every earlier number PREREG §5 quotes, read from its committed artifact."""
    h2h, h2h_sha = _load(H2H)
    oa, oa_sha = _load(OA)
    a = h2h["settings"]["a"]
    desc = a["descriptive"]
    arms = oa["settings"]["a"]["arms"]
    size = oa["contrasts"]["ph_C_a_size_ft1024o0_minus_ft512o0"]
    s5, s10 = desc["hit5"]["S"], desc["hit10"]["S"]
    f1024_5, f512_10 = arms["ft1024o0"]["hit@5"], arms["ft512o0"]["hit@10"]
    return {
        "sources": {H2H: {"sha256": h2h_sha}, OA: {"sha256": oa_sha}},
        "n_decision": {"value": a["n_decision"], "source": H2H, "key": "settings.a.n_decision"},
        "questions_per_point": round(a["n_decision"] / 100, 2),
        "S_hit5": {"value": s5, "source": H2H, "key": "settings.a.descriptive.hit5.S"},
        "S_hit10": {"value": s10, "source": H2H, "key": "settings.a.descriptive.hit10.S"},
        "S_hit10_minus_hit5": {
            "value": round(s10 - s5, 2), "derived_from": ["S_hit10", "S_hit5"],
            "questions": round((s10 - s5) / 100 * a["n_decision"]),
            "reading": ("what ranks 6-10 add under S; if sent1024s only equals S at k = 5, the "
                        "budget-matched difference against S at k = 10 is minus this value")},
        "S_ctx5_chars_over_4": {"value": desc["ctx5"]["S"], "source": H2H,
                                "key": "settings.a.descriptive.ctx5.S"},
        "discordance5": {
            "S|ft512o64s": {"value": desc["discordance5"]["S|ft512o64s"], "source": H2H,
                            "key": "settings.a.descriptive.discordance5.S|ft512o64s"},
            "S|sent512s": {"value": desc["discordance5"]["S|sent512s"], "source": H2H,
                           "key": "settings.a.descriptive.discordance5.S|sent512s"},
            "S-regex|S": {"value": desc["discordance5"]["S-regex|S"], "source": H2H,
                          "key": "settings.a.descriptive.discordance5.S-regex|S"},
            "S|ft512o64": {"value": desc["discordance5"]["S|ft512o64"], "source": H2H,
                           "key": "settings.a.descriptive.discordance5.S|ft512o64"},
            "ft512o64s|ft512o64": {"value": desc["discordance5"]["ft512o64s|ft512o64"], "source": H2H,
                                   "key": "settings.a.descriptive.discordance5.ft512o64s|ft512o64"},
            "noise run, ft512o0|ft512o64 (n = 300)": {
                "value": oa["noise_run"]["settings"]["a"]["discordance"], "source": OA,
                "key": "noise_run.settings.a.discordance"},
        },
        "fixed_token_prior": {
            "status": "exploratory (the OA eval's post hoc family); fixed-token chunks, no section cuts",
            "ft1024o0_minus_ft512o0_hit5": {
                "point": size["point"], "lo": size["lo"], "hi": size["hi"], "n": size["n"],
                "source": OA, "key": "contrasts.ph_C_a_size_ft1024o0_minus_ft512o0"},
            "implied_discordance_ft1024o0_vs_ft512o0": {
                "value": round(N * ((size["hi"] - size["lo"]) / 2 / (100 * Z)) ** 2 + (size["point"] / 100) ** 2, 3),
                "how": ("back-derived from the committed interval: pi = n*(half-width/(100*z))^2 + d^2; an "
                        "approximation (the interval is a bootstrap percentile interval, printed to 2 decimals), "
                        "not the measured discordance"),
                "derived_from": ["ft1024o0_minus_ft512o0_hit5"]},
            "ft1024o0_hit5": {"value": f1024_5, "source": OA, "key": "settings.a.arms.ft1024o0.hit@5"},
            "ft512o0_hit5": {"value": arms["ft512o0"]["hit@5"], "source": OA,
                             "key": "settings.a.arms.ft512o0.hit@5"},
            "ft512o0_hit10": {"value": f512_10, "source": OA, "key": "settings.a.arms.ft512o0.hit@10"},
            "ft1024o0_hit5_minus_ft512o0_hit10": {
                "value": round(f1024_5 - f512_10, 2),
                "derived_from": ["ft1024o0_hit5", "ft512o0_hit10"],
                "reading": "the budget-matched difference of the fixed-token pair (point only; no interval exists)"},
            "ctx_tokens5_ratio_ft1024o0_over_ft512o0": {
                "value": round(arms["ft1024o0"]["ctx_tokens@5"] / arms["ft512o0"]["ctx_tokens@5"], 3),
                "source": OA,
                "key": "settings.a.arms.ft1024o0.ctx_tokens@5 / settings.a.arms.ft512o0.ctx_tokens@5"},
        },
        "missing": ("the k = 5 discordance of ft1024o0 vs ft512o0 (the closest earlier pair) and the "
                    "discordance of any hit@5-vs-hit@10 pair are in private score files only; neither is "
                    "in a committed artifact. The fixed-token pair's discordance is back-derived from its "
                    "committed interval (fixed_token_prior.implied_discordance_ft1024o0_vs_ft512o0); the "
                    "hit@5-vs-hit@k* discordance has no estimate at all"),
    }


def joint(gap: float) -> dict:
    """Chance of clearing sent1024s under the two roles of the budget-matched test.

    Assumes k* = 10, so true D_B = true D - gap (gap = hit@10 - hit@5 of S), and the same
    discordance for both contrasts. Option A (the gate form, not operative; also the chance
    that a clearing is unqualified) clears on H1 and HB and not E; option B (the operative
    rule) on H1 and not E. Frechet bounds for the joint event; P(E) is subtracted from the
    lower bound. E_B, the reverse test on D_B, is left out of option A: it can hold together
    with HB only when the whole interval of D_B lies in [-2, 0), and its effect on these
    figures is negligible. The cost check is taken as passed.
    """
    out = []
    for pi in (0.05, 0.10, 0.15, 0.20):
        for d in (0.0, 1.0, 2.0, 3.0, 4.0):
            h1, hb, e = ni_power(pi, d), ni_power(pi, d - gap), sup_power(pi, -d)
            if h1 is None or hb is None or e is None:
                out.append({"pi": pi, "true_D": d, "true_D_B": round(d - gap, 2), "feasible": False})
                continue
            out.append({
                "pi": pi, "true_D": d, "true_D_B": round(d - gap, 2), "feasible": True,
                "P_H1": _r(h1), "P_HB": _r(hb), "P_E": _r(e),
                "P_clear_option_A": [_r(max(0.0, h1 + hb - 1 - e)), _r(min(h1, hb))],
                "P_clear_option_B": [_r(max(0.0, h1 - e)), _r(h1)],
            })
    need = {}
    for pi in PI_RANGE:
        pass_at = -M + half_width(pi)
        p80 = -M + (Z + Z_POWER["0.80"]) * se(pi, 0.0)
        need[_key(pi)] = {
            "D_B_point_needed_to_pass": round(pass_at, 2),
            "D_needed_at_equal_depth_if_k_star_10": round(pass_at + gap, 2),
            "true_D_for_HB_power_0.80_if_k_star_10": round(p80 + gap, 2),
        }
    return {"assumptions": ("k* = 10 and the h2h's gap between hit@10 and hit@5 of S; the same discordance "
                            "for D and D_B; a smaller k* gives a smaller gap, which is not in a committed "
                            "artifact (only k = 1, 5, 10 were scored)"),
            "gap_points": gap, "bounds": "Frechet [lower, upper]; D and D_B are dependent",
            "rows": out, "what_HB_needs": need}


def pooled_bound_worst(pi: float, share_against: float = 1.0, z: float = Z, n: int = N) -> float:
    """Lower bound of D when a share of the discordant questions goes against the challenger."""
    d = -(2 * share_against - 1) * pi
    return d * 100 - z * 100 * math.sqrt(max(pi - d * d, 0.0) / n)


def low_discordance() -> dict:
    """When the pooled non-inferiority bound cannot fail, and what it takes to fail it at 0.02."""
    lo, hi = 0.0, 0.05
    for _ in range(60):
        mid = (lo + hi) / 2
        lo, hi = (mid, hi) if pooled_bound_worst(mid) >= -M else (lo, mid)
    a, b = 0.5, 1.0
    for _ in range(60):
        mid = (a + b) / 2
        a, b = (mid, b) if pooled_bound_worst(0.02, mid) >= -M else (a, mid)
    return {"pooled_bound_cannot_fail_below_pi": round(lo, 4),
            "how": ("largest pi at which the lower bound stays >= -M even if every discordant question goes "
                    "against the challenger; normal approximation; the stratum guard is a separate condition"),
            "at_pi_0.02_fails_only_if_share_of_discordant_against_challenger_at_least": round(a, 2),
            "discordant_questions_at_pi_0.02": round(0.02 * N)}


def tables() -> dict:
    ref = references()
    gap = ref["S_hit10_minus_hit5"]["value"]
    ni_d = (-2.0, -1.5, -1.0, -0.5, 0.0, 0.5, 1.0)
    sup_d = (0.0, 1.0, 1.5, 2.0, 2.5, 3.0)
    hb_d = (round(-gap, 2), -2.0, -1.0, 0.0, 1.0)
    rows = []
    for pi in PI_RANGE:
        rows.append({"test": "H1: non-inferiority at 2.0, sent1024s - S, hit@5", "pi": pi,
                     "powers": {f"{d:+.1f}": _r(ni_power(pi, d)) for d in ni_d}})
    for pi in (0.05, 0.10, 0.15, 0.20):
        rows.append({"test": "H2 / E: superiority (lower bound > 0), either direction", "pi": pi,
                     "powers": {f"{d:+.1f}": _r(sup_power(pi, d)) for d in sup_d}})
    for pi in PI_RANGE:
        rows.append({"test": "HB: non-inferiority at 2.0, hit@5(sent1024s) - hit@k*(S)", "pi": pi,
                     "powers": {f"{d:+.2f}": _r(ni_power(pi, d)) for d in hb_d}})
    for pi in (0.005, 0.02):
        rows.append({"test": "G1b: equivalence at 2.0, S - S-prev (continuity flag, not a gate)", "pi": pi,
                     "powers": {f"{d:+.1f}": _r(equiv_power(pi, d)) for d in (-1.0, -0.5, 0.0, 0.5, 1.0)}})
    return {
        "schema": "sent1024s-h2h-power/1",
        "method": "normal approximation, paired binary; SE = 100*sqrt((pi - d^2)/n)",
        "n": N, "margin": M, "z": Z,
        "pi_planning_value": PI_PLAN,
        "pi_range": list(PI_RANGE),
        "references": ref,
        "half_width_95": {_key(pi): round(half_width(pi), 2) for pi in (0.005, 0.02, *PI_RANGE)},
        "power": rows,
        "minimal_detectable_superiority": {
            _key(pi): {p: round(mde(pi, p), 2) for p in ("0.80", "0.90")} for pi in PI_RANGE},
        "largest_true_loss_with_ni_power_0.80": {
            _key(pi): round(-(M - (Z + Z_POWER["0.80"]) * se(pi, 0.0)), 2) for pi in PI_RANGE},
        "joint_clearing": joint(gap),
        "low_discordance": low_discordance(),
        "infeasible_cells": "null where |d|/100 > pi: two outcomes cannot differ by more than their discordance",
        "note_hb": ("the first HB column is the case where sent1024s only equals S at k = 5: the true "
                    "budget-matched difference is then minus (hit@10 - hit@5 of S), and HB fails by design"),
    }


def render(t: dict) -> str:
    out = ["half-width of the 95% paired CI at n = 2,035 (points), by discordance pi"]
    out += [f"  pi {k}: {v:.2f}" for k, v in t["half_width_95"].items()]
    for r in t["power"]:
        out.append(f"\n{r['test']}, pi {r['pi']}: " + "  ".join(
            f"d{d} " + ("infeasible" if p is None else f"{p:.2f}") for d, p in r["powers"].items()))
    out.append("\nminimal detectable superiority (power 0.80 / 0.90)")
    out += [f"  pi {k}: {v['0.80']:.2f} / {v['0.90']:.2f}" for k, v in t["minimal_detectable_superiority"].items()]
    out.append("\nlargest true loss at which non-inferiority still has power 0.80")
    out += [f"  pi {k}: {v:+.2f}" for k, v in t["largest_true_loss_with_ni_power_0.80"].items()]
    out.append("\nchance of clearing sent1024s, [lower, upper]: option A (HB gates) / option B (HB qualifies)")
    for r in t["joint_clearing"]["rows"]:
        if r["feasible"]:
            out.append(f"  pi {r['pi']} true D {r['true_D']:+.1f} (D_B {r['true_D_B']:+.2f}): "
                       f"A {r['P_clear_option_A']}  B {r['P_clear_option_B']}")
    out.append("what HB needs (point D_B to pass / D at equal depth if k* = 10 / true D for power 0.80)")
    for k, v in t["joint_clearing"]["what_HB_needs"].items():
        out.append(f"  pi {k}: {v['D_B_point_needed_to_pass']:+.2f} / {v['D_needed_at_equal_depth_if_k_star_10']:+.2f}"
                   f" / {v['true_D_for_HB_power_0.80_if_k_star_10']:+.2f}")
    ref = t["references"]
    out.append(f"\nS hit@10 - hit@5 = {ref['S_hit10_minus_hit5']['value']:.2f} points "
               f"({ref['S_hit10_minus_hit5']['questions']} questions)")
    out.append("fixed-token prior, ft1024o0 hit@5 - ft512o0 hit@10 = "
               f"{ref['fixed_token_prior']['ft1024o0_hit5_minus_ft512o0_hit10']['value']:+.2f} points")
    return "\n".join(out)


def main(argv: list[str] | None = None) -> int:
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--out", default=None, help="write power.json here")
    args = ap.parse_args(argv)
    t = tables()
    print(render(t))
    if args.out:
        with open(args.out, "w", encoding="utf-8") as f:
            json.dump(t, f, indent=1)
            f.write("\n")
    return 0


if __name__ == "__main__":
    sys.exit(main())
