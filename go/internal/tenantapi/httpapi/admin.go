package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/ragstack/ragstack/internal/settings"
	"github.com/ragstack/ragstack/internal/tenantapi/authn"
	"github.com/ragstack/ragstack/internal/tenantapi/authz"
	"github.com/ragstack/ragstack/internal/tenantapi/filters"
	"github.com/ragstack/ragstack/internal/tenantapi/obs"
)

// The admin and statistics handlers (plan step P20): GET /v1/config,
// /v1/stats/stores, /v1/stats/tenants, /v1/stats/models and
// /v1/health/deep. Source of truth: python/ragstack/api/routers/admin.py,
// stats.py, models.py and health_deep.py, and the include-time gates of
// api/main.py:259-288.
//
// # Who may call what
//
//	GET /v1/config         admin      (main.py:286, require_role(ROLE_ADMIN))
//	GET /v1/health/deep    admin      (main.py:287)
//	GET /v1/stats/models   admin      (main.py:288)
//	GET /v1/stats/stores   any authenticated caller; counts scoped to what
//	                       the caller may read (main.py:261)
//	GET /v1/stats/tenants  any authenticated caller; the policy map only
//	                       for an admin (stats.py:226-230)
//
// The role is the authenticated Principal's (authn), never anything the
// request carries. A caller without the admin role gets Python's 403
// {"detail": "insufficient role for this resource"} before the handler
// reads anything.
//
// # Bounds
//
// Every outbound call has its own timeout and every handler an overall
// deadline; fan-out is bounded (AdminFanOut concurrent calls), never one
// goroutine per cell. A probe or count that fails, times out or is not
// started before the deadline is reported in the body as Python reports a
// failure (unavailable, unreachable, down), never as a 500.
//
// # What the bodies never carry
//
// No API key, store key, model key, password, DSN or key map; no URL
// userinfo, query or fragment (redactURL); no store or transport error text
// (only a fixed classification: timeout, unreachable, HTTP status). Python
// returns more in places; see the step's report and the golden test's
// difference list.

// Bounds of the admin and statistics handlers.
const (
	// ProbeTimeout bounds one dependency or store liveness probe
	// (health_deep.py PROBE_TIMEOUT_S).
	ProbeTimeout = 3 * time.Second
	// ModelProbeTimeout bounds one GET /v1/stats/models probe
	// (models.py _probe, timeout=4.0).
	ModelProbeTimeout = 4 * time.Second
	// DeepHealthDeadline bounds GET /v1/health/deep as a whole; every check
	// runs concurrently under ProbeTimeout, so it is reached only when a
	// check ignores its own bound.
	DeepHealthDeadline = 5 * time.Second
	// ModelsDeadline bounds GET /v1/stats/models as a whole.
	ModelsDeadline = 10 * time.Second
	// CountsDeadline bounds the store counts of one /v1/stats request; a
	// count not answered by then is unavailable. Each count also has the
	// store client's own bound (Qdrant: exact within 5 s, then estimate).
	CountsDeadline = 20 * time.Second
	// VerdictTTL is how long a dependency verdict is served without
	// re-probing (observability/dependencies.py DEFAULT_TTL_S).
	VerdictTTL = 10 * time.Second
	// AdminFanOut is the most store counts or endpoint probes one request
	// runs at once.
	AdminFanOut = 8
	// maxProbeBody is the most of a probe answer that is read.
	maxProbeBody = 64 << 10
)

// AdminAuthorizer is the part of *authz.Authorizer the statistics handlers
// use.
type AdminAuthorizer interface {
	Collections() ([]authz.Collection, error)
	FilterReadable(ctx context.Context, p authz.Principal, entries []authz.Collection) ([]authz.Decision, error)
	Restriction(p authz.Principal) (ids []string, restricted bool, err error)
	Policy() map[string][]string
}

// TenantCounter is a store handle's tenant-filtered count
// (vector.Collection and text.Store both satisfy it).
type TenantCounter interface {
	CountTenants(ctx context.Context, scope filters.Scoped) (int64, error)
}

// CountStores hands out the counting handles of one collection. c is the
// Collection of a decision that allows read; nothing is sent.
type CountStores interface {
	Counters(c authz.Collection) (vector, text TenantCounter, err error)
}

// StoreProbes are the read-only liveness probes of the stores of record,
// as GET /v1/health/deep runs them. A nil function is a store with nothing
// to probe (in-process): it is reported live.
type StoreProbes struct {
	Vector func(ctx context.Context) error
	Text   func(ctx context.Context) error
	Jobs   func(ctx context.Context) error
}

// AdminOptions are the dependencies of the admin and statistics handlers.
// Settings, Authz, Counts and Rerankers are required.
type AdminOptions struct {
	Settings  *settings.Settings
	Authz     AdminAuthorizer
	Counts    CountStores
	Probes    StoreProbes
	Rerankers Rerankers
	// LLM is the server's generator source (the generation step's
	// generate.Generators); nil = LLM_ENDPOINT as configured.
	LLM ServerLLM
	// HTTP is the client of the model and dependency probes; nil = a
	// client that never follows a redirect.
	HTTP   *http.Client
	Logger *slog.Logger
	// Now is the verdict cache's clock (tests); nil = time.Now. Ignored
	// when Dependencies is set.
	Now func() time.Time
	// Dependencies is the verdict cache the request path also records into
	// (ReadOptions.Dependencies); nil = a cache of this handler set's own,
	// which only the probes write.
	Dependencies *DependencyHealth
}

// ServerLLM reports the base URL of the server's LLM: "" with a nil error
// when none is configured, an error when the persisted `llm` assignment is
// refused (its text is never placed in a body).
type ServerLLM interface {
	ServerEndpoint() (string, error)
}

type adminHandlers struct {
	o       AdminOptions
	st      *settings.Settings
	log     *slog.Logger
	http    *http.Client
	cfg     *configRenderer
	verdict *verdictCache
	clean   *sanitiser
}

// AdminHandlers returns the handlers of the five admin and statistics
// operations, keyed for Options.Handlers. It refuses a missing dependency
// and a /v1/config table that would render a secret (see config.go).
func AdminHandlers(o AdminOptions) (map[string]http.Handler, error) {
	switch {
	case o.Settings == nil:
		return nil, errors.New("httpapi: the admin handlers need the settings")
	case o.Authz == nil:
		return nil, errors.New("httpapi: the admin handlers need an authorizer")
	case o.Counts == nil:
		return nil, errors.New("httpapi: the admin handlers need the counting stores")
	case o.Rerankers == nil:
		return nil, errors.New("httpapi: the admin handlers need a reranker source")
	}
	cfg, err := newConfigRenderer()
	if err != nil {
		return nil, err
	}
	h := &adminHandlers{o: o, st: o.Settings, log: o.Logger, http: o.HTTP, cfg: cfg, clean: newSanitiser(o.Settings)}
	if h.log == nil {
		h.log = discardLogger()
	}
	if h.http == nil {
		h.http = &http.Client{CheckRedirect: noRedirect}
	}
	deps := o.Dependencies
	if deps == nil {
		deps = NewDependencyHealth(o.Settings, o.Now)
	}
	h.verdict = deps.cache
	return map[string]http.Handler{
		"GET /v1/config":        h.adminOnly(h.config),
		"GET /v1/health/deep":   h.adminOnly(h.healthDeep),
		"GET /v1/stats/models":  h.adminOnly(h.statsModels),
		"GET /v1/stats/stores":  http.HandlerFunc(h.statsStores),
		"GET /v1/stats/tenants": http.HandlerFunc(h.statsTenants),
	}, nil
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// adminOnly is require_role(ROLE_ADMIN): the authenticated principal's
// role, from the request context the authentication middleware filled.
func (h *adminHandlers) adminOnly(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok := authn.FromContext(r.Context())
		if !ok {
			h.internal(w, r, "admin", errors.New("no principal in the request context"))
			return
		}
		if p.Role != authn.RoleAdmin {
			Fail(w, http.StatusForbidden, DetailInsufficientRole)
			return
		}
		next(w, r)
	})
}

func (h *adminHandlers) internal(w http.ResponseWriter, r *http.Request, where string, err error) {
	if rq := obs.FromContext(r.Context()); rq != nil {
		rq.MarkOutcome(obs.OutcomeUnhandled)
	}
	h.log.ErrorContext(r.Context(), "admin handler failed",
		slog.String(loggerKey, "ragstack.api"), slog.String("where", where),
		slog.String("type", fmt.Sprintf("%T", err)), slog.String("error", err.Error()))
	Fail(w, http.StatusInternalServerError, DetailInternal)
}

// failAuthz writes an authorization refusal (its status and detail only).
func (h *adminHandlers) failAuthz(w http.ResponseWriter, r *http.Request, err error) {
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

// ---------------------------------------------------------------- bounded fan-out

// fanOut runs fn(i) for i in [0, n) with at most AdminFanOut at once. A task
// not started before ctx ends is skipped (its result stays the zero value,
// which every caller reads as "unavailable").
func fanOut(ctx context.Context, n int, fn func(ctx context.Context, i int)) {
	sem := make(chan struct{}, AdminFanOut)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return
		}
		wg.Add(1)
		go func(i int) {
			defer func() { <-sem; wg.Done() }()
			guard(ctx, func() { fn(ctx, i) })
		}(i)
	}
	wg.Wait()
}

// guard runs fn and turns a panic into nothing: the goroutines of a
// handler are outside the recover middleware, and a panic there would stop
// the process. The task's result stays unset, which its caller reads as
// "unavailable".
func guard(ctx context.Context, fn func()) {
	defer func() {
		if v := recover(); v != nil {
			slog.Default().ErrorContext(ctx, "admin task panicked; reported as unavailable",
				slog.String(loggerKey, "ragstack.api"), slog.String("panic", fmt.Sprint(v)))
		}
	}()
	fn()
}

// ---------------------------------------------------------------- probes

// probeAnswer is what one bounded GET learned. The answer's text is held
// only as doc, already sanitised (sanitise.go); the raw body never leaves
// get.
type probeAnswer struct {
	status  int
	doc     map[string]any // the JSON object answered, sanitised; nil if none
	failure string         // "" when an answer arrived: "timeout", "unreachable"
	elapsed time.Duration
}

// get is one bounded GET of rawURL. key, when set, is sent as a Bearer
// token and is never part of anything returned. Userinfo is removed from
// the URL before the request, so the client derives no Basic credential
// from it: no probe needs one (the ingest engine's health, the sidecars'
// /ready and /health, and the routers' /v1/models and /setup answer
// without it, or take the configured key).
func (h *adminHandlers) get(ctx context.Context, rawURL string, key settings.Hidden[string], bound time.Duration) probeAnswer {
	start := time.Now()
	ctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	u, err := url.Parse(rawURL)
	if err != nil {
		return probeAnswer{failure: "unreachable", elapsed: time.Since(start)}
	}
	u.User = nil
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return probeAnswer{failure: "unreachable", elapsed: time.Since(start)}
	}
	if !key.IsEmpty() {
		req.Header.Set("Authorization", "Bearer "+key.Reveal())
	}
	resp, err := h.http.Do(req)
	if err != nil {
		f := "unreachable"
		if errors.Is(ctx.Err(), context.DeadlineExceeded) || isTimeout(err) {
			f = "timeout"
		}
		return probeAnswer{failure: f, elapsed: time.Since(start)}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxProbeBody))
	a := probeAnswer{status: resp.StatusCode, elapsed: time.Since(start)}
	var v any
	if json.Unmarshal(body, &v) == nil {
		a.doc, _ = h.clean.value(v).(map[string]any)
	}
	return a
}

func isTimeout(err error) bool {
	var te interface{ Timeout() bool }
	return errors.As(err, &te) && te.Timeout()
}

// joinURL is f"{base.rstrip('/')}{path}".
func joinURL(base, path string) string { return strings.TrimRight(base, "/") + path }

// ms is a latency in milliseconds rounded to digits decimals, as Python's
// round(x * 1000, digits).
func ms(d time.Duration, digits int) *float64 {
	p := math.Pow(10, float64(digits))
	v := math.Round(float64(d)/float64(time.Millisecond)*p) / p
	return &v
}

// ---------------------------------------------------------------- redaction

// redactURL is settings.RedactURL: the only form in which a configured URL
// reaches a response body (userinfo, query and fragment removed; a value
// that does not parse as a URL is settings.URLPlaceholder). Python's
// _redact_url keeps the query and fragment; Go removes them, since either
// can carry a credential.
func redactURL(raw string) string { return settings.RedactURL(raw) }

// clip bounds a text built from sanitised upstream values (a JSON
// rendering of a nested value can be longer than one value): at most
// maxUpstreamText bytes, on a rune boundary.
func clip(s string) string {
	if len(s) <= maxUpstreamText {
		return s
	}
	cut := maxUpstreamText
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func strPtr(s string) *string { return &s }
