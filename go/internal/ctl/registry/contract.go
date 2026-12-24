package registry

// Structural validation of a registry against contracts/ctl/schemas/registry.json,
// expressed in Go.
//
// Why a hand-written mirror rather than a JSON-schema evaluation: the daemon
// validates on every Load, including the load that answers `GET /v1/fleet`, and
// it must not need a Python interpreter (or a schema file on disk) at runtime —
// the binary is static and the registry is read on hosts where contracts/ is not
// installed. The contract stays authoritative: TestValidateContractAgreesWithTheSchema
// and TestFixtureValidatesAgainstContract replay the same documents through the
// real JSON schema, so a rule that drifts from the schema is a test failure, not
// a silent divergence.
//
// Every message names the JSON pointer of the offending value and both sides of
// the comparison — a registry that fails to load is an operator's whole morning,
// and "invalid registry" is not a usable diagnostic.

import (
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"

	"github.com/ragstack/ragstack/internal/ctl/paths"
)

// Patterns, byte-identical to the schema's (RE2-compatible: the contract keeps
// them lookahead-free precisely so this mirror can exist).
var (
	reTenantName  = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	reArtifactID  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,79}$`)
	reAbsPath     = regexp.MustCompile(`^/[A-Za-z0-9._/-]*$`)
	reSHA256Hex   = regexp.MustCompile(`^[0-9a-f]{64}$`)
	reGitSHA      = regexp.MustCompile(`^[0-9a-f]{40}$`)
	reFingerprint = regexp.MustCompile(`^sha256:[0-9a-f]{16}$`)
	reDigest      = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	reLoopbackURL = regexp.MustCompile(`^http://(127\.0\.0\.1|localhost):[0-9]{4,5}$`)
	// Host and port only: no userinfo, no path, no query — a DSN cannot be
	// written into stores.postgres.url by accident.
	rePostgresURL   = regexp.MustCompile(`^postgresql://[A-Za-z0-9][A-Za-z0-9.-]*:[0-9]{1,5}$`)
	reEnvKey        = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,127}$`)
	reSecretEnvKey  = regexp.MustCompile(`^(API_KEYS|API_KEY_TENANTS|API_KEY_ROLES|NEO4J_AUTH)$|(_DSN|PASSWORD|TOKEN|_API_KEY)$`)
	reHeap          = regexp.MustCompile(`^[1-9][0-9]*[mg]$`)
	reUIBase        = regexp.MustCompile(`^/[A-Za-z0-9._/-]*/$`)
	reKeyID         = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,63}$`)
	reSASubject     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	reDriftCode     = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)
	reJobID         = regexp.MustCompile(`^[0-7][0-9A-HJKMNP-TV-Z]{25}$`)
	reAPIBind       = regexp.MustCompile(`^(127\.0\.0\.1|0\.0\.0\.0|localhost)$`)
	reUnmanagedFile = regexp.MustCompile(`^[A-Za-z0-9._][A-Za-z0-9._/-]*$`)
	// The handover nonce: 16 random bytes as hex. Narrow on purpose — it is
	// compared, printed and typed back by an operator, so a grammar that
	// admitted anything else would be a grammar in which a value from
	// somewhere else could be mistaken for one of these.
	reHandoverToken = regexp.MustCompile(`^[0-9a-f]{32}$`)
	// A quarantined data tree: an absolute path whose basename ends in the
	// marker and a stamp in the ctl's one stamp format (ops.stampFormat).
	reQuarantineDir = regexp.MustCompile(`^/[A-Za-z0-9._/-]*\.quarantined-[0-9]{8}T[0-9]{6}Z$`)
	// A server image's file name: what `apptainer/build-image.sh --kind
	// server` names it (`ragstack-server-<version>-b<N>.sif`).
	reServerImageName = regexp.MustCompile(`^ragstack-server-[A-Za-z0-9._+-]+-b[0-9]+\.sif$`)
)

// ServerImageFileName is the file a server image named name is STORED under in
// the ctl's image store: the name itself, with every `+` spelled `-plus-`.
//
// A `+sha` dev build (`ragstack-server-v1.6.6+c1e7d46-b1.sif`) is a legal
// image NAME, but `+` is outside the charset every path the ctl writes,
// binds or renders is held to (paths.SafePath: unit files, nginx config and
// shell wrappers all read them). So the store spells it out instead of
// widening that charset. The mapping is not injective — `…+x…` and `…-plus-x…`
// are both legal names — so the Go mirror refuses two records sharing a path,
// and `fleet image prepare` refuses the second name before it copies anything.
func ServerImageFileName(name string) string { return strings.ReplaceAll(name, "+", "-plus-") }

// ServerImageNamePattern is the contract's server-image file-name pattern,
// exported for the one place a name is accepted from an operator
// (`fleet image prepare`) so it refuses with the same rule Load does.
func ServerImageNamePattern() *regexp.Regexp { return reServerImageName }

// Enums, byte-identical to the schema's.
var (
	enumOwnership     = []string{"exclusive", "shared", "unknown"}
	enumStoreBind     = []string{StoreBindLoopback, StoreBindAll}
	enumPGKind        = []string{PostgresKindSQLite, PostgresKindLocal, PostgresKindExternal}
	enumPGOwnership   = []string{OwnershipExclusive, OwnershipExternal}
	enumUIMode        = []string{UIModeStatic, UIModeDev, UIModeExternal}
	enumSupervisor    = []string{"systemd", "manual", "instance"}
	enumOwner         = []string{"svcbvbrc", "wilke"}
	enumState         = []string{"provisioned", "active", "stopped", "migrating", StateHandover, StateQuarantined, StateDecommissioned}
	enumDesiredBoot   = []string{"enabled", "disabled"}
	enumEnvLayout     = []string{"legacy", "managed"}
	enumRole          = []string{"admin", "user"}
	enumSecretFile    = []string{"tenant.env", "secrets.env", "provision.env"}
	enumDriftLevel    = []string{"info", "warn", "error"}
	enumOutcome       = []string{"succeeded", "failed", "rolled_back", "interrupted", "cancelled"}
	enumBackupKind    = []string{"backup", "pre-update", "recovery"}
	enumBackupScope   = []string{"config", "state", "stores"}
	enumSAStatus      = []string{"active", "disabled"}
	enumIdentity      = []string{"bvbrc", "oidc", "none"}
	enumRouteStatus   = []string{"active", "retired"}
	enumLaunchKind    = []string{"api", "ui", "qdrant", "es"}
	enumHandoverPhase = []string{HandoverReleased, HandoverTaken}
	enumCensusStore   = []string{"qdrant", "elasticsearch", "api"}
	enumOpVerb        = []string{
		"adopt", "create", "start", "stop", "restart", "backup", "restore", "handover",
		"migrate-local", "decommission", "key-mint", "key-revoke", "admin-add", "admin-remove",
		"sa-create", "sa-disable", "sa-enable", "env-set", "env-unset", "env-normalize",
		"render-units", "update-code", "set-ui-mode", "set-bind", "set-supervisor",
	}
)

// maxContractErrors bounds the message: a registry with 200 bad rows is one
// problem, and a page of output hides the first line.
const maxContractErrors = 20

// contractCheck accumulates findings so one load reports everything wrong with
// the file, not just the first thing.
type contractCheck struct{ errs []string }

func (c *contractCheck) failf(ptr, format string, a ...any) {
	c.errs = append(c.errs, ptr+": "+fmt.Sprintf(format, a...))
}

// pattern asserts the schema pattern for a REQUIRED string.
func (c *contractCheck) pattern(ptr, v string, re *regexp.Regexp) {
	if !re.MatchString(v) {
		c.failf(ptr, "%q does not match %s", v, re)
	}
}

// nullable asserts the pattern only when the value is present ("" is the
// contract's null for NullString).
func (c *contractCheck) nullable(ptr string, v NullString, re *regexp.Regexp) {
	if v != "" {
		c.pattern(ptr, string(v), re)
	}
}

// qdrantDataDir checks the optional stores.qdrant.data_dir: the schema's
// pattern, then the coherence rules the schema cannot say. Absent is always
// fine (the default `<data_dir>/qdrant`).
func (c *contractCheck) qdrantDataDir(ptr, tenantDataDir string, q Qdrant) {
	d := q.DataDir
	if d == "" {
		return
	}
	c.pattern(ptr, d, reAbsPath)
	if q.Ownership != OwnershipExclusive {
		c.failf(ptr, "set on a %q store (only an exclusive qdrant has a data dir the ctl may place)", q.Ownership)
	}
	if path.Clean(d) != d {
		c.failf(ptr, "%q is not clean (path.Clean gives %q)", d, path.Clean(d))
		return
	}
	if d == "/" {
		c.failf(ptr, "is the filesystem root")
		return
	}
	if tenantDataDir == "" {
		return
	}
	td := path.Clean(tenantDataDir)
	if d == path.Join(td, "qdrant") {
		c.failf(ptr, "%q is the default spelling; leave data_dir absent instead", d)
		return
	}
	if d == td || PathUnder(d, td) {
		c.failf(ptr, "%q equals or contains the tenant data_dir %q", d, td)
		return
	}
	if PathUnder(path.Join(td, "qdrant"), d) {
		c.failf(ptr, "%q is under the default %s: move the store out of the default dir, or leave data_dir absent",
			d, path.Join(td, "qdrant"))
		return
	}
	// Nor may it sit in (or be) a directory the row's own layout already
	// gives another store or the tenant itself — provisioning creates those,
	// and a qdrant inside one shares its lifetime and permissions.
	// And it may not CONTAIN one either (`<dd>/elasticsearch`, `<dd>/postgres`,
	// `<dd>/ui`): a qdrant dir wrapped around another store's directory would
	// put that store inside whatever later moves, purges or re-permissions it.
	tp := paths.TenantPaths(paths.Roots{DataDir: path.Dir(td)}, "x", path.Base(td))
	// The stores' parent dirs too, so a sibling such as <dd>/elasticsearch/x
	// or <dd>/postgres/x is refused, not only the leaves provisioning makes.
	owned := append(tp.ProvisionDirsFor(paths.StorePostgresLocal), tp.LogsDir, tp.UIDist,
		path.Dir(tp.ESData), path.Dir(tp.PostgresData), path.Dir(tp.UIDist))
	for _, pd := range owned {
		if d == pd || PathUnder(pd, d) {
			c.failf(ptr, "%q is inside %s, a directory the tenant's own layout provisions", d, pd)
			return
		}
		if PathUnder(d, pd) {
			c.failf(ptr, "%q contains %s, a directory the tenant's own layout provisions", d, pd)
			return
		}
	}
}

// PathUnder reports whether child is strictly below parent (both clean,
// absolute, slash-separated).
func PathUnder(parent, child string) bool {
	if parent == "/" {
		return child != "/" && strings.HasPrefix(child, "/")
	}
	return strings.HasPrefix(child, parent+"/")
}

func (c *contractCheck) enum(ptr, v string, allowed []string) {
	for _, a := range allowed {
		if v == a {
			return
		}
	}
	c.failf(ptr, "%q is not one of [%s]", v, strings.Join(allowed, " "))
}

// minLen1 is the schema's `minLength: 1` on a required string.
func (c *contractCheck) minLen1(ptr, v string) {
	if v == "" {
		c.failf(ptr, "is required and must not be empty")
	}
}

func (c *contractCheck) port(ptr string, v int) {
	if v < 1024 || v > 65535 {
		c.failf(ptr, "%d is outside [1024, 65535]", v)
	}
}

func (c *contractCheck) nullPort(ptr string, v NullPort) {
	if v != 0 {
		c.port(ptr, int(v))
	}
}

func (c *contractCheck) nonNegative(ptr string, v int64) {
	if v < 0 {
		c.failf(ptr, "%d is negative", v)
	}
}

// publicSettings applies the PublicSettingKey guard: shell-identifier shaped
// AND not of a secret class. One forbidden name fails the whole registry —
// that is the point (a bug that wrote a secret cannot be re-read into a
// dashboard).
func (c *contractCheck) publicSettings(ptr string, m map[string]string) {
	for _, k := range sortedKeys(m) {
		if !reEnvKey.MatchString(k) {
			c.failf(ptr+"/"+k, "%q is not a shell-identifier-shaped env key (%s)", k, reEnvKey)
		}
		if reSecretEnvKey.MatchString(k) {
			c.failf(ptr+"/"+k, "%q is a SECRET-class key: the registry records secrets as secret_refs[{key,file}], never their values", k)
		}
	}
}

// postgres checks the relational-store row. The five location fields are not
// independent of `kind` — a `sqlite` row carrying a port describes a server
// that does not exist, and a `local` row WITHOUT one names no socket for
// doctor to check or for a future backup to fence — so the coherence is
// enforced here, where the row is named, rather than left to each reader.
func (c *contractCheck) postgres(ptr string, pg Postgres) {
	c.enum(ptr+"/kind", pg.Kind, enumPGKind)
	c.enum(ptr+"/ownership", pg.Ownership, enumPGOwnership)
	c.nullable(ptr+"/url", pg.URL, rePostgresURL)
	c.nullPort(ptr+"/port", pg.Port)
	c.nullable(ptr+"/sif", pg.SIF, reAbsPath)
	c.nullable(ptr+"/data_dir", pg.DataDir, reAbsPath)

	mustNull := func(field string, empty bool) {
		if !empty {
			c.failf(ptr+"/"+field, "kind %q has no server, so it must be null", pg.Kind)
		}
	}
	switch pg.Kind {
	case PostgresKindSQLite:
		if pg.Ownership != OwnershipExclusive {
			c.failf(ptr+"/ownership", "kind %q keeps its files under <data_dir>/state and is always %q, got %q", pg.Kind, OwnershipExclusive, pg.Ownership)
		}
		mustNull("url", pg.URL == "")
		mustNull("port", pg.Port == 0)
		mustNull("instance", pg.Instance == "")
		mustNull("sif", pg.SIF == "")
		mustNull("data_dir", pg.DataDir == "")
	case PostgresKindLocal:
		if pg.Ownership != OwnershipExclusive {
			c.failf(ptr+"/ownership", "kind %q runs a dedicated instance and is always %q, got %q", pg.Kind, OwnershipExclusive, pg.Ownership)
		}
		if pg.Port == 0 {
			c.failf(ptr+"/port", "kind %q binds the block's +5 port; it cannot be null", pg.Kind)
		}
		if pg.Instance == "" {
			c.failf(ptr+"/instance", "kind %q is the apptainer instance postgres-<name>; it cannot be null", pg.Kind)
		}
	case PostgresKindExternal:
		if pg.Ownership != OwnershipExternal {
			c.failf(ptr+"/ownership", "kind %q is a database in someone else's server and is always %q, got %q", pg.Kind, OwnershipExternal, pg.Ownership)
		}
		if pg.URL == "" {
			c.failf(ptr+"/url", "kind %q records the server it talks to; url cannot be null", pg.Kind)
		}
		mustNull("instance", pg.Instance == "")
		mustNull("sif", pg.SIF == "")
		mustNull("data_dir", pg.DataDir == "")
	}
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// ValidateContract checks f against contracts/ctl/schemas/registry.json —
// every required field present and shaped, every enum a member, every name and
// fingerprint matching its pattern, and no secret-class key under `settings` or
// `extra_env`. It is the structural half of loading; Fleet.Validate holds the
// cross-field invariants (port arithmetic, unique indexes) the schema cannot
// express.
//
// It reports up to maxContractErrors findings in one error, each prefixed with
// the JSON pointer of the offending value.
func (f *Fleet) ValidateContract() error {
	c := &contractCheck{}

	if f.SchemaVersion != SchemaVersion {
		c.failf("/schema_version", "%d != %d", f.SchemaVersion, SchemaVersion)
	}
	c.nonNegative("/generation", f.Generation)
	c.minLen1("/updated_by", f.UpdatedBy)
	c.pattern("/rag_root", f.RagRoot, reAbsPath)
	c.port("/port_base", f.PortBase)
	if f.PortStride < 1 || f.PortStride > 1000 {
		c.failf("/port_stride", "%d is outside [1, 1000]", f.PortStride)
	}

	seen := map[string]bool{}
	for i, name := range f.DisplayOrder {
		ptr := fmt.Sprintf("/display_order/%d", i)
		c.pattern(ptr, name, reTenantName)
		if seen[name] {
			c.failf(ptr, "%q appears twice (display_order is uniqueItems)", name)
		}
		seen[name] = true
	}
	for i, r := range f.LegacyRoutes {
		ptr := fmt.Sprintf("/legacy_routes/%d", i)
		c.pattern(ptr+"/name", r.Name, reTenantName)
		c.port(ptr+"/api", r.API)
		c.port(ptr+"/ui", r.UI)
		c.enum(ptr+"/status", r.Status, enumRouteStatus)
	}

	c.port("/ctl/port", f.Ctl.Port)
	c.pattern("/ctl/ui_dist", f.Ctl.UIDist, reAbsPath)

	c.image("/images/qdrant", f.Images.Qdrant)
	c.image("/images/elasticsearch", f.Images.Elasticsearch)

	for _, id := range sortedArtifactKeys(f.Artifacts) {
		ptr := "/artifacts/" + id
		c.pattern(ptr, id, reArtifactID)
		a := f.Artifacts[id]
		if a == nil {
			c.failf(ptr, "is null")
			continue
		}
		c.pattern(ptr+"/sha", a.SHA, reGitSHA)
		c.minLen1(ptr+"/tag", a.Tag)
		c.pattern(ptr+"/worktree", a.Worktree, reAbsPath)
		c.pattern(ptr+"/ui_dist", a.UIDist, reAbsPath)
		c.pattern(ptr+"/python_env", a.PythonEnv, reAbsPath)
		c.minLen1(ptr+"/prepared_by", a.PreparedBy)
	}

	imagePaths := map[string]string{}
	for _, name := range sortedServerImageKeys(f.ServerImages) {
		ptr := "/server_images/" + name
		c.pattern(ptr, name, reServerImageName)
		im := f.ServerImages[name]
		if im == nil {
			c.failf(ptr, "is null")
			continue
		}
		c.serverImageFields(ptr, name, im.Version, im.Commit, im.Build, im.SHA256, im.Path)
		if other, dup := imagePaths[im.Path]; dup {
			c.failf(ptr+"/path", "%q is already the file of server image %q; two names never share one stored file", im.Path, other)
		}
		imagePaths[im.Path] = name
		c.minLen1(ptr+"/prepared_at", im.PreparedAt)
		c.minLen1(ptr+"/prepared_by", im.PreparedBy)
	}

	for _, name := range sortedTenantKeys(f.Tenants) {
		c.tenant("/tenants/"+name, name, f.Tenants[name])
	}

	for i, tb := range f.Tombstones {
		ptr := fmt.Sprintf("/tombstones/%d", i)
		c.pattern(ptr+"/manifest_name", tb.ManifestName, reTenantName)
		c.nonNegative(ptr+"/index", int64(tb.Index))
		c.port(ptr+"/base", tb.Base)
	}

	if len(c.errs) == 0 {
		return nil
	}
	shown := c.errs
	suffix := ""
	if len(shown) > maxContractErrors {
		shown, suffix = shown[:maxContractErrors], fmt.Sprintf(" (+%d more)", len(c.errs)-maxContractErrors)
	}
	return fmt.Errorf("does not match contracts/ctl/schemas/registry.json: %s%s",
		strings.Join(shown, "; "), suffix)
}

func (c *contractCheck) image(ptr string, im Image) {
	c.pattern(ptr+"/sif", im.SIF, reAbsPath)
	c.minLen1(ptr+"/version", im.Version)
	c.pattern(ptr+"/digest", im.Digest, reDigest)
}

func (c *contractCheck) tenant(ptr, key string, t *Tenant) {
	if t == nil {
		c.failf(ptr, "is null")
		return
	}
	c.pattern(ptr, key, reTenantName)
	c.pattern(ptr+"/name", t.Name, reTenantName)
	c.pattern(ptr+"/manifest_name", t.ManifestName, reTenantName)
	c.pattern(ptr+"/data_dir", t.DataDir, reAbsPath)
	c.pattern(ptr+"/worktree", t.Worktree, reAbsPath)
	c.pattern(ptr+"/python_env", t.PythonEnv, reAbsPath)
	c.nullable(ptr+"/artifact_id", t.ArtifactID, reArtifactID)
	c.code(ptr+"/code", t.Code)
	if si := t.ServerImage; si != nil {
		sp := ptr + "/server_image"
		c.pattern(sp+"/name", si.Name, reServerImageName)
		c.serverImageFields(sp, si.Name, si.Version, si.Commit, si.Build, si.SHA256, si.Path)
	}

	c.nonNegative(ptr+"/ports/index", int64(t.Ports.Index))
	for label, p := range map[string]int{
		"base": t.Ports.Base, "api": t.Ports.API, "qdrant_http": t.Ports.QdrantHTTP,
		"qdrant_grpc": t.Ports.QdrantGRPC, "es_http": t.Ports.ESHTTP,
		"es_transport": t.Ports.ESTransport, "pg": t.Ports.PG,
	} {
		c.port(ptr+"/ports/"+label, p)
	}

	c.pattern(ptr+"/api/bind", t.API.Bind, reAPIBind)
	c.pattern(ptr+"/api/pidfile", t.API.PidFile, reAbsPath)
	c.pattern(ptr+"/api/log", t.API.Log, reAbsPath)

	q := t.Stores.Qdrant
	c.enum(ptr+"/stores/qdrant/ownership", q.Ownership, enumOwnership)
	c.pattern(ptr+"/stores/qdrant/url", q.URL, reLoopbackURL)
	c.nullable(ptr+"/stores/qdrant/sif", q.SIF, reAbsPath)
	c.publicSettings(ptr+"/stores/qdrant/extra_env", q.ExtraEnv)
	c.qdrantDataDir(ptr+"/stores/qdrant/data_dir", t.DataDir, q)

	e := t.Stores.Elasticsearch
	c.enum(ptr+"/stores/elasticsearch/ownership", e.Ownership, enumOwnership)
	c.pattern(ptr+"/stores/elasticsearch/url", e.URL, reLoopbackURL)
	c.nullable(ptr+"/stores/elasticsearch/sif", e.SIF, reAbsPath)
	c.nullable(ptr+"/stores/elasticsearch/heap", e.Heap, reHeap)
	c.nullable(ptr+"/stores/elasticsearch/provision_heap", e.ProvisionHeap, reHeap)
	c.publicSettings(ptr+"/stores/elasticsearch/extra_env", e.ExtraEnv)

	if t.Stores.Neo4j.Ownership != OwnershipExternal {
		c.failf(ptr+"/stores/neo4j/ownership", "%q != %q (neo4j is never ctl-managed in v1)",
			t.Stores.Neo4j.Ownership, OwnershipExternal)
	}

	c.postgres(ptr+"/stores/postgres", t.Stores.Postgres)
	// stores.bind is optional: absent is the loopback default.
	if t.Stores.Bind != "" {
		c.enum(ptr+"/stores/bind", t.Stores.Bind, enumStoreBind)
	}

	c.enum(ptr+"/ui/mode", t.UI.Mode, enumUIMode)
	c.nullPort(ptr+"/ui/port", t.UI.Port)
	c.pattern(ptr+"/ui/base", t.UI.Base, reUIBase)
	// mode and port are not independent fields, and checking them one at a
	// time let the contradiction through: a `static` row carrying a port
	// describes a Vite dev server the renderer never emits a map row for
	// (nginx serves that tenant from <data_dir>/ui/dist instead), and a `dev`
	// row WITHOUT one is a gateway file render.NginxTenants refuses for the
	// whole fleet, not just this tenant. Both are refusals here, where the
	// row is named.
	switch t.UI.Mode {
	case UIModeStatic:
		if t.UI.Port != 0 {
			c.failf(ptr+"/ui/port", "ui mode %q is served by nginx from <data_dir>/ui/dist and must have a null port, got %d", UIModeStatic, int(t.UI.Port))
		}
	case UIModeDev:
		if t.UI.Port == 0 {
			c.failf(ptr+"/ui/port", "ui mode %q is a Vite dev server the ctl renders a unit for; it needs a port, got null", UIModeDev)
		}
	}

	c.enum(ptr+"/supervisor", t.Supervisor, enumSupervisor)
	c.enum(ptr+"/owner", t.Owner, enumOwner)
	c.enum(ptr+"/state", t.State, enumState)
	c.enum(ptr+"/desired_boot", t.DesiredBoot, enumDesiredBoot)
	c.enum(ptr+"/env_layout", t.EnvLayout, enumEnvLayout)

	c.publicSettings(ptr+"/settings", t.Settings)
	for i, s := range t.SecretRefs {
		sp := fmt.Sprintf("%s/secret_refs/%d", ptr, i)
		c.pattern(sp+"/key", s.Key, reEnvKey)
		c.enum(sp+"/file", s.File, enumSecretFile)
	}
	c.pattern(ptr+"/env_file_sha256", t.EnvFileSHA256, reSHA256Hex)
	c.nullable(ptr+"/secrets_file_sha256", t.SecretsFileSHA256, reSHA256Hex)

	c.enum(ptr+"/identity/provider", t.Identity.Provider, enumIdentity)
	c.nonNegative(ptr+"/identity/admin_subjects_count", int64(t.Identity.AdminSubjectsCount))

	// At most ONE effective row per ledger id. The id is what `key revoke`
	// withdraws by, so two effective rows sharing one make "the key called
	// ops" an ambiguous thing — and the op that resolved it two different ways
	// (the last row for the fingerprint, the first for the role) could be
	// walked past its own last-admin guard. Revoked rows may repeat an id
	// freely: mint → revoke → mint is the ordinary rotation, and the history
	// is the point of keeping them.
	effectiveIDs := map[string]int{}
	for i, k := range t.Keys {
		if k.RevokedAt != "" {
			continue
		}
		if prev, dup := effectiveIDs[k.ID]; dup {
			c.failf(fmt.Sprintf("%s/keys/%d/id", ptr, i),
				"%q is already the id of the effective key at keys/%d; a ledger id names at most one key that has "+
					"not been revoked", k.ID, prev)
			continue
		}
		effectiveIDs[k.ID] = i
	}
	for i, k := range t.Keys {
		kp := fmt.Sprintf("%s/keys/%d", ptr, i)
		c.pattern(kp+"/id", k.ID, reKeyID)
		c.minLen1(kp+"/label", k.Label)
		if len(k.Label) > 64 {
			c.failf(kp+"/label", "%d characters > 64", len(k.Label))
		}
		c.enum(kp+"/role", k.Role, enumRole)
		c.minLen1(kp+"/tenant_string", k.TenantString)
		c.pattern(kp+"/fingerprint", k.Fingerprint, reFingerprint)
		c.minLen1(kp+"/created_by", k.CreatedBy)
	}
	for i, sa := range t.ServiceAccounts {
		sp := fmt.Sprintf("%s/service_accounts/%d", ptr, i)
		c.pattern(sp+"/subject", sa.Subject, reSASubject)
		c.enum(sp+"/role", sa.Role, enumRole)
		c.enum(sp+"/status", sa.Status, enumSAStatus)
	}
	for i, x := range t.ExternalRefs {
		xp := fmt.Sprintf("%s/external_refs/%d", ptr, i)
		c.pattern(xp+"/key", x.Key, reEnvKey)
		c.pattern(xp+"/path", x.Path, reAbsPath)
	}
	for i, u := range t.UnmanagedFiles {
		c.pattern(fmt.Sprintf("%s/unmanaged_files/%d", ptr, i), u, reUnmanagedFile)
	}
	for i, d := range t.Drift {
		dp := fmt.Sprintf("%s/drift/%d", ptr, i)
		c.pattern(dp+"/code", d.Code, reDriftCode)
		c.enum(dp+"/level", d.Level, enumDriftLevel)
	}

	if rg := t.ReleaseGeneration; rg != nil {
		c.pattern(ptr+"/release_generation/artifact_id", rg.ArtifactID, reArtifactID)
		c.nonNegative(ptr+"/release_generation/config_generation", rg.ConfigGeneration)
	}
	if rd := t.RollbackDescriptor; rd != nil {
		rp := ptr + "/rollback_descriptor"
		c.enum(rp+"/owner", rd.Owner, enumOwner)
		c.pattern(rp+"/paths/data_dir", rd.Paths.DataDir, reAbsPath)
		c.pattern(rp+"/paths/worktree", rd.Paths.Worktree, reAbsPath)
		c.pattern(rp+"/paths/python_env", rd.Paths.PythonEnv, reAbsPath)
		c.nullable(rp+"/paths/up_sh", rd.Paths.UpSh, reAbsPath)
		c.code(rp+"/code", rd.Code)
		c.pattern(rp+"/env_file_sha256", rd.EnvFileSHA256, reSHA256Hex)
		if im := rd.Images.Qdrant; im != nil {
			c.image(rp+"/images/qdrant", *im)
		}
		if im := rd.Images.Elasticsearch; im != nil {
			c.image(rp+"/images/elasticsearch", *im)
		}
		for i, la := range rd.LaunchArgs {
			lp := fmt.Sprintf("%s/launch_args/%d", rp, i)
			c.enum(lp+"/kind", la.Kind, enumLaunchKind)
			c.pattern(lp+"/cwd", la.Cwd, reAbsPath)
		}
		c.nonNegative(rp+"/gateway_generation", rd.GatewayGeneration)
	}
	if h := t.Handover; h != nil {
		hp := ptr + "/handover"
		c.enum(hp+"/phase", h.Phase, enumHandoverPhase)
		c.pattern(hp+"/token", h.Token, reHandoverToken)
		c.minLen1(hp+"/started_at", h.StartedAt)
		c.minLen1(hp+"/released_by", h.ReleasedBy)
		for i, e := range h.Census {
			cp := fmt.Sprintf("%s/census/%d", hp, i)
			c.enum(cp+"/store", e.Store, enumCensusStore)
			c.minLen1(cp+"/name", e.Name)
			// -1 is the contract's "could not be counted"; below that is a
			// number no store ever held.
			if e.Count < -1 {
				c.failf(cp+"/count", "%d is below the minimum -1", e.Count)
			}
		}
		// A `handover` block whose `state` does not say so is the
		// disagreement this check exists for: every reader of the registry
		// decides from `state`, and a tenant mid-move that still reads
		// `active` is one the gateway probe, the reboot scripts and the
		// operator all read as healthy.
		if h.Phase == HandoverReleased && t.State != StateHandover {
			c.failf(ptr+"/state", "handover.phase is %q but state is %q; a released tenant is %q until it is taken",
				h.Phase, t.State, StateHandover)
		}
	}
	if q := t.Quarantine; q != nil {
		c.quarantine(ptr, t, q)
	}
	for _, verb := range sortedOpKeys(t.LastOps) {
		op := t.LastOps[verb]
		lp := ptr + "/last_ops/" + verb
		c.enum(lp, verb, enumOpVerb)
		c.pattern(lp+"/job_id", op.JobID, reJobID)
		c.enum(lp+"/outcome", op.Outcome, enumOutcome)
	}
	if b := t.LastBackup; b != nil {
		bp := ptr + "/last_backup"
		c.pattern(bp+"/bundle", b.Bundle, reAbsPath)
		c.enum(bp+"/kind", b.Kind, enumBackupKind)
		// An ABSENT scope is legal and means the full bundle: the field arrived
		// after records without it had been written, and Load backfills them
		// (registry.backfillBackupScope). What is checked is the content of a
		// scope that IS there.
		seen := map[string]bool{}
		for i, leg := range b.Scope {
			c.enum(fmt.Sprintf("%s/scope/%d", bp, i), leg, enumBackupScope)
			if seen[leg] {
				c.failf(fmt.Sprintf("%s/scope/%d", bp, i), "%q appears twice; the legs are unique", leg)
			}
			seen[leg] = true
		}
	}
}

// quarantine checks the decommission's record. The schema states the shape
// and the state rule (registry.json's `if quarantine then state ==
// quarantined`); the Go mirror adds what JSON Schema cannot say: the tree is
// THIS row's data_dir renamed in place — beside it, with the marker — and not
// some other directory a hand-edited row could point a later purge at.
func (c *contractCheck) quarantine(ptr string, t *Tenant, q *Quarantine) {
	qp := ptr + "/quarantine"
	if t.State != StateQuarantined {
		c.failf(qp, "is present but state is %q; only a %q row records a quarantine", t.State, StateQuarantined)
	}
	c.pattern(qp+"/dir", q.Dir, reQuarantineDir)
	if clean := path.Clean(q.Dir); clean != q.Dir {
		c.failf(qp+"/dir", "%q is not a clean path (it cleans to %q)", q.Dir, clean)
	} else if !strings.HasPrefix(q.Dir, t.DataDir+QuarantineMarker) {
		c.failf(qp+"/dir", "%q is not this row's data_dir renamed aside: it must be %s%s<stamp>",
			q.Dir, t.DataDir, QuarantineMarker)
	}
	c.minLen1(qp+"/at", q.At)
	c.pattern(qp+"/job_id", q.JobID, reJobID)
	c.nullable(qp+"/bundle", q.Bundle, reAbsPath)
}

func (c *contractCheck) code(ptr string, code Code) {
	c.minLen1(ptr+"/tag", code.Tag)
	c.nullable(ptr+"/sha", code.SHA, reGitSHA)
	c.nullable(ptr+"/previous_artifact_id", code.PreviousArtifactID, reArtifactID)
	if code.PreviousImage != "" {
		c.pattern(ptr+"/previous_image", code.PreviousImage, reServerImageName)
	}
}

// serverImageFields checks the members a fleet image record and a tenant's
// server_image share. Two rules are the Go mirror's alone (JSON Schema cannot
// relate one member to another): the file name's `-b<N>` IS the build number,
// and the path's basename IS the name (as ServerImageFileName stores it) — so
// a hand-edited row cannot name one image and point the instance at another
// file.
func (c *contractCheck) serverImageFields(ptr, name, version, commit string, build int, sha, p string) {
	c.minLen1(ptr+"/version", version)
	c.pattern(ptr+"/commit", commit, reGitSHA)
	if build < 1 {
		c.failf(ptr+"/build", "%d is below the minimum 1", build)
	}
	c.pattern(ptr+"/sha256", sha, reSHA256Hex)
	c.pattern(ptr+"/path", p, reAbsPath)
	if reServerImageName.MatchString(name) && build >= 1 && !strings.HasSuffix(name, fmt.Sprintf("-b%d.sif", build)) {
		c.failf(ptr+"/build", "%d is not the build %q names (its -b<N> suffix)", build, name)
	}
	if reAbsPath.MatchString(p) {
		if clean := path.Clean(p); clean != p {
			c.failf(ptr+"/path", "%q is not a clean path (it cleans to %q)", p, clean)
		} else if want := ServerImageFileName(name); path.Base(p) != want {
			c.failf(ptr+"/path", "%q is not the file %q names (its basename must be %q)", p, name, want)
		}
	}
}

// Owners returns the contract's `owner` enum. It is exported because adopt
// has to ask the question BEFORE it builds a row: the owner it records is the
// account it observed on the API port, and an account outside this enum
// produces a registry that Save now refuses and Load could never read back.
// Asking here turns that into a finding naming the account, instead of a
// contract error naming a JSON pointer.
func Owners() []string { return append([]string(nil), enumOwner...) }

// KnownOwner reports whether owner is in the contract's enum.
func KnownOwner(owner string) bool {
	for _, o := range enumOwner {
		if o == owner {
			return true
		}
	}
	return false
}

func sortedTenantKeys(m map[string]*Tenant) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedArtifactKeys(m map[string]*Artifact) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedServerImageKeys(m map[string]*ServerImageRecord) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func sortedOpKeys(m map[string]OpRecord) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
