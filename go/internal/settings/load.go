package settings

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"reflect"

	"strconv"
	"strings"
)

// Where values come from (plan section 3.2): the process environment, as the
// unit hands it over; under the ctl that IS the tenant's tenant.env and
// secrets.env. The Go API does not read a `.env` from its working directory.
// A caller that reads the files itself (tests, tools) uses ParseEnvFile and
// Merge, where the environment wins, as pydantic-settings' env source wins
// over its dotenv source.
//
// Unknown keys are ignored, as pydantic ignores unknown PROCESS environment.
// Q4, verified with pydantic-settings 2.14.2 against config.py's
// model_config: an unknown key in the process environment is ignored, but
// the same key in a .env file that pydantic-settings reads itself
// (env_file=".env") is a start-up error (extra_forbidden), in any case of the
// name — PORT included. So a Go-only key (REQUEST_DEADLINE_SECONDS, ...) may
// go into a tenant.env that reaches Python as environment, never into a .env
// file in Python's working directory.
//
// Env names match case-insensitively, as in pydantic-settings
// (case_sensitive=False): `top_k=7` sets TOP_K. When the exact upper-case
// name is present it wins; two other spellings with different values are a
// Problem (Python would take one of them, in environment order).

// Problem is one reason Load refuses the environment. Msg never contains the
// value of a Secret-class key.
type Problem struct {
	Key string
	Msg string
}

func (p Problem) Error() string { return p.Key + ": " + p.Msg }

// Settings is the typed view of every Phase-1 field. Members of Secret
// class are Hidden[T]; String, Format, MarshalJSON and LogValue print the
// Redacted view. Build one with Load; pass it on, never store it globally.
type Settings struct {
	OpenAIAPIKey                          Hidden[string]            `env:"OPENAI_API_KEY"`
	RerankerAPIKey                        Hidden[string]            `env:"RERANKER_API_KEY"`
	EmbeddingModel                        string                    `env:"EMBEDDING_MODEL"`
	LLMModel                              string                    `env:"LLM_MODEL"`
	LLMEndpoint                           string                    `env:"LLM_ENDPOINT"`
	VectorBackend                         string                    `env:"VECTOR_BACKEND"`
	RequireDurableBackends                bool                      `env:"REQUIRE_DURABLE_BACKENDS"`
	QdrantURL                             string                    `env:"QDRANT_URL"`
	QdrantAPIKey                          Hidden[string]            `env:"QDRANT_API_KEY"`
	QdrantCollection                      string                    `env:"QDRANT_COLLECTION"`
	QdrantTimeout                         int                       `env:"QDRANT_TIMEOUT"`
	QdrantVectorDatatype                  string                    `env:"QDRANT_VECTOR_DATATYPE"`
	QdrantSearchHNSWEF                    *int                      `env:"QDRANT_SEARCH_HNSW_EF"`
	QdrantCollectionExplicit              string                    `env:"QDRANT_COLLECTION_EXPLICIT"`
	QdrantCollectionRoutes                map[string]string         `env:"QDRANT_COLLECTION_ROUTES"`
	CollectionsFile                       string                    `env:"COLLECTIONS_FILE"`
	CollectionsJSON                       string                    `env:"COLLECTIONS_JSON"`
	DefaultCollectionID                   string                    `env:"DEFAULT_COLLECTION_ID"`
	CollectionStoreBackend                string                    `env:"COLLECTION_STORE_BACKEND"`
	CollectionStorePath                   string                    `env:"COLLECTION_STORE_PATH"`
	CollectionStoreDSN                    Hidden[string]            `env:"COLLECTION_STORE_DSN"`
	MaxChunksPerCollection                int                       `env:"MAX_CHUNKS_PER_COLLECTION"`
	AllowUserCollectionCreate             bool                      `env:"ALLOW_USER_COLLECTION_CREATE"`
	MaxCollectionsPerOwner                int                       `env:"MAX_COLLECTIONS_PER_OWNER"`
	ModelsRegistryFile                    string                    `env:"MODELS_REGISTRY_FILE"`
	ModelURLAllowlist                     []string                  `env:"MODEL_URL_ALLOWLIST"`
	CollectionManifestDir                 string                    `env:"COLLECTION_MANIFEST_DIR"`
	CollectionNameIncludeChunk            bool                      `env:"COLLECTION_NAME_INCLUDE_CHUNK"`
	EmbeddingAPI                          string                    `env:"EMBEDDING_API"`
	EmbeddingSidecarURL                   string                    `env:"EMBEDDING_SIDECAR_URL"`
	EmbeddingEndpoints                    []string                  `env:"EMBEDDING_ENDPOINTS"`
	EmbeddingMaxConcurrency               int                       `env:"EMBEDDING_MAX_CONCURRENCY"`
	EmbeddingHealthPath                   string                    `env:"EMBEDDING_HEALTH_PATH"`
	EmbeddingModelDim                     int                       `env:"EMBEDDING_MODEL_DIM"`
	EmbeddingExtraBody                    map[string]any            `env:"EMBEDDING_EXTRA_BODY"`
	EmbeddingInputNormalize               []string                  `env:"EMBEDDING_INPUT_NORMALIZE"`
	EmbeddingMaxInputChars                int                       `env:"EMBEDDING_MAX_INPUT_CHARS"`
	EmbeddingInputOverflow                string                    `env:"EMBEDDING_INPUT_OVERFLOW"`
	EmbeddingQueryPrefix                  string                    `env:"EMBEDDING_QUERY_PREFIX"`
	EmbeddingPassagePrefix                string                    `env:"EMBEDDING_PASSAGE_PREFIX"`
	EmbeddingQueryExtraBody               map[string]any            `env:"EMBEDDING_QUERY_EXTRA_BODY"`
	DoiEnrichmentEnabled                  bool                      `env:"DOI_ENRICHMENT_ENABLED"`
	ChunkMethod                           string                    `env:"CHUNK_METHOD"`
	ChunkSize                             int                       `env:"CHUNK_SIZE"`
	ChunkOverlap                          int                       `env:"CHUNK_OVERLAP"`
	ChunkMaxTokens                        *int                      `env:"CHUNK_MAX_TOKENS"`
	ChunkTokenCounter                     string                    `env:"CHUNK_TOKEN_COUNTER"`
	TextSymbolGlossaryBoost               float64                   `env:"TEXT_SYMBOL_GLOSSARY_BOOST"`
	MaxDocumentBytes                      int                       `env:"MAX_DOCUMENT_BYTES"`
	MaxUploadFiles                        int                       `env:"MAX_UPLOAD_FILES"`
	MaxUploadBytesPerRequest              int                       `env:"MAX_UPLOAD_BYTES_PER_REQUEST"`
	UploadContentTypes                    []string                  `env:"UPLOAD_CONTENT_TYPES"`
	IngestConcurrency                     int                       `env:"INGEST_CONCURRENCY"`
	IngestShardSize                       int                       `env:"INGEST_SHARD_SIZE"`
	IngestBackend                         string                    `env:"INGEST_BACKEND"`
	GoweURL                               string                    `env:"GOWE_URL"`
	TenantMaxConcurrency                  int                       `env:"TENANT_MAX_CONCURRENCY"`
	MaxTopK                               int                       `env:"MAX_TOP_K"`
	MaxChunkIds                           int                       `env:"MAX_CHUNK_IDS"`
	MaxListLimit                          int                       `env:"MAX_LIST_LIMIT"`
	JobStoreBackend                       string                    `env:"JOB_STORE_BACKEND"`
	JobStorePath                          string                    `env:"JOB_STORE_PATH"`
	TextBackend                           string                    `env:"TEXT_BACKEND"`
	ElasticsearchURL                      string                    `env:"ELASTICSEARCH_URL"`
	ElasticsearchIndex                    string                    `env:"ELASTICSEARCH_INDEX"`
	ElasticsearchAPIKey                   Hidden[string]            `env:"ELASTICSEARCH_API_KEY"`
	ElasticsearchTimeout                  *float64                  `env:"ELASTICSEARCH_TIMEOUT"`
	ESCollectionRoutes                    map[string]string         `env:"ES_COLLECTION_ROUTES"`
	GraphBackend                          string                    `env:"GRAPH_BACKEND"`
	Neo4jUri                              string                    `env:"NEO4J_URI"`
	Neo4jUser                             string                    `env:"NEO4J_USER"`
	Neo4jPassword                         Hidden[string]            `env:"NEO4J_PASSWORD"`
	Neo4jDatabase                         string                    `env:"NEO4J_DATABASE"`
	KgExtractionEnabled                   bool                      `env:"KG_EXTRACTION_ENABLED"`
	PostgresDSN                           Hidden[string]            `env:"POSTGRES_DSN"`
	APIKeys                               Hidden[[]string]          `env:"API_KEYS"`
	APIKeyTenants                         Hidden[map[string]string] `env:"API_KEY_TENANTS"`
	APIKeyRoles                           Hidden[map[string]string] `env:"API_KEY_ROLES"`
	DefaultRole                           string                    `env:"DEFAULT_ROLE"`
	ServiceAccountDisabledCacheTTLSeconds int                       `env:"SERVICE_ACCOUNT_DISABLED_CACHE_TTL_SECONDS"`
	AdminSubjects                         []string                  `env:"ADMIN_SUBJECTS"`
	AdminRoleCacheTTLSeconds              int                       `env:"ADMIN_ROLE_CACHE_TTL_SECONDS"`
	IdentityProvider                      string                    `env:"IDENTITY_PROVIDER"`
	IdentityIssuerAllowlist               []string                  `env:"IDENTITY_ISSUER_ALLOWLIST"`
	IdentityCacheTTLSeconds               int                       `env:"IDENTITY_CACHE_TTL_SECONDS"`
	IdentityKeyCacheTTLSeconds            int                       `env:"IDENTITY_KEY_CACHE_TTL_SECONDS"`
	IdentityHTTPTimeoutSeconds            float64                   `env:"IDENTITY_HTTP_TIMEOUT_SECONDS"`
	IdentityClockSkewSeconds              int                       `env:"IDENTITY_CLOCK_SKEW_SECONDS"`
	UserStoreBackend                      string                    `env:"USER_STORE_BACKEND"`
	UserStorePath                         string                    `env:"USER_STORE_PATH"`
	UserStoreDSN                          Hidden[string]            `env:"USER_STORE_DSN"`
	ACLBackfillOwner                      string                    `env:"ACL_BACKFILL_OWNER"`
	TenantCollections                     map[string][]string       `env:"TENANT_COLLECTIONS"`
	AllowedOrigins                        []string                  `env:"ALLOWED_ORIGINS"`
	RootPath                              string                    `env:"ROOT_PATH"`
	TopK                                  int                       `env:"TOP_K"`
	RetrievalCandidateMultiplier          int                       `env:"RETRIEVAL_CANDIDATE_MULTIPLIER"`
	RRFK                                  int                       `env:"RRF_K"`
	RetrievalMaxPerDoc                    int                       `env:"RETRIEVAL_MAX_PER_DOC"`
	RetrievalDemoteBoilerplate            bool                      `env:"RETRIEVAL_DEMOTE_BOILERPLATE"`
	MultiqueryN                           int                       `env:"MULTIQUERY_N"`
	GraphContextScore                     float64                   `env:"GRAPH_CONTEXT_SCORE"`
	GraphContextDepth                     int                       `env:"GRAPH_CONTEXT_DEPTH"`
	GraphMinConfidence                    int                       `env:"GRAPH_MIN_CONFIDENCE"`
	GraphQueryEntityMax                   int                       `env:"GRAPH_QUERY_ENTITY_MAX"`
	GraphQueryNgramMax                    int                       `env:"GRAPH_QUERY_NGRAM_MAX"`
	LLMMaxContextChars                    int                       `env:"LLM_MAX_CONTEXT_CHARS"`
	PromptTemplatesFile                   string                    `env:"PROMPT_TEMPLATES_FILE"`
	LLMMaxOutputTokens                    Hidden[int]               `env:"LLM_MAX_OUTPUT_TOKENS"`
	RerankerModel                         string                    `env:"RERANKER_MODEL"`
	RerankEnabled                         bool                      `env:"RERANK_ENABLED"`
	RerankCandidates                      int                       `env:"RERANK_CANDIDATES"`
	RerankIncludeSymbolGlossary           bool                      `env:"RERANK_INCLUDE_SYMBOL_GLOSSARY"`
	RerankGlossaryTimeout                 float64                   `env:"RERANK_GLOSSARY_TIMEOUT"`
	CrossencoderSidecarURL                string                    `env:"CROSSENCODER_SIDECAR_URL"`
	RerankerTimeout                       float64                   `env:"RERANKER_TIMEOUT"`
	RerankerProvider                      string                    `env:"RERANKER_PROVIDER"`
	RerankerBaseURL                       string                    `env:"RERANKER_BASE_URL"`
	RerankerFallback                      string                    `env:"RERANKER_FALLBACK"`
	RerankerFallbackModel                 string                    `env:"RERANKER_FALLBACK_MODEL"`
	RerankerBreakerThreshold              int                       `env:"RERANKER_BREAKER_THRESHOLD"`
	RerankerBreakerCooldown               float64                   `env:"RERANKER_BREAKER_COOLDOWN"`
	RerankerStrictMaxWait                 float64                   `env:"RERANKER_STRICT_MAX_WAIT"`
	LogLevel                              string                    `env:"LOG_LEVEL"`
	LogFormat                             string                    `env:"LOG_FORMAT"`
	LogDampenLoggers                      []string                  `env:"LOG_DAMPEN_LOGGERS"`
	LatencyRollupSeconds                  float64                   `env:"LATENCY_ROLLUP_SECONDS"`
	CollectionAccessFlushSeconds          float64                   `env:"COLLECTION_ACCESS_FLUSH_SECONDS"`
	CollectionStateCacheSeconds           float64                   `env:"COLLECTION_STATE_CACHE_SECONDS"`
	CollectionRestoreRetryAfter           int                       `env:"COLLECTION_RESTORE_RETRY_AFTER"`
	RequestDeadlineSeconds                float64                   `env:"REQUEST_DEADLINE_SECONDS"`
	QueryPartialLegs                      bool                      `env:"QUERY_PARTIAL_LEGS"`
	TenantQueueWaitSeconds                float64                   `env:"TENANT_QUEUE_WAIT_SECONDS"`
	RegistryReloadSeconds                 float64                   `env:"REGISTRY_RELOAD_SECONDS"`
	ModelURLAllowlistPortlessAny          bool                      `env:"MODEL_URL_ALLOWLIST_PORTLESS_ANY"`
	GoRegistryTouchEnabled                bool                      `env:"GO_REGISTRY_TOUCH_ENABLED"`
	APIKeyDigests                         Hidden[[]string]          `env:"API_KEY_DIGESTS"`
	APIKeyDigestTenants                   Hidden[map[string]string] `env:"API_KEY_DIGEST_TENANTS"`
	APIKeyDigestRoles                     Hidden[map[string]string] `env:"API_KEY_DIGEST_ROLES"`

	// phase0Secrets are the set string values of the Secret-class fields
	// this build does not read (GOWE_TOKEN): never used, only listed by
	// CredentialValues, so a dependency that knows one cannot have it
	// passed on either.
	phase0Secrets Hidden[[]string]
}

// Environ turns os.Environ() into a map (the first "=" splits).
func Environ(kv []string) map[string]string {
	out := make(map[string]string, len(kv))
	for _, e := range kv {
		if i := strings.IndexByte(e, '='); i > 0 {
			out[e[:i]] = e[i+1:]
		}
	}
	return out
}

// Merge returns file overlaid with environ: an environment variable replaces
// every spelling of the same name (ASCII case-insensitive) from the file.
func Merge(file, environ map[string]string) map[string]string {
	out := make(map[string]string, len(file)+len(environ))
	for k, v := range file {
		out[k] = v
	}
	for k := range environ {
		for fk := range out {
			if strings.EqualFold(fk, k) {
				delete(out, fk)
			}
		}
	}
	for k, v := range environ {
		out[k] = v
	}
	return out
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// canonical maps env onto upper-case names.
func canonical(env map[string]string) (map[string]string, []Problem) {
	exact := map[string]string{}
	variants := map[string]map[string]string{} // NAME -> spelling -> value
	for k, v := range env {
		if !isASCII(k) {
			continue
		}
		u := strings.ToUpper(k)
		if k == u {
			exact[u] = v
			continue
		}
		if variants[u] == nil {
			variants[u] = map[string]string{}
		}
		variants[u][k] = v
	}
	var probs []Problem
	for _, u := range sortedKeys(variants) {
		if _, ok := exact[u]; ok {
			continue
		}
		var val string
		first := true
		for _, sp := range sortedKeys(variants[u]) {
			v := variants[u][sp]
			if first {
				val, first = v, false
			} else if v != val {
				probs = append(probs, Problem{Key: u, Msg: "set more than once in different letter case with different values"})
				break
			}
		}
		exact[u] = val
	}
	return exact, probs
}

// Load decodes env (see Environ / Merge) into Settings. Every known field is
// decoded, Phase 0 included, so a value Python's Settings() refuses is
// refused here too and with the same key; only Phase-1 values are kept. Any
// Problem means "do not start": the Settings is then nil.
func Load(env map[string]string) (*Settings, []Problem) {
	vals, probs := canonical(env)
	s := &Settings{}
	members := memberIndex()
	var phase0 []string
	for _, f := range fields {
		raw, present := vals[f.Name]
		var v any
		var err error
		switch {
		case present:
			v, err = parseField(f, raw)
		case f.Optional && f.Default == "" && f.GoDefault == "":
			v = nil
		default:
			text := f.Default
			if f.GoDefault != "" {
				text = f.GoDefault
			}
			v, err = parseField(f, text)
			if err != nil {
				err = fmt.Errorf("internal: the table default does not parse: %v", err)
			}
		}
		if err != nil {
			msg := err.Error()
			if f.Class == Secret {
				msg = "the value is not a valid " + f.Kind.String() + " (value hidden: secret)"
			}
			probs = append(probs, Problem{Key: f.Name, Msg: msg})
			continue
		}
		if f.Phase < 1 {
			if str, ok := v.(string); ok && f.Class == Secret && str != "" {
				phase0 = append(phase0, str) // never used, only never passed on
			}
			continue
		}
		idx, ok := members[f.Name]
		if !ok {
			probs = append(probs, Problem{Key: f.Name, Msg: "internal: Phase-1 field has no Settings member"})
			continue
		}
		if err := assign(reflect.ValueOf(s).Elem().Field(idx), v); err != nil {
			probs = append(probs, Problem{Key: f.Name, Msg: "internal: " + err.Error()})
		}
	}
	s.phase0Secrets = NewHidden(phase0)
	if len(probs) == 0 {
		probs = append(probs, s.modelChecks()...)
	}
	if len(probs) > 0 {
		return nil, probs
	}
	return s, nil
}

// modelChecks are config.py's two model validators (run, as in pydantic,
// only when every field decoded).
func (s *Settings) modelChecks() []Problem {
	var probs []Problem
	// _refuse_role_defaults_with_explicit_collection
	if s.QdrantCollectionExplicit != "" {
		var role []string
		if s.EmbeddingQueryPrefix != "" {
			role = append(role, "EMBEDDING_QUERY_PREFIX")
		}
		if s.EmbeddingPassagePrefix != "" {
			role = append(role, "EMBEDDING_PASSAGE_PREFIX")
		}
		if len(s.EmbeddingQueryExtraBody) > 0 {
			role = append(role, "EMBEDDING_QUERY_EXTRA_BODY")
		}
		if len(role) > 0 {
			probs = append(probs, Problem{Key: "QDRANT_COLLECTION_EXPLICIT", Msg: fmt.Sprintf(
				"%s cannot be set together with QDRANT_COLLECTION_EXPLICIT=%q: the role defaults change how the "+
					"default collection is embedded, but a pinned collection keeps its existing vectors",
				strings.Join(role, ", "), s.QdrantCollectionExplicit)})
		}
	}
	// _validate_vllm_reranker
	if s.RerankerProvider == "vllm" {
		switch {
		case strings.TrimSpace(s.RerankerBaseURL) == "":
			probs = append(probs, Problem{Key: "RERANKER_BASE_URL", Msg: "RERANKER_PROVIDER=vllm requires RERANKER_BASE_URL (the router base)"})
		case strings.TrimSpace(s.RerankerModel) == "":
			probs = append(probs, Problem{Key: "RERANKER_MODEL", Msg: "RERANKER_PROVIDER=vllm requires RERANKER_MODEL (the served model id)"})
		// The tenant's own setting: held to the allowlist as Python holds it,
		// with Python's port rule (a portless entry permits any port), so a
		// tenant.env Python accepts is not refused here for its port alone.
		// The stricter Go parsing (urlgate.go) still applies. Registry URLs
		// use the tenant's rule (Settings.ModelURLAllowed), strict by default.
		case !URLAllowed(s.RerankerBaseURL, s.ModelURLAllowlist, PortlessAnyPort):
			probs = append(probs, Problem{Key: "RERANKER_BASE_URL", Msg: fmt.Sprintf(
				"%q is not permitted by MODEL_URL_ALLOWLIST (configured prefixes: %v)", s.RerankerBaseURL, s.ModelURLAllowlist)})
		}
	}
	return probs
}

// parseField decodes one value of f and applies its Allowed and Range.
func parseField(f Field, raw string) (any, error) {
	if f.Optional && f.BlankIsUnset && strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var v any
	var err error
	switch f.Kind {
	case String:
		v = raw
	case Enum:
		v, err = ParseEnum(raw, f.Allowed, f.Fold)
	case Prefix:
		v, err = ParsePrefix(f.Name, raw)
	case Bool:
		v, err = ParseBool(raw)
	case Int:
		var n int64
		if n, err = ParseInt(raw); err == nil {
			if n < math.MinInt || n > math.MaxInt {
				err = fmt.Errorf("%q is out of range", raw)
			}
			err = checkRange(f, float64(n), err)
			v = int(n)
		}
	case Float:
		var x float64
		if x, err = ParseFloat(raw); err == nil {
			err = checkRange(f, x, nil)
			v = x
		}
	case JSONList:
		v, err = ParseJSONList(raw)
	case JSONMap:
		v, err = ParseJSONMap(raw)
	case JSONListMap:
		v, err = ParseJSONListMap(raw)
	case SplitList:
		v, err = SplitListEnv(raw)
	case Normalize:
		v, err = ParseNormalize(raw)
	case ExtraBody:
		v, err = ParseExtraBody(raw)
	default:
		err = fmt.Errorf("unknown kind %v", f.Kind)
	}
	if err == errNull {
		// pydantic-settings: a JSON null is "not set"; the default applies.
		return parseField(f, f.Default)
	}
	if err != nil {
		return nil, err
	}
	return v, nil
}

func checkRange(f Field, x float64, err error) error {
	if err != nil {
		return err
	}
	r := f.Range
	if r.Finite && (math.IsInf(x, 0) || math.IsNaN(x)) {
		return fmt.Errorf("must be a finite number")
	}
	if r.HasMin {
		if r.MinExclusive && !(x > r.Min) {
			return fmt.Errorf("must be > %v", r.Min)
		}
		if !r.MinExclusive && !(x >= r.Min) {
			return fmt.Errorf("must be >= %v", r.Min)
		}
	}
	if r.HasMax && !(x <= r.Max) {
		return fmt.Errorf("must be <= %v", r.Max)
	}
	return nil
}

// memberIndex maps env tag -> struct field index of Settings.
func memberIndex() map[string]int {
	t := reflect.TypeOf(Settings{})
	out := make(map[string]int, t.NumField())
	for i := 0; i < t.NumField(); i++ {
		if tag := t.Field(i).Tag.Get("env"); tag != "" {
			out[tag] = i
		}
	}
	return out
}

func assign(dst reflect.Value, v any) error {
	if sv, ok := dst.Addr().Interface().(secretValue); ok {
		if !sv.setAny(v) {
			return fmt.Errorf("value of type %T does not fit %s", v, dst.Type())
		}
		return nil
	}
	if v == nil {
		dst.Set(reflect.Zero(dst.Type()))
		return nil
	}
	rv := reflect.ValueOf(v)
	if dst.Kind() == reflect.Pointer {
		if !rv.Type().AssignableTo(dst.Type().Elem()) {
			return fmt.Errorf("value of type %T does not fit %s", v, dst.Type())
		}
		p := reflect.New(dst.Type().Elem())
		p.Elem().Set(rv)
		dst.Set(p)
		return nil
	}
	if !rv.Type().AssignableTo(dst.Type()) {
		return fmt.Errorf("value of type %T does not fit %s", v, dst.Type())
	}
	dst.Set(rv)
	return nil
}

// Redacted returns env name -> textual value of every Phase-1 field, with
// each set Secret-class value replaced by Redacted (an empty one stays "").
// Lists and maps are compact JSON; an unset optional number is "". A
// URL-typed field (Field.URL) is rendered through RedactURL: every URL of
// it, list elements and map values included, loses its userinfo, query and
// fragment.
func (s Settings) Redacted() map[string]string {
	out := map[string]string{}
	v := reflect.ValueOf(&s).Elem() // addressable, for the Hidden check
	t := v.Type()
	for i := 0; i < t.NumField(); i++ {
		tag := t.Field(i).Tag.Get("env")
		if tag == "" {
			continue
		}
		fv := v.Field(i)
		if f, ok := Lookup(tag); ok && f.URL {
			fv = redactURLValue(fv)
		}
		out[tag] = text(fv)
	}
	return out
}

func text(v reflect.Value) string {
	if st, ok := v.Interface().(fmt.Stringer); ok {
		if _, secret := v.Addr().Interface().(secretValue); secret {
			return st.String()
		}
	}
	switch v.Kind() {
	case reflect.Pointer:
		if v.IsNil() {
			return ""
		}
		return text(v.Elem())
	case reflect.String:
		return v.String()
	case reflect.Bool:
		return strconv.FormatBool(v.Bool())
	case reflect.Int:
		return strconv.FormatInt(v.Int(), 10)
	case reflect.Float64:
		return strconv.FormatFloat(v.Float(), 'g', -1, 64)
	}
	b, err := json.Marshal(v.Interface())
	if err != nil {
		return "<unprintable>"
	}
	return string(b)
}

// String prints the Redacted view, sorted by name.
func (s Settings) String() string {
	r := s.Redacted()
	var b strings.Builder
	b.WriteString("Settings{")
	for i, k := range sortedKeys(r) {
		if i > 0 {
			b.WriteByte(' ')
		}
		b.WriteString(k)
		b.WriteByte('=')
		b.WriteString(strconv.Quote(r[k]))
	}
	b.WriteByte('}')
	return b.String()
}

// GoString keeps %#v redacted.
func (s Settings) GoString() string { return s.String() }

// Format makes every fmt verb print the Redacted view.
func (s Settings) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, s.String()) }

// MarshalJSON encodes the Redacted view.
func (s Settings) MarshalJSON() ([]byte, error) { return json.Marshal(s.Redacted()) }

// LogValue makes slog log the Redacted view.
func (s Settings) LogValue() slog.Value {
	r := s.Redacted()
	attrs := make([]slog.Attr, 0, len(r))
	for _, k := range sortedKeys(r) {
		attrs = append(attrs, slog.String(k, r[k]))
	}
	return slog.GroupValue(attrs...)
}
