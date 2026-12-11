package t3

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/threads3/threads3/tool"
	codingtools "github.com/threads3/threads3/tools/coding"
	"github.com/threads3/threads3/x/code"
)

// TestRestoreCheckpointRejectsUnresolvedTargetBeforeBackup covers the operator
// typo/copy-paste boundary that must never reach rollback setup: a well-formed
// checkpoint ID from another task is not present in this worktree, so restore
// must fail before creating even a safety checkpoint. Counting every ref in
// the checkpoint recovery namespace proves the failed validation did not
// silently mutate the namespace it was supposed to protect.
func TestRestoreCheckpointRejectsUnresolvedTargetBeforeBackup(t *testing.T) {
	workdir := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = workdir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return string(out)
	}
	git("init", "-q")
	git("-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "fixture")
	if _, err := CreateCheckpoint(t.Context(), workdir); err != nil {
		t.Fatal(err)
	}
	countCheckpoints := func() int {
		return len(strings.Fields(git("for-each-ref", "--format=%(refname)", "refs/worktree/threads3/checkpoints/")))
	}
	before := countCheckpoints()

	cfg := Config{Workdir: workdir, ConfigDir: t.TempDir(), ApprovalMode: "ask"}
	_, err := RestoreCheckpoint(t.Context(), cfg, "missing-thread", "000000000000000000000000")
	if !errors.Is(err, ErrRestoreCheckpointNotFound) {
		t.Fatalf("unresolved checkpoint restore error = %v", err)
	}
	if after := countCheckpoints(); after != before {
		t.Fatalf("unresolved restore changed checkpoint count from %d to %d", before, after)
	}
}

// TestRestoreCheckpointBlocksManagedBackgroundProcess reproduces the rollback
// hazard unique to supervised background bash: the durable turn can be finished
// while a process it legitimately started continues writing in the worktree.
// Restore must fail closed until that lease is terminal, then become usable
// again instead of treating the lease as permanent corruption.
func TestRestoreCheckpointBlocksManagedBackgroundProcess(t *testing.T) {
	if !codingtools.BackgroundProcessesSupported() {
		t.Skip("managed background processes unsupported")
	}
	workdir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = workdir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	git("init", "-q")
	git("-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "fixture")
	checkpoint, err := CreateCheckpoint(t.Context(), workdir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workdir, "rollback.txt"), []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := Config{Workdir: workdir, ConfigDir: t.TempDir(), ApprovalMode: "ask"}
	env, err := code.Prepare(code.Config{Workdir: workdir, ConfigDir: cfg.ConfigDir, ApprovalMode: code.ModeAsk})
	if err != nil {
		t.Fatal(err)
	}
	processDir := filepath.Join(env.SessionDir, "processes")
	mgr, err := codingtools.NewProcessManager(processDir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = mgr.Close() }()
	if _, _, err := mgr.Starter("run-restore").Start(t.Context(), tool.ProcessSpec{Command: "sleep 30"}); err != nil {
		t.Fatal(err)
	}

	_, err = RestoreCheckpoint(t.Context(), cfg, "missing-thread", checkpoint)
	if !errors.Is(err, ErrRestoreActiveProcesses) {
		t.Fatalf("restore with live background process error = %v", err)
	}
	if _, err := os.Stat(filepath.Join(workdir, "rollback.txt")); err != nil {
		t.Fatalf("blocked restore still mutated worktree: %v", err)
	}

	if err := mgr.Close(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		count, err := codingtools.CountActiveProcesses(processDir)
		if err != nil {
			t.Fatal(err)
		}
		if count == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("background lease remained active after close: count=%d", count)
		}
		time.Sleep(20 * time.Millisecond)
	}
	restored, err := RestoreCheckpoint(t.Context(), cfg, "missing-thread", checkpoint)
	if err != nil {
		t.Fatalf("restore after background process exit: %v", err)
	}
	if restored.Checkpoint != checkpoint || restored.SafetyCheckpoint == "" || restored.SafetyCheckpoint == checkpoint {
		t.Fatalf("unexpected restore result %+v", restored)
	}
	if _, err := os.Stat(filepath.Join(workdir, "rollback.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rollback.txt after restore: %v", err)
	}
	// The backup is a real whole-worktree checkpoint, not merely an audit label:
	// undoing it must bring back the uncommitted file that rollback discarded.
	if err := code.UndoCheckpoint(t.Context(), workdir, restored.SafetyCheckpoint); err != nil {
		t.Fatalf("undo to pre-restore safety checkpoint: %v", err)
	}
	if raw, err := os.ReadFile(filepath.Join(workdir, "rollback.txt")); err != nil || string(raw) != "new" {
		t.Fatalf("safety checkpoint did not recover pre-restore file: %q err=%v", raw, err)
	}
}

// TestRestoreCheckpointPreservesIgnoredGeneratedFile reproduces the restore
// safety hole at the product boundary: an old checkpoint can contain a file as
// ordinary untracked data even though the operator later starts ignoring it.
// The mandatory safety checkpoint cannot contain those ignored current bytes,
// so product rollback must inherit the framework rule that preserves them
// instead of overwriting them with the stale checkpointed copy.
func TestRestoreCheckpointPreservesIgnoredGeneratedFile(t *testing.T) {
	workdir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = workdir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	git("init", "-q")
	if err := os.WriteFile(filepath.Join(workdir, ".gitignore"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", ".gitignore")
	git("-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")
	if err := os.WriteFile(filepath.Join(workdir, "generated.txt"), []byte("checkpoint"), 0o600); err != nil {
		t.Fatal(err)
	}
	checkpoint, err := CreateCheckpoint(t.Context(), workdir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workdir, ".gitignore"), []byte("generated.txt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workdir, "generated.txt"), []byte("current"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("check-ignore", "generated.txt")

	cfg := Config{Workdir: workdir, ConfigDir: t.TempDir(), ApprovalMode: "ask"}
	restored, err := RestoreCheckpoint(t.Context(), cfg, "missing-thread", checkpoint)
	if err != nil {
		t.Fatal(err)
	}
	if restored.SafetyCheckpoint == "" {
		t.Fatal("restore did not report its mandatory safety checkpoint")
	}
	if raw, err := os.ReadFile(filepath.Join(workdir, "generated.txt")); err != nil || string(raw) != "current" {
		t.Fatalf("ignored generated file after restore: %q err=%v", raw, err)
	}
	if raw, err := os.ReadFile(filepath.Join(workdir, ".gitignore")); err != nil || len(raw) != 0 {
		t.Fatalf("ignore rules after restore: %q err=%v", raw, err)
	}
}

// TestRestoreCheckpointHookAbortsBeforeMutation pins the exact ordering needed
// by restore artifact history: the hook must see the real safety checkpoint ID
// and must be able to stop the destructive Undo while that recovery ref remains
// available in the returned result. Without this ordering an audit implementation
// would have to choose between unnamed artifacts and a rollback that had already
// started before its evidence copy ran.
func TestRestoreCheckpointHookAbortsBeforeMutation(t *testing.T) {
	workdir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = workdir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	git("init", "-q")
	git("-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "fixture")
	checkpoint, err := CreateCheckpoint(t.Context(), workdir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workdir, "rollback.txt"), []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	hookErr := errors.New("audit preparation failed")
	var hookSafety string
	restored, err := RestoreCheckpointWithHook(t.Context(), Config{Workdir: workdir, ConfigDir: t.TempDir(), ApprovalMode: "ask"}, "missing-thread", checkpoint, func(_ context.Context, safety string) error {
		hookSafety = safety
		return hookErr
	})
	if !errors.Is(err, hookErr) {
		t.Fatalf("hook restore error = %v", err)
	}
	if restored.SafetyCheckpoint == "" || restored.SafetyCheckpoint != hookSafety {
		t.Fatalf("hook safety mismatch: result %+v hook %q", restored, hookSafety)
	}
	if raw, readErr := os.ReadFile(filepath.Join(workdir, "rollback.txt")); readErr != nil || string(raw) != "new" {
		t.Fatalf("hook-aborted restore mutated file: %q err=%v", raw, readErr)
	}
}
