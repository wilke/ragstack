package vector

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ragstack/ragstack/internal/settings"
)

func asError(err error, e **Error) bool { return errors.As(err, e) }

func statusPool(t *testing.T, status int, body string) Collection {
	t.Helper()
	rec := newRecorder(t, "default")
	rec.reply = func(w http.ResponseWriter, _ *http.Request, _ []byte) bool {
		w.WriteHeader(status)
		io.WriteString(w, body)
		return true
	}
	p := newTestPool(t, Config{URL: rec.srv.URL, APIKey: settings.NewHidden("sekrit-key")})
	coll, _ := p.Collection(testEntry, "my_coll")
	return coll
}

func TestErrorMappingStatus(t *testing.T) {
	cases := []struct {
		status   int
		kind     Kind
		sentinel error
	}{
		{404, KindNotFound, ErrNotFound},
		{400, KindBadRequest, ErrBadRequest},
		{422, KindBadRequest, ErrBadRequest},
		{500, KindUpstream, ErrUpstream},
		{502, KindUpstream, ErrUpstream},
		{503, KindUpstream, ErrUpstream},
		{429, KindUpstream, ErrUpstream},
		{403, KindUpstream, ErrUpstream},
	}
	// A Qdrant 400 echoes the offending filter; none of it may reach Error().
	body := `{"status":{"error":"Wrong input: secret-filter-value in key secret_key"}}`
	for _, tc := range cases {
		coll := statusPool(t, tc.status, body)
		ctx := context.Background()
		calls := map[string]func() error{
			"search": func() error {
				_, err := coll.Search(ctx, scopeOf(t, "acme"), Query{Vector: []float64{0.5}, TopK: 1})
				return err
			},
			"retrieve": func() error { _, err := coll.GetChunks(ctx, scopeOf(t, "acme"), []string{"c"}); return err },
			"count":    func() error { _, err := coll.CountTenants(ctx, scopeOf(t, "acme")); return err },
			"info":     func() error { _, err := coll.Info(ctx); return err },
		}
		for op, call := range calls {
			err := call()
			var e *Error
			if !asError(err, &e) {
				t.Fatalf("%d %s: %v", tc.status, op, err)
			}
			if e.Kind != tc.kind || e.Status != tc.status || !errors.Is(err, tc.sentinel) || e.Op != op || e.Collection != "my_coll" {
				t.Errorf("%d %s: %+v", tc.status, op, e)
			}
			if e.Reason() != "error" {
				t.Errorf("%d %s: reason %s", tc.status, op, e.Reason())
			}
			msg := err.Error()
			for _, bad := range []string{"secret", "sekrit", "0.5", "acme", "127.0.0.1"} {
				if strings.Contains(msg, bad) {
					t.Errorf("%d %s: error text %q leaks %q", tc.status, op, msg, bad)
				}
			}
		}
	}
}

func TestErrorTimeoutViaContext(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(func() { close(release); srv.Close() })
	p := newTestPool(t, Config{URL: srv.URL, Timeout: 30 * time.Second})
	coll, _ := p.Collection(testEntry, "c")
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := coll.Search(ctx, scopeOf(t, "acme"), Query{Vector: []float64{1}, TopK: 1})
	var e *Error
	if !asError(err, &e) || e.Kind != KindTimeout || !errors.Is(err, ErrTimeout) || !errors.Is(err, context.DeadlineExceeded) || e.Reason() != "timeout" {
		t.Fatalf("got %v", err)
	}
	if el := time.Since(start); el > 5*time.Second {
		t.Fatalf("context deadline not honoured: %v", el)
	}
	if e.Elapsed <= 0 {
		t.Errorf("elapsed not recorded")
	}
}

func TestErrorTimeoutViaConfigBound(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(func() { close(release); srv.Close() })
	// QDRANT_TIMEOUT bounds one call even when the caller's context has none.
	p := newTestPool(t, Config{URL: srv.URL, Timeout: 50 * time.Millisecond})
	coll, _ := p.Collection(testEntry, "c")
	_, err := coll.Info(context.Background())
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("got %v", err)
	}
}

func TestErrorCanceled(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	t.Cleanup(func() { close(release); srv.Close() })
	p := newTestPool(t, Config{URL: srv.URL})
	coll, _ := p.Collection(testEntry, "c")
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(30*time.Millisecond, cancel)
	_, err := coll.Search(ctx, scopeOf(t, "acme"), Query{Vector: []float64{1}, TopK: 1})
	var e *Error
	if !asError(err, &e) || e.Kind != KindCanceled || !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
}

func TestErrorConnectionRefused(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	u := srv.URL
	srv.Close() // nothing listens there any more
	p := newTestPool(t, Config{URL: u})
	coll, _ := p.Collection(testEntry, "c")
	_, err := coll.Search(context.Background(), scopeOf(t, "acme"), Query{Vector: []float64{1}, TopK: 1})
	var e *Error
	if !asError(err, &e) || e.Kind != KindUnreachable || !errors.Is(err, ErrUnreachable) || e.Reason() != "unreachable" {
		t.Fatalf("got %v", err)
	}
	if strings.Contains(err.Error(), "127.0.0.1") {
		t.Errorf("error text carries the URL: %s", err)
	}
	if err := p.Healthcheck(context.Background()); !errors.Is(err, ErrUnreachable) {
		t.Fatalf("health: %v", err)
	}
}

func TestErrorConnectionDropped(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hj, _ := w.(http.Hijacker)
		c, _, _ := hj.Hijack()
		c.Close()
	}))
	t.Cleanup(srv.Close)
	p := newTestPool(t, Config{URL: srv.URL})
	coll, _ := p.Collection(testEntry, "c")
	_, err := coll.Search(context.Background(), scopeOf(t, "acme"), Query{Vector: []float64{1}, TopK: 1})
	var e *Error
	if !asError(err, &e) || e.Reason() != "error" || e.Kind == KindTimeout || e.Kind == KindUnreachable {
		t.Fatalf("got %v", err)
	}
}

func TestCountFallsBackToEstimate(t *testing.T) {
	// The exact count hangs past its 5 s bound (shortened here); the
	// estimate follows, with the same timeout parameter.
	old := countExactBound
	countExactBound = 50 * time.Millisecond
	t.Cleanup(func() { countExactBound = old })
	rec := newRecorder(t, "default")
	rec.reply = func(w http.ResponseWriter, r *http.Request, body []byte) bool {
		if strings.Contains(string(body), `"exact":true`) {
			<-r.Context().Done()
			return true
		}
		io.WriteString(w, `{"result":{"count":3}}`)
		return true
	}
	p := newTestPool(t, Config{URL: rec.srv.URL, Timeout: 30 * time.Second})
	coll, _ := p.Collection(testEntry, "c")
	n, err := coll.CountTenants(context.Background(), scopeOf(t, "acme", "public"))
	if err != nil || n != 3 {
		t.Fatalf("%d %v", n, err)
	}
	got := rec.take()
	if len(got) != 2 || got[0].Query != "timeout=5" || got[1].Query != "timeout=5" ||
		!strings.HasSuffix(got[1].Body, `"exact":false}`) {
		t.Fatalf("%+v", got)
	}
}

func TestCountNoFallbackAfterCallerDeadline(t *testing.T) {
	rec := newRecorder(t, "default")
	rec.reply = func(w http.ResponseWriter, r *http.Request, _ []byte) bool {
		<-r.Context().Done()
		return true
	}
	p := newTestPool(t, Config{URL: rec.srv.URL})
	coll, _ := p.Collection(testEntry, "c")
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := coll.CountTenants(ctx, scopeOf(t, "acme")); !errors.Is(err, ErrTimeout) {
		t.Fatalf("got %v", err)
	}
	if n := len(rec.take()); n != 1 {
		t.Fatalf("%d requests; the estimate must not be sent once the caller's deadline is gone", n)
	}
}

// Every failure of the exact count but its timeout is returned as it is,
// and no estimate is sent.
func TestCountErrorsOtherThanTimeoutAreReturned(t *testing.T) {
	for _, tc := range []struct {
		status int
		kind   Kind
	}{
		{500, KindUpstream},
		{503, KindUpstream},
		{401, KindUpstream},
		{403, KindUpstream},
		{429, KindUpstream},
		{400, KindBadRequest},
		{404, KindNotFound},
	} {
		rec := newRecorder(t, "default")
		rec.reply = func(w http.ResponseWriter, _ *http.Request, body []byte) bool {
			if strings.Contains(string(body), `"exact":true`) {
				w.WriteHeader(tc.status)
				io.WriteString(w, `{"status":{"error":"refused"}}`)
				return true
			}
			io.WriteString(w, `{"result":{"count":3}}`)
			return true
		}
		p := newTestPool(t, Config{URL: rec.srv.URL})
		coll, _ := p.Collection(testEntry, "c")
		n, err := coll.CountTenants(context.Background(), scopeOf(t, "acme"))
		var e *Error
		if !asError(err, &e) || e.Kind != tc.kind || e.Status != tc.status || n != 0 {
			t.Errorf("%d: got %d %v", tc.status, n, err)
		}
		if got := rec.take(); len(got) != 1 {
			t.Errorf("%d: %d requests; only a timeout may send the estimate", tc.status, len(got))
		}
	}
}

func TestCountUnreachableIsReturned(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close() // nothing listens on url any more
	p := newTestPool(t, Config{URL: url})
	coll, _ := p.Collection(testEntry, "c")
	if _, err := coll.CountTenants(context.Background(), scopeOf(t, "acme")); !errors.Is(err, ErrUnreachable) {
		t.Fatalf("got %v", err)
	}
}

// The estimate sent after a timeout is bounded like the exact count.
func TestCountEstimateIsBounded(t *testing.T) {
	old := countExactBound
	countExactBound = 50 * time.Millisecond
	t.Cleanup(func() { countExactBound = old })
	rec := newRecorder(t, "default")
	rec.reply = func(w http.ResponseWriter, r *http.Request, _ []byte) bool {
		<-r.Context().Done()
		return true
	}
	p := newTestPool(t, Config{URL: rec.srv.URL, Timeout: 30 * time.Second})
	coll, _ := p.Collection(testEntry, "c")
	started := time.Now()
	_, err := coll.CountTenants(context.Background(), scopeOf(t, "acme"))
	if !errors.Is(err, ErrTimeout) {
		t.Fatalf("got %v", err)
	}
	if el := time.Since(started); el > 5*time.Second {
		t.Fatalf("took %v; the estimate must be bounded by countExactBound", el)
	}
	got := rec.take()
	if len(got) != 2 || got[1].Query != "timeout=5" || !strings.HasSuffix(got[1].Body, `"exact":false}`) {
		t.Fatalf("%+v", got)
	}
}

// qdrantCountTimeoutBody is what Qdrant 1.18.0 answers (HTTP 500) when an
// exact filtered count runs past its ?timeout=, verbatim.
const qdrantCountTimeoutBody = `{"status":{"error":"Service internal error: 1 of 1 read operations failed:\n  Timeout error: Operation 'count' timed out after 1s"},"time":1.079449299}`

// Qdrant reports its own ?timeout= expiring as a 5xx saying "timed out"
// (or a 408); either is a timeout and takes the estimate.
func TestCountServerTimeoutUsesTheEstimate(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
	}{
		{500, qdrantCountTimeoutBody},
		{503, `{"status":{"error":"Operation 'count' TIMED OUT"}}`},
		{408, `{"status":{"error":"Timeout error"}}`},
	} {
		rec := newRecorder(t, "default")
		rec.reply = func(w http.ResponseWriter, _ *http.Request, body []byte) bool {
			if strings.Contains(string(body), `"exact":true`) {
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
				return true
			}
			io.WriteString(w, `{"result":{"count":9}}`)
			return true
		}
		p := newTestPool(t, Config{URL: rec.srv.URL})
		coll, _ := p.Collection(testEntry, "c")
		n, err := coll.CountTenants(context.Background(), scopeOf(t, "acme"))
		if err != nil || n != 9 {
			t.Fatalf("%d: %d %v", tc.status, n, err)
		}
		got := rec.take()
		if len(got) != 2 || got[1].Query != "timeout=5" || !strings.HasSuffix(got[1].Body, `"exact":false}`) {
			t.Fatalf("%d: %+v", tc.status, got)
		}
	}
}

// A 5xx that does not say "timed out", and a 4xx that does, are returned
// without an estimate; the body text never reaches Error().
func TestCountOtherServerErrorsAreReturned(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
	}{
		{500, `{"status":{"error":"Service internal error: 1 of 1 read operations failed:\n  Wrong input: bad filter"},"time":0.01}`},
		{502, `bad gateway`},
		{400, `{"status":{"error":"Operation timed out"}}`},
	} {
		rec := newRecorder(t, "default")
		rec.reply = func(w http.ResponseWriter, _ *http.Request, _ []byte) bool {
			w.WriteHeader(tc.status)
			io.WriteString(w, tc.body)
			return true
		}
		p := newTestPool(t, Config{URL: rec.srv.URL})
		coll, _ := p.Collection(testEntry, "c")
		_, err := coll.CountTenants(context.Background(), scopeOf(t, "acme"))
		var e *Error
		if !asError(err, &e) || e.Status != tc.status || strings.Contains(err.Error(), "timed out") {
			t.Errorf("%d: got %v", tc.status, err)
		}
		if got := rec.take(); len(got) != 1 {
			t.Errorf("%d: %d requests; only a timeout may send the estimate", tc.status, len(got))
		}
	}
}
