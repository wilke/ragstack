package rerank

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/ragstack/ragstack/internal/settings"
)

type rerankGolden struct {
	Cases          []map[string]any `json:"cases"`
	ModelsFile     map[string]any   `json:"models_file"`
	Truncation     []map[string]any `json:"truncation"`
	Breaker        []map[string]any `json:"breaker"`
	Allowlist      []map[string]any `json:"allowlist"`
	StrictMessages []map[string]any `json:"strict_messages"`
	Reasons        []map[string]any `json:"reasons"`
}

func readGolden(t *testing.T, path string) rerankGolden {
	var g rerankGolden
	loadJSON(t, path, &g)
	if len(g.Cases) == 0 {
		t.Fatalf("%s: empty golden", path)
	}
	return g
}

// candidates is the generator's chunks(n): glossary on even indices.
func candidates(n int) []Candidate {
	out := make([]Candidate, n)
	for i := range out {
		out[i] = Candidate{Content: fmt.Sprintf("doc %d text é\"\\", i)}
		if i%2 == 0 {
			out[i].SymbolGlossary = fmt.Sprintf("g%d: sym", i)
		}
	}
	return out
}

func num(v any) float64 {
	f, _ := strconv.ParseFloat(string(v.(json.Number)), 64)
	return f
}

type sleepRec struct {
	mu sync.Mutex
	d  []float64
}

func (s *sleepRec) sleep(_ context.Context, d time.Duration) error {
	s.mu.Lock()
	s.d = append(s.d, d.Seconds())
	s.mu.Unlock()
	return nil
}

// TestGoldenRerank replays every reranker case Python ran through the
// API's own code paths (_build_reranker, apply_assignment,
// _override_model/build_reranker_for, _maybe_rerank): the same requests
// byte for byte, the same order, degraded entries, reranker_model,
// strict waits, breaker state and errors.
func TestGoldenRerank(t *testing.T) {
	for set, path := range goldenSets(t) {
		g := readGolden(t, path)
		for _, c := range g.Cases {
			name := c["name"].(string)
			t.Run(set+"/"+name, func(t *testing.T) {
				rec := newRecorder(t)
				base := rec.srv.URL
				st := loadSettings(t, c["env"].(map[string]any), base)
				mf := expand(g.ModelsFile, base).(map[string]any)
				if a, ok := c["assign"].(string); ok {
					mf["assignments"] = map[string]any{"reranker": a}
				}
				raw, _ := json.Marshal(mf)
				file := filepath.Join(t.TempDir(), "models.json")
				os.WriteFile(file, raw, 0o600)
				models := LoadModels(file, quietLog())
				sl := &sleepRec{}
				env := Env{Logger: quietLog(), Sleep: sl.sleep}
				rec.reset(cannedFrom(t, c["responses"]))

				def, err := NewDefault(st, models, env)
				if err != nil {
					t.Fatal(err)
				}
				override, _ := c["override"].(string)
				r, shared, err := ForRequest(models, st, override, def, env)
				if we, ok := c["override_error"].(map[string]any); ok {
					var re *RequestError
					st, _ := we["status_code"].(json.Number).Int64()
					if !errors.As(err, &re) || re.Status != int(st) || re.Detail != we["detail"] {
						t.Fatalf("override error %v, Python %v %v", err, st, we["detail"])
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if shared != (override == "") {
					t.Fatalf("shared=%v", shared)
				}
				checkDescribe(t, r, c["reranker"], base)

				n, _ := c["n"].(json.Number).Int64()
				topK := NoTopK
				if k, ok := c["top_k"].(json.Number); ok {
					kk, _ := k.Int64()
					topK = int(kk)
				}
				strict, _ := c["strict"].(bool)
				a, err := Apply(context.Background(), r, "what is é?", candidates(int(n)), ApplyOptions{
					TopK: topK, Strict: strict, StrictMaxWait: secs(st.RerankerStrictMaxWait), Sleep: sl.sleep, Logger: quietLog()})

				checkRequests(t, c["requests"].([]any), rec.requests())
				if we, ok := c["error"].(map[string]any); ok {
					var ue *UnavailableError
					if !errors.As(err, &ue) || we["class"] != "RerankUnavailable" || err.Error() != ownText(expand(we["message"], base)) {
						t.Fatalf("error %v\nPython %v", err, we["message"])
					}
					if DegradedReason(err) != ownText(expand(we["degraded_reason"], base)) {
						t.Fatalf("reason %q\nPython %q", DegradedReason(err), we["degraded_reason"])
					}
				} else {
					if err != nil {
						t.Fatal(err)
					}
					checkResult(t, a, int(n), c["result"].([]any))
				}
				var deg []any
				for _, d := range a.Degraded {
					deg = append(deg, map[string]any{"component": d.Component, "reason": d.Reason})
				}
				want, _ := expand(c["degraded"], base).([]any)
				for _, w := range want {
					if m, ok := w.(map[string]any); ok {
						m["reason"] = ownText(m["reason"])
					}
				}
				if len(deg) != len(want) || (len(deg) > 0 && !reflect.DeepEqual(deg, want)) {
					t.Fatalf("degraded %v\nPython %v", deg, want)
				}
				wm, _ := c["reranker_model"].(string)
				if a.Model != wm {
					t.Fatalf("reranker_model %q, Python %q", a.Model, wm)
				}
				var ws []float64
				for _, x := range c["sleeps"].([]any) {
					ws = append(ws, num(x))
				}
				if fmt.Sprint(sl.d) != fmt.Sprint(ws) {
					t.Fatalf("sleeps %v, Python %v", sl.d, ws)
				}
				if b, ok := c["breaker"].(map[string]any); ok {
					ch := r.(*Chain)
					f, _ := b["failures"].(json.Number).Int64()
					if ch.Breaker.State() != b["state"] || ch.Breaker.ConsecutiveFailures() != int(f) {
						t.Fatalf("breaker %s/%d, Python %v", ch.Breaker.State(), ch.Breaker.ConsecutiveFailures(), b)
					}
				}
			})
		}
	}
}

func checkDescribe(t *testing.T, r Reranker, want any, base string) {
	t.Helper()
	if want == nil {
		if r != nil {
			t.Fatalf("reranker %v, Python none", Describe(r))
		}
		return
	}
	w := expand(want, base).(map[string]any)
	switch w["kind"] {
	case "sidecar":
		s, ok := r.(*Sidecar)
		if !ok || s.BaseURL() != w["base_url"] || s.Model() != w["model"] || s.IncludeSymbolGlossary() != w["glossary"] {
			t.Fatalf("reranker %v, Python %v", Describe(r), w)
		}
	case "vllm":
		v, ok := r.(*VLLM)
		if !ok || v.BaseURL() != w["base_url"] || v.model != w["model"] || v.KeySet() != w["key_set"] ||
			v.timeout.Seconds() != num(w["timeout"]) || float64(v.truncate) != num(w["truncate_prompt_tokens"]) {
			t.Fatalf("reranker %v, Python %v", Describe(r), w)
		}
	case "chain":
		ch, ok := r.(*Chain)
		if !ok || ch.PrimaryID != w["primary_id"] || ch.FallbackID != w["fallback_id"] ||
			float64(ch.Breaker.Threshold()) != num(w["threshold"]) || ch.Breaker.Cooldown().Seconds() != num(w["cooldown"]) ||
			ch.StrictMaxWait.Seconds() != num(w["strict_max_wait"]) {
			t.Fatalf("reranker %v, Python %v", Describe(r), w)
		}
		checkDescribe(t, ch.Primary, want.(map[string]any)["primary"], base)
		checkDescribe(t, ch.Fallback, want.(map[string]any)["fallback"], base)
	}
}

func checkResult(t *testing.T, a Applied, n int, want []any) {
	t.Helper()
	var got []string
	if a.Reranked {
		for _, r := range a.Results {
			got = append(got, fmt.Sprintf("ch%d %v reranked", r.Index, r.Score))
		}
	} else {
		for i := 0; i < n; i++ {
			got = append(got, fmt.Sprintf("ch%d %v hybrid", i, 1.0/float64(60+i+1)))
		}
	}
	var w []string
	for _, x := range want {
		row := x.([]any)
		w = append(w, fmt.Sprintf("%s %v %s", row[0], num(row[1]), row[2]))
	}
	if fmt.Sprint(got) != fmt.Sprint(w) {
		t.Fatalf("result %v\nPython %v", got, w)
	}
}

func checkRequests(t *testing.T, want []any, got []recorded) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%d requests, Python sent %d: %+v", len(got), len(want), got)
	}
	for i, w := range want {
		wm := w.(map[string]any)
		g := got[i]
		wh := map[string]string{}
		for k, v := range wm["headers"].(map[string]any) {
			wh[k] = v.(string)
		}
		if g.Method != wm["method"] || g.Path != wm["path"] || !reflect.DeepEqual(g.Headers, wh) {
			t.Errorf("request %d: %s %s %v, Python %s %s %v", i, g.Method, g.Path, g.Headers, wm["method"], wm["path"], wh)
		}
		if g.Body != wm["body"] {
			t.Errorf("request %d body\n go: %s\n py: %s", i, g.Body, wm["body"])
		}
	}
}

// TestGoldenTruncation: the truncate_prompt_tokens values Python accepts
// are sent as given; the ones it refuses are refused with its message.
func TestGoldenTruncation(t *testing.T) {
	g := readGolden(t, "testdata/golden.json")
	for _, row := range g.Truncation {
		v, ok := row["truncate_prompt_tokens"].(json.Number)
		if !ok {
			continue // true / 1.5: not representable as a Go int
		}
		n, err := v.Int64()
		if err != nil || n == 0 {
			continue // 0 is the Go zero value, meaning "default -1"
		}
		rec := newRecorder(t)
		rec.reset([]canned{{Status: 200, Body: []byte(`{"results":[{"index":0,"relevance_score":1}]}`)}})
		r, err := NewVLLM(VLLMConfig{BaseURL: rec.srv.URL + "/t", Model: "m", TruncatePromptTokens: int(n), Logger: quietLog()})
		if we, ok := row["error"].(map[string]any); ok {
			if err == nil || err.Error() != we["message"] {
				t.Fatalf("%d: %v, Python %v", n, err, we["message"])
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if _, err := r.Score(context.Background(), "q", candidates(1), NoTopK); err != nil {
			t.Fatal(err)
		}
		checkRequests(t, row["requests"].([]any), rec.requests())
	}
}

// TestGoldenBreakerTrace replays Python's scripted breaker run on a fake
// clock: every decision, state and count.
func TestGoldenBreakerTrace(t *testing.T) {
	g := readGolden(t, "testdata/golden.json")
	now := time.Unix(100, 0)
	b := NewBreaker(3, 60*time.Second, "x", func() time.Time { return now }, quietLog())
	for i, step := range g.Breaker {
		var dec string
		switch step["op"] {
		case "acquire":
			dec = b.Acquire().String()
		case "fail":
			b.RecordFailure(false)
		case "fail_trial":
			b.RecordFailure(true)
		case "ok":
			b.RecordSuccess()
		case "release":
			b.ReleaseTrial()
		case "advance":
			now = now.Add(time.Duration(num(step["by"]) * float64(time.Second)))
		case "disabled":
			b0 := NewBreaker(0, 60*time.Second, "x", func() time.Time { return now }, quietLog())
			for j := 0; j < 5; j++ {
				b0.RecordFailure(false)
			}
			dec = b0.Acquire().String()
			if b0.State() != step["state"] || b0.ConsecutiveFailures() != 5 || dec != step["decision"] {
				t.Fatalf("disabled breaker: %s %d %s", b0.State(), b0.ConsecutiveFailures(), dec)
			}
			continue
		}
		f, _ := step["failures"].(json.Number).Int64()
		if wd, ok := step["decision"].(string); ok && dec != wd {
			t.Fatalf("step %d %v: decision %s, Python %s", i, step["op"], dec, wd)
		}
		if b.State() != step["state"] || b.ConsecutiveFailures() != int(f) {
			t.Fatalf("step %d %v: %s/%d, Python %v/%v", i, step["op"], b.State(), b.ConsecutiveFailures(), step["state"], f)
		}
	}
}

// TestGoldenAllowlist: the one gate (settings.URLAllowed) in Python's
// port rule never allows a pair Python's url_allowed refuses, and the
// strict default allows a subset of that. Go refuses more on purpose
// (userinfo, malformed entries, ...; see
// internal/settings/urlgate_test.go TestAllowlistDifferential, which holds
// it to a few thousand pairs).
func TestGoldenAllowlist(t *testing.T) {
	for set, path := range goldenSets(t) {
		g := readGolden(t, path)
		stricter := 0
		for _, row := range g.Allowlist {
			var al []string
			for _, x := range row["allowlist"].([]any) {
				al = append(al, x.(string))
			}
			u := row["url"].(string)
			want := row["allowed"].(bool)
			anyOK := settings.URLAllowed(u, al, settings.PortlessAnyPort)
			strict := settings.URLAllowed(u, al, settings.PortStrict)
			if anyOK && !want {
				t.Errorf("%s: URLAllowed(%q, %q) allows what Python refuses", set, u, al)
			}
			if strict && !anyOK {
				t.Errorf("%s: strict allows %q %q", set, u, al)
			}
			if want && !anyOK {
				stricter++
			}
		}
		t.Logf("%s: Go refuses %d rows Python allows", set, stricter)
	}
}

func TestGoldenStrictMessagesAndReasons(t *testing.T) {
	g := readGolden(t, "testdata/golden.json")
	for _, row := range g.StrictMessages {
		rid, _ := row["request_id"].(string)
		e := &UnavailableError{Reranker: row["name"].(string), Reason: row["reason"].(string), RequestID: rid, Waited: num(row["waited"])}
		if ownText(e.Error()) != ownText(row["message"]) {
			t.Errorf("%q, Python %q", e.Error(), row["message"])
		}
	}
	for _, row := range g.Reasons {
		var err error = &classErr{row["class"].(string), row["message"].(string)}
		if row["class"] == "RerankerHTTPError" {
			ra := 5
			err = &HTTPError{Status: 503, ErrorType: "busy", RequestID: "rid", RetryAfter: &ra}
			if err.Error() != ownText(row["message"]) {
				t.Errorf("message %q, Python %q", err.Error(), row["message"])
			}
		}
		if got := DegradedReason(err); got != ownText(row["reason"]) {
			t.Errorf("reason %q, Python %q", got, row["reason"])
		}
	}
}

// ownText is the reference's message or reason as Go words it: Go returns
// its own reason text, built from a closed set of its own strings, so it
// has no URL (" for url '...'"), router error type (" (busy)") or request
// id (" request_id=...", "; upstream request_id=...").
func ownText(v any) string {
	s, _ := v.(string)
	s = ownURLRE.ReplaceAllString(s, "")
	s = ownRIDRE.ReplaceAllString(s, "")
	return ownTypeRE.ReplaceAllString(s, "$1")
}

var (
	ownURLRE  = regexp.MustCompile(` for url '[^']*'`)
	ownRIDRE  = regexp.MustCompile(`(;)? (upstream )?request_id=[^\s;]+`)
	ownTypeRE = regexp.MustCompile(`(answered HTTP \d+) \([^)]*\)`)
)

type classErr struct{ class, msg string }

func (e *classErr) Error() string   { return e.msg }
func (e *classErr) pyClass() string { return e.class }
