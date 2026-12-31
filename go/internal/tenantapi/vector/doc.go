// Package vector is the Go tenant API's Qdrant client (plan step P13): a
// hand-written REST client over net/http for the four read endpoints the
// read path needs, plus an empty in-process backend.
//
// Source of truth: python/ragstack/stores/qdrant.py (QdrantVectorStore.search,
// get_chunks, count_tenants, healthcheck, collection_health, _build_filter,
// _point_id, _chunk_from_payload, _failure_kind), store_routing.qdrant_url_for
// and api/deps.py (_build_vector_store, _vector_store_for).
//
// # Requests
//
// Every request body is byte-equal to what qdrant-client 1.18 (pydantic-core
// serialisation, model field order, unset and None fields omitted) sends for
// the same call; testdata/python_captures.json holds the Python bytes and
// testdata/gen_python_captures.py regenerates them. The bodies are written by
// hand (pyjson.go), not by encoding/json, because pydantic-core formats floats
// and escapes strings differently (1e+16, 0.00001, raw U+2028, \u001f).
//
//	search      POST /collections/{c}/points/query
//	            {"query":{"nearest":[...]},"filter":F,"params":{"hnsw_ef":N},
//	             "limit":K,"with_vector":false,"with_payload":true}
//	get_chunks  POST /collections/{c}/points
//	            {"ids":[...],"with_payload":true,"with_vector":false}
//	count       POST /collections/{c}/points/count?timeout=5
//	            {"filter":F,"exact":true}, then only on a timeout
//	            POST /collections/{c}/points/count?timeout=5 {"filter":F,"exact":false}
//	info        GET  /collections/{c}
//	health      GET  /collections
//
// F is {"must":[...],"must_not":[...]} with must_not omitted when empty, each
// condition {"key":K,"match":{"value":V}} or {"key":K,"match":{"any":[...]}}.
//
// # The tenant seam
//
// Every operation that reads points (Search, GetChunks, CountTenants) takes a
// filters.Scoped as a positional argument and builds its filter only from
// Scoped.Clauses(), returning that error (filters.ErrUnscoped for the zero
// Scoped) before any byte is sent. There is no exported type, function or
// field that accepts a raw filter, a map or a request body, so a point read
// without the tenant clause cannot be expressed through this package. Info
// (whole-collection counters) reads no points and is for admin stats and
// health only, never a reader's count (Python's count_tenants warning).
//
// A handle is built for one registry entry (Backend.Collection(entryID,
// physical)) and a Scoped is made for one entry (filters.Readable's
// CollectionID). Every point read first runs Scoped.For(entryID): a Scoped
// made for another entry is filters.ErrWrongCollection and nothing is sent.
// Entry ids are compared, never physical names, so the check also holds
// between two entries that share a physical collection.
//
// # Routes and keys
//
// Pool holds one http.Client per distinct base URL: QDRANT_URL and every
// value of QDRANT_COLLECTION_ROUTES, keyed by PHYSICAL collection name. Every
// endpoint gets the same QDRANT_API_KEY in the "api-key" header, as
// _vector_store_for builds every routed store with settings.qdrant_api_key
// (plan Q7). The key is a settings.Hidden and is revealed only when a request
// header is set.
//
// # Deadlines and errors
//
// Every call runs under a deadline: context.WithTimeout of Config.Timeout
// (QDRANT_TIMEOUT; 0 = DefaultTimeout, 5 s, httpx's default, see
// python/ragstack/config.py:122-128) on top of the caller's context, so the
// earlier of the two wins and a store that never answers cannot block a
// caller whose context has no deadline. The exact count is further bounded
// at 5 s (_COUNT_TIMEOUT_S) and sends ?timeout=5; only its timeout (KindTimeout,
// Qdrant's 408, or a Qdrant 5xx whose error says "timed out"; not the
// caller's deadline) is answered with the estimate,
// under the same bound, and every other failure of the exact count is returned. The default transport is a
// clone of http.DefaultTransport with MaxConnsPerHost 100 and
// MaxIdleConnsPerHost 20 (httpx's default Limits; no QDRANT_* setting names
// them) and ResponseHeaderTimeout equal to the per-call timeout. Failures are *Error with a Kind (timeout, unreachable,
// not found, bad request, upstream, protocol, canceled) and Reason() in
// Python's STORE_FAILURE_KINDS (timeout|unreachable|error). Error text names
// the operation, the collection and the HTTP status; it never carries a
// vector, a filter key or value, a response body or the API key.
//
// # Replies
//
// Redirects are never followed (CheckRedirect returns ErrUseLastResponse, as
// Python's httpx client has follow_redirects=False): a 3xx is a KindUpstream
// error and its body is never decoded, so neither the api-key nor a vector
// or filter is re-sent to another host. The status is checked before any
// body is read; a non-2xx body is read at most 64 KiB and discarded; a 2xx
// body above Config.MaxReplyBytes (DefaultMaxReplyBytes, 32 MiB) is a
// KindReplyTooLarge error, never a silent truncation. Decoding is strict:
// keys are case-sensitive, numbers are unquoted JSON numbers, a count is
// >= 0, trailing data is refused, and Info requires the fields it reports.
//
// Search re-checks each point's payload tenant_id against the scope's
// Tenants() when the payload carries the field; a point outside the scope
// is dropped and reported through Config.OnScopeDrop (the request still
// succeeds). Python's search does not do this; GetChunks keeps Python's
// payload_matches re-check. Neither changes a byte sent.
//
// # Collection names
//
// A physical collection name must come from the registry Entry, never from
// request data. Pool.Collection also refuses "", ".", "..", and any name
// holding '/', '\\' or a control character, as defence in depth.
//
// # Known parity differences (no behaviour change intended)
//
//   - A lone surrogate (or any invalid UTF-8) in a string sent to Qdrant is
//     written as U+FFFD; Python raises (UnicodeEncodeError from
//     pydantic-core / httpx) and the request fails. Go strings from
//     encoding/json never hold one, so this is reachable only from a caller
//     building a Go string by hand.
//   - Go is stricter than _build_filter on two filter shapes: an empty
//     filter dict (Python returns filter=None and sends an UNFILTERED read)
//     and a filter holding only must_not conditions (Python sends
//     {"must_not":[...]} with no tenant clause). Both are unreachable as a
//     filters.Scoped, whose Clauses always carry the tenant condition, and
//     appendFilter refuses an empty must with filters.ErrUnscoped.
//
// This package does not log.
package vector
