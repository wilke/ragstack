package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ragstack/ragstack/internal/tenantapi/httpapi"
	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

// Who may call the five routes, by principal kind: an admin key, a user key,
// a confined user key, a service account's key, an unknown key, none.
func TestAdminRouteAccess(t *testing.T) {
	g := loadAdminGolden(t)
	a := newAdminApp(t, g, "full", nil)
	want := map[string]map[string]int{
		"/v1/config":        {"admin": 200, "alice": 403, "carol": 403, "svc": 403, "nobody": 401, "": 401},
		"/v1/health/deep":   {"admin": 200, "alice": 403, "carol": 403, "svc": 403, "nobody": 401, "": 401},
		"/v1/stats/models":  {"admin": 200, "alice": 403, "carol": 403, "svc": 403, "nobody": 401, "": 401},
		"/v1/stats/stores":  {"admin": 200, "alice": 200, "carol": 200, "svc": 200, "nobody": 401, "": 401},
		"/v1/stats/tenants": {"admin": 200, "alice": 200, "carol": 200, "svc": 200, "nobody": 401, "": 401},
	}
	for path, byWho := range want {
		for who, code := range byWho {
			rec := a.get(path, who)
			if rec.Code != code {
				t.Errorf("%s as %q: %d, want %d", path, who, rec.Code, code)
			}
			if code == 403 && rec.Body.String() != `{"detail":"`+httpapi.DetailInsufficientRole+`"}` {
				t.Errorf("%s as %q: 403 body %s", path, who, rec.Body.String())
			}
		}
	}
	// The role is the key's, never anything the request says.
	req := httptest.NewRequest(http.MethodGet, "/v1/config", nil)
	req.Header.Set("X-API-Key", g.Keys["alice"])
	for _, h := range []string{"X-Role", "X-Ragstack-Role", "X-Forwarded-User", "X-Tenant"} {
		req.Header.Set(h, "admin")
	}
	rec := httptest.NewRecorder()
	a.Handler.ServeHTTP(rec, req)
	if rec.Code != 403 {
		t.Errorf("role headers: %d", rec.Code)
	}
	// policy (the TENANT_COLLECTIONS map names other tenants): admin only.
	for who, wantPolicy := range map[string]bool{"admin": true, "alice": false, "carol": false, "svc": false} {
		var body map[string]any
		_ = json.Unmarshal(a.get("/v1/stats/tenants", who).Body.Bytes(), &body)
		if (body["policy"] != nil) != wantPolicy {
			t.Errorf("tenants as %s: policy %v", who, body["policy"])
		}
	}
}

// A count that fails makes its store unavailable (no partial sum), and a
// panicking store client is a null cell, not a crash or a 500.
func TestStatsCountFailuresDegrade(t *testing.T) {
	g := loadAdminGolden(t)
	a := newAdminApp(t, g, "full", nil)
	a.w.failV = true
	a.w.panicT = true
	rec := a.get("/v1/stats/stores", "alice")
	var st wire.StoreStatsResponse
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &st) != nil {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	if st.Vector.Available || st.Vector.Count != nil || st.Text.Available || st.Text.Count != nil {
		t.Errorf("degraded legs: %+v %+v", st.Vector, st.Text)
	}
	rec = a.get("/v1/stats/tenants", "alice")
	if rec.Code != 200 || strings.Contains(rec.Body.String(), `"vector_count":1`) {
		t.Errorf("tenants: %d %s", rec.Code, rec.Body.String())
	}
}

// Counts never run more than httpapi.AdminFanOut at once, and a count that
// outlives httpapi.CountsDeadline is unavailable.
func TestStatsCountFanOutIsBounded(t *testing.T) {
	g := loadAdminGolden(t)
	a := newAdminApp(t, g, "full", nil)
	a.w.delay = 20 * time.Millisecond
	rec := a.get("/v1/stats/tenants", "admin") // rows x collections x 2 legs
	if rec.Code != 200 {
		t.Fatal(rec.Code)
	}
	a.w.mu.Lock()
	max, calls := a.w.max, a.w.calls
	a.w.mu.Unlock()
	if calls <= httpapi.AdminFanOut || max > httpapi.AdminFanOut {
		t.Errorf("%d calls, at most %d at once (bound %d)", calls, max, httpapi.AdminFanOut)
	}
}

// Deep health: nine checks in Python's order; a dependency that never
// answers is "down" within the probe bound, the body is still a 200, and
// a second poll inside the verdict TTL runs no probe.
func TestHealthDeepBoundsAndOrder(t *testing.T) {
	var hits atomic.Int32
	hang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		<-r.Context().Done()
	}))
	defer hang.Close()
	g := loadAdminGolden(t)
	a := newAdminApp(t, g, "full", map[string]string{"LLM_ENDPOINT": hang.URL + "/llm"})
	start := time.Now()
	rec := a.get("/v1/health/deep", "admin")
	took := time.Since(start)
	if rec.Code != 200 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	if took > httpapi.ProbeTimeout+time.Second {
		t.Errorf("took %v with a hanging dependency (bound %v)", took, httpapi.ProbeTimeout)
	}
	var body wire.DeepHealthResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	order := []string{"vector", "text", "graph", "jobstore", "reranker", "embedder", "llm", "ingest_engine", "doi_resolver"}
	for i, c := range body.Checks {
		if i >= len(order) || c.Name != order[i] {
			t.Fatalf("check %d is %q", i, c.Name)
		}
	}
	llm := body.Checks[6]
	if llm.State != wire.StateDown || llm.OK || llm.Detail == nil || *llm.Detail != "TimeoutError: no answer within 3s" {
		t.Errorf("llm: %+v %v", llm, *llm.Detail)
	}
	if body.Status != "degraded" {
		t.Errorf("status %s", body.Status)
	}
	// Cached: concurrent pollers inside the TTL share the verdict.
	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); a.get("/v1/health/deep", "admin") }()
	}
	wg.Wait()
	if n := hits.Load(); n != 1 {
		t.Errorf("%d probes of the hanging dependency, want 1 (verdict TTL)", n)
	}
}

// /v1/stats/models with more endpoints than the fan-out bound: every
// endpoint is reported, in order, with userinfo removed.
func TestStatsModelsManyEndpoints(t *testing.T) {
	var cur, max atomic.Int32
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := cur.Add(1)
		for {
			m := max.Load()
			if n <= m || max.CompareAndSwap(m, n) {
				break
			}
		}
		time.Sleep(30 * time.Millisecond)
		cur.Add(-1)
		w.WriteHeader(200)
	}))
	defer slow.Close()
	var eps []string
	for i := 0; i < 3*httpapi.AdminFanOut; i++ {
		eps = append(eps, strings.Replace(slow.URL, "http://", "http://u:FAKE-pw@", 1)+"/e"+itoa(i))
	}
	b, _ := json.Marshal(eps)
	g := loadAdminGolden(t)
	a := newAdminApp(t, g, "minimal", map[string]string{"EMBEDDING_ENDPOINTS": string(b)})
	rec := a.get("/v1/stats/models", "admin")
	var body wire.ModelsStatusResponse
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &body) != nil {
		t.Fatal(rec.Code, rec.Body.String())
	}
	got := body.Models[0].Endpoints
	if len(got) != len(eps) {
		t.Fatalf("%d endpoints", len(got))
	}
	for i, e := range got {
		if e.URL != slow.URL+"/e"+itoa(i) || !e.Reachable {
			t.Errorf("endpoint %d: %+v", i, e)
		}
	}
	if strings.Contains(rec.Body.String(), "FAKE-pw") {
		t.Error("userinfo in the body")
	}
	if m := max.Load(); m > int32(httpapi.AdminFanOut) {
		t.Errorf("%d probes at once (bound %d)", m, httpapi.AdminFanOut)
	}
}
