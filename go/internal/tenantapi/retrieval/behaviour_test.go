package retrieval

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ragstack/ragstack/internal/tenantapi/filters"
	"github.com/ragstack/ragstack/internal/tenantapi/rerank"
	"github.com/ragstack/ragstack/internal/tenantapi/text"
	"github.com/ragstack/ragstack/internal/tenantapi/vector"
	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

// funcVector / funcText / funcEmbed are fakes driven by closures, recording
// the scope they were handed.
type funcVector struct {
	search func(ctx context.Context) ([]vector.ScoredChunk, error)
	get    func(ctx context.Context, ids []string) ([]vector.Chunk, error)
	mu     sync.Mutex
	scopes []filters.Scoped
}

func (f *funcVector) Search(ctx context.Context, s filters.Scoped, q vector.Query) ([]vector.ScoredChunk, error) {
	f.mu.Lock()
	f.scopes = append(f.scopes, s)
	f.mu.Unlock()
	return f.search(ctx)
}

func (f *funcVector) GetChunks(ctx context.Context, s filters.Scoped, ids []string) ([]vector.Chunk, error) {
	f.mu.Lock()
	f.scopes = append(f.scopes, s)
	f.mu.Unlock()
	if f.get == nil {
		return nil, nil
	}
	return f.get(ctx, ids)
}

type funcText struct {
	search func(ctx context.Context) (text.SearchResult, error)
	mu     sync.Mutex
	scopes []filters.Scoped
	calls  atomic.Int32
}

func (f *funcText) Search(ctx context.Context, q string, k int, s filters.Scoped) (text.SearchResult, error) {
	f.calls.Add(1)
	f.mu.Lock()
	f.scopes = append(f.scopes, s)
	f.mu.Unlock()
	return f.search(ctx)
}

func (f *funcText) SymbolGlossaries(ctx context.Context, ids []string, s filters.Scoped, _ time.Duration) (map[text.GlossaryKey]string, error) {
	f.mu.Lock()
	f.scopes = append(f.scopes, s)
	f.mu.Unlock()
	out := map[text.GlossaryKey]string{}
	for _, id := range ids {
		out[text.GlossaryKey{Tenant: "t1", ChunkID: id}] = "g-" + id
	}
	return out, nil
}

type funcEmbed struct {
	fn    func(ctx context.Context) ([]float64, error)
	calls atomic.Int32
}

func (f *funcEmbed) EmbedQuery(ctx context.Context, q string) ([]float64, error) {
	f.calls.Add(1)
	if f.fn == nil {
		return []float64{1}, nil
	}
	return f.fn(ctx)
}

func vhits(ids ...string) []vector.ScoredChunk {
	out := make([]vector.ScoredChunk, len(ids))
	for i, id := range ids {
		out[i] = vector.ScoredChunk{Chunk: vector.Chunk{ID: id, DocID: "d-" + id, Content: "c-" + id,
			Metadata: map[string]any{"tenant_id": "t1"}}}
	}
	return out
}

func thits(ids ...string) text.SearchResult {
	var r text.SearchResult
	for _, id := range ids {
		r.Hits = append(r.Hits, text.Hit{ChunkID: id, DocID: "d-" + id, Content: "c-" + id,
			Metadata: map[string]any{"tenant_id": "t1"}})
	}
	return r
}

func okVector(ids ...string) func(context.Context) ([]vector.ScoredChunk, error) {
	return func(context.Context) ([]vector.ScoredChunk, error) { return vhits(ids...), nil }
}

func okText(ids ...string) func(context.Context) (text.SearchResult, error) {
	return func(context.Context) (text.SearchResult, error) { return thits(ids...), nil }
}

// blockVector waits for the context, recording that it saw the cancel.
func blockVector(saw *atomic.Bool) func(context.Context) ([]vector.ScoredChunk, error) {
	return func(ctx context.Context) ([]vector.ScoredChunk, error) {
		<-ctx.Done()
		saw.Store(true)
		return nil, &vector.Error{Kind: vector.KindCanceled, Op: "search"}
	}
}

func blockText(saw *atomic.Bool) func(context.Context) (text.SearchResult, error) {
	return func(ctx context.Context) (text.SearchResult, error) {
		<-ctx.Done()
		saw.Store(true)
		return text.SearchResult{}, ctx.Err()
	}
}

func newR(t *testing.T, mutate func(*Config)) *Retriever {
	t.Helper()
	cfg := Config{RRFK: 60, CandidateMultiplier: 2, RerankCandidates: 50, Logger: quietLog}
	if mutate != nil {
		mutate(&cfg)
	}
	r, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func oneColl(t *testing.T, v *funcVector, x *funcText, e *funcEmbed) Collection {
	if e == nil {
		e = &funcEmbed{}
	}
	return Collection{ID: "c1", Vector: v, Text: x, Embedder: e, Scope: mustScope(t, "c1", "t1", "public")}
}

func ids(res Result) []string {
	var out []string
	for _, s := range res.Sources {
		out = append(out, s.ChunkID)
	}
	return out
}

func TestLegsRunConcurrently(t *testing.T) {
	var inFlight, peak atomic.Int32
	both := make(chan struct{})
	var once sync.Once
	enter := func() {
		if inFlight.Add(1) == 2 {
			once.Do(func() { close(both) })
		}
		if n := inFlight.Load(); n > peak.Load() {
			peak.Store(n)
		}
	}
	wait := func(ctx context.Context) error {
		select {
		case <-both:
			return nil
		case <-time.After(2 * time.Second):
			return errors.New("the other leg never started: legs are serial")
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	v := &funcVector{search: func(ctx context.Context) ([]vector.ScoredChunk, error) {
		enter()
		defer inFlight.Add(-1)
		if err := wait(ctx); err != nil {
			return nil, err
		}
		return vhits("a", "b"), nil
	}}
	x := &funcText{search: func(ctx context.Context) (text.SearchResult, error) {
		enter()
		defer inFlight.Add(-1)
		if err := wait(ctx); err != nil {
			return text.SearchResult{}, err
		}
		return thits("b", "c"), nil
	}}
	noLeak(t, func() {
		res, err := newR(t, nil).Retrieve(context.Background(), Request{Query: "q", TopK: 3, Mode: wire.ModeHybrid,
			Collections: []Collection{oneColl(t, v, x, nil)}})
		if err != nil {
			t.Fatal(err)
		}
		if got := ids(res); !reflect.DeepEqual(got, []string{"b", "a", "c"}) {
			t.Fatalf("fused order %v", got)
		}
	})
	if peak.Load() != 2 {
		t.Fatalf("peak legs in flight = %d, want 2", peak.Load())
	}
}

func TestParityVectorFailureCancelsText(t *testing.T) {
	var sawCancel atomic.Bool
	verr := &vector.Error{Kind: vector.KindUnreachable, Op: "search", Collection: "phys"}
	v := &funcVector{search: func(context.Context) ([]vector.ScoredChunk, error) { return nil, verr }}
	x := &funcText{search: blockText(&sawCancel)}
	noLeak(t, func() {
		start := time.Now()
		_, err := newR(t, nil).Retrieve(context.Background(), Request{Query: "q", TopK: 3, Mode: wire.ModeHybrid,
			Collections: []Collection{oneColl(t, v, x, nil)}})
		var le *LegError
		var ve *vector.Error
		if !errors.As(err, &le) || le.Leg != LegVector || !errors.As(err, &ve) || ve.Reason() != "unreachable" {
			t.Fatalf("err = %T %v", err, err)
		}
		if time.Since(start) > time.Second {
			t.Fatal("not prompt")
		}
	})
	if !sawCancel.Load() {
		t.Fatal("the text leg was not cancelled")
	}
}

func TestParityTextFailureCancelsVectorChain(t *testing.T) {
	for _, stage := range []string{"embed", "search"} {
		t.Run(stage, func(t *testing.T) {
			var sawCancel atomic.Bool
			terr := &text.Error{Kind: text.KindTimeout}
			v := &funcVector{search: blockVector(&sawCancel)}
			e := &funcEmbed{}
			if stage == "embed" {
				v = &funcVector{search: okVector("a")}
				e.fn = func(ctx context.Context) ([]float64, error) {
					<-ctx.Done()
					sawCancel.Store(true)
					return nil, ctx.Err()
				}
			}
			x := &funcText{search: func(context.Context) (text.SearchResult, error) { return text.SearchResult{}, terr }}
			noLeak(t, func() {
				_, err := newR(t, nil).Retrieve(context.Background(), Request{Query: "q", TopK: 3, Mode: wire.ModeHybrid,
					Collections: []Collection{oneColl(t, v, x, e)}})
				var le *LegError
				var te *text.Error
				if !errors.As(err, &le) || le.Leg != LegText || !errors.As(err, &te) || !te.Unavailable() {
					t.Fatalf("err = %T %v", err, err)
				}
			})
			if !sawCancel.Load() {
				t.Fatal("the vector chain was not cancelled")
			}
		})
	}
}

func TestParityEmbedFailureIsVectorLeg(t *testing.T) {
	var sawCancel atomic.Bool
	e := &funcEmbed{fn: func(context.Context) ([]float64, error) { return nil, errors.New("embedder down") }}
	v := &funcVector{search: okVector("a")}
	x := &funcText{search: blockText(&sawCancel)}
	_, err := newR(t, nil).Retrieve(context.Background(), Request{Query: "q", TopK: 3, Mode: wire.ModeHybrid,
		Collections: []Collection{oneColl(t, v, x, e)}})
	var le *LegError
	if !errors.As(err, &le) || le.Leg != LegVector || !strings.Contains(err.Error(), "embedder down") {
		t.Fatalf("err = %v", err)
	}
	if !sawCancel.Load() {
		t.Fatal("text leg not cancelled")
	}
}

func TestDeadline(t *testing.T) {
	var a, b atomic.Bool
	v := &funcVector{search: blockVector(&a)}
	x := &funcText{search: blockText(&b)}
	for _, partial := range []bool{false, true} {
		noLeak(t, func() {
			ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			start := time.Now()
			_, err := newR(t, func(c *Config) { c.PartialLegs = partial }).Retrieve(ctx, Request{Query: "q", TopK: 3,
				Mode: wire.ModeHybrid, Collections: []Collection{oneColl(t, v, x, nil)}})
			var rc *RequestCanceledError
			if !errors.Is(err, context.DeadlineExceeded) || !errors.As(err, &rc) {
				t.Fatalf("partial=%v: err = %T %v", partial, err, err)
			}
			if d := time.Since(start); d > time.Second {
				t.Fatalf("returned after %v", d)
			}
		})
	}
}

func TestPartialLegsDeadlineAnswersFromFinishedLeg(t *testing.T) {
	var saw atomic.Bool
	v := &funcVector{search: blockVector(&saw)}
	v.search = func(ctx context.Context) ([]vector.ScoredChunk, error) {
		<-ctx.Done()
		return nil, &vector.Error{Kind: vector.KindTimeout, Op: "search"}
	}
	x := &funcText{search: okText("t1", "t2")}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	// Nothing after the legs needs the context (no rerank, no expansion).
	res, err := newR(t, func(c *Config) { c.PartialLegs = true }).Retrieve(ctx, Request{Query: "q", TopK: 3,
		Mode: wire.ModeHybrid, Collections: []Collection{oneColl(t, v, x, nil)}})
	if err != nil {
		t.Fatal(err)
	}
	want := []wire.DegradedEntry{{Component: ComponentVector, Reason: "timeout"}}
	if !reflect.DeepEqual(res.Degraded, want) || !reflect.DeepEqual(ids(res), []string{"t1", "t2"}) {
		t.Fatalf("degraded %v, ids %v", res.Degraded, ids(res))
	}
}

func TestCancellation(t *testing.T) {
	var a, b atomic.Bool
	v := &funcVector{search: blockVector(&a)}
	x := &funcText{search: blockText(&b)}
	noLeak(t, func() {
		ctx, cancel := context.WithCancel(context.Background())
		go func() { time.Sleep(20 * time.Millisecond); cancel() }()
		_, err := newR(t, func(c *Config) { c.PartialLegs = true }).Retrieve(ctx, Request{Query: "q", TopK: 3,
			Mode: wire.ModeHybrid, Multi: true, Collections: []Collection{
				oneColl(t, v, x, nil), {ID: "c2", Vector: v, Text: x, Embedder: &funcEmbed{}, Scope: mustScope(t, "c2", "t1")}}})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %T %v", err, err)
		}
	})
	if !a.Load() || !b.Load() {
		t.Fatal("legs did not see the cancel")
	}
}

func TestPanicInLegIsAnError(t *testing.T) {
	var saw atomic.Bool
	v := &funcVector{search: func(context.Context) ([]vector.ScoredChunk, error) { panic("boom in qdrant decode") }}
	x := &funcText{search: blockText(&saw)}
	for _, partial := range []bool{false, true} {
		saw.Store(false)
		noLeak(t, func() {
			_, err := newR(t, func(c *Config) { c.PartialLegs = partial }).Retrieve(context.Background(), Request{Query: "q",
				TopK: 3, Mode: wire.ModeHybrid, Collections: []Collection{oneColl(t, v, x, nil)}})
			var pe *PanicError
			if !errors.As(err, &pe) || !strings.Contains(pe.Value, "boom in qdrant decode") {
				t.Fatalf("partial=%v: err = %T %v", partial, err, err)
			}
		})
		if !saw.Load() {
			t.Fatalf("partial=%v: text leg not cancelled after the panic", partial)
		}
	}
	// A panic in the expansion goroutines of a multi-collection request.
	vp := &funcVector{search: okVector("a"), get: func(context.Context, []string) ([]vector.Chunk, error) { panic("get") }}
	src := vhits("a")
	src[0].Chunk.Metadata = map[string]any{"tenant_id": "t1", "next_chunk_id": "b"}
	vp.search = func(context.Context) ([]vector.ScoredChunk, error) { return src, nil }
	noLeak(t, func() {
		_, err := newR(t, nil).Retrieve(context.Background(), Request{Query: "q", TopK: 3, Mode: wire.ModeVector,
			Multi: true, ContextWindow: 1, Collections: []Collection{
				{ID: "c1", Vector: vp, Embedder: &funcEmbed{}, Scope: mustScope(t, "c1", "t1")},
				{ID: "c2", Vector: vp, Embedder: &funcEmbed{}, Scope: mustScope(t, "c2", "t1")}}})
		var pe *PanicError
		if !errors.As(err, &pe) {
			t.Fatalf("err = %T %v", err, err)
		}
	})
}

func TestPartialLegs(t *testing.T) {
	vdown := func(context.Context) ([]vector.ScoredChunk, error) {
		return nil, &vector.Error{Kind: vector.KindUnreachable, Op: "search"}
	}
	tdown := func(context.Context) (text.SearchResult, error) {
		return text.SearchResult{}, &text.Error{Kind: text.KindTimeout}
	}
	run := func(partial bool, mode string, v *funcVector, x *funcText, colls int) (Result, error) {
		var cs []Collection
		for i := 0; i < colls; i++ {
			id := "c" + string(rune('1'+i))
			cs = append(cs, Collection{ID: id, Vector: v, Text: x, Embedder: &funcEmbed{}, Scope: mustScope(t, id, "t1")})
		}
		return newR(t, func(c *Config) { c.PartialLegs = partial }).Retrieve(context.Background(), Request{
			Query: "q", TopK: 3, Mode: mode, Multi: colls > 1, Collections: cs})
	}
	t.Run("vector down", func(t *testing.T) {
		res, err := run(true, wire.ModeHybrid, &funcVector{search: vdown}, &funcText{search: okText("x", "y")}, 1)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(res.Degraded, []wire.DegradedEntry{{Component: "vector", Reason: "unreachable"}}) ||
			!reflect.DeepEqual(ids(res), []string{"x", "y"}) {
			t.Fatalf("%v %v", res.Degraded, ids(res))
		}
		// RRF over the surviving leg alone: rank scores 1/61, 1/62.
		if res.Sources[0].Score != 1.0/61 || res.Sources[1].Score != 1.0/62 {
			t.Fatalf("scores %v %v", res.Sources[0].Score, res.Sources[1].Score)
		}
	})
	t.Run("text down", func(t *testing.T) {
		res, err := run(true, wire.ModeHybrid, &funcVector{search: okVector("a")}, &funcText{search: tdown}, 1)
		if err != nil || !reflect.DeepEqual(res.Degraded, []wire.DegradedEntry{{Component: "text", Reason: "timeout"}}) {
			t.Fatalf("%v %v", err, res.Degraded)
		}
	})
	t.Run("parity fails", func(t *testing.T) {
		if _, err := run(false, wire.ModeHybrid, &funcVector{search: vdown}, &funcText{search: okText("x")}, 1); err == nil {
			t.Fatal("parity mode answered around a failed leg")
		}
	})
	t.Run("both down", func(t *testing.T) {
		if _, err := run(true, wire.ModeHybrid, &funcVector{search: vdown}, &funcText{search: tdown}, 1); err == nil {
			t.Fatal("both legs down answered")
		}
	})
	t.Run("single-leg mode", func(t *testing.T) {
		if _, err := run(true, wire.ModeVector, &funcVector{search: vdown}, &funcText{search: okText("x")}, 1); err == nil {
			t.Fatal("vector mode answered without its only leg")
		}
	})
	t.Run("not degradable", func(t *testing.T) {
		bad := func(context.Context) ([]vector.ScoredChunk, error) {
			return nil, &vector.Error{Kind: vector.KindBadRequest, Op: "search"}
		}
		if _, err := run(true, wire.ModeHybrid, &funcVector{search: bad}, &funcText{search: okText("x")}, 1); err == nil {
			t.Fatal("a refused (400) search was answered around")
		}
		scopeErr := func(context.Context) ([]vector.ScoredChunk, error) { return nil, filters.ErrUnscoped }
		if _, err := run(true, wire.ModeHybrid, &funcVector{search: scopeErr}, &funcText{search: okText("x")}, 1); !errors.Is(err, filters.ErrUnscoped) {
			t.Fatalf("scope error: %v", err)
		}
	})
	t.Run("multi once per component", func(t *testing.T) {
		res, err := run(true, wire.ModeHybrid, &funcVector{search: vdown}, &funcText{search: okText("x")}, 3)
		if err != nil || len(res.Degraded) != 1 || res.Degraded[0].Component != "vector" {
			t.Fatalf("%v %v", err, res.Degraded)
		}
	})
}

func TestModesSkipLegs(t *testing.T) {
	for _, mode := range []string{wire.ModeBM25, wire.ModeVector, wire.ModeHybrid} {
		var vcalls atomic.Int32
		v := &funcVector{search: func(context.Context) ([]vector.ScoredChunk, error) { vcalls.Add(1); return vhits("a"), nil }}
		x := &funcText{search: okText("b")}
		e := &funcEmbed{}
		res, err := newR(t, nil).Retrieve(context.Background(), Request{Query: "q", TopK: 5, Mode: mode,
			Collections: []Collection{oneColl(t, v, x, e)}})
		if err != nil {
			t.Fatal(err)
		}
		wantV, wantT := mode != wire.ModeBM25, mode != wire.ModeVector
		if (e.calls.Load() > 0) != wantV || (vcalls.Load() > 0) != wantV || (x.calls.Load() > 0) != wantT {
			t.Fatalf("%s: embed %d vector %d text %d", mode, e.calls.Load(), vcalls.Load(), x.calls.Load())
		}
		// A single leg is still fused: scores are RRF ranks, not store scores.
		if res.Sources[0].Score != 1.0/61 {
			t.Fatalf("%s: score %v", mode, res.Sources[0].Score)
		}
	}
}

// The scope each store call receives is exactly the one the caller built,
// per collection, for both legs, the glossary lookup and context expansion.
func TestScopePassedThroughUnchanged(t *testing.T) {
	expr, err := filters.Parse([]byte(`{"year": 2020}`))
	if err != nil {
		t.Fatal(err)
	}
	s1, _ := expr.WithExcludeBoilerplate().Scope(readable{"c1", []string{"t1", "public"}})
	s2, _ := expr.Scope(readable{"c2", []string{"t1", "public", "owner9"}})
	mk := func() (*funcVector, *funcText) {
		src := vhits("a")
		src[0].Chunk.Metadata = map[string]any{"tenant_id": "t1", "year": 2020, "next_chunk_id": "n"}
		v := &funcVector{search: func(context.Context) ([]vector.ScoredChunk, error) { return src, nil },
			get: func(context.Context, []string) ([]vector.Chunk, error) { return nil, nil }}
		th := thits("a")
		th.Hits[0].Metadata = src[0].Chunk.Metadata // BM25's copy wins the fusion
		return v, &funcText{search: func(context.Context) (text.SearchResult, error) { return th, nil }}
	}
	v1, x1 := mk()
	v2, x2 := mk()
	_, err = newR(t, func(c *Config) { c.GlossaryTimeout = time.Second }).Retrieve(context.Background(), Request{
		Query: "q", TopK: 2, Mode: wire.ModeHybrid, Multi: true, ContextWindow: 1, IncludeSymbolGlossary: true,
		Reranker: &FakeReranker{include: true},
		Collections: []Collection{
			{ID: "c1", Vector: v1, Text: x1, Embedder: &funcEmbed{}, Scope: s1},
			{ID: "c2", Vector: v2, Text: x2, Embedder: &funcEmbed{}, Scope: s2},
		}})
	if err != nil {
		t.Fatal(err)
	}
	check := func(name string, got []filters.Scoped, want filters.Scoped, n int) {
		if len(got) < n {
			t.Fatalf("%s: %d calls, want >= %d", name, len(got), n)
		}
		for _, g := range got {
			if !reflect.DeepEqual(g, want) {
				t.Fatalf("%s: a store call got a different scope", name)
			}
		}
	}
	check("c1 vector (search + get_chunks)", v1.scopes, s1, 2)
	check("c2 vector (search + get_chunks)", v2.scopes, s2, 2)
	check("c1 text (search + glossary)", x1.scopes, s1, 1)
	check("c2 text (search + glossary)", x2.scopes, s2, 1)
}

func TestContextExpansionScope(t *testing.T) {
	// Sources a (t1) and c (t1); a's next is b (foreign tenant: the store
	// wrongly returns it), c's prev is a (a source: walked through, not
	// attached), c's next is d (t1) whose next is e (missing).
	chunk := func(id, tenant, prev, next string) vector.Chunk {
		md := map[string]any{"tenant_id": tenant}
		if prev != "" {
			md["prev_chunk_id"] = prev
		}
		if next != "" {
			md["next_chunk_id"] = next
		}
		return vector.Chunk{ID: id, DocID: "doc", Content: "text " + id, Metadata: md}
	}
	all := map[string]vector.Chunk{
		"a": chunk("a", "t1", "z", "b"), "b": chunk("b", "t2", "a", "c"), "c": chunk("c", "t1", "a", "d"),
		"d": chunk("d", "t1", "c", "e"), "z": chunk("z", "public", "", "a"),
	}
	var gets [][]string
	v := &funcVector{
		search: func(context.Context) ([]vector.ScoredChunk, error) {
			return []vector.ScoredChunk{{Chunk: all["a"]}, {Chunk: all["c"]}}, nil
		},
		get: func(_ context.Context, ids []string) ([]vector.Chunk, error) {
			gets = append(gets, ids)
			var out []vector.Chunk
			for _, id := range ids {
				if c, ok := all[id]; ok {
					out = append(out, c)
				}
			}
			return out, nil
		},
	}
	res, err := newR(t, nil).Retrieve(context.Background(), Request{Query: "q", TopK: 2, Mode: wire.ModeVector,
		ContextWindow: 3, Collections: []Collection{{ID: "c1", Vector: v, Embedder: &funcEmbed{}, Scope: mustScope(t, "c1", "t1", "public")}}})
	if err != nil {
		t.Fatal(err)
	}
	wantGets := [][]string{{"z", "b", "d"}, {"e"}}
	if !reflect.DeepEqual(gets, wantGets) {
		t.Fatalf("get_chunks batches %v, want %v", gets, wantGets)
	}
	ctxOf := map[string][]wire.ContextChunk{}
	for _, s := range res.Sources {
		ctxOf[s.ChunkID] = s.Context
	}
	wantA := []wire.ContextChunk{{ChunkID: "z", Position: -1, Content: "text z"}}
	wantC := []wire.ContextChunk{{ChunkID: "z", Position: -2, Content: "text z"}, {ChunkID: "d", Position: 1, Content: "text d"}}
	if !reflect.DeepEqual(ctxOf["a"], wantA) || !reflect.DeepEqual(ctxOf["c"], wantC) {
		t.Fatalf("context a=%v c=%v", ctxOf["a"], ctxOf["c"])
	}
}

func TestRerankPaths(t *testing.T) {
	base := func(r rerank.Reranker, required bool, rerankFlag *bool) (Result, error) {
		v := &funcVector{search: okVector("a", "b", "c")}
		x := &funcText{search: okText("c", "b")}
		return newR(t, nil).Retrieve(context.Background(), Request{Query: "q", TopK: 2, Mode: wire.ModeHybrid,
			Reranker: r, RerankRequired: required, Rerank: rerankFlag, Collections: []Collection{oneColl(t, v, x, nil)}})
	}
	no := false
	t.Run("applied", func(t *testing.T) {
		fr := &FakeReranker{model: "m1"}
		res, err := base(fr, false, nil)
		if err != nil || res.RerankerModel != "m1" || len(res.Degraded) != 0 || len(res.Sources) != 2 {
			t.Fatalf("%v %+v", err, res)
		}
		if res.Sources[0].Score != passageScore(res.Sources[0].Content) {
			t.Fatal("score is not the rerank score")
		}
	})
	t.Run("skipped by rerank=false", func(t *testing.T) {
		cl := newCalls()
		res, err := base(&FakeReranker{model: "m1", calls: cl}, false, &no)
		if err != nil || res.RerankerModel != "" || len(cl.passages) != 0 {
			t.Fatalf("%v %+v", err, res)
		}
	})
	t.Run("optional failure degrades", func(t *testing.T) {
		res, err := base(&FakeReranker{model: "m1", fail: "connect"}, false, nil)
		want := []wire.DegradedEntry{{Component: wire.ComponentRerank, Reason: "ConnectError: boom"}}
		if err != nil || !reflect.DeepEqual(res.Degraded, want) || res.RerankerModel != "" || res.RerankVerdict.State != wire.StateDown {
			t.Fatalf("%v %+v", err, res)
		}
		if !reflect.DeepEqual(ids(res), []string{"c", "b"}) { // the fused order
			t.Fatalf("order %v", ids(res))
		}
	})
	t.Run("required failure is an error", func(t *testing.T) {
		_, err := base(&FakeReranker{model: "m1", fail: "connect"}, true, nil)
		var ue *rerank.UnavailableError
		if !errors.As(err, &ue) {
			t.Fatalf("err = %T %v", err, err)
		}
	})
	t.Run("strict success", func(t *testing.T) {
		res, err := base(&FakeReranker{model: "m1"}, true, nil)
		if err != nil || res.RerankerModel != "m1" || len(res.Degraded) != 0 {
			t.Fatalf("%v %+v", err, res)
		}
	})
	t.Run("required without reranker", func(t *testing.T) {
		_, err := base(nil, true, nil)
		var re *rerank.RequestError
		if !errors.As(err, &re) || re.Status != 400 {
			t.Fatalf("err = %v", err)
		}
	})
}

// A scope made for another collection (or for none) never reaches a store:
// the request is refused before any I/O, single and multi, in every mode.
func TestScopeOfAnotherCollectionIsRefused(t *testing.T) {
	var calls atomic.Int32
	v := &funcVector{search: func(context.Context) ([]vector.ScoredChunk, error) { calls.Add(1); return vhits("a"), nil },
		get: func(context.Context, []string) ([]vector.Chunk, error) { calls.Add(1); return nil, nil }}
	x := &funcText{search: func(context.Context) (text.SearchResult, error) { calls.Add(1); return thits("a"), nil }}
	e := &funcEmbed{}
	other := mustScope(t, "c2", "t1", "public", "owner-of-c2")
	for _, mode := range []string{wire.ModeHybrid, wire.ModeVector, wire.ModeBM25} {
		for name, req := range map[string]Request{
			"single":               {Collections: []Collection{{ID: "c1", Vector: v, Text: x, Embedder: e, Scope: other}}},
			"single without an id": {Collections: []Collection{{Vector: v, Text: x, Embedder: e, Scope: other}}},
			"multi, second member": {Multi: true, Collections: []Collection{
				{ID: "c2", Vector: v, Text: x, Embedder: e, Scope: other},
				{ID: "c1", Vector: v, Text: x, Embedder: e, Scope: other}}},
			"zero scope": {Collections: []Collection{{ID: "c1", Vector: v, Text: x, Embedder: e}}},
		} {
			req.Query, req.TopK, req.Mode, req.ContextWindow = "q", 3, mode, 1
			_, err := newR(t, nil).Retrieve(context.Background(), req)
			want := filters.ErrWrongCollection
			if name == "zero scope" {
				want = filters.ErrUnscoped
			}
			if !errors.Is(err, ErrInvalidRequest) || !errors.Is(err, want) {
				t.Errorf("%s %s: err = %v", mode, name, err)
			}
		}
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("%d store calls were made with a scope of another collection", n)
	}
}

func TestRequestChecks(t *testing.T) {
	if _, err := New(Config{RRFK: 60, CandidateMultiplier: 2, DemoteBoilerplate: true}); err == nil {
		t.Fatal("demotion without a classifier accepted")
	}
	r := newR(t, nil)
	c := oneColl(t, &funcVector{search: okVector()}, &funcText{search: okText()}, nil)
	_, err := r.Retrieve(context.Background(), Request{Query: "q", TopK: 1, Mode: wire.ModeHybrid, Multi: true,
		Collections: []Collection{c, c}})
	var re *RequestError
	if !errors.As(err, &re) || re.Status != 422 || re.Detail != "collections: two ids resolve to the same collection" {
		t.Fatalf("err = %v", err)
	}
	if _, err := r.Retrieve(context.Background(), Request{Query: "q", TopK: 0, Collections: []Collection{c}}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("top_k 0: %v", err)
	}
	if _, err := r.Retrieve(context.Background(), Request{Query: "q", TopK: 1, Collections: []Collection{c, c}}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("two collections on the single path: %v", err)
	}
}
