package embed

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ragstack/ragstack/internal/settings"
)

// Defaults of the Python clients.
const (
	// DefaultTimeout is sidecar_http.DEFAULT_TIMEOUT: every embedding call.
	DefaultTimeout = 120 * time.Second
	// DefaultHealthInterval is PooledEmbedder's health_interval.
	DefaultHealthInterval = 30 * time.Second
	// healthProbeTimeout is check_health's per-probe bound.
	healthProbeTimeout = 5 * time.Second
	// maxResponseBytes bounds a response body read (a 4096-d float answer
	// is well under 100 KiB; a whole-shard ingest answer is not this path).
	maxResponseBytes = 64 << 20
)

// Connection bounds of the shared transport.
const (
	sharedMaxIdleConns        = 64
	sharedMaxIdleConnsPerHost = 16
	sharedMaxConnsPerHost     = 64
	sharedIdleConnTimeout     = 60 * time.Second
)

// sharedTransport carries every Embedder built without an explicit
// Transport, so building an Embedder (per collection, per request) never
// opens a connection pool of its own (review finding, P15).
var sharedTransport = func() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.MaxIdleConns = sharedMaxIdleConns
	t.MaxIdleConnsPerHost = sharedMaxIdleConnsPerHost
	t.MaxConnsPerHost = sharedMaxConnsPerHost
	t.IdleConnTimeout = sharedIdleConnTimeout
	return t
}()

// Config is how the client reaches the embedding service.
type Config struct {
	// Transport carries the requests; nil = the package's shared, bounded
	// transport. Redirects are never followed (httpx's default).
	Transport http.RoundTripper
	// APIKey is OPENAI_API_KEY, sent as "Authorization: Bearer" to an
	// openai-api endpoint when non-empty (deps.py:289, embedders.py:99-101).
	// The sidecar api never sends it.
	APIKey settings.Hidden[string]
	// MaxConcurrency bounds in-flight requests of a pool
	// (EMBEDDING_MAX_CONCURRENCY); < 1 means 1. A single endpoint is not
	// bounded, as in Python.
	MaxConcurrency int
	// HealthPath is EMBEDDING_HEALTH_PATH ("/health" when empty).
	HealthPath string
	// HealthInterval: a pool re-probes every endpoint at most this often,
	// lazily, on the first call after it elapses. 0 = DefaultHealthInterval.
	HealthInterval time.Duration
	// Timeout bounds one HTTP call. 0 = DefaultTimeout.
	Timeout time.Duration
	// Now is the monotonic clock of the health interval (tests).
	Now    func() time.Time
	Logger *slog.Logger
}

// ConfigFromSettings fills a Config from the tenant settings.
func ConfigFromSettings(st *settings.Settings) Config {
	return Config{
		APIKey:         st.OpenAIAPIKey,
		MaxConcurrency: st.EmbeddingMaxConcurrency,
		HealthPath:     st.EmbeddingHealthPath,
	}
}

// Embedder embeds query text for one Policy. Safe for concurrent use; build
// one per distinct Policy and share it.
type Embedder struct {
	policy Policy
	client *http.Client
	key    settings.Hidden[string]
	tmo    time.Duration
	log    *slog.Logger
	now    func() time.Time

	eps []*endpoint
	// The pool (len(eps) > 1, embed_pool.PooledEmbedder): a semaphore, the
	// least-loaded selection state and the lazy health refresh.
	sem            chan struct{}
	mu             sync.Mutex // guards endpoint.healthy/active
	healthMu       sync.Mutex // one refresh at a time
	lastHealth     time.Time
	healthInterval time.Duration
}

type endpoint struct {
	url       string // base, trailing "/" removed
	healthURL string
	healthy   bool
	active    int
}

// New builds the embedder Python would build for p (deps._make_embedder):
// one endpoint is a single client, several are a pool with least-loaded
// selection, failover and health tracking.
func New(p Policy, cfg Config) (*Embedder, error) {
	if err := p.backendRefusals(); err != nil {
		return nil, err
	}
	if len(p.Endpoints) == 0 {
		return nil, configErr("no embedding endpoint configured")
	}
	for _, u := range p.Endpoints {
		if prob := settings.BaseURLProblem(u); prob != "" {
			return nil, &Error{Kind: KindConfig, Endpoint: redactURL(u),
				msg: "an embedding endpoint URL " + prob + " (a path prefix is allowed)"}
		}
	}
	tr := cfg.Transport
	if tr == nil {
		tr = sharedTransport
	}
	e := &Embedder{
		policy: p,
		client: &http.Client{
			Transport:     tr,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		key:            cfg.APIKey,
		tmo:            cfg.Timeout,
		log:            cfg.Logger,
		now:            cfg.Now,
		healthInterval: cfg.HealthInterval,
	}
	if e.tmo <= 0 {
		e.tmo = DefaultTimeout
	}
	if e.log == nil {
		e.log = slog.Default()
	}
	if e.now == nil {
		e.now = time.Now
	}
	if e.healthInterval <= 0 {
		e.healthInterval = DefaultHealthInterval
	}
	hp := cfg.HealthPath
	if hp == "" {
		hp = "/health"
	}
	suffix := strings.TrimLeft(hp, "/")
	for _, u := range p.Endpoints {
		base := strings.TrimRight(u, "/")
		e.eps = append(e.eps, &endpoint{url: base, healthURL: base + "/" + suffix, healthy: true})
	}
	if len(e.eps) > 1 {
		n := cfg.MaxConcurrency
		if n < 1 {
			n = 1
		}
		e.sem = make(chan struct{}, n)
		e.lastHealth = e.now()
	}
	return e, nil
}

// Policy returns the policy the embedder applies.
func (e *Embedder) Policy() Policy { return e.policy }

// Format prints the embedder without its key or the endpoints' userinfo,
// for every verb (%v, %+v, %#v, %s).
func (e *Embedder) Format(f fmt.State, _ rune) {
	fmt.Fprintf(f, "embed.Embedder{policy:%v api_key_set:%v}", e.policy, !e.key.IsEmpty())
}

// String is Format's %v.
func (e *Embedder) String() string { return fmt.Sprint(e) }

// EmbedQuery embeds one caller query in the query role, exactly as
// HybridRetriever does (retriever.py:186: embed_as(embedder, [query],
// role="query") through BatchingEmbedder): normalised, prefixed, the query
// body, the vector cut to the output dimension and checked against the
// collection's vector size.
func (e *Embedder) EmbedQuery(ctx context.Context, text string) ([]float64, error) {
	vs, err := e.Embed(ctx, []string{text}, RoleQuery)
	if err != nil {
		return nil, err
	}
	return vs[0], nil
}

// Embed embeds texts in role with ONE request (Python's BatchingEmbedder
// would split above 64 texts or ~8192 estimated tokens; the read path sends
// one query, which is always one batch). An empty list is no call.
func (e *Embedder) Embed(ctx context.Context, texts []string, role Role) ([][]float64, error) {
	if role != RoleQuery && role != RolePassage {
		return nil, configErr(fmt.Sprintf("embed role %s is not one of query|passage", pyRepr(string(role))))
	}
	if len(texts) == 0 {
		return nil, nil
	}
	sent := make([]string, len(texts))
	for i, t := range texts {
		sent[i] = e.policy.Prepared(t, role)
	}
	path, body, err := e.request(sent, role)
	if err != nil {
		return nil, err
	}
	var raw [][]float64
	if len(e.eps) == 1 {
		raw, err = e.call(ctx, e.eps[0], path, body, len(texts))
	} else {
		raw, err = e.pooled(ctx, path, body, len(texts))
	}
	if err != nil {
		return nil, err
	}
	out := make([][]float64, len(raw))
	for i, v := range raw {
		if out[i], err = e.policy.Finish(v); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// request builds the path and body: sidecar POST /embed {"texts": [...]}
// (embedders.py:53), openai POST /v1/embeddings {**extra, "model", "input"}
// (embedders.py:105-109).
func (e *Embedder) request(sent []string, role Role) (string, []byte, error) {
	if e.policy.API == APISidecar {
		b, err := encodeOrdered([]orderedField{{"texts", sent}})
		return "embed", b, err
	}
	fields := e.policy.BodyFor(role)
	if err := checkBody(fields); err != nil {
		return "", nil, err
	}
	fields = append(fields, orderedField{"model", e.policy.Model}, orderedField{"input", sent})
	b, err := encodeOrdered(fields)
	if err != nil {
		return "", nil, configErr("the embedding extra body cannot be encoded as JSON")
	}
	return "v1/embeddings", b, nil
}

// pooled is PooledEmbedder._embed_one: refresh health outside the
// semaphore, then try each endpoint at most once, least-loaded healthy
// first, failing over on transport errors, 5xx and 408/425/429; any other
// 4xx is returned at once (the input's fault).
func (e *Embedder) pooled(ctx context.Context, path string, body []byte, n int) ([][]float64, error) {
	e.maybeRefreshHealth(ctx)
	select {
	case e.sem <- struct{}{}:
	case <-ctx.Done():
		return nil, ctxErr(ctx.Err(), "")
	}
	defer func() { <-e.sem }()
	tried := map[*endpoint]bool{}
	var last error
	for range e.eps {
		ep := e.selectEndpoint(tried)
		if ep == nil {
			break
		}
		vecs, err := e.call(ctx, ep, path, body, n)
		e.mu.Lock()
		ep.active--
		var ee *Error
		if err != nil && errors.As(err, &ee) && ee.retriable() && ctx.Err() == nil {
			if ee.demotes() {
				ep.healthy = false
			}
		}
		e.mu.Unlock()
		if err == nil {
			return vecs, nil
		}
		if !errors.As(err, &ee) || !ee.retriable() || ctx.Err() != nil {
			return nil, err
		}
		last = err
		tried[ep] = true
		e.log.Warn("embedding endpoint failed, failing over",
			"endpoint", redactURL(ep.healthURL), "error", ee.Error())
	}
	return nil, &Error{Kind: KindAllFailed, msg: "all embedding endpoints failed", cause: last}
}

// selectEndpoint is PooledEmbedder._select: the untried healthy endpoint
// with the fewest in-flight calls (the first on a tie), else the least
// loaded untried one. It counts the call in flight.
func (e *Embedder) selectEndpoint(tried map[*endpoint]bool) *endpoint {
	e.mu.Lock()
	defer e.mu.Unlock()
	pick := func(healthyOnly bool) *endpoint {
		var best *endpoint
		for _, ep := range e.eps {
			if tried[ep] || (healthyOnly && !ep.healthy) {
				continue
			}
			if best == nil || ep.active < best.active {
				best = ep
			}
		}
		return best
	}
	ep := pick(true)
	if ep == nil {
		ep = pick(false)
	}
	if ep != nil {
		ep.active++
	}
	return ep
}

// maybeRefreshHealth is PooledEmbedder._maybe_refresh_health: at most once
// per interval, probe every endpoint's health URL concurrently; healthy =
// HTTP 200. The first refresh happens one interval after construction.
func (e *Embedder) maybeRefreshHealth(ctx context.Context) {
	if e.now().Sub(e.lastHealth) < e.healthInterval {
		return
	}
	e.healthMu.Lock()
	defer e.healthMu.Unlock()
	if e.now().Sub(e.lastHealth) < e.healthInterval {
		return
	}
	var wg sync.WaitGroup
	results := make([]bool, len(e.eps))
	for i, ep := range e.eps {
		wg.Add(1)
		go func(i int, url string) {
			defer wg.Done()
			results[i] = e.probe(ctx, url)
		}(i, ep.healthURL)
	}
	wg.Wait()
	e.mu.Lock()
	for i, ep := range e.eps {
		ep.healthy = results[i]
	}
	e.mu.Unlock()
	e.lastHealth = e.now()
}

func (e *Embedder) probe(ctx context.Context, url string) bool {
	ctx, cancel := context.WithTimeout(ctx, healthProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return false
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return false
	}
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// call is one POST to one endpoint plus the answer's decoding.
func (e *Embedder) call(ctx context.Context, ep *endpoint, path string, body []byte, n int) ([][]float64, error) {
	target := ep.url + "/" + path
	where := redactURL(target)
	cctx, cancel := context.WithTimeout(ctx, e.tmo)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return nil, &Error{Kind: KindConfig, Endpoint: where, msg: "embedding endpoint URL is invalid: " + where}
	}
	req.Header.Set("Content-Type", "application/json")
	if e.policy.API == APIOpenAI && !e.key.IsEmpty() {
		req.Header.Set("Authorization", "Bearer "+e.key.Reveal())
	}
	resp, err := e.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctxErr(ctx.Err(), where)
		}
		if cctx.Err() != nil {
			return nil, &Error{Kind: KindTimeout, Endpoint: where, cause: cctx.Err(),
				msg: fmt.Sprintf("embedding endpoint %s did not answer within %s", where, e.tmo)}
		}
		return nil, &Error{Kind: KindTransport, Endpoint: where, cause: err,
			msg: fmt.Sprintf("embedding endpoint %s is unreachable (%s)", where, transportClass(err))}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctxErr(ctx.Err(), where)
		}
		return nil, &Error{Kind: KindTransport, Endpoint: where, cause: err,
			msg: fmt.Sprintf("embedding endpoint %s: the answer could not be read (%s)", where, transportClass(err))}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &Error{Kind: KindStatus, Status: resp.StatusCode, Endpoint: where,
			msg: fmt.Sprintf("embedding endpoint %s answered HTTP %s", where, statusLine(resp.StatusCode, resp.Status))}
	}
	if len(data) > maxResponseBytes {
		return nil, badResponse(where, "the answer is larger than the response bound")
	}
	if e.policy.API == APISidecar {
		return decodeSidecar(data, where, n)
	}
	return decodeOpenAI(data, where, n)
}

func badResponse(where, why string) error {
	return &Error{Kind: KindBadResponse, Endpoint: where, msg: fmt.Sprintf("embedding endpoint %s: %s", where, why)}
}

// decodeOpenAI reads {"data": [{"index": i, "embedding": [...]}, ...]} and
// sorts by index (embedders.py:113: not every server keeps input order).
func decodeOpenAI(data []byte, where string, n int) ([][]float64, error) {
	var body struct {
		Data *[]struct {
			Index     *int        `json:"index"`
			Embedding *[]*float64 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &body); err != nil {
		return nil, badResponse(where, "the answer is not an embeddings object")
	}
	if body.Data == nil {
		return nil, badResponse(where, "the answer has no \"data\"")
	}
	items := *body.Data
	for _, it := range items {
		if it.Index == nil || it.Embedding == nil {
			return nil, badResponse(where, "an answer item lacks \"index\" or \"embedding\"")
		}
	}
	sort.SliceStable(items, func(i, j int) bool { return *items[i].Index < *items[j].Index })
	if len(items) != n {
		return nil, badResponse(where, fmt.Sprintf("the answer has %d embeddings for %d inputs", len(items), n))
	}
	out := make([][]float64, len(items))
	for i, it := range items {
		v, err := numbers(*it.Embedding, where)
		if err != nil {
			return nil, err
		}
		out[i] = v
	}
	return out, nil
}

// numbers turns a decoded vector into floats; a null component is an
// error (encoding/json would make it 0; Python keeps None and the vector
// store refuses it), never a silent zero.
func numbers(v []*float64, where string) ([]float64, error) {
	if v == nil {
		return nil, badResponse(where, "an embedding is null")
	}
	out := make([]float64, len(v))
	for i, x := range v {
		if x == nil {
			return nil, badResponse(where, "an embedding has a null component")
		}
		out[i] = *x
	}
	return out, nil
}

// decodeSidecar reads {"embeddings": [[...], ...]} (embedders.py:54).
func decodeSidecar(data []byte, where string, n int) ([][]float64, error) {
	var body struct {
		Embeddings *[][]*float64 `json:"embeddings"`
	}
	if err := json.Unmarshal(data, &body); err != nil {
		return nil, badResponse(where, "the answer is not an embeddings object")
	}
	if body.Embeddings == nil {
		return nil, badResponse(where, "the answer has no \"embeddings\"")
	}
	if len(*body.Embeddings) != n {
		return nil, badResponse(where, fmt.Sprintf("the answer has %d embeddings for %d inputs", len(*body.Embeddings), n))
	}
	out := make([][]float64, n)
	for i, v := range *body.Embeddings {
		f, err := numbers(v, where)
		if err != nil {
			return nil, err
		}
		out[i] = f
	}
	return out, nil
}

func ctxErr(err error, where string) error {
	kind, what := KindCanceled, "canceled"
	if errors.Is(err, context.DeadlineExceeded) {
		kind, what = KindTimeout, "the request deadline expired"
	}
	msg := "embedding call " + what
	if where != "" {
		msg = fmt.Sprintf("embedding call to %s: %s", where, what)
	}
	return &Error{Kind: kind, Endpoint: where, cause: err, msg: msg}
}

// transportClass names a transport failure without quoting Go's message
// (which carries the URL).
func transportClass(err error) string {
	var ne net.Error
	switch {
	case errors.As(err, &ne) && ne.Timeout():
		return "timeout"
	case strings.Contains(err.Error(), "connection refused"):
		return "connection refused"
	case strings.Contains(err.Error(), "connection reset"):
		return "connection reset"
	case strings.Contains(err.Error(), "no such host"):
		return "no such host"
	case strings.Contains(err.Error(), "EOF"):
		return "connection closed"
	}
	var oe *net.OpError
	if errors.As(err, &oe) {
		return oe.Op + " failed"
	}
	return "transport error"
}
