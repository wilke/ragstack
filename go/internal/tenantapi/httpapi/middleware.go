package httpapi

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"runtime/debug"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ragstack/ragstack/internal/tenantapi/authn"
	"github.com/ragstack/ragstack/internal/tenantapi/obs"
	"github.com/ragstack/ragstack/internal/tenantapi/quota"
	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

// The middleware chain, outermost first. The order is Python's
// (api/main.py: ServerErrorMiddleware + the Exception handler, then
// RequestContextMiddleware, RootPathMiddleware, CORSMiddleware, the upload
// guard, routing, then the route's dependencies) with the Go additions
// slotted where they must sit:
//
//  1. request   request id, X-Request-Id on every response, the summary line.
//     Outermost, so a panic's 500, a CORS preflight and a 404 all
//     carry the id and get a line.
//  2. recover   a panic becomes 500 {"detail":"Internal Server Error"};
//     inside request so the id is already on the response.
//  3. rootpath  strip ROOT_PATH before routing.
//  4. cors      Starlette's CORSMiddleware; a preflight is answered here.
//  5. bodylimit refuse an oversized body (413) before anything reads it.
//  6. deadline  REQUEST_DEADLINE_SECONDS on the request context; a handler
//     that ran out of time without answering gets the timeout 503.
//     Outside the limiter, so the queue wait is bounded by it.
//     -- routing (chi): 404 / 405 are decided here, before authentication,
//     as in FastAPI --
//  7. authn     per route, every /v1 operation: the Authenticator.
//  8. slot      per route, query/retrieve/chunks only: the tenant limiter,
//     keyed by the principal's tenant, hence after authn.
//     -- handler --
var chainOrder = []string{"request", "recover", "rootpath", "cors", "bodylimit", "deadline"}

// DefaultMaxBodyBytes bounds a request body. Python sets no limit on JSON
// bodies; the largest legitimate read-path body (a query plus filters and
// template variables) is a few kilobytes.
const DefaultMaxBodyBytes = 1 << 20

type middleware func(http.Handler) http.Handler

// statusWriter records the status and whether the header was written.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		if w.status == 0 {
			w.status = http.StatusOK
		}
		f.Flush()
	}
}

func (w *statusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if h, ok := w.ResponseWriter.(http.Hijacker); ok {
		return h.Hijack()
	}
	return nil, nil, errors.New("hijack not supported")
}

func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func written(w http.ResponseWriter) bool {
	for {
		switch x := w.(type) {
		case *statusWriter:
			if x.status != 0 {
				return true
			}
			w = x.ResponseWriter
		case interface{ Unwrap() http.ResponseWriter }:
			w = x.Unwrap()
		default:
			return false
		}
	}
}

// requestContext is middleware 1.
func requestContext(log *slog.Logger, inflight *atomic.Int64) middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rq := &obs.Request{
				ID:         obs.NewRequestID(),
				UpstreamID: obs.UpstreamID(r.Header.Get("X-Request-ID")),
				Route:      r.Method + " " + r.URL.Path,
			}
			ctx := obs.WithRequest(r.Context(), rq)
			w.Header().Set("X-Request-Id", rq.ID)
			sw := &statusWriter{ResponseWriter: w}
			inflight.Add(1)
			start := time.Now()
			defer func() {
				p := recover()
				status := sw.status
				if p != nil {
					status = http.StatusInternalServerError
					rq.MarkOutcome(obs.OutcomeUnhandled)
				} else if errors.Is(r.Context().Err(), context.Canceled) {
					rq.MarkOutcome(obs.OutcomeClientDisconnected)
				}
				concurrent := inflight.Load()
				inflight.Add(-1)
				rq.Summary(ctx, log, status, time.Since(start), concurrent)
				if p != nil {
					panic(p)
				}
			}()
			next.ServeHTTP(sw, r.WithContext(ctx))
		})
	}
}

// recoverer is middleware 2.
func recoverer(log *slog.Logger) middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer func() {
				p := recover()
				if p == nil {
					return
				}
				if p == http.ErrAbortHandler {
					panic(p)
				}
				if rq := obs.FromContext(r.Context()); rq != nil {
					rq.MarkOutcome(obs.OutcomeUnhandled)
				}
				// The panic value's type only: its text may carry request data.
				log.ErrorContext(r.Context(), fmt.Sprintf("unhandled %T", p),
					slog.String(obs.LoggerKey, "ragstack.api"), slog.String("stack", string(debug.Stack())))
				if written(w) {
					// Too late for a body; drop the connection so the client
					// sees a failure, not a truncated 200.
					panic(http.ErrAbortHandler)
				}
				Fail(w, http.StatusInternalServerError, DetailInternal)
			}()
			next.ServeHTTP(w, r)
		})
	}
}

// rootPath is middleware 3: with ROOT_PATH pinned, a request path under it
// is routed without it (Starlette's get_route_path; the mounted-but-not-
// stripped proxy arrangement). X-Forwarded-Prefix only changes URLs the app
// emits, and this server emits none, so it is ignored.
func rootPath(prefix string) middleware {
	prefix = strings.TrimRight(prefix, "/")
	return func(next http.Handler) http.Handler {
		if prefix == "" {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			p := r.URL.Path
			if p == prefix || strings.HasPrefix(p, prefix+"/") {
				r2 := r.Clone(r.Context())
				r2.URL.Path = strings.TrimPrefix(p, prefix)
				if r2.URL.Path == "" {
					r2.URL.Path = "/"
				}
				r2.URL.RawPath = ""
				r = r2
			}
			next.ServeHTTP(w, r)
		})
	}
}

// bodyLimit is middleware 5.
func bodyLimit(max int64) middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.ContentLength > max {
				Fail(w, http.StatusRequestEntityTooLarge, DetailBodyTooLarge)
				return
			}
			if r.Body != nil && r.Body != http.NoBody {
				r.Body = http.MaxBytesReader(w, r.Body, max)
			}
			next.ServeHTTP(w, r)
		})
	}
}

// ReadBody reads the request body (bounded by middleware 5). Pass its error
// to FailDecode.
func ReadBody(r *http.Request) ([]byte, error) {
	if r.Body == nil {
		return nil, nil
	}
	return io.ReadAll(r.Body)
}

// deadline is middleware 6.
func deadline(d time.Duration) middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctx, cancel := context.WithTimeout(r.Context(), d)
			defer cancel()
			sw := &statusWriter{ResponseWriter: w}
			next.ServeHTTP(sw, r.WithContext(ctx))
			if sw.status == 0 && errors.Is(ctx.Err(), context.DeadlineExceeded) && r.Context().Err() == nil {
				FailStore(sw, r.WithContext(ctx), wire.ReasonTimeout, DetailDeadline)
			}
		})
	}
}

// authenticate is middleware 7.
func authenticate(a authn.Authenticator) middleware {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			p, err := a.Authenticate(r)
			if err != nil {
				var ae *authn.Error
				if errors.As(err, &ae) {
					Fail(w, ae.Status, ae.Detail)
				} else {
					Fail(w, http.StatusServiceUnavailable, "authentication unavailable")
				}
				return
			}
			if rq := obs.FromContext(r.Context()); rq != nil {
				rq.SetPrincipal(p.Tenant, p.Role)
			}
			next.ServeHTTP(w, r.WithContext(authn.WithPrincipal(r.Context(), p)))
		})
	}
}

// tenantSlot is middleware 8: 503 {"detail": "tenant concurrency limit
// reached; retry later"} with Retry-After: 1 when the tenant's slots stay
// full for the queue wait or the deadline (plan 5.3).
func tenantSlot(l *quota.Limiter) middleware {
	return func(next http.Handler) http.Handler {
		if !l.Enabled() {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			p, ok := authn.FromContext(r.Context())
			if !ok {
				// Wiring error: a slot route without authentication.
				Fail(w, http.StatusInternalServerError, DetailInternal)
				return
			}
			stop := func() {}
			if rq := obs.FromContext(r.Context()); rq != nil {
				stop = rq.Time("queue")
			}
			release, err := l.Acquire(r.Context(), p.Tenant)
			stop()
			if err != nil {
				if errors.Is(err, quota.ErrBusy) {
					w.Header().Set("Retry-After", fmt.Sprint(RetryAfterBusy))
					Fail(w, http.StatusServiceUnavailable, DetailTenantBusy)
				}
				return // client gone: nothing to answer
			}
			defer release()
			next.ServeHTTP(w, r)
		})
	}
}

// cors is middleware 4, a port of Starlette's CORSMiddleware as api/main.py
// configures it: allow_origins=ALLOWED_ORIGINS, allow_credentials unless "*"
// is among them, allow_methods=["*"], allow_headers=["*"],
// expose_headers=["X-Request-Id", "Retry-After"], max_age 600.
func cors(origins []string) middleware {
	allowAll := false
	allowed := map[string]bool{}
	for _, o := range origins {
		if o == "*" {
			allowAll = true
		}
		allowed[o] = true
	}
	credentials := !allowAll
	explicitPreflight := !allowAll || credentials
	const methods = "DELETE, GET, HEAD, OPTIONS, PATCH, POST, PUT"
	isAllowed := func(o string) bool { return allowAll || allowed[o] }

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			origin := r.Header.Get("Origin")
			if origin == "" {
				next.ServeHTTP(w, r)
				return
			}
			h := w.Header()
			if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
				var failures []string
				if explicitPreflight {
					h.Add("Vary", "Origin")
				} else {
					h.Set("Access-Control-Allow-Origin", "*")
				}
				h.Set("Access-Control-Allow-Methods", methods)
				h.Set("Access-Control-Max-Age", "600")
				if credentials {
					h.Set("Access-Control-Allow-Credentials", "true")
				}
				if isAllowed(origin) {
					if explicitPreflight {
						h.Set("Access-Control-Allow-Origin", origin)
					}
				} else {
					failures = append(failures, "origin")
				}
				if !corsMethods[r.Header.Get("Access-Control-Request-Method")] {
					failures = append(failures, "method")
				}
				if rh := r.Header.Values("Access-Control-Request-Headers"); len(rh) > 0 {
					h.Set("Access-Control-Allow-Headers", strings.Join(rh, ", "))
				}
				h.Set("Content-Type", "text/plain; charset=utf-8")
				if len(failures) > 0 {
					w.WriteHeader(http.StatusBadRequest)
					_, _ = io.WriteString(w, "Disallowed CORS "+strings.Join(failures, ", "))
					return
				}
				w.WriteHeader(http.StatusOK)
				_, _ = io.WriteString(w, "OK")
				return
			}
			// Simple request.
			if allowAll {
				h.Set("Access-Control-Allow-Origin", "*")
			}
			if credentials {
				h.Set("Access-Control-Allow-Credentials", "true")
			}
			h.Set("Access-Control-Expose-Headers", "X-Request-Id, Retry-After")
			if (allowAll && r.Header.Get("Cookie") != "") || (!allowAll && isAllowed(origin)) {
				h.Set("Access-Control-Allow-Origin", origin)
				h.Add("Vary", "Origin")
			}
			next.ServeHTTP(w, r)
		})
	}
}

// corsMethods is Starlette's expansion of allow_methods=["*"].
var corsMethods = map[string]bool{"DELETE": true, "GET": true, "HEAD": true, "OPTIONS": true, "PATCH": true, "POST": true, "PUT": true}

// allowHeader is the Allow value of a 405: the path's methods, with HEAD
// beside GET as Starlette adds it, sorted.
func allowHeader(methods []string) string {
	set := map[string]bool{}
	for _, m := range methods {
		set[m] = true
		if m == http.MethodGet {
			set[http.MethodHead] = true
		}
	}
	out := make([]string, 0, len(set))
	for m := range set {
		out = append(out, m)
	}
	sort.Strings(out)
	return strings.Join(out, ", ")
}
