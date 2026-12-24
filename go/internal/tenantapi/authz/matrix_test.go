package authz_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/ragstack/ragstack/internal/tenantapi/aclstore"
	"github.com/ragstack/ragstack/internal/tenantapi/authz"
	"github.com/ragstack/ragstack/internal/tenantapi/registry"
	"github.com/ragstack/ragstack/internal/tenantapi/tenancy"
	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

// The parity matrix (plan step P10's acceptance test). testdata/gen_matrix.py
// builds a registry database and an ACL database with the Python stores and
// records what PYTHON's functions answer for every principal x collection x
// configuration; this test opens the same files through the merged Go
// readers and must agree on every row.
//
// A row where Go refuses what Python allows must be one of the named
// exceptions below and must satisfy that exception's predicate, which is
// computed here from the fixture, not from the code under test. A row where
// Go allows what Python refuses always fails.

const committedFixtures = "testdata/fixtures"

// Named exceptions: Go is stricter than Python on purpose.
const (
	// excRegistryFirst: the id is not a registered collection. Python's
	// enforce_access / resolve_read_many read ACL rows only (authz.py:63,
	// 134; access.py:115), so stale rows under an unregistered id (or the
	// pointer name "default") still decide, and with auth unconfigured a
	// write on ANY string is allowed. Every Python handler resolves the
	// registry before calling them; Go makes the registry part of the
	// decision.
	excRegistryFirst = "registry-first"
	// excAllowlistAlways: the caller is confined by TENANT_COLLECTIONS and
	// the id is outside its list. Python applies the allowlist in the read
	// handlers (query.py:927) and not inside enforce_access, so a confined
	// caller can still be told 403 (or be allowed to write or manage) on a
	// collection outside its list. Go applies the allowlist to every action.
	excAllowlistAlways = "allowlist-always"
)

var exceptionReasons = map[string]string{
	excRegistryFirst:   "Go refuses an id the registry does not hold, whatever ACL rows exist under it",
	excAllowlistAlways: "Go applies TENANT_COLLECTIONS to write and owner decisions, not only to reads",
}

type matrix struct {
	Derived     string `json:"derived"`
	Sources     map[string]string
	Worlds      []struct{ Name, Registry, ACL string }
	Scenarios   []scenario
	Principals  []struct{ Tenant, Role, Kind string }
	Targets     []*string
	Strings     []string
	TenantSets  [][]string          `json:"tenant_sets"`
	Read        [][]json.RawMessage `json:"read"`
	Enforce     [][]json.RawMessage `json:"enforce"`
	Listing     [][]json.RawMessage `json:"listing"`
	Many        [][]json.RawMessage `json:"many"`
	Multi       [][]json.RawMessage `json:"multi"`
	Reprs       [][2]string
	Bodies      [][2]string
	Unavailable string
	Counts      map[string]int
}

type scenario struct {
	World     int
	Auth      bool
	Allowlist map[string][]string
	DefaultID string `json:"default_id"`
}

type principal struct{ tenant, role, kind string }

func (p principal) Subject() string  { return p.tenant }
func (p principal) Tenant() string   { return p.tenant }
func (p principal) Role() string     { return p.role }
func (p principal) Kind() string     { return p.kind }
func (p principal) Groups() []string { return []string{"lab", "public", "admins"} } // must change nothing

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func num(t testing.TB, raw json.RawMessage) int {
	t.Helper()
	var n int
	if err := json.Unmarshal(raw, &n); err != nil {
		t.Fatalf("matrix: %s is not an integer: %v", raw, err)
	}
	return n
}

func decode[T any](t testing.TB, raw json.RawMessage) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("matrix: cannot decode %s: %v", raw, err)
	}
	return v
}

func (m *matrix) str(i int) string {
	if i < 0 {
		return ""
	}
	return m.Strings[i]
}

func loadMatrix(t testing.TB, dir string) *matrix {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "matrix.json"))
	if err != nil {
		t.Fatal(err)
	}
	var m matrix
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return &m
}

func copyFile(t testing.TB, src, dst string) {
	t.Helper()
	b, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// world opens one world's databases, copied into a temp dir (the readers
// may create a -shm next to a database), through the merged readers.
type world struct {
	reg        *registry.Store
	acl        authz.ACL
	registered map[string]bool
}

// memoACL answers each distinct question once from the SQLite reader and
// repeats the answer. The fixture databases never change, and one read
// through the merged reader costs milliseconds (it opens the file and
// checks its shape every time); the matrix asks the same few hundred
// questions about sixty thousand times. The Authorizer itself caches
// nothing (TestNothingIsCached).
type memoACL struct {
	inner aclstore.Reader
	memo  sync.Map
}

type memoAnswer struct {
	owner  aclstore.OwnerRow
	found  bool
	owners map[string]aclstore.OwnerRow
	shares []aclstore.Share
	err    error
}

func (m *memoACL) ask(key string, fn func() memoAnswer) memoAnswer {
	if v, ok := m.memo.Load(key); ok {
		return v.(memoAnswer)
	}
	a := fn()
	m.memo.Store(key, a)
	return a
}

func (m *memoACL) OwnerRowOf(ctx context.Context, id string) (aclstore.OwnerRow, bool, error) {
	a := m.ask("o\x00"+id, func() memoAnswer {
		o, f, err := m.inner.OwnerRowOf(ctx, id)
		return memoAnswer{owner: o, found: f, err: err}
	})
	return a.owner, a.found, a.err
}

func (m *memoACL) OwnerRowsOf(ctx context.Context, ids []string) (map[string]aclstore.OwnerRow, error) {
	a := m.ask("m\x00"+strings.Join(ids, "\x00"), func() memoAnswer {
		o, err := m.inner.OwnerRowsOf(ctx, ids)
		return memoAnswer{owners: o, err: err}
	})
	return a.owners, a.err
}

func (m *memoACL) GrantsForSubject(ctx context.Context, subject string) ([]aclstore.Share, error) {
	a := m.ask("g\x00"+subject, func() memoAnswer {
		g, err := m.inner.GrantsForSubject(ctx, subject)
		return memoAnswer{shares: g, err: err}
	})
	return a.shares, a.err
}

func openWorld(t testing.TB, dir string, m *matrix, i int) *world {
	t.Helper()
	tmp := t.TempDir()
	w := m.Worlds[i]
	copyFile(t, filepath.Join(dir, w.Registry), filepath.Join(tmp, w.Registry))
	copyFile(t, filepath.Join(dir, w.ACL), filepath.Join(tmp, w.ACL))
	ctx := context.Background()
	reg, err := registry.Open(ctx, registry.Config{Backend: registry.BackendSQLite,
		SQLitePath: filepath.Join(tmp, w.Registry), Logger: quietLog()})
	if err != nil {
		t.Fatalf("registry: %v", err)
	}
	t.Cleanup(func() { reg.Close() })
	acl, err := aclstore.Open(ctx, aclstore.Config{Backend: aclstore.BackendSQLite,
		SQLitePath: filepath.Join(tmp, w.ACL), Logger: quietLog()})
	if err != nil {
		t.Fatalf("aclstore: %v", err)
	}
	t.Cleanup(func() { acl.Close() })
	snap, err := reg.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	registered := map[string]bool{m.Derived: true}
	for _, e := range snap.Entries() {
		registered[e.ID] = true
	}
	return &world{reg: reg, acl: &memoACL{inner: acl}, registered: registered}
}

func (w *world) authorizer(t testing.TB, m *matrix, s scenario) *authz.Authorizer {
	t.Helper()
	a, err := authz.New(authz.Config{Auth: authMode(s.Auth), TenantCollections: s.Allowlist,
		DefaultCollectionID: s.DefaultID, Derived: &authz.Derived{Collection: m.Derived},
		Logger: quietLog()}, w.acl, w.reg)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// confinedOut is the allowlist-always predicate, from the fixture alone.
func confinedOut(m *matrix, s scenario, tenant, id string) bool {
	list, ok := s.Allowlist[tenant]
	if !ok {
		return false
	}
	def := s.DefaultID
	if def == "" {
		def = m.Derived
	}
	for _, a := range list {
		if a == id || (a == "default" && id == def) {
			return false
		}
	}
	return true
}

func statusOf(err error) (int, string) {
	if err == nil {
		return 200, ""
	}
	var e *authz.Error
	if errors.As(err, &e) {
		return e.Status, e.Detail
	}
	return -1, err.Error()
}

type tally struct {
	mu    sync.Mutex
	rows  map[string]int
	agree map[string]int
	exc   map[string]int
}

func (c *tally) add(table string, exc string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rows[table]++
	if exc == "" {
		c.agree[table]++
	} else {
		c.exc[table+"/"+exc]++
	}
}

func scopeOf(t testing.TB, p principal, d authz.Decision) []string {
	t.Helper()
	s, err := tenancy.For(p, d)
	if err != nil {
		t.Fatalf("tenancy.For for an allowed decision on %q: %v", d.ID(), err)
	}
	if s.CollectionID() != d.ID() {
		t.Fatalf("scope collection %q != decision %q", s.CollectionID(), d.ID())
	}
	return s.ReadableTenants()
}

func runMatrix(t *testing.T, dir string) {
	m := loadMatrix(t, dir)
	ctx := context.Background()
	c := &tally{rows: map[string]int{}, agree: map[string]int{}, exc: map[string]int{}}
	worlds := make([]*world, len(m.Worlds))
	for i := range m.Worlds {
		worlds[i] = openWorld(t, dir, m, i)
	}
	auths := make([]*authz.Authorizer, len(m.Scenarios))
	for i, s := range m.Scenarios {
		auths[i] = worlds[s.World].authorizer(t, m, s)
	}
	prin := func(i int) principal {
		p := m.Principals[i]
		return principal{p.Tenant, p.Role, p.Kind}
	}

	// read: [scenario, principal, target, status, detail, entry, via, reason, tenants]
	each(t, "read", m.Read, func(t *testing.T, n int, r []json.RawMessage) {
		si, pi, ti := num(t, r[0]), num(t, r[1]), num(t, r[2])
		wantStatus, wantDetail := num(t, r[3]), m.str(num(t, r[4]))
		p, target := prin(pi), m.Targets[ti]
		where := fmt.Sprintf("read row %d (scenario %d %+v, %+v, target %s)", n, si, m.Scenarios[si], p, show(target))
		d, err := auths[si].ResolveRead(ctx, p, target)
		gotStatus, gotDetail := statusOf(err)
		if wantStatus != 200 {
			if gotStatus == 200 {
				t.Fatalf("%s: GO GRANTS WHAT PYTHON DENIES (python %d %q)", where, wantStatus, wantDetail)
			}
			if gotStatus != wantStatus || gotDetail != wantDetail {
				t.Errorf("%s: got %d %q, python %d %q", where, gotStatus, gotDetail, wantStatus, wantDetail)
			}
			if d.Allows(authz.Read) || d.Allows(authz.Write) || d.Allows(authz.Owner) {
				t.Fatalf("%s: a refusal came with a decision that allows something", where)
			}
			c.add("read", "")
			return
		}
		if gotStatus != 200 {
			t.Errorf("%s: go refuses (%d %q) what python allows, and no exception covers read rows", where, gotStatus, gotDetail)
			return
		}
		wantEntry, wantVia, wantReason := m.str(num(t, r[5])), m.str(num(t, r[6])), m.str(num(t, r[7]))
		wantTenants := m.TenantSets[num(t, r[8])]
		if d.ID() != wantEntry || string(d.Via()) != wantVia || d.Reason() != wantReason {
			t.Errorf("%s: got entry %q via %q reason %q, python entry %q via %q reason %q",
				where, d.ID(), d.Via(), d.Reason(), wantEntry, wantVia, wantReason)
		}
		if got := scopeOf(t, p, d); !reflect.DeepEqual(got, wantTenants) {
			t.Errorf("%s: readable tenants %q, python %q", where, got, wantTenants)
		}
		if d.Open() == m.Scenarios[si].Auth && wantVia == "" {
			t.Errorf("%s: Open() = %v with auth configured = %v", where, d.Open(), m.Scenarios[si].Auth)
		}
		c.add("read", "")
	})

	// enforce: [scenario, principal, target, action, status, detail]
	each(t, "enforce", m.Enforce, func(t *testing.T, n int, r []json.RawMessage) {
		si, pi, ti := num(t, r[0]), num(t, r[1]), num(t, r[2])
		action := authz.Action(decode[string](t, r[3]))
		wantStatus, wantDetail := num(t, r[4]), m.str(num(t, r[5]))
		p, id, s := prin(pi), *m.Targets[ti], m.Scenarios[si]
		where := fmt.Sprintf("enforce row %d (scenario %d %+v, %+v, %s %q)", n, si, s, p, action, id)
		d, err := auths[si].ResolveAccess(ctx, p, id)
		if err != nil {
			t.Errorf("%s: ResolveAccess: %v", where, err)
			return
		}
		gotStatus, gotDetail := statusOf(authz.Enforce(d, action))
		if gotStatus == wantStatus && gotDetail == wantDetail {
			c.add("enforce", "")
			return
		}
		if gotStatus == 200 {
			t.Fatalf("%s: GO GRANTS WHAT PYTHON DENIES (python %d %q)", where, wantStatus, wantDetail)
		}
		exc := ""
		switch {
		case !worlds[s.World].registered[id]:
			exc = excRegistryFirst
		case confinedOut(m, s, p.tenant, id):
			exc = excAllowlistAlways
		}
		unknown := "unknown collection " + authz.PyRepr(id) + "; see GET /v1/collections"
		if exc == "" || gotStatus != 404 || gotDetail != unknown || (wantStatus != 200 && wantStatus != 403) {
			t.Errorf("%s: got %d %q, python %d %q; no named exception applies", where, gotStatus, gotDetail, wantStatus, wantDetail)
			return
		}
		c.add("enforce", exc)
	})

	// listing: [scenario, principal, status, detail, default, [[entry, tenants], ...]]
	each(t, "listing", m.Listing, func(t *testing.T, n int, r []json.RawMessage) {
		si, pi := num(t, r[0]), num(t, r[1])
		p := prin(pi)
		where := fmt.Sprintf("listing row %d (scenario %d %+v, %+v)", n, si, m.Scenarios[si], p)
		if num(t, r[2]) != 200 {
			t.Fatalf("%s: python status %d: the generator had a failing store", where, num(t, r[2]))
		}
		want := decode[[][2]int](t, r[5])
		l, err := auths[si].Visible(ctx, p)
		if err != nil {
			t.Errorf("%s: %v", where, err)
			return
		}
		wantIDs := map[string]bool{}
		for _, w := range want {
			wantIDs[m.str(w[0])] = true
		}
		for _, d := range l.Decisions {
			if !wantIDs[d.ID()] {
				t.Fatalf("%s: GO LISTS %q, WHICH PYTHON HIDES", where, d.ID())
			}
		}
		if len(l.Decisions) != len(want) {
			t.Errorf("%s: %d entries, python %d", where, len(l.Decisions), len(want))
			return
		}
		for i, d := range l.Decisions {
			if d.ID() != m.str(want[i][0]) {
				t.Errorf("%s: entry %d is %q, python %q", where, i, d.ID(), m.str(want[i][0]))
			}
			if got := scopeOf(t, p, d); !reflect.DeepEqual(got, m.TenantSets[want[i][1]]) {
				t.Errorf("%s: %q count scope %q, python %q", where, d.ID(), got, m.TenantSets[want[i][1]])
			}
		}
		if l.Default != m.str(num(t, r[4])) {
			t.Errorf("%s: default %q, python %q", where, l.Default, m.str(num(t, r[4])))
		}
		// FilterReadable over the whole registry is the same listing.
		all, err := auths[si].Collections()
		if err != nil {
			t.Fatal(err)
		}
		fr, err := auths[si].FilterReadable(ctx, p, all)
		if err != nil || len(fr) != len(l.Decisions) {
			t.Errorf("%s: FilterReadable: %d entries, err %v; Visible %d", where, len(fr), err, len(l.Decisions))
		}
		for i := range fr {
			if fr[i].ID() != l.Decisions[i].ID() {
				t.Errorf("%s: FilterReadable[%d] = %q, Visible %q", where, i, fr[i].ID(), l.Decisions[i].ID())
			}
		}
		c.add("listing", "")
	})

	// many: [scenario, principal, [[id, via, reason], ...]]
	each(t, "many", m.Many, func(t *testing.T, n int, r []json.RawMessage) {
		si, pi := num(t, r[0]), num(t, r[1])
		p, s := prin(pi), m.Scenarios[si]
		want := decode[[][3]int](t, r[2])
		ids := make([]string, len(want))
		for i, w := range want {
			ids[i] = m.str(w[0])
		}
		ds, err := auths[si].ResolveReadMany(ctx, p, ids)
		if err != nil {
			t.Errorf("many row %d: %v", n, err)
			return
		}
		for i, w := range want {
			id, wantVia, wantReason := ids[i], m.str(w[1]), m.str(w[2])
			where := fmt.Sprintf("many row %d (scenario %d, %+v, id %q)", n, si, p, id)
			d := ds[id]
			if string(d.Via()) == wantVia && d.Reason() == wantReason && d.Allows(authz.Read) == (wantVia != "") {
				c.add("many", "")
				continue
			}
			if d.Allows(authz.Read) && wantVia == "" {
				t.Fatalf("%s: GO GRANTS WHAT PYTHON DENIES", where)
			}
			if worlds[s.World].registered[id] || d.Allows(authz.Read) || d.Via() != authz.ViaNone {
				t.Errorf("%s: got via %q reason %q, python via %q reason %q; no named exception applies",
					where, d.Via(), d.Reason(), wantVia, wantReason)
				continue
			}
			c.add("many", excRegistryFirst)
		}
	})

	// multi: [scenario, principal, [targets], status, detail, [[entry, tenants], ...]]
	each(t, "multi", m.Multi, func(t *testing.T, n int, r []json.RawMessage) {
		si, pi := num(t, r[0]), num(t, r[1])
		p := prin(pi)
		var ids []string
		for _, ti := range decode[[]int](t, r[2]) {
			ids = append(ids, *m.Targets[ti])
		}
		wantStatus, wantDetail := num(t, r[3]), m.str(num(t, r[4]))
		want := decode[[][2]int](t, r[5])
		where := fmt.Sprintf("multi row %d (scenario %d %+v, %+v, %q)", n, si, m.Scenarios[si], p, ids)
		ds, err := auths[si].ResolveReadEach(ctx, p, ids)
		gotStatus, gotDetail := statusOf(err)
		if gotStatus == 200 && wantStatus != 200 {
			t.Fatalf("%s: GO GRANTS WHAT PYTHON DENIES (python %d %q)", where, wantStatus, wantDetail)
		}
		if gotStatus != wantStatus || gotDetail != wantDetail {
			t.Errorf("%s: got %d %q, python %d %q", where, gotStatus, gotDetail, wantStatus, wantDetail)
			return
		}
		if wantStatus == 200 {
			scopes, err := tenancy.ForEach(p, ds)
			if err != nil || len(scopes) != len(want) {
				t.Errorf("%s: ForEach: %d scopes, err %v; python %d legs", where, len(scopes), err, len(want))
				return
			}
			for i, w := range want {
				if ds[i].ID() != m.str(w[0]) || !reflect.DeepEqual(scopes[i].ReadableTenants(), m.TenantSets[w[1]]) {
					t.Errorf("%s: leg %d is %q with tenants %q, python %q with %q", where, i,
						ds[i].ID(), scopes[i].ReadableTenants(), m.str(w[0]), m.TenantSets[w[1]])
				}
			}
		}
		c.add("multi", "")
	})

	for table, want := range m.Counts {
		if table == "many" {
			continue // counted per id, below
		}
		if c.rows[table] != want && !t.Failed() {
			t.Errorf("%s: compared %d rows, the matrix has %d", table, c.rows[table], want)
		}
	}
	total, agree := 0, 0
	for table := range c.rows {
		total += c.rows[table]
		agree += c.agree[table]
	}
	if total < 5000 {
		t.Errorf("the matrix has only %d rows", total)
	}
	var names []string
	for k := range c.exc {
		names = append(names, k)
		if exceptionReasons[k[strings.Index(k, "/")+1:]] == "" {
			t.Errorf("exception %q has no reason", k)
		}
	}
	sort.Strings(names)
	t.Logf("matrix %s: %d rows compared (read %d, enforce %d, listing %d, many %d, multi %d); %d agree exactly; "+
		"0 rows where Go grants what Python denies", dir, total, c.rows["read"], c.rows["enforce"],
		c.rows["listing"], c.rows["many"], c.rows["multi"], agree)
	for _, k := range names {
		t.Logf("  named exception %-28s %5d rows: %s", k, c.exc[k], exceptionReasons[k[strings.Index(k, "/")+1:]])
	}
}

// each runs fn over rows in parallel chunks and returns when all are done.
func each(t *testing.T, table string, rows [][]json.RawMessage, fn func(t *testing.T, n int, r []json.RawMessage)) {
	const chunks = 8
	t.Run(table, func(t *testing.T) {
		for k := 0; k < chunks; k++ {
			t.Run(fmt.Sprint(k), func(t *testing.T) {
				t.Parallel()
				for n := k; n < len(rows); n += chunks {
					fn(t, n, rows[n])
				}
			})
		}
	})
}

func show(s *string) string {
	if s == nil {
		return "<omitted>"
	}
	return fmt.Sprintf("%q", *s)
}

func TestMatrixCommitted(t *testing.T) { runMatrix(t, committedFixtures) }

// TestMatrixFresh regenerates the databases and the table with the CURRENT
// Python code and compares again. The generator takes about half a minute,
// so it runs only when RAGSTACK_AUTHZ_FRESH=1; TestMatrixSources fails
// whenever the Python sources the committed table was generated from have
// changed.
func TestMatrixFresh(t *testing.T) {
	if os.Getenv("RAGSTACK_AUTHZ_FRESH") != "1" {
		t.Skip("set RAGSTACK_AUTHZ_FRESH=1 to regenerate the matrix with the current Python code")
	}
	py := os.Getenv("RAGSTACK_PYTHON")
	if py == "" {
		py = "/rag/envs/ragstack/bin/python"
	}
	root, _ := filepath.Abs("../../../..")
	dir := t.TempDir()
	cmd := exec.Command(py, "testdata/gen_matrix.py", dir)
	cmd.Env = append(os.Environ(), "PYTHONPATH="+filepath.Join(root, "python"))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generator: %v\n%s", err, out)
	}
	runMatrix(t, dir)
}

// TestMatrixSources: the committed table records the sha256 of every Python
// file whose behaviour it captures. When one changes, the table must be
// regenerated (and Go re-checked against it).
func TestMatrixSources(t *testing.T) {
	m := loadMatrix(t, committedFixtures)
	if len(m.Sources) == 0 {
		t.Fatal("the committed matrix records no source hashes")
	}
	root, _ := filepath.Abs("../../../..")
	for rel, want := range m.Sources {
		b, err := os.ReadFile(filepath.Join(root, rel))
		if errors.Is(err, os.ErrNotExist) {
			t.Skipf("%s is not in this tree; cannot check the matrix against its sources", rel)
		}
		if err != nil {
			t.Fatal(err)
		}
		h := sha256.Sum256(b)
		if got := hex.EncodeToString(h[:]); got != want {
			t.Errorf("%s changed since the matrix was generated (sha256 %s, recorded %s): regenerate with\n"+
				"  PYTHONPATH=python /rag/envs/ragstack/bin/python go/internal/tenantapi/authz/testdata/gen_matrix.py "+
				"go/internal/tenantapi/authz/testdata/fixtures\nand review every row that moved", rel, got[:12], want[:12])
		}
	}
}

// TestPythonTexts: repr() and the response bodies are byte-equal to Python's.
func TestPythonTexts(t *testing.T) {
	m := loadMatrix(t, committedFixtures)
	if len(m.Reprs) < 30 || len(m.Bodies) < 30 {
		t.Fatalf("too few texts: %d reprs, %d bodies", len(m.Reprs), len(m.Bodies))
	}
	for _, r := range m.Reprs {
		if got := authz.PyRepr(r[0]); got != r[1] {
			t.Errorf("repr(%q) = %s, python %s", r[0], got, r[1])
		}
	}
	bodies := map[string]string{}
	for _, b := range m.Bodies {
		bodies[b[0]] = b[1]
		got, err := wire.Marshal(wire.Error{Detail: b[0]})
		if err != nil || string(got) != b[1] {
			t.Errorf("body for %q = %s (err %v), python %s", b[0], got, err, b[1])
		}
	}
	for _, d := range []string{authz.DetailUnavailable, authz.DetailNoAccessible, authz.DetailDuplicate} {
		if bodies[d] == "" {
			t.Errorf("Go detail %q is not a detail Python writes", d)
		}
	}
	if m.Unavailable != authz.DetailUnavailable {
		t.Errorf("503 detail %q, python %q", authz.DetailUnavailable, m.Unavailable)
	}
}
