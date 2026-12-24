package wire

// Bounds the Python request models enforce at validation time
// (python/ragstack/api/routers/query.py:90,96,~243). The top_k ceiling is a
// setting (max_top_k, default 100), so it is checked by CheckTopK.
const (
	MaxRewriteStrategies = 8
	MaxQueryCollections  = 5
	MaxContextWindow     = 3
	DefaultTopK          = 5
	DefaultMaxTopK       = 100
)

// Retrieval modes.
const (
	ModeHybrid = "hybrid"
	ModeVector = "vector"
	ModeBM25   = "bm25"
)

// QueryRequest is the body of POST /v1/query. Build one with
// NewQueryRequest (defaults applied) or DecodeQueryRequest.
//
// Filters keeps number literals as json.Number so the filter grammar (P12) can
// tell 2025 from 2025.0; values are string, json.Number, bool or []any.
// Nullable fields are pointers (Collections: nil means null).
type QueryRequest struct {
	Query              string            `json:"query"`
	TopK               int               `json:"top_k"`
	RewriteStrategies  []string          `json:"rewrite_strategies"`
	Filters            map[string]any    `json:"filters"`
	UseGraph           bool              `json:"use_graph"`
	Stream             bool              `json:"stream"`
	Rerank             *bool             `json:"rerank"`
	RerankCandidates   *int              `json:"rerank_candidates"`
	Collection         *string           `json:"collection"`
	Collections        []string          `json:"collections"`
	RetrievalMode      string            `json:"retrieval_mode"`
	ContextWindow      int               `json:"context_window"`
	ExcludeBoilerplate bool              `json:"exclude_boilerplate"`
	LLM                *string           `json:"llm"`
	Template           *string           `json:"template"`
	TemplateVars       map[string]string `json:"template_vars"`
	Reranker           *string           `json:"reranker"`
	RerankRequired     bool              `json:"rerank_required"`

	// UnencodableTemplateVars names the template_vars keys whose value, as
	// sent, is not a valid UTF-8 string: an unpaired UTF-16 surrogate escape
	// ("\ud800") or a byte sequence that is not UTF-8. The decoder holds such
	// a value as U+FFFD; generation refuses to send a prompt carrying it
	// (set by DecodeQueryRequest; nil when every value is valid).
	UnencodableTemplateVars map[string]bool `json:"-"`
}

// NewQueryRequest returns a request carrying the model defaults.
func NewQueryRequest(query string) QueryRequest {
	return QueryRequest{
		Query: query, TopK: DefaultTopK, RewriteStrategies: []string{"passthrough"},
		Filters: map[string]any{}, UseGraph: true, RetrievalMode: ModeHybrid,
		TemplateVars: map[string]string{},
	}
}

func (r QueryRequest) MarshalJSON() ([]byte, error) {
	type plain QueryRequest
	r.RewriteStrategies = strs(r.RewriteStrategies)
	r.Filters = obj(r.Filters)
	if r.TemplateVars == nil {
		r.TemplateVars = map[string]string{}
	}
	return Marshal(plain(r))
}

// RetrieveRequest is the body of POST /v1/retrieve: QueryRequest without
// stream, llm, template and template_vars, plus include_symbol_glossary.
type RetrieveRequest struct {
	Query                 string         `json:"query"`
	TopK                  int            `json:"top_k"`
	RewriteStrategies     []string       `json:"rewrite_strategies"`
	Filters               map[string]any `json:"filters"`
	UseGraph              bool           `json:"use_graph"`
	Rerank                *bool          `json:"rerank"`
	RerankCandidates      *int           `json:"rerank_candidates"`
	Collection            *string        `json:"collection"`
	Collections           []string       `json:"collections"`
	RetrievalMode         string         `json:"retrieval_mode"`
	ContextWindow         int            `json:"context_window"`
	ExcludeBoilerplate    bool           `json:"exclude_boilerplate"`
	Reranker              *string        `json:"reranker"`
	IncludeSymbolGlossary bool           `json:"include_symbol_glossary"`
	RerankRequired        bool           `json:"rerank_required"`
}

// NewRetrieveRequest returns a request carrying the model defaults.
func NewRetrieveRequest(query string) RetrieveRequest {
	return RetrieveRequest{
		Query: query, TopK: DefaultTopK, RewriteStrategies: []string{"passthrough"},
		Filters: map[string]any{}, UseGraph: true, RetrievalMode: ModeHybrid,
	}
}

func (r RetrieveRequest) MarshalJSON() ([]byte, error) {
	type plain RetrieveRequest
	r.RewriteStrategies = strs(r.RewriteStrategies)
	r.Filters = obj(r.Filters)
	return Marshal(plain(r))
}

// ContextChunk is one neighbour attached to a Source when context_window > 0.
type ContextChunk struct {
	ChunkID  string `json:"chunk_id"`
	Position int    `json:"position"`
	Content  string `json:"content"`
}

// Source is a retrieved chunk. Metadata is always sent ({} when empty, and a
// null value inside it stays null). Context, Collection and SymbolGlossary are
// omitted when unset; SymbolGlossary "" (requested, chunk has none) is sent.
type Source struct {
	DocID          string         `json:"doc_id"`
	ChunkID        string         `json:"chunk_id"`
	Content        string         `json:"content"`
	Score          float64        `json:"score"`
	Metadata       map[string]any `json:"metadata"`
	Context        []ContextChunk `json:"context,omitempty"`
	Collection     *string        `json:"collection,omitempty"`
	SymbolGlossary *string        `json:"symbol_glossary,omitempty"`
}

func (s Source) MarshalJSON() ([]byte, error) {
	type plain Source
	s.Metadata = obj(s.Metadata)
	return Marshal(plain(s))
}

// Degraded components: the contract's DegradedEntry.component enum
// (contracts/schemas/degraded_entry.json), in its order.
//
// ComponentVector and ComponentText are a partial retrieval leg (plan 5.2,
// step P21): on a hybrid request the named leg was unavailable or late and
// the sources were built from the other leg. They are emitted only with
// QUERY_PARTIAL_LEGS=true, and their Reason is one of PartialLegReasons
// (ReasonTimeout, ReasonUnreachable, ReasonError), never an exception
// text. Python never emits them.
const (
	ComponentRerank     = "rerank"
	ComponentGeneration = "generation"
	ComponentRewrite    = "rewrite"
	ComponentGraph      = "graph"
	ComponentContext    = "context"
	ComponentEmbedding  = "embedding"
	ComponentVector     = "vector"
	ComponentText       = "text"
)

// DegradedComponents is the enum in contract order (a test pins it against
// both copies of the contract).
var DegradedComponents = []string{
	ComponentRerank, ComponentGeneration, ComponentRewrite, ComponentGraph,
	ComponentContext, ComponentEmbedding, ComponentVector, ComponentText,
}

// PartialLegReasons are the only reasons a ComponentVector or ComponentText
// entry carries.
var PartialLegReasons = []string{ReasonTimeout, ReasonUnreachable, ReasonError}

// DegradedEntry records a stage that fell back (reason is at most 200 chars).
type DegradedEntry struct {
	Component string `json:"component"`
	Reason    string `json:"reason"`
}

// QueryResponse is the body of POST /v1/query. Every pointer field and
// Degraded is omitted when unset (Degraded: when empty, never []).
type QueryResponse struct {
	Answer           string          `json:"answer"`
	Sources          []Source        `json:"sources"`
	RewrittenQueries []string        `json:"rewritten_queries"`
	Template         *string         `json:"template,omitempty"`
	TemplateVersion  *int            `json:"template_version,omitempty"`
	TemplateHash     *string         `json:"template_hash,omitempty"`
	Model            *string         `json:"model,omitempty"`
	Truncated        *bool           `json:"truncated,omitempty"`
	Degraded         []DegradedEntry `json:"degraded,omitempty"`
	RerankerModel    *string         `json:"reranker_model,omitempty"`
}

func (r QueryResponse) MarshalJSON() ([]byte, error) {
	type plain QueryResponse
	if r.Sources == nil {
		r.Sources = []Source{}
	}
	r.RewrittenQueries = strs(r.RewrittenQueries)
	return Marshal(plain(r))
}

// RetrieveResponse is the body of POST /v1/retrieve.
type RetrieveResponse struct {
	Sources       []Source        `json:"sources"`
	Degraded      []DegradedEntry `json:"degraded,omitempty"`
	RerankerModel *string         `json:"reranker_model,omitempty"`
}

func (r RetrieveResponse) MarshalJSON() ([]byte, error) {
	type plain RetrieveResponse
	if r.Sources == nil {
		r.Sources = []Source{}
	}
	return Marshal(plain(r))
}
