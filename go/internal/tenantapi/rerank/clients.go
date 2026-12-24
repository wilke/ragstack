package rerank

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ragstack/ragstack/internal/settings"
)

// NoTopK is top_k=None: return the whole ranked pool.
const NoTopK = -1

// Defaults of the Python clients (scorers.py, sidecar_http.py).
const (
	SidecarTimeout           = 120 * time.Second // sidecar_http.DEFAULT_TIMEOUT
	VLLMDefaultTimeout       = 30 * time.Second  // VLLM_RERANK_DEFAULT_TIMEOUT
	VLLMConnectTimeout       = 2 * time.Second   // VLLM_RERANK_CONNECT_TIMEOUT
	VLLMTruncatePromptTokens = -1                // VLLM_RERANK_TRUNCATE_PROMPT_TOKENS
	vllmLogBodyMax           = 200               // VLLM_RERANK_LOG_BODY_MAX
	maxResponseBytes         = 16 << 20
	routerFallbackHeader     = "X-Model-Router-Fallback"
	routerRequestIDHeader    = "X-Model-Router-Request-Id"
	routerConfigHeader       = "X-Model-Router-Config"
	routerBackendHeader      = "X-Model-Router-Backend"
	routerErrorTypeMaxRunes  = 64
	requestIDMaxRunes        = 128 // X-Model-Router-Request-Id kept in errors
	statusLineMaxRunes       = 64  // the sidecar's status line in errors
	sidecarTimeoutClass      = "ReadTimeout"
	vllmTimeoutClass         = "TimeoutError"
)

// Candidate is what one pool member contributes to the text a reranker
// scores: the chunk's content and its symbol glossary.
type Candidate struct {
	Content        string
	SymbolGlossary string
}

// Passage is scorers.rerank_passage: content, a newline and the glossary
// when glossaries are included and the chunk has one; else the content.
func Passage(c Candidate, includeGlossary bool) string {
	if includeGlossary && c.SymbolGlossary != "" {
		return c.Content + "\n" + c.SymbolGlossary
	}
	return c.Content
}

// Result is one ranked candidate: its index in the pool and its score.
type Result struct {
	Index int
	Score float64
}

// Reranker is one reranker client (sidecar, vLLM) or the chain.
type Reranker interface {
	// Score ranks cands for query; topK is NoTopK or >= 0.
	Score(ctx context.Context, query string, cands []Candidate, topK int) ([]Result, error)
	// Model is scorers.reranker_id: the model echoed as reranker_model, ""
	// for none.
	Model() string
	// IncludeSymbolGlossary says whether the passages carry the glossary
	// (the caller hydrates glossaries only then, retrieval/glossary.py).
	IncludeSymbolGlossary() bool
}

func checkTopK(topK int) error {
	if topK < NoTopK {
		return &ArgumentError{Msg: fmt.Sprintf("top_k must be None or an int >= 0, got %d", topK)}
	}
	return nil
}

func passages(cands []Candidate, glossary bool) []string {
	out := make([]string, len(cands))
	for i, c := range cands {
		out[i] = Passage(c, glossary)
	}
	return out
}

// Connection bounds of the shared transports. One Transport per connect
// timeout is shared by EVERY client built without an explicit Transport (the
// configured reranker, the registry assignment and each per-request
// `reranker` override), so building a client is cheap and never opens a
// connection pool of its own: 300 overrides reuse the same idle
// connections instead of leaving 300 open (review finding, P15).
const (
	sharedMaxIdleConns        = 64
	sharedMaxIdleConnsPerHost = 16
	sharedMaxConnsPerHost     = 64
	sharedIdleConnTimeout     = 60 * time.Second
)

var (
	// sidecarTransport: the crossencoder sidecar (httpx's default connect
	// bound is the whole-call timeout; the dialer's 30 s caps it).
	sidecarTransport = newSharedTransport(0)
	// vllmTransport: the vLLM / router client, VLLMConnectTimeout to connect.
	vllmTransport = newSharedTransport(VLLMConnectTimeout)
)

func newSharedTransport(connect time.Duration) *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	d := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	if connect > 0 {
		d.Timeout = connect
	}
	t.DialContext = d.DialContext
	t.MaxIdleConns = sharedMaxIdleConns
	t.MaxIdleConnsPerHost = sharedMaxIdleConnsPerHost
	t.MaxConnsPerHost = sharedMaxConnsPerHost
	t.IdleConnTimeout = sharedIdleConnTimeout
	return t
}

func newHTTPClient(tr http.RoundTripper, shared *http.Transport) *http.Client {
	if tr == nil {
		tr = shared
	}
	return &http.Client{
		Transport:     tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// redactURL removes userinfo, query and fragment for messages and logs.
func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "<unparseable url>"
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}

func readBody(resp *http.Response) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err == nil && len(b) > maxResponseBytes {
		return nil, invalid("rerank answer is larger than %d bytes", maxResponseBytes)
	}
	return b, err
}

// ---------------------------------------------------------------- sidecar

// Sidecar is scorers.SidecarReranker: the crossencoder sidecar,
// POST <base>/rerank {"query", "documents", "top_k"} answered with parallel
// "scores"/"indices" arrays, already ranked.
type Sidecar struct {
	baseURL  string
	model    string
	glossary bool
	timeout  time.Duration
	client   *http.Client
	badBase  string // settings.BaseURLProblem of baseURL; "" = usable
}

// Format prints the sidecar without its URL's userinfo, query or fragment,
// for every verb (%v, %+v, %#v, %s).
func (s *Sidecar) Format(f fmt.State, _ rune) {
	fmt.Fprintf(f, "rerank.Sidecar{model:%q base_url:%q}", s.model, redactURL(s.baseURL))
}
func (s *Sidecar) String() string { return fmt.Sprint(s) }

// SidecarConfig builds a Sidecar.
type SidecarConfig struct {
	BaseURL         string
	Model           string // echoed as reranker_model; "" = none
	IncludeGlossary bool
	Timeout         time.Duration // 0 = SidecarTimeout
	Transport       http.RoundTripper
}

// NewSidecar builds a sidecar client.
func NewSidecar(c SidecarConfig) *Sidecar {
	t := c.Timeout
	if t <= 0 {
		t = SidecarTimeout
	}
	return &Sidecar{baseURL: strings.TrimRight(c.BaseURL, "/"), model: c.Model, glossary: c.IncludeGlossary,
		timeout: t, client: newHTTPClient(c.Transport, sidecarTransport), badBase: settings.BaseURLProblem(c.BaseURL)}
}

func (s *Sidecar) BaseURL() string             { return s.baseURL }
func (s *Sidecar) Model() string               { return strings.TrimSpace(s.model) }
func (s *Sidecar) IncludeSymbolGlossary() bool { return s.glossary }

// Score is SidecarReranker.score (scorers.py:204-239).
func (s *Sidecar) Score(ctx context.Context, query string, cands []Candidate, topK int) ([]Result, error) {
	if len(cands) == 0 {
		return nil, nil
	}
	if err := checkTopK(topK); err != nil {
		return nil, err
	}
	if s.badBase != "" {
		return nil, &TransportError{Class: "InvalidURL", Msg: "the sidecar URL " + s.badBase}
	}
	k := len(cands)
	if topK != NoTopK && topK < k {
		k = topK
	}
	body := encodeBody(field{"query", query}, field{"documents", passages(cands, s.glossary)}, field{"top_k", k})
	target := s.baseURL + "/rerank"
	cctx, cancel := context.WithTimeout(ctx, s.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return nil, &TransportError{Class: "InvalidURL", Msg: "the sidecar URL is invalid"}
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, transportError(err, sidecarTimeoutClass)
	}
	defer resp.Body.Close()
	data, err := readBody(resp)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, transportError(err, sidecarTimeoutClass)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &StatusError{Status: resp.StatusCode, Line: upstreamText(strings.TrimSpace(resp.Status), statusLineMaxRunes),
			URL: redactURL(target)}
	}
	return decodeSidecar(data, len(cands), k)
}

// decodeSidecar checks the answer to a request for the top k of n
// candidates. Python raises on a null score (float(None): TypeError, which
// _maybe_rerank reports as an outage) and accepts a SHORT or EMPTY answer,
// presenting the fewer chunks as the ranked result; Go refuses both as an
// invalid answer (ValueError class), so a non-strict request keeps the
// fused order with a degraded entry and a strict one is unavailable —
// never a silently shortened "ranked" list.
func decodeSidecar(data []byte, n, k int) ([]Result, error) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(data, &obj); err != nil {
		return nil, invalid("rerank answer is not a JSON object")
	}
	rawScores, ok := obj["scores"]
	if !ok {
		return nil, missingKey("scores")
	}
	rawIdx, ok := obj["indices"]
	if !ok {
		return nil, missingKey("indices")
	}
	var scores []*float64
	if err := json.Unmarshal(rawScores, &scores); err != nil {
		return nil, invalid("rerank returned non-numeric scores")
	}
	for _, sc := range scores {
		if sc == nil {
			return nil, invalid("rerank returned a null score")
		}
	}
	var idx []json.RawMessage
	if err := json.Unmarshal(rawIdx, &idx); err != nil {
		return nil, invalid("rerank returned non-list indices")
	}
	if len(scores) != len(idx) {
		return nil, invalid("rerank returned %d scores for %d indices", len(scores), len(idx))
	}
	if len(idx) != k {
		return nil, invalid("rerank returned %d results for the top %d of %d", len(idx), k, n)
	}
	seen := make(map[int]bool, len(idx))
	out := make([]Result, len(idx))
	for i, raw := range idx {
		k, ok := intIndex(raw, n)
		if !ok {
			return nil, invalid("rerank returned an out-of-range index (pool size %d)", n)
		}
		out[i] = Result{Index: k, Score: *scores[i]}
	}
	for _, r := range out {
		if seen[r.Index] {
			return nil, invalid("rerank returned duplicate indices")
		}
		seen[r.Index] = true
	}
	return out, nil
}

// intIndex accepts a JSON integer literal in [0, n) (Python's int check:
// 1.0 and "1" are refused). Unlike Python, true/false are refused too.
func intIndex(raw json.RawMessage, n int) (int, bool) {
	s := strings.TrimSpace(string(raw))
	if s == "" || strings.ContainsAny(s, ".eE\"tfn[{") {
		return 0, false
	}
	k, err := strconv.Atoi(s)
	if err != nil || k < 0 || k >= n {
		return 0, false
	}
	return k, true
}

// ------------------------------------------------------------------- vLLM

// VLLM is scorers.VllmReranker: vLLM's rerank API, POST <base>/v1/rerank
// {"model", "query", "documents", "truncate_prompt_tokens"} with
// "X-Model-Router-Fallback: off" and the key as a Bearer token, answered
// with results[] of {index, relevance_score} in no particular order.
type VLLM struct {
	baseURL  string
	model    string
	key      settings.Hidden[string]
	glossary bool
	timeout  time.Duration
	truncate int
	client   *http.Client
	log      *slog.Logger
}

// Format prints the client without the key or its URL's userinfo, query
// or fragment, for every verb (%v, %+v, %#v, %s).
func (v *VLLM) Format(f fmt.State, _ rune) {
	fmt.Fprintf(f, "rerank.VLLM{model:%q base_url:%q api_key_set:%v}", v.model, redactURL(v.baseURL), v.KeySet())
}
func (v *VLLM) String() string { return fmt.Sprint(v) }

// VLLMConfig builds a VLLM.
type VLLMConfig struct {
	BaseURL         string
	Model           string // required: the served model id
	APIKey          settings.Hidden[string]
	IncludeGlossary bool
	Timeout         time.Duration // whole call; 0 = VLLMDefaultTimeout
	// TruncatePromptTokens: -1 (cut to the served max_model_len) or a
	// positive int; 0 means the default -1. Other values are refused.
	TruncatePromptTokens int
	Transport            http.RoundTripper
	Logger               *slog.Logger
}

// NewVLLM builds a vLLM client; it refuses a missing model and a bad
// truncation value with Python's messages (scorers.py:435-445).
func NewVLLM(c VLLMConfig) (*VLLM, error) {
	if strings.TrimSpace(c.Model) == "" {
		return nil, &ArgumentError{Msg: "VllmReranker needs a model id"}
	}
	tr := c.TruncatePromptTokens
	if tr == 0 {
		tr = VLLMTruncatePromptTokens
	}
	if tr != -1 && tr < 1 {
		return nil, &ArgumentError{Msg: fmt.Sprintf("truncate_prompt_tokens must be -1 (cut to the model's own limit) or a positive int, got %d", tr)}
	}
	if p := settings.BaseURLProblem(c.BaseURL); p != "" {
		return nil, &ArgumentError{Msg: "the reranker base URL " + p + " (a path prefix is allowed)"}
	}
	t := c.Timeout
	if t <= 0 {
		t = VLLMDefaultTimeout
	}
	lg := c.Logger
	if lg == nil {
		lg = slog.Default()
	}
	return &VLLM{baseURL: strings.TrimRight(c.BaseURL, "/"), model: c.Model, key: c.APIKey, glossary: c.IncludeGlossary,
		timeout: t, truncate: tr, client: newHTTPClient(c.Transport, vllmTransport), log: lg}, nil
}

func (v *VLLM) BaseURL() string             { return v.baseURL }
func (v *VLLM) Model() string               { return strings.TrimSpace(v.model) }
func (v *VLLM) IncludeSymbolGlossary() bool { return v.glossary }
func (v *VLLM) KeySet() bool                { return !v.key.IsEmpty() }

// routerConfigSeen is scorers._ROUTER_CONFIG_SEEN: the last
// X-Model-Router-Config fingerprint logged per base URL, process-wide.
var routerConfigSeen sync.Map

// Score is VllmReranker.score (scorers.py:586-664).
func (v *VLLM) Score(ctx context.Context, query string, cands []Candidate, topK int) ([]Result, error) {
	if err := checkTopK(topK); err != nil {
		return nil, err
	}
	if topK == 0 || len(cands) == 0 {
		return nil, nil
	}
	body := encodeBody(field{"model", v.model}, field{"query", query},
		field{"documents", passages(cands, v.glossary)}, field{"truncate_prompt_tokens", v.truncate})
	target := v.baseURL + "/v1/rerank"
	cctx, cancel := context.WithTimeout(ctx, v.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return nil, &TransportError{Class: "InvalidURL", Msg: "the reranker URL is invalid"}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(routerFallbackHeader, "off")
	if !v.key.IsEmpty() {
		req.Header.Set("Authorization", "Bearer "+v.key.Reveal())
	}
	resp, err := v.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if cctx.Err() != nil {
			return nil, &TransportError{Class: vllmTimeoutClass, cause: cctx.Err()}
		}
		return nil, transportError(err, "ConnectTimeout")
	}
	defer resp.Body.Close()
	data, err := readBody(resp)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if cctx.Err() != nil {
			return nil, &TransportError{Class: vllmTimeoutClass, cause: cctx.Err()}
		}
		return nil, transportError(err, "ReadTimeout")
	}
	if resp.StatusCode != http.StatusOK {
		herr := &HTTPError{
			Status:     resp.StatusCode,
			ErrorType:  routerErrorType(data),
			RequestID:  upstreamText(resp.Header.Get(routerRequestIDHeader), requestIDMaxRunes),
			RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After")),
		}
		if herr.ConfigError() {
			attrs := []any{"model", v.model, "base_url", redactURL(v.baseURL), "error", herr.Error()}
			if ex := errorExcerpt(data); ex != "" {
				// The router's own error.message, bounded and single-line, in
				// the log line ONLY (never the error, which reaches callers).
				attrs = append(attrs, "router_message", ex)
			}
			v.log.Error("reranker configuration error", attrs...)
		} else {
			v.log.Warn("reranker answered an error", "model", v.model, "base_url", redactURL(v.baseURL), "error", herr.Error())
		}
		return nil, herr
	}
	v.noteRouterConfig(resp.Header)
	return decodeVLLM(data, len(cands), topK)
}

func (v *VLLM) noteRouterConfig(h http.Header) {
	fp := h.Get(routerConfigHeader)
	if fp == "" {
		return
	}
	prev, _ := routerConfigSeen.Swap(v.baseURL, fp)
	if prev != fp {
		v.log.Info("reranker router config", "model", v.model, "base_url", redactURL(v.baseURL),
			"config", fp, "backend", h.Get(routerBackendHeader))
	}
}

func decodeVLLM(data []byte, n, topK int) ([]Result, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var top any
	if err := dec.Decode(&top); err != nil {
		return nil, &InvalidResponseError{Class: "JSONDecodeError", Msg: "the rerank answer is not JSON"}
	}
	obj, ok := top.(map[string]any)
	if !ok {
		return nil, invalid("rerank answer is not a JSON object")
	}
	rawResults, ok := obj["results"]
	if !ok {
		return nil, missingKey("results")
	}
	results, ok := rawResults.([]any)
	if !ok {
		return nil, invalid("rerank results is not a list")
	}
	if len(results) > n {
		return nil, invalid("rerank returned %d results for a pool of %d", len(results), n)
	}
	out := make([]Result, 0, len(results))
	for _, it := range results {
		item, ok := it.(map[string]any)
		if !ok {
			return nil, invalid("rerank returned a result that is not an object")
		}
		ri, ok := item["index"]
		if !ok {
			return nil, missingKey("index")
		}
		rs, ok := item["relevance_score"]
		if !ok {
			return nil, missingKey("relevance_score")
		}
		num, isNum := ri.(json.Number)
		if !isNum {
			return nil, invalid("rerank returned an out-of-range index (pool size %d)", n)
		}
		k, ok := intIndex(json.RawMessage(num), n)
		if !ok {
			return nil, invalid("rerank returned an out-of-range index (pool size %d)", n)
		}
		sn, isNum := rs.(json.Number)
		if !isNum {
			return nil, invalid("rerank returned a non-numeric relevance_score")
		}
		f, err := strconv.ParseFloat(string(sn), 64)
		if (err != nil && !errors.Is(err, strconv.ErrRange)) || math.IsInf(f, 0) || math.IsNaN(f) {
			return nil, invalid("rerank returned a non-numeric relevance_score")
		}
		out = append(out, Result{Index: k, Score: f})
	}
	seen := make(map[int]bool, len(out))
	for _, r := range out {
		if seen[r.Index] {
			return nil, invalid("rerank returned duplicate indices")
		}
		seen[r.Index] = true
	}
	if len(out) != n {
		return nil, invalid("rerank returned %d results for a pool of %d", len(out), n)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		return out[i].Index < out[j].Index
	})
	if topK != NoTopK && topK < len(out) {
		out = out[:topK]
	}
	return out, nil
}

// routerErrorType is scorers._router_error_type: error.type of a model
// router error body, stripped, first line, at most 64 characters.
func routerErrorType(data []byte) string {
	var body map[string]any
	if json.Unmarshal(data, &body) != nil {
		return ""
	}
	e, _ := body["error"].(map[string]any)
	t, _ := e["type"].(string)
	t = strings.TrimSpace(t)
	if t == "" {
		return ""
	}
	return upstreamText(pyFirstLine(t), routerErrorTypeMaxRunes)
}

// errorExcerpt is scorers._error_message_excerpt (log only).
func errorExcerpt(data []byte) string {
	var body map[string]any
	if json.Unmarshal(data, &body) != nil {
		return ""
	}
	var msg string
	if e, ok := body["error"].(map[string]any); ok {
		msg, _ = e["message"].(string)
	} else {
		msg, _ = body["detail"].(string)
	}
	msg = strings.Join(strings.Fields(msg), " ")
	return truncateRunes(msg, vllmLogBodyMax)
}

// parseRetryAfter is scorers.parse_retry_after: whole seconds or nil.
func parseRetryAfter(v string) *int {
	v = strings.TrimSpace(v)
	if v == "" {
		return nil
	}
	for i := 0; i < len(v); i++ {
		if v[i] < '0' || v[i] > '9' {
			return nil
		}
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return nil
	}
	return &n
}
