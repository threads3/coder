package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/threads3/coder/internal/t3"
)

// Compare against both sides of the actual provider connection. A UI that
// rebuilt an approximate prompt from the transcript would not pass this test.
func TestSessionLogsCaptureHTTPAndEnforceScope(t *testing.T) {
	const key = "fixture-auth-only-value"
	const answer = "收到，保留原文 <b>hello</b>"
	recorder := httptest.NewRecorder()
	writeChatCompletionFixture(recorder, map[string]any{"role": "assistant", "content": answer}, "stop")
	response := recorder.Body.String()
	sent := make(chan string, 4)
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil || r.Header.Get("Authorization") != "Bearer "+key {
			t.Error("missing model request or credential")
		}
		sent <- string(b)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, response)
	}))
	defer provider.Close()
	state, item := prepareQuestionTask(t, provider.URL)
	t.Setenv("OPENAI_API_KEY", key)
	t.Setenv("CODER_MODEL_LOGS", "on")
	item.ApprovalMode = "ask"
	if err := item.Save(state); err != nil {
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
	exported, err := serviceWorkspaceFor(t.Context(), state, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.RegisterWorkspace(exported); err != nil {
		t.Fatal(err)
	}
	control := serviceControl{state: state, service: service}
	server := httptest.NewServer(control.handler("control-token", service.Handler()))
	defer server.Close()
	path := "/coder/v1/tasks/" + item.ID
	list := path + "/logs?thread_id=" + url.QueryEscape(item.Thread)
	do := func(method, path, token string, input any, status int) []byte {
		t.Helper()
		code, b := serviceControlRequest(t, server.Client(), method, server.URL+path, token, input)
		if code != status || bytes.Contains(b, []byte(key)) {
			t.Fatalf("%s %s status %d, want %d; key exposed: %v", method, path, code, status, bytes.Contains(b, []byte(key)))
		}
		return b
	}
	do("GET", list, "wrong", nil, 401)
	do("GET", path+"/logs", "control-token", nil, 400)
	do("GET", list+"x", "control-token", nil, 409)
	do("POST", "/v1/threads", "control-token", map[string]string{"agent": item.ID, "id": item.Thread}, 201)
	do("POST", "/v1/threads/"+url.PathEscape(item.Thread)+"/runs", "control-token", map[string]string{"agent": item.ID, "prompt": "Say hello to the log reader."}, 200)
	var original string
	select {
	case original = <-sent:
	default:
		t.Fatal("no model request sent")
	}
	if !strings.Contains(original, `"role":"system"`) || !strings.Contains(original, `"tools":`) {
		t.Fatal("test did not exercise system instructions and tool definitions")
	}
	index := do("GET", list, "control-token", nil, 200)
	var result t3.ModelLogIndex
	if err := json.Unmarshal(index, &result); err != nil || !result.Recording || len(result.Calls) != 1 ||
		bytes.Contains(index, []byte("Say hello")) || bytes.Contains(index, []byte("收到")) {
		t.Fatalf("expected one metadata-only entry, %d entries, %v", len(result.Calls), err)
	}
	call := result.Calls[0]
	if call.State != "received" || call.HTTPStatus != 200 || call.RequestBytes != len(original) || call.ResponseBytes != len(response) {
		t.Fatalf("unexpected provider summary: %+v", call)
	}
	detail := list + "&call_id=" + call.ID
	do("GET", detail, "wrong", nil, 401)
	do("GET", list+"&call_id=absent", "control-token", nil, 404)
	var data t3.ModelLogBodies
	if err := json.Unmarshal(do("GET", detail, "control-token", nil, 200), &data); err != nil ||
		data.Request != original || data.Response != response || data.Final != answer {
		t.Fatalf("raw I/O changed: request equal=%v, response equal=%v, final equal=%v, summary=%+v, err=%v", data.Request == original, data.Response == response, data.Final == answer, call, err)
	}
	view := detail + "&view=final"
	do("GET", view, "wrong", nil, 401)
	var displayed map[string]string
	if err := json.Unmarshal(do("GET", view, "control-token", nil, 200), &displayed); err != nil ||
		len(displayed) != 2 || displayed["request"] != original || displayed["final"] != answer {
		t.Fatalf("console view should only contain the original request and assembled answer: %v", err)
	}
	// Side questions are intentionally ephemeral. Refreshes and reads must
	// never run a model or attach a side question to the durable log.
	if len(sent) != 0 {
		t.Fatal("log read invoked model")
	}
	do("POST", path+"/question", "control-token", serviceQuestion{Thread: item.Thread, Model: item.Model, Question: "Private aside"}, 200)
	if !bytes.Equal(index, do("GET", list, "control-token", nil, 200)) {
		t.Fatal("side question was logged")
	}
	clear := path + "/logs/clear"
	req := map[string]string{"thread_id": item.Thread}
	pause := path + "/logs/pause"
	do("POST", pause, "wrong", req, 401)
	do("POST", pause, "control-token", req, 400)
	do("POST", pause, "control-token", map[string]any{"thread_id": item.Thread + "/fork", "paused": true}, 409)
	do("POST", pause, "control-token", map[string]any{"thread_id": item.Thread, "paused": true}, 200)
	if err := json.Unmarshal(do("GET", list, "control-token", nil, 200), &result); err != nil || !result.Paused || len(result.Calls) != 1 {
		t.Fatal("pausing erased logs or did not survive a refresh")
	}
	do("POST", clear, "wrong", req, 401)
	do("POST", clear, "control-token", map[string]string{"thread_id": item.Thread + "/fork"}, 409)
	do("GET", detail, "control-token", nil, 200)
	do("POST", clear, "control-token", req, 200)
	do("GET", detail, "control-token", nil, 404)
	if !bytes.Contains(do("GET", list, "control-token", nil, 200), []byte(`"calls":[]`)) {
		t.Fatal("logs not cleared")
	}
	if err := json.Unmarshal(do("GET", list, "control-token", nil, 200), &result); err != nil || !result.Paused {
		t.Fatal("clearing logs unexpectedly resumed logging")
	}
	do("POST", pause, "control-token", map[string]any{"thread_id": item.Thread, "paused": false}, 200)
	if _, err := store.Threads.Stat(t.Context(), item.Thread); err != nil {
		t.Fatalf("clearing logs removed the task thread: %v", err)
	}
}
