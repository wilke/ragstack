# Pre-registration: a section-aware 1,024-token chunking (sent1024s) head-to-head with the adopted 512 spec (S) — v9, frozen 2026-12-09

STATUS: **FROZEN 2026-12-09, at the commit that `README.md`'s freeze statement and the signed tag
`prereg-sent1024s-h2h-2026-12` name.** (This file cannot state the hash of the commit that contains it.) Nothing in §7 runs before the
record-the-freeze commit of §9, and nothing in `PLAN.md` that touches live infrastructure runs without the
owner's go for that step. This file is record and is never edited; changes go to `DEVIATIONS.md`. Every owner decision is recorded in §10, with the
reasoning in `OPEN-QUESTIONS.md`; **no owner question is open.** History: v2 addressed two independent
reviews of v1 (14 and 11 findings); v3 to v6 recorded the owner's decisions of 2026-12-08 and two
confirmation reviews; v7 applied the two final reviews of v6; v8 closed the wording gaps found while the
report script was written (so that the code follows this text) and wrote in what the pre-freeze steps P1
to P3 measured; v9 applies the pre-freeze reviews: the census runs inside the tools image and its figures
are the in-image ones, the ninth owner decision, the fleet across the reboot, and the pin on the `chunk`
object. In this file "build 1" and "build 2" always
mean the first and second ingest of an arm (§2.4); the tools image is always called **v1.6.24-b1**.

This study is modelled on the adopted-spec head-to-head (`../adopted-spec-h2h-2026-11/PREREG.md`, called
"the h2h" below): the same questions, settings, margin, bootstrap and gates. Every difference from it is
listed in §1.3.

Private material (questions, quotes, passages, per-question rows, configs with addresses and paths) stays in
the private experiments repository. This file carries aggregates, file names and hashes only.

**Sources for earlier numbers.** Every number quoted from an earlier study names a committed file and key:

| tag | file |
|---|---|
| [H2H] | `../adopted-spec-h2h-2026-11/artifacts/h2h-report.json` |
| [H2H-ING] | `../adopted-spec-h2h-2026-11/artifacts/ingest-gates-summary.json` |
| [H2H-FI] | `../adopted-spec-h2h-2026-11/frozen-inputs.json` |
| [OA] | `../oa-chunking-eval-2026-10/artifacts/oa-eval-aggregates.json` |
| [PWR] | `power.json` beside this file (it reads [H2H] and [OA] and records their sha256) |

## 1. Question and hypotheses

### 1.1 The question

Is a section-aware 1,024-token version of the adopted chunking spec non-inferior to the adopted 512-token
spec for retrieval, and what does it save?

| name | chunking | status |
|---|---|---|
| **S** | `sentence`, 512 with `size_unit tokens`, overlap 0, `size_tolerance` 0.25 (ceiling 640), `min_piece` 128, `structure_cuts sections/1` | the adopted default (`docs/CHUNKING.md` § *The adopted default*); the incumbent |
| **sent1024s** | the same spec at 1,024: `sentence`, 1024 tokens, overlap 0, `size_tolerance` 0.25 (ceiling 1,280), `min_piece` 256 (owner, Q2), `structure_cuts sections/1` | the challenger; never built |

**Why this test.** The only 1,024-vs-512 comparison on this question set is exploratory and used fixed-token
chunks without section cuts: ft1024o0 against ft512o0. Under hybrid + reranker hit@5 was 76.66 % against
76.95 % of 2,035 questions, a difference of −0.29 points with a 95 % interval of −1.82 to +1.23 ([OA]
`settings.a.arms.ft1024o0.hit@5`, `.ft512o0.hit@5`, `contrasts.ph_C_a_size_ft1024o0_minus_ft512o0`). The
other settings split by retriever: −5.80 [−7.67, −3.93] under vector only, +2.36 [+0.64, +4.08] under hybrid
without the reranker, +5.31 [+3.78, +6.83] under BM25 only ([OA] `contrasts.ph_C_{b,d,c}_size_ft1024o0_minus_ft512o0`).
ft1024o0 stored 439,064 chunks against 648,660 for ft512o0, 32 % fewer ([OA] `chunk_counts.arms.*.chunks`),
and returned twice the context at k = 5: 4,600.8 estimated tokens against 2,299.9 ([OA] `posthoc_ctx_tokens@5.a`).
None of this was measured for the adopted sentence-and-section spec, and the 2× context was never matched.

### 1.2 Hypotheses (setting (a), decision set n = 2,035)

Throughout, one hit point is 1 % of the 2,035 decision-set questions ([H2H] `settings.a.n_decision`), about
20 questions.

- **H1 (non-inferiority at equal depth).** D = hit@5(sent1024s) − hit@5(S). The lower bound of D is ≥ −2.0
  points, the margin M_ni of the OA eval and the h2h ([OA] `noise_run.settings.a.margins.M_ni`), and the
  stratum guard of §4.1 holds.
- **HB (non-inferiority at equal context).** D_B = hit@5(sent1024s) − hit@k\*(S), where k\* is the depth at
  which S returns about as much text as sent1024s does at k = 5 (§3.2; k\* = 10 when the ratio is 2). The
  lower bound of D_B is ≥ −2.0 points. **Because S gains hits between k = 5 and k\*, HB is in effect a
  superiority test at equal depth** (§3.2, §5).
- **E_B (the incumbent is better at equal context).** lower(−D_B) > 0, that is, lower(hit@k\*(S) −
  hit@5(sent1024s)) > 0. E_B is always tested on the contrast HB uses, the fallback's included (§3.2).
- **E (the incumbent is better at equal depth).** lower(S − sent1024s) > 0 at hit@5. It stops the cost order
  from handing the result to an arm that is measurably lower inside the margin.
- **H2 (superiority).** lower(D) > 0. Reported; it changes the wording, not the decision under cost order B.

**`HB_ROLE` = qualifier (owner decision 2026-12-08, Q1).** HB and E_B are computed and printed in every
case and fix the wording of the sentence; they do not change the decision. The alternative, HB and E_B as
steps of the sequence (`HB_ROLE` = gate), is not operative; what it would have decided is computed from the
same numbers and printed in the sentence as information (§4.5).

The decision maps to {**S stays** the adopted spec, **sent1024s is cleared to replace S**};
a clearing can carry the qualifier *at equal depth only*.
GATE-NOT-EVALUABLE leaves S as it is. Adopting a cleared sent1024s remains an owner act; the cost table of
§4.4 goes with the decision sentence.

**Declared exposure.** This is the fourth use of the question set (main run, Addendum C, the h2h). The
analyst has seen S's per-question results and both fixed-token arms' results on it. The exploratory size
result above is the known prior: near zero at equal depth, and −4.18 points when ft1024o0 at k = 5 is set
against ft512o0 at k = 10 (76.66 − 80.84; [PWR] `references.fixed_token_prior.ft1024o0_hit5_minus_ft512o0_hit10`,
a point difference with no interval). This file fixes the rule before any sent1024s number exists.
That prior also says what to expect of HB: it is likely to fail.

**What this test can and cannot show.** It can show whether sent1024s reaches a short gold quote in the top
5 as often as S, at equal depth and at equal context, on the same questions, corpus, embedder and reranker.
**All questions are short quotes cut inside one section**: 0 of 2,035 quotes cross a section boundary and the
median quote is 119 characters, 90th percentile 214 ([OA] `construction.gold_quote_crosses_section_boundary`,
`.gold_quote_chars`). The study therefore cannot speak to long answers or to answers that span sections,
which is where a larger chunk would be expected to help most. It measures retrieval only; no answer is
generated or judged.

### 1.3 What differs from the h2h, and why

| h2h | here | why |
|---|---|---|
| incumbent ft512o64s, challenger S | incumbent S, challenger sent1024s | the question |
| reused arms + two new | **both decision arms built fresh on one tools image and one server version**; the h2h's S collection is re-retrieved as a continuity arm (§2.2) | cost is a study question, and cost figures from builds a month apart are not comparable |
| S-regex arm, H3 | dropped | answered by the h2h; both arms assert Punkt (§6) |
| the ctx@5 rule raises H1's threshold to +2.0 when an arm returns > 1.5× the baseline's context | **replaced by HB** (§3.2); the rule's verdict is printed, not applied | at 1,024 tokens the rule fires by construction (the fixed-token ratio was 2.0, [PWR] `references.fixed_token_prior.ctx_tokens5_ratio_ft1024o0_over_ft512o0`) and would turn the non-inferiority question into a +2.0 superiority test; HB reports the rule's concern directly, as a required qualifier of the sentence (owner, Q1, Q5) |
| scoring depths k ∈ {1, 5, 10} | k ∈ {1, …, 10} | HB and the token-budget metric need every depth; hit@1, @5 and @10 are unchanged by the extra depths |
| no test at equal context | HB and its reverse E_B, as required qualifiers of the sentence (`HB_ROLE` = qualifier; owner, Q1) | the owner approved reporting the equal-context comparison and ruled that it does not gate |
| gate G1: ft512o64s − ft512o64 > 0 | G1a build identity (gate) and G1b retrieval continuity (flag) against the h2h's S (§6) | both decision arms are fresh, so drift cannot bias their paired difference; what needs showing is that this S is the S of the record |
| no reranker check | a pre-freeze reranker truncation measurement (§3.3) | a possible mechanism named and not verified by the OA eval's post hoc analysis |
| cost order decides ties; stored chunks only | the same order B, plus a measured cost table (§4.4) | "what does it save" |
| one build per new arm | **two builds per decision arm**; build 1 is primary, build 2 descriptive (§2.4; owner, Q7) | one build gives no spread for the cost figures |

## 2. Arms

### 2.1 The decision arms

| arm | spec | registry id on `<dev tenant>` | `spec_hash` |
|---|---|---|---|
| **S** | `{"method": "sentence", "size": 512, "overlap": 0, "params": {"size_unit": "tokens", "size_tolerance": 0.25, "min_piece": 128, "structure_cuts": "sections/1"}}` | `oa-eval-s-r2` | `29236085` ([H2H-FI] `chunk_spec.registry_entry.spec_hash`) |
| **sent1024s** | `{"method": "sentence", "size": 1024, "overlap": 0, "params": {"size_unit": "tokens", "size_tolerance": 0.25, "min_piece": 256, "structure_cuts": "sections/1"}}` | `oa-eval-sent1024s` | `334fc35d` |

Both: `Salesforce/SFR-Embedding-Mistral`, 4096-d, resolved from the tenant's default (no `embedding` key in
the create body, as in the h2h); the same reranker; the same 241,930 extracted records with `structure`
([H2H-FI] `n_main_records`) plus the 40-document sentinel shard.

**The arm can be expressed as a chunk spec (checked 2026-12-08, offline, no service).**
`SentenceChunker(1024, 0, max_tokens=4080, token_counter=<a token counter>, size_unit="tokens",
structure_cuts="sections/1", size_tolerance=0.25, min_piece_tokens=256)` constructs (`size_unit="tokens"`
needs the counter; the check used a stand-in counter), and `sentence_tolerance_provenance` returns
`{v 1, method sentence, chunk_size 1024, size_tolerance 0.25, min_piece 256, ceiling 1280, window_budget
4080}`. `min_piece` must lie in 0…`chunk_size` (`chunker_config._size_tolerance_from_params`), and the ceiling
is ⌊1024 × 1.25⌋ = 1,280, under the 4,080-token window budget the h2h receipts recorded ([H2H-FI]
`chunk_spec.receipt_chunking.window_budget`), so nothing is clamped. The check gave the same result on this
worktree's commit and on a tree extracted from tools tag v1.6.24.

**What was compared between v1.6.24 and `main`, and what differs.** `git diff --stat v1.6.24 HEAD` over
`python/ragstack/ingestion/`, `python/ragstack/provenance.py` and `python/scripts/ingest_shard.py`: of the
files that set chunk boundaries and ids, `chunkers.py` (the chunker, `sentence_spans`, the merge, the chunk
id), `structure.py` (`cut_segments`), `tokenization.py`, `provenance.py` and `ingest_shard.py` are
identical. `chunker_config.py` **differs**: `GOWE_STRUCTURE_MARKERS_SUPPORTED` is `False` at v1.6.24 and
`True` on `main` (with its comment); that constant governs whether the API accepts a marker collection for
GoWe, not how a document is cut. Other files under `ingestion/` also differ (`jats.py`, `jats_structure.py`,
`loaders.py`, `enrich.py`, `doi_metadata.py`, `gowe_backend.py`, `gowe_client.py`, `retry.py`,
`work_identity.py`); they are on the extraction and dispatch side, and this study ingests the pinned,
already extracted shard files inside the v1.6.24 image. The ingest does not depend on this comparison: the
image runs its own code, and gate G1a (§6) checks the outcome. The offline census (PLAN P2) runs
**inside the tools image `ragstack-tools-v1.6.24-b1.sif`**, with the image's own code and libraries, and
pins the window at 4,080. Identical source is not enough: the sentence segmenter's library version is part
of what cuts a document (§3.3, the note on the first census run).

**How the hash is computed.** `spec_hash` = the first 8 hex digits of
`sha1("<model>|<dim>|<chunk descriptor>")` (`ragstack.provenance.spec_hash`), with the descriptor from
`ragstack.provenance.chunk_descriptor(method, size, overlap, params)`: for sent1024s,
`sentence/1024/0/{"min_piece":256,"size_tolerance":0.25,"size_unit":"tokens","structure_cuts":"sections/1"}`.
The same two functions give `29236085` for S's spec, the value the h2h's registry entry recorded, so the
offline computation matches the server's. The command and its output are committed with
`frozen-inputs.json` (`spec_check`, from a clean tree; PLAN P4). The registry entry created at the run must
show the frozen hash (gate, §6).

**`min_piece`: 256 (owner decision 2026-12-08, Q2).** Reasons: (1) S's 128 is not a free-standing number, it is
the code's default fraction, a quarter of the target (`chunkers.default_min_piece`, `MIN_PIECE_FRACTION`
0.25), and it is what the API records when a create sends `size_tolerance` alone; "the adopted spec scaled to
1,024" is therefore 256, and 256 is the spec an operator gets by changing only the size. (2) It keeps the
geometry of S: `min_piece` is one fifth of the ceiling in both arms. (3) With 128 at a 1,024 target, pieces of
128 to 255 tokens would stand alone at an eighth to a quarter of the target and take top-k slots. The cost of
256: more short sibling sections are merged into one chunk (the receipts count them as
`cuts:sibling_merges`), so the arm is slightly less section-pure than with 128. The pre-freeze census
(`PLAN.md` step P2) chunks the corpus under both values and reports the share of chunks that differ and the
truncation share under each, as a description of what the choice changed. Only 256 is built.

**Images and workflow text.** Both arms are built from the stamped tools image `ragstack-tools-v1.6.24-b1.sif`
([H2H-FI] `images.S`: sha256 `ecf81440…`, commit `5d65bead…`, image build number 1, `punkt-abbrev-v1`), the image the h2h's
S was built on and the one `cwl/ingest-bulk.cwl` on `main` still names. Both are submitted directly on the
h2h's study workflow text, `../adopted-spec-h2h-2026-11/ingest-bulk-h2h.cwl`, unchanged (sha256 `b3df9591…`,
[H2H-FI] `workflow_texts.S.sha256`), which stages every ingest task's full stderr out as a file. The file is
referenced, not copied. (owner decision 2026-12-08, Q7: this image for every build.)

### 2.2 The other arms (retrieval only; none enters the decision)

| arm | what | role |
|---|---|---|
| **S-prev** | the h2h's S collection, 767,984 chunks ([H2H] `files.arms.S.census.distinct_chunk_ids`), built 2026-11-11 | continuity: G1a, G1b (§6) |
| **ft1024o0**, **ft512o0** | the OA eval's fixed-token arms | secondary: what sentences and sections add at 1,024 (sent1024s − ft1024o0), and a re-measurement of the exploratory size contrast on this run's server (settled by the drafter, Q8) |

Each exists only if its collection is still on `<dev tenant>` with its recorded store count; that is read
at the freeze. For the two fixed-token arms two counts exist and both are right: the 16 main-shard receipts
sum to 439,064 (ft1024o0) and 648,660 (ft512o0) chunks ([OA] `chunk_counts.arms.*.chunks`, the figures §1.1
quotes), while the stores hold 439,153 and 648,801, because they also hold the OA eval's sentinel and
timing test chunks ([OA] `chunk_counts.store_counts_note`, `chunk_counts.what`). The identity and census
checks of this study pin the **store counts**, since that is what a live count returns. A missing reused arm drops the contrasts that use it and nothing else.

### 2.3 Reuse or rebuild S: rebuild, and keep the old collection as a check

| | reuse the h2h's S collection | rebuild S beside sent1024s |
|---|---|---|
| retrieval comparison | valid under the h2h's gates: every arm re-retrieved on one server version, 200 chunks re-embedded at cosine ≥ 0.999 | valid by construction: one image, one embedding endpoint state, one day |
| risks | the re-embed gate samples 200 of 767,984 vectors; the store has aged a month (segment merges, optimizer state), so on-disk sizes are not like for like; S's ingest wall time (3,569.8 s, [H2H-ING] `arms.S.submission_wall_s`) was taken while S-regex ran beside it on a mixed worker fleet; the collection may have been changed or removed | two more ingests of 241,930 records (four with build 2, §2.4) instead of one, and one more collection of about 768 thousand 4096-d vectors on `<dev tenant>`; the rebuilt S could differ from the S of the record |
| cost question | not answerable cleanly | answerable: both arms measured the same way on the same day |

**Decision: rebuild (owner, 2026-12-08, Q3).** The second half of the question is what sent1024s saves, and that needs two builds
measured alike. The risk that the rebuilt S is not the S of the record is closed by gate G1a (identical chunk
ids, which the same image and input must give) and watched by G1b (S − S-prev on the same questions).

### 2.4 Two builds per decision arm (owner decision 2026-12-08, Q7)

Each decision arm is built twice, on the same image (v1.6.24-b1), from the same shard files, with the same
create body: four ingests in all, two if build 2 is dropped.

| build | S | sent1024s | role |
|---|---|---|---|
| **1** | `oa-eval-s-r2` | `oa-eval-sent1024s` | **primary: every test, gate and sentence of §4 and §6 is on build 1** |
| **2** | `oa-eval-s-r3` | `oa-eval-sent1024s-r2` | descriptive: the spread of the cost figures, a determinism check, and one replication figure |

**Fixed now, so that it is not chosen after the data:** build 1 is the build whose collections carry the
ids in the first row and whose ingest is submitted first. It is primary whatever build 2 shows. Build 2
never replaces build 1, is never averaged into D, and cannot change the decision. If build 1 of an arm
fails a gate, the decision is GATE-NOT-EVALUABLE; build 2 is not promoted. A promotion would be a deviation
decided by the owner and recorded with what had been seen.

**Build 2 is optional at run time, and each arm's build 2 is judged on its own.** It has its own owner go,
runs after build 1's ingest gates have been read, and can be dropped without touching the primary. Four
states, fixed here and used with the same words in §4.4 and §4.5:

| state | when | cost table | replication clause |
|---|---|---|---|
| **replicated** | both arms' build 2 are valid and D₂ was computed | four columns, with spreads | "*A second build of both arms gave D₂ [lo₂, hi₂]; it <agrees / does not agree> with the first.*" |
| **built, not replicated** | both arms' build 2 are valid, but D₂ could not be computed (retrieval rows incomplete, or `b2-pair` could not be scored) | four columns, with spreads | "*A second build of both arms was made; its replication figure was not computed (<reason>).*" |
| **void for an arm** | that arm's build 2 failed a check below, or was not made because the owner's go covered the other arm only (reason: *not made*); the other arm's build 2 still runs and is still reported | that arm is a single observation; nothing is called a saving | "*The second build is void for <arm or arms>: <reason>; there is no replication figure.*" |
| **dropped** | no build 2 was made | two columns, *no spread measured*; nothing is called a saving | "*No second build was made.*" |

**Validity is decided by the ingest checks alone.** A retrieval or scoring problem with a build-2 arm
(rows incomplete, a `b2-*` config that cannot be scored) withholds the figure that config would have given,
D₂ or a between-build discordance, and nothing else: the arm's build 2 stays valid, its cost figures and
their spread stay in the table, and the other `b2-*` figures are still reported. If the withheld figure is D₂, the state is *built, not
replicated*; if it is only a between-build discordance, the state stays *replicated* and that discordance
is reported as *absent*.
A build 2 of an arm is **valid** when its ingest completed, its receipts pass the same spec, segmenter,
image and store-count checks as build 1's, and it passes the determinism check. If sent1024s build 2 fails,
S build 2 is still ingested (its cost spread is still worth having); the reverse cannot arise, because
sent1024s build 2 runs first.

**Determinism check (a flag, not a gate).** Build 2 of an arm must have the same set of distinct chunk ids
as build 1 (and so the same census, and for S the h2h's ids). A mismatch is **recorded, the owner is told
at once, and the run continues**; it makes build 2 void for that arm and adds a fixed line to the sentence
(§4.5). It does not void the decision. Reason: build 1's correctness does not rest on build 2. It is
established independently, by the offline census (same code, same input; the id sets must be equal, §6)
for both arms and by G1a for S. A mismatch therefore says the ingest path is not deterministic, which is a
finding about the tool that the owner needs to hear, but it leaves the pre-registered primary intact;
making it a gate would let an optional, descriptive build void the decision. If build 1 itself disagrees
with the census, that is already a gate (§6).

**Retrieval of build 2: setting (a) only.** Each valid build-2 arm is retrieved in setting (a), 2,437 calls
per arm, 4,874 for both, interleaved with the other arms on the same server version. A lone valid arm is
still retrieved: it gives that arm's build-1-against-build-2 discordance, which should be near zero when
the chunk ids are identical (what is left is the embedding service and the vector index). **D₂ =
hit@5(sent1024s build 2) − hit@5(S build 2), with its interval, needs both build-2 arms valid**; with one,
there is no replication figure. The other three settings are not retrieved for build 2: they decide
nothing even for build 1.

**How build 2 is kept out of the primary's retrieval and scoring.** The frozen retrieval config of setting
(a) lists the two build-2 arms beside the others, so that all arms are interleaved per question. The
harness counts earlier failures across every arm of a run (`oa_chunk_eval/retrieve.py`), so build-2 arms
share setting (a)'s failure budget. Two rules follow. (1) A dropped or void build-2 arm is left out with
the harness's arm selection (`--arm`, its `only_arms`), **never by editing the frozen config**. (2) On the
last allowed resume of setting (a) the build-2 arms are left out the same way, so they cannot use up the
primary's last attempt; their missing rows then withhold the retrieval figures of build 2 (reason: *retrieval incomplete*), no more. Scoring uses
separate configs and output directories, so a missing build-2 row can never shrink the decision's paired
set. The harness's `score` has no arm selection and keeps only questions with a usable row in every arm of
its config, so build 2 is scored by **three frozen two-arm configs** in setting (a), one per figure, and a
config is simply not run when one of its arms is void or was not made:

| build-2 config | arms | gives | run when |
|---|---|---|---|
| `b2-pair` | S build 2, sent1024s build 2 | D₂ and E on build 2 | both build-2 arms are valid |
| `b2-s` | S build 1, S build 2 | S's build-1-against-build-2 discordance at k = 5 | S build 2 is valid |
| `b2-sent1024s` | sent1024s build 1, sent1024s build 2 | sent1024s's build-1-against-build-2 discordance at k = 5 | sent1024s build 2 is valid |

No config is edited at run time and there is no four-arm build-2 config.

**The replication clause** (in the sentence's closing, §4.5) is one of the four strings in the table
above. *Agrees* means two things come out the same on build 2 as on build 1: whether the pooled lower
bound is ≥ −2.0 (lower(D₂) against lower(D)), and whether E holds. The stratum guard is applied to build 1
only and is not part of *agrees*. The clause is information; the decision is build 1's.

## 3. Questions, metrics, settings

### 3.1 As in the h2h

- **Questions.** The OA eval's 2,437 selected questions are retrieved ([H2H-FI] `sets.all_rows`); the
  **decision set is n = 2,035** and the sensitivity set n = 2,335, pinned by the h2h's sorted-id sha256
  ([H2H-FI] `sets.decision`, `sets.sensitivity`). Each decision-set question comes from a different article, so
  questions are the resampling unit.
- **Primary metric.** hit@5: the union of the top-5 chunks from the gold record covers ≥ 90 % of the gold
  quote's characters ([OA] `metric`).
- **Settings.** (a) hybrid + reranker, graph off: **the decision**. (d) hybrid without reranker, (b) vector
  only, (c) BM25 only: secondary, reported with any disagreement with (a) stated. Request fields as frozen in
  [H2H-FI] `frozen_request`; `top_k` 10.
- **Strata.** Journal family (8) and length band (3), k = 11; the smallest has 132 questions ([OA]
  `construction.decision_set_journal_family.counts`). Section-type cells are reported, not tested; the
  fixed-token 1,024 arm lost most in *discussion* and *methods* against the baseline ([OA]
  `strata.settings.a.ft1024o0_minus_ft512o64.cells`), so those two cells are named in `RESULTS.md` whatever
  they show.
- **Secondary metrics.** hit@1, hit@10, strict single-chunk containment, estimated context tokens ctx@k
  (the harness's chars/4, labelled estimated).
- **No LLM is called.** The only model work is embedding at ingest and the cross-encoder at retrieval.

### 3.2 The equal-context check

Five sent1024s chunks can hold up to twice the text of five S chunks, and hit@5 counts a hit when the quote
is anywhere in that text. An equal-depth tie can therefore be bought with context alone.

**Whether the OA eval already has a token-budget metric.** It does not. The harness records, per question,
arm and depth, the estimated context tokens of the top k (`ctx_tokens`, chars/4; `oa_chunk_eval/score.py`)
and reports the mean as ctx@k, and the OA eval's rule used the ratio of two means. No hit rate at a fixed
token budget is defined anywhere in the harness or the earlier studies. The name the literature uses for
that idea, *EM @ l tokens*, is recorded in `docs/papers/README.md` § *Naming decisions*.

**Definitions, all per setting.** On the decision set of a setting: c = the mean ctx@5 of sent1024s; m_k =
the mean ctx@k of S for k = 5…10; **k\*** = the k that minimises |m_k − c| (a tie takes the larger k);
**R** = c / m_k\*, the context ratio of the matched pair; **R₅** = c / m_5, the context ratio at equal
depth. Each setting has its own k\*, R and R₅, computed from context lengths only and written by the script
before any hit is compared. The decision uses setting (a)'s.

**Primary budget-matched test, HB: depth-matched.** D_B = hit@5(sent1024s) − hit@k\*(S), paired over the
same questions. When sent1024s returns twice S's context, k\* = 10 and HB is the comparison the owner named,
**1,024 hit@5 against 512 hit@10**. How much text the two arms really return is not known before the run:
short sections are often one chunk in both arms, but not always (a piece under `min_piece` merges, and the
two arms merge differently), so the ratio is measured, not assumed. If it is under 2, holding S to k = 10
would give S more text than sent1024s had. The nominal pair, hit@5 against hit@10, is always printed beside
HB whatever k\* is, in the decision sentence too (§4.5) (owner decision 2026-12-08, Q4: k\*, with the
ten-deep figure printed beside it; the choice does not change the decision, it sets whether a clearing is
worded without qualification). **E_B** is
the reverse test on the same contrast.

**HB is a superiority test in effect.** Under S, ranks 6 to 10 add 2.85 points, 58 of 2,035 questions, from
82.85 % at k = 5 to 85.70 % at k = 10 ([H2H] `settings.a.descriptive.hit5.S`, `.hit10.S`; [PWR]
`references.S_hit10_minus_hit5`). If k\* = 10, D_B = D − 2.85. At a discordance of 0.10 the interval's
half-width is 1.37 points, so HB passes only when the observed D_B is −0.63 or better, which means sent1024s
must score about **+2.2 points above S at equal depth** (hit@5 of about 85.1 % against 82.85 %, some 45 more
questions of 2,035), and it has power 0.80 only for a true advantage of about +2.8 points ([PWR]
`joint_clearing.what_HB_needs`). If sent1024s only equals S at k = 5, HB fails by design. A smaller k\* asks
for less; how much less is not in a committed artifact, because only k = 1, 5 and 10 were scored.

**No stratum guard on HB.** The guard of §4.1 protects against a pooled non-inferiority that hides a losing
stratum at equal depth. D_B compares two different depths; its per-stratum figures are reported and not
tested.

**When the matched pair is not matched: the fallback.** HB at depth k\* is used when 0.80 ≤ R ≤ 1.25.
**Outside the band on either side** (R > 1.25: sent1024s at k = 5 returns more than 1.25 times what S
returns at its closest depth, which is then k\* = 10; R < 0.80: it returns less than 0.80 times what S
returns at k\* = 5), HB, **and E_B with it**, are tested on the token-budget metric below **at l = c**,
sent1024s's own context: D_B is then hit@c(sent1024s) − hit@c(S), so the question stays the same. If that
budget is itself not evaluable (defined below), **HB is not evaluable**, and neither is E_B: the sentence
says the equal-context comparison could not be made (§4.5 row 4); the decision is not changed by it. R is
not one of §6's validity gates; it selects the form of HB. The sentence always prints the k\* and R that
were computed, whichever form is used.

**Secondary: hit @ l tokens (a token-budget metric, new here, derived from harness fields).** For a
question, an arm and a budget l, take the deepest k in 1…10 whose `ctx_tokens` at k is ≤ l; the question is a
hit if the harness's hit at that k is 1, and a miss if even the top chunk is over l. D_T(l) = hit@l(sent1024s)
− hit@l(S), paired bootstrap as everywhere. Reported at **l = 2,000 estimated tokens**, the context S
delivers at k = 5 today (2,015.7, [H2H] `settings.a.descriptive.ctx5.S`): it asks whether sent1024s holds up
when the reader's context is kept at today's size. That is a different question from HB's (S's budget, not
sent1024s's), so it is never HB's fallback; it is read against the same −2.0 and decides nothing. The curve
at l = 1,000 to 4,000 in steps of 500 is descriptive. Beside each budget: the mean tokens each arm actually
used, the share of questions whose list of 10 ran out before l, and the share whose top chunk exceeded l.
**A question's list ran out before l, for an arm, when that arm's `ctx_tokens` at k = 10 is strictly less
than l**: all ten chunks fitted and budget was left over. (Equal to l is not running out.)
Whole chunks only, so the larger-chunk arm wastes more of a budget; that handicap is declared. **A budget is
*not evaluable* when, on the decision set, more than 5 % of either arm's questions ran out before it.** That
applies to l = 2,000 as to any other budget: D_T at 2,000 is then printed as not evaluable (§4.5) and its
fixed addition is not used.

**Why depth-matched is primary and the token budget secondary.** The depth-matched test uses only quantities
the frozen harness already computes and the h2h already reported (hit@k, ctx@k); the token-budget metric is
new, and a new metric should not carry a decision on its first use.

**How a plain hit@5 result that does not hold under the budget match is read (fixed now).** If H1 holds, or even H2, and HB fails: *sent1024s reaches the quote as often per result slot only
because each slot carries more text; given the same amount of text, S is not matched.* The result is never
worded "sent1024s retrieves as well as S" and never cited as support for larger chunks without the
budget-matched figure in the same sentence. It is also not evidence against sent1024s for a consumer that
reads a fixed number of chunks whatever their length; the sentence says that too. sent1024s can
still be cleared, and the sentence then carries the qualifier *at equal depth only* with D_B beside it
(§4.5).

### 3.3 Reranker truncation (measured before the freeze)

The OA eval's post hoc analysis noted that the reranker gave its smallest gain to ft1024o0 (+14.3 points,
from 62.36 % without the reranker to 76.66 % with it, of 2,035 questions, against up to +17.74 for other
arms; [OA] `settings.d.arms.ft1024o0.hit@5`, `settings.a.arms.ft1024o0.hit@5`,
`contrasts.ph_C_gain_a_vs_d_ft1024o0`, `spread.pairs.C1_hybrid.reranker_gain_range`) and named truncation of
long chunks by the cross-encoder as a plausible, unverified cause.

**What the repository says.** The reranker is `BAAI/bge-reranker-v2-m3` ([H2H-FI] `model_ids.reranker_model`;
default of `sidecars/crossencoder/main.py` and `python/ragstack/config.py`). The sidecar loads it as a
`sentence-transformers` `CrossEncoder` (`>=3.0,<4`, `sidecars/crossencoder/requirements.txt`) with
`max_length = MAX_LENGTH`, an environment setting whose **default is 4,096** (`main.py`; the compose file
passes the same default). The code comment says the model handles up to 8 thousand tokens and that 4,096 was
chosen so whole chunks are seen. The launch script `apptainer/sidecars-up.sh` does not set `MAX_LENGTH`, so
the default applies unless the launching environment carries the variable. **The value in force on the
deployment is not in the repository and not exposed by `/health`**; it was not read for this draft.

**Which scorer the API uses.** `api/deps.py` builds only `SidecarReranker` (the HTTP client of the sidecar);
the in-process `CrossEncoderScorer` of `scoring/scorers.py`, which would load the model with the library's
own default length, is not imported there. So the window that matters is the sidecar's.

**How truncation works.** The sidecar scores pairs `[query, passage]`. The library tokenizes each pair as one
sequence (query, separators, passage) and, when the pair is longer than `max_length`, removes tokens from the
longer member, in practice **the tail of the passage; the query is kept whole**. That is stated here from
the library's documented behaviour, not from a file in this repository; step P1 confirms it by passing pairs
through `CrossEncoder`'s own batching and tokenization code at the sidecar's installed version, not through
a reimplementation. The passage is not the bare chunk: by default the API scores `content`, a newline, then
the chunk's symbol glossary (`scoring/scorers.rerank_passage`, `RERANK_INCLUDE_SYMBOL_GLOSSARY` default on),
so the glossary sits at the tail and is cut first. The reranker scores the top 50 fused candidates
(`config.rerank_candidates`). Chunk sizes are counted in the embedding model's tokens; the reranker has its
own tokenizer, so a 1,280-token chunk is not 1,280 reranker tokens.

**Measured before the freeze (P1 to P3, 2026-12-09; the values are pinned in `frozen-inputs.json` at the
freeze).**

- **W = 4,096 tokens**, by the probe and by management's statement, which agree.
- **Truncation keeps the query and cuts the passage tail** (the library's `longest_first`), confirmed
  through the library's own code path.
- **The sidecar's installed library is `sentence-transformers` 5.6.0, outside the `>=3.0,<4` the
  repository pins** (`sidecars/crossencoder/requirements.txt`). PLAN P1 named this as a stop condition; the
  owner ruled **proceed** on 2026-12-09. It is recorded here as a departure from the plan made before the
  freeze: the study measures the served path, whose window and truncation behaviour were established on
  the installed version itself, so the pin's range is not what the measurement rests on. What the newer
  version may change in scoring is common to both arms.
- **No chunk of either arm exceeds W**: 0 % of S's and 0 % of sent1024s's chunks in the corpus census, so
  the first row of the table below applies and truncation is ruled out as a mechanism for this study on
  the corpus figure.
- **The sentinel figure adds nothing about glossaries**: no chunk of the 40 sentinel documents carries a
  glossary, so the sentinel share equals the census share, 0. How much glossaries lengthen passages is
  therefore not measured before the run; the required post-run figure below is the only one that covers
  it, and fixed addition 4 of §4.5 is tied to it.
- **Census (in the tools image, 2026-12-09; these are the figures that are pinned).** S: 767,816
  main-shard chunks and 168 sentinel chunks, and **its set of chunk ids equals the set in the h2h's S
  receipts**. sent1024s (`min_piece` 256): 561,859 main-shard chunks and 120 sentinel chunks, 561,979 in
  all against S's 767,984, which is 26.8 % fewer. sent1024s with `min_piece` 128, for description only:
  611,670 and 130. **66.5 % of sent1024s's distinct chunk ids are also S chunk ids, and 48.7 % of S's are
  also sent1024s's**; the first figure is under the 90 % at which §5 has the owner told. The shares over W
  are 0 for both arms (t₁ = t₀ = 0 at W = 4,096), under the median and under the longest question
  allowance. The sentinel figures agree with the real ingests of P3: S's sentinel chunk ids equal the
  h2h's, and sent1024s's sentinel chunk count is **120** (the sentinel pin of §6).
- **A superseded first census run, kept as a departure made before the freeze.** The first census ran from
  a checkout of the tools commit in a host environment whose sentence-segmenter library was nltk 3.9.4; the
  tools image carries nltk 3.10.4. The two Punkt versions split one document of main shard 13 differently,
  at a full stop followed by a closing guillemet, and **8 of S's chunk ids differed from the h2h's S
  receipts**. Equal source code did not give equal chunks. Two rules came out of it: the census runs inside
  the tools image (PLAN P2), and **"S reproduces" means that the census's set of S chunk ids equals the set
  in the h2h's S receipts**, not that the counts agree. No figure of the host run is used.

**Establishing W (PLAN P1, repeated at R5).** A statement is not enough. W is established by a behavioural
probe of at most 20 pairs against the sidecar, on the owner's go: a filler passage with one relevant
sentence placed at varying token positions; the score drops to the filler's level once the sentence lies
beyond the window. The management session's statement of the configured value is recorded beside it, and
the two must agree. The probe is repeated just before retrieval; W at the run must equal W at the freeze
(gate, §6).

**The pre-freeze measurement (PLAN P2, P3), as it was done.** For every chunk of S and of sent1024s under
**both** `min_piece` values, the census computes the passage's length in the reranker's tokenizer and adds
an allowance for the query and the separator tokens: once with the median question of the 2,437 and once
with the longest. A chunk counts as over a window when that sum exceeds it. The additive length was checked
against the tokenizer's own pair encoding, `tokenizer(query, passage)`, on samples, and agreed. This is a
length computation; it does not itself pass every pair through the library. That the library, at the
sidecar's installed version, cuts the passage's tail and keeps the query was confirmed separately in P1
through its own code path. The lengths are compared with W and with reference windows 512, 1,024, 2,048
and 4,096. **Reported per arm and per window:** the share of chunks over the window under each question
allowance, and for those the median and maximum share of passage tokens that would be cut; the tokenizer's
id and revision; W and how it was established. **This corpus share is a lower bound**: the census has no
glossary, and the glossary lengthens the passage. All shares at W were 0 under both allowances. The
figures go into `frozen-inputs.json` (`reranker.truncation`), with both question allowances recorded.

**The required post-run figure.** For the chunks actually returned in the top 10, with their real stored
glossaries, per arm and setting: the share whose pair exceeds W. This figure, not the corpus lower bound,
goes into the decision sentence: "*reranker window W tokens; x % of sent1024s and y % of S returned passages
exceed it*". If it cannot be computed, the sentence says *absent*.

**What the result changes.** The rule is on the **difference between the arms**, because truncation
that hits both arms alike does not bias their comparison. It is applied to **the arm that is built**
(sent1024s with `min_piece` 256) against S, on **two figures**: t₁ and t₀ are the shares of sent1024s and S
chunks over W, once from the corpus census (a lower bound, no glossary; P2) and once from the 40 sentinel
documents with their real glossaries (P3). Each figure is read against the table. No row stops
the study; the last row adds a required statement.

| shares | action |
|---|---|
| both shares 0 | truncation is ruled out as a mechanism for this study; proceed |
| not both 0, and t₁ − t₀ ≤ 0 (S is cut as much or more) | proceed; the shares are stated in the sentence |
| t₁ − t₀ above 0 and at most 1 percentage point | proceed; the shares are stated in the sentence |
| t₁ − t₀ more than 1 percentage point | **proceed** (owner decision 2026-12-08, Q6): the truncation is part of the served path being decided on. The owner is told the figures before the freeze, and the decision sentence states both shares and their difference |

**The reranker is not swapped and its window is not changed for this study**: the decision is about the
served path. A different reranker now exists on another host; testing it is possible future work as a
separate arm under its own pre-registration, not part of this study.

## 4. Decision rule (fixed before any sent1024s retrieval)

All intervals: paired bootstrap over questions, 10,000 resamples, seed 0, two-sided 95 % (one-sided
α = 0.025 per step), the harness's `stats.paired_diff`, as in the h2h. "lower" is the interval's lower bound
in hit points, setting (a), decision set.

### 4.1 The sequence, with the tie-break order

| step | test | passes → | fails → |
|---|---|---|---|
| **G** | every gate of §6 | H1 | GATE-NOT-EVALUABLE; S stays |
| **H1** | lower(D) ≥ −2.0, **and** the stratum guard: no stratum with n ≥ 30 has point < −2.0 and a (1 − 0.05/11) paired-bootstrap upper bound < 0 | E | **S stays**; *sent1024s not shown non-inferior* |
| **E** | lower(S − sent1024s) > 0 at hit@5 | **S stays**; *inside the margin but measurably lower* | the cost check |
| **cost check** | does sent1024s store fewer distinct chunks than S? (cost order B, from build 1's receipts) | **sent1024s is cleared**, with the qualifier below | **S stays**; *not cheaper* |

**The qualifier (HB and E_B; `HB_ROLE` = qualifier).** HB and E_B are computed in every case. When
sent1024s is cleared, they choose the wording:

| HB | E_B | wording |
|---|---|---|
| holds | fails | cleared, without qualification (§4.5 row 1) |
| fails | fails | cleared **at equal depth only**; at equal context a loss of 2.0 points or more is not ruled out (row 2) |
| fails | holds | cleared **at equal depth only**; at equal context **S is measurably better**, and a loss of 2.0 points or more is not ruled out (row 3) |
| holds | holds | cleared **at equal depth only**; at equal context **S is measurably better**, inside the margin (row 3) |
| not evaluable | not evaluable | cleared **at equal depth only**; the equal-context comparison could not be made (row 4) |

The third line is the likeliest one. If sent1024s only equals S at equal depth and k\* = 10, the true D_B is
−2.85 points, and at a discordance of 0.10 its interval would be about −4.2 to −1.5 (half-width 1.37; [PWR]
`references.S_hit10_minus_hit5`, `half_width_95`): HB fails and E_B holds.

E_B exists because, with a −2.0 margin, a contrast can pass HB (lower bound ≥ −2.0) and still have its whole
interval below zero.

**Tie-break order, stated once:** gates; retrieval at equal depth (H1); whether the incumbent is measurably
better at equal depth (E); and only then cost. Cost never rescues an arm that failed a retrieval step, and
an arm that is not cheaper is never cleared. That holds even if it is superior at equal depth (H2): this
study clears sent1024s as a cheaper replacement, and a costlier arm that retrieves better is a different
question; the sentence then says that it was superior (§4.5 row 6). "Tie" in this file
means the retrieval steps did not separate the arms; it never means equal chunk counts. The equal-context
result never overrides the decision and is never left out of the sentence.

H1 then E is non-inferiority followed by the reverse test on the same contrast, a closed sequence that
needs no multiplicity correction. The secondary contrasts (§4.3) decide nothing.

**Printed as information: what `HB_ROLE` = gate would have decided.** Computed by the script from the same
numbers and placed in the sentence's closing clause: with HB and E_B as steps between H1 and E, the result
would be *S stays* when HB fails, when HB is not evaluable or when E_B holds, and otherwise the same as the
operative decision. It decides nothing.

**The chance of clearing, and why the gate form was not chosen** ([PWR] `joint_clearing`, assuming
k\* = 10; D and D_B are dependent, so the joint chance is given as bounds):

| true D at equal depth | discordance | operative rule (qualifier): P(cleared) | of which unqualified, and what the gate form would have cleared |
|---|---|---|---|
| 0 (the prior) | 0.10 | 0.79 to 0.81 | 0.000 to 0.001 |
| +1.0 | 0.10 | 0.99 | 0.03 to 0.04 |
| +2.0 | 0.10 | 1.00 | 0.38 |
| +3.0 | 0.10 | 1.00 | 0.87 |
| 0 | 0.15 | 0.62 to 0.64 | 0.000 to 0.002 |
| +2.0 | 0.15 | 1.00 | 0.26 to 0.27 |

Read the last column as the chance that a clearing is **unqualified**: if the arms are about equal at equal
depth, which is what the exploratory result suggests, a clearing will almost surely carry *at equal depth
only*.

### 4.2 Cost order: B (owner decision 2026-12-08, Q5)

Order B: rank by stored chunks. sent1024s is the cheaper arm if its
build-1 receipts show fewer distinct chunks than S's build-1 receipts. If the retrieval steps do not separate the arms, the result
goes to the cheaper arm, so **sent1024s is cleared**; if it does not store fewer chunks, **S stays (not
cheaper)**.

Printed as information, deciding nothing: what **order C** (rank by context delivered per query at k = 5)
would have decided. Its full sequence, on the same numbers:

1. A gate of §6 fires → GATE-NOT-EVALUABLE; S stays.
2. H1 fails (the pooled bound or the stratum guard) → S stays.
3. E holds → S stays.
4. Cost check under order C: sent1024s is the cheaper arm only if R₅ < 1.
   - R₅ < 1 → sent1024s is cleared (it returns less text and is not shown worse).
   - R₅ ≥ 1 (S is cheaper or equal; the expected case) → S stays, **unless** sent1024s is superior both
     ways: lower(D) > 0 **and** HB is evaluable **and** lower(D_B) > 0 on the contrast HB uses; then
     sent1024s is cleared. If HB is not evaluable, S stays.

**What this combination means, stated plainly.** With HB as a qualifier and cost order B, context cost has
no say in the decision: a sent1024s that only matches S per result slot, while returning up to twice the
text, is cleared on stored chunks. The context cost is carried by the sentence alone (R₅, D_B, the
qualifier), and by the two printed would-be decisions.

### 4.3 Secondary contrasts (reported; Holm within each setting; not decisions)

**The Holm family, per setting, is exactly {C1, C2}**, in each of (a), (d), (b), (c), two-sided, at hit@5 on
the decision set:

- **C1** sent1024s − ft1024o0 (what sentences, sections and the merge add at 1,024);
- **C2** ft1024o0 − ft512o0 (the exploratory size contrast, re-measured).

If a reused arm is missing, the family is what remains (one contrast, or none). Everything else is reported
with an unadjusted 95 % interval and is **not** in the family: C3, the difference of differences
(sent1024s − S) − (ft1024o0 − ft512o0); D, D_B, D_10 and D_T in settings (d), (b), (c), each with its own
k\*; the sensitivity set; the per-stratum figures, per-stratum D_B included. In setting (a) D, D_B and E are
the decision's and the qualifier's and belong to no family. Chunk-id overlap between S and sent1024s is
reported from build 1's receipts as two shares: the share of sent1024s's distinct chunk ids that are also S
chunk ids, and the reverse.

### 4.4 Cost: measured, reported, not a gate

Cost decides nothing except which arm is "cheaper" in §4.2 (stored chunks, from build 1's receipts). Everything else is a table, per
decision arm and build, with the ratio sent1024s / S and the absolute difference, both computed on build 1
and shown again for build 2:

| quantity | how it is measured | source |
|---|---|---|
| stored chunks | distinct chunk ids over the 17 shard receipts | receipts |
| Qdrant points | the store's exact count; must equal stored chunks (gate) | read-only count |
| Qdrant on-disk size | bytes of the collection's storage, read by management after the optimizer is idle, with the method and time recorded; beside it the derived raw vector size, points × 4,096 × 4 bytes | management; derived |
| Elasticsearch size | the index's primary store size in bytes and its document count, after a refresh | read-only stats |
| ingest wall time | the GoWe submission's wall time, and the sum of the 16 ingest tasks' run seconds | GoWe records, as [H2H-ING] `arms.S.submission_wall_s` and `.ingest_run_s_by_shard` |
| embedding tokens | the sum over chunks of the embedded text's length in the embedding model's own tokenizer (named in the table), from the census and checked on the exported chunks | offline count |
| context per query | ctx@5 and ctx@10, estimated (chars/4), per setting | harness |
| reranker input | the mean reranker-tokenizer length of the returned top-10 passages | offline count |

**Per build, with the spread.** Every ingest and store quantity is reported for each build of each arm
(four columns), with the between-build spread per arm: the absolute difference of its two builds. The two
retrieval quantities (context per query, reranker input) exist for build 2 in setting (a) only. Stored
chunks, points and embedding tokens should have spread 0 (the determinism check); sizes and times will not.

**When a cost difference is called a saving.** For a quantity, sent1024s is said to save (or to cost more)
only if **both of its builds lie strictly on the same side of both of S's builds**, that is, the two arms'
ranges do not overlap; ranges that touch count as overlapping. Otherwise the table says *not separated from
the build-to-build spread* and no saving is claimed, whatever the build-1 figures show. How weak this is,
stated plainly: with two builds per arm and no true difference, the two ranges separate by chance one time
in three. The rule stops a difference smaller than the spread from being called a saving; it does not
establish one. Two builds give a range, not a variance, and no interval or test is computed on cost. If
build 2 is **void for an arm**, that arm is a single observation and nothing is called a saving; if build 2
is **dropped**, the table says *no spread measured* and nothing is called a saving (§2.4).

**What the rule does not touch.** It governs the wording of this cost table only. The cost check of §4.1
and the sentence's "stores fewer chunks" use the distinct chunk counts of build 1's receipts, which are
exact, not sampled.

**Run order.** The four ingests run **one at a time, never concurrently**, on the same worker group: S
build 1, sent1024s build 1, then, after build 1's gates are read and on a separate go, **sent1024s build 2,
S build 2**. Build 2 runs as its own block right after build 1's, not interleaved with it, so that it can
be dropped and so that the primary is complete and checked before anything optional starts. Within the
block the arm order is reversed, so that each arm is once first and once second and a drift in the fleet
over the session does not fall on one arm only. The fleet is mixed and that is accepted, as in the
h2h ([H2H-ING] `gowe.dev_worker_group_by_version`; its PREREG §8): the worker only launches the tools image,
and chunk identity is gated on the receipts and the store counts, so no gate is placed on worker versions.
Read at P4 (2026-12-09): GoWe server 0.35.0; the dev worker group has 10 workers, 8 on 0.26.1 and 2 on
0.32.0. That mix is the recorded baseline. **A host reboot is scheduled for 2026-12-10, after which the
management session expects only the 2 workers on 0.32.0 to return.** A fleet change across the reboot is
therefore expected: it is recorded, not treated as a fault, and every ingest names the fleet it ran on
(worker count and versions). Wall time depends on how many workers share the 16 shards, so **wall time and
task run seconds are compared only between ingests that ran on the same fleet**; across fleets the table
prints both figures and says *not comparable (fleet differs)*, and no saving in ingest time is claimed.
Both build-1 ingests should run before the reboot, on one fleet; if build 2 runs after it, the
between-build spread of the time figures is *not measured* and the other cost figures (chunks, sizes) keep
their spread. Wall time is reported as indicative and the sum of the 16
ingest tasks' run seconds as the better figure, **with the worker version that ran each shard beside it**.
The receipts do not record the worker; the version comes from GoWe's task records joined to the fleet
listing, and a shard whose worker cannot be established is marked *absent*. Retrieval latency is not
recorded by the frozen harness and is reported as *absent*. Expected, not yet measured: neither arm
overlaps and both tile the same text, so embedded tokens should be nearly equal and the saving should be in
vectors stored and index size, paid for in context per query. For scale, S stored 767,984 chunks in the
h2h ([H2H] `files.arms.S.census.distinct_chunk_ids`).

### 4.5 Wording of the decision sentence

One line, filled by the report script; `RESULTS.md` carries it verbatim. Every row begins with the counts
clause and ends with the fixed clauses:

> *counts:* "in setting (a), hit@5 was X % under sent1024s against Y % under S (n = 2,035); sent1024s − S =
> D [lo, hi], discordance π; sent1024s returned R₅× S's context at k = 5; <equal-context clause>; against S
> at k = 10 (the nominal pair), D_10 [lo10, hi10]; <token-budget clause>;"
>
> *equal-context clause, one of three (k\* and R are the computed values in all three; k\* need not be 10):*
> - depth form (0.80 ≤ R ≤ 1.25): "at equal context (S at k = k\*, context ratio R), sent1024s − S =
>   D_B [loB, hiB]"
> - fallback (R outside 0.80…1.25, budget c evaluable): "at equal context (both arms at a budget of c
>   estimated tokens; the depth pair was not matched: at S's closest depth k = k\* the context ratio was R),
>   sent1024s − S = D_B [loB, hiB]"
> - not evaluable: "the equal-context comparison could not be made (at S's closest depth k = k\* the
>   context ratio was R; at a budget of c estimated tokens q % of S's lists and q′ % of sent1024s's ran
>   out)"
>
> *token-budget clause, one of two:*
> - "at 2,000 estimated tokens, D_T [loT, hiT]"
> - "at 2,000 estimated tokens the comparison was not evaluable (q % of S's lists and q′ % of sent1024s's
>   ran out)"
>
> *closing:* "Reranker window W tokens; x % of sent1024s and y % of S returned passages exceed it. Stored
> chunks: N₁ against N₀ (−p %). All questions are short quotes inside one section; long or cross-section
> answers were not tested. Had the equal-context test been a gate, the decision would be <Z₁>; under cost
> order C it would be <Z₂>. <the replication clause: one of the four strings of §2.4>"

| # | outcome | sentence between the two clauses |
|---|---|---|
| 1 | **cleared** (HB holds, E_B fails) | "sent1024s is cleared to replace S: it is non-inferior at 2.0 points at equal depth and at equal context<, and superior at equal depth (lower bound > 0)>, S is not shown better, and it stores fewer chunks." |
| 2 | **cleared, at equal depth only** (HB fails, E_B fails) | "sent1024s is cleared to replace S **at equal depth only**: it is non-inferior at 2.0 points per result slot<, even superior>, S is not shown better per slot, and it stores fewer chunks; but it returns R₅× the text per query, and at equal context a loss of 2.0 points or more is not ruled out. This is not a finding that sent1024s retrieves as well as S, and it is not evidence against sent1024s for a reader that takes a fixed number of chunks whatever their length." |
| 3 | **cleared, at equal depth only; S better at equal context** (E_B holds) | "sent1024s is cleared to replace S **at equal depth only**: it is non-inferior at 2.0 points per result slot<, even superior>, S is not shown better per slot, and it stores fewer chunks; but it returns R₅× the text per query, and **at equal context S is measurably better** (S − sent1024s = −D_B [lo, hi], lower bound > 0)<, and a loss of 2.0 points or more is not ruled out>. This is not a finding that sent1024s retrieves as well as S, and it is not evidence against sent1024s for a reader that takes a fixed number of chunks whatever their length." |
| 4 | **cleared, equal context not evaluable** | "sent1024s is cleared to replace S **at equal depth only**: it is non-inferior at 2.0 points per result slot<, even superior>, S is not shown better per slot, and it stores fewer chunks; it returns R₅× the text per query, and the equal-context comparison could not be made." |
| 5 | **S stays** (E holds) | "S stays: sent1024s is inside the 2.0-point margin, but S is measurably better at equal depth (S − sent1024s = E [loE, hiE], lower bound > 0)." |
| 6 | **S stays** (not cheaper) | "S stays: <the retrieval steps do not separate the arms / sent1024s is superior at equal depth (lower bound > 0)>, but sent1024s does not store fewer chunks (N₁ against N₀), and this study clears it only as the cheaper arm." |
| 7 | **S stays** (H1 fails, margin) | "S stays: a loss of 2.0 points or more under sent1024s is not ruled out (this is not evidence that sent1024s is worse)<; and it failed the stratum guard (…)>." |
| 8 | **S stays** (H1 fails, stratum only) | "S stays: sent1024s is within 2.0 points of S on the pooled set but failed the stratum guard (<dim = value>, point P, upper bound U at 1 − 0.05/11)." |
| 9 | **GATE-NOT-EVALUABLE** | "GATE-NOT-EVALUABLE: <each gate with its count>. The contrasts were computed (sent1024s − S = D [lo, hi]; <the equal-context clause>) and decide nothing; S stays as it is." A figure that could not be computed is written *not computed*. |

**Exactly one row per path (self-check).** G fails → 9. H1 fails → 7 (8 when only a stratum fails). H1
holds: E holds → 5; else not cheaper → 6 (its second alternative when H2 holds); else cleared, with the
qualifier: HB not evaluable → 4; E_B holds → 3 (its last clause when HB also fails); HB fails and E_B fails
→ 2; HB holds and E_B fails → 1. No other path exists.

**Order of the sentence, and the fixed additions.** The sentence is, in this order: the counts clause; the
row's sentence; the fixed additions that apply, in the order of the table below, each as its own sentence;
the closing clause. In row 9 the counts clause is printed with *not computed* for anything missing, and
only additions 5 and 6 can apply.

| # | applies to | condition | text |
|---|---|---|---|
| 1 | rows 1 to 4 | D_T at 2,000 tokens is evaluable and its lower bound is < −2.0 | "*At today's context size (2,000 tokens) a loss of 2.0 points or more is not ruled out.*" |
| 2 | row 7 | the observed discordance of D is above 0.15 | "*At this discordance the test had power below 0.65 to pass even if the arms were equal; read as unresolved.*" (§5) |
| 3 | rows 1 to 6 | the observed discordance of D is below 0.014 | "*The arms differ on fewer than 1.4 % of questions, so the pooled bound could not have fallen below −2.0 points; the chunk-id overlap (X %) carries the finding.*" X is the share of sent1024s's distinct chunk ids (build 1) that are also S chunk ids (build 1). (§5) |
| 4 | rows 1 to 8 | among the passages returned in setting (a), sent1024s's share over W exceeds S's by more than 1 percentage point | "*The reranker window cuts x % of sent1024s's and y % of S's returned passages, a difference of more than 1 percentage point; the reranked result compares the chunkings together with that truncation.*" (§3.3) |
| 5 | every row | G1b | flagged: "*The rebuilt S differs from the h2h's S by F [loF, hiF].*" Absent: "*Continuity with the h2h's S collection was not checked (<the collection is gone / its count differs / its re-embed check failed / its retrieval is incomplete>).*" Held: nothing. |
| 6 | every row | build 2 of an arm fails the determinism check | "*The second build of <arm> did not reproduce the first's chunk ids (n₂ against n₁, m shared).*" Once per failing arm; the replication clause is then in its *void* form. |

## 5. Power (planning figures; no new data)

`power.py` beside this file, adapted from the h2h's (which is not edited); output `power.json` [PWR]. Normal
approximation for a paired binary difference, SE = 100·√((π − d²)/n), n = 2,035, bound at z = 1.96.

**The discordance is the unknown.** No committed artifact holds the k = 5 discordance of a 1,024-vs-512
pair. What is committed, setting (a), k = 5: S against ft512o64s 0.053, S against sent512s 0.025,
ft512o64s against ft512o64 0.103 ([H2H] `settings.a.descriptive.discordance5`). The exploratory fixed-token
interval implies about 0.12 for ft1024o0 against ft512o0 ([PWR]
`references.fixed_token_prior.implied_discordance_ft1024o0_vs_ft512o0`, back-derived from the committed
interval, an approximation). How many chunks S and sent1024s share is not known: short sections are often cut alike, but the two arms
merge small pieces differently, so the share is measured by the census (PLAN P2), not assumed. **Planning
value π = 0.10**; `power.json` has every row from 0.05 to 0.20, and the census's shared-chunk share is
recorded beside it before the freeze. The owner accepted this power on 2026-12-08 (Q9: run).

| test, n = 2,035 | π | true −1.0 | true −0.5 | true 0 | true +0.5 | true +1.0 |
|---|---|---|---|---|---|---|
| H1, non-inferiority at 2.0 | 0.05 | 0.52 | 0.86 | 0.98 | 1.00 | 1.00 |
| H1 | 0.10 | 0.30 | 0.57 | **0.81** | 0.95 | 0.99 |
| H1 | 0.12 | 0.26 | 0.50 | 0.74 | 0.90 | 0.97 |
| H1 | 0.15 | 0.21 | 0.42 | 0.64 | 0.83 | 0.94 |
| H1 | 0.20 | 0.17 | 0.33 | 0.52 | 0.71 | 0.86 |

Half-width of the 95 % interval: 0.97 points at π 0.05, 1.37 at 0.10, 1.51 at 0.12, 1.68 at 0.15 ([PWR]
`half_width_95`). Smallest superiority (H2 or E) detectable with power 0.80: 1.39 points at π 0.05, 1.96 at
0.10, 2.41 at 0.15 ([PWR] `minimal_detectable_superiority`).

**Reading.** At the planning value the test passes with power 0.81 if the arms are truly equal, and 0.30
if sent1024s is truly 1 point (about 20 questions) worse. Non-inferiority keeps power 0.80 only for a true
loss of 0.04 points or less at π 0.10, and only for a true gain of 0.41 points or more at π 0.15 ([PWR]
`largest_true_loss_with_ni_power_0.80`). The study is adequately powered only if the arms are about equal
and their discordance is 0.10 or lower. n cannot grow: the decision set is fixed at 2,035. A failed H1 at
high discordance is therefore reported as unresolved (§4.5), and the margin is not widened to compensate.

**When H1 is uninformative (stated now).** If the two arms share most of their chunks, they differ on few
questions and H1 passes almost whatever the chunking does, as H3 did in the h2h (99.2 % shared ids,
discordance 0.006; [H2H] `files.chunk_id_overlap`, `settings.a.descriptive.discordance5.S-regex|S`). Two
thresholds. Before the freeze: if **90 % or more of sent1024s's chunk ids are also S chunk ids** in the
census, the owner is told and decides whether the run is worth its ingests (two, four with build 2;
PLAN P2). After the run: if the
**observed discordance is below 0.014**, the pooled bound could not have fallen below −2.0 even with every
discordant question going against sent1024s ([PWR] `low_discordance.pooled_bound_cannot_fail_below_pi`,
0.0148 by the normal approximation; the stratum guard is a separate condition and could still fail), and
the sentence says so (§4.5). Between 0.014 and 0.02 the test can fail, but only on a very one-sided split:
at 0.02, about 41 discordant questions, it fails only if 85 % or more of them go against sent1024s ([PWR]
`low_discordance`). A pass in that range is reported with the discordance beside it.

**HB, and the chance of an unqualified clearing.** Same margin; its discordance (a hit@5 against a hit@k\* outcome) has
no estimate at all. At π 0.10: power 0.81 if sent1024s at k = 5 truly equals S at k\*, 0.30 if it is 1 point
lower, and effectively 0 if sent1024s merely equals S at k = 5 while k\* = 10 (true D_B = −2.85; [PWR]
`power`, the HB rows). HB passes at an observed D_B of −0.63 or better, which at k\* = 10 is an observed D of
+2.22 at equal depth; power 0.80 needs a true D of +2.81 ([PWR] `joint_clearing.what_HB_needs`). The
fixed-token prior for the contrast was −4.18 points (§1.2). **Chance that sent1024s is cleared**, at π 0.10 and k\* = 10 ([PWR] `joint_clearing.rows`, which run from
π 0.05 to 0.20): 0.79 to 0.81
if the arms are truly equal and 0.99 at a true +1.0 (`P_clear_option_B`, the operative rule). The chance
that the clearing is unqualified, which is also what the gate form would have cleared
(`P_clear_option_A`): at most 0.001 if truly equal, 0.03 to 0.04 at +1.0, 0.38 at +2.0, 0.87 at +3.0. So a
clearing is expected to read *at equal depth only* unless sent1024s is about two points better than S per
slot. A smaller k\* (Q4) would raise the unqualified share by an amount no committed artifact gives.

**G1b.** If the rebuilt S has the h2h's chunk ids, its discordance with S-prev should be near the 0.006 the
two segmenters showed ([H2H] `settings.a.descriptive.discordance5.S-regex|S`) or lower, and equivalence at
2.0 cannot fail; a flag would mean the embedding endpoint or the server changed.

## 6. Gates, validity checks, deviations

Any gate makes the affected step **GATE-NOT-EVALUABLE**: the numbers are still computed and printed in
full, and the sentence says *decides nothing*. A gate on S or sent1024s voids the decision; a gate on a
secondary arm voids the contrasts that use it.

**What a firing gate does to the run.** The default is: **record it, tell the owner at once, and continue
through the report** (PLAN R6), so the numbers exist. Four conditions instead **pause the run for an owner
ruling**, because continuing would spend an ingest or a retrieval run on a state that can still be put
right:

| pause | where | the owner chooses between |
|---|---|---|
| the sentinel shard's checks fail | R2, before the 16 main shards | fixing the cause and resubmitting the sentinel; or stopping the arm |
| an arm's main ingest is incomplete (a task failed after the engine's retries, or a receipt reports failed documents) | R2 | a rerun into a fresh collection (deviation); or continuing with the gate recorded |
| the reranker window W differs from the frozen W | R5, before the first call | waiting until the frozen W is restored; or continuing with the gate recorded |
| the server version differs from the freeze statement, or changes during retrieval | R1, R5 | waiting or restarting the setting on one version; or continuing with the gate recorded |

"Continuing with the gate recorded" always means GATE-NOT-EVALUABLE for the affected decision. Operational
stops (a service not answering, load hurting a tenant; PLAN R5) are not gates: the run resumes when the
owner says so.

- **G1a, build identity (gate).** The distinct chunk ids of the rebuilt S equal those of the h2h's S shard
  receipts, 767,984 of 767,984 ([H2H] `files.arms.S.census.distinct_chunk_ids`; compared privately, the count
  published). The same image and input must give the same ids.
- **Build 2 (flags, not gates; §2.4).** Build 2 of each arm has build 1's set of distinct chunk ids; its
  receipts pass the same spec, segmenter, image and store-count checks as build 1's. A failure makes build
  2 void for that arm only, is told to the owner at once and is printed; it never voids the decision. Every
  gate in this list is on **build 1**.
- **G1b, retrieval continuity (flag, not a gate).** S − S-prev at hit@5, setting (a): both interval bounds
  inside ±2.0. A failure is printed in the decision sentence. It does not void the decision, because both
  decision arms are fresh and their paired difference does not depend on S-prev. If S-prev is gone or its
  census is not 767,984, G1b is *absent* and said to be.
- **Collections (receipts = store counts).** Per decision arm: 17 receipts complete, 0 failed documents,
  241,930 main documents, 40 sentinel documents; distinct chunk ids = Qdrant = Elasticsearch, exactly. The
  sentinel shard gives **168 chunks under S** ([H2H-FI] `sentinel.n_chunks`) and, under sent1024s, the count
  fixed by the pre-freeze sentinel pass (120; §3.3) and pinned in `frozen-inputs.json`; the run must
  reproduce both.
  **The set of distinct chunk ids of each arm's build 1 equals the set the offline census produced for
  that spec** (PLAN P2; same code, same input), not the count only.
- **Spec, on every receipt's `chunking` object.** S: `v 1`, `sentence`, `chunk_size 512`, `size_tolerance
  0.25`, `min_piece 128`, `ceiling 640`, `structure_cuts sections/1`. sent1024s: `chunk_size 1024`,
  `size_tolerance 0.25`, `min_piece 256`, `ceiling 1280`, the rest the same. **Both arms: `window_budget
  4080`** (the value the h2h's receipts recorded and the census pins; a different window could move the
  ceiling's clamp and the oversized-document path). A missing object or key fails. The registry entries show the frozen `spec_hash` and `chunk_params`.
- **Segmenter and image.** Every receipt of both arms: `segmenter_version` `punkt-abbrev-v1`, one
  `image_commit`, and the receipt field `image_build` = `1` (the image v1.6.24-b1); every ingest task's staged stderr file holds zero "NLTK Punkt is
  unavailable" lines; the sentinel task's file and the logs endpoint agree.
- **Same input.** The 17 shard files' sha256 equal [H2H-FI] `shards`, checked before each submission.
- **Retrieval.** Per setting: 2,437 questions × the arms, no missing or duplicate row; one
  `server_version.git_sha` across all four settings; request fields equal [H2H-FI] `frozen_request`. Failed
  calls: the h2h's rule (the harness's own waits, then at most 3 logged resumes per setting; a row still
  failed is a gate scoped to its arm and setting).
- **Embedding drift (S-prev only).** 200 S-prev chunks, drawn from the sorted distinct chunk ids of its
  receipts with **seed 20261111** (the h2h's seed and rule, [H2H-FI] `reembed.seed`, `.rule`), re-embedded
  at cosine ≥ 0.999. The sample was drawn before the freeze (P4, 2026-12-09); its id-list sha256 is pinned
  in `frozen-inputs.json`, the ids are private; the embedding and reranker model ids at the run equal those at the freeze.
- **Reranker window.** W from the probe repeated before retrieval (PLAN R5) equals W recorded at the
  freeze.
- **Not a gate: the budget match.** k\*, R and R₅ are computed by the script per setting before any hit
  contrast and written first. R selects the form of HB (§3.2); an HB that cannot be evaluated is its own
  wording (§4.5 row 4), not a failure of this list.
- **Hit quality, decision set, provenance.** As in the h2h: the harness's refusals
  (`max_unlocated_share` 0.01); n = 2,035 and n = 2,335 exactly, by the pinned id hashes; the report embeds
  `experiment_provenance()` of the checkout it runs from and gates on `dirty: false`, `untracked: 0` and a
  commit; `--prereg-sha256` ties the run to the frozen text.
- **Cross-check (a gate).** The harness's `decision.json` (S as baseline) is a cross-check of the estimate
  only: `arms.sent1024s.{point, lo, hi}` equals D to 4 decimals. **A mismatch is a gate** (the decision is
  GATE-NOT-EVALUABLE), as in the h2h: two computations of one number from the same rows disagree. Its pass/fail applies the OA eval's class and
  ctx@5 rules, which this study does not use; it is reported and decides nothing.

**Deviations.** After the freeze any change is a dated entry in `DEVIATIONS.md`: what, why, when, what had
been seen, which result it touches. At least: the margin, the sequence and tie-break order, the cost order,
the arms and specs, `min_piece`, the image, the settings and request fields, the decision set, the bootstrap,
`HB_ROLE`, the qualifier table of §4.1, the stratum guard, k\*'s rule and the R band, the token budgets, the truncation rule, every gate threshold, the §4.5 wording.

**Operator exposure.** Until the report script has written its output, no one reads a sent1024s or rebuilt-S
per-question file or score; the harness's score logs are checked for errors with the hit lines filtered
out, as in the h2h. Any other look is reported in `RESULTS.md`.

## 7. Procedure

`PLAN.md` is the step-by-step run plan with stop conditions and approvals. In outline: pre-freeze checks
(reranker window and truncation, offline census, sentinel pass on scratch collections) → freeze → create the
two collections → sentinel shard, then the 16 main shards, S first and sent1024s after it → cost reads →
build 2 of both arms on its own go (four ingests in all) → retrieval (arms × 4 settings × 2,437 questions:
48,740 calls with five arms, 19,496 with the two decision arms alone; plus 4,874 for build 2 in setting (a),
53,614 at most) → score at k = 1…10 → the report script → `RESULTS.md`, `TEST-DATA.md`, then `REPORT.md` in the
owner's five-part order.

## 8. Threats to validity

- **Short, single-section quotes** (§1.2). The metric cannot see long or cross-section answers. A null here
  is a null for short quotes only.
- **Larger chunks make hit@k mechanically easier per slot.** That is what HB is for; the equal-depth result
  alone is not a statement about chunking quality.
- **The two arms may share many chunks.** Where a section is cut the same way in both, the chunk is the
  same; the two arms differ where a section is longer than S's ceiling and where small pieces merge
  differently. How much they share is measured by the census, and §5 states when a high share makes H1
  uninformative.
- **HB depends on k\*.** It is chosen from context lengths alone, but the size of the hurdle (what S gains
  between k = 5 and k\*) is only known for k\* = 10.
- **Seen question set** (§1.2), fourth use.
- **Passages were cut by a sentence segmenter** (Punkt, [H2H-FI] `passages_segmenter`), and both arms use it;
  no bias between them.
- **Reranker window** (§3.3): if it cuts one arm's chunks more than the other's, the reranked settings
  compare chunking plus truncation. The pre-freeze corpus share is a lower bound (no glossary); the figure
  in the sentence is the post-run one on returned passages.
- **Context is estimated** as chars/4 (settled by the drafter, Q12); k\* and the token budget inherit that. The census reports real
  token counts per arm so the estimate's bias can be seen; it is the same function for both arms.
- **Two builds per arm.** Two builds give a range for the cost figures, not a variance; both ran in one
  session on one fleet; and with no true difference the ranges separate by chance one time in three
  (§4.4). A saving that clears the range here could still fail to on another day.
- **One corpus, one embedder, and the decision is on the reranked hybrid setting.** The vector-only result
  for fixed-token 1,024 chunks was clearly negative (§1.1). Settings (d), (b) and (c) are reported in
  `RESULTS.md` with any disagreement with (a) stated (§3.1); a deployment that retrieves by vectors alone
  should read (b), not (a).
- **`min_piece` is not varied.** The run cannot say what 128 would have done at 1,024; the census gives
  only the geometry.
- **The cost order is a convention** (§4.2); both orders' decisions are printed. Under the chosen
  combination (qualifier, order B) the decision does not weigh context cost at all; a reader who cares
  about context per query must read the qualifier and the two would-be decisions, not the first word.

## 9. Freeze, provenance, release

**The freeze set** (one `main` commit named by the owner): this file; `PLAN.md`; `power.py` and `power.json`
(regenerated byte-identically from a clean tree: `python3 -I -B power.py --out power.json`); the harness
`python/scripts/eval/oa_chunk_eval/` as on `main` at that commit; the report script and its tests (below);
and a public `frozen-inputs.json` with, by sha256 or count: the 17 shard files, the workflow text, the image,
the question-id lists, the per-setting configs and their diff against the h2h's, the frozen `noise.json`
files, the `chunk` object of the two create bodies (not the whole body: the scratch collections of P3 carry other
ids and labels, and the `chunk` object is what defines the arm) and the `spec_hash` values, the four collection ids with their build numbers, the 15 configs (PLAN P4; the three build-2 scoring configs of §2.4 among them), the sentinel chunk counts for both specs, the census
figures (chunks per arm, shared-chunk share, token-length distribution, the `min_piece` comparison), the
reranker window and truncation shares, the reused arms' census, the model ids, the S-prev re-embed sample
hash, and the server and GoWe versions.

**Procedure** (the h2h's): the owner says freeze in writing, naming the commit, the nine decisions of §10, that
build 2 is in (or was dropped at P4), the server version, the tools tag and the GoWe server version; `sha256sum PREREG.md` and a UTC time go into a
private `PREREG.sha256`; a signed annotated tag `prereg-sent1024s-h2h-2026-12` carries every sha256; **one
commit records the freeze in `README.md` before the run starts** (the h2h missed this, its D-6).

**Code needed, written and reviewed before the freeze.** (1) A census script: chunks the pinned shard files
offline with `build_chunker` exactly as `ingest_shard.py` does, no embedding, no store. (2) A truncation
script: reranker-tokenizer lengths of pairs, offline. (3) The report: the h2h's `h2h_report.py` is that
study's record and is not edited; this study gets its own script on the same pattern (two decision arms,
the §4.1 sequence, k\*, hit @ l tokens, the cost table, the §4.5 sentences, both cost orders, the gates, the
public-file guard), with tests for every §4.5 row, each gate, the k\* rule on synthetic context lengths and
the R band. Every artifact any of them writes embeds `experiment_provenance()`; a run from a dirty tree or
with untracked files is `citable: false` and is not used. Harnesses run with `PYTHONPATH=python` from the
frozen checkout.

**Public here after the run:** this file, `PLAN.md`, `README.md`, `power.py`, `power.json`,
`frozen-inputs.json`, `artifacts/` (the report and a counts-only ingest and cost summary), `RESULTS.md`,
`TEST-DATA.md`, `REPORT.md`, `DEVIATIONS.md` if any. **Private:** configs, the manifest, per-question files,
retrieval rows, receipts, worker stderr, census and truncation per-chunk files, the re-embed ids and cosines,
`PREREG.sha256`.

## 10. Owner decisions (2026-12-08 and 2026-12-09, before the freeze)

1. **Q1, the role of the equal-context test:** `HB_ROLE` = qualifier. HB and E_B are always computed and
   printed and choose the wording; they do not gate. What the gate form would have decided is printed as
   information.
2. **Q2, `min_piece`:** 256.
3. **Q3, S:** rebuilt beside sent1024s; the h2h's S collection is re-retrieved as a continuity check.
4. **Q5, cost order:** B (stored chunks). The h2h's ctx@5 threshold rule is not carried over.

5. **Q4, the budget-match form:** k\*, with the ten-deep (nominal) figure printed beside it.
6. **Q6, the reranker window:** established by the probe; if sent1024s is cut more than S by over 1
   percentage point, proceed and state it in the sentence.
7. **Q9, power:** run; a failed H1 at a discordance above 0.15 is reported as unresolved.

8. **Q7, the tools image and a second build:** tools image v1.6.24-b1 for everything, and **each arm built
   twice** on it. Build 1 is primary and carries the decision; build 2 is descriptive (cost spread,
   determinism, one replication figure) and has its own go (§2.4). The owner's first answer, a second pair
   on the newest tools image, could not be applied because v1.6.24-b1 is the newest released tools
   image (`cwl/tool-image.receipt.json` on `main`; v1.6.25 and v1.6.26 cut no tools image).

9. **The reranker sidecar's library version (2026-12-09):** the sidecar runs `sentence-transformers` 5.6.0,
   outside the `>=3.0,<4` the repository pins; PLAN P1 had this as a stop condition. The owner ruled
   **proceed**: the study measures the served path, and the window and the truncation behaviour were
   established on the installed version (§3.3).

**Build 2 is in.** The freeze statement says so beside the nine decisions; it keeps its own go at R3b and
can still be dropped there (§2.4).

**No owner question is open.** Power (§5) and the decision table (§4.1) are unchanged by the second build:
every test is on build 1, n is 2,035, and `power.json` is as it was.

**Settled by the drafter; the owner may override** (reasons in `OPEN-QUESTIONS.md`): Q8 the fixed-token arms
and S-prev are re-retrieved if their collections exist; Q10 G1b is a flag, not a gate; Q11 the positive
outcome is "cleared", not "deploy", and every copy of S is kept until the write-up is merged; Q12 context
is estimated as chars/4, with real token counts reported beside it; Q13 the decision is taken on the
2,035-question decision set, with all 2,437 retrieved.
