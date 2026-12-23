package settings

import (
	"encoding/json"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// Every value rule belongs to a key the env API may edit: a rule on a key that
// is not public is a rule nothing consults.
func TestEveryRuleIsForAPublicKey(t *testing.T) {
	for k, r := range publicRules {
		if Classify(k) != Public {
			t.Errorf("%s has a value rule but classifies as %s", k, Classify(k))
		}
		if r.Check == nil || r.Help == "" {
			t.Errorf("%s: a rule needs a check and help", k)
		}
		if r.Scope != ScopeAPIRestart && r.Scope != ScopeNewIngests {
			t.Errorf("%s: unknown scope %q", k, r.Scope)
		}
	}
}

func TestValidatePublic(t *testing.T) {
	ok := map[string][]string{
		// Decimal forms Python's float() and pydantic also accept (#781 review).
		"TEXT_SYMBOL_GLOSSARY_BOOST": {"0", "1", "1.5", "1_000", "+1", ".5", "5.", "1e3", "1E-2", "-0", "2.5e+1"},
		"SYMBOL_GLOSSARY_EXTRACTION": {"off", "rules", "llm"},
		"SYMBOL_GLOSSARY_CONFIG_JSON": {"", `{}`, `{"definition_window":200}`,
			`{"attach_only_with_value":true,"rule_respectively":false}`},
		"DUPLICATE_POLICY":               {"refuse", "allow", "off", "Refuse"},
		"DOI_ENRICHMENT_PUBMED_IDS":      {"true", "false", "1", "0", "yes", "Off", "TRUE"},
		"RERANK_INCLUDE_SYMBOL_GLOSSARY": {"true", "false", "1", "0", "no", "On", "FALSE"},
		"RERANK_GLOSSARY_TIMEOUT":        {"0", "2", "0.5", "10"},
		"LOG_LEVEL":                      {"anything", ""}, // no rule: any string
		"EMBEDDING_EXTRA_BODY":           {"", `{}`, `{"modality":"codon"}`, `{"modality":"aminoacid","opts":{"a":[1,2.5,null,true]}}`},
		"EMBEDDING_INPUT_NORMALIZE": {"", "strip_whitespace", "uppercase", "uppercase,strip_whitespace",
			"strip_whitespace, uppercase", `["uppercase"]`, `[]`},
		"EMBEDDING_MAX_INPUT_CHARS":          {"0", "1000", "1_000", "2147483647"},
		"EMBEDDING_INPUT_OVERFLOW":           {"warn", "refuse", "Refuse"},
		"QDRANT_VECTOR_DATATYPE":             {"float32", "float16", "FLOAT16", "Float32"},
		"QDRANT_SEARCH_HNSW_EF":              {"", "1", "64", "128", "512", "1_024", "+256", "4096"},
		"QDRANT_SEARCH_QUANTIZATION_RESCORE": {"", "true", "false", "1", "0", "yes", "Off", "TRUE", "on", "n"},
		"QDRANT_SEARCH_QUANTIZATION_OVERSAMPLING": {"", "1", "1.0", "16", "64", "2.5", "256", "+64", "1_6",
			"6.4e1", "5."},
		"EMBEDDING_QUERY_PREFIX": {"", "query:", `"query: "`, `"Instruct: retrieve\nQuery: "`,
			strings.Repeat("é", 2000), `"` + strings.Repeat("x", 2000) + `"`},
		"EMBEDDING_PASSAGE_PREFIX":   {"passage:", `"passage: "`, `""`},
		"EMBEDDING_QUERY_EXTRA_BODY": {"", `{}`, `{"input_type":"query"}`},
	}
	for k, vs := range ok {
		for _, v := range vs {
			if err := ValidatePublic(k, v); err != nil {
				t.Errorf("ValidatePublic(%s, %q) = %v, want accepted", k, v, err)
			}
		}
	}
	bad := map[string][]string{
		"TEXT_SYMBOL_GLOSSARY_BOOST": {"-1", "-0.001", "x", "", "NaN", "+Inf", "inf", "1,5",
			// hex floats: strconv.ParseFloat takes them, pydantic does not
			"0x1p4", "0X10", "0x1.8p1", "-0x1p-2",
			// malformed decimals / underscores Python refuses
			"1__0", "_1", "1_", ".", "e3", "1e",
			// whitespace and control characters (ValidatePublic, for every ruled key)
			" 2 ", "1 ", "1\n", "1\r"},
		"SYMBOL_GLOSSARY_EXTRACTION": {"on", "LLM", "RULES", "", " rules", "rules\n"},
		"SYMBOL_GLOSSARY_CONFIG_JSON": {"{", "null", `"x"`, "[]", `{"definiton_window":200}`, " {}",
			"{}\n"},
		"DUPLICATE_POLICY":               {"skip", "", " refuse", "allow\n"},
		"DOI_ENRICHMENT_PUBMED_IDS":      {"maybe", "", " true ", "1 ", "true\n", "\ttrue"},
		"RERANK_INCLUDE_SYMBOL_GLOSSARY": {"maybe", "", " false", "false\n", "2"},
		"RERANK_GLOSSARY_TIMEOUT":        {"-1", "x", "", "2s", "inf"},
		"EMBEDDING_EXTRA_BODY": {"{", "null", "[]", `"x"`, `{"model":"m"}`, `{"input":"x"}`,
			`{"api_key":"x"}`, `{"opts":{"accessToken":"x"}}`, `{"pad":"` + strings.Repeat("x", 4100) + `"}`},
		"EMBEDDING_INPUT_NORMALIZE": {"lowercase", "strip", "uppercase,trim", `["uppercase",1]`, "[", `{"a":1}`},
		"EMBEDDING_MAX_INPUT_CHARS": {"-1", "x", "", "1.5", "2147483648", "1180591620717411303424"},
		"EMBEDDING_INPUT_OVERFLOW":  {"cut", "", "truncate"},
		// uint8 is deliberately out of scope (#1059); whitespace as for every ruled key.
		"QDRANT_VECTOR_DATATYPE": {"uint8", "float64", "fp16", "", " float16", "float16\n"},
		"QDRANT_SEARCH_HNSW_EF": {"0", "-1", "-128", "4097", "100000", "12.5", "1e3", "x", "128ms",
			" 128", "128\n", "9223372036854775808"},
		"QDRANT_SEARCH_QUANTIZATION_RESCORE": {"maybe", "2", " true", "true\n", "rescore"},
		"QDRANT_SEARCH_QUANTIZATION_OVERSAMPLING": {"0", "0.5", "-1", "256.5", "1000", "1e3", "NaN", "nan",
			"inf", "+Inf", "-inf", "x", "16x", "true", "0x1p4", " 64", "64\n"},
		// A plain value with surrounding whitespace would lose it in the env
		// file: write it as a JSON string instead.
		"EMBEDDING_QUERY_PREFIX": {"query: ", " query:", strings.Repeat("x", 2001),
			`"` + strings.Repeat("x", 2001) + `"`, `"bad \q"`, `"query\u0000: "`, `"query:\r"`,
			`"\u007fquery: "`},
		"EMBEDDING_PASSAGE_PREFIX":   {"passage: ", `"x"y"`},
		"EMBEDDING_QUERY_EXTRA_BODY": {"[]", `{"model":"m"}`, `{"token":"x"}`},
	}
	for k, vs := range bad {
		for _, v := range vs {
			err := ValidatePublic(k, v)
			if err == nil || !strings.Contains(err.Error(), k) {
				t.Errorf("ValidatePublic(%s, %q) = %v, want a refusal naming the key", k, v, err)
			}
		}
	}
}

// #775 names these keys; the boost is query-time and the extraction is not.
func TestGlossaryRuleScopes(t *testing.T) {
	if r, _ := RuleFor("TEXT_SYMBOL_GLOSSARY_BOOST"); r.Scope != ScopeAPIRestart ||
		!strings.Contains(r.Help, "no re-ingest") {
		t.Errorf("TEXT_SYMBOL_GLOSSARY_BOOST rule = %+v", r)
	}
	if r, _ := RuleFor("SYMBOL_GLOSSARY_EXTRACTION"); r.Scope != ScopeNewIngests ||
		!strings.Contains(r.Help, "backfill") {
		t.Errorf("SYMBOL_GLOSSARY_EXTRACTION rule = %+v", r)
	}
	// The reranker's glossary input is query-time, like the boost.
	if r, _ := RuleFor("RERANK_INCLUDE_SYMBOL_GLOSSARY"); r.Scope != ScopeAPIRestart ||
		!strings.Contains(r.Help, "no re-ingest") {
		t.Errorf("RERANK_INCLUDE_SYMBOL_GLOSSARY rule = %+v", r)
	}
	if r, _ := RuleFor("RERANK_GLOSSARY_TIMEOUT"); r.Scope != ScopeAPIRestart {
		t.Errorf("RERANK_GLOSSARY_TIMEOUT rule = %+v", r)
	}
	if Classify("RERANK_INCLUDE_SYMBOL_GLOSSARY") != Public {
		t.Errorf("RERANK_INCLUDE_SYMBOL_GLOSSARY must be public so `env set` can opt a tenant out")
	}
}

// glossaryPy is python/ragstack/ingestion/symbol_glossary.py.
const glossaryPy = "../../../../python/ragstack/ingestion/symbol_glossary.py"

// TestGlossaryConfigKeysMatchPython: the keys SYMBOL_GLOSSARY_CONFIG_JSON may
// carry are exactly GlossaryConfig's fields, so a field added in Python is
// not refused by the ctl and a field removed is not accepted.
func TestGlossaryConfigKeysMatchPython(t *testing.T) {
	b, err := os.ReadFile(glossaryPy)
	if err != nil {
		t.Fatalf("read %s: %v", glossaryPy, err)
	}
	src := string(b)
	start := strings.Index(src, "class GlossaryConfig:")
	end := strings.Index(src, "\nDEFAULT_CONFIG = GlossaryConfig()")
	if start < 0 || end < start {
		t.Fatalf("%s: cannot find the GlossaryConfig body", glossaryPy)
	}
	field := regexp.MustCompile(`(?m)^    ([a-z][a-z0-9_]*)\s*:`)
	py := map[string]bool{}
	for _, m := range field.FindAllStringSubmatch(src[start:end], -1) {
		py[m[1]] = true
	}
	if len(py) < 5 {
		t.Fatalf("parsed only %d GlossaryConfig fields", len(py))
	}
	for k := range py {
		if !glossaryConfigKeys[k] {
			t.Errorf("GlossaryConfig.%s is missing from glossaryConfigKeys (rules.go)", k)
		}
	}
	for k := range glossaryConfigKeys {
		if !py[k] {
			t.Errorf("glossaryConfigKeys lists %s, which is not a GlossaryConfig field", k)
		}
	}
}

// #847 G2b review: the glossary step's model and knob settings are checked at
// `env set`, not first at the tenant's next boot.
func TestGlossaryLLMRules(t *testing.T) {
	ok := map[string][]string{
		"SYMBOL_GLOSSARY_LLM_MODEL": {"org/model-7b", "Qwen/Qwen3.6-35B-A3B", "m"},
		"SYMBOL_GLOSSARY_LLM_INPUTS_JSON": {"", "{}", `{"glossary_llm_max_tokens":8192}`,
			`{"glossary_llm_timeout_s":30.5,"glossary_llm_deadline_s":0,"glossary_llm_thinking":"unset"}`,
			`{"glossary_llm_timeout_s":300}`, `{"glossary_llm_cutoff_retry":"off","glossary_llm_seed":7}`,
			`{"glossary_llm_concurrency":32,"glossary_llm_min_chars":1500,"glossary_llm_window_chars":80000}`,
			`{"glossary_llm_extra_body":"{\"reasoning_effort\":\"low\"}"}`,
			`{"glossary_llm_extra_body":"{\"response_format\":{\"schema\":{\"properties\":{\"token\":{\"type\":\"string\"}}}}}"}`},
	}
	bad := map[string][]string{
		"SYMBOL_GLOSSARY_LLM_MODEL": {"", "a model", "m\tx", "m\x01"},
		"SYMBOL_GLOSSARY_LLM_INPUTS_JSON": {"[1]", "{", "null", `"x"`,
			`{"glossary_llm_bogus":1}`, `{"glossary_llm_endpoint":"http://x:1"}`, `{"glossary_llm":"on"}`,
			`{"glossary_llm_max_tokens":"4096"}`, `{"glossary_llm_max_tokens":1.5}`,
			`{"glossary_llm_max_tokens":true}`, `{"glossary_llm_concurrency":-1}`,
			`{"glossary_llm_timeout_s":"30"}`, `{"glossary_llm_timeout_s":0}`,
			`{"glossary_llm_thinking":"maybe"}`, `{"glossary_llm_cutoff_retry":1}`,
			`{"glossary_llm_window_chars":1000}`, `{"glossary_llm_max_windows":0}`,
			`{"glossary_llm_extra_body":"[1]"}`, `{"glossary_llm_extra_body":{"a":1}}`,
			`{"glossary_llm_extra_body":"{\"model\":\"x\"}"}`,
			`{"glossary_llm_extra_body":"{\"api_key\":\"x\"}"}`,
			`{"glossary_llm_extra_body":"{\"headers\":{\"accessToken\":\"x\"}}"}`},
	}
	for k, vs := range ok {
		if Classify(k) != Public {
			t.Errorf("%s classifies as %s", k, Classify(k))
		}
		for _, v := range vs {
			if err := ValidatePublic(k, v); err != nil {
				t.Errorf("%s=%q refused: %v", k, v, err)
			}
		}
	}
	for k, vs := range bad {
		for _, v := range vs {
			if err := ValidatePublic(k, v); err == nil {
				t.Errorf("%s=%q accepted", k, v)
			}
		}
	}
}

// glossaryInputsPy is python/ragstack/ingestion/glossary_inputs.py.
const glossaryInputsPy = "../../../../python/ragstack/ingestion/glossary_inputs.py"

// TestGlossaryLLMKnobsMatchPython: the knob names, types and choices
// SYMBOL_GLOSSARY_LLM_INPUTS_JSON may carry are the API's own
// (glossary_inputs.KNOB_TYPES / KNOB_CHOICES), so a knob added there is not
// refused by the ctl and one removed is not accepted.
func TestGlossaryLLMKnobsMatchPython(t *testing.T) {
	b, err := os.ReadFile(glossaryInputsPy)
	if err != nil {
		t.Fatalf("read %s: %v", glossaryInputsPy, err)
	}
	src := string(b)
	block := func(name string) string {
		start := strings.Index(src, "\n"+name+":")
		if start < 0 {
			t.Fatalf("%s: no %s", glossaryInputsPy, name)
		}
		end := strings.Index(src[start:], "\n}\n")
		return src[start : start+end]
	}
	typ := regexp.MustCompile(`"(glossary_llm_[a-z_]+)":\s*(int|float|str),`)
	py := map[string]string{}
	for _, m := range typ.FindAllStringSubmatch(block("KNOB_TYPES"), -1) {
		py[m[1]] = m[2]
	}
	if len(py) < 10 {
		t.Fatalf("parsed only %d KNOB_TYPES entries", len(py))
	}
	if len(py) != len(glossaryLLMKnobs) {
		t.Errorf("KNOB_TYPES has %d knobs, glossaryLLMKnobs %d", len(py), len(glossaryLLMKnobs))
	}
	for k, v := range py {
		if glossaryLLMKnobs[k] != v {
			t.Errorf("knob %s: python %s, ctl %q", k, v, glossaryLLMKnobs[k])
		}
	}
	choice := regexp.MustCompile(`"(glossary_llm_[a-z_]+)":\s*\(([^)]*)\)`)
	for _, m := range choice.FindAllStringSubmatch(block("KNOB_CHOICES"), -1) {
		var want []string
		for _, s := range strings.Split(m[2], ",") {
			if s = strings.Trim(strings.TrimSpace(s), `"`); s != "" {
				want = append(want, s)
			}
		}
		if strings.Join(want, "|") != strings.Join(glossaryLLMChoices[m[1]], "|") {
			t.Errorf("choices %s: python %v, ctl %v", m[1], want, glossaryLLMChoices[m[1]])
		}
	}
}

// TestEmbeddingExtraBodyParity runs the parity table shared with
// python/tests/unit/test_embed_input.py: the ctl rule and the API's
// validate_extra_body must accept and refuse exactly the same bodies,
// including the 4 KiB cap measured on UTF-8 bytes of unescaped compact JSON.
func TestEmbeddingExtraBodyParity(t *testing.T) {
	b, err := os.ReadFile("testdata/embedding_extra_body_cases.json")
	if err != nil {
		t.Fatalf("read parity table: %v", err)
	}
	var table struct {
		Cases []struct {
			Name     string `json:"name"`
			Body     string `json:"body"`
			Accepted bool   `json:"accepted"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(b, &table); err != nil || len(table.Cases) < 10 {
		t.Fatalf("parse parity table: %v (%d cases)", err, len(table.Cases))
	}
	for _, c := range table.Cases {
		err := ValidatePublic("EMBEDDING_EXTRA_BODY", c.Body)
		if c.Accepted && err != nil {
			t.Errorf("%s: refused, want accepted: %v", c.Name, err)
		}
		if !c.Accepted && err == nil {
			t.Errorf("%s: accepted, want refused", c.Name)
		}
	}
}

// The glossary rule keeps its JSON-schema exemption; the embedding rule has none.
func TestCredentialUnderPropertiesDiffersByRule(t *testing.T) {
	body := `{"properties":{"api_key":{"type":"string"}}}`
	if err := glossaryExtraBody(body); err != nil {
		t.Errorf("glossary rule changed: %v", err)
	}
	if err := embeddingExtraBody(body); err == nil {
		t.Errorf("embedding rule accepted a credential key under properties")
	}
}

// QDRANT_SEARCH_HNSW_EF is query-time, and its upper bound is the API's: a
// value the ctl accepts must not be one Settings() refuses at the next boot.
func TestQdrantSearchHNSWEFRule(t *testing.T) {
	r, ok := RuleFor("QDRANT_SEARCH_HNSW_EF")
	if !ok || r.Scope != ScopeAPIRestart || !strings.Contains(r.Help, "no re-ingest") {
		t.Errorf("QDRANT_SEARCH_HNSW_EF rule = %+v", r)
	}
	b, err := os.ReadFile(configPy)
	if err != nil {
		t.Fatalf("read %s: %v", configPy, err)
	}
	m := regexp.MustCompile(`(?m)^QDRANT_SEARCH_HNSW_EF_MAX\s*=\s*(\d+)\s*$`).FindSubmatch(b)
	if m == nil {
		t.Fatalf("%s: QDRANT_SEARCH_HNSW_EF_MAX not found", configPy)
	}
	if got := string(m[1]); got != strconv.Itoa(qdrantSearchHNSWEFMax) {
		t.Errorf("python bound %s != go bound %d", got, qdrantSearchHNSWEFMax)
	}
}

// #1078: the quantization search options are query-time, and the oversampling
// bounds are the API's: a value the ctl accepts must not be one Settings()
// refuses at the next boot.
func TestQdrantSearchQuantizationRules(t *testing.T) {
	for _, k := range []string{"QDRANT_SEARCH_QUANTIZATION_RESCORE", "QDRANT_SEARCH_QUANTIZATION_OVERSAMPLING"} {
		r, ok := RuleFor(k)
		if !ok || r.Scope != ScopeAPIRestart || !strings.Contains(r.Help, "no re-ingest") {
			t.Errorf("%s rule = %+v", k, r)
		}
		if c := Classify(k); c != Public {
			t.Errorf("%s class = %v, want Public", k, c)
		}
	}
	b, err := os.ReadFile(configPy)
	if err != nil {
		t.Fatalf("read %s: %v", configPy, err)
	}
	for name, want := range map[string]float64{
		"QDRANT_SEARCH_QUANTIZATION_OVERSAMPLING_MIN": qdrantSearchQuantizationOversamplingMin,
		"QDRANT_SEARCH_QUANTIZATION_OVERSAMPLING_MAX": qdrantSearchQuantizationOversamplingMax,
	} {
		m := regexp.MustCompile(`(?m)^` + name + `\s*=\s*([0-9.]+)\s*$`).FindSubmatch(b)
		if m == nil {
			t.Fatalf("%s: %s not found", configPy, name)
		}
		got, err := strconv.ParseFloat(string(m[1]), 64)
		if err != nil || got != want {
			t.Errorf("python %s = %s, go bound %g", name, m[1], want)
		}
	}
}
