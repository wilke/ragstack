package settings

// Value rules for public keys (#775).
//
// Classify decides WHETHER the typed env API may edit a key; this table
// decides, for the keys that have a row, WHAT a value may be and what an
// operator should know when it changes. A public key without a row is accepted
// as any string, as every public key was before this table existed — the API's
// own validation at start-up is the backstop. A row exists where a bad value
// would be silent: config.py turns an unknown glossary mode into "off" with a
// warning, so an `env set` typo would otherwise look applied and do nothing.
//
// Mirrors python/ragstack/config.py; keep the accepted values in step with it.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Restart scopes: what has to happen before a new value is in effect.
const (
	// ScopeAPIRestart: read by the API at start-up and used per request;
	// `tenant restart <t> --only api` applies it, no re-ingest.
	ScopeAPIRestart = "api-restart"
	// ScopeNewIngests: read at start-up, applied to ingests that run after
	// the restart; chunks already in an index keep what they were built with.
	ScopeNewIngests = "new-ingests"
)

// PublicRule is the value check and the operator note for one public key.
type PublicRule struct {
	// Check returns nil for an acceptable value.
	Check func(value string) error
	// Scope is one of the Scope* constants.
	Scope string
	// Help is shown with every `env set` of the key.
	Help string
}

func oneOf(allowed ...string) func(string) error {
	return func(v string) error {
		for _, a := range allowed {
			if v == a {
				return nil
			}
		}
		return fmt.Errorf("%q is not one of %s", v, strings.Join(allowed, "|"))
	}
}

// oneOfFold is oneOf after config.py's lower() (ValidatePublic has already
// refused surrounding whitespace).
func oneOfFold(allowed ...string) func(string) error {
	inner := oneOf(allowed...)
	return func(v string) error { return inner(strings.ToLower(v)) }
}

// decimalFloat is the DECIMAL float syntax Python's float() and pydantic
// accept: an optional sign, digits with single underscores between them, an
// optional fraction ("5.", ".5"), an optional exponent. strconv.ParseFloat
// alone would also take hex floats ("0x1p4" = 16), which pydantic refuses.
var decimalFloat = regexp.MustCompile(
	`^[+-]?(\d(_?\d)*(\.(\d(_?\d)*)?)?|\.\d(_?\d)*)([eE][+-]?\d(_?\d)*)?$`)

// nonNegativeFloat is a finite decimal float >= 0. NaN, infinities and
// negatives parse in pydantic but are refused here deliberately: none is a
// meaningful boost.
func nonNegativeFloat(v string) error {
	switch strings.TrimLeft(strings.ToLower(v), "+-") {
	case "nan", "inf", "infinity":
		return fmt.Errorf("%q must be a finite number >= 0", v)
	}
	if !decimalFloat.MatchString(v) {
		return fmt.Errorf("%q is not a number (decimal notation)", v)
	}
	f, err := strconv.ParseFloat(strings.ReplaceAll(v, "_", ""), 64)
	if err != nil {
		return fmt.Errorf("%q is not a number (decimal notation)", v)
	}
	if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 {
		return fmt.Errorf("%q must be a finite number >= 0", v)
	}
	return nil
}

// pydanticBool is the set of strings pydantic accepts for a bool field
// (case-insensitive, as pydantic folds it; no surrounding whitespace).
func pydanticBool(v string) error {
	switch strings.ToLower(v) {
	case "0", "off", "f", "false", "n", "no", "1", "on", "t", "true", "y", "yes":
		return nil
	}
	return fmt.Errorf("%q is not a boolean (true|false|1|0|yes|no|on|off)", v)
}

// glossaryConfigKeys are the field names of GlossaryConfig
// (python/ragstack/ingestion/symbol_glossary.py). config_from_json ignores an
// unknown key with only a log warning, so a typo would look applied.
// TestGlossaryConfigKeysMatchPython keeps the two in step.
var glossaryConfigKeys = set(
	"max_definitions_per_symbol", "max_definition_words", "max_entries_per_chunk", "max_chars_per_chunk",
	"allow_single_letter", "positional", "attach_only_with_value", "definition_window",
	"rule_where", "rule_appositive", "rule_is_the", "rule_parenthetical", "rule_respectively",
)

// glossaryConfigJSON is empty ("the defaults") or a JSON object whose keys are
// all GlossaryConfig fields. Value types are coerced (or refused, with a
// warning) by the API's config_from_json.
func glossaryConfigJSON(v string) error {
	if v == "" {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(v), &m); err != nil || m == nil {
		return fmt.Errorf("not a JSON object (the API would silently fall back to the defaults)")
	}
	for k := range m {
		if !glossaryConfigKeys[k] {
			return fmt.Errorf("%q is not a GlossaryConfig key (the API would ignore it); known: %s",
				k, strings.Join(keys(glossaryConfigKeys), ", "))
		}
	}
	return nil
}

// glossaryLLMKnobs are the keys SYMBOL_GLOSSARY_LLM_INPUTS_JSON may set and
// their Python types — python/ragstack/ingestion/glossary_inputs.py's
// KNOB_TYPES, kept in step by TestGlossaryLLMKnobsMatchPython. The API refuses
// to BOOT on anything else, so the ctl refuses it at `env set` instead.
var glossaryLLMKnobs = map[string]string{
	"glossary_llm_concurrency":   "int",
	"glossary_llm_timeout_s":     "float",
	"glossary_llm_max_tokens":    "int",
	"glossary_llm_window_chars":  "int",
	"glossary_llm_max_windows":   "int",
	"glossary_llm_thinking":      "str",
	"glossary_llm_repair_rounds": "int",
	"glossary_llm_cutoff_retry":  "str",
	"glossary_llm_deadline_s":    "float",
	"glossary_llm_min_chars":     "int",
	"glossary_llm_seed":          "int",
	"glossary_llm_extra_body":    "str",
}

// glossaryLLMChoices are glossary_inputs.KNOB_CHOICES.
var glossaryLLMChoices = map[string][]string{
	"glossary_llm_thinking":     {"off", "on", "unset"},
	"glossary_llm_cutoff_retry": {"off", "split"},
}

// glossaryLLMPositive must be > 0 when given (the tool refuses 0 with --llm on);
// glossaryWindowOverlap is symbol_glossary_llm.WINDOW_OVERLAP.
var glossaryLLMPositive = set("glossary_llm_timeout_s", "glossary_llm_max_tokens",
	"glossary_llm_window_chars", "glossary_llm_max_windows")

const glossaryWindowOverlap = 2000

// glossaryInputsJSON is empty or a JSON object of known knobs with the API's
// types (glossary_inputs.glossary_settings_problems): an int is a JSON
// integer, a float any number, never a boolean, none negative; the choices;
// the required limits > 0; the window longer than the overlap; extra_body a
// JSON-object string that sets no request field the step owns and carries no
// credential-like key.
func glossaryInputsJSON(v string) error {
	if v == "" {
		return nil
	}
	dec := json.NewDecoder(strings.NewReader(v))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil || m == nil {
		return fmt.Errorf("not a JSON object (the API refuses to boot)")
	}
	for _, k := range keysOf(m) {
		want, known := glossaryLLMKnobs[k]
		if !known {
			return fmt.Errorf("%q is not a glossary step knob (the API refuses to boot); known: %s",
				k, strings.Join(keysOf(glossaryLLMKnobs), ", "))
		}
		if err := glossaryKnobValue(k, want, m[k]); err != nil {
			return err
		}
	}
	return nil
}

func glossaryKnobValue(k, want string, raw any) error {
	switch want {
	case "int", "float":
		n, ok := raw.(json.Number)
		if !ok {
			return fmt.Errorf("%s must be %s", k, want)
		}
		f, err := n.Float64()
		if err != nil {
			return fmt.Errorf("%s must be %s", k, want)
		}
		if want == "int" {
			if _, err := n.Int64(); err != nil {
				return fmt.Errorf("%s must be int", k)
			}
		}
		if f < 0 {
			return fmt.Errorf("%s must be >= 0", k)
		}
		if glossaryLLMPositive[k] && f <= 0 {
			return fmt.Errorf("%s must be > 0 with llm on", k)
		}
		if k == "glossary_llm_window_chars" && f <= glossaryWindowOverlap {
			return fmt.Errorf("%s must be > %d (the window overlap)", k, glossaryWindowOverlap)
		}
	case "str":
		s, ok := raw.(string)
		if !ok {
			return fmt.Errorf("%s must be str", k)
		}
		if choices, ok := glossaryLLMChoices[k]; ok && !contains(choices, s) {
			return fmt.Errorf("%s must be one of %s", k, strings.Join(choices, "|"))
		}
		if k == "glossary_llm_extra_body" {
			return glossaryExtraBody(s)
		}
	}
	return nil
}

// glossaryCoreFields are symbol_glossary_llm.CORE_REQUEST_FIELDS.
var glossaryCoreFields = set("model", "messages", "max_tokens", "temperature", "seed")

// The credential-like key rule of symbol_glossary_llm._secret_like.
var (
	glossarySecretKeys = set("api_key", "apikey", "authorization", "auth", "token", "secret",
		"password", "passwd", "bearer", "credential", "credentials", "x_api_key", "key")
	glossarySecretSuffixes = []string{"_token", "_secret", "_password", "_api_key", "_apikey", "_key",
		"_authorization", "_credential", "_credentials"}
	camelBoundary = regexp.MustCompile(`([a-z0-9])([A-Z])|([A-Z])([A-Z][a-z])`)
)

func secretLikeKey(key string) bool {
	k := camelBoundary.ReplaceAllString(strings.TrimSpace(key), "${1}${3}_${2}${4}")
	k = strings.ReplaceAll(strings.ToLower(k), "-", "_")
	if glossarySecretKeys[k] {
		return true
	}
	for _, s := range glossarySecretSuffixes {
		if strings.HasSuffix(k, s) {
			return true
		}
	}
	return false
}

func secretPaths(obj any, schemaNames bool) []string {
	var out []string
	switch o := obj.(type) {
	case map[string]any:
		for k, v := range o {
			if !schemaNames && secretLikeKey(k) {
				out = append(out, k)
			}
			_, isMap := v.(map[string]any)
			out = append(out, secretPaths(v, !schemaNames && k == "properties" && isMap)...)
		}
	case []any:
		for _, v := range o {
			out = append(out, secretPaths(v, false)...)
		}
	}
	return out
}

func glossaryExtraBody(s string) error {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(s), &obj); err != nil || obj == nil {
		return fmt.Errorf("glossary_llm_extra_body must be a JSON object string")
	}
	for k := range obj {
		if glossaryCoreFields[k] {
			return fmt.Errorf("glossary_llm_extra_body may not set %q: the step sets it itself", k)
		}
	}
	if p := secretPaths(obj, false); len(p) > 0 {
		sort.Strings(p)
		return fmt.Errorf("glossary_llm_extra_body may not carry credential-like keys %v", p)
	}
	return nil
}

// decimalInt is the DECIMAL int syntax pydantic accepts from a string: an
// optional sign and digits with single underscores between them.
var decimalInt = regexp.MustCompile(`^[+-]?\d(_?\d)*$`)

// nonNegativeInt is a decimal int >= 0.
func nonNegativeInt(v string) error {
	if !decimalInt.MatchString(v) {
		return fmt.Errorf("%q is not an integer", v)
	}
	n, err := strconv.ParseInt(strings.ReplaceAll(v, "_", ""), 10, 64)
	if err != nil || n < 0 {
		return fmt.Errorf("%q must be an integer >= 0", v)
	}
	return nil
}

// embeddingMaxInputCharsLimit mirrors embed_input.MAX_INPUT_CHARS_LIMIT: the
// largest signed 32-bit integer, so the value fits the registry's INTEGER
// column on postgres (int4) and the API's Settings bound (le=).
const embeddingMaxInputCharsLimit = 2147483647

// embeddingMaxInputChars is a decimal int in 0..embeddingMaxInputCharsLimit.
func embeddingMaxInputChars(v string) error {
	if err := nonNegativeInt(v); err != nil {
		return err
	}
	n, _ := strconv.ParseInt(strings.ReplaceAll(v, "_", ""), 10, 64)
	if n > embeddingMaxInputCharsLimit {
		return fmt.Errorf("%q must be at most %d", v, embeddingMaxInputCharsLimit)
	}
	return nil
}

// qdrantSearchHNSWEFMax mirrors config.QDRANT_SEARCH_HNSW_EF_MAX: Qdrant has
// no hard cap on hnsw_ef, the bound is ours so a typo cannot make every query
// crawl.
const qdrantSearchHNSWEFMax = 4096

// qdrantSearchHNSWEF is empty (unset: Qdrant's default) or a decimal int in
// 1..qdrantSearchHNSWEFMax.
func qdrantSearchHNSWEF(v string) error {
	if v == "" {
		return nil
	}
	if !decimalInt.MatchString(v) {
		return fmt.Errorf("%q is not an integer", v)
	}
	n, err := strconv.ParseInt(strings.ReplaceAll(v, "_", ""), 10, 64)
	if err != nil || n < 1 || n > qdrantSearchHNSWEFMax {
		return fmt.Errorf("%q must be an integer in 1..%d (empty = Qdrant's default)", v, qdrantSearchHNSWEFMax)
	}
	return nil
}

// qdrantSearchQuantizationRescore is empty (unset: not sent) or a pydantic
// boolean (#1078).
func qdrantSearchQuantizationRescore(v string) error {
	if v == "" {
		return nil
	}
	return pydanticBool(v)
}

// qdrantSearchQuantizationOversamplingMin/Max mirror
// config.QDRANT_SEARCH_QUANTIZATION_OVERSAMPLING_MIN/_MAX.
const (
	qdrantSearchQuantizationOversamplingMin = 1.0
	qdrantSearchQuantizationOversamplingMax = 256.0
)

// qdrantSearchQuantizationOversampling is empty (unset: not sent) or a finite
// decimal number in 1..256 (#1078). NaN and infinities parse in pydantic but
// the API refuses them at boot, so they are refused here.
func qdrantSearchQuantizationOversampling(v string) error {
	if v == "" {
		return nil
	}
	if err := nonNegativeFloat(v); err != nil {
		return err
	}
	f, _ := strconv.ParseFloat(strings.ReplaceAll(v, "_", ""), 64)
	if f < qdrantSearchQuantizationOversamplingMin || f > qdrantSearchQuantizationOversamplingMax {
		return fmt.Errorf("%q must be a number in %g..%g (empty = not sent)", v,
			qdrantSearchQuantizationOversamplingMin, qdrantSearchQuantizationOversamplingMax)
	}
	return nil
}

// servedModel is a model id the API sends verbatim (or compares with what a
// sidecar reports): non-empty, no whitespace, no control character.
func servedModel(v string) error {
	if v == "" {
		return fmt.Errorf("empty: name the served model id")
	}
	for _, r := range v {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return fmt.Errorf("a model id has no whitespace or control character")
		}
	}
	return nil
}

// embeddingExtraBodyMaxBytes mirrors embed_input.EXTRA_BODY_MAX_BYTES.
const embeddingExtraBodyMaxBytes = 4096

// embeddingNormalizeOps mirrors embed_input.NORMALIZE_OPS.
var embeddingNormalizeOps = []string{"strip_whitespace", "uppercase"}

// embeddingExtraBody is empty ("none") or a JSON object that sets neither
// `model` nor `input` (the client sets those), carries no credential-like key
// (GET /v1/config and the collection listing show it), and is at most 4 KiB of
// compact JSON. Mirrors embed_input.validate_extra_body; the API's own
// validation at start-up is the backstop (e.g. for its exact byte count).
func embeddingExtraBody(v string) error {
	if v == "" {
		return nil
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(v), &obj); err != nil || obj == nil {
		return fmt.Errorf("must be a JSON object, e.g. {\"modality\":\"codon\"}")
	}
	for _, k := range []string{"model", "input"} {
		if _, ok := obj[k]; ok {
			return fmt.Errorf("may not set %q: the embedding client sets it itself", k)
		}
	}
	if p := credentialPathsAll(obj, ""); len(p) > 0 {
		sort.Strings(p)
		return fmt.Errorf("may not carry credential-like keys %v (the value is shown by GET /v1/config)", p)
	}
	n, err := extraBodySize(obj)
	if err != nil {
		return fmt.Errorf("is not encodable JSON: %v", err)
	}
	if n > embeddingExtraBodyMaxBytes {
		return fmt.Errorf("is %d bytes of JSON; the cap is %d", n, embeddingExtraBodyMaxBytes)
	}
	return nil
}

// embeddingPrefixMaxChars is embed_input.PREFIX_MAX_CHARS (characters).
const embeddingPrefixMaxChars = 2000

// embeddingPrefix is embed_input.decode_prefix_setting + validate_prefix: a
// plain value, or a JSON string (to keep surrounding whitespace, which an env
// file would drop), of at most 2000 characters after decoding.
func embeddingPrefix(v string) error {
	if len(v) >= 2 && strings.HasPrefix(v, `"`) && strings.HasSuffix(v, `"`) {
		var decoded string
		if err := json.Unmarshal([]byte(v), &decoded); err != nil {
			return fmt.Errorf("is not a valid JSON string: %v", err)
		}
		v = decoded
	}
	if n := utf8.RuneCountInString(v); n > embeddingPrefixMaxChars {
		return fmt.Errorf("is %d characters; the cap is %d", n, embeddingPrefixMaxChars)
	}
	// validate_prefix: no C0 control character nor DEL except tab and newline.
	for i, c := range []rune(v) {
		if (c < 0x20 || c == 0x7f) && c != '\t' && c != '\n' {
			return fmt.Errorf("contains the control character U+%04X at position %d; only tab and newline are allowed", c, i)
		}
	}
	return nil
}

// extraBodySize is embed_input.extra_body_size: UTF-8 bytes of compact JSON
// with no ASCII or HTML escaping (Python: separators=(",",":"),
// ensure_ascii=False). Go still escapes U+2028/U+2029 (3 bytes raw, 6
// escaped) and may print a float differently from Python; the API's own
// check at start-up remains the backstop for those edges.
func extraBodySize(obj any) (int, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(obj); err != nil {
		return 0, err
	}
	return len(bytes.TrimRight(buf.Bytes(), "\n")), nil
}

// credentialPathsAll is embed_input.credential_paths: every credential-like
// key at any depth. Unlike secretPaths (the glossary rule) there is NO
// exemption for keys under a `properties` object — an embedding extra body is
// not a JSON schema.
func credentialPathsAll(obj any, path string) []string {
	var out []string
	switch o := obj.(type) {
	case map[string]any:
		for k, v := range o {
			here := k
			if path != "" {
				here = path + "." + k
			}
			if secretLikeKey(k) {
				out = append(out, here)
			}
			out = append(out, credentialPathsAll(v, here)...)
		}
	case []any:
		for i, v := range o {
			out = append(out, credentialPathsAll(v, fmt.Sprintf("%s[%d]", path, i))...)
		}
	}
	return out
}

// embeddingNormalize is empty or a comma list / JSON array of
// strip_whitespace|uppercase (embed_input.validate_normalize).
func embeddingNormalize(v string) error {
	var items []string
	if strings.HasPrefix(v, "[") {
		var raw []any
		if err := json.Unmarshal([]byte(v), &raw); err != nil {
			return fmt.Errorf("is not a JSON array of strings")
		}
		for _, r := range raw {
			s, ok := r.(string)
			if !ok {
				return fmt.Errorf("is not a JSON array of strings")
			}
			items = append(items, strings.TrimSpace(s))
		}
	} else {
		for _, part := range strings.Split(v, ",") {
			if p := strings.TrimSpace(part); p != "" {
				items = append(items, p)
			}
		}
	}
	for _, it := range items {
		if !contains(embeddingNormalizeOps, it) {
			return fmt.Errorf("%q is not one of %s", it, strings.Join(embeddingNormalizeOps, "|"))
		}
	}
	return nil
}

// glossaryModel is a served model id: non-empty, no whitespace, no control
// character (it is sent verbatim as the request's `model`).
func glossaryModel(v string) error {
	if v == "" {
		return fmt.Errorf("empty (with SYMBOL_GLOSSARY_EXTRACTION=llm the API refuses to boot)")
	}
	for _, r := range v {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return fmt.Errorf("a model id has no whitespace or control character")
		}
	}
	return nil
}

func contains(xs []string, s string) bool {
	for _, x := range xs {
		if x == s {
			return true
		}
	}
	return false
}

func keysOf[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

const glossaryNote = " The glossary is a separate BM25 field (`symbol_glossary`) on the text index; " +
	"see docs/plans/symbol-glossary.md."

var publicRules = map[string]PublicRule{
	// #828: document-structure metadata on chunks.
	"STRUCTURE_METADATA": {
		Check: oneOf("off", "on"),
		Scope: ScopeNewIngests,
		Help: "off|on (default off): stamp section/role/block metadata (section_title, section_path, " +
			"section_level, section_roles, block_types, caption_labels, refers_to, structure_source, " +
			"structure_version) on the chunks of documents that carry a structure. Payload fields only: " +
			"content, chunk ids and vectors are unchanged, so it forks no collection. Applies to documents " +
			"ingested after `tenant restart <t> --only api`, in-process, and on a gowe tenant only when the " +
			"registered workflow declares the `structure_metadata` input and names a stamped tools image. " +
			"Chunks already indexed are never re-stamped (no backfill); a collection re-ingested into is " +
			"then partially covered. See docs/plans/828-document-structure.md.",
	},
	// #754/#763: the per-document symbol glossary.
	"SYMBOL_GLOSSARY_EXTRACTION": {
		Check: oneOf("off", "rules", "llm"),
		Scope: ScopeNewIngests,
		Help: "off|rules|llm (default rules, #783). llm (#847 G2b): a gowe tenant's workflow " +
			"glossary step also asks SYMBOL_GLOSSARY_LLM_ENDPOINT/_MODEL (both required, or the API " +
			"refuses to boot); in-process it reads as rules. Applies to documents ingested after " +
			"`tenant restart <t> --only api`, on both ingest paths: in-process, and a gowe tenant's worker " +
			"ingest, which receives it as the `symbol_glossary` workflow input when the registered " +
			"pdf-ingest-scatter workflow declares it. Chunks already indexed are unchanged until they are " +
			"re-ingested or backfilled; backfill before raising TEXT_SYMBOL_GLOSSARY_BOOST above 0. " +
			"scripts/backfill_symbol_glossary.py does NOT read it (it takes --config and --llm-cache on its " +
			"command line)." + glossaryNote,
	},
	"SYMBOL_GLOSSARY_CONFIG_JSON": {
		Check: glossaryConfigJSON,
		Scope: ScopeNewIngests,
		Help: "GlossaryConfig overrides as a JSON object (empty = defaults); every key must be a " +
			"GlossaryConfig field. Unlike SYMBOL_GLOSSARY_EXTRACTION, it affects only in-process API ingests " +
			"after `tenant restart <t> --only api` (a gowe worker runs the default config); the backfill " +
			"script takes its own --config." + glossaryNote,
	},
	// #847 G2b: the glossary step's model and limits (gowe, llm mode).
	"SYMBOL_GLOSSARY_LLM_MODEL": {
		Check: glossaryModel,
		Scope: ScopeNewIngests,
		Help: "the served model id the glossary step asks (#847 G2b), sent as a workflow input with " +
			"SYMBOL_GLOSSARY_EXTRACTION=llm on a gowe tenant; required there (no fallback to LLM_MODEL). " +
			"Applies to ingests after `tenant restart <t> --only api`.",
	},
	"SYMBOL_GLOSSARY_LLM_INPUTS_JSON": {
		Check: glossaryInputsJSON,
		Scope: ScopeNewIngests,
		Help: "the glossary step's limits as a JSON object keyed by the workflow input names " +
			"(glossary_llm_concurrency, _timeout_s, _max_tokens, _window_chars, _max_windows, _thinking, " +
			"_repair_rounds, _cutoff_retry, _deadline_s, _min_chars, _seed, _extra_body); omitted keys take " +
			"the API's defaults. Concurrency is the tenant's TOTAL in flight, split across a run's batches. " +
			"Applies to ingests after `tenant restart <t> --only api`.",
	},
	"TEXT_SYMBOL_GLOSSARY_BOOST": {
		Check: nonNegativeFloat,
		Scope: ScopeAPIRestart,
		Help: "a number >= 0; 0 (the default) leaves the BM25 query byte-identical to before #754. " +
			"Query-time: it takes effect at `tenant restart <t> --only api`, with no re-ingest. On an index " +
			"without the field it is a no-op, so backfill first. Trial only with the reranker on." + glossaryNote,
	},
	"RERANK_INCLUDE_SYMBOL_GLOSSARY": {
		Check: pydanticBool,
		Scope: ScopeAPIRestart,
		Help: "true|false (default true): the cross-encoder scores a chunk's content plus its " +
			"`symbol_glossary` instead of content alone; a chunk without a glossary is scored exactly as " +
			"before. Query-time: it takes effect at `tenant restart <t> --only api`, with no re-ingest. It " +
			"only matters for chunks that carry a glossary (extracted since v1.6.12 or backfilled), is " +
			"independent of TEXT_SYMBOL_GLOSSARY_BOOST, and changes reranked result ORDER on those " +
			"collections (never a source's content) — tell evaluation users before changing it." + glossaryNote,
	},
	"RERANK_GLOSSARY_TIMEOUT": {
		Check: nonNegativeFloat,
		Scope: ScopeAPIRestart,
		Help: "seconds, a number >= 0 (default 2): the bound on the one Elasticsearch lookup that gives " +
			"vector-only rerank candidates their glossary when RERANK_INCLUDE_SYMBOL_GLOSSARY is on. With ES " +
			"down or slow a reranked query waits at most this long and reranks without the glossary. 0 turns " +
			"the lookup off (only BM25 hits are scored with their glossary). Query-time: it takes effect at " +
			"`tenant restart <t> --only api`, with no re-ingest." + glossaryNote,
	},
	// The configured default reranker and its fallback chain
	// (docs/model-registry.md, "Nemotron as the default reranker").
	"RERANKER_PROVIDER": {
		Check: oneOfFold("sidecar", "vllm"),
		Scope: ScopeAPIRestart,
		Help: "sidecar|vllm (default sidecar). vllm makes the model router's /v1/rerank at RERANKER_BASE_URL " +
			"(executable surface: `env set-surface`) the default reranker, asking for RERANKER_MODEL, with the " +
			"crossencoder sidecar as fallback (RERANKER_FALLBACK) and the fused order last. With vllm the API " +
			"refuses to boot without RERANKER_BASE_URL and RERANKER_MODEL, or with a base outside " +
			"MODEL_URL_ALLOWLIST; RERANKER_API_KEY (secret) is sent as the bearer. Changes which model ranks " +
			"every reranked response — tell evaluation users. Applies at `tenant restart <t> --only api`.",
	},
	"RERANKER_FALLBACK": {
		Check: oneOfFold("sidecar", "none"),
		Scope: ScopeAPIRestart,
		Help: "sidecar|none (default sidecar); read only with RERANKER_PROVIDER=vllm. sidecar: when the router " +
			"reranker fails (or its circuit is open) the crossencoder sidecar reranks, and the response says so " +
			"in `degraded`; none: straight to the fused order. Applies at `tenant restart <t> --only api`.",
	},
	"RERANKER_FALLBACK_MODEL": {
		Check: servedModel,
		Scope: ScopeAPIRestart,
		Help: "the model the fallback sidecar serves (default BAAI/bge-reranker-v2-m3): checked against the " +
			"sidecar's /health at startup and echoed as `reranker_model` when the fallback reranked. Applies " +
			"at `tenant restart <t> --only api`.",
	},
	"RERANKER_BREAKER_THRESHOLD": {
		Check: nonNegativeInt,
		Scope: ScopeAPIRestart,
		Help: "an integer >= 0 (default 3): consecutive router-reranker failures (429 included) that open the " +
			"circuit, so requests skip straight to the fallback. 0 disables the breaker. Applies at " +
			"`tenant restart <t> --only api`.",
	},
	"RERANKER_BREAKER_COOLDOWN": {
		Check: nonNegativeFloat,
		Scope: ScopeAPIRestart,
		Help: "seconds, a number >= 0 (default 60): how long an open circuit skips the router reranker before " +
			"one trial call. Applies at `tenant restart <t> --only api`.",
	},
	"RERANKER_STRICT_MAX_WAIT": {
		Check: nonNegativeFloat,
		Scope: ScopeAPIRestart,
		Help: "seconds, a number >= 0 (default 120): the most a `rerank_required` request waits in total " +
			"through the reranker's 429/503 (Retry-After) before it fails with 503 rerank_unavailable. " +
			"Applies at `tenant restart <t> --only api`.",
	},
	// What every embedding request carries / is checked against
	// (python/ragstack/embed_input.py). A collection's registry entry may
	// override each one (embedding_extra_body, …); the API applies both at boot.
	// A collection inherits these four only when it uses the tenant's
	// embedding api AND model; one on another backend gets the defaults.
	"EMBEDDING_EXTRA_BODY": {
		Check: embeddingExtraBody,
		Scope: ScopeAPIRestart,
		Help: "a JSON object (default empty) of extra fields merged into every OpenAI-style /v1/embeddings " +
			"request body, e.g. {\"modality\":\"codon\"}; `model` and `input` are refused, as are " +
			"credential-like keys and more than 4 KiB. Ignored with EMBEDDING_API=sidecar (an ERROR at startup; " +
			"the effective value is {}). Not a secret: " +
			"GET /v1/config and the collection listing show it. A collection's own embedding_extra_body " +
			"replaces it; a collection on another embedding api or model does not inherit it. The GoWe ingest worker cannot send it, so a gowe ingest into an affected collection " +
			"is refused (422). Query-time and local ingests; applies at `tenant restart <t> --only api`." +
			" Changing it changes the vectors the service returns: collections already built under the old value " +
			"no longer match their queries until re-ingested.",
	},
	"EMBEDDING_INPUT_NORMALIZE": {
		Check: embeddingNormalize,
		Scope: ScopeAPIRestart,
		Help: "strip_whitespace and/or uppercase, comma list or JSON array (default empty = unchanged): applied " +
			"in that order to the text SENT to the embedder only, never to stored chunks, the BM25 text or a " +
			"response; strip_whitespace removes every whitespace character. Counted before the length guard. " +
			"A gowe ingest into an affected collection is refused (422). Applies at " +
			"`tenant restart <t> --only api`." +
			" Changing it changes the vectors the service returns: collections already built under the old value " +
			"no longer match their queries until re-ingested.",
	},
	"EMBEDDING_MAX_INPUT_CHARS": {
		Check: embeddingMaxInputChars,
		Scope: ScopeAPIRestart,
		Help: "an integer 0..2147483647 (default 0 = off): the embedding input length guard, in non-whitespace characters " +
			"of the normalised text. Over it, EMBEDDING_INPUT_OVERFLOW decides. ragstack never cuts the text. " +
			"With EMBEDDING_INPUT_OVERFLOW=refuse a gowe ingest into an affected collection is refused (422). " +
			"Applies at `tenant restart <t> --only api`, no re-ingest.",
	},
	"EMBEDDING_INPUT_OVERFLOW": {
		Check: oneOfFold("warn", "refuse"),
		Scope: ScopeAPIRestart,
		Help: "warn|refuse (default warn), read only with EMBEDDING_MAX_INPUT_CHARS > 0. refuse: an over-long " +
			"query answers 400 embedding_input_too_long and an over-long ingest chunk is quarantined; warn: both " +
			"go through unchanged (the service cuts them), the query response carries a `degraded` entry " +
			"(component embedding) and ingest logs one warning per document. Applies at " +
			"`tenant restart <t> --only api`, no re-ingest.",
	},
	// Role-aware embedding (#1061): tenant DEFAULTS of the per-collection
	// fields of the same name. Recorded into a collection POST /v1/collections
	// creates on the tenant's embedding api and model, and applied to the
	// settings-derived default collection; never to an existing collection
	// (they are part of its identity). Their refusal together with
	// QDRANT_COLLECTION_EXPLICIT is the API's (config.py, at load): a
	// PublicRule checks one value, not the tenant's other keys.
	"EMBEDDING_QUERY_PREFIX": {
		Check: embeddingPrefix,
		Scope: ScopeAPIRestart,
		Help: "text prepended to every query before it is embedded (default empty), at most 2000 characters, " +
			"e.g. for Nemotron-3-Embed `query: `. An env file drops a plain value's surrounding whitespace, so a " +
			"prefix that needs it is written as a JSON string: '\"query: \"'. Applies to collections created " +
			"afterwards on the tenant's embedding api and model (recorded into each: part of its identity, " +
			"spec_hash and the physical name); an existing collection keeps what it was created with. It also " +
			"applies to the settings-derived default collection, whose Qdrant name then changes to a new, empty " +
			"store while its Elasticsearch index name does not, so set it before the first ingest. Refused " +
			"(the API does not start) together with QDRANT_COLLECTION_EXPLICIT. " +
			"Applies at `tenant restart <t> --only api`.",
	},
	"EMBEDDING_PASSAGE_PREFIX": {
		Check: embeddingPrefix,
		Scope: ScopeAPIRestart,
		Help: "text prepended to each chunk before it is embedded at ingest (default empty; the stored text is " +
			"unchanged), at most 2000 characters, e.g. `passage: `; write it as a JSON string ('\"passage: \"') " +
			"to keep surrounding whitespace. Same rules as EMBEDDING_QUERY_PREFIX (collections created afterwards " +
			"and the derived default collection, set before the first ingest, refused with " +
			"QDRANT_COLLECTION_EXPLICIT). A gowe ingest into " +
			"a collection that sets a passage prefix is refused (422) unless the ingest workflow names tools image v1.6.27 or later. " +
			"Applies at `tenant restart <t> --only api`.",
	},
	"EMBEDDING_QUERY_EXTRA_BODY": {
		Check: embeddingExtraBody,
		Scope: ScopeAPIRestart,
		Help: "a JSON object (default empty) merged over the extra body of query embedding requests only, e.g. " +
			"{\"input_type\":\"query\"}; same rules as EMBEDDING_EXTRA_BODY. Ignored with EMBEDDING_API=sidecar. " +
			"Same rules as EMBEDDING_QUERY_PREFIX (collections created afterwards and the derived default " +
			"collection, set before the first ingest, refused with QDRANT_COLLECTION_EXPLICIT). " +
			"Applies at `tenant restart <t> --only api`.",
	},
	// #1059: the vector storage type of a collection the API creates.
	"QDRANT_VECTOR_DATATYPE": {
		Check: oneOfFold("float32", "float16"),
		Scope: ScopeAPIRestart,
		Help: "float16|float32 (default float16; float32 is the opt-out): the DEFAULT storage type of the " +
			"vectors in a new Qdrant collection. float16 is deliberate: the embedders in use compute in half " +
			"precision (GenSLM bf16, SFR float16, Nemotron bf16), so it loses nothing for them and halves " +
			"vector storage and page cache; for a true float32 model the ranking effect is negligible but not " +
			"zero. POST /v1/collections may choose per collection (vector_datatype); either way the resolved " +
			"type is recorded in the registry row and used by whoever creates the physical collection (the " +
			"API, a restore after eviction, a bulk or GoWe loader). The setting itself applies only to a create " +
			"that omits the field and to the tenant's default collection. A registry row that records no type " +
			"(created before #1059's per-collection field) is never governed by it: it is re-created float32, " +
			"and the API records the stored type on the row at its next start. Applies only at creation, " +
			"after `tenant restart <t> --only api`: an " +
			"existing collection keeps its type (Qdrant cannot convert in place; switching means re-create " +
			"and reload) and a difference is logged (warning for a recorded type, info otherwise), never " +
			"refused. uint8 is not offered.",
	},
	// The query-time HNSW search depth of every vector search.
	"QDRANT_SEARCH_HNSW_EF": {
		Check: qdrantSearchHNSWEF,
		Scope: ScopeAPIRestart,
		Help: "an integer 1..4096 (default empty = Qdrant's default): the HNSW search depth (hnsw_ef) every " +
			"Qdrant vector search asks for. Higher raises recall against exact search at the cost of latency " +
			"(GenSLM 1M float16 m=16: recall@10 0.960 default, 0.967 at 128, 0.978 at 256, 0.987 at 512; " +
			"median 3.1/3.3/4.4/6.2 ms). Query-time only: no reindex, nothing stored changes. Applies at " +
			"`tenant restart <t> --only api`, no re-ingest.",
	},
	// #1078: how a collection with quantized vectors is searched.
	"QDRANT_SEARCH_QUANTIZATION_RESCORE": {
		Check: qdrantSearchQuantizationRescore,
		Scope: ScopeAPIRestart,
		Help: "true|false (default empty = not sent, Qdrant's default): whether every Qdrant vector search " +
			"rescores the quantized (binary / int8) candidates against the original vectors. Qdrant ignores " +
			"it on a collection without quantized vectors. Query-time only: no reindex, nothing stored " +
			"changes. Applies at `tenant restart <t> --only api`, no re-ingest.",
	},
	"QDRANT_SEARCH_QUANTIZATION_OVERSAMPLING": {
		Check: qdrantSearchQuantizationOversampling,
		Scope: ScopeAPIRestart,
		Help: "a number 1..256 (default empty = not sent): every Qdrant vector search on a quantized " +
			"collection fetches oversampling x limit candidates before rescoring. Qdrant ignores it on a " +
			"collection without quantized vectors (10M GenSLM, binary + rescore + oversampling 64 + hnsw_ef " +
			"512: recall@10 0.9975 protein / 0.996 DNA). Query-time only: no reindex, nothing stored " +
			"changes. Applies at `tenant restart <t> --only api`, no re-ingest.",
	},
	// #747: the duplicate-paper guard.
	"DUPLICATE_POLICY": {
		Check: oneOfFold("refuse", "allow", "off"),
		Scope: ScopeNewIngests,
		Help: "refuse|allow|off — the duplicate-paper guard's default for an API ingest whose request " +
			"names no policy: refuse a DOI/PMCID/PMID the target collection already holds, allow it (chunks " +
			"carry duplicate_of), or no lookup (#747). Applies to ingests after `tenant restart <t> --only api`.",
	},
	"DOI_ENRICHMENT_PUBMED_IDS": {
		Check: pydanticBool,
		Scope: ScopeNewIngests,
		Help: "resolve pmid/pmcid from the NCBI ID Converter during DOI enrichment (#596). " +
			"Applies to ingests after `tenant restart <t> --only api`.",
	},
}

// RuleFor returns the value rule for key, if it has one.
func RuleFor(key string) (PublicRule, bool) {
	r, ok := publicRules[strings.TrimSpace(key)]
	return r, ok
}

// ValidatePublic checks value for a PUBLIC key. A key without a rule accepts
// any value. The error names the key.
func ValidatePublic(key, value string) error {
	r, ok := RuleFor(key)
	if !ok || r.Check == nil {
		return nil
	}
	// As ValidateSurface: no surrounding whitespace and no control character.
	// pydantic does not strip a bool or float, so " true " would pass here
	// and fail Settings() at the next boot; a newline would pass the plan and
	// fail when the env file is written.
	if strings.TrimSpace(value) != value || strings.ContainsAny(value, "\n\r\x00") {
		return fmt.Errorf("%s=%q: the value has leading or trailing whitespace or a control character", key, value)
	}
	if err := r.Check(value); err != nil {
		return fmt.Errorf("%s=%s: %v", key, value, err)
	}
	return nil
}
