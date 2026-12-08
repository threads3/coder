package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/workspace"
)

func TestHeadlessCLI(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	bin := filepath.Join(t.TempDir(), "coder")
	cmd := exec.CommandContext(ctx, "go", "build", "-o", bin, ".")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build coder: %v\n%s", err, out)
	}
	for _, test := range []struct {
		name, mode, tool, input, status string
		exit, requests                  int
		inPlace                         bool
		events                          []string
	}{
		{"read", "plan", "read_file", `{"path":"sample.txt"}`, "completed", 0, 2, false, []string{"run.started", "tool.call", "tool.result", "message", "run.finished"}},
		{"approval", "ask", "write_file", `{"path":"sample.txt","content":"edited"}`, "needs_approval", 10, 1, true, []string{"run.started", "tool.call", "approval.needed", "run.finished"}},
		{"max-tokens", "plan", "", "", "failed", 1, 1, false, []string{"run.started", "message", "run.finished"}},
		{"git-status", "auto", "git_status", `{}`, "completed", 0, 2, false, []string{"run.started", "tool.call", "tool.result", "message", "run.finished"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.tool == "git_status" {
				if runtime.GOOS != "linux" {
					t.Skip("the regression concerns bubblewrap's Linux /tmp mount")
				}
				if out, err := exec.Command("bwrap", "--ro-bind", "/", "/", "--dev", "/dev", "--proc", "/proc", "--unshare-net", "--", "true").CombinedOutput(); err != nil {
					t.Skipf("bubblewrap unavailable: %v: %s", err, out)
				}
			}
			repo, state := t.TempDir(), t.TempDir()
			t.Setenv("CODER_HOME", state)
			gitTest(t, repo, "init", "-q")
			write := func(text string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(repo, "sample.txt"), []byte(text), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			write("committed fixture")
			gitTest(t, repo, "add", "sample.txt")
			gitTest(t, repo, "-c", "user.name=Coder Test", "-c", "user.email=coder@test.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")
			base := gitTest(t, repo, "rev-parse", "HEAD")
			write("dirty checkout")

			server, requests := fixture(t, test.tool, test.input)
			t.Setenv("OPENAI_BASE_URL", server.URL+"/v1")
			t.Setenv("OPENAI_API_KEY", "offline-fixture")
			t.Setenv("THREADS3_OPENAI_API", "chat")
			args := []string{"-p", "Work with sample.txt", "--model", "openai:coder-fixture", "--approve-mode", test.mode, "--output", "jsonl"}
			if test.inPlace {
				args = append(args, "--in-place")
			}
			cmd := exec.CommandContext(ctx, bin, args...)
			cmd.Dir = repo
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			out, err := cmd.Output()
			exit := 0
			if err != nil {
				var e *exec.ExitError
				if !errors.As(err, &e) {
					t.Fatalf("run coder: %v", err)
				}
				exit = e.ExitCode()
			}
			if exit != test.exit || requests.Load() != int32(test.requests) {
				t.Fatalf("exit = %d, requests = %d; want %d, %d\nstdout: %s\nstderr: %s", exit, requests.Load(), test.exit, test.requests, out, &stderr)
			}
			var events []wireEvent
			var types []string
			for _, line := range bytes.Split(bytes.TrimSpace(out), []byte("\n")) {
				var ev wireEvent
				if err := json.Unmarshal(line, &ev); err != nil {
					t.Fatalf("bad JSONL line %q: %v", line, err)
				}
				events = append(events, ev)
				types = append(types, ev.Type)
			}
			if !reflect.DeepEqual(types, test.events) {
				t.Fatalf("event types = %v, want %v; stdout: %s", types, test.events, out)
			}
			start := events[0]
			for _, ev := range events {
				if ev.Version != 1 || ev.TaskID == "" || ev.TaskID != start.TaskID || ev.ThreadID == "" || ev.ThreadID != start.ThreadID {
					t.Fatalf("invalid event envelope: %+v", ev)
				}
			}
			if start.BaseCommit != base || string(events[len(events)-1].Status) != test.status {
				t.Fatalf("base/status mismatch: %s", out)
			}
			if test.tool == "" {
				var finish struct{ Reason string }
				lines := bytes.Split(bytes.TrimSpace(out), []byte("\n"))
				if err := json.Unmarshal(lines[len(lines)-1], &finish); err != nil || finish.Reason != "max_tokens" {
					t.Fatalf("missing max_tokens reason: %s (%v)", out, err)
				}
				return
			}
			if events[1].ToolName != test.tool || events[1].ToolCallID != "fixture-call" ||
				events[2].ToolCallID != events[1].ToolCallID {
				t.Fatalf("tool evidence mismatch: %s", out)
			}
			if test.exit == 10 {
				if events[2].ApprovalKey == "" || events[2].ToolName != test.tool {
					t.Fatalf("missing approval details: %s", out)
				}
			} else if events[2].IsError == nil || *events[2].IsError || events[3].Text != "Checked the fixture." {
				t.Fatalf("missing successful result or message: %s", out)
			}
			data, err := os.ReadFile(filepath.Join(state, "tasks", start.TaskID, "workspace.json"))
			if err != nil {
				t.Fatal(err)
			}
			var record workspace.Workspace
			if err := json.Unmarshal(data, &record); err != nil {
				t.Fatal(err)
			}
			if record.Base != base || record.Path != start.Workspace || record.InPlace != test.inPlace {
				t.Fatalf("workspace record mismatch: %s", data)
			}
			if test.inPlace {
				canonical, err := filepath.EvalSymlinks(repo)
				if err != nil || start.Workspace != canonical {
					t.Fatalf("in-place workspace = %s, want %s (%v)", start.Workspace, canonical, err)
				}
			} else if start.Workspace == repo || gitTest(t, start.Workspace, "rev-parse", "HEAD") != base {
				t.Fatalf("invalid task worktree: %s", start.Workspace)
			}
			if got, err := os.ReadFile(filepath.Join(repo, "sample.txt")); err != nil || string(got) != "dirty checkout" {
				t.Fatalf("source checkout changed: %q (%v)", got, err)
			}
		})
	}
}

func gitTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestTaskLifecycle(t *testing.T) {
	repo, state := t.TempDir(), t.TempDir()
	t.Setenv("CODER_HOME", state)
	gitTest(t, repo, "init", "-q")
	write := func(dir, name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(repo, "sample.txt", "original")
	gitTest(t, repo, "add", "sample.txt")
	gitTest(t, repo, "-c", "user.name=Coder Test", "-c", "user.email=coder@test.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")
	w, err := workspace.Prepare(t.Context(), repo, state, false)
	if err != nil {
		t.Fatal(err)
	}
	w.Thread = w.ID
	w.Checkpoint, err = t3.CreateCheckpoint(t.Context(), w.Path)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Save(state); err != nil {
		t.Fatal(err)
	}
	command := func(want int, args ...string) []byte {
		t.Helper()
		var out, stderr bytes.Buffer
		if code := run(t.Context(), append([]string{"task"}, args...), &out, &stderr); code != want {
			t.Fatalf("task %v: exit=%d, want %d; %s", args, code, want, stderr.String())
		}
		return out.Bytes()
	}
	var tasks []workspace.Workspace
	if err := json.Unmarshal(command(0, "list"), &tasks); err != nil || len(tasks) != 1 || tasks[0] != w {
		t.Fatalf("list = %+v, %v; want %+v", tasks, err, w)
	}
	var opened workspace.Workspace
	if err := json.Unmarshal(command(0, "open", w.ID), &opened); err != nil || opened != w {
		t.Fatalf("open = %+v, %v; want %+v", opened, err, w)
	}
	command(1, "open", "../tasks/"+w.ID)
	unlock, err := workspace.Lock(t.Context(), state, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	command(1, "cleanup", w.ID)
	if err := unlock(); err != nil {
		t.Fatal(err)
	}
	write(repo, "sample.txt", "user work")
	write(w.Path, "sample.txt", "staged")
	gitTest(t, w.Path, "add", "sample.txt")
	write(w.Path, "sample.txt", "unstaged")
	write(w.Path, "extra.txt", "untracked")
	command(1, "cleanup", w.ID)
	command(0, "restore", w.ID)
	if got := gitTest(t, w.Path, "status", "--porcelain"); got != "" {
		t.Fatalf("restore left changes: %s", got)
	}
	command(0, "cleanup", w.ID)
	command(1, "open", w.ID)
	if out := bytes.TrimSpace(command(0, "list")); string(out) != "[]" {
		t.Fatalf("list after cleanup: %s", out)
	}
	if got, err := os.ReadFile(filepath.Join(repo, "sample.txt")); err != nil || string(got) != "user work" {
		t.Fatalf("source checkout changed: %q (%v)", got, err)
	}
}

func fixture(t *testing.T, tool, args string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
		}
		n := requests.Add(1)
		if r.URL.Path != "/v1/chat/completions" || json.NewDecoder(r.Body).Decode(&req) != nil {
			t.Error("invalid mock request")
			http.Error(w, "invalid mock request", http.StatusBadRequest)
			return
		}
		delta := map[string]any{"role": "assistant"}
		finish := "tool_calls"
		if n == 1 && tool == "" {
			delta["content"], finish = "Partial answer", "length"
		} else if n == 1 {
			delta["tool_calls"] = []any{map[string]any{
				"index": 0, "id": "fixture-call", "type": "function",
				"function": map[string]string{"name": tool, "arguments": args},
			}}
		} else {
			want := map[string]string{"read_file": "committed fixture", "git_status": "HEAD (no branch)"}[tool]
			var read bool
			for _, msg := range req.Messages {
				read = read || msg.Role == "tool" && bytes.Contains(msg.Content, []byte(want))
			}
			if want == "" || n != 2 || !read {
				t.Errorf("unexpected follow-up request %d for %s (expected tool result seen: %t)", n, tool, read)
				http.Error(w, "unexpected mock request", http.StatusBadRequest)
				return
			}
			delta["content"], finish = "Checked the fixture.", "stop"
		}
		w.Header().Set("Content-Type", "text/event-stream")
		chunk := func(delta map[string]any, finish any) {
			data, err := json.Marshal(map[string]any{
				"id": "fixture", "model": "coder-fixture",
				"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
			})
			if err != nil {
				t.Errorf("marshal SSE: %v", err)
				return
			}
			fmt.Fprintf(w, "data: %s\n\n", data)
		}
		chunk(delta, nil)
		chunk(map[string]any{}, finish)
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(server.Close)
	return server, &requests
}
