package httpapi

import (
	"errors"
	"mime"
	"net/http"
	"strings"

	"github.com/ragstack/ragstack/internal/tenantapi/authn"
	"github.com/ragstack/ragstack/internal/tenantapi/obs"
	"github.com/ragstack/ragstack/internal/tenantapi/retrieval"
	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

// retrieve is POST /v1/retrieve (api/routers/query.py retrieve, 1168-1250).
// The numbered steps are those of read.go.
//
// Not in this build: the graph leg (`use_graph` is accepted and ignored;
// phase 1 serves GRAPH_BACKEND disabled, plan 4.3.9). The rewrite strategies
// run through ReadOptions.Expander (step P18).
func (h *readHandlers) retrieve(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, ok := authn.FromContext(ctx)
	if !ok {
		h.internal(w, r, "retrieve", errors.New("no principal in the request context"))
		return
	}

	// 2. decode and validate.
	body, ok := h.jsonBody(w, r)
	if !ok {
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
	if !h.checkTopK(w, req.TopK) {
		return
	}
	if rq := obs.FromContext(ctx); rq != nil {
		rq.SetQSHA(querySHA(req.Query))
	}
	// Parsing is validate_filter_values (query.py:1042-1045): it runs before
	// any collection is resolved and reads nothing.
	expr, ok := h.parseFilters(w, r, rawFilters, req.ExcludeBoilerplate)
	if !ok {
		return
	}

	// 3-5. resolve, authorize, gate, scope.
	targets, ok := h.authorize(w, r, p, req.Collection, req.Collections)
	if !ok {
		return
	}

	// The reranker of this request and the checks that need no retrieval
	// (query.py:1198-1203). They need no store handle, so they refuse
	// before step 6 builds any.
	rr, shared, ok := h.rerankerFor(w, r, req.Reranker, req.RerankRequired, req.Rerank)
	if !ok {
		return
	}
	degraded, ok := h.checkInput(w, r, targets, req.Query, req.RetrievalMode)
	if !ok {
		return
	}

	// 6. the clients of each collection.
	if !h.handles(w, r, targets) {
		return
	}

	// 7. bind the caller's filters to each collection's own scope.
	cols, ok := h.bind(w, r, targets, expr)
	if !ok {
		return
	}

	// The rewrite strategies (query.py:1213-1216), after authorization and
	// the gate.
	variants, rewriteDegraded, ok := h.expand(w, r, req.Query, req.RewriteStrategies)
	if !ok {
		return
	}
	degraded = append(degraded, rewriteDegraded...)

	// 8. read.
	res, err := h.o.Retriever.Retrieve(ctx, retrieval.Request{
		Query:                 req.Query,
		Variants:              variants,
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
	h.recordRerank(shared, res.RerankVerdict)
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
