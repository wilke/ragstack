package registry

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// stores.bind (GHSA-w4w3-v9g6-hx87): optional, absent = loopback, and the
// default is spelled by absence so existing rows stay byte-identical.

func TestARegistryWithoutStoresBindIsByteIdentical(t *testing.T) {
	raw, err := os.ReadFile(goldenPrePRF)
	if err != nil {
		t.Fatal(err)
	}
	f, err := LoadNoRepair(goldenPrePRF)
	if err != nil {
		t.Fatalf("the golden registry was refused: %v", err)
	}
	for name, tn := range f.Tenants {
		if tn.Stores.Bind != "" {
			t.Errorf("%s: stores.bind = %q, want absent", name, tn.Stores.Bind)
		}
		if got := tn.Stores.EffectiveStoreBind(); got != StoreBindLoopback {
			t.Errorf("%s: an absent stores.bind means %q, want loopback", name, got)
		}
	}
	out, err := Marshal(f)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out, raw) {
		t.Fatalf("re-marshal is not byte-identical:\n%s", firstDiff(raw, out))
	}
	b, err := Marshal(LiveFixture())
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Tenants map[string]struct {
			Stores map[string]json.RawMessage `json:"stores"`
		} `json:"tenants"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	for name, tn := range doc.Tenants {
		if _, ok := tn.Stores["bind"]; ok {
			t.Errorf("%s: stores serialised an absent bind", name)
		}
	}
}

func TestStoresBindValuesRoundTripAndOthersAreRefused(t *testing.T) {
	for _, v := range []string{StoreBindAll, StoreBindLoopback} {
		f := LiveFixture()
		f.Tenants["dev"].Stores.Bind = v
		reg := filepath.Join(t.TempDir(), "registry.json")
		if err := Save(reg, f, "local:1000"); err != nil {
			t.Fatalf("stores.bind=%q was refused: %v", v, err)
		}
		back, err := LoadNoRepair(reg)
		if err != nil {
			t.Fatalf("stores.bind=%q does not load back: %v", v, err)
		}
		if got := back.Tenants["dev"].Stores.Bind; got != v {
			t.Errorf("stores.bind = %q after a round trip, want %q", got, v)
		}
	}
	for _, bad := range []string{"0.0.0.0", "127.0.0.1", "localhost", "ALL", "public"} {
		f := LiveFixture()
		f.Tenants["dev"].Stores.Bind = bad
		err := f.ValidateContract()
		if err == nil || !strings.Contains(err.Error(), "/stores/bind") {
			t.Errorf("stores.bind=%q: ValidateContract = %v, want a /stores/bind refusal", bad, err)
		}
	}
}
