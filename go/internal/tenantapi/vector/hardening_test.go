package vector

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ragstack/ragstack/internal/settings"
)

// allOps runs every call that reaches the store against coll / pool.
func allOps(p *Pool, coll Collection, t *testing.T) map[string]func() error {
	ctx := context.Background()
	s := scopeOf(t, "acme")
	return map[string]func() error{
		"search": func() error {
			_, err := coll.Search(ctx, s, Query{Vector: []float64{0.5}, TopK: 3})
			return err
		},
		"retrieve": func() error { _, err := coll.GetChunks(ctx, s, []string{"c1"}); return err },
		"count":    func() error { _, err := coll.CountTenants(ctx, s); return err },
		"info":     func() error { _, err := coll.Info(ctx); return err },
		"health":   func() error { return p.Healthcheck(ctx) },
	}
}

// Finding 1: a 3xx is never followed (the api-key, vector and filter would
// go to the Location host, and a 302/303 would turn the scoped POST into an
// unfiltered GET) and is a store error, never decoded.
func TestRedirectsAreNotFollowed(t *testing.T) {
	var other atomic.Int64
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		other.Add(1)
		w.Header().Set("Content-Type", "application/json")
		// What a hostile host would answer: points of another tenant.
		io.WriteString(w, `{"result":{"points":[{"id":"x","score":1,"payload":{"chunk_id":"leak","tenant_id":"acme"}}],"count":1,"status":"green"}}`)
	}))
	t.Cleanup(elsewhere.Close)
	for _, code := range []int{301, 302, 303, 307, 308} {
		code := code
		store := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body)
			w.Header().Set("Location", elsewhere.URL+r.URL.RequestURI())
			w.WriteHeader(code)
		}))
		t.Cleanup(store.Close)
		p := newTestPool(t, Config{URL: store.URL, APIKey: settings.NewHidden("sekrit-key")})
		coll, _ := p.Collection(testEntry, "c")
		for op, call := range allOps(p, coll, t) {
			err := call()
			var e *Error
			if !asError(err, &e) || e.Kind != KindUpstream || e.Status != code || !errors.Is(err, ErrUpstream) || e.Reason() != "error" {
				t.Errorf("%d %s: got %v", code, op, err)
			}
			if err != nil && strings.Contains(err.Error(), "sekrit") {
				t.Errorf("%d %s: key in error text", code, op)
			}
		}
	}
	if n := other.Load(); n != 0 {
		t.Fatalf("redirect target received %d requests", n)
	}
}

func TestDefaultTransportBounds(t *testing.T) {
	p := newTestPool(t, Config{URL: "http://127.0.0.1:1", Timeout: 30 * time.Second})
	tr, ok := p.def.client.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("transport %T", p.def.client.Transport)
	}
	if tr.ResponseHeaderTimeout != 30*time.Second || tr.MaxConnsPerHost != maxConnsPerHost || tr.MaxIdleConnsPerHost != maxIdleConnsPerHost {
		t.Errorf("bounds: header %v conns %d idle %d", tr.ResponseHeaderTimeout, tr.MaxConnsPerHost, tr.MaxIdleConnsPerHost)
	}
	if p.def.client.CheckRedirect == nil {
		t.Error("redirects followed")
	}
	p0 := newTestPool(t, Config{URL: "http://127.0.0.1:1"})
	if p0.def.timeout != DefaultTimeout || DefaultTimeout != 5*time.Second {
		t.Errorf("zero Timeout -> %v, want %v", p0.def.timeout, DefaultTimeout)
	}
}

// Finding 2: a store that never answers cannot block a call whose context
// has no deadline, even with Timeout 0.
func TestNoDeadlineStillBounded(t *testing.T) {
	old := defaultTimeout
	defaultTimeout = 100 * time.Millisecond
	t.Cleanup(func() { defaultTimeout = old })
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(func() { close(release); srv.Close() })
	p := newTestPool(t, Config{URL: srv.URL}) // Timeout 0, Transport default
	coll, _ := p.Collection(testEntry, "c")
	for op, call := range allOps(p, coll, t) {
		done := make(chan error, 1)
		go func() { done <- call() }()
		select {
		case err := <-done:
			if !errors.Is(err, ErrTimeout) || !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("%s: got %v", op, err)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("%s: blocked with no deadline", op)
		}
	}
}

// The caller's earlier deadline still wins over the configured timeout.
func TestCallerDeadlineEarlierWins(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(func() { close(release); srv.Close() })
	p := newTestPool(t, Config{URL: srv.URL, Timeout: time.Minute})
	coll, _ := p.Collection(testEntry, "c")
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := coll.Info(ctx); !errors.Is(err, ErrTimeout) {
		t.Fatalf("got %v", err)
	}
	if el := time.Since(start); el > 3*time.Second {
		t.Fatalf("took %v", el)
	}
}

// endless is a reply body that never ends; it counts what was read.
type endless struct{ n atomic.Int64 }

func (e *endless) Read(b []byte) (int, error) {
	for i := range b {
		b[i] = ' '
	}
	e.n.Add(int64(len(b)))
	return len(b), nil
}
func (e *endless) Close() error { return nil }

type bodyTransport struct {
	status int
	body   *endless
	length int64
}

func (bt bodyTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		io.Copy(io.Discard, r.Body)
		r.Body.Close()
	}
	return &http.Response{StatusCode: bt.status, Header: http.Header{}, Body: bt.body, ContentLength: bt.length, Request: r}, nil
}

// Finding 3: status before body; a non-2xx body is read only up to a small
// bound; a 2xx body over the cap is a typed error, not a truncation.
func TestReplySizeBounds(t *testing.T) {
	const capBytes = 1 << 20
	for _, tc := range []struct {
		status int
		length int64 // -1 = unknown (chunked)
		kind   Kind
		limit  int64 // max bytes the client may read
	}{
		{500, -1, KindUpstream, maxErrorBodyBytes + 64<<10},
		{503, 1 << 40, KindUpstream, maxErrorBodyBytes + 64<<10},
		{200, -1, KindReplyTooLarge, capBytes + 64<<10},
		{200, 1 << 40, KindReplyTooLarge, 0},
	} {
		body := &endless{}
		p := newTestPool(t, Config{URL: "http://store.invalid", MaxReplyBytes: capBytes,
			Transport: bodyTransport{status: tc.status, body: body, length: tc.length}})
		coll, _ := p.Collection(testEntry, "c")
		_, err := coll.Search(context.Background(), scopeOf(t, "acme"), Query{Vector: []float64{1}, TopK: 1})
		var e *Error
		if !asError(err, &e) || e.Kind != tc.kind || e.Status != tc.status {
			t.Errorf("%d/%d: got %v", tc.status, tc.length, err)
		}
		if tc.kind == KindReplyTooLarge && !errors.Is(err, ErrReplyTooLarge) {
			t.Errorf("%d: not ErrReplyTooLarge: %v", tc.status, err)
		}
		if n := body.n.Load(); n > tc.limit {
			t.Errorf("%d/%d: read %d bytes, limit %d", tc.status, tc.length, n, tc.limit)
		}
	}
}

// A 2xx just under the cap is read whole and decoded.
func TestReplyUnderCapDecodes(t *testing.T) {
	reply := `{"result":{"points":[]}}` + strings.Repeat(" ", 1000)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, reply) }))
	t.Cleanup(srv.Close)
	p := newTestPool(t, Config{URL: srv.URL, MaxReplyBytes: int64(len(reply))})
	coll, _ := p.Collection(testEntry, "c")
	if _, err := coll.Search(context.Background(), scopeOf(t, "acme"), Query{Vector: []float64{1}, TopK: 1}); err != nil {
		t.Fatal(err)
	}
	p = newTestPool(t, Config{URL: srv.URL, MaxReplyBytes: int64(len(reply)) - 1})
	coll, _ = p.Collection(testEntry, "c")
	if _, err := coll.Search(context.Background(), scopeOf(t, "acme"), Query{Vector: []float64{1}, TopK: 1}); !errors.Is(err, ErrReplyTooLarge) {
		t.Fatalf("one byte over: %v", err)
	}
	if _, err := NewPool(Config{URL: srv.URL, MaxReplyBytes: -1}); err == nil {
		t.Fatal("negative cap accepted")
	}
}

// Finding 4: names that are path segments or carry separators / controls.
func TestCollectionNameRefused(t *testing.T) {
	p := newTestPool(t, Config{URL: "http://127.0.0.1:1"})
	for _, name := range []string{"", ".", "..", "a/b", "/", "../x", `a\b`, "a\x00", "a\n", "\x7f", "a\u0085b", "a\xffb"} {
		if _, err := p.Collection(testEntry, name); !errors.Is(err, ErrInvalidArgument) {
			t.Errorf("%q: %v", name, err)
		}
	}
	for _, name := range []string{"ragstack_sfr_semantic_full", "open-access", "a.b", "...", "名前", "a b"} {
		if _, err := p.Collection(testEntry, name); err != nil {
			t.Errorf("%q refused: %v", name, err)
		}
	}
}

// Finding 5: strict decoding.
func TestStrictDecoding(t *testing.T) {
	ctx := context.Background()
	search := func(c Collection) error {
		_, err := c.Search(ctx, scopeOf(t, "acme"), Query{Vector: []float64{1}, TopK: 1})
		return err
	}
	count := func(c Collection) error { _, err := c.CountTenants(ctx, scopeOf(t, "acme")); return err }
	retrieve := func(c Collection) error { _, err := c.GetChunks(ctx, scopeOf(t, "acme"), []string{"c1"}); return err }
	info := func(c Collection) error { _, err := c.Info(ctx); return err }
	const okInfo = `"status":"green","optimizer_status":"ok","segments_count":1,"points_count":2,"indexed_vectors_count":2`
	for name, tc := range map[string]struct {
		reply string
		call  func(Collection) error
	}{
		"Result key":           {`{"Result":{"points":[]}}`, search},
		"Points key":           {`{"result":{"Points":[]}}`, search},
		"quoted score":         {`{"result":{"points":[{"id":"a","score":"0.5","payload":{}}]}}`, search},
		"Score key":            {`{"result":{"points":[{"id":"a","Score":0.5,"payload":{}}]}}`, search},
		"trailing object":      {`{"result":{"points":[]}} {}`, search},
		"trailing garbage":     {`{"result":{"points":[]}}x`, search},
		"retrieve trailing":    {`{"result":[]}]`, retrieve},
		"retrieve Result":      {`{"RESULT":[]}`, retrieve},
		"negative count":       {`{"result":{"count":-1}}`, count},
		"quoted count":         {`{"result":{"count":"5"}}`, count},
		"Count key":            {`{"result":{"Count":5}}`, count},
		"float count":          {`{"result":{"count":5.0}}`, count},
		"info no status":       {`{"result":{"optimizer_status":"ok","segments_count":1,"points_count":2,"indexed_vectors_count":2}}`, info},
		"info no optimizer":    {`{"result":{"status":"green","segments_count":1,"points_count":2,"indexed_vectors_count":2}}`, info},
		"info no segments":     {`{"result":{"status":"green","optimizer_status":"ok","points_count":2,"indexed_vectors_count":2}}`, info},
		"info no points":       {`{"result":{"status":"green","optimizer_status":"ok","segments_count":1,"indexed_vectors_count":2}}`, info},
		"info no indexed":      {`{"result":{"status":"green","optimizer_status":"ok","segments_count":1,"points_count":2}}`, info},
		"info Status key":      {`{"result":{"Status":"green","optimizer_status":"ok","segments_count":1,"points_count":2,"indexed_vectors_count":2}}`, info},
		"info quoted points":   {`{"result":{"status":"green","optimizer_status":"ok","segments_count":1,"points_count":"2","indexed_vectors_count":2}}`, info},
		"info negative points": {`{"result":{"status":"green","optimizer_status":"ok","segments_count":1,"points_count":-2,"indexed_vectors_count":2}}`, info},
		"info status not str":  {`{"result":{"status":1,"optimizer_status":"ok","segments_count":1,"points_count":2,"indexed_vectors_count":2}}`, info},
		"info trailing":        {`{"result":{` + okInfo + `}}{}`, info},
	} {
		_, coll := cannedPool(t, tc.reply)
		err := tc.call(coll)
		// An exact count reply that cannot be decoded is returned as
		// it is: only a timeout takes the estimate.
		var e *Error
		if !asError(err, &e) || e.Kind != KindProtocol {
			t.Errorf("%s: got %v", name, err)
		}
	}
	// Complete replies still decode; null points_count is 0 (Qdrant's
	// model makes it nullable, Python's `or 0`).
	_, coll := cannedPool(t, `{"result":{"status":"Green","optimizer_status":"ok","segments_count":3,"points_count":null,"indexed_vectors_count":4}}`)
	got, err := coll.Info(ctx)
	if err != nil || got.Status != "green" || got.SegmentsCount != 3 || got.PointsCount != 0 || got.IndexedVectorsCount != 4 {
		t.Fatalf("%+v %v", got, err)
	}
}

// Finding 5 (defence in depth): Search drops points whose payload tenant is
// outside the scope and reports them; the request bytes are unchanged.
func TestSearchDropsOutOfScopeTenants(t *testing.T) {
	reply := `{"result":{"points":[
	  {"id":"1","score":0.9,"payload":{"chunk_id":"own","tenant_id":"acme"}},
	  {"id":"2","score":0.8,"payload":{"chunk_id":"victim","tenant_id":"victim"}},
	  {"id":"3","score":0.7,"payload":{"chunk_id":"shared","tenant_id":["victim","public"]}},
	  {"id":"4","score":0.6,"payload":{"chunk_id":"victims","tenant_id":["victim","other"]}},
	  {"id":"5","score":0.5,"payload":{"chunk_id":"nofield"}},
	  {"id":"6","score":0.4,"payload":{"chunk_id":"number","tenant_id":5}},
	  {"id":"7","score":0.3,"payload":{"chunk_id":"null","tenant_id":null}},
	  {"id":"8","score":0.2,"payload":{"chunk_id":"pub","tenant_id":"public"}}
	]}}`
	serve := func(rec *recorder) {
		rec.reply = func(w http.ResponseWriter, _ *http.Request, _ []byte) bool {
			io.WriteString(w, reply)
			return true
		}
	}
	var drops []ScopeDrop
	recA := newRecorder(t, "a")
	serve(recA)
	pa := newTestPool(t, Config{URL: recA.srv.URL, OnScopeDrop: func(d ScopeDrop) { drops = append(drops, d) }})
	ca, _ := pa.Collection(testEntry, "c")
	recB := newRecorder(t, "b")
	serve(recB)
	pb := newTestPool(t, Config{URL: recB.srv.URL})
	cb, _ := pb.Collection(testEntry, "c")
	s := scopeOf(t, "acme", "public")
	q := Query{Vector: []float64{0.25, -1}, TopK: 8}
	got, err := ca.Search(context.Background(), s, q)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, g := range got {
		ids = append(ids, g.Chunk.ID)
	}
	if strings.Join(ids, ",") != "own,shared,nofield,pub" {
		t.Fatalf("kept %v", ids)
	}
	if len(drops) != 1 || drops[0] != (ScopeDrop{Op: "search", Collection: "c", Dropped: 4}) {
		t.Fatalf("drops %+v", drops)
	}
	// No hook: same result, no panic.
	got2, err := cb.Search(context.Background(), s, q)
	if err != nil || len(got2) != 4 {
		t.Fatalf("%d %v", len(got2), err)
	}
	a, b := one(t, recA), one(t, recB)
	want, _ := searchBody(s, q, nil)
	if a.Body != b.Body || a.Body != string(want) {
		t.Fatalf("bytes changed:\n%s\n%s", a.Body, b.Body)
	}
	var probe map[string]any
	if json.Unmarshal([]byte(a.Body), &probe) != nil {
		t.Fatal("body not json")
	}
}
