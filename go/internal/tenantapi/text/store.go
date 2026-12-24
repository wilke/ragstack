package text

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/ragstack/ragstack/internal/tenantapi/filters"
)

// DefaultTenant is tenancy.DEFAULT_TENANT: the owner a chunk without a
// tenant_id stamp is reported under.
const DefaultTenant = "default"

// RetrievalMethod is the label every search hit carries.
const RetrievalMethod = "bm25"

// Store is one registry entry's text index: an Elasticsearch index reached
// through a Pool, or the memory-empty backend. Every read takes a
// filters.Scoped, the only value that carries a tenant clause; there is no
// method that reads without one. Every read first checks that the Scoped
// was made for this Store's entry (filters.Scoped.For): one made for
// another entry is refused with filters.ErrWrongCollection and nothing is
// sent, even when both entries share the index.
type Store interface {
	// Index is the physical index name.
	Index() string
	// EntryID is the registry entry id the Store was built for.
	EntryID() string
	// Search is ElasticsearchTextIndex.search: BM25 (plus the glossary
	// boost when configured) under the scope's filters, top topK hits.
	Search(ctx context.Context, query string, topK int, s filters.Scoped) (SearchResult, error)
	// CountTenants is count_tenants: the chunks the scope can read.
	CountTenants(ctx context.Context, s filters.Scoped) (int64, error)
	// ListDocuments is list_documents: one page of distinct documents by
	// doc_id. cursor "" is the first page; a malformed cursor is
	// ErrMalformedCursor and nothing is sent.
	ListDocuments(ctx context.Context, s filters.Scoped, limit int, cursor string) (DocumentPage, error)
	// SymbolGlossaries is get_symbol_glossaries: the stored glossary of each
	// chunk id one of the scope's tenants wrote. timeout > 0 bounds this
	// request alone with no retries (RERANK_GLOSSARY_TIMEOUT); 0 uses the
	// client's bound. A missing index (404 index_not_found_exception, or a
	// 404 naming no ES error type) is an empty result; any other 404 is a
	// KindRejected error.
	SymbolGlossaries(ctx context.Context, chunkIDs []string, s filters.Scoped, timeout time.Duration) (map[GlossaryKey]string, error)
	// Probe is healthcheck: GET / (cluster info), no mutation.
	Probe(ctx context.Context) error
}

// Hit is one BM25 hit, decoded as search() builds its Chunk.
type Hit struct {
	ChunkID        string
	DocID          string
	Content        string
	StartChar      int64
	EndChar        int64
	Metadata       map[string]any // numbers as json.Number; tenant_id defaulted
	SymbolGlossary string
	Score          float64
}

// SearchResult is a search's hits. Total is hits.total, which Python
// ignores; ES sends it as {"value", "relation"} or, with
// rest_total_hits_as_int, as a number. TotalKnown is false when absent.
type SearchResult struct {
	Hits          []Hit
	Total         int64
	TotalRelation string
	TotalKnown    bool
}

// DocumentSummary is ragstack.documents.DocumentSummary, projected from a
// bucket's exemplar chunk by document_from_chunk_metadata.
type DocumentSummary struct {
	DocID      string
	Source     string
	ChunkCount int64
	Metadata   map[string]any
}

// DocumentPage is one listing page. NextCursor is "" on the last page.
type DocumentPage struct {
	Documents  []DocumentSummary
	NextCursor string
}

// GlossaryKey is (writer tenant, chunk id).
type GlossaryKey struct {
	Tenant  string
	ChunkID string
}

// chunkLevelKeys is documents._CHUNK_LEVEL_KEYS.
var chunkLevelKeys = map[string]bool{
	"content": true, "chunk_id": true, "doc_id": true, "start_char": true,
	"end_char": true, "chunk_index": true, "prev_chunk_id": true, "next_chunk_id": true,
}

// esIndex is an Elasticsearch-backed Store.
type esIndex struct {
	cl    *client
	id    string // registry entry id
	name  string
	boost float64
}

func (ix *esIndex) Index() string   { return ix.name }
func (ix *esIndex) EntryID() string { return ix.id }

// bound is the first statement of every read: the Scoped must have been
// made for this Store's entry.
func bound(s filters.Scoped, entryID string) error {
	if err := s.For(entryID); err != nil {
		return fmt.Errorf("text: %w", err)
	}
	return nil
}

func (ix *esIndex) path(endpoint string) string { return "/" + quotePath(ix.name) + endpoint }

func (ix *esIndex) Search(ctx context.Context, query string, topK int, s filters.Scoped) (SearchResult, error) {
	// Checked and built before any I/O: a scope error is an internal error,
	// never a "store unavailable".
	if err := bound(s, ix.id); err != nil {
		return SearchResult{}, err
	}
	body, err := searchBody(query, topK, ix.boost, s)
	if err != nil {
		return SearchResult{}, err
	}
	raw, err := ix.cl.do(ctx, call{op: "search", index: ix.name, method: "POST",
		path: ix.path("/_search"), body: body})
	if err != nil {
		return SearchResult{}, err
	}
	res, err := decodeSearch(raw)
	if err != nil {
		return SearchResult{}, ix.decodeErr("search", err)
	}
	return res, nil
}

func (ix *esIndex) CountTenants(ctx context.Context, s filters.Scoped) (int64, error) {
	if err := bound(s, ix.id); err != nil {
		return 0, err
	}
	body, err := countBody(s)
	if err != nil {
		return 0, err
	}
	raw, err := ix.cl.do(ctx, call{op: "count", index: ix.name, method: "POST",
		path: ix.path("/_count"), body: body})
	if err != nil {
		return 0, err
	}
	n, err := decodeCount(raw)
	if err != nil {
		return 0, ix.decodeErr("count", err)
	}
	return n, nil
}

func (ix *esIndex) ListDocuments(ctx context.Context, s filters.Scoped, limit int, cursor string) (DocumentPage, error) {
	if err := bound(s, ix.id); err != nil {
		return DocumentPage{}, err
	}
	if limit < 1 {
		return DocumentPage{}, errors.New("text: list limit must be >= 1")
	}
	var after *string
	if cursor != "" {
		id, err := DecodeCursor(cursor)
		if err != nil {
			return DocumentPage{}, err
		}
		after = &id
	}
	body, err := listBody(s, limit, after)
	if err != nil {
		return DocumentPage{}, err
	}
	raw, err := ix.cl.do(ctx, call{op: "list_documents", index: ix.name, method: "POST",
		path: ix.path("/_search"), body: body})
	if err != nil {
		return DocumentPage{}, err
	}
	page, err := decodeList(raw, limit)
	if err != nil {
		return DocumentPage{}, ix.decodeErr("list_documents", err)
	}
	return page, nil
}

func (ix *esIndex) SymbolGlossaries(ctx context.Context, chunkIDs []string, s filters.Scoped, timeout time.Duration) (map[GlossaryKey]string, error) {
	if err := bound(s, ix.id); err != nil {
		return nil, err
	}
	ids := dedupe(chunkIDs)
	if len(ids) == 0 {
		return map[GlossaryKey]string{}, nil
	}
	body, err := glossaryBody(ids, s)
	if err != nil {
		return nil, err
	}
	c := call{op: "get_symbol_glossaries", index: ix.name, method: "POST",
		path: ix.path("/_search"), rawQuery: sourceIncludesGlossary, body: body}
	if timeout > 0 {
		c.timeout, c.timeoutSet, c.noRetries = timeout, true, true
	}
	raw, err := ix.cl.do(ctx, c)
	if err != nil {
		if glossaryNotFound(err) {
			return map[GlossaryKey]string{}, nil
		}
		return nil, err
	}
	out, err := decodeGlossaries(raw)
	if err != nil {
		return nil, ix.decodeErr("get_symbol_glossaries", err)
	}
	return out, nil
}

// glossaryNotFound is the 404 the glossary lookup reads as "no glossaries".
//
// Python catches every NotFoundError there. A _search 404 from ES itself
// names index_not_found_exception (the documented case: a collection whose
// text index was never created); a 404 whose body names no ES error type
// at all is what elasticsearch-py would also raise as NotFoundError, and is
// kept as "no glossaries" for parity. A 404 whose body names a DIFFERENT
// ES error type (e.g. resource_not_found_exception from a security realm or
// a mis-set path prefix) is not a missing index: it is returned as the
// KindRejected *Error so the caller sees it, a deliberate deviation from
// Python's catch-all.
func glossaryNotFound(err error) bool {
	var e *Error
	if !errors.As(err, &e) || e.Status != 404 {
		return false
	}
	return e.Kind == KindIndexNotFound || e.ESType == ""
}

func (ix *esIndex) Probe(ctx context.Context) error {
	_, err := ix.cl.do(ctx, call{op: "probe", index: ix.name, method: "GET", path: "/"})
	return err
}

// decodeErr classifies a 2xx body: not JSON is KindStore (the client's
// SerializationError, inside the guard), a missing field KindBadResponse.
func (ix *esIndex) decodeErr(op string, err error) error {
	kind := KindBadResponse
	var syn *json.SyntaxError
	if errors.As(err, &syn) || errors.Is(err, errNotJSON) {
		kind = KindStore
	}
	return &Error{Op: op, Index: ix.name, URL: ix.cl.base, Kind: kind, Status: 200,
		Timeout: ix.cl.timeout, TimeoutSet: ix.cl.timeoutSet, cause: err}
}

func dedupe(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// Response decoding

var (
	errNotJSON  = errors.New("response is not a JSON object")
	errMissing  = errors.New("response lacks a field the call reads")
	errBadField = errors.New("response field has an unusable type")
)

// parseObject decodes b as one JSON object with numbers kept as json.Number.
func parseObject(b []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("%w: %v", errNotJSON, err)
	}
	if dec.More() {
		return nil, errNotJSON
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, errNotJSON
	}
	return m, nil
}

// get is resp[k1][k2]... with Python's KeyError as errMissing.
func get(v any, keys ...string) (any, error) {
	for _, k := range keys {
		m, ok := v.(map[string]any)
		if !ok {
			return nil, errBadField
		}
		v, ok = m[k]
		if !ok {
			return nil, errMissing
		}
	}
	return v, nil
}

// getOr is resp.get(k, {}) chains: absent → def.
func getOr(m map[string]any, k string, def any) any {
	if v, ok := m[k]; ok {
		return v
	}
	return def
}

func decodeSearch(raw []byte) (SearchResult, error) {
	resp, err := parseObject(raw)
	if err != nil {
		return SearchResult{}, err
	}
	hitsV, err := get(resp, "hits", "hits")
	if err != nil {
		return SearchResult{}, err
	}
	hits, ok := hitsV.([]any)
	if !ok {
		return SearchResult{}, errBadField
	}
	var res SearchResult
	if tv, err := get(resp, "hits", "total"); err == nil {
		res.Total, res.TotalRelation, res.TotalKnown = decodeTotal(tv)
	}
	res.Hits = make([]Hit, 0, len(hits))
	for _, h := range hits {
		hit, err := decodeHit(h)
		if err != nil {
			return SearchResult{}, err
		}
		res.Hits = append(res.Hits, hit)
	}
	return res, nil
}

func decodeTotal(v any) (int64, string, bool) {
	switch t := v.(type) {
	case json.Number:
		n, err := t.Int64()
		return n, "eq", err == nil
	case map[string]any:
		n, ok := t["value"].(json.Number)
		if !ok {
			return 0, "", false
		}
		i, err := n.Int64()
		rel, _ := t["relation"].(string)
		return i, rel, err == nil
	}
	return 0, "", false
}

// decodeHit is search()'s per-hit Chunk construction.
func decodeHit(h any) (Hit, error) {
	srcV, err := get(h, "_source")
	if err != nil {
		return Hit{}, err
	}
	src, ok := srcV.(map[string]any)
	if !ok {
		return Hit{}, errBadField
	}
	// src.get("chunk_id", hit["_id"]) evaluates hit["_id"] eagerly.
	id, err := get(h, "_id")
	if err != nil {
		return Hit{}, err
	}
	scoreV, err := get(h, "_score")
	if err != nil {
		return Hit{}, err
	}
	score, err := pyFloat(scoreV)
	if err != nil {
		return Hit{}, err
	}
	meta, err := pyDictOr(src["metadata"])
	if err != nil {
		return Hit{}, err
	}
	if _, ok := meta["tenant_id"]; !ok {
		meta["tenant_id"] = DefaultTenant
	}
	start, err := pyIntOr0(src["start_char"])
	if err != nil {
		return Hit{}, errBadField
	}
	end, err := pyIntOr0(src["end_char"])
	if err != nil {
		return Hit{}, errBadField
	}
	gl := ""
	if g := src["symbol_glossary"]; pyTruthy(g) {
		gl = pyStr(g)
	}
	return Hit{
		ChunkID:        pyStr(getOr(src, "chunk_id", id)),
		DocID:          pyStr(getOr(src, "doc_id", "")),
		Content:        pyStr(getOr(src, "content", "")),
		StartChar:      start,
		EndChar:        end,
		Metadata:       meta,
		SymbolGlossary: gl,
		Score:          score,
	}, nil
}

// pyFloat is float(v) for a JSON number (null and strings that are not
// numbers fail, as float(None) does).
func pyFloat(v any) (float64, error) {
	switch t := v.(type) {
	case json.Number:
		f, err := t.Float64()
		if err != nil {
			return 0, errBadField
		}
		return f, nil
	case bool:
		if t {
			return 1, nil
		}
		return 0, nil
	}
	return 0, errBadField
}

// pyDictOr is dict(v or {}): a falsy value is an empty map, an object is
// copied, anything else fails.
func pyDictOr(v any) (map[string]any, error) {
	if !pyTruthy(v) {
		return map[string]any{}, nil
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, errBadField
	}
	out := make(map[string]any, len(m)+1)
	for k, x := range m {
		out[k] = x
	}
	return out, nil
}

func decodeCount(raw []byte) (int64, error) {
	resp, err := parseObject(raw)
	if err != nil {
		return 0, err
	}
	v, err := get(resp, "count")
	if err != nil {
		return 0, err
	}
	n, err := pyIntOr0(v)
	if err != nil {
		return 0, errBadField
	}
	return n, nil
}

// decodeList is list_documents' bucket loop and cursor rule.
func decodeList(raw []byte, limit int) (DocumentPage, error) {
	resp, err := parseObject(raw)
	if err != nil {
		return DocumentPage{}, err
	}
	// Python reads resp.get("aggregations", {}).get("docs", {}) and so turns
	// a reply without the aggregation into an empty, final page. ES always
	// answers a composite aggregation with aggregations.docs.buckets (empty
	// when nothing matches), so a 200 without them is not an answer to this
	// request (a proxy, a wrong endpoint): KindBadResponse here, as count
	// treats a reply without "count", never a silently empty listing.
	av, err := get(resp, "aggregations", "docs")
	if err != nil {
		return DocumentPage{}, err
	}
	agg, ok := av.(map[string]any)
	if !ok {
		return DocumentPage{}, errBadField
	}
	bv, err := get(agg, "buckets")
	if err != nil {
		return DocumentPage{}, err
	}
	buckets, ok := bv.([]any)
	if !ok {
		return DocumentPage{}, errBadField
	}
	page := DocumentPage{Documents: make([]DocumentSummary, 0, len(buckets))}
	for _, b := range buckets {
		hv, err := get(b, "exemplar", "hits", "hits")
		if err != nil {
			return DocumentPage{}, err
		}
		hits, ok := hv.([]any)
		if !ok {
			return DocumentPage{}, errBadField
		}
		// A bucket whose only chunk was deleted mid-aggregation: skip it;
		// the cursor still follows the raw bucket count.
		if len(hits) == 0 {
			continue
		}
		docID, err := get(b, "key", "doc_id")
		if err != nil {
			return DocumentPage{}, err
		}
		cv, err := get(b, "doc_count")
		if err != nil {
			return DocumentPage{}, err
		}
		count, err := pyIntOr0(cv)
		if err != nil {
			return DocumentPage{}, errBadField
		}
		srcV, err := get(hits[0], "_source")
		if err != nil {
			return DocumentPage{}, err
		}
		src, ok := srcV.(map[string]any)
		if !ok {
			return DocumentPage{}, errBadField
		}
		meta, err := pyDictOr(src["metadata"])
		if err != nil {
			return DocumentPage{}, err
		}
		page.Documents = append(page.Documents, documentFromChunkMetadata(pyStr(docID), count, meta))
	}
	if ak := agg["after_key"]; pyTruthy(ak) && len(buckets) == limit {
		id, err := get(ak, "doc_id")
		if err != nil {
			return DocumentPage{}, err
		}
		page.NextCursor = EncodeCursor(pyStr(id))
	}
	return page, nil
}

// documentFromChunkMetadata drops the chunk-level keys and picks source
// from source_path, then filename.
func documentFromChunkMetadata(docID string, count int64, chunkMeta map[string]any) DocumentSummary {
	meta := make(map[string]any, len(chunkMeta))
	for k, v := range chunkMeta {
		if !chunkLevelKeys[k] {
			meta[k] = v
		}
	}
	source := ""
	if v := meta["source_path"]; pyTruthy(v) {
		source = pyStr(v)
	} else if v := meta["filename"]; pyTruthy(v) {
		source = pyStr(v)
	}
	return DocumentSummary{DocID: docID, Source: source, ChunkCount: count, Metadata: meta}
}

func decodeGlossaries(raw []byte) (map[GlossaryKey]string, error) {
	resp, err := parseObject(raw)
	if err != nil {
		return nil, err
	}
	hv, err := get(resp, "hits", "hits")
	if err != nil {
		return nil, err
	}
	hits, ok := hv.([]any)
	if !ok {
		return nil, errBadField
	}
	out := map[GlossaryKey]string{}
	for _, h := range hits {
		srcV, err := get(h, "_source")
		if err != nil {
			return nil, err
		}
		src, ok := srcV.(map[string]any)
		if !ok {
			return nil, errBadField
		}
		g := src["symbol_glossary"]
		if !pyTruthy(g) {
			continue
		}
		gl := pyStr(g)
		if gl == "" {
			continue
		}
		meta, err := pyDictOr(src["metadata"])
		if err != nil {
			return nil, err
		}
		tenant := pyStr(getOr(meta, "tenant_id", DefaultTenant))
		out[GlossaryKey{Tenant: tenant, ChunkID: pyStr(getOr(src, "chunk_id", ""))}] = gl
	}
	return out, nil
}
