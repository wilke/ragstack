// Package registry reads the collection registry the Python API owns (plan
// sections 4.3.12 and 4.4, step P6). It never writes: no DDL, no migration,
// no backfill, no PRAGMA that changes the file. Two on-disk backends are
// read (COLLECTION_STORE_BACKEND json | sqlite; memory is an empty,
// process-local registry), each into the same Entry, with the exact field
// semantics of python/ragstack/collection_store.py. The postgres backend is
// refused at startup ("not supported in this build"): no tenant uses it, and
// the source interface is where a reader would plug in. A Store holds the
// last good Snapshot and swaps in a new one only when a reload read the
// whole registry successfully; Store.Snapshot reports ErrStale (handlers:
// 503, never 404) once that snapshot can no longer be confirmed current.
//
// Freshness: every Store.Snapshot and Store.Lookup observes every registry
// write that committed before the call, by checking a change token first
// (token.go: what it is, why it is correct for SQLite in WAL mode with
// another process writing, and its limits) and refreshing when the token
// does not prove the snapshot current.
//
// What this reader may touch. SQLite: it opens the database read-only
// (mode=ro), once per refresh, and may CREATE the -shm (and an empty -wal
// when there is none), with the database file's mode. For the change token
// it stats the database file and the -wal and reads the -wal's 32-byte
// header. It never writes the
// database file, never writes, truncates or removes the -wal, never changes
// the journal mode, never checkpoints, and holds no file open between
// refreshes. JSON: it reads the registry and its lifecycle sidecar under a
// shared flock on an existing {path}.lock, and creates nothing.
//
// Parity note: an unknown lifecycle `state` value reads as active, exactly as
// in Python. So a newer Python that adds a state is read as ACTIVE by an
// older Go API until Go learns the state; that is deliberate parity.
package registry

// Lifecycle states (collection_store.py:345-350).
const (
	StateActive    = "active"
	StateArchiving = "archiving"
	StateDormant   = "dormant"
	StateRestoring = "restoring"
	StateLost      = "lost"
)

// ReservedID is the default POINTER's name (collection_store.py:743). It is
// never a registry row: every reader drops a legacy row stored under it.
const ReservedID = "default"

func knownState(s string) bool {
	switch s {
	case StateActive, StateArchiving, StateDormant, StateRestoring, StateLost:
		return true
	}
	return false
}

// Entry is one registry row: a CollectionSpec plus the CollectionRecord
// bookkeeping, flattened. Values are normalised exactly as Python's
// validators leave them. Pointer fields are Python's Optional (nil = None);
// map and slice fields document their own nil meaning. An Entry inside a
// Snapshot is shared and must be treated as read-only.
type Entry struct {
	ID    string
	Label string
	// Owner is the subject that created the collection; "" = the spec
	// predates ownership (legacy / hand-authored). Visibility and sharing are
	// NOT registry fields: they live in the ACL store (step P7).
	Owner string
	// Collection is the physical Qdrant collection name, as stored.
	Collection string
	// TextIndex is the ES index as stored; "" means "same as Collection".
	// Use ESIndex for the effective name.
	TextIndex           string
	EmbeddingAPI        string // "openai" when the row says nothing
	EmbeddingModel      string
	EmbeddingModelDim   int // may be 0 or negative on a hand-authored row: Python accepts it
	EmbeddingEndpoints  []string
	EmbeddingSidecarURL string

	// Chunking provenance as recorded. ChunkMethod "" = not recorded (the
	// caller substitutes settings.unrecorded_chunk_method()).
	ChunkMethod  string
	ChunkSize    *int
	ChunkOverlap *int
	ChunkParams  map[string]any // never nil

	// MaxChunks: nil = derive the cap, 0 = exempt, N = cap (#291).
	MaxChunks *int

	// Embedding input policy (#1061 era). nil = INHERIT the tenant setting of
	// the same name; a non-nil value REPLACES it ({} / [] / 0 are values).
	EmbeddingExtraBody      map[string]any
	EmbeddingInputNormalize []string // nil = inherit; canonical order, deduplicated
	EmbeddingMaxInputChars  *int
	EmbeddingInputOverflow  *string // "warn" | "refuse"

	// VectorDatatype is the storage type recorded at creation: "float32" |
	// "float16", or nil when the row predates the field (#1059). Reported
	// as-is; never filled from QDRANT_VECTOR_DATATYPE.
	VectorDatatype *string

	// Role fields (#1061): identity, never inherited. nil = none.
	EmbeddingQueryPrefix    *string
	EmbeddingPassagePrefix  *string
	EmbeddingQueryExtraBody map[string]any // nil = none
	EmbeddingOutputDim      *int

	// SpecHash: the SQL backends store it (denormalised on write); the JSON
	// backend stores none and Python computes it from the spec, as Go does.
	SpecHash string
	// CreatedAt / UpdatedAt are ISO-8601 UTC text; "" on the JSON backend.
	CreatedAt string
	UpdatedAt string

	// Lifecycle (#353/#358/#350). An unknown stored state reads as active.
	State                 string
	StateReason           string
	StateChangedAt        string
	Versions              []int // never nil
	ArchivePending        bool
	LastAccessedAt        string
	GraphArchivedVersions []int // never nil
}

// ESIndex is CollectionSpec.es_index: TextIndex, or Collection when unset.
func (e *Entry) ESIndex() string {
	if e.TextIndex != "" {
		return e.TextIndex
	}
	return e.Collection
}

// VectorDim is CollectionSpec.vector_dim: the output dim when set, else the
// model dim.
func (e *Entry) VectorDim() int {
	if e.EmbeddingOutputDim != nil && *e.EmbeddingOutputDim != 0 {
		return *e.EmbeddingOutputDim
	}
	return e.EmbeddingModelDim
}

// Roles returns the entry's role fields as recorded.
func (e *Entry) Roles() RoleFields {
	return RoleFields{
		QueryPrefix:    e.EmbeddingQueryPrefix,
		PassagePrefix:  e.EmbeddingPassagePrefix,
		QueryExtraBody: e.EmbeddingQueryExtraBody,
		OutputDim:      e.EmbeddingOutputDim,
	}
}

// Physical reports whether the collection holds its stores (PHYSICAL,
// collection_store.py:356).
func (e *Entry) Physical() bool {
	return e.State == StateActive || e.State == StateArchiving || e.State == StateRestoring
}

// computeSpecHash is CollectionSpec.spec_hash.
func (e *Entry) computeSpecHash() (string, error) {
	var params map[string]any
	if len(e.ChunkParams) > 0 {
		params = e.ChunkParams
	}
	chunk, err := ChunkDescriptor(e.ChunkMethod, e.ChunkSize, e.ChunkOverlap, params)
	if err != nil {
		return "", err
	}
	embed, err := RoleIdentity(e.Roles())
	if err != nil {
		return "", err
	}
	return SpecHash(e.EmbeddingModel, e.EmbeddingModelDim, chunk, embed), nil
}
