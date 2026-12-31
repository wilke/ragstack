package compare

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
)

// Keys maps a principal name to its API key. Keys come only from a key file
// (section 6.3: never on the command line); only Fingerprint ever reaches
// output.
type Keys struct{ byName map[string]string }

// Fingerprint is "sha256:" + the first 16 hex characters of the key's SHA-256,
// the same shape as the ctl's key ledger (internal/ctl/auth.Fingerprint).
func Fingerprint(key string) string {
	sum := sha256.Sum256([]byte(key))
	return "sha256:" + hex.EncodeToString(sum[:])[:16]
}

// LoadKeyFile reads `name=key` lines (blank lines and # comments ignored).
// The file must not be readable or writable by group or others. Errors name
// line numbers, never key material.
func LoadKeyFile(path string) (*Keys, error) {
	st, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("key file: %w", err)
	}
	if st.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("key file %s has mode %#o; it must be 0600 (no group or other access)", path, st.Mode().Perm())
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("key file: %w", err)
	}
	defer f.Close()
	k := &Keys{byName: map[string]string{}}
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, key, ok := strings.Cut(line, "=")
		name, key = strings.TrimSpace(name), strings.TrimSpace(key)
		if !ok || name == "" || key == "" {
			return nil, fmt.Errorf("key file %s line %d: want name=key", path, n)
		}
		if _, dup := k.byName[name]; dup {
			return nil, fmt.Errorf("key file %s line %d: duplicate name %q", path, n, name)
		}
		k.byName[name] = key
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("key file %s: %w", path, err)
	}
	if len(k.byName) == 0 {
		return nil, fmt.Errorf("key file %s holds no keys", path)
	}
	return k, nil
}

// NewKeys builds a key table in memory (tests).
func NewKeys(m map[string]string) *Keys {
	c := make(map[string]string, len(m))
	for n, v := range m {
		c[n] = v
	}
	return &Keys{byName: c}
}

// Get returns the key for a principal name.
func (k *Keys) Get(name string) (string, bool) {
	v, ok := k.byName[name]
	return v, ok
}

// Only returns the single principal's name when the file holds exactly one.
func (k *Keys) Only() (string, bool) {
	if len(k.byName) != 1 {
		return "", false
	}
	for n := range k.byName {
		return n, true
	}
	return "", false
}
