package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/workspace"
)

func taskCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) != 0 && args[0] == "revise" {
		return reviseTask(ctx, args[1:], stdout, stderr)
	}
	err := manageTask(ctx, args, stdout, stderr)
	if err != nil {
		return commandError(ctx, stderr, err)
	}
	return 0
}

func manageTask(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	state, err := workspace.StateDir()
	if err != nil {
		return err
	}
	usage := errors.New("usage: coder task list | coder task {open|status|patch|evidence|cleanup} <task-id> | coder task restore <task-id> [checkpoint] | coder task revise <task-id> --prompt <text> [--output text|jsonl] | coder task publish <task-id> --yes [--branch=<name>] [--draft] [--include-evidence] [--update]")
	if len(args) == 1 && args[0] == "list" {
		tasks, err := workspace.List(state)
		if err != nil {
			return err
		}
		return json.NewEncoder(stdout).Encode(tasks)
	}
	if len(args) != 0 && args[0] == "publish" {
		return publishTask(ctx, args[1:], stdout)
	}
	validLen := len(args) == 2 || (len(args) == 3 && args[0] == "restore")
	if !validLen || (args[0] != "open" && args[0] != "status" && args[0] != "patch" && args[0] != "evidence" && args[0] != "restore" && args[0] != "cleanup") {
		return usage
	}
	action, id := args[0], args[1]
	if action == "open" {
		w, err := workspace.Open(ctx, state, id)
		if err != nil {
			return err
		}
		return json.NewEncoder(stdout).Encode(w)
	}
	if action == "status" {
		return taskStatus(ctx, id, stdout)
	}
	if action == "evidence" {
		w, err := workspace.Open(ctx, state, id)
		if err != nil {
			return err
		}
		task, err := workspace.TaskDir(state, w.ID)
		if err != nil {
			return err
		}
		raw, err := os.ReadFile(filepath.Join(task, "evidence.json"))
		if err != nil {
			errorLog := filepath.Join(task, "artifact-errors.jsonl")
			if errors.Is(err, os.ErrNotExist) {
				if diagnostic, readErr := os.ReadFile(errorLog); readErr == nil && len(diagnostic) != 0 {
					return fmt.Errorf("read test evidence artifact: %w; service artifact errors recorded in %s", err, errorLog)
				}
			}
			return fmt.Errorf("read test evidence artifact: %w", err)
		}
		_, err = stdout.Write(raw)
		return err
	}
	unlock, err := workspace.Lock(ctx, state, id)
	if err != nil {
		return err
	}
	defer unlock()
	if action == "cleanup" {
		w, err := workspace.Open(ctx, state, id)
		if err != nil {
			return err
		}
		var retire func(context.Context) error
		if w.SessionBackend == workspace.SessionBackendSharedSQL {
			// The tombstone is useful only when it is written to the same database
			// that admitted the task. workspace.json deliberately stores only the
			// non-secret endpoint, while the DSN remains in the protected current
			// config; if that endpoint no longer matches, cleanup must fail closed
			// rather than retire a row in a replacement database and then delete
			// the metadata needed to diagnose the original store.
			if _, err := taskConfigWithStoreValidation(state, w, true); err != nil {
				return fmt.Errorf("validate task service store before assignment retirement: %w", err)
			}
			retire = func(ctx context.Context) error {
				store, err := t3.OpenServiceStoreForState(ctx, state)
				if err != nil {
					return fmt.Errorf("open service store for assignment retirement: %w", err)
				}
				migration, migrationErr := store.ServiceMigration(ctx, id)
				if migrationErr == nil && migration.State != t3.ServiceMigrationCompleted && migration.State != t3.ServiceMigrationCancelled {
					_ = store.Close()
					return fmt.Errorf("%w: checkout migration is %s", t3.ErrServiceMigrationConflict, migration.State)
				}
				if migrationErr != nil && !errors.Is(migrationErr, t3.ErrServiceMigrationNotFound) {
					_ = store.Close()
					return fmt.Errorf("inspect checkout migration before cleanup: %w", migrationErr)
				}
				assignment, assignmentErr := t3.ReadStoreWorkerAssignment(ctx, store, id)
				if assignmentErr != nil && !errors.Is(assignmentErr, t3.ErrServiceWorkerAssignmentNotFound) {
					_ = store.Close()
					return fmt.Errorf("inspect current worker assignment before cleanup: %w", assignmentErr)
				}
				foreignAssignment := assignmentErr == nil && assignment.Placement != "" && assignment.Placement != store.ExecutionPlacement() &&
					(assignment.State == t3.ServiceWorkerAssignmentActive || assignment.State == t3.ServiceWorkerAssignmentMigrating)
				if foreignAssignment {
					// Migration/reinstatement moves task-scoped routing authority,
					// while checkout cleanup is filesystem-local. Removing a copy that
					// is not the current assignment placement must not revoke live
					// routing merely because both scans reuse the same task identity.
					// Terminal migration rows are history and cannot make this decision.
					_ = store.Close()
					return nil
				}
				_, revokeErr := t3.RevokeStoreWorkerAssignment(ctx, store, id)
				closeErr := store.Close()
				if err := errors.Join(revokeErr, closeErr); err != nil {
					return fmt.Errorf("retire durable worker assignment before cleanup: %w", err)
				}
				return nil
			}
		}
		beforeDelete := func(ctx context.Context) error {
			// Stable scratch is rebuildable cache state, but it is still host
			// disk consumption. Remove it before the worktree disappears because
			// x/code needs the canonical project path to derive the cache root.
			// Do this before assignment retirement: if retirement fails, losing
			// only the rebuildable cache leaves the task less optimized but still
			// correct, whereas a retired-but-not-deleted task is a routing state
			// the operator must explicitly recover.
			cfg, err := taskConfigWithStoreValidation(state, w, false)
			if err != nil {
				return fmt.Errorf("reconstruct task config before stable scratch cleanup: %w", err)
			}
			if err := t3.RemoveStableScratch(cfg); err != nil {
				return fmt.Errorf("remove stable task scratch before cleanup: %w", err)
			}
			if retire != nil {
				return retire(ctx)
			}
			return nil
		}
		return workspace.CleanupWithHook(ctx, state, id, beforeDelete)
	}
	if action == "patch" {
		w, err := workspace.Open(ctx, state, id)
		if err != nil {
			return err
		}
		artifact, err := workspace.WritePatchArtifact(ctx, state, w)
		if err != nil {
			return err
		}
		if len(artifact.ExcludedFiles) != 0 {
			fmt.Fprintf(stderr, "coder: omitted %d generated dependency files from patch; see %s\n", len(artifact.ExcludedFiles), artifact.MetadataPath)
		}
		patch, err := os.ReadFile(artifact.Path)
		if err != nil {
			return err
		}
		_, err = stdout.Write(patch)
		return err
	}
	w, err := workspace.Open(ctx, state, id)
	if err != nil {
		return err
	}
	if w.InPlace || w.Checkpoint == "" || w.Thread == "" {
		return errors.New("task restore requires an isolated worktree and a recorded checkpoint")
	}
	target := w.Checkpoint
	if len(args) == 3 {
		// The checkpoint ID is explicit operator input, not something the audit
		// needs to authorize. Restricting recovery to audited IDs would make the
		// backup useless exactly when a crash or audit-write failure lost the
		// entry; UndoCheckpoint still validates the ID and ref before mutation.
		target = args[2]
	}
	restore := restoreTaskCheckpointWithArtifactHistory(ctx, state, w, target, stderr)
	if restore.ArtifactWarning != "" {
		// Artifact history failures are otherwise recorded only in audit JSON or
		// the service response. A CLI operator must see them immediately: a
		// pre-restore copy failure is the reason rollback refused to start, while
		// a post-restore warning means supplemental review evidence was lost after
		// the filesystem operation had already completed.
		fmt.Fprintln(stderr, "coder: restore artifact warning:", restore.ArtifactWarning)
	}
	if restore.Err != nil {
		if restore.Restore.SafetyCheckpoint != "" {
			_ = workspace.AppendRestoreAudit(state, id, workspace.RestoreAuditEntry{
				Checkpoint: target, SafetyCheckpoint: restore.Restore.SafetyCheckpoint,
				Status: "failed", Error: restore.Err.Error(), ArtifactWarning: restore.ArtifactWarning,
				Artifacts: restore.Artifacts,
			})
		}
		return restore.Err
	}
	if err := workspace.AppendRestoreAudit(state, id, workspace.RestoreAuditEntry{
		Checkpoint: target, SafetyCheckpoint: restore.Restore.SafetyCheckpoint,
		Status: "restored", ArtifactWarning: restore.ArtifactWarning,
		Artifacts: restore.Artifacts,
	}); err != nil {
		fmt.Fprintln(stderr, "coder: restore audit unavailable:", err)
	}
	if _, err := fmt.Fprintf(stdout, "%s\nsafety checkpoint %s\n", target, restore.Restore.SafetyCheckpoint); err != nil {
		return err
	}
	return nil
}

func taskConfig(state string, w workspace.Workspace) (t3.Config, error) {
	return taskConfigWithStoreValidation(state, w, true)
}

// taskConfigWithStoreValidation reconstructs one task either for a standalone
// process that will itself open the configured store (validateStore=true) or
// for a service worker that will receive the process-open store object
// (validateStore=false). The second mode deliberately ignores the current
// service-store file: rows already admitted to a worker process must drain on
// that process-old backend even if credentials or endpoints rotate mid-run.
// Registration remains responsible for rejecting not-yet-registered records
// whose launch metadata belongs to the rotated configuration.
func taskConfigWithStoreValidation(state string, w workspace.Workspace, validateStore bool) (t3.Config, error) {
	cfg := t3.Config{Workdir: w.Path, ConfigDir: filepath.Join(state, "threads3"), Model: w.Model,
		ApprovalMode: w.ApprovalMode, GitCommonDir: w.GitCommonDir, AgentName: w.ID,
		// The task ID is the stable execution-domain key for rebuildable shell
		// scratch. x/code scopes it further by project and config directory.
		// coder's workspace lock serializes foreground invocations in one local
		// checkout; managed background commands may still overlap a later turn by
		// design, so this key deliberately shares only rebuildable cache state and
		// never correctness or user-data authority.
		StableScratchKey: w.ID, EmptyWorkspace: w.EmptyWorkspace,
		Budget: t3.Budget{
			MaxTurns:        w.BudgetMaxTurns,
			MaxInputTokens:  w.BudgetMaxInputTokens,
			MaxOutputTokens: w.BudgetMaxOutputTokens,
			MaxDuration:     w.BudgetMaxDuration,
			MaxCostUSD:      w.BudgetMaxCostUSD,
		},
		// Copy the task-owned slice into every reconstructed adapter config. The
		// adapter also copies it, but keeping this boundary clean prevents a
		// resumed process from sharing mutable backing arrays across workspaces.
		FallbackModels:   append([]string(nil), w.FallbackModels...),
		SandboxNetwork:   w.SandboxNetwork,
		SandboxReadRoots: append([]string(nil), w.SandboxReadRoots...),
		Policy:           append(json.RawMessage(nil), w.Policy...)}
	if w.SessionBackend == workspace.SessionBackendSharedSQL && validateStore {
		// Resume and revision processes reopen the same service backend rather
		// than inheriting a store object. The backend marker in workspace.json is
		// what prevents a pre-service JSONL thread from being sought in SQL (or a
		// shared SQL thread in the legacy per-project directory). The network DSN
		// itself stays in the protected fixed service-store.json instead of being
		// copied into task metadata.
		storeCfg, err := t3.LoadServiceStoreConfig(state)
		if err != nil {
			return t3.Config{}, err
		}
		// Records written before backend selection existed are SQLite because
		// that was the only shared-sql implementation. Once a network backend
		// exists, silently following a changed operator config would make the
		// thread look empty rather than reporting the real migration mistake.
		recordedBackend := w.SessionStoreBackend
		if recordedBackend == "" {
			recordedBackend = t3.ServiceStoreBackendSQLite
		}
		if recordedBackend != storeCfg.Backend {
			return t3.Config{}, fmt.Errorf("task uses %s service store but current backend is %s; backend migration is not supported", recordedBackend, storeCfg.Backend)
		}
		currentEndpoint, err := t3.ServiceStoreEndpoint(storeCfg)
		if err != nil {
			return t3.Config{}, err
		}
		if recordedBackend != t3.ServiceStoreBackendSQLite {
			// Password-only rotation keeps the same logical endpoint and may
			// proceed after service restart. A changed host/socket/database or
			// PostgreSQL search_path is a different store for the unqualified
			// log/queue tables, so opening it would look like missing history
			// rather than the migration mistake it is.
			if w.SessionStoreEndpoint == "" || w.SessionStoreEndpoint != currentEndpoint {
				return t3.Config{}, fmt.Errorf("task uses a different %s service store endpoint; backend migration is not supported", recordedBackend)
			}
		}
		cfg.ExpectedServiceStoreFingerprint = t3.ServiceStoreFingerprint(storeCfg, t3.ServiceStorePath(state))
		if storeCfg.Backend == t3.ServiceStoreBackendSQLite {
			cfg.SessionStorePath = t3.ServiceStorePath(state)
		} else {
			cfg.SessionStoreConfig = &storeCfg
		}
	}
	return cfg, nil
}
