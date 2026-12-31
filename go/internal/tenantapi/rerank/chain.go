package rerank

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Strict-mode constants (scorers.py:686-692).
const (
	strictDefaultRetryAfter = 5
	strictRetryAfterMin     = 1
	strictRetryAfterMax     = 30
)

// SleepFunc waits d or until ctx is done (strict mode's wait between
// retries; tests inject one that records instead of sleeping).
type SleepFunc func(ctx context.Context, d time.Duration) error

// RealSleep is the default SleepFunc.
func RealSleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// StrictOptions parameterise ScoreStrict.
type StrictOptions struct {
	MaxWait   time.Duration // RERANKER_STRICT_MAX_WAIT: bound on the SUM of waits
	ScorerID  string        // the name in the error; "" = the reranker's model or type
	Sleep     SleepFunc     // nil = RealSleep
	OnFailure func(error)   // called at most once per call
	OnSuccess func()
}

// ScoreStrict is scorers.score_strict (rerank_required): rank with r and
// nothing else. A 429 or 503 *HTTPError waits Retry-After seconds (5 when
// absent, clamped to [1, 30]) and retries while the total wait stays within
// MaxWait; any other error, or a wait that would cross the bound, is an
// *UnavailableError. Cancellation is returned as the context's error.
func ScoreStrict(ctx context.Context, r Reranker, query string, cands []Candidate, topK int, o StrictOptions) ([]Result, error) {
	sleep := o.Sleep
	if sleep == nil {
		sleep = RealSleep
	}
	name := o.ScorerID
	if name == "" {
		name = rerankerName(r)
	}
	maxWait := o.MaxWait.Seconds()
	waited := 0.0
	reported := false
	for {
		res, err := r.Score(ctx, query, cands, topK)
		if err == nil {
			if o.OnSuccess != nil {
				o.OnSuccess()
			}
			return res, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		// One strict request counts as at most ONE failure, however many 429s
		// it waits through.
		if o.OnFailure != nil && !reported {
			reported = true
			o.OnFailure(err)
		}
		var h *HTTPError
		rid := ""
		if errors.As(err, &h) {
			rid = h.RequestID
		}
		if h != nil && (h.Status == 429 || h.Status == 503) {
			delay := strictDefaultRetryAfter
			if h.RetryAfter != nil {
				delay = *h.RetryAfter
			}
			delay = max(strictRetryAfterMin, min(strictRetryAfterMax, delay))
			if waited+float64(delay) <= maxWait {
				if err := sleep(ctx, time.Duration(delay)*time.Second); err != nil {
					return nil, err
				}
				waited += float64(delay)
				continue
			}
			return nil, &UnavailableError{Reranker: name, RequestID: rid, Waited: waited, cause: err,
				Reason: fmt.Sprintf("%s (wait bound %ss reached)", DegradedReason(err), pyG(maxWait))}
		}
		return nil, &UnavailableError{Reranker: name, Reason: DegradedReason(err), RequestID: rid, Waited: waited, cause: err}
	}
}

// rerankerName is score_strict's `scorer_id or reranker_id(scorer) or
// type(scorer).__name__`.
func rerankerName(r Reranker) string {
	if m := r.Model(); m != "" {
		return m
	}
	switch r.(type) {
	case *Sidecar:
		return "SidecarReranker"
	case *VLLM:
		return "VllmReranker"
	case *Chain:
		return "ChainReranker"
	}
	return fmt.Sprintf("%T", r)
}

// Outcome is scorers.RerankOutcome: which reranker answered one call.
type Outcome struct {
	Used         string // the model id that ranked
	PrimaryError error  // the primary was tried and failed
	BreakerOpen  bool   // the primary was skipped
}

// FellBack reports whether the fallback answered.
func (o Outcome) FellBack() bool { return o.PrimaryError != nil || o.BreakerOpen }

// Chain is scorers.ChainReranker, the configured default with
// RERANKER_PROVIDER=vllm and RERANKER_FALLBACK=sidecar: the primary first,
// the fallback when the primary fails or its breaker is open; when both
// fail the fallback's error is returned (wrapping the primary's).
type Chain struct {
	Primary, Fallback     Reranker
	PrimaryID, FallbackID string
	Breaker               *Breaker
	StrictMaxWait         time.Duration
	Sleep                 SleepFunc // strict mode; nil = RealSleep
}

func (c *Chain) Model() string { return c.PrimaryID }
func (c *Chain) IncludeSymbolGlossary() bool {
	return c.Primary.IncludeSymbolGlossary() || c.Fallback.IncludeSymbolGlossary()
}

// Score is ChainReranker.score (non-strict).
func (c *Chain) Score(ctx context.Context, query string, cands []Candidate, topK int) ([]Result, error) {
	res, _, err := c.ScoreWithOutcome(ctx, query, cands, topK, false)
	return res, err
}

// FallbackError is the error when both rerankers failed: the fallback's
// error, with the primary's as the note Python adds (add_note).
type FallbackError struct {
	Err         error // the fallback's
	Primary     error
	PrimaryName string
}

func (e *FallbackError) Error() string { return e.Err.Error() }
func (e *FallbackError) Unwrap() error { return e.Err }

// Note is Python's add_note text (never part of the degraded reason).
func (e *FallbackError) Note() string {
	return fmt.Sprintf("primary reranker %s failed first: %s", e.PrimaryName, DegradedReason(e.Primary))
}

// ScoreWithOutcome is ChainReranker.score_with_outcome
// (scorers.py:1030-1080). strict uses the primary only, through
// ScoreStrict, bypassing the breaker (a counted failure still counts, a
// success still closes it).
func (c *Chain) ScoreWithOutcome(ctx context.Context, query string, cands []Candidate, topK int, strict bool) ([]Result, Outcome, error) {
	if err := checkTopK(topK); err != nil {
		return nil, Outcome{}, err
	}
	if strict {
		res, err := ScoreStrict(ctx, c.Primary, query, cands, topK, StrictOptions{
			MaxWait: c.StrictMaxWait, ScorerID: c.PrimaryID, Sleep: c.Sleep,
			OnFailure: func(err error) {
				if countsForBreaker(err) {
					c.Breaker.RecordFailure(false)
				}
			},
			OnSuccess: c.Breaker.RecordSuccess,
		})
		if err != nil {
			return nil, Outcome{}, err
		}
		return res, Outcome{Used: c.PrimaryID}, nil
	}
	decision := c.Breaker.Acquire()
	if decision == Skip {
		res, err := c.Fallback.Score(ctx, query, cands, topK)
		if err != nil {
			return nil, Outcome{}, err
		}
		return res, Outcome{Used: c.FallbackID, BreakerOpen: true}, nil
	}
	res, perr := c.scorePrimary(ctx, decision, query, cands, topK)
	if perr == nil {
		c.Breaker.RecordSuccess()
		return res, Outcome{Used: c.PrimaryID}, nil
	}
	if ctx.Err() != nil {
		// No verdict on the primary: never leave the trial slot held.
		if decision == Trial {
			c.Breaker.ReleaseTrial()
		}
		return nil, Outcome{}, ctx.Err()
	}
	if countsForBreaker(perr) {
		c.Breaker.RecordFailure(decision == Trial)
	} else if decision == Trial {
		c.Breaker.ReleaseTrial()
	}
	res, ferr := c.Fallback.Score(ctx, query, cands, topK)
	if ferr != nil {
		if ctx.Err() != nil {
			return nil, Outcome{}, ctx.Err()
		}
		return nil, Outcome{}, &FallbackError{Err: ferr, Primary: perr, PrimaryName: c.PrimaryID}
	}
	return res, Outcome{Used: c.FallbackID, PrimaryError: perr}, nil
}

// scorePrimary calls the primary. When the call is the breaker's half-open
// trial and the primary PANICS, the deferred release hands the trial slot
// back before the panic propagates; without it every later request would
// see a trial in progress and skip the primary forever.
func (c *Chain) scorePrimary(ctx context.Context, decision Decision, query string, cands []Candidate, topK int) (res []Result, err error) {
	if decision != Trial {
		return c.Primary.Score(ctx, query, cands, topK)
	}
	returned := false
	defer func() {
		if !returned {
			c.Breaker.ReleaseTrial()
		}
	}()
	res, err = c.Primary.Score(ctx, query, cands, topK)
	returned = true
	return res, err
}
