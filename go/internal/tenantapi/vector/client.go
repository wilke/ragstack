package vector

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ragstack/ragstack/internal/settings"
	"github.com/ragstack/ragstack/internal/tenantapi/filters"
)

// SearchHNSWEFMax is QDRANT_SEARCH_HNSW_EF_MAX (config.py).
const SearchHNSWEFMax = 4096

// countExactBound is _COUNT_TIMEOUT_S: the exact count is sent with
// ?timeout=5 and bounded at 5 s here too (qdrant-client sets the httpx
// timeout from that parameter). A var so tests can shorten it.
var countExactBound = 5 * time.Second

// maxReplyBytes bounds a reply body read (a search reply with payloads of
// a few hundred points is well under this).
const maxReplyBytes = 256 << 20

// Config is what a Pool needs. Build it with ConfigFromSettings.
type Config struct {
	// URL is QDRANT_URL, the default instance.
	URL string
	// Routes is QDRANT_COLLECTION_ROUTES: physical collection name → base
	// URL of the instance that serves it.
	Routes map[string]string
	// APIKey is QDRANT_API_KEY, sent as the "api-key" header to every
	// instance (the default and every route) when non-empty.
	APIKey settings.Hidden[string]
	// Timeout is QDRANT_TIMEOUT: an upper bound on one call. 0 = the
	// caller's context only.
	Timeout time.Duration
	// HNSWEF is QDRANT_SEARCH_HNSW_EF, sent as params.hnsw_ef with every
	// search when set (1..SearchHNSWEFMax).
	HNSWEF *int
	// Transport overrides the HTTP transport (tests). nil = a clone of
	// http.DefaultTransport per instance.
	Transport http.RoundTripper
}

// ConfigFromSettings is the Pool configuration of a tenant's settings.
func ConfigFromSettings(s *settings.Settings) Config {
	routes := make(map[string]string, len(s.QdrantCollectionRoutes))
	for k, v := range s.QdrantCollectionRoutes {
		routes[k] = v
	}
	var ef *int
	if s.QdrantSearchHNSWEF != nil {
		v := *s.QdrantSearchHNSWEF
		ef = &v
	}
	return Config{
		URL:     s.QdrantURL,
		Routes:  routes,
		APIKey:  s.QdrantAPIKey,
		Timeout: time.Duration(s.QdrantTimeout) * time.Second,
		HNSWEF:  ef,
	}
}

// Backend is what the API wires: a Qdrant Pool or the Empty backend.
type Backend interface {
	// Collection is the handle for one PHYSICAL collection name.
	Collection(physical string) (Collection, error)
	// Healthcheck is the liveness probe of the default instance
	// (GET /collections; never creates anything).
	Healthcheck(ctx context.Context) error
	// Close releases idle connections.
	Close()
}

// Collection is one physical collection. Every point read takes a
// filters.Scoped; see the package doc.
type Collection interface {
	Name() string
	// Search is QdrantVectorStore.search: nearest points to q.Vector under
	// scope, best first.
	Search(ctx context.Context, scope filters.Scoped, q Query) ([]ScoredChunk, error)
	// GetChunks is QdrantVectorStore.get_chunks: chunks by chunk id, in
	// request order (first occurrence), omitting ids that are missing or
	// whose payload does not match scope.
	GetChunks(ctx context.Context, scope filters.Scoped, chunkIDs []string) ([]Chunk, error)
	// CountTenants is QdrantVectorStore.count_tenants: the number of points
	// matching scope, exact within 5 s, else Qdrant's estimate. Built from
	// a Scoped over an empty filters.Expr it sends exactly Python's body.
	CountTenants(ctx context.Context, scope filters.Scoped) (int64, error)
	// Info is QdrantVectorStore.collection_health plus the vectors config:
	// WHOLE-collection counters, for admin stats and health only.
	Info(ctx context.Context) (CollectionInfo, error)
}

// Query is a search's parameters beyond the scope.
type Query struct {
	// Vector is the query embedding (float64, as Python's list[float]).
	Vector []float64
	// TopK is the limit, >= 1.
	TopK int
	// ScoreThreshold, when set, is sent as score_threshold. Python never
	// sets one; leave nil for parity.
	ScoreThreshold *float64
}

// Pool is the Qdrant backend: one HTTP client per distinct base URL,
// collections resolved through the routes by physical name.
type Pool struct {
	def       *endpoint
	routes    map[string]*endpoint // physical name → endpoint
	endpoints []*endpoint
	hnswEF    *int
}

type endpoint struct {
	base    string // no trailing slash
	client  *http.Client
	apiKey  settings.Hidden[string]
	timeout time.Duration
}

// NewPool validates cfg and builds the pool. It sends nothing.
func NewPool(cfg Config) (*Pool, error) {
	if cfg.HNSWEF != nil && (*cfg.HNSWEF < 1 || *cfg.HNSWEF > SearchHNSWEFMax) {
		return nil, fmt.Errorf("vector: QDRANT_SEARCH_HNSW_EF=%d is not an integer in 1..%d", *cfg.HNSWEF, SearchHNSWEFMax)
	}
	if cfg.Timeout < 0 {
		return nil, errors.New("vector: QDRANT_TIMEOUT must not be negative")
	}
	byBase := map[string]*endpoint{}
	p := &Pool{routes: map[string]*endpoint{}}
	get := func(name, raw string) (*endpoint, error) {
		base, err := normaliseBase(raw)
		if err != nil {
			return nil, fmt.Errorf("vector: %s: %w", name, err)
		}
		if ep, ok := byBase[base]; ok {
			return ep, nil
		}
		rt := cfg.Transport
		if rt == nil {
			rt = http.DefaultTransport.(*http.Transport).Clone()
		}
		ep := &endpoint{base: base, client: &http.Client{Transport: rt}, apiKey: cfg.APIKey, timeout: cfg.Timeout}
		byBase[base] = ep
		p.endpoints = append(p.endpoints, ep)
		return ep, nil
	}
	var err error
	if p.def, err = get("QDRANT_URL", cfg.URL); err != nil {
		return nil, err
	}
	for coll, raw := range cfg.Routes {
		ep, err := get("QDRANT_COLLECTION_ROUTES["+fmt.Sprintf("%q", coll)+"]", raw)
		if err != nil {
			return nil, err
		}
		p.routes[coll] = ep
	}
	if cfg.HNSWEF != nil {
		v := *cfg.HNSWEF
		p.hnswEF = &v
	}
	return p, nil
}

func normaliseBase(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", errors.New("not an http(s) base URL")
	}
	if u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("a base URL carries no credentials, query or fragment")
	}
	return strings.TrimRight(u.String(), "/"), nil
}

// BaseURL is the instance serving a physical collection: its route, else
// QDRANT_URL (store_routing.qdrant_url_for).
func (p *Pool) BaseURL(physical string) string { return p.endpointFor(physical).base }

func (p *Pool) endpointFor(physical string) *endpoint {
	if ep, ok := p.routes[physical]; ok {
		return ep
	}
	return p.def
}

// Collection returns the handle; it sends nothing.
func (p *Pool) Collection(physical string) (Collection, error) {
	if physical == "" {
		return nil, fmt.Errorf("%w: empty collection name", ErrInvalidArgument)
	}
	return &remote{ep: p.endpointFor(physical), name: physical, hnswEF: p.hnswEF}, nil
}

// Healthcheck is QdrantVectorStore.healthcheck on the default instance.
func (p *Pool) Healthcheck(ctx context.Context) error {
	_, err := p.def.do(ctx, "health", "", http.MethodGet, "/collections", "", nil, 0)
	return err
}

// Close releases idle connections on every instance.
func (p *Pool) Close() {
	for _, ep := range p.endpoints {
		ep.client.CloseIdleConnections()
	}
}

type remote struct {
	ep     *endpoint
	name   string
	hnswEF *int
}

func (r *remote) Name() string { return r.name }

func (r *remote) path(suffix string) string {
	return "/collections/" + url.PathEscape(r.name) + suffix
}

func (r *remote) Search(ctx context.Context, scope filters.Scoped, q Query) ([]ScoredChunk, error) {
	if len(q.Vector) == 0 || q.TopK < 1 {
		return nil, fmt.Errorf("%w: search needs a vector and top_k >= 1", ErrInvalidArgument)
	}
	body, err := searchBody(scope, q, r.hnswEF)
	if err != nil {
		return nil, err
	}
	raw, err := r.ep.do(ctx, "search", r.name, http.MethodPost, r.path("/points/query"), "", body, 0)
	if err != nil {
		return nil, err
	}
	out, err := decodeSearch(raw)
	if err != nil {
		return nil, &Error{Kind: KindProtocol, Op: "search", Collection: r.name, Status: 200, err: err}
	}
	return out, nil
}

func (r *remote) GetChunks(ctx context.Context, scope filters.Scoped, chunkIDs []string) ([]Chunk, error) {
	// validate_filters runs first, before the ids / tenants early return.
	if err := scope.CheckChunkKeys(); err != nil {
		return nil, err
	}
	tenants, err := scope.Tenants()
	if err != nil {
		return nil, err
	}
	ids := dedupe(chunkIDs)
	if len(ids) == 0 {
		return nil, nil
	}
	pids := make([]string, 0, len(ids)*len(tenants))
	for _, c := range ids {
		for _, t := range tenants {
			pids = append(pids, PointID(c, t))
		}
	}
	raw, err := r.ep.do(ctx, "retrieve", r.name, http.MethodPost, r.path("/points"), "", retrieveBody(pids), 0)
	if err != nil {
		return nil, err
	}
	recs, err := decodeRetrieve(raw)
	if err != nil {
		return nil, &Error{Kind: KindProtocol, Op: "retrieve", Collection: r.name, Status: 200, err: err}
	}
	found := make(map[string]Chunk, len(recs))
	for _, ch := range recs {
		if !scope.Matches(ch.Metadata) {
			continue
		}
		if _, ok := found[ch.ID]; !ok {
			found[ch.ID] = ch
		}
	}
	out := make([]Chunk, 0, len(found))
	for _, c := range ids {
		if ch, ok := found[c]; ok {
			out = append(out, ch)
		}
	}
	return out, nil
}

func (r *remote) CountTenants(ctx context.Context, scope filters.Scoped) (int64, error) {
	exact, err := countBody(scope, true)
	if err != nil {
		return 0, err
	}
	estimate, err := countBody(scope, false)
	if err != nil {
		return 0, err
	}
	raw, err := r.ep.do(ctx, "count", r.name, http.MethodPost, r.path("/points/count"), "timeout=5", exact, countExactBound)
	if err == nil {
		var n int64
		if n, err = decodeCount(raw); err == nil {
			return n, nil
		}
	}
	// Python falls back to the estimate on ANY exception of the exact
	// count (a timeout on a giant match set is the intended case).
	if ctx.Err() != nil {
		return 0, &Error{Kind: classifyTransport(ctx.Err(), ctx), Op: "count", Collection: r.name, err: ctx.Err()}
	}
	raw, err = r.ep.do(ctx, "count", r.name, http.MethodPost, r.path("/points/count"), "", estimate, 0)
	if err != nil {
		return 0, err
	}
	n, err := decodeCount(raw)
	if err != nil {
		return 0, &Error{Kind: KindProtocol, Op: "count", Collection: r.name, Status: 200, err: err}
	}
	return n, nil
}

func (r *remote) Info(ctx context.Context) (CollectionInfo, error) {
	raw, err := r.ep.do(ctx, "info", r.name, http.MethodGet, r.path(""), "", nil, 0)
	if err != nil {
		return CollectionInfo{}, err
	}
	info, err := decodeInfo(raw)
	if err != nil {
		return CollectionInfo{}, &Error{Kind: KindProtocol, Op: "info", Collection: r.name, Status: 200, err: err}
	}
	return info, nil
}

// do sends one request and returns the 2xx body. bound, when > 0, is an
// extra upper bound below the endpoint's timeout.
func (ep *endpoint) do(parent context.Context, op, coll, method, path, query string, body []byte, bound time.Duration) ([]byte, error) {
	ctx := parent
	limit := ep.timeout
	if bound > 0 && (limit == 0 || bound < limit) {
		limit = bound
	}
	if limit > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(parent, limit)
		defer cancel()
	}
	u := ep.base + path
	if query != "" {
		u += "?" + query
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, &Error{Kind: KindProtocol, Op: op, Collection: coll}
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if !ep.apiKey.IsEmpty() {
		req.Header.Set("api-key", ep.apiKey.Reveal())
	}
	started := time.Now()
	resp, err := ep.client.Do(req)
	if err != nil {
		return nil, &Error{Kind: classifyTransport(err, parent), Op: op, Collection: coll, Elapsed: time.Since(started), err: err}
	}
	defer resp.Body.Close()
	data, rerr := io.ReadAll(io.LimitReader(resp.Body, maxReplyBytes))
	elapsed := time.Since(started)
	if resp.StatusCode != 200 && resp.StatusCode != 201 && resp.StatusCode != 202 {
		return nil, &Error{Kind: kindOfStatus(resp.StatusCode), Op: op, Collection: coll, Status: resp.StatusCode, Elapsed: elapsed}
	}
	if rerr != nil {
		return nil, &Error{Kind: classifyTransport(rerr, parent), Op: op, Collection: coll, Status: resp.StatusCode, Elapsed: elapsed, err: rerr}
	}
	return data, nil
}

func dedupe(ids []string) []string {
	seen := make(map[string]bool, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}
