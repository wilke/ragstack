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
//     a float), null, an object (range operators), a nested list, a bool in a
//     list, a mixed list, and a non-integer for a KnownIntFields key (`year`).
//   - Negation has no wire syntax. The server adds exactly one, `is_boilerplate`
//     != true, through Expr.WithExcludeBoilerplate.
//
// # Errors
//
// *Error carries the exact Python text (InvalidFilterValue / UnknownFilterKey
// str()), which the API returns as a 400 `{"detail": "<text>"}` with no loc.
// When several keys are bad, the first in request order is reported; Parse
// keeps request order, FromMap cannot (see there).
//
// # How P13 and P14 must use this package (the tenant seam)
//
// An Expr is the caller's validated filter and carries NO tenant clause, so
// it cannot be sent to a store. The only value a builder may build from is a
// Scoped, and the only way to make one is Expr.Scope(readable), where
// readable is the tenancy layer's readable-tenant list (P10: own tenant,
// "public", share extras) — a separate, mandatory argument that no part of the
// request can supply, widen, or remove:
//
//   - vector.Search / text.Search take a Scoped, never an Expr or a map, and
//     refuse a zero Scoped (IsZero) with an internal error, never "no filter".
//   - Qdrant: Must() → filter.must (Eq → match.value, In → match.any; an empty
//     In stays an empty match.any), MustNot() → filter.must_not, each omitted
//     when empty, as _build_filter does with `or None`.
//   - Elasticsearch: Must() → bool.filter (Eq → term, In → terms, field
//     "metadata."+Key), MustNot() → bool.must_not (term), omitted when empty.
//   - Must() always contains exactly one OwnerField condition (an In over the
//     readable tenants) and MustNot() never contains one; Scope refuses an
//     empty tenant list. Order is Python's dict order, so bodies can be
//     byte-compared with Python's.
//   - get_chunks / context expansion: call CheckChunkKeys first (Python refuses
//     PAYLOAD_RESERVED and library_id there, and only there), use Tenants() to
//     derive point ids, and keep a record only if Matches(metadata) holds,
//     where metadata is the payload with the reserved Chunk fields removed.
package filters
