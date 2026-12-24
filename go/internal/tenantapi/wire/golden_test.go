package wire_test

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/ragstack/ragstack/internal/tenantapi/wire"
	"github.com/ragstack/ragstack/internal/tenantapi/wire/schematest"
)

var update = flag.Bool("update", false, "rewrite testdata/golden from the Go structs")

const (
	schemaDir  = "../../../../contracts/schemas"
	openapiYML = "../../../../contracts/openapi.yaml"
)

var loader = schematest.NewLoader(schemaDir)

// openapiSchemas dumps components.schemas of openapi.yaml as JSON through
// python3 + PyYAML (the approach internal/ctl/authz/gen takes), or skips.
func openapiSchemas(t *testing.T) any {
	t.Helper()
	out, err := exec.Command("python3", "-c",
		"import sys,json,yaml;print(json.dumps(yaml.safe_load(open(sys.argv[1]))['components']))",
		openapiYML).Output()
	if err != nil {
		t.Skipf("python3 with PyYAML unavailable: %v", err)
	}
	v, err := schematest.Parse(out)
	if err != nil {
		t.Fatal(err)
	}
	return map[string]any{"$ref": "", "components": v}
}

type goldenCase struct {
	name   string
	schema string // file in contracts/schemas, or "" for inline
	inline string // inline schema JSON (may $ref files in schemaDir)
	value  any
}

func s(v string) *string { return &v }

func goldenCases() []goldenCase {
	src1 := wire.Source{
		DocID: "PMC7081172", ChunkID: "PMC7081172_0012", Score: 0.8123,
		Content: "The spike protein binds ACE2 with nanomolar affinity & mediates entry.",
		Metadata: map[string]any{"tenant_id": "public", "year": 2020, "title": "Structure of the SARS-CoV-2 spike",
			"prev_chunk_id": nil, "next_chunk_id": "PMC7081172_0013", "authors": []any{"Wrapp", "McLellan"}},
	}
	src2 := src1
	src2.ChunkID, src2.Score = "PMC7081172_0013", 0.7001
	src2.Collection = s("open-access")
	src2.Context = []wire.ContextChunk{{ChunkID: "PMC7081172_0012", Position: -1, Content: "Preceding text."}}
	src3 := src1
	src3.SymbolGlossary = s("")
	return []goldenCase{
		{"health", "health_response.json", "", wire.HealthResponse{Status: "ok"}},
		{"deep_health_ok", "deep_health_response.json", "", wire.DeepHealthResponse{Status: "ok", Checks: []wire.DeepCheck{
			{Name: "vector", OK: true, State: "ok", Detail: s("qdrant"), LatencyMS: wire.Ptr(4.31)},
			{Name: "text", OK: true, State: "ok", Detail: s("elasticsearch"), LatencyMS: wire.Ptr(6.02)},
			{Name: "graph", OK: true, State: "disabled", Detail: s("graph backend disabled")},
			{Name: "reranker", OK: true, State: "ok", Detail: s("http://127.0.0.1:50052: bge-reranker-v2-m3"), LatencyMS: wire.Ptr(11.5)},
		}}},
		{"deep_health_degraded", "deep_health_response.json", "", wire.DeepHealthResponse{Status: "degraded", Checks: []wire.DeepCheck{
			{Name: "vector", OK: false, State: "down", Detail: s("qdrant: ConnectError: refused"), LatencyMS: wire.Ptr(3000.0)},
		}}},
		{"version_python", "version_response.json", "", wire.VersionResponse{Version: "1.6.28", GitTag: s("v1.6.28"),
			GitSHA: s("c000f31e9d1a4b7a8e2d5c6f0a1b2c3d4e5f6a7b"), StartedAt: "2026-12-23T04:12:00Z", Python: "3.12.4", Impl: "python"}},
		{"version_go_unknown_git", "version_response.json", "", wire.VersionResponse{Version: "1.6.28+c000f31", StartedAt: "2026-12-23T04:12:00Z", Impl: "go"}},
		{"query_minimal", "query_response.json", "", wire.QueryResponse{Answer: "[LLM not configured] retrieved 1 chunks for query 'spike'; top score 0.8123",
			Sources: []wire.Source{src1}, RewrittenQueries: []string{"spike"}}},
		{"query_full", "query_response.json", "", wire.QueryResponse{Answer: "ACE2 binding is mediated by the receptor-binding domain.",
			Sources: []wire.Source{src1, src2}, RewrittenQueries: []string{"spike receptor", "spike receptor binding domain"},
			Template: s("table-v1"), TemplateVersion: wire.Ptr(3), TemplateHash: s("9f2c1ab04d7e"), Model: s("gpt-oss-120b"),
			Truncated: wire.Ptr(true), RerankerModel: s("bge-reranker-v2-m3"),
			Degraded: []wire.DegradedEntry{{Component: "rewrite", Reason: "multiquery: TimeoutError: llm timed out"}}}},
		{"retrieve_minimal", "retrieve_response.json", "", wire.RetrieveResponse{Sources: []wire.Source{src1}}},
		{"retrieve_glossary_degraded", "retrieve_response.json", "", wire.RetrieveResponse{Sources: []wire.Source{src3, src2},
			RerankerModel: s("bge-reranker-v2-m3"),
			Degraded:      []wire.DegradedEntry{{Component: "embedding", Reason: "embedding_input_too_long: chars=9100 limit=8000 collection=open-access"}}}},
		// A partial retrieval leg (plan 5.2, P21): QUERY_PARTIAL_LEGS=true only.
		{"retrieve_partial_leg", "retrieve_response.json", "", wire.RetrieveResponse{Sources: []wire.Source{src1},
			Degraded: []wire.DegradedEntry{{Component: wire.ComponentVector, Reason: wire.ReasonTimeout}}}},
		{"query_partial_legs", "query_response.json", "", wire.QueryResponse{Answer: "ACE2 binding is mediated by the receptor-binding domain.",
			Sources: []wire.Source{src1, src2}, RewrittenQueries: []string{"spike receptor"},
			Degraded: []wire.DegradedEntry{{Component: wire.ComponentVector, Reason: wire.ReasonUnreachable},
				{Component: wire.ComponentText, Reason: wire.ReasonError}}}},
		{"retrieve_empty", "retrieve_response.json", "", wire.RetrieveResponse{}},
		{"collections", "collections_response.json", "", wire.CollectionsResponse{Default: "open-access", Collections: []wire.CollectionInfo{
			{ID: "open-access", Label: "Open access (tok512)", Model: "nvidia/llama-nemotron-embed-8b", Dim: 4096,
				ChunkMethod: s("token"), ChunkSize: wire.Ptr(512), Default: true, IsDefault: true, State: s("active"),
				ArchivePending: wire.Ptr(false), Versions: []int{1, 2}, Count: wire.Ptr(47600000), TextCount: wire.Ptr(47599812),
				Provenance: &wire.Provenance{Collection: "ragstack_oa_4096_tok512_ab12cd34", Model: "nvidia/llama-nemotron-embed-8b",
					Dim: wire.Ptr(4096), EmbeddingAPI: "openai", ChunkMethod: s("token"), ChunkSize: wire.Ptr(512), ChunkOverlap: wire.Ptr(64),
					ChunkParams: map[string]any{"tokenizer": "cl100k"}, SpecHash: "0a1b2c3d4e5f", Corpus: "pmc-oa", ChunkCount: wire.Ptr(47600000),
					IngestedAt: "2026-08-17T09:30:00Z", RagstackVersion: "1.6.2", Source: "ingest"},
				EmbeddingExtraBody: map[string]any{"input_type": "passage"}, EmbeddingInputNormalize: []string{"strip_whitespace"},
				EmbeddingMaxInputChars: 8000, EmbeddingInputOverflow: "warn", VectorDatatype: s("float16"),
				EmbeddingQueryPrefix: "query: ", EmbeddingPassagePrefix: "passage: ", EmbeddingQueryExtraBody: map[string]any{"input_type": "query"},
				EmbeddingOutputDim: wire.Ptr(2048)},
			{ID: "scratch", Label: "scratch", Model: "bge-large", Dim: 1024, Default: false, EmbeddingInputOverflow: "warn"},
		}}},
		{"collections_empty", "collections_response.json", "", wire.CollectionsResponse{}},
		{"chunks", "chunks_response.json", "", wire.ChunksResponse{Chunks: []wire.ChunkOut{
			{DocID: "PMC7081172", ChunkID: "PMC7081172_0013", Content: "Next paragraph.", Metadata: map[string]any{"prev_chunk_id": "PMC7081172_0012", "next_chunk_id": nil}},
			{DocID: "PMC7081172", ChunkID: "PMC7081172_0014", Content: "Another."}}}},
		{"chunks_empty", "chunks_response.json", "", wire.ChunksResponse{}},
		{"prompt_templates", "prompt_templates_response.json", "", wire.PromptTemplatesResponse{Templates: []wire.PromptTemplate{
			{ID: "table-v1", Version: 3, Hash: "9f2c1ab04d7e", Label: "Evidence table", Output: wire.OutputTable,
				Columns: []string{"Claim", "Evidence", "PMID"}, MaxOutputTokens: wire.Ptr(4096),
				Slots: []wire.TemplateSlot{{Name: "organism", Required: true, MaxLen: 120, Label: s("Organism")}, {Name: "note", MaxLen: 500}}},
			{ID: "summary", Version: 1, Hash: "11aa22bb33cc", Label: "Summary", Output: wire.OutputText},
		}}},
		{"prompt_templates_empty", "prompt_templates_response.json", "", wire.PromptTemplatesResponse{}},
		{"models_available", "available_models_response.json", "", wire.AvailableModelsResponse{Models: []wire.AvailableModel{
			{ID: "nemotron-8b-rerank", Task: wire.TaskReranker, Label: "Nemotron rerank 8B", Model: "nvidia/nemotron-rerank-8b", Provider: "router"},
			{ID: "gpt-oss", Task: wire.TaskLLM, Label: "gpt-oss-120b", Model: "gpt-oss-120b", Provider: "vllm"}}}},
		{"documents", "", `{"type":"array","items":{"$ref":"document_info.json"}}`, wire.DocumentList{
			{DocID: "PMC7081172", Source: "pmc/PMC7081172.xml", Metadata: map[string]any{"title": "Structure of the SARS-CoV-2 spike", "year": 2020}},
			{DocID: "doc-2", Source: "upload/a.pdf"}}},
		{"documents_empty", "", `{"type":"array","items":{"$ref":"document_info.json"}}`, wire.DocumentList{}},
		{"ingest_running", "ingest_response.json", "", wire.IngestResponse{JobID: "3f6b1c2e9a7d4e0f", Status: "running",
			Items: &wire.IngestItemCounts{Total: 12, Completed: 7, Failed: 1, Pending: 4}, Collection: s("open-access")}},
		{"ingest_completed", "ingest_response.json", "", wire.IngestResponse{JobID: "3f6b1c2e9a7d4e0f", Status: "completed",
			ChunkIDs: []string{"d1_0", "d1_1"}, Collection: s("scratch"), Warnings: []string{"symbol_glossary_degraded: 1 of 3 document(s) (timeout=1) endpoint host:8000"}}},
		{"ingest_unknown", "ingest_response.json", "", wire.IngestResponse{JobID: "nope", Status: wire.StatusUnknown}},
		{"jobs", "jobs_response.json", "", wire.JobsResponse{Jobs: []wire.JobSummary{
			{JobID: "3f6b1c2e9a7d4e0f", Status: "failed", Source: "/data/in/a.pdf", Error: "loader: bad xref", Chunks: 0, Items: wire.JobItemCounts{Failed: 1}},
			{JobID: "aa11bb22cc33dd44", Status: "completed", Source: "upload", Chunks: 310, Items: wire.JobItemCounts{Completed: 3}, Warnings: []string{"note"}}}}},
		{"jobs_empty", "jobs_response.json", "", wire.JobsResponse{}},
		{"config", "", "", configValue()}, // schema handled separately (see TestConfigGolden)
		{"stats_stores", "store_stats_response.json", "", wire.StoreStatsResponse{Tenants: []string{"hackathon", "public"},
			Vector: wire.StoreCount{Backend: "qdrant", Available: true, Count: wire.Ptr(47612345)},
			Text:   wire.StoreCount{Backend: "elasticsearch", Available: true, Count: wire.Ptr(47611002)},
			Graph:  wire.StoreCount{Backend: "disabled", Available: false}}},
		{"stats_models", "models_status_response.json", "", wire.ModelsStatusResponse{Models: []wire.ModelStatus{
			{Role: "embedding", Model: "nvidia/llama-nemotron-embed-8b", Backend: s("openai"), Dim: wire.Ptr(4096), Reachable: true,
				Endpoints: []wire.EndpointStatus{{URL: "http://gpu1:8001", Reachable: true, LatencyMS: wire.Ptr(8.4), InFlight: wire.Ptr(2), PoolHealthy: wire.Ptr(true)}}},
			{Role: "llm", Model: "", Reachable: false, Note: s("not configured"), Endpoints: []wire.EndpointStatus{}},
			{Role: "reranker", Model: "bge", Reachable: false, Endpoints: []wire.EndpointStatus{{URL: "http://gpu1:50052", Detail: s("ConnectError: refused"), LatencyMS: wire.Ptr(3.1)}}}}}},
		{"tenants_admin", "", "", wire.TenantsResponse{Tenant: "hackathon", Role: "admin", Readable: []string{"hackathon", "public"},
			AuthEnabled: true, Policy: map[string][]string{"hackathon": {"open-access"}}, RestrictedTo: []string{"open-access"},
			Tenants: []wire.TenantRow{{Tenant: "hackathon", Own: true, Collections: []wire.TenantCollectionCount{{Collection: "open-access", Label: "Open access", VectorCount: wire.Ptr(10), TextCount: wire.Ptr(10)}}},
				{Tenant: "public", Collections: []wire.TenantCollectionCount{{Collection: "open-access", Label: "Open access", VectorCount: wire.Ptr(47600000)}}}}}},
		{"tenants_nocounts", "", "", wire.TenantsResponse{Tenant: "default", Role: "user", Readable: []string{"default", "public"},
			Tenants: []wire.TenantRow{{Tenant: "default", Own: true, Collections: []wire.TenantCollectionCount{{Collection: "c", Label: "C"}}}}}},
		{"error_detail", "error.json", "", wire.Error{Detail: "collection not found"}},
		{"error_503_store", "error.json", "", wire.Error{Detail: "qdrant unavailable: ReadTimeout", Reason: wire.ReasonTimeout, RequestID: "0123456789abcdef"}},
		{"error_422", "error.json", "", wire.Error{Detail: []wire.ValidationItem{{Type: "missing", Loc: []any{"body", "query"}, Msg: "Field required"}}}},
		{"error_409_quota", "error.json", "", wire.Error{Detail: map[string]any{"error": "owner_quota_exceeded", "owned": 5, "limit": 5, "message": "limit reached"}}},
	}
}

func configValue() wire.ConfigResponse {
	return wire.ConfigResponse{VectorBackend: "qdrant", TextBackend: "elasticsearch", GraphBackend: "disabled", JobStoreBackend: "sqlite",
		RequireDurableBackends: true, QdrantURL: "http://127.0.0.1:6333", QdrantCollection: "ragstack", ElasticsearchURL: "http://127.0.0.1:9200",
		ElasticsearchIndex: "ragstack", EmbeddingAPI: "openai", EmbeddingModel: "nvidia/llama-nemotron-embed-8b", EmbeddingModelDim: 4096,
		EmbeddingEndpoints: []string{"http://gpu1:8001"}, EmbeddingMaxConcurrency: 8, EmbeddingExtraBody: map[string]any{"truncate": "END"},
		EmbeddingInputNormalize: []string{"strip_whitespace"}, EmbeddingMaxInputChars: 8000, EmbeddingInputOverflow: "warn",
		ChunkMethod: "token", ChunkSize: 512, ChunkOverlap: 64, ChunkTokenCounter: "cl100k", TopK: 5, RerankEnabled: true, RerankCandidates: 50,
		RerankerModel: "bge-reranker-v2-m3", CrossencoderSidecarURL: "http://127.0.0.1:50052", RerankerProvider: "vllm",
		RerankerBaseURL: "http://router:8000", RerankerFallback: "sidecar", RerankerFallbackModel: "bge-reranker-v2-m3", RerankerTimeout: 30.5,
		RerankerBreakerThreshold: 5, RerankerBreakerCooldown: 30, RerankerStrictMaxWait: 120, RerankerAuthConfigured: true,
		RerankerBreakerState: s("closed"), IngestConcurrency: 4, IngestShardSize: 100, TenantMaxConcurrency: 8, MaxDocumentBytes: 52428800,
		MaxChunksPerCollection: 0, MaxUploadFiles: 20, MaxUploadBytesPerRequest: 209715200, UploadContentTypes: []string{"application/pdf"},
		DOIEnrichmentEnabled: true, AllowUserCollectionCreate: true, MaxCollectionsPerOwner: 5, LogLevel: "INFO"}
}

func goldenPath(name string) string { return filepath.Join("testdata", "golden", name+".json") }

func TestGolden(t *testing.T) {
	for _, c := range goldenCases() {
		t.Run(c.name, func(t *testing.T) {
			got, err := wire.Marshal(c.value)
			if err != nil {
				t.Fatal(err)
			}
			if *update {
				if err := os.MkdirAll(filepath.Dir(goldenPath(c.name)), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(goldenPath(c.name), append(got, '\n'), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(goldenPath(c.name))
			if err != nil {
				t.Fatalf("%v (run with -update)", err)
			}
			if !bytes.Equal(bytes.TrimRight(want, "\n"), got) {
				t.Fatalf("marshalled body differs from golden file\n got: %s\nwant: %s", got, want)
			}
			// The same bytes must satisfy the contract schema.
			switch {
			case c.schema != "":
				if err := loader.Validate(c.schema, want); err != nil {
					t.Fatalf("%s: %v", c.schema, err)
				}
			case c.inline != "":
				sch, err := schematest.Parse([]byte(c.inline))
				if err != nil {
					t.Fatal(err)
				}
				if err := loader.ValidateSchema(sch, want); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

// The config and tenants contracts: config_response.json lacks the key Python
// emits (see contract_gaps_test.go), so the full body is checked against
// openapi.yaml and the JSON-schema check runs on the body minus that key;
// TenantsResponse exists only in openapi.yaml.
func TestConfigGolden(t *testing.T) {
	body, err := os.ReadFile(goldenPath("config"))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatal(err)
	}
	delete(m, "doi_enrichment_enabled")
	trimmed, _ := json.Marshal(m)
	if err := loader.Validate("config_response.json", trimmed); err != nil {
		t.Fatal(err)
	}
	root := openapiSchemas(t)
	root.(map[string]any)["$ref"] = "#/components/schemas/ConfigResponse"
	if err := loader.ValidateSchema(root, body); err != nil {
		t.Fatal(err)
	}
}

func TestTenantsGolden(t *testing.T) {
	for _, n := range []string{"tenants_admin", "tenants_nocounts"} {
		body, err := os.ReadFile(goldenPath(n))
		if err != nil {
			t.Fatal(err)
		}
		root := openapiSchemas(t)
		root.(map[string]any)["$ref"] = "#/components/schemas/TenantsResponse"
		if err := loader.ValidateSchema(root, body); err != nil {
			t.Fatalf("%s: %v", n, err)
		}
	}
}
