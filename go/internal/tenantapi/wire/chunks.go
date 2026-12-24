package wire

// ChunkOut is a chunk fetched by id (no score). Metadata is always sent.
type ChunkOut struct {
	DocID    string         `json:"doc_id"`
	ChunkID  string         `json:"chunk_id"`
	Content  string         `json:"content"`
	Metadata map[string]any `json:"metadata"`
}

func (c ChunkOut) MarshalJSON() ([]byte, error) {
	type plain ChunkOut
	c.Metadata = obj(c.Metadata)
	return Marshal(plain(c))
}

// ChunksResponse is GET /v1/chunks.
type ChunksResponse struct {
	Chunks []ChunkOut `json:"chunks"`
}

func (r ChunksResponse) MarshalJSON() ([]byte, error) {
	type plain ChunksResponse
	if r.Chunks == nil {
		r.Chunks = []ChunkOut{}
	}
	return Marshal(plain(r))
}
