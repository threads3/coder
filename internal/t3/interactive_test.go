package t3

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
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/threads3/coder/internal/workspace"
	"github.com/threads3/threads3/log"
)

var ansiStylePattern = regexp.MustCompile("\x1b\\[[0-9;]*m")

// compactInteractiveView removes terminal styling and fixed-width row padding,
// then joins physical rows without inserting whitespace. The soft-wrapping
// viewport may split a logical approval line in the middle of a word, so
// strings.Fields would incorrectly invent spaces that were never in the tool
// arguments. Tests use this only for content assertions, never for layout
// assertions where physical wrapping itself is significant.
func compactInteractiveView(view string) string {
	plain := ansiStylePattern.ReplaceAllString(view, "")
	lines := strings.Split(plain, "\n")
	for i := range lines {
		lines[i] = strings.TrimRight(lines[i], " ")
	}
	return strings.Join(lines, "")
}

type modelRequest struct {
	Model    string `json:"model"`
	Messages []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"messages"`
	// The OpenAI chat wire format nests each tool declaration under "function".
	// Tests decode only the name because capability assertions must answer the
	// product-level question "what could this agent call?" without depending on
	// incidental schema formatting.
	Tools []struct {
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	} `json:"tools"`
}

// requestSystemText concatenates the system prompt fragments visible in one
// OpenAI fixture request. The adapter and framework may split system content
// into more than one message; tests care about the composed product contract,
// not that wire-level partitioning.
func requestSystemText(req modelRequest) string {
	var all strings.Builder
	for _, message := range req.Messages {
		if message.Role != "system" {
			continue
		}
		var text string
		if err := json.Unmarshal(message.Content, &text); err == nil {
			all.WriteString(text)
		}
	}
	return all.String()
}

// requestToolText concatenates tool-result text in one fixture request. Some
// providers encode tool results as structured content rather than a plain JSON
// string, so unparsable content is retained in raw form instead of being
// silently dropped from a capability/evidence assertion.
func requestToolText(req modelRequest) string {
	var all strings.Builder
	for _, message := range req.Messages {
		if message.Role != "tool" {
			continue
		}
		var text string
		if err := json.Unmarshal(message.Content, &text); err == nil {
			all.WriteString(text)
		} else {
			all.Write(message.Content)
		}
		all.WriteByte('\n')
	}
	return all.String()
}

// requestToolNames flattens the OpenAI tool declarations into a set. Tests use
// it to prove capability boundaries rather than to pin incidental declaration
// order or JSON-schema formatting.
func requestToolNames(req modelRequest) map[string]bool {
	names := map[string]bool{}
	for _, decl := range req.Tools {
		names[decl.Function.Name] = true
	}
	return names
}

func interactiveFixture(t *testing.T, handle func(http.ResponseWriter, *http.Request, modelRequest)) *session {
	t.Helper()
	return interactiveFixtureMode(t, "ask", handle)
}

func interactiveFixtureMode(t *testing.T, mode string, handle func(http.ResponseWriter, *http.Request, modelRequest)) *session {
	t.Helper()
	return interactiveFixtureAt(t, t.TempDir(), mode, handle)
}

func interactiveFixtureAt(t *testing.T, workdir, mode string, handle func(http.ResponseWriter, *http.Request, modelRequest)) *session {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req modelRequest
		if r.URL.Path != "/v1/chat/completions" || json.NewDecoder(r.Body).Decode(&req) != nil {
			t.Error("invalid fixture request")
			http.Error(w, "invalid fixture request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		handle(w, r, req)
	}))
	t.Cleanup(server.Close)
	t.Setenv("OPENAI_BASE_URL", server.URL+"/v1")
	t.Setenv("OPENAI_API_KEY", "fixture")
	s, err := Open(Config{Workdir: workdir, ConfigDir: t.TempDir(), Model: "openai:initial", ApprovalMode: mode})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s.(*session)
}

func sseChunk(w http.ResponseWriter, delta map[string]any, finish any) {
	data, _ := json.Marshal(map[string]any{
		"id":      "fixture",
		"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}},
	})
	fmt.Fprintf(w, "data: %s\n\n", data)
}

func sseReply(w http.ResponseWriter, delta map[string]any, finish string) {
	delta["role"] = "assistant"
	sseChunk(w, delta, nil)
	sseChunk(w, map[string]any{}, finish)
	fmt.Fprint(w, "data: [DONE]\n\n")
}

func sseTool(w http.ResponseWriter, id, name, args string) {
	sseReply(w, map[string]any{"tool_calls": []any{map[string]any{
		"index": 0, "id": id, "type": "function",
		"function": map[string]string{"name": name, "arguments": args},
	}}}, "tool_calls")
}

func submitInteractive(m tea.Model, text string) (tea.Model, tea.Cmd) {
	for _, r := range text {
		m, _ = m.Update(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
	return m.Update(tea.KeyPressMsg{Code: tea.KeyEnter})
}

func drainInteractive(t *testing.T, m tea.Model, cmd tea.Cmd) tea.Model {
	t.Helper()
	for range 100 {
		if cmd == nil {
			return m
		}
		m, cmd = m.Update(cmd())
	}
	t.Fatal("interactive turn did not finish")
	return nil
}

func testInteractiveModel(t *testing.T, s *session, thread string) tea.Model {
	t.Helper()
	m, err := s.interactiveModel(t.Context(), thread)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestInteractiveThreadUsesServiceAgentName(t *testing.T) {
	fixture := interactiveFixture(t, func(w http.ResponseWriter, _ *http.Request, _ modelRequest) {
		sseReply(w, map[string]any{"content": "unused"}, "stop")
	})
	fixture.cfg.AgentName = "task-terminal"
	thread := ServiceThreadID("task-terminal")
	_ = testInteractiveModel(t, fixture, thread)
	info, err := fixture.a.Env.Store.Stat(t.Context(), thread)
	if err != nil {
		t.Fatal(err)
	}
	if info.Header.Meta["agent"] != "task-terminal" {
		t.Fatalf("interactive thread agent metadata = %q", info.Header.Meta["agent"])
	}
}

func TestInteractiveForkPersistsTaskThread(t *testing.T) {
	var requests atomic.Int32
	fixture := interactiveFixture(t, func(w http.ResponseWriter, _ *http.Request, _ modelRequest) {
		if requests.Add(1) == 1 {
			sseReply(w, map[string]any{"content": "Ready to fork."}, "stop")
		} else {
			sseTool(w, "fork-write", "write_file", `{"path":"changed.txt","content":"changed"}`)
		}
	})
	repo, state := t.TempDir(), t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	git("init", "-q")
	git("-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "fixture")
	task, err := workspace.Prepare(t.Context(), repo, state, false)
	if err != nil {
		t.Fatal(err)
	}
	task.Thread = task.ID
	task.Checkpoint, err = CreateCheckpoint(t.Context(), task.Path)
	if err != nil {
		t.Fatal(err)
	}
	if err := task.Save(state); err != nil {
		t.Fatal(err)
	}
	cfg := fixture.cfg
	cfg.Workdir = task.Path
	cfg.OnThreadChange = func(id string) error {
		task.Thread = id
		return task.Save(state)
	}
	s, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	m, cmd := submitInteractive(testInteractiveModel(t, s.(*session), task.ID), "Start")
	m = drainInteractive(t, m, cmd)
	m, _ = submitInteractive(m, "/fork my-fork")
	m, cmd = submitInteractive(m, "Write on the fork")
	drainInteractive(t, m, cmd)

	saved, err := workspace.Open(t.Context(), state, task.ID)
	if err != nil || saved.Thread != "my-fork" {
		t.Fatalf("reopened thread = %q; err=%v", saved.Thread, err)
	}
	reopened, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	got, err := reopened.Resume(t.Context(), saved.Thread, "", func(Event) error { return nil })
	if err != nil || got.Status != NeedsApproval {
		t.Fatalf("fork resume inspection = %+v; err=%v", got, err)
	}
	if _, err := RestoreCheckpoint(t.Context(), cfg, saved.Thread, saved.Checkpoint); err == nil ||
		!strings.Contains(err.Error(), "waiting for an answer") {
		t.Fatalf("restore did not reject the fork's pending approval: %v", err)
	}
}

func TestInteractiveServiceForkUsesServiceNamespace(t *testing.T) {
	var requests atomic.Int32
	fixture := interactiveFixture(t, func(w http.ResponseWriter, _ *http.Request, _ modelRequest) {
		if requests.Add(1) == 1 {
			sseReply(w, map[string]any{"content": "Ready to fork."}, "stop")
		} else {
			sseReply(w, map[string]any{"content": "Fork continued."}, "stop")
		}
	})
	repo, state := t.TempDir(), t.TempDir()
	gitTest := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	gitTest("init", "-q")
	gitTest("-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "fixture")
	task, err := workspace.Prepare(t.Context(), repo, state, false)
	if err != nil {
		t.Fatal(err)
	}
	task.Thread = ServiceThreadID(task.ID)
	if err := task.Save(state); err != nil {
		t.Fatal(err)
	}
	cfg := fixture.cfg
	cfg.Workdir = task.Path
	cfg.AgentName = task.ID
	cfg.SessionStorePath = ServiceStorePath(state)
	cfg.OnThreadChange = func(id string) error {
		task.Thread = id
		return task.Save(state)
	}
	s, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	m, cmd := submitInteractive(testInteractiveModel(t, s.(*session), task.Thread), "Start")
	m = drainInteractive(t, m, cmd)
	m, _ = submitInteractive(m, "/fork my-fork")
	m, cmd = submitInteractive(m, "Continue on the fork")
	drainInteractive(t, m, cmd)

	want := ServiceThreadID(task.ID) + "/fork/my-fork"
	saved, err := workspace.Open(t.Context(), state, task.ID)
	if err != nil || saved.Thread != want {
		t.Fatalf("service fork thread = %q, want %q; err=%v", saved.Thread, want, err)
	}
}

func TestInteractiveModelSetter(t *testing.T) {
	s := interactiveFixtureMode(t, "auto", func(w http.ResponseWriter, _ *http.Request, req modelRequest) {
		switch req.Model {
		case "initial":
			sseReply(w, map[string]any{"content": "Initial response."}, "stop")
		case "replacement":
			var previous, written bool
			for _, msg := range req.Messages {
				previous = previous || msg.Role == "assistant" && bytes.Contains(msg.Content, []byte("Initial response."))
				written = written || msg.Role == "tool"
			}
			if written {
				sseReply(w, map[string]any{"content": "Replacement done."}, "stop")
			} else {
				if !previous {
					t.Error("switching model lost conversation history")
				}
				sseTool(w, "write-1", "write_file", `{"path":"changed.txt","content":"changed"}`)
			}
		default:
			t.Errorf("unexpected model %q", req.Model)
			http.Error(w, "unexpected model", http.StatusBadRequest)
		}
	})
	m, cmd := submitInteractive(testInteractiveModel(t, s, "fixture"), "Start the conversation")
	m = drainInteractive(t, m, cmd)
	m, _ = submitInteractive(m, "/help")
	help := m.View().Content
	if !strings.Contains(help, "/model [spec]") || !strings.Contains(help, "/approve-mode [plan|ask|auto|yolo]") || !strings.Contains(help, "shift/alt+enter") {
		t.Errorf("incorrect slash command help: %q", help)
	}
	if strings.Contains(help, "extension commands:") {
		t.Errorf("framework help rendered instead of coder help override: %q", help)
	}
	m, _ = submitInteractive(m, "/model does-not-exist:invalid")
	m, _ = submitInteractive(m, "/model openai:replacement")
	m, _ = submitInteractive(m, "/approve-mode")
	m, _ = submitInteractive(m, "/model")
	m, cmd = submitInteractive(m, "Write the file")
	m = drainInteractive(t, m, cmd)
	view := m.View().Content
	for _, want := range []string{"approval mode: auto", "model: openai:replacement", "Replacement done."} {
		if !strings.Contains(view, want) {
			t.Errorf("missing %q in view: %q", want, view)
		}
	}
	if got, err := os.ReadFile(filepath.Join(s.a.Env.Workdir, "changed.txt")); err != nil || string(got) != "changed" {
		t.Errorf("replacement turn did not write the file: %q (%v)", got, err)
	}
}

func TestInteractiveHelpLeavesConversationTextIntact(t *testing.T) {
	const original = "/cost /approve-mode [plan|ask|auto|yolo] /undo"
	var requests atomic.Int32
	s := interactiveFixture(t, func(w http.ResponseWriter, _ *http.Request, _ modelRequest) {
		if requests.Add(1) == 1 {
			sseReply(w, map[string]any{"content": "Reply: " + original}, "stop")
			return
		}
		args, _ := json.Marshal(map[string]string{"path": "sample.txt", "content": original})
		sseTool(w, "write-1", "write_file", string(args))
	})
	m, cmd := submitInteractive(testInteractiveModel(t, s, "fixture"), "Prompt: "+original)
	m = drainInteractive(t, m, cmd)
	m, cmd = submitInteractive(m, "Preview a write")
	m = drainInteractive(t, m, cmd)
	m, _ = submitInteractive(m, "/help")
	view := compactInteractiveView(m.View().Content)
	for _, want := range []string{
		"Prompt: " + original,
		"Reply: " + original,
		"+ " + original,
		"approval required: write_file policy requires approval for write_file {\"content\":\"" + original,
		"/model [spec] /compact /cost /approve-mode [plan|ask|auto|yolo] /undo /tree /fork [id]",
	} {
		if !strings.Contains(view, want) {
			t.Errorf("missing %q in view: %q", want, view)
		}
	}
}

func TestInteractiveCancellation(t *testing.T) {
	ctrlC := tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl}
	for _, test := range []struct {
		name string
		key  tea.KeyPressMsg
	}{
		{"interrupt and quit", ctrlC},
		{"cancel then quit", tea.KeyPressMsg{Code: tea.KeyEscape}},
	} {
		t.Run(test.name, func(t *testing.T) {
			requestCancelled := make(chan struct{})
			s := interactiveFixture(t, func(w http.ResponseWriter, r *http.Request, _ modelRequest) {
				sseChunk(w, map[string]any{"role": "assistant", "content": "Still streaming"}, nil)
				w.(http.Flusher).Flush()
				select {
				case <-r.Context().Done():
					close(requestCancelled)
				case <-t.Context().Done():
				}
			})
			m, cmd := submitInteractive(testInteractiveModel(t, s, "fixture"), "Start a slow turn")
			for i := 0; i < 20 && cmd != nil && !strings.Contains(m.View().Content, "Still streaming"); i++ {
				m, cmd = m.Update(cmd())
			}
			if cmd == nil || !strings.Contains(m.View().Content, "Still streaming") {
				t.Fatalf("turn never started streaming: %q", m.View().Content)
			}
			m, afterCancel := m.Update(test.key)
			select {
			case <-requestCancelled:
			case <-time.After(5 * time.Second):
				t.Fatal("stream request was not cancelled")
			}
			if view := m.View().Content; !strings.Contains(view, " cancelled ") || strings.Contains(view, " running ") {
				t.Errorf("status after cancellation: %q", view)
			}
			if afterCancel != nil {
				if _, quit := afterCancel().(tea.QuitMsg); quit {
					t.Errorf("quit before the cancelled turn's stream finished")
				}
			}
			var quit bool
			for i := 0; i < 20 && cmd != nil; i++ {
				msg := cmd()
				if _, quit = msg.(tea.QuitMsg); quit {
					break
				}
				m, cmd = m.Update(msg)
			}
			if test.key.Code == tea.KeyEscape {
				if quit || cmd != nil {
					t.Fatal("Escape did not leave the drained terminal open")
				}
				m, cmd = m.Update(ctrlC)
				if _, ok := cmd().(tea.QuitMsg); !ok {
					t.Fatal("Ctrl-C after Escape did not quit")
				}
			} else if !quit {
				t.Fatal("Ctrl-C did not quit after cancellation drained")
			}
			if err := interactiveError(m, nil); !errors.Is(err, context.Canceled) {
				t.Errorf("exit error = %v, want context.Canceled (exit 130)", err)
			}
		})
	}
	t.Run("idle quit", func(t *testing.T) {
		s := interactiveFixture(t, func(http.ResponseWriter, *http.Request, modelRequest) {
			t.Error("idle quit made a model request")
		})
		m, cmd := testInteractiveModel(t, s, "fixture").Update(ctrlC)
		if _, ok := cmd().(tea.QuitMsg); !ok {
			t.Fatal("idle Ctrl-C did not quit")
		}
		if err := interactiveError(m, nil); err != nil {
			t.Errorf("idle quit returned %v", err)
		}
	})
}

func TestInteractiveApprovalModeDoesNotChangeReplay(t *testing.T) {
	for _, test := range []struct {
		name, startingMode, attemptedMode string
		reject                            bool
	}{
		{"rejected write stays rejected", "ask", "auto", true},
		{"completed write does not ask again", "auto", "ask", false},
	} {
		t.Run(test.name, func(t *testing.T) {
			var requests atomic.Int32
			s := interactiveFixtureMode(t, test.startingMode, func(w http.ResponseWriter, _ *http.Request, _ modelRequest) {
				switch requests.Add(1) {
				case 1:
					sseTool(w, "write-1", "write_file", `{"path":"changed.txt","content":"changed"}`)
				case 2:
					sseReply(w, map[string]any{"content": "First turn ended."}, "stop")
				case 3:
					sseReply(w, map[string]any{"content": "New text only."}, "stop")
				case 4:
					sseTool(w, "write-2", "write_file", `{"path":"new.txt","content":"new"}`)
				case 5:
					sseReply(w, map[string]any{"content": "New write finished."}, "stop")
				default:
					t.Error("unexpected model request")
					http.Error(w, "unexpected request", http.StatusBadRequest)
				}
			})
			var savedMode string
			s.cfg.OnApprovalModeChange = func(mode string) error {
				savedMode = mode
				return nil
			}
			m, cmd := submitInteractive(testInteractiveModel(t, s, "fixture"), "Write the file")
			m = drainInteractive(t, m, cmd)
			if test.reject {
				if !strings.Contains(m.View().Content, "approval required: write_file") {
					t.Fatalf("first turn did not ask for approval: %q", m.View().Content)
				}
				m, cmd = m.Update(tea.KeyPressMsg{Code: 'n', Text: "n"})
				m = drainInteractive(t, m, cmd)
			}
			path := filepath.Join(s.a.Env.Workdir, "changed.txt")
			checkFile := func(phase string) {
				t.Helper()
				got, err := os.ReadFile(path)
				if test.reject && !errors.Is(err, os.ErrNotExist) {
					t.Errorf("%s: rejected write was not absent: %q (%v)", phase, got, err)
				} else if !test.reject && (err != nil || string(got) != "changed") {
					t.Errorf("%s: approved write did not exist: %q (%v)", phase, got, err)
				}
			}
			checkFile("first turn")
			m, _ = submitInteractive(m, "/approve-mode "+test.attemptedMode)
			m, _ = submitInteractive(m, "/approve-mode")
			if view := m.View().Content; savedMode != test.attemptedMode || !strings.Contains(view, "approval mode: "+test.attemptedMode) {
				t.Fatalf("expected switched approval mode, persisted=%q: %q", savedMode, view)
			}
			m, cmd = submitInteractive(m, "Reply with text only")
			m = drainInteractive(t, m, cmd)
			checkFile("after attempted switch and replay")
			view := m.View().Content
			wantApprovals := 0
			if test.reject {
				wantApprovals = 1
			}
			if !strings.Contains(view, "New text only.") || strings.Count(view, "approval required:") != wantApprovals {
				t.Errorf("text-only turn did not finish without another approval: %q", view)
			}
			m, cmd = submitInteractive(m, "Do a new write")
			m = drainInteractive(t, m, cmd)
			path = filepath.Join(s.a.Env.Workdir, "new.txt")
			data, err := os.ReadFile(path)
			if test.attemptedMode == "auto" {
				if err != nil || string(data) != "new" || !strings.Contains(m.View().Content, "New write finished.") {
					t.Fatalf("new write did not run under auto: %q (%v); %s", data, err, m.View().Content)
				}
			} else if !errors.Is(err, os.ErrNotExist) || !strings.Contains(m.View().Content, "approval required: write_file") {
				t.Fatalf("new write did not pause under ask: %q (%v); %s", data, err, m.View().Content)
			}
		})
	}
}

func TestInteractiveApprovalModeRefusesLegacySession(t *testing.T) {
	s := interactiveFixture(t, func(w http.ResponseWriter, _ *http.Request, _ modelRequest) {
		t.Error("switching mode should not call the model")
		http.Error(w, "unexpected model request", http.StatusBadRequest)
	})
	h, err := s.a.Env.Store.Create(t.Context(), log.Header{ID: "legacy"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.Append(t.Context(), log.Step.MustNew(log.StepData{Key: "input#1", Result: json.RawMessage(`1`)}))
	if err := errors.Join(err, h.Close()); err != nil {
		t.Fatal(err)
	}
	s.cfg.OnApprovalModeChange = func(string) error {
		t.Fatal("legacy mode change reached the host")
		return nil
	}
	m, _ := submitInteractive(testInteractiveModel(t, s, "legacy"), "/approve-mode auto")
	m, _ = submitInteractive(m, "/approve-mode")
	if view := m.View().Content; !strings.Contains(view, "sessions created before policy decisions were journaled") ||
		!strings.Contains(view, "approval mode: ask") {
		t.Fatalf("legacy approval mode was not preserved: %s", view)
	}
}

func TestInteractiveApprovalModeBeforeFirstPrompt(t *testing.T) {
	var requests atomic.Int32
	s := interactiveFixture(t, func(w http.ResponseWriter, _ *http.Request, _ modelRequest) {
		if requests.Add(1) == 1 {
			sseTool(w, "write-1", "write_file", `{"path":"sample.txt","content":"edited"}`)
			return
		}
		sseReply(w, map[string]any{"content": "Write turn ended."}, "stop")
	})
	const thread = "task-fixture"
	var savedMode string
	s.cfg.OnApprovalModeChange = func(mode string) error {
		savedMode = mode
		return nil
	}
	m, _ := submitInteractive(testInteractiveModel(t, s, thread), "/approve-mode auto")
	view := m.View().Content
	m, cmd := submitInteractive(m, "Write the file")
	m = drainInteractive(t, m, cmd)
	data, err := os.ReadFile(filepath.Join(s.cfg.Workdir, "sample.txt"))
	if savedMode != "auto" || !strings.Contains(view, "approval mode: auto") ||
		!strings.Contains(m.View().Content, "Write turn ended.") || string(data) != "edited" || err != nil {
		t.Fatalf("first write did not run under auto: saved=%q file=%q (%v); command view: %s", savedMode, data, err, view)
	}
	if _, err := s.a.Entries(t.Context(), thread); err != nil {
		t.Fatalf("first turn did not use the assigned task thread: %v", err)
	}
}
