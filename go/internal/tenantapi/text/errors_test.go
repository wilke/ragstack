package text

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ragstack/ragstack/internal/settings"
)

const (
	secretQuery  = "secret-query-text"
	secretFilter = "secret-filter-value"
)

func TestStatusMapping(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		body    string
		kind    Kind
		esType  string
		unavail bool
		calls   int32
	}{
		{"index missing", 404, `{"error":{"root_cause":[{"type":"index_not_found_exception","reason":"no such index [ragstack]"}],"type":"index_not_found_exception","reason":"no such index [ragstack]","index":"ragstack"},"status":404}`, KindIndexNotFound, "index_not_found_exception", false, 1},
		{"other 404", 404, `{}`, KindRejected, "", false, 1},
		{"too many clauses", 400, `{"error":{"root_cause":[{"type":"query_shard_exception","reason":"failed to create query: ` + secretFilter + `"}],"type":"search_phase_execution_exception","reason":"all shards failed","failed_shards":[{"shard":0,"reason":{"type":"query_shard_exception","reason":"x","caused_by":{"type":"too_many_clauses","reason":"maxClauseCount is set to 4096"}}}]},"status":400}`, KindTooManyClauses, "too_many_clauses", false, 1},
		{"nested clauses", 400, `{"error":{"type":"search_phase_execution_exception","caused_by":{"type":"too_many_nested_clauses","reason":"Query contains too many nested clauses; maxClauseCount is set to 4096"}},"status":400}`, KindTooManyClauses, "too_many_nested_clauses", false, 1},
		{"max terms", 400, `{"error":{"root_cause":[{"type":"illegal_argument_exception","reason":"The number of terms [70000] used in the Terms Query request has exceeded the allowed maximum of [65536]. This maximum can be set by changing the [index.max_terms_count] index level setting."}],"type":"search_phase_execution_exception"},"status":400}`, KindTooManyClauses, "search_phase_execution_exception", false, 1},
		{"parse", 400, `{"error":{"type":"parsing_exception","reason":"` + secretQuery + `"},"status":400}`, KindBadRequest, "parsing_exception", false, 1},
		{"no body 400", 400, ``, KindBadRequest, "", false, 1},
		{"unauthorized", 401, `{"error":{"type":"security_exception"}}`, KindRejected, "security_exception", false, 1},
		{"server error", 500, `{"error":{"type":"null_pointer_exception"}}`, KindStore, "null_pointer_exception", true, 1},
		{"unavailable retried", 503, `{"error":{"type":"cluster_block_exception"}}`, KindStore, "cluster_block_exception", true, 4},
		{"bad gateway retried", 502, `bad gateway`, KindStore, "", true, 4},
		{"too many requests retried", 429, `{"error":{"type":"es_rejected_execution_exception"}}`, KindRejected, "es_rejected_execution_exception", false, 4},
	}
	for _, c := range cases {
		var calls atomic.Int32
		rec := newRecorder(t)
		rec.respond = func(w http.ResponseWriter, _ *http.Request, _ []byte) {
			calls.Add(1)
			w.WriteHeader(c.status)
			_, _ = io.WriteString(w, c.body)
		}
		st := storeAt(t, rec.URL, "ragstack", 0, true)
		s := scoped(t, `{"doc_type": "`+secretFilter+`"}`, false, tset{"acme"})
		_, err := st.Search(context.Background(), secretQuery, 5, s)
		var e *Error
		if !errors.As(err, &e) {
			t.Fatalf("%s: %v", c.name, err)
		}
		if e.Kind != c.kind || e.ESType != c.esType || e.Status != c.status || e.Unavailable() != c.unavail {
			t.Errorf("%s: got kind=%v type=%q status=%d unavailable=%v", c.name, e.Kind, e.ESType, e.Status, e.Unavailable())
		}
		if !errors.Is(err, kindSentinel[c.kind]) {
			t.Errorf("%s: errors.Is(%v) false", c.name, kindSentinel[c.kind])
		}
		if c.kind == KindTooManyClauses && !errors.Is(err, ErrBadRequest) {
			t.Errorf("%s: too many clauses is also a bad request", c.name)
		}
		if got := calls.Load(); got != c.calls {
			t.Errorf("%s: %d attempts, want %d", c.name, got, c.calls)
		}
		assertClean(t, c.name, err)
	}
}

// assertClean: an error never carries query text, filter values, ES reason
// strings or credentials.
func assertClean(t *testing.T, name string, err error) {
	t.Helper()
	msg := err.Error()
	for _, bad := range []string{secretQuery, secretFilter, fakeKey, "maxClauseCount", "no such index"} {
		if strings.Contains(msg, bad) {
			t.Errorf("%s: error text leaks %q: %s", name, bad, msg)
		}
	}
}

func TestUnreachable(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close() // nothing listens there now
	st := storeAt(t, "http://"+addr, "ragstack", 0, true)
	_, err = st.CountTenants(context.Background(), scoped(t, "{}", false, tset{"acme"}))
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindUnreachable || e.Reason() != "unreachable" || e.Status != 0 {
		t.Fatalf("%v", err)
	}
	if !strings.Contains(e.Error(), "elasticsearch count on \"ragstack\" at http://"+addr+" failed — unreachable") ||
		!strings.Contains(e.Error(), "per-request timeout is 30s (ELASTICSEARCH_TIMEOUT)") {
		t.Fatalf("message shape: %s", e.Error())
	}
	assertClean(t, "unreachable", err)
}

func slowServer(t *testing.T, delay time.Duration, calls *atomic.Int32) string {
	rec := newRecorder(t)
	rec.respond = func(w http.ResponseWriter, r *http.Request, _ []byte) {
		calls.Add(1)
		select {
		case <-time.After(delay):
		case <-r.Context().Done():
		}
		_, _ = io.WriteString(w, `{"count":0}`)
	}
	return rec.URL
}

func TestPerRequestTimeoutIsNotRetried(t *testing.T) {
	var calls atomic.Int32
	url := slowServer(t, 2*time.Second, &calls)
	timeout := 0.05
	p, err := NewPool(Options{Backend: BackendElasticsearch, URL: NewEndpoint(url), Timeout: &timeout})
	if err != nil {
		t.Fatal(err)
	}
	st, _ := p.Store(testEntry, "ragstack")
	start := time.Now()
	_, err = st.CountTenants(context.Background(), scoped(t, "{}", false, tset{"acme"}))
	var e *Error
	if !errors.As(err, &e) || e.Kind != KindTimeout || e.Reason() != "timeout" || !e.TimeoutSet {
		t.Fatalf("%v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("timeout not applied")
	}
	if calls.Load() != 1 {
		t.Fatalf("%d attempts; retry_on_timeout is False", calls.Load())
	}
	if !strings.Contains(e.Error(), "per-request timeout is 0.05s (ELASTICSEARCH_TIMEOUT)") {
		t.Fatalf("%s", e.Error())
	}
}

func TestDefaultTimeoutMessage(t *testing.T) {
	e := &Error{Op: "search", Index: "i", URL: "http://h:9200", Kind: KindTimeout, Timeout: DefaultTimeout}
	want := `elasticsearch search on "i" at http://h:9200 failed — timeout; per-request timeout is client default 10s (ELASTICSEARCH_TIMEOUT unset)`
	if e.Error() != want {
		t.Fatalf("%s", e.Error())
	}
}

func TestContextDeadlineAndCancel(t *testing.T) {
	var calls atomic.Int32
	url := slowServer(t, 2*time.Second, &calls)
	st := storeAt(t, url, "ragstack", 0, false)
	s := scoped(t, "{}", false, tset{"acme"})

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := st.Search(ctx, "q", 5, s)
	if !errors.Is(err, ErrTimeout) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("deadline: %v", err)
	}

	ctx2, cancel2 := context.WithCancel(context.Background())
	go func() { time.Sleep(50 * time.Millisecond); cancel2() }()
	_, err = st.Search(ctx2, "q", 5, s)
	var e *Error
	if !errors.Is(err, context.Canceled) || errors.As(err, &e) {
		t.Fatalf("cancel must not be a store error: %v", err)
	}
}

func TestGlossaryOwnTimeoutNoRetriesAnd404(t *testing.T) {
	var calls atomic.Int32
	rec := newRecorder(t)
	status := 503
	rec.respond = func(w http.ResponseWriter, _ *http.Request, _ []byte) {
		calls.Add(1)
		w.WriteHeader(status)
	}
	st := storeAt(t, rec.URL, "ragstack", 0, false)
	s := scoped(t, "{}", false, tset{"acme"})
	_, err := st.SymbolGlossaries(context.Background(), []string{"c"}, s, 2*time.Second)
	if !errors.Is(err, ErrStore) || calls.Load() != 1 {
		t.Fatalf("%v after %d attempts (max_retries=0)", err, calls.Load())
	}
	calls.Store(0)
	_, _ = st.SymbolGlossaries(context.Background(), []string{"c"}, s, 0)
	if calls.Load() != 4 {
		t.Fatalf("client default: %d attempts", calls.Load())
	}
	status = 404 // NotFoundError → no glossaries
	got, err := st.SymbolGlossaries(context.Background(), []string{"c"}, s, time.Second)
	if err != nil || len(got) != 0 {
		t.Fatalf("404: %v %v", got, err)
	}
}

func TestListOutageIsTyped(t *testing.T) {
	st, _ := cannedStore(t, 404, `{"error":{"type":"index_not_found_exception"},"status":404}`)
	_, err := st.ListDocuments(context.Background(), scoped(t, "{}", false, tset{"acme"}), 10, "")
	if !errors.Is(err, ErrIndexNotFound) || errors.Is(err, ErrMalformedCursor) {
		t.Fatalf("%v", err)
	}
}

func TestCredentialsNeverInErrors(t *testing.T) {
	// A URL with userinfo is sent as basic auth and dropped from the URL.
	rec := newRecorder(t)
	rec.respond = func(w http.ResponseWriter, _ *http.Request, _ []byte) { w.WriteHeader(500) }
	u := strings.Replace(rec.URL, "http://", "http://user:pa55word@", 1)
	p, err := NewPool(Options{Backend: BackendElasticsearch, URL: NewEndpoint(u)})
	if err != nil {
		t.Fatal(err)
	}
	st, _ := p.Store(testEntry, "ragstack")
	_, err = st.CountTenants(context.Background(), scoped(t, "{}", false, tset{"acme"}))
	if err == nil || strings.Contains(err.Error(), "pa55word") || strings.Contains(err.Error(), "user") {
		t.Fatalf("%v", err)
	}
	got := rec.take(t)
	if len(got) == 0 || got[0].Authorization == nil || *got[0].Authorization != "Basic dXNlcjpwYTU1d29yZA==" {
		t.Fatalf("basic auth not sent")
	}
	// An API key wins over userinfo, and is never printed.
	p, _ = NewPool(Options{Backend: BackendElasticsearch, URL: NewEndpoint(u), APIKey: settings.NewHidden(fakeKey)})
	st, _ = p.Store(testEntry, "ragstack")
	_, err = st.CountTenants(context.Background(), scoped(t, "{}", false, tset{"acme"}))
	assertClean(t, "api key", err)
	got = rec.take(t)
	if *got[0].Authorization != "ApiKey "+fakeKey {
		t.Fatalf("api key header")
	}
	// A bad URL is refused without echoing it.
	_, err = NewPool(Options{Backend: BackendElasticsearch, URL: NewEndpoint("ftp://user:pa55word@h")})
	if err == nil || strings.Contains(err.Error(), "pa55word") {
		t.Fatalf("%v", err)
	}
}
