// Package app wires the Go tenant API from its settings and owns the start
// and stop order (plan 2.2). It builds every component; it serves nothing
// itself (httpapi does).
package app

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/ragstack/ragstack/internal/settings"
	"github.com/ragstack/ragstack/internal/tenantapi/authn"
	"github.com/ragstack/ragstack/internal/tenantapi/httpapi"
	"github.com/ragstack/ragstack/internal/tenantapi/obs"
	"github.com/ragstack/ragstack/internal/tenantapi/quota"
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
}

// App is the wired server.
type App struct {
	Handler http.Handler
	Logger  *slog.Logger
	Version version.Info
	Drain   time.Duration
}

// Seconds converts a settings float to a duration.
func Seconds(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }

// Build wires every component from the settings.
func Build(c Config) *App {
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
	h := httpapi.New(httpapi.Options{
		Logger: log,
		Authenticator: authn.Interim{
			KeysConfigured:   !s.APIKeys.IsEmpty(),
			IdentityProvider: s.IdentityProvider,
			DefaultRole:      s.DefaultRole,
		},
		Limiter:        quota.New(s.TenantMaxConcurrency, Seconds(s.TenantQueueWaitSeconds)),
		Version:        vi,
		Deadline:       deadline,
		AllowedOrigins: s.AllowedOrigins,
		RootPath:       s.RootPath,
	})
	log.Debug("settings", slog.Any("settings", *s)) // Settings.LogValue: secrets print as settings.Redacted
	return &App{Handler: h, Logger: log, Version: vi, Drain: drain}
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
