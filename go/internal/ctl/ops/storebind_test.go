package ops

import (
	"errors"
	"strings"
	"testing"

	"github.com/ragstack/ragstack/internal/ctl/jobs"
	"github.com/ragstack/ragstack/internal/ctl/registry"
	"github.com/ragstack/ragstack/internal/ctl/render"
)

// set-store-bind (GHSA-w4w3-v9g6-hx87): one registry field, restart_pending,
// no process touched, and the renderer follows the row.

func TestSetStoreBindWritesTheRegistryAndNothingElse(t *testing.T) {
	oc, fake := fixture(t, "dev", managed)
	if oc.Fleet.Tenants["dev"].Stores.Bind != "" {
		t.Fatal("fixture already sets stores.bind")
	}
	p := plan(t, oc, "set-store-bind", map[string]any{"bind": "all"})
	if got := titles(p); len(got) != 1 || !strings.HasPrefix(got[0], "registry: record stores.bind = all (was loopback)") {
		t.Fatalf("steps = %v, want one registry write", got)
	}
	if p.Plan.RequiresConfirm {
		t.Error("set-store-bind touches no process: it is not destructive")
	}
	joined := strings.Join(p.Plan.Warnings, " ")
	for _, want := range []string{"every interface", "restart dev --only qdrant,es", "Nothing here restarts them"} {
		if !strings.Contains(joined, want) {
			t.Errorf("plan warnings %q do not mention %q", joined, want)
		}
	}

	r := newRunner(oc, fake)
	r.runAll(t, p)
	row := oc.Fleet.Tenants["dev"]
	if row.Stores.Bind != registry.StoreBindAll {
		t.Errorf("stores.bind = %q, want all", row.Stores.Bind)
	}
	if !row.RestartPending {
		t.Error("the row does not say a restart is pending, but the running stores keep the old bind")
	}
	if _, ok := row.LastOps["set-store-bind"]; ok {
		t.Error("a last_ops entry was written; older binaries validate last_ops' keys")
	}
	for _, call := range fake.CallKeys() {
		if strings.HasPrefix(call, "proc.") || strings.HasPrefix(call, "systemd.") ||
			strings.HasPrefix(call, "instances.") || strings.HasPrefix(call, "gateway.") {
			t.Errorf("set-store-bind touched the host: %s", call)
		}
	}
	// The renderer follows the row.
	st, err := render.StoreArgv(row, render.LegQdrant, render.UnitConfig{RagRoot: oc.Roots.RagRoot, CtlStateDir: oc.Roots.CtlStateDir, AllowOffLayoutDataDir: true})
	if err != nil {
		t.Fatalf("rendering the qdrant argv: %v", err)
	}
	if st.Env["QDRANT__SERVICE__HOST"] != "0.0.0.0" {
		t.Errorf("the rendered qdrant host is %q after set-store-bind all", st.Env["QDRANT__SERVICE__HOST"])
	}

	// Back to loopback writes the ABSENT field, and rolling that back
	// restores `all`.
	p = plan(t, oc, "set-store-bind", map[string]any{"bind": "loopback"})
	r = newRunner(oc, fake) // a second job: its own step records
	r.runAll(t, p)
	if got := oc.Fleet.Tenants["dev"].Stores.Bind; got != "" {
		t.Errorf("stores.bind = %q after loopback, want absent (the default is spelled by absence)", got)
	}
	if _, err := r.rollback(p.Steps[0]); err != nil {
		t.Fatalf("rollback: %v", err)
	}
	if got := oc.Fleet.Tenants["dev"].Stores.Bind; got != registry.StoreBindAll {
		t.Errorf("stores.bind after the rollback = %q, want all", got)
	}
}

func TestSetStoreBindToTheRecordedValueIsANoOp(t *testing.T) {
	oc, fake := fixture(t, "dev", managed)
	p := plan(t, oc, "set-store-bind", map[string]any{"bind": "loopback"})
	if got := titles(p); len(got) != 1 || !strings.Contains(got[0], "already loopback") {
		t.Fatalf("steps = %v, want the no-op step", got)
	}
	newRunner(oc, fake).runAll(t, p)
	if oc.Fleet.Tenants["dev"].RestartPending {
		t.Error("a no-op raised restart_pending")
	}
}

func TestSetStoreBindValidatesItsArguments(t *testing.T) {
	op, _ := NewRegistry(Deps{}).Lookup("set-store-bind")
	for _, args := range []map[string]any{
		{"bind": "0.0.0.0"}, {"bind": "127.0.0.1"}, {"bind": "ALL"}, {},
	} {
		if err := op.Validate(args); err == nil || !errors.Is(err, jobs.ErrValidation) {
			t.Errorf("Validate(%v) = %v, want a validation error", args, err)
		}
	}
}
