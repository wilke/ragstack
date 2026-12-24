package authn

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/ragstack/ragstack/internal/settings"
)

// Plan 5.4 stage B (step P26): API keys configured by digest.

const (
	keyD = "unit-key-delta-0000000004" // configured by digest only
	keyE = "unit-key-echo-00000000005" // never configured
)

// digestOf is the digest entry of a key: "sha256:" + hex(SHA-256(key)).
func digestOf(key string) string {
	sum := sha256.Sum256([]byte(key))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func fingerprintOf(key string) string { return digestOf(key)[:len("sha256:")+16] }

// hexOf is the part of a digest entry that must never be printed in full.
func hexOf(key string) string { return digestOf(key)[len("sha256:"):] }

func digestKeys(entries ...[3]string) DigestKeys {
	dg := DigestKeys{Tenants: map[string]string{}, Roles: map[string]string{}}
	for _, e := range entries {
		dg.List = append(dg.List, digestOf(e[0]))
		dg.Tenants[digestOf(e[0])] = e[1]
		dg.Roles[digestOf(e[0])] = e[2]
	}
	return dg
}

// The table is the union of the two forms; a key in both forms with equal
// records is one entry; a digest entry takes tenant and role from the digest
// maps only.
func TestKeyTableUnionOfDigestsAndPlaintext(t *testing.T) {
	dg := digestKeys(
		[3]string{keyD, "svc-d", "admin"},
		[3]string{keyA, "svc-a", "user"}, // also in plaintext, same record (researcher normalizes to user)
	)
	tbl, err := NewKeyTableWithDigests(
		[]string{keyA, keyB, keyC},
		map[string]string{keyA: "svc-a", keyB: "svc-b"},
		map[string]string{keyA: "researcher", keyB: "admin"},
		"user", dg)
	if err != nil {
		t.Fatal(err)
	}
	if tbl.Configured() != 5 || tbl.Len() != 4 || tbl.FromDigests() != 2 {
		t.Fatalf("configured %d, distinct %d, from digests %d", tbl.Configured(), tbl.Len(), tbl.FromDigests())
	}
	for key, want := range map[string]KeyRecord{
		keyA: {Tenant: "svc-a", Role: "user"},
		keyB: {Tenant: "svc-b", Role: "admin"},
		keyC: {Tenant: DefaultTenant, Role: "user"},
		keyD: {Tenant: "svc-d", Role: "admin"},
	} {
		want.Fingerprint = fingerprintOf(key)
		if got, ok := tbl.Lookup(key); !ok || got != want {
			t.Errorf("%v %+v, want %+v", ok, got, want)
		}
	}
	// What is not a configured key: another key, and the digest entry itself
	// (a digest is not a credential), in any spelling.
	for _, miss := range []string{keyE, "", digestOf(keyD), hexOf(keyD), strings.ToUpper(hexOf(keyD)), fingerprintOf(keyD), keyD + " "} {
		if rec, ok := tbl.Lookup(miss); ok || rec != (KeyRecord{}) {
			t.Errorf("a value that is not a configured key matched: %+v", rec)
		}
	}
	fps := strings.Join(tbl.Fingerprints(), " ")
	for _, k := range []string{keyA, keyB, keyC, keyD} {
		if !strings.Contains(fps, fingerprintOf(k)) {
			t.Errorf("fingerprint of a configured key is missing from %s", fps)
		}
	}
	if strings.Contains(fps, hexOf(keyD)) {
		t.Error("Fingerprints returns a whole digest")
	}

	// Digests alone: a keyed table with no plaintext entry at all.
	only, err := NewKeyTableWithDigests(nil, nil, nil, "admin", digestKeys([3]string{keyD, "svc-d", "user"}))
	if err != nil {
		t.Fatal(err)
	}
	if rec, ok := only.Lookup(keyD); !ok || rec.Tenant != "svc-d" || rec.Role != "user" || only.Configured() != 1 {
		t.Fatalf("digest-only table: %v %+v", ok, rec)
	}
	if _, ok := only.Lookup(keyA); ok {
		t.Fatal("digest-only table admitted another key")
	}
}

// A table built without the digest form is the table step P9 built: same
// counts, same records, same misses.
func TestKeyTableWithoutDigestsIsUnchanged(t *testing.T) {
	keys := []string{keyA, keyB, keyC, keyA, ""}
	tenants := map[string]string{keyA: "svc-a", keyB: "svc-b", "not-in-api-keys": "ghost"}
	roles := map[string]string{keyA: "admin", keyB: "researcher", "not-in-api-keys": "admin"}
	plain, err := NewKeyTable(keys, tenants, roles, "researcher")
	if err != nil {
		t.Fatal(err)
	}
	for _, dg := range []DigestKeys{{}, {List: []string{}, Tenants: map[string]string{}, Roles: map[string]string{}}} {
		with, err := NewKeyTableWithDigests(keys, tenants, roles, "researcher", dg)
		if err != nil {
			t.Fatal(err)
		}
		if with.Configured() != plain.Configured() || with.Len() != plain.Len() || with.FromDigests() != 0 ||
			strings.Join(with.Fingerprints(), ",") != strings.Join(plain.Fingerprints(), ",") {
			t.Fatalf("configured %d/%d, distinct %d/%d", with.Configured(), plain.Configured(), with.Len(), plain.Len())
		}
		for _, k := range []string{keyA, keyB, keyC, keyD, "", "not-in-api-keys", digestOf(keyA)} {
			a, okA := plain.Lookup(k)
			b, okB := with.Lookup(k)
			if okA != okB || a != b {
				t.Errorf("lookup differs: %v %+v / %v %+v", okA, a, okB, b)
			}
		}
	}
}

// Every shape of the digest form that stops the process, and what the error
// may say: the position of a list element or the fingerprint of a
// well-formed digest, never a digest and never a key.
func TestKeyTableDigestRefusals(t *testing.T) {
	dD, dA := digestOf(keyD), digestOf(keyA)
	one := func(list []string, tenants, roles map[string]string) DigestKeys {
		return DigestKeys{List: list, Tenants: tenants, Roles: roles}
	}
	ok := func(d string) (map[string]string, map[string]string) {
		return map[string]string{d: "svc-d"}, map[string]string{d: "user"}
	}
	okT, okR := ok(dD)
	upper := "sha256:" + strings.ToUpper(hexOf(keyD))
	cases := []struct {
		name string
		keys []string
		kt   map[string]string
		kr   map[string]string
		dg   DigestKeys
		want string // must be in the error
	}{
		{name: "upper-case hex", dg: one([]string{upper}, map[string]string{upper: "svc-d"}, map[string]string{upper: "user"}), want: "API_KEY_DIGESTS[0]"},
		{name: "upper-case prefix", dg: one([]string{"SHA256:" + hexOf(keyD)}, okT, okR), want: "API_KEY_DIGESTS[0]"},
		{name: "no prefix", dg: one([]string{hexOf(keyD)}, okT, okR), want: "API_KEY_DIGESTS[0]"},
		{name: "other algorithm", dg: one([]string{"sha512:" + hexOf(keyD)}, okT, okR), want: "API_KEY_DIGESTS[0]"},
		{name: "63 hex", dg: one([]string{dD[:len(dD)-1]}, okT, okR), want: "API_KEY_DIGESTS[0]"},
		{name: "65 hex", dg: one([]string{dD + "0"}, okT, okR), want: "API_KEY_DIGESTS[0]"},
		{name: "fingerprint only", dg: one([]string{fingerprintOf(keyD)}, okT, okR), want: "API_KEY_DIGESTS[0]"},
		{name: "not hex", dg: one([]string{"sha256:" + strings.Repeat("g", 64)}, okT, okR), want: "API_KEY_DIGESTS[0]"},
		{name: "leading space", dg: one([]string{" " + dD}, okT, okR), want: "API_KEY_DIGESTS[0]"},
		{name: "trailing newline", dg: one([]string{dD + "\n"}, okT, okR), want: "API_KEY_DIGESTS[0]"},
		{name: "empty element", dg: one([]string{dD, ""}, okT, okR), want: "API_KEY_DIGESTS[1]"},
		{name: "a plaintext key in the digest list", dg: one([]string{dD, keyA}, okT, okR), want: "API_KEY_DIGESTS[1]"},
		{name: "listed twice", dg: one([]string{dD, dD}, okT, okR), want: "more than once"},
		{name: "digest of the empty string", dg: one([]string{dD, digestOf("")},
			map[string]string{dD: "svc-d", digestOf(""): "svc-e"}, map[string]string{dD: "user", digestOf(""): "admin"}),
			want: "API_KEY_DIGESTS[1] is the SHA-256 of the empty string"},
		{name: "no tenant entry", dg: one([]string{dD}, map[string]string{}, okR), want: "API_KEY_DIGEST_TENANTS has no entry"},
		{name: "nil tenants", dg: one([]string{dD}, nil, okR), want: "API_KEY_DIGEST_TENANTS has no entry"},
		{name: "no role entry", dg: one([]string{dD}, okT, map[string]string{}), want: "API_KEY_DIGEST_ROLES has no entry"},
		{name: "nil roles", dg: one([]string{dD}, okT, nil), want: "API_KEY_DIGEST_ROLES has no entry"},
		{name: "tenant entry not listed", dg: one([]string{dD}, map[string]string{dD: "svc-d", dA: "svc-a"}, okR), want: "API_KEY_DIGEST_TENANTS has an entry for the key with fingerprint " + fingerprintOf(keyA)},
		{name: "role entry not listed", dg: one([]string{dD}, okT, map[string]string{dD: "user", dA: "admin"}), want: "API_KEY_DIGEST_ROLES has an entry for the key with fingerprint " + fingerprintOf(keyA)},
		{name: "maps without a list", dg: one(nil, okT, okR), want: "which is not in API_KEY_DIGESTS"},
		{name: "tenant map keyed by a plaintext key", dg: one([]string{dD}, map[string]string{dD: "svc-d", keyA: "svc-a"}, okR), want: "API_KEY_DIGEST_TENANTS has an entry whose name is not"},
		{name: "role map keyed in upper case", dg: one([]string{dD}, okT, map[string]string{dD: "user", upper: "admin"}), want: "API_KEY_DIGEST_ROLES has an entry whose name is not"},
		{name: "both forms, tenants differ", keys: []string{keyD}, kt: map[string]string{keyD: "svc-other"}, kr: map[string]string{keyD: "user"},
			dg: one([]string{dD}, okT, okR), want: "different tenants"},
		{name: "both forms, plaintext takes the default tenant", keys: []string{keyD}, kr: map[string]string{keyD: "user"},
			dg: one([]string{dD}, okT, okR), want: "different tenants"},
		{name: "both forms, roles differ", keys: []string{keyD}, kt: map[string]string{keyD: "svc-d"}, kr: map[string]string{keyD: "admin"},
			dg: one([]string{dD}, okT, okR), want: "different roles"},
		{name: "both forms, plaintext takes DEFAULT_ROLE", keys: []string{keyD}, kt: map[string]string{keyD: "svc-d"},
			dg: one([]string{dD}, okT, map[string]string{dD: "admin"}), want: "different roles"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tbl, err := NewKeyTableWithDigests(c.keys, c.kt, c.kr, "user", c.dg)
			if err == nil || tbl != nil {
				t.Fatal("accepted")
			}
			msg := err.Error()
			if !strings.Contains(msg, c.want) {
				t.Errorf("error %q does not say %q", msg, c.want)
			}
			low := strings.ToLower(msg)
			for _, k := range []string{keyA, keyD} {
				// No key, and no more of a digest than its 16-character fingerprint.
				if strings.Contains(msg, k) || strings.Contains(low, hexOf(k)[:17]) || strings.Contains(low, hexOf(k)[16:]) {
					t.Errorf("the error shows a key or a digest: %q", msg)
				}
			}
			if strings.Contains(msg, strings.Repeat("g", 8)) {
				t.Errorf("the error echoes a malformed entry: %q", msg)
			}
		})
	}
	// A conflict names the fingerprint, so an operator can find the entry.
	_, err := NewKeyTableWithDigests([]string{keyD}, map[string]string{keyD: "svc-x"}, nil, "user", one([]string{dD}, okT, okR))
	if err == nil || !strings.Contains(err.Error(), fingerprintOf(keyD)) {
		t.Fatalf("conflict error: %v", err)
	}
}

// The empty string is no key: Lookup("") matches nothing even when the
// table holds an entry for SHA-256("") (start-up refuses to build one; the
// entry is placed here directly), and no entry from either form is matched by
// it.
func TestKeyTableLookupEmptyMatchesNothing(t *testing.T) {
	tbl, err := NewKeyTableWithDigests([]string{"", keyA}, nil, map[string]string{"": "admin"}, "admin",
		digestKeys([3]string{keyD, "svc-d", "admin"}))
	if err != nil {
		t.Fatal(err)
	}
	if rec, ok := tbl.Lookup(""); ok || rec != (KeyRecord{}) {
		t.Fatalf("the empty string matched: %+v", rec)
	}
	tbl.entries = append(tbl.entries, keyEntry{digest: tbl.seal(sha256.Sum256(nil)),
		rec: KeyRecord{Tenant: "svc-e", Role: "admin", Fingerprint: fingerprintOf("")}})
	if rec, ok := tbl.Lookup(""); ok || rec != (KeyRecord{}) {
		t.Fatalf("the empty string matched an entry for its digest: %+v", rec)
	}
	for _, k := range []string{keyA, keyD} {
		if _, ok := tbl.Lookup(k); !ok {
			t.Errorf("a configured key no longer matches")
		}
	}
}

// digestEnv is newEnv plus keyD configured by digest only (svc-d, user).
func digestEnv(t testing.TB, edit func(*Config), tenant, role string) *env {
	return newEnv(t, func(c *Config) {
		d := digestOf(keyD)
		c.APIKeyDigests = settings.NewHidden([]string{d})
		c.APIKeyDigestTenants = settings.NewHidden(map[string]string{d: tenant})
		c.APIKeyDigestRoles = settings.NewHidden(map[string]string{d: role})
		if edit != nil {
			edit(c)
		}
	}, svc("svc-a", false), svc("svc-d", false))
}

// Through the Service: a digest-configured key authenticates like any other
// key, beside the plaintext ones.
func TestServiceAuthenticatesDigestKeys(t *testing.T) {
	e := digestEnv(t, nil, "svc-d", "researcher")
	p, status, _ := e.auth(keyD, "")
	if status != 200 || p.Tenant != "svc-d" || p.Role != RoleUser || p.Credential != CredentialAPIKey ||
		p.KeyFingerprint != fingerprintOf(keyD) || p.Kind() != KindService {
		t.Fatalf("%d %+v", status, p)
	}
	if p, status, _ := e.auth(keyA, ""); status != 200 || p.Tenant != "svc-a" || p.Role != RoleAdmin {
		t.Fatalf("a plaintext key beside a digest key: %d %+v", status, p)
	}
	for _, bad := range []string{"", keyE, digestOf(keyD), hexOf(keyD)} {
		if _, status, detail := e.auth(bad, ""); status != 401 || detail != MissingKey {
			t.Fatalf("%d %q", status, detail)
		}
	}
	// A digest key and a bearer credential together are still a 400.
	if _, status, detail := e.auth(keyD, bearer(e, t, "valid")); status != 400 || detail != BothCredentials {
		t.Fatalf("%d %q", status, detail)
	}

	// Digests only, no API_KEYS: the deployment is keyed. No caller is the
	// keyless "default" tenant.
	only := digestEnv(t, func(c *Config) {
		c.APIKeys = settings.NewHidden([]string(nil))
		c.APIKeyTenants = settings.NewHidden(map[string]string(nil))
		c.APIKeyRoles = settings.NewHidden(map[string]string(nil))
		c.DefaultRole = "admin"
		c.IdentityProvider = "none"
	}, "svc-d", "user")
	if _, status, detail := only.auth("", ""); status != 401 || detail != MissingKey {
		t.Fatalf("no key on a digest-only tenant: %d %q", status, detail)
	}
	if _, status, _ := only.auth(keyA, ""); status != 401 {
		t.Fatalf("an unconfigured key on a digest-only tenant: %d", status)
	}
	if p, status, _ := only.auth(keyD, ""); status != 200 || p.Tenant != "svc-d" || p.Role != RoleUser {
		t.Fatalf("digest-only tenant: %d %+v (DEFAULT_ROLE must not apply to a digest entry)", status, p)
	}
}

// Service-account keys follow the same table (plan 5.4): the disabled check
// applies to a digest-configured key exactly as to a plaintext one, with the
// same TTL cache and the same failure policy.
func TestDigestKeyServiceAccountDisabledCheck(t *testing.T) {
	e := digestEnv(t, nil, "svc-d", "user")
	if _, s, _ := e.auth(keyD, ""); s != 200 {
		t.Fatal(s)
	}
	e.store.set(svc("svc-d", true))
	if _, s, _ := e.auth(keyD, ""); s != 200 {
		t.Fatal("inside the TTL the cached verdict answers")
	}
	e.clock.add(30 * time.Second)
	if _, s, d := e.auth(keyD, ""); s != 401 || d != AccountDisabled {
		t.Fatalf("a disabled service account's digest key: %d %q", s, d)
	}
	if _, s, _ := e.auth(keyA, ""); s != 200 {
		t.Fatal("another account's key is unaffected")
	}
	e.store.set(svc("svc-d", false))
	e.svc.ResetDisabledCache()
	if _, s, _ := e.auth(keyD, ""); s != 200 {
		t.Fatal("re-enabled")
	}

	// Verified digest key, ACL database unreachable: fails OPEN, as for a
	// verified plaintext key.
	e.svc.ResetDisabledCache()
	e.store.fail(errDown)
	if p, s, _ := e.auth(keyD, ""); s != 200 || p.Tenant != "svc-d" {
		t.Fatalf("fail-open with a verified digest key: %d", s)
	}
	// An unknown key never reaches the store.
	n0, _ := e.store.counts()
	if _, s, _ := e.auth(keyE, ""); s != 401 {
		t.Fatal(s)
	}
	if n1, _ := e.store.counts(); n1 != n0 {
		t.Fatal("an unknown key caused a store read")
	}
}

// New refuses the digest form's bad values with the rules of the plaintext
// form, and every refusal of NewKeyTableWithDigests reaches New's caller.
func TestNewRefusesBadDigestSettings(t *testing.T) {
	d := digestOf(keyD)
	build := func(edit func(*Config)) error {
		cfg := Config{
			APIKeyDigests:       settings.NewHidden([]string{d}),
			APIKeyDigestTenants: settings.NewHidden(map[string]string{d: "svc-d"}),
			APIKeyDigestRoles:   settings.NewHidden(map[string]string{d: "user"}),
			DefaultRole:         "user", IdentityProvider: "none", Store: newFakeStore(),
		}
		edit(&cfg)
		_, err := New(cfg)
		return err
	}
	if err := build(func(*Config) {}); err != nil {
		t.Fatal(err)
	}
	for name, c := range map[string]struct {
		edit func(*Config)
		want string
	}{
		"unknown role": {func(c *Config) { c.APIKeyDigestRoles = settings.NewHidden(map[string]string{d: "root"}) }, "api_key_digest_roles"},
		"removed role": {func(c *Config) { c.APIKeyDigestRoles = settings.NewHidden(map[string]string{d: "manager"}) }, "api_key_digest_roles"},
		"empty role":   {func(c *Config) { c.APIKeyDigestRoles = settings.NewHidden(map[string]string{d: ""}) }, "api_key_digest_roles"},
		"blank tenant": {func(c *Config) { c.APIKeyDigestTenants = settings.NewHidden(map[string]string{d: ""}) }, "api_key_digest_tenants"},
		"padded tenant": {func(c *Config) { c.APIKeyDigestTenants = settings.NewHidden(map[string]string{d: " svc-d"}) },
			"api_key_digest_tenants"},
		"colon tenant with a provider": {func(c *Config) {
			c.IdentityProvider = "bvbrc"
			c.IssuerAllowlist = []string{"https://user.patricbrc.org/public_key"}
			c.APIKeyDigestTenants = settings.NewHidden(map[string]string{d: "bvbrc:alice"})
		}, "api_key_digest_tenants"},
		"malformed digest": {func(c *Config) { c.APIKeyDigests = settings.NewHidden([]string{strings.ToUpper(d)}) }, "API_KEY_DIGESTS[0]"},
		"missing role":     {func(c *Config) { c.APIKeyDigestRoles = settings.NewHidden(map[string]string{}) }, "API_KEY_DIGEST_ROLES has no entry"},
		"conflict with the plaintext form": {func(c *Config) {
			c.APIKeys = settings.NewHidden([]string{keyD})
			c.APIKeyTenants = settings.NewHidden(map[string]string{keyD: "svc-d"})
			c.APIKeyRoles = settings.NewHidden(map[string]string{keyD: "admin"})
		}, "different roles"},
	} {
		err := build(c.edit)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if strings.Contains(strings.ToLower(err.Error()), hexOf(keyD)[16:]) || strings.Contains(err.Error(), keyD) {
			t.Errorf("%s: the refusal shows a digest or a key: %v", name, err)
		}
	}
}

// Nothing the Service logs or prints contains a digest or a key: the
// startup line carries fingerprints and counts.
func TestNoDigestInLogsOrConfig(t *testing.T) {
	e := digestEnv(t, nil, "svc-d", "user")
	for _, key := range []string{keyD, keyA, keyE, digestOf(keyD), ""} {
		_, _, _ = e.auth(key, "")
	}
	e.store.fail(errDown)
	e.svc.ResetDisabledCache()
	_, _, _ = e.auth(keyD, "")
	e.svc.Drain()
	logs := e.logs.String()
	if !strings.Contains(logs, "authentication configured") || !strings.Contains(logs, fingerprintOf(keyD)) ||
		!strings.Contains(logs, "api_keys_from_digests=1") {
		t.Fatalf("the startup line is missing or incomplete:\n%s", logs)
	}
	for _, secret := range []string{keyD, keyA, keyE, hexOf(keyD)[:17], hexOf(keyD)[16:], hexOf(keyA)[16:]} {
		if strings.Contains(logs, secret) {
			t.Fatalf("a log line contains a key or more of a digest than its fingerprint")
		}
	}

	s, probs := settings.Load(map[string]string{
		"API_KEYS": `["` + keyA + `"]`, "API_KEY_TENANTS": `{"` + keyA + `":"svc-a"}`, "API_KEY_ROLES": `{"` + keyA + `":"admin"}`,
		"API_KEY_DIGESTS":        `["` + digestOf(keyD) + `"]`,
		"API_KEY_DIGEST_TENANTS": `{"` + digestOf(keyD) + `":"svc-d"}`,
		"API_KEY_DIGEST_ROLES":   `{"` + digestOf(keyD) + `":"user"}`,
	})
	if len(probs) > 0 {
		t.Fatal(probs)
	}
	c := ConfigFromSettings(s)
	if len(c.APIKeyDigests.Reveal()) != 1 || c.APIKeyDigestTenants.Reveal()[digestOf(keyD)] != "svc-d" ||
		c.APIKeyDigestRoles.Reveal()[digestOf(keyD)] != "user" {
		t.Fatal("ConfigFromSettings dropped the digest settings")
	}
	if text := fmt.Sprintf("%+v %#v %v", c, c, s); strings.Contains(text, hexOf(keyD)[:17]) || strings.Contains(text, keyA) {
		t.Fatal("a printed Config or Settings shows a digest or a key")
	}
	c.Store = newFakeStore()
	svc, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	for key, tenant := range map[string]string{keyA: "svc-a", keyD: "svc-d"} {
		if p, err := svc.Authenticate(request(context.Background(), key, "")); err != nil || p.Tenant != tenant {
			t.Fatalf("%+v %v", p, err)
		}
	}
}
