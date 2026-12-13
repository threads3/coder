package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/workspace"
)

// prepareWorkerPoolTask records one service-backed in-place task. The tests
// use distinct repositories for distinct tasks because the checkout lock is
// intentionally part of the worker-pool correctness boundary being exercised.
func prepareWorkerPoolTask(t *testing.T, repo, state string) workspace.Workspace {
	t.Helper()
	w, err := workspace.Prepare(t.Context(), repo, state, true)
	if err != nil {
		t.Fatal(err)
	}
	w.Model = "openai:coder-fixture"
	w.ApprovalMode = "auto"
	w.SessionBackend = workspace.SessionBackendSharedSQL
	w.Thread = t3.ServiceThreadID(w.ID)
	if err := w.Save(state); err != nil {
		t.Fatal(err)
	}
	return w
}

func initWorkerPoolRepo(t *testing.T) string {
	t.Helper()
	repo := coderTestRoot(t)
	gitTest(t, repo, "init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "sample.txt"), []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "add", "sample.txt")
	gitTest(t, repo, "-c", "user.name=Coder Test", "-c", "user.email=coder@test.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")
	return repo
}

func TestScanWorkerWorkspacesRegistersNewTasksIdempotently(t *testing.T) {
	state := coderTestRoot(t)
	tokenFile := filepath.Join(state, "threads3", "sessions", "service", "operator-token")
	if _, err := ensureServiceToken(tokenFile); err != nil {
		t.Fatal(err)
	}
	repo := initWorkerPoolRepo(t)
	recorded := prepareWorkerPoolTask(t, repo, state)
	corrupt := filepath.Join(state, "tasks", "task-corrupt")
	if err := os.MkdirAll(corrupt, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corrupt, "workspace.json"), []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}

	store, err := t3.OpenServiceStore(t3.ServiceStorePath(state))
	if err != nil {
		t.Fatal(err)
	}
	service, err := t3.NewService(t3.ServiceConfig{Store: store, Workers: 1, Token: "worker-test-token", WorkerHeartbeatInterval: 10 * time.Millisecond}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	if service.WorkspaceRegistered(recorded.ID) {
		t.Fatal("workspace was registered before the worker scan")
	}
	var stderr bytes.Buffer
	reporter := newWorkerWarningReporter(&stderr)
	if registered := scanWorkerWorkspaces(t.Context(), state, service, tokenFile, reporter); registered != 1 {
		t.Fatalf("first scan registered %d workspaces", registered)
	}
	if !service.WorkspaceRegistered(recorded.ID) {
		t.Fatal("worker scan did not register the new workspace")
	}
	if registered := scanWorkerWorkspaces(t.Context(), state, service, tokenFile, reporter); registered != 0 {
		t.Fatalf("second scan registered %d duplicate workspaces", registered)
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		entries, err := service.WorkerDirectory(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		seen := false
		for _, entry := range entries {
			for _, capability := range entry.Agents {
				if capability.Name != recorded.ID {
					continue
				}
				var metadata map[string]string
				if err := json.Unmarshal(capability.Metadata, &metadata); err != nil {
					t.Fatalf("scanned workspace metadata is not JSON: %v", err)
				}
				if metadata[t3.ServiceWorkspaceMetadataThread] == t3.ServiceThreadID(recorded.ID) && metadata[t3.ServiceWorkspaceMetadataRepository] == repo {
					seen = true
				}
			}
		}
		if seen {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("scanned workspace metadata heartbeat did not appear: %+v", entries)
		}
		time.Sleep(10 * time.Millisecond)
	}
	// A disconnected/cancelled scan request is not a complete inventory scan:
	// it must leave the prior heartbeat generation intact instead of publishing
	// the partial empty prefix produced by cancelled Git validation.
	cancelled, cancelScan := context.WithCancel(t.Context())
	cancelScan()
	_ = scanWorkerWorkspaces(cancelled, state, service, tokenFile, reporter)
	time.Sleep(50 * time.Millisecond)
	entries, err := service.WorkerDirectory(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	stillAdvertised := false
	for _, entry := range entries {
		for _, capability := range entry.Agents {
			if capability.Name == recorded.ID {
				stillAdvertised = true
			}
		}
	}
	if !stillAdvertised {
		t.Fatalf("cancelled scan hid healthy workspace: %+v", entries)
	}

	// Forking a task changes the thread that subsequent revisions must use,
	// but it does not change the task identity. A rescan of the already
	// registered workspace must therefore refresh heartbeat metadata instead of
	// leaving remote control pinned to the pre-fork conversation.
	recorded.Thread = "local/operator/" + recorded.ID + "-fork"
	if err := recorded.Save(state); err != nil {
		t.Fatal(err)
	}
	if registered := scanWorkerWorkspaces(t.Context(), state, service, tokenFile, reporter); registered != 0 {
		t.Fatalf("fork rescan registered %d duplicate workspaces", registered)
	}
	deadline = time.Now().Add(3 * time.Second)
	for {
		entries, err := service.WorkerDirectory(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		seen := false
		for _, entry := range entries {
			for _, capability := range entry.Agents {
				if capability.Name != recorded.ID {
					continue
				}
				var metadata map[string]string
				if err := json.Unmarshal(capability.Metadata, &metadata); err != nil {
					t.Fatalf("forked workspace metadata is not JSON: %v", err)
				}
				if metadata["active_thread"] == recorded.Thread && metadata[t3.ServiceWorkspaceMetadataThread] == t3.ServiceThreadID(recorded.ID) {
					seen = true
				}
			}
		}
		if seen {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("forked workspace metadata heartbeat did not appear: %+v", entries)
		}
		time.Sleep(10 * time.Millisecond)
	}
	// Deleting the record does not unregister the in-process factory because
	// already queued rows may still need it for drain, but future heartbeat
	// evidence must stop claiming that a fresh scan can construct the workspace.
	// Otherwise migration/reinstatement would accept a capability that is
	// guaranteed to disappear on worker restart and usually fail even before it.
	if err := os.RemoveAll(filepath.Join(state, "tasks", recorded.ID)); err != nil {
		t.Fatal(err)
	}
	if registered := scanWorkerWorkspaces(t.Context(), state, service, tokenFile, reporter); registered != 0 {
		t.Fatalf("post-delete scan registered %d workspaces", registered)
	}
	deadline = time.Now().Add(3 * time.Second)
	for {
		entries, err := service.WorkerDirectory(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		seen := false
		for _, entry := range entries {
			for _, capability := range entry.Agents {
				if capability.Name == recorded.ID {
					seen = true
				}
			}
		}
		if !seen {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("deleted workspace remained advertised: %+v", entries)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if count := strings.Count(stderr.String(), "task-corrupt"); count != 1 {
		t.Fatalf("corrupt-record warning repeated %d times: %s", count, stderr.String())
	}
}

// blockingPoolProvider holds the first model request for each run open until
// the test has observed two independent starts. That ordering is the actual
// worker-pool property under test: two single-worker service processes sharing
// one SQL queue must be able to execute independent workspace runs in parallel.
func blockingPoolProvider(t *testing.T, started chan<- string, release <-chan struct{}) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.Error(w, "unexpected provider path", http.StatusNotFound)
			return
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if !strings.Contains(string(raw), `"role":"tool"`) {
			select {
			case started <- string(raw):
			case <-r.Context().Done():
				return
			}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		chunk := func(delta map[string]any, finish any) {
			data, err := json.Marshal(map[string]any{
				"id": "worker-pool-fixture", "model": "coder-fixture",
				"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
			})
			if err != nil {
				t.Errorf("marshal SSE: %v", err)
				return
			}
			fmt.Fprintf(w, "data: %s\n\n", data)
		}
		chunk(map[string]any{"role": "assistant", "content": "done"}, nil)
		chunk(map[string]any{}, "stop")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
}

func TestIndependentWorkerServicesShareSQLQueue(t *testing.T) {
	started := make(chan string, 8)
	release := make(chan struct{})
	var releaseOnce sync.Once
	provider := blockingPoolProvider(t, started, release)
	t.Cleanup(provider.Close)
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	t.Setenv("OPENAI_BASE_URL", provider.URL+"/v1")
	t.Setenv("OPENAI_API_KEY", "offline-fixture")
	t.Setenv("THREADS3_OPENAI_API", "chat")

	state := coderTestRoot(t)
	first := prepareWorkerPoolTask(t, initWorkerPoolRepo(t), state)
	second := prepareWorkerPoolTask(t, initWorkerPoolRepo(t), state)
	workspaces, warnings := serviceWorkspaces(t.Context(), state)
	if len(warnings) != 0 || len(workspaces) != 2 {
		t.Fatalf("workspace export workspaces=%d warnings=%v", len(workspaces), warnings)
	}

	// Open two fully independent service objects over the same SQLite database.
	// This is the in-process equivalent of two `coder worker` processes: they
	// share durable queue rows and thread logs, but not registries, agents,
	// worker goroutines or run-memory state.
	openWorker := func(token string) *t3.Service {
		store, err := t3.OpenServiceStore(t3.ServiceStorePath(state))
		if err != nil {
			t.Fatal(err)
		}
		service, err := t3.NewService(t3.ServiceConfig{Store: store, Workers: 1, Token: token}, workspaces)
		if err != nil {
			t.Fatal(err)
		}
		return service
	}
	workerA := openWorker("worker-a-token")
	defer workerA.Close()
	workerB := openWorker("worker-b-token")
	defer workerB.Close()
	api := httptest.NewServer(workerA.Handler())
	defer api.Close()

	firstPrompt := "POOLCASE_FIRST_" + first.ID
	secondPrompt := "POOLCASE_SECOND_" + second.ID
	firstRun, err := workerA.EnqueuePrompt(t.Context(), first.ID, first.Thread, firstPrompt)
	if err != nil {
		t.Fatal(err)
	}
	secondRun, err := workerA.EnqueuePrompt(t.Context(), second.ID, second.Thread, secondPrompt)
	if err != nil {
		t.Fatal(err)
	}

	seen := map[string]bool{}
	seenCount := 0
	deadline := time.Now().Add(10 * time.Second)
	for seenCount < 2 {
		select {
		case raw := <-started:
			matched := false
			for _, prompt := range []string{firstPrompt, secondPrompt} {
				if strings.Contains(raw, prompt) {
					matched = true
					if !seen[prompt] {
						seen[prompt] = true
						seenCount++
					}
				}
			}
			if !matched {
				t.Fatalf("unexpected model request: %s", raw)
			}
		case <-time.After(time.Until(deadline)):
			t.Fatalf("independent workers did not start both runs concurrently: %#v", seen)
		}
	}
	releaseOnce.Do(func() { close(release) })
	waitServiceRun(t, api.Client(), api.URL, "worker-a-token", first.Thread, firstRun)
	waitServiceRun(t, api.Client(), api.URL, "worker-a-token", second.Thread, secondRun)
}

func TestControlPlaneServiceLeavesExecutionToWorker(t *testing.T) {
	started := make(chan string, 4)
	release := make(chan struct{})
	var releaseOnce sync.Once
	provider := blockingPoolProvider(t, started, release)
	t.Cleanup(provider.Close)
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	t.Setenv("OPENAI_BASE_URL", provider.URL+"/v1")
	t.Setenv("OPENAI_API_KEY", "offline-fixture")
	t.Setenv("THREADS3_OPENAI_API", "chat")

	state := coderTestRoot(t)
	task := prepareWorkerPoolTask(t, initWorkerPoolRepo(t), state)
	workspaces, warnings := serviceWorkspaces(t.Context(), state)
	if len(warnings) != 0 || len(workspaces) != 1 {
		t.Fatalf("workspace export workspaces=%d warnings=%v", len(workspaces), warnings)
	}
	openService := func(token string, workers int, disable bool) *t3.Service {
		store, err := t3.OpenServiceStore(t3.ServiceStorePath(state))
		if err != nil {
			t.Fatal(err)
		}
		service, err := t3.NewService(t3.ServiceConfig{Store: store, Workers: workers, DisableWorkers: disable, Token: token}, workspaces)
		if err != nil {
			t.Fatal(err)
		}
		return service
	}
	control := openService("control-token", 0, true)
	defer control.Close()
	api := httptest.NewServer(control.Handler())
	defer api.Close()

	// Queue-free streaming execution would still construct the coding agent in
	// the control-plane process because x/serve intentionally runs stream=true
	// requests in request context. The product split-plane mode must close that
	// bypass rather than claiming workers are exclusive while leaving one HTTP
	// execution path behind.
	for _, path := range []string{"/v1/threads/thread/runs?stream=true", "/v1/threads/thread/r%75ns?stream=true", "/v1/threads/thread/resume?stream=true", "/v1/threads/thread/r%65sume?stream=true"} {
		code, body := serviceControlRequest(t, api.Client(), "POST", api.URL+path, "control-token", map[string]any{"prompt": "stream"})
		if code != http.StatusConflict || !strings.Contains(string(body), "independent coder worker") {
			t.Fatalf("streaming control-plane execution %s: code=%d body=%s", path, code, body)
		}
		code, _ = serviceControlRequest(t, api.Client(), "POST", api.URL+path, "", map[string]any{"prompt": "stream"})
		if code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated streaming rejection %s: code=%d", path, code)
		}
	}
	// Direct resumes and outcome reconciliation are execution too: x/serve
	// performs their non-background forms in request context even when
	// stream=false. Background admission is the only resume/reconcile shape a
	// split control plane may pass through to the framework handler.
	code, body := serviceControlRequest(t, api.Client(), "POST", api.URL+"/v1/threads/thread/resume", "control-token", map[string]any{"answers": map[string]any{}})
	if code != http.StatusConflict || !strings.Contains(string(body), "independent coder worker") {
		t.Fatalf("synchronous control-plane resume: code=%d body=%s", code, body)
	}
	code, body = serviceControlRequest(t, api.Client(), "POST", api.URL+"/v1/threads/thread/reconcile", "control-token", map[string]any{"key": "effect", "verdict": map[string]any{"applied": true}})
	if code != http.StatusConflict || !strings.Contains(string(body), "reconcile") {
		t.Fatalf("control-plane reconcile: code=%d body=%s", code, body)
	}
	code, _ = serviceControlRequest(t, api.Client(), "POST", api.URL+"/v1/threads/thread/resume", "control-token", map[string]any{"answers": map[string]any{}, "background": true})
	if code != http.StatusNotFound {
		// The thread deliberately does not exist. Reaching the framework's 404
		// proves both that the body background flag admitted the request past the
		// product guard and that the guard restored the JSON body for x/serve's
		// own decoder instead of consuming it.
		t.Fatalf("background resume admission code=%d, want framework thread-not-found 404", code)
	}
	code, _ = serviceControlRequest(t, api.Client(), "POST", api.URL+"/v1/threads/thread/reconcile", "control-token", map[string]any{"key": "effect", "background": true, "verdict": map[string]any{"applied": true}})
	if code != http.StatusNotFound {
		// Reconcile uses the same restored-body admission contract. A framework
		// thread-not-found response proves the split-plane guard did not mistake
		// queue admission for local execution merely because the endpoint can
		// also run synchronously in compatibility mode.
		t.Fatalf("background reconcile admission code=%d, want framework thread-not-found 404", code)
	}

	prompt := "CONTROLPLANECASE_" + task.ID
	runID, err := control.EnqueuePrompt(t.Context(), task.ID, task.Thread, prompt)
	if err != nil {
		t.Fatal(err)
	}
	// Admission is deliberately still successful on the control plane: the
	// shared SQL row is the handoff to execution workers. If zero accidentally
	// selects the framework default instead of disabling consumers, one of
	// those hidden workers reaches the blocking provider within this pause.
	select {
	case raw := <-started:
		t.Fatalf("control-plane service executed the run itself: %s", raw)
	case <-time.After(200 * time.Millisecond):
	}

	worker := openService("execution-worker-token", 1, false)
	defer worker.Close()
	select {
	case raw := <-started:
		if !strings.Contains(raw, prompt) {
			t.Fatalf("worker started an unexpected request: %s", raw)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("independent worker did not claim the control-plane run")
	}
	releaseOnce.Do(func() { close(release) })
	// Poll through the control-plane API rather than the worker. Operational
	// visibility is part of the split-plane contract: the operator must not
	// need to know which worker process terminalized the durable row.
	waitServiceRun(t, api.Client(), api.URL, "control-token", task.Thread, runID)
}

func TestWorkerCommandRejectsInvalidArguments(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := workerCommand(context.Background(), []string{"--workers", "0"}, &stdout, &stderr); code == 0 {
		t.Fatal("worker command accepted zero workers")
	}
	if stdout.Len() != 0 {
		t.Fatalf("worker usage wrote stdout: %q", stdout.String())
	}
}

func TestWorkerCommandRejectsTokenInsideExportedWorkspace(t *testing.T) {
	state := coderTestRoot(t)
	t.Setenv("CODER_HOME", state)
	repo := initWorkerPoolRepo(t)
	prepareWorkerPoolTask(t, repo, state)
	tokenFile := filepath.Join(repo, "operator-token")
	if _, err := ensureServiceToken(tokenFile); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code := workerCommand(context.Background(), []string{"--token-file", tokenFile}, &stdout, &stderr)
	if code == 0 {
		t.Fatal("worker accepted a control-plane token inside an exported workspace")
	}
	if !strings.Contains(stderr.String(), "must not be inside exported workspace") {
		t.Fatalf("worker token-location error %q", stderr.String())
	}
}

func TestWorkerCommandRefusesDecommissionedPlacement(t *testing.T) {
	state := coderTestRoot(t)
	t.Setenv("CODER_HOME", state)
	store, err := t3.OpenServiceStoreForState(t.Context(), state)
	if err != nil {
		t.Fatal(err)
	}
	placement := store.ExecutionPlacement()
	if err := store.DecommissionServicePlacement(t.Context(), placement); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := ensureServiceToken(filepath.Join(state, "threads3", "sessions", "service", "operator-token")); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := workerCommand(t.Context(), []string{"--scan-interval", "10ms"}, &stdout, &stderr); code != 0 {
		t.Fatalf("worker exit=%d stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "decommissioned") {
		t.Fatalf("worker shutdown output missing decommission reason: %q", stderr.String())
	}
}

func TestServeCommandRefusesDecommissionedEmbeddedPlacement(t *testing.T) {
	state := coderTestRoot(t)
	t.Setenv("CODER_HOME", state)
	store, err := t3.OpenServiceStoreForState(t.Context(), state)
	if err != nil {
		t.Fatal(err)
	}
	placement := store.ExecutionPlacement()
	if err := store.DecommissionServicePlacement(t.Context(), placement); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := ensureServiceToken(filepath.Join(state, "threads3", "sessions", "service", "operator-token")); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := serveCommand(t.Context(), []string{"--addr", "127.0.0.1:0"}, &stdout, &stderr); code != 0 {
		t.Fatalf("serve exit=%d stderr=%q", code, stderr.String())
	}
	if !strings.Contains(stderr.String(), "decommissioned") {
		t.Fatalf("serve startup output missing decommission reason: %q", stderr.String())
	}
}

func TestExecutionCapableServiceRejectsRequestContextExecution(t *testing.T) {
	state := coderTestRoot(t)
	store, err := t3.OpenServiceStore(t3.ServiceStorePath(state))
	if err != nil {
		t.Fatal(err)
	}
	service, err := t3.NewService(t3.ServiceConfig{Store: store, Workers: 1, Token: "worker-token"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	api := httptest.NewServer(service.Handler())
	defer api.Close()

	// Even an execution-capable embedded service must not expose x/serve's
	// request-context compatibility execution shapes. Those invocations never
	// become durable queue rows, so checkout migration drain cannot wait for or
	// fence them. The pre-framework 409 (rather than a missing-thread 404) is
	// the regression signal here.
	for _, path := range []string{
		"/v1/threads/thread/runs?stream=true",
		"/v1/threads/thread/resume",
		"/v1/threads/thread/reconcile",
	} {
		code, body := serviceControlRequest(t, api.Client(), "POST", api.URL+path, "worker-token", map[string]any{"prompt": "stream", "answers": map[string]any{}, "key": "effect", "verdict": map[string]any{"applied": true}})
		if code != http.StatusConflict || !strings.Contains(string(body), "request context") {
			t.Fatalf("request-context execution %s: code=%d body=%s", path, code, body)
		}
	}
}
