package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/workspace"
)

func provisionTestRepo(t *testing.T, root, name string) string {
	t.Helper()
	repo := filepath.Join(root, name)
	if err := os.Mkdir(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	migrationTestGit(t, repo, "init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "sample.txt"), []byte("provisioned\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	migrationTestGit(t, repo, "add", "sample.txt")
	migrationTestGit(t, repo, "-c", "user.name=Coder Test", "-c", "user.email=coder@test.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")
	return repo
}

func provisionTestServices(t *testing.T, root string) (control *t3.Service, target *t3.Service, targetPlacement, targetState string) {
	t.Helper()
	// Put the shared test database at the target state's canonical SQLite path.
	// Production workers validate that workspace metadata matches their local
	// service-store configuration; using the canonical path here exercises that
	// check instead of bypassing it with a test-only fingerprint mismatch.
	targetState = filepath.Join(root, "target-state")
	dbPath := t3.ServiceStorePath(targetState)
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o700); err != nil {
		t.Fatal(err)
	}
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
	newService := func(identity string) *t3.Service {
		t.Helper()
		service, err := t3.NewService(t3.ServiceConfig{
			Store: openStore(identity), DisableWorkers: true, Token: "test-token",
			WorkerHeartbeatInterval: 20 * time.Millisecond,
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = service.Close() })
		return service
	}
	control = newService("control-identity")
	target = newService("target-identity")
	if control.ExecutionPlacement() == target.ExecutionPlacement() {
		t.Fatal("test placement identities must be distinct")
	}
	return control, target, target.ExecutionPlacement(), targetState
}

func provisionTestSpec(kind, source string) t3.ServiceProvisionSpec {
	return t3.ServiceProvisionSpec{
		Version: 1, SourceKind: kind, Source: source,
		Prompt: "implement the provisioned task", Model: "openai:coder-fixture", ApprovalMode: "auto",
	}
}

// provisionTestRoot returns temporary state whose cleanup tolerates the small
// SQLite WAL finalization window exposed by the race-enabled full suite:
// zero-length wal/shm entries have been observed for a few milliseconds after
// service Close returns, while the exact driver-internal ordering is not a
// product contract. Go's one-shot t.TempDir removal reports that transient
// state as "directory not empty". Retry only that filesystem removal and still
// fail the test if the directory does not become removable promptly, so a real
// leaked writer cannot be hidden indefinitely.
func provisionTestRoot(t *testing.T) string {
	t.Helper()
	root, err := os.MkdirTemp("", "coder-provision-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		deadline := time.Now().Add(2 * time.Second)
		for {
			err := os.RemoveAll(root)
			if err == nil {
				return
			}
			if time.Now().After(deadline) {
				t.Errorf("remove provisioning test root: %v", err)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
	return root
}

// TestRemoteProvisionPathEndToEnd proves that a control-plane row is enough to
// create a worker-local workspace: the target claims it, prepares the exact
// preallocated task identity, registers the agent, creates first-use placement
// authority and admits the first durable input. DisableWorkers keeps the test
// at the admission boundary instead of requiring a model provider.
func TestRemoteProvisionPathEndToEnd(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "offline-fixture")
	ctx := context.Background()
	root := provisionTestRoot(t)
	repo := provisionTestRepo(t, root, "source-repo")
	control, target, targetPlacement, targetState := provisionTestServices(t, root)
	taskID, err := workspace.GenerateTaskID()
	if err != nil {
		t.Fatal(err)
	}
	provision, err := control.StartRemoteServiceProvision(ctx, taskID, targetPlacement, provisionTestSpec(t3.ServiceProvisionSourcePath, repo))
	if err != nil {
		t.Fatal(err)
	}
	if provision.State != t3.ServiceProvisionPending || provision.Task != taskID {
		t.Fatalf("started provision = %+v", provision)
	}
	// The production worker path reaches provisioning through its periodic
	// workspace scan, not by invoking the provisioning helper directly. Exercise
	// that integration here; the retry/clone cases below still use the narrower
	// helper to keep their failure ordering explicit.
	if _, _, scanWarnings := scanServiceWorkspacesWithMigrations(ctx, targetState, target, ""); len(scanWarnings) != 0 {
		t.Fatalf("target scan warnings: %v", scanWarnings)
	}
	completed, err := control.ServiceProvision(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if completed.State != t3.ServiceProvisionCompleted || completed.RunID == "" {
		t.Fatalf("completed provision = %+v", completed)
	}
	item, err := workspace.Open(ctx, targetState, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if item.Repository != repo || item.Thread != t3.ServiceThreadID(taskID) || item.InPlace {
		t.Fatalf("provisioned workspace = %+v", item)
	}
	content, err := os.ReadFile(filepath.Join(item.Path, "sample.txt"))
	if err != nil || string(content) != "provisioned\n" {
		t.Fatalf("provisioned worktree content = %q, %v", content, err)
	}
	assignment, err := target.WorkerAssignment(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if assignment.State != t3.ServiceWorkerAssignmentActive || assignment.Placement != targetPlacement {
		t.Fatalf("provision assignment = %+v", assignment)
	}
	runs, err := control.RunsForAgent(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if len(runs) != 1 || runs[0].ID != completed.RunID || runs[0].Thread != item.Thread || runs[0].Status != "queued" {
		t.Fatalf("provisioned runs = %+v", runs)
	}
	// The queue row itself must carry the stable provisioning input key. This
	// is the exact-once boundary for the crash window that cannot be closed by
	// SQL alone: queue publication and provisioning completion are separate
	// transactions, so recovery depends on durable input deduplication rather
	// than on pretending they were atomic.
	db, err := sql.Open("sqlite", t3.ServiceStorePath(targetState))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var inputJSON string
	if err := db.QueryRowContext(ctx, "SELECT input FROM serve_queue WHERE id=?", completed.RunID).Scan(&inputJSON); err != nil {
		t.Fatal(err)
	}
	var input struct {
		Key string `json:"key"`
	}
	if err := json.Unmarshal([]byte(inputJSON), &input); err != nil {
		t.Fatal(err)
	}
	wantKey, err := t3.ServiceProvisionInputKey(taskID)
	if err != nil {
		t.Fatal(err)
	}
	if input.Key != wantKey {
		t.Fatalf("provisioned input key = %q, want %q (raw %s)", input.Key, wantKey, inputJSON)
	}
}

// TestRemoteProvisionCloneEndToEnd exercises the clone source form offline
// through a file URL. The resulting repository must be the worker-managed cache,
// not the operator's original checkout; this is what makes remote intake a
// materialization primitive rather than a hidden dependency on a pre-scanned
// target workspace.
func TestRemoteProvisionCloneEndToEnd(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "offline-fixture")
	ctx := context.Background()
	root := provisionTestRoot(t)
	repo := provisionTestRepo(t, root, "origin-repo")
	control, target, targetPlacement, targetState := provisionTestServices(t, root)
	cloneURL := (&url.URL{Scheme: "file", Path: repo}).String()

	taskID, err := workspace.GenerateTaskID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := control.StartRemoteServiceProvision(ctx, taskID, targetPlacement, provisionTestSpec(t3.ServiceProvisionSourceClone, cloneURL)); err != nil {
		t.Fatal(err)
	}
	if err := processServiceProvisions(ctx, targetState, target, ""); err != nil {
		t.Fatal(err)
	}
	completed, err := control.ServiceProvision(ctx, taskID)
	if err != nil || completed.State != t3.ServiceProvisionCompleted {
		t.Fatalf("completed clone provision = %+v, %v", completed, err)
	}
	item, err := workspace.Open(ctx, targetState, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if item.Repository == repo || !filepath.IsAbs(item.Repository) {
		t.Fatalf("clone repository = %q, source %q", item.Repository, repo)
	}
	expectedCache, err := provisionClonePath(targetState, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if item.Repository != expectedCache {
		t.Fatalf("clone repository = %q, want managed cache %q", item.Repository, expectedCache)
	}
	content, err := os.ReadFile(filepath.Join(item.Path, "sample.txt"))
	if err != nil || string(content) != "provisioned\n" {
		t.Fatalf("clone worktree content = %q, %v", content, err)
	}
}

// TestRemoteProvisionCloneMirrorReuseAndCleanup covers the operational cache
// contract that makes repeated large-repository intake viable: exact-source
// mirrors are shared across tasks, task clones dissociate before mirror garbage
// collection, expired mirror removal cannot damage published checkouts, and
// workspace cleanup removes the per-task clone cache only after Git worktree
// removal succeeds.
func TestRemoteProvisionCloneMirrorReuseAndCleanup(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "offline-fixture")
	ctx := context.Background()
	root := provisionTestRoot(t)
	repo := provisionTestRepo(t, root, "shared-mirror-origin")
	control, target, targetPlacement, targetState := provisionTestServices(t, root)
	cloneURL := (&url.URL{Scheme: "file", Path: repo}).String()
	provisionOne := func() workspace.Workspace {
		t.Helper()
		taskID, err := workspace.GenerateTaskID()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := control.StartRemoteServiceProvision(ctx, taskID, targetPlacement, provisionTestSpec(t3.ServiceProvisionSourceClone, cloneURL)); err != nil {
			t.Fatal(err)
		}
		if err := processServiceProvisions(ctx, targetState, target, ""); err != nil {
			t.Fatal(err)
		}
		row, err := control.ServiceProvision(ctx, taskID)
		if err != nil || row.State != t3.ServiceProvisionCompleted {
			t.Fatalf("mirror provision %s = %+v, %v", taskID, row, err)
		}
		item, err := workspace.Open(ctx, targetState, taskID)
		if err != nil {
			t.Fatal(err)
		}
		return item
	}
	first := provisionOne()
	second := provisionOne()

	mirror, err := provisionMirrorForSource(targetState, cloneURL)
	if err != nil {
		t.Fatal(err)
	}
	if !workspace.IsBareGitRepository(ctx, mirror.repository) {
		t.Fatalf("expected exact-source mirror at %q", mirror.repository)
	}
	stored, err := os.ReadFile(mirror.sourceFile)
	if err != nil || string(stored) != cloneURL {
		t.Fatalf("mirror source marker = %q, %v", stored, err)
	}
	mirrorRoot := filepath.Dir(mirror.root)
	entries, err := os.ReadDir(mirrorRoot)
	if err != nil || len(entries) != 1 || entries[0].Name() != mirror.key {
		t.Fatalf("mirror cache entries = %#v, %v; want exactly %s", entries, err, mirror.key)
	}
	// --dissociate is a safety invariant, not a performance detail: mirror GC
	// may delete the cache while task workspaces remain active review evidence.
	for _, item := range []workspace.Workspace{first, second} {
		alternates := filepath.Join(item.Repository, ".git", "objects", "info", "alternates")
		if _, err := os.Lstat(alternates); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("task clone %s retains mirror alternates dependency: %v", item.ID, err)
		}
	}

	// Expire the shared mirror and run the same maintenance path used by worker
	// scans. Deleting it must be independent of both task clones because their
	// objects were copied during clone construction.
	old := time.Now().Add(-(provisionMirrorRetention + time.Hour))
	if err := os.Chtimes(mirror.usedFile, old, old); err != nil {
		t.Fatal(err)
	}
	invalidMirror := filepath.Join(mirrorRoot, "foreign-cache-name")
	if err := os.MkdirAll(invalidMirror, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cleanupProvisionMirrors(ctx, targetState); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(invalidMirror); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("foreign mirror cache entry after cleanup: %v", err)
	}
	if _, err := os.Stat(mirror.root); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired mirror cache after cleanup: %v", err)
	}
	for _, item := range []workspace.Workspace{first, second} {
		if _, err := workspace.Open(ctx, targetState, item.ID); err != nil {
			t.Fatalf("mirror cleanup damaged task %s: %v", item.ID, err)
		}
		if content, err := os.ReadFile(filepath.Join(item.Path, "sample.txt")); err != nil || string(content) != "provisioned\n" {
			t.Fatalf("task %s content after mirror cleanup = %q, %v", item.ID, content, err)
		}
	}

	// Successful workspace cleanup owns the final per-task source lifecycle:
	// once the worktree registration is gone, the provision clone cache is not
	// audit evidence and must not leak one repository copy per completed task.
	for _, item := range []workspace.Workspace{first, second} {
		cacheRoot := filepath.Dir(item.Repository)
		if err := workspace.Cleanup(ctx, targetState, item.ID); err != nil {
			t.Fatalf("cleanup provisioned workspace %s: %v", item.ID, err)
		}
		if _, err := os.Stat(cacheRoot); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("provision source cache for %s after cleanup: %v", item.ID, err)
		}
	}
}

// TestProvisionCleanupPreservesStashedChanges reproduces the hidden data-loss
// case in clean-worktree validation: git stash push makes the checkout clean
// without making the operator's edit disposable. Because a provisioned cache
// is also the repository that stores refs/stash, cleanup must fail before
// worktree removal rather than deleting that repository as pure cache.
func TestProvisionCleanupPreservesStashedChanges(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "offline-fixture")
	ctx := context.Background()
	root := provisionTestRoot(t)
	repo := provisionTestRepo(t, root, "stash-cleanup-origin")
	control, target, targetPlacement, targetState := provisionTestServices(t, root)
	cloneURL := (&url.URL{Scheme: "file", Path: repo}).String()
	taskID, err := workspace.GenerateTaskID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := control.StartRemoteServiceProvision(ctx, taskID, targetPlacement, provisionTestSpec(t3.ServiceProvisionSourceClone, cloneURL)); err != nil {
		t.Fatal(err)
	}
	if err := processServiceProvisions(ctx, targetState, target, ""); err != nil {
		t.Fatal(err)
	}
	item, err := workspace.Open(ctx, targetState, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(item.Path, "sample.txt"), []byte("operator stash\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	migrationTestGit(t, item.Path, "stash", "push", "-m", "operator work")
	if err := workspace.Cleanup(ctx, targetState, taskID); err == nil {
		t.Fatal("cleanup succeeded while provision repository held a stash")
	}
	if !workspace.IsGitWorktree(ctx, item.Path) {
		t.Fatalf("stash-safe cleanup removed the worktree before failing")
	}
	if stash := migrationTestGit(t, item.Repository, "stash", "list"); !strings.Contains(stash, "operator work") {
		t.Fatalf("operator stash missing after failed cleanup: %q", stash)
	}
}

// TestProvisionCleanupPreservesSharedCloneRepository reproduces the shared-
// metadata edge: a second task can legitimately use the first task's clone as
// its parent repository. The first task's exact cache-ownership rule must not
// turn cleanup into deletion of metadata still referenced by that second
// worktree. Once both tasks are cleaned, the last cleanup should collect the
// provision-owned cache rather than leaking it forever.
func TestProvisionCleanupPreservesSharedCloneRepository(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "offline-fixture")
	ctx := context.Background()
	root := provisionTestRoot(t)
	repo := provisionTestRepo(t, root, "shared-clone-cleanup-origin")
	control, target, targetPlacement, targetState := provisionTestServices(t, root)
	cloneURL := (&url.URL{Scheme: "file", Path: repo}).String()
	firstID, err := workspace.GenerateTaskID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := control.StartRemoteServiceProvision(ctx, firstID, targetPlacement, provisionTestSpec(t3.ServiceProvisionSourceClone, cloneURL)); err != nil {
		t.Fatal(err)
	}
	if err := processServiceProvisions(ctx, targetState, target, ""); err != nil {
		t.Fatal(err)
	}
	first, err := workspace.Open(ctx, targetState, firstID)
	if err != nil {
		t.Fatal(err)
	}
	secondID, err := workspace.GenerateTaskID()
	if err != nil {
		t.Fatal(err)
	}
	second, err := workspace.PrepareWithID(ctx, first.Repository, targetState, false, secondID)
	if err != nil {
		t.Fatal(err)
	}
	if err := workspace.Cleanup(ctx, targetState, firstID); err != nil {
		t.Fatalf("cleanup first shared clone task: %v", err)
	}
	if _, err := workspace.Open(ctx, targetState, second.ID); err != nil {
		t.Fatalf("first cleanup broke second shared clone task: %v", err)
	}
	if err := workspace.Cleanup(ctx, targetState, second.ID); err != nil {
		t.Fatalf("cleanup final shared clone task: %v", err)
	}
	if _, err := os.Stat(filepath.Dir(first.Repository)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("shared provision source cache after final cleanup: %v", err)
	}
}

// TestProvisionMirrorExactSourceReset proves the digest directory is not by
// itself proof of repository identity. A corrupted or foreign source marker
// makes the cache invalid; provisioning must reset that provision-owned mirror
// rather than borrowing objects across repository boundaries.
func TestProvisionMirrorExactSourceReset(t *testing.T) {
	ctx := context.Background()
	root := provisionTestRoot(t)
	origin := provisionTestRepo(t, root, "exact-source-origin")
	state := filepath.Join(root, "state")
	cloneURL := (&url.URL{Scheme: "file", Path: origin}).String()
	taskID, err := workspace.GenerateTaskID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := materializeProvisionClone(ctx, state, taskID, cloneURL); err != nil {
		t.Fatal(err)
	}
	mirror, err := provisionMirrorForSource(state, cloneURL)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mirror.sourceFile, []byte("file:///foreign-repository"), 0o600); err != nil {
		t.Fatal(err)
	}
	secondID, err := workspace.GenerateTaskID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := materializeProvisionClone(ctx, state, secondID, cloneURL); err != nil {
		t.Fatal(err)
	}
	stored, err := os.ReadFile(mirror.sourceFile)
	if err != nil || string(stored) != cloneURL {
		t.Fatalf("foreign mirror marker was not reset: %q, %v", stored, err)
	}

	// A symlinked marker is likewise invalid cache shape. Reuse must not follow
	// it and write outside the worker state tree; the provision-owned mirror is
	// reset instead, leaving the external target absent.
	outside := filepath.Join(root, "outside-marker")
	if err := os.Remove(mirror.sourceFile); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, mirror.sourceFile); err != nil {
		t.Fatal(err)
	}
	thirdID, err := workspace.GenerateTaskID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := materializeProvisionClone(ctx, state, thirdID, cloneURL); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(outside); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("symlinked mirror marker escaped worker state: %v", err)
	}
	stored, err = os.ReadFile(mirror.sourceFile)
	if err != nil || string(stored) != cloneURL {
		t.Fatalf("symlinked mirror marker was not reset: %q, %v", stored, err)
	}
}

// TestRemoteProvisionExplicitRetry covers operator recovery after a failed
// materialization. The failed row is durable evidence, explicit retry returns
// it to pending, and the worker can then create the same preallocated task ID
// because no workspace.json ever reached publication in the first attempt.
func TestRemoteProvisionExplicitRetry(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "offline-fixture")
	ctx := context.Background()
	root := provisionTestRoot(t)
	control, target, targetPlacement, targetState := provisionTestServices(t, root)
	missingRepo := filepath.Join(root, "late-repo")

	taskID, err := workspace.GenerateTaskID()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := control.StartRemoteServiceProvision(ctx, taskID, targetPlacement, provisionTestSpec(t3.ServiceProvisionSourcePath, missingRepo)); err != nil {
		t.Fatal(err)
	}
	if err := processServiceProvisions(ctx, targetState, target, ""); err != nil {
		t.Fatal(err)
	}
	failed, err := control.ServiceProvision(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if failed.State != t3.ServiceProvisionFailed || failed.Error == "" {
		t.Fatalf("failed provision = %+v", failed)
	}

	repo := provisionTestRepo(t, root, "late-repo")
	if repo != missingRepo {
		t.Fatalf("fixture repo = %q, want %q", repo, missingRepo)
	}
	if _, err := control.RetryServiceProvision(ctx, taskID); err != nil {
		t.Fatal(err)
	}
	if err := processServiceProvisions(ctx, targetState, target, ""); err != nil {
		t.Fatal(err)
	}
	completed, err := control.ServiceProvision(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if completed.State != t3.ServiceProvisionCompleted || completed.RunID == "" {
		t.Fatalf("retried provision = %+v", completed)
	}
	if _, err := workspace.Open(ctx, targetState, taskID); err != nil {
		t.Fatal(err)
	}
}

// TestRemoteIntakeControlAPI covers the authenticated control-plane half of
// the workflow: validation, durable row creation, console listing and the
// pending-only cancellation edge. Worker execution is covered separately by
// the end-to-end tests above, so this fixture intentionally uses a placement
// with no worker and proves that intake remains durable rather than requiring
// the target to be online at admission time.
func TestRemoteIntakeControlAPI(t *testing.T) {
	ctx := context.Background()
	root := provisionTestRoot(t)
	state := filepath.Join(root, "state")
	store, err := t3.OpenServiceStoreForState(ctx, state)
	if err != nil {
		t.Fatal(err)
	}
	service, err := t3.NewService(t3.ServiceConfig{Store: store, DisableWorkers: true, Token: "control-token"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = service.Close() })
	control := serviceControl{state: state, service: service, launch: taskLaunchSettings{Model: "openai:coder-fixture", ApprovalMode: "ask"}}
	api := httptest.NewServer(control.handler("control-token", service.Handler()))
	defer api.Close()

	placement := "coder-exec-target"
	body := map[string]any{
		"repo":      filepath.Join(root, "missing-on-control-plane"),
		"placement": placement,
		"prompt":    "remote intake api test",
	}
	code, raw := serviceControlRequest(t, api.Client(), "POST", api.URL+"/coder/v1/tasks/intake", "control-token", body)
	if code != http.StatusAccepted {
		t.Fatalf("remote intake %d: %s", code, raw)
	}
	var intake serviceIntakeResponse
	if err := json.Unmarshal(raw, &intake); err != nil {
		t.Fatal(err)
	}
	if intake.TaskID == "" || intake.RunID != "" || intake.Status != t3.ServiceProvisionPending || intake.TargetPlacement != placement {
		t.Fatalf("remote intake response %+v", intake)
	}

	code, raw = serviceControlRequest(t, api.Client(), "GET", api.URL+"/coder/v1/provisions", "control-token", nil)
	if code != http.StatusOK {
		t.Fatalf("list provisions %d: %s", code, raw)
	}
	var listed struct {
		Provisions []t3.ServiceProvision `json:"provisions"`
	}
	if err := json.Unmarshal(raw, &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed.Provisions) != 1 || listed.Provisions[0].Task != intake.TaskID || listed.Provisions[0].Spec.Prompt != "remote intake api test" {
		t.Fatalf("listed provisions %+v", listed.Provisions)
	}

	code, raw = serviceControlRequest(t, api.Client(), "POST", api.URL+"/coder/v1/provisions/"+intake.TaskID+"/cancel", "control-token", nil)
	if code != http.StatusOK {
		t.Fatalf("cancel provision %d: %s", code, raw)
	}
	var cancelled serviceProvisionResponse
	if err := json.Unmarshal(raw, &cancelled); err != nil {
		t.Fatal(err)
	}
	if cancelled.Provision.State != t3.ServiceProvisionCancelled {
		t.Fatalf("cancelled provision %+v", cancelled.Provision)
	}

	bad := map[string]any{
		"clone_url": "https://user:secret@example.com/owner/repo.git",
		"placement": placement,
		"prompt":    "must reject credentials",
	}
	if code, raw = serviceControlRequest(t, api.Client(), "POST", api.URL+"/coder/v1/tasks/intake", "control-token", bad); code != http.StatusBadRequest {
		t.Fatalf("credential clone intake %d: %s", code, raw)
	}
}

func TestValidateProvisionCloneSource(t *testing.T) {
	valid := []string{
		"https://example.com/owner/repo.git",
		"ssh://git@example.com/owner/repo.git",
		"file:///srv/mirrors/repo",
	}
	for _, raw := range valid {
		if err := validateProvisionCloneSource(raw); err != nil {
			t.Fatalf("valid clone source %q rejected: %v", raw, err)
		}
	}
	invalid := []string{
		"https://user:secret@example.com/owner/repo.git",
		"git://example.com/owner/repo.git",
		"file:///repo?x=1",
		"https:///owner/repo.git",
		"ext::ssh example.com %S repo",
	}
	for _, raw := range invalid {
		if err := validateProvisionCloneSource(raw); err == nil {
			t.Fatalf("invalid clone source %q accepted", raw)
		}
	}
}

// TestRemoteProvisionRetryRemovesStaleWorktreeRegistration reproduces the
// crash window after Git has registered the task worktree but before
// workspace.json was published. Recovery may delete the incomplete task files,
// but it must first unregister that provision-owned worktree; otherwise Git
// refuses to add the same path on the corrected retry even though no durable
// workspace evidence survived.
func TestRemoteProvisionRetryRemovesStaleWorktreeRegistration(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "offline-fixture")
	ctx := context.Background()
	root := provisionTestRoot(t)
	repo := provisionTestRepo(t, root, "stale-worktree-repo")
	control, target, targetPlacement, targetState := provisionTestServices(t, root)
	taskID, err := workspace.GenerateTaskID()
	if err != nil {
		t.Fatal(err)
	}
	taskDir, err := workspace.TaskDir(targetState, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(taskDir, 0o700); err != nil {
		t.Fatal(err)
	}
	migrationTestGit(t, repo, "worktree", "add", "--detach", "--", filepath.Join(taskDir, "worktree"), "HEAD")
	if _, err := control.StartRemoteServiceProvision(ctx, taskID, targetPlacement, provisionTestSpec(t3.ServiceProvisionSourcePath, repo)); err != nil {
		t.Fatal(err)
	}
	if err := processServiceProvisions(ctx, targetState, target, ""); err != nil {
		t.Fatal(err)
	}
	completed, err := control.ServiceProvision(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if completed.State != t3.ServiceProvisionCompleted {
		t.Fatalf("stale worktree recovery provision = %+v", completed)
	}
}

// TestRemoteProvisionRetryRefreshesEmptyClone reproduces the empty-upstream
// recovery case: cloning an unborn repository is a valid Git worktree but not a
// usable coder base. Retry must not treat Git-root validity alone as a complete
// materialization proof, or the worker-managed cache would pin the empty result
// even after the upstream repository gains its first commit.
func TestRemoteProvisionRetryRefreshesEmptyClone(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "offline-fixture")
	ctx := context.Background()
	root := provisionTestRoot(t)
	origin := filepath.Join(root, "empty-origin")
	if err := os.Mkdir(origin, 0o700); err != nil {
		t.Fatal(err)
	}
	migrationTestGit(t, origin, "init", "-q")
	control, target, targetPlacement, targetState := provisionTestServices(t, root)
	taskID, err := workspace.GenerateTaskID()
	if err != nil {
		t.Fatal(err)
	}
	cloneURL := (&url.URL{Scheme: "file", Path: origin}).String()
	if _, err := control.StartRemoteServiceProvision(ctx, taskID, targetPlacement, provisionTestSpec(t3.ServiceProvisionSourceClone, cloneURL)); err != nil {
		t.Fatal(err)
	}
	if err := processServiceProvisions(ctx, targetState, target, ""); err != nil {
		t.Fatal(err)
	}
	failed, err := control.ServiceProvision(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if failed.State != t3.ServiceProvisionFailed {
		t.Fatalf("empty clone provision = %+v", failed)
	}
	if err := os.WriteFile(filepath.Join(origin, "sample.txt"), []byte("now committed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	migrationTestGit(t, origin, "add", "sample.txt")
	migrationTestGit(t, origin, "-c", "user.name=Coder Test", "-c", "user.email=coder@test.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "first commit")
	if _, err := control.RetryServiceProvision(ctx, taskID); err != nil {
		t.Fatal(err)
	}
	if err := processServiceProvisions(ctx, targetState, target, ""); err != nil {
		t.Fatal(err)
	}
	completed, err := control.ServiceProvision(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if completed.State != t3.ServiceProvisionCompleted {
		t.Fatalf("retried empty clone provision = %+v", completed)
	}
}

// TestRemoteProvisionRecoveryPreservesInitialCheckpoint reproduces the crash
// window after first-input admission but before the provisioning row reached
// completed. The first run may already have edited the worktree. Recovery must
// treat workspace.json as the immutable launch record in that case; recapturing
// a “starting” checkpoint from the modified checkout would make default undo
// preserve edits that happened after admission.
func TestRemoteProvisionRecoveryPreservesInitialCheckpoint(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "offline-fixture")
	ctx := context.Background()
	root := provisionTestRoot(t)
	repo := provisionTestRepo(t, root, "checkpoint-recovery-repo")
	control, target, targetPlacement, targetState := provisionTestServices(t, root)
	taskID, err := workspace.GenerateTaskID()
	if err != nil {
		t.Fatal(err)
	}
	provision, err := control.StartRemoteServiceProvision(ctx, taskID, targetPlacement, provisionTestSpec(t3.ServiceProvisionSourcePath, repo))
	if err != nil {
		t.Fatal(err)
	}
	if err := processServiceProvisions(ctx, targetState, target, ""); err != nil {
		t.Fatal(err)
	}
	before, err := workspace.Open(ctx, targetState, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if before.Checkpoint == "" {
		t.Fatal("initial provision missing checkpoint")
	}
	if err := os.WriteFile(filepath.Join(before.Path, "sample.txt"), []byte("edited after admission\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runID, _, err := executeServiceProvision(ctx, targetState, target, "", provision)
	if err != nil {
		t.Fatal(err)
	}
	if runID == "" {
		t.Fatal("recovery did not reach queue admission")
	}
	after, err := workspace.Open(ctx, targetState, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Checkpoint != before.Checkpoint {
		t.Fatalf("recovery checkpoint = %q, want original %q", after.Checkpoint, before.Checkpoint)
	}
}

// TestRemoteProvisionCloneDeadline reproduces the network/credential stall
// class with a TCP listener that accepts SSH but never speaks the protocol.
// Renewal must not keep that row alive forever: the worker-local execution has
// a fixed deadline, after which processing returns an operator-visible failure
// instead of starving every later intake item indefinitely.
func TestRemoteProvisionCloneDeadline(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "offline-fixture")
	root := provisionTestRoot(t)
	_, target, targetPlacement, targetState := provisionTestServices(t, root)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_, _ = io.Copy(io.Discard, conn)
			}()
		}
	}()
	ctx := context.Background()
	taskID, err := workspace.GenerateTaskID()
	if err != nil {
		t.Fatal(err)
	}
	cloneURL := "ssh://git@" + listener.Addr().String() + "/owner/repo.git"
	started, err := target.StartRemoteServiceProvision(ctx, taskID, targetPlacement, provisionTestSpec(t3.ServiceProvisionSourceClone, cloneURL))
	if err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := target.ClaimServiceProvision(ctx, taskID, started.Revision)
	if err != nil || !ok {
		t.Fatalf("claim stalled provision = %v %v", ok, err)
	}
	before := time.Now()
	_, _, err = executeServiceProvisionWithRenewalDeadline(ctx, targetState, target, "", claimed, 200*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), "deadline") {
		t.Fatalf("stalled clone error = %v", err)
	}
	if elapsed := time.Since(before); elapsed > 5*time.Second {
		t.Fatalf("stalled clone deadline took %s", elapsed)
	}
}

// TestRemoteProvisionRecoveryAcceptsUnchangedPolicy reproduces the recovery
// false mismatch caused by workspace.json's indented encoding of RawMessage.
// The policy bytes are immutable launch evidence, but JSON whitespace is not
// semantic evidence; recovery must compare the same document, not require the
// exact pre-save byte spelling.
func TestRemoteProvisionRecoveryAcceptsUnchangedPolicy(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "offline-fixture")
	ctx := context.Background()
	root := provisionTestRoot(t)
	repo := provisionTestRepo(t, root, "policy-recovery-repo")
	control, target, targetPlacement, targetState := provisionTestServices(t, root)
	taskID, err := workspace.GenerateTaskID()
	if err != nil {
		t.Fatal(err)
	}
	spec := provisionTestSpec(t3.ServiceProvisionSourcePath, repo)
	spec.Policy = json.RawMessage(`{"rules":[{"effect":"allow","commands":["git status"]}]}`)
	provision, err := control.StartRemoteServiceProvision(ctx, taskID, targetPlacement, spec)
	if err != nil {
		t.Fatal(err)
	}
	if err := processServiceProvisions(ctx, targetState, target, ""); err != nil {
		t.Fatal(err)
	}
	if _, _, err := executeServiceProvision(ctx, targetState, target, "", provision); err != nil {
		t.Fatalf("recovery with unchanged policy: %v", err)
	}
}

// TestProvisionCloneCancellationDoesNotDeleteCache reproduces the destructive
// cancellation edge in cache recovery. A valid clone may already be shared Git
// metadata for a published task worktree. Context cancellation is a reason to
// stop before mutation, never evidence that the cache is partial or empty.
func TestProvisionCloneCancellationDoesNotDeleteCache(t *testing.T) {
	ctx := context.Background()
	root := provisionTestRoot(t)
	origin := provisionTestRepo(t, root, "cancel-cache-origin")
	state := filepath.Join(root, "state")
	taskID, err := workspace.GenerateTaskID()
	if err != nil {
		t.Fatal(err)
	}
	cloneURL := (&url.URL{Scheme: "file", Path: origin}).String()
	cache, err := materializeProvisionClone(ctx, state, taskID, cloneURL)
	if err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = materializeProvisionClone(cancelled, state, taskID, cloneURL)
	if err == nil {
		t.Fatal("cancelled clone materialization unexpectedly succeeded")
	}
	if !workspace.IsGitWorktree(ctx, cache) {
		t.Fatalf("cancellation destroyed provision clone cache at %q", cache)
	}
}

// TestProvisionCloneCancellationSkipsFallbackReset reproduces the retry-erasure
// race at the exact destructive boundary: the initial cache reset has finished
// and the mirror clone is stalled when cancellation arrives. A retry may then
// populate the same provision-owned directory as soon as the outer worker lock
// is released, so post-cancellation fallback must not remove that directory
// merely to try a direct clone.
func TestProvisionCloneCancellationSkipsFallbackReset(t *testing.T) {
	root := provisionTestRoot(t)
	state := filepath.Join(root, "state")
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			accepted <- conn
		}
	}()
	taskID, err := workspace.GenerateTaskID()
	if err != nil {
		t.Fatal(err)
	}
	cloneURL := "ssh://git@" + listener.Addr().String() + "/owner/repo.git"
	clonePath, err := provisionClonePath(state, taskID)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := materializeProvisionClone(ctx, state, taskID, cloneURL)
		done <- err
	}()
	var conn net.Conn
	select {
	case conn = <-accepted:
	case <-time.After(5 * time.Second):
		t.Fatal("stalled clone did not connect")
	}
	defer conn.Close()
	// Connection acceptance proves the initial pre-clone reset has already run.
	// The marker stands in for retry output that can appear immediately after
	// the outer provisioning lock is released; it is deliberately inside the
	// provision-owned cache because that is exactly the directory fallback reset
	// used to remove after cancellation.
	marker := filepath.Join(filepath.Dir(clonePath), "retry-marker")
	if err := os.WriteFile(marker, []byte("retry"), 0o600); err != nil {
		t.Fatal(err)
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancelled mirror clone unexpectedly succeeded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled clone materialization did not finish")
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("cancelled fallback reset removed retry marker: %v", err)
	}
}

// TestRemoteProvisionRetryRetiredPlacementHTTPConflict reproduces the operator
// API mapping for the permanent lifecycle rejection. The underlying conflict
// is expected operator-visible state, not an internal server failure; the REST
// surface must preserve that distinction for console clients.
func TestRemoteProvisionRetryRetiredPlacementHTTPConflict(t *testing.T) {
	ctx := context.Background()
	root := provisionTestRoot(t)
	state := filepath.Join(root, "state")
	store, err := t3.OpenServiceStoreForState(ctx, state)
	if err != nil {
		t.Fatal(err)
	}
	service, err := t3.NewService(t3.ServiceConfig{Store: store, DisableWorkers: true, Token: "control-token"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = service.Close() })
	control := serviceControl{state: state, service: service, launch: taskLaunchSettings{Model: "openai:coder-fixture", ApprovalMode: "ask"}}
	api := httptest.NewServer(control.handler("control-token", service.Handler()))
	defer api.Close()
	placement := "coder-exec-retired-target"
	code, raw := serviceControlRequest(t, api.Client(), "POST", api.URL+"/coder/v1/tasks/intake", "control-token", map[string]any{
		"repo": filepath.Join(root, "missing-on-control-plane"), "placement": placement, "prompt": "retry retired placement",
	})
	if code != http.StatusAccepted {
		t.Fatalf("remote intake %d: %s", code, raw)
	}
	var intake serviceIntakeResponse
	if err := json.Unmarshal(raw, &intake); err != nil {
		t.Fatal(err)
	}
	started, err := service.ServiceProvision(ctx, intake.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := store.ClaimServiceProvision(ctx, intake.TaskID, "worker-retired", started.Revision)
	if err != nil || !ok {
		t.Fatalf("claim retired API row = %v %v", ok, err)
	}
	if _, err := store.FailServiceProvision(ctx, intake.TaskID, "worker-retired", claimed.Revision, errors.New("clone failed")); err != nil {
		t.Fatal(err)
	}
	if err := service.DecommissionServicePlacement(ctx, placement); err != nil {
		t.Fatal(err)
	}
	code, raw = serviceControlRequest(t, api.Client(), "POST", api.URL+"/coder/v1/provisions/"+intake.TaskID+"/retry", "control-token", nil)
	if code != http.StatusConflict {
		t.Fatalf("retired provision retry HTTP status = %d: %s", code, raw)
	}
}
