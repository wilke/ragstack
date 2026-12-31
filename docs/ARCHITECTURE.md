# RAGStack — Architecture & Design

A map of what RAGStack does, how the codebase is organised, how data flows through it, and
where the extension points are.

> **Scope.** This document describes the **design** — components, contracts, and the
> decisions behind them. It deliberately contains **no ports, hostnames, credentials, or
> deployment topology**, because those differ per environment and go stale far faster than
> the design does. For a specific deployment, see [DEPLOYMENT.md](DEPLOYMENT.md) and that
> environment's own operations page.
>
> Reflects `main` as of 2026-08-27; the serving-plane statements (this note, §1, §2, §4.0,
> §5, §10) were updated on 2026-12-24 at `dcd2e63` for
> [ADR-0016](adr/0016-go-serving-plane.md). The component and data-flow sections describe
> the **Python** implementation, which is the one tenants run today. ADR-0016 (Accepted
> 2026-12-23) moves the tenant API to a new Go program and keeps Python "only where it is
> used as a program, not a server"; see [§4.0](#40-serving-plane-adr-0016) for what that
> means at `main` now.

---

## 1. What it is

RAGStack is a **multi-tenant Retrieval-Augmented Generation platform** exposed as a single
HTTP API conforming to one OpenAPI 3.1
contract. The server tenants run today is Python/FastAPI; per
[ADR-0016](adr/0016-go-serving-plane.md) the tenant API is moving to Go
(`go/cmd/ragstack-api`). "✅ Python" in the **Status** column below says where the
capability is implemented today, not where it will live
([§4.0](#40-serving-plane-adr-0016)).

| Capability | What it does | Status |
|---|---|---|
| **Scholarly ingestion** | Load PDF / text / Markdown / JSONL, chunk, embed, index — single file, directory, upload, or multi-hundred-MB corpus | ✅ Python |
| **Metadata enrichment** | Recover DOI / title / authors / year / citations / doc-type from sparse extraction dumps, via pluggable publisher profiles; optional DOI lookup against Crossref / DataCite | ✅ Python |
| **Configurable chunking** | 6 strategies — `fixed`, `fixed_token`, `sentence`, `words`, `semantic`, `semantic_pooled` — all with deterministic IDs and token-budget safety | ✅ Python |
| **Hybrid retrieval** | Dense vectors (Qdrant) **+** BM25 (Elasticsearch) **+** optional graph context, fused via Reciprocal Rank Fusion | ✅ Python |
| **Query rewriting** | Expand a query into retrieval variants (`passthrough`, `multiquery`, `hyde`), retrieve each concurrently, RRF-fuse | ✅ Python |
| **Cross-encoder reranking** | Re-score the fused pool with a cross-encoder, cut to `top_k`; boilerplate suppression and per-document diversity caps | ✅ Python |
| **Grounded answer generation** | Synthesise a cited answer from retrieved sources via an OpenAI-compatible LLM | ✅ Python |
| **Collections** | Named, registered bindings of `(model, dim, chunker)` → physical stores, with an immutable build spec and provenance — see [§3](#3-the-collection-model) | ✅ Python |
| **Collection lifecycle** | Archive → evict → restore: a collection's stores can be released and rebuilt from its Workspace archive, so `max_collections` bounds *physically present* stores rather than registered rows — see [§3.1](#31-lifecycle-a-collection-you-created-may-not-be-physically-present) | ✅ Python |
| **Knowledge graph** | LLM triple extraction → Neo4j; entity/neighbour queries scoped by tenant *and* collection | ✅ Python (opt-in) |
| **Multi-tenancy** | Access is asserted at the collection (`resolve_access`, [ADR-0003](adr/0003-access-control.md)); the per-chunk `tenant_id`/owner stamp is writer provenance, kept enforced as defence in depth (reads scope to `own + public`, resolved server-side); tenant-as-instance is ADR-0005 | ✅ Python |
| **Identity & RBAC** | API keys, or verified bearer credentials (BV-BRC, OIDC) behind a flag; two roles — `admin`, `user` (`researcher` accepted as a deprecated alias; see [ADR-0003](adr/0003-access-control.md)) | ✅ Python |
| **Runtime model registry** | Register models for any task (embedding / tokenizer / LLM / reranker) and hot-swap the **assignable** ones — `HOT_SWAPPABLE = {llm, reranker}` — without a restart; per-request overrides. Embedding and tokenizer are build-time: changing one means a new collection ([model-registry.md](model-registry.md) §1) | ✅ Python |
| **Resumable bulk ingest** | Checkpointed, crash-safe, out-of-order-aware ingestion that scales 1 → 500k docs and resumes without re-embedding completed work | ✅ Python |
| **Workflow-engine ingest** | Submit sharded ingest to a CWL workflow engine (GoWe) instead of running in-process — see [ADR-0001](adr/0001-execution-topology.md) | ✅ Python |
| **Scale & resilience** | Multi-endpoint embedder pool (least-loaded routing, failover, health re-probe), upsert backpressure, per-tenant concurrency quota, poison-input isolation, graceful degradation | ✅ Python |
| **Observability** | `X-Request-Id` on every response, one summary line per request with per-stage timings, periodic latency rollups, runtime log-level control (#427) — see [§4.7](#47-cross-cutting) | ✅ Python |
| **MCP server** | Exposes retrieval to MCP clients (Claude Desktop / Code) | ✅ Python |
| **Dashboard / Explorer** | React + Vite SPA — query console, collection admin, ops panels | 🚧 MVP |

**Design principles that recur throughout:** composability via `Protocol` interfaces (every
stage is swappable), deterministic `uuid5` IDs (re-ingest overwrites in place, never
duplicates), tenancy as a first-class store concern, and graceful degradation (a failed
stage returns partial results, never a 500).

---

## 2. Repository shape

A polyglot monorepo with two implementations of one API while ADR-0016's migration runs,
a shared contract, and a black-box conformance suite that neither implementation can
import from.

| Directory | Contents |
|---|---|
| `contracts/` | `openapi.yaml` + JSON schemas (`additionalProperties: false`) + fixtures. **Source of truth for the API surface.** |
| `python/` | Python / FastAPI server — the API tenants run today, feature-frozen since 2026-12-23 (security fixes only, ADR-0016 decision 4) — and the Python programs run as CWL workflow steps in the tools image (loaders, tokenizers, chunkers, and for now the embed and load steps; ADR-0016 decision 2) |
| `go/` | `cmd/ragstack-api` + `internal/tenantapi/`: the Go tenant API (ADR-0016), phase 1 (read path) in progress. `cmd/ragstack-ctl` + `internal/ctl/`: the control plane (ADR-0007). (The old frozen scaffold, `cmd/api` + `internal/{api,auth,config,grading}`, was deleted in plan step P23.) `cmd/ragstack-compare`, `cmd/ragstack-load`: the comparison and load tools (plan P24, P25); `internal/settings`: the one Go settings definition shared by the tenant API and the ctl (P2); `cmd/mcp`: a standalone MCP server over the HTTP API |
| `conformance/` | pytest + httpx, over HTTP, against a running server; selected by env var, no imports from the implementation |
| `sidecars/` | Independent FastAPI model services (embedding, cross-encoder, legacy FAISS) |
| `cwl/` | CWL tool + workflow definitions for the workflow-engine ingest path |
| `frontend/` | React + Vite SPA |
| `deploy/`, `apptainer/` | Container and rootless-HPC deployment definitions |

**Changing the API means:** update `contracts/openapi.yaml` and the relevant schema first,
then implement, then verify with conformance. `contracts/openapi.yaml` and `conformance/`
"are the specification for both implementations" (ADR-0016 decision 5); new API features
are built in Go, and the Python server takes security fixes only (decision 4). Where the
two implementations disagree on a field name, the schema is authoritative and the
diverging side is the bug.

---

## 3. The collection model

The distinction below is normative; the terms are used precisely throughout the codebase.
Full definitions, including the failure modes each one exists to name, are in the
**[Glossary](GLOSSARY.md)**.

| Term | Meaning |
|---|---|
| **store** | The *physical* data: one Qdrant collection **plus** one Elasticsearch index (plus Neo4j triples, scoped but not yet purged). The two legs may have **different names** and may live on **different servers**, so tooling keys a store by `(backend_url, name)`, never by name alone. (Earlier docs called this an "index" — retired, because Elasticsearch already owns that word.) |
| **collection** | A *registry entry*: an id, its immutable build spec, and its ACL rows. What users create, name in a request, own and share. Holds no data. Qdrant also calls its own containers "collections" — an unqualified "collection" here always means the RAGStack entry. **Shipped.** |
| **library** | Not a separate entity. [ADR-0003](adr/0003-access-control.md) makes it one-to-one with a collection; the word survives only as the `lib` marker in a named collection's derived store name. |
| **tenant** | A *physical deployment*: one API plus its own Qdrant, its own Elasticsearch, its own ACL/registry database, and optionally a UI ([ADR-0005](adr/0005-tenant-anatomy.md)). The boundary is data at rest, not a name — two APIs over one Qdrant are two front doors on one tenant's data, not two tenants. |
| **owner_id / `tenant_id` (payload key)** | The per-chunk stamp recording who ingested it. Provenance + defence in depth, not the authorization mechanism ([ADR-0003](adr/0003-access-control.md) decision 1: renamed `owner_id` and demoted to provenance). The rename is a code-level alias only (#246): the physical key stays `tenant_id` because renaming storage would rewrite every point. |

**A physical index has exactly one registry entry** ([ADR-0002](adr/0002-collection-identity.md)
decision 5) — not two (which would be two independent ACLs over one dataset) and not
zero (data no ACL governs). Collection and store are 1:1 in the healthy state; they are
separate words because every access-control bug found in August 2026 was that mapping
breaking in one direction or the other.

A collection's physical name is derived deterministically from its build spec. Corpora are
content-addressed over `(model, dim, chunk_descriptor)` so that re-ingesting an identical
spec is idempotent; user-named collections additionally fold the *name* into the identity
so two users choosing the same model and chunker cannot land in one store.

The **build spec is immutable**. Ingesting into an existing collection with a different
model, dimension, or chunker returns **409** rather than writing incoherent vectors.
Changing any of them means a new collection and a full re-ingest.

A durable registry (`collection_store.py`, backends: `memory` / `json` / `sqlite` /
`postgres`) persists each spec, keyed by collection id, alongside a denormalised
`spec_hash` the ingest guard compares against. *Provenance* is separate — a per-collection
manifest written by `provenance.py`, distinguishing `source: ingest` (verified — observed
during a real ingest) from `source: config` (declared — asserted by an operator). Deletion
unregisters the binding; `?purge=true` also destroys the data.

> Rationale, the failure modes that forced it, and the alternatives weighed:
> **[ADR-0002 — Collection identity](adr/0002-collection-identity.md)**.

### 3.1 Lifecycle: a collection you created may not be physically present

A registry entry is durable; its **stores are not**. Since #353 every row carries
a lifecycle state (`collection_store.py`), and a reader has to know it, because
the same id answers differently depending on which one it is in:

| State | What exists | What a request gets |
|---|---|---|
| `active` | Qdrant collection + ES index | normal service |
| `archiving` | both, while an archive version is being written | normal service |
| `dormant` | only the Workspace archive | **503 + `Retry-After`**; the first authenticated access *triggers a restore* |
| `restoring` | the loader is rebuilding the stores | **503 + `Retry-After`** |
| `lost` | archive missing or failed verification | **409** until the owner repairs it and restores explicitly |

`PHYSICAL = {active, archiving, restoring}` is the set that **holds a slot**, and
it — not the number of registered rows — is what `max_collections` bounds. A
`dormant` or `lost` row is still a collection (it is listed, owned, shared and
counted against the per-owner quota) but costs nothing physical.

**At the bound, a create evicts rather than refuses.** `ops/evict.py` picks the
least-recently-accessed `active` collection whose archive is current and swaps it
to `dormant`, then drops its two stores; the create then takes the freed slot.
Only when *nothing* is evictable is the create **507** (naming the per-reason
counts); a *restore* competing for the last slot answers **503 +
`Retry-After`** and leaves its row `dormant`. `POST /v1/admin/collections/evict`
runs the same policy by hand. Details, the never-a-victim list, and the settings:
[ingest-paths.md § Eviction](ingest-paths.md#eviction-the-active-bound-359) and
[ADR-0005 decision 5](adr/0005-tenant-anatomy.md).

The practical consequence for anything built on this API: **presence is not
implied by existence**. A client that treats 503 + `Retry-After` on a collection
it created yesterday as an outage is wrong; that is the restore path working.

---

## 4. System components

### 4.0 Serving plane (ADR-0016)

[ADR-0016](adr/0016-go-serving-plane.md) (Accepted 2026-12-23; supersedes in part
ADR-0006 decisions 3 and 4 with amendments 4a and 4b) decides:

- **The tenant API is Go, written fresh:** `go/cmd/ragstack-api` and
  `go/internal/tenantapi/`, per the phase-1 plan
  ([design/go-api-phase1.md](design/go-api-phase1.md)). "The frozen scaffold is deleted,
  not grown."
- **Python is the workflow-step runtime:** it "remains only where it is used as a
  program, not a server" — inside the tools image, as CWL workflow steps run by GoWe
  (loaders, tokenizers, chunkers, and for now the embed and load steps); outside the
  product tree, the evaluation studies and the model sidecars.
- **The language boundary is the workflow-step boundary:** Go and Python exchange files
  (workflow inputs, outputs, receipts); they do not call each other's functions, share a
  settings module, or import each other's code.
- **`ragstack-ctl` stays a separate Go program** (ADR-0007 stands); the tenant API and the
  ctl may share Go packages but not privileges.

Phases (ADR-0016 decision 4), and where `main` stands at `dcd2e63`:

| Phase | Scope | At `main` |
|---|---|---|
| 1 | Read path: the 16 read operations and what they depend on | Handlers implemented in #1086–#1108 (plan steps P2–P21, P24, P25; #1084 is the plan, #1085 the ADR). Every one of the 16 has a Go handler; `GET /v1/ingest/{job_id}` and `GET /v1/jobs` are not served when `JOB_STORE_BACKEND=memory` (`go/internal/tenantapi/app/listings.go`). P22 (split front and CI) merged in #1115; P23 deleted the old scaffold; not yet merged: P26 (key digests, stage B) |
| 2 | Ingest through Shock and GoWe, and collection writes | Not started |
| 3 | Sharing and admin operations | Not started |
| not ported for now | graph (4 operations), grading (11 operations) | Python-served; "the Python API cannot be removed while a tenant uses them" |

A phase-1 operation this build does not serve (today: the two job routes under
`JOB_STORE_BACKEND=memory`) answers **501** from `ragstack-api`
(`go/internal/tenantapi/httpapi/router.go` `notImplemented`), never 404, so a gateway path
split cannot fall through silently. Operations outside phase 1 are not routed at all: 404
(405 when the path exists under another method). Until the write routes
exist, serving reads from Go means a per-path split at the gateway or a comparison-only
deployment, and "no tenant is pointed wholly at Go before then" (decision 5). The Go API
performs no DDL, backfill or boot-time repair on shared files, and a tenant must be
switchable between the two servers, both ways, on the same stores, registry files, ACL
and job stores, with no migration step.
`go/cmd/ragstack-compare` and `go/cmd/ragstack-load` compare two implementations query by
query and measure latency and throughput.

The rest of §4, the diagram in §5, the flows in §6 and the code paths cited in §7 describe
the **Python** server (§7's routes are the contract's): the serving path tenants run
today, which is feature-frozen ("security fixes only. New API features are built in Go")
and is replaced by the Go tenant API phase by phase. Of the ingestion code in §4.3, the
loaders, tokenizers, chunkers and the embed and load steps are what continues, as workflow
steps.

### 4.1 API layer (`python/ragstack/api/`) — the Python serving path, feature-frozen (ADR-0016)
`main.py` assembles routers behind CORS + security. `deps.py` is the composition root — its
`lifespan()` builds every backend from config at startup and exposes them via `Depends()`
providers. `security.py` implements constant-time API-key auth, server-side tenant
resolution, and `require_role()` RBAC gating. `collections.py` resolves a request's
collection to a concrete store pair; `model_registry.py` holds the runtime model registry.
Access control lives in one seam: `ragstack/authz.py` (`resolve_access` — a sterile,
store-only decision function, the future ACL-sidecar API), `ragstack/acl_store.py` (the
per-tenant shares/ownership store beside the user store), and `api/access.py` (the HTTP
mapping — 404 for read-deny, 403 for write-deny-when-readable, 503 fail-closed, plus
`filter_readable` for listings and the startup ownership backfill).
Routers: `query`, `documents`, `collections`, `groups`, `graph`, `stats`, `jobs`,
`models`, `models_registry`, `service_accounts`, `admin_users`,
`admin_collections`, `admin_log_level`, `admin`, `health`, `health_deep`.
The five mounted under `/v1/admin` (`models_registry`, `service_accounts`,
`admin_users`, `admin_collections`, `admin_log_level`) plus `admin`, `models`,
`jobs` and `health_deep` carry `Depends(require_role(ROLE_ADMIN))` **at include
time**, so every route under them is admin-only by construction rather than by
a per-handler check that a new route could forget.

### 4.2 Identity (`python/ragstack/identity/`)
A pluggable `IdentityProvider` that verifies a bearer credential and returns a principal.
`bvbrc.py` verifies BV-BRC tokens offline against the issuer's published public key;
`oidc.py` handles standard OIDC discovery + JWKS. `cache.py` bounds verification cost with
a TTL. Off by default — API keys remain the baseline. This is the foundation the *library*
ownership model will sit on.

### 4.3 Ingestion (`python/ragstack/ingestion/`)
- **loaders.py** — `LoaderRegistry` dispatches by extension to `PdfLoader` (PyMuPDF),
  `TextFileLoader`, `JsonlLoader`; enforces `ingest_root` (LFI guard) + `max_bytes` (DoS guard).
- **chunkers.py** — the six strategies behind one `Chunker` protocol, with a single
  `CHUNK_METHODS` registry so no caller can invent a method the others don't know.
  `chunker_config.py` is the shared construction helper for the *bulk* ingesters; the API
  builds chunkers from `chunkers.make_chunker` directly.
- **enrich.py / doi_metadata.py** — scholarly metadata recovery; `PublisherProfile` drives
  DOI derivation, citation parsing, classification. Optional DOI lookup fills gaps at ingest.
- **boilerplate.py** — detects licence footers, copyright lines, and reference-list runs so
  they don't monopolise a top-k.
- **tokenization.py** — `HFTokenCounter` / `EstimatingTokenCounter` / `EndpointTokenCounter`
  keep chunks under the embedder's context window.
- **pipeline.py** — `IngestionPipeline`, split into `embed_source` and `index_chunks` so the
  two stages can run in separate processes or workflow steps.
- **manifest.py / backends.py / sharded.py / receipts.py** — the resumable batch layer:
  enumerate work units, partition into shards, run with per-item failure isolation and
  checkpointing, emit receipts.
- **gowe_client.py / gowe_backend.py** — submit shards to a CWL workflow engine instead of
  executing locally; selected by config ([ADR-0001](adr/0001-execution-topology.md)).
- **embed_shard.py / load_embeddings.py / embedding_file.py** — the decoupled
  embed-then-load path the CWL tools invoke.
- **segmentation_cache.py / embed_bridge.py** — reuse sentence segmentation across runs;
  let synchronous chunkers call the async embedder on a dedicated loop.

### 4.4 Retrieval, rewriting, scoring
- **retrieval/retriever.py** — `HybridRetriever` runs dense + BM25 (+ optional graph) legs
  and fuses them with RRF. `retrieval_mode` selects `hybrid` | `vector` | `bm25`.
  The graph leg extracts entities from the query first (#349): the query is tokenised
  (word split, lower-cased, punctuation stripped; a 1-gram in `GRAPH_QUERY_STOPWORDS` — articles,
  prepositions, pronouns, auxiliaries — is skipped, longer n-grams keep them), its
  1–`graph_query_ngram_max`-grams are
  matched **exactly** against the entity names in the caller's `(tenant, collection)` scope in
  one indexed `GraphStore.match_entities` call (Neo4j: `toLower(e.name) IN $candidates` plus
  the scope predicates — never `CONTAINS` over the sentence), and the longest matches
  (ties by query position), up to `graph_query_entity_max`, each get one `query_neighborhood`;
  the neighbourhoods are unioned, then the tenant/collection re-checks and the
  `graph_min_confidence` floor apply. No matched entity → empty leg, no neighbourhood call, no
  model call. Settings: `graph_context_depth` (hops), `graph_context_score`,
  `graph_min_confidence` (#347), `graph_query_entity_max` (5), `graph_query_ngram_max` (3).
- **rewriting/rewriters.py** — `PassthroughRewriter`, `MultiQueryRewriter`, `HyDERewriter`.
- **scoring/scorers.py** — `RRFScorer`, `SidecarReranker` (HTTP cross-encoder sidecar), `VllmReranker` (vLLM `/v1/rerank`), `ChainReranker` (primary + fallback).

### 4.5 Storage adapters (`python/ragstack/stores/`)
- **qdrant.py** — `QdrantVectorStore`; build-spec-scoped collections, deterministic point
  ids, tenant-filtered search.
- **elasticsearch.py** — `ElasticsearchTextIndex` (BM25); doc id `tenant:chunk_id`;
  fail-closed on unscoped reads.
- **neo4j.py** — `Neo4jGraphStore`; entities keyed by `(name, tenant_id, collection)`;
  depth-capped traversal.
- **backpressure.py** — `BackpressuredVectorStore` gates upserts on optimiser health so a
  bulk load cannot outrun indexing.
- **memory.py** — in-memory stores for dev + tests.

### 4.6 Embedding, LLM, and the model registry
- **embedders.py** — `SidecarEmbedder`, `OpenAIEmbedder`, `BatchingEmbedder` (bounded +
  poison-isolating). `make_embedder(api=…)` picks the transport, so a sidecar and an
  OpenAI-compatible server (vLLM, hosted) are one flag apart.
- **embed_pool.py** — `PooledEmbedder`: least-loaded routing across endpoints, failover,
  lazy health re-probe. Adding embedding capacity is adding endpoints to the pool.
- **api/model_registry.py** — register models at runtime for any of
  `TASKS = {embedding, tokenizer, llm, reranker}`, but only
  `HOT_SWAPPABLE = {llm, reranker}` may be *assigned* live: `PATCH
  /v1/admin/config/assignments` forbids the other two (`AssignmentsPatch` is
  `extra="forbid"`, so naming `embedding` is a 422; `resolve_assignment` raises
  otherwise). Embedding and tokenizer are baked into a collection at ingest —
  changing one is a new collection and a re-ingest, never a swap. Per-request
  overrides exist for the hot-swappable pair only.
  Design and phased plan: [model-registry.md](model-registry.md).
- **llm.py** — `OpenAILLM` + `RagGenerator` (cited answer synthesis).
- **graph/extractor.py** — `LLMKGExtractor` (strict-JSON triple extraction, per-chunk degrade).

### 4.7 Cross-cutting
- **config.py** — Pydantic `Settings`; env-driven backend selection throughout.
- **collection_store.py** — the durable collection registry ([§3](#3-the-collection-model)).
- **tenancy.py / quota.py** — readable-tenant scoping; per-tenant concurrency semaphore.
- **jobstore.py** — `InMemory` / `Sqlite` / `Postgres` job stores for async + resumable ingest.
- **provenance.py** — build manifests recording how a collection was produced.
- **sidecar_http.py** — shared `SidecarClient` JSON-over-HTTP plumbing.
- **observability/** (#427) — the request-correlation and timing layer.
  `middleware.py` stamps a server-generated **`X-Request-Id`** (16 lowercase hex)
  on **every** response, success and error alike, and emits one `request
  complete` summary line per request carrying `status`, `outcome`, `wall_ms`,
  `self_ms`, in-flight count and the collection(s) touched. The id is never
  taken from the request — an inbound `X-Request-ID` is *recorded* beside it as
  `upstream_rid` when it matches `^[A-Za-z0-9._-]{1,64}$` and dropped otherwise,
  so it stays unique and un-forgeable and a newline cannot forge a log line.
  `stages.py` gives the `with stage("vector", coll):` timer, which records
  whether or not the body raised — the incident it exists for is a stage that
  raised after 30 s. `histogram.py` folds those into a periodic `latency
  rollup` line per `(route, collection)`. `context.py` puts `rid`/`tenant`/
  `role`/`route` on every record in the process; `log_control.py` backs
  `GET/PUT/DELETE /v1/admin/log-level`, which changes this process's level
  without a restart (process-local, reset on restart, every change audited at
  WARNING with the principal).
  **Per-stage timings are in the LOGS ONLY** — no response body carries them.
  Debugging a user-reported 5xx therefore starts from the `Reference:` id on
  their screen: see [docs/runbooks/tracing-a-503.md](runbooks/tracing-a-503.md).
- **mcp/** — an MCP server exposing retrieval to MCP clients.

### 4.8 Model sidecars (`sidecars/`)
Independent FastAPI services the API calls over HTTP, each resolved by URL from config:
**embedding** (`POST /embed`), **crossencoder** (`POST /rerank`), and a legacy **faiss**
(`POST /search`). All expose `GET /health`. The embedding sidecar is one of two
interchangeable embedding transports — see §4.6.

### 4.9 Infrastructure dependencies
**Qdrant** (vectors), **Elasticsearch** (BM25), **Neo4j** (graph — opt-in), **PostgreSQL**
(durable job + collection store). Each is selected by config and has an in-memory or
file-backed alternative for dev, so the full set is a production choice rather than a hard
requirement.

`redis_url` exists in `config.py` and Redis appears in the deployment definitions, but
**nothing in either implementation reads it** — there is no client, no call site, and no
backend that selects it. Treat it as reserved, not as a dependency.

---

## 5. System diagram

```mermaid
graph TB
    subgraph clients["Clients"]
        SPA["Explorer SPA<br/>(React + Vite)"]
        CLI["CLI scripts<br/>(ingest / search)"]
        MCPC["MCP clients"]
        EXT["External callers"]
    end

    subgraph api["RAGStack API (FastAPI)"]
        SEC["Security<br/>API key or bearer → principal<br/>tenant · RBAC"]
        RT["Routers<br/>query · documents · collections<br/>graph · stats · jobs · models · admin"]
        REG["Collection registry<br/>+ model registry"]
        PIPE["Pipeline &amp; orchestration<br/>IngestionPipeline · HybridRetriever<br/>rewriters · scorers · RagGenerator"]
        SEC --> RT --> PIPE
        RT --> REG
        REG --> PIPE
    end

    subgraph models["Model serving"]
        EMB["Embedding<br/>sidecar or OpenAI-compatible pool"]
        CE["Cross-encoder"]
        LLM["LLM<br/>rewrite · HyDE · KG · answer"]
    end

    subgraph infra["Stores"]
        QD[("Qdrant<br/>vectors")]
        ES[("Elasticsearch<br/>BM25")]
        NEO[("Neo4j<br/>graph")]
        PG[("PostgreSQL<br/>jobs · registry")]
    end

    WF["Workflow engine (CWL)<br/>sharded ingest"]

    SPA --> SEC
    EXT --> SEC
    MCPC --> SEC
    CLI --> PIPE

    PIPE --> EMB
    PIPE --> CE
    PIPE --> LLM
    PIPE --> QD
    PIPE --> ES
    PIPE --> NEO
    PIPE --> PG
    PIPE -.dispatch.-> WF
    WF --> EMB
    WF --> QD
    WF --> ES
```

The "RAGStack API (FastAPI)" box is the Python server tenants run today; under ADR-0016
the Go tenant API takes its place operation by operation ([§4.0](#40-serving-plane-adr-0016)).

Step-level diagrams of ingest, indexing and retrieval, with the planned document
and chunk registry ([ADR-0012](adr/0012-document-chunk-registry.md)), are in
[diagrams/system-components.md](diagrams/system-components.md).
The workflow-engine box's offline embed plane (`embed-bulk.cwl` on GoWe, then
`load-embeddings.cwl`) is drawn in
[diagrams/gowe-embedding-workflow.md](diagrams/gowe-embedding-workflow.md).

**Planned data-plane changes.** Three further records are **Proposed**, not decided, and
nothing above assumes them:

- [ADR-0013](adr/0013-collection-owns-its-data.md) — a collection owns its data: in the
  new `instance` scheme each collection instance has its own stores and no per-chunk read
  filter; existing `stamped` collections move only after a risk check.
- [ADR-0014](adr/0014-backups-and-eviction.md) — collection backups belong to the owner;
  eviction needs a current backup (same instance, no write since), deletion does not.
- [ADR-0015](adr/0015-loads-build-new-stores.md) — loads build new stores, then switch:
  one leased load at a time, fenced writes, drop only what nothing can reach.

---

## 6. Data flow

### 6.1 Ingest (`POST /v1/ingest`, `POST /v1/ingest/upload`, bulk CLI, or workflow)

```mermaid
flowchart LR
    SRC["Source<br/>PDF · TXT · MD · JSONL · upload"] --> LOAD["LoaderRegistry<br/>ingest_root + size guards"]
    LOAD --> ENR["enrich()<br/>DOI · authors · citations"]
    ENR --> SPEC{"Build spec matches<br/>the collection?"}
    SPEC -->|no| ERR["409 — refuse"]
    SPEC -->|yes| CHK["Chunker<br/>deterministic uuid5 IDs<br/>+ token-budget cap"]
    CHK --> EMBED["Embedder<br/>BatchingEmbedder → pool<br/>poison isolation"]
    EMBED --> KG{"kg_extraction?"}
    KG -->|yes| TRIP["LLMKGExtractor → triples"]
    KG -->|no| REP
    TRIP --> REP["Replace old chunks<br/>(delete-except by doc)"]
    REP --> VEC[("Qdrant<br/>backpressured upsert")]
    REP --> TXT[("Elasticsearch<br/>index text")]
    TRIP --> GR[("Neo4j<br/>add triples")]
    EMBED -.checkpoint.-> JOB[("JobStore<br/>resumable frontier")]
```

Key properties: deterministic IDs make re-ingest idempotent (overwrite in place);
upsert-before-prune means a prune timeout leaves harmless duplicates, never data loss; the
checkpoint frontier (+ out-of-order `done_ranges`) lets a crashed bulk run resume without
re-embedding completed work; and the build-spec check fails the run *before* any vector is
written rather than after.

### 6.2 Query (`POST /v1/query`)

```mermaid
flowchart TB
    Q["Query + credential"] --> AUTH["Auth → principal<br/>tenant + role"]
    AUTH --> COL["Resolve collection<br/>→ index pair + embedder"]
    COL --> RW["Query rewrite<br/>passthrough · multiquery · hyde"]
    RW --> FAN["Per-variant retrieval (concurrent)"]

    subgraph hybrid["HybridRetriever (per variant, tenant-scoped)"]
        direction LR
        DENSE["Dense<br/>embed → Qdrant"]
        SPARSE["Sparse<br/>BM25 → Elasticsearch"]
        GRAPH["Graph (optional)<br/>entity neighbourhood → Neo4j"]
    end

    FAN --> DENSE & SPARSE & GRAPH
    DENSE & SPARSE & GRAPH --> RRF["RRF fusion"]
    RRF --> FILT["Boilerplate suppression<br/>+ per-doc diversity cap"]
    FILT --> RR{"rerank?"}
    RR -->|yes| CE["Cross-encoder → top_k"]
    RR -->|no| GEN
    CE --> GEN["RagGenerator<br/>(LLM, if configured)"]
    GEN --> RESP["Answer + cited sources"]
```

Every stage degrades gracefully: an unknown rewrite strategy falls back to the plain query,
a rerank failure falls back to the fused order, and an LLM failure returns sources with a
note — the call still returns 200. Since #751 PR-3 it also *says so*: the response carries
`degraded: [{component: rerank|generation|rewrite, reason}]` (omitted when nothing fell
back), the fallback is counted per process (an in-memory counter in
`observability/fallbacks.py`; no metrics endpoint exports it yet), the per-request summary line gets `degraded=rerank`, and the reranker's verdict is
written into the shared dependency cache that `GET /v1/health/deep` serves — one fact,
projected everywhere, so a two-hour silent fallback (#748) cannot happen again. The
"rerank unavailable" warning is rate-limited to one line per minute with a suppressed count.

---

## 7. API surface

Auth: `X-API-Key`, or a bearer credential when an identity provider is enabled. Both
resolve server-side to a principal (tenant + role); the tenant is never read from the
request body. `/health` is open; all `/v1/*` require a credential when auth is configured.
The authoritative definition is `contracts/openapi.yaml`; per-field reference is
[docs/API.md](API.md).

The **Auth** column reads: `principal` = any authenticated caller; `read-owner` =
the caller must additionally be able to *read* the resolved collection (owner, an
active read grant, membership of a group holding one, or `public`) — a listing
endpoint filters to what it may read; `owner-or-admin` = it must *own* the
collection, or be admin; `admin` = the admin role, enforced at router include
time for everything under `/v1/admin`. Two document routes are marked
**`read-if-shared · write`** — their required action depends on a flag on the
target entry, which is the next paragraph.

Every collection decision runs through the one seam
(`ragstack.authz.resolve_access`, reached via `ragstack.api.access`); `admin`
bypasses it as a named branch logged on every bypass (ADR-0003 §5). A read
denial is a 404 (existence not leaked); a write/owner denial is a 403 only when
the caller can read the collection, and the same 404 otherwise (no existence
oracle via the write endpoints); an ACL-store outage is a 503 (fail closed).
Underneath, the per-chunk `tenant_id` filter and the `TENANT_COLLECTIONS`
allowlist stay in force — defence in depth (ADR-0003 §3).

#### The shared-surface write exemption is keyed on a flag, never on `default`

Ingest (`POST /v1/ingest`, `/v1/ingest/upload`) and `DELETE
/v1/documents/{doc_id}` compute their required action, on **every** branch,
as literally

```python
"read" if target.is_shared_surface else "write"
```

`is_shared_surface` is a field of the **registry entry**, set `True` at exactly
one construction site: the settings-derived entry `api/deps.py` builds for the
legacy multi-tenant corpus. Every spec-derived entry — that is, every collection
anyone has ever created through `POST /v1/collections` or the bulk path — is
constructed `is_shared_surface=False`, so a user-created collection can never
acquire the exemption. On that one surface the per-chunk `tenant_id` stamp, not
collection ownership, is what isolates writers: each caller writes into their own
stripe, and a delete can only ever remove their own chunks. Demanding ownership
there would lock every non-admin out of the flagship corpus.

**It is deliberately not keyed on "is this what `default` points at".** `default`
is a *pointer*, never an entry (ADR-0002 decision 5): repointing it moves no
data, no ACL row and no exemption, and since
[#276](https://github.com/wilke/ragstack/issues/276) it may name an ordinary,
owned collection. The code states the consequence plainly — pointing `default` at
an owned collection *"would let any reader of it ingest into somebody else's
corpus just by omitting `collection`"*, i.e. the pointer-keyed formulation is a
**privilege escalation**, not a wording variant. Read that as the reason the flag
exists, not as a footnote to it.

Two further properties of the same design:

- **The exemption is applied in the HTTP layer** — `api/access.py::filter_writable`
  and the routers' action choice — and explicitly *not* in `ragstack/authz.py`,
  which stays the sterile, store-only decision function (the future ACL-sidecar
  API). A legacy carve-out belongs with the surface it is legacy *for*, not in the
  seam a second consumer will code against.
- **An omitted `collection` is resolved caller-relative** (#419/#422). The implicit
  ingest picker runs over the caller's *writable* entries
  (`filter_writable` ∘ visible = allowlist ∩ readable), so an upload is never
  routed into something the caller can only read: nothing writable is a **403**
  that names no id, nothing readable at all is a **404** that names no id. An
  explicitly named id never enters the picker, so a request is never silently
  rerouted away from the collection the caller chose. `enforce_access` still runs
  after both branches — it is what applies the [lifecycle gate](#31-lifecycle-a-collection-you-created-may-not-be-physically-present),
  which no picker filter runs.

| Method | Path | Purpose | Auth |
|---|---|---|---|
| GET | `/health` | Liveness probe | none |
| POST | `/v1/query` | Full RAG: rewrite → retrieve → rerank → generate | principal · read-owner |
| POST | `/v1/retrieve` | Hybrid retrieval, no generation | principal · read-owner |
| GET | `/v1/chunks` | Fetch chunks by id (context expansion) | principal · read-owner |
| GET | `/v1/collections` | List collections + counts + provenance (owner-filtered) | principal · read-owner |
| POST | `/v1/collections` | Create a collection (private to creator; supplying `embedding`/`chunk` is admin-only) | principal |
| DELETE | `/v1/collections/{id}` | Unregister; `?purge=true` destroys data | owner-or-admin |
| POST | `/v1/collections/{id}/restore` | Replay the Workspace archive for a `dormant`/`lost` collection | owner-or-admin |
| POST | `/v1/collections/{id}/graph` | Submit LLM triple extraction over one archived version | owner-or-admin |
| GET,POST | `/v1/collections/{id}/shares` | List / grant shares (`read` only; `owner` is refused — see below) | owner-or-admin |
| DELETE | `/v1/collections/{id}/shares/{share_id}` | Revoke a share (soft — `revoked_by`/`revoked_at`) | owner-or-admin |
| POST | `/v1/collections/{id}/owner` | Transfer ownership (atomic revoke+grant pair) | owner-or-admin |
| POST | `/v1/ingest` | Async ingest of a server-side path → `job_id` | read-if-shared · write |
| POST | `/v1/ingest/upload` | Multipart upload → stage → ingest | read-if-shared · write |
| GET | `/v1/ingest/{job_id}` | Poll job status + per-item progress | principal |
| GET | `/v1/jobs` | List ingest jobs | admin |
| GET | `/v1/documents` | List indexed documents | principal · read-owner |
| DELETE | `/v1/documents/{doc_id}` | Delete a doc from vector + text legs (own tenant only) | read-if-shared · write |
| GET,POST | `/v1/groups` | List / create RAGStack-native groups (share targets) | principal · member-or-owner |
| GET,DELETE | `/v1/groups/{id}` | View / soft-delete a group | view: member-or-owner · delete: owner-or-admin |
| POST | `/v1/groups/{id}/members` | Add a member | owner-or-admin |
| DELETE | `/v1/groups/{id}/members/{subject}` | Remove a member | owner-or-admin |
| GET | `/v1/graph/entities` | List graph entities (own + public) | principal |
| GET | `/v1/graph/neighbors/{entity}` | Neighbourhood triples (depth 1–5) | principal |
| GET | `/v1/graph/stats` | Entity / relationship counts | principal |
| GET | `/v1/stats/stores` | Per-store counts (vector/text/graph) | principal |
| GET | `/v1/stats/tenants` | Tenant × collection breakdown (owner-filtered) | principal · read-owner |
| GET | `/v1/stats/models` | Per-endpoint liveness, latency, in-flight | admin |
| POST | `/v1/stats/models/benchmark` | On-demand throughput probe | admin |
| GET | `/v1/models/available` | Models assignable per-request | principal |
| GET,POST | `/v1/admin/models/registry` | List / register models | admin |
| PUT,DELETE | `/v1/admin/models/registry/{id}` | Update / remove a model | admin |
| PATCH | `/v1/admin/config/assignments` | Hot-swap llm / reranker assignment (only these two) | admin |
| GET,POST | `/v1/admin/service-accounts` | List / register machine identities (**mints no credential**) | admin |
| POST | `/v1/admin/service-accounts/{subject}/disable` | Soft revoke (fails **open** on a store outage) | admin |
| POST | `/v1/admin/service-accounts/{subject}/enable` | Reverse a disable (never erases the audit pair) | admin |
| PATCH | `/v1/admin/users/{subject}/role` | Grant/revoke `admin` on a bearer identity | admin |
| POST | `/v1/admin/collections/evict` | Run the LRU eviction policy by hand (`need`, `dry_run`) | admin |
| GET,PUT,DELETE | `/v1/admin/log-level` | Read / set / reset this process's log level, no restart (#427) | admin |
| GET | `/v1/config` | Allowlisted config, secrets redacted | admin |
| GET | `/v1/health/deep` | Deep dependency probe + latencies | admin |

**RBAC roles:** `admin` (superuser) · `user` (everything not admin-gated). `researcher` is a
deprecated alias for `user`, normalized at startup with a warning; `engineer`/`manager` were
removed ([ADR-0003](adr/0003-access-control.md)) and are rejected at startup.

**Sharing vs. ownership.** `POST /v1/collections/{id}/shares` is `read`-only in
v1: `permission: owner` is a **400** naming the transfer endpoint (there is
exactly one active owner row per collection, so a handover is a revoke+grant
*pair* that must be atomic), any other permission is a 422, and `grant_option` is
not writable. Ownership therefore moves through `POST /v1/collections/{id}/owner`
alone. Creating a collection can also be closed off entirely for non-admins
(`ALLOW_USER_COLLECTION_CREATE=false`), and each principal may own at most
`MAX_COLLECTIONS_PER_OWNER` (default 5, admins exempt) — see
[ADR-0003](adr/0003-access-control.md) and [ADR-0004](adr/0004-users-groups-shares.md).

**Every response carries `X-Request-Id`** — success and error alike, always
server-generated (§4.7). It is the `Reference:` id a user sees on a failure and
the one field that turns a screenshot into `grep rid=<id>`.

> The `stream` field exists on the query request model, is published in the schema, and is
> **accepted and ignored** — there is no streaming endpoint (#458).

---

## 8. Service scripts (`python/scripts/`)

### 8.1 Ingestion & search CLIs
| Script | Purpose | Key flags |
|---|---|---|
| `ingest_jsonl.py` | Bulk-ingest a JSONL corpus → Qdrant (+ optional ES); streaming, enriching, resumable, concurrent | `--tenant`, `--doc-types`, `--publisher-profile`, `--chunk-method`, `--chunk-size`, `--embedding-api {sidecar,openai}`, `--embedding-url` (multi), `--concurrency`, `--resume`, `--checkpoint`, `--catalog-out`, `--text-backend` |
| `ingest_chunks.py` | Ingest pre-extracted JSON chunks → Qdrant (no enrichment/chunking) | `--collection`, `--tenant`, `--embedding-api`, `--embedding-url` (multi), `--embedding-model`, `--batch-size` |
| `search.py` | Embed a query, vector-search Qdrant, optional payload filter; tenant-scoped | `--collection`, `--tenant`, `--top-k`, `--filter KEY=VALUE`, `--json` |
| `verify_doi_pubmed.py` | Data-QA: validate sampled catalog DOIs/titles against PubMed E-utilities | `--sample`, `--email`, `--min-ratio`, `--report` |

### 8.2 Eval / benchmark harnesses (`python/scripts/eval/`)
| Script | Purpose |
|---|---|
| `chunking_compare_7way.py` | Ingest one deterministic subset **7 ways**; report structure, overflow, cost, and known-item retrieval quality (recall/MRR/nDCG, hybrid + rerank) |
| `chunking_compare.py` | 3-way (fixed/sentence/semantic) variant of the above |
| `scifact_chunk_eval.py` | SciFact (BEIR) passage-level benchmark with graded qrels — nDCG@10 / recall@{10,20,100} / MAP + bootstrap CIs |
| `g1_library_sweep.py` | G1 retrieval sweep over a built library (see [`g1-retrieval-protocol.md`](g1-retrieval-protocol.md)) |
| `chunk_one.py` | Chunk a single document one way and emit its structure stats |
| `aggregate_stats.py` | Fold per-arm stats files into one comparison table |
| `_stats.py` | Shared stats layer (paired-bootstrap CIs, pairwise diff CIs, Wilcoxon + Holm), no scipy |

The four one-off **performance** benchmarks that answered the semantic-ingest cost
question — `bge_gpu_bench.py`, `embed_speed.py`, `breakpoint_model_compare.py`,
`profile_semantic_cpu.py` — are not part of this harness and now live beside their
write-up, in
[`reports/semantic-chunking-experiments/`](../reports/semantic-chunking-experiments/README.md).
Nothing imports them and no workflow runs them; they are kept as reproducers because a
conclusion is only as durable as the hardware it was measured on.

---

## 9. Extension points

Every stage is a `Protocol`, so extending the system means implementing an interface and
selecting it by config — not editing the pipeline. Most live in
`python/ragstack/protocols.py`; the three that ship with their subsystem are noted.

| To add… | Implement | Defined in | Selected by |
|---|---|---|---|
| A file type | `DocumentLoader` | `protocols.py` | extension, via `LoaderRegistry` |
| A chunking strategy | `Chunker` | `protocols.py` | `CHUNK_METHODS` registry + `chunk_method` |
| An embedding backend | `Embedder` | `protocols.py` | `make_embedder(api=…)`, or add an endpoint to the pool |
| A vector / text / graph store | `VectorStore` / `TextIndex` / `GraphStore` | `protocols.py` | config backend selection |
| A reranking strategy | `Scorer` | `protocols.py` | reranker assignment |
| A query rewriter | `QueryRewriter` | `protocols.py` | `rewrite_strategies` |
| An identity source | `IdentityProvider` | `identity/base.py` | `identity/factory.py` |
| A collection registry backend | `CollectionStore` | `collection_store.py` | `COLLECTION_STORE_BACKEND` |
| An ingest execution mode | `IngestBackend` | `ingestion/backends.py` | `INGEST_BACKEND` |

---

## 10. Where to look next

| For | Read |
|---|---|
| Per-capability internals, algorithms, 33 diagrams | [ARCHITECTURE-DEEP-DIVE.md](ARCHITECTURE-DEEP-DIVE.md) |
| Why a decision was made | [ADR index](adr/README.md) |
| The Go serving plane and its phase-1 plan | [ADR-0016](adr/0016-go-serving-plane.md), [design/go-api-phase1.md](design/go-api-phase1.md) |
| Proposed data-plane changes | [ADR-0012](adr/0012-document-chunk-registry.md), [ADR-0013](adr/0013-collection-owns-its-data.md), [ADR-0014](adr/0014-backups-and-eviction.md), [ADR-0015](adr/0015-loads-build-new-stores.md) |
| Design intent and milestones | [SPEC.md](../SPEC.md) |
| Current state, TODOs, checkpoints | [STATUS.md](../STATUS.md) |
| HTTP reference | [API.md](API.md) |
| Ingest paths and when to use each | [ingest-paths.md](ingest-paths.md) |
| Model registry design | [model-registry.md](model-registry.md) |
| User-owned libraries (deferred design, superseded by ADR-0003) | [libraries-spec.md](libraries-spec.md) |
| Running it somewhere | [DEPLOYMENT.md](DEPLOYMENT.md) |
