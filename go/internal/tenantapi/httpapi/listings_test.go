package httpapi

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"testing"

	"github.com/ragstack/ragstack/internal/tenantapi/authn"
	"github.com/ragstack/ragstack/internal/tenantapi/authz"
	"github.com/ragstack/ragstack/internal/tenantapi/jobstore"
	"github.com/ragstack/ragstack/internal/tenantapi/lifecycle"
	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

// --- fakes that count every call ---------------------------------------------

type countingAuthz struct {
	mu    sync.Mutex
	calls int
	err   error
}

func (c *countingAuthz) Visible(context.Context, authz.Principal) (authz.Listing, error) {
	c.mu.Lock()
	c.calls++
	c.mu.Unlock()
	return authz.Listing{}, c.err
}

func (c *countingAuthz) ResolveRead(context.Context, authz.Principal, *string) (authz.Decision, error) {
	c.mu.Lock()
	c.calls++
	c.mu.Unlock()
	return authz.Decision{}, c.err
}

type countingGate struct{ calls int }

func (g *countingGate) Check(context.Context, string, bool) (lifecycle.Decision, error) {
	g.calls++
	return lifecycle.Decision{Allow: true}, nil
}

type countingStores struct{ calls int }

func (s *countingStores) VectorCounter(authz.Collection) (CountVector, error) {
	s.calls++
	return nil, errors.New("not reached")
}
func (s *countingStores) TextCounter(authz.Collection) (CountText, error) {
	s.calls++
	return nil, errors.New("not reached")
}
func (s *countingStores) TextLister(authz.Collection) (ListText, error) {
	s.calls++
	return nil, errors.New("not reached")
}

type noDescribe struct{}

func (noDescribe) Describe(authz.Collection) (wire.CollectionInfo, error) {
	return wire.CollectionInfo{}, errors.New("not reached")
}

type countingJobs struct {
	gets, lists int
	scopes      []jobstore.Scope
	ids         []string
	limits      []int
	err         error
}

func (j *countingJobs) Get(_ context.Context, id string, s jobstore.Scope) (wire.IngestResponse, error) {
	j.gets++
	j.scopes = append(j.scopes, s)
	j.ids = append(j.ids, id)
	return wire.IngestResponse{JobID: id, Status: jobstore.StatusUnknown}, j.err
}

func (j *countingJobs) List(_ context.Context, limit int) (wire.JobsResponse, error) {
	j.lists++
	j.limits = append(j.limits, limit)
	return wire.JobsResponse{}, j.err
}

type listingFixture struct {
	az     *countingAuthz
	gate   *countingGate
	stores *countingStores
	jobs   *countingJobs
}

func newListingServer(t *testing.T, p authn.Principal) (http.Handler, *listingFixture) {
	t.Helper()
	f := &listingFixture{az: &countingAuthz{}, gate: &countingGate{}, stores: &countingStores{}, jobs: &countingJobs{}}
	hs, err := ListingHandlers(ListingOptions{Authz: f.az, Gate: f.gate, Stores: f.stores,
		Describe: noDescribe{}, Jobs: f.jobs, MaxListLimit: 500})
	if err != nil {
		t.Fatal(err)
	}
	h, _ := newServer(t, Options{Authenticator: fixedAuth{p}, Handlers: hs})
	return h, f
}

// The job poll's scope is the authenticated principal's, whatever the
// request carries.
func TestIngestStatusScopeIsThePrincipals(t *testing.T) {
	for _, p := range []authn.Principal{
		{Tenant: "alice", Role: authn.RoleUser},
		{Tenant: "root", Role: authn.RoleAdmin},
		{Tenant: "", Role: authn.RoleUser},
	} {
		h, f := newListingServer(t, p)
		for _, target := range []string{"/v1/ingest/j1", "/v1/ingest/j1?tenant=bob&admin=true&is_admin=1",
			"/v1/ingest/j%201"} {
			rec := do(h, "GET", target, nil, map[string]string{"X-Tenant": "bob", "X-Role": "admin"})
			if rec.Code != 200 {
				t.Fatalf("%s: %d %s", target, rec.Code, rec.Body.String())
			}
		}
		want := jobstore.CallerScope(p.Tenant, p.Role == authn.RoleAdmin)
		for i, s := range f.jobs.scopes {
			if s != want {
				t.Errorf("%s: call %d scope %+v, want %+v", p.Tenant, i, s, want)
			}
		}
		if f.jobs.ids[2] != "j 1" {
			t.Errorf("decoded id %q", f.jobs.ids[2])
		}
	}
}

// An escaped "/" in the id is not a route (Starlette decodes before it
// matches); nothing is read.
func TestIngestStatusEscapedSlash(t *testing.T) {
	h, f := newListingServer(t, authn.Principal{Tenant: "alice", Role: authn.RoleUser})
	rec := do(h, "GET", "/v1/ingest/a%2Fb", nil, nil)
	wantBody(t, rec, 404, `{"detail":"Not Found"}`)
	if f.jobs.gets != 0 {
		t.Errorf("job store read %d times", f.jobs.gets)
	}
}

// GET /v1/jobs: the role first, then the limit, then the store.
func TestListJobsAdminOnly(t *testing.T) {
	h, f := newListingServer(t, authn.Principal{Tenant: "alice", Role: authn.RoleUser})
	for _, target := range []string{"/v1/jobs", "/v1/jobs?limit=0", "/v1/jobs?limit=5&role=admin"} {
		wantBody(t, do(h, "GET", target, nil, nil), 403, `{"detail":"insufficient role for this resource"}`)
	}
	if f.jobs.lists != 0 || f.jobs.gets != 0 {
		t.Errorf("job store read: %d lists, %d gets", f.jobs.lists, f.jobs.gets)
	}

	h, f = newListingServer(t, authn.Principal{Tenant: "root", Role: authn.RoleAdmin})
	for target, status := range map[string]int{"/v1/jobs?limit=0": 422, "/v1/jobs?limit=101": 422,
		"/v1/jobs?limit=x": 422, "/v1/jobs": 200, "/v1/jobs?limit=%201%20": 200, "/v1/jobs?limit=100": 200} {
		if rec := do(h, "GET", target, nil, nil); rec.Code != status {
			t.Errorf("%s: %d %s", target, rec.Code, rec.Body.String())
		}
	}
	if f.jobs.lists != 3 {
		t.Errorf("lists %d (limits %v)", f.jobs.lists, f.jobs.limits)
	}
}

func TestJobStoreErrors(t *testing.T) {
	for name, c := range map[string]struct {
		err    error
		status int
		body   string
	}{
		"unavailable": {&jobstore.UnavailableError{Source: "sqlite:x", Err: errors.New("locked")}, 503,
			`{"detail":"job store unavailable"}`},
		"undecodable row": {&jobstore.DecodeError{Source: "sqlite:x", JobID: "j", Column: "chunk_ids", Reason: "r"}, 500,
			`{"detail":"Internal Server Error"}`},
		"other": {errors.New("boom"), 500, `{"detail":"Internal Server Error"}`},
	} {
		t.Run(name, func(t *testing.T) {
			h, f := newListingServer(t, authn.Principal{Tenant: "root", Role: authn.RoleAdmin})
			f.jobs.err = c.err
			wantBody(t, do(h, "GET", "/v1/jobs", nil, nil), c.status, c.body)
			wantBody(t, do(h, "GET", "/v1/ingest/j", nil, nil), c.status, c.body)
		})
	}
}

// An authorization failure ends the listing before any gate or store call,
// with the authorization error's own status.
func TestListingAuthzFailureReachesNothing(t *testing.T) {
	for name, err := range map[string]error{
		"unavailable": &authz.Error{Status: 503, Detail: authz.DetailRegistryUnavailable},
		"no access":   &authz.Error{Status: 404, Detail: "no collection is accessible to this caller"},
	} {
		t.Run(name, func(t *testing.T) {
			h, f := newListingServer(t, authn.Principal{Tenant: "alice", Role: authn.RoleUser})
			f.az.err = err
			ae := err.(*authz.Error)
			for _, target := range []string{"/v1/collections", "/v1/documents", "/v1/documents?cursor=!!!"} {
				rec := do(h, "GET", target, nil, nil)
				if rec.Code != ae.Status {
					t.Errorf("%s: %d %s", target, rec.Code, rec.Body.String())
				}
			}
			if f.gate.calls != 0 || f.stores.calls != 0 {
				t.Errorf("gate %d, stores %d", f.gate.calls, f.stores.calls)
			}
		})
	}
}

// queryInt against pydantic-core's int parsing of a query string under
// Query(ge=1, le=1000), as recorded from FastAPI.
func TestQueryIntMatchesPydantic(t *testing.T) {
	ok := map[string]int{"5": 5, "+5": 5, " 5": 5, "5 ": 5, "05": 5, "5.0": 5, "5_0": 50, "\n5": 5,
		"1_000": 1000, "1000.0": 1000, "\t\v5": 5, "5.00": 5, "1_0.0": 10, "\u20005": 5, "\u00a05": 5,
		"5\u3000": 5, "\u00855": 5, "\r5": 5, "0005": 5, "0_5": 5}
	for in, want := range ok {
		if got, fe := queryInt("limit", in, 1, 1000); fe != nil || got != want {
			t.Errorf("%q: %d %v, want %d", in, got, fe, want)
		}
	}
	bad := map[string]string{
		"5.5": "int_parsing", "1e1": "int_parsing", "0x10": "int_parsing", "\u0665": "int_parsing",
		"": "int_parsing", "abc": "int_parsing", "true": "int_parsing", "5\x00": "int_parsing",
		"\uff15": "int_parsing", "1e3": "int_parsing", "_5": "int_parsing", "5_": "int_parsing",
		"5__0": "int_parsing", "5.": "int_parsing", ".5": "int_parsing", "+-5": "int_parsing",
		"5.0_0": "int_parsing", "\x1c5": "int_parsing", "\x1f5": "int_parsing", "-": "int_parsing",
		"+": "int_parsing", "5.0.0": "int_parsing", "5 .0": "int_parsing", "5. ": "int_parsing",
		"5e0": "int_parsing", "+_5": "int_parsing", "5_.0": "int_parsing", "5._0": "int_parsing",
		"\u200b5": "int_parsing", "\ufeff5": "int_parsing", "\u180e5": "int_parsing",
		"5.000000000000000000001": "int_parsing",
		"-0":                      "greater_than_equal", "0": "greater_than_equal", "-5": "greater_than_equal",
		"-0.0": "greater_than_equal", "00": "greater_than_equal", "+0": "greater_than_equal",
		"-99999999999999999999999": "greater_than_equal",
		"1001":                     "less_than_equal", "99999999999999999999999": "less_than_equal",
		"1_000_000": "less_than_equal", "99999999999999999999999.0": "less_than_equal",
	}
	for in, want := range bad {
		if _, fe := queryInt("limit", in, 1, 1000); fe == nil || fe.Type != want {
			t.Errorf("%q: %+v, want %s", in, fe, want)
		}
	}
}
