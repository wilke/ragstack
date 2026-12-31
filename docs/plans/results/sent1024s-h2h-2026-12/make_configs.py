#!/usr/bin/env python3
"""Per-setting harness configs of the sent1024s head-to-head (PREREG §2.4, §9; PLAN P4),
derived key by key from the adopted-spec head-to-head's frozen decision configs.

    make_configs.py --h2h a=<h2h a/decision.config.json> d=... b=... c=...
        --h2h-config-diff <../adopted-spec-h2h-2026-11/config-diff.json>
        --out-root <run root> --config-dir <private configs dir> [--public-diff config-diff.json]

Per setting it writes ``<config-dir>/<setting>/``:

* ``retrieval.config.json`` — every arm retrieved in that setting: S and sent1024s (build 1),
  S-prev, ft1024o0, ft512o0; in setting (a) also the two build-2 arms (PREREG §2.4: they
  are listed beside the others so all arms are interleaved per question; a dropped or void
  build-2 arm is left out at run time with ``retrieve --arm``, never by editing this file);
* ``decision.config.json`` — S and sent1024s, build 1 (score + decide; decide is the §6
  cross-check of D only);
* ``reporting.config.json`` — build 1 and the reused arms S-prev, ft1024o0, ft512o0 (score only);
* setting (a) only, the three two-arm build-2 scoring configs of PREREG §2.4 (``score`` has no
  arm selection and keeps only questions with a usable row in every arm, so each is simply not
  run when one of its arms is void or was not made; there is no four-arm build-2 config):
  ``b2-pair.config.json`` (S build 2, sent1024s build 2: D₂ and E on build 2),
  ``b2-s.config.json`` (S build 1, S build 2) and ``b2-sent1024s.config.json`` (sent1024s build 1,
  sent1024s build 2): each arm's between-build discordance.

15 configs in all (PLAN P4).

Everything is copied from the h2h decision config of the same setting except:

* ``arms`` — S (the baseline in every config that holds it: ``decide``'s difference is
  sent1024s − S, the §6 cross-check; in a build-2 config without S the first arm is the
  baseline), its collection id ``oa-eval-s-r2``; sent1024s ``oa-eval-sent1024s``;
  S-prev = the h2h config's S collection id (read, never typed); ft1024o0 and ft512o0 = the
  Addendum C collection ids and cost classes recorded in the h2h's public ``config-diff.json``
  (read, never typed); S-b2 ``oa-eval-s-r3`` and sent1024s-b2 ``oa-eval-sent1024s-r2``.
  No ``cost_rank`` (decide's ladder order is not used by this study: cost order B is
  applied by ``report.py`` from build 1's receipts, PREREG §4.2);
* ``out_dir`` — ``<out-root>/out-<kind>-<setting>``;
* ``score.ks`` — 1…10 (PREREG §1.3: HB and the token-budget metric need every depth);
* ``_comment`` / ``_derived_from`` (ignored by the loader; the source config's sha256).

``margins``, ``decide``, ``score.exclude_noise_subset``, ``api`` (request fields, ``top_k``),
``noise``, ``sample``, ``passages`` and every path key are copied unchanged.

``--public-diff`` writes the key-by-key diff (no host, no path: ``out_dir`` is reduced to its
basename) for the study directory.
"""
from __future__ import annotations

import argparse
import copy
import hashlib
import json
import sys
from pathlib import Path
from typing import Any

SETTINGS = ("a", "d", "b", "c")
KS = list(range(1, 11))
COLL = {"S": "oa-eval-s-r2", "sent1024s": "oa-eval-sent1024s", "S-b2": "oa-eval-s-r3",
        "sent1024s-b2": "oa-eval-sent1024s-r2"}
DECISION = ("S", "sent1024s")
REUSED = ("S-prev", "ft1024o0", "ft512o0")
BUILD2 = ("S-b2", "sent1024s-b2")
KINDS = {"retrieval": "ret", "decision": "dec", "reporting": "rep", "b2-pair": "b2pair", "b2-s": "b2s",
         "b2-sent1024s": "b2sent1024s"}
B2_ARMS = {"b2-pair": ("S-b2", "sent1024s-b2"), "b2-s": ("S", "S-b2"), "b2-sent1024s": ("sent1024s", "sent1024s-b2")}
EXPECTED_DECIDE = {"k": 5, "min_stratum_n": 30, "stratum_correction": "bonferroni", "tie_break": "paired_ladder"}
H2H_FREEZE_TAG = "prereg-adopted-spec-h2h-2026-11"


def kind_arms(kind: str, setting: str) -> tuple[str, ...]:
    if kind == "decision":
        return DECISION
    if kind == "reporting":
        return DECISION + REUSED
    if kind == "retrieval":
        return DECISION + REUSED + (BUILD2 if setting == "a" else ())
    if kind in B2_ARMS:
        if setting != "a":
            raise ValueError("the build-2 configs exist for setting (a) only (PREREG §2.4)")
        return B2_ARMS[kind]
    raise ValueError(kind)


def kinds_for(setting: str) -> tuple[str, ...]:
    return ("retrieval", "decision", "reporting") + (tuple(B2_ARMS) if setting == "a" else ())


def reused_from_diff(h2h_diff: dict[str, Any], setting: str) -> dict[str, dict[str, Any]]:
    """ft1024o0 / ft512o0 as the Addendum C config of ``setting`` had them (the h2h's public
    diff records Addendum C's ``arms`` as the 'before' value)."""
    try:
        arms = h2h_diff["settings"][setting]["decision"]["diff"]["/arms"]["addendum_c"]
    except (KeyError, TypeError) as e:
        raise ValueError(f"({setting}) h2h config-diff.json lacks the Addendum C arms") from e
    by = {a.get("name"): a for a in arms}
    out = {}
    for name in ("ft1024o0", "ft512o0"):
        a = by.get(name)
        if not a or not a.get("collection_id") or a.get("cost_class") not in ("cheap", "mid", "expensive"):
            raise ValueError(f"({setting}) Addendum C arms have no usable {name!r}")
        out[name] = {"collection_id": a["collection_id"], "cost_class": a["cost_class"]}
    return out


def derive(src: dict[str, Any], setting: str, kind: str, out_root: str, src_sha: str,
           reused: dict[str, dict[str, Any]]) -> dict[str, Any]:
    for k in ("decide", "margins", "score", "api", "arms"):
        if k not in src:
            raise ValueError(f"({setting}) h2h config lacks {k!r}")
    if {k: src["decide"].get(k) for k in EXPECTED_DECIDE} != EXPECTED_DECIDE:
        raise ValueError(f"({setting}) h2h decide block {src['decide']} != {EXPECTED_DECIDE}")
    if not src["score"].get("exclude_noise_subset"):
        raise ValueError(f"({setting}) h2h config does not exclude the noise subset")
    h2h_s = next((a for a in src["arms"] if a.get("name") == "S"), None)
    if not h2h_s or not h2h_s.get("collection_id"):
        raise ValueError(f"({setting}) h2h config has no S arm with a collection_id (S-prev)")
    cfg = copy.deepcopy({k: v for k, v in src.items() if not k.startswith("_")})
    arms = []
    names = kind_arms(kind, setting)
    base = "S" if "S" in names else names[0]
    for name in names:
        if name == "S-prev":
            coll, cls = h2h_s["collection_id"], h2h_s.get("cost_class", "cheap")
        elif name in reused:
            coll, cls = reused[name]["collection_id"], reused[name]["cost_class"]
        else:
            coll, cls = COLL[name], "cheap"
        arms.append({"name": name, "collection_id": coll, "cost_class": cls, "baseline": name == base})
    cfg["arms"] = arms
    cfg["score"] = {**src["score"], "ks": list(KS)}
    cfg["out_dir"] = str(Path(out_root) / f"out-{KINDS[kind]}-{setting}")
    cfg["_comment"] = (f"sent1024s-h2h-2026-12 {kind} config, setting ({setting}): arms "
                       + ", ".join(a["name"] for a in arms) + "; score.ks 1..10; "
                       f"{base} is the baseline; every other key is the h2h decision config's (PREREG §2.4, §9; PLAN P4).")
    cfg["_derived_from"] = {"h2h_decision_config_sha256": src_sha, "setting": setting, "kind": kind}
    return cfg


def _flat(o: Any, p: str = "") -> dict[str, Any]:
    if isinstance(o, dict):
        out: dict[str, Any] = {}
        for k, v in o.items():
            out.update(_flat(v, f"{p}.{k}" if p else str(k)))
        return out
    return {p: o}


def public_diff(src: dict[str, Any], cfg: dict[str, Any]) -> dict[str, Any]:
    """Dotted keys that differ, ``out_dir`` reduced to its basename (no path, no host)."""
    a = _flat({k: v for k, v in src.items() if not k.startswith("_")})
    b = _flat({k: v for k, v in cfg.items() if not k.startswith("_")})
    diff = {}
    for k in sorted(set(a) | set(b)):
        if a.get(k) != b.get(k):
            va, vb = a.get(k), b.get(k)
            if k == "out_dir":  # a path: only its basename is public, under a key that says so
                k, va, vb = "out_dir_basename", Path(str(va)).name, Path(str(vb)).name
            diff[k] = {"h2h": va, "sent1024s_h2h": vb}
    return diff


def main(argv: list[str] | None = None) -> int:
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--h2h", nargs="+", required=True, metavar="SETTING=PATH",
                    help="the h2h's frozen decision.config.json per setting")
    ap.add_argument("--h2h-config-diff", required=True, help="the h2h's public config-diff.json (Addendum C arms)")
    ap.add_argument("--out-root", required=True, help="the run root written INTO the configs' out_dir (nothing is created there)")
    ap.add_argument("--config-dir", required=True, help="where to write <setting>/<kind>.config.json (private)")
    ap.add_argument("--public-diff", help="write the key-by-key diff (no hosts, no paths) here")
    ap.add_argument("--harness-changes", help="JSON list of commits touching python/scripts/eval/oa_chunk_eval/ since "
                    f"{H2H_FREEZE_TAG} (recorded in the public diff)")
    args = ap.parse_args(argv)
    srcs = dict(kv.split("=", 1) for kv in args.h2h)
    if set(srcs) != set(SETTINGS):
        raise SystemExit(f"need exactly the settings {SETTINGS}, got {sorted(srcs)}")
    h2h_diff = json.loads(Path(args.h2h_config_diff).read_text(encoding="utf-8"))
    diffs: dict[str, Any] = {
        "schema": "sent1024s-h2h-config-diff/1",
        "note": "keys that differ from the adopted-spec h2h's frozen decision config of the same setting; "
                "everything else is copied unchanged; out_dir shown as its basename",
        "source": "../adopted-spec-h2h-2026-11 decision configs (private; sha256 per setting below)",
        "harness_changes_since_h2h_freeze": {
            "from_tag": H2H_FREEZE_TAG, "harness_dir": "python/scripts/eval/oa_chunk_eval/",
            "commits": json.loads(args.harness_changes) if args.harness_changes else None},
        "settings": {}}
    hashes = {}
    for setting in SETTINGS:
        raw = Path(srcs[setting]).read_bytes()
        sha = hashlib.sha256(raw).hexdigest()
        src = json.loads(raw.decode("utf-8"))
        reused = reused_from_diff(h2h_diff, setting)
        d = Path(args.config_dir) / setting
        d.mkdir(parents=True, exist_ok=True)
        diffs["settings"][setting] = {"h2h_decision_config_sha256": sha}
        for kind in kinds_for(setting):
            cfg = derive(src, setting, kind, args.out_root, sha, reused)
            text = json.dumps(cfg, indent=1) + "\n"
            (d / f"{kind}.config.json").write_text(text, encoding="utf-8")
            hashes[f"{setting}/{kind}"] = hashlib.sha256(text.encode("utf-8")).hexdigest()
            diffs["settings"][setting][kind] = {"sha256": hashes[f"{setting}/{kind}"], "diff": public_diff(src, cfg)}
    (Path(args.config_dir) / "sha256.json").write_text(json.dumps(hashes, indent=1) + "\n", encoding="utf-8")
    if args.public_diff:
        Path(args.public_diff).write_text(json.dumps(diffs, indent=1) + "\n", encoding="utf-8")
    print(json.dumps(hashes, indent=1))
    return 0


if __name__ == "__main__":
    sys.exit(main())
