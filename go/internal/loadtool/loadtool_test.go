package loadtool

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestPercentileNearestRank(t *testing.T) {
	var s []time.Duration
	for i := 1; i <= 100; i++ {
		s = append(s, time.Duration(i)*time.Millisecond)
	}
	for _, c := range []struct {
		p    float64
		want int
	}{{50, 50}, {95, 95}, {99, 99}, {100, 100}, {0.5, 1}, {1, 1}} {
		if got := Percentile(s, c.p); got != time.Duration(c.want)*time.Millisecond {
			t.Errorf("p%g = %s, want %dms", c.p, got, c.want)
		}
	}
	if Percentile(nil, 50) != 0 {
		t.Error("empty must be 0")
	}
	// n=10: p95 -> ceil(9.5)=10th, p50 -> 5th
	s = s[:10]
	if Percentile(s, 95) != 10*time.Millisecond || Percentile(s, 50) != 5*time.Millisecond {
		t.Error("small-n ranks wrong")
	}
	if Percentile(s[:1], 99) != time.Millisecond {
		t.Error("n=1")
	}
}

func TestSummarizeIgnoresErrors(t *testing.T) {
	st, n := Summarize([]Sample{
		{Latency: 10 * time.Millisecond, Class: ClassOK},
		{Latency: 30 * time.Millisecond, Class: ClassOK},
		{Latency: 5 * time.Second, Class: ClassTimeout},
	})
	if n != 2 || st.Max != 30 || st.Mean != 20 || st.P50 != 10 {
		t.Errorf("got %+v n=%d", st, n)
	}
}

func TestOpenOffsets(t *testing.T) {
	o := OpenOffsets(4, time.Second, 0)
	if len(o) != 4 || o[1] != 250*time.Millisecond || o[3] != 750*time.Millisecond {
		t.Errorf("offsets %v", o)
	}
	if got := OpenOffsets(100, 10*time.Second, 7); len(got) != 7 {
		t.Errorf("request cap: %d", len(got))
	}
	if got := OpenOffsets(2, 0, 3); len(got) != 3 {
		t.Errorf("count only: %d", len(got))
	}
}

func TestQueryIndexRoundRobin(t *testing.T) {
	cnt := map[int]int{}
	for i := 0; i < 30; i++ {
		cnt[QueryIndex(i, 3)]++
	}
	if cnt[0] != 10 || cnt[1] != 10 || cnt[2] != 10 {
		t.Errorf("%v", cnt)
	}
}

func TestParseLevelsAndCeilings(t *testing.T) {
	if _, err := ParseLevels("1,x"); err == nil {
		t.Error("want error")
	}
	if _, err := ParseLevels("0"); err == nil {
		t.Error("want error for 0")
	}
	base := Config{URL: "http://x", QueriesPath: "q", Op: "retrieve", Mode: ModeClosed,
		Levels: []float64{1}, Duration: DefaultDuration, Timeout: time.Second, MaxInflight: 4}
	if err := base.Validate(); err != nil {
		t.Fatal(err)
	}
	heavy := base
	heavy.Levels = []float64{16}
	heavy.Duration = 3 * time.Minute
	heavy.Requests = 5000
	err := heavy.Validate()
	if err == nil || !strings.Contains(err.Error(), "--allow-heavy") ||
		!strings.Contains(err.Error(), "concurrency") || !strings.Contains(err.Error(), "duration") ||
		!strings.Contains(err.Error(), "requests") {
		t.Errorf("err = %v", err)
	}
	heavy.AllowHeavy = true
	if err := heavy.Validate(); err != nil {
		t.Errorf("allow-heavy: %v", err)
	}
	open := base
	open.Mode, open.Levels = ModeOpen, []float64{50}
	if open.Validate() == nil {
		t.Error("open rate ceiling")
	}
	none := base
	none.Duration = 0
	if none.Validate() == nil {
		t.Error("needs duration or requests")
	}
}

func TestClosedLevelSchedulesExactCount(t *testing.T) {
	var hits int64
	var seen sync.Map
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt64(&hits, 1)
		b := new(bytes.Buffer)
		b.ReadFrom(r.Body)
		seen.Store(b.String(), true)
		w.Write([]byte(`{"sources":[]}`))
	}))
	defer srv.Close()
	r := &Runner{T: &Target{Client: srv.Client(), URL: srv.URL, Bodies: [][]byte{[]byte(`{"a":1}`), []byte(`{"a":2}`), []byte(`{"a":3}`)}},
		Timeout: time.Second, Requests: 30, MaxInflight: 4}
	res := r.RunClosed(context.Background(), 4)
	if res.Requests != 30 || res.OK != 30 || hits != 30 {
		t.Fatalf("requests=%d ok=%d hits=%d", res.Requests, res.OK, hits)
	}
	n := 0
	seen.Range(func(_, _ any) bool { n++; return true })
	if n != 3 {
		t.Errorf("distinct bodies %d", n)
	}
}

func TestErrorClasses(t *testing.T) {
	var n int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch atomic.AddInt64(&n, 1) % 5 {
		case 0:
			w.WriteHeader(503)
		case 1:
			w.WriteHeader(429)
		case 2:
			w.Write([]byte(`not json`))
		case 3:
			w.WriteHeader(418)
		default:
			w.Write([]byte(`{"sources":[],"degraded":[{"component":"x"}]}`))
		}
	}))
	defer srv.Close()
	r := &Runner{T: &Target{Client: srv.Client(), URL: srv.URL, Bodies: [][]byte{[]byte(`{}`)}}, Timeout: time.Second, Requests: 10, MaxInflight: 1}
	res := r.RunClosed(context.Background(), 1)
	want := map[string]int{"http_503": 2, "http_429": 2, ClassBadBody: 2, "http_4xx": 2}
	for k, v := range want {
		if res.ErrorsByClass[k] != v {
			t.Errorf("%s = %d, want %d (%v)", k, res.ErrorsByClass[k], v, res.ErrorsByClass)
		}
	}
	if res.OK != 2 || res.Degraded != 2 || res.Errors != 8 {
		t.Errorf("%+v", res)
	}
}

func TestTimeoutClass(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
	}))
	defer srv.Close()
	r := &Runner{T: &Target{Client: srv.Client(), URL: srv.URL, Bodies: [][]byte{[]byte(`{}`)}}, Timeout: 30 * time.Millisecond, Requests: 2, MaxInflight: 1}
	res := r.RunClosed(context.Background(), 1)
	if res.ErrorsByClass[ClassTimeout] != 2 {
		t.Errorf("%v", res.ErrorsByClass)
	}
}

func TestOpenLoopDropsAtInflightCap(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(300 * time.Millisecond)
		w.Write([]byte(`{"sources":[]}`))
	}))
	defer srv.Close()
	r := &Runner{T: &Target{Client: srv.Client(), URL: srv.URL, Bodies: [][]byte{[]byte(`{}`)}},
		Timeout: 2 * time.Second, Duration: 500 * time.Millisecond, MaxInflight: 2}
	res := r.RunOpen(context.Background(), 20)
	if res.MaxInflight > 2 || res.ErrorsByClass[ClassDropped] == 0 || res.OK == 0 {
		t.Errorf("%+v", res)
	}
}

// End to end: fixed 50 ms handler, concurrency 4. Latency must be near 50 ms,
// throughput near 4/0.05 = 80/s, and in-flight must never exceed 4.
func TestEndToEndBoundedConcurrency(t *testing.T) {
	var inflight, peak int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&inflight, 1)
		for {
			p := atomic.LoadInt32(&peak)
			if n <= p || atomic.CompareAndSwapInt32(&peak, p, n) {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
		atomic.AddInt32(&inflight, -1)
		w.Header().Set("Server-Timing", "embed;dur=12.5, rerank;dur=7")
		w.Write([]byte(`{"sources":[]}`))
	}))
	defer srv.Close()
	dir := t.TempDir()
	q := filepath.Join(dir, "q.jsonl")
	os.WriteFile(q, []byte(`{"id":"a","op":"retrieve","body":{"query":"alpha"}}
{"id":"b","op":"query","body":{"query":"beta"}}
{"id":"c","op":"retrieve","body":{"query":"gamma","top_k":3}}
`), 0o600)
	out := filepath.Join(dir, "r.json")
	var so, se bytes.Buffer
	code := Main([]string{"-url", srv.URL, "-queries", q, "-levels", "1,4", "-duration", "1s", "-warmup", "2", "-out", out}, &so, &se, func(string) string { return "" })
	if code != ExitOK {
		t.Fatalf("exit %d: %s", code, se.String())
	}
	if peak > 4 {
		t.Errorf("peak in-flight %d > 4", peak)
	}
	var rep Report
	b, _ := os.ReadFile(out)
	if err := json.Unmarshal(b, &rep); err != nil {
		t.Fatal(err)
	}
	if rep.QueryCount != 2 || len(rep.Levels) != 2 {
		t.Fatalf("%+v", rep)
	}
	l1, l4 := rep.Levels[0], rep.Levels[1]
	for _, l := range rep.Levels {
		if l.Latency.P50 < 48 || l.Latency.P50 > 90 {
			t.Errorf("c=%g p50 = %.1f ms", l.Level, l.Latency.P50)
		}
		if l.Errors != 0 {
			t.Errorf("errors %v", l.ErrorsByClass)
		}
		if l.StageMeans["embed"] != 12.5 || l.StageMeans["rerank"] != 7 {
			t.Errorf("stages %v", l.StageMeans)
		}
	}
	if l1.Throughput < 12 || l1.Throughput > 21 {
		t.Errorf("c=1 throughput %.1f", l1.Throughput)
	}
	if l4.Throughput < 50 || l4.Throughput > 84 {
		t.Errorf("c=4 throughput %.1f", l4.Throughput)
	}
	if l4.MaxInflight > 4 || l4.MaxInflight < 2 {
		t.Errorf("observed in-flight %d", l4.MaxInflight)
	}
	if !strings.Contains(so.String(), "p99ms") {
		t.Errorf("table missing: %q", so.String())
	}
}

func TestKeyNeverLeaks(t *testing.T) {
	const secret = "rk-SECRET-VALUE-0123456789"
	var gotHeader string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Get("X-API-Key")
		w.WriteHeader(401)
	}))
	defer srv.Close()
	dir := t.TempDir()
	q := filepath.Join(dir, "q.jsonl")
	os.WriteFile(q, []byte(`{"id":"a","op":"retrieve","body":{"query":"alpha"}}`+"\n"), 0o600)
	kf := filepath.Join(dir, "k")
	os.WriteFile(kf, []byte("prod="+secret+"\nother=zzz\n"), 0o600)
	out := filepath.Join(dir, "r.json")
	var so, se bytes.Buffer
	code := Main([]string{"-url", srv.URL, "-queries", q, "-key-file", kf, "-key-name", "prod", "-requests", "2", "-duration", "0", "-warmup", "1", "-out", out}, &so, &se, func(string) string { return "" })
	if code != ExitErrors {
		t.Fatalf("exit %d: %s", code, se.String())
	}
	if gotHeader != secret {
		t.Fatalf("key not sent: %q", gotHeader)
	}
	b, _ := os.ReadFile(out)
	for name, s := range map[string]string{"report": string(b), "stdout": so.String(), "stderr": se.String()} {
		if strings.Contains(s, secret) {
			t.Errorf("key leaked into %s", name)
		}
	}
	if !strings.Contains(string(b), Fingerprint(secret)) || !strings.Contains(string(b), `"http_401": 2`) {
		t.Errorf("report: %s", b)
	}
	// env var path
	se.Reset()
	code = Main([]string{"-url", srv.URL, "-queries", q, "-key-env", "K", "-requests", "1", "-duration", "0", "-warmup", "0", "-out", out}, &so, &se, func(string) string { return secret })
	if code != ExitErrors || gotHeader != secret || strings.Contains(se.String(), secret) {
		t.Errorf("env key: code=%d", code)
	}
}

func TestKeyFileRules(t *testing.T) {
	dir := t.TempDir()
	loose := filepath.Join(dir, "loose")
	os.WriteFile(loose, []byte("abc\n"), 0o644)
	if _, err := LoadKey(loose, "", "", nil); err == nil || strings.Contains(err.Error(), "abc") {
		t.Errorf("loose perms: %v", err)
	}
	two := filepath.Join(dir, "two")
	os.WriteFile(two, []byte("a=1\nb=2\n"), 0o600)
	if _, err := LoadKey(two, "", "", nil); err == nil {
		t.Error("multi-line without name")
	}
	if k, err := LoadKey(two, "b", "", nil); err != nil || k != "2" {
		t.Errorf("%q %v", k, err)
	}
	if got := Redact("boom abc boom", "abc"); strings.Contains(got, "abc") {
		t.Error(got)
	}
}

func TestUsageErrorsSendNothing(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { atomic.AddInt32(&hits, 1) }))
	defer srv.Close()
	var so, se bytes.Buffer
	code := Main([]string{"-url", srv.URL, "-queries", "/nonexistent", "-levels", "64"}, &so, &se, func(string) string { return "" })
	if code != ExitUsage || hits != 0 {
		t.Errorf("code=%d hits=%d", code, hits)
	}
}
