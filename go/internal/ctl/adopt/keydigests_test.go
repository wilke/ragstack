package adopt

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
	"time"

	"github.com/ragstack/ragstack/internal/ctl/doctor"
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
