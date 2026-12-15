package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/workspace"
	"github.com/threads3/threads3/log"
	"github.com/threads3/threads3/schema"
)

// TestServiceControlBranchFromReply exercises the product endpoint end to end:
// a real service invocation records the post-turn checkpoint, the branch API
// copies both the durable conversation boundary and the checkpoint file state,
// and the source task remains mutable independently afterward.
func TestServiceControlBranchFromReply(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeChatCompletionFixture(w, map[string]any{"content": "branchable reply"}, "stop")
	}))
	defer provider.Close()
	t.Setenv("OPENAI_BASE_URL", provider.URL+"/v1")
	t.Setenv("OPENAI_API_KEY", "fixture")

	repo, state := coderTestRoot(t), coderTestRoot(t)
	gitTest(t, repo, "init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "sample.txt"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "add", "sample.txt")
	gitTest(t, repo, "-c", "user.name=Coder Test", "-c", "user.email=coder@test.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")
	item, err := workspace.Prepare(t.Context(), repo, state, false)
	if err != nil {
		t.Fatal(err)
	}
	item.Model = "openai:fixture"
	item.ApprovalMode = "auto"
	item.SessionBackend = workspace.SessionBackendSharedSQL
	item.Thread = t3.ServiceThreadID(item.ID)
	if err := item.Save(state); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(item.Path, "sample.txt"), []byte("changed at branch point\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(item.Path, "untracked-branch-file.txt"), []byte("captured\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	store, err := t3.OpenServiceStore(t3.ServiceStorePath(state))
	if err != nil {
		t.Fatal(err)
	}
	service, err := t3.NewService(t3.ServiceConfig{Store: store, Workers: 1, Token: "control-token"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	exported, err := serviceWorkspaceFor(t.Context(), state, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.RegisterWorkspace(exported); err != nil {
		t.Fatal(err)
	}
	control := serviceControl{state: state, service: service}
	api := httptest.NewServer(control.handler("control-token", service.Handler()))
	defer api.Close()

	code, body := serviceControlRequest(t, api.Client(), "POST", api.URL+"/v1/threads", "control-token", map[string]string{"agent": item.ID, "id": item.Thread})
	if code != http.StatusCreated {
		t.Fatalf("create thread %d: %s", code, body)
	}
	runPath := api.URL + "/v1/threads/" + url.PathEscape(item.Thread) + "/runs"
	code, body = serviceControlRequest(t, api.Client(), "POST", runPath, "control-token", map[string]any{"agent": item.ID, "prompt": "produce a reply"})
	if code != http.StatusOK {
		t.Fatalf("run %d: %s", code, body)
	}
	var run struct {
		Status string `json:"status"`
		Error  string `json:"error"`
	}
	if err := json.Unmarshal(body, &run); err != nil {
		t.Fatal(err)
	}
	if run.Status != "done" || run.Error != "" {
		t.Fatalf("run %+v body=%s", run, body)
	}

	threadHandle, err := store.Threads.Open(t.Context(), item.Thread, log.ReadOnly)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := log.All(t.Context(), threadHandle)
	closeErr := threadHandle.Close()
	if err != nil {
		t.Fatal(err)
	}
	if closeErr != nil {
		t.Fatal(closeErr)
	}
	replyEntry := ""
	for _, entry := range entries {
		if entry.Type != log.Message.Name() {
			continue
		}
		message, err := log.Message.Decode(entry)
		if err != nil {
			t.Fatal(err)
		}
		if message.Role == schema.RoleAssistant {
			replyEntry = entry.ID
		}
	}
	if replyEntry == "" {
		t.Fatal("assistant reply entry not found")
	}

	if code, body := serviceControlRequest(t, api.Client(), "POST", api.URL+"/coder/v1/tasks/"+item.ID+"/branch", "", map[string]string{"entry_id": replyEntry, "idempotency_key": "branch-test-key-0001"}); code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated branch %d: %s", code, body)
	}
	code, body = serviceControlRequest(t, api.Client(), "POST", api.URL+"/coder/v1/tasks/"+item.ID+"/branch", "control-token", map[string]string{"entry_id": replyEntry, "idempotency_key": "branch-test-key-0001"})
	if code != http.StatusCreated {
		t.Fatalf("branch %d: %s", code, body)
	}
	var response serviceBranchResponse
	if err := json.Unmarshal(body, &response); err != nil {
		t.Fatal(err)
	}
	if response.TaskID == "" || response.Thread != t3.ServiceThreadID(response.TaskID) || response.BoundaryEntry == "" || response.Checkpoint == "" {
		t.Fatalf("branch response %+v", response)
	}
	code, retryBody := serviceControlRequest(t, api.Client(), "POST", api.URL+"/coder/v1/tasks/"+item.ID+"/branch", "control-token", map[string]string{"entry_id": replyEntry, "idempotency_key": "branch-test-key-0001"})
	if code != http.StatusOK {
		t.Fatalf("idempotent branch retry %d: %s", code, retryBody)
	}
	var retryResponse serviceBranchResponse
	if err := json.Unmarshal(retryBody, &retryResponse); err != nil {
		t.Fatal(err)
	}
	if retryResponse.TaskID != response.TaskID || retryResponse.Thread != response.Thread || retryResponse.Status != "existing" {
		t.Fatalf("idempotent retry response %+v, first %+v", retryResponse, response)
	}
	branch, err := workspace.Open(t.Context(), state, response.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if branch.Base != item.Base || branch.Repository != item.Repository || branch.Thread != response.Thread || branch.Checkpoint != response.Checkpoint {
		t.Fatalf("branch workspace %+v", branch)
	}
	if branch.PublishedURL != "" || branch.PublishedCommit != "" || len(branch.PublishPendingCommits) != 0 {
		t.Fatalf("branch inherited publication state %+v", branch)
	}
	if branch.BranchSourceTaskID != item.ID || branch.BranchBoundaryEntry != response.BoundaryEntry {
		t.Fatalf("branch provenance %q/%q, want %q/%q", branch.BranchSourceTaskID, branch.BranchBoundaryEntry, item.ID, response.BoundaryEntry)
	}
	raw, err := os.ReadFile(filepath.Join(branch.Path, "sample.txt"))
	if err != nil || string(raw) != "changed at branch point\n" {
		t.Fatalf("branch sample contents=%q err=%v", raw, err)
	}
	raw, err = os.ReadFile(filepath.Join(branch.Path, "untracked-branch-file.txt"))
	if err != nil || string(raw) != "captured\n" {
		t.Fatalf("branch untracked contents=%q err=%v", raw, err)
	}
	// HEAD remains the original base, so inherited modifications are still
	// reviewable as patch content instead of becoming an invisible new baseline.
	diff := gitTest(t, branch.Path, "diff", "--name-only", "HEAD", "--")
	if !strings.Contains(diff, "sample.txt") {
		t.Fatalf("branch diff does not include inherited modification: %q", diff)
	}
	if err := os.WriteFile(filepath.Join(item.Path, "sample.txt"), []byte("later source state\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	raw, err = os.ReadFile(filepath.Join(branch.Path, "sample.txt"))
	if err != nil || string(raw) != "changed at branch point\n" {
		t.Fatalf("source mutation changed branch contents=%q err=%v", raw, err)
	}

	sourceInfo, err := store.Threads.Stat(t.Context(), item.Thread)
	if err != nil {
		t.Fatal(err)
	}
	if sourceInfo.Entries != int64(len(entries)) {
		t.Fatalf("source thread entries changed from %d to %d", len(entries), sourceInfo.Entries)
	}
	info, err := store.Threads.Stat(t.Context(), response.Thread)
	if err != nil {
		t.Fatal(err)
	}
	if info.Header.Parent != item.Thread || info.Header.ForkedAt != response.BoundaryEntry || info.Header.Meta["agent"] != response.TaskID || info.Header.Meta["workdir"] != branch.Path {
		t.Fatalf("branch thread metadata %+v", info.Header)
	}
	ready, err := service.InputReady(t.Context(), response.Thread)
	if err != nil || !ready {
		t.Fatalf("branch thread input readiness=%v err=%v", ready, err)
	}
	inheritedSnapshot, err := service.TurnSnapshot(t.Context(), response.TaskID, response.BoundaryEntry)
	if err != nil {
		t.Fatal(err)
	}
	if inheritedSnapshot.Thread != response.Thread || inheritedSnapshot.Checkpoint != response.Checkpoint || inheritedSnapshot.Error != "" {
		t.Fatalf("inherited branch snapshot %+v", inheritedSnapshot)
	}
	code, body = serviceControlRequest(t, api.Client(), "GET", api.URL+"/coder/v1/tasks", "control-token", nil)
	if code != http.StatusOK {
		t.Fatalf("list tasks after branch %d: %s", code, body)
	}
	var tasks serviceTasksResponse
	if err := json.Unmarshal(body, &tasks); err != nil {
		t.Fatal(err)
	}
	branchTitle := ""
	for _, task := range tasks.Tasks {
		if task.TaskID == response.TaskID {
			branchTitle = task.OpeningTitle
		}
	}
	if branchTitle != "produce a reply" {
		t.Fatalf("branch opening title %q in %+v", branchTitle, tasks.Tasks)
	}
	commitRef, indexRef, metaRef, err := t3.CheckpointRefs(response.Checkpoint)
	if err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{commitRef, indexRef, metaRef} {
		gitTest(t, branch.Path, "rev-parse", "--verify", ref+"^{commit}")
	}
}

func TestPrepareBranchMaterializesFileDirectoryRefactors(t *testing.T) {
	repo, state := coderTestRoot(t), coderTestRoot(t)
	gitTest(t, repo, "init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "file-to-dir"), []byte("base file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repo, "dir-to-file"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "dir-to-file", "child.txt"), []byte("base child\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "add", "file-to-dir", "dir-to-file/child.txt")
	gitTest(t, repo, "-c", "user.name=Coder Test", "-c", "user.email=coder@test.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")
	source, err := workspace.Prepare(t.Context(), repo, state, false)
	if err != nil {
		t.Fatal(err)
	}
	// The checkpoint represents a reply whose edits inverted both path shapes:
	// a base file became a directory and a nonempty base directory became a
	// file. Branch materialization must not mistake those base-checkout bytes
	// for post-checkpoint operator work, because the branch worktree is newly
	// created and cannot contain operator work yet.
	if err := os.Remove(filepath.Join(source.Path, "file-to-dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(source.Path, "file-to-dir"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source.Path, "file-to-dir", "inner.txt"), []byte("new inner\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(source.Path, "dir-to-file")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source.Path, "dir-to-file"), []byte("new file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	checkpoint, err := t3.CreateCheckpoint(t.Context(), source.Path)
	if err != nil {
		t.Fatal(err)
	}
	commitRef, indexRef, metaRef, err := t3.CheckpointRefs(checkpoint)
	if err != nil {
		t.Fatal(err)
	}
	branchID, err := workspace.GenerateTaskID()
	if err != nil {
		t.Fatal(err)
	}
	branchThread := t3.ServiceThreadID(branchID)
	branch, err := workspace.PrepareBranch(t.Context(), state, source, branchID, branchThread, func(ctx context.Context, worktree string, draft *workspace.Workspace) error {
		if err := workspace.CopyGitRefs(ctx, source.Path, worktree, []string{commitRef, indexRef, metaRef}); err != nil {
			return err
		}
		return t3.UndoCheckpoint(ctx, worktree, checkpoint)
	})
	if err != nil {
		t.Fatalf("PrepareBranch file/directory refactor: %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(branch.Path, "file-to-dir", "inner.txt"))
	if err != nil || string(raw) != "new inner\n" {
		t.Fatalf("file-to-dir contents=%q err=%v", raw, err)
	}
	raw, err = os.ReadFile(filepath.Join(branch.Path, "dir-to-file"))
	if err != nil || string(raw) != "new file\n" {
		t.Fatalf("dir-to-file contents=%q err=%v", raw, err)
	}
}

func TestServiceControlBranchRejectsMissingSnapshot(t *testing.T) {
	repo, state := coderTestRoot(t), coderTestRoot(t)
	gitTest(t, repo, "init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "sample.txt"), []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "add", "sample.txt")
	gitTest(t, repo, "-c", "user.name=Coder Test", "-c", "user.email=coder@test.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")
	item, err := workspace.Prepare(t.Context(), repo, state, false)
	if err != nil {
		t.Fatal(err)
	}
	item.Model = "openai:fixture"
	item.ApprovalMode = "auto"
	item.SessionBackend = workspace.SessionBackendSharedSQL
	item.Thread = t3.ServiceThreadID(item.ID)
	if err := item.Save(state); err != nil {
		t.Fatal(err)
	}
	store, err := t3.OpenServiceStore(t3.ServiceStorePath(state))
	if err != nil {
		t.Fatal(err)
	}
	service, err := t3.NewService(t3.ServiceConfig{Store: store, DisableWorkers: true, Token: "control-token"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	control := serviceControl{state: state, service: service}
	api := httptest.NewServer(control.handler("control-token", service.Handler()))
	defer api.Close()

	h, err := store.Threads.Create(t.Context(), log.Header{ID: item.Thread, Meta: map[string]string{"agent": item.ID, "workdir": item.Path}})
	if err != nil {
		t.Fatal(err)
	}
	messageEntry, err := log.Message.New(schema.Message{Role: schema.RoleAssistant, Content: []schema.Block{{Type: schema.BlockText, Text: "old reply"}}})
	if err != nil {
		t.Fatal(err)
	}
	awaitEntry, err := log.Await.New(log.AwaitData{Key: "agent/input/1", Prompt: json.RawMessage(`null`)})
	if err != nil {
		t.Fatal(err)
	}
	appended, err := h.Append(t.Context(), messageEntry, awaitEntry)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	code, body := serviceControlRequest(t, api.Client(), "POST", api.URL+"/coder/v1/tasks/"+item.ID+"/branch", "control-token", map[string]string{"entry_id": appended[0].ID, "idempotency_key": "branch-test-key-0002"})
	if code != http.StatusConflict || !strings.Contains(string(body), "completed-turn file snapshot") {
		t.Fatalf("missing snapshot branch %d: %s", code, body)
	}
}

func TestBranchControlBlockLifecycleBoundaries(t *testing.T) {
	item := workspace.Workspace{ID: "task-life", SessionBackend: workspace.SessionBackendSharedSQL, Thread: t3.ServiceThreadID("task-life")}
	if err := branchControlBlock(item, t3.ServiceWorkerAssignment{}, false, nil, "local"); err != nil {
		t.Fatalf("local shared-sql branch blocked: %v", err)
	}
	legacy := item
	legacy.SessionBackend = ""
	if err := branchControlBlock(legacy, t3.ServiceWorkerAssignment{}, false, nil, "local"); !errors.Is(err, errBranchNotServiceThread) {
		t.Fatalf("legacy branch err=%v", err)
	}
	remoteAssignment := t3.ServiceWorkerAssignment{State: t3.ServiceWorkerAssignmentActive, Placement: "remote"}
	if err := branchControlBlock(item, remoteAssignment, true, nil, "local"); !errors.Is(err, errBranchRemoteWorkspace) {
		t.Fatalf("remote branch err=%v", err)
	}
	activeMigration := &t3.ServiceMigration{State: t3.ServiceMigrationExporting}
	if err := branchControlBlock(item, t3.ServiceWorkerAssignment{}, false, activeMigration, "local"); !errors.Is(err, errBranchMigrationActive) {
		t.Fatalf("active migration branch err=%v", err)
	}
	completedMigration := &t3.ServiceMigration{State: t3.ServiceMigrationCompleted}
	if err := branchControlBlock(item, t3.ServiceWorkerAssignment{}, false, completedMigration, "local"); err != nil {
		t.Fatalf("completed migration should leave object checks authoritative: %v", err)
	}
	inPlace := item
	inPlace.InPlace = true
	if err := branchControlBlock(inPlace, t3.ServiceWorkerAssignment{}, false, nil, "local"); !errors.Is(err, errBranchInPlaceWorkspace) {
		t.Fatalf("in-place branch err=%v", err)
	}
}
