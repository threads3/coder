package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/workspace"
)

func TestManageTaskCleanupRetiresSharedSQLAssignment(t *testing.T) {
	state, repo := coderTestRoot(t), coderTestRoot(t)
	t.Setenv("CODER_HOME", state)
	gitTest(t, repo, "init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "sample.txt"), []byte("sample"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "add", "sample.txt")
	gitTest(t, repo, "-c", "user.name=Coder Test", "-c", "user.email=coder@test.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")
	id := "task-retirecleanup"
	w := workspace.Workspace{
		ID:                  id,
		Repository:          repo,
		Path:                repo,
		Base:                gitTest(t, repo, "rev-parse", "HEAD"),
		InPlace:             true,
		SessionBackend:      workspace.SessionBackendSharedSQL,
		SessionStoreBackend: t3.ServiceStoreBackendSQLite,
	}
	if err := os.MkdirAll(filepath.Join(state, "tasks", id), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := w.Save(state); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if err := manageTask(t.Context(), []string{"cleanup", id}, &stdout, &stderr); err != nil {
		t.Fatalf("cleanup shared-sql task: %v\nstderr: %s", err, stderr.String())
	}
	if _, err := os.Stat(filepath.Join(state, "tasks", id, "workspace.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("workspace record after cleanup: %v", err)
	}
	store, err := t3.OpenServiceStoreForState(t.Context(), state)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	assignment, err := t3.ReadStoreWorkerAssignment(t.Context(), store, id)
	if err != nil {
		t.Fatal(err)
	}
	if assignment.State != t3.ServiceWorkerAssignmentRevoked {
		t.Fatalf("cleanup assignment %+v, want revoked tombstone", assignment)
	}
}

func TestManageTaskCleanupDoesNotRetireWhenSavedBranchBlocks(t *testing.T) {
	state := coderTestRoot(t)
	t.Setenv("CODER_HOME", state)
	ctx := t.Context()
	id := "task-cleanupbranchretire"
	source, err := workspace.ProvisionSourceRepositoryPath(state, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := workspace.InitializeEmptyRepository(ctx, source); err != nil {
		t.Fatal(err)
	}
	w, err := workspace.PrepareWithID(ctx, source, state, false, id)
	if err != nil {
		t.Fatal(err)
	}
	w.SessionBackend = workspace.SessionBackendSharedSQL
	w.SessionStoreBackend = t3.ServiceStoreBackendSQLite
	if err := w.Save(state); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(w.Path, "saved.txt"), []byte("saved work"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, w.Path, "checkout", "-q", "-b", "saved-work")
	gitTest(t, w.Path, "add", "saved.txt")
	gitTest(t, w.Path, "-c", "user.name=Coder Test", "-c", "user.email=coder@test.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "save operator work")
	gitTest(t, w.Path, "checkout", "-q", "--detach", w.Base)

	var stdout, stderr bytes.Buffer
	if err := manageTask(ctx, []string{"cleanup", id}, &stdout, &stderr); err == nil {
		t.Fatal("cleanup succeeded while the provision repository held a saved branch")
	}
	store, err := t3.OpenServiceStoreForState(ctx, state)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	assignment, assignmentErr := t3.ReadStoreWorkerAssignment(ctx, store, id)
	if !errors.Is(assignmentErr, t3.ErrServiceWorkerAssignmentNotFound) {
		t.Fatalf("rejected cleanup changed assignment to %+v (err %v)", assignment, assignmentErr)
	}
	if _, err := workspace.Open(ctx, state, id); err != nil {
		t.Fatalf("rejected cleanup removed workspace metadata: %v", err)
	}
}

func TestManageTaskCleanupRefusesRotatedServiceStore(t *testing.T) {
	state, repo := coderTestRoot(t), coderTestRoot(t)
	t.Setenv("CODER_HOME", state)
	gitTest(t, repo, "init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "sample.txt"), []byte("sample"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "add", "sample.txt")
	gitTest(t, repo, "-c", "user.name=Coder Test", "-c", "user.email=coder@test.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")
	id := "task-rotatedcleanup"
	endpoint, err := t3.ServiceStoreEndpoint(t3.ServiceStoreConfig{Backend: t3.ServiceStoreBackendPostgres, DSN: "postgres://user:old@db-one.example.invalid/coder"})
	if err != nil {
		t.Fatal(err)
	}
	w := workspace.Workspace{
		ID:                   id,
		Repository:           repo,
		Path:                 repo,
		Base:                 gitTest(t, repo, "rev-parse", "HEAD"),
		InPlace:              true,
		SessionBackend:       workspace.SessionBackendSharedSQL,
		SessionStoreBackend:  t3.ServiceStoreBackendPostgres,
		SessionStoreEndpoint: endpoint,
	}
	if err := os.MkdirAll(filepath.Join(state, "tasks", id), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := w.Save(state); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(t3.ServiceDir(state), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(t3.ServiceStoreConfigPath(state), []byte(`{"backend":"postgres","dsn":"postgres://user:new@db-two.example.invalid/other"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if err := manageTask(t.Context(), []string{"cleanup", id}, &stdout, &stderr); err == nil {
		t.Fatal("cleanup succeeded after service-store endpoint rotation")
	}
	if _, err := os.Stat(filepath.Join(state, "tasks", id, "workspace.json")); err != nil {
		t.Fatalf("workspace metadata must survive failed retirement validation: %v", err)
	}
}

func completeServiceMigrationRowForTest(t *testing.T, store *t3.ServiceStore, task, source, target string) {
	t.Helper()
	ctx := t.Context()
	claim := func(state, worker string) {
		t.Helper()
		migration, err := store.ServiceMigration(ctx, task)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok, err := store.ClaimServiceMigration(ctx, task, state, worker, migration.Revision); err != nil || !ok {
			t.Fatalf("claim migration %s claimed=%v err=%v", state, ok, err)
		}
	}
	if _, err := store.StartServiceMigration(ctx, task, source, target); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ActivateServiceMigration(ctx, task); err != nil {
		t.Fatal(err)
	}
	claim(t3.ServiceMigrationExport, "source-worker")
	if _, err := store.CompleteServiceMigrationExport(ctx, task, "source-worker", "migration-test.pkg", "0123456789abcdef01234567"); err != nil {
		t.Fatal(err)
	}
	claim(t3.ServiceMigrationExported, "target-worker")
	if _, err := store.RecordServiceMigrationImportSafety(ctx, task, "target-worker", "0123456789abcdef01234568"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CompleteServiceMigrationImport(ctx, task, "target-worker", "0123456789abcdef01234568"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CompleteServiceMigration(ctx, task); err != nil {
		t.Fatal(err)
	}
}

// TestManageTaskCleanupUsesCurrentAssignmentPlacement reproduces the post-
// migration reinstatement edge: a completed migration row is history, not the
// current routing authority. When authority later returns to this execution
// domain, cleanup must revoke that live assignment even though the historical
// row names another target.
func TestManageTaskCleanupUsesCurrentAssignmentPlacement(t *testing.T) {
	state, repo := coderTestRoot(t), coderTestRoot(t)
	t.Setenv("CODER_HOME", state)
	gitTest(t, repo, "init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "sample.txt"), []byte("sample"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "add", "sample.txt")
	gitTest(t, repo, "-c", "user.name=Coder Test", "-c", "user.email=coder@test.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")
	id := "task-cleanupcurrent"
	w := workspace.Workspace{
		ID:                  id,
		Repository:          repo,
		Path:                repo,
		Base:                gitTest(t, repo, "rev-parse", "HEAD"),
		InPlace:             true,
		Thread:              t3.ServiceThreadID(id),
		SessionBackend:      workspace.SessionBackendSharedSQL,
		SessionStoreBackend: t3.ServiceStoreBackendSQLite,
	}
	if err := os.MkdirAll(filepath.Join(state, "tasks", id), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := w.Save(state); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	store, err := t3.OpenServiceStoreForState(ctx, state)
	if err != nil {
		t.Fatal(err)
	}
	service, err := t3.NewService(t3.ServiceConfig{Store: store, DisableWorkers: true, Token: "test-token"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.RegisterWorkspace(t3.ServiceWorkspace{
		Name:   id,
		Config: t3.Config{Workdir: repo},
		Lock:   func(context.Context) (func() error, error) { return func() error { return nil }, nil },
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.EnqueuePrompt(ctx, id, w.Thread, "create assignment"); err != nil {
		t.Fatal(err)
	}
	localPlacement := service.ExecutionPlacement()
	historicalTarget := "coder-exec-historical-target"
	if _, err := service.BeginServiceWorkerAssignmentMigration(ctx, id, localPlacement); err != nil {
		t.Fatal(err)
	}
	if _, err := service.CompleteServiceWorkerAssignmentMigration(ctx, id, localPlacement, historicalTarget); err != nil {
		t.Fatal(err)
	}
	completeServiceMigrationRowForTest(t, store, id, localPlacement, historicalTarget)
	if _, err := service.BeginServiceWorkerAssignmentMigration(ctx, id, historicalTarget); err != nil {
		t.Fatal(err)
	}
	if _, err := service.CompleteServiceWorkerAssignmentMigration(ctx, id, historicalTarget, localPlacement); err != nil {
		t.Fatal(err)
	}
	if err := service.Close(); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	if err := manageTask(ctx, []string{"cleanup", id}, &stdout, &stderr); err != nil {
		t.Fatalf("cleanup shared-sql task: %v\nstderr: %s", err, stderr.String())
	}
	store, err = t3.OpenServiceStoreForState(ctx, state)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	assignment, err := t3.ReadStoreWorkerAssignment(ctx, store, id)
	if err != nil {
		t.Fatal(err)
	}
	if assignment.State != t3.ServiceWorkerAssignmentRevoked {
		t.Fatalf("cleanup left current local assignment %+v, want revoked tombstone", assignment)
	}
}
