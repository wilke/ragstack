package wire

// ConfigResponse is GET /v1/config: an allowlist of operational settings, in
// the order of python/ragstack/api/routers/admin.py. Every key is always
// sent. DOIEnrichmentEnabled is emitted by Python and listed in openapi.yaml
// but missing from contracts/schemas/config_response.json (see
// contract_gaps_test.go).
type ConfigResponse struct {
	VectorBackend             string         `json:"vector_backend"`
	TextBackend               string         `json:"text_backend"`
	GraphBackend              string         `json:"graph_backend"`
	JobStoreBackend           string         `json:"job_store_backend"`
	RequireDurableBackends    bool           `json:"require_durable_backends"`
	QdrantURL                 string         `json:"qdrant_url"`
	QdrantCollection          string         `json:"qdrant_collection"`
	QdrantCollectionExplicit  string         `json:"qdrant_collection_explicit"`
	ElasticsearchURL          string         `json:"elasticsearch_url"`
	ElasticsearchIndex        string         `json:"elasticsearch_index"`
	Neo4jURI                  string         `json:"neo4j_uri"`
	EmbeddingAPI              string         `json:"embedding_api"`
	EmbeddingModel            string         `json:"embedding_model"`
	EmbeddingModelDim         int            `json:"embedding_model_dim"`
	EmbeddingEndpoints        []string       `json:"embedding_endpoints"`
	EmbeddingMaxConcurrency   int            `json:"embedding_max_concurrency"`
	EmbeddingExtraBody        map[string]any `json:"embedding_extra_body"`
	EmbeddingInputNormalize   []string       `json:"embedding_input_normalize"`
	EmbeddingMaxInputChars    int            `json:"embedding_max_input_chars"`
	EmbeddingInputOverflow    string         `json:"embedding_input_overflow"`
	ChunkMethod               string         `json:"chunk_method"`
	ChunkSize                 int            `json:"chunk_size"`
	ChunkOverlap              int            `json:"chunk_overlap"`
	ChunkMaxTokens            *int           `json:"chunk_max_tokens"`
	ChunkTokenCounter         string         `json:"chunk_token_counter"`
	TopK                      int            `json:"top_k"`
	RerankEnabled             bool           `json:"rerank_enabled"`
	RerankCandidates          int            `json:"rerank_candidates"`
	RerankerModel             string         `json:"reranker_model"`
	CrossencoderSidecarURL    string         `json:"crossencoder_sidecar_url"`
	RerankerProvider          string         `json:"reranker_provider"`
	RerankerBaseURL           string         `json:"reranker_base_url"`
	RerankerFallback          string         `json:"reranker_fallback"`
	RerankerFallbackModel     string         `json:"reranker_fallback_model"`
	RerankerTimeout           float64        `json:"reranker_timeout"`
	RerankerBreakerThreshold  int            `json:"reranker_breaker_threshold"`
	RerankerBreakerCooldown   float64        `json:"reranker_breaker_cooldown"`
	RerankerStrictMaxWait     float64        `json:"reranker_strict_max_wait"`
	RerankerAuthConfigured    bool           `json:"reranker_auth_configured"`
	RerankerBreakerState      *string        `json:"reranker_breaker_state"`
	KGExtractionEnabled       bool           `json:"kg_extraction_enabled"`
	IngestConcurrency         int            `json:"ingest_concurrency"`
	IngestShardSize           int            `json:"ingest_shard_size"`
	TenantMaxConcurrency      int            `json:"tenant_max_concurrency"`
	MaxDocumentBytes          int            `json:"max_document_bytes"`
	MaxChunksPerCollection    int            `json:"max_chunks_per_collection"`
	MaxUploadFiles            int            `json:"max_upload_files"`
	MaxUploadBytesPerRequest  int            `json:"max_upload_bytes_per_request"`
	UploadContentTypes        []string       `json:"upload_content_types"`
	DOIEnrichmentEnabled      bool           `json:"doi_enrichment_enabled"`
	AllowUserCollectionCreate bool           `json:"allow_user_collection_create"`
	MaxCollectionsPerOwner    int            `json:"max_collections_per_owner"`
	LogLevel                  string         `json:"log_level"`
}

func (c ConfigResponse) MarshalJSON() ([]byte, error) {
	type plain ConfigResponse
	c.EmbeddingEndpoints = strs(c.EmbeddingEndpoints)
	c.EmbeddingInputNormalize = strs(c.EmbeddingInputNormalize)
	c.UploadContentTypes = strs(c.UploadContentTypes)
	c.EmbeddingExtraBody = obj(c.EmbeddingExtraBody)
	return Marshal(plain(c))
}
