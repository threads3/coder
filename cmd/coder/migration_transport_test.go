package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/workspace"
	"github.com/threads3/threads3/log"
	"github.com/threads3/threads3/schema"
)

func migrationTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	// Hosted CI images intentionally have no interactive Git identity. The
	// fixture nevertheless creates real publication-recovery commits with
	// commit-tree, so pin a deterministic in-process identity rather than
	// depending on or mutating the runner's global Git configuration.
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Coder Test",
		"GIT_AUTHOR_EMAIL=coder@test.invalid",
		"GIT_COMMITTER_NAME=Coder Test",
		"GIT_COMMITTER_EMAIL=coder@test.invalid",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func waitForMigrationCondition(t *testing.T, text string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", text)
}

// TestServiceCheckoutMigrationTransportEndToEnd exercises the complete durable
// workflow without model execution: control-plane hold, source package export,
// target package import, routing completion and preservation of target-local
// workspace metadata. The two execution domains deliberately use distinct
// SQLite placement identities over one shared database file; SQLite is still
// not presented as a cross-machine network store, but it gives the test the
// same compare-and-swap backend semantics as PostgreSQL/MySQL.
func TestServiceCheckoutMigrationTransportEndToEnd(t *testing.T) {
	ctx := context.Background()
	root := coderTestRoot(t)
	sourceRepo := filepath.Join(root, "source-repo")
	if err := os.Mkdir(sourceRepo, 0o700); err != nil {
		t.Fatal(err)
	}
	migrationTestGit(t, sourceRepo, "init", "-q")
	if err := os.WriteFile(filepath.Join(sourceRepo, "sample.txt"), []byte("original\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	migrationTestGit(t, sourceRepo, "add", "sample.txt")
	migrationTestGit(t, sourceRepo, "-c", "user.name=Coder Test", "-c", "user.email=coder@test.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")
	baseTree := migrationTestGit(t, sourceRepo, "rev-parse", "HEAD^{tree}")
	publishedCommit := migrationTestGit(t, sourceRepo, "commit-tree", baseTree, "-p", "HEAD", "-m", "reviewed publication")
	pendingCommit := migrationTestGit(t, sourceRepo, "commit-tree", baseTree, "-p", publishedCommit, "-m", "interrupted publication update")

	sourceState := filepath.Join(root, "source-state")
	targetState := filepath.Join(root, "target-state")
	sourceWorkspace, err := workspace.Prepare(ctx, sourceRepo, sourceState, false)
	if err != nil {
		t.Fatal(err)
	}
	sourceWorkspace.Thread = t3.ServiceThreadID(sourceWorkspace.ID) + "-branch-source"
	sourceWorkspace.SessionBackend = workspace.SessionBackendSharedSQL
	sourceWorkspace.SessionStoreBackend = t3.ServiceStoreBackendSQLite
	sourceWorkspace.Model = "test-model"
	sourceWorkspace.ApprovalMode = "auto"
	sourceWorkspace.Checkpoint = "aaaaaaaaaaaaaaaaaaaaaaaa"
	sourceWorkspace.PublishedURL = "https://example.invalid/review"
	sourceWorkspace.PublishedBranch = "coder/publication/test"
	sourceWorkspace.PublishedCommit = publishedCommit
	sourceWorkspace.PublishPendingCommits = []string{pendingCommit}
	sourceWorkspace.PublishUpdatedAt = time.Unix(1730000100, 0).UTC()
	sourceWorkspace.PublishedAt = time.Unix(1730000000, 0).UTC()
	if err := sourceWorkspace.Save(sourceState); err != nil {
		t.Fatal(err)
	}

	// Clone only the base repository. The migration bundle must supply the
	// checkpoint objects for source edits rather than relying on target-local
	// object sharing or an ordinary remote fetch.
	targetRepo := filepath.Join(root, "target-repo")
	migrationTestGit(t, root, "clone", "-q", sourceRepo, targetRepo)
	targetPath := filepath.Join(targetState, "tasks", sourceWorkspace.ID, "worktree")
	if err := os.MkdirAll(filepath.Dir(targetPath), 0o700); err != nil {
		t.Fatal(err)
	}
	migrationTestGit(t, targetRepo, "worktree", "add", "--detach", targetPath, sourceWorkspace.Base)
	targetWorkspace := sourceWorkspace
	targetWorkspace.Repository = targetRepo
	targetWorkspace.Path = targetPath
	targetWorkspace.GitCommonDir = migrationTestGit(t, targetPath, "rev-parse", "--path-format=absolute", "--git-common-dir")
	targetWorkspace.Checkpoint = "bbbbbbbbbbbbbbbbbbbbbbbb"
	// Scan copies can predate operator-mutable session state. Migration must
	// transport the source's current thread/approval mode rather than failing
	// merely because this target record is stale.
	targetWorkspace.Thread = sourceWorkspace.Thread + "-stale"
	targetWorkspace.ApprovalMode = "plan"
	targetWorkspace.PublishedURL = ""
	targetWorkspace.PublishedBranch = ""
	targetWorkspace.PublishedCommit = ""
	targetWorkspace.PublishPendingCommits = []string{"stale"}
	targetWorkspace.PublishedAt = time.Time{}
	targetWorkspace.PublishUpdatedAt = time.Time{}
	if err := os.MkdirAll(filepath.Join(targetState, "tasks", targetWorkspace.ID), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := targetWorkspace.Save(targetState); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(sourceWorkspace.Path, "sample.txt"), []byte("migrated\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sourceWorkspace.Path, "untracked.txt"), []byte("carried\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(targetPath, "sample.txt"), []byte("target-local-divergence\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	sourceTaskDir := filepath.Join(sourceState, "tasks", sourceWorkspace.ID)
	targetTaskDir := filepath.Join(targetState, "tasks", sourceWorkspace.ID)
	if err := os.WriteFile(filepath.Join(targetTaskDir, "evidence.json"), []byte("stale target evidence\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	staleRestoreDir := filepath.Join(targetTaskDir, workspace.RestoreArtifactDirectory, "bbbbbbbbbbbbbbbbbbbbbbbb", workspace.RestoreArtifactBefore)
	if err := os.MkdirAll(staleRestoreDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staleRestoreDir, "patch.diff"), []byte("stale restore artifact\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(targetTaskDir, "restore-history.jsonl"), []byte(`{"time":"2026-01-01T00:00:00Z","checkpoint":"cccccccccccccccccccccccc","safety_checkpoint":"dddddddddddddddddddddddd","status":"restored"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	historicalCheckpoint, err := t3.CreateCheckpoint(ctx, sourceWorkspace.Path)
	if err != nil {
		t.Fatal(err)
	}
	historicalSafety, err := t3.CreateCheckpoint(ctx, sourceWorkspace.Path)
	if err != nil {
		t.Fatal(err)
	}
	turnSnapshotCheckpoint, err := t3.CreateCheckpoint(ctx, sourceWorkspace.Path)
	if err != nil {
		t.Fatal(err)
	}
	turnCommitRef, turnIndexRef, turnMetaRef, err := t3.CheckpointRefs(turnSnapshotCheckpoint)
	if err != nil {
		t.Fatal(err)
	}
	// The target repository was cloned before this checkpoint existed. If the
	// ref is already visible there, the test would stop proving object transport
	// and merely observe same-machine fixture sharing.
	if err := workspace.MigrationObjectExists(ctx, targetPath, turnCommitRef); err == nil {
		t.Fatal("target fixture unexpectedly already contains the turn snapshot checkpoint ref")
	}
	if err := os.WriteFile(filepath.Join(sourceTaskDir, "patch.diff"), []byte("diff evidence\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	history := fmt.Sprintf(`{"time":"2025-01-01T00:00:00Z","checkpoint":%q,"safety_checkpoint":%q,"status":"restored"}`+"\n", historicalCheckpoint, historicalSafety)
	if err := os.WriteFile(filepath.Join(sourceTaskDir, "restore-history.jsonl"), []byte(history), 0o600); err != nil {
		t.Fatal(err)
	}
	restoreDir := filepath.Join(sourceTaskDir, workspace.RestoreArtifactDirectory, historicalSafety, workspace.RestoreArtifactBefore)
	if err := os.MkdirAll(restoreDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(restoreDir, "patch.diff"), []byte("immutable rollback diff\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	dbPath := filepath.Join(root, "service.db")
	openStore := func(identity string) *t3.ServiceStore {
		t.Helper()
		identityDir := filepath.Join(root, identity)
		if err := os.MkdirAll(identityDir, 0o700); err != nil {
			t.Fatal(err)
		}
		store, err := t3.OpenServiceStoreWithPlacementIdentity(dbPath, identityDir)
		if err != nil {
			t.Fatal(err)
		}
		return store
	}
	newService := func(store *t3.ServiceStore, disableWorkers bool) *t3.Service {
		t.Helper()
		cfg := t3.ServiceConfig{Store: store, DisableWorkers: disableWorkers, Token: "test-token", WorkerHeartbeatInterval: 20 * time.Millisecond}
		if !disableWorkers {
			cfg.Workers = 1
		}
		service, err := t3.NewService(cfg, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = service.Close() })
		return service
	}
	sourceStore := openStore("source-identity")
	// Seed one completed assistant reply at a real input boundary before the
	// migration. The branch snapshot row below points at that exact boundary,
	// making the later target-side branch API call depend on transported Git
	// refs rather than merely on shared SQL metadata.
	threadHandle, err := sourceStore.Threads.Create(ctx, log.Header{ID: sourceWorkspace.Thread, Meta: map[string]string{
		"agent": sourceWorkspace.ID, "thread": sourceWorkspace.Thread,
	}})
	if err != nil {
		t.Fatal(err)
	}
	userEntry, err := log.Message.New(schema.Message{Role: schema.RoleUser, Content: []schema.Block{{Type: schema.BlockText, Text: "migration opening input"}}})
	if err != nil {
		t.Fatal(err)
	}
	assistantEntry, err := log.Message.New(schema.Message{Role: schema.RoleAssistant, Content: []schema.Block{{Type: schema.BlockText, Text: "migration branchable reply"}}})
	if err != nil {
		t.Fatal(err)
	}
	awaitEntry, err := log.Await.New(log.AwaitData{Key: "agent/input/migration-branch", Prompt: json.RawMessage(`null`)})
	if err != nil {
		t.Fatal(err)
	}
	branchEntries, err := threadHandle.Append(ctx, userEntry, assistantEntry, awaitEntry)
	if err != nil {
		t.Fatal(err)
	}
	if err := threadHandle.Close(); err != nil {
		t.Fatal(err)
	}
	branchReplyEntry := branchEntries[1].ID
	branchBoundaryEntry := branchEntries[2].ID
	sourceService := newService(sourceStore, false)
	if err := sourceService.RecordTurnSnapshot(ctx, t3.ServiceTurnSnapshot{
		Task: sourceWorkspace.ID, Thread: sourceWorkspace.Thread, BoundaryEntry: branchBoundaryEntry, Checkpoint: turnSnapshotCheckpoint,
	}); err != nil {
		t.Fatal(err)
	}
	// Checkout migration normally applies to a task whose first-use routing
	// authority already exists at the source. Create that row before the target
	// and control-plane services start their discovery loops; otherwise either
	// side of the deliberately overlapping pre-migration scan can win a race and
	// make the test exercise operator conflict recovery rather than migration.
	if _, err := t3.EnsureStoreWorkerAssignment(ctx, sourceStore, sourceWorkspace.ID, sourceService.ExecutionPlacement()); err != nil {
		t.Fatal(err)
	}
	targetService := newService(openStore("target-identity"), false)
	controlService := newService(openStore("control-identity"), true)
	if sourceService.ExecutionPlacement() == targetService.ExecutionPlacement() {
		t.Fatal("test placement identities must be distinct")
	}
	for _, registration := range []struct {
		service *t3.Service
		state   string
	}{
		{sourceService, sourceState},
		{targetService, targetState},
	} {
		registered, err := serviceWorkspaceFor(ctx, registration.state, sourceWorkspace.ID)
		if err != nil {
			t.Fatal(err)
		}
		// The test intentionally shares one SQLite file across synthetic execution
		// domains; production uses network SQL for that topology. Registration's
		// endpoint consistency check is therefore cleared only in this fixture,
		// while every migration/artifact compare-and-swap still uses the shared DB.
		registered.Config.ExpectedServiceStoreFingerprint = ""
		if err := registration.service.RegisterWorkspace(registered); err != nil {
			t.Fatal(err)
		}
		registration.service.NoteWorkspaceScan([]string{sourceWorkspace.ID})
	}

	waitForMigrationCondition(t, "source and target heartbeats", func() bool {
		entries, err := controlService.WorkerDirectory(ctx)
		if err != nil {
			return false
		}
		seen := map[string]bool{}
		for _, entry := range entries {
			for _, capability := range entry.Agents {
				if capability.Name == sourceWorkspace.ID {
					seen[capability.Placement] = true
				}
			}
		}
		return seen[sourceService.ExecutionPlacement()] && seen[targetService.ExecutionPlacement()]
	})

	migration, err := controlService.StartServiceCheckoutMigration(ctx, sourceWorkspace.ID, targetService.ExecutionPlacement(), sourceService.ExecutionPlacement())
	if err != nil {
		t.Fatalf("start migration: %v", err)
	}
	if migration.State != t3.ServiceMigrationHold && migration.State != t3.ServiceMigrationExport {
		t.Fatalf("initial migration state %q", migration.State)
	}

	if err := controlService.ReconcileServiceMigrations(ctx); err != nil {
		t.Fatalf("activate migration hold: %v", err)
	}
	if _, err := sourceService.EnqueuePrompt(ctx, sourceWorkspace.ID, sourceWorkspace.Thread, "must not cross migration hold"); !errors.Is(err, t3.ErrServiceWorkerAssignmentMigrating) {
		t.Fatalf("local placement admission bypassed migration hold: %v", err)
	}

	waitForMigrationCondition(t, "migration export state", func() bool {
		if err := controlService.ReconcileServiceMigrations(ctx); err != nil {
			return false
		}
		row, err := controlService.ServiceMigration(ctx, sourceWorkspace.ID)
		return err == nil && row.State == t3.ServiceMigrationExport
	})

	// Reproduce the cross-control-plane race in which a permission mutation
	// validated before the migration row existed but has not committed yet. The
	// test owns the same record mutex that the mutation would hold, starts the
	// source export, and requires that export not read workspace.json while the
	// mutation is still inside its critical section. Saving the new mode before
	// releasing the mutex is the committing end of that mutation; the exported
	// package must carry plan rather than the pre-write auto bytes.
	recordUnlock, err := workspace.LockRecord(ctx, sourceState, sourceWorkspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	exportDone := make(chan error, 1)
	go func() {
		exportDone <- processServiceMigrations(ctx, sourceState, sourceService)
	}()
	select {
	case err := <-exportDone:
		_ = recordUnlock()
		t.Fatalf("migration export did not wait for the in-flight record mutation: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	sourceWorkspace.ApprovalMode = "plan"
	if err := sourceWorkspace.Save(sourceState); err != nil {
		_ = recordUnlock()
		t.Fatalf("commit simulated in-flight permission mutation: %v", err)
	}
	if err := recordUnlock(); err != nil {
		t.Fatalf("release simulated permission mutation: %v", err)
	}
	if err := <-exportDone; err != nil {
		t.Fatalf("process migration export after record mutation: %v", err)
	}

	deadline := time.Now().Add(15 * time.Second)
	for {
		if err := controlService.ReconcileServiceMigrations(ctx); err != nil {
			t.Fatalf("reconcile migration: %v", err)
		}
		if err := processServiceMigrations(ctx, sourceState, sourceService); err != nil {
			t.Fatalf("process source migration: %v", err)
		}
		if err := processServiceMigrations(ctx, targetState, targetService); err != nil {
			t.Fatalf("process target migration: %v", err)
		}
		migration, err = controlService.ServiceMigration(ctx, sourceWorkspace.ID)
		if err != nil {
			t.Fatal(err)
		}
		if migration.State == t3.ServiceMigrationCompleted {
			break
		}
		if migration.State == t3.ServiceMigrationFailed || migration.State == t3.ServiceMigrationCancelled {
			t.Fatalf("migration reached terminal state %q: %s", migration.State, migration.Error)
		}
		if time.Now().After(deadline) {
			t.Fatalf("migration did not complete; last row %+v", migration)
		}
		time.Sleep(20 * time.Millisecond)
	}

	entries, err := controlService.WorkerDirectory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	migratedHeartbeatOK := false
	for _, entry := range entries {
		for _, capability := range entry.Agents {
			if capability.Name != sourceWorkspace.ID || capability.Placement != targetService.ExecutionPlacement() {
				continue
			}
			metadata := map[string]string{}
			if err := json.Unmarshal(capability.Metadata, &metadata); err != nil {
				t.Fatalf("decode migrated target heartbeat metadata: %v", err)
			}
			migratedHeartbeatOK = t3.ServiceWorkspaceRoutingThread(metadata) == sourceWorkspace.Thread
		}
	}
	if !migratedHeartbeatOK {
		t.Fatalf("target heartbeat did not publish migrated active thread %q", sourceWorkspace.Thread)
	}
	for _, ref := range []string{turnCommitRef, turnIndexRef, turnMetaRef} {
		if err := workspace.MigrationObjectExists(ctx, targetPath, ref); err != nil {
			t.Fatalf("migration did not materialize turn snapshot ref %s: %v", ref, err)
		}
	}
	// The regression that matters to operators is not merely that refs exist:
	// the target-side branch endpoint must be able to use the shared SQL
	// snapshot row plus those transported per-worktree Git refs to create a real
	// independent branch after routing authority moves.
	branchControl := serviceControl{state: targetState, service: targetService}
	branchAPI := httptest.NewServer(branchControl.handler("test-token", targetService.Handler()))
	defer branchAPI.Close()
	code, body := serviceControlRequest(t, branchAPI.Client(), "GET", branchAPI.URL+"/coder/v1/tasks/"+sourceWorkspace.ID, "test-token", nil)
	if code != 200 {
		t.Fatalf("post-migration task detail %d: %s", code, body)
	}
	var migratedDetail serviceTaskDetailResponse
	if err := json.Unmarshal(body, &migratedDetail); err != nil {
		t.Fatal(err)
	}
	projectedSnapshot := false
	for _, snapshot := range migratedDetail.BranchSnapshots {
		if snapshot.Thread == sourceWorkspace.Thread && snapshot.BoundaryEntry == branchBoundaryEntry && snapshot.Checkpoint == turnSnapshotCheckpoint {
			projectedSnapshot = true
		}
	}
	if !projectedSnapshot {
		t.Fatalf("post-migration console detail does not project the branch snapshot affordance: %+v", migratedDetail.BranchSnapshots)
	}
	code, body = serviceControlRequest(t, branchAPI.Client(), "POST", branchAPI.URL+"/coder/v1/tasks/"+sourceWorkspace.ID+"/branch", "test-token", map[string]string{"entry_id": branchReplyEntry, "idempotency_key": "migration-branch-key-0001"})
	if code != 201 {
		t.Fatalf("post-migration branch creation %d: %s", code, body)
	}
	var branchResponse serviceBranchResponse
	if err := json.Unmarshal(body, &branchResponse); err != nil {
		t.Fatal(err)
	}
	migratedBranch, err := workspace.Open(ctx, targetState, branchResponse.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	branchSample, err := os.ReadFile(filepath.Join(migratedBranch.Path, "sample.txt"))
	if err != nil || string(branchSample) != "migrated\n" {
		t.Fatalf("post-migration branch sample=%q err=%v", branchSample, err)
	}
	branchUntracked, err := os.ReadFile(filepath.Join(migratedBranch.Path, "untracked.txt"))
	if err != nil || string(branchUntracked) != "carried\n" {
		t.Fatalf("post-migration branch untracked=%q err=%v", branchUntracked, err)
	}
	if migratedBranch.OpeningTitle != "migration opening input" {
		t.Fatalf("post-migration branch opening title %q", migratedBranch.OpeningTitle)
	}
	// The source service intentionally retains its old checkout/factory for
	// drain evidence, but once assignment authority moves it must act as an
	// admission client of the target rather than failing every revision with a
	// source-placement conflict. Make the target's operator fork visible only in
	// its heartbeat; the retained source workspace.json still names the root, so
	// revision routing must follow authoritative target metadata rather than the
	// stale local file.
	if err := sourceService.ReconcileServiceMigrations(ctx); err != nil {
		t.Fatalf("reconcile migrated source admission registration: %v", err)
	}
	seedStore, err := t3.OpenServiceStoreWithPlacementIdentity(dbPath, filepath.Join(root, "seed-identity"))
	if err != nil {
		t.Fatal(err)
	}
	forkThread := sourceWorkspace.Thread + "-fork"
	for _, thread := range []string{sourceWorkspace.Thread, forkThread} {
		handle, err := seedStore.Threads.Create(ctx, log.Header{ID: thread, Meta: map[string]string{
			"agent": sourceWorkspace.ID, "thread": thread, "workdir": targetPath,
		}})
		if errors.Is(err, log.ErrExists) {
			// The pre-migration branchable active thread already exists in the
			// shared log. It only needs to remain readable here; the fork still
			// receives target-local metadata for the post-migration admission check.
			handle, err = seedStore.Threads.Open(ctx, thread, log.ReadOnly)
		}
		if err != nil {
			_ = seedStore.Close()
			t.Fatal(err)
		}
		if err := handle.Close(); err != nil {
			_ = seedStore.Close()
			t.Fatal(err)
		}
	}
	if err := seedStore.Close(); err != nil {
		t.Fatal(err)
	}
	migratedItem, err := workspace.Open(ctx, targetState, sourceWorkspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	migratedItem.Thread = forkThread
	if err := migratedItem.Save(targetState); err != nil {
		t.Fatal(err)
	}
	migratedExport, err := serviceWorkspaceFor(ctx, targetState, sourceWorkspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := targetService.UpdateWorkspaceMetadata(sourceWorkspace.ID, migratedExport.Metadata); err != nil {
		t.Fatal(err)
	}
	if err := targetService.PublishWorkerHeartbeatNow(ctx); err != nil {
		t.Fatal(err)
	}
	control := serviceControl{state: sourceState, service: sourceService}
	api := httptest.NewServer(control.handler("test-token", sourceService.Handler()))
	defer api.Close()
	code, body = serviceControlRequest(t, api.Client(), "POST", api.URL+"/coder/v1/tasks/"+sourceWorkspace.ID+"/revise", "test-token", map[string]string{"prompt": "post-migration revision"})
	if code != 202 {
		t.Fatalf("post-migration revise through source console %d: %s", code, body)
	}
	var revision struct {
		Thread string `json:"thread"`
	}
	if err := json.Unmarshal(body, &revision); err != nil {
		t.Fatal(err)
	}
	if revision.Thread != forkThread {
		t.Fatalf("post-migration revision thread %q, want authoritative target fork %q", revision.Thread, forkThread)
	}
	discovery, err := sourceService.DiscoverRemoteWorkspaces(ctx)
	if err != nil {
		t.Fatal(err)
	}
	discoveredTarget := false
	for _, remote := range discovery.Workspaces {
		if remote.Name == sourceWorkspace.ID && remote.Placement == targetService.ExecutionPlacement() {
			discoveredTarget = true
		}
	}
	if !discoveredTarget {
		t.Fatalf("source discovery hid migrated target: %+v", discovery)
	}

	artifactMetadata, err := controlService.ListServiceArtifactMetadata(ctx, sourceWorkspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	patchPublisher := ""
	for _, meta := range artifactMetadata {
		if strings.HasPrefix(meta.Name, "migration-") {
			t.Fatalf("completed migration package artifact was not removed: %+v", meta)
		}
		if meta.Name == "patch.diff" {
			patchPublisher = meta.Publisher
		}
	}
	if patchPublisher != targetService.ExecutionPlacement() {
		t.Fatalf("migrated patch publisher=%q, want target placement %q", patchPublisher, targetService.ExecutionPlacement())
	}
	assignment, err := controlService.WorkerAssignment(ctx, sourceWorkspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	if assignment.Placement != targetService.ExecutionPlacement() || assignment.State != t3.ServiceWorkerAssignmentActive {
		t.Fatalf("assignment after migration = %+v", assignment)
	}
	migrated, err := os.ReadFile(filepath.Join(targetPath, "sample.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(migrated) != "migrated\n" {
		t.Fatalf("target sample.txt = %q", migrated)
	}
	carried, err := os.ReadFile(filepath.Join(targetPath, "untracked.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(carried) != "carried\n" {
		t.Fatalf("target untracked.txt = %q", carried)
	}
	migratedPatch, err := os.ReadFile(filepath.Join(targetState, "tasks", sourceWorkspace.ID, "patch.diff"))
	if err != nil {
		t.Fatal(err)
	}
	if string(migratedPatch) != "diff evidence\n" {
		t.Fatalf("target patch.diff = %q", migratedPatch)
	}
	if _, err := os.Stat(filepath.Join(targetState, "tasks", sourceWorkspace.ID, "evidence.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale target evidence survived migration: %v", err)
	}
	if _, err := os.Stat(filepath.Join(targetState, "tasks", sourceWorkspace.ID, workspace.RestoreArtifactDirectory, "bbbbbbbbbbbbbbbbbbbbbbbb", workspace.RestoreArtifactBefore, "patch.diff")); err != nil {
		t.Fatalf("target pre-migration restore artifact was not preserved: %v", err)
	}
	migratedRollbackPatch, err := os.ReadFile(filepath.Join(targetState, "tasks", sourceWorkspace.ID, workspace.RestoreArtifactDirectory, historicalSafety, workspace.RestoreArtifactBefore, "patch.diff"))
	if err != nil {
		t.Fatal(err)
	}
	if string(migratedRollbackPatch) != "immutable rollback diff\n" {
		t.Fatalf("target restore artifact = %q", migratedRollbackPatch)
	}
	audit, err := workspace.ReadRestoreAudit(targetState, sourceWorkspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(audit) < 4 || audit[len(audit)-1].Status != "migration-restored" || audit[len(audit)-1].SafetyCheckpoint == "" {
		t.Fatalf("migration restore audit missing safety record: %+v", audit)
	}
	if audit[len(audit)-2].Status != "migration-started" || audit[len(audit)-2].SafetyCheckpoint != audit[len(audit)-1].SafetyCheckpoint {
		t.Fatalf("migration restore audit missing pre-mutation safety record: %+v", audit)
	}
	foundTargetAudit := false
	foundSourceAudit := false
	for _, entry := range audit {
		if entry.SafetyCheckpoint == "dddddddddddddddddddddddd" {
			foundTargetAudit = true
		}
		if entry.SafetyCheckpoint == historicalSafety {
			foundSourceAudit = true
		}
	}
	if !foundTargetAudit || !foundSourceAudit {
		t.Fatalf("migration dropped source/target restore audit: %+v", audit)
	}
	for _, id := range []string{historicalCheckpoint, historicalSafety} {
		commitRef, indexRef, metaRef, err := t3.CheckpointRefs(id)
		if err != nil {
			t.Fatal(err)
		}
		for _, ref := range []string{commitRef, indexRef, metaRef} {
			if err := workspace.MigrationObjectExists(ctx, targetPath, ref); err != nil {
				t.Fatalf("historical checkpoint %s ref %s was not transported: %v", id, ref, err)
			}
		}
	}
	reopened, err := workspace.Open(ctx, targetState, sourceWorkspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	if reopened.Path != targetPath || reopened.Repository != targetRepo {
		t.Fatalf("migration overwrote target-local workspace metadata: %+v", reopened)
	}
	if reopened.Checkpoint != migration.CheckpointID {
		t.Fatalf("target workspace checkpoint=%q, want migrated checkpoint %q", reopened.Checkpoint, migration.CheckpointID)
	}
	if reopened.Thread != forkThread || reopened.ApprovalMode != sourceWorkspace.ApprovalMode ||
		reopened.PublishedURL != sourceWorkspace.PublishedURL || reopened.PublishedBranch != sourceWorkspace.PublishedBranch ||
		reopened.PublishedCommit != sourceWorkspace.PublishedCommit || len(reopened.PublishPendingCommits) != 1 ||
		reopened.PublishPendingCommits[0] != pendingCommit || !reopened.PublishedAt.Equal(sourceWorkspace.PublishedAt) ||
		!reopened.PublishUpdatedAt.Equal(sourceWorkspace.PublishUpdatedAt) {
		t.Fatalf("migration did not transport mutable session/publication state: %+v", reopened)
	}
	migrationTestGit(t, targetPath, "cat-file", "-e", publishedCommit+"^{commit}")
	migrationTestGit(t, targetPath, "cat-file", "-e", pendingCommit+"^{commit}")
}

func TestInspectServiceMigrationPackageRejectsUnsafeAndUnknownEntries(t *testing.T) {
	build := func(name string) []byte {
		t.Helper()
		var compressed bytes.Buffer
		gz := gzip.NewWriter(&compressed)
		tw := tar.NewWriter(gz)
		write := func(entryName string, data []byte) {
			t.Helper()
			if err := tw.WriteHeader(&tar.Header{Name: entryName, Mode: 0o600, Size: int64(len(data))}); err != nil {
				t.Fatal(err)
			}
			if _, err := tw.Write(data); err != nil {
				t.Fatal(err)
			}
		}
		manifest, err := json.Marshal(serviceMigrationManifest{Version: serviceMigrationPackageVersion, Task: "task-test", CheckpointID: "0123456789abcdef01234567"})
		if err != nil {
			t.Fatal(err)
		}
		write("manifest.json", manifest)
		write("migration.bundle", []byte("bundle"))
		write("workspace.json", []byte("{}"))
		write(name, []byte("bad"))
		if err := tw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := gz.Close(); err != nil {
			t.Fatal(err)
		}
		return compressed.Bytes()
	}
	for _, name := range []string{"../escape", "absolute/../..//x", "restore-artifacts/evil/name", "unexpected.bin"} {
		if _, _, err := inspectServiceMigrationPackage(build(name)); err == nil {
			t.Fatalf("package entry %q unexpectedly accepted", name)
		}
	}
}

func mustMigrationRevision(t *testing.T, store *t3.ServiceStore, ctx context.Context, task string) int64 {
	t.Helper()
	migration, err := store.ServiceMigration(ctx, task)
	if err != nil {
		t.Fatal(err)
	}
	return migration.Revision
}

func TestServiceMigrationExportImportCompletionRequiresClaimOwner(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(coderTestRoot(t), "service.db")
	identity := filepath.Join(coderTestRoot(t), "identity")
	if err := os.MkdirAll(identity, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := t3.OpenServiceStoreWithPlacementIdentity(dbPath, identity)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if _, err := store.StartServiceMigration(ctx, "task-owner", "source-placement", "target-placement"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ActivateServiceMigration(ctx, "task-owner"); err != nil {
		t.Fatal(err)
	}
	if _, claimed, err := store.ClaimServiceMigration(ctx, "task-owner", t3.ServiceMigrationExport, "worker-a", mustMigrationRevision(t, store, ctx, "task-owner")); err != nil || !claimed {
		t.Fatalf("claim export claimed=%v err=%v", claimed, err)
	}
	if _, err := store.CompleteServiceMigrationExport(ctx, "task-owner", "worker-b", "artifact", "checkpoint"); !errors.Is(err, t3.ErrServiceMigrationConflict) {
		t.Fatalf("foreign worker completed export: %v", err)
	}
	if _, err := store.CompleteServiceMigrationExport(ctx, "task-owner", "worker-a", "artifact", "checkpoint"); err != nil {
		t.Fatalf("owning worker complete export: %v", err)
	}
	if _, claimed, err := store.ClaimServiceMigration(ctx, "task-owner", t3.ServiceMigrationExported, "worker-a", mustMigrationRevision(t, store, ctx, "task-owner")); err != nil || !claimed {
		t.Fatalf("claim import claimed=%v err=%v", claimed, err)
	}
	if err := store.RenewServiceMigrationClaim(ctx, "task-owner", "worker-a", t3.ServiceMigrationImporting); err != nil {
		t.Fatalf("owning worker renew import claim: %v", err)
	}
	if err := store.RenewServiceMigrationClaim(ctx, "task-owner", "worker-b", t3.ServiceMigrationImporting); !errors.Is(err, t3.ErrServiceMigrationConflict) {
		t.Fatalf("foreign worker renewed import claim: %v", err)
	}
	if _, err := store.RecordServiceMigrationImportSafety(ctx, "task-owner", "worker-b", "safety"); !errors.Is(err, t3.ErrServiceMigrationConflict) {
		t.Fatalf("foreign worker recorded import safety: %v", err)
	}
	if _, err := store.RecordServiceMigrationImportSafety(ctx, "task-owner", "worker-a", "safety"); err != nil {
		t.Fatalf("owning worker record import safety: %v", err)
	}
}

func TestControlPlaneScanDoesNotExecuteMigrationRows(t *testing.T) {
	ctx := context.Background()
	state := coderTestRoot(t)
	store, err := t3.OpenServiceStore(t3.ServiceStorePath(state))
	if err != nil {
		t.Fatal(err)
	}
	service, err := t3.NewService(t3.ServiceConfig{Store: store, DisableWorkers: true, Token: "migration-scan-control-test"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	if _, err := store.StartServiceMigration(ctx, "task-no-local-workspace", store.ExecutionPlacement(), "target-placement"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ActivateServiceMigration(ctx, "task-no-local-workspace"); err != nil {
		t.Fatal(err)
	}
	if _, _, warnings := scanServiceWorkspaces(ctx, state, service, ""); len(warnings) != 0 {
		t.Fatalf("control-plane scan warnings: %v", warnings)
	}
	migration, err := store.ServiceMigration(ctx, "task-no-local-workspace")
	if err != nil {
		t.Fatal(err)
	}
	if migration.State != t3.ServiceMigrationExport {
		t.Fatalf("control-plane scan changed migration state to %q", migration.State)
	}
}

func TestMigrationRestoreHistoryExtractionStagesBeforeAtomicMerge(t *testing.T) {
	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	tw := tar.NewWriter(gz)
	source := []byte("{\"id\":\"source\"}\n")
	if err := tw.WriteHeader(&tar.Header{Name: "restore-history.jsonl", Mode: 0o600, Size: int64(len(source))}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(source); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}

	taskDir := coderTestRoot(t)
	if err := os.WriteFile(filepath.Join(taskDir, "restore-history.jsonl"), []byte("{\"id\":\"target\"}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(taskDir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := extractServiceMigrationFiles(compressed.Bytes(), root); err != nil {
		t.Fatal(err)
	}
	// This is the crash window that previously lost audit data: bulk extraction
	// has finished but the merge has not run. The original target audit must
	// still be complete, with transported bytes isolated under a staging name.
	current, err := root.ReadFile("restore-history.jsonl")
	if err != nil || string(current) != "{\"id\":\"target\"}\n" {
		t.Fatalf("target history before merge = %q, %v", current, err)
	}
	staged, err := root.ReadFile(serviceMigrationRestoreHistoryStaging)
	if err != nil || string(staged) != string(source) {
		t.Fatalf("staged source history = %q, %v", staged, err)
	}
	if err := mergeServiceMigrationRestoreHistory(root); err != nil {
		t.Fatal(err)
	}
	merged, err := root.ReadFile("restore-history.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	if string(merged) != "{\"id\":\"source\"}\n{\"id\":\"target\"}\n" {
		t.Fatalf("merged restore history = %q", merged)
	}
	if _, err := root.Stat(serviceMigrationRestoreHistoryStaging); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("staged restore history cleanup error = %v", err)
	}
}

func TestStripTransportedRestoreHistoryPrefix(t *testing.T) {
	source := []byte("{\"id\":1}\n")
	target := append(append([]byte(nil), source...), []byte("{\"id\":2}\n")...)
	if got := stripTransportedRestoreHistoryPrefix(target, source); string(got) != "{\"id\":2}\n" {
		t.Fatalf("strip merged source prefix = %q", got)
	}
	independent := []byte("{\"id\":0}\n")
	if got := stripTransportedRestoreHistoryPrefix(independent, source); string(got) != string(independent) {
		t.Fatalf("independent audit changed = %q", got)
	}
}

func TestMigrationPackageFiltersMissingSnapshotsBeyondTransportCap(t *testing.T) {
	ctx := context.Background()
	state, repo := coderTestRoot(t), coderTestRoot(t)
	migrationTestGit(t, repo, "init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "sample.txt"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	migrationTestGit(t, repo, "add", "sample.txt")
	migrationTestGit(t, repo, "-c", "user.name=Coder Test", "-c", "user.email=coder@test.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")
	item, err := workspace.Prepare(ctx, repo, state, false)
	if err != nil {
		t.Fatal(err)
	}
	migrationCheckpoint, err := t3.CreateCheckpoint(ctx, item.Path)
	if err != nil {
		t.Fatal(err)
	}
	store, err := t3.OpenServiceStore(t3.ServiceStorePath(coderTestRoot(t)))
	if err != nil {
		t.Fatal(err)
	}
	service, err := t3.NewService(t3.ServiceConfig{Store: store, DisableWorkers: true, Token: "migration-snapshot-cap-test"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	// Reproduce the object-lifecycle case behind the review failure: more
	// successful snapshot metadata rows than the object transport cap, but every
	// historical checkpoint ref has already been pruned. Those rows were already
	// unbranchable on the source, so they must not make the checkout immovable.
	for i := 0; i < serviceMigrationPackageMaxCheckpointIDs+1; i++ {
		if err := service.RecordTurnSnapshot(ctx, t3.ServiceTurnSnapshot{
			Task: item.ID, Thread: t3.ServiceThreadID(item.ID), BoundaryEntry: fmt.Sprintf("boundary-%04d", i), Checkpoint: fmt.Sprintf("%024x", i),
		}); err != nil {
			t.Fatal(err)
		}
	}
	ids, err := migrationTurnSnapshotCheckpointIDs(ctx, service, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != serviceMigrationPackageMaxCheckpointIDs+1 {
		t.Fatalf("snapshot metadata scan returned %d ids", len(ids))
	}
	pkg, err := buildServiceMigrationPackage(ctx, state, item, migrationCheckpoint, ids)
	if err != nil {
		t.Fatalf("migration package rejected already-missing snapshot refs: %v", err)
	}
	manifest, _, err := inspectServiceMigrationPackage(pkg)
	if err != nil {
		t.Fatal(err)
	}
	if len(manifest.CheckpointIDs) != 1 || manifest.CheckpointIDs[0] != migrationCheckpoint {
		t.Fatalf("missing snapshot refs were transported or duplicated: %+v", manifest.CheckpointIDs)
	}
}

func TestMigrationPackageIncludesAvailableTurnSnapshotCheckpoints(t *testing.T) {
	ctx := context.Background()
	state, repo := coderTestRoot(t), coderTestRoot(t)
	migrationTestGit(t, repo, "init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "sample.txt"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	migrationTestGit(t, repo, "add", "sample.txt")
	migrationTestGit(t, repo, "-c", "user.name=Coder Test", "-c", "user.email=coder@test.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")
	item, err := workspace.Prepare(ctx, repo, state, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(item.Path, "sample.txt"), []byte("snapshot state\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	turnCheckpoint, err := t3.CreateCheckpoint(ctx, item.Path)
	if err != nil {
		t.Fatal(err)
	}
	migrationCheckpoint, err := t3.CreateCheckpoint(ctx, item.Path)
	if err != nil {
		t.Fatal(err)
	}
	missing := "ffffffffffffffffffffffff"
	pkg, err := buildServiceMigrationPackage(ctx, state, item, migrationCheckpoint, []string{missing, turnCheckpoint, turnCheckpoint})
	if err != nil {
		t.Fatal(err)
	}
	manifest, _, err := inspectServiceMigrationPackage(pkg)
	if err != nil {
		t.Fatal(err)
	}
	included := map[string]bool{}
	for _, id := range manifest.CheckpointIDs {
		included[id] = true
	}
	if !included[turnCheckpoint] {
		t.Fatalf("migration manifest omitted available turn snapshot checkpoint: %+v", manifest.CheckpointIDs)
	}
	if included[missing] {
		t.Fatalf("migration manifest transported already-missing turn snapshot checkpoint: %+v", manifest.CheckpointIDs)
	}
	count := 0
	for _, id := range manifest.CheckpointIDs {
		if id == turnCheckpoint {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("turn snapshot checkpoint duplicated %d times in %+v", count, manifest.CheckpointIDs)
	}
	if _, err := buildServiceMigrationPackage(ctx, state, item, migrationCheckpoint, []string{"not-a-checkpoint"}); err == nil {
		t.Fatal("migration package accepted malformed turn snapshot checkpoint metadata")
	}
}

// TestMigrationPackageToleratesPrunedPublicationObjects reproduces the normal
// Git object-lifecycle edge for publication recovery metadata. Once the object
// is gone locally it is already unusable to publish retry logic; that loss must
// not make the otherwise intact checkout impossible to migrate.
func TestMigrationPackageToleratesPrunedPublicationObjects(t *testing.T) {
	ctx := context.Background()
	state, repo := coderTestRoot(t), coderTestRoot(t)
	migrationTestGit(t, repo, "init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "sample.txt"), []byte("sample\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	migrationTestGit(t, repo, "add", "sample.txt")
	migrationTestGit(t, repo, "-c", "user.name=Coder Test", "-c", "user.email=coder@test.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")
	item, err := workspace.Prepare(ctx, repo, state, false)
	if err != nil {
		t.Fatal(err)
	}
	item.PublishedCommit = "0123456789abcdef0123456789abcdef01234567"
	item.PublishPendingCommits = []string{"89abcdef012345670123456789abcdef01234567"}
	if err := item.Save(state); err != nil {
		t.Fatal(err)
	}
	checkpointID, err := t3.CreateCheckpoint(ctx, item.Path)
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := buildServiceMigrationPackage(ctx, state, item, checkpointID, nil)
	if err != nil {
		t.Fatalf("build migration package with pruned publication objects: %v", err)
	}
	manifest, _, err := inspectServiceMigrationPackage(pkg)
	if err != nil {
		t.Fatal(err)
	}
	if len(manifest.PublicationCommitIDs) != 0 {
		t.Fatalf("pruned publication objects were recorded as transported: %+v", manifest.PublicationCommitIDs)
	}
}

// TestMigrationPackageToleratesPrunedPublicationObject reproduces the object-
// lifetime edge of publication recovery metadata. The object ID is useful
// provenance even after local GC makes the object unavailable; losing that
// already-unrecoverable object must not make the whole checkout unmigratable.
func TestMigrationPackageToleratesPrunedPublicationObject(t *testing.T) {
	ctx := context.Background()
	state, repo := coderTestRoot(t), coderTestRoot(t)
	migrationTestGit(t, repo, "init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "sample.txt"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	migrationTestGit(t, repo, "add", "sample.txt")
	migrationTestGit(t, repo, "-c", "user.name=Coder Test", "-c", "user.email=coder@test.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")
	item, err := workspace.Prepare(ctx, repo, state, true)
	if err != nil {
		t.Fatal(err)
	}
	item.Thread = t3.ServiceThreadID(item.ID)
	item.SessionBackend = workspace.SessionBackendSharedSQL
	baseTree := migrationTestGit(t, repo, "rev-parse", "HEAD^{tree}")
	item.PublishedCommit = migrationTestGit(t, repo, "commit-tree", baseTree, "-p", "HEAD", "-m", "pruned publication")
	if err := item.Save(state); err != nil {
		t.Fatal(err)
	}
	checkpointID, err := t3.CreateCheckpoint(ctx, item.Path)
	if err != nil {
		t.Fatal(err)
	}
	migrationTestGit(t, repo, "prune", "--expire=now")
	if err := workspace.MigrationObjectExists(ctx, item.Path, item.PublishedCommit+"^{commit}"); err == nil {
		t.Fatal("test fixture publication object is still present after prune")
	}
	if _, err := buildServiceMigrationPackage(ctx, state, item, checkpointID, nil); err != nil {
		t.Fatalf("migration package with pruned publication object: %v", err)
	}
}

// TestServiceMigrationUnlockEndToEnd forces a deterministic post-mutation
// import failure, then exercises the operator recovery branch through the same
// SQL compare-and-swap path used by distributed workers. The oversized target
// restore history is deliberate: merge validation happens after Undo and after
// mutable workspace metadata has been written, so the test proves unlock
// restores both halves rather than merely removing the migration row.
func TestServiceMigrationUnlockEndToEnd(t *testing.T) {
	ctx := context.Background()
	root := coderTestRoot(t)
	sourceRepo := filepath.Join(root, "source-repo")
	if err := os.Mkdir(sourceRepo, 0o700); err != nil {
		t.Fatal(err)
	}
	migrationTestGit(t, sourceRepo, "init", "-q")
	if err := os.WriteFile(filepath.Join(sourceRepo, "sample.txt"), []byte("original\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	migrationTestGit(t, sourceRepo, "add", "sample.txt")
	migrationTestGit(t, sourceRepo, "-c", "user.name=Coder Test", "-c", "user.email=coder@test.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")

	sourceState := filepath.Join(root, "source-state")
	targetState := filepath.Join(root, "target-state")
	sourceWorkspace, err := workspace.Prepare(ctx, sourceRepo, sourceState, false)
	if err != nil {
		t.Fatal(err)
	}
	sourceWorkspace.Thread = t3.ServiceThreadID(sourceWorkspace.ID)
	sourceWorkspace.SessionBackend = workspace.SessionBackendSharedSQL
	sourceWorkspace.SessionStoreBackend = t3.ServiceStoreBackendSQLite
	sourceWorkspace.Model = "test-model"
	sourceWorkspace.ApprovalMode = "auto"
	if err := sourceWorkspace.Save(sourceState); err != nil {
		t.Fatal(err)
	}

	targetRepo := filepath.Join(root, "target-repo")
	migrationTestGit(t, root, "clone", "-q", sourceRepo, targetRepo)
	targetPath := filepath.Join(targetState, "tasks", sourceWorkspace.ID, "worktree")
	if err := os.MkdirAll(filepath.Dir(targetPath), 0o700); err != nil {
		t.Fatal(err)
	}
	migrationTestGit(t, targetRepo, "worktree", "add", "--detach", targetPath, sourceWorkspace.Base)
	targetWorkspace := sourceWorkspace
	targetWorkspace.Repository = targetRepo
	targetWorkspace.Path = targetPath
	targetWorkspace.GitCommonDir = migrationTestGit(t, targetPath, "rev-parse", "--path-format=absolute", "--git-common-dir")
	targetWorkspace.Checkpoint = "bbbbbbbbbbbbbbbbbbbbbbbb"
	targetWorkspace.Thread = sourceWorkspace.Thread + "-stale"
	targetWorkspace.ApprovalMode = "plan"
	if err := targetWorkspace.Save(targetState); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sourceWorkspace.Path, "sample.txt"), []byte("migrated\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sourceWorkspace.Path, "untracked.txt"), []byte("carried\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(targetPath, "sample.txt"), []byte("target-local-divergence\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	dbPath := filepath.Join(root, "service.db")
	openStore := func(identity string) *t3.ServiceStore {
		t.Helper()
		identityDir := filepath.Join(root, identity)
		if err := os.MkdirAll(identityDir, 0o700); err != nil {
			t.Fatal(err)
		}
		store, err := t3.OpenServiceStoreWithPlacementIdentity(dbPath, identityDir)
		if err != nil {
			t.Fatal(err)
		}
		return store
	}
	newService := func(store *t3.ServiceStore, disableWorkers bool) *t3.Service {
		t.Helper()
		cfg := t3.ServiceConfig{Store: store, DisableWorkers: disableWorkers, Token: "test-token", WorkerHeartbeatInterval: 20 * time.Millisecond}
		if !disableWorkers {
			cfg.Workers = 1
		}
		service, err := t3.NewService(cfg, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = service.Close() })
		return service
	}
	sourceStore := openStore("unlock-source-identity")
	sourceService := newService(sourceStore, false)
	if _, err := t3.EnsureStoreWorkerAssignment(ctx, sourceStore, sourceWorkspace.ID, sourceService.ExecutionPlacement()); err != nil {
		t.Fatal(err)
	}
	targetService := newService(openStore("unlock-target-identity"), false)
	controlService := newService(openStore("unlock-control-identity"), true)
	for _, registration := range []struct {
		service *t3.Service
		state   string
	}{
		{sourceService, sourceState},
		{targetService, targetState},
	} {
		registered, err := serviceWorkspaceFor(ctx, registration.state, sourceWorkspace.ID)
		if err != nil {
			t.Fatal(err)
		}
		registered.Config.ExpectedServiceStoreFingerprint = ""
		if err := registration.service.RegisterWorkspace(registered); err != nil {
			t.Fatal(err)
		}
		registration.service.NoteWorkspaceScan([]string{sourceWorkspace.ID})
	}
	waitForMigrationCondition(t, "unlock test source and target heartbeats", func() bool {
		entries, err := controlService.WorkerDirectory(ctx)
		if err != nil {
			return false
		}
		seen := map[string]bool{}
		for _, entry := range entries {
			for _, capability := range entry.Agents {
				if capability.Name == sourceWorkspace.ID {
					seen[capability.Placement] = true
				}
			}
		}
		return seen[sourceService.ExecutionPlacement()] && seen[targetService.ExecutionPlacement()]
	})

	if _, err := controlService.StartServiceCheckoutMigration(ctx, sourceWorkspace.ID, targetService.ExecutionPlacement(), sourceService.ExecutionPlacement()); err != nil {
		t.Fatalf("start migration: %v", err)
	}
	// The target audit is made unmergeable before import begins. That fault is
	// discovered only after the destructive checkpoint application and workspace
	// metadata update, which is exactly the ambiguous partial state unlock must
	// be able to reverse without operator shell access to the target worker.
	targetTaskDir := filepath.Join(targetState, "tasks", sourceWorkspace.ID)
	if err := os.WriteFile(filepath.Join(targetTaskDir, "restore-history.jsonl"), bytes.Repeat([]byte("x"), 16<<20+1), 0o600); err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(15 * time.Second)
	var migration t3.ServiceMigration
	for {
		if err := controlService.ReconcileServiceMigrations(ctx); err != nil {
			t.Fatalf("reconcile migration before failure: %v", err)
		}
		if err := processServiceMigrations(ctx, sourceState, sourceService); err != nil {
			t.Fatalf("process source migration: %v", err)
		}
		targetErr := processServiceMigrations(ctx, targetState, targetService)
		if targetErr != nil && !strings.Contains(targetErr.Error(), "restore history") {
			t.Fatalf("process target migration: %v", targetErr)
		}
		var err error
		migration, err = controlService.ServiceMigration(ctx, sourceWorkspace.ID)
		if err != nil {
			t.Fatal(err)
		}
		if migration.State == t3.ServiceMigrationFailed && migration.TargetSafetyCheckpoint != "" {
			break
		}
		if migration.State == t3.ServiceMigrationCompleted || migration.State == t3.ServiceMigrationCancelled {
			t.Fatalf("migration unexpectedly reached %q", migration.State)
		}
		if time.Now().After(deadline) {
			t.Fatalf("migration did not reach failed post-mutation state; last row %+v", migration)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if content, err := os.ReadFile(filepath.Join(targetPath, "sample.txt")); err != nil || string(content) != "migrated\n" {
		t.Fatalf("test fault did not produce a partially migrated target checkout: %q, %v", content, err)
	}
	mutatedMetadata, err := workspace.Open(ctx, targetState, sourceWorkspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	if mutatedMetadata.Thread != sourceWorkspace.Thread || mutatedMetadata.ApprovalMode != sourceWorkspace.ApprovalMode {
		t.Fatalf("test fault did not mutate target workspace metadata: %+v", mutatedMetadata)
	}
	backupName := migrationTargetWorkspaceBackupName(migration.CheckpointID)
	backupPath := filepath.Join(targetTaskDir, backupName)
	if info, err := os.Stat(backupPath); err != nil || !info.Mode().IsRegular() {
		t.Fatalf("pre-import workspace metadata backup missing: %v", err)
	}
	backupBeforeRetry, err := os.ReadFile(backupPath)
	if err != nil {
		t.Fatal(err)
	}
	firstSafety := migration.TargetSafetyCheckpoint

	// Force one deterministic retry through the same fault before choosing
	// unlock. This pins the central recovery invariant end to end: retry may
	// reapply the immutable package, but it must neither replace the first
	// pre-import safety checkpoint nor overwrite the first metadata backup with
	// bytes from the already-partially-migrated target.
	if _, err := controlService.RetryServiceMigration(ctx, sourceWorkspace.ID); err != nil {
		t.Fatalf("retry failed migration before unlock: %v", err)
	}
	deadline = time.Now().Add(15 * time.Second)
	for {
		targetErr := processServiceMigrations(ctx, targetState, targetService)
		if targetErr != nil && !strings.Contains(targetErr.Error(), "restore history") {
			t.Fatalf("process retried target migration: %v", targetErr)
		}
		var err error
		migration, err = controlService.ServiceMigration(ctx, sourceWorkspace.ID)
		if err != nil {
			t.Fatal(err)
		}
		if migration.State == t3.ServiceMigrationFailed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("retried migration did not fail again; last row %+v", migration)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if migration.TargetSafetyCheckpoint != firstSafety {
		t.Fatalf("retry replaced first target safety checkpoint %q with %q", firstSafety, migration.TargetSafetyCheckpoint)
	}
	backupAfterRetry, err := os.ReadFile(backupPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(backupAfterRetry, backupBeforeRetry) {
		t.Fatalf("retry replaced pre-import workspace metadata backup")
	}
	staleImportRow := migration
	migrationPackage, err := sourceService.ReadServiceArtifact(ctx, sourceWorkspace.ID, staleImportRow.ArtifactName)
	if err != nil {
		t.Fatalf("capture migration package before unlock: %v", err)
	}

	// Seed the deadlock shape reported by review: in a real cross-machine v0
	// deployment the source thread's immutable workdir has the same absolute
	// spelling as the target checkout. This synthetic test uses distinct local
	// directories for source/target, so the thread is inserted only after export
	// to avoid tripping the source-path binding fixture; the unlock scan sees the
	// same shared-store shape either way. The non-input await represents a paused
	// source approval that cannot be answered while the migration hold is frozen.
	threads := controlService.ThreadStore()
	if threads == nil {
		t.Fatal("control service thread store unavailable")
	}
	threadHandle, err := threads.Create(ctx, log.Header{ID: sourceWorkspace.Thread, Meta: map[string]string{
		"agent": sourceWorkspace.ID, "thread": sourceWorkspace.Thread, "workdir": targetPath,
	}})
	if err != nil {
		t.Fatal(err)
	}
	awaitEntry, err := log.Await.New(log.AwaitData{Key: "tool/approval/paused-source"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := threadHandle.Append(ctx, awaitEntry); err != nil {
		t.Fatal(err)
	}
	if err := threadHandle.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := controlService.RequestServiceMigrationUnlock(ctx, sourceWorkspace.ID); err != nil {
		t.Fatalf("request migration unlock: %v", err)
	}
	deadline = time.Now().Add(15 * time.Second)
	for {
		if err := controlService.ReconcileServiceMigrations(ctx); err != nil {
			t.Fatalf("reconcile unlock: %v", err)
		}
		if err := processServiceMigrations(ctx, targetState, targetService); err != nil {
			t.Fatalf("process target unlock: %v", err)
		}
		var err error
		migration, err = controlService.ServiceMigration(ctx, sourceWorkspace.ID)
		if err != nil {
			t.Fatal(err)
		}
		if migration.State == t3.ServiceMigrationCancelled {
			break
		}
		if migration.State == t3.ServiceMigrationUnlockFailed || migration.State == t3.ServiceMigrationFailed {
			t.Fatalf("unlock reached failure state %q: %s", migration.State, migration.Error)
		}
		if time.Now().After(deadline) {
			t.Fatalf("migration unlock did not cancel; last row %+v", migration)
		}
		time.Sleep(20 * time.Millisecond)
	}

	if content, err := os.ReadFile(filepath.Join(targetPath, "sample.txt")); err != nil || string(content) != "target-local-divergence\n" {
		t.Fatalf("unlock did not restore pre-import target bytes: %q, %v", content, err)
	}
	// Repair the deliberately corrupt audit exactly as an operator could after
	// inspecting the import failure. Keep the final migration-unlocked JSONL entry
	// so the rollback evidence remains; without this repair the stale-import test
	// would stop at the original merge fault rather than reaching the ownership
	// boundary it is meant to exercise.
	corruptAudit, err := os.ReadFile(filepath.Join(targetTaskDir, "restore-history.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	lastEntry := bytes.LastIndex(corruptAudit, []byte("\n{\"time\""))
	if lastEntry < 0 {
		t.Fatalf("unlock audit entry missing from corrupted target history")
	}
	repairedAudit := append(bytes.TrimSpace(corruptAudit[lastEntry+1:]), '\n')
	if err := os.WriteFile(filepath.Join(targetTaskDir, "restore-history.jsonl"), repairedAudit, 0o600); err != nil {
		t.Fatal(err)
	}
	// Replay the exact dangerous stale-worker case after cancellation is fully
	// visible. The normal package artifact may already have been deleted by the
	// service's background reconciler, so republish the captured immutable bytes
	// under a test-only name outside that cleanup prefix. This deterministically
	// preserves the meaningful race shape—a stale worker can still read the
	// package—without depending on whether the test observes the intermediate
	// cancelling state before background reconciliation reaches cancelled.
	// Import must prove current ownership before destructive Undo rather than
	// relying only on completion compare-and-swap after bytes are overwritten.
	staleImportRow.ArtifactName = "stale-migration-package"
	if err := sourceService.ReplaceServiceArtifacts(ctx, sourceWorkspace.ID, []t3.ServiceArtifactSnapshot{{Name: staleImportRow.ArtifactName, Data: migrationPackage.Data, Present: true}}); err != nil {
		t.Fatalf("republish stale migration package fixture: %v", err)
	}
	if err := importServiceMigration(ctx, targetState, targetService, staleImportRow); err == nil || !strings.Contains(err.Error(), "ownership") {
		t.Fatalf("stale import after unlock error = %v", err)
	}
	if content, err := os.ReadFile(filepath.Join(targetPath, "sample.txt")); err != nil || string(content) != "target-local-divergence\n" {
		t.Fatalf("stale import overwrote restored target bytes: %q, %v", content, err)
	}
	if _, err := os.Lstat(filepath.Join(targetPath, "untracked.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("unlock left migrated untracked file behind: %v", err)
	}
	restoredMetadata, err := workspace.Open(ctx, targetState, sourceWorkspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	if restoredMetadata.Thread != targetWorkspace.Thread || restoredMetadata.ApprovalMode != targetWorkspace.ApprovalMode || restoredMetadata.Checkpoint != targetWorkspace.Checkpoint {
		t.Fatalf("unlock did not restore pre-import mutable workspace metadata: %+v", restoredMetadata)
	}
	assignment, err := t3.ReadStoreWorkerAssignment(ctx, sourceStore, sourceWorkspace.ID)
	if err != nil {
		t.Fatal(err)
	}
	if assignment.State != t3.ServiceWorkerAssignmentActive || assignment.Placement != sourceService.ExecutionPlacement() {
		t.Fatalf("unlock did not release routing to source: %+v", assignment)
	}
	// The intentionally oversized pre-existing target audit remains target-local
	// evidence and must not be rewritten merely because it made import fail. The
	// unlock record is therefore asserted in the appended tail rather than through
	// ReadRestoreAudit, whose bounded console parser correctly rejects this corrupt
	// pre-existing file as a whole.
	auditRaw, err := os.ReadFile(filepath.Join(targetTaskDir, "restore-history.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	auditTail := auditRaw
	if len(auditTail) > 1<<20 {
		auditTail = auditTail[len(auditTail)-(1<<20):]
	}
	if !bytes.Contains(auditTail, []byte(`"status":"migration-unlocked"`)) || !bytes.Contains(auditTail, []byte(`"checkpoint":"`+migration.TargetSafetyCheckpoint+`"`)) {
		t.Fatalf("unlock missing append-only restore audit tail")
	}
}

// TestMigrationTargetWorkspaceBackupOnce isolates the no-replace invariant
// that makes retry safe: whichever complete first backup won publication is
// the only metadata unlock may use, even if a later attempt has already begun
// rewriting the live task record.
func TestMigrationTargetWorkspaceBackupOncePreservesFirstBytes(t *testing.T) {
	dir := coderTestRoot(t)
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	checkpoint := "0123456789abcdef01234567"
	name := migrationTargetWorkspaceBackupName(checkpoint)
	first := []byte(`{"id":"task","checkpoint":"first"}`)
	second := []byte(`{"id":"task","checkpoint":"migrated"}`)
	if err := writeMigrationTargetWorkspaceBackupOnce(root, checkpoint, first); err != nil {
		t.Fatal(err)
	}
	if err := writeMigrationTargetWorkspaceBackupOnce(root, checkpoint, second); err != nil {
		t.Fatal(err)
	}
	raw, err := root.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(raw, first) {
		t.Fatalf("retry replaced first target metadata backup: %s", raw)
	}
	if info, err := root.Lstat(name); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("target metadata backup mode: %v %v", info, err)
	}
}
