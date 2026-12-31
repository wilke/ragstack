package lifecycle

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/ragstack/ragstack/internal/tenantapi/sqliteread"
)

const committedFixtures = "testdata/fixtures"

// TestMain doubles as the SIGKILL test's victim: with LIFECYCLE_KILL_DB set
// the binary flushes into that registry until it is killed.
func TestMain(m *testing.M) {
	if db := os.Getenv("LIFECYCLE_KILL_DB"); db != "" {
		killHelper(db, os.Getenv("LIFECYCLE_KILL_MODE"))
		return
	}
	os.Exit(m.Run())
}

func quietLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// clock is an injected, settable clock.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock(t time.Time) *clock { return &clock{t: t} }
func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}
func (c *clock) Set(t time.Time) {
	c.mu.Lock()
	c.t = t
	c.mu.Unlock()
}
func (c *clock) Add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// copyFixtureDB copies the committed Python-written registry into a temp dir
// and returns its path. Every database a test opens lives under t.TempDir().
func copyFixtureDB(t *testing.T) string {
	t.Helper()
	return copyDB(t, filepath.Join(committedFixtures, "gate.db"))
}

func copyDB(t *testing.T, src string) string {
	t.Helper()
	raw, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "registry.db")
	if err := os.WriteFile(dst, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return dst
}

// readRows reads every column of every row through a read-only connection.
func readRows(t *testing.T, path string) map[string]map[string]any {
	t.Helper()
	db, err := sql.Open("sqlite", sqliteread.DSN(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query("SELECT * FROM collections")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	out := map[string]map[string]any{}
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		row := map[string]any{}
		for i, c := range cols {
			if b, ok := vals[i].([]byte); ok {
				vals[i] = string(b)
			}
			row[c] = vals[i]
		}
		out[fmt.Sprint(row["id"])] = row
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// rwExec runs statements on a plain read-write connection: TEST SETUP only
// (shapes Python never writes), always on a file under t.TempDir().
func rwExec(t *testing.T, path string, stmts ...string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?mode=rw&_pragma=busy_timeout(10000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
}

func newWriter(t *testing.T, path string) *SQLiteWriter {
	t.Helper()
	w, err := NewSQLiteWriter(path, false, quietLog())
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// diffOnly fails unless before and after differ exactly in last_accessed_at
// of the ids in changed (and nowhere else).
func diffOnly(t *testing.T, before, after map[string]map[string]any, changed ...string) {
	t.Helper()
	want := map[string]bool{}
	for _, id := range changed {
		want[id] = true
	}
	if len(before) != len(after) {
		t.Errorf("row count %d -> %d", len(before), len(after))
	}
	for id, b := range before {
		a, ok := after[id]
		if !ok {
			t.Errorf("row %q disappeared", id)
			continue
		}
		for col, bv := range b {
			if av := a[col]; av != bv {
				if col == "last_accessed_at" && want[id] {
					continue
				}
				t.Errorf("row %q column %s changed: %v -> %v", id, col, bv, av)
			}
		}
		if want[id] && a["last_accessed_at"] == b["last_accessed_at"] {
			t.Errorf("row %q: last_accessed_at not written (%v)", id, a["last_accessed_at"])
		}
	}
}

// ---- Python ---------------------------------------------------------------

func repoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs("../../../..")
	if err != nil {
		t.Fatal(err)
	}
	return root
}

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
	probeOnce sync.Once
	probeOK   bool
	probeOut  string
)

// generator returns a command running testdata/gen_lifecycle.py, or skips
// the test LOUDLY when Python or the ragstack package is unavailable.
func generator(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()
	py := pythonCmd()
	root := repoRoot(t)
	probeOnce.Do(func() {
		if py == "" {
			return
		}
		probe := exec.Command(py, "-c", "import ragstack.api.lifecycle, ragstack.ops.evict")
		probe.Env = append(os.Environ(), "PYTHONPATH="+filepath.Join(root, "python"))
		out, err := probe.CombinedOutput()
		probeOK, probeOut = err == nil, string(out)
	})
	if !probeOK {
		t.Skipf("SKIPPED — NO PYTHON: this test drives the PYTHON collection store and lifecycle "+
			"gate (testdata/gen_lifecycle.py). Set RAGSTACK_PYTHON to an interpreter with "+
			"ragstack's dependencies to run it. %s", probeOut)
	}
	gen, _ := filepath.Abs("testdata/gen_lifecycle.py")
	cmd := exec.Command(py, append([]string{gen}, args...)...)
	cmd.Env = append(os.Environ(), "PYTHONPATH="+filepath.Join(root, "python"))
	cmd.Dir = t.TempDir() // never the repository: no .env is read from it
	return cmd
}

// pySession is a Python process holding a SqliteCollectionStore on path.
type pySession struct {
	t     *testing.T
	cmd   *exec.Cmd
	stdin io.WriteCloser
	out   *bufio.Scanner
}

func startSession(t *testing.T, path string) *pySession {
	t.Helper()
	cmd := generator(t, "session", "--path", path)
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	s := &pySession{t: t, cmd: cmd, stdin: stdin, out: bufio.NewScanner(stdout)}
	s.out.Buffer(make([]byte, 1<<20), 16<<20)
	t.Cleanup(func() {
		stdin.Close()
		cmd.Process.Kill()
		cmd.Wait()
	})
	if !s.out.Scan() || s.out.Text() != "ready" {
		t.Fatalf("python session did not start: %q", s.out.Text())
	}
	return s
}

// do runs one op and decodes its result into out (when non-nil).
func (s *pySession) do(out any, op map[string]any) {
	s.t.Helper()
	if err := s.try(out, op); err != nil {
		s.t.Fatalf("python %v: %v", op["op"], err)
	}
}

func (s *pySession) try(out any, op map[string]any) error {
	line, _ := json.Marshal(op)
	if _, err := s.stdin.Write(append(line, '\n')); err != nil {
		return err
	}
	if !s.out.Scan() {
		return fmt.Errorf("session ended: %v", s.out.Err())
	}
	var res struct {
		OK     bool            `json:"ok"`
		Error  string          `json:"error"`
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(s.out.Bytes(), &res); err != nil {
		return err
	}
	if !res.OK {
		return fmt.Errorf("%s", res.Error)
	}
	if out != nil {
		return json.Unmarshal(res.Result, out)
	}
	return nil
}

type pyDump struct {
	Records map[string]map[string]any `json:"records"`
	Raw     map[string]map[string]any `json:"raw"`
}

func (s *pySession) dump() pyDump {
	s.t.Helper()
	var d pyDump
	s.do(&d, map[string]any{"op": "dump"})
	return d
}

func (s *pySession) create(ids ...string) {
	s.t.Helper()
	for i, id := range ids {
		s.do(nil, map[string]any{"op": "create", "id": id, "n": i})
	}
}

// ---- the SIGKILL victim ---------------------------------------------------

// killHelper flushes into db until killed. Mode "hold": print "in-tx" once
// the updates are executed and the transaction is still open, then block
// forever. Mode "loop": flush as fast as possible.
func killHelper(db, mode string) {
	w, err := NewSQLiteWriter(db, false, quietLog())
	if err != nil {
		fmt.Println("error", err)
		os.Exit(2)
	}
	if mode == "hold" {
		w.beforeCommit = func() {
			fmt.Println("in-tx")
			select {}
		}
	}
	ids := make([]string, 40)
	for i := range ids {
		ids[i] = fmt.Sprintf("k%03d", i)
	}
	fmt.Println("ready")
	for {
		batch := make([]Touch, len(ids))
		now := time.Now()
		for i, id := range ids {
			batch[i] = Touch{ID: id, At: now}
		}
		if _, err := w.WriteTouches(context.Background(), batch); err != nil {
			fmt.Println("error", err)
		}
	}
}

func testLogger(w io.Writer) *slog.Logger { return slog.New(slog.NewTextHandler(w, nil)) }
