package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

	codergithub "github.com/threads3/coder/internal/github"
	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/workspace"
)

func TestHeadlessCLI(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	bin := filepath.Join(coderTestRoot(t), "coder")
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
		{"resume-approve", "ask", "write_file", `{"path":"sample.txt","content":"edited"}`, "needs_approval", 10, 1, false, []string{"run.started", "tool.call", "approval.needed", "run.finished"}},
		{"resume-reject", "ask", "write_file", `{"path":"sample.txt","content":"edited"}`, "needs_approval", 10, 1, false, []string{"run.started", "tool.call", "approval.needed", "run.finished"}},
		{"resume-delegated", "ask", "task", `{"description":"Edit sample.txt","subagent_type":"general-purpose"}`, "needs_approval", 10, 2, false, []string{"run.started", "tool.call", "tool.call", "approval.needed", "run.finished"}},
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
			repo, state := coderTestRoot(t), coderTestRoot(t)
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
			outcome := events[len(events)-2]
			if test.exit == 0 {
				outcome = events[2]
			}
			if events[1].ToolName != test.tool || events[1].ToolCallID != "fixture-call" ||
				outcome.ToolCallID != events[1].ToolCallID {
				t.Fatalf("tool evidence mismatch: %s", out)
			}
			if test.exit == 10 {
				if outcome.ApprovalKey == "" || outcome.ToolName != test.tool {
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
			if test.name == "read" {
				assertGolden(t, "initial", out, start, "")
			}
			if decision, ok := strings.CutPrefix(test.name, "resume-"); ok {
				key := outcome.ApprovalKey
				if test.tool != "task" {
					assertGolden(t, "pending", out, start, key)
				}
				resume := func(want int, answers string) []byte {
					t.Helper()
					cmd := exec.CommandContext(ctx, bin, "resume", "--task", start.TaskID, "--output", "jsonl", "--answers", answers)
					cmd.Dir = state
					var diag bytes.Buffer
					cmd.Stderr = &diag
					output, err := cmd.Output()
					var e *exec.ExitError
					if want == 0 && err != nil || want != 0 && (!errors.As(err, &e) || e.ExitCode() != want) {
						t.Fatalf("resume: want exit %d, got %v\n%s\n%s", want, err, output, &diag)
					}
					return output
				}
				resume(1, `{"wrong-key":{"type":"approve"}}`)
				resume(10, "")
				if requests.Load() != int32(test.requests) {
					t.Fatal("inspection or invalid answer called model")
				}
				answer := fmt.Sprintf(`{%q:{"type":%q}}`, key, decision)
				totalRequests := test.requests + 1
				if test.tool == "task" {
					if len(outcome.Nested) != 1 {
						t.Fatalf("expected exactly one delegated approval: %s", out)
					}
					for child, approval := range outcome.Nested {
						if approval.Tool != "write_file" {
							t.Fatalf("expected delegated write approval: %s", out)
						}
						answer = fmt.Sprintf(`{%q:{%q:{"type":"approve"}}}`, key, child)
					}
					decision = "approve"
					totalRequests++
				}
				assertGolden(t, test.name, resume(0, answer), start, key)
				assertGolden(t, "resume-blocked", resume(11, answer), start, key)
				wantFile := "committed fixture"
				if decision == "approve" {
					wantFile = "edited"
				}
				if got, err := os.ReadFile(filepath.Join(start.Workspace, "sample.txt")); err != nil || string(got) != wantFile || requests.Load() != int32(totalRequests) {
					t.Fatalf("after resume: file=%q err=%v requests=%d", got, err, requests.Load())
				}
			}
		})
	}
}

func TestHeadlessGitHubIssueRunWritesPatchArtifact(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	repo, state := coderTestRoot(t), coderTestRoot(t)
	t.Setenv("CODER_HOME", state)
	gitTest(t, repo, "init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "sample.txt"), []byte("broken\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "add", "sample.txt")
	gitTest(t, repo, "-c", "user.name=Coder Test", "-c", "user.email=coder@test.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")

	server, _ := fixture(t, "write_file", `{"path":"sample.txt","content":"fixed"}`)
	t.Setenv("OPENAI_BASE_URL", server.URL+"/v1")
	t.Setenv("OPENAI_API_KEY", "offline-fixture")
	t.Setenv("THREADS3_OPENAI_API", "chat")
	oldFetch := fetchGitHubIssue
	defer func() { fetchGitHubIssue = oldFetch }()
	var fetchedURL string
	fetchGitHubIssue = func(context.Context, string) (codergithub.Issue, error) {
		fetchedURL = "called"
		return codergithub.Issue{
			Reference: codergithub.Reference{Owner: "threads3", Repo: "coder", Number: 42},
			Title:     "Fix sample",
			Body:      "Replace broken with fixed.",
			HTMLURL:   "https://github.com/threads3/coder/issues/42",
		}, nil
	}
	t.Chdir(repo)
	var stdout, stderr bytes.Buffer
	code := run(ctx, []string{
		"--issue", "https://github.com/threads3/coder/issues/42",
		"--model", "openai:coder-fixture", "--approve-mode", "auto", "--output", "jsonl",
	}, &stdout, &stderr)
	if code != 0 || fetchedURL == "" {
		t.Fatalf("issue run exit=%d fetched=%q\nstdout:%s\nstderr:%s", code, fetchedURL, &stdout, &stderr)
	}
	lines := bytes.Split(bytes.TrimSpace(stdout.Bytes()), []byte("\n"))
	var finish wireEvent
	if err := json.Unmarshal(lines[len(lines)-1], &finish); err != nil {
		t.Fatal(err)
	}
	if finish.PatchFile == "" {
		t.Fatalf("run.finished missing patch_file: %s", lines[len(lines)-1])
	}
	patch, err := os.ReadFile(finish.PatchFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(patch), "fixed") || !strings.Contains(string(patch), "diff --git a/sample.txt b/sample.txt") {
		t.Fatalf("patch artifact missing edit:\n%s", patch)
	}
	metadata, err := os.ReadFile(filepath.Join(filepath.Dir(finish.PatchFile), "patch.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(metadata, []byte(`"files"`)) || !bytes.Contains(metadata, []byte(`"sample.txt"`)) {
		t.Fatalf("patch metadata missing file list: %s", metadata)
	}
	var record workspace.Workspace
	raw, err := os.ReadFile(filepath.Join(state, "tasks", finish.TaskID, "workspace.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &record); err != nil {
		t.Fatal(err)
	}
	if record.IssueRepository != "threads3/coder" || record.IssueNumber != 42 || record.IssueTitle != "Fix sample" {
		t.Fatalf("issue metadata not persisted: %s", raw)
	}
	if finish.EvidenceFile == "" {
		t.Fatalf("run.finished missing evidence_file: %s", lines[len(lines)-1])
	}
	evidenceRaw, err := os.ReadFile(finish.EvidenceFile)
	if err != nil {
		t.Fatal(err)
	}
	var evidence issueEvidenceArtifact
	if err := json.Unmarshal(evidenceRaw, &evidence); err != nil {
		t.Fatal(err)
	}
	if evidence.Version != 1 || evidence.FalseClaims != 0 {
		t.Fatalf("unexpected issue evidence artifact: %s", evidenceRaw)
	}
	stdout.Reset()
	stderr.Reset()
	if code := run(ctx, []string{"task", "evidence", finish.TaskID}, &stdout, &stderr); code != 0 || !bytes.Equal(bytes.TrimSpace(stdout.Bytes()), bytes.TrimSpace(evidenceRaw)) {
		t.Fatalf("task evidence exit=%d stdout=%q stderr=%q", code, &stdout, &stderr)
	}
}

func TestIssueFlagValidation(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run(t.Context(), []string{"-p", "x", "--issue", "https://github.com/o/r/issues/1"}, &stdout, &stderr); code != 1 ||
		!strings.Contains(stderr.String(), "either -p or --issue") {
		t.Fatalf("conflicting input exit=%d stderr=%s", code, &stderr)
	}

	stdout.Reset()
	stderr.Reset()
	t.Setenv("OPENAI_API_KEY", "offline-fixture")
	if code := run(t.Context(), []string{"--issue", "https://github.com/o/r/pull/1", "--model", "openai:fixture"}, &stdout, &stderr); code != 1 ||
		!strings.Contains(stderr.String(), "issues/<number>") {
		t.Fatalf("invalid issue URL exit=%d stderr=%s", code, &stderr)
	}
}

func TestWireEventIncludesTurnCheckpoint(t *testing.T) {
	encoded, err := json.Marshal(wireEvent{
		Event:        t3.Event{Type: "run.finished"},
		Status:       t3.Blocked,
		Reason:       "turn_limit",
		TurnLimitKey: "agent/turn-limit/0/50",
		MaxTurns:     50,
	})
	if err != nil {
		t.Fatal(err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded["turn_limit_key"] != "agent/turn-limit/0/50" || decoded["max_turns"] != float64(50) {
		t.Fatalf("turn checkpoint missing from wire event: %s", encoded)
	}
}

func assertGolden(t *testing.T, name string, output []byte, start wireEvent, key string) {
	t.Helper()
	golden, err := os.ReadFile(filepath.Join("testdata", name+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	path, err := json.Marshal(start.Workspace)
	if err != nil {
		t.Fatal(err)
	}
	pairs := []string{string(path), `"/fixture/worktree"`, start.TaskID, "task-fixture", start.BaseCommit, "fixture-base"}
	if key != "" {
		pairs = append(pairs, key, "fixture-approval")
	}
	got := strings.NewReplacer(pairs...).Replace(string(output))
	if strings.TrimSpace(got) != strings.TrimSpace(string(golden)) {
		t.Fatalf("%s JSONL mismatch:\ngot:\n%s\nwant:\n%s", name, got, golden)
	}
	decoder := json.NewDecoder(bytes.NewReader(golden))
	var first, last string
	for {
		var ev struct {
			Version int    `json:"version"`
			Type    string `json:"type"`
			Task    string `json:"task_id"`
			Thread  string `json:"thread_id"`
		}
		err := decoder.Decode(&ev)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil || ev.Version != 1 || ev.Task != "task-fixture" || ev.Thread != "local/operator/task-fixture" || ev.Type == "" {
			t.Fatalf("consumer: invalid event %+v (%v)", ev, err)
		}
		if first == "" {
			first = ev.Type
		}
		last = ev.Type
	}
	if first != "run.started" || last != "run.finished" {
		t.Fatalf("consumer: invalid boundaries %q, %q", first, last)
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
	repo, state := coderTestRoot(t), coderTestRoot(t)
	t.Setenv("CODER_HOME", state)
	gitTest(t, repo, "init", "-q")
	write := func(dir, name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(repo, "sample.txt", "original")
	write(repo, ".gitignore", "original-ignore.txt\n")
	gitTest(t, repo, "add", "sample.txt", ".gitignore")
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
	if err := json.Unmarshal(command(0, "list"), &tasks); err != nil || len(tasks) != 1 || !reflect.DeepEqual(tasks[0], w) {
		t.Fatalf("list = %+v, %v; want %+v", tasks, err, w)
	}
	var opened workspace.Workspace
	if err := json.Unmarshal(command(0, "open", w.ID), &opened); err != nil || !reflect.DeepEqual(opened, w) {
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
	write(w.Path, ".gitignore", "protected.txt\n")
	write(w.Path, "protected.txt", "ignored before restore")
	gitTest(t, w.Path, "check-ignore", "--", "protected.txt")
	command(1, "cleanup", w.ID)
	gitTest(t, w.Path, "update-index", "--split-index")
	indexPath := gitTest(t, w.Path, "rev-parse", "--path-format=absolute", "--git-path", "index")
	indexBefore, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	patch := string(command(0, "patch", w.ID))
	for _, want := range []string{"diff --git a/sample.txt b/sample.txt", "unstaged", "diff --git a/extra.txt b/extra.txt", "protected.txt\n"} {
		if !strings.Contains(patch, want) {
			t.Fatalf("task patch missing %q:\n%s", want, patch)
		}
	}
	if strings.Contains(patch, "diff --git a/protected.txt b/protected.txt") {
		t.Fatalf("ignored file entered task patch:\n%s", patch)
	}
	indexAfter, err := os.ReadFile(indexPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(indexBefore, indexAfter) {
		t.Fatal("task patch mutated the real Git index")
	}
	if _, err := os.Stat(filepath.Join(state, "tasks", w.ID, "patch.diff")); err != nil {
		t.Fatalf("canonical patch artifact missing: %v", err)
	}
	command(0, "restore", w.ID)
	history, err := workspace.ReadRestoreAudit(state, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(history) != 1 || history[0].Checkpoint != w.Checkpoint || history[0].SafetyCheckpoint == "" || history[0].Status != "restored" {
		t.Fatalf("restore audit %+v", history)
	}
	protected := filepath.Join(w.Path, "protected.txt")
	if got, err := os.ReadFile(protected); err != nil || string(got) != "ignored before restore" {
		t.Fatalf("restore lost newly ignored file: %q (%v)", got, err)
	}
	if err := os.Remove(protected); err != nil {
		t.Fatal(err)
	}
	if got := gitTest(t, w.Path, "status", "--porcelain"); got != "" {
		t.Fatalf("restore left changes: %s", got)
	}
	// The patch artifact already existed before rollback. Restore must refresh
	// even this non-issue task artifact; otherwise the review surface would
	// continue to show edits that were just undone.
	patchMetaRaw, err := os.ReadFile(filepath.Join(state, "tasks", w.ID, "patch.json"))
	if err != nil {
		t.Fatal(err)
	}
	var patchMeta struct {
		Empty bool     `json:"empty"`
		Files []string `json:"files"`
	}
	if err := json.Unmarshal(patchMetaRaw, &patchMeta); err != nil || patchMeta.Empty || !reflect.DeepEqual(patchMeta.Files, []string{"protected.txt"}) {
		t.Fatalf("restored patch metadata=%s err=%v", patchMetaRaw, err)
	}
	// The audit entry is actionable rather than informational: naming the
	// pre-restore safety checkpoint explicitly restores the worktree state that
	// the first rollback discarded. Recovery must also work when the audit file
	// itself was lost after a crash; the checkpoint ref is the durable backup and
	// the audit is only its discovery view.
	safetyCheckpoint := history[0].SafetyCheckpoint
	auditPath := filepath.Join(state, "tasks", w.ID, "restore-history.jsonl")
	if err := os.Remove(auditPath); err != nil {
		t.Fatal(err)
	}
	command(1, "restore", w.ID, "not-a-checkpoint")
	command(0, "restore", w.ID, safetyCheckpoint)
	if got, err := os.ReadFile(filepath.Join(w.Path, "sample.txt")); err != nil || string(got) != "unstaged" {
		t.Fatalf("safety checkpoint restored sample.txt %q err=%v", got, err)
	}
	if got, err := os.ReadFile(filepath.Join(w.Path, "extra.txt")); err != nil || string(got) != "untracked" {
		t.Fatalf("safety checkpoint restored extra.txt %q err=%v", got, err)
	}
	history, err = workspace.ReadRestoreAudit(state, w.ID)
	if err != nil || len(history) != 1 || history[0].Checkpoint != safetyCheckpoint || history[0].Status != "restored" {
		t.Fatalf("restore audit after safety recovery %+v err=%v", history, err)
	}
	// Return to the task's original clean checkpoint before exercising cleanup;
	// this also proves the audited checkpoint graph remains usable after a
	// recovery chain rather than only after the first rollback.
	command(0, "restore", w.ID)

	// Stable task scratch is host-owned cache state rather than worktree
	// content. Create it through the same adapter path the runner uses, then
	// require successful workspace cleanup to remove the whole cache leaf;
	// otherwise every finished task would leak package-manager state under the
	// shared threads3 config directory.
	taskCfg, err := taskConfig(state, w)
	if err != nil {
		t.Fatal(err)
	}
	if taskCfg.StableScratchKey != w.ID {
		t.Fatalf("stable scratch key %q, want task id %q", taskCfg.StableScratchKey, w.ID)
	}
	stableDir, err := t3.StableScratchDir(taskCfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(stableDir, "dependency-cache"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stableDir, "dependency-cache", "proof"), []byte("cached"), 0o600); err != nil {
		t.Fatal(err)
	}
	command(0, "cleanup", w.ID)
	if _, err := os.Stat(stableDir); !os.IsNotExist(err) {
		t.Fatalf("stable task scratch survived cleanup: %v", err)
	}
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
		} else if tool == "task" && n == 2 {
			delta["tool_calls"] = []any{map[string]any{
				"index": 0, "id": "child-write", "type": "function",
				"function": map[string]string{"name": "write_file", "arguments": `{"path":"sample.txt","content":"edited"}`},
			}}
		} else if tool == "task" && (n == 3 || n == 4) {
			reply := "Child edited the file."
			if n == 4 {
				reply = "Parent finished."
			}
			delta["content"], finish = reply, "stop"
		} else {
			want := map[string]string{"read_file": "committed fixture", "git_status": "HEAD (no branch)"}[tool]
			var read bool
			for _, msg := range req.Messages {
				read = read || msg.Role == "tool" && bytes.Contains(msg.Content, []byte(want))
			}
			if (want == "" && tool != "write_file") || n != 2 || !read {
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
