package authn

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"sort"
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

// KeyTable is the API-key lookup of plan 5.4 (stage A, step P9; stage B, step
// P26). It is built once at startup from the two forms a key can be
// configured in — plaintext (API_KEYS, API_KEY_TENANTS, API_KEY_ROLES) and
// digest (API_KEY_DIGESTS, API_KEY_DIGEST_TENANTS, API_KEY_DIGEST_ROLES) —
// and holds, per configured key, only HMAC-SHA-256(k, SHA-256(key)) under a
// random per-process k, plus the key's record. A plaintext entry is hashed
// at startup; a digest entry already is SHA-256(key). After that the two
// forms are the same kind of entry and are looked up the same way.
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
// A tenant whose environment carries only the digest form (stage C) hands
// this process no plaintext key at all.
type KeyTable struct {
	mac         [sha256.BlockSize]byte // the HMAC key, zero-padded to a block
	entries     []keyEntry
	configured  int
	fromDigests int
}

type keyEntry struct {
	digest [sha256.Size]byte
	rec    KeyRecord
}

// DigestKeys is the digest form of the key settings.
type DigestKeys struct {
	List    []string          // API_KEY_DIGESTS
	Tenants map[string]string // API_KEY_DIGEST_TENANTS, keyed by List's entries
	Roles   map[string]string // API_KEY_DIGEST_ROLES, keyed by List's entries
}

// The one spelling of a digest entry: "sha256:" and the 64 lower-case
// hexadecimal characters of SHA-256(key). The first 23 characters are the
// key's fingerprint.
const (
	digestPrefix   = "sha256:"
	digestEntryLen = len(digestPrefix) + 2*sha256.Size
	fingerprintLen = len(digestPrefix) + 16
	digestShape    = `"sha256:" followed by the 64 lower-case hexadecimal characters of the key's SHA-256`
)

// emptyKeySum is SHA-256(""): the digest no configured entry may carry.
var emptyKeySum = sha256.Sum256(nil)

// parseKeyDigest decodes one digest entry. Exactly one spelling is accepted:
// no upper-case hex, no surrounding space, no other algorithm, no other
// length.
func parseKeyDigest(entry string) (sum [sha256.Size]byte, ok bool) {
	if len(entry) != digestEntryLen || entry[:len(digestPrefix)] != digestPrefix {
		return sum, false
	}
	nibble := func(c byte) (byte, bool) {
		switch {
		case c >= '0' && c <= '9':
			return c - '0', true
		case c >= 'a' && c <= 'f':
			return c - 'a' + 10, true
		}
		return 0, false
	}
	hexPart := entry[len(digestPrefix):]
	for i := range sum {
		hi, ok1 := nibble(hexPart[2*i])
		lo, ok2 := nibble(hexPart[2*i+1])
		if !ok1 || !ok2 {
			return [sha256.Size]byte{}, false
		}
		sum[i] = hi<<4 | lo
	}
	return sum, true
}

// PlaintextKeyRecord is the tenant and the normalized role the plaintext form
// gives one key: tenant is API_KEY_TENANTS[key] when that entry exists
// (hasTenant), else DefaultTenant; role is API_KEY_ROLES[key] when that
// entry exists (hasRole), else defaultRole; the role is normalized either
// way. A digest entry's record is its two map entries, the role normalized
// (NormalizeRole). These are the two records NewKeyTableWithDigests compares
// for a key configured in both forms; the ctl's adopt preview compares the
// same two.
func PlaintextKeyRecord(tenant string, hasTenant bool, role string, hasRole bool, defaultRole string) (string, string) {
	if !hasTenant {
		tenant = DefaultTenant
	}
	if !hasRole {
		role = defaultRole
	}
	return tenant, NormalizeRole(role)
}

// NewKeyTable builds the table from the plaintext form alone; see
// NewKeyTableWithDigests.
func NewKeyTable(keys []string, tenants, roles map[string]string, defaultRole string) (*KeyTable, error) {
	return NewKeyTableWithDigests(keys, tenants, roles, defaultRole, DigestKeys{})
}

// NewKeyTableWithDigests builds the table from both forms: the union of the
// digest entries and the hashed plaintext entries.
//
// The plaintext form is read the way _principal_from_key reads the settings:
// every element of keys is a key; its tenant is tenants[key], else
// DefaultTenant; its role is roles[key], else defaultRole, normalized.
// Entries of the two maps for keys not in keys are ignored, as in Python. An
// empty key can never be presented and is counted but not stored. A key with
// a non-ASCII byte is refused: a presented one can never match it, and in
// Python its mere presence makes every keyed request a 500
// (secrets.compare_digest raises TypeError). A key listed twice is one
// record.
//
// The digest form has no Python reader and is held to one shape; each of
// these is an error, so the process does not start:
//
//   - an element of dg.List that is not exactly "sha256:" + 64 lower-case hex
//     characters (upper case, another length, surrounding space, "");
//   - an element listed twice;
//   - the digest of the empty string (an empty key is never accepted);
//   - an element with no entry in dg.Tenants, or none in dg.Roles: a digest
//     entry never takes the default tenant or DEFAULT_ROLE;
//   - a name in dg.Tenants or dg.Roles that is not a digest entry of that
//     shape, or is not in dg.List;
//   - a key configured in both forms whose two records differ in tenant or
//     in (normalized) role.
//
// A key configured in both forms with equal records is one entry. No error
// contains a key or a digest: a list element is named by its position, and
// a well-formed digest by its fingerprint.
func NewKeyTableWithDigests(keys []string, tenants, roles map[string]string, defaultRole string, dg DigestKeys) (*KeyTable, error) {
	t := &KeyTable{configured: len(keys) + len(dg.List)}
	if _, err := rand.Read(t.mac[:sha256.Size]); err != nil {
		return nil, fmt.Errorf("API key table: no randomness for the digest key: %w", err)
	}

	// The digest form. listed maps SHA-256(key) to the entry's record; it is
	// dropped when this function returns.
	listed := make(map[[sha256.Size]byte]KeyRecord, len(dg.List))
	for i, entry := range dg.List {
		sum, ok := parseKeyDigest(entry)
		if !ok {
			return nil, fmt.Errorf("API_KEY_DIGESTS[%d] is not %s", i, digestShape)
		}
		fp := entry[:fingerprintLen]
		if sum == emptyKeySum {
			return nil, fmt.Errorf("API_KEY_DIGESTS[%d] is the SHA-256 of the empty string; an empty key "+
				"is never accepted, so this entry would name no presentable key; remove it", i)
		}
		if _, twice := listed[sum]; twice {
			return nil, fmt.Errorf("API_KEY_DIGESTS lists the key with fingerprint %s more than once", fp)
		}
		tenant, ok := dg.Tenants[entry]
		if !ok {
			return nil, fmt.Errorf("API_KEY_DIGEST_TENANTS has no entry for the key with fingerprint %s; "+
				"every element of API_KEY_DIGESTS needs its tenant there", fp)
		}
		role, ok := dg.Roles[entry]
		if !ok {
			return nil, fmt.Errorf("API_KEY_DIGEST_ROLES has no entry for the key with fingerprint %s; "+
				"every element of API_KEY_DIGESTS needs its role there (DEFAULT_ROLE is not applied to a digest entry)", fp)
		}
		rec := KeyRecord{Tenant: tenant, Role: NormalizeRole(role), Fingerprint: fp}
		listed[sum] = rec
		t.entries = append(t.entries, keyEntry{digest: t.seal(sum), rec: rec})
		t.fromDigests++
	}
	for _, m := range []struct {
		name  string
		names map[string]string
	}{{"API_KEY_DIGEST_TENANTS", dg.Tenants}, {"API_KEY_DIGEST_ROLES", dg.Roles}} {
		for _, name := range sortedNames(m.names) {
			sum, ok := parseKeyDigest(name)
			if !ok {
				return nil, fmt.Errorf("%s has an entry whose name is not %s", m.name, digestShape)
			}
			if _, ok := listed[sum]; !ok {
				return nil, fmt.Errorf("%s has an entry for the key with fingerprint %s, which is not in "+
					"API_KEY_DIGESTS; the three settings are edited together", m.name, name[:fingerprintLen])
			}
		}
	}

	// The plaintext form.
	seen := make(map[[sha256.Size]byte]bool, len(keys))
	for i, k := range keys {
		if !isASCII(k) {
			return nil, fmt.Errorf("API_KEYS[%d] contains a non-ASCII character; no presented key can match it, "+
				"and the Python API answers 500 to every keyed request while it is configured", i)
		}
		if k == "" {
			continue
		}
		tenant, hasTenant := tenants[k]
		role, hasRole := roles[k]
		rec := KeyRecord{}
		rec.Tenant, rec.Role = PlaintextKeyRecord(tenant, hasTenant, role, hasRole, defaultRole)
		sum := sum256(k)
		rec.Fingerprint = digestPrefix + hex.EncodeToString(sum[:8])
		if seen[sum] { // API_KEYS lists a key twice: one record, the same
			continue
		}
		seen[sum] = true
		if other, both := listed[sum]; both {
			// Configured in both forms: the two records must be the same.
			if other.Tenant != rec.Tenant {
				return nil, fmt.Errorf("the key with fingerprint %s is configured in API_KEYS and in "+
					"API_KEY_DIGESTS with different tenants (API_KEY_TENANTS and API_KEY_DIGEST_TENANTS disagree)",
					rec.Fingerprint)
			}
			if other.Role != rec.Role {
				return nil, fmt.Errorf("the key with fingerprint %s is configured in API_KEYS and in "+
					"API_KEY_DIGESTS with different roles (API_KEY_ROLES or DEFAULT_ROLE and API_KEY_DIGEST_ROLES disagree)",
					rec.Fingerprint)
			}
			continue
		}
		t.entries = append(t.entries, keyEntry{digest: t.seal(sum), rec: rec})
	}
	return t, nil
}

func sortedNames(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Configured is len(API_KEYS) + len(API_KEY_DIGESTS): 0 means the keyless
// arrangement.
func (t *KeyTable) Configured() int { return t.configured }

// Len is the number of distinct, presentable keys.
func (t *KeyTable) Len() int { return len(t.entries) }

// FromDigests is the number of entries that came from API_KEY_DIGESTS.
func (t *KeyTable) FromDigests() int { return t.fromDigests }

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
//
// The empty string matches nothing, whatever the table holds; it is answered
// before any digest is computed.
func (t *KeyTable) Lookup(presented string) (KeyRecord, bool) {
	if presented == "" {
		return KeyRecord{}, false
	}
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

// digest is HMAC-SHA-256(t.mac, SHA-256(key)): what an entry holds.
func (t *KeyTable) digest(key string) [sha256.Size]byte { return t.seal(sum256(key)) }

// sum256 is SHA-256(key). The only buffer that ever holds the key is the
// one below, which is overwritten before return.
func sum256(key string) [sha256.Size]byte {
	buf := make([]byte, len(key))
	copy(buf, key)
	sum := sha256.Sum256(buf)
	wipe(buf)
	if scratchHook != nil {
		scratchHook(buf)
	}
	return sum
}

// seal is HMAC-SHA-256(t.mac, sum), written out (RFC 2104) over two fixed
// arrays rather than taken from crypto/hmac, whose heap-allocated hash state
// outlives the call.
func (t *KeyTable) seal(sum [sha256.Size]byte) [sha256.Size]byte {
	const block = sha256.BlockSize
	var inner, outer [block + sha256.Size]byte
	for i := 0; i < block; i++ {
		inner[i] = t.mac[i] ^ 0x36
		outer[i] = t.mac[i] ^ 0x5c
	}
	copy(inner[block:], sum[:])
	first := sha256.Sum256(inner[:])
	copy(outer[block:], first[:])
	sealed := sha256.Sum256(outer[:])
	wipe(inner[:])
	wipe(outer[:])
	if scratchHook != nil {
		scratchHook(inner[:], outer[:])
	}
	return sealed
}

// scratchHook, when set (tests only), is shown the scratch buffers of
// sum256 and seal as they are left behind.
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
