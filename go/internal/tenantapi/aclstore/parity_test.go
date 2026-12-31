package aclstore

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

var fixtureDBs = []string{"acl_main.db", "acl_empty.db", "acl_wal_pending.db"}

type pyAnswers struct {
	Questions struct {
		Collections []string   `json:"collections"`
		Subjects    []string   `json:"subjects"`
		OwnerLists  [][]string `json:"owner_lists"`
	} `json:"questions"`
	Answers struct {
		OwnerOf  map[string]*string `json:"owner_of"`
		OwnersOf []struct {
			IDs    []string           `json:"ids"`
			Owners map[string]*string `json:"owners"`
		} `json:"owners_of"`
		SharesFor              map[string]any  `json:"shares_for"`
		SharesForAll           map[string]any  `json:"shares_for_all"`
		GrantsForSubject       map[string]any  `json:"grants_for_subject"`
		Get                    map[string]any  `json:"get"`
		ServiceAccountDisabled map[string]bool `json:"service_account_disabled"`
		StoredRoleIsAdmin      map[string]bool `json:"stored_role_is_admin"`
	} `json:"answers"`
}

func loadAnswers(t *testing.T, path string) pyAnswers {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var a pyAnswers
	if err := json.Unmarshal(b, &a); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	if len(a.Questions.Collections) == 0 || len(a.Questions.Subjects) == 0 {
		t.Fatalf("%s: no questions", path)
	}
	return a
}

func loadDump(t *testing.T, path string) MemoryData {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var d MemoryData
	if err := json.Unmarshal(b, &d); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return d
}

// generic round-trips v through JSON so it compares with Python's dump.
func generic(t *testing.T, v any) any {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func eq(t *testing.T, what string, got, want any) {
	t.Helper()
	g := generic(t, got)
	w := generic(t, want)
	if !reflect.DeepEqual(g, w) {
		gj, _ := json.MarshalIndent(g, "", " ")
		wj, _ := json.MarshalIndent(w, "", " ")
		t.Errorf("%s differs from Python\n go: %s\n py: %s", what, gj, wj)
	}
}

// replay asks s every question of the answers file and compares with what
// Python's functions answered over the same rows. It returns the number of
// answers compared.
func replay(t *testing.T, s Reader, a pyAnswers) int {
	t.Helper()
	ctx := context.Background()
	n := 0
	for _, cid := range a.Questions.Collections {
		owner, found, err := s.OwnerOf(ctx, cid)
		if err != nil {
			t.Fatalf("owner_of(%q): %v", cid, err)
		}
		var got *string
		if found {
			got = &owner
		}
		eq(t, "owner_of("+cid+")", got, a.Answers.OwnerOf[cid])
		for _, all := range []bool{false, true} {
			rows, err := s.SharesFor(ctx, cid, all)
			if err != nil {
				t.Fatalf("shares_for(%q, %v): %v", cid, all, err)
			}
			want := a.Answers.SharesFor[cid]
			if all {
				want = a.Answers.SharesForAll[cid]
			}
			eq(t, "shares_for("+cid+")", rows, want)
		}
		n += 3
	}
	for _, q := range a.Answers.OwnersOf {
		m, err := s.OwnersOf(ctx, q.IDs)
		if err != nil {
			t.Fatalf("owners_of(%q): %v", q.IDs, err)
		}
		// Python maps every asked id; Go omits the ones with no owner.
		got := map[string]*string{}
		for _, id := range q.IDs {
			if o, ok := m[id]; ok {
				got[id] = &o
			} else {
				got[id] = nil
			}
		}
		if len(m) > len(got) {
			t.Errorf("owners_of(%q) returned ids that were not asked: %v", q.IDs, m)
		}
		eq(t, "owners_of", got, q.Owners)
		n++
	}
	for _, subj := range a.Questions.Subjects {
		grants, err := s.GrantsForSubject(ctx, subj)
		if err != nil {
			t.Fatalf("grants_for_subject(%q): %v", subj, err)
		}
		eq(t, "grants_for_subject("+subj+")", grants, a.Answers.GrantsForSubject[subj])
		u, found, err := s.User(ctx, subj)
		if err != nil {
			t.Fatalf("get(%q): %v", subj, err)
		}
		var gu any
		if found {
			gu = u
		}
		eq(t, "get("+subj+")", gu, a.Answers.Get[subj])
		dis, err := s.ServiceAccountDisabled(ctx, subj)
		if err != nil {
			t.Fatal(err)
		}
		if want, ok := a.Answers.ServiceAccountDisabled[subj]; !ok || dis != want {
			t.Errorf("service_account_disabled(%q) = %v, Python %v", subj, dis, want)
		}
		adm, err := s.StoredRoleIsAdmin(ctx, subj)
		if err != nil {
			t.Fatal(err)
		}
		if want, ok := a.Answers.StoredRoleIsAdmin[subj]; !ok || adm != want {
			t.Errorf("stored_role_is_admin(%q) = %v, Python %v", subj, adm, want)
		}
		n += 4
	}
	return n
}

// TestParityWithPython: Go's SQLite reader over each Python-written file,
// and Go's memory store over the same rows, give exactly the answers
// Python's own functions gave.
func TestParityWithPython(t *testing.T) {
	for label, dir := range fixtureDirs(t) {
		for _, db := range fixtureDBs {
			t.Run(label+"/"+db, func(t *testing.T) {
				a := loadAnswers(t, filepath.Join(dir, db+".answers.json"))
				tmp := copyFixture(t, dir, db, db+"-wal")
				s := openSQLiteStore(t, filepath.Join(tmp, db))
				n := replay(t, s, a)
				m := NewMemory(loadDump(t, filepath.Join(dir, db+".dump.json")))
				replay(t, m, a)
				t.Logf("%d answers compared per backend", n)
			})
		}
	}
}

// TestParityCoversTheCases guards the fixture itself: the main file holds
// every case the brief asks for, so a regenerated fixture cannot silently
// lose one.
func TestParityCoversTheCases(t *testing.T) {
	a := loadAnswers(t, filepath.Join(committedFixtures, "acl_main.db.answers.json"))
	d := loadDump(t, filepath.Join(committedFixtures, "acl_main.db.dump.json"))
	has := func(cond bool, what string) {
		if !cond {
			t.Errorf("fixture lacks %s", what)
		}
	}
	var revoked, groupShare, publicShare, deletedGroup, removedMember, legacy bool
	for _, s := range d.Shares {
		revoked = revoked || !s.Active()
		groupShare = groupShare || (s.GranteeType == GranteeGroup && s.GranteeID != PublicGroup)
		publicShare = publicShare || s.GranteeID == PublicGroup
	}
	for _, g := range d.Groups {
		deletedGroup = deletedGroup || g.DeletedAt != ""
	}
	for _, m := range d.Members {
		removedMember = removedMember || m.RemovedAt != ""
	}
	for _, u := range d.Users {
		legacy = legacy || (u.Disabled && u.DisabledAt != "" && u.EnabledAt == "" && u.Subject == "svc-legacy")
	}
	has(revoked, "a revoked share")
	has(groupShare, "a share to a real group")
	has(publicShare, "a public share")
	has(deletedGroup, "a deleted group")
	has(removedMember, "a removed membership")
	has(legacy, "the legacy disabled_at row")
	has(a.Answers.ServiceAccountDisabled["svc-off"], "a disabled service account")
	has(!a.Answers.ServiceAccountDisabled["svc-back"], "a re-enabled service account")
	has(a.Answers.StoredRoleIsAdmin["bvbrc:carol"], "a stored admin")
	has(!a.Answers.StoredRoleIsAdmin["bvbrc:capadmin"], "a non-vocabulary role ('Admin') that is not admin")
	has(a.Answers.OwnerOf["C-ALPHA"] != nil && a.Answers.OwnerOf["c-ALPHA"] == nil, "case-variant collection ids")
	has(a.Answers.Get["bvbrc:Alice"] != nil && a.Answers.Get["BVBRC:alice"] == nil, "case-variant subjects")
	has(a.Answers.Get["oidc:ümlaut-ß"] != nil, "a unicode subject")
	nfd := "oidc:ümlaut-ß"
	if g, ok := a.Answers.Get[nfd]; !ok || g != nil {
		t.Errorf("fixture lacks the NFD spelling of the unicode subject as a distinct, unknown subject")
	}
}
