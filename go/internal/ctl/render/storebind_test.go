package render

import (
	"strings"
	"testing"

	"github.com/ragstack/ragstack/internal/ctl/registry"
)

// stores.bind (GHSA-w4w3-v9g6-hx87): the listen address of a tenant's own
// qdrant and elasticsearch is rendered from the row, by ONE function, into
// both launch descriptions — StoreArgv (units + instance supervisor) and UpSh
// (the shell form).

// bindRendered is what each render path says about the two stores' address.
type bindRendered struct {
	qdrantHost, esNetworkHost string
}

func argvBind(t *testing.T, tn *registry.Tenant) bindRendered {
	t.Helper()
	q, err := StoreArgv(tn, LegQdrant, UnitConfig{})
	if err != nil {
		t.Fatal(err)
	}
	es, err := StoreArgv(tn, LegES, UnitConfig{})
	if err != nil {
		t.Fatal(err)
	}
	var got bindRendered
	got.qdrantHost = q.Env["QDRANT__SERVICE__HOST"]
	n := 0
	for _, a := range es.Args {
		if v, ok := strings.CutPrefix(a, "-Enetwork.host="); ok {
			got.esNetworkHost = v
			n++
		}
		for _, other := range []string{"-Ehttp.host=", "-Etransport.host=", "-Ehttp.bind_host=", "-Etransport.bind_host="} {
			if strings.HasPrefix(a, other) {
				t.Errorf("es argv carries %s, which would override network.host for one listener only", a)
			}
		}
	}
	if n != 1 {
		t.Errorf("es argv carries %d -Enetwork.host arguments, want exactly 1: %v", n, es.Args)
	}
	return got
}

func upShBind(t *testing.T, tn *registry.Tenant) bindRendered {
	t.Helper()
	b, err := UpSh(tn, StoreOptions{Images: "/rag/apptainer/images"})
	if err != nil {
		t.Fatal(err)
	}
	var got bindRendered
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSuffix(strings.TrimSpace(line), " \\")
		if v, ok := strings.CutPrefix(line, "--env QDRANT__SERVICE__HOST="); ok {
			got.qdrantHost = v
		}
		if v, ok := strings.CutPrefix(line, "-Enetwork.host="); ok {
			got.esNetworkHost = v
		}
	}
	return got
}

func TestStoresBindLoopbackByDefaultInBothRenderPaths(t *testing.T) {
	tn := managedTenant("sandbox", 4, "enabled", registry.UIModeStatic)
	if tn.Stores.Bind != "" {
		t.Fatalf("fixture sets stores.bind = %q; this test is about the absent default", tn.Stores.Bind)
	}
	want := bindRendered{qdrantHost: "127.0.0.1", esNetworkHost: "_local_"}
	if got := argvBind(t, tn); got != want {
		t.Errorf("StoreArgv renders %+v for an absent stores.bind, want %+v", got, want)
	}
	if got := upShBind(t, tn); got != want {
		t.Errorf("UpSh renders %+v for an absent stores.bind, want %+v", got, want)
	}
	// The explicit spelling is the same thing.
	tn.Stores.Bind = registry.StoreBindLoopback
	if got := argvBind(t, tn); got != want {
		t.Errorf("StoreArgv renders %+v for stores.bind=loopback, want %+v", got, want)
	}
	if got := upShBind(t, tn); got != want {
		t.Errorf("UpSh renders %+v for stores.bind=loopback, want %+v", got, want)
	}
}

func TestStoresBindAllIsRenderedOnlyWhenTheRowSaysSo(t *testing.T) {
	tn := managedTenant("sandbox", 4, "enabled", registry.UIModeStatic)
	postgresLocal(tn)
	tn.Stores.Bind = registry.StoreBindAll
	want := bindRendered{qdrantHost: "0.0.0.0", esNetworkHost: "0.0.0.0"}
	if got := argvBind(t, tn); got != want {
		t.Errorf("StoreArgv renders %+v for stores.bind=all, want %+v", got, want)
	}
	if got := upShBind(t, tn); got != want {
		t.Errorf("UpSh renders %+v for stores.bind=all, want %+v", got, want)
	}
	// A local postgres is not widened by it.
	pg, err := StoreArgv(tn, LegPostgres, UnitConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(pg.CommandLine(), "listen_addresses=127.0.0.1") {
		t.Errorf("stores.bind=all changed the postgres listen address: %s", pg.CommandLine())
	}
}

func TestStoresBindUnknownValueIsRefusedByBothRenderPaths(t *testing.T) {
	for _, bad := range []string{"0.0.0.0", "127.0.0.1", "public", "Loopback", " all"} {
		tn := managedTenant("sandbox", 4, "enabled", registry.UIModeStatic)
		tn.Stores.Bind = bad
		for _, leg := range []string{LegQdrant, LegES} {
			if _, err := StoreArgv(tn, leg, UnitConfig{}); err == nil {
				t.Errorf("StoreArgv(%s) rendered stores.bind=%q", leg, bad)
			}
		}
		if _, err := UpSh(tn, StoreOptions{Images: "/rag/apptainer/images"}); err == nil {
			t.Errorf("UpSh rendered stores.bind=%q", bad)
		}
		if _, err := Units(tn, UnitConfig{}); err == nil {
			t.Errorf("Units rendered stores.bind=%q", bad)
		}
	}
}

// The unit goldens are the deployed form: the address is in them.
func TestUnitsCarryTheLoopbackBind(t *testing.T) {
	tn := managedTenant("sandbox", 4, "enabled", registry.UIModeStatic)
	units, err := Units(tn, UnitConfig{})
	if err != nil {
		t.Fatal(err)
	}
	q := execStartOf(t, string(units["ragstack-sandbox-qdrant.service"]))
	if !strings.Contains(q, "--env QDRANT__SERVICE__HOST=127.0.0.1 ") {
		t.Errorf("qdrant unit ExecStart lacks the loopback host: %s", q)
	}
	es := execStartOf(t, string(units["ragstack-sandbox-es.service"]))
	if !strings.Contains(es, " -Enetwork.host=_local_ ") {
		t.Errorf("es unit ExecStart lacks network.host=_local_: %s", es)
	}
	for _, line := range []string{q, es} {
		if strings.Contains(line, "0.0.0.0") {
			t.Errorf("a default-row store unit names 0.0.0.0: %s", line)
		}
	}
}
