// Package app wires the Go tenant API from its settings and owns the start
// and stop order (plan 2.2). It builds every component; it serves nothing
// itself (httpapi does).
package app

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/ragstack/ragstack/internal/settings"
	"github.com/ragstack/ragstack/internal/tenantapi/aclstore"
	"github.com/ragstack/ragstack/internal/tenantapi/authn"
	"github.com/ragstack/ragstack/internal/tenantapi/embed"
	"github.com/ragstack/ragstack/internal/tenantapi/httpapi"
	"github.com/ragstack/ragstack/internal/tenantapi/obs"
	"github.com/ragstack/ragstack/internal/tenantapi/quota"
	"github.com/ragstack/ragstack/internal/tenantapi/retrieval"
	"github.com/ragstack/ragstack/internal/tenantapi/vector"
	"github.com/ragstack/ragstack/internal/tenantapi/version"
)

const logger = "ragstack.api"

// DrainSlack is added to the request deadline to form the default drain
// time: a request admitted just before SIGTERM may run for the whole
// deadline and still be answered.
const DrainSlack = 5 * time.Second

// Config is what Run needs beyond the settings.
type Config struct {
	Settings *settings.Settings
	Getenv   func(string) string // os.Getenv; RAGSTACK_GIT_TAG / _SHA only
	Started  time.Time
	Log      io.Writer     // log destination (stderr)
	Drain    time.Duration // 0 = deadline + DrainSlack
	// ACL replaces the ACL store opened from the settings (tests).
	ACL aclstore.Store
	// Vector, Text, Embedders and Rerankers replace the store, embedding
	// and reranking clients built from the settings (tests: no test talks
	// to a store or a model service). Everything else of the read stack —
	// the registry, authorization, the lifecycle gate, the tenant scope,
	// retrieval — is always the real one.
	Vector    vector.Backend
	Text      TextBackend
	Embedders func(embed.Policy) (retrieval.QueryEmbedder, error)
	Rerankers httpapi.Rerankers

	// Generation (step P18). LLMTransport carries every chat request
	// (tests); nil = the generate package's shared transport.
	LLMTransport http.RoundTripper

	// Clock is the dependency verdict cache's clock (tests); nil = time.Now.
	Clock func() time.Time
}

// App is the wired server.
type App struct {
	Handler http.Handler
	Logger  *slog.Logger
	Version version.Info
	Drain   time.Duration

	authn *authn.Service
	acl   aclstore.Store
	read  *readStack
}

// Seconds converts a settings float to a duration.
func Seconds(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }

// Build wires every component from the settings. An error is a
// configuration this build refuses to serve (the ACL store cannot be opened,
// an authentication setting Python's startup refuses too, or anything
// read.go lists); the caller must not start. Close releases what Build opened.
func Build(c Config) (*App, error) {
	s := c.Settings
	level, warn := obs.ParseLevel(s.LogLevel)
	log := slog.New(obs.NewHandler(c.Log, s.LogFormat, level)).With(slog.String(obs.LoggerKey, logger))
	if warn != "" {
		log.Warn(warn)
	}
	getenv := c.Getenv
	if getenv == nil {
		getenv = func(string) string { return "" }
	}
	started := c.Started
	if started.IsZero() {
		started = time.Now()
	}
	vi := version.Resolve(getenv, started)
	deadline := Seconds(s.RequestDeadlineSeconds)
	drain := c.Drain
	if drain <= 0 {
		drain = deadline + DrainSlack
	}
	acl := c.ACL
	if acl == nil {
		cfg := aclstore.ConfigFromSettings(s)
		cfg.Logger = log
		var err error
		if acl, err = aclstore.Open(context.Background(), cfg); err != nil {
			return nil, err
		}
	}
	ac := authn.ConfigFromSettings(s)
	ac.Store, ac.Writer, ac.Logger = acl, acl, log
	auth, err := authn.New(ac)
	if err != nil {
		_ = acl.Close()
		return nil, fmt.Errorf("authentication settings: %w", err)
	}
	read, handlers, err := buildRead(c, log, acl)
	if err != nil {
		auth.Drain()
		_ = acl.Close()
		return nil, err
	}
	h := httpapi.New(httpapi.Options{
		Logger:         log,
		Authenticator:  auth,
		Limiter:        quota.New(s.TenantMaxConcurrency, Seconds(s.TenantQueueWaitSeconds)),
		Version:        vi,
		Deadline:       deadline,
		AllowedOrigins: s.AllowedOrigins,
		RootPath:       s.RootPath,
		Handlers:       handlers,
	})
	log.Debug("settings", slog.Any("settings", *s)) // Settings.LogValue: secrets print as settings.Redacted
	return &App{Handler: h, Logger: log, Version: vi, Drain: drain, authn: auth, acl: acl, read: read}, nil
}

// Close waits for the authenticator's pending last-seen writes, stops the
// registry reload and the last-access tracker (which flushes what is
// pending when writes are enabled) and closes the stores. Call it after Run
// returns.
func (a *App) Close() error {
	if a.authn != nil {
		a.authn.Drain()
	}
	a.read.close()
	if a.acl != nil {
		return a.acl.Close()
	}
	return nil
}

// Run serves on ln until ctx ends (SIGTERM in main), then drains.
func (a *App) Run(ctx context.Context, ln net.Listener) error {
	a.Logger.Info("serving",
		slog.String("addr", ln.Addr().String()),
		slog.String("version", a.Version.Version()),
		slog.String("impl", "go"))
	err := httpapi.Serve(ctx, ln, a.Handler, a.Drain, a.Logger)
	a.Logger.Info("stopped")
	return err
}
