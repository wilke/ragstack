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
	"unicode"
	"unicode/utf8"

	"github.com/ragstack/ragstack/internal/settings"
	"github.com/ragstack/ragstack/internal/tenantapi/filters"
)

// SearchHNSWEFMax is QDRANT_SEARCH_HNSW_EF_MAX (config.py).
const SearchHNSWEFMax = 4096

// countExactBound is _COUNT_TIMEOUT_S: the exact count, and the estimate
// sent after it times out, carry ?timeout=5 (Qdrant's own bound, answered
// with a 5xx saying "timed out", or 408) and are bounded at 5 s here too. A var so tests can shorten it.
var countExactBound = 5 * time.Second

// DefaultTimeout bounds one call when Config.Timeout is 0: httpx's own
// default (httpx/_config.py DEFAULT_TIMEOUT_CONFIG = Timeout(timeout=5.0)),
// which is what Python's client fell back to before QDRANT_TIMEOUT existed
// (python/ragstack/config.py:122-127). Settings default QDRANT_TIMEOUT to
// 30 s (config.py:128), so this applies only to a hand-built Config or an
// explicit QDRANT_TIMEOUT=0. A call never runs without a deadline.
const DefaultTimeout = 5 * time.Second

// defaultTimeout is DefaultTimeout as a var so tests can shorten it.
var defaultTimeout = DefaultTimeout

// DefaultMaxReplyBytes is the cap on a 2xx reply body when
// Config.MaxReplyBytes is 0. A search of a few hundred points with payloads
// is well under 1 MiB; a reply above the cap is a typed
// KindReplyTooLarge error, never silently truncated.
const DefaultMaxReplyBytes = 32 << 20

// maxErrorBodyBytes is how much of a non-2xx body is read (and discarded,
// so the connection can be reused); error text never carries the body.
const maxErrorBodyBytes = 64 << 10

// Transport bounds of the default transport (no QDRANT_* setting names
// them): httpx's default Limits (max_connections=100,
// max_keepalive_connections=20), per instance.
const (
	maxConnsPerHost     = 100
	maxIdleConnsPerHost = 20
)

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
	// Timeout is QDRANT_TIMEOUT: an upper bound on one call, applied on top
	// of the caller's context (the earlier deadline wins). 0 =
	// DefaultTimeout; there is no unbounded call.
	Timeout time.Duration
	// MaxReplyBytes caps a 2xx reply body; 0 = DefaultMaxReplyBytes.
	MaxReplyBytes int64
	// OnScopeDrop, when set, is called once per Search reply that held
	// points whose payload tenant_id is outside the scope's tenants (they
	// are dropped; see ScopeDrop). It must not block.
	OnScopeDrop func(ScopeDrop)
	// HNSWEF is QDRANT_SEARCH_HNSW_EF, sent as params.hnsw_ef with every
	// search when set (1..SearchHNSWEFMax).
	HNSWEF *int
	// Transport overrides the HTTP transport (tests). nil = a clone of
	// http.DefaultTransport per instance with MaxConnsPerHost 100,
	// MaxIdleConnsPerHost 20 and ResponseHeaderTimeout equal to the
	// per-call timeout (never shorter than a call may take). Redirects are
	// never followed, whatever the transport.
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
	// Collection is the handle for one registry entry: entryID is the
	// entry's id and physical its Qdrant collection name. The handle reads
	// only under a filters.Scoped made for entryID.
	Collection(entryID, physical string) (Collection, error)
	// Healthcheck is the liveness probe of the default instance
	// (GET /collections; never creates anything).
	Healthcheck(ctx context.Context) error
	// Close releases idle connections.
	Close()
}

// Collection is one registry entry's physical collection. Every point read
// takes a filters.Scoped and first checks that it was made for this handle's
// entry (filters.Scoped.For): a Scoped made for another entry is refused
// with filters.ErrWrongCollection and nothing is sent, even when both
// entries share the physical collection. See the package doc.
type Collection interface {
	// Name is the physical collection name.
	Name() string
	// EntryID is the registry entry id the handle was built for.
	EntryID() string
	// Search is QdrantVectorStore.search: nearest points to q.Vector under
	// scope, best first.
	Search(ctx context.Context, scope filters.Scoped, q Query) ([]ScoredChunk, error)
	// GetChunks is QdrantVectorStore.get_chunks: chunks by chunk id, in
	// request order (first occurrence), omitting ids that are missing or
	// whose payload does not match scope.
	GetChunks(ctx context.Context, scope filters.Scoped, chunkIDs []string) ([]Chunk, error)
	// CountTenants is QdrantVectorStore.count_tenants: the number of points
	// matching scope, exact within 5 s; when (only when) the exact count
	// times out (here or as reported by Qdrant), Qdrant's estimate, bounded at
	// 5 s too. Built from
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
	onDrop    func(ScopeDrop)
}

type endpoint struct {
	base     string // no trailing slash
	client   *http.Client
	apiKey   settings.Hidden[string]
	timeout  time.Duration // > 0
	maxReply int64         // > 0
}

// noRedirect makes a 3xx the final answer: following one would re-send the
// api-key (and, for 307/308, the vector and tenant filter) to whatever host
// the Location names, and a 302/303 would turn the scoped POST into an
// unfiltered GET. Python's httpx client does not follow redirects either
// (follow_redirects=False); do() reports the 3xx as KindUpstream.
func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// NewPool validates cfg and builds the pool. It sends nothing.
func NewPool(cfg Config) (*Pool, error) {
	if cfg.HNSWEF != nil && (*cfg.HNSWEF < 1 || *cfg.HNSWEF > SearchHNSWEFMax) {
		return nil, fmt.Errorf("vector: QDRANT_SEARCH_HNSW_EF=%d is not an integer in 1..%d", *cfg.HNSWEF, SearchHNSWEFMax)
	}
	if cfg.Timeout < 0 {
		return nil, errors.New("vector: QDRANT_TIMEOUT must not be negative")
	}
	if cfg.MaxReplyBytes < 0 {
		return nil, errors.New("vector: MaxReplyBytes must not be negative")
	}
	timeout := cfg.Timeout
	if timeout == 0 {
		timeout = defaultTimeout
	}
	maxReply := cfg.MaxReplyBytes
	if maxReply == 0 {
		maxReply = DefaultMaxReplyBytes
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
			tr := http.DefaultTransport.(*http.Transport).Clone()
			tr.MaxConnsPerHost = maxConnsPerHost
			tr.MaxIdleConnsPerHost = maxIdleConnsPerHost
			// The per-call context deadline is the real bound; the header
			// timeout only backs it up and must not cut a call shorter.
			tr.ResponseHeaderTimeout = timeout
			rt = tr
		}
		ep := &endpoint{base: base, client: &http.Client{Transport: rt, CheckRedirect: noRedirect},
			apiKey: cfg.APIKey, timeout: timeout, maxReply: maxReply}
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
	p.onDrop = cfg.OnScopeDrop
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

// Collection returns the handle; it sends nothing. entryID and physical must
// be the id and the physical name of one registry Entry, never values taken
// from request data; an empty entryID is refused (ErrInvalidArgument);
// as defence in depth, "", ".", "..", and any name holding a path separator
// ('/' or '\\') or a control character are refused (ErrInvalidArgument),
// so a name can never address another URL path on the store.
func (p *Pool) Collection(entryID, physical string) (Collection, error) {
	if err := checkEntryID(entryID); err != nil {
		return nil, err
	}
	if err := checkCollectionName(physical); err != nil {
		return nil, err
	}
	return &remote{ep: p.endpointFor(physical), id: entryID, name: physical, hnswEF: p.hnswEF, onDrop: p.onDrop}, nil
}

// checkEntryID refuses a handle that belongs to no registry entry: no
// Scoped could ever be checked against it.
func checkEntryID(entryID string) error {
	if strings.TrimSpace(entryID) == "" {
		return fmt.Errorf("%w: empty registry entry id", ErrInvalidArgument)
	}
	return nil
}

func checkCollectionName(physical string) error {
	switch physical {
	case "":
		return fmt.Errorf("%w: empty collection name", ErrInvalidArgument)
	case ".", "..":
		return fmt.Errorf("%w: collection name is a path segment", ErrInvalidArgument)
	}
	for _, r := range physical {
		if r == '/' || r == '\\' {
			return fmt.Errorf("%w: collection name holds a path separator", ErrInvalidArgument)
		}
		if unicode.IsControl(r) || r == utf8.RuneError {
			return fmt.Errorf("%w: collection name holds a control character", ErrInvalidArgument)
		}
	}
	return nil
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
	id     string // registry entry id
	name   string
	hnswEF *int
	onDrop func(ScopeDrop)
}

func (r *remote) Name() string    { return r.name }
func (r *remote) EntryID() string { return r.id }

func (r *remote) path(suffix string) string {
	return "/collections/" + url.PathEscape(r.name) + suffix
}

func (r *remote) Search(ctx context.Context, scope filters.Scoped, q Query) ([]ScoredChunk, error) {
	if err := scope.For(r.id); err != nil {
		return nil, err
	}
	if len(q.Vector) == 0 || q.TopK < 1 {
		return nil, fmt.Errorf("%w: search needs a vector and top_k >= 1", ErrInvalidArgument)
	}
	body, err := searchBody(scope, q, r.hnswEF)
	if err != nil {
		return nil, err
	}
	tenants, err := scope.Tenants()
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
	kept, dropped := keepInTenants(out, tenants)
	if dropped > 0 && r.onDrop != nil {
		r.onDrop(ScopeDrop{Op: "search", Collection: r.name, Dropped: dropped})
	}
	return kept, nil
}

func (r *remote) GetChunks(ctx context.Context, scope filters.Scoped, chunkIDs []string) ([]Chunk, error) {
	if err := scope.For(r.id); err != nil {
		return nil, err
	}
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
	if err := scope.For(r.id); err != nil {
		return 0, err
	}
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
		n, derr := decodeCount(raw)
		if derr != nil {
			return 0, &Error{Kind: KindProtocol, Op: "count", Collection: r.name, Status: 200, err: derr}
		}
		return n, nil
	}
	// Only a timeout of the exact count takes the estimate (Python:
	// _count_timed_out, see countTimedOut): this client's bound, or Qdrant
	// reporting that the ?timeout=5 expired server-side. Every other failure is returned as it
	// is. A timeout of the caller's own deadline is returned too: there is
	// no time left for a second request.
	if !countTimedOut(err) {
		return 0, err
	}
	if ctx.Err() != nil {
		return 0, &Error{Kind: classifyTransport(ctx.Err(), ctx), Op: "count", Collection: r.name, err: ctx.Err()}
	}
	// The estimate is bounded like the exact count (Python sends it with
	// timeout=_COUNT_TIMEOUT_S as well).
	raw, err = r.ep.do(ctx, "count", r.name, http.MethodPost, r.path("/points/count"), "timeout=5", estimate, countExactBound)
	if err != nil {
		return 0, err
	}
	n, err := decodeCount(raw)
	if err != nil {
		return 0, &Error{Kind: KindProtocol, Op: "count", Collection: r.name, Status: 200, err: err}
	}
	return n, nil
}

// countTimedOut reports whether an exact count failed by running out of
// time (Python: _count_timed_out): this client's timeout (KindTimeout),
// Qdrant answering 408, or Qdrant answering a 5xx whose error text says
// "timed out" (how Qdrant reports its own ?timeout= expiring, e.g. a 500
// "... Timeout error: Operation 'count' timed out after 5s").
func countTimedOut(err error) bool {
	var e *Error
	if !errors.As(err, &e) {
		return false
	}
	switch {
	case e.Kind == KindTimeout:
		return true
	case e.Status == http.StatusRequestTimeout:
		return true
	case e.Status >= 500 && e.timedOut:
		return true
	}
	return false
}

// reportsTimeout reports whether a 5xx error body says "timed out" (matched
// case-insensitively; the rest of the sentence is not relied on).
func reportsTimeout(status int, body []byte) bool {
	return status >= 500 && strings.Contains(strings.ToLower(string(body)), "timed out")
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
// extra upper bound below the endpoint's timeout. Every call runs under a
// deadline: the earlier of the caller's and the endpoint timeout (or bound).
func (ep *endpoint) do(parent context.Context, op, coll, method, path, query string, body []byte, bound time.Duration) ([]byte, error) {
	limit := ep.timeout
	if bound > 0 && bound < limit {
		limit = bound
	}
	ctx, cancel := context.WithTimeout(parent, limit)
	defer cancel()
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
	// Status first: a non-2xx (a 3xx included: redirects are not followed)
	// is never decoded, and only a bounded prefix of its body is read.
	if resp.StatusCode != 200 && resp.StatusCode != 201 && resp.StatusCode != 202 {
		prefix, _ := io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		return nil, &Error{
			Kind: kindOfStatus(resp.StatusCode), Op: op, Collection: coll, Status: resp.StatusCode,
			Elapsed: time.Since(started), timedOut: reportsTimeout(resp.StatusCode, prefix),
		}
	}
	if resp.ContentLength > ep.maxReply {
		return nil, &Error{Kind: KindReplyTooLarge, Op: op, Collection: coll, Status: resp.StatusCode, Elapsed: time.Since(started)}
	}
	data, rerr := io.ReadAll(io.LimitReader(resp.Body, ep.maxReply+1))
	elapsed := time.Since(started)
	if rerr != nil {
		return nil, &Error{Kind: classifyTransport(rerr, parent), Op: op, Collection: coll, Status: resp.StatusCode, Elapsed: elapsed, err: rerr}
	}
	if int64(len(data)) > ep.maxReply {
		return nil, &Error{Kind: KindReplyTooLarge, Op: op, Collection: coll, Status: resp.StatusCode, Elapsed: elapsed}
	}
	return data, nil
}

// ScopeDrop reports Search points dropped by the payload tenant re-check:
// a point whose payload carries tenant_id with no value among the scope's
// Tenants() (Qdrant applied a filter it should not have answered with).
// The request still succeeds with the remaining points. Python's search
// does NOT re-check (it trusts the store's filter); this is Go-only defence
// in depth and changes no byte sent.
type ScopeDrop struct {
	Op         string // "search"
	Collection string
	Dropped    int
}

// keepInTenants drops points whose payload tenant_id is present and holds no
// tenant of the scope. A string matches by equality; a list (Qdrant's
// MatchAny over an array field) by any string element; any other value
// cannot satisfy the tenant MatchAny and is dropped. A point without the
// field is kept (Qdrant could not have matched it, but Python keeps it and
// so do the captures' canned replies).
func keepInTenants(pts []ScoredChunk, tenants []string) ([]ScoredChunk, int) {
	in := func(v any) bool {
		s, ok := v.(string)
		if !ok {
			return false
		}
		for _, t := range tenants {
			if s == t {
				return true
			}
		}
		return false
	}
	kept := pts[:0]
	dropped := 0
	for _, p := range pts {
		v, present := p.Chunk.Metadata[filters.OwnerField]
		ok := !present
		if present {
			if list, isList := v.([]any); isList {
				for _, e := range list {
					if in(e) {
						ok = true
						break
					}
				}
			} else {
				ok = in(v)
			}
		}
		if ok {
			kept = append(kept, p)
		} else {
			dropped++
		}
	}
	return kept, dropped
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
