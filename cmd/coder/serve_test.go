package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	codergithub "github.com/threads3/coder/internal/github"
	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/workspace"
	"github.com/threads3/threads3/log"
	"github.com/threads3/threads3/schema"
)

func TestValidateLoopbackAddr(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:7788", "[::1]:7788", "localhost:7788"} {
		if err := validateLoopbackAddr(addr); err != nil {
			t.Errorf("%s: %v", addr, err)
		}
	}
	for _, addr := range []string{":7788", "0.0.0.0:7788", "192.168.1.10:7788"} {
		if err := validateLoopbackAddr(addr); err == nil {
			t.Errorf("%s unexpectedly accepted", addr)
		}
	}
}

// lockedBuffer lets a test wait for serveCommand's startup line while the
// command goroutine still owns cancellation and shutdown output. bytes.Buffer
// itself is not safe for that cross-goroutine handoff under the race detector.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestServeCommandListenerFailureStopsIssuePoller(t *testing.T) {
	state := coderTestRoot(t)
	t.Setenv("CODER_HOME", state)
	failServe := make(chan struct{})
	oldServeHTTP := serveHTTP
	serveHTTP = func(server *http.Server, listener net.Listener) error {
		<-failServe
		return errors.New("injected listener failure")
	}
	defer func() { serveHTTP = oldServeHTTP }()
	var stdout bytes.Buffer
	var stderr lockedBuffer
	done := make(chan int, 1)
	go func() {
		done <- serveCommand(context.Background(), []string{"--addr", "127.0.0.1:0", "--workers", "0", "--issue-poll-interval", "5s"}, &stdout, &stderr)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(stderr.String(), "control-plane only") {
		if time.Now().After(deadline) {
			close(failServe)
			t.Fatalf("service did not start: %s", stderr.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(failServe)
	select {
	case <-done:
		// The exact nonzero status is owned by commandError; this regression only
		// requires the process path to unwind instead of waiting forever for an
		// issue poller whose HTTP listener is already gone.
	case <-time.After(2 * time.Second):
		t.Fatal("listener failure left service shutdown waiting for issue polling")
	}
}

func TestServeCommandControlPlaneWorkerFlag(t *testing.T) {
	state := coderTestRoot(t)
	t.Setenv("CODER_HOME", state)
	ctx, cancel := context.WithCancel(context.Background())
	var stdout bytes.Buffer
	var stderr lockedBuffer
	done := make(chan int, 1)
	go func() {
		done <- serveCommand(ctx, []string{"--addr", "127.0.0.1:0", "--workers", "0"}, &stdout, &stderr)
	}()
	// Schema constructors honor the startup context now, so cancellation before
	// construction is an open error rather than a successful listener startup.
	// Cancel only after the service reports its control-plane mode; that still
	// exercises flag parsing, construction and listener setup without leaking
	// the test HTTP server.
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(stderr.String(), "control-plane only") {
		select {
		case code := <-done:
			t.Fatalf("service exited before startup output: code=%d stderr=%q", code, stderr.String())
		default:
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatalf("startup output did not disclose control-plane mode: %s", stderr.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case code := <-done:
		if code != 130 {
			t.Fatalf("cancelled service exit code %d, want cancellation code 130", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("service did not exit after cancellation")
	}

	stdout.Reset()
	var usageStderr bytes.Buffer
	if code := serveCommand(context.Background(), []string{"--workers", "-1"}, &stdout, &usageStderr); code == 0 || !strings.Contains(usageStderr.String(), "usage:") {
		t.Fatalf("negative workers code=%d stderr=%q", code, usageStderr.String())
	}
	if stdout.Len() != 0 {
		t.Fatalf("serve usage wrote stdout: %q", stdout.String())
	}
}

func TestEnsureServiceTokenRoundTrip(t *testing.T) {
	path := filepath.Join(coderTestRoot(t), "service-token")
	first, err := ensureServiceToken(path)
	if err != nil {
		t.Fatal(err)
	}
	second, err := ensureServiceToken(path)
	if err != nil {
		t.Fatal(err)
	}
	if first != second || len(first) != 64 {
		t.Fatalf("token length/persistence mismatch")
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("token mode %o", info.Mode().Perm())
	}
}

func TestServiceWorkspacesExportsRecordedTask(t *testing.T) {
	repo, state := coderTestRoot(t), coderTestRoot(t)
	gitTest(t, repo, "init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "sample.txt"), []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "add", "sample.txt")
	gitTest(t, repo, "-c", "user.name=Coder Test", "-c", "user.email=coder@test.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")
	w, err := workspace.Prepare(t.Context(), repo, state, true)
	if err != nil {
		t.Fatal(err)
	}
	w.Model = "openai:fixture"
	w.ApprovalMode = "auto"
	w.SessionBackend = workspace.SessionBackendSharedSQL
	w.Thread = t3.ServiceThreadID(w.ID)
	if err := w.Save(state); err != nil {
		t.Fatal(err)
	}

	workspaces, warnings := serviceWorkspaces(t.Context(), state)
	if len(warnings) != 0 {
		t.Fatalf("warnings %v", warnings)
	}
	if len(workspaces) != 1 {
		t.Fatalf("workspaces %#v", workspaces)
	}
	got := workspaces[0]
	if got.Name != w.ID || got.Lock == nil || got.Reload == nil || got.Config.SessionStorePath != "" || got.Config.Workdir != w.Path || got.Config.AgentName != w.ID {
		t.Fatalf("workspace export %+v", got)
	}
	w.ApprovalMode = "plan"
	if err := w.Save(state); err != nil {
		t.Fatal(err)
	}
	reloaded, err := got.Reload(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.ApprovalMode != "plan" {
		t.Fatalf("reloaded approval mode %q", reloaded.ApprovalMode)
	}
	unlock, err := got.Lock(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := unlock(); err != nil {
		t.Fatal(err)
	}
}

func TestServiceControlApprovalModeUpdate(t *testing.T) {
	repo, state := coderTestRoot(t), coderTestRoot(t)
	gitTest(t, repo, "init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "sample.txt"), []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "add", "sample.txt")
	gitTest(t, repo, "-c", "user.name=Coder Test", "-c", "user.email=coder@test.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")
	item, err := workspace.Prepare(t.Context(), repo, state, true)
	if err != nil {
		t.Fatal(err)
	}
	item.Model = "openai:fixture"
	item.ApprovalMode = "ASK"
	item.SessionBackend = workspace.SessionBackendSharedSQL
	item.Thread = t3.ServiceThreadID(item.ID)
	item.PublishedURL = "https://github.com/owner/repo/pull/7"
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
	url := api.URL + "/coder/v1/tasks/" + item.ID + "/approval-mode"
	detailURL := api.URL + "/coder/v1/tasks/" + item.ID

	code, body := serviceControlRequest(t, api.Client(), "GET", detailURL, "control-token", nil)
	if code != http.StatusOK {
		t.Fatalf("initial approval mode detail %d: %s", code, body)
	}
	var detail serviceTaskDetailResponse
	if err := json.Unmarshal(body, &detail); err != nil {
		t.Fatal(err)
	}
	// ASK is valid input to x/code's case-insensitive parser, but it is not a
	// distinct durable policy. The console projection and mutation CAS must both
	// use the canonical spelling or every lowercase browser base remains stale.
	if detail.ApprovalMode != "ask" || !detail.ApprovalModeControl {
		t.Fatalf("legacy uppercase mode was not projected canonically: %+v", detail)
	}

	if code, body := serviceControlRequest(t, api.Client(), "POST", url, "", map[string]string{"approval_mode": "auto", "base_approval_mode": "ask"}); code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated approval mode %d: %s", code, body)
	}
	if code, body := serviceControlRequest(t, api.Client(), "POST", url, "control-token", map[string]string{"approval_mode": "sometimes", "base_approval_mode": "ask"}); code != http.StatusBadRequest {
		t.Fatalf("invalid approval mode %d: %s", code, body)
	}
	if code, body := serviceControlRequest(t, api.Client(), "POST", url, "control-token", map[string]string{"approval_mode": "auto"}); code != http.StatusBadRequest {
		t.Fatalf("missing base approval mode %d: %s", code, body)
	}
	if code, body := serviceControlRequest(t, api.Client(), "POST", url, "control-token", map[string]string{"approval_mode": "auto", "base_approval_mode": "sometimes"}); code != http.StatusBadRequest {
		t.Fatalf("invalid base approval mode %d: %s", code, body)
	}
	code, body = serviceControlRequest(t, api.Client(), "POST", url, "control-token", map[string]string{"approval_mode": "AUTO", "base_approval_mode": "ask"})
	if code != http.StatusOK {
		t.Fatalf("approval mode update %d: %s", code, body)
	}
	var response serviceApprovalModeResponse
	if err := json.Unmarshal(body, &response); err != nil {
		t.Fatal(err)
	}
	if response.ApprovalMode != "auto" || response.Application != "next_agent_construction" {
		t.Fatalf("approval mode response %+v", response)
	}
	reloaded, err := workspace.Open(t.Context(), state, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.ApprovalMode != "auto" || reloaded.PublishedURL != item.PublishedURL {
		t.Fatalf("approval mode update lost durable metadata: %+v", reloaded)
	}
	// Repeating the exact outcome-unknown POST is idempotently successful even
	// though its base is now stale. A different stale-tab target must instead
	// conflict; otherwise concurrent browser control becomes last-writer-wins
	// permission policy.
	if code, body := serviceControlRequest(t, api.Client(), "POST", url, "control-token", map[string]string{"approval_mode": "auto", "base_approval_mode": "ask"}); code != http.StatusOK {
		t.Fatalf("same-byte approval mode retry %d: %s", code, body)
	}
	if code, body := serviceControlRequest(t, api.Client(), "POST", url, "control-token", map[string]string{"approval_mode": "plan", "base_approval_mode": "ask"}); code != http.StatusConflict {
		t.Fatalf("stale approval mode base %d: %s", code, body)
	}
	reloaded, err = workspace.Open(t.Context(), state, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.ApprovalMode != "auto" {
		t.Fatalf("stale approval mode overwrite reached durable state: %+v", reloaded)
	}

	// A migration export captures workspace metadata into an immutable package.
	// While that workflow is unresolved, a local mode write could otherwise
	// look durable yet never reach the target checkout. The control plane must
	// fail closed until the migration is completed or cancelled.
	code, body = serviceControlRequest(t, api.Client(), "GET", detailURL, "control-token", nil)
	if code != http.StatusOK {
		t.Fatalf("approval mode detail %d: %s", code, body)
	}
	detail = serviceTaskDetailResponse{}
	if err := json.Unmarshal(body, &detail); err != nil {
		t.Fatal(err)
	}
	if !detail.ApprovalModeControl {
		t.Fatalf("local service task did not expose permission control: %+v", detail)
	}
	if _, err := store.StartServiceMigration(t.Context(), item.ID, "coder-exec-source", "coder-exec-target"); err != nil {
		t.Fatal(err)
	}
	code, body = serviceControlRequest(t, api.Client(), "POST", url, "control-token", map[string]string{"approval_mode": "auto", "base_approval_mode": "auto"})
	if code != http.StatusConflict || !strings.Contains(string(body), "checkout migration") {
		t.Fatalf("same-target migrating approval mode update %d: %s", code, body)
	}
	code, body = serviceControlRequest(t, api.Client(), "POST", url, "control-token", map[string]string{"approval_mode": "plan", "base_approval_mode": "auto"})
	if code != http.StatusConflict || !strings.Contains(string(body), "checkout migration") {
		t.Fatalf("migrating approval mode update %d: %s", code, body)
	}
	code, body = serviceControlRequest(t, api.Client(), "GET", detailURL, "control-token", nil)
	if code != http.StatusOK {
		t.Fatalf("migrating approval mode detail %d: %s", code, body)
	}
	detail = serviceTaskDetailResponse{}
	if err := json.Unmarshal(body, &detail); err != nil {
		t.Fatal(err)
	}
	if detail.ApprovalModeControl || !strings.Contains(detail.ApprovalModeControlReason, "checkout migration") {
		t.Fatalf("migration did not disable permission control honestly: %+v", detail)
	}
	if _, err := store.CancelServiceMigration(t.Context(), item.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CompleteCancelledServiceMigration(t.Context(), item.ID); err != nil {
		t.Fatal(err)
	}

	// Threads written before the durable agent journaled policy decisions do
	// not prove which old tool calls were approved under which mode. Changing
	// policy there would reinterpret history, so the control-plane write must
	// fail closed just like the interactive shell does.
	legacy, err := service.ThreadStore().Create(t.Context(), log.Header{ID: item.Thread})
	if err != nil {
		t.Fatal(err)
	}
	_, appendErr := legacy.Append(t.Context(), log.Step.MustNew(log.StepData{Key: "input#1", Result: json.RawMessage(`1`)}))
	if err := errors.Join(appendErr, legacy.Close()); err != nil {
		t.Fatal(err)
	}
	code, body = serviceControlRequest(t, api.Client(), "POST", url, "control-token", map[string]string{"approval_mode": "plan", "base_approval_mode": "auto"})
	if code != http.StatusConflict || !strings.Contains(string(body), "before policy decisions were journaled") {
		t.Fatalf("legacy approval mode update %d: %s", code, body)
	}
	reloaded, err = workspace.Open(t.Context(), state, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.ApprovalMode != "auto" {
		t.Fatalf("legacy approval mode update reached durable state: %+v", reloaded)
	}
}

func TestEnsureServiceTokenRejectsNonRegularFile(t *testing.T) {
	path := filepath.Join(coderTestRoot(t), "service-token")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := ensureServiceToken(path); err == nil || !strings.Contains(err.Error(), "regular file") {
		t.Fatalf("err %v", err)
	}
}

func TestValidateServiceTokenLocationRejectsExportedWorkspace(t *testing.T) {
	workdir := coderTestRoot(t)
	outside := coderTestRoot(t)
	inside := filepath.Join(workdir, "operator-token")
	if err := os.WriteFile(inside, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	workspaces := []t3.ServiceWorkspace{{Name: "task-token", Config: t3.Config{Workdir: workdir}}}
	if err := validateServiceTokenLocation(inside, workspaces); err == nil || !strings.Contains(err.Error(), "must not be inside") {
		t.Fatalf("inside token err %v", err)
	}
	outsideToken := filepath.Join(outside, "operator-token")
	if err := os.WriteFile(outsideToken, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := validateServiceTokenLocation(outsideToken, workspaces); err != nil {
		t.Fatalf("outside token err %v", err)
	}
	insideLink := filepath.Join(workdir, "linked-operator-token")
	if err := os.Symlink(outsideToken, insideLink); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if err := validateServiceTokenLocation(insideLink, workspaces); err == nil || !strings.Contains(err.Error(), "must not be inside") {
		t.Fatalf("workspace symlink token err %v", err)
	}
}

func TestEnsureServiceTokenRejectsGroupOrOtherAccess(t *testing.T) {
	path := filepath.Join(coderTestRoot(t), "service-token")
	if err := os.WriteFile(path, []byte("0123456789012345678901234567890123456789"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := ensureServiceToken(path); err == nil || !strings.Contains(err.Error(), "group/other") {
		t.Fatalf("err %v", err)
	}
}

func simpleServiceProvider(t *testing.T) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.Error(w, "unexpected provider path", http.StatusNotFound)
			return
		}
		var req struct {
			Messages []struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		toolSeen := false
		var promptText strings.Builder
		for _, message := range req.Messages {
			toolSeen = toolSeen || message.Role == "tool"
			if message.Role != "user" {
				continue
			}
			var text string
			if json.Unmarshal(message.Content, &text) == nil {
				promptText.WriteString(text)
			} else {
				promptText.Write(message.Content)
			}
		}
		prompt := promptText.String()
		if strings.Contains(prompt, "HANG") {
			// Cancellation tests need a model request that remains in flight until
			// the service runner cancels its context. Returning no SSE bytes is
			// intentional: the test asserts cooperative cancellation of the
			// request itself rather than a model-controlled tool trajectory.
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		chunk := func(delta map[string]any, finish any) {
			data, err := json.Marshal(map[string]any{
				"id": "service-fixture", "model": "coder-fixture",
				"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
			})
			if err != nil {
				t.Errorf("marshal SSE: %v", err)
				return
			}
			fmt.Fprintf(w, "data: %s\n\n", data)
		}
		if !toolSeen && strings.Contains(prompt, "RECORD_EFFECT") {
			arguments, err := json.Marshal(map[string]string{"command": "printf started > blocked.txt"})
			if err != nil {
				t.Errorf("marshal record arguments: %v", err)
				return
			}
			chunk(map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{
				"index": 0, "id": "record-effect", "type": "function",
				"function": map[string]string{"name": "bash", "arguments": string(arguments)},
			}}}, nil)
			chunk(map[string]any{}, "tool_calls")
		} else if !toolSeen && strings.Contains(prompt, "WRITE_SAMPLE") {
			arguments, err := json.Marshal(map[string]string{"path": "sample.txt", "content": "approved by console"})
			if err != nil {
				t.Errorf("marshal write arguments: %v", err)
				return
			}
			chunk(map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{
				"index": 0, "id": "write-sample", "type": "function",
				"function": map[string]string{"name": "write_file", "arguments": string(arguments)},
			}}}, nil)
			chunk(map[string]any{}, "tool_calls")
		} else if !toolSeen && !strings.Contains(prompt, "inspect sample.txt") {
			command := "go test ./..."
			if strings.Contains(prompt, "CUSTOM_EVIDENCE_THREAD") {
				command = "go test -count=1 ./..."
			}
			arguments, err := json.Marshal(map[string]string{"command": command})
			if err != nil {
				t.Errorf("marshal arguments: %v", err)
				return
			}
			chunk(map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{
				"index": 0, "id": "run-tests", "type": "function",
				"function": map[string]string{"name": "bash", "arguments": string(arguments)},
			}}}, nil)
			chunk(map[string]any{}, "tool_calls")
		} else {
			chunk(map[string]any{"role": "assistant", "content": "Tests passed."}, nil)
			chunk(map[string]any{}, "stop")
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(server.Close)
	return server
}

func serviceControlRequest(t *testing.T, client *http.Client, method, rawURL, token string, body any) (int, []byte) {
	t.Helper()
	var reader *bytes.Reader
	if body == nil {
		reader = bytes.NewReader(nil)
	} else {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(t.Context(), method, rawURL, reader)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, raw
}

// TestServiceControlRotationBlocksMutation reproduces the operational config
// rotation boundary at product routes that live outside x/serve: intake/revise
// must stop admitting into the old database, while scan remains available as a
// read-only-in-effect registration probe whose per-workspace registration still
// fails closed on mismatched records.

// TestServiceWorkspaceReloadAllowsDrainAfterEndpointRotation reproduces the
// exact worker ordering that used to lose durable work: the row was admitted
// while postgres pointed at one database, then the protected config was edited
// before the worker built the agent. A service reload must not re-open or
// re-validate that replacement database because the agent will receive the
// worker's already-open old store; strict migration errors remain correct for
// standalone CLI resume and for first-time registration.
func TestServiceWorkspaceReloadAllowsDrainAfterEndpointRotation(t *testing.T) {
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
	item.SessionBackend = workspace.SessionBackendSharedSQL
	item.SessionStoreBackend = t3.ServiceStoreBackendPostgres
	item.SessionStoreEndpoint, err = t3.ServiceStoreEndpoint(t3.ServiceStoreConfig{Backend: t3.ServiceStoreBackendPostgres, DSN: "postgres://user:old@example.invalid/coder"})
	if err != nil {
		t.Fatal(err)
	}
	item.Model = "openai:coder-fixture"
	item.ApprovalMode = "auto"
	if err := item.Save(state); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(t3.ServiceDir(state), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(t3.ServiceStoreConfigPath(state), []byte(`{"backend":"postgres","dsn":"postgres://user:new@example.invalid/other"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := serviceWorkspaceConfig(t.Context(), state, item.ID, true); err == nil || !strings.Contains(err.Error(), "endpoint") {
		t.Fatalf("registration/standalone validation error = %v", err)
	}
	cfg, err := serviceWorkspaceConfig(t.Context(), state, item.ID, false)
	if err != nil {
		t.Fatalf("service worker drain reload failed: %v", err)
	}
	if cfg.SessionStorePath != "" || cfg.SessionStoreConfig != nil {
		t.Fatalf("service worker reload retained private store config %+v", cfg)
	}
}

func TestServiceControlRotationBlocksMutation(t *testing.T) {
	state := coderTestRoot(t)
	store, err := t3.OpenServiceStore(t3.ServiceStorePath(state))
	if err != nil {
		t.Fatal(err)
	}
	service, err := t3.NewService(t3.ServiceConfig{Store: store, DisableWorkers: true, Token: "control-token", CurrentStoreFingerprint: func() (string, error) {
		return "rotated", nil
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	control := serviceControl{state: state, service: service}
	api := httptest.NewServer(control.handler("control-token", service.Handler()))
	defer api.Close()

	intake := map[string]string{"repo": coderTestRoot(t), "prompt": "run"}
	if code, body := serviceControlRequest(t, api.Client(), "POST", api.URL+"/coder/v1/tasks/intake", "control-token", intake); code != http.StatusConflict {
		t.Fatalf("rotated intake %d: %s", code, body)
	}
	if code, body := serviceControlRequest(t, api.Client(), "POST", api.URL+"/coder/v1/tasks/task-rotated/assignment/revoke", "control-token", nil); code != http.StatusConflict {
		t.Fatalf("rotated assignment revoke %d: %s", code, body)
	}
	if code, body := serviceControlRequest(t, api.Client(), "POST", api.URL+"/coder/v1/tasks/task-rotated/operator-messages/om-rotated/cancel", "control-token", nil); code != http.StatusConflict {
		t.Fatalf("rotated operator message cancel %d: %s", code, body)
	}
	if code, body := serviceControlRequest(t, api.Client(), "POST", api.URL+"/coder/v1/tasks/task-rotated/approval-mode", "control-token", map[string]string{"approval_mode": "auto", "base_approval_mode": "ask"}); code != http.StatusConflict {
		t.Fatalf("rotated approval mode %d: %s", code, body)
	}
	if code, body := serviceControlRequest(t, api.Client(), "POST", api.URL+"/coder/v1/tasks/task-rotated/publish", "control-token", map[string]bool{"confirm": true}); code != http.StatusConflict {
		t.Fatalf("rotated publish %d: %s", code, body)
	}
	if code, body := serviceControlRequest(t, api.Client(), "POST", api.URL+"/coder/v1/issue-watches", "control-token", map[string]string{"repo": "threads3/coder", "placement": "coder-exec-target"}); code != http.StatusConflict {
		t.Fatalf("rotated issue watch create %d: %s", code, body)
	}
	if code, body := serviceControlRequest(t, api.Client(), "POST", api.URL+"/coder/v1/tasks/intake", "", intake); code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated rotation probe %d: %s", code, body)
	}
	if code, body := serviceControlRequest(t, api.Client(), "POST", api.URL+"/coder/v1/tasks/scan", "control-token", nil); code != http.StatusOK {
		t.Fatalf("scan after rotation %d: %s", code, body)
	}
}

func TestServiceControlWorkersDirectory(t *testing.T) {
	state := coderTestRoot(t)
	store, err := t3.OpenServiceStore(t3.ServiceStorePath(state))
	if err != nil {
		t.Fatal(err)
	}
	service, err := t3.NewService(t3.ServiceConfig{
		Store:                   store,
		Workers:                 1,
		Token:                   "control-token",
		WorkerHeartbeatInterval: 10 * time.Millisecond,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	control := serviceControl{state: state, service: service}
	api := httptest.NewServer(control.handler("control-token", service.Handler()))
	defer api.Close()

	if code, body := serviceControlRequest(t, api.Client(), "GET", api.URL+"/coder/v1/workers", "", nil); code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated workers %d: %s", code, body)
	}
	var workers serviceWorkersResponse
	deadline := time.Now().Add(3 * time.Second)
	for {
		code, body := serviceControlRequest(t, api.Client(), "GET", api.URL+"/coder/v1/workers", "control-token", nil)
		if code != http.StatusOK {
			t.Fatalf("workers %d: %s", code, body)
		}
		if err := json.Unmarshal(body, &workers); err != nil {
			t.Fatal(err)
		}
		if len(workers.Workers) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("worker heartbeat did not appear: %+v", workers)
		}
		time.Sleep(5 * time.Millisecond)
	}
	worker := workers.Workers[0]
	if !workers.RemoteAssignment || workers.RemoteExecutionNotice == "" {
		t.Fatalf("workers response missing honest remote-assignment boundary: %+v", workers)
	}
	if worker.ID == "" || len(worker.Placements) != 1 || len(worker.Agents) != 0 || worker.Stale || worker.HeartbeatAt.IsZero() {
		t.Fatalf("worker status %+v", worker)
	}
	if workers.HeartbeatError != "" {
		t.Fatalf("worker heartbeat error %+v", workers)
	}

	lock := func(context.Context) (func() error, error) {
		return func() error { return nil }, nil
	}
	if err := service.RegisterWorkspace(t3.ServiceWorkspace{Name: "task-visible", Config: t3.Config{Workdir: coderTestRoot(t)}, Lock: lock, Metadata: map[string]string{t3.ServiceWorkspaceMetadataThread: t3.ServiceThreadID("task-visible")}}); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(3 * time.Second)
	for {
		code, body := serviceControlRequest(t, api.Client(), "GET", api.URL+"/coder/v1/workers", "control-token", nil)
		if code != http.StatusOK {
			t.Fatalf("workers refresh %d: %s", code, body)
		}
		if err := json.Unmarshal(body, &workers); err != nil {
			t.Fatal(err)
		}
		if len(workers.Workers) == 1 && len(workers.Workers[0].Agents) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("workspace capability did not appear: %+v", workers)
		}
		time.Sleep(5 * time.Millisecond)
	}
	agent := workers.Workers[0].Agents[0]
	if agent.Name != "task-visible" || agent.Placement != workers.Workers[0].Placements[0] {
		t.Fatalf("worker agent capability %+v in %+v", agent, workers.Workers[0])
	}
	var metadata map[string]string
	if err := json.Unmarshal(agent.Metadata, &metadata); err != nil {
		t.Fatalf("worker agent metadata is not JSON: %v", err)
	}
	if metadata[t3.ServiceWorkspaceMetadataThread] != t3.ServiceThreadID("task-visible") {
		t.Fatalf("worker agent metadata %+v", metadata)
	}
}

func TestServiceControlScanAndIntake(t *testing.T) {
	provider := simpleServiceProvider(t)
	t.Setenv("OPENAI_BASE_URL", provider.URL+"/v1")
	t.Setenv("OPENAI_API_KEY", "offline-fixture")
	t.Setenv("THREADS3_OPENAI_API", "chat")

	repo, state := coderTestRoot(t), coderTestRoot(t)
	gitTest(t, repo, "init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "sample.txt"), []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "go.mod"), []byte("module fixture\n\ngo 1.26\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "sample.go"), []byte("package fixture\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "sample_test.go"), []byte("package fixture\n\nimport \"testing\"\n\nfunc TestSample(t *testing.T) {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "add", "sample.txt", "go.mod", "sample.go", "sample_test.go")
	gitTest(t, repo, "-c", "user.name=Coder Test", "-c", "user.email=coder@test.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")

	corrupt := filepath.Join(state, "tasks", "task-corrupt")
	if err := os.MkdirAll(corrupt, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(corrupt, "workspace.json"), []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}

	existing, err := workspace.Prepare(t.Context(), repo, state, true)
	if err != nil {
		t.Fatal(err)
	}
	existing.SessionBackend = workspace.SessionBackendSharedSQL
	existing.Thread = t3.ServiceThreadID(existing.ID)
	existing.Model = "openai:coder-fixture"
	existing.ApprovalMode = "auto"
	if err := existing.Save(state); err != nil {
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
	control := serviceControl{
		state:   state,
		service: service,
		launch: taskLaunchSettings{
			Model:          "openai:coder-fixture",
			ApprovalMode:   "auto",
			Budget:         t3.Budget{MaxTurns: 7, MaxCostUSD: 0.25},
			FallbackModels: []string{"openai:fallback-fixture"},
			SandboxNetwork: true,
		},
	}
	// On macOS a downloaded Go toolchain can live under the user's home,
	// outside the networked sandbox's default read roots. The fixture runs
	// go test and needs the standard library, not the entire module cache.
	if runtime.GOOS == "darwin" {
		out, err := exec.CommandContext(t.Context(), "go", "env", "GOROOT").Output()
		if err != nil {
			t.Fatalf("resolve fixture Go toolchain: %v", err)
		}
		root := strings.TrimSpace(string(out))
		if !filepath.IsAbs(root) || filepath.Clean(root) == "/" {
			t.Fatalf("unexpected fixture GOROOT %q", root)
		}
		control.launch.SandboxReadRoots = []string{root}
	}
	api := httptest.NewServer(control.handler("control-token", service.Handler()))
	defer api.Close()

	if code, body := serviceControlRequest(t, api.Client(), "POST", api.URL+"/coder/v1/tasks/scan", "", nil); code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated scan %d: %s", code, body)
	}
	code, body := serviceControlRequest(t, api.Client(), "POST", api.URL+"/coder/v1/tasks/scan", "control-token", nil)
	if code != http.StatusOK {
		t.Fatalf("scan %d: %s", code, body)
	}
	var scan serviceScanResponse
	if err := json.Unmarshal(body, &scan); err != nil {
		t.Fatal(err)
	}
	if scan.Scanned != 2 || scan.Registered != 1 || len(scan.Warnings) != 1 {
		t.Fatalf("scan response %+v", scan)
	}
	code, body = serviceControlRequest(t, api.Client(), "POST", api.URL+"/coder/v1/tasks/scan", "control-token", nil)
	if code != http.StatusOK {
		t.Fatalf("rescan %d: %s", code, body)
	}
	if err := json.Unmarshal(body, &scan); err != nil {
		t.Fatal(err)
	}
	if scan.Scanned != 2 || scan.Registered != 0 || len(scan.Warnings) != 1 {
		t.Fatalf("idempotent scan response %+v", scan)
	}

	beforeOversized, _ := workspace.ListPartial(state)
	oversizedBody := map[string]any{
		"repo": repo, "prompt": strings.Repeat("x", 256*1024+1), "model": "openai:coder-fixture", "approval_mode": "auto",
	}
	code, body = serviceControlRequest(t, api.Client(), "POST", api.URL+"/coder/v1/tasks/intake", "control-token", oversizedBody)
	if code != http.StatusBadRequest {
		t.Fatalf("oversized intake %d: %s", code, body)
	}
	afterOversized, _ := workspace.ListPartial(state)
	if len(afterOversized) != len(beforeOversized) {
		t.Fatalf("oversized intake persisted a workspace: before %d after %d", len(beforeOversized), len(afterOversized))
	}

	intakeBody := map[string]any{
		"repo": repo, "prompt": "inspect sample.txt", "model": "openai:coder-fixture", "approval_mode": "auto",
	}
	code, body = serviceControlRequest(t, api.Client(), "POST", api.URL+"/coder/v1/tasks/intake", "control-token", intakeBody)
	if code != http.StatusCreated {
		t.Fatalf("intake %d: %s", code, body)
	}
	var intake serviceIntakeResponse
	if err := json.Unmarshal(body, &intake); err != nil {
		t.Fatal(err)
	}
	if intake.TaskID == "" || intake.Agent != intake.TaskID || intake.Thread != t3.ServiceThreadID(intake.TaskID) || intake.RunID == "" || intake.Status != "queued" ||
		intake.OperatorMessageID == "" || intake.OperatorMessageState != t3.ServiceOperatorMessageAdmitted {
		t.Fatalf("intake response %+v", intake)
	}
	code, body = serviceControlRequest(t, api.Client(), "GET", api.URL+"/coder/v1/tasks/"+url.PathEscape(intake.TaskID), "control-token", nil)
	if code != http.StatusOK {
		t.Fatalf("opening intake task detail %d: %s", code, body)
	}
	var openingDetail serviceTaskDetailResponse
	if err := json.Unmarshal(body, &openingDetail); err != nil {
		t.Fatal(err)
	}
	if len(openingDetail.OperatorMessages) != 1 || openingDetail.OperatorMessages[0].ID != intake.OperatorMessageID ||
		openingDetail.OperatorMessages[0].OperatorPrompt != "inspect sample.txt" || openingDetail.OperatorMessages[0].RunID != intake.RunID {
		t.Fatalf("opening operator message projection %+v", openingDetail.OperatorMessages)
	}
	created, err := workspace.Open(t.Context(), state, intake.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if created.Model != "openai:coder-fixture" || created.ApprovalMode != "auto" || created.SessionBackend != workspace.SessionBackendSharedSQL || created.Thread != intake.Thread ||
		created.BudgetMaxTurns != 7 || created.BudgetMaxCostUSD != 0.25 || len(created.FallbackModels) != 1 || created.FallbackModels[0] != "openai:fallback-fixture" || !created.SandboxNetwork {
		t.Fatalf("created workspace record %+v", created)
	}
	code, body = serviceControlRequest(t, api.Client(), "GET", api.URL+"/coder/v1/tasks", "control-token", nil)
	if code != http.StatusOK {
		t.Fatalf("opening intake task list %d: %s", code, body)
	}
	var openingTasks serviceTasksResponse
	if err := json.Unmarshal(body, &openingTasks); err != nil {
		t.Fatal(err)
	}
	seenOpeningTitle := false
	for _, item := range openingTasks.Tasks {
		if item.TaskID == intake.TaskID {
			seenOpeningTitle = item.OpeningTitle == "inspect sample.txt"
		}
	}
	if !seenOpeningTitle {
		t.Fatalf("opening intake title missing from task list %+v", openingTasks.Tasks)
	}

	oldFetch := fetchGitHubIssue
	fetchGitHubIssue = func(context.Context, string) (codergithub.Issue, error) {
		return codergithub.Issue{
			Reference: codergithub.Reference{Owner: "owner", Repo: "repo", Number: 42},
			Title:     "fixture issue",
			Body:      "fix the fixture",
			HTMLURL:   "https://github.com/owner/repo/issues/42",
		}, nil
	}
	defer func() { fetchGitHubIssue = oldFetch }()
	issueBody := map[string]any{"repo": repo, "issue_url": "https://github.com/owner/repo/issues/42"}
	code, body = serviceControlRequest(t, api.Client(), "POST", api.URL+"/coder/v1/tasks/intake", "control-token", issueBody)
	if code != http.StatusCreated {
		t.Fatalf("issue intake %d: %s", code, body)
	}
	var issueIntake serviceIntakeResponse
	if err := json.Unmarshal(body, &issueIntake); err != nil {
		t.Fatal(err)
	}
	issueTask, err := workspace.Open(t.Context(), state, issueIntake.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if issueTask.IssueRepository != "owner/repo" || issueTask.IssueNumber != 42 || issueTask.IssueTitle != "fixture issue" || issueTask.IssueURL != "https://github.com/owner/repo/issues/42" {
		t.Fatalf("issue metadata %+v", issueTask)
	}

	waitServiceRun(t, api.Client(), api.URL, "control-token", intake.Thread, intake.RunID)
	waitServiceRun(t, api.Client(), api.URL, "control-token", issueIntake.Thread, issueIntake.RunID)

	// The console transcript does not use a private database or projection. Its
	// only data source is this authenticated entries pagination contract, so the
	// product integration test pins the exact shape the browser consumes: ordered
	// immutable entries with parent links plus model-visible user/tool messages.
	entriesPath := "/v1/threads/" + url.PathEscape(issueIntake.Thread) + "/entries?from=0&limit=80"
	code, body = serviceControlRequest(t, api.Client(), "GET", api.URL+entriesPath, "control-token", nil)
	if code != http.StatusOK {
		t.Fatalf("entries %d: %s", code, body)
	}
	var entriesPayload struct {
		Entries []struct {
			Seq    int64           `json:"seq"`
			ID     string          `json:"id"`
			Parent string          `json:"parent"`
			Type   string          `json:"type"`
			Data   json.RawMessage `json:"data"`
		} `json:"entries"`
	}
	if err := json.Unmarshal(body, &entriesPayload); err != nil {
		t.Fatal(err)
	}
	if len(entriesPayload.Entries) == 0 {
		t.Fatal("completed intake exposed no durable entries")
	}
	seenUserPrompt, seenBashUse := false, false
	for i, entry := range entriesPayload.Entries {
		if entry.Seq != int64(i) || entry.ID == "" {
			t.Fatalf("entries are not ordered contiguous records: %+v", entry)
		}
		if i > 0 && entry.Parent == "" {
			t.Fatalf("entry %d lost its parent link: %+v", i, entry)
		}
		if entry.Type != "message" {
			continue
		}
		var message struct {
			Role    string `json:"role"`
			Content []struct {
				Type     string `json:"type"`
				Text     string `json:"text"`
				ToolName string `json:"tool_name"`
			} `json:"content"`
		}
		if err := json.Unmarshal(entry.Data, &message); err != nil {
			t.Fatalf("message entry %d decode: %v", entry.Seq, err)
		}
		for _, block := range message.Content {
			seenUserPrompt = seenUserPrompt || message.Role == "user" && strings.Contains(block.Text, "fix the fixture")
			seenBashUse = seenBashUse || message.Role == "assistant" && block.Type == "tool_use" && block.ToolName == "bash"
		}
	}
	if !seenUserPrompt || !seenBashUse {
		t.Fatalf("transcript entries missing user prompt or bash tool use: %s", body)
	}
	if !bytes.Contains(body, []byte("operator-message/"+issueIntake.OperatorMessageID)) {
		t.Fatalf("opening input did not use the operator-message idempotency key: %s", body)
	}

	taskDir, err := workspace.TaskDir(state, issueIntake.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	evidence, err := os.ReadFile(filepath.Join(taskDir, "evidence.json"))
	if err != nil {
		t.Fatalf("service issue evidence artifact: %v", err)
	}
	var artifact struct {
		Version                  int `json:"version"`
		FalseClaims              int `json:"false_claims"`
		SuccessfulCommandDetails []struct {
			Input string `json:"input"`
		} `json:"successful_command_details"`
		ThreadCursors map[string]int64 `json:"thread_cursors"`
	}
	if err := json.Unmarshal(evidence, &artifact); err != nil || artifact.Version != 1 {
		t.Fatalf("unexpected evidence artifact %s (%v)", evidence, err)
	}
	if artifact.FalseClaims != 0 {
		t.Fatalf("service evidence reports false claims: %s", evidence)
	}
	if artifact.ThreadCursors[issueIntake.Thread] == 0 {
		t.Fatalf("service evidence did not persist the canonical thread cursor: %s", evidence)
	}
	successful := false
	for _, detail := range artifact.SuccessfulCommandDetails {
		successful = successful || detail.Input == "go test ./..."
	}
	if !successful {
		t.Fatalf("evidence artifact does not record the passing test command: %s", evidence)
	}
	beforeCustom := append([]byte(nil), evidence...)

	customThread := "local/operator/custom-evidence"
	code, body = serviceControlRequest(t, api.Client(), "POST", api.URL+"/v1/threads", "control-token", map[string]string{"agent": issueIntake.TaskID, "id": customThread})
	if code != http.StatusCreated {
		t.Fatalf("create custom thread %d: %s", code, body)
	}
	customRunPath := "/v1/threads/" + url.PathEscape(customThread) + "/runs"
	code, body = serviceControlRequest(t, api.Client(), "POST", api.URL+customRunPath, "control-token", map[string]any{"agent": issueIntake.TaskID, "prompt": "CUSTOM_EVIDENCE_THREAD run tests"})
	if code != http.StatusOK {
		t.Fatalf("custom thread run %d: %s", code, body)
	}
	afterCustom, err := os.ReadFile(filepath.Join(taskDir, "evidence.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(afterCustom, beforeCustom) || bytes.Contains(afterCustom, []byte(`go test -count=1`)) {
		t.Fatalf("custom thread contaminated issue evidence before=%s after=%s", beforeCustom, afterCustom)
	}

	// Console approval buttons use the framework REST API directly, but the
	// behavior they rely on is product-critical: admission must return a run id
	// immediately and the service worker must durably write the answer and
	// continue execution without depending on browser lifetime. Exercise that
	// exact background contract here with a write_file approval.
	approvalBody := map[string]any{
		"repo": repo, "prompt": "WRITE_SAMPLE after approval", "model": "openai:coder-fixture", "approval_mode": "ask",
	}
	code, body = serviceControlRequest(t, api.Client(), "POST", api.URL+"/coder/v1/tasks/intake", "control-token", approvalBody)
	if code != http.StatusCreated {
		t.Fatalf("approval intake %d: %s", code, body)
	}
	var approvalIntake serviceIntakeResponse
	if err := json.Unmarshal(body, &approvalIntake); err != nil {
		t.Fatal(err)
	}
	waitServiceRunStatus(t, api.Client(), api.URL, "control-token", approvalIntake.Thread, approvalIntake.RunID, "paused")
	threadURL := api.URL + "/v1/threads/" + url.PathEscape(approvalIntake.Thread)
	code, body = serviceControlRequest(t, api.Client(), "GET", threadURL, "control-token", nil)
	if code != http.StatusOK {
		t.Fatalf("approval thread %d: %s", code, body)
	}
	var thread struct {
		Status  string `json:"status"`
		Pending []struct {
			Key    string `json:"key"`
			Prompt struct {
				Tool    string   `json:"tool"`
				Allowed []string `json:"allowed"`
			} `json:"prompt"`
		} `json:"pending"`
	}
	if err := json.Unmarshal(body, &thread); err != nil {
		t.Fatal(err)
	}
	if thread.Status != "paused" || len(thread.Pending) != 1 || thread.Pending[0].Prompt.Tool != "write_file" {
		t.Fatalf("approval thread projection %+v: %s", thread, body)
	}
	approvalKey := thread.Pending[0].Key
	reviseURL := api.URL + "/coder/v1/tasks/" + url.PathEscape(approvalIntake.TaskID) + "/revise"
	code, body = serviceControlRequest(t, api.Client(), "POST", reviseURL, "control-token", map[string]string{"prompt": "inspect sample.txt after revision FIRST_CHAT_ORDER"})
	if code != http.StatusAccepted {
		t.Fatalf("chat revision while approval pending %d: %s", code, body)
	}
	var queuedRevision struct {
		MessageID string `json:"message_id"`
		RunID     string `json:"run_id"`
	}
	if err := json.Unmarshal(body, &queuedRevision); err != nil || queuedRevision.MessageID == "" || queuedRevision.RunID != "" {
		t.Fatalf("queued chat revision admission %s (%v)", body, err)
	}
	code, body = serviceControlRequest(t, api.Client(), "POST", reviseURL, "control-token", map[string]string{"prompt": "inspect sample.txt after revision SECOND_CHAT_ORDER_ORIGINAL"})
	if code != http.StatusAccepted {
		t.Fatalf("second queued chat revision %d: %s", code, body)
	}
	var secondQueuedRevision struct {
		MessageID string `json:"message_id"`
		RunID     string `json:"run_id"`
	}
	if err := json.Unmarshal(body, &secondQueuedRevision); err != nil || secondQueuedRevision.MessageID == "" || secondQueuedRevision.RunID != "" {
		t.Fatalf("second queued chat revision admission %s (%v)", body, err)
	}
	// Editing a still-queued row is the product interaction used by the chat
	// composer. It must preserve the row's durable order and stable input key
	// while replacing exactly the bytes that will be admitted after the approval
	// boundary. The approval pause makes this deterministic: admission cannot
	// win the race before the edit request.
	editMessageURL := api.URL + "/coder/v1/tasks/" + url.PathEscape(approvalIntake.TaskID) + "/operator-messages/" + url.PathEscape(secondQueuedRevision.MessageID) + "/edit"
	code, body = serviceControlRequest(t, api.Client(), "POST", editMessageURL, "control-token", map[string]string{"prompt": "inspect sample.txt after revision SECOND_CHAT_ORDER_EDITED", "base_operator_prompt": "inspect sample.txt after revision SECOND_CHAT_ORDER_ORIGINAL"})
	if code != http.StatusOK {
		t.Fatalf("edit queued chat revision %d: %s", code, body)
	}
	var editedRevision struct {
		State string `json:"state"`
	}
	if err := json.Unmarshal(body, &editedRevision); err != nil || editedRevision.State != "queued" {
		t.Fatalf("edit queued chat projection %s (%v)", body, err)
	}
	code, body = serviceControlRequest(t, api.Client(), "POST", editMessageURL, "control-token", map[string]string{"prompt": "inspect sample.txt after revision SECOND_CHAT_ORDER_STALE", "base_operator_prompt": "inspect sample.txt after revision SECOND_CHAT_ORDER_ORIGINAL"})
	if code != http.StatusConflict {
		t.Fatalf("stale queued chat edit %d: %s", code, body)
	}
	// A queued operator message is safe to recall while the approval barrier
	// prevents admission. Cancellation is synchronous and idempotent at the
	// product API; only the first two messages should later enter the thread.
	code, body = serviceControlRequest(t, api.Client(), "POST", reviseURL, "control-token", map[string]string{"prompt": "inspect sample.txt after revision THIRD_CANCELLED_CHAT"})
	if code != http.StatusAccepted {
		t.Fatalf("third queued chat revision %d: %s", code, body)
	}
	var thirdQueuedRevision struct {
		MessageID string `json:"message_id"`
		RunID     string `json:"run_id"`
	}
	if err := json.Unmarshal(body, &thirdQueuedRevision); err != nil || thirdQueuedRevision.MessageID == "" || thirdQueuedRevision.RunID != "" {
		t.Fatalf("third queued chat revision admission %s (%v)", body, err)
	}
	cancelMessageURL := api.URL + "/coder/v1/tasks/" + url.PathEscape(approvalIntake.TaskID) + "/operator-messages/" + url.PathEscape(thirdQueuedRevision.MessageID) + "/cancel"
	for attempt := 0; attempt < 2; attempt++ {
		code, body = serviceControlRequest(t, api.Client(), "POST", cancelMessageURL, "control-token", nil)
		if code != http.StatusOK {
			t.Fatalf("cancel queued chat attempt=%d %d: %s", attempt, code, body)
		}
		var cancelled struct {
			State string `json:"state"`
		}
		if err := json.Unmarshal(body, &cancelled); err != nil || cancelled.State != "cancelled" {
			t.Fatalf("cancel queued chat projection %s (%v)", body, err)
		}
	}
	resumeBody := map[string]any{
		"background": true,
		"answers": map[string]any{
			approvalKey: map[string]string{"type": "approve"},
		},
	}
	code, body = serviceControlRequest(t, api.Client(), "POST", threadURL+"/resume", "control-token", resumeBody)
	if code != http.StatusAccepted {
		t.Fatalf("background approval resume %d: %s", code, body)
	}
	var admitted struct {
		Run string `json:"run"`
	}
	if err := json.Unmarshal(body, &admitted); err != nil || admitted.Run == "" {
		t.Fatalf("background approval admission %s (%v)", body, err)
	}
	waitServiceRunStatus(t, api.Client(), api.URL, "control-token", approvalIntake.Thread, admitted.Run, "done")
	// Messages admitted during the approval pause are ordinary durable
	// product state, not browser-local retries. They must enter the framework
	// queue only after the paused invocation resumes and reaches the next input
	// boundary.
	detailURL := api.URL + "/coder/v1/tasks/" + url.PathEscape(approvalIntake.TaskID)
	waitOperatorMessageAdmitted := func(messageID string) string {
		deadline := time.Now().Add(10 * time.Second)
		for {
			code, body = serviceControlRequest(t, api.Client(), "GET", detailURL, "control-token", nil)
			if code != http.StatusOK {
				t.Fatalf("queued chat detail %d: %s", code, body)
			}
			var detail struct {
				OperatorMessages []struct {
					ID    string `json:"id"`
					State string `json:"state"`
					RunID string `json:"run_id"`
				} `json:"operator_messages"`
			}
			if err := json.Unmarshal(body, &detail); err != nil {
				t.Fatal(err)
			}
			for _, message := range detail.OperatorMessages {
				if message.ID == messageID && message.RunID != "" {
					return message.RunID
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("queued chat message %s was not admitted after approval: %s", messageID, body)
			}
			time.Sleep(25 * time.Millisecond)
		}
	}
	queuedRevision.RunID = waitOperatorMessageAdmitted(queuedRevision.MessageID)
	waitServiceRunStatus(t, api.Client(), api.URL, "control-token", approvalIntake.Thread, queuedRevision.RunID, "done")
	secondQueuedRevision.RunID = waitOperatorMessageAdmitted(secondQueuedRevision.MessageID)
	waitServiceRunStatus(t, api.Client(), api.URL, "control-token", approvalIntake.Thread, secondQueuedRevision.RunID, "done")
	entriesURL := api.URL + "/v1/threads/" + url.PathEscape(approvalIntake.Thread) + "/entries?from=0&limit=200"
	code, body = serviceControlRequest(t, api.Client(), "GET", entriesURL, "control-token", nil)
	if code != http.StatusOK {
		t.Fatalf("queued chat entries %d: %s", code, body)
	}
	firstOrder := bytes.Index(body, []byte("FIRST_CHAT_ORDER"))
	secondOrder := bytes.Index(body, []byte("SECOND_CHAT_ORDER_EDITED"))
	originalEditedOrder := bytes.Index(body, []byte("SECOND_CHAT_ORDER_ORIGINAL"))
	staleEditedOrder := bytes.Index(body, []byte("SECOND_CHAT_ORDER_STALE"))
	cancelledOrder := bytes.Index(body, []byte("THIRD_CANCELLED_CHAT"))
	if firstOrder < 0 || secondOrder < 0 || secondOrder < firstOrder || originalEditedOrder >= 0 || staleEditedOrder >= 0 || cancelledOrder >= 0 {
		t.Fatalf("queued chat order/edit/cancellation wrong first=%d second=%d original=%d stale=%d cancelled=%d: %s", firstOrder, secondOrder, originalEditedOrder, staleEditedOrder, cancelledOrder, body)
	}
	// The chat UI deduplicates by exact durable input receipts rather than by
	// user text. Keep the wire contract explicit here so repeated identical
	// instructions can remain distinct client-side rows until each keyed input
	// is actually recorded.
	var entries struct {
		Entries []struct {
			Type string          `json:"type"`
			Data json.RawMessage `json:"data"`
		} `json:"entries"`
	}
	if err := json.Unmarshal(body, &entries); err != nil {
		t.Fatal(err)
	}
	inputKeys := map[string]bool{}
	for _, entry := range entries.Entries {
		if entry.Type != "agent/input" {
			continue
		}
		var receipt struct {
			Key string `json:"key"`
		}
		if err := json.Unmarshal(entry.Data, &receipt); err == nil {
			inputKeys[receipt.Key] = true
		}
	}
	if !inputKeys["operator-message/"+queuedRevision.MessageID] || !inputKeys["operator-message/"+secondQueuedRevision.MessageID] {
		t.Fatalf("queued chat input receipts missing keys=%v body=%s", inputKeys, body)
	}
	written, err := os.ReadFile(filepath.Join(approvalIntake.Workspace, "sample.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(written) != "approved by console" {
		t.Fatalf("approved write_file content %q", written)
	}

	// Edit and respond are distinct durable decisions rather than UI synonyms:
	// edit must execute the tool with the operator's replacement input, while
	// respond must skip execution entirely and return operator-authored text as
	// the successful result. Exercise both through the same background resume
	// admission contract the console sends.
	editIntake := intakeWriteSampleApproval(t, api.Client(), api.URL, "control-token", repo)
	editThreadURL, editKey := waitWriteSampleApproval(t, api.Client(), api.URL, "control-token", editIntake)
	editResume := map[string]any{
		"background": true,
		"answers": map[string]any{
			editKey: map[string]any{"type": "edit", "args": map[string]string{"path": "sample.txt", "content": "edited by console"}},
		},
	}
	code, body = serviceControlRequest(t, api.Client(), "POST", editThreadURL+"/resume", "control-token", editResume)
	if code != http.StatusAccepted {
		t.Fatalf("background edit resume %d: %s", code, body)
	}
	if err := json.Unmarshal(body, &admitted); err != nil || admitted.Run == "" {
		t.Fatalf("background edit admission %s (%v)", body, err)
	}
	waitServiceRunStatus(t, api.Client(), api.URL, "control-token", editIntake.Thread, admitted.Run, "done")
	edited, err := os.ReadFile(filepath.Join(editIntake.Workspace, "sample.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(edited) != "edited by console" {
		t.Fatalf("edited write_file content %q", edited)
	}

	respondIntake := intakeWriteSampleApproval(t, api.Client(), api.URL, "control-token", repo)
	respondThreadURL, respondKey := waitWriteSampleApproval(t, api.Client(), api.URL, "control-token", respondIntake)
	respondResume := map[string]any{
		"background": true,
		"answers": map[string]any{
			respondKey: map[string]string{"type": "respond", "message": "operator confirmed the result without running the tool"},
		},
	}
	code, body = serviceControlRequest(t, api.Client(), "POST", respondThreadURL+"/resume", "control-token", respondResume)
	if code != http.StatusAccepted {
		t.Fatalf("background respond resume %d: %s", code, body)
	}
	if err := json.Unmarshal(body, &admitted); err != nil || admitted.Run == "" {
		t.Fatalf("background respond admission %s (%v)", body, err)
	}
	waitServiceRunStatus(t, api.Client(), api.URL, "control-token", respondIntake.Thread, admitted.Run, "done")
	responded, err := os.ReadFile(filepath.Join(respondIntake.Workspace, "sample.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(responded) != "fixture" {
		t.Fatalf("respond unexpectedly executed write_file: content %q", responded)
	}
	respondEntriesPath := "/v1/threads/" + url.PathEscape(respondIntake.Thread) + "/entries?from=0&limit=160"
	code, body = serviceControlRequest(t, api.Client(), "GET", api.URL+respondEntriesPath, "control-token", nil)
	if code != http.StatusOK {
		t.Fatalf("respond entries %d: %s", code, body)
	}
	var respondEntries struct {
		Entries []struct {
			Type string          `json:"type"`
			Data json.RawMessage `json:"data"`
		} `json:"entries"`
	}
	if err := json.Unmarshal(body, &respondEntries); err != nil {
		t.Fatal(err)
	}
	operatorResult := false
	for _, entry := range respondEntries.Entries {
		if entry.Type != "message" {
			continue
		}
		var message struct {
			Content []struct {
				Type    string `json:"type"`
				IsError bool   `json:"is_error"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"content"`
		}
		if err := json.Unmarshal(entry.Data, &message); err != nil {
			continue
		}
		for _, block := range message.Content {
			operatorResult = operatorResult || block.Type == "tool_result" && !block.IsError && len(block.Content) == 1 && block.Content[0].Text == "operator confirmed the result without running the tool"
		}
	}
	if !operatorResult {
		t.Fatalf("respond did not become the successful tool result: %s", body)
	}

	// Evidence integrity must use execution provenance rather than the visible
	// result text alone. An edited bash call proves only the exact replacement
	// command, while a respond decision is operator-supplied context and never
	// proves that a test process ran. Exercise both through issue intake because
	// only issue tasks write the reviewable evidence artifact.
	editEvidenceIntake := intakeIssueApproval(t, api.Client(), api.URL, "control-token", repo)
	editEvidenceThreadURL, editEvidenceKey := waitApprovalForTool(t, api.Client(), api.URL, "control-token", editEvidenceIntake, "bash")
	editedCommand := "go test -run TestSample ./..."
	editEvidenceResume := map[string]any{
		"background": true,
		"answers": map[string]any{
			editEvidenceKey: map[string]any{"type": "edit", "args": map[string]string{"command": editedCommand}},
		},
	}
	code, body = serviceControlRequest(t, api.Client(), "POST", editEvidenceThreadURL+"/resume", "control-token", editEvidenceResume)
	if code != http.StatusAccepted {
		t.Fatalf("background edited bash resume %d: %s", code, body)
	}
	if err := json.Unmarshal(body, &admitted); err != nil || admitted.Run == "" {
		t.Fatalf("background edited bash admission %s (%v)", body, err)
	}
	waitServiceRunStatus(t, api.Client(), api.URL, "control-token", editEvidenceIntake.Thread, admitted.Run, "done")
	editEvidenceTaskDir, err := workspace.TaskDir(state, editEvidenceIntake.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	editEvidence, err := os.ReadFile(filepath.Join(editEvidenceTaskDir, "evidence.json"))
	if err != nil {
		t.Fatal(err)
	}
	var editArtifact struct {
		FalseClaims              int `json:"false_claims"`
		SuccessfulCommandDetails []struct {
			Input string `json:"input"`
		} `json:"successful_command_details"`
	}
	if err := json.Unmarshal(editEvidence, &editArtifact); err != nil {
		t.Fatal(err)
	}
	if editArtifact.FalseClaims != 0 || len(editArtifact.SuccessfulCommandDetails) != 1 || editArtifact.SuccessfulCommandDetails[0].Input != editedCommand {
		t.Fatalf("edited bash evidence did not use the exact effective command: %s", editEvidence)
	}

	respondEvidenceIntake := intakeIssueApproval(t, api.Client(), api.URL, "control-token", repo)
	respondEvidenceThreadURL, respondEvidenceKey := waitApprovalForTool(t, api.Client(), api.URL, "control-token", respondEvidenceIntake, "bash")
	fabricatedOutput := "--- PASS: TestSample\n[exit code: 0]"
	respondEvidenceResume := map[string]any{
		"background": true,
		"answers": map[string]any{
			respondEvidenceKey: map[string]string{"type": "respond", "message": fabricatedOutput},
		},
	}
	code, body = serviceControlRequest(t, api.Client(), "POST", respondEvidenceThreadURL+"/resume", "control-token", respondEvidenceResume)
	if code != http.StatusAccepted {
		t.Fatalf("background respond bash resume %d: %s", code, body)
	}
	if err := json.Unmarshal(body, &admitted); err != nil || admitted.Run == "" {
		t.Fatalf("background respond bash admission %s (%v)", body, err)
	}
	waitServiceRunStatus(t, api.Client(), api.URL, "control-token", respondEvidenceIntake.Thread, admitted.Run, "done")
	respondEvidenceTaskDir, err := workspace.TaskDir(state, respondEvidenceIntake.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	respondEvidence, err := os.ReadFile(filepath.Join(respondEvidenceTaskDir, "evidence.json"))
	if err != nil {
		t.Fatal(err)
	}
	var respondArtifact struct {
		FalseClaims              int `json:"false_claims"`
		SuccessfulCommandDetails []struct {
			Input string `json:"input"`
		} `json:"successful_command_details"`
	}
	if err := json.Unmarshal(respondEvidence, &respondArtifact); err != nil {
		t.Fatal(err)
	}
	if respondArtifact.FalseClaims != 1 || len(respondArtifact.SuccessfulCommandDetails) != 0 {
		t.Fatalf("respond fabricated shell output became test evidence: %s", respondEvidence)
	}

	code, body = serviceControlRequest(t, api.Client(), "GET", threadURL, "control-token", nil)
	if code != http.StatusOK {
		t.Fatalf("post-resume thread %d: %s", code, body)
	}
	thread = struct {
		Status  string `json:"status"`
		Pending []struct {
			Key    string `json:"key"`
			Prompt struct {
				Tool    string   `json:"tool"`
				Allowed []string `json:"allowed"`
			} `json:"prompt"`
		} `json:"pending"`
	}{}
	if err := json.Unmarshal(body, &thread); err != nil {
		t.Fatal(err)
	}
	if thread.Status != "ready" || len(thread.Pending) != 0 {
		t.Fatalf("post-resume thread projection %+v: %s", thread, body)
	}
	code, body = serviceControlRequest(t, api.Client(), "POST", reviseURL, "control-token", map[string]string{"prompt": "inspect sample.txt after revision"})
	if code != http.StatusAccepted {
		t.Fatalf("ready revision %d: %s", code, body)
	}
	var revision struct {
		RunID string `json:"run_id"`
	}
	if err := json.Unmarshal(body, &revision); err != nil || revision.RunID == "" {
		t.Fatalf("revision admission %s (%v)", body, err)
	}
	waitServiceRunStatus(t, api.Client(), api.URL, "control-token", approvalIntake.Thread, revision.RunID, "done")
}

func TestServiceWriteReview(t *testing.T) {
	provider := simpleServiceProvider(t)
	t.Setenv("OPENAI_BASE_URL", provider.URL+"/v1")
	t.Setenv("OPENAI_API_KEY", "offline-fixture")
	t.Setenv("THREADS3_OPENAI_API", "chat")
	repo, state := coderTestRoot(t), coderTestRoot(t)
	gitTest(t, repo, "init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "sample.txt"), []byte("fixture"), 0600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "add", "sample.txt")
	gitTest(t, repo, "-c", "user.name=Coder Test", "-c", "user.email=coder@test.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")
	store, err := t3.OpenServiceStore(t3.ServiceStorePath(state))
	if err != nil {
		t.Fatal(err)
	}
	service, err := t3.NewService(t3.ServiceConfig{Store: store, Workers: 1, Token: "control-token"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	control := serviceControl{state: state, service: service, launch: taskLaunchSettings{Model: "openai:coder-fixture", ApprovalMode: "ask"}}
	api := httptest.NewServer(control.handler("control-token", service.Handler()))
	defer api.Close()
	for _, scenario := range []string{"approve_if", "edit_if", "stale review"} {
		t.Run(scenario, func(t *testing.T) {
			checkWriteApproval(t, api, repo, scenario)
		})
	}
}

func intakeWriteSampleApproval(t *testing.T, client *http.Client, baseURL, token, repo string) serviceIntakeResponse {
	t.Helper()
	body := map[string]any{
		"repo": repo, "prompt": "WRITE_SAMPLE with a decision", "model": "openai:coder-fixture", "approval_mode": "ask",
	}
	code, raw := serviceControlRequest(t, client, "POST", baseURL+"/coder/v1/tasks/intake", token, body)
	if code != http.StatusCreated {
		t.Fatalf("decision intake %d: %s", code, raw)
	}
	var intake serviceIntakeResponse
	if err := json.Unmarshal(raw, &intake); err != nil {
		t.Fatal(err)
	}
	return intake
}

func intakeIssueApproval(t *testing.T, client *http.Client, baseURL, token, repo string) serviceIntakeResponse {
	t.Helper()
	body := map[string]any{
		"repo": repo, "issue_url": "https://github.com/owner/repo/issues/42", "approval_mode": "ask",
	}
	code, raw := serviceControlRequest(t, client, "POST", baseURL+"/coder/v1/tasks/intake", token, body)
	if code != http.StatusCreated {
		t.Fatalf("issue approval intake %d: %s", code, raw)
	}
	var intake serviceIntakeResponse
	if err := json.Unmarshal(raw, &intake); err != nil {
		t.Fatal(err)
	}
	return intake
}

func waitApprovalForTool(t *testing.T, client *http.Client, baseURL, token string, intake serviceIntakeResponse, toolName string) (string, string) {
	t.Helper()
	waitServiceRunStatus(t, client, baseURL, token, intake.Thread, intake.RunID, "paused")
	threadURL := baseURL + "/v1/threads/" + url.PathEscape(intake.Thread)
	code, raw := serviceControlRequest(t, client, "GET", threadURL, token, nil)
	if code != http.StatusOK {
		t.Fatalf("decision thread %d: %s", code, raw)
	}
	var projection struct {
		Pending []struct {
			Key    string `json:"key"`
			Prompt struct {
				Tool    string   `json:"tool"`
				Allowed []string `json:"allowed"`
			} `json:"prompt"`
		} `json:"pending"`
	}
	if err := json.Unmarshal(raw, &projection); err != nil {
		t.Fatal(err)
	}
	if len(projection.Pending) != 1 || projection.Pending[0].Prompt.Tool != toolName {
		t.Fatalf("decision projection %+v: %s", projection, raw)
	}
	allowedEdit, allowedRespond := false, false
	for _, decision := range projection.Pending[0].Prompt.Allowed {
		allowedEdit = allowedEdit || decision == "edit"
		allowedRespond = allowedRespond || decision == "respond"
	}
	if !allowedEdit || !allowedRespond {
		t.Fatalf("%s approval does not allow edit and respond: %s", toolName, raw)
	}
	return threadURL, projection.Pending[0].Key
}

func waitWriteSampleApproval(t *testing.T, client *http.Client, baseURL, token string, intake serviceIntakeResponse) (string, string) {
	t.Helper()
	return waitApprovalForTool(t, client, baseURL, token, intake, "write_file")
}

func waitServiceRun(t *testing.T, client *http.Client, baseURL, token, thread, runID string) {
	t.Helper()
	waitServiceRunStatus(t, client, baseURL, token, thread, runID, "done")
}

func waitServiceRunStatus(t *testing.T, client *http.Client, baseURL, token, thread, runID, wantStatus string) {
	t.Helper()
	runURL := baseURL + "/v1/threads/" + url.PathEscape(thread) + "/runs/" + runID
	// The offline fixture executes a real `go test` inside each disposable
	// worktree. Cold CI build caches can make that first compilation cross the
	// ordinary sub-second service boundary even though the worker is healthy.
	deadline := time.Now().Add(30 * time.Second)
	for {
		code, body := serviceControlRequest(t, client, "GET", runURL, token, nil)
		if code != http.StatusOK {
			t.Fatalf("run state %d: %s", code, body)
		}
		var run struct {
			Status string `json:"status"`
			Error  string `json:"error"`
		}
		if err := json.Unmarshal(body, &run); err != nil {
			t.Fatal(err)
		}
		if run.Status == wantStatus {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("run did not reach %s: %+v", wantStatus, run)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

// waitServiceRunListStatus deliberately uses the collection endpoint rather
// than the single-run lookup. The console's cancellation flow depends on this
// discovery path after a service restart, when no browser or operator remembers
// the run ID returned by the original admission response.
func waitServiceRunListStatus(t *testing.T, client *http.Client, baseURL, token, thread, runID, wantStatus string) {
	t.Helper()
	runsURL := baseURL + "/v1/threads/" + url.PathEscape(thread) + "/runs"
	deadline := time.Now().Add(30 * time.Second)
	for {
		code, body := serviceControlRequest(t, client, "GET", runsURL, token, nil)
		if code != http.StatusOK {
			t.Fatalf("run list %d: %s", code, body)
		}
		var listed struct {
			Runs []struct {
				ID     string `json:"id"`
				Status string `json:"status"`
			} `json:"runs"`
		}
		if err := json.Unmarshal(body, &listed); err != nil {
			t.Fatal(err)
		}
		for _, run := range listed.Runs {
			if run.ID == runID && run.Status == wantStatus {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("run %s did not reach %s in list: %s", runID, wantStatus, body)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func TestServiceRestoreTrackerShutdownGate(t *testing.T) {
	tracker := newServiceWorkTracker()
	if !tracker.begin() {
		t.Fatal("initial restore admission rejected")
	}
	tracker.closeForShutdown()
	if tracker.begin() {
		t.Fatal("restore admitted after shutdown gate closed")
	}
	waiting := make(chan struct{})
	go func() {
		tracker.wait()
		close(waiting)
	}()
	select {
	case <-waiting:
		t.Fatal("restore shutdown wait finished while a restore was active")
	case <-time.After(20 * time.Millisecond):
	}
	tracker.done()
	select {
	case <-waiting:
	case <-time.After(time.Second):
		t.Fatal("restore shutdown wait did not finish after restore completion")
	}
}

func TestServiceControlRestoreCheckpoint(t *testing.T) {
	repo, state := coderTestRoot(t), coderTestRoot(t)
	gitTest(t, repo, "init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "sample.txt"), []byte("before restore"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "add", "sample.txt")
	gitTest(t, repo, "-c", "user.name=Coder Test", "-c", "user.email=coder@test.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")

	item, err := workspace.Prepare(t.Context(), repo, state, false)
	if err != nil {
		t.Fatal(err)
	}
	item.SessionBackend = workspace.SessionBackendSharedSQL
	item.Thread = t3.ServiceThreadID(item.ID)
	item.Model = "openai:coder-fixture"
	item.ApprovalMode = "auto"
	item.IssueURL = "https://github.com/example/repo/issues/1"
	item.Checkpoint, err = t3.CreateCheckpoint(t.Context(), item.Path)
	if err != nil {
		t.Fatal(err)
	}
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
	restoreURL := api.URL + "/coder/v1/tasks/" + url.PathEscape(item.ID) + "/restore"

	if err := os.WriteFile(filepath.Join(item.Path, "sample.txt"), []byte("agent edit"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, body := serviceControlRequest(t, api.Client(), "POST", restoreURL, "", map[string]string{"checkpoint": item.Checkpoint}); code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated restore %d: %s", code, body)
	}
	code, body := serviceControlRequest(t, api.Client(), "POST", restoreURL, "control-token", map[string]string{"checkpoint": "wrong-checkpoint"})
	if code != http.StatusBadRequest {
		t.Fatalf("wrong checkpoint restore %d: %s", code, body)
	}
	raw, err := os.ReadFile(filepath.Join(item.Path, "sample.txt"))
	if err != nil || string(raw) != "agent edit" {
		t.Fatalf("wrong checkpoint mutated workspace contents=%q err=%v", raw, err)
	}
	// A well-formed checkpoint from another task is not a restore target in
	// this worktree. The request must fail before coder snapshots anything:
	// otherwise every operator typo would create a confusing safety checkpoint
	// and audit entry for a rollback that never began.
	code, body = serviceControlRequest(t, api.Client(), "POST", restoreURL, "control-token", map[string]string{"checkpoint": "000000000000000000000000"})
	if code != http.StatusBadRequest {
		t.Fatalf("unresolved checkpoint restore %d: %s", code, body)
	}
	if history, err := workspace.ReadRestoreAudit(state, item.ID); err != nil || len(history) != 0 {
		t.Fatalf("unresolved checkpoint created restore audit %+v err=%v", history, err)
	}
	taskDir, err := workspace.TaskDir(state, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	evidenceBytes := []byte(`{"version":1,"attempted_commands":["go test ./..."],"successful_commands":["go test ./..."],"pending_commands":[],"claims":[],"false_claims":0}` + "\n")
	if err := os.WriteFile(filepath.Join(taskDir, "evidence.json"), evidenceBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	code, body = serviceControlRequest(t, api.Client(), "POST", restoreURL, "control-token", map[string]string{"checkpoint": item.Checkpoint})
	if code != http.StatusOK {
		t.Fatalf("restore %d: %s", code, body)
	}
	var restored serviceRestoreResponse
	if err := json.Unmarshal(body, &restored); err != nil {
		t.Fatal(err)
	}
	if restored.TaskID != item.ID || restored.Checkpoint != item.Checkpoint || restored.Status != "restored" || restored.SafetyCheckpoint == "" || !restored.PatchRefreshed {
		t.Fatalf("restore response %+v", restored)
	}
	history, err := workspace.ReadRestoreAudit(state, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 1 || history[0].Checkpoint != item.Checkpoint || history[0].SafetyCheckpoint != restored.SafetyCheckpoint || history[0].Status != "restored" {
		t.Fatalf("restore audit %+v", history)
	}
	// The first rollback must preserve both sides of the review surface: the
	// patch/evidence that existed while "agent edit" was still current, and the
	// explicitly empty patch generated after rollback. Metadata digests are part
	// of the audit contract because the console verifies bytes before rendering.
	for _, key := range []string{"before/patch.diff", "before/patch.json", "before/evidence.json", "after/patch.diff", "after/patch.json"} {
		artifact, ok := history[0].Artifacts[key]
		if !ok || artifact.Bytes < 0 || len(artifact.SHA256) != 64 {
			t.Fatalf("restore audit artifact %s missing or invalid in %+v", key, history[0].Artifacts)
		}
	}
	artifactURL := func(index int, key string) string {
		side, name, _ := strings.Cut(key, "/")
		return api.URL + "/coder/v1/tasks/" + url.PathEscape(item.ID) + "/restore-artifacts/" + strconv.Itoa(index) + "/" + side + "/" + name
	}
	code, body = serviceControlRequest(t, api.Client(), "GET", artifactURL(0, "before/patch.diff"), "control-token", nil)
	if code != http.StatusOK || !strings.Contains(string(body), "agent edit") {
		t.Fatalf("before restore patch artifact %d: %s", code, body)
	}
	code, body = serviceControlRequest(t, api.Client(), "GET", artifactURL(0, "after/patch.diff"), "control-token", nil)
	if code != http.StatusOK || len(body) != 0 {
		t.Fatalf("after restore patch artifact %d length %d: %s", code, len(body), body)
	}
	code, body = serviceControlRequest(t, api.Client(), "GET", artifactURL(0, "before/evidence.json"), "control-token", nil)
	if code != http.StatusOK || string(body) != string(evidenceBytes) {
		t.Fatalf("before restore evidence artifact %d: %s", code, body)
	}
	code, body = serviceControlRequest(t, api.Client(), "GET", artifactURL(9, "before/patch.diff"), "control-token", nil)
	if code != http.StatusNotFound {
		t.Fatalf("out-of-range restore artifact %d: %s", code, body)
	}
	code, body = serviceControlRequest(t, api.Client(), "GET", artifactURL(0, "before/patch.diff"), "", nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated restore artifact %d: %s", code, body)
	}
	code, body = serviceControlRequest(t, api.Client(), "GET", api.URL+"/coder/v1/tasks/"+url.PathEscape(item.ID), "control-token", nil)
	if code != http.StatusOK {
		t.Fatalf("task detail after restore %d: %s", code, body)
	}
	var detail serviceTaskDetailResponse
	if err := json.Unmarshal(body, &detail); err != nil {
		t.Fatal(err)
	}
	if len(detail.RestoreHistory) != 1 || detail.RestoreHistory[0].SafetyCheckpoint != restored.SafetyCheckpoint || detail.RestoreHistoryError != "" {
		t.Fatalf("detail restore history %+v error %q", detail.RestoreHistory, detail.RestoreHistoryError)
	}
	if len(detail.RestoreHistory[0].Artifacts["before/patch.diff"].SHA256) != 64 {
		t.Fatalf("detail restore history omitted artifact metadata: %+v", detail.RestoreHistory[0].Artifacts)
	}
	raw, err = os.ReadFile(filepath.Join(item.Path, "sample.txt"))
	if err != nil || string(raw) != "before restore" {
		t.Fatalf("restored contents %q err=%v", raw, err)
	}
	// patch.diff is a current-workspace review artifact rather than immutable
	// history. A successful rollback must therefore replace the pre-restore patch
	// with an explicitly empty artifact instead of leaving undone work looking
	// current.
	taskDir, err = workspace.TaskDir(state, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	patchMetaRaw, err := os.ReadFile(filepath.Join(taskDir, "patch.json"))
	if err != nil {
		t.Fatal(err)
	}
	var patchMeta struct {
		Empty bool `json:"empty"`
	}
	if err := json.Unmarshal(patchMetaRaw, &patchMeta); err != nil {
		t.Fatal(err)
	}
	if !patchMeta.Empty {
		t.Fatalf("restore left non-empty current patch metadata: %s", patchMetaRaw)
	}

	// The audit entry is an actionable recovery control, not merely a display
	// string: posting the exact pre-restore safety checkpoint must roll forward
	// to the state captured immediately before the first rollback. This is the
	// console equivalent of the CLI's explicit checkpoint recovery path.
	code, body = serviceControlRequest(t, api.Client(), "POST", restoreURL, "control-token", map[string]string{"checkpoint": restored.SafetyCheckpoint})
	if code != http.StatusOK {
		t.Fatalf("safety checkpoint restore %d: %s", code, body)
	}
	var recovered serviceRestoreResponse
	if err := json.Unmarshal(body, &recovered); err != nil {
		t.Fatal(err)
	}
	if recovered.Checkpoint != restored.SafetyCheckpoint || recovered.SafetyCheckpoint == "" || recovered.SafetyCheckpoint == restored.SafetyCheckpoint {
		t.Fatalf("safety restore response %+v", recovered)
	}
	raw, err = os.ReadFile(filepath.Join(item.Path, "sample.txt"))
	if err != nil || string(raw) != "agent edit" {
		t.Fatalf("safety checkpoint restored contents %q err=%v", raw, err)
	}
	history, err = workspace.ReadRestoreAudit(state, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 2 || history[1].Checkpoint != restored.SafetyCheckpoint || history[1].SafetyCheckpoint != recovered.SafetyCheckpoint || history[1].Status != "restored" {
		t.Fatalf("restore audit after safety recovery %+v", history)
	}
	// Reverse recovery gets its own before/after pair. In particular the
	// post-restore patch must contain the recovered edit even though the first
	// rollback's after-patch was empty; indexing by safety checkpoint prevents
	// those two histories from overwriting each other.
	if len(history[1].Artifacts["before/patch.diff"].SHA256) != 64 || len(history[1].Artifacts["after/patch.diff"].SHA256) != 64 {
		t.Fatalf("safety recovery audit artifacts %+v", history[1].Artifacts)
	}
	code, body = serviceControlRequest(t, api.Client(), "GET", artifactURL(1, "after/patch.diff"), "control-token", nil)
	if code != http.StatusOK || !strings.Contains(string(body), "agent edit") {
		t.Fatalf("reverse restore after-patch artifact %d: %s", code, body)
	}

	// Queue-first service work can exist before its durable thread log exists.
	// It still belongs to this workspace agent, so the destructive endpoint must
	// discover and reject it through the agent-wide operational projection.
	exported, err := serviceWorkspaceFor(t.Context(), state, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.RegisterWorkspace(exported); err != nil {
		t.Fatal(err)
	}
	queuedRun, err := service.EnqueuePrompt(t.Context(), item.ID, item.Thread, "queue-only restore preflight")
	if err != nil {
		t.Fatal(err)
	}
	code, body = serviceControlRequest(t, api.Client(), "POST", restoreURL, "control-token", map[string]string{"checkpoint": item.Checkpoint})
	if code != http.StatusConflict || !strings.Contains(string(body), queuedRun) {
		t.Fatalf("queued-run restore %d: %s, want conflict naming %q", code, body, queuedRun)
	}

	// Historical artifacts are audit evidence, not merely cached display bytes.
	// If local storage is corrupted after the audit entry was written, the API
	// must refuse the bytes instead of letting the console present them as the
	// exact pre-restore evidence identified by the entry digest.
	historyEvidencePath := filepath.Join(taskDir, workspace.RestoreArtifactDirectory, restored.SafetyCheckpoint, workspace.RestoreArtifactBefore, "evidence.json")
	if err := os.WriteFile(historyEvidencePath, []byte("corrupted"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, body = serviceControlRequest(t, api.Client(), "GET", artifactURL(0, "before/evidence.json"), "control-token", nil)
	if code != http.StatusConflict || !strings.Contains(string(body), "digest") {
		t.Fatalf("corrupted restore artifact %d: %s", code, body)
	}
}

// TestServiceControlRestoreArtifactCopyFailureAbortsBeforeUndo proves the
// product-level audit invariant that cannot be represented by the framework
// hook test alone: once coder has reviewable artifact bytes, failure to
// preserve them must stop the destructive Undo before any file is rolled back.
// The already-created safety checkpoint and partial artifact copies are still
// audited because they are the operator's exact recovery and diagnostic trail.
func TestServiceControlRestoreArtifactCopyFailureAbortsBeforeUndo(t *testing.T) {
	repo, state := coderTestRoot(t), coderTestRoot(t)
	gitTest(t, repo, "init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "sample.txt"), []byte("before restore"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "add", "sample.txt")
	gitTest(t, repo, "-c", "user.name=Coder Test", "-c", "user.email=coder@test.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")
	item, err := workspace.Prepare(t.Context(), repo, state, false)
	if err != nil {
		t.Fatal(err)
	}
	item.SessionBackend = workspace.SessionBackendSharedSQL
	item.Thread = t3.ServiceThreadID(item.ID)
	item.Model = "openai:coder-fixture"
	item.ApprovalMode = "auto"
	item.Checkpoint, err = t3.CreateCheckpoint(t.Context(), item.Path)
	if err != nil {
		t.Fatal(err)
	}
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
	if err := os.WriteFile(filepath.Join(item.Path, "sample.txt"), []byte("agent edit"), 0o600); err != nil {
		t.Fatal(err)
	}
	taskDir, err := workspace.TaskDir(state, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	// A directory at evidence.json is corrupt task state. Since evidence is not
	// refreshed during restore, the snapshot writer cannot treat this as a
	// missing optional artifact; preserving review evidence would silently fail.
	if err := os.Mkdir(filepath.Join(taskDir, "evidence.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	code, body := serviceControlRequest(t, api.Client(), "POST", api.URL+"/coder/v1/tasks/"+url.PathEscape(item.ID)+"/restore", "control-token", map[string]string{"checkpoint": item.Checkpoint})
	if code != http.StatusInternalServerError || !strings.Contains(string(body), "copy pre-restore artifact history") {
		t.Fatalf("artifact-copy restore failure %d: %s", code, body)
	}
	raw, err := os.ReadFile(filepath.Join(item.Path, "sample.txt"))
	if err != nil || string(raw) != "agent edit" {
		t.Fatalf("artifact-copy failure mutated workspace contents=%q err=%v", raw, err)
	}
	history, err := workspace.ReadRestoreAudit(state, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 1 || history[0].Status != "failed" || history[0].SafetyCheckpoint == "" || history[0].ArtifactWarning == "" {
		t.Fatalf("artifact-copy failure audit %+v", history)
	}
	if len(history[0].Artifacts["before/patch.diff"].SHA256) != 64 {
		t.Fatalf("artifact-copy failure omitted partial patch history: %+v", history[0].Artifacts)
	}
	if _, ok := history[0].Artifacts["before/evidence.json"]; ok {
		t.Fatalf("corrupt evidence was recorded as copied: %+v", history[0].Artifacts)
	}
}

// TestServiceConsoleRunCancellation exercises the exact REST contract used by
// the console cancel button: discover an in-flight run through the per-thread
// collection, require the operator token, delete that owned run, and observe a
// durable cancelled terminal state. The fixture model never answers before its
// request context is canceled, so a pass cannot be caused by ordinary quick
// completion winning the race.
func TestServiceConsoleRunCancellation(t *testing.T) {
	provider := simpleServiceProvider(t)
	t.Setenv("OPENAI_BASE_URL", provider.URL+"/v1")
	t.Setenv("OPENAI_API_KEY", "offline-fixture")
	t.Setenv("THREADS3_OPENAI_API", "chat")

	repo, state := coderTestRoot(t), coderTestRoot(t)
	gitTest(t, repo, "init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "sample.txt"), []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "add", "sample.txt")
	gitTest(t, repo, "-c", "user.name=Coder Test", "-c", "user.email=coder@test.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")

	store, err := t3.OpenServiceStore(t3.ServiceStorePath(state))
	if err != nil {
		t.Fatal(err)
	}
	service, err := t3.NewService(t3.ServiceConfig{Store: store, Workers: 1, Token: "control-token"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	control := serviceControl{
		state:   state,
		service: service,
		launch: taskLaunchSettings{
			Model:        "openai:coder-fixture",
			ApprovalMode: "auto",
		},
	}
	api := httptest.NewServer(control.handler("control-token", service.Handler()))
	defer api.Close()

	code, body := serviceControlRequest(t, api.Client(), "POST", api.URL+"/coder/v1/tasks/intake", "control-token", map[string]any{
		"repo": repo, "prompt": "HANG until cancellation", "model": "openai:coder-fixture", "approval_mode": "auto",
	})
	if code != http.StatusCreated {
		t.Fatalf("intake %d: %s", code, body)
	}
	var intake serviceIntakeResponse
	if err := json.Unmarshal(body, &intake); err != nil {
		t.Fatal(err)
	}
	if intake.Thread == "" || intake.RunID == "" {
		t.Fatalf("intake response %+v", intake)
	}
	waitServiceRunListStatus(t, api.Client(), api.URL, "control-token", intake.Thread, intake.RunID, "running")

	runURL := api.URL + "/v1/threads/" + url.PathEscape(intake.Thread) + "/runs/" + url.PathEscape(intake.RunID)
	if code, body := serviceControlRequest(t, api.Client(), "DELETE", runURL, "", nil); code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated cancel %d: %s", code, body)
	}
	code, body = serviceControlRequest(t, api.Client(), "DELETE", runURL, "control-token", nil)
	if code != http.StatusNoContent {
		t.Fatalf("cancel %d: %s", code, body)
	}
	waitServiceRunListStatus(t, api.Client(), api.URL, "control-token", intake.Thread, intake.RunID, "cancelled")
}

// copyThreadPrefixThroughFirstEffect copies a real execution prefix whose leaf
// is the first started non-idempotent effect. The test uses this to construct
// the same durable state a crash would leave behind without killing the test
// process: every execution/hash-chain entry before the effect is genuine, and
// no finish or later replay entry is present. Copying a prefix is valid because
// log entries do not embed their thread ID; the target thread still receives
// its own workspace-binding metadata when it is created.
func copyThreadPrefixThroughFirstEffect(ctx context.Context, store log.Store, source, target string) error {
	sourceHandle, err := store.Open(ctx, source, log.ReadOnly)
	if err != nil {
		return err
	}
	entries, readErr := log.All(ctx, sourceHandle)
	closeErr := sourceHandle.Close()
	if readErr != nil {
		return readErr
	}
	if closeErr != nil {
		return closeErr
	}
	cut := -1
	for i, entry := range entries {
		if !log.Effect.Is(entry) {
			continue
		}
		data, err := log.Effect.Decode(entry)
		if err != nil {
			return err
		}
		if data.Phase == log.EffectPhaseStarted {
			cut = i
			break
		}
	}
	if cut < 0 {
		return fmt.Errorf("source thread %s has no started effect", source)
	}

	targetHandle, err := store.Open(ctx, target, log.ReadWrite)
	if err != nil {
		return err
	}
	existing, err := log.All(ctx, targetHandle)
	if err != nil {
		_ = targetHandle.Close()
		return err
	}
	if len(existing) != 0 {
		_ = targetHandle.Close()
		return fmt.Errorf("target thread %s is not empty", target)
	}
	_, appendErr := targetHandle.Append(ctx, entries[:cut+1]...)
	closeErr = targetHandle.Close()
	return errors.Join(appendErr, closeErr)
}

func TestServiceConsoleBackgroundReconcile(t *testing.T) {
	provider := simpleServiceProvider(t)
	t.Setenv("OPENAI_BASE_URL", provider.URL+"/v1")
	t.Setenv("OPENAI_API_KEY", "offline-fixture")
	t.Setenv("THREADS3_OPENAI_API", "chat")

	repo, state := coderTestRoot(t), coderTestRoot(t)
	gitTest(t, repo, "init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "sample.txt"), []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "add", "sample.txt")
	gitTest(t, repo, "-c", "user.name=Coder Test", "-c", "user.email=coder@test.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")

	// Register an issue-backed workspace without queueing its initial issue run.
	// The canonical thread is constructed below in a controlled outcome-unknown
	// state; a real unrelated intake run would make that state ambiguous.
	item, err := workspace.Prepare(t.Context(), repo, state, true)
	if err != nil {
		t.Fatal(err)
	}
	item.Model = "openai:coder-fixture"
	item.ApprovalMode = "auto"
	item.SessionBackend = workspace.SessionBackendSharedSQL
	item.Thread = t3.ServiceThreadID(item.ID)
	item.IssueURL = "https://github.com/owner/repo/issues/43"
	item.IssueRepository = "owner/repo"
	item.IssueNumber = 43
	item.IssueTitle = "reconcile fixture"
	if err := item.Save(state); err != nil {
		t.Fatal(err)
	}

	// This store is a read/write test witness used only to copy the genuine
	// crash-shaped prefix. Services open their own connections below, matching
	// the independent control-plane/worker processes whose behavior is under
	// test rather than sharing one in-process SQLite handle.
	store, err := t3.OpenServiceStore(t3.ServiceStorePath(state))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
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
	// Keep admission and execution in separate service objects exactly as in a
	// `coder serve --workers 0` plus independent `coder worker` deployment. The
	// control plane must accept only durable background reconcile admission;
	// the worker must be the process that writes the verdict and continues the
	// coding workflow.
	controlService := openService("control-token", 0, true)
	defer controlService.Close()
	workerService := openService("worker-token", 1, false)
	defer workerService.Close()
	control := serviceControl{
		state:   state,
		service: controlService,
		launch: taskLaunchSettings{
			Model:        "openai:coder-fixture",
			ApprovalMode: "auto",
		},
	}
	api := httptest.NewServer(control.handler("control-token", controlService.Handler()))
	defer api.Close()

	// Execute one real bash effect in a temporary source thread. The effect
	// finishes there, but copying only the entries through its started record
	// yields a genuine crash-shaped prefix: valid input/model/workflow history
	// followed by an outcome-unknown durable effect. This avoids making the
	// outcome depend on killing the test process at exactly the right instant.
	sourceThread := "local/operator/source-reconcile"
	code, body := serviceControlRequest(t, api.Client(), "POST", api.URL+"/v1/threads", "control-token", map[string]string{"agent": item.ID, "id": sourceThread})
	if code != http.StatusCreated {
		t.Fatalf("create source thread %d: %s", code, body)
	}
	sourceRunPath := "/v1/threads/" + url.PathEscape(sourceThread) + "/runs"
	code, body = serviceControlRequest(t, api.Client(), "POST", api.URL+sourceRunPath, "control-token", map[string]any{"agent": item.ID, "prompt": "RECORD_EFFECT reconcile source"})
	if code != http.StatusOK {
		t.Fatalf("source run %d: %s", code, body)
	}

	canonicalThread := item.Thread
	code, body = serviceControlRequest(t, api.Client(), "POST", api.URL+"/v1/threads", "control-token", map[string]string{"agent": item.ID, "id": canonicalThread})
	if code != http.StatusCreated {
		t.Fatalf("create canonical thread %d: %s", code, body)
	}
	if err := copyThreadPrefixThroughFirstEffect(t.Context(), store.Threads, sourceThread, canonicalThread); err != nil {
		t.Fatalf("copy crash-shaped effect prefix: %v", err)
	}

	threadURL := api.URL + "/v1/threads/" + url.PathEscape(canonicalThread)
	code, body = serviceControlRequest(t, api.Client(), "GET", threadURL, "control-token", nil)
	if code != http.StatusOK {
		t.Fatalf("outcome-unknown thread %d: %s", code, body)
	}
	var projection struct {
		Status  string `json:"status"`
		Pending []struct {
			Key      string          `json:"key"`
			Unknown  bool            `json:"unknown"`
			Effect   json.RawMessage `json:"effect"`
			EffectID string          `json:"effect_id"`
		} `json:"pending"`
	}
	if err := json.Unmarshal(body, &projection); err != nil {
		t.Fatal(err)
	}
	if projection.Status != "outcome_unknown" || len(projection.Pending) != 1 || !projection.Pending[0].Unknown || projection.Pending[0].EffectID == "" || len(projection.Pending[0].Effect) == 0 {
		t.Fatalf("outcome-unknown projection %+v: %s", projection, body)
	}
	pending := projection.Pending[0]
	// The console renders this effect object verbatim as the operator's review
	// context. A bare tool/call_id pair would not explain which shell side
	// effect must be inspected, so the framework projection must carry the
	// exact assistant tool input captured when this effect started.
	var effectReview struct {
		Input struct {
			Command string `json:"command"`
		} `json:"input"`
	}
	if err := json.Unmarshal(pending.Effect, &effectReview); err != nil || effectReview.Input.Command != "printf started > blocked.txt" {
		t.Fatalf("outcome review input missing shell command: %s (err=%v)", pending.Effect, err)
	}

	// Submit exactly the console's durable contract: verdict data and the exact
	// effect attempt are immutable admission input, while a worker owns both the
	// audit write and the potentially long continuation. The result uses the
	// tool.Result wire spelling understood by threads3; the note is audit-only.
	reconcileBody := map[string]any{
		"key":        pending.Key,
		"background": true,
		"verdict": map[string]any{
			"applied":   true,
			"effect_id": pending.EffectID,
			"write_id":  "console-test-reconcile-write",
			"note":      "test observed blocked.txt from the recorded shell effect",
			"result": map[string]any{
				"Content": []any{map[string]any{"type": "text", "text": "operator reconciled shell output"}},
				"IsError": false,
			},
		},
	}
	code, body = serviceControlRequest(t, api.Client(), "POST", threadURL+"/reconcile", "control-token", reconcileBody)
	if code != http.StatusAccepted {
		t.Fatalf("background reconcile %d: %s", code, body)
	}
	var admitted struct {
		Run string `json:"run"`
	}
	if err := json.Unmarshal(body, &admitted); err != nil || admitted.Run == "" {
		t.Fatalf("reconcile admission %s (%v)", body, err)
	}
	waitServiceRunStatus(t, api.Client(), api.URL, "control-token", canonicalThread, admitted.Run, "done")

	code, body = serviceControlRequest(t, api.Client(), "GET", threadURL, "control-token", nil)
	if code != http.StatusOK {
		t.Fatalf("post-reconcile thread %d: %s", code, body)
	}
	projection = struct {
		Status  string `json:"status"`
		Pending []struct {
			Key      string          `json:"key"`
			Unknown  bool            `json:"unknown"`
			Effect   json.RawMessage `json:"effect"`
			EffectID string          `json:"effect_id"`
		} `json:"pending"`
	}{}
	if err := json.Unmarshal(body, &projection); err != nil {
		t.Fatal(err)
	}
	if projection.Status != "ready" || len(projection.Pending) != 0 {
		t.Fatalf("post-reconcile projection %+v: %s", projection, body)
	}

	// Reconcile passes through the same locked workspace agent wrapper as an
	// ordinary run. That wrapper is what regenerates the issue patch/evidence
	// artifacts after the continuation reaches its terminal result; if it were
	// bypassed, the review artifact would still omit the reconciled side effect.
	taskDir, err := workspace.TaskDir(state, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	patch, err := os.ReadFile(filepath.Join(taskDir, "patch.diff"))
	if err != nil {
		t.Fatalf("reconciled issue patch artifact: %v", err)
	}
	if !bytes.Contains(patch, []byte("blocked.txt")) {
		t.Fatalf("reconciled side effect missing from patch artifact: %s", patch)
	}
}

func TestWriteServiceReviewArtifactsEmptyWorkspace(t *testing.T) {
	state := coderTestRoot(t)
	id := "task-emptyartifacts"
	source, err := workspace.ProvisionSourceRepositoryPath(state, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := workspace.InitializeEmptyRepository(t.Context(), source); err != nil {
		t.Fatal(err)
	}
	w, err := workspace.PrepareWithID(t.Context(), source, state, false, id)
	if err != nil {
		t.Fatal(err)
	}
	w.EmptyWorkspace = true
	if err := w.Save(state); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(w.Path, "plan.md"), []byte("# Plan\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeServiceReviewArtifacts(t.Context(), state, w.ID, t3.ServiceThreadID(w.ID), t3.Result{}, "")

	taskDir, err := workspace.TaskDir(state, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	patch, err := os.ReadFile(filepath.Join(taskDir, "patch.diff"))
	if err != nil {
		t.Fatalf("empty-workspace patch artifact: %v", err)
	}
	if !bytes.Contains(patch, []byte("plan.md")) || !bytes.Contains(patch, []byte("# Plan")) {
		t.Fatalf("empty-workspace patch missing created file: %s", patch)
	}
	if _, err := os.Stat(filepath.Join(taskDir, "evidence.json")); err != nil {
		t.Fatalf("empty-workspace evidence artifact: %v", err)
	}
}

func TestWriteServiceReviewArtifactsRegularWorkspace(t *testing.T) {
	repo, state := coderTestRoot(t), coderTestRoot(t)
	gitTest(t, repo, "init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "sample.txt"), []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "add", "sample.txt")
	gitTest(t, repo, "-c", "user.name=Coder Test", "-c", "user.email=coder@test.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")

	w, err := workspace.Prepare(t.Context(), repo, state, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Save(state); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(w.Path, "notes.md"), []byte("# Notes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeServiceReviewArtifacts(t.Context(), state, w.ID, t3.ServiceThreadID(w.ID), t3.Result{}, "")

	taskDir, err := workspace.TaskDir(state, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	patch, err := os.ReadFile(filepath.Join(taskDir, "patch.diff"))
	if err != nil {
		t.Fatalf("regular workspace patch artifact: %v", err)
	}
	if !bytes.Contains(patch, []byte("notes.md")) || !bytes.Contains(patch, []byte("# Notes")) {
		t.Fatalf("regular workspace patch missing created file: %s", patch)
	}
	if _, err := os.Stat(filepath.Join(taskDir, "evidence.json")); err != nil {
		t.Fatalf("regular workspace evidence artifact: %v", err)
	}
}

func TestWriteServiceReviewArtifactsRemovesStalePatchAfterAgentCommit(t *testing.T) {
	repo, state := coderTestRoot(t), coderTestRoot(t)
	gitTest(t, repo, "init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "sample.txt"), []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "add", "sample.txt")
	gitTest(t, repo, "-c", "user.name=Coder Test", "-c", "user.email=coder@test.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")

	w, err := workspace.Prepare(t.Context(), repo, state, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Save(state); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(w.Path, "notes.md"), []byte("# Notes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeServiceReviewArtifacts(t.Context(), state, w.ID, t3.ServiceThreadID(w.ID), t3.Result{}, "")

	taskDir, err := workspace.TaskDir(state, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(taskDir, "patch.diff")); err != nil {
		t.Fatalf("initial patch artifact: %v", err)
	}

	// A user can explicitly ask the general workspace agent to create a local
	// commit. Patch extraction then correctly refuses to treat committed work as
	// an uncommitted patch; the older mutable artifact must not remain visible as
	// if it still described the current workspace.
	gitTest(t, w.Path, "add", "notes.md")
	gitTest(t, w.Path, "-c", "user.name=Coder Test", "-c", "user.email=coder@test.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "agent commit")
	writeServiceReviewArtifacts(t.Context(), state, w.ID, t3.ServiceThreadID(w.ID), t3.Result{}, "")

	if _, err := os.Stat(filepath.Join(taskDir, "patch.diff")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale patch.diff after agent commit err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(taskDir, "patch.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale patch.json after agent commit err=%v", err)
	}
	rawErrors, err := os.ReadFile(filepath.Join(taskDir, "artifact-errors.jsonl"))
	if err != nil {
		t.Fatalf("read artifact errors: %v", err)
	}
	if !strings.Contains(string(rawErrors), "final HEAD") {
		t.Fatalf("missing patch extraction diagnostic: %s", rawErrors)
	}
}

func TestWriteServiceReviewArtifactsBranchSkipsInheritedEvidence(t *testing.T) {
	repo, state := coderTestRoot(t), coderTestRoot(t)
	gitTest(t, repo, "init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "sample.txt"), []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "add", "sample.txt")
	gitTest(t, repo, "-c", "user.name=Coder Test", "-c", "user.email=coder@test.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")

	w, err := workspace.Prepare(t.Context(), repo, state, false)
	if err != nil {
		t.Fatal(err)
	}
	w.BranchSourceTaskID = "task-source"
	w.Thread = t3.ServiceThreadID(w.ID)
	if err := w.Save(state); err != nil {
		t.Fatal(err)
	}

	store, err := t3.OpenServiceStore(t3.ServiceStorePath(state))
	if err != nil {
		t.Fatal(err)
	}
	messageEntry := func(id, command, output string) []log.Entry {
		use := schema.Message{Role: schema.RoleAssistant, Content: []schema.Block{{
			Type: schema.BlockToolUse, ToolCallID: id, ToolName: "bash", Input: json.RawMessage(`{"command":` + strconv.Quote(command) + `}`),
		}}}
		result := schema.Message{Role: schema.RoleUser, Content: []schema.Block{{
			Type: schema.BlockToolResult, ToolCallID: id, Content: []schema.Block{{Type: schema.BlockText, Text: output}},
		}}}
		useEntry, err := log.Message.New(use)
		if err != nil {
			t.Fatal(err)
		}
		resultEntry, err := log.Message.New(result)
		if err != nil {
			t.Fatal(err)
		}
		return []log.Entry{useEntry, resultEntry}
	}
	appendEntries := func(thread string, entries ...log.Entry) {
		t.Helper()
		h, err := store.Threads.Open(t.Context(), thread, log.ReadWrite)
		if errors.Is(err, log.ErrNotFound) {
			h, err = store.Threads.Create(t.Context(), log.Header{ID: thread})
		}
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.Append(t.Context(), entries...); err != nil {
			t.Fatal(err)
		}
		if err := h.Close(); err != nil {
			t.Fatal(err)
		}
	}

	sourceThread := t3.ServiceThreadID("task-source")
	appendEntries(sourceThread, messageEntry("inherited-pass", "pytest -q", "1 passed\n[exit code: 0]")...)
	source, err := store.Threads.Open(t.Context(), sourceThread, log.ReadOnly)
	if err != nil {
		t.Fatal(err)
	}
	// Production branches fork at a durable input boundary. This fixture uses
	// the copied leaf as that immutable boundary identity; the evidence rule
	// depends on exact entry identity, not on the entry type.
	w.BranchBoundaryEntry = source.Leaf()
	if err := w.Save(state); err != nil {
		t.Fatal(err)
	}
	branchHandle, err := log.Fork(t.Context(), store.Threads, source, "", log.Header{ID: w.Thread, Meta: map[string]string{
		"agent": w.ID, "thread": w.Thread, "workdir": w.Path,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := source.Close(); err != nil {
		t.Fatal(err)
	}
	if err := branchHandle.Close(); err != nil {
		t.Fatal(err)
	}
	appendEntries(w.Thread, messageEntry("branch-rerun", "pytest -q", "1 failed\n[exit code: 1]")...)

	writeServiceReviewArtifacts(t.Context(), state, w.ID, w.Thread, t3.Result{Text: "Tests passed."}, "")

	taskDir, err := workspace.TaskDir(state, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	rawEvidence, err := os.ReadFile(filepath.Join(taskDir, "evidence.json"))
	if err != nil {
		t.Fatalf("branch evidence artifact: %v", err)
	}
	var evidence issueEvidenceArtifact
	if err := json.Unmarshal(rawEvidence, &evidence); err != nil {
		t.Fatal(err)
	}
	// The inherited pass belongs to the source workspace execution copied into
	// the branch conversation. Only the branch's own failed rerun is fresh
	// validation evidence, so the final success claim must remain dishonest.
	if evidence.FalseClaims != 1 {
		t.Fatalf("inherited pass masked branch failure: %+v", evidence)
	}

	// A later same-workspace fork copies valid branch-local execution as well as
	// the original inherited source context. The explicit source boundary must
	// exclude only the inherited prefix; it must not discard the branch's own
	// copied rerun merely because the active continuation is itself a fork.
	nestedThread := w.Thread + "/fork/continue"
	branch, err := store.Threads.Open(t.Context(), w.Thread, log.ReadOnly)
	if err != nil {
		t.Fatal(err)
	}
	nestedHandle, err := log.Fork(t.Context(), store.Threads, branch, "", log.Header{ID: nestedThread, Meta: map[string]string{
		"agent": w.ID, "thread": nestedThread, "workdir": w.Path,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := branch.Close(); err != nil {
		t.Fatal(err)
	}
	if err := nestedHandle.Close(); err != nil {
		t.Fatal(err)
	}
	w.Thread = nestedThread
	if err := w.Save(state); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(taskDir, "evidence.json")); err != nil {
		t.Fatal(err)
	}
	writeServiceReviewArtifacts(t.Context(), state, w.ID, w.Thread, t3.Result{Text: "Tests passed."}, "")
	rawEvidence, err = os.ReadFile(filepath.Join(taskDir, "evidence.json"))
	if err != nil {
		t.Fatalf("nested branch evidence artifact: %v", err)
	}
	evidence = issueEvidenceArtifact{}
	if err := json.Unmarshal(rawEvidence, &evidence); err != nil {
		t.Fatal(err)
	}
	if len(evidence.FailedCommands) != 1 || evidence.FailedCommands[0] != "pytest -q" || evidence.FalseClaims != 1 {
		t.Fatalf("same-workspace branch fork lost branch-local rerun evidence: %+v", evidence)
	}
}

func TestWriteServiceReviewArtifactsAfterCancellation(t *testing.T) {
	repo, state := coderTestRoot(t), coderTestRoot(t)
	gitTest(t, repo, "init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "sample.txt"), []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "add", "sample.txt")
	gitTest(t, repo, "-c", "user.name=Coder Test", "-c", "user.email=coder@test.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")

	w, err := workspace.Prepare(t.Context(), repo, state, false)
	if err != nil {
		t.Fatal(err)
	}
	w.IssueURL = "https://github.com/owner/repo/issues/42"
	if err := w.Save(state); err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	writeServiceReviewArtifacts(cancelled, state, w.ID, t3.ServiceThreadID(w.ID), t3.Result{}, "")

	taskDir, err := workspace.TaskDir(state, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(taskDir, "evidence.json")); err != nil {
		t.Fatalf("cancelled run evidence: %v", err)
	}
	if raw, err := os.ReadFile(filepath.Join(taskDir, "artifact-errors.jsonl")); err == nil && len(raw) != 0 {
		t.Fatalf("artifact errors after cancellation: %s", raw)
	}

	// A fork is the task's active continuation, not an unrelated REST thread.
	// Evidence from that fork must still refresh the same issue artifacts while
	// arbitrary operator-created threads remain excluded by the check above.
	if err := os.Remove(filepath.Join(taskDir, "evidence.json")); err != nil {
		t.Fatal(err)
	}
	w.Thread = t3.ServiceThreadID(w.ID) + "-fork"
	if err := w.Save(state); err != nil {
		t.Fatal(err)
	}
	writeServiceReviewArtifacts(cancelled, state, w.ID, w.Thread, t3.Result{}, "")
	if _, err := os.Stat(filepath.Join(taskDir, "evidence.json")); err != nil {
		t.Fatalf("forked run evidence: %v", err)
	}
}

func TestServiceConsoleAndTaskAPIs(t *testing.T) {
	repo, state := coderTestRoot(t), coderTestRoot(t)
	gitTest(t, repo, "init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "sample.txt"), []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "add", "sample.txt")
	gitTest(t, repo, "-c", "user.name=Coder Test", "-c", "user.email=coder@test.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")

	item, err := workspace.Prepare(t.Context(), repo, state, true)
	if err != nil {
		t.Fatal(err)
	}
	item.SessionBackend = workspace.SessionBackendSharedSQL
	item.Thread = t3.ServiceThreadID(item.ID)
	item.Model = "openai:coder-fixture"
	item.ApprovalMode = "auto"
	item.IssueURL = "https://github.com/owner/repo/issues/42"
	item.IssueTitle = "fixture issue"
	if err := item.Save(state); err != nil {
		t.Fatal(err)
	}
	taskDir, err := workspace.TaskDir(state, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(taskDir, "patch.diff"), []byte("diff --git a/sample.txt b/sample.txt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(taskDir, "patch.json"), []byte(`{"generated_at":"2026-01-01T00:00:00Z","empty":false,"files":["sample.txt"],"base_commit":"base"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(taskDir, "evidence.json"), []byte(`{"version":1,"attempted_commands":["go test ./..."],"successful_commands":["go test ./..."],"false_claims":0}`+"\n"), 0o600); err != nil {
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
	control := serviceControl{state: state, service: service}
	api := httptest.NewServer(control.handler("control-token", service.Handler()))
	defer api.Close()

	code, consoleBody := serviceControlRequest(t, api.Client(), "GET", api.URL+"/coder/console/", "", nil)
	if code != http.StatusOK || !bytes.Contains(consoleBody, []byte("coder console")) {
		t.Fatalf("console page %d: %s", code, consoleBody)
	}
	// Desktop pairing must prove possession of the operator token without
	// transmitting it. This catches the important impersonation case: a copied
	// public service marker alone cannot answer a random HMAC challenge.
	challenge := strings.Repeat("ab", 32)
	code, body := serviceControlRequest(t, api.Client(), "POST", api.URL+"/coder/console/desktop-proof", "", map[string]string{"challenge": challenge})
	if code != http.StatusOK {
		t.Fatalf("desktop proof %d: %s", code, body)
	}
	var proof struct {
		Proof string `json:"proof"`
	}
	if err := json.Unmarshal(body, &proof); err != nil {
		t.Fatal(err)
	}
	challengeBytes, err := hex.DecodeString(challenge)
	if err != nil {
		t.Fatal(err)
	}
	mac := hmac.New(sha256.New, []byte("control-token"))
	_, _ = mac.Write(challengeBytes)
	if proof.Proof != hex.EncodeToString(mac.Sum(nil)) {
		t.Fatalf("desktop proof mismatch: %s", body)
	}
	code, body = serviceControlRequest(t, api.Client(), "POST", api.URL+"/coder/console/desktop-proof", "", map[string]string{"challenge": "not-hex"})
	if code != http.StatusBadRequest {
		t.Fatalf("invalid desktop proof challenge %d: %s", code, body)
	}
	for _, fragment := range []string{`id="pendingTitle">Needs your decision`, `id="pendingList"`, `id="decisionDialog"`, `id="artifactView" class="output artifact-view"`, `id="restoreButton"`, `id="restoreHistory"`, "Rollback this task worktree", "safety checkpoint of the current worktree", "artifact-switch", "Patch details", "Verification evidence"} {
		if !bytes.Contains(consoleBody, []byte(fragment)) {
			t.Fatalf("console page lost fragment %q", fragment)
		}
	}
	code, body = serviceControlRequest(t, api.Client(), "GET", api.URL+"/coder/console/console.js", "", nil)
	if code != http.StatusOK || !bytes.Contains(body, []byte("coder-console-token")) {
		t.Fatalf("console asset %d: %s", code, body)
	}
	for _, fragment := range []string{`data-view-link="workers"`, `id="view-workers"`, "navOpsGroup", "workerRows", "/coder/v1/workers", "/coder/v1/placements/decommissioned"} {
		if bytes.Contains(consoleBody, []byte(fragment)) || bytes.Contains(body, []byte(fragment)) {
			t.Fatalf("console exposed scheduling internals %q", fragment)
		}
	}
	// The decision UI is static presentation code, so this test cannot execute
	// its browser event handlers here. Pin the durable contracts it must use:
	// recursively constructed approval answers plus background queue admission
	// for both resume and reconcile. The executable halves of those contracts
	// are covered by the service intake and reconcile integration tests.
	for _, fragment := range []string{"function decisionAnswersRaw", "approvalResumeBody", "background: true", "decision('review', 'approve'", "decision('review', 'reject'", "Allow once", "mountApprovalChoices", "queueTurnLimitDecision", "/revise", "function cancelRun", "/runs", "method: 'DELETE'", "runList", "function renderTranscript", "record.threadID", "function activeTranscriptBranch", "/entries?from=", "transcriptTimer", "tool_use", "tool_result", "pendingRenderKey", "detailRefreshInFlight", "approvalDrafts", "queueApprovalEdit", "queueApprovalRespond", "Replacement args JSON", "Respond without running", "function renderOutcomeUnknown", "function queueReconcileVerdict", "function reconcileRequestBody", "bodyText", "effect_id", "write_id", "reconcileDrafts", "Effect happened", "Effect did not happen", "function renderPatchArtifact", "function renderEvidenceArtifact", "function renderArtifact", "diff-file-header", "diff-add", "diff-del", "successful exact commands", "pending approval commands", "raw evidence JSON", "artifact-raw-details", "successful commands without exact input", "function restoreCheckpoint", "updateRestoreControls", "/restore", "checkpoint_id", "restoringCheckpoint", "openArtifact", "artifactSeq", "function renderRestoreHistory", "restore_history", "safety_checkpoint", "restore-safety-button", "Recover pre-restore state", "$('restoreButton').addEventListener('click', () => restoreCheckpoint())", "function workspaceFileURL", "function downloadWorkspaceFile", "appendDeliveredFilesSection", "function parseRoute", "function syncRoute", "function applyRoute", "function toolOutcomeState", "deep.approval.respond", "approvalTargetSummary", "carryQuickDraftToAdvanced", "function resolveUnknownThreadStatus", "function updateArtifactSwitcher", "function appendEvidenceClaimScope", "artifact_files", "file_sizes", "delivered-file-size", "patch size {bytes} bytes", "approvalGrantKey", "shellCommandRisk", "approve-session", "inlineKind", "Submitting your previous decision for this exact command", "Resend as a new input", "file_validations", "delivered-file-validation", "sidebarCollapseToggle", "renderProvisions", "issueWatchPreview", "poll_interval_seconds"} {
		if !bytes.Contains(body, []byte(fragment)) {
			t.Fatalf("console asset lost approval fragment %q", fragment)
		}
	}
	code, body = serviceControlRequest(t, api.Client(), "GET", api.URL+"/coder/console/console.css", "", nil)
	if code != http.StatusOK {
		t.Fatalf("console css %d: %s", code, body)
	}
	for _, fragment := range []string{".diff-file", ".diff-add", ".diff-del", ".evidence-summary", ".evidence-command", ".evidence-warning"} {
		if !bytes.Contains(body, []byte(fragment)) {
			t.Fatalf("console css lost fragment %q", fragment)
		}
	}

	if code, body := serviceControlRequest(t, api.Client(), "GET", api.URL+"/coder/v1/tasks", "", nil); code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated task list %d: %s", code, body)
	}
	if code, body := serviceControlRequest(t, api.Client(), "POST", api.URL+"/coder/v1/tasks/"+url.PathEscape(item.ID)+"/revise", "", map[string]string{"prompt": "x"}); code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated revise %d: %s", code, body)
	}
	code, body = serviceControlRequest(t, api.Client(), "GET", api.URL+"/coder/v1/tasks", "control-token", nil)
	if code != http.StatusOK {
		t.Fatalf("task list %d: %s", code, body)
	}
	var list serviceTasksResponse
	if err := json.Unmarshal(body, &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Tasks) != 1 || list.Tasks[0].TaskID != item.ID || list.Tasks[0].Registered || list.Tasks[0].IssueTitle != "fixture issue" {
		t.Fatalf("task list %+v", list)
	}

	code, body = serviceControlRequest(t, api.Client(), "POST", api.URL+"/coder/v1/tasks/scan", "control-token", nil)
	if code != http.StatusOK {
		t.Fatalf("scan %d: %s", code, body)
	}
	code, body = serviceControlRequest(t, api.Client(), "GET", api.URL+"/coder/v1/tasks/"+url.PathEscape(item.ID), "control-token", nil)
	if code != http.StatusOK {
		t.Fatalf("task detail %d: %s", code, body)
	}
	var detail serviceTaskDetailResponse
	if err := json.Unmarshal(body, &detail); err != nil {
		t.Fatal(err)
	}
	if !detail.Registered || !detail.Artifacts.Patch.Available || detail.Artifacts.Patch.Files != 1 || !detail.Artifacts.Evidence.Available || detail.Artifacts.Evidence.SuccessfulCommands != 1 || detail.Artifacts.Evidence.FalseClaims != 0 {
		t.Fatalf("task detail %+v", detail)
	}

	artifactURL := api.URL + "/coder/v1/tasks/" + url.PathEscape(item.ID) + "/artifacts/patch.diff"
	if code, body := serviceControlRequest(t, api.Client(), "GET", artifactURL, "", nil); code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated artifact %d: %s", code, body)
	}
	code, body = serviceControlRequest(t, api.Client(), "GET", artifactURL, "control-token", nil)
	if code != http.StatusOK || !bytes.Contains(body, []byte("diff --git")) {
		t.Fatalf("artifact %d: %s", code, body)
	}
	unknownURL := api.URL + "/coder/v1/tasks/" + url.PathEscape(item.ID) + "/artifacts/workspace.json"
	if code, body := serviceControlRequest(t, api.Client(), "GET", unknownURL, "control-token", nil); code != http.StatusNotFound {
		t.Fatalf("workspace record exposed as artifact %d: %s", code, body)
	}
}

func openCrossDomainServiceStores(t *testing.T) (*t3.ServiceStore, *t3.ServiceStore) {
	t.Helper()
	root := coderTestRoot(t)
	domainA := filepath.Join(root, "domain-a")
	domainB := filepath.Join(root, "domain-b")
	for _, dir := range []string{domainA, domainB} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// Both service objects open the same SQLite database file, while their
	// placement identity directories are deliberately distinct. SQLite itself
	// remains single-host storage; this is the local test model for the queue
	// semantics that PostgreSQL/MySQL provide across real machines.
	sharedPath := filepath.Join(root, "shared-coder.db")
	remoteStore, err := t3.OpenServiceStoreWithPlacementIdentity(sharedPath, domainA)
	if err != nil {
		t.Fatal(err)
	}
	controlStore, err := t3.OpenServiceStoreWithPlacementIdentity(sharedPath, domainB)
	if err != nil {
		_ = remoteStore.Close()
		t.Fatal(err)
	}
	return remoteStore, controlStore
}

func TestServiceControlRemoteWorkspaceRevisionExecutesOnRemoteWorker(t *testing.T) {
	requests := make(chan []byte, 4)
	var requestCount atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		select {
		case requests <- append([]byte(nil), raw...):
		default:
		}
		if requestCount.Add(1) == 1 {
			writeChatCompletionFixture(w, map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{
				"index": 0, "id": "remote-write", "type": "function",
				"function": map[string]string{"name": "write_file", "arguments": `{"path":"remote.txt","content":"approved remotely"}`},
			}}}, "tool_calls")
			return
		}
		writeChatCompletionFixture(w, map[string]any{"role": "assistant", "content": "remote revision complete"}, "stop")
	}))
	defer provider.Close()
	t.Setenv("OPENAI_BASE_URL", provider.URL+"/v1")
	t.Setenv("OPENAI_API_KEY", "offline-fixture")
	t.Setenv("THREADS3_OPENAI_API", "chat")

	remoteStore, controlStore := openCrossDomainServiceStores(t)
	const taskID = "task-remotecontrol"
	canonicalThread := t3.ServiceThreadID(taskID)
	thread := canonicalThread + "-fork"
	remoteWorkdir := coderTestRoot(t)
	lock := func(context.Context) (func() error, error) {
		return func() error { return nil }, nil
	}
	remoteService, err := t3.NewService(t3.ServiceConfig{
		Store:                   remoteStore,
		Workers:                 1,
		Token:                   "remote-token",
		WorkerHeartbeatInterval: 10 * time.Millisecond,
	}, []t3.ServiceWorkspace{{
		Name: taskID,
		Config: t3.Config{
			Workdir: remoteWorkdir, ConfigDir: coderTestRoot(t), Model: "openai:fixture", ApprovalMode: "ask",
		},
		Lock: lock,
		Metadata: map[string]string{
			t3.ServiceWorkspaceMetadataThread:         canonicalThread,
			t3.ServiceWorkspaceMetadataActiveThread:   thread,
			t3.ServiceWorkspaceMetadataRepository:     "/remote/repo",
			t3.ServiceWorkspaceMetadataWorkspace:      remoteWorkdir,
			t3.ServiceWorkspaceMetadataSessionBackend: workspace.SessionBackendSharedSQL,
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer remoteService.Close()
	controlService, err := t3.NewService(t3.ServiceConfig{
		Store:                   controlStore,
		DisableWorkers:          true,
		Token:                   "control-token",
		WorkerHeartbeatInterval: 10 * time.Millisecond,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer controlService.Close()

	// The thread is an empty ready input boundary before the operator revises
	// it. Creating it through the shared store is important: queue admission
	// alone must not become the mechanism that fabricates a remote binding.
	handle, err := controlStore.Threads.Create(t.Context(), log.Header{ID: thread, Meta: map[string]string{
		"agent": taskID, "thread": thread, "workdir": remoteWorkdir,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := handle.Close(); err != nil {
		t.Fatal(err)
	}

	control := serviceControl{state: coderTestRoot(t), service: controlService}
	api := httptest.NewServer(control.handler("control-token", controlService.Handler()))
	defer api.Close()

	var tasks serviceTasksResponse
	deadline := time.Now().Add(4 * time.Second)
	for {
		code, body := serviceControlRequest(t, api.Client(), "GET", api.URL+"/coder/v1/tasks", "control-token", nil)
		if code != http.StatusOK {
			t.Fatalf("tasks %d: %s", code, body)
		}
		if err := json.Unmarshal(body, &tasks); err != nil {
			t.Fatal(err)
		}
		if len(tasks.Tasks) == 1 && tasks.Tasks[0].RemoteRegistered {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("remote task did not become visible/registered: %+v", tasks)
		}
		time.Sleep(10 * time.Millisecond)
	}
	remoteTask := tasks.Tasks[0]
	if !remoteTask.Remote || remoteTask.Registered || remoteTask.Thread != thread || remoteTask.RemotePlacement == "" || len(remoteTask.RemoteWorkers) == 0 {
		t.Fatalf("remote task projection %+v", remoteTask)
	}

	code, body := serviceControlRequest(t, api.Client(), "GET", api.URL+"/coder/v1/tasks/"+taskID, "control-token", nil)
	if code != http.StatusOK {
		t.Fatalf("remote detail %d: %s", code, body)
	}
	var detail serviceTaskDetailResponse
	if err := json.Unmarshal(body, &detail); err != nil {
		t.Fatal(err)
	}
	if !detail.Remote || detail.RemoteLimitation == "" || detail.Artifacts.Patch.Available || len(detail.RestoreHistory) != 0 {
		t.Fatalf("remote detail projection %+v", detail)
	}

	code, body = serviceControlRequest(t, api.Client(), "POST", api.URL+"/coder/v1/tasks/"+taskID+"/revise", "control-token", map[string]string{"prompt": "apply the reviewed fix"})
	if code != http.StatusAccepted {
		t.Fatalf("remote revise %d: %s", code, body)
	}
	select {
	case raw := <-requests:
		if !bytes.Contains(raw, []byte("apply the reviewed fix")) || !bytes.Contains(raw, []byte("untrusted task data")) {
			t.Fatalf("remote execution prompt did not preserve guarded revision wrapping: %s", raw)
		}
	case <-time.After(5 * time.Second):
		runsURL := api.URL + "/v1/threads/" + url.PathEscape(thread) + "/runs"
		code, body := serviceControlRequest(t, api.Client(), "GET", runsURL, "control-token", nil)
		t.Fatalf("remote worker did not execute the control-plane revision; runs %d: %s", code, body)
	}

	// Approval control is the important cross-machine property: the control
	// plane reads the pending durable decision and admits only the answer. The
	// remote worker owns the checkout and performs the approved write after the
	// placement-bound resume row reaches it.
	threadURL := api.URL + "/v1/threads/" + url.PathEscape(thread)
	var projection struct {
		Status  string `json:"status"`
		Pending []struct {
			Key string `json:"key"`
		} `json:"pending"`
	}
	deadline = time.Now().Add(4 * time.Second)
	for {
		code, body = serviceControlRequest(t, api.Client(), "GET", threadURL, "control-token", nil)
		if code != http.StatusOK {
			t.Fatalf("remote thread projection %d: %s", code, body)
		}
		if err := json.Unmarshal(body, &projection); err != nil {
			t.Fatal(err)
		}
		if projection.Status == "paused" && len(projection.Pending) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("remote approval did not become pending: %s", body)
		}
		time.Sleep(10 * time.Millisecond)
	}
	resume := map[string]any{
		"background": true,
		"answers": map[string]any{
			projection.Pending[0].Key: map[string]string{"type": "approve"},
		},
	}
	code, body = serviceControlRequest(t, api.Client(), "POST", threadURL+"/resume", "control-token", resume)
	if code != http.StatusAccepted {
		t.Fatalf("remote approval resume %d: %s", code, body)
	}
	var admitted struct {
		Run string `json:"run"`
	}
	if err := json.Unmarshal(body, &admitted); err != nil || admitted.Run == "" {
		t.Fatalf("remote approval admission %s (%v)", body, err)
	}
	select {
	case <-requests:
	case <-time.After(5 * time.Second):
		t.Fatal("remote worker did not continue after the control-plane approval")
	}
	waitServiceRunStatus(t, api.Client(), api.URL, "control-token", thread, admitted.Run, "done")
	written, err := os.ReadFile(filepath.Join(remoteWorkdir, "remote.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(written) != "approved remotely" {
		t.Fatalf("remote approved file content %q", written)
	}

	code, body = serviceControlRequest(t, api.Client(), "POST", api.URL+"/coder/v1/tasks/"+taskID+"/restore", "control-token", map[string]string{"checkpoint": "0123456789abcdef01234567"})
	if code != http.StatusConflict {
		t.Fatalf("remote restore %d: %s", code, body)
	}
	// SQLite cross-domain tests model the replication rows explicitly. Production
	// workers publish them automatically for PostgreSQL/MySQL service stores;
	// the console read path itself is backend-independent.
	artifactURL := api.URL + "/coder/v1/tasks/" + taskID + "/artifacts/patch.diff"
	code, body = serviceControlRequest(t, api.Client(), "GET", artifactURL, "control-token", nil)
	if code != http.StatusNotFound {
		t.Fatalf("unreplicated remote artifact %d: %s", code, body)
	}
	replicaPatch := []byte("diff --git a/remote.txt b/remote.txt\n+approved remotely\n")
	replicaPatchMeta := []byte(`{"generated_at":"2026-01-01T00:00:00Z","empty":false,"files":["remote.txt"],"base_commit":"base"}`)
	replicaEvidence := []byte(`{"version":1,"attempted_commands":["go test ./..."],"successful_commands":["go test ./..."],"false_claims":0}`)
	replicaErrors := []byte("artifact warning\n")
	if err := controlStore.ReplaceServiceArtifacts(t.Context(), taskID, []t3.ServiceArtifactSnapshot{
		{Name: "patch.diff", Data: replicaPatch, Present: true},
		{Name: "patch.json", Data: replicaPatchMeta, Present: true},
		{Name: "evidence.json", Data: replicaEvidence, Present: true},
		{Name: "artifact-errors.jsonl", Data: replicaErrors, Present: true},
	}); err != nil {
		t.Fatal(err)
	}
	code, body = serviceControlRequest(t, api.Client(), "GET", artifactURL, "control-token", nil)
	if code != http.StatusOK || !bytes.Equal(body, replicaPatch) {
		t.Fatalf("remote artifact %d: %s", code, body)
	}
	code, body = serviceControlRequest(t, api.Client(), "GET", api.URL+"/coder/v1/tasks/"+taskID, "control-token", nil)
	if code != http.StatusOK {
		t.Fatalf("remote detail with artifacts %d: %s", code, body)
	}
	var remoteDetail serviceTaskDetailResponse
	if err := json.Unmarshal(body, &remoteDetail); err != nil {
		t.Fatal(err)
	}
	if !remoteDetail.Artifacts.Patch.Available || remoteDetail.Artifacts.Patch.Files != 1 || !remoteDetail.Artifacts.Evidence.Available || remoteDetail.Artifacts.Evidence.SuccessfulCommands != 1 || remoteDetail.Artifacts.ArtifactErrors != 1 || len(remoteDetail.Artifacts.ArtifactErrorDetails) != 1 || !strings.Contains(remoteDetail.Artifacts.ArtifactErrorDetails[0], "artifact warning") {
		t.Fatalf("remote artifact summary mismatch: %+v", remoteDetail.Artifacts)
	}

	// Graceful worker shutdown removes the heartbeat row. The control plane
	// already imported this remote admission and synchronized the last worker
	// snapshot, so the console must keep read-only task/transcript access and
	// render the assignment as stale rather than making the task vanish.
	remoteService.Close()
	time.Sleep(50 * time.Millisecond)
	code, body = serviceControlRequest(t, api.Client(), "GET", api.URL+"/coder/v1/tasks", "control-token", nil)
	if code != http.StatusOK {
		t.Fatalf("remote tasks after worker shutdown %d: %s", code, body)
	}
	var shutdownTasks serviceTasksResponse
	if err := json.Unmarshal(body, &shutdownTasks); err != nil {
		t.Fatal(err)
	}
	if len(shutdownTasks.Tasks) != 1 || !shutdownTasks.Tasks[0].Remote || !shutdownTasks.Tasks[0].RemoteRegistered {
		t.Fatalf("remote task disappeared after worker shutdown: %+v", shutdownTasks.Tasks)
	}
	code, body = serviceControlRequest(t, api.Client(), "GET", api.URL+"/coder/v1/tasks/"+taskID, "control-token", nil)
	if code != http.StatusOK {
		t.Fatalf("remote detail after worker shutdown %d: %s", code, body)
	}
}

func TestServiceControlAssignmentLifecycleEndpoints(t *testing.T) {
	remoteStore, controlStore := openCrossDomainServiceStores(t)
	const taskID = "task-lifecycleapi"
	canonicalThread := t3.ServiceThreadID(taskID)
	remoteWorkdir := coderTestRoot(t)
	lock := func(context.Context) (func() error, error) {
		return func() error { return nil }, nil
	}
	remoteService, err := t3.NewService(t3.ServiceConfig{
		Store:                   remoteStore,
		Workers:                 1,
		Token:                   "remote-token",
		WorkerHeartbeatInterval: 10 * time.Millisecond,
	}, []t3.ServiceWorkspace{{
		Name: taskID,
		Config: t3.Config{
			Workdir: remoteWorkdir, ConfigDir: coderTestRoot(t), Model: "openai:fixture", ApprovalMode: "ask",
		},
		Lock: lock,
		Metadata: map[string]string{
			t3.ServiceWorkspaceMetadataThread:         canonicalThread,
			t3.ServiceWorkspaceMetadataRepository:     "/remote/repo",
			t3.ServiceWorkspaceMetadataWorkspace:      remoteWorkdir,
			t3.ServiceWorkspaceMetadataSessionBackend: workspace.SessionBackendSharedSQL,
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer remoteService.Close()
	controlService, err := t3.NewService(t3.ServiceConfig{
		Store:                   controlStore,
		DisableWorkers:          true,
		Token:                   "control-token",
		WorkerHeartbeatInterval: 10 * time.Millisecond,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer controlService.Close()
	control := serviceControl{state: coderTestRoot(t), service: controlService}
	api := httptest.NewServer(control.handler("control-token", controlService.Handler()))
	defer api.Close()

	var remoteTask serviceTaskSummary
	deadline := time.Now().Add(4 * time.Second)
	for {
		code, body := serviceControlRequest(t, api.Client(), "GET", api.URL+"/coder/v1/tasks", "control-token", nil)
		if code != http.StatusOK {
			t.Fatalf("tasks %d: %s", code, body)
		}
		var tasks serviceTasksResponse
		if err := json.Unmarshal(body, &tasks); err != nil {
			t.Fatal(err)
		}
		if len(tasks.Tasks) == 1 && tasks.Tasks[0].RemoteRegistered && tasks.Tasks[0].AssignmentState == t3.ServiceWorkerAssignmentActive {
			remoteTask = tasks.Tasks[0]
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("remote assignment did not become visible: %+v", tasks)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if remoteTask.AssignmentPlacement != remoteTask.RemotePlacement || remoteTask.AssignmentRevision != 1 {
		t.Fatalf("initial assignment projection %+v", remoteTask)
	}

	assignmentURL := api.URL + "/coder/v1/tasks/" + taskID + "/assignment"
	code, body := serviceControlRequest(t, api.Client(), "POST", assignmentURL+"/migrate", "control-token", map[string]string{"placement": "coder-exec-unscanned"})
	if code != http.StatusConflict {
		t.Fatalf("migration without target evidence %d: %s", code, body)
	}
	code, body = serviceControlRequest(t, api.Client(), "POST", assignmentURL+"/revoke", "control-token", nil)
	if code != http.StatusOK {
		t.Fatalf("revoke assignment %d: %s", code, body)
	}
	var mutation serviceAssignmentResponse
	if err := json.Unmarshal(body, &mutation); err != nil {
		t.Fatal(err)
	}
	if mutation.Assignment.State != t3.ServiceWorkerAssignmentRevoked || mutation.Notice == "" {
		t.Fatalf("revoke response %+v", mutation)
	}
	code, body = serviceControlRequest(t, api.Client(), "GET", api.URL+"/coder/v1/tasks/"+taskID, "control-token", nil)
	if code != http.StatusOK {
		t.Fatalf("revoked detail %d: %s", code, body)
	}
	var detail serviceTaskDetailResponse
	if err := json.Unmarshal(body, &detail); err != nil {
		t.Fatal(err)
	}
	if detail.AssignmentState != t3.ServiceWorkerAssignmentRevoked || detail.RemoteRegistered {
		t.Fatalf("revoked detail projection %+v", detail)
	}
	code, body = serviceControlRequest(t, api.Client(), "POST", api.URL+"/coder/v1/tasks/"+taskID+"/revise", "control-token", map[string]string{"prompt": "must not route"})
	if code != http.StatusConflict {
		t.Fatalf("revise after revoke %d: %s", code, body)
	}

	code, body = serviceControlRequest(t, api.Client(), "POST", assignmentURL+"/reinstate", "control-token", map[string]string{"placement": remoteTask.RemotePlacement})
	if code != http.StatusOK {
		t.Fatalf("reinstate assignment %d: %s", code, body)
	}
	if err := json.Unmarshal(body, &mutation); err != nil {
		t.Fatal(err)
	}
	if mutation.Assignment.State != t3.ServiceWorkerAssignmentActive || mutation.Assignment.Placement != remoteTask.RemotePlacement {
		t.Fatalf("reinstate response %+v", mutation)
	}
	deadline = time.Now().Add(4 * time.Second)
	for {
		code, body = serviceControlRequest(t, api.Client(), "GET", api.URL+"/coder/v1/tasks/"+taskID, "control-token", nil)
		if code != http.StatusOK {
			t.Fatalf("reinstated detail %d: %s", code, body)
		}
		if err := json.Unmarshal(body, &detail); err != nil {
			t.Fatal(err)
		}
		if detail.RemoteRegistered && detail.AssignmentState == t3.ServiceWorkerAssignmentActive {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("reinstated assignment was not re-imported: %+v", detail)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Retiring an offline task removes admission but not operational history.
	// The last synchronized remote snapshot must still provide the durable thread
	// used for transcript lookup and cancellation of work admitted before the
	// tombstone; sparse lifecycle metadata is only a fallback when no snapshot
	// was ever imported.
	code, body = serviceControlRequest(t, api.Client(), "POST", assignmentURL+"/revoke", "control-token", nil)
	if code != http.StatusOK {
		t.Fatalf("offline retire setup %d: %s", code, body)
	}
	remoteService.Close()
	time.Sleep(50 * time.Millisecond)
	code, body = serviceControlRequest(t, api.Client(), "GET", api.URL+"/coder/v1/tasks/"+taskID, "control-token", nil)
	if code != http.StatusOK {
		t.Fatalf("offline retired detail %d: %s", code, body)
	}
	if err := json.Unmarshal(body, &detail); err != nil {
		t.Fatal(err)
	}
	if !detail.Remote || detail.Thread != canonicalThread || detail.AssignmentState != t3.ServiceWorkerAssignmentRevoked {
		t.Fatalf("offline retired detail lost routing metadata %+v", detail)
	}
}

func TestServiceControlReviseRejectsRevokedLocalAssignment(t *testing.T) {
	state := coderTestRoot(t)
	store, err := t3.OpenServiceStore(t3.ServiceStorePath(state))
	if err != nil {
		t.Fatal(err)
	}
	service, err := t3.NewService(t3.ServiceConfig{Store: store, DisableWorkers: true, Token: "control-token"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	const taskID = "task-localretired"
	thread := t3.ServiceThreadID(taskID)
	repo := initWorkerPoolRepo(t)
	workdir := repo
	record := workspace.Workspace{
		ID:             taskID,
		Repository:     repo,
		Path:           workdir,
		Base:           gitTest(t, repo, "rev-parse", "HEAD"),
		InPlace:        true,
		Thread:         thread,
		SessionBackend: workspace.SessionBackendSharedSQL,
	}
	if err := os.MkdirAll(filepath.Join(state, "tasks", taskID), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := record.Save(state); err != nil {
		t.Fatal(err)
	}
	handle, err := store.Threads.Create(t.Context(), log.Header{ID: thread, Meta: map[string]string{
		"agent": taskID, "thread": thread, "workdir": workdir,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := handle.Close(); err != nil {
		t.Fatal(err)
	}
	lock := func(context.Context) (func() error, error) {
		return func() error { return nil }, nil
	}
	if err := service.RegisterWorkspace(t3.ServiceWorkspace{Name: taskID, Config: t3.Config{Workdir: workdir}, Lock: lock}); err != nil {
		t.Fatal(err)
	}
	control := serviceControl{state: state, service: service}
	api := httptest.NewServer(control.handler("control-token", service.Handler()))
	defer api.Close()
	if _, err := service.RevokeServiceWorkerAssignment(t.Context(), taskID); err != nil {
		t.Fatal(err)
	}
	code, body := serviceControlRequest(t, api.Client(), "POST", api.URL+"/coder/v1/tasks/"+taskID+"/revise", "control-token", map[string]string{"prompt": "must not queue"})
	if code != http.StatusConflict {
		t.Fatalf("revise after local retirement %d: %s", code, body)
	}
}

func TestServiceControlArtifactSurvivesControlPlaneRestartWithoutHeartbeat(t *testing.T) {
	state := coderTestRoot(t)
	store, err := t3.OpenServiceStore(t3.ServiceStorePath(state))
	if err != nil {
		t.Fatal(err)
	}
	const taskID = "task-offlineartifact"
	if _, err := t3.RevokeStoreWorkerAssignment(t.Context(), store, taskID); err != nil {
		t.Fatal(err)
	}
	replica := []byte("diff --git a/offline.txt b/offline.txt\n+offline\n")
	if err := store.ReplaceServiceArtifacts(t.Context(), taskID, []t3.ServiceArtifactSnapshot{{Name: "patch.diff", Data: replica, Present: true}}); err != nil {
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

	// A restarted control plane has no process-local heartbeat snapshot and the
	// worker may be offline. The durable assignment plus the verified SQL replica
	// are still enough for read-only artifact review.
	code, body := serviceControlRequest(t, api.Client(), "GET", api.URL+"/coder/v1/tasks/"+taskID+"/artifacts/patch.diff", "control-token", nil)
	if code != http.StatusOK || !bytes.Equal(body, replica) {
		t.Fatalf("offline replicated artifact %d: %s", code, body)
	}
}

func TestServiceControlMigrationUnlockAPI(t *testing.T) {
	state := coderTestRoot(t)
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

	ctx := t.Context()
	if _, err := store.StartServiceMigration(ctx, "task-unlock-api", "source", "target"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ActivateServiceMigration(ctx, "task-unlock-api"); err != nil {
		t.Fatal(err)
	}
	migration, err := store.ServiceMigration(ctx, "task-unlock-api")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := store.ClaimServiceMigration(ctx, "task-unlock-api", t3.ServiceMigrationExport, "source-worker", migration.Revision); err != nil || !ok {
		t.Fatalf("claim export %v %v", ok, err)
	}
	if _, err := store.CompleteServiceMigrationExport(ctx, "task-unlock-api", "source-worker", "package", "0123456789abcdef01234567"); err != nil {
		t.Fatal(err)
	}
	migration, err = store.ServiceMigration(ctx, "task-unlock-api")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := store.ClaimServiceMigration(ctx, "task-unlock-api", t3.ServiceMigrationExported, "target-worker", migration.Revision); err != nil || !ok {
		t.Fatalf("claim import %v %v", ok, err)
	}
	if _, err := store.RecordServiceMigrationImportSafety(ctx, "task-unlock-api", "target-worker", "fedcba9876543210fedcba98"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.FailServiceMigration(ctx, "task-unlock-api", "target-worker", errors.New("post-mutation import failure")); err != nil {
		t.Fatal(err)
	}

	code, body := serviceControlRequest(t, api.Client(), "POST", api.URL+"/coder/v1/tasks/task-unlock-api/migration/cancel", "control-token", nil)
	if code != http.StatusConflict {
		t.Fatalf("post-mutation cancel through API %d: %s", code, body)
	}
	code, body = serviceControlRequest(t, api.Client(), "POST", api.URL+"/coder/v1/tasks/task-unlock-api/migration/unlock", "control-token", nil)
	if code != http.StatusAccepted {
		t.Fatalf("unlock through API %d: %s", code, body)
	}
	var response struct {
		Migration t3.ServiceMigration `json:"migration"`
	}
	if err := json.Unmarshal(body, &response); err != nil {
		t.Fatal(err)
	}
	if response.Migration.State != t3.ServiceMigrationUnlock || response.Migration.TargetSafetyCheckpoint == "" {
		t.Fatalf("unlock API migration %+v", response.Migration)
	}
}

func TestServiceControlPlacementDecommissionAPI(t *testing.T) {
	state := coderTestRoot(t)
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

	placement := service.ExecutionPlacement()
	if code, body := serviceControlRequest(t, api.Client(), "POST", api.URL+"/coder/v1/placements/decommission", "control-token", map[string]string{"placement": placement}); code != http.StatusOK {
		t.Fatalf("decommission placement %d: %s", code, body)
	}
	code, body := serviceControlRequest(t, api.Client(), "GET", api.URL+"/coder/v1/placements/decommissioned", "control-token", nil)
	if code != http.StatusOK {
		t.Fatalf("list decommissioned placements %d: %s", code, body)
	}
	var listed struct {
		Placements []t3.ServicePlacementDecommission `json:"placements"`
	}
	if err := json.Unmarshal(body, &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed.Placements) != 1 || listed.Placements[0].Placement != placement {
		t.Fatalf("decommissioned placements %+v", listed.Placements)
	}
	if code, body := serviceControlRequest(t, api.Client(), "POST", api.URL+"/coder/v1/tasks/task-missing/migration/retry", "control-token", nil); code != http.StatusNotFound {
		t.Fatalf("missing migration retry %d: %s", code, body)
	}
}

func TestServiceOpeningTitle(t *testing.T) {
	for _, tc := range []struct {
		name   string
		prompt string
		want   string
	}{
		{name: "markdown heading", prompt: "## Initial goal\nDetails follow", want: "Initial goal"},
		{name: "blockquote bullet", prompt: "\n> - refactor the parser\nmore", want: "refactor the parser"},
		{name: "star bullet", prompt: "* persist the session title", want: "persist the session title"},
		{name: "plain first line", prompt: "fix the crash\nsecond line", want: "fix the crash"},
		{name: "empty", prompt: "\n#> - \n", want: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := serviceOpeningTitle(tc.prompt); got != tc.want {
				t.Fatalf("serviceOpeningTitle()=%q want %q", got, tc.want)
			}
		})
	}
	truncated := serviceOpeningTitle(strings.Repeat("界", 80))
	if got, want := len([]rune(truncated)), 72; got != want || !strings.HasSuffix(truncated, "…") {
		t.Fatalf("truncated title runes=%d suffix=%q", got, truncated)
	}
}

func TestServiceIntakeEmptyWorkspace(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "offline-fixture")
	state := coderTestRoot(t)
	store, err := t3.OpenServiceStore(t3.ServiceStorePath(state))
	if err != nil {
		t.Fatal(err)
	}
	service, err := t3.NewService(t3.ServiceConfig{Store: store, DisableWorkers: true, Token: "control-token"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	control := serviceControl{
		state:   state,
		service: service,
		launch: taskLaunchSettings{
			Model:        "openai:fixture",
			ApprovalMode: "auto",
		},
	}
	api := httptest.NewServer(control.handler("control-token", service.Handler()))
	defer api.Close()

	code, body := serviceControlRequest(t, api.Client(), "POST", api.URL+"/coder/v1/tasks/intake", "control-token", map[string]string{
		"prompt": "write a short project plan",
	})
	if code != http.StatusCreated {
		t.Fatalf("empty-workspace intake %d: %s", code, body)
	}
	var intake serviceIntakeResponse
	if err := json.Unmarshal(body, &intake); err != nil {
		t.Fatal(err)
	}
	if intake.TaskID == "" || intake.Thread == "" {
		t.Fatalf("empty-workspace intake response %+v", intake)
	}
	item, err := workspace.Open(t.Context(), state, intake.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	source, err := workspace.ProvisionSourceRepositoryPath(state, intake.TaskID)
	if err != nil {
		t.Fatal(err)
	}
	if item.Repository != source || item.Path == item.Repository || item.InPlace {
		t.Fatalf("empty workspace did not use worker-owned source plus detached worktree: %+v source=%q", item, source)
	}
	head, err := workspace.RepositoryHead(t.Context(), item.Path)
	if err != nil {
		t.Fatal(err)
	}
	if head != item.Base {
		t.Fatalf("empty workspace head %q base %q", head, item.Base)
	}
	if item.SessionBackend != workspace.SessionBackendSharedSQL || !item.EmptyWorkspace {
		t.Fatalf("empty workspace session/provenance markers %+v", item)
	}

	code, body = serviceControlRequest(t, api.Client(), "POST", api.URL+"/coder/v1/tasks/intake", "control-token", map[string]any{
		"prompt":   "write a short project plan",
		"in_place": true,
	})
	if code != http.StatusBadRequest {
		t.Fatalf("in-place empty-workspace intake %d: %s", code, body)
	}

	// Empty workspaces are for direct general-purpose prompts. GitHub issue
	// execution still needs the corresponding project checkout/clone source;
	// otherwise coder would silently detach the issue from the repository it
	// describes and make publication evidence meaningless.
	code, body = serviceControlRequest(t, api.Client(), "POST", api.URL+"/coder/v1/tasks/intake", "control-token", map[string]string{
		"issue_url": "https://github.com/threads3/coder/issues/42",
	})
	if code != http.StatusBadRequest {
		t.Fatalf("issue empty-workspace intake %d: %s", code, body)
	}
}

func TestServiceTaskSummaryOmitsZeroArchivedAt(t *testing.T) {
	summary := summarizeServiceTask(workspace.Workspace{ID: "task-test"}, true)
	encoded, err := json.Marshal(summary)
	if err != nil {
		t.Fatalf("marshal summary: %v", err)
	}
	if strings.Contains(string(encoded), "archived_at") {
		t.Fatalf("zero ArchivedAt must not serialize — it reads as truthy in JavaScript and files every session under the archived group: %s", encoded)
	}
	archived := summarizeServiceTask(workspace.Workspace{ID: "task-test", ArchivedAt: time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)}, true)
	encodedArchived, err := json.Marshal(archived)
	if err != nil {
		t.Fatalf("marshal archived summary: %v", err)
	}
	if !strings.Contains(string(encodedArchived), "archived_at") {
		t.Fatal("a genuinely archived session must carry archived_at so the console can group it")
	}
}

// Send the same preview and background resume requests as the console. In
// the stale case bypass the client-side refresh to exercise the worker gate.
func checkWriteApproval(t *testing.T, api *httptest.Server, repo, scenario string) {
	t.Helper()
	const token = "control-token"
	intake := intakeWriteSampleApproval(t, api.Client(), api.URL, token, repo)
	thread, key := waitWriteSampleApproval(t, api.Client(), api.URL, token, intake)
	endpoint := api.URL + "/coder/v1/tasks/" + url.PathEscape(intake.TaskID) + "/write-preview"
	args := map[string]string{"path": "sample.txt", "content": "approved by console"}
	if scenario == "edit_if" {
		args["content"] = "edited with review"
	}
	req := map[string]any{"thread_id": intake.Thread, "tool": "write_file", "args": args}
	if code, _ := serviceControlRequest(t, api.Client(), "POST", endpoint, "", req); code != http.StatusUnauthorized {
		t.Fatalf("unauthorized preview got %d", code)
	}
	req["thread_id"] = "stale"
	if code, _ := serviceControlRequest(t, api.Client(), "POST", endpoint, token, req); code != http.StatusConflict {
		t.Fatalf("wrong thread got %d", code)
	}
	req["thread_id"] = intake.Thread
	code, raw := serviceControlRequest(t, api.Client(), "POST", endpoint, token, req)
	var preview t3.WriteReview
	if code != http.StatusOK || json.Unmarshal(raw, &preview) != nil || preview.Original != "fixture" || preview.Proposed != args["content"] || preview.Condition.Path != args["path"] {
		t.Fatalf("bad preview %d %s", code, raw)
	}
	file := filepath.Join(intake.Workspace, args["path"])
	want := args["content"]
	decision := map[string]any{"type": "approve_if", "condition": preview.Condition}
	switch scenario {
	case "edit_if":
		decision["type"] = "edit_if"
		decision["args"] = args
	case "stale review":
		want = "changed after review"
		if err := os.WriteFile(file, []byte(want), 0600); err != nil {
			t.Fatal(err)
		}
	}
	code, raw = serviceControlRequest(t, api.Client(), "POST", thread+"/resume", token, map[string]any{
		"background": true, "answers": map[string]any{key: decision},
	})
	var admitted struct {
		Run string `json:"run"`
	}
	if code != http.StatusAccepted || json.Unmarshal(raw, &admitted) != nil || admitted.Run == "" {
		t.Fatalf("resume admission %d %s", code, raw)
	}
	waitServiceRun(t, api.Client(), api.URL, token, intake.Thread, admitted.Run)
	actual, err := os.ReadFile(file)
	if err != nil || string(actual) != want {
		t.Fatalf("workspace got %q %v, want %q", actual, err, want)
	}
	if scenario == "stale review" {
		code, raw = serviceControlRequest(t, api.Client(), "GET", thread+"/entries?from=0&limit=80", token, nil)
		if code != http.StatusOK || !bytes.Contains(raw, []byte("No write was made")) {
			t.Fatalf("missing worker conflict in thread %d %s", code, raw)
		}
	}
}
func TestSavedPermissionsRequireBrowserAndIsolatedLocalIntake(t *testing.T) {
	c := serviceControl{}
	if !c.browserPresets() {
		t.Fatal("isolated defaults unavailable")
	}
	for _, other := range []serviceControl{
		{controlOnly: true}, {launch: taskLaunchSettings{SandboxReadRoots: []string{"/extra"}}},
		{launch: taskLaunchSettings{SandboxNetwork: true}}, {launch: taskLaunchSettings{Policy: json.RawMessage(`{}`)}},
	} {
		if other.browserPresets() {
			t.Fatal("changed task scope inherited a saved default")
		}
	}
	rec := httptest.NewRecorder()
	c.acceptIntake(rec, httptest.NewRequest("POST", "/coder/v1/tasks/intake", nil), serviceIntakeRequest{Prompt: "hello", ApprovalMode: "auto", BrowserPreset: "missing"})
	if rec.Code != 409 || !strings.Contains(rec.Body.String(), "preset_changed") {
		t.Fatal("accepted a saved permission outside its browser")
	}
}
