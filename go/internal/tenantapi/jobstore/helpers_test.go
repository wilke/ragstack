package jobstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

const committedFixtures = "testdata/fixtures"

const (
	tenantA     = "tenant-a"
	tenantB     = "bvbrc:ünï-数据@patricbrc.org"
	tenantOther = "tenant-other"
)

func TestMain(m *testing.M) {
	code := m.Run()
	if freshDir != "" {
		os.RemoveAll(freshDir)
	}
	os.Exit(code)
}

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func repoRoot(t testing.TB) string {
	t.Helper()
	root, err := filepath.Abs("../../../..")
	if err != nil {
		t.Fatal(err)
	}
	return root
}

// pythonCmd is the interpreter that runs the generator, or "".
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

// genCmd runs testdata/gen_fixtures.py with args, PYTHONPATH at this
// checkout's python/, and cwd in a temp dir (so no .env is picked up).
func genCmd(t testing.TB, args ...string) *exec.Cmd {
	gen, _ := filepath.Abs("testdata/gen_fixtures.py")
	cmd := exec.Command(pythonCmd(), append([]string{gen}, args...)...)
	cmd.Env = append(os.Environ(), "PYTHONPATH="+filepath.Join(repoRoot(t), "python"))
	cmd.Dir = os.TempDir()
	return cmd
}

// generator returns a generator command or skips LOUDLY without Python.
func generator(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()
	py := pythonCmd()
	if py != "" {
		probe := exec.Command(py, "-c", "import ragstack.jobstore, ragstack.api.routers.jobs")
		probe.Env = append(os.Environ(), "PYTHONPATH="+filepath.Join(repoRoot(t), "python"))
		probe.Dir = os.TempDir()
		if out, err := probe.CombinedOutput(); err != nil {
			t.Logf("python probe failed: %v\n%s", err, out)
			py = ""
		}
	}
	if py == "" {
		t.Skip("SKIPPED — NO PYTHON: this test drives the PYTHON job store " +
			"(testdata/gen_fixtures.py). Set RAGSTACK_PYTHON to an interpreter with " +
			"ragstack's dependencies to run it.")
	}
	return genCmd(t, args...)
}

var (
	freshOnce sync.Once
	freshDir  string
	freshErr  string
)

// fixtureDirs is the committed set plus, when Python is available, a set
// the generator writes now from the CURRENT Python code.
func fixtureDirs(t *testing.T) map[string]string {
	t.Helper()
	dirs := map[string]string{"committed": committedFixtures}
	freshOnce.Do(func() {
		if pythonCmd() == "" {
			freshErr = "no python"
			return
		}
		dir, err := os.MkdirTemp("", "jobstore-fixtures-")
		if err != nil {
			freshErr = err.Error()
			return
		}
		if out, err := genCmd(t, "fixtures", dir).CombinedOutput(); err != nil {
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

// copyFixture copies a database (and its -wal when there is one) from dir
// into a new temp dir and returns the copy's path. The reader never runs
// on the committed copy.
func copyFixture(t *testing.T, dir, name string) string {
	t.Helper()
	dst := t.TempDir()
	for _, n := range []string{name, name + "-wal"} {
		b, err := os.ReadFile(filepath.Join(dir, n))
		if errors.Is(err, os.ErrNotExist) && n != name {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dst, n), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return filepath.Join(dst, name)
}

func openStore(t *testing.T, path string) *Store {
	t.Helper()
	s, err := Open(context.Background(), Config{Backend: "sqlite", SQLitePath: path, Logger: quietLog()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// cases is a <db>.cases.json written by the generator.
type cases struct {
	JobIDs []string `json:"job_ids"`
	HTTP   []pyCase `json:"http"`
	Store  []pyCase `json:"store"`
}

type pyCase struct {
	Op     string          `json:"op"`
	JobID  string          `json:"job_id"`
	Caller string          `json:"caller"`
	Scope  string          `json:"scope"`
	Tenant *string         `json:"tenant"`
	Admin  bool            `json:"admin"`
	Limit  int             `json:"limit"`
	OK     bool            `json:"ok"`
	Value  json.RawMessage `json:"value"`
	Error  string          `json:"error"`
}

func loadCases(t *testing.T, path string) cases {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var c cases
	if err := json.Unmarshal(b, &c); err != nil {
		t.Fatal(err)
	}
	return c
}

// rowTenant reads one row's tenant_id with the reader's own read-only DSN
// (to tell which Python error cases are a foreign caller's).
func rowTenant(t *testing.T, path, jobID string) (string, bool) {
	t.Helper()
	db, err := sql.Open("sqlite", sqliteDSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var tenant string
	err = db.QueryRow("SELECT tenant_id FROM jobs WHERE job_id = ?", jobID).Scan(&tenant)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false
	}
	if err != nil {
		t.Fatal(err)
	}
	return tenant, true
}

// jsonEqual compares two JSON texts structurally.
func jsonEqual(t *testing.T, a, b []byte) bool {
	t.Helper()
	var x, y any
	if err := json.Unmarshal(a, &x); err != nil {
		t.Fatalf("%v: %s", err, a)
	}
	if err := json.Unmarshal(b, &y); err != nil {
		t.Fatalf("%v: %s", err, b)
	}
	xa, _ := json.Marshal(x)
	ya, _ := json.Marshal(y)
	return bytes.Equal(xa, ya)
}

type fileHashes struct{ db, wal string }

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

func hashFiles(t *testing.T, path string) fileHashes {
	t.Helper()
	return fileHashes{db: hashFile(t, path), wal: hashFile(t, path+"-wal")}
}

// openFilesUnder lists this process's open fds whose target is inside dir.
func openFilesUnder(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skipf("no /proc/self/fd: %v", err)
	}
	var out []string
	for _, e := range ents {
		target, err := os.Readlink(filepath.Join("/proc/self/fd", e.Name()))
		if err == nil && strings.HasPrefix(target, dir+string(os.PathSeparator)) {
			out = append(out, target)
		}
	}
	return out
}
