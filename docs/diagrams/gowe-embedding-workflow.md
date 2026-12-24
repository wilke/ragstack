# GoWe embedding workflow — system diagram

The offline **embed** plane (#141), originally proposed in
[ADR-0001](../adr/0001-execution-topology.md). What stands now is
[ADR-0006](../adr/0006-execution-topology-revised.md) decision 1 (the offline plane
accepted as built: CWL workflows + per-stage Python CLIs on GoWe) and
[ADR-0016](../adr/0016-go-serving-plane.md) decision 2 (Python stays inside the tools
image as CWL workflow steps run by GoWe, including for now the embed and load steps).
`embed-bulk.cwl` is scattered over
document shards by the [GoWe](https://github.com/wilke/GoWe) CWL engine, each shard embedded on a
worker and written to an **embedding file**; a separate load stage
(`load-embeddings.cwl`) upserts those files into Qdrant/ES. Embed and load are
decoupled through files, so the embedding fleet is never blocked by the DB.

## System diagram (Mermaid)

```mermaid
flowchart TB
  subgraph client["ragstack API / operator"]
    GB["GoWeBackend → GoWeClient<br/>(async REST, BV-BRC token)"]
  end

  subgraph engine["GoWe engine (CWL v1.2)"]
    direction TB
    API["REST /api/v1<br/>auth: BV-BRC token (anon disabled)"]
    SCH["scheduler · scatter/gather · retry · resume"]
    API --> SCH
  end

  subgraph stage["staging — GoWe --upload-download-dirs (/scout/wf/data)"]
    SH["JSONL doc shards<br/>s0.jsonl … sN.jsonl"]
    EF["embedding files<br/>s0.emb.jsonl … (+ receipts)"]
  end

  subgraph workers["GoWe workers (default group, --runtime apptainer, ragstack-tools image)"]
    direction TB
    W0["embed_shard (s0)"]
    W1["embed_shard (s1)"]
    Wn["embed_shard (sN)"]
  end

  MR["merge (merge_receipts.py) → summary.json"]

  subgraph ext["external services"]
    SFR["SFR embed fleet<br/>coconut :9001-9008 / lambda13 :9990-9997"]
    HF["HF tokenizer cache<br/>HF_HOME=/rag/cache"]
  end

  subgraph load["load-embeddings.cwl (separate, store-bound)"]
    LD["load_embeddings → index_chunks"]
    QD[("Qdrant")]
    ES[("Elasticsearch")]
  end

  GB -->|"1 register + submit (inputs, token)"| API
  SH --> SCH
  SCH -->|scatter: 1 task/shard| W0 & W1 & Wn
  W0 & W1 & Wn -->|"JsonlLoader → chunk → embed → stream-write"| EF
  W0 & W1 & Wn <-->|"embed batches (SFR, 4096-d)"| SFR
  W0 & W1 & Wn <-->|"offset tokenizer"| HF
  W0 & W1 & Wn -->|receipt| MR
  MR --> engine
  GB <-->|"2 poll get_submission · 3 download outputs"| API
  EF -->|"embedding files"| LD
  LD --> QD
  LD --> ES
```

## ASCII (fallback)

```
  ragstack API / operator
  ┌──────────────────────────────┐   1. register_workflow(embed-bulk.cwl)
  │ GoWeBackend → GoWeClient      │   2. submit(inputs, BV-BRC token)
  │ (async REST)                  │   3. poll get_submission → download
  └───────────────┬──────────────┘
                  │  REST /api/v1  (Authorization: BV-BRC token; anon disabled)
                  ▼
  ┌──────────────────────────────────────────────────────────────┐
  │  GoWe engine          scatter/gather · retry · resume          │
  └───────┬───────────────────────────────────────────┬──────────┘
   scatter │ 1 task per shard                    gather │
          ▼                 ▼                 ▼          ▼
     ┌──────────┐      ┌──────────┐      ┌──────────┐  ┌────────────────┐
     │ worker   │      │ worker   │ ...   │ worker   │  │ merge          │
     │embed_shard      │embed_shard      │embed_shard  │  → summary.json │
     └────┬─────┘      └────┬─────┘      └────┬─────┘  └────────────────┘
          │  per shard:  JsonlLoader → chunk(fixed_token) → embed → stream-write
          │      │                    │(HF_HOME=/rag/cache)      │
          │      ▼ read               ▼ SFR 4096-d               ▼ write
   /scout/wf/data/s*.jsonl     SFR fleet :9001-9008 /      /scout/wf/data/s*.emb.jsonl
   (doc shards, staged)        lambda13 :9990-9997          (embedding files + receipts)
                                                                     │
                                                                     ▼
                                         ── load-embeddings.cwl (separate stage) ──
                                         load_embeddings → index_chunks
                                             ├─► Qdrant (upsert, batched)
                                             └─► Elasticsearch (BM25)
```

## Data flow (numbered)

1. **Submit.** The workflow text is registered (`register_workflow`) and then
   `submit()`ted with the shard file list + the static inputs of
   `cwl/embed-bulk.inputs.yml` (chunk config, SFR endpoints, key) — from the `gowe`
   CLI on the operator plane, or through `GoWeBackend` (impl. of `IngestBackend`),
   which registers whatever CWL text it is configured with (`gowe_workflow_cwl`; the
   deployed API points it at the PDF scatter workflow, not at this one). Auth is a
   **BV-BRC token**
   sent verbatim (`Authorization`); anonymous submission is disabled. Leave the
   worker group **unset**: every step declares a `DockerRequirement`, so it needs a
   container-capable (`--runtime apptainer`) worker, and the `ragstack-cpu` group
   runs `--runtime none` (`cwl/README.md`, "Worker group matters").
2. **Scatter.** The engine fans the workflow out — **one `embed_shard` task per
   shard** — and hands each to a worker in the target group. The engine owns
   retry and resume; each task is stateless + idempotent (deterministic uuid5
   ids), so a retry is safe.
3. **Embed (per worker).** `embed_shard` runs `iter_embed_source`: `JsonlLoader`
   reads the shard → chunk in document groups (`fixed_token`, HF offset tokenizer
   from **`HF_HOME=/rag/cache`**) → embed each group on the **SFR fleet** (4096-d)
   → **stream-write** survivors to `<shard>.emb.jsonl` (bounded memory) + a
   receipt. **No Qdrant/ES contact** — the embed plane only touches the embedder.
4. **Gather.** The `merge` step (`merge_receipts.py`) folds the per-shard receipts into `summary.json`
   (totals + failed-shard ids). The client polls `get_submission` to `COMPLETED`,
   then `download`s the embedding files + summary. Not drawn: a per-shard
   `glossary` step runs in parallel with `embed_shard`, and `merge_glossary` gathers
   its files into one `glossary.jsonl` (the `glossary_file` output, #847), which is
   handed to `load-embeddings.cwl`'s `glossary_file` input.
5. **Load (separate stage).** `load-embeddings.cwl` / `load_embeddings.py` reads
   the embedding files and upserts via `index_chunks` — **batched** upserts +
   parallel delete-prior, backpressure optional (off by default) — into **Qdrant**
   (+ **Elasticsearch** for BM25).

## Key properties

- **Decoupled by files.** Embed writes files; load reads them. A busy/capped
  Qdrant can never back-pressure onto the GPU embedding fleet.
- **Worker runtime.** Every step runs inside the stamped tools image (each step's
  `DockerRequirement` names `ragstack-tools-<version>-b<N>.sif`; the current name
  and digest are in `cwl/tool-image.receipt.json`); the `ragstack` package and its
  deps come from the image, scripts at `/opt/ragstack/scripts` (#135). The image sets
  `HF_HOME=/rag/cache` but does not bake the tokenizer in, so the worker must bind
  that cache root into the container (`gowe-worker … --extra-bind`), or every task
  re-downloads it.
- **Staging.** All shard inputs / embedding outputs live under the engine's
  `--upload-download-dirs` (`/scout/wf/data` on the current deployment), not `/tmp` or `/home`.
- **Streaming.** Each shard is embedded in document groups and written
  incrementally, so peak memory is bounded — a 500k-doc shard does not OOM.
- **Embedding fleet.** SFR-Embedding-Mistral (4096-d) on coconut `:9001-9008`
  (keyless) or lambda13 `:9990-9997` (keyed — the BV-BRC bearer key, supplied at
  run time via the workflow's `embedding_api_key` input, passed as
  `--embedding-api-key`; `embed_shard.py` falls back to the worker's
  `OPENAI_API_KEY`; there is no default and the value is not committed).

## References

- `cwl/embed-bulk.cwl`, `cwl/load-embeddings.cwl`, `cwl/README.md`
- `python/ragstack/ingestion/gowe_client.py`, `gowe_backend.py`, `embed_shard.py`
- `python/scripts/embed_shard.py`, `merge_receipts.py`, `load_embeddings.py` (the step tools)
- `docs/gowe-integration.md`, `docs/benchmarks/embed-load-ab.md`
