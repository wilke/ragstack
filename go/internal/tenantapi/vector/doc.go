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
//	            {"filter":F,"exact":true}, then on ANY error
//	            POST /collections/{c}/points/count {"filter":F,"exact":false}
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
// The caller's context is the deadline. Config.Timeout (QDRANT_TIMEOUT) is
// an upper bound on a single call, never a default that extends the
// context; the exact count is further bounded at 5 s (_COUNT_TIMEOUT_S) and
// sends ?timeout=5. Failures are *Error with a Kind (timeout, unreachable,
// not found, bad request, upstream, protocol, canceled) and Reason() in
// Python's STORE_FAILURE_KINDS (timeout|unreachable|error). Error text names
// the operation, the collection and the HTTP status; it never carries a
// vector, a filter key or value, a response body or the API key.
//
// This package does not log.
package vector
