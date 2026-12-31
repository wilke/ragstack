package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ragstack/ragstack/internal/tenantapi/httpapi"
)

// GET /v1/health/deep probes the live generator (health_deep._llm), which
// is the persisted `llm` assignment's entry when the model registry has
// one, not LLM_ENDPOINT; a refused assignment (written while the server
// runs) is reported down with a fixed text that names neither the entry
// nor its URL.
func TestDeepHealthProbesTheAssignedLLM(t *testing.T) {
	var hits atomic.Int64
	assigned := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/assigned/v1/models" {
			hits.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	t.Cleanup(assigned.Close)

	path := filepath.Join(t.TempDir(), "models.json")
	write := func(m map[string]any) {
		b, _ := json.Marshal(m)
		if err := os.WriteFile(path, b, 0o600); err != nil {
			t.Fatal(err)
		}
		future := time.Now().Add(time.Duration(hits.Load()+1) * time.Minute)
		if err := os.Chtimes(path, future, future); err != nil {
			t.Fatal(err)
		}
	}
	entries := []any{
		map[string]any{"id": "llm-a", "task": "llm", "provider": "openai", "model": "fake-a",
			"base_urls": []any{assigned.URL + "/assigned"}},
		map[string]any{"id": "llm-blocked", "task": "llm", "provider": "openai", "model": "fake-b",
			"base_urls": []any{"http://blocked.invalid:18081"}},
	}
	write(map[string]any{"models": entries, "assignments": map[string]any{"llm": "llm-a"}})

	g := loadAdminGolden(t)
	var allow []string
	_ = json.Unmarshal([]byte(g.Configs["full"]["MODEL_URL_ALLOWLIST"]), &allow)
	allow = append(allow, assigned.URL)
	allowJSON, _ := json.Marshal(allow)
	a := newAdminApp(t, g, "full", map[string]string{"MODELS_REGISTRY_FILE": path, "MODEL_URL_ALLOWLIST": string(allowJSON)})

	llmCheck := func() map[string]any {
		t.Helper()
		rec := a.get("/v1/health/deep", "admin")
		var body struct{ Checks []map[string]any }
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &body) != nil {
			t.Fatalf("%d %s", rec.Code, rec.Body.String())
		}
		for _, c := range body.Checks {
			if c["name"] == "llm" {
				return c
			}
		}
		t.Fatalf("no llm check: %s", rec.Body.String())
		return nil
	}
	c := llmCheck()
	if hits.Load() != 1 || c["state"] != "ok" || !strings.Contains(c["detail"].(string), "/assigned/v1/models") {
		t.Errorf("assigned llm: %d probes, check %v", hits.Load(), c)
	}

	write(map[string]any{"models": entries, "assignments": map[string]any{"llm": "llm-blocked"}})
	c = llmCheck()
	if c["state"] != "down" || c["ok"] != false || c["detail"] != httpapi.DetailLLMAssignmentRefused {
		t.Errorf("refused assignment: %v", c)
	}
}
