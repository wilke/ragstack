package authn

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
)

// KeyRecord is what a configured API key maps to.
type KeyRecord struct {
	Tenant string
	Role   string // normalized
	// Fingerprint is "sha256:" + the first 16 hex characters of the key's
	// SHA-256 (internal/ctl/auth.Fingerprint): 64 bits of an unsalted digest,
	// for logs and audit. Not the key, and not enough to find it for the
	// high-entropy keys the ctl mints.
	Fingerprint string
}

// KeyTable is the API-key lookup, "stage A" of plan 5.4. It is built once at
// startup from API_KEYS, API_KEY_TENANTS and API_KEY_ROLES and holds, per
// configured key, only HMAC-SHA-256(k, key) under a random per-process k,
// plus the key's record.
//
// # What "holds no plaintext" covers, exactly
//
//   - Nothing reachable from a KeyTable contains a configured key, and no
//     buffer this package allocates while building the table or looking a
//     key up still contains one when the call returns: each is overwritten
//     first. TestNoPlaintextRetained asserts both against a dump of the
//     live heap.
//   - It does NOT cover memory this package does not own. The strings the
//     table is built from are the caller's: settings.Hidden keeps
//     API_KEYS and the two maps (keyed by plaintext) for as long as the
//     Settings value is reachable, the Go runtime keeps its copy of the
//     process environment, and the kernel keeps the environment block.
//     Likewise a presented key lives in net/http's header map until the
//     request is done. Go strings are immutable; none of these can be wiped
//     from here.
//   - Remnants in dead stack frames (SHA-256's block buffer) are not heap
//     and are overwritten by later calls, but are not zeroed deliberately.
//
// So stage A removes the long-lived, purpose-built copy of every key from
// the request path and makes the comparison independent of the key bytes;
// removing the plaintext from the process is stage B/C (step P26), when the
// environment carries digests.
type KeyTable struct {
	mac        [sha256.BlockSize]byte // the HMAC key, zero-padded to a block
	entries    []keyEntry
	configured int
}

type keyEntry struct {
	digest [sha256.Size]byte
	rec    KeyRecord
}

// NewKeyTable builds the table the way _principal_from_key reads the
// settings: every element of keys is a key; its tenant is tenants[key], else
// DefaultTenant; its role is roles[key], else defaultRole, normalized.
// Entries of the two maps for keys not in keys are ignored, as in Python. An
// empty key can never be presented and is counted but not stored. A key with
// a non-ASCII byte is refused: a presented one can never match it, and in
// Python its mere presence makes every keyed request a 500
// (secrets.compare_digest raises TypeError). The error names the key's
// position, never the key.
func NewKeyTable(keys []string, tenants, roles map[string]string, defaultRole string) (*KeyTable, error) {
	t := &KeyTable{configured: len(keys)}
	if _, err := rand.Read(t.mac[:sha256.Size]); err != nil {
		return nil, fmt.Errorf("API key table: no randomness for the digest key: %w", err)
	}
	for i, k := range keys {
		if !isASCII(k) {
			return nil, fmt.Errorf("API_KEYS[%d] contains a non-ASCII character; no presented key can match it, "+
				"and the Python API answers 500 to every keyed request while it is configured", i)
		}
		if k == "" {
			continue
		}
		rec := KeyRecord{Tenant: DefaultTenant, Role: NormalizeRole(defaultRole)}
		if v, ok := tenants[k]; ok {
			rec.Tenant = v
		}
		if v, ok := roles[k]; ok {
			rec.Role = NormalizeRole(v)
		}
		d, plain := t.digests(k, true)
		rec.Fingerprint = "sha256:" + hex.EncodeToString(plain[:8])
		dup := 0 // API_KEYS lists a key twice: one record, the same
		for j := range t.entries {
			dup |= subtle.ConstantTimeCompare(t.entries[j].digest[:], d[:])
		}
		if dup == 0 {
			t.entries = append(t.entries, keyEntry{digest: d, rec: rec})
		}
	}
	return t, nil
}

// Configured is len(API_KEYS): 0 means the keyless arrangement.
func (t *KeyTable) Configured() int { return t.configured }

// Len is the number of distinct, presentable keys.
func (t *KeyTable) Len() int { return len(t.entries) }

// Fingerprints lists the keys' fingerprints (startup log; never the keys).
func (t *KeyTable) Fingerprints() []string {
	out := make([]string, len(t.entries))
	for i := range t.entries {
		out[i] = t.entries[i].rec.Fingerprint
	}
	return out
}

// Lookup returns the record of presented, if it is a configured key.
//
// The presented key is reduced to its keyed digest and that digest is
// compared with EVERY entry's using subtle.ConstantTimeCompare, with no early
// exit and no data-dependent branch inside the loop — the shape of Python's
// sum(compare_digest(...) for k in keys). The time taken depends on the
// length of the presented key and the number of configured keys, on nothing
// else. keytable_test.go pins this structure.
func (t *KeyTable) Lookup(presented string) (KeyRecord, bool) {
	d := t.digest(presented)
	found, at := 0, 0
	for i := range t.entries {
		eq := subtle.ConstantTimeCompare(t.entries[i].digest[:], d[:])
		at = subtle.ConstantTimeSelect(eq, i, at)
		found |= eq
	}
	if found == 0 {
		return KeyRecord{}, false
	}
	return t.entries[at].rec, true
}

// digest is HMAC-SHA-256(t.mac, key).
func (t *KeyTable) digest(key string) [sha256.Size]byte {
	d, _ := t.digests(key, false)
	return d
}

// digests returns HMAC-SHA-256(t.mac, key) and, when asked, SHA-256(key). HMAC is written
// out here (RFC 2104) rather than taken from crypto/hmac so the only buffer
// that ever holds the key is the one below, which is overwritten before
// return: crypto/hmac keeps the message tail in a heap-allocated hash state
// that Reset does not clear.
func (t *KeyTable) digests(key string, withPlain bool) (mac, plain [sha256.Size]byte) {
	const block = sha256.BlockSize
	buf := make([]byte, block+len(key))
	for i := 0; i < block; i++ {
		buf[i] = t.mac[i] ^ 0x36
	}
	copy(buf[block:], key)
	inner := sha256.Sum256(buf)
	if withPlain {
		plain = sha256.Sum256(buf[block:])
	}
	wipe(buf)
	var outer [block + sha256.Size]byte
	for i := 0; i < block; i++ {
		outer[i] = t.mac[i] ^ 0x5c
	}
	copy(outer[block:], inner[:])
	mac = sha256.Sum256(outer[:])
	wipe(outer[:])
	if scratchHook != nil {
		scratchHook(buf, outer[:])
	}
	return mac, plain
}

// scratchHook, when set (tests only), is shown the scratch buffers of
// digests as they are left behind.
var scratchHook func(scratch ...[]byte)

// wipe overwrites b. A function of its own, not inlined away as a dead
// store: the slice outlives the loop as far as the compiler can tell.
//
//go:noinline
func wipe(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}
