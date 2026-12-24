package t3

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/threads3/threads3/log"
	"github.com/threads3/threads3/schema"
)

// A fork copies the path to an input boundary. It does not copy the parent's
// queue, and a later parent submission can never join the inherited history.
// Cache only the immutable receipt IDs, never prompt text or queue state.
type forkReceiptKey struct {
	thread, parent, boundary string
	created                  time.Time
}

type forkReceiptCache struct {
	sync.Mutex
	entries map[forkReceiptKey][]string
}

const maxForkReceipts = 200

// ForkOperatorMessages resolves the operator-authored text for the exact
// inherited prefix. A child can be viewed on a different worker from its
// parent, so this read follows durable log provenance, not local checkouts.
func (s *Service) ForkOperatorMessages(ctx context.Context, thread, source, boundary string) ([]ServiceOperatorMessage, error) {
	if thread == "" || source == "" || boundary == "" {
		return nil, nil
	}
	info, err := s.store.Threads.Stat(ctx, thread)
	if err != nil {
		return nil, err
	}
	parent := info.Header.Parent
	if info.Header.ForkedAt != boundary || !taskOwnsThread(source, parent) {
		return nil, errors.New("fork provenance does not match task")
	}
	ids, err := s.forkReceiptIDs(ctx, forkReceiptKey{thread, parent, boundary, info.Header.Created})
	if err != nil || len(ids) == 0 {
		return nil, err
	}
	// Accept only rows owned by an actual ancestor. A nested fork may
	// contain the original prompt as well as the intervening revisions.
	ancestors := make(map[string]bool)
	for parent != "" && !ancestors[parent] && len(ancestors) < 8 {
		ancestors[parent] = true
		ancestor, err := s.store.Threads.Stat(ctx, parent)
		if err != nil {
			break
		}
		parent = ancestor.Header.Parent
	}
	return s.store.messages.forkMessages(ctx, ids, ancestors)
}

func taskOwnsThread(task, thread string) bool {
	root := ServiceThreadID(task)
	return thread == root || strings.HasPrefix(thread, root+"/")
}

func (s *Service) forkReceiptIDs(ctx context.Context, key forkReceiptKey) ([]string, error) {
	cache := &s.forkReceipts
	cache.Lock()
	ids, ok := cache.entries[key]
	cache.Unlock()
	if ok {
		return ids, nil
	}

	h, err := s.store.Threads.Open(ctx, key.thread, log.ReadOnly)
	if err != nil {
		return nil, err
	}
	defer h.Close()
	header := h.Header()
	if header.Parent != key.parent || header.ForkedAt != key.boundary || !header.Created.Equal(key.created) {
		return nil, errors.New("fork identity changed during read")
	}
	ids, err = readForkReceipts(ctx, h, key.boundary)
	if err != nil {
		return nil, err
	}
	cache.Lock()
	if cache.entries == nil || len(cache.entries) >= 32 {
		cache.entries = make(map[forkReceiptKey][]string)
	}
	cache.entries[key] = ids
	cache.Unlock()
	return ids, nil
}

func readForkReceipts(ctx context.Context, h log.Handle, boundary string) ([]string, error) {
	// log.Fork writes the single inherited path, with original entry IDs,
	// as a contiguous prefix. Stop at that boundary even after the child
	// has accumulated more turns. Never infer membership from timestamps.
	var ids []string
	seen := make(map[string]bool)
	var previous string
	for from := int64(0); ; {
		batch, err := h.Read(ctx, from, 128)
		if err != nil {
			return nil, err
		}
		if len(batch) == 0 {
			return nil, errors.New("missing inherited input boundary")
		}
		for _, entry := range batch {
			if entry.Parent != previous {
				return nil, errors.New("discontinuous inherited conversation")
			}
			if entry.ID == boundary {
				data, err := log.Await.Decode(entry)
				if err != nil || !strings.HasPrefix(data.Key, "agent/input/") {
					return nil, errors.New("invalid inherited input boundary")
				}
				return ids, nil
			}
			previous = entry.ID
			id := forkReceipt(entry)
			if id != "" && !seen[id] {
				ids = append(ids, id)
				seen[id] = true
				if len(ids) > maxForkReceipts {
					delete(seen, ids[0])
					ids = ids[1:]
				}
			}
		}
		from += int64(len(batch))
	}
}

func forkReceipt(e log.Entry) string {
	var key string
	switch e.Type {
	case log.Message.Name(), "agent.inbox":
		var message struct {
			ID   string      `json:"id"`
			Role schema.Role `json:"role"`
		}
		if json.Unmarshal(e.Data, &message) != nil || message.Role != schema.RoleUser {
			return ""
		}
		key = message.ID
	case "agent/input":
		var receipt struct {
			Key string `json:"key"`
		}
		if json.Unmarshal(e.Data, &receipt) != nil {
			return ""
		}
		key = receipt.Key
	}
	id, ok := strings.CutPrefix(key, "operator-message/")
	if !ok || validateServiceMigrationKey("message id", id) != nil {
		return ""
	}
	return id
}

func (s *ServiceOperatorMessageStore) forkMessages(ctx context.Context, ids []string, ancestors map[string]bool) ([]ServiceOperatorMessage, error) {
	// Fetch the bounded set by ID. Looking up a parent's latest 200 rows
	// would eventually evict earlier prompts still referenced by this fork.
	args := s.store.eqArgs(s.store.scope)
	for _, id := range ids {
		args = append(args, id)
	}
	slots := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	query := serviceOperatorMessageSelect + " WHERE " + s.store.eq("scope") +
		" AND message_id IN (" + slots + ") ORDER BY message_seq"
	rows, err := s.store.db.QueryContext(ctx, s.store.query(query), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ServiceOperatorMessage
	for rows.Next() {
		row, err := scanServiceOperatorMessage(rows)
		if err != nil {
			return nil, err
		}
		if ancestors[row.Thread] && taskOwnsThread(row.Task, row.Thread) {
			out = append(out, row)
		}
	}
	return out, rows.Err()
}
