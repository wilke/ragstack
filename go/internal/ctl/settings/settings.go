// Package settings classifies tenant.env keys. Every key the ctl ever sees
// falls into exactly one class, and the class decides where the key may live
// (tenant.env vs secrets.env), who may edit it (HTTP API vs CLI-only), what
// the registry records (value vs fingerprint vs nothing) and what the
// redactors strip from every response, log, unit and bundle.
package settings

import (
	"regexp"
	"sort"
	"strings"
)

// Class of a tenant.env key.
type Class int

const (
	// Unsupported: not a known ragstack setting. Recorded as drift by adopt;
	// never edited by the ctl.
	Unsupported Class = iota
	// Public: a plain application setting; value lives in the registry and
	// may be edited through the typed env API.
	Public
	// Secret: credentials. Only ever in secrets.env; the registry keeps a
	// fingerprint; every redactor strips the value.
	Secret
	// ExecutableSurface: a path, URL or interpreter knob that decides WHAT
	// code runs or WHERE the process reaches. CLI-only, trusted operators.
	ExecutableSurface
)

func (c Class) String() string {
	switch c {
	case Public:
		return "public"
	case Secret:
		return "secret"
	case ExecutableSurface:
		return "executable-surface"
	default:
		return "unsupported"
	}
}

// secretExplicit are secret by name regardless of pattern.
var secretExplicit = set(
	"API_KEYS", "API_KEY_TENANTS", "API_KEY_ROLES",
	// The digest form of the same ledger (docs/design/go-api-phase1.md 5.4,
	// stage B): each entry is the SHA-256 of an API key. Secret class by name,
	// so the three always live beside API_KEYS in secrets.env, are never
	// accepted by the env API and are never shown — whatever the pattern
	// below becomes.
	"API_KEY_DIGESTS", "API_KEY_DIGEST_TENANTS", "API_KEY_DIGEST_ROLES",
)

// secretPattern is the key-shaped secret detector shared with the redactors
// (and with the sed in apptainer/new-tenant.sh's keep-mode diff).
// `(?i)`, because a key is secret-shaped whatever case somebody typed it in.
// A hand-edited `postgres_dsn=` or `Api_Key=` classified as Unsupported —
// which meant `env set` would take it, `tenant backup` would copy it into the
// public half of a bundle, and the redactors would leave it in a log.
var secretPattern = regexp.MustCompile(`(?i)(API_KEY[A-Z_]*|_KEY$|SECRET|PASSWORD|TOKEN|DSN|AUTH)`)

// publicDespitePattern are ragstack settings whose NAME trips secretPattern
// but whose value is a number or an identifier, never a credential. Listed
// explicitly so the exception is reviewable; anything not here that matches
// the pattern is treated as a secret (fail closed).
var publicDespitePattern = set(
	"CHUNK_MAX_TOKENS",
	"CHUNK_TOKEN_COUNTER",
	"EMBEDDING_MAX_BATCH_TOKENS",
	"EMBEDDING_CHARS_PER_TOKEN",
	"GOWE_RECEIPTS_OUTPUT_KEY",
	"GOWE_SHARDS_INPUT_KEY",
)

// surfaceDespitePattern are executable-surface settings whose NAME trips
// secretPattern but whose value is an identifier, never a credential.
var surfaceDespitePattern = set(
	// #847 G2b: the NAME of the worker-side variable the glossary step sends
	// as its model's bearer (default OPENAI_API_KEY). Not the key — but it
	// decides WHICH worker secret leaves for SYMBOL_GLOSSARY_LLM_ENDPOINT, so
	// it is CLI-only, beside that endpoint (an HTTP caller must not be able to
	// point it at another credential the worker holds).
	"SYMBOL_GLOSSARY_LLM_API_KEY_ENV",
)

// executableSurface keys decide what runs or where the process connects.
var executableSurface = set(
	"PYTHONPATH", "PATH", "HF_HOME",
	"INGEST_ROOT", "COLLECTION_MANIFEST_DIR",
	"USER_STORE_PATH", "JOB_STORE_PATH", "COLLECTION_STORE_PATH", "GRADING_STORE_PATH",
	"COLLECTIONS_FILE", "MODELS_REGISTRY_FILE", "DOI_ENRICHMENT_CACHE_DIR",
	// The two per-collection routing tables (JSON physical-store-name -> instance
	// URL) decide where the process connects for that collection, exactly as the
	// bare QDRANT_URL / ELASTICSEARCH_URL do for the tenant, so they are CLI-only
	// like those: an HTTP caller must not be able to repoint a corpus at another
	// instance. Twins, one class, together.
	"QDRANT_COLLECTION_ROUTES", "ES_COLLECTION_ROUTES",
	// PROMPT_TEMPLATES_FILE names a YAML/JSON file the API LOADS AND VALIDATES
	// AT STARTUP (ADR-0008): its records become the prompts the tenant answers
	// with. That is the same class as COLLECTIONS_FILE and the CWL paths — a
	// path whose content the process executes on — so it is CLI-editable by an
	// operator who can already see the file, and refused over HTTP, where a
	// session that could repoint it would be choosing what every answer says.
	"PROMPT_TEMPLATES_FILE",
	// The offline LLM symbol-glossary cache (#754/#763): a JSONL file the API
	// opens at ingest and whose records become text in the index — a host path
	// the process reads, DOI_ENRICHMENT_CACHE_DIR's sibling. CLI-only. On an
	// image-mode tenant the file must exist before the restart: it becomes a
	// bind source (render.APIImagePathKeys), and apptainer refuses a missing one.
	"SYMBOL_GLOSSARY_CACHE_PATH",
	"GOWE_WORKFLOW_CWL", "COLLECTION_RESTORE_CWL", "GRAPH_EXTRACT_CWL",
	// The image store dirs the boot identity check (ADR-0010 decision 7, #655
	// step 4) looks the stamped dockerPull up in. A host path that decides
	// which bytes the API holds the release's receipt to — the CWL paths'
	// sibling, so the same class: an operator at the CLI, never an HTTP caller.
	"GOWE_IMAGE_DIRS",
	"QDRANT_URL", "ELASTICSEARCH_URL", "NEO4J_URI", "REDIS_URL",
	"EMBEDDING_ENDPOINTS", "EMBEDDING_SIDECAR_URL", "CROSSENCODER_SIDECAR_URL",
	// The configured default reranker's router base (RERANKER_PROVIDER=vllm).
	// The API sends RERANKER_API_KEY to it as a bearer on every rerank, so it
	// decides where a credential goes: CROSSENCODER_SIDECAR_URL's class,
	// CLI-only, held to CTL_ALLOWED_ENDPOINT_HOSTS (and, in the API, to
	// MODEL_URL_ALLOWLIST).
	"RERANKER_BASE_URL",
	"LLM_ENDPOINT", "GOWE_URL", "WORKSPACE_URL", "MODEL_URL_ALLOWLIST",
	// #847 G2b: the glossary step's model endpoint. The API sends it to every
	// gowe ingest as a workflow input, so it decides where the WORKERS connect:
	// LLM_ENDPOINT's class, CLI-only, held to CTL_ALLOWED_ENDPOINT_HOSTS.
	"SYMBOL_GLOSSARY_LLM_ENDPOINT", "SYMBOL_GLOSSARY_LLM_API_KEY_ENV",
	"OTEL_EXPORTER_OTLP_ENDPOINT",
	"PORT", "ROOT_PATH",
)

// retired are keys the API REFUSES TO BOOT with. They classify as Unsupported
// — the env API will not set them, adopt records them as drift — but with a
// reason an operator can act on: `adopt` warns `retired_env_key` naming the
// decision, instead of the generic "not in the classification table".
//
// GOWE_TOOL_IMAGE (#614/#642) was the per-tenant tool-image override. ADR-0010
// decision 5 retires it (#655): there is no image override, the image is
// stamped into the CWL at release time and a tenant changes it by checking out
// a tag. python/ragstack/api/deps.py refuses the boot while it is set, so a
// tenant.env that still carries it will not start — remove it.
var retired = map[string]string{
	"GOWE_TOOL_IMAGE": "retired by ADR-0010 decision 5 (#655): there is no image override — " +
		"the tool image is stamped into cwl/*.cwl at release time. The API refuses to boot " +
		"while it is set; remove it from tenant.env.",
}

// Retired reports whether key is a retired setting and why.
func Retired(key string) (reason string, ok bool) {
	reason, ok = retired[strings.TrimSpace(key)]
	return reason, ok
}

// public is every field of python/ragstack/config.py's Settings (upper-cased)
// that is neither a secret nor an executable-surface key. Regenerate with:
//
//	grep -E '^    [a-z_]+:' python/ragstack/config.py | sed -E 's/^ +([a-z_]+):.*/\1/' | tr a-z A-Z | sort -u
//
// and drop the keys the two tables above claim. TestEverySettingsFieldIsClassified
// (catalogue_test.go) fails when config.py gains a field no table classifies.
var public = set(
	"ACCESS_LOG_REPLACED",
	"ACL_BACKFILL_OWNER",
	"ADMIN_ROLE_CACHE_TTL_SECONDS",
	"ADMIN_SUBJECTS",
	"ALLOWED_ORIGINS",
	"ALLOW_USER_COLLECTION_CREATE",
	"BOILERPLATE_CONFIG_JSON",
	"BOILERPLATE_DETECTION_ENABLED",
	"BOILERPLATE_DROP",
	"CHUNK_BREAKPOINT_PERCENTILE",
	"CHUNK_BUFFER_SIZE",
	"CHUNK_MAX_TOKENS",
	"CHUNK_METHOD",
	"CHUNK_MIN_LENGTH",
	"CHUNK_OVERLAP",
	"CHUNK_SIZE",
	"CHUNK_TOKEN_COUNTER",
	"COLLECTION_ACCESS_FLUSH_SECONDS",
	"COLLECTION_NAME_INCLUDE_CHUNK",
	"COLLECTION_REGISTRY_NAME",
	"COLLECTION_RESTORE_INPUTS_JSON",
	"COLLECTION_RESTORE_POLL_INTERVAL",
	"COLLECTION_RESTORE_RETRY_AFTER",
	"COLLECTION_RESTORE_TIMEOUT",
	"COLLECTION_RESTORE_WORKFLOW_NAME",
	"COLLECTIONS_JSON",
	"COLLECTION_SPEC_GUARD",
	"COLLECTION_STATE_CACHE_SECONDS",
	"COLLECTION_STORE_BACKEND",
	"DEFAULT_COLLECTION_ID",
	"DEFAULT_ROLE",
	"DOI_ENRICHMENT_CONCURRENCY",
	"DOI_ENRICHMENT_DATACITE_FALLBACK",
	"DOI_ENRICHMENT_ENABLED",
	"DOI_ENRICHMENT_MAILTO",
	"DOI_ENRICHMENT_PUBMED_IDS",
	"DOI_ENRICHMENT_TIMEOUT",
	"DOI_ENRICHMENT_USER_AGENT",
	"DUPLICATE_POLICY",
	"ELASTICSEARCH_INDEX",
	"ELASTICSEARCH_TIMEOUT",
	"EMBEDDING_API",
	"EMBEDDING_CHARS_PER_TOKEN",
	// What every embedding request carries / is checked against
	// (python/ragstack/embed_input.py; value rules in rules.go).
	"EMBEDDING_EXTRA_BODY",
	"EMBEDDING_HEALTH_PATH",
	"EMBEDDING_INPUT_NORMALIZE",
	"EMBEDDING_INPUT_OVERFLOW",
	"EMBEDDING_MAX_BATCH_ITEMS",
	"EMBEDDING_MAX_BATCH_TOKENS",
	"EMBEDDING_MAX_CONCURRENCY",
	"EMBEDDING_MAX_INPUT_CHARS",
	"EMBEDDING_MODEL",
	"EMBEDDING_MODEL_DIM",
	// Role-aware embedding (#1061; value rules in rules.go).
	"EMBEDDING_PASSAGE_PREFIX",
	"EMBEDDING_QUERY_EXTRA_BODY",
	"EMBEDDING_QUERY_PREFIX",
	"GOWE_OUTPUT_WAIT_TIMEOUT",
	"GOWE_POLL_INTERVAL",
	"GOWE_RECEIPTS_OUTPUT_KEY",
	"GOWE_SHARDS_INPUT_KEY",
	"GOWE_TIMEOUT",
	"GOWE_WORKER_GROUP",
	"GOWE_WORKFLOW_INPUTS_JSON",
	"GOWE_WORKFLOW_NAME",
	"GRADING_STORE_BACKEND",
	"GRAPH_BACKEND",
	"GRAPH_CONTEXT_DEPTH",
	"GRAPH_CONTEXT_SCORE",
	"GRAPH_EXTRACT_CONCURRENCY",
	"GRAPH_EXTRACT_INPUTS_JSON",
	"GRAPH_EXTRACTION_JOBS_PER_OWNER",
	"GRAPH_EXTRACTION_MAX_FAILED_FRACTION",
	"GRAPH_EXTRACT_WORKFLOW_NAME",
	"GRAPH_MAX_TRIPLES_PER_COLLECTION",
	"GRAPH_MIN_CONFIDENCE",
	"GRAPH_QUERY_ENTITY_MAX",
	"GRAPH_QUERY_NGRAM_MAX",
	"IDENTITY_CACHE_TTL_SECONDS",
	"IDENTITY_CLOCK_SKEW_SECONDS",
	"IDENTITY_HTTP_TIMEOUT_SECONDS",
	"IDENTITY_ISSUER_ALLOWLIST",
	"IDENTITY_KEY_CACHE_TTL_SECONDS",
	"IDENTITY_OIDC_ALLOWED_ISSUERS",
	"IDENTITY_OIDC_CLIENT_IDS",
	"IDENTITY_OIDC_ISSUER",
	"IDENTITY_OIDC_ISSUER_LABEL",
	"IDENTITY_PROVIDER",
	"INGEST_BACKEND",
	"INGEST_CONCURRENCY",
	"INGEST_SHARD_SIZE",
	// The chunk methods this tenant's OUT-OF-PROCESS ingest refuses (#609): a
	// comma-separated list of CHUNK_METHOD names, with no credential in it, and
	// a DEPLOYMENT fact rather than a code constant — which methods a worker can
	// run is a property of the rolled tool image, and the API and the worker
	// fleet release separately. Public so an operator can flip it per tenant
	// through the typed env API the moment an image carrying the semantic wiring
	// lands, and flip it back with no release if the load check says no.
	"INGEST_WORKER_UNSUPPORTED_METHODS",
	"JOB_STORE_BACKEND",
	"KG_EXTRACTION_ENABLED",
	"KG_EXTRACTION_MAX_CHUNKS",
	"KG_EXTRACTION_MAX_TRIPLES_PER_CHUNK",
	"LATENCY_ROLLUP_SECONDS",
	"LLM_MAX_CONTEXT_CHARS",
	"LLM_MODEL",
	"LOG_DAMPEN_LOGGERS",
	"LOG_FORMAT",
	"LOG_LEVEL",
	"MAX_CHUNK_IDS",
	"MAX_CHUNKS_PER_COLLECTION",
	"MAX_COLLECTIONS",
	"MAX_COLLECTIONS_PER_OWNER",
	"MAX_DOCUMENT_BYTES",
	"MAX_JSON_BODY_BYTES",
	"MAX_LIST_LIMIT",
	"MAX_TOP_K",
	"MAX_UPLOAD_BYTES_PER_REQUEST",
	"MAX_UPLOAD_FILES",
	"MULTIQUERY_N",
	"NEO4J_DATABASE",
	"NEO4J_USER",
	"PUBLISHER_PROFILE",
	"QDRANT_COLLECTION",
	"QDRANT_COLLECTION_EXPLICIT",
	"QDRANT_POSTMORTEM_PROBE",
	// Query-time HNSW search depth (integer 1..4096 or empty; value rule in
	// rules.go). No credential, no path, no URL; changes nothing stored.
	"QDRANT_SEARCH_HNSW_EF",
	// #1078: quantized-collection search options (bool / number 1..256 or
	// empty; value rules in rules.go). No credential, no path, no URL;
	// changes nothing stored.
	"QDRANT_SEARCH_QUANTIZATION_OVERSAMPLING",
	"QDRANT_SEARCH_QUANTIZATION_RESCORE",
	"QDRANT_TIMEOUT",
	"QDRANT_UPSERT_BATCH_SIZE",
	"QDRANT_UPSERT_CONCURRENCY",
	"QDRANT_UPSERT_MAX_BYTES",
	// #1059: the storage type of a Qdrant collection the API CREATES
	// (float32|float16; value rule in rules.go). No credential, no path, no
	// URL; it never touches an existing collection.
	"QDRANT_VECTOR_DATATYPE",
	"RATE_LIMIT_COLLECTIONS_CREATE_PER_HOUR",
	"RATE_LIMIT_INGEST_PER_HOUR",
	"RATE_LIMIT_SHARES_PER_HOUR",
	"REQUIRE_DURABLE_BACKENDS",
	"RERANK_CANDIDATES",
	"RERANK_ENABLED",
	// The reranker reads the chunk's symbol glossary (#754; value rule in rules.go).
	"RERANK_GLOSSARY_TIMEOUT",
	"RERANK_INCLUDE_SYMBOL_GLOSSARY",
	// The configured default reranker and its fallback chain (value rules in
	// rules.go). RERANKER_BASE_URL is executable surface (above).
	"RERANKER_BREAKER_COOLDOWN",
	"RERANKER_BREAKER_THRESHOLD",
	"RERANKER_FALLBACK",
	"RERANKER_FALLBACK_MODEL",
	"RERANKER_MODEL",
	"RERANKER_PROVIDER",
	"RERANKER_STRICT_MAX_WAIT",
	// Whole-call bound on a `vllm` reranker (model router /v1/rerank).
	// Its key, RERANKER_API_KEY, is a secret by the API_KEY pattern.
	"RERANKER_TIMEOUT",
	"RETRIEVAL_CANDIDATE_MULTIPLIER",
	"RETRIEVAL_DEMOTE_BOILERPLATE",
	"RETRIEVAL_MAX_PER_DOC",
	"RRF_K",
	"SERVICE_ACCOUNT_DISABLED_CACHE_TTL_SECONDS",
	// Document-structure chunk metadata (#828; value rule in rules.go).
	"STRUCTURE_METADATA",
	// The per-document symbol glossary (#754/#763; value rules in rules.go).
	"SYMBOL_GLOSSARY_CONFIG_JSON",
	"SYMBOL_GLOSSARY_EXTRACTION",
	// #847 G2b: the glossary step's model and limits (value rules in rules.go).
	"SYMBOL_GLOSSARY_LLM_INPUTS_JSON",
	"SYMBOL_GLOSSARY_LLM_MODEL",
	"TENANT_COLLECTIONS",
	"TENANT_MAX_CONCURRENCY",
	"TEXT_BACKEND",
	"TEXT_SYMBOL_GLOSSARY_BOOST",
	"TOP_K",
	"UPLOAD_CONTENT_TYPES",
	"USER_STORE_BACKEND",
	"VECTOR_BACKEND",
	"WORKSPACE_TIMEOUT",
)

// Classify classifies key. Precedence: explicit secrets, then the secret
// pattern (minus the reviewed exceptions), then executable surface, then the
// public table; anything else is Unsupported.
func Classify(key string) Class {
	key = strings.TrimSpace(key)
	if key == "" {
		return Unsupported
	}
	if secretExplicit[key] {
		return Secret
	}
	if secretPattern.MatchString(key) && !publicDespitePattern[key] && !surfaceDespitePattern[key] {
		return Secret
	}
	if executableSurface[key] {
		return ExecutableSurface
	}
	if public[key] {
		return Public
	}
	return Unsupported
}

// IsSecret is Classify(key) == Secret.
func IsSecret(key string) bool { return Classify(key) == Secret }

// Redact returns value unchanged for non-secret keys and "<REDACTED>" for
// secret keys (an empty secret stays empty so "unset" remains observable).
func Redact(key, value string) string {
	if IsSecret(key) && value != "" {
		return Redacted
	}
	return value
}

// Redacted is the placeholder every redactor substitutes.
const Redacted = "<REDACTED>"

// PublicKeys returns the sorted public table (for docs and the env API).
func PublicKeys() []string { return keys(public) }

// ExecutableSurfaceKeys returns the sorted executable-surface table.
func ExecutableSurfaceKeys() []string { return keys(executableSurface) }

func set(ks ...string) map[string]bool {
	m := make(map[string]bool, len(ks))
	for _, k := range ks {
		m[k] = true
	}
	return m
}

func keys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
