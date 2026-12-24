package generate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/ragstack/ragstack/internal/settings"
)

// The chat-completions client: python/ragstack/llm.py OpenAILLM, as the
// query route and the rewriters use it.

// DefaultTimeout bounds one chat call: the Python API's shared
// httpx.AsyncClient(timeout=120.0) (api/deps.py:2576). The request
// deadline (REQUEST_DEADLINE_SECONDS) bounds it further.
const DefaultTimeout = 120 * time.Second

// MaxResponseBytes caps a chat answer read from the model service. A
// 100,000-token answer (the template ceiling) is well under it.
const MaxResponseBytes = 8 << 20

// DefaultMaxTokens and the temperature are OpenAILLM.complete's defaults,
// which the rewriters use.
const (
	DefaultMaxTokens = 512
	temperature      = 0.0
)

// Error kinds.
const (
	KindTransport = "transport" // no answer (connect, timeout, cancelled)
	KindStatus    = "status"    // an HTTP status other than 2xx
	KindInvalid   = "invalid"   // an answer that is not the documented shape
	KindEmpty     = "empty"     // an answer without content
)

// Error is a failed chat call. Class names the Python exception whose
// degraded reason it reproduces ("HTTPStatusError", "ReadTimeout",
// "ValueError", ...); Msg never holds a prompt, an answer, a header or a
// key, and a URL in it carries no userinfo, query or fragment.
type Error struct {
	Kind   string
	Class  string
	Msg    string
	Status int // KindStatus only
	cause  error
}

func (e *Error) Error() string {
	if e.Msg == "" {
		return e.Class
	}
	return e.Class + ": " + e.Msg
}

func (e *Error) Unwrap() error { return e.cause }

func asError(err error) (*Error, bool) {
	var e *Error
	if errors.As(err, &e) {
		return e, true
	}
	return nil, false
}

// Message is one chat message.
type Message struct {
	Role    string
	Content string
}

// ChatResult is llm.ChatResult, the fields the API reads.
type ChatResult struct {
	Content      string
	FinishReason string
}

// ClientConfig is how a Client reaches its model service.
type ClientConfig struct {
	BaseURL string
	Model   string
	// APIKey is sent as "Authorization: Bearer" when set. The caller decides
	// which endpoint may receive it (see Generators).
	APIKey settings.Hidden[string]
	// ExtraBody is merged into every chat body after the fixed fields (a
	// registered model's params). CheckParams must have accepted it.
	ExtraBody map[string]any
	// Timeout bounds one call; 0 = DefaultTimeout.
	Timeout time.Duration
	// Transport carries the requests; nil = the package's shared, bounded
	// transport. Redirects are never followed (httpx's default).
	Transport http.RoundTripper
}

// Client is OpenAILLM: POST {base}/v1/chat/completions.
type Client struct {
	base    string
	model   string
	key     settings.Hidden[string]
	extra   map[string]any
	timeout time.Duration
	client  *http.Client
}

// Format prints the client without its key or its URL's userinfo.
func (c *Client) Format(f fmt.State, _ rune) {
	fmt.Fprintf(f, "generate.Client{base:%s model:%q key_set:%v}", redactURL(c.base), c.model, !c.key.IsEmpty())
}

// Connection bounds of the shared transport (the pattern of tenantapi/rerank
// and tenantapi/embed): building a client per request opens no pool.
const (
	sharedMaxIdleConns        = 64
	sharedMaxIdleConnsPerHost = 16
	sharedMaxConnsPerHost     = 64
	sharedIdleConnTimeout     = 60 * time.Second
)

var sharedTransport = func() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	d := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	t.DialContext = d.DialContext
	t.MaxIdleConns = sharedMaxIdleConns
	t.MaxIdleConnsPerHost = sharedMaxIdleConnsPerHost
	t.MaxConnsPerHost = sharedMaxConnsPerHost
	t.IdleConnTimeout = sharedIdleConnTimeout
	return t
}()

// NewClient builds a client. The base URL must be an absolute http(s) URL
// without userinfo, query or fragment (a path prefix is allowed).
func NewClient(c ClientConfig) (*Client, error) {
	if p := baseURLProblem(c.BaseURL); p != "" {
		return nil, fmt.Errorf("the LLM endpoint URL %s", p)
	}
	tr := c.Transport
	if tr == nil {
		tr = sharedTransport
	}
	tmo := c.Timeout
	if tmo <= 0 {
		tmo = DefaultTimeout
	}
	extra := map[string]any{}
	for k, v := range c.ExtraBody {
		extra[k] = v
	}
	return &Client{
		base:    strings.TrimRight(c.BaseURL, "/"),
		model:   c.Model,
		key:     c.APIKey,
		extra:   extra,
		timeout: tmo,
		client: &http.Client{
			Transport:     tr,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// Model is the model the client asks for (OpenAILLM.model).
func (c *Client) Model() string { return c.model }

func baseURLProblem(raw string) string {
	if p := settings.BaseURLProblem(raw); p != "" {
		return p
	}
	u, err := url.Parse(raw)
	switch {
	case err != nil:
		return "is not a URL"
	case u.Scheme != "http" && u.Scheme != "https":
		return "is not http(s)"
	case u.Host == "":
		return "has no host"
	case u.User != nil:
		return "carries userinfo"
	}
	return ""
}

// body is the chat request, in Python's key order: model, messages,
// max_tokens, temperature, then the extra fields (a key of the extra body
// that is one of the four replaces the value in place, as dict unpacking
// does).
func (c *Client) body(messages []Message, maxTokens int) ([]byte, error) {
	msgs := []byte{'['}
	for i, m := range messages {
		if i > 0 {
			msgs = append(msgs, ',')
		}
		b, err := encodeOrdered([]orderedField{{"role", m.Role}, {"content", m.Content}})
		if err != nil {
			return nil, err
		}
		msgs = append(msgs, b...)
	}
	msgs = append(msgs, ']')
	fields := []orderedField{{"model", c.model}, {"messages", json.RawMessage(msgs)},
		{"max_tokens", maxTokens}, {"temperature", float64(temperature)}}
	keys := make([]string, 0, len(c.extra))
	for k := range c.extra {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		replaced := false
		for i := range fields {
			if fields[i].key == k {
				fields[i].val = c.extra[k]
				replaced = true
			}
		}
		if !replaced {
			fields = append(fields, orderedField{k, c.extra[k]})
		}
	}
	return encodeOrdered(fields)
}

// CompleteResult is OpenAILLM.complete_result: the answer and its finish
// reason; an empty content is returned, not an error.
func (c *Client) CompleteResult(ctx context.Context, messages []Message, maxTokens int) (ChatResult, error) {
	body, err := c.body(messages, maxTokens)
	if err != nil {
		return ChatResult{}, &Error{Kind: KindInvalid, Class: "ValueError", Msg: "the chat request is not encodable as JSON", cause: err}
	}
	target := c.base + "/v1/chat/completions"
	cctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return ChatResult{}, &Error{Kind: KindTransport, Class: "InvalidURL", Msg: "the LLM endpoint URL is invalid"}
	}
	req.Header.Set("Content-Type", "application/json")
	if !c.key.IsEmpty() {
		req.Header.Set("Authorization", "Bearer "+c.key.Reveal())
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return ChatResult{}, transportError(ctx, cctx, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes+1))
	if err != nil {
		return ChatResult{}, transportError(ctx, cctx, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return ChatResult{}, statusError(resp, redactURL(target))
	}
	if len(data) > MaxResponseBytes {
		return ChatResult{}, &Error{Kind: KindInvalid, Class: "ValueError",
			Msg: fmt.Sprintf("LLM response is larger than %d bytes", MaxResponseBytes)}
	}
	return parseChat(data)
}

// CompleteDetailed is OpenAILLM.complete_detailed: an empty content is an
// error naming the finish reason.
func (c *Client) CompleteDetailed(ctx context.Context, messages []Message, maxTokens int) (string, string, error) {
	res, err := c.CompleteResult(ctx, messages, maxTokens)
	if err != nil {
		return "", "", err
	}
	if res.Content == "" {
		fr := res.FinishReason
		if fr == "" {
			fr = "unset"
		}
		return "", "", &Error{Kind: KindEmpty, Class: "ValueError",
			Msg: "LLM returned an empty answer (finish_reason=" + fr + ")"}
	}
	return res.Content, res.FinishReason, nil
}

// CompleteText is OpenAILLM.complete_text: one user message, the default
// token ceiling.
func (c *Client) CompleteText(ctx context.Context, prompt string) (string, error) {
	text, _, err := c.CompleteDetailed(ctx, []Message{{Role: "user", Content: prompt}}, DefaultMaxTokens)
	return text, err
}

// parseChat is complete_result's reading of the answer.
func parseChat(data []byte) (ChatResult, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil || dec.More() {
		return ChatResult{}, jsonDecodeError(data)
	}
	if _, err := dec.Token(); err != io.EOF {
		return ChatResult{}, jsonDecodeError(data)
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return ChatResult{}, &Error{Kind: KindInvalid, Class: "ValueError", Msg: "LLM response is not a JSON object"}
	}
	first, err := firstChoice(obj["choices"])
	if err != nil {
		return ChatResult{}, err
	}
	fr := ""
	if r := first["finish_reason"]; pyTruthy(r) {
		fr = pyStr(r)
	}
	content := ""
	if m, ok := first["message"].(map[string]any); ok {
		if s, ok := m["content"].(string); ok {
			content = s
		}
	}
	return ChatResult{Content: content, FinishReason: fr}, nil
}

// firstChoice is `choices = data.get("choices") or []` then the checks on
// choices[0], with the exceptions Python raises for other shapes.
func firstChoice(raw any) (map[string]any, error) {
	noChoices := &Error{Kind: KindInvalid, Class: "ValueError", Msg: "LLM response contained no choices"}
	if !pyTruthy(raw) {
		return nil, noChoices
	}
	switch t := raw.(type) {
	case []any:
		if m, ok := t[0].(map[string]any); ok {
			return m, nil
		}
		return nil, noChoices
	case string:
		return nil, noChoices // choices[0] is a one-character str
	case map[string]any:
		// choices[0] on a dict looks up the integer key 0, which a JSON
		// object cannot have.
		return nil, &Error{Kind: KindInvalid, Class: "KeyError", Msg: "0"}
	case bool:
		return nil, &Error{Kind: KindInvalid, Class: "TypeError", Msg: "'bool' object is not subscriptable"}
	case json.Number:
		kind := "int"
		if strings.ContainsAny(t.String(), ".eE") {
			kind = "float"
		}
		return nil, &Error{Kind: KindInvalid, Class: "TypeError", Msg: "'" + kind + "' object is not subscriptable"}
	}
	return nil, noChoices
}

// pyTruthy is bool(x) for a decoded JSON value.
func pyTruthy(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case string:
		return t != ""
	case json.Number:
		f, err := strconv.ParseFloat(t.String(), 64)
		return err != nil || f != 0
	case []any:
		return len(t) > 0
	case map[string]any:
		return len(t) > 0
	}
	return true
}

// pyStr is str(x) for the scalar JSON values a finish reason can be.
func pyStr(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case bool:
		if t {
			return "True"
		}
		return "False"
	case json.Number:
		s, err := pyNumber(t.String())
		if err != nil {
			return t.String()
		}
		return s
	}
	b, err := appendPyValue(nil, v)
	if err != nil {
		return "?"
	}
	return string(b)
}

// jsonDecodeError is the JSONDecodeError Python raises for an answer that
// is not JSON. Its message is reproduced for the common case (the first
// value cannot start where it does); otherwise it is generic.
func jsonDecodeError(data []byte) error {
	pos := 0
	for pos < len(data) && (data[pos] == ' ' || data[pos] == '\t' || data[pos] == '\n' || data[pos] == '\r') {
		pos++
	}
	msg := "the answer is not valid JSON"
	if pos == len(data) || !bytes.ContainsAny(data[pos:pos+1], `{["-0123456789tfnNI`) ||
		(data[pos] == 'n' && !bytes.HasPrefix(data[pos:], []byte("null"))) ||
		(data[pos] == 't' && !bytes.HasPrefix(data[pos:], []byte("true"))) ||
		(data[pos] == 'f' && !bytes.HasPrefix(data[pos:], []byte("false"))) {
		line, col := 1, 1
		for _, b := range data[:pos] {
			if b == '\n' {
				line, col = line+1, 1
			} else {
				col++
			}
		}
		msg = fmt.Sprintf("Expecting value: line %d column %d (char %d)", line, col, runeLen(string(data[:pos])))
	}
	return &Error{Kind: KindInvalid, Class: "JSONDecodeError", Msg: msg}
}

// statusError is httpx.HTTPStatusError's first line:
// "<kind> '<code> <phrase>' for url '<url>'".
func statusError(resp *http.Response, target string) error {
	kind := "Error"
	switch c := resp.StatusCode; {
	case c >= 100 && c < 200:
		kind = "Informational response"
	case c >= 300 && c < 400:
		kind = "Redirect response"
	case c >= 400 && c < 500:
		kind = "Client error"
	case c >= 500 && c < 600:
		kind = "Server error"
	}
	phrase := strings.TrimSpace(strings.TrimPrefix(resp.Status, strconv.Itoa(resp.StatusCode)))
	if phrase == "" {
		phrase = http.StatusText(resp.StatusCode)
	}
	phrase = stripControl(pyPrefix(phrase, 80))
	return &Error{Kind: KindStatus, Class: "HTTPStatusError", Status: resp.StatusCode,
		Msg: fmt.Sprintf("%s '%d %s' for url '%s'", kind, resp.StatusCode, phrase, target)}
}

// transportError classifies a failed exchange without quoting Go's error
// text (which carries the URL and addresses).
func transportError(parent, call context.Context, err error) error {
	var ne net.Error
	switch {
	case parent.Err() != nil:
		class := "CancelledError"
		if errors.Is(parent.Err(), context.DeadlineExceeded) {
			class = "TimeoutError"
		}
		return &Error{Kind: KindTransport, Class: class, cause: parent.Err()}
	case call.Err() != nil, errors.As(err, &ne) && ne.Timeout():
		return &Error{Kind: KindTransport, Class: "ReadTimeout", cause: err}
	case strings.Contains(err.Error(), "connection refused"), strings.Contains(err.Error(), "no such host"),
		strings.Contains(err.Error(), "dial tcp"):
		return &Error{Kind: KindTransport, Class: "ConnectError", Msg: "All connection attempts failed", cause: err}
	}
	return &Error{Kind: KindTransport, Class: "TransportError", Msg: "the LLM connection failed", cause: err}
}

// redactURL removes userinfo, query and fragment for messages and logs.
func redactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return "<unparseable url>"
	}
	u.User = nil
	u.RawQuery = ""
	u.Fragment = ""
	return u.String()
}
