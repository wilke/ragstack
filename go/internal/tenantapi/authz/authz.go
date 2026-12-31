package authz

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"

	"github.com/ragstack/ragstack/internal/settings"
	"github.com/ragstack/ragstack/internal/tenantapi/aclstore"
	"github.com/ragstack/ragstack/internal/tenantapi/registry"
)

// Action is what the caller wants to do (authz.py:45).
type Action string

const (
	Read  Action = "read"
	Write Action = "write"
	Owner Action = "owner"
)

func validAction(a Action) bool { return a == Read || a == Write || a == Owner }

// Via is AccessDecision.via (authz.py:46) for the read action; ViaNone is
// Python's None (denied).
type Via string

const (
	ViaNone   Via = ""
	ViaOwner  Via = "owner"
	ViaGrant  Via = "grant"
	ViaPublic Via = "public"
	ViaAdmin  Via = "admin-bypass"
)

// Access is the level a Decision confers, from the ACL rows alone.
//
// Python's level semantics (authz.py:14-27, 99-131): admin and owner may do
// everything; ANY other active grant, whatever its permission, confers read
// and nothing more ("write shares are deferred"). So AccessSharedWrite
// records that the first direct grant says "write", and it still allows
// only read.
type Access int

const (
	AccessNone Access = iota
	AccessPublic
	AccessSharedRead
	AccessSharedWrite
	AccessOwner
	AccessAdmin
)

func (a Access) String() string {
	switch a {
	case AccessPublic:
		return "public"
	case AccessSharedRead:
		return "shared-read"
	case AccessSharedWrite:
		return "shared-write"
	case AccessOwner:
		return "owner"
	case AccessAdmin:
		return "admin"
	}
	return "none"
}

// ACL is the part of aclstore.Reader authorization reads. Every non-nil
// error means "could not answer" and becomes a 503.
//
// Ownership is read as the owner ROW, with its grantee type: only a row
// granted to a user confers ownership (see decide).
type ACL interface {
	OwnerRowOf(ctx context.Context, collectionID string) (row aclstore.OwnerRow, found bool, err error)
	OwnerRowsOf(ctx context.Context, collectionIDs []string) (map[string]aclstore.OwnerRow, error)
	// GrantsForSubject expands the subject's real groups and the built-in
	// public group (group_store.py:764); this package does no expansion of
	// its own.
	GrantsForSubject(ctx context.Context, subject string) ([]aclstore.Share, error)
}

// Registry is the part of *registry.Store authorization reads. A non-nil
// error (registry.ErrStale) becomes a 503, never a 404.
type Registry interface {
	Snapshot() (*registry.Snapshot, error)
	Lookup(ctx context.Context, id string) (*registry.Entry, bool, error)
}

// AuthMode says whether the deployment authenticates callers. It has no
// usable zero value: a Config that does not say is refused by New, so a
// Config built by hand with the field forgotten can never open read and
// write.
type AuthMode int

const (
	// AuthUnset is the zero value: nobody said. New refuses it.
	AuthUnset AuthMode = iota
	// AuthEnforced: API keys are set or an identity provider is on
	// (access.auth_configured, access.py:67-72). Every action is decided by
	// the ACL rows.
	AuthEnforced
	// AuthOpen: keyless and no identity provider (dev/test, which
	// REQUIRE_DURABLE_BACKENDS forbids). Read and write are open on every
	// registered collection inside the allowlist, the owner action is still
	// decided by the ACL rows, and scopes are never widened.
	AuthOpen
)

func (m AuthMode) String() string {
	switch m {
	case AuthEnforced:
		return "enforced"
	case AuthOpen:
		return "open"
	}
	return "unset"
}

// Config is the tenant-level configuration of authorization. The zero
// Config is not usable: Auth must be set (ConfigFromSettings sets it).
type Config struct {
	// Auth is required: AuthEnforced or AuthOpen.
	Auth AuthMode
	// TenantCollections is TENANT_COLLECTIONS: tenant -> the collection ids
	// it is confined to. A tenant that is not a key is unrestricted.
	TenantCollections map[string][]string
	// DefaultCollectionID is DEFAULT_COLLECTION_ID: the pointer target. ""
	// means the settings-derived collection (or the row that claims it).
	DefaultCollectionID string
	// Derived is the settings-derived legacy shared surface; nil when this
	// deployment serves stored rows only.
	Derived *Derived
	Logger  *slog.Logger
}

// ConfigFromSettings fills what the settings decide, and is the one place
// that derives Auth: AuthEnforced when API keys are set or an identity
// provider is on (access.auth_configured), else AuthOpen. Derived is left
// nil: its names come from registry.DerivedCollectionName /
// DerivedTextIndex, which the caller (app wiring) computes.
func ConfigFromSettings(st *settings.Settings) Config {
	idp := strings.ToLower(strings.TrimSpace(st.IdentityProvider))
	auth := AuthOpen
	if st.APIKeysConfigured() || (idp != "" && idp != "none") {
		auth = AuthEnforced
	}
	return Config{
		Auth:                auth,
		TenantCollections:   st.TenantCollections,
		DefaultCollectionID: st.DefaultCollectionID,
	}
}

// Authorizer makes decisions. It holds no decision and no ACL answer between
// calls.
type Authorizer struct {
	cfg Config
	acl ACL
	reg Registry
	log *slog.Logger
	// built is the serving view of the snapshot it was built from. The
	// registry publishes a new *Snapshot exactly when its content changed
	// (registry.Snapshot), so the pointer is the cache key: the view can
	// never outlive the registry content it describes, and it is never
	// older than the registry read the same request just made.
	built atomic.Pointer[builtView]
}

type builtView struct {
	snap *registry.Snapshot
	v    *view
	err  error
}

// New builds an Authorizer. It refuses:
//
//   - a Config whose Auth is not AuthEnforced or AuthOpen (the zero Config);
//   - DEFAULT_COLLECTION_ID="default": the pointer cannot name itself
//     (deps.py:1360-1370);
//   - a DEFAULT_COLLECTION_ID that names no collection of the registry as it
//     is now (deps.py:1371-1377). When the registry cannot be read at
//     construction this check is not possible here; every request then makes
//     it (see Visible).
func New(cfg Config, acl ACL, reg Registry) (*Authorizer, error) {
	if acl == nil || reg == nil {
		return nil, errors.New("authz: an ACL store and a registry are required")
	}
	if cfg.Auth != AuthEnforced && cfg.Auth != AuthOpen {
		return nil, fmt.Errorf("authz: Config.Auth is %s (%d): say AuthEnforced or AuthOpen, "+
			"or build the Config with ConfigFromSettings", cfg.Auth, int(cfg.Auth))
	}
	if strings.TrimSpace(cfg.DefaultCollectionID) == registry.ReservedID {
		return nil, errors.New(`authz: DEFAULT_COLLECTION_ID="default" is the pointer name, not a ` +
			"collection; leave it unset or name a real collection id")
	}
	if cfg.Derived != nil && strings.TrimSpace(cfg.Derived.Collection) == "" {
		return nil, errors.New("authz: the settings-derived collection has no name")
	}
	log := cfg.Logger
	if log == nil {
		log = slog.Default()
	}
	a := &Authorizer{cfg: cfg, acl: acl, reg: reg, log: log}
	if v, err := a.view(); err == nil && v.defaultMissing {
		return nil, v.defaultErr()
	}
	return a, nil
}

// Decision is the outcome for one principal and one collection id. The zero
// value allows nothing and Enforce refuses it.
type Decision struct {
	made    bool
	id      string // the id asked about
	subject string
	open    bool // auth unconfigured
	present bool // registered AND inside the caller's allowlist
	col     Collection
	via     Via
	reason  string
	access  Access
	owner   string // the USER the collection belongs to
	ownerOK bool
	widen   bool
}

// ID is the collection id the decision is about.
func (d Decision) ID() string { return d.id }

// Subject is the principal's ACL subject (and data tenant) the decision was
// made for; "" for the zero Decision.
func (d Decision) Subject() string { return d.subject }

// Allows reports whether the decision permits action:
//
//	read   any of owner, admin, grant, public           (authz.py:99-124)
//	write  owner or admin only                          (authz.py:126-131)
//	owner  owner or admin only
//
// and, with auth unconfigured, read and write on every present collection
// (access.py:138-140); the owner action is never opened (access.py:125-126).
func (d Decision) Allows(action Action) bool {
	if !d.made || !d.present {
		return false
	}
	switch action {
	case Read:
		return d.open || d.via != ViaNone
	case Write:
		return d.open || d.via == ViaOwner || d.via == ViaAdmin
	case Owner:
		return d.via == ViaOwner || d.via == ViaAdmin
	}
	return false
}

// Via is Python's AccessDecision.via for the read action, from the ACL rows
// (ViaNone when they grant nothing, also with auth unconfigured).
func (d Decision) Via() Via { return d.via }

// Reason is Python's AccessDecision.reason for the read action.
func (d Decision) Reason() string {
	if !d.made {
		return "no decision"
	}
	return d.reason
}

// Access is the level the ACL rows confer.
func (d Decision) Access() Access { return d.access }

// Open reports that the decision allows read because auth is unconfigured.
func (d Decision) Open() bool { return d.made && d.present && d.open }

// Collection is the registry entry, only when the decision allows read.
func (d Decision) Collection() (Collection, bool) {
	if !d.Allows(Read) {
		return Collection{}, false
	}
	return d.col, true
}

// Owner is the user the collection's active owner row names, only when the
// decision allows read. An owner row granted to anything but a user names
// no owner. package tenancy reads it for the shared scope.
func (d Decision) Owner() (string, bool) {
	if !d.Allows(Read) || !d.ownerOK {
		return "", false
	}
	return d.owner, true
}

// WideningEligible is scope._widening_eligible (scope.py:22-37): the entry
// is neither the legacy shared surface nor co-resident with another entry.
// False unless the decision allows read.
func (d Decision) WideningEligible() bool { return d.Allows(Read) && d.widen }

// decide is the one place a Decision is made, and the one place ownership
// is decided, for every entry point (single, batch, listing, default
// collection, admin, and through Decision.Owner the scope): the collection
// belongs to the subject of its active owner row when, and only when, that
// row is granted to a USER (grantee_type "user", compared exactly). An
// owner row granted to a group or to any other type confers nothing by
// itself and names no owner: it does not make a same-named user the owner
// and it never widens a scope. (It still reaches a real member of that
// group as an ordinary grant through GrantsForSubject: read only.)
func (a *Authorizer) decide(w who, v *view, id string, row aclstore.OwnerRow, found bool, grants []aclstore.Share) Decision {
	owner, ownerOK := "", false
	if found && row.IsUser() {
		owner, ownerOK = row.GranteeID, true
	}
	d := Decision{made: true, id: id, subject: w.subject, open: a.cfg.Auth == AuthOpen,
		reason: "no owner row and no active read grant"}
	col, ok := v.get(id)
	if !ok {
		return d
	}
	// access.check_collection_set (api/access.py) / visible_entries
	// (default_collection.py:119-122).
	if set, confined := permitted(a.cfg.TenantCollections, w.subject, v); confined && !set[id] {
		return d
	}
	d.present, d.col = true, col
	d.owner, d.ownerOK = owner, ownerOK
	d.widen = !col.SharedSurface && !v.coResident(col)
	switch {
	case w.admin(): // authz.py:77-88
		d.via, d.access, d.reason = ViaAdmin, AccessAdmin, "admin role bypasses ownership"
	case ownerOK && owner == w.subject: // authz.py:96-97
		d.via, d.access, d.reason = ViaOwner, AccessOwner, "collection owner"
	default: // authz.py:106-124
		var direct *aclstore.Share
		public := false
		for i := range grants {
			g := &grants[i]
			if g.CollectionID != id || !g.Active() {
				continue
			}
			if g.GranteeType == aclstore.GranteeGroup && g.GranteeID == aclstore.PublicGroup {
				public = true
			} else if direct == nil {
				direct = g
			}
		}
		switch {
		case direct != nil:
			d.via, d.reason = ViaGrant, "active "+pyRepr(direct.Permission)+" grant"
			d.access = AccessSharedRead
			if direct.Permission == aclstore.PermWrite {
				d.access = AccessSharedWrite
			}
		case public:
			d.via, d.access, d.reason = ViaPublic, AccessPublic, "collection is shared to 'public'"
		}
	}
	return d
}

func (a *Authorizer) view() (*view, error) {
	snap, err := a.reg.Snapshot()
	if err != nil {
		return nil, errRegistry(err)
	}
	if snap == nil {
		return nil, errRegistry(errors.New("no registry snapshot"))
	}
	b := a.built.Load()
	if b == nil || b.snap != snap {
		b = &builtView{snap: snap}
		b.v, b.err = buildView(snap.Entries(), a.cfg.Derived, a.cfg.DefaultCollectionID)
		a.built.Store(b)
	}
	if b.err != nil {
		return nil, errRegistry(b.err)
	}
	return b.v, nil
}

// viewFor is view for a decision about ids. Snapshot is current as of the
// call (the registry checks its change token on every call), except inside
// the staleness bound after a failed refresh: there the last good snapshot
// is served, and an id it lacks is not known to be absent. So for an id the
// view lacks, the registry is asked (Lookup): it answers "stale" (503)
// instead of "not found" when it could not confirm the registry current
// (plan 4.3.12). One Lookup settles it for every id: the confirmation is of
// the whole registry.
func (a *Authorizer) viewFor(ctx context.Context, ids ...string) (*view, error) {
	v, err := a.view()
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		if _, ok := v.idx[id]; ok || id == registry.ReservedID {
			continue
		}
		if _, _, err := a.reg.Lookup(ctx, id); err != nil {
			return nil, errRegistry(err)
		}
		return a.view()
	}
	return v, nil
}

// ResolveAccess decides what p may do with collectionID. The id is taken
// literally: the pointer name "default" is not a collection and yields a
// decision that allows nothing (use ResolveRead for an omitted collection).
//
// Reads, in this order and regardless of the outcome: the registry, then
// OwnerRowOf, then (non-admin) GrantsForSubject. A missing id, an id outside
// the allowlist and an unreadable one cost the same ACL reads.
func (a *Authorizer) ResolveAccess(ctx context.Context, p Principal, collectionID string) (Decision, error) {
	w, err := identify(p)
	if err != nil {
		return Decision{}, err
	}
	v, err := a.viewFor(ctx, collectionID)
	if err != nil {
		return Decision{}, err
	}
	owner, found, err := a.acl.OwnerRowOf(ctx, collectionID)
	if err != nil {
		return Decision{}, errUnavailable(err)
	}
	var grants []aclstore.Share
	if w.admin() {
		// ADR-0003 decision 5: the bypass is logged every time (authz.py:83).
		a.log.Info("authz admin-bypass", "subject", w.subject, "kind", w.kind, "collection", collectionID)
	} else {
		if grants, err = a.acl.GrantsForSubject(ctx, w.subject); err != nil {
			return Decision{}, errUnavailable(err)
		}
	}
	return a.decide(w, v, collectionID, owner, found, grants), nil
}

func dedupe(ids []string) []string {
	seen := make(map[string]bool, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// many decides ids with one OwnerRowsOf and (non-admin) one GrantsForSubject.
func (a *Authorizer) many(ctx context.Context, w who, v *view, ids []string) (map[string]Decision, error) {
	ids = dedupe(ids)
	owners, err := a.acl.OwnerRowsOf(ctx, ids)
	if err != nil {
		return nil, errUnavailable(err)
	}
	var grants []aclstore.Share
	if w.admin() {
		// One summary line per call (authz.py:155-158).
		a.log.Info("authz admin-bypass (listing)", "subject", w.subject, "kind", w.kind, "collections", len(ids))
	} else {
		if grants, err = a.acl.GrantsForSubject(ctx, w.subject); err != nil {
			return nil, errUnavailable(err)
		}
	}
	out := make(map[string]Decision, len(ids))
	for _, id := range ids {
		row, found := owners[id]
		out[id] = a.decide(w, v, id, row, found, grants)
	}
	return out, nil
}

// ResolveReadMany is the batch of ResolveAccess: one Decision per distinct
// id, from one OwnerRowsOf and one GrantsForSubject read. Ids the registry
// lacks get decisions that allow nothing.
func (a *Authorizer) ResolveReadMany(ctx context.Context, p Principal, ids []string) (map[string]Decision, error) {
	w, err := identify(p)
	if err != nil {
		return nil, err
	}
	v, err := a.viewFor(ctx, ids...)
	if err != nil {
		return nil, err
	}
	return a.many(ctx, w, v, ids)
}

// Enforce turns a decision into Python's enforce_access outcome
// (access.py:115-166), without the lifecycle gate (package lifecycle runs
// it after a nil result, for read and write):
//
//	allowed                                   nil
//	read denied, or the collection is absent  404 "unknown collection '<id>'; see GET /v1/collections"
//	write/owner denied, caller can read       403 "you do not have <action> access to collection '<id>'"
//	write/owner denied, caller cannot read    the same 404
//
// It reads nothing, so the 404 for a missing collection and for an
// unreadable one are the same value.
func Enforce(d Decision, need Action) error {
	if !validAction(need) {
		return errInvalid("unknown action " + pyRepr(string(need)))
	}
	if !d.made {
		return errInvalid("the zero Decision was enforced")
	}
	if d.Allows(need) {
		return nil
	}
	if need != Read && d.Allows(Read) {
		return errDenied(need, d.id)
	}
	return errUnknown(d.id)
}

// Listing is what a caller may see: visible_entries + pick_default.
type Listing struct {
	// Decisions are the readable collections inside the caller's allowlist,
	// in registry (listing) order. Every one allows read.
	Decisions []Decision
	// Default is the id an omitted collection means for this caller: the
	// pointer target when visible, else the first visible entry, else "".
	// (A configured pointer whose target is not registered is never
	// replaced by another entry: Visible fails instead.)
	Default string
}

// DefaultDecision is the decision for Default.
func (l Listing) DefaultDecision() (Decision, bool) {
	if l.Default == "" {
		return Decision{}, false
	}
	for _, d := range l.Decisions {
		if d.id == l.Default {
			return d, true
		}
	}
	return Decision{}, false
}

func (a *Authorizer) listing(ctx context.Context, w who, v *view, ids []string) (Listing, error) {
	ds, err := a.many(ctx, w, v, ids)
	if err != nil {
		return Listing{}, err
	}
	var l Listing
	for _, id := range dedupe(ids) {
		if d := ds[id]; d.Allows(Read) {
			l.Decisions = append(l.Decisions, d)
		}
	}
	// pick_default (default_collection.py:126-138): the pointer target when
	// it is visible, else the first visible entry.
	for i, d := range l.Decisions {
		if i == 0 || d.id == v.defaultID {
			l.Default = d.id
		}
		if d.id == v.defaultID {
			break
		}
	}
	return l, nil
}

// Visible is visible_entries (default_collection.py:108-123) with
// pick_default: every registered collection inside the allowlist that the
// caller may read, in registry order.
//
// When DEFAULT_COLLECTION_ID is set and names no collection of the current
// registry (the registry changed after New accepted it, or could not be read
// then), no caller has a default: Visible, and so ResolveRead for an omitted
// collection or the pointer name, fail with a 503 that matches
// ErrUnavailable. No other collection is served in its place. Decisions for
// an explicit id (ResolveAccess, ResolveRead, ResolveReadMany,
// FilterReadable) are not affected.
func (a *Authorizer) Visible(ctx context.Context, p Principal) (Listing, error) {
	w, err := identify(p)
	if err != nil {
		return Listing{}, err
	}
	v, err := a.view()
	if err != nil {
		return Listing{}, err
	}
	if v.defaultMissing {
		return Listing{}, errRegistry(v.defaultErr())
	}
	ids := make([]string, len(v.cols))
	for i, c := range v.cols {
		ids[i] = c.ID
	}
	return a.listing(ctx, w, v, ids)
}

// FilterReadable is filter_readable (access.py:169-191): the decisions of
// the entries p may read, in the order given. Unlike Python it also applies
// the allowlist and drops an entry the current registry no longer holds;
// only each entry's ID is read.
func (a *Authorizer) FilterReadable(ctx context.Context, p Principal, entries []Collection) ([]Decision, error) {
	w, err := identify(p)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(entries))
	for i, e := range entries {
		ids[i] = e.ID
	}
	v, err := a.viewFor(ctx, ids...)
	if err != nil {
		return nil, err
	}
	l, err := a.listing(ctx, w, v, ids)
	if err != nil {
		return nil, err
	}
	return l.Decisions, nil
}

// Collections is the serving registry in listing order, unfiltered: input
// for FilterReadable. Never show it to a caller.
func (a *Authorizer) Collections() ([]Collection, error) {
	v, err := a.view()
	if err != nil {
		return nil, err
	}
	return append([]Collection(nil), v.cols...), nil
}

// ResolveRead is query._resolve_entry (query.py:943-994): the collection a
// read request targets, authorized for read.
//
//   - collection nil, or the pointer name "default": the caller's own
//     default (Visible + pick_default); nothing visible is 404 "no
//     collection is accessible to this caller", which names no id; a
//     configured default that is not registered is a 503 (see Visible).
//   - any other id: 404 "unknown collection ..." when it is outside the
//     allowlist, not registered, or not readable; all three are the same
//     error.
//
// A 503 (ErrUnavailable) takes precedence over every 404.
func (a *Authorizer) ResolveRead(ctx context.Context, p Principal, collection *string) (Decision, error) {
	if collection == nil || *collection == registry.ReservedID {
		l, err := a.Visible(ctx, p)
		if err != nil {
			return Decision{}, err
		}
		d, ok := l.DefaultDecision()
		if !ok {
			return Decision{}, errNoAccessible()
		}
		return d, nil
	}
	d, err := a.ResolveAccess(ctx, p, *collection)
	if err != nil {
		return Decision{}, err
	}
	if err := Enforce(d, Read); err != nil {
		return Decision{}, err
	}
	return d, nil
}

// ResolveReadEach is the multi-collection resolution of _resolve_retrieval
// (query.py:1058-1066): every id through ResolveRead, in request order; the
// first refusal is the answer for the whole request; two ids that resolve
// to the same collection are a 422. The result has one Decision per id, to
// be scoped one by one (tenancy.For): Python never unions the tenant sets
// of different collections (query.py:1073-1085).
func (a *Authorizer) ResolveReadEach(ctx context.Context, p Principal, ids []string) ([]Decision, error) {
	out := make([]Decision, 0, len(ids))
	seen := make(map[string]bool, len(ids))
	for i := range ids {
		d, err := a.ResolveRead(ctx, p, &ids[i])
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	for _, d := range out {
		if seen[d.id] {
			return nil, errDuplicate()
		}
		seen[d.id] = true
	}
	return out, nil
}
