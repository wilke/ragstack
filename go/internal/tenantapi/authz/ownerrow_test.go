package authz_test

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/ragstack/ragstack/internal/tenantapi/aclstore"
	"github.com/ragstack/ragstack/internal/tenantapi/authz"
	"github.com/ragstack/ragstack/internal/tenantapi/registry"
	"github.com/ragstack/ragstack/internal/tenantapi/tenancy"
)

// Go's ownership rule: a collection belongs to the subject of its active
// owner row only when that row is granted to a USER. The states below hold
// an owner row with grantee type "group" (the store's writer never creates
// one; a hand-edited or damaged file can hold it) whose grantee id equals
// the calling user's subject. The expected answers are the listing and the
// default-collection answers recorded from the Python functions for the
// same states by the independent review of this step (12 rows over five
// states); the single-collection, batch and scope assertions apply the same
// rule to every other entry point.

// idRegistry is a JSON registry whose physical names do not depend on the
// ids (the ids here hold spaces, quotes and non-ASCII text).
func idRegistry(t testing.TB, ids ...string) *registry.Store {
	t.Helper()
	rows := make([]string, len(ids))
	for i, id := range ids {
		rows[i] = fmt.Sprintf(`{"id":%q,"collection":"phys_%d","embedding_model_dim":8}`, id, i)
	}
	s, err := registry.Open(ctx, registry.Config{Backend: registry.BackendJSON,
		CollectionsJSON: "[" + strings.Join(rows, ",") + "]", Logger: quietLog()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

type ownerRowState struct {
	name     string
	registry []string
	shares   []aclstore.Share
	caller   principal
	rowOn    string // the collection with the non-user owner row
}

type ownerRowCase struct {
	state     int
	allow     map[string][]string
	defaultID string
	// want: the listing in order, the caller's default ("" = nothing is
	// accessible: 404 on the default path).
	wantIDs     []string
	wantDefault string
}

var ownerRowStates = []ownerRowState{
	{ // a role that is not exactly "admin" confers nothing either
		name:     "collection 'admin', caller with role Admin",
		registry: []string{"y", "c1", "ragstack_shared", "it's", "z", "admin"},
		shares: []aclstore.Share{
			share("1", "y", "group", "public", "read"),
			share("2", "c1", "group", "public", "read"),
			share("3", "ragstack_shared", "group", "public", "read"),
			share("4", "it's", "user", "bvbrc:bob", "read"),
			share("5", "z", "user", "bvbrc:alé", "owner"),
			share("6", "z", "user", "bvbrc:bob", "read"),
			share("7", "admin", "group", "bvbrc:bob", "owner"),
		},
		caller: principal{"bvbrc:bob", "Admin", "human"}, rowOn: "admin",
	},
	{
		name:     "collection 'C1', caller with an empty role",
		registry: []string{"ragstack_shared", "shared name", "C1", "y", " c1"},
		shares: []aclstore.Share{
			share("1", "ragstack_shared", "group", "public", "read"),
			share("2", "shared name", "user", "admin", "owner"),
			share("3", "shared name", "group", "public", "read"),
			share("4", "C1", "group", "lab", "owner"),
			share("5", "y", "user", "default", "owner"),
			share("6", "y", "user", "lab", "read"),
			share("7", " c1", "group", "public", "read"),
		},
		caller: principal{"lab", "", "human"}, rowOn: "C1",
	},
	{ // the caller is confined to the collection and reads nothing else
		name:     "collection ' c1', confined caller",
		registry: []string{"ragstack_shared", "c1", " c1", "public"},
		shares: []aclstore.Share{
			share("1", "ragstack_shared", "user", "bvbrc:alice", "owner"),
			share("2", "c1", "user", "bvbrc:alice", "owner"),
			share("3", " c1", "group", "lab", "owner"),
		},
		caller: principal{"lab", "user", "human"}, rowOn: " c1",
	},
	{ // the row sits on the pointer target
		name:     "collection 'z', the default pointer's target",
		registry: []string{"z", "shared name"},
		shares: []aclstore.Share{
			share("1", "z", "group", "lab", "owner"),
			share("2", "shared name", "group", "public", "read"),
		},
		caller: principal{"lab", "user", "human"}, rowOn: "z",
	},
	{
		name:     "collection with a decomposed id",
		registry: []string{"ragstack_shared", "cé", "y", "shared name"},
		shares: []aclstore.Share{
			share("1", "ragstack_shared", "user", "bvbrc:alé", "owner"),
			share("2", "ragstack_shared", "user", "lab", "read"),
			share("3", "cé", "group", "lab", "owner"),
			share("4", "y", "user", "bvbrc:Alice", "owner"),
			share("5", "y", "group", "public", "read"),
			share("6", "shared name", "user", "bvbrc:bob", "owner"),
			share("7", "shared name", "user", "lab", "write"),
		},
		caller: principal{"lab", "", "human"}, rowOn: "cé",
	},
}

var ownerRowCases = []ownerRowCase{
	// state 0: three configurations, one listing row each
	{0, nil, "", []string{"y", "c1", "ragstack_shared", "it's", "z"}, "y"},
	{0, map[string][]string{"bvbrc:alice": {}}, "", []string{"y", "c1", "ragstack_shared", "it's", "z"}, "y"},
	{0, map[string][]string{"bvbrc:alé": {"cé", "x"}, "svc-1": {" c1", "admin", "z", "nope"}, "public": {"x"}},
		"it's", []string{"y", "c1", "ragstack_shared", "it's", "z"}, "it's"},
	// state 1: one listing row
	{1, map[string][]string{"bvbrc:bob": {}}, "shared name", []string{"ragstack_shared", "shared name", "y", " c1"}, "shared name"},
	// state 2: omitted collection, the pointer name (twice in the review's
	// table) and the listing: nothing is accessible
	{2, map[string][]string{"bvbrc:alice": {"c1"}, "lab": {"c1", " c1"}, "bvbrc:carol": {"admin", "public"}},
		"ragstack_shared", nil, ""},
	// state 3: three configurations, one listing row each
	{3, map[string][]string{"bvbrc:alice ": {"c1", "default", "c1 "}}, "z", []string{"shared name"}, "shared name"},
	{3, nil, "", []string{"shared name"}, "shared name"},
	{3, map[string][]string{}, "", []string{"shared name"}, "shared name"},
	// state 4: one listing row
	{4, map[string][]string{"bvbrc:alé": {"C1", " c1"}, "bvbrc:alice": {"default"}}, "",
		[]string{"ragstack_shared", "y", "shared name"}, "ragstack_shared"},
}

func TestOnlyAUserOwnerRowConfersOwnership(t *testing.T) {
	rows := 0
	for _, c := range ownerRowCases {
		st := ownerRowStates[c.state]
		t.Run(fmt.Sprintf("%s/default=%q", st.name, c.defaultID), func(t *testing.T) {
			reg := idRegistry(t, st.registry...)
			acl := aclstore.NewMemory(aclstore.MemoryData{Shares: st.shares})
			a := mustNew(t, authz.Config{Auth: authz.AuthEnforced, TenantCollections: c.allow,
				DefaultCollectionID: c.defaultID}, acl, reg)
			p := st.caller

			// Listing, and FilterReadable over the whole registry.
			l, err := a.Visible(ctx, p)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, d := range l.Decisions {
				got = append(got, d.ID())
			}
			if !reflect.DeepEqual(got, c.wantIDs) || l.Default != c.wantDefault {
				t.Errorf("listing %q default %q; want %q default %q", got, l.Default, c.wantIDs, c.wantDefault)
			}
			rows++
			all, _ := a.Collections()
			fr, err := a.FilterReadable(ctx, p, all)
			if err != nil || len(fr) != len(c.wantIDs) {
				t.Errorf("FilterReadable: %d entries (err %v), want %d", len(fr), err, len(c.wantIDs))
			}

			// The default-collection path, omitted and by pointer name.
			for _, target := range []*string{nil, str("default"), str("default")} {
				d, err := a.ResolveRead(ctx, p, target)
				status, detail := statusOf(err)
				switch {
				case c.wantDefault == "" && (status != 404 || detail != authz.DetailNoAccessible):
					t.Errorf("default path (%s): %d %q id %q; want 404 %q", show(target), status, detail, d.ID(), authz.DetailNoAccessible)
				case c.wantDefault != "" && (status != 200 || d.ID() != c.wantDefault):
					t.Errorf("default path (%s): %d %q id %q; want %q", show(target), status, detail, d.ID(), c.wantDefault)
				}
				if d.ID() == st.rowOn {
					t.Errorf("default path (%s) resolved to %q", show(target), st.rowOn)
				}
				if c.wantDefault == "" {
					rows++
				}
			}

			// The collection itself, by id: every action is the 404 of an
			// unknown collection, and nothing is exposed.
			d, err := a.ResolveAccess(ctx, p, st.rowOn)
			if err != nil {
				t.Fatal(err)
			}
			allowsNothing(t, "ResolveAccess("+st.rowOn+")", d)
			for _, act := range []authz.Action{authz.Read, authz.Write, authz.Owner} {
				if s, _ := statusOf(authz.Enforce(d, act)); s != 404 {
					t.Errorf("Enforce(%s) on %q: %d, want 404", act, st.rowOn, s)
				}
			}
			if _, err := tenancy.For(p, d); err == nil {
				t.Error("a scope was built")
			}
			if s, _ := statusOf(func() error { _, err := a.ResolveRead(ctx, p, &st.rowOn); return err }()); s != 404 {
				t.Errorf("ResolveRead(%q): %d, want 404", st.rowOn, s)
			}
			if _, err := a.ResolveReadEach(ctx, p, []string{st.rowOn}); err == nil {
				t.Error("ResolveReadEach allowed it")
			}
			many, err := a.ResolveReadMany(ctx, p, st.registry)
			if err != nil {
				t.Fatal(err)
			}
			allowsNothing(t, "ResolveReadMany["+st.rowOn+"]", many[st.rowOn])
			for id, d := range many {
				if d.Via() == authz.ViaOwner {
					t.Errorf("ResolveReadMany: %q is via owner", id)
				}
			}
		})
	}
	if rows != 12 {
		t.Fatalf("%d of the review's 12 rows were checked", rows)
	}
}

// The same rule for every other reader of the row: an administrator reads
// the collection (the bypass) but its scope is not widened by a non-user
// owner row; a real member of the group the row names holds an ordinary
// read grant, not ownership, and its scope is not widened either; an
// unknown grantee type is treated like the group type.
func TestNonUserOwnerRowNamesNoOwner(t *testing.T) {
	reg := idRegistry(t, "g-owned", "odd-owned", "u-owned")
	acl := aclstore.NewMemory(aclstore.MemoryData{
		Shares: []aclstore.Share{
			share("1", "g-owned", "group", "lab", "owner"),
			share("2", "odd-owned", "User", "lab", "owner"), // not exactly "user"
			share("3", "u-owned", "user", "lab", "owner"),
			share("4", "g-owned", "group", "public", "read"),
		},
		Groups:  []aclstore.Group{{ID: "lab", Name: "lab", OwnerSubject: "carol"}},
		Members: []aclstore.Member{{ID: "m1", GroupID: "lab", Subject: "dave"}},
	})
	a := mustNew(t, authz.Config{Auth: authz.AuthEnforced}, acl, reg)
	lab := principal{"lab", "user", "human"}
	dave := principal{"dave", "user", "human"}
	for _, c := range []struct {
		p       principal
		id      string
		via     authz.Via
		status  [3]int // read, write, owner
		tenants []string
	}{
		{lab, "u-owned", authz.ViaOwner, [3]int{200, 200, 200}, []string{"lab", "public"}},
		{lab, "g-owned", authz.ViaPublic, [3]int{200, 403, 403}, []string{"lab", "public"}},
		{lab, "odd-owned", authz.ViaNone, [3]int{404, 404, 404}, nil},
		{dave, "g-owned", authz.ViaGrant, [3]int{200, 403, 403}, []string{"dave", "public"}},
		{dave, "odd-owned", authz.ViaNone, [3]int{404, 404, 404}, nil},
		{eve, "g-owned", authz.ViaPublic, [3]int{200, 403, 403}, []string{"eve", "public"}},
		{root, "g-owned", authz.ViaAdmin, [3]int{200, 200, 200}, []string{"root", "public"}},
		{root, "odd-owned", authz.ViaAdmin, [3]int{200, 200, 200}, []string{"root", "public"}},
		{root, "u-owned", authz.ViaAdmin, [3]int{200, 200, 200}, []string{"root", "public", "lab"}},
	} {
		single, err := a.ResolveAccess(ctx, c.p, c.id)
		if err != nil {
			t.Fatal(err)
		}
		many, err := a.ResolveReadMany(ctx, c.p, []string{"g-owned", "odd-owned", "u-owned"})
		if err != nil {
			t.Fatal(err)
		}
		for path, d := range map[string]authz.Decision{"single": single, "batch": many[c.id]} {
			what := fmt.Sprintf("%s on %s (%s)", c.p.tenant, c.id, path)
			if d.Via() != c.via {
				t.Errorf("%s: via %q, want %q", what, d.Via(), c.via)
			}
			for i, act := range []authz.Action{authz.Read, authz.Write, authz.Owner} {
				if s, _ := statusOf(authz.Enforce(d, act)); s != c.status[i] {
					t.Errorf("%s: %s is %d, want %d", what, act, s, c.status[i])
				}
			}
			if owner, ok := d.Owner(); c.id != "u-owned" && ok {
				t.Errorf("%s: the decision names an owner: %q", what, owner)
			}
			if c.tenants == nil {
				allowsNothing(t, what, d)
				continue
			}
			s, err := tenancy.For(c.p, d)
			if err != nil || !reflect.DeepEqual(s.ReadableTenants(), c.tenants) {
				t.Errorf("%s: scope %q (err %v), want %q", what, s.ReadableTenants(), err, c.tenants)
			}
		}
	}
}

// The same state read from a SQLite ACL database through the merged reader.
func TestNonUserOwnerRowSQLite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "acl.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		"CREATE TABLE shares (id, collection_id, grantee_type, grantee_id, permission, grant_option, " +
			"granted_by, granted_at, revoked_by, revoked_at)",
		"CREATE TABLE groups (id, name, owner_subject, built_in, created_at, deleted_by, deleted_at)",
		"CREATE TABLE group_members (id, group_id, subject, added_by, added_at, removed_by, removed_at)",
		"CREATE TABLE users (subject, issuer, email, display_name, provisional, first_seen_at, " +
			"last_seen_at, kind, created_by, purpose, disabled, disabled_by, disabled_at, enabled_by, " +
			"enabled_at, role, role_set_by, role_set_at)",
		"INSERT INTO shares VALUES ('s1',' c1','group','lab','owner',0,'x','2026','','')",
		"INSERT INTO shares VALUES ('s2','mine','user','lab','owner',0,'x','2026','','')",
	} {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	db.Close()
	acl, err := aclstore.Open(ctx, aclstore.Config{Backend: aclstore.BackendSQLite, SQLitePath: path, Logger: quietLog()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { acl.Close() })
	a := mustNew(t, authz.Config{Auth: authz.AuthEnforced}, acl, idRegistry(t, " c1", "mine"))
	lab := principal{"lab", "user", "human"}
	l, err := a.Visible(ctx, lab)
	if err != nil || len(l.Decisions) != 1 || l.Decisions[0].ID() != "mine" || l.Default != "mine" {
		t.Fatalf("listing %v default %q err %v; want [mine]", l.Decisions, l.Default, err)
	}
	d, err := a.ResolveAccess(ctx, lab, " c1")
	if err != nil {
		t.Fatal(err)
	}
	allowsNothing(t, "the collection with a group owner row", d)
	if s, _ := statusOf(authz.Enforce(d, authz.Read)); s != 404 {
		t.Errorf("read is %d, want 404", s)
	}
}
