package aclstore

import (
	"context"
	"fmt"
	"sync/atomic"
)

// Group is one groups row (group_store.py:92 GroupRecord); DeletedAt == ""
// means active.
type Group struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	OwnerSubject string `json:"owner_subject"`
	BuiltIn      bool   `json:"built_in"`
	CreatedAt    string `json:"created_at"`
	DeletedBy    string `json:"deleted_by"`
	DeletedAt    string `json:"deleted_at"`
}

// Member is one group_members row (group_store.py:114 GroupMemberRecord);
// RemovedAt == "" means active.
type Member struct {
	ID        string `json:"id"`
	GroupID   string `json:"group_id"`
	Subject   string `json:"subject"`
	AddedBy   string `json:"added_by"`
	AddedAt   string `json:"added_at"`
	RemovedBy string `json:"removed_by"`
	RemovedAt string `json:"removed_at"`
}

// MemoryData is the content of an in-memory store. Users are decoded
// records (User), as _row_to_record returns them.
type MemoryData struct {
	Shares  []Share  `json:"shares"`
	Groups  []Group  `json:"groups"`
	Members []Member `json:"group_members"`
	Users   []User   `json:"users"`
}

// Memory is an immutable in-memory store with the semantics of
// InMemoryGroupStore (group_store.py:413). For tests, and for the
// USER_STORE_BACKEND=memory configuration (always empty there).
type Memory struct {
	shares  []Share
	groups  map[string]Group
	members []Member
	users   map[string]User
	closed  atomic.Bool
}

// NewMemory copies data into a store. A later group or user with the same
// id/subject replaces an earlier one (Python's dict keyed by id/subject).
func NewMemory(data MemoryData) *Memory {
	m := &Memory{
		shares:  append([]Share(nil), data.Shares...),
		members: append([]Member(nil), data.Members...),
		groups:  make(map[string]Group, len(data.Groups)),
		users:   make(map[string]User, len(data.Users)),
	}
	for _, g := range data.Groups {
		m.groups[g.ID] = g
	}
	for _, u := range data.Users {
		m.users[u.Subject] = u
	}
	return m
}

func (m *Memory) Describe() string { return "memory" }

func (m *Memory) Close() error { m.closed.Store(true); return nil }

func (m *Memory) check() error {
	if m.closed.Load() {
		return &UnavailableError{Source: "memory", Op: "read", Err: fmt.Errorf("store closed")}
	}
	return nil
}

// activeOwners returns the active owner rows of id (InMemoryAclStore.owner_of
// iterates _active(collection_id) for permission == 'owner').
func (m *Memory) activeOwners(id string) []OwnerRow {
	var out []OwnerRow
	for _, r := range m.shares {
		if r.CollectionID == id && r.Active() && r.Permission == PermOwner {
			out = append(out, OwnerRow{GranteeType: r.GranteeType, GranteeID: r.GranteeID})
		}
	}
	return out
}

func (m *Memory) OwnerRowOf(_ context.Context, collectionID string) (OwnerRow, bool, error) {
	if err := m.check(); err != nil {
		return OwnerRow{}, false, err
	}
	owners := m.activeOwners(collectionID)
	switch len(owners) {
	case 0:
		return OwnerRow{}, false, nil
	case 1:
		return owners[0], true, nil
	}
	return OwnerRow{}, false, twoOwners("memory", collectionID, len(owners))
}

func (m *Memory) OwnerOf(ctx context.Context, collectionID string) (string, bool, error) {
	row, found, err := m.OwnerRowOf(ctx, collectionID)
	return row.GranteeID, found, err
}

func (m *Memory) OwnerRowsOf(_ context.Context, collectionIDs []string) (map[string]OwnerRow, error) {
	if err := m.check(); err != nil {
		return nil, err
	}
	out := map[string]OwnerRow{}
	for _, id := range dedupe(collectionIDs) {
		owners := m.activeOwners(id)
		if len(owners) > 1 {
			return nil, twoOwners("memory", id, len(owners))
		}
		if len(owners) == 1 {
			out[id] = owners[0]
		}
	}
	return out, nil
}

func (m *Memory) OwnersOf(ctx context.Context, collectionIDs []string) (map[string]string, error) {
	return ownerIDs(m.OwnerRowsOf(ctx, collectionIDs))
}

func (m *Memory) SharesFor(_ context.Context, collectionID string, includeRevoked bool) ([]Share, error) {
	if err := m.check(); err != nil {
		return nil, err
	}
	out := []Share{}
	for _, r := range m.shares {
		if r.CollectionID == collectionID && (includeRevoked || r.Active()) {
			out = append(out, r)
		}
	}
	sortShares(out)
	return out, nil
}

// activeGroupIDsFor is InMemoryGroupStore._active_group_ids_for (429): real
// (not built-in), not deleted groups with an active membership row.
func (m *Memory) activeGroupIDsFor(subject string) map[string]bool {
	out := map[string]bool{}
	for _, mem := range m.members {
		if mem.RemovedAt != "" || mem.Subject != subject {
			continue
		}
		if g, ok := m.groups[mem.GroupID]; ok && g.DeletedAt == "" && !g.BuiltIn {
			out[mem.GroupID] = true
		}
	}
	return out
}

func (m *Memory) GrantsForSubject(_ context.Context, subject string) ([]Share, error) {
	if err := m.check(); err != nil {
		return nil, err
	}
	gids := m.activeGroupIDsFor(subject)
	out := []Share{}
	for _, r := range m.shares {
		if !r.Active() {
			continue
		}
		if (r.GranteeType == GranteeUser && r.GranteeID == subject) ||
			(r.GranteeType == GranteeGroup && r.GranteeID == PublicGroup) ||
			(r.GranteeType == GranteeGroup && gids[r.GranteeID]) {
			out = append(out, r)
		}
	}
	sortShares(out)
	return out, nil
}

func (m *Memory) User(_ context.Context, subject string) (User, bool, error) {
	if err := m.check(); err != nil {
		return User{}, false, err
	}
	u, ok := m.users[subject]
	return u, ok, nil
}

func (m *Memory) ServiceAccountDisabled(ctx context.Context, subject string) (bool, error) {
	u, found, err := m.User(ctx, subject)
	if err != nil {
		return false, err
	}
	return serviceDisabled(u, found), nil
}

func (m *Memory) StoredRoleIsAdmin(ctx context.Context, subject string) (bool, error) {
	u, found, err := m.User(ctx, subject)
	if err != nil {
		return false, err
	}
	return storedAdmin(u, found), nil
}

func (m *Memory) UpsertSeen(context.Context, string, string, string, string) error {
	return ErrWritesNotEnabled
}

func twoOwners(where, id string, n int) error {
	return &IntegrityError{Where: where, Detail: fmt.Sprintf("collection %q has %d active owner "+
		"rows; the Python store allows exactly one (shares_active_owner), so the file is "+
		"damaged or was edited by hand", id, n)}
}
