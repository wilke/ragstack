package aclstore

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
)

const committedFixtures = "testdata/fixtures"

func TestMain(m *testing.M) {
	code := m.Run()
	if freshDir != "" {
		os.RemoveAll(freshDir)
	}
	os.Exit(code)
}

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// pythonCmd returns the interpreter that runs the generator, or "".
// RAGSTACK_PYTHON overrides the shared env's interpreter.
func pythonCmd() string {
	if p := os.Getenv("RAGSTACK_PYTHON"); p != "" {
		return p
	}
	const shared = "/rag/envs/ragstack/bin/python"
	if _, err := os.Stat(shared); err == nil {
		return shared
	}
	if p, err := exec.LookPath("python3"); err == nil {
		return p
	}
	return ""
}

var (
	freshOnce sync.Once
	freshDir  string
	freshErr  string
)

// fixtureDirs is the committed fixture set plus, when Python with ragstack
// is available, a set the generator writes now into a temporary directory
// (so Go is also checked against what the CURRENT Python code writes and
// answers, not only what it did when the fixtures were committed).
func fixtureDirs(t *testing.T) map[string]string {
	t.Helper()
	dirs := map[string]string{"committed": committedFixtures}
	freshOnce.Do(func() {
		py := pythonCmd()
		if py == "" {
			freshErr = "no python"
			return
		}
		root, _ := filepath.Abs("../../../..")
		env := append(os.Environ(), "PYTHONPATH="+filepath.Join(root, "python"))
		probe := exec.Command(py, "-c", "import ragstack.group_store, ragstack.api.security")
		probe.Env = env
		if out, err := probe.CombinedOutput(); err != nil {
			freshErr = "python probe: " + err.Error() + "\n" + string(out)
			return
		}
		dir, err := os.MkdirTemp("", "aclstore-fixtures-")
		if err != nil {
			freshErr = err.Error()
			return
		}
		cmd := exec.Command(py, "testdata/gen_fixtures.py", "fixtures", dir)
		cmd.Env = env
		if out, err := cmd.CombinedOutput(); err != nil {
			freshErr = err.Error() + "\n" + string(out)
			os.RemoveAll(dir)
			return
		}
		freshDir = dir
	})
	if freshDir != "" {
		dirs["fresh"] = freshDir
	} else {
		t.Logf("NOTE: fresh fixtures not generated (%s); testing the committed set only", freshErr)
	}
	return dirs
}

// copyFixture copies the named files of dir into a new t.TempDir() and
// returns it. Absent optional files are skipped.
func copyFixture(t *testing.T, dir string, names ...string) string {
	t.Helper()
	tmp := t.TempDir()
	for _, n := range names {
		b, err := os.ReadFile(filepath.Join(dir, n))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(tmp, n), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return tmp
}

func hashFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func openSQLiteStore(t *testing.T, path string) Store {
	t.Helper()
	s, err := Open(context.Background(), Config{Backend: "sqlite", SQLitePath: path, Logger: quietLog()})
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// mustUnavailable asserts err is a fail-closed error.
func mustUnavailable(t *testing.T, what string, err error) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: no error; the store answered", what)
	}
	if !errors.Is(err, ErrUnavailable) {
		t.Fatalf("%s: error does not match ErrUnavailable: %v", what, err)
	}
}
