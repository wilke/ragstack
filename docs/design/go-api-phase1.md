# Go tenant API, phase 1 (read path): implementation plan

Status: proposal, 2026-12-23. Base: `main` c000f31e (v1.6.28). Nothing here is built.

Owner decisions this plan takes as given: the serving side moves to Go and Python
stays only as CWL steps in the tools image; the Go API is written fresh as a new
package tree and the existing stub is deleted; `contracts/openapi.yaml` and
`conformance/` are the specification; a tenant must switch between the Python image
and the Go API on the same stores and registry files, both ways, with no migration;
phase 1 is the 16 read operations and what they depend on.

## 0. How to read this document

- **FACT** paragraphs state what the code at c000f31e does, with `file:line`. Python
  paths are relative to `python/ragstack/`, Go paths to `go/`, unless they start
  with a top-level directory.
- **PROPOSAL** paragraphs are design; nothing in them exists.
- Provenance. Read first-hand: `CLAUDE.md`, ADR-0006, ADR-0007, the path list and
  the query/retrieve/error/degraded parts of `contracts/openapi.yaml`,
  `api/security.py`, `tenancy.py`, `authz.py`, `api/access.py`, `api/scope.py`,
  `api/lifecycle.py`, `api/routers/query.py`, `retrieval/retriever.py`, the cited
  ranges of `stores/qdrant.py`, `stores/elasticsearch.py`, `stores/filters.py`,
  `stores/errors.py`, `store_routing.py`, `scoring/scorers.py`, `embedders.py`,
  `embed_input.py`, `api/deps.py`, `api/main.py`, `identity/bvbrc.py`,
  `identity/cache.py`, `quota.py`, and on the Go side `go.mod`,
  `internal/ctl/drivers/sqlite.go`, `internal/ctl/jobs/store.go`,
  `internal/ctl/auth/{keys,bvbrc}.go`.
- Facts marked **[d]** were gathered by four delegated read-only passes (settings
  inventory, persistence schemas, conformance and CI, the 14 secondary handlers).
  A handful were spot-checked; the rest were not re-read. Treat **[d]** line
  numbers as accurate to a few lines and verify before porting.
- **Not read at all**: the grading store and routes, `stores/neo4j.py` beyond
  what the retriever calls, `prompts.py` beyond its wire shape, `llm.py`,
  `rewriters`, `ratelimit.py`, the OIDC identity provider, `frontend/`, every
  write handler, and the Go stub's internals beyond its import graph. Nothing was
  run against a live store; no file under `/rag/data` or `/rag/config` was read.

## 1. Corrections to the premises

The brief contains figures and names that the code does not bear out. They matter
for scoping, so they are listed once here.

| Brief says | Code says |
|---|---|
| 313 conformance tests | 317 collected items, 179 functions, 41 files (`pytest --collect-only`, **[d]**). `CLAUDE.md`'s "261 passed, 19 skipped" is also stale. |
| 40 branches on `impl == "python"` | 38 code branches (2 more are docstrings) plus `conformance/test_version.py:48` (skips the file when `impl == "go"`) and `:74` **[d]**. |
| `QDRANT_SEARCH_*` quantization search params | Only `QDRANT_SEARCH_HNSW_EF` exists (`config.py:190`, used at `stores/qdrant.py:423-428`). No quantization, rescore or oversampling parameter is sent on search. Since #1078 Python has `QDRANT_SEARCH_QUANTIZATION_RESCORE` and `QDRANT_SEARCH_QUANTIZATION_OVERSAMPLING` (`config.py:221-222`); they are Phase 0 in the Go settings table (`internal/settings/fields.go`), and the Go search body does not send them yet (tracked in #1124). |
| JWT/RSA for BV-BRC tokens | BV-BRC tokens are pipe-delimited `key=value` strings signed RSA PKCS#1 v1.5 over SHA-1 (`identity/bvbrc.py`; Go port at `internal/ctl/auth/bvbrc.go`). JWT applies only to the OIDC provider. |
| `GET /v1/collections?counts=false` (ADR-0007 allowlist) | `list_collections` takes no query parameter (`api/routers/collections.py:319` **[d]**). `counts` exists on `GET /v1/stats/tenants` (`api/routers/stats.py:211` **[d]**). |
| a CI job in `ci.yml` | `.github/workflows/ci.yml:50-51` triggers on `workflow_dispatch` only; it has no conformance job at all. |
| (implicit) ADR-0006 permits this | ADR-0006 is "Proposed" and says the online plane stays Python with the Go scaffold frozen. A superseding ADR is required (step P1). |

## 2. Package layout and dependencies

### 2.1 Facts

- Module `github.com/ragstack/ragstack`, `go 1.23.0`, toolchain `go1.23.12`
  (`go.mod`). Direct dependencies in use: `go-chi/chi/v5` v5.2.0,
  `modernc.org/sqlite` v1.34.5, `google/uuid`, `filippo.io/age`, the MCP go-sdk.
  There is no YAML library, no Postgres driver, no Qdrant or Elasticsearch client.
- The stub is `cmd/api`, `internal/api`, `internal/auth`, `internal/config`,
  `internal/grading`. Its only importers are itself and `cmd/api/main.go:13-14`
  (grep over `go/`), so deleting it breaks nothing in `internal/ctl`. `Makefile:97`
  builds `./cmd/api`.
- `internal/ctl` already has: a BV-BRC verifier that is a deliberate port of the
  Python one (`internal/ctl/auth/bvbrc.go`), a key fingerprint helper
  (`internal/ctl/auth/keys.go`), a SQLite opening convention
  (`internal/ctl/jobs/store.go:216-223`: WAL, `busy_timeout(10000)`,
  `synchronous(NORMAL)`, `_txlock=immediate`), an env-file parser
  (`internal/ctl/envfile`), and an in-repo code generator with a staleness test
  (`internal/ctl/authz/gen` writing `matrix_gen.go`).
- Python talks to Qdrant over REST (`AsyncQdrantClient(url, api_key, timeout)`,
  `api/deps.py:200-256`) and to Elasticsearch through `elasticsearch-py` 8.x.

### 2.2 Proposal: tree

All new code lives under `go/internal/tenantapi/` plus one command. The name
separates it from `internal/ctl/api` (the control plane's HTTP surface).

```
go/cmd/ragstack-api/main.go      flags, settings.Load, tenantapi.Run; under 80 lines
go/internal/settings/            shared with ctl later: field table, env parsers, Load
go/internal/tenantapi/
  app/        wiring: builds every component from settings, owns start/stop order
  httpapi/    chi router, middleware (request id, summary line, recover, CORS,
              root path), error envelope, one file per operation group
  wire/       request and response structs for the 16 operations, JSON rules
  authn/      Principal, API-key table, bearer verification, role resolution
  identity/   BV-BRC verifier (moved from ctl/auth), credential cache, key cache
  authz/      resolve_access, resolve_read_many, enforce, filter_readable
  tenancy/    readable tenants, scope filters, allowlist, shared-scope widening
  registry/   collection registry: Entry, json | sqlite | postgres readers, reload
  aclstore/   shares, groups, group_members, users: read queries; upsert_seen
  jobstore/   jobs, job_items: read queries (memory | sqlite | postgres)
  lifecycle/  state cache (5 s), gate, last-access tracker and flush
  filters/    filter grammar validation; one AST consumed by vector and text
  vector/     Qdrant REST client: naming, search, retrieve, count, filter build
  text/       Elasticsearch REST client: search, composite listing, count
  embed/      sidecar and OpenAI-style embedders, input policy, role prefixes
  rerank/     sidecar and vLLM rerankers, chain, breaker, strict mode
  generate/   LLM client, prompt templates, rewriters (query only)
  retrieval/  leg orchestration, RRF, shaping, multi-collection, context expansion
  quota/      per-tenant concurrency limiter
  obs/        stage timers, "request complete" line, latency rollup
  version/    build stamp, started_at
  modelreg/   models registry file reader
```

Rules: `httpapi` is the only package that imports `net/http` server types;
`retrieval` depends on interfaces (`VectorSearcher`, `TextSearcher`, `Embedder`,
`Reranker`), never on `vector`/`text` directly, so tests use fakes; `authz` and
`tenancy` import no store client; `settings` imports nothing from `tenantapi` or
`ctl`.

### 2.3 Proposal: dependencies

| Need | Choice | Why |
|---|---|---|
| Router | `chi` v5 (already present) | No reason to add a second router. |
| Qdrant | hand-written REST client over `net/http` | Python uses REST on the same URL; the read path needs four endpoints (`points/query`, `points` retrieve, `points/count`, `collections/{name}`). The official Go client is gRPC-only, which means a different port than the one in every tenant's `QDRANT_URL` and in `QDRANT_COLLECTION_ROUTES`. |
| Elasticsearch | hand-written REST client | Four endpoints (`_search`, `_count`, `_cat`/`_stats` for store stats, cluster health). Avoids the official client's product check and its weight; request bodies must be byte-comparable to Python's for the comparison run, which is easier when we build them ourselves. |
| SQLite | `modernc.org/sqlite` (already present) | Pure Go, no cgo, same driver as ctl. |
| Postgres | `github.com/jackc/pgx/v5` with `pgxpool` | New dependency. Native types, context cancellation, no `database/sql` indirection. Needs an owner yes (section 8, Q1). |
| BV-BRC tokens | stdlib `crypto/rsa`, `crypto/sha1`, `crypto/x509` | Move `internal/ctl/auth/bvbrc.go` to `internal/tenantapi/identity` (or a neutral `internal/identity`) and have ctl import it; one verifier, replayed against `contracts/fixtures/identity/bvbrc/vectors.json`. |
| OIDC (JWT/JWKS) | not in phase 1 | `IDENTITY_PROVIDER=oidc` makes the Go API refuse to start with a clear message. No tenant on record uses it for serving; confirm (Q2). |
| YAML | none | The contract is read by tests through `python3 -c` (the ctl generator's existing approach) or through `contracts/schemas/*.json`, which are plain JSON. |

### 2.4 Proposal: request and response types are hand-written, schema-checked

Recommendation: hand-write `wire` structs for the 16 operations and prove them
against the contract in tests; do not adopt a third-party OpenAPI generator.

Reasons, all from the code:

1. The contract is OpenAPI 3.1.0 with 88 `additionalProperties: false` objects.
   The mainstream Go generators target 3.0 and do not emit strict decoding.
2. Omitted-versus-null is part of the contract. `QueryResponse` drops fields that
   are `None` through a custom serializer (`api/routers/query.py:320-376`);
   `degraded` is omitted when empty; prompt templates omit unset fields. Generated
   `*T` with `omitempty` gets some of these right and some wrong, silently.
3. `Error.detail` is untyped (string, or a list of validation objects) in
   `contracts/schemas/error.json`.
4. Filter values must keep the integer/float distinction (`2025` valid, `2025.0`
   rejected; `stores/filters.py:278-368`), which needs `json.Decoder.UseNumber`
   and a custom type, not a generated `interface{}`.

Checks that replace the generator: (a) a Go test validates golden responses for
each operation against `contracts/schemas/*.json` (a small JSON-Schema subset
validator of our own, about 300 lines, or one test-only dependency; Q3);
(b) request decoding uses `DisallowUnknownFields` wherever the schema says
`additionalProperties: false`; (c) the conformance suite. If the owner prefers
generation, the fallback is an in-repo generator in the style of
`internal/ctl/authz/gen`, emitting only the plain structs and leaving the four
cases above hand-written.

## 3. Settings

### 3.1 Facts

- `config.py` defines 206 fields **[d]**. `model_config` (`config.py:1609-1613`
  **[d]**) sets `env_file=".env"`, UTF-8, `hide_input_in_errors`; no prefix, no
  aliases; the env name is the upper-cased field name. `PORT` is not a field.
- pydantic-settings 2.14.2 decoding: scalar fields take the raw string; complex
  fields (list, dict) are JSON-decoded; fields annotated `NoDecode` go through
  `_split_list_env` (`config.py:71-82` **[d]**), which accepts a JSON list or a
  comma-separated string. Booleans accept exactly `0 off f false n no` and
  `1 on t true y yes`, case-insensitive, without whitespace stripping.
- JSON-only fields (an empty string fails to parse, traced not run **[d]**):
  `API_KEYS` (1148), `API_KEY_TENANTS` (1152), `API_KEY_ROLES` (1159),
  `ALLOWED_ORIGINS` (1299), `TENANT_COLLECTIONS` (1298),
  `QDRANT_COLLECTION_ROUTES` (229), `ES_COLLECTION_ROUTES` (1078).
- Splitter fields **[d]**: `MODEL_URL_ALLOWLIST` (439), `EMBEDDING_ENDPOINTS`
  (473), `ADMIN_SUBJECTS` (1195), `IDENTITY_ISSUER_ALLOWLIST` (1224),
  `IDENTITY_OIDC_*` (1253-1254), `LOG_DAMPEN_LOGGERS` (1547),
  `UPLOAD_CONTENT_TYPES` (887).
- Custom decoders **[d]**: `EMBEDDING_EXTRA_BODY` (499) and
  `EMBEDDING_QUERY_EXTRA_BODY` (526) through `validate_extra_body`
  (`embed_input.py:257`: at most 4096 bytes canonical, refuses `model`/`input`
  and credential-like keys); `EMBEDDING_QUERY_PREFIX`/`_PASSAGE_PREFIX` (524-525)
  through `decode_prefix_setting`; `EMBEDDING_INPUT_NORMALIZE` (504).
- Validators that refuse to start **[d]**: `qdrant_vector_datatype` in
  `float32|float16` (174), `qdrant_search_hnsw_ef` in 1..4096 (192/199),
  `reranker_provider` in `sidecar|vllm` (1460), `reranker_fallback` in
  `sidecar|none` (1469), `_validate_vllm_reranker` with the URL allowlist (1478);
  at lifespan, `validate_role_settings` (`api/security.py:922-987`) and
  `validate_admin_subjects_settings` (`api/security.py:1032-1150`).
- Go already encodes part of this **[d]**: `internal/ctl/envfile/envfile.go`
  parses the tenant.env grammar (quoting, refuses `export`, `$` expansion and
  continuations; last assignment wins, `Get` at L350; `RenderJSONValue` at L617
  writes compact JSON in single quotes). `internal/ctl/settings/settings.go`
  classifies every key as Public (159), ExecutableSurface (37) or Secret
  (`Classify` L347-365, secret regex L56) but holds no types or defaults.
  `settings/rules.go` holds 25 typed rules and the pydantic knowledge:
  `pydanticBool` (L94-102), `decimalFloat` (L66-71), `decimalInt` (L300-302), the
  no-strip note (L808-811). `settings/surface.go` mirrors `_split_list_env`
  (`splitURLList` L315-316), checks route maps (`checkRoutes` L433-460) and
  refuses `ROOT_PATH`/`PORT` as gateway-owned (L84-94).
  `settings/catalogue_test.go:70-104` cross-checks names only against `config.py`.
- Known oddities **[d]**: `LLM_MAX_OUTPUT_TOKENS` is classified Secret by the
  `TOKEN` regex; the old stub reads `POSTGRES_URL` and `FAISS_SIDECAR_URL`, which
  Python does not have; `internal/ctl/adopt/adopt.go:844` mentions
  `JOB_STORE_DSN`, which Python does not have (jobs use `POSTGRES_DSN`,
  `api/deps.py:2664-2666`).

**Corrected by step P15 — `MODEL_URL_ALLOWLIST` (deliberate difference from
Python).** `config.url_allowed` lets an allowlist entry without a port permit
*any* port on that host, so the default `["http://localhost",
"http://127.0.0.1"]` lets a registered model point at Qdrant `:6333`,
Elasticsearch `:9200`, the ctl or another tenant's API, which then receives
the query, the passages and `RERANKER_API_KEY`. Go has ONE gate,
`internal/settings/urlgate.go` (`URLAllowed`, `Settings.ModelURLAllowed`),
used by `tenantapi/rerank` for every registry reranker and by
`tenantapi/embed` for every embedding endpoint a collection's registry entry
supplies (Python gates neither at use; the tenant's own endpoints are trusted
as settings). Its rules: strict `net/url` parsing — userinfo, fragments,
percent-escapes, non-ASCII or control characters, bracketed hosts that are
not IPv6 literals and non-http(s) schemes are refused; scheme and host compare
exactly after ASCII lower-casing; a malformed entry is skipped with a start-up
warning and does not affect the others; and the port rule is **strict by
default**: a portless entry matches only port 80/443, an entry with a port
only that port. Python's any-port rule is available only through the Go-only
`MODEL_URL_ALLOWLIST_PORTLESS_ANY=true`, a migration aid (default `false`).
`RERANKER_BASE_URL`, the tenant's own setting, is still checked at start-up
with Python's port rule. **Before a tenant moves to Go**, its operator lists
every model-registry and collection embedding endpoint as a `host:port` entry
(`MODEL_URL_ALLOWLIST='["http://127.0.0.1:8011","http://localhost:50053"]'`),
or sets `MODEL_URL_ALLOWLIST_PORTLESS_ANY=true` until they have. The
differential test (`urlgate_test.go`, table generated from Python by
`testdata/gen_allowlist.py`) holds Go to never allowing what Python refuses.

### 3.2 Proposal: `go/internal/settings`

One table is the single Go definition; everything else derives from it.

```go
type Kind int      // String, Int, Float, Bool, Seconds, JSONList, JSONMap,
                   // SplitList, ExtraBody, Prefix, Enum, URL
type Class int     // Public, ExecutableSurface, Secret   (ctl's three classes)
type Field struct {
    Name    string            // env name, e.g. "QDRANT_TIMEOUT"
    Kind    Kind
    Default string            // textual, in the same form tenant.env would carry
    Allowed []string          // for Enum
    Min, Max *float64         // numeric bounds from the validators
    Class   Class
    Phase   int               // 1 = read by the phase-1 API; 0 = known, not read
    Source  string            // "config.py:128"
}
var Fields = []Field{ ... }   // all 206, Phase set on the ~105 listed below
type Settings struct { ... }  // typed struct, one member per Phase>=1 field
func Load(env map[string]string) (*Settings, []Problem)
```

- Parsers are moved, not rewritten: `pydanticBool`, `decimalInt`, `decimalFloat`
  from `ctl/settings/rules.go` and `splitURLList` from `surface.go` become
  exported functions of `internal/settings`; ctl imports them. Later,
  `ctl/settings.Classify` is replaced by a lookup in `Fields` and the 25 rules by
  `Kind`/`Allowed`/`Min`/`Max`. Phase 1 does not change ctl behaviour; it only
  moves the helpers (step P2) and adds a test that `Fields[i].Class` equals
  `ctl/settings.Classify(name)` for all 206 names, so the two cannot drift before
  the replacement.
- Parity test, extending the `catalogue_test.go` approach: parse `config.py` with
  a small Python helper invoked by the test (`python3 -c`, AST only, no import of
  ragstack) and compare name, default and annotation kind for every field. A new
  Python field fails the Go build until it is listed, with `Phase: 0` if unused.
- Source of values: the process environment, exactly as the unit hands it over.
  The Go API does not read `.env` from its working directory. FACT: under the ctl
  a tenant's `tenant.env` reaches the process as environment; whether any tenant
  still relies on Python's own `.env` file loading was not checked (Q4).
- Unknown variables are ignored (matching what pydantic does with process
  environment). A known `Phase: 0` key is accepted silently. A key Python would
  reject at startup (bad enum, bad bool, unparsable JSON) is also a startup
  failure in Go, with the same key named, so a tenant.env that boots one
  implementation boots the other. This symmetric-refusal rule is tested by a table
  of bad values run through both `Load` and (in CI) `Settings()`.
- Secrets: `Settings` has a `Redacted()` view used by `/v1/config` and logs;
  `Class == Secret` values never reach a formatter.

### 3.3 Fields phase 1 reads

Defaults and lines are **[d]** unless the field appears in a file read first-hand.

| Group | Fields (default; config.py line) |
|---|---|
| Vector | `VECTOR_BACKEND` (111), `QDRANT_URL` (119), `QDRANT_API_KEY` secret (120), `QDRANT_COLLECTION` (121), `QDRANT_TIMEOUT`=30 (128), `QDRANT_VECTOR_DATATYPE`=float16 (172), `QDRANT_SEARCH_HNSW_EF` (190), `QDRANT_COLLECTION_EXPLICIT` (217), `QDRANT_COLLECTION_ROUTES` JSON map (229) |
| Text | `TEXT_BACKEND`=memory (1039), `ELASTICSEARCH_URL` (1040), `ELASTICSEARCH_INDEX` (1041), `ELASTICSEARCH_API_KEY` secret (1042), `ELASTICSEARCH_TIMEOUT` (1049), `ES_COLLECTION_ROUTES` (1078), `TEXT_SYMBOL_GLOSSARY_BOOST` (857) |
| Graph | `GRAPH_BACKEND` (1086), `NEO4J_*` (1087-1090), `GRAPH_CONTEXT_SCORE` (1348), `GRAPH_CONTEXT_DEPTH` (1349), `GRAPH_MIN_CONFIDENCE` (1354), `GRAPH_QUERY_ENTITY_MAX`=5 (1360), `GRAPH_QUERY_NGRAM_MAX`=3 (1361). Phase 1 supports `disabled` only; see 4.3.9 |
| Registry | `COLLECTIONS_FILE` (244), `COLLECTIONS_JSON` (245), `DEFAULT_COLLECTION_ID` (260), `COLLECTION_STORE_BACKEND`=json (276), `_PATH` (277), `_DSN` (278), `COLLECTION_MANIFEST_DIR` (459), `TENANT_COLLECTIONS` (1298), `MODELS_REGISTRY_FILE` (434), `MODEL_URL_ALLOWLIST` (439) |
| Embedding | `EMBEDDING_MODEL` (102), `EMBEDDING_API`=sidecar (462), `EMBEDDING_SIDECAR_URL` (463), `EMBEDDING_ENDPOINTS` (473), `EMBEDDING_MAX_CONCURRENCY`=8 (474), `EMBEDDING_HEALTH_PATH` (479), `EMBEDDING_MODEL_DIM`=768 (487), `EMBEDDING_EXTRA_BODY` (499), `EMBEDDING_INPUT_NORMALIZE` (504), `EMBEDDING_MAX_INPUT_CHARS` (509), `EMBEDDING_INPUT_OVERFLOW` (510), `EMBEDDING_QUERY_PREFIX` (524), `EMBEDDING_PASSAGE_PREFIX` (525), `EMBEDDING_QUERY_EXTRA_BODY` (526), `OPENAI_API_KEY` secret (96) |
| Rerank | `RERANKER_MODEL` (1388), `RERANK_ENABLED`=true (1397), `RERANK_CANDIDATES`=50 (1398), `RERANK_INCLUDE_SYMBOL_GLOSSARY`=true (1412), `RERANK_GLOSSARY_TIMEOUT`=2.0 (1419), `CROSSENCODER_SIDECAR_URL` (1420), `RERANKER_TIMEOUT`=30 (1425), `RERANKER_PROVIDER` (1433), `RERANKER_BASE_URL` (1437), `RERANKER_FALLBACK` (1440), `RERANKER_FALLBACK_MODEL` (1444), `RERANKER_BREAKER_THRESHOLD`=3 (1447), `RERANKER_BREAKER_COOLDOWN`=60 (1450), `RERANKER_STRICT_MAX_WAIT`=120 (1453), `RERANKER_API_KEY` secret (101) |
| Retrieval | `TOP_K` (1319), `RETRIEVAL_CANDIDATE_MULTIPLIER`=2 (1323), `RRF_K`=60 (1324), `RETRIEVAL_MAX_PER_DOC` (1332), `RETRIEVAL_DEMOTE_BOILERPLATE` (1341), `MULTIQUERY_N` (1342), `MAX_TOP_K`=100 (1013), `MAX_CHUNK_IDS`=200 (1015), `MAX_LIST_LIMIT`=500 (1019) |
| Generation | `LLM_MODEL` (103), `LLM_ENDPOINT` (108), `LLM_MAX_CONTEXT_CHARS`=8000 (1363), `PROMPT_TEMPLATES_FILE` (1370), `LLM_MAX_OUTPUT_TOKENS`=512 (1387) |
| Auth | `API_KEYS` secret (1148), `API_KEY_TENANTS` secret (1152), `API_KEY_ROLES` secret (1159), `DEFAULT_ROLE`=user (1163), `SERVICE_ACCOUNT_DISABLED_CACHE_TTL_SECONDS`=30 (1176), `ADMIN_SUBJECTS` (1195), `ADMIN_ROLE_CACHE_TTL_SECONDS`=30 (1209), `IDENTITY_PROVIDER`=none (1218), `IDENTITY_ISSUER_ALLOWLIST` (1224), `IDENTITY_CACHE_TTL_SECONDS`=300 (1240), `IDENTITY_KEY_CACHE_TTL_SECONDS`=86400 (1242), `IDENTITY_HTTP_TIMEOUT_SECONDS`=5 (1243), `IDENTITY_CLOCK_SKEW_SECONDS` (1245), `ACL_BACKFILL_OWNER` (1289; read to refuse, not to backfill) |
| Stores of record | `USER_STORE_BACKEND`=memory (1277), `_PATH` (1278), `_DSN` (1279), `JOB_STORE_BACKEND`=memory (1024), `JOB_STORE_PATH` (1025), `POSTGRES_DSN` secret (1142), `REQUIRE_DURABLE_BACKENDS`=true (118) |
| Serving | `ALLOWED_ORIGINS` (1299), `ROOT_PATH` (1316), `TENANT_MAX_CONCURRENCY`=0 (989), `LOG_LEVEL` (1507), `LOG_FORMAT`=logfmt (1514), `LOG_DAMPEN_LOGGERS` (1547), `LATENCY_ROLLUP_SECONDS`=300 (1563), `COLLECTION_ACCESS_FLUSH_SECONDS`=60 (1579), `COLLECTION_STATE_CACHE_SECONDS`=5.0 (1585), `COLLECTION_RESTORE_RETRY_AFTER`=30 (1588) |
| Config echo only | whatever else `/v1/config` emits (`api/routers/admin.py:130` **[d]**): the port lists the exact allowlist from that handler; fields not otherwise used are read and echoed, nothing more |

Not read by Go, and their presence is not an error: every ingest, upload, GoWe,
DOI, chunking, KG-extraction, grading and backup/eviction setting, and the three
`RATE_LIMIT_*_PER_HOUR` fields (`config.py:999-1001`). FACT: none of the 16
operations uses `rate_limited`; the buckets guard ingest, upload, collection create
and shares only (`api/routers/collections.py:1085,2498`,
`api/routers/documents.py:1710,2168`). The read path's only quota is `tenant_slot`
on query, retrieve and chunks (`api/routers/query.py:901,1171,1282,1385`).

New settings proposed by this plan (section 5), all ignored by Python as process
environment: `REQUEST_DEADLINE_SECONDS`, `QUERY_PARTIAL_LEGS`,
`TENANT_QUEUE_WAIT_SECONDS`, `API_KEY_DIGESTS`, `API_KEY_DIGEST_TENANTS`,
`API_KEY_DIGEST_ROLES`, `REGISTRY_RELOAD_SECONDS`, (step P15)
`MODEL_URL_ALLOWLIST_PORTLESS_ANY`, and (step P11) `GO_REGISTRY_TOUCH_ENABLED`
(default `false`: the Go API writes no registry file until an operator sets it;
see 4.4, "Corrected by step P11"). Whether pydantic's default
`extra="forbid"` rejects them when they arrive through a `.env` file rather than
the process environment was reasoned from the library's behaviour, not run (Q4).

## 4. Read-path port map

### 4.1 Cross-cutting behaviour (owned by `httpapi`, `authn`, `authz`, `obs`)

FACTS:

- Middleware and handlers: `api/main.py:56-321`. Exception mapping:
  `StoreUnavailable` → 503 `{detail, reason, request_id}` + `Retry-After: 5`
  (74-116); `RerankUnavailable` → 503 `reason: rerank_unavailable` (119);
  `EmbeddingInputTooLong` → 400 `reason: embedding_input_too_long` (134);
  `EmbeddingDimensionError` → 502 (147); unhandled → 500 (161).
- Request id: `uuid4().hex[:16]`, returned as `X-Request-Id`; an inbound
  `X-Request-ID` is never echoed (`observability/middleware.py:168-181,341-346`
  **[d]**). Contract pattern `^[0-9a-f]{16}$`.
- Plain `HTTPException` bodies are `{"detail": ...}` with no `request_id` **[d]**.
  The Go stub's `writeError` adds one; the new code must not.
- Authentication (`api/security.py`): `X-API-Key` and `Authorization` together →
  400; neither, with auth configured → 401; keyless with nothing configured →
  `DEFAULT_TENANT` principal (849-901). Key lookup compares against every key in
  constant time, rejects non-ASCII with 401, and maps an unmapped key to
  `DEFAULT_TENANT`/`DEFAULT_ROLE` (165-197). A key bound to a disabled service
  account → 401 "service account is disabled"; that check fails OPEN and caches
  per subject for the TTL, at most 10k entries (254-351). Bearer: optional
  `Bearer ` prefix (657-669); verify; subject = `issuer:sub`; role = admin when
  the subject is in `ADMIN_SUBJECTS` or the stored role is admin, the latter
  failing CLOSED and cached (568-654); provider unreachable → 503; profile
  `upsert_seen` debounced to once per 300 s per subject (683-779).
- BV-BRC verification order (`identity/bvbrc.py`): parse → `SigningSubject`
  allowlist → expiry with skew → signature → read `un`, `tokenid`; signing keys
  fetched over HTTP, cached, refetched once on an unknown key. Verified
  credentials are cached under `sha256(credential)`, TTL 300 s capped, 10k entries
  (`identity/cache.py`).
- Authorization (`authz.py:63-200`, `api/access.py:115-191`): admin bypasses,
  logged; owner has every right; any active grant (direct, via a group, or the
  `public` group) confers read; a store error raises `AuthzUnavailable` → 503
  without `Retry-After`. `enforce_access`: a caller who cannot read gets 404 with
  the same body as an unknown id; a write or owner denial is 403 only when the
  caller can read; with auth unconfigured read and write checks are no-ops
  (`auth_configured`, 67-72). The lifecycle gate runs inside `enforce_access`,
  after authorization. `filter_readable` does not run the gate.
- Summary line "request complete" with `status, outcome, wall_ms, inflight,
  self_ms, coll, colls, qsha, <stage>_ms="sum/count", by_coll`
  (`observability/middleware.py:225-252`, `observability/stages.py:104-115`
  **[d]**); "latency rollup" only for query and retrieve
  (`observability/histogram.py:395-421` **[d]**).

PROPOSALS:

- `authn.Principal{Tenant, Role, Token, TokenID, TokenExp, Issuer, Subject}`
  mirrors the Python dataclass. `authn.Authenticator.Resolve(r) (Principal, error)`
  is called by one chi middleware; handlers read the principal from context and
  never look at headers.
- `httpapi.Fail(w, status, detail)` writes `{"detail": ...}`;
  `httpapi.FailStore(w, r, err)` writes the three-field 503. No other error
  writer exists. A unit test pins the exact bytes of each error against
  `conformance/test_error_shape.py` expectations.
- FastAPI's request-validation 422 body (`{"detail":[{type, loc, msg, input}]}`)
  cannot be reproduced message-for-message. Proposal: emit 422 with
  `detail: [{loc, msg, type}]` where `loc` and `type` match pydantic for the
  cases the suite and the UI check, and `msg` is our own. FACT: which tests assert
  on 422 message text was not enumerated (Q5).
- Unknown route and wrong method: behaviour of both servers unverified **[d]**;
  the port copies Starlette (404 `{"detail":"Not Found"}`, 405
  `{"detail":"Method Not Allowed"}`) and a test pins it.
- `obs` emits the same summary line with the same field names so the baseline
  method in 6.4 can read both implementations with one parser.

### 4.2 The 16 operations

Stores: Q = Qdrant, E = Elasticsearch, R = collection registry, A = ACL/group/user
store, J = job store, F = a file. Lines for the secondary handlers are **[d]**.

| # | Operation | Python handler | Calls / touches | Authorization | Go owner |
|---|---|---|---|---|---|
| 1 | `GET /health` | `api/routers/health.py:12` | nothing | none | `httpapi` |
| 2 | `GET /v1/health/deep` | `api/routers/health_deep.py:311` | Q, E, graph, J, reranker, embedder, LLM, ingest engine, DOI resolver probes; routed-store probes concurrent, 3 s bound, 10 s verdict cache; always 200; fixed component order | authenticated (confirm role in the port) | `httpapi` + each client's `Probe` |
| 3 | `GET /v1/version` | `api/routers/version.py:50`, `version.py:631` | env `RAGSTACK_GIT_TAG`/`_SHA`, process start time | none | `version` |
| 4 | `POST /v1/query` | `api/routers/query.py:1382-1531` | as retrieve, then rewriters, prompt template, LLM; fallback answers `"[LLM not configured] ..."` and `"[answer generation failed] ..."` | as retrieve; `tenant_slot` | `httpapi/query.go`, `retrieval`, `generate` |
| 5 | `POST /v1/retrieve` | `api/routers/query.py:1168-1250` | `_resolve_retrieval` (997-1094) → `_retrieve_fused` (667-767) → `_maybe_rerank` (486-583) → `_expand_sources` (844-878); R, A, Q, E, embedder, reranker | per collection: allowlist (912-932), `enforce_access(read)` incl. lifecycle; scope filters; `tenant_slot` | `httpapi/retrieve.go`, `retrieval` |
| 6 | `GET /v1/collections` | `api/routers/collections.py:319` | R in insertion order; per entry Q and E tenant counts (unbounded gather); manifest file per entry; `default` per caller via `pick_default` | `filter_readable` (no lifecycle gate); confined callers see permitted ids only | `httpapi/collections.go`, `registry` |
| 7 | `GET /v1/chunks` | `api/routers/query.py:1278-1323` | Q retrieve by point id for id × readable tenant, payload re-check (`stores/qdrant.py:862-909`) | empty `ids` returns before any ACL check; otherwise as retrieve for one collection; `MAX_CHUNK_IDS`; `tenant_slot` | `httpapi/chunks.go`, `vector` |
| 8 | `GET /v1/prompt-templates` | `api/routers/query.py:1257-1275`, `prompts.py:739` | F `PROMPT_TEMPLATES_FILE` + built-ins | authenticated | `generate` |
| 9 | `GET /v1/models/available` | `api/routers/collections.py:3030` | F `MODELS_REGISTRY_FILE`; tasks `llm`, `reranker`; no probing | authenticated | `modelreg` |
| 10 | `GET /v1/documents` | `api/routers/documents.py:2411` | `resolve_default_entry` → E composite aggregation on `doc_id`; cursor = urlsafe base64 of `doc_id`; `X-Next-Cursor`; bad cursor → 400 "malformed pagination cursor"; any other failure incl. store outage → 200 `[]` (2440-2470, read) | `enforce_access(read)` on the caller's default entry; scope = `readable_tenants(tenant)`, NOT share-widened | `httpapi/documents.go`, `text` |
| 11 | `GET /v1/ingest/{job_id}` | `api/routers/documents.py:2366` | J `get` with tenant scope (`jobstore.py:221-256`); no GoWe polling on read | tenant-scoped; unknown or foreign id → 200 with `status: "unknown"` | `httpapi/jobs.go`, `jobstore` |
| 12 | `GET /v1/jobs` | `api/routers/jobs.py:42` | J `list_jobs` newest first, `limit` 1..100 default 25, item counts per job (N+1) | admin | same |
| 13 | `GET /v1/config` | `api/routers/admin.py:130` | settings allowlist; `_redact_url` (L38) strips userinfo only | admin | `httpapi/admin.go`, `settings` |
| 14 | `GET /v1/stats/stores` | `api/routers/stats.py:111` | Q, E, graph counts; degrades per store | admin (confirm) | `httpapi/stats.go` |
| 15 | `GET /v1/stats/tenants` | `api/routers/stats.py:211` | Q `count_tenants` (exact, 5 s, falls back to estimate; `stores/qdrant.py:804-842`), E; `counts` param; `auth_enabled = bool(api_keys)` | admin | same |
| 16 | `GET /v1/stats/models` | `api/routers/models.py:118` | probes embedder, reranker, LLM, 4 s each, no cache | authenticated (confirm) | same |

Rows marked "confirm" carry an auth level that was reported, not read; the port
takes the gate from `api/main.py:248-321` and the router decorators, and the
authz conformance tests decide.

Contract gaps found on the way **[d]**: `version_response.json` requires
`python` (the interpreter version) and has `impl` enum `[python, go]`, so Go has
nothing truthful for `python` (Q6); Python's `/v1/config` emits
`doi_enrichment_enabled`, which `config_response.json` does not list; no
conformance test covers `/v1/stats/tenants`.

### 4.3 Behaviours that are easy to get subtly wrong

**4.3.1 Physical collection names.** FACT: `stores/qdrant.py:192-255`. `_slug`
(192) normalises; `collection_name` (196-255) derives the physical name from the
model, dimension and chunking parameters with `sha1(...)[:8]` suffixes, with
separate library, legacy and chunk variants; `QDRANT_COLLECTION_EXPLICIT` pins the
name; `_derived_collection_name` (`api/deps.py:137-168`) and `_es_index_name`
(`api/deps.py:1381`) feed it; created collections get their name at
`api/routers/collections.py:1298-1304`. PROPOSAL: Go never derives a name when the
registry row carries one. `registry.Entry.Collection` and `.TextIndex` are read
from the stored spec; derivation is ported only for the settings-derived default
entry, as a pure function with a golden table generated by running the Python
function over about 200 parameter combinations (checked in as JSON, replayed by
both languages' unit tests).

**4.3.2 Tenant filter injection.** FACT: the per-chunk payload key is `tenant_id`
(`tenancy.py`, `OWNER_FIELD`); `readable_tenants` = `[tenant, "public"]` plus
share-owner extras (39-50); `scope_filters` writes `tenant_id` last so a caller
filter cannot override it (78-84); the filter grammar forbids negating
`tenant_id` and rejects reserved payload keys (`stores/filters.py`,
`NEGATION_FORBIDDEN_KEYS`, `PAYLOAD_RESERVED`). Qdrant: `_build_filter`
(`stores/qdrant.py:1028-1080`) maps lists to `MatchAny`, scalars to `MatchValue`,
negations to `must_not`; an empty list matches nothing. Elasticsearch:
`_build_query` (`stores/elasticsearch.py:217-276`) refuses an empty `tenant_id`
and addresses caller keys as `metadata.<key>` with `terms`/`term`. Shared-scope
widening is in `api/scope.py` and does not apply to shared-surface or co-resident
entries; it fails soft. PROPOSAL: `tenancy.Scope` is an opaque type that can only
be built by `tenancy.For(principal, entry, extras)`; `vector.Search` and
`text.Search` take a `Scope` and a validated `filters.Expr`, never a raw map, and
both refuse a zero `Scope`. There is then no code path that reaches a store
without a tenant clause. Property test: for random filter expressions, the
serialized Qdrant and ES bodies always contain the tenant clause at top-level
`must`/`filter`, and are byte-equal to bodies captured from Python for a fixed
corpus of 60 expressions.

**4.3.3 Filter value typing.** FACT: `stores/filters.py:262-368`: scalars are
str, int or bool; lists are homogeneous str or int; floats, null, objects and
nested lists → 400; `KNOWN_INT_FIELDS` (e.g. `year`) must be int;
`test_filter_grammar` (40 items) asserts exact 400 detail text **[d]**.
PROPOSAL: decode with `UseNumber`; a number is an int only when its literal has
no `.`, `e` or `E`; `true`/`false` are bools, never ints (Python checks bool
before int). The error strings are copied verbatim into a table.

**4.3.4 Query and passage roles, extra bodies, output dimension (#1061).** FACT:
`embed_input.py:356-451`: the policy order is normalize → length guard including
the prefix → prepend prefix → send; `body_for(query)` merges
`query_extra_body` over `extra_body`; `finish` truncates to `output_dim` and
re-normalises to unit length. `resolve_policy` (469-514): a collection spec's
fields replace the tenant's as a set; role fields are never inherited by a spec;
`EMBEDDING_API=sidecar` means no extra body. `embed_as` (`embedders.py:302-315`)
selects the role; `OpenAIEmbedder.embed` (90-114) posts `{**extra, model, input}`
and sorts the reply by `index`; `SidecarEmbedder.embed` (46-54) posts `{texts}`.
Registry columns `embedding_query_prefix`, `embedding_passage_prefix`,
`embedding_query_extra_body`, `embedding_output_dim` carry the per-collection
values. PROPOSAL: `embed.Policy` is resolved once per `registry.Entry` at load.
The read path only ever embeds with role `query`; the passage role is ported as
data but has no caller. Truncate-then-renormalise uses float32 arithmetic in the
same order as Python (sum of squares in float64, divide, cast) and is checked
against vectors captured from Python, since a last-bit difference can reorder
near-ties. `_check_embedding_input` (`api/routers/query.py:1097-1130`) runs
before any store call.

**4.3.5 Collection routes.** FACT: `store_routing.py:27,42`:
`QDRANT_COLLECTION_ROUTES` and `ES_COLLECTION_ROUTES` map a PHYSICAL collection
or index name to a base URL; unlisted names use `QDRANT_URL` /
`ELASTICSEARCH_URL`; `_vector_store_for` (`api/deps.py:418-510`) builds a client
per route. PROPOSAL: `vector.Pool` and `text.Pool` hold one `http.Client` per
distinct base URL; lookup is by physical name. The API key sent to a routed store
follows what `_vector_store_for` does (to be read line by line in the port; Q7).

**4.3.6 Vector datatype and search parameters.** FACT: `_search_kwargs`
(`stores/qdrant.py:423-428`) sends only `hnsw_ef`, when set. `search` (633-683)
calls `query_points` with `limit`, `query_filter`, `with_payload=True`. The
float16 datatype and any quantization are properties of the stored collection;
the query vector is sent as JSON floats either way. `backfill_vector_datatype`
(`api/deps.py:519-558`) writes the registry at Python boot. PROPOSAL: Go sends
`POST /collections/{name}/points/query` with `{query, limit, filter,
with_payload: true, params: {hnsw_ef}}`; no `with_vector`; never runs the
backfill; a registry row with an empty `vector_datatype` is read as "unknown" and
reported as Python reports it.

**4.3.7 Point ids.** FACT: `_point_id` (`stores/qdrant.py:1008-1011`) =
`uuid5(NAMESPACE_URL, f"{tenant}:{chunk_id}")`; `get_chunks` computes one id per
(chunk id, readable tenant) and re-checks the payload's tenant.
`_es_id` at `stores/elasticsearch.py:194`. PROPOSAL: `uuid.NewSHA1(uuid.NameSpaceURL, ...)`
with a 20-row golden test.

**4.3.8 Fusion, shaping, rerank.** FACT (`retrieval/retriever.py`,
`scoring/scorers.py`):
- depth per leg = `top_k × RETRIEVAL_CANDIDATE_MULTIPLIER`; when a reranker is
  active the pool is `max(top_k, RERANK_CANDIDATES)` (161-212);
- RRF is always applied, even to one list: `score += 1/(k + rank + 1)`, rank from
  0, key `(collection, chunk_id)`, the chunk object from the last list that
  contains the key wins, sort is stable descending so ties keep first-insertion
  order (`RRFScorer.fuse`, 61-87);
- `retrieval_mode` `vector` or `bm25` drops the other leg but still fuses;
- shaping: `_demote_boilerplate`, `_cap_per_doc` (214-278);
- multi-collection (up to 5): one retriever per collection, results stamped with
  `_rs_collection` (`STAMP_KEY`, 520), merged (549-746);
- rerank: `rerank_passage` builds the passage, optionally with the symbol
  glossary (26-40); sidecar `POST /rerank {query, documents, top_k}` (204-238);
  vLLM `POST {base}/v1/rerank` with `X-Model-Router-Fallback: off` and
  `truncate_prompt_tokens: -1`, sorted by `(-score, index)` (586-662);
  `ChainReranker` with a breaker (1030-1080); on failure `_maybe_rerank` returns
  the fused order and adds `degraded: [{component: "rerank", reason}]`
  (`api/routers/query.py:486-606`); `rerank_required: true` turns that into 503
  `rerank_unavailable` after `score_strict` retries (609-644, scorers 748-806);
- context expansion follows prev/next links (769-843); `_source_metadata`
  (`api/routers/query.py:881-898`) adds `start_char`/`end_char` only when
  `end > start` and removes the stamp key.

PROPOSAL: `retrieval.Fuse` is a direct port with an explicit insertion-ordered
map (slice of keys plus map to index) and `sort.SliceStable`. RRF scores are
computed in float64 in the same summation order (vector list first, then text,
then graph) so equal inputs give bit-equal scores. Golden tests replay 30 captured
(lists → fused) cases from Python.

**4.3.9 Graph leg.** FACT: the retriever has a graph leg (`graph_context`,
415-506) and the live fleet runs `GRAPH_BACKEND=disabled` on at least asm-next
(operations note, not code). PROPOSAL: phase 1 implements `disabled` and refuses
to start on `neo4j` with a message naming the setting; `memory` is accepted only
with `REQUIRE_DURABLE_BACKENDS=false` and behaves as disabled. Confirm no tenant
that must switch uses Neo4j for retrieval (Q8).

**4.3.10 Lifecycle gate and its cache.** FACT (`api/lifecycle.py`): states
`active, archiving, dormant, restoring, lost`; the state lookup is cached per
collection for `COLLECTION_STATE_CACHE_SECONDS` (5.0), misses included (146,
159-168); `enforce` (191-257) calls `tracker.touch`, then: `lost` → 409;
`restoring` → 503 + `Retry-After: COLLECTION_RESTORE_RETRY_AFTER`; `dormant` →
compare-and-set to `restoring` as the caller and submit a GoWe restore, or, with
no restorer configured, 503 "its stores were evicted and this server has no
restore workflow configured"; `archiving` and `active` pass. Touches are flushed
to `last_accessed_at` every `COLLECTION_ACCESS_FLUSH_SECONDS` (60)
(`collection_store.py:635` region **[d]**). PROPOSAL: port the cache and the
state table exactly. For `dormant`, phase 1 returns the "no restore workflow
configured" 503 and does not write: restore submission is a write path with GoWe
credentials and belongs to a later phase. This is a visible behaviour difference
on tenants with eviction enabled and is listed as risk R4. The touch flush IS
ported (one `UPDATE collections SET last_accessed_at=? WHERE id=?` batch per
interval), because without it Python's eviction would see Go-served collections
as idle.

**4.3.11 Default collection and confinement.** FACT:
`api/default_collection.py:100-160` (`visible_entries`, `pick_default`,
`resolve_default_entry`; 404 "no collection is accessible to this caller");
`TENANT_COLLECTIONS` allowlist and `confined_collection_name`
(`api/collections.py:233-320`); `collection` and `collections` are mutually
exclusive, at most 5 unique (`api/routers/query.py:239-317`). PROPOSAL: ported in
`authz` with `registry`; the order of checks in `_resolve_entry` (943-994) is
preserved statement by statement, because the 404-versus-403-versus-400 outcome
depends on it.

The collection set comes before the ACL on every route that takes a collection
id, management routes included. FACT: `api/access.py` holds the one gate
(`check_collection_set`) and the one resolver of the owner-gated routes
(`resolve_managed`: restore, graph extraction, delete, list/create/revoke share,
owner transfer), in the order pointer-name refusal → collection set (the
unknown-collection 404) → registry → `owner` decision; a listed tenant also
creates only ids in its set (403), and `POST /v1/collections` words a taken id by
`can_read` (set ∩ ACL). The rule follows the tenant, whatever role its key
carries. PROPOSAL: Go serves the read path only today, and its authorizer already
takes the confinement into every decision (`authz/restriction.go`, `permitted`);
when Go grows management or create routes they use the same resolver order, so
ownership intersects the set and never widens it.

**4.3.12 The registry is not refreshed in Python.** FACT:
`_build_collection_registry` (`api/deps.py:1136-1334`) builds the in-process
registry once at startup; a collection created through one process is known to
that process because the create handler updates its own registry; there is no
cross-process refresh. At boot Python also runs `build_collection_entry`
(`api/deps.py:561-623`), which calls `ensure_collection` / `ensure_index`.
PROPOSAL: Go never creates or alters a store object. `registry.Store` reloads
when a cheap change token moves (SQLite `PRAGMA data_version`; Postgres
`max(updated_at), count(*)`; JSON file mtime+size), checked at most every
`REGISTRY_RELOAD_SECONDS` (default 5) and once immediately on an unknown id
before answering 404. This is required for the split-front arrangement in 6.1,
where Python creates and Go reads. **Corrected by the registry freshness fix
(4.4 point 2):** the token is checked on every use of the registry, not every
`REGISTRY_RELOAD_SECONDS`, and it is file metadata under a settle rule plus
the wal-index header, not `PRAGMA data_version`; the interval is now only the backstop re-read.

### 4.4 Persistence: schemas and concurrent access

FACTS (all **[d]** except the pragma lines, which were re-read):

- No store carries a schema version. Every Python store runs
  `CREATE TABLE IF NOT EXISTS` plus additive `ALTER TABLE ... ADD COLUMN` on open.
- `collections` (`collection_store.py:1396-1434`): `id, label, collection,
  text_index, embedding_*, chunk_*, spec_hash, created_at, updated_at, owner,
  max_chunks, vector_datatype, embedding_query_prefix, embedding_passage_prefix,
  embedding_query_extra_body, embedding_output_dim, state, state_reason,
  state_changed_at, versions, archive_pending, last_accessed_at,
  graph_archived_versions`; listing order `ORDER BY created_at, id` (1522);
  migrations 1537-1553; SQLite `busy_timeout=5000` and `journal_mode=WAL`
  (1660-1661); `BEGIN IMMEDIATE` for create and begin-restore; Postgres advisory
  lock `0x7261675F636F6C6C`; DSN has `+asyncpg` stripped (1907-1911).
- JSON backend: a list of specs in `COLLECTIONS_FILE`, lifecycle state in
  `{COLLECTIONS_FILE}.lifecycle.json`, written by temp file + `os.replace`, with
  `flock(LOCK_EX)` on `{path}.lock` taken by readers as well; re-read on every
  call.
- `shares` (`acl_store.py:139-177`, whose comment declares the DDL a contract for
  a Go client): `revoked_at = ''` means active; `owner_of` 754, `owners_of` 763,
  `shares_for` 779, `grants_for_subject` 789, overridden with the
  group-membership join in `group_store.py:764-779`.
- `groups`, `group_members` (`group_store.py:148-186`); the `public` group row is
  seeded on open.
- `users` (`user_store.py:784-805`; `disabled` quirk at 965; `enabled` 213,
  `is_service` 227). One `GroupStore` object serves users, shares and groups from
  one file or pool (`api/deps.py:2841-2857`). SQLite: WAL at 993, no explicit
  busy timeout (Python's sqlite3 default of 5 s applies).
- `jobs`, `job_items` (`jobstore.py:137-181`): `updated_at` has second precision;
  `get` with `_apply_tenant_scope` (221-256); `list_jobs` `ORDER BY rowid DESC`
  (591-601) on SQLite and `ORDER BY ctid DESC` (835-848) on Postgres; Postgres
  uses `POSTGRES_DSN`. `SqliteJobStore.fail_interrupted` (609-618) marks every
  non-terminal job failed at Python boot.
- Models registry: a JSON file written non-atomically
  (`api/model_registry.py:180-185`).
- Python boot writes: DDL and migrations, `public` group seed, `seed_from_json`,
  `archive_pending` flags, `fail_interrupted`, `backfill_vector_datatype`,
  `backfill_collection_owners` (`api/access.py:416-545`).
- Python read-path writes: `upsert_seen` (bearer callers, debounced 300 s), the
  `last_accessed_at` flush, the dormant → restoring transition.

PROPOSAL: Go opens everything read-mostly and is never the schema owner.

1. No DDL, ever. On open, Go runs `PRAGMA table_info(<table>)` (or queries
   `information_schema.columns`) and checks that every column it selects exists.
   A missing column is a startup failure naming the column and the Python version
   that adds it. Extra columns are ignored: every query lists its columns; there
   is no `SELECT *`.
2. SQLite DSN: `file:<path>?_pragma=busy_timeout(10000)&_pragma=query_only(1)`
   for the read pool (several connections), plus a single-connection write handle
   without `query_only` and with `_txlock=immediate` for the two phase-1 writes.
   Go does not set `journal_mode`: it accepts the mode the file has (Python set
   WAL) and logs it. Never `immutable=1` on a live file
   (`internal/ctl/drivers/sqlite.go` uses it for backup copies only).

   **Corrected by step P6 (review of #1093):** stores Go only reads (the
   collection registry) are opened with `mode=ro` in addition to `query_only`,
   one open per refresh, no pooled connection. Measured: without `mode=ro`,
   closing Go's last connection checkpoints the WAL into the database file and
   deletes the `-wal` (`query_only` does not prevent it), and a held connection
   keeps reading the old file after a restore renames a new one into place.
   With `mode=ro` the reader still sees WAL-pending rows and leaves the database
   and `-wal` byte-identical; it may create `-shm` (and an empty `-wal`). A
   restore must remove stale `-wal`/`-shm` files before placing a new database.

   **Corrected by the registry freshness fix.** Found with reads on Go and
   writes on Python over one state: the registry snapshot was up to
   `REGISTRY_RELOAD_SECONDS` old (a collection just created was missing from
   `GET /v1/collections`, a purged one still listed), and the refresh on an
   unknown id was limited by a process-wide 1 s gap, so any unknown-id request
   in the last second made a just-created collection answer 404. The rules
   above stand unchanged (`mode=ro`, `query_only`, one open per refresh, no
   held connection, nothing written); what is added is a change check in
   front of every use of the registry (`tenantapi/registry`, `token.go`):

   - **Guarantee.** Every `Store.Snapshot` and `Store.Lookup` observes every
     registry write that committed before the call (read-your-writes across
     the two processes), and reads nothing when nothing was written. Everything
     derived from the registry goes through those two calls or is keyed on the
     `*Snapshot` they return (a new pointer exactly when the content changed):
     the authorization view and default-collection resolution, the per-entry
     embedder cache (fingerprint: the whole `embed.Policy` the embedder was
     built from; store handles are built per request and never kept), and the
     lifecycle gate, which no longer caches (`COLLECTION_STATE_CACHE_SECONDS`
     is not applied by Go: its lookup is the snapshot behind the token check, so
     a time-based cache could only serve a collection Python just marked
     dormant, restoring or lost, or refuse one it just restored).
   - **The token** is sampled BEFORE the read it is published with. For
     SQLite it records: presence, inode, size, mtime and ctime of the database
     file and of the `-wal`; the 32-byte `-wal` header (salts, checkpoint
     sequence); and the **wal-index header**: the inode of the `-shm` and the
     first of the two 48-byte header copies at its start (`iChange`,
     `mxFrame`, page count, running frame checksum, salts). For the JSON
     backend: the registry file and its lifecycle sidecar. An empty `-wal`
     counts as absent (connections create and remove it without any commit).
     `PRAGMA data_version` is not usable: it needs a held connection.
   - **Why the wal-index header (review finding F1).** The first version of
     this fix recorded file metadata only and missed commits with a slow
     fsync. A WAL commit writes its frames to the `-wal` (size and mtime move
     there), fsyncs the `-wal` (the Python stores run with `synchronous=FULL`),
     and only then writes the wal-index header, which is what makes the commit
     visible to readers. A refresh that fell inside that fsync read the OLD
     content and published it under the NEW file metadata; once those were
     100 ms old the token was trusted and the commit was not seen until the
     next write or the periodic reload. Measured by the reviewer with the
     Python writer's fsync delayed under `strace`: 99 of 100 commits missed at
     85 ms, 100 of 100 at 115 and 200 ms. The header is what a reader's view
     is computed from, so it is now part of the token, and the guarantee no
     longer depends on how long anything takes.
   - **The argument.** Let T be a published settled token sampled from time
     *a*, L the read after it, T' an equal later sample. (1) No `write()`
     reached the database file or the `-wal` between *a* and T': a write
     stamps its file with the current time, which either makes T unsettled or
     is later than everything T recorded (this is the settle rule, below; it
     is the only step that reads a clock, and it concerns timestamp
     granularity, not durations). (2) A reader's view is a function of the
     bytes of those two files and of the wal-index header, so with constant
     files it moves only with the header. (3) With constant files the header
     can move in two ways only: the one commit whose frames were all written
     before *a* completes (`mxFrame` rises, `iChange` + 1), or the first
     connection to open recovers it (`mxFrame` = last valid commit frame,
     `iChange` = 0); every other change (a new commit, a WAL restart, a
     checkpoint) writes a file. `mxFrame` never decreases under those two, so
     the header cannot leave T's value and come back to it with a different
     view in between: L, T and T' saw the same registry.
   - **The settle rule (kept; needed for step 1).** Timestamps advance with
     the kernel tick (1 to 10 ms). Two commits inside one tick by a connection
     per commit (which is how the Python stores work: every commit is
     checkpointed and the `-wal` and `-shm` are removed again) can leave the
     database file's inode, size and both timestamps identical: measured on
     tmpfs, 1,511 of 3,000 back-to-back commits. So a token is trusted as
     proof of "unchanged" only when it is *settled*: every timestamp in it is
     at least 100 ms older than the moment it was sampled (2.5 s when the file
     system stores whole seconds). For 100 ms after a write every request
     refreshes (single flight: one refresh at a time, and a caller never
     shares a refresh that was already running when it arrived), and once more
     after that. The margin covers clock granularity only; it is no longer
     what covers a commit in progress.
   - **States that are refreshed on every call** (the token is marked "in
     flux" and never trusted): the two header copies differ (a writer is
     between its two stores); the header is not initialised or the `-shm` is
     shorter than a header (the first connection truncates it before
     recovery); the `-shm` or `-wal` changed under the sample; a non-empty
     `-wal` without a `-shm` (a writer in `locking_mode=EXCLUSIVE` keeps its
     wal-index in heap memory where no other process can see it; no Python
     store sets that mode; it is also the instant between the two unlinks of a
     last close); and any token not yet settled.
   - **Other journal modes.** No `-shm` and no (or an empty) `-wal` means no
     connection has the database open in WAL mode, or the database is in a
     rollback journal mode; the database file's record decides. That is
     correct for rollback modes without further signal: the writer holds the
     exclusive file lock from its first write to the database file until the
     journal is gone, so a reader cannot read between "file written" and
     "commit visible" (it waits on `busy_timeout` or fails). Tested with
     `journal_mode=DELETE`, also under delayed fsync.
   - **The reader's own traces.** A `mode=ro` connection still creates the
     `-shm` (and an empty `-wal`) when it is the first to open, truncates and
     rebuilds it, and writes read marks behind the header. None of that is in
     the token: no size or timestamp of the `-shm` is recorded, the read marks
     lie after the 96 bytes read, and recovering an unchanged `-wal` writes
     the same header every time. After a write the reader refreshes at most
     twice more (the `-shm` appeared; its own recovery reset `iChange`) and
     then not at all: 0 refreshes in 10,000 calls in every file state tested.
   - **What it does not cover.** Timestamps must come from the clock this
     process reads: a local file system. A network file system that caches
     attributes voids step 1 (WAL mode does not work there either); a backward
     clock step larger than the margin reduces it to "missed only if the
     commit lands on the recorded nanosecond". Reading the header with `pread`
     needs a file system whose `read()` sees what another process stored
     through a shared mapping (ext4, xfs, tmpfs: every local Linux file
     system). Removing the `-shm` of a database a process still has open hides
     that process's commits from the token (and corrupts the database for
     SQLite itself). The periodic reload stays as the backstop: every
     `REGISTRY_RELOAD_SECONDS` the registry is read whatever the token says.
   - **Why this is not the pre-check that step P6 removed, and what is
     opened.** That check stat-ed the sidecars to decide WHETHER TO OPEN, and
     raced with Python creating and deleting them. The token never decides
     that: a wrong "changed" costs one refresh and the open is still its own
     test. The `-wal` (32 bytes) and the `-shm` (96 bytes) are each read with
     one `pread` through a read-only descriptor: never mapped, never locked,
     never written. Both descriptors are KEPT between samples, each for as
     long as its path names its inode, so an unchanged check is three `stat`
     and one or two `pread` and opens and closes nothing (four `stat` when
     the path is a symbolic link to the database file; see "Which file" under
     the descriptor rule). The database file is never opened for the token. The wal-index header is used only if SQLite
     itself would use it (`walIndexTryHdr`): both copies equal, `isInit` set,
     and `aCksum` correct (computed over native 32-bit words: the wal-index is
     the writer's in-memory struct; `bigEndCksum` describes the `-wal` file's
     checksums, not this one). Anything else is "in flux".
   - **The descriptor rule (second review, F1/F2).** POSIX record locks
     belong to the PROCESS, per file: when a process closes ANY descriptor of
     a file, the kernel drops every lock that process holds on that file,
     whichever descriptor took it. SQLite (the Go driver too, even with
     `mode=ro`) keeps such locks on the database file and on the `-shm` for as
     long as a connection is open (measured by a second process asking the
     kernel with `F_GETLK`, and with strace: the database and the `-shm`,
     never the `-wal`): the read mark that pins a
     reader's snapshot, the write lock of the lifecycle writer's
     `BEGIN IMMEDIATE`. The first version closed replaced `-shm` descriptors
     at the start of a refresh, serialised only with the registry reader;
     concurrent samplers had put duplicates of the LIVE inode on that list,
     and closing them released the write lock of the touch writer in the same
     process (a Python writer committed inside Go's transaction in 9 of 12
     runs, Go's commit failed with `SQLITE_PROTOCOL`). The rule is now
     process-wide and enforced in one place, `tenantapi/sqliteread/gate.go`:
     **a raw descriptor of a file of a database's family (database, `-wal`,
     `-shm`, `-journal`) is closed only while no SQLite connection of this
     process is open on that database and no read on the descriptor is in
     flight.**
     - Every SQLite connection of the tenant API (registry reader, ACL
       reader, job store reader, lifecycle touch writer) is opened with
       `sqliteread.OpenDB`, whose connector counts every DRIVER connection
       from before the driver opens it until the driver's own `Close` of it
       has returned. (`(*sql.DB).Close` does not wait for a connection that
       is checked out or is being discarded after a cancelled context, so the
       count does not follow the `*sql.DB`: third review, informational.) A
       test fails the build of any other `sql.Open` in `internal/tenantapi`
       or `cmd/ragstack-api`.
     - **Which file (third review, findings 1 and 2).** A path is a name;
       what it reaches changes while the process runs (a symbolic link
       re-pointed, a directory swapped, the file replaced by rename). The
       first version keyed the gate by the path string, resolved once per
       reader: after a directory link was re-pointed, connections were
       counted for the new target while the token sampler's descriptors of
       the new `-shm` were filed under the old one and closed under an open
       write transaction (Python committed inside Go's in 20 of 20 runs).
       And the token looked for `<link>-wal` beside a symbolic link to the
       database FILE, where SQLite puts it beside the link's target (50 of
       50 commits missed until the periodic reload). Now nothing is keyed by
       the configured path and no identity is kept from an earlier look.
       Every connection and every raw descriptor is identified when it is
       opened, by BOTH the canonical name (every link resolved; the string
       SQLite derives `-wal`/`-shm` from) and the (device, inode) of the
       database file that name reaches; a raw descriptor is closed only
       while no connection is counted under EITHER of its two keys. The name
       covers what the inode cannot (a connection opens its `-shm` lazily,
       by name, possibly after the file was replaced; a file replaced and
       put back between two looks); the inode covers what the name cannot
       (hard links, a directory renamed under an open connection).
       - The driver opens by path, so "resolve, then open" could reach
         another file. The connector counts the connection under (name N,
         inode D) BEFORE the driver opens, then asks SQLite which name it
         settled on (`PRAGMA database_list`) and resolves again; only a
         connection whose SQLite name is N, with the path still resolving
         to (N, D), is handed out. Any other is closed unused and the step
         repeated (4 tries, then an error for that read or flush). The
         driver's open and that pragma take no lock and open no sidecar
         (tested), so a discarded connection had nothing to lose.
       - A raw descriptor is opened with `openat2(RESOLVE_NO_SYMLINKS)`
         through the canonical name: it is of the file SQLite's own string
         reaches, or it is not opened (a kernel without `openat2`: a plain
         open, the family resolved again after it, and a descriptor whose
         family did not hold still waits for a moment without ANY
         connection in the process).
       - The token resolves the path for every sample. Resolving in full
         costs an `lstat` per path component, so the last resolution is
         kept as a hint and used only after the sample has proved it without
         resolving: the path's final component is the regular file with the
         hinted inode (one `lstat`, which is the token's database record;
         the sidecars are then sampled beside the CONFIGURED path, the same
         directory walk), or, for a link to the file, the path and the
         hinted name reach one inode that has one hard link (two `stat`).
         Otherwise it resolves in full in the same sample. The canonical
         name is part of the token.
       - What an operator sees. A link that never changes works, for the
         file or any directory. A link re-pointed at another database (a
         restore by link swap): the next request reads and serves the NEW
         database; descriptors of the old one are closed when the last
         connection on the old one has gone; nothing is logged beyond the
         usual `collection registry reloaded`. A link that reaches nothing:
         503 (`changed and could not be re-read ... does not exist`) until it
         reaches a database again, then service resumes without a restart.
       - Not covered: one `-wal`/`-shm` inode reachable under two canonical
         names whose database files are different inodes (a hard-linked
         sidecar; a directory renamed under an open connection AND the
         database replaced before the descriptor is opened). SQLite itself
         does not survive those layouts. Nor a directory exchanged with a
         symbolic link and back during SQLite's own open: under a deliberate
         exchange loop a large share of connections were counted under a
         different inode than the one they reached. Not expected in
         operation.
     - A raw descriptor exists only as a `sqliteread.Raw`, which has no
       `Close`. `sqliteread.Retire` closes it at once when no connection is
       counted under its keys; otherwise it waits in a list that the release
       of a connection closes. Nothing waits for a connection.
     - The single `close(2)` runs under the gate's mutex (no connection can
       be counted in) and the exclusive side of the lock every `pread` holds shared,
       on plain descriptor numbers (an `os.File` would postpone the real close
       to the end of a read in flight, a moment nothing controls).
     - The token sampler never makes a second descriptor of an inode it holds
       (replacement under a mutex, with a second look), and hands over every
       descriptor it no longer wants, those of replaced, unlinked inodes
       included. Locks are per inode, so closing a descriptor of the old inode
       cannot drop a lock on the new one (tested), but a connection of this
       process may still have the old inode open: one rule, no cases. The
       `-wal` is held the same way although the driver takes no lock on it.
     - Bound: while 16 descriptors of a database wait (`sqliteread.MaxRetired`:
       a connection open without a break while the sidecars were replaced
       that often) no new one is opened and the token is "in flux", i.e. the
       registry is read on every call, until a connection-free moment drains
       the list. A kept descriptor given up WITHOUT a replacement being opened
       (its file is gone, the reader is closed) still joins the list, so the
       list can pass 16 by the descriptors the samplers kept: a sampler keeps
       at most two (the `-wal` and the `-shm`), so with one sampler at most 18
       wait and at most 18 are open, waiting and kept together (a review run
       saw 17 waiting). That state is in
       `registry.Store.Stats()` (`GateFull`, `GateFullSamples`, `GateConns`,
       `GateRetired`, `GateOpen`, `GateDeferred`) and is logged at WARN when
       it is entered (`change check degraded`, with the counts; at most once
       a minute, episodes in between counted) and when a logged episode ends
       (`change check back to normal`, with its duration and sample count)
       (third review, finding 3).
     - Tested: the reviewer's reproduction with the real touch writer and
       with a plain in-process writer (40 runs each, 0 intrusions; with the
       gate disabled 24 of 24 runs intrude); a run of 200,000 snapshots by 64
       goroutines with refreshers, a reader reopened in a loop, the touch
       writer and a Python writer cycling connection-per-commit, `RESTART` and
       `TRUNCATE` checkpoints, in which no raw close happened with a
       connection counted, nor (read from `/proc/self/fd`) with any other
       descriptor of a registry file open in the process.
       Third review: the link-swap sequence (directory link and file link,
       40 runs each, 0 intrusions, 0 failed commits; the same sequence with a
       plain open and close in place of the gate: every run intrudes); a
       registry behind a link to the file and behind a link to its directory
       (300 commits each, 0 missed by the next call, then 0 refreshes in
       10,000 calls; link re-pointed: the next call serves the new database);
       64 samplers under a Python connection-per-commit writer with a Go
       `BEGIN IMMEDIATE` (40 runs, 0 intrusions; and 400 runs under `-race`
       in which a second process asking the kernel with `F_GETLK` found the
       Go connection's write lock and DMS lock on the `-shm` held before and
       after every time); 100,000 reads in long read transactions against a
       `TRUNCATE` checkpoint loop (0 torn or moved snapshots); 300 restores
       by rename (0 missed); hard-link, relative, `./` and link spellings of
       one database are one family (`sqliteread/identity_test.go`,
       `registry/identity_test.go`).
   - **Failure (review finding F2).** A refresh that fails leaves the last
     good snapshot published. What is served from it:
     1. The check of this call found the registry **changed** (the token was
        sampled and is not the snapshot's, or the files are in flux) and the
        refresh failed: 503 at once, for every collection id, hit or miss,
        and for listings (`StaleError.Outdated`). No authorization or routing
        decision rests on a snapshot Go knows to be outdated. The first
        version served hits from it for the whole staleness bound; the
        reviewer purged a collection, replaced the file by junk, and was
        served the purged collection for 29.7 s.
     2. The refresh failed and nothing says the registry changed (the token
        could not be sampled at all, or equals the snapshot's): the snapshot
        is served until the last successful check is older than the staleness
        bound (30 s or six reload intervals), then 503; with the periodic
        reload off there is no bound and it is 503 at once.
     3. In case 2 an id the snapshot lacks is 503 at once all the same,
        never 404.
     `Store.Snapshot` (listings) and `Store.Lookup` apply the same rule. The
     next call after the file is repaired is served. A failing registry is
     re-read at most every 250 ms while its token does not move, and an
     unknown id costs no read while the token is unchanged, so callers cannot
     make the process read.
   - **One unservable row.** A registry row whose clients cannot be built
     (its embedding endpoint is refused by `MODEL_URL_ALLOWLIST`) answers 503
     on reads of that collection only. It stays in `GET /v1/collections` for
     the callers who may see it, described from its row as the Python API
     describes it (the listing reaches no embedder and reports no endpoint); a
     store handle that cannot be built gives a null count, as a failed count
     does. Start-up still refuses on tenant-wide misconfiguration.
   - **Measured** (tmpfs, 1,000-entry registry, `registry` package tests and
     benchmarks): an unchanged check is 4 system calls (3 `stat`, 1 `pread`;
     7 while the `-wal` holds frames), about 13 µs (8 µs with the 2 `stat`
     calls of the first version); a refresh about 23 ms (rows whose values did
     not change are not decoded again); a Python writer committing 50 times a
     second was not slowed by 32 Go readers asking back to back and never
     failed. The slow-fsync reproduction, the Python writer under `strace` with
     every fsync delayed (`TestSlowFsyncCommits`; `TestInFlightCommitIsNotMissed`
     is the same sequence as file states, without `strace`): delays of 85,
     115, 200 and 1,000 ms, 300 commits each, with a held writer connection,
     with a connection per commit, and in `journal_mode=DELETE`: 0 commits
     missed in all twelve runs (the first version: 30 of 30 with a held
     connection at 115 ms). Without delay, 2,500 commits each followed by 32
     concurrent lookups, in both WAL modes: 0 wrong.
   - The ACL reader and the job reader hold no cache (one read-only open per
     call), so a grant, a revocation or a job is seen by the next request;
     tested with the Python stores as the writer. Their reads run detached
     from the request, as a registry refresh does (`sqliteread.Detached`:
     bounded by the request's deadline and 30 s): a cancelled request returns
     at once and its read finishes in the background. On the request's own
     context a read cancelled mid-statement could leave the connection's files,
     and their locks, open after its close (2,000 such ACL reads left 321
     descriptors open; detached, 0).
3. Who writes, in phase 1:

   | Table | Python | Go phase 1 |
   |---|---|---|
   | `collections` | create, update, lifecycle, backfills, access flush | access flush only (`last_accessed_at`) |
   | `shares`, `groups`, `group_members` | all | none |
   | `users` | upsert_seen, roles, service accounts | `upsert_seen` for bearer callers, same debounce |
   | `jobs`, `job_items` | all | none; in particular never `fail_interrupted` |
   | JSON registry and sidecar | all | none; a dormant collection is reported, not transitioned |
   | models registry file | admin writes | none; a torn read (non-atomic writer) is retried once, then served from the last good parse |

   Both Go writes are single-statement, idempotent, last-writer-wins updates of a
   timestamp, so interleaving with Python's identical statements is harmless.
   `upsert_seen` must use the same INSERT-or-UPDATE statement Python uses so it
   never clobbers `role` or `disabled`; this statement is ported under the
   authorization review (step P9).

   **Corrected by step P11 (`tenantapi/lifecycle`).** What was built differs
   from the text above and from 4.3.10 in these points:

   **Before any tenant serves reads from Go (review of #1100).** Eviction
   archives the least recently used collections and only sees reads the Python
   API recorded, so a collection read only through Go looks idle. All of the
   following must hold first:

   1. `GO_REGISTRY_TOUCH_ENABLED=true`, set in the process environment (never
      in an env file Python reads: Python refuses an unknown key there), with
      the SQLite registry backend; or eviction is off for that tenant.
   2. A short Go flush interval (about one flush per second cost Python at
      most 36 ms per write in the review; back-to-back flushes starved it), or
      a way for Python's eviction to flush Go's touches first.
   3. The lifecycle gate runs on every Go read route, after authorization.
   4. Flush failures are exported as a metric and alerted on.
   5. Shutdown drain is at least the busy timeout (10 s) plus one flush.
   6. Reads of dormant collections are routed to Python: Go cannot restore.

   Known limit of the write guard: it compares stamps as text and only trusts
   values in Python's `isoformat()` shape. A hand-edited value in another shape
   can be overwritten by an older instant, and a malformed value that still
   matches the shape is never updated. The Python API itself writes only the
   expected shape.

   - The access flush is OFF by default. It runs only with the Go-only
     setting `GO_REGISTRY_TOUCH_ENABLED=true` and
     `COLLECTION_STORE_BACKEND=sqlite`; otherwise touches are counted in memory
     and no file is written. An operator turns it on per tenant once Go serves
     that tenant's reads; leaving it off there makes Go-served collections look
     idle to Python's eviction.
   - There is no held write handle. Each flush opens
     `file:<path>?mode=rw&_txlock=immediate&_pragma=busy_timeout(10000)`, runs
     one transaction and closes, so a restored file is followed. Closing a
     read-write connection may checkpoint the WAL into the database, as every
     Python store connection does; that is accepted for this writer only.
   - The statement is not "last-writer-wins". Python's is
     `UPDATE collections SET last_accessed_at = ? WHERE id IN (...)`
     (`collection_store.py` `_touch_sync`), unconditional. Go's is, per id,
     `UPDATE collections SET last_accessed_at = ? WHERE id = ? AND
     COALESCE(state, '') NOT IN ('dormant', 'restoring', 'lost') AND NOT
     (COALESCE(last_accessed_at, '') GLOB '<isoformat shape>' AND
     last_accessed_at >= ?)`: it never lowers a stamp and never stamps a row
     that has left the touchable states, so a Python write made between Go's
     gate decision and Go's flush always wins. The value is the time of the
     last request served, not the flush time.
   - A flush is skipped (touches kept, bounded, one warning) when the file is
     missing, foreign-owned, not writable, not in WAL mode, not the shape the
     registry reader accepts, carries a trigger, or stays locked for the 10 s
     busy timeout. The driver does not interrupt a busy wait on context
     cancellation, so shutdown can take up to those 10 s.
   - FACT found while porting: no Go code reads `last_accessed_at`
     (`internal/ctl` does not mention it). The only readers are Python's
     eviction policy (`ops/evict.py` `parse_stamp`, `lru_stamp`) and the
     eviction API response. Python flushes its own tracker before it plans an
     eviction (`api/eviction.py`); it cannot flush Go's, so in a split-front
     tenant a collection Go served within the last flush interval can still be
     chosen as the LRU victim. Shortening `COLLECTION_ACCESS_FLUSH_SECONDS` on
     the Go side narrows that window; closing it needs an API between the two.
   - The gate never writes: besides not starting a restore (R4), it does not
     run Python's watchdog reset of an orphaned `restoring` row
     (`api/lifecycle.py:220-231`) and keeps answering the `restoring` 503.
4. Why concurrent access is safe. SQLite in WAL mode gives readers a consistent
   snapshot while one writer appends; writers serialise on the file lock and wait
   up to the busy timeout (5 s Python, 10 s Go). Go's read transactions are
   single statements, so they hold no snapshot open and do not block
   checkpoints. Postgres needs no special handling: each tenant has its own
   database and unqualified table names; Go uses a small pool (4) and plain
   `SELECT`s. For the JSON backend Go takes `flock(LOCK_SH)` on `{path}.lock`
   around a read. FACT: Python readers take `LOCK_EX`; a shared lock is compatible
   with that protocol (it excludes writers) and lets Go readers run in parallel.
5. The hazard that is not SQLite's fault: WAL needs the `-wal` and `-shm` files
   writable by every process that opens the database, and the directory writable
   to create them. A Go API under a different OS account than the Python API
   would fail on open, or worse leave a `-shm` the other cannot write. FACT: ctl
   already documents this for its own cross-account reads
   (`internal/ctl/api/serve.go:359-392`, `doctor.go:729-793` **[d]**). Rule: the
   Go API runs as the same account as the tenant's Python API (svcbvbrc on the
   fleet), and startup checks the three files' ownership and mode before opening.
6. "Another tenant" is not a concurrency case: each tenant has its own registry,
   ACL and job files or database. Shared between tenants are only Qdrant and
   Elasticsearch collections reached through routes, where Go issues reads only.
7. Comparison runs put a Go API and a Python API on the same tenant's files at
   once. Safe under points 2-5, with one caveat: starting a Python API runs its
   boot writes, including `fail_interrupted`. A comparison run therefore attaches
   Go beside the tenant's ALREADY RUNNING Python API and never starts a second
   Python process on the tenant's files.

## 5. New behaviour relative to Python

### 5.1 Concurrent legs and one deadline

FACT: `HybridRetriever.retrieve` runs embed → vector → text → graph sequentially
(`retrieval/retriever.py:161-212`); only the multi-collection fan-out uses
`asyncio.gather`. There is no overall request deadline; each client has its own
timeout (`QDRANT_TIMEOUT` 30 s, `ELASTICSEARCH_TIMEOUT`, `RERANKER_TIMEOUT` 30 s,
embedder client defaults).

PROPOSAL: per collection, start the text leg immediately and the embed → vector
chain in parallel with it (the vector leg depends on the embedding; the text leg
does not). Collections fan out concurrently as today. For multi-collection
requests whose collections share an embedding policy, embed once. Every outbound
call takes the request `context.Context`, which carries one deadline:
`REQUEST_DEADLINE_SECONDS` (proposed default 60 for retrieve; for query the LLM
call gets the remainder). Per-client timeouts stay as upper bounds on single
calls. Stage timers (`obs`) record each leg's own duration and the summary line
gains nothing new: with concurrent legs `self_ms = wall - sum(stages)` is no
longer meaningful, so Go logs `self_ms` as wall minus the union of stage
intervals and the baseline method (6.4) compares `wall_ms` and per-stage sums,
not `self_ms`. Deadline expiry before any result → 503 with `Retry-After: 5`,
`reason: "timeout"`, in the existing three-field shape.

### 5.2 A leg that fails or times out

FACT: today any store-leg failure raises `StoreUnavailable` and the request is a
503 with `reason` in `timeout|unreachable|error` (`stores/errors.py`,
`api/main.py:74-116`). The contract's `degraded` list exists on Query and
Retrieve responses, is omitted when empty, and its `component` enum is closed:
`rerank, generation, rewrite, graph, context, embedding`
(`contracts/openapi.yaml:4227-4261`, `contracts/schemas/degraded_entry.json`).
There is no `vector` or `text` value, so partial store results cannot be signalled
within the contract as it stands.

PROPOSAL, minimal and additive:

1. Contract change (its own PR, P21): add `vector` and `text` to the
   `DegradedComponent` enum in `contracts/openapi.yaml`, in
   `contracts/schemas/degraded_entry.json`, and in the Python `Literal`, with
   prose: "the named retrieval leg did not answer within the deadline or was
   unavailable; `sources` come from the remaining leg". `reason` reuses
   `timeout|unreachable|error`. Python never emits the new values; adding them
   keeps its responses valid. Clients that switch on the enum see a new value
   only when the tenant opts in.
2. Behaviour behind `QUERY_PARTIAL_LEGS` (default `false`):
   - `false`: parity. Any leg failure → 503 exactly as Python.
   - `true`: in `hybrid` mode, if exactly one of vector/text fails or exceeds the
     deadline and the other answered, return 200 with the surviving leg fused
     alone and `degraded: [{component, reason}]`. If the embedding call fails,
     that is the vector leg failing (component `vector`; the existing `embedding`
     value keeps its current meaning). If both fail, or the mode is `vector` or
     `bm25` and its only leg fails → 503 as today. With several collections, a
     leg failing in any collection marks the response degraded once per
     component.
   - An entry is also written to the summary line (`degraded=vector`) so
     operators can count it.
3. Comparison runs and the switch gate use `QUERY_PARTIAL_LEGS=false`.

Until P21 lands the Go API ships parity only. This satisfies the design goal
without a silent contract break; it does not satisfy it by default (Q9).

### 5.3 Per-tenant concurrency limit

FACT: `TenantQuota(settings.tenant_max_concurrency)` (`quota.py`); default 0 =
disabled; when enabled a request WAITS on a semaphore keyed by principal tenant
and is never rejected; applied by `tenant_slot` to query, retrieve and chunks
only; admins are not exempt from it.

PROPOSAL: same key, same three operations. Go keeps `TENANT_MAX_CONCURRENCY`'s
meaning for explicit values and changes only the default behaviour when the key
is absent: limit 8 per principal. Waiting is bounded by
`TENANT_QUEUE_WAIT_SECONDS` (default 10) and by the request deadline; on expiry →
503 `{"detail": "tenant concurrency limit reached; retry later"}` with
`Retry-After: 1`. FACT: the `/v1/query` 503 prose in the contract lists five
causes and none is this one, so the contract needs one sentence (in P21). An
explicit `TENANT_MAX_CONCURRENCY=0` keeps meaning unlimited, so an operator can
restore Python behaviour exactly; comparison and baseline runs set it to 0.

### 5.4 API keys as SHA-256 digests

FACTS: Python reads `API_KEYS` (JSON list of plaintext keys), `API_KEY_TENANTS`
and `API_KEY_ROLES` (JSON maps whose KEYS are the plaintext keys)
(`config.py:1148-1159`), and compares a presented key against every configured
key in constant time (`api/security.py:165-197`). Python has no notion of a key
digest; the only SHA-256 in the auth path is the identity cache key
(`identity/cache.py:51`). The ctl mints keys and writes them in plaintext into
the tenant's secrets env (`internal/ctl/ops/creds.go`, `mintToken` L1110-1117,
ledger fingerprint L1120-1123 **[d]**); `internal/ctl/auth/keys.go` already has
`Fingerprint` (`"sha256:"` + 16 hex) and `CredentialHash`.

Plain statement: **digests cannot replace the plaintext entries of a tenant for
as long as the Python API may be started on that tenant.** Python needs the
plaintext to authenticate anyone, and "switchable back with no data migration"
means the plaintext must still be there to switch back to. What can be done now
is to make the Go API digest-native and add digests beside the plaintext; the
plaintext is removed tenant by tenant only when the owner declares that tenant's
rollback window closed.

PROPOSAL, three stages:

- Stage A (phase 1, no on-disk change). `authn.KeyTable` holds
  `map[[32]byte]KeyRecord{Tenant, Role, Fingerprint}`. At boot each plaintext key
  from `API_KEYS` is hashed and the plaintext is dropped; the maps keyed by
  plaintext are re-keyed by digest. A presented key is hashed and looked up, then
  confirmed with `subtle.ConstantTimeCompare` on the digests. The process holds
  no plaintext after startup, logs only fingerprints, and tenant.env is
  untouched. Non-ASCII keys → 401 as in Python. Rollback: nothing to roll back.

  **Corrected by step P9:** the table stores HMAC-SHA-256 of each key under a
  random per-process key, not the unsalted SHA-256 (which becomes meaningful
  only in stage B, when digests are written to the env), and compares the
  presented key's digest with every entry in constant time. "Holds no
  plaintext" is true of the table and of the buffers `authn` allocates (a
  heap-dump test asserts it), NOT of the process: `settings.Hidden`, the Go
  runtime's copy of the environment and the kernel's environment block keep
  `API_KEYS` until stage C. A configured key with a non-ASCII character is
  refused at startup (Python answers 500 to every keyed request with one).
- Stage B (after phase 1, additive). New env keys `API_KEY_DIGESTS` (JSON list of
  `sha256:<64 hex>`), `API_KEY_DIGEST_TENANTS`, `API_KEY_DIGEST_ROLES` (maps keyed
  by digest). Go loads the union of digest entries and hashed plaintext entries;
  a digest present in both must agree on tenant and role or Go refuses to start.
  The ctl writes both forms on mint. Python ignores the new keys. Rollback: delete
  the three keys.
- Stage C (per tenant, after Python is retired there). The ctl rewrites the
  tenant's secrets env to digests only, keeping its usual `.bak-env` copy; a key
  minted after this point exists nowhere in plaintext except in the envelope
  handed to its holder. Rollback to Python is possible only by restoring the
  backup, and keys minted after stage C will not work under Python. That is a
  one-way door for those keys and the owner must open it explicitly per tenant.

Unsalted SHA-256 is adequate because ctl-minted keys are high-entropy random
tokens; it is not adequate for human-chosen keys. Whether any tenant carries a
hand-written key was not checked and must not be checked by printing key lines
(Q10). Service-account keys follow the same table; the disabled check keeps its
fail-open semantics and TTL cache.

**Implemented by step P26 (stage B):** the three settings exist (Go-only,
secret class), and `authn.NewKeyTableWithDigests` builds the union. What the
step fixed beyond the proposal above:

- The table stores HMAC-SHA-256(k, SHA-256(key)) for every entry, so a
  plaintext entry (hashed at start-up) and a digest entry are the same kind of
  entry, compared in the same single constant-time pass.
- The digest form is one unit and is held to one shape. Go refuses to start
  on: an element of `API_KEY_DIGESTS` that is not exactly `sha256:` + 64
  lower-case hex characters; an element listed twice; an element with no entry
  in `API_KEY_DIGEST_TENANTS` or none in `API_KEY_DIGEST_ROLES` (a digest
  entry never takes the default tenant or `DEFAULT_ROLE`, unlike a plaintext
  one); a map entry whose name is not such a digest or is not in the list; a
  key in both forms whose tenant or normalized role differ. Roles and tenants
  of the digest maps pass the checks of `API_KEY_ROLES` / `API_KEY_TENANTS`.
  Every message names a key by fingerprint or an element by position.
- Either form makes the tenant keyed (`settings.APIKeysConfigured`): digests
  without `API_KEYS` do not leave the Go API keyless. The Python API reads
  the plaintext form only, so the plaintext entries stay on every tenant
  Python may still be started on (stage C's condition).
- ctl: `key mint` and `tenant create` (and so `restore`) write both forms in
  the same file write; `key revoke` removes both, matching digest entries by
  fingerprint, and also withdraws a key present in digest form only. A mint
  does not add digests for keys that were already in the file. `adopt` gives a
  digest-only key a ledger row and reports what Go would refuse. The three
  names are secret class by name in `ctl/settings`; the redactor seeds the
  digests and not the tenant names the maps point at.
- Not done, by design: stage C; a backfill of digests for existing keys; any
  change to Python.

**Narrowed by step P9:** it fails open only where Python's reason holds: a
configured key has verified and the ACL database could not be reached. With no
`API_KEYS` configured (no credential verified), when the database answered a
shape or value the Go reader refuses (`aclstore` Schema/Decode/Integrity
errors), or when the request was abandoned during the read, Go answers 503 and
caches nothing. `go/internal/tenantapi/authn/decisions_test.go` replays 4,860
decisions generated from `security.py` and names every row that differs.

## 6. Verification

### 6.1 Pointing the conformance suite at Go

FACTS **[d]**:

- `RAGSTACK_BASE_URL` is required (`conformance/conftest.py:189-212`);
  `RAGSTACK_IMPL` defaults to `unknown` (215-218); five key variables select
  principals (table at 1-140).
- `Makefile:277-279` `test-conformance-go`:
  `RAGSTACK_BASE_URL=http://localhost:8080 RAGSTACK_IMPL=go pytest conformance/ --ignore=conformance/ctl -v`,
  with no keys and no server start. `test-conformance-keyed` at 286-287.
- The self-booting runner `conformance/run_authz_keyed.sh` starts
  `"$PYTHON" -m uvicorn ragstack.api.main:app` at 221-223, 285-289 and 401-406
  and hard-codes `RAGSTACK_IMPL=python` at 245, 291 and 411.
  `conformance/boot_env.sh` selects in-memory vector, text and graph backends with
  `REQUIRE_DURABLE_BACKENDS=false`; `conformance/stub_embedding_sidecar.py`
  serves `/embed` (dimension 8) and `/rerank`.
- `conformance/provision_keyed.py` provisions through share and collection
  endpoints, i.e. it needs the write path.
- Seeding happens only through the HTTP API. Self-booted collections are empty,
  so most query and retrieve tests need no seed.
- Estimate: about 144 items can run against a read-only server and 50 need no
  server (persona metadata 12, grading fixtures 38), about 194 of 317.
- The 38 impl branches: 11 guard phase-1 behaviour (`test_authz.py:216`,
  `test_chunks.py:54`, `test_collections.py:81`, `test_context_window.py:96`,
  `test_jobs.py:20`, `test_model_override.py:60`, `test_multi_collection.py:61`
  and `:86`, `test_retrieval_mode.py:59`, `test_stats_models.py:22`,
  `test_stats_stores.py:25`), 23 need writes, 4 are other.

PROPOSAL: two tiers.

- **Tier A, Go alone.** Parameterise the runner instead of copying it: replace
  the three launch sites with `"${RAGSTACK_API_CMD[@]}"` (default: the uvicorn
  line) and the three literals with `"${RAGSTACK_IMPL:-python}"`. For Go the
  command is `go/bin/ragstack-api`. Go implements `VECTOR_BACKEND=memory` and
  `TEXT_BACKEND=memory` as EMPTY stores (search returns nothing, counts are
  zero), allowed only with `REQUIRE_DURABLE_BACKENDS=false`; that is all the
  suite needs from them when nothing can be ingested. Provisioning that needs
  writes is replaced for this tier by pre-seeded SQLite registry and ACL files
  produced by a fixture script that runs the Python stores' own code once
  (`conformance/fixtures/build_readonly_state.py`, new), so the schema comes from
  Python, not from a Go guess. A marker `@pytest.mark.needs_write` (added
  mechanically to the tests behind the 23 write branches and to every test using
  a write fixture) lets Tier A run `-m "not needs_write"`.
- **Tier B, split front.** A 60-line reverse proxy (test-only,
  `conformance/split_front.py` or a Go test helper) sends the 16 phase-1
  operations to the Go API and everything else to a Python API; both run on the
  same SQLite files. In-memory stores are per process, so Tier B needs real
  Qdrant and Elasticsearch (the CI `integration` job already has an
  Elasticsearch service; Qdrant is added). The full keyed suite then runs
  through the proxy with `RAGSTACK_IMPL=go`. This is the only arrangement that
  exercises Go reads of data written by Python, registry reload, lifecycle
  transitions made by Python, and share changes taking effect in Go; it is the
  real switch-compatibility test.
- **The impl branches.** The 11 phase-1 branches are deleted one by one as the
  owning step lands: the assertion they guard becomes unconditional (step list in
  section 7 names which). `test_version.py:48,74` are changed to assert
  `impl == os.environ["RAGSTACK_IMPL"]`. The 23 write branches stay until their
  phase; under Tier B they are satisfied by Python behind the proxy, so with
  `RAGSTACK_IMPL=go` they would skip assertions Python could pass. To avoid that,
  Tier B sets a second variable `RAGSTACK_WRITE_IMPL=python` and the 23 branches
  are rewritten to test it (mechanical). The 4 others are decided in P19.
- Target: Tier A green on its subset, Tier B green on all 317 minus documented
  skips, before any comparison run on a real tenant.

### 6.2 CI job

FACT: `ci.yml` runs only on `workflow_dispatch` (Actions were stopped for billing
on 2026-08-06, per the file's header **[d]**); jobs `python`, `go`, `frontend`,
`integration` (services: Elasticsearch 8.13.4, postgres:16); nothing runs
conformance.

PROPOSAL: add job `conformance-go` to the same file (it inherits the manual
trigger; re-enabling CI is the owner's call, Q11), and a `make
test-conformance-go-selfboot` target that does the same locally so the gate does
not depend on Actions:

```
conformance-go:
  needs: [go]
  services: elasticsearch 8.13.4, qdrant (pinned to the fleet's version), postgres:16
  steps:
    - setup-go (go.mod toolchain), setup-python 3.12, pip install -e python[dev]
    - make build-go-api                      # go build -o bin/ragstack-api ./cmd/ragstack-api
    - go test ./internal/settings/... ./internal/tenantapi/...
    - RAGSTACK_IMPL=go RAGSTACK_API_CMD=go/bin/ragstack-api \
        conformance/run_authz_keyed.sh -m "not needs_write"        # Tier A
    - conformance/run_split_front.sh                                # Tier B, sqlite
    - JOBSTORE=postgres ... conformance/run_split_front.sh          # Tier B, postgres
```

The existing `test-conformance-go` target is repointed at port and binary of the
new command when the stub is deleted (P23). Done in P23: `build-go` is an alias
of `build-go-api`, `run-go` starts `go/bin/ragstack-api` on 127.0.0.1
`$(GO_API_PORT)` (default 8080), and `test-conformance-go` runs the suite minus
`needs_write` against that port; the self-booting tiers above are unchanged.

### 6.3 Comparison run (`go/cmd/ragstack-compare`)

Purpose: the gate for switching a tenant. Same requests against the tenant's
running Python API and a Go API attached to the same stores must return the same
chunks in the same order.

Inputs:
- `--python-url`, `--go-url`; `--key-file` (path to a 0600 file with one or more
  `name=key` lines; keys are never accepted on the command line and never
  written to output, only their fingerprints);
- `--queries` JSONL, one request per line: `{id, op: "retrieve"|"query"|"chunks",
  body}`. A generator subcommand builds it as the cross product of: a query text
  list (at least 200; operators supply real ones, e.g. distinct `qsha` texts
  cannot be recovered from logs, so the list is curated), each readable
  collection plus two multi-collection sets, `retrieval_mode` in
  `hybrid|vector|bm25`, `top_k` in `5, 20, 100`, `context_window` in `0, 1`, a
  set of filters (none, `year`, a list filter, a negation), rerank on and off
  where the tenant has a reranker, and each principal class (admin, owner, share
  grantee, public-only, confined);
- `--concurrency` (default 1), `--repeat` (default 2).

Execution: for each request, call Python then Go, then Go then Python on the
repeat, sequentially, so both see the same store state. `/v1/query` is compared
on `sources` only; the answer text is ignored (set `--skip-generation` to send
`/v1/retrieve` only, the default).

Equality:
1. HTTP status equal; for non-200, `detail` and `reason` equal.
2. The sequence of `(collection, chunk_id)` is identical, except inside a tie
   group. A tie group is a maximal run of adjacent results whose scores differ by
   at most `--score-epsilon` (default 1e-9 for fused RRF scores, which are exact
   rationals summed in the same order; 1e-6 for reranker scores, which come from
   a float32 model server). Within a tie group the two sides must contain the
   same SET of ids. A tie group cut by the `top_k` boundary is the one
   unavoidable ambiguity: there the tool compares at `top_k + group overflow` by
   re-requesting with a larger `top_k` and checking that both sides' top-k are
   subsets of the common tie-extended set; such cases are reported as
   `tie_at_cutoff`, not as failures.
3. Per-result fields equal: `score` within epsilon, `doc_id`, `text`, metadata
   maps deep-equal, `start_char`/`end_char` presence.
4. `degraded` equal as a set of components.
5. Self-consistency first: Python-versus-Python on the repeat. A request on which
   Python disagrees with itself (FACT: Elasticsearch breaks score ties by
   internal doc order, which can differ between shard copies and after merges;
   reranker servers under load can jitter) is classed `unstable_baseline` and
   excluded from the verdict, with its count reported.

Output: `results.jsonl` (one record per request: id, verdict in
`equal|tie_reordered|tie_at_cutoff|unstable_baseline|mismatch|error`, first
differing rank, both id lists for mismatches, both latencies) and a summary on
stdout; exit status 0 only when `mismatch == 0 && error == 0` and
`unstable_baseline` is under `--max-unstable` (default 1 %). The switch gate for a
tenant is one clean run over at least 2,000 requests covering every collection the
tenant serves.

Preconditions the tool checks and refuses on: both servers report the same
collection list for the same key; Go runs with `QUERY_PARTIAL_LEGS=false` and
`TENANT_MAX_CONCURRENCY=0` (read from `/v1/config`).

### 6.4 Latency and throughput baseline (`go/cmd/ragstack-load`)

FACT: the repository has no load tool and no replay script **[d]**; both
implementations (after P4) log the same "request complete" line with per-stage
sums. ADR-0006 section 4b requires every external call to be timed for the
self-time figure to be honest.

Method:
1. Fixed inputs: the comparison query file, restricted to `/v1/retrieve`, one
   collection per run, rerank on (the production shape) and, separately, off.
2. Three measurements per implementation, each after a 2-minute warm-up, on the
   same host, same stores, back to back, order alternated across three rounds:
   - serial: concurrency 1, 500 requests. Reports wall p50/p95/p99 and per-stage
     mean from the server log. This isolates the sequential-versus-concurrent-legs
     gain: expected `wall ≈ embed + max(vector, text) + rerank` for Go against
     `embed + vector + text + rerank` for Python.
   - closed loop at concurrency 4, 16, 64 for 3 minutes each: throughput and
     latency percentiles, error and 503 counts.
   - open loop at 50 %, 100 % and 150 % of Python's measured saturation rate:
     shows queueing behaviour and the effect of the concurrency limit.
3. Server-side cost: CPU seconds and peak RSS of the API process over each run
   (from `/proc/<pid>/stat`, sampled by the tool when given `--pid`, or from the
   existing process exporter on coconut).
4. Report: one Markdown table per collection, plus the raw JSONL. A gain is
   claimed only for a metric whose three-round ranges do not overlap.
5. Because embed, rerank and both stores dominate wall time, the honest headline
   is expected to be "serial latency drops by about min(vector, text); throughput
   at saturation is bounded by the model servers". The baseline run on Python is
   taken BEFORE any Go code is deployed and stored under `docs/benchmarks/`.

Running either tool against a live tenant is an operator action requiring the
owner's go; this plan only specifies them.

## 7. Work breakdown

Model classes follow the repository's rule: **M** mechanical (sonnet), **O**
ordinary (opus), **S** strongest (fable) for new external contract, durable
format, or authorization. Every S step also gets an independent review by a
second strongest-model pass that is given the diff and the Python source, not the
author's summary. "After" lists hard dependencies; steps with the same
dependencies can run in parallel, each in its own worktree.

| # | Step | Scope and main files | Tests | Class | After |
|---|---|---|---|---|---|
| P1 | ADR | `docs/adr/0016-go-serving-plane.md` superseding ADR-0006's online-plane decision; records the 16-operation phase, the split-front interim and the no-DDL rule | none | O | none |
| P2 | Settings | `internal/settings/{fields,kinds,load,parse}.go`; move `pydanticBool`, `decimalInt/Float`, `splitURLList` out of `ctl/settings` and re-import | parity test against `config.py`; class-equality test against `ctl/settings.Classify`; bad-value table | O | none |
| P3 | Wire types | `tenantapi/wire/*.go` for the 16 operations; schema validator test helper | golden JSON validated against `contracts/schemas/*.json`; omit-versus-null cases | M (O review) | none |
| P4 | HTTP skeleton | `cmd/ragstack-api`, `tenantapi/app`, `httpapi/{router,middleware,errors}.go`, `obs`, `version`; `GET /health`, `GET /v1/version`; CORS, root path | error-shape bytes; request-id pattern; summary-line fields; `test_version.py` gate change | O | P2, P3 |
| P5 | Runner | parameterise `conformance/run_authz_keyed.sh` (`RAGSTACK_API_CMD`, `RAGSTACK_IMPL`); `needs_write` marker; `build_readonly_state.py` | Python run unchanged (same 317 items, same result) | M | none |
| P6 | Registry readers | `tenantapi/registry` (json, sqlite, postgres), column check, reload token, `Entry`, naming golden table | fixtures built by Python stores; reload on change; missing-column refusal | O (S review: on-disk format) | P2 |
| P7 | ACL, group, user readers | `tenantapi/aclstore` (sqlite, postgres, memory): `owner_of`, `owners_of`, `shares_for`, `grants_for_subject` with groups, user role and disabled lookups, `upsert_seen` | same queries run by Python and Go over one fixture file give equal rows | S | P2 |
| P8 | Job store readers | `tenantapi/jobstore`: `get` with tenant scope, `list`, item counts | fixture parity; ordering | O | P2 |
| P9 | Authentication | `tenantapi/authn`, `tenantapi/identity` (move `ctl/auth/bvbrc.go`, ctl imports it); key table stage A; role resolution; disabled-account check; caches | BV-BRC vectors from `contracts/fixtures`; both-credentials 400; fail-open and fail-closed cases; no plaintext retained (heap-free assertion on the table) | S | P4, P7 |
| P10 | Authorization core | `tenantapi/authz`, `tenantapi/tenancy`: `resolve_access`, `resolve_read_many`, `Enforce`, `FilterReadable`, allowlist, default collection, shared scope | table test generated from the Python functions over a principal × collection × grant matrix; 404-not-403 cases | S | P6, P7, P9 |
| P11 | Lifecycle | `tenantapi/lifecycle`: 5 s cache, gate, touch tracker and flush | state table; cache expiry; flush statement; dormant → 503 without write | S (data loss adjacent: eviction reads `last_accessed_at`) | P6 |
| P12 | Filters | `tenantapi/filters`: grammar, typing, error strings | port of `test_filter_grammar` expectations as unit tests | O | P3 |
| P13 | Vector client | `tenantapi/vector`: REST client, pool with routes, search, retrieve by ids, counts, filter build, point ids, memory-empty backend | request bodies byte-equal to captured Python bodies; `Scope` required | O (S review of the scope seam) | P2, P12 |
| P14 | Text client | `tenantapi/text`: search with glossary boost, composite listing with cursor, counts, routes, memory-empty backend | as P13 | O (S review of the scope seam) | P2, P12 |
| P15 | Embed and rerank | `tenantapi/embed` (policy, roles, extra bodies, output dim), `tenantapi/rerank` (sidecar, vLLM, chain, breaker, strict) | policy golden vectors; breaker timing; stub sidecar | O | P2 |
| P16 | Retrieval core | `tenantapi/retrieval`: concurrent legs, deadline, RRF, shaping, multi-collection, context expansion, degraded entries | RRF golden cases; cancellation; leg failure → error (parity mode) | O | P13, P14, P15 |
| P17 | Retrieve and chunks | `httpapi/{retrieve,chunks}.go`, `tenantapi/quota`; remove impl gates `test_chunks.py:54`, `test_context_window.py:96`, `test_multi_collection.py:61,86`, `test_retrieval_mode.py:59`, `test_authz.py:216` | Tier A subset green | S | P10, P11, P16 |
| P18 | Query | `httpapi/query.go`, `tenantapi/generate` (LLM client, templates, rewriters), `GET /v1/prompt-templates`, `GET /v1/models/available` (`modelreg`); gate `test_model_override.py:60` | fallback answers; template wire shape | O | P17 |
| P19 | Listings | `GET /v1/collections`, `/v1/documents`, `/v1/ingest/{job_id}`, `/v1/jobs`; gates `test_collections.py:81`, `test_jobs.py:20`; decide the 4 "other" branches | Tier A subset; cursor round trip; outage → `[]` | O (S review: listing confinement) | P8, P10, P14 |
| P20 | Admin and stats | `GET /v1/config`, `/v1/stats/{stores,tenants,models}`, `/v1/health/deep`; gates `test_stats_models.py:22`, `test_stats_stores.py:25`; add a `/v1/stats/tenants` conformance test | redaction; probe bounds; component order | O | P13, P14, P15 |
| P21 | Contract: partial legs and capacity | `contracts/openapi.yaml`, `contracts/schemas/degraded_entry.json`, Python `Literal`, Go `QUERY_PARTIAL_LEGS`, queue-wait 503 prose | new conformance tests for both implementations; Python unchanged in behaviour | S (new external contract) | P16 |
| P22 | Split front and CI | `conformance/split_front.py`, `run_split_front.sh`, `RAGSTACK_WRITE_IMPL` rewrite of the 23 branches, `ci.yml` job, Makefile targets | Tier B green on sqlite and postgres | O | P17-P20 |
| P23 | Remove the stub (**done 2026-12-24**) | delete `cmd/api`, `internal/{api,auth,config,grading}`; retarget `Makefile:97` and `test-conformance-go`; fix `CLAUDE.md` counts | `go build ./...`, `go vet` | M | P22, and Q12 answered |
| P24 | Comparison tool | `cmd/ragstack-compare` per 6.3 | unit tests for tie grouping and cutoff; run against two Python instances in CI as a self-check | O | P3 |
| P25 | Load tool | `cmd/ragstack-load` per 6.4 | smoke run against the stub sidecar | M | P3 |
| P26 | Key digests stage B (**done 2026-12-24**) | `authn` digest env keys; ctl mint and redaction (`ctl/ops/creds.go`, `ctl/settings`) | union and conflict cases; ctl writes both forms | S | P9, owner go |

Parallel groups: {P1, P2, P3, P5}; then {P4, P6, P7, P8, P12, P15, P24, P25};
then {P9, P11, P13, P14}; then {P10, P16}; then P17; then {P18, P19, P20, P21};
then P22; then P23. P26 is outside the phase-1 gate. Critical path:
P2 → P7 → P9 → P10 → P17 → P22, six steps, four of them authorization-class.

Phase-1 exit: Tier B green; one clean comparison run on dev (which tracks main)
and on one production tenant; baseline report filed; no Go write to any store
other than the two timestamp updates.

## 8. Risks and open points

Risks:

- R1. Sixteen operations do not make a servable tenant. The UI and the ctl call
  write and admin routes that Go will not have. Until later phases, "switching a
  tenant to Go" can only mean a path split at the gateway (the 16 operations to
  Go, the rest to Python, both on the same files) or a comparison-only
  deployment. The nginx/ctl renderer side of a path split was not read.
- R2. Authorization parity. The 404-versus-403 rules, confinement, shared-scope
  widening and the fail-open/fail-closed asymmetries live in about 1,800 lines of
  Python across four files; a port that is right on the conformance suite can
  still be wrong on a combination the suite lacks. Mitigation: P10's generated
  matrix and the independent review.
- R3. Result-order parity under ties. Elasticsearch tie order and float32
  renormalisation can make a correct port look wrong, or hide a wrong one inside
  "tie" tolerance. Mitigation: the self-consistency pass and tight epsilons in 6.3.
- R4. Dormant collections. Go phase 1 answers 503 where Python would start a
  restore. On tenants with eviction enabled that is a functional regression for
  the first caller.
- R5. Python boot writes during a switch back (`fail_interrupted`, backfills,
  `ensure_collection`) are Python's existing behaviour, but a switch Go → Python
  while GoWe jobs are in flight will mark them failed in a SQLite job store.
- R6. WAL files and OS accounts (4.4 point 5).
- R7. Registry reload is new behaviour with no Python counterpart; a stale Go
  registry would 404 a collection Python just created.
- R8. 422 bodies cannot match FastAPI's text exactly.

Open questions, each with a recommended default:

- Q1. Add `pgx/v5` as the Postgres driver? Default: yes.
- Q2. Does any tenant that must switch use `IDENTITY_PROVIDER=oidc`? Default:
  assume no; Go refuses to start on it in phase 1.
- Q3. One test-only JSON-Schema dependency, or a small in-repo validator?
  Default: in-repo validator covering the keywords the 16 schemas use.
- Q4. Do new env keys reach Python only as process environment (ignored), never
  through a `.env` file (possibly rejected)? Default: verify with a 5-line Python
  test in P2 before any new key is written to a tenant.env.
- Q5. Which clients or tests depend on FastAPI's 422 message text? Default: match
  `loc` and `type`, own `msg`; enumerate the tests in P4.
- Q6. `/v1/version` requires `python`; what does Go return? Default: make
  `python` optional in the schema and add an optional `go` field (additive
  contract change, folded into P21); until then return `python: ""`.
- Q7. Which API key goes to a routed Qdrant or Elasticsearch? Default: copy
  `_vector_store_for` exactly; read it in P13.
- Q8. Does any tenant that must switch run `GRAPH_BACKEND=neo4j` for retrieval?
  Default: assume no; refuse to start on it.
- Q9. Is partial-leg return off by default acceptable, given the review asked for
  it as a goal? Default: off until P21 is merged and one tenant has run with it
  on; then decide per tenant.
- Q10. Are all configured API keys ctl-minted random tokens? Default: assume yes;
  the ctl reports key lengths by fingerprint, never values.
- Q11. Is GitHub Actions coming back, or is the local `make` target the gate?
  Default: the local target is the gate; the workflow job is added but stays
  manual.
- Q12. The stub's grading package has real handlers and tests; is deleting it
  acceptable before a Go grading port exists? Default: yes, since Python serves
  grading; delete in P23. **Answered**, owner 2026-12-24: delete; only code that
  was used gets archived, and the stub's grading package was never deployed.
  Deleted in P23.
- Q13. Default per-principal concurrency limit and queue wait (8 and 10 s
  proposed)? Default: as proposed, revisited after the baseline.
- Q14. `REQUEST_DEADLINE_SECONDS` default (60 s proposed) against
  `RERANKER_STRICT_MAX_WAIT`=120? Default: when `rerank_required` is true the
  deadline is extended to cover the strict wait.
- Q15. Should Go write `upsert_seen` at all in phase 1, or leave profile
  freshness to Python? Default: write it, since admin role lookups read the same
  row and the statement is idempotent.
- Q16. Does the gateway or ctl renderer support a per-path upstream split today?
  Default: unknown, not read; needed before any tenant serves reads from Go.
