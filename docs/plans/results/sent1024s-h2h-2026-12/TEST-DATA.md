# How the test data was generated

This document follows the data from the OA corpus to the 2,035 questions the decision was computed over. It also
follows the extracted records to the four collections this study built: S and sent1024s, two builds each. Nothing
here was made for this study except the four collections. The questions, the corpus, the extracted records and the
three reused arms belong to the OA chunking eval, its Addendum C and the adopted-spec head-to-head ("the h2h"). They
are reused unchanged and pinned by hash. The upstream chain is the h2h's, and
[`../adopted-spec-h2h-2026-11/TEST-DATA.md`](../adopted-spec-h2h-2026-11/TEST-DATA.md) §1 and §2 give it in full.
Each count here names the committed artifact or record it comes from. Private material stays in the private
experiments repository: questions, quotes, passages, per-question rows, receipts, chunk ids, configs with hosts and
paths. Its hashes are in [`frozen-inputs.json`](frozen-inputs.json) ([FI]). [R] is
[`artifacts/report.json`](artifacts/report.json) and [IC] is
[`artifacts/ingest-cost-summary.json`](artifacts/ingest-cost-summary.json).

A **question** is the unit. Each is one question with one exact answer quote from one article. On each arm it is
scored by whether the top-5 chunks from that article cover at least 90 % of the quote's characters (hit@5). The
paired difference between two arms on a question is −1, 0 or +1.

## 1. The corpus and the records (OA chunking eval, unchanged)

- **Articles.** 22,593 open-access PMC articles on bacteria and viruses. 2,600 eval articles were sampled,
  stratified by journal family × length band, plus 20,000 background articles (seed 20261104); 7 gave no extracted
  record (h2h TEST-DATA §1). Every question is searched against all 22,593.
- **Records.** Each article was extracted once into article, table and figure records: **241,930 records** in 16
  shard files, 12,292 to 17,445 per shard ([FI] `n_main_records`, `shard_records`). This is Addendum C's extract,
  which carries the `structure` key the section cuts need. The 17 shard files (16 main and the sentinel) are pinned
  by sha256 ([FI] `shards`). The operator checked all 17, and the workflow text, against the pins immediately before
  every one of the eight submissions (sentinel and main, four ingests), and every check passed ([IC]
  `input_hash_checks`; PLAN R2 step 1).
- **The sentinel shard.** 40 records from 5 articles, the OA eval's ingest test ([FI] `sentinel.n_docs`). Its
  document ids are in no main shard, so an arm's store count is the main-shard chunk count plus the sentinel's.

## 2. From articles to the decision set (OA chunking eval, unchanged)

| step | count | rule | source |
|---|---|---|---|
| eval articles | 2,600 (2,599 extracted) | stratified sample, seed 20261104 | h2h TEST-DATA §2 |
| passages | 2,592 | one passage of about 1,200 characters per eval article, grown from whole sentences inside one target section region; a seeded draw picks the region and the start sentence | h2h TEST-DATA §2 |
| questions | **2,437** | one LLM-written question and exact answer quote per passage, kept by programmatic checks only (exact substring, length bounds, no copied 4-word run, self-contained) | h2h TEST-DATA §2; [FI] `sets.all_rows` 2437 |
| clean set | 2,335 | minus ambiguous-gold items and within-record repeats | [FI] `sets.sensitivity.n` |
| **decision set** (`clean_excl_noise`) | **2,035** | minus the 300-question noise subset used to set the margins before the OA eval's freeze | [FI] `sets.decision.n` |
| sensitivity set (`clean`) | 2,335 | the clean set with the noise subset included; reported, not the decision | [FI] `sets.sensitivity` |

- **The sets are pinned** as sorted-id lists: decision n 2,035, sha256 `971bae6f…`; sensitivity n 2,335, sha256
  `d2b0f550…` ([FI] `sets`), the h2h's pins. The report recounted both in every setting, and the counts held ([R]
  `settings.<s>.n_decision` 2035, `.n_sensitivity` 2335; `settings.<s>.gates` empty).
- **All 2,437 questions were retrieved** for every arm and setting. The decision uses the 2,035 (PREREG §3.1, Q13).
- **One question per article**, so questions are the resampling unit and no cluster adjustment applies.
- **The quotes.** Short, single-span, inside one section: median 119 characters, 90th percentile 214, and 0 of
  2,035 cross a section boundary (PREREG §1.2, from the OA eval's committed aggregates). Their edges follow the
  sentence boundaries of the passage step's segmenter, `punkt-abbrev-v1` ([FI] `passages_segmenter`). Both arms of
  this study cut with the same segmenter, so the edges favour neither (PREREG §8).
- **Strata** on the decision set ([R] `settings.a.stratum_guard.tested[].n`). Journal family has 8: infectious-disease
  341, microbiology 287, molbio-immunology 263, multidisciplinary 132, other 139, plos-one 365, sci-reports 207,
  virology 301. Length band has 3: long 641, medium 783, short 611. Every stratum clears the n ≥ 30 floor; k = 11.
- **Section type of the gold passage** (reported, not tested; [R] `settings.a.section_type_D.section_type.<t>.n`):
  abstract 511, body 67, discussion 336, introduction 379, methods 368, results 374 (sum 2,035).

## 3. The arms

| arm | chunking | collection | built | chunks, sentinel included | source |
|---|---|---|---|---|---|
| **S**, build 1 | `sentence` 512 tokens, overlap 0, `size_tolerance` 0.25 (ceiling 640), `min_piece` 128, `structure_cuts sections/1` | `oa-eval-s-r2` | this study, R2 | **767,984** = 767,816 + 168 | [R] `files.arms.S`; [IC] `build1.S.counts` |
| **sent1024s**, build 1 | the same at 1,024 tokens (ceiling 1,280), `min_piece` 256 | `oa-eval-sent1024s` | this study, R2 | **561,979** = 561,859 + 120 | [R] `files.arms.sent1024s`; [IC] `build1.sent1024s.counts` |
| S, build 2 | as S | `oa-eval-s-r3` | this study, R3b | 767,984 | [IC] `build2.S.counts` |
| sent1024s, build 2 | as sent1024s | `oa-eval-sent1024s-r2` | this study, R3b | 561,979 | [IC] `build2.sent1024s.counts` |
| S-prev | as S | `oa-eval-s` | the h2h, 2026-11-11 | 767,984 | [R] `files.reused_census` |
| ft1024o0 | `fixed_token` 1,024, overlap 0 | `oa-eval-ft1024o0` | OA eval main run | 439,153 (store count; receipts 439,064) | [R] `files.reused_census`; [FI] `reused_census.note` |
| ft512o0 | `fixed_token` 512, overlap 0 | `oa-eval-ft512o0` | OA eval main run | 648,801 (store count; receipts 648,660) | same |

All arms use `Salesforce/SFR-Embedding-Mistral` 4096-d embeddings and the same reranker (`BAAI/bge-reranker-v2-m3`,
50 candidates), on the same 241,930 records and the sentinel ([FI] `model_ids`). For the reused arms, the live
census at the run equalled the census read at the freeze, with registry = Qdrant = Elasticsearch ([R]
`files.reused_census`).

### 3.1 What the census predicted, and what the builds gave

The offline census (PLAN P2) chunked the pinned shards inside the tools image `ragstack-tools-v1.6.24-b1.sif` with
the ingest's own code path, window budget 4,080 ([FI] `census.chunker`, `census.ran_in`). Its figures, per arm and
sentinel included:

| | S | sent1024s | sent1024s with `min_piece` 128 (described, not built) |
|---|---|---|---|
| distinct chunk ids | 767,984 | 561,979 | 611,800 |
| main / sentinel chunks | 767,816 / 168 | 561,859 / 120 | 611,670 / 130 |
| short pieces merged (`cuts:short_pieces`) | 60,124 | 126,629 | 56,456 |
| sibling sections merged (`cuts:sibling_merges`) | 27,656 | 65,793 | 30,983 |
| embedding tokens per chunk, median / p90 / max (main shards) | 362 / 507 / 640 | 388 / 994 / 1,280 | 347 / 984 / 1,280 |
| share of chunks over 640 / over 1,024 tokens | 0 / 0 | 25.4 % / 4.3 % | 22.1 % / 3.3 % |
| embedded tokens, total | 266,656,242 | 266,530,585 | 266,531,975 |

([FI] `census.<arm>`; tokens are the embedding model's tokenizer.) Of sent1024s's distinct chunk ids, 66.5 % are also
S chunk ids. Of S's, 48.7 % are also sent1024s's (373,711 shared; [FI] `census.cross_spec`; [R]
`files.chunk_id_overlap`). That is under the 90 % at which PREREG §5 would have had the owner told.

**Every build reproduced the census exactly.** For each arm and build, the set of distinct chunk ids in the 17
receipts, in Qdrant and in Elasticsearch equals the census set for that spec, by the sha256 of the sorted set:
`7ff92244…e9fac` for S and `0de8ba6f…3410c` for sent1024s ([IC] `build1.<arm>.id_set_sha256`,
`build2.<arm>.determinism`). The rebuilt S's set also equals the set in the h2h's S receipts, from which S-prev was
built (G1a; [R] `files.G1a`).

### 3.2 How each build was made (PLAN R1 to R3b; [IC] `build1`, `build2`, `timeline_utc`)

1. **Create.** The registry entries were created on the dev tenant with the frozen create bodies: the chunk spec and
   no `embedding` key, so the server default resolved SFR 4096-d. `spec_hash` was `29236085` for S and `334fc35d`
   for sent1024s, with the frozen `chunk_params` ([IC] `build1.<arm>.registry`, `build2.<arm>.registry`). Build 1 was
   created at 09:36:51 and build 2 at 11:10:28.
2. **Order.** One ingest at a time, never two at once: S build 1, sent1024s build 1, then (after R3's reads, on its
   own go) sent1024s build 2 and S build 2. Each ingest submitted the sentinel shard first, checked it, and then
   submitted the 16 main shards in one submission. That submission ran 33 tasks: 16 glossary, 16 `ingest_shard` and
   1 merge.
3. **Sentinel checks** (PLAN P3 rules): 168 chunks for S and 120 for sent1024s on both builds, with chunk ids equal
   to the pinned sentinel ids ([IC] `build1.<arm>.sentinel`, `build2.<arm>.sentinel`; [FI] `sentinel`).
4. **Workflow and image.** Every submission ran the h2h's study text `../adopted-spec-h2h-2026-11/ingest-bulk-h2h.cwl`
   unchanged (sha256 `b3df9591…`, [IC] `input_hash_checks`) on the tools image v1.6.24 build 1 (sha256 `ecf81440…`). Every receipt records
   segmenter `punkt-abbrev-v1`, the image commit, `image_build` 1 and the full `chunking` object, `window_budget`
   4080 included. Every staged worker stderr file holds 0 Punkt-fallback lines ([R] `files.arms.<arm>.stderr`;
   [IC] `build2.<arm>.receipt_checks`).
5. **Fleet.** All four ingests ran on one GoWe fleet: server 0.35.0, with 10 dev workers, 8 on 0.26.1 and 2 on
   0.32.0. That was the baseline read at P4 ([IC] `gowe`, `build1.<arm>.gowe.fleet`,
   `build2.<arm>.gowe.fleet_equals_build1`). The worker version of each of the 16 ingest tasks per ingest is in
   [IC] `build<b>.<arm>.gowe.ingest_run_s_by_shard`.
6. **Counts.** Per build: 17 receipts, 241,930 main documents, 0 failed, and distinct chunk ids = Qdrant =
   Elasticsearch, exactly ([R] `files.arms`; [IC] `build1.<arm>.counts`, `build2.<arm>.counts`).

### 3.3 What differs between the two decision arms

The chunk spec only: target size (512 or 1,024 tokens), hence the ceiling (640 or 1,280), and `min_piece` (128 or
256, a quarter of the target in both). Everything else is the same: the image, the code, the shards, the workflow
text, the embedding model, the server version and the fleet. Because 1,024-token chunks merge more small pieces and
sibling sections, sent1024s stores 206,005 fewer chunks and is less section-pure than a 1,024 spec with `min_piece`
128 would be (PREREG §2.1).

## 4. Retrieval (PLAN R5; [IC] `retrieval_run`)

- **Calls.** **53,614** calls to `/v1/retrieve` on the dev tenant, `top_k` 10, at most 4 in flight, every arm
  interleaved per question, settings in the order (a), (d), (b), (c). Setting (a) had 7 arms × 2,437 = 17,059 calls
  (the five reporting arms and the two build-2 arms). Each other setting had 5 arms × 2,437 = 12,185. Every call
  ended ok: 0 missing, 0 failed, 0 HTTP 503s, 0 duplicates (`per_setting`). The harness's pending count before the
  first call matched the expected count in every setting (`pending_before_first_call`).
- **Settings** ([FI] `frozen_request`): (a) `hybrid`, `rerank` true, `use_graph` false, **the decision**; (d)
  `hybrid`, no reranker; (b) `vector`; (c) `bm25`.
- **One server version** on every row: `1.6.25+67e53fd4…` ([R] `server_version`, `settings.<s>.server_versions`).
- **One stop and one resume** in setting (a), 12:54:58 to 16:03:09 ([DEVIATIONS.md](DEVIATIONS.md) D-R5-1, D-R5-2).
- **Staging.** Each of the 15 `out_dir`s received the frozen inputs as 17 symlinks to the OA eval's files, verified
  equal by sha256 to the h2h's staged entries, plus the frozen `noise.json` (sha256 pinned). This is the h2h's D-2
  rule, applied before the first call ([IC] `staging`).

## 5. Scoring (PLAN R6)

- Per question × arm × k ∈ {1, …, 10}: **hit@k** means the union of the top-k chunks from the gold record covers
  ≥ 90 % of the quote's characters. **Strict** means one chunk holds the whole quote. **ctx@k** is the sum of the
  top-k chunk lengths in chars/4, labelled estimated.
- `score` ran 11 times, all exiting 0. In each setting it scored the two-arm decision config and the five-arm
  reporting config. In setting (a) it also scored the three build-2 configs `b2-pair`, `b2-s` and `b2-sent1024s`.
  Each config keeps a question only when every arm of the config has an ok row, so n = 2,035 in every config ([R]
  `settings.<s>.n_decision`, `.n_reporting`). Before scoring, the 34 ledger copies were verified sha256-equal to their
  sources ([IC] `scoring`).
- `decide` ran on each setting's decision config, 4 runs, all exiting 0, as the cross-check of PREREG §6 ([IC]
  `scoring`).
- The frozen report script then computed every figure in [RESULTS.md](RESULTS.md), with the paired bootstrap over
  questions (10,000 resamples, seed 0). It ran once.

## What a different site would need

- The 22,593 articles (PMC OA; the manifest and the id list are private) and Addendum C's extract (241,930 records
  with `structure`, 16 shards and the sentinel, hashes pinned). The 2,437 questions with their quotes and audit
  flags (private; the decision and sensitivity id lists pinned by hash).
- The tools image `ragstack-tools-v1.6.24-b1.sif` (sha256 pinned), the h2h's study workflow text, a GoWe engine and
  worker group, and a RAGStack server at v1.6.25 with SFR-Embedding-Mistral (4096-d) and bge-reranker-v2-m3 at a
  4,096-token window.
- The code at the freeze commit (`python/scripts/eval/oa_chunk_eval/`, `report.py` beside this file) and the 15
  configs and four frozen `noise.json` files (private; sha256 pinned in [FI]). No LLM, judge or gateway is needed.
