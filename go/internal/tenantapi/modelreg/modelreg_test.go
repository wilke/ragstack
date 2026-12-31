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

// The reserved chat-body fields are matched in any letter case; sampling
// knobs stay allowed.
func TestCheckParamsReservedAnyCase(t *testing.T) {
	for _, k := range []string{"MODEL", "Model", " model ", "Messages", "STREAM", "Stream", "stream_options",
		"Stream_Options", "tools", "Tools", "tool_choice", "functions", "function_call", "n", "N", "user", "USER"} {
		if CheckParams(map[string]any{k: 1}) == "" {
			t.Errorf("%q accepted", k)
		}
	}
	for _, k := range []string{"API_KEY", "Authorization", "X-API-KEY", "AccessToken", "db_PASSWORD"} {
		if CheckParams(map[string]any{"a": map[string]any{k: "x"}}) == "" {
			t.Errorf("credential-like %q accepted", k)
		}
	}
	ok := map[string]any{"temperature": 0.3, "max_tokens": 64, "top_p": 0.9, "top_k": 5, "seed": 1, "stop": []any{"x"},
		"logprobs": true, "presence_penalty": 0.1, "frequency_penalty": 0.1, "response_format": map[string]any{"type": "json_object"},
		"chat_template_kwargs": map[string]any{"enable_thinking": false}, "min_tokens": 1}
	if why := CheckParams(ok); why != "" {
		t.Errorf("sampling params refused: %s", why)
	}
}

// A registry read logs a refused entry by its name, never its URLs.
func TestRefusedEntryLogNamesNoURL(t *testing.T) {
	var buf strings.Builder
	dir := t.TempDir()
	path := filepath.Join(dir, "models.json")
	if err := os.WriteFile(path, []byte(`{"models":[{"id":"far","task":"llm","base_urls":["http://u:PW@far.example:9/pfx-secret"]}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	Open(Config{Path: path, Gate: func(string) bool { return false }, Logger: slog.New(slog.NewTextHandler(&buf, nil))})
	if !strings.Contains(buf.String(), "model=far") || strings.Contains(buf.String(), "far.example") || strings.Contains(buf.String(), "pfx-secret") {
		t.Errorf("log: %s", buf.String())
	}
}

// A reranker entry with one refused base URL is not listed.
func TestListingGatesEveryRerankerURL(t *testing.T) {
	reg, err := Parse([]byte(`{"models":[
 {"id":"rr-ok","task":"reranker","provider":"sidecar","base_urls":["http://rr.invalid:1"],"model":"m"},
 {"id":"rr-mixed","task":"reranker","provider":"sidecar","base_urls":["http://rr.invalid:1","http://other.invalid:1"],"model":"m"}]}`),
		func(u string) bool { return u == "http://rr.invalid:1" })
	if err != nil {
		t.Fatal(err)
	}
	av := reg.Available()
	if len(av) != 1 || av[0].ID != "rr-ok" {
		t.Errorf("listing %+v", av)
	}
	if _, err := reg.Resolve(TaskReranker, "rr-mixed"); err == nil {
		t.Error("rr-mixed resolves")
	}
}
