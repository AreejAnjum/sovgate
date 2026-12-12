package store

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"
)

// Memory is a Store kept in process memory. Fine for tests and a single
// replica dev setup; state is lost on restart.
type Memory struct {
	mu     sync.Mutex
	teams  map[string]Team
	keys   map[string]Key
	budget map[string]*budget // teamID + "/" + period
	events []UsageEvent
}

type budget struct{ used, reserved int64 }

// NewMemory returns an empty Memory store.
func NewMemory() *Memory {
	return &Memory{
		teams:  map[string]Team{},
		keys:   map[string]Key{},
		budget: map[string]*budget{},
	}
}

// CreateTeam implements Store.
func (m *Memory) CreateTeam(_ context.Context, t Team) (Team, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, existing := range m.teams {
		if strings.EqualFold(existing.Name, t.Name) {
			return Team{}, ErrConflict
		}
	}
	if _, ok := m.teams[t.ID]; ok {
		return Team{}, ErrConflict
	}
	if t.CreatedAt.IsZero() {
		t.CreatedAt = time.Now().UTC()
	}
	t.AllowedModels = append([]string(nil), t.AllowedModels...)
	m.teams[t.ID] = t
	return t, nil
}

// GetTeam implements Store.
func (m *Memory) GetTeam(_ context.Context, id string) (Team, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.teams[id]
	if !ok {
		return Team{}, ErrNotFound
	}
	return t, nil
}

// ListTeams implements Store.
func (m *Memory) ListTeams(_ context.Context) ([]Team, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Team, 0, len(m.teams))
	for _, t := range m.teams {
		out = append(out, t)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// UpdateTeam implements Store. Name and creation time cannot change.
func (m *Memory) UpdateTeam(_ context.Context, t Team) (Team, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, ok := m.teams[t.ID]
	if !ok {
		return Team{}, ErrNotFound
	}
	cur.MonthlyTokenLimit = t.MonthlyTokenLimit
	cur.RequestsPerMinute = t.RequestsPerMinute
	cur.RedactionMode = t.RedactionMode
	cur.AllowedModels = append([]string(nil), t.AllowedModels...)
	m.teams[t.ID] = cur
	return cur, nil
}

// CreateKey implements Store.
func (m *Memory) CreateKey(_ context.Context, k Key) (Key, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.teams[k.TeamID]; !ok {
		return Key{}, ErrNotFound
	}
	if _, ok := m.keys[k.ID]; ok {
		return Key{}, ErrConflict
	}
	if k.CreatedAt.IsZero() {
		k.CreatedAt = time.Now().UTC()
	}
	m.keys[k.ID] = k
	return k, nil
}

// GetKey implements Store.
func (m *Memory) GetKey(_ context.Context, id string) (Key, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	k, ok := m.keys[id]
	if !ok {
		return Key{}, ErrNotFound
	}
	return k, nil
}

// ListKeys implements Store.
func (m *Memory) ListKeys(_ context.Context, teamID string) ([]Key, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.teams[teamID]; !ok {
		return nil, ErrNotFound
	}
	var out []Key
	for _, k := range m.keys {
		if k.TeamID == teamID {
			out = append(out, k)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, nil
}

// RevokeKey implements Store. Revoking twice keeps the first timestamp.
func (m *Memory) RevokeKey(_ context.Context, id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	k, ok := m.keys[id]
	if !ok {
		return ErrNotFound
	}
	if k.RevokedAt == nil {
		now := time.Now().UTC()
		k.RevokedAt = &now
		m.keys[id] = k
	}
	return nil
}

func (m *Memory) bucket(teamID, period string) *budget {
	key := teamID + "/" + period
	b, ok := m.budget[key]
	if !ok {
		b = &budget{}
		m.budget[key] = b
	}
	return b
}

// ReserveTokens implements Store.
func (m *Memory) ReserveTokens(_ context.Context, teamID, period string, n, limit int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	b := m.bucket(teamID, period)
	if limit > 0 && b.used+b.reserved+n > limit {
		return ErrQuotaExceeded
	}
	b.reserved += n
	return nil
}

// SettleTokens implements Store.
func (m *Memory) SettleTokens(_ context.Context, teamID, period string, reserved, actual int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	b := m.bucket(teamID, period)
	b.reserved -= reserved
	if b.reserved < 0 {
		b.reserved = 0
	}
	b.used += actual
	return nil
}

// RecordUsage implements Store.
func (m *Memory) RecordUsage(_ context.Context, e UsageEvent) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e.CreatedAt.IsZero() {
		e.CreatedAt = time.Now().UTC()
	}
	m.events = append(m.events, e)
	return nil
}

// UsageSummary implements Store.
func (m *Memory) UsageSummary(_ context.Context, teamID, period string) (Summary, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t, ok := m.teams[teamID]
	if !ok {
		return Summary{}, ErrNotFound
	}
	s := Summary{TeamID: teamID, Period: period, Limit: t.MonthlyTokenLimit, ByModel: map[string]ModelUsage{}}
	if b, ok := m.budget[teamID+"/"+period]; ok {
		s.Used, s.Reserved = b.used, b.reserved
	}
	for _, e := range m.events {
		if e.TeamID != teamID || Period(e.CreatedAt) != period {
			continue
		}
		mu := s.ByModel[e.Model]
		mu.Requests++
		mu.PromptTokens += e.PromptTokens
		mu.CompletionTokens += e.CompletionTokens
		s.ByModel[e.Model] = mu
	}
	return s, nil
}

// Ping implements Store.
func (m *Memory) Ping(context.Context) error { return nil }
