package registry

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// writeAtomic replaces path the way write_json_file does (temp + rename).
func writeAtomic(t *testing.T, path string, data []byte) {
	t.Helper()
	tmp := path + ".go.tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

// fixtureRows returns the Python-written registry.json rows.
func fixtureRows(t *testing.T) []any {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(committedFixtures, "registry.json"))
	if err != nil {
		t.Fatal(err)
	}
	var rows []any
	if err := json.Unmarshal(b, &rows); err != nil {
		t.Fatal(err)
	}
	return rows
}

func marshal(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func openJSON(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(context.Background(), Config{Backend: "json", CollectionsFile: path, Logger: quietLog()})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestReloadOnChangeAndLastGoodOnFailure(t *testing.T) {
	ctx := context.Background()
	rows := fixtureRows(t)
	path := filepath.Join(t.TempDir(), "registry.json")
	writeAtomic(t, path, marshal(t, rows[:2]))
	s := openJSON(t, path)
	first := s.LastGood()
	if first.Len() != 2 {
		t.Fatalf("%d entries", first.Len())
	}
	// Unchanged token: no reload, same snapshot object.
	if err := s.Refresh(ctx); err != nil || s.LastGood() != first {
		t.Fatalf("an unchanged file was reloaded (%v)", err)
	}
	// A new row: published as a whole new snapshot.
	writeAtomic(t, path, marshal(t, rows[:3]))
	if err := s.Refresh(ctx); err != nil || s.LastGood().Len() != 3 {
		t.Fatalf("reload: %v, %d entries", err, s.LastGood().Len())
	}
	good := s.LastGood()
	// A torn / broken file: the reload fails, the last good snapshot stays.
	writeAtomic(t, path, []byte(`[{"id": "x", `))
	if err := s.Refresh(ctx); err == nil {
		t.Fatal("a broken registry reloaded")
	}
	if s.LastGood() != good {
		t.Fatal("a failed reload replaced the snapshot")
	}
	st := s.Status()
	if st.LastError == "" || st.Entries != 3 {
		t.Errorf("status after failure: %+v", st)
	}
	// A row Python would reject (a duplicate physical store) is a failure too.
	dup := map[string]any{}
	for k, v := range rows[0].(map[string]any) {
		dup[k] = v
	}
	dup["id"] = "alias-of-minimal"
	writeAtomic(t, path, marshal(t, append(append([]any{}, rows[:3]...), dup)))
	if err := s.Refresh(ctx); err == nil || !strings.Contains(err.Error(), "both serve") {
		t.Fatalf("alias accepted: %v", err)
	}
	if s.LastGood() != good {
		t.Fatal("an invalid registry replaced the snapshot")
	}
	// Recovery.
	writeAtomic(t, path, marshal(t, rows))
	if err := s.Refresh(ctx); err != nil || s.LastGood().Len() != 4 || s.Status().LastError != "" {
		t.Fatalf("recovery: %v %+v", err, s.Status())
	}
	// The lifecycle sidecar alone moves the token too.
	writeAtomic(t, path+".lifecycle.json", []byte(`{"minimal": {"state": "dormant"}}`))
	if err := s.Refresh(ctx); err != nil {
		t.Fatal(err)
	}
	if e, _ := s.LastGood().Get("minimal"); e.State != StateDormant {
		t.Errorf("sidecar change not seen: %q", e.State)
	}
}

func TestDuplicateIDsRefused(t *testing.T) {
	rows := fixtureRows(t)
	path := filepath.Join(t.TempDir(), "registry.json")
	writeAtomic(t, path, marshal(t, []any{rows[0], rows[0]}))
	_, err := Open(context.Background(), Config{Backend: "json", CollectionsFile: path, Logger: quietLog()})
	if err == nil || !strings.Contains(err.Error(), "duplicate collection id") {
		t.Fatalf("got %v", err)
	}
}

func TestLookupRefreshesOnMiss(t *testing.T) {
	rows := fixtureRows(t)
	path := filepath.Join(t.TempDir(), "registry.json")
	writeAtomic(t, path, marshal(t, rows[:1]))
	s := openJSON(t, path)
	if _, ok, _ := s.Lookup(context.Background(), "full"); ok {
		t.Fatal("found before it exists")
	}
	writeAtomic(t, path, marshal(t, rows[:2])) // "Python created a collection"
	if e, ok, _ := s.Lookup(context.Background(), "full"); !ok || e.ID != "full" {
		t.Fatal("a lookup did not see a registry written before it")
	}
	// The pointer name never triggers a read and never resolves.
	if _, ok, _ := s.Lookup(context.Background(), ReservedID); ok {
		t.Error("'default' resolved")
	}
	// Unknown ids cost no read once the token is settled: a caller cannot
	// make this process read the registry by asking for ids that do not
	// exist.
	settle(t, s)
	before := s.Stats()
	for i := 0; i < 1000; i++ {
		if _, ok, err := s.Lookup(context.Background(), fmt.Sprintf("nope-%d", i)); ok || err != nil {
			t.Fatalf("unknown id: ok=%v err=%v", ok, err)
		}
	}
	after := s.Stats()
	if after.Loads != before.Loads || after.Unchanged-before.Unchanged != 1000 {
		t.Errorf("1000 unknown-id lookups: %d reads, %d answered by the token",
			after.Loads-before.Loads, after.Unchanged-before.Unchanged)
	}
	// And the very next write is still seen at once.
	writeAtomic(t, path, marshal(t, rows[:3]))
	if _, ok, _ := s.Lookup(context.Background(), "empties"); !ok {
		t.Error("a write after 1000 misses was not seen")
	}
}

// settle waits until the store's token is settled (token.go): the files
// have been quiet for the margin and one check has sampled them since.
func settle(t *testing.T, s *Store) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		time.Sleep(settleMargin + 20*time.Millisecond)
		if _, err := s.Snapshot(); err != nil {
			t.Fatal(err)
		}
		if s.cur.Load().settled {
			return
		}
	}
	t.Fatal("the token never settled")
}

func TestRunReloadsOnInterval(t *testing.T) {
	rows := fixtureRows(t)
	path := filepath.Join(t.TempDir(), "registry.json")
	writeAtomic(t, path, marshal(t, rows[:1]))
	s, err := Open(context.Background(), Config{Backend: "json", CollectionsFile: path,
		ReloadInterval: 20 * time.Millisecond, Logger: quietLog()})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	writeAtomic(t, path, marshal(t, rows))
	deadline := time.Now().Add(5 * time.Second)
	for s.LastGood().Len() != 4 {
		if time.Now().After(deadline) {
			t.Fatal("Run never reloaded")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
}

// TestSnapshotReadsDuringReload exercises the atomic swap under -race:
// readers see either the old or the new snapshot, each complete.
func TestSnapshotReadsDuringReload(t *testing.T) {
	rows := fixtureRows(t)
	path := filepath.Join(t.TempDir(), "registry.json")
	writeAtomic(t, path, marshal(t, rows[:2]))
	s := openJSON(t, path)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				snap := s.LastGood()
				if n := snap.Len(); n != 2 && n != 4 {
					t.Errorf("half-read snapshot: %d entries", n)
					return
				}
				for i := range snap.Entries() {
					if _, ok := snap.Get(snap.Entries()[i].ID); !ok {
						t.Error("index and entries disagree")
						return
					}
				}
			}
		}()
	}
	for i := 0; i < 50; i++ {
		n := 2
		if i%2 == 0 {
			n = 4
		}
		writeAtomic(t, path, marshal(t, rows[:n]))
		if err := s.Refresh(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	close(stop)
	wg.Wait()
}

func TestSQLiteReplacedDeletedAndDowngraded(t *testing.T) {
	ctx := context.Background()
	tmp := copyFixture(t, committedFixtures, "sqlite_current.db", "sqlite_empty.db", "sqlite_v1_6_26.db")
	path := filepath.Join(tmp, "sqlite_current.db")
	s := openSQLiteStore(t, path)
	if s.LastGood().Len() != 4 {
		t.Fatalf("%d entries", s.LastGood().Len())
	}
	// A restore replaces the file: Go follows the new inode.
	if err := os.Rename(filepath.Join(tmp, "sqlite_empty.db"), path); err != nil {
		t.Fatal(err)
	}
	if err := s.Refresh(ctx); err != nil || s.LastGood().Len() != 0 {
		t.Fatalf("replaced file: %v, %d entries", err, s.LastGood().Len())
	}
	empty := s.LastGood()
	// An older shape put in place: refused, last good kept.
	if err := os.Rename(filepath.Join(tmp, "sqlite_v1_6_26.db"), path); err != nil {
		t.Fatal(err)
	}
	if err := s.Refresh(ctx); err == nil || s.LastGood() != empty {
		t.Fatalf("legacy shape: %v", err)
	}
	// Deleted: refused, last good kept.
	os.Remove(path)
	if err := s.Refresh(ctx); err == nil || s.LastGood() != empty {
		t.Fatalf("deleted: %v", err)
	}
	if _, err := os.Stat(path); err == nil {
		t.Error("a refresh recreated the deleted database")
	}
}

func TestJSONSharedLockWaitsForWriter(t *testing.T) {
	tmp := copyFixture(t, committedFixtures, "registry.json")
	path := filepath.Join(tmp, "registry.json")
	lock, err := os.OpenFile(path+".lock", os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	src := &jsonSource{path: path, log: quietLog(), lockWait: 50 * time.Millisecond}
	if err := flockEx(lock); err != nil {
		t.Fatal(err)
	}
	if _, err := src.Load(context.Background()); err == nil || !strings.Contains(err.Error(), "shared lock") {
		t.Fatalf("read under a writer's exclusive lock: %v", err)
	}
	if err := flockUn(lock); err != nil {
		t.Fatal(err)
	}
	if entries, err := src.Load(context.Background()); err != nil || len(entries) != 4 {
		t.Fatalf("after unlock: %v", err)
	}
}
