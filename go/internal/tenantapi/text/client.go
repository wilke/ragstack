package text

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ragstack/ragstack/internal/settings"
)

// The client's wire conventions, as elasticsearch-py 8.x sends them.
const (
	// mediaType is the compatibility-mode type the Python client sends as
	// both Content-Type and Accept.
	mediaType = "application/vnd.elasticsearch+json; compatible-with=8"

	// DefaultTimeout is elastic_transport's NodeConfig.request_timeout
	// default (10 s), the bound Python applies when ELASTICSEARCH_TIMEOUT is
	// unset.
	DefaultTimeout = 10 * time.Second

	// defaultMaxRetries and retryStatus are elastic_transport's defaults:
	// up to 3 retries after a connection error (not a timeout:
	// retry_on_timeout=False) or a 429/502/503/504; the last response is
	// then returned. With one node there is no back-off between attempts.
	defaultMaxRetries = 3

	// maxResponseBytes bounds one response body read into memory.
	maxResponseBytes = 256 << 20
)

func retryStatus(code int) bool {
	return code == 429 || code == 502 || code == 503 || code == 504
}

// client talks to one Elasticsearch base URL.
type client struct {
	base       string // scheme://host[:port][/prefix], no trailing slash, no userinfo
	hc         *http.Client
	auth       settings.Hidden[string] // the Authorization header value, or empty
	timeout    time.Duration
	timeoutSet bool
}

// newClient parses rawURL like elastic_transport does (a path becomes the
// path prefix, userinfo becomes basic auth unless an API key is set).
func newClient(rawURL string, apiKey settings.Hidden[string], timeout *float64, rt http.RoundTripper) (*client, error) {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		// Never echo the URL: it may carry userinfo.
		return nil, errors.New("text: an Elasticsearch URL must be http(s)://host[:port]")
	}
	c := &client{timeout: DefaultTimeout}
	if timeout != nil {
		if !(*timeout > 0) {
			return nil, errors.New("text: ELASTICSEARCH_TIMEOUT must be > 0")
		}
		c.timeout = time.Duration(*timeout * float64(time.Second))
		c.timeoutSet = true
	}
	switch {
	case !apiKey.IsEmpty():
		c.auth = settings.NewHidden("ApiKey " + apiKey.Reveal())
	case u.User != nil:
		pw, _ := u.User.Password()
		c.auth = settings.NewHidden("Basic " +
			base64.StdEncoding.EncodeToString([]byte(u.User.Username()+":"+pw)))
	}
	u.User = nil
	u.RawQuery, u.Fragment = "", ""
	c.base = strings.TrimRight(u.String(), "/")
	if rt == nil {
		t := http.DefaultTransport.(*http.Transport).Clone()
		// aiohttp's session does not read proxy variables (trust_env=False);
		// neither do we.
		t.Proxy = nil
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

// do performs c with retries and returns the 2xx body, or an *Error.
// Cancellation of ctx by the caller (not a deadline) returns ctx.Err()
// wrapped, which is not a store failure.
func (cl *client) do(ctx context.Context, c call) ([]byte, error) {
	timeout, set := cl.timeout, cl.timeoutSet
	if c.timeout > 0 {
		timeout, set = c.timeout, c.timeoutSet
	}
	retries := defaultMaxRetries
	if c.noRetries {
		retries = 0
	}
	started := time.Now()
	fail := func(kind Kind, status int, esType string, cause error) *Error {
		return &Error{Op: c.op, Index: c.index, URL: cl.base, Kind: kind, Status: status,
			ESType: esType, Timeout: timeout, TimeoutSet: set,
			Elapsed: time.Since(started), cause: cause}
	}
	for attempt := 0; ; attempt++ {
		status, body, err := cl.once(ctx, c, timeout)
		if err != nil {
			if errors.Is(ctx.Err(), context.Canceled) {
				return nil, fmt.Errorf("text: elasticsearch %s canceled: %w", c.op, ctx.Err())
			}
			if isTimeout(err) {
				return nil, fail(KindTimeout, 0, "", err)
			}
			if attempt < retries {
				continue
			}
			return nil, fail(KindUnreachable, 0, "", err)
		}
		if retryStatus(status) && attempt < retries {
			continue
		}
		if status >= 200 && status < 300 {
			return body, nil
		}
		kind, esType := classifyStatus(status, body)
		return nil, fail(kind, status, esType, nil)
	}
}

// once is one attempt bounded by the per-request timeout.
func (cl *client) once(ctx context.Context, c call, timeout time.Duration) (int, []byte, error) {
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
		return 0, nil, err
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
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return 0, nil, err
	}
	if len(body) > maxResponseBytes {
		return 0, nil, errors.New("response body over the size limit")
	}
	return resp.StatusCode, body, nil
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
