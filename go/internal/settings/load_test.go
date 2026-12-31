package settings

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os/exec"
	"reflect"
	"strings"
	"testing"
)

func mustLoad(t *testing.T, env map[string]string) *Settings {
	t.Helper()
	s, probs := Load(env)
	if len(probs) > 0 {
		t.Fatalf("Load(%v): %v", env, probs)
	}
	return s
}

func TestLoadDefaults(t *testing.T) {
	s := mustLoad(t, nil)
	if s.QdrantTimeout != 30 || s.QdrantVectorDatatype != "float16" || s.TextBackend != "memory" ||
		s.RerankEnabled != true || s.RerankGlossaryTimeout != 2.0 || s.RerankerTimeout != 30 ||
		s.MaxTopK != 100 || s.DefaultRole != "user" || s.IdentityProvider != "none" ||
		s.CollectionStateCacheSeconds != 5.0 || s.LogFormat != "logfmt" || !s.RequireDurableBackends {
		t.Errorf("defaults: %v", s)
	}
	if s.QdrantSearchHNSWEF != nil || s.ElasticsearchTimeout != nil || s.ChunkMaxTokens != nil {
		t.Error("optional numbers default to nil")
	}
	if !reflect.DeepEqual(s.ModelURLAllowlist, []string{"http://localhost", "http://127.0.0.1"}) ||
		!reflect.DeepEqual(s.AllowedOrigins, []string{"*"}) {
		t.Errorf("list defaults: %q %q", s.ModelURLAllowlist, s.AllowedOrigins)
	}
	if len(s.APIKeys.Reveal()) != 0 || s.LLMMaxOutputTokens.Reveal() != 512 {
		t.Errorf("secret defaults: %v %v", s.APIKeys.Reveal(), s.LLMMaxOutputTokens.Reveal())
	}
	// Go-only settings (plan section 5, Q13/Q14 defaults).
	if s.RequestDeadlineSeconds != 60 || s.QueryPartialLegs || s.TenantQueueWaitSeconds != 10 || s.RegistryReloadSeconds != 5 ||
		s.ModelURLAllowlistPortlessAny || s.ModelURLPortRule() != PortStrict || s.GoRegistryTouchEnabled {
		t.Errorf("Go-only defaults: %v %v %v %v %v", s.RequestDeadlineSeconds, s.QueryPartialLegs, s.TenantQueueWaitSeconds,
			s.RegistryReloadSeconds, s.ModelURLAllowlistPortlessAny)
	}
	var goOnly []string
	for _, f := range Fields() {
		if f.GoOnly {
			goOnly = append(goOnly, f.Name)
		}
	}
	if want := []string{"REQUEST_DEADLINE_SECONDS", "QUERY_PARTIAL_LEGS", "TENANT_QUEUE_WAIT_SECONDS",
		"REGISTRY_RELOAD_SECONDS", "MODEL_URL_ALLOWLIST_PORTLESS_ANY", "GO_REGISTRY_TOUCH_ENABLED",
		"API_KEY_DIGESTS", "API_KEY_DIGEST_TENANTS", "API_KEY_DIGEST_ROLES"}; !reflect.DeepEqual(goOnly, want) {
		t.Errorf("Go-only fields %v, want %v", goOnly, want)
	}
	// The digest form of the API keys: absent means empty, and empty in both
	// forms means no key is configured.
	if !s.APIKeyDigests.IsEmpty() || !s.APIKeyDigestTenants.IsEmpty() || !s.APIKeyDigestRoles.IsEmpty() || s.APIKeysConfigured() {
		t.Error("API key digest defaults are not empty")
	}
}

// TENANT_MAX_CONCURRENCY: Go's limit when the key is ABSENT is 8 (plan 5.3,
// Q13); an explicit value, 0 included, means what it means in Python.
func TestTenantMaxConcurrencyGoDefault(t *testing.T) {
	if s := mustLoad(t, nil); s.TenantMaxConcurrency != 8 {
		t.Errorf("absent: %d, want 8", s.TenantMaxConcurrency)
	}
	if s := mustLoad(t, map[string]string{"TENANT_MAX_CONCURRENCY": "0"}); s.TenantMaxConcurrency != 0 {
		t.Errorf("explicit 0: %d", s.TenantMaxConcurrency)
	}
}

func TestLoadValues(t *testing.T) {
	s := mustLoad(t, map[string]string{
		"QDRANT_URL":               " http://q:6333 ", // a str is not stripped
		"TOP_K":                    " 7 ",
		"QDRANT_SEARCH_HNSW_EF":    "128",
		"ELASTICSEARCH_TIMEOUT":    "12.5",
		"API_KEYS":                 `["k1","k2"]`,
		"API_KEY_TENANTS":          `{"k1":"t1"}`,
		"TENANT_COLLECTIONS":       `{"t1":["a","b"]}`,
		"QDRANT_COLLECTION_ROUTES": `{"c":"http://q2:6343"}`,
		"EMBEDDING_ENDPOINTS":      "http://e1:8000, http://e2:8000",
		"EMBEDDING_QUERY_PREFIX":   `"query: "`,
		"EMBEDDING_INPUT_OVERFLOW": " Refuse ",
		"EMBEDDING_EXTRA_BODY":     `{"modality":"codon"}`,
		"RERANKER_PROVIDER":        " VLLM ",
		"RERANKER_BASE_URL":        "http://localhost:9000",
		"NOT_A_SETTING":            "ignored",
		"CHUNK_SIZE":               "1024", // Phase 0: decoded, not kept
	})
	if s.QdrantURL != " http://q:6333 " || s.TopK != 7 || *s.QdrantSearchHNSWEF != 128 || *s.ElasticsearchTimeout != 12.5 {
		t.Errorf("scalars: %q %d %v %v", s.QdrantURL, s.TopK, *s.QdrantSearchHNSWEF, *s.ElasticsearchTimeout)
	}
	if !reflect.DeepEqual(s.APIKeys.Reveal(), []string{"k1", "k2"}) || s.APIKeyTenants.Reveal()["k1"] != "t1" {
		t.Errorf("secrets: %v %v", s.APIKeys.Reveal(), s.APIKeyTenants.Reveal())
	}
	if !reflect.DeepEqual(s.TenantCollections, map[string][]string{"t1": {"a", "b"}}) ||
		s.QdrantCollectionRoutes["c"] != "http://q2:6343" ||
		!reflect.DeepEqual(s.EmbeddingEndpoints, []string{"http://e1:8000", "http://e2:8000"}) {
		t.Errorf("collections: %v %v %v", s.TenantCollections, s.QdrantCollectionRoutes, s.EmbeddingEndpoints)
	}
	if s.EmbeddingQueryPrefix != "query: " || s.EmbeddingInputOverflow != "refuse" || s.RerankerProvider != "vllm" {
		t.Errorf("decoded: %q %q %q", s.EmbeddingQueryPrefix, s.EmbeddingInputOverflow, s.RerankerProvider)
	}
	if s.EmbeddingExtraBody["modality"] != "codon" {
		t.Errorf("extra body: %v", s.EmbeddingExtraBody)
	}
}

// An optional Bool (`bool | None`, QDRANT_SEARCH_QUANTIZATION_RESCORE) decodes
// like a Bool, blank is unset (nil) under BlankIsUnset, an explicit false
// stays false (not nil), and the value fits a *bool member and prints as
// "" / "true" / "false".
func TestOptionalBool(t *testing.T) {
	f, ok := Lookup("QDRANT_SEARCH_QUANTIZATION_RESCORE")
	if !ok || f.Kind != Bool || !f.Optional || !f.BlankIsUnset || f.Phase != 0 || f.Default != "" {
		t.Fatalf("QDRANT_SEARCH_QUANTIZATION_RESCORE row = %+v", f)
	}
	if a := annotation(f); a != "bool | None" {
		t.Errorf("annotation %q, want %q", a, "bool | None")
	}
	for raw, want := range map[string]any{
		"": nil, " ": nil, "\t": nil,
		"true": true, "1": true, "yes": true, "on": true, "TRUE": true, "y": true,
		"false": false, "0": false, "no": false, "off": false, "Off": false, "n": false,
	} {
		got, err := parseField(f, raw)
		if err != nil || got != want {
			t.Errorf("parseField(%q) = %v, %v; want %v", raw, got, err, want)
		}
	}
	for _, raw := range []string{"maybe", "2", "rescore", " true", "true\n"} {
		if got, err := parseField(f, raw); err == nil {
			t.Errorf("parseField(%q) = %v, want an error", raw, got)
		}
	}
	// Without BlankIsUnset an empty optional Bool is refused, as pydantic
	// refuses "" for `bool | None`.
	strict := f
	strict.BlankIsUnset = false
	if got, err := parseField(strict, ""); err == nil {
		t.Errorf("parseField without BlankIsUnset (\"\") = %v, want an error", got)
	}
	// A *bool member, as a Phase-1 optional Bool would have.
	var holder struct{ B *bool }
	dst := reflect.ValueOf(&holder).Elem().Field(0)
	for _, c := range []struct {
		v    any
		text string
	}{{nil, ""}, {false, "false"}, {true, "true"}} {
		if err := assign(dst, c.v); err != nil {
			t.Fatalf("assign(%v): %v", c.v, err)
		}
		if (c.v == nil) != (holder.B == nil) || (holder.B != nil && *holder.B != c.v) {
			t.Errorf("assign(%v): member %v", c.v, holder.B)
		}
		if got := text(dst); got != c.text {
			t.Errorf("text after assign(%v) = %q, want %q", c.v, got, c.text)
		}
	}
	// Absent: Load leaves it unset and refuses nothing.
	mustLoad(t, nil)
}

func TestLoadCaseInsensitiveNames(t *testing.T) {
	if s := mustLoad(t, map[string]string{"top_k": "9"}); s.TopK != 9 {
		t.Errorf("top_k: %d", s.TopK)
	}
	if s := mustLoad(t, map[string]string{"top_k": "9", "TOP_K": "4"}); s.TopK != 4 {
		t.Errorf("exact name wins: %d", s.TopK)
	}
	if _, probs := Load(map[string]string{"top_k": "9", "Top_K": "4"}); len(probs) != 1 || probs[0].Key != "TOP_K" {
		t.Errorf("two spellings with different values: %v", probs)
	}
}

func TestMergeEnvironmentWins(t *testing.T) {
	file := map[string]string{"TOP_K": "9", "RRF_K": "61", "top_k": "8"}
	got := Merge(file, map[string]string{"Top_K": "7"})
	if !reflect.DeepEqual(got, map[string]string{"Top_K": "7", "RRF_K": "61"}) {
		t.Errorf("Merge = %v", got)
	}
	if s := mustLoad(t, got); s.TopK != 7 || s.RRFK != 61 {
		t.Errorf("merged: %d %d", s.TopK, s.RRFK)
	}
	if env := Environ([]string{"A=b=c", "EMPTY=", "noeq"}); !reflect.DeepEqual(env, map[string]string{"A": "b=c", "EMPTY": ""}) {
		t.Errorf("Environ = %v", env)
	}
}

func TestProblemsHideSecretValues(t *testing.T) {
	const sekrit = "sk-live-0123456789"
	for _, env := range []map[string]string{
		{"API_KEYS": `["` + sekrit + `"`},
		{"API_KEY_TENANTS": `{"` + sekrit + `":1}`},
		{"LLM_MAX_OUTPUT_TOKENS": sekrit},
	} {
		_, probs := Load(env)
		if len(probs) == 0 {
			t.Fatalf("Load(%v): want a problem", env)
		}
		for _, p := range probs {
			if strings.Contains(p.Error(), sekrit) {
				t.Errorf("problem leaks the secret: %v", p)
			}
		}
	}
	// A public value is quoted, so the operator sees what was wrong.
	if _, probs := Load(map[string]string{"TOP_K": "seven"}); len(probs) != 1 || !strings.Contains(probs[0].Error(), `"seven"`) {
		t.Errorf("public problem: %v", probs)
	}
}

// badValue is one row of the symmetric-refusal table (plan 3.2): a tenant
// environment and whether Python's Settings() accepts it. Load must agree;
// TestBadValuesAgreeWithPython re-runs every row against Python.
type badValue struct {
	env    map[string]string
	accept bool
}

var symmetricTable = []badValue{
	{map[string]string{}, true},
	{map[string]string{"TOP_K": " 5"}, true},
	{map[string]string{"TOP_K": "5.0"}, true},
	{map[string]string{"TOP_K": "1_000"}, true},
	{map[string]string{"top_k": "7"}, true},
	{map[string]string{"RERANK_GLOSSARY_TIMEOUT": "in_f"}, true},
	{map[string]string{"RERANK_GLOSSARY_TIMEOUT": "1e_3"}, true},
	{map[string]string{"RERANK_GLOSSARY_TIMEOUT": "nan"}, true},
	{map[string]string{"ADMIN_SUBJECTS": `["a"," b ",""]`}, true},
	{map[string]string{"ADMIN_SUBJECTS": "null"}, true},
	{map[string]string{"API_KEYS": "null"}, true},
	{map[string]string{"QDRANT_SEARCH_HNSW_EF": " "}, true},
	{map[string]string{"QDRANT_VECTOR_DATATYPE": " FLOAT32 "}, true},
	{map[string]string{"DUPLICATE_POLICY": " ALLOW "}, true},
	{map[string]string{"EMBEDDING_QUERY_PREFIX": `"query: "`}, true},
	{map[string]string{"EMBEDDING_EXTRA_BODY": ` {"a":1} `}, true},
	{map[string]string{"NOT_A_SETTING_XYZ": "1", "REQUEST_DEADLINE_SECONDS": "60", "PORT": "8000"}, true},
	{map[string]string{"RERANKER_PROVIDER": "vllm", "RERANKER_BASE_URL": "http://localhost:9000"}, true},
	{map[string]string{"QDRANT_COLLECTION_EXPLICIT": "pinned"}, true},
	{map[string]string{"QDRANT_SEARCH_QUANTIZATION_RESCORE": ""}, true},
	{map[string]string{"QDRANT_SEARCH_QUANTIZATION_RESCORE": " "}, true},
	{map[string]string{"QDRANT_SEARCH_QUANTIZATION_RESCORE": "true"}, true},
	{map[string]string{"QDRANT_SEARCH_QUANTIZATION_RESCORE": "0"}, true},
	{map[string]string{"QDRANT_SEARCH_QUANTIZATION_RESCORE": "Off"}, true},
	{map[string]string{"QDRANT_SEARCH_QUANTIZATION_OVERSAMPLING": ""}, true},
	{map[string]string{"QDRANT_SEARCH_QUANTIZATION_OVERSAMPLING": " "}, true},
	{map[string]string{"QDRANT_SEARCH_QUANTIZATION_OVERSAMPLING": "1"}, true},
	{map[string]string{"QDRANT_SEARCH_QUANTIZATION_OVERSAMPLING": "64.5"}, true},
	{map[string]string{"QDRANT_SEARCH_QUANTIZATION_OVERSAMPLING": "256"}, true},

	{map[string]string{"RERANK_ENABLED": " true"}, false},
	{map[string]string{"RERANK_ENABLED": ""}, false},
	{map[string]string{"RERANK_ENABLED": "enabled"}, false},
	{map[string]string{"KG_EXTRACTION_ENABLED": "maybe"}, false}, // Phase 0, still refused
	{map[string]string{"TOP_K": ""}, false},
	{map[string]string{"TOP_K": "5.5"}, false},
	{map[string]string{"TOP_K": "1e3"}, false},
	{map[string]string{"TOP_K": "0x10"}, false},
	{map[string]string{"CHUNK_SIZE": "big"}, false}, // Phase 0
	{map[string]string{"RERANK_GLOSSARY_TIMEOUT": "0x1p4"}, false},
	{map[string]string{"RERANK_GLOSSARY_TIMEOUT": "_1.5"}, false},
	{map[string]string{"RERANKER_BREAKER_COOLDOWN": "inf"}, false},
	{map[string]string{"RERANKER_STRICT_MAX_WAIT": "1e400"}, false},
	{map[string]string{"RERANKER_BREAKER_THRESHOLD": "-1"}, false},
	{map[string]string{"RERANKER_TIMEOUT": "0"}, false},
	{map[string]string{"LLM_MAX_OUTPUT_TOKENS": "0"}, false},
	{map[string]string{"LLM_MAX_OUTPUT_TOKENS": "100001"}, false},
	{map[string]string{"EMBEDDING_MAX_INPUT_CHARS": "-1"}, false},
	{map[string]string{"QDRANT_SEARCH_HNSW_EF": "0"}, false},
	{map[string]string{"QDRANT_SEARCH_HNSW_EF": "4097"}, false},
	{map[string]string{"QDRANT_UPSERT_MAX_BYTES": "0"}, false}, // Phase 0
	{map[string]string{"ELASTICSEARCH_TIMEOUT": ""}, false},
	{map[string]string{"CHUNK_MAX_TOKENS": ""}, false},
	{map[string]string{"QDRANT_SEARCH_QUANTIZATION_RESCORE": "maybe"}, false}, // Phase 0, still refused
	{map[string]string{"QDRANT_SEARCH_QUANTIZATION_RESCORE": "2"}, false},
	{map[string]string{"QDRANT_SEARCH_QUANTIZATION_OVERSAMPLING": "0.5"}, false},
	{map[string]string{"QDRANT_SEARCH_QUANTIZATION_OVERSAMPLING": "256.5"}, false},
	{map[string]string{"QDRANT_SEARCH_QUANTIZATION_OVERSAMPLING": "nan"}, false},
	{map[string]string{"QDRANT_SEARCH_QUANTIZATION_OVERSAMPLING": "inf"}, false},
	{map[string]string{"QDRANT_SEARCH_QUANTIZATION_OVERSAMPLING": "x"}, false},
	{map[string]string{"API_KEYS": ""}, false},
	{map[string]string{"API_KEYS": "a,b"}, false},
	{map[string]string{"API_KEYS": "[1]"}, false},
	{map[string]string{"API_KEY_TENANTS": `{"k":1}`}, false},
	{map[string]string{"TENANT_COLLECTIONS": `{"t":"a"}`}, false},
	{map[string]string{"ALLOWED_ORIGINS": "*"}, false},
	{map[string]string{"QDRANT_COLLECTION_ROUTES": ""}, false},
	{map[string]string{"ES_COLLECTION_ROUTES": `{"c":"http://e" `}, false},
	{map[string]string{"ADMIN_SUBJECTS": "[1]"}, false},
	{map[string]string{"MODEL_URL_ALLOWLIST": "["}, false},
	{map[string]string{"QDRANT_VECTOR_DATATYPE": "float64"}, false},
	{map[string]string{"QDRANT_VECTOR_DATATYPE": ""}, false},
	{map[string]string{"CHUNK_METHOD": "Fixed"}, false},
	{map[string]string{"DUPLICATE_POLICY": "maybe"}, false},
	{map[string]string{"RERANKER_PROVIDER": "x"}, false},
	{map[string]string{"RERANKER_FALLBACK": "x"}, false},
	{map[string]string{"EMBEDDING_INPUT_OVERFLOW": ""}, false},
	{map[string]string{"RERANKER_PROVIDER": "vllm"}, false},
	{map[string]string{"RERANKER_PROVIDER": "vllm", "RERANKER_BASE_URL": "http://localhost:9000", "RERANKER_MODEL": " "}, false},
	{map[string]string{"RERANKER_PROVIDER": "vllm", "RERANKER_BASE_URL": "http://evil.example:9000"}, false},
	{map[string]string{"EMBEDDING_EXTRA_BODY": `{"model":"x"}`}, false},
	{map[string]string{"EMBEDDING_EXTRA_BODY": `{"api_key":"x"}`}, false},
	{map[string]string{"EMBEDDING_QUERY_EXTRA_BODY": `[]`}, false},
	{map[string]string{"EMBEDDING_INPUT_NORMALIZE": "bogus"}, false},
	{map[string]string{"EMBEDDING_QUERY_PREFIX": `"\u0000"`}, false},
	{map[string]string{"QDRANT_COLLECTION_EXPLICIT": "pinned", "EMBEDDING_QUERY_PREFIX": "q: "}, false},
	{map[string]string{"QDRANT_COLLECTION_EXPLICIT": "pinned", "EMBEDDING_QUERY_EXTRA_BODY": `{"a":1}`}, false},
}

func TestSymmetricRefusal(t *testing.T) {
	for _, c := range symmetricTable {
		_, probs := Load(c.env)
		if got := len(probs) == 0; got != c.accept {
			t.Errorf("Load(%v): accepted=%v, want %v (Python's verdict); problems %v", c.env, got, c.accept, probs)
		}
	}
}

// pythonVerdicts runs Settings() on each environment (and optional .env
// file content) in a clean process and returns whether each was accepted.
const pythonVerdicts = `
import json, os, sys, tempfile
sys.path.insert(0, sys.argv[1])
from ragstack.config import Settings
out = []
for case in json.load(sys.stdin):
    os.environ.clear()
    os.environ.update({"PATH": "/usr/bin:/bin"})
    os.environ.update(case["env"])
    kw = {"_env_file": None}
    if case.get("envfile") is not None:
        f = tempfile.NamedTemporaryFile("w", suffix=".env", delete=False)
        f.write(case["envfile"])
        f.close()
        kw["_env_file"] = f.name
    try:
        Settings(**kw)
        out.append(True)
    except Exception:
        out.append(False)
json.dump(out, sys.stdout)
`

type pyCase struct {
	Env     map[string]string `json:"env"`
	EnvFile *string           `json:"envfile,omitempty"`
}

func runPython(t *testing.T, cases []pyCase) []bool {
	t.Helper()
	bin, pyPath := pythonWithSettings(t)
	if bin == "" {
		t.Skip("no interpreter that can import pydantic_settings and ragstack.config (tried /rag/envs/ragstack/bin/python, python3)")
	}
	in, _ := json.Marshal(cases)
	var stdout, stderr bytes.Buffer
	cmd := exec.Command(bin, "-I", "-c", pythonVerdicts, pyPath)
	cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + t.TempDir()}
	cmd.Dir = t.TempDir() // no stray .env is read
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(in), &stdout, &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("python: %v: %s", err, stderr.String())
	}
	var got []bool
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil || len(got) != len(cases) {
		t.Fatalf("python output %q: %v", stdout.String(), err)
	}
	return got
}

// TestBadValuesAgreeWithPython runs the symmetric-refusal table through
// Python's Settings() itself (plan 3.2: "in CI Settings()").
func TestBadValuesAgreeWithPython(t *testing.T) {
	cases := make([]pyCase, len(symmetricTable))
	for i, c := range symmetricTable {
		cases[i] = pyCase{Env: c.env}
	}
	for i, ok := range runPython(t, cases) {
		if ok != symmetricTable[i].accept {
			t.Errorf("Python Settings(%v): accepted=%v, the table says %v", symmetricTable[i].env, ok, symmetricTable[i].accept)
		}
	}
}

// TestQ4UnknownKeysInPython pins the answer to plan question Q4 against the
// real config.py: an unknown key is ignored in the process environment but
// refused (extra_forbidden) in a .env file pydantic-settings reads itself.
func TestQ4UnknownKeysInPython(t *testing.T) {
	file := func(s string) *string { return &s }
	cases := []pyCase{
		{Env: map[string]string{"REQUEST_DEADLINE_SECONDS": "60"}},
		{Env: map[string]string{}, EnvFile: file("REQUEST_DEADLINE_SECONDS=60\n")},
		{Env: map[string]string{}, EnvFile: file("request_deadline_seconds=60\n")},
		{Env: map[string]string{}, EnvFile: file("PORT=8000\n")},
		{Env: map[string]string{}, EnvFile: file("TOP_K=3\n")},
	}
	want := []bool{true, false, false, false, true}
	got := runPython(t, cases)
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Python verdicts %v, want %v (environment: ignore; .env file: extra_forbidden)", got, want)
	}
}

// The digest form of the API keys is decoded like the plaintext form, is
// Secret class (never printed), and either form makes the tenant keyed.
func TestLoadAPIKeyDigests(t *testing.T) {
	d := "sha256:" + strings.Repeat("ab", 32)
	s, probs := Load(map[string]string{
		"API_KEY_DIGESTS":        `["` + d + `"]`,
		"API_KEY_DIGEST_TENANTS": `{"` + d + `":"svc-a"}`,
		"API_KEY_DIGEST_ROLES":   `{"` + d + `":"user"}`,
	})
	if len(probs) != 0 {
		t.Fatalf("problems: %v", probs)
	}
	if got := s.APIKeyDigests.Reveal(); len(got) != 1 || got[0] != d ||
		s.APIKeyDigestTenants.Reveal()[d] != "svc-a" || s.APIKeyDigestRoles.Reveal()[d] != "user" {
		t.Fatal("digest settings were not loaded")
	}
	if !s.APIKeysConfigured() || !s.APIKeys.IsEmpty() {
		t.Error("digests alone must count as configured keys")
	}
	text := s.String() + fmt.Sprintf("%v %+v %#v", s, s.APIKeyDigests, s.APIKeyDigestTenants)
	if b, err := json.Marshal(s); err != nil {
		t.Fatal(err)
	} else {
		text += string(b)
	}
	if strings.Contains(text, strings.Repeat("ab", 8)) {
		t.Error("a digest is printed by a formatter")
	}
	found := false
	for _, v := range s.CredentialValues() {
		found = found || v == d
	}
	if !found {
		t.Error("a configured digest is not among CredentialValues")
	}
	for _, f := range []string{"API_KEY_DIGESTS", "API_KEY_DIGEST_TENANTS", "API_KEY_DIGEST_ROLES"} {
		if fd, ok := Lookup(f); !ok || fd.Class != Secret || !fd.GoOnly || fd.Phase != 1 {
			t.Errorf("%s: %+v", f, fd)
		}
	}
	for _, bad := range []map[string]string{
		{"API_KEY_DIGESTS": d},
		{"API_KEY_DIGESTS": `[1]`},
		{"API_KEY_DIGEST_TENANTS": `["` + d + `"]`},
		{"API_KEY_DIGEST_ROLES": `{"` + d + `":1}`},
	} {
		_, probs := Load(bad)
		if len(probs) == 0 {
			t.Errorf("%v was accepted", bad)
		}
		for _, p := range probs {
			if strings.Contains(p.Error(), strings.Repeat("ab", 8)) {
				t.Errorf("a problem prints a digest: %s", p.Error())
			}
		}
	}
}
