package httpapi

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/ragstack/ragstack/internal/tenantapi/authn"
	"github.com/ragstack/ragstack/internal/tenantapi/generate"
	"github.com/ragstack/ragstack/internal/tenantapi/modelreg"
	"github.com/ragstack/ragstack/internal/tenantapi/obs"
	"github.com/ragstack/ragstack/internal/tenantapi/retrieval"
	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

// The generation routes (plan step P18): POST /v1/query, GET
// /v1/prompt-templates and GET /v1/models/available.
//
// POST /v1/query is POST /v1/retrieve's read (read.go: the same
// authorization, lifecycle gate, scope, handles and retrieval, through the
// same helpers) followed by generation. In Python's order
// (api/routers/query.py query, 1382-1531):
//
//  1. authenticate (middleware)
//  2. decode and validate the body; top_k ceiling
//  3. the `llm` override               404 unknown, 400 another task or an
//                                       entry this server may not call
//  4. the `template`                    404 unknown
//  5. the `template_vars`               422, rendered against "" (no passages)
//  6. the `reranker` override, rerank_required
//  7. the filter grammar                400
//  8. resolve, authorize, gate, scope   (read.go authorize)
//  9. the embedding input guard         400 or a degraded entry
// 10. store handles, filters bound to each scope
// 11. rewrite strategies               the server's LLM (an `llm` override
//                                       changes generation only, as in Python)
// 12. retrieval, rerank, context expansion
// 13. touch
// 14. generation                       never fails the request: no LLM is
//                                       "[LLM not configured] ...", a failed
//                                       or empty answer "[answer generation
//                                       failed] ..." with a degraded entry
//                                       {generation, reason}
//
// Steps 3-7 read only the model registry snapshot and the templates loaded
// at start; no store, embedder, reranker or LLM is called before step 8 has
// authorized every collection and the gate has passed it, and the LLM is
// first called in step 11. TestNoStoreCallBeforeAuthorizationAndGate counts.
//
// `stream` is accepted and ignored, as in Python (the contract defines no
// streaming response).
//
// Logs never carry the query, a prompt, an answer, a template value or a key;
// a failed generation is logged with its degraded reason (one of the closed
// set in generate/sanitize.go: an error class and Go's own text, never
// upstream text or an endpoint URL).

// Generators resolves the generator of a request (generate.Generators):
// id "" is the server's (nil when none is configured); a refusal is a
// *modelreg.RequestError.
type Generators interface {
	ForRequest(id string) (*generate.Generator, error)
}

// Models is the current model registry (modelreg.Reader).
type Models interface {
	Current() *modelreg.Registry
}

// QueryOptions are the generation routes' dependencies beyond ReadOptions.
type QueryOptions struct {
	Generators Generators
	Templates  *generate.TemplateSet // nil = none configured
	Models     Models
	// MaxOutputTokens is LLM_MAX_OUTPUT_TOKENS.
	MaxOutputTokens int
}

type queryHandlers struct {
	*readHandlers
	q QueryOptions
}

// QueryHandlers returns the handlers of the three generation routes, keyed
// for Options.Handlers. ro is the read handlers' options (the same values
// ReadHandlers was given).
func QueryHandlers(ro ReadOptions, qo QueryOptions) (map[string]http.Handler, error) {
	if _, err := ReadHandlers(ro); err != nil { // the same required read dependencies
		return nil, err
	}
	switch {
	case qo.Generators == nil:
		return nil, errors.New("httpapi: the query handler needs a generator source")
	case qo.Models == nil:
		return nil, errors.New("httpapi: the models route needs the model registry")
	}
	if qo.MaxOutputTokens <= 0 {
		qo.MaxOutputTokens = generate.DefaultMaxTokens
	}
	h := &queryHandlers{readHandlers: &readHandlers{o: ro, log: ro.Logger}, q: qo}
	if h.log == nil {
		h.log = discardLogger()
	}
	return map[string]http.Handler{
		"POST /v1/query":           http.HandlerFunc(h.query),
		"GET /v1/prompt-templates": http.HandlerFunc(h.promptTemplates),
		"GET /v1/models/available": http.HandlerFunc(h.modelsAvailable),
	}, nil
}

// promptTemplates is GET /v1/prompt-templates (query.py:1257-1275).
func (h *queryHandlers) promptTemplates(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, h.q.Templates.Wire())
}

// modelsAvailable is GET /v1/models/available (collections.py:3030).
func (h *queryHandlers) modelsAvailable(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, wire.AvailableModelsResponse{Models: h.q.Models.Current().Available()})
}

// query is POST /v1/query.
func (h *queryHandlers) query(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	p, ok := authn.FromContext(ctx)
	if !ok {
		h.internal(w, r, "query", errors.New("no principal in the request context"))
		return
	}

	// 2. decode and validate.
	body, ok := h.jsonBody(w, r)
	if !ok {
		return
	}
	req, rawFilters, err := wire.DecodeQueryRequestRaw(body, wire.DecodeOptions{AllowUnknown: !h.o.StrictBodies})
	if FailDecode(w, err) {
		return
	}
	if !h.checkTopK(w, req.TopK) {
		return
	}
	if rq := obs.FromContext(ctx); rq != nil {
		rq.SetQSHA(querySHA(req.Query))
	}

	// 3. the llm override.
	llmID := ""
	if req.LLM != nil {
		llmID = *req.LLM
	}
	gen, err := h.q.Generators.ForRequest(llmID)
	if err != nil {
		var re *modelreg.RequestError
		if errors.As(err, &re) {
			Fail(w, re.Status, re.Detail)
			return
		}
		h.internal(w, r, "llm override", err)
		return
	}

	// 4-5. the template and its values, before any retrieval.
	var tmpl *generate.Template
	if req.Template != nil {
		t, ok := h.q.Templates.Get(*req.Template)
		if !ok {
			Fail(w, http.StatusNotFound, generate.UnknownTemplateDetail(*req.Template))
			return
		}
		if _, _, err := t.Render(req.TemplateVars, ""); err != nil {
			Fail(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		tmpl = t
	}

	// 6. the reranker override and rerank_required.
	rr, shared, ok := h.rerankerFor(w, r, req.Reranker, req.RerankRequired, req.Rerank)
	if !ok {
		return
	}

	// 7. the filter grammar.
	expr, ok := h.parseFilters(w, r, rawFilters, req.ExcludeBoilerplate)
	if !ok {
		return
	}

	// 8. resolve, authorize, gate, scope.
	targets, ok := h.authorize(w, r, p, req.Collection, req.Collections)
	if !ok {
		return
	}

	// 9. the embedding input guard.
	degraded, ok := h.checkInput(w, r, targets, req.Query, req.RetrievalMode)
	if !ok {
		return
	}

	// 10. handles and scopes.
	if !h.handles(w, r, targets) {
		return
	}
	cols, ok := h.bind(w, r, targets, expr)
	if !ok {
		return
	}

	// 11. rewrite.
	variants, rewriteDegraded, ok := h.expand(w, r, req.Query, req.RewriteStrategies)
	if !ok {
		return
	}
	degraded = append(degraded, rewriteDegraded...)

	// 12. retrieval.
	res, err := h.o.Retriever.Retrieve(ctx, retrieval.Request{
		Query:            req.Query,
		Variants:         variants,
		TopK:             req.TopK,
		Mode:             req.RetrievalMode,
		Multi:            req.Collections != nil,
		Collections:      cols,
		Rerank:           req.Rerank,
		RerankCandidates: req.RerankCandidates,
		Reranker:         rr,
		RerankRequired:   req.RerankRequired,
		ContextWindow:    req.ContextWindow,
	})
	h.recordRerank(shared, res.RerankVerdict)
	if err != nil {
		h.failRead(w, r, err)
		return
	}
	degraded = append(degraded, res.Degraded...)

	// 13. touch: the read was served, whatever generation does.
	h.touch(targets)

	// 14. generation.
	out := wire.QueryResponse{Sources: res.Sources, RewrittenQueries: variants}
	if res.RerankerModel != "" {
		out.RerankerModel = wire.Ptr(res.RerankerModel)
	}
	answer, used, truncated, genDegraded, abandoned := h.generate(ctx, gen, tmpl, req, res.Sources)
	if abandoned {
		return // the client went away
	}
	out.Answer = answer
	if genDegraded != nil {
		degraded = append(degraded, *genDegraded)
	}
	if used != nil {
		out.Template = wire.Ptr(used.ID)
		out.TemplateVersion = wire.Ptr(used.Version)
		out.TemplateHash = wire.Ptr(used.Hash)
		out.Model = wire.Ptr(gen.Model())
		if truncated {
			out.Truncated = wire.Ptr(true)
		}
	}
	out.Degraded = degraded
	writeJSON(w, http.StatusOK, out)
}

// generate is step 14. used is the template that produced the answer (nil
// when none did: untemplated, no LLM, or a failure). abandoned is true only
// when the client went away during the call.
func (h *queryHandlers) generate(ctx context.Context, gen *generate.Generator, tmpl *generate.Template,
	req wire.QueryRequest, sources []wire.Source) (answer string, used *generate.Template, truncated bool,
	degraded *wire.DegradedEntry, abandoned bool) {
	if gen == nil {
		return generate.FallbackAnswer(generate.PrefixNotConfigured, req.Query, sources), nil, false, nil, false
	}
	end := stage(ctx, "generate")
	var err error
	if tmpl == nil {
		answer, err = gen.Generate(ctx, req.Query, sources, h.q.MaxOutputTokens)
	} else {
		var system, user string
		passages := gen.FormatContext(sources)
		system, user, err = tmpl.Render(req.TemplateVars, passages)
		if err == nil && tmpl.Writes(req.TemplateVars, passages, req.UnencodableTemplateVars) {
			// A value that is not valid UTF-8 is never sent: the request
			// gets the fallback answer and a generation entry.
			err = generate.ErrUnencodableTemplateValue
		}
		if err == nil {
			maxTokens := h.q.MaxOutputTokens
			if tmpl.MaxOutputTokens != nil {
				maxTokens = *tmpl.MaxOutputTokens
			}
			answer, truncated, err = gen.GenerateWith(ctx, system, user, maxTokens)
		}
	}
	end()
	if err == nil {
		if tmpl != nil {
			used = tmpl
		}
		return answer, used, truncated, nil, false
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return "", nil, false, nil, true
	}
	reason := generate.DegradedReason(err)
	h.log.WarnContext(ctx, "answer generation failed; returning sources only",
		slog.String(loggerKey, "ragstack.api.routers.query"), slog.String("reason", reason))
	return generate.FallbackAnswer(generate.PrefixFailed, req.Query, sources), nil, false,
		&wire.DegradedEntry{Component: wire.ComponentGeneration, Reason: reason}, false
}
