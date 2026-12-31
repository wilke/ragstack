package httpapi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"

	"github.com/ragstack/ragstack/internal/settings"
	"github.com/ragstack/ragstack/internal/tenantapi/embed"
	"github.com/ragstack/ragstack/internal/tenantapi/rerank"
	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

// GET /v1/config (api/routers/admin.py get_config): the effective
// operational settings, admin only.
//
// # Redaction by construction
//
// The body is rendered from configFields alone: one row per response key,
// naming the settings field it shows and HOW it may be shown. Nothing else
// of the settings is ever read for this route, so a settings field that no
// row names cannot appear, whatever its class; a NEW settings field is
// therefore withheld until someone adds a row for it (and a test,
// TestConfigEveryFieldClassified, fails until it is either given a row or
// listed in configWithheld with the reason).
//
// The ways a field may be shown:
//
//	exposeValue    the typed value, unchanged
//	exposeURL      redactURL(value): no userinfo, query or fragment
//	exposeURLList  redactURL of every element
//	exposePresence only whether the value is set (true/false)
//	exposeDerived  computed by the handler, from no settings value
//
// A Secret-class field (settings.Field.Class) or a member held in a
// settings.Hidden may be named only with exposePresence: newConfigRenderer
// refuses any other row for it, so the server does not start with such a
// table, and the reflection that reads a shown value never reaches a
// Hidden's content (a Hidden is opaque; only IsEmpty is called on it).
type exposure int

const (
	exposeValue exposure = iota + 1
	exposeURL
	exposeURLList
	exposePresence
	exposeDerived
)

type configField struct {
	JSON string // the response key
	Env  string // the settings field; "" for exposeDerived
	How  exposure
}

// configFields is ConfigResponse in admin.py's field order.
var configFields = []configField{
	{"vector_backend", "VECTOR_BACKEND", exposeValue},
	{"text_backend", "TEXT_BACKEND", exposeValue},
	{"graph_backend", "GRAPH_BACKEND", exposeValue},
	{"job_store_backend", "JOB_STORE_BACKEND", exposeValue},
	{"require_durable_backends", "REQUIRE_DURABLE_BACKENDS", exposeValue},
	{"qdrant_url", "QDRANT_URL", exposeURL},
	{"qdrant_collection", "QDRANT_COLLECTION", exposeValue},
	{"qdrant_collection_explicit", "QDRANT_COLLECTION_EXPLICIT", exposeValue},
	{"elasticsearch_url", "ELASTICSEARCH_URL", exposeURL},
	{"elasticsearch_index", "ELASTICSEARCH_INDEX", exposeValue},
	{"neo4j_uri", "NEO4J_URI", exposeURL},
	{"embedding_api", "EMBEDDING_API", exposeValue},
	{"embedding_model", "EMBEDDING_MODEL", exposeValue},
	{"embedding_model_dim", "EMBEDDING_MODEL_DIM", exposeValue},
	{"embedding_endpoints", "EMBEDDING_ENDPOINTS", exposeURLList},
	{"embedding_max_concurrency", "EMBEDDING_MAX_CONCURRENCY", exposeValue},
	// What is really sent (resolve_policy: {} under the sidecar API), not
	// the raw setting; credential-like keys are refused at load.
	{"embedding_extra_body", "", exposeDerived},
	{"embedding_input_normalize", "EMBEDDING_INPUT_NORMALIZE", exposeValue},
	{"embedding_max_input_chars", "EMBEDDING_MAX_INPUT_CHARS", exposeValue},
	{"embedding_input_overflow", "EMBEDDING_INPUT_OVERFLOW", exposeValue},
	{"chunk_method", "CHUNK_METHOD", exposeValue},
	{"chunk_size", "CHUNK_SIZE", exposeValue},
	{"chunk_overlap", "CHUNK_OVERLAP", exposeValue},
	{"chunk_max_tokens", "CHUNK_MAX_TOKENS", exposeValue},
	{"chunk_token_counter", "CHUNK_TOKEN_COUNTER", exposeValue},
	{"top_k", "TOP_K", exposeValue},
	{"rerank_enabled", "RERANK_ENABLED", exposeValue},
	{"rerank_candidates", "RERANK_CANDIDATES", exposeValue},
	{"reranker_model", "RERANKER_MODEL", exposeValue},
	{"crossencoder_sidecar_url", "CROSSENCODER_SIDECAR_URL", exposeURL},
	{"reranker_provider", "RERANKER_PROVIDER", exposeValue},
	{"reranker_base_url", "RERANKER_BASE_URL", exposeURL},
	{"reranker_fallback", "RERANKER_FALLBACK", exposeValue},
	{"reranker_fallback_model", "RERANKER_FALLBACK_MODEL", exposeValue},
	{"reranker_timeout", "RERANKER_TIMEOUT", exposeValue},
	{"reranker_breaker_threshold", "RERANKER_BREAKER_THRESHOLD", exposeValue},
	{"reranker_breaker_cooldown", "RERANKER_BREAKER_COOLDOWN", exposeValue},
	{"reranker_strict_max_wait", "RERANKER_STRICT_MAX_WAIT", exposeValue},
	{"reranker_auth_configured", "RERANKER_API_KEY", exposePresence},
	// The live breaker of the server's reranker, or null when it has none.
	{"reranker_breaker_state", "", exposeDerived},
	{"kg_extraction_enabled", "KG_EXTRACTION_ENABLED", exposeValue},
	{"ingest_concurrency", "INGEST_CONCURRENCY", exposeValue},
	{"ingest_shard_size", "INGEST_SHARD_SIZE", exposeValue},
	{"tenant_max_concurrency", "TENANT_MAX_CONCURRENCY", exposeValue},
	{"max_document_bytes", "MAX_DOCUMENT_BYTES", exposeValue},
	{"max_chunks_per_collection", "MAX_CHUNKS_PER_COLLECTION", exposeValue},
	{"max_upload_files", "MAX_UPLOAD_FILES", exposeValue},
	{"max_upload_bytes_per_request", "MAX_UPLOAD_BYTES_PER_REQUEST", exposeValue},
	{"upload_content_types", "UPLOAD_CONTENT_TYPES", exposeValue},
	{"doi_enrichment_enabled", "DOI_ENRICHMENT_ENABLED", exposeValue},
	{"allow_user_collection_create", "ALLOW_USER_COLLECTION_CREATE", exposeValue},
	{"max_collections_per_owner", "MAX_COLLECTIONS_PER_OWNER", exposeValue},
	{"log_level", "LOG_LEVEL", exposeValue},
}

// configRenderer holds the checked table: for every non-derived row the
// index of its Settings member.
type configRenderer struct {
	member map[string][]int // env name -> reflect field index
}

var hiddenPkgPath = reflect.TypeOf(settings.Hidden[string]{}).PkgPath()

// isHidden reports whether t is a settings.Hidden[...] instantiation.
func isHidden(t reflect.Type) bool {
	return t.Kind() == reflect.Struct && t.PkgPath() == hiddenPkgPath && strings.HasPrefix(t.Name(), "Hidden[")
}

// newConfigRenderer checks configFields against the settings field table
// and the response type, and refuses a table that would show a secret.
func newConfigRenderer() (*configRenderer, error) {
	members := map[string][]int{}
	st := reflect.TypeOf(settings.Settings{})
	for i := 0; i < st.NumField(); i++ {
		if env := st.Field(i).Tag.Get("env"); env != "" {
			members[env] = st.Field(i).Index
		}
	}
	keys := map[string]bool{}
	for _, f := range wireKeys(reflect.TypeOf(wire.ConfigResponse{})) {
		keys[f] = true
	}
	r := &configRenderer{member: map[string][]int{}}
	seen := map[string]bool{}
	for _, f := range configFields {
		if !keys[f.JSON] {
			return nil, fmt.Errorf("httpapi: /v1/config row %q is not a key of wire.ConfigResponse", f.JSON)
		}
		if seen[f.JSON] {
			return nil, fmt.Errorf("httpapi: /v1/config row %q appears twice", f.JSON)
		}
		seen[f.JSON] = true
		if f.How == exposeDerived {
			if f.Env != "" {
				return nil, fmt.Errorf("httpapi: /v1/config row %q is derived but names %s", f.JSON, f.Env)
			}
			continue
		}
		field, ok := settings.Lookup(f.Env)
		if !ok {
			return nil, fmt.Errorf("httpapi: /v1/config row %q names unknown setting %s", f.JSON, f.Env)
		}
		idx, ok := members[f.Env]
		if !ok {
			return nil, fmt.Errorf("httpapi: /v1/config row %q: %s has no Settings member (Phase 0?)", f.JSON, f.Env)
		}
		secret := field.Class == settings.Secret || isHidden(st.FieldByIndex(idx).Type)
		if secret && f.How != exposePresence {
			return nil, fmt.Errorf("httpapi: /v1/config row %q would show secret setting %s; only its presence may be shown", f.JSON, f.Env)
		}
		r.member[f.Env] = idx
	}
	for k := range keys {
		if !seen[k] {
			return nil, fmt.Errorf("httpapi: wire.ConfigResponse key %q has no /v1/config row", k)
		}
	}
	return r, nil
}

// wireKeys are the JSON keys of a wire struct, in field order.
func wireKeys(t reflect.Type) []string {
	var out []string
	for i := 0; i < t.NumField(); i++ {
		if name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ","); name != "" && name != "-" {
			out = append(out, name)
		}
	}
	return out
}

// render builds the response. derived holds the exposeDerived values.
func (cr *configRenderer) render(s *settings.Settings, derived map[string]any) (wire.ConfigResponse, error) {
	sv := reflect.ValueOf(*s)
	values := make(map[string]any, len(configFields))
	for _, f := range configFields {
		if f.How == exposeDerived {
			values[f.JSON] = derived[f.JSON]
			continue
		}
		v := sv.FieldByIndex(cr.member[f.Env])
		switch f.How {
		case exposePresence:
			values[f.JSON] = !isEmpty(v)
		case exposeURL:
			values[f.JSON] = redactURL(v.String())
		case exposeURLList:
			list := make([]string, v.Len())
			for i := range list {
				list[i] = redactURL(v.Index(i).String())
			}
			values[f.JSON] = list
		default: // exposeValue: never a Hidden (newConfigRenderer)
			values[f.JSON] = v.Interface()
		}
	}
	b, err := json.Marshal(values)
	if err != nil {
		return wire.ConfigResponse{}, err
	}
	var out wire.ConfigResponse
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&out); err != nil {
		return wire.ConfigResponse{}, err
	}
	return out, nil
}

// isEmpty is "is the value set": Hidden.IsEmpty for a secret, the zero
// value otherwise.
func isEmpty(v reflect.Value) bool {
	if m := v.MethodByName("IsEmpty"); m.IsValid() {
		return m.Call(nil)[0].Bool()
	}
	return v.IsZero()
}

func (h *adminHandlers) config(w http.ResponseWriter, r *http.Request) {
	policy, err := embed.ResolvePolicy(h.st, nil)
	if err != nil {
		h.internal(w, r, "config", err)
		return
	}
	extra := policy.ExtraBody
	if extra == nil {
		extra = map[string]any{}
	}
	var state *string
	if live, _, err := h.o.Rerankers.ForRequest(""); err == nil {
		if c, ok := live.(*rerank.Chain); ok && c.Breaker != nil {
			state = strPtr(c.Breaker.State())
		}
	}
	body, err := h.cfg.render(h.st, map[string]any{
		"embedding_extra_body":   extra,
		"reranker_breaker_state": state,
	})
	if err != nil {
		h.internal(w, r, "config", err)
		return
	}
	writeJSON(w, http.StatusOK, body)
}

// Reasons a settings field is not part of GET /v1/config.
const (
	// A credential, or a value the control plane classes as secret.
	withheldSecret = "secret: never shown"
	// Not in Python's ConfigResponse allowlist (admin.py); shown by neither.
	withheldNotEchoed = "not in Python's /v1/config allowlist"
	// A Go-only setting (plan section 5); Python has no such key.
	withheldGoOnly = "Go-only setting; not part of Python's /v1/config"
)

// configWithheld is every settings field /v1/config does NOT show, with the
// reason. A settings field must be in configFields or here
// (TestConfigEveryFieldClassified); being here changes nothing at run
// time, since only configFields is rendered.
var configWithheld = map[string]string{
	"OPENAI_API_KEY":                             withheldSecret,
	"LLM_MODEL":                                  withheldNotEchoed,
	"LLM_ENDPOINT":                               withheldNotEchoed,
	"QDRANT_API_KEY":                             withheldSecret,
	"QDRANT_TIMEOUT":                             withheldNotEchoed,
	"QDRANT_POSTMORTEM_PROBE":                    withheldNotEchoed,
	"QDRANT_UPSERT_BATCH_SIZE":                   withheldNotEchoed,
	"QDRANT_UPSERT_CONCURRENCY":                  withheldNotEchoed,
	"QDRANT_UPSERT_MAX_BYTES":                    withheldNotEchoed,
	"QDRANT_VECTOR_DATATYPE":                     withheldNotEchoed,
	"QDRANT_SEARCH_HNSW_EF":                      withheldNotEchoed,
	"QDRANT_SEARCH_QUANTIZATION_RESCORE":         withheldNotEchoed,
	"QDRANT_SEARCH_QUANTIZATION_OVERSAMPLING":    withheldNotEchoed,
	"QDRANT_COLLECTION_ROUTES":                   withheldNotEchoed,
	"COLLECTIONS_FILE":                           withheldNotEchoed,
	"COLLECTIONS_JSON":                           withheldNotEchoed,
	"DEFAULT_COLLECTION_ID":                      withheldNotEchoed,
	"COLLECTION_STORE_BACKEND":                   withheldNotEchoed,
	"COLLECTION_STORE_PATH":                      withheldNotEchoed,
	"COLLECTION_STORE_DSN":                       withheldSecret,
	"COLLECTION_REGISTRY_NAME":                   withheldNotEchoed,
	"MAX_COLLECTIONS":                            withheldNotEchoed,
	"DUPLICATE_POLICY":                           withheldNotEchoed,
	"COLLECTION_SPEC_GUARD":                      withheldNotEchoed,
	"MODELS_REGISTRY_FILE":                       withheldNotEchoed,
	"MODEL_URL_ALLOWLIST":                        withheldNotEchoed,
	"COLLECTION_NAME_INCLUDE_CHUNK":              withheldNotEchoed,
	"COLLECTION_MANIFEST_DIR":                    withheldNotEchoed,
	"EMBEDDING_SIDECAR_URL":                      withheldNotEchoed,
	"EMBEDDING_HEALTH_PATH":                      withheldNotEchoed,
	"EMBEDDING_EXTRA_BODY":                       withheldNotEchoed,
	"EMBEDDING_QUERY_PREFIX":                     withheldNotEchoed,
	"EMBEDDING_PASSAGE_PREFIX":                   withheldNotEchoed,
	"EMBEDDING_QUERY_EXTRA_BODY":                 withheldNotEchoed,
	"PUBLISHER_PROFILE":                          withheldNotEchoed,
	"DOI_ENRICHMENT_PUBMED_IDS":                  withheldNotEchoed,
	"DOI_ENRICHMENT_MAILTO":                      withheldNotEchoed,
	"DOI_ENRICHMENT_CACHE_DIR":                   withheldNotEchoed,
	"DOI_ENRICHMENT_TIMEOUT":                     withheldNotEchoed,
	"DOI_ENRICHMENT_CONCURRENCY":                 withheldNotEchoed,
	"DOI_ENRICHMENT_DATACITE_FALLBACK":           withheldNotEchoed,
	"DOI_ENRICHMENT_USER_AGENT":                  withheldNotEchoed,
	"CHUNK_BUFFER_SIZE":                          withheldNotEchoed,
	"CHUNK_BREAKPOINT_PERCENTILE":                withheldNotEchoed,
	"CHUNK_MIN_LENGTH":                           withheldNotEchoed,
	"BOILERPLATE_DETECTION_ENABLED":              withheldNotEchoed,
	"BOILERPLATE_DROP":                           withheldNotEchoed,
	"BOILERPLATE_CONFIG_JSON":                    withheldNotEchoed,
	"SYMBOL_GLOSSARY_EXTRACTION":                 withheldNotEchoed,
	"SYMBOL_GLOSSARY_LLM_ENDPOINT":               withheldNotEchoed,
	"SYMBOL_GLOSSARY_LLM_MODEL":                  withheldNotEchoed,
	"SYMBOL_GLOSSARY_LLM_API_KEY_ENV":            withheldNotEchoed,
	"SYMBOL_GLOSSARY_LLM_INPUTS_JSON":            withheldNotEchoed,
	"STRUCTURE_METADATA":                         withheldNotEchoed,
	"SYMBOL_GLOSSARY_CONFIG_JSON":                withheldNotEchoed,
	"SYMBOL_GLOSSARY_CACHE_PATH":                 withheldNotEchoed,
	"TEXT_SYMBOL_GLOSSARY_BOOST":                 withheldNotEchoed,
	"EMBEDDING_MAX_BATCH_ITEMS":                  withheldNotEchoed,
	"EMBEDDING_MAX_BATCH_TOKENS":                 withheldNotEchoed,
	"EMBEDDING_CHARS_PER_TOKEN":                  withheldNotEchoed,
	"INGEST_ROOT":                                withheldNotEchoed,
	"INGEST_BACKEND":                             withheldNotEchoed,
	"INGEST_WORKER_UNSUPPORTED_METHODS":          withheldNotEchoed,
	"GOWE_URL":                                   withheldNotEchoed,
	"GOWE_TOKEN":                                 withheldSecret,
	"GOWE_WORKFLOW_CWL":                          withheldNotEchoed,
	"GOWE_WORKFLOW_NAME":                         withheldNotEchoed,
	"GOWE_WORKFLOW_INPUTS_JSON":                  withheldNotEchoed,
	"GOWE_WORKER_GROUP":                          withheldNotEchoed,
	"GOWE_IMAGE_DIRS":                            withheldNotEchoed,
	"GOWE_TOOL_IMAGE":                            withheldNotEchoed,
	"GOWE_POLL_INTERVAL":                         withheldNotEchoed,
	"GOWE_TIMEOUT":                               withheldNotEchoed,
	"GOWE_SHARDS_INPUT_KEY":                      withheldNotEchoed,
	"GOWE_RECEIPTS_OUTPUT_KEY":                   withheldNotEchoed,
	"GOWE_OUTPUT_WAIT_TIMEOUT":                   withheldNotEchoed,
	"WORKSPACE_URL":                              withheldNotEchoed,
	"WORKSPACE_TIMEOUT":                          withheldNotEchoed,
	"RATE_LIMIT_INGEST_PER_HOUR":                 withheldNotEchoed,
	"RATE_LIMIT_COLLECTIONS_CREATE_PER_HOUR":     withheldNotEchoed,
	"RATE_LIMIT_SHARES_PER_HOUR":                 withheldNotEchoed,
	"MAX_JSON_BODY_BYTES":                        withheldNotEchoed,
	"MAX_TOP_K":                                  withheldNotEchoed,
	"MAX_CHUNK_IDS":                              withheldNotEchoed,
	"MAX_LIST_LIMIT":                             withheldNotEchoed,
	"JOB_STORE_PATH":                             withheldNotEchoed,
	"GRADING_STORE_BACKEND":                      withheldNotEchoed,
	"GRADING_STORE_PATH":                         withheldNotEchoed,
	"ELASTICSEARCH_API_KEY":                      withheldSecret,
	"ELASTICSEARCH_TIMEOUT":                      withheldNotEchoed,
	"ES_COLLECTION_ROUTES":                       withheldNotEchoed,
	"NEO4J_USER":                                 withheldNotEchoed,
	"NEO4J_PASSWORD":                             withheldSecret,
	"NEO4J_DATABASE":                             withheldNotEchoed,
	"KG_EXTRACTION_MAX_CHUNKS":                   withheldNotEchoed,
	"KG_EXTRACTION_MAX_TRIPLES_PER_CHUNK":        withheldNotEchoed,
	"GRAPH_MAX_TRIPLES_PER_COLLECTION":           withheldNotEchoed,
	"GRAPH_EXTRACTION_JOBS_PER_OWNER":            withheldNotEchoed,
	"GRAPH_EXTRACTION_MAX_FAILED_FRACTION":       withheldNotEchoed,
	"GRAPH_EXTRACT_CONCURRENCY":                  withheldNotEchoed,
	"GRAPH_EXTRACT_CWL":                          withheldNotEchoed,
	"GRAPH_EXTRACT_WORKFLOW_NAME":                withheldNotEchoed,
	"GRAPH_EXTRACT_INPUTS_JSON":                  withheldNotEchoed,
	"POSTGRES_DSN":                               withheldSecret,
	"REDIS_URL":                                  withheldNotEchoed,
	"API_KEYS":                                   withheldSecret,
	"API_KEY_TENANTS":                            withheldSecret,
	"API_KEY_ROLES":                              withheldSecret,
	"DEFAULT_ROLE":                               withheldNotEchoed,
	"SERVICE_ACCOUNT_DISABLED_CACHE_TTL_SECONDS": withheldNotEchoed,
	"ADMIN_SUBJECTS":                             withheldNotEchoed,
	"ADMIN_ROLE_CACHE_TTL_SECONDS":               withheldNotEchoed,
	"IDENTITY_PROVIDER":                          withheldNotEchoed,
	"IDENTITY_ISSUER_ALLOWLIST":                  withheldNotEchoed,
	"IDENTITY_CACHE_TTL_SECONDS":                 withheldNotEchoed,
	"IDENTITY_KEY_CACHE_TTL_SECONDS":             withheldNotEchoed,
	"IDENTITY_HTTP_TIMEOUT_SECONDS":              withheldNotEchoed,
	"IDENTITY_CLOCK_SKEW_SECONDS":                withheldNotEchoed,
	"IDENTITY_OIDC_ISSUER":                       withheldNotEchoed,
	"IDENTITY_OIDC_CLIENT_IDS":                   withheldNotEchoed,
	"IDENTITY_OIDC_ALLOWED_ISSUERS":              withheldNotEchoed,
	"IDENTITY_OIDC_ISSUER_LABEL":                 withheldNotEchoed,
	"USER_STORE_BACKEND":                         withheldNotEchoed,
	"USER_STORE_PATH":                            withheldNotEchoed,
	"USER_STORE_DSN":                             withheldSecret,
	"ACL_BACKFILL_OWNER":                         withheldNotEchoed,
	"TENANT_COLLECTIONS":                         withheldNotEchoed,
	"ALLOWED_ORIGINS":                            withheldNotEchoed,
	"ROOT_PATH":                                  withheldNotEchoed,
	"RETRIEVAL_CANDIDATE_MULTIPLIER":             withheldNotEchoed,
	"RRF_K":                                      withheldNotEchoed,
	"RETRIEVAL_MAX_PER_DOC":                      withheldNotEchoed,
	"RETRIEVAL_DEMOTE_BOILERPLATE":               withheldNotEchoed,
	"MULTIQUERY_N":                               withheldNotEchoed,
	"GRAPH_CONTEXT_SCORE":                        withheldNotEchoed,
	"GRAPH_CONTEXT_DEPTH":                        withheldNotEchoed,
	"GRAPH_MIN_CONFIDENCE":                       withheldNotEchoed,
	"GRAPH_QUERY_ENTITY_MAX":                     withheldNotEchoed,
	"GRAPH_QUERY_NGRAM_MAX":                      withheldNotEchoed,
	"LLM_MAX_CONTEXT_CHARS":                      withheldNotEchoed,
	"PROMPT_TEMPLATES_FILE":                      withheldNotEchoed,
	"LLM_MAX_OUTPUT_TOKENS":                      withheldSecret,
	"RERANK_INCLUDE_SYMBOL_GLOSSARY":             withheldNotEchoed,
	"RERANK_GLOSSARY_TIMEOUT":                    withheldNotEchoed,
	"LOG_FORMAT":                                 withheldNotEchoed,
	"ACCESS_LOG_REPLACED":                        withheldNotEchoed,
	"LOG_DAMPEN_LOGGERS":                         withheldNotEchoed,
	"LATENCY_ROLLUP_SECONDS":                     withheldNotEchoed,
	"OTEL_EXPORTER_OTLP_ENDPOINT":                withheldNotEchoed,
	"COLLECTION_ACCESS_FLUSH_SECONDS":            withheldNotEchoed,
	"COLLECTION_STATE_CACHE_SECONDS":             withheldNotEchoed,
	"COLLECTION_RESTORE_RETRY_AFTER":             withheldNotEchoed,
	"COLLECTION_RESTORE_TIMEOUT":                 withheldNotEchoed,
	"COLLECTION_RESTORE_POLL_INTERVAL":           withheldNotEchoed,
	"COLLECTION_RESTORE_CWL":                     withheldNotEchoed,
	"COLLECTION_RESTORE_WORKFLOW_NAME":           withheldNotEchoed,
	"COLLECTION_RESTORE_INPUTS_JSON":             withheldNotEchoed,
	"REQUEST_DEADLINE_SECONDS":                   withheldGoOnly,
	"QUERY_PARTIAL_LEGS":                         withheldGoOnly,
	"TENANT_QUEUE_WAIT_SECONDS":                  withheldGoOnly,
	"REGISTRY_RELOAD_SECONDS":                    withheldGoOnly,
	"MODEL_URL_ALLOWLIST_PORTLESS_ANY":           withheldGoOnly,
	"GO_REGISTRY_TOUCH_ENABLED":                  withheldGoOnly,
	"API_KEY_DIGESTS":                            withheldSecret,
	"API_KEY_DIGEST_TENANTS":                     withheldSecret,
	"API_KEY_DIGEST_ROLES":                       withheldSecret,
}
