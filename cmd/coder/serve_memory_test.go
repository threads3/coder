package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/workspace"
)

func TestMemoryScopeAndAccess(t *testing.T) {
	_, item, service, api := newRevisionAPI(t)
	defer service.Close()
	defer api.Close()
	const token = "control-token"
	endpoint := api.URL + "/coder/v1/memories"
	scoped := endpoint + "?task_id=" + item.ID + "&thread_id=" + url.QueryEscape(item.Thread)
	request := func(method, endpoint, auth string, payload any, expected int) []byte {
		t.Helper()
		code, b := serviceControlRequest(t, api.Client(), method, endpoint, auth, payload)
		if code != expected {
			t.Fatalf("%s %s got %d want %d: %s", method, endpoint, code, expected, b)
		}
		return b
	}
	request("GET", endpoint, "", nil, 401)
	request("POST", endpoint, "", map[string]string{"action": "clear"}, 401)
	request("GET", scoped+"x", token, nil, 404)
	request("POST", scoped, token, map[string]any{"action": "save", "owner": "operator", "base_revision": 0}, 400)
	if !controlStoreMutation(httptest.NewRequest("POST", endpoint, nil)) {
		t.Fatal("memory skips rotation guard")
	}
	for _, method := range []string{"GET", "POST"} {
		r := httptest.NewRequest(method, scoped, nil)
		if agentRoute(method, r.URL) {
			t.Fatal("remote device can access personal memory")
		}
		paired := r.WithContext(context.WithValue(r.Context(), pairedDeviceKey{}, true))
		out := httptest.NewRecorder()
		serviceControl{service: service}.memories(out, paired)
		if out.Code != 404 {
			t.Fatal("paired request reached memory")
		}
	}
	save := map[string]any{"action": "save", "base_revision": 0, "project": true, "title": "Reports", "text": "Only count distinct invoices"}
	request("POST", endpoint, token, save, 400)
	result := request("POST", scoped, token, save, 200)
	if bytes.Contains(result, []byte(item.Repository)) || !bytes.Contains(result, []byte("Only count")) {
		t.Fatalf("leaked local path or missing data %s", result)
	}
	request("POST", scoped, token, save, 409)
	preview := map[string]string{"action": "preview", "keywords": `"release notes",更新说明`, "sample": "Prepare release notes."}
	request("POST", endpoint, "", preview, 401)
	request("POST", scoped+"x", token, preview, 404)
	for _, path := range []string{endpoint, scoped} {
		data := request("POST", path, token, preview, 200)
		if strings.TrimSpace(string(data)) != `{"match":"keywords"}` {
			t.Fatalf("preview should only return a reason: %s", data)
		}
	}
	preview["sample"] = "Take notes for our release planning."
	if data := request("POST", scoped, token, preview, 200); strings.TrimSpace(string(data)) != `{"match":""}` {
		t.Fatalf("unexpected match: %s", data)
	}
	preview["keywords"] = `"notes`
	if data := request("POST", scoped, token, preview, 400); !bytes.Contains(data, []byte("memory_keywords")) {
		t.Fatalf("missing keyword guidance: %s", data)
	}
	if data := request("GET", scoped, token, nil, 200); !bytes.Equal(data, result) {
		t.Fatalf("preview changed saved state: %s", data)
	}
	meta := request("GET", scoped+"&summary=1", token, nil, 200)
	if bytes.Contains(meta, []byte("Only count")) || !bytes.Contains(meta, []byte(`"saved":1`)) {
		t.Fatalf("invalid summary %s", meta)
	}
	request("POST", scoped, token, map[string]any{"action": "reflect", "model": "another"}, 409)
	request("POST", scoped, token, map[string]any{"action": "reflect", "model": item.Model}, 400)
	project := memoryTask(item).Project
	if project.Key == "" {
		t.Fatal("no project")
	}
	item.Repository = "different-worktree"
	if memoryTask(item).Project.Key != project.Key {
		t.Fatal("worktrees must share the same Git project")
	}
	item.GitCommonDir += "-other"
	if memoryTask(item).Project.Key == project.Key {
		t.Fatal("different repos with the same name cannot share")
	}
	item.CloneURL = "https://test.invalid/example/repo.git"
	if cloned := memoryTask(item).Project; cloned.Key == project.Key || cloned.Key == "" || cloned.Name != "repo" {
		t.Fatalf("clone %+v", cloned)
	}
	if memoryTask(workspace.Workspace{EmptyWorkspace: true, GitCommonDir: item.GitCommonDir}).Project.Key != "" {
		t.Fatal("scratch task got a project")
	}
}

// Exercise the real provider adapter, queue, authenticated intake and read
// endpoint. A client-side prompt prefix or a response cache cannot pass.
func TestMemoryReviewAndRecallAcrossTasks(t *testing.T) {
	const token = "control-token"
	const endpoint = "/coder/v1/memories"
	const preference = "金额按人民币整数展示"
	const correction = "以后金额按人民币整数展示"
	const reply = "fixture final reply"
	var reflections atomic.Int32
	started, release := make(chan struct{}), make(chan struct{})
	calls := make(chan string, 10)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		body := string(raw)
		answer := reply
		if strings.Contains(body, "Suggest at most two") {
			if reflections.Add(1) == 3 {
				if strings.Contains(body, `\"known\":`) {
					t.Error("suggestions-only mode leaked existing notes to reflection")
				}
				close(started)
				select {
				case <-release:
				case <-r.Context().Done():
					return
				case <-time.After(15 * time.Second):
					t.Error("memory change did not complete during reflection")
					return
				}
			}
			if strings.Contains(body, reply) || strings.Contains(body, `"tools":[{`) || !strings.Contains(body, correction) {
				t.Error("reflection used an answer, tool, or unrelated request")
			}
			answer = `{"suggestions":[{"title":"金额展示","text":"金额按人民币整数展示","keywords":"金额","quote":"以后金额按人民币整数展示","check":0}]}`
		} else {
			calls <- body
		}
		w.Header().Set("Content-Type", "text/event-stream")
		writeChatCompletionFixture(w, map[string]any{"role": "assistant", "content": answer}, "stop")
	}))
	defer provider.Close()
	t.Setenv("OPENAI_BASE_URL", provider.URL+"/v1")
	t.Setenv("OPENAI_API_KEY", "offline-fixture")
	t.Setenv("THREADS3_OPENAI_API", "chat")
	state := coderTestRoot(t)
	a := provisionTestRepo(t, coderTestRoot(t), "project")
	b := provisionTestRepo(t, coderTestRoot(t), "project")
	store, err := t3.OpenServiceStore(t3.ServiceStorePath(state))
	if err != nil {
		t.Fatal(err)
	}
	service, err := t3.NewService(t3.ServiceConfig{Store: store, Workers: 1, Token: token}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	control := serviceControl{state: state, service: service, launch: taskLaunchSettings{Model: "openai:fixture", ApprovalMode: "ask"}}
	server := httptest.NewServer(control.handler(token, service.Handler()))
	defer server.Close()
	request := func(method, path string, body any, status int, out any) {
		t.Helper()
		code, data := serviceControlRequest(t, server.Client(), method, server.URL+path, token, body)
		if code != status {
			t.Fatalf("got %d expected %d: %s", code, status, data)
		}
		if out != nil {
			if err := json.Unmarshal(data, out); err != nil {
				t.Fatal(err)
			}
		}
	}
	var lastMessage string
	var active serviceIntakeResponse
	run := func(repo, prompt, mode string, want bool) string {
		t.Helper()
		var r serviceIntakeResponse
		request("POST", "/coder/v1/tasks/intake", map[string]string{"repo": repo, "prompt": prompt, "memory": mode}, 201, &r)
		waitServiceRun(t, server.Client(), server.URL, token, r.Thread, r.RunID)
		select {
		case sent := <-calls:
			if !strings.Contains(sent, prompt) || strings.Contains(sent, "Previously approved notes") != want || want && !strings.Contains(sent, preference) {
				t.Fatalf("provider got wrong context for %q: want notes %t; received %s", prompt, want, sent[max(0, len(sent)-550):])
			}
		default:
			t.Fatal("provider not called")
		}
		rows, err := service.OperatorMessagesForTask(t.Context(), r.TaskID)
		if err != nil || len(rows) != 1 || rows[0].OperatorPrompt != prompt || strings.Contains(rows[0].Prompt, "Previously approved notes") {
			t.Fatalf("polluted user message: %v, %v", rows, err)
		}
		active = r
		lastMessage = r.OperatorMessageID
		return endpoint + "?task_id=" + r.TaskID + "&thread_id=" + url.QueryEscape(r.Thread)
	}
	source := run(a, correction, "use", false)
	if reflections.Load() != 0 {
		t.Fatal("reflection must be opt in")
	}
	var v t3.MemoryView
	reflect := map[string]any{"action": "reflect", "model": "openai:fixture", "message": "other-message", "base_revision": 0}
	request("POST", source, reflect, 409, nil)
	reflect["message"] = lastMessage
	reflect["base_revision"] = 10
	request("POST", source, reflect, 409, nil)
	if reflections.Load() != 0 {
		t.Fatal("a stale view authorized a new model request")
	}
	reflect["base_revision"] = 0
	request("POST", source, reflect, 200, &v)
	if len(v.Suggestions) != 1 || len(v.Items) != 0 || v.Suggestions[0].Source.Quote != correction || v.Suggestions[0].Project.Key == "" {
		t.Fatalf("suggestion: %+v", v)
	}
	reflect["base_revision"] = v.Revision
	request("POST", source, reflect, 409, nil)
	other := run(a, "列出金额", "use", false)
	reflect["earlier"] = []string{lastMessage}
	request("POST", source, reflect, 400, nil)
	delete(reflect, "earlier")
	if reflections.Load() != 1 {
		t.Fatal("other task input accepted by retrospective")
	}
	bookmark := map[string]any{"action": "save", "message": lastMessage, "title": "Invoices", "text": "Keep cents", "base_revision": v.Revision}
	request("POST", source, bookmark, 400, nil)
	var bookmarked t3.MemoryView
	request("POST", other, bookmark, 200, &bookmarked)
	if len(bookmarked.Items) != 1 || bookmarked.Items[0].Source.Message != lastMessage || bookmarked.Items[0].Source.Quote != "" {
		t.Fatal("bookmark did not keep only the admitted source reference")
	}
	request("POST", endpoint, map[string]any{"action": "forget", "base_revision": bookmarked.Revision, "id": bookmarked.Items[0].ID}, 200, &v)
	s := v.Suggestions[0]
	request("POST", source, map[string]any{"action": "save", "base_revision": v.Revision, "project": true, "suggestion": s.ID, "title": s.Title, "text": s.Text, "keywords": s.Keywords}, 200, &v)
	matched := run(a, "汇总金额", "use", true)
	var used t3.MemoryView
	request("GET", matched, nil, 200, &used)
	if used.Session == nil || len(used.Session.Used) != 1 || used.Session.Used[0].ID != v.Items[0].ID {
		t.Fatalf("missing usage: %+v", used)
	}
	// A real revision includes the operator guidance prefix. It must reach
	// the provider intact without changing how a short follow-up is matched.
	var revision serviceReviseResponse
	request("POST", "/coder/v1/tasks/"+active.TaskID+"/revise", map[string]string{
		"prompt": "再短些", "thread_id": active.Thread, "idempotency_key": strings.Repeat("d", 32),
	}, 202, &revision)
	select {
	case raw := <-calls:
		if !strings.Contains(raw, preference) || !strings.Contains(raw, "Operator revision instruction:") || !strings.Contains(raw, "再短些") {
			t.Fatal("wrapped follow-up lost its topic or its original instruction")
		}
	case <-time.After(15 * time.Second):
		t.Fatal("revision was not sent to the model")
	}
	run(b, "汇总金额", "use", false)
	run(a, "汇总金额", "", false)
	request("POST", endpoint, map[string]any{"action": "settings", "base_revision": v.Revision, "automatic": true}, 200, &v)
	auto := run(b, correction, "learn", false)
	deadline := time.Now().Add(10 * time.Second)
	for {
		var pending t3.MemoryView
		request("GET", auto, nil, 200, &pending)
		if len(pending.Suggestions) == 1 && pending.Session.Reflection == "ready" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no automatic reflection: %+v; calls %d", pending, reflections.Load())
		}
		time.Sleep(50 * time.Millisecond)
	}
	if reflections.Load() != 2 {
		t.Fatalf("unexpected reflection count %d", reflections.Load())
	}

	// Revoking consent must neither wait on the provider nor let late output
	// repopulate the book. A second request cannot issue a duplicate call.
	blocked := run(a, correction, "suggest", false)
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("expected a pending reflection")
	}
	var before t3.MemoryView
	request("GET", blocked, nil, 200, &before)
	if before.Session.Enabled || !before.Session.Learn || len(before.Session.Used) > 0 {
		t.Fatalf("wrong suggest-only session %+v", before.Session)
	}
	reflect["base_revision"], reflect["message"] = before.Revision, lastMessage
	request("POST", blocked, reflect, 409, nil)
	request("POST", endpoint, map[string]any{"action": "clear", "base_revision": before.Revision}, 200, nil)
	close(release)
	// Close waits for the background lane. Reopen the store before reading
	// the persisted book so the test cannot pass ahead of a late commit.
	if err := service.Close(); err != nil {
		t.Fatal(err)
	}
	restored, err := t3.OpenServiceStore(t3.ServiceStorePath(state))
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := t3.NewService(t3.ServiceConfig{Store: restored, Workers: 1, Token: token}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	control.service = reopened
	check := httptest.NewServer(control.handler(token, reopened.Handler()))
	defer check.Close()
	server = check
	var cleared t3.MemoryView
	request("GET", blocked, nil, 200, &cleared)
	if reflections.Load() != 3 || len(cleared.Items)+len(cleared.Suggestions) != 0 || !cleared.Paused || cleared.Session.Enabled || cleared.Session.Reflection != "" {
		t.Fatalf("late reflection survived revocation: %+v", cleared)
	}
}
