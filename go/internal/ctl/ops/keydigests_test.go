package ops

// The digest form of the key ledger (docs/design/go-api-phase1.md 5.4, stage
// B): a mint writes both forms, a revoke removes both, and a tenant that has
// none of the three digest settings keeps a file without them.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/ragstack/ragstack/internal/ctl/drivers"
	"github.com/ragstack/ragstack/internal/ctl/envfile"
	"github.com/ragstack/ragstack/internal/ctl/jobs"
	"github.com/ragstack/ragstack/internal/ctl/paths"
	"github.com/ragstack/ragstack/internal/ctl/registry"
	"github.com/ragstack/ragstack/internal/ctl/settings"
)

// ledgerOf parses the six ledger keys out of an env file.
type parsedLedger struct {
	keys          []string
	tenants       map[string]string
	roles         map[string]string
	digests       []string
	digestTenants map[string]string
	digestRoles   map[string]string
	present       map[string]bool
}

func ledgerOf(t *testing.T, body []byte) parsedLedger {
	t.Helper()
	f, err := envfile.Parse(body)
	if err != nil {
		t.Fatalf("the env file does not parse: %v", err)
	}
	l := parsedLedger{present: map[string]bool{}}
	for key, into := range map[string]any{
		keyAPIKeys: &l.keys, keyAPITenant: &l.tenants, keyAPIRoles: &l.roles,
		keyAPIDigests: &l.digests, keyAPIDigestTenants: &l.digestTenants, keyAPIDigestRoles: &l.digestRoles,
	} {
		v, ok := f.Get(key)
		if !ok {
			continue
		}
		l.present[key] = true
		if err := json.Unmarshal([]byte(v), into); err != nil {
			t.Fatalf("%s is not JSON: %v", key, err)
		}
	}
	return l
}

func fullDigest(key string) string {
	sum := sha256.Sum256([]byte(key))
	return "sha256:" + hex.EncodeToString(sum[:])
}

func refKeys(tn *registry.Tenant) []string {
	out := []string{}
	for _, r := range tn.SecretRefs {
		out = append(out, r.Key+"@"+r.File)
	}
	sort.Strings(out)
	return out
}

func TestKeyDigestIsTheFingerprintsFullForm(t *testing.T) {
	d := keyDigest(testSecret)
	if d != fullDigest(testSecret) || len(d) != len("sha256:")+64 || d != strings.ToLower(d) {
		t.Fatalf("keyDigest has the wrong shape (%d characters)", len(d))
	}
	if !strings.HasPrefix(d, fingerprint(testSecret)) {
		t.Error("a digest entry does not start with the key's fingerprint")
	}
	if !digestHasFingerprint(strings.ToUpper(d[:7])+strings.ToUpper(d[7:]), fingerprint(testSecret)) ||
		!digestHasFingerprint(" "+d+" ", fingerprint(testSecret)) {
		t.Error("an entry typed in another case or with spaces is not matched for removal")
	}
	if digestHasFingerprint(d, fingerprint(secondSecret)) || digestHasFingerprint(d, "") {
		t.Error("an entry matched a fingerprint that is not its own")
	}
}

// A mint writes the key in BOTH forms, in one write of the file, and names
// the three digest keys on the row's secret_refs.
func TestKeyMintWritesBothForms(t *testing.T) {
	oc, fake := fixture(t, "dev", instanceManaged)
	tp := paths.TenantPaths(oc.Roots, "dev", "dev")
	before := ledgerOf(t, fake.FakeFiles().Content(tp.SecretsEnv))
	if len(before.digests) != 0 || before.present[keyAPIDigests] {
		t.Fatal("the fixture already carries digests")
	}
	p := plan(t, oc, "key-mint", map[string]any{"label": "gowe", "role": "user"})
	for _, s := range p.Steps {
		if s.Plan.Kind != "envfile" {
			continue
		}
		targets := strings.Join(s.Plan.Targets, " ")
		for _, k := range ledgerEnvKeys {
			if !strings.Contains(targets, k) {
				t.Errorf("the mint's env step does not name %s among its targets: %s", k, targets)
			}
		}
		for _, w := range s.Plan.WouldWrite {
			if string(w.Preview) != "" {
				t.Errorf("the ledger edit has a preview")
			}
		}
	}
	newRunner(oc, fake).runAll(t, p)

	minted := p.Secrets()[0].Value
	body := fake.FakeFiles().Content(tp.SecretsEnv)
	l := ledgerOf(t, body)
	// Plaintext form: unchanged behaviour.
	if !reflect.DeepEqual(l.keys, []string{testSecret, minted}) || l.tenants[minted] != "dev" || l.roles[minted] != "user" {
		t.Errorf("plaintext ledger = %d keys", len(l.keys))
	}
	// Digest form: the minted key only, with the same tenant string and role.
	d := fullDigest(minted)
	if !reflect.DeepEqual(l.digests, []string{d}) {
		t.Fatalf("API_KEY_DIGESTS has %d entries, want exactly the minted key's digest", len(l.digests))
	}
	if !reflect.DeepEqual(l.digestTenants, map[string]string{d: "dev"}) || !reflect.DeepEqual(l.digestRoles, map[string]string{d: "user"}) {
		t.Errorf("digest maps = %d tenants, %d roles", len(l.digestTenants), len(l.digestRoles))
	}
	// A key that was already there is left as it was: no digest is made for it.
	if strings.Contains(string(body), fullDigest(testSecret)) {
		t.Error("the mint wrote a digest for a key it did not mint")
	}
	tn := oc.Fleet.Tenants["dev"]
	refs := strings.Join(refKeys(tn), " ")
	for _, k := range digestLedgerKeys {
		if !strings.Contains(refs, k+"@secrets.env") {
			t.Errorf("secret_refs does not name %s: %s", k, refs)
		}
	}
	if err := oc.Fleet.ValidateContract(); err != nil {
		t.Errorf("the row does not satisfy the contract: %v", err)
	}
	// Nothing the job shows carries the digest: it is a secret-class value.
	shown, _ := json.Marshal(p.Result())
	if strings.Contains(string(shown)+strings.Join(titles(p), "|"), d[len("sha256:")+16:]) {
		t.Error("a digest is in the job's result or a step title")
	}

	// A second mint appends; the first entry stays.
	oc.Tenant = tn
	p2 := plan(t, oc, "key-mint", map[string]any{"label": "second", "role": "admin"})
	newRunner(oc, fake).runAll(t, p2)
	l2 := ledgerOf(t, fake.FakeFiles().Content(tp.SecretsEnv))
	d2 := fullDigest(p2.Secrets()[0].Value)
	if !reflect.DeepEqual(l2.digests, []string{d, d2}) || l2.digestRoles[d] != "user" || l2.digestRoles[d2] != "admin" ||
		l2.digestTenants[d2] != "dev" {
		t.Errorf("after a second mint: %d digests", len(l2.digests))
	}
	if n := strings.Count(strings.Join(refKeys(oc.Fleet.Tenants["dev"]), " "), keyAPIDigests+"@"); n != 1 {
		t.Errorf("secret_refs names API_KEY_DIGESTS %d times", n)
	}
}

// A mint that is rolled back leaves the file and the row as they were.
func TestKeyMintRollbackRemovesBothForms(t *testing.T) {
	oc, fake := fixture(t, "dev", instanceManaged)
	tp := paths.TenantPaths(oc.Roots, "dev", "dev")
	original := append([]byte(nil), fake.FakeFiles().Content(tp.SecretsEnv)...)
	refsBefore := refKeys(oc.Fleet.Tenants["dev"])
	p := plan(t, oc, "key-mint", map[string]any{"label": "gowe", "role": "user"})
	r := newRunner(oc, fake)
	r.runAll(t, p)
	for i := len(p.Steps) - 1; i >= 0; i-- {
		if p.Steps[i].Rollback == nil {
			continue
		}
		if _, err := r.rollback(p.Steps[i]); err != nil {
			t.Fatalf("rollback of step %d: %v", i+1, err)
		}
	}
	if got := fake.FakeFiles().Content(tp.SecretsEnv); string(got) != string(original) {
		t.Errorf("the rolled-back file differs from the original")
	}
	if got := refKeys(oc.Fleet.Tenants["dev"]); !reflect.DeepEqual(got, refsBefore) {
		t.Errorf("secret_refs after the rollback = %v, want %v", got, refsBefore)
	}
}

// A tenant whose ledger lives in tenant.env (the legacy layout) gets both
// forms there, and its secret_refs say so.
func TestKeyMintOnALegacyLayoutWritesBothFormsToTenantEnv(t *testing.T) {
	oc, fake := fixture(t, "dev", func(tn *registry.Tenant) {
		instanceManaged(tn)
		tn.EnvLayout = "legacy"
		tn.SecretsFileSHA256 = ""
		tn.SecretRefs = []registry.SecretRef{{Key: "API_KEYS", File: "tenant.env"}}
	})
	tp := paths.TenantPaths(oc.Roots, "dev", "dev")
	p := plan(t, oc, "key-mint", map[string]any{"label": "gowe", "role": "user"})
	newRunner(oc, fake).runAll(t, p)
	l := ledgerOf(t, fake.FakeFiles().Content(tp.TenantEnv))
	d := fullDigest(p.Secrets()[0].Value)
	if !reflect.DeepEqual(l.digests, []string{d}) || l.digestTenants[d] == "" || l.digestRoles[d] != "user" {
		t.Fatalf("tenant.env digest ledger has %d entries", len(l.digests))
	}
	if refs := strings.Join(refKeys(oc.Fleet.Tenants["dev"]), " "); !strings.Contains(refs, keyAPIDigestRoles+"@tenant.env") {
		t.Errorf("secret_refs = %s", refs)
	}
}

// A revoke removes the key from BOTH forms and leaves every other entry.
func TestKeyRevokeRemovesBothForms(t *testing.T) {
	dOps, dSurvivor := fullDigest(testSecret), fullDigest(secondSecret)
	oc, fake := fixture(t, "dev", func(tn *registry.Tenant) {
		instanceManaged(tn)
		tn.Keys = []registry.Key{
			ledgerKey("ops", "admin", fingerprint(testSecret)),
			ledgerKey("survivor", "admin", fingerprint(secondSecret)),
		}
	})
	tp := paths.TenantPaths(oc.Roots, "dev", "dev")
	fake.FakeFiles().Put(tp.SecretsEnv, append(twoKeyLedger(), []byte(""+
		"API_KEY_DIGESTS='[\""+dOps+"\",\""+dSurvivor+"\"]'\n"+
		"API_KEY_DIGEST_TENANTS='{\""+dOps+"\":\"dev\",\""+dSurvivor+"\":\"dev\"}'\n"+
		"API_KEY_DIGEST_ROLES='{\""+dOps+"\":\"admin\",\""+dSurvivor+"\":\"admin\"}'\n")...), 0o640)

	p := plan(t, oc, "key-revoke", map[string]any{"id": "ops"})
	newRunner(oc, fake).runAll(t, p)

	body := string(fake.FakeFiles().Content(tp.SecretsEnv))
	if strings.Contains(body, testSecret) || strings.Contains(body, dOps) {
		t.Fatal("the revoked key is still in the file, in one form or the other")
	}
	l := ledgerOf(t, []byte(body))
	if !reflect.DeepEqual(l.keys, []string{secondSecret}) || !reflect.DeepEqual(l.digests, []string{dSurvivor}) ||
		!reflect.DeepEqual(l.digestTenants, map[string]string{dSurvivor: "dev"}) ||
		!reflect.DeepEqual(l.digestRoles, map[string]string{dSurvivor: "admin"}) ||
		!reflect.DeepEqual(l.roles, map[string]string{secondSecret: "admin"}) {
		t.Errorf("the surviving key's entries were not kept in both forms")
	}
}

// A revoke on a tenant with none of the digest settings writes none: the
// file keeps exactly the keys it had.
func TestKeyRevokeWithoutDigestSettingsAddsNone(t *testing.T) {
	oc, fake := fixture(t, "dev", func(tn *registry.Tenant) {
		instanceManaged(tn)
		tn.Keys = []registry.Key{
			ledgerKey("ops", "admin", fingerprint(testSecret)),
			ledgerKey("survivor", "admin", fingerprint(secondSecret)),
		}
	})
	tp := paths.TenantPaths(oc.Roots, "dev", "dev")
	fake.FakeFiles().Put(tp.SecretsEnv, twoKeyLedger(), 0o640)
	p := plan(t, oc, "key-revoke", map[string]any{"id": "ops"})
	newRunner(oc, fake).runAll(t, p)
	body := string(fake.FakeFiles().Content(tp.SecretsEnv))
	if strings.Contains(body, "DIGEST") {
		t.Errorf("a revoke introduced a digest setting:\n%s", settings.RedactText(body))
	}
	want := "" +
		"API_KEYS='[\"" + secondSecret + "\"]'\n" +
		"API_KEY_TENANTS='{\"" + secondSecret + "\":\"dev\"}'\n" +
		"API_KEY_ROLES='{\"" + secondSecret + "\":\"admin\"}'\n"
	if body != want {
		t.Errorf("the revoked file is not the three-line ledger it was before this change")
	}
}

// A key the file carries in digest form only is withdrawn by its ledger id
// like any other; a digest entry typed in upper case is still removed; and a
// stray map entry for the same key goes with it.
func TestKeyRevokeFindsADigestOnlyEntry(t *testing.T) {
	dOps := fullDigest(testSecret)
	upper := "sha256:" + strings.ToUpper(dOps[len("sha256:"):])
	for name, entry := range map[string]string{"canonical": dOps, "upper case": upper} {
		oc, fake := fixture(t, "dev", func(tn *registry.Tenant) {
			instanceManaged(tn)
			tn.Keys = []registry.Key{
				ledgerKey("ops", "user", fingerprint(testSecret)),
				ledgerKey("survivor", "admin", fingerprint(secondSecret)),
			}
		})
		tp := paths.TenantPaths(oc.Roots, "dev", "dev")
		fake.FakeFiles().Put(tp.SecretsEnv, []byte(""+
			"API_KEYS='[\""+secondSecret+"\"]'\n"+
			"API_KEY_TENANTS='{\""+secondSecret+"\":\"dev\"}'\n"+
			"API_KEY_ROLES='{\""+secondSecret+"\":\"admin\"}'\n"+
			"API_KEY_DIGESTS='[\""+entry+"\"]'\n"+
			"API_KEY_DIGEST_TENANTS='{\""+entry+"\":\"dev\"}'\n"+
			"API_KEY_DIGEST_ROLES='{\""+entry+"\":\"user\",\""+dOps+"\":\"user\"}'\n"), 0o640)
		p := plan(t, oc, "key-revoke", map[string]any{"id": "ops"})
		newRunner(oc, fake).runAll(t, p)
		l := ledgerOf(t, fake.FakeFiles().Content(tp.SecretsEnv))
		if len(l.digests) != 0 || len(l.digestTenants) != 0 || len(l.digestRoles) != 0 || !reflect.DeepEqual(l.keys, []string{secondSecret}) {
			t.Errorf("%s: %d digests, %d tenants, %d roles left", name, len(l.digests), len(l.digestTenants), len(l.digestRoles))
		}
	}

	// In neither form: the disagreement is still reported, not papered over.
	oc, fake := fixture(t, "dev", func(tn *registry.Tenant) {
		instanceManaged(tn)
		tn.Keys = []registry.Key{
			ledgerKey("ghost", "user", fingerprint("a key the file never held")),
			ledgerKey("survivor", "admin", fingerprint(secondSecret)),
		}
	})
	tp := paths.TenantPaths(oc.Roots, "dev", "dev")
	fake.FakeFiles().Put(tp.SecretsEnv, append(twoKeyLedger(), []byte(
		"API_KEY_DIGESTS='[\""+dOps+"\"]'\nAPI_KEY_DIGEST_TENANTS='{\""+dOps+"\":\"dev\"}'\nAPI_KEY_DIGEST_ROLES='{\""+dOps+"\":\"admin\"}'\n")...), 0o640)
	p := plan(t, oc, "key-revoke", map[string]any{"id": "ghost"})
	var runErr error
	r := newRunner(oc, fake)
	for _, s := range p.Steps {
		if _, runErr = r.run(s); runErr != nil {
			break
		}
	}
	if !errors.Is(runErr, jobs.ErrRefused) || !strings.Contains(runErr.Error(), "disagree") {
		t.Errorf("revoking a key in neither form = %v", runErr)
	}
}

// Mint then revoke, twice: the digest form follows the plaintext form
// through the rotation and ends where it began.
func TestDigestsFollowARotation(t *testing.T) {
	oc, fake := fixture(t, "dev", func(tn *registry.Tenant) {
		instanceManaged(tn)
		tn.Keys = []registry.Key{ledgerKey("survivor", "admin", fingerprint(testSecret))}
	})
	tp := paths.TenantPaths(oc.Roots, "dev", "dev")
	for round := 1; round <= 2; round++ {
		mint := plan(t, oc, "key-mint", map[string]any{"label": "ops", "role": "admin"})
		newRunner(oc, fake).runAll(t, mint)
		oc.Tenant = oc.Fleet.Tenants["dev"]
		value := mint.Secrets()[0].Value
		if l := ledgerOf(t, fake.FakeFiles().Content(tp.SecretsEnv)); !reflect.DeepEqual(l.digests, []string{fullDigest(value)}) {
			t.Fatalf("round %d: %d digests after the mint", round, len(l.digests))
		}
		revoke := plan(t, oc, "key-revoke", map[string]any{"id": "ops"})
		newRunner(oc, fake).runAll(t, revoke)
		oc.Tenant = oc.Fleet.Tenants["dev"]
		l := ledgerOf(t, fake.FakeFiles().Content(tp.SecretsEnv))
		if len(l.digests) != 0 || len(l.digestTenants) != 0 || len(l.digestRoles) != 0 {
			t.Fatalf("round %d: the revoke left %d digests, %d tenants, %d roles", round, len(l.digests), len(l.digestTenants), len(l.digestRoles))
		}
		if !reflect.DeepEqual(l.keys, []string{testSecret}) {
			t.Fatalf("round %d: the plaintext ledger lost or kept the wrong key", round)
		}
	}
}

// A created tenant starts with every key in both forms.
func TestCreateWritesBothForms(t *testing.T) {
	p, r, oc, fake := createRunner(t, map[string]any{
		"name": "sandbox", "artifact_id": "v1.5.3",
		"keys": []any{map[string]any{"label": "ops", "role": "user"}},
	})
	r.runAll(t, p)
	l := ledgerOf(t, fake.FakeFiles().Content("/rag/data/tenants/sandbox/config/secrets.env"))
	if len(l.keys) != 2 || len(l.digests) != 2 {
		t.Fatalf("%d keys, %d digests", len(l.keys), len(l.digests))
	}
	for i, k := range l.keys {
		d := fullDigest(k)
		if l.digests[i] != d || l.digestTenants[d] != l.tenants[k] || l.digestRoles[d] != l.roles[k] || l.roles[k] == "" {
			t.Errorf("key %d: the digest form does not mirror the plaintext form", i+1)
		}
	}
	if len(l.digestTenants) != 2 || len(l.digestRoles) != 2 {
		t.Errorf("digest maps carry entries for other keys")
	}
	if env := string(fake.FakeFiles().Content("/rag/data/tenants/sandbox/config/tenant.env")); strings.Contains(env, "DIGEST") {
		t.Error("tenant.env carries a digest setting")
	}
	refs := strings.Join(refKeys(oc.Fleet.Tenants["sandbox"]), " ")
	for _, k := range digestLedgerKeys {
		if !strings.Contains(refs, k+"@secrets.env") {
			t.Errorf("secret_refs does not name %s", k)
		}
	}
	if err := oc.Fleet.ValidateContract(); err != nil {
		t.Errorf("contract: %v", err)
	}
}

// The three digest keys are secret-class: the env API refuses to set or
// unset them, and `env normalize` moves them to secrets.env with the rest.
func TestDigestKeysAreSecretClassForTheEnvOps(t *testing.T) {
	oc, _ := fixture(t, "dev", managed)
	for _, key := range digestLedgerKeys {
		for verb, args := range map[string]map[string]any{
			"env-set": {"key": key, "value": "[]"}, "env-unset": {"key": key},
		} {
			err := planErr(t, oc, verb, args)
			if !errors.Is(err, jobs.ErrRefused) || !strings.Contains(err.Error(), "secret-class") {
				t.Errorf("%s %s = %v, want a secret-class refusal", verb, key, err)
			}
		}
	}
	d := fullDigest(testSecret)
	f, err := envfile.Parse([]byte("LOG_LEVEL=INFO\n" + string(ledgerEnv()) +
		"API_KEY_DIGESTS='[\"" + d + "\"]'\nAPI_KEY_DIGEST_TENANTS='{\"" + d + "\":\"dev\"}'\nAPI_KEY_DIGEST_ROLES='{\"" + d + "\":\"admin\"}'\n"))
	if err != nil {
		t.Fatal(err)
	}
	pub, sec := envfile.SplitSecrets(f, settings.Classify)
	if strings.Contains(string(pub.Render()), "DIGEST") {
		t.Error("a digest setting stayed in the public file")
	}
	if got := strings.Join(sec.Keys(), ","); got != strings.Join(ledgerEnvKeys, ",") {
		t.Errorf("secrets file keys = %s", got)
	}
}

// A digest form that does not parse does not stop a revoke of a key held in
// plaintext: the plaintext entries go, the digest settings are left exactly
// as they were, and the job says so in its result and in the step's output,
// by fingerprint. A key in neither readable form is refused, naming that case.
func TestKeyRevokeWithUnparsableDigestForm(t *testing.T) {
	setup := func(t *testing.T, ghost bool, digestLines string) (jobs.Context, *jobsRunner, string, string) {
		t.Helper()
		oc, fake := fixture(t, "dev", func(tn *registry.Tenant) {
			instanceManaged(tn)
			tn.Keys = []registry.Key{
				ledgerKey("ops", "admin", fingerprint(testSecret)),
				ledgerKey("survivor", "admin", fingerprint(secondSecret)),
			}
			if ghost {
				tn.Keys[0] = ledgerKey("ops", "admin", fingerprint("a key the file never held"))
			}
		})
		tp := paths.TenantPaths(oc.Roots, "dev", "dev")
		fake.FakeFiles().Put(tp.SecretsEnv, append(twoKeyLedger(), []byte(digestLines)...), 0o640)
		return oc, &jobsRunner{newRunner(oc, fake), fake}, tp.SecretsEnv, digestLines
	}
	dSurvivor := fullDigest(secondSecret)
	for name, lines := range map[string]string{
		"list not JSON": "API_KEY_DIGESTS=not-json\n",
		"map not JSON": "API_KEY_DIGESTS='[\"" + dSurvivor + "\"]'\n" +
			"API_KEY_DIGEST_TENANTS='{\"" + dSurvivor + "\":\"dev\"}'\n" +
			"API_KEY_DIGEST_ROLES='[\"admin\"]'\n",
	} {
		t.Run(name, func(t *testing.T) {
			oc, r, path, digestLines := setup(t, false, lines)
			p := plan(t, oc, "key-revoke", map[string]any{"id": "ops"})
			var outs []string
			for _, s := range p.Steps {
				out, err := r.run(s)
				if err != nil {
					t.Fatalf("step %d: %v", s.Plan.N, err)
				}
				outs = append(outs, out)
			}
			body := string(r.fake.FakeFiles().Content(path))
			if strings.Contains(body, testSecret) {
				t.Fatal("the revoked key is still in the plaintext form")
			}
			if !strings.HasSuffix(body, digestLines) {
				t.Errorf("the digest settings were changed:\n%s", settings.RedactText(body))
			}
			warns, _ := p.Result()["warnings"].([]string)
			if len(warns) != 1 || !strings.Contains(warns[0], "could not be parsed") ||
				!strings.Contains(warns[0], fingerprint(testSecret)) ||
				!strings.Contains(warns[0], "the Go API does not start") {
				t.Errorf("the result carries no usable warning: %q", warns)
			}
			joined := strings.Join(outs, "\n")
			if !strings.Contains(joined, "from the plaintext form only; WARNING: ") {
				t.Errorf("the step output does not carry the warning: %q", joined)
			}
			for _, s := range append(warns, joined) {
				if strings.Contains(s, testSecret) || strings.Contains(s, fullDigest(testSecret)[len("sha256:")+16:]) {
					t.Error("the warning shows a key or a whole digest")
				}
			}
		})
	}

	// Not in plaintext, digest form unparsable: refused, and the file is untouched.
	oc, r, path, _ := setup(t, true, "API_KEY_DIGESTS=not-json\n")
	before := string(r.fake.FakeFiles().Content(path))
	p := plan(t, oc, "key-revoke", map[string]any{"id": "ops"})
	var runErr error
	for _, s := range p.Steps {
		if _, runErr = r.run(s); runErr != nil {
			break
		}
	}
	if !errors.Is(runErr, jobs.ErrRefused) || !strings.Contains(runErr.Error(), "digest form of the ledger cannot be parsed") {
		t.Errorf("revoking a key absent from API_KEYS with an unparsable digest form = %v", runErr)
	}
	if string(r.fake.FakeFiles().Content(path)) != before {
		t.Error("a refused revoke changed the file")
	}
}

type jobsRunner struct {
	*runner
	fake *drivers.Fake
}

// `key revoke --restart --prove` of a key held in digest form only has no
// value to present: the revoked half of the proof is an explicit skipped
// entry, and the summary line does not count it as answered.
func TestProveOfADigestOnlyRevokeRecordsTheSkip(t *testing.T) {
	dOps := fullDigest(testSecret)
	oc, fake := fixture(t, "dev", func(tn *registry.Tenant) {
		instanceManaged(tn)
		tn.Keys = []registry.Key{
			ledgerKey("ops", "user", fingerprint(testSecret)),
			ledgerKey("survivor", "admin", fingerprint(secondSecret)),
		}
	})
	tp := paths.TenantPaths(oc.Roots, "dev", "dev")
	fake.FakeFiles().Put(tp.SecretsEnv, []byte(""+
		"API_KEYS='[\""+secondSecret+"\"]'\n"+
		"API_KEY_TENANTS='{\""+secondSecret+"\":\"dev\"}'\n"+
		"API_KEY_ROLES='{\""+secondSecret+"\":\"admin\"}'\n"+
		"API_KEY_DIGESTS='[\""+dOps+"\"]'\n"+
		"API_KEY_DIGEST_TENANTS='{\""+dOps+"\":\"dev\"}'\n"+
		"API_KEY_DIGEST_ROLES='{\""+dOps+"\":\"user\"}'\n"), 0o640)
	restartable(t, oc, fake)
	p := plan(t, oc, "key-revoke", map[string]any{"id": "ops", "restart": true, "prove": true})
	r := newRunner(oc, fake)
	var last string
	for _, s := range p.Steps {
		out, err := r.run(s)
		if err != nil {
			t.Fatalf("step %d: %v", s.Plan.N, err)
		}
		if s.Plan.Kind == "probe" {
			last = out
		}
	}
	proof := p.Result()["proof"].(map[string]any)
	row, ok := proof["revoked"].(map[string]any)
	if !ok || row["skipped"] != revokedDigestOnlySkip || row["fingerprint"] != fingerprint(testSecret) {
		t.Fatalf("no skipped revoked entry in the proof: %+v", proof)
	}
	if _, has := row["status"]; has {
		t.Error("the skipped entry carries a status")
	}
	want := "1 credential(s) answered as expected; 1 check(s) skipped (revoked: " + revokedDigestOnlySkip + ")"
	if last != want {
		t.Errorf("proof summary = %q, want %q", last, want)
	}
}
