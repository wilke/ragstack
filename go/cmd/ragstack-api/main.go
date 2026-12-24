// Command ragstack-api is the Go tenant API (ADR-0016; plan
// docs/design/go-api-phase1.md). Settings come from the process environment,
// as the ctl's unit hands a tenant.env over, optionally overlaid on
// --env-file files (environment wins). It listens on a loopback address only
// and drains in-flight requests on SIGTERM or SIGINT.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/ragstack/ragstack/internal/settings"
	"github.com/ragstack/ragstack/internal/tenantapi/app"
)

type envFiles []string

func (e *envFiles) String() string     { return fmt.Sprint(*e) }
func (e *envFiles) Set(v string) error { *e = append(*e, v); return nil }

func main() { os.Exit(run(os.Args[1:], os.Environ(), os.Stderr)) }

func run(args, environ []string, stderr io.Writer) int {
	started := time.Now()
	fs := flag.NewFlagSet("ragstack-api", flag.ContinueOnError)
	fs.SetOutput(stderr)
	host := fs.String("host", "127.0.0.1", "loopback address to listen on")
	port := fs.Int("port", -1, "TCP port to listen on (required; 0 picks a free one)")
	drain := fs.Duration("drain", 0, "how long in-flight requests may finish after SIGTERM (default: REQUEST_DEADLINE_SECONDS + 5s)")
	var files envFiles
	fs.Var(&files, "env-file", "tenant.env-grammar file to read settings from (repeatable; later files and the environment win)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *port < 0 || *port > 65535 {
		fmt.Fprintln(stderr, "ragstack-api: --port is required (0-65535)")
		return 2
	}
	if ip := net.ParseIP(*host); *host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		fmt.Fprintf(stderr, "ragstack-api: --host %q is not a loopback address; the gateway fronts this server\n", *host)
		return 2
	}

	env := map[string]string{}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			fmt.Fprintf(stderr, "ragstack-api: %v\n", err)
			return 2
		}
		m, err := settings.ParseEnvFile(b)
		if err != nil {
			fmt.Fprintf(stderr, "ragstack-api: %s: %v\n", f, err)
			return 2
		}
		env = settings.Merge(env, m)
	}
	procEnv := settings.Environ(environ)
	env = settings.Merge(env, procEnv)
	s, probs := settings.Load(env)
	if len(probs) > 0 {
		for _, p := range probs {
			fmt.Fprintf(stderr, "ragstack-api: refusing to start: %s\n", p.Error())
		}
		return 1
	}
	for _, w := range s.Warnings() {
		fmt.Fprintf(stderr, "ragstack-api: warning: %s\n", w)
	}

	a, err := app.Build(app.Config{
		Settings: s,
		Getenv:   func(k string) string { return procEnv[k] },
		Started:  started,
		Log:      stderr,
		Drain:    *drain,
	})
	if err != nil {
		fmt.Fprintf(stderr, "ragstack-api: refusing to start: %v\n", err)
		return 1
	}
	defer func() { _ = a.Close() }()
	ln, err := net.Listen("tcp", net.JoinHostPort(*host, strconv.Itoa(*port)))
	if err != nil {
		fmt.Fprintf(stderr, "ragstack-api: %v\n", err)
		return 1
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	if err := a.Run(ctx, ln); err != nil && !errors.Is(err, context.Canceled) {
		fmt.Fprintf(stderr, "ragstack-api: %v\n", err)
		return 1
	}
	return 0
}
