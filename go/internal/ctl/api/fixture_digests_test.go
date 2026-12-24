package api

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/ragstack/ragstack/internal/ctl/envfile"
	"github.com/ragstack/ragstack/internal/ctl/paths"
	"github.com/ragstack/ragstack/internal/ctl/registry"
	"github.com/ragstack/ragstack/internal/tenantapi/authn"
)

// The fake-drivers fixture renders the digest form of the key ledger as
// valid JSON, derived from the same placeholder keys as the plaintext triple,
// so the two forms agree (the Go API's key table accepts the pair) and a
// fake-mode mint or revoke on the row reads all six settings.
func TestFixtureRendersTheDigestFormAsJSON(t *testing.T) {
	roots := paths.NewRoots("/rag", paths.Overrides{})
	f := registry.LiveFixture()
	tn := f.Tenants["dev"]
	tn.Keys = []registry.Key{
		{ID: "ops", Label: "ops", Role: "admin", TenantString: "dev", Fingerprint: "sha256:0000000000000001", Effective: true},
		{ID: "gowe", Label: "gowe", Role: "user", TenantString: "svc-gowe", Fingerprint: "sha256:0000000000000002", Effective: true},
	}
	ledger := []string{"API_KEYS", "API_KEY_TENANTS", "API_KEY_ROLES",
		"API_KEY_DIGESTS", "API_KEY_DIGEST_TENANTS", "API_KEY_DIGEST_ROLES"}
	refs := []registry.SecretRef{}
	for _, r := range tn.SecretRefs {
		if !strings.HasPrefix(r.Key, "API_KEY") {
			refs = append(refs, r)
		}
	}
	for _, k := range ledger {
		refs = append(refs, registry.SecretRef{Key: k, File: "secrets.env"})
	}
	tn.SecretRefs = refs
	body := fixtureFiles(roots, f)[tn.Paths(roots).SecretsEnv]
	ef, err := envfile.Parse(body)
	if err != nil {
		t.Fatalf("the fixture secrets.env does not parse: %v", err)
	}
	get := func(key string, into any) {
		t.Helper()
		v, ok := ef.Get(key)
		if !ok {
			t.Fatalf("%s is not rendered", key)
		}
		if err := json.Unmarshal([]byte(v), into); err != nil {
			t.Fatalf("%s is not JSON: %v", key, err)
		}
	}
	var keys, digests []string
	var tenants, roles, dTenants, dRoles map[string]string
	get("API_KEYS", &keys)
	get("API_KEY_TENANTS", &tenants)
	get("API_KEY_ROLES", &roles)
	get("API_KEY_DIGESTS", &digests)
	get("API_KEY_DIGEST_TENANTS", &dTenants)
	get("API_KEY_DIGEST_ROLES", &dRoles)
	if len(digests) != len(tn.Keys) || len(dTenants) != len(tn.Keys) || len(dRoles) != len(tn.Keys) {
		t.Fatalf("%d digests, %d tenants, %d roles for %d keys", len(digests), len(dTenants), len(dRoles), len(tn.Keys))
	}
	tbl, err := authn.NewKeyTableWithDigests(keys, tenants, roles, "user",
		authn.DigestKeys{List: digests, Tenants: dTenants, Roles: dRoles})
	if err != nil {
		t.Fatalf("the two rendered forms do not agree: %v", err)
	}
	if tbl.Len() != len(keys) {
		t.Errorf("%d distinct entries, want %d (each digest is the digest of a rendered plaintext key)", tbl.Len(), len(keys))
	}
}
