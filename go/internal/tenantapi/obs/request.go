package obs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strconv"
	"sync"
	"time"
)

// SummaryLogger is the logger name of the "request complete" line, the same
// as the Python API's (ragstack.observability.middleware) so one grep and
// one parser serve both implementations.
const SummaryLogger = "ragstack.observability.middleware"

// Outcomes of a request, as on the Python summary line.
const (
	OutcomeOK                 = "ok"
	OutcomeServerError        = "server_error"
	OutcomeUnhandled          = "unhandled"
	OutcomeClientDisconnected = "client_disconnected"
)

// NewRequestID returns 16 lowercase hex characters (64 random bits), the
// contract's ^[0-9a-f]{16}$ and Python's uuid4().hex[:16].
func NewRequestID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("obs: crypto/rand failed: " + err.Error())
	}
	return hex.EncodeToString(b[:])
}

var upstreamRE = regexp.MustCompile(`^[A-Za-z0-9._-]{1,64}$`)

// UpstreamID returns an inbound X-Request-ID when it is safe to record, else
// "". It is never used as the request id (Python's _upstream_id).
func UpstreamID(v string) string {
	if upstreamRE.MatchString(v) {
		return v
	}
	return ""
}

// Request is the per-request record. The middleware creates it; the auth
// step sets Tenant and Role; handlers set Collection, Collections, QSHA and
// time their stages. Safe for concurrent use (legs run concurrently).
type Request struct {
	ID         string
	UpstreamID string
	Route      string // "METHOD /raw/path", never the query string

	mu          sync.Mutex
	tenant      string
	role        string
	collection  string
	collections string
	qsha        string
	outcome     string
	stages      map[string]*stage
	order       []string
	intervals   [][2]time.Time
}

type stage struct {
	sum   time.Duration
	count int
}

type ctxKey struct{}

// WithRequest returns ctx carrying rq.
func WithRequest(ctx context.Context, rq *Request) context.Context {
	return context.WithValue(ctx, ctxKey{}, rq)
}

// FromContext returns the request record, or nil outside a request.
func FromContext(ctx context.Context) *Request {
	if ctx == nil {
		return nil
	}
	rq, _ := ctx.Value(ctxKey{}).(*Request)
	return rq
}

// SetPrincipal records who the caller is: tenant and role only, never a
// credential.
func (r *Request) SetPrincipal(tenant, role string) {
	r.mu.Lock()
	r.tenant, r.role = tenant, role
	r.mu.Unlock()
}

// SetCollections records the collection id(s) the request addressed.
func (r *Request) SetCollections(single string, n int) {
	r.mu.Lock()
	r.collection = single
	if n > 0 {
		r.collections = strconv.Itoa(n)
	}
	r.mu.Unlock()
}

// SetQSHA records the query fingerprint (never the query text).
func (r *Request) SetQSHA(q string) {
	r.mu.Lock()
	r.qsha = q
	r.mu.Unlock()
}

// MarkOutcome records an outcome other than the status-derived one
// (unhandled, client_disconnected). The first mark wins.
func (r *Request) MarkOutcome(o string) {
	r.mu.Lock()
	if r.outcome == "" {
		r.outcome = o
	}
	r.mu.Unlock()
}

// Outcome is the marked outcome, or "".
func (r *Request) Outcome() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.outcome
}

// Time starts a stage timer; call the returned func when the stage ends.
func (r *Request) Time(name string) func() {
	start := time.Now()
	return func() { r.Record(name, start, time.Now()) }
}

// Record adds one finished stage interval.
func (r *Request) Record(name string, start, end time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stages == nil {
		r.stages = map[string]*stage{}
	}
	s := r.stages[name]
	if s == nil {
		s = &stage{}
		r.stages[name] = s
		r.order = append(r.order, name)
	}
	s.sum += end.Sub(start)
	s.count++
	r.intervals = append(r.intervals, [2]time.Time{start, end})
}

// selfDuration is wall minus the UNION of the stage intervals (plan 5.1:
// with concurrent legs, the sum of stages would over-subtract).
func (r *Request) selfDuration(wall time.Duration) time.Duration {
	iv := append([][2]time.Time(nil), r.intervals...)
	sort.Slice(iv, func(i, j int) bool { return iv[i][0].Before(iv[j][0]) })
	var covered time.Duration
	var curS, curE time.Time
	for i, x := range iv {
		if i == 0 || x[0].After(curE) {
			if i > 0 {
				covered += curE.Sub(curS)
			}
			curS, curE = x[0], x[1]
			continue
		}
		if x[1].After(curE) {
			curE = x[1]
		}
	}
	if len(iv) > 0 {
		covered += curE.Sub(curS)
	}
	if d := wall - covered; d > 0 {
		return d
	}
	return 0
}

func (r *Request) contextFields() []kv {
	r.mu.Lock()
	defer r.mu.Unlock()
	return []kv{{"rid", r.ID}, {"upstream_rid", r.UpstreamID}, {"tenant", r.tenant}, {"role", r.role}, {"route", r.Route}}
}

func ms(d time.Duration) string { return fmt.Sprintf("%.1f", float64(d)/float64(time.Millisecond)) }

// Summary emits the one "request complete" line: status (or "-" when none
// was written), outcome, wall_ms, inflight, self_ms, coll, colls, qsha and
// <stage>_ms="sum/count", at WARNING for server faults and INFO otherwise,
// as in observability/middleware.py.
func (r *Request) Summary(ctx context.Context, log *slog.Logger, status int, wall time.Duration, inflight int64) {
	outcome := r.Outcome()
	if outcome == "" {
		outcome = OutcomeOK
		if status >= 500 {
			outcome = OutcomeServerError
		}
	}
	st := Missing
	if status != 0 {
		st = strconv.Itoa(status)
	}
	r.mu.Lock()
	attrs := []any{
		slog.String(LoggerKey, SummaryLogger),
		slog.String("status", st),
		slog.String("outcome", outcome),
		slog.String("wall_ms", ms(wall)),
		slog.Int64("inflight", inflight),
		slog.String("self_ms", ms(r.selfDuration(wall))),
	}
	if r.collection != "" {
		attrs = append(attrs, slog.String("coll", r.collection))
	}
	if r.collections != "" {
		attrs = append(attrs, slog.String("colls", r.collections))
	}
	if r.qsha != "" {
		attrs = append(attrs, slog.String("qsha", r.qsha))
	}
	for _, name := range r.order {
		s := r.stages[name]
		attrs = append(attrs, slog.String(name+"_ms", ms(s.sum)+"/"+strconv.Itoa(s.count)))
	}
	r.mu.Unlock()
	level := slog.LevelInfo
	if outcome == OutcomeServerError || outcome == OutcomeUnhandled {
		level = slog.LevelWarn
	}
	log.Log(ctx, level, "request complete", attrs...)
}
