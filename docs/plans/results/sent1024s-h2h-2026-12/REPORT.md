# Report: can a section-aware 1,024-token chunking replace the adopted 512 spec?

A confirmatory head-to-head, run 2026-12-09. The chunking the project adopted as its default (**S**, sentence chunks
of 512 tokens with section cuts) was tested against the same spec at 1,024 tokens (**sent1024s**), on the OA
chunking eval's 2,035 decision-set questions, with every store and ingest cost measured on two builds of each arm.
This is the reader's version: hypothesis, short results, how it was tested, results, conclusion. The record it reads
from is [RESULTS.md](RESULTS.md), which has the decision sentence verbatim, every table, the gates and the cost
record. Its sources are [`artifacts/report.json`](artifacts/report.json) ([R]) and
[`artifacts/ingest-cost-summary.json`](artifacts/ingest-cost-summary.json) ([IC]). How the test data was made is in
[TEST-DATA.md](TEST-DATA.md). Deviations are in [DEVIATIONS.md](DEVIATIONS.md). Unlike those record files, this
report is revised in place, as a paper is, and must read as finished whenever it is read.

## 1. Hypothesis

**The question.** S is `sentence` chunking at 512 tokens, overlap 0, with a size tolerance of 0.25 (ceiling 640),
pieces under 128 tokens merged, and section boundaries as cut points ([`docs/CHUNKING.md`](../../../CHUNKING.md)
§ *The adopted default*). It won its place in the adopted-spec head-to-head. A larger chunk would store fewer
vectors and a smaller index. The only 1,024-against-512 evidence on this question set was exploratory and
fixed-token, without section cuts: a near tie at equal depth (−0.29 hit@5 points) with 32 % fewer chunks, at twice
the returned text (PREREG §1.1). So: is the same sentence-and-section spec at 1,024 tokens (ceiling 1,280,
`min_piece` 256, the owner's choice) at least as good as S for retrieval, and what does it save?

**The hypotheses as tested** (PREREG §1.2, §4). Setting (a) is hybrid retrieval with the reranker, the production
path. The metric is hit@5 on the decision set, n = 2,035. Intervals come from a paired bootstrap over questions,
10,000 resamples, 95 % two-sided.

- **H1 (non-inferiority at equal depth).** The lower bound of D = hit@5(sent1024s) − hit@5(S) is at or above −2.0
  points, and no stratum (8 journal families, 3 length bands) fails the Bonferroni guard.
- **E (the incumbent better at equal depth).** The lower bound of S − sent1024s is above 0. This step stops the
  cost order from clearing an arm that is measurably lower inside the margin.
- **The cost check (order B).** Among arms the retrieval steps cannot separate, the one with fewer stored chunks
  wins.
- **HB and E_B (equal context), a qualifier.** These compare sent1024s at k = 5 with S at k\*, the depth at which S
  returns about as much text. They fix the wording of a clearing and do not change the decision (owner, Q1).

**The decision rule, fixed before any sent1024s number existed.** A gate fails → GATE-NOT-EVALUABLE, and S stays.
H1 fails → **S stays**. E holds → S stays. sent1024s not cheaper → S stays. Otherwise **sent1024s is cleared to
replace S**, qualified by HB and E_B. Frozen 2026-12-09 at `cef02bab` (PREREG sha256 `dd7f7530…c2c3`, signed tag
`prereg-sent1024s-h2h-2026-12`), with nine owner decisions recorded in PREREG §10. The analyst had seen S's and the
fixed-token arms' results on this question set (the fourth use of it). The prior said a per-slot tie was likely and
an equal-context loss very likely.

## 2. Results summary

**Decision: S stays** (row 7: H1 fails). No gate fired. The gate form of the rule and cost order C, printed as
information, also give S stays, and build 2 agrees with build 1.

- **Rates.** In setting (a), hit@5 was **82.90 %** under S and **80.05 %** under sent1024s ([R]
  `settings.a.hit5`).
- **What one point means.** One hit@5 point is 1 % of the 2,035 questions, about 20 questions. S reaches the quote
  on 1,687 questions and sent1024s on 1,629. They differ on 172 questions: S alone on 115, sent1024s alone on 57.
  The net 58 questions are **D = −2.85 points** (82.90 % → 80.05 %), with a 95 % interval of **[−4.13, −1.62]**,
  about −84 to −33 questions ([R] `settings.a.D`; counts derived from the rates and the discordance).
- **Tests.** Non-inferiority at 2.0 points fails: the lower bound, −4.13, is below −2.0. The stratum guard fails on
  length band *medium* (n 783, −3.07, Bonferroni upper bound −0.13). The interval lies wholly below zero: in the
  production setting **sent1024s is measurably worse per result slot**. The reverse test E holds, S − sent1024s =
  +2.85 [+1.62, +4.08], though the frozen sequence stopped before it.
- **At equal context it is worse still.** sent1024s returns 1.86 times S's text at k = 5. Against S at k\* = 9,
  where the two return about the same text (ratio 1.05), D_B = −5.50 [−6.83, −4.23]. At a 2,000-token budget, the
  context S delivers at k = 5, the difference is −11.06 [−12.68, −9.43].
- **What it would have saved.** 26.8 % fewer stored chunks (561,979 against 767,984), 25.8 % less Qdrant disk
  (10.55 against 14.22 GB), 7.7 % less Elasticsearch store, 15.0 % less ingest wall time and 4.1 % less ingest task
  time. All are separated from the build-to-build spread. Embedded tokens are equal to 0.05 %. It costs **84 % more
  reranker input per returned passage** (751 against 408 tokens) and 86 % more context per query.
- **Replication and continuity.** Build 2 of both arms gave D₂ = −2.85 [−4.13, −1.62], the same as build 1, with
  identical chunk-id sets. The rebuilt S equals the h2h's S chunk for chunk (G1a). It retrieves like it too:
  +0.05 [−0.15, +0.29] (G1b).
- **The reranker window is not the mechanism.** No returned passage of either arm exceeds the 4,096-token window,
  in any setting.

The result is about **hit@5 on short, single-section quotes**. It does not speak to long answers or answers that
span sections, the place where a larger chunk would be expected to help most.

## 3. How it was tested

- **Questions.** The OA chunking eval's decision set: 2,035 questions. Each is an LLM-written question with an exact
  answer quote (median 119 characters, none crossing a section boundary) from one passage of about 1,200 characters
  in one article, kept by programmatic checks and a gold audit. One question per article. All 2,437 selected
  questions were retrieved. The sensitivity set (2,335) is reported beside the decision set. Full chain:
  [TEST-DATA.md](TEST-DATA.md) §2.
- **Corpus.** 22,593 PMC open-access articles on bacteria and viruses, extracted into 241,930 article, table and
  figure records in 16 shards, the same text in every arm. About 20,000 articles hold no question.
- **Arms.** The two decision arms were built for this study, on one tools image (v1.6.24 build 1), one workflow
  text, one server version (v1.6.25) and one GoWe fleet, one ingest at a time. Each was built **twice**: build 1 is
  primary and carries every test, build 2 gives the cost spread and a replication figure. Each build's chunk ids
  equal those of an offline census run inside the same image. Three arms were reused and re-retrieved: the h2h's S
  collection (S-prev, the continuity check) and the OA eval's fixed-token ft1024o0 and ft512o0 (the secondary
  contrasts). Embeddings are SFR-Embedding-Mistral 4096-d. The reranker is bge-reranker-v2-m3, scoring 50
  candidates at a 4,096-token window.
- **Retrieval.** 53,614 calls, `top_k` 10, at most 4 in flight, arms interleaved per question, on one server
  version. Settings: (a) hybrid + reranker, the decision; (d) hybrid without the reranker; (b) vector only; (c) BM25
  only.
- **Metric and tests.** hit@k means the top-k chunks from the gold article cover ≥ 90 % of the quote, scored at
  k = 1…10. The paired bootstrap is as above. Non-inferiority is followed by its reverse on the same contrast, which
  needs no multiplicity correction, with a Bonferroni stratum guard over 11 strata. Equal context: k\* minimises the
  gap between S's ctx@k and sent1024s's ctx@5, and a depth-matched test is used when the context ratio R lies in
  0.80–1.25 (it did, in every setting). A token-budget metric, hit @ l tokens, is secondary. Context is
  estimated as chars/4. The secondary contrasts C1 (sent1024s − ft1024o0) and C2 (ft1024o0 − ft512o0) carry a Holm
  family per setting and decide nothing.
- **Cost.** Stored chunks, Qdrant points and on-disk bytes, Elasticsearch size, GoWe wall and task time, embedding
  tokens, reranker input tokens and context per query, per build. A saving is called only when the two arms'
  build ranges do not overlap.
- **Gates.** Receipts complete with 0 failed documents; the sentinel at its pinned count; distinct chunk ids =
  Qdrant = Elasticsearch, and = the census set; the rebuilt S = the h2h's S chunk for chunk (G1a); spec, segmenter
  and image on every receipt; zero Punkt-fallback lines in every worker stderr; the shard and workflow hashes; the
  reused arms' census; a 200-chunk re-embed of S-prev; model ids; the reranker window; one server version; the
  decision set by id hash; the harness's `decision.json` as a cross-check of D; a clean tree. **None fired.**
- **Power.** At the planned discordance of 0.10, non-inferiority had power 0.81 if the arms were truly equal and
  0.30 if sent1024s were truly 1 point worse ([`power.json`](power.json)). The observed discordance was 0.085.
- **Exposure.** Until the frozen script wrote its output, the operator read only row counts and statuses of the
  retrieval ledgers. The `score` and `decide` logs were read with their result lines filtered out.

## 4. Results

**The decision cell** (tested; setting (a), n = 2,035; [R] `settings.a`):

| contrast | point | 95 % interval | reading |
|---|---|---|---|
| D = sent1024s − S, hit@5 | **−2.85** (82.90 % → 80.05 %) | [−4.13, −1.62] | H1 fails (lower bound < −2.0); interval wholly below 0 |
| stratum guard on D | length band *medium*: −3.07 (n 783) | Bonferroni [−6.13, −0.13] | fails |
| E = S − sent1024s | +2.85 | [+1.62, +4.08] | holds (not reached by the sequence) |
| D_B, sent1024s @5 − S @9 (k\* = 9, R = 1.05) | −5.50 | [−6.83, −4.23] | HB fails, E_B holds (qualifier) |
| D_10, sent1024s @5 − S @10 | −5.75 | [−7.08, −4.47] | printed beside HB |
| D_T, hit at 2,000 est. tokens (secondary) | −11.06 (81.47 % → 70.42 %) | [−12.68, −9.43] | evaluable |

**Descriptives, setting (a)** ([R] `settings.a.descriptive`). sent1024s is lower at every depth. hit@1 is 56.27
against 60.44 (−4.18). hit@10 is 84.62 against 85.80 (−1.18). The gap narrows with depth because each sent1024s slot
carries more text. Strict single-chunk containment at 5 is 80.05 against 82.70. *discussion* (−5.36, n 336) and
*methods* (−3.53, n 368) lose the most among section types. All 11 strata have a negative point.

**The four settings** (D tested in (a) only; the rest reported; [R] `settings.<s>`):

| setting | S | sent1024s | D | D_B (k\*) | sequence would give |
|---|---|---|---|---|---|
| (a) hybrid + reranker | 82.90 | 80.05 | −2.85 [−4.13, −1.62] | −5.50 (9) | **S stays** |
| (d) hybrid, no reranker | 67.22 | 67.47 | +0.25 [−1.28, +1.77] | −6.54 (8) | cleared at equal depth only; S better at equal context |
| (b) vector only | 59.12 | 55.14 | −3.98 [−5.65, −2.36] | −9.58 (7) | S stays |
| (c) BM25 only | 56.31 | 59.90 | +3.59 [+2.31, +4.86] | −1.67 (8) | cleared at equal depth only (superior per slot); S better at equal context |

Two secondary settings disagree with (a), as PREREG §3.1 requires to be stated. Without the reranker (d) the arms tie
per slot. Under BM25 alone (c), sent1024s is better per slot. In both, S is measurably better once the two arms return
the same amount of text. The reranker gains less for sent1024s (+12.6 points over (d)) than for S (+15.7), which is
how a per-slot tie becomes a per-slot loss. Truncation is not the cause: the longest returned pair is 1,423 reranker
tokens, a third of the window. Vector-only retrieval (b) loses at equal depth too. **In no setting does sent1024s
match S at equal context.**

**Secondary contrasts** (Holm over {C1, C2} per setting; [R] `settings.<s>.contrasts`). C1, sent1024s − ft1024o0, is
+3.39 [+1.87, +4.91] in (a) and Holm-significant in (a), (d) and (b). At 1,024 tokens, sentences and section cuts beat
plain windows. C2 re-measured the exploratory fixed-token size contrast exactly as the OA eval had it: −0.29 in (a).
C3, the difference of differences, is −2.56 [−4.42, −0.69] in (a), descriptive. Doubling the chunk size costs the
sentence-and-section spec more than it costs fixed-token chunking.

**Cost** (descriptive; build 1, with the build-2 value where it differs; [R] `cost`):

| quantity | S | sent1024s | sent1024s / S | separated from the spread |
|---|---|---|---|---|
| stored chunks (= Qdrant points = Elasticsearch docs) | 767,984 | 561,979 | 0.732 | yes (lower) |
| Qdrant on disk, GB | 14.22 (14.21) | 10.55 (10.54) | 0.742 | yes (lower) |
| Elasticsearch primary store, GB | 1.320 (1.311) | 1.218 (1.215) | 0.923 | yes (lower) |
| ingest wall time, s | 2,431 (2,322) | 2,065 (2,032) | 0.850 | yes (lower) |
| ingest task time, s | 16,414 (16,649) | 15,740 (15,448) | 0.959 | yes (lower) |
| embedding tokens | 266,656,242 | 266,530,585 | 0.9995 | yes, by 0.05 % |
| reranker input per returned passage, tokens | 408 | 751 | 1.840 | yes (**higher**) |
| context per query at k = 5, est. tokens (a) | 2,016 | 3,742 | 1.856 | (one value per arm) |

Two builds give a range, not a variance. With no true difference, two ranges separate by chance one time in three, so
"separated" means only that the difference is larger than the spread observed.

## 5. Conclusion

**Shown.** On short, single-section quotes, with the production retriever (hybrid plus the cross-encoder reranker),
the sentence-and-section spec at 1,024 tokens is **measurably worse** than at 512. It reaches the quote in the top 5
for 2.85 points fewer of the 2,035 questions (82.90 % → 80.05 %), with an interval of 1.62 to 4.13 points. It is not
merely unproven non-inferior. The frozen sentence's stock clause "this is not evidence that sent1024s is worse"
belongs to the general row 7 template; on these numbers the data do show it worse at equal depth. Given the same
amount of text it is 5.5 points worse, and in every retrieval setting S wins at equal context. The result replicated
on an independent second build of both arms. The rebuilt S is chunk for chunk the S of the record.

**Not shown.** Anything about long answers or answers that span sections. Every question here is a short quote cut
inside one section, the case where a larger chunk has the least to offer. This study cannot say whether sent1024s
would help a reader that needs a whole section, or a generator judged on answers; no answer was generated or judged.
It also cannot say why the reranker favours the shorter chunks. Truncation is ruled out, but nothing else was
tested.

**What it means for the adopted default: S stands.** The pre-registered decision is *S stays*. The savings are real
and measured: about a quarter fewer vectors and a quarter less vector-store disk, with somewhat shorter ingests. But
on this evidence they buy a retrieval loss in the production setting, and they are paid back in 84 % more reranker
input and 86 % more context per query. A deployment that retrieves with BM25 alone (setting (c)) is the one place
where sent1024s scores better per slot, and even there S is better at equal context. A larger default chunk for this
corpus would need different evidence, from questions whose answers are long or cross sections, under its own
pre-registration.

## Notes on the run

Observations, not deviations. None touches a figure above. The deviations are in [DEVIATIONS.md](DEVIATIONS.md):
the reranker probe limit re-based under load at the one resume (D-R5-1), the three-hour pause before that resume
(D-R5-2), the operator's choice of population for the reranker-input row (D-R6-1), and the embedding-token check on
exported chunks that was not made separately (D-R6-2).

- **The GoWe fleet changed after the ingests.** All four ingests ran on one fleet: server 0.35.0, 10 dev workers, 8
  on 0.26.1 and 2 on 0.32.0, the baseline read before the freeze ([IC] `gowe`). After both builds had finished, the
  engine moved to 0.36.0, and two dev workers were restarted on 0.36.0 with changed staging settings. Every time
  figure in the cost table comes from the single earlier fleet, so the times are comparable with each other. An
  ingest re-run on the later fleet would not be comparable and would have to be recorded as a deviation.
- **Ephemeral ports in TIME-WAIT during an ingest.** During sent1024s build 1's main ingest, the GoWe session saw
  about 13,000 of roughly 28,000 local ephemeral ports in TIME-WAIT towards the dev vector store. The likely cause is
  the ingest's vector-store client opening a new connection per request. No request failed, and every receipt and
  count is clean. The image was frozen, so nothing was changed during the study. Connection reuse (keep-alive) in
  the ingest's vector-store client is the indicated fix, outside this study.
- **Engine retries.** One `ingest_shard` task of S was retried once by GoWe on each build, then succeeded. Stores
  equal receipts exactly on every build ([IC] `notes`).
- **Elasticsearch sizes move after an ingest** as segments merge. Each figure is the one read after a refresh, or
  after the index had settled, with the document count constant and 0 deleted ([IC] `notes`).
- **A capture script's store-count wait** in S build 1 compared the store against the main-shard receipts alone, not
  main plus sentinel, and so ran out its retries. The counts it read were already the right ones. The script was
  fixed before sent1024s's ingest; the gate check itself always compared the full counts.
