package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/workspace"
)

func TestQuestionDoesNotRunTheTask(t *testing.T) {
	var calls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var input struct {
			Tools    []json.RawMessage `json:"tools"`
			Messages []struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"messages"`
		}
		if err := json.Unmarshal(raw, &input); err != nil || len(input.Tools) != 0 || len(input.Messages) != 2 || input.Messages[1].Role != "user" || strings.Contains(string(raw), "checkout-only marker") {
			t.Errorf("unexpected model input %q", raw)
			w.WriteHeader(400)
			return
		}
		var blocks []struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal(input.Messages[1].Content, &blocks); err != nil || len(blocks) != 1 {
			t.Errorf("expected a single text block")
			w.WriteHeader(400)
			return
		}
		var text map[string]string
		if err := json.Unmarshal([]byte(blocks[0].Text), &text); err != nil || text["question"] != "What is the overall rate?" {
			t.Errorf("wrong question: %v", text)
		}
		switch calls.Add(1) {
		case 1:
			if len(text) != 1 {
				t.Errorf("unexpected context %v", text)
			}
			writeChatCompletionFixture(w, map[string]any{"role": "assistant", "content": "I need the totals."}, "stop")
		case 2:
			if text["quoted_context"] != "220 of 280" {
				t.Errorf("wrong context %v", text)
			}
			writeChatCompletionFixture(w, map[string]any{"role": "assistant", "content": "78.6%"}, "stop")
		case 3:
			writeChatCompletionFixture(w, map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{
				"index": 0, "id": "call-unrequested", "type": "function", "function": map[string]any{"name": "write_file", "arguments": `{"path":"unexpected.txt","content":"bad"}`},
			}}}, "tool_calls")
		default:
			http.Error(w, "private provider error", http.StatusBadRequest)
		}
	}))
	defer provider.Close()
	t.Setenv("OPENAI_API_KEY", "fixture")
	t.Setenv("OPENAI_BASE_URL", provider.URL+"/v1")
	t.Setenv("THREADS3_OPENAI_API", "chat")
	state := coderTestRoot(t)
	item, err := workspace.Prepare(t.Context(), provisionTestRepo(t, coderTestRoot(t), "project"), state, false)
	if err != nil {
		t.Fatal(err)
	}
	item.Thread = t3.ServiceThreadID(item.ID)
	item.Model = "openai:fixture"
	item.SessionBackend = workspace.SessionBackendSharedSQL
	if err := item.Save(state); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(item.Path, "sample.txt"), []byte("checkout-only marker"), 0600); err != nil {
		t.Fatal(err)
	}
	api := newServiceControlTestAPI(t, state)
	url := api.URL + "/coder/v1/tasks/" + item.ID + "/question"
	req := serviceQuestion{Thread: item.Thread, Model: item.Model, Question: "What is the overall rate?"}
	post := func(token string, body any, code int, want string) {
		t.Helper()
		status, data := serviceControlRequest(t, api.Client(), "POST", url, token, body)
		if status != code || !strings.Contains(string(data), want) || strings.Contains(string(data), "private provider error") {
			t.Fatalf("got %d %q, want %d %q", status, data, code, want)
		}
	}
	const token = "control-token"
	post("", req, 401, "")
	post(token, serviceQuestion{}, 400, "")
	post(token, serviceQuestion{Thread: "another", Model: item.Model, Question: "test"}, 409, "")
	post(token, serviceQuestion{Thread: item.Thread, Model: "another:model", Question: "test"}, 409, "")
	post(token, serviceQuestion{Thread: item.Thread, Model: item.Model, Question: strings.Repeat("a", 4001)}, 400, "")
	post(token, map[string]string{"question": "test", "command": "unexpected"}, 400, "")
	if calls.Load() != 0 {
		t.Fatal("sent rejected question to provider")
	}
	// No workspace agent or thread is provisioned. The independent request
	// should work even while the task lock is held and Git is unavailable.
	release, err := workspace.Lock(t.Context(), state, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	t.Setenv("PATH", coderTestRoot(t))
	post(token, req, 200, "I need the totals.")
	req.Quote = "220 of 280"
	post(token, req, 200, "78.6%")
	post(token, req, 502, "no usable text")
	post(token, req, 502, "no usable text")
	if calls.Load() != 4 {
		t.Fatalf("model calls: %d", calls.Load())
	}
	if _, err := os.Stat(filepath.Join(item.Path, "unexpected.txt")); !os.IsNotExist(err) {
		t.Fatalf("unexpected tool execution: %v", err)
	}
}
