package version

import (
	"testing"
	"time"
)

func TestPEP440(t *testing.T) {
	for in, want := range map[string]string{
		"v1.6.28":                  "1.6.28",
		"v1.6.28-dirty":            "1.6.28+dirty",
		"v1.6.28-3-gabc1234":       "1.6.28+abc1234",
		"v1.6.28-3-gabc1234-dirty": "1.6.28+abc1234.dirty",
		"v1.6.28-0-gabc1234":       "1.6.28",
		"v1.6.6+a2be96f":           "1.6.6+a2be96f",
		"":                         Fallback,
		"abc1234":                  Fallback,
	} {
		if got := PEP440(in); got != want {
			t.Errorf("PEP440(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestResolveEnvWins(t *testing.T) {
	Tag, Commit = "v1.0.0", "deadbeef"
	defer func() { Tag, Commit = "", "" }()
	env := map[string]string{"RAGSTACK_GIT_TAG": "v1.6.29", "RAGSTACK_GIT_SHA": "c000f31e"}
	r := Resolve(func(k string) string { return env[k] }, time.Date(2026, 1, 2, 3, 4, 5, 6, time.FixedZone("x", 3600))).Response()
	if r.Version != "1.6.29" || *r.GitTag != "v1.6.29" || *r.GitSHA != "c000f31e" || r.StartedAt != "2026-01-02T02:04:05Z" || r.Impl != "go" || r.Python != "" {
		t.Fatalf("%+v", r)
	}
	r = Resolve(func(string) string { return "" }, time.Now()).Response()
	if *r.GitTag != "v1.0.0" || *r.GitSHA != "deadbeef" {
		t.Fatalf("%+v", r)
	}
}
