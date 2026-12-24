package jobstore

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
)

// MemoryItem is one job_items row of a memory store.
type MemoryItem struct {
	JobID, ItemID, Status string
}

// NewMemory is an in-process store over the given jobs (in creation order)
// and items, for tests of the packages above this one. It behaves like
// Python's InMemoryJobStore (jobstore.py:359-491): newest first is reverse
// creation order; item counts group by status. It is not reachable from
// settings: JOB_STORE_BACKEND=memory is a startup error (see Open).
func NewMemory(jobs []Job, items []MemoryItem, log *slog.Logger) *Store {
	if log == nil {
		log = slog.Default()
	}
	m := &memorySource{index: map[string]int{}, items: map[string][]string{}}
	for _, j := range jobs {
		m.put(j)
	}
	for _, it := range items {
		m.items[it.JobID] = append(m.items[it.JobID], it.Status)
	}
	return &Store{src: m, log: log}
}

type memorySource struct {
	mu    sync.RWMutex
	rows  []row
	index map[string]int
	items map[string][]string // job id -> item statuses
}

func (m *memorySource) put(j Job) {
	enc := func(s []string) string {
		if s == nil {
			s = []string{}
		}
		b, _ := json.Marshal(s)
		return string(b)
	}
	r := row{j.JobID, j.Status, j.Source, enc(j.ChunkIDs), j.Error, j.TenantID, j.ArchiveRef,
		j.UpdatedAt, j.CollectionID, j.Kind, enc(j.Warnings)}
	if i, ok := m.index[j.JobID]; ok {
		m.rows[i] = r // dict assignment keeps the original insertion position
		return
	}
	m.index[j.JobID] = len(m.rows)
	m.rows = append(m.rows, r)
}

func (m *memorySource) describe() string { return "memory" }

func (m *memorySource) view(ctx context.Context, fn func(reader) error) error {
	m.mu.RLock()
	defer m.mu.RUnlock()
	err := fn(memReader{m})
	var de *DecodeError
	var le *LimitError
	if err == nil || errors.As(err, &de) || errors.As(err, &le) {
		return err
	}
	return unavailable(m.describe(), err)
}

type memReader struct{ m *memorySource }

func (r memReader) job(_ context.Context, id string) (row, error) {
	i, ok := r.m.index[id]
	if !ok {
		return nil, nil
	}
	return r.m.rows[i], nil
}

func (r memReader) jobs(_ context.Context, limit int) ([]row, error) {
	n := len(r.m.rows)
	start := n - limit
	if start < 0 {
		start = 0
	}
	out := make([]row, 0, n-start)
	for i := n - 1; i >= start; i-- {
		out = append(out, r.m.rows[i])
	}
	return out, nil
}

func (r memReader) counts(_ context.Context, id string) (ItemCounts, error) {
	var c ItemCounts
	tally := map[string]int{}
	for _, st := range r.m.items[id] {
		tally[st]++
	}
	for st, n := range tally {
		c.add(st, n)
	}
	return c, nil
}
