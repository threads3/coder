package t3

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/threads3/threads3/log"
	codingtools "github.com/threads3/threads3/tools/coding"
	"github.com/threads3/threads3/x/code"
)

// CheckpointRestore describes the completed rollback plus the recovery ref
// captured immediately before it. SafetyCheckpoint is the operator's way back
// to the pre-rollback worktree: restore is destructive by design, so coder
// never performs it without first committing that state into the checkpoint
// ref namespace.
type CheckpointRestore struct {
	Checkpoint       string
	SafetyCheckpoint string
}

var (
	// ErrRestoreNeedsReconciliation marks a destructive rollback blocked by an
	// outcome-unknown durable effect. It is a sentinel because service APIs need
	// to distinguish operator-resolvable conflicts from unexpected filesystem
	// or storage failures without parsing prose.
	ErrRestoreNeedsReconciliation = errors.New("cannot restore while a tool effect requires reconciliation")
	// ErrRestoreAwaitingAnswer marks rollback blocked by a non-input approval or
	// workflow question. Ordinary agent/input waits are intentionally allowed:
	// they mean execution is at a user boundary and cannot currently write.
	ErrRestoreAwaitingAnswer = errors.New("cannot restore while the task is waiting for an answer")
	// ErrRestoreActiveProcesses marks rollback blocked by supervised background
	// shell leases. Those processes are deliberately allowed to outlive the turn
	// that started them, so run/approval state alone cannot prove that nothing
	// will write to the checkout while files are being rolled back.
	ErrRestoreActiveProcesses = errors.New("cannot restore while managed background processes may still write")
	// ErrRestoreCheckpointNotFound marks a well-formed operator checkpoint ID
	// that does not exist in this worktree's per-worktree recovery namespace.
	// It is a client-input error rather than repository corruption: no safety
	// backup or audit entry should be created for a rollback target that never
	// resolved.
	ErrRestoreCheckpointNotFound = errors.New("checkpoint is not present in this workspace")
)

func CreateCheckpoint(ctx context.Context, dir string) (string, error) {
	if err := checkGitEnvironment(); err != nil {
		return "", err
	}
	cp, err := code.CreateCheckpoint(ctx, dir, "before coder task")
	if err != nil {
		return "", err
	}
	return cp.ID, nil
}

// RestoreStoreSource is one additional durable thread backend included in a
// destructive restore preflight. Path is the historical SQLite spelling and is
// opened/closed by RestoreCheckpoint; Store is an already-open caller-owned
// network SQL backend. Store sources are treated as shared service databases
// and are scanned for every thread whose workdir metadata matches the checkout.
type RestoreStoreSource struct {
	Path  string
	Store log.Store
}

// RestoreCheckpoint rolls back a task checkout only after inspecting every
// durable thread backend that could still explain writes to that checkout.
// additionalStores exist for pre-service task records: their original CLI
// history lives in the legacy per-project JSONL store, while any later service
// conversation for the same workspace lives in the shared SQL database. The
// CLI and console pass the service database explicitly so this function does
// not have to infer product state-directory layout from Config. Missing SQLite
// files are skipped because their absence proves no service thread exists;
// present but unreadable/corrupt databases fail closed. Network stores are
// supplied already open so backend configuration and credentials remain owned
// by the product layer.
func RestoreCheckpoint(ctx context.Context, cfg Config, thread, id string, additionalStores ...RestoreStoreSource) (CheckpointRestore, error) {
	return RestoreCheckpointWithHook(ctx, cfg, thread, id, nil, additionalStores...)
}

// RestoreCheckpointOptions is the internal product-controlled form of
// RestoreCheckpoint. SkipThreadStatePreflight is deliberately narrow: ordinary
// operator rollback must keep scanning durable approvals/effects, but migration
// unlock is a reverse recovery to the exact pre-import target state. In that
// case threads belonging to the source execution domain may share the same
// absolute workdir spelling without being endangered by target rollback, and
// any pre-import target-local paused thread is being moved back toward the
// bytes it expected rather than having its own writes discarded.
type RestoreCheckpointOptions struct {
	BeforeUndo               func(context.Context, string) error
	SkipThreadStatePreflight bool
}

// RestoreCheckpointWithHook is RestoreCheckpoint plus one product audit seam.
// beforeUndo runs after the mandatory safety checkpoint exists and before any
// worktree file is rolled back. It receives that checkpoint ID because audit
// artifacts must be keyed to the exact recovery ref, not to a timestamp or a
// checkpoint that might later fail to be created. A hook error aborts before
// mutation; the already-created safety checkpoint is still returned so the
// caller can audit the precise pre-restore state.
func RestoreCheckpointWithHook(ctx context.Context, cfg Config, thread, id string, beforeUndo func(context.Context, string) error, additionalStores ...RestoreStoreSource) (CheckpointRestore, error) {
	return RestoreCheckpointWithHookOptions(ctx, cfg, thread, id, RestoreCheckpointOptions{BeforeUndo: beforeUndo}, additionalStores...)
}

// RestoreCheckpointWithHookOptions implements the audited restore pipeline.
// The thread-state skip is not a general escape hatch: process leases, exact
// checkpoint resolution, mandatory safety checkpoint creation and the audit
// hook all remain mandatory, so only callers that own a migration reverse-recovery
// proof should set it.
func RestoreCheckpointWithHookOptions(ctx context.Context, cfg Config, thread, id string, options RestoreCheckpointOptions, additionalStores ...RestoreStoreSource) (CheckpointRestore, error) {
	// Validate the target before creating the mandatory safety backup. An
	// operator typo or corrupt task record must not add a new checkpoint ref and
	// then fail only inside UndoCheckpoint.
	if len(id) != 24 {
		return CheckpointRestore{}, fmt.Errorf("invalid checkpoint id %q", id)
	}
	if _, err := hex.DecodeString(id); err != nil {
		return CheckpointRestore{}, fmt.Errorf("invalid checkpoint id %q", id)
	}
	if err := checkGitEnvironment(); err != nil {
		return CheckpointRestore{}, err
	}
	// Resolve the exact target in this worktree before opening thread stores or
	// creating the mandatory backup. Checkpoint refs live in Git's per-worktree
	// namespace, so a valid-looking ID copied from another task must be a
	// client-input error here rather than a failed rollback with a misleading
	// recovery checkpoint.
	if _, err := code.LookupCheckpoint(ctx, cfg.Workdir, id); err != nil {
		if errors.Is(err, code.ErrCheckpointNotFound) {
			return CheckpointRestore{}, fmt.Errorf("%w %q", ErrRestoreCheckpointNotFound, id)
		}
		return CheckpointRestore{}, fmt.Errorf("inspect checkpoint %s: %w", id, err)
	}
	store, closeStore, err := configuredThreadStore(ctx, cfg)
	if err != nil {
		return CheckpointRestore{}, err
	}
	if closeStore != nil {
		defer closeStore()
	}
	// Restore must inspect the same backend that execution used. In particular
	// a service-backed task can otherwise appear to have no pending effects in
	// an empty legacy JSONL store, which would make rollback look safer than it
	// actually is.
	env, err := code.Prepare(code.Config{Workdir: cfg.Workdir, ConfigDir: cfg.ConfigDir, ApprovalMode: code.ModeAsk, SessionStore: store})
	if err != nil {
		return CheckpointRestore{}, err
	}
	type storeView struct {
		store  log.Store
		shared bool
		close  func() error
	}
	views := []storeView{{store: env.Store, shared: store != nil}}
	for _, source := range additionalStores {
		if source.Store != nil {
			if source.Path != "" {
				return CheckpointRestore{}, errors.New("restore store source path and object are mutually exclusive")
			}
			views = append(views, storeView{store: source.Store, shared: true})
			continue
		}
		path := source.Path
		if path == "" {
			continue
		}
		if cfg.SessionStorePath != "" && filepath.Clean(path) == filepath.Clean(cfg.SessionStorePath) {
			continue
		}
		if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
			continue
		} else if err != nil {
			return CheckpointRestore{}, fmt.Errorf("inspect additional session store %q: %w", path, err)
		}
		additional, closer, err := openSQLThreadStore(path)
		if err != nil {
			return CheckpointRestore{}, fmt.Errorf("open additional session store %q: %w", path, err)
		}
		views = append(views, storeView{store: additional, shared: true, close: closer.Close})
	}
	for _, view := range views[1:] {
		if view.close != nil {
			defer view.close()
		}
	}
	if !options.SkipThreadStatePreflight {
		var states []threadState
		for _, view := range views {
			viewStates, err := restoreThreadStates(ctx, view.store, cfg.Workdir, thread, view.shared)
			if err != nil {
				return CheckpointRestore{}, err
			}
			states = append(states, viewStates...)
		}
		if err := checkPendingActions(states); err != nil {
			return CheckpointRestore{}, err
		}
	}
	// Managed background commands intentionally survive the durable turn that
	// started them so the operator can inspect or stop them later. A terminal
	// run therefore does not prove the checkout is quiescent. The process scan
	// happens after the durable-thread checks and immediately before rollback;
	// the caller's workspace lock prevents already admitted work from starting
	// a new lease in between. Unknown lease states fail closed inside
	// CountActiveProcesses because a false conflict is recoverable while an
	// unnoticed writer can make rollback partially overwrite live output.
	processCount, err := codingtools.CountActiveProcesses(filepath.Join(env.SessionDir, "processes"))
	if err != nil {
		return CheckpointRestore{}, fmt.Errorf("inspect managed background processes: %w", err)
	}
	if processCount != 0 {
		return CheckpointRestore{}, fmt.Errorf("%w (%d active leases)", ErrRestoreActiveProcesses, processCount)
	}
	// Rollback discards post-checkpoint uncommitted work. Capture that exact
	// worktree first so an operator who restored the wrong checkpoint still has
	// a concrete recovery ref instead of depending on artifact copies or shell
	// history. Creating the backup is mandatory: if Git cannot checkpoint the
	// current state safely, destroying it anyway would violate coder's undo
	// safety contract.
	backup, err := code.CreateCheckpoint(ctx, cfg.Workdir, "before checkpoint restore")
	if err != nil {
		return CheckpointRestore{}, fmt.Errorf("create restore safety checkpoint: %w", err)
	}
	result := CheckpointRestore{Checkpoint: id, SafetyCheckpoint: backup.ID}
	if options.BeforeUndo != nil {
		if err := options.BeforeUndo(ctx, backup.ID); err != nil {
			return result, fmt.Errorf("prepare checkpoint restore audit (pre-restore safety checkpoint %s): %w", backup.ID, err)
		}
	}
	if err := code.UndoCheckpoint(ctx, cfg.Workdir, id); err != nil {
		return result, fmt.Errorf("undo checkpoint %s (pre-restore safety checkpoint %s): %w", id, backup.ID, err)
	}
	return result, nil
}

// restoreThreadStates returns every conversation whose durable workspace
// binding can be endangered by a checkout rollback. Legacy per-project JSONL
// stores are physically single-workspace and historically inspect only the
// recorded active thread. Shared service stores are different: REST can create
// additional threads for the same workspace agent, so inspecting only the CLI
// thread would miss a paused approval whose writes are about to be discarded.
func restoreThreadStates(ctx context.Context, store log.Store, workdir, recorded string, shared bool) ([]threadState, error) {
	threads := []string{recorded}
	if shared {
		infos, err := store.List(ctx)
		if err != nil {
			return nil, err
		}
		seen := map[string]bool{recorded: true}
		for _, info := range infos {
			if seen[info.Header.ID] {
				continue
			}
			wd := info.Header.Meta["workdir"]
			if wd != "" && filepath.Clean(wd) == filepath.Clean(workdir) {
				threads = append(threads, info.Header.ID)
				seen[info.Header.ID] = true
			}
		}
	}
	states := make([]threadState, 0, len(threads))
	for _, id := range threads {
		state, err := readThread(ctx, store, id)
		if err != nil {
			if errors.Is(err, log.ErrNotFound) {
				continue
			}
			return nil, err
		}
		states = append(states, state)
	}
	return states, nil
}

func checkPendingActions(states []threadState) error {
	for _, state := range states {
		if len(state.effects) != 0 {
			return ErrRestoreNeedsReconciliation
		}
		for key := range state.awaits {
			if !strings.HasPrefix(key, "agent/input/") {
				return ErrRestoreAwaitingAnswer
			}
		}
	}
	return nil
}

// CheckProjectIdle checks the durable state that a run summary alone cannot
// prove. The caller holds the workspace lock and separately checks the queue.
func (s *Service) CheckProjectIdle(ctx context.Context, cfg Config, thread string) error {
	states, err := restoreThreadStates(ctx, s.ThreadStore(), cfg.Workdir, thread, true)
	if err != nil {
		return err
	}
	if err = checkPendingActions(states); err != nil {
		return err
	}
	count, err := CountManagedProcesses(ctx, cfg)
	if err != nil {
		return err
	}
	if count != 0 {
		return ErrRestoreActiveProcesses
	}
	return nil
}

func checkGitEnvironment() error {
	for _, key := range []string{"GIT_DIR", "GIT_COMMON_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_PREFIX", "GIT_OBJECT_DIRECTORY"} {
		if os.Getenv(key) != "" {
			return errors.New("checkpoint requires an unmodified Git environment: unset " + key)
		}
	}
	return nil
}

// CheckpointRefs exposes the exact portable refs for host-owned migration
// transport while keeping x/serve and workspace types out of cmd/coder. The
// returned names are commit/index/meta order from x/code.
func CheckpointRefs(id string) (string, string, string, error) {
	return code.CheckpointRefs(id)
}

// UndoCheckpoint applies an already materialized checkpoint without performing
// RestoreCheckpoint's operator-facing preflight. Migration import is one of the
// few legitimate callers: it performs product-level package validation, target
// safety checkpointing and workspace serialization before this raw Git restore.
func UndoCheckpoint(ctx context.Context, dir, id string) error {
	if err := checkGitEnvironment(); err != nil {
		return err
	}
	return code.UndoCheckpoint(ctx, dir, id)
}

// CountManagedProcesses exposes the process-lease preflight without performing
// a restore. Migration package export/import uses it because durable run state
// intentionally does not include supervised background shells that are allowed
// to outlive their originating turn.
func CountManagedProcesses(ctx context.Context, cfg Config) (int, error) {
	store, closeStore, err := configuredThreadStore(ctx, cfg)
	if err != nil {
		return 0, err
	}
	if closeStore != nil {
		defer closeStore()
	}
	env, err := code.Prepare(code.Config{Workdir: cfg.Workdir, ConfigDir: cfg.ConfigDir, ApprovalMode: code.ModeAsk, SessionStore: store})
	if err != nil {
		return 0, err
	}
	return codingtools.CountActiveProcesses(filepath.Join(env.SessionDir, "processes"))
}
