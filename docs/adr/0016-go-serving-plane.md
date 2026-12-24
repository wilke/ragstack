# ADR 0016 — The tenant API moves to Go; Python stays as workflow steps

- **Status:** Accepted
- **Date:** 2026-12-23
- **Deciders:** @wilke (repository owner)
- **Supersedes in part:** [ADR-0006](0006-execution-topology-revised.md) decisions 3 and 4
  with amendments 4a and 4b (see *What this supersedes* below)
- **Related:** [ADR-0001](0001-execution-topology.md),
  [ADR-0007](0007-tenant-control-plane.md) (stands),
  [ADR-0010](0010-tool-image-binding.md) (tools image),
  [docs/design/go-api-phase1.md](../design/go-api-phase1.md) (the phase-1 plan)
- **Note (2026-12-24):** the Go scaffold described below was removed in plan step P23.

## Context

ADR-0006 kept the online plane in Python and froze the Go API scaffold until a measured
trigger fired. None of its three triggers has fired. This record changes the decision on
other grounds, and says so.

Facts from the v1.6.28 review:

- The Go scaffold (`go/cmd/api`, `go/internal/{api,auth,config,grading}`) serves 30 of the
  62 operations in `contracts/openapi.yaml`, 19 of them as placeholders. No tenant runs it.
- The Python API runs one process with one event loop per tenant. For in-process ingest it
  parses PDFs on that loop, so document parsing and queries share one thread of execution.
- Settings are defined once in Python (`config.py`, 206 fields) and described again in Go
  for the control plane (`internal/ctl/settings`, `internal/ctl/envfile`), with a test that
  cross-checks names only.
- Ingest already runs as GoWe/CWL workflows on some tenants (ADR-0006 decision 1).
- The owner prefers Go for the serving plane.

What ADR-0006 found still holds. Language was not the cause of the measured embed
throughput gap (#334/#335), and query wall time is dominated by the embedder, the stores
and the reranker, not by the layer between them. A Go API is not expected to make a single
query faster. The expected gains are: concurrent query legs and requests without one
shared event loop; a query path that never parses documents; one settings definition
(once the Python API is retired); and a static binary that needs no conda environment.

## Decision

**1. The serving side moves to Go, written fresh.** The tenant API is a new Go program in
this repository (`go/cmd/ragstack-api`, `go/internal/tenantapi/`, per the phase-1 plan).
The frozen scaffold is deleted, not grown; nothing in it is carried forward except by
deliberate copy.

**2. Python remains only where it is used as a program, not a server.** Inside the tools
image, as CWL workflow steps run by GoWe: loaders, tokenizers, chunkers, and for now the
embed and load steps. Outside the product tree: evaluation studies and the model sidecars.

**3. The language boundary is the workflow-step boundary.** Go and Python exchange files
(workflow inputs, outputs, receipts). They do not call each other's functions, share a
settings module, or import each other's code.

**4. Phasing.**

| Phase | Scope |
|---|---|
| 1 | Read path: the 16 read operations and what they depend on (plan section 4.2) |
| 2 | Ingest through Shock and GoWe, and collection writes |
| 3 | Sharing and admin operations |
| not ported for now | graph (4 operations), grading (11 operations) |

The Python API is feature-frozen from 2026-12-23: it receives security fixes only. New API
features are built in Go.

**5. Rules that hold while both implementations exist.**

- `contracts/openapi.yaml` and the `conformance/` suite are the specification for both
  implementations.
- A tenant must be switchable between the Python server image and the Go binary, both ways,
  on the same stores, registry files, ACL and job stores, with no migration step.
- The Go API performs no DDL, no backfill and no boot-time repair on shared files or
  databases. It refuses to start on a schema it does not recognise. Row writes are limited
  to what the operation itself requires (in phase 1: the last-access timestamp flush and
  the seen-user upsert).
- Until the write routes exist, serving reads from Go means either a per-path split at the
  gateway (the ported operations to Go, the rest to Python, both on the same files) or a
  comparison-only deployment. No tenant is pointed wholly at Go before then.

**6. ADR-0007 stands.** `ragstack-ctl` remains the separate Go control plane. The tenant
API and the ctl may share Go packages (settings, BV-BRC verification) but stay separate
programs with separate privileges.

## What this supersedes, and what stands

From **ADR-0006**:

- *Superseded:* decision 3's first sentence, "The online plane stays Python. Gateway,
  tenancy, ACLs, retrieval fan-in, RRF, and the embedder pool remain in `python/`." These
  move to Go by phase.
- *Superseded:* decision 4 — the trigger table as the gate for Go API work, "no parity work
  on the Go API until one of these fires", and "the Go API scaffold is neither extended nor
  deleted". The scaffold is deleted; the new API is built without waiting for a trigger.
- *Superseded:* amendment 4a (its bounded exception to the freeze is moot) and 4a/4b's rule
  that stage timings stay in `python/` only. The Go API emits the same per-stage timings
  and summary line; 4b's invariant (every external call is timed, or `self_ms` is not
  honest) carries over to Go unchanged.
- *Superseded:* the consequence "there is one API implementation for the foreseeable
  future", and the alternative "Port the gateway to Go now — rejected".
- *Stands:* decision 1 (the offline plane as built), decision 2 (one ingest
  implementation; in-process ingest is not for self-service), decision 3's withdrawal of
  the Go embedding-router and its point that the ingest/query bulkhead is an isolation
  property, not a language property; decision 4's mandate that `contracts/` and
  `conformance/` gate every API change; decision 5 (ML core in Python behind HTTP), decision 6 (two entry points for user work),
  and the factual findings in its context section.

From **ADR-0001** (already superseded by ADR-0006): its online-plane ownership of the
gateway, tenancy, quota, retrieval fan-in and store clients by Go is in effect reinstated,
on different grounds than it gave. Its Go embedding-router sidecar stays withdrawn, and its
expectation of better single-query latency is not adopted. Its table entry that fixed and
token chunkers "become Go-able" is not adopted: chunkers stay Python CWL steps.

## Consequences

- **The 16 read operations do not make a servable tenant.** The UI and the ctl call write
  and admin routes Go will not have in phase 1, so the interim is a path split or
  comparison-only. Whether the gateway and ctl renderer can express a per-path split was
  not established and is needed before any tenant serves reads from Go.
- **Authorization parity is the largest risk.** 404-versus-403 rules, confinement,
  shared-scope widening and the fail-open/fail-closed asymmetries are about 1,800 lines of
  Python; a port can pass the conformance suite and still be wrong on a combination it
  lacks. Generated matrix tests and independent review are required.
- **Result order under ties** (Elasticsearch tie order, float32 renormalisation) can make a
  correct port look wrong in a comparison run, or hide a wrong one.
- **Dormant collections:** Go phase 1 answers 503 where Python starts a restore, a
  regression for the first caller on tenants with eviction enabled.
- **Switching back to Python is not free of writes:** Python's boot-time repair
  (`fail_interrupted`, backfills, `ensure_collection`) still runs, and a switch from Go to
  Python while GoWe jobs are in flight marks them failed in a SQLite job store.
- **Shared SQLite files:** WAL files and OS-account ownership must work for both
  processes on the same files.
- **Registry reload** is new in Go; a stale Go registry would 404 a collection Python just
  created.
- **422 bodies** cannot match FastAPI's text exactly; clients and tests that depend on the
  message text must be found.
- **Two definitions of settings exist until Python is retired;** a parity test against
  `config.py` holds them together, and the single definition is a gain only at the end.
- **Graph and grading stay Python-served** for as long as they are not ported, so the
  Python API cannot be removed while a tenant uses them.
- **Documentation changes now:** `CLAUDE.md` stops asking for every API change in both
  trees, and `STATUS.md` stops describing the Go API as a peer implementation.

## Alternatives considered

- **Keep ADR-0006 and wait for a trigger.** Rejected by the owner: the triggers measure
  single-query latency, which this move does not claim to improve.
- **Grow the existing scaffold.** Rejected: 19 of its 30 operations are placeholders, and
  its config reader reads keys Python does not have (`POSTGRES_URL`, `FAISS_SIDECAR_URL`).
- **Run more Python processes per tenant.** Addresses concurrency but not parsing on the
  query path's process, the duplicated settings definition, or the conda dependency.
