package text

import (
	"context"
	"errors"
	"math"
	"testing"

	"github.com/ragstack/ragstack/internal/settings"
)

func TestPoolRoutes(t *testing.T) {
	a, b := newRecorder(t), newRecorder(t)
	p, err := NewPool(Options{Backend: BackendElasticsearch, URL: NewEndpoint(a.URL),
		Routes: map[string]Endpoint{"ragstack_sfr_semantic_full": NewEndpoint(b.URL), "other": NewEndpoint(b.URL)}})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	if p.URLFor("ragstack_sfr_semantic_full") != b.URL || p.URLFor("ragstack") != a.URL {
		t.Fatal("URLFor")
	}
	ctx := context.Background()
	s := scoped(t, "{}", false, tset{"acme"})
	for _, ix := range []string{"ragstack", "ragstack_sfr_semantic_full", "other", "unlisted"} {
		st, err := p.Store(testEntry, ix)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.CountTenants(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	ga, gb := a.take(t), b.take(t)
	if len(ga) != 2 || ga[0].Path != "/ragstack/_count" || ga[1].Path != "/unlisted/_count" {
		t.Fatalf("default cluster got %+v", ga)
	}
	if len(gb) != 2 || gb[0].Path != "/ragstack_sfr_semantic_full/_count" || gb[1].Path != "/other/_count" {
		t.Fatalf("routed cluster got %+v", gb)
	}
	// One client per distinct base URL.
	s1, _ := p.Store(testEntry, "ragstack_sfr_semantic_full")
	s2, _ := p.Store(testEntry, "other")
	if s1.(*esIndex).cl != s2.(*esIndex).cl || len(p.clients) != 2 {
		t.Fatal("clients not shared per URL")
	}
	if _, err := p.Store(testEntry, ""); err == nil {
		t.Fatal("empty index name accepted")
	}
}

func TestPoolBadRouteFailsAtStart(t *testing.T) {
	_, err := NewPool(Options{Backend: BackendElasticsearch, URL: NewEndpoint("http://127.0.0.1:9"),
		Routes: map[string]Endpoint{"x": NewEndpoint("not a url")}})
	if err == nil {
		t.Fatal("bad route accepted")
	}
	z := 0.0
	if _, err := NewPool(Options{Backend: BackendElasticsearch, URL: NewEndpoint("http://127.0.0.1:9"), Timeout: &z}); err == nil {
		t.Fatal("zero timeout accepted")
	}
}

func TestOptionsFromSettings(t *testing.T) {
	to := 12.5
	s := &settings.Settings{TextBackend: "elasticsearch", ElasticsearchURL: "http://h:9200",
		ElasticsearchAPIKey: settings.NewHidden("k"), ElasticsearchTimeout: &to,
		ESCollectionRoutes: map[string]string{"i": "http://r:9200"}, TextSymbolGlossaryBoost: 1.5}
	o, err := OptionsFrom(s)
	if err != nil {
		t.Fatal(err)
	}
	if o.Backend != "elasticsearch" || o.URL.raw != "http://h:9200" || o.APIKey.Reveal() != "k" ||
		*o.Timeout != 12.5 || o.Routes["i"].raw != "http://r:9200" || o.GlossaryBoost != 1.5 {
		t.Fatalf("%+v", o)
	}
}

func TestMemoryBackend(t *testing.T) {
	p, err := NewPool(Options{Backend: "memory", URL: NewEndpoint("never used")})
	if err != nil {
		t.Fatal(err)
	}
	st, err := p.Store(testEntry, "ragstack")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	s := scoped(t, `{"year": 2025}`, true, tset{"acme"})
	if r, err := st.Search(ctx, "q", 5, s); err != nil || len(r.Hits) != 0 || r.Hits == nil {
		t.Fatal(r, err)
	}
	if n, err := st.CountTenants(ctx, s); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	if pg, err := st.ListDocuments(ctx, s, 10, EncodeCursor("d")); err != nil || len(pg.Documents) != 0 || pg.NextCursor != "" {
		t.Fatal(pg, err)
	}
	if _, err := st.ListDocuments(ctx, s, 10, "Z"); !errors.Is(err, ErrMalformedCursor) {
		t.Fatal(err)
	}
	if g, err := st.SymbolGlossaries(ctx, []string{"c"}, s, 0); err != nil || len(g) != 0 {
		t.Fatal(g, err)
	}
	if st.Probe(ctx) != nil || st.Index() != "ragstack" {
		t.Fatal("probe/index")
	}
}

func TestProbe(t *testing.T) {
	rec := newRecorder(t)
	st := storeAt(t, rec.URL, "ragstack", 0, true)
	if err := st.Probe(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := rec.one(t)
	if got.Method != "GET" || got.Path != "/" || got.Body != "" || got.ContentType != nil {
		t.Fatalf("%+v", got)
	}
}

func TestFormatters(t *testing.T) {
	for f, want := range map[float64]string{
		1e16: "1e+16", 1234567890123456: "1234567890123456.0", 0.0001: "0.0001", 1e-05: "1e-05",
		2025: "2025.0", 0.1: "0.1", 1.5e300: "1.5e+300", 123456789.123456789: "123456789.12345679",
		math.Inf(1): "inf",
	} {
		if got := pyFloatRepr(f); got != want {
			t.Errorf("repr(%v) = %q, want %q", f, got, want)
		}
	}
	if pyFloatRepr(math.Copysign(0, -1)) != "-0.0" {
		t.Error("repr(-0.0)")
	}
	if normBoost(math.NaN()) != 0 || normBoost(-2) != 0 || formatG(math.Inf(1)) != "inf" {
		t.Fatal("boost normalisation")
	}
	if pyStr(nil) != "None" || pyStr(true) != "True" {
		t.Fatal("pyStr")
	}
}
