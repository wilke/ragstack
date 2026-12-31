package text

import (
	"fmt"
	"math"
	"strconv"

	"github.com/ragstack/ragstack/internal/tenantapi/filters"
)

// metadataPrefix addresses a chunk-metadata key in the index: filters target
// metadata.<key>, exactly like the vector store's payload keys.
const metadataPrefix = "metadata."

// maxResultWindow is ES's default index.max_result_window, the cap Python
// puts on the glossary lookup's size.
const maxResultWindow = 10_000

// sourceIncludesGlossary is get_symbol_glossaries' _source_includes, as the
// client renders the list (comma-joined; ',' is not quoted).
const sourceIncludesGlossary = "_source_includes=chunk_id,symbol_glossary,metadata.tenant_id"

// clauses turns a Scoped into the ES bool clauses: must → filter (Eq →
// term, In → terms), mustNot → must_not (term). This is _build_query's loop.
// The ONLY source of conditions is Scoped.Clauses; its error (ErrUnscoped for
// a Scoped not made by Expr.Scope) is returned and nothing is sent.
func clauses(s filters.Scoped) (filter, mustNot arr, err error) {
	must, not, err := s.Clauses()
	if err != nil {
		return nil, nil, fmt.Errorf("text: %w", err)
	}
	if len(must) == 0 {
		// Clauses guarantees a tenant condition; re-assert it here so that a
		// future change there cannot turn into an unscoped search.
		return nil, nil, fmt.Errorf("text: %w", filters.ErrUnscoped)
	}
	filter = make(arr, 0, len(must))
	for _, c := range must {
		field := metadataPrefix + c.Key()
		switch c.Op() {
		case filters.Eq:
			filter = append(filter, obj{{"term", obj{{field, c.Value().JSON()}}}})
		case filters.In:
			vals := c.Values()
			list := make(arr, len(vals))
			for i, v := range vals {
				list[i] = v.JSON()
			}
			filter = append(filter, obj{{"terms", obj{{field, list}}}})
		default:
			return nil, nil, fmt.Errorf("text: unexpected filter operator %d in must", c.Op())
		}
	}
	for _, c := range not {
		if c.Op() != filters.NotEq || c.Key() == filters.OwnerField {
			return nil, nil, fmt.Errorf("text: %w", filters.ErrUnscoped)
		}
		mustNot = append(mustNot, obj{{"term", obj{{metadataPrefix + c.Key(), c.Value().JSON()}}}})
	}
	return filter, mustNot, nil
}

// scopeQuery is the bool query of count_tenants and list_documents:
// {"bool": {"filter": [...]}}, plus must_not when the Scoped carries a
// negation (Python's callers never pass one there).
func scopeQuery(s filters.Scoped) (obj, error) {
	filter, mustNot, err := clauses(s)
	if err != nil {
		return nil, err
	}
	b := obj{{"filter", filter}}
	if len(mustNot) > 0 {
		b = append(b, kv{"must_not", mustNot})
	}
	return obj{{"bool", b}}, nil
}

// normBoost is max(0.0, float(boost)): negatives and NaN become 0.
func normBoost(b float64) float64 {
	if !(b > 0) {
		return 0
	}
	return b
}

// formatG is Python's format(b, "g") for b > 0: six significant digits,
// trailing zeros dropped, exponent form below 1e-4 or from 1e6, at least two
// exponent digits; +Inf is "inf".
func formatG(b float64) string {
	if math.IsInf(b, 1) {
		return "inf"
	}
	return strconv.FormatFloat(b, 'g', 6, 64)
}

// textClause is _text_clause: the pre-#754 match on content when the boost
// is 0, else a most_fields multi_match over content and the boosted
// symbol_glossary field.
func textClause(query string, boost float64) obj {
	if boost <= 0 {
		return obj{{"match", obj{{"content", query}}}}
	}
	return obj{{"multi_match", obj{
		{"query", query},
		{"type", "most_fields"},
		{"fields", []string{"content", "symbol_glossary^" + formatG(boost)}},
	}}}
}

// searchBody is search(index, query=_build_query(...), size=top_k).
func searchBody(query string, topK int, boost float64, s filters.Scoped) ([]byte, error) {
	filter, mustNot, err := clauses(s)
	if err != nil {
		return nil, err
	}
	b := obj{{"must", arr{textClause(query, boost)}}, {"filter", filter}}
	if len(mustNot) > 0 {
		b = append(b, kv{"must_not", mustNot})
	}
	return encode(obj{{"query", obj{{"bool", b}}}, {"size", topK}}), nil
}

// countBody is count_tenants' count(index, query=...).
func countBody(s filters.Scoped) ([]byte, error) {
	q, err := scopeQuery(s)
	if err != nil {
		return nil, err
	}
	return encode(obj{{"query", q}}), nil
}

// listBody is list_documents' search: the client writes the body keys in
// its signature order (aggs, query, size, track_total_hits). after is nil
// on the first page.
func listBody(s filters.Scoped, limit int, after *string) ([]byte, error) {
	q, err := scopeQuery(s)
	if err != nil {
		return nil, err
	}
	composite := obj{
		{"size", limit},
		{"sources", arr{obj{{"doc_id", obj{{"terms", obj{{"field", "doc_id"}}}}}}}},
	}
	if after != nil {
		composite = append(composite, kv{"after", obj{{"doc_id", *after}}})
	}
	aggs := obj{{"docs", obj{
		{"composite", composite},
		{"aggs", obj{{"exemplar", obj{{"top_hits", obj{
			{"size", 1},
			{"_source", obj{{"includes", []string{"doc_id", "metadata"}}}},
		}}}}}},
	}}}
	return encode(obj{
		{"aggs", aggs},
		{"query", q},
		{"size", 0},
		{"track_total_hits", false},
	}), nil
}

// esID is _es_id: a chunk's document id is scoped by its writer tenant.
func esID(tenant, chunkID string) string { return tenant + ":" + chunkID }

// glossaryBody is get_symbol_glossaries' search: an ids query over every
// <tenant>:<chunk_id> plus the scope's clauses. ids must be deduplicated
// and non-empty.
func glossaryBody(ids []string, s filters.Scoped) ([]byte, error) {
	tenants, err := s.Tenants()
	if err != nil {
		return nil, fmt.Errorf("text: %w", err)
	}
	filter, mustNot, err := clauses(s)
	if err != nil {
		return nil, err
	}
	docIDs := make([]string, 0, len(ids)*len(tenants))
	for _, c := range ids {
		for _, t := range tenants {
			docIDs = append(docIDs, esID(t, c))
		}
	}
	all := append(arr{obj{{"ids", obj{{"values", docIDs}}}}}, filter...)
	b := obj{{"filter", all}}
	if len(mustNot) > 0 {
		b = append(b, kv{"must_not", mustNot})
	}
	return encode(obj{{"query", obj{{"bool", b}}}, {"size", min(len(docIDs), maxResultWindow)}}), nil
}

// quotePath is elasticsearch-py's _quote: urllib.parse.quote(value, ",*").
func quotePath(s string) string {
	const hex = "0123456789ABCDEF"
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		c := s[i]
		if ('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z') || ('0' <= c && c <= '9') ||
			c == '_' || c == '.' || c == '-' || c == '~' || c == ',' || c == '*' {
			out = append(out, c)
			continue
		}
		out = append(out, '%', hex[c>>4], hex[c&0xf])
	}
	return string(out)
}
