package adopt

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/ragstack/ragstack/internal/ctl/doctor"
	"github.com/ragstack/ragstack/internal/tenantapi/authn"
)

func digestFor(key string) string {
	sum := sha256.Sum256([]byte(key))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func ledgerPreviewer(env map[string]string) *previewer {
	p := &previewer{name: "dev", now: time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC), env: map[string]envValue{}}
	for k, v := range env {
		p.env[k] = envValue{Value: v, File: "secrets.env"}
		p.order = append(p.order, k)
	}
	return p
}

// The ledger adopt builds covers both forms of the key settings: a key in
// API_KEYS has one row whether or not its digest is listed too, and a key
// listed by digest only gets a row of its own, so it can be revoked by id.
func TestKeyLedgerCoversTheDigestForm(t *testing.T) {
	const keyA, keyB, keyC = "adopt-unit-key-aaaaaaaaaaaa", "adopt-unit-key-bbbbbbbbbbbb", "adopt-unit-key-cccccccccccc"
	dA, dC := digestFor(keyA), digestFor(keyC)
	p := ledgerPreviewer(map[string]string{
		"API_KEYS":               `["` + keyA + `","` + keyB + `"]`,
		"API_KEY_TENANTS":        `{"` + keyA + `":"svc-a"}`,
		"API_KEY_ROLES":          `{"` + keyA + `":"admin","` + keyB + `":"user"}`,
		"API_KEY_DIGESTS":        `["` + dA + `","` + dC + `"]`,
		"API_KEY_DIGEST_TENANTS": `{"` + dA + `":"svc-a","` + dC + `":"svc-c"}`,
		"API_KEY_DIGEST_ROLES":   `{"` + dA + `":"admin","` + dC + `":"user"}`,
	})
	rows := p.keys()
	if len(rows) != 3 {
		t.Fatalf("%d rows, want one per key (two plaintext, one digest-only)", len(rows))
	}
	last := rows[2]
	if last.Fingerprint != fingerprint(keyC) || last.Role != "user" || last.TenantString != "svc-c" ||
		last.ID != "k"+strings.TrimPrefix(fingerprint(keyC), "sha256:")[:11] || last.Label != "adopted-3" || !last.Effective {
		t.Errorf("the digest-only key's row = %+v", last)
	}
	if rows[0].Fingerprint != fingerprint(keyA) || rows[0].Role != "admin" || rows[0].TenantString != "svc-a" {
		t.Errorf("the row of a key in both forms = %+v", rows[0])
	}
	if len(p.findings) != 0 {
		t.Errorf("an agreeing ledger raised findings: %+v", p.findings)
	}
	// The classification puts the three digest keys among the secret refs.
	_, refs, _ := p.classify()
	names := ""
	for _, r := range refs {
		names += r.Key + " "
	}
	for _, k := range []string{"API_KEY_DIGESTS", "API_KEY_DIGEST_TENANTS", "API_KEY_DIGEST_ROLES"} {
		if !strings.Contains(names, k+" ") {
			t.Errorf("%s is not a secret ref: %s", k, names)
		}
	}

	// No digest settings: the ledger is what it was before they existed.
	plain := ledgerPreviewer(map[string]string{
		"API_KEYS":      `["` + keyA + `","` + keyB + `"]`,
		"API_KEY_ROLES": `{"` + keyA + `":"admin"}`,
	})
	if rows := plain.keys(); len(rows) != 2 || rows[0].Label != "adopted-1" || rows[1].Role != "user" || len(plain.findings) != 0 {
		t.Errorf("plaintext-only ledger = %+v, findings %+v", rows, plain.findings)
	}
	if rows := ledgerPreviewer(map[string]string{}).keys(); rows == nil || len(rows) != 0 {
		t.Errorf("no key settings = %+v", rows)
	}
}

// What the Go API would not start with is said at adoption, by fingerprint
// or position, and never with a digest in the finding.
func TestKeyLedgerReportsDigestProblems(t *testing.T) {
	const keyA, keyC = "adopt-unit-key-aaaaaaaaaaaa", "adopt-unit-key-cccccccccccc"
	dA, dC := digestFor(keyA), digestFor(keyC)
	upper := "sha256:" + strings.ToUpper(dC[len("sha256:"):])
	for name, c := range map[string]struct {
		env  map[string]string
		code string
		want string
		rows int
	}{
		"roles differ between the forms": {map[string]string{
			"API_KEYS": `["` + keyA + `"]`, "API_KEY_TENANTS": `{"` + keyA + `":"svc-a"}`, "API_KEY_ROLES": `{"` + keyA + `":"user"}`,
			"API_KEY_DIGESTS": `["` + dA + `"]`, "API_KEY_DIGEST_TENANTS": `{"` + dA + `":"svc-a"}`, "API_KEY_DIGEST_ROLES": `{"` + dA + `":"admin"}`,
		}, doctor.UnsupportedEnvKey, fingerprint(keyA), 1},
		"malformed entry": {map[string]string{
			"API_KEYS": `["` + keyA + `"]`, "API_KEY_DIGESTS": `["` + upper + `"]`,
		}, doctor.UnsupportedEnvKey, "entry 1", 1},
		"not a list": {map[string]string{"API_KEY_DIGESTS": dC}, doctor.UnsupportedEnvKey, "not a JSON array", 0},
		"no tenant or role entry": {map[string]string{
			"API_KEY_DIGESTS": `["` + dC + `"]`,
		}, doctor.UnsupportedEnvKey, fingerprint(keyC), 1},
		"unknown role": {map[string]string{
			"API_KEY_DIGESTS": `["` + dC + `"]`, "API_KEY_DIGEST_TENANTS": `{"` + dC + `":"svc-c"}`, "API_KEY_DIGEST_ROLES": `{"` + dC + `":"root"}`,
		}, doctor.APIKeyRoleUnknown, fingerprint(keyC), 1},
	} {
		p := ledgerPreviewer(c.env)
		rows := p.keys()
		if len(rows) != c.rows {
			t.Errorf("%s: %d rows, want %d", name, len(rows), c.rows)
		}
		found := false
		for _, f := range p.findings {
			found = found || (f.Code == c.code && strings.Contains(f.Detail, c.want))
			low := strings.ToLower(f.Detail)
			if strings.Contains(low, dA[len("sha256:")+16:]) || strings.Contains(low, dC[len("sha256:")+16:]) ||
				strings.Contains(f.Detail, keyA) || strings.Contains(f.Detail, keyC) {
				t.Errorf("%s: a finding shows a key or a digest: %s", name, f.Detail)
			}
		}
		if !found {
			t.Errorf("%s: no %s finding mentioning %q: %+v", name, c.code, c.want, p.findings)
		}
		for _, r := range rows {
			if r.Role != "admin" && r.Role != "user" {
				t.Errorf("%s: a row has role %q", name, r.Role)
			}
		}
	}
}

// The adopt preview raises the "plaintext and digest entries disagree"
// finding for a key configured in both forms exactly when the Go API refuses
// to start on the pair: each case is put through the preview and through
// authn.NewKeyTableWithDigests, and the two verdicts must match.
func TestKeyConflictFindingAgreesWithTheGoAPI(t *testing.T) {
	const k = "adopt-unit-key-zzzzzzzzzzzz"
	d := digestFor(k)
	type tc struct {
		name                   string
		defaultRole            *string // nil: DEFAULT_ROLE absent
		plainTenant, plainRole *string // nil: no map entry
		digestTenant, digRole  string
		wantConflict           bool
	}
	s := func(v string) *string { return &v }
	cases := []tc{
		{"DEFAULT_ROLE admin applies to the plaintext entry", s("admin"), s("t"), nil, "t", "user", true},
		{"DEFAULT_ROLE admin, digest admin", s("admin"), s("t"), nil, "t", "admin", false},
		{"DEFAULT_ROLE absent is user", nil, s("t"), nil, "t", "user", false},
		{"DEFAULT_ROLE absent is user, digest admin", nil, s("t"), nil, "t", "admin", true},
		{"DEFAULT_ROLE researcher is user", s("researcher"), s("t"), nil, "t", "user", false},
		{"plaintext researcher, digest user", nil, s("t"), s("researcher"), "t", "user", false},
		{"plaintext user, digest researcher", nil, s("t"), s("user"), "t", "researcher", false},
		{"plaintext researcher, digest admin", nil, s("t"), s("researcher"), "t", "admin", true},
		{"equal records", s("user"), s("t"), s("admin"), "t", "admin", false},
		{"roles differ", nil, s("t"), s("admin"), "t", "user", true},
		{"absent tenant is the default tenant", nil, nil, s("user"), "default", "user", false},
		{"absent tenant is not the tenant's name", nil, nil, s("user"), "dev", "user", true},
		{"tenants differ", nil, s("t"), s("user"), "u", "user", true},
		{"tenants differ in case", nil, s("t"), s("user"), "T", "user", true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			env := map[string]string{
				"API_KEYS":               `["` + k + `"]`,
				"API_KEY_DIGESTS":        `["` + d + `"]`,
				"API_KEY_DIGEST_TENANTS": `{"` + d + `":"` + c.digestTenant + `"}`,
				"API_KEY_DIGEST_ROLES":   `{"` + d + `":"` + c.digRole + `"}`,
			}
			plainTenants, plainRoles := map[string]string{}, map[string]string{}
			if c.plainTenant != nil {
				env["API_KEY_TENANTS"] = `{"` + k + `":"` + *c.plainTenant + `"}`
				plainTenants[k] = *c.plainTenant
			}
			if c.plainRole != nil {
				env["API_KEY_ROLES"] = `{"` + k + `":"` + *c.plainRole + `"}`
				plainRoles[k] = *c.plainRole
			}
			goDefault := "user" // the setting's default
			if c.defaultRole != nil {
				env["DEFAULT_ROLE"] = *c.defaultRole
				goDefault = *c.defaultRole
			}
			_, goErr := authn.NewKeyTableWithDigests([]string{k}, plainTenants, plainRoles, goDefault, authn.DigestKeys{
				List:    []string{d},
				Tenants: map[string]string{d: c.digestTenant},
				Roles:   map[string]string{d: c.digRole},
			})
			goRefuses := goErr != nil && strings.Contains(goErr.Error(), "is configured in API_KEYS and in API_KEY_DIGESTS")
			if goErr != nil && !goRefuses {
				t.Fatalf("the Go API refuses the case for another reason: %v", goErr)
			}
			p := ledgerPreviewer(env)
			p.keys()
			finding := false
			for _, f := range p.findings {
				if strings.Contains(f.Detail, "the Go API does not start until the two agree") {
					finding = true
				}
			}
			if goRefuses != c.wantConflict {
				t.Errorf("the Go API refuses = %v, the case expects %v", goRefuses, c.wantConflict)
			}
			if finding != goRefuses {
				t.Errorf("adopt raises the conflict finding = %v, the Go API refuses = %v", finding, goRefuses)
			}
		})
	}
}
