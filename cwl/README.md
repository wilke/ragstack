# CWL workflows (ADR-0001 offline plane)

> Integration reference + performance evaluation: [`docs/gowe-integration.md`](../docs/gowe-integration.md).


Scaffold for the **offline / throughput plane** of [ADR-0001](../docs/adr/0001-execution-topology.md):
bulk ingestion and the eval/benchmark harnesses expressed as CWL DAGs, executed by
[GoWe](../../GoWe) (or any CWL v1.2 runner). Covers **step 1** (the eval harness —
the lowest-risk entry point) and **step 2** (bulk ingest — the atomic per-shard
tool + receipts).

## What's here

| File | Role |
|---|---|
| `eval-scifact-chunking.cwl` | **Step 1.** Scatter/gather: ingest+score each chunking config independently, then aggregate the stats. |
| `eval-scifact-chunking.inputs.yml` | Example inputs (the configs to compare + the embedding key). |
| `ingest-bulk.cwl` | **Step 2 (coupled).** Scatter/gather: ingest each JSONL shard independently → receipt, then merge receipts into a run summary. Chunk→embed→upsert inline. |
| `ingest-bulk.inputs.yml` | Example inputs (shard files + collection + embedding endpoints). |
| `embed-bulk.cwl` | **Step 2 (decoupled embed half, #141).** Scatter `embed_shard` → one JSONL **embedding file** per shard (no store contact), gather receipts. |
| `load-embeddings.cwl` | **Step 2 (decoupled load half, #141).** Single task: upsert the embedding files into Qdrant/ES (`index_chunks`), where backpressure will live. |
| `embed-bulk.inputs.yml` / `load-embeddings.inputs.yml` | Example inputs for the two halves. |
| `pdf-extract.cwl` | **PDF plane (#202/#203).** Run `pdf_extract.py` over the staged files → one `{text,path,metadata}` JSONL shard (+ a skipped-files report). Despite the name, every file is dispatched by suffix through the in-process loader map (#828): `.pdf` → `PdfLoader` (PyMuPDF; a non-PDF under `.pdf` is refused), `.md`/`.txt` → `TextFileLoader` (verbatim, as in-process); any other suffix → `no loader for <suffix>`, `.jsonl` → `JSONL_UNSUPPORTED_ERROR`. |
| `pdf-ingest.cwl` | **PDF plane (#202/#203).** Workflow chaining `pdf-extract` → `embed_shard` → `load_embeddings` — a directory of PDFs straight into Qdrant/ES. |
| `pdf-ingest.inputs.yml` | Example inputs (PDFs + collection + embedding endpoints). |
| `pdf-ingest-scatter.cwl` | **PDF plane, scatter-per-BATCH (#203 Option B; `batch_size: 1` is Option A).** The workflow groups `pdfs` into batches of `batch_size` (default 20, an ExpressionTool step) and scatters: one batch → one extract task → one `ingest_shard` task → **one receipt with a row per document**, then packs into the versioned archive — the workflow's **only** output, whose `receipt.json` array the API maps back per document. A scanned PDF fails alone; a task fails only when every document of its batch failed. The PDF workflow the API drives under `INGEST_BACKEND=gowe` (below). |
| `pdf-ingest-scatter.inputs.yml` | Example inputs (3 PDFs + a `demo_*` throwaway collection). |
| `glossary-step.cwl` | **Symbol glossary step (#847 G2b).** One JSONL shard → `<nameroot>.glossary.jsonl` (`ragstack.glossary_file/1`: rules + optional LLM entries, merged glossary, drops by reason, provenance, `degraded`) + `<nameroot>.glossary-summary.json`. Inlined as the `glossary` step of `pdf-ingest-scatter`, `ingest-bulk`, `jats-ingest` and `embed-bulk` (keep in sync). `glossary_llm: "off"` (default) = rules only, offline; `"on"` asks an OpenAI-compatible endpoint, bounded by the `glossary_llm_*` inputs (0/null defaults; required with `on`, or exit 2), degrading per document, never failing for a model error. Exit 2 = config refusal, 3 = unreadable shard (both permanent). The key comes from the variable `glossary_llm_api_key_env` names (worker `--secret-file`), never an input. |
| `archive-collection.cwl` | **Archive step (#357, phase 2 of #353).** Pack the embed stage's embedding file(s) + the load receipt(s) into one `Directory` named by the version number (`manifest.json`, `chunks.jsonl.gz`, `vectors.f32`, `receipt.json` — the `ragstack-archive/1` format, [`docs/ingest-paths.md`](../docs/ingest-paths.md#archive-format)). Inlined as the last step of both `pdf-ingest*.cwl`, whose `archive: Directory` workflow output GoWe post-stages to `<output_destination>/<version>/`. |
| `restore-collection.cwl` | **Restore workflow (#358, phase 2 of #353).** Single task: `load_embeddings.py --replay` over the collection's archive `versions/<n>/` directories, submitted by the API **as the user** with `ws://` `Directory[]` inputs the engine pre-stages with the submitter's token (no task sees it). Every version is verified — sha256s, vectors geometry, and `manifest.spec_hash == spec_hash` (the registry row's) — **before any write**; a failure exits 3 with an `ArchiveCorrupt:`/`SpecMismatch:` line and the API marks the collection `lost`. Then, in order: chunk versions replace their documents and upsert both legs (deterministic ids — a re-run converges), tombstone versions delete by doc id. The physical stores come from the registry entry named by `collection_id` (#263). |
| `archive-tombstone.cwl` | **Delete version (#357).** Same tool in tombstone mode: a list of removed doc ids → a `Directory` named by the version holding only `manifest.json` + `tombstone.json`. |
| `extract-graph.cwl` | **Graph leg, the tool (#350, phase 6 of #201).** One archived chunk version (`ws://` `versions/<n>`, pre-staged by the engine) → `LLMKGExtractor` over its `chunks.jsonl.gz` (`concurrency` LLM calls in flight; the #347 stamps) → a **delta** `Directory` named by the version holding only the rewritten `manifest.json` (`graph: true`, the `triples` role) + `triples.jsonl.gz`. Exit 3 = archive refused, 4 = the version alone exceeds `max_triples` (both permanent). The LLM key comes from the worker's `OPENAI_API_KEY`, never an input. |
| `graph-extract.cwl` | **Graph leg, the workflow (#350).** `extract` (inlined above) → `load` (`load_graph.py`: verifies the leg, resolves the physical collection from the registry entry, ONE live count against `max_triples`, refuses whole at exit 4, else batched `add_triples` stamped with the collection) → the delta Directory as the **only** output. Submitted by the API **as the user** (`POST /v1/collections/{id}/graph`) with `output_destination` = the owner's `versions/` folder, onto which GoWe post-stages the delta by basename with overwrite — the one intended overwrite of an archived file; a `load` refusal fails the submission and nothing is delivered. Neo4j credentials from the worker's env (`NEO4J_USER`/`NEO4J_PASSWORD`); only the bolt URI is an input. |
| `jats-ingest.cwl` | **JATS/OA plane (#301).** Hash-fanned PubMed-Central harvest → stores: scatter(`jats_extract` → `embed_shard`) chained per shard (no extract/embed barrier), then one gathered load. Shards come from `plan_shards.py` outside the workflow; the load step takes a **registry `collection_id` + the sqlite registry itself** (#263) — nothing in the DAG names a physical store. One chunk config (fixed_token 512/64) covers prose *and* the pre-capped table/figure units, so there is no second whole-doc pass and no ADR-0002 spec conflict. |
| `jats-ingest.inputs.yml` | Example inputs (dev tenant: `oa-dev` collection, `:24041`/`:24043` stores). |
| [`reports/oa-ingest-run.md`](../reports/oa-ingest-run.md) | **Run record** for the production open-access build: provenance, the exact reproduce commands, measured rates, and the six incidents (unindexed `doc_id`, single-endpoint embedding, GoWe scatter serialization, CWD-dependent doc ids, transient-LDAP batch failure, timeout-retry). Read before the next large ingest. |
| `../python/scripts/gowe_batch_ingest.py` | **JATS/OA batch driver.** Runs a whole shard plan through `jats-ingest.cwl` in bounded batches: submit → poll → verify against the stores (legs must agree; failed shards fatal; zero delta accepted as idempotent re-run) → delete that batch's staged `*.emb.jsonl` → append a resumable ledger. Batching is what pipelines batch N's load behind batch N+1's embed and caps intermediate disk (~50 GB/64-shard batch vs ~1.6 TB all-at-once). |

### Containerized runtime (#135)

Every step now runs inside the **tools image** (`apptainer/ragstack-tools.def`
→ `apptainer/images/ragstack-tools-<version>-b<N>.sif`, built by
`apptainer/build-tools-image.sh`; parallel `apptainer/Dockerfile` for Docker
hosts; see `apptainer/README.md` for version vs build, labels and the receipt)
via `DockerRequirement` (both `dockerPull:` **and** `dockerImageId:` — see the
gotcha below). On `main` the CWL still names the image by the bare
`ragstack-worker.sif`, which each worker's `--image-dir` symlink resolves; a
release stamps the versioned name into both — the digest is never written into
the CWL; it lives in the receipt beside the image and in the image's labels —
and commits the image's receipt beside
the CWL as `cwl/tool-image.receipt.json` (ADR-0010; `--check` refuses a stale
one). **Provenance** (decision 8, #655 step 2): the API-registered workflows
(`pdf-ingest-scatter`, `graph-extract`, `restore-collection`) declare three
optional inputs — `workflow_id`, `tool_image`, `tool_image_digest` — that the
API seeds *between registration and submission* (the `wf_` id exists only
then; the digest comes from the committed receipt) and the pack / ingest /
extract / replay tools RECORD together with their own image's
`/opt/ragstack/RELEASE` as `manifest.provenance`, the receipt's `provenance`,
`graph_extraction.provenance` and the load summary's `provenance`. **On an
unstamped tree the API seeds no provenance inputs** — the stamp is the
declaration that the named image supports the workflow (decision 4), and the
builds `ragstack-worker.sif` resolves to today predate the tools' flags — so
the inputs stay null, the flags are omitted (GoWe skips null inputs before any
prefix) and the records carry only the image's own `RELEASE` identity (null
outside a RELEASE-bearing image). Provenance begins with the first stamped
release. Nothing verifies the fields here; the identity check is step 4. The
`ragstack` package + its CPU-only deps (qdrant-client / httpx / elasticsearch<9 /
the HF tokenizer — **no torch**) come from the pinned image, and the scripts live
at `/opt/ragstack/scripts`. This **replaces the old
`InitialWorkDirRequirement: {pkgdir: ../python}` + PYTHONPATH staging** (delivering
path B below), which only worked next to a checkout and needed a ragstack-provisioned
host env.

Build + run:

```bash
apptainer/build-tools-image.sh          # derives the version, labels, verifies, writes the receipt
# (hosts without --fakeroot: apptainer/build-tools-image.sh --sandbox)
# cwltool: --singularity resolves the SIF by filename from CWL_SINGULARITY_CACHE
# — the file named by dockerImageId, so on an unstamped checkout symlink
# ragstack-worker.sif -> ragstack-tools-<version>-b<N>.sif in that directory.
# APPTAINER_BIND/HF_HOME bind the tokenizer cache; steps reach the fleet via NetworkAccess.
CWL_SINGULARITY_CACHE=apptainer/images APPTAINER_BIND=/rag/cache HF_HOME=/rag/cache \
  cwltool --singularity cwl/pdf-ingest.cwl cwl/pdf-ingest.inputs.yml
```

The SIF is a build artifact (gitignored); the `.def`/`Dockerfile` are the source
of truth. cwltool does **not** expand `$(inputs...)` expressions inside
`DockerRequirement`, so the image is referenced by a bare filename (portable, not a
host path) rather than a CWL input; GoWe overrides it with a
`gowe:Execution.docker_image` hint.

Note the build uses the **sandbox route** (two `apptainer build` calls above)
because `--fakeroot` is not available to unprivileged users on the dev/deploy
hosts — building the SIF directly from the `.def` fails without it.

#### Post-build checks

After every rebuild, run these against the new SIF before trusting it:

```bash
apptainer exec apptainer/images/ragstack-tools-<version>-b<N>.sif \
    python -c "import ragstack, fitz, qdrant_client, elasticsearch, transformers, nltk; print('ok')"
# The sentence segmenter the image will actually run (#815): without nltk,
# sentence_spans() silently falls back to the regex splitter, which is not the
# segmentation the study, the regression goldens or any dev environment measured.
# `import nltk` alone is not the check -- assert the backend the code chose.
apptainer exec apptainer/images/ragstack-tools-<version>-b<N>.sif \
    python -c "from ragstack.ingestion.chunkers import segmenter_version as s; assert s() == 'punkt-abbrev-v1', s()"
apptainer exec apptainer/images/ragstack-tools-<version>-b<N>.sif \
    python /opt/ragstack/scripts/load_graph.py --help
apptainer exec apptainer/images/ragstack-tools-<version>-b<N>.sif \
    python /opt/ragstack/scripts/extract_graph.py --help
# Mandatory, in addition to --help: --help never constructs Neo4jGraphStore,
# so it does not exercise the `neo4j` driver import at all. `load_graph.py`
# (the "load" leg) and load_embeddings.py's graph replay path both construct
# Neo4jGraphStore and, without the graph extra installed, die with a bare
# ModuleNotFoundError the moment they actually run (#404) -- extract_graph.py
# (the "extract" leg) does NOT need the driver, it only writes the extraction
# delta, but the check below is cheap enough to run unconditionally anyway.
apptainer exec apptainer/images/ragstack-tools-<version>-b<N>.sif python -c "import neo4j"
# The markdown extra (#828): the structure-marker backends need markdown-it-py
# and mdit-py-plugins. Assert the import AND that every registered backend loads.
apptainer exec apptainer/images/ragstack-tools-<version>-b<N>.sif \
    python -c "import markdown_it, mdit_py_plugins"
apptainer exec apptainer/images/ragstack-tools-<version>-b<N>.sif \
    python -c "from ragstack.ingestion.structure import require_structure_backends; require_structure_backends()"
```

`--help` alone is not a runnable check for `load_graph.py` -- it never
constructs `Neo4jGraphStore`, so treat the `import neo4j` line above as
required, not optional, for any worker image `load_graph.py` (or
`load_embeddings.py` with graph replay enabled) is expected to run in.

#### Declare **both** `dockerPull` and `dockerImageId`

Every `DockerRequirement` here carries the same bare filename under **two** keys:

```yaml
DockerRequirement:
  dockerPull: ragstack-worker.sif      # GoWe reads only this
  dockerImageId: ragstack-worker.sif   # cwltool --singularity needs this
```

Neither runner falls back to the other key, and each ignores the one the other
needs:

- **GoWe** (`internal/parser/parser.go`) reads *only* `dockerPull`. With just
  `dockerImageId` the workflow registers fine but every container step dies at
  execution with `execute: Apptainer execution requested but no docker image
  specified`. Found by a real submission of `pdf-ingest.cwl`: identical workflow,
  FAILED before, COMPLETED after adding `dockerPull`. GoWe keeps the bare name as
  a local image only because it ends in `.sif` (`resolveApptainerImage`); anything
  else is turned into `docker://<name>` — so don't drop the extension.
- **cwltool `--singularity`** treats a lone `dockerPull` as a *registry* reference.
  It looks for `<value>.sif` / `<value>.img` — i.e. `ragstack-worker.sif.sif` —
  and, not finding it, runs `singularity pull docker://ragstack-worker.sif`, which
  fails with `requested access to the resource is denied`. Only `dockerImageId`
  matches the bare filename found under `$CWL_SINGULARITY_CACHE`.

With both keys present cwltool takes the `dockerImageId` branch (verified: the
image is used from the cache, no pull attempted) and GoWe takes `dockerPull`.
Keep them in sync when the image name changes.

### Running these on a real GoWe engine — operational gotchas

Findings from an end-to-end `pdf-ingest.cwl` submission against the live engine.
These describe **the current deployment**, not permanent properties of GoWe —
re-check before relying on them.

**1. Deploy the SIF where the workers resolve it.** A GoWe worker is started with
`--image-dir <dir>` and joins the bare image name from `dockerPull` onto it. So
`dockerPull: ragstack-worker.sif` resolves to `<image-dir>/ragstack-worker.sif`
and the SIF must exist there on **every** worker host. The validated submission
used `/scout/containers/ragstack-worker.sif`. `CWL_SINGULARITY_CACHE` is a
**cwltool-only** variable — it has no effect on GoWe workers.

```bash
# after rebuilding, install the build under its own name and repoint the bare
# name the unstamped CWL resolves — ONE PER IMAGE DIR (the bare name is the
# runtime symlink today's deployment uses; it goes away once the CWL is stamped)
cp apptainer/images/ragstack-tools-<version>-b<N>.sif /scout/containers/
ln -sfn ragstack-tools-<version>-b<N>.sif /scout/containers/ragstack-worker.sif
```

Because the name is bare, `--image-dir` is also the **only** way to give one
worker group a different image, and the deployment now does that: the
`ragstack-hackathon` group (set up for the `hackathon` tenant, decommissioned
2026-12-23) resolves `/scout/containers/ragstack-hackathon/`,
whose image carries the `postgres` extra that tenant's collection registry needs
(#563), while the `ragstack` group resolves `/scout/containers/`. Refreshing one
does nothing for the other, and the divergence is silent — `ps -eo args | grep
gowe-worker` lists every group's `--image-dir`. See
[docs/runbooks/bulk-load-throughput.md](../docs/runbooks/bulk-load-throughput.md)
step 3.

**2. Worker group matters — a `--runtime none` worker cannot run container
steps.** GoWe only dispatches tasks carrying a `docker_image` to
container-capable runtimes. On the current deployment the **`ragstack-cpu` group
worker runs `--runtime none`** (path A above, the pre-image conda-env worker)
while the **default-group workers run `--runtime apptainer`**. Consequently a
submission of these now-containerized workflows must **not** set
`worker_group="ragstack-cpu"` (nor a `gowe:Execution.worker_group` hint naming
it) — leave the group unset so the task lands on an apptainer-capable default
worker, or the task will never be picked up. Correspondingly, leave
`GOWE_WORKER_GROUP` unset for `INGEST_BACKEND=gowe`. If a `--runtime apptainer`
worker is later added to the `ragstack-cpu` group, this restriction goes away.

**3. Workflows must be self-contained.** `GoWeClient.register_workflow` POSTs the
CWL **text**; there is no bundle upload, so an external `run: other-tool.cwl`
reference cannot be resolved engine-side. `pdf-ingest.cwl` therefore inlines all
three of its steps (`cwl/pdf-extract.cwl` remains as a standalone tool for direct
`cwltool` use — keep them in sync). Any new multi-step workflow intended for GoWe
must inline its tools too — and for the same reason it must not depend on any
**path relative to the CWL file**. `eval-scifact-chunking.cwl` still does (its
`evaldir` default is `{class: Directory, location: ../python/scripts/eval}`,
staged via `InitialWorkDirRequirement`, and it declares no `DockerRequirement`):
it is `cwltool`-only until it is containerized like the others. Not a regression —
it predates the image — but don't submit it to GoWe as-is.

**4. Input/output files must live under the server's `--upload-download-dirs`**
(and be readable by the worker host).

**5. Tell the submission WHICH collection registry to resolve against (#563).**
The steps that resolve a collection — `ingest_shard.py`, `embed_shard.py`
(since #828's repin step R), `load_embeddings.py`, `load_graph.py` — read the registry from their own process environment, and
`gowe-worker` is given that environment **once per worker group**. So a group
served exactly one tenant: with the shared `ragstack` group pinned to the dev
tenant's sqlite registry, every `hackathon` ingest resolved against the wrong
database and exited 2 *after* extract had already succeeded.

Every write workflow now takes an optional **`registry`** input carrying a
**name** (`hackathon`, `dev`), threaded to the resolving step as `--registry`.
The tool resolves the name against per-registry variables in its own container:

```
COLLECTION_STORE_BACKEND_HACKATHON=postgres
COLLECTION_STORE_DSN_HACKATHON=postgresql+asyncpg://…      # secret-file ONLY
# or, for a sqlite registry:
COLLECTION_STORE_BACKEND_DEV=sqlite
COLLECTION_STORE_PATH_DEV=/rag/data/tenants/dev/state/ragstack_collections.db
```

The suffix is simply the name uppercased — registry names are **lowercase
letters, digits and `_` only** (`^[a-z0-9][a-z0-9_]{0,63}$`), so that no two
names can reach the same variables: `Hackathon` and `prod-eu` are refused, not
folded onto `hackathon` and `prod_eu`. The variables are read from the process
environment only (`os.getenv`), not from a `.env` file. The API seeds the input
per job from `COLLECTION_REGISTRY_NAME`, the same
way it seeds `qdrant_url`/`es_url`; omitting it keeps the pre-#563 behaviour
(the worker's unsuffixed `COLLECTION_STORE_*`), which is how the `dev` tenant
keeps running untouched. A name the worker has nothing configured for is
**refused** — it never falls back to the unsuffixed variables, because falling
back to another tenant's registry is the bug being fixed.

**The DSN goes in `gowe-worker --secret-file`, never in `--env-file` and never
in a workflow input.** `--env-file` values are logged in clear at INFO;
`--secret-file` logs names only, injects the value into every container the
worker runs, and redacts it from captured task output. And a workflow input is
worse than either: `GET /api/v1/submissions/{id}` returns `submitted_inputs`, an
**immutable** snapshot that the UI renders and the engine stores in plaintext —
a DSN placed there could never be withdrawn. GoWe has no named-secret mechanism
yet — that is GoWe#260, which **proposes** submission-time secrets (a `secrets`
map on `POST /submissions`, delivered only to tools that opt in). When it lands
the per-group secret files go away and the tool reads an *unsuffixed*
`COLLECTION_STORE_DSN`; nothing else changes. `COLLECTION_STORE_BACKEND_<NAME>`
(non-secret) may go in `--env-file`; only the DSN must not.

The corollary for a worker group's blast radius is stated in
[docs/adr/0009-registry-selection-for-bulk-workers.md](../docs/adr/0009-registry-selection-for-bulk-workers.md):
one shared group means every container it runs carries every tenant's DSN. Note
that splitting into per-tenant groups does **not** contain that — a group is not
a confidentiality boundary. `CanJoinGroup` is enforced only where a *worker*
registers; nothing authorizes a *submitter* to a group, so any authenticated GoWe
user can target any group with any image. Nor do the tenant APIs contain it: they
submit *as the caller*, so their users already hold a credential GoWe accepts
directly, and GoWe's submission API is publicly proxied. GoWe#261 and #262 are
the controls; until they land the group is placement, not security.

### Step 2 tools (bulk ingest)

- **`python/scripts/ingest_shard.py`** — scatter step. Ingests **one** JSONL shard
  (a *batch* of documents) → `receipt.json` (chunk ids + a per-document catalog
  with each document's own `error` and `chunk_ids`), reusing `IngestionPipeline`
  (chunk→embed→quarantine→delete-prior→upsert→neighbor-link). **Stateless +
  idempotent**: no checkpoint/resume — the engine owns scatter/retry/resume, and a
  re-run overwrites in place (deterministic uuid5 ids + upsert), so a GoWe retry is
  safe. **Per-document failure does not fail the task** (#203 2b): a document with
  no embeddable chunk, or one the extract stage skipped (pass its report with
  `--extract-report` — a scanned PDF's row then carries the constant
  `NO_TEXT_ERROR`), is recorded on its row and the batch continues; the exit code is
  non-zero only for a batch-level error — a batch in which every document failed
  still exits 0 with every row errored, because a failed task would fail the whole
  run after the sibling batches had already upserted. This is what retires
  `ingest_jsonl.py`'s bespoke machinery (#71) without forking the pipeline (#25).
  Needs live infra — not a CI step. The reusable core is
  `ragstack.ingestion.shard.run_shard` (offline-tested with in-memory stores).
- **`python/scripts/merge_receipts.py`** — gather step. Folds the per-shard
  receipts into a run summary (totals + **failed-shard ids**, so partial failure is
  surfaced, not silently under-ingested). Pure computation. `--fail-on-shard-error`
  makes it a gate. Verified end-to-end under `cwltool`.
- Receipt contract: `ragstack.ingestion.receipts` (`ShardReceipt`/`DocRow`) — the
  step's file output; the Qdrant/ES upsert is the side effect (#62). `DocRow.metadata`
  is the light `index_metadata` catalog subset (title/doc_type/doi/authors/year/…);
  it does **not** carry `ingest_jsonl.py --catalog-out`'s full enriched dump
  (citations/abstract are dropped).

### Runtime requirement (real GoWe workers)

Steps run inside the `ragstack-worker` image (see **Containerized runtime**
above), which carries the `ragstack` package + its deps — so neither source
staging nor a ragstack-provisioned host env is needed. `merge_receipts` is pure
stdlib+ragstack but runs in the same image for uniformity.

> **Historical:** earlier revisions staged `python/` via
> `InitialWorkDirRequirement` + `PYTHONPATH` and required the worker to already
> have `ragstack`'s deps (qdrant-client / httpx / elasticsearch / tokenizer) —
> the image now supplies both, retiring that hack.

### Decoupled embed/load (#141) — the capped-Qdrant path

`ingest-bulk.cwl` couples embed and upsert in one per-shard task. Under a
**capped Qdrant** (VMA-exhaustion workaround; see the incident doc), sustained
inline upserts drop connections and a Qdrant stall back-pressures onto the GPU
embedding. #141 splits the two so the GPU fleet is never blocked by the DB:

- **`embed-bulk.cwl` → `python/scripts/embed_shard.py`** — scatter step. Embeds
  **one** shard via `IngestionPipeline.embed_source` (load→chunk→embed→link) and
  writes a JSONL **embedding file** (`<shard>.emb.jsonl`). **No Qdrant/ES** — only
  the embedding fleet + tokenizer; the pipeline's stores are unused placeholders.
  Stateless + idempotent (deterministic ids, re-run overwrites the file).
  With the optional `collection_id` (and `registry`) inputs (#828 repin step R)
  it resolves the registry entry, chunks from its build spec (a contradicting
  chunk input exits 2 before any embed) and records the id in the file header,
  which `load_embeddings.py` checks against the same entry — give both halves
  the same id. Without them it embeds unresolved, as before.
- **`load-embeddings.cwl` → `python/scripts/load_embeddings.py`** — a **single**
  task (not a scatter) that reads the embedding files and upserts them via
  `IngestionPipeline.index_chunks` — the *same* delete-prior→upsert→index logic as
  the coupled pipeline, **no fork**. The collection dim is read from the embedding
  file **header** (a wrong-dim file — e.g. 768-d BGE into a 4096-d SFR collection —
  is rejected before any write). Load is a single task because **Qdrant
  backpressure belongs here** (throttle on live collection health), which is a
  stateful control loop, not a dataflow fan-out.
- **File contract:** `ragstack.ingestion.embedding_file` (`ragstack.embedding_file/v1`)
  — a versioned JSONL header + one embedded `Chunk` per line. This is the seam a
  future non-Python (Go) loader would depend on, not on the Python code.

**Backpressure is a follow-up, not in this scaffold.** #141's must-have — halting
upserts while Qdrant optimizes — lands as a `BackpressuredVectorStore` decorator
wrapping the pipeline's `vector_store`; `index_chunks` and `load_embeddings.py`
are unchanged when it arrives. Until then the load runs at full rate (safe on an
uncapped Qdrant). Like the other step tools, a real run needs live infra — the
`run_embed_shard`/`run_load_file` cores are unit-tested offline with a fake
embedder + in-memory stores (an end-to-end embed→file→load round-trip that
reconstructs the same store state as the coupled `ingest()`).

### PDF scatter-per-batch (#203 Option B) — the driveable PDF workflow

`pdf-ingest.cwl` is **one shard per run**: every PDF lands in a single JSONL
shard, embedded once and loaded once, and its archive carries a single load
receipt — not one per PDF. That is fine for an operator running a batch by hand,
but it cannot be driven by the API, which needs a per-document result for every
work item — a run with no usable receipts fails the job with `GoWeContractError`
rather than report *every item failed*.

`pdf-ingest-scatter.cwl` is the driveable shape: **a batch of PDFs = one task
chain = one receipt with a row per document.**

```
pdfs: File[]  --batch---->  File[][] by batch_size (an ExpressionTool: no task, no container)
              --scatter-->  extract (1 batch -> 1 JSONL shard + 1 report)
              --scatter-->  ingest  (1 shard -> Qdrant/ES + 1 ShardReceipt: a row per document + emb file)
              --gather--->  pack    (emb files + receipts -> archive Directory `<version>`)
```

**Why a batch.** Per-task fixed overhead — dispatch, container start, interpreter
+ ragstack import, tokenizer load — is ~2–4 s, the same order as the work for one
typical PDF (~0.1 s to extract, ~28 chunks embedded in one call), and effective
parallelism is a handful of workers; a per-PDF scatter is overhead-dominated past
~50 PDFs. `batch_size` (default **20**) amortizes all of it: a 1000-PDF library is
50 tasks, and the tokenizer is loaded once per 20 PDFs. The grouping happens
*inside* the workflow (the `batch` ExpressionTool, evaluated by the engine —
GoWe's scheduler executes ExpressionTools inline and scatters over the resulting
`File[][]`, its `ws://` pre-stager walks nested arrays, and its distributed
conformance run passes the scatter/ExpressionTool suite), so the driver still
submits a flat `pdfs: File[]` and `batch_size: 1` reproduces the per-PDF scatter
(Option A) for a small interactive upload. Verified end to end with `cwltool
--no-container` and with GoWe's own `cwl-runner` (same parser, expression engine
and scatter code as the engine): 5 PDFs at `batch_size: 2` → 3 task chains, one
archive, 5 rows.

**Per-document status is derived from the receipt rows, not from receipt count.**
Each batch's `ShardReceipt` has a `docs` row per document — `error: ""` means
upserted, otherwise it names why not, and `chunk_ids` are *that* document's ids.
`GoWeBackend` matches work items to rows by **source basename** (the engine
pre-stages a `ws://` input under its basename, which is the path the extract tool
records on the row); an Option-A archive (exactly one receipt per item, no rows
matching) still maps positionally. The row's error reaches the job's per-item
error **verbatim**, so `NO_TEXT_ERROR` is countable with `GROUP BY error` on the
gowe path exactly as on the local one (the #377 gap).

**Failure semantics — the all-failed rule (#203 2b, from the #377 review).**
- A scanned/image-only PDF yields no text: the extract step *skips* it and its
  report names it with the constant `NO_TEXT_ERROR`; `ingest_shard
  --extract-report` folds that into the receipt as a failed row **and the batch
  continues**. A loaded document with no embeddable chunk (empty, or every chunk
  quarantined) gets `NO_CHUNKS_ERROR` the same way. The embedding file — and so
  the archive — holds only the successful documents' chunks (a header-only file
  when a batch had none).
- **A batch in which every document failed is still a processed batch**: the
  receipt is `completed` with every row errored (`n_docs_failed == n_docs`), the
  embedding file is header-only, and `ingest_shard.py` exits **0**. GoWe honours
  no `successCodes`: any non-zero exit is a task failure, retried up to
  `MaxRetries` and then fatal to the step, its dependants and the submission —
  while the sibling batches have already upserted (ingest is coupled
  embed+load), so `pack` would never run, no `versions/N/` would exist, stores
  and archive would diverge and a later restore would silently omit those
  documents. An exit 1 for a batch of scanned PDFs is therefore the very
  failure class Option B removes, moved from "one PDF sinks 19" to "one batch
  sinks the run".
- `ingest_shard.py` exits non-zero (failing the task, hence the submission)
  **only for a batch-level error** — the batch itself could not be
  loaded/embedded/indexed (an infra failure): then every row without a more
  specific error carries the batch error, and the engine retries the task. Such
  a failure fails the run before any archive exists (the pack step consumes
  every receipt); the API then reports the submission state on every item.
- Known residual (a #357 format decision): if **every** batch of a run is
  all-failed there are zero rows to pack, `archive_version.py` refuses a
  zero-row version and the run fails with the per-item detail lost.

**`archive` is the only workflow-level output — by design, not omission.** GoWe
post-stages *every* top-level File output of a submission that has an
`output_destination` into that folder, flat, by basename, overwriting, and
rewrites the File's location to `ws://`. Exposing `receipts` / `shards` /
`reports` / `embeddings` would spill them (the payload twice) plus one surviving
`receipt.json` into the user's `versions/` folder next to `versions/<n>/`, and the
engine's download endpoint could no longer serve the receipts afterwards. So the
per-batch receipts travel *inside* the archive (`receipt.json` = the receipts as a
JSON array, batch order) and the API reads them from the Workspace with the
caller's token. The same rule applies to `pdf-ingest.cwl`.

Two deliberate choices:

- **The receipt comes from `ingest_shard.py`, not from `embed_shard.py`.** The
  decoupled halves exist so a stalling Qdrant can't back-pressure the GPU fleet,
  and `load_embeddings` is intentionally a *single* un-scattered task (that's
  where backpressure will live) — scattering it per batch would contradict #141,
  and an embed-stage receipt would report `completed` for chunks that were never
  upserted. The coupled tool keeps `status`/`chunk_ids` honest and halves the
  container starts.
- **`--shard-id` is the batch id** (`batch-00000`, …), so a receipt names its
  batch; the documents are named by their rows.

**Tokenizer cache (the cheap win).** The `ingest` step's `fixed_token` chunking
loads the embedding model's HF tokenizer. Measured on the dev host from a warm
cache in a fresh process: `import transformers` ≈ 1.0 s + `from_pretrained` ≈
0.4 s (≈ 0.14 s with `HF_HUB_OFFLINE=1`, which skips the hub freshness check);
a cold cache downloads it. That is paid **once per task**, so batching turns
~1.5 s per PDF into ~0.07 s per PDF at `batch_size: 20`. The worker image sets
`HF_HOME=/rag/cache` and does **not** bake the tokenizer in
(`apptainer/ragstack-tools.def`), so the GoWe worker must bind that cache root
into the container — `gowe-worker … --extra-bind <cache root>` — or every task
re-downloads (or fails offline). `gowe:Execution` has no bind field, so this is a
worker-side requirement: route ingest to a worker group started with the bind.

**Poll interval is per submission.** `GoWeBackend` polls a submission of at most
50 items every 0.5 s (`interactive_poll_interval` / `interactive_max_items`) and
larger ones at `GOWE_POLL_INTERVAL` — never slower than the setting — so a
3-file upload that finishes in 20 s is not reported 5 s late.

Driving it from `GoWeBackend` needs **one non-default argument** — the scattered
input key, because this workflow's input is `pdfs`, not `shards`:

```python
GoWeBackend(client, cwl, workflow_name="ragstack-pdf-ingest-scatter",
            shards_input_key="pdfs",   # default is "shards" (ingest-bulk.cwl)
            worker_group=None,         # must stay unset — see "Worker group matters"
            static_inputs={"collection": ..., "embedding_url": [...],
                           "batch_size": 20,   # optional; the workflow default
                           "version": "1", "collection_id": ..., ...})
```

`version` and `collection_id` are **required** workflow inputs since the archive
step (#357). A static `version` in `gowe_workflow_inputs_json` is inherently
**single-job** — every submission would write the same `versions/1/` — fine for
a hand-driven run, but the API path below assigns them per job.

### Store targets are required inputs, with no defaults (#407)

`qdrant_url` / `es_url` (and `neo4j_uri` in `graph-extract.cwl`) are **required**
inputs of every workflow that writes: name them, or the run refuses. They used to
carry defaults (`http://localhost:6333`, `http://localhost:9200`,
`bolt://localhost:7687`) — which on the deployment host are **production**, so a
run that omitted them wrote to production. That is how a dev-tenant ingest built a
collection and an index on the production instances. The `*.inputs.yml` examples
now carry `CHANGE-ME` placeholders for the same reason: an example file naming a
real instance is one hand-run away from writing to it.

> **This section overstated itself until #454.** `ingest-bulk.cwl` declared **no
> store inputs at all**, so every one of its scattered workers fell through to
> `ingest_shard.py`'s own `localhost:6333` / `:9200` — on the bulk path, for a
> whole corpus. #407 removed the *defaults* from the workflows that had the
> inputs; it could not remove a default from a workflow that had no input, and
> the sweeps that guarded it were absence-based, so a workflow declaring nothing
> passed them vacuously. `test_every_write_workflow_declares_its_store_targets`
> now asserts the **presence** of the inputs and that each is bound to its CLI
> flag.

The CLIs underneath are the backstop. `ingest_shard.py` requires both flags
(#454). `load_embeddings.py` — which `load-embeddings.cwl`,
`restore-collection.cwl`, `pdf-ingest.cwl` and `jats-ingest.cwl` run — has no
default either (#636): per leg it takes the collection's route, else the flag,
else an **explicitly configured** `QDRANT_URL` / `ELASTICSEARCH_URL` (never the
code default), and otherwise exits 2 naming the missing flag. It also refuses a
run with no `--collection-id`/`--collection` on every backend, the in-memory one
included.

They are **not** operator config either. The API seeds them into every ingest
submission per run from its own `QDRANT_URL` / `ELASTICSEARCH_URL` settings
(honouring `QDRANT_COLLECTION_ROUTES` for the vector store and
`ES_COLLECTION_ROUTES` for the text index). Because
`GoWeBackend.run` merges `{**static_inputs, **per_run_inputs}`, the per-run value
wins — `GOWE_WORKFLOW_INPUTS_JSON` is *structurally* unable to redirect an ingest
at another instance, and setting these keys in it is **refused at boot** rather
than left silently inert. The blob remains for genuine per-deployment extras.

A sweep in `python/tests/ingestion/test_pdf_ingest_scatter_cwl.py` walks every
`cwl/*.cwl` — inlined `steps[].run` tools included — and fails on any `default:`
naming a localhost address, so the class cannot come back one file at a time.

> **Reachable from config since #203 (2a).** `GOWE_SHARDS_INPUT_KEY` (default
> `pdfs`) and `GOWE_RECEIPTS_OUTPUT_KEY` (default `receipts`) are `Settings`
> fields that `make_ingest_backend` threads into `GoWeBackend`; set
> `GOWE_SHARDS_INPUT_KEY=shards` to drive `ingest-bulk.cwl` instead. Under
> `INGEST_BACKEND=gowe` the API's `POST /v1/ingest` (a `ws://` Workspace
> reference) and `POST /v1/ingest/upload` (PDFs written into the caller's
> Workspace first) submit this workflow **as the caller** — the BV-BRC token in
> the submission's `Authorization` header, `ws://` File inputs the engine
> pre-stages, `output_destination = ws:///<user>/home/.ragstack/collections/<id>/versions/`
> the engine post-stages the `archive` Directory to, and `version` /
> `collection_id` / `spec_hash` / `job_id` / the collection's stores + chunk
> spec supplied per job from the registry (the version counter is
> `CollectionStore.next_version`). Completion is two-phase: the engine marks the
> submission COMPLETED and post-stages it in the same tick, so the API waits for
> `output_state=delivered` (bounded by `GOWE_OUTPUT_WAIT_TIMEOUT`, default 600 s)
> before reading `versions/<n>/receipt.json`; `upload_failed` fails the job with
> `OUTPUT_STAGING_FAILED`, and a delivered archive whose receipts name none of
> the documents fails it with `GoWeContractError` — never "every document
> failed". Batch size is a workflow concern: the API does not pass `batch_size`
> (the workflow default applies) unless `gowe_workflow_inputs_json` sets it.

Validated end to end (Option A shape): `cwltool --singularity` over 3 corpus PDFs
(3 receipts, 187 chunks in Qdrant **and** ES), and a live GoWe submission of the
same three PDFs staged under the engine's data dir, submitted through
`GoWeBackend` with no worker group → `COMPLETED`, three `completed`
`ItemResult`s with 31/82/74 chunk ids. The batch shape is validated offline
(`cwltool --no-container` + GoWe's `cwl-runner`, `tests/integration/test_pdf_ingest_batch_cwl.py`).

### Step 2b — submitting to a live GoWe engine

- **`ragstack.ingestion.gowe_client.GoWeClient`** — async REST wrapper over the
  GoWe API: `register_workflow` → `submit` → `wait` → `download`. **Auth is a
  BV-BRC token** (anonymous submission is disabled on the deployed server); it's
  loaded from `$GOWE_TOKEN`/`$BVBRC_TOKEN` or the standard token files
  (`~/.gowe/credentials.json`, `~/.patric_token`, …) and sent verbatim in the
  `Authorization` header. Validated end-to-end against the live server (register a
  workflow, submit with the token, poll to COMPLETED on a worker, download the
  output) — see the `GOWE_LIVE=1` round-trip test.
- **`ragstack.ingestion.gowe_backend.GoWeBackend`** — satisfies the in-process
  `IngestBackend` protocol: `run_shards` submits the shards' source files as a
  scatter workflow (this `ingest-bulk.cwl`, whose `receipts` output it collects),
  waits, downloads the per-shard receipts, and maps them to `ItemResult`s
  (positionally — CWL scatter preserves order). Pass `worker_group=` to route the
  run to a dedicated worker (below); each `WorkItem.source` is a shard file GoWe's
  workers can read.

### Running `ingest_shard` on GoWe — the dedicated-worker path (#135)

`ingest_shard` needs ragstack's *dependencies* (qdrant-client/httpx/elasticsearch/
tokenizers), which a stock apptainer worker container lacks. Two ways to provide
them:

- **(A, validated) A `--runtime none` worker in the ragstack conda env.** Start a
  dedicated worker whose `python` is the ragstack env's, in its own group, and
  route ingest tasks to it. No image to build; deps come from the env, ragstack
  code from the CWL's staged `python/` (`PYTHONPATH`). **Proven end-to-end**: an
  `ingest_shard` task ran on such a worker (deps + ragstack resolved, embedded via
  the BGE sidecar, wrote a receipt).

  ```bash
  # `python` on the worker's PATH must be the ragstack env's (deps live there);
  # --runtime none runs the tool directly on the host (no container). HF_HOME points
  # the tokenizer cache at a SHARED persistent dir — see the gotcha below.
  PATH="/rag/envs/ragstack/bin:$PATH" HF_HOME=/rag/cache gowe-worker \
      --server http://localhost:8091 --runtime none \
      --name ragstack-cpu-1 --group ragstack-cpu \
      --workdir /scout/wf/data/ragstack-workdir --stage-out file:///scout/wf/data
  ```
  > **Superseded by (B).** Now that every step declares a `DockerRequirement`,
  > routing to this `--runtime none` group makes the task *undispatchable* — see
  > "Worker group matters" above. Don't set `worker_group="ragstack-cpu"`.

  Route to it with `GoWeBackend(..., worker_group="ragstack-cpu")` (sends a
  submission `worker_group` label — it propagates to every scatter + merge task) or
  a `gowe:Execution.worker_group` CWL hint (which wins over the label). **The label
  selects the *group*, not the *executor*** — it assumes the server runs
  `--default-executor worker`; on a `--default-executor local` server the group is
  ignored and the tool runs on the *server* host instead.

  Gotchas with `--runtime none`: the tool runs with **`HOME`=the task workdir** (an
  ephemeral per-task dir) and a per-task `TMPDIR`. That matters for the tokenizer:
  the default chunk method `fixed_token` **requires** the HF offset tokenizer
  (`--chunk-token-counter estimate` is force-reverted to `hf` for token-window
  chunking, so it does *not* skip the download), and the default HF cache is
  `$HOME/.cache/huggingface` — so with `HOME`=workdir the model tokenizer would
  re-download **every task**. Set a shared **`HF_HOME`** (as above) so it's fetched
  once and reused. (`estimate` only helps the char/word/sentence methods, and isn't
  even wired through `ingest-bulk.cwl`.) Input/output files must live under the
  server's `--upload-download-dirs`.

- **(B, DELIVERED #135) A ragstack-provisioned tools SIF.** `apptainer/ragstack-tools.def`
  → `apptainer/images/ragstack-tools-<version>-b<N>.sif`, referenced via `DockerRequirement`
  (`dockerPull:` + `dockerImageId:` — see the gotcha above)
  (`gowe:Execution.docker_image` on GoWe) — the reproducible/portable production
  path (multi-host). CPU-only (**no torch**: the steps call the embedding fleet
  over HTTP), so it's lean (~170 MB). This is now the default the CWL steps use;
  see **Containerized runtime** above.

**Wired in:** `ragstack.ingestion.backends.make_ingest_backend` selects the
`ShardedIngestor`'s backend from config — `INGEST_BACKEND=local` (default,
in-process) or `INGEST_BACKEND=gowe`, which builds a `GoWeBackend` from
`GOWE_URL` / `GOWE_TOKEN` / `GOWE_WORKFLOW_CWL` / `GOWE_WORKFLOW_INPUTS_JSON` /
`GOWE_WORKER_GROUP`. In `gowe` mode each manifest item's `source` is a **shard
file** the workers read (a JSONL shard for `ingest_shard.py`), not an arbitrary
document — build the manifest from pre-sharded files. (Transparently sharding
arbitrary `/v1/ingest` documents to GoWe is a separate follow-up.)

The two step tools live in the ragstack package's script tree:

- **`python/scripts/eval/chunk_one.py`** — scatter step. Ingests + scores **one**
  chunking config against SciFact (BEIR) and emits `metrics.json` (per-query metric
  arrays + means). A thin CLI over the existing `scifact_chunk_eval` harness — no
  reimplementation of the chunk/embed/ingest/score logic.
- **`python/scripts/eval/aggregate_stats.py`** — gather step. Reads the per-config
  `metrics.json` files and writes `report.md` (metrics table + paired-bootstrap
  difference CIs + Holm-corrected Wilcoxon), reusing the harness's assemblers and
  the `_stats` layer. Pure computation — no GPU/store/network.

### The glossary step, receipt names and the new inputs (v1.6.21, #847 / #849 / #852 / #821)

- **Glossary.** Each shard workflow runs the glossary step per shard and renders every
  chunk's `symbol_glossary` field from its file: `ingest_shard --glossary-file` on the
  coupled path (exit 6 = the file does not match the batch, permanent), `merge_glossary`
  (`glossary_file.py merge`) → `load_embeddings --glossary-file` on the decoupled one.
  The upload workflow's version folder now holds `glossary.jsonl` (role `glossary`).
  Paths, the API settings and the bulk-plane limitation:
  [`docs/ingest-paths.md` § Symbol glossary from the glossary step](../docs/ingest-paths.md#symbol-glossary-from-the-glossary-step-847-g2b).
- **Known limitation (bulk plane).** On `jats-ingest` / `embed-bulk` + `load-embeddings`,
  `symbol_glossary="off"` does not suppress the field at load: it governs only
  `embed_shard`'s in-process pass, which the file overrides whenever `glossary_file` is
  bound (no `when:`, no JS). A follow-up.
- **Per-task names (#852).** Every scattered step names its outputs by the shard:
  `$(inputs.shard.nameroot).receipt.json`, `.glossary.jsonl`, `.glossary-summary.json`.
  GoWe stages a gathered `File[]` flat by basename, so a constant name collapsed N tasks'
  receipts onto one (and the v1.6.20 tools now refuse that shape). Shard basenames must be
  distinct.
- **Limits are inputs (#849).** `max_chunks` (default 0) on `ingest-bulk`, `jats-ingest`
  and `load-embeddings` (already on `pdf-ingest-scatter`); the 16 `glossary_llm*` knobs on
  the four glossary workflows. `tests/unit/test_cwl_limits_are_inputs.py` holds the rule.
- **Provenance (#821).** `workflow_id` / `tool_image` / `tool_image_digest` (nullable) on
  the bulk workflows too, bound on every script step except `merge_glossary`.
  `gowe_batch_ingest.py` seeds `tool_image`/`tool_image_digest` from the stamped tree
  (and `workflow_id` with `--workflow-id`), and records the load's glossary counts per
  batch in its ledger.

### Document structure: the repin step R (tools v1.6.24, #828)

- **A marked collection needs a text naming tools v1.6.23 or later.** The API's create
  and dispatch gates and `gowe_batch_ingest.py` refuse a marked collection (one whose
  `chunk_params` record `text_render`, `structure_cuts` or `embed_heading_path`) when the workflow
  text names an older or an unstamped tools image
  (`tool_image.names_marker_capable_image`): those tools would chunk it unmarked, with
  no error. The shipped texts are stamped to v1.6.24.
- **`size_unit` is now refused at embed, not at load.** `pdf-ingest` and `jats-ingest`
  bind no `--chunk-size-unit`, so now that the embed step resolves the entry, a
  `sentence`/`words` entry recording `size_unit=tokens` is refused at their embed step
  (exit 2, before any GPU work). `embed-bulk` takes an OPTIONAL `chunk_size_unit` input
  (`chars`|`tokens`, no default) bound to `--chunk-size-unit`: give `tokens` for such an
  entry and the unit check passes; omit it and the flag is not passed, so the tool's
  default (`chars`) applies and the same entry is refused exactly as before. The three
  embed steps declare `permanentFailCodes: [2]`; GoWe parses the field but, as of
  v0.26.1, still retries every non-zero exit, so the declaration is for when it is
  honoured. Before R the same run was
  refused at `load_embeddings.py`, after the GPU work.

## Running it

Each step stages `python/scripts/eval/` into its job sandbox via
`InitialWorkDirRequirement`, so the workflow is **CWD-independent and portable**
across CWL runners — no PATH or working-directory assumptions:

```bash
. /rag/bin/activate            # ragstack env + endpoints on PATH
cwltool cwl/eval-scifact-chunking.cwl cwl/eval-scifact-chunking.inputs.yml
```

On GoWe, submit the same document (local or Apptainer backend). GoWe owns scatter,
retry, and — for the future bulk-ingest workflow — checkpoint/resume, subsuming
the bespoke machinery in `ingest_jsonl.py` (#71).

The `aggregate` step is verified end-to-end under `cwltool` (it's pure
computation); the full workflow is `cwltool --validate`-clean.

### Requirements & caveats

- **`ragstack` must be importable** in the runtime env (installed in the conda env,
  or present in the run SIF) — the staged tools `import ragstack.*`.
- **`chunk_one` needs live infra**: the SFR embedding fleet + Qdrant + ES. It
  ingests into isolated `scifact_m7_<config>` stores and tears them down (the
  prefix-guarded teardown never touches a production collection). It is **not** a
  CI step — same as the harness it wraps. `aggregate_stats` *is* CI-friendly.
- **Optional follow-up**: packaging the tools as `ragstack.eval` console-scripts
  would let the `baseCommand` be a bare command (no dir-staging) — a nicety, not a
  blocker now that the steps stage the dir. Tracked issue linked from the PR.

## Roadmap (ADR-0001 rollout)

1. **Eval CWL (this)** — scatter/gather over chunking configs.
2. **`GoWeBackend` for bulk ingest** — `ingest_shard` per-shard tool + receipt
   files + a `GoWeBackend` implementing the existing `IngestBackend` seam. Retires
   the #71 resume machinery and dissolves the #25 pipeline duplication.
3. Go embedding-router sidecar; 4. Go API gateway (see the ADR).
