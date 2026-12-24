package loadtool

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"time"
)

// Exit codes.
const (
	ExitOK     = 0 // run completed, no failed requests
	ExitErrors = 1 // run completed, some requests failed
	ExitUsage  = 2 // bad flags, key or query file; nothing was sent
	ExitAbort  = 3 // run interrupted or report could not be written
)

// Main runs the tool and returns the process exit code.
func Main(args []string, stdout, stderr io.Writer, getenv func(string) string) int {
	fs := flag.NewFlagSet("ragstack-load", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var (
		c      Config
		levels string
		mode   string
	)
	fs.StringVar(&c.URL, "url", "", "base URL of one API (required)")
	fs.StringVar(&c.Op, "op", "retrieve", "retrieve or query")
	fs.StringVar(&c.QueriesPath, "queries", "", "JSONL query file {id, op, body} (the ragstack-compare format)")
	fs.StringVar(&c.Collection, "collection", "", "force this collection on every request (one collection per run)")
	fs.StringVar(&c.Rerank, "rerank", "", "force rerank on or off (default: as in the query file)")
	fs.StringVar(&mode, "mode", "closed", "closed (fixed concurrency) or open (fixed arrival rate)")
	fs.StringVar(&levels, "levels", DefaultLevels, "comma list: concurrencies (closed) or requests/s (open)")
	fs.DurationVar(&c.Duration, "duration", DefaultDuration, "time per level (0 = use --requests only)")
	fs.IntVar(&c.Requests, "requests", 0, "request cap per level (0 = no cap)")
	fs.IntVar(&c.Warmup, "warmup", DefaultWarmup, "unmeasured sequential warm-up requests")
	fs.DurationVar(&c.Timeout, "timeout", DefaultTimeout, "per-request timeout")
	fs.IntVar(&c.MaxInflight, "max-inflight", DefaultMaxInflight, "open loop: in-flight cap, excess arrivals are counted as dropped")
	fs.StringVar(&c.KeyFile, "key-file", "", "file holding the API key (mode 0600); never a flag value")
	fs.StringVar(&c.KeyName, "key-name", "", "with --key-file: pick the name=key line")
	fs.StringVar(&c.KeyEnv, "key-env", "", "name of the environment variable holding the API key")
	fs.IntVar(&c.PID, "pid", 0, "optional: sample CPU seconds and peak RSS of this local API process via /proc")
	fs.StringVar(&c.OutPath, "out", "-", "JSON report path (- = stdout, table then goes to stderr)")
	fs.BoolVar(&c.AllowHeavy, "allow-heavy", false, fmt.Sprintf("lift the ceilings (concurrency %d, rate %g/s, %s, %d requests per level)",
		CeilingConcurrency, CeilingRate, CeilingDuration, CeilingRequests))
	if err := fs.Parse(args); err != nil {
		return ExitUsage
	}
	c.Mode = Mode(mode)
	var err error
	if c.Levels, err = ParseLevels(levels); err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return ExitUsage
	}
	if err := c.Validate(); err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return ExitUsage
	}
	key, err := LoadKey(c.KeyFile, c.KeyName, c.KeyEnv, getenv)
	if err != nil {
		fmt.Fprintln(stderr, "error:", Redact(err.Error(), key))
		return ExitUsage
	}
	bodies, err := LoadBodies(c.QueriesPath, c.Op, c.Collection, c.Rerank)
	if err != nil {
		fmt.Fprintln(stderr, "error:", err)
		return ExitUsage
	}
	base, err := url.Parse(c.URL)
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" {
		fmt.Fprintln(stderr, "error: --url must be an http(s) URL")
		return ExitUsage
	}
	endpoint := strings.TrimRight(c.URL, "/") + "/v1/" + c.Op

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	tr := &http.Transport{MaxIdleConnsPerHost: 64, DisableCompression: false}
	defer tr.CloseIdleConnections()
	r := &Runner{
		T:       &Target{Client: &http.Client{Transport: tr}, URL: endpoint, Key: key, Bodies: bodies},
		Timeout: c.Timeout, Duration: c.Duration, Requests: c.Requests, MaxInflight: c.MaxInflight,
	}
	rep := &Report{
		Tool: "ragstack-load", StartedAt: time.Now().UTC().Format(time.RFC3339), URL: c.URL, Op: c.Op,
		Collection: c.Collection, Rerank: c.Rerank, Mode: c.Mode, QueryCount: len(bodies),
		WarmupRequests: c.Warmup, TimeoutSeconds: c.Timeout.Seconds(), DurationSeconds: c.Duration.Seconds(),
		RequestsPerLevel: c.Requests, KeyFingerprint: Fingerprint(key),
		PercentileMethod: PercentileMethod,
		StageTimingsNote: "per-stage means come from Server-Timing response headers when the server sends them; otherwise take them from the server's 'request complete' log lines",
	}
	fmt.Fprintf(stderr, "ragstack-load: %s %s mode=%s levels=%v duration=%s warmup=%d\n",
		"POST", Redact(endpoint, key), c.Mode, c.Levels, c.Duration, c.Warmup)
	r.Warmup(ctx, c.Warmup)

	anyErr := false
	for _, lv := range c.Levels {
		if ctx.Err() != nil {
			break
		}
		before := sampleProc(c.PID)
		var res LevelResult
		if c.Mode == ModeOpen {
			res = r.RunOpen(ctx, lv)
		} else {
			res = r.RunClosed(ctx, int(lv))
		}
		applyProc(&res, before, sampleProc(c.PID))
		rep.Levels = append(rep.Levels, res)
		anyErr = anyErr || res.Errors > 0
	}

	out, _ := json.MarshalIndent(rep, "", "  ")
	out = append(out, '\n')
	tableW := stdout
	if c.OutPath == "-" {
		stdout.Write(out)
		tableW = stderr
	} else if err := os.WriteFile(c.OutPath, out, 0o644); err != nil {
		fmt.Fprintln(stderr, "error: write report:", err)
		return ExitAbort
	}
	WriteTable(tableW, rep)
	switch {
	case ctx.Err() != nil:
		return ExitAbort
	case anyErr:
		return ExitErrors
	}
	return ExitOK
}
