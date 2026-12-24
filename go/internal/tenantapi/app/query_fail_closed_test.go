package app

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

// writeModels replaces the running app's model registry file (a new mtime,
// so the reader re-reads it).
func writeModels(t *testing.T, a *queryApp, mutate func(m map[string]any)) {
	t.Helper()
	g := loadQueryGolden(t)
	var m map[string]any
	if err := json.Unmarshal(g.Profiles["llm"].Models, &m); err != nil {
		t.Fatal(err)
	}
	mutate(m)
	b, _ := json.Marshal(m)
	path := a.st.ModelsRegistryFile
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Minute)
	if err := os.Chtimes(path, future, future); err != nil {
		t.Fatal(err)
	}
}

// The persisted llm assignment names an entry the gate refuses (written
// while the server runs; at start the server refuses to boot, see
// generate.TestRefusedAssignmentRefusesToStart): every request that needs
// the server's LLM is answered like that entry named as an override (400),
// and nothing is sent — no fallback to LLM_ENDPOINT.
func TestRefusedAssignmentFailsClosed(t *testing.T) {
	g := loadQueryGolden(t)
	a := newQueryApp(t, g, "llm", nil)
	writeModels(t, a, func(m map[string]any) { m["assignments"] = map[string]any{"llm": "llm-blocked"} })
	const detail = `{"detail":"model 'llm-blocked': its endpoint is not permitted by model_url_allowlist"}`
	const q = `"query":"spike protein receptor","collection":"pub","top_k":2,"rewrite_strategies":["hyde"]`
	for name, c := range map[string]struct{ path, body string }{
		"assigned-refused/None":             {"/v1/query", "{" + q + "}"},
		"assigned-refused/llm-alt":          {"/v1/query", "{" + q + `,"llm":"llm-alt"}`},
		"assigned-refused/retrieve/None":    {"/v1/retrieve", "{" + q + "}"},
		"assigned-refused/retrieve/llm-alt": {"/v1/retrieve", "{" + q + `,"llm":"llm-alt"}`},
		"assigned-refused/retrieve/blocked": {"/v1/retrieve", "{" + q + `,"llm":"llm-blocked"}`},
		"assigned-refused/untemplated":      {"/v1/query", `{"query":"spike protein receptor","collection":"pub"}`},
		"assigned-refused/templated":        {"/v1/query", `{"query":"spike protein receptor","collection":"pub","template":"nested","template_vars":{"c":"1"}}`},
	} {
		n0 := a.llm.count()
		rec := a.do("POST", c.path, "alice", "application/json", strings.NewReader(c.body))
		if rec.Code != 400 || normalise(t, rec.Body.Bytes()) != normalise(t, []byte(detail)) {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body.String())
		}
		if a.llm.count() != n0 {
			t.Errorf("%s: %d chat requests sent", name, a.llm.count()-n0)
		}
	}
	// Needing no server LLM: served.
	for name, body := range map[string]string{
		"override-generation":  `{"query":"spike protein receptor","collection":"pub","llm":"llm-alt"}`,
		"retrieve-passthrough": `{"query":"spike protein receptor","collection":"pub"}`,
	} {
		path := "/v1/query"
		if strings.HasPrefix(name, "retrieve") {
			path = "/v1/retrieve"
		}
		if rec := a.do("POST", path, "alice", "application/json", strings.NewReader(body)); rec.Code != 200 {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body.String())
		}
	}
}

// A reranker entry with [allowed, refused] base URLs is neither listed nor
// usable as an override.
func TestRerankerEntryNeedsEveryURLAllowed(t *testing.T) {
	g := loadQueryGolden(t)
	a := newQueryApp(t, g, "llm", nil)
	writeModels(t, a, func(m map[string]any) {
		m["models"] = append(m["models"].([]any), map[string]any{"id": "rr-mixed", "task": "reranker",
			"provider": "sidecar", "model": "rr", "base_urls": []any{"http://rr.invalid:18090", "http://other.invalid:18081"}})
	})
	rec := a.do("GET", "/v1/models/available", "alice", "", nil)
	if rec.Code != 200 || strings.Contains(rec.Body.String(), "rr-mixed") || !strings.Contains(rec.Body.String(), "rr-side") {
		t.Errorf("listing: %s", rec.Body.String())
	}
	rec = a.do("POST", "/v1/query", "alice", "application/json",
		strings.NewReader(`{"query":"spike protein receptor","collection":"pub","reranker":"rr-mixed"}`))
	if rec.Code != 400 || !strings.Contains(rec.Body.String(), "model 'rr-mixed': its endpoint is not permitted by model_url_allowlist") {
		t.Errorf("override: %d %s", rec.Code, rec.Body.String())
	}
}

// A template value with an unpaired surrogate escape is never sent: the
// fallback answer and a generation entry, as the reference answers; a
// paired escape is an ordinary value.
func TestUnencodableTemplateValueIsNotSent(t *testing.T) {
	g := loadQueryGolden(t)
	a := newQueryApp(t, g, "llm", nil)
	const q = `{"query":"spike protein receptor","collection":"pub","template":"nested","template_vars":{"c":%s}}`
	for _, who := range []string{"alice", "carol"} {
		for _, v := range []string{`"\ud800"`, `"x\udc00y"`, `"\ud800A"`} {
			n0 := a.llm.count()
			rec := a.do("POST", "/v1/query", who, "application/json", strings.NewReader(strings.Replace(q, "%s", v, 1)))
			var out struct {
				Answer   string `json:"answer"`
				Template *string
				Degraded []struct{ Component, Reason string }
			}
			_ = json.Unmarshal(rec.Body.Bytes(), &out)
			if rec.Code != 200 || !strings.HasPrefix(out.Answer, "[answer generation failed]") || out.Template != nil ||
				len(out.Degraded) != 1 || out.Degraded[0].Component != "generation" ||
				out.Degraded[0].Reason != "UnicodeEncodeError: a template value is not valid UTF-8" {
				t.Errorf("%s %s: %d %s", who, v, rec.Code, rec.Body.String())
			}
			if a.llm.count() != n0 {
				t.Errorf("%s %s: sent", who, v)
			}
		}
		n0 := a.llm.count()
		rec := a.do("POST", "/v1/query", who, "application/json", strings.NewReader(strings.Replace(q, "%s", `"🧬"`, 1)))
		if rec.Code != 200 || strings.Contains(rec.Body.String(), "degraded") || a.llm.count() != n0+1 {
			t.Errorf("%s paired: %d %s", who, rec.Code, rec.Body.String())
		}
	}
}
