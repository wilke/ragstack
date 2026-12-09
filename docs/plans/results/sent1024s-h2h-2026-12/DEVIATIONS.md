# Deviations from the frozen pre-registration (PREREG sha256 `dd7f7530…c2c3`, tag `prereg-sent1024s-h2h-2026-12`)

Append-only. Each entry follows PREREG §6: what changed, why, when, what had been seen at that time, and which result
it touches. None of the elements PREREG §6 lists as deviations changed: the margin, the sequence and tie-break order,
the cost order, the arms and specs, `min_piece`, the image, the settings and request fields, the decision set, the
bootstrap, `HB_ROLE`, the qualifier table, the stratum guard, k\*'s rule and the R band, the token budgets, the
truncation rule, every gate threshold, the §4.5 wording. The entries below are an operational stop rule, a pause, an
unnamed population in a cost row, and a check that was not made separately. Each says what it touches.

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
  53,614 calls ended ok, with 0 failures and 0 HTTP 503s ([IC] `retrieval_run.per_setting`). The management session
  polled the reranker every 30 s from 16:02 to 16:47 (90 polls, all HTTP 200, maximum `probe_ms` 335). No tenant
  reported slow reranks.

### Note on the probe baseline (to D-R5-1)

The original stop fired after **3,123 calls** of setting (a) (17,059 planned), at 12:54:58. The baseline taken before
the first call was the median of five reads on an idle service: 27.6, 27.7, 28.7, 28.8 and 28.8 ms, median 28.7 ms,
limit 143.5 ms ([IC] `retrieval_run.reranker_baseline_probe_ms`). The three reads that fired were 196.0, 160.2 and
193.0 ms ([IC] `retrieval_run.stop.reads_that_fired_ms`). Two earlier over-limit reads (607.1 and 173.3 ms, in the
first two minutes) had been broken by reads under the limit. PLAN R5 says only "the baseline" and does not say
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
- **What had been seen.** Row counts and statuses only (as D-R5-1).
- **Which result it touches.** None. The **resume count is 1** ([IC] `retrieval_run.resume.resumes_used`: (a) 1,
  (d) 0, (b) 0, (c) 0). Retrieval interleaves every arm per question, so the arms of any one question were always
  retrieved in the same segment, either before or after the pause. Every row before and after carries the same
  server version `1.6.25+67e53fd4…`, and the server's start time did not change ([R] `server_version`,
  `settings.a.server_versions`). The `/health` reads taken after the stop name the same reranker model, and the
  per-minute reads went on answering HTTP 200 through the rest of the run. The W probe was not repeated after the
  pause (PLAN R5 repeats it once, before the first call). The post-run figure, computed on the stored passages of
  every returned top 10, found no passage near the window: the longest pair was 1,423 tokens against W = 4,096
  ([IC] `over_W.table.a`).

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
- **When.** The count was made at 17:11:54, after R5 and `score`, and before the report ran at 17:13:37. It was
  written into the run notes at about 17:40.
- **What had been seen.** No hit or score. `score` had run with its logs read filtered (R6); the report had not run.
  The choice concerns context length only and cannot touch a hit contrast.
- **Which result it touches.** Only the reranker-input row of the cost table, which decides nothing. The alternatives
  are recorded beside it, so the choice changes no conclusion. On the decision set (2,035 questions) the means are
  S 408.15 and sent1024s 750.95 (build 1), against 408.14 and 750.78 on all 2,437. With the question and the four
  special tokens included, the all-question mean pair lengths are 448.19 and 790.84
  ([IC] `reranker_input_tokens.values.<arm>`). In every case the ratio is 1.84 and the verdict *higher, separated*
  ([R] `cost.reranker_input_tokens`).

## D-R6-2: embedding tokens were not counted separately on the exported chunks

- **What changed.** PREREG §4.4 has the row "embedding tokens" measured "from the census and checked on the exported
  chunks". The figures in the report are the census figures ([FI] `census.<arm>.embedded_tokens_total_incl_sentinel`:
  S 266,656,242, sent1024s 266,530,585, in the SFR-Embedding-Mistral tokenizer). The run records hold no separate
  count over the chunk texts exported from the built collections. This write-up found the gap; it was not a decision
  taken at the time.
- **Why it does not matter for the figure.** A chunk id is a hash of the document id and the chunk's character span
  (`ragstack.ingestion.chunkers._chunk_id`). Each build's set of distinct chunk ids equals the census set for its
  spec, by sha256 ([IC] `build1.<arm>.id_set_sha256`, `build2.<arm>.determinism`). The same spans of the same
  documents give the same texts, and the same tokenizer gives the same counts. The census ran inside the tools image
  the ingests used ([FI] `census.ran_in`).
- **What had been seen.** Nothing beyond the id-set equality.
- **Which result it touches.** The embedding-tokens row of the cost table, which decides nothing. Its values stand.
  The separate check PREREG names is *absent*.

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
- **Observations without study effect** are in [REPORT.md](REPORT.md) § *Notes on the run*: the GoWe fleet changed
  after both builds had finished, and ephemeral ports piled up in TIME-WAIT during an ingest.
