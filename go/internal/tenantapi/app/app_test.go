package app

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ragstack/ragstack/internal/settings"
	"github.com/ragstack/ragstack/internal/tenantapi/httpapi"
)

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

// load reads env as settings. Unless the test says otherwise the ACL store
// is the (empty) memory store, which REQUIRE_DURABLE_BACKENDS=true refuses.
func load(t *testing.T, env map[string]string) *settings.Settings {
	t.Helper()
	if _, ok := env["REQUIRE_DURABLE_BACKENDS"]; !ok {
		env["REQUIRE_DURABLE_BACKENDS"] = "false"
	}
	s, probs := settings.Load(env)
	if len(probs) > 0 {
		t.Fatal(probs)
	}
	return s
}

func build(t *testing.T, c Config) *App {
	t.Helper()
	a, err := Build(c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	return a
}

func listen(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return ln
}

// No settings secret reaches a log line: not at startup (LOG_LEVEL=DEBUG logs
// the whole Settings), not from a request carrying it in a header or a query
// string, not on a refusal.
func TestNoSecretInLogs(t *testing.T) {
	const secret = "rk-conformance-0123456789abcdef"
	for _, format := range []string{"logfmt", "json"} {
		logs := &syncBuf{}
		a := build(t, Config{
			Settings: load(t, map[string]string{
				"API_KEYS": `["` + secret + `"]`, "API_KEY_TENANTS": `{"` + secret + `":"t1"}`,
				"QDRANT_API_KEY": secret, "POSTGRES_DSN": "postgresql://u:" + secret + "@h/db",
				"LOG_LEVEL": "DEBUG", "LOG_FORMAT": format,
			}),
			Log: logs,
		})
		ln := listen(t)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- a.Run(ctx, ln) }()
		base := "http://" + ln.Addr().String()
		for _, path := range []string{"/v1/version", "/v1/version?api_key=" + secret, "/health", "/v1/query", "/nope"} {
			req, _ := http.NewRequest("GET", base+path, nil)
			req.Header.Set("X-API-Key", secret)
			req.Header.Set("Authorization", "Bearer "+secret)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		l := logs.String()
		if strings.Contains(l, secret) {
			t.Fatalf("%s: secret in logs:\n%s", format, l)
		}
		if !strings.Contains(l, "request complete") || !strings.Contains(l, settings.Redacted) {
			t.Fatalf("%s: expected summary and redacted settings lines:\n%s", format, l)
		}
	}
}

// SIGTERM (ctx cancel) drains: the in-flight request completes, new
// connections are refused.
func TestGracefulShutdown(t *testing.T) {
	logs := &syncBuf{}
	started := make(chan struct{})
	release := make(chan struct{})
	slow := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-release
		w.WriteHeader(204)
	})
	s := load(t, map[string]string{})
	a := build(t, Config{Settings: s, Log: logs, Drain: 5 * time.Second})
	// the same wiring with one handler injected for an unimplemented route
	a.Handler = httpapi.New(httpapi.Options{Logger: a.Logger, Version: a.Version, Deadline: time.Minute, Authenticator: a.authn,
		Handlers: map[string]http.Handler{"GET /v1/health/deep": slow}})
	ln := listen(t)
	addr := ln.Addr().String()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx, ln) }()

	inflight := make(chan int, 1)
	go func() {
		resp, err := http.Get("http://" + addr + "/v1/health/deep")
		if err != nil {
			inflight <- -1
			return
		}
		resp.Body.Close()
		inflight <- resp.StatusCode
	}()
	<-started
	cancel() // what SIGTERM does in main
	// wait until the listener is closed: new connections are refused
	deadline := time.Now().Add(5 * time.Second)
	for {
		c, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err != nil {
			break
		}
		c.Close()
		if time.Now().After(deadline) {
			t.Fatal("listener still accepting after shutdown began")
		}
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case err := <-done:
		t.Fatalf("Run returned before the in-flight request finished: %v", err)
	default:
	}
	close(release)
	if c := <-inflight; c != 204 {
		t.Fatalf("in-flight request: %d", c)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "draining in-flight requests") {
		t.Fatal(logs.String())
	}
}

// When the drain time runs out the remaining connections are closed.
func TestShutdownDrainTimeout(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	started := make(chan struct{})
	slow := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { close(started); <-release })
	a := build(t, Config{Settings: load(t, map[string]string{}), Log: io.Discard, Drain: 100 * time.Millisecond})
	a.Handler = httpapi.New(httpapi.Options{Logger: a.Logger, Authenticator: a.authn, Handlers: map[string]http.Handler{"GET /v1/jobs": slow}})
	ln := listen(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx, ln) }()
	go func() {
		resp, err := http.Get("http://" + ln.Addr().String() + "/v1/jobs")
		if err == nil {
			resp.Body.Close()
		}
	}()
	<-started
	start := time.Now()
	cancel()
	err := <-done
	if el := time.Since(start); el > 3*time.Second {
		t.Fatalf("shutdown took %v", el)
	}
	if err == nil {
		t.Fatal("want the drain timeout reported")
	}
}

func TestDefaultDrainIsDeadlinePlusSlack(t *testing.T) {
	a := build(t, Config{Settings: load(t, map[string]string{"REQUEST_DEADLINE_SECONDS": "30"}), Log: io.Discard})
	if a.Drain != 30*time.Second+DrainSlack {
		t.Fatal(a.Drain)
	}
}

// The real authenticator is wired: a configured key gets in as its tenant,
// anything else gets Python's 401, and /health stays open.
func TestKeyedEndToEnd(t *testing.T) {
	const key = "rk-e2e-0123456789abcdef"
	logs := &syncBuf{}
	a := build(t, Config{Settings: load(t, map[string]string{
		"API_KEYS": `["` + key + `"]`, "API_KEY_TENANTS": `{"` + key + `":"t1"}`, "API_KEY_ROLES": `{"` + key + `":"admin"}`,
	}), Log: logs})
	ln := listen(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx, ln) }()
	get := func(path string, hdr map[string]string) (int, string) {
		req, _ := http.NewRequest("GET", "http://"+ln.Addr().String()+path, nil)
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if c, _ := get("/v1/version", map[string]string{"X-API-Key": key}); c != 200 {
		t.Fatal(c)
	}
	for _, hdr := range []map[string]string{nil, {"X-API-Key": key + "x"}, {"X-API-Key": key[:len(key)-1]}, {"Authorization": "Bearer " + key}} {
		if c, body := get("/v1/version", hdr); c != 401 || body != `{"detail":"missing or invalid API key"}` {
			t.Fatalf("%v: %d %s", len(hdr), c, body)
		}
	}
	if c, _ := get("/health", nil); c != 200 {
		t.Fatal(c)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	l := logs.String()
	if strings.Contains(l, key) || !strings.Contains(l, "tenant=t1 role=admin") || !strings.Contains(l, "sha256:") {
		t.Fatalf("logs:\n%s", strings.ReplaceAll(l, key, "<KEY LEAKED>"))
	}
}

// A configuration Python's startup refuses, or that this build cannot serve,
// stops Build; the message never carries a key.
func TestBuildRefuses(t *testing.T) {
	const key = "rk-refuse-0123456789abcdef"
	for name, env := range map[string]map[string]string{
		"memory store under durable backends": {"REQUIRE_DURABLE_BACKENDS": "true"},
		"oidc":                                {"IDENTITY_PROVIDER": "oidc"},
		"unknown provider":                    {"IDENTITY_PROVIDER": "saml"},
		"removed role":                        {"DEFAULT_ROLE": "manager"},
		"unknown key role":                    {"API_KEYS": `["` + key + `"]`, "API_KEY_ROLES": `{"` + key + `":"root"}`},
		"colon tenant with a provider":        {"IDENTITY_PROVIDER": "bvbrc", "API_KEYS": `["` + key + `"]`, "API_KEY_TENANTS": `{"` + key + `":"bvbrc:alice"}`},
		"padded tenant":                       {"API_KEYS": `["` + key + `"]`, "API_KEY_TENANTS": `{"` + key + `":"t1 "}`},
		"colon-free admin subject":            {"ADMIN_SUBJECTS": "alice"},
		"role cache ttl":                      {"ADMIN_ROLE_CACHE_TTL_SECONDS": "301"},
		"disabled cache ttl":                  {"SERVICE_ACCOUNT_DISABLED_CACHE_TTL_SECONDS": "301"},
		"identity cache ttl":                  {"IDENTITY_PROVIDER": "bvbrc", "IDENTITY_CACHE_TTL_SECONDS": "301"},
		"plain http issuer":                   {"IDENTITY_PROVIDER": "bvbrc", "IDENTITY_ISSUER_ALLOWLIST": "http://user.example.org/public_key"},
	} {
		logs := &syncBuf{}
		a, err := Build(Config{Settings: load(t, env), Log: logs})
		if err == nil {
			_ = a.Close()
			t.Errorf("%s: built", name)
			continue
		}
		if strings.Contains(err.Error(), key) || strings.Contains(logs.String(), key) {
			t.Errorf("%s: key in the refusal", name)
		}
	}
}
