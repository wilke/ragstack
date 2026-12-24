package text

import (
	"errors"
	"net/http"
	"sort"
	"sync"

	"github.com/ragstack/ragstack/internal/settings"
)

// BackendElasticsearch is the TEXT_BACKEND value that selects Elasticsearch;
// any other value is the memory-empty backend (the app refuses it under
// REQUIRE_DURABLE_BACKENDS, as Python does).
const BackendElasticsearch = "elasticsearch"

// Options configure a Pool.
type Options struct {
	Backend string            // TEXT_BACKEND
	URL     string            // ELASTICSEARCH_URL
	Routes  map[string]string // ES_COLLECTION_ROUTES: physical index name → base URL
	// APIKey (ELASTICSEARCH_API_KEY) is sent to the default AND every routed
	// cluster, as _build_text_index_for does (plan Q7).
	APIKey        settings.Hidden[string]
	Timeout       *float64 // ELASTICSEARCH_TIMEOUT seconds; nil = DefaultTimeout
	GlossaryBoost float64  // TEXT_SYMBOL_GLOSSARY_BOOST
	// Transport replaces the per-URL HTTP transport (tests).
	Transport http.RoundTripper
}

// OptionsFrom reads the text settings.
func OptionsFrom(s *settings.Settings) Options {
	return Options{
		Backend:       s.TextBackend,
		URL:           s.ElasticsearchURL,
		Routes:        s.ESCollectionRoutes,
		APIKey:        s.ElasticsearchAPIKey,
		Timeout:       s.ElasticsearchTimeout,
		GlossaryBoost: s.TextSymbolGlossaryBoost,
	}
}

// Pool hands out Stores by physical index name, one HTTP client per
// distinct base URL (es_url_for: a routed index goes to its own cluster,
// every other index to ELASTICSEARCH_URL). It is safe for concurrent use.
type Pool struct {
	memory  bool
	defURL  string
	routes  map[string]string
	boost   float64
	mu      sync.Mutex
	clients map[string]*client
	opts    Options
}

// NewPool validates every URL up front (default and routes) so a bad route
// fails at start, not on the first query to it.
func NewPool(o Options) (*Pool, error) {
	p := &Pool{
		memory:  o.Backend != BackendElasticsearch,
		defURL:  o.URL,
		routes:  map[string]string{},
		boost:   normBoost(o.GlossaryBoost),
		clients: map[string]*client{},
		opts:    o,
	}
	if p.memory {
		return p, nil
	}
	for k, v := range o.Routes {
		p.routes[k] = v
	}
	urls := []string{o.URL}
	for _, v := range p.routes {
		urls = append(urls, v)
	}
	sort.Strings(urls)
	for _, u := range urls {
		if _, err := p.clientFor(u); err != nil {
			return nil, err
		}
	}
	return p, nil
}

// URLFor is es_url_for: the base URL serving index.
func (p *Pool) URLFor(index string) string {
	if u, ok := p.routes[index]; ok {
		return u
	}
	return p.defURL
}

// Store returns the Store for a physical index name (a registry entry's
// ESIndex()).
func (p *Pool) Store(index string) (Store, error) {
	if index == "" {
		return nil, errors.New("text: empty index name")
	}
	if p.memory {
		return Memory(index), nil
	}
	cl, err := p.clientFor(p.URLFor(index))
	if err != nil {
		return nil, err
	}
	return &esIndex{cl: cl, name: index, boost: p.boost}, nil
}

func (p *Pool) clientFor(u string) (*client, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if c, ok := p.clients[u]; ok {
		return c, nil
	}
	c, err := newClient(u, p.opts.APIKey, p.opts.Timeout, p.opts.Transport)
	if err != nil {
		return nil, err
	}
	p.clients[u] = c
	return c, nil
}

// Close releases idle connections.
func (p *Pool) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.clients {
		c.hc.CloseIdleConnections()
	}
}
