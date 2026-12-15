package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	codergithub "github.com/threads3/coder/internal/github"
)

func writeChatCompletionFixture(w http.ResponseWriter, delta map[string]any, finish string) {
	w.Header().Set("Content-Type", "text/event-stream")
	chunk := func(delta map[string]any, finish any) {
		data, _ := json.Marshal(map[string]any{
			"id": "fixture", "model": "coder-fixture",
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
		})
		fmt.Fprintf(w, "data: %s\n\n", data)
	}
	chunk(delta, nil)
	chunk(map[string]any{}, finish)
	fmt.Fprint(w, "data: [DONE]\n\n")
}

func revisionModelFixture(t *testing.T) (*httptest.Server, *atomic.Int32, *[][]byte) {
	t.Helper()
	var requests atomic.Int32
	var bodies [][]byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		var raw bytes.Buffer
		_, _ = raw.ReadFrom(r.Body)
		bodies = append(bodies, append([]byte(nil), raw.Bytes()...))
		n := requests.Add(1)
		delta := map[string]any{"role": "assistant"}
		finish := "stop"
		switch n {
		case 1:
			delta["tool_calls"] = []any{map[string]any{
				"index": 0, "id": "initial-write", "type": "function",
				"function": map[string]string{"name": "write_file", "arguments": `{"path":"sample.txt","content":"initial fixed"}`},
			}}
			finish = "tool_calls"
		case 2:
			delta["content"] = "Initial fix complete."
		case 3:
			delta["tool_calls"] = []any{map[string]any{
				"index": 0, "id": "revision-write", "type": "function",
				"function": map[string]string{"name": "write_file", "arguments": `{"path":"sample.txt","content":"revised fix"}`},
			}}
			finish = "tool_calls"
		case 4:
			delta["content"] = "Revision complete."
		default:
			t.Errorf("unexpected model request %d", n)
			http.Error(w, "unexpected request", http.StatusBadRequest)
			return
		}
		writeChatCompletionFixture(w, delta, finish)
	}))
	t.Cleanup(server.Close)
	return server, &requests, &bodies
}

func startReviseFixtureTask(t *testing.T, ctx context.Context, repo string, args ...string) (string, string, bytes.Buffer) {
	t.Helper()
	gitTest(t, repo, "init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "sample.txt"), []byte("broken\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "add", "sample.txt")
	gitTest(t, repo, "-c", "user.name=Coder Test", "-c", "user.email=coder@test.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")
	t.Chdir(repo)
	var stdout, stderr bytes.Buffer
	code := run(ctx, args, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("initial run exit=%d\nstdout:%s\nstderr:%s", code, &stdout, &stderr)
	}
	line := bytes.Split(bytes.TrimSpace(stdout.Bytes()), []byte("\n"))[0]
	var started wireEvent
	if err := json.Unmarshal(line, &started); err != nil {
		t.Fatal(err)
	}
	if started.TaskID == "" || started.Workspace == "" {
		t.Fatalf("missing task fixture identifiers: %s", line)
	}
	return started.TaskID, started.Workspace, stderr
}

func TestTaskReviseContinuesInputReadyThread(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	repo, state := coderTestRoot(t), coderTestRoot(t)
	t.Setenv("CODER_HOME", state)
	server, requests, bodies := revisionModelFixture(t)
	t.Setenv("OPENAI_BASE_URL", server.URL+"/v1")
	t.Setenv("OPENAI_API_KEY", "offline-fixture")
	t.Setenv("THREADS3_OPENAI_API", "chat")

	oldFetch := fetchGitHubIssue
	defer func() { fetchGitHubIssue = oldFetch }()
	fetchGitHubIssue = func(context.Context, string) (codergithub.Issue, error) {
		return codergithub.Issue{
			Reference: codergithub.Reference{Owner: "threads3", Repo: "coder", Number: 42},
			Title:     "Fix sample",
			Body:      "Replace broken with fixed.",
			HTMLURL:   "https://github.com/threads3/coder/issues/42",
		}, nil
	}
	id, worktree, _ := startReviseFixtureTask(t, ctx, repo,
		"--issue", "https://github.com/threads3/coder/issues/42", "--model", "openai:coder-fixture", "--approve-mode", "auto", "--output", "jsonl")
	var stdout, stderr bytes.Buffer
	code := run(ctx, []string{"task", "revise", id, "--prompt", "Please revise the fix using the selected review feedback.", "--output", "jsonl"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("revise exit=%d\nstdout:%s\nstderr:%s", code, &stdout, &stderr)
	}
	if requests.Load() != 4 {
		t.Fatalf("model requests = %d, want 4", requests.Load())
	}
	if len(*bodies) < 3 || !bytes.Contains((*bodies)[2], []byte("Operator revision instruction")) || !bytes.Contains((*bodies)[2], []byte("Please revise the fix using the selected review feedback.")) {
		t.Fatalf("revision prompt missing operator wrapper or instruction: %s", (*bodies)[2])
	}
	if got, err := os.ReadFile(filepath.Join(worktree, "sample.txt")); err != nil || string(got) != "revised fix" {
		t.Fatalf("revised workspace content = %q, err=%v", got, err)
	}
	lines := bytes.Split(bytes.TrimSpace(stdout.Bytes()), []byte("\n"))
	var started, finished wireEvent
	if err := json.Unmarshal(lines[0], &started); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(lines[len(lines)-1], &finished); err != nil {
		t.Fatal(err)
	}
	if started.TaskID != id || !started.Resumed || finished.Status != "completed" || finished.PatchFile == "" || finished.EvidenceFile == "" {
		t.Fatalf("invalid revision events:\n%s", &stdout)
	}
	patch, err := os.ReadFile(finished.PatchFile)
	if err != nil || !bytes.Contains(patch, []byte("revised fix")) {
		t.Fatalf("revision patch artifact does not contain revised content: %q err=%v", patch, err)
	}
}

func TestTaskReviseRejectsPendingApprovalBoundary(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	repo, state := coderTestRoot(t), coderTestRoot(t)
	t.Setenv("CODER_HOME", state)
	server, requests := fixture(t, "write_file", `{"path":"sample.txt","content":"edited"}`)
	t.Setenv("OPENAI_BASE_URL", server.URL+"/v1")
	t.Setenv("OPENAI_API_KEY", "offline-fixture")
	t.Setenv("THREADS3_OPENAI_API", "chat")
	t.Chdir(repo)
	gitTest(t, repo, "init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "sample.txt"), []byte("broken\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "add", "sample.txt")
	gitTest(t, repo, "-c", "user.name=Coder Test", "-c", "user.email=coder@test.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")

	var initialOut, initialErr bytes.Buffer
	code := run(ctx, []string{"-p", "Fix sample.txt", "--model", "openai:coder-fixture", "--approve-mode", "ask", "--output", "jsonl"}, &initialOut, &initialErr)
	if code != 10 {
		t.Fatalf("initial approval run exit=%d\nstdout:%s\nstderr:%s", code, &initialOut, &initialErr)
	}
	var started wireEvent
	if err := json.Unmarshal(bytes.Split(bytes.TrimSpace(initialOut.Bytes()), []byte("\n"))[0], &started); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	code = run(ctx, []string{"task", "revise", started.TaskID, "--prompt", "Continue despite the pending approval."}, &stdout, &stderr)
	if code == 0 || !strings.Contains(stderr.String(), "input boundary") {
		t.Fatalf("revise pending approval exit=%d stderr=%q", code, &stderr)
	}
	if requests.Load() != 1 {
		t.Fatalf("revision called the model despite a pending approval: requests=%d", requests.Load())
	}
}

func TestTaskReviseRejectsOptionSwallowedAsPrompt(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	t.Setenv("CODER_HOME", coderTestRoot(t))
	var stdout, stderr bytes.Buffer
	code := run(ctx, []string{"task", "revise", "task-missing", "--prompt", "--output=jsonl"}, &stdout, &stderr)
	if code == 0 || !strings.Contains(stderr.String(), "--prompt requires revision text") {
		t.Fatalf("missing prompt exit=%d stderr=%q", code, &stderr)
	}
}

func TestGeneralWorkspacePromptWrappers(t *testing.T) {
	revision := revisionPrompt("organize these notes")
	if !strings.Contains(revision, "existing workspace task") || strings.Contains(revision, "coding task") {
		t.Fatalf("revision wrapper does not use general workspace positioning: %s", revision)
	}
	steering := steeringPrompt("use Chinese in the final answer")
	if !strings.Contains(steering, "work in progress") || strings.Contains(steering, "coding work") {
		t.Fatalf("steering wrapper does not use general workspace positioning: %s", steering)
	}
}
