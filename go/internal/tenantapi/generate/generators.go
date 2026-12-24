package generate

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"sync"

	"github.com/ragstack/ragstack/internal/settings"
	"github.com/ragstack/ragstack/internal/tenantapi/modelreg"
)

// Generators resolves the generator of a request: the server's own (the
// model registry's persisted `llm` assignment, else LLM_ENDPOINT, else none)
// and the per-request `llm` override (query._override_model with
// deps.build_generator_for). The rewriters always use the server's LLM, as
// in Python: an override changes generation only.
//
// # Endpoints and the key
//
//   - LLM_ENDPOINT is the tenant's own setting and is trusted as one (as
//     Python does); it gets OPENAI_API_KEY.
//   - A registered entry is called at base_urls[0] only when EVERY base URL
//     passes MODEL_URL_ALLOWLIST (modelreg's gate when the file is read, and
//     settings.ModelURLAllowed again here, before the client exists). It
//     gets OPENAI_API_KEY, as in Python (deps._llm_from_entry), and never a
//     key of its own: an entry's params may carry no credential-like key.
//     An endpoint the gate refuses therefore never receives the key, the
//     query, the passages or the prompt.
//   - Redirects are never followed, so a permitted endpoint cannot hand the
//     request (and its Authorization header) to another host.
//
// # A refused assignment fails closed
//
// When the persisted `llm` assignment names an entry this server refuses
// (the gate, its params, its URL), the server's LLM is NOT replaced by
// LLM_ENDPOINT, which would send the request to a host other than the one
// configured: NewGenerators refuses to start, and when the file changes to
// such an assignment while the server runs, every request that needs the
// server's LLM (untemplated or templated generation without an `llm`
// override, the multiquery and hyde rewriters) is refused with the status
// and detail of the same entry named as an override, before anything is
// sent. An assignment naming no entry keeps LLM_ENDPOINT, as an unknown
// id is ignored at boot.
type Generators struct {
	st     *settings.Settings
	models *modelreg.Reader
	tr     http.RoundTripper
	log    *slog.Logger

	settingsLLM *Client // LLM_ENDPOINT, nil when unset

	mu      sync.Mutex
	cur     *modelreg.Registry
	server  *Generator
	rws     Rewriters
	refused error // an *AssignmentError while the assignment is refused
}

// AssignmentError is a request refused because the persisted `llm`
// assignment names an entry this server may not call. Err is the refusal
// the same entry gets as an override (a *modelreg.RequestError, or
// modelreg.ErrNoBaseURL).
type AssignmentError struct{ Err error }

func (e *AssignmentError) Error() string { return e.Err.Error() }
func (e *AssignmentError) Unwrap() error { return e.Err }

// refusedRewriter stands for a rewriter of a refused server LLM: it sends
// nothing and returns the refusal.
type refusedRewriter struct{ err error }

func (r refusedRewriter) Rewrite(context.Context, string) ([]string, error) { return nil, r.err }

// GeneratorsConfig configures NewGenerators.
type GeneratorsConfig struct {
	Settings *settings.Settings
	Models   *modelreg.Reader
	// Transport carries every chat request (tests); nil = the shared one.
	Transport http.RoundTripper
	Logger    *slog.Logger
}

// NewGenerators builds the server's generator. An LLM_ENDPOINT this client
// cannot use (not an absolute http(s) URL, userinfo, a query) refuses to
// start.
func NewGenerators(c GeneratorsConfig) (*Generators, error) {
	g := &Generators{st: c.Settings, models: c.Models, tr: c.Transport, log: c.Logger}
	if g.log == nil {
		g.log = slog.Default()
	}
	if ep := c.Settings.LLMEndpoint; ep != "" {
		cl, err := NewClient(ClientConfig{BaseURL: ep, Model: c.Settings.LLMModel, APIKey: c.Settings.OpenAIAPIKey,
			Transport: c.Transport})
		if err != nil {
			return nil, fmt.Errorf("LLM_ENDPOINT: %w", err)
		}
		g.settingsLLM = cl
	}
	g.refresh(g.registry())
	if g.refused != nil {
		return nil, fmt.Errorf("MODELS_REGISTRY_FILE: the llm assignment cannot be used: %w", g.refused)
	}
	return g, nil
}

func (g *Generators) registry() *modelreg.Registry {
	if g.models == nil {
		return modelreg.Empty()
	}
	return g.models.Current()
}

// refresh rebuilds the server's generator for reg (deps.apply_assignment at
// boot, and again whenever the file changes, as a Python restart would).
// Called with g.mu held or before g is shared.
func (g *Generators) refresh(reg *modelreg.Registry) {
	llm := g.settingsLLM
	g.refused = nil
	if id, ok := reg.Assignments[modelreg.TaskLLM]; ok {
		if _, known := reg.Get(id); known {
			cl, err := g.fromEntry(reg, id)
			if err != nil {
				// Fail closed: no fallback to LLM_ENDPOINT.
				g.refused = &AssignmentError{Err: err}
				g.log.Error("the persisted llm assignment names a model this server may not call; "+
					"refusing every request that needs the server's LLM",
					slog.String("task", "llm"), slog.String("model", id))
			} else {
				llm = cl
			}
		}
	}
	g.cur = reg
	g.server = nil
	if g.refused != nil {
		g.rws = Rewriters{StrategyPassthrough: Passthrough{},
			StrategyMultiQuery: refusedRewriter{g.refused}, StrategyHyDE: refusedRewriter{g.refused}}
		return
	}
	if llm != nil {
		g.server = NewGenerator(llm, g.st.LLMMaxContextChars)
	}
	g.rws = NewRewriters(llm, g.st.MultiqueryN)
}

// Current returns the server's generator (nil = no LLM configured) and the
// rewriters.
func (g *Generators) Current() (*Generator, Rewriters) {
	server, rws, _ := g.current()
	return server, rws
}

func (g *Generators) current() (*Generator, Rewriters, error) {
	reg := g.registry()
	g.mu.Lock()
	defer g.mu.Unlock()
	if reg != g.cur {
		g.refresh(reg)
	}
	return g.server, g.rws, g.refused
}

// ServerEndpoint is the base URL of the server's LLM (the persisted `llm`
// assignment's entry, else LLM_ENDPOINT), as GET /v1/health/deep probes it
// (health_deep._llm: the live generator's base URL). "" with a nil error =
// no LLM configured; a non-nil error = a refused persisted assignment (an
// *AssignmentError, whose text names the entry and is not for a body).
func (g *Generators) ServerEndpoint() (string, error) {
	server, _, refused := g.current()
	switch {
	case refused != nil:
		return "", refused
	case server == nil || server.llm == nil:
		return "", nil
	}
	return server.llm.base, nil
}

// ForRequest is the per-request `llm` override: the server's generator for
// id "", else a generator for the registered entry, or a
// *modelreg.RequestError (404 unknown, 400 another task or an entry this
// server may not call). The 404 detail already names the listing route.
//
// With a refused assignment, id "" is that refusal (an *AssignmentError).
func (g *Generators) ForRequest(id string) (*Generator, error) {
	server, _, refused := g.current()
	if id == "" {
		if refused != nil {
			return nil, refused
		}
		return server, nil
	}
	cl, err := g.fromEntry(g.registry(), id)
	if err != nil {
		return nil, err
	}
	return NewGenerator(cl, g.st.LLMMaxContextChars), nil
}

// fromEntry is deps._llm_from_entry behind the gate.
func (g *Generators) fromEntry(reg *modelreg.Registry, id string) (*Client, error) {
	e, err := reg.Resolve(modelreg.TaskLLM, id)
	if err != nil {
		if re, ok := err.(*modelreg.RequestError); ok && re.Status == 404 {
			return nil, &modelreg.RequestError{Status: 404, Detail: re.Detail + "; see GET /v1/models/available"}
		}
		return nil, err
	}
	// The gate again, at use: the settings are the process's own, the file
	// is not.
	for _, u := range e.BaseURLs {
		if !g.st.ModelURLAllowed(u) {
			return nil, &modelreg.RequestError{Status: 400, Detail: fmt.Sprintf("model %s: %s", pyRepr(e.ID), modelreg.RefusedGate)}
		}
	}
	if why := modelreg.CheckParams(e.Params); why != "" {
		return nil, &modelreg.RequestError{Status: 400, Detail: fmt.Sprintf("model %s: %s", pyRepr(e.ID), why)}
	}
	cl, err := NewClient(ClientConfig{BaseURL: e.BaseURLs[0], Model: e.Model, APIKey: g.st.OpenAIAPIKey,
		ExtraBody: e.Params, Transport: g.tr})
	if err != nil {
		return nil, &modelreg.RequestError{Status: 400, Detail: fmt.Sprintf("model %s: %s", pyRepr(e.ID), modelreg.RefusedBadURL)}
	}
	return cl, nil
}
