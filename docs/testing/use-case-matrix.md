# Use-case test matrix

**Status:** second draft, 2026-08-26. Written after the personal-collections live validation, in
which six defects reached live infrastructure that the whole test suite did not catch — seven, with
#419/#420, found days after the first draft and by the same method. Revised
after #416, #418, #421, #423 and #424 landed — rows they closed are marked, rows they only
half-closed are demoted rather than ticked. Counts re-measured on `main` at `059666b`.

## Why this exists

The suite is not small and it is not bad. It is aimed at the wrong axis.

| layer | test functions | collected | what it proves |
|---|---|---|---|
| `python/tests/{unit,api,ingestion}` | 2,311 | 2,726 | a function or a route behaves, in isolation |
| `python/tests/eval` | 176 | 202 | a retrieval/eval helper behaves |
| `python/tests/integration` | 9 (5 files) | 9 | a CWL step runs |
| `python/tests/perf` | 35 (20 files) | 29 under `-m perf` | a budget holds (#355) |
| `conformance/` | 73 | 104 | responses match the contract |

(The Python rows sum to 2,531 of the tree's 2,539 functions; the other 8 are
`python/tests/test_document_registry.py`, which sits at the top level.)

*How counted:* "test functions" is `def test_` / `async def test_`; "collected" is
`pytest --collect-only -q`, which is larger wherever a test is parametrised. The first draft's
"2,485 unit/API tests" was the function count for the **entire** `python/tests/` tree at the time
(`2778813`) — not for `{unit,api,ingestion}`, which was 2,257 — and it double-counted the
`integration` and `perf` rows listed beside it. "73 conformance" was the function count; the
collected count was 104 then and is 104 now. Re-measure both before quoting them.

Every one of those asks *"does this call behave?"*. **None of them asks *"can a user get their
work done?"*** — a sequence of calls, in order, where each step's real side effects are the next
step's input. Every defect below was found by a person doing the sequence by hand:

| defect | what it was | why the suite missed it | now |
|---|---|---|---|
| #414 | the **second** upload into a collection is a hard 500 | nothing ever uploaded twice | fixed (#416) |
| #408 | folder metadata silently not persisted | the fake accepted what the real service discards | fixed (#416) |
| #415 | a failed upload wedges all ingest for 6 h | no test asserts recovery *after* a failure | part-fixed (#418) |
| #407 | a dev ingest wrote to **production** stores | the workflow's defaults were never exercised | open |
| GoWe#172 | every delivered archive was byte-corrupt | nothing read an artifact back and verified it | fixed |
| #404 | the graph driver was installed nowhere | tests import it; the deployed image never had it | open |
| #419/#420 | a user's every question 404'd, and the UI named a collection it was not querying | **every test caller could read the tenant default** — the branch was unreachable, not unasserted | fixed (#421/#423/#424) |

Four patterns repeat, and they are what this matrix is designed to break:

1. **Step two is never taken.** Create-then-create, upload-then-upload, fail-then-retry.
2. **A fake encodes a contract the real service does not honour.** A test double that accepts
   what the live service rejects proves nothing. Doubles must encode *observed* behaviour.
3. **The artifact is never read back.** "The writer reported success" is not evidence; the
   engine reported `delivered` while shipping corrupt bytes.
4. **There is only ever one kind of caller.** #419 was not a missing assertion — the branch was
   *unreachable* in every suite, because no test principal existed who could not read the tenant
   default. See **Persona** below.

## How to read the matrix

**Layer** — where a case can honestly live:
`F` fake/unit (Python or frontend) · `C` conformance (HTTP, contract-shaped) · `L` live (real
stores, engine, Workspace). Dot-joined means the case needs **each** listed layer; a row missing
one of its own layers is at best ⚠️. Prefer the cheapest layer that can actually fail. A case
marked `L` genuinely cannot be proven below it — that is a claim to defend, not a default.

**State** — ✅ covered · ⚠️ partial · ❌ absent.

**Bold** — on the use case or in its note — marks a case that reached live infrastructure as a
defect.

**Persona** — a journey is only covered once it is proven for **each persona that will take it**.
Where more than one does, the row's State is the **weakest** of them: a ✅ that holds only for P1
is a ⚠️. This is not a licence to demote every row — most rows have exactly one persona, and only
rows whose behaviour actually *branches* on the caller are audited against the list.

| | Persona | Readable set | Not | Why it exists |
|---|---|---|---|---|
| **P1** | `owner` | owns what it uses; **can** read the collection the registry pointer names | — | the caller every test was written for |
| **P2** | `caller_without_default_access` | **exactly one** collection, which is **not** the registry pointer's target; no shares | not admin; target not `public`; no `TENANT_COLLECTIONS` allowlist; auth configured | **the #201 default new-user state**, not an edge case. #419/#420 were invisible until a live user landed in it |
| **P3** | `caller_with_nothing` | empty | as P2 | a P2 in the seconds before provisioning; the `default: ""` case (#421) |
| **P4** | `admin` | everything, via the authz bypass | — | must never be the *only* persona a row is proven with — the bypass hides exactly what P2 and P3 find |

P2's four "not"s are load-bearing: an admin bypasses `authz.resolve_access` entirely, a
`public` target is readable by everyone, a `TENANT_COLLECTIONS` allowlist takes a different
branch, and with auth unconfigured `api/access.py::filter_readable` is a no-op — any one of them makes a P2 test vacuous. Reference
implementations: `python/tests/api/conftest.py:215` (pytest fixture, which asserts its own
preconditions) and `frontend/src/lib/collectionFixtures.ts` (`LISTING_WITHOUT_DEFAULT`).
P2 **is now expressible in `conformance/`** (#405, `conformance/test_persona_p2.py` +
the `caller_without_default_access` fixture in `conformance/conftest.py`). It was not
until then: the suite's only principal axis was *role*, because `run_authz_keyed.sh` wired
its "non-admin" key to the **same value** as the primary — two names, one principal. The
keyed runner now provisions four distinct keys with four distinct subjects and revokes the
`public` read grant on the registry pointer's target, so P1 (can read it) and P2 (cannot)
are genuinely different callers. Run it with `make test-conformance-keyed`.

The conformance fixture asserts the same four "not"s the Python one does, over HTTP —
including the allowlist one, via `GET /v1/stats/tenants`'s `restricted_to` (`null` =
unconfined). A precondition that is *claimed but false* fails the run; only a missing
credential skips, and the runner fails on those too, because it provisioned them itself.

---

## A. Identity and access

| # | Use case | Layer | State | Note |
|---|---|---|---|---|
| A1 | Sign in with a BV-BRC token; a user row appears on first auth | C·L | ✅ | `conformance/test_identity.py` |
| A2 | An expired/invalid token is refused everywhere, including mid-job | F·L | ⚠️ | mid-job expiry unproven |
| A3 | A read-only service account cannot create a collection | F·C | ✅ | #287. C leg closed by #405: `conformance/test_create_gate.py`, run against a second boot with `ALLOW_USER_COLLECTION_CREATE=false` — a non-admin create is 403 **and names the switch**, an admin create still succeeds. Note the refusal mechanism is that deployment-wide switch, not the service account: `POST /v1/admin/service-accounts` registers an identity but **mints no credential**, so conformance has nothing to call with |
| A4 | Job status is not readable across tenants | F·C | ✅ | #130; C leg closed by #628: `conformance/test_job_scope.py` under `make test-conformance-keyed`. Every keyed principal maps to its own subject, so P2 and B are both foreign to P1: P1 uploads, P1 and admin read the real status, P2 and B read `unknown` byte-identical to a missing id. Skips (absence, not credential) on an impl without `POST /v1/ingest/upload` — the Go tenant API alone in phase 1 |
| A5 | An API-key admin cannot perform a gowe ingest (needs a bearer) | F | ❌ | surfaced by #415; undocumented |

## B. Collection lifecycle

| # | Use case | Layer | State | Note |
|---|---|---|---|---|
| B1 | Create a collection with the server default build spec | C | ✅ | |
| B2 | Create a **second** collection; both usable | C | ⚠️ | "step two" |
| B3 | Create at the per-owner quota → refused (#384) | F·C | ⚠️ | not exercised at the boundary live |
| B4 | Create at the tenant's active bound → evict one or 507 (#379/#397) | F·L | ⚠️ | |
| B5 | Re-create an id that was purged → clean, no stale state | C·L | ❌ | **the archive folder outlives the purge** |
| B6 | `default` resolves as a pointer (#390), for a caller who **can** read the target (P1) | F·C | ✅ | `test_default_pointer.py`; conformance asserts `default ∈ collections[]` |
| B6a | **…and for one who cannot (P2): listing and query agree on the target** | F·C·L | ✅ | #419 fixed (#421/#423), live-verified; C leg closed by #405 — `test_p2_advertised_default_is_readable_and_is_not_the_pointer` (the listing advertises an id P2 can use) and `test_p2_omitted_collection_is_not_the_419_404` (the implicit query agrees) |
| B7 | Rename / transfer; shares follow correctly | F·C | ⚠️ | #281 open |

## C. Ingest — the sequence that broke

| # | Use case | Layer | State | Note |
|---|---|---|---|---|
| C1 | Upload a batch; job completes; chunks in both legs | C·L | ⚠️ | C leg partly closed by #630: `conformance/test_job_scope.py` (`make test-conformance-keyed`) has P1 upload `sample_small.txt` into a collection it owns and confirms the job's status is readable by P1/admin only, `unknown` to P2/B. Completion is now awaited and `failed` is refused (#644), so 'job completes' is proven on the C leg; chunks are still not read back from either leg by conformance, so 'chunks in both legs' remains unproven. Also missing: a multi-file upload, an upload into the `default` collection as a non-admin, and size/limit bounds — `test_upload_hardening.py` (#377) is F-only, not C |
| C2 | **Upload a second batch into the same collection** | F·C·L | ⚠️ | #414 fixed (#416), F-tested and live-proven; the C leg is blocked on C1 |
| C3 | Upload a third and fourth batch; versions 1..n all replayable | L | ❌ | only n=2 proven |
| C4 | A second upload while one is in flight → 429, not corruption | F·C | ⚠️ | #377 (`single_inflight_ingest`); `test_upload_hardening.py` — conformance sends no 429 |
| C5 | **After a failed upload, the next upload is admitted** | F·C | ⚠️ | #418 landed W1–W3 (`test_ingest_job_terminalization.py`); #415 open for W4–W10; C leg blocked on C1 |
| C6 | Owner cancels their own stuck job | C | ❌ | endpoint still does not exist (#415) |
| C7 | Oversized file / too many files / wrong content type → refused | F·C | ⚠️ | #377, `test_upload_hardening.py`; C leg blocked on C1 — conformance sends no upload to refuse |
| C8 | A scanned, text-free PDF fails its item without sinking the batch | F·L | ✅ | #382 |
| C9 | Ingest at the chunk cap → whole job refused, nothing partial | F·L | ⚠️ | never fired live |
| C10 | The submission always carries explicit store targets | F·C | ❌ | **#407 — the defaults still point at production** |
| C11 | Ingest survives an engine restart mid-job | L | ❌ | |

## D. The archive — read it back, always

| # | Use case | Layer | State | Note |
|---|---|---|---|---|
| D1 | An archive is written after every ingest and delete | L | ✅ | |
| D2 | **Every file's sha256 matches its manifest, on the downloaded copy** | L | ✅ | caught GoWe#172 |
| D3 | Folder metadata is readable back and names the format | L | ✅ | #408 fixed (#416), verified live |
| D4 | A corrupt or truncated archive is **refused** on restore, not warned | F·L | ⚠️ | fake-tested; never live |
| D5 | A manifest whose spec hash differs from the registry is refused | F | ✅ | |
| D6 | A user editing their own archive folder cannot corrupt a restore | F·L | ⚠️ | the folder is user-writable by design |

## E. Dormancy and restore

| # | Use case | Layer | State | Note |
|---|---|---|---|---|
| E1 | Evict → dormant; queries answer 503 + Retry-After | F·C | ⚠️ | #376; F only — conformance's only eviction call is `dry_run`, so no collection is ever dormant there. **Unchanged by #405**: this needs a real eviction, not a second principal |
| E2 | **Cold restore rebuilds a dormant collection; counts match** | L | ❌ | built, never run live |
| E3 | Restore replays versions in order, tombstones included | F | ⚠️ | |
| E4 | Evict → restore → query returns the same results as before | L | ❌ | the round trip |
| E5 | Restore at the active bound evicts or 503s, never exceeds | F | ✅ | #397 |
| E6 | An evicted collection's triples survive (they are not archived) | F | ✅ | deliberate interim — `ops/evict.py` does not pass a graph store because the archive has no triples leg. #380 (open) tracks the delete, gated on #350 |

## F. Using the collection

| # | Use case | Layer | State | Note |
|---|---|---|---|---|
| F1 | Query a named collection I can read; results are mine only | C | ✅ | the refusal half is proven as P2 since #405 — `test_p2_query_naming_the_pointer_target_is_refused` (create as A, call as B → **404**, never 403: a 403 would be an existence oracle) and `test_p2_private_collection_is_invisible_to_another_non_admin` (the other direction). The *results* half stays an L-layer claim — the self-booted run has no corpus |
| F2 | Fused query across N readable collections, capped (#395) | C | ⚠️ | #395; the readable-set filter is untested — the conformance caller can read everything |
| F3 | A shared collection reports a correct count (#396) | C | ✅ | #274 |
| F4 | Prev/next expansion returns neighbours, ranking unchanged (#385) | C | ✅ | |
| F5 | Retrieval quality on a small library is not degraded | L | ⚠️ | #200 — gate inconclusive |
| F6 | **Omitting `collection` serves the id `GET /v1/collections` advertised as `default`** | F·C·L | ⚠️ | #419 fixed (#423), live-verified against the affected user; `test_default_collection_resolution.py`. C leg landed with #405 for `/v1/query`, `/v1/retrieve`, `/v1/chunks` and the listing — **but `GET /v1/documents` still resolves the GLOBAL registry pointer** (`routers/documents.py::list_documents`), so P2 cannot list documents at all and is told about an id it was never shown. #450, pinned as a `strict` xfail in `test_persona_p2.py::test_p2_can_list_documents`; `api/default_collection.py` already names documents.py as an unfixed drift site |
| F7 | **The UI's collection chip names the collection the request actually targets** | F | ✅ | #420 fixed (#424) — `collectionTarget.ts`, one function feeds both label and request body |

## G. Deletion

| # | Use case | Layer | State | Note |
|---|---|---|---|---|
| G1 | Purge removes registry, vectors, text, graph, manifest | C·L | ✅ | C proves the registry leg (create→`?purge=true`→gone from listing, admin-gated); the physical legs are the L claim |
| G2 | Purge does **not** remove the owner's Workspace archive | L | ✅ | deliberate |
| G3 | Deleting documents writes a tombstone; restore replays it | F | ⚠️ | |
| G4 | Purge of a shared-store collection refuses (#228) | F | ✅ | |

## H. Deployment — where three of six defects lived

| # | Use case | Layer | State | Note |
|---|---|---|---|---|
| H1 | The deployed worker image can import every configured backend | L | ❌ | **#404 — tests import it, the image never had it** |
| H2 | Workers start with their env and secret files | L | ✅ | #412 |
| H3 | A tenant's config never resolves to another tenant's stores | F·L | ❌ | **the #363/#369/#392/#407 family** — see H5, the harness's own instance |
| H3a | **The harness proves which code it ran and which stores it touched** | F | ✅ | #432 — see below |
| H4 | An API restart leaves no job stranded | F | ⚠️ | `jobstore.fail_interrupted` — scope unverified |

### H3a — the harness is itself an H3 instance (#432)

Everything else in this document is evidence only if the suite that produced it
imported *this* code and touched no live store. Twice it did neither:

- `pytest` resolved `ragstack` through the conda env's editable install to
  `/rag/repos/ragstack/python` — a legacy **production** checkout — whenever the
  CWD was not `python/`. `make test-conformance-authz` did that on every run,
  because its runner booted uvicorn before it `cd`'d, so the one keyed
  conformance invocation in the repo had been contract-testing production code.
- `tests/integration/test_elasticsearch.py` defaulted to `http://localhost:9200`,
  the production cluster, and created and deleted indices there during
  unattended full-suite runs.

Closed at the **F** layer, in the shape the rest of this table asks for — a
precondition that is claimed but false *fails*, loudly, naming both sides:

| what | where |
|---|---|
| import-origin guard: `ragstack.__file__` must be under the rootdir, else `pytest.UsageError` naming both paths (escape hatch `RAGSTACK_TEST_ALLOW_FOREIGN_IMPORT=1` warns) | `python/tests/conftest.py` |
| meta-tests proving the guard fails *loudly* — subprocess, exit code **and** message text | `python/tests/unit/test_harness_guard.py` |
| ES is opt-in via `RAGSTACK_TEST_ES_URL`; unset skips, and the old `TEST_ES_URL` name is not honoured so a stale export cannot re-arm it | `python/tests/integration/test_elasticsearch.py` |
| Postgres is opt-in via `RAGSTACK_TEST_PG_DSN` (old `TEST_PG_DSN` inert); unset skips; a DSN whose database is on the denylist (`ragstack`, `postgres`, the templates, plus `RAGSTACK_TEST_PG_DENY`), whose name lacks `test`/`scratch`, or that resolves through a connection service *fails*; each test runs in a throwaway schema | `pg_test_dsn` in `python/tests/conftest.py`; `python/tests/unit/test_pg_test_dsn_guard.py` |
| dead-port environment for every child process that can reach a `config.py` URL default | `python/tests/pinned_env_support.py` |
| `PYTHONPATH` pin, pre-boot import-origin assertion, and dead-port pins for the self-booted conformance servers | `conformance/boot_env.sh` |

**Running the Postgres tests.** Point `RAGSTACK_TEST_PG_DSN` at a scratch
server and a database you created for the purpose, and run from `python/`:

```bash
RAGSTACK_TEST_PG_DSN=postgresql://USER:PASS@HOST:PORT/ragstack_test \
  pytest -q $(grep -rl pg_test_dsn tests/unit tests/integration)
```

(The Postgres tests are exactly those that take the `pg_test_dsn` fixture; the
whole suite with the variable set runs them too.)

Before any connection the fixture fails the test unless all of these hold:
the DSN is a `postgresql://` URL with no `service` query key and `PGSERVICE`
unset; the database name is not on the denylist (`ragstack`, `postgres`,
`template0`, `template1`, plus the comma-separated `RAGSTACK_TEST_PG_DENY`;
case-insensitive, whole name); and the name contains `test` or `scratch`
(case-insensitive). The last rule is what keeps per-tenant databases out —
`new-tenant.sh --postgres` names them after the tenant, so no list can. The
guard is a second line of defence: the server should still be one you own.
CI's integration job points it at its own `postgres:16` service
(`ragstack_test`). There is no other Postgres opt-in: the store tests that once
read a raw `RAGSTACK_TEST_POSTGRES_DSN` now take the fixture too.

Residual, deliberately: the guard covers pytest-mediated runs only — `python
scripts/…` outside `python/` can still import the wrong tree, which is why the
dev conda env's editable install is also being removed as an ops step.

---

## What to build first

Ordered by evidence, not by ease.

1. **C10 + H3 — "a default must never resolve to production."** Four occurrences (#363, #369,
   #392, #407), **all four still open**. Make store targets required inputs with no default, and
   add a test asserting that a submission built for a tenant carries *that tenant's* URLs. This is
   the highest-value test in the repo and it does not exist.
2. **C1 — make conformance actually upload a file.** Conformance is the contract gate and it has
   never sent a multipart body. This is now the single blocker on the `C` leg of C2, C4 *and* C5:
   three rows sit at ⚠️ waiting on it, and every one of them is a defect that already shipped.
3. **A second principal in `conformance/` — P2, and a second tenant.** The suite has one credential
   and one tenant, so **B6a, F6, F1, F2, A3 and A4** are all held below ✅ by the same missing
   fixture. `test_authz.py:122-128` already admits it in a comment ("needs a two-tenant fixture
   this single-tenant probe harness doesn't have"), and `test_collections.py:118` skips rather than
   asserts for the same reason. #419 was found by a user and not by a test for exactly this reason.
4. **C6 — the cancel endpoint, and the rest of #415.** #418 closed the lockout (W1–W3); W4–W10 and
   the owner-facing cancel are still open, so C5 has no recovery path a user can drive.
5. **E2 + E4 — the restore round trip.** The archive exists to be restored; that has never happened.
6. **B5 — re-create after purge.** The archive folder survives a purge by design, so a re-created
   collection meets a folder it did not make. Nothing tests that.
7. **H1 — image capability check.** A one-line import probe per configured backend, run against the
   *deployed* image, would have caught #404 before it blocked a phase.

**Off this list since the first draft:** the second-upload defect (#414/#408, closed by #416) and
the ingest lockout's terminalisation half (#415 W1–W3, closed by #418). Neither was on the list
because it was ranked — both were fixed under their own issues. That is the honest reading of this
ranking's limits: it ranks *journeys*, so it cannot see a hole that lives on the persona axis.
#419/#420 were the largest such hole and this list did not contain them at any position.

## Rules this matrix encodes

- **A test double must encode observed behaviour of the real service, including its refusals.**
  The Workspace fake that accepted dotted keys is why #414 shipped.
- **Read the artifact back.** Never accept the writer's report as evidence.
- **Always take step two.** Most of these defects are invisible on the first call.
- **A row proven only as P1 or P4 is not proven.** Where behaviour branches on who is calling, the
  second caller is a step in the journey exactly as much as the second upload is. #419 sat behind
  that branch in every layer at once, which is why nothing below a live user could see it.
- **Prefer the cheapest layer that can fail.** `L` is a claim that a case cannot be proven below
  it — defend it or move the case down.
- **Re-measure the counts before quoting them.** The first draft's did not survive contact with
  `pytest --collect-only`.
