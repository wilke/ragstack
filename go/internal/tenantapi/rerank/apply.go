package rerank

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

// ApplyOptions is the per-request part of _maybe_rerank.
type ApplyOptions struct {
	// TopK is the cut asked of the reranker (NoTopK = the whole pool).
	TopK int
	// Strict is rerank_required.
	Strict bool
	// StrictMaxWait bounds a strict call of a reranker that is not a chain
	// (settings.reranker_strict_max_wait, query.py:631-633). A chain uses
	// its own.
	StrictMaxWait time.Duration
	Sleep         SleepFunc
	Logger        *slog.Logger
}

// Verdict is what _maybe_rerank records as the reranker's dependency health
// (component "reranker") when the reranker is the server's own (shared);
// the caller records it, a per-request override records nothing.
type Verdict struct {
	State  string // wire.StateOK | StateDegraded | StateDown; "" = nothing to record
	Detail string
}

// Applied is the result of one rerank attempt.
type Applied struct {
	// Reranked: Results is the new order. false: keep the fused order
	// (no reranker, an empty pool, or a non-strict failure).
	Reranked bool
	Results  []Result
	// Model is reranker_model on the response: the model that actually
	// ranked, "" = omit.
	Model string
	// Degraded holds at most one {component: "rerank"} entry.
	Degraded []wire.DegradedEntry
	Verdict  Verdict
}

// Apply is api/routers/query.py:_maybe_rerank and _rerank_strict
// (486-644) without the glossary hydration and the stage timer, which the
// retrieval package owns. r nil (reranking off) or an empty pool keeps the
// fused order with no report. Non-strict: any failure keeps the fused
// order and adds a degraded rerank entry (an invalid answer is logged at
// ERROR, an outage at a rate-limited WARN); a chain whose fallback answered
// adds "<primary reason>; reranked by <fallback>" or "primary reranker
// skipped (circuit open); reranked by <fallback>". Strict: the first-choice
// reranker or an *UnavailableError (503 rerank_unavailable), never a
// degraded entry. Cancellation returns the context's error.
func Apply(ctx context.Context, r Reranker, query string, cands []Candidate, o ApplyOptions) (Applied, error) {
	if r == nil || len(cands) == 0 {
		return Applied{}, nil
	}
	log := o.Logger
	if log == nil {
		log = slog.Default()
	}
	chain, chained := r.(*Chain)
	if o.Strict {
		var res []Result
		var used string
		var err error
		if chained {
			var out Outcome
			res, out, err = chain.ScoreWithOutcome(ctx, query, cands, o.TopK, true)
			used = out.Used
		} else {
			used = r.Model()
			res, err = ScoreStrict(ctx, r, query, cands, o.TopK, StrictOptions{MaxWait: o.StrictMaxWait, ScorerID: used, Sleep: o.Sleep})
		}
		if err != nil {
			var ue *UnavailableError
			if errors.As(err, &ue) {
				log.Warn("rerank_required: reranker unavailable", "error", ue.Error())
				return Applied{Verdict: Verdict{wire.StateDown, DegradedReason(ue)}}, err
			}
			return Applied{}, err
		}
		return Applied{Reranked: true, Results: res, Model: used,
			Verdict: Verdict{wire.StateOK, "last rerank call succeeded"}}, nil
	}

	var res []Result
	var out Outcome
	var err error
	if chained {
		res, out, err = chain.ScoreWithOutcome(ctx, query, cands, o.TopK, false)
	} else {
		res, err = r.Score(ctx, query, cands, o.TopK)
	}
	if err != nil {
		if ctx.Err() != nil {
			return Applied{}, ctx.Err()
		}
		reason := DegradedReason(err)
		deg := []wire.DegradedEntry{{Component: wire.ComponentRerank, Reason: truncateRunes(reason, 200)}}
		if isInvalid(err) {
			// A malformed answer is a contract bug, not an outage.
			log.Error("rerank response invalid; using fused order", "error", reason)
			state := wire.StateDegraded
			if chained {
				state = wire.StateDown // a chain only fails when BOTH failed
			}
			return Applied{Degraded: deg, Verdict: Verdict{state, reason}}, nil
		}
		warnLimited(log, "rerank unavailable; using fused order", "error", reason)
		return Applied{Degraded: deg, Verdict: Verdict{wire.StateDown, reason}}, nil
	}
	a := Applied{Reranked: true, Results: res, Verdict: Verdict{wire.StateOK, "last rerank call succeeded"}}
	if chained {
		a.Model = out.Used
		if out.FellBack() {
			reason := fallbackReason(out)
			warnLimited(log, "rerank fell back", "reason", reason)
			a.Degraded = []wire.DegradedEntry{{Component: wire.ComponentRerank, Reason: reason}}
			a.Verdict = Verdict{wire.StateDegraded, reason}
		}
	} else {
		a.Model = r.Model()
	}
	return a, nil
}

// isInvalid is _maybe_rerank's `except (KeyError, ValueError)`: an invalid
// answer or a caller-bug argument.
func isInvalid(err error) bool {
	var ie *InvalidResponseError
	var ae *ArgumentError
	return errors.As(err, &ie) || errors.As(err, &ae)
}

// fallbackReason is query.py:_fallback_reason: bounded to 200 characters
// with the "; reranked by" suffix kept whole.
func fallbackReason(o Outcome) string {
	suffix := "; reranked by " + o.Used
	if o.BreakerOpen || o.PrimaryError == nil {
		return truncateRunes("primary reranker skipped (circuit open)"+suffix, 200)
	}
	primary := DegradedReason(o.PrimaryError)
	room := max(0, 200-runeLen(suffix))
	if runeLen(primary) > room {
		primary = truncateRunes(primary, max(0, room-1)) + "…"
	}
	return truncateRunes(primary+suffix, 200)
}

func runeLen(s string) int { return len([]rune(s)) }

// CheckRequired is query.py:_check_rerank_required: rerank_required with
// no reranker, or with rerank=false, is the caller's 400.
func CheckRequired(required bool, r Reranker, rerank *bool) error {
	if !required {
		return nil
	}
	if r == nil {
		return &RequestError{Status: 400, Detail: "rerank_required: this server has no reranker (RERANK_ENABLED=false); " +
			"drop rerank_required or name a registered `reranker`"}
	}
	if rerank != nil && !*rerank {
		return &RequestError{Status: 400, Detail: "rerank_required contradicts rerank=false in the same request"}
	}
	return nil
}

// warnLimited is fallbacks.rate_limited.warning for the one key
// "rerank.unavailable": the first line logs, repeats inside 60 s are
// counted and reported on the next line that goes out.
func warnLimited(log *slog.Logger, msg string, args ...any) {
	if n, ok := rerankWarn.allow(time.Now()); ok {
		if n > 0 {
			args = append(args, "suppressed", n, "window", rerankWarn.interval.String())
		}
		log.Warn(msg, args...)
	}
}

type rateLimit struct {
	mu         sync.Mutex
	interval   time.Duration
	last       time.Time
	suppressed int
}

var rerankWarn = &rateLimit{interval: 60 * time.Second}

func (r *rateLimit) allow(now time.Time) (int, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.last.IsZero() && now.Sub(r.last) < r.interval {
		r.suppressed++
		return 0, false
	}
	n := r.suppressed
	r.last, r.suppressed = now, 0
	return n, true
}

// Describe is a reranker's identity for logs, deep health and /v1/config.
// Never the key, only whether one is set.
func Describe(r Reranker) map[string]any {
	switch t := r.(type) {
	case nil:
		return nil
	case *Sidecar:
		return map[string]any{"provider": "sidecar", "model": t.Model(), "base_url": redactURL(t.baseURL)}
	case *VLLM:
		return map[string]any{"provider": "vllm", "model": t.model, "base_url": redactURL(t.baseURL),
			"timeout": t.timeout.Seconds(), "api_key_set": t.KeySet()}
	case *Chain:
		d := Describe(t.Primary)
		d["model"] = t.PrimaryID
		d["fallback_model"] = t.FallbackID
		if s, ok := t.Fallback.(*Sidecar); ok {
			d["fallback_base_url"] = redactURL(s.baseURL)
		}
		d["breaker"] = t.Breaker.State()
		d["breaker_threshold"] = t.Breaker.Threshold()
		d["breaker_cooldown"] = t.Breaker.Cooldown().Seconds()
		d["strict_max_wait"] = t.StrictMaxWait.Seconds()
		return d
	}
	return map[string]any{"provider": fmt.Sprintf("%T", r)}
}
