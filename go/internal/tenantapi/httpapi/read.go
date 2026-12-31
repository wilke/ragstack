package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/ragstack/ragstack/internal/tenantapi/authn"
	"github.com/ragstack/ragstack/internal/tenantapi/authz"
	"github.com/ragstack/ragstack/internal/tenantapi/embed"
	"github.com/ragstack/ragstack/internal/tenantapi/filters"
	"github.com/ragstack/ragstack/internal/tenantapi/lifecycle"
	"github.com/ragstack/ragstack/internal/tenantapi/modelreg"
	"github.com/ragstack/ragstack/internal/tenantapi/obs"
	"github.com/ragstack/ragstack/internal/tenantapi/rerank"
	"github.com/ragstack/ragstack/internal/tenantapi/retrieval"
	"github.com/ragstack/ragstack/internal/tenantapi/tenancy"
	"github.com/ragstack/ragstack/internal/tenantapi/text"
	"github.com/ragstack/ragstack/internal/tenantapi/vector"
	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

// The read handlers (plan step P17): POST /v1/retrieve and GET /v1/chunks.
//
// # The order inside a request
//
// Both handlers do the same things in the same order, and the order is the
// point: nothing that belongs to a collection is touched before the caller
// is known to be allowed to read it and the collection is known to be
// servable.
//
//  1. authenticate              middleware 7; the handler reads the Principal
//                               from the context and never a header
//  2. decode and validate       422 / 400, as Python's request model and
//                               validate_filter_values do, before anything
//                               is resolved (query.py:1042-1045)
//  3. resolve and authorize     authz.ResolveRead / ResolveReadEach: the
//                               registry, the allowlist and the ACL rows in
//                               one step; a collection the caller may not
//                               read is the 404 of one that does not exist
//  4. lifecycle gate            per collection, only after EVERY collection
//                               of the request was authorized
//  5. tenancy scope             tenancy.ForEach from the decisions: one scope
//                               per collection, never merged
//  6. store handles             CollectionStores.For, per authorized
//                               collection; nothing is sent
//  7. bind filters to scopes    filters.Expr.Scope(scope) per collection
//  8. read                      retrieval.Retriever / vector GetChunks
//  9. touch                     Tracker.Touch, in memory, after a served read
// 10. shape the response
//
// Steps 3 and 4 make no store call: authorization reads the registry
// snapshot and the ACL database, the gate the registry snapshot.
// TestNoStoreCallBeforeAuthorizationAndGate counts the calls.

// ReadAuthorizer is the part of *authz.Authorizer the read handlers use.
type ReadAuthorizer interface {
	ResolveRead(ctx context.Context, p authz.Principal, collection *string) (authz.Decision, error)
	ResolveReadEach(ctx context.Context, p authz.Principal, ids []string) ([]authz.Decision, error)
}

// LifecycleGate is the part of *lifecycle.Gate the read handlers use.
type LifecycleGate interface {
	Check(ctx context.Context, id string, bvbrcBearer bool) (lifecycle.Decision, error)
}

// CollectionHandles are the clients of one collection: its vector
// collection, its text index, its query embedder and that embedder's input
// policy. Vector and Text are handles built for the collection's registry
// entry id; they refuse a filters.Scoped made for another entry.
type CollectionHandles struct {
	Vector   retrieval.VectorSearcher
	Text     retrieval.TextSearcher
	Embedder retrieval.QueryEmbedder
	Policy   *embed.Policy
}

// CollectionStores hands out the clients of a collection. c must be the
// Collection of an authz.Decision that allows read (Decision.Collection);
// the handlers call For only after authorization and the lifecycle gate.
// For sends nothing.
//
// Policy is the embedding input policy alone, which For's handles carry
// too: the handlers use it to refuse an over-long query before any handle
// is built. It builds nothing and sends nothing.
type CollectionStores interface {
	For(ctx context.Context, c authz.Collection) (CollectionHandles, error)
	Policy(ctx context.Context, c authz.Collection) (*embed.Policy, error)
}

// Rerankers resolves the reranker of a request: the server's own for id ""
// (nil when reranking is off), else the per-request override (query.py
// _override_model). shared reports that the result is the server's own. A
// refusal is a *rerank.RequestError.
type Rerankers interface {
	ForRequest(id string) (r rerank.Reranker, shared bool, err error)
}

// Retriever is the part of *retrieval.Retriever the retrieve handler uses.
type Retriever interface {
	Retrieve(ctx context.Context, req retrieval.Request) (retrieval.Result, error)
}

// ReadOptions are the dependencies of the read handlers. Every field but
// Touch, StrictBodies and Logger is required: ReadHandlers refuses a nil one
// rather than serve with a missing check.
type ReadOptions struct {
	Authz     ReadAuthorizer
	Gate      LifecycleGate
	Stores    CollectionStores
	Rerankers Rerankers
	Retriever Retriever
	// Touch records, in memory, that a registry-tracked collection was
	// served (lifecycle.Tracker.Touch). nil = no tracking.
	Touch func(id string)
	// MaxTopK is MAX_TOP_K (<= 0 disables the ceiling); MaxChunkIDs is
	// MAX_CHUNK_IDS (<= 0 disables it).
	MaxTopK     int
	MaxChunkIDs int
	// StrictBodies refuses unknown request-body keys with a 422, as the
	// contract's additionalProperties:false reads. false ignores them, which
	// is what the Python API does.
	StrictBodies bool
	Logger       *slog.Logger

	// Expander runs the rewrite strategies of a request (step P18;
	// query._expand_query). nil = the plain query only.
	Expander QueryExpander

	// Dependencies records the outcome of each real call of a dependency
	// deep health reports (dependencies.go): the server's own reranker.
	// nil = nothing is recorded.
	Dependencies DependencyRecorder
}

// QueryExpander expands a query into retrieval variants (the query first)
// with the degraded entries of the strategies that failed. The error is
// non-nil only when ctx ended.
type QueryExpander interface {
	Expand(ctx context.Context, query string, strategies []string) ([]string, []wire.DegradedEntry, error)
}

type readHandlers struct {
	o   ReadOptions
	log *slog.Logger
}

// ReadHandlers returns the handlers of POST /v1/retrieve and GET /v1/chunks,
// keyed for Options.Handlers.
func ReadHandlers(o ReadOptions) (map[string]http.Handler, error) {
	switch {
	case o.Authz == nil:
		return nil, errors.New("httpapi: the read handlers need an authorizer")
	case o.Gate == nil:
		return nil, errors.New("httpapi: the read handlers need a lifecycle gate")
	case o.Stores == nil:
		return nil, errors.New("httpapi: the read handlers need the collection stores")
	case o.Rerankers == nil:
		return nil, errors.New("httpapi: the read handlers need a reranker source")
	case o.Retriever == nil:
		return nil, errors.New("httpapi: the read handlers need a retriever")
	}
	h := &readHandlers{o: o, log: o.Logger}
	if h.log == nil {
		h.log = discardLogger()
	}
	return map[string]http.Handler{
		"POST /v1/retrieve": http.HandlerFunc(h.retrieve),
		"GET /v1/chunks":    http.HandlerFunc(h.chunks),
	}, nil
}

// Detail texts of this file that Python does not have.
const (
	// DetailCollectionConfig: an authorized collection whose clients cannot
	// be built (its registry row names an embedding service this tenant does
	// not permit, a store name the clients refuse, ...). The cause is logged.
	DetailCollectionConfig = "collection configuration unavailable; refusing to serve (fail closed)"
)

// target is one authorized, servable collection of a request.
type target struct {
	col     authz.Collection
	scope   tenancy.Scope
	tracked bool // a registry row: touched after a served read
	handles CollectionHandles
}

// stage starts a stage timer on the request record.
func stage(ctx context.Context, name string) func() {
	if rq := obs.FromContext(ctx); rq != nil {
		return rq.Time(name)
	}
	return func() {}
}

// bvbrcBearer is security.gowe_caller(principal) is not None
// (security.py:904-919): a verified BV-BRC bearer identity with a subject.
func bvbrcBearer(p authn.Principal) bool {
	return p.Credential == authn.CredentialBearer && p.Issuer == "bvbrc" && p.Subject != ""
}

// resolve is steps 3-6: authorize, then handles.
func (h *readHandlers) resolve(w http.ResponseWriter, r *http.Request, p authn.Principal,
	single *string, many []string) ([]target, bool) {
	targets, ok := h.authorize(w, r, p, single, many)
	if !ok || !h.handles(w, r, targets) {
		return nil, false
	}
	return targets, true
}

// authorize is steps 3-5 for the collection(s) of a request: single (nil =
// the caller's default) or many (the `collections` form, when non-nil). It
// writes the refusal and returns ok=false when the request ends here.
func (h *readHandlers) authorize(w http.ResponseWriter, r *http.Request, p authn.Principal,
	single *string, many []string) ([]target, bool) {
	ctx := r.Context()
	end := stage(ctx, "authz")
	defer end()
	ap := authz.FromAuthn(p)

	// 3. resolve and authorize, all collections, before anything else.
	var decisions []authz.Decision
	if many != nil {
		ds, err := h.o.Authz.ResolveReadEach(ctx, ap, many)
		if err != nil {
			h.failAuthz(w, r, err)
			return nil, false
		}
		decisions = ds
	} else {
		d, err := h.o.Authz.ResolveRead(ctx, ap, single)
		if err != nil {
			h.failAuthz(w, r, err)
			return nil, false
		}
		decisions = []authz.Decision{d}
	}
	targets := make([]target, len(decisions))
	for i, d := range decisions {
		if err := authz.Enforce(d, authz.Read); err != nil {
			h.failAuthz(w, r, err)
			return nil, false
		}
		col, ok := d.Collection()
		if !ok {
			h.internal(w, r, "authz", errors.New("an allowing decision carries no collection"))
			return nil, false
		}
		targets[i].col = col
	}

	// 4. lifecycle gate, in request order. The gate is built without a
	// tracker: the touch is recorded in step 9, after the read was served.
	bearer := bvbrcBearer(p)
	for i := range targets {
		dec, err := h.o.Gate.Check(ctx, targets[i].col.ID, bearer)
		if err != nil {
			h.log.WarnContext(ctx, "collection registry unavailable at the lifecycle gate",
				slog.String(loggerKey, "ragstack.api"), slog.String("coll", targets[i].col.ID),
				slog.String("error", err.Error()))
			Fail(w, http.StatusServiceUnavailable, authz.DetailRegistryUnavailable)
			return nil, false
		}
		if !dec.Allow {
			for k, vs := range dec.Header() {
				for _, v := range vs {
					w.Header().Add(k, v)
				}
			}
			Fail(w, dec.Status, dec.Detail)
			return nil, false
		}
		targets[i].tracked = dec.Tracked
	}

	// 5. one scope per collection, from the decisions alone.
	scopes, err := tenancy.ForEach(ap, decisions)
	if err != nil {
		h.internal(w, r, "tenancy", err)
		return nil, false
	}
	for i := range targets {
		targets[i].scope = scopes[i]
	}
	if rq := obs.FromContext(ctx); rq != nil {
		n := 0
		if many != nil {
			n = len(targets)
		}
		rq.SetCollections(targets[len(targets)-1].col.ID, n)
	}
	return targets, true
}

// handles is step 6: the clients of each target (nothing is sent). It
// writes the refusal and returns false when one cannot be built.
func (h *readHandlers) handles(w http.ResponseWriter, r *http.Request, targets []target) bool {
	ctx := r.Context()
	for i := range targets {
		hd, err := h.o.Stores.For(ctx, targets[i].col)
		if err != nil {
			h.failConfig(w, r, targets[i].col.ID, err)
			return false
		}
		targets[i].handles = hd
	}
	return true
}

// policy is the embedding input policy of one target, without its handles.
func (h *readHandlers) policy(w http.ResponseWriter, r *http.Request, c authz.Collection) (*embed.Policy, bool) {
	pol, err := h.o.Stores.Policy(r.Context(), c)
	if err != nil {
		h.failConfig(w, r, c.ID, err)
		return nil, false
	}
	return pol, true
}

// failConfig is the fail-closed 503 of a collection whose clients cannot be
// built; the cause is logged.
func (h *readHandlers) failConfig(w http.ResponseWriter, r *http.Request, id string, err error) {
	h.log.ErrorContext(r.Context(), "collection clients cannot be built",
		slog.String(loggerKey, "ragstack.api"), slog.String("coll", id),
		slog.String("error", err.Error()))
	Fail(w, http.StatusServiceUnavailable, DetailCollectionConfig)
}

// touch is step 9.
func (h *readHandlers) touch(targets []target) {
	if h.o.Touch == nil {
		return
	}
	for _, t := range targets {
		if t.tracked {
			h.o.Touch(t.col.ID)
		}
	}
}

// querySHA is observability.stages.query_sha: the first 8 hex characters of
// the query's SHA-256. The query text itself is never logged.
func querySHA(q string) string {
	sum := sha256.Sum256([]byte(q))
	return hex.EncodeToString(sum[:])[:8]
}

// failAuthz writes an authorization refusal: {"detail": ...} with the
// error's status, nothing else (authz.Error).
func (h *readHandlers) failAuthz(w http.ResponseWriter, r *http.Request, err error) {
	var ae *authz.Error
	if !errors.As(err, &ae) {
		h.internal(w, r, "authz", err)
		return
	}
	if ae.Status >= 500 {
		h.log.WarnContext(r.Context(), "authorization could not decide",
			slog.String(loggerKey, "ragstack.api"), slog.Int("status", ae.Status),
			slog.String("error", ae.Error()))
	}
	Fail(w, ae.Status, ae.Detail)
}

// internal answers 500 {"detail": "Internal Server Error"} and logs where
// and the error's type and text. Callers pass only errors whose text holds
// no request data (the packages' own typed errors).
func (h *readHandlers) internal(w http.ResponseWriter, r *http.Request, where string, err error) {
	if rq := obs.FromContext(r.Context()); rq != nil {
		rq.MarkOutcome(obs.OutcomeUnhandled)
	}
	h.log.ErrorContext(r.Context(), "read handler failed",
		slog.String(loggerKey, "ragstack.api"), slog.String("where", where),
		slog.String("type", fmt.Sprintf("%T", err)), slog.String("error", err.Error()))
	Fail(w, http.StatusInternalServerError, DetailInternal)
}

// failEnvelope writes {detail, reason, request_id} (reason omitted when
// empty) with status: the body of api/main.py's exception handlers.
func failEnvelope(w http.ResponseWriter, r *http.Request, status int, reason, detail string) {
	rid := ""
	if rq := obs.FromContext(r.Context()); rq != nil {
		rid = rq.ID
	}
	writeJSON(w, status, wire.Error{Detail: detail, Reason: reason, RequestID: rid})
}

// failRead maps an error of the read itself (step 8) onto Python's answer:
//
//	*filters.Error                 400 {"detail"}            query.py:868-869, 1313-1317
//	*retrieval.RequestError        its status {"detail"}
//	*rerank.RequestError           its status {"detail"}     query.py:1133-1147
//	*embed.InputTooLongError       400 + reason              main.py:134-144
//	*embed.DimensionError          502 {detail, request_id}  main.py:147-158
//	*rerank.UnavailableError       503 + reason, no Retry-After   main.py:119-131
//	the request deadline           503 reason timeout + Retry-After 5   plan 5.1
//	a client that went away        nothing
//	*vector.Error                  503 "qdrant unavailable: ..." + reason + Retry-After 5
//	*text.Error, an outage         503 "elasticsearch unavailable: ..." + reason + Retry-After 5
//	*text.Error, anything else     500 (Python lets a 4xx from the index propagate)
//	*embed.Error                   500 (Python has no handler for an embedder failure)
//	anything else                  500
//
// The error texts used are the clients' own, which never hold a query, a
// filter value, a vector or a credential.
func (h *readHandlers) failRead(w http.ResponseWriter, r *http.Request, err error) {
	ctx := r.Context()
	var (
		fe  *filters.Error
		rqe *retrieval.RequestError
		rre *rerank.RequestError
		itl *embed.InputTooLongError
		de  *embed.DimensionError
		rue *rerank.UnavailableError
		ve  *vector.Error
		te  *text.Error
	)
	switch {
	case errors.As(err, &fe):
		Fail(w, fe.Status(), fe.Error())
	case errors.As(err, &rqe):
		Fail(w, rqe.Status, rqe.Detail)
	case errors.As(err, &rre):
		Fail(w, rre.Status, rre.Detail)
	case errors.As(err, &itl):
		failEnvelope(w, r, http.StatusBadRequest, wire.ReasonEmbeddingInputTooLong, itl.Error())
	case errors.As(err, &de):
		h.log.ErrorContext(ctx, "embedding: "+de.Error(), slog.String(loggerKey, "ragstack.api"))
		failEnvelope(w, r, http.StatusBadGateway, "", de.Error())
	case errors.As(err, &rue):
		failEnvelope(w, r, http.StatusServiceUnavailable, wire.ReasonRerankUnavailable, rue.Error())
	case ctx.Err() != nil:
		// The request's own context ended. A deadline is answered by the
		// deadline middleware's 503 when nothing was written; a client that
		// went away gets nothing.
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			FailStore(w, r, wire.ReasonTimeout, DetailDeadline)
		}
	case errors.As(err, &ve):
		h.storeUnavailable(w, r, "qdrant", ve.Reason(), ve.Error(), ve.Elapsed.Milliseconds())
	case errors.As(err, &te) && te.Unavailable():
		h.storeUnavailable(w, r, "elasticsearch", te.Reason(), te.Error(), te.Elapsed.Milliseconds())
	default:
		h.internal(w, r, "read", err)
	}
}

// storeUnavailable is api/main.py _store_unavailable (74-116).
func (h *readHandlers) storeUnavailable(w http.ResponseWriter, r *http.Request, store, reason, msg string, elapsedMS int64) {
	h.log.WarnContext(r.Context(), store+" unavailable: "+msg, slog.String(loggerKey, "ragstack.api"),
		slog.String("store", store), slog.String("reason", reason), slog.Int64("elapsed_ms", elapsedMS))
	FailStore(w, r, reason, store+" unavailable: "+msg)
}

// ---------------------------------------------------------------------------
// Steps shared by POST /v1/retrieve and POST /v1/query (step P18). Each
// writes its refusal and returns ok=false when the request ends there; none
// sends anything.

// jsonBody is step 2's read of a POST body: FastAPI parses a body as JSON
// only under a JSON media type; any other body reaches the request model as
// raw bytes, which is not an object (and an empty one is a missing body).
func (h *readHandlers) jsonBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	body, err := ReadBody(r)
	if FailDecode(w, err) {
		return nil, false
	}
	if !jsonContentType(r.Header.Get("Content-Type")) {
		fe := wire.FieldError{Loc: []string{"body"}, Type: "model_attributes_type",
			Msg: "Input should be a valid dictionary or object to extract fields from"}
		if len(body) == 0 {
			fe.Type, fe.Msg = "missing", "Field required"
		}
		FailValidation(w, &wire.ValidationError{Errors: []wire.FieldError{fe}})
		return nil, false
	}
	return body, true
}

// checkTopK is the top_k ceiling (MAX_TOP_K) of both request models.
func (h *readHandlers) checkTopK(w http.ResponseWriter, topK int) bool {
	if fe := wire.CheckTopK(topK, h.o.MaxTopK); fe != nil {
		FailValidation(w, &wire.ValidationError{Errors: []wire.FieldError{*fe}})
		return false
	}
	return true
}

// parseFilters is validate_filter_values (query.py:1040-1043) on the exact
// `filters` member of the body, then exclude_boilerplate's server-built
// condition (1051-1052). It reads nothing.
func (h *readHandlers) parseFilters(w http.ResponseWriter, r *http.Request, raw json.RawMessage, excludeBoilerplate bool) (filters.Expr, bool) {
	expr, err := filters.Parse(raw)
	if err != nil {
		var fe *filters.Error
		if errors.As(err, &fe) {
			Fail(w, fe.Status(), fe.Error())
			return filters.Expr{}, false
		}
		h.internal(w, r, "filters", errors.New("filters passed the body decoder and not the filter parser"))
		return filters.Expr{}, false
	}
	if excludeBoilerplate {
		expr = expr.WithExcludeBoilerplate()
	}
	return expr, true
}

// rerankerFor is the reranker of a request and the checks that need no
// retrieval (_override_model with build_reranker_for, then
// _check_rerank_required). It needs no store handle.
func (h *readHandlers) rerankerFor(w http.ResponseWriter, r *http.Request, override *string, required bool, rerankFlag *bool) (rr rerank.Reranker, shared, ok bool) {
	id := ""
	if override != nil {
		id = *override
	}
	rr, shared, err := h.o.Rerankers.ForRequest(id)
	if err != nil {
		h.failRead(w, r, err)
		return nil, false, false
	}
	if err := rerank.CheckRequired(required, rr, rerankFlag); err != nil {
		h.failRead(w, r, err)
		return nil, false, false
	}
	return rr, shared, true
}

// recordRerank is _maybe_rerank's dependency_health.record: the verdict of
// the rerank this request ran, when its reranker is the server's own. It
// runs before the request's own error handling, so a strict failure (503)
// is recorded too.
func (h *readHandlers) recordRerank(shared bool, v rerank.Verdict) {
	if shared {
		recordDependency(h.o.Dependencies, "reranker", v.State, v.Detail)
	}
}

// checkInput is _check_embedding_input over the authorized targets: from
// each collection's policy alone, before any handle is built.
func (h *readHandlers) checkInput(w http.ResponseWriter, r *http.Request, targets []target, query, mode string) ([]wire.DegradedEntry, bool) {
	checks := make([]embed.Target, len(targets))
	for i, t := range targets {
		pol, ok := h.policy(w, r, t.col)
		if !ok {
			return nil, false
		}
		checks[i] = embed.Target{ID: t.col.ID, Policy: pol}
	}
	degraded, err := embed.CheckQueryInput(checks, query, mode)
	if err != nil {
		h.failRead(w, r, err)
		return nil, false
	}
	return degraded, true
}

// bind is step 7: the caller's filters bound to each collection's own scope.
func (h *readHandlers) bind(w http.ResponseWriter, r *http.Request, targets []target, expr filters.Expr) ([]retrieval.Collection, bool) {
	cols := make([]retrieval.Collection, len(targets))
	for i, t := range targets {
		scoped, err := expr.Scope(t.scope)
		if err != nil {
			h.internal(w, r, "scope", err)
			return nil, false
		}
		cols[i] = retrieval.Collection{ID: t.col.ID, Vector: t.handles.Vector, Text: t.handles.Text,
			Embedder: t.handles.Embedder, Scope: scoped}
	}
	return cols, true
}

// expand runs the rewrite strategies (after authorization and the gate,
// so a refused request costs no LLM call). A request whose context ended
// gets the deadline's 503, or nothing when the client went away.
func (h *readHandlers) expand(w http.ResponseWriter, r *http.Request, query string, strategies []string) ([]string, []wire.DegradedEntry, bool) {
	if h.o.Expander == nil {
		return []string{query}, nil, true
	}
	ctx := r.Context()
	end := stage(ctx, "rewrite")
	variants, degraded, err := h.o.Expander.Expand(ctx, query, strategies)
	end()
	if err != nil {
		if ctx.Err() == nil {
			// A strategy needs a server LLM this server refuses (the
			// persisted assignment): the override's refusal, nothing sent.
			var re *modelreg.RequestError
			if errors.As(err, &re) {
				Fail(w, re.Status, re.Detail)
			} else {
				h.internal(w, r, "rewrite", err)
			}
			return nil, nil, false
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			FailStore(w, r, wire.ReasonTimeout, DetailDeadline)
		}
		return nil, nil, false
	}
	return variants, degraded, true
}
