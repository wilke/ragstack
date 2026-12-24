package modelreg

import (
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const allowed = "http://llm.invalid:18080"

func gate(u string) bool { return strings.HasPrefix(u, allowed) }

const file = `{"models":[
 {"id":"ok","task":"llm","base_urls":["http://llm.invalid:18080"],"model":"m"},
 {"id":"blocked","task":"llm","base_urls":["http://llm.invalid:18080","http://other.invalid:1"],"model":"m"},
 {"id":"nourl","task":"llm","model":"m"},
 {"id":"cred","task":"llm","base_urls":["http://llm.invalid:18080"],"params":{"extra":{"Authorization":"x"}}},
 {"id":"stream","task":"llm","base_urls":["http://llm.invalid:18080"],"params":{"stream":true}},
 {"id":"rr","task":"reranker","provider":"sidecar","base_urls":["http://llm.invalid:18080"]},
 {"id":"emb","task":"embedding","base_urls":["http://llm.invalid:18080"],"dim":4}
],"assignments":{"llm":"ok"}}`

func TestParseGateAndListing(t *testing.T) {
	reg, err := Parse([]byte(file), gate)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, m := range reg.Available() {
		ids = append(ids, m.ID)
	}
	if strings.Join(ids, ",") != "ok,rr" {
		t.Errorf("listed %v", ids)
	}
	for id, want := range map[string]int{"blocked": 400, "cred": 400, "stream": 400, "nope": 404, "emb": 400} {
		_, err := reg.Resolve(TaskLLM, id)
		var re *RequestError
		if !errors.As(err, &re) || re.Status != want {
			t.Errorf("%s: %v, want %d", id, err, want)
		}
		if re != nil && strings.Contains(re.Detail, "other.invalid") {
			t.Errorf("%s: the detail names a URL: %s", id, re.Detail)
		}
	}
	if _, err := reg.Resolve(TaskLLM, "nourl"); !errors.Is(err, ErrNoBaseURL) {
		t.Errorf("nourl: %v", err)
	}
	if e, err := reg.Resolve(TaskLLM, "ok"); err != nil || e.BaseURLs[0] != allowed {
		t.Errorf("ok: %v %v", e, err)
	}
	if reg.Assignments["llm"] != "ok" {
		t.Errorf("assignments %v", reg.Assignments)
	}
	// nil gate: nothing is usable.
	reg, _ = Parse([]byte(file), nil)
	if len(reg.Available()) != 0 {
		t.Errorf("nil gate lists %v", reg.Available())
	}
	for _, bad := range []string{`[]`, `{"models":{}}`, `{"models":[{"task":"llm"}]}`, `{"models":[{"id":"x","task":"llm","base_urls":"u"}]}`,
		`{"assignments":[]}`} {
		if _, err := Parse([]byte(bad), gate); err == nil {
			t.Errorf("%s parsed", bad)
		}
	}
}

func TestReaderStaleThenEmpty(t *testing.T) {
	p := filepath.Join(t.TempDir(), "models.json")
	now := time.Unix(1000, 0)
	r := Open(Config{Path: p, Gate: gate, StaleAfter: 30 * time.Second, Now: func() time.Time { return now },
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if len(r.Current().Entries()) != 0 {
		t.Fatal("a missing file is not empty")
	}
	if err := os.WriteFile(p, []byte(file), 0o600); err != nil {
		t.Fatal(err)
	}
	if len(r.Current().Entries()) != 7 {
		t.Fatal("file not read")
	}
	// A torn write: the last good read, within the bound.
	if err := os.WriteFile(p, []byte(file[:40]), 0o600); err != nil {
		t.Fatal(err)
	}
	if len(r.Current().Entries()) != 7 {
		t.Error("the last good read was not served")
	}
	now = now.Add(31 * time.Second)
	if len(r.Current().Entries()) != 0 {
		t.Error("a stale read served past the bound")
	}
	if err := os.WriteFile(p, []byte(file), 0o600); err != nil {
		t.Fatal(err)
	}
	if len(r.Current().Entries()) != 7 {
		t.Error("did not recover")
	}
	_ = os.Remove(p)
	if len(r.Current().Entries()) != 0 {
		t.Error("a removed file is not empty")
	}
}

func TestCheckParams(t *testing.T) {
	for _, p := range []map[string]any{{"model": "x"}, {"messages": []any{}}, {"api_key": "x"}, {"a": map[string]any{"token": "x"}},
		{"headers": map[string]any{"X-Api-Key": "x"}}} {
		if CheckParams(p) == "" {
			t.Errorf("%v accepted", p)
		}
	}
	if CheckParams(map[string]any{"temperature": 0.1, "chat_template_kwargs": map[string]any{"enable_thinking": false}}) != "" {
		t.Error("plain params refused")
	}
}
