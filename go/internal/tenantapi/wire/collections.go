package wire

// Provenance is the verified build lineage from a collection manifest. Python
// serialises every key (nullable ones as null); the whole object is null when
// no manifest exists.
type Provenance struct {
	Collection      string         `json:"collection"`
	Model           string         `json:"model"`
	Dim             *int           `json:"dim"`
	EmbeddingAPI    string         `json:"embedding_api"`
	ChunkMethod     *string        `json:"chunk_method"`
	ChunkSize       *int           `json:"chunk_size"`
	ChunkOverlap    *int           `json:"chunk_overlap"`
	ChunkParams     map[string]any `json:"chunk_params"`
	SpecHash        string         `json:"spec_hash"`
	Corpus          string         `json:"corpus"`
	ChunkCount      *int           `json:"chunk_count"`
	IngestedAt      string         `json:"ingested_at"`
	RagstackVersion string         `json:"ragstack_version"`
	Source          string         `json:"source"`
}

func (p Provenance) MarshalJSON() ([]byte, error) {
	type plain Provenance
	p.ChunkParams = obj(p.ChunkParams)
	return Marshal(plain(p))
}

// Lifecycle states of a collection.
const (
	StateActive    = "active"
	StateArchiving = "archiving"
	StateDormant   = "dormant"
	StateRestoring = "restoring"
	StateLost      = "lost"
)

// CollectionInfo is one entry of GET /v1/collections. Python serialises every
// field, so nullable ones are null, never omitted. Default is the deprecated
// twin of IsDefault.
type CollectionInfo struct {
	ID                      string         `json:"id"`
	Label                   string         `json:"label"`
	Model                   string         `json:"model"`
	Dim                     int            `json:"dim"`
	ChunkMethod             *string        `json:"chunk_method"`
	ChunkSize               *int           `json:"chunk_size"`
	Default                 bool           `json:"default"`
	IsDefault               bool           `json:"is_default"`
	State                   *string        `json:"state"`
	ArchivePending          *bool          `json:"archive_pending"`
	Versions                []int          `json:"versions"`
	Count                   *int           `json:"count"`
	TextCount               *int           `json:"text_count"`
	Provenance              *Provenance    `json:"provenance"`
	EmbeddingExtraBody      map[string]any `json:"embedding_extra_body"`
	EmbeddingInputNormalize []string       `json:"embedding_input_normalize"`
	EmbeddingMaxInputChars  int            `json:"embedding_max_input_chars"`
	EmbeddingInputOverflow  string         `json:"embedding_input_overflow"`
	VectorDatatype          *string        `json:"vector_datatype"`
	EmbeddingQueryPrefix    string         `json:"embedding_query_prefix"`
	EmbeddingPassagePrefix  string         `json:"embedding_passage_prefix"`
	EmbeddingQueryExtraBody map[string]any `json:"embedding_query_extra_body"`
	EmbeddingOutputDim      *int           `json:"embedding_output_dim"`
}

func (c CollectionInfo) MarshalJSON() ([]byte, error) {
	type plain CollectionInfo
	c.EmbeddingExtraBody = obj(c.EmbeddingExtraBody)
	c.EmbeddingQueryExtraBody = obj(c.EmbeddingQueryExtraBody)
	c.EmbeddingInputNormalize = strs(c.EmbeddingInputNormalize)
	return Marshal(plain(c))
}

// CollectionsResponse is GET /v1/collections. Default is "" when the caller
// can read nothing (and Collections is then empty).
type CollectionsResponse struct {
	Collections []CollectionInfo `json:"collections"`
	Default     string           `json:"default"`
}

func (r CollectionsResponse) MarshalJSON() ([]byte, error) {
	type plain CollectionsResponse
	if r.Collections == nil {
		r.Collections = []CollectionInfo{}
	}
	return Marshal(plain(r))
}
