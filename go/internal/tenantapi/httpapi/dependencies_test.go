package httpapi

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ragstack/ragstack/internal/settings"
	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) now() time.Time      { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *testClock) add(d time.Duration) { c.mu.Lock(); c.t = c.t.Add(d); c.mu.Unlock() }

func newTestHealth(t *testing.T) (*DependencyHealth, *testClock) {
	t.Helper()
	st, probs := settings.Load(map[string]string{"OPENAI_API_KEY": "FAKE-dep-key-1"})
	if len(probs) > 0 {
		t.Fatal(probs)
	}
	c := &testClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	return NewDependencyHealth(st, c.now), c
}

func TestRecordedVerdictProjection(t *testing.T) {
	d, _ := newTestHealth(t)
	d.RecordDependency("reranker", wire.StateDown,
		"HTTPStatusError: refused by http://user:pw@host:1/rerank?k=v with FAKE-dep-key-1\x00")
	v, ok := d.cache.fresh("reranker")
	if !ok {
		t.Fatal("no verdict recorded")
	}
	c := v.check("reranker")
	if c.LatencyMS != nil || c.OK || c.State != wire.StateDown {
		t.Fatalf("check %+v", c)
	}
	want := "HTTPStatusError: refused by <url> with " + settings.Redacted + " [request path]"
	if *c.Detail != want {
		t.Fatalf("detail %q, want %q", *c.Detail, want)
	}
	for _, bad := range []string{"http", "host:1", "pw", "FAKE"} {
		if strings.Contains(*c.Detail, bad) {
			t.Errorf("detail carries %q", bad)
		}
	}
}

func TestRecordRefusesUnknownNamesAndStates(t *testing.T) {
	d, _ := newTestHealth(t)
	d.RecordDependency("vector", wire.StateDown, "x")
	d.RecordDependency("reranker", wire.StateDisabled, "x")
	d.RecordDependency("reranker", "bogus", "x")
	if len(d.cache.known) != 0 {
		t.Fatalf("recorded %v", d.cache.known)
	}
	var nilHealth *DependencyHealth
	nilHealth.RecordDependency("reranker", wire.StateOK, "x") // a nil cache is a no-op
	recordDependency(nil, "reranker", wire.StateOK, "x")      // and so is a nil recorder
}

// TestRecordOrdering: newest evidence wins whichever side produced it, and
// a recorded verdict has the probe's TTL.
func TestRecordOrdering(t *testing.T) {
	d, clk := newTestHealth(t)
	probes := 0
	op := func(context.Context) (string, string) { probes++; return wire.StateOK, "probe ok" }
	ctx := context.Background()
	if v := d.cache.probe(ctx, "reranker", op); v.state != wire.StateOK || probes != 1 {
		t.Fatalf("first probe %+v (%d)", v, probes)
	}
	clk.add(time.Second)
	d.RecordDependency("reranker", wire.StateDown, "RerankerHTTPError: reranker answered HTTP 500")
	if v := d.cache.probe(ctx, "reranker", op); v.state != wire.StateDown || !v.request || probes != 1 {
		t.Fatalf("a recorded failure must replace a fresh probe: %+v (%d probes)", v, probes)
	}
	clk.add(time.Second)
	d.RecordDependency("reranker", wire.StateOK, "last rerank call succeeded")
	if v := d.cache.probe(ctx, "reranker", op); v.state != wire.StateOK || !v.request || probes != 1 {
		t.Fatalf("a recorded success must replace a cached failure: %+v", v)
	}
	clk.add(VerdictTTL - time.Millisecond)
	if v := d.cache.probe(ctx, "reranker", op); !v.request || probes != 1 {
		t.Fatalf("a fresh recorded verdict must not be probed: %+v", v)
	}
	clk.add(time.Millisecond)
	if v := d.cache.probe(ctx, "reranker", op); v.request || probes != 2 {
		t.Fatalf("a stale recorded verdict must be probed: %+v (%d)", v, probes)
	}
}

// TestRecordNeverWaitsForAProbe: a probe in flight holds its name's lock;
// the request path's record must not wait for it.
func TestRecordNeverWaitsForAProbe(t *testing.T) {
	d, _ := newTestHealth(t)
	started, release := make(chan struct{}), make(chan struct{})
	done := make(chan verdict)
	go func() {
		done <- d.cache.probe(context.Background(), "reranker", func(context.Context) (string, string) {
			close(started)
			<-release
			return wire.StateDown, "probe down"
		})
	}()
	<-started
	recorded := make(chan struct{})
	go func() { d.RecordDependency("reranker", wire.StateOK, "last rerank call succeeded"); close(recorded) }()
	select {
	case <-recorded:
	case <-time.After(2 * time.Second):
		t.Fatal("RecordDependency waited for an in-flight probe")
	}
	close(release)
	<-done
	// The probe finished after the record: as in the reference, its result
	// is the newer evidence.
	if v, _ := d.cache.fresh("reranker"); v.state != wire.StateDown || v.request {
		t.Fatalf("after the probe: %+v", v)
	}
}
