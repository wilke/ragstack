package compare

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

// Config is one comparison run. Side A is the Python API (the baseline whose
// self-consistency is measured), side B the Go API.
type Config struct {
	PythonURL, GoURL string
	Keys             *Keys
	AdminPrincipal   string // key name used for GET /v1/config on the Go side
	Concurrency      int    // requests in flight; each request's calls stay sequential
	Repeat           int    // >= 1; 2 gives the Python-versus-Python pass
	Epsilons         Epsilons
	SkipGeneration   bool
	MaxTopK          int     // ceiling for the cutoff re-request
	MaxUnstable      float64 // fraction of requests
	Timeout          time.Duration
	Client           *http.Client // nil: one built from Timeout
}

// Record is one line of results.jsonl. No key material, only fingerprints.
type Record struct {
	ID              string    `json:"id"`
	Op              string    `json:"op"`
	Principal       string    `json:"principal"`
	KeyFingerprint  string    `json:"key_fingerprint"`
	Verdict         Verdict   `json:"verdict"`
	FirstDiffRank   *int      `json:"first_diff_rank,omitempty"`
	Detail          string    `json:"detail,omitempty"`
	ReorderedGroups int       `json:"reordered_groups,omitempty"`
	ExtendedTopK    int       `json:"extended_top_k,omitempty"`
	PythonStatus    []int     `json:"python_status"`
	GoStatus        []int     `json:"go_status"`
	PythonLatencyMS []float64 `json:"python_latency_ms"`
	GoLatencyMS     []float64 `json:"go_latency_ms"`
	PythonIDs       []string  `json:"python_ids,omitempty"`
	GoIDs           []string  `json:"go_ids,omitempty"`
}

// Summary is the run's totals.
type Summary struct {
	Requests             int             `json:"requests"`
	Counts               map[Verdict]int `json:"counts"`
	UnstableFraction     float64         `json:"unstable_fraction"`
	MaxUnstable          float64         `json:"max_unstable"`
	Pass                 bool            `json:"pass"`
	CollectionsServed    []string        `json:"collections_served"`
	CollectionsUncovered []string        `json:"collections_uncovered"`
	// GateEligible: at least GateMinRequests requests and every served
	// collection covered (section 6.3's switch gate). Informational: the
	// exit status follows Pass.
	GateEligible bool `json:"gate_eligible"`
}

// GateMinRequests is the size of a switch-gate run.
const GateMinRequests = 2000

// ErrPrecondition marks a refusal before any request ran.
var ErrPrecondition = errors.New("precondition failed")

type side struct {
	name, base string
}

// Runner executes a Config.
type Runner struct {
	cfg     Config
	client  *http.Client
	py, go_ side
}

// NewRunner validates the configuration.
func NewRunner(cfg Config) (*Runner, error) {
	if cfg.PythonURL == "" || cfg.GoURL == "" {
		return nil, fmt.Errorf("both --python-url and --go-url are required")
	}
	if cfg.Keys == nil {
		return nil, fmt.Errorf("a key file is required")
	}
	if cfg.Concurrency < 1 {
		cfg.Concurrency = 1
	}
	if cfg.Repeat < 1 {
		cfg.Repeat = 1
	}
	if cfg.Epsilons == (Epsilons{}) {
		cfg.Epsilons = DefaultEpsilons
	}
	if cfg.MaxTopK <= 0 {
		cfg.MaxTopK = wire.DefaultMaxTopK
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 120 * time.Second
	}
	c := cfg.Client
	if c == nil {
		c = &http.Client{Timeout: cfg.Timeout}
	}
	return &Runner{cfg: cfg, client: c,
		py:  side{"python", strings.TrimRight(cfg.PythonURL, "/")},
		go_: side{"go", strings.TrimRight(cfg.GoURL, "/")}}, nil
}

func (r *Runner) principal(q Request) (string, string, error) {
	name := q.Principal
	if name == "" {
		only, ok := r.cfg.Keys.Only()
		if !ok {
			return "", "", fmt.Errorf("request %s names no principal and the key file holds several", q.ID)
		}
		name = only
	}
	key, ok := r.cfg.Keys.Get(name)
	if !ok {
		return "", "", fmt.Errorf("request %s: principal %q is not in the key file", q.ID, name)
	}
	return name, key, nil
}

func (r *Runner) do(ctx context.Context, s side, method, path string, body []byte, key string) (int, []byte, time.Duration, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, s.base+path, rd)
	if err != nil {
		return 0, nil, 0, err
	}
	req.Header.Set("X-API-Key", key)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	start := time.Now()
	resp, err := r.client.Do(req)
	if err != nil {
		return 0, nil, time.Since(start), err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	lat := time.Since(start)
	if err != nil {
		return resp.StatusCode, nil, lat, err
	}
	return resp.StatusCode, b, lat, nil
}

func (r *Runner) call(ctx context.Context, s side, q Request, key string, topK int) Response {
	method, path, body, err := q.HTTP(r.cfg.SkipGeneration, topK)
	if err != nil {
		return Response{Err: err}
	}
	status, b, lat, err := r.do(ctx, s, method, path, body, key)
	if err != nil {
		return Response{Status: status, Latency: lat, Err: fmt.Errorf("%s: %w", s.name, err)}
	}
	resp := DecodeResponse(q.Op, status, b)
	resp.Latency = lat
	return resp
}

// Preflight is what the precondition check learned.
type Preflight struct {
	Defaults    map[string]string // principal -> default collection
	Collections []string          // union of the collections any principal can read
}

// Preflight checks section 6.3's preconditions and refuses on any failure:
// both servers report the same collection list (and default) for every
// principal the query set uses; the Go side's /v1/config shows
// tenant_max_concurrency 0 and, if it reports query_partial_legs, false.
func (r *Runner) Preflight(ctx context.Context, principals []string) (*Preflight, error) {
	pf := &Preflight{Defaults: map[string]string{}}
	union := map[string]bool{}
	for _, p := range principals {
		key, ok := r.cfg.Keys.Get(p)
		if !ok {
			return nil, fmt.Errorf("%w: principal %q is not in the key file", ErrPrecondition, p)
		}
		var got [2]wire.CollectionsResponse
		for i, s := range []side{r.py, r.go_} {
			status, b, _, err := r.do(ctx, s, "GET", "/v1/collections", nil, key)
			if err != nil {
				return nil, fmt.Errorf("%w: %s GET /v1/collections as %s: %v", ErrPrecondition, s.name, p, err)
			}
			if status != 200 {
				return nil, fmt.Errorf("%w: %s GET /v1/collections as %s: status %d", ErrPrecondition, s.name, p, status)
			}
			if err := json.Unmarshal(b, &got[i]); err != nil {
				return nil, fmt.Errorf("%w: %s GET /v1/collections as %s: %v", ErrPrecondition, s.name, p, err)
			}
		}
		ids := [2][]string{}
		for i := range got {
			for _, c := range got[i].Collections {
				ids[i] = append(ids[i], c.ID)
			}
		}
		if !reflect.DeepEqual(ids[0], ids[1]) || got[0].Default != got[1].Default {
			return nil, fmt.Errorf("%w: collection lists differ for %s: python %v (default %q), go %v (default %q)",
				ErrPrecondition, p, ids[0], got[0].Default, ids[1], got[1].Default)
		}
		pf.Defaults[p] = got[0].Default
		for _, id := range ids[0] {
			union[id] = true
		}
	}
	for c := range union {
		pf.Collections = append(pf.Collections, c)
	}
	sort.Strings(pf.Collections)

	admin := r.cfg.AdminPrincipal
	key, ok := r.cfg.Keys.Get(admin)
	if !ok {
		return nil, fmt.Errorf("%w: admin principal %q (for GET /v1/config) is not in the key file", ErrPrecondition, admin)
	}
	status, b, _, err := r.do(ctx, r.go_, "GET", "/v1/config", nil, key)
	if err != nil || status != 200 {
		return nil, fmt.Errorf("%w: go GET /v1/config as %s: status %d %v", ErrPrecondition, admin, status, err)
	}
	var cfg map[string]any
	if err := json.Unmarshal(b, &cfg); err != nil {
		return nil, fmt.Errorf("%w: go GET /v1/config: %v", ErrPrecondition, err)
	}
	if v, ok := cfg["tenant_max_concurrency"].(float64); !ok || v != 0 {
		return nil, fmt.Errorf("%w: go must run with TENANT_MAX_CONCURRENCY=0 (config reports %v)", ErrPrecondition, cfg["tenant_max_concurrency"])
	}
	if v, present := cfg["query_partial_legs"]; present && v != false {
		return nil, fmt.Errorf("%w: go must run with QUERY_PARTIAL_LEGS=false (config reports %v)", ErrPrecondition, v)
	}
	return pf, nil
}

// Evaluate runs one request through every repeat and classifies it.
func (r *Runner) Evaluate(ctx context.Context, q Request) Record {
	name, key, err := r.principal(q)
	rec := Record{ID: q.ID, Op: q.Op, Principal: name,
		PythonStatus: []int{}, GoStatus: []int{}, PythonLatencyMS: []float64{}, GoLatencyMS: []float64{}}
	if err != nil {
		rec.Verdict, rec.Detail = VerdictError, err.Error()
		return rec
	}
	rec.KeyFingerprint = Fingerprint(key)
	cutoff := q.TopK()

	// Python then Go, then Go then Python on the repeat, sequentially.
	py := make([]Response, r.cfg.Repeat)
	gr := make([]Response, r.cfg.Repeat)
	for i := 0; i < r.cfg.Repeat; i++ {
		if i%2 == 0 {
			py[i] = r.call(ctx, r.py, q, key, 0)
			gr[i] = r.call(ctx, r.go_, q, key, 0)
		} else {
			gr[i] = r.call(ctx, r.go_, q, key, 0)
			py[i] = r.call(ctx, r.py, q, key, 0)
		}
		rec.PythonStatus = append(rec.PythonStatus, py[i].Status)
		rec.GoStatus = append(rec.GoStatus, gr[i].Status)
		rec.PythonLatencyMS = append(rec.PythonLatencyMS, ms(py[i].Latency))
		rec.GoLatencyMS = append(rec.GoLatencyMS, ms(gr[i].Latency))
	}
	for i := range py {
		if py[i].Err != nil || gr[i].Err != nil {
			res := CompareResponses(py[i], gr[i], r.cfg.Epsilons, cutoff)
			rec.Verdict, rec.Detail = VerdictError, res.Detail
			return rec
		}
	}

	// Self-consistency (rule 5): Python against itself. A disagreement that
	// is only the final cut tie group is not instability; the A/B pass
	// resolves it with the cutoff re-request.
	for i := 1; i < len(py); i++ {
		res := CompareResponses(py[0], py[i], r.cfg.Epsilons, cutoff)
		switch {
		case res.Verdict == VerdictError:
			rec.Verdict, rec.Detail = VerdictError, "python repeat "+fmt.Sprint(i)+": "+res.Detail
			return rec
		case res.Verdict == VerdictMismatch:
			rec.Verdict = VerdictUnstable
			rec.Detail = fmt.Sprintf("python disagrees with itself on repeat %d: %s", i, res.Detail)
			setRank(&rec, res.FirstDiff)
			rec.PythonIDs, rec.GoIDs = IDs(py[0].Items), IDs(py[i].Items)
			return rec
		}
	}

	worst := ListResult{Verdict: VerdictEqual, FirstDiff: -1}
	var worstA, worstB []Item
	for i := range py {
		res := CompareResponses(py[i], gr[i], r.cfg.Epsilons, cutoff)
		if res.NeedsCutoff {
			ext := min(cutoff+max(cutoff, 10), r.cfg.MaxTopK)
			rec.ExtendedTopK = ext
			if ext <= cutoff {
				res = ResolveCutoff(py[i].Items, gr[i].Items, nil, nil, res.CutStart, cutoff, ext, 0)
			} else {
				ea := r.call(ctx, r.py, q, key, ext)
				eb := r.call(ctx, r.go_, q, key, ext)
				if pre := CompareResponses(ea, eb, r.cfg.Epsilons, ext); pre.Verdict == VerdictError ||
					ea.Status != 200 || eb.Status != 200 {
					res = ListResult{Verdict: VerdictError, FirstDiff: -1,
						Detail: fmt.Sprintf("cutoff re-request at top_k=%d: status %d vs %d %s", ext, ea.Status, eb.Status, pre.Detail)}
				} else {
					res = ResolveCutoff(py[i].Items, gr[i].Items, ea.Items, eb.Items, res.CutStart, cutoff, ext,
						r.cfg.Epsilons.For(ea, eb))
				}
			}
		}
		if res.ReorderedGroups > rec.ReorderedGroups {
			rec.ReorderedGroups = res.ReorderedGroups
		}
		if severity(res.Verdict) > severity(worst.Verdict) {
			worst, worstA, worstB = res, py[i].Items, gr[i].Items
		}
	}
	rec.Verdict, rec.Detail = worst.Verdict, worst.Detail
	setRank(&rec, worst.FirstDiff)
	if worst.Verdict == VerdictMismatch {
		rec.PythonIDs, rec.GoIDs = IDs(worstA), IDs(worstB)
		if rec.PythonIDs == nil {
			rec.PythonIDs = []string{}
		}
		if rec.GoIDs == nil {
			rec.GoIDs = []string{}
		}
	}
	return rec
}

func setRank(rec *Record, r int) {
	if r >= 0 {
		rec.FirstDiffRank = &r
	}
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

// Run evaluates every request with cfg.Concurrency workers and returns the
// records in input order.
func (r *Runner) Run(ctx context.Context, reqs []Request) []Record {
	out := make([]Record, len(reqs))
	idx := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < r.cfg.Concurrency; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range idx {
				out[i] = r.Evaluate(ctx, reqs[i])
			}
		}()
	}
	for i := range reqs {
		idx <- i
	}
	close(idx)
	wg.Wait()
	return out
}

// Summarize applies the exit rule: pass only when mismatch == 0, error == 0
// and the unstable fraction is under MaxUnstable.
func (r *Runner) Summarize(reqs []Request, recs []Record, pf *Preflight) Summary {
	s := Summary{Requests: len(recs), Counts: map[Verdict]int{}, MaxUnstable: r.cfg.MaxUnstable}
	for _, v := range []Verdict{VerdictEqual, VerdictTieReordered, VerdictTieAtCutoff,
		VerdictUnstable, VerdictMismatch, VerdictError} {
		s.Counts[v] = 0
	}
	for _, rec := range recs {
		s.Counts[rec.Verdict]++
	}
	if len(recs) > 0 {
		s.UnstableFraction = float64(s.Counts[VerdictUnstable]) / float64(len(recs))
	}
	unstableOK := s.Counts[VerdictUnstable] == 0 || s.UnstableFraction < r.cfg.MaxUnstable
	s.Pass = len(recs) > 0 && s.Counts[VerdictMismatch] == 0 && s.Counts[VerdictError] == 0 && unstableOK

	covered := map[string]bool{}
	for _, q := range reqs {
		cs := q.Collections()
		if len(cs) == 0 && pf != nil {
			name := q.Principal
			if name == "" {
				name, _ = r.cfg.Keys.Only()
			}
			cs = []string{pf.Defaults[name]}
		}
		for _, c := range cs {
			covered[c] = true
		}
	}
	s.CollectionsServed = []string{}
	s.CollectionsUncovered = []string{}
	if pf != nil {
		s.CollectionsServed = pf.Collections
		for _, c := range pf.Collections {
			if !covered[c] {
				s.CollectionsUncovered = append(s.CollectionsUncovered, c)
			}
		}
	}
	s.GateEligible = s.Pass && len(recs) >= GateMinRequests && len(s.CollectionsUncovered) == 0
	return s
}

// Principals lists the distinct principals a query set uses.
func Principals(reqs []Request, keys *Keys) []string {
	seen := map[string]bool{}
	var out []string
	for _, q := range reqs {
		p := q.Principal
		if p == "" {
			p, _ = keys.Only()
		}
		if p != "" && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	sort.Strings(out)
	return out
}

// WriteRecords writes results.jsonl.
func WriteRecords(w io.Writer, recs []Record) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	for _, rec := range recs {
		if err := enc.Encode(rec); err != nil {
			return err
		}
	}
	return nil
}

// FormatSummary is the short human summary printed on stdout.
func FormatSummary(s Summary) string {
	var b strings.Builder
	fmt.Fprintf(&b, "requests %d: equal %d, tie_reordered %d, tie_at_cutoff %d, unstable_baseline %d (%.2f%%, max %.2f%%), mismatch %d, error %d\n",
		s.Requests, s.Counts[VerdictEqual], s.Counts[VerdictTieReordered], s.Counts[VerdictTieAtCutoff],
		s.Counts[VerdictUnstable], 100*s.UnstableFraction, 100*s.MaxUnstable,
		s.Counts[VerdictMismatch], s.Counts[VerdictError])
	if len(s.CollectionsUncovered) > 0 {
		fmt.Fprintf(&b, "collections not covered: %s\n", strings.Join(s.CollectionsUncovered, ", "))
	}
	verdict := "FAIL"
	if s.Pass {
		verdict = "PASS"
	}
	gate := "no"
	if s.GateEligible {
		gate = "yes"
	}
	fmt.Fprintf(&b, "result: %s (switch-gate eligible: %s; needs >= %d requests and every collection covered)\n",
		verdict, gate, GateMinRequests)
	return b.String()
}
