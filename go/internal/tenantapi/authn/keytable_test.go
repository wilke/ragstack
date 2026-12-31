package authn

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"reflect"
	"runtime"
	"runtime/debug"
	"strings"
	"testing"
	"unsafe"
)

func TestKeyTableLookup(t *testing.T) {
	tbl, err := NewKeyTable(
		[]string{keyA, keyB, keyC, keyA, ""},
		map[string]string{keyA: "svc-a", keyB: "svc-b", "not-in-api-keys": "ghost"},
		map[string]string{keyA: "admin", keyB: "researcher", "not-in-api-keys": "admin"},
		"researcher")
	if err != nil {
		t.Fatal(err)
	}
	if tbl.Configured() != 5 || tbl.Len() != 3 {
		t.Fatalf("configured %d, distinct %d", tbl.Configured(), tbl.Len())
	}
	for key, want := range map[string]KeyRecord{
		keyA: {Tenant: "svc-a", Role: "admin"},
		keyB: {Tenant: "svc-b", Role: "user"},
		keyC: {Tenant: DefaultTenant, Role: "user"},
	} {
		got, ok := tbl.Lookup(key)
		sum := sha256.Sum256([]byte(key))
		want.Fingerprint = "sha256:" + hex.EncodeToString(sum[:])[:16] // internal/ctl/auth.Fingerprint
		if !ok || got != want {
			t.Errorf("%v %+v, want %+v", ok, got, want)
		}
	}
	for _, miss := range []string{"", "not-in-api-keys", keyA[:len(keyA)-1], keyA + "0", strings.ToUpper(keyA), keyA + "\x00", " " + keyA} {
		if rec, ok := tbl.Lookup(miss); ok || rec != (KeyRecord{}) {
			t.Errorf("a key that is not configured matched: %+v", rec)
		}
	}
	empty, _ := NewKeyTable(nil, nil, nil, "user")
	if _, ok := empty.Lookup(keyA); ok || empty.Configured() != 0 {
		t.Fatal("empty table")
	}
	if _, err := NewKeyTable([]string{keyA, "cl\xc3\xa9"}, nil, nil, "user"); err == nil || strings.Contains(err.Error(), "cl") || !strings.Contains(err.Error(), "API_KEYS[1]") {
		t.Fatalf("non-ASCII configured key: %v", err)
	}
}

// An entry is HMAC-SHA-256 of the key's SHA-256 under a per-table random key:
// equal to crypto/hmac's, and different between two tables for the same key.
func TestKeyTableDigestIsKeyedHMAC(t *testing.T) {
	a, _ := NewKeyTable([]string{keyA}, nil, nil, "user")
	b, _ := NewKeyTable([]string{keyA}, nil, nil, "user")
	for _, msg := range []string{"", "k", keyA, strings.Repeat("x", 63), strings.Repeat("x", 64), strings.Repeat("y", 1000)} {
		sum := sha256.Sum256([]byte(msg))
		m := hmac.New(sha256.New, a.mac[:sha256.Size])
		m.Write(sum[:])
		if got := a.digest(msg); !bytes.Equal(got[:], m.Sum(nil)) {
			t.Fatalf("digest(%d bytes) is not HMAC-SHA-256 of the SHA-256", len(msg))
		}
	}
	if a.digest(keyA) == b.digest(keyA) || a.mac == b.mac {
		t.Fatal("two tables share a digest key")
	}
	if plain := sha256.Sum256([]byte(keyA)); a.entries[0].digest == plain {
		t.Fatal("the table stores the unkeyed SHA-256")
	}
}

// Structural pin of the constant-time comparison: Lookup compares the
// presented key's digest with every entry through subtle.ConstantTimeCompare
// inside one loop that has no branch, no early exit and no other comparison;
// nothing in the package compares a key or a digest any other way.
func TestKeyComparisonIsConstantTime(t *testing.T) {
	fset := token.NewFileSet()
	parse := func(name string) *ast.File {
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	kt := parse("keytable.go")
	var lookup *ast.FuncDecl
	for _, d := range kt.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Name.Name == "Lookup" {
			lookup = fd
		}
	}
	if lookup == nil {
		t.Fatal("no Lookup")
	}
	loops, compares := 0, 0
	ast.Inspect(lookup.Body, func(n ast.Node) bool {
		loop, ok := n.(*ast.RangeStmt)
		if !ok {
			return true
		}
		loops++
		if id, ok := loop.X.(*ast.SelectorExpr); !ok || id.Sel.Name != "entries" {
			t.Error("Lookup's loop does not range over every entry")
		}
		ast.Inspect(loop.Body, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.IfStmt, *ast.BranchStmt, *ast.ReturnStmt, *ast.SwitchStmt, *ast.GoStmt, *ast.DeferStmt:
				t.Errorf("Lookup's loop contains a %T: its running time must not depend on which entry matches", n)
			case *ast.BinaryExpr:
				if x.Op == token.EQL || x.Op == token.NEQ || x.Op == token.LAND || x.Op == token.LOR {
					t.Errorf("Lookup's loop contains a %s comparison", x.Op)
				}
			case *ast.CallExpr:
				if sel, ok := x.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "ConstantTimeCompare" {
					if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "subtle" {
						compares++
					}
				}
			}
			return true
		})
		return false
	})
	if loops != 1 || compares != 1 {
		t.Fatalf("Lookup has %d loops and %d subtle.ConstantTimeCompare calls in them; want 1 and 1", loops, compares)
	}

	// No other way of comparing secrets anywhere in the package's code.
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f := parse(name)
		for _, imp := range f.Imports {
			if p := strings.Trim(imp.Path.Value, `"`); p == "bytes" || p == "crypto/hmac" || p == "reflect" {
				t.Errorf("%s imports %s: keys and digests are compared with crypto/subtle only", name, p)
			}
		}
		ast.Inspect(f, func(n ast.Node) bool {
			b, ok := n.(*ast.BinaryExpr)
			if !ok || (b.Op != token.EQL && b.Op != token.NEQ) {
				return true
			}
			for i, side := range []ast.Expr{b.X, b.Y} {
				other := []ast.Expr{b.Y, b.X}[i]
				if mentions(side, "apiKey", "presented", "digest", "credential", "mac") {
					if lit, ok := other.(*ast.BasicLit); !ok || lit.Value != `""` {
						t.Errorf("%s: %s compares a key, a credential or a digest with ==/!= (only the empty-string test is allowed)",
							name, fset.Position(b.Pos()))
					}
				}
			}
			return true
		})
	}
}

func mentions(e ast.Expr, names ...string) bool {
	found := false
	ast.Inspect(e, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.Ident:
			for _, nm := range names {
				found = found || x.Name == nm
			}
		case *ast.SelectorExpr:
			for _, nm := range names {
				found = found || x.Sel.Name == nm
			}
		}
		return !found
	})
	return found
}

// --- no plaintext retained -------------------------------------------------

// The buffers digests works in are zero when it returns, whether the garbage
// collector has got to them or not. (The heap dump below only sees LIVE
// objects; this covers the dead ones.)
func TestDigestScratchIsWiped(t *testing.T) {
	var sizes []int
	scratchHook = func(scratch ...[]byte) {
		for _, b := range scratch {
			sizes = append(sizes, len(b))
			for _, c := range b {
				if c != 0 {
					t.Fatal("a scratch buffer was left with content")
				}
			}
		}
	}
	defer func() { scratchHook = nil }()
	tbl, err := NewKeyTable([]string{keyA, keyB}, nil, nil, "user")
	if err != nil {
		t.Fatal(err)
	}
	tbl.Lookup(keyA)
	tbl.Lookup("something else entirely")
	// Four digests (two keys built, two looked up), three buffers each: the
	// key's copy, then the two HMAC blocks.
	if len(sizes) != 12 || sizes[0] != len(keyA) || sizes[1] != sha256.BlockSize+sha256.Size {
		t.Fatalf("scratch buffers seen: %v", sizes)
	}
}

// marker fills a fresh buffer with a 48-byte pattern that is computed, never
// spelled: it exists in this process only in buffers this function returned.
func marker(seed byte) []byte {
	b := make([]byte, 48)
	for i := range b {
		b[i] = 'A' + byte((int(seed)+i*7+i*i*3)%26)
	}
	return b
}

// view is b as a string WITHOUT copying, so the test can hand a key to code
// that takes strings and still erase every byte of it afterwards.
func view(b []byte) string { return unsafe.String(&b[0], len(b)) }

// heapDump is the Go runtime's dump of the live heap (object contents,
// goroutine stacks, globals) after a full collection.
func heapDump(t *testing.T) []byte {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "heap")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	runtime.GC()
	runtime.GC()
	debug.WriteHeapDump(f.Fd())
	b, err := os.ReadFile(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	if len(b) < 1<<16 {
		t.Fatalf("heap dump is only %d bytes", len(b))
	}
	return b
}

// TestNoPlaintextRetained is the P9 row's "heap-free assertion on the
// table". After a KeyTable is built from a key and that key is looked up,
// and once the CALLER has erased its own copies, no live object in the
// process contains the key — not the table, not a buffer the table's code
// allocated on the way. The control at the end shows the method can see a
// retained copy. What this does not and cannot cover is in KeyTable's doc:
// memory the caller keeps (settings.Hidden, the process environment, the
// request's header map).
func TestNoPlaintextRetained(t *testing.T) {
	const seedKey, seedOther = 3, 11
	configured := marker(seedKey)
	other := marker(seedOther)
	tenants := map[string]string{view(configured): "svc-a"}
	roles := map[string]string{view(configured): "admin"}
	tbl, err := NewKeyTable([]string{view(configured), view(other)}, tenants, roles, "user")
	if err != nil {
		t.Fatal(err)
	}
	presented := marker(seedKey)
	rec, ok := tbl.Lookup(view(presented))
	if !ok || rec.Tenant != "svc-a" || rec.Role != "admin" {
		t.Fatalf("lookup: %v %+v", ok, rec)
	}
	miss := marker(seedKey)
	miss[len(miss)-1]++
	if _, ok := tbl.Lookup(view(miss)); ok {
		t.Fatal("a different key matched")
	}

	// The caller erases what it owns. From here on the key exists nowhere
	// unless NewKeyTable or Lookup kept a copy.
	clear(tenants)
	clear(roles)
	for _, b := range [][]byte{configured, other, presented, miss} {
		wipe(b)
	}

	// 1. Nothing reachable from the table can hold a key: walk it.
	var walk func(v reflect.Value, path string)
	walk = func(v reflect.Value, path string) {
		switch v.Kind() {
		case reflect.Ptr, reflect.Interface:
			if !v.IsNil() {
				walk(v.Elem(), path)
			}
		case reflect.Struct:
			for i := 0; i < v.NumField(); i++ {
				walk(v.Field(i), path+"."+v.Type().Field(i).Name)
			}
		case reflect.Slice, reflect.Array:
			for i := 0; i < v.Len(); i++ {
				walk(v.Index(i), path)
			}
		case reflect.String:
			switch {
			case strings.HasSuffix(path, ".Tenant"), strings.HasSuffix(path, ".Role"), strings.HasSuffix(path, ".Fingerprint"):
			default:
				t.Errorf("KeyTable%s is a string field that is not a record field", path)
			}
		case reflect.Map, reflect.Chan, reflect.Func, reflect.UnsafePointer:
			t.Errorf("KeyTable%s is a %s", path, v.Kind())
		}
	}
	walk(reflect.ValueOf(tbl), "")

	// 2. No live heap object, stack frame or global holds the key.
	dump := heapDump(t)
	for _, seed := range []byte{seedKey, seedOther} {
		pattern := marker(seed) // regenerated only now, after the dump was taken
		for _, n := range []int{len(pattern), 24, 12} {
			for off := 0; off+n <= len(pattern); off += 6 {
				if bytes.Contains(dump, pattern[off:off+n]) {
					t.Fatalf("the heap dump contains %d bytes of a configured or presented key", n)
				}
			}
		}
	}

	// 3. Control: a copy that IS retained is found by the same search.
	kept := marker(seedKey)
	dump = heapDump(t)
	if !bytes.Contains(dump, marker(seedKey)) {
		t.Fatal("control failed: the heap dump does not show a retained buffer, so step 2 proves nothing")
	}
	runtime.KeepAlive(kept)
	runtime.KeepAlive(tbl)

	// The table still works with every plaintext copy gone.
	again := marker(seedKey)
	if rec, ok := tbl.Lookup(view(again)); !ok || rec.Tenant != "svc-a" {
		t.Fatal("lookup after the wipe")
	}
}
