package vector

import (
	"context"
	"errors"
	"fmt"

	"github.com/ragstack/ragstack/internal/settings"
	"github.com/ragstack/ragstack/internal/tenantapi/filters"
)

// ErrNotDurable is NewBackend's refusal of a non-qdrant VECTOR_BACKEND while
// REQUIRE_DURABLE_BACKENDS is set; the text is _build_vector_store's.
var ErrNotDurable = errors.New("vector: backend is not durable")

// NewBackend is _build_vector_store / _vector_store_for's backend switch:
// VECTOR_BACKEND=qdrant is a Pool; any other value (Python's only other one
// is "memory") is the Empty backend, refused while REQUIRE_DURABLE_BACKENDS
// is set. Go has no write path, so the in-memory store is always empty
// (plan §6, Tier A).
func NewBackend(s *settings.Settings) (Backend, error) {
	if s.VectorBackend == "qdrant" {
		return NewPool(ConfigFromSettings(s))
	}
	if s.RequireDurableBackends {
		return nil, fmt.Errorf("%w: vector_backend=%q is not durable but require_durable_backends is set; "+
			"use 'qdrant'. The in-memory vector store is for tests only — set "+
			"REQUIRE_DURABLE_BACKENDS=false to opt out explicitly", ErrNotDurable, s.VectorBackend)
	}
	return Empty{}, nil
}

// Empty is the memory backend: every collection exists and holds nothing.
// It still refuses an unscoped read, so code paths exercised against it fail
// the same way they would against Qdrant.
type Empty struct{}

func (Empty) Collection(entryID, physical string) (Collection, error) {
	if err := checkEntryID(entryID); err != nil {
		return nil, err
	}
	if physical == "" {
		return nil, fmt.Errorf("%w: empty collection name", ErrInvalidArgument)
	}
	return emptyCollection{id: entryID, name: physical}, nil
}

func (Empty) Healthcheck(context.Context) error { return nil }
func (Empty) Close()                            {}

type emptyCollection struct{ id, name string }

func (c emptyCollection) Name() string    { return c.name }
func (c emptyCollection) EntryID() string { return c.id }

func (c emptyCollection) Search(_ context.Context, scope filters.Scoped, q Query) ([]ScoredChunk, error) {
	if err := scope.For(c.id); err != nil {
		return nil, err
	}
	if len(q.Vector) == 0 || q.TopK < 1 {
		return nil, fmt.Errorf("%w: search needs a vector and top_k >= 1", ErrInvalidArgument)
	}
	if _, _, err := scope.Clauses(); err != nil {
		return nil, err
	}
	return nil, nil
}

func (c emptyCollection) GetChunks(_ context.Context, scope filters.Scoped, _ []string) ([]Chunk, error) {
	if err := scope.For(c.id); err != nil {
		return nil, err
	}
	if err := scope.CheckChunkKeys(); err != nil {
		return nil, err
	}
	return nil, nil
}

func (c emptyCollection) CountTenants(_ context.Context, scope filters.Scoped) (int64, error) {
	if err := scope.For(c.id); err != nil {
		return 0, err
	}
	if _, _, err := scope.Clauses(); err != nil {
		return 0, err
	}
	return 0, nil
}

func (emptyCollection) Info(context.Context) (CollectionInfo, error) {
	return CollectionInfo{Status: "green", OptimizerOK: true}, nil
}
