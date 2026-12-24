package text

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ragstack/ragstack/internal/settings"
)

// BackendElasticsearch is the TEXT_BACKEND value that selects Elasticsearch;
// any other value is the memory-empty backend (the app refuses it under
// REQUIRE_DURABLE_BACKENDS, as Python does).
const BackendElasticsearch = "elasticsearch"

// Options configure a Pool.
type Options struct {
	Backend string // TEXT_BACKEND
	// URL is ELASTICSEARCH_URL. An Endpoint keeps any userinfo in an
	// unexported field and prints only the redacted form.
	URL Endpoint
	// Routes is ES_COLLECTION_ROUTES: physical index name → base URL. Every
	// key must pass ValidateIndexName.
	Routes map[string]Endpoint
	// APIKey (ELASTICSEARCH_API_KEY) is sent to the default AND every routed
	// cluster, as _build_text_index_for does (plan Q7).
	APIKey settings.Hidden[string]
	// Timeout is ELASTICSEARCH_TIMEOUT in seconds; nil = DefaultTimeout.
	// It must be finite and > 0; it is clamped to [MinTimeout, MaxTimeout].
	Timeout       *float64
	GlossaryBoost float64 // TEXT_SYMBOL_GLOSSARY_BOOST
	// TotalTimeout bounds all attempts of one call together (retries and
	// back-off included). 0: when the caller's context has no deadline, twice
	// the call's per-attempt timeout; when it has one, the context alone.
	TotalTimeout time.Duration
	// MaxResponseBytes caps a 2xx body; 0 = DefaultMaxResponseBytes.
	MaxResponseBytes int64
	// Transport replaces the per-URL HTTP transport (tests).
	Transport http.RoundTripper
}

// OptionsFrom reads the text settings. It refuses an ES_COLLECTION_ROUTES
// key that is not a single concrete index name (ValidateIndexName) and an
// ELASTICSEARCH_TIMEOUT that is not finite or not > 0.
func OptionsFrom(s *settings.Settings) (Options, error) {
	o := Options{
		Backend:       s.TextBackend,
		URL:           NewEndpoint(s.ElasticsearchURL),
		APIKey:        s.ElasticsearchAPIKey,
		Timeout:       s.ElasticsearchTimeout,
		GlossaryBoost: s.TextSymbolGlossaryBoost,
	}
	if o.Timeout != nil {
		if _, err := clampTimeout(*o.Timeout); err != nil {
			return Options{}, err
		}
	}
	if len(s.ESCollectionRoutes) > 0 {
		o.Routes = make(map[string]Endpoint, len(s.ESCollectionRoutes))
		for k, v := range s.ESCollectionRoutes {
			if err := ValidateIndexName(k); err != nil {
				return Options{}, fmt.Errorf("ES_COLLECTION_ROUTES: %w", err)
			}
			o.Routes[k] = NewEndpoint(v)
		}
	}
	return o, nil
}

// Pool hands out Stores by physical index name, one HTTP client per
// distinct base URL (es_url_for: a routed index goes to its own cluster,
// every other index to ELASTICSEARCH_URL). It is safe for concurrent use.
type Pool struct {
	memory  bool
	defURL  Endpoint
	routes  map[string]Endpoint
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
		routes:  map[string]Endpoint{},
		boost:   normBoost(o.GlossaryBoost),
		clients: map[string]*client{},
		opts:    o,
	}
	if p.memory {
		return p, nil
	}
	for k, v := range o.Routes {
		if err := ValidateIndexName(k); err != nil {
			return nil, fmt.Errorf("ES_COLLECTION_ROUTES: %w", err)
		}
		p.routes[k] = v
	}
	urls := []Endpoint{o.URL}
	for _, v := range p.routes {
		urls = append(urls, v)
	}
	sort.Slice(urls, func(i, j int) bool { return urls[i].raw < urls[j].raw })
	for _, u := range urls {
		if _, err := p.clientFor(u); err != nil {
			return nil, err
		}
	}
	return p, nil
}

func (p *Pool) endpointFor(index string) Endpoint {
	if u, ok := p.routes[index]; ok {
		return u
	}
	return p.defURL
}

// URLFor is es_url_for: the base URL serving index, REDACTED (userinfo
// removed), for messages and diagnostics; credentials never leave the Pool.
func (p *Pool) URLFor(index string) string {
	return p.endpointFor(index).String()
}

// Store returns the Store of registry entry entryID for a physical index
// name. Both must come from one registry Entry (its ID and its ESIndex()),
// never from request data; an empty entryID is refused. Store
// refuses, with an *IndexNameError, any name Elasticsearch would read as
// more than one index or would refuse (see ValidateIndexName), so one Store
// always addresses exactly one concrete index and the per-collection access
// check cannot be bypassed by a pattern.
func (p *Pool) Store(entryID, index string) (Store, error) {
	if strings.TrimSpace(entryID) == "" {
		return nil, errors.New("text: a Store needs the registry entry id it is built for")
	}
	if err := ValidateIndexName(index); err != nil {
		return nil, err
	}
	if p.memory {
		return Memory(entryID, index), nil
	}
	cl, err := p.clientFor(p.endpointFor(index))
	if err != nil {
		return nil, err
	}
	return &esIndex{cl: cl, id: entryID, name: index, boost: p.boost}, nil
}

func (p *Pool) clientFor(u Endpoint) (*client, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if c, ok := p.clients[u.raw]; ok {
		return c, nil
	}
	c, err := newClient(u.raw, p.opts)
	if err != nil {
		return nil, err
	}
	p.clients[u.raw] = c
	return c, nil
}

// String, GoString and Format keep every fmt verb (including %+v and %#v,
// which would otherwise print the unexported fields, raw URLs among them)
// to the backend and the redacted default URL.
func (p *Pool) String() string {
	if p == nil {
		return "text.Pool(nil)"
	}
	if p.memory {
		return "text.Pool(memory)"
	}
	return fmt.Sprintf("text.Pool(elasticsearch %s, %d routes)", p.defURL.String(), len(p.routes))
}

// GoString is String.
func (p *Pool) GoString() string { return p.String() }

// Format handles every fmt verb.
func (p *Pool) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, p.String()) }

// Close releases idle connections.
func (p *Pool) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.clients {
		c.hc.CloseIdleConnections()
	}
}
