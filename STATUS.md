# RAGStack — Status

Persistent status across sessions and machines. Read this first to pick up where the project left off.

**Last updated:** 2026-12-24
**Deployed:** eight tenants, image mode, API and stores healthy, per the ragstack-management
session's live `ragstack-ctl fleet status` check on 2026-12-24T12:23Z and its read of the
control plane's job records (~12:30Z). Seven are on server tag
[`v1.6.29`](https://github.com/wilke/ragstack/releases/tag/v1.6.29) (**`87758f0`**), image
`ragstack-server-v1.6.29-b1.sif`: `dev`, `demo`, `lucid-next`, `asm-next`, `clark`, `elrond`
and `genslm` (rolled 2026-12-24 01:27–01:30Z). `literature`, the open-access tenant (created
2026-12-20), is on [`v1.6.28`](https://github.com/wilke/ragstack/releases/tag/v1.6.28)
(`ragstack-server-v1.6.28-b1.sif`); it moves to v1.6.29 only after a gap in its load, no date
set. The image name is what the control plane reports; management did not call `/v1/version`
per tenant. Roll records for v1.6.27–v1.6.29 are in the releases table. The Go tenant API on
`main` (ADR-0016, phase-1 handlers) is deployed to no tenant (management). The old frozen Go
scaffold (`go/cmd/api`, `go/internal/{api,auth,config,grading}`), never deployed, is deleted
(go-api-phase1 P23); grading stays served by Python.
**Tools images:** the newest linked for the `ragstack-dev` and `ragstack-genslm` GoWe worker
groups (and the former `ragstack-hackathon` group) is `ragstack-tools-v1.6.27-b1.sif`
(management, live); no tools image exists for v1.6.28 or v1.6.29. The `literature-embed`
(9 workers) and `literature-load` (1 worker) groups run `ragstack-tools-v1.6.27-b1.sif`,
selected by the `dockerPull` lines of the open-access workflows, not by the image directory
(`/scout/containers/ragstack` holds every tools image from v1.6.5 on); the image file is dated
2026-12-20 23:58Z and the first full batch with it started 2026-12-21 23:37Z (per the rag-d9
open-access session: live check 2026-12-24, batch time from its records).
**`hackathon` no longer exists:** decommissioned 2026-12-23T17:28:22Z (job
`01MAHZ4T6SZN00B7CYRHA9S4T9`, succeeded) and purged 17:29:30Z (`01MAHZ6WS7Y6301X4QS66AYT98`,
succeeded; two earlier purge attempts at 17:28:45 and 17:29:13 failed); a backup bundle is
kept (management).
History: from 2026-10-22 the fleet ran server tag `v1.6.14` (`baf7174`; `dev` 13:32Z,
`asm-next` 15:45Z, then `demo`, `elrond`, `clark`, `lucid-next` and `hackathon`
17:25:33–17:27:04Z). As of 2026-11-03 `dev` was on `v1.6.22` and the rest on `v1.6.14`. By the
v1.6.27 roll (2026-12-20) the six were on `v1.6.22` and `dev` and `genslm` on untagged `main`
builds labelled `v1.6.26+bf1b8ae9`; the steps in between (v1.6.14 → v1.6.22 on the six, `dev`
to the untagged builds, `genslm`'s creation) are outside the 300 newest job records management
read and are not recorded here.
They sit behind the nginx gateway on `:9000` at `/ragstack/<tenant>/api/`, and publicly at
`https://www.bv-brc.org/ragstack/<tenant>/`. `ragstack-ctl fleet status` is the live
view; trust it over this table.

| Tenant | API port | Stores | UI |
|---|---|---|---|
| `lucid-next` | 24000 | mixed | static, artifact `v1.6.14-baf7174a805d` |
| `asm-next` | 24020 | shared | static, artifact `v1.6.14-baf7174a805d` |
| `dev` | 24040 | dedicated | Vite dev server on `:8090`, from the checkout |
| `demo` | 24060 | shared | static, artifact `v1.6.14-baf7174a805d` |
| `clark` | 24100 | dedicated | static, artifact `v1.6.14-baf7174a805d` |
| `elrond` | 24120 | dedicated | static, artifact `v1.6.14-baf7174a805d` |
| `genslm` | not recorded | not recorded | not recorded (tenant per `fleet status` 2026-12-24) |
| `literature` | not recorded | not recorded | not recorded (open-access tenant, created 2026-12-20) |

This table's ports, stores and UI artifacts predate the December rolls and have not been
re-checked (as of 2026-11-03). `hackathon` (24080, dedicated) was removed on 2026-12-23 (above).

In image mode the API runs from the server image, not from the tenant's checkout at
`/rag/repos/tenants/<name>`. The checkout is still needed: `update-code` keeps it at the
image's commit, and `gowe render`, drift checks and dev's UI read it. Tenant data is in
`/rag/data/tenants/<name>` — **note the data dirs drop the `-next` suffix**
(`asm-next` → `/rag/data/tenants/asm`, `lucid-next` → `/rag/data/tenants/lucid`).
`/rag/repos/ragstack` is a **frozen** pre-security checkout (`6d6fcf6`) that serves
nothing and is ~350 commits behind; do not restart anything from it, and do not read
it as documentation. The upgrade procedure is
[docs/runbooks/tenant-upgrade.md](docs/runbooks/tenant-upgrade.md).

> Two facts in this header were wrong until 2026-09-06: `v1.5.3` was recorded as `b0fa27b`
> (it is `652be18`) and `main` as `31ad073`. Distrust either value if you see it quoted
> elsewhere.

📋 **Picking this up cold? Start with [HANDOFF-2026-09-06.md](HANDOFF-2026-09-06.md)** — the
current-state snapshot: the open PR stack, the chunking study's stopped confirmation run, the
one human task that is blocking, live infrastructure, and the failures this line of work
already made. This file remains the long-form project history.

**Released; deployed on `dev` only (2026-10-28 – 2026-11-03): tools tag `v1.6.18` → `ragstack-tools-v1.6.18-b1.sif`,
server tag `v1.6.19` → `ragstack-server-v1.6.19-b1.sif` (dev ≈04:25Z 2026-10-28, `update-code dev` job
01M60C2V7E2WVJ6510FH7Z3W9A), then tools image `ragstack-tools-v1.6.20-b1.sif` and server tag `v1.6.21` →
`ragstack-server-v1.6.21-b1.sif` (dev on the owner's "Upgrade dev", 2026-10-28/29; the v1.6.21 UI artifact is
prepared for the fleet), then server tag `v1.6.22` → `ragstack-server-v1.6.22-b1.sif` (dev 2026-11-03T19:50Z,
`update-code` job 01M6HFDET5SN635XVY9SRG41XZ). `asm-next`, `demo`, `elrond`, `clark`, `lucid-next` and `hackathon` were on v1.6.14
as of 2026-11-03 and on v1.6.22 by the v1.6.27 roll on 2026-12-20 (the step between is not in the job records management read); as of 2026-11-03 the post-roll soak legs had not been run on v1.6.21 or v1.6.22
([handoff](docs/runbooks/handoff-2026-10-29-chunking-release-1.6.21-dev.md)).** Superseded: since 2026-12-24 the fleet is on
v1.6.29 except `literature` (v1.6.28), and `hackathon` is gone (see the top of this file; per ragstack-management,
`ragstack-ctl fleet status` 2026-12-24T12:23Z and job records ~12:30Z). Dev-only settings (as of 2026-11-03):
`MAX_COLLECTIONS_PER_OWNER=100` (admins exempt, no per-user override), `MAX_COLLECTIONS=150` tenant-wide,
`MAX_CHUNKS_PER_COLLECTION=0` (cap off; the per-collection override is registry `collections.max_chunks`).
Caveats: tenant-level GoWe jobs report `chunk_ids=[]`, so verify chunk counts in Qdrant; API-key
principals cannot upload on dev (GoWe needs a person's BV-BRC token); the GoWe
worker cap for bulk loads ([#849](https://github.com/wilke/ragstack/issues/849)) is not yet verified fixed on dev.

**Released; deployed on `dev` only (2026-10-24 02:57Z): tools tag `v1.6.16` → `ragstack-tools-v1.6.16-b1.sif`
(in `/scout/containers/ragstack`), server tag `v1.6.17` → `ragstack-server-v1.6.17-b1.sif` (`update-code dev`
job 01M5NXF7QZH2DA6VXHNC6J56EB; legs A–F green, GoWe receipts carry the new image and `punkt-abbrev-v1`;
[handoff + results](docs/runbooks/handoff-2026-10-24-chunking-release-dev.md)). Other tenants stayed on v1.6.14 (as of 2026-10-24) pending a soak and the #811 plan. The #811 rehearsal ran on the OA subset: re-ingest is an idempotent replace by doc_id on both fixed_token and sentence collections (delta 0 twice); `oa-dev` grew to 1,000 articles / 41,993 chunks.** The chunking release
below, plus [#813](https://github.com/wilke/ragstack/pull/813) and
[#816](https://github.com/wilke/ragstack/pull/816). **`v1.6.15` is a tools tag with no image**:
its image's post-build check found no `nltk` — and neither deployed image had it
([#815](https://github.com/wilke/ragstack/issues/815)): **the whole fleet has segmented
sentences with the regex fallback** while the study, the v1/v2 goldens and every dev session ran
Punkt. #816 puts the chunking extra in both image defs (pinned by a test), makes
`segmenter_version()` report the backend actually in use, and adds the backend assertion to the
post-build checks. Verified before deploy: both images' receipts/labels/sha256, Punkt inside
both, `sentence_spans` in the tools image byte-identical to the v2 goldens, keyed conformance
251/19 + 2 + 2, and the in-process path (sentence `size_unit=tokens` → max 128 tokens; the 503
window refusal). Deployed collections (`clark` semantic, `dev` ×2) remain regex-segmented until
[#811](https://github.com/wilke/ragstack/issues/811).

**Unreleased on `main` (2026-10-23, not yet in any server/tools image) — chunking correctness,
issues #318 and #647, PRs #803 → #802 → #805 → #804, each Fable-reviewed with an independent
suite run and probes.** (1) **Every chunker respects `max_tokens` on every entry point**
(#805): one factory, `chunker_config.resolve_chunk_sizing`, feeds the bulk tools and both API
builders; the in-process path, which capped nothing but `fixed_token`, now caps every method
and answers **503** (not a silent 4096 window) when neither `CHUNK_MAX_TOKENS` nor the
collection endpoint's `/v1/models` yields a window. (2) **`chunk_size` is honoured on the
token path** (#802): chars mean chars; `max_tokens` is a cap enforced at sentence/word
boundaries (`_cap_unit_range`, also used by `SemanticChunker`, which no longer cuts
mid-sentence); `size_unit="tokens"` is the opt-in token budget; `fixed_token` wider than the
window is refused; `size_unit` is collection identity (registry `chunk_params` → `spec_hash`).
No production collection is `sentence`/`words`, so nothing deployed changes shape.
(3) **Punkt is seeded with ~130 biomedical abbreviations** (#804): `SEGMENTER_VERSION =
"punkt-abbrev-v1"` is in every receipt's provenance and every segmentation-cache key; the
regression goldens moved to **`/rag/snapshots/regression/v2`** (v1 untouched).
**Migration owed: every `sentence` / `semantic` / `semantic_pooled` collection needs a full
re-ingest once this ships — [#811](https://github.com/wilke/ragstack/issues/811)** (clark 1,
dev 2, hackathon unchecked; hackathon was decommissioned 2026-12-23). (4) **`jats.article_spans()`** (#803) returns element/section
spans over the article record text, byte-identical text, untitled sections first-class —
the prerequisite for the planned `section` chunk method (#688 §5). Follow-ups: #806–#810.

<details><summary>Historical header (v0.15.0 era, kept for the release narrative below)</summary>

**Current tag:** [`v0.15.0`](https://github.com/wilke/ragstack/releases/tag/v0.15.0) at `28dbb8f` · **`main @ bdeecf4`** (post-v0.15.0 merges below; the **access-control MVP** — users/ownership/sharing/groups, ADR-0003/0004/0005 — is the newest block; **read [ROADMAP.md](ROADMAP.md) for what's next + what blocks what**)
**Branch:** `main` (synced with `origin`). M1 ingest hardening (PR #4), M2 scalable ingestion (PR #5), the multi-endpoint embedder pool (PR #8), tenant isolation (PR #10), LLM answer generation (PR #12), the per-tenant concurrency quota (PR #13), the Elasticsearch BM25 text index + hybrid retrieval (PRs #14/#15/#16), and the **M5 intelligence layer + scholarly ingestion** — query rewriting (PR #17), cross-encoder reranking (PRs #20/#23), JSONL corpus ingestion with metadata enrichment (PRs #19/#22), and the parallel bulk ingester (PR #21) — merged. **v0.11.0** adds M4 Phase 1 (Neo4j graph store + tenant-scoped graph endpoints, PR #35), pluggable chunkers (PR #36), per-request rerank control (PR #33), injectable publisher profiles (PR #34), a shared sidecar HTTP client (PR #32), and upsert-then-prune ingest safety (PR #37). See the sections below.
**v0.12.0** adds M4 Phase 2 — LLM KG extractor + tenant-scoped graph-retrieval fusion (PR #40, folding in the [#38](https://github.com/wilke/ragstack/issues/38) graph tenant fix); `--chunk-method {fixed,sentence,words,semantic}` in the bulk JSONL ingester, with a semantic embed-bridge and `--embedding-api-key` for token-authed embedding endpoints (PR #42); and a standalone chunking-mode comparison eval harness (`python/scripts/eval/chunking_compare.py`) benchmarking fixed/sentence/semantic on retrieval quality + cost (PR #44, recommendation: the uniformly-sized modes — semantic costs most with no quality upside). Open follow-up: Go parity for KG extraction ([#41](https://github.com/wilke/ragstack/issues/41)).
**v0.13.0** adds token-based chunk sizing (PR #45, closes [#43](https://github.com/wilke/ragstack/issues/43)): a `TokenCounter` abstraction (`hf`/`endpoint`/`estimate` backends + fallback chain) and token-budget packing/splitting so no chunk exceeds the embedder's context window. Opt-in `chunk_max_tokens` is wired into the API ingest path (default OFF — no tokenizer load when unset); the bulk ingester gains an `embed_isolated` 400-backstop so one over-window chunk can't abort a run; the estimator defaults conservative. Includes a `/simplify` cleanup pass.
**v0.14.0** adds a 7-way char/token chunking-method comparison eval harness (`python/scripts/eval/chunking_compare_7way.py`, PR #49): it ingests one deterministic 1500-doc subset **seven** ways (char 512/2048, token-window 256/512, sentence/words packed ≤512 tok, semantic token-capped) into isolated `chunkcmp_m7_*` Qdrant/ES stores, then reports chunk structure, token-overflow, ingest cost, and known-item retrieval quality (recall/MRR/nDCG, hybrid + reranked) — committed report + CSV, recommendation `fixed_tok512` (deterministic, fully token-safe 512-tok window, zero embedder overflow). Includes three review fixes (eval-query API-key auth, `cap_oversized` source-offset/id anchoring, overflow-column rewording). The chunking-comparison decks were refreshed with the 7-way results (PR #50).
**v0.15.0** makes the chunking eval statistically rigorous (PR #51): a shared stats layer (`python/scripts/eval/_stats.py`) with paired-bootstrap 95% CIs, pairwise difference CIs, and a hand-rolled Wilcoxon signed-rank + Holm–Bonferroni pass (no scipy), wired into both harnesses; and a **SciFact (BEIR) passage-level benchmark** (`scifact_chunk_eval.py`) with real graded qrels — nDCG@10/recall@{10,20,100}/MAP over 300 claim queries. Result: **no config is distinguishable from `fixed_tok512`** (all Holm p=1.000, all diff-CIs span 0), upgrading the invariance claim from an underpowered known-item null to a CI-backed no-difference on a real IR task. Folds in `cap_oversized`/token-window bug fixes, a recall@100 pool-size fix, and a `/simplify` dedup pass.

**Unreleased (on `main`, post-v0.15.0)** — semantic-ingest throughput + resume correctness in `scripts/ingest_jsonl.py`: (1) **PR #67** fans the semantic breakpoint-embedding out across the pool (2.06×, all 8 GPUs instead of 1-pinned); (2) **PR #68** ([#66](https://github.com/wilke/ragstack/issues/66)) runs `chunker.chunk()` off the event loop via `asyncio.to_thread` so embed+upsert workers overlap CPU sentence-splitting (single in-flight, no bridge hardening); (3) **PR #70** ([#65](https://github.com/wilke/ragstack/issues/65)) adds a `done_ranges` checkpoint frontier — out-of-order batch completions above a stalled gap are durably recorded so a resume skips them instead of re-embedding the whole head region (fixes the "checkpoint sticks at the head line" churn; catalog/doc-metrics stay complete; disabled under `--replace`; a failed seq is never recorded, so no data loss). Follow-ups tracked in [#71](https://github.com/wilke/ragstack/issues/71): `--batch-retries` (the lever for flapping endpoints) **landed** in `ce7cd31`; #66 phase-2 `--chunk-concurrency` **landed** in `578e070` (keeps strict-file-order `seq` assignment so `done_ranges` holds; owner-deprioritized as a latency-only nicety). Still open: bounded producer look-ahead.

**Unreleased (on `main`, post-v0.15.0) — M6 dashboard + auth spine** (merged from parallel sessions; `main @ 3a95050`): the M6 groundwork landed ahead of the SPEC's long-term ordering. **RBAC spine** ([#84](https://github.com/wilke/ragstack/issues/84), PR #81) — `Principal` + roles + `require_role`, admin `GET /v1/config` (URL creds redacted, roles fail-fast). **Tenant-scoped read endpoints** ([#85](https://github.com/wilke/ragstack/issues/85), PR #98) — read-only `GET /v1/stats/stores`, `/v1/graph/stats`, `/v1/health/deep`. **Dashboard SPA scaffold + Explore query console** ([#92](https://github.com/wilke/ragstack/issues/92)/[#93](https://github.com/wilke/ragstack/issues/93), PRs #83/#99; React+Vite+TS). **Config quality-knobs wired into `Settings`** (PR #120 — **six** retrieval knobs now declared *and read* at construction: `rrf_k`, `retrieval_candidate_multiplier`, `multiquery_n`, `graph_context_score`, `graph_context_depth`, `llm_max_context_chars` (config.py:203-214, consumed at deps.py/query.py); defaults equal the prior hardcoded constants, and the phantom `.env` no-ops are removed. **Not** weighted-RRF or a score-threshold — those remain reserved under #123) → unblocks the ablation-harness ([#122](https://github.com/wilke/ragstack/issues/122)) and config-hardening ([#123](https://github.com/wilke/ragstack/issues/123)). `sentence-transformers` pinned `<4` (PR #119). New **[ROADMAP.md](ROADMAP.md)** (PRs #120/#121). **M6 is now in progress**, not "not started" — see the milestone TODOs below.

**Unreleased (on `main`, post-v0.15.0) — chunking size-independence** (this session, PRs **#78/#79/#80**): ingest cost is now independent of document size, fixing a fleet-wide stall on giant no-punctuation data-table docs. **#79** rewrites `split_text_to_token_budget` O(n²)→O(n) (tokenize once + offset-slice) and makes `sentence_spans` **separator-aware** (newline/tab/`;`/whitespace) so a punctuation-free table isn't one 400k-token span; **#80** falls the semantic chunkers back to `fixed_token` above `--semantic-max-sentences` (default 3000 spans) so per-span segmentation-embedding can't flood the pool; **#78** quarantines a single 4xx-bad chunk on the pooled embedder (`embed_isolated`) instead of failing the whole fan-out batch (5xx/network still propagate — no data loss). **Root cause corrected:** the "lambda endpoint flakiness" was *our chunking*, not the endpoints — lambda13 is stable with the fix (validated 12-GPU run, 0 flaps). Branches `fix/chunker-size-independence`, `fix/semantic-oversize-fallback` — delete after confirming merged.

**Unreleased (on `main`, post-v0.15.0) — access-control MVP: users, ownership, sharing, groups** (this session, PRs **#248/#249/#250/#251**, `main @ bdeecf4`). Five sequential units built the auth/sharing spine on three new accepted ADRs — **[ADR-0003](docs/adr/0003-access-control.md)** (a tenant is a Qdrant *instance*; access asserted at the collection, not the chunk; two roles `admin`/`user`; admin bypasses ownership as a logged branch), **[ADR-0004](docs/adr/0004-users-groups-shares.md)** (per-tenant Postgres ACLs; `public` is a built-in group; `read<write<owner` + grant-option; soft revocation), **[ADR-0005](docs/adr/0005-tenant-anatomy.md)** (a tenant = one API endpoint + dedicated stateful stores incl. its own ES; scripted provisioning, [#247](https://github.com/wilke/ragstack/issues/247)):
- **#241/#242 (PR #248)** — `user_store.py` (profile store, first-auth upsert, provisional rows) + open collection creation from a server-default build spec (`MAX_COLLECTIONS` cap, `DEFAULT_ROLE=user`, `researcher` alias; `engineer`/`manager` removed).
- **#243 (PR #249)** — `acl_store.py` + `authz.py`: ownership + shares enforced through **one `resolve_access` seam**; startup backfill makes pre-existing collections `owner=legacy:admin` + public-read (behavior-preserving); read-deny is 404 (leak-safe), write-deny 403-when-readable, store-down 503 (fail-closed).
- **#244 (PR #250)** — grant/revoke share API + ShareDialog UI; a grantee is a subject, a bare BV-BRC username, or `@public`. `_shared_scope` widens a grantee's retrieval to the owner's tenant **only** on a non-default, store-exclusive collection (the review-caught co-resident leak).
- **#245 (PR #251)** — `group_store.py`: native per-tenant groups + members (flat, no nesting); group membership unions into `grants_for_subject`, so `authz.py` needed zero change; `/v1/groups` CRUD + `@group:<id>` share grantee; instant revocation.

Each unit: multi-agent build (map→implement→adversarial verify→fix) + an independent security review before merge — which caught real defects each time (id-reuse ownership hijack #243; the co-resident data leak #244). **Deferred, recorded:** `grant_option`/`write`/delegated shares (a later unit); a group owner is not implicitly a member; the graph leg doesn't receive `_shared_scope` widening (under-exposure); the `new-tenant` provisioning script + the shared→per-tenant ES migration for the two prod tenants ([#247](https://github.com/wilke/ragstack/issues/247)/[#246](https://github.com/wilke/ragstack/issues/246)); federated/global-tenant view (its own future ADR). Build order + migration checklist: [#246](https://github.com/wilke/ragstack/issues/246).

**Unreleased (on `main`, post-v0.15.0) — collection lifecycle + restore ([#358](https://github.com/wilke/ragstack/issues/358), phase 2 of [#353](https://github.com/wilke/ragstack/issues/353))**. Every registry row (all four `collection_store` backends; SQL columns are additive, the JSON backend keeps a `{collections_file}.lifecycle.json` sidecar) carries `state ∈ {active, archiving, dormant, restoring, lost}`, `versions` (the ordered archive versions), `archive_pending` and `last_accessed_at`; transitions are compare-and-swap (`set_state(expect=…)`), `last_accessed_at` is batched (`AccessTracker`, flushed every `collection_access_flush_seconds`, never per request), and `evictable()` is the predicate #359 consumes. On the resolution seam (`enforce_access`, read/write after authz): `dormant` → one restore submitted **as the caller** + **503 with `Retry-After`** (`collection_restore_retry_after`); `restoring` → 503; `lost` → 409 with the reason; keyless/API-key callers get 503 saying a user token is required. `POST /v1/collections/{id}/restore` is the explicit owner-or-admin form (202, idempotent, may retry from `lost`). Restore admission at the active bound ([#381](https://github.com/wilke/ragstack/issues/381)): both paths swap `dormant → restoring` through `CollectionStore.begin_restore` (count + CAS in one atomic section, the create path's `create(limit=…)` mirrored), evicting one LRU archived collection first when the bound is met and answering 503 + `Retry-After` ("tenant at capacity", row left `dormant`) when nothing is evictable — so the physically-present count never exceeds `max_collections` across creates and restores. `cwl/restore-collection.cwl` runs `load_embeddings.py --replay` over the pre-staged `ws://` version dirs: everything verified (sha256s, geometry, `spec_hash` == registry row) before any store is even created — exit 3 (`permanentFailCodes`) marks the collection `lost`, exit 2/1 leave it `dormant` for a retry. Settings (end of `config.py`): `collection_access_flush_seconds`, `collection_state_cache_seconds`, `collection_restore_retry_after`, `collection_restore_timeout`, `collection_restore_poll_interval`, `collection_restore_cwl`, `collection_restore_workflow_name`, `collection_restore_inputs_json`. Not yet: a timed live restore.

**Eviction ([#359](https://github.com/wilke/ragstack/issues/359), phase 4 of #353)**. `max_collections` bounds *physically present* collections (`collection_store.PHYSICAL`: active/archiving/restoring — counted inside each backend's atomic create section); at the bound `POST /v1/collections` evicts exactly one least-recently-accessed `active` collection whose archive is current (`ops/evict.py`: CAS `active → dormant` first, then drop Qdrant + ES; never one with an in-flight job, never the legacy shared surface's or a shared store) and answers **507** with per-reason counts when nothing is evictable; `POST /v1/admin/collections/evict?need=k[&dry_run=true]` is the operator's handle. Jobs carry `collection_id`. Restore admission at the bound landed in #381 (previous paragraph). The graph leg: purge and tombstone replay drop the collection's triples via `GraphStore.delete_collection` (#380, closes #295); eviction deliberately does NOT until the archive has a triples leg (nothing could rebuild it). Not yet: the triples archive leg.

**Graph leg of the lifecycle ([#350](https://github.com/wilke/ragstack/issues/350), phase 6 of #201)**. `POST /v1/collections/{id}/graph[?version=n]` (owner-or-admin, 202, idempotent per version, one in-flight extraction per owner → 429) submits `cwl/graph-extract.cwl` **as the user** over one archived chunk version: `extract-graph` runs `LLMKGExtractor` over its `chunks.jsonl.gz` (#347 stamps, `concurrency` in flight) and emits a version-named delta (`manifest.json` rewritten `graph: true` + `triples.jsonl.gz` — the archive's `triples` role, `archive.write_triples`/`read_triples`) that GoWe post-stages onto `versions/<n>/` (the one intended overwrite); `load-graph` loads it scoped by `(tenant, collection)` within `graph_max_triples_per_collection` (200k; refused whole at exit 4 → job `graph_cap_exceeded`). Delivered completion records the version in the row's `graph_archived_versions` (additive column) — the flag #380's eviction half gates on. Restore replays the leg after the chunks. Off by default; never on the ingest path. Not yet: the eviction gate itself, the #122 graph arm, the default-on decision, the real-LLM throughput measurement.

**Multi-collection retrieval ([#253](https://github.com/wilke/ragstack/issues/253), phase 4 of #201)**. `collections: [id, …]` (1–5 unique ids, mutually exclusive with `collection`) on `/v1/query` and `/v1/retrieve`: every id is resolved and read-authorized before any leg runs (one unknown/unreadable → 404, one dormant → 503 + `Retry-After`, for the whole request), then one already-collection-scoped `HybridRetriever` leg per member runs concurrently, the legs are RRF-fused on `(collection, chunk id)`, the union is cut to `rerank_candidates` and reranked **once**, and every `Source` carries its `collection`. Never a many-valued store filter (#199/#354); the graph leg is one neighbourhood query with `collection IN […]` (exact on Neo4j). `collections: [x]` is byte-for-byte `collection: x` plus the stamp. Not yet: same-spec shared embedding call, DOI-level fuse-time dedup.

**Operational — live 3-corpus A/B rebuild** (test/prod on `coconut`; an experiment, not a repo deliverable): the SFR-Embedding-Mistral (4096-d) scientific corpus (~448k docs) is being rebuilt side-by-side in **three chunking variants** — `ragstack_sfr_tok256`, `ragstack_sfr_tok512`, `ragstack_sfr_semantic` (`semantic_pooled`) — via a 12-GPU sharded loader (coconut `:9001–9008` + lambda13; 24 shards pinned `k%N`; upsert-only + deterministic uuid5 ids). Tracked in the `prod-rebuild-dual-corpus-plan` memory + [`/rag/documents/HANDOFF-2026-07-02.md`](../../documents/HANDOFF-2026-07-02.md). **This A/B currently has no committed eval home** — see the "3-corpus A/B eval gap" TODO below.

**Deployed location (test+prod):** `/rag/` on host `coconut`. See [Production layout](#production-layout-rag) below.


</details>

## Where this fits

| Doc | Role |
|---|---|
| [SPEC.md](SPEC.md) | Architectural north star — data models, milestones (M1–M8), planned endpoints. Authoritative for *intent*. |
| [ROADMAP.md](ROADMAP.md) | **Unified plan** — milestones → workstreams → issues → **dependency graph** + recommended next sequence. Read when deciding *what to build next*. |
| [docs/API.md](docs/API.md) | HTTP API reference — endpoints, auth/tenancy, the retrieval pipeline, metadata filtering, config. Grounded in `contracts/openapi.yaml`. |
| [HANDOFF-2026-09-06.md](HANDOFF-2026-09-06.md) | **Current-state snapshot.** Open PR stack, the chunking study's stopped confirmation run, blocking human task, verified live infrastructure, failures not to repeat. Read before this file when picking up cold. |
| [STATUS.md](STATUS.md) | **This file.** Project history by milestone, open TODOs, checkpoints, how to pick up. |
| [MEMORY.md](MEMORY.md) | Project rules, conventions, failures-and-fixes. Read before coding. |
| [CLAUDE.md](CLAUDE.md) | Operating instructions for Claude Code in this repo (commands, layout, working notes). |
| [docs/DEPLOYMENT.md](docs/DEPLOYMENT.md) | Current single-node deployment (what is actually provisioned today). |
| [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) · [ARCHITECTURE-DEEP-DIVE.md](docs/ARCHITECTURE-DEEP-DIVE.md) | System architecture overview + algorithm/duplication deep-dive. |
| [docs/design/ha-rag-reference-design.md](docs/design/ha-rag-reference-design.md) | Aspirational HA reference design + tri-perspective review (NOT provisioned — see §M8). |
| [docs/model-registry.md](docs/model-registry.md) | Dynamic model registry + task assignment + config-page plan. **Phase 1 shipped** (runtime registry + hot-swap, PR #166); Phases 2–4 planned. |
| [docs/adr/0001-execution-topology.md](docs/adr/0001-execution-topology.md) | ADR-0001 execution topology (GoWe/CWL, Go/Python ownership) — Status: Proposed. |
| [scratchpad.md](scratchpad.md) | Append-only per-session notes — what changed, decisions, rationale. |

## What works today (end-to-end)

- **Monorepo scaffold**: Python (FastAPI, port `8000`) implementation of a shared OpenAPI 3.1 contract under `contracts/`; the Go API is not a peer — it is being rebuilt per [ADR-0016](docs/adr/0016-go-serving-plane.md) and `docs/design/go-api-phase1.md`, and no tenant runs it.
- **Conformance suite**: HTTP black-box tests in `conformance/` runnable against either implementation via `RAGSTACK_BASE_URL`/`RAGSTACK_IMPL`.
- **Two deployment paths**:
  - Docker Compose (`make up-python` / `make infra-up`; the Go API compose service went with the old scaffold in go-api-phase1 P23).
  - **Apptainer rootless** (`make infra-up-apptainer`, `make sidecars-up-apptainer`) — preferred on hosts without Docker. Every writable container path is bind-mounted to a persistent host dir under `apptainer/data/`.
- **Infra stack**: Qdrant, Elasticsearch, Neo4j, Postgres, Redis — verified persistence across down/up cycles.
- **Tools-image identity** ([ADR-0010](docs/adr/0010-tool-image-binding.md) step 1, [#655](https://github.com/wilke/ragstack/issues/655)): `python -m ragstack.version` derives the repo version (`v1.6.4` / `v1.6.4+<sha>`; the only derivation of the repo version (other tools run `git describe` for their own stamps, never to produce it); `ragstack.__version__` and `GET /v1/version` carry it as PEP 440), `apptainer/build-tools-image.sh` builds a self-labelled, receipted `ragstack-tools-<version>-b<N>.sif`, `python/scripts/stamp_tool_image.py` stamps a receipt into every `dockerPull`/`dockerImageId`, and the tree-wide pin test holds `cwl/*.cwl` to *unstamped or stamped, never mixed*. `GOWE_TOOL_IMAGE` is retired (boot refuses it). See `apptainer/README.md`.
- **Embedding sidecar**: BAAI/bge-base-en-v1.5 (768-d, CPU) on `:50053`.
- **Qdrant integration**: `python/ragstack/stores/qdrant.py` implements the `VectorStore` protocol; CLI tools `python/scripts/{ingest_chunks,search}.py` provide round-trip ingest + semantic search with payload filtering.
- **Embedder abstraction**: `python/ragstack/embedders.py` supports both the local sidecar and any OpenAI-compatible endpoint (e.g. vLLM `--runner pooling`), selectable via `--embedding-api {sidecar,openai}`.
- **Multi-endpoint fan-out** (PR #8): `python/ragstack/embed_pool.py` load-balances embedding across several endpoints (e.g. vLLM replicas on the H200s) with least-loaded routing, a global concurrency cap, failover, and lazy health re-probing. Enabled via `EMBEDDING_ENDPOINTS`; both CLIs accept multiple `--embedding-url`. See the pool section below.
- **Functional REST API** (post-`9114fd1`): `/v1/ingest` runs the real load→chunk→embed→upsert pipeline against Qdrant; `/v1/retrieve` and `/v1/query` run the full M5 pipeline — **query rewrite** (`passthrough`/`multiquery`/`hyde`, PR #17) → `HybridRetriever` dense (Qdrant) + BM25 (Elasticsearch) per variant, tenant-scoped on both legs (PR #15) → **RRF fuse** → optional **cross-encoder rerank** (crossencoder sidecar, PR #20) → answer generation (PR #12). Every stage degrades gracefully (failures return 200 + sources). `DELETE /v1/documents/{id}` removes a doc from both legs.

## M1 ingest hardening (merged in `v0.4.0`, PR #4)

Shortest-path hardening of the PDF→chunk→embed→store→retrieve loop, from the multi-team plan in [`docs/m1-scalable-pdf-ingest-plan.md`](docs/m1-scalable-pdf-ingest-plan.md). 7 feature commits + 5 post-review fixes, 76 tests (73 pass, 3 skip — the skips are PDF tests needing the `pdf` extra) + a live integration pass against real Qdrant + the BGE sidecar. Merged to `main` via merge commit `03d549e`. What landed:

1. **Deterministic IDs** (`9bd3376`) — `loaders.py` doc IDs and `chunkers.py` chunk IDs are now `uuid5`-derived (was random `uuid4` at *both* layers), so re-ingesting a document overwrites in place instead of **silently duplicating the corpus** in Qdrant.
2. **PDF + loader registry + LFI confinement** (`16de832`) — `PdfLoader` (PyMuPDF, lazy `pdf` extra), `LoaderRegistry` dispatch by extension, and `INGEST_ROOT` confinement closing the arbitrary-file-read where `request.source` flowed into `open()`.
3. **Async ingest + JobStore** (`c73da0c`) — `/v1/ingest` returns `accepted` + a real `job_id` and runs in the background; `GET /v1/ingest/{job_id}` reports real status (accepted→running→completed/failed) from `jobstore.py` (in-memory or durable stdlib-sqlite).
4. **Bounded + poison-isolated embed** (`e14fe3b`) — `BatchingEmbedder` bounds request size by item/token budget and bisects a failing batch to quarantine a poison input (re-raising infra errors); `OpenAIEmbedder` now sorts response data by returned index.
5. **Dim reconciliation + (model,dim) collection scoping** (`5f95898`) — collections are auto-named `f(model,dim)`; `ensure_collection` hard-fails on a vector-size mismatch instead of writing mixed vectors. **The core protection for the "test different embedding models" workflow.**
6. **Loud non-durable fallback** (`9a78a5a`) — `require_durable_backends` makes a missing/unreachable Qdrant a fatal startup error instead of a silent degrade to in-memory.
7. **Security gate** (`27b810b`) — API-key auth on `/v1` (constant-time, `/health` open), CORS credentials no longer combined with the wildcard origin, and a production startup gate requiring `api_keys` + `ingest_root`.

**Live smoke test (coconut, prod-like config):** auth 401/200, async ingest→poll→completed, real BGE upsert (0→1 points), retrieval score 0.728, **re-ingest kept point count at 1 (idempotency proven)**, and `/etc/passwd` ingest rejected by `INGEST_ROOT`.

**Post-review hardening** (after the PR review + Copilot pass):

8. **SqliteJobStore connection leak** (`aa862c8`) — every op used `with conn:` (a transaction manager that commits but never closes), leaking a connection/fd per call on the durable path; now wrapped in `closing(...)`.
9. **Replace-on-reingest** (`3dbf9af`) — deterministic IDs only made a *byte-identical* re-ingest idempotent; an *edited* document chunks at shifted offsets (new chunk IDs) and the old chunks lingered as orphans. `pipeline.ingest` now deletes each doc's prior chunks (vector + text + graph) before upserting, after a successful embed so a transient failure can't destroy good data first.
10. **Reap interrupted jobs** (`3c0a96e`) — ingest runs as in-process background tasks, so a restart left durable jobs stuck `running` forever. `JobStore.fail_interrupted()` runs at startup and marks every non-terminal job `failed`/`interrupted`.
11. **Defensive dim check** (`d2ed334`, Copilot note) — `_existing_vector_size` walks the Qdrant config via `getattr` so an unexpected shape skips the optional check instead of raising `AttributeError` and hard-failing startup.
12. **Empty re-ingest no longer wipes data** (`b3b614e`, Copilot note) — the replace step in #9 deleted a document's prior chunks unconditionally; a re-ingest yielding no embeddable chunks (empty doc or all-quarantined) destroyed the prior version and upserted nothing. `pipeline.ingest` now raises `EmptyIngestError` before the delete phase, so the prior corpus survives and the job records `failed`.

Still open in M1: tenant isolation (server-side `tenant_id`). Conformance HTTP tests against the live flow remain a near-term TODO. **Residual on #9:** a crash *between* the deletes and the upsert leaves that one document empty until the next re-ingest — atomic replace needs Qdrant delete+upsert in one batch or the M2 job-resumability work; tracked for M2. **Caveat on #10:** `fail_interrupted()` reaps *all* non-terminal jobs at startup; under the durable sqlite store with **multiple uvicorn workers** a (re)starting worker would mark another worker's legitimately-running jobs failed. Fine for the current single-process model; needs a worker/lease guard before multi-worker.

## M2 scalable ingestion (merged in `v0.5.0`, PR #5)

Resumable 1→500k ingestion on a durable checkpoint, per the plan in [`docs/m1-scalable-pdf-ingest-plan.md`](docs/m1-scalable-pdf-ingest-plan.md) (M2 section). Merged to `main` via merge commit `284a344`. What landed:

1. **Sharded-ingestion seam** (`458a428`) — `manifest.py` (`build_manifest` expands a file or directory into `WorkItem`s whose `item_id` == the loader's document id), `backends.py` (`IngestBackend` protocol + `LocalAsyncIORunner`: bounded asyncio concurrency, no broker; Parsl/GoWe/k8s slot in later), `sharded.py` (`ShardedIngestor` runs a manifest through the pipeline with per-item failure isolation).
2. **Per-item state + resumability** (`25c8cee`) — `JobStore` gains `add_items`/`mark_item`/`completed_item_ids`/`item_counts` (InMemory + Sqlite). `ShardedIngestor` with a job_store skips already-completed items and checkpoints each as it lands. **The resume mechanism works at the ingestor level but is not yet reachable through the API** (every `POST` mints a new job_id; no resume trigger) — see [#6](https://github.com/wilke/ragstack/issues/6).
3. **PostgresJobStore** (`9d001ea`) — multi-process checkpoint of record via asyncpg (lazy pool/schema); new `postgres` extra; selected by `JOB_STORE_BACKEND=postgres` + `postgres_dsn`. Verified live against Postgres 16.
4. **Batch/directory endpoint** (`075a8fb`) — `/v1/ingest` accepts a directory (recursive, `.pdf/.txt/.md`); `GET` reports per-document `items` counts (contract: optional `items` added to `IngestResponse`). A single file is a 1-item manifest, so one path serves both scales.

**Live smoke (coconut, Postgres job store):** directory of 3 docs → job `completed`, `items={total:3,completed:3}`, Qdrant 0→3 points, 3 `job_items` rows in Postgres, re-ingest kept 3 points (idempotent).

**Post-review fixes** (PR review + Copilot pass):

5. **Manifest root re-confinement** (`1d2d338`) — `build_manifest` confined only the top-level source; `rglob` follows symlinks, so a link inside the root escaping it got enumerated. Each file is now re-confined; escaping symlinks are skipped.
6. **Postgres-safe startup + clean shutdown** (`16f1067`) — `fail_interrupted()` is unscoped (marks *all* non-terminal jobs failed), so it's skipped for the multi-process `postgres` backend (memory/sqlite still reap); job store is closed on shutdown so the asyncpg pool doesn't leak.
7. **Status/back-compat correctness** (`c775e96`) — don't overwrite `chunk_ids` on a resume-skip; `_final_status()` treats leftover `pending` (with nothing completed) as `failed` so a wholesale-failed shard isn't reported `completed`; corrected the endpoint's over-claimed resume docstring.
8. **Quality cleanup** (`f0e0694`, `/simplify`) — deduped the sqlite/postgres stores' shared logic (`_prepare_job_update`, `_fold_status_counts`, `_JOB_UPDATE_COLUMNS`); moved `close()` and the Postgres `fail_interrupted` no-op onto the `JobStore` protocol/store (lifespan no longer branches on backend name); collapsed `_final_status` and `build_manifest`. No behavior change.

Still open in M2:
- **API-level resume wiring** — [#6](https://github.com/wilke/ragstack/issues/6): the resume mechanism exists but no endpoint/startup path triggers it, so a crashed batch re-embeds everything on re-submit.
- **Per-owner lease for `fail_interrupted` under Postgres** — [#7](https://github.com/wilke/ragstack/issues/7): the startup sweep is unsafe across workers and is currently disabled for Postgres, so crashed Postgres jobs aren't reaped until a lease/heartbeat scopes ownership.
- Off-request *resumable* manifest build for very large submits (today the build is off-request but in-memory).
- Multi-endpoint embedder pool — **landed in PR #8** (see the section below). Per-tenant concurrency quota **landed in PR #13** (v0.8.0).

## Multi-endpoint embedder pool (merged, PR #8)

The last item on the M2 work-list. `python/ragstack/embed_pool.py` — `PooledEmbedder` satisfies the `Embedder` protocol and drops in behind `BatchingEmbedder` exactly like a single embedder. Merged to `main` via merge commit `a4432ac`. What landed:

1. **Routing + backpressure + failover + health** — least-loaded selection across endpoints; a global semaphore caps total in-flight requests; a 5xx / network / **retriable-4xx (429·408·425)** failure fails over to another endpoint (5xx/network demote the endpoint, a busy 429 does not), while every other 4xx propagates unchanged so `BatchingEmbedder` still quarantines genuine bad input; endpoints are re-probed lazily every `health_interval` so a recovered one rejoins the rotation.
2. **Wiring + config** — `deps._build_embedder` picks the pool when `embedding_endpoints` has >1 URL, else the single `embedding_sidecar_url`; both wrapped in `BatchingEmbedder`. New config: `embedding_endpoints` (accepts comma-separated **or** JSON-array env input via `Annotated[..., NoDecode]`), `embedding_max_concurrency`, `embedding_health_path`. CLIs `ingest_chunks.py`/`search.py` take multiple `--embedding-url` (`nargs="+"`) so bulk ingestion fans out.

12 pool unit tests (routing, failover/demotion, all-fail→RuntimeError, 4xx-propagates, retriable-4xx-fails-over, 5xx-fails-over, backpressure cap, least-loaded distribution, end-to-end health recovery, interval gating, health probing); full suite **109 pass / 4 skip**; repo `ruff check .` clean.

**Post-review fixes** (`/review` + Copilot): retriable-4xx now fails over instead of being mis-quarantined; the health refresh moved *outside* the backpressure semaphore so a slow probe can't hold a permit; `e.response is not None` guard before reading `status_code`; configurable `embedding_health_path` for OpenAI/vLLM backends without `/health` under the embeddings base; test `AsyncClient`-leak fixture; also cleared 5 pre-existing repo-wide ruff errors.

**Per-tenant concurrency quota:** **landed in PR #13** (v0.8.0) — once tenant identity flowed end-to-end (tenant isolation, PR #10), `TenantQuota` caps in-flight ingest items + queries per tenant via a `tenant_slot` dependency. Set `tenant_max_concurrency` below `embedding_max_concurrency` for real isolation.

## Hybrid retrieval — Elasticsearch BM25 text index (merged in `v0.9.0`, PRs #14/#15/#16)

Makes the text-index leg real and routes retrieval through the already-coded `HybridRetriever` (dense vector + BM25, fused via Reciprocal Rank Fusion), replacing vector-only retrieval. Closes the "text index written but never read" gap and the Medium-term "Elasticsearch `TextIndex` adapter" TODO. Tagged at `2947414`. What landed:

1. **`ElasticsearchTextIndex` (BM25), tenant-scoped** (PR #15) — `python/ragstack/stores/elasticsearch.py` over ES BM25, scoped exactly like the Qdrant store: the ES document id is `tenant:chunk_id` (same source under two tenants → distinct docs), searches filter to the caller's readable tenants (`terms`, mirroring Qdrant `MatchAny`), delete is tenant-scoped. Full chunk metadata is persisted and rehydrated so RRF fusion doesn't clobber metadata-rich vector hits. Lazy client import (optional `text` extra; `[async]` pulls `aiohttp` for `AsyncElasticsearch`).
2. **Config + durable gate** (PR #15) — `text_backend` (`memory` | `elasticsearch`) + `elasticsearch_api_key`; `_build_text_index` builds ES when configured and **hard-fails under `require_durable_backends`** (mirroring Qdrant — closes the old "text index is in-memory" warning gap); `ensure_index` readiness gate at startup; ES client closed on shutdown.
3. **Hybrid wiring** (PR #15) — `/v1/retrieve` and `/v1/query` go through `HybridRetriever` via `get_retriever`; the tenant scope reaches **both** legs, so isolation holds in hybrid retrieval. `DELETE /v1/documents/{id}` now purges **both** legs (vector + text) so a deleted doc can't resurface via BM25.
4. **jsonschema dev dep** (PR #14) — `jsonschema>=4.22` (matched to conformance's floor) so the 4 conformance schema-validation tests collect and run (was importing 13, silently skipping 4).

**Live hybrid smoke** (coconut: real Qdrant + BGE sidecar + Elasticsearch 8.13 + Postgres jobs, dedicated test index): ingest writes to both Qdrant and ES (ES index = 3 docs); a lexical query (`"reciprocal rank fusion"`) surfaces the exact-term doc top via the BM25 leg; tenant isolation holds across both legs (alice sees own+public, not bob).

**Post-review hardening** (PRs #15/#16, `/review` + Copilot pass):
- ES `bulk()` now inspects the response and raises on partial failure (was silently dropping docs that never got indexed → a later BM25 search would miss them while ingest reported success).
- Full metadata round-trips through ES (was `tenant_id` only), and filters target `metadata.<key>` (keyword via a dynamic template) for parity with the vector store's metadata-based filtering.
- `ensure_index` creates idempotently and swallows `resource_already_exists_exception` (was a check-then-create TOCTOU race that could crash concurrent / `require_durable_backends` startup).
- `_build_query` fails closed on a missing/empty `tenant_id` filter (an unscoped search would otherwise return chunks across all tenants).

Still off: the graph retrieval leg (`use_graph` flows through but no graph store is wired) until M4/M5. Enable ES with `TEXT_BACKEND=elasticsearch` (+ existing `ELASTICSEARCH_URL`/`_INDEX`). 147 unit/api tests pass; live ES integration test exercises tenant-scoped BM25 search/delete + metadata round-trip (skips if ES absent).

## M5 intelligence + scholarly ingestion (merged in `v0.10.0`, PRs #17/#19/#20/#21/#22/#23)

The M5 retrieval-intelligence layer plus a scholarly-corpus ingestion path. Tagged at `3679436`. What landed:

1. **Query rewriting** (PR #17) — `/v1/query` and `/v1/retrieve` expand the query into retrieval variants per `rewrite_strategies` (`passthrough` default; `multiquery` + `hyde` when an LLM is configured), retrieve each variant concurrently (`asyncio.gather`), and RRF-fuse. Unknown/failing strategies degrade to the plain query. `OpenAILLM.complete_text` backs the rewriters. (#750 later extended this to `/v1/retrieve`)
2. **Cross-encoder reranking** (PRs #20/#23) — `SidecarReranker` posts the fused pool to the crossencoder sidecar (`:50052`), maps `(scores, indices)` back onto chunks, and cuts to `top_k`. Opt-in (`RERANK_ENABLED`); a deeper `rerank_candidates` pool is fetched when on. Hardened post-review: aligned model defaults across launch paths + startup `/health` model check; sidecar-index validation (range/uniqueness → degrade, not corrupt); `top_k` forwarded to shrink the response; `top_k` on the `Scorer` protocol so implementers are interchangeable; `top_k>=1` request validation. A rerank failure degrades to the fused order (never a 500).
3. **JSONL corpus ingestion + scholarly enrichment** (PRs #19/#22) — `ingestion/enrich.py` recovers DOI / title / authors / citations / year / doc_type from the sparse extraction dumps; `JsonlLoader` registered for `.jsonl`; `scripts/ingest_jsonl.py` streams a multi-hundred-MB dump → chunk → embed → upsert (+ optional ES), resumable via an atomic line checkpoint that persists the active `--doc-types` filter (fail-closed on a mismatched resume) and replaces a doc's prior chunks before upsert (no orphans). `--catalog-out` writes the full per-doc metadata catalog (lockstep with the checkpoint so it can't outrun a resume). **Neighbor-context metadata** (`link_neighbors`/`link_neighbors_by_document`, chunkers.py) stamps `chunk_index`/`prev_chunk_id`/`next_chunk_id` on each doc's ordered chunks (applied in both the API pipeline and bulk-ingest paths; test `test_link_neighbors.py`) — the retrieval-time window/neighbor-expansion signal the dashboard's deferred neighbor-context view relies on.
4. **Parallel bulk ingester** (PR #21) — `ingest_jsonl.py`'s index path is a bounded producer→worker pipeline: `--concurrency N` workers embed+upsert in parallel (fan-out across the embedder pool), with ordered crash-safe checkpointing (each batch carries a seq + last line; the checkpoint advances only over the contiguous completed prefix). A failed batch stalls the checkpoint at the gap and exits non-zero; `--resume` reprocesses from there. **Post-v0.15.0 (PR #70, [#65](https://github.com/wilke/ragstack/issues/65)):** the checkpoint also persists `done_ranges` — batches that completed *out of order above* the stalled prefix — so a resume skips them instead of re-embedding the whole head region every restart. The failed seq is still never recorded (no data loss); the skip is disabled under `--replace`.
5. **mypy baseline cleanup** (PR #18 + follow-ups) — the 11 pre-existing mypy errors are fixed; `python/` type-checks clean.

**Validation:** live corpus (11,573 records): DOI recovered for ~88%, reference lists for ~94% of articles, PubMed cross-check 12/12 DOIs / 6/6 titles. Live rerank smoke promoted an on-topic AAC chunk to top-1 over an off-topic one. Parallel ingest verified idempotent under `--concurrency 4`. 211 unit/api tests pass; ruff + mypy clean.

**This completes M5's core** (query rewriters + cross-encoder reranking + hybrid RRF). Still off: graph-augmented retrieval (`use_graph` flows through but no graph store is wired) until M4. Follow-ups tracked as issues [#25](https://github.com/wilke/ragstack/issues/25)–[#28](https://github.com/wilke/ragstack/issues/28) (consolidate the script onto `IngestionPipeline`; make enrichment publisher-config-driven; per-request rerank opt-out; shared sidecar-client base).

## M4 Phase 1 + extensibility (merged in `v0.11.0`, PRs #32–#37)

A batch of feature + hardening work, each reviewed (multi-agent) and fixed before merge. Tagged at `e89d3f6`.

1. **M4 Phase 1 — knowledge graph** (PR #35): `Neo4jGraphStore` (`graph` extra) behind the `GraphStore` protocol, wired into `deps.py` (lazy import, durable-gate, closed on shutdown) and the `/v1/graph/{entities,neighbors}` endpoints, which are now **tenant-scoped** (own + public). Review fixes: depth capped (`Query(ge=1, le=5)` + store clamp) against a Cypher variable-length DoS; the traversal itself is tenant-scoped (`all(rel … IN $tenants)`) so a multi-hop query can't tunnel through another tenant's edge; `delete_by_doc`'s orphan sweep is endpoint-scoped (no global scan / cross-tenant node delete); in-memory dedup keyed by tenant. **Not yet wired into retrieval** — `use_graph` is still a no-op in `/query` (tracked: [#38](https://github.com/wilke/ragstack/issues/38), which must be fixed first to avoid a cross-tenant leak in `_graph_context`).
2. **Pluggable chunkers** (PR #36): `SentenceChunker`, `WordChunker`, `SemanticChunker` (selectable via `chunk_method`; default `fixed` unchanged), with deterministic ids/offsets — **later extended** with `fixed_token` (fixed-size token-window; the SciFact-recommended `fixed_tok512` production default, PR #42) and `semantic_pooled` (mean-pool variant, PRs #75/#76), both shipping in `CHUNK_METHODS` with CLI handling + unit tests. The semantic chunker embeds via a `SyncEmbedBridge` that owns its embedder+httpx client on a dedicated background loop (review fix: was using the app's main-loop client across loops); chunking runs via `asyncio.to_thread` so it never blocks the event loop. `[chunking]` is an optional extra. **`SegmentationCache`** (`ingestion/segmentation_cache.py`, content-addressed by `config_fingerprint`; wired into the semantic bulk-ingest path, test `test_segmentation_cache.py`) memoizes semantic chunk spans so a re-ingest at the same config skips re-segmentation — materially cutting semantic re-ingest cost (also covered in `docs/ARCHITECTURE-DEEP-DIVE.md`).
3. **Per-request rerank control** (PR #33): `rerank` / `rerank_candidates` on the query/retrieve requests (null = server default), across openapi + JSON schemas + models. Closes [#27](https://github.com/wilke/ragstack/issues/27).
4. **Injectable publisher profiles** (PR #34): enrichment's DOI prefix / filename rule / front-matter set are now a config-selected `PublisherProfile` threaded through the API and bulk-ingest paths (`--publisher-profile`); ASM default unchanged. Closes [#26](https://github.com/wilke/ragstack/issues/26).
5. **Shared sidecar HTTP client** (PR #32): `sidecar_http.SidecarClient` dedups the embedder/reranker HTTP boilerplate. Closes [#28](https://github.com/wilke/ragstack/issues/28).
6. **Ingest upsert-then-prune** (PR #37): the bulk ingester upserts before pruning orphan points by id (`delete_except`, now on the store protocols), so a prune/delete timeout leaves harmless duplicates instead of losing data (closes [#31](https://github.com/wilke/ragstack/issues/31)).

**300 unit/api tests pass, 1 skipped; ruff + mypy clean.** Every PR was rebased onto main and reconciled (the shared `deps.py`/`config.py` made each later merge a small rebase).

## Durable collection registry + build-spec guard (PR #235)

A collection's identity **is** its build spec (embedding model + dim + chunk
method/size/overlap/params). Before this, the mapping `id → {index, model, dim,
chunker}` lived in an unlocked read-modify-write of a JSON file that was *opt-in*
— unset `COLLECTIONS_FILE` meant created libraries vanished on restart, and two
instances sharing one file silently lost entries (measured: **14 of 48 survive**
with 6 concurrent writers).

- **`python/ragstack/collection_store.py`** — `CollectionSpec` moved here (re-exported
  from `api/collections.py`) plus four backends behind one protocol, selected by
  `COLLECTION_STORE_BACKEND`: `json` (default), `memory`, `sqlite`, `postgres`.
  The SQL pair share one DDL string and `ensure_columns` additive migration, per
  [`docs/libraries-spec.md` §8.1](docs/libraries-spec.md) and the `jobstore.py`
  precedent (TEXT/INTEGER only, `json.dumps` for structured fields).
- **The JSON path is unchanged on disk and now concurrency-safe**: read-modify-write
  under an `flock` on `{collections_file}.lock` (a sidecar file, because the write
  ends in `os.replace` and a lock on the old inode says nothing about the new one),
  plus a per-writer unique temp path. Appends are upserts, and unknown keys in
  hand-authored entries (prod's `_alias_note`) survive a rewrite.
- **Migration**: set `COLLECTION_STORE_BACKEND=sqlite|postgres`, leave
  `COLLECTIONS_FILE` in place, restart — the empty table is seeded once from the
  file and never again (a later delete is not resurrected). The file is not
  modified, so rolling back is flipping the setting back.
- **Build-spec guard** (`COLLECTION_SPEC_GUARD`, default on): `/v1/ingest` and
  `/v1/ingest/upload` refuse with **409** when the target collection's recorded
  provenance concretely disagrees with what the ingest would build — naming the
  field (`chunk_size=512 but this ingest would use chunk_size=200`), not just two
  hashes. Applies to the default collection too, which is where a pinned
  `QDRANT_COLLECTION_EXPLICIT` would otherwise let a settings change append
  incoherent data to a 25M-point index. Fails **open** where it cannot know:
  no manifest dir, no manifest, or a field either side leaves unstated.
- **Real bug found**: `write_ingest_manifest_for` dropped `chunk_params` and stamped
  the *server's* `embedding_api`, so the first real ingest into a semantic library
  rewrote its manifest under a **different `spec_hash` for the identical build** —
  fake drift, in exactly the field the guard reads.

## Active TODOs

### Near-term — pick up here in the next session

- [x] ~~Wire `QdrantVectorStore` into `IngestionPipeline` + `api/main.py`~~ — done in `9114fd1`. `python/ragstack/api/deps.py` provides the lifespan + factory; routers depend on `get_pipeline`/`get_vector_store`/`get_embedder`. Qdrant is the default backend.
- [ ] Add conformance tests that exercise the live Qdrant-backed flow against the JSON schemas (`/v1/ingest`, `/v1/retrieve`, `/v1/query`, `DELETE /v1/documents/{id}`). The schemas pass for our shapes (manually verified), but no automated coverage yet.
- [x] ~~Wire an LLM into `/v1/query` so `answer` stops being a placeholder~~ — done in PR #12 (v0.8.0): `OpenAILLM` + `RagGenerator`, opt-in via `llm_endpoint`, degrades to sources-with-a-note on LLM failure. Wiring a real model = `vllm serve <model>` + `LLM_ENDPOINT`.
- [x] ~~Implement `GET /v1/documents`~~ — **done ([#86](https://github.com/wilke/ragstack/issues/86), PR #129).** The list is derived from the **served text index** (ES composite terms-aggregation on the `doc_id` keyword, O(#docs) with a `top_hits` exemplar for doc-level metadata), **not** the job registry — so **CLI-built corpora are visible** (the live build writes chunks to ES). Tenant-scoped (own + `public`), opaque-cursor pagination via `?limit=`/`?cursor=` + an `X-Next-Cursor` response header; `metadata` carries the doc-level fields + `chunk_count`. New `list_documents` on the `TextIndex` protocol (ES + in-memory impls); response stays a bare `DocumentInfo[]` (back-compat). **Still open: `/v1/catalog`** (aggregate/facet view) and a Postgres doc registry if listing must survive an ES-less deployment — folded under #86 follow-ups / #94 catalog browser.
- [ ] **3-corpus A/B eval gap** — the live `tok256`/`tok512`/`semantic` rebuild has **no committed way to be scored** once built. The SciFact harness (`scifact_chunk_eval.py`) and 7-way harness ingest their *own* isolated `chunkcmp_*` stores; they can't currently point at an externally-built collection. Needs: (a) a `--collection`/external-store mode on the eval harnesses so a pre-built corpus is scorable, and (b) fold into the ablation-harness ([#122](https://github.com/wilke/ragstack/issues/122)). File as an issue and link under M7/eval in ROADMAP. See "Benchmarks as eval + regression" note in `scratchpad.md`.
- [~] **Ingest resume hardening** — [#71](https://github.com/wilke/ragstack/issues/71): **2 of 3 parts landed post-v0.15.0.** ✅ `--batch-retries` in-process transient retry (PR/commit `ce7cd31` — the real lever for a **flapping endpoint** to converge; default OFF, idempotent `_store_batch` so retry is safe); ✅ #66 phase-2 `--chunk-concurrency` (`578e070` — file-ordered fold preserves `seq`/`done_ranges` monotonicity, but the owner's profiling deprioritized it as a *latency* nicety, not a throughput lever). ❌ **Still open — the only remaining piece:** bounded producer look-ahead (gate the producer on `seq - next_seq < lookahead` so a stalled early batch can't grow `completed` to the whole file tail — no `asyncio.Condition` exists yet; the bounded queue + chunk-window don't cover this). **Prod action (updated 2026-07-03 — supersedes the earlier lambda-restart note):** the "flapping lambda" churn was root-caused to *our chunking* (O(n²) split + giant-doc segmentation-embed floods), **not** the endpoints — fixed by PRs **#78/#79/#80** (see the size-independence note near the top). The `/rag` checkout is on `main @ 3a95050` (has #68/#70/#78/#79/#80 + `--batch-retries`). The production rebuild now runs via the **12-GPU sharded loader** (`/rag/cache/load3corpus/build_sharded_12gpu.sh`; upsert-only, `MAX_ATTEMPTS=2`, `--batch-retries 5`) — **not** a single lambda job; lambda13 is stable with the fix. The one remaining #71 piece (bounded producer look-ahead) is now **low-urgency**: size-independence removed the giant-doc stall that made a stalled early batch grow `completed` to the file tail.
- [ ] **Go parity for KG extraction (M4 Phase 2)** — [#41](https://github.com/wilke/ragstack/issues/41). Python landed the LLM triple extractor + tenant-scoped graph retrieval fusion in PR #40; `go/` has no equivalent. Bring over the extractor, default-OFF config keys, ingestion wiring (server-side `tenant_id` stamping), and a tenant-scoped graph leg (own + `public`, must not reintroduce the [#38](https://github.com/wilke/ragstack/issues/38) cross-tenant leak).

- [~] **#751 health checks that exercise the thing** (umbrella for #741/#748). PR-1 sidecar `/ready` with a real inference — merged (#760). PR-2 ctl store-answers probe + zombie heal — merged (#770). PR-3 (this train): `degraded: [{component, reason}]` on `/v1/query`/`/v1/retrieve` (contract-first, both implementations; omitted when nothing fell back), `reranker`/`embedder`/`llm`/`ingest_engine`/`doi_resolver` checks with a `state` in `/v1/health/deep` served from the same per-process verdict the request path writes, a rate-limited `rerank unavailable` line + `ragstack_fallback_total{component}` counter, Go `GET /v1/health/deep` (minimal, admin-gated) so conformance stops skipping. Pending: PR-4 doctor/fleet findings + `tenant set-es-heap`, PR-5 `/metrics`, PR-6 Prometheus rules, PR-7 textfile exporter. Rollout of PR-3 = server image rebuild + `tenant update-code` per tenant.
- [ ] **#754 A symbol glossary — measure before raising the boost.** Extraction (`rules`) is on by default since v1.6.12 and the reranker reads the glossary by default since v1.6.14. `TEXT_SYMBOL_GLOSSARY_BOOST` stays 0 everywhere except the dev trial. The reranked measurement is done (plan, Dev trial). Still open: a crowding check and non-value queries before any other tenant raises the boost. `POST /v1/retrieve` can return each source's glossary with `include_symbol_glossary: true` (#846). An English stemmer on the BM25 fields was tried and not adopted. See `docs/plans/symbol-glossary.md`.

### Medium-term

- [ ] Cross-encoder reranker apptainer sidecar — mirror the embedding sidecar pattern in `apptainer/sidecars-up.sh`
- [x] ~~Elasticsearch `TextIndex` adapter (`python/ragstack/stores/elasticsearch.py`) — paralleling the Qdrant one~~ — landed in PR #15 (v0.9.0), wired into hybrid retrieval; see the hybrid section above
- [ ] Apptainer wrapper for the Python API itself (currently only available via `deploy/docker-compose.python.yml`)
- [ ] Bring vLLM serving SFR-Embedding-Mistral up on a GPU and run the embed-vs-BGE benchmark against representative chunks

### Long-term (per [SPEC.md](SPEC.md) milestones)

- [~] **M4 — Graph**: ~~Neo4j adapter (`GraphStore` protocol) + tenant-scoped graph endpoints~~ (v0.11.0, PR #35), and ~~Phase 2 — LLM KG extractor + graph-augmented retrieval wired into `HybridRetriever`, tenant-scoped~~ (PR #40, with the [#38](https://github.com/wilke/ragstack/issues/38) tenant fix folded in). Python is feature-complete (default-OFF via `kg_extraction_enabled`). Still open: **Go parity** — [#41](https://github.com/wilke/ragstack/issues/41).
- [x] **M5 — Intelligence**: ~~Query rewriters (HyDE, multi-query), cross-encoder reranking in the pipeline, hybrid retrieval with RRF~~ — **core landed in v0.10.0** (rewriting PR #17, reranking PRs #20/#23) on top of hybrid RRF (v0.9.0). Still open within M5: step-back / entity-expansion rewriters, and graph-augmented retrieval (needs M4).
- [~] **M6 — API & Auth**: API-key auth (v0.4.0) + **RBAC spine + `/v1/config`** ([#84](https://github.com/wilke/ragstack/issues/84), PR #81) + **tenant-scoped read endpoints** ([#85](https://github.com/wilke/ragstack/issues/85), PR #98) **landed**. Still open: doc registry / `GET /v1/documents` ([#86](https://github.com/wilke/ragstack/issues/86) — highest-leverage), `GET /v1/jobs` ([#100](https://github.com/wilke/ragstack/issues/100)), rate limiting + request bounds ([#87](https://github.com/wilke/ragstack/issues/87)), authz conformance ([#88](https://github.com/wilke/ragstack/issues/88)), streaming/citations ([#111](https://github.com/wilke/ragstack/issues/111)/[#29](https://github.com/wilke/ragstack/issues/29)). See [ROADMAP.md](ROADMAP.md) §M6.
- [ ] **M7 — Observability**: Prometheus `/metrics` + OTEL ([#89](https://github.com/wilke/ragstack/issues/89)/[#114](https://github.com/wilke/ragstack/issues/114)), usage log + `/v1/stats/usage` ([#90](https://github.com/wilke/ragstack/issues/90)), per-component ablation/eval harness ([#122](https://github.com/wilke/ragstack/issues/122)). Not started. See [ROADMAP.md](ROADMAP.md) §M7.
- [ ] **M8 — Production**: Helm chart, horizontal scaling, load testing, runbook

## Checkpoints (tagged)

Tags between `v0.15.0` and `v1.6.7` are not in this table: their notes are the [GitHub Releases](https://github.com/wilke/ragstack/releases). From `v1.6.5` on, [ADR-0010](docs/adr/0010-tool-image-binding.md) separates three artifacts: a tag, a tools image `ragstack-tools-vT-b<N>.sif` built from tag T, and a server image `ragstack-server-vS-b<N>.sif` built from tag S (its CWL names one tools image). Each row below says whether its tag is a T or an S.

| Tag | Commit | Date | What landed |
|---|---|---|---|
| [`v0.1.0`](https://github.com/wilke/ragstack/releases/tag/v0.1.0) | `71ac896` | 2026-05-11 | CLAUDE.md + Apptainer Docker-free infra stack with persistent host binds |
| [`v0.2.0`](https://github.com/wilke/ragstack/releases/tag/v0.2.0) | `4d28ac5` | 2026-06-03 | Qdrant adapter + ingest/search CLIs + embedder abstraction (sidecar/openai) + embedding sidecar wrapper |
| [`v0.3.0`](https://github.com/wilke/ragstack/releases/tag/v0.3.0) | `435b81c` | 2026-06-24 | Functional REST API — Qdrant wired into the FastAPI app (`/v1/ingest`, `/v1/retrieve`, `/v1/query`, `DELETE`) |
| [`v0.4.0`](https://github.com/wilke/ragstack/releases/tag/v0.4.0) | `03d549e` | 2026-06-24 | M1 ingest hardening (PR #4) — deterministic IDs, PDF + LFI confinement, async ingest/JobStore, bounded+poison-isolated embed, (model,dim) collection scoping, durable-backend gate, API-key auth |
| [`v0.5.0`](https://github.com/wilke/ragstack/releases/tag/v0.5.0) | `284a344` | 2026-06-24 | M2 scalable ingestion (PR #5) — sharded-ingestion seam (manifest + IngestBackend + runner), per-item resumable checkpoint, PostgresJobStore, batch/directory ingest with per-item counts |
| [`v0.6.0`](https://github.com/wilke/ragstack/releases/tag/v0.6.0) | `a4432ac` | 2026-06-25 | Multi-endpoint embedder pool (PR #8) — `PooledEmbedder` fan-out across backends with least-loaded routing, global concurrency cap, 5xx/retriable-4xx failover, lazy health re-probe |
| [`v0.7.0`](https://github.com/wilke/ragstack/releases/tag/v0.7.0) | `bad0ef3` | 2026-06-25 | Tenant isolation (PR #10) — server-derived `tenant_id` per API key, tenant-scoped vector/text/graph stores, shared `public` corpus, read-scope set server-side; fail-closed on partial tenant maps |
| [`v0.8.0`](https://github.com/wilke/ragstack/releases/tag/v0.8.0) | `c9c1944` | 2026-06-26 | RAG answer generation (PR #12) — `/v1/query` returns a grounded LLM answer (`OpenAILLM` + `RagGenerator`, opt-in via `llm_endpoint`, degrades on LLM failure) — plus the per-tenant concurrency quota (PR #13) gating ingest + queries via a `tenant_slot` dependency |
| [`v0.9.0`](https://github.com/wilke/ragstack/releases/tag/v0.9.0) | `2947414` | 2026-06-26 | Elasticsearch BM25 text index + hybrid retrieval (PRs #14/#15/#16) — `ElasticsearchTextIndex` (tenant-scoped, durable BM25), `/v1/retrieve` + `/v1/query` fused vector+BM25 via RRF, delete purges both legs; post-review hardening: bulk-error surfacing, metadata round-trip + filter parity, race-safe `ensure_index`, fail-closed tenant scoping |
| [`v0.10.0`](https://github.com/wilke/ragstack/releases/tag/v0.10.0) | `3679436` | 2026-06-29 | M5 intelligence + scholarly ingestion — query rewriting (PR #17: multiquery/hyde → concurrent retrieve → RRF), cross-encoder reranking via sidecar (PRs #20/#23: index-validation, model-default alignment, `top_k` on the `Scorer` protocol), JSONL corpus ingestion with DOI/title/author/citation enrichment (PRs #19/#22: resumable, filter-aware checkpoint, replace-on-reingest, catalog lockstep), parallel bulk ingester (PR #21: producer→worker, ordered crash-safe checkpoint), mypy baseline clean (PR #18) |
| [`v0.11.0`](https://github.com/wilke/ragstack/releases/tag/v0.11.0) | `e89d3f6` | 2026-06-30 | M4 Phase 1 + extensibility — Neo4j graph store + tenant-scoped graph endpoints (PR #35: depth-cap DoS, traversal-scope, endpoint-scoped orphan sweep), pluggable Sentence/Word/Semantic chunkers (PR #36: dedicated-loop embed bridge, non-blocking chunking), per-request rerank control (PR #33), injectable publisher profiles (PR #34), shared `SidecarClient` (PR #32), upsert-then-prune ingest safety (PR #37: no data loss on prune timeout) |
| [`v0.12.0`](https://github.com/wilke/ragstack/releases/tag/v0.12.0) | `1dbdf3e` | 2026-06-30 | M4 Phase 2 + chunking eval — LLM KG extractor + tenant-scoped graph-retrieval fusion wired into `HybridRetriever` (PR #40, folding in the #38 graph tenant fix; default-OFF via `kg_extraction_enabled`), `--chunk-method {fixed,sentence,words,semantic}` in the bulk JSONL ingester with a semantic embed-bridge + `--embedding-api-key` for token-authed endpoints (PR #42), and a standalone chunking-mode comparison eval harness (PR #44: fixed/sentence/semantic on retrieval quality + cost) |
| [`v0.13.0`](https://github.com/wilke/ragstack/releases/tag/v0.13.0) | `7037c82` | 2026-06-30 | Token-based chunk sizing (PR #45, closes #43) — `TokenCounter` abstraction (`hf`/`endpoint`/`estimate` + fallback chain), token-budget packing/splitting so no chunk exceeds the embedder window; opt-in `chunk_max_tokens` wired into the API ingest path (default OFF, no tokenizer load when unset); `embed_isolated` 400-backstop in the bulk ingester (one over-window chunk can't abort a run); conservative estimator default; reserve headroom on explicit + auto-detected budgets. Includes a `/simplify` dedup/logging cleanup pass |
| [`v0.14.0`](https://github.com/wilke/ragstack/releases/tag/v0.14.0) | `971470c` | 2026-07-01 | 7-way chunking-method comparison eval (PR #49) — `chunking_compare_7way.py` ingests one deterministic 1500-doc subset seven ways (char 512/2048, token-window 256/512, sentence/words ≤512-tok, semantic token-capped) into isolated `chunkcmp_m7_*` stores, reporting structure/overflow/cost + known-item retrieval quality (recall/MRR/nDCG, hybrid + reranked); committed report + CSV; recommendation `fixed_tok512` (deterministic, token-safe, zero embedder overflow). Includes three review fixes (eval-query API-key auth, `cap_oversized` source-offset anchoring, overflow-column rewording). Chunking-comparison decks refreshed with the 7-way results (PR #50) |
| [`v0.15.0`](https://github.com/wilke/ragstack/releases/tag/v0.15.0) | `28dbb8f` | 2026-07-01 | Chunking-eval statistical rigor + SciFact benchmark (PR #51) — shared stats layer (`_stats.py`: paired-bootstrap CIs, pairwise diff CIs, hand-rolled Wilcoxon + Holm–Bonferroni, no scipy) wired into both harnesses; SciFact (BEIR) passage-level eval (`scifact_chunk_eval.py`) with real graded qrels — nDCG@10/recall@{10,20,100}/MAP over 300 claim queries → no config distinguishable from `fixed_tok512` (all Holm p=1.000, diff-CIs span 0). Folds in `cap_oversized`/token-window fixes, a recall@100 pool-size fix, and a `/simplify` dedup pass |
| [`v1.6.7`](https://github.com/wilke/ragstack/releases/tag/v1.6.7) | `8e62f22` | 2026-10-21 | **Server tag** (ADR-0010) at `8e62f22`; server image per ADR-0010, built by the operator. The CWL still names the tools image `ragstack-tools-v1.6.5-b1.sif` (no restamp, #753). **`rewrite_strategies` on `/v1/retrieve`** (#750, PR #752): same field, values, default `["passthrough"]` and semantics as `/v1/query`; expand → retrieve each variant → RRF-merge → rerank once against the original query → `top_k` → `context_window`; never generates; at most 8 entries on both endpoints (9+ is a 422); unknown or unavailable strategies are skipped; the retrieve summary log line gains the `rewrite` stage (`rewrite_ms`), and the response schema is unchanged; Go accepts and ignores the field. **Reranker ops** (#748): the crossencoder sidecar runs on GPU 6 instead of sharing GPU 0 with the embedder (#749); the shared Elasticsearch `:9200` heap goes 1g → 16g (#745). **Server images and `tenant update-code`** (PR-F: #709, #710, #711, #713, #715, #717): `apptainer/build-image.sh --kind tools\|server`, `ragstack-ctl tenant update-code` (one-job image upgrade with post-checks and rollback), the API as an apptainer instance, admin-UI Upgrade action. #642's tool-image substitution code removed (ADR-0010 step 5, #706). ctl fixes #718–#721, #738 |
| [`v1.6.8`](https://github.com/wilke/ragstack/releases/tag/v1.6.8) | `98680f2` | 2026-10-21 | **Tools tag** (ADR-0010; version bump only, #764). The tools image `ragstack-tools-v1.6.8-b1.sif` (sha256 `b994e313…245e`, in `/scout/containers/ragstack/`) is built from this tree so the GoWe worker's `ingest_shard` has `--duplicate-policy`. No server release is cut from this tag. Carries: **duplicate-paper guard** (#747 R1 step 1, PR #759): a document whose normalised DOI, PMCID or PMID is already indexed (own tenant + public, widened for a shared collection) is refused by default (`DUPLICATE_POLICY=refuse`). When the file name carries the id, admission answers **409** with `detail = {error: "duplicate_work", key, existing_doc_id, collection, message}` (`existing_doc_id` is null when two files of one request clash); otherwise the job item fails with `duplicate_work: key=… existing_doc_id=…`. A request may send `duplicate_policy: "allow"`, which ingests the copy and stamps `duplicate_of` on its chunks. Hand-run tools default to `off`; `scripts/duplicate_report.py` is a read-only report. **Sidecar health** (#760, part 1 of #748): crossencoder and embedding `/ready` run one real inference (cached 10 s, 5 s timeout), `/live` added, `/health` is now an alias of `/ready`; sidecars run from `python.sif` with a bind-mounted source, so no image rebuild. **ADR-0010** (tool image binding) and **ADR-0011** (provenance records; core-only migration, `ws://` paths kept in exports) **accepted** 2026-10-21 (#756, #757) |
| [`v1.6.9`](https://github.com/wilke/ragstack/releases/tag/v1.6.9) | `c227517` | 2026-10-21 | **Server tag** (ADR-0010; S ≠ T; version bump only, #766). v1.6.8 plus #765: `cwl/pdf-ingest-scatter.cwl` declares an optional `duplicate_policy` input passed to `ingest_shard --duplicate-policy` (new workflow id, intended), so the duplicate guard now also runs on the GoWe path; every `dockerPull`/`dockerImageId` (46 sites, 12 CWL files) and `cwl/tool-image.receipt.json` name **`ragstack-tools-v1.6.8-b1.sif`**. Server tag at `c227517`; server image per ADR-0010, built by the operator. Rollout: server image + UI artifact → `ragstack-ctl gowe render <t>` → `tenant update-code`, dev first |
| [`v1.6.10`](https://github.com/wilke/ragstack/releases/tag/v1.6.10) | `5b9e915` | 2026-10-22 | **Tools tag** (ADR-0010; version bump only, #776). No server release is cut from this tag. The tools image `ragstack-tools-v1.6.10-b1.sif` (sha256 `76e07a2e…d3051`, built 2026-10-22T00:23:56Z, in `/scout/containers/ragstack/`) is built from this tree. **All-refused GoWe batch** (#768, PR #771): embedders return `[]` on empty input and `embed_documents` skips zero chunks, so a batch whose every document is refused no longer crashes `ingest_shard` with `RecursionError`; `archive_version.py` (the `pack` step) exits **5** with a `nothing_to_archive:` stderr listing each document's error, and `permanentFailCodes: [5]` is declared on `pack` (GoWe does not honour it yet, so pack is retried). The server side (reading the tool's exit code from the worker's stderr prefix, since GoWe records `exit_code: -1`) ships in the next server tag. Also the first tools image carrying #763's `--symbol-glossary {off,rules}` flags (default off; no CWL passes them). Includes #770 (ctl: store starts wait until the store answers). |
| [`v1.6.11`](https://github.com/wilke/ragstack/releases/tag/v1.6.11) | `010b699` | 2026-10-22 | **Server tag** (ADR-0010; version bump only, #779). #778 stamps every `dockerPull`/`dockerImageId` and `cwl/tool-image.receipt.json` to **`ragstack-tools-v1.6.10-b1.sif`**. Server side of #771: `gowe_backend.tool_exit_code` reads the failed tool's code from the stderr prefix `execute: apptainer command failed (exit N): ` at offset 0, so an all-refused GoWe upload reports `duplicate_work: …` per item instead of `gowe submission FAILED`, and a chunk-cap refusal (exit 4) reports `chunk_cap_exceeded` for the first time on GoWe. First server tag with **Per-document symbol glossary** (#754 fix A, PR #763), **shipped off by default**: `SYMBOL_GLOSSARY_EXTRACTION=off`, `TEXT_SYMBOL_GLOSSARY_BOOST=0` (boost 0 sends the exact pre-#754 BM25 query). When enabled, each chunk that uses a symbol gets that symbol's definition, copied from its own document, in a separate ES `text` field `symbol_glossary` (not embedded); extraction is the deterministic `rules/1` extractor or an offline, cached LLM glossary validated against the document. `scripts/backfill_symbol_glossary.py` is a dry run unless `--apply --confirm-index`. In this release, papers ingested through GoWe got no glossary: the bulk tools (`ingest_shard.py`, `embed_shard.py`) gained `--symbol-glossary {off,rules}` (default `off`), but no CWL passed it. v1.6.12 (#784) wires it up with no tools tag, because the v1.6.10 tools image already takes the flag. Measure before enabling: see `docs/plans/symbol-glossary.md` |
| [`v1.6.12`](https://github.com/wilke/ragstack/releases/tag/v1.6.12) | `6bf8acc` | 2026-10-22 | **Server tag** (ADR-0010; version bump only, #785). No tools tag: the CWLs keep naming **`ragstack-tools-v1.6.10-b1.sif`**, which already takes `--symbol-glossary`. Server image `ragstack-server-v1.6.12-b1.sif` (sha256 `ac2e3fa4…0a89f61d`, built 2026-10-22T03:33:29Z); UI artifact `v1.6.12-6bf8acc0f2d9`. **Symbol glossary extraction on by default** (#783, PR #784): `SYMBOL_GLOSSARY_EXTRACTION` defaults to `rules` on both ingest paths, and the ingest CWLs declare a `symbol_glossary` input that the API sends on GoWe uploads. `TEXT_SYMBOL_GLOSSARY_BOOST` stays 0, so search is unchanged; opt out with `ragstack-ctl env set <t> SYMBOL_GLOSSARY_EXTRACTION off`. Verified on dev with a scratch GoWe upload: the glossary was attached without a backfill. **ctl** (#775, PR #781): `env set` knows the glossary settings. Deployed fleet-wide ≈03:38Z, dev first. Known issue #790: the rules extractor misses definitions wrapped across a line break. |
| [`v1.6.13`](https://github.com/wilke/ragstack/releases/tag/v1.6.13) | `e69d856` | 2026-10-22 | **Tools tag** (ADR-0010; version bump only, #795). No server release is cut from this tag. Tools image **`ragstack-tools-v1.6.13-b1.sif`** (sha256 `a319652e…7a95d`, built 2026-10-22T12:58:10Z, in `/scout/containers/ragstack/`, linked for `ragstack-dev` and `ragstack-hackathon`). **Symbol glossary `rules/3`** (#790, PR #794): definitions wrapped across a line break are found (on dev openchia's text 971 entries instead of 690, 344 chunks with a glossary instead of 272); the backfill refuses to overwrite `llm/…` glossaries without the same `--llm-cache` or `--replace-llm`. Also in the tree: #792 (server side, ships in v1.6.14), docs #787 and #791. |
| [`v1.6.14`](https://github.com/wilke/ragstack/releases/tag/v1.6.14) | `baf7174` | 2026-10-22 | **Server tag** (ADR-0010, #796): the CWL names **`ragstack-tools-v1.6.13-b1.sif`** (46 sites in 12 files plus the receipt), so GoWe uploads get `rules/3`. Server image `ragstack-server-v1.6.14-b1.sif` (sha256 `b21951e9…3247d`, built 2026-10-22T13:09:14Z). **The reranker reads the symbol glossary, on by default** (#792): `content + "\n" + symbol_glossary` (offline trial on dev openchia, re-run against answer-quote gold on 2026-10-22, after the second dedup: 53 → 65 of 155 found, 13 gained and 1 lost; shuffled control 57). Vector-only candidates are hydrated from ES with a tenant-scoped lookup bounded by `RERANK_GLOSSARY_TIMEOUT` (default 2 s). Opt out with `RERANK_INCLUDE_SYMBOL_GLOSSARY=false`. Reranked order changes on collections with glossaries. **#793** (#751 PR-3): degraded state on query and retrieve, and deep-health dependency checks; `/v1/health/deep` still answers 200 when degraded. On dev since 13:32Z, verified with a scratch GoWe upload: two wrapped definitions found, stamped `rules/3`, with `rerank=on` at startup. Deployed fleet-wide 2026-10-22 (asm-next 15:45Z; demo, elrond, clark, lucid-next, hackathon 17:25–17:27Z). |
| [`v1.6.18`](https://github.com/wilke/ragstack/releases/tag/v1.6.18) | `b1a7279` | 2026-10-28 | **Tools tag** (ADR-0010; version bump only, #841). No server release is cut from this tag. Tools image **`ragstack-tools-v1.6.18-b1.sif`** (sha256 `9633ff75…2d74f15a`). Its tree carries the chunking changes that server tag v1.6.19 ships (#829, #830, #836). Post-build checks: no new CLI flag, the default cap, a chunking v2 receipt, `.md` extraction byte-identical, goldens v2 0 diffs, regression 9/9. |
| [`v1.6.19`](https://github.com/wilke/ragstack/releases/tag/v1.6.19) | `9394a18` | 2026-10-28 | **Server tag** (ADR-0010; restamp + bump, #842): the CWL names **`ragstack-tools-v1.6.18-b1.sif`**. Server image `ragstack-server-v1.6.19-b1.sif` (sha256 `c9fd52d9…c68bafa5`). **Semantic token cap** (#829): new `semantic` collections record `size_cap: tokens`, `cap_split: greedy`, `breakpoint_cap: size`, with `size` default 512. **Markdown on the GoWe path** (#830): `.md` uploads are extracted correctly (dev: 1,113 chunks against 1,023 on v1.6.17). **`size_tolerance` / `min_piece`** (#836) under `chunk.params`, receipt chunking v2; refused on non-semantic methods; `overlap >= size` is a 400. #839 and #840 landed after the tag and are not in it. Deployed on dev only (≈04:25Z, `update-code dev` job 01M60C2V7E2WVJ6510FH7Z3W9A). |
| [`v1.6.20`](https://github.com/wilke/ragstack/releases/tag/v1.6.20) | `4a0571b` | 2026-10-29 | **Tools tag** (ADR-0010; the merge of #853). No server release is cut from this tag. Tools image **`ragstack-tools-v1.6.20-b1.sif`** (sha256 `1dbb8539…40ec95e6`). Adds the glossary step flags, `--glossary-file`, `--max-chunks` (default 0) and `--workflow-id`, and the #852 receipt guard. |
| [`v1.6.21`](https://github.com/wilke/ragstack/releases/tag/v1.6.21) | `0e22c55` | 2026-10-29 | **Server tag** (ADR-0010; G2b, #854): renames the receipts (#852) and stamps the CWL with **`ragstack-tools-v1.6.20-b1.sif`**. Also in the tree: the glossary step in the shard workflows, driven by the API when `SYMBOL_GLOSSARY_EXTRACTION=llm` (#847), job `warnings`, `max_chunks` on the bulk CWLs (#849) and bulk provenance (#821). Server image `ragstack-server-v1.6.21-b1.sif` (sha256 `19571ef4…8efe62ef`). Deployed on dev only (owner "Upgrade dev", 2026-10-28/29); the v1.6.21 UI artifact is prepared for the fleet, which stays on v1.6.14 until the owner's "Roll fleet". Post-roll soak legs not yet run ([handoff](docs/runbooks/handoff-2026-10-29-chunking-release-1.6.21-dev.md)). |
| [`v1.6.22`](https://github.com/wilke/ragstack/releases/tag/v1.6.22) | `74ef9bb` | 2026-11-03 | **Server tag** (ADR-0010; version bump only, #928). No tools tag: the CWLs keep naming **`ragstack-tools-v1.6.20-b1.sif`** (60 sites). Server image `ragstack-server-v1.6.22-b1.sif` (sha256 `f96d5f22…5e378c9f`), built 2026-11-03T19:45:06Z from a clean worktree. **`include_symbol_glossary` on `POST /v1/retrieve`** (#846): with the flag, every source carries `symbol_glossary` (`""` when the chunk has none); without it the response is unchanged. It is read after the rerank and the `top_k` cut, from each source's own collection, tenant-scoped, and a slow or unreachable text index gives `""` with a 200. `RERANK_GLOSSARY_TIMEOUT<=0` turns the lookup off (every source then gets `""`). The warning for a failed lookup now reads `symbol glossary hydration failed for collection …` (was `rerank glossary hydration failed …`). New conformance test `conformance/test_symbol_glossary.py` (the Go half is vacuous). New `glossary` stage in the request timings. The Go server accepts and ignores the field (parity TODO). Also in the tree, study tooling only, no API effect: glossary-file `rederive` (`--merge`, `--attach`) and subset subcommands, the shuffled-glossary control on `backfill_symbol_glossary --shuffle-rendered` (stamp `+shuf/1`), and the glossary-benchmark (rounds 2–3), reranker-test and alias-study scripts with their pre-registrations and results under `docs/plans/results`. Deployed on dev only: `update-code` job 01M6HFDET5SN635XVY9SRG41XZ at 2026-11-03T19:50:51Z, `/v1/version` reports 1.6.22; dev's boost (1) and the reranker's glossary setting are unchanged. The rest of the fleet stays on v1.6.14 until the owner's "Roll fleet". |
| [`v1.6.23`](https://github.com/wilke/ragstack/releases/tag/v1.6.23) | `d1db086` | 2026-11-05 | **Tools tag** (ADR-0010; version bump only, #948; tools tag T of #828 step R). Carries the `markdown` extra in both image definitions (#946) and #828 PR 4 (`text_render`, #937) and PR 7 (`structure_cuts`, `embed_heading_path`, #938). The CWLs keep naming **`ragstack-tools-v1.6.20-b1.sif`**. #948 planned the repin to `ragstack-tools-v1.6.23-b1.sif`, but no CWL or receipt at any later tag names that image: the repin went to v1.6.24 instead (#965, #967). Image build and deployment not recorded in the pushed repo. A receipt for `ragstack-tools-v1.6.23-b1.sif` (built 2026-11-05T16:49:24Z from `d1db086`, sha256 `2ea6d221…69dce884`) exists only in an unpushed local commit (`e7fac3d0`, branch `feat/828-step-r`); the CWLs were restamped to v1.6.24-b1 before #967 merged, so no tag names this image. |
| [`v1.6.24`](https://github.com/wilke/ragstack/releases/tag/v1.6.24) | `5d65bea` | 2026-11-05 | **Tools tag** (ADR-0010; version bump only, #965). Carries #828 PR 5b (#959): the JATS structure adapter `jats/1`, with `jats_extract` writing the structure key. The CWLs still name **`ragstack-tools-v1.6.20-b1.sif`**. Tools image `ragstack-tools-v1.6.24-b1.sif` (sha256 `ecf81440…2170cbf8`, built 2026-11-05T23:44:54Z from this commit, per the receipt committed at v1.6.25). Deployment not recorded in the repo. |
| [`v1.6.25`](https://github.com/wilke/ragstack/releases/tag/v1.6.25) | `67e53fd` | 2026-11-05 | **Server tag** (ADR-0010; #967, #828 repin step R): every CWL and `cwl/tool-image.receipt.json` name **`ragstack-tools-v1.6.24-b1.sif`**. The `jats-ingest.cwl` and `pdf-ingest.cwl` embed steps resolve the collection's registry entry, `structure_metadata` is declared on the ingest workflows, and `GOWE_STRUCTURE_MARKERS_SUPPORTED = True` makes collections marked `structure_cuts`/`embed_heading_path` creatable and dispatchable on GoWe. #967 states the tools image is in the store and linked into the dev, hackathon and OA group image dirs. Server image build and deployment not recorded in the repo. |
| [`v1.6.26`](https://github.com/wilke/ragstack/releases/tag/v1.6.26) | `576786d` | 2026-11-10 | **Version bump** (#997); the tag message does not say tools or server. The CWLs keep naming **`ragstack-tools-v1.6.24-b1.sif`** and no later receipt names a v1.6.26 tools image. Carries the ctl Qdrant data-dir work: optional per-tenant Qdrant `data_dir` (#993), store data roots and containment for a moved dir (#995), `tenant set-store-dir`, a Qdrant census and a migration runbook (#996). Also: JATS parity, `.xml` → `JatsLoader` and unknown suffixes refused (#975, contract change), and an optional `chunk_size_unit` on `embed-bulk.cwl` (#983). Image build not recorded in the repo. No tagged deployment recorded; dev and genslm ran untagged main builds labelled `v1.6.26+bf1b8ae9` until the v1.6.27 roll (management job records, 2026-12-24; its record of the 300 newest jobs does not reach the v1.6.14 → v1.6.22 step, and at the v1.6.27 roll every tenant came from v1.6.22 or from those untagged builds, so no v1.6.23–v1.6.26 tag was on a tenant then). |
| [`v1.6.27`](https://github.com/wilke/ragstack/releases/tag/v1.6.27) | `1229873` | 2026-12-20 | **Server tag** (ADR-0010; version bump, #1068, "cut on the owner's order"); the CWLs keep naming **`ragstack-tools-v1.6.24-b1.sif`**. The tools image `ragstack-tools-v1.6.27-b1.sif` was later built from this commit (receipt committed at v1.6.28), so this tag is also the tools tag T for v1.6.28. Router rerankers: a vLLM `/v1/rerank` client (#1055), configured router default with fallback chain, breaker and strict mode (#1056), `truncate_prompt_tokens: -1` (#1062), 400/422 logged as a configuration error (#1064). Collections: per-collection `vector_datatype` with float16 the default (#1060, #1063), embedding input policy (#1057), settable at creation (#1058) and per-collection embedding role fields (#1067); `QDRANT_SEARCH_HNSW_EF` (#1065). Fixes #1013–#1017 and #1019 (ES refresh interval restored on SIGTERM; write scripts require explicit store URLs; `archive_pending` set on every failure that may have written; the Postgres test fixture refuses deployment databases; restore resolves store routes per collection; byte-bounded upsert batches); ops and ctl #1053, #1054. Server image build not recorded in the repo. **Rolled to the whole fleet on 2026-12-20** (`update-code`, succeeded; per ragstack-management's read of the control plane's job records, 2026-12-24 ~12:30Z; times are job creation, UTC): image-prepare `01MAAA7MJJKGT9G9CJZQCCKFXP` at 18:08:13Z; from v1.6.22: clark 18:08:52 `01MAAA8TMW6X4K2JHDVGZDG444` (a first attempt `01MAAA82HP5PS7BY57GJVZYGX2` at 18:08:28 rolled back), elrond 18:09:46 `01MAAAAF98925KWFFKW4EGKMQJ`, hackathon 18:10:12 `01MAAAB8RQWH1CYS9JJ38A6QFE`, demo 18:10:35 `01MAAABYS57C8TQ8FBKRX36ZJ1`, lucid-next 18:10:55 `01MAAACJCAZYVRZ32JNAFJV0P9`, asm-next 21:45:05 `01MAAPMQN03RKZKF2QVFS56PC7`; from untagged main builds labelled `v1.6.26+bf1b8ae9`: dev 23:31:07 `01MAAWPW2SCGQ3GWBZ0SCWT9WJ`, genslm 23:31:31 `01MAAWQKKEMCYM8Y4J0PXAX5V1`. literature was created on v1.6.27 at 23:48:17 (op `create`, `01MAAXPA9SXVDY36ETZQ2408EA`). |
| [`v1.6.28`](https://github.com/wilke/ragstack/releases/tag/v1.6.28) | `c000f31` | 2026-12-21 | **Server tag** (ADR-0010; #1075): every CWL and the receipt name **`ragstack-tools-v1.6.27-b1.sif`** (sha256 `f5710058…ef6d57c1`, built 2026-12-20T23:57:00Z from `1229873`); the previous pin was `ragstack-tools-v1.6.24-b1.sif`. With this pin the gate from #1071 admits GoWe ingests into collections with embedding role fields, which were refused before. A tenant moving to v1.6.28 runs all its GoWe ingests on the v1.6.27 tools, so the image must be in its worker image directory first (#1075). Server image build not recorded in the repo. **Rolled to the whole fleet on 2026-12-21, 10:27–10:30Z**, all from v1.6.27 (`update-code`, succeeded; per ragstack-management's read of the control plane's job records, 2026-12-24 ~12:30Z; job creation times, UTC): image-prepare `01MAC27TPEVVS5FSKWXSYPH98H` at 10:27:00Z; dev 10:27:20 `01MAC28EJRP5P295Z7Q1R5CJ90`, hackathon 10:27:53 `01MAC29EDBK33GD0DA4DJA3VQH`, genslm 10:28:20 `01MAC2A939RDDK8BF6KD2D4549`, literature 10:28:29 `01MAC2AHRQRF7RP1CMVVQB3V8A`, elrond 10:28:41 `01MAC2AXDKW7JRYBQFP3J0TV6T`, clark 10:28:53 `01MAC2B8XRTE2GC4673JAFFMDH`, demo 10:29:19 `01MAC2C274NB2PZNS5JJTQNDP8`, lucid-next 10:29:33 `01MAC2CG4VQR39CS2ZHT7PDEX5`, asm-next 10:29:45 `01MAC2CVKZED6B7W5BA0S3QPS3`. |
| [`v1.6.29`](https://github.com/wilke/ragstack/releases/tag/v1.6.29) | `87758f0` | 2026-12-24 | **Version bump** (#1083); the tag message does not say tools or server. The CWLs stay stamped with **`ragstack-tools-v1.6.27-b1.sif`**. Security fixes: #1081 (GHSA-w4w3-v9g6-hx87) makes the control plane bind each tenant's own Qdrant and Elasticsearch to loopback by default, with `tenant set-store-bind` to widen it and a doctor warning; a store picks up the bind at its next start. #1082 (GHSA-62h2-c8fv-hj87) requires the admin role for `POST /v1/ingest` with a server-side path and never takes the upload staging tree as a source; operators that ingest by path need an admin key. Image build not recorded in the repo. A server image `ragstack-server-v1.6.29-b1.sif` was built from it and is what the fleet runs (management, 2026-12-24), so in ADR-0010 terms it is the server tag; no tools image was built. **Rolled on 2026-12-24, 01:27–01:30Z, to every tenant except literature** (which stays on v1.6.28), all from v1.6.28 (`update-code`, succeeded; per ragstack-management's read of the control plane's job records, 2026-12-24 ~12:30Z; job creation times, UTC): image-prepare `01MAJTH1BHQ4ZC0SBP4QBJFN9V` at 01:26:54Z; dev 01:27:11 `01MAJTHHH94N69XR8TDHBV4097`, genslm 01:28:11 `01MAJTKC4CH2K4A40R5YRWQQN2`, clark 01:29:05 `01MAJTN1KKJQ76G5JED2M60B17`, elrond 01:29:20 `01MAJTNFSNJG4SJ7Y3BMMG2WDS`, demo 01:29:33 `01MAJTNWWKDG3R5BG72RSGC992`, lucid-next 01:29:51 `01MAJTPEGX4KXWEV518TM963PB`, asm-next 01:30:05 `01MAJTPW8AK1ACXJ7W5KGPWBF9`. |

## Production layout (`/rag/`)

This host (`coconut`) runs the canonical deployed stack out of `/rag/`. Dev work still happens in a regular checkout (e.g. `~/Development/ragstack`); `/rag/` is the operating environment.

```
/rag/
├── repos/ragstack/      # FROZEN pre-security checkout (6d6fcf6) — serves no API
├── repos/tenants/<t>/   # per-tenant checkouts, kept at the image's commit (the API runs from the server image)
├── apptainer/images/    # SIFs (qdrant.sif, elasticsearch.sif, neo4j.sif, postgres.sif, redis.sif, python.sif)
├── data/                # all service persistence (qdrant/, elasticsearch/, neo4j/, postgres/, redis/, embedding/)
│   └── tenants/         # per-tenant dedicated stores + manifest.tsv (ADR-0005; provisioned by apptainer/new-tenant.sh)
├── documents/           # input corpus (PDFs, derived chunks JSON)
├── config/rag.env       # env file: RAG_DATA, RAG_IMAGES, RAG_REPO, RAG_ENV, NEO4J_PASSWORD
├── envs/ragstack/       # shared conda env (path-based, multi-user) — Python 3.12 + ragstack[vector]
├── backups/             # DB snapshots (manual today; cron-driven later)
└── bin/
    ├── rag              # operator wrapper — sources rag.env, forwards to make
    └── activate         # sourceable — sets env vars + activates conda env
```

**The apptainer scripts in `repos/ragstack/apptainer/` honour `RAG_DATA` and `RAG_IMAGES` from the environment**, defaulting to in-repo paths when unset. The wrapper at `/rag/bin/rag` exports them by sourcing `config/rag.env`, so `apptainer instance` paths land under `/rag/`.

### Daily use

```bash
# admin/maintainer shell: activate everything in one shot
. /rag/bin/activate
# now: python, pip, ragstack package, env vars, conda env all set
cd $RAG_REPO/python
# --qdrant-url is required (no default, #454): :6333 is PRODUCTION on this host,
# and this writes. An EMPTY value would resolve right back to localhost:6333
# inside the client, so the script now refuses one (an empty --qdrant-url or an
# exported-but-empty QDRANT_URL exits 2). The :? guard still helps:
# `. /rag/bin/activate` does NOT export QDRANT_URL, and it names the right port.
python scripts/ingest_chunks.py /rag/documents/chunks.json --collection my_corpus \
  --qdrant-url "${QDRANT_URL:?point at a scratch or dev-tenant Qdrant (dev is :24041) — :6333 is production}"

# operator: start/stop services from any cwd
/rag/bin/rag infra-up-apptainer
/rag/bin/rag sidecars-up-apptainer

# ⚠ THE DOWN TARGETS STOP PRODUCTION. Apptainer instance names are user-global, so
# `down` matches the bare names `qdrant elasticsearch neo4j postgres redis` — which
# ARE the live production stores that the asm and demo tenants serve from (and
# `sidecars-down` takes the live embedding sidecar). "From any cwd" is the hazard,
# not a convenience: there is no scratch/production distinction in the instance name.
# /rag/bin/rag infra-down-apptainer && /rag/bin/rag sidecars-down-apptainer
```

`make infra-up-apptainer` from a fresh clone collides with those same user-global
instance names and ports — see [DEPLOYMENT.md](docs/DEPLOYMENT.md) before running it
on this host.

### Source-of-truth rules

- **Code**: `/rag/repos/ragstack/` is a normal git checkout; pull from `origin` to update. Hot-fix locally + push if needed.
- **Service data**: `/rag/data/<service>/` — owned by apptainer instances, do not edit while services are running.
- **Documents to ingest**: drop them in `/rag/documents/` so they aren't tied to a user's `$HOME`.
- **Secrets / config overrides**: `/rag/config/` — never commit anything from here into the repo.

## How to pick up (new session, possibly new machine)

1. **Clone and inspect**
   ```bash
   git clone https://github.com/wilke/ragstack.git
   cd ragstack
   git checkout v0.2.0           # or main for tip
   ```
2. **Read in this order**: `CLAUDE.md` → `MEMORY.md` → this file → recent `scratchpad.md` entries.
3. **Set up the Python env**
   ```bash
   conda create -n ragstack python=3.12 -y
   conda activate ragstack
   cd python && pip install -e ".[vector]"
   ```
4. **Bring infra + embedding sidecar up** (Apptainer path; no Docker required)
   ```bash
   sudo sysctl -w vm.max_map_count=262144     # one-time, for Elasticsearch
   make infra-pull-apptainer                  # ~1 GB images, one-time
   make sidecars-pull-apptainer               # python base SIF, one-time
   make infra-up-apptainer
   make sidecars-up-apptainer                 # ~5 GB deps install on first run
   ```
5. **Smoke-test the Qdrant pipeline**
   ```bash
   cd python
   # Neither has a default (#454): :6333 is PRODUCTION on the deployment host. An
# EMPTY value would resolve back to :6333 inside the client; ingest_chunks.py
# refuses one (exit 2), and the :? guard fails an unset QDRANT_URL even earlier.
python scripts/ingest_chunks.py scripts/example_chunks.json --collection demo \
  --qdrant-url "${QDRANT_URL:?set a scratch Qdrant — :6333 is production}"
   python scripts/search.py "what is HNSW" --collection demo --qdrant-url "${QDRANT_URL:?}"
   ```
6. **For the next chunk of work**, see "Near-term TODOs" above and the most recent `scratchpad.md` session entry.

## Known issues / friction

- **`default` is a pointer, not a collection (#276).** `GET /v1/collections` on an
  upgraded deployment lists the settings-derived corpus under its content-addressed
  name (or `QDRANT_COLLECTION_EXPLICIT`), not as `default`; `is_default` says which
  entry the pointer names, and `collection=default` in a request means "omitted".
  Consequence to know before changing `EMBEDDING_MODEL` / chunker settings on a
  deployment without an explicit collection name: the derived corpus's **id**
  re-keys with its store — and so do its ACL rows (owner + public grant are keyed by
  id; the backfill re-creates them for the new id, honouring an un-publish recorded
  under the old `default` id). That is correct under "a new store is a new
  collection", but it is visible. A legacy `default` row in a durable registry is
  ignored on read and removed on the next write; ACL rows under `default` stay until
  the merge script (rest of #276).

- **Collection naming changed** (`v0.4.0`): the API now scopes Qdrant collections to `(model, dim)` (e.g. `ragstack_baai_bge_base_en_v1_5_768_<hash>`), so data in the old literal `ragstack` collection is invisible to the API. Re-ingest, or pin `QDRANT_COLLECTION`. The CLI tools (`scripts/`) still use the literal `--collection` name.
- **Tenant isolation migration** (PR #10): point IDs are now derived as `uuid5("{tenant_id}:{chunk_id}")` (was `uuid5("{chunk_id}")`) and every read adds a mandatory `tenant_id ∈ [own, "public"]` filter. Pre-PR points lack a `tenant_id` payload, so a Qdrant MatchAny never matches them and they go silently invisible to `/v1/retrieve` and `/v1/query` after upgrade; re-ingesting orphans rather than replaces them (the new tenant-scoped IDs don't collide with the old un-tenanted ones, and the tenant-scoped delete can't match them either, so storage grows). Remedy: for an existing collection, re-ingest the corpus under the intended tenant (or drop/recreate the collection); a fresh deployment is unaffected. The CLI now takes a `--tenant` flag for stamping (see finding #4).
- **Shared conda env (`ragstack`) — runtime extras present, lint tooling not**: `pytest`/`pytest-asyncio`/`pytest-cov` are installed so `make test-python` runs, and the `pdf` (PyMuPDF 1.27) + `postgres` (asyncpg 0.31) runtime extras are present — so PDF ingest and the Postgres job store both work, and the PDF loader tests pass (only the live Postgres integration test still skips, needing `RAGSTACK_TEST_PG_DSN` to name a scratch database). Deliberately *not* run as `pip install -e ".[all,dev]"` — that would re-resolve pinned runtime deps (qdrant-client/fastapi) in an env that also backs the deployed stack. **`ruff` is now installed in this env** (PR #8 session), so `ruff check .` runs and is clean repo-wide; **`mypy` is still missing**, so the full `make lint-python` (which chains `ruff && mypy`) can't complete. A dedicated dev venv is the clean long-term home for the type-check tooling.
- `.env.example` still has `NEO4J_PASSWORD=neo4j` — invalid for Neo4j 5. The apptainer `up.sh` defaults to `ragstack` instead. Docker-compose users will hit this until `.env.example` is fixed.
- `vm.max_map_count` requires sudo on each new host. Not automatable in user-space.
- Embedding sidecar deps include CUDA libraries even on CPU-only hosts (sentence-transformers pulls torch + cuda). ~5 GB on disk; first-run install is slow.
- SSH push to GitHub requires `ssh-add` after agent restarts. HTTPS push via `gh auth setup-git` is the workaround used here.
