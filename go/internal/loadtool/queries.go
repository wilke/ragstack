package loadtool

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"

	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

// LoadBodies reads the comparison tool's JSONL query file ({id, op, body} per
// line, plan section 6.3), keeps lines whose op equals op, validates each body
// with the wire types, applies the run-wide overrides and returns the encoded
// request bodies.
func LoadBodies(path, op, collection, rerank string) ([][]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("queries: %w", err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), 16<<20)
	var out [][]byte
	line := 0
	for sc.Scan() {
		line++
		raw := sc.Bytes()
		if len(trimSpace(raw)) == 0 {
			continue
		}
		var rec struct {
			ID   json.RawMessage `json:"id"`
			Op   string          `json:"op"`
			Body json.RawMessage `json:"body"`
		}
		if err := json.Unmarshal(raw, &rec); err != nil {
			return nil, fmt.Errorf("queries line %d: %w", line, err)
		}
		if rec.Op != op {
			continue
		}
		b, err := buildBody(op, rec.Body, collection, rerank)
		if err != nil {
			return nil, fmt.Errorf("queries line %d: %w", line, err)
		}
		out = append(out, b)
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("queries: %w", err)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("queries: no %q requests in %s", op, path)
	}
	return out, nil
}

func trimSpace(b []byte) []byte {
	for len(b) > 0 && (b[0] == ' ' || b[0] == '\t' || b[0] == '\r') {
		b = b[1:]
	}
	return b
}

func buildBody(op string, body json.RawMessage, collection, rerank string) ([]byte, error) {
	var rr *bool
	switch rerank {
	case "on":
		t := true
		rr = &t
	case "off":
		f := false
		rr = &f
	}
	if op == "query" {
		r, err := wire.DecodeQueryRequest(body, wire.DecodeOptions{})
		if err != nil {
			return nil, err
		}
		r.Stream = false
		if rr != nil {
			r.Rerank = rr
		}
		if collection != "" {
			r.Collection, r.Collections = &collection, nil
		}
		return json.Marshal(r)
	}
	r, err := wire.DecodeRetrieveRequest(body, wire.DecodeOptions{})
	if err != nil {
		return nil, err
	}
	if rr != nil {
		r.Rerank = rr
	}
	if collection != "" {
		r.Collection, r.Collections = &collection, nil
	}
	return json.Marshal(r)
}
