package rerank

import (
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/ragstack/ragstack/internal/settings"
)

// Env is what building a reranker needs besides the settings.
type Env struct {
	Transport http.RoundTripper // nil = default
	Logger    *slog.Logger
	Now       func() time.Time // the breaker's clock; nil = time.Now
	Sleep     SleepFunc        // strict waits; nil = RealSleep
}

func secs(f float64) time.Duration { return time.Duration(f * float64(time.Second)) }

// NewConfigured is api/deps.py:_build_reranker (1693-1765), the configured
// default: nil when RERANK_ENABLED is false; RERANKER_PROVIDER=sidecar (or
// anything but vllm) the crossencoder sidecar at CROSSENCODER_SIDECAR_URL
// serving RERANKER_MODEL; vllm a VLLM at RERANKER_BASE_URL asking for
// RERANKER_MODEL with RERANKER_API_KEY and RERANKER_TIMEOUT, alone with
// RERANKER_FALLBACK=none, else a Chain whose fallback is the sidecar
// serving RERANKER_FALLBACK_MODEL, with a fresh breaker. RERANKER_BASE_URL
// was held to MODEL_URL_ALLOWLIST when the settings loaded
// (settings.Load, _validate_vllm_reranker); the sidecar URL is not, as in
// Python.
func NewConfigured(st *settings.Settings, env Env) (Reranker, error) {
	if !st.RerankEnabled {
		return nil, nil
	}
	log := logger(env.Logger)
	if p := settings.BaseURLProblem(st.CrossencoderSidecarURL); p != "" {
		return nil, &ArgumentError{Msg: "CROSSENCODER_SIDECAR_URL " + p + " (a path prefix is allowed)"}
	}
	if p := settings.BaseURLProblem(st.RerankerBaseURL); p != "" && st.RerankerProvider == "vllm" {
		return nil, &ArgumentError{Msg: "RERANKER_BASE_URL " + p + " (a path prefix is allowed)"}
	}
	if st.RerankerProvider != "vllm" {
		return NewSidecar(SidecarConfig{BaseURL: st.CrossencoderSidecarURL, Model: st.RerankerModel,
			IncludeGlossary: st.RerankIncludeSymbolGlossary, Transport: env.Transport}), nil
	}
	if st.RerankerAPIKey.IsEmpty() {
		log.Warn("RERANKER_API_KEY is unset: the vllm reranker is called without an Authorization header "+
			"(fine for a router without auth; a keyed router answers 401)", "setting", "RERANKER_BASE_URL")
	}
	primary, err := NewVLLM(VLLMConfig{BaseURL: st.RerankerBaseURL, Model: st.RerankerModel, APIKey: st.RerankerAPIKey,
		IncludeGlossary: st.RerankIncludeSymbolGlossary, Timeout: secs(st.RerankerTimeout),
		Transport: env.Transport, Logger: log})
	if err != nil {
		return nil, err
	}
	if st.RerankerFallback == "none" {
		return primary, nil
	}
	fallback := NewSidecar(SidecarConfig{BaseURL: st.CrossencoderSidecarURL, Model: st.RerankerFallbackModel,
		IncludeGlossary: st.RerankIncludeSymbolGlossary, Transport: env.Transport})
	return &Chain{
		Primary: primary, Fallback: fallback,
		PrimaryID: st.RerankerModel, FallbackID: st.RerankerFallbackModel,
		Breaker: NewBreaker(st.RerankerBreakerThreshold, secs(st.RerankerBreakerCooldown),
			st.RerankerModel+" @ RERANKER_BASE_URL", env.Now, log),
		StrictMaxWait: secs(st.RerankerStrictMaxWait),
		Sleep:         env.Sleep,
	}, nil
}

// NewDefault is the server's reranker at start-up: the configured default,
// replaced by the model registry's persisted "reranker" assignment when
// there is one (deps.py:2893-2904, apply_assignment). As in Python the
// assignment applies even with RERANK_ENABLED=false, is NOT re-checked for
// its task, and a failure to build it is a WARN that keeps the default.
// Unlike Python, the entry's URL is held to MODEL_URL_ALLOWLIST first.
func NewDefault(st *settings.Settings, models *Models, env Env) (Reranker, error) {
	def, err := NewConfigured(st, env)
	if err != nil {
		return nil, err
	}
	if models == nil {
		return def, nil
	}
	id, ok := models.Assignments["reranker"]
	if !ok {
		return def, nil
	}
	e, ok := models.Get(id)
	if !ok {
		return def, nil
	}
	r, err := FromEntry(e, st, env)
	if err != nil {
		logger(env.Logger).Warn("failed to apply assignment; keeping the configured reranker",
			"task", "reranker", "model", id, "error", err.Error())
		return def, nil
	}
	logger(env.Logger).Info("applied persisted assignment", "task", "reranker", "model", id)
	return r, nil
}

// FromEntry is deps._reranker_from_entry (1780-1818): ONE client for a
// registered entry, never a chain. provider "vllm" is a VLLM at
// base_urls[0] asking for entry.model with RERANKER_API_KEY (never a key
// from the entry) and RERANKER_TIMEOUT; anything else is the crossencoder
// sidecar at base_urls[0], echoing entry.model or, when that is blank, the
// id. Only base_urls[0] is called (as in Python).
//
// Before building, EVERY base URL is checked against MODEL_URL_ALLOWLIST
// with settings.ModelURLAllowed: the tenant's rule, STRICT by default (a
// portless entry matches only port 80/443; Python's any-port rule needs
// MODEL_URL_ALLOWLIST_PORTLESS_ANY=true, see internal/settings/urlgate.go).
// Python checks a registry URL only when an admin creates or updates the
// entry (ModelRegistry._validate), never when the file is loaded or an entry
// is used; Go checks before every client it builds, so a hand-edited file
// cannot point a request at an arbitrary host. The refusal returned to the
// caller says only that the model's endpoint is not permitted; the log names
// the entry, never its URL or the allowlist. A base URL with a query or fragment is
// refused too (a path prefix is allowed).
func FromEntry(e ModelEntry, st *settings.Settings, env Env) (Reranker, error) {
	if len(e.BaseURLs) == 0 {
		// Python: IndexError (500) on a hand-edited entry.
		return nil, &RequestError{Status: 500, Detail: fmt.Sprintf("model %s has no base_urls", pyRepr(e.ID))}
	}
	// Every base URL must pass, as modelreg's listing requires: an entry is
	// usable (and listed) only when none of its URLs is refused.
	for _, b := range e.BaseURLs {
		if !st.ModelURLAllowed(b) {
			logger(env.Logger).Warn("model registry entry refused: its endpoint is not permitted by MODEL_URL_ALLOWLIST",
				"model", e.ID, "port_rule", st.ModelURLPortRule().String())
			return nil, &RequestError{Status: 400, Detail: fmt.Sprintf(
				"model %s: its endpoint is not permitted by model_url_allowlist", pyRepr(e.ID))}
		}
		if p := settings.BaseURLProblem(b); p != "" {
			return nil, &RequestError{Status: 400, Detail: fmt.Sprintf(
				"model %s: its endpoint %s (a path prefix is allowed)", pyRepr(e.ID), p)}
		}
	}
	u := e.BaseURLs[0]
	if e.Provider == "vllm" {
		if strings.TrimSpace(e.Model) == "" {
			return nil, &RequestError{Status: 400, Detail: fmt.Sprintf(
				"model %s: a vllm reranker needs 'model' (the served model id)", pyRepr(e.ID))}
		}
		return NewVLLM(VLLMConfig{BaseURL: u, Model: e.Model, APIKey: st.RerankerAPIKey,
			IncludeGlossary: st.RerankIncludeSymbolGlossary, Timeout: secs(st.RerankerTimeout),
			Transport: env.Transport, Logger: logger(env.Logger)})
	}
	model := strings.TrimSpace(e.Model)
	if model == "" {
		model = e.ID
	}
	return NewSidecar(SidecarConfig{BaseURL: u, Model: model, IncludeGlossary: st.RerankIncludeSymbolGlossary,
		Transport: env.Transport}), nil
}

// ForRequest is query.py:_override_model with deps.build_reranker_for: the
// per-request `reranker` override resolved through the model registry, or
// the server's reranker when id is "". shared reports whether the result is
// the server's own (only then is its dependency-health verdict recorded).
// A refusal is a *RequestError with Python's status and detail.
func ForRequest(models *Models, st *settings.Settings, id string, def Reranker, env Env) (r Reranker, shared bool, err error) {
	if id == "" {
		return def, true, nil
	}
	if models == nil {
		models = EmptyModels()
	}
	e, err := models.ResolveAssignment("reranker", id)
	if err != nil {
		if re, ok := err.(*RequestError); ok && re.Status == 404 {
			re.Detail += "; see GET /v1/models/available"
		}
		return nil, false, err
	}
	r, err = FromEntry(e, st, env)
	if err != nil {
		return nil, false, err
	}
	return r, false, nil
}
