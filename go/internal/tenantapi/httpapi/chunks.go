package httpapi

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/ragstack/ragstack/internal/tenantapi/authn"
	"github.com/ragstack/ragstack/internal/tenantapi/filters"
	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

// chunks is GET /v1/chunks (api/routers/query.py get_chunks, 1278-1323):
// chunks by id from one collection's vector store, under the caller's scope
// in that collection. Ids that do not exist or are outside the scope are
// omitted; order follows the request.
func (h *readHandlers) chunks(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, ok := authn.FromContext(ctx)
	if !ok {
		h.internal(w, r, "chunks", errors.New("no principal in the request context"))
		return
	}

	// 2. decode and validate. A repeated parameter takes its last value, as
	// Starlette's QueryParams does.
	q := r.URL.Query()
	last := func(name string) (string, bool) {
		vs, ok := q[name]
		if !ok || len(vs) == 0 {
			return "", false
		}
		return vs[len(vs)-1], true
	}
	idsParam, _ := last("ids")
	var ids []string
	for _, part := range strings.Split(idsParam, ",") {
		if id := pyStrip(part); id != "" {
			ids = append(ids, id)
		}
	}
	if max := h.o.MaxChunkIDs; max > 0 && len(ids) > max {
		Fail(w, http.StatusUnprocessableEntity, fmt.Sprintf("ids: at most %d allowed (got %d)", max, len(ids)))
		return
	}
	if len(ids) == 0 {
		// Nothing was asked for: no collection is resolved (query.py:1300-1301).
		writeJSON(w, http.StatusOK, wire.ChunksResponse{})
		return
	}
	var collection *string
	if c, ok := last("collection"); ok {
		collection = &c
	}

	// 3-6. resolve, authorize, gate, scope, clients.
	targets, ok := h.resolve(w, r, p, collection, nil)
	if !ok {
		return
	}
	t := targets[0]

	// 7. the scope alone: this route takes no caller filter.
	scoped, err := filters.Expr{}.Scope(t.scope)
	if err != nil {
		h.internal(w, r, "scope", err)
		return
	}

	// 8. read.
	end := stage(ctx, "expand")
	found, err := t.handles.Vector.GetChunks(ctx, scoped, ids)
	end()
	if err != nil {
		h.failRead(w, r, err)
		return
	}

	// 9. touch, 10. shape.
	h.touch(targets)
	// The store filtered by the scope; a chunk that does not match it is
	// dropped here as well (as retrieval does for context neighbours), so
	// what leaves this handler never depends on the store alone.
	out := wire.ChunksResponse{Chunks: make([]wire.ChunkOut, 0, len(found))}
	dropped := 0
	for _, c := range found {
		if !scoped.Matches(c.Metadata) {
			dropped++
			continue
		}
		out.Chunks = append(out.Chunks, wire.ChunkOut{DocID: c.DocID, ChunkID: c.ID, Content: c.Content, Metadata: c.Metadata})
	}
	if dropped > 0 {
		h.log.ErrorContext(ctx, "the vector store returned chunks outside the request's scope; dropped",
			slog.String(loggerKey, "ragstack.api"), slog.String("coll", t.col.ID), slog.Int("dropped", dropped))
	}
	writeJSON(w, http.StatusOK, out)
}

// pyStrip is Python's str.strip() with no argument: it removes leading and
// trailing characters for which str.isspace() holds.
func pyStrip(s string) string {
	return strings.TrimFunc(s, pyIsSpace)
}

// pyIsSpace is str.isspace() for one code point: Unicode White_Space, plus
// the four information separators U+001C-U+001F, which Python counts as
// whitespace (bidirectional class B or S) and Unicode does not.
func pyIsSpace(r rune) bool {
	switch r {
	case '\t', '\n', '\v', '\f', '\r', ' ', 0x1c, 0x1d, 0x1e, 0x1f, 0x85, 0xa0,
		0x1680, 0x2028, 0x2029, 0x202f, 0x205f, 0x3000:
		return true
	}
	return r >= 0x2000 && r <= 0x200a
}
