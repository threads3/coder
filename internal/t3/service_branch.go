package t3

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/threads3/threads3/log"
	"github.com/threads3/threads3/schema"
)

// TurnSnapshotsForTask exposes the product-owned post-turn checkpoint index to
// the console. These rows are eligibility metadata only; branch creation still
// revalidates the exact boundary, checkpoint object and workspace placement.
func (s *Service) TurnSnapshotsForTask(ctx context.Context, task string, limit int) ([]ServiceTurnSnapshot, error) {
	if task == "" {
		return nil, errors.New("service task id is required")
	}
	return s.store.turnSnapshots.List(ctx, task, limit)
}

// TurnSnapshotCheckpointIDs exposes the distinct successful checkpoint IDs for
// migration object transport without making cmd/coder parse snapshot rows or
// infer product table semantics.
func (s *Service) TurnSnapshotCheckpointIDs(ctx context.Context, task string, limit int) ([]string, error) {
	if task == "" {
		return nil, errors.New("service task id is required")
	}
	return s.store.turnSnapshots.CheckpointIDs(ctx, task, limit)
}

// BranchInputBoundaryForReply validates one operator-selected assistant reply
// and returns the immutable input-await entry representing the end of that
// completed turn. The scan is intentionally against the active branch rather
// than raw entry order because forked thread logs are tree structured.
func (s *Service) BranchInputBoundaryForReply(ctx context.Context, thread, replyEntry string) (string, error) {
	return branchInputBoundaryAfterReply(ctx, s.store.Threads, thread, replyEntry)
}

// TurnSnapshot returns the exact snapshot row for one boundary without
// exposing coder's store internals to cmd/coder.
func (s *Service) TurnSnapshot(ctx context.Context, task, boundary string) (ServiceTurnSnapshot, error) {
	return s.store.turnSnapshots.Lookup(ctx, task, boundary)
}

// ForkInputBoundary copies a source thread through one already validated
// agent/input await boundary into a new independent task thread. x/serve's
// generic fork endpoint correctly copies source metadata for same-workspace
// debugging forks; a coder branch is a new workspace agent, so agent and
// workdir must be rebound here before any worker can execute the copy.
func (s *Service) ForkInputBoundary(ctx context.Context, sourceThread, boundary, newThread, newAgent, newWorkdir string) error {
	if sourceThread == "" || boundary == "" || newThread == "" || newAgent == "" || newWorkdir == "" {
		return errors.New("source thread, boundary, new thread, agent and workdir are required")
	}
	src, err := s.store.Threads.Open(ctx, sourceThread, log.ReadOnly)
	if err != nil {
		return err
	}
	defer src.Close()
	all, err := log.All(ctx, src)
	if err != nil {
		return err
	}
	path, err := log.Path(all, src.Leaf())
	if err != nil {
		return err
	}
	validBoundary := false
	boundaryEntries := 0
	for index, entry := range path {
		if entry.ID != boundary {
			continue
		}
		if entry.Type != log.Await.Name() {
			return errors.New("branch fork target is not a durable input boundary")
		}
		data, err := log.Await.Decode(entry)
		if err != nil {
			return err
		}
		if !strings.HasPrefix(data.Key, "agent/input/") {
			return errors.New("branch fork target is not an agent input boundary")
		}
		validBoundary = true
		boundaryEntries = index + 1
		break
	}
	if !validBoundary {
		return errors.New("branch fork target is not on the active branch")
	}
	meta := map[string]string{}
	for key, value := range src.Header().Meta {
		meta[key] = value
	}
	meta["agent"] = newAgent
	meta["thread"] = newThread
	meta["workdir"] = newWorkdir
	fork, err := log.Fork(ctx, s.store.Threads, src, boundary, log.Header{ID: newThread, Meta: meta})
	if errors.Is(err, log.ErrExists) {
		// Coder derives branch thread IDs from an operator idempotency key. A
		// crash can therefore leave an invisible created-but-not-copied thread
		// behind even though workspace.json was never published. Only exact
		// provenance may be recovered: reuse a complete copy, remove the empty
		// unpublication residue and copy again, and fail closed on anything else.
		info, statErr := s.store.Threads.Stat(ctx, newThread)
		if statErr != nil {
			return fmt.Errorf("inspect existing branch conversation: %w", statErr)
		}
		header := info.Header
		if header.Parent != sourceThread || header.ForkedAt != boundary || header.Meta["agent"] != newAgent || header.Meta["thread"] != newThread || header.Meta["workdir"] != newWorkdir {
			return errors.New("existing branch thread has conflicting provenance")
		}
		if info.Entries == int64(boundaryEntries) {
			return nil
		}
		if info.Entries != 0 {
			return fmt.Errorf("existing branch thread has %d entries, want exactly %d copied entries or empty crash residue", info.Entries, boundaryEntries)
		}
		if err := s.store.Threads.Delete(ctx, newThread); err != nil {
			return fmt.Errorf("remove unpublished empty branch thread: %w", err)
		}
		fork, err = log.Fork(ctx, s.store.Threads, src, boundary, log.Header{ID: newThread, Meta: meta})
	}
	if err != nil {
		return fmt.Errorf("fork branch conversation: %w", err)
	}
	return fork.Close()
}

// RecordTurnSnapshot copies validated snapshot metadata for a branch task whose
// worktree was materialized from exactly that checkpoint. This is not a capture
// path for mutable current state; callers must have already made the checkpoint
// bytes and refs present in the target execution domain.
func (s *Service) RecordTurnSnapshot(ctx context.Context, snapshot ServiceTurnSnapshot) error {
	if s == nil || s.store == nil || s.store.turnSnapshots == nil {
		return errors.New("service turn snapshot store is not configured")
	}
	return s.store.turnSnapshots.Record(ctx, snapshot)
}

// ForkOpeningUserText reconstructs the first operator-authored text in a
// forked conversation. Branch tasks intentionally do not create a second
// operator-message admission row for their inherited opening input: doing so
// would look like new executable intent. The forked durable thread is the
// correct read authority for a display title, and this helper returns empty
// for non-fork threads so ordinary intake remains backed by operator-message
// lifecycle metadata.
func (s *Service) ForkOpeningUserText(ctx context.Context, thread string) (string, error) {
	if thread == "" {
		return "", nil
	}
	info, err := s.store.Threads.Stat(ctx, thread)
	if err != nil {
		return "", err
	}
	if info.Header.Parent == "" {
		return "", nil
	}
	h, err := s.store.Threads.Open(ctx, thread, log.ReadOnly)
	if err != nil {
		return "", err
	}
	defer h.Close()
	all, err := log.All(ctx, h)
	if err != nil {
		return "", err
	}
	path, err := log.Path(all, h.Leaf())
	if err != nil {
		return "", err
	}
	for _, entry := range path {
		if entry.Type != log.Message.Name() {
			continue
		}
		message, err := log.Message.Decode(entry)
		if err != nil {
			return "", err
		}
		if message.Role != schema.RoleUser {
			continue
		}
		parts := make([]string, 0, len(message.Content))
		for _, block := range message.Content {
			if block.Type == schema.BlockText && block.Text != "" {
				parts = append(parts, block.Text)
			}
		}
		return strings.Join(parts, "\n"), nil
	}
	return "", nil
}

// DeleteTurnSnapshot is the rollback counterpart of RecordTurnSnapshot for a
// branch workspace that failed before publication. It must not be used once the
// branch task record is visible.
func (s *Service) DeleteTurnSnapshot(ctx context.Context, task, boundary string) error {
	if s == nil || s.store == nil || s.store.turnSnapshots == nil {
		return errors.New("service turn snapshot store is not configured")
	}
	return s.store.turnSnapshots.Delete(ctx, task, boundary)
}
