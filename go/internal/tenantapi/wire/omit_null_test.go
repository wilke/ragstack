package wire_test

import (
	"encoding/json"
	"testing"

	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

func keys(t *testing.T, v any) map[string]json.RawMessage {
	t.Helper()
	b, err := wire.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("%s: %v", b, err)
	}
	return m
}

func hasKey(m map[string]json.RawMessage, k string) bool { _, ok := m[k]; return ok }

func mustJSON(t *testing.T, v any, want string) {
	t.Helper()
	b, err := wire.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != want {
		t.Fatalf("got  %s\nwant %s", b, want)
	}
}

// Fields Python drops when None are absent, not null.
func TestQueryResponseOmitsUnset(t *testing.T) {
	m := keys(t, wire.QueryResponse{Answer: "a", Sources: nil, RewrittenQueries: nil, Degraded: []wire.DegradedEntry{}})
	for _, k := range []string{"template", "template_version", "template_hash", "model", "truncated", "degraded", "reranker_model"} {
		if hasKey(m, k) {
			t.Errorf("%s must be omitted when unset", k)
		}
	}
	mustJSON(t, wire.QueryResponse{Answer: "a"}, `{"answer":"a","sources":[],"rewritten_queries":[]}`)
}

// Zero values that are meaningful stay on the wire: a pointer to false/""/0 is
// "set", unlike nil.
func TestQueryResponseKeepsSetZeroValues(t *testing.T) {
	m := keys(t, wire.QueryResponse{Answer: "a", Template: wire.Ptr(""), TemplateVersion: wire.Ptr(0), Truncated: wire.Ptr(false), Model: wire.Ptr("")})
	for _, k := range []string{"template", "template_version", "truncated", "model"} {
		if !hasKey(m, k) {
			t.Errorf("%s was set and must be sent", k)
		}
	}
	if string(m["truncated"]) != "false" {
		t.Errorf("truncated = %s", m["truncated"])
	}
}

func TestRetrieveResponseOmitsUnset(t *testing.T) {
	mustJSON(t, wire.RetrieveResponse{}, `{"sources":[]}`)
	m := keys(t, wire.RetrieveResponse{RerankerModel: wire.Ptr("m")})
	if !hasKey(m, "reranker_model") || hasKey(m, "degraded") {
		t.Errorf("keys = %v", m)
	}
}

// Source: context/collection/symbol_glossary omitted when nil; "" glossary is
// "requested, none" and must be sent; metadata is never null but its own
// null values are kept.
func TestSourceOmitVersusNull(t *testing.T) {
	bare := keys(t, wire.Source{DocID: "d", ChunkID: "c"})
	for _, k := range []string{"context", "collection", "symbol_glossary"} {
		if hasKey(bare, k) {
			t.Errorf("%s must be omitted", k)
		}
	}
	if string(bare["metadata"]) != "{}" {
		t.Errorf("nil metadata = %s, want {}", bare["metadata"])
	}
	empty := keys(t, wire.Source{DocID: "d", ChunkID: "c", SymbolGlossary: wire.Ptr("")})
	if string(empty["symbol_glossary"]) != `""` {
		t.Errorf("symbol_glossary = %s", empty["symbol_glossary"])
	}
	mustJSON(t, wire.Source{Metadata: map[string]any{"prev_chunk_id": nil}},
		`{"doc_id":"","chunk_id":"","content":"","score":0,"metadata":{"prev_chunk_id":null}}`)
}

// Collection listing: every key is present; unknowns are null.
func TestCollectionInfoNullsPresent(t *testing.T) {
	m := keys(t, wire.CollectionInfo{ID: "x"})
	nulls := []string{"chunk_method", "chunk_size", "state", "archive_pending", "versions", "count",
		"text_count", "provenance", "vector_datatype", "embedding_output_dim"}
	for _, k := range nulls {
		if string(m[k]) != "null" {
			t.Errorf("%s = %s, want null", k, m[k])
		}
	}
	for _, k := range []string{"embedding_extra_body", "embedding_query_extra_body"} {
		if string(m[k]) != "{}" {
			t.Errorf("%s = %s, want {}", k, m[k])
		}
	}
	if string(m["embedding_input_normalize"]) != "[]" {
		t.Errorf("embedding_input_normalize = %s", m["embedding_input_normalize"])
	}
	if string(keys(t, wire.CollectionInfo{Versions: []int{}})["versions"]) != "[]" {
		t.Error("empty non-nil versions must stay []")
	}
}

func TestIngestResponseUnknownShape(t *testing.T) {
	mustJSON(t, wire.IngestResponse{JobID: "j", Status: wire.StatusUnknown},
		`{"job_id":"j","status":"unknown","chunk_ids":[],"items":null,"collection":null,"warnings":[]}`)
}

func TestVersionNullsPresent(t *testing.T) {
	mustJSON(t, wire.VersionResponse{Version: "1", StartedAt: "t", Impl: "go"},
		`{"version":"1","git_tag":null,"git_sha":null,"started_at":"t","python":"","impl":"go"}`)
}

func TestDeepCheckNullsPresent(t *testing.T) {
	mustJSON(t, wire.DeepCheck{Name: "graph", OK: true, State: "disabled"},
		`{"name":"graph","ok":true,"state":"disabled","detail":null,"latency_ms":null}`)
}

func TestStatsNulls(t *testing.T) {
	mustJSON(t, wire.StoreCount{Backend: "qdrant"}, `{"backend":"qdrant","available":false,"count":null}`)
	mustJSON(t, wire.TenantCollectionCount{Collection: "c", Label: "L"}, `{"collection":"c","label":"L","vector_count":null,"text_count":null}`)
	// restricted_to: nil = unrestricted (null), empty = restricted to nothing.
	if string(keys(t, wire.TenantsResponse{})["restricted_to"]) != "null" {
		t.Error("nil restricted_to must be null")
	}
	if string(keys(t, wire.TenantsResponse{RestrictedTo: []string{}})["restricted_to"]) != "[]" {
		t.Error("empty restricted_to must be []")
	}
	if string(keys(t, wire.TenantsResponse{})["policy"]) != "null" {
		t.Error("nil policy must be null")
	}
	mustJSON(t, wire.EndpointStatus{URL: "u"},
		`{"url":"u","reachable":false,"latency_ms":null,"detail":null,"in_flight":null,"pool_healthy":null}`)
}

// Prompt templates omit unset columns, max_output_tokens and slot label.
func TestTemplateOmits(t *testing.T) {
	mustJSON(t, wire.PromptTemplate{ID: "a", Version: 1, Hash: "h", Label: "L", Output: "text",
		Slots: []wire.TemplateSlot{{Name: "n", MaxLen: 3}}},
		`{"id":"a","version":1,"hash":"h","label":"L","output":"text","slots":[{"name":"n","required":false,"max_len":3}]}`)
	mustJSON(t, wire.PromptTemplatesResponse{}, `{"templates":[]}`)
}

func TestEmptyCollectionsNeverNull(t *testing.T) {
	mustJSON(t, wire.CollectionsResponse{}, `{"collections":[],"default":""}`)
	mustJSON(t, wire.ChunksResponse{}, `{"chunks":[]}`)
	mustJSON(t, wire.JobsResponse{}, `{"jobs":[]}`)
	mustJSON(t, wire.DocumentList(nil), `[]`)
	mustJSON(t, wire.AvailableModelsResponse{}, `{"models":[]}`)
	mustJSON(t, wire.ModelsStatusResponse{}, `{"models":[]}`)
	mustJSON(t, wire.DeepHealthResponse{Status: "ok"}, `{"status":"ok","checks":[]}`)
}

// Error: detail is always present (even null); reason and request_id only
// when set; key order is detail, reason, request_id.
func TestErrorBody(t *testing.T) {
	mustJSON(t, wire.Error{Detail: "nope"}, `{"detail":"nope"}`)
	mustJSON(t, wire.Error{Detail: "x", Reason: "timeout", RequestID: "0123456789abcdef"},
		`{"detail":"x","reason":"timeout","request_id":"0123456789abcdef"}`)
	mustJSON(t, wire.Error{Detail: "x", RequestID: "0123456789abcdef"}, `{"detail":"x","request_id":"0123456789abcdef"}`)
	mustJSON(t, wire.Error{}, `{"detail":null}`)
}

func TestMarshalDoesNotEscapeHTMLOrASCII(t *testing.T) {
	mustJSON(t, wire.HealthResponse{Status: "a<b>&é"}, `{"status":"a<b>&é"}`)
}
