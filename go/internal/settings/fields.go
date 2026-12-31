package settings

// The field table. Python rows are in config.py order and are checked
// against config.py by TestFieldsMatchConfigPy (name, annotation kind,
// default) and against the ctl's classification by the class-equality test
// in internal/ctl/settings. A new Python field fails that test until it is
// listed here, with Phase 0 if the Go API does not read it.
//
// Validators of config.py NOT mirrored (all on Phase-0 fields, which the Go
// API does not read): COLLECTION_REGISTRY_NAME (ops.ingest_target.
// validate_registry_name). Every other config.py field validator and both
// model validators are mirrored, by Kind/Allowed/Range here or in Load.

var fields = []Field{
	{Name: "OPENAI_API_KEY", Kind: String, Class: Secret, Phase: 1, Source: "config.py:96"},
	{Name: "RERANKER_API_KEY", Kind: String, Class: Secret, Phase: 1, Source: "config.py:101"},
	{Name: "EMBEDDING_MODEL", Kind: String, Default: "text-embedding-3-small", Class: Public, Phase: 1, Source: "config.py:102"},
	{Name: "LLM_MODEL", Kind: String, Default: "gpt-4o-mini", Class: Public, Phase: 1, Source: "config.py:103"},
	{Name: "LLM_ENDPOINT", Kind: String, Class: ExecutableSurface, Phase: 1, Source: "config.py:108", URL: true},
	{Name: "VECTOR_BACKEND", Kind: String, Default: "qdrant", Class: Public, Phase: 1, Source: "config.py:111"},
	{Name: "REQUIRE_DURABLE_BACKENDS", Kind: Bool, Default: "true", Class: Public, Phase: 1, Source: "config.py:118"},
	{Name: "QDRANT_URL", Kind: String, Default: "http://localhost:6333", Class: ExecutableSurface, Phase: 1, Source: "config.py:119", URL: true},
	{Name: "QDRANT_API_KEY", Kind: String, Class: Secret, Phase: 1, Source: "config.py:120"},
	{Name: "QDRANT_COLLECTION", Kind: String, Default: "ragstack", Class: Public, Phase: 1, Source: "config.py:121"},
	{Name: "QDRANT_TIMEOUT", Kind: Int, Default: "30", Class: Public, Phase: 1, Source: "config.py:128"},
	{Name: "QDRANT_POSTMORTEM_PROBE", Kind: Bool, Default: "false", Class: Public, Source: "config.py:136"},
	{Name: "QDRANT_UPSERT_BATCH_SIZE", Kind: Int, Default: "256", Class: Public, Source: "config.py:142"},
	{Name: "QDRANT_UPSERT_CONCURRENCY", Kind: Int, Default: "1", Class: Public, Source: "config.py:143"},
	{Name: "QDRANT_UPSERT_MAX_BYTES", Kind: Int, Default: "29360128", Range: Range{HasMin: true, Min: 0, MinExclusive: true}, Class: Public, Source: "config.py:151"},
	{Name: "QDRANT_VECTOR_DATATYPE", Kind: Enum, Allowed: []string{"float32", "float16"}, Fold: true, Default: "float16", Class: Public, Phase: 1, Source: "config.py:172"},
	{Name: "QDRANT_SEARCH_HNSW_EF", Kind: Int, Optional: true, Range: Range{HasMin: true, Min: 1, HasMax: true, Max: 4096}, BlankIsUnset: true, Class: Public, Phase: 1, Source: "config.py:190"},
	// #1078. Phase 0: Python sends both with every vector search; the Go
	// search body does not send them yet (#1124).
	{Name: "QDRANT_SEARCH_QUANTIZATION_RESCORE", Kind: Bool, Optional: true, BlankIsUnset: true, Class: Public, Source: "config.py:221"},
	{Name: "QDRANT_SEARCH_QUANTIZATION_OVERSAMPLING", Kind: Float, Optional: true, Range: Range{HasMin: true, Min: 1, HasMax: true, Max: 256}, BlankIsUnset: true, Class: Public, Source: "config.py:222"},
	{Name: "QDRANT_COLLECTION_EXPLICIT", Kind: String, Class: Public, Phase: 1, Source: "config.py:217"},
	{Name: "QDRANT_COLLECTION_ROUTES", Kind: JSONMap, Default: "{}", Class: ExecutableSurface, Phase: 1, Source: "config.py:229", URL: true},
	{Name: "COLLECTIONS_FILE", Kind: String, Class: ExecutableSurface, Phase: 1, Source: "config.py:244"},
	{Name: "COLLECTIONS_JSON", Kind: String, Class: Public, Phase: 1, Source: "config.py:245"},
	{Name: "DEFAULT_COLLECTION_ID", Kind: String, Class: Public, Phase: 1, Source: "config.py:260"},
	{Name: "COLLECTION_STORE_BACKEND", Kind: String, Default: "json", Class: Public, Phase: 1, Source: "config.py:276"},
	{Name: "COLLECTION_STORE_PATH", Kind: String, Default: "ragstack_collections.db", Class: ExecutableSurface, Phase: 1, Source: "config.py:277"},
	{Name: "COLLECTION_STORE_DSN", Kind: String, Class: Secret, Phase: 1, Source: "config.py:278"},
	{Name: "COLLECTION_REGISTRY_NAME", Kind: String, Class: Public, Source: "config.py:307"},
	{Name: "MAX_COLLECTIONS", Kind: Int, Default: "100", Class: Public, Source: "config.py:340"},
	{Name: "MAX_CHUNKS_PER_COLLECTION", Kind: Int, Default: "50000", Class: Public, Phase: 1, Source: "config.py:360"},
	{Name: "DUPLICATE_POLICY", Kind: Enum, Allowed: []string{"refuse", "allow", "off"}, Fold: true, Default: "refuse", Class: Public, Source: "config.py:376"},
	{Name: "ALLOW_USER_COLLECTION_CREATE", Kind: Bool, Default: "true", Class: Public, Phase: 1, Source: "config.py:403"},
	{Name: "MAX_COLLECTIONS_PER_OWNER", Kind: Int, Default: "5", Class: Public, Phase: 1, Source: "config.py:421"},
	{Name: "COLLECTION_SPEC_GUARD", Kind: Bool, Default: "true", Class: Public, Source: "config.py:430"},
	{Name: "MODELS_REGISTRY_FILE", Kind: String, Class: ExecutableSurface, Phase: 1, Source: "config.py:434"},
	{Name: "MODEL_URL_ALLOWLIST", Kind: SplitList, Default: "[\"http://localhost\",\"http://127.0.0.1\"]", Class: ExecutableSurface, Phase: 1, Source: "config.py:439", URL: true},
	{Name: "COLLECTION_NAME_INCLUDE_CHUNK", Kind: Bool, Default: "false", Class: Public, Phase: 1, Source: "config.py:453"},
	{Name: "COLLECTION_MANIFEST_DIR", Kind: String, Class: ExecutableSurface, Phase: 1, Source: "config.py:459"},
	{Name: "EMBEDDING_API", Kind: String, Default: "sidecar", Class: Public, Phase: 1, Source: "config.py:462"},
	{Name: "EMBEDDING_SIDECAR_URL", Kind: String, Default: "http://localhost:50053", Class: ExecutableSurface, Phase: 1, Source: "config.py:463", URL: true},
	{Name: "EMBEDDING_ENDPOINTS", Kind: SplitList, Default: "[]", Class: ExecutableSurface, Phase: 1, Source: "config.py:473", URL: true},
	{Name: "EMBEDDING_MAX_CONCURRENCY", Kind: Int, Default: "8", Class: Public, Phase: 1, Source: "config.py:474"},
	{Name: "EMBEDDING_HEALTH_PATH", Kind: String, Default: "/health", Class: Public, Phase: 1, Source: "config.py:479"},
	{Name: "EMBEDDING_MODEL_DIM", Kind: Int, Default: "768", Class: Public, Phase: 1, Source: "config.py:487"},
	{Name: "EMBEDDING_EXTRA_BODY", Kind: ExtraBody, Default: "{}", Class: Public, Phase: 1, Source: "config.py:499"},
	{Name: "EMBEDDING_INPUT_NORMALIZE", Kind: Normalize, Default: "[]", Class: Public, Phase: 1, Source: "config.py:504"},
	{Name: "EMBEDDING_MAX_INPUT_CHARS", Kind: Int, Default: "0", Range: Range{HasMin: true, Min: 0, HasMax: true, Max: 2147483647}, Class: Public, Phase: 1, Source: "config.py:509"},
	{Name: "EMBEDDING_INPUT_OVERFLOW", Kind: Enum, Allowed: []string{"warn", "refuse"}, Fold: true, Default: "warn", Class: Public, Phase: 1, Source: "config.py:510"},
	{Name: "EMBEDDING_QUERY_PREFIX", Kind: Prefix, Class: Public, Phase: 1, Source: "config.py:524"},
	{Name: "EMBEDDING_PASSAGE_PREFIX", Kind: Prefix, Class: Public, Phase: 1, Source: "config.py:525"},
	{Name: "EMBEDDING_QUERY_EXTRA_BODY", Kind: ExtraBody, Default: "{}", Class: Public, Phase: 1, Source: "config.py:526"},
	{Name: "PUBLISHER_PROFILE", Kind: String, Default: "asm", Class: Public, Source: "config.py:601"},
	{Name: "DOI_ENRICHMENT_ENABLED", Kind: Bool, Default: "true", Class: Public, Phase: 1, Source: "config.py:642"},
	{Name: "DOI_ENRICHMENT_PUBMED_IDS", Kind: Bool, Default: "true", Class: Public, Source: "config.py:646"},
	{Name: "DOI_ENRICHMENT_MAILTO", Kind: String, Class: Public, Source: "config.py:650"},
	{Name: "DOI_ENRICHMENT_CACHE_DIR", Kind: String, Class: ExecutableSurface, Source: "config.py:654"},
	{Name: "DOI_ENRICHMENT_TIMEOUT", Kind: Float, Default: "10.0", Class: Public, Source: "config.py:655"},
	{Name: "DOI_ENRICHMENT_CONCURRENCY", Kind: Int, Default: "4", Class: Public, Source: "config.py:658"},
	{Name: "DOI_ENRICHMENT_DATACITE_FALLBACK", Kind: Bool, Default: "true", Class: Public, Source: "config.py:662"},
	{Name: "DOI_ENRICHMENT_USER_AGENT", Kind: String, Class: Public, Source: "config.py:665"},
	{Name: "CHUNK_METHOD", Kind: Enum, Allowed: []string{"fixed", "fixed_token", "sentence", "words", "semantic", "semantic_pooled"}, Default: "fixed_token", Class: Public, Phase: 1, Source: "config.py:685"},
	{Name: "CHUNK_SIZE", Kind: Int, Default: "512", Class: Public, Phase: 1, Source: "config.py:688"},
	{Name: "CHUNK_OVERLAP", Kind: Int, Default: "64", Class: Public, Phase: 1, Source: "config.py:689"},
	{Name: "CHUNK_BUFFER_SIZE", Kind: Int, Default: "3", Class: Public, Source: "config.py:693"},
	{Name: "CHUNK_BREAKPOINT_PERCENTILE", Kind: Float, Default: "80.0", Class: Public, Source: "config.py:694"},
	{Name: "CHUNK_MIN_LENGTH", Kind: Int, Default: "500", Class: Public, Source: "config.py:695"},
	{Name: "CHUNK_MAX_TOKENS", Kind: Int, Optional: true, Class: Public, Phase: 1, Source: "config.py:709"},
	{Name: "CHUNK_TOKEN_COUNTER", Kind: String, Default: "hf", Class: Public, Phase: 1, Source: "config.py:710"},
	{Name: "BOILERPLATE_DETECTION_ENABLED", Kind: Bool, Default: "true", Class: Public, Source: "config.py:776"},
	{Name: "BOILERPLATE_DROP", Kind: Bool, Default: "false", Class: Public, Source: "config.py:782"},
	{Name: "BOILERPLATE_CONFIG_JSON", Kind: String, Class: Public, Source: "config.py:788"},
	{Name: "SYMBOL_GLOSSARY_EXTRACTION", Kind: String, Default: "rules", Class: Public, Source: "config.py:812"},
	{Name: "SYMBOL_GLOSSARY_LLM_ENDPOINT", Kind: String, Class: ExecutableSurface, Source: "config.py:818", URL: true},
	{Name: "SYMBOL_GLOSSARY_LLM_MODEL", Kind: String, Class: Public, Source: "config.py:819"},
	{Name: "SYMBOL_GLOSSARY_LLM_API_KEY_ENV", Kind: String, Default: "OPENAI_API_KEY", Class: ExecutableSurface, Source: "config.py:823"},
	{Name: "SYMBOL_GLOSSARY_LLM_INPUTS_JSON", Kind: String, Default: "{}", Class: Public, Source: "config.py:831"},
	{Name: "STRUCTURE_METADATA", Kind: String, Default: "off", Class: Public, Source: "config.py:847"},
	{Name: "SYMBOL_GLOSSARY_CONFIG_JSON", Kind: String, Class: Public, Source: "config.py:849"},
	{Name: "SYMBOL_GLOSSARY_CACHE_PATH", Kind: String, Class: ExecutableSurface, Source: "config.py:851"},
	{Name: "TEXT_SYMBOL_GLOSSARY_BOOST", Kind: Float, Default: "0.0", Class: Public, Phase: 1, Source: "config.py:857"},
	{Name: "EMBEDDING_MAX_BATCH_ITEMS", Kind: Int, Default: "64", Class: Public, Source: "config.py:863"},
	{Name: "EMBEDDING_MAX_BATCH_TOKENS", Kind: Int, Default: "8192", Class: Public, Source: "config.py:864"},
	{Name: "EMBEDDING_CHARS_PER_TOKEN", Kind: Int, Default: "4", Class: Public, Source: "config.py:865"},
	{Name: "INGEST_ROOT", Kind: String, Class: ExecutableSurface, Source: "config.py:870"},
	{Name: "MAX_DOCUMENT_BYTES", Kind: Int, Default: "50000000", Class: Public, Phase: 1, Source: "config.py:871"},
	{Name: "MAX_UPLOAD_FILES", Kind: Int, Default: "50", Class: Public, Phase: 1, Source: "config.py:885"},
	{Name: "MAX_UPLOAD_BYTES_PER_REQUEST", Kind: Int, Default: "500000000", Class: Public, Phase: 1, Source: "config.py:886"},
	{Name: "UPLOAD_CONTENT_TYPES", Kind: SplitList, Default: "[\"application/pdf\",\"text/plain\",\"text/markdown\",\"application/xml\",\"text/xml\"]", Class: Public, Phase: 1, Source: "config.py:887"},
	{Name: "INGEST_CONCURRENCY", Kind: Int, Default: "4", Class: Public, Phase: 1, Source: "config.py:901"},
	{Name: "INGEST_SHARD_SIZE", Kind: Int, Default: "64", Class: Public, Phase: 1, Source: "config.py:902"},
	{Name: "INGEST_BACKEND", Kind: String, Default: "local", Class: Public, Phase: 1, Source: "config.py:917"},
	{Name: "INGEST_WORKER_UNSUPPORTED_METHODS", Kind: String, Default: "semantic,semantic_pooled", Class: Public, Source: "config.py:931"},
	{Name: "GOWE_URL", Kind: String, Default: "http://localhost:8091", Class: ExecutableSurface, Phase: 1, Source: "config.py:933", URL: true},
	{Name: "GOWE_TOKEN", Kind: String, Class: Secret, Source: "config.py:934"},
	{Name: "GOWE_WORKFLOW_CWL", Kind: String, Class: ExecutableSurface, Source: "config.py:935"},
	{Name: "GOWE_WORKFLOW_NAME", Kind: String, Default: "ragstack-bulk-ingest", Class: Public, Source: "config.py:937"},
	{Name: "GOWE_WORKFLOW_INPUTS_JSON", Kind: String, Default: "{}", Class: Public, Source: "config.py:941"},
	{Name: "GOWE_WORKER_GROUP", Kind: String, Class: Public, Source: "config.py:942"},
	{Name: "GOWE_IMAGE_DIRS", Kind: String, Class: ExecutableSurface, Source: "config.py:952"},
	{Name: "GOWE_TOOL_IMAGE", Kind: String, Class: Unsupported, Source: "config.py:959"},
	{Name: "GOWE_POLL_INTERVAL", Kind: Float, Default: "5.0", Class: Public, Source: "config.py:960"},
	{Name: "GOWE_TIMEOUT", Kind: Float, Default: "7200.0", Class: Public, Source: "config.py:961"},
	{Name: "GOWE_SHARDS_INPUT_KEY", Kind: String, Default: "pdfs", Class: Public, Source: "config.py:968"},
	{Name: "GOWE_RECEIPTS_OUTPUT_KEY", Kind: String, Default: "receipts", Class: Public, Source: "config.py:969"},
	{Name: "GOWE_OUTPUT_WAIT_TIMEOUT", Kind: Float, Default: "600.0", Class: Public, Source: "config.py:975"},
	{Name: "WORKSPACE_URL", Kind: String, Default: "https://p3.theseed.org/services/Workspace", Class: ExecutableSurface, Source: "config.py:981", URL: true},
	{Name: "WORKSPACE_TIMEOUT", Kind: Float, Default: "60.0", Class: Public, Source: "config.py:982"},
	{Name: "TENANT_MAX_CONCURRENCY", Kind: Int, Default: "0", Class: Public, Phase: 1, GoDefault: "8", Source: "config.py:989"},
	{Name: "RATE_LIMIT_INGEST_PER_HOUR", Kind: Int, Default: "10", Class: Public, Source: "config.py:999"},
	{Name: "RATE_LIMIT_COLLECTIONS_CREATE_PER_HOUR", Kind: Int, Default: "5", Class: Public, Source: "config.py:1000"},
	{Name: "RATE_LIMIT_SHARES_PER_HOUR", Kind: Int, Default: "60", Class: Public, Source: "config.py:1001"},
	{Name: "MAX_JSON_BODY_BYTES", Kind: Int, Default: "1000000", Class: Public, Source: "config.py:1011"},
	{Name: "MAX_TOP_K", Kind: Int, Default: "100", Class: Public, Phase: 1, Source: "config.py:1013"},
	{Name: "MAX_CHUNK_IDS", Kind: Int, Default: "200", Class: Public, Phase: 1, Source: "config.py:1015"},
	{Name: "MAX_LIST_LIMIT", Kind: Int, Default: "500", Class: Public, Phase: 1, Source: "config.py:1019"},
	{Name: "JOB_STORE_BACKEND", Kind: String, Default: "memory", Class: Public, Phase: 1, Source: "config.py:1024"},
	{Name: "JOB_STORE_PATH", Kind: String, Default: "ragstack_jobs.db", Class: ExecutableSurface, Phase: 1, Source: "config.py:1025"},
	{Name: "GRADING_STORE_BACKEND", Kind: String, Default: "memory", Class: Public, Source: "config.py:1033"},
	{Name: "GRADING_STORE_PATH", Kind: String, Default: "ragstack_grading.db", Class: ExecutableSurface, Source: "config.py:1034"},
	{Name: "TEXT_BACKEND", Kind: String, Default: "memory", Class: Public, Phase: 1, Source: "config.py:1039"},
	{Name: "ELASTICSEARCH_URL", Kind: String, Default: "http://localhost:9200", Class: ExecutableSurface, Phase: 1, Source: "config.py:1040", URL: true},
	{Name: "ELASTICSEARCH_INDEX", Kind: String, Default: "ragstack", Class: Public, Phase: 1, Source: "config.py:1041"},
	{Name: "ELASTICSEARCH_API_KEY", Kind: String, Class: Secret, Phase: 1, Source: "config.py:1042"},
	{Name: "ELASTICSEARCH_TIMEOUT", Kind: Float, Optional: true, Class: Public, Phase: 1, Source: "config.py:1049"},
	{Name: "ES_COLLECTION_ROUTES", Kind: JSONMap, Default: "{}", Class: ExecutableSurface, Phase: 1, Source: "config.py:1078", URL: true},
	{Name: "GRAPH_BACKEND", Kind: String, Default: "memory", Class: Public, Phase: 1, Source: "config.py:1086"},
	{Name: "NEO4J_URI", Kind: String, Default: "bolt://localhost:7687", Class: ExecutableSurface, Phase: 1, Source: "config.py:1087", URL: true},
	{Name: "NEO4J_USER", Kind: String, Default: "neo4j", Class: Public, Phase: 1, Source: "config.py:1088"},
	{Name: "NEO4J_PASSWORD", Kind: String, Default: "ragstack", Class: Secret, Phase: 1, Source: "config.py:1089"},
	{Name: "NEO4J_DATABASE", Kind: String, Class: Public, Phase: 1, Source: "config.py:1090"},
	{Name: "KG_EXTRACTION_ENABLED", Kind: Bool, Default: "false", Class: Public, Phase: 1, Source: "config.py:1100"},
	{Name: "KG_EXTRACTION_MAX_CHUNKS", Kind: Int, Default: "0", Class: Public, Source: "config.py:1101"},
	{Name: "KG_EXTRACTION_MAX_TRIPLES_PER_CHUNK", Kind: Int, Default: "0", Class: Public, Source: "config.py:1102"},
	{Name: "GRAPH_MAX_TRIPLES_PER_COLLECTION", Kind: Int, Default: "200000", Class: Public, Source: "config.py:1133"},
	{Name: "GRAPH_EXTRACTION_JOBS_PER_OWNER", Kind: Int, Default: "1", Class: Public, Source: "config.py:1134"},
	{Name: "GRAPH_EXTRACTION_MAX_FAILED_FRACTION", Kind: Float, Default: "0.5", Class: Public, Source: "config.py:1135"},
	{Name: "GRAPH_EXTRACT_CONCURRENCY", Kind: Int, Default: "8", Class: Public, Source: "config.py:1136"},
	{Name: "GRAPH_EXTRACT_CWL", Kind: String, Class: ExecutableSurface, Source: "config.py:1137"},
	{Name: "GRAPH_EXTRACT_WORKFLOW_NAME", Kind: String, Default: "ragstack-graph-extract", Class: Public, Source: "config.py:1138"},
	{Name: "GRAPH_EXTRACT_INPUTS_JSON", Kind: String, Default: "{}", Class: Public, Source: "config.py:1139"},
	{Name: "POSTGRES_DSN", Kind: String, Default: "postgresql+asyncpg://ragstack:ragstack@localhost/ragstack", Class: Secret, Phase: 1, Source: "config.py:1142"},
	{Name: "REDIS_URL", Kind: String, Default: "redis://localhost:6379", Class: ExecutableSurface, Source: "config.py:1145", URL: true},
	{Name: "API_KEYS", Kind: JSONList, Default: "[]", Class: Secret, Phase: 1, Source: "config.py:1148"},
	{Name: "API_KEY_TENANTS", Kind: JSONMap, Default: "{}", Class: Secret, Phase: 1, Source: "config.py:1152"},
	{Name: "API_KEY_ROLES", Kind: JSONMap, Default: "{}", Class: Secret, Phase: 1, Source: "config.py:1159"},
	{Name: "DEFAULT_ROLE", Kind: String, Default: "user", Class: Public, Phase: 1, Source: "config.py:1163"},
	{Name: "SERVICE_ACCOUNT_DISABLED_CACHE_TTL_SECONDS", Kind: Int, Default: "30", Class: Public, Phase: 1, Source: "config.py:1176"},
	{Name: "ADMIN_SUBJECTS", Kind: SplitList, Default: "[]", Class: Public, Phase: 1, Source: "config.py:1195"},
	{Name: "ADMIN_ROLE_CACHE_TTL_SECONDS", Kind: Int, Default: "30", Class: Public, Phase: 1, Source: "config.py:1209"},
	{Name: "IDENTITY_PROVIDER", Kind: String, Default: "none", Class: Public, Phase: 1, Source: "config.py:1218"},
	{Name: "IDENTITY_ISSUER_ALLOWLIST", Kind: SplitList, Default: "[\"https://user.patricbrc.org/public_key\",\"https://user.bv-brc.org/public_key\",\"https://user.alpha.patricbrc.org/public_key\",\"https://user.beta.patricbrc.org/public_key\"]", Class: Public, Phase: 1, Source: "config.py:1224", URL: true},
	{Name: "IDENTITY_CACHE_TTL_SECONDS", Kind: Int, Default: "300", Class: Public, Phase: 1, Source: "config.py:1240"},
	{Name: "IDENTITY_KEY_CACHE_TTL_SECONDS", Kind: Int, Default: "86400", Class: Public, Phase: 1, Source: "config.py:1242"},
	{Name: "IDENTITY_HTTP_TIMEOUT_SECONDS", Kind: Float, Default: "5.0", Class: Public, Phase: 1, Source: "config.py:1243"},
	{Name: "IDENTITY_CLOCK_SKEW_SECONDS", Kind: Int, Default: "300", Class: Public, Phase: 1, Source: "config.py:1245"},
	{Name: "IDENTITY_OIDC_ISSUER", Kind: String, Class: Public, Source: "config.py:1252", URL: true},
	{Name: "IDENTITY_OIDC_CLIENT_IDS", Kind: SplitList, Default: "[]", Class: Public, Source: "config.py:1253"},
	{Name: "IDENTITY_OIDC_ALLOWED_ISSUERS", Kind: SplitList, Default: "[]", Class: Public, Source: "config.py:1254", URL: true},
	{Name: "IDENTITY_OIDC_ISSUER_LABEL", Kind: String, Default: "oidc", Class: Public, Source: "config.py:1258"},
	{Name: "USER_STORE_BACKEND", Kind: String, Default: "memory", Class: Public, Phase: 1, Source: "config.py:1277"},
	{Name: "USER_STORE_PATH", Kind: String, Default: "ragstack_users.db", Class: ExecutableSurface, Phase: 1, Source: "config.py:1278"},
	{Name: "USER_STORE_DSN", Kind: String, Class: Secret, Phase: 1, Source: "config.py:1279"},
	{Name: "ACL_BACKFILL_OWNER", Kind: String, Default: "legacy:admin", Class: Public, Phase: 1, Source: "config.py:1289"},
	{Name: "TENANT_COLLECTIONS", Kind: JSONListMap, Default: "{}", Class: Public, Phase: 1, Source: "config.py:1298"},
	{Name: "ALLOWED_ORIGINS", Kind: JSONList, Default: "[\"*\"]", Class: Public, Phase: 1, Source: "config.py:1299"},
	{Name: "ROOT_PATH", Kind: String, Class: ExecutableSurface, Phase: 1, Source: "config.py:1316"},
	{Name: "TOP_K", Kind: Int, Default: "5", Class: Public, Phase: 1, Source: "config.py:1319"},
	{Name: "RETRIEVAL_CANDIDATE_MULTIPLIER", Kind: Int, Default: "2", Class: Public, Phase: 1, Source: "config.py:1323"},
	{Name: "RRF_K", Kind: Int, Default: "60", Class: Public, Phase: 1, Source: "config.py:1324"},
	{Name: "RETRIEVAL_MAX_PER_DOC", Kind: Int, Default: "0", Class: Public, Phase: 1, Source: "config.py:1332"},
	{Name: "RETRIEVAL_DEMOTE_BOILERPLATE", Kind: Bool, Default: "false", Class: Public, Phase: 1, Source: "config.py:1341"},
	{Name: "MULTIQUERY_N", Kind: Int, Default: "3", Class: Public, Phase: 1, Source: "config.py:1342"},
	{Name: "GRAPH_CONTEXT_SCORE", Kind: Float, Default: "0.5", Class: Public, Phase: 1, Source: "config.py:1348"},
	{Name: "GRAPH_CONTEXT_DEPTH", Kind: Int, Default: "1", Class: Public, Phase: 1, Source: "config.py:1349"},
	{Name: "GRAPH_MIN_CONFIDENCE", Kind: Int, Default: "0", Class: Public, Phase: 1, Source: "config.py:1354"},
	{Name: "GRAPH_QUERY_ENTITY_MAX", Kind: Int, Default: "5", Class: Public, Phase: 1, Source: "config.py:1360"},
	{Name: "GRAPH_QUERY_NGRAM_MAX", Kind: Int, Default: "3", Class: Public, Phase: 1, Source: "config.py:1361"},
	{Name: "LLM_MAX_CONTEXT_CHARS", Kind: Int, Default: "8000", Class: Public, Phase: 1, Source: "config.py:1363"},
	{Name: "PROMPT_TEMPLATES_FILE", Kind: String, Class: ExecutableSurface, Phase: 1, Source: "config.py:1370"},
	{Name: "LLM_MAX_OUTPUT_TOKENS", Kind: Int, Default: "512", Range: Range{HasMin: true, Min: 1, HasMax: true, Max: 100000}, Class: Secret, Phase: 1, Source: "config.py:1387"},
	{Name: "RERANKER_MODEL", Kind: String, Default: "BAAI/bge-reranker-v2-m3", Class: Public, Phase: 1, Source: "config.py:1388"},
	{Name: "RERANK_ENABLED", Kind: Bool, Default: "true", Class: Public, Phase: 1, Source: "config.py:1397"},
	{Name: "RERANK_CANDIDATES", Kind: Int, Default: "50", Class: Public, Phase: 1, Source: "config.py:1398"},
	{Name: "RERANK_INCLUDE_SYMBOL_GLOSSARY", Kind: Bool, Default: "true", Class: Public, Phase: 1, Source: "config.py:1412"},
	{Name: "RERANK_GLOSSARY_TIMEOUT", Kind: Float, Default: "2.0", Class: Public, Phase: 1, Source: "config.py:1419"},
	{Name: "CROSSENCODER_SIDECAR_URL", Kind: String, Default: "http://localhost:50052", Class: ExecutableSurface, Phase: 1, Source: "config.py:1420", URL: true},
	{Name: "RERANKER_TIMEOUT", Kind: Float, Default: "30.0", Range: Range{HasMin: true, Min: 0, MinExclusive: true}, Class: Public, Phase: 1, Source: "config.py:1425"},
	{Name: "RERANKER_PROVIDER", Kind: Enum, Allowed: []string{"sidecar", "vllm"}, Fold: true, Default: "sidecar", Class: Public, Phase: 1, Source: "config.py:1433"},
	{Name: "RERANKER_BASE_URL", Kind: String, Class: ExecutableSurface, Phase: 1, Source: "config.py:1437", URL: true},
	{Name: "RERANKER_FALLBACK", Kind: Enum, Allowed: []string{"sidecar", "none"}, Fold: true, Default: "sidecar", Class: Public, Phase: 1, Source: "config.py:1440"},
	{Name: "RERANKER_FALLBACK_MODEL", Kind: String, Default: "BAAI/bge-reranker-v2-m3", Class: Public, Phase: 1, Source: "config.py:1444"},
	{Name: "RERANKER_BREAKER_THRESHOLD", Kind: Int, Default: "3", Range: Range{HasMin: true, Min: 0}, Class: Public, Phase: 1, Source: "config.py:1447"},
	{Name: "RERANKER_BREAKER_COOLDOWN", Kind: Float, Default: "60.0", Range: Range{HasMin: true, Min: 0, Finite: true}, Class: Public, Phase: 1, Source: "config.py:1450"},
	{Name: "RERANKER_STRICT_MAX_WAIT", Kind: Float, Default: "120.0", Range: Range{HasMin: true, Min: 0, Finite: true}, Class: Public, Phase: 1, Source: "config.py:1453"},
	{Name: "LOG_LEVEL", Kind: String, Default: "INFO", Class: Public, Phase: 1, Source: "config.py:1507"},
	{Name: "LOG_FORMAT", Kind: String, Default: "logfmt", Class: Public, Phase: 1, Source: "config.py:1514"},
	{Name: "ACCESS_LOG_REPLACED", Kind: Bool, Default: "true", Class: Public, Source: "config.py:1527"},
	{Name: "LOG_DAMPEN_LOGGERS", Kind: SplitList, Default: "[\"httpx\",\"httpcore\",\"elastic_transport\",\"urllib3\"]", Class: Public, Phase: 1, Source: "config.py:1547"},
	{Name: "LATENCY_ROLLUP_SECONDS", Kind: Float, Default: "300.0", Class: Public, Phase: 1, Source: "config.py:1563"},
	{Name: "OTEL_EXPORTER_OTLP_ENDPOINT", Kind: String, Class: ExecutableSurface, Source: "config.py:1564", URL: true},
	{Name: "COLLECTION_ACCESS_FLUSH_SECONDS", Kind: Float, Default: "60.0", Class: Public, Phase: 1, Source: "config.py:1579"},
	{Name: "COLLECTION_STATE_CACHE_SECONDS", Kind: Float, Default: "5.0", Class: Public, Phase: 1, Source: "config.py:1585"},
	{Name: "COLLECTION_RESTORE_RETRY_AFTER", Kind: Int, Default: "30", Class: Public, Phase: 1, Source: "config.py:1588"},
	{Name: "COLLECTION_RESTORE_TIMEOUT", Kind: Float, Default: "3600.0", Class: Public, Source: "config.py:1593"},
	{Name: "COLLECTION_RESTORE_POLL_INTERVAL", Kind: Float, Default: "5.0", Class: Public, Source: "config.py:1594"},
	{Name: "COLLECTION_RESTORE_CWL", Kind: String, Class: ExecutableSurface, Source: "config.py:1597"},
	{Name: "COLLECTION_RESTORE_WORKFLOW_NAME", Kind: String, Default: "ragstack-restore-collection", Class: Public, Source: "config.py:1598"},
	{Name: "COLLECTION_RESTORE_INPUTS_JSON", Kind: String, Default: "{}", Class: Public, Source: "config.py:1604"},

	// Settings only the Go API has (plan section 5). Python ignores each of
	// them when it arrives as process environment, and REFUSES it in a .env
	// file it reads itself (Q4, verified: extra_forbidden).
	{Name: "REQUEST_DEADLINE_SECONDS", Kind: Float, Default: "60", Range: Range{HasMin: true, Min: 0, MinExclusive: true, Finite: true}, Class: Public, Phase: 1, Source: "go", GoOnly: true},
	{Name: "QUERY_PARTIAL_LEGS", Kind: Bool, Default: "false", Class: Public, Phase: 1, Source: "go", GoOnly: true},
	{Name: "TENANT_QUEUE_WAIT_SECONDS", Kind: Float, Default: "10", Range: Range{HasMin: true, Min: 0, Finite: true}, Class: Public, Phase: 1, Source: "go", GoOnly: true},
	{Name: "REGISTRY_RELOAD_SECONDS", Kind: Float, Default: "5", Range: Range{HasMin: true, Min: 0, Finite: true}, Class: Public, Phase: 1, Source: "go", GoOnly: true},
	// MODEL_URL_ALLOWLIST_PORTLESS_ANY=true restores Python's port rule for
	// MODEL_URL_ALLOWLIST (a portless entry permits any port). A migration
	// aid only: the Go default is strict (urlgate.go, plan "Corrected by
	// step P15").
	{Name: "MODEL_URL_ALLOWLIST_PORTLESS_ANY", Kind: Bool, Default: "false", Class: Public, Phase: 1, Source: "go", GoOnly: true},
	// GO_REGISTRY_TOUCH_ENABLED=true lets the Go API write `last_accessed_at`
	// into the SQLite collection registry (tenantapi/lifecycle, step P11: the
	// one Go write to that file). Default FALSE: the Go API writes no
	// registry file unless an operator turns this on; with it off, touches
	// are still counted in memory.
	{Name: "GO_REGISTRY_TOUCH_ENABLED", Kind: Bool, Default: "false", Class: Public, Phase: 1, Source: "go", GoOnly: true},
	// API keys in digest form (plan 5.4 stage B, step P26). API_KEY_DIGESTS
	// is a JSON list of "sha256:" + the 64 lower-case hex characters of a
	// key's SHA-256; the two maps are keyed by those entries and name each
	// one's tenant and role. The Go API accepts a key that is configured in
	// either form (tenantapi/authn.NewKeyTableWithDigests has the rules).
	// Secret class: the three live beside API_KEYS in secrets.env.
	{Name: "API_KEY_DIGESTS", Kind: JSONList, Default: "[]", Class: Secret, Phase: 1, Source: "go", GoOnly: true},
	{Name: "API_KEY_DIGEST_TENANTS", Kind: JSONMap, Default: "{}", Class: Secret, Phase: 1, Source: "go", GoOnly: true},
	{Name: "API_KEY_DIGEST_ROLES", Kind: JSONMap, Default: "{}", Class: Secret, Phase: 1, Source: "go", GoOnly: true},
}

// Fields returns a copy of the table, in table order.
func Fields() []Field {
	out := make([]Field, len(fields))
	for i, f := range fields {
		f.Allowed = append([]string(nil), f.Allowed...)
		out[i] = f
	}
	return out
}

// Lookup returns the field named name (exact, upper-case env name).
func Lookup(name string) (Field, bool) {
	for _, f := range fields {
		if f.Name == name {
			f.Allowed = append([]string(nil), f.Allowed...)
			return f, true
		}
	}
	return Field{}, false
}
