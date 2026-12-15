package t3

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/threads3/threads3/log"
	"github.com/threads3/threads3/schema"
)

func runBranchTestGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com", "GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func initBranchTestRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	runBranchTestGit(t, dir, "init")
	if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runBranchTestGit(t, dir, "add", "file.txt")
	runBranchTestGit(t, dir, "commit", "-m", "initial")
	return dir
}

func TestServiceCompletedTurnRecordsBranchSnapshot(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		sseReply(w, map[string]any{"content": "branch snapshot reply"}, "stop")
	}))
	defer provider.Close()
	t.Setenv("OPENAI_BASE_URL", provider.URL+"/v1")
	t.Setenv("OPENAI_API_KEY", "fixture")

	workdir := initBranchTestRepo(t)
	if err := os.WriteFile(filepath.Join(workdir, "untracked.txt"), []byte("captured\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := OpenServiceStore(ServiceStorePath(serviceTestRoot(t)))
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(ServiceConfig{Store: store, Workers: 1, Token: "test-token"}, []ServiceWorkspace{{
		Name:   "task-branch-snapshot",
		Config: Config{Workdir: workdir, ConfigDir: t.TempDir(), Model: "openai:fixture", ApprovalMode: "auto"},
		Lock:   func(context.Context) (func() error, error) { return func() error { return nil }, nil },
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	api := httptest.NewServer(service.Handler())
	defer api.Close()

	request := func(method, path string, body any) (int, []byte) {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequestWithContext(t.Context(), method, api.URL+path, bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer test-token")
		resp, err := api.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		response, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, response
	}
	code, body := request("POST", "/v1/threads", map[string]string{"agent": "task-branch-snapshot"})
	if code != http.StatusCreated {
		t.Fatalf("create thread %d: %s", code, body)
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(body, &created); err != nil {
		t.Fatal(err)
	}
	code, body = request("POST", "/v1/threads/"+url.PathEscape(created.ID)+"/runs", map[string]any{"agent": "task-branch-snapshot", "prompt": "reply"})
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
		t.Fatalf("run %+v", run)
	}

	snapshots, err := service.TurnSnapshotsForTask(t.Context(), "task-branch-snapshot", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(snapshots) != 1 {
		t.Fatalf("snapshots %+v", snapshots)
	}
	snapshot := snapshots[0]
	if snapshot.Checkpoint == "" || snapshot.Error != "" || snapshot.Thread != created.ID {
		t.Fatalf("snapshot %+v", snapshot)
	}
	commitRef, indexRef, metaRef, err := CheckpointRefs(snapshot.Checkpoint)
	if err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{commitRef, indexRef, metaRef} {
		if out := runBranchTestGit(t, workdir, "rev-parse", "--verify", ref+"^{commit}"); len(out) != 40 {
			t.Fatalf("checkpoint ref %s resolved to %q", ref, out)
		}
	}

	h, err := store.Threads.Open(t.Context(), created.ID, log.ReadOnly)
	if err != nil {
		t.Fatal(err)
	}
	entries, err := log.All(t.Context(), h)
	closeErr := h.Close()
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
		if message.Role == schema.RoleAssistant && len(message.Content) != 0 {
			replyEntry = entry.ID
		}
	}
	if replyEntry == "" {
		t.Fatal("assistant reply entry not found")
	}
	boundary, err := service.BranchInputBoundaryForReply(t.Context(), created.ID, replyEntry)
	if err != nil {
		t.Fatal(err)
	}
	if boundary != snapshot.BoundaryEntry {
		t.Fatalf("reply boundary %q snapshot boundary %q", boundary, snapshot.BoundaryEntry)
	}
}

func TestServiceForkInputBoundaryRebindsWorkspaceMetadata(t *testing.T) {
	store, err := OpenServiceStore(ServiceStorePath(serviceTestRoot(t)))
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(ServiceConfig{Store: store, DisableWorkers: true, Token: "test-token"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()

	source := ServiceThreadID("task-source")
	h, err := store.Threads.Create(t.Context(), log.Header{ID: source, Meta: map[string]string{"agent": "task-source", "workdir": "/source"}})
	if err != nil {
		t.Fatal(err)
	}
	messageEntry, err := log.Message.New(schema.Message{Role: schema.RoleAssistant, Content: []schema.Block{{Type: schema.BlockText, Text: "reply"}}})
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
	if len(appended) != 2 {
		t.Fatalf("appended %d entries", len(appended))
	}
	boundary, err := service.BranchInputBoundaryForReply(t.Context(), source, appended[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if boundary != appended[1].ID {
		t.Fatalf("boundary %q want %q", boundary, appended[1].ID)
	}
	target := ServiceThreadID("task-branch")
	if err := service.ForkInputBoundary(t.Context(), source, boundary, target, "task-branch", "/branch"); err != nil {
		t.Fatal(err)
	}
	info, err := store.Threads.Stat(t.Context(), target)
	if err != nil {
		t.Fatal(err)
	}
	if info.Header.Parent != source || info.Header.ForkedAt != boundary {
		t.Fatalf("fork provenance %+v", info.Header)
	}
	if info.Header.Meta["agent"] != "task-branch" || info.Header.Meta["workdir"] != "/branch" || info.Header.Meta["thread"] != target {
		t.Fatalf("fork metadata %#v", info.Header.Meta)
	}
	if err := service.ForkInputBoundary(t.Context(), source, boundary, target, "task-branch", "/branch"); err != nil {
		t.Fatalf("complete fork retry should be idempotent: %v", err)
	}
	residueTarget := ServiceThreadID("task-branch-residue")
	residue, err := store.Threads.Create(t.Context(), log.Header{ID: residueTarget, Parent: source, ForkedAt: boundary, Meta: map[string]string{"agent": "task-branch-residue", "thread": residueTarget, "workdir": "/branch-residue"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := residue.Close(); err != nil {
		t.Fatal(err)
	}
	if err := service.ForkInputBoundary(t.Context(), source, boundary, residueTarget, "task-branch-residue", "/branch-residue"); err != nil {
		t.Fatalf("empty unpublished fork residue should be replaced: %v", err)
	}
	residueInfo, err := store.Threads.Stat(t.Context(), residueTarget)
	if err != nil {
		t.Fatal(err)
	}
	if residueInfo.Entries != info.Entries {
		t.Fatalf("recovered residue entries %d want %d", residueInfo.Entries, info.Entries)
	}
}

func TestBranchInputBoundaryRejectsNonFinalReplies(t *testing.T) {
	store, err := OpenServiceStore(ServiceStorePath(serviceTestRoot(t)))
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(ServiceConfig{Store: store, DisableWorkers: true, Token: "test-token"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()

	assistantText := func(text string) log.Entry {
		t.Helper()
		entry, err := log.Message.New(schema.Message{Role: schema.RoleAssistant, Content: []schema.Block{{Type: schema.BlockText, Text: text}}})
		if err != nil {
			t.Fatal(err)
		}
		return entry
	}
	userText := func(text string) log.Entry {
		t.Helper()
		entry, err := log.Message.New(schema.Message{Role: schema.RoleUser, Content: []schema.Block{{Type: schema.BlockText, Text: text}}})
		if err != nil {
			t.Fatal(err)
		}
		return entry
	}
	inputAwait := func(key string) log.Entry {
		t.Helper()
		entry, err := log.Await.New(log.AwaitData{Key: key, Prompt: json.RawMessage(`null`)})
		if err != nil {
			t.Fatal(err)
		}
		return entry
	}
	writeThread := func(name string, entries ...log.Entry) (string, []log.Entry) {
		t.Helper()
		thread := ServiceThreadID(name)
		h, err := store.Threads.Create(t.Context(), log.Header{ID: thread})
		if err != nil {
			t.Fatal(err)
		}
		appended, err := h.Append(t.Context(), entries...)
		if err != nil {
			t.Fatal(err)
		}
		if err := h.Close(); err != nil {
			t.Fatal(err)
		}
		return thread, appended
	}

	toolUse, err := log.Message.New(schema.Message{Role: schema.RoleAssistant, Content: []schema.Block{{Type: schema.BlockToolUse, ToolCallID: "call", ToolName: "bash"}}})
	if err != nil {
		t.Fatal(err)
	}
	toolThread, toolEntries := writeThread("task-branch-tool", toolUse, inputAwait("agent/input/tool"))
	if _, err := service.BranchInputBoundaryForReply(t.Context(), toolThread, toolEntries[0].ID); err == nil || !strings.Contains(err.Error(), "tool activity") {
		t.Fatalf("tool reply err=%v", err)
	}

	intermediateThread, intermediateEntries := writeThread("task-branch-intermediate", assistantText("not final"), userText("continue"), inputAwait("agent/input/intermediate"))
	if _, err := service.BranchInputBoundaryForReply(t.Context(), intermediateThread, intermediateEntries[0].ID); err == nil || !strings.Contains(err.Error(), "later conversation") {
		t.Fatalf("intermediate reply err=%v", err)
	}

	unfinishedThread, unfinishedEntries := writeThread("task-branch-unfinished", assistantText("still working"))
	if _, err := service.BranchInputBoundaryForReply(t.Context(), unfinishedThread, unfinishedEntries[0].ID); err == nil || !strings.Contains(err.Error(), "no completed input boundary") {
		t.Fatalf("unfinished reply err=%v", err)
	}
}
