# RAGStack ingest paths

**Which ingest path do I use, and what happens to a document on it?** This page is
the map. It is for operators and power users, and it links to the deeper docs
rather than repeating them. For the internals of each path read
[`ARCHITECTURE-DEEP-DIVE.md` §0](ARCHITECTURE-DEEP-DIVE.md#0-single-vs-bulk--the-ingest-paths-and-one-query-path)
(the overview), [§4](ARCHITECTURE-DEEP-DIVE.md#4-single-document-ingestion-pipeline)
(the shared pipeline) and [§5](ARCHITECTURE-DEEP-DIVE.md#5-bulk--sharded-ingestion)
(the paths one by one). For choosing a chunk method read
[`CHUNKING.md`](CHUNKING.md).

There is **one** pipeline, `IngestionPipeline`
(`python/ragstack/ingestion/pipeline.py`: `prepare_documents` → `_embed_and_link` →
`index_chunks`), and **four** paths that drive it. They differ in who runs the
pipeline and where it runs. The legacy CLI (path D) is the exception: it is still a
fork with its own chunk/embed/upsert loop.

Two things pick the path:

1. **The API path is a per-tenant deployment setting.** `INGEST_BACKEND` is `local`
   (the code default) or `gowe` (`python/ragstack/config.py` `ingest_backend`, normalised by
   `python/ragstack/ingestion/backends.py` `ingest_backend_name`). Any other value gets
   **501** from both ingest routes (`_refuse_unknown_backend`,
   `python/ragstack/api/routers/documents.py:461`).
2. **The operator paths are whichever tool you run.** The operator paths (C and D)
   write to Qdrant/Elasticsearch directly and never go through the API.

---

## Comparison

| | **A. API, local (in-process)** | **B. API → GoWe/CWL** | **C. Operator bulk CWL** | **D. Legacy `ingest_jsonl.py`** |
|---|---|---|---|---|
| **Entrypoint** | `POST /v1/ingest` (server path) · `POST /v1/ingest/upload` (multipart), with `INGEST_BACKEND=local` | The same two routes, with `INGEST_BACKEND=gowe` → `_run_gowe_ingest` → `GoWeBackend.run_submission` (`python/ragstack/ingestion/gowe_backend.py`) → `GOWE_WORKFLOW_CWL` = `cwl/pdf-ingest-scatter.cwl` | An operator submits a workflow: `python/scripts/gowe_batch_ingest.py` over `cwl/jats-ingest.cwl`, or `cwl/ingest-bulk.cwl`, `cwl/embed-bulk.cwl` + `cwl/load-embeddings.cwl`, `cwl/pdf-ingest.cwl` (GoWe or `cwltool`) | `python/scripts/ingest_jsonl.py` (operator CLI) |
| **Input** | A path or directory under `INGEST_ROOT` (`.pdf`/`.txt`/`.md`; `.jsonl` batch files: one file, many documents; `.xml`/`.nxml` JATS articles: one file, several documents — the article and each table and figure), **or** uploaded files staged at `{INGEST_ROOT}/uploads/{tenant}/{job_id}/` (removed when the job is terminal). Any other suffix is accepted (200) and becomes a failed item `no loader for <suffix>`; its bytes are never read (#833 item 1) | **PDF, Markdown and plain-text files** (`.pdf`/`.md`/`.txt`) from the caller's BV-BRC Workspace; any other suffix fails as `no loader for <suffix>`, and a `.jsonl` batch file as `jsonl is not ingestable through the GoWe extract step` (#828). `.xml` (JATS) loads here only once the tools image carrying #828 PR 5a is repinned (ADR-0010); until then it fails as `no loader for .xml` ([Known gaps](#known-gaps)). `/v1/ingest` takes a `ws:///<user>/home/…` reference (a server path is a 400). `/v1/ingest/upload` first writes the files into `<collection folder>/sources/` in the caller's Workspace (`_gowe_upload_sources`) | JSONL shards (`plan_shards.py` output, `{text, path, metadata}` per line), JATS XML (`jats-ingest.cwl`), or PDFs (`pdf-ingest.cwl`) | One pre-extracted JSONL file (`{text, path, metadata}` per line) |
| **Where chunking happens** | In the API process, with the collection's own chunker (`api/deps.py` `build_ingestor_for`) | **On the GoWe worker** (`ingest_shard.py` inside the scatter). The API never loads or chunks: both routes return from the GoWe branch (`api/routers/documents.py:997`, `:1428`) before `_resolve_ingest_target` (`:1060`, `:1490`) | On the worker (`ingest_shard.py` or `embed_shard.py`) | In the CLI process (its own chunker) |
| **Execution** | `ShardedIngestor` (`ingestion/sharded.py`) + `LocalAsyncIORunner` (`ingestion/backends.py`), bounded asyncio, no broker | GoWe engine, worker group `GOWE_WORKER_GROUP`. A **batch** of staged files per task (`batch_size`, default 20): `pdf_extract.py` → `ingest_shard.py`, then one `archive_version.py` pack | GoWe engine or `cwltool`. Scatter over shards, then one un-scattered load. `gowe_batch_ingest.py` pipelines batches | One process: producer → N workers |
| **Identity / tenant** | Any authenticated principal (API key or bearer) for an upload; **a server-path `POST /v1/ingest` takes the `admin` role** (403 otherwise) and never reads the upload staging tree. `resolve_tenant` sets the chunk `tenant_id`. `_authorize_ingest_target` checks the allowlist, ownership and the build spec (409) | **Submits as the caller.** `_gowe_caller` requires a BV-BRC bearer token, so an API key or a non-BV-BRC identity gets **401**. The same `_authorize_ingest_target` gates apply. The target must be a **registered** collection (`_registry_row`, 400 otherwise). The engine stages inputs and outputs with the caller's token. No task ever sees it | The operator's own engine identity. The workflow's `tenant` input **defaults to `public`**. The target is a registry entry (`--collection-id`, plus the `registry` name, ADR-0009) | `--tenant`, **default `public` = world-readable**. Target via `--collection-id` |
| **Job tracking** | RAGStack `job_id` in `JobStore` (`python/ragstack/jobstore.py`), polled at `GET /v1/ingest/{job_id}` | The same RAGStack `job_id`. It is **not** a GoWe id ([below](#the-job_id-distinction-common-confusion)). Per-document status comes from the per-batch receipts | GoWe submission ids. `gowe_batch_ingest.py` keeps a resumable ledger. Receipts are merged by `merge_receipts.py` | `<input>.ckpt` frontier + `done_ranges` |
| **Archive** | **None.** Only the provenance manifest is written | **Yes.** `versions/<n>/` in the owner's Workspace, recorded on the registry row once delivered. [Restore](#restore-replaying-an-archive-358) replays it | `pdf-ingest.cwl` emits an archive `Directory`, but nothing records it on the registry (only `_run_gowe_ingest` calls `append_version`). The other workflows write no archive | None |
| **When to use** | Dev/test, a local demo, and the tenants that still run `local` ([table below](#which-path-each-tenant-uses)) | **The user path** on a GoWe tenant: browser upload, or a PDF already in your Workspace | Operator corpus builds that are too big for the API (e.g. the open-access harvest) | Only to re-run an existing build that depends on it. New builds use C |
| **Status** | Works. ADR-0006 §2 (Proposed) calls it "dev/test only". `demo`, `asm` and `lucid` still run it | Works. Live on `dev` (and on `hackathon` until its decommission on 2026-12-23) | Works. ADR-0006 §1: "the reference shape for every future bulk job" | ADR-0006 §2 (Proposed) **retires** it: "deprecated now with a pointer to the CWL path, deleted after the next tagged release". **The code has no deprecation notice or warning.** Its docstring still calls it "the operator tool for the large extraction dumps" |

**A minor fifth writer.** `python/scripts/ingest_chunks.py` loads caller-supplied
chunks (a JSON array of documents, each with its `chunks`) into **Qdrant only**. It
resolves its target through the registry (`ingest_target.resolve_or_exit`) and runs
`validate_chunks`. It does not do DOI enrichment, boilerplate handling, the chunk cap,
or Elasticsearch. Like D, it refuses to run without an explicit Qdrant URL — a
route, `--qdrant-url`, or an explicitly configured `QDRANT_URL` (#454).

---

## Which path each tenant uses

Read from `/rag/data/tenants/*/config/tenant.env` on `coconut` on 2026-10-06. An
unset `INGEST_BACKEND` means the code default, `local`.

| Tenant | `INGEST_BACKEND` | `GOWE_WORKER_GROUP` | `INGEST_WORKER_UNSUPPORTED_METHODS` | API path |
|---|---|---|---|---|
| `dev` | `gowe` | `ragstack-dev` | empty (semantic allowed) | **B**, `GOWE_WORKFLOW_CWL=/rag/repos/tenants/dev/cwl/pdf-ingest-scatter.cwl` |
| `hackathon` (decommissioned 2026-12-23) | `gowe` | `ragstack-hackathon` | empty (semantic allowed) | **B**, `GOWE_WORKFLOW_CWL=/rag/repos/tenants/hackathon/cwl/pdf-ingest-scatter.cwl` |
| `demo` | unset → `local` | — | — | **A** (also sets `CHUNK_METHOD=fixed_token`) |
| `asm` | unset → `local` | — | — | **A** |
| `lucid` | unset → `local` | — | — | **A**. Its `tenant.env` says to keep ingest frozen (a rollback copy of its index exists) |

The table says which path the tenant's **API** uses. An operator can still load any
tenant's registered collections with path C or D.

---

## Which do I use?

- **I am a user on a GoWe tenant (e.g. dev).** Upload in the UI, or call
  `POST /v1/ingest/upload` or `POST /v1/ingest` with a `ws://` source. That is path B.
  You need a BV-BRC bearer token and a collection you own. See
  [`UI-GUIDE.md`](UI-GUIDE.md), [`cookbook-users.md`](cookbook-users.md) and
  [`contracts/openapi.yaml`](../contracts/openapi.yaml).
- **I am trying RAGStack locally, or I am on a `local` tenant.** Use the same routes.
  That is path A: the server needs `INGEST_ROOT` (503 without it). See
  [`demo-quickstart.md`](demo-quickstart.md) and [`LOCAL-DEMO.md`](LOCAL-DEMO.md).
- **I am an operator building a large corpus.** Use path C. Register the collection
  first (through the API, or `--create-via-api`). Plan the shards with
  `plan_shards.py` and drive them with `gowe_batch_ingest.py`, or submit
  `ingest-bulk.cwl` / `embed-bulk.cwl` + `load-embeddings.cwl`. See
  [`cookbook-new-org-ingest.md`](cookbook-new-org-ingest.md),
  [`cwl/README.md`](../cwl/README.md) and
  [`runbooks/bulk-load-throughput.md`](runbooks/bulk-load-throughput.md).
- **I am configuring a tenant for path B.** Set `INGEST_BACKEND=gowe`, an absolute
  `GOWE_WORKFLOW_CWL`, `GOWE_URL` and `GOWE_WORKER_GROUP`. Do **not** put `qdrant_url`
  or `es_url` in `GOWE_WORKFLOW_INPUTS_JSON`: the boot refuses it
  ([below](#where-a-workflow-run-writes-the-api-seeds-the-store-urls-407)). See
  [`gowe-integration.md`](gowe-integration.md) and
  [`runbooks/tenant-admin.md`](runbooks/tenant-admin.md).
- **I am driving the JSONL plane (`ingest-bulk.cwl`) through the API backend.** Set
  `GOWE_SHARDS_INPUT_KEY=shards`. The default `pdfs` matches `pdf-ingest-scatter.cwl`.
- **I have a script that calls `ingest_jsonl.py`.** Move it to path C. ADR-0006
  retires the script, even though the script itself does not say so yet.

> **Ran a large ingest?** The production open-access build is written up in
> [`reports/oa-ingest-run.md`](../reports/oa-ingest-run.md): reproduce commands,
> measured rates, and the incidents worth knowing before the next one.

---

## What happens to a document

The steps run in the order the code runs them. `IngestionPipeline.prepare_documents`
does **DOI → chunk → boilerplate**, because boilerplate is classified per *chunk*, so
it runs after chunking. `index_chunks` does **contract validation → delete-prior →
upsert**, so validation comes after embedding, immediately before the write.

```mermaid
flowchart TD
    subgraph PA["A. API local: every step in the API process"]
        A1["1 load"] --> A2["2 DOI enrich"] --> A3["3 chunk"] --> A4["4 boilerplate: per settings"]
        A4 --> A5["5 embed"] --> A6["6 validate contract"] --> A7["7 write Qdrant + ES"]
    end
    subgraph PB["B. API to GoWe: the API only gates and submits"]
        B0["API: authorize, chunk-method guard, reserve version, sources to Workspace, submit as caller"]
        B0 --> B1["worker: 1 pdf_extract"]
        B1 --> B2["worker ingest_shard: 2 DOI, 3 chunk, 4 boilerplate always flag, 5 embed, 6 validate, 7 write"]
        B2 --> B3["worker pack: 8 archive versions/n"]
        B3 --> B4["engine post-stages to Workspace as caller; API records the version"]
    end
    subgraph PC["C. Operator bulk CWL"]
        C1["worker: 1 extract, or a pre-extracted shard"] --> C2["worker: 2 DOI only if doi_enrichment, 3 chunk, 4 flag, 5 embed"]
        C2 --> C3["ingest_shard or load_embeddings: 6 validate, 7 write"]
        C3 --> C4["pdf-ingest.cwl only: 8 archive, not recorded"]
    end
    subgraph PD["D. ingest_jsonl.py"]
        D1["CLI: 1 read JSONL, no DOI lookup, 3 chunk, 4 boilerplate per flag, 5 embed, 6 validate, 7 write"]
    end
```

Where each step runs, path by path:

| Step | A. API local | B. API → GoWe | C. Operator bulk CWL | D. `ingest_jsonl.py` |
|---|---|---|---|---|
| **1. Load** | API process: `LoaderRegistry` (PDF/text/Markdown/JSONL batch; `.xml`/`.nxml` → `JatsLoader`, one JATS article → the article record plus one per table and figure, each with its `jats/1` structure — the documents `jats_extract.py` + `JsonlLoader` produce on path C, `tests/ingestion/test_jats_parity.py`). Dispatch is on the resolved path's suffix; only a target with no suffix at all dispatches on the suffix as given (a `notes.md` link to a suffix-less blob loads as Markdown; a `.md` link to a `.docx` is `no loader for .docx`). Any other suffix → `NoLoader`: the item fails as `no loader for <suffix>` and the file is never read (#833 item 1; it used to be read as raw text) | Worker: `pdf_extract.py` → a JSONL batch. Despite the name it dispatches **every** staged file by suffix through the in-process `default_loader_registry` map (#828): `.md`/`.txt` → `TextFileLoader` (the same bytes as the API path), `.pdf` → `PdfLoader`, `.xml` → `JatsLoader` (after the next tools-image repin, ADR-0010), any other suffix → `no loader for <suffix>`; a `.jsonl` batch file → `JSONL_UNSUPPORTED_ERROR` (one file is many documents behind one receipt item, and path-less records would share an id — use workflow C or D for JSONL); a non-PDF under a `.pdf` name → `could not open PDF … (not a PDF)`. A scanned PDF gets the row `NO_TEXT_ERROR`; an empty text file `EMPTY_TEXT_ERROR` (`no text (empty document)`); any other exception its class name, as in-process | Worker: `jats_extract.py` / `pdf_extract.py`, or a pre-extracted shard | The JSONL file. Offline metadata recovery via `ingestion/enrich.py` (`--publisher-profile`) |
| **2. DOI enrichment** (#596, ON by default since #634) | API process (`app.state.doi_enricher`), when `DOI_ENRICHMENT_ENABLED` (default `true`) | Worker: `ingest_shard --doi-enrichment`. `_gowe_inputs` sends `doi_enrichment` (+ `doi_mailto`, `doi_cache_dir`) whenever the API setting is on | **Off** unless the operator sets `doi_enrichment: true`. Only `pdf-ingest.cwl` and `pdf-ingest-scatter.cwl` declare that input. The worker tools default it off (`doi_metadata.add_doi_enrichment_args`) | **Never.** No Crossref lookup |
| **3. Chunk** | The collection entry's method/size/overlap | `chunk_method`/`chunk_size`/`chunk_overlap` travel on the submission, **only if the entry records them**. Otherwise the CWL defaults apply (`fixed_token`/256/32). Semantic tunables come from the registry entry's `chunk_params` (`ingest_shard.py` `_semantic_params`), never from CWL inputs | CLI arguments, checked against the registry entry (`IngestTarget.check_build`) | `--chunk-method` etc., checked against the registry entry |
| **4. Boilerplate** | `BOILERPLATE_DETECTION_ENABLED` (default on, **flag**), `BOILERPLATE_DROP` (default off), `BOILERPLATE_CONFIG_JSON` | **Always `flag`.** No boilerplate setting reaches the worker. `_gowe_inputs` sends none, the CWL declares none, and `ingest_shard --boilerplate` defaults to `flag` (**#635, open**). `BOILERPLATE_DROP=true` has no effect here | `flag` (each tool's default). No CWL exposes `--boilerplate` | `--boilerplate off\|flag\|drop`, default `flag` |
| **5. Embed** | API process → the entry's embedding endpoints | Worker → the endpoints on the submission (`embedding_url`) | Worker (`embed_shard.py` / `ingest_shard.py`) | CLI → `--embedding-url` |
| **6. Contract check** (#603/#604) | `index_chunks` → `validate_chunks` | Same, in the worker's `index_chunks` | Same: `ingest_shard.py` and `load_embeddings.py` both write through `index_chunks` | Its own call: `validate_chunks(kept, where="ingest_jsonl")` |
| **7. Write** | The entry's stores, as resolved by the API | The URLs the API seeds per run (#407) | The registry-resolved stores. `load_embeddings.py` **requires** a URL per leg (#636) | A registry route, else `--qdrant-url` / `--es-url`, which **default to localhost** (#454). ES only with `--text-backend elasticsearch` (default `none`) |
| **8. Archive** | none | `versions/<n>/`, recorded on the registry | `pdf-ingest.cwl` only, not recorded | none |
| **Chunk cap** (#291) | Yes, once per job | Yes, per task (`--max-chunks`) | Only if a cap is passed (`--max-chunks`, default 0 = off) or the registry entry sets an override, on both `load_embeddings.py` and `ingest_shard.py` (#849) | **No** |
| **Duplicate guard** (#747) | Yes: `DUPLICATE_POLICY` (default `refuse`), per request `duplicate_policy` | Admission pre-check on file names; the worker check (`--duplicate-policy`) only once the registered CWL declares `duplicate_policy` (the tools-image repin) | `ingest_shard.py --duplicate-policy`, default `off` | **No** |

What each step means:

- **DOI metadata** (`python/ragstack/ingestion/doi_metadata.py`) resolves each
  *distinct* DOI against Crossref (DataCite as fallback) and the NCBI ID Converter. It
  fills only **absent** fields: title, authors, journal, year, publisher, pmid,
  pmcid. A network failure degrades to "no title", never a failed job. Turn it off
  (`DOI_ENRICHMENT_ENABLED=false`) only on an air-gapped deployment. On path B every
  worker image a tenant's group runs **must** accept `--doi-enrichment`. An image
  whose `ingest_shard.py` predates the flag fails every task with argparse exit 2 (see the
  `config.py` comment on `doi_enrichment_enabled`). Depth:
  [deep-dive §1.4](ARCHITECTURE-DEEP-DIVE.md#14-scholarly-metadata-resolution-at-upload-doi_metadatapy-596--602).
  Repair an older collection with `scripts/backfill_collection_metadata.py`.
- **Chunk method.** The default for **new** collections is whatever `CHUNK_METHOD` (`config.py` `chunk_method`) resolves to at create time — `fixed_token` from the `feat/default-chunk-fixed-token` change onward: a token
  window sized by `CHUNK_SIZE` / `CHUNK_OVERLAP`, using the embedding model's
  tokenizer. Deployments before that change defaulted to the character-based `fixed`
  512/64. Existing collections keep the method they were built with: the method is
  part of collection identity (ADR-0002), and `POST /v1/collections` persists the
  *resolved* method on the entry. Each workflow declares `chunk_method` as an
  **enum** (#643), and the symbols differ:
  `pdf-ingest-scatter.cwl` and `ingest-bulk.cwl` accept
  `fixed, fixed_token, sentence, words, semantic, semantic_pooled`;
  `pdf-ingest.cwl`, `jats-ingest.cwl` and `embed-bulk.cwl` accept only
  `fixed, fixed_token, sentence, words`. A value outside the enum is a CWL
  validation error at submission, not a silent default. See
  [`CHUNKING.md`](CHUNKING.md) for choosing one.
- **Semantic chunking on GoWe** (#615). `ingest_shard.py` builds its own embedding
  bridge for `semantic` / `semantic_pooled`, so path B can run them. Whether a tenant
  *admits* them depends on `INGEST_WORKER_UNSUPPORTED_METHODS`, because it depends on
  which image the tenant's worker group runs. The code default is
  `semantic,semantic_pooled` (refused). `dev` sets it empty (allowed), as did `hackathon`
  until its decommission on 2026-12-23.
  On a `gowe` tenant a listed method is refused with **422** in two places: at
  `POST /v1/collections` (`python/ragstack/api/routers/collections.py`, via `shard_refusal`) and at submit, for
  collections that already exist (`api/routers/documents.py` `_refuse_unrunnable_chunk_method`).
  The submit check runs before a version is reserved or a file is written. A
  misspelt method name in the setting raises rather than guarding nothing
  (`chunker_config.parse_unsupported_methods`).
- **Boilerplate** (`python/ragstack/ingestion/boilerplate.py`). In **flag** mode
  non-body chunks get `metadata.section` and `metadata.is_boilerplate`, and nothing is
  removed. **Drop** also removes them. A document that is entirely boilerplate is
  never emptied. Flag mode pairs with the query-time `RETRIEVAL_DEMOTE_BOILERPLATE`,
  which needs no re-ingest. Depth:
  [deep-dive §1.5](ARCHITECTURE-DEEP-DIVE.md#15-chunk-level-boilerplate-classification-boilerplatepy).
- **Chunk-metadata contract** (`python/ragstack/metadata_schema.py`
  `validate_chunks`). Every chunk's metadata is checked against the declared field
  types (e.g. `year` must be an integer) and the required fields, before anything is
  written. The first bad chunk raises `ChunkMetadataTypeError` and fails the write.
  Undeclared keys are allowed. Depth:
  [deep-dive §1.6](ARCHITECTURE-DEEP-DIVE.md#16-the-declared-chunk-metadata-contract-603).
- **Write.** The write is a delete-prior per document, then an upsert into Qdrant and
  Elasticsearch with deterministic ids, so a re-ingest replaces chunks rather than
  duplicating them. A document with no embeddable chunk keeps its prior version.
- **Provenance** (#668, ADR-0010 decision 8). Path B archives record what built them:
  `manifest.provenance` and each per-batch receipt carry `workflow_id`, `tool_image`,
  `tool_image_digest`, `image_version`, `image_commit` and `image_build`. The API
  seeds the first three (`GoWeBackend` → `tool_image.provenance_inputs`) **only when
  the CWL names a stamped image** (`ragstack-tools-<version>-b<N>.sif`). Until a release
  is stamped, every field is `null`. On 2026-10-06 the `dev` and `hackathon` workflow
  checkouts still name the unstamped `ragstack-worker.sif`, so their provenance is
  null today. See [Archive format](#archive-format) below.

---

## Every path targets a registry entry (#263, ADR-0009)

The bulk tools write straight to Qdrant/ES. That is why they exist, and it does not
change. What changed is **how they learn where to write**:
`python/ragstack/ops/ingest_target.py` resolves a `--collection-id` through the
collection registry, and every physical name comes from that entry.

```bash
# the store name comes from the registry entry, not from you
python scripts/ingest_shard.py shard.jsonl --collection-id asm-tok256 \
    --qdrant-url "$QDRANT_URL" --es-url "$ES_URL"   # REQUIRED, no defaults (#454)

# create it through the API first, so the cap, the owner row and the build
# spec all come from the normal path. $API is YOUR api — never a bare
# localhost:8000, which is a production API on the deployment host.
python scripts/ingest_shard.py shard.jsonl \
    --collection-id new-corpus --create-via-api "$API" \
    --qdrant-url "$QDRANT_URL" --es-url "$ES_URL"
```

- **One registry entry supplies every physical name.** `--collection-id` resolves
  through `COLLECTION_STORE_BACKEND` and supplies the Qdrant collection, its instance
  (a routed collection lives on its own) and the ES index. An id that is not in the
  registry is refused. The deprecated `--collection` still takes a *physical* store
  name, but only when a registry entry already claims it.
- **The tool's own build parameters are checked, not used.** `IngestTarget.check_build`
  refuses a write whose build spec differs from the entry's. Each bulk writer also
  writes the provenance manifest, so ADR-0002's 409 build-spec guard stays armed for
  later API ingests (`check_ingest_build_spec` early-returns when there is no
  manifest).
- **The `registry` name selects which registry (ADR-0009, #563).** A GoWe worker
  serves many tenants. It learns which tenant's registry to use from the `registry`
  workflow input (`--registry dev`), resolved against per-registry environment
  variables (`ingest_target.registry_settings`). It is a **name, never a DSN**,
  because `submitted_inputs` is an immutable plaintext snapshot. An unconfigured name
  is fatal: it never falls back to another tenant's registry. The API sends it when
  `COLLECTION_REGISTRY_NAME` is set.
- **Store URLs must be explicit (#636).** `load_embeddings.py` calls
  `ingest_target.require_store_urls`. Each leg's URL must come from a registry route,
  the flag, or an *explicitly configured* `QDRANT_URL` / `ELASTICSEARCH_URL`. It is
  never the code default, because localhost is production on `coconut`.
  `ingest_shard.py` makes `--qdrant-url` / `--es-url` required arguments.
  `ingest_jsonl.py` and `ingest_chunks.py` call `require_store_urls` too (#454) —
  `ingest_jsonl.py` asks for the text leg only with `--text-backend elasticsearch`,
  `ingest_chunks.py` (Qdrant only) never. The two registry-less scripts,
  `backfill_es_from_qdrant.py` and `bench_filter_truncation.py`, make their URL
  flags required arguments.

Wired to the registry: `ingest_jsonl.py`, `ingest_shard.py`, `ingest_chunks.py`,
`load_embeddings.py`, `load_graph.py`. Depth:
[deep-dive §5.4](ARCHITECTURE-DEEP-DIVE.md#54-target-resolution-for-workers--ingesttarget-and-registry-selection).
The eval harnesses under `scripts/eval/` still name their own throwaway stores (see
[Known gaps](#known-gaps)).

---

## Where a workflow run writes: the API seeds the store URLs (#407)

**Read this before configuring the GoWe path — one of the keys below now refuses
the boot.**

The store targets a CWL ingest/restore run writes to are **owned by the API and
seeded per run**. They are not workflow defaults and they are not operator
config:

- **The API seeds them.** `api/routers/documents.py` puts `qdrant_url` and
  `es_url` into every submission's inputs, taking each from the routing function
  for its own leg — `store_routing.qdrant_url_for(collection, settings)` (keyed
  by the physical collection, so `QDRANT_COLLECTION_ROUTES` is honoured) and
  `store_routing.es_url_for(es_index, settings)` (keyed by the physical index,
  so `ES_COLLECTION_ROUTES` is honoured). One implementation per leg, because a
  second copy that forgot a routing table is exactly how a write lands on the
  wrong instance. **The restore path routes the same way** (#442):
  `CollectionRestorer.inputs_for` resolves both URLs per record through the same
  two functions (`deps._restore_store_urls`), keyed by the record's physical
  collection and index, so a routed collection is replayed onto the instances
  the API reads it from.
- **The CWL inputs are REQUIRED, with no default.** `cwl/pdf-ingest-scatter.cwl`,
  `cwl/restore-collection.cwl` and `cwl/load-embeddings.cwl` all declare
  `qdrant_url` / `es_url` as `type: string` with the default deliberately
  removed. The old default was `localhost:6333`, which **is production on the
  deployment host** — a dev-tenant ingest built its collection on the production
  instance. A hand-run (`cwltool`) must now name both explicitly; an omission is
  a loud CWL error instead of a silent production write.
- **Setting them in `GOWE_WORKFLOW_INPUTS_JSON` is a BOOT FAILURE.** Since the
  per-run value wins the merge, a `qdrant_url` or `es_url` in that blob would be
  silently **inert** — config an operator believes is steering their writes but
  isn't. `ingestion/backends.py` therefore refuses the key at startup rather
  than ignore it:

  ```
  gowe_workflow_inputs_json may not set qdrant_url, es_url: ingest store
  targets are seeded per run from the QDRANT_URL / ELASTICSEARCH_URL settings
  (and QDRANT_COLLECTION_ROUTES / ES_COLLECTION_ROUTES) and would override
  these keys silently.
  ```

  The blob remains for genuine per-deployment extras. If your API will not start
  with that message, the fix is to remove the two keys and set `QDRANT_URL` /
  `ELASTICSEARCH_URL` instead — the step-by-step is
  [`docs/runbooks/upgrade-407-remove-gowe-store-urls.md`](runbooks/upgrade-407-remove-gowe-store-urls.md).

The same rule applies to `collection_restore_inputs_json` in the restore table
below (#442): the per-record store URLs win over the blob, so a `qdrant_url` or
`es_url` there would be inert, and the API refuses to boot with it:

```
collection_restore_inputs_json may not set qdrant_url, es_url: restore store
targets are resolved per collection from the QDRANT_URL / ELASTICSEARCH_URL
settings (and QDRANT_COLLECTION_ROUTES / ES_COLLECTION_ROUTES), exactly as for
ingest.
```

Before #442 that blob was merged *over* the seeded values, so it could aim every
restore — routed collections included — at one instance. A worker that reaches
the stores at a different address than the API does is not supported on either
path.
The upgrade step is in
[`docs/runbooks/upgrade-407-remove-gowe-store-urls.md`](runbooks/upgrade-407-remove-gowe-store-urls.md#the-restore-twin--collection_restore_inputs_json-442).

---

## The `job_id` distinction (common confusion)

A local ingest `job_id` lives in **RAGStack's own `JobStore`**
(`python/ragstack/jobstore.py` — `InMemoryJobStore` for dev, `SqliteJobStore` or
`PostgresJobStore` for durable/multi-worker), polled at `GET /v1/ingest/{job_id}`.
It is **not** a GoWe submission id, even when `INGEST_BACKEND=gowe`. GoWe has its
own submission ids internally; you do not poll GoWe with a RAGStack `job_id`.
The operator paths (C, D) mint no RAGStack job at all: path C is tracked by its GoWe
submission ids and the `gowe_batch_ingest.py` ledger, path D by its checkpoint file.

---

## Batch semantics on the GoWe path (#203 2b)

`cwl/pdf-ingest-scatter.cwl` ingests a **batch** of PDFs per task: a `batch`
ExpressionTool groups the submitted `pdfs: File[]` into `File[][]` by
`batch_size` (default 20; `1` = one task per PDF, the Option-A shape for a small
upload), and every batch runs extract → `ingest_shard` → one receipt. Per-task
fixed overhead (dispatch, container start, interpreter, tokenizer load: ~2–4 s)
is thereby paid once per 20 PDFs instead of once per PDF.

**Per-document status.** A batch's `ShardReceipt` carries a `docs` row per
document — `error: ""` means its chunks were upserted, otherwise the row names
why not; `chunk_ids` are that document's. `GoWeBackend` maps each work item to
its row by **source basename** (the engine pre-stages a `ws://` input under its
basename; the extract tool records that path), so the job's per-item status,
chunk ids and error are exact per document regardless of how many receipts the
archive holds. An Option-A archive (one receipt per item, no rows to match)
still maps positionally.

**Failure rules.**

| what happened | where it is recorded | task exit |
|---|---|---|
| a scanned / image-only PDF (no text) | the extract report skips it; `ingest_shard --extract-report` writes its row with the constant `NO_TEXT_ERROR` (`ragstack.ingestion.loaders`) — the same string the local path records, so `GROUP BY error` counts it on both paths | 0 (batch continues) |
| a loaded document with no embeddable chunk (empty, or every chunk quarantined) | its row: `NO_CHUNKS_ERROR` (`ragstack.ingestion.receipts`) | 0 |
| **every** document of the batch failed | every row with its own error; the receipt is still `completed` (`n_docs_failed == n_docs`), the embedding file header-only | **0** — a processed batch, not a failed task |
| the batch itself failed (shard unreadable, embedder/store down) | the receipt is `failed`; every row without a more specific error carries the batch error | non-zero (the engine retries the task) |

Why an all-failed batch exits 0: GoWe treats any non-zero exit as a task
failure (it honours no `successCodes`), retries it, then fails the step, its
dependants and the submission — but the sibling batches have already upserted
(ingest is coupled embed+load), so `pack` would never run, no `versions/<n>/`
would exist, the stores and the archive would diverge, and a later restore
would silently omit those documents. Per-document failure is therefore data
in the receipt, never a task failure. Known residual (a #357 format decision):
if **every** batch of a run is all-failed there are zero rows to pack, the
archive tool refuses a zero-row version and the run fails with the per-item
detail lost.

The embedding file — hence the archive version — holds only the successful
documents' chunks. A non-zero task fails the submission before any archive
exists; the API then reports the submission state on every item (no receipts to
read). Only receipts that name **none** of the documents are a
`GoWeContractError` (a workflow that cannot report), never "every document
failed". Two work items sharing a source basename are refused at submission
(`GoWeContractError`): rows are matched by basename, and the engine would stage
them onto one file anyway.

**Poll interval** is per submission: ≤ 50 items poll every 0.5 s, larger runs at
`GOWE_POLL_INTERVAL` (never slower than the setting). **Tokenizer cache:** the
worker image reads the HF tokenizer from `HF_HOME` (`/rag/cache`), which the
GoWe worker must bind into the container (`--extra-bind`); see `cwl/README.md`.

---

<a id="archive-format"></a>

## Archive format (`ragstack-archive/1`)

> Phase 2 of #353 (issue #357). The archive is the **last step of the ingest
> workflows** (`cwl/pdf-ingest.cwl`, `cwl/pdf-ingest-scatter.cwl`; standalone
> tool `cwl/archive-collection.cwl`, delete form `cwl/archive-tombstone.cwl`).
> Writer/reader: `python/ragstack/ingestion/archive.py`; CLI
> `python/scripts/archive_version.py`.

A collection's archive is an ordered sequence of **versions** — one per
completed ingest job (a *batch*: that job's chunks + vectors, not the whole
collection) or per delete (a *tombstone*). The registry row orders them;
restore replays them in order. Each version is one directory whose **basename
is the version number**; the workflow emits it as a CWL `Directory` output and
GoWe uploads it under that basename, so it lands at
`…/collections/<id>/versions/<N>/` with no Workspace call and no token inside
any task.

```
<N>/
  manifest.json      identity + counts + sha256/bytes per file (below)
  chunks.jsonl.gz    one record per chunk = the ragstack.embedding_file/v1
                     record minus `embedding` (Chunk.model_dump(), UTF-8, sorted
                     keys). gzip, mtime=0, no filename
  vectors.f32        64-byte header + float32 rows, little-endian, row i is
                     chunk line i of chunks.jsonl.gz
  receipt.json       the load stage's receipt, copied verbatim (pdf-ingest: the
                     load summary) — or a JSON ARRAY of the per-BATCH receipts in
                     batch order (pdf-ingest-scatter: one ShardReceipt per task,
                     each with a `docs` row per document: its `error` and its
                     `chunk_ids`)
  tombstone.json     DELETE versions only: {"format", "count", "doc_ids": [...]}
  triples.jsonl.gz   the GRAPH leg (#350), present only after the extract-graph
                     workflow ran over this version: one Triple record per line
                     (Triple.model_dump(): subject/predicate/object, doc_id,
                     tenant_id, and the #347 evidence fields — evidence,
                     chunk_id, derived_by, confidence, subject_id, object_id;
                     `collection` is empty, the loader stamps it). gzip, mtime=0
```

A tombstone version holds **only** `manifest.json` + `tombstone.json`. The
filenames above are what the writer emits today; a reader never assumes them —
it follows the manifest's **`files` role map** (below). The `triples` role is
**not** written by the ingest workflows: it is added to an existing chunk version
later, by the extract-graph step ([below](#graph-extraction-the-triples-leg-350)),
together with a rewritten `manifest.json` (`graph: true`).

**`manifest.json`** (keys sorted, no timestamps — a re-run of the step is
byte-identical, like the receipts):

| key | value |
|---|---|
| `format` | `"ragstack-archive/1"` |
| `collection_id`, `tenant`, `spec_hash`, `version`, `job_id` | identity: the registry id (not the store name), the tenant, the ADR-0002 build-spec hash, the version number (int), the RAGStack job id. Restore refuses a `spec_hash` that differs from the registry row. |
| `counts` | `{"chunks": rows, "docs": distinct doc_ids}` (`chunks: 0` for a tombstone); plus `"triples": n` once the graph leg exists |
| `files` | **role → filename map** the reader follows: `{"manifest": "manifest.json", "chunks": "chunks.jsonl.gz", "vectors": "vectors.f32", "receipt": "receipt.json"}`, or `manifest` + `tombstone` for a delete, plus `"triples": "triples.jsonl.gz"` once the graph leg exists. Every non-manifest value must have a `sha256` entry and every `sha256` key must be a value of the map (nothing unlisted is trusted). |
| `sha256`, `bytes` | per file, over the bytes **as stored** (i.e. the gzip stream for chunks) — verification needs no decompression; every file is verified before a reader yields anything |
| `vectors` | `{"dim", "rows", "dtype": "float32", "byte_order": "little", "header_bytes": 64}` — must agree with the file's own header (chunk versions only) |
| `chunks_compression` | `"gzip"` — the reader dispatches on this; any other value is refused (`ArchiveCorrupt: unsupported chunks_compression`) |
| `receipts` | how many receipt files went into `receipt.json` (1 = verbatim object, >1 = array) |
| `graph` | `false` as written by the ingest workflows; `true` once the extract-graph step added the `triples` leg. The reader requires the two to agree: `graph: true` without a `triples` role (or the reverse) is `ArchiveCorrupt` — a half-applied extraction, refused rather than guessed at |
| `graph_extraction` | only with `graph: true`: `{"derived_by": "llm", "extractor": <model>, "n_chunks", "n_chunks_empty", "n_chunks_without_triples", "concurrency"}` — the leg's provenance; since #655 step 2 also `"provenance": {…}` (below) for the graph-extract run itself |
| `has_tombstone` | `true` for a delete version |
| `provenance` | **what built this version** (ADR-0010 decision 8, #655 step 2): `{"workflow_id", "tool_image", "tool_image_digest", "image_version", "image_commit", "image_build"}`, every value a string or `null`. The first three are seeded by the API on the submission between registration and submit (`ragstack.tool_image.provenance_inputs`: the GoWe `wf_` id, the one `dockerPull` name of the registered text, the sha256 from the committed `cwl/tool-image.receipt.json`, which `python/scripts/stamp_tool_image.py` writes at release time and which an unstamped tree such as `main` does not have) — **only on a stamped tree**: unstamped, nothing is seeded, the inputs stay null and the tools' flags are omitted (the builds `ragstack-worker.sif` resolves to predate them); the last three the pack step reads from its own image's `/opt/ragstack/RELEASE` (`null` outside an image). **Additive**: a version written before step 2 has no key, and `ragstack.provenance.read_provenance` returns the all-`null` object for it — "unknown", never an error. The same object sits on each per-batch `ShardReceipt` in `receipt.json` and, for a restore, in the replay's load summary (`provenance` for the restore run, `versions[i].provenance` for each replayed manifest). |

**`vectors.f32` header** (64 bytes, integers little-endian): `RSF32VEC` magic
(8) · header version `1` (u32) · header length `64` (u32) · `dim` (u32) ·
`rows` (u64) · dtype code `1` = float32 (u32) · byte order `<` (1) · 31
reserved bytes (readers must ignore). Hence `len(file) == 64 + rows × dim × 4`, and
`numpy.memmap(path, dtype="<f4", offset=64, shape=(rows, dim))` reads it
directly. The reader (`read_version`) verifies every sha256, that the header
and manifest geometry agree, and that the file size matches, **before** the
first row — then streams `(chunk_dict, array('f'))` pairs one at a time; any
mismatch is `ArchiveCorrupt`. The writer streams too (bounded blocks of input
lines through a small process pool): 35k × 4096-d packs in seconds with a flat
RSS — the JSONL embed file is never materialised as Python float lists.

**Why gzip, not zstd.** The design names `chunks.jsonl.zst`; `zstandard` is
not a project dependency and shared environments do not get new packages for
one file, so the chunks file is gzip. Readers find the chunks file through the
`files.chunks` role and dispatch on `chunks_compression` (only `gzip` today —
anything else fails loudly rather than mis-reading), so a zstd writer later is
a manifest change plus a reader branch, not a format break. (Vectors are
incompressible float32 either way.)

**Producing it.** `archive_version.py --version N --collection-id <id>
--chunks <emb.jsonl…> --receipt <receipt.json…> --out <dir>` writes
`<dir>/N/`; `--tombstone doc_ids.json` writes the delete form. Both workflows
take `version` and `collection_id` as **required** inputs (the API assigns the
version from the registry), plus optional `spec_hash` / `job_id`. In the
scatter workflow, `ingest_shard.py --embedding-file` writes each PDF's embedded
chunks on their way to the stores, which is what the archive step packs.

## Graph extraction: the `triples` leg (#350)

> Phase 6 of #201. `cwl/extract-graph.cwl` (the tool), `cwl/graph-extract.cwl`
> (the workflow: extract → load), `python/scripts/extract_graph.py` /
> `load_graph.py`, `python/ragstack/graph/{extract_version,archive_load,budget}.py`;
> API side `python/ragstack/graph_extract.py` + `POST /v1/collections/{id}/graph`.

The knowledge graph is a **leg of the collection lifecycle**, archived, restored
and (once #380's eviction half lands) evicted with the collection — but it is
**never part of an ingest**: one LLM call per chunk is roughly an order of
magnitude more than embedding it, so extraction is an explicit, opt-in, budgeted
step over an *already archived* version. Nothing runs until the owner (or an
admin) calls `POST /v1/collections/{id}/graph[?version=n]`, which submits
`graph-extract.cwl` **as the user** over one `versions/<n>/` directory (the
latest chunk version by default; tombstones are skipped):

1. **`extract`** (`extract_graph.py`) reads that version's `chunks.jsonl.gz` —
   text only, the vectors are never touched — and runs `LLMKGExtractor` over
   every chunk with `concurrency` calls in flight (`graph_extract_concurrency`,
   default 8). Every triple carries the #347 stamps: `chunk_id`, `evidence` (the
   verbatim span the model quoted, kept only if it occurs in the chunk),
   `derived_by: "llm"`, `confidence: 1` (the no-launder cap); `tenant_id` comes
   from the chunk's own metadata; `collection` is left **empty** — the physical
   store name is registry knowledge the loader stamps, so the archive stays
   portable. Results are written in chunk order, deduplicated on
   `(subject, predicate, object, doc_id)`, so the same model output gives a
   byte-identical leg. The step emits a **delta directory named by the version**
   holding exactly `manifest.json` (the complete manifest, rewritten:
   `files.triples`, its sha256/bytes, `counts.triples`, `graph: true`,
   `graph_extraction`) and `triples.jsonl.gz`.
2. **`load`** (`load_graph.py`) verifies the leg (manifest + the triples file's
   sha256 — a delta has no chunks to verify), resolves the **physical** collection
   name from the registry entry named by `collection_id` (never the command line;
   the worker sees the same registry the API does, as for restore), takes **one**
   live count of that collection's triples, and refuses the whole load — exit 4,
   nothing written — when `live + incoming` would exceed the budget; otherwise it
   upserts in batches, every triple stamped `collection = <physical name>`
   (idempotent: both graph stores MERGE on the triple's key). Neo4j credentials
   come from the worker's environment, never from a workflow input.
3. The delta Directory is the workflow's **only** output. GoWe post-stages a
   Directory output's listing under `<output_destination>/<basename>/` by
   basename **with overwrite** (`pkg/bvbrc/workspace.go` `WorkspaceUpload`,
   `Overwrite: true`; `scheduler/workspace.go` `stageFileInTree`), so it lands
   *on* `versions/<n>/`: `manifest.json` is overwritten — **the one intended
   overwrite of an archived file** — `triples.jsonl.gz` is added, and the
   chunk/vector/receipt files already there are untouched because they are not
   in the output. Post-staging happens only for COMPLETED submissions, so a
   `load` refusal (or any step failure) delivers nothing: the archive is never
   half-updated.

**Budgets** (`config.py`, #291's siblings): `graph_max_triples_per_collection`
(default **200,000** — the 50k chunk cap × ~4 triples per prose chunk, with
headroom; `0` disables) is checked once per job by `load` with one live
`GraphStore.stats(collection=…)` count (collection-wide, every tenant — the
collection is the unit), and by `extract` against its own output alone (a
version that could never be loaded is refused before its leg is written); the
refusal line is `graph_cap_exceeded: live=L incoming=I cap=C would_fit=W` on
stderr (`live=?` from `extract`) and the API classifies the FAILED submission
by the tool's exit code `== 4` (read with `gowe_backend.tool_exit_code`, since
GoWe records `error.context.exit_code = -1` for every failed tool) into the
job error `graph_cap_exceeded`, as the chunk cap does. `graph_extraction_jobs_per_owner` (default **1**) bounds
in-flight extractions per owner — a second is **429 + `Retry-After`**, like the
upload guard; admins are exempt. Extractions are jobs of kind `graph`
(`IngestJob.kind`, an additive column; `""` is an ingest — every legacy row) and
count **separately** from the one-in-flight ingest rule: a multi-hour extraction
does not freeze the owner's uploads.

**Completion is two-phase**, exactly as for the ingest archive: the job completes
only when the engine reports the delta **delivered** (`output_state`), and only
then does the registry row record the version in `graph_archived_versions`
(additive lifecycle column, all four backends) — the flag a follow-up gates
eviction's graph drop on (#380: eviction may only destroy what exists somewhere
else). `upload_failed` fails the job `OUTPUT_STAGING_FAILED` with nothing
recorded (the triples were loaded; the leg is not archived). **Idempotent per
version**: a version whose leg exists answers 202 with `job_id: null` — "exists"
meaning the row says so, or the archived manifest says `graph: true` **and** the
triples file is `stat`ed present at the manifest's recorded size (then the row is
repaired too). The manifest alone is never trusted: the engine uploads a
Directory's listing in filename order, `manifest.json` before `triples.jsonl.gz`,
so an upload failing between the two — or an engine crash mid-upload, which
leaves `output_state: uploading` forever and the job failed by the delivery
timeout — leaves a manifest claiming a leg that was never delivered; that state
reads as *not extracted*, the next `POST` resubmits, and the extract tool
overwrites the stale entries. **One extraction per collection in flight**,
whoever the caller (admins included): two deltas post-staged onto one
`versions/<n>/` would interleave manifest and triples into an `ArchiveCorrupt`
archive, so a second `POST` for a collection with a `graph` job running is 429.

**An outage is not an empty graph.** `LLMKGExtractor.extract_chunk` raises
`ExtractionFailed` when the LLM *call* failed (a reply the model did give but that
parses to nothing is "no facts", as on the ingest path); the driver counts those
as `n_chunks_failed` (in `graph_extraction`) and refuses the run — exit **1**,
retryable, nothing written, no delta — when every attempted chunk failed or the
failed share exceeds `graph_extraction_max_failed_fraction` (default 0.5, the
workflow input `max_failed_fraction`). Delivering `graph: true` with zero triples
after an outage would be permanent under idempotency-per-version.

**Restore** replays the leg: `load_embeddings.py --replay` loads a version's
triples (scoped to the collection, never capped — it re-admits what was archived)
right after that version's chunks, when the worker's pipeline has a graph store
(#399 gives it one under `GRAPH_BACKEND=neo4j`). A version without a leg replays
exactly as before.

**Throughput is measured, not budgeted** (#355): the number that sizes
`graph_extraction_jobs_per_owner` is chunks/s against the real LLM endpoint over
a ~35k-chunk collection, recorded on #350 when the container run happens. The
hermetic perf test (`python/tests/perf/test_extract_graph_perf.py`) prints the driver's
rate over 100 chunks at concurrency 8 against a 10 ms fake LLM.

**Running it by hand** (cwltool, no engine): `RAGSTACK_FAKE_LLM=1` swaps a
deterministic fake for the endpoint; `graph_backend: memory` + an inline
`COLLECTIONS_JSON` registry make the load step hermetic —
`python/tests/integration/test_graph_extract_cwl.py` is the worked example.

---

## Restore: replaying an archive (#358)

A collection whose stores were evicted is `dormant` on the registry; the first
authenticated read or ingest (or `POST /v1/collections/{id}/restore`) submits
[`cwl/restore-collection.cwl`](../cwl/restore-collection.cwl) **as the user**
over the `ws://` `versions/<n>/` directories and answers **503 + `Retry-After`**
until it completes (`restoring`); a refused archive (sha256 / geometry /
`spec_hash` mismatch — loader exit 3, before any store is created) makes it
`lost` → 409 until the owner repairs the archive and restores explicitly.
A restore takes a slot against `max_collections` exactly as a create does (#381): the
`dormant → restoring` swap is `begin_restore` — count and swap in one atomic store
section — and at the bound the gate first evicts one least-recently-accessed active
collection whose archive is current, or answers 503 + `Retry-After` ("tenant at
capacity") with the row left `dormant`, so the physically-present count never exceeds
the bound across creates and restores.
`load_embeddings.py --replay DIR…` is the tool: verify every version, then per
version delete each document's prior chunks and stream the upserts (tombstones
delete by doc id), and load a version's graph leg after its chunks when one exists
and the worker has a graph store (#350). The API-side settings, all at the end of `config.py`:

| Setting | Default | Meaning |
|---|---|---|
| `collection_access_flush_seconds` | `60` | `last_accessed_at` is batched in-process and flushed in one registry write this often (and at shutdown) — never per request. |
| `collection_state_cache_seconds` | `5` | How long the resolution path memoizes a row's state; also the cross-process lag for a state change made elsewhere. |
| `collection_restore_retry_after` | `30` | `Retry-After` (seconds) on the 503 while `dormant`/`restoring`. |
| `collection_restore_timeout` | `3600` | A `restoring` row older than this with no live watcher in this process is presumed orphaned and reset to `dormant`; also the watcher's poll timeout. |
| `collection_restore_poll_interval` | `5` | Seconds between submission polls. |
| `collection_restore_cwl` | `""` | Absolute path to `restore-collection.cwl`; empty = the repo copy next to the package. |
| `collection_restore_workflow_name` | `ragstack-restore-collection` | Name the workflow is registered under. |
| `collection_restore_inputs_json` | `{}` | Extra static inputs for other worker-side knobs (e.g. `backpressure`). It may **not** set `qdrant_url` / `es_url`: the API resolves both per collection, honouring `QDRANT_COLLECTION_ROUTES` / `ES_COLLECTION_ROUTES` exactly as ingest does, and refuses to boot if the blob names either (#442). It cannot displace the record's identity (`collection_id`, `spec_hash`, `versions`), nor `registry` when `COLLECTION_REGISTRY_NAME` is set. Malformed JSON, or a non-object, refuses the boot. Worker group comes from `gowe_worker_group`. |

---

## Eviction: the active bound (#359)

`max_collections` bounds the collections whose stores are **physically present**, not
registered ones. That set is `PHYSICAL = {active, archiving, restoring}`
(`collection_store.py`): `archiving` holds its Qdrant/ES pair while the archive step
runs, and `restoring` is rebuilding one — both occupy a slot, and neither is
evictable, which is why the restore admission above takes a slot too. Only `active`
is a candidate for eviction. A `dormant` (or `lost`) collection costs nothing
physical and is not counted. When a create meets the bound, `ops/evict.py` chooses the
least-recently-accessed active collection whose archive is current
(`archive_pending=false`, `versions` non-empty) and makes it dormant: the registry row
is compare-and-swapped `active → dormant` **first** (readers get 503 + `Retry-After`
from that instant), then the two stores are dropped, best-effort per target — a
failed drop keeps the row `dormant` with the leftover named in its `state_reason`
for the store inventory (#299) to find, and nothing is dropped when the swap lost.
Never a victim: a collection with an in-flight ingest job (the job store stamps
`collection_id` on every job for this), one whose stores are the legacy shared
surface's (the settings-derived default, or a spec that **claims** its stores — evicting
it would destroy every tenant's legacy data), or one whose store another registry id
also serves. With no candidate the create is **507**, naming the per-reason counts.
`POST /v1/admin/collections/evict?need=k[&dry_run=true]` runs the same policy by hand.
`last_accessed_at` is the LRU key (batched writes — the tracker is flushed before
selection); a never-accessed collection falls back to its creation time.

**The graph leg is not dropped on eviction** — but not for want of a delete.
`GraphStore.delete_collection(tenant_id, collection)` exists (`protocols.py`;
Neo4j and memory backends), and `ops/evict.py`'s `drop_stores` plumbs it as a
third target, collection-wide like the other two, so the **purge** path
(`DELETE /v1/collections/{id}?purge=true`) does drop triples. Eviction does not,
because `api/eviction.py` deliberately passes `graph_store=None`: eviction may
only destroy what exists somewhere else, and the archive has no triples leg for a
version until the extract-graph step has run over it (`archive.py` writes
`"graph": false`; replay has no extractor), so an evicted graph could not be
restored. The argument is plumbed and unit-tested for when per-version triples
archiving is complete (#350/#380); until then an evicted collection's triples
stay in place, and every read of them stays collection-scoped.

`MAX_COLLECTIONS` is set per tenant from the tightest of three measured ceilings at
60 % (memory mappings vs `vm.max_map_count`, threads vs the process limit, resident
RAM) over ten loaded collections — measured value: see
`docs/runbooks/active-collection-bound.md`.

## Duplicate guard: work identity (#747)

The same paper reached a collection six times on dev (`openchia`: two uploads of
the publisher PDF, two copies whose DOI carried PNAS's `/-/` supplement-link tail, a
Europe PMC rendering, one more), and the copies took six of the top 21 BM25 slots
(#754). A document's id is keyed on its path, so a re-upload, a second rendering or
a Workspace file ingested twice by reference is a NEW document. The guard keys on the
**work** instead: the normalised DOI, PMCID or PMID (`ingestion/work_identity.py`).

**Policy** (`Settings.duplicate_policy`, env `DUPLICATE_POLICY`, default `refuse` —
owner decision D1; a request may send `duplicate_policy: "refuse" | "allow"`):

| Policy | A copy of an already-indexed work |
|---|---|
| `refuse` | not ingested — a 409 at admission when its file name carries the id, else a failed item `duplicate_work: key=<kind>:<value> existing_doc_id=<id> (…)` |
| `allow` | ingested; every chunk carries `duplicate_of=<existing doc_id>` (a declared field) |
| `off` | no lookup, no id filling — the pre-#747 behaviour |

A supplement carrying the article's DOI is the same work (D3). A re-ingest of the
same source path (same doc id) is a replace, never a duplicate. The lookup scope is
resolved once per request with `api/scope.py::count_scope`: own tenant + `public`,
widened by the owner tenant of a collection the caller reaches through a share — the
writer-tenants a query of that collection would return to this caller, so only
documents the caller can already read are ever named. (The worker, which has no ACL
store, uses `readable_tenants(tenant)`.) A lookup that fails (ES down) logs a WARNING
and admits: the guard is corpus hygiene, not isolation. An index whose `metadata.doi`
or `metadata.pmcid` is mapped `text` does not fail — the term queries match nothing —
so the first lookup per index logs a one-time WARNING naming the field.

**Two checks.** (1) **Admission**, best-effort, in `api/routers/documents.py`
`_precheck_duplicate`: only the file NAME is read — a `PMC` token of at least five
digits (`report-PMC2020.pdf` is a year, not an id), or a DOI by the configured
publisher profile's filename rule on a **`.pdf`** name only (on `.txt`/`.md` the
ASM rule turns `fig.1.txt` into `10.1128/fig.1.txt`) — before a job exists, a version
is reserved or a byte is written. Two files of ONE request that share a key are also
a 409. The 409 `detail` is an object: `{error: "duplicate_work", key,
existing_doc_id, collection, message}` (`existing_doc_id` is null for the
two-files-in-one-request case). (2) **Authoritative**, in
`IngestionPipeline.prepare_documents`, after the loader and the DOI enricher and
before the first chunk: missing ids are filled from a labelled header (`PMCID:` /
`PMID:` / `DOI:`, line-wrap tolerant — the Europe PMC header) and a `PMC…` file
name, then ONE `TextIndex.find_documents_by_key` per batch. A `.pdf` name's DOI is
used as a lookup key only (when the metadata has no DOI), never written before
enrichment, so it cannot pre-empt the enricher's text scan. One `DuplicateCheck` per
job carries the scope and a shared `seen` map, so a second copy inside the same
request is refused against the first even when every item is prepared before any
is indexed (the chunk-cap sizing pass). Per path:

| Path | Where | Refused document |
|---|---|---|
| API, local | `ShardedIngestor.ingest_manifest` → `prepare_source` | the item fails with the refusal (`DuplicateWork.job_error`); a 1-file job is `failed` |
| API, gowe | the pre-check in the API; the worker check only when the registered workflow declares the `duplicate_policy` input (not yet — see below) | the receipt row carries the refusal; the batch completes (exit 0) |
| operator `ingest_shard.py` | `run_shard(duplicate_policy=…)`, `--duplicate-policy`, default `off` (D10) | as gowe |
| `ingest_jsonl.py`, `load_embeddings.py`, replay | **not guarded** | — |

**GoWe path until the tools-image repin (ADR-0010).** The pinned tools image's
`ingest_shard.py` predates `--duplicate-policy` (argparse would exit 2 on it), and
under ADR-0010 the CWL is what declares which image a workflow runs. So
`cwl/pdf-ingest-scatter.cwl` does **not** declare a `duplicate_policy` input yet,
and `_gowe_inputs` sends it only when the registered workflow declares it
(`tool_image.declared_workflow_inputs`, the `provenance_inputs` precedent). Until
the repin PR adds the input (nullable, no default) with the image that carries the
flag, **the GoWe path is guarded only by the admission check on file names**: a
`PMC…`-named or ASM-named PDF is refused; a `sha-*` or other id-less name is not.

**DOI normalisation (D8).** `doi_metadata.normalize_doi` cuts a trailing `/-/…`,
`/-/`, `/-` or `/`. That fixes the text scan too: PNAS's footer link
`…/doi:10.1073/pnas.2018995118/-/DCSupplemental` no longer out-votes the article DOI
and 404s at Crossref. Existing indexes keep their malformed values until re-ingest;
the lookup also matches the prefix `<doi>/-`.

**The backlog.** `python scripts/duplicate_report.py --es-url … --index 'ragstack_lib_*'`
(read-only, `ragstack/ops/duplicates.py`) groups the documents already indexed that
share any key, filling missing ids from file names, and counts the documents with no
id at all. Which copy to keep is the owner's call (`DELETE /v1/documents/{id}`).

**Known limits.**

- **Concurrent jobs race.** Two jobs (two uploads, two Workspace references)
  ingesting the same new work at the same time can both pass: each looks up before
  either has indexed. Within one job the shared `seen` map closes this (no `await`
  between check and set); across jobs it would need a cross-process claim, which
  step 1 does not add. `scripts/duplicate_report.py` finds what slips through.
- **No cross-key bridging.** A PMCID-only copy does not match a DOI-only one until
  enrichment fills both.
- **Errata and corrections.** A correction whose header `DOI:` names the article it
  corrects is treated as that article and refused under `refuse`. The
  edition/child model is R1's; until then, `duplicate_policy=allow`.
- **Reason visibility (#742).** `GET /v1/ingest/{job_id}` shows `failed: 1` without
  the reason; the item error is on the job store and in the log.

## Chunk cap: the per-collection bound (#291)

`max_chunks_per_collection` (default **50,000**: 1,000 documents × the measured ~34 chunks
per article, plus headroom; per user 5 × 50k = 250k chunks ≈ 4 GB of 4096-d vectors, so a
tenant is bounded by `max_collections` long before bytes) bounds the chunks ONE
**user-created** collection may hold. User-created is derived, not stored: an active owner
row whose owner is not an admin (`api/access.py::is_user_created` — not the backfill owner,
not in `ADMIN_SUBJECTS`, not an admin API key's tenant, no stored admin role). Curated
corpora — the legacy shared surface, backfilled or admin-created collections — are exempt
unless the registry entry sets an explicit override: `CollectionSpec.max_chunks` (`null` =
derive, `0` = exempt, `N` = cap at N), settable on the registry only (a SQL `UPDATE
collections SET max_chunks = …` or the key on the JSON entry; there is no PATCH route). The
JSON registry file is unchanged until an override is actually set.

Enforced **once per ingest job, before the first write**: one live `VectorStore.count()`
(unfiltered — the collection is the unit), never a per-chunk store call, never a counter (a
`DELETE /v1/documents` frees budget by construction). `live + incoming > cap` refuses the
**whole job** — nothing is written, not the part that would have fit — with the job error
label `chunk_cap_exceeded` and, on every item / receipt, the formatted refusal
`chunk_cap_exceeded: live=L incoming=I cap=C would_fit=W`. The poll response
(`GET /v1/ingest/{job_id}`) keeps its shape: `failed`, all items `failed`; the label is on
the job row (`GET /v1/jobs`). Per path:

| Path | Where | `incoming` |
|---|---|---|
| API, local (`POST /v1/ingest`, `/v1/ingest/upload`) | `ShardedIngestor.ingest_manifest` — the manifest is the job: every remaining item is loaded + chunked (text only, no GPU, no store), one count, then the admitted job embeds and indexes the very chunks it was sized from (`IngestionPipeline.ingest_prepared`) — nothing is loaded twice | post-chunk, pre-quarantine (a conservative overcount) |
| API, gowe | the API derives the cap per job and passes it as the workflow input `max_chunks` → `ingest_shard --max-chunks`; each scattered task counts once and refuses its own shard (`run_shard`); the API lifts the receipt's label onto the job | post-embed, exact — per task, so concurrent tasks may collectively overshoot by the other tasks' shards |
| bulk (`scripts/load_embeddings.py`) | the invocation is the job: the files' header counts are summed, one count before the first file is read; refused = exit 1. The cap is `--max-chunks N` (default 0 = off), or the registry entry's explicit override, which wins (`0` = exempt). Nothing is derived from the worker's settings (#849). Every summary, refused or not, records `chunk_cap: {effective, source}` (`source`: `input` / `registry_override` / `none`), and so does the manifest the load writes (`limits.chunk_cap`); a refusal adds `live`/`incoming`/`cap`/`would_fit` | the files' header `count`s |
| operator `ingest_shard.py` (path C, `ingest-bulk.cwl`) | the `max_chunks` workflow input (default `0` = unlimited) → `ingest_shard --max-chunks`; a refusal exits 4 (`permanentFailCodes`) | post-embed, per shard |
| operator `jats-ingest.cwl` / `load-embeddings.cwl` | the `max_chunks` workflow input (default `0`) → `load_embeddings --max-chunks` (the bulk row above) | the files' header `count`s |
| `ingest_jsonl.py` (path D), `ingest_chunks.py` | **not capped** | — |
| replay (`--replay`, restore) | **never capped** — it restores what was already admitted | — |

**The rule (#849): a workflow carries no policy of its own.** A limit a workflow step
acts on is an input with a `0`/off default, never a deployment default the tool reads from
the worker's environment. Who is capped, and at what, is decided by whoever submits the
workflow: the API for user jobs (it derives the cap above and passes `max_chunks`), the
operator for bulk jobs. The registry entry's explicit override is per-collection data the
tool already resolves, so it still applies. A pin test
(`tests/unit/test_cwl_scripts_read_no_policy.py`) checks that no script a CWL runs, nor any
module it imports, reads `settings.max_chunks_per_collection` or
`settings.graph_max_triples_per_collection`. A second pin
(`tests/unit/test_cwl_limits_are_inputs.py`) walks every `cwl/*.cwl`: each `--max-chunks`,
`--max-triples` and glossary-step limit binding is sourced from a top-level input of the
same name with a `0` (or null) default, and none is hardcoded in `arguments`. Since
v1.6.21 every chunk-loading workflow declares `max_chunks`; when the registered text
declares it, the API sends it on every submission, `0` included.

A byte-identical re-ingest at the cap is refused too (delete-prior would net to zero, but
`incoming` is what the job would write): the conservative reading of "refuse the whole
batch". `max_chunks_per_collection=0` disables the default deployment-wide (overrides still
apply). The value is exposed by `GET /v1/config`.

---

## Symbol glossary from the glossary step (#847 G2b)

Since v1.6.21 every shard workflow runs `glossary_step.py` (`cwl/glossary-step.cwl`,
inlined) once per shard and renders each chunk's `symbol_glossary` field **from its
file**, so the glossary is a recorded artifact rather than a value recomputed inside the
ingest. Design and file format: [plans/symbol-glossary-file.md](plans/symbol-glossary-file.md).

| Workflow | Where the step runs | Who renders from the file | Archived |
|---|---|---|---|
| `pdf-ingest-scatter.cwl` (API uploads) | per batch, between `extract` and `ingest` | `ingest_shard --glossary-file` (dotproduct with the batch; exit 6 on a mismatched file) | `pack` merges the per-batch files into the version's `glossary.jsonl` (manifest role `glossary`) |
| `ingest-bulk.cwl` | per shard, before `ingest_shard` | `ingest_shard --glossary-file` | no archive on this plane |
| `jats-ingest.cwl` | per extracted shard, in parallel with `embed`; `merge_glossary` gathers | `load_embeddings --glossary-file` (exit 2 on a mismatch) | output `glossary_file` |
| `embed-bulk.cwl` → `load-embeddings.cwl` | per shard, in parallel with `embed_shard`; `merge_glossary` gathers | `load_embeddings --glossary-file` when the operator hands `embed-bulk`'s `glossary_file` output to `load-embeddings`' optional `glossary_file` input | output `glossary_file` |

`glossary_llm` (`"off"` default) switches the model half. Off, the step is rules-only and
offline, and chunks are stamped `rules/3@file/1` (the visible stamp change of this
release). On, the step calls an OpenAI-compatible endpoint, bounded by the
`glossary_llm_*` inputs (all `0`/null by default; required with `on`), and a document
whose call fails gets the rules glossary with `degraded: <reason>` — the task never fails
for it. The API sends `glossary_llm: "on"` when `SYMBOL_GLOSSARY_EXTRACTION=llm` on a
`gowe` backend, with `SYMBOL_GLOSSARY_LLM_ENDPOINT` / `_MODEL` / `_API_KEY_ENV` (a variable
**name**; the worker's `--secret-file` holds the key) and the limits from
`SYMBOL_GLOSSARY_LLM_INPUTS_JSON` over `glossary_inputs.GLOSSARY_LLM_DEFAULTS`; the boot
check refuses settings the registered text cannot run. In ragstack-ctl,
`SYMBOL_GLOSSARY_LLM_ENDPOINT` and `SYMBOL_GLOSSARY_LLM_API_KEY_ENV` are executable-surface
(CLI-only): the second chooses WHICH worker secret is sent as the model's bearer, so an
HTTP caller may not redirect it, and its value must be a variable name
(`^[A-Za-z_][A-Za-z0-9_]*$`); `_MODEL` and `_INPUTS_JSON` are public, with value rules that
mirror the API's boot check. `symbol_glossary` is then sent
as `rules` (under `off` `ingest_shard` ignores the file). On `INGEST_BACKEND=local`,
`llm` reads as `rules` with one startup WARNING: the model step exists only as a workflow
step. A job whose documents degraded logs one WARNING naming the endpoint (host:port) and
the reasons, and lists them in the job's `warnings`.

**Known limitation (bulk plane).** On `jats-ingest.cwl` and `embed-bulk.cwl` +
`load-embeddings.cwl`, `symbol_glossary` governs only `embed_shard`'s in-process pass,
which the load then overrides from the file: `symbol_glossary="off"` does **not** suppress
the field at load (`load_embeddings` has no such switch, and the CWL cannot make the file
binding conditional without a JS `valueFrom`, unverified on GoWe). "No glossary at all" on
the bulk plane is a follow-up. Uploads and `ingest-bulk.cwl` honour `off`: the step still
runs and the file is still archived, but no chunk carries the field.

Shard basenames must be distinct on every plane: per-task outputs are named
`<nameroot>.receipt.json` / `.glossary.jsonl` because GoWe stages a gathered `File[]` flat
by basename (#852).

---

## Known gaps

What does **not** work today, or works differently from what you might assume:

- **Path B: the worker ignores boilerplate settings (#635).** GoWe workers always run
  boilerplate in `flag` mode. `BOILERPLATE_DROP`, `BOILERPLATE_DETECTION_ENABLED` and
  `BOILERPLATE_CONFIG_JSON` affect only path A.
- **Path B: a collection with no recorded `chunk_method` is chunked by the CWL
  default.** `_gowe_inputs` sends the method, size and overlap only when the registry
  entry records them. Without them `pdf-ingest-scatter.cwl` uses `fixed_token`/256/32,
  whatever the API's own default is, and nothing records which method won (#609,
  open). Collections created through `POST /v1/collections` always record their
  method. Hand-registered or CLI-registered entries may not.
- **Path B ingests files from the Workspace only.** A server-side path is a 400 there.
  OCR for scanned PDFs does not exist. They are counted per job under the constant `NO_TEXT_ERROR` on both API
  paths, which is the data the OCR decision (#202) needs.
- **JATS XML (`.xml`, `.nxml`) on the API paths (#828 PR 5a).**
  - Path A loads `.xml` and `.nxml` (the PMC OA bulk suffix) in process (`JatsLoader`). Path B's extract step loads it
    through the same registry, but only once the tools image carrying that change is
    repinned (ADR-0010: the server and the tools image ship separately). Between the
    server release and the repin, path A ingests an `.xml` while path B records the
    item as `no loader for .xml`.
  - A directory ingest now enqueues `.xml` and `.nxml` files. A `<pmc-articleset>`
    holding exactly one `<article>` (what NCBI `efetch db=pmc` returns) is that
    article, on every path; one holding none or several is refused. A well-formed XML
    file that is not a JATS article (its document element is not `<article>`, as for
    an XHTML page, or it has no abstract or body prose and no table or figure) becomes
    a failed item with the constant error `no JATS article content (not a JATS
    article?)` (`NO_JATS_CONTENT_ERROR`); one that does not parse fails with the
    constant `could not parse JATS XML` (`JATS_PARSE_ERROR`; the server log line names
    the file and carries the `jats_parse_error` label).
  - Document ids derive from one record key, by one rule on every path
    (`jats.record_key`): (1) a file whose name up to the first `.` is a PMC id keys
    on that stem, literally (`PMC1.xml`, `PMC1.nxml`, `PMC1.v2.xml` → `PMC1`;
    `pmc4242.xml` → `pmc4242`), records `PMC1`, `PMC1#table-1`, …, as path C has
    always keyed them; (2) else the article's own first `<article-id
    pub-id-type="pmc">`, normalised (`PMC<digits>`); (3) else the file's resolved
    path — the key a PDF at that path gets (`/corpus/paper.xml`,
    `/corpus/paper.xml#table-1`). The key is read from the resolved path, so a
    symlink keys on its target.
  - Two files share ids only when they name one PMC id — the same work, so the
    second replaces the first, as a re-ingest should — or are one file. Two
    different works named `paper.xml` (in two directories, or two uploads) are
    different documents; the duplicate guard decides on their DOIs as for any
    other file.
  - A path-keyed (step 3) file's ids follow its path, exactly as a PDF's do: a
    moved file, a re-upload (each upload is staged under a new job directory) and a
    GoWe run (the input is staged under a fresh path) all mint new ids. Whether the
    second copy is then refused depends on the path's duplicate policy: on A
    (`DUPLICATE_POLICY`, default `refuse`) the guard refuses it on its DOI/PMID; on
    B only once the registered workflow declares `duplicate_policy`; on C **nothing
    refuses it by default** (next bullet). Name a file for its PMC id, or give the
    article a `pmc` article-id, for ids that survive.
  - **Path C and a non-PMC corpus: a re-run indexes a second copy.** cwltool stages
    the `corpus` Directory under a fresh `/…/stg<uuid>/` on every run, so a file with
    no PMC id in its name, no `pmc` article-id and no `pmcid` on its shard line is
    keyed (step 3) on a path that changes per run: new doc ids every time, and
    delete-prior matches nothing. `cwl/jats-ingest.cwl` (`jats_extract` →
    `embed_shard` → `load_embeddings`) runs no duplicate guard at all, and
    `ingest_shard.py`'s `--duplicate-policy` defaults to `off`. The OA harvest is not
    affected (`plan_shards.py` writes a `pmcid` on every line). For a custom corpus,
    give each shard line a `pmcid` (a manifest/`plan_shards.py` id). Loading the
    shards with `ingest_shard.py --duplicate-policy refuse` instead is not a real
    remedy: it refuses on DOI only, and its bare `JsonlLoader()` drops the JATS
    passthrough keys (`content_type`, `pmcid`, …; see below).
  - A re-ingest that produces fewer or different unit ids leaves the old ones
    indexed: a revised article that drops a table keeps its old `PMC1#table-3`, and a
    table split as `PMC1#table-1-part-N` on path C keeps those records when it is
    re-ingested in process as one `PMC1#table-1` (#976).
  - In process, oversized tables are split by a character budget only. `jats_extract.py`
    (path C) defaults to a tokenizer budget, so a dense table can be one unit on A and
    several `PMC1#table-1-part-N` units on C. Tables under both budgets are identical.
  - After the repin, the GoWe receipt rows for a JATS file are keyed by record
    (`PMC1`, `PMC1#table-1`, …), not by the staged file name, so a batched GoWe
    submission will report no receipt entry for its `.xml` items (#974).
  - Path B's ingest step loads the extract shard with a bare `JsonlLoader()`: the
    JATS passthrough keys (`content_type`, `pmcid`, `journal`, …) are dropped there
    until the workflow passes `--metadata-passthrough` (#833 item 4).
- **Provenance is null until a release is stamped (#668).** See
  [What happens to a document](#what-happens-to-a-document).
- **Path C archives are not registry versions.** `pdf-ingest.cwl` packs an archive,
  but only the API's path B records a version on the registry row. So restore cannot
  replay an operator-built collection, and eviction will not pick it (no current
  archive).
- **`ingest_jsonl.py` is retired on paper only.** ADR-0006 (Proposed) retires it, but
  the script carries no deprecation notice. It does not use the shared pipeline. It
  does no DOI lookup and has no chunk cap. Its `--qdrant-url` / `--es-url` no longer
  default to localhost (production on `coconut`); they are required per leg (#454).
- **Eval harnesses still mint unclaimed stores.** `scripts/eval/*` call
  `ensure_collection()` with a name of their own choosing (`chunkcmp_*`,
  `oa_smoke_*`). They are deliberately throwaway, so forcing each comparison arm
  through a registry entry is the wrong shape. What they need is an explicit
  *ephemeral* convention that the store inventory can recognise. Until that exists
  they remain the last source of stores no registry claims. The store inventory
  (#293) reports such stores but does not reclaim them.
