package vector

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"strings"
	"testing"

	"github.com/ragstack/ragstack/internal/settings"
	"github.com/ragstack/ragstack/internal/tenantapi/filters"
)

// The zero Scoped never reaches the wire: every point read answers
// filters.ErrUnscoped and sends nothing, on both backends.
func TestUnscopedSendsNothing(t *testing.T) {
	rec := newRecorder(t, "default")
	p := newTestPool(t, Config{URL: rec.srv.URL})
	pc, _ := p.Collection(testEntry, "c")
	ec, _ := Empty{}.Collection(testEntry, "c")
	ctx := context.Background()
	var zero filters.Scoped
	for name, coll := range map[string]Collection{"qdrant": pc, "empty": ec} {
		if _, err := coll.Search(ctx, zero, Query{Vector: []float64{1}, TopK: 1}); !errors.Is(err, filters.ErrUnscoped) {
			t.Errorf("%s search: %v", name, err)
		}
		if _, err := coll.GetChunks(ctx, zero, []string{"c1"}); !errors.Is(err, filters.ErrUnscoped) {
			t.Errorf("%s get_chunks: %v", name, err)
		}
		if _, err := coll.CountTenants(ctx, zero); !errors.Is(err, filters.ErrUnscoped) {
			t.Errorf("%s count: %v", name, err)
		}
	}
	if n := len(rec.take()); n != 0 {
		t.Fatalf("%d requests sent for an unscoped read", n)
	}
}

func TestInvalidArgumentsSendNothing(t *testing.T) {
	rec := newRecorder(t, "default")
	p := newTestPool(t, Config{URL: rec.srv.URL})
	coll, _ := p.Collection(testEntry, "c")
	ctx := context.Background()
	s := scopeOf(t, "acme")
	for _, q := range []Query{{TopK: 1}, {Vector: []float64{1}}, {Vector: []float64{1}, TopK: -1}} {
		if _, err := coll.Search(ctx, s, q); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("%+v: %v", q, err)
		}
	}
	for _, f := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		if _, err := coll.Search(ctx, s, Query{Vector: []float64{0, f}, TopK: 1}); !errors.Is(err, ErrNonFinite) {
			t.Errorf("%v: %v", f, err)
		}
		th := f
		if _, err := coll.Search(ctx, s, Query{Vector: []float64{1}, TopK: 1, ScoreThreshold: &th}); !errors.Is(err, ErrNonFinite) {
			t.Errorf("threshold %v: %v", f, err)
		}
	}
	if _, err := p.Collection(testEntry, ""); !errors.Is(err, ErrInvalidArgument) {
		t.Errorf("empty name: %v", err)
	}
	if n := len(rec.take()); n != 0 {
		t.Fatalf("%d requests sent", n)
	}
}

// Property: for random filter expressions, the search body's filter has the
// tenant clause exactly once, in must, as match.any over the readable set,
// and nothing on tenant_id in must_not.
func TestPropertyTenantClauseAlwaysPresent(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	keys := []string{"a", "year", "doc_type", "tenant_id", "is_boilerplate", "collection"}
	vals := []string{`1`, `"x"`, `true`, `false`, `[]`, `[1,2]`, `["p","q"]`, `["victim"]`, `"victim"`}
	readable := tenantSet{"acme", "public", "owner-t"}
	for i := 0; i < 500; i++ {
		var parts []string
		for j := rng.Intn(5); j > 0; j-- {
			parts = append(parts, `"`+keys[rng.Intn(len(keys))]+`":`+vals[rng.Intn(len(vals))])
		}
		raw := "{" + strings.Join(parts, ",") + "}"
		e, err := filters.Parse(json.RawMessage(raw))
		if err != nil {
			continue // e.g. a string for the integer field year
		}
		if rng.Intn(2) == 0 {
			e = e.WithExcludeBoilerplate()
		}
		s, err := e.Scope(readable)
		if err != nil {
			t.Fatal(err)
		}
		body, err := searchBody(s, Query{Vector: []float64{0.5}, TopK: 3}, nil)
		if err != nil {
			t.Fatal(err)
		}
		var got struct {
			Filter struct {
				Must    []map[string]any `json:"must"`
				MustNot []map[string]any `json:"must_not"`
			} `json:"filter"`
		}
		if err := json.Unmarshal(body, &got); err != nil {
			t.Fatalf("%s: invalid JSON %s", raw, body)
		}
		n := 0
		for _, c := range got.Filter.Must {
			if c["key"] == "tenant_id" {
				n++
				m, _ := c["match"].(map[string]any)
				any_, _ := m["any"].([]any)
				if len(any_) != 3 || any_[0] != "acme" || any_[1] != "public" || any_[2] != "owner-t" || len(m) != 1 {
					t.Errorf("%s: tenant clause %v", raw, c)
				}
			}
		}
		for _, c := range got.Filter.MustNot {
			if c["key"] == "tenant_id" {
				t.Errorf("%s: tenant_id negated", raw)
			}
		}
		if n != 1 {
			t.Errorf("%s: %d tenant clauses in %s", raw, n, body)
		}
	}
}

func TestScoreThresholdPlacement(t *testing.T) {
	th := 0.25
	ef := 32
	body, err := searchBody(scopeOf(t, "acme"), Query{Vector: []float64{1}, TopK: 2, ScoreThreshold: &th}, &ef)
	if err != nil {
		t.Fatal(err)
	}
	want := `{"query":{"nearest":[1.0]},"filter":{"must":[{"key":"tenant_id","match":{"any":["acme"]}}]},` +
		`"params":{"hnsw_ef":32},"score_threshold":0.25,"limit":2,"with_vector":false,"with_payload":true}`
	if string(body) != want {
		t.Fatalf("\n got %s\nwant %s", body, want)
	}
}

func TestPyFloat(t *testing.T) {
	// pydantic_core.to_json outputs (checked against pydantic-core 2.x).
	cases := map[float64]string{
		1e-5: "0.00001", 9.999999e-6: "9.999999e-6", 1e16: "1e+16", 1e-6: "1e-6",
		123e-7: "0.0000123", 0.5e-4: "0.00005", 1e15: "1000000000000000.0",
		9007199254740992: "9007199254740992.0", 1000000000000000.5: "1000000000000000.5",
		1e100: "1e+100", 0.1: "0.1", 1: "1.0", -1.5: "-1.5", 0: "0.0", negZero(): "-0.0",
		123456.789: "123456.789", -2.5e20: "-2.5e+20", 5e-324: "5e-324",
	}
	for f, want := range cases {
		got, err := appendPyFloat(nil, f)
		if err != nil || string(got) != want {
			t.Errorf("%v: got %s, want %s (%v)", f, got, want, err)
		}
	}
}

func TestPyString(t *testing.T) {
	// pydantic_core.to_json("\x08\x0c\x1f\x7f\x00\u2028\u2029\ufeff")
	got := string(appendPyString(nil, "\x08\x0c\x1f\x7f\x00\u2028\u2029\ufeff"))
	want := "\"\\b\\f\\u001f\x7f\\u0000\u2028\u2029\ufeff\""
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
	if got := string(appendPyString(nil, "a\xffb")); got != "\"a\uFFFDb\"" {
		t.Fatalf("invalid utf-8: %q", got)
	}
}

func TestNewBackend(t *testing.T) {
	base := func(backend string, durable bool) *settings.Settings {
		ef := 64
		return &settings.Settings{
			VectorBackend: backend, RequireDurableBackends: durable,
			QdrantURL: "http://qdrant.invalid:6333", QdrantAPIKey: settings.NewHidden("k"),
			QdrantTimeout: 30, QdrantSearchHNSWEF: &ef,
			QdrantCollectionRoutes: map[string]string{"big": "http://other.invalid:6343"},
		}
	}
	b, err := NewBackend(base("qdrant", true))
	if err != nil {
		t.Fatal(err)
	}
	p := b.(*Pool)
	if p.BaseURL("big") != "http://other.invalid:6343" || p.BaseURL("x") != "http://qdrant.invalid:6333" || *p.hnswEF != 64 {
		t.Fatalf("pool %+v", p)
	}
	if p.routes["big"].apiKey.Reveal() != "k" || p.def.apiKey.Reveal() != "k" || p.def.timeout.Seconds() != 30 {
		t.Fatal("key or timeout not carried to every instance")
	}
	b.Close()
	for _, v := range []string{"memory", "anything"} {
		if _, err := NewBackend(base(v, true)); !errors.Is(err, ErrNotDurable) {
			t.Errorf("%s durable: %v", v, err)
		}
		b, err := NewBackend(base(v, false))
		if _, ok := b.(Empty); err != nil || !ok {
			t.Errorf("%s: %T %v", v, b, err)
		}
	}
}

func TestNewPoolRefusesBadConfig(t *testing.T) {
	bad := func(v int) *int { return &v }
	for name, cfg := range map[string]Config{
		"hnsw 0":      {URL: "http://h:1", HNSWEF: bad(0)},
		"hnsw 4097":   {URL: "http://h:1", HNSWEF: bad(4097)},
		"no scheme":   {URL: "h:6333"},
		"empty":       {URL: ""},
		"userinfo":    {URL: "http://u:p@h:1"},
		"bad route":   {URL: "http://h:1", Routes: map[string]string{"c": "ftp://x"}},
		"neg timeout": {URL: "http://h:1", Timeout: -1},
	} {
		if _, err := NewPool(cfg); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestEmptyBackend(t *testing.T) {
	ctx := context.Background()
	coll, err := Empty{}.Collection(testEntry, "c")
	if err != nil {
		t.Fatal(err)
	}
	s := scopeOf(t, "acme")
	if got, err := coll.Search(ctx, s, Query{Vector: []float64{1}, TopK: 5}); err != nil || len(got) != 0 {
		t.Errorf("search %v %v", got, err)
	}
	if got, err := coll.GetChunks(ctx, s, []string{"a"}); err != nil || len(got) != 0 {
		t.Errorf("get %v %v", got, err)
	}
	if n, err := coll.CountTenants(ctx, s); err != nil || n != 0 {
		t.Errorf("count %v %v", n, err)
	}
	if info, err := coll.Info(ctx); err != nil || info.PointsCount != 0 {
		t.Errorf("info %v %v", info, err)
	}
	if err := (Empty{}).Healthcheck(ctx); err != nil {
		t.Error(err)
	}
	c := captures{Tenant: "acme"}
	if _, err := coll.GetChunks(ctx, scopedFrom(t, c, `{"doc_id":"d"}`, false), []string{"a"}); err == nil {
		t.Error("refused get_chunks key accepted")
	}
}

func TestConfigDoesNotPrintKey(t *testing.T) {
	cfg := Config{URL: "http://h:1", APIKey: settings.NewHidden("top-secret-value")}
	for _, s := range []string{
		strings.Join([]string{func() string { b, _ := json.Marshal(cfg); return string(b) }()}, ""),
		sprintAll(cfg),
	} {
		if strings.Contains(s, "top-secret-value") {
			t.Fatalf("key printed: %s", s)
		}
	}
}

func sprintAll(v any) string { return fmt.Sprintf("%v %+v %#v %s", v, v, v, v) }
