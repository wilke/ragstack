package wire_test

import (
	"os"
	"strings"
	"testing"

	"github.com/ragstack/ragstack/internal/tenantapi/wire"
	"github.com/ragstack/ragstack/internal/tenantapi/wire/schematest"
)

// These tests pin the places where the contract and the Python API disagree,
// so that fixing either side (or a Go change that drifts) is noticed. Each
// names the Python behaviour the Go types follow. See the P3 report for
// file:line on both sides.

// contracts/schemas/config_response.json (additionalProperties:false) lacks
// doi_enrichment_enabled, which Python emits (routers/admin.py:122) and
// openapi.yaml lists (:3670, :3769).
func TestGapConfigDOIKeyMissingFromJSONSchema(t *testing.T) {
	b, _ := wire.Marshal(configValue())
	err := loader.Validate("config_response.json", b)
	if err == nil || !strings.Contains(err.Error(), `"doi_enrichment_enabled" not allowed`) {
		t.Fatalf("expected exactly the doi key to be rejected, got %v", err)
	}
	if strings.Count(err.Error(), "violation") != 1 || !strings.Contains(err.Error(), "1 schema violation") {
		t.Fatalf("more than the doi key is wrong: %v", err)
	}
}

// openapi.yaml CollectionInfo.provenance (additionalProperties:false) omits
// collection, model, dim, embedding_api and ragstack_version, all of which
// Python emits (routers/collections.py:141-158, 237-252) and
// collection_info.json lists.
func TestGapProvenanceKeysMissingFromOpenAPI(t *testing.T) {
	b, err := os.ReadFile(goldenPath("collections"))
	if err != nil {
		t.Fatal(err)
	}
	root := openapiSchemas(t)
	root.(map[string]any)["$ref"] = "#/components/schemas/CollectionsResponse"
	err = loader.ValidateSchema(root, b)
	if err == nil {
		t.Fatal("openapi.yaml now accepts the full provenance; delete this gap test and note the fix")
	}
	for _, k := range []string{"collection", "model", "dim", "embedding_api", "ragstack_version"} {
		if !strings.Contains(err.Error(), `"`+k+`" not allowed`) {
			t.Errorf("expected %q to be rejected by openapi.yaml: %v", k, err)
		}
	}
}

// query_request.json caps top_k at 100 and has no minimum; Python enforces
// ge=1 in the model and the ceiling from the max_top_k setting
// (routers/query.py:241,381,216), so the schema's 100 is only the default.
func TestGapTopKBounds(t *testing.T) {
	over, err := wire.DecodeQueryRequest([]byte(`{"query":"q","top_k":101}`), wire.DecodeOptions{})
	if err != nil || over.TopK != 101 {
		t.Fatalf("decode must leave the ceiling to CheckTopK: %v", err)
	}
	b, _ := wire.Marshal(over)
	if loader.Validate("query_request.json", b) == nil {
		t.Fatal("schema should cap top_k at 100")
	}
	if _, err := wire.DecodeQueryRequest([]byte(`{"query":"q","top_k":0}`), wire.DecodeOptions{}); err == nil {
		t.Fatal("Python rejects top_k 0 (ge=1)")
	}
	z := wire.NewQueryRequest("q")
	z.TopK = 0
	zero, _ := wire.Marshal(z)
	if err := loader.Validate("query_request.json", zero); err != nil {
		t.Fatalf("schema has no minimum for top_k, so 0 passes it: %v", err)
	}
}

// query_request.json requires template to match ^[a-z0-9][a-z0-9_-]{0,63}$;
// Python accepts any string and answers an unknown id with 404
// (routers/query.py:1326 _resolve_template), so decoding does not apply
// the pattern.
func TestGapTemplatePattern(t *testing.T) {
	r, err := wire.DecodeQueryRequest([]byte(`{"query":"q","template":"Not A Template"}`), wire.DecodeOptions{})
	if err != nil || r.Template == nil {
		t.Fatalf("decode must accept it (Python 404s later): %v", err)
	}
	b, _ := wire.Marshal(r)
	if loader.Validate("query_request.json", b) == nil {
		t.Fatal("schema pattern should reject it")
	}
}

// The request schemas say additionalProperties:false; Python's request models
// ignore unknown keys. Default decoding follows the contract (plan 2.4);
// DecodeOptions.AllowUnknown follows Python. Covered by TestUnknownFields.

// ValidatorUnsupported documents the schema keywords the in-repo validator
// refuses rather than ignores: it must fail loudly on a keyword the 16
// schemas do not use.
func TestValidatorFailsLoudOnUnknownKeyword(t *testing.T) {
	s, _ := schematest.Parse([]byte(`{"oneOf":[{}]}`))
	if err := loader.ValidateSchema(s, []byte(`1`)); err == nil {
		t.Fatal("oneOf must not be silently accepted")
	}
}
