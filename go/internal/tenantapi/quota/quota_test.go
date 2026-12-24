package quota

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestBoundedInFlightUnderConcurrency(t *testing.T) {
	const max, n = 4, 64
	l := New(max, 5*time.Second)
	var cur, peak atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rel, err := l.Acquire(context.Background(), "t")
			if err != nil {
				t.Error(err)
				return
			}
			c := cur.Add(1)
			for {
				p := peak.Load()
				if c <= p || peak.CompareAndSwap(p, c) {
					break
				}
			}
			time.Sleep(time.Millisecond)
			cur.Add(-1)
			rel()
		}()
	}
	wg.Wait()
	if p := peak.Load(); p > max || p < 1 {
		t.Fatalf("peak %d, max %d", p, max)
	}
	if len(l.keys) != 0 {
		t.Fatalf("entries leaked: %d", len(l.keys))
	}
}

func TestQueueWaitThenBusy(t *testing.T) {
	l := New(1, 50*time.Millisecond)
	rel, err := l.Acquire(context.Background(), "t")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := l.Acquire(context.Background(), "t"); !errors.Is(err, ErrBusy) {
		t.Fatalf("got %v", err)
	}
	if time.Since(start) < 45*time.Millisecond {
		t.Fatal("did not wait")
	}
	// other keys are independent
	r2, err := l.Acquire(context.Background(), "u")
	if err != nil {
		t.Fatal(err)
	}
	r2()
	rel()
	rel() // idempotent
	if l.InFlight("t") != 0 {
		t.Fatal("double release freed twice or leaked")
	}
}

func TestZeroWaitRefusesImmediately(t *testing.T) {
	l := New(1, 0)
	rel, _ := l.Acquire(context.Background(), "t")
	defer rel()
	if _, err := l.Acquire(context.Background(), "t"); !errors.Is(err, ErrBusy) {
		t.Fatal(err)
	}
}

func TestContextEndsWait(t *testing.T) {
	l := New(1, time.Minute)
	rel, _ := l.Acquire(context.Background(), "t")
	defer rel()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := l.Acquire(ctx, "t"); !errors.Is(err, ErrBusy) {
		t.Fatalf("deadline: %v", err)
	}
	ctx2, cancel2 := context.WithCancel(context.Background())
	cancel2()
	if _, err := l.Acquire(ctx2, "t"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel: %v", err)
	}
}

func TestUnlimited(t *testing.T) {
	l := New(0, 0)
	for i := 0; i < 100; i++ {
		if _, err := l.Acquire(context.Background(), "t"); err != nil {
			t.Fatal(err)
		}
	}
	if l.Enabled() {
		t.Fatal("enabled at 0")
	}
}
