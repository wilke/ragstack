// Package text is the Go tenant API's text store (plan step P14): a REST
// client for Elasticsearch over net/http, with no SDK, plus the memory-empty
// backend. It reads only; it never creates, maps or writes an index.
//
// Source of truth: python/ragstack/stores/elasticsearch.py
// (ElasticsearchTextIndex: _build_query, _text_clause, search, count_tenants,
// list_documents, get_symbol_glossaries, healthcheck, _failure_kind),
// stores/memory.py (InMemoryTextIndex), documents.py (cursor codec,
// document_from_chunk_metadata), store_routing.es_url_for and
// api/deps.py:_build_text_index_for.
//
// # The tenant seam
//
// Every read takes a filters.Scoped, the only value that carries a tenant
// clause, and builds its query from Scoped.Clauses() (and, for the
// glossary ids, Scoped.Tenants()); an error there is returned before any
// I/O. There is no exported function or method that takes a raw filter map,
// a tenant list or a query body, so an unscoped search, count, listing or
// lookup cannot be expressed through this package: the zero Scoped is
// refused (filters.ErrUnscoped, wrapped) and nothing is sent. A Store is
// built for one registry entry (Pool.Store(entryID, index)) and every read
// first runs Scoped.For(entryID): a Scoped made for another entry is
// filters.ErrWrongCollection (wrapped) and nothing is sent. Entry ids are
// compared, never index names, so the check also holds between two entries
// that share an index. Python's
// listing and count take a tenant list and build the same single terms
// clause; here that list is a Scoped of the empty filter, which yields the
// same bytes.
//
// # Bytes on the wire
//
// Request bodies are byte-equal to elasticsearch-py 8.19's: the method,
// path (index quoted like urllib.parse.quote(index, ",*")), query string,
// Content-Type and Accept (the compatible-with=8 media type), Authorization
// ("ApiKey <key>") and the JSON body, with Python's key order and Python's
// json.dumps(ensure_ascii=False) escaping. testdata/gen_python_requests.py
// records them from the Python code; the golden test replays them. Not
// reproduced: User-Agent and x-elastic-client-meta (client identity), and a
// lone UTF-16 surrogate in a query or filter string, which Go cannot hold
// (it becomes U+FFFD) where Python sends surrogatepass bytes.
//
// # Index names
//
// Pool.Store takes a physical index name that must come from a registry
// Entry (Entry.ESIndex()), never from request data. It refuses, with an
// *IndexNameError (errors.Is ErrIndexName), any name Elasticsearch would
// read as several indices ("*", "_all", "a,b", "ragstack*", a remote
// "cluster:index") or would refuse ("..", upper case, a leading '-', '_' or
// '+', ...): see ValidateIndexName. OptionsFrom and NewPool apply the same
// rule to every ES_COLLECTION_ROUTES key.
//
// # Credentials
//
// A configured base URL is an Endpoint, which keeps any userinfo in an
// unexported field and prints redacted under every fmt verb; Pool formats
// itself without its fields; URLFor and Error.URL carry the URL without
// userinfo; the API key and basic-auth header are settings.Hidden.
//
// # Errors
//
// Every failure after the request is built is an *Error with a Kind:
// timeout, unreachable and store (5xx / non-JSON body) are what Python
// reports as StoreUnavailable (Unavailable, Reason); index-not-found,
// too-many-clauses, bad-request, rejected, bad-response and too-large are
// not. Error text holds the operation, index, URL without userinfo, kind,
// status, the ES error type and the timeout bound: never query text, filter
// values, credentials or ES "reason" strings. The package does not log.
//
// # Bounds
//
// Every call takes a context. Each attempt is bounded by
// ELASTICSEARCH_TIMEOUT (10 s when unset, the Python client's default),
// clamped to [MinTimeout, MaxTimeout] (1 ms .. 1 h; non-finite or <= 0 is
// refused at OptionsFrom/NewPool). Connection errors and 429/502/503/504 are
// retried up to three times, as elastic_transport does, with a short
// jittered back-off (and at least the server's Retry-After on a 429, capped
// at 2 s); every attempt sends the same bytes. All attempts together are
// bounded by the caller's context and by Options.TotalTimeout, which
// defaults to twice the per-attempt timeout when the context has no
// deadline. The status is read before the body: an error body is read up to
// 64 KiB, a 2xx body up to Options.MaxResponseBytes (64 MiB by default);
// beyond that the call fails with KindTooLarge, without retrying. A caller's
// cancellation is returned as context.Canceled, not as a store failure.
//
// # For handlers
//
// This package never swallows a failure; the handler step decides what each
// becomes. Per the plan, a handler may turn a failure into an EMPTY listing
// (or "no glossaries") only when it is
//
//   - Unavailable() (timeout, unreachable, store: Python's StoreUnavailable,
//     when the endpoint degrades rather than answering 503), or
//   - KindIndexNotFound (the collection's text index was never created).
//
// Every other kind must surface: KindRejected (401/403 and other 4xx: the
// API's credentials or the cluster's security setup are wrong) as 503, so
// a misconfiguration is never mistaken for "no documents";
// KindBadResponse and KindTooLarge as 500; KindBadRequest and
// KindTooManyClauses as the endpoint's documented 4xx/500 mapping. A
// malformed cursor is ErrMalformedCursor (400) and an *IndexNameError is an
// internal error (500): neither is a store state.
package text
