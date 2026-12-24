package httpapi

import (
	"errors"
	"mime"
	"net/http"
	"strings"

	"github.com/ragstack/ragstack/internal/tenantapi/authn"
	"github.com/ragstack/ragstack/internal/tenantapi/embed"
	"github.com/ragstack/ragstack/internal/tenantapi/filters"
	"github.com/ragstack/ragstack/internal/tenantapi/obs"
	"github.com/ragstack/ragstack/internal/tenantapi/rerank"
	"github.com/ragstack/ragstack/internal/tenantapi/retrieval"
	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

// retrieve is POST /v1/retrieve (api/routers/query.py retrieve, 1168-1250).
// The numbered steps are those of read.go.
//
// Not in this build: rewrite strategies other than the plain query (the
// rewriters need the LLM client of step P18; an unavailable strategy is a
// documented skip in Python too, query.py _expand_query) and the graph leg
// (`use_graph` is accepted and ignored; phase 1 serves GRAPH_BACKEND
// disabled, plan 4.3.9).
func (h *readHandlers) retrieve(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, ok := authn.FromContext(ctx)
	if !ok {
		h.internal(w, r, "retrieve", errors.New("no principal in the request context"))
		return
	}

	// 2. decode and validate.
	body, err := ReadBody(r)
	if FailDecode(w, err) {
		return
	}
	if !jsonContentType(r.Header.Get("Content-Type")) {
		// FastAPI parses a body as JSON only under a JSON media type; any
		// other body reaches the request model as raw bytes, which is not an
		// object (and an empty one is a missing body).
		fe := wire.FieldError{Loc: []string{"body"}, Type: "model_attributes_type",
			Msg: "Input should be a valid dictionary or object to extract fields from"}
		if len(body) == 0 {
			fe.Type, fe.Msg = "missing", "Field required"
		}
		FailValidation(w, &wire.ValidationError{Errors: []wire.FieldError{fe}})
		return
	}
	// The filters are the exact `filters` member of the body, byte for byte
	// in the caller's key order (wire.RetrieveRequest holds them as a map,
	// which has none): the decoder's own, so the two cannot disagree on
	// which key is the filter.
	req, rawFilters, err := wire.DecodeRetrieveRequestRaw(body, wire.DecodeOptions{AllowUnknown: !h.o.StrictBodies})
	if FailDecode(w, err) {
		return
	}
	if fe := wire.CheckTopK(req.TopK, h.o.MaxTopK); fe != nil {
		FailValidation(w, &wire.ValidationError{Errors: []wire.FieldError{*fe}})
		return
	}
	if rq := obs.FromContext(ctx); rq != nil {
		rq.SetQSHA(querySHA(req.Query))
	}
	// Parsing is validate_filter_values (query.py:1042-1045): it runs before
	// any collection is resolved and reads nothing.
	expr, err := filters.Parse(rawFilters)
	if err != nil {
		var fe *filters.Error
		if errors.As(err, &fe) {
			Fail(w, fe.Status(), fe.Error())
			return
		}
		h.internal(w, r, "retrieve", errors.New("filters passed the body decoder and not the filter parser"))
		return
	}
	if req.ExcludeBoilerplate {
		expr = expr.WithExcludeBoilerplate()
	}

	// 3-5. resolve, authorize, gate, scope.
	targets, ok := h.authorize(w, r, p, req.Collection, req.Collections)
	if !ok {
		return
	}

	// The reranker of this request and the checks that need no retrieval
	// (query.py:1198-1203). They need no store handle, so they refuse
	// before step 6 builds any.
	override := ""
	if req.Reranker != nil {
		override = *req.Reranker
	}
	rr, _, err := h.o.Rerankers.ForRequest(override)
	if err != nil {
		h.failRead(w, r, err)
		return
	}
	if err := rerank.CheckRequired(req.RerankRequired, rr, req.Rerank); err != nil {
		h.failRead(w, r, err)
		return
	}
	checks := make([]embed.Target, len(targets))
	for i, t := range targets {
		pol, ok := h.policy(w, r, t.col)
		if !ok {
			return
		}
		checks[i] = embed.Target{ID: t.col.ID, Policy: pol}
	}
	degraded, err := embed.CheckQueryInput(checks, req.Query, req.RetrievalMode)
	if err != nil {
		h.failRead(w, r, err)
		return
	}

	// 6. the clients of each collection.
	if !h.handles(w, r, targets) {
		return
	}

	// 7. bind the caller's filters to each collection's own scope.
	cols := make([]retrieval.Collection, len(targets))
	for i, t := range targets {
		scoped, err := expr.Scope(t.scope)
		if err != nil {
			h.internal(w, r, "scope", err)
			return
		}
		cols[i] = retrieval.Collection{ID: t.col.ID, Vector: t.handles.Vector, Text: t.handles.Text,
			Embedder: t.handles.Embedder, Scope: scoped}
	}

	// 8. read.
	res, err := h.o.Retriever.Retrieve(ctx, retrieval.Request{
		Query:                 req.Query,
		TopK:                  req.TopK,
		Mode:                  req.RetrievalMode,
		Multi:                 req.Collections != nil,
		Collections:           cols,
		Rerank:                req.Rerank,
		RerankCandidates:      req.RerankCandidates,
		Reranker:              rr,
		RerankRequired:        req.RerankRequired,
		ContextWindow:         req.ContextWindow,
		IncludeSymbolGlossary: req.IncludeSymbolGlossary,
	})
	if err != nil {
		h.failRead(w, r, err)
		return
	}

	// 9. touch, 10. shape.
	h.touch(targets)
	out := wire.RetrieveResponse{Sources: res.Sources, Degraded: append(degraded, res.Degraded...)}
	if res.RerankerModel != "" {
		out.RerankerModel = wire.Ptr(res.RerankerModel)
	}
	writeJSON(w, http.StatusOK, out)
}

// jsonContentType is FastAPI's rule for reading a request body as JSON
// (fastapi/routing.py): main type application, subtype json or *+json.
func jsonContentType(v string) bool {
	mt, _, err := mime.ParseMediaType(v)
	if err != nil {
		return false
	}
	main, sub, ok := strings.Cut(mt, "/")
	return ok && main == "application" && (sub == "json" || strings.HasSuffix(sub, "+json"))
}
