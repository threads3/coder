package main

import (
	"context"
	"fmt"
	"io"
	"strings"

	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/workspace"
	"github.com/threads3/threads3/log"
)

// taskRestoreResult carries the artifact history collected around the actual
// rollback. The Git safety checkpoint remains the authoritative recovery
// mechanism; these copies are review evidence showing what patch/evidence the
// operator could inspect immediately before and after that rollback.
type taskRestoreResult struct {
	Restore         t3.CheckpointRestore
	Artifacts       map[string]workspace.RestoreArtifactFile
	ArtifactWarning string
	// PostPatchRefreshed tells the console whether the mutable top-level patch
	// artifact is known to describe the post-rollback workspace. It is separate
	// from ArtifactWarning because pre-restore snapshot warnings must not make
	// an accurate post-restore patch look stale.
	PostPatchRefreshed bool
	Err                error
}

// restoreTaskCheckpointWithArtifactHistory is the single product implementation
// used by both the CLI and the service endpoint. Keeping the sequencing here is
// important: a pre-restore patch must be extracted before Undo, the immutable
// copy must be keyed by the exact safety checkpoint created inside the restore
// preflight, and the post-restore patch must be refreshed before it is copied.
// Splitting those steps across CLI/service callers would let one path preserve
// stale bytes while appearing to offer the same audit guarantee.
func restoreTaskCheckpointWithArtifactHistory(ctx context.Context, state string, item workspace.Workspace, target string, stderr io.Writer) taskRestoreResult {
	return restoreTaskCheckpointWithArtifactHistoryOptions(ctx, state, item, target, stderr, taskRestoreOptions{ValidateRouting: true})
}

// taskRestoreOptions separates operator-initiated restore from migration-owned
// recovery. Operator restores need the product routing guard because they are
// outside the migration state machine; migration unlock has already claimed
// the durable recovery row and holds the workspace lock, so re-evaluating that
// guard against a separately opened store would add a second, potentially
// inconsistent control-plane view rather than another safety check.
// SessionStore similarly lets a service worker perform durable-thread
// preflights against the exact process-open shared backend instead of
// accidentally opening an empty SQLite file in distributed test/deployment
// layouts where the shared database is not under the worker's state directory.
type taskRestoreOptions struct {
	ValidateRouting bool
	SessionStore    log.Store
	// SkipThreadStatePreflight is used only by migration-owned reverse recovery.
	// It does not skip process leases, checkpoint resolution, safety capture or
	// artifact preservation; it only suppresses the shared-store approval/effect
	// scan that cannot distinguish same-path source threads from target-local
	// threads in v0's required cross-machine path convention.
	SkipThreadStatePreflight bool
}

func restoreTaskCheckpointWithArtifactHistoryOptions(ctx context.Context, state string, item workspace.Workspace, target string, stderr io.Writer, options taskRestoreOptions) taskRestoreResult {
	out := taskRestoreResult{Artifacts: map[string]workspace.RestoreArtifactFile{}}
	var warnings []string
	addWarning := func(prefix, detail string) {
		if detail != "" {
			warnings = append(warnings, prefix+detail)
		}
	}
	mergeArtifacts := func(files map[string]workspace.RestoreArtifactFile) {
		for key, artifact := range files {
			out.Artifacts[key] = artifact
		}
	}
	if options.ValidateRouting {
		if err := validateLocalWorkspaceRoutingForRestore(ctx, state, item, target); err != nil {
			out.Err = err
			return out
		}
	}
	cfg, err := taskConfig(state, item)
	if err != nil {
		out.Err = err
		return out
	}
	if options.SessionStore != nil {
		// Restore preflight correctness depends on scanning the backend that
		// actually contains service admissions. Injecting the worker's process-open
		// store is therefore stronger than reconstructing a local path/config form,
		// especially when one shared SQL database is outside the worker state dir.
		cfg.SessionStore = options.SessionStore
		cfg.SessionStorePath = ""
		cfg.SessionStoreConfig = nil
	}
	// The hook runs after every durable-thread/process safety check and after
	// the mandatory whole-worktree safety checkpoint exists, but before Undo
	// mutates one byte. It is therefore the only point that can bind artifact
	// bytes to the exact recovery checkpoint ID without risking an unchecked
	// concurrent writer.
	beforeUndo := func(hookCtx context.Context, safety string) error {
		patchPath, patchWarning := writeCurrentPatchArtifact(hookCtx, state, item, stderr)
		addWarning("pre-restore patch artifact unavailable: ", patchWarning)
		// If extraction failed, the mutable top-level patch files may describe an
		// older run rather than the bytes about to be destroyed. Do not freeze
		// those stale bytes as "before" evidence; evidence.json is different
		// because it is explicitly historical execution audit data.
		names := []string{"evidence.json"}
		if patchPath != "" {
			names = append([]string{"patch.diff", "patch.json"}, names...)
		}
		files, snapshotErr := workspace.SnapshotRestoreArtifacts(state, item.ID, safety, workspace.RestoreArtifactBefore, names...)
		mergeArtifacts(files)
		if snapshotErr != nil {
			addWarning("pre-restore artifact snapshot unavailable: ", snapshotErr.Error())
			// Patch extraction itself can be unsupported for a legitimate worktree
			// and must not make rollback impossible. A copy failure is different:
			// coder did have reviewable bytes but could not preserve them before
			// destroying the worktree state they describe. Because the mandatory
			// Git checkpoint already exists and Undo has not started, failing
			// closed here is recoverable and preserves the audit contract.
			return fmt.Errorf("copy pre-restore artifact history: %w", snapshotErr)
		}
		return nil
	}
	additionalStores := []t3.RestoreStoreSource{}
	if options.SessionStore == nil {
		additionalStores = append(additionalStores, t3.RestoreStoreSource{Path: t3.ServiceStorePath(state)})
		storeCfg, err := t3.LoadServiceStoreConfig(state)
		if err != nil {
			out.Err = fmt.Errorf("load service store config for restore preflight: %w", err)
			return out
		}
		if item.SessionBackend != workspace.SessionBackendSharedSQL && storeCfg.Backend != t3.ServiceStoreBackendSQLite {
			// A pre-service record's primary x/code store is its per-project JSONL
			// history. The SQLite path above cannot stand in for a network service
			// backend, so scan the currently configured network database explicitly;
			// otherwise a paused service-only approval would be invisible exactly in
			// the configuration this backend introduced.
			threads, closer, err := t3.OpenServiceThreadStore(ctx, storeCfg, t3.ServiceStorePath(state))
			if err != nil {
				out.Err = fmt.Errorf("open network service store for restore preflight: %w", err)
				return out
			}
			defer closer.Close()
			additionalStores = append(additionalStores, t3.RestoreStoreSource{Store: threads})
		}
	}
	restored, err := t3.RestoreCheckpointWithHookOptions(ctx, cfg, item.Thread, target, t3.RestoreCheckpointOptions{
		BeforeUndo:               beforeUndo,
		SkipThreadStatePreflight: options.SkipThreadStatePreflight,
	}, additionalStores...)
	out.Restore = restored
	out.Err = err
	if err != nil {
		out.ArtifactWarning = strings.Join(warnings, "; ")
		return out
	}
	patchPath, patchWarning := writeCurrentPatchArtifact(ctx, state, item, stderr)
	addWarning("post-restore patch artifact unavailable: ", patchWarning)
	out.PostPatchRefreshed = patchPath != ""
	if patchPath != "" {
		files, snapshotErr := workspace.SnapshotRestoreArtifacts(state, item.ID, restored.SafetyCheckpoint, workspace.RestoreArtifactAfter, "patch.diff", "patch.json")
		mergeArtifacts(files)
		if snapshotErr != nil {
			addWarning("post-restore artifact snapshot unavailable: ", snapshotErr.Error())
		}
	}
	out.ArtifactWarning = strings.Join(warnings, "; ")
	return out
}
