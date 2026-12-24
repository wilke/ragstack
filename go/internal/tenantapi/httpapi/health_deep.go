package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ragstack/ragstack/internal/settings"
	"github.com/ragstack/ragstack/internal/tenantapi/rerank"
	"github.com/ragstack/ragstack/internal/tenantapi/text"
	"github.com/ragstack/ragstack/internal/tenantapi/vector"
	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

// GET /v1/health/deep (api/routers/health_deep.py) and GET /v1/stats/models
// (api/routers/models.py), admin only.
//
// Deep health: nine checks, always in Python's order
//
//	vector, text, graph, jobstore, reranker, embedder, llm, ingest_engine,
//	doi_resolver
//
// all run concurrently, each under ProbeTimeout (Python bounds only the
// last five; its store probes are unbounded), the whole under
// DeepHealthDeadline. The routed-around dependencies (reranker, embedder,
// llm, ingest_engine) are served from a verdict cache (VerdictTTL; one
// probe per name at a time, concurrent pollers share it), as
// observability/dependencies.py does. Always 200; status is "degraded"
// when any check is neither ok nor disabled.
//
// Differences from Python, all in the direction of saying less:
//   - every URL in a detail or endpoint field is redactURL'd (Python echoes
//     the configured URL, userinfo included);
//   - a failed store probe or transport error is a fixed classification
//     ("timeout", "unreachable", "HTTP n"), never the exception text;
//   - a verdict the request path recorded (dependencies.go) carries Go's
//     closed-set reason, never the upstream exception text or a URL;
//   - every text taken from a dependency's answer (a model name, an error,
//     a backend name or state) has every configured credential replaced,
//     URLs in it redacted, control characters dropped and is cut to 200
//     bytes (sanitise.go); probes send no Basic credential derived from URL
//     userinfo;
//   - doi_resolver is "disabled": this process does not ingest;
//   - /v1/stats/models has no pool view (in_flight, pool_healthy are null).

// verdict is one cached dependency verdict.
type verdict struct {
	state     string
	detail    string
	latency   time.Duration
	checkedAt time.Time
	// request: the request path recorded it (DependencyHealth); served
	// with "[request path]" and no latency.
	request bool
}

type verdictCache struct {
	ttl time.Duration
	now func() time.Time

	mu    sync.Mutex
	known map[string]verdict
	locks map[string]*sync.Mutex
}

func newVerdictCache(ttl time.Duration, now func() time.Time) *verdictCache {
	return &verdictCache{ttl: ttl, now: now, known: map[string]verdict{}, locks: map[string]*sync.Mutex{}}
}

func (c *verdictCache) fresh(name string) (verdict, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.known[name]
	if !ok || c.now().Sub(v.checkedAt) >= c.ttl {
		return verdict{}, false
	}
	return v, true
}

// record is DependencyHealth.record: newer evidence replaces older,
// whichever side produced it. It takes only the map lock, never a probe's.
func (c *verdictCache) record(name, state, detail string) {
	v := verdict{state: state, detail: detail, checkedAt: c.now(), request: true}
	c.mu.Lock()
	c.known[name] = v
	c.mu.Unlock()
}

// probe is DependencyHealth.probe: the fresh verdict, else one run of op
// under ProbeTimeout; concurrent callers for one name share the run.
func (c *verdictCache) probe(ctx context.Context, name string, op func(ctx context.Context) (string, string)) verdict {
	if v, ok := c.fresh(name); ok {
		return v
	}
	c.mu.Lock()
	l := c.locks[name]
	if l == nil {
		l = &sync.Mutex{}
		c.locks[name] = l
	}
	c.mu.Unlock()
	l.Lock()
	defer l.Unlock()
	if v, ok := c.fresh(name); ok {
		return v
	}
	start := time.Now()
	pctx, cancel := context.WithTimeout(ctx, ProbeTimeout)
	state, detail := op(pctx)
	if pctx.Err() != nil && ctx.Err() == nil {
		state, detail = wire.StateDown, "TimeoutError: no answer within "+strconv.FormatFloat(ProbeTimeout.Seconds(), 'g', -1, 64)+"s"
	}
	cancel()
	v := verdict{state: state, detail: detail, latency: time.Since(start), checkedAt: c.now()}
	if ctx.Err() == nil { // a request that ended early teaches nothing
		c.mu.Lock()
		c.known[name] = v
		c.mu.Unlock()
	}
	return v
}

// check is health_deep._from_verdict.
func (v verdict) check(name string) wire.DeepCheck {
	c := wire.DeepCheck{Name: name, OK: v.state == wire.StateOK || v.state == wire.StateDisabled,
		State: v.state, Detail: strPtr(v.detail), LatencyMS: ms(v.latency, 2)}
	if v.request {
		c.LatencyMS = nil
		if v.detail != "" {
			c.Detail = strPtr(v.detail + " [request path]")
		}
	}
	return c
}

func disabledCheck(name, why string) wire.DeepCheck {
	return wire.DeepCheck{Name: name, OK: true, State: wire.StateDisabled, Detail: strPtr(why)}
}

// storeFailure is the classification of a store probe error: the store
// client's failure kind, never its text.
func storeFailure(err error) string {
	var ve *vector.Error
	if errors.As(err, &ve) {
		s := ve.Kind.String()
		if ve.Status != 0 {
			s += " (HTTP " + strconv.Itoa(ve.Status) + ")"
		}
		return s
	}
	var te *text.Error
	if errors.As(err, &te) {
		s := te.Kind.String()
		if te.Status != 0 {
			s += " (HTTP " + strconv.Itoa(te.Status) + ")"
		}
		return s
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return "timeout"
	}
	return "error"
}

// storeCheck is health_deep._probe: op under ProbeTimeout; detail is the
// backend name, or the backend and the failure's classification.
func storeCheck(ctx context.Context, name, backend string, op func(context.Context) error) wire.DeepCheck {
	start := time.Now()
	var err error
	if op != nil {
		pctx, cancel := context.WithTimeout(ctx, ProbeTimeout)
		err = op(pctx)
		if err == nil && pctx.Err() != nil {
			err = pctx.Err()
		}
		cancel()
	}
	c := wire.DeepCheck{Name: name, OK: err == nil, State: wire.StateOK, Detail: strPtr(backend), LatencyMS: ms(time.Since(start), 2)}
	if err != nil {
		c.State, c.Detail = wire.StateDown, strPtr(backend+": "+storeFailure(err))
	}
	return c
}

// readyVerdict is _ready_verdict: a sidecar /ready or an OpenAI-style
// /v1/models answer onto a state. u is already redacted; every value read
// from the answer was sanitised by get.
func readyVerdict(u string, a probeAnswer) (string, string) {
	if a.failure != "" {
		return wire.StateDown, u + ": " + a.failure
	}
	body := a.doc // sanitised by get
	if a.status >= 200 && a.status < 300 {
		if m, ok := body["model"]; ok && truthy(m) {
			return wire.StateOK, u + ": " + clip(pyStr(m))
		}
		return wire.StateOK, u + ": HTTP " + strconv.Itoa(a.status)
	}
	status, _ := body["status"].(string)
	if a.status == 503 && status == "loading" {
		return wire.StateDegraded, u + ": loading (model not ready yet)"
	}
	if a.status == 503 && status == "fail" {
		var parts []string
		for _, k := range []string{"error", "detail"} {
			if v, ok := body[k]; ok && truthy(v) {
				parts = append(parts, clip(pyStr(v)))
			}
		}
		what := strings.Join(parts, ": ")
		if what == "" {
			what = "no detail"
		}
		return wire.StateDown, u + ": fail: " + what
	}
	return wire.StateDown, u + ": HTTP " + strconv.Itoa(a.status)
}

func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case string:
		return x != ""
	case bool:
		return x
	case float64:
		return x != 0
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	return true
}

// pyStr is str(v) for the JSON values an answer can hold (strings as is).
func pyStr(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// pyNum is Python's repr of a float as the details print it (30.0, 0.5).
func pyNum(f float64) string {
	if f == float64(int64(f)) && f < 1e16 && f > -1e16 {
		return strconv.FormatFloat(f, 'f', 1, 64)
	}
	return strconv.FormatFloat(f, 'g', -1, 64)
}

// httpOp is _http_check: a bounded GET of u as a verdict op.
func (h *adminHandlers) httpOp(u string, key settings.Hidden[string]) func(context.Context) (string, string) {
	return func(ctx context.Context) (string, string) {
		return readyVerdict(redactURL(u), h.get(ctx, u, key, ProbeTimeout))
	}
}

// --------------------------------------------------------------- reranker

// readyResult is scorers.ReadyResult.
type readyResult struct {
	ready, degraded bool
	detail          string
}

// pyQuote is urllib.parse.quote(s, safe=""): only ASCII letters, digits
// and "_.-~" stay as they are.
func pyQuote(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("_.-~", c) >= 0 {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// vllmReady is VllmReranker.ready: does the router have the model RUNNING
// (GET <base>/setup?model=<id>).
func (h *adminHandlers) vllmReady(ctx context.Context, v *rerank.VLLM) readyResult {
	where := v.Model() + " @ " + redactURL(v.BaseURL())
	a := h.get(ctx, v.BaseURL()+"/setup?model="+pyQuote(v.Model()), h.st.RerankerAPIKey, ProbeTimeout)
	if a.failure != "" {
		return readyResult{detail: where + ": " + a.failure}
	}
	body := a.doc // sanitised by get
	etype := ""
	if e, ok := body["error"].(map[string]any); ok {
		if t, ok := e["type"].(string); ok {
			etype = clip(t)
			if len(etype) > 64 {
				etype = etype[:64]
			}
		}
	}
	if a.status == 404 && etype == "model_not_found" {
		return readyResult{detail: where + ": model_not_found (configuration error)"}
	}
	if a.status != 200 {
		d := where + ": /setup answered HTTP " + strconv.Itoa(a.status)
		if etype != "" {
			d += " (" + etype + ")"
		}
		return readyResult{detail: d}
	}
	if body == nil {
		return readyResult{detail: where + ": /setup answer is not JSON"}
	}
	var entries []map[string]any
	if models, ok := body["models"].([]any); ok && len(models) > 0 {
		if first, ok := models[0].(map[string]any); ok {
			if bs, ok := first["backends"].([]any); ok {
				for _, b := range bs {
					if m, ok := b.(map[string]any); ok {
						entries = append(entries, m)
					}
				}
			}
		}
	}
	var running []string
	states := map[string]bool{}
	for _, e := range entries {
		st := "None"
		if e["state"] != nil {
			st = pyStr(e["state"])
		}
		states[clip(st)] = true
		if s, _ := e["state"].(string); s == "running" {
			name := "?"
			if n, ok := e["name"]; ok && truthy(n) {
				name = clip(pyStr(n))
			}
			running = append(running, name)
		}
	}
	if len(running) > 0 {
		return readyResult{ready: true, detail: where + ": running on " + strings.Join(running, ",")}
	}
	list := make([]string, 0, len(states))
	for s := range states {
		list = append(list, s)
	}
	sort.Strings(list)
	what := strings.Join(list, ",")
	if what == "" {
		what = "no backends"
	}
	return readyResult{detail: where + ": not running (" + what + ")"}
}

// sidecarReady is scorers._ready_of for the crossencoder sidecar.
func (h *adminHandlers) sidecarReady(ctx context.Context, s *rerank.Sidecar) readyResult {
	where := redactURL(s.BaseURL())
	if m := s.Model(); m != "" {
		where = m + " @ " + where
	}
	a := h.get(ctx, joinURL(s.BaseURL(), "/ready"), settings.Hidden[string]{}, ProbeTimeout)
	switch {
	case a.failure != "":
		return readyResult{detail: where + ": " + a.failure}
	case a.status >= 200 && a.status < 300:
		return readyResult{ready: true, detail: where + ": ready"}
	}
	return readyResult{detail: where + ": /ready answered HTTP " + strconv.Itoa(a.status)}
}

// readyOf is the reranker's own ready(): VLLM, Chain, or a sidecar.
func (h *adminHandlers) readyOf(ctx context.Context, r rerank.Reranker) readyResult {
	switch x := r.(type) {
	case *rerank.VLLM:
		return h.vllmReady(ctx, x)
	case *rerank.Sidecar:
		return h.sidecarReady(ctx, x)
	case *rerank.Chain:
		var p, f readyResult
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); guard(ctx, func() { p = h.readyOf(ctx, x.Primary) }) }()
		go func() { defer wg.Done(); guard(ctx, func() { f = h.readyOf(ctx, x.Fallback) }) }()
		wg.Wait()
		word := func(b bool) string {
			if b {
				return "ready"
			}
			return "NOT ready"
		}
		state := ""
		if x.Breaker != nil {
			state = x.Breaker.State()
		}
		return readyResult{ready: p.ready || f.ready, degraded: !p.ready && f.ready,
			detail: "primary " + word(p.ready) + " (" + p.detail + "); fallback " + word(f.ready) + " (" + f.detail + "); breaker " + state}
	}
	return readyResult{ready: true, detail: fmt.Sprintf("%T: in-process, nothing to probe", r)}
}

// describeReranker is health_deep.describe_reranker over the client's
// describe(); r is a *rerank.VLLM or a *rerank.Chain.
func (h *adminHandlers) describeReranker(r rerank.Reranker) (provider, model, base, line string) {
	keySet := func(v *rerank.VLLM) string {
		if v.KeySet() {
			return "set"
		}
		return "unset"
	}
	timeout := pyNum(h.st.RerankerTimeout)
	switch x := r.(type) {
	case *rerank.VLLM:
		base = redactURL(x.BaseURL())
		return "vllm", x.Model(), base, "provider=vllm model=" + x.Model() + " @ " + base +
			" fallback=none timeout=" + timeout + "s api_key=" + keySet(x)
	case *rerank.Chain:
		v, _ := x.Primary.(*rerank.VLLM)
		fb := ""
		if s, ok := x.Fallback.(*rerank.Sidecar); ok {
			fb = redactURL(s.BaseURL())
		}
		provider, key := "?", "unset"
		if v != nil {
			provider, base, key = "vllm", redactURL(v.BaseURL()), keySet(v)
		}
		state, threshold, cooldown := "", 0, 0.0
		if x.Breaker != nil {
			state, threshold, cooldown = x.Breaker.State(), x.Breaker.Threshold(), x.Breaker.Cooldown().Seconds()
		}
		line = "provider=" + provider + " model=" + x.PrimaryID + " @ " + base +
			" fallback=" + x.FallbackID + " @ " + fb +
			" breaker=" + state + " (" + strconv.Itoa(threshold) + " failures / " + pyNum(cooldown) + "s)" +
			" timeout=" + timeout + "s strict_max_wait=" + pyNum(x.StrictMaxWait.Seconds()) + "s api_key=" + key
		return provider, x.PrimaryID, base, line
	}
	return "", "", "", ""
}

// describes reports whether Python's reranker object has describe().
func describes(r rerank.Reranker) bool {
	switch r.(type) {
	case *rerank.VLLM, *rerank.Chain:
		return true
	}
	return false
}

func baseOf(r rerank.Reranker) string {
	switch x := r.(type) {
	case *rerank.VLLM:
		return x.BaseURL()
	case *rerank.Sidecar:
		return x.BaseURL()
	case *rerank.Chain:
		return baseOf(x.Primary)
	}
	return ""
}

// liveReranker is app.state.reranker: the server's own (nil when off).
func (h *adminHandlers) liveReranker() rerank.Reranker {
	r, _, err := h.o.Rerankers.ForRequest("")
	if err != nil {
		return nil
	}
	return r
}

func (h *adminHandlers) rerankerCheck(ctx context.Context) wire.DeepCheck {
	r := h.liveReranker()
	if r == nil {
		return disabledCheck("reranker", "RERANK_ENABLED=false or no reranker wired")
	}
	if baseOf(r) == "" {
		return wire.DeepCheck{Name: "reranker", OK: true, State: wire.StateOK,
			Detail: strPtr(fmt.Sprintf("%T: in-process, nothing to probe", r))}
	}
	if !describes(r) { // the sidecar: <base>/ready
		return h.verdict.probe(ctx, "reranker", h.httpOp(joinURL(baseOf(r), "/ready"), settings.Hidden[string]{})).check("reranker")
	}
	c := h.verdict.probe(ctx, "reranker", func(ctx context.Context) (string, string) {
		res := h.readyOf(ctx, r)
		switch {
		case !res.ready:
			return wire.StateDown, res.detail
		case res.degraded:
			return wire.StateDegraded, res.detail
		}
		return wire.StateOK, res.detail
	}).check("reranker")
	_, _, _, summary := h.describeReranker(r)
	if c.Detail != nil && *c.Detail != "" {
		c.Detail = strPtr(*c.Detail + " | " + summary)
	} else {
		c.Detail = strPtr(summary)
	}
	return c
}

// embedderTarget is _embedder_target: the single endpoint, or the first of
// a pool, and the key it is called with.
func (h *adminHandlers) embedderTarget() (string, settings.Hidden[string]) {
	urls := embeddingURLs(h.st)
	if len(urls) > 1 { // PooledEmbedder: settings.openai_api_key
		return strings.TrimRight(urls[0], "/"), h.st.OpenAIAPIKey
	}
	if strings.EqualFold(h.st.EmbeddingAPI, "openai") {
		return urls[0], h.st.OpenAIAPIKey
	}
	return urls[0], settings.Hidden[string]{} // the sidecar embedder holds no key
}

// embeddingURLs is deps.embedding_urls.
func embeddingURLs(s *settings.Settings) []string {
	if len(s.EmbeddingEndpoints) > 0 {
		return s.EmbeddingEndpoints
	}
	return []string{s.EmbeddingSidecarURL}
}

func (h *adminHandlers) embedderCheck(ctx context.Context) wire.DeepCheck {
	base, key := h.embedderTarget()
	if base == "" {
		return wire.DeepCheck{Name: "embedder", OK: true, State: wire.StateOK, Detail: strPtr("embedder: in-process, nothing to probe")}
	}
	path := "/ready"
	api := h.st.EmbeddingAPI
	if api == "" {
		api = "sidecar"
	}
	if strings.ToLower(api) == "openai" {
		path = "/v1/models"
	}
	return h.verdict.probe(ctx, "embedder", h.httpOp(joinURL(base, path), key)).check("embedder")
}

// DetailLLMAssignmentRefused is the llm check of a server whose persisted
// `llm` assignment names an entry it may not call: every request that needs
// the server's LLM is refused, so the dependency is down.
const DetailLLMAssignmentRefused = "the persisted llm assignment names a model this server may not call; requests that need the server's LLM are refused"

// llmCheck probes the live generator's base URL (health_deep._llm): the
// persisted `llm` assignment's entry when there is one, else LLM_ENDPOINT.
// Both are called with OPENAI_API_KEY (deps._llm_from_entry, _build_llm).
func (h *adminHandlers) llmCheck(ctx context.Context) wire.DeepCheck {
	base := h.st.LLMEndpoint
	if h.o.LLM != nil {
		var err error
		if base, err = h.o.LLM.ServerEndpoint(); err != nil {
			return wire.DeepCheck{Name: "llm", OK: false, State: wire.StateDown, Detail: strPtr(DetailLLMAssignmentRefused)}
		}
	}
	if base == "" {
		return disabledCheck("llm", "LLM_ENDPOINT unset: /v1/query answers with the retrieval-only placeholder")
	}
	return h.verdict.probe(ctx, "llm", h.httpOp(joinURL(base, "/v1/models"), h.st.OpenAIAPIKey)).check("llm")
}

func (h *adminHandlers) ingestEngineCheck(ctx context.Context) wire.DeepCheck {
	b := h.st.IngestBackend
	if b == "" {
		b = "local"
	}
	if strings.ToLower(b) != "gowe" {
		return disabledCheck("ingest_engine", "INGEST_BACKEND="+b+": no engine")
	}
	return h.verdict.probe(ctx, "ingest_engine", h.httpOp(joinURL(h.st.GoweURL, "/api/v1/health"), settings.Hidden[string]{})).check("ingest_engine")
}

// DetailDOINotServed is the doi_resolver check of this build: DOI
// enrichment happens at ingest, which this process does not serve.
const DetailDOINotServed = "not used by this process: DOI enrichment runs at ingest, which the Go API does not serve"

func (h *adminHandlers) healthDeep(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), DeepHealthDeadline)
	defer cancel()
	s := h.st
	checks := make([]wire.DeepCheck, 9)
	runs := []func(context.Context) wire.DeepCheck{
		func(ctx context.Context) wire.DeepCheck {
			return storeCheck(ctx, "vector", s.VectorBackend, h.o.Probes.Vector)
		},
		func(ctx context.Context) wire.DeepCheck {
			return storeCheck(ctx, "text", s.TextBackend, h.o.Probes.Text)
		},
		func(ctx context.Context) wire.DeepCheck {
			if s.GraphBackend == "disabled" {
				return disabledCheck("graph", "GRAPH_BACKEND="+s.GraphBackend)
			}
			return storeCheck(ctx, "graph", s.GraphBackend, nil) // the in-process memory graph
		},
		func(ctx context.Context) wire.DeepCheck {
			return storeCheck(ctx, "jobstore", s.JobStoreBackend, h.o.Probes.Jobs)
		},
		h.rerankerCheck,
		h.embedderCheck,
		h.llmCheck,
		h.ingestEngineCheck,
		func(context.Context) wire.DeepCheck {
			if !s.DoiEnrichmentEnabled {
				return disabledCheck("doi_resolver", "DOI_ENRICHMENT_ENABLED=false or no enricher wired")
			}
			return disabledCheck("doi_resolver", DetailDOINotServed)
		},
	}
	names := []string{"vector", "text", "graph", "jobstore", "reranker", "embedder", "llm", "ingest_engine", "doi_resolver"}
	var wg sync.WaitGroup
	var mu sync.Mutex
	done := make([]bool, len(runs))
	for i, run := range runs {
		wg.Add(1)
		go func(i int, run func(context.Context) wire.DeepCheck) {
			defer wg.Done()
			guard(ctx, func() {
				c := run(ctx)
				mu.Lock()
				checks[i], done[i] = c, true
				mu.Unlock()
			})
		}(i, run)
	}
	finished := make(chan struct{})
	go func() { wg.Wait(); close(finished) }()
	select {
	case <-finished:
	case <-ctx.Done():
	}
	mu.Lock()
	status := "ok"
	out := make([]wire.DeepCheck, len(checks))
	for i := range checks {
		if !done[i] {
			checks[i] = wire.DeepCheck{Name: names[i], State: wire.StateDown,
				Detail: strPtr("TimeoutError: no answer within " + strconv.FormatFloat(DeepHealthDeadline.Seconds(), 'g', -1, 64) + "s")}
		}
		out[i] = checks[i]
		if out[i].State != wire.StateOK && out[i].State != wire.StateDisabled {
			status = "degraded"
		}
	}
	mu.Unlock()
	writeJSON(w, http.StatusOK, wire.DeepHealthResponse{Status: status, Checks: out})
}

// ---------------------------------------------------------- /v1/stats/models

// endpointProbe is models._probe: reachable = an answer that is not a 5xx
// (a 4xx still means the host is up).
func (h *adminHandlers) endpointProbe(ctx context.Context, base, path string) wire.EndpointStatus {
	a := h.get(ctx, joinURL(base, path), settings.Hidden[string]{}, ModelProbeTimeout)
	ep := wire.EndpointStatus{URL: redactURL(base), LatencyMS: ms(a.elapsed, 1)}
	switch {
	case a.failure != "":
		ep.Detail = strPtr(a.failure)
	case a.status >= 500:
		ep.Detail = strPtr("HTTP " + strconv.Itoa(a.status))
	default:
		ep.Reachable = true
		if a.status >= 400 {
			ep.Detail = strPtr("HTTP " + strconv.Itoa(a.status))
		}
	}
	return ep
}

func anyReachable(eps []wire.EndpointStatus) bool {
	for _, e := range eps {
		if e.Reachable {
			return true
		}
	}
	return false
}

func (h *adminHandlers) statsModels(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), ModelsDeadline)
	defer cancel()
	s := h.st
	var out []wire.ModelStatus

	// Embedding: one probe per endpoint, bounded fan-out.
	urls := embeddingURLs(s)
	eps := make([]wire.EndpointStatus, len(urls))
	started := make([]bool, len(urls))
	fanOut(ctx, len(urls), func(ctx context.Context, i int) {
		started[i] = true
		eps[i] = h.endpointProbe(ctx, urls[i], s.EmbeddingHealthPath)
	})
	for i := range eps {
		if !started[i] {
			eps[i] = wire.EndpointStatus{URL: redactURL(urls[i]), Detail: strPtr("not probed: deadline")}
		}
	}
	dim := s.EmbeddingModelDim
	out = append(out, wire.ModelStatus{Role: "embedding", Model: s.EmbeddingModel, Backend: strPtr(s.EmbeddingAPI),
		Dim: &dim, Endpoints: eps, Reachable: anyReachable(eps)})

	// LLM: /v1/models.
	if s.LLMEndpoint != "" {
		ep := h.endpointProbe(ctx, s.LLMEndpoint, "/v1/models")
		out = append(out, wire.ModelStatus{Role: "llm", Model: s.LLMModel, Backend: strPtr("openai"),
			Endpoints: []wire.EndpointStatus{ep}, Reachable: ep.Reachable})
	} else {
		out = append(out, wire.ModelStatus{Role: "llm", Model: s.LLMModel, Note: strPtr("not configured")})
	}

	// Reranker.
	live := h.liveReranker()
	switch {
	case s.RerankEnabled && describes(live):
		out = append(out, h.rerankerStatus(ctx, live))
	case s.RerankEnabled:
		ep := h.endpointProbe(ctx, s.CrossencoderSidecarURL, "/health")
		out = append(out, wire.ModelStatus{Role: "reranker", Model: s.RerankerModel, Backend: strPtr("sidecar"),
			Endpoints: []wire.EndpointStatus{ep}, Reachable: ep.Reachable})
	default:
		out = append(out, wire.ModelStatus{Role: "reranker", Model: s.RerankerModel, Note: strPtr("disabled")})
	}
	writeJSON(w, http.StatusOK, wire.ModelsStatusResponse{Models: out})
}

// rerankerStatus is models._reranker_status: the primary's readiness, the
// fallback sidecar's /health, and the describe() line as the note.
func (h *adminHandlers) rerankerStatus(ctx context.Context, r rerank.Reranker) wire.ModelStatus {
	provider, model, base, note := h.describeReranker(r)
	primary := r
	var fallback rerank.Reranker
	if c, ok := r.(*rerank.Chain); ok {
		primary, fallback = c.Primary, c.Fallback
	}
	start := time.Now()
	pctx, cancel := context.WithTimeout(ctx, ProbeTimeout)
	res := h.readyOf(pctx, primary)
	cancel()
	eps := []wire.EndpointStatus{{URL: base, Reachable: res.ready, LatencyMS: ms(time.Since(start), 1), Detail: strPtr(res.detail)}}
	if sc, ok := fallback.(*rerank.Sidecar); ok && sc.BaseURL() != "" {
		eps = append(eps, h.endpointProbe(ctx, sc.BaseURL(), "/health"))
	}
	return wire.ModelStatus{Role: "reranker", Model: model, Backend: strPtr(provider), Endpoints: eps,
		Reachable: anyReachable(eps), Note: strPtr(note)}
}
