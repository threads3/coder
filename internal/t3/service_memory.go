package t3

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/threads3/threads3/log"
)

// Service scope separates installations. A book belongs to a host-derived
// actor within it. Only the authenticated product API can bind a thread to
// that book. There is no default owner on a worker or inherited fork binding.
type MemoryTask struct {
	ID, Thread string
	Project    MemoryProject
}
type MemoryView struct {
	MemoryBook
	Session *MemorySession `json:"session,omitempty"`
}
type memoryBinding struct {
	Generation int64  `json:"generation,omitempty"`
	Owner      string `json:"owner"`
	Boundary   string `json:"boundary,omitempty"`
	MemorySession
}

func memoryDDL(d log.SQLDialect) string {
	key, body, opts := "TEXT", "TEXT", ""
	if d == log.MySQL {
		key, body, opts = "VARCHAR(191)", "MEDIUMTEXT", " ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin"
	}
	return `CREATE TABLE IF NOT EXISTS coder_memory (
      scope ` + key + ` NOT NULL,
      doc_key VARCHAR(64) NOT NULL,
      content ` + body + ` NOT NULL,
      PRIMARY KEY(scope,doc_key)
    )` + opts
}

func memoryBookKey(owner string) string { return briefKey("book\x00" + owner) }
func (t MemoryTask) key() string        { return briefKey("thread\x00" + t.ID + "\x00" + t.Thread) }

type memoryReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (m *serviceOperatorMessageStore) memoryRead(ctx context.Context, q memoryReader, key string, dst any) error {
	var data []byte
	err := q.QueryRowContext(ctx, m.query("SELECT content FROM coder_memory WHERE "+m.eq("scope")+" AND doc_key=?"), append(m.eqArg(m.scope), key)...).Scan(&data)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil || len(data) > 3<<20 || json.Unmarshal(data, dst) != nil {
		return ErrMemoryUnavailable
	}
	return nil
}

func (m *serviceOperatorMessageStore) memoryWrite(ctx context.Context, tx *sql.Tx, key string, data any) error {
	raw, err := json.Marshal(data)
	if err != nil || len(raw) > 3<<20 {
		return ErrMemoryFull
	}
	if _, err = tx.ExecContext(ctx, m.query("DELETE FROM coder_memory WHERE "+m.eq("scope")+" AND doc_key=?"), append(m.eqArg(m.scope), key)...); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, m.query("INSERT INTO coder_memory(scope,doc_key,content) VALUES(?,?,?)"), m.scope, key, string(raw))
	return err
}

func (s *Service) memoryStore() (*serviceOperatorMessageStore, error) {
	if s == nil || s.store == nil || s.store.messages == nil || s.store.messages.store == nil || s.CheckStoreConfigCurrent() != nil {
		return nil, ErrMemoryUnavailable
	}
	return s.store.messages.store, nil
}

func (s *Service) Memories(ctx context.Context, owner string, t MemoryTask) (MemoryView, error) {
	var view MemoryView
	m, err := s.memoryStore()
	if err != nil || owner == "" {
		return view, ErrMemoryUnavailable
	}
	if err = m.memoryRead(ctx, m.db, memoryBookKey(owner), &view.MemoryBook); err != nil {
		return MemoryView{}, err
	}
	if t.ID != "" {
		var binding memoryBinding
		if err = m.memoryRead(ctx, m.db, t.key(), &binding); err != nil {
			return MemoryView{}, err
		}
		if binding.Owner != "" && (binding.Owner != owner || binding.Project.Key != t.Project.Key) {
			return MemoryView{}, ErrMemoryUnavailable
		}
		if binding.Owner == "" || binding.Generation != view.Generation {
			binding = memoryBinding{MemorySession: MemorySession{Project: t.Project}}
		}
		binding.Used = slices.DeleteFunc(binding.Used, func(u MemoryUse) bool { return view.find(u.ID) == nil })
		if p := binding.Priority; p != nil {
			item := view.find(p.ID)
			if item == nil || !binding.prioritizes(*item) || !view.canPrioritize(*item, binding.MemorySession, time.Now()) {
				binding.Priority = nil
			}
		}
		view.Session = &binding.MemorySession
	}
	return view, nil
}

// The lock is held only for short SQL document updates. A model request or
// workspace operation must never run in this section.
func (s *Service) updateMemory(ctx context.Context, owner string, t MemoryTask, fn func(*MemoryBook, *memoryBinding) error) error {
	m, err := s.memoryStore()
	if err != nil || owner == "" || (t.ID != "" && !taskOwnsThread(t.ID, t.Thread)) {
		return ErrMemoryUnavailable
	}
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = m.lockMessages(ctx, tx); err != nil {
		return err
	}
	var b MemoryBook
	if err = m.memoryRead(ctx, tx, memoryBookKey(owner), &b); err != nil {
		return err
	}
	before := b.Revision
	var binding *memoryBinding
	if t.ID != "" {
		binding = &memoryBinding{}
		if err = m.memoryRead(ctx, tx, t.key(), binding); err != nil {
			return err
		}
		if binding.Owner == "" {
			binding.Owner = owner
			binding.Project = t.Project
		}
		if binding.Owner != owner || binding.Project.Key != t.Project.Key {
			return ErrMemoryUnavailable
		}
		if binding.Generation != b.Generation {
			binding = &memoryBinding{Generation: b.Generation, Owner: owner, MemorySession: MemorySession{Project: t.Project}}
		}
	}
	if err = fn(&b, binding); err != nil {
		return err
	}
	if b.Revision != before || b.activityChanged {
		if err = m.memoryWrite(ctx, tx, memoryBookKey(owner), b); err != nil {
			return err
		}
	}
	if binding != nil {
		if err = m.memoryWrite(ctx, tx, t.key(), binding); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Service) ChangeMemory(ctx context.Context, owner string, t MemoryTask, c MemoryChange) error {
	// A bookmark may link to the user's own input only. Do not persist any
	// part of that message other than the reviewed text in the editor.
	if c.Message != "" {
		if _, err := s.memoryStore(); err != nil || t.ID == "" || c.ID != "" || c.Suggestion != "" || c.Action != "save" {
			return ErrMemoryInvalid
		}
		row, err := s.store.messages.OperatorMessage(ctx, c.Message)
		if err != nil || row.Task != t.ID || row.Thread != t.Thread || row.State != ServiceOperatorMessageAdmitted {
			return ErrMemorySource
		}
	}
	return s.updateMemory(ctx, owner, t, func(b *MemoryBook, binding *memoryBinding) error {
		var session *MemorySession
		if binding != nil {
			session = &binding.MemorySession
		}
		return b.apply(c, t.ID, session, time.Now())
	})
}

// An intake opt-in only selects this service's own remembered context. The
// second flag is separately required for the extra, billable reflection call.
func (s *Service) BindMemory(ctx context.Context, owner string, t MemoryTask, use, learn bool) error {
	if t.ID == "" {
		return ErrMemoryUnavailable
	}
	return s.updateMemory(ctx, owner, t, func(b *MemoryBook, binding *memoryBinding) error {
		binding.Enabled = use && !b.Paused
		binding.Learn = !b.Paused && learn && b.Automatic
		return nil
	})
}

func (s *Service) memoryContext(ctx context.Context, t MemoryTask) (memoryBinding, MemoryBook, error) {
	var row memoryBinding
	var b MemoryBook
	m, err := s.memoryStore()
	if err != nil || !taskOwnsThread(t.ID, t.Thread) {
		return row, b, ErrMemoryUnavailable
	}
	if err = m.memoryRead(ctx, m.db, t.key(), &row); err != nil || (!row.Enabled && !row.Learn) || row.Owner == "" {
		return row, b, ErrMemoryUnavailable
	}
	err = m.memoryRead(ctx, m.db, memoryBookKey(row.Owner), &b)
	if row.Generation != b.Generation {
		return memoryBinding{}, MemoryBook{}, ErrMemoryUnavailable
	}
	return row, b, err
}

func (s *Service) recordMemoryUse(ctx context.Context, t MemoryTask, binding memoryBinding, items []MemoryItem) {
	// Keep the most recent usage day accurate even for a months-long
	// conversation, without incrementing its count or writing every token.
	now := time.Now().UnixMilli()
	day := (24 * time.Hour).Milliseconds()
	var fresh []MemoryUse
	for _, item := range items {
		if item.LastUsed/day < now/day || !slices.ContainsFunc(binding.Used, func(u MemoryUse) bool { return u.ID == item.ID && u.Version == item.Version }) {
			fresh = append(fresh, MemoryUse{ID: item.ID, Version: item.Version, At: now, Reason: item.match})
		}
	}
	if len(fresh) == 0 {
		return
	}
	t.Project = binding.Project
	_ = s.updateMemory(ctx, binding.Owner, t, func(b *MemoryBook, cur *memoryBinding) error {
		if cur.Generation != binding.Generation || !cur.Enabled || b.Paused {
			return nil
		}
		for _, u := range fresh {
			item := b.find(u.ID)
			if item == nil || item.Version != u.Version || !cur.eligible(*item, time.Now()) {
				continue
			}
			if !slices.ContainsFunc(cur.Used, func(v MemoryUse) bool { return v.ID == u.ID && v.Version == u.Version }) {
				cur.Used = append(cur.Used, u)
				item.Sessions++
				b.activityChanged = true
			}
			if item.LastUsed < u.At {
				item.LastUsed = u.At
				b.activityChanged = true
			}
		}
		cur.Used = slices.DeleteFunc(cur.Used, func(u MemoryUse) bool {
			m := b.find(u.ID)
			return m == nil || m.Version-u.Version > memoryHistory
		})
		return nil
	})
}
