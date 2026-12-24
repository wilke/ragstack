package jobstore

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

// fixtureJobs returns the jobs of the committed current fixture by tenant.
func fixtureJobs(t *testing.T, s *Store) map[string][]Job {
	t.Helper()
	jobs, err := s.ListJobs(context.Background(), MaxLimit)
	if err != nil {
		t.Fatal(err)
	}
	by := map[string][]Job{}
	for _, j := range jobs {
		by[j.TenantID] = append(by[j.TenantID], j)
	}
	return by
}

// TestForeignIsIndistinguishableFromMissing: for every job, every non-admin
// caller that does not own it gets byte-for-byte the body a job id that
// does not exist gets (with the same id echoed), and the same nil error.
func TestForeignIsIndistinguishableFromMissing(t *testing.T) {
	s := openStore(t, copyFixture(t, committedFixtures, "jobs_current.db"))
	ctx := context.Background()
	empty := NewMemory(nil, nil, quietLog())
	callers := []Scope{CallerScope(tenantA, false), CallerScope(tenantB, false),
		CallerScope(tenantOther, false), CallerScope("", false), {},
		CallerScope(strings.ToUpper(tenantA), false), CallerScope(tenantA+" ", false)}
	checked := 0
	for owner, jobs := range fixtureJobs(t, s) {
		for _, j := range jobs {
			want, err := empty.Get(ctx, j.JobID, CallerScope(tenantA, false))
			if err != nil {
				t.Fatal(err)
			}
			wantB, _ := wire.Marshal(want)
			for _, sc := range callers {
				if sc.tenant == owner && owner != "" {
					continue
				}
				got, err := s.Get(ctx, j.JobID, sc)
				gotB, _ := wire.Marshal(got)
				if err != nil || !bytes.Equal(gotB, wantB) {
					t.Errorf("job %s of %q seen by %q: %s, %v; want %s", j.JobID, owner, sc.tenant,
						gotB, err, wantB)
				}
				if job, err := s.GetJob(ctx, j.JobID, sc); job != nil || err != nil {
					t.Errorf("GetJob leaked %s to %q: %v %v", j.JobID, sc.tenant, job, err)
				}
				checked++
			}
		}
	}
	if checked < 100 {
		t.Fatalf("only %d checks", checked)
	}
}

// TestOwnerAndAdmin: the owner sees its job; an admin of any tenant sees
// every job, the unstamped legacy row included, and each such read is
// logged; Unscoped sees all and is not logged; an owner's read is not logged.
func TestOwnerAndAdmin(t *testing.T) {
	var logBuf bytes.Buffer
	path := copyFixture(t, committedFixtures, "jobs_current.db")
	s, err := Open(context.Background(), Config{Backend: "sqlite", SQLitePath: path,
		Logger: slog.New(slog.NewTextHandler(&logBuf, nil))})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	by := fixtureJobs(t, s)
	if len(by[""]) == 0 || len(by[tenantA]) == 0 || len(by[tenantB]) == 0 {
		t.Fatalf("fixture tenants: %v", len(by))
	}
	logBuf.Reset()
	for owner, jobs := range by {
		for _, j := range jobs {
			if owner != "" {
				if got, _ := s.Get(ctx, j.JobID, CallerScope(owner, false)); got.Status != j.Status {
					t.Errorf("owner %q: %s", owner, got.Status)
				}
			}
			if got, _ := s.GetJob(ctx, j.JobID, Unscoped()); got == nil {
				t.Errorf("unscoped: %s not found", j.JobID)
			}
		}
	}
	if strings.Contains(logBuf.String(), "admin-bypass") {
		t.Errorf("owner or unscoped reads were logged as bypass: %s", logBuf.String())
	}
	legacy := by[""][0]
	for _, sc := range []Scope{CallerScope(tenantOther, true), CallerScope("", true)} {
		logBuf.Reset()
		got, err := s.Get(ctx, legacy.JobID, sc)
		if err != nil || got.Status != legacy.Status {
			t.Errorf("admin %q on the legacy row: %+v %v", sc.tenant, got, err)
		}
		if !strings.Contains(logBuf.String(), "jobstore admin-bypass") ||
			!strings.Contains(logBuf.String(), legacy.JobID) {
			t.Errorf("admin bypass not logged: %q", logBuf.String())
		}
	}
	logBuf.Reset()
	if got, _ := s.Get(ctx, "no-such-job", CallerScope(tenantOther, true)); got.Status != StatusUnknown {
		t.Errorf("admin on a missing job: %+v", got)
	}
	if strings.Contains(logBuf.String(), "admin-bypass") {
		t.Error("a bypass was logged for a job that does not exist (Python logs only for a row)")
	}
}

func TestMemoryStore(t *testing.T) {
	jobs := []Job{
		{JobID: "j1", Status: StatusCompleted, TenantID: "t", ChunkIDs: []string{"a", "b"}},
		{JobID: "j2", Status: StatusRunning, TenantID: "u", CollectionID: "c"},
		{JobID: "j3", Status: StatusAccepted},
	}
	items := []MemoryItem{{"j2", "i1", ItemPending}, {"j2", "i2", StatusFailed}, {"j2", "i3", "skipped"}}
	s := NewMemory(jobs, items, quietLog())
	ctx := context.Background()
	got, err := s.List(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := wire.Marshal(got)
	want := `{"jobs":[{"job_id":"j3","status":"accepted","source":"","error":"","chunks":0,` +
		`"items":{"pending":0,"completed":0,"failed":0},"warnings":[]},{"job_id":"j2",` +
		`"status":"running","source":"","error":"","chunks":0,"items":{"pending":1,` +
		`"completed":0,"failed":1},"warnings":[]}]}`
	if string(b) != want {
		t.Errorf("list:\n%s\n%s", b, want)
	}
	r, _ := s.Get(ctx, "j2", CallerScope("u", false))
	b, _ = wire.Marshal(r)
	if want := `{"job_id":"j2","status":"running","chunk_ids":[],"items":{"total":3,"completed":0,` +
		`"failed":1,"pending":1},"collection":"c","warnings":[]}`; string(b) != want {
		t.Errorf("get:\n%s\n%s", b, want)
	}
	if r, _ := s.Get(ctx, "j3", CallerScope("", false)); r.Status != StatusUnknown {
		t.Errorf("legacy row served to tenant \"\": %+v", r)
	}
	if r, _ := s.Get(ctx, "j1", Scope{}); r.Status != StatusUnknown {
		t.Errorf("zero Scope saw a job: %+v", r)
	}
}
