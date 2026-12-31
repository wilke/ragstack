package wire_test

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/ragstack/ragstack/internal/tenantapi/wire"
	"github.com/ragstack/ragstack/internal/tenantapi/wire/schematest"
)

// Step P21: the DegradedEntry.component enum gained "vector" and "text" (a
// partial retrieval leg). These tests pin the Go constants against both
// copies of the contract, so a value added on one side only is noticed.

func enumOf(t *testing.T, schema any) []string {
	t.Helper()
	m, _ := schema.(map[string]any)
	props, _ := m["properties"].(map[string]any)
	comp, _ := props["component"].(map[string]any)
	raw, _ := comp["enum"].([]any)
	if len(raw) == 0 {
		t.Fatalf("no properties.component.enum in %v", schema)
	}
	out := make([]string, len(raw))
	for i, v := range raw {
		out[i], _ = v.(string)
	}
	return out
}

func TestDegradedComponentsAreTheContractEnum(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(schemaDir, "degraded_entry.json"))
	if err != nil {
		t.Fatal(err)
	}
	sch, err := schematest.Parse(b)
	if err != nil {
		t.Fatal(err)
	}
	if got := enumOf(t, sch); !reflect.DeepEqual(got, wire.DegradedComponents) {
		t.Fatalf("degraded_entry.json enum %v, wire.DegradedComponents %v", got, wire.DegradedComponents)
	}
	// Additive: the six values that shipped first, then the two of P21.
	want := []string{"rerank", "generation", "rewrite", "graph", "context", "embedding", "vector", "text"}
	if !reflect.DeepEqual(wire.DegradedComponents, want) {
		t.Fatalf("wire.DegradedComponents = %v, want %v", wire.DegradedComponents, want)
	}
}

func TestDegradedComponentsMatchOpenAPI(t *testing.T) {
	root := openapiSchemas(t).(map[string]any)
	schemas, _ := root["components"].(map[string]any)["schemas"].(map[string]any)
	if got := enumOf(t, schemas["DegradedEntry"]); !reflect.DeepEqual(got, wire.DegradedComponents) {
		t.Fatalf("openapi.yaml DegradedEntry enum %v, wire.DegradedComponents %v", got, wire.DegradedComponents)
	}
}

// Every entry the retrieval package can build for a failed leg is valid in
// both response schemas, and a component outside the enum is not.
func TestPartialLegEntriesValidate(t *testing.T) {
	if !reflect.DeepEqual(wire.PartialLegReasons, []string{"timeout", "unreachable", "error"}) {
		t.Fatalf("PartialLegReasons = %v", wire.PartialLegReasons)
	}
	for _, comp := range []string{wire.ComponentVector, wire.ComponentText} {
		for _, reason := range wire.PartialLegReasons {
			entry := []wire.DegradedEntry{{Component: comp, Reason: reason}}
			r, err := wire.Marshal(wire.RetrieveResponse{Degraded: entry})
			if err != nil {
				t.Fatal(err)
			}
			if err := loader.Validate("retrieve_response.json", r); err != nil {
				t.Errorf("retrieve %s/%s: %v", comp, reason, err)
			}
			q, err := wire.Marshal(wire.QueryResponse{Answer: "a", Degraded: entry})
			if err != nil {
				t.Fatal(err)
			}
			if err := loader.Validate("query_response.json", q); err != nil {
				t.Errorf("query %s/%s: %v", comp, reason, err)
			}
		}
	}
	bad, _ := wire.Marshal(wire.RetrieveResponse{Degraded: []wire.DegradedEntry{{Component: "bm25", Reason: "timeout"}}})
	if loader.Validate("retrieve_response.json", bad) == nil {
		t.Fatal("the component enum must stay closed: \"bm25\" validated")
	}
}
