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
// refused (filters.ErrUnscoped, wrapped) and nothing is sent. Python's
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
// # Errors
//
// Every failure after the request is built is an *Error with a Kind:
// timeout, unreachable and store (5xx / non-JSON body) are what Python
// reports as StoreUnavailable (Unavailable, Reason); index-not-found,
// too-many-clauses, bad-request, rejected and bad-response are not. The
// caller decides what each becomes (503, degraded entry, or the listing's
// empty page). Error text holds the operation, index, URL without userinfo,
// kind, status, the ES error type and the timeout bound: never query text,
// filter values, credentials or ES "reason" strings. The package does not
// log.
//
// Every call takes a context. Each attempt is bounded by
// ELASTICSEARCH_TIMEOUT (10 s when unset, the Python client's default);
// connection errors and 429/502/503/504 are retried up to three times, as
// elastic_transport does, and the context bounds the total. A caller's
// cancellation is returned as context.Canceled, not as a store failure.
package text
