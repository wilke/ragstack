package retrieval

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"time"

	"github.com/ragstack/ragstack/internal/settings"
	"github.com/ragstack/ragstack/internal/tenantapi/filters"
	"github.com/ragstack/ragstack/internal/tenantapi/rerank"
	"github.com/ragstack/ragstack/internal/tenantapi/text"
	"github.com/ragstack/ragstack/internal/tenantapi/vector"
	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

// VectorSearcher is the part of vector.Collection retrieval uses.
type VectorSearcher interface {
	Search(ctx context.Context, scope filters.Scoped, q vector.Query) ([]vector.ScoredChunk, error)
	GetChunks(ctx context.Context, scope filters.Scoped, chunkIDs []string) ([]vector.Chunk, error)
}

// TextSearcher is the part of text.Store retrieval uses.
type TextSearcher interface {
	Search(ctx context.Context, query string, topK int, s filters.Scoped) (text.SearchResult, error)
	SymbolGlossaries(ctx context.Context, chunkIDs []string, s filters.Scoped, timeout time.Duration) (map[text.GlossaryKey]string, error)
}

// QueryEmbedder is the part of *embed.Embedder retrieval uses: the query
// role, the collection's policy, its output dimension and size check.
type QueryEmbedder interface {
	EmbedQuery(ctx context.Context, text string) ([]float64, error)
}

// Config is the process-wide retrieval configuration (Python reads the same
// values from settings when it builds each HybridRetriever, api/deps.py
// _hybrid_retriever, and in _retrieve_fused).
type Config struct {
	RRFK                int // RRF_K (60)
	CandidateMultiplier int // RETRIEVAL_CANDIDATE_MULTIPLIER (2)
	RerankCandidates    int // RERANK_CANDIDATES (50)
	MaxPerDoc           int // RETRIEVAL_MAX_PER_DOC (0 = off)
	DemoteBoilerplate   bool
	// IsBoilerplate is ingestion/boilerplate.py is_boilerplate under
	// BOILERPLATE_CONFIG_JSON, used for chunks without an is_boilerplate
	// stamp. Required when DemoteBoilerplate is set (New refuses nil: the
	// classifier is not ported yet, and guessing would reorder results).
	IsBoilerplate func(content string) bool
	// GlossaryTimeout is RERANK_GLOSSARY_TIMEOUT; <= 0 turns the lookup off.
	GlossaryTimeout time.Duration
	// StrictMaxWait is RERANKER_STRICT_MAX_WAIT (for a non-chain reranker).
	StrictMaxWait time.Duration
	// PartialLegs is QUERY_PARTIAL_LEGS (default false = parity).
	PartialLegs bool
	// Sleep is passed to rerank.Apply (tests); nil = real sleep.
	Sleep  rerank.SleepFunc
	Logger *slog.Logger
}

func secondsToDuration(s float64) time.Duration {
	if s <= 0 || math.IsNaN(s) {
		return 0
	}
	if s > float64(math.MaxInt64)/float64(time.Second) {
		return time.Duration(math.MaxInt64)
	}
	return time.Duration(s * float64(time.Second))
}

// ConfigFromSettings reads the retrieval settings. IsBoilerplate is left
// nil: the caller supplies the classifier.
func ConfigFromSettings(s *settings.Settings) Config {
	return Config{
		RRFK:                s.RRFK,
		CandidateMultiplier: s.RetrievalCandidateMultiplier,
		RerankCandidates:    s.RerankCandidates,
		MaxPerDoc:           s.RetrievalMaxPerDoc,
		DemoteBoilerplate:   s.RetrievalDemoteBoilerplate,
		GlossaryTimeout:     secondsToDuration(s.RerankGlossaryTimeout),
		StrictMaxWait:       secondsToDuration(s.RerankerStrictMaxWait),
		PartialLegs:         s.QueryPartialLegs,
	}
}

// Retriever runs retrieval. It holds no per-request state and is safe for
// concurrent use.
type Retriever struct {
	cfg   Config
	shape shaping
	log   *slog.Logger
	gwarn *glossaryWarn
}

// New checks cfg and returns a Retriever.
func New(cfg Config) (*Retriever, error) {
	if cfg.RRFK < 0 {
		return nil, errors.New("retrieval: RRF_K must be >= 0")
	}
	if cfg.CandidateMultiplier < 1 {
		return nil, errors.New("retrieval: RETRIEVAL_CANDIDATE_MULTIPLIER must be >= 1")
	}
	if cfg.DemoteBoilerplate && cfg.IsBoilerplate == nil {
		return nil, errors.New("retrieval: RETRIEVAL_DEMOTE_BOILERPLATE needs a boilerplate classifier, and none is configured")
	}
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	return &Retriever{
		cfg:   cfg,
		shape: shaping{maxPerDoc: cfg.MaxPerDoc, demote: cfg.DemoteBoilerplate, isBoilerplate: cfg.IsBoilerplate},
		log:   log,
		gwarn: newGlossaryWarn(),
	}, nil
}

// Collection is one collection a request reads: its stores, its embedder
// and the caller's scope in it. Scope is built by the caller (tenancy,
// with the request's filters, exclude_boilerplate included) and is passed
// unchanged to every store call for this collection: both legs, the
// glossary lookup and context expansion. This package never builds,
// widens or replaces a scope. Scope must have been made for ID
// (filters.Scoped.For): Retrieve refuses any other with ErrInvalidRequest
// wrapping filters.ErrWrongCollection, before any I/O.
type Collection struct {
	// ID is the registry id: the stamp on a multi-collection request, and
	// the collection the Scope is bound to. Always required.
	ID       string
	Vector   VectorSearcher
	Text     TextSearcher
	Embedder QueryEmbedder
	Scope    filters.Scoped
}

// Request is one retrieval, as _retrieve_fused, _glossary_for_sources and
// _expand_sources receive it (query.py:1217-1243).
type Request struct {
	// Query is the caller's query: the one the reranker scores against.
	Query string
	// Variants are the rewrite variants to retrieve for (_expand_query's
	// output, original first). Empty means [Query].
	Variants []string
	TopK     int
	// Mode is retrieval_mode: hybrid | vector | bm25 (anything else runs
	// both legs, as HybridRetriever.retrieve does).
	Mode string
	// Multi is true when the request named `collections` (even one): the
	// results are then stamped with the collection id (#253).
	Multi       bool
	Collections []Collection

	Rerank           *bool // nil = server default; false = skip
	RerankCandidates *int
	// Reranker is the active reranker (the server's or the per-request
	// override); nil = none configured.
	Reranker       rerank.Reranker
	RerankRequired bool

	ContextWindow         int
	IncludeSymbolGlossary bool
}

// Result is what the handler turns into a response.
type Result struct {
	Sources []wire.Source
	// Degraded holds this step's entries in Python's order: partial legs
	// (only with QUERY_PARTIAL_LEGS) then rerank. The handler prepends its
	// own (embedding input, rewrite).
	Degraded []wire.DegradedEntry
	// RerankerModel is reranker_model ("" = omit).
	RerankerModel string
	// RerankVerdict is the dependency-health verdict to record when the
	// reranker is the server's own (the handler decides).
	RerankVerdict rerank.Verdict
	// Scored is the final ranked list behind Sources.
	Scored []Scored
}

func (r *Retriever) stage(ctx context.Context, name string) func() {
	if rq := obsFrom(ctx); rq != nil {
		return rq.Time(name)
	}
	return func() {}
}
