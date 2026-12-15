package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/workspace"
)

type serviceBranchRequest struct {
	EntryID        string `json:"entry_id"`
	IdempotencyKey string `json:"idempotency_key"`
}

type serviceBranchResponse struct {
	TaskID string `json:"task_id"`
	// RegistrationWarning is operational honesty for the narrow non-atomic edge
	// where the branch workspace/thread/checkpoint succeeded but synchronous
	// service discovery did not. The branch remains durable; the scanner can
	// repair registration, and the operator must not be told the mutation itself
	// failed after it has already become visible.
	RegistrationWarning string `json:"registration_warning,omitempty"`
	Agent               string `json:"agent"`
	Thread              string `json:"thread_id"`
	SourceTaskID        string `json:"source_task_id"`
	SourceThread        string `json:"source_thread_id"`
	BoundaryEntry       string `json:"boundary_entry"`
	Checkpoint          string `json:"checkpoint"`
	Workspace           string `json:"workspace"`
	Status              string `json:"status"`
}

var (
	errBranchRemoteWorkspace   = errors.New("branch creation for remote workspaces is not implemented; run it on the owning worker")
	errBranchMigrationActive   = errors.New("branch creation is unavailable while checkout migration is unresolved")
	errBranchNotServiceThread  = errors.New("branch creation requires a shared-SQL service thread")
	errBranchInPlaceWorkspace  = errors.New("branch creation requires an isolated worktree task; in-place workspaces are not supported")
	errBranchSnapshotMissing   = errors.New("this reply does not have a completed-turn file snapshot")
	errBranchSnapshotUnhealthy = errors.New("the completed-turn file snapshot for this reply failed")
)

// branchControlBlock is the pure lifecycle predicate for branch creation. It
// is intentionally narrower than input admission: copying an immutable
// completed-turn snapshot does not require the source task to admit new work,
// but it must not use a retained pre-migration checkout or pretend that SQL
// metadata alone can materialize files for a remote machine.
func branchControlBlock(item workspace.Workspace, assignment t3.ServiceWorkerAssignment, hasAssignment bool, migration *t3.ServiceMigration, localPlacement string) error {
	if item.SessionBackend != workspace.SessionBackendSharedSQL || item.Thread == "" {
		return errBranchNotServiceThread
	}
	if item.InPlace {
		return errBranchInPlaceWorkspace
	}
	if hasAssignment && assignment.State == t3.ServiceWorkerAssignmentActive && assignment.Placement != "" && assignment.Placement != localPlacement {
		return errBranchRemoteWorkspace
	}
	if migration != nil && migration.State != t3.ServiceMigrationCompleted && migration.State != t3.ServiceMigrationCancelled {
		return errBranchMigrationActive
	}
	return nil
}

// branch creates a new independent task from a completed assistant reply. The
// operation intentionally does not use the mutable current checkout as the
// file source: only a checkpoint captured after that exact input boundary is
// honest Manus-style branch state. Validation runs on the request context;
// once Git/SQL mutation starts it becomes cancellation-independent so a closed
// browser tab cannot leave a half-materialized worktree wherever avoidance is
// possible. Git refs, SQL thread rows and workspace.json are still separate
// systems, so process-crash atomicity is documented rather than faked.
func (c serviceControl) branch(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeServiceError(w, http.StatusMethodNotAllowed, errors.New("branch requires POST"))
		return
	}
	var request serviceBranchRequest
	if !decodeServiceJSON(w, r, &request) {
		return
	}
	replyEntry := strings.TrimSpace(request.EntryID)
	if replyEntry == "" || len(replyEntry) > 128 {
		writeServiceError(w, http.StatusBadRequest, errors.New("entry_id is required and must be at most 128 bytes"))
		return
	}
	idempotencyKey := strings.TrimSpace(request.IdempotencyKey)
	if len(idempotencyKey) < 16 || len(idempotencyKey) > 128 || strings.ContainsFunc(idempotencyKey, func(r rune) bool {
		return !(r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r == '-' || r == '_')
	}) {
		writeServiceError(w, http.StatusBadRequest, errors.New("idempotency_key must be 16-128 alphanumeric, hyphen, or underscore characters"))
		return
	}
	id := r.PathValue("id")
	item, err := workspace.Open(r.Context(), c.state, id)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			_ = c.service.SyncRemoteWorkspaces(r.Context())
			if remote, ok, remoteErr := c.remoteWorkspace(r.Context(), id); remoteErr == nil && ok && remote.Name != "" {
				writeServiceError(w, http.StatusConflict, errBranchRemoteWorkspace)
				return
			}
		}
		writeServiceError(w, http.StatusNotFound, fmt.Errorf("open task: %w", err))
		return
	}
	assignment, hasAssignment, err := c.taskAssignment(r.Context(), id)
	if err != nil {
		writeServiceError(w, http.StatusInternalServerError, fmt.Errorf("read branch worker assignment: %w", err))
		return
	}
	migration, err := c.taskMigration(r.Context(), id)
	if err != nil {
		writeServiceError(w, http.StatusInternalServerError, fmt.Errorf("read branch migration state: %w", err))
		return
	}
	if err := branchControlBlock(item, assignment, hasAssignment, migration, c.service.ExecutionPlacement()); err != nil {
		writeServiceError(w, http.StatusConflict, err)
		return
	}
	if err := c.service.CheckStoreConfigCurrent(); err != nil {
		writeServiceError(w, http.StatusConflict, err)
		return
	}
	thread := item.Thread
	boundary, err := c.service.BranchInputBoundaryForReply(r.Context(), thread, replyEntry)
	if err != nil {
		writeServiceError(w, http.StatusConflict, err)
		return
	}
	snapshot, err := c.service.TurnSnapshot(r.Context(), id, boundary)
	if errors.Is(err, t3.ErrServiceTurnSnapshotNotFound) {
		writeServiceError(w, http.StatusConflict, errBranchSnapshotMissing)
		return
	}
	if err != nil {
		writeServiceError(w, http.StatusInternalServerError, fmt.Errorf("read turn snapshot: %w", err))
		return
	}
	// Snapshot.Thread is provenance for the capture thread, not an eligibility
	// constraint. A task-level generic fork copies earlier boundary entries into
	// the new active thread; because the boundary itself was just revalidated on
	// that active branch and the row is keyed by exact task+boundary, the
	// immutable checkpoint remains valid inherited state.
	if snapshot.Error != "" || snapshot.Checkpoint == "" {
		writeServiceError(w, http.StatusConflict, fmt.Errorf("%w: %s", errBranchSnapshotUnhealthy, snapshot.Error))
		return
	}
	commitRef, indexRef, metaRef, err := t3.CheckpointRefs(snapshot.Checkpoint)
	if err != nil {
		writeServiceError(w, http.StatusConflict, fmt.Errorf("invalid turn snapshot checkpoint: %w", err))
		return
	}
	refs := []string{commitRef, indexRef, metaRef}
	for _, ref := range refs {
		if err := workspace.MigrationObjectExists(r.Context(), item.Path, ref); err != nil {
			writeServiceError(w, http.StatusConflict, fmt.Errorf("turn snapshot checkpoint is not present in the local workspace object store: %w", err))
			return
		}
	}
	// Branch creation is deliberately cancellation-independent once mutation
	// starts, so a random server-side task ID would make every uncertain network
	// result a duplicate-task trap. The operator/browser supplies a random key
	// for one logical confirmation; the derived task ID makes a same-key retry
	// idempotent while still allowing intentionally separate branches to use
	// separate keys. Hashing avoids placing operator-controlled text in durable
	// file paths and preserves the lowercase task-ID alphabet.
	seed := sha256.Sum256([]byte("coder-branch-v1\x00" + id + "\x00" + boundary + "\x00" + idempotencyKey))
	newID := "task-" + hex.EncodeToString(seed[:12])
	newThread := t3.ServiceThreadID(newID)
	// A disconnected browser must not abandon a half-materialized checkout, but
	// cancellation independence is not a license for an unbounded Git/SQL
	// critical section. Keep the same bounded shape as artifact capture while
	// leaving enough room for cold object stores and large checkpoints.
	opCtx, cancelOperation := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Minute)
	defer cancelOperation()
	// The deterministic ID makes same-key retries converge, but convergence must
	// not race two live creators. The provisioning-shaped lock is the existing
	// pre-workspace mutex for exactly the period before workspace.json exists.
	creationUnlock, lockErr := workspace.LockProvisioning(opCtx, c.state, newID)
	if lockErr != nil {
		if workspace.LockInUse(lockErr) {
			writeServiceError(w, http.StatusConflict, errors.New("this exact branch request is already being created; retry after that creation settles"))
			return
		}
		writeServiceError(w, http.StatusInternalServerError, fmt.Errorf("lock branch creation: %w", lockErr))
		return
	}
	defer func() { _ = creationUnlock() }()
	if existing, openErr := workspace.Open(opCtx, c.state, newID); openErr == nil {
		if existing.BranchSourceTaskID != id || existing.BranchBoundaryEntry != boundary || existing.Thread != newThread {
			writeServiceError(w, http.StatusConflict, errors.New("deterministic branch task identity conflicts with existing unrelated workspace metadata"))
			return
		}
		writeServiceJSON(w, http.StatusOK, serviceBranchResponse{
			TaskID: existing.ID, Agent: existing.ID, Thread: existing.Thread,
			SourceTaskID: id, SourceThread: thread, BoundaryEntry: boundary,
			Checkpoint: existing.Checkpoint, Workspace: existing.Path,
			Status: "existing",
		})
		return
	} else if !errors.Is(openErr, os.ErrNotExist) {
		writeServiceError(w, http.StatusConflict, fmt.Errorf("existing deterministic branch task is unavailable; not retrying over it: %w", openErr))
		return
	}
	// While holding the deterministic creation lock, a task directory without
	// workspace.json can only be residue from a crashed/interrupted invisible
	// creation. Remove its exact worktree registration before retrying; a live
	// concurrent creator cannot be inside that directory because it would own
	// this lock. Complete threads are recovered inside ForkInputBoundary.
	taskDir, taskDirErr := workspace.TaskDir(c.state, newID)
	if taskDirErr != nil {
		writeServiceError(w, http.StatusInternalServerError, fmt.Errorf("resolve branch task directory: %w", taskDirErr))
		return
	}
	if _, statErr := os.Stat(taskDir); statErr == nil {
		if _, recordErr := os.Stat(filepath.Join(taskDir, "workspace.json")); errors.Is(recordErr, os.ErrNotExist) {
			if err := workspace.RemoveWorktreeRegistration(opCtx, item.Repository, filepath.Join(taskDir, "worktree")); err != nil {
				writeServiceError(w, http.StatusInternalServerError, fmt.Errorf("remove interrupted branch worktree registration: %w", err))
				return
			}
			if err := os.RemoveAll(taskDir); err != nil {
				writeServiceError(w, http.StatusInternalServerError, fmt.Errorf("remove interrupted branch task directory: %w", err))
				return
			}
		} else if recordErr != nil {
			writeServiceError(w, http.StatusInternalServerError, fmt.Errorf("inspect interrupted branch workspace record: %w", recordErr))
			return
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		writeServiceError(w, http.StatusInternalServerError, fmt.Errorf("inspect interrupted branch task directory: %w", statErr))
		return
	}
	branch, err := workspace.PrepareBranch(opCtx, c.state, item, newID, newThread, func(ctx context.Context, worktree string, draft *workspace.Workspace) error {
		if err := workspace.CopyGitRefs(ctx, item.Path, worktree, refs); err != nil {
			return fmt.Errorf("copy branch checkpoint refs: %w", err)
		}
		if err := t3.UndoCheckpoint(ctx, worktree, snapshot.Checkpoint); err != nil {
			return fmt.Errorf("materialize branch checkpoint: %w", err)
		}
		draft.Checkpoint = snapshot.Checkpoint
		if err := c.service.ForkInputBoundary(ctx, thread, boundary, newThread, newID, worktree); err != nil {
			return err
		}
		openingText, err := c.service.ForkOpeningUserText(ctx, newThread)
		if err != nil {
			return fmt.Errorf("read inherited opening input: %w", err)
		}
		draft.OpeningTitle = serviceOpeningTitle(openingText)
		draft.BranchBoundaryEntry = boundary
		// The inherited reply remains branchable inside the new conversation:
		// its initial worktree is exactly this immutable checkpoint and the refs
		// were copied above, so recording the same snapshot for the branch is
		// truthful rather than a UI convenience.
		branchSnapshot := snapshot
		branchSnapshot.Task = newID
		branchSnapshot.Thread = newThread
		if err := c.service.RecordTurnSnapshot(ctx, branchSnapshot); err != nil {
			return fmt.Errorf("record inherited branch snapshot: %w", err)
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			writeServiceError(w, http.StatusConflict, errors.New("this exact branch request is already in progress or was interrupted before publication; retry after the first creation settles"))
			return
		}
		// The workspace record was never published when PrepareBranch fails, so
		// the inherited snapshot row must not make an invisible fork look
		// branchable. The forked thread itself is append-only framework audit
		// history and remains an unreferenced residue by design; use a fresh
		// bounded cleanup context because the mutation deadline may be the very
		// error being handled.
		cleanupCtx, cancelCleanup := context.WithTimeout(context.WithoutCancel(r.Context()), 10*time.Second)
		_ = c.service.DeleteTurnSnapshot(cleanupCtx, newID, boundary)
		cancelCleanup()
		writeServiceError(w, http.StatusInternalServerError, fmt.Errorf("create branch task: %w", err))
		return
	}
	// Registration uses ordinary scan-based workspace discovery as its repair
	// path: the periodic scanner will retry because workspace.json is now
	// durable. A duplicate means a scan won the race and is benign. Other errors
	// cannot roll back the already visible branch, so surface them explicitly
	// rather than either hiding them or misreporting the successful mutation as
	// failed.
	registrationWarning := ""
	if exported, exportErr := serviceWorkspaceFor(opCtx, c.state, branch.ID); exportErr != nil {
		registrationWarning = exportErr.Error()
	} else if validateErr := validateDynamicServiceToken(c.tokenFile, exported); validateErr != nil {
		registrationWarning = validateErr.Error()
	} else if registerErr := c.service.RegisterWorkspace(exported); registerErr != nil && !errors.Is(registerErr, t3.ErrServiceWorkspaceExists) {
		registrationWarning = registerErr.Error()
	}
	writeServiceJSON(w, http.StatusCreated, serviceBranchResponse{
		TaskID:              branch.ID,
		RegistrationWarning: registrationWarning,
		Agent:               branch.ID,
		Thread:              branch.Thread,
		SourceTaskID:        id,
		SourceThread:        thread,
		BoundaryEntry:       boundary,
		Checkpoint:          snapshot.Checkpoint,
		Workspace:           branch.Path,
		Status:              "created",
	})
}
