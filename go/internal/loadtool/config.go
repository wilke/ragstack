package loadtool

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Safety defaults and ceilings. The targets share GPUs and disks with
// production work, so the default run is small and anything above a ceiling
// needs --allow-heavy.
const (
	DefaultLevels   = "1"
	DefaultDuration = 10 * time.Second
	DefaultWarmup   = 3
	DefaultTimeout  = 30 * time.Second

	CeilingConcurrency = 8
	CeilingRate        = 20.0 // open loop, requests per second
	CeilingDuration    = 60 * time.Second
	CeilingRequests    = 1000 // per level
	DefaultMaxInflight = 32
)

// Mode is the load shape.
type Mode string

const (
	ModeClosed Mode = "closed" // fixed concurrency, each worker issues back to back
	ModeOpen   Mode = "open"   // fixed arrival rate, in-flight bounded by MaxInflight
)

// Config is the validated run configuration.
type Config struct {
	URL         string
	Op          string // "retrieve" or "query"
	QueriesPath string
	Collection  string
	Rerank      string // "", "on", "off"
	Mode        Mode
	Levels      []float64 // concurrency (closed) or req/s (open)
	Duration    time.Duration
	Requests    int // per level; 0 = unlimited
	Warmup      int
	Timeout     time.Duration
	MaxInflight int
	KeyFile     string
	KeyName     string
	KeyEnv      string
	PID         int
	OutPath     string
	AllowHeavy  bool
}

// ParseLevels parses "1,4,16" into positive numbers.
func ParseLevels(s string) ([]float64, error) {
	var out []float64
	for _, f := range strings.Split(s, ",") {
		f = strings.TrimSpace(f)
		if f == "" {
			continue
		}
		v, err := strconv.ParseFloat(f, 64)
		if err != nil || v <= 0 {
			return nil, fmt.Errorf("bad level %q: want a positive number", f)
		}
		out = append(out, v)
	}
	if len(out) == 0 {
		return nil, errors.New("no levels given")
	}
	return out, nil
}

// Validate applies the safety ceilings. It returns every violation.
func (c *Config) Validate() error {
	var errs []string
	if c.URL == "" {
		errs = append(errs, "--url is required")
	}
	if c.QueriesPath == "" {
		errs = append(errs, "--queries is required")
	}
	if c.Op != "retrieve" && c.Op != "query" {
		errs = append(errs, "--op must be retrieve or query")
	}
	if c.Mode != ModeClosed && c.Mode != ModeOpen {
		errs = append(errs, "--mode must be closed or open")
	}
	if c.Rerank != "" && c.Rerank != "on" && c.Rerank != "off" {
		errs = append(errs, "--rerank must be on or off")
	}
	if c.Duration <= 0 && c.Requests <= 0 {
		errs = append(errs, "set --duration or --requests")
	}
	if c.Timeout <= 0 {
		errs = append(errs, "--timeout must be positive")
	}
	if c.Warmup < 0 {
		errs = append(errs, "--warmup must be >= 0")
	}
	if c.MaxInflight <= 0 {
		errs = append(errs, "--max-inflight must be positive")
	}
	if c.KeyFile != "" && c.KeyEnv != "" {
		errs = append(errs, "use only one of --key-file and --key-env")
	}
	if !c.AllowHeavy {
		for _, l := range c.Levels {
			switch {
			case c.Mode == ModeClosed && l > CeilingConcurrency:
				errs = append(errs, fmt.Sprintf("concurrency %g exceeds the ceiling %d (needs --allow-heavy)", l, CeilingConcurrency))
			case c.Mode == ModeOpen && l > CeilingRate:
				errs = append(errs, fmt.Sprintf("rate %g/s exceeds the ceiling %g/s (needs --allow-heavy)", l, CeilingRate))
			}
		}
		if c.Duration > CeilingDuration {
			errs = append(errs, fmt.Sprintf("duration %s exceeds the ceiling %s (needs --allow-heavy)", c.Duration, CeilingDuration))
		}
		if c.Requests > CeilingRequests {
			errs = append(errs, fmt.Sprintf("requests %d exceeds the ceiling %d per level (needs --allow-heavy)", c.Requests, CeilingRequests))
		}
		if c.MaxInflight > CeilingConcurrency*4 {
			errs = append(errs, fmt.Sprintf("max-inflight %d exceeds %d (needs --allow-heavy)", c.MaxInflight, CeilingConcurrency*4))
		}
	}
	if len(errs) > 0 {
		return errors.New(strings.Join(errs, "; "))
	}
	return nil
}

// OpenOffsets returns the dispatch offsets of an open-loop level: request i
// is due at i/rate after the start, for i < count, where count is limited by
// both the duration and the request cap (0 = no cap).
func OpenOffsets(rate float64, duration time.Duration, requests int) []time.Duration {
	var out []time.Duration
	for i := 0; ; i++ {
		if requests > 0 && i >= requests {
			break
		}
		off := time.Duration(float64(i) / rate * float64(time.Second))
		if duration > 0 && off >= duration {
			break
		}
		out = append(out, off)
	}
	return out
}

// QueryIndex returns which query the i-th request of a level uses
// (round-robin, deterministic).
func QueryIndex(i, n int) int { return i % n }
