package main

// The selftest is the one command whose output is a verdict on a host, so the
// thing worth testing is the SEQUENCE and the REFUSALS: that it creates on a
// sandbox block and nowhere else, that every op it submits names its own
// tenant, that the post-conditions are asked of the host the jobs ran against,
// and — above all — that the one deletion in the whole control plane refuses
// every path it was not built to remove.
//
// It runs against `api.BuildEngineAndDrivers` with FakeDrivers: the same
// engine, the same ops, the same plans and the same locks as a real run, over
// an in-memory host. What that cannot prove is what Elasticsearch does when it
// is stopped; that is what running the command on coconut is for.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/ragstack/ragstack/internal/ctl/api"
	"github.com/ragstack/ragstack/internal/ctl/doctor"
	"github.com/ragstack/ragstack/internal/ctl/drivers"
	"github.com/ragstack/ragstack/internal/ctl/hostfacts"
	"github.com/ragstack/ragstack/internal/ctl/jobs"
	"github.com/ragstack/ragstack/internal/ctl/model"
	"github.com/ragstack/ragstack/internal/ctl/paths"
	"github.com/ragstack/ragstack/internal/ctl/registry"
	"github.com/ragstack/ragstack/internal/ctl/render"
	"github.com/ragstack/ragstack/internal/ctl/seal"
)

// selftestClock is the pinned clock. It makes the sandbox names deterministic,
// which is what lets the fixture host be told about their units before they
// exist (see fixtureBindPorts).
var selftestClock = time.Date(2026, 9, 14, 12, 30, 0, 0, time.UTC)

const (
	fixtureStamp    = "20260914t123000z"
	fixturePrimary  = "ctltest-" + fixtureStamp
	fixtureRestored = fixturePrimary + "-r"
	fixtureArtifact = "selftest-0123456789ab"
)

// newFixtureSelftest builds a selftest over a scratch /rag and the in-memory
// host, ready to run.
func newFixtureSelftest(t *testing.T) (*selftest, *drivers.Fake, *bytes.Buffer) {
	t.Helper()
	return newFixtureSelftestWith(t, "systemd")
}

// newFixtureSelftestWith is the same run under a chosen supervisor.
func newFixtureSelftestWith(t *testing.T, supervisor string) (*selftest, *drivers.Fake, *bytes.Buffer) {
	t.Helper()
	return newFixtureSelftestRecipients(t, supervisor, "")
}

// newFixtureSelftestRecipients is the run with `recipients` as the scratch
// tree's backup-recipients.txt, so `decommission --archive` can seal.
func newFixtureSelftestRecipients(t *testing.T, supervisor, recipients string) (*selftest, *drivers.Fake, *bytes.Buffer) {
	t.Helper()
	root := t.TempDir()
	roots := paths.NewRoots(root, paths.Overrides{})
	for _, d := range []string{roots.DataDir, roots.ReposDir, roots.BackupsDir, roots.UnitsDir(),
		roots.CtlStateDir, roots.ImagesDir, filepath.Join(root, "documents")} {
		if err := os.MkdirAll(d, 0o770); err != nil {
			t.Fatal(err)
		}
	}
	if recipients != "" {
		if err := os.MkdirAll(roots.CtlConfigDir, 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(roots.BackupRecipients(), []byte(recipients), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	fixture := filepath.Join(root, "documents", "test_api.md")
	if err := os.WriteFile(fixture, []byte("# test\n"), 0o640); err != nil {
		t.Fatal(err)
	}

	// A fleet with one prepared artifact and no tenants: `create-sandbox` needs
	// an artifact and nothing else, and an empty fleet makes the assertions
	// about what the run touched unambiguous.
	f := registry.NewFleet(root)
	f.Artifacts[fixtureArtifact] = &registry.Artifact{
		SHA: strings.Repeat("ab", 20), Tag: "selftest",
		Worktree:   filepath.Join(roots.CtlStateDir, "artifacts", fixtureArtifact, "worktree"),
		UIDist:     filepath.Join(roots.CtlStateDir, "artifacts", fixtureArtifact, "worktree", "frontend", "dist"),
		PythonEnv:  filepath.Join(root, "envs", "ragstack"),
		PreparedAt: "2026-09-14T00:00:00Z", PreparedBy: "local:0", SchemaCompatible: true,
	}
	regPath := roots.Registry()
	if err := registry.Save(regPath, f, "test"); err != nil {
		t.Fatal(err)
	}

	now := func() time.Time { return selftestClock }
	eng, drv, err := api.BuildEngineAndDrivers(api.EngineConfig{
		Roots: roots, RegistryPath: regPath,
		StorePath:   filepath.Join(roots.CtlStateDir, "jobs.db"),
		Mode:        model.WorkerDirect,
		Host:        "test",
		FakeDrivers: true,
		Mirror:      filepath.Join(root, "repos", "ragstack.git"),
		MountPoint:  "/rag",
		Now:         now,
		// The account the ctl "runs as", injected. Left empty it is the OS
		// user running `go test`, and `create` refuses any account the
		// registry's owner enum does not admit: green as wilke on coconut,
		// refused as `runner` on a CI host. The selftest is the daemon's
		// verb, so the fixture runs as the daemon's account.
		Owner: string(model.OwnerSvc),
		// A GREEN doctor, injected — except for `purge`. BuildEngine's
		// default doctor reads THIS host's facts — real listeners, real
		// /proc, real mounts — which is right for a daemon and meaningless
		// for a scratch tree under t.TempDir(): every op would be gated on
		// findings about the machine running `go test`. What the doctor gate
		// itself does (red never runs, yellow needs its hash quoted) is
		// tested in the jobs package.
		//
		// `purge` is the exception, and the reason is a bug this fixture hid:
		// an always-green doctor never evaluated the QUARANTINED row, and the
		// real doctor did — as if it were live (ui_dist_missing on the
		// renamed-aside data dir, missing tenant.env, missing worktree). The
		// fleet was red for as long as a quarantined row existed, so on
		// coconut purge was refused doctor_red every time while this test
		// passed. So purge's gate runs the REAL doctor over the scratch tree
		// and the registry the run wrote, scoped to the sandbox, with a fake
		// host on which nothing listens (what decommission leaves). Host-level
		// findings are dropped: they are about the scratch host, not the row.
		Doctor: func(ctx context.Context, tenant, op string) (model.DoctorResponse, error) {
			if op == "purge" {
				return realTenantDoctor(t, ctx, roots, regPath, tenant, op)
			}
			return model.DoctorResponse{
				Status: model.StatusGreen, Hash: "sha256:" + strings.Repeat("0", 64),
				GeneratedAt: selftestClock.Format(time.RFC3339), Findings: []model.Finding{},
			}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	fake, ok := drv.(*drivers.Fake)
	if !ok {
		t.Fatalf("FakeDrivers gave a %T", drv)
	}
	fixtureBindPorts(fake, roots, fixturePrimary, fixtureRestored)

	out := &bytes.Buffer{}
	s := &selftest{
		opts: selftestOptions{ragRoot: root, fixture: fixture, artifact: fixtureArtifact,
			supervisor: supervisor},
		roots:        roots,
		registryPath: regPath,
		eng:          eng,
		drv:          drv,
		princ:        jobs.Principal{Subject: "local:0", Role: "operator", Method: model.AuthLocal, RequestID: "req-selftest"},
		host:         &hostfacts.Fake{Self: "wilke"},
		tenantAPI:    drv.TenantAPI(),
		runArgv:      func(context.Context, string, ...string) ([]byte, error) { return nil, errors.New("not on this host") },
		now:          now,
		out:          out,
	}
	return s, fake, out
}

// realTenantDoctor is doctor.Run over the scratch tree, keeping only the
// findings about `tenant` (and recomputing the status and hash over them).
func realTenantDoctor(t *testing.T, ctx context.Context, roots paths.Roots, regPath, tenant, op string) (model.DoctorResponse, error) {
	fleet, err := registry.Load(regPath)
	if err != nil {
		return model.DoctorResponse{}, err
	}
	resp := doctor.Run(ctx, roots, fleet, doctor.Options{
		Tenant: tenant, Op: op, RegistryPath: regPath,
		Host:        &hostfacts.Fake{Self: "wilke", MaxMapCount: doctor.MinVMMaxMapCount},
		Now:         func() time.Time { return selftestClock },
		CtlEnv:      map[string]string{},
		ImportCheck: func(string, string) (string, error) { return "", nil },
	})
	var mine []model.Finding
	for _, f := range resp.Findings {
		if string(f.Tenant) == tenant {
			mine = append(mine, f)
		}
	}
	if mine == nil {
		mine = []model.Finding{}
	}
	resp.Findings, resp.Status, resp.Hash = mine, model.StatusFor(mine), doctor.Hash(mine)
	// Red is the bug. Yellow is expected here and is not this test's
	// business: the fake drivers keep the renamed tree and the archive in
	// memory, so the real doctor (which stats the real disk) reports
	// quarantine_tree_missing / archive_missing — warnings, which the
	// selftest quotes the hash of exactly as it does on coconut.
	if resp.Status == model.StatusRed {
		t.Errorf("the real doctor --op %s over quarantined %s is %s: %+v", op, tenant, resp.Status, mine)
	}
	return *resp, nil
}

// fixtureBindPorts tells the in-memory manager which port each sandbox's units
// own. The fixture driver set is built from the tenants that EXIST, and these
// two do not exist yet — without this, starting the target binds nothing and
// the create's readiness gate waits for an API that was never going to answer.
func fixtureBindPorts(fake *drivers.Fake, roots paths.Roots, names ...string) {
	// The blocks create-sandbox will allocate, in order.
	for i, name := range names {
		block := paths.BlockAt(paths.SelftestBase+i*paths.PortStride, 0, 0)
		target, _, _, _, apiUnit, _ := render.UnitNames(name)
		fake.FakeSystemd().BindUnitPort(target, block.API)
		fake.FakeSystemd().BindUnitPort(apiUnit, block.API)
		// And the same for the other supervisor: an instance binds the port
		// its store listens on, so an instance-mode create's readiness gate
		// answers a fact. The api port is not here — that one is bound by the
		// SPAWN, off the `--port` on its own command line.
		fake.FakeInstances().BindInstancePort("qdrant-"+name, block.QdrantHTTP)
		fake.FakeInstances().BindInstancePort("elasticsearch-"+name, block.ESHTTP)
		fake.FakeInstances().BindInstancePort("postgres-"+name, block.PG)
	}
	_ = roots
}

// The whole sequence, end to end. Every step is a job through the engine, and
// the run ends with a host on which nothing of the sandbox is left.
func TestSelftestRunsTheWholeSequenceAgainstTheFixtureHost(t *testing.T) {
	s, fake, out := newFixtureSelftest(t)
	err := s.execute(context.Background())
	s.report()

	// `restore --as` is the other half of PR-D. Until it merges, its steps
	// refuse with "lands in PR-D" and the run says so rather than failing: the
	// create, the ingest, the backup, the stop and the quarantine are all
	// exercised either way.
	restorePending := false
	for _, st := range s.steps {
		if st.Name == "restore --as" && st.Skipped {
			restorePending = true
		}
	}
	if err != nil {
		if isLandsInPRD(err) {
			t.Fatalf("the restore refusal was not treated as a skip: %v", err)
		}
		t.Fatalf("selftest.execute: %v\n%s", err, out.String())
	}

	want := []string{"create-sandbox", "ingest",
		// The creds phase: a key minted into the sandbox's ledger, the API
		// restarted so the ledger is live, the tenant dialled to prove it —
		// then the same key withdrawn and dialled again for the 401.
		"key mint --restart --prove", "key revoke --restart --prove",
		"backup --fence", "stop", "restore --as",
		"decommission " + fixturePrimary}
	if !restorePending {
		want = append(want, "decommission "+fixtureRestored)
	}
	// PR-G1.4: both sandboxes are PURGED by the control plane's own op, and
	// the sweep afterwards finds nothing of theirs.
	want = append(want, "purge "+fixturePrimary)
	if !restorePending {
		want = append(want, "purge "+fixtureRestored)
	}
	var got []string
	for _, st := range s.steps {
		got = append(got, st.Name)
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("steps =\n  %v\nwant\n  %v", got, want)
	}
	for _, st := range s.steps {
		switch {
		case st.Skipped:
			continue
		case st.Name == "ingest":
			if st.State != "succeeded" {
				t.Errorf("ingest ended %q", st.State)
			}
		case st.State != string(model.JobSucceeded):
			t.Errorf("step %s ended %q: %v", st.Name, st.State, st.Err)
		}
	}
	if s.failedChecks() > 0 {
		t.Errorf("%d check(s) failed:\n%s", s.failedChecks(), out.String())
	}
	// The fenced backup checked its own bundle, and the registry says so.
	sawChecked := false
	for _, c := range s.checks {
		if c.Name == "bundle checked" {
			sawChecked = c.Verdict == checkPass
		}
	}
	if !sawChecked {
		t.Errorf("no passing `bundle checked` check after backup --fence:\n%s", out.String())
	}

	// The tenant it created was on a SANDBOX block, and the production
	// allocator never moved.
	f, err := loadForRead(s.registryPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, still := f.Tenants[fixturePrimary]; still {
		t.Errorf("the sweep left %s in the registry", fixturePrimary)
	}
	if idx, base := registry.Allocate(f); idx != 0 || base != f.PortBase {
		t.Errorf("the production allocator moved to index %d (port %d): a selftest must leave it where it found it",
			idx, base)
	}
	if len(f.Tombstones) != 0 {
		t.Errorf("a sandbox wrote %d tombstone(s)", len(f.Tombstones))
	}
	if len(f.Tenants) != 0 {
		t.Errorf("rows left after the purge: %d", len(f.Tenants))
	}
	// The purge's own post-checks ran, for each sandbox, and passed; the
	// sweep found nothing the purge should have removed.
	purged := map[string]bool{}
	for _, c := range s.checks {
		switch {
		case strings.HasSuffix(c.Name, ": no row, no tombstone"), strings.HasSuffix(c.Name, ": no tree left"):
			purged[c.Name] = c.Verdict == checkPass
		case c.Name == "sweep":
			if c.Verdict != checkPass || !strings.Contains(c.Detail, "nothing left to sweep") {
				t.Errorf("sweep after the purge = %s: %s", c.Verdict, c.Detail)
			}
		}
	}
	names := []string{fixturePrimary}
	if !restorePending {
		names = append(names, fixtureRestored)
	}
	for _, n := range names {
		for _, suffix := range []string{": no row, no tombstone", ": no tree left"} {
			if pass, ok := purged[n+suffix]; !ok || !pass {
				t.Errorf("check %q: ran=%v pass=%v", n+suffix, ok, pass)
			}
		}
	}
	// And the fake host holds nothing of either sandbox: no data tree, no
	// quarantined tree, no bundle, no worktree, no units directory.
	for _, p := range fake.FakeFiles().Paths() {
		for _, n := range names {
			if strings.Contains(p, "/"+n+"/") || strings.Contains(p, "/"+n+".") {
				t.Errorf("the purge left %s on the host", p)
			}
		}
	}

	// The ingest reached the sandbox's own API and carried a real path.
	ing := fake.FakeTenantAPI().Ingests
	if len(ing) != 1 || !strings.Contains(ing[0], "test_api.md") {
		t.Errorf("ingests = %v", ing)
	}
	if !strings.Contains(ing[0], fmt.Sprintf(":%d ", paths.SelftestBase)) {
		t.Errorf("the ingest did not go to the sandbox's API port: %v", ing)
	}
}

// Every op the selftest submits names one of its own tenants. The check is in
// front of the submit rather than after it, so a bug that reached it cannot
// have already run.
func TestSelftestRefusesToSubmitAgainstATenantItDidNotCreate(t *testing.T) {
	s, fake, _ := newFixtureSelftest(t)
	before := len(fake.Calls())
	_, err := s.submit(context.Background(), "stop asm-next", "stop", "asm-next", map[string]any{}, "asm-next")
	if !errors.Is(err, jobs.ErrRefused) {
		t.Fatalf("submit against a production tenant = %v, want a refusal", err)
	}
	if !strings.Contains(err.Error(), "sandbox") {
		t.Errorf("the refusal does not say why: %v", err)
	}
	if len(fake.Calls()) != before {
		t.Errorf("the refusal came AFTER %d driver call(s)", len(fake.Calls())-before)
	}
}

// A `ctltest-` name must not reach a production block, and a production name
// must not reach a sandbox one. Both directions, because either mistake ends
// with a tenant whose ports say one thing and whose name says another.
func TestTheTwoCreateVerbsRefuseEachOthersNames(t *testing.T) {
	s, _, _ := newFixtureSelftest(t)
	ctx := context.Background()

	_, _, err := s.eng.Submit(ctx, jobs.Request{
		Op: "create", Tenant: fixturePrimary, DryRun: true,
		Args:      map[string]any{"name": fixturePrimary, "artifact_id": fixtureArtifact},
		Principal: s.princ, Mode: model.WorkerDirect,
	})
	if !errors.Is(err, jobs.ErrRefused) {
		t.Fatalf("`create` of a ctltest- name = %v, want a refusal", err)
	}

	_, _, err = s.eng.Submit(ctx, jobs.Request{
		Op: "create-sandbox", Tenant: "prod-thing", DryRun: true,
		Args:      map[string]any{"name": "prod-thing", "artifact_id": fixtureArtifact},
		Principal: s.princ, Mode: model.WorkerDirect,
	})
	// The args grammar refuses it first, which is the stronger answer: the name
	// never reaches a plan at all.
	if !errors.Is(err, jobs.ErrValidation) && !errors.Is(err, jobs.ErrRefused) {
		t.Fatalf("`create-sandbox` of a production name = %v, want a refusal", err)
	}
}

// A sandbox create lands in the selftest range, and the plan says so.
func TestCreateSandboxAllocatesOutOfTheSelftestRange(t *testing.T) {
	s, _, _ := newFixtureSelftest(t)
	plan, _, err := s.eng.Submit(context.Background(), jobs.Request{
		Op: "create-sandbox", Tenant: fixturePrimary, DryRun: true,
		Args:      map[string]any{"name": fixturePrimary, "artifact_id": fixtureArtifact},
		Principal: s.princ, Mode: model.WorkerDirect,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Steps) == 0 {
		t.Fatal("the plan has no steps")
	}
	if !strings.Contains(plan.Steps[0].Title, fmt.Sprint(paths.SelftestBase)) {
		t.Errorf("the allocation step does not name the sandbox base: %q", plan.Steps[0].Title)
	}
}

// ---------------------------------------------------------------- the sweep

// The sweep is the ONLY deletion in v1. Everything it refuses is more
// important than everything it removes.
func TestSweepRefusesEveryPathItWasNotBuiltToRemove(t *testing.T) {
	root := t.TempDir()
	mk := func(name string) string {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(p, 0o770); err != nil {
			t.Fatal(err)
		}
		return p
	}
	good := "ctltest-20260914t123000z.quarantined-20260914t124500z"
	mk(good)
	// live is the sandbox rows the registry still holds: a bare-named tree
	// with a row is a tenant; without one it is an orphan a rolled-back create
	// left behind, and sweepable.
	live := map[string]bool{"ctltest-20260914t123000z": true}
	if _, err := sweepPath(root, good, live); err != nil {
		t.Fatalf("sweepPath refused a real quarantined sandbox: %v", err)
	}
	mk("ctltest-20260914t111111z")
	if _, err := sweepPath(root, "ctltest-20260914t111111z", live); err != nil {
		t.Fatalf("sweepPath refused an orphan sandbox tree with no registry row: %v", err)
	}
	// The tree a rolled-back create or restore renames aside. It has no
	// registry row (a row's name can hold no dot), nothing runs from it, and
	// nothing else in the control plane will ever remove it.
	failed := "ctltest-20260914t123000z-r.failed-20260914T124500Z"
	mk(failed)
	if _, err := sweepPath(root, failed, live); err != nil {
		t.Fatalf("sweepPath refused the `.failed-` tree a rolled-back restore leaves: %v", err)
	}

	refused := []string{
		"dev.failed-20260914T124500Z",              // a production tenant's failed tree
		"dev.quarantined-20260914t124500z",         // a production tenant's quarantine
		"asm",                                      // a live tenant
		"ctltest-20260914t123000z",                 // a sandbox that still has a registry row
		"ctltest-20260914t123000z.quarantined",     // no timestamp: not the shape decommission writes
		"ctltest.quarantined-20260914t124500z",     // no stamp after the prefix
		"..",                                       // the parent directory
		"../tenants",                               // an escape
		"ctltest-x.quarantined-y/../../etc",        // an escape wearing the right name
		"CTLTEST-20260914t1.quarantined-20260914t", // the prefix is lowercase, like the names
	}
	for _, name := range refused {
		if p, err := sweepPath(root, name, live); err == nil {
			t.Errorf("sweepPath(%q) returned %q; it must refuse everything but a quarantined sandbox tree", name, p)
		}
	}

	// A symlink wearing a sweepable name, pointing at somebody else's tree.
	victim := mk("a-production-tenant")
	link := filepath.Join(root, "ctltest-20260101t000000z.quarantined-20260101t000001z")
	if err := os.Symlink(victim, link); err != nil {
		t.Fatal(err)
	}
	if _, err := sweepPath(root, filepath.Base(link), live); err == nil {
		t.Error("sweepPath followed a symlink out of the sandbox and would have removed a production tree")
	}
	if _, err := os.Stat(victim); err != nil {
		t.Errorf("the victim tree is gone: %v", err)
	}
}

// The row half of the sweep: sandbox rows go, and a row that is named like a
// sandbox but sits on a production block is REFUSED rather than deleted —
// deleting it would destroy the evidence of how it came to exist.
func TestSweepDeletesOnlySandboxRows(t *testing.T) {
	s, _, _ := newFixtureSelftest(t)
	f, err := loadForRead(s.registryPath)
	if err != nil {
		t.Fatal(err)
	}
	sandbox := registry.NewTenant(fixturePrimary, fixturePrimary)
	sandbox.Ports = paths.BlockAt(paths.SelftestBase, 0, 0)
	sandbox.Ports.Index = registry.SandboxIndexBase
	prod := registry.NewTenant("dev", "dev")
	prod.Ports = paths.Block(0)
	for _, t2 := range []*registry.Tenant{sandbox, prod} {
		fillFixtureRow(s.roots, t2, "quarantined")
		f.Tenants[t2.Name] = t2
		f.DisplayOrder = append(f.DisplayOrder, t2.Name)
	}
	if err := registry.Save(s.registryPath, f, "test"); err != nil {
		t.Fatal(err)
	}

	removed, refused, err := s.sweep(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(refused) != 0 {
		t.Errorf("unexpected refusals: %v", refused)
	}
	if strings.Join(removed, " ") != "registry row "+fixturePrimary {
		t.Errorf("removed = %v, want only the sandbox row", removed)
	}
	after, err := loadForRead(s.registryPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := after.Tenants["dev"]; !ok {
		t.Fatal("the sweep deleted a production tenant's row")
	}
	if _, ok := after.Tenants[fixturePrimary]; ok {
		t.Error("the sandbox row survived the sweep")
	}

	// And a row wearing the sandbox NAME on a production BLOCK is refused.
	impostor := registry.NewTenant("ctltest-impostor", "ctltest-impostor")
	impostor.Ports = paths.Block(7)
	fillFixtureRow(s.roots, impostor, "active")
	after.Tenants[impostor.Name] = impostor
	after.DisplayOrder = append(after.DisplayOrder, impostor.Name)
	if err := registry.Save(s.registryPath, after, "test"); err != nil {
		t.Fatal(err)
	}
	_, refused, err = s.sweep(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(refused) != 1 || !strings.Contains(refused[0], "port block") {
		t.Fatalf("refusals = %v, want one naming the port block", refused)
	}
	final, err := loadForRead(s.registryPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := final.Tenants[impostor.Name]; !ok {
		t.Error("a row on a production block was deleted because of its NAME")
	}
}

// ---------------------------------------------------------------- --boot

// The checklist renders each fact as its own named line, and a host missing
// linger is a FAIL rather than a crash.
func TestBootChecklistReadsTheHostFacts(t *testing.T) {
	s, _, _ := newFixtureSelftest(t)
	s.host = &hostfacts.Fake{Self: "wilke"}
	checks := s.bootChecklist(context.Background())
	got := map[string]checkVerdict{}
	for _, c := range checks {
		got[c.Name] = c.Verdict
	}
	if got["linger"] != checkFail {
		t.Errorf("linger on a host without it = %q, want FAIL", got["linger"])
	}
	// The drop-in is a root item on the DAEMON account; reporting a FAIL for an
	// operator's own account would be a finding nobody can act on.
	if got["user@ drop-in"] != checkNA {
		t.Errorf("drop-in as wilke = %q, want n/a", got["user@ drop-in"])
	}

	// With linger, the daemon account and a complete drop-in, the same facts
	// read green.
	s.host = &hostfacts.Fake{
		Self:      ctlServiceUser,
		Lingering: map[string]bool{ctlServiceUser: true},
		DropIns: map[int]hostfacts.DropIn{os.Getuid(): {
			Present: true, SystemdUnitPath: "/rag/config/ctl/units:",
			RequiresMountsFor: []string{"/rag"},
			Files:             []string{fmt.Sprintf("/etc/systemd/system/user@%d.service.d/ragstack.conf", os.Getuid())},
		}},
	}
	got = map[string]checkVerdict{}
	for _, c := range s.bootChecklist(context.Background()) {
		got[c.Name] = c.Verdict
	}
	if got["linger"] != checkPass || got["user@ drop-in"] != checkPass {
		t.Errorf("a host with linger and a drop-in reads %v", got)
	}
}

// A drop-in that exists but does not wait for /rag is the failure this check is
// FOR: the manager starts, finds no /rag, and every unit's condition is false.
func TestBootChecklistFailsADropInThatDoesNotWaitForRag(t *testing.T) {
	s, _, _ := newFixtureSelftest(t)
	s.host = &hostfacts.Fake{
		Self:      ctlServiceUser,
		Lingering: map[string]bool{ctlServiceUser: true},
		DropIns: map[int]hostfacts.DropIn{os.Getuid(): {
			Present: true, SystemdUnitPath: "/rag/config/ctl/units:",
			Files: []string{"/etc/systemd/system/user@10078.service.d/ragstack.conf"},
		}},
	}
	for _, c := range s.bootChecklist(context.Background()) {
		if c.Name != "user@ drop-in" {
			continue
		}
		if c.Verdict != checkFail || !strings.Contains(c.Detail, "RequiresMountsFor") {
			t.Fatalf("drop-in check = %s %q", c.Verdict, c.Detail)
		}
		return
	}
	t.Fatal("no drop-in check was produced")
}

// `--boot` with a FAIL exits 3: the host will not bring its tenants back, and
// that is a refusal to certify rather than a job that failed.
func TestBootOnlyExitsRefusedOnAFail(t *testing.T) {
	s, _, _ := newFixtureSelftest(t)
	s.opts.boot = true
	if rc := s.runBootOnly(context.Background()); rc != exitRefused {
		t.Fatalf("rc %d, want %d", rc, exitRefused)
	}
}

// ---------------------------------------------------------------- refusals

// A selftest pointed at a daemon would create tenants on that daemon's host and
// then look for the evidence on this one.
func TestSelftestRefusesAServer(t *testing.T) {
	rc, _, errs := capture(t, "selftest", "--server", "http://127.0.0.1:23990")
	if rc != exitRefused {
		t.Fatalf("rc %d, want %d (%s)", rc, exitRefused, errs)
	}
	if !strings.Contains(errs, "runs the engine in this process") {
		t.Errorf("the refusal does not say why: %s", errs)
	}
}

// Without a prepared artifact there is nothing to create a tenant from, and the
// refusal has to say what to run instead.
func TestSelftestRefusesWhenNoArtifactIsPrepared(t *testing.T) {
	s, _, _ := newFixtureSelftest(t)
	f, err := loadForRead(s.registryPath)
	if err != nil {
		t.Fatal(err)
	}
	f.Artifacts = map[string]*registry.Artifact{}
	if err := registry.Save(s.registryPath, f, "test"); err != nil {
		t.Fatal(err)
	}
	s.opts.artifact = ""
	_, err = s.pickArtifact()
	if !errors.Is(err, jobs.ErrRefused) {
		t.Fatalf("pickArtifact with no artifact = %v, want a refusal", err)
	}
	if !strings.Contains(err.Error(), "fleet artifact prepare") {
		t.Errorf("the refusal does not say what to run: %v", err)
	}
}

// ---------------------------------------------------------------- es checks

// The graceful-stop pair: a log that says the node stopped and a journal
// without a SIGKILL are PASS; a journal WITH one is FAIL; evidence that is not
// there at all is n/a, because a tenant with no Elasticsearch unit has not
// failed to shut one down.
func TestElasticsearchShutdownChecksReadTheEvidence(t *testing.T) {
	s, _, _ := newFixtureSelftest(t)
	tp := paths.TenantPaths(s.roots, fixturePrimary, fixturePrimary)
	if err := os.MkdirAll(tp.LogsDir, 0o770); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(tp.LogsDir, "es-"+fixturePrimary+".log")

	verdicts := func() map[string]checkResult {
		out := map[string]checkResult{}
		for _, c := range s.esShutdownChecks(context.Background(), fixturePrimary) {
			out[c.Name] = c
		}
		return out
	}

	// No log and no journalctl: nothing to read, so nothing is claimed.
	got := verdicts()
	if got["es stopped gracefully"].Verdict != checkNA || got["es journal has no SIGKILL"].Verdict != checkNA {
		t.Errorf("with no evidence the checks claim %v", got)
	}

	if err := os.WriteFile(logPath, []byte("...\n[INFO ][o.e.n.Node] [x] stopped\n[INFO] closed\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	s.runArgv = func(context.Context, string, ...string) ([]byte, error) {
		return []byte("Sep 14 12:30:01 coconut systemd[1]: Stopped ragstack tenant.\n"), nil
	}
	got = verdicts()
	if got["es stopped gracefully"].Verdict != checkPass {
		t.Errorf("a log that says `stopped` = %s (%s)", got["es stopped gracefully"].Verdict,
			got["es stopped gracefully"].Detail)
	}
	if got["es journal has no SIGKILL"].Verdict != checkPass {
		t.Errorf("a clean journal = %s", got["es journal has no SIGKILL"].Verdict)
	}

	// A killed node: the unit "stopped" either way, which is exactly why this
	// is checked separately from the job's own outcome.
	s.runArgv = func(context.Context, string, ...string) ([]byte, error) {
		return []byte("systemd[1]: ragstack-x-es.service: Killing process 1234 with signal SIGKILL.\n"), nil
	}
	if v := verdicts()["es journal has no SIGKILL"]; v.Verdict != checkFail {
		t.Errorf("a SIGKILL in the journal = %s", v.Verdict)
	}
	if err := os.WriteFile(logPath, []byte("[INFO] starting ...\n"), 0o640); err != nil {
		t.Fatal(err)
	}
	if v := verdicts()["es stopped gracefully"]; v.Verdict != checkFail {
		t.Errorf("a log with no shutdown line = %s", v.Verdict)
	}
}

// fillFixtureRow completes a hand-built registry row so registry.Save accepts
// it: the schema requires a code tag, loopback store URLs and a 64-hex env
// hash, and a test that wrote half a row would be failing on the validator
// rather than on what it is about.
func fillFixtureRow(roots paths.Roots, t *registry.Tenant, state string) {
	tp := paths.TenantPaths(roots, t.Name, t.ManifestName)
	t.DataDir, t.Worktree, t.PythonEnv = tp.DataDir, tp.Worktree, "/rag/envs/ragstack"
	t.Code = registry.Code{Tag: "selftest"}
	t.API = registry.API{Bind: "127.0.0.1", PidFile: tp.PidFile, Log: tp.APILog}
	t.UI = registry.UI{Mode: registry.UIModeStatic, Base: "/ragstack/" + t.Name + "/ui/"}
	t.Supervisor, t.Owner, t.State = "systemd", "svcbvbrc", state
	t.DesiredBoot, t.EnvLayout = "disabled", "managed"
	t.EnvFileSHA256 = strings.Repeat("0", 64)
	t.Stores.Qdrant.URL = fmt.Sprintf("http://127.0.0.1:%d", t.Ports.QdrantHTTP)
	t.Stores.Elasticsearch.URL = fmt.Sprintf("http://127.0.0.1:%d", t.Ports.ESHTTP)
	t.Stores.Postgres = registry.SQLiteStore()
}

// ---------------------------------------------------------------- exit codes

// stubEngine is a jobs.Engine that refuses every Submit with one error. It is
// how the exit-code classification is tested without a host that can be made
// red.
type stubEngine struct{ err error }

func (e stubEngine) Submit(context.Context, jobs.Request) (*model.Plan, *model.Job, error) {
	return nil, nil, e.err
}
func (e stubEngine) Get(context.Context, string) (*model.Job, error) { return nil, e.err }
func (e stubEngine) List(context.Context, jobs.ListFilter) ([]model.Job, bool, error) {
	return nil, false, e.err
}
func (e stubEngine) StepLog(context.Context, string, int) (string, error) { return "", e.err }
func (e stubEngine) Resume(context.Context, string, jobs.Principal) (*model.Job, error) {
	return nil, e.err
}
func (e stubEngine) Continue(context.Context, string, jobs.Principal) (*model.Job, error) {
	return nil, e.err
}
func (e stubEngine) Cancel(context.Context, string, jobs.Principal, string) (*model.Job, error) {
	return nil, e.err
}
func (e stubEngine) Secrets(context.Context, string, jobs.Principal) (*model.SecretsResponse, error) {
	return nil, e.err
}
func (e stubEngine) Audit(context.Context, int) ([]model.AuditRow, bool, error) {
	return nil, false, e.err
}
func (e stubEngine) Reconcile(context.Context) ([]string, error) { return nil, e.err }

// A RED doctor is a REFUSAL — exit 3, the code the runbook documents — not the
// exit 4 of a failed job. The engine answers it with ErrDoctorRed rather than
// ErrRefused, and a classifier that only knew the latter sent an operator
// looking for a broken step when what happened is that the host is not fit to
// be operated on.
func TestARedDoctorExitsRefusedAndSaysNothingAboutSweeping(t *testing.T) {
	s, _, _ := newFixtureSelftest(t)
	s.eng = stubEngine{err: &jobs.RefusalError{
		Err: fmt.Errorf("%w: red; the host has 2 finding(s)", jobs.ErrDoctorRed),
		Extra: map[string]any{
			"doctor_hash": "sha256:" + strings.Repeat("a", 64), "status": string(model.StatusRed),
		},
	}}
	errs := captureStderr(t, func() {
		if rc := s.main(context.Background()); rc != exitRefused {
			t.Errorf("a red doctor exited %d, want %d", rc, exitRefused)
		}
	})
	if !strings.Contains(errs, "refused") {
		t.Errorf("stderr does not report a refusal: %s", errs)
	}
	// No job was ever accepted, so nothing of the sandbox exists: advice to
	// sweep one would send an operator after a leftover that is not there.
	if strings.Contains(errs, "--sweep") {
		t.Errorf("a refusal before any job ran advised a sweep: %s", errs)
	}
}

// A failed CHECK no longer suppresses the sweep.
//
// Every JOB succeeded to get this far, so both sandboxes are decommissioned and
// quarantined: there is nothing live to inspect, and leaving the trees behind
// exhausted the five sandbox blocks in three runs — which is exactly the
// acceptance ("run it three times"). The FAIL is still in the report and the
// run still exits 4.
func TestAFailedCheckStillSweepsTheSandboxes(t *testing.T) {
	s, _, out := newFixtureSelftest(t)
	// A check that fails, injected before the run: `execute` appends its own
	// checks to this slice and asks `failedChecks()` nothing until the end.
	s.checks = append(s.checks, checkResult{Name: "injected", Verdict: checkFail, Detail: "a check the host failed"})
	if err := s.execute(context.Background()); err != nil {
		t.Fatalf("selftest.execute: %v\n%s", err, out.String())
	}
	if s.failedChecks() == 0 {
		t.Fatal("the injected FAIL is gone; this case is about a run that has one")
	}
	swept := false
	for _, c := range s.checks {
		if c.Name == "sweep" && c.Verdict == checkPass {
			swept = true
		}
	}
	if !swept {
		t.Errorf("a run with a failed check did not sweep: %v", s.checks)
	}
	f, err := loadForRead(s.registryPath)
	if err != nil {
		t.Fatal(err)
	}
	for name := range f.Tenants {
		t.Errorf("the sweep left the registry row %s behind", name)
	}
	// And the run still reports the failure: `main` turns a failed check into
	// exit 4 whether or not the trees were swept.
	if s.failedChecks() != 1 {
		t.Errorf("failed checks = %d, want the injected one", s.failedChecks())
	}
}

// --keep is the one thing that stops the sweep, and it says so.
func TestKeepLeavesTheSandboxesAndSaysHowToRemoveThem(t *testing.T) {
	s, _, out := newFixtureSelftest(t)
	s.opts.keep = true
	if err := s.execute(context.Background()); err != nil {
		t.Fatalf("selftest.execute: %v\n%s", err, out.String())
	}
	f, err := loadForRead(s.registryPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := f.Tenants[fixturePrimary]; !ok {
		t.Errorf("--keep swept the sandbox row anyway; the registry holds %d tenant(s)", len(f.Tenants))
	}
	errs := captureStderr(t, s.sayHowToSweep)
	if !strings.Contains(errs, "--sweep") {
		t.Errorf("--keep does not say how to remove what it kept: %q", errs)
	}
}

// captureStderr runs fn with the package's stderr redirected, and returns what
// it wrote.
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	var buf bytes.Buffer
	old := stderr
	stderr = &buf
	defer func() { stderr = old }()
	fn()
	return buf.String()
}

// The same sequence under the other supervisor.
//
// It is a whole second run rather than an assertion bolted onto the first
// because the supervisor is not a detail of a step — it is which half of the
// control plane the run exercises. Under `instance` the sandbox is created
// with no unit files, its stores come up as named apptainer instances, its
// API is a detached process with a pidfile, and the post-checks read the
// instance table and that pidfile instead of `systemctl show`.
func TestSelftestRunsTheWholeSequenceUnderTheInstanceSupervisor(t *testing.T) {
	s, fake, out := newFixtureSelftestWith(t, "instance")
	err := s.execute(context.Background())
	s.report()
	if err != nil && !isLandsInPRD(err) {
		t.Fatalf("selftest.execute: %v\n%s", err, out.String())
	}

	log := strings.Join(fake.CallKeys(), "\n")
	if strings.Contains(log, "systemd.Link(") || strings.Contains(log, "systemd.Start(") {
		t.Errorf("an instance-mode selftest drove systemd:\n%s", log)
	}
	for _, want := range []string{
		"instances.Run(qdrant-" + fixturePrimary,
		"instances.Run(elasticsearch-" + fixturePrimary,
		"proc.Spawn(",
		"instances.Stop(qdrant-" + fixturePrimary,
	} {
		if !strings.Contains(log, want) {
			t.Errorf("no %q in the call log:\n%s", want, log)
		}
	}
	// The run says which supervisor it proved, so a report in a runbook is
	// self-describing.
	if !strings.Contains(out.String(), "supervisor instance") {
		t.Errorf("the run does not name its supervisor:\n%s", out.String())
	}
	// The journal check is n/a — there is no unit to have one — and the
	// post-check that replaces `systemd knows no unit` is the instance one.
	var sawNA, sawInstanceCheck bool
	for _, c := range s.checks {
		if c.Name == "es journal has no SIGKILL" && c.Verdict == checkNA {
			sawNA = true
		}
		if strings.HasSuffix(c.Name, ": no instance, no pidfile") {
			sawInstanceCheck = true
			if c.Verdict == checkFail {
				t.Errorf("%s: %s", c.Name, c.Detail)
			}
		}
		if strings.HasSuffix(c.Name, ": systemd knows no unit") {
			t.Errorf("an instance-mode run asked systemd about units: %s", c.Detail)
		}
	}
	if !sawNA {
		t.Errorf("the journal check is not n/a under instance mode")
	}
	if !sawInstanceCheck {
		t.Errorf("no instance post-check ran; checks = %v", s.checks)
	}
	// #741: the stores answered after the create; the drill KILLed the ES JVM,
	// `start --only es` named the zombie and healed it, and the stores answered
	// again — all three PASS on the fixture host, which models the zombie.
	verdicts := map[string]checkResult{}
	for _, c := range s.checks {
		verdicts[c.Name] = c
	}
	for _, name := range []string{"stores answer after start", "zombie es healed by start --only es",
		"stores answer after the zombie heal"} {
		if c, ok := verdicts[name]; !ok || c.Verdict != checkPass {
			t.Errorf("check %q = %+v (ran %v), want PASS", name, c, ok)
		}
	}
	var drill *stepResult
	for i := range s.steps {
		if s.steps[i].Name == "start --only es (zombie)" {
			drill = &s.steps[i]
		}
	}
	if drill == nil || drill.State != string(model.JobSucceeded) {
		t.Errorf("the zombie drill's start did not run or did not succeed: %+v", drill)
	}
	if !strings.Contains(log, "instances.Stop(elasticsearch-"+fixturePrimary+",ctl)") {
		t.Errorf("the zombie was never stopped:\n%s", log)
	}
	if s.failedChecks() > 0 {
		t.Errorf("%d check(s) failed:\n%s", s.failedChecks(), out.String())
	}
}

// --supervisor is validated before anything is built.
func TestSelftestRefusesAnUnknownSupervisor(t *testing.T) {
	if rc, _, _ := capture(t, "selftest", "--supervisor", "sysvinit"); rc != exitUsage {
		t.Errorf("rc %d, want %d", rc, exitUsage)
	}
}

// With a backup recipient in the run's own config dir, the RESTORED sandbox
// (running) is decommissioned through the archive: a fenced, checked bundle
// with the secrets sealed, then the quarantine — and the row records both. The
// primary (stopped by then) takes --archive=false. Both supervisors.
func TestSelftestArchivesTheRestoredSandboxWhenARecipientExists(t *testing.T) {
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	for _, sup := range []string{"systemd", "instance"} {
		t.Run(sup, func(t *testing.T) {
			s, fake, out := newFixtureSelftestRecipients(t, sup, "# throwaway selftest recipient\n"+
				id.Recipient().String()+"\n")
			s.opts.keep = true // leave the rows, so the record can be read back
			if err := s.execute(context.Background()); err != nil {
				s.report()
				t.Fatalf("selftest.execute: %v\n%s", err, out.String())
			}
			s.report()
			if s.failedChecks() > 0 {
				t.Fatalf("%d check(s) failed:\n%s", s.failedChecks(), out.String())
			}
			var sawArchive bool
			for _, c := range s.checks {
				if c.Name == fixtureRestored+": archived and quarantine recorded" && c.Verdict == checkPass {
					sawArchive = true
				}
			}
			if !sawArchive {
				t.Fatalf("no passing archive check for %s:\n%s", fixtureRestored, out.String())
			}
			row, err := s.tenantRow(fixtureRestored)
			if err != nil {
				t.Fatal(err)
			}
			sealed, err := fake.Files().ReadFile(context.Background(),
				filepath.Join(string(row.Quarantine.Bundle), "secrets.age"))
			if err != nil {
				t.Fatalf("the archive has no secrets.age: %v", err)
			}
			if _, err := seal.Unseal([]age.Identity{id}, sealed); err != nil {
				t.Fatalf("the throwaway identity cannot open the archive: %v", err)
			}
			primary, err := s.tenantRow(fixturePrimary)
			if err != nil {
				t.Fatal(err)
			}
			if primary.Quarantine == nil || primary.State != registry.StateQuarantined {
				t.Errorf("the primary's row = %s / %+v", primary.State, primary.Quarantine)
			}
		})
	}
}

// Without a recipient the run stays green and says the archive was not
// exercised.
func TestSelftestSaysWhenTheArchiveWasNotExercised(t *testing.T) {
	s, _, out := newFixtureSelftest(t)
	if err := s.execute(context.Background()); err != nil {
		t.Fatalf("selftest.execute: %v\n%s", err, out.String())
	}
	for _, c := range s.checks {
		if c.Name == "decommission --archive" {
			if c.Verdict != checkNA || !strings.Contains(c.Detail, "backup-identity init") {
				t.Errorf("archive check = %+v", c)
			}
			return
		}
	}
	t.Errorf("the report does not say the archive was skipped")
}
