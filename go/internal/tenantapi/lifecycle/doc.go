// Package lifecycle is the collection lifecycle gate and the last-access
// tracker of the Go tenant API (plan 4.3.10 and 4.4, step P11). It ports
// python/ragstack/api/lifecycle.py (LifecycleGate.enforce) and
// python/ragstack/collection_store.py (AccessTracker, touch_accessed).
//
// # The gate
//
// Gate.Check answers whether a request on a collection may proceed, from the
// registry Entry's state (state table: Gate.Check). It never writes and never
// starts a restore: where Python would compare-and-set dormant -> restoring
// and submit a GoWe workflow, or reset an orphaned `restoring` row, the Go
// API answers the 503 Python gives when it has no restore workflow (plan
// risk R4). The gate can memoise the registry lookup per id for a TTL,
// misses included, as Python does (GateConfig.CacheTTL), but the Go API runs
// it with the cache OFF: its lookup is registry.Store.Lookup, the snapshot
// behind a change-token check, which already costs no read while the
// registry is unchanged and is current as of the call. So a state change
// made by Python (dormant, restoring, lost, or back to active) decides the
// next Go request; COLLECTION_STATE_CACHE_SECONDS is not applied by Go.
//
// # The tracker and the one write
//
// `last_accessed_at` is the LRU key of Python's eviction policy
// (python/ragstack/ops/evict.py lru_stamp): the least recently used ACTIVE
// collection with a current archive is the one made dormant. A collection the
// Go API serves must therefore be stamped, or it looks idle; and the stamp
// must be written so that it can never damage the registry Python owns.
//
// Tracker.Touch records, in memory, the time a collection was served (a map
// insert under a mutex: no I/O on the request path; the map is bounded).
// Tracker.Flush, every COLLECTION_ACCESS_FLUSH_SECONDS and at shutdown, hands
// the pending touches to a Writer. With no Writer the tracker only counts.
//
// The only Writer is SQLiteWriter, and it exists only when
// GO_REGISTRY_TOUCH_ENABLED=true (default FALSE) and
// COLLECTION_STORE_BACKEND=sqlite (WriterFromSettings). Otherwise the Go API
// writes no registry file at all. Per flush it:
//
//  1. checks the database file (exists, regular, owned by this account,
//     readable and writable, directory writable); never creates it (mode=rw);
//  2. opens ONE connection with WriteDSN: mode=rw, _txlock=immediate,
//     busy_timeout(10000). No journal_mode, no synchronous, no other PRAGMA
//     that changes the file; no DDL, ever;
//  3. reads `PRAGMA journal_mode` and refuses unless it is "wal" (the mode
//     Python sets; Go never sets it);
//  4. BEGIN IMMEDIATE (waits up to the busy timeout for Python's writer);
//  5. runs the registry reader's shape check and refuses a table with a
//     trigger;
//  6. executes TouchSQL once per touched id (at most MaxBatch), each a single
//     UPDATE whose WHERE clause holds every condition, so nothing is decided
//     from a value read earlier;
//  7. commits, closes the connection and the handle.
//
// Any failure skips the flush: nothing is written, the touches stay pending
// for the next flush (bounded; the oldest are dropped and counted), one
// warning is logged for that flush, and no request is affected.
//
// TouchSQL differs from Python's statement
// (`UPDATE collections SET last_accessed_at = ? WHERE id IN (...)`,
// collection_store.py _touch_sync) in three deliberate, narrowing ways:
//
//   - it never lowers a value: a row whose stamp (in Python's format) is
//     already >= the new one is left alone. Python's own later touch
//     therefore always survives Go's;
//   - it skips rows whose state is dormant, restoring or lost. Python checks
//     the state only in its 5 s cache before queueing the touch, so its
//     statement can stamp a row up to a flush interval after it went dormant;
//   - the value is the time of the last request Go served, not the time of
//     the flush (Python stamps every id of a batch with the flush time). The
//     Go value is never later than Python's would be, and is at most one
//     flush interval earlier.
//
// The stamp is Python's `datetime.now(UTC).isoformat()` text (FormatStamp).
// For such strings byte order is time order, which is what lets the UPDATE
// compare in SQL; a stored value in any other shape is overwritten, as
// Python would.
//
// Closing a read-write connection on a WAL database may checkpoint the WAL
// into the database file and remove the -wal when it is the last connection.
// That is what every Python store connection does too (one connection per
// operation) and is accepted for this writer; it is the reason the READERS
// use mode=ro (sqliteread). It also means this writer must run as the account
// that owns the registry, which step 1 enforces.
//
// The JSON registry's lifecycle sidecar and a Postgres registry are never
// written by Go (plan 4.4 point 3).
package lifecycle
