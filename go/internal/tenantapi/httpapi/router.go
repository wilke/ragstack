// Package httpapi is the Go tenant API's HTTP layer: the chi router, the
// middleware chain, the error model and the handlers. It is the only
// tenantapi package that uses net/http server types (plan 2.2).
package httpapi

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"
	chimw "github.com/go-chi/chi/v5/middleware"

	"github.com/ragstack/ragstack/internal/tenantapi/authn"
	"github.com/ragstack/ragstack/internal/tenantapi/quota"
	"github.com/ragstack/ragstack/internal/tenantapi/version"
)

// Operation is one of the 16 phase-1 read operations (plan 4.2).
type Operation struct {
	Method  string
	Pattern string // chi pattern
	// Auth: behind the Authenticator (every /v1 route; Python's
	// resolve_tenant / resolve_principal / require_role groups).
	Auth bool
	// Slot: behind the tenant concurrency limiter (Python's tenant_slot).
	Slot bool
	// Admin: requires the admin role (enforced from step P10; recorded here).
	Admin bool
}

// Key is "METHOD pattern", the key of Options.Handlers.
func (o Operation) Key() string { return o.Method + " " + o.Pattern }

// Operations is the phase-1 surface. Every entry is routed: one with no
// handler answers 501 (see notImplemented), never 404, so a gateway path
// split that sends a phase-1 path here can never fall through silently.
var Operations = []Operation{
	{Method: http.MethodGet, Pattern: "/health"},
	{Method: http.MethodGet, Pattern: "/v1/health/deep", Auth: true, Admin: true},
	{Method: http.MethodGet, Pattern: "/v1/version", Auth: true},
	{Method: http.MethodPost, Pattern: "/v1/query", Auth: true, Slot: true},
	{Method: http.MethodPost, Pattern: "/v1/retrieve", Auth: true, Slot: true},
	{Method: http.MethodGet, Pattern: "/v1/collections", Auth: true},
	{Method: http.MethodGet, Pattern: "/v1/chunks", Auth: true, Slot: true},
	{Method: http.MethodGet, Pattern: "/v1/prompt-templates", Auth: true},
	{Method: http.MethodGet, Pattern: "/v1/models/available", Auth: true},
	{Method: http.MethodGet, Pattern: "/v1/documents", Auth: true},
	{Method: http.MethodGet, Pattern: "/v1/ingest/{job_id}", Auth: true},
	{Method: http.MethodGet, Pattern: "/v1/jobs", Auth: true, Admin: true},
	{Method: http.MethodGet, Pattern: "/v1/config", Auth: true, Admin: true},
	{Method: http.MethodGet, Pattern: "/v1/stats/stores", Auth: true},
	{Method: http.MethodGet, Pattern: "/v1/stats/tenants", Auth: true},
	{Method: http.MethodGet, Pattern: "/v1/stats/models", Auth: true, Admin: true},
}

// Options configure New.
type Options struct {
	Logger         *slog.Logger
	Authenticator  authn.Authenticator
	Limiter        *quota.Limiter
	Version        version.Info
	Deadline       time.Duration // REQUEST_DEADLINE_SECONDS
	AllowedOrigins []string      // ALLOWED_ORIGINS
	RootPath       string        // ROOT_PATH
	MaxBodyBytes   int64         // 0 = DefaultMaxBodyBytes

	// Handlers overrides or supplies operation handlers by Operation.Key();
	// later steps register theirs here, tests inject fakes.
	Handlers map[string]http.Handler

	// trace, when set (tests), is called with each chain element's name as
	// the request enters it.
	trace func(name string)
}

// New builds the whole handler: middleware chain around the router.
func New(o Options) http.Handler {
	if o.Logger == nil {
		o.Logger = discardLogger()
	}
	if o.MaxBodyBytes <= 0 {
		o.MaxBodyBytes = DefaultMaxBodyBytes
	}
	if o.Deadline <= 0 {
		o.Deadline = 60 * time.Second
	}
	if o.Authenticator == nil {
		o.Authenticator = refuseAll{}
	}
	mark := func(name string, mw middleware) middleware {
		if o.trace == nil {
			return mw
		}
		return func(next http.Handler) http.Handler {
			inner := mw(next)
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				o.trace(name)
				inner.ServeHTTP(w, r)
			})
		}
	}

	handlers := map[string]http.Handler{
		"GET /health":     http.HandlerFunc(health),
		"GET /v1/version": versionHandler(o.Version),
	}
	for k, h := range o.Handlers {
		handlers[k] = h
	}

	mux := chi.NewRouter()
	mux.Use(chimw.GetHead)
	mux.NotFound(func(w http.ResponseWriter, _ *http.Request) {
		Fail(w, http.StatusNotFound, DetailNotFound)
	})
	mux.MethodNotAllowed(func(w http.ResponseWriter, r *http.Request) {
		var methods []string
		for _, m := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
			if mux.Match(chi.NewRouteContext(), m, r.URL.Path) {
				methods = append(methods, m)
			}
		}
		w.Header().Set("Allow", allowHeader(methods))
		Fail(w, http.StatusMethodNotAllowed, DetailMethodNotAllowed)
	})

	authMW := mark("authn", authenticate(o.Authenticator))
	slotMW := mark("slot", tenantSlot(o.Limiter))
	for _, op := range Operations {
		h, ok := handlers[op.Key()]
		if !ok {
			// Unimplemented: answered before authentication, since it
			// reveals nothing and serves nothing.
			mux.Method(op.Method, op.Pattern, notImplemented())
			continue
		}
		if o.trace != nil {
			inner := h
			h = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { o.trace("handler"); inner.ServeHTTP(w, r) })
		}
		if op.Slot {
			h = slotMW(h)
		}
		if op.Auth {
			h = authMW(h)
		}
		mux.Method(op.Method, op.Pattern, h)
	}

	var inflight atomic.Int64
	chain := map[string]middleware{
		"request":   requestContext(o.Logger, &inflight),
		"recover":   recoverer(o.Logger),
		"rootpath":  rootPath(o.RootPath),
		"cors":      cors(o.AllowedOrigins),
		"bodylimit": bodyLimit(o.MaxBodyBytes),
		"deadline":  deadline(o.Deadline),
	}
	var h http.Handler = mux
	for i := len(chainOrder) - 1; i >= 0; i-- {
		name := chainOrder[i]
		h = mark(name, chain[name])(h)
	}
	return h
}

// notImplemented is the answer of a phase-1 operation this build does not
// serve yet: 501 with the contract's error body.
func notImplemented() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		Fail(w, http.StatusNotImplemented, DetailNotImplemented)
	})
}

// refuseAll is the Authenticator when none is supplied: nothing gets in.
type refuseAll struct{}

func (refuseAll) Authenticate(*http.Request) (authn.Principal, error) {
	return authn.Principal{}, &authn.Error{Status: http.StatusServiceUnavailable, Detail: authn.NotAvailable}
}

// ServerTimeouts of the listener. There is no WriteTimeout: the request
// deadline bounds handlers through their context, and a fixed write timeout
// would cut a query whose deadline is extended for a strict rerank (Q14).
const (
	ReadHeaderTimeout = 10 * time.Second
	IdleTimeout       = 120 * time.Second
)

// Serve runs h on ln until ctx ends, then stops accepting (the listener is
// closed, so new connections are refused), lets in-flight requests finish
// for up to drain, and then closes what is left. It returns nil after a
// clean drain.
func Serve(ctx context.Context, ln net.Listener, h http.Handler, drain time.Duration, log *slog.Logger) error {
	if log == nil {
		log = discardLogger()
	}
	srv := &http.Server{
		Handler:           h,
		ReadHeaderTimeout: ReadHeaderTimeout,
		IdleTimeout:       IdleTimeout,
		ErrorLog:          slog.NewLogLogger(log.Handler(), slog.LevelWarn),
	}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down: draining in-flight requests", slog.String(loggerKey, "ragstack.api"), slog.Duration("drain", drain))
	dctx, cancel := context.WithTimeout(context.Background(), drain)
	defer cancel()
	err := srv.Shutdown(dctx)
	if errors.Is(err, context.DeadlineExceeded) {
		log.Warn("drain time exceeded; closing remaining connections", slog.String(loggerKey, "ragstack.api"))
		_ = srv.Close()
	}
	if serr := <-errc; serr != nil && !errors.Is(serr, http.ErrServerClosed) {
		return serr
	}
	return err
}

func discardLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }
