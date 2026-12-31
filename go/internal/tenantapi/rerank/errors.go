package rerank

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// pyClass is implemented by the errors whose degraded reason names a Python
// exception class, so a Go reason reads like Python's
// ("RerankerHTTPError: reranker answered HTTP 500").
type pyClass interface{ pyClass() string }

// HTTPError is scorers.RerankerHTTPError: a vLLM / router reranker answered
// with a status other than 200. The message is the status code only: the
// router's error type and request id are upstream text, kept on the value
// for the code that inspects them but never put into the message, which
// reaches callers (a degraded reason, a 503 detail) and logs.
type HTTPError struct {
	Status     int
	ErrorType  string // the router's {"error": {"type": ...}}, "" when absent
	RequestID  string // X-Model-Router-Request-Id
	RetryAfter *int   // whole seconds, nil when absent or unparseable
}

func (e *HTTPError) Error() string { return fmt.Sprintf("reranker answered HTTP %d", e.Status) }

func (e *HTTPError) pyClass() string { return "RerankerHTTPError" }

// ConfigError reports whether the status says the deployment is
// misconfigured (scorers.VLLM_RERANK_CONFIG_ERROR_STATUSES: 400, 401, 403,
// 404, 413, 422). Such an answer is logged at ERROR as a configuration
// error; the chain still falls back to the sidecar, as Python does
// (scorers.py:253-263: membership only sets the log level).
func (e *HTTPError) ConfigError() bool {
	switch e.Status {
	case 400, 401, 403, 404, 413, 422:
		return true
	}
	return false
}

// StatusError is httpx.HTTPStatusError as the crossencoder sidecar client
// raises it (raise_for_status): its message is httpx's first line without
// the URL and with Go's own text for the status ("Server error '500
// Internal Server Error'"); the status line the sidecar sent is not read.
type StatusError struct {
	Status int
}

func (e *StatusError) Error() string {
	kind := "Error"
	switch {
	case e.Status >= 100 && e.Status < 200:
		kind = "Informational response"
	case e.Status >= 300 && e.Status < 400:
		kind = "Redirect response"
	case e.Status >= 400 && e.Status < 500:
		kind = "Client error"
	case e.Status >= 500 && e.Status < 600:
		kind = "Server error"
	}
	line := strconv.Itoa(e.Status)
	if t := http.StatusText(e.Status); t != "" {
		line += " " + t
	}
	return fmt.Sprintf("%s '%s'", kind, line)
}

func (e *StatusError) pyClass() string { return "HTTPStatusError" }

// InvalidResponseError is a reranker answer that is not the documented
// shape (Python's ValueError / KeyError in the scorers). _maybe_rerank logs
// it at ERROR as a contract bug and degrades to the fused order.
type InvalidResponseError struct {
	Class string // "ValueError" | "KeyError"
	Msg   string
}

func (e *InvalidResponseError) Error() string { return e.Msg }
func (e *InvalidResponseError) pyClass() string {
	if e.Class == "" {
		return "ValueError"
	}
	return e.Class
}

func invalid(format string, a ...any) error {
	return &InvalidResponseError{Class: "ValueError", Msg: fmt.Sprintf(format, a...)}
}

func missingKey(k string) error { return &InvalidResponseError{Class: "KeyError", Msg: "'" + k + "'"} }

// TransportError: no answer. Class follows httpx's exception names
// (ConnectError, ReadTimeout, ...) or asyncio's TimeoutError for the whole-
// call bound; the message never quotes Go's error, which carries the URL.
type TransportError struct {
	Class string
	Msg   string
	cause error
}

func (e *TransportError) Error() string   { return e.Msg }
func (e *TransportError) Unwrap() error   { return e.cause }
func (e *TransportError) pyClass() string { return e.Class }

// ArgumentError is a caller bug refused before any call (a bad top_k, a bad
// truncation value): never counted as a reranker failure.
type ArgumentError struct{ Msg string }

func (e *ArgumentError) Error() string   { return e.Msg }
func (e *ArgumentError) pyClass() string { return "ValueError" }

// UnavailableError is scorers.RerankUnavailable: a rerank_required request
// the first-choice reranker could not rank. RequestID (the router's) is not
// part of the message, which is the 503's detail. The API answers 503 with reason
// rerank_unavailable (api/main.py:119-131); nothing is served from the
// fused order.
type UnavailableError struct {
	Reranker  string
	Reason    string
	RequestID string
	Waited    float64 // seconds slept through 429/503
	cause     error
}

func (e *UnavailableError) Error() string {
	msg := fmt.Sprintf("reranker %s unavailable: %s", e.Reranker, e.Reason)
	if e.Waited != 0 {
		msg += fmt.Sprintf("; waited %ss through 429/503", pyG(e.Waited))
	}
	return msg
}

func (e *UnavailableError) Unwrap() error   { return e.cause }
func (e *UnavailableError) pyClass() string { return "RerankUnavailable" }

// RequestError is an HTTP error the request itself causes before any
// rerank: a per-request `reranker` override the model registry refuses
// (RegistryError -> HTTPException in _override_model: 404 unknown id, 400
// wrong task / vllm without model / URL not allowlisted), or rerank_required
// with nothing to require (_check_rerank_required: 400).
type RequestError struct {
	Status int
	Detail string
}

func (e *RequestError) Error() string { return e.Detail }

// DegradedReason is observability.fallbacks.degraded_reason: "Class: first
// line", userinfo in URLs replaced by "***", bounded to 200 characters with
// an ellipsis.
func DegradedReason(err error) string {
	class := "Error"
	var pc pyClass
	if errors.As(err, &pc) {
		class = pc.pyClass()
	} else if errors.Is(err, context.DeadlineExceeded) {
		class = "TimeoutError"
	} else if errors.Is(err, context.Canceled) {
		class = "CancelledError"
	}
	text := ""
	if pc == nil && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)) {
		text = ""
	} else {
		text = strings.TrimSpace(err.Error())
	}
	first := ""
	if text != "" {
		first = strings.TrimSpace(pyFirstLine(text))
	}
	first = stripControl(userinfoRE.ReplaceAllString(first, "${1}***@"))
	reason := class + ":"
	if first != "" {
		reason = class + ": " + first
	}
	if utf8.RuneCountInString(reason) > 200 {
		reason = truncateRunes(reason, 199) + "…"
	}
	return reason
}

var userinfoRE = regexp.MustCompile(`(\w+://)[^/\s@]+@`)

// pyFirstLine is s.splitlines()[0] (Python splits on more than \n).
func pyFirstLine(s string) string {
	for i, r := range s {
		switch r {
		case '\n', '\r', '\v', '\f', 0x1c, 0x1d, 0x1e, 0x85, 0x2028, 0x2029:
			return s[:i]
		}
	}
	return s
}

// stripControl removes control characters (C0, DEL, C1) and the Unicode
// line/paragraph separators from text that came from upstream, so a reason
// or error a caller or a log line receives cannot carry terminal escapes or
// forged line breaks.
func stripControl(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == 0x2028 || r == 0x2029 {
			return -1
		}
		return r
	}, s)
}

// upstreamText bounds free text an upstream sent (a router error.type, a
// request-id header, a status line) before it goes into an error: control
// characters removed, surrounding space trimmed, at most n code points.
func upstreamText(s string, n int) string {
	return truncateRunes(strings.TrimSpace(stripControl(s)), n)
}

// truncateRunes is s[:n] on code points.
func truncateRunes(s string, n int) string {
	i := 0
	for pos := range s {
		if i == n {
			return s[:pos]
		}
		i++
	}
	return s
}

// pyG is Python's f"{x:g}": six significant digits, trailing zeros removed,
// exponent form below 1e-4 or from 1e6.
func pyG(f float64) string {
	return strconv.FormatFloat(f, 'g', 6, 64)
}

// transportError classifies a failed round trip the way httpx names it.
func transportError(err error, timeoutClass string) error {
	var ne net.Error
	switch {
	case errors.As(err, &ne) && ne.Timeout():
		return &TransportError{Class: timeoutClass, Msg: "", cause: err}
	case strings.Contains(err.Error(), "connection refused"), strings.Contains(err.Error(), "no such host"),
		strings.Contains(err.Error(), "dial tcp"):
		return &TransportError{Class: "ConnectError", Msg: "All connection attempts failed", cause: err}
	}
	return &TransportError{Class: "TransportError", Msg: "the reranker connection failed", cause: err}
}
