package wire

// Error reasons carried by the error body (contracts/schemas/error.json).
const (
	ReasonTimeout               = "timeout"
	ReasonUnreachable           = "unreachable"
	ReasonError                 = "error"
	ReasonRerankUnavailable     = "rerank_unavailable"
	ReasonEmbeddingInputTooLong = "embedding_input_too_long"
)

// Error is the shared error body. Detail is untyped on purpose: a string for
// nearly every error, an array of validation items for a 422, an object for
// the owner_quota_exceeded 409. Reason and RequestID are omitted when empty;
// a plain HTTPException body is {"detail": ...} alone. Python writes the keys
// in the order detail, reason, request_id.
type Error struct {
	Detail    any    `json:"detail"`
	Reason    string `json:"reason,omitempty"`
	RequestID string `json:"request_id,omitempty"`
}

// ValidationItem is one element of a 422 body's detail array, FastAPI's
// {"type", "loc", "msg", "input"} shape (plan Q5: loc and type are matched,
// msg is the server's own). Input is omitted when unknown.
type ValidationItem struct {
	Type  string `json:"type"`
	Loc   []any  `json:"loc"`
	Msg   string `json:"msg"`
	Input any    `json:"input,omitempty"`
}
