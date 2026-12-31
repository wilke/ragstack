package compare

import (
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"time"

	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

// Response is one side's answer to one request, decoded through the wire
// types. Err is set when there is no usable answer at all (transport error,
// client timeout, a 200 whose body does not decode).
type Response struct {
	Status   int
	Latency  time.Duration
	Err      error
	Items    []Item
	Degraded []string // components, sorted, unique (rule 4)
	Reranked bool     // reranker_model set: scores are reranker scores
	ErrBody  *wire.Error
}

// DecodeResponse turns an HTTP status and body into a Response for op.
func DecodeResponse(op string, status int, body []byte) Response {
	r := Response{Status: status}
	if status != 200 {
		var e wire.Error
		if err := json.Unmarshal(body, &e); err == nil {
			r.ErrBody = &e
		} else {
			r.ErrBody = &wire.Error{Detail: "<non-JSON error body>"}
		}
		return r
	}
	switch op {
	case OpChunks:
		var c wire.ChunksResponse
		if err := json.Unmarshal(body, &c); err != nil {
			r.Err = fmt.Errorf("decode chunks body: %w", err)
			return r
		}
		r.Items = ItemsFromChunks(c.Chunks)
	default:
		// QueryResponse is a superset of RetrieveResponse for what is
		// compared: sources, degraded, reranker_model. The answer is ignored.
		var q wire.QueryResponse
		if err := json.Unmarshal(body, &q); err != nil {
			r.Err = fmt.Errorf("decode %s body: %w", op, err)
			return r
		}
		r.Items = ItemsFromSources(q.Sources)
		r.Reranked = q.RerankerModel != nil
		set := map[string]bool{}
		for _, d := range q.Degraded {
			set[d.Component] = true
		}
		for c := range set {
			r.Degraded = append(r.Degraded, c)
		}
		sort.Strings(r.Degraded)
	}
	return r
}

// Epsilons are the score tolerances of rule 2: Fused for RRF scores, Rerank
// for reranker scores (float32 model server).
type Epsilons struct{ Fused, Rerank float64 }

// DefaultEpsilons are section 6.3's defaults.
var DefaultEpsilons = Epsilons{Fused: 1e-9, Rerank: 1e-6}

func (e Epsilons) For(a, b Response) float64 {
	if a.Reranked || b.Reranked {
		return e.Rerank
	}
	return e.Fused
}

// CompareResponses applies rules 1-4. Classification:
//   - either side without a usable answer (Err) is error;
//   - a 5xx or 429 on either side is error: the request did not measure the
//     port, it measured an outage or capacity, and it blocks the gate;
//   - other differing statuses are mismatch;
//   - equal non-200 statuses compare detail and reason (a 422 detail array by
//     loc and type only, plan Q5);
//   - 200 on both: degraded components as a set, then the ranked lists.
func CompareResponses(a, b Response, eps Epsilons, cutoff int) ListResult {
	if a.Err != nil || b.Err != nil {
		msg := ""
		if a.Err != nil {
			msg = "A: " + a.Err.Error()
		}
		if b.Err != nil {
			if msg != "" {
				msg += "; "
			}
			msg += "B: " + b.Err.Error()
		}
		return ListResult{Verdict: VerdictError, FirstDiff: -1, Detail: msg}
	}
	if serverSide(a.Status) || serverSide(b.Status) {
		return ListResult{Verdict: VerdictError, FirstDiff: -1,
			Detail: fmt.Sprintf("status %d vs %d (server error or capacity)", a.Status, b.Status)}
	}
	if a.Status != b.Status {
		return mismatch(-1, "status %d vs %d", a.Status, b.Status)
	}
	if a.Status != 200 {
		if d := compareErrBody(a.ErrBody, b.ErrBody); d != "" {
			return mismatch(-1, "status %d: %s", a.Status, d)
		}
		return ListResult{Verdict: VerdictEqual, FirstDiff: -1}
	}
	if !reflect.DeepEqual(a.Degraded, b.Degraded) {
		return mismatch(-1, "degraded components %v vs %v", a.Degraded, b.Degraded)
	}
	return CompareLists(a.Items, b.Items, eps.For(a, b), cutoff)
}

func serverSide(status int) bool { return status >= 500 || status == 429 }

func compareErrBody(a, b *wire.Error) string {
	if a == nil || b == nil {
		if a != b {
			return "error body on one side only"
		}
		return ""
	}
	if a.Reason != b.Reason {
		return fmt.Sprintf("reason %q vs %q", a.Reason, b.Reason)
	}
	la, oka := a.Detail.([]any)
	lb, okb := b.Detail.([]any)
	if oka && okb {
		if len(la) != len(lb) {
			return fmt.Sprintf("validation detail has %d vs %d items", len(la), len(lb))
		}
		for i := range la {
			if !reflect.DeepEqual(locType(la[i]), locType(lb[i])) {
				return fmt.Sprintf("validation item %d differs in loc/type", i)
			}
		}
		return ""
	}
	if !reflect.DeepEqual(a.Detail, b.Detail) {
		return fmt.Sprintf("detail %s vs %s", short(a.Detail), short(b.Detail))
	}
	return ""
}

func locType(v any) [2]any {
	m, ok := v.(map[string]any)
	if !ok {
		return [2]any{v, nil}
	}
	return [2]any{m["loc"], m["type"]}
}

func short(v any) string {
	b, _ := json.Marshal(v)
	if len(b) > 160 {
		b = append(b[:160], "..."...)
	}
	return string(b)
}
