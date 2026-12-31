// Package filters is the request `filters` grammar of /v1/query and
// /v1/retrieve: parsing, typing, the error text a client sees, and the one
// backend-neutral representation that the Qdrant (P13) and Elasticsearch (P14)
// builders and the get_chunks payload re-check consume. It does no I/O.
//
// Source of truth: python/ragstack/stores/filters.py (validate_filter_values,
// validate_filters, payload_matches, field_matches), tenancy.scope_filters,
// api/routers/query.py (_resolve_retrieval, _exclude_boilerplate) and the two
// builders stores/qdrant.py:_build_filter and stores/elasticsearch.py:_build_query.
//
// # Grammar
//
//   - filters is a JSON object; every key is a bare chunk-metadata field,
//     ANDed. No key is refused at the query boundary; a caller's `tenant_id`
//     is validated like any value and then discarded, because the scope
//     overwrites it (in the caller's position, as Python's dict merge does).
//   - A scalar is a string, an integer or a boolean (equality).
//   - A list is all strings or all integers (membership); `[]` is legal and
//     matches nothing (#196). Booleans are scalar-only.
//   - Refused with 400: float (any literal with '.', 'e' or 'E', so 2025.0 is
//     a float, and the json.loads literals NaN, Infinity, -Infinity), null, an
//     object (range operators), a nested list, a bool in a list, a mixed list,
//     and a non-integer for a known integer field (`year`).
//   - Refused with 400 "There was an error parsing the body", as FastAPI
//     answers json.loads's own ValueError / RecursionError: an integer of more
//     than MaxIntDigits (4300) digits and nesting deeper than MaxDepth. Both
//     are checked before any big-number conversion or further descent.
//   - An integer beyond int64 but within MaxIntDigits is accepted and passed
//     through verbatim (Scalar.IntText, Scalar.JSON), as Python passes it to
//     the stores; Scalar.Int64 reports it as (0, false).
//   - Negation has no wire syntax. The server adds exactly one, `is_boilerplate`
//     != true, through Expr.WithExcludeBoilerplate.
//   - Total input size is not bounded here; the HTTP layer bounds the body.
//
// # Errors
//
// *Error carries the exact Python text (InvalidFilterValue / UnknownFilterKey
// str(), or FastAPI's parse detail for Unparseable), which the API returns as
// a 400 `{"detail": "<text>"}` with no loc. When several keys are bad, the
// first in request order is reported; Parse keeps request order, FromMap
// cannot (see there). Malformed JSON is a plain error (the wire 422).
//
// # How P13 and P14 must use this package (the tenant seam)
//
// An Expr is the caller's validated filter and carries NO tenant clause. It
// exposes no conditions, so nothing a builder consumes can be had from it.
// The only value a builder may build from is a Scoped, and the only way to
// make one is Expr.Scope(readable), where readable is a Readable: in
// production the tenancy package's scope type (P10; own tenant, "public",
// share extras), never a value built from request data. Scope refuses a nil
// or empty set, an empty or whitespace-only name and a Readable that names
// no collection, and dedupes in order.
//
//   - vector.Search / text.Search take a Scoped, never an Expr or a map.
//   - A Scoped is bound to ONE collection: the registry entry id its Readable
//     was made for (Readable.CollectionID; Scope refuses an empty one with
//     ErrNoCollection). A store handle is built for one entry id and every
//     read starts with Scoped.For(entryID): a Scoped made for another entry
//     is ErrWrongCollection and nothing is sent. Entry ids are compared,
//     never physical names (two entries can share a Qdrant collection or an
//     ES index).
//   - A builder gets its conditions only from Clauses() (must, mustNot,
//     err). A Scoped not made by Scope (the zero value) returns ErrUnscoped
//     there and from Tenants() and CheckChunkKeys(), and matches nothing, so
//     forgetting a check cannot produce an unscoped query: on any error the
//     builder answers with an internal error and sends nothing.
//   - When err is nil, must holds exactly one OwnerField condition (an In
//     over Tenants()) and is never empty; mustNot never holds one. Clauses
//     re-asserts this on every call, not only at construction.
//   - Qdrant: must → filter.must (Eq → match.value, In → match.any; an empty
//     In stays an empty match.any), mustNot → filter.must_not, omitted when
//     empty, as _build_filter does with `or None`.
//   - Elasticsearch: must → bool.filter (Eq → term, In → terms, field
//     "metadata."+Key), mustNot → bool.must_not (term), omitted when empty.
//   - Order is Python's dict order within each clause, so bodies can be
//     byte-compared with Python's.
//   - get_chunks / context expansion: call CheckChunkKeys first (Python refuses
//     PAYLOAD_RESERVED and library_id there, and only there), use Tenants() to
//     derive point ids, and keep a record only if Matches(metadata) holds,
//     where metadata is the payload without the IsPayloadReserved fields.
package filters
