# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## Documentation map

Read in this order when picking up the repo cold:

| Doc | When to read |
|---|---|
| [STATUS.md](STATUS.md) | **First.** Current capabilities, active TODOs by horizon, tagged checkpoints, onboarding steps. |
| [MEMORY.md](MEMORY.md) | **Before coding.** Project conventions, hardware constraints, and the list of debugged failures (apptainer rootless quirks, Neo4j 5 password rule, qdrant-client API rename, etc.). |
| [SPEC.md](SPEC.md) | Architectural north star — data models, milestones, planned endpoints. Authoritative for design *intent*. |
| [scratchpad.md](scratchpad.md) | Per-session change log — most recent entry has the latest decisions and rationale. |
| [docs/papers/](docs/papers/README.md) | **Before writing up any study result.** The three tiers — the record, the lab book, the paper — and which one you are editing. Process rules are the `study-writeup` skill. |

When in doubt about *intended* design vs. current code, SPEC wins for intent and code wins for current reality.

## Repository shape

RAGStack is a **polyglot monorepo** with two parallel implementations of the same RAG API plus a shared contract and conformance suite. The peer top-level dirs are:

- `python/` — Python/FastAPI implementation (default port `8000`)
- `go/` — Go/Chi: the Go tenant API `cmd/ragstack-api` (ADR-0016; phase 1 serves the read routes, everything else is Python; `make run-go` binds `8080`) and the control plane `cmd/ragstack-ctl`
- `contracts/` — `openapi.yaml` (OpenAPI 3.1) + JSON schemas in `contracts/schemas/` (`additionalProperties: false`) + request/response fixtures. **Source of truth** for the API surface.
- `conformance/` — pytest+httpx black-box tests run over HTTP against a running server. No imports from `python/` or `go/` — selected by `RAGSTACK_BASE_URL` and `RAGSTACK_IMPL` env vars.
- `sidecars/` — three Python microservices (`embedding/`, `crossencoder/`, `faiss/`) that both implementations call as model backends.
- `deploy/` — Docker Compose split into layered files: `docker-compose.infra.yml` (Qdrant/ES/Neo4j/Postgres/Redis), `docker-compose.sidecars.yml`, and `docker-compose.python.yml` for the API (there is no Go API compose file). They are **stacked with multiple `-f` flags**, not used standalone.

When changing the API: update `contracts/openapi.yaml` + the relevant schema in `contracts/schemas/` first, then implement per [ADR-0016](docs/adr/0016-go-serving-plane.md): new API features are frozen on Python (security fixes only); the Go API is being built per `docs/design/go-api-phase1.md`. Verify with conformance.

## Common commands

All targets live in the root `Makefile` and `cd` into the right subdir for you. Prefer them over running tools directly so working-directory assumptions stay correct.

```bash
make install-python              # pip install -e ".[all,dev]" inside python/
make test-python                 # python/ pytest unit + API tests
make perf-python                 # perf budget tests (excluded from test-python; an explicit run of a perf file needs `-m perf` appended — CLI `-m` overrides addopts)
make lint-python                 # ruff check . && mypy ragstack/  (inside python/)
make run-python                  # uvicorn ragstack.api.main:app --reload --port 8000

make build-go                    # alias of build-go-api: go build -o bin/ragstack-api ./cmd/ragstack-api (inside go/)
make test-go                     # go test ./... -v
make lint-go                     # golangci-lint run ./...
make run-go                      # build + run the Go tenant API on 127.0.0.1:$(GO_API_PORT) (default 8080)

make infra-up / make infra-down  # bring up/down the shared infra stack (Docker)
make up-python                   # infra + sidecars + Python API, all in Docker
make down                        # stop everything (combines all compose files)

make infra-{pull,up,down}-apptainer       # Docker-free infra via Apptainer (preferred on no-Docker hosts)
make sidecars-{pull,up,down}-apptainer    # Embedding sidecar via Apptainer

make test-conformance-python     # RAGSTACK_BASE_URL=http://localhost:8000 RAGSTACK_IMPL=python pytest conformance/
make test-conformance-go         # RAGSTACK_BASE_URL=http://localhost:8080 RAGSTACK_IMPL=go pytest conformance/ -m "not needs_write"
make test-conformance-go-readonly / test-conformance-split / test-conformance-go-selfboot   # self-booting Go tiers A, B, both (plan 6.1/6.2)
make test-conformance            # both, sequentially
make test-conformance-authz      # boots its own keyed in-memory API; runs test_authz.py against it
make test-conformance-keyed      # same boot, FOUR distinct principals, whole suite (#405)
```

Conformance tests assume a server is **already running** at the URL — they don't start one. Bring it up with `make up-python` (or `run-python` / `run-go` for non-Docker dev) first. The keyed targets and the Go `-readonly`/`-split`/`-selfboot` targets are the exception: they boot and tear down their own server.

`RAGSTACK_BASE_URL` is **required and has no default**. It used to default to `http://localhost:8000`, which on this host is a live legacy production API — and this suite creates and deletes collections. See `docs/plans/README.md` § *a default that resolves to production*.

**`make test-conformance-keyed`** is the invocation that proves the authorization surface. It boots an in-memory API with four distinct keys mapped to four distinct subjects (admin / P1 / P2 / a second tenant), makes the registry pointer's target private so the **P2** persona is real, and runs everything. Expected as of this commit: **261 passed, 19 skipped**, then a second short-lived boot with `ALLOW_USER_COLLECTION_CREATE=false` for **2 passed** (matrix row A3), then a third boot with `INGEST_BACKEND=gowe` against a dead engine for **2 passed** (#609). The third boot registers unstamped scratch copies of the workflows `deps._registered_cwl_paths` names (stamped image name rewritten to `ragstack-worker.sif`, no receipt beside them, `GOWE_IMAGE_DIRS` unset), so the ADR-0010 identity check logs *unstamped tree, identity check skipped* instead of refusing — the check itself is untouched (#810).

Read those counts as documentation, not as a gate — they drift as tests are added, and the matrix's *re-measure before quoting* rule applies. The **invariant** lives in the script: any skip tagged `RAGSTACK_CREDENTIAL_SKIP` fails the run, because on a server the script provisioned itself, "I had no credential for that" is a harness bug. The 19 legitimate skips are the identity suite (8, no OIDC provider configured), the create-gate file (2 — the first boot has creates enabled; it passes on the second), one duplicate-coverage skip, the un-triggerable store-503 body (2), the five `test_prompt_templates.py` tests that must name a template (none configured), and the one `test_chunk_method_capability.py` 422 branch that needs `INGEST_BACKEND=gowe` (it passes on the third boot). `test_grading.py` no longer skips: `/v1/grading/*` is mounted. The strict xfail that once lived here (#450, P2 could not list documents) was fixed by #422 PR-2 and is now a plain regression test.

**Booting another implementation with the keyed runner** (Go phase 1, `docs/design/go-api-phase1.md` §6.1): `conformance/run_authz_keyed.sh` starts the API under test through `RAGSTACK_API_CMD` (a word-split command; `{host}`/`{port}` are substituted, and also exported as `RAGSTACK_API_HOST`/`RAGSTACK_API_PORT`; it runs with the runner's environment and is stopped by pid) and tells the suite its name through `RAGSTACK_IMPL`. Both default to the Python uvicorn command and `python`, so a bare run is unchanged. Tests that need a write route (any POST/PUT/DELETE other than `POST /v1/query` and `/v1/retrieve`, or a fixture that does one) carry `@pytest.mark.needs_write` (registered in `conformance/pyproject.toml`); `-m "not needs_write"` selects what a read-only implementation can run (`conformance/run_authz_keyed.sh -m "not needs_write"`). `conformance/build_readonly_state.py --out DIR` builds SQLite registry, ACL/user/group and job-store files through the Python stores for such an implementation, and writes the `*_STORE_*` settings that point at them to `DIR/state.env`.

To run a single test: `cd python && pytest tests/path/to/test_x.py::test_name -v` (or the equivalent `go test -run` in `go/`). To run a single conformance test, prefix with the same `RAGSTACK_BASE_URL`/`RAGSTACK_IMPL` env vars the Make target uses; against the keyed server, pass `AUTHZ_CONF_SCOPE='test_x.py -k name'` to `conformance/run_authz_keyed.sh` instead, so the principals come with it.

## Implementation layout

**Python (`python/ragstack/`)** — protocol-driven; `protocols.py` defines the interfaces (`DocumentLoader`, `Chunker`, `Embedder`, `Scorer`, …) that concrete classes in `ingestion/`, `retrieval/`, `rewriting/`, `scoring/`, `graph/`, `stores/` satisfy. `ingestion/pipeline.py` orchestrates ingestion; `api/` is the FastAPI surface.

**Go (`go/internal/`)** — `tenantapi/` is the Go tenant API (`httpapi/` the Chi router and handlers, `app/` the wiring from settings and the start-up, one package per concern otherwise); `settings/` is the one settings definition shared with the ctl; `ctl/` is the control plane; `observability/` for logging. Phase 1 serves the read routes per `docs/design/go-api-phase1.md`; Python is the complete implementation. (The old frozen scaffold, `cmd/api` + `internal/{api,auth,config,grading}`, was deleted in plan step P23.)

**Sidecars** are independent FastAPI apps; the API talks to them over HTTP at `EMBEDDING_SIDECAR_URL`, `CROSSENCODER_SIDECAR_URL`, `FAISS_SIDECAR_URL` (see `.env.example`).

## Python utilities (post-v0.2.0)

- `python/ragstack/stores/qdrant.py` — `QdrantVectorStore` implementing the `VectorStore` protocol. Use `query_points()` (the `search()` method was removed in qdrant-client ≥ 1.10).
- `python/ragstack/embedders.py` — `SidecarEmbedder` (for the `:50053` BGE service) and `OpenAIEmbedder` (for any `/v1/embeddings` endpoint including vLLM). Pick via `make_embedder(api="sidecar"|"openai", ...)`.
- `python/scripts/ingest_chunks.py` and `search.py` — CLI tools that exercise the above end-to-end against a JSON file of pre-extracted chunks (see `example_chunks.json` for the doc-level-metadata shape). Both expose `--embedding-api {sidecar,openai}` and `--embedding-model` so vLLM is one flag away.

These aren't wired into the API yet — `api/main.py` still uses `InMemoryVectorStore`. Wiring is the top near-term TODO in [STATUS.md](STATUS.md).

## Apptainer deployment

The `apptainer/` scripts are the **preferred** path on hosts without Docker (and on the dev host `coconut`). Each container's writable directories are bind-mounted to host paths under `apptainer/data/<service>/<purpose>/` — every writable path is enumerated explicitly so state persists across restarts and is observable from the host. **Do not use `--writable-tmpfs` or opaque overlays** when adding a new service; enumerate the writable paths instead. See [MEMORY.md](MEMORY.md) for the catalog of apptainer rootless quirks (no `--cwd` flag, `--env` shell-sourcing breaks dotted keys, image FS read-only by default, etc.).

The scripts honour `RAG_DATA` and `RAG_IMAGES` env vars (defaulting to `$HERE/data` and `$HERE/images` in-repo). The deployed `/rag/` layout sets those to `/rag/data` and `/rag/apptainer/images` via `/rag/config/rag.env` — so a checkout under `/rag/repos/ragstack/` and a checkout under `~/Development/ragstack/` can coexist without stepping on each other's state. See [STATUS.md § Production layout](STATUS.md#production-layout-rag) for the full layout.

## Working notes

- Worktrees and subagents: place git worktrees and subagent isolation directories under `~/Development/worktrees/` (not next to this repo, not in `/tmp`).

### How work gets done here

- **When work can be decomposed, delegate bounded implementation and test tasks to Sonnet or Opus subagents. Use Fable for planning, integration, and review.**
- **Delegate implementation to subagents**, one task per worktree under `~/Development/worktrees/`. Match the model to the task: a mechanical, well-specified change is fine on a smaller model; a new external contract, a durable on-disk format, or anything touching authorization or data loss gets the strongest one.
- **Use Fable to plan and to review.** Every PR gets a Fable review before merge, and any operation that touches live infrastructure gets a Fable plan before it starts. The reviewer *verifies independently* — runs the suite, reproduces the claim, probes the failure mode — rather than reading the diff and agreeing. Reviews in this repo have caught what green tests could not: fakes encoding a wrong engine contract, a vacuous test that passed with the guard removed, a 1.7 GB memory regression, three separate test paths defaulting to production.
- **Never stop a service by process-name pattern.** `pkill -f "uvicorn …"` once took down every API on the host — production runs the same command line as every scratch server (#402). Stop by the pid recorded at launch (`… & echo $! > "$scratch/api.pid"`), or resolve by port and verify `/proc/<pid>/cwd` first. Scratch servers bind an ephemeral high port. `pgrep` returning nothing is a fleet-wide alarm, not proof your cleanup worked.
- **Tests that need live stores use the dev tenant** (`/rag/data/tenants/dev/config/tenant.env`) — never a production instance, never a default URL: the defaults on this host resolve to production (#363, #369, #392). Prefer no live store at all — in-memory backends with `QDRANT_URL`/`ELASTICSEARCH_URL` pointed at `http://127.0.0.1:1`, so a leak fails loudly instead of silently reaching production. When a live store is genuinely needed, prefix scratch collections unmistakably and delete them with a verifying listing.
- Port convention: Python = 8000, Go = 8080. Don't swap them — `run-python`/`test-conformance-python` and `run-go`/`test-conformance-go` (`GO_API_PORT`) hardcode this split. The Go tenant API itself has no default port: `--port` is required.
- Both implementations must conform to the same JSON schemas; if a field name differs between them, the schema/OpenAPI is authoritative and the diverging side is the bug.
- **Debugging a user-reported 5xx starts from the `Reference:` id on their screenshot** — that is `rid`, and [docs/runbooks/tracing-a-503.md](docs/runbooks/tracing-a-503.md) is the decision procedure from there: `grep rid=<id>` in `/rag/data/tenants/<tenant>/logs/api-<tenant>.log`, then read the summary line's stage fields to say *which leg* was slow. It also states what the timings cannot tell you, which matters before quoting `self_ms` at ADR-0006's Go trigger.
- **Before adding a gotcha workaround**, check [MEMORY.md](MEMORY.md) — it may already be documented. After spending >15 min debugging a non-obvious failure, add an entry there.
- **Pushing**: this repo's `origin` is HTTPS (set via `gh auth setup-git`) — `git push` works without an SSH key in the agent. If you switch hosts and SSH is needed, run `ssh-add ~/.ssh/<key>` first.
