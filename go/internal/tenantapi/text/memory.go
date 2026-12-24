package text

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ragstack/ragstack/internal/tenantapi/filters"
)

// memoryIndex is the memory-empty backend: TEXT_BACKEND other than
// "elasticsearch". Python's InMemoryTextIndex holds what its own process
// ingested; the Go API ingests nothing, so its in-memory index is always
// empty and answers as Python's does when empty. It still refuses a Scoped
// not made by Expr.Scope and a malformed cursor, exactly where the
// Elasticsearch store does, so a caller cannot tell the seams apart.
type memoryIndex struct{ id, name string }

// Memory returns the memory-empty Store of registry entry entryID for index
// name. Like the Elasticsearch store it reads only under a Scoped made for
// entryID; with an empty entryID every read is refused.
func Memory(entryID, name string) Store { return memoryIndex{id: entryID, name: name} }

func (m memoryIndex) Index() string   { return m.name }
func (m memoryIndex) EntryID() string { return m.id }

func (m memoryIndex) scopeOK(s filters.Scoped) error {
	if err := bound(s, m.id); err != nil {
		return err
	}
	if _, _, err := s.Clauses(); err != nil {
		return fmt.Errorf("text: %w", err)
	}
	return nil
}

func (m memoryIndex) Search(_ context.Context, _ string, _ int, s filters.Scoped) (SearchResult, error) {
	if err := m.scopeOK(s); err != nil {
		return SearchResult{}, err
	}
	return SearchResult{Hits: []Hit{}, TotalRelation: "eq", TotalKnown: true}, nil
}

func (m memoryIndex) CountTenants(_ context.Context, s filters.Scoped) (int64, error) {
	return 0, m.scopeOK(s)
}

func (m memoryIndex) ListDocuments(_ context.Context, s filters.Scoped, limit int, cursor string) (DocumentPage, error) {
	if err := m.scopeOK(s); err != nil {
		return DocumentPage{}, err
	}
	if limit < 1 {
		return DocumentPage{}, errors.New("text: list limit must be >= 1")
	}
	if cursor != "" {
		if _, err := DecodeCursor(cursor); err != nil {
			return DocumentPage{}, err
		}
	}
	return DocumentPage{Documents: []DocumentSummary{}}, nil
}

func (m memoryIndex) SymbolGlossaries(_ context.Context, _ []string, s filters.Scoped, _ time.Duration) (map[GlossaryKey]string, error) {
	if err := m.scopeOK(s); err != nil {
		return nil, err
	}
	return map[GlossaryKey]string{}, nil
}

func (m memoryIndex) Probe(context.Context) error { return nil }
