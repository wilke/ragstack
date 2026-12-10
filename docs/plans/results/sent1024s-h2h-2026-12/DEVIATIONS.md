# Deviations from the frozen pre-registration (PREREG sha256 `dd7f7530…c2c3`, tag `prereg-sent1024s-h2h-2026-12`)

Append-only. Each entry follows PREREG §6: what changed, why, when, what had been seen at that time, and which result
it touches. None of the elements PREREG §6 lists as deviations changed: the margin, the sequence and tie-break order,
the cost order, the arms and specs, `min_piece`, the image, the settings and request fields, the decision set, the
bootstrap, `HB_ROLE`, the qualifier table, the stratum guard, k\*'s rule and the R band, the token budgets, the
truncation rule, every gate threshold, the §4.5 wording. The entries below are an operational stop rule, a pause, an
unnamed population in a cost row, a check that was not made separately, a choice of store read, and a build-2 figure
the frozen script does not print. Each says what it touches.

Sources: [R] = [`artifacts/report.json`](artifacts/report.json), [IC] =
[`artifacts/ingest-cost-summary.json`](artifacts/ingest-cost-summary.json). Times are UTC, 2026-12-09.

## D-R5-1: the reranker probe limit was re-based under load at the resume of setting (a) (owner ruling)

- **What changed.** PLAN R5 has an operational stop: the reranker's `/health` reports `probe_ms` above five times
  the baseline on three reads in a row. The baseline is the median of five reads taken before the first call. At
  resume 1 of setting (a), on the owner's ruling, the limit was re-based. It became five times the median of five
  `/health` reads taken under the run's own load in the first minute after the resume, capped at 1,000 ms. The new
  limit applied to the rest of setting (a) and to settings (d), (b) and (c). Every other operational stop was
  unchanged: 503s over 2 % of the last 500 calls, `/health` answering 503 or not at all, an embedding endpoint not
  answering, a report of harm to a tenant. So were `max_in_flight` 4, the frozen configs and the harness.
- **The reads.** Re-base reads, 16:03:19 to 16:04:00: 46.3, 88.2, 67.0, 15.3 and 233.2 ms. Median **67.0 ms**,
  limit **335.0 ms** (5 × 67.0, under the 1,000 ms cap) ([IC] `retrieval_run.resume.rebaseline_reads_ms`,
  `.rebaseline_median_ms`, `.limit_ms`, `.cap_ms`).
- **Why.** The idle-based limit stopped setting (a) (see *Note on the probe baseline* below). The idle reads right
  after the stop were 26.5, 32.2 and 30.4 ms ([IC] `retrieval_run.stop.idle_reads_after_stop_ms`). That points to the
  run's own reranked load (4 calls in flight, 50 passages each) as the cause of the high readings, not a fault in the
  shared service. A limit derived from an idle service would stop every loaded run.
- **When.** Ruled after the stop at 12:54:58. Applied from the resume at 16:03:09 to the end of retrieval at
  16:55:52.
- **What had been seen.** Row counts and statuses only: 3,123 ok rows in setting (a), 0 failures, 0 HTTP 503s
  ([IC] `retrieval_run.stop`). No hit, content or score had been read, and no `score` had run.
- **Which result it touches.** None of the data. The retrieval rows are the same harness calls against the same
  frozen configs; the change only governs when the run would have paused. After the resume, **one** per-minute read
  exceeded the new limit (335.9 ms at 16:09:01) and never two in a row, so the re-based rule never fired
  ([IC] `retrieval_run.resume.reads_over_limit_after_resume` 1, `.max_consecutive_over_limit_after_resume` 1). All
  53,614 calls ended ok, with 0 failures and 0 HTTP 503s ([IC] `retrieval_run.per_setting`). Separately, the
  management session's own poller, a different poller from the run's per-minute monitor, read the reranker every
  30 s from 16:02 to 16:47: 90 polls, all HTTP 200, maximum `probe_ms` 335, and no tenant reported slow reranks
  ([IC] `retrieval_run.management_reranker_polls`, a relayed statement from the private run notes). The two maxima
  differ (335.9 against 335) because the pollers read at different moments.

### Note on the probe baseline (to D-R5-1)

The original stop fired after **3,123 calls** of setting (a) (17,059 planned), at 12:54:58. The baseline taken before
the first call was the median of five reads on an idle service: 27.6, 27.7, 28.7, 28.8 and 28.8 ms, median 28.7 ms,
limit 143.5 ms ([IC] `retrieval_run.reranker_baseline_probe_ms`). The three reads that fired were 196.0, 160.2 and
193.0 ms ([IC] `retrieval_run.stop.reads_that_fired_ms`). Two earlier over-limit reads (607.1 and 173.3 ms, in the
first two minutes) had been broken by reads under the limit ([IC] `retrieval_run.health_reads_over_limit.before_stop`). PLAN R5 says only "the baseline" and does not say
whether it is taken idle or under load. The operator took it idle, before the first call, as written. That reading
is what made the rule fire on the run's own load. The stop was operational, not a gate, and it was counted as a stop
with resume 1 of the three allowed in setting (a).

## D-R5-2: the resume of setting (a) came about three hours after the stop (delayed message delivery)

- **What happened.** The operational stop of D-R5-1 paused setting (a) at 12:54:58. The run resumed at 16:03:09, a
  pause of about 3 h 8 min (12:55 to 16:03). The owner's ruling on how to resume reached the run session late,
  because message delivery between sessions was delayed. The run waited for it, as PLAN R5 requires ("after a stop
  the owner decides when to resume").
- **Why it is recorded.** PLAN R5 plans for an owner-timed resume but not for a gap of this length. A long pause
  inside one setting could in principle straddle a change in a shared service.
- **When.** 12:54:58 to 16:03:09, inside setting (a); the other settings ran afterwards without a stop.
- **What had been seen.** Row counts and statuses only (as D-R5-1).
- **Which result it touches.** None found. The **resume count is 1** ([IC] `retrieval_run.resume.resumes_used`:
  (a) 1, (d) 0, (b) 0, (c) 0).
  - *Questions across the pause.* Retrieval interleaves every arm per question. For all but one question, every arm
    was retrieved in the same segment. For one decision-set question S was retrieved before the pause and the other
    six arms after it; S and sent1024s agree on it at hit@5, so it does not enter D's discordant set (segment 1 wrote
    447 ok rows for S and 446 for each other arm; [IC] `retrieval_run.stop.rows_by_arm_segment1`,
    `retrieval_run.pause_split`).
  - *Server and reranker.* Every row before and after carries the same server version `1.6.25+67e53fd4…` ([R]
    `server_version`, `settings.a.server_versions`), and the per-minute version read kept the same server start time
    ([IC] `retrieval_run.server_started_at_unchanged`). The `/health` reads after the stop name the same reranker model,
    and every per-minute read answered HTTP 200 ([IC] `retrieval_run.health_model_after_stop`,
    `.health_reads_all_http_200`).
  - *The reranker window was not re-measured after the pause.* PLAN R5 probes once, before the first call, and about
    82 % of setting (a)'s calls ran after the pause ([IC] `retrieval_run.pause_split.share_of_setting_a_calls_after_pause`).
    The returned-passage lengths cannot show that W was unchanged, because they assume it. The evidence is
    reproduction: S-prev's hit@5 in (a), 82.85 %, equals the h2h's S to four decimals (82.8501; [R]
    `settings.a.reporting_hit5.S-prev`; `../adopted-spec-h2h-2026-11/artifacts/h2h-report.json`
    `settings.a.descriptive.hit5.S`); ft1024o0, with returned pairs up to 1,238 tokens, reproduces the OA eval's C2
    exactly, −0.29 [−1.82, +1.23] ([R] `settings.a.contrasts.C2`); and D is −3.28 on the 366 decision questions
    retrieved before the pause (S alone 23, sent1024s alone 11) and −2.76 on the 1,668 after it (92 against 46;
    descriptive, no interval; [IC] `retrieval_run.pause_split`). A shrunken window would have cut sent1024s more than
    S and widened the loss after the pause; the loss is not larger after it.

## D-R6-1: the population of the cost table's "reranker input" row was chosen by the operator

- **What changed.** PREREG §4.4 defines the row "reranker input" as "the mean reranker-tokenizer length of the
  returned top-10 passages". It does not name the population of questions or say whether special tokens count. The
  operator chose this population: **setting (a)**; the top 10 of each of **all 2,437 retrieved questions**, the same
  population as the post-run over-W figure of PREREG §3.3, 24,370 passages per arm and build; the passage as the API
  sends it to the reranker (content, plus a newline and the symbol glossary when one exists; none did); **passage
  tokens without special tokens**; the `BAAI/bge-reranker-v2-m3` tokenizer at the served snapshot ([IC]
  `reranker_input_tokens.definition`, `.population`, `.tokenizer`).
- **Why.** The row has to be filled before the report runs, and PREREG leaves both choices open. All 2,437 questions
  matches the over-W figure. Passage tokens alone measure what the arm adds to the reranker's work, independent of
  the question.
- **When.** The count was made at 17:11:54, after R5 and `score`, and recorded in the run notes by 17:13:22, before
  the report ran at 17:13:37. (The run notes label the entry "~17:40Z"; the file's time shows it was earlier.)
- **What had been seen.** No hit or score. `score` had run with its logs read filtered (R6); the report had not run.
  The choice concerns context length only and cannot touch a hit contrast.
- **Which result it touches.** Only the reranker-input row of the cost table, which decides nothing. The alternatives
  are recorded beside it, so the choice changes no conclusion. On the decision set (2,035 questions) the means are
  S 408.15 and sent1024s 750.95 (build 1), against 408.14 and 750.78 on all 2,437. With the question and the four
  special tokens included, the all-question mean pair lengths are 448.19 and 790.84
  ([IC] `reranker_input_tokens.values.<arm>`). The ratio is 1.84 for passage tokens on both populations and 1.76 with
  the question and special tokens included; in every case sent1024s is higher, by far more than the build-to-build
  spread ([IC] `reranker_input_tokens.values`; the reported row is [R] `cost.reranker_input_tokens`).

## D-R6-2: embedding tokens were not counted separately on the exported chunks

- **What changed.** PREREG §4.4 has the row "embedding tokens" measured "from the census and checked on the exported
  chunks". The figures in the report are the census figures ([FI] `census.<arm>.embedded_tokens_total_incl_sentinel`:
  S 266,656,242, sent1024s 266,530,585, in the SFR-Embedding-Mistral tokenizer). The run records hold no separate
  count over the chunk texts exported from the built collections. This write-up found the gap; it was not a decision
  taken at the time.
- **Why it happened.** The cost reads of R3 and R3b filled the row from the census pin, and no step of PLAN R3, R3b or
  R6 names the export count; it was not scripted.
- **When.** Found at R7 (2026-12-09), after the report.
- **Why it does not matter for the figure.** A chunk id is a hash of the document id and the chunk's character span
  (`ragstack.ingestion.chunkers._chunk_id`). Each build's set of distinct chunk ids equals the census set for its
  spec, by sha256 ([IC] `build1.<arm>.id_set_sha256`, `build2.<arm>.determinism`). The same spans of the same
  documents give the same texts, and the same tokenizer gives the same counts. The census ran inside the tools image
  the ingests used ([FI] `census.ran_in`).
- **What had been seen.** Nothing beyond the id-set equality.
- **Which result it touches.** The embedding-tokens row of the cost table, which decides nothing. Its values stand.
  The separate check PREREG names is *absent*.

## D-R6-3: the Elasticsearch size of build 2 is the settled read, not the first read after a refresh

- **What changed.** PREREG §4.4 measures the Elasticsearch size as "the index's primary store size in bytes and its
  document count, after a refresh", without saying which read when there are several. Build 1's figures are the first
  reads after R3's refresh (S 1,320,357,992, sent1024s 1,218,465,499; a re-read two minutes later was identical).
  For build 2 the operator used the final re-read at 12:39:59, after both build-2 ingests had settled: S
  1,311,275,659, sent1024s 1,214,659,775 ([IC] `es_read_rule`, `build1.<arm>.elasticsearch`,
  `build2.<arm>.elasticsearch`).
- **Why.** The primary store size moves with segment merges for some minutes after an ingest, while the document count
  stays fixed with 0 deleted. The settled read measures the index rather than a merge in progress, and it was the read
  taken for both build-2 arms at the same moment.
- **When.** 12:40, at the end of R3b, before R4 and before any retrieval.
- **What had been seen.** Cost reads only: store sizes and counts. No retrieval row existed.
- **The alternative and its verdict.** The first post-refresh reads straight after each build-2 ingest were
  1,378,120,896 bytes (S, 12:28:44) and 1,323,603,034 (sent1024s, 11:46:51) ([IC]
  `es_read_rule.first_post_refresh_reads_build2`, `build2.<arm>.elasticsearch.earlier_reads`). With those, sent1024s's
  range (1,218,465,499 – 1,323,603,034) overlaps S's (1,320,357,992 – 1,378,120,896), and the §4.4 verdict for this
  row would be *not separated*.
- **Which result it touches.** Only the Elasticsearch-size row of the cost table, which decides nothing. Its
  "separated" holds on the settled reads only, and RESULTS.md says so under the table. The document counts, the
  stored chunks and every other row are unaffected.

## D-R6-4: context per query for build 2 is absent

- **What changed.** PREREG §4.4 has the two retrieval cost quantities, context per query and reranker input, exist
  "for build 2 in setting (a) only", so build 2's context per query is expected. The frozen report prints context per
  query for build 1 only ([R] `cost.context_per_query`), and no other run record computes it for build 2.
- **Why it happened.** The frozen `report.py` takes context per query from the decision configs' scores, which hold
  build 1's arms; the build-2 scoring configs feed only D₂, E₂ and the between-build discordances. The gap was not
  caught before the freeze.
- **When.** Found at R7 (2026-12-09), after the report; not filled afterwards, since that would be a figure computed
  outside the frozen script.
- **What had been seen.** The report's output.
- **Which result it touches.** The context-per-query row of the cost table, which decides nothing. Build 2's figure
  is *absent*. Build 2 has build 1's chunk ids and its reranker input differs from build 1's by under 0.06 tokens
  ([R] `cost.reranker_input_tokens.spread_*`), so no different conclusion is expected, but none is claimed.

## Notes (not deviations)

- **The reranker sidecar's `sentence-transformers` 5.6.0**, outside the repository's `>=3.0,<4` pin, was ruled
  "proceed" by the owner before the freeze. It is recorded in PREREG §3.3 and §10 (decision 9) and in [FI]
  `owner_decisions.P1_ruling_2026_12_09`. It is not a post-freeze deviation and is not repeated here.
- **The checkout every step ran from** was `3de8bd7c`, the merge that recorded the freeze in `README.md` (PLAN P5:
  "the commit that records the freeze in `README.md`, before R1"). It differs from the freeze commit `cef02bab` in
  `README.md` alone, in 3 lines. No frozen file, harness or library line differs. The report's provenance names it
  ([R] `harness_provenance.commit`).
- **Engine retries** (S build 1 shard 14, S build 2 shard 11, one each, then success) are allowed by PLAN R2. Only a
  task that fails *after* the engine's retries pauses an arm. Stores equal receipts on both builds ([IC] `notes`).
- **Observations without study effect** are in [RESULTS.md](RESULTS.md) § *Procedural notes*: the GoWe fleet changed
  after both builds had finished, and ephemeral ports piled up in TIME-WAIT during an ingest.
- **The R6 preflight** imported `report.py` and ran its cross-check before the report; it is listed under *Exposure*
  in RESULTS.md ([IC] `r6_preflight`).
