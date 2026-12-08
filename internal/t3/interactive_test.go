package t3

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/threads3/threads3/x/code/tui"
)

type modelRequest struct {
	Model    string `json:"model"`
	Messages []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"messages"`
}

func interactiveFixture(t *testing.T, handle func(http.ResponseWriter, *http.Request, modelRequest)) *session {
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
	s, err := Open(Config{Workdir: t.TempDir(), ConfigDir: t.TempDir(), Model: "openai:initial", ApprovalMode: "ask"})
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

func TestInteractiveSetters(t *testing.T) {
	s := interactiveFixture(t, func(w http.ResponseWriter, _ *http.Request, req modelRequest) {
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
					t.Error("switching model and approval mode lost conversation history")
				}
				sseTool(w, "write-1", "write_file", `{"path":"changed.txt","content":"changed"}`)
			}
		default:
			t.Errorf("unexpected model %q", req.Model)
			http.Error(w, "unexpected model", http.StatusBadRequest)
		}
	})
	m, cmd := submitInteractive(tui.New(s.interactiveConfig("fixture")), "Start the conversation")
	m = drainInteractive(t, m, cmd)
	m, _ = submitInteractive(m, "/help")
	m, _ = submitInteractive(m, "/approve-mode AUTO")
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
