package embed

import (
	"fmt"

	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

// Target is one resolved collection of a request and its policy.
type Target struct {
	ID     string // registry id
	Policy *Policy
}

// CheckQueryInput is api/routers/query.py:_check_embedding_input
// (1097-1130): the length guard on the caller's query, per resolved
// collection, before any retrieval. retrieval_mode "bm25" embeds nothing
// and is not checked. Over the limit: overflow=refuse returns an
// *InputTooLongError (400, reason embedding_input_too_long); warn returns a
// degraded entry with component "embedding" and the request runs unchanged.
// The first refusing collection wins; warnings accumulate in target order.
func CheckQueryInput(targets []Target, query, mode string) ([]wire.DegradedEntry, error) {
	if mode == "bm25" {
		return nil, nil
	}
	multi := len(targets) > 1
	var out []wire.DegradedEntry
	for _, t := range targets {
		n, over := t.Policy.OverLimit(query, RoleQuery)
		if !over {
			continue
		}
		if t.Policy.Overflow == OverflowRefuse {
			e := &InputTooLongError{Chars: n, Limit: t.Policy.MaxChars}
			if multi {
				e.Collection = t.ID
			}
			return nil, e
		}
		where := ""
		if multi {
			where = " collection=" + t.ID
		}
		reason := fmt.Sprintf("%s: chars=%d limit=%d%s; the query was embedded unchanged and the embedder will have cut it",
			InputTooLongReason, n, t.Policy.MaxChars, where)
		out = append(out, wire.DegradedEntry{Component: wire.ComponentEmbedding, Reason: truncateRunes(reason, 200)})
	}
	return out, nil
}

// truncateRunes is Python's s[:n] on code points.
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
