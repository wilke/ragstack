package jobstore

import (
	"context"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ragstack/ragstack/internal/tenantapi/sqliteread"
)

// TestCancelledReadsLeaveNoDescriptor: reads whose request context is
// cancelled at random points leave, once they have settled, no descriptor of
// the database family open in this process and no connection counted by the
// gate. (A read on the request's own context could leave the connection's
// files, and its POSIX locks, open after Close.) Copied from aclstore's.
func TestCancelledReadsLeaveNoDescriptor(t *testing.T) {
	path := copyFixture(t, committedFixtures, "jobs_current.db")
	ids := loadCases(t, filepath.Join(committedFixtures, "jobs_current.db.cases.json")).JobIDs
	if len(ids) == 0 {
		t.Fatal("no job ids in the fixture's cases")
	}
	s := openStore(t, path)
	cancelStorm(t, 2000, func(ctx context.Context, i int) error {
		if i%2 == 0 {
			_, err := s.List(ctx, 50)
			return err
		}
		_, err := s.Get(ctx, ids[i%len(ids)], Unscoped())
		return err
	})
	assertSettled(t, path)
}

// cancelStorm runs reads calls of read from 16 goroutines, each on a
// context cancelled after a random delay of up to twice the time an
// uncancelled read takes here (measured first, so the cancellations land
// inside the reads also under -race).
func cancelStorm(t *testing.T, reads int, read func(context.Context, int) error) {
	t.Helper()
	const workers = 16
	var mu sync.Mutex
	var ok, cancelled int
	var wg sync.WaitGroup
	run := func(n int, cancelAfter func(*rand.Rand) time.Duration) time.Duration {
		jobs := make(chan int)
		start := time.Now()
		for w := 0; w < workers; w++ {
			wg.Add(1)
			go func(seed int64) {
				defer wg.Done()
				rng := rand.New(rand.NewSource(seed))
				for i := range jobs {
					ctx, cancel := context.WithCancel(context.Background())
					var tm *time.Timer
					if cancelAfter != nil {
						tm = time.AfterFunc(cancelAfter(rng), cancel)
					}
					err := read(ctx, i)
					if tm != nil {
						tm.Stop()
					}
					cancel()
					mu.Lock()
					switch {
					case err == nil:
						ok++
					case ctx.Err() != nil && cancelAfter != nil:
						cancelled++
					default:
						t.Errorf("read %d: %v", i, err)
					}
					mu.Unlock()
				}
			}(int64(w))
		}
		for i := 0; i < n; i++ {
			jobs <- i
		}
		close(jobs)
		wg.Wait()
		return time.Since(start) * workers / time.Duration(n)
	}
	per := run(4*workers, nil)
	ok = 0
	span := int64(2 * per)
	run(reads, func(rng *rand.Rand) time.Duration { return time.Duration(rng.Int63n(span + 1)) })
	t.Logf("%d reads (one uncancelled read: %v): %d completed, %d cancelled", reads, per, ok, cancelled)
}

// assertSettled waits (bounded) for the background reads to end, then
// requires no open descriptor of path's family and a gate count of 0.
func assertSettled(t *testing.T, path string) {
	t.Helper()
	fam := sqliteread.FamilyOf(path)
	var fds []string
	var st sqliteread.GateStats
	deadline := time.Now().Add(sqliteread.ReadTimeout + 5*time.Second)
	for {
		fds, st = familyFDs(t, path), fam.Stats()
		if (len(fds) == 0 && st.Conns == 0) || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(fds) != 0 || st.Conns != 0 || st.Open != 0 {
		n := len(fds)
		if n > 8 {
			fds = fds[:8]
		}
		t.Fatalf("after the reads settled: %d descriptors of the family open (first: %v), gate %+v", n, fds, st)
	}
}

// familyFDs lists this process's descriptors of path, -wal, -shm, -journal.
func familyFDs(t *testing.T, path string) []string {
	t.Helper()
	ents, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skipf("SKIPPED: no /proc/self/fd: %v", err)
	}
	var out []string
	for _, e := range ents {
		target, err := os.Readlink(filepath.Join("/proc/self/fd", e.Name()))
		if err != nil {
			continue
		}
		target = strings.TrimSuffix(target, " (deleted)")
		for _, suf := range []string{"", "-wal", "-shm", "-journal"} {
			if target == path+suf {
				out = append(out, e.Name()+"->"+target)
			}
		}
	}
	return out
}
