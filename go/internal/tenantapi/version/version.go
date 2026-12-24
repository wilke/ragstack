// Package version is the Go tenant API's build stamp and start time, the
// body of GET /v1/version.
//
// Resolution follows python/ragstack/version.py, minus the git checkout
// (a Go binary is not imported from a checkout):
//
//   - git_tag: RAGSTACK_GIT_TAG (set by the ctl's unit), else the build's
//     Tag (-ldflags -X), else null;
//   - git_sha: RAGSTACK_GIT_SHA, else the build's Commit, else the VCS
//     revision the Go toolchain stamped, else null;
//   - version: PEP 440 of the describe-shaped tag ("v1.6.4" -> "1.6.4",
//     "v1.6.4-3-gabc1234" -> "1.6.4+abc1234", "+dirty"/".dirty" appended),
//     else "0.1.0" (Python's FALLBACK_VERSION);
//   - python: "" (plan Q6: Go has no truthful value until the contract makes
//     the field optional); impl: "go".
package version

import (
	"regexp"
	"runtime/debug"
	"strings"
	"time"

	"github.com/ragstack/ragstack/internal/tenantapi/wire"
)

// Set at build time: go build -ldflags "-X .../version.Tag=v1.6.29 -X .../version.Commit=<sha>".
var (
	Tag    string
	Commit string
)

// Fallback is the version reported when no tag is known.
const Fallback = "0.1.0"

// Info is the resolved, immutable identity of this process.
type Info struct{ body wire.VersionResponse }

// Resolve computes the identity once. getenv is os.Getenv (a parameter so
// tests need not touch the process environment); started is the process
// start time.
func Resolve(getenv func(string) string, started time.Time) Info {
	tag := strings.TrimSpace(getenv("RAGSTACK_GIT_TAG"))
	if tag == "" {
		tag = strings.TrimSpace(Tag)
	}
	sha := strings.TrimSpace(getenv("RAGSTACK_GIT_SHA"))
	if sha == "" {
		sha = strings.TrimSpace(Commit)
	}
	if sha == "" {
		sha = vcsRevision()
	}
	b := wire.VersionResponse{
		Version:   PEP440(tag),
		StartedAt: started.UTC().Truncate(time.Second).Format("2006-01-02T15:04:05Z"),
		Python:    "",
		Impl:      wire.ImplGo,
	}
	if tag != "" {
		b.GitTag = wire.Ptr(tag)
	}
	if sha != "" {
		b.GitSHA = wire.Ptr(sha)
	}
	return Info{body: b}
}

// Response is the GET /v1/version body.
func (i Info) Response() wire.VersionResponse { return i.body }

// Version is the PEP 440 version string.
func (i Info) Version() string { return i.body.Version }

var (
	describeRE = regexp.MustCompile(`^(v\S+?)-(\d+)-g([0-9a-f]{4,40})(-dirty)?$`)
	exactRE    = regexp.MustCompile(`^(v[0-9]\S*?)(-dirty)?$`)
)

// PEP440 derives the version field from a describe-shaped tag, as
// version.package_version does, or returns Fallback.
func PEP440(tag string) string {
	var v string
	var dirty bool
	if m := describeRE.FindStringSubmatch(tag); m != nil {
		v = strings.TrimPrefix(m[1], "v")
		if m[2] != "0" {
			v += "+" + m[3]
		}
		dirty = m[4] != ""
	} else if m := exactRE.FindStringSubmatch(tag); m != nil {
		v, dirty = strings.TrimPrefix(m[1], "v"), m[2] != ""
	}
	if v == "" {
		return Fallback
	}
	if dirty {
		if strings.Contains(v, "+") {
			v += ".dirty"
		} else {
			v += "+dirty"
		}
	}
	return v
}

func vcsRevision() string {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	for _, s := range bi.Settings {
		if s.Key == "vcs.revision" {
			return s.Value
		}
	}
	return ""
}
