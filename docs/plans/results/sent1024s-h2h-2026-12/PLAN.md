# Run plan: sent1024s head-to-head with the adopted 512 spec — v9, frozen 2026-12-09

STATUS: **FROZEN 2026-12-09 with `PREREG.md`, at the commit that `README.md`'s freeze statement and the
signed tag `prereg-sent1024s-h2h-2026-12` name. The pre-freeze steps P1 to P4 have run (2026-12-09); the census of P2 was
re-run inside the tools image and that run is the pin (see P2). Nothing of Part R has run.** This is the step-by-step plan for
`PREREG.md`. It is reviewed with
the pre-registration and frozen with it. Owner decisions of 2026-12-08 are applied: `HB_ROLE` = qualifier,
`min_piece` 256, S rebuilt with the old S collection re-retrieved, cost order B, k\* for the budget match,
proceed-and-state for reranker truncation, run at the stated power (PREREG §10). Q7: every ingest uses the tools
image v1.6.24-b1 and each arm is built twice; build 1 is primary, build 2 is descriptive, has its own go
and can be dropped (PREREG §2.4). No owner question is open.

## Rules that hold for every step

1. **Owner go.** Every step marked *live* touches running infrastructure (the `<dev tenant>` API, `<GoWe
   engine>`, the embedding endpoints, the reranker sidecar, the stores). It starts only on the owner's typed
   go **for that step**. A go for one step is not a go for the next.
2. **Dev tenant only.** Every call goes to `<dev tenant>`. No production instance, no default URL: the base
   URL, the store URLs and the engine URL are passed explicitly, and every script refuses to start when one
   is unset. The conformance suite's lesson applies here too (`docs/plans/README.md` § *a default that
   resolves to production*). **Identity check, before the first call of every session:** the version
   endpoint does not say which tenant answered, so the operator also lists the collections at the base URL
   and compares them with four known study collections and their recorded counts: the h2h's S at 767,984
   and its three reused arms at 705,204, 859,280 and 850,312
   (`../adopted-spec-h2h-2026-11/artifacts/h2h-report.json` `files.arms.S.census.distinct_chunk_ids`,
   `files.reused_census`). The tenant is `<dev tenant>` if **at least two of the four are present under
   their known ids with exactly their recorded counts, and none that is present shows another count**; one
   of them, S-prev included, may have been removed since. From R1 on, the new study collections (two, four after R3b) count
   as known too. Fewer than two: stop, and ask the owner how the tenant is to be identified.
3. **Scratch collections** carry the prefix `scratch-sent1024s-h2h-` and nothing else does. Each is deleted
   in the step that made it, with `?purge=true`, and the deletion is verified by a listing: no id with the
   prefix in `GET /v1/collections`, and both physical stores answer 404.
4. **Services.** This plan starts no service. If a helper process is ever started, its pid is written to a
   file at launch and it is stopped by that pid only, never by a process-name pattern.
5. **Secrets and deployed state.** The study session reads no tenant configuration, environment or secret
   file. Facts about deployed state (the reranker window, on-disk sizes) are asked of `<management session>`,
   which owns it, and recorded with who stated them and when. The dev admin credential is used only on the
   owner's go and is never printed or written into a record.
6. **Provenance.** Every script runs from a clean checkout with `PYTHONPATH=python`; every artifact embeds
   `experiment_provenance()`; an artifact from a dirty tree or with untracked files is not used. Outputs are
   written outside the checkout and copied in.
7. **No model gateway and no LLM.** The only model work is embedding and the cross-encoder, both local
   services of the tenant.
8. **Exposure.** Until the report script has written its output, no one reads a per-question file or score
   of S or sent1024s (PREREG §6).

Roles: **owner** (decides, gives each go); **operator** (the study session; runs the steps);
**`<management session>`** (owns deployed state); **reviewers** (two independent reviews for the
pre-registration and for the tooling, as for every pre-registration in this repository).

## Part P: before the freeze

### P0. Review of this draft — not live

- Do: two independent reviews of `PREREG.md`, this file, `power.py` and `OPEN-QUESTIONS.md`; the owner
  answers the open questions; the answers are written into the draft.
- Stop if: a reviewer finds the decision rule ambiguous on any path, or a quoted number that does not
  resolve to its artifact key.
- Approves: owner.

### P1. The reranker window W — *live* (a probe of at most 20 pairs)

- Go needed: owner, for the probe.
- Do:
  1. `<management session>` states, in writing, for the reranker sidecar that `<dev tenant>` uses: that the
     tenant's API reaches the reranker through that sidecar (the API code builds only the sidecar client,
     `api/deps.py`; the statement confirms the deployed setting), the configured `MAX_LENGTH`, the model id,
     the installed `sentence-transformers` version, and whether `RERANK_INCLUDE_SYMBOL_GLOSSARY` is on.
  2. **The probe (mandatory).** At most 20 rerank pairs against that sidecar: a filler passage with one
     relevant sentence placed at varying token positions around the stated window. W is the position beyond
     which the score falls to the filler's level. It must agree with the stated value.
  3. Offline: in an environment with the sidecar's installed library version, pass long pairs through
     `CrossEncoder`'s own batching and tokenization code (not a reimplementation) at `max_length` W and
     record which member lost tokens and how many. This is the code path P2 uses.
- Record: W, the probe's pairs and scores (private), the stated value, the library version, the glossary
  flag → `frozen-inputs.json`.
- Outcome (2026-12-09): W = 4,096; the installed `sentence-transformers` is 5.6.0, outside the range the
  sidecar's requirements pin. That met the stop condition below; the owner ruled proceed (PREREG §3.3).
- Stop if: the probe and the statement disagree; W cannot be established; the model id is not
  `BAAI/bge-reranker-v2-m3`; the library version is outside the range the sidecar pins; the tenant does not
  use the sidecar scorer.
- Approves: owner.

### P2. Census and truncation share — offline, not live

Reads the 17 pinned shard files (private) and writes private per-chunk files and a public counts summary.
It is CPU work on a shared host: the operator tells the owner before starting.

- Do:
  1. Check the 17 shard files' sha256 against `../adopted-spec-h2h-2026-11/frozen-inputs.json` `shards`.
  2. **Inside the tools image `ragstack-tools-v1.6.24-b1.sif`** (its own code and libraries; not a host
     environment, not `main`), chunk every record with the chunker built
     exactly as `ingest_shard.py` builds it (`build_chunker`, the `hf` token counter of the embedding model,
     read from the local cache with the hub offline), **with the window pinned at 4,080 tokens** (left
     unset, the factory falls back to another value), under three specs: S, sent1024s with `min_piece` 256
     (the arm, owner decision), and sent1024s with `min_piece` 128 (description only: what the choice
     changed; it is not built). Assert `window_budget` 4080 and the expected ceiling on each chunker.
     No embedding, no store, no network.
  3. Per spec: chunks, chunk ids, token-length distribution in the embedding model's tokenizer (median, 90th
     percentile, maximum, share over 640 and over 1,024), `cuts:sibling_merges` and `cuts:short_pieces`,
     total embedded tokens.
  4. Between specs: the share of each arm's chunk ids present in the other (S against each sent1024s spec;
     the two `min_piece` values against each other), and the corpus-level ratio of mean chunk length.
  5. Keep, per spec, the sorted distinct chunk ids (private) and publish their count and sha256: R3
     compares build 1's id set with them.
  6. Truncation, for S and for **both** sent1024s specs: the reranker-tokenizer length of every pair through
     the P1 code path; the share over W and over 512, 1,024, 2,048 and 4,096, and the tokens cut. These
     shares are **lower bounds**: the census has no glossary. The glossary's effect is measured on the 40
     sentinel documents in P3.
- Record: the public summary → `frozen-inputs.json` (`census`, `reranker.truncation`; both question
  allowances, the median of the 2,437 and the longest).
- Stop if:
  - a shard hash differs;
  - **the census's set of S chunk ids is not equal to the set in the h2h's S receipts** (767,816
    main-shard and 168 sentinel ids; `../adopted-spec-h2h-2026-11/artifacts/ingest-gates-summary.json`
    `arms.S.main_chunks`, `.sentinel_chunks`). Equal counts are not enough: the census then does not
    reproduce the ingest;
  - a tokenizer is not in the local cache (do not download without asking);
  - **90 % or more of sent1024s's chunk ids are also S chunk ids** (PREREG §5): the owner decides whether
    the run is still worth its ingests (two, four with build 2).
- Tell the owner, and proceed (owner decision, Q6): the share of chunks over W for the built arm
  (sent1024s with `min_piece` 256) and for S, and their difference. Above 1 percentage point the decision
  sentence must state it (PREREG §3.3).
- Outcome (2026-12-09), the in-image run, which is the pin: S 767,816 + 168 chunks with an id set equal
  to the h2h's S receipts; sent1024s 561,859 + 120; `min_piece` 128 (description only) 611,670 + 130;
  66.5 % of sent1024s's ids are also S's and 48.7 % of S's are also sent1024s's; 0 % of either arm over
  W = 4,096 under both question allowances. No stop condition fired.
- Superseded: a first run on the host, with nltk 3.9.4 where the image has 3.10.4. Punkt split one
  document of main shard 13 differently (a full stop followed by a closing guillemet) and 8 S chunk ids
  differed from the h2h's receipts. No figure of that run is used (PREREG §3.3).
- Approves: owner (rules on the shared share, with these figures).

### P3. Sentinel pass on scratch collections — *live*

- Go needed: owner, for the creates, the two submissions and the purges.
- Do:
  1. List collections; record the tenant-wide count and that no id carries the scratch prefix.
  2. Create `scratch-sent1024s-h2h-s512` and `scratch-sent1024s-h2h-s1024` with the `chunk` objects of the two create bodies of
     PREREG §2.1 (the scratch ids and labels differ from the study's; the pin is on the `chunk` object) (no `embedding` key).
  3. Submit the sentinel shard into each by direct submission of the study workflow text
     (`../adopted-spec-h2h-2026-11/ingest-bulk-h2h.cwl`, sha256 checked first), one after the other.
  4. Check, per arm: 40 documents, 0 failed; the receipt's `chunking` object equals PREREG §6's for that
     arm, `window_budget` 4080 included; `image_commit`, `image_build` 1, `punkt-abbrev-v1`; the staged stderr file exists, holds 0 warning
     lines and agrees with the logs endpoint; Qdrant = Elasticsearch = receipt = distinct ids; the registry
     entry's `spec_hash` and `chunk_params` equal the frozen ones. S: **168 chunks, the h2h's ids**.
     sent1024s: the count equals the census's prediction for the sentinel shard; it is recorded as the pin.
  5. Read the stored glossaries of the sentinel chunks (read-only) and compute the truncation share of the
     full passages, per arm, through the P1 code path.
  6. Purge both, then the verifying listing of rule 3.
  7. Tell the owner the sentinel truncation figures with glossaries (both arms and their difference); the
     study proceeds whatever they are (owner decision, Q6).
- Stop if: a create is refused; any check fails; a purge is refused or the listing is not clean (stop and
  tell the owner before anything else; do not retry a delete by another route).
- Approves: owner.

### P4. Tooling, pins and read-only reads — partly *live* (read-only)

- Do, not live: write the census, truncation and report scripts and their tests (PREREG §9); derive the
  per-setting configs from the h2h's (`ks` 1…10, new `out_dir`s) and write the public key-by-key diff. **The
  configs, all of them (15):**

  | config | settings | arms | used by |
  |---|---|---|---|
  | retrieval | (a), (d), (b), (c): 4 configs | S, sent1024s (build 1), S-prev, ft1024o0, ft512o0; **in (a) also `oa-eval-s-r3` and `oa-eval-sent1024s-r2`** (build 2) | `retrieve` |
  | decision | 4 configs | S, sent1024s (build 1) | `score`, `decide`; the decision |
  | reporting | 4 configs | S, sent1024s (build 1), S-prev, ft1024o0, ft512o0 | `score`; G1b and the secondary contrasts |
  | `b2-pair` | (a) only | S build 2, sent1024s build 2 | `score`; D₂ and E on build 2 |
  | `b2-s` | (a) only | S build 1, S build 2 | `score`; S's between-build discordance |
  | `b2-sent1024s` | (a) only | sent1024s build 1, sent1024s build 2 | `score`; sent1024s's between-build discordance |

  Each has its own `out_dir`. The configs are frozen as written and never edited. At `retrieve`, an arm
  that is dropped, void or not made is left out with `--arm`. `score` has no arm selection and needs a
  usable row in every arm of its config, so a build-2 scoring config is **not run** when one of its arms
  has no complete ledger (PREREG §2.4). A reused arm dropped before the freeze is taken out of the
  retrieval and reporting configs before they are frozen;
  list harness changes since the h2h's freeze commit.
- Do, *live, read-only, owner go*: `/v1/version` of `<dev tenant>`; the `<GoWe engine>` server version and
  the dev worker group's versions; the census of S-prev, ft1024o0 and ft512o0 (registry = Qdrant =
  Elasticsearch; S-prev must be 767,984); the embedding and reranker model ids; the collection count against
  the tenant's limit, with room for four more (two if build 2 is dropped).
- Do, *live, read-only*: `<management session>` states the free space on the volumes that hold the vector
  store and the text index. Needed: room for **four** more collections. One S build is about 12.6 GB of
  raw vectors (767,984 × 4,096 × 4 bytes), before the vector index and the text index; two S builds are
  about 25 GB, and the two sent1024s builds add less than that again (fewer chunks; the census gives the
  figure). The plan asks for at least three times the raw size of all four builds free, with S-prev and
  the other arms kept. If only the primary pair fits, build 2 is dropped before the freeze and the freeze
  statement says so.
- Do, not live: confirm that the h2h's private S receipts (needed for G1a) are present and complete (17
  receipts, 767,984 distinct ids); draw the 200-chunk re-embed sample from S-prev's receipts by seed and
  pin its id hash; run the spec check of PREREG §2.1 from a clean tree and record the command and its
  output (`spec_check`).
- Record: everything → `frozen-inputs.json`; nothing null.
- Stop if: S-prev's census is not 767,984 (G1b becomes *absent*; tell the owner before the freeze); a
  secondary arm is missing (it is dropped in the draft, before the freeze); the tools image named by the
  study text is not in the dev worker group's image directory; the free space is below the stated need; the
  h2h's S receipts are missing (G1a could not be evaluated: tell the owner before the freeze).
- Approves: owner (the reads); reviewers (the tooling: run the tests, mutate a gate and see it fail).

### P5. Freeze — not live

- Do: **before the freeze commit**, `spec_check` is recorded, from a clean tree, from the last commit that
  changes code `spec_check` reads (`python/ragstack` or `spec_check.py`); `frozen-inputs.json` names it.
  Later commits that touch neither (checked with `git diff --stat`) do not require a re-record. It is not re-recorded inside the freeze commit:
  that would change the file being frozen. Then regenerate `power.json` from a clean tree and compare bytes; the owner's freeze statement names the
  commit, the nine decisions of PREREG §10, that build 2 is in (or was dropped at P4), the server
  version, the tools tag and the GoWe server version; private
  `PREREG.sha256`; the signed tag `prereg-sent1024s-h2h-2026-12`; **the commit that records the freeze in
  `README.md`, before R1**.
- Stop if: any open question is unanswered; `frozen-inputs.json` has a null; a review finding is open.
- Approves: owner.

## Part R: the run (after the freeze)

### R1. Create the two primary collections — *live*

- Go needed: owner.
- Do: re-read `/v1/version` (must equal the freeze statement's); list collections and record the count;
  create `oa-eval-s-r2` and `oa-eval-sent1024s` with the frozen bodies; read back both registry entries.
- Pause for an owner ruling if: the server version differs from the freeze statement (PREREG §6's table).
- Stop if: a `spec_hash` or `chunk_params` differs from the pin (the collection is not the frozen arm:
  purge it with a verifying listing and tell the owner).
- Approves: owner.

### R2. Ingest build 1 through GoWe, as in the h2h — *live*

- Go needed: owner, once for S and once for sent1024s.
- Do, per arm, **S first and sent1024s only after S has finished**; never two ingests at once:
  1. Check the 17 shard files' sha256 against the pins, immediately before submitting.
  2. Read and save the engine version and the worker group's versions.
  3. Submit the sentinel shard; run the P3 checks on it (168 for S; the pinned count for sent1024s).
  4. Submit the 16 main shards in one submission of the study text.
  5. On completion save **every page of** the task listing (the h2h saved one page, its D-5), with the
     worker and its version for each of the 16 ingest tasks (wall-time figures name it; PREREG §4.4), the status
     listing with retries and run seconds, every receipt and every staged stderr file.
  6. Check **each of the 16 main-shard receipts**, not only the sentinel's: the full `chunking` object of
     PREREG §6 for that arm (`window_budget` 4080 included), `segmenter_version` `punkt-abbrev-v1`,
     `image_commit`, `image_build` 1, 0 failed documents, and 0 warning lines in its stderr file.
- Stop before submitting if: a shard hash differs (nothing is submitted; tell the owner).
- Pause for an owner ruling (PREREG §6's table) if: the sentinel check fails (the main shards are not
  submitted); a main-shard task fails after the engine's own retries, or a receipt reports failed
  documents. A paused arm is not patched by hand.
- Record, tell the owner, continue (a gate; the decision is then GATE-NOT-EVALUABLE): a main-shard receipt
  with a wrong or missing `chunking` key, segmenter or image; a missing stderr file or one with a warning
  line.
- Tell the owner before each submission if: the engine version or the worker group's versions **differ
  from the baseline recorded at P4** (server 0.35.0; 10 workers, 8 on 0.26.1 and 2 on 0.32.0; PREREG §4.4),
  or from those read at the start of S's ingest. A mixed group is the baseline and is not itself a reason
  to stop. **A change across the host reboot of 2026-12-10 is expected** (the management session expects
  only the 2 workers on 0.32.0 to return): it is recorded, each ingest names the fleet it ran on, and wall
  time and run seconds are compared only between ingests on the same fleet (PREREG §4.4). **Both build-1
  ingests should run before the reboot**; if they cannot, the owner is told before S is submitted. That is not a gate (the worker only launches the
  image), but wall time is a study output here; the owner decides between waiting, proceeding with the
  difference recorded as a deviation, and dropping the wall-time comparison.
- Approves: owner.

### R3. Ingest gates and cost reads — *live*, read-only

- Go needed: owner; `<management session>` reads the on-disk sizes.
- Do: per decision arm, exact counts from Qdrant and Elasticsearch against the receipts' distinct ids;
  compare S's ids with the h2h's S receipts (G1a) and **each arm's set of distinct chunk ids with the
  census's set for that spec** (P2; the set, not the count only); the Elasticsearch
  index's primary store size and document count after a refresh; `<management session>` reads the Qdrant
  collection's on-disk bytes once the optimizer is idle and states the method; GoWe wall time and task run
  seconds from R2's records.
- If a gate fails here (a count differs, G1a fails): **record it, tell the owner at once, and continue
  through R6** so the numbers are printed; the decision is GATE-NOT-EVALUABLE (PREREG §6). Nothing is
  repaired by hand.
- Stop if: a read cannot be made at all (the store does not answer); then nothing later starts.
- Approves: owner (the go, and after hearing the result the go for R3b, or for R4 if build 2 is dropped).

### R3b. Build 2 of both arms — *live*, optional, its own go

Build 2 is descriptive (PREREG §2.4). It starts only after R3 has been read, on a separate owner go, and
the owner may drop it here: the run then goes to R4 with nothing else changed.

- Go needed: owner, one go for the block; it covers the two creates and both ingests, and the owner may
  give it for one arm only.
- Do:
  1. Create `oa-eval-sent1024s-r2` and `oa-eval-s-r3` with the frozen create bodies; read back the registry
     entries (`spec_hash`, `chunk_params`).
  2. Ingest **sent1024s first, then S** (the reverse of build 1's order), one at a time, each exactly as
     R2: shard hashes, engine and worker versions, sentinel shard and its checks, the 16 main shards, every
     page of the listings, every receipt and stderr file, the per-receipt checks.
  3. Read the same counts and sizes as R3 for both build-2 collections (`<management session>` for the
     on-disk bytes, once the optimizer is idle).
  4. Determinism check: per arm, build 2's set of distinct chunk ids against build 1's.
- **Each arm's build 2 is judged on its own.** If anything fails for an arm (a sentinel check, a task, a
  receipt check, the determinism check): record it, tell the owner at once; build 2 is **void for that
  arm** (PREREG §2.4) and its remaining submissions are not made. If the failed arm is sent1024s (which runs
  first), **S build 2 is still ingested**. A void arm is not rerun without a new go.
- Stop build 2 only if: a shard hash differs, or the stores or the engine do not answer. Nothing more of
  build 2 is submitted and the owner is told. **This never halts the primary: R4 proceeds on its own go.**
- Tell the owner if: the engine or worker versions differ from those read during build 1's ingests (the
  spread then includes a fleet change; recorded as a deviation).
- Approves: owner.

### R4. Re-embed check of S-prev — *live*

- Go needed: owner. 200 chunk texts are read from the stores and embedded once.
- Do: fetch, embed, compare with the stored vectors (cosine ≥ 0.999); re-read both model ids. The sample
  is the one drawn at P4 with seed 20261111 (PREREG §6), checked against its pinned id-list sha256 before
  the fetch; it is not redrawn.
- If S-prev is gone, or a cosine is below the threshold: G1b is *absent* (or void) and said to be; the
  decision arms are not touched and the run continues.
- If a model id differs from the freeze: a gate. Record it, tell the owner at once, and continue through
  R6; the decision is GATE-NOT-EVALUABLE.
- Stop if: the stores or the embedding endpoint do not answer (operational; resume on the owner's word).
- Approves: owner.

### R5. Retrieval — *live*

- Go needed: owner. Up to 53,614 calls to `/v1/retrieve` on `<dev tenant>` (48,740 for five arms in four
  settings, plus 2,437 per valid build-2 arm in setting (a) only, 4,874 for both; a dropped or void
  build-2 arm is left out with `--arm`, not by editing the config), at most 4 in flight, arms
  interleaved per question, the four settings in the order (a), (d), (b), (c); each reranked call sends 50
  passages to the shared reranker.
- Do, before the first call:
  1. Repeat the P1 probe (at most 20 pairs); W must equal the frozen W. **If it does not: do not start
     retrieval; pause for an owner ruling** (PREREG §6's table): wait until the frozen W is restored and
     probe again, or continue with the gate recorded (GATE-NOT-EVALUABLE).
  2. Take the baseline of the shared services: five reads of the reranker's `/health` (`probe_ms`), the
     median recorded.
  3. Stage the frozen inputs into every new `out_dir`, verify them by sha256, and check that `retrieve`
     reports the expected number of pending calls (the h2h's first attempt made 0 calls, its D-2).
- Do: run; follow progress by row counts and status only; read the reranker's `/health` once a minute.
- Pause for an owner ruling if: the server version changes during the run (PREREG §6's table: restart the
  affected setting on one version, or continue with the gate recorded).
- Operational stops (each is measured, none is a judgement, none is a gate):
  - more than 2 % of the last 500 calls ended in a 503 after the harness's own waits;
  - the reranker's `/health` answers 503, or reports `probe_ms` above five times the baseline, on three
    reads in a row;
  - an embedding endpoint stops answering;
  - another session or the owner reports that the load is hurting a tenant.
  After a stop the owner decides when to resume. Resumes: at most 3 per setting, each logged. The
  harness counts earlier failures across every arm of the run, so in setting (a) the build-2 arms share
  the failure budget: **on the third resume of setting (a) the build-2 arms are left out with `--arm`**;
  if their rows are then incomplete, build 2's retrieval figures are withheld (*retrieval incomplete*;
  its cost figures stay, PREREG §2.4) and the primary is
  unaffected.
- After the run, *live, read-only*: fetch the stored glossaries of the chunks returned in the top 10 and
  compute, through the P1 code path, the share of returned passages over W per arm and setting. This is
  the required figure of PREREG §3.3.
- Approves: owner.

### R6. Score, cross-check, report — not live

- Do: copy each arm's ledger into the output directories of the configs that score it; `score` per setting
  with `ks` 1…10 (the decision config with S and sent1024s, build 1; the reporting config with build 1 and
  the reused arms; in setting (a) also each of `b2-pair`, `b2-s` and `b2-sent1024s` whose two arms both have
  complete ledgers); k\*, R and R₅ are written per setting before any hit contrast; `decide` on the decision config as the cross-check of PREREG §6; fill the private manifest;
  run the report **once**, `--prereg PREREG.md --prereg-sha256 <frozen>`, output outside the checkout.
- The logs of `score` and `decide` are checked for errors with the hit lines filtered out; nothing is
  changed between `score` and the report.
- Stop if: the report refuses (a hash, the provenance, a missing input). A refusal is fixed only by
  supplying the frozen input; a code change after the freeze is a deviation with what had been seen.
- Approves: operator; the owner acknowledges the decision sentence.

### R7. Write-up — not live

- Do: `artifacts/` (the report as written, and a counts-only ingest and cost summary), `RESULTS.md` with the
  sentence verbatim, `TEST-DATA.md`, `DEVIATIONS.md` if any, then `REPORT.md` in the five-part order
  (hypothesis, results summary, how it was tested, results, conclusion). Every number names its artifact
  key; every point difference says of what, out of how many, from what level to what. The pull request gets
  the review this repository requires, with the reviewer re-running the report from the private inputs.
- Approves: owner (merge).

### R8. After the run — *live* only if something is deleted

- The study collections (two, or four with build 2) are record and are **kept** until the owner says
  otherwise. `oa-eval-s-r2` and `oa-eval-s-r3` duplicate S-prev; all are kept until the write-up is merged,
  then the owner names the ones to remove (Q11). No collection is deleted without the owner's go and a verifying listing. No scratch collection
  exists after P3; the final listing confirms it.
- Approves: owner (any deletion); operator (the final listing).

## Expected effort (from the h2h's record, indicative)

One arm's ingest took 3,569.8 s of GoWe wall time in the h2h
(`../adopted-spec-h2h-2026-11/artifacts/ingest-gates-summary.json` `arms.S.submission_wall_s`), with a second
arm running beside it; two arms in sequence should take about two hours, and four ingests (with build 2)
about four. The h2h's 48,740 retrieval calls
ran in one session (`../adopted-spec-h2h-2026-11/RESULTS.md` § *Provenance*, step 3). Owner time: the open
questions, each go, the freeze statement, the acknowledgement of the decision sentence.
