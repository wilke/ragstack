package compare

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"strconv"
	"strings"

	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

// Operations a query line can name.
const (
	OpRetrieve = "retrieve"
	OpQuery    = "query"
	OpChunks   = "chunks"
)

// Request is one line of the --queries JSONL file:
//
//	{"id": "...", "op": "retrieve"|"query"|"chunks", "principal": "<key name>", "body": {...}}
//
// body is sent as-is for retrieve and query. For chunks it is
// {"ids": "a,b" | ["a","b"], "collection": "..."} and becomes the query
// string of GET /v1/chunks. principal names a line of the key file; it may be
// omitted when the key file holds exactly one key.
type Request struct {
	ID        string          `json:"id"`
	Op        string          `json:"op"`
	Principal string          `json:"principal,omitempty"`
	Body      json.RawMessage `json:"body"`
}

// LoadQueries parses a JSONL query file. Ids must be unique.
func LoadQueries(r io.Reader) ([]Request, error) {
	var out []Request
	seen := map[string]bool{}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for n := 1; sc.Scan(); n++ {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var q Request
		dec := json.NewDecoder(bytes.NewReader(line))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&q); err != nil {
			return nil, fmt.Errorf("queries line %d: %w", n, err)
		}
		switch q.Op {
		case OpRetrieve, OpQuery, OpChunks:
		default:
			return nil, fmt.Errorf("queries line %d: op %q is not retrieve, query or chunks", n, q.Op)
		}
		if q.ID == "" {
			return nil, fmt.Errorf("queries line %d: id is required", n)
		}
		if seen[q.ID] {
			return nil, fmt.Errorf("queries line %d: duplicate id %q", n, q.ID)
		}
		seen[q.ID] = true
		var probe map[string]json.RawMessage
		if err := json.Unmarshal(q.Body, &probe); err != nil || probe == nil {
			return nil, fmt.Errorf("queries line %d: body must be a JSON object", n)
		}
		out = append(out, q)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func bodyMap(body json.RawMessage) map[string]json.RawMessage {
	var m map[string]json.RawMessage
	_ = json.Unmarshal(body, &m)
	if m == nil {
		m = map[string]json.RawMessage{}
	}
	return m
}

// TopK is the request's top_k (the model default when absent or unreadable);
// 0 for chunks, which has no cutoff.
func (q Request) TopK() int {
	if q.Op == OpChunks {
		return 0
	}
	var k int
	if raw, ok := bodyMap(q.Body)["top_k"]; ok && json.Unmarshal(raw, &k) == nil {
		return k
	}
	return wire.DefaultTopK
}

// queryOnlyFields are the /v1/query fields /v1/retrieve does not take.
var queryOnlyFields = []string{"stream", "llm", "template", "template_vars"}

// HTTP returns method, path (with query string) and body for the request.
// A query op becomes /v1/retrieve when skipGeneration is set (the default):
// the answer is never compared, and retrieve has the same retrieval. topK > 0
// overrides the body's top_k (the cutoff re-request).
func (q Request) HTTP(skipGeneration bool, topK int) (method, path string, body []byte, err error) {
	switch q.Op {
	case OpChunks:
		m := bodyMap(q.Body)
		v := url.Values{}
		if raw, ok := m["ids"]; ok {
			var s string
			var l []string
			switch {
			case json.Unmarshal(raw, &s) == nil:
				v.Set("ids", s)
			case json.Unmarshal(raw, &l) == nil:
				v.Set("ids", strings.Join(l, ","))
			default:
				return "", "", nil, fmt.Errorf("chunks body: ids must be a string or a list of strings")
			}
		}
		if raw, ok := m["collection"]; ok {
			var s string
			if json.Unmarshal(raw, &s) != nil {
				return "", "", nil, fmt.Errorf("chunks body: collection must be a string")
			}
			v.Set("collection", s)
		}
		path = "/v1/chunks"
		if len(v) > 0 {
			path += "?" + v.Encode()
		}
		return "GET", path, nil, nil
	case OpQuery, OpRetrieve:
		path = "/v1/retrieve"
		if q.Op == OpQuery && !skipGeneration {
			path = "/v1/query"
		}
		convert := q.Op == OpQuery && skipGeneration
		if !convert && topK <= 0 {
			return "POST", path, q.Body, nil
		}
		m := bodyMap(q.Body)
		if convert {
			for _, f := range queryOnlyFields {
				delete(m, f)
			}
		}
		if topK > 0 {
			m["top_k"] = json.RawMessage(strconv.Itoa(topK))
		}
		b, err := json.Marshal(m)
		return "POST", path, b, err
	}
	return "", "", nil, fmt.Errorf("unknown op %q", q.Op)
}

// Collections lists the collections the request names; nil means the
// principal's default.
func (q Request) Collections() []string {
	m := bodyMap(q.Body)
	var out []string
	if raw, ok := m["collections"]; ok {
		var l []string
		if json.Unmarshal(raw, &l) == nil {
			out = append(out, l...)
		}
	}
	if raw, ok := m["collection"]; ok {
		var s string
		if json.Unmarshal(raw, &s) == nil && s != "" {
			out = append(out, s)
		}
	}
	return out
}

// GenSpec is the generator's cross product (section 6.3 "Inputs").
type GenSpec struct {
	Op             string   // retrieve (default) or query
	Texts          []string // at least 200 for a gate run
	Collections    []string // each one alone
	MultiSets      [][]string
	Modes          []string // hybrid, vector, bm25
	TopKs          []int    // 5, 20, 100
	ContextWindows []int    // 0, 1
	Filters        []map[string]any
	Rerank         bool // add rerank true and false; otherwise rerank stays null
	Principals     []string
}

// DefaultGenSpec carries the section 6.3 axes that have fixed values.
func DefaultGenSpec() GenSpec {
	return GenSpec{
		Op:             OpRetrieve,
		Modes:          []string{wire.ModeHybrid, wire.ModeVector, wire.ModeBM25},
		TopKs:          []int{5, 20, 100},
		ContextWindows: []int{0, 1},
		Filters:        []map[string]any{{}},
	}
}

// Generate writes the cross product as query lines, ids gen-000001 onwards.
func Generate(spec GenSpec, w io.Writer) (int, error) {
	if len(spec.Texts) == 0 || len(spec.Principals) == 0 ||
		len(spec.Collections)+len(spec.MultiSets) == 0 {
		return 0, fmt.Errorf("generate needs texts, principals and at least one collection")
	}
	op := spec.Op
	if op == "" {
		op = OpRetrieve
	}
	if op != OpRetrieve && op != OpQuery {
		return 0, fmt.Errorf("generate: op must be retrieve or query")
	}
	type target struct {
		one  *string
		many []string
	}
	var targets []target
	for _, c := range spec.Collections {
		targets = append(targets, target{one: wire.Ptr(c)})
	}
	for _, s := range spec.MultiSets {
		targets = append(targets, target{many: s})
	}
	reranks := []*bool{nil}
	if spec.Rerank {
		reranks = []*bool{wire.Ptr(true), wire.Ptr(false)}
	}
	filters := spec.Filters
	if len(filters) == 0 {
		filters = []map[string]any{{}}
	}
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	n := 0
	for _, p := range spec.Principals {
		for _, t := range targets {
			for _, text := range spec.Texts {
				for _, mode := range spec.Modes {
					for _, k := range spec.TopKs {
						for _, cw := range spec.ContextWindows {
							for _, f := range filters {
								for _, rr := range reranks {
									r := wire.NewRetrieveRequest(text)
									r.Collection, r.Collections = t.one, t.many
									r.RetrievalMode, r.TopK, r.ContextWindow = mode, k, cw
									r.Filters, r.Rerank = f, rr
									var body []byte
									var err error
									if op == OpQuery {
										qr := wire.NewQueryRequest(text)
										qr.Collection, qr.Collections = r.Collection, r.Collections
										qr.RetrievalMode, qr.TopK, qr.ContextWindow = mode, k, cw
										qr.Filters, qr.Rerank = f, rr
										body, err = wire.Marshal(qr)
									} else {
										body, err = wire.Marshal(r)
									}
									if err != nil {
										return n, err
									}
									n++
									if err := enc.Encode(Request{ID: fmt.Sprintf("gen-%06d", n), Op: op,
										Principal: p, Body: body}); err != nil {
										return n, err
									}
								}
							}
						}
					}
				}
			}
		}
	}
	return n, nil
}
