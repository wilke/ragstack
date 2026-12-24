package settings

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"testing"
)

// TestSecretsNeverFormatted: no way of printing a Settings — or a struct
// holding one, exported or not — shows a Secret-class value.
func TestSecretsNeverFormatted(t *testing.T) {
	const sk = "s3cr3t-value"
	env := map[string]string{
		"QDRANT_API_KEY": sk, "ELASTICSEARCH_API_KEY": sk, "OPENAI_API_KEY": sk, "RERANKER_API_KEY": sk,
		"NEO4J_PASSWORD": sk, "POSTGRES_DSN": "postgresql://u:" + sk + "@h/db",
		"COLLECTION_STORE_DSN": sk, "USER_STORE_DSN": sk,
		"API_KEYS": `["` + sk + `"]`, "API_KEY_TENANTS": `{"` + sk + `":"t"}`, "API_KEY_ROLES": `{"` + sk + `":"admin"}`,
		"QDRANT_URL": "http://q:6333",
	}
	s := mustLoad(t, env)
	if s.QdrantAPIKey.Reveal() != sk || s.APIKeys.Reveal()[0] != sk {
		t.Fatal("Reveal must return the value")
	}
	type holder struct {
		Exported   Settings
		unexported Settings
		ptr        *Settings
	}
	h := holder{Exported: *s, unexported: *s, ptr: s}
	var outputs []string
	for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%d"} {
		outputs = append(outputs, fmt.Sprintf(verb, *s), fmt.Sprintf(verb, s), fmt.Sprintf(verb, h), fmt.Sprintf(verb, &h))
	}
	outputs = append(outputs, s.String(), fmt.Sprint(s.APIKeyTenants), fmt.Sprintf("%#v", s.QdrantAPIKey))
	j, err := json.Marshal(h)
	if err != nil {
		t.Fatal(err)
	}
	outputs = append(outputs, string(j))
	var logbuf bytes.Buffer
	for _, hd := range []slog.Handler{slog.NewTextHandler(&logbuf, nil), slog.NewJSONHandler(&logbuf, nil)} {
		slog.New(hd).Info("settings", "s", s, "key", s.QdrantAPIKey, "keys", s.APIKeys)
	}
	outputs = append(outputs, logbuf.String())
	for _, out := range outputs {
		if strings.Contains(out, sk) || strings.Contains(out, fmt.Sprintf("%x", sk)) {
			i := strings.Index(out, sk)
			t.Errorf("secret printed: ...%s...", out[max(0, i-200):min(len(out), i+50)])
		}
	}
	r := s.Redacted()
	if r["QDRANT_API_KEY"] != Redacted || r["API_KEYS"] != Redacted || r["QDRANT_URL"] != "http://q:6333" {
		t.Errorf("Redacted view: %q %q %q", r["QDRANT_API_KEY"], r["API_KEYS"], r["QDRANT_URL"])
	}
	if !strings.Contains(s.String(), `QDRANT_URL="http://q:6333"`) || !strings.Contains(logbuf.String(), "http://q:6333") {
		t.Error("public values are printed")
	}
}

func TestRedactedEmptySecretStaysEmpty(t *testing.T) {
	r := mustLoad(t, nil).Redacted()
	if r["QDRANT_API_KEY"] != "" || r["API_KEYS"] != "" {
		t.Errorf("an unset secret shows as empty: %q %q", r["QDRANT_API_KEY"], r["API_KEYS"])
	}
	// LLM_MAX_OUTPUT_TOKENS is Secret by the ctl's TOKEN pattern; its default is set.
	if r["LLM_MAX_OUTPUT_TOKENS"] != Redacted {
		t.Errorf("LLM_MAX_OUTPUT_TOKENS: %q", r["LLM_MAX_OUTPUT_TOKENS"])
	}
	if r["QDRANT_SEARCH_HNSW_EF"] != "" || r["TOP_K"] != "5" || r["ALLOWED_ORIGINS"] != `["*"]` {
		t.Errorf("textual view: %q %q %q", r["QDRANT_SEARCH_HNSW_EF"], r["TOP_K"], r["ALLOWED_ORIGINS"])
	}
	var zero Hidden[string]
	if zero.String() != "" || zero.Reveal() != "" || !zero.IsEmpty() {
		t.Error("zero Hidden")
	}
}
