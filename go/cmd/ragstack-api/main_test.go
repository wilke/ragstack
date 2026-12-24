package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
)

func TestRefusesNonLoopbackHost(t *testing.T) {
	var e bytes.Buffer
	if c := run([]string{"--host", "0.0.0.0", "--port", "0"}, nil, &e); c != 2 || !strings.Contains(e.String(), "not a loopback") {
		t.Fatal(c, e.String())
	}
}

func TestPortRequired(t *testing.T) {
	var e bytes.Buffer
	if c := run(nil, nil, &e); c != 2 || !strings.Contains(e.String(), "--port is required") {
		t.Fatal(c, e.String())
	}
}

// A setting Python would refuse stops the start, naming the key and never
// the value of a secret.
func TestBadSettingRefusesStartWithoutLeakingSecret(t *testing.T) {
	var e bytes.Buffer
	const secret = "rk-not-json-secret"
	c := run([]string{"--port", "0"}, []string{"API_KEYS=" + secret, "TENANT_MAX_CONCURRENCY=x"}, &e)
	if c != 1 || !strings.Contains(e.String(), "API_KEYS") || !strings.Contains(e.String(), "TENANT_MAX_CONCURRENCY") {
		t.Fatal(c, e.String())
	}
	if strings.Contains(e.String(), secret) {
		t.Fatalf("secret printed: %s", e.String())
	}
}

// Plan 5.4 stage B: a key configured in both forms (API_KEYS and
// API_KEY_DIGESTS) with different roles, or a malformed digest entry, stops
// the start. The message names the key by fingerprint or the entry by
// position; it carries neither the key nor the digest.
func TestKeyDigestProblemsRefuseStart(t *testing.T) {
	const key = "unit-test-key-for-digest-refusal-0001"
	sum := sha256.Sum256([]byte(key))
	hexSum := hex.EncodeToString(sum[:])
	digest := "sha256:" + hexSum
	both := []string{
		`API_KEYS=["` + key + `"]`,
		`API_KEY_TENANTS={"` + key + `":"svc-a"}`,
		`API_KEY_ROLES={"` + key + `":"user"}`,
		`API_KEY_DIGESTS=["` + digest + `"]`,
		`API_KEY_DIGEST_TENANTS={"` + digest + `":"svc-a"}`,
		`API_KEY_DIGEST_ROLES={"` + digest + `":"admin"}`,
	}
	for name, c := range map[string]struct {
		env  []string
		want string
	}{
		"conflict": {both, "sha256:" + hexSum[:16]},
		"malformed": {[]string{
			`API_KEY_DIGESTS=["sha256:` + strings.ToUpper(hexSum) + `"]`,
			`API_KEY_DIGEST_TENANTS={}`, `API_KEY_DIGEST_ROLES={}`,
		}, "API_KEY_DIGESTS[0]"},
		"not JSON": {[]string{`API_KEY_DIGESTS=` + digest}, "API_KEY_DIGESTS"},
	} {
		var e bytes.Buffer
		// The in-memory ACL store: nothing is opened or dialled before the
		// authentication settings are checked.
		env := append([]string{"REQUIRE_DURABLE_BACKENDS=false", "USER_STORE_BACKEND=memory"}, c.env...)
		code := run([]string{"--port", "0"}, env, &e)
		out := e.String()
		if code != 1 || !strings.Contains(out, "refusing to start") || !strings.Contains(out, c.want) {
			t.Errorf("%s: exit %d: %s", name, code, out)
		}
		if strings.Contains(out, key) || strings.Contains(strings.ToLower(out), hexSum[16:]) {
			t.Errorf("%s: the refusal prints a key or a digest: %s", name, out)
		}
	}
}
