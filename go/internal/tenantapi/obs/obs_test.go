package obs

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/ragstack/ragstack/internal/settings"
)

func TestQuote(t *testing.T) {
	for in, want := range map[string]string{
		"":          `""`,
		"abc":       "abc",
		"GET /v1/x": `"GET /v1/x"`,
		"a\nb":      `"a\nb"`,
		`a"b`:       `"a\"b"`,
		"a=b":       `"a=b"`,
		"x<&>y z":   `"x<&>y z"`,
	} {
		if got := Quote(in); got != want {
			t.Errorf("Quote(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestLogfmtLineAndContext(t *testing.T) {
	var b bytes.Buffer
	h := NewHandler(&b, "logfmt", slog.LevelInfo)
	h.now = func() time.Time { return time.Date(2026, 12, 23, 1, 2, 3, 4e6, time.UTC) }
	log := slog.New(h).With(slog.String(LoggerKey, "ragstack.api"))
	rq := &Request{ID: "0123456789abcdef", Route: "GET /v1/x"}
	rq.SetPrincipal("t1", "user")
	ctx := WithRequest(context.Background(), rq)
	r := slog.NewRecord(time.Time{}, slog.LevelWarn, "hello world", 0)
	r.AddAttrs(slog.Int("n", 3))
	_ = log.Handler().Handle(ctx, r)
	want := `2026-12-23T01:02:03.004Z WARNING ragstack.api rid=0123456789abcdef tenant=t1 role=user route="GET /v1/x" n=3 msg="hello world"` + "\n"
	if b.String() != want {
		t.Fatalf("\n got %q\nwant %q", b.String(), want)
	}
	log.Debug("dropped")
	if strings.Contains(b.String(), "dropped") {
		t.Fatal("level not applied")
	}
}

func TestJSONFormat(t *testing.T) {
	var b bytes.Buffer
	log := slog.New(NewHandler(&b, "JSON", slog.LevelInfo))
	log.Info("m", slog.String("k", "v"))
	var m map[string]any
	if err := json.Unmarshal(b.Bytes(), &m); err != nil {
		t.Fatal(err, b.String())
	}
	if m["msg"] != "m" || m["k"] != "v" || m["level"] != "INFO" || m["logger"] != "ragstack" {
		t.Fatal(m)
	}
}

// A settings.Hidden value never reaches a line, in either format, whether
// logged alone or inside the whole Settings.
func TestHiddenNeverLogged(t *testing.T) {
	const secret = "sk-very-secret-value"
	s, probs := settings.Load(map[string]string{"API_KEYS": `["` + secret + `"]`, "QDRANT_API_KEY": secret})
	if len(probs) > 0 {
		t.Fatal(probs)
	}
	for _, f := range []string{"logfmt", "json"} {
		var b bytes.Buffer
		log := slog.New(NewHandler(&b, f, slog.LevelDebug))
		log.Info("x", slog.Any("key", s.QdrantAPIKey), slog.Any("keys", s.APIKeys), slog.Any("settings", *s))
		if strings.Contains(b.String(), secret) {
			t.Fatalf("%s: secret logged: %s", f, b.String())
		}
		if !strings.Contains(b.String(), settings.Redacted) {
			t.Fatalf("%s: no redaction marker: %s", f, b.String())
		}
	}
}

func TestSelfDurationUnion(t *testing.T) {
	rq := &Request{}
	t0 := time.Now()
	ms := func(n int) time.Time { return t0.Add(time.Duration(n) * time.Millisecond) }
	rq.Record("vector", ms(0), ms(50))
	rq.Record("text", ms(10), ms(40)) // inside vector: not double-counted
	rq.Record("rerank", ms(60), ms(80))
	if got := rq.selfDuration(100 * time.Millisecond); got != 30*time.Millisecond {
		t.Fatalf("self %v, want 30ms", got)
	}
}

func TestSummaryFields(t *testing.T) {
	var b bytes.Buffer
	log := slog.New(NewHandler(&b, "", slog.LevelInfo))
	rq := &Request{ID: "0123456789abcdef", Route: "POST /v1/retrieve"}
	rq.SetCollections("oa", 2)
	rq.SetQSHA("abcd1234")
	t0 := time.Now()
	rq.Record("vector", t0, t0.Add(5*time.Millisecond))
	rq.Record("vector", t0, t0.Add(7*time.Millisecond))
	rq.Summary(WithRequest(context.Background(), rq), log, 0, 20*time.Millisecond, 2)
	l := b.String()
	for _, w := range []string{"INFO ragstack.observability.middleware", "status=- outcome=ok wall_ms=20.0 inflight=2 self_ms=13.0",
		"coll=oa colls=2 qsha=abcd1234 vector_ms=12.0/2", `msg="request complete"`} {
		if !strings.Contains(l, w) {
			t.Fatalf("missing %q in %s", w, l)
		}
	}
	b.Reset()
	rq2 := &Request{ID: "x"}
	rq2.Summary(context.Background(), log, 503, time.Millisecond, 1)
	if !strings.Contains(b.String(), "WARNING") || !strings.Contains(b.String(), "outcome=server_error") {
		t.Fatal(b.String())
	}
}

func TestParseLevel(t *testing.T) {
	if l, w := ParseLevel("warn"); l != slog.LevelWarn || w != "" {
		t.Fatal(l, w)
	}
	if l, w := ParseLevel("loud"); l != slog.LevelInfo || w == "" {
		t.Fatal(l, w)
	}
}

func TestRequestIDShape(t *testing.T) {
	seen := map[string]bool{}
	for i := 0; i < 100; i++ {
		id := NewRequestID()
		if len(id) != 16 || strings.Trim(id, "0123456789abcdef") != "" || seen[id] {
			t.Fatal(id)
		}
		seen[id] = true
	}
	if UpstreamID("gw-1.2_3") != "gw-1.2_3" || UpstreamID("a b") != "" || UpstreamID(strings.Repeat("a", 65)) != "" {
		t.Fatal("upstream id filter")
	}
}
