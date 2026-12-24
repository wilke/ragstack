package text

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/ragstack/ragstack/internal/settings"
)

// The client's wire conventions, as elasticsearch-py 8.x sends them, and
// the bounds it applies.
const (
	// mediaType is the compatibility-mode type the Python client sends as
	// both Content-Type and Accept.
	mediaType = "application/vnd.elasticsearch+json; compatible-with=8"

	// DefaultTimeout is elastic_transport's NodeConfig.request_timeout
	// default (10 s), the per-attempt bound Python applies when
	// ELASTICSEARCH_TIMEOUT is unset.
	DefaultTimeout = 10 * time.Second
	// MinTimeout and MaxTimeout clamp a per-attempt timeout
	// (ELASTICSEARCH_TIMEOUT, or a call's own bound): a positive value
	// below 1 ms becomes 1 ms, anything above 1 hour becomes 1 hour, so no
	// setting can overflow a time.Duration or round to zero.
	MinTimeout = time.Millisecond
	MaxTimeout = time.Hour

	// defaultMaxRetries and retryStatus are elastic_transport's defaults:
	// up to 3 retries after a connection error (not a timeout:
	// retry_on_timeout=False) or a 429/502/503/504; the last response is
	// then returned.
	defaultMaxRetries = 3

	// Between attempts the client waits backoffBase·2^(n-1), capped at
	// backoffMax, times a jitter factor in [0.5, 1.5). On a 429 it waits at
	// least the Retry-After the server sent (seconds or an HTTP date),
	// capped at maxRetryAfter. elastic_transport does not wait with one
	// node; a short wait keeps four attempts from landing in one
	// millisecond on a node that is shedding load.
	backoffBase   = 50 * time.Millisecond
	backoffMax    = time.Second
	maxRetryAfter = 2 * time.Second

	// DefaultMaxResponseBytes caps a 2xx body read into memory
	// (Options.MaxResponseBytes overrides it). A larger answer is
	// KindTooLarge and is not retried.
	DefaultMaxResponseBytes = 64 << 20
	// maxErrorBodyBytes caps what is read of a non-2xx body: only its error
	// types are used.
	maxErrorBodyBytes = 64 << 10

	// MaxConnsPerHost and MaxIdleConnsPerHost bound the connections one
	// Pool opens to one Elasticsearch base URL (the API's own concurrency
	// is bounded upstream; these keep a burst from opening hundreds).
	MaxConnsPerHost     = 64
	MaxIdleConnsPerHost = 16
)

func retryStatus(code int) bool {
	return code == 429 || code == 502 || code == 503 || code == 504
}

// errTooLarge marks a 2xx body over the cap.
var errTooLarge = errors.New("response body over the size limit")

// clampTimeout turns ELASTICSEARCH_TIMEOUT seconds into a per-attempt bound:
// non-finite or not > 0 is an error; the rest is clamped to
// [MinTimeout, MaxTimeout].
func clampTimeout(sec float64) (time.Duration, error) {
	if math.IsNaN(sec) || math.IsInf(sec, 0) {
		return 0, errors.New("text: ELASTICSEARCH_TIMEOUT must be a finite number of seconds")
	}
	if !(sec > 0) {
		return 0, errors.New("text: ELASTICSEARCH_TIMEOUT must be > 0")
	}
	if sec >= MaxTimeout.Seconds() {
		return MaxTimeout, nil
	}
	return clampDuration(time.Duration(sec * float64(time.Second))), nil
}

func clampDuration(d time.Duration) time.Duration {
	switch {
	case d < MinTimeout:
		return MinTimeout
	case d > MaxTimeout:
		return MaxTimeout
	}
	return d
}

// client talks to one Elasticsearch base URL.
type client struct {
	base       string // scheme://host[:port][/prefix], no trailing slash, no userinfo
	hc         *http.Client
	auth       settings.Hidden[string] // the Authorization header value, or empty
	timeout    time.Duration
	timeoutSet bool
	total      time.Duration // Options.TotalTimeout
	maxBody    int64
	// Injectable for tests: the wait between attempts, the jitter factor
	// source in [0, 1), and the clock Retry-After dates are read against.
	sleep  func(context.Context, time.Duration) error
	jitter func() float64
	now    func() time.Time
}

// newClient parses rawURL like elastic_transport does (a path becomes the
// path prefix, userinfo becomes basic auth unless an API key is set).
func newClient(rawURL string, o Options) (*client, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		// Never echo the URL: it may carry userinfo.
		return nil, errors.New("text: an Elasticsearch URL must be http(s)://host[:port]")
	}
	c := &client{timeout: DefaultTimeout, total: o.TotalTimeout, maxBody: o.MaxResponseBytes,
		sleep: sleepCtx, jitter: rand.Float64, now: time.Now}
	if c.maxBody <= 0 {
		c.maxBody = DefaultMaxResponseBytes
	}
	if c.total < 0 {
		return nil, errors.New("text: TotalTimeout must be >= 0")
	}
	if o.Timeout != nil {
		if c.timeout, err = clampTimeout(*o.Timeout); err != nil {
			return nil, err
		}
		c.timeoutSet = true
	}
	switch {
	case !o.APIKey.IsEmpty():
		c.auth = settings.NewHidden("ApiKey " + o.APIKey.Reveal())
	case u.User != nil:
		pw, _ := u.User.Password()
		c.auth = settings.NewHidden("Basic " +
			base64.StdEncoding.EncodeToString([]byte(u.User.Username()+":"+pw)))
	}
	u.User = nil
	u.RawQuery, u.ForceQuery, u.Fragment, u.RawFragment = "", false, "", ""
	c.base = strings.TrimRight(u.String(), "/")
	rt := o.Transport
	if rt == nil {
		t := http.DefaultTransport.(*http.Transport).Clone()
		// aiohttp's session does not read proxy variables (trust_env=False);
		// neither do we.
		t.Proxy = nil
		t.MaxConnsPerHost = MaxConnsPerHost
		t.MaxIdleConnsPerHost = MaxIdleConnsPerHost
		rt = t
	}
	c.hc = &http.Client{
		Transport: rt,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return c, nil
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// call describes one request.
type call struct {
	op, index  string
	method     string
	path       string // starts with '/'
	rawQuery   string
	body       []byte
	timeout    time.Duration // 0: the client's
	timeoutSet bool
	noRetries  bool // max_retries=0, as the glossary lookup with its own timeout
}

// reply is one attempt's outcome.
type reply struct {
	status     int
	retryAfter string
	body       []byte
}

// do performs c with retries and returns the 2xx body, or an *Error.
//
// Bounds: each attempt has the per-attempt timeout; all attempts together
// (back-off included) are bounded by the caller's context and by
// Options.TotalTimeout, or, when that is 0 and the context has no deadline,
// by twice the per-attempt timeout. Every attempt sends the same bytes.
// Cancellation of ctx by the caller (not a deadline) returns ctx.Err()
// wrapped, which is not a store failure.
func (cl *client) do(ctx context.Context, c call) ([]byte, error) {
	timeout, set := cl.timeout, cl.timeoutSet
	if c.timeout > 0 {
		timeout, set = clampDuration(c.timeout), c.timeoutSet
	}
	retries := defaultMaxRetries
	if c.noRetries {
		retries = 0
	}
	total := cl.total
	if _, has := ctx.Deadline(); total == 0 && !has {
		total = 2 * timeout
	}
	if total > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, total)
		defer cancel()
	}
	started := time.Now()
	fail := func(kind Kind, status int, esType string, cause error) *Error {
		return &Error{Op: c.op, Index: c.index, URL: cl.base, Kind: kind, Status: status,
			ESType: esType, Timeout: timeout, TimeoutSet: set,
			Elapsed: time.Since(started), cause: cause}
	}
	canceled := func() error {
		return fmt.Errorf("text: elasticsearch %s canceled: %w", c.op, ctx.Err())
	}
	for attempt := 0; ; attempt++ {
		r, err := cl.once(ctx, c, timeout)
		if err != nil {
			if errors.Is(ctx.Err(), context.Canceled) {
				return nil, canceled()
			}
			if errors.Is(err, errTooLarge) {
				return nil, fail(KindTooLarge, r.status, "", err)
			}
			if isTimeout(err) {
				return nil, fail(KindTimeout, 0, "", err)
			}
			if attempt < retries {
				if werr := cl.wait(ctx, attempt+1, reply{}); werr != nil {
					if errors.Is(werr, context.Canceled) {
						return nil, canceled()
					}
					return nil, fail(KindUnreachable, 0, "", err)
				}
				continue
			}
			return nil, fail(KindUnreachable, 0, "", err)
		}
		if retryStatus(r.status) && attempt < retries {
			werr := cl.wait(ctx, attempt+1, r)
			if werr == nil {
				continue
			}
			if errors.Is(werr, context.Canceled) {
				return nil, canceled()
			}
			// No time left to wait: the last answer stands.
		}
		if r.status >= 200 && r.status < 300 {
			return r.body, nil
		}
		kind, esType := classifyStatus(r.status, r.body)
		return nil, fail(kind, r.status, esType, nil)
	}
}

// errNoTimeLeft: the overall bound would expire during the back-off.
var errNoTimeLeft = errors.New("no time left for another attempt")

// wait sleeps before attempt n (1-based retry number). It returns
// errNoTimeLeft without sleeping when the context's deadline comes first,
// or the context's error when it ends during the sleep.
func (cl *client) wait(ctx context.Context, n int, last reply) error {
	d := backoffBase << (n - 1)
	if d > backoffMax || d <= 0 {
		d = backoffMax
	}
	d = time.Duration(float64(d) * (0.5 + cl.jitter()))
	if last.status == http.StatusTooManyRequests {
		if ra, ok := parseRetryAfter(last.retryAfter, cl.now()); ok {
			ra = min(ra, maxRetryAfter)
			d = max(d, ra)
		}
	}
	if dl, ok := ctx.Deadline(); ok && time.Until(dl) <= d {
		return errNoTimeLeft
	}
	if err := cl.sleep(ctx, d); err != nil {
		if errors.Is(err, context.Canceled) {
			return err
		}
		return errNoTimeLeft
	}
	return nil
}

// parseRetryAfter reads a Retry-After header: delta-seconds or an HTTP date
// (RFC 9110 §10.2.3). A negative or past value is 0.
func parseRetryAfter(v string, now time.Time) (time.Duration, bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, false
	}
	if n, err := strconv.ParseInt(v, 10, 64); err == nil {
		if n < 0 {
			return 0, true
		}
		if n > int64(MaxTimeout/time.Second) {
			return MaxTimeout, true
		}
		return time.Duration(n) * time.Second, true
	}
	if t, err := http.ParseTime(v); err == nil {
		return max(t.Sub(now), 0), true
	}
	return 0, false
}

// once is one attempt bounded by the per-attempt timeout. The status is
// read before the body: a non-2xx body is read up to maxErrorBodyBytes, a
// 2xx body up to the client's cap (errTooLarge beyond it, with the status
// set, and without downloading the rest).
func (cl *client) once(ctx context.Context, c call, timeout time.Duration) (reply, error) {
	actx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var rd io.Reader
	if c.body != nil {
		rd = bytes.NewReader(c.body)
	}
	u := cl.base + c.path
	if c.rawQuery != "" {
		u += "?" + c.rawQuery
	}
	req, err := http.NewRequestWithContext(actx, c.method, u, rd)
	if err != nil {
		return reply{}, err
	}
	req.Header.Set("Accept", mediaType)
	if c.body != nil {
		req.Header.Set("Content-Type", mediaType)
	}
	if !cl.auth.IsEmpty() {
		req.Header.Set("Authorization", cl.auth.Reveal())
	}
	resp, err := cl.hc.Do(req)
	if err != nil {
		return reply{}, err
	}
	defer resp.Body.Close()
	r := reply{status: resp.StatusCode, retryAfter: resp.Header.Get("Retry-After")}
	if r.status < 200 || r.status >= 300 {
		// Only the error types are read; a short or broken error body
		// still classifies by its status.
		r.body, _ = io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
		return r, nil
	}
	if resp.ContentLength > cl.maxBody {
		return r, errTooLarge
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, cl.maxBody+1))
	if err != nil {
		return reply{}, err
	}
	if int64(len(body)) > cl.maxBody {
		return r, errTooLarge
	}
	r.body = body
	return r, nil
}

func isTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// classifyStatus maps a non-2xx answer. Only the error TYPES are read from
// the body, never its reason text, except to recognise the max_terms_count
// refusal, which ES reports as a bare illegal_argument_exception.
func classifyStatus(status int, body []byte) (Kind, string) {
	types, termsLimit := errorTypes(body)
	root := ""
	if len(types) > 0 {
		root = types[0]
	}
	switch {
	case status >= 500:
		return KindStore, root
	case status == 404:
		for _, t := range types {
			if t == "index_not_found_exception" {
				return KindIndexNotFound, t
			}
		}
		return KindRejected, root
	case status == 400:
		for _, t := range types {
			if t == "too_many_clauses" || t == "too_many_nested_clauses" {
				return KindTooManyClauses, t
			}
		}
		if termsLimit {
			return KindTooManyClauses, root
		}
		return KindBadRequest, root
	}
	return KindRejected, root
}

// errorTypes walks an ES error body ({"error": {"type", "root_cause",
// "caused_by", "failed_shards": [{"reason": {...}}]}}) and returns every
// "type" it names, the top-level one first, and whether any "reason" names
// index.max_terms_count. Depth is bounded.
func errorTypes(body []byte) ([]string, bool) {
	var doc struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(body, &doc) != nil || len(doc.Error) == 0 {
		return nil, false
	}
	var root any
	if json.Unmarshal(doc.Error, &root) != nil {
		return nil, false
	}
	var types []string
	terms := false
	var walk func(v any, depth int)
	walk = func(v any, depth int) {
		if depth > 16 {
			return
		}
		switch t := v.(type) {
		case map[string]any:
			if s, ok := t["type"].(string); ok {
				types = append(types, s)
			}
			if r, ok := t["reason"].(string); ok && strings.Contains(r, "index.max_terms_count") {
				terms = true
			}
			for _, k := range []string{"root_cause", "caused_by", "failed_shards", "reason"} {
				if c, ok := t[k]; ok {
					walk(c, depth+1)
				}
			}
		case []any:
			for _, e := range t {
				walk(e, depth+1)
			}
		}
	}
	walk(root, 0)
	return types, terms
}
