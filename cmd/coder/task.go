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
		return workspace.Cleanup(ctx, state, id)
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
		var err error
		target, err = restoreTargetCheckpoint(state, w, args[2])
		if err != nil {
			return err
		}
	}
	restored, err := t3.RestoreCheckpoint(ctx, taskConfig(state, w), w.Thread, target, t3.ServiceStorePath(state))
	if err != nil {
		if restored.SafetyCheckpoint != "" {
			_ = workspace.AppendRestoreAudit(state, id, workspace.RestoreAuditEntry{
				Checkpoint: target, SafetyCheckpoint: restored.SafetyCheckpoint,
				Status: "failed", Error: err.Error(),
			})
		}
		return err
	}
	// CLI and console restore share the same current-artifact invariant. The
	// rollback has already happened at this point, so artifact failure is a
	// warning rather than a reason to pretend the filesystem operation failed.
	_, artifactWarning := writeCurrentPatchArtifact(ctx, state, w, stderr)
	if err := workspace.AppendRestoreAudit(state, id, workspace.RestoreAuditEntry{
		Checkpoint: target, SafetyCheckpoint: restored.SafetyCheckpoint,
		Status: "restored", ArtifactWarning: artifactWarning,
	}); err != nil {
		fmt.Fprintln(stderr, "coder: restore audit unavailable:", err)
	}
	if _, err := fmt.Fprintf(stdout, "%s\nsafety checkpoint %s\n", target, restored.SafetyCheckpoint); err != nil {
		return err
	}
	return nil
}

// restoreTargetCheckpoint keeps explicit recovery inside the task's audited
// checkpoint graph. The operator may name the original checkpoint or any
// checkpoint that previously participated in this task's restore history
// (including a pre-restore safety checkpoint), but not an arbitrary ref-shaped
// string merely because it happens to exist in the repository.
func restoreTargetCheckpoint(state string, w workspace.Workspace, requested string) (string, error) {
	if requested == w.Checkpoint {
		return requested, nil
	}
	history, err := workspace.ReadRestoreAudit(state, w.ID)
	if err != nil {
		return "", fmt.Errorf("read restore audit before recovery: %w", err)
	}
	for _, entry := range history {
		if requested == entry.Checkpoint || requested == entry.SafetyCheckpoint {
			return requested, nil
		}
	}
	return "", errors.New("checkpoint is not part of this task's restore audit")
}

func taskConfig(state string, w workspace.Workspace) t3.Config {
	cfg := t3.Config{Workdir: w.Path, ConfigDir: filepath.Join(state, "threads3"), Model: w.Model,
		ApprovalMode: w.ApprovalMode, GitCommonDir: w.GitCommonDir, AgentName: w.ID,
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
	if w.SessionBackend == workspace.SessionBackendSharedSQL {
		// Resume and revision processes reopen the same service database rather
		// than inheriting a store object. The backend marker in workspace.json is
		// what prevents a pre-service JSONL thread from being sought in SQL (or a
		// shared SQL thread in the legacy per-project directory).
		cfg.SessionStorePath = t3.ServiceStorePath(state)
	}
	return cfg
}
