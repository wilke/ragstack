package jobstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

// The databases that carry a Python case table.
var caseDBs = []string{"jobs_current.db", "jobs_wal_pending.db", "jobs_v0_5_0_migrated.db", "jobs_odd.db"}

// foreignDeviation: Python raised (a row it cannot decode) for a scoped,
// non-admin caller whose tenant is not the row's. Python decodes the row
// before scoping, so that caller learns the job exists (500); Go scopes on
// tenant_id first and answers exactly as for a missing job.
func foreignDeviation(t *testing.T, path string, c pyCase) bool {
	if c.OK || c.Admin || c.Tenant == nil {
		return false
	}
	rt, ok := rowTenant(t, path, c.JobID)
	return ok && (*c.Tenant == "" || rt != *c.Tenant)
}

// TestHTTPParity: for every route call in the table, Go's body is
// byte-identical to the body FastAPI renders for Python's answer; where
// Python raised, Go returns a *DecodeError (or, for a foreign caller, the
// "unknown" body: see foreignDeviation).
func TestHTTPParity(t *testing.T) {
	for label, dir := range fixtureDirs(t) {
		for _, name := range caseDBs {
			t.Run(label+"/"+name, func(t *testing.T) {
				path := copyFixture(t, dir, name)
				cs := loadCases(t, filepath.Join(dir, name+".cases.json"))
				s := openStore(t, path)
				ctx := context.Background()
				var n, dev int
				for _, c := range cs.HTTP {
					var got []byte
					var err error
					var what string
					switch c.Op {
					case "ingest_status":
						what = fmt.Sprintf("ingest_status(%q) as %s", c.JobID, c.Caller)
						var r wire.IngestResponse
						r, err = s.Get(ctx, c.JobID, CallerScope(*c.Tenant, c.Admin))
						if err == nil {
							got, err = wire.Marshal(r)
						}
					case "list_jobs":
						what = fmt.Sprintf("list_jobs(limit=%d)", c.Limit)
						var r wire.JobsResponse
						r, err = s.List(ctx, c.Limit)
						if err == nil {
							got, err = wire.Marshal(r)
						}
					default:
						t.Fatalf("unknown op %q", c.Op)
					}
					n++
					if !c.OK {
						if foreignDeviation(t, path, c) {
							dev++
							want, _ := wire.Marshal(wire.IngestResponse{JobID: c.JobID, Status: StatusUnknown})
							if err != nil || string(got) != string(want) {
								t.Errorf("%s: Python raised %s for a foreign caller; Go must answer "+
									"as for a missing job: %s, %v", what, c.Error, got, err)
							}
							continue
						}
						var de *DecodeError
						if !errors.As(err, &de) {
							t.Errorf("%s: Python raised %s; Go: %s, %v", what, c.Error, got, err)
						}
						continue
					}
					if err != nil {
						t.Errorf("%s: %v", what, err)
						continue
					}
					var want string
					if err := json.Unmarshal(c.Value, &want); err != nil {
						t.Fatal(err)
					}
					if string(got) != want {
						t.Errorf("%s:\n  go: %s\n  py: %s", what, got, want)
					}
				}
				if n == 0 {
					t.Fatal("no cases")
				}
				t.Logf("%d route calls, %d foreign-caller deviations", n, dev)
			})
		}
	}
}

// TestStoreParity: JobStore.get / item_counts / list_jobs, every scope.
func TestStoreParity(t *testing.T) {
	for label, dir := range fixtureDirs(t) {
		for _, name := range caseDBs {
			t.Run(label+"/"+name, func(t *testing.T) {
				path := copyFixture(t, dir, name)
				cs := loadCases(t, filepath.Join(dir, name+".cases.json"))
				s := openStore(t, path)
				ctx := context.Background()
				for _, c := range cs.Store {
					var got any
					var err error
					var what string
					switch c.Op {
					case "get":
						what = fmt.Sprintf("get(%q, scope=%s)", c.JobID, c.Scope)
						scope := Unscoped()
						if c.Tenant != nil {
							scope = CallerScope(*c.Tenant, c.Admin)
						}
						var j *Job
						j, err = s.GetJob(ctx, c.JobID, scope)
						if j != nil {
							got = j
						}
					case "item_counts":
						what = fmt.Sprintf("item_counts(%q)", c.JobID)
						var ic ItemCounts
						ic, err = s.ItemCounts(ctx, c.JobID)
						got = ic.Map()
					case "list_jobs":
						what = fmt.Sprintf("list_jobs(%d)", c.Limit)
						var js []Job
						js, err = s.ListJobs(ctx, c.Limit)
						got = js
					}
					if !c.OK {
						if foreignDeviation(t, path, c) {
							if err != nil || got != nil {
								t.Errorf("%s: foreign caller must see nothing: %v, %v", what, got, err)
							}
							continue
						}
						var de *DecodeError
						if !errors.As(err, &de) {
							t.Errorf("%s: Python raised %s; Go: %v, %v", what, c.Error, got, err)
						}
						continue
					}
					if err != nil {
						t.Errorf("%s: %v", what, err)
						continue
					}
					b, _ := json.Marshal(got)
					if got == nil {
						b = []byte("null")
					}
					if !jsonEqual(t, b, c.Value) {
						t.Errorf("%s:\n  go: %s\n  py: %s", what, b, c.Value)
					}
				}
			})
		}
	}
}

// TestCasesCoverEveryStatus guards the fixture itself: the table exercises
// every job status Python writes, both tenants, items with errors, an
// unstamped row and a graph job.
func TestCasesCoverEveryStatus(t *testing.T) {
	path := copyFixture(t, committedFixtures, "jobs_current.db")
	s := openStore(t, path)
	jobs, err := s.ListJobs(context.Background(), MaxLimit)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, j := range jobs {
		seen["status:"+j.Status] = true
		seen["tenant:"+j.TenantID] = true
		seen["kind:"+j.Kind] = true
		if j.Error == ErrorInterrupted {
			seen["interrupted"] = true
		}
		c, _ := s.ItemCounts(context.Background(), j.JobID)
		if c.Failed > 0 {
			seen["item-failed"] = true
		}
		if len(c.Other) > 0 {
			seen["item-other"] = true
		}
	}
	for _, want := range []string{"status:accepted", "status:running", "status:completed",
		"status:failed", "tenant:" + tenantA, "tenant:" + tenantB, "tenant:", "kind:graph",
		"interrupted", "item-failed", "item-other"} {
		if !seen[want] {
			t.Errorf("fixture lacks %s", want)
		}
	}
	if len(jobs) <= DefaultLimit {
		t.Errorf("fixture has %d jobs; it must exceed the default limit %d", len(jobs), DefaultLimit)
	}
	if !reflect.DeepEqual(jobs[0].ChunkIDs != nil, true) {
		t.Error("chunk_ids decoded nil")
	}
}
