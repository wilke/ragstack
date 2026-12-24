package app

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"sync"

	"github.com/ragstack/ragstack/internal/settings"
	"github.com/ragstack/ragstack/internal/tenantapi/authz"
	"github.com/ragstack/ragstack/internal/tenantapi/httpapi"
	"github.com/ragstack/ragstack/internal/tenantapi/jobstore"
	"github.com/ragstack/ragstack/internal/tenantapi/vector"
)

// The admin and statistics routes (plan step P20): GET /v1/config,
// /v1/stats/{stores,tenants,models} and /v1/health/deep. Building them
// sends nothing; the probes and counts run per request, bounded (see
// httpapi/admin.go).

// adminDeps is what buildRead already built and the admin routes reuse.
type adminDeps struct {
	st        *settings.Settings
	log       *slog.Logger
	az        *authz.Authorizer
	vec       vector.Backend
	txt       TextBackend
	rerankers httpapi.Rerankers
	llm       httpapi.ServerLLM // the generation step's server LLM
	derived   authz.Derived
	deps      *httpapi.DependencyHealth // shared with the read and query routes
}

// counters is httpapi.CountStores over the read stack's clients.
type counters struct {
	vec vector.Backend
	txt TextBackend
}

func (c counters) Counters(col authz.Collection) (httpapi.TenantCounter, httpapi.TenantCounter, error) {
	vc, err := c.vec.Collection(col.ID, col.Physical)
	if err != nil {
		return nil, nil, fmt.Errorf("collection %q: vector store: %w", col.ID, err)
	}
	ts, err := c.txt.Store(col.ID, col.TextIndex)
	if err != nil {
		return nil, nil, fmt.Errorf("collection %q: text index: %w", col.ID, err)
	}
	return vc, ts, nil
}

// jobProbe is the job store's read-only existence probe
// (health_deep.py: job_store.get("__healthcheck__")). The memory backend is
// in-process: nothing to probe. Any other backend is opened on first use and
// re-opened after a failure, so a job store that is missing at start-up does
// not stop the server; the check reports it down.
type jobProbe struct {
	cfg jobstore.Config

	mu sync.Mutex
	js *jobstore.Store
}

func (p *jobProbe) probe(ctx context.Context) error {
	p.mu.Lock()
	js := p.js
	if js == nil {
		var err error
		if js, err = jobstore.Open(ctx, p.cfg); err != nil {
			p.mu.Unlock()
			return err
		}
		p.js = js
	}
	p.mu.Unlock()
	_, err := js.Get(ctx, "__healthcheck__", jobstore.Unscoped())
	return err
}

func adminHandlers(d adminDeps) (map[string]http.Handler, error) {
	probes := httpapi.StoreProbes{Vector: d.vec.Healthcheck}
	idx := d.derived.TextIndex
	if idx == "" {
		idx = d.derived.Collection
	}
	if ts, err := d.txt.Store(d.derived.Collection, idx); err == nil {
		probes.Text = ts.Probe
	} else {
		probes.Text = func(context.Context) error { return err }
	}
	if d.st.JobStoreBackend != "memory" {
		cfg := jobstore.ConfigFromSettings(d.st)
		cfg.Logger = d.log
		jp := &jobProbe{cfg: cfg}
		probes.Jobs = jp.probe
	}
	return httpapi.AdminHandlers(httpapi.AdminOptions{
		Settings:  d.st,
		Authz:     d.az,
		Counts:    counters{vec: d.vec, txt: d.txt},
		Probes:    probes,
		Rerankers: d.rerankers,
		LLM:       d.llm,
		Logger:    d.log,

		Dependencies: d.deps,
	})
}
