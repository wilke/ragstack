// Package wire holds the request and response bodies of the 16 phase-1 read
// operations of the Go tenant API (docs/design/go-api-phase1.md, step P3).
//
// The types are hand-written, not generated, and are proven against the
// contract in tests (golden JSON validated against contracts/schemas/*.json).
// The shape is the contract's; where the Python API's actual output differs
// from the contract, the Go type follows Python (the conformance suite runs
// against Python's behaviour) and the difference is recorded in
// contract_gaps_test.go.
//
// Rules the types follow, all taken from the Python models:
//
//   - Field order is the Python model's declaration order, so bodies are
//     comparable byte-for-byte after normalising number spelling and map key
//     order.
//   - A Python field that is always serialised (null included) is a plain Go
//     field; a nullable one is a pointer (or a nil-able slice/map) without
//     omitempty, so it marshals as null.
//   - A field Python drops when unset (QueryResponse provenance fields,
//     Source.context/collection/symbol_glossary, template columns, ...) is
//     omitempty on a pointer, so "" and 0 stay distinguishable from absent.
//   - A Python list or dict that is always sent is never null on the wire:
//     the types' MarshalJSON turns a nil slice or map into [] or {}.
//
// Marshal is the one encoder: compact, UTF-8 unescaped like Starlette's
// JSONResponse, no trailing newline.
package wire

import (
	"bytes"
	"encoding/json"
)

// Marshal encodes v the way the Python API does: compact separators, no HTML
// escaping, no trailing newline. Number spelling differs from Python only in
// that Go writes 1 where Python writes 1.0, and map keys are sorted.
func Marshal(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// Ptr returns a pointer to v, for the optional and nullable fields.
func Ptr[T any](v T) *T { return &v }

func strs(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func obj(m map[string]any) map[string]any {
	if m == nil {
		return map[string]any{}
	}
	return m
}
