package ops

// `set-store-bind` (GHSA-w4w3-v9g6-hx87): record where a tenant's own qdrant
// and elasticsearch listen — stores.bind, `loopback` (the default, written as
// an absent field) or `all`. It is set-bind's shape for the stores: ONE
// registry field plus restart_pending, no process touched. render.StoreBindFor
// reads the field for every launch description (units, the instance
// supervisor, `render up-sh`) and ops/coconut/restore.sh reads it for a hand
// start, so the value takes effect at the store's next start and not before.
//
// CLI-only (x-ctl-cli-op-args): it widens what a store is reachable from,
// which is a trusted-operator decision made on the host.

import (
	"context"
	"fmt"

	"github.com/ragstack/ragstack/internal/ctl/jobs"
	"github.com/ragstack/ragstack/internal/ctl/model"
	"github.com/ragstack/ragstack/internal/ctl/registry"
)

// storeBinds is set-store-bind's enum: the registry's stores.bind values.
var storeBinds = []string{registry.StoreBindLoopback, registry.StoreBindAll}

// StoreBindWarning is the line the CLI prints after a successful
// `set-store-bind all`: like stores.qdrant.data_dir, a row carrying the field
// is refused by a ctl binary that does not know it.
const StoreBindWarning = "warning: a registry row with stores.bind can only be read by a ctl binary that knows " +
	"the field — every other ragstack-ctl on this host (the daemon, CLI copies, cron jobs) must be this build or " +
	"newer; `ragstack-ctl registry validate` checks the registry with the binary you run it as"

func planSetStoreBind(_ context.Context, p *planner, args map[string]any) error {
	p.need(model.LockTenant, model.LockRegistry, model.LockManifest)
	bind := argStringOf(args, "bind")
	t := p.t
	if t.Quarantine != nil || t.State == registry.StateQuarantined || t.State == registry.StateDecommissioned {
		return p.refuse("%s is %s: a quarantined or decommissioned tenant's stores are not reconfigured", t.Name, t.State)
	}
	// The default is spelled by absence, so a row that goes back to loopback
	// is byte-identical to one that never left it.
	want := bind
	if bind == registry.StoreBindLoopback {
		want = ""
	}
	prev := t.Stores.Bind
	prevEff := t.Stores.EffectiveStoreBind()
	p.result["bind"] = bind
	p.result["previous_bind"] = prevEff

	owned := t.Stores.Qdrant.Ownership == registry.OwnershipExclusive ||
		t.Stores.Elasticsearch.Ownership == registry.OwnershipExclusive
	if !owned {
		p.warn("%s owns no qdrant or elasticsearch of its own: stores.bind applies only to the stores the ctl "+
			"starts for this tenant, so recording it changes nothing that runs", t.Name)
	}

	name := p.tenant
	if want == prev {
		p.result["changed"] = false
		p.add(step{
			Kind: "registry", Targets: []string{name},
			Title: fmt.Sprintf("stores.bind is already %s: nothing to write", prevEff),
			Run: func(context.Context, *jobs.StepContext) (string, error) {
				return "unchanged: stores.bind is " + prevEff, nil
			},
		})
		return nil
	}
	p.result["changed"] = true
	p.result["restart_pending"] = true

	if bind == registry.StoreBindAll {
		p.warn("`all` makes this tenant's own qdrant (HTTP and gRPC) and elasticsearch (HTTP and transport) listen " +
			"on every interface, and they have no authentication of their own. Every client on this host reaches " +
			"them over localhost, which `loopback` serves (GHSA-w4w3-v9g6-hx87)")
		p.warn("%s", StoreBindWarning)
	}

	p.add(step{
		Kind: "registry", Title: fmt.Sprintf("record stores.bind = %s (was %s)", bind, prevEff),
		Targets:    []string{name},
		WouldWrite: []model.WouldWrite{{Path: p.oc.Roots.Registry(), Mode: "0660", Preview: model.NullString("")}},
		Warnings: []string{"stores.bind is the ONE place this value lives: render.StoreBindFor reads it for the " +
			"units, the instance supervisor and `render up-sh`, and ops/coconut/restore.sh reads the same row for " +
			"a hand start"},
		Run: func(_ context.Context, sc *jobs.StepContext) (string, error) {
			save := p.op.deps.SaveFleet
			if save == nil {
				return "", fmt.Errorf("%w: the registry writer is not wired", jobs.ErrRefused)
			}
			f := sc.Ops.Fleet
			if f == nil {
				return "", fmt.Errorf("%w: the engine loaded no registry under the locks", jobs.ErrRefused)
			}
			row, ok := f.Tenants[name]
			if !ok {
				return "", fmt.Errorf("%w: %s is no longer in the registry", jobs.ErrRefused, name)
			}
			if err := sc.Checkpoint("store-bind-prev:" + row.Stores.Bind); err != nil {
				return "", err
			}
			row.Stores.Bind = want
			// The row now describes stores that are still bound the old way.
			row.RestartPending = true
			// No last_ops entry: the registry's OpVerb enum is what older
			// binaries validate last_ops' keys against (set-store-dir's rule).
			if err := save(f); err != nil {
				return "", err
			}
			return fmt.Sprintf("%s stores.bind = %s (generation %d)", name, bind, f.Generation), nil
		},
		Rollback: func(_ context.Context, sc *jobs.StepContext) (string, error) {
			save := p.op.deps.SaveFleet
			was, ok := externalIDValue(sc.Step.ExternalIDs, "store-bind-prev:")
			if !ok || save == nil {
				return "nothing was written", nil
			}
			f := sc.Ops.Fleet
			row, exists := f.Tenants[name]
			if !exists {
				return "the registry row is gone; nothing to restore", nil
			}
			row.Stores.Bind = was
			if err := save(f); err != nil {
				return "", err
			}
			return "stores.bind is " + row.Stores.EffectiveStoreBind() + " again", nil
		},
	})
	p.warn("the bind reaches qdrant and elasticsearch on their command line at START-UP: running stores keep "+
		"their current address until they are restarted (`ragstack-ctl tenant restart %s --only qdrant,es`). "+
		"Nothing here restarts them", name)
	return nil
}
