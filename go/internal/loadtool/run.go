package loadtool

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Error classes. Anything not ClassOK counts as an error.
const (
	ClassOK        = "ok"
	ClassTimeout   = "timeout"
	ClassTransport = "transport"
	ClassBadBody   = "bad_body"
	ClassDropped   = "dropped" // open loop: in-flight cap reached, request not sent
)

// ClassifyStatus maps a non-200 status to an error class: exact codes for the
// ones that matter operationally, http_4xx/http_5xx otherwise.
func ClassifyStatus(code int) string {
	switch code {
	case 401, 403, 404, 422, 429, 500, 502, 503, 504:
		return "http_" + strconv.Itoa(code)
	}
	if code >= 500 {
		return "http_5xx"
	}
	return "http_4xx"
}

// Target is what the runner sends to.
type Target struct {
	Client *http.Client
	URL    string // full endpoint URL
	Key    string
	Bodies [][]byte
}

func (t *Target) do(ctx context.Context, i int, timeout time.Duration) Sample {
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	body := t.Bodies[QueryIndex(i, len(t.Bodies))]
	req, err := http.NewRequestWithContext(rctx, http.MethodPost, t.URL, bytes.NewReader(body))
	if err != nil {
		return Sample{Class: ClassTransport}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if t.Key != "" {
		req.Header.Set("X-API-Key", t.Key)
	}
	start := time.Now()
	resp, err := t.Client.Do(req)
	if err != nil {
		return Sample{Latency: time.Since(start), Class: classifyErr(err)}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	lat := time.Since(start)
	if err != nil {
		return Sample{Latency: lat, Class: classifyErr(err)}
	}
	if resp.StatusCode != http.StatusOK {
		return Sample{Latency: lat, Class: ClassifyStatus(resp.StatusCode)}
	}
	var parsed struct {
		Sources  *json.RawMessage  `json:"sources"`
		Degraded []json.RawMessage `json:"degraded"`
	}
	if json.Unmarshal(data, &parsed) != nil || parsed.Sources == nil {
		return Sample{Latency: lat, Class: ClassBadBody}
	}
	return Sample{Latency: lat, Class: ClassOK, Degraded: len(parsed.Degraded) > 0,
		Stages: parseServerTiming(resp.Header.Values("Server-Timing"))}
}

func classifyErr(err error) string {
	var ne net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()) {
		return ClassTimeout
	}
	return ClassTransport
}

// parseServerTiming reads "name;dur=1.5, other;dur=2" headers.
func parseServerTiming(vals []string) map[string]float64 {
	var out map[string]float64
	for _, v := range vals {
		for _, part := range strings.Split(v, ",") {
			f := strings.Split(strings.TrimSpace(part), ";")
			if f[0] == "" {
				continue
			}
			for _, p := range f[1:] {
				p = strings.TrimSpace(p)
				if strings.HasPrefix(p, "dur=") {
					if d, err := strconv.ParseFloat(p[4:], 64); err == nil {
						if out == nil {
							out = map[string]float64{}
						}
						out[f[0]] = d
					}
				}
			}
		}
	}
	return out
}

// LevelResult is the measurement of one level.
type LevelResult struct {
	Mode             Mode               `json:"mode"`
	Level            float64            `json:"level"` // concurrency or req/s
	Requests         int                `json:"requests"`
	OK               int                `json:"ok"`
	Errors           int                `json:"errors"`
	ErrorsByClass    map[string]int     `json:"errors_by_class"`
	Degraded         int                `json:"degraded_responses"`
	Latency          LatencyStats       `json:"latency"`
	WallSeconds      float64            `json:"wall_seconds"`
	Throughput       float64            `json:"throughput_ok_per_s"`
	Attempted        float64            `json:"attempted_per_s"`
	MaxInflight      int                `json:"max_inflight_observed"`
	StageMeans       map[string]float64 `json:"server_stage_mean_ms,omitempty"`
	ServerCPUSeconds *float64           `json:"server_cpu_seconds,omitempty"`
	ServerRSSPeakKB  *int64             `json:"server_rss_peak_kb,omitempty"`
}

// Runner executes levels against a target.
type Runner struct {
	T           *Target
	Timeout     time.Duration
	Duration    time.Duration
	Requests    int
	MaxInflight int
	Now         func() time.Time
}

// Warmup sends n sequential unmeasured requests.
func (r *Runner) Warmup(ctx context.Context, n int) {
	for i := 0; i < n && ctx.Err() == nil; i++ {
		r.T.do(ctx, i, r.Timeout)
	}
}

type collector struct {
	mu             sync.Mutex
	samples        []Sample
	inflight, peak int32
}

func (c *collector) enter() {
	n := atomic.AddInt32(&c.inflight, 1)
	for {
		p := atomic.LoadInt32(&c.peak)
		if n <= p || atomic.CompareAndSwapInt32(&c.peak, p, n) {
			return
		}
	}
}
func (c *collector) leave() { atomic.AddInt32(&c.inflight, -1) }
func (c *collector) add(s Sample) {
	c.mu.Lock()
	c.samples = append(c.samples, s)
	c.mu.Unlock()
}

// RunClosed runs workers back to back until the duration or request cap.
func (r *Runner) RunClosed(ctx context.Context, workers int) LevelResult {
	var c collector
	var next int64 = -1
	lctx := ctx
	if r.Duration > 0 {
		var cancel context.CancelFunc
		lctx, cancel = context.WithTimeout(ctx, r.Duration)
		defer cancel()
	}
	start := time.Now()
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for lctx.Err() == nil {
				i := int(atomic.AddInt64(&next, 1))
				if r.Requests > 0 && i >= r.Requests {
					return
				}
				c.enter()
				// The request itself runs on ctx, not lctx, so the level
				// deadline never truncates (and mislabels) a request in flight.
				s := r.T.do(ctx, i, r.Timeout)
				c.leave()
				c.add(s)
			}
		}()
	}
	wg.Wait()
	return r.finish(ModeClosed, float64(workers), &c, time.Since(start))
}

// RunOpen dispatches requests at a fixed rate; arrivals that find MaxInflight
// requests outstanding are counted as dropped, not queued.
func (r *Runner) RunOpen(ctx context.Context, rate float64) LevelResult {
	var c collector
	offsets := OpenOffsets(rate, r.Duration, r.Requests)
	sem := make(chan struct{}, r.MaxInflight)
	start := time.Now()
	var wg sync.WaitGroup
loop:
	for i, off := range offsets {
		if d := time.Until(start.Add(off)); d > 0 {
			t := time.NewTimer(d)
			select {
			case <-t.C:
			case <-ctx.Done():
				t.Stop()
				break loop
			}
		}
		select {
		case sem <- struct{}{}:
		default:
			c.add(Sample{Class: ClassDropped})
			continue
		}
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			c.enter()
			s := r.T.do(ctx, i, r.Timeout)
			c.leave()
			c.add(s)
			<-sem
		}(i)
	}
	wg.Wait()
	return r.finish(ModeOpen, rate, &c, time.Since(start))
}

func (r *Runner) finish(m Mode, level float64, c *collector, wall time.Duration) LevelResult {
	res := LevelResult{Mode: m, Level: level, Requests: len(c.samples), ErrorsByClass: map[string]int{},
		WallSeconds: wall.Seconds(), MaxInflight: int(c.peak)}
	for _, s := range c.samples {
		if s.Class == ClassOK {
			res.OK++
			if s.Degraded {
				res.Degraded++
			}
		} else {
			res.Errors++
			res.ErrorsByClass[s.Class]++
		}
	}
	res.Latency, _ = Summarize(c.samples)
	res.StageMeans = StageMeans(c.samples)
	if res.WallSeconds > 0 {
		res.Throughput = float64(res.OK) / res.WallSeconds
		res.Attempted = float64(res.Requests) / res.WallSeconds
	}
	return res
}
