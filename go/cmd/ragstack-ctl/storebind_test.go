package main

import (
	"strings"
	"testing"
)

// `tenant set-store-bind` translates its arguments and refuses, before
// anything is submitted, what only the CLI can get wrong.
func TestSetStoreBindRefusalsHappenBeforeAnythingIsSubmitted(t *testing.T) {
	for _, bind := range []string{"0.0.0.0", "127.0.0.1", "localhost", "ALL"} {
		rc, _, errb := capture(t, "tenant", "set-store-bind", "dev", bind)
		if rc != exitUsage {
			t.Errorf("set-store-bind %s: rc = %d, want %d (%s)", bind, rc, exitUsage, errb)
		}
		if !strings.Contains(errb, "not loopback or all") {
			t.Errorf("set-store-bind %s: stderr %q does not name the enum", bind, errb)
		}
	}
	rc, _, errb := capture(t, "tenant", "set-store-bind", "dev")
	if rc != exitUsage || !strings.Contains(errb, "usage:") {
		t.Errorf("set-store-bind with no value: rc = %d, stderr %q", rc, errb)
	}
	rc, _, errb = capture(t, "tenant", "set-store-bind", "dev", "all", "--server", "http://127.0.0.1:23990")
	if rc != exitUsage || !strings.Contains(errb, "without --server") {
		t.Errorf("--server: rc = %d, stderr %q", rc, errb)
	}
	_, _, help := capture(t, "tenant", "set-store-bind")
	for _, want := range []string{"stores.bind", "restart <name> --only qdrant,es", "store_listens_non_loopback", "NEXT start"} {
		if !strings.Contains(help, want) {
			t.Errorf("set-store-bind usage does not mention %q:\n%s", want, help)
		}
	}
}
