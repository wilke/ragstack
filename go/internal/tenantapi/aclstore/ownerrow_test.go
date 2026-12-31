package aclstore

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
)

// TestOwnerRowsCarryTheGranteeType: OwnerRowOf / OwnerRowsOf return the
// grantee type the owner row stores, on both backends, and OwnerOf /
// OwnersOf keep returning the grantee id alone (owner_of's answer).
func TestOwnerRowsCarryTheGranteeType(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "acl.db")
	mkDB(t, path, append(append([]string{}, permissiveDDL...),
		"INSERT INTO shares VALUES ('s1','c-user','user','bvbrc:bob','owner',0,'x','2026','','')",
		"INSERT INTO shares VALUES ('s2','c-group','group','lab','owner',0,'x','2026','','')",
		"INSERT INTO shares VALUES ('s3','c-odd','User','bvbrc:bob','owner',0,'x','2026','','')",
		"INSERT INTO shares VALUES ('s4','c-revoked','user','bvbrc:bob','owner',0,'x','2026','x','2027')",
		"INSERT INTO shares VALUES ('s5','c-read','user','bvbrc:bob','read',0,'x','2026','','')")...)
	sh := func(id, cid, typ, gid, perm, revoked string) Share {
		return Share{ID: id, CollectionID: cid, GranteeType: typ, GranteeID: gid, Permission: perm,
			GrantedBy: "x", GrantedAt: "2026", RevokedAt: revoked}
	}
	backends := map[string]Reader{
		"sqlite": openSQLiteStore(t, path),
		"memory": NewMemory(MemoryData{Shares: []Share{
			sh("s1", "c-user", "user", "bvbrc:bob", "owner", ""),
			sh("s2", "c-group", "group", "lab", "owner", ""),
			sh("s3", "c-odd", "User", "bvbrc:bob", "owner", ""),
			sh("s4", "c-revoked", "user", "bvbrc:bob", "owner", "2027"),
			sh("s5", "c-read", "user", "bvbrc:bob", "read", ""),
		}}),
	}
	want := map[string]OwnerRow{
		"c-user":  {GranteeType: "user", GranteeID: "bvbrc:bob"},
		"c-group": {GranteeType: "group", GranteeID: "lab"},
		"c-odd":   {GranteeType: "User", GranteeID: "bvbrc:bob"},
	}
	ids := []string{"c-user", "c-group", "c-odd", "c-revoked", "c-read", "c-none", "c-user"}
	for name, s := range backends {
		t.Run(name, func(t *testing.T) {
			rows, err := s.OwnerRowsOf(ctx, ids)
			if err != nil || !reflect.DeepEqual(rows, want) {
				t.Fatalf("OwnerRowsOf = %v, %v; want %v", rows, err, want)
			}
			plain, err := s.OwnersOf(ctx, ids)
			if err != nil || len(plain) != len(want) {
				t.Fatalf("OwnersOf = %v, %v", plain, err)
			}
			for _, id := range ids {
				row, found, err := s.OwnerRowOf(ctx, id)
				w, wantFound := want[id]
				if err != nil || found != wantFound || row != w {
					t.Errorf("OwnerRowOf(%q) = %+v, %v, %v; want %+v, %v", id, row, found, err, w, wantFound)
				}
				owner, found, err := s.OwnerOf(ctx, id)
				if err != nil || found != wantFound || owner != w.GranteeID || plain[id] != w.GranteeID {
					t.Errorf("OwnerOf(%q) = %q, %v, %v", id, owner, found, err)
				}
			}
			if !want["c-user"].IsUser() || want["c-group"].IsUser() || want["c-odd"].IsUser() || (OwnerRow{}).IsUser() {
				t.Error("IsUser must be true for the exact type \"user\" only")
			}
			if rows, err := s.OwnerRowsOf(ctx, nil); err != nil || len(rows) != 0 {
				t.Errorf("no ids: %v, %v", rows, err)
			}
		})
	}
}

// TestOwnerRowsFailClosed: an owner row whose type or grantee cannot be
// decoded, and two active owner rows of different types, are errors with
// zero values, never a partial answer.
func TestOwnerRowsFailClosed(t *testing.T) {
	ctx := context.Background()
	cases := map[string][]string{
		"NULL grantee_type": {"INSERT INTO shares VALUES ('s1','c-alpha',NULL,'bvbrc:bob','owner',0,'x','2026','','')"},
		"BLOB grantee_type": {"INSERT INTO shares VALUES ('s1','c-alpha',X'00','bvbrc:bob','owner',0,'x','2026','','')"},
		"NULL grantee_id":   {"INSERT INTO shares VALUES ('s1','c-alpha','user',NULL,'owner',0,'x','2026','','')"},
		"a user and a group owner row": {
			"INSERT INTO shares VALUES ('s1','c-alpha','user','bvbrc:bob','owner',0,'x','2026','','')",
			"INSERT INTO shares VALUES ('s2','c-alpha','group','lab','owner',0,'x','2026','','')"},
	}
	for name, rows := range cases {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "acl.db")
			mkDB(t, path, append(append([]string{}, permissiveDDL...), rows...)...)
			s := openSQLiteStore(t, path)
			row, found, err := s.OwnerRowOf(ctx, "c-alpha")
			mustUnavailable(t, name+": OwnerRowOf", err)
			if found || row != (OwnerRow{}) {
				t.Errorf("OwnerRowOf returned %+v/%v with its error", row, found)
			}
			many, err := s.OwnerRowsOf(ctx, []string{"c-alpha"})
			mustUnavailable(t, name+": OwnerRowsOf", err)
			if many != nil {
				t.Errorf("OwnerRowsOf returned %v with its error", many)
			}
			if _, _, err := s.OwnerOf(ctx, "c-alpha"); err == nil {
				t.Error("OwnerOf answered")
			}
			if m, err := s.OwnersOf(ctx, []string{"c-alpha"}); err == nil || m != nil {
				t.Errorf("OwnersOf answered: %v", m)
			}
		})
	}
	m := NewMemory(MemoryData{Shares: []Share{
		{ID: "s1", CollectionID: "c", GranteeType: "user", GranteeID: "a", Permission: "owner"},
		{ID: "s2", CollectionID: "c", GranteeType: "group", GranteeID: "g", Permission: "owner"}}})
	var ie *IntegrityError
	if _, _, err := m.OwnerRowOf(ctx, "c"); !errors.As(err, &ie) {
		t.Errorf("memory: two owner rows: %v", err)
	}
	if rows, err := m.OwnerRowsOf(ctx, []string{"c"}); !errors.As(err, &ie) || rows != nil {
		t.Errorf("memory: two owner rows (batch): %v %v", rows, err)
	}
	m.Close()
	if row, found, err := m.OwnerRowOf(ctx, "c"); err == nil || found || row != (OwnerRow{}) {
		t.Errorf("closed memory store answered: %+v %v %v", row, found, err)
	}
}
