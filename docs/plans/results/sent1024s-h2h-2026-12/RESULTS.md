# Results: sent1024s head-to-head with the adopted 512 spec S (run 2026-12-09)

**Outcome: S stays** (PREREG §4.5 row 7, H1 fails). In setting (a), hybrid retrieval with the reranker, sent1024s
reached the gold quote in the top 5 for 80.05 % of the 2,035 decision-set questions against 82.90 % for S. The lower
bound of sent1024s − S is −4.13 points, below the −2.0 margin. sent1024s also failed the stratum guard in one stratum
(length band *medium*). No gate fired. The equal-context qualifier, the order-C decision and the gate-form decision
all say S stays as well. A second build of both arms, with identical chunk ids, gave the same D. sent1024s stores
26.8 % fewer chunks and 25.8 % less Qdrant disk, and its ingest task time is lower (4.1 % on build 1), each separated
from the build-to-build spread. The Elasticsearch saving is separated only on the settled reads used for build 2
(D-R6-3). It returns 1.86 times S's context at k = 5, and its returned passages are 1.84 times as long in reranker
tokens. Pre-registration:
[`PREREG.md`](PREREG.md), frozen at `cef02bab` (sha256 `dd7f7530…c2c3`, signed tag `prereg-sent1024s-h2h-2026-12`;
freeze record in [`README.md`](README.md)).

**Sources.** Every number names its field in a committed artifact:

| tag | file | what |
|---|---|---|
| [R] | [`artifacts/report.json`](artifacts/report.json) | the frozen script's output, copied byte for byte (sha256 `4b5e1ace850197ca94c9009557a55d850b4648106cc35d22b5b1fe6c55633d90`) |
| [IC] | [`artifacts/ingest-cost-summary.json`](artifacts/ingest-cost-summary.json) | a counts-only summary of the ingest, store, retrieval-run and cost records, derived by this write-up; each block names its private source file by key |
| [FI] | [`frozen-inputs.json`](frozen-inputs.json) | the freeze pins and the in-image census |
| [PWR] | [`power.json`](power.json) | planning power |

Question counts marked ‡ are derived by this write-up from [R]'s rates and discordances (n × rate, and the
discordant split from the net difference). They are not read from per-question files. Deviations:
[DEVIATIONS.md](DEVIATIONS.md), D-R5-1 to D-R6-4.

## Provenance

| step (PLAN Part R) | UTC, 2026-12-09 | record |
|---|---|---|
| freeze | before R1 | signed tag at `cef02bab`; freeze record merged as `3de8bd7c` (README only) |
| R1 create build-1 collections | 09:36:51 | [IC] `timeline_utc.collections_created_build1`, `build1.<arm>.registry` |
| R2 S build 1: sentinel, main submitted, completed | 09:37:59; 09:38:35; 10:19:05 | [IC] `timeline_utc.S_b1_*` |
| R2 sent1024s build 1: sentinel, main submitted | 10:27:43; 10:28:11 (wall 2,065.3 s) | [IC] `timeline_utc.sent1024s_b1_*`, `build1.sent1024s.gowe.submission_wall_s` |
| R3 ingest gates and cost reads | 11:04:44 – 11:08:33 | [IC] `timeline_utc.r3_reads` |
| R3b build 2: creates; sent1024s main submitted; S main submitted; final reads | 11:10:28; 11:11:27; 11:48:24; 12:40:38 | [IC] `timeline_utc.*_b2_*`, `.r3b_reads_final` |
| R4 S-prev re-embed fetch | 12:44:01 | [IC] `timeline_utc.r4_reembed_fetch` |
| R5 W probe; retrieval start; operational stop; resume; finish | 12:44:36; 12:47:56; 12:54:58; 16:03:09; 16:55:52 | [IC] `timeline_utc.r5_*` (D-R5-1, D-R5-2) |
| R6 `score` (11 runs) and `decide` (4 runs) | 17:02:23 – 17:08:21 | [IC] `scoring`, `timeline_utc.r6_score_decide` |
| R6 report, once | 17:13:37 | [R] |
| R7 this write-up | — | this commit |

- **Code state.** [R] `harness_provenance`: commit `3de8bd7c01b2385e2c0120801f59f4673901b35f`, `dirty` false,
  `untracked` 0, `citable` true, version `v1.6.26+3de8bd7c`. `3de8bd7c` is the merge that recorded the freeze in
  `README.md`. It differs from the freeze commit `cef02bab` in `README.md` only (3 lines), so every frozen file and
  every line of code is the frozen one (see [DEVIATIONS.md](DEVIATIONS.md), *Notes*).
- **PREREG.** [R] `prereg.checked` true, `prereg.prereg_sha256`
  `dd7f7530367de2693e47ba1ebf03609a88077413d4fd6bb02e58a7d3452fc2c3`, the frozen sha256.
- **Server.** One version across every row of every setting: [R] `server_version`
  `1.6.25+67e53fd4d5dd552eb3d22fa4c8554bff1748d738`, the freeze statement's (`settings.<s>.server_versions`).
- **Reproduction.** For this write-up the frozen script was re-run from the same private inputs at the same
  commit, from a clean checkout. Its JSON and its printed sentence are byte-identical to the committed artifact.
- **Exposure** (PREREG §6, *Operator exposure*). Until the report wrote its output, the operator read row counts and
  statuses of the retrieval ledgers, nothing else. The `score` and `decide` logs were checked with the result
  lines filtered out ([IC] `scoring.log_non_result_lines`). `over_w.py` and the reranker-token count read stored
  passages programmatically and printed aggregates only. At 17:12:42Z, before the report, the operator's preflight
  imported `report.py` and ran its checks: the PREREG hash, the tag message's file hashes, the manifest, G1a, and in
  every setting the `decision.json` cross-check, which computes D from the hit vectors and prints pass/fail only, and
  the gates (none). It ended `ok: false` on one expected problem: `README.md` differs from the tag message's hash,
  because the freeze-record commit edits it after the tag ([IC] `r6_preflight`). No other look happened.

## The decision sentence (PREREG §4.5)

**The frozen form of the row that applied, row 7** (PREREG §4.5, verbatim, between the counts clause and the closing
clause):

```text
"S stays: a loss of 2.0 points or more under sent1024s is not ruled out (this is not evidence that sent1024s is worse)<; and it failed the stratum guard (…)>."
```

**The decision sentence as the script printed it** ([R] `sentence`, verbatim):

> In setting (a), hit@5 was 80.05 % under sent1024s against 82.90 % under S (n = 2,035); sent1024s − S = -2.85 [-4.13, -1.62], discordance 0.085; sent1024s returned 1.86× S's context at k = 5; at equal context (S at k = 9, context ratio 1.05), sent1024s − S = -5.50 [-6.83, -4.23]; against S at k = 10 (the nominal pair), -5.75 [-7.08, -4.47]; at 2,000 estimated tokens, -11.06 [-12.68, -9.43]; S stays: a loss of 2.0 points or more under sent1024s is not ruled out (this is not evidence that sent1024s is worse); and it failed the stratum guard (length_band = medium, point -3.07, upper bound -0.13 at 1 − 0.05/11). Reranker window 4,096 tokens; 0.0 % of sent1024s and 0.0 % of S returned passages exceed it. Stored chunks: 561,979 against 767,984 (-26.8 %). All questions are short quotes inside one section; long or cross-section answers were not tested. Had the equal-context test been a gate, the decision would be S stays; under cost order C it would be S stays. A second build of both arms gave D₂ -2.85 [-4.13, -1.62]; it agrees with the first.

The printed sentence fills the frozen form, including the optional stratum clause. It has not been edited here. Of
the six fixed additions of PREREG §4.5, none applied: additions 1 and 3 apply to rows 1–4 and 1–6 only, and row 7 is
neither (addition 3's condition, discordance below 0.014, would not have held either: 0.085); discordance 0.085 is
under 0.15 (addition 2); both returned-over-W shares are 0 (addition 4); G1b held, so addition 5 prints nothing;
both build-2 arms reproduced their chunk ids (addition 6; [R] `determinism_lines` empty).
The owner has acknowledged the sentence (PLAN R6).

### Analysis note (the analyst's reading, not the frozen sentence)

*This note is the write-up's reading. It is not part of the pre-registered sentence and changes nothing in it.*

1. **In setting (a), sent1024s is measurably worse than S at equal depth.** The clause "this is not evidence that
   sent1024s is worse" is the stock wording of row 7. It covers the usual way a non-inferiority test fails, an
   interval that straddles both −2.0 and 0. Here the whole interval lies below zero: sent1024s − S = −2.85
   [−4.13, −1.62] ([R] `settings.a.D`). The reverse test E holds: S − sent1024s = +2.85 [+1.62, +4.08], lower bound
   above 0 ([R] `settings.a.E`, `.E_holds` true). The frozen sequence stops at H1, so E never decided anything. As a
   statement about the data, though, S is better per result slot, by 1.6 to 4.1 points (33 to 84 questions of
   2,035), not merely "not shown non-inferior". The clause in parentheses should not be read as saying the data
   are neutral.
2. **Two secondary settings disagree with (a)** ([R] `secondary_settings_disagreeing_with_a` = [`d`, `c`]; PREREG
   §3.1 requires this to be stated):
   - **(d) hybrid without the reranker.** The frozen sequence would clear sent1024s *at equal depth only*, with S
     measurably better at equal context (row 3; [R] `settings.d.sequence.row` 3). sent1024s − S = +0.25
     [−1.28, +1.77]: H1 holds and E fails. At equal context (S at k = 8), sent1024s − S = −6.54 [−8.01, −5.06].
   - **(c) BM25 only.** Again row 3, cleared *at equal depth only*, and here sent1024s is superior per slot:
     +3.59 [+2.31, +4.86], H2 holds ([R] `settings.c.H2` true). At equal context (S at k = 8), sent1024s − S =
     −1.67 [−3.00, −0.39], so S is measurably better given the same amount of text.
   - **(b) vector only** agrees with (a): S stays (row 7). sent1024s − S = −3.98 [−5.65, −2.36], and four strata
     fail the guard.
   - **The pattern (descriptive).** Adding the reranker gains 12.58 points for sent1024s (67.47 % → 80.05 %) and
     15.68 for S (67.22 % → 82.90 %), from (d) to (a). No interval was computed on the difference of the two gains
     (−3.10), and S starts nearer the ceiling, so this is a description, not a tested mechanism. Why the reranker's
     gain is smaller for sent1024s was not tested. The truncation mechanism PREREG §3.3 named is ruled out at the
     window measured before retrieval (W = 4,096): no returned passage of either arm exceeds it in any setting
     ([IC] `over_W.table`); see § *Reranker window* for the evidence across the pause. **In every setting, S at its
     matched depth beats sent1024s at k = 5** (E_B holds in all four).

## What one point means here

The denominator is the decision set, **2,035 questions**, one per article ([R] `settings.a.n_decision`). One hit@5
point is 1 % of 2,035, about **20 questions**. In setting (a), S reached the quote on 1,687 questions (82.90 %,
[R] `settings.a.hit5.S`) and sent1024s on 1,629 (80.05 %, `settings.a.hit5.sent1024s`)‡. The arms differ on 172
questions (discordance 0.0845, [R] `settings.a.discordance`): S alone on **115**, sent1024s alone on **57**‡. The net
58 questions are D = **−2.85 points** (82.90 % → 80.05 %, [R] `settings.a.D.point`). The interval [−4.13, −1.62]
(`settings.a.D.lo`, `.hi`) runs from about −84 to −33 questions.

## Setting (a): the decision cell (hybrid + reranker; [R] `settings.a`)

**The sequence** ([R] `settings.a.sequence`). G: no gate ([R] `settings.a.gates` [], `arm_gates` {}). H1: **fails**
(`settings.a.H1` false). The pooled lower bound is −4.13 < −2.0, and the stratum guard fails on length band
*medium*. The sequence stops: row 7, decision **S stays** (`settings.a.sequence.decision`, [R] `row` 7). E and the
qualifier were computed and decided nothing; the cost check was not reached (`settings.a.sequence.cheaper` null). Under the gate form and under cost order C the decision is also S stays ([R]
`gate_form_decision`, `order_C_decision`).

| contrast | pair | point | 95 % interval | field |
|---|---|---|---|---|
| **D** (H1, H2) | sent1024s − S at hit@5 | **−2.85** (82.90 % → 80.05 %) | [−4.13, −1.62] | `settings.a.D` |
| **E** | S − sent1024s at hit@5 | +2.85 | [+1.62, +4.08]; holds | `settings.a.E`, `.E_holds` |
| **D_B** (HB, depth form, k\* = 9) | sent1024s hit@5 − S hit@9 | **−5.50** (85.55 % → 80.05 %)‡ | [−6.83, −4.23]; HB fails | `settings.a.equal_context.D_B`, `.HB` false |
| **E_B** | S hit@9 − sent1024s hit@5 | +5.50 | [+4.23, +6.83]; holds | `settings.a.equal_context.E_B_interval`, `.E_B` true |
| **D_10** (the nominal pair) | sent1024s hit@5 − S hit@10 | −5.75 (85.80 % → 80.05 %) | [−7.08, −4.47] | `settings.a.D10` |
| **D_T(2,000)** (token budget, secondary) | hit @ 2,000 est. tokens | −11.06 (81.47 % → 70.42 %) | [−12.68, −9.43]; evaluable | `settings.a.token_budget.2000` |

n = 2,035 in every row. Paired bootstrap over questions, 10,000 resamples, seed 0 ([R] `settings.a.bootstrap`),
two-sided 95 %. H2 (lower(D) > 0) is false (`settings.a.H2`). The hit@9 of S (85.55 %) is sent1024s's hit@5 minus
D_B‡; [R] does not print it.

**hit@k, strict containment and context per arm, decision set** (descriptive; [R] `settings.a.descriptive`,
`settings.a.hit5`):

| arm | hit@1 | hit@5 | hit@10 | strict single-chunk @5 | ctx@5 (est.) | ctx@10 (est.) |
|---|---|---|---|---|---|---|
| S | 60.44 | 82.90 | 85.80 | 82.70 | 2,015.7 | 3,944.6 |
| sent1024s | 56.27 | 80.05 | 84.62 | 80.05 | 3,741.6 | 7,303.8 |
| sent1024s − S | −4.18 | −2.85 | −1.18 | −2.65 | ×1.86 | ×1.85 |

ctx@k is the summed length of the top k chunks in chars/4, labelled estimated ([R] `settings.a.tokenizer`
`chars/4`, `tokens_estimated` true).

**The stratum guard on D** ([R] `settings.a.stratum_guard`). k = 11 (8 journal families, 3 length bands), level
1 − 0.05/11 = 0.995455; every stratum has n ≥ 132, so all 11 were tested. **One failed**: length band *medium*, n
783, point −3.07, Bonferroni upper bound −0.13 (95 % [−5.11, −1.02]) (`stratum_guard.failed[0]`). Every other
stratum has a negative point:

| stratum | n | point | Bonferroni interval | failed |
|---|---|---|---|---|
| infectious-disease | 341 | −2.05 | [−6.74, +2.35] | no |
| microbiology | 287 | −2.79 | [−8.01, +2.09] | no |
| molbio-immunology | 263 | −2.66 | [−7.22, +1.52] | no |
| multidisciplinary | 132 | −2.27 | [−8.33, +3.03] | no |
| other | 139 | −5.76 | [−12.43, 0.00] | no (upper bound not < 0) |
| plos-one | 365 | −3.84 | [−9.04, +0.82] | no |
| sci-reports | 207 | −2.90 | [−8.70, +2.42] | no |
| virology | 301 | −1.66 | [−7.31, +3.65] | no |
| long | 641 | −2.96 | [−6.08, +0.31] | no |
| **medium** | 783 | **−3.07** | **[−6.13, −0.13]** | **yes** |
| short | 611 | −2.46 | [−5.73, +0.65] | no |

(`settings.a.stratum_guard.tested[]`.) Per-stratum D_B is reported, not tested (PREREG §3.2): it is negative in
all 11 strata, from −3.79 (*multidisciplinary*) to −9.35 (*other*) ([R] `settings.a.strata_D_B`).

**Section types** (reported, not tested; PREREG §3.1 names *discussion* and *methods* whatever they show; [R]
`settings.a.section_type_D`):

| section type | n | sent1024s − S | 95 % interval |
|---|---|---|---|
| abstract | 511 | −3.72 | [−5.68, −1.76] |
| body | 67 | +1.49 | [−7.46, +10.45] |
| **discussion** | 336 | **−5.36** | [−8.93, −1.79] |
| introduction | 379 | −1.32 | [−5.01, +2.37] |
| **methods** | 368 | **−3.53** | [−6.25, −1.09] |
| results | 374 | −1.07 | [−3.48, +1.34] |

*discussion* loses the most (−5.36), then *abstract* (−3.72) and *methods* (−3.53). PREREG §3.1 named *discussion*
and *methods* in advance, from the fixed-token 1,024 arm in the OA eval; *abstract* was not named.

**hit @ l tokens, the token-budget curve** (secondary at l = 2,000; descriptive elsewhere; [R]
`settings.a.token_budget.<l>`). Whole chunks only. A budget is not evaluable when more than 5 % of either arm's
lists ran out before it.

| l (est. tokens) | S | sent1024s | D_T | 95 % interval | ran out, S / sent1024s | top chunk over l, sent1024s | evaluable |
|---|---|---|---|---|---|---|---|
| 1,000 | 71.89 | 50.02 | −21.87 | [−23.88, −19.85] | 0.0 % / 0.0 % | 19.8 % | yes |
| 1,500 | 78.03 | 64.72 | −13.32 | [−15.04, −11.60] | 0.05 % / 0.0 % | 0.10 % | yes |
| **2,000** | 81.47 | 70.42 | **−11.06** | [−12.68, −9.43] | 0.34 % / 0.05 % | 0.0 % | yes |
| 2,500 | 83.39 | 74.30 | −9.09 | [−10.61, −7.62] | 2.6 % / 0.05 % | 0.0 % | yes |
| 3,000 | 84.57 | 76.81 | −7.76 | [−9.19, −6.39] | 9.4 % / 0.29 % | 0.0 % | no |
| 3,500 | 85.06 | 78.38 | −6.68 | [−8.11, −5.31] | 24.6 % / 1.5 % | 0.0 % | no |
| 4,000 | 85.50 | 79.80 | −5.70 | [−7.03, −4.37] | 48.2 % / 3.6 % | 0.0 % | no |

S's top chunk was never over l at any budget (`top_over_share.S` 0.0).

**Sensitivity set** (n = 2,335, noise subset included; not the decision; [R] `settings.a.sensitivity`): D = −3.04
[−4.24, −1.84].

**Cross-check against the harness's `decision.json`** ([R] `settings.a.cross_check`): `d_match` true, so the
harness's estimate equals D to 4 decimals. The harness winner is `S` and its class test does not pass sent1024s
(`harness_pass.sent1024s` false). Those rules are not this study's; they are reported and decide nothing.

## Equal context: k\*, R and R₅ per setting

Computed from context lengths alone and written before any hit contrast ([R] `settings.<s>.budget_match`; [IC]
`budget_match`). c is sent1024s's mean ctx@5, m_k is S's mean ctx@k, and k\* minimises |m_k − c|. The depth form
applies when 0.80 ≤ R ≤ 1.25. It applied in all four settings, so no fallback was used.

| setting | c (est. tokens) | m_5 | k\* | m_k\* | R = c / m_k\* | R₅ = c / m_5 | form |
|---|---|---|---|---|---|---|---|
| (a) | 3,741.6 | 2,015.7 | 9 | 3,562.6 | 1.050 | 1.856 | depth |
| (d) | 2,817.2 | 1,800.5 | 8 | 2,861.0 | 0.985 | 1.565 | depth |
| (b) | 2,423.5 | 1,670.0 | 7 | 2,331.0 | 1.040 | 1.451 | depth |
| (c) | 3,215.7 | 1,922.4 | 8 | 3,068.1 | 1.048 | 1.673 | depth |

## All four settings

hit@5 in %, n = 2,035 ([R] `settings.<s>.hit5`, `.D`, `.E`, `.equal_context`, `.D10`, `.token_budget.2000`,
`.sequence`):

| setting | S | sent1024s | D = sent1024s − S | discordance | E holds | D_B (k\*) | E_B | D_10 | D_T(2,000) | what the sequence gives |
|---|---|---|---|---|---|---|---|---|---|---|
| **(a) hybrid + reranker, decision** | 82.90 | 80.05 | **−2.85 [−4.13, −1.62]** | 0.085 | yes | −5.50 [−6.83, −4.23] (9) | yes | −5.75 [−7.08, −4.47] | −11.06 [−12.68, −9.43] | row 7, **S stays** (guard: *medium*) |
| (d) hybrid, no reranker | 67.22 | 67.47 | +0.25 [−1.28, +1.77] | 0.125 | no | −6.54 [−8.01, −5.06] (8) | yes | −9.29 [−10.86, −7.76] | −9.88 [−11.60, −8.16] | row 3, cleared at equal depth only |
| (b) vector only | 59.12 | 55.14 | −3.98 [−5.65, −2.36] | 0.145 | yes | −9.58 [−11.11, −8.06] (7) | yes | −12.63 [−14.30, −11.01] | −11.99 [−13.76, −10.17], not evaluable | row 7, S stays (guard: 4 strata) |
| (c) BM25 only | 56.31 | 59.90 | **+3.59 [+2.31, +4.86]** (H2) | 0.087 | no | −1.67 [−3.00, −0.39] (8) | yes | −3.93 [−5.31, −2.60] | −4.82 [−6.29, −3.39] | row 3, cleared at equal depth only |

Questions per setting‡ (S only / sent1024s only): (a) 115 / 57; (d) 125 / 130; (b) 188 / 107; (c) 52 / 125. In
(b), D_T at 2,000 is not evaluable because 6.8 % of S's lists ran out before 2,000 tokens
(`settings.b.token_budget.2000.ran_out_share.S` 0.0678). In (b) the guard failed on *infectious-disease* (point
−6.45, upper −0.59), *multidisciplinary* (−9.09, −0.76), *long* (−5.46, −0.62) and *short* (−5.40, −1.31)
(`settings.b.stratum_guard.failed[]`). No stratum failed in (d) or (c). Under the gate form and under cost order C,
every setting gives S stays (`settings.<s>.sequence.gate_form`, `.order_C`).

**Settings (d) and (c) disagree with (a)** ([R] `secondary_settings_disagreeing_with_a` = [`d`, `c`]; PREREG §3.1).
Both give row 3, sent1024s cleared *at equal depth only* with S measurably better at equal context
(`settings.d.sequence.row`, `settings.c.sequence.row` 3): in (d) the arms do not separate per slot, and in (c)
sent1024s is superior per slot (H2). Setting (b) agrees with (a). The settings decide nothing; (a) carries the
decision.

**Descriptives per setting** ([R] `settings.<s>.descriptive`):

| setting | hit@1 S / sent1024s | hit@10 S / sent1024s | strict@5 S / sent1024s | ctx@5 S / sent1024s | ctx@10 S / sent1024s |
|---|---|---|---|---|---|
| (a) | 60.44 / 56.27 | 85.80 / 84.62 | 82.70 / 80.05 | 2,015.7 / 3,741.6 | 3,944.6 / 7,303.8 |
| (d) | 35.92 / 35.43 | 76.76 / 75.53 | 67.13 / 67.47 | 1,800.5 / 2,817.2 | 3,560.6 / 5,586.5 |
| (b) | 30.17 / 25.41 | 67.76 / 64.52 | 58.92 / 55.14 | 1,670.0 / 2,423.5 | 3,311.8 / 4,769.8 |
| (c) | 31.84 / 34.74 | 63.83 / 67.13 | 56.27 / 59.90 | 1,922.4 / 3,215.7 | 3,830.5 / 6,401.5 |

**Sensitivity set per setting** (n = 2,335; [R] `settings.<s>.sensitivity.D`): (a) −3.04 [−4.24, −1.84]; (d) −0.09
[−1.54, +1.33]; (b) −4.41 [−5.95, −2.91]; (c) +3.68 [+2.53, +4.84].

## Secondary contrasts C1–C3 (PREREG §4.3)

Holm within each setting over the family {C1, C2}. C3 is descriptive with an unadjusted 95 % interval. hit@5
points, n = 2,035 ([R] `settings.<s>.contrasts`):

| setting | C1 sent1024s − ft1024o0 | Holm p | C2 ft1024o0 − ft512o0 | Holm p | C3 (sent1024s − S) − (ft1024o0 − ft512o0) |
|---|---|---|---|---|---|
| (a) | **+3.39 [+1.87, +4.91]** | 0.0008 * | −0.29 [−1.82, +1.23] | 0.72 | −2.56 [−4.42, −0.69] |
| (d) | **+5.11 [+3.34, +6.88]** | 0.0004 * | **+2.36 [+0.64, +4.08]** | 0.0066 * | −2.11 [−4.32, +0.15] |
| (b) | **+10.37 [+8.40, +12.38]** | 0.0004 * | **−5.80 [−7.67, −3.93]** | 0.0004 * | +1.82 [−0.49, +4.23] |
| (c) | +1.13 [−0.44, +2.65] | 0.17 | **+5.31 [+3.78, +6.83]** | 0.0004 * | −1.72 [−3.59, +0.20] |

\* `holm_sig` true. C2 re-measures the exploratory size contrast on this run's server. In all four settings it
reproduces the OA eval's committed figures to the printed precision (PREREG §1.1). C1 says that at 1,024 tokens,
sentences, section cuts and the merge beat fixed-token windows in every setting except BM25 only, where the
difference is not significant. In (a), C3 says that going from 512 to 1,024 costs the sentence-and-section spec
2.6 points more than it costs fixed-token chunking.

**hit@5 of every retrieved arm** ([R] `settings.<s>.reporting_hit5`, n = 2,035 in the five-arm reporting score,
`settings.<s>.n_reporting`):

| setting | S | sent1024s | S-prev | ft1024o0 | ft512o0 |
|---|---|---|---|---|---|
| (a) | 82.90 | 80.05 | 82.85 | 76.66 | 76.95 |
| (d) | 67.22 | 67.47 | 67.08 | 62.36 | 60.00 |
| (b) | 59.12 | 55.14 | 59.16 | 44.77 | 50.57 |
| (c) | 56.31 | 59.90 | 56.31 | 58.77 | 53.46 |

**Discordance at k = 5, setting (a)** ([R] `settings.a.reporting_discordance5`): S|sent1024s 0.0845; S|S-prev
0.0025; sent1024s|S-prev 0.0850; S|ft1024o0 0.1371; S|ft512o0 0.1243; sent1024s|ft1024o0 0.1233; sent1024s|ft512o0
0.1312; ft1024o0|ft512o0 0.1219; S-prev|ft1024o0 0.1376; S-prev|ft512o0 0.1248.

## Continuity with the h2h's S: G1a and G1b (PREREG §6)

- **G1a, build identity (gate): holds.** The rebuilt S has the h2h's S chunk ids, 767,984 of 767,984 ([R]
  `files.G1a`: `n_rebuilt_S` 767,984, `n_h2h_S` 767,984, `holds` true). The sorted-id sha256 is `7ff92244…e9fac`
  for the rebuilt S's receipts and stores and for the h2h's receipts ([IC] `build1.S.G1a`, `build1.S.id_set_sha256`).
- **G1b, retrieval continuity (flag): holds.** S − S-prev at hit@5 in setting (a) = +0.05 [−0.15, +0.29]
  (82.85 % → 82.90 %; [R] `G1b.D`, `G1b.state` holds), both bounds inside ±2.0. The two differ on 5 questions‡
  (discordance 0.0025, `settings.a.reporting_discordance5.S|S-prev`).
- **S-prev's re-embed check:** 200 chunks, seed 20261111, sample id hash equal to the pin. Minimum cosine to the
  stored vector 0.99999942, none below 0.999 ([R] `files.reembed`; [IC] `reembed_S_prev`). The model ids at the run
  equal the freeze's ([IC] `reembed_S_prev.model_ids_equal_freeze`).

## Replication: build 2 (PREREG §2.4)

State **replicated** ([R] `replication.state`, `build2.cost_state`). Both build-2 arms are valid and deterministic
([R] `build2.per_arm.<arm>.valid`, `.deterministic` true). Each has build 1's set of distinct chunk ids: S
767,984, sent1024s 561,979, 0 ids in either direction differ ([IC] `build2.<arm>.determinism`).

| figure | build 1 | build 2 | field |
|---|---|---|---|
| D = sent1024s − S at hit@5 | −2.85 [−4.13, −1.62] | −2.85 [−4.13, −1.62] | [R] `settings.a.D`, `build2.D2` |
| E = S − sent1024s | +2.85 [+1.62, +4.08] | +2.85 [+1.62, +4.08] | [R] `settings.a.E`, `build2.E2` |
| pooled lower bound ≥ −2.0 | no | no | *agrees* ([R] `replication.agrees` true) |

**Between builds** (setting (a), k = 5): S build 1 against S build 2 discordance 0.0034, 7 questions‡; sent1024s
build 1 against build 2 0.0015, 3 questions‡ ([R] `build2.discordance_b1_vs_b2`). The chunk ids are identical, so
these few changed outcomes come from the embedding service, the vector index or the reranker. D₂'s point equals
D's: the few changed outcomes net to the same pooled difference. Build 2 re-tests the embedding, index and reranker
path on the same chunks and questions; it is not an independent sample (PREREG §2.4: descriptive).

**Chunk-id overlap between the arms** (PREREG §4.3; build 1, equal for build 2): 373,711 ids are shared, 66.5 % of
sent1024s's 561,979 and 48.7 % of S's 767,984 ([R] `files.chunk_id_overlap`).

## Cost (PREREG §4.4; measured, not a gate)

Per decision arm and build. The ratio is sent1024s / S and the difference is sent1024s − S. The verdict is the
§4.4 rule: a saving (or extra cost) is called only when both of sent1024s's builds lie strictly on one side of both
of S's. All four ingests ran on one GoWe fleet, so the time figures are comparable ([IC] `gowe`,
`build1.<arm>.gowe.fleet`, `build2.<arm>.gowe.fleet_equals_build1`). [R] `cost.<quantity>`:

| quantity | S build 1 / build 2 | sent1024s build 1 / build 2 | ratio b1 (b2) | difference b1 | difference b2 | verdict ([R] `.verdict`) |
|---|---|---|---|---|---|---|
| stored chunks (distinct ids over 17 receipts) | 767,984 / 767,984 | 561,979 / 561,979 | 0.732 (0.732) | −206,005 | −206,005 | lower, separated |
| Qdrant points | 767,984 / 767,984 | 561,979 / 561,979 | 0.732 (0.732) | −206,005 | −206,005 | lower, separated |
| Qdrant on-disk bytes (allocated) | 14,220,902,400 / 14,207,070,208 | 10,553,438,208 / 10,541,387,776 | 0.742 (0.742) | −3,667,464,192 | −3,665,682,432 | lower, separated |
| raw vector bytes (points × 4,096 × 4, derived) | 12,582,649,856 / same | 9,207,463,936 / same | 0.732 (0.732) | −3,375,185,920 | −3,375,185,920 | lower, separated |
| Elasticsearch primary store bytes (build 2: settled read, D-R6-3) | 1,320,357,992 / 1,311,275,659 | 1,218,465,499 / 1,214,659,775 | 0.923 (0.926) | −101,892,493 | −96,615,884 | lower, separated (on these reads only) |
| Elasticsearch documents | 767,984 / 767,984 | 561,979 / 561,979 | 0.732 (0.732) | −206,005 | −206,005 | lower, separated |
| **ingest task run time, s (sum of 16; the better figure, PREREG §4.4)** | 16,414.2 / 16,648.6 | 15,739.9 / 15,447.9 | 0.959 (0.928) | −674.3 | −1,200.7 | lower, separated |
| ingest wall time, s (GoWe submission; indicative, PREREG §4.4) | 2,430.9 / 2,321.6 | 2,065.3 / 2,031.6 | 0.850 (0.875) | −365.6 | −290.0 | lower, separated; both S builds include one engine retry, sent1024s none |
| embedding tokens (SFR-Embedding-Mistral tokenizer; census figure, the check on exported chunks is absent, D-R6-2) | 266,656,242 / same | 266,530,585 / same | 0.9995 (0.9995) | −125,657 | −125,657 | lower, separated |
| reranker input, mean tokens per returned top-10 passage (bge-reranker-v2-m3 tokenizer; setting (a)) | 408.14 / 408.17 | 750.78 / 750.83 | 1.840 (1.840) | +342.65 | +342.66 | **higher**, separated |
| context per query, ctx@5 / ctx@10 (est.), setting (a) | 2,015.7 / 3,944.6; build 2 absent | 3,741.6 / 7,303.8; build 2 absent | 1.86 / 1.85 | +1,726.0 / +3,359.2 | absent | build 2: *absent*, the frozen script does not print it (D-R6-4); [R] `cost.context_per_query` |
| retrieval latency | absent | absent | — | — | not recorded by the frozen harness ([R] `cost.retrieval_latency`) |

**Ranges (build 1 to build 2) and spreads** ([R] `cost.<quantity>.spread_S`, `.spread_sent1024s`):

| quantity | S range | sent1024s range | spread S | spread sent1024s |
|---|---|---|---|---|
| Qdrant on-disk bytes | 14,207,070,208 – 14,220,902,400 | 10,541,387,776 – 10,553,438,208 | 13,832,192 | 12,050,432 |
| Elasticsearch primary store bytes | 1,311,275,659 – 1,320,357,992 | 1,214,659,775 – 1,218,465,499 | 9,082,333 | 3,805,724 |
| ingest wall time, s | 2,321.6 – 2,430.9 | 2,031.6 – 2,065.3 | 109.3 | 33.7 |
| ingest task run time, s | 16,414.2 – 16,648.6 | 15,447.9 – 15,739.9 | 234.4 | 292.0 |
| reranker input, tokens | 408.14 – 408.17 | 750.78 – 750.83 | 0.034 | 0.051 |
| stored chunks, points, documents, raw vector bytes, embedding tokens | one value | one value | 0 | 0 |

**The Elasticsearch row depends on which read is used** (D-R6-3). Build 1's figures are the first reads after R3's
refresh; build 2's are the reads after both build-2 ingests had settled. The first post-refresh reads straight after
the build-2 ingests were 1,378,120,896 bytes (S) and 1,323,603,034 (sent1024s) ([IC] `es_read_rule`,
`build2.<arm>.elasticsearch.earlier_reads`). With those, sent1024s's range (1,218,465,499 – 1,323,603,034) overlaps
S's (1,320,357,992 – 1,378,120,896) and the verdict would be *not separated*.

**Wall time against task time.** Wall time is indicative (PREREG §4.4). Both S builds had one engine retry and neither
sent1024s build had any, and a retry adds wall time to S only. The task-time sums exclude the failed attempts, which
understates S, so their saving (4.1 % on build 1, 7.2 % on build 2) is the conservative and better figure ([IC]
`notes`). Ingest tasks by worker version: S build 1 13 on 0.26.1 and 3 on 0.32.0; sent1024s build 1 12 / 4; S build 2
12 / 4; sent1024s build 2 12 / 4. The version of each shard's worker is beside its run seconds in [IC]
`build<b>.<arm>.gowe.ingest_run_s_by_shard`.

How weak the separation rule is (PREREG §4.4): with two builds per arm and no true difference, two ranges separate by
chance one time in three. The rule stops a difference smaller than the spread from being called a saving. It does
not establish one. For the counted quantities the spread is 0 by construction (identical chunk ids), so their
"separated" is exact. That includes embedding tokens, where the difference is 0.05 %. Context per query in the other
settings: [R] `cost.context_per_query.<s>` (ratio at k = 5: (d) 1.56, (b) 1.45, (c) 1.67).

Store details, counts only ([IC] `build1.<arm>.qdrant`, `build2.<arm>.qdrant`, `qdrant_common`). Every Qdrant collection is one shard
with 7 segments, status green and the optimizer idle at the read. The exception is sent1024s build 1, which has 8
segments: 612 of its 561,979 points sat in a small appendable segment below the indexing threshold, and the bytes
include them. Vector storage is 12,583,014,400 allocated bytes for S build 1 and 9,207,844,864 for sent1024s build 1.
Payload storage is 1,434,841,088 and 1,189,388,288. A third read after R5 found all four collections byte-identical
to the earlier reads ([IC] `notes`).

**Engine retries** ([IC] `build1.<arm>.gowe`, `build2.<arm>.gowe`, `notes`). S build 1 main shard 14 and S build 2
main shard 11 were each retried once by GoWe and then succeeded. sent1024s had none. On both builds, stores equal
receipts exactly.

## Reranker window (PREREG §3.3)

- **W = 4,096 tokens** at the run, equal to the frozen W. The probe was repeated before retrieval with 10 pairs, and
  its scores were identical to P1's ([R] `W`; [IC] `retrieval_run.W_probe`).
- **Returned passages over W: 0.0 % for both arms** in setting (a) ([R] `returned_over_W`). In every setting and
  every arm, 0 of 24,370 returned top-10 passages exceed W. No returned passage carries a symbol glossary
  ([IC] `over_W.table.<s>.<arm>.over_W`, `.with_glossary`). The longest pair in setting (a) is 744 tokens for S and
  1,423 for sent1024s (`over_W.table.a.<arm>.max_pair_tokens`), about a third of the window. At W = 4,096, truncation
  is ruled out as a mechanism for this study on the returned passages, not only on the corpus census. The census
  figure was 0 % for both arms ([FI] `reranker`).
- **W was not re-measured after the three-hour pause** in setting (a) (D-R5-2); PLAN R5 probes once, before the
  first call. About 82 % of setting (a)'s calls ran after the pause ([IC]
  `retrieval_run.pause_split.share_of_setting_a_calls_after_pause` 0.8169). Had the window shrunk below about 1,400
  tokens, sent1024s would have been cut more than S. The evidence that the served path was unchanged is
  reproduction, not a re-probe: S-prev's hit@5 in (a) is 82.85 %, equal to four decimals to the h2h's S (82.8501;
  [R] `settings.a.reporting_hit5.S-prev`, `../adopted-spec-h2h-2026-11/artifacts/h2h-report.json`
  `settings.a.descriptive.hit5.S`); ft1024o0, whose returned pairs reach 1,238 tokens, reproduces C2 at −0.29
  [−1.82, +1.23] exactly; and D is −3.28 on the 366 decision questions retrieved before the pause (S alone 23,
  sent1024s alone 11) and −2.76 on the 1,668 after it (92 against 46; descriptive, no interval; [IC]
  `retrieval_run.pause_split`).
- **Reranker input** (the cost row above): mean passage length in the reranker's tokenizer, setting (a), all 2,437
  questions' top 10. S 408.14 and sent1024s 750.78 tokens (build 1). On the decision set the means are 408.15 and
  750.95 (descriptive) ([IC] `reranker_input_tokens.values`). The population is the operator's choice
  ([DEVIATIONS.md](DEVIATIONS.md) D-R6-1).

## Gates and checks (PREREG §6)

**None fired.** [R] `settings.<s>.gates` is [] and `settings.<s>.arm_gates` {} in all four settings. [R] `arm_gates`
is {}.

| check | result | field |
|---|---|---|
| receipts per decision arm, build 1: 17, complete, 241,930 main documents, 0 failed | pass, both arms | [R] `files.arms.<arm>.{n_receipts, complete, n_docs_main}` |
| sentinel chunks: 168 (S), 120 (sent1024s), the pins | 168; 120 | [R] `files.arms.<arm>.sentinel_n_chunks`; [FI] `sentinel_chunks` |
| distinct chunk ids = Qdrant = Elasticsearch, exactly | S 767,984 = 767,816 + 168; sent1024s 561,979 = 561,859 + 120 | [R] `files.arms.<arm>.{distinct_chunk_ids, qdrant, es}`; [IC] `build1.<arm>.counts` |
| each arm's build-1 id set = the census set for its spec | equal (sha256 `7ff92244…` S, `0de8ba6f…` sent1024s) | [IC] `build1.<arm>.id_set_sha256` |
| G1a | holds, 767,984 of 767,984 | [R] `files.G1a` |
| worker stderr: 0 "NLTK Punkt is unavailable" lines per staged file | 0 in all 17 files of each arm | [R] `files.arms.<arm>.stderr.warning_lines` |
| registry entries: `spec_hash` and `chunk_params` | `29236085` and `334fc35d`, params as frozen | [IC] `build1.<arm>.registry` |
| reused arms: live census = frozen census | S-prev 767,984; ft1024o0 439,153; ft512o0 648,801 | [R] `files.reused_census` |
| re-embed (S-prev) and model ids | min cosine 0.99999942, 0 below 0.999; ids equal | [R] `files.reembed`; [IC] `reembed_S_prev` |
| reranker window at the run = frozen W | 4,096 = 4,096 | [R] `W`; [IC] `retrieval_run.W_probe` |
| retrieval rows: 2,437 × arms per setting, no missing, failed or duplicate row; one server version | 53,614 calls, all ok | [IC] `retrieval_run.per_setting`; [R] `settings.<s>.server_versions` |
| decision set n = 2,035 and sensitivity n = 2,335 by id hash | pass | [R] `settings.<s>.n_decision`, `.n_sensitivity` |
| provenance: clean tree, no untracked files, a commit | pass | [R] `harness_provenance` |
| cross-check: `decision.json` estimate = D to 4 decimals | match, all four settings | [R] `settings.<s>.cross_check.d_match` |
| build 2 (flags): receipts, counts, determinism | valid, deterministic, both arms | [R] `build2.per_arm`; [IC] `build2.<arm>` |

## Power, as planned against what was observed (PREREG §5; [PWR])

- **H1.** Planned at discordance π = 0.10, where non-inferiority at 2.0 has power 0.81 if the arms are truly equal
  and 0.30 if sent1024s is truly 1 point worse. The planned half-width was 1.37 points. Observed: π = 0.0845 and
  half-width 1.25 ([R] `settings.a.D`). The observed difference, −2.85, lies beyond the margin. The failure is not
  the underpowered kind that fixed addition 2 marks as unresolved: the discordance is under 0.15, and the interval
  excludes 0.
- **HB.** As PREREG §3.2 predicted, HB acts as a superiority test. k\* came out as 9, not 10, so the hurdle was S's
  gain from k = 5 to 9: 2.65 points, from 82.90 % to 85.55 %‡. Observed D_B = −5.50.
- **The prior.** The exploratory fixed-token result was −0.29 at equal depth and −4.18 at the nominal pair (PREREG
  §1.2). This run re-measured the fixed-token contrast at −0.29 (C2). The sentence-and-section spec lost more at
  1,024: −2.85 at equal depth and −5.75 at the nominal pair.

## Procedural notes

1. **The report ran once** and wrote once (17:13:37Z). Its inputs were the private manifest, [FI], and `PREREG.md`
   with `--prereg-sha256`. Its output went outside the checkout.
2. **`decide` printed one warning in each setting**: *cannot check that score excluded the noise run's subset
   (missing noise.json selected_ids_sha256)*. This is the h2h's warning (its note 3, D-5). The frozen `noise.json`
   carries no `selected_ids_sha256`. The exclusion is checked independently by the report's sets gate (n = 2,035 by
   id hash), which held ([IC] `scoring.log_non_result_lines`).
3. **`decide` ran in all four settings**, not only (a), because the report cross-checks `decision.json` in every
   setting ([IC] `scoring.decide_runs` 4).
4. **Retrieval had one operational stop and one resume**, both in setting (a). The stop came at 12:54:58Z after
   3,123 calls with 0 failures and 0 HTTP 503s, and the resume at 16:03:09Z. The other settings ran without a stop
   ([IC] `retrieval_run.stop`, `.resume`; D-R5-1, D-R5-2). Both build-2 arms stayed in setting (a) and completed.
   Resume 1 was not the third, so the build-2 arms were not left out.
5. **Collections listed** on the tenant: 46 before R1, 48 after R1, 50 after R3b ([IC] `collections_listed`). At
   this write-up all four study collections were kept, for the owner to name the ones to remove (PLAN R8).
6. **The preflight** (17:12:42Z) ran the report's checks without writing a report; it ended `ok: false` only on the
   README hash expected after the freeze-record commit ([IC] `r6_preflight`). See *Exposure* above.
7. **One question straddled the pause.** In setting (a), segment 1 wrote 447 ok rows for S and 446 for each other arm
   ([IC] `retrieval_run.stop.rows_by_arm_segment1`). For one decision-set question S was retrieved before the pause
   and the other six arms after it; S and sent1024s agree on it at hit@5, so it does not enter D's discordant set
   ([IC] `retrieval_run.pause_split.questions_with_arms_on_both_sides` 1, `.of_which_S_and_sent1024s_agree_at_hit5`
   1). For every other question all arms were retrieved in the same segment.

**Observations without study effect** (not deviations):

8. **The GoWe fleet changed after the ingests** (run notes, private). All four ingests ran on one fleet: server
   0.35.0, 10 dev workers, 8 on 0.26.1 and 2 on 0.32.0 ([IC] `gowe`). After both builds had finished, the engine moved
   to 0.36.0 and two dev workers were restarted on 0.36.0 with changed staging settings. Every time figure above comes
   from the earlier fleet. An ingest re-run on the later fleet would not be comparable and would be a deviation.
9. **Ephemeral ports in TIME-WAIT during an ingest** (run notes, private; relayed by the GoWe session). During
   sent1024s build 1's main ingest, about 13,000 of roughly 28,000 local ephemeral ports were in TIME-WAIT towards the
   dev vector store, likely because the ingest's vector-store client opens a new connection per request. No request
   failed and every receipt and count is clean. The image was frozen, so nothing was changed; connection reuse in
   that client is the indicated fix, outside this study.
10. **Engine retries.** One `ingest_shard` task of S was retried once on each build, then succeeded; stores equal
   receipts exactly ([IC] `notes`).
11. **Elasticsearch sizes move after an ingest** as segments merge, with the document count constant and 0 deleted
   ([IC] `notes`); the read used per build is D-R6-3.
12. **A capture script's store-count wait** in S build 1 compared the store with the main-shard receipts alone, not
   main plus sentinel, and ran out its retries; the counts it read were already right (767,984). It was fixed before
   sent1024s's ingest; the gate check always compared the full counts (`r2-summary.json` notes, private).
