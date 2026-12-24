package doctor

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/ragstack/ragstack/internal/ctl/hostfacts"
	"github.com/ragstack/ragstack/internal/ctl/model"
	"github.com/ragstack/ragstack/internal/ctl/registry"
)

// store_listens_non_loopback (GHSA-w4w3-v9g6-hx87): read from the socket
// table, raised for a store the tenant owns whose listener is not loopback
// while the row asks for loopback.

const (
	devQdrantGRPC  = 24042
	devESTransport = 24044
)

func storeListeners(addr string) []hostfacts.Listener {
	var out []hostfacts.Listener
	for _, p := range []int{devQdrant, devQdrantGRPC, devES, devESTransport} {
		out = append(out, hostfacts.Listener{Port: p, Addr: addr, Pid: 3, User: "wilke"})
	}
	return out
}

func TestStoreListensNonLoopback(t *testing.T) {
	t.Run("stores started before the bind was rendered are reported per leg", func(t *testing.T) {
		w := newWorld(t)
		w.host.Ports = append(w.host.Ports, storeListeners("0.0.0.0")...)
		var got []model.Finding
		for _, f := range w.run(t).Findings {
			if f.Code == StoreListensNonLoopback {
				got = append(got, f)
			}
		}
		if len(got) != 2 {
			t.Fatalf("want one finding per leg (qdrant, elasticsearch), got %d: %+v", len(got), got)
		}
		for _, f := range got {
			if f.Level != model.LevelWarn || f.Tenant != "dev" {
				t.Errorf("finding = %+v, want a warn on dev", f)
			}
			if !strings.Contains(f.Repair, "ragstack-ctl tenant restart dev --only ") {
				t.Errorf("repair = %q, want the per-leg restart", f.Repair)
			}
		}
		joined := got[0].Detail + "\n" + got[1].Detail
		for _, want := range []string{"0.0.0.0:24041", "0.0.0.0:24042", "0.0.0.0:24043", "0.0.0.0:24044"} {
			if !strings.Contains(joined, want) {
				t.Errorf("the findings do not name %s:\n%s", want, joined)
			}
		}
	})
	t.Run("an IPv6 wildcard on one port of a leg is enough", func(t *testing.T) {
		w := newWorld(t)
		w.host.Ports = append(w.host.Ports,
			hostfacts.Listener{Port: devES, Addr: "127.0.0.1", Pid: 4},
			hostfacts.Listener{Port: devES, Addr: "::1", Pid: 4},
			hostfacts.Listener{Port: devESTransport, Addr: "::", Pid: 4})
		f, ok := byCode(w.run(t))[StoreListensNonLoopback]
		if !ok || !strings.Contains(f.Detail, ":::24044") || !strings.Contains(f.Detail, "elasticsearch") {
			t.Errorf("finding = %+v, want elasticsearch on :::24044", f)
		}
	})
	for _, c := range []struct {
		name  string
		setup func(w *world)
	}{
		{"loopback listeners are fine", func(w *world) {
			w.host.Ports = append(w.host.Ports, storeListeners("127.0.0.1")...)
			w.host.Ports = append(w.host.Ports, storeListeners("::1")...)
			w.host.Ports = append(w.host.Ports, hostfacts.Listener{Port: devQdrant, Addr: "127.0.0.2"})
		}},
		{"an unrecorded address proves nothing", func(w *world) {
			w.host.Ports = append(w.host.Ports, storeListeners("")...)
		}},
		{"stores bind all is the recorded choice", func(w *world) {
			w.tenant.Stores.Bind = registry.StoreBindAll
			w.host.Ports = append(w.host.Ports, storeListeners("0.0.0.0")...)
		}},
		{"a shared store is not checked", func(w *world) {
			w.tenant.Stores.Qdrant.Ownership = registry.OwnershipShared
			w.tenant.Stores.Elasticsearch.Ownership = registry.OwnershipShared
			w.host.Ports = append(w.host.Ports, storeListeners("0.0.0.0")...)
		}},
		{"a store that is not listening is not checked", func(w *world) {}},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t)
			c.setup(w)
			if f, ok := byCode(w.run(t))[StoreListensNonLoopback]; ok {
				t.Errorf("unexpected finding: %+v", f)
			}
		})
	}
	t.Run("a local postgres is always checked", func(t *testing.T) {
		w := newWorld(t)
		w.tenant.Stores.Bind = registry.StoreBindAll
		w.tenant.Stores.Postgres = registry.Postgres{
			Kind: registry.PostgresKindLocal, Ownership: registry.OwnershipExclusive,
			URL: "postgresql://localhost:24045", Port: registry.NullPort(w.tenant.Ports.PG),
			Instance: "postgres-dev",
			SIF:      registry.NullString(filepath.Join(w.roots.ImagesDir, "postgres.sif")),
			DataDir:  registry.NullString(filepath.Join(w.tenant.DataDir, "postgres")),
		}
		w.host.Ports = append(w.host.Ports, hostfacts.Listener{Port: w.tenant.Ports.PG, Addr: "0.0.0.0", Pid: 77})
		f, ok := byCode(w.run(t))[StoreListensNonLoopback]
		if !ok || !strings.Contains(f.Detail, "postgres") || !strings.HasSuffix(f.Repair, "--only postgres") {
			t.Errorf("finding = %+v, want the postgres leg", f)
		}
	})
}

// The finding must never block the op that repairs it, nor any other: it is
// the expected state of every store started before this release.
func TestStoreListensNonLoopbackGatesNothing(t *testing.T) {
	in := []model.Finding{{Level: model.LevelWarn, Code: StoreListensNonLoopback, Tenant: "dev"}}
	for _, op := range []string{"start", "restart", "stop", "backup", "update-code", "handover", "render-units"} {
		for _, c := range GateCodes(op, "") {
			if c == StoreListensNonLoopback {
				t.Errorf("GateCodes(%s) contains %s", op, c)
			}
		}
		for _, f := range applyPreconditions(in, op, "", nil) {
			if f.Level != model.LevelWarn {
				t.Errorf("%s is raised to %s for %s", f.Code, f.Level, op)
			}
		}
	}
}

func TestLoopbackAddr(t *testing.T) {
	for addr, want := range map[string]bool{
		"127.0.0.1": true, "127.1.2.3": true, "::1": true, "[::1]": true,
		"0.0.0.0": false, "::": false, "10.0.0.5": false, "": false,
		"[fe800000000000000000000000000001]": false,
	} {
		if got := LoopbackAddr(addr); got != want {
			t.Errorf("LoopbackAddr(%q) = %v, want %v", addr, got, want)
		}
	}
}
