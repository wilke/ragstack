package generate

import (
	"net/http"
	"strconv"
)

// Caller-visible failure text.
//
// A degraded reason (DegradedReason) reaches the response body and the log.
// It is built only from this package's own strings: an *Error's Class and
// Msg are constants or formats over numbers this package computed (a status
// code, a byte bound, a JSON error position) and the names below. Nothing an
// upstream controls — its status line's reason phrase, its body, its
// headers, a finish_reason it invented — and nothing of the endpoint (URL,
// host, port, path prefix) is ever put into Msg, and Go's transport error
// strings (which quote the URL) are kept only as the unexported cause.
//
// The closed set of reasons this package produces:
//
//	HTTPStatusError: <Client error|Server error|Redirect response|Informational response|Error> '<code>[ <http.StatusText(code)>]'
//	ReadTimeout:                      the call's own timeout
//	TimeoutError:                     the request deadline
//	CancelledError:                   the caller went away
//	ConnectError: All connection attempts failed
//	TransportError: the LLM connection failed
//	InvalidURL: the LLM endpoint URL is invalid
//	JSONDecodeError: Expecting value: line <n> column <n> (char <n>) | the answer is not valid JSON
//	ValueError: LLM response is not a JSON object | LLM response contained no choices |
//	            LLM response is larger than <n> bytes | the chat request is not encodable as JSON |
//	            LLM returned an empty answer (finish_reason=<finishReasonText>)
//	KeyError: 0
//	TypeError: '<bool|int|float>' object is not subscriptable
//	UnicodeEncodeError: a template value is not valid UTF-8
//	Error:                            any error of another package (never its text)
//
// A rewriter's entry is "<strategy>: <one of the above>", bounded to 200
// characters (degraded_entry.json `reason`).

// statusPhrase is "<code> <http.StatusText(code)>", or the code alone for a
// status Go has no text for. The status line the upstream sent is not read.
func statusPhrase(code int) string {
	if t := http.StatusText(code); t != "" {
		return strconv.Itoa(code) + " " + t
	}
	return strconv.Itoa(code)
}

// finishReasons are the finish_reason values an empty-answer reason may
// name; any other value an upstream sends is reported as "other".
var finishReasons = map[string]bool{
	"stop": true, "length": true, "content_filter": true, "tool_calls": true, "function_call": true,
	"eos": true, "abort": true, "error": true,
}

// finishReasonText is the finish_reason as an empty-answer reason names it:
// "unset" when absent, the value when it is one of finishReasons, else
// "other".
func finishReasonText(fr string) string {
	switch {
	case fr == "":
		return "unset"
	case finishReasons[fr]:
		return fr
	}
	return "other"
}

// ErrUnencodableTemplateValue is the failure of a templated generation whose
// rendered prompt would carry a template value that is not valid UTF-8 (an
// unpaired surrogate escape in the request body). Nothing is sent; the
// request is answered with the fallback answer and a generation entry.
var ErrUnencodableTemplateValue error = &Error{Kind: KindInvalid, Class: "UnicodeEncodeError",
	Msg: "a template value is not valid UTF-8"}
