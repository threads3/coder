package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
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
	ProvisionState      string `json:"provision_state,omitempty"`
	ProvisionError      string `json:"provision_error,omitempty"`
}

var (
	errBranchRemoteWorkspace   = errors.New("branch creation requires an active owning worker placement")
	errBranchMigrationActive   = errors.New("branch creation is unavailable while checkout migration is unresolved")
	errBranchNotServiceThread  = errors.New("branch creation requires a shared-SQL service thread")
	errBranchInPlaceWorkspace  = errors.New("branch creation requires an isolated worktree task; in-place workspaces are not supported")
	errBranchSnapshotMissing   = errors.New("this reply does not have a completed-turn file snapshot")
	errBranchSnapshotUnhealthy = errors.New("the completed-turn file snapshot for this reply failed")
	errBranchCreateConcurrent  = errors.New("this exact branch request is already being created; retry after that creation settles")
	errBranchIdentityConflict  = errors.New("deterministic branch task identity conflicts with existing unrelated workspace metadata")
)

// admitRemoteBranchProvision converts one validated browser intent into the
// deterministic shared-SQL worker operation. Exact rows are idempotent; a
// failed row is retried only because this POST is itself the explicit operator
// retry. Retrying after migration may retarget to the source's current active
// placement, while pending/provisioning rows are never duplicated.
func (c serviceControl) admitRemoteBranchProvision(ctx context.Context, sourceTask, sourceThread, boundary, checkpoint, target, newID string) (t3.ServiceProvision, error) {
	spec := t3.ServiceProvisionSpec{
		Version:             1,
		SourceKind:          t3.ServiceProvisionSourceBranch,
		Source:              sourceTask,
		BranchBoundaryEntry: boundary,
		BranchCheckpoint:    checkpoint,
		BranchSourceThread:  sourceThread,
	}
	provision, created, err := c.service.StartRemoteBranchProvision(ctx, newID, target, spec)
	if err != nil {
		return t3.ServiceProvision{}, err
	}
	if created || provision.State == t3.ServiceProvisionPending || provision.State == t3.ServiceProvisionProvisioning || provision.State == t3.ServiceProvisionCompleted {
		return provision, nil
	}
	if provision.State != t3.ServiceProvisionFailed {
		return provision, fmt.Errorf("%w: branch provision is %s", t3.ErrServiceProvisionConflict, provision.State)
	}
	retried, err := c.service.RetryServiceProvisionToTarget(ctx, newID, target)
	if err != nil {
		return provision, err
	}
	return retried, nil
}

func serviceBranchTaskID(sourceTask, boundary, idempotencyKey string) string {
	// Hashing avoids placing operator-controlled text in durable file paths and
	// preserves the lowercase task-ID alphabet.
	seed := sha256.Sum256([]byte("coder-branch-v1\x00" + sourceTask + "\x00" + boundary + "\x00" + idempotencyKey))
	return "task-" + hex.EncodeToString(seed[:12])
}

// writeServiceBranchProvisionResponse reports the authoritative control-plane
// lifecycle without claiming that workspace materialization already happened.
// Thread identity is useful only after completion; before then exposing it as a
// conversation link would invite the console to open a task that does not yet
// exist on the owning worker.
func writeServiceBranchProvisionResponse(w http.ResponseWriter, provision t3.ServiceProvision, sourceTask, sourceThread, boundary, checkpoint string) {
	status := provision.State
	httpStatus := http.StatusAccepted
	branchThread := ""
	if provision.State == t3.ServiceProvisionCompleted {
		status = "existing"
		httpStatus = http.StatusOK
		branchThread = t3.ServiceThreadID(provision.Task)
	}
	writeServiceJSON(w, httpStatus, serviceBranchResponse{
		TaskID:         provision.Task,
		Agent:          provision.Task,
		Thread:         branchThread,
		SourceTaskID:   sourceTask,
		SourceThread:   sourceThread,
		BoundaryEntry:  boundary,
		Checkpoint:     checkpoint,
		Status:         status,
		ProvisionState: provision.State,
		ProvisionError: provision.Error,
	})
}

// createServiceBranchWorkspace performs the worker-local mutation shared by
// synchronous local branch creation and asynchronous remote provisioning. The
// deterministic ID makes same-key retries converge, while the provisioning-
// shaped lock closes the live creation race before workspace.json exists.
// Git refs, SQL thread rows and workspace.json are still separate systems, so
// crash recovery is exact and conservative rather than falsely atomic.
func createServiceBranchWorkspace(ctx context.Context, state string, service *t3.Service, tokenFile string, item workspace.Workspace, thread, boundary string, snapshot t3.ServiceTurnSnapshot, newID string) (workspace.Workspace, string, string, error) {
	creationUnlock, lockErr := workspace.LockProvisioning(ctx, state, newID)
	if lockErr != nil {
		if workspace.LockInUse(lockErr) {
			return workspace.Workspace{}, "", "", errBranchCreateConcurrent
		}
		return workspace.Workspace{}, "", "", fmt.Errorf("lock branch creation: %w", lockErr)
	}
	defer func() { _ = creationUnlock() }()
	return createServiceBranchWorkspaceWithCreationLock(ctx, state, service, tokenFile, item, thread, boundary, snapshot, newID)
}

// createServiceBranchWorkspaceWithCreationLock is the mutation body used by the
// provisioning scanner, which already owns the same deterministic provisioning
// lock as part of claim recovery. It must only be called with that lock held.
func createServiceBranchWorkspaceWithCreationLock(ctx context.Context, state string, service *t3.Service, tokenFile string, item workspace.Workspace, thread, boundary string, snapshot t3.ServiceTurnSnapshot, newID string) (workspace.Workspace, string, string, error) {
	commitRef, indexRef, metaRef, err := t3.CheckpointRefs(snapshot.Checkpoint)
	if err != nil {
		return workspace.Workspace{}, "", "", fmt.Errorf("invalid turn snapshot checkpoint: %w", err)
	}
	refs := []string{commitRef, indexRef, metaRef}
	for _, ref := range refs {
		if err := workspace.MigrationObjectExists(ctx, item.Path, ref); err != nil {
			return workspace.Workspace{}, "", "", fmt.Errorf("turn snapshot checkpoint is not present in the local workspace object store: %w", err)
		}
	}
	newThread := t3.ServiceThreadID(newID)
	if existing, openErr := workspace.Open(ctx, state, newID); openErr == nil {
		if existing.BranchSourceTaskID != item.ID || existing.BranchBoundaryEntry != boundary || existing.Thread != newThread ||
			existing.Checkpoint != snapshot.Checkpoint || existing.Repository != item.Repository || existing.Base != item.Base || existing.InPlace {
			return workspace.Workspace{}, "", "", errBranchIdentityConflict
		}
		return existing, "existing", "", nil
	} else if !errors.Is(openErr, os.ErrNotExist) {
		return workspace.Workspace{}, "", "", fmt.Errorf("existing deterministic branch task is unavailable; not retrying over it: %w", openErr)
	}
	// While holding the deterministic creation lock, a task directory without
	// workspace.json can only be residue from a crashed/interrupted invisible
	// creation. Remove its exact worktree registration before retrying; a live
	// concurrent creator cannot be inside that directory because it would own
	// this lock. Complete threads are recovered inside ForkInputBoundary.
	taskDir, taskDirErr := workspace.TaskDir(state, newID)
	if taskDirErr != nil {
		return workspace.Workspace{}, "", "", fmt.Errorf("resolve branch task directory: %w", taskDirErr)
	}
	if _, statErr := os.Stat(taskDir); statErr == nil {
		if _, recordErr := os.Stat(filepath.Join(taskDir, "workspace.json")); errors.Is(recordErr, os.ErrNotExist) {
			if err := workspace.RemoveWorktreeRegistration(ctx, item.Repository, filepath.Join(taskDir, "worktree")); err != nil {
				return workspace.Workspace{}, "", "", fmt.Errorf("remove interrupted branch worktree registration: %w", err)
			}
			if err := os.RemoveAll(taskDir); err != nil {
				return workspace.Workspace{}, "", "", fmt.Errorf("remove interrupted branch task directory: %w", err)
			}
		} else if recordErr != nil {
			return workspace.Workspace{}, "", "", fmt.Errorf("inspect interrupted branch workspace record: %w", recordErr)
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return workspace.Workspace{}, "", "", fmt.Errorf("inspect interrupted branch task directory: %w", statErr)
	}
	branch, err := workspace.PrepareBranch(ctx, state, item, newID, newThread, func(ctx context.Context, worktree string, draft *workspace.Workspace) error {
		if err := workspace.CopyGitRefs(ctx, item.Path, worktree, refs); err != nil {
			return fmt.Errorf("copy branch checkpoint refs: %w", err)
		}
		if err := t3.UndoCheckpoint(ctx, worktree, snapshot.Checkpoint); err != nil {
			return fmt.Errorf("materialize branch checkpoint: %w", err)
		}
		draft.Checkpoint = snapshot.Checkpoint
		if err := service.ForkInputBoundary(ctx, thread, boundary, newThread, newID, worktree); err != nil {
			return err
		}
		openingText, err := service.ForkOpeningUserText(ctx, newThread)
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
		if err := service.RecordTurnSnapshot(ctx, branchSnapshot); err != nil {
			return fmt.Errorf("record inherited branch snapshot: %w", err)
		}
		// Build the starting file list from the materialized checkout before
		// publishing the workspace. The first preview should not require a
		// paid model turn. Do not copy the parent's later patch or mark its
		// checks as evidence of a run in this branch.
		if _, warning := writeCurrentPatchArtifact(ctx, state, *draft, io.Discard); warning != "" {
			recordServiceArtifactError(state, newID, "patch", errors.New(warning))
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return workspace.Workspace{}, "", "", errBranchCreateConcurrent
		}
		// The workspace record was never published when PrepareBranch fails, so
		// the inherited snapshot row must not make an invisible fork look
		// branchable. The forked thread itself is append-only framework audit
		// history and remains an unreferenced residue by design.
		cleanupCtx, cancelCleanup := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		_ = service.DeleteTurnSnapshot(cleanupCtx, newID, boundary)
		cancelCleanup()
		return workspace.Workspace{}, "", "", fmt.Errorf("create branch task: %w", err)
	}
	// Registration uses ordinary scan-based workspace discovery as its repair
	// path: the periodic scanner will retry because workspace.json is now
	// durable. A duplicate means a scan won the race and is benign. Other errors
	// cannot roll back the already visible branch, so surface them explicitly
	// rather than either hiding them or misreporting the successful mutation as
	// failed.
	registrationWarning := ""
	if exported, exportErr := serviceWorkspaceFor(ctx, state, branch.ID); exportErr != nil {
		registrationWarning = exportErr.Error()
	} else if validateErr := validateDynamicServiceToken(tokenFile, exported); validateErr != nil {
		registrationWarning = validateErr.Error()
	} else if registerErr := service.RegisterWorkspace(exported); registerErr != nil && !errors.Is(registerErr, t3.ErrServiceWorkspaceExists) {
		registrationWarning = registerErr.Error()
	}
	return branch, "created", registrationWarning, nil
}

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
	if migration != nil && migration.State != t3.ServiceMigrationCompleted && migration.State != t3.ServiceMigrationCancelled {
		return errBranchMigrationActive
	}
	if hasAssignment && assignment.State == t3.ServiceWorkerAssignmentActive && assignment.Placement != "" && assignment.Placement != localPlacement {
		return errBranchRemoteWorkspace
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
	remoteInventory := false
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			_ = c.service.SyncRemoteWorkspaces(r.Context())
			remote, ok, remoteErr := c.remoteWorkspace(r.Context(), id)
			if remoteErr != nil {
				writeServiceError(w, http.StatusInternalServerError, fmt.Errorf("discover remote branch source: %w", remoteErr))
				return
			}
			if ok && remote.Name != "" {
				// Heartbeat metadata is sufficient for control-plane admission
				// because it names immutable workspace policy and the routing
				// thread. It is not checkout evidence: the owning worker reopens
				// workspace.json and validates every Git object before mutation.
				item = workspace.Workspace{
					ID:             id,
					Thread:         t3.ServiceWorkspaceRoutingThread(remote.Metadata),
					InPlace:        remote.Metadata[t3.ServiceWorkspaceMetadataInPlace] == "true",
					SessionBackend: remote.Metadata[t3.ServiceWorkspaceMetadataSessionBackend],
				}
				remoteInventory = true
			} else {
				writeServiceError(w, http.StatusNotFound, fmt.Errorf("open task: %w", err))
				return
			}
		} else {
			writeServiceError(w, http.StatusNotFound, fmt.Errorf("open task: %w", err))
			return
		}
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
	controlErr := branchControlBlock(item, assignment, hasAssignment, migration, c.service.ExecutionPlacement())
	remoteControl := errors.Is(controlErr, errBranchRemoteWorkspace)
	if controlErr != nil && !remoteControl {
		writeServiceError(w, http.StatusConflict, controlErr)
		return
	}
	if remoteInventory && !remoteControl {
		// A remote heartbeat without an active remote assignment is only cached
		// display evidence, not a delivery address for new mutation.
		writeServiceError(w, http.StatusConflict, errBranchRemoteWorkspace)
		return
	}
	if err := c.service.CheckStoreConfigCurrent(); err != nil {
		writeServiceError(w, http.StatusConflict, err)
		return
	}
	thread := item.Thread
	if remoteControl {
		authoritativeThread, remoteAuthority, threadErr := c.service.AssignedRemoteWorkspaceRoutingThread(r.Context(), id)
		if threadErr != nil {
			writeServiceError(w, http.StatusConflict, fmt.Errorf("read authoritative remote branch thread: %w", threadErr))
			return
		}
		if !remoteAuthority || authoritativeThread == "" {
			writeServiceError(w, http.StatusConflict, errBranchRemoteWorkspace)
			return
		}
		// A retained source checkout freezes workspace.json at its pre-migration
		// thread. The control-plane request must pin the same active routing
		// thread the operator is reading; otherwise a crafted old-branch reply
		// could be branched even though it is no longer in the visible
		// conversation.
		thread = authoritativeThread
	}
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
	if !remoteControl {
		for _, ref := range refs {
			if err := workspace.MigrationObjectExists(r.Context(), item.Path, ref); err != nil {
				writeServiceError(w, http.StatusConflict, fmt.Errorf("turn snapshot checkpoint is not present in the local workspace object store: %w", err))
				return
			}
		}
	}
	// Branch creation is deliberately cancellation-independent once mutation
	// starts, so a random server-side task ID would make every uncertain network
	// result a duplicate-task trap. The operator/browser supplies a random key
	// for one logical confirmation; the derived task ID makes a same-key retry
	// idempotent while still allowing intentionally separate branches to use
	// separate keys.
	newID := serviceBranchTaskID(id, boundary, idempotencyKey)
	provisionExists := false
	if _, err := c.service.ServiceProvision(r.Context(), newID); err == nil {
		provisionExists = true
	} else if errors.Is(err, t3.ErrServiceProvisionNotFound) {
		provisionExists = false
	} else {
		writeServiceError(w, http.StatusInternalServerError, fmt.Errorf("read deterministic branch provision: %w", err))
		return
	}
	if remoteControl || provisionExists {
		// Once deterministic control evidence exists, it owns the lifecycle for
		// that logical branch mutation even if assignment later moves back to
		// this service. In particular, a cancelled row must stay terminal instead
		// of being bypassed by the synchronous local creation path. Failed rows
		// still use this same POST as their explicit retry edge; pending or
		// in-flight rows are reported rather than duplicated.
		target := c.service.ExecutionPlacement()
		if remoteControl {
			target = assignment.Placement
		}
		provision, provisionErr := c.admitRemoteBranchProvision(r.Context(), id, thread, boundary, snapshot.Checkpoint, target, newID)
		if provisionErr != nil {
			writeServiceError(w, http.StatusConflict, provisionErr)
			return
		}
		writeServiceBranchProvisionResponse(w, provision, id, thread, boundary, snapshot.Checkpoint)
		return
	}
	opCtx, cancelOperation := context.WithTimeout(context.WithoutCancel(r.Context()), 2*time.Minute)
	defer cancelOperation()
	branch, status, registrationWarning, err := createServiceBranchWorkspace(opCtx, c.state, c.service, c.tokenFile, item, thread, boundary, snapshot, newID)
	if err != nil {
		statusCode := http.StatusInternalServerError
		if errors.Is(err, errBranchCreateConcurrent) || errors.Is(err, errBranchIdentityConflict) {
			statusCode = http.StatusConflict
		}
		writeServiceError(w, statusCode, err)
		return
	}
	httpStatus := http.StatusCreated
	if status == "existing" {
		httpStatus = http.StatusOK
	}
	writeServiceJSON(w, httpStatus, serviceBranchResponse{
		TaskID:              branch.ID,
		RegistrationWarning: registrationWarning,
		Agent:               branch.ID,
		Thread:              branch.Thread,
		SourceTaskID:        id,
		SourceThread:        thread,
		BoundaryEntry:       boundary,
		Checkpoint:          snapshot.Checkpoint,
		Workspace:           branch.Path,
		Status:              status,
	})

}
