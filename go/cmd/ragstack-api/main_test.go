package main

import (
	"bytes"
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
