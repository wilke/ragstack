# RAGStack API Reference

HTTP API for the RAGStack Retrieval-Augmented Generation platform. The surface is
defined contract-first in [`contracts/openapi.yaml`](../contracts/openapi.yaml)
(OpenAPI 3.1) with JSON Schemas under `contracts/schemas/`; that contract is
authoritative and the server conforms to it.

The API is **Python** (FastAPI), default port **8000**. Interactive docs are served at
`/docs` (Swagger UI) and `/redoc`.

> **Set `BASE` before running anything below.** The examples use `"$BASE"`, deliberately
> without a default, because the obvious default is dangerous: on the deployment host
> `http://localhost:8000` is the **legacy production API**, and the examples in this file
> create collections, grant shares, transfer ownership and ingest documents. A copy-pasted
> command with no `BASE` set is a production write.
>
> ```bash
> # the public gateway — <tenant> is dev | demo | asm-next | lucid-next
> export BASE=https://www.bv-brc.org/ragstack/dev/api
>
> # or a server you started yourself — no gateway, no prefix
> export BASE=http://127.0.0.1:$PORT                       # not :8000 — see above
>
> curl -s "$BASE"/health                                   # {"status":"ok"}, no credential
> ```
>
> **`/ragstack/<tenant>/api` is not part of the API.** It is the gateway's routing prefix,
> stripped before the request reaches the app, which only ever sees `/health` and `/v1/…` —
> exactly the paths a direct call uses. Nothing in this document, the contract or the router
> knows the prefix exists: it belongs inside `$BASE`, never inside a route.
>
> The one place it appears in a *response* is `/docs` and `/openapi.json`, whose absolute
> URLs the app rebuilds from `X-Forwarded-Prefix` — or from `ROOT_PATH` when that is pinned
> (#332). That is what makes the interactive docs resolve through the gateway rather than
> 404.

---

## Authentication & tenancy

Auth is an API key passed in the **`X-API-Key`** header. The key maps to a
**tenant** server-side (via `API_KEY_TENANTS`); the tenant is **never** taken from
the request body, so a client cannot widen its own scope.

With an identity provider enabled (`IDENTITY_PROVIDER=bvbrc|oidc`) an end user
may instead present an **`Authorization`** credential; the tenant is then
`{issuer}:{subject}`. Presenting both in one request is a **400**. The two are
interchangeable everywhere, **including `/v1/admin/*`**: the role gate tests the
authenticated principal's role, not which header produced it, so a bearer
identity that an admin source names reaches every admin route (see
[PATCH /v1/admin/users/{subject}/role](#patch-v1adminuserssubjectrole--bearer-admins)).

- **Reads** (`/v1/query`, `/v1/retrieve`, `/v1/documents`, graph) return the
  caller's own tenant **plus** the shared world-readable **`public`** tenant.
- **Writes/deletes** (`/v1/ingest/upload`, `/v1/ingest`, `DELETE /v1/documents/...`)
  affect only the caller's own tenant. Naming a server-side path on
  `/v1/ingest` additionally takes the `admin` role — see
  [POST /v1/ingest](#post-v1ingest).

**Collection ownership** (ADR-0003 §2, ADR-0004). On top of the per-chunk tenant
filter above, every collection carries an owner and is gated at resolution by the
one authorization seam (`resolve_access`):

- A **new** collection (`POST /v1/collections`) is **private to its creator** —
  the creator is its owner; nobody else can read it until it is shared. Sharing a
  `read` grant (or a `public` grant) re-opens it.
- **Pre-existing (legacy)** collections — those whose durable spec records **no
  creator** — are **backfilled** at startup as owned by `ACL_BACKFILL_OWNER`
  (default `legacy:admin`) **plus `read` to `public`**, so they stay
  world-readable exactly as before ownership existed. A collection whose spec
  *does* record a creator is never published: if its owner row is missing (a
  crash, or a restart of a non-durable ACL backend) the backfill **repairs** it
  to the recorded creator and it stays private. The backfill is idempotent (runs
  every boot, each ACL row keyed on its own history — a revoked row is never
  resurrected, so un-publishing sticks) and ownership is reassignable.
- **Reads** need owner, an active read grant, or the `public` grant; a denied read
  is a **404** (indistinguishable from an unknown id, so a private collection's
  existence isn't leaked).
- **Ingest into a named (non-default) collection** is **owner-or-admin** (write
  shares are deferred): a caller who can *read* the collection but not write it
  gets a **403**; one who cannot read it gets the same **404** as an unknown id —
  a 403 there would make the write endpoints an existence oracle for private
  collections.
- **An omitted `collection` is resolved per caller, not per registry** (#422,
  #453). On ingest (`POST /v1/ingest`, `POST /v1/ingest/upload`) the target is
  the caller's **writable** default: their [visible listing](#get-v1collections)
  narrowed to what they may write, then the same pick — the registry pointer
  when it survives, else the first entry in listing order. Two refusals, and
  **neither names a collection id** (naming one would make the refusal an
  existence oracle for a collection the caller was never shown):
  - **403** `no collection accepts your uploads: name a collection you own
    explicitly in 'collection', or create your own (POST /v1/collections)` —
    the caller can read something but write nothing.
  - **404** `no collection is accessible to this caller` — the caller can read
    nothing at all. Byte-identical to the read paths' refusal, and the same
    state in which `GET /v1/collections` reports `default: ""` with an empty
    `collections`.

  An **explicitly named** id never enters that picker: it stays
  403-if-readable / 404-if-not, so no request is ever silently rerouted from the
  collection the caller chose to one the server did.
- **The read exemption keys on the shared-surface flag, never on the pointer.**
  Both ingest branches and `DELETE /v1/documents/{doc_id}` authorize with
  `read` when the resolved entry **is the legacy shared surface**
  (`is_shared_surface`) and `write` otherwise — because there the per-chunk
  tenant stamp, not collection ownership, isolates writers (each write/delete
  only ever touches the caller's own tenant's chunks). It is deliberately *not*
  keyed on "is this what `default` points at": aim the pointer at a genuinely
  owned collection (#276) and a pointer-keyed exemption would let any reader of
  it ingest into somebody else's corpus just by omitting `collection`.
- **`DELETE /v1/collections/{id}`** also **revokes every ACL row** of the
  collection (softly — audit history survives), so a later collection reusing
  the same id never inherits the deleted one's owner row or `public` grant.
- **`DELETE /v1/collections/{id}`** is **owner-or-admin** — no longer admin-only:
  a user manages its own private collections. `admin` bypasses every check (a
  named, logged branch), for purge/migration/support.
- **Ownership is transferable, not grantable**: `POST /v1/collections/{id}/owner`
  atomically revokes the current owner row and grants ownership to another user
  (exactly one active owner row per collection). The outgoing owner **loses
  access** — their row is soft-revoked and no replacement `read` grant is minted;
  the response says so explicitly. See
  [POST /v1/collections/{id}/owner](#post-v1collectionsidowner).
- When authentication is unconfigured (keyless dev), collection-ownership
  enforcement is a no-op — the open dev path, exactly as tenant auth is; production
  (`REQUIRE_DURABLE_BACKENDS`) forbids keyless and requires a durable ACL store
  (`USER_STORE_BACKEND` ≠ `memory`).
- An authorization-store outage is a **503** (fail closed) — never a silent allow.
- A key absent from the map resolves to the `default` tenant. If no API keys are
  configured at all (dev mode), requests are unauthenticated and use `default`.
- A request with an unknown key returns **401**.

```bash
curl -s "$BASE"/v1/query \
  -H 'X-API-Key: <your-key>' -H 'Content-Type: application/json' \
  -d '{"query": "..."}'
```

`/health` is open (no key required). All `/v1/*` routes require the header when
keys are configured.

---

## Endpoints

All **61** operations in the contract. "Gate" is the authorization the route
applies on top of authentication; *authenticated* means any valid credential of
either kind. Rows without a link are covered in [Operations &
admin](#operations--admin).

| Method | Path | Gate | Summary |
|---|---|---|---|
| GET | [`/health`](#get-health) | **open** — no credential | Liveness check |
| POST | [`/v1/query`](#post-v1query) | authenticated | Full RAG: rewrite → retrieve → rerank → generate |
| POST | [`/v1/retrieve`](#post-v1retrieve) | authenticated | Retrieve chunks only (no answer): rewrite → retrieve → rerank |
| GET | [`/v1/chunks`](#get-v1chunks) | authenticated | Fetch chunks by id (client-side context expansion) |
| GET | [`/v1/prompt-templates`](#prompt-templates) | authenticated | The templates this tenant offers for `/v1/query` generation |
| GET | [`/v1/collections`](#get-v1collections) | authenticated (**owner-filtered**) | List readable collections + the caller's `default` |
| POST | [`/v1/collections`](#post-v1collections) | authenticated; **admin** for `embedding`/`chunk`, or if `ALLOW_USER_COLLECTION_CREATE=false` | Create a collection |
| DELETE | [`/v1/collections/{id}`](#delete-v1collectionsid) | owner-or-admin | Unregister a collection, optionally purging its data |
| POST | [`/v1/collections/{id}/restore`](#post-v1collectionsidrestore) | owner-or-admin, **bearer only** | Restore a dormant collection from its Workspace archive |
| POST | [`/v1/collections/{id}/graph`](#post-v1collectionsidgraph) | owner-or-admin, **bearer only** | Extract the knowledge graph of one archived version |
| GET | [`/v1/collections/{id}/shares`](#collection-shares) | owner-or-admin | List a collection's shares + owner |
| POST | [`/v1/collections/{id}/shares`](#collection-shares) | owner-or-admin | Grant a read share (or publish via `@public`) |
| DELETE | [`/v1/collections/{id}/shares/{share_id}`](#collection-shares) | owner-or-admin | Revoke a share (un-publish) |
| POST | [`/v1/collections/{id}/owner`](#post-v1collectionsidowner) | current-owner-or-admin | Transfer ownership to another user |
| POST | [`/v1/groups`](#groups) | authenticated (owns what it creates) | Create a group |
| GET | [`/v1/groups`](#groups) | authenticated | List the groups the caller owns or belongs to |
| GET | [`/v1/groups/{id}`](#groups) | owner-or-member (non-member 404) | Group details + members |
| DELETE | [`/v1/groups/{id}`](#groups) | owner-or-admin (`public` not deletable) | Delete a group |
| POST | [`/v1/groups/{id}/members`](#groups) | owner-or-admin | Add a member |
| DELETE | [`/v1/groups/{id}/members/{subject}`](#groups) | owner-or-admin | Remove a member |
| GET | [`/v1/grading/batches`](#grading) | authenticated (admin: all; else the batches naming the caller) | List grading batches — also the probe for whether grading is implemented |
| POST | [`/v1/grading/batches`](#grading) | **admin** | Create a read with its tasks inline |
| GET | [`/v1/grading/batches/{id}`](#grading) | admin-or-reader (else 404) | Batch status + per-reader progress counts (never verdicts) |
| DELETE | [`/v1/grading/batches/{id}`](#grading) | **admin** (reader 403, else 404) | Delete a batch and everything under it |
| GET | [`/v1/grading/batches/{id}/tasks`](#grading) | admin-or-reader (else 404) | The tasks in **the caller's own seeded order**, with the caller's own verdicts |
| POST | [`/v1/grading/batches/{id}/adjudicate`](#grading) | **admin** (reader 403, else 404) | Freeze the readers' rows; open adjudication |
| GET | [`/v1/grading/batches/{id}/export`](#grading) | **admin** (reader 403, else 404); batch not `open` | The scorer's CSVs + JSON, in one envelope |
| GET | [`/v1/grading/tasks/{id}`](#grading) | admin-or-reader (else 404) | One task, with the caller's own verdict |
| PUT | [`/v1/grading/tasks/{id}/verdict`](#grading) | reader (admin non-reader 403, else 404); batch `open` | Save/overwrite the caller's own verdict |
| GET | [`/v1/grading/tasks/{id}/verdicts/{reader}`](#grading) | own row; any row for an admin once not `open`; else 404 | One reader's verdict row |
| PUT | [`/v1/grading/tasks/{id}/adjudication`](#grading) | **admin** (reader 403, else 404); batch `adjudicating` | Save/overwrite the joint-read verdict |
| POST | [`/v1/ingest`](#post-v1ingest) | **admin** for a server-side path (`INGEST_BACKEND=local`); under `INGEST_BACKEND=gowe` a **bearer**, owner-or-admin on the named collection | Ingest a path or Workspace reference (async job) |
| POST | [`/v1/ingest/upload`](#post-v1ingestupload) | authenticated; owner-or-admin on a named collection; **bearer** under `INGEST_BACKEND=gowe` | Upload files for ingestion (multipart, async job) |
| GET | [`/v1/ingest/{job_id}`](#get-v1ingestjob_id) | authenticated | Poll ingest job status |
| GET | [`/v1/documents`](#get-v1documents--delete-v1documentsdoc_id) | authenticated | List indexed documents (paginated) |
| DELETE | [`/v1/documents/{doc_id}`](#get-v1documents--delete-v1documentsdoc_id) | `write` on the resolved collection — `read` on the legacy shared surface | Delete a document + its chunks |
| GET | [`/v1/graph/entities`](#get-v1graphentities--get-v1graphneighborsentity--get-v1graphstats) | authenticated | List knowledge-graph entities (`?limit=`) |
| GET | [`/v1/graph/neighbors/{entity}`](#get-v1graphentities--get-v1graphneighborsentity--get-v1graphstats) | authenticated | Entity neighborhood triples (`?depth=`, ≤ 5) |
| GET | [`/v1/graph/stats`](#get-v1graphentities--get-v1graphneighborsentity--get-v1graphstats) | authenticated | KG entity/relationship counts (tenant-scoped) |
| GET | [`/v1/models/available`](#get-v1modelsavailable) | authenticated | Models assignable per-request as `llm` / `reranker` |
| GET | [`/v1/stats/stores`](#operations--admin) | authenticated (scoped to readable tenants) | Per-store chunk/document counts |
| GET | [`/v1/stats/tenants`](#get-v1statstenants) | authenticated (`policy` admin-only) | Who am I: identity, reach, tenant × collection counts |
| GET | [`/v1/stats/models`](#operations--admin) | **admin** | Model endpoint reachability, latency, pool health |
| POST | [`/v1/stats/models/benchmark`](#operations--admin) | **admin** | Short, bounded embedding/LLM throughput probe |
| GET | [`/v1/config`](#operations--admin) | **admin** | Allowlisted effective configuration (no secrets) |
| GET | [`/v1/health/deep`](#get-v1healthdeep) | **admin** | Per-dependency health probe with latencies |
| GET | [`/v1/jobs`](#get-v1jobs) | **admin** | Recent ingest jobs (`source` can carry a path) |
| GET | [`/v1/admin/log-level`](#get--put--delete-v1adminlog-level) | **admin** | The log level in effect in this process |
| PUT | [`/v1/admin/log-level`](#get--put--delete-v1adminlog-level) | **admin** | Change it live, optionally with a TTL auto-revert |
| DELETE | [`/v1/admin/log-level`](#get--put--delete-v1adminlog-level) | **admin** | Drop the override, return to the configured level |
| GET | [`/v1/admin/models/registry`](#operations--admin) | **admin** | Registered models + hot-swappable assignments |
| POST | [`/v1/admin/models/registry`](#operations--admin) | **admin** | Register a model (SSRF-checked `base_urls`) |
| PUT | [`/v1/admin/models/registry/{model_id}`](#operations--admin) | **admin** | Replace a registered model |
| DELETE | [`/v1/admin/models/registry/{model_id}`](#operations--admin) | **admin** | Remove a registered model |
| PATCH | [`/v1/admin/config/assignments`](#operations--admin) | **admin** | Assign models to hot-swappable tasks, applied live |
| POST | [`/v1/admin/collections/evict`](#operations--admin) | **admin** | Evict k LRU archived collections (`?dry_run=`) |
| POST | [`/v1/admin/service-accounts`](#service-accounts) | **admin** | Register a machine identity |
| GET | [`/v1/admin/service-accounts`](#service-accounts) | **admin** | List registered service accounts |
| POST | [`/v1/admin/service-accounts/{subject}/disable`](#service-accounts) | **admin** | Soft-revoke an account's key |
| POST | [`/v1/admin/service-accounts/{subject}/enable`](#service-accounts) | **admin** | Re-enable a disabled account |
| PATCH | [`/v1/admin/users/{subject}/role`](#patch-v1adminuserssubjectrole--bearer-admins) | **admin** | Grant/revoke the admin role for a federated user |

Everything under `/v1/admin/*`, plus `/v1/config`, `/v1/health/deep`,
`/v1/jobs`, `/v1/stats/models` and the benchmark, tests the **authenticated
principal's role** — not which header carried it, so a bearer identity an admin
source names reaches every one of them.

### GET /health

```bash
curl -s "$BASE"/health
# {"status": "ok"}
```

### POST /v1/query

Full pipeline: optionally expand the query (rewrite strategies), hybrid-retrieve
per variant, RRF-fuse, optionally cross-encoder rerank, then generate a grounded
answer. When no LLM is configured the `answer` is a retrieval-only placeholder
(sources are still returned). Generation/rewrite/rerank failures **degrade
gracefully** (HTTP 200 with sources) rather than erroring.

**Request** (`QueryRequest`)

| Field | Type | Default | Notes |
|---|---|---|---|
| `query` | string | — | **required** |
| `top_k` | int | 5 | results to return |
| `rewrite_strategies` | string[] | `["passthrough"]` | also `multiquery`, `hyde` (LLM-backed; ignored if no LLM). The original query is always retrieved; each variant is retrieved too and RRF-fused, and the rerank runs once against the **original** query. An unknown strategy, an unavailable one or a failing rewriter is skipped — never an error. A repeated name runs once; at most 8 entries (more → `422`). Each LLM-backed strategy costs one LLM call per request, made sequentially. Same field on [`/v1/retrieve`](#post-v1retrieve) |
| `filters` | object | `{}` | metadata equality filters (ANDed); see [Metadata & filtering](#metadata--filtering) |
| `use_graph` | bool | true | include the knowledge-graph retrieval leg |
| `stream` | bool | false | **accepted and ignored** — no streaming is implemented and no response differs (#458). Do not build on it |
| `collection` | string \| null | null | registry collection id to query; null (or the reserved pointer name `"default"`, which #276 makes equivalent to omitting) = **[the caller's default collection](#get-v1collections)** — the id `GET /v1/collections` advertises as `default`, not the global registry pointer. Unknown **or unreadable** → `404`; no readable collection at all → `404` naming no id |
| `collections` | string[] \| null | null | [multi-collection fused retrieval](#multi-collection-retrieval-collections) (issue #253): 1–5 unique registry ids to query together; mutually exclusive with `collection` (both, more than 5, duplicates or `[]` → `422`). Every id is resolved and read-authorized before any retrieval runs: one unknown/unreadable → `404`, one dormant → `503` + `Retry-After`, for the whole request |
| `retrieval_mode` | `hybrid` \| `vector` \| `bm25` | `hybrid` | which retrieval legs run: dense + BM25 fused, dense only, or keyword only. Graph leg is orthogonal (`use_graph`) |
| `rerank` | bool \| null | null | force the cross-encoder on/off for this request; null keeps the server setting (rerank iff a reranker is configured) |
| `rerank_candidates` | int \| null | null | candidate-pool depth fed to the reranker; null = `max(top_k, RERANK_CANDIDATES)`. With `collections` each leg fetches this many and the fused union is cut to it before the single rerank — per-collection recall into the pool is ~`rerank_candidates / N` under RRF interleaving; raise it for more |
| `context_window` | int (0–3) | 0 | server-side [context expansion](#context-expansion-context_window): walk each returned source's `prev_chunk_id` / `next_chunk_id` this many hops each way and attach the neighbours as the source's `context`. `0` = off (response unchanged); above `3` → `422` |
| `exclude_boilerplate` | bool | false | drop chunks the ingester stamped `metadata.is_boilerplate` — reference lists, licence footers, acknowledgements — from retrieval (#597). See [Excluding boilerplate](#excluding-boilerplate-exclude_boilerplate) |
| `llm` | string \| null | null | registered model id to generate with, this request only (`GET /v1/models/available`); unknown → 404, wrong task → 400 |
| `reranker` | string \| null | null | registered model id to rerank with, this request only |
| `rerank_required` | bool | false | strict rerank for evaluation runs: only the first-choice reranker may rank this response (the configured primary — never its sidecar fallback — or the `reranker` override). It waits through the reranker's `429`/`503` (`Retry-After`, default 5 s, clamped 1–30 s, at most `RERANKER_STRICT_MAX_WAIT` in total) and otherwise fails with **`503`** `reason: rerank_unavailable`; nothing is served from the fused order. With no active reranker (disabled on the server, or `rerank: false`) → `400`. See [Which reranker answered](#which-reranker-answered-reranker_model-rerank_required) |

**Response** (`QueryResponse`): `{ answer, sources[], rewritten_queries[] }`. Each
source is `{ doc_id, chunk_id, content, score, metadata, context?, collection? }`; on API-ingested and
current bulk-loaded corpora `metadata` carries `chunk_index`, `prev_chunk_id` and
`next_chunk_id` for client-side [context expansion](#get-v1chunks). `context` is
present only when the request set `context_window > 0` and at least one neighbour
is visible — see [Context expansion](#context-expansion-context_window).
`collection` is present only on a `collections` request — the registry id the
source came from.

`degraded` (#748, #751) is present **only when a stage fell back**: an array of
`{ component, reason }` with `component` one of `rerank`, `generation`,
`rewrite`, `embedding` (`graph` and `context` are reserved; `vector` and `text` are
the Go API's opt-in partial retrieval legs, below) and `reason` the exception class
plus the first line of its message (≤ 200 chars, URL credentials removed). It
is omitted — never an empty array — when nothing degraded, so an undegraded
response is byte-identical to one from a server that predates the field. The
request still succeeded and every result is real; it is the **quality** that is
not what this server normally produces: with `rerank` the `sources` are in the
fused (RRF) order and each `score` is an RRF score (≈0.01–0.1) rather than a
cross-encoder relevance (≈0–1) — the #748 signature a caller could previously
only guess from the score range; with `generation` the `answer` is the
`[answer generation failed]` placeholder; with `rewrite` a strategy that raised
was skipped (named in `reason`) so fewer variants were retrieved; with
`embedding` the query was longer than the collection's embedding input limit
under `EMBEDDING_INPUT_OVERFLOW=warn` — it was embedded unchanged and the
embedding service will have cut it, so the vector leg ranked a truncated query
(`reason` = `embedding_input_too_long: chars=<N> limit=<M>[ collection=<id>]; …`,
see [Embedding input policy](#embedding-input-policy-extra-body-normalisation-length-guard)). Treat it as a
quality signal, not an error: an eval harness should not compare a degraded run
against an undegraded one. No LLM configured is the server's normal, not a
fallback, and is not reported here.

**Partial retrieval legs (`vector`, `text`).** Two more `component` values exist
in the contract since go-api-phase1 step P21. A server started with
`QUERY_PARTIAL_LEGS=true` — a Go API setting, default `false`; the Python API has
no such mode and never emits either value — answers a `hybrid` request that lost
exactly one of its two legs (`vector`: the query embedding or the vector-store
search; `text`: the BM25 search) with `200`, the `sources` built from the
surviving leg alone, and `degraded: [{component: "vector" | "text", reason}]`
where `reason` is exactly `timeout`, `unreachable` or `error`. One entry per
component at most; both can appear when different collections lost different
legs. With the setting off, when both legs fail, or when `retrieval_mode` is
`vector` or `bm25`, a failed leg is the store-unavailable `503` as before.

**Capacity `503` (tenant concurrency limit).** `POST /v1/query`,
`POST /v1/retrieve` and `GET /v1/chunks` share a per-tenant concurrency limit
(`TENANT_MAX_CONCURRENCY`). A server that also bounds the wait for a slot
(`TENANT_QUEUE_WAIT_SECONDS`, Go API) refuses a request that waited that long
with `503`, body `{"detail": "tenant concurrency limit reached; retry later"}`
(no `reason`, no `request_id`) and `Retry-After` of at least 1 second. The
Python API queues without bound and never answers it.

`reranker_model` names the model that actually reranked the response — see
[Which reranker answered](#which-reranker-answered-reranker_model-rerank_required).

```bash
curl -s "$BASE"/v1/query \
  -H 'X-API-Key: kp' -H 'Content-Type: application/json' \
  -d '{"query": "how do viruses evade innate immunity?", "top_k": 5}'
```

### POST /v1/retrieve

Same retrieval (query expansion + hybrid + optional rerank) but no answer
generation — `/v1/retrieve` never writes an answer.

**Request** (`RetrieveRequest`): `query` (required), `top_k` (5), `filters` (`{}`),
`use_graph` (true), plus the same `rewrite_strategies`, `collection`, `collections`,
`retrieval_mode`, `rerank`, `rerank_candidates`, `context_window`,
`exclude_boilerplate`, `reranker` and `rerank_required` fields as `/v1/query`,
and one of its own:

| Field | Type | Default | Notes |
|---|---|---|---|
| `include_symbol_glossary` | bool | false | return each source's [symbol glossary](#symbol-glossary-include_symbol_glossary) as `symbol_glossary` — on **every** source, `""` when the chunk has none. `false` = response unchanged (no key). `/v1/retrieve` only |

**Response**
(`RetrieveResponse`): `{ sources[], reranker_model?, degraded? }` — `degraded`
and `reranker_model` exactly as on `/v1/query` (no `generation` entry, since
nothing generates here).

`rewrite_strategies` (#750) runs exactly what `/v1/query` runs before generation:
expand the query (`multiquery` paraphrases, a `hyde` hypothetical passage),
retrieve each variant, RRF-fuse across variants (and across collections with
`collections`), rerank **once against the original query** — never against a
HyDE passage — cut to `top_k`, then apply `context_window`. The default
`["passthrough"]` leaves the response byte-identical to a request without the
field. Unknown or unavailable strategies (no LLM configured) and a failing
rewriter are skipped, as on `/v1/query`; a repeated name runs once (silently
de-duplicated, not rejected). Each LLM-backed strategy costs one LLM call per
request, made sequentially, and the list holds at most 8 entries — more, or a
type violation (e.g. a string instead of a list), is a `422`. Cost of the
rerank pool: `rerank_candidates` (the depth) is fetched per variant, so with V
rewritten variants on one collection the reranker sees the fused union of each
variant's candidates — up to (1+V)×depth — whereas a multi-collection
(`collections`) union is cut to depth before the rerank. The variants are not echoed — `RetrieveResponse`
has no `rewritten_queries`. The expansion is timed as `rewrite_ms` on the
request's summary line (`expand_ms` there is context expansion). The Go
implementation accepts the field and ignores it: Go has no rewriters.

```bash
curl -s "$BASE"/v1/retrieve \
  -H 'X-API-Key: kp' -H 'Content-Type: application/json' \
  -d '{"query": "mechanisms of antibiotic resistance", "top_k": 10,
       "filters": {"doc_type": "article"}}'

# expansion + rerank without generation: a HyDE passage in the paper's
# vocabulary reaches answers written as symbols; the rerank still scores
# against the original question
curl -s "$BASE"/v1/retrieve \
  -H 'X-API-Key: kp' -H 'Content-Type: application/json' \
  -d '{"query": "mean droplet radius", "top_k": 10,
       "rewrite_strategies": ["hyde"]}'
```

### Which reranker answered (`reranker_model`, `rerank_required`)

A server can run a **chain** of rerankers (`RERANKER_PROVIDER=vllm`): the model
router's reranker first (e.g. Nemotron), the local bge sidecar second, the fused
(RRF) order last. Every reranked response says which model ranked it:

* `reranker_model` — the configured primary's served model id, the fallback's
  model when it stood in, or the registry reranker's `model` for a `reranker`
  override. **Omitted** when no rerank happened (reranking disabled,
  `rerank: false`, an empty pool, or the fused order after every reranker
  failed), so a response without reranking is byte-identical to before.
  *Release note:* a response that **was** reranked now carries this key.
* `degraded` — a fallback to the second reranker **is** a degradation:
  `{component: "rerank", reason: "<primary's error>; reranked by <fallback model>"}`,
  or `"primary reranker skipped (circuit open); reranked by <fallback model>"`
  while the primary's circuit breaker is open. Both failing is the usual
  fused-order entry. An evaluation that stops on `degraded` stops on either.

`rerank_required: true` is for evaluation runs that must be ranked by the
primary and nothing else. It bypasses the circuit breaker, waits through the
primary's `429`/`503` (`Retry-After`) up to `RERANKER_STRICT_MAX_WAIT` seconds
in total, and otherwise answers:

```json
HTTP/1.1 503
{"detail": "reranker nvidia/Nemotron-3.5-Rerank-8B-BF16 unavailable: RerankerHTTPError: reranker answered HTTP 401 (authentication_error) request_id=…",
 "reason": "rerank_unavailable", "request_id": "3f9c…"}
```

A strict success carries no `degraded` rerank entry and its `reranker_model` is
the primary. Operators: see [docs/model-registry.md § Nemotron as the default
reranker](model-registry.md#nemotron-as-the-default-reranker).

### Multi-collection retrieval (`collections`)

`collections: [id, …]` on `/v1/query` and `/v1/retrieve` (issue #253) searches
several registry collections in one request — the open-access corpus next to
the main one, or "everything I can see". Semantics:

- **Resolution first.** Every id goes through the registry, the tenant
  allowlist and the read seam (`enforce_access(read)`) in request order
  *before any retrieval runs*. The first refusal answers the whole request —
  no partial answers: unknown or unreadable → `404` (leak-safe, exactly as the
  singular form); a `dormant`/`restoring` member → `503` + `Retry-After` (the
  dormant member's restore is submitted as the caller, as a single-collection
  read would; nothing else runs — a request with two dormant members restores
  them one retry at a time); a `lost` member → `409`. Two ids resolving to the
  same collection → `422`.
- **One leg per collection, never one many-valued filter.** Each member is
  retrieved by its own already-collection-scoped retriever, at the same
  per-leg candidate depth the singular path uses, all legs concurrently. The
  legs are fused with RRF (ties resolve in request order), the union is cut
  to `rerank_candidates` and **reranked once**, then cut to `top_k`. A many-valued store filter (`collection IN […]`) is never used on
  the vector/BM25 stores (#199, #354); the knowledge-graph leg, where one is
  wired, is one entity match across the members (exact on Neo4j) followed by
  one neighbourhood query per matched entity (at most `graph_query_entity_max`,
  #349), with one pseudo-chunk budget shared across them, not one per member.
- **Provenance.** Every source carries `collection` — the registry id it came
  from. A document present in two collections appears once per collection,
  each copy stamped with its own id (they share a `chunk_id`, not a
  collection). `context_window` neighbours are fetched per source from *its*
  collection with that collection's scope.
- **Cap.** 1–5 unique ids (`maxItems: 5`, the per-owner collection quota);
  mutually exclusive with `collection`. `collections: ["x"]` is byte-for-byte
  `collection: "x"` plus the stamp.

```bash
curl -s "$BASE"/v1/retrieve \
  -H 'X-API-Key: kp' -H 'Content-Type: application/json' \
  -d '{"query": "efflux pumps and multidrug resistance", "top_k": 5,
       "collections": ["open-access", "my-notes"]}'
# {"sources":[{"doc_id":"…","chunk_id":"…","content":"…","score":0.0328,
#              "metadata":{…},"collection":"open-access"}, …]}
```

### Excluding boilerplate (`exclude_boilerplate`)

A third of a real collection can be the paper's own bibliography. Those passages
are lexically *about* everything (a reference list names every topic in the
field) and substantively about nothing, and they carry the **source paper's own
numbered citations** — which is how an extraction run came back citing `[70]`
when the prompt declared sources `1..50`. The model was not hallucinating; it
read `70.` out of a retrieved bibliography. No prompt can win that, because the
reference list *is* the source (issue #597).

`exclude_boilerplate: true` keeps those chunks out of retrieval:

```bash
curl -s "$BASE"/v1/retrieve \
  -H 'X-API-Key: kp' -H 'Content-Type: application/json' \
  -d '{"query": "NS1 and endothelial permeability", "top_k": 10, "exclude_boilerplate": true}'
```

What it does, precisely:

* It reads `metadata.is_boilerplate`, stamped at ingest by
  `ingestion/boilerplate.py` for reference / licence / acknowledgement chunks.
* **The stamp is a presence flag, not a boolean.** It is written only when the
  answer is *true*. Measured: `oa-dev` 67 stamped of 24,263, `Dengue` 133 of
  382, `asm-semantic` 0 of 6,718,269 — and **not one chunk anywhere is stamped
  `false`**. So the condition is "not stamped true". Do not try to express this
  yourself as `filters: {"is_boilerplate": false}`: that matches **nothing** and
  returns an empty result set for the whole corpus.
* A chunk with **no stamp is kept**, so a collection whose chunks were never
  flagged is completely unaffected.
* It is applied as a native store condition (Qdrant `must_not` / Elasticsearch
  `bool.must_not`) on every leg, so the store prunes before scoring and `top_k`
  is honoured **exactly** — the slots a reference-list chunk would have taken are
  refilled from further down the same pool, not left short.
* It also applies to the neighbours attached by `context_window`, so a body chunk
  cannot smuggle the bibliography in as `context`.
* Graph-leg pseudo-chunks carry no stamp and are unaffected.

**Default is `false`** — retrieval is unchanged for every caller that does not
ask. To reach reference-list chunks deliberately, leave it off (and, if you want
only them, `filters: {"section": "references"}`).

Note that this does **not** make an extraction's citation column trustworthy on
its own: markers like `(55)` or `(3, 5)` also appear in ordinary **body** text as
the source paper's in-text citations, and nothing pattern-based separates them
from list enumerators. That is a separate defect; this flag only removes the
bibliography passages themselves.

### Symbol glossary (`include_symbol_glossary`)

At ingest every chunk gets a **symbol glossary** (#754): the definitions, copied
from its own document, of the symbols and quantities it uses — one
`<symbol> — <definition>` line each, e.g. `Qb — the breathing flow rate`. It is
indexed as its own BM25 field and read by the reranker, but it is never part of
`content` and `/v1/retrieve` never returned it. `include_symbol_glossary: true`
(`/v1/retrieve` only — not on `/v1/query`) puts it on the response:

```bash
curl -s "$BASE"/v1/retrieve \
  -H 'X-API-Key: kp' -H 'Content-Type: application/json' \
  -d '{"query": "breathing flow rate", "top_k": 3, "include_symbol_glossary": true}'
# {"sources":[{"doc_id":"…","chunk_id":"…","content":"Qb = 0.5 m3/h …","score":0.71,
#              "metadata":{…},"symbol_glossary":"Qb — the breathing flow rate"},
#             {"doc_id":"…","chunk_id":"…","content":"…","score":0.40,
#              "metadata":{…},"symbol_glossary":""}, …]}
```

* **Present on every source, or on none.** With the flag, *every* returned
  source carries `symbol_glossary` — `""` when the chunk has none — so an
  absent key means *not requested* and an empty string means *none*. Without
  the flag (the default) no source carries the key and the response is
  byte-identical to before the field existed.
* **Ranking unchanged.** The glossary is fetched *after* fusion, rerank and the
  `top_k` cut, for the returned sources only — never for the candidate pool —
  so `sources` with and without the flag differ only by the added key.
  `content`, `score` and `metadata` are untouched.
* **Where it comes from.** A BM25 hit already carries its glossary; a
  vector-only hit (the vector store holds none) is looked up in its collection's
  text index — one batched, tenant-scoped request per collection, the same
  lookup the reranker uses (`RERANK_GLOSSARY_TIMEOUT` bounds it;
  `RERANK_GLOSSARY_TIMEOUT <= 0` turns the lookup off, which also blanks this
  flag: every source gets `""`, with no warning and nothing in `degraded`). With
  `collections`, each source is looked up in *its* collection with that
  collection's scope. Graph pseudo-chunks and a collection without a text index
  give `""`.
* **Never fails the request.** A text-index outage or timeout yields `""` for
  the affected sources and `200` — logged as one rate-limited warning per
  collection per minute, never as a `5xx` and not reported in `degraded`.
* **Context neighbours carry none.** With `context_window > 0` and the flag,
  the entries of `sources[].context[]` have no `symbol_glossary`; only the
  returned sources do.
* The Go implementation accepts the field and ignores it (its retrieve handler
  is a stub).

### Context expansion (`context_window`)

Server-side neighbour expansion on `/v1/query` and `/v1/retrieve` (issue #322).
With `context_window: n` (`1`–`3`; `0` = off, the default; above `3` → `422`),
each returned source is decorated with the chunks up to `n` hops before and
after it in its document, following the `prev_chunk_id` / `next_chunk_id`
links the ingester stamps:

```json
{"doc_id": "…", "chunk_id": "…", "content": "…", "score": 0.0164, "metadata": {…},
 "context": [{"chunk_id": "…", "position": -1, "content": "…"},
             {"chunk_id": "…", "position":  1, "content": "…"}]}
```

- `context` is ordered by `position` (negative = before, positive = after);
  neighbours carry no score.
- **Ranking unchanged.** Expansion runs after fusion, rerank and the `top_k`
  cut and only decorates the sources; neighbours are never merged into the
  scored list. `sources` with `context_window: 0` and with `3` differ only by
  the `context` keys.
- **Scoped like the hit.** Neighbours are fetched with the request's `filters`
  plus the caller's tenant scope (the same predicate retrieval used), so an
  unreadable or filtered-out neighbour is omitted and the walk stops there.
  Document edges end the walk the same way; a source with no visible
  neighbour has no `context` key (never an empty list).
- A neighbour that is itself a returned source is not repeated in `context`;
  the walk continues through it.
- On `/v1/query`, generation sees each source's text with its context
  concatenated in document order under `(context before)` / `(passage)` /
  `(context after)` delimiters; citations still number the sources. The
  prompt's character budget scales with the window, so context never reduces
  how many sources reach the model; when a block still has to shrink, the
  passage is kept whole and its context is trimmed (before-context from the
  left, after-context from the right, marked with `…`).
- One batched store lookup per hop for the whole request (one for
  `context_window: 1`, at most three), independent of `top_k`.
- A `filters` key `GET /v1/chunks` refuses (`doc_id`, `chunk_id`, `content`,
  `start_char`, `end_char`, `library_id`) is a `400` here too when
  `context_window > 0`.

### Prompt templates

Generation is **configurable, not arbitrary** ([ADR-0008](adr/0008-prompt-templates.md)).
A caller selects a named, server-side template by id and fills the slots it
declares; a caller can never supply prompt text of its own. That keeps the
service from becoming an LLM proxy scoped by someone else's credential, and it
makes a result reproducible — `(template, version, hash, model)` names the
condition it was produced under, which is what an ablation arm or a grading
verdict needs.

**This does not solve prompt injection.** A slot value is caller text. What the
design bounds is abuse and non-reproducibility; the ADR says so in those words.

Templates are per-tenant deployment configuration, loaded and validated from
`PROMPT_TEMPLATES_FILE` at startup — a malformed file fails the boot rather than
answering 500 to whichever caller selects the bad template first. A tenant with
none configured is a normal state, not an error: the list comes back empty and
every template id 404s, which is how a client hides its picker without a version
check. See `contracts/fixtures/prompt-templates.example.yaml`.

```bash
curl -s $BASE/v1/prompt-templates -H "X-API-Key: $KEY"
# {"templates":[{"id":"ppi-extraction","version":2,"hash":"9463a81c58aeac90",
#                "label":"Protein-Protein Interaction (PPI)","output":"table",
#                "columns":["Pathogen","Protein A", …],
#                "slots":[{"name":"organism","required":true,"max_len":120}, …]}]}
```

The response carries each template's **declaration** — never its `system`/`user`
bodies. A caller needs to know which knobs exist and what they accept, not what
the server will say to the model.

Using one on `/v1/query`:

```bash
curl -s $BASE/v1/query -H "X-API-Key: $KEY" -H 'Content-Type: application/json' -d '{
  "query": "SARS-CoV-2 Spike ACE2 protein interaction",
  "collection": "oa-dev",
  "template": "ppi-extraction",
  "template_vars": {"organism": "SARS-CoV-2", "genes": "Spike, ACE2"}
}'
# {"answer":"Pathogen\tProtein A\t…","sources":[…],"rewritten_queries":[…],
#  "template":"ppi-extraction","template_version":2,
#  "template_hash":"9463a81c58aeac90","model":"…Llama-4-Scout…"}
```

**`query` and the template are different strings**, and this is the one thing to
get right. `query` is what gets embedded and BM25'd; the template renders the
*generation* prompt only, and the server never derives one from the other.
Putting the instruction block in `query` would embed the instructions and
retrieve noise.

**Output length.** A template may declare `max_output_tokens`; otherwise the
server's `LLM_MAX_OUTPUT_TOKENS` (default 512) applies, to templated and plain
answers alike. This matters most for a table: the cap bounds TOTAL output, so
how many rows survive tracks how verbose the model is per row — which is why
raising `top_k` could once *reduce* the rows returned. When the model is cut off
the response carries `truncated: true` (absent otherwise), so a short table is
never mistaken for a complete one. The shipped table templates declare 2500.

| Failure | Status |
|---|---|
| unknown `template` id | 404 |
| a required slot left unset, an undeclared slot name, or a value over the slot's `max_len` | 422 |

Both are answered **before any retrieval runs** — they are facts about the
request, knowable up front, and answering them after a full retrieval would burn
embedding and store work to return an error.

Omitting `template` leaves the response byte-identical to a server without the
feature: the four provenance keys are **absent**, not `null`.

A template deliberately does **not** pin a model. Compare exists to vary the
model while holding the prompt constant, so pinning would obstruct it; instead
the response echoes the model that actually ran, which is what lets a degraded
result be attributed to a swapped server default rather than read as a prompt
regression.

### GET /v1/chunks

Fetch chunks **by id** from a collection — client-side context expansion around
a hit (the server-side alternative is [`context_window`](#context-expansion-context_window)).
`ids` is a comma-separated list, **up to 200 ids; 422 above** (issue #87 —
`max_chunk_ids`); typically the
`prev_chunk_id` / `next_chunk_id` a source's metadata carries, so a client can
page through the document one chunk at a time (each returned chunk carries its
own neighbour ids — the ids are the cursor). An omitted `collection` resolves to
**[the caller's default collection](#get-v1collections)** — the same rule
`/v1/query` and `/v1/retrieve` use, evaluated through the same function — and a
caller who can read none gets `404` naming no id. Tenant-scoped like every read (own + `public`): ids that do
not exist or that the caller may not read are **silently omitted**; order
follows the request. At a document's first/last chunk the neighbour id is
absent (older bulk loads stamped the literal string `"None"`).

```bash
curl -s "$BASE/v1/chunks?collection=open-access&ids=<prev_id>,<next_id>" \
  -H 'X-API-Key: kp'
# {"chunks":[{"doc_id":"…","chunk_id":"…","content":"…","metadata":{…}}, …]}
```

`404` — unknown or unreadable collection. `422` — more than `max_chunk_ids`
ids. `503` — authorization store unavailable.

### GET /v1/collections

The collections this caller may serve `collection` / `collections` from, and the
id an omitted `collection` resolves to **for them**. Any authenticated caller;
there is no role gate.

**Owner-filtered.** The listing is the per-tenant allowlist (`TENANT_COLLECTIONS`)
**intersected with what the caller may actually read** — owned, granted, group-
or `public`-shared; admins see everything. Order is registry **insertion** order,
deliberately not sorted, because the tie-break below depends on it. An
authorization-store outage is **503**, not a short list: the endpoint refuses
rather than risk hiding a readable collection (fail closed).

**Response** (`CollectionsResponse`): `{ collections: CollectionInfo[], default }`.

> **`default` and `is_default` are two different things, and conflating them is
> [#419](../CHANGELOG.md).** Read the right one:
>
> | | `CollectionsResponse.default` | `CollectionInfo.is_default` |
> |---|---|---|
> | Type | **string** (an id) | **boolean** |
> | Means | the id **this caller's** omitted `collection` targets | the **global registry pointer** (`DEFAULT_COLLECTION_ID`) names this entry |
> | Scope | per caller — two callers get different values | per deployment — the same for everyone who can see it |
> | How many | exactly one value, always | true on **at most one** listed entry, and on **zero** when the caller cannot read the one the pointer names |
> | When the caller can read nothing | `""` (empty string) | no entries at all to carry it |
>
> `CollectionInfo.default` is a **deprecated alias of `is_default`** — same
> boolean, confusable name. New clients read `is_default`.
>
> A client that wants a deterministic target should send
> `CollectionsResponse.default` **explicitly** on `/v1/query`, `/v1/retrieve` and
> `/v1/chunks` rather than omitting the field.

**How `default` is computed** — one function, called by the listing, by
`/v1/query`, `/v1/retrieve`, `/v1/chunks` and by both ingest paths, so the
advertised id and the resolved id cannot drift (they used to be separate
expressions, which is #419):

1. the per-tenant allowlist ∩ the caller's readable set = `collections`;
2. the **registry pointer** if it is among them, else the **first entry in
   insertion order**;
3. nothing readable → `default: ""`, `collections: []`, and every implicit-target
   route answers **404** `no collection is accessible to this caller`.

Ingest adds one narrowing step between (1) and (2) — the writable subset — and
its own 403 when that subset is empty; see [Collection
ownership](#authentication--tenancy) and [POST /v1/ingest](#post-v1ingest).

**`CollectionInfo`** — `id`, `label`, `model`, `dim` and `default` are required;
the rest are optional:

| Field | Type | Notes |
|---|---|---|
| `id`, `label` | string | registry id and display label |
| `model`, `dim` | string, int | the bound embedding model and its dimension |
| `chunk_method`, `chunk_size` | string \| null, int \| null | the bound chunk strategy |
| `is_default` | bool | the **global registry pointer** flag (see above) |
| `default` | bool | deprecated alias of `is_default` |
| `state` | string \| null | `active` \| `archiving` \| `dormant` \| `restoring` \| `lost`; null for a collection the registry does not track (the settings-derived default). See [POST /v1/collections/{id}/restore](#post-v1collectionsidrestore) |
| `archive_pending` | bool \| null | a load failed after it may have written to the stores, so the stores may be ahead of the archive — the collection stays active and cannot be evicted |
| `versions` | int[] \| null | ordered archive version numbers on the registry row; a restore replays them in this order |
| `count`, `text_count` | int \| null | tenant-scoped vector and BM25 chunk counts (own + `public`, widened by a read share); null when unavailable — compare the two for a vector↔text parity check |
| `provenance` | object \| null | build lineage from the collection's manifest; `source` is `ingest` (verified) or `config` (declared). Deliberately omits `embedding_endpoints` — internal infra URLs are not exposed here |
| `vector_datatype` | string \| null | the storage type of the collection's vectors in Qdrant, `float32` \| `float16`, as **recorded** in the registry at creation (#1059; see [Vector storage type](#vector-storage-type-vector_datatype)). `null` when the registry row records none — a collection created before the field existed, or the settings-derived default — such a collection has whatever type it was created with, and the server does not guess it from the current `QDRANT_VECTOR_DATATYPE` |
| `embedding_query_prefix`, `embedding_passage_prefix` | string | the role prefixes this collection applies (#1061; `""` = none) — see [Role-aware embedding and output dimension](#role-aware-embedding-and-output-dimension) |
| `embedding_query_extra_body` | object | extra fields merged over `embedding_extra_body` for query embeddings only (`{}` = none) |
| `embedding_output_dim` | int \| null | the stored vector size when the collection cuts its vectors (`null` = the model's full `dim`) |

```bash
curl -s "$BASE"/v1/collections -H 'X-API-Key: kp'
# {"collections":[{"id":"open-access","label":"Open access","model":"BAAI/bge-m3",
#                  "dim":1024,"default":true,"is_default":true,"state":"active",
#                  "count":25143002,"text_count":25143002},
#                 {"id":"my-papers","label":"My papers","model":"BAAI/bge-m3",
#                  "dim":1024,"default":false,"is_default":false,"state":"active"}],
#  "default":"open-access"}
```

`401` — missing or invalid credential. `503` — authorization store unavailable.
Schemas: `contracts/schemas/collections_response.json`, `collection_info.json`.

### POST /v1/collections

Create a collection. `id` and `label` are optional; omitting `embedding` and `chunk`
builds from the **server-default build spec** (resolved to concrete values at create
time, so later default changes never re-identify an existing collection). Supplying
`embedding` or `chunk` is an **admin-only** override → `403` otherwise. So are the
four optional [embedding input policy](#embedding-input-policy-extra-body-normalisation-length-guard)
fields `embedding_extra_body`, `embedding_input_normalize`,
`embedding_max_input_chars`, `embedding_input_overflow` (omitted or `null` = inherit):
a non-admin who sends a well-formed non-null value gets `403`; a wrongly typed value
is a `422` from request validation, whoever sends it.
On `INGEST_BACKEND=gowe` a collection with such a policy is still created (`201`): it
can be queried and loaded from precomputed embeddings, but API ingest into it
(`POST /v1/ingest`, uploads) answers `422` until the GoWe worker carries the policy.
The optional `vector_datatype` (`float32` | `float16`) chooses how the collection's
vectors are stored and is **open to every caller who may create** — see
[Vector storage type](#vector-storage-type-vector_datatype).
The four optional role-aware embedding fields `embedding_query_prefix`,
`embedding_passage_prefix`, `embedding_query_extra_body` and `embedding_output_dim`
are **admin-only** and part of the collection's identity — see
[Role-aware embedding and output dimension](#role-aware-embedding-and-output-dimension).
Full schema: `contracts/schemas/collection_create_request.json`.

#### Role-aware embedding and output dimension

Some embedders want a different input for a query than for a stored passage
(Nemotron-3-Embed: `query: ` / `passage: `; SFR: an instruction before the query
only), or a backend field for queries only (`input_type: "query"`); a Matryoshka
model can be stored at a fraction of its dimension. Four optional create fields
(#1061) cover this, per collection:

| Field | Type | Effect |
|---|---|---|
| `embedding_query_prefix` | string, ≤ 2000 chars | prepended to a query's text before it is embedded (`/v1/query`, `/v1/retrieve`) |
| `embedding_passage_prefix` | string, ≤ 2000 chars | prepended to each chunk's text before it is embedded at ingest — **not stored**: content, BM25 text and offsets are unchanged, and chunk sizing does **not** count it: a chunk that fills the model's input window gets the prefix's tokens on top and may be cut by the embedding service, so size chunks (`CHUNK_MAX_TOKENS` / the chunk size) with room for the prefix |
| `embedding_query_extra_body` | object | merged (top-level keys) over the effective `embedding_extra_body` for query calls only; same rules as `embedding_extra_body` |
| `embedding_output_dim` | int, 1 ≤ n ≤ the model's dim | every returned vector — query and passage — is cut to its first n components and re-normalised to unit length; the collection's vector size is n |

- **Order for one text:** normalise (`embedding_input_normalize`) → length guard on the
  text **including** the prefix → prefix → send. Prefixes are sent verbatim (no trimming).
  A prefix may contain no control character except tab and newline (U+0000–U+001F
  otherwise, and U+007F, are a `422`; the newline is there for instruction prefixes
  such as `Instruct: …\nQuery: `).
- **Identity.** All four change the vectors, so all four are identity: a set field enters
  `spec_hash` and the physical name, and there is no route that changes it later. A
  collection that sets none of them (every collection created before they existed)
  keeps exactly its hash and physical name. An empty prefix or `{}` counts as none.
- **Tenant defaults.** An omitted prefix / query extra body takes the tenant's
  `EMBEDDING_QUERY_PREFIX` / `EMBEDDING_PASSAGE_PREFIX` / `EMBEDDING_QUERY_EXTRA_BODY`
  when the collection embeds with the tenant's embedding api **and** model (the
  inheritance rule of the input policy), and the **resolved** value is recorded on the
  spec; on another backend it is none. A later change of a tenant setting never
  changes an existing collection. The settings-derived default collection applies the
  tenant values directly — so setting one re-points its derived Qdrant name at a new,
  empty store (as changing the model does) while its Elasticsearch index name stays the
  same: set them before the first ingest. They are refused together with
  `QDRANT_COLLECTION_EXPLICIT` (the API and the offline tools do not start): a pinned
  name keeps its existing, unprefixed vectors.
  There is no tenant default for the output dimension. An env file drops a plain
  value's surrounding whitespace: write `EMBEDDING_QUERY_PREFIX='"query: "'` (a JSON
  string) to keep the trailing space.
- **Output dimension:** the API slices itself and never sends `dimensions`; a backend
  that should reduce instead keeps using `embedding_extra_body`. Setting both
  `embedding_output_dim` and a `dimensions` key in either extra body is a `422`. A
  collection with an output dimension but **no own `embedding_extra_body`** inherits the
  tenant's `EMBEDDING_EXTRA_BODY` at run time (the input-policy rule), so adding
  `dimensions` there later breaks or changes it; set `embedding_extra_body` explicitly
  (`{}` is enough) on such a collection. A
  service answer shorter than n is a **`502`** on query/retrieve (and a failed ingest),
  never padded.
- **Sidecar:** `embedding_query_extra_body` cannot be sent to the embedding sidecar
  (`422`, as for `embedding_extra_body`); the prefixes and the output dimension work
  with any backend.
- **Bulk tools and GoWe.** `ingest_shard`, `ingest_jsonl`, `ingest_chunks` and
  `embed_shard --collection-id` read the passage prefix and output dimension from the
  **registry entry** (never their own environment), apply them, and create the store at
  the stored size; `embed_shard` records them in the embedding file's header, and
  `load_embeddings` refuses a file whose header does not show the entry's values (or
  shows values the entry does not set), and vectors that are not the stored size — a
  load applies nothing. Every shipped workflow binds `collection_id` to the step that
  embeds (`ingest_shard` / `embed_shard --collection-id`), so on `INGEST_BACKEND=gowe`
  `POST /v1/ingest` / uploads into a collection with a passage prefix or an output
  dimension are dispatched when the registered workflow names a stamped tools image
  **`ragstack-tools-v1.6.27` or later** (the first whose tools apply the fields), and
  answer `422` before anything is reserved or written otherwise — an older image would
  store unprefixed, full-size vectors with no error, and an unstamped
  `ragstack-worker.sif` may be any build. A workflow whose `embed_shard` step does not
  bind `collection_id` is refused the same way. `gowe_batch_ingest.py` applies the same
  two checks to the workflow text it submits (exit 2). The submission carries no new
  input, and the chunk budget does not count the prefix on either path. The query-side
  fields never block ingest.
- **Provenance:** the manifest records the set fields under `embedding` (part of its
  `spec_hash`); the ingest guard refuses an ingest whose entry's fields differ from the
  manifest's.

```bash
curl -s -X POST "$BASE"/v1/collections -H 'X-API-Key: kadmin' -H 'Content-Type: application/json' \
  -d '{"id": "nemo", "embedding": "nemotron-3-embed", "embedding_query_prefix": "query: ",
       "embedding_passage_prefix": "passage: ", "embedding_output_dim": 1024}'
# {"id":"nemo", ..., "dim":4096, "embedding_query_prefix":"query: ",
#  "embedding_passage_prefix":"passage: ", "embedding_output_dim":1024}
```

#### Vector storage type (`vector_datatype`)

`vector_datatype` is the storage type of the collection's vectors in Qdrant:
exactly `float32` or `float16` (no case folding, no surrounding whitespace;
`uint8` is not offered — it needs uint8-valued vectors). Omitted or `null` takes
the tenant's `QDRANT_VECTOR_DATATYPE` at creation, which defaults to **`float16`**
(a tenant that sets nothing records `float16`). Either way the **resolved**
value is recorded in the registry row (never "inherit") and reported as
`vector_datatype` on `CollectionInfo`.

- **Fixed at creation.** Qdrant cannot convert a collection's vectors in place,
  and there is no route that changes the type afterwards: changing it means
  creating a new collection and reloading. A later change of
  `QDRANT_VECTOR_DATATYPE` does not change a collection that recorded its type.
- **`float16` is the deliberate default.** The embedders in use compute in half
  precision (GenSLM bf16, SFR float16, Nemotron bf16), so storing their vectors
  as `float16` loses nothing and halves vector storage and page cache. For a
  true float32 model it rounds every vector; the measured ranking effect is
  negligible but not zero. To opt out, send `"vector_datatype": "float32"` on
  the create, or set `QDRANT_VECTOR_DATATYPE=float32` for the tenant.
- **Every creator of the physical collection uses the recorded type**: the
  API (`POST /v1/collections`, a registry entry at startup), a restore after
  eviction (`load_embeddings.py --replay` in a GoWe worker), and a bulk or
  GoWe load that is the first to create it (e.g. after the API's best-effort
  create failed). Those loaders read it from the registry entry they resolve,
  so a worker whose environment carries none of the tenant's settings still
  creates the right type, and writes into a `float16` collection without a
  mismatch warning. The worker needs a tools image built from this change to
  read the field.
- **Open to every creator**, unlike the admin-only build-spec and embedding
  policy fields: it is a storage choice inside the caller's own collection.
- **Not identity.** It is not part of the content address (`spec_hash`) and
  never changes the id or physical store name (same vectors, different
  width). A create naming an existing id — or, without `id`, the same build
  spec — is `409` by the usual rule whatever type it names, and the recorded
  type is unchanged.
- **The stored type wins.** If the physical collection already exists when
  the create ensures it (pre-created by an operator, or left behind under the
  same name) and stores the other type, the create still succeeds, but the
  registry row and the response carry the type Qdrant **stores**, and the
  server logs one warning naming both types.
- **Collections created before the field** have a `null` row value. Such a row
  is treated as `float32` — the type every collection had before the field —
  whenever its physical collection has to be **created** (the API at startup,
  a restore after eviction, a loader that is first to create it), never as the
  tenant's `QDRANT_VECTOR_DATATYPE`. An existing collection is used as it is,
  whatever it stores, with one INFO line and no warning. At the next API start
  the row is **backfilled**: the type Qdrant actually stores is written to it
  (one registry write per such row, best-effort — a failed write is a warning
  and is retried at the following start; one INFO summary line names the rows
  and types). Loaders and GoWe workers never write the registry. A warning is
  reserved for a collection whose **recorded** type differs from what Qdrant
  stores.

**Upgrading to the `float16` default.** Existing collections are untouched:
nothing is converted, and rows that record no type are treated as `float32` if
their collection ever has to be re-created, then backfilled from what Qdrant
stores at the first API start after the upgrade. New collections get the
tenant's default (`float16` unless `QDRANT_VECTOR_DATATYPE=float32` is set)
unless the create request names a type. The tenant setting also governs the
tenant's default (non-registry) collection when it is first created. **Restart
the API before rolling out a newer tools image**: the API's start adds the
`vector_datatype` column to the registry and backfills it, and a worker that
opens the registry may need that column.

```bash
curl -s "$BASE"/v1/collections \
  -H 'X-API-Key: kp' -H 'Content-Type: application/json' \
  -d '{"id": "genslm-lib", "vector_datatype": "float16"}'
# {"id":"genslm-lib", ..., "vector_datatype":"float16"}
```

The default chunk strategy is **`fixed_token`, 512 tokens, overlap 64** (`CHUNK_METHOD` /
`CHUNK_SIZE` / `CHUNK_OVERLAP`; `fixed_token` since 2026-10-06, `fixed` before). It sizes
the window with the embedding model's HF tokenizer; when that cannot load on the server
and `CHUNK_METHOD` is unset, the new collection gets `fixed` instead (recorded in its
spec), and when `CHUNK_METHOD=fixed_token` is set explicitly the create is a `503` naming
the remediation. Existing collections are never re-chunked by a default change.

**Success is `201`** with the new `CollectionInfo`. Refusals:

| Status | When |
|---|---|
| `400` | the referenced model is not an **embedding** model; or the chunk config cannot chunk — an unknown `chunk.method` (the message lists the valid ones), a negative overlap, or an overlap ≥ the effective chunk size (both would loop forever) |
| `403` | the admin-only `embedding`/`chunk` override without the admin role; or a well-formed non-null embedding input policy value or role-aware embedding field without the admin role (the detail names the fields); or `ALLOW_USER_COLLECTION_CREATE=false` and the caller is not an admin; or the deployment's effective cap is zero |
| `404` | the referenced embedding model is not registered (`GET /v1/admin/models/registry`) |
| `409` | the resolved spec collides with an existing collection; or the id is the reserved pointer name `default`; or the id carries residual ACL state owned by another subject (the create is rolled back rather than inheriting it); or the caller already owns `MAX_COLLECTIONS_PER_OWNER` collections — a structured `{owned, limit}` `detail` |
| `413` | the JSON body exceeds `max_json_body_bytes` (default 1 MB) |
| `422` | a malformed body (including a wrongly typed policy field, e.g. `5.0` for `embedding_max_input_chars`, even from a non-admin); a `vector_datatype` other than exactly `float32` / `float16` / `null` (the `detail` names the field and the allowed values; nothing is reserved or built); an embedding input policy value the validators refuse (see [Embedding input policy](#embedding-input-policy-extra-body-normalisation-length-guard)), including a non-empty `embedding_extra_body` on a collection that would embed through the `sidecar` — nothing is reserved or built; a role-aware embedding value the validators refuse (a prefix over 2000 characters, an `embedding_query_extra_body` the extra-body rules refuse, an `embedding_output_dim` outside 1..the model's dim or sent with a `dimensions` extra-body key); or a resolved chunk method this deployment's ingest backend cannot run |
| `429` | `rate_limit_collections_create_per_hour` exceeded (default **5**/h; `Retry-After` in seconds; admins exempt) — see [Rate limits](#rate-limits-issue-87) |
| `503` | the authorization store could not record ownership — the create is rolled back (fail closed); or the request named no `chunk`, `CHUNK_METHOD=fixed_token` is set explicitly, and the embedding model's tokenizer cannot load on this server (`detail` names the remediation; nothing is created) |
| `507` | the `max_collections` bound on **active** collections is met and nothing can be evicted to make room (see below) |

The bound counts **active** rows (`state == active`) of the **durable registry**
(`collections_file` / the `collections` table), not the serving process's in-memory
registry, and the count is taken *atomically with the id reservation* — so it sees
collections registered by a sibling API process, by the bulk CLI, or by a hand edit,
and concurrent creates cannot overshoot it. At the bound the create first **evicts
exactly one** least-recently-accessed active collection whose Workspace archive is
current (#359): its row is swapped `active → dormant` *before* its Qdrant collection
and ES index are dropped, so readers get `503 + Retry-After` from that instant and
the first access restores it. Never evicted: a collection with an `accepted`/`running`
ingest job, one whose stores may be ahead of its archive (`archive_pending`), one never archived,
one whose stores are the legacy shared surface's (the settings-derived default, or a
spec that claims its stores) or are shared with another registry id. When no candidate
exists the create is `507` and the detail counts the ineligible collections per reason
(`not_active`, `archive_pending`, `no_archive`, `in_flight`, `protected`,
`unregistered`); ten concurrent creates with one slot left and nothing evictable yield
one `201` and nine `507`. `POST /v1/admin/collections/evict?need=k[&dry_run=true]`
(admin) runs the same policy by hand and returns the plan / outcome
(`contracts/schemas/eviction_response.json`). A shared-surface `default` pointer is charged a slot, since
it is a pointer rather than a durable row. The reservation happens **before** any
physical Qdrant collection or ES index is created, so a crash mid-create leaves a spec
with no store (which the next startup simply builds) rather than a store with no spec.
Where no durable store is configured (inline `collections_json`, or neither set) the
cap degrades to the in-process count and the create is logged as in-memory only.

The new collection is **owned by its creator and private by default** — no other
caller can read it until it is shared (see *Collection ownership* above). The
creator is recorded on the durable spec itself and the owner row is written right
after the registry write; if the owner row cannot be recorded the create is
**rolled back** (409 for residual ACL state under the id, 503 for a store outage)
rather than returning a 201 whose ownership silently never landed. A crash inside
that window self-heals: the startup backfill repairs the owner row from the
spec-recorded creator (privately — it never publishes a spec-owned collection).

```bash
curl -s "$BASE"/v1/collections \
  -H 'X-API-Key: kp' -H 'Content-Type: application/json' \
  -d '{"id": "my-papers", "label": "My papers"}'
```

### DELETE /v1/collections/{id}

Unregister a collection, optionally purging its data. **Owner-or-admin** (no
longer admin-only — a user manages its own private collections, ADR-0003 §2),
gated through the same seam and with the same leak-safe statuses as the share
routes: **403** readable-but-not-owned, **404** unknown *or* unreadable, **503**
store outage.

**The two forms are mutually exclusive by design, and exactly one is always legal**,
so nothing is undeletable:

| `?purge=` | What happens | Refused (**409**) when |
|---|---|---|
| `false` (default) | drops the **binding** only; the Qdrant collection and the ES index stay | **no other registry entry claims that store** — unregistering would strand data no entry claims and no ACL governs (ADR-0002 decision 5 toward zero), and repeated create/delete cycles would accumulate orphaned stores the collection cap never sees. → **204** |
| `true` | also deletes the Qdrant collection, the ES index, the collection's knowledge-graph triples (**every tenant's**, when a graph backend is configured) and the provenance manifest. **Irreversible** — recoverable only by re-ingesting | the store is **shared with another registry entry** (content-addressed collections built from an identical spec share one store; the message names the others). → **200** `CollectionPurgeReport` |

Both forms are also **409** for the legacy shared collection and for the current
default pointer's target. Purging is **idempotent**: a target already gone is
listed under the report's `absent`, not an error, and a partial failure (Qdrant
dropped, ES errored) is *reported* — never rolled back, never hidden behind a 500.

Deleting **revokes every ACL row** of the collection — the owner row and all
shares, softly, so audit history survives — which is what stops a later
collection reusing the same id from inheriting the deleted one's owner row or
`public` grant.

```bash
curl -s -X DELETE "$BASE"/v1/collections/my-papers          -H 'X-API-Key: kp'  # 204 unregister
curl -s -X DELETE "$BASE"/v1/collections/my-papers?purge=true -H 'X-API-Key: kp'  # 200 + report
```

Schema: `contracts/schemas/collection_purge_report.json`.

### POST /v1/collections/{id}/restore

Explicit, **owner-or-admin** counterpart of the on-access restore (#358). A
collection whose physical stores were evicted is `dormant`: only its archive —
`versions/<n>/` under the **owner's** Workspace, one directory per completed
ingest or delete — still exists. This lists those versions and submits the
`restore-collection` workflow **as the caller** (their bearer token authenticates
the submission and pre-stages every `ws://` version directory), replaying them in
order: every file's sha256 is verified and the manifest's `spec_hash` must equal
the registry row's **before anything is written**; chunk versions upsert both legs
with deterministic ids, tombstone versions delete by doc id.

**Bearer only.** An API-key principal carries no Workspace token and is **400** —
not 401, because the credential is valid, it just cannot be used to submit.

**Idempotent**, and the state is a compare-and-swap so concurrent callers cannot
double-submit:

| Row state on arrival | Result |
|---|---|
| `dormant` | submits, flips the row to `restoring`, returns `submission_id` |
| `restoring` | **202**, no second submission, `submission_id: null` |
| `active` / `archiving` | **202**, nothing to do, `submission_id: null` |
| `lost` | **may retry** — unlike the on-access path, which answers 409 here, since the owner may have repaired the archive |

On completion the row flips `restoring → active`; an engine failure returns it to
`dormant` with the error recorded; a checksum or spec-hash failure marks it `lost`
with the reason.

```bash
curl -s -X POST "$BASE"/v1/collections/my-papers/restore \
  -H "Authorization: Bearer $BVBRC_TOKEN"
# {"collection_id": "my-papers", "state": "restoring", "submission_id": "sub_…",
#  "message": "restore of 3 version(s) submitted"}
```

**202** `CollectionRestoreResponse` `{ collection_id, state, submission_id?,
message }`. Refusals: **400** no bearer credential (the credential is valid and
authenticated — it simply carries no Workspace token); **403** readable but not
owned; **404** unknown/unreadable; **409** the registry does not track this row
(the settings-derived default has no archive to restore from); **502** the
Workspace listing or the engine submission failed, **or the registry row records
no owner subject** so its Workspace folder cannot be located — the row is left as
it was, so a retry is safe; **503** the
authorization store is unavailable, *or* no workflow engine is configured, *or*
the tenant is [at capacity](#post-v1collections) (`Retry-After` set; nothing is
submitted). Schema: `contracts/schemas/collection_restore_response.json`.

### Collection shares

`GET`/`POST`/`DELETE /v1/collections/{id}/shares` manage who may **read** a
collection (see *Collection ownership* above). All three are **owner-or-admin**,
gated through the same authorization seam as `DELETE /v1/collections`: a non-owner
who can read the collection gets **403**, one who cannot gets **404** (unreadable
== unknown, so a private collection's existence and grantee list never leak), and
an authorization-store outage is **503** (fail closed).

**Grantee resolution** (`POST` body `grantee`, resolved server-side and echoed
back in the response so a typo — an unclaimable grant — is visible):

| Input | Resolves to |
|---|---|
| `@public` or `public` | the built-in world-readable **public group** (read-only) |
| `@group:<id>` or `group:<id>` | a named **group** by id (read-only; the group must exist — else **422** echoing the id) |
| `@service:<subject>` | a **service account** (#258) — the subject is kept **colon-free**, i.e. exactly the string its API key authenticates as. An empty subject, a subject containing `:`, or one of the reserved fallback tenants `default` / `public` is **422**: those two are the tenants every *unmapped* API key resolves to, so `@service:default` would be an unrestricted `@public` wearing a single-account name (use `@public` if that is the intent) |
| a value containing `:` | a full `issuer:subject` string, kept **verbatim** (issuer/subject halves must both be non-empty) |
| a bare username | prefixed with `issuer` (default `bvbrc`) → `bvbrc:<username>` |

`@service:` is **required** for a machine identity, not a convenience: a bare
subject falls into the last row and is qualified to `bvbrc:<subject>` — a
*federated* identity the service account can never authenticate as, so the grant
is created, echoed, and silently never applies. The echoed `grantee_id` is how
you check which namespace it landed in. `@service:` with a colon in the subject
is **422** (it would forge a federated grantee through the machine-namespace
door); the account need not be registered, since registration is opt-in.

v1 is **read-only**: `permission` accepts `read` only (`owner` → **400**, it is
transferred not granted; `write`/anything else → **422**). `grant_option` is not
exposed (always false, delegation deferred). Sharing with a user who has never
logged in pre-provisions their row so the grant is claimed on first login (there
is no BV-BRC username-existence check). **Making a collection public** is
`POST {grantee: "@public"}`; **un-publishing** is `DELETE` of that `public` share.

Once granted, a read share also **widens the grantee's retrieval scope** for that
collection: its chunks are stamped with the owner's per-writer `tenant_id` at
ingest, so a query/retrieve against the shared collection includes the owner's
tenant alongside the caller's own + `public` — the grant makes the data readable,
not just the ACL.

```bash
# Grant read to a BV-BRC user, then publish, then list, then un-publish
curl -s -X POST "$BASE"/v1/collections/my-papers/shares \
  -H 'X-API-Key: kp' -H 'Content-Type: application/json' \
  -d '{"grantee": "alice"}'                 # -> 201, grantee_id "bvbrc:alice"
curl -s -X POST "$BASE"/v1/collections/my-papers/shares \
  -H 'X-API-Key: kp' -H 'Content-Type: application/json' \
  -d '{"grantee": "@service:svc-askclark"}' # -> 201, grantee_id "svc-askclark"
curl -s -X POST "$BASE"/v1/collections/my-papers/shares \
  -H 'X-API-Key: kp' -H 'Content-Type: application/json' \
  -d '{"grantee": "@public"}'                      # publish (read to everyone)
curl -s "$BASE"/v1/collections/my-papers/shares -H 'X-API-Key: kp'
curl -s -X DELETE "$BASE"/v1/collections/my-papers/shares/<share_id> \
  -H 'X-API-Key: kp'                        # -> 204 (un-publish / revoke)
```

**`POST`** (`ShareGrantRequest`): `{ grantee (required), permission?="read",
issuer?="bvbrc" }` → **201** `ShareRecord`. Also: **409** on a duplicate active
grant, a no-op grant to the current owner, or a public write.

**`GET`** → `SharesResponse`: `{ shares: ShareRecord[], owner }`.
`?include_revoked=true` adds soft-revoked rows (audit history: `active:false`,
`revoked_by`/`revoked_at` set).

**`DELETE`** → **204**. The `share_id` must belong to `{id}` (a foreign or
unknown id is **404**, never a cross-collection revoke). Revocation is soft
(audit history survives) and cascades along the `granted_by` chain (ADR-0004).
The active **owner** row is not revocable here (**409** — transfer or delete the
collection instead). Schemas: `contracts/schemas/share_grant_request.json`,
`share_record.json`, `shares_response.json`.

### POST /v1/collections/{id}/owner

Transfer a collection to another user — the flow the shares endpoint refuses
`permission: owner` in favour of. There is exactly **one active owner row per
collection** (a partial unique index enforces it), so a handover is an *atomic
revoke+grant pair*, not an extra share. **Current-owner-or-admin**, gated through
the same seam and with the same leak-safe statuses as the share endpoints (403
readable-but-not-owned, 404 unknown *or* unreadable, 503 store outage).

`POST`, not `PATCH`: there is no owner *document* to merge a partial
representation into. This is a state transition with audit side effects — one row
soft-revoked, one row appended — and it is not idempotent (replaying it is a
**409**, not a no-op).

**The outgoing owner loses access** unless something else grants it back. Their
owner row is **soft-revoked, never deleted** (ADR-0004 decision 6 — the handover
stays in the audit trail), and **no consolation `read` grant is minted** for them:
that would be a second write outside the transfer's transaction, with no rollback
for an already-committed handover, and it would leave an active grant nobody asked
for that the new owner has to discover and revoke — the wrong default for the
common case (offboarding, a mis-assigned collection). Re-granting is one explicit,
audited call: `POST /v1/collections/{id}/shares {"grantee": "<previous owner>"}`.

So that neither choice is *silent*, the response says what happened:
`previous_owner`, the `revoked_share_id` of their revoked row (still visible via
`?include_revoked=true`), and `previous_owner_retains_read` — re-evaluated through
the authorization seam, so it accounts for an independent share, group membership
or a `public` grant (`null` if the store could not answer; the transfer had
already committed). The transfer is deliberately **non-cascading**: every other
share on the collection survives untouched.

`subject` resolves with the same rules as a share `grantee` (see the table above)
**except** that the group forms (`@public`, `@group:<id>`) are **400** — ownership
is grantable to users only, never to a group. A subject that has never
authenticated is pre-provisioned, exactly as a share grantee is.

```bash
curl -s -X POST "$BASE"/v1/collections/my-papers/owner \
  -H 'X-API-Key: kp' -H 'Content-Type: application/json' \
  -d '{"subject": "bob"}'   # -> 200, owner "bvbrc:bob"
# {"collection_id": "my-papers", "owner": "bvbrc:bob",
#  "previous_owner": "bvbrc:alice", "revoked_share_id": "…",
#  "previous_owner_retains_read": false, "share": { … }}
```

**`POST`** (`OwnerTransferRequest`): `{ subject (required), issuer?="bvbrc" }` →
**200** `OwnerTransferResponse`. Also: **409** when `subject` already owns the
collection, or when it has no active owner row to transfer from (only reachable
by an admin — a lost owner row is repaired from the recorded creator by the
startup backfill); **422** for a malformed subject. Schemas:
`contracts/schemas/owner_transfer_request.json`,
`owner_transfer_response.json`.

### POST /v1/collections/{id}/graph

Extract the **knowledge graph** of one archived version of the collection (#350,
phase 6 of #201) — the graph leg of the lifecycle, **off by default and never
part of an ingest** (one LLM call per chunk is ~10× the embed cost). Owner or
admin. Submits the `graph-extract` workflow **as the caller** over the latest
chunk version's `ws://` `versions/<n>/` directory (or `?version=n`; tombstones are
skipped): the LLM extractor runs over that version's chunks, the triples (with
the #347 evidence fields) are archived beside the version as its `triples` leg —
the version's `manifest.json` is rewritten with `graph: true`, the one intended
overwrite of an archived file — and loaded into the graph store scoped by
`(tenant, collection)`. Details: [`docs/ingest-paths.md` § Graph
extraction](ingest-paths.md#graph-extraction-the-triples-leg-350).

**202** `GraphExtractResponse` `{collection_id, version, job_id, submission_id,
message}` — the job (kind `graph`) is polled at `GET /v1/ingest/{job_id}`
(unchanged shape) and completes only once the engine reports the leg
**delivered**; only then does the registry record the version in
`graph_archived_versions` (what eviction's graph drop will be gated on, #380).
**Idempotent per version**: a version whose leg already exists (the row, or the
archived manifest with the triples file `stat`ed present at its recorded size — a
manifest alone is a half-applied delivery and is resubmitted) answers 202 with
`job_id: null` and submits nothing. Refusals: **401** no BV-BRC user (bearer)
token — the submission is made as the user, so API-key/keyless callers cannot
(checked before the id is looked up, so it leaks nothing); **403** readable but
not owned, or the caller's token cannot read the owner's archive; **404**
unknown/unreadable; **409** no registry row (the settings-derived default) or not
`active`/`archiving` (restore it first); **400** no owner subject on the row, no
archive / no chunk version, `version` absent or a tombstone; **429 +
`Retry-After`** an extraction of this *collection* is already in flight (whoever
started it, admins included), or the caller has
`graph_extraction_jobs_per_owner` (default 1; admins exempt) in flight; **502**
the engine/Workspace refused (the job is `failed` with the class label); **503**
no workflow engine configured. An LLM outage never becomes an empty leg: the
extract step exits 1 (retryable) when every attempted chunk — or more than
`graph_extraction_max_failed_fraction` of them — failed its call. A load refused at the triple budget fails the job
`graph_cap_exceeded` with nothing loaded and nothing archived; `upload_failed`
fails it `OUTPUT_STAGING_FAILED` with nothing recorded.

```bash
curl -s -X POST "$BASE"/v1/collections/my-papers/graph \
  -H "Authorization: Bearer $BVBRC_TOKEN"        # -> 202
# {"collection_id": "my-papers", "version": 2, "job_id": "…",
#  "submission_id": "sub_…", "message": "graph extraction of version 2 submitted; …"}
```

Schema: `contracts/schemas/graph_extract_response.json`.

### Groups

`/v1/groups` manages **RAGStack-native named groups of users** — a group is a
share target, so `POST /v1/collections/{id}/shares {grantee: "@group:<id>"}`
grants **read** to every active member at once. Group membership is unioned into
read authorization through the same seam as direct and `public` shares
(`grants_for_subject`), so a membership change is an **instant access change**:
adding a member immediately opens every collection shared to the group, removing
one immediately closes them — evaluated at request time, no caching.

- **`POST /v1/groups`** (`GroupCreateRequest` `{ name }`) → **201** `GroupRecord`.
  Any authenticated caller creates a group they own. Empty/whitespace name →
  **422**; the reserved `public` name or an active name collision for this owner
  → **409**.
- **`GET /v1/groups`** → `GroupsResponse` `{ groups: GroupRecord[] }` — the
  groups the caller owns or is an active member of (the implicit `public` group
  is not listed).
- **`GET /v1/groups/{id}`** → `GroupDetailResponse` `{ group, members:
  GroupMemberRecord[] }`. **Owner-or-member** may view; anyone else gets a
  leak-safe **404** (a private group's existence and membership never leak).
  The built-in `public` group is viewable and returns an empty member list.
- **`DELETE /v1/groups/{id}`** → **204**. **Owner-or-admin** (a non-owner member
  → **403**, a non-member → **404**). Soft delete (audit survives); shares to the
  group become inert immediately. The built-in `public` group is **not deletable**
  (**409**).
- **`POST /v1/groups/{id}/members`** (`GroupMemberAddRequest` `{ subject,
  issuer?="bvbrc" }`) → **201** `GroupMemberRecord`. **Owner-or-admin**. The
  `subject` resolves exactly like a share grantee (full `issuer:subject`
  verbatim, `@service:<subject>` for a service account → kept colon-free, or a
  bare BV-BRC username → `bvbrc:<username>`) and is echoed back; a
  never-logged-in user is pre-provisioned. Membership is a **flat list of users**
  — a group id (any `@group:`/`@public` form) is rejected (**422**, no nesting); a
  duplicate active membership or the built-in `public` group → **409**.
- **`DELETE /v1/groups/{id}/members/{subject}`** (optional `?issuer=` query,
  default `bvbrc`) → **204**. **Owner-or-admin**. `subject` resolves the **same
  way as on add** — a full `issuer:sub` string (and an `@service:` form)
  verbatim, a bare BV-BRC username →
  `bvbrc:<username>` (or the given `issuer`) — so removing with the identifier
  used to add reliably matches. A group-target form (`@group:`/`@public`) is
  rejected (**422**, no nesting). Removing a non-member is a no-op (**204**). Soft
  removal (audit survives).

Group grants stay **read-only** in v1 (the share API rejects `write`/`owner`
grantees for a group, and `write`/`owner` resolution is owner-only regardless).
An outage of the authorization store is **503** (fail closed) on every route.
Schemas: `contracts/schemas/group_record.json`, `group_member_record.json`,
`group_create_request.json`, `group_member_add_request.json`,
`groups_response.json`, `group_detail_response.json`.

### Grading

`/v1/grading/*` serves the study's **two-independent-reader label validation**
(SPEC-confirmation-run.md §6.6; [docs/plans/grading-ui.md](plans/grading-ui.md))
from RAGStack instead of a session artifact, so that reader independence is
enforced by the server rather than by the honour system. **Implemented in
Python** (grading-ui.md phase 2); the Go tenant API does not serve these paths
(grading is not in its phase 1), so `conformance/test_grading.py` skips against
an implementation without them with *grading not implemented on this server*;
the 404 from `GET /v1/grading/batches` is the probe.

Three resources. A **batch** is one read (the R-dev pilot, R-dev, R-conf, a
pointed read): its `kind`, the frozen rubric's `rubric_sha256`, the `readers` in
label order (index 0 is reader **A**), the `order_seed`, and a `status`
(`open` → `adjudicating`; `closed` is reserved). A **task** is one (question,
document, claimed evidence) triple: the question with its need `type`, the
document **denormalised** as numbered units and sentences (so a read is
reproducible against exactly what the reader saw), the `claims` — every
labeler's evidence sets, unioned, each tagged by `sources`, addressed as
(`set_index`, 1-based span position) — and any `extra_questions` (r3 §11's
*does another passage answer it?*). A **verdict** is one reader's answer to one
task: the six-way `verdict` (`correct` | `wrong-location` | `non-minimal` |
`missed-evidence` | `correctly-none` | `ambiguous`, byte-for-byte what
`s0_rdev_score.py` accepts), per-span `span_judgements` (`located` | `wrong` |
`non-minimal`), `extra_answers`, `notes`, a monotonic `version` and `saved_at`.
An **adjudication** is the joint-read verdict per task, saved by an admin once
the readers' rows are frozen; the readers' rows are never modified by it.

**Who is who.** *Admin* is the `admin` **role** — the principal `/v1/config` and
`/v1/admin/*` admit. A batch has no owner: every admin administers every batch
(`created_by` is audit, not authority). *Readers* are subjects; on create they
take the share-grantee vocabulary minus the group forms (`issuer:subject`
verbatim, `@service:<subject>` for a keyed principal, a bare name →
`bvbrc:<name>`) and are echoed back resolved.

**Independence, on the wire.**

- A reader's task listing is in **that reader's own seeded order** — CPython's
  `random.Random(order_seed + k + 1).shuffle` of batch order for the reader at
  index `k`, the rule `s0_rdev.py` builds its read sheets with, so a read begun
  on those sheets continues in the UI at the same position. Two readers get two
  orders.
- Every task carries the caller's **own** verdict or `null`, never another
  reader's. `GET …/verdicts/{reader}` naming another reader is a **404** — the
  same 404 as naming a subject who is not a reader — for readers always, and
  for admins while the batch is `open`.
- `PUT …/verdict` writes the **caller's** row only (the body has no reader
  field); a re-save bumps `version`. After `POST …/adjudicate` the rows are
  frozen (**409**), become visible to admins through `reader_verdicts` on the
  task and `GET …/verdicts/{reader}`, and the adjudication and export unlock.
- A batch the caller may not see — neither admin nor reader — is a **404**
  everywhere under it, never a 403 (ADR-0003 §2). **403** is used only where the
  caller can see the batch and lacks the role (a reader adjudicating, exporting
  or deleting) or where there is nothing to hide (a non-admin creating).
  Authorization is decided before state, so a reader's adjudicate is 403
  whatever the status. **409** is always a *state* conflict.

```bash
# admin: create a read with its tasks inline (the importer builds the body from
# the committed study package; the API reads no files)
curl -s -X POST "$BASE"/v1/grading/batches -H 'X-API-Key: <admin>' \
  -H 'Content-Type: application/json' \
  -d @contracts/fixtures/grading/grading_batch_create_request.json   # -> 201 GradingBatch
# reader: my tasks, in my order, with my verdicts
curl -s "$BASE"/v1/grading/batches/<batch_id>/tasks -H 'X-API-Key: <reader-a>'
curl -s -X PUT "$BASE"/v1/grading/tasks/<task_id>/verdict -H 'X-API-Key: <reader-a>' \
  -H 'Content-Type: application/json' \
  -d '{"verdict":"non-minimal","span_judgements":[{"set":1,"span":1,"judgement":"non-minimal"}],"notes":"…"}'
# admin: freeze, adjudicate, export
curl -s -X POST "$BASE"/v1/grading/batches/<batch_id>/adjudicate -H 'X-API-Key: <admin>'
curl -s -X PUT "$BASE"/v1/grading/tasks/<task_id>/adjudication -H 'X-API-Key: <admin>' \
  -H 'Content-Type: application/json' -d '{"verdict":"non-minimal","notes":"joint read"}'
curl -s "$BASE"/v1/grading/batches/<batch_id>/export -H 'X-API-Key: <admin>' \
  | python3 -c 'import json,sys; [open(c["filename"],"w").write(c["content"]) for c in json.load(sys.stdin)["csv"]]'
python3 docs/plans/results/stage0/s0_rdev_score.py --a rdev_verdicts_A.csv --b rdev_verdicts_B.csv \
  --adjudicated rdev_verdicts_ADJ.csv
```

**Export** (`GradingExportResponse`) is a JSON envelope — the contract has no
file-download convention — carrying one `rdev_verdicts_<label>.csv` text per
reader plus `rdev_verdicts_ADJ.csv`, each with the header `pair_id,verdict,notes`
and **one row per task in batch order** (an unread task is a blank `verdict`
cell, which the scorer reads as *not yet read*), plus the same rows as JSON with
the span judgements and extra answers the CSV cannot carry. Refused with
**409** while the batch is `open`. `DELETE /v1/grading/batches/{id}` (admin)
removes a batch and everything under it — it exists so a harness can clean up
and verify by listing, not as part of the read's protocol.

Schemas: `contracts/schemas/grading_batch.json`,
`grading_batch_create_request.json`, `grading_batches_response.json`,
`grading_task.json`, `grading_task_create.json`, `grading_tasks_response.json`,
`grading_question.json`, `grading_document.json`, `grading_evidence_set.json`,
`grading_extra_question.json`, `grading_verdict.json`,
`grading_verdict_put_request.json`, `grading_adjudication.json`,
`grading_adjudication_put_request.json`, `grading_export_response.json`.
Fixtures (a two-task batch — one positive with two evidence sets from two
labelers, one *none* task — two readers, both verdicts, an adjudication and an
export the scorer accepts): `contracts/fixtures/grading/`, validated by
`conformance/test_grading_fixtures.py`, which also pins the OpenAPI components
to the JSON schemas.

**Storage.** Batches, tasks, verdicts and adjudications live in their own store,
on the same backend switch as the job store. Verdict and adjudication rows are
**append-only by `version`**: a re-save writes a new row and the current one is
the highest version, so the pre-adjudication κ — the number the study reports —
survives a reader changing their mind. Nothing is swept at startup: a
half-finished read is exactly the state a restart must preserve.

| key | default | meaning |
|---|---|---|
| `GRADING_STORE_BACKEND` | `memory` | `memory` \| `sqlite` \| `postgres`. `memory` is process-local (dev and the keyed conformance boot); a real read needs one of the other two. An unknown value falls back to `memory` with a warning rather than refusing to boot an API that also serves query and ingest. |
| `GRADING_STORE_PATH` | `ragstack_grading.db` | sqlite only; make it absolute per ADR-0005 (`/rag/data/tenants/<name>/state/grading.db`). |
| `POSTGRES_DSN` | — | used by the `postgres` backend, shared with the job and collection stores. |

**Building a batch body.** `python/scripts/grading_import.py` turns a committed
study package into a `GradingBatchCreateRequest` JSON file; posting it is the
admin's `POST /v1/grading/batches` (the API reads no files). It stamps
`rubric_sha256` from `docs/plans/results/design/RUBRIC-evidence.md` and defaults
`order_seed` to `SEED_RDEV` (20260915), so the per-reader orders the UI computes
are the orders `RDEV-readsheet-A/B.html` already show.

```bash
# the ten-pair R-dev pilot (self-contained; no lookups)
python python/scripts/grading_import.py pilot \
  --readers @service:reader-a @service:reader-b \
  --name 'R-dev pilot r3' -o pilot-batch.json

# the full R-dev draw: 100 pairs x both judges' r3.1 labels x the segmented corpus
python python/scripts/grading_import.py rdev \
  --topics <path>/cds/topics_merged.json \
  --docs /rag/tmp/stage0-conf/work/docs.jsonl \
  --units /rag/tmp/stage0-conf/work/units.jsonl \
  --readers @service:reader-a @service:reader-b -o rdev-batch.json
```

The `rdev` claims are the **union** of both judges' evidence sets, deduplicated
by `SPEC-confirmation-run.md` D3 rule 1 (character-span union Jaccard ≥ 0.5, the
smaller set retained as canonical), with `sources` naming every judge that
produced the merged set. `--presentation N` picks one presentation (default 0);
`--all-presentations` takes every one and lets the same dedup collapse them.


### Service accounts

`/v1/admin/service-accounts` registers **machine identities** — the callers that
authenticate with an `X-API-Key` secret rather than a token an external issuer
signed. A service account's **`subject` is its API-key tenant string and its
authorization subject**, so a registered account can own collections, receive
shares and join groups under that one identifier. Subjects are **colon-free**
(`:` is reserved for federated `issuer:sub` identities, keeping the two namespaces
disjoint), and the reserved `default` / `public` tenants are refused (**400**) —
they are shared fallback tenants, not one caller's identity. Admin only, on every
route.

> **Naming a service account as a grantee or member takes the explicit
> `@service:<subject>` form.** Those surfaces qualify a bare, colon-free value
> with the default issuer, so `{"grantee": "svc-askclark"}` stores
> `bvbrc:svc-askclark` — a federated subject the machine account never
> authenticates as, i.e. a grant that silently never applies. Check the echoed
> `grantee_id` / `subject`: it must come back **colon-free**.

**Two subject namespaces, one authorization seam.** Every subject the
authorization code sees (`resolve_access`, share grantees, group members,
collection owners) comes from one of exactly two namespaces, and they differ in
*who vouches for the identity*:

| | Service account (API key) | Federated user (bearer) |
|---|---|---|
| Subject shape | **colon-free** (`svc-something`) | **`issuer:sub`** (`bvbrc:alice`) |
| Who issues it | **us** — the operator mints the key locally | an **external** identity provider |
| The credential | **the key itself is the secret**; authentication is a `secrets.compare_digest` constant-time compare against `API_KEYS`, nothing else | a signed token, **verified against the provider** (signature/introspection) |
| Where it is configured | `API_KEYS` + `API_KEY_TENANTS` + `API_KEY_ROLES` in the tenant env | nothing per-user; the row is created on first successful auth |
| Where its **role** comes from | `API_KEY_ROLES` (falling back to `DEFAULT_ROLE`) | `ADMIN_SUBJECTS` **or** a `users.role` of `admin`, else `user`. **Never `DEFAULT_ROLE`** — it is `admin` in production, and inheriting it would make every authenticated end user a superuser |
| Revocation | disable (soft, within cache TTL) or remove from env + restart (authoritative) | at the provider, plus `IDENTITY_CACHE_TTL_SECONDS`; the admin role separately via `PATCH /v1/admin/users/{subject}/role` (within `ADMIN_ROLE_CACHE_TTL_SECONDS`) or by editing `ADMIN_SUBJECTS` + restart |

Because an API-key tenant string *is* the authz subject, a key mapped to a tenant
literally spelled `bvbrc:alice` would hand its holder Alice's collections. The
**#243 startup guard keeps the namespaces disjoint**: whenever an identity
provider is enabled, `validate_role_settings()` refuses to boot if any
`API_KEY_TENANTS` value contains a `:`. The service-account API enforces the same
rule from the other side (a colon-bearing `subject` is **400**), so a service
account can never collide with — or be impersonated by — a federated identity.

- **`POST /v1/admin/service-accounts`** (`ServiceAccountCreateRequest`
  `{ subject, purpose? }`) → **201** `ServiceAccountRecord`. A colon-bearing,
  blank, over-long (>128 chars) or reserved (`default`/`public`) subject is
  **400**; a subject that already exists as a **human** account is **409**
  (converting a person's row into a machine credential is a privilege event and is
  refused). Re-registering an existing service account returns the stored row
  **unchanged** — a provisioning script is re-runnable, and a re-create is not a
  re-enable.
- **`GET /v1/admin/service-accounts`** (optional `?created_by=`, `?limit=`) →
  `ServiceAccountsResponse`. Oldest first, **disabled accounts included** (soft
  state, never a deletion).
- **`POST /v1/admin/service-accounts/{subject}/disable`** / **`/enable`** → **204**,
  idempotent. **404** for an unknown subject, **409** for a human one — or, on
  `disable`, for **the account the caller is authenticating as**: the disabled
  check runs on that same API-key path, so it would 401 the caller out of the
  `/enable` that undoes it, with no way back through the API. Use another admin
  credential.
- **Enabling never erases the disable.** `disabled_by`/`disabled_at` record the
  last revocation and survive a re-enable; `enabled_by`/`enabled_at` record who
  reversed it (ADR-0004 decision 6). `active` is the state — do not infer it from
  `disabled_at`.

> **This surface manages the account record, never the credential.** `API_KEYS`,
> `API_KEY_TENANTS` and `API_KEY_ROLES` are environment settings with no writer in
> the server. **Provisioning a key is an operator env edit plus a restart, and the
> key AND its tenant mapping must go in the same edit** — startup fails in
> production if `API_KEY_TENANTS` is set and any configured key is unmapped. No
> response here ever carries key material, a key prefix, or a key count.
> A tenant served by the Go API may also carry the key in digest form
> (`API_KEY_DIGESTS`, `API_KEY_DIGEST_TENANTS`, `API_KEY_DIGEST_ROLES`, see
> [Configuration (server)](#configuration-server)); retiring a key by hand then means removing
> it from those three settings as well.

**Disabling is what makes a leaked key stoppable without that restart.** Once an
account is disabled, its key is rejected with **401** on the API-key path. Two
properties of that check are deliberate and are contract, not implementation
detail (ADR-0004 decision 7):

- It **fails open**. If the user store cannot answer, the request proceeds — the key
  was already verified by a constant-time compare, and locking out every API-key
  caller (the ingest path, and the whole production surface) to enforce a
  revocation convenience is a worse outcome than the revocation lapsing. So
  **disabling is a soft, best-effort revoke; the authoritative revoke is removing
  the key from `API_KEYS` and restarting.**
- It is **cached per subject** for `SERVICE_ACCOUNT_DISABLED_CACHE_TTL_SECONDS`
  (default `30`; `0` disables the cache at the cost of a store read on every
  API-key request), so **the TTL is the revocation lag**, per worker process — the
  same trade `IDENTITY_CACHE_TTL_SECONDS` makes, and it carries the **same hard
  cap: > 300 fails startup**. Raising it to cut ACL-database load would otherwise
  silently buy a revocation window of hours, on the only revoke that works without
  a restart. The worker that serves the disable flushes its own cached answer
  immediately; its siblings wait out the TTL.

**Rotation vs. disable** — the two operations are not the same lever, and the
difference is what an operator has to plan for:

| | Mechanism | Takes effect | Needs a restart? |
|---|---|---|---|
| **Rotate a credential** (new key, retire old) | edit `API_KEYS` / `API_KEY_TENANTS` / `API_KEY_ROLES` in the tenant env | **at restart** — the settings are read once at import | **yes** |
| **Disable an account** (stop a leaked key now) | `POST /v1/admin/service-accounts/{subject}/disable` | **within `SERVICE_ACCOUNT_DISABLED_CACHE_TTL_SECONDS`**, per worker process | no |

So a planned rotation is a scheduled env edit + restart (overlap both keys so the
consumer swaps without downtime), while an emergency is *disable first* — it
lands within the TTL and needs no maintenance window — *then* rotate to make it
authoritative. Step-by-step: **[Provisioning a service account
(`svc-askclark`)](DEPLOYMENT.md#provisioning-a-service-account-svc-askclark-on-the-asm-tenant)**
in the deployment runbook.

Registration is **opt-in**: an API key whose tenant has no record keeps working
exactly as before, and nothing on the key path ever writes a user row. Bearer
authentication is untouched. Schemas:
`contracts/schemas/service_account_record.json`,
`service_accounts_response.json`, `service_account_create_request.json`.

### PATCH /v1/admin/users/{subject}/role — bearer admins

A bearer identity **can** be an admin, but only by deliberate assignment. There
are exactly two admin sources, both server-side, so **a token can never elevate
the caller presenting it** — no claim, no header, and nothing in `DEFAULT_ROLE`
is an input:

1. **`ADMIN_SUBJECTS`** — an env allowlist of `issuer:subject` strings.
   Evaluated **first**, as a pure set membership test with **no store read**.
   That is what makes it usable to *bootstrap* (this route is itself
   admin-gated, so a store-only design would 403 the very operator creating the
   first admin), what keeps admin working through a user-store outage, and what
   makes it **break-glass that no database write can revoke**. Entries must be
   colon-**bearing** — a colon-free entry names an API-key tenant and is refused
   at startup, pointing at `API_KEY_ROLES` instead.
2. **`users.role = 'admin'`** — written only here, by an existing admin.

Precedence is **one-directional**: a stored `user` role does not demote an
allowlisted subject. The response's `env_admin` says whether that applies, so a
revoke that changes nothing visible is not mistaken for one that worked.

**The last-admin refusal is scoped to a real lockout, and is decided inside the
write.** It fires only when the users table is the deployment's *last* admin
source: a usable `ADMIN_SUBJECTS` entry stands it down, and so does an API key
mapped to `admin` (`API_KEY_ROLES`/`DEFAULT_ROLE`) — which is very often the
credential making the call, so counting stored admins alone would refuse a
revoke to somebody who can grant it straight back. An `ADMIN_SUBJECTS` entry
whose issuer half no configured provider can produce is **not** a way back (it
can never match; startup warns about it) and does not relax the guard. The check
runs in the same transaction as the write, because "is this the last admin" is a
claim about the whole table: two concurrent revokes evaluated outside it would
each see the other's admin, both pass, and land on zero.

- **`PATCH /v1/admin/users/{subject}/role`** (`UserRoleRequest` `{ role }`) →
  **200** `UserRoleRecord`. **400** for an unknown role or a subject that is not
  a federated `issuer:sub` string (a colon-free subject is an API-key tenant —
  its role lives in `API_KEY_ROLES`); **404** when the subject has no users row
  (the route never mints one: a typo'd issuer prefix would otherwise create a
  permanent admin nobody can authenticate as); **409** for **revoking the last
  stored admin of a deployment that has no other admin source** (an
  unrecoverable lockout — promote somebody else first, map an API key to
  `admin`, or set the allowlist); **503** on a store outage. An unknown role
  stays a **400** even when it targets the last admin: the vocabulary is checked
  before the lockout guard. A service account is a **400**, not a 409 — its
  subject is colon-free by invariant, so it fails the federated-subject rule
  above before any store call.
- **What counts as "another admin source"** is a liveness question, not just a
  configuration one: an `ADMIN_SUBJECTS` entry whose issuer half the *configured*
  provider cannot produce does not count (and startup warns about it), and
  neither does an admin API key whose tenant is a **disabled** service account,
  because that key now 401s. If the store cannot answer whether it is disabled,
  the revoke is refused rather than allowed — a retryable 409 beats an
  irreversible lockout.
- `role_set_by`/`role_set_at` are the audit trail and are never blanked; an
  idempotent re-grant does not re-stamp them (ADR-0004 decision 6).

Two properties of the auth-time read are contract, not implementation detail:

- It **fails closed**. If the user store cannot answer, the caller resolves to
  `user` — the request still authenticates on its verified token, only the
  elevation is withheld. This is the deliberate **mirror image** of the
  service-account disabled check above, which fails *open*: that one can only
  refuse an already-verified credential, while this one can only *grant*
  privilege. `ADMIN_SUBJECTS` is unaffected by an outage.
- It is **cached per subject** for `ADMIN_ROLE_CACHE_TTL_SECONDS` (default `30`,
  capped at `300`, `0` disables), so **the TTL is the demotion lag** — a revoked
  admin keeps admin for that long per worker. The worker serving the PATCH
  flushes its own cache immediately; its siblings wait out the TTL.

**Admin is a hard superuser, not a UI tier**: read/write on every collection in
the deployment (ownership is bypassed with a logged `admin-bypass` decision),
plus all of `/v1/admin/*`, `/v1/config`, `/v1/health/deep`, the model registry
and `stats.policy`. Schemas: `contracts/schemas/user_role_request.json`,
`user_role_record.json`.

### POST /v1/ingest

Accepts a `source` and processes it in the **background**, returning immediately
with a `job_id`. What a `source` *is*, and which gates run, depend on
`INGEST_BACKEND`:

| | `INGEST_BACKEND=local` (default) | `INGEST_BACKEND=gowe` (#203/#353) |
|---|---|---|
| `source` | a file or directory path, resolved within `INGEST_ROOT` | a **Workspace reference** — `ws:///<user>/home/…` or `/<user>/home/…`; anything else is **400** |
| Credential | API key or bearer | **bearer BV-BRC identity required** — the job is submitted to the engine *as the caller*; an API-key or keyless principal is **401** |
| Role | **`admin` required** — anyone else is **403** | none (owner-or-admin on the target collection, as for uploads) |
| `INGEST_ROOT` | **must be configured** — unset, every request is `503` | **never consulted**; nothing is read on the API host, the engine pre-stages the `ws://` source with the caller's token |
| Where the work runs | in-process background task | the GoWe workflow engine |

The `INGEST_ROOT` gate on the local backend is a confinement guard, not a
configuration nag: an unconfined `source` is an arbitrary server-side file read
whose text is retrievable back through `/v1/retrieve`. It is checked at request
time (so it closes keyless deployments too, and cannot brick a running
deployment that never ingests) and **only on the local path** — under `gowe`
control never reaches it.

**A server-side path is an admin's source** (GHSA-62h2-c8fv-hj87). The files
under `INGEST_ROOT` are not scoped to any caller, so on the local backend
`POST /v1/ingest` takes the `admin` role: any other principal gets **403**
before anything else about the request is evaluated — the same body whatever
`source` and `collection` name, with or without an `INGEST_ROOT` — and no job is
created. Write access to a collection decides where documents may land, never
which host files may be read. Everyone else ingests their own files with
[`POST /v1/ingest/upload`](#post-v1ingestupload), which is unchanged. A keyless
deployment's caller has `DEFAULT_ROLE` (default `user`), so path ingest there
needs `DEFAULT_ROLE=admin`; a bearer principal never inherits `DEFAULT_ROLE`.
Under `gowe` the `source` is a Workspace reference the engine fetches with the
caller's own token — nothing on the API host is read — so no role is required
there.

For an admin too, **the upload staging area (`{INGEST_ROOT}/uploads`) is never
part of a path ingest**: a `source` that resolves inside it fails the job
(`UploadStagingError`, nothing ingested), and a directory walk — of
`INGEST_ROOT` itself, say — skips everything under it. Symlinks are resolved
before the check, on both sides.

On the local backend a directory is ingested recursively
(`.pdf`/`.txt`/`.md`/`.jsonl`), one document per item. Re-ingesting the same
source **replaces** that document's chunks (deterministic document id) rather
than duplicating; a re-ingest that yields no embeddable chunks fails the job and
leaves the prior version intact.

> For multi-hundred-MB JSONL corpus dumps, use the operator tool
> `python/scripts/ingest_jsonl.py` instead — it streams, fans out across embedding
> endpoints, and bypasses the per-file size guard. See [Bulk ingestion](#bulk-ingestion).

**Request** (`IngestRequest`)

| Field | Type | Default | Notes |
|---|---|---|---|
| `source` | string | — | **required**; a path under `INGEST_ROOT` (local) or a Workspace reference (gowe) |
| `metadata` | object | `{}` | stamped onto every chunk of the document |
| `collection` | string \| null | null | target registry collection. Omitted (or the reserved name `"default"`) targets the caller's **writable** default — see [Collection ownership](#authentication--tenancy). An explicitly named id is never rerouted: unknown/unreadable → `404`, readable-but-not-writable → `403` |

**Response** (`IngestResponse`): `{ job_id, status, chunk_ids[], items?, collection? }`.
`collection` names the collection the job **actually** targets — the point of it
is the case where the *server* chose, so a caller who omitted the field learns
where the write landed without guessing. The id is always one from the caller's
own `GET /v1/collections`, so echoing it discloses nothing.
**Poll `GET /v1/ingest/{job_id}`** with the returned `job_id` for progress; any principal of the submitter's tenant (and an admin) can read it — a foreign or unknown id answers **200** with `status: "unknown"`.

```bash
# local backend: the key must carry the admin role (a server-side path source)
curl -s "$BASE"/v1/ingest \
  -H 'X-API-Key: kp' -H 'Content-Type: application/json' \
  -d '{"source": "papers/2024_review.pdf", "collection": "my-papers"}'
# {"job_id": "...", "status": "accepted", "collection": "my-papers"}
```

### GET /v1/ingest/{job_id}

Polls status: `accepted` → `running` → `completed` | `failed` (unknown id →
`unknown`, HTTP 200). **Tenant-scoped** (#130), not submitter-scoped: any principal of the submitter's tenant and an admin see the
real status; another principal's job id answers exactly like an unknown one —
`unknown`, `chunk_ids: []`, `items` and `collection` null — so the endpoint never
confirms that a foreign id exists. Batch/directory jobs include `items`:
`{ total, completed, failed, pending }`. The response also carries `collection` —
the row's **own** stamp, so a poll answers "where did this land?" with the same
id the accept did; `null` on legacy rows written before the stamp existed.

```bash
curl -s "$BASE"/v1/ingest/<job_id> -H 'X-API-Key: kp'
# {"job_id":"…","status":"completed","chunk_ids":[…],"collection":"my-papers"}
```

### POST /v1/ingest/upload

Multipart counterpart to `POST /v1/ingest`: the caller uploads the bytes instead
of naming a server-side path. Each file is staged under a per-tenant, per-job
directory below `INGEST_ROOT` with a sanitized, traversal-confined filename, then
the same background ingest path runs over it — **202** with a `job_id`, polled at
[`GET /v1/ingest/{job_id}`](#get-v1ingestjob_id) exactly as a path ingest is.
The staged files are removed when the job reaches a terminal status (completed
or failed), as they already were on a rejected upload; no path ingest can read
them in between.
Under `INGEST_BACKEND=gowe` the files go to the caller's Workspace and
`INGEST_ROOT` is not used.

**Request**: `multipart/form-data` with one or more `files` parts (required) and
an optional `collection` field carrying the same semantics as
`IngestRequest.collection` — omitted targets the caller's **writable** default.
The tenant is derived server-side from the credential, never from the body.

```bash
# curl sets multipart/form-data itself — do NOT add -H 'Content-Type: …' here.
curl -s -X POST "$BASE"/v1/ingest/upload \
  -H 'X-API-Key: kp' \
  -F 'files=@2024_review.pdf' \
  -F 'files=@notes.md' \
  -F 'collection=my-papers'
# {"job_id": "...", "status": "accepted", "collection": "my-papers"}
```

**Poll `GET /v1/ingest/{job_id}`** with the returned `job_id` for progress; any principal of the submitter's tenant (and an admin) can read it — a foreign or unknown id answers **200** with `status: "unknown"`.

Bounds are all checked **before anything is staged or written**, and re-checked
while the files stream out of the server's spool, so nothing oversized reaches
the Workspace or `INGEST_ROOT`: content type in `UPLOAD_CONTENT_TYPES` and a
declared PDF starting with `%PDF` (**415**); per-file `MAX_DOCUMENT_BYTES`, at
most `MAX_UPLOAD_FILES` files, at most `MAX_UPLOAD_BYTES_PER_REQUEST` in total
(**413**). Before the body is read at all, a `Content-Length` over that
per-request cap (plus multipart framing) is **413** and a request without one
(chunked) is **411** — a client that *lies* about `Content-Length` is only
stopped at the gateway, which is why the deployment must enforce a matching body
cap (see DEPLOYMENT.md). **One ingest job per principal at a time**: while a job
of the caller's is still `accepted`/`running`, a new upload is **429** +
`Retry-After` (admins exempt); the same 429 covers the ingest rate-limit bucket
this route **shares** with `POST /v1/ingest`. Also **403**/**404** for the target
collection exactly as on `POST /v1/ingest`, **409** for a `lost` collection,
and **503** when `INGEST_ROOT` is unconfigured, the authorization store is down,
the target is `dormant`/`restoring`, or the tenant is at capacity. Bound values:
[Configuration](#configuration-server); status meanings: [Errors](#errors).

### GET /v1/documents · DELETE /v1/documents/{doc_id}

List the documents the caller can see, aggregated by `doc_id` from the served text
index. Paginated: `?limit=` (default 100, max `MAX_LIST_LIMIT` = 500) and an opaque
`?cursor=` taken from the previous response's **`X-Next-Cursor`** header — the header is
absent on the last page. A malformed cursor is **400** (deliberately generic; the supplied
value is never reflected back). `metadata` carries `chunk_count`. **There is no ordering
guarantee** — treat the sequence as unordered.

Both operations are **implicit-only**: neither accepts a `collection` parameter, and both
resolve the **caller's** default collection
(#447), not the global registry pointer. A backend fault degrades to `[]` at 200, so an
empty list does not prove an empty corpus.

`DELETE /v1/documents/{doc_id}` removes one document and all its chunks (**204**). It
requires `write` on the resolved collection — except on the legacy shared surface, where
`read` suffices because per-chunk `tenant_id` stamping is the write isolation.

### GET /v1/graph/entities · GET /v1/graph/neighbors/{entity} · GET /v1/graph/stats

All three are scoped to the caller's readable tenants (own + `public`) and, for a
confined tenant, to its collection. All three **degrade rather than error** when
no graph backend (Neo4j) is configured.

- **`GET /v1/graph/entities`** → `EntityInfo[]` `{ name, triple_count }`,
  most-connected first. `?limit=` (default **100**, `1`–`MAX_LIST_LIMIT` = 500;
  outside the range → **422**). No graph store → `[]`.
- **`GET /v1/graph/neighbors/{entity}`** → `TripleResponse[]`. `?depth=`
  (default **1**, `1`–`MAX_GRAPH_DEPTH` = **5**; above → **422**). The cap is a
  DoS guard, not a preference: `depth` feeds a Cypher variable-length traversal.
  No graph store → `[]`.
- **`GET /v1/graph/stats`** → `GraphStatsResponse`
  `{ backend, available, entities, relationships }`. With no graph store
  configured — or when the probe itself fails — it answers `available: false`
  with null counts rather than a 500 (the failing probe is logged, so an
  operator can tell "not configured" from "down").

**`TripleResponse`** carries the `subject` / `predicate` / `object` triple plus
the **#347 provenance fields** — optional in the contract, always emitted by the
Python implementation, and empty/zero when unknown. These are what the
[graph-extraction](#post-v1collectionsidgraph) leg archives beside a version:

| Field | Type | Notes |
|---|---|---|
| `evidence` | string | the verbatim span the triple was read from |
| `chunk_id` | string | the chunk that produced it |
| `derived_by` | string | `llm`, `tool:<source>`, or `""` (unknown) |
| `confidence` | int (0–3) | `0` unknown, `1` LLM-plausible, `2` corroborated by a tool, `3` verified against a structured source. **An LLM-derived triple is never above 1** |
| `subject_id`, `object_id` | string | typed ids where known, e.g. `bvbrc:genome:<id>` |

Schema: `contracts/schemas/triple_response.json`.

### GET /v1/models/available

The models registered for a **hot-swappable** task, i.e. the ids that are legal
in `/v1/query`'s `llm` and `reranker` fields. **Any authenticated caller** — this
is the picker's data source, so it is not admin-gated; `base_urls` are
deliberately **not** exposed here (registration is admin-only and SSRF-checked,
and the endpoint URLs are infrastructure).

```bash
curl -s "$BASE"/v1/models/available -H 'X-API-Key: kp'
# {"models":[{"id":"llama-70b","task":"llm","label":"Llama 3.3 70B",
#             "model":"meta-llama/Llama-3.3-70B-Instruct","provider":"vllm"}, …]}
```

**200** `AvailableModelsResponse` `{ models: [{ id, task, label, model,
provider }] }`. `401` only. An unknown id on a request is **404**; a registered
id used for the wrong task is **400**. Schema:
`contracts/schemas/available_models_response.json`.

### GET /v1/stats/tenants

The de-facto **"who am I"** call — there is no `/v1/me` — plus a tenant ×
collection count grid. Any authenticated caller.

Where [`GET /v1/stats/stores`](#operations--admin) collapses the caller's readable
tenants into one number per store, this **splits** that union, so an operator can
see which tenant actually owns a corpus (data sitting in `public` rather than the
org's own tenant) and per collection rather than in aggregate.

**The grid is what makes it expensive** — one count per tenant × collection ×
store, seconds on a large corpus. **`?counts=false` answers the identity half
alone**: the same response shape, every `vector_count`/`text_count` null, and
**no store probed**. Use that for a whoami.

```bash
curl -s "$BASE/v1/stats/tenants?counts=false" -H 'X-API-Key: kp'
# {"tenant":"asm","role":"user","readable":["asm","public"],
#  "restricted_to":null,"auth_enabled":true,"policy":null,
#  "tenants":[{"tenant":"asm","own":true,"collections":[…]}, …]}
```

**200** `TenantsResponse`:

| Field | Notes |
|---|---|
| `tenant`, `role` | the authenticated principal and its resolved role |
| `readable` | own + `public` — the tenants every read is filtered to |
| `restricted_to` | this tenant's collection allowlist; `null` = unrestricted |
| `auth_enabled` | false on the keyless dev path (production startup forbids it) |
| `policy` | **admin only** — the full tenant → collections map. `null` for everyone else, since it names other tenants |
| `tenants[]` | one row per readable tenant: `{ tenant, own, collections[] }` |

Rows cover the tenants this caller may read, **including a writer-tenant whose
data a share makes readable** — such a row is scoped to the shared collections
(other cells null) and is **omitted entirely when it carries no chunks**, so it
never discloses an owner the caller could not already see. Columns are only
collections the allowlist permits. Each count degrades to `null` independently.
`503` when the authorization store is unavailable — the breakdown is
owner-filtered, so it refuses rather than risk hiding a readable collection.

### GET /v1/jobs

Recent ingest jobs, most-recent-activity first, for the Ops dashboard.
**Admin only** — a job's `source` can carry a filesystem path, so a non-admin
gets **403**. `?limit=` (default **25**, 1–100).

```bash
curl -s "$BASE/v1/jobs?limit=10" -H 'X-API-Key: kadmin'
# {"jobs":[{"job_id":"…","status":"completed","source":"papers/","error":"",
#           "chunks":412,"items":{"completed":17,"failed":0,"pending":0}}]}
```

**200** `JobsResponse` `{ jobs: JobSummary[] }`; each `{ job_id, status, source,
error, chunks, items }`. `error` is a **caller-safe label — the exception class
only, never a raw message**. `chunks` counts the `chunk_ids` stamped on the
record (single-document runs). This is a listing, not a poll: for one job's live
state use [`GET /v1/ingest/{job_id}`](#get-v1ingestjob_id), which needs no role.

### GET /v1/health/deep

Liveness of each backing store — vector, text, graph, job store — and, since
#751, of the dependencies a request can route around — `reranker`, `embedder`,
`llm`, `ingest_engine`, `doi_resolver` — with per-check latency, a `state` and
backend detail. **Admin only**: the `detail` strings can carry backend
hostnames and versions, so a non-admin gets **403**. The open, keyless
liveness check is [`GET /health`](#get-health); this one is neither.

```bash
curl -s "$BASE"/v1/health/deep -H 'X-API-Key: kadmin'
# {"status":"degraded","checks":[
#   {"name":"vector","ok":true,"state":"ok","detail":"qdrant","latency_ms":3.4}, …,
#   {"name":"reranker","ok":false,"state":"down",
#    "detail":"HTTPStatusError: Server error '500 Internal Server Error' [request path]",
#    "latency_ms":null},
#   {"name":"llm","ok":true,"state":"disabled","detail":"LLM_ENDPOINT unset: …"}, …]}
```

**200** `DeepHealthResponse` `{ status, checks: [{ name, ok, state?, detail,
latency_ms }] }` — a failing dependency is reported **inside a 200**, in its own
check, rather than turning the probe itself into a 5xx. `state` is `ok`,
`degraded` (answered, but not well — a sidecar still loading), `down` (no usable
answer) or `disabled` (not configured on this server: nothing to probe, and it
does not degrade the whole); `ok` is its compatibility projection (`true` for
`ok` and `disabled`). `status` is `degraded` when any check is neither ok nor
disabled. Schema: `contracts/schemas/deep_health_response.json`.

The dependency checks are **bounded and cached**: each probe (sidecar `/ready`,
`/v1/models` on vLLM/OpenAI-style servers, GoWe `/api/v1/health`) has a 3 s
timeout and its verdict is kept ~10 s per process, so polling this endpoint is
never load. More than that, the reranker's verdict is **the one the request
path writes**: every real rerank records `ok` or `down` with the exception it
saw, and this endpoint serves that (marked `[request path]` in `detail`) rather
than probing — the fact a caller sees as `degraded: [rerank]` on `/v1/retrieve`
and the fact this endpoint reports are the same fact. `doi_resolver` is never
probed over the network (Crossref/NCBI are public, rate-limited APIs): it
reports the enricher's own circuit breaker — `degraded` once it has tripped.
The Go implementation serves the route with every check `disabled`.

### GET · PUT · DELETE /v1/admin/log-level

Change the running process's log level **without a restart**, and see what is in
force. Admin only on all three.

**Process-local, and it resets on restart** — a feature, not an oversight: a
debugging session left at DEBUG cannot silently become a tenant's permanent
configuration. To make a level stick, change `LOG_LEVEL` and restart. `pid` in
the response says which process answered; every production launch today is a
single uvicorn process with no `--workers`, so one call reaches the one process
that serves every request.

- **`GET`** → the live state: `configured_level` (the **raw** `LOG_LEVEL` string,
  exactly as `GET /v1/config` echoes it — including a value the server rejected),
  `configured_level_resolved` (what it resolves to; `INFO` when unrecognised),
  `effective_level` (the root logger **right now**), `runtime_override`,
  `changed_at`/`changed_by`, the dampen set, the per-logger `loggers` list with
  `logger_override_count`/`max_logger_overrides`, and the pending-expiry fields
  below.
- **`PUT`** (`LogLevelRequest`) → **200** with the new state. Applied live, on the
  very next log call. **Validation is atomic**: the whole body is checked before
  anything is applied, so a `422` leaves the effective level exactly as it was.
  - `level` — the new **root** level. Case-insensitive; `warn` is accepted;
    `NOTSET` is rejected.
  - `loggers` — a name → level map with **replace semantics**: what you send
    becomes the complete set of runtime overrides, `{}` clears them all, and
    omitting the field leaves them untouched. Names are charset/length checked
    and **must already exist in the process** — `logging.getLogger(name)` creates
    a logger permanently, so accepting arbitrary names would be an
    unbounded-growth path even behind an admin gate. `ragstack.audit` cannot be
    overridden.
  - `ttl_seconds` — auto-revert after N seconds (1–`max_ttl_seconds`, default no
    expiry). At the deadline the process reverts to the **configured defaults** —
    the same end state `DELETE` produces, *not* whatever was in force before the
    PUT — audited as `audit=expired` and carrying the principal that armed it.
  - **Both fields are optional but a body needs one of them**, and a body
    carrying **only** `ttl_seconds` is refused: a TTL modifies a change, it is
    not one.
  - **A later PUT supersedes an earlier one, expiry included** — every PUT cancels
    any pending revert *before* applying, so two TTLs can never fight. The
    corollary is worth reading twice: **a follow-up PUT that omits `ttl_seconds`
    disarms the expiry the earlier one armed.** `auto_revert_pending`,
    `expires_at` and `expires_in_seconds` in the response say so immediately.
- **`DELETE`** → **200**, idempotent (there is nothing to 404 on: "no override"
  is a valid state to reset from). Clears the root and per-logger overrides,
  re-applies `LOG_LEVEL` + `LOG_DAMPEN_LOGGERS`, and **cancels any pending
  auto-revert**. Audited as `audit=reset`, distinct from `audit=expired`.

**`level` does not govern `uvicorn.*`.** Uvicorn's loggers set
`propagate=False` and carry their own handlers, so `{"level":"DEBUG"}` does not
turn uvicorn debug on. Nor does raising `level` silence the request log the way
you might expect: `access_log_replaced` is on by default, so uvicorn's own access
logger is disabled and the per-request summary line that replaces it **is**
governed by the root level — `{"level":"CRITICAL"}` silences that line too. The
audit logger, not the access line, is the floor that cannot be raised away.
Name `uvicorn`, `uvicorn.error` or `uvicorn.access` in `loggers` to reach them —
that works, and it is the only way to. The side benefit is that a full "denial of
observability" is not reachable through this endpoint at all.

```bash
# Debug for ten minutes, then revert itself.
curl -s -X PUT "$BASE"/v1/admin/log-level \
  -H 'X-API-Key: kadmin' -H 'Content-Type: application/json' \
  -d '{"level": "DEBUG", "ttl_seconds": 600}'
curl -s "$BASE"/v1/admin/log-level -H 'X-API-Key: kadmin'
curl -s -X DELETE "$BASE"/v1/admin/log-level -H 'X-API-Key: kadmin'   # back to configured
```

Why the TTL exists: httpcore emits roughly **15 log lines per outbound HTTP
call**, and DEBUG deliberately *releases* the dampen set, so one `/v1/query` goes
from about 3 lines to **75–210**. The failure mode is not an attacker; it is an
admin who turned DEBUG on to investigate something and never came back. Every
accepted change is logged at **WARNING**, with the calling principal and the
before/after, on a logger pinned to WARNING so the record survives the very
change that raises the threshold. `422` — an unknown or `NOTSET` level, a body
with neither `level` nor `loggers`, a `ttl_seconds` out of range or alone, an
unknown/invalid logger name, or more overrides than `max_logger_overrides`;
nothing is applied. Schemas: `contracts/schemas/log_level_request.json`,
`log_level_response.json`.

### Operations & admin

The remaining operator surface. All of these are **admin only** except
`GET /v1/stats/stores`, which is scoped to the caller instead.

- **`GET /v1/config`** → `ConfigResponse`. The allowlisted, non-sensitive
  effective runtime configuration for the sysadmin dashboard. **Secrets are never
  returned** — API keys, passwords, DSNs and the `api_key_tenants` /
  `api_key_roles` maps are all excluded. It echoes the **raw** `LOG_LEVEL`
  string, which is why `GET /v1/admin/log-level` exists to report the
  *effective* one.
- **`GET /v1/admin/models/registry`** → the registered models for the pipeline's
  tasks (embedding, tokenizer, llm, reranker) plus the current hot-swappable
  assignments. **`POST`** registers one (**201**; `base_urls` must pass the
  server's SSRF allowlist; a **duplicate id is 400** — use `PUT` to update).
  **`PUT /v1/admin/models/registry/{model_id}`** replaces one (**200**; unknown
  id **404**). **`DELETE …/{model_id}`** removes one (**204**; **409** when a
  task is still assigned to it).
- **`PATCH /v1/admin/config/assignments`** → binds registered models to the
  **hot-swappable** tasks (`llm`, `reranker`) and applies **live**: the affected
  client is rebuilt and atomically swapped, no restart. Only the fields present
  change; a field set to `null` reverts that task to its settings default.
  Build-time tasks (embedding, chunking) are **422** — changing those builds a
  new collection, it does not reconfigure this one.
- **`POST /v1/admin/collections/evict?need=k[&dry_run=true]`** → the operator's
  handle on the active-collection bound (#359), running by hand exactly the
  policy [`POST /v1/collections`](#post-v1collections) runs automatically. Picks
  up to `need` victims (1–1000, default 1), least-recently-accessed first among
  **active** collections whose Workspace archive is current, and makes each
  `dormant`: the registry row is compare-and-swapped `active → dormant`
  **first** — readers get `503` + `Retry-After` from that instant — and only then
  are the Qdrant collection and ES index dropped, best-effort per target. Never
  evicted: one with an `accepted`/`running` ingest job, one whose stores are the
  legacy shared surface's, one whose stores are shared with another registry id.
  `dry_run=true` returns the plan and changes nothing. Schema:
  `contracts/schemas/eviction_response.json`.
- **`GET /v1/stats/stores`** → chunk/document counts for the vector, text and
  graph stores, each **filtered to the caller's readable tenants** (own +
  `public`, widened per collection by a read share) — **never a global store
  total**, so a caller can never learn another tenant's corpus size. *Which*
  collections is the caller's allowlist ∩ ownership, the same filter
  `GET /v1/collections` applies, so a count reports what a query over that
  collection would return and never more. Cost scales with the number of
  readable collections (one probe per physical store per leg) — **poll slowly**;
  the Ops dashboard uses 15 s. An unavailable store degrades to `null`.
- **`GET /v1/stats/models`** → per-role (embedding / llm / reranker) model status
  with per-endpoint reachability, latency and pool health. Admin only: `url`
  names backend hosts. `url` is shown as `scheme://host[:port]/path` (never
  userinfo or a query string), and a failure `detail` is the server's own text
  (`HTTP 503`, `ConnectError: All connection attempts failed`); the full error is
  in the server log.
- **`POST /v1/stats/models/benchmark`** → a small, **bounded** embedding + LLM
  throughput probe with per-model timings. Admin only, and the request bounds are
  what keep it from being coaxed into a load test.

---

## Data models

**Source** (returned by query/retrieve):

| Field | Type | Notes |
|---|---|---|
| `doc_id` | string | parent document id |
| `chunk_id` | string | chunk id |
| `content` | string | chunk text |
| `score` | number | RRF fused score, or the cross-encoder score when reranking is on |
| `metadata` | object | arbitrary per-chunk metadata (see below) |
| `context` | object[] | **optional.** Neighbouring chunks of the same document, each `{ chunk_id, position, content }` and ordered by `position` (negative = before, positive = after). Present only when the request set `context_window > 0` **and** at least one neighbour is visible — never an empty list. See [Context expansion](#context-expansion-context_window) |
| `collection` | string | **optional.** The registry id this source came from. Present only on a [multi-collection](#multi-collection-retrieval-collections) request (`collections`, #253); a single-collection response is unchanged |
| `symbol_glossary` | string | **optional.** The chunk's [symbol glossary](#symbol-glossary-include_symbol_glossary) (#754). Present on **every** source if and only if the `/v1/retrieve` request set `include_symbol_glossary: true` — then `""` when the chunk has none. Absent otherwise |

`doc_id`, `chunk_id`, `content` and `score` are required; the rest are optional.
Schema: `contracts/schemas/source.json`.

---

## Retrieval pipeline

A `/v1/query` (or `/v1/retrieve`) request flows through:

1. **Query expansion** — for each requested rewrite strategy (`passthrough`,
   `multiquery`, `hyde`) on either endpoint; LLM-backed strategies are skipped
   if no LLM is wired, and unknown names are skipped too.
2. **Hybrid retrieval per variant** — dense vector search (Qdrant) **+** BM25
   (Elasticsearch) **+** optional knowledge-graph leg, each tenant-scoped.
3. **RRF fusion** — Reciprocal Rank Fusion combines the ranked lists.
4. **Cross-encoder rerank** *(optional, server-config)* — when enabled, the fused
   top-`rerank_candidates` pool is rescored by the crossencoder sidecar and cut to
   `top_k`. The rerank runs **once**, against the **original** query, however
   many variants were fused. A rerank failure falls back to the fused order.
   With rerank off, ordering and depth are unchanged.
5. **Answer generation** *(`/v1/query` only)* — an LLM grounds an answer on the
   sources; absent/failed LLM yields a retrieval-only placeholder.

The embedding model used at **query** time must match the model the corpus was
**ingested** with (vectors are model-specific); the Qdrant collection is named
`f(model, dim)` to keep models physically isolated.

---

## Metadata & filtering

`filters` is an object of equality constraints ANDed together and applied to chunk
metadata (Qdrant payload / ES keyword fields), on top of the automatic tenant
scoping. Example: `{"doc_type": "article", "year": 2021}`.

### Value grammar (#471)

A filter **value** is a string, an integer, or a boolean — or a **list of
strings** or a **list of integers**, which matches any element
(`{"doc_type": ["article", "supplement"]}`). One type per list; booleans are
scalar-only. An **empty list matches nothing**, it is not "unconstrained"
(#196).

Everything else is a **400** with a message naming the accepted grammar:

| Value | Result |
|---|---|
| `{"year": 2021}`, `{"doc_type": "article"}`, `{"is_oa": true}` | OK |
| `{"doc_type": ["article", "supplement"]}` | OK — matches any element |
| `{"doc_type": []}` | OK — matches nothing (#196) |
| `{"year": {"gte": 2025}}` | **400** — range operators are not supported |
| `{"score": 1.5}` | **400** — no floats (`2025.0` included) |
| `{"doi": null}` | **400** — no nulls |
| `{"tags": [["a"]]}` | **400** — no nested lists |
| `{"is_oa": [true]}` | **400** — booleans are scalar-only |
| `{"doc_type": ["article", 3]}` | **400** — a list is all strings or all integers |
| `{"year": "2025"}` | **400** — `year` is an integer field |

The bound is not "any scalar" — it is **what the vector store can represent**,
measured rather than assumed. Qdrant's `MatchValue` refuses a float and a null
as hard as it refuses an object, and its `MatchAny` is `list[str] | list[int]`,
so a boolean element and a mixed list were 500s too.

Two rules are worth stating on their own:

- **Range operators are not supported.** `{"gte": …}` / `{"lte": …}` are a
  planned feature (`docs/plans/date-filtering.md`), not a silent no-op — and,
  before #471, `{"year": {"gte": 2025}}` was a 500.
- **Values are matched by type, never coerced.** `year` is an integer field, so
  `{"year": "2025"}` is refused instead of doing what it used to do: match on
  the BM25 leg (Elasticsearch coerces a numeric string at query time) and match
  nothing on the vector leg (Qdrant compares typed), i.e. a hit count that
  silently depended on the retrieval mode. Send `{"year": 2025}`.

The grammar is enforced at the API boundary **and** inside all four filter
interpreters (`_build_filter` / Qdrant, `_build_query` / Elasticsearch,
`_matches` / in-memory, `payload_matches` / `get_chunks`), so a CLI or a direct
store caller gets the same refusal rather than a 500 or a silent zero-hit read.

### The declared chunk-metadata schema (#603)

`contracts/schemas/chunk_metadata.json` declares which metadata fields exist,
what type each one is, and — in ONE place rather than in each writer's head —
that **Elasticsearch nests them under `metadata.*` while Qdrant keeps them flat
at the payload top level**. The caller-facing filter key is bare in both cases
(`{"journal": "mBio"}`); it is the ES leg that applies its own prefix.

Three things follow from the declaration:

- **The ES mapping is derived from it**, and a new index is *created* with those
  types instead of inferring them from whichever document lands first. An ES
  mapping cannot be changed in place, so "inferred" is not a default that can be
  corrected later — it is how `metadata.pmid` came to be a `long` on one
  collection and a `keyword` on its peers (#594/#600).
- **The ingest boundary enforces it.** A chunk whose `pmid` is an int or whose
  `year` is a string is refused at `index_chunks` (and in the two bulk loaders
  that write to the stores without it), before either store is written and before
  the delete-prior step — so a refused batch has not destroyed what it was meant
  to replace.
- **The namespace stays open.** An undeclared key passes through and falls to the
  `metadata_strings_as_keyword` dynamic template; `additionalProperties` is
  deliberately `true`.

**Optional means optional, and absence is a state.** No producer may default a
declared field. `is_boilerplate` is the worked example: it is stamped only on a
chunk classified as non-body, so `{"is_boilerplate": false}` matches nothing and
`exclude_boilerplate` is built as a *negation of true*. A JSON `null` is accepted
wherever a value is and means what absence means — `prev_chunk_id`/`next_chunk_id`
are written as null at a document's edges on purpose.

`python/scripts/metadata_conformance.py` reports where a live collection's
mapping diverges from the declaration. It is **read-only and report-only** (exit
0 on divergence): the deployed fleet does not conform, and each divergence is a
reindex, not a fix.

Metadata carried on each chunk depends on the loader. The bulk scholarly-corpus
loader (`ingest_jsonl.py`) stamps:

| Key | Example | Notes |
|---|---|---|
| `doc_type` | `article` | `article` / `supplement` / `front-matter` / `short` |
| `doi` | `10.1128/jvi.02415-06` | recovered from filename/text when absent |
| `doi_source` | `filename` | `metadata` / `filename` / `text` |
| `title` | `...` | when present in source metadata |
| `authors` | `["A. Smith", ...]` | list |
| `year` | `2021` | best-effort |
| `n_citations` | `42` | count (full citation list is kept in the doc-level catalog, not per chunk) |
| `tenant_id` | `public` | set server-side |

---

## Embedding input policy (extra body, normalisation, length guard)

Three generic, off-by-default knobs for an embedding service that is not quite
the OpenAI API (`python/ragstack/embed_input.py`). Each is a tenant setting and
an optional field of a collection's registry entry (`collections_file` row or
registry table column): absent/`null` on the entry **inherits** the tenant
value; a value **replaces** it (no deep merge). Inheritance follows the
embedding backend: an entry inherits the tenant's values only when it uses the
tenant's embedding api **and** model (an empty entry value means the
tenant's); an entry on another api or model gets the defaults (`{}` / `[]` /
`0` / `warn`) for every field it does not set itself.

**Setting the per-collection values.** `POST /v1/collections` accepts the four
entry fields at creation (admin-only: a non-admin sending a well-formed non-null
value gets `403`, while a wrongly typed one is a `422` from request validation
first; omitted or `null` = inherit, and the stored entry is exactly what it was
before these fields existed). They are checked by the same validators as a
registry entry, and more strictly: `embedding_input_overflow` must be exactly
`warn` or `refuse`, each `embedding_input_normalize` item exactly one of the ops
(no case folding or trimming; duplicates collapse), and
`embedding_max_input_chars` a JSON integer in 0..2147483647 (`5.0` is refused).
An invalid value is `422` with the reason in `detail`, and nothing is reserved
or built. The values are persisted on the entry, and reported (as
effective values) by the create response and the listing. They are not part of
the collection's content address, so a create naming an existing id is `409`
whatever policy it sends, and a create never changes the stored values. There
is no route that changes them afterwards: edit the registry entry, as for
`max_chunks`.

On `INGEST_BACKEND=gowe` such a collection is created all the same: it can be
queried (this API embeds the query under the policy) and loaded from
precomputed embeddings, but API ingest into it answers `422` (below) until the
GoWe worker carries the policy.

```bash
curl -s "$BASE"/v1/collections \
  -H 'X-API-Key: kadmin' -H 'Content-Type: application/json' \
  -d '{"id": "dna-lib", "embedding": "genslm-emb",
       "embedding_input_normalize": ["strip_whitespace", "uppercase"],
       "embedding_max_input_chars": 10000, "embedding_input_overflow": "refuse"}'
```

| Setting / entry field | Default | Meaning |
|---|---|---|
| `EMBEDDING_EXTRA_BODY` / `embedding_extra_body` | `{}` | JSON object merged into every OpenAI-style `/v1/embeddings` request body: `{**extra, "model": …, "input": …}` — `model` and `input` always win and are refused as keys. Values must be JSON (no NaN/inf), no credential-like keys, ≤ 4 KiB (UTF-8 bytes of compact, unescaped JSON). An entry with `embedding_api: "sidecar"` that sets a non-empty one is invalid; a tenant on `EMBEDDING_API=sidecar` with it set still boots, logs one ERROR and sends nothing (the effective value, shown by `/v1/config`, is `{}`). On an entry, `{}` sends no extra field. |
| `EMBEDDING_INPUT_NORMALIZE` / `embedding_input_normalize` | `[]` | `strip_whitespace` (remove **every** whitespace character) and/or `uppercase`, comma list or JSON array, always applied in that order. Applied only to the text **sent to the embedder** (query embedding, API ingest embedding, semantic-chunking breakpoints); stored chunk content, the BM25 text and every response are untouched. |
| `EMBEDDING_MAX_INPUT_CHARS` / `embedding_max_input_chars` | `0` (off) | The length guard, in non-whitespace characters of the normalised text; an integer 0..2147483647. ragstack never cuts. |
| `EMBEDDING_INPUT_OVERFLOW` / `embedding_input_overflow` | `warn` | Over the limit: `refuse` → a query gets **`400`** `{"detail": …, "reason": "embedding_input_too_long"}` (length and limit in `detail`, nothing retrieved), an ingest chunk is quarantined like a poison input; `warn` → the query runs unchanged with a `degraded` entry `{component: "embedding", reason: "embedding_input_too_long: chars=N limit=M; …"}`, and ingest logs one warning per document with counts. `retrieval_mode: bm25` embeds nothing and is never checked. Rewrite variants (HyDE / multi-query) are not checked. |

The effective values are reported by `GET /v1/config` (tenant) and on every
`CollectionInfo` of `GET /v1/collections` (`embedding_extra_body`,
`embedding_input_normalize`, `embedding_max_input_chars`,
`embedding_input_overflow`). Two collections that differ only in these values
never share an embedding client.

Changing the extra body or the normalisation changes the vectors the service
returns, so a collection built under the old values no longer matches its
queries until re-ingested. Changing a **tenant-level** value changes what is
sent for every collection that inherits it from the next API restart, with no
re-embedding and no change to any spec hash or collection name — treat it like
changing the embedding model. A `gowe` ingest (`INGEST_BACKEND=gowe`) into a
collection whose effective extra body or normalisation is set, or whose length
limit is set with `overflow: refuse`, is refused with **`422`**: the worker
builds its own embedder and would produce different vectors (or embed what a
local ingest quarantines). A `warn`-only limit does not block it. Offline CLI tools (`scripts/`) do not read these settings.

## Configuration (server)

Key environment variables (see `python/ragstack/config.py` for the full set):

| Var | Purpose |
|---|---|
| `API_KEYS`, `API_KEY_TENANTS` | auth keys and key→tenant map (JSON) |
| `EMBEDDING_API` | `sidecar` \| `openai` |
| `EMBEDDING_SIDECAR_URL` / `EMBEDDING_ENDPOINTS` | embedding endpoint(s); multiple → load-balanced pool |
| `EMBEDDING_MODEL`, `EMBEDDING_MODEL_DIM` | must match the ingested corpus |
| `EMBEDDING_EXTRA_BODY`, `EMBEDDING_INPUT_NORMALIZE`, `EMBEDDING_MAX_INPUT_CHARS`, `EMBEDDING_INPUT_OVERFLOW` | what each embedding request carries and is checked against — see [Embedding input policy](#embedding-input-policy-extra-body-normalisation-length-guard) |
| `EMBEDDING_QUERY_PREFIX`, `EMBEDDING_PASSAGE_PREFIX`, `EMBEDDING_QUERY_EXTRA_BODY` | tenant defaults of the role-aware embedding fields (#1061), recorded into a new collection on the tenant's embedding api and model and applied to the settings-derived default collection — see [Role-aware embedding and output dimension](#role-aware-embedding-and-output-dimension) |
| `VECTOR_BACKEND` | `qdrant` \| `memory` (**test-only**: refused unless `REQUIRE_DURABLE_BACKENDS=false`) |
| `QDRANT_URL`, `QDRANT_TIMEOUT` | Qdrant instance; per-request bound in seconds (default **30**). Unset before #346 the client fell back to httpx's 5 s and a slow-but-healthy search surfaced as a bare 500; now a search that exceeds it is a **503** whose `detail` names the store, operation, collection and failure kind (`qdrant unavailable: qdrant search on "<collection>" failed: timeout`); the instance, the client's error and this knob are on the server's log line |
| `QDRANT_VECTOR_DATATYPE` | `float16` (default) \| `float32` (the opt-out), case-insensitive (#1059): now only the **default** storage type of a new collection's vectors — `float16` deliberately, see [Vector storage type](#vector-storage-type-vector_datatype) for the precision note and the upgrade note. `POST /v1/collections` takes a per-collection [`vector_datatype`](#vector-storage-type-vector_datatype) and records the resolved type (this setting when omitted) in the registry row; the API, a restore after eviction and a bulk or GoWe loader (`ingest_shard`, `load_embeddings`, `ingest_jsonl`, `ingest_chunks`) then create the physical collection with the **recorded** type. The setting applies directly only to a create that omits the field and to the tenant's default (non-registry) collection. A registry row that records no type (created before the field existed) is **not** governed by it: it is re-created `float32`, and the API backfills the row from what Qdrant stores at its next start. `float16` halves vector storage and page cache and loses nothing for a half-precision embedding model/source (GenSLM, SFR, Nemotron); for a true float32 model the ranking effect is negligible but not zero. **Applies only at creation**: an existing collection keeps its type (Qdrant cannot convert in place — switching means re-create and reload); a collection whose stored type differs is used as it is — one **warning** per store when the type was recorded for it, one **INFO** line when none is recorded (the default collection, or a pre-#1059 row before its backfill). `uint8` is not offered (it needs uint8-valued vectors). With `float32` the create request is unchanged from before the setting existed |
| `QDRANT_SEARCH_HNSW_EF` | integer **1..4096**, default unset: the query-time HNSW search depth (`hnsw_ef`) sent with every Qdrant vector search, for the default collection and every registry / user-created collection alike. Unset or empty sends no search params, so Qdrant's own default applies — the request is unchanged from before the setting existed. 0, negative, above 4096 or non-integer refuses boot (the bound is ragstack's, against a typo; Qdrant has none). Query-time only: no reindex, nothing stored changes; applies at the next API restart. The effective value is logged in the startup line `qdrant collection ready: … search_hnsw_ef=…`. See [Search depth](#qdrant-search-depth-qdrant_search_hnsw_ef) |
| `QDRANT_SEARCH_QUANTIZATION_RESCORE`, `QDRANT_SEARCH_QUANTIZATION_OVERSAMPLING` | boolean, and number **1.0..256.0**, both default unset (#1078): how every Qdrant vector search treats a collection with **quantized** vectors (binary / int8) — rescore the quantized candidates against the original vectors, and fetch *oversampling* × limit candidates before rescoring. Sent together with `QDRANT_SEARCH_HNSW_EF` as one `search_params` object carrying only the options that are set; with all three unset or empty no search params are sent and the request is unchanged from before the settings existed. Qdrant ignores both on a collection without quantized vectors, so they are safe on a tenant with mixed collections. A non-boolean rescore, or an oversampling below 1, above 256, NaN, infinite or non-numeric, refuses boot. Query-time only: no reindex, nothing stored changes; applies at the next API restart. Logged in the startup line `qdrant collection ready: … search_quantization_rescore=… search_quantization_oversampling=…`. See [Quantized collections](#quantized-collections-qdrant_search_quantization_rescore-qdrant_search_quantization_oversampling) |
| `TEXT_BACKEND`, `ELASTICSEARCH_INDEX` | `elasticsearch` \| `memory` (**test-only**, as above) for BM25 |
| `GRAPH_BACKEND`, `NEO4J_URI`, `NEO4J_USER`, `NEO4J_PASSWORD`, `NEO4J_DATABASE` | `neo4j` (durable property graph) \| `disabled` (no graph) \| `memory` (default, in-process, lost on restart — **test-only**, as above). `neo4j` requires the `neo4j` driver — the `graph` extra (`pip install ragstack[graph]`) — installed in **both** the API's environment **and** the worker image (`load_graph.py`, and `load_embeddings.py`'s graph replay, both construct `Neo4jGraphStore`; `extract_graph.py` does not — it only writes the extraction delta); it is not bundled by default. Constructing the store happens at API startup (`lifespan`), so a selected-but-missing driver is a **fatal boot-time error**, not a lazy failure on the first graph call (#404) |
| `RERANK_ENABLED`, `RERANK_CANDIDATES`, `CROSSENCODER_SIDECAR_URL` | cross-encoder rerank stage |
| `RERANKER_TIMEOUT`, `RERANKER_API_KEY` | a registered reranker with provider `vllm` (`POST <base>/v1/rerank`): whole-call bound in seconds (default **30**; connect 2 s) and its bearer key (secret; empty = no `Authorization` header; never stored in the registry) |
| `LLM_ENDPOINT`, `LLM_MODEL` | OpenAI-compatible chat endpoint for generation (empty → retrieval-only) |
| `INGEST_BACKEND` | `local` (default) \| `gowe`. Selects what a `POST /v1/ingest` `source` means and which gates run — see [POST /v1/ingest](#post-v1ingest). Under `gowe` the job is submitted to the workflow engine as the caller, so a **bearer BV-BRC identity is required** and `INGEST_ROOT` is never consulted |
| `INGEST_ROOT`, `MAX_DOCUMENT_BYTES` | ingest path confinement + size guard. **On `INGEST_BACKEND=local` only**, `INGEST_ROOT` unset → `POST /v1/ingest` and `POST /v1/ingest/upload` return **503** (an unset root would make ingest an arbitrary server-side file read); logged as a warning at startup. Under `gowe` nothing is read on this host and the gate is never reached. `INGEST_ROOT=/`, or a path that is not an existing directory, is **refused at startup**. Additionally required non-empty when `REQUIRE_DURABLE_BACKENDS=true` |
| `MAX_UPLOAD_FILES`, `MAX_UPLOAD_BYTES_PER_REQUEST`, `UPLOAD_CONTENT_TYPES` | `POST /v1/ingest/upload` bounds (#202): at most **50** files per request, at most **500 MB** across them, and the content-type allowlist (default `application/pdf,text/plain,text/markdown,application/xml,text/xml`; a PDF must also start with `%PDF`) → `413` / `415`. Each file is still capped by `MAX_DOCUMENT_BYTES`. Checked against the declared sizes before anything is staged or written (the multipart body has by then been received and spooled by the server); a request whose `Content-Length` exceeds the per-request cap (plus multipart framing) is refused with `413` before the body is read, and one without a `Content-Length` with `411`. **The deployment gateway must enforce a body cap ≈ `MAX_UPLOAD_BYTES_PER_REQUEST`** — a client that lies about `Content-Length` is only stopped there (see DEPLOYMENT.md). One ingest job per principal at a time (`429` + `Retry-After` while one is accepted/running and written to within the last 6 h; admins exempt) is not a setting. All three reported in `GET /v1/config` |
| `REQUIRE_DURABLE_BACKENDS` | default **`true`** (#651) — fail fast on a `memory` vector/text/graph backend or a missing/unreachable durable one instead of degrading to in-memory. Only test harnesses and the throwaway local/demo runs (`make run-python`, `docs/LOCAL-DEMO.md`, `docs/demo-quickstart.md`, `deploy/docker-compose.local.yml`) set it `false` |
| `TENANT_MAX_CONCURRENCY` | per-tenant admission cap on the shared embedding fleet |
| `MAX_COLLECTIONS` | bound on **active** collections in this tenant's stores (default **100**, per ADR-0003's budget; `0` disables) — `state == active` rows of the durable registry; a `dormant` (evicted, archived) collection holds no slot (#359). Physical protection, not an authorization tier — **applies to admins too**. At the bound `POST /v1/collections` evicts one LRU archived collection and proceeds; `507` when nothing is evictable. Set it from the tenant's measured ceilings: `docs/runbooks/active-collection-bound.md` |
| `ALLOW_USER_COLLECTION_CREATE` | capability gate (default **true**, ADR-0003 behaviour) on whether a non-admin may call `POST /v1/collections` at all (#287). `false` makes creation admin-only — for a deployment that must close that plane entirely, e.g. a read-only service account where every other write already 403s a non-owner. Admins are never subject to it; reported in `GET /v1/config` |
| `MAX_COLLECTIONS_PER_OWNER` | per-**owner** collection quota (default **5**, issue #290) — counts active `owner` rows for the principal (`AclStore.count_owned`), distinct from `MAX_COLLECTIONS` above (per-tenant, physical). Enforced on **acquisition**: both `POST /v1/collections` (create) and `POST /v1/collections/{id}/owner` (transfer) 409 with a structured `{owned, limit}` detail when the acquiring subject is already at the limit, checked atomically with the owner-row write so a race yields exactly one winner. Checking transfer too is what closes the create-at-limit/transfer-away/create-again evasion and the quota-poisoning attack (transferring junk onto a colleague to fill their quota). Admins are **exempt** from this quota (logged) — unlike `MAX_COLLECTIONS`, which stays admin-inclusive (ADR-0005 decision 5). `backfill_collection_owners` never refuses over this quota; it only logs a WARNING when repairing/assigning ownership at boot pushes an owner over it. `0` disables the cap; reported in `GET /v1/config` |
| `DEFAULT_ROLE` | role for keyless/unmapped callers (default **`user`**). `researcher` is a deprecated alias for `user`; `engineer`/`manager` are rejected at startup (ADR-0003). **Never applies to a bearer identity** — see `ADMIN_SUBJECTS` |
| `API_KEY_DIGESTS`, `API_KEY_DIGEST_TENANTS`, `API_KEY_DIGEST_ROLES` | **Go API only** (secret; the Python API does not read them). The digest form of `API_KEYS` / `API_KEY_TENANTS` / `API_KEY_ROLES`: `API_KEY_DIGESTS` is a JSON list whose elements are `sha256:` followed by the 64 lower-case hex characters of a key's SHA-256, and the two maps give each element its tenant and its role. The Go API accepts a key configured in either form. A digest entry never takes the default tenant or `DEFAULT_ROLE`: it needs an entry in **both** maps. The Go API refuses to start on an element in any other spelling, an element listed twice, an element missing from either map, a map entry for a digest that is not listed, or a key present in both forms with a different tenant or role; the message names the key by fingerprint (`sha256:` + 16 hex) or the element by position. `ragstack-ctl key mint` and `tenant create` write both forms and `key revoke` removes both. **A key removed by hand must be removed from all six settings**, or the Go API keeps accepting it. Default empty: a tenant without them behaves as before |
| `ADMIN_SUBJECTS` | **bearer** subjects that are admin by operator fiat, as `issuer:subject` strings (a colon-free entry is refused at startup: it would name an API-key tenant — use `API_KEY_ROLES`). The break-glass admin source: checked first, no store read, works on an empty users table, survives a store outage, and no database write can revoke it. Only the count is logged |
| `ADMIN_ROLE_CACHE_TTL_SECONDS` | how long the bearer path memoizes the stored `users.role` (default **30**, capped at **300**, `0` disables). **This TTL is the demotion lag** — a revoked admin keeps admin for that long per worker; the granting process flushes its own cache. The lookup **fails closed** (a store outage withholds elevation) |
| `COLLECTION_STORE_BACKEND`, `COLLECTION_STORE_PATH` | collection registry (`memory` \| `json` \| `sqlite` \| `postgres`). **There is no `*_SQLITE_PATH` variant** — a wrong name silently falls back to a *relative* default that resolves against the working directory, so two servers in one checkout share one registry. `REQUIRE_DURABLE_BACKENDS=true` refuses a relative path |
| `JOB_STORE_BACKEND`, `JOB_STORE_PATH` | ingest job store; same relative-path rule |
| `GRADING_STORE_BACKEND`, `GRADING_STORE_PATH` | the grading batches/tasks/verdicts store (`memory` \| `sqlite` \| `postgres`); same relative-path rule. Default `memory` — process-local, so a half-finished read dies with the process; a tenant running a real read sets `sqlite` or `postgres`. An unknown backend falls back to `memory` with a warning rather than refusing to boot an API that also serves query and ingest |
| `USER_STORE_BACKEND`, `USER_STORE_PATH`/`USER_STORE_DSN` | the tenant's **ACL database** — user profiles *and* collection ownership/shares (`memory` \| `sqlite` \| `postgres`), per tenant like every stateful store (ADR-0005). `REQUIRE_DURABLE_BACKENDS=true` forbids `memory` here |
| `ACL_BACKFILL_OWNER` | subject that inherits ownership of pre-existing (creator-less) collections at first startup after the ACL rollout (default `legacy:admin`); those collections also get a `public` read grant so they stay world-readable exactly as before |
| `WORKSPACE_URL`, `WORKSPACE_TIMEOUT` | the BV-BRC Workspace JSON-RPC endpoint the API writes a user's collection folder (`/<user>/home/.ragstack/collections/<id>/`) and uploaded sources to, and the per-request bound in seconds (default **60**). Every call carries the **caller's** token — there is no service identity — and bytes go to Shock at the upload-node URL the Workspace returns, so no Shock endpoint is configured (#356) |
| `GRAPH_MAX_TRIPLES_PER_COLLECTION`, `GRAPH_EXTRACTION_JOBS_PER_OWNER`, `GRAPH_EXTRACTION_MAX_FAILED_FRACTION` | the graph leg's budgets (#350, #291's siblings): one collection's graph may hold at most **200,000** triples (checked once per extraction by the load tool with one live count; a load that would cross it is refused whole — job error `graph_cap_exceeded`, nothing loaded, nothing archived; `0` disables); one owner may have **1** extraction in flight (a second `POST /v1/collections/{id}/graph` is `429` + `Retry-After`; admins exempt — but a *collection* never has more than one in flight, whoever calls); and the share of a version's attempted chunks whose LLM call may fail (default **0.5**) before the extract step refuses the run as an outage — exit 1, retryable, nothing archived — so an outage never becomes a delivered empty leg |
| `GRAPH_EXTRACT_CONCURRENCY`, `GRAPH_EXTRACT_CWL`, `GRAPH_EXTRACT_WORKFLOW_NAME`, `GRAPH_EXTRACT_INPUTS_JSON` | how the extraction runs on the engine: LLM calls in flight per job (default **8**), the absolute path of `graph-extract.cwl` (empty = the repo copy), the name it registers under, and a JSON object merged over the static workflow inputs — the LLM endpoint/model and the graph store URI default to `LLM_ENDPOINT` / `LLM_MODEL` / `NEO4J_URI` *as the worker sees them*, so override them here when the worker's view differs. Neo4j credentials are never inputs: the worker reads `NEO4J_USER` / `NEO4J_PASSWORD` from its own environment; the LLM API key, if any, from its `OPENAI_API_KEY` |

### Qdrant search depth (`QDRANT_SEARCH_HNSW_EF`)

`hnsw_ef` is how many candidates Qdrant's HNSW graph search keeps while it walks the graph: higher finds more of the
true nearest neighbours at the cost of latency. Measured on the GenSLM collections (1 M vectors, float16, HNSW
`m=16` / `ef_construct=100`), recall@10 against exact search was 0.960 at Qdrant's default, 0.967 at 128,
0.978 at 256 and 0.987 at 512, with median search latency 3.1 / 3.3 / 4.4 / 6.2 ms. It is a pure query-time
knob — no reindex, no change to stored data — so it can be raised or reverted with an API restart. It is
tenant-wide (no per-collection or per-request override); when the quantization settings below are set it is
sent in the same `search_params` object.
The offline tools under `python/scripts` (`search.py`, `scripts/eval/*`) do not read it: an offline evaluation
against a tenant that sets it measures Qdrant's default depth unless the tool sets its own.

### Quantized collections (`QDRANT_SEARCH_QUANTIZATION_RESCORE`, `QDRANT_SEARCH_QUANTIZATION_OVERSAMPLING`)

A collection with quantized vectors (binary or scalar int8) searches the small quantized copy first. Without
rescoring and oversampling, recall drops sharply: on 10 M GenSLM vectors (Qdrant 1.18.0, recall@10 against exact
float16 search) binary quantization alone gave 0.69 (protein) / 0.66 (DNA). With
`QDRANT_SEARCH_QUANTIZATION_RESCORE=true`, Qdrant re-ranks the candidates against the **original** vectors, so
those vectors are read on every query (from the page cache, or from disk when they are `on_disk` and not cached);
`QDRANT_SEARCH_QUANTIZATION_OVERSAMPLING=N` first fetches N × limit quantized candidates. The measured reference
point: **binary + rescore + oversampling 64 + `QDRANT_SEARCH_HNSW_EF=512` gave recall@10 0.9975 (protein) / 0.996
(DNA)** at 3.9 GB of quantized vectors per collection (against 23.9 GB float16), median cold latency 70 / 54 ms.

Both settings are tenant-wide and query-time only. Qdrant ignores them on a collection without quantized vectors.
Like `QDRANT_SEARCH_HNSW_EF`, the offline tools under `python/scripts` do not read them.

**Operator note — enabling quantization on an existing collection.** ragstack does not yet create or convert
quantized collections (that is Part B of #1078). Until then, enable it directly in Qdrant, for example binary
quantization with the original vectors moved to disk:

```bash
curl -X PATCH "$QDRANT_URL/collections/<name>" -H 'Content-Type: application/json' -d '{
  "vectors": {"": {"on_disk": true}},
  "quantization_config": {"binary": {"always_ram": true}}
}'
```

(For a collection with named vectors, use the vector's name instead of `""`; for int8, use
`{"scalar": {"type": "int8", "always_ram": true}}`.) Qdrant rebuilds the quantized copy in the background — wait for
the collection status to return to `green` before measuring — then set the two search settings and restart the API.

---

## Bulk ingestion

For large pre-extracted JSONL corpora (`{text, path, metadata}` per line), the
operator tool streams, enriches scholarly metadata, fans out embedding across
endpoints, and is resumable:

```bash
# Run from python/. --qdrant-url and --es-url have NO default (#454): the
# conventional :6333 and :9200 are the PRODUCTION stores on the deployment host,
# and this is a write path that creates an index and upserts points. Each is
# required unless the collection is routed or QDRANT_URL / ELASTICSEARCH_URL is
# explicitly configured.
cd python && python scripts/ingest_jsonl.py corpus.jsonl --tenant public \
  --qdrant-url "$QDRANT_URL" --es-url "$ES_URL" \
  --embedding-api openai \
  --embedding-url http://gpu0:9001 http://gpu1:9002 \
  --embedding-model <model> \
  --text-backend elasticsearch --es-index <idx> \
  --concurrency 16 --catalog-out corpus.catalog.jsonl
```

`--catalog-out` writes the full per-document metadata catalog (including the
extracted citation list); `--no-index` produces the catalog without embedding.

---

## Errors

**Every response carries `X-Request-Id`** — a 16-hex correlation id, stamped by
middleware and **exposed to cross-origin browser clients** (along with
`Retry-After`) so a UI can show it. It is the `rid=` on every log line the
request produced, and the `Reference:` a user reads off an error screen; see
[docs/runbooks/tracing-a-503.md](runbooks/tracing-a-503.md).

**Error body** (`contracts/schemas/error.json`):

| Field | Notes |
|---|---|
| `detail` | **required and deliberately untyped.** A **string** almost everywhere; an **array** of per-field errors for FastAPI's own `422`; an **object** `{error, owned, limit, message}` for the `owner_quota_exceeded` `409`. This is server prose and may name internal hosts, collections and settings — it is for operators and for callers that log it, not for rendering to an end user |
| `request_id` | 16-hex, the same value as the `X-Request-Id` header. Redundant on purpose: a header does not survive a user pasting the JSON into a ticket. Present on the **store-unavailable 503** of `/v1/query` and `/v1/retrieve`; absent from bodies FastAPI's own handler produces |
| `reason` | `timeout` \| `unreachable` \| `error` — the failure class of that same 503. `timeout` means we connected and the search was too slow (a retry often succeeds); `unreachable` means we never reached the store (a retry probably will not help — a connect timeout is classified here, *not* as `timeout`); `error` means the store answered unhappily. **Absent on the other 503 causes**, so treat an absent or unrecognised value as the conservative case |

| Status | When |
|---|---|
| `200` | success — **including** graceful degradation (LLM/rewrite/rerank failure returns sources with a note) |
| `202` | accepted for background work — ingest upload, collection restore, graph extraction |
| `204` | deleted: a document, a share, a group, a group member, a service-account state change, an unregistered collection, a grading batch |
| `400` | a `filters` value outside the [supported grammar](#value-grammar-471) on `POST /v1/query` / `POST /v1/retrieve` (an object such as `{"gte": 2025}`, a float, `null`, a nested list, a boolean inside a list, a list mixing strings and integers, or a string for the integer field `year`); a malformed `?cursor=` on `GET /v1/documents` (generic on purpose — the supplied value is never reflected back); a `filters` key `GET /v1/chunks` refuses while `context_window > 0`; an invalid chunk config or a non-embedding model on `POST /v1/collections`; a `permission: owner` share; a group form (`@public`, `@group:`) as an ownership-transfer `subject`; a colon-free subject on `PATCH …/role`; both an API key and an `Authorization` credential in one request; a non-Workspace `source` under `INGEST_BACKEND=gowe`; a restore without a bearer credential |
| `401` | missing, unknown or invalid credential; a disabled service account's key; or `POST /v1/collections/{id}/graph` reached with an API-key or keyless principal — the submission is made *as the user*, so there is no identity to submit with. Note the deliberate asymmetry with `POST /v1/collections/{id}/restore`, which answers **400** in that same situation: the credential there is valid and authenticated, it merely carries no Workspace token |
| `403` | authenticated but not permitted — an admin-only route or build-spec override without the role; `POST /v1/ingest` with a server-side path `source` without the admin role (`INGEST_BACKEND=local`); writing or deleting a collection you don't own (only when you *can* read it; otherwise `404`); or, on an ingest that **omitted `collection`**, `no collection accepts your uploads: name a collection you own explicitly in 'collection', or create your own (POST /v1/collections)` — which names no id |
| `404` | collection not found **or** not readable by the caller (the two are deliberately indistinguishable, so access can't be probed); an unknown share/group/job/model id; or, on any implicit-target route, `no collection is accessible to this caller` — which also names no id, and is the same state as `default: ""` from `GET /v1/collections` |
| `409` | one of the busiest codes here, and always a **state** conflict, never a permission one: a duplicate active share grant, or one to the current owner; an ownership transfer replayed (it is not idempotent) or one with no active owner row; a `lost` collection; a colliding collection spec, the reserved id `default`, or residual ACL state under the id; the owner quota (`MAX_COLLECTIONS_PER_OWNER`) — the one **object** `detail`; a service-account subject that already exists as a **human** account; revoking the last stored admin of a deployment with no other admin source; deleting the built-in `public` group or revoking an active owner row; the graph/purge/unregister lifecycle guards; a grading batch's status refusing a write (a verdict after adjudication, an adjudication or export while `open`, a replayed adjudicate) |
| `413` | the JSON body exceeds `max_json_body_bytes` (default 1 MB) on `POST /v1/ingest`, `POST /v1/collections` or `POST /v1/collections/{id}/shares`; or `POST /v1/ingest/upload` breaks a bound — a file over `max_document_bytes`, more than `max_upload_files` files, or files totalling more than `max_upload_bytes_per_request` (#202) |
| `411` | `POST /v1/ingest/upload` without a `Content-Length` (chunked transfer) — an upload must declare its length so it can be refused before the body is read (#202) |
| `415` | an uploaded file's content type is not in `upload_content_types`, or a declared PDF has no `%PDF` header (#202) |
| `422` | request body fails validation, or a request-shape bound is exceeded (`top_k`, `GET /v1/chunks` `ids`, a list `limit`) |
| `429` | rate limit exceeded (issue #87) — see below; or, on `POST /v1/ingest/upload`, an ingest job of yours is still in flight (#202: one accepted/running job per principal; `Retry-After` set, admins exempt) |
| `502` | an upstream the request is *proxying to* refused: the Workspace listing or the workflow-engine submission on a restore or a graph extraction. The registry row is left as it was, so a retry is safe |
| `503` | a durable backend is unavailable — the request fails closed rather than degrading to open. **Four distinct causes** on `/v1/query` and `/v1/retrieve`, and only the first carries `reason`/`request_id` and a fixed 5 s `Retry-After`: (1) **the store did not answer** — including a Qdrant search that exceeds `QDRANT_TIMEOUT` (#346; `detail` is `<store> unavailable: <store> <operation> on "<collection>" failed: <kind>`, the store's endpoint and error text go to the server log only); (2) the **authorization store** could not answer (fail closed — never a silent allow); (3) the collection is **`dormant`/`restoring`** (#358 — the restore is submitted as the caller, `Retry-After` set); (4) the **tenant is at capacity** (#381). Elsewhere: ingest with no `INGEST_ROOT`, and a restore on a server with no workflow engine |
| `507` | `POST /v1/collections` only: the active-collection bound (`MAX_COLLECTIONS`) is met and **nothing can be evicted** to make room. The `detail` counts the ineligible collections per reason (`not_active`, `archive_pending`, `no_archive`, `in_flight`, `protected`, `unregistered`) |

Error responses never leak filesystem paths or upstream exception text.

> **Unknown request fields are silently ignored (#457).** Every request schema in
> `contracts/schemas/` sets `additionalProperties: false`, but the Python request
> models for `/v1/query`, `/v1/retrieve` and `/v1/ingest` do not set Pydantic's
> `extra="forbid"`, so a typo'd or invented field is dropped instead of being a
> `422`. The contract is authoritative and the implementation is the bug — do not
> rely on an unknown field being either rejected *or* honoured. The admin, group,
> share and collection bodies **do** forbid extras.

### Rate limits (issue #87)

`POST /v1/ingest`, `POST /v1/ingest/upload` (one shared bucket), `POST /v1/collections`
and `POST /v1/collections/{id}/shares` each enforce a per-principal, per-hour
budget (defaults: 10, 5, and 60 respectively) — a token bucket keyed on the
caller's tenant. Exceeding it returns `429` with a `Retry-After` header (seconds
to wait). An `admin` principal is exempt from the bucket (but not from the
request-shape bounds above); if a deployment runs keyless with `DEFAULT_ROLE=admin`,
every caller inherits that exemption and the limiter becomes a no-op — the
server logs a warning at startup when that combination is configured.

**The limiter is per API process**, with no cross-process or cross-replica
coordination: N replicas behind a load balancer give an effective ceiling of N
times the configured rate, not the configured rate itself — the same caveat
`TENANT_MAX_CONCURRENCY` documents.

A request that spends a token but is then rejected for an ordinary reason
(`422` validation, `403`/`404` authorization, `415` a bad upload) still counts
against the hour — only `401` (never reaches the limiter) and `413` (checked
before the bucket) do not. This is intentional, not a bug: a client retrying a
broken payload in a loop burns its own hour rather than getting free retries.
