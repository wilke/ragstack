package ops

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/ragstack/ragstack/internal/ctl/envfile"
	"github.com/ragstack/ragstack/internal/ctl/registry"
)

// The digest form of the tenant API's key ledger (docs/design/go-api-phase1.md
// 5.4, stage B). Beside the plaintext triple (API_KEYS / API_KEY_TENANTS /
// API_KEY_ROLES), which the Python API reads, a ctl-minted key is written as
//
//	API_KEY_DIGESTS         JSON list of "sha256:" + hex(SHA-256(key))
//	API_KEY_DIGEST_TENANTS  JSON object, digest -> tenant string
//	API_KEY_DIGEST_ROLES    JSON object, digest -> role
//
// which the Go API reads as well. The six keys are ONE ledger: every op that
// adds a key writes both forms, and every op that withdraws one removes both,
// because the Go API accepts a key that is present in either.
const (
	keyAPIDigests       = "API_KEY_DIGESTS"
	keyAPIDigestTenants = "API_KEY_DIGEST_TENANTS"
	keyAPIDigestRoles   = "API_KEY_DIGEST_ROLES"
)

// digestLedgerKeys are the three digest-form env keys, in file order.
var digestLedgerKeys = []string{keyAPIDigests, keyAPIDigestTenants, keyAPIDigestRoles}

// ledgerEnvKeys are all six env keys of the key ledger.
var ledgerEnvKeys = []string{keyAPIKeys, keyAPITenant, keyAPIRoles, keyAPIDigests, keyAPIDigestTenants, keyAPIDigestRoles}

// keyDigest is a key's digest entry: "sha256:" + the 64 lower-case hex
// characters of its SHA-256. Its first 23 characters are fingerprint(key).
func keyDigest(key string) string {
	sum := sha256.Sum256([]byte(key))
	return "sha256:" + hex.EncodeToString(sum[:])
}

// digestHasFingerprint reports whether a digest entry belongs to the key
// with fingerprint fp ("sha256:" + 16 hex). The entry is compared in lower
// case, so an entry somebody typed in another case is still found by a
// revoke.
func digestHasFingerprint(entry, fp string) bool {
	return fp != "" && strings.HasPrefix(strings.ToLower(strings.TrimSpace(entry)), fp)
}

// ledgerEntry is one key going into the ledger.
type ledgerEntry struct {
	Key, Tenant, Role string
}

// addKeyDigests writes the digest form of entries: each key's digest is
// appended to API_KEY_DIGESTS (once) and mapped to its tenant string and
// role. Entries already in the file for other keys are kept as they are.
func addKeyDigests(f *envfile.File, entries ...ledgerEntry) error {
	list, err := jsonList(f, keyAPIDigests)
	if err != nil {
		return err
	}
	tenants, err := jsonMap(f, keyAPIDigestTenants)
	if err != nil {
		return err
	}
	roles, err := jsonMap(f, keyAPIDigestRoles)
	if err != nil {
		return err
	}
	have := map[string]bool{}
	for _, d := range list {
		have[d] = true
	}
	for _, e := range entries {
		d := keyDigest(e.Key)
		if !have[d] {
			have[d] = true
			list = append(list, d)
		}
		tenants[d], roles[d] = e.Tenant, e.Role
	}
	if err := setJSON(f, keyAPIDigests, list); err != nil {
		return err
	}
	if err := setJSON(f, keyAPIDigestTenants, tenants); err != nil {
		return err
	}
	return setJSON(f, keyAPIDigestRoles, roles)
}

// removeKeyDigests removes every digest-form entry of the key with
// fingerprint fp from the three digest keys and reports how many list
// elements it removed. A key the file does not carry is left absent: a tenant
// with no digest settings has none after a revoke either.
//
// The three digest keys are read as one unit. When any of them is present and
// is not the JSON its shape requires, none of the three is changed and
// unparsed names the ones that did not parse (in file order); removed is then
// 0 and says nothing about whether the key is configured by digest. The
// plaintext form is the caller's and is edited either way.
func removeKeyDigests(f *envfile.File, fp string) (removed int, unparsed []string, err error) {
	var list []string
	maps := map[string]map[string]string{}
	for _, key := range digestLedgerKeys {
		if _, ok := f.Get(key); !ok {
			continue
		}
		var perr error
		if key == keyAPIDigests {
			list, perr = jsonList(f, key)
		} else {
			maps[key], perr = jsonMap(f, key)
		}
		if perr != nil {
			unparsed = append(unparsed, key)
		}
	}
	if len(unparsed) > 0 {
		return 0, unparsed, nil
	}
	if _, ok := f.Get(keyAPIDigests); ok {
		kept := list[:0:0]
		for _, d := range list {
			if digestHasFingerprint(d, fp) {
				removed++
				continue
			}
			kept = append(kept, d)
		}
		if removed > 0 {
			if err := setJSON(f, keyAPIDigests, kept); err != nil {
				return 0, nil, err
			}
		}
	}
	for _, key := range []string{keyAPIDigestTenants, keyAPIDigestRoles} {
		m, ok := maps[key]
		if !ok {
			continue
		}
		changed := false
		for d := range m {
			if digestHasFingerprint(d, fp) {
				delete(m, d)
				changed = true
			}
		}
		if changed {
			if err := setJSON(f, key, m); err != nil {
				return 0, nil, err
			}
		}
	}
	return removed, nil, nil
}

// unparsedDigestsWarning is what a revoke reports when the digest form could
// not be read: the settings by name, the key by fingerprint, never a value.
func unparsedDigestsWarning(unparsed []string, fp string) string {
	return fmt.Sprintf("the digest form of the key ledger could not be parsed (%s: not valid JSON), so it was "+
		"left as it is and only the plaintext entries of %s were removed. Repair %s by hand, removing any entry "+
		"that starts with %s: the Go API does not start until the digest settings parse",
		strings.Join(unparsed, ", "), fp, strings.Join(digestLedgerKeys, " / "), fp)
}

// addDigestSecretRefs records the three digest keys on a registry row's
// secret_refs (name and file, never a value) and returns the ones it added.
func addDigestSecretRefs(t *registry.Tenant, file string) []string {
	have := map[string]bool{}
	for _, ref := range t.SecretRefs {
		have[ref.Key] = true
	}
	var added []string
	for _, k := range digestLedgerKeys {
		if !have[k] {
			t.SecretRefs = append(t.SecretRefs, registry.SecretRef{Key: k, File: file})
			added = append(added, k)
		}
	}
	return added
}

// dropSecretRefs removes the named keys from a row's secret_refs.
func dropSecretRefs(t *registry.Tenant, keys []string) {
	if len(keys) == 0 {
		return
	}
	drop := map[string]bool{}
	for _, k := range keys {
		drop[k] = true
	}
	kept := t.SecretRefs[:0:0]
	for _, ref := range t.SecretRefs {
		if !drop[ref.Key] {
			kept = append(kept, ref)
		}
	}
	t.SecretRefs = kept
}
