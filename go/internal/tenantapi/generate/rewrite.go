package generate

import (
	"context"
	"errors"
	"log/slog"
	"strconv"

	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

// Query rewriters: python/ragstack/rewriting/rewriters.py, and
// query._expand_query, which runs them.

// Rewriter turns a query into retrieval variants.
type Rewriter interface {
	Rewrite(ctx context.Context, query string) ([]string, error)
}

// Rewriters are the strategies a server offers, by name.
type Rewriters map[string]Rewriter

// Strategy names.
const (
	StrategyPassthrough = "passthrough"
	StrategyMultiQuery  = "multiquery"
	StrategyHyDE        = "hyde"
)

// Passthrough returns the query unchanged.
type Passthrough struct{}

func (Passthrough) Rewrite(_ context.Context, q string) ([]string, error) { return []string{q}, nil }

// MultiQuery asks the LLM for N alternative phrasings (MultiQueryRewriter).
type MultiQuery struct {
	LLM *Client
	N   int
}

func (m MultiQuery) Rewrite(ctx context.Context, q string) ([]string, error) {
	prompt := "Generate " + strconv.Itoa(m.N) + " alternative phrasings of the following question. " +
		"Return one per line, no numbering.\n\nQuestion: " + q
	resp, err := m.LLM.CompleteText(ctx, prompt)
	if err != nil {
		return nil, err
	}
	var alts []string
	for _, line := range pySplitLines(resp) {
		if s := pyStrip(line); s != "" {
			alts = append(alts, s)
		}
	}
	// alternatives[: self.n], with Python's slice rule for a negative n.
	return append([]string{q}, alts[:clampIndex(m.N, len(alts))]...), nil
}

// HyDE asks the LLM for a hypothetical answer (HyDERewriter).
type HyDE struct{ LLM *Client }

func (h HyDE) Rewrite(ctx context.Context, q string) ([]string, error) {
	prompt := "Write a concise, factual answer to the following question " +
		"as if you found it in a document:\n\n" +
		"Question: " + q + "\n\nHypothetical answer:"
	text, err := h.LLM.CompleteText(ctx, prompt)
	if err != nil {
		return nil, err
	}
	return []string{q, pyStrip(text)}, nil
}

// NewRewriters is deps._build_rewriters: passthrough always; multiquery and
// hyde only with an LLM.
func NewRewriters(llm *Client, multiqueryN int) Rewriters {
	rw := Rewriters{StrategyPassthrough: Passthrough{}}
	if llm != nil {
		rw[StrategyMultiQuery] = MultiQuery{LLM: llm, N: multiqueryN}
		rw[StrategyHyDE] = HyDE{LLM: llm}
	}
	return rw
}

// Expand is query._expand_query: the variants (the query first, then each
// strategy's new, stripped, non-empty texts, de-duplicated) and one
// degraded entry {rewrite, "<name>: <reason>"} per strategy that failed.
// Repeated names run once; a name this server does not offer is skipped.
// The error is non-nil only when ctx ended (the request is abandoned) or a
// strategy needs a server LLM that is refused (an *AssignmentError: the
// request is refused, nothing was sent).
func Expand(ctx context.Context, query string, strategies []string, rws Rewriters, log *slog.Logger) ([]string, []wire.DegradedEntry, error) {
	variants := []string{query}
	seen := map[string]bool{query: true}
	ran := map[string]bool{}
	var degraded []wire.DegradedEntry
	for _, name := range strategies {
		if ran[name] {
			continue
		}
		ran[name] = true
		rw, ok := rws[name]
		if !ok {
			continue
		}
		produced, err := rw.Rewrite(ctx, query)
		if err != nil {
			if ctx.Err() != nil {
				return nil, nil, ctx.Err()
			}
			var ae *AssignmentError
			if errors.As(err, &ae) {
				return nil, nil, err
			}
			if log != nil {
				// The reason names the error class and status, never the
				// query, the prompt or the answer.
				log.WarnContext(ctx, "query rewriter failed; skipping", slog.String("strategy", name),
					slog.String("reason", DegradedReason(err)))
			}
			degraded = append(degraded, wire.DegradedEntry{Component: wire.ComponentRewrite,
				Reason: boundReason(name, DegradedReason(err))})
			continue
		}
		for _, v := range produced {
			v = pyStrip(v)
			if v != "" && !seen[v] {
				seen[v] = true
				variants = append(variants, v)
			}
		}
	}
	return variants, degraded, nil
}
