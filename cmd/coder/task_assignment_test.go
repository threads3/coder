package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/workspace"
)

func TestManageTaskCleanupRetiresSharedSQLAssignment(t *testing.T) {
	state, repo := t.TempDir(), t.TempDir()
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

func TestManageTaskCleanupRefusesRotatedServiceStore(t *testing.T) {
	state, repo := t.TempDir(), t.TempDir()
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
