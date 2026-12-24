package httpapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/ragstack/ragstack/internal/tenantapi/authz"
	"github.com/ragstack/ragstack/internal/tenantapi/filters"
	"github.com/ragstack/ragstack/internal/tenantapi/obs"
	"github.com/ragstack/ragstack/internal/tenantapi/tenancy"
	"github.com/ragstack/ragstack/internal/tenantapi/text"
	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

// Document listing texts (api/routers/documents.py list_documents).
const (
	DetailMalformedCursor = "malformed pagination cursor"
	// HeaderNextCursor carries the next page's cursor; absent on the last page.
	HeaderNextCursor = "X-Next-Cursor"
	// DefaultDocumentLimit is list_documents' Query(default=100).
	DefaultDocumentLimit = 100
)

// documents is GET /v1/documents (api/routers/documents.py list_documents,
// 2495-2566): one page of the documents of the caller's DEFAULT collection
// (there is no collection parameter), under the caller's own scope.
//
//  1. authenticate                 middleware
//  2. validate limit (1..MAX_LIST_LIMIT, default 100) and cursor (any
//     string; "" is the first page); the last value of a repeated
//     parameter counts; unknown parameters are ignored
//  3. resolve and authorize        authz.ResolveRead(nil): the caller's
//     default (404 "no collection is accessible to this caller" when there
//     is none), then authz.Enforce(read)
//  4. lifecycle gate               the default's state (dormant / restoring
//     503, lost 409), as enforce_access applies it
//  5. scope                        tenancy.Own: the caller's tenant and
//     public, NOT share-widened (documents.py:2541 readable_tenants(tenant));
//     built from the principal on every request, so a cursor never carries
//     or changes it
//  6. read                         text ListDocuments of that collection
//  7. touch, shape                 metadata + chunk_count, X-Next-Cursor
//
// Failures of the read:
//
//	a malformed cursor                 400 "malformed pagination cursor" (never echoed)
//	text outage (timeout, unreachable,
//	  5xx) or index not found          200 [] (Python degrades every failure to [])
//	the index refused the request      503 DetailListingRejected
//	  (401/403/other 4xx)
//	a reply this client cannot read,
//	  over the size cap, a bad request 500
//	the request deadline               503 reason timeout
//
// Python answers 200 [] for every failure but the malformed cursor; Go
// answers [] only for the two store states above, so a refused login or a
// malformed reply is never shown as "no documents".
func (h *listingHandlers) documents(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, ok := h.principal(w, r, "documents")
	if !ok {
		return
	}
	q := r.URL.Query()
	limit := DefaultDocumentLimit
	if raw, ok := lastParam(q, "limit"); ok {
		n, fe := queryInt("limit", raw, 1, h.o.MaxListLimit)
		if fe != nil {
			FailValidation(w, &wire.ValidationError{Errors: []wire.FieldError{*fe}})
			return
		}
		limit = n
	}
	cursor, _ := lastParam(q, "cursor")

	ap := authz.FromAuthn(p)
	end := stage(ctx, "authz")
	d, err := h.o.Authz.ResolveRead(ctx, ap, nil)
	if err == nil {
		err = authz.Enforce(d, authz.Read)
	}
	if err != nil {
		end()
		h.rh.failAuthz(w, r, err)
		return
	}
	col, ok := d.Collection()
	if !ok {
		end()
		h.rh.internal(w, r, "documents", errors.New("an allowing decision carries no collection"))
		return
	}
	tracked, ok := h.gate(w, r, col.ID, bvbrcBearer(p))
	if !ok {
		end()
		return
	}
	scope, err := tenancy.Own(ap, d)
	end()
	if err != nil {
		h.rh.internal(w, r, "tenancy", err)
		return
	}
	scoped, err := filters.Expr{}.Scope(scope)
	if err != nil {
		h.rh.internal(w, r, "scope", err)
		return
	}
	lister, err := h.o.Stores.TextLister(col)
	if err != nil {
		h.rh.failConfig(w, r, col.ID, err)
		return
	}
	if rq := obs.FromContext(ctx); rq != nil {
		rq.SetCollections(col.ID, 0)
	}

	endList := stage(ctx, "list")
	page, err := lister.ListDocuments(ctx, scoped, limit, cursor)
	endList()
	if err != nil {
		h.failList(w, r, col.ID, err)
		return
	}
	if tracked && h.o.Touch != nil {
		h.o.Touch(col.ID)
	}

	// The store filtered by the scope. A document whose metadata does not
	// match it means the store did not honour the filter: nothing of that
	// page is trusted, neither its documents nor its cursor (which names the
	// last document the store returned) nor its size. The request fails.
	out := make(wire.DocumentList, 0, len(page.Documents))
	for _, doc := range page.Documents {
		if !scoped.Matches(doc.Metadata) {
			h.rh.log.ErrorContext(ctx, "the text index returned documents outside the request's scope; request failed",
				slog.String(loggerKey, "ragstack.api"), slog.String("coll", col.ID))
			Fail(w, http.StatusInternalServerError, DetailInternal)
			return
		}
		meta := make(map[string]any, len(doc.Metadata)+1)
		for k, v := range doc.Metadata {
			meta[k] = v
		}
		meta["chunk_count"] = doc.ChunkCount
		out = append(out, wire.DocumentInfo{DocID: doc.DocID, Source: doc.Source, Metadata: meta})
	}
	if page.NextCursor != "" {
		w.Header().Set(HeaderNextCursor, page.NextCursor)
	}
	writeJSON(w, http.StatusOK, out)
}

// failList maps a ListDocuments error (see documents).
func (h *listingHandlers) failList(w http.ResponseWriter, r *http.Request, id string, err error) {
	ctx := r.Context()
	var te *text.Error
	switch {
	case errors.Is(err, text.ErrMalformedCursor):
		h.rh.log.InfoContext(ctx, "list_documents rejected a malformed cursor", slog.String(loggerKey, "ragstack.api"))
		Fail(w, http.StatusBadRequest, DetailMalformedCursor)
	case ctx.Err() != nil:
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			FailStore(w, r, wire.ReasonTimeout, DetailDeadline)
		}
	case errors.As(err, &te) && (te.Unavailable() || te.Kind == text.KindIndexNotFound):
		h.rh.log.WarnContext(ctx, "list_documents: backend listing failed; degrading to empty",
			slog.String(loggerKey, "ragstack.api"), slog.String("coll", id), slog.String("error", te.Error()))
		writeJSON(w, http.StatusOK, wire.DocumentList{})
	case errors.As(err, &te) && te.Kind == text.KindRejected:
		h.rh.log.ErrorContext(ctx, "list_documents: the text index rejected the request",
			slog.String(loggerKey, "ragstack.api"), slog.String("coll", id), slog.String("error", te.Error()))
		Fail(w, http.StatusServiceUnavailable, DetailListingRejected)
	default:
		h.rh.internal(w, r, "list_documents", err)
	}
}

// gate runs the lifecycle gate for collection id and writes its refusal.
// tracked reports a registry row (touched after a served read).
func (h *listingHandlers) gate(w http.ResponseWriter, r *http.Request, id string, bearer bool) (tracked, ok bool) {
	dec, err := h.o.Gate.Check(r.Context(), id, bearer)
	if err != nil {
		h.rh.log.WarnContext(r.Context(), "collection registry unavailable at the lifecycle gate",
			slog.String(loggerKey, "ragstack.api"), slog.String("coll", id), slog.String("error", err.Error()))
		Fail(w, http.StatusServiceUnavailable, authz.DetailRegistryUnavailable)
		return false, false
	}
	if !dec.Allow {
		for k, vs := range dec.Header() {
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		Fail(w, dec.Status, dec.Detail)
		return false, false
	}
	return dec.Tracked, true
}

// lastParam is Starlette's QueryParams[name]: the last value of a repeated
// parameter.
func lastParam(q url.Values, name string) (string, bool) {
	vs, ok := q[name]
	if !ok || len(vs) == 0 {
		return "", false
	}
	return vs[len(vs)-1], true
}

// pyIntString is the string form pydantic-core accepts for an int (lax
// mode, as FastAPI validates a query parameter), after surrounding Unicode
// White_Space is trimmed: an optional sign, ASCII digits with single
// underscores between them, and an optional fraction of zeros only
// ("5.0", "5.00"; not "5.", "5.5", "1e1", "0x10").
var pyIntString = regexp.MustCompile(`^[+-]?[0-9]+(_[0-9]+)*(\.0+)?$`)

// queryInt validates an integer query parameter as FastAPI's
// Query(ge=min, le=max) does, with pydantic's error types and messages.
// The 422 item carries no "input" and no "ctx" (the request is not echoed).
func queryInt(name, raw string, min, max int) (int, *wire.FieldError) {
	loc := []string{"query", name}
	s := strings.TrimFunc(raw, unicode.IsSpace)
	if !pyIntString.MatchString(s) {
		return 0, &wire.FieldError{Loc: loc, Type: "int_parsing",
			Msg: "Input should be a valid integer, unable to parse string as an integer"}
	}
	neg := strings.HasPrefix(s, "-")
	s = strings.TrimLeft(s, "+-")
	if i := strings.IndexByte(s, '.'); i >= 0 {
		s = s[:i]
	}
	s = strings.TrimLeft(strings.ReplaceAll(s, "_", ""), "0")
	var v int64
	if len(s) > 18 {
		v = 1 << 62 // beyond every bound; only its sign matters
	} else if s != "" {
		v, _ = strconv.ParseInt(s, 10, 64)
	}
	if neg {
		v = -v
	}
	switch {
	case v < int64(min):
		return 0, &wire.FieldError{Loc: loc, Type: "greater_than_equal",
			Msg: fmt.Sprintf("Input should be greater than or equal to %d", min)}
	case v > int64(max):
		return 0, &wire.FieldError{Loc: loc, Type: "less_than_equal",
			Msg: fmt.Sprintf("Input should be less than or equal to %d", max)}
	}
	return int(v), nil
}
