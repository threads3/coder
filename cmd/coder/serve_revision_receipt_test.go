package main

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/workspace"
	"github.com/threads3/threads3/log"
)

func newRevisionAPI(t *testing.T) (string, workspace.Workspace, *t3.Service, *httptest.Server) {
	t.Helper()
	ctx := t.Context()
	state := coderTestRoot(t)
	item, err := workspace.Prepare(ctx, provisionTestRepo(t, coderTestRoot(t), "project"), state, false)
	if err != nil {
		t.Fatal(err)
	}
	item.ApprovalMode = "ask"
	item.Model, item.SessionBackend, item.Thread = "openai:fixture", workspace.SessionBackendSharedSQL, t3.ServiceThreadID(item.ID)
	if err := item.Save(state); err != nil {
		t.Fatal(err)
	}
	const token = "control-token"
	store, err := t3.OpenServiceStore(t3.ServiceStorePath(state))
	if err != nil {
		t.Fatal(err)
	}
	service, err := t3.NewService(t3.ServiceConfig{Store: store, DisableWorkers: true, Token: token}, nil)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := store.Threads.Create(ctx, log.Header{ID: item.Thread, Meta: map[string]string{"agent": item.ID, "workdir": item.Path}})
	if err != nil {
		t.Fatal(err)
	}
	if err := handle.Close(); err != nil {
		t.Fatal(err)
	}
	exported, err := serviceWorkspaceFor(ctx, state, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.RegisterWorkspace(exported); err != nil {
		t.Fatal(err)
	}
	control := serviceControl{state: state, service: service}
	api := httptest.NewServer(control.handler(token, service.Handler()))
	return state, item, service, api
}

func TestRevisionReceiptsAfterRestart(t *testing.T) {
	ctx := t.Context()
	const token = "control-token"
	state, item, service, api := newRevisionAPI(t)
	closed := false
	defer func() {
		if !closed {
			api.Close()
			service.Close()
		}
	}()
	path := "/coder/v1/tasks/" + item.ID + "/revise"
	post := func(url, auth string, input any, want int) string {
		t.Helper()
		code, raw := serviceControlRequest(t, api.Client(), "POST", api.URL+url, auth, input)
		if code != want {
			t.Fatalf("%s: status %d want %d: %s", url, code, want, raw)
		}
		return string(raw)
	}
	key := strings.Repeat("a", 32)
	lookup := map[string]string{"idempotency_key": key, "thread_id": item.Thread}
	request := serviceReviseRequest{Prompt: "update once", Key: key, Thread: item.Thread}
	post(path+"/receipt", "", lookup, 401)
	post(path+"/receipt", token, lookup, 404)
	post(path, token, serviceReviseRequest{Prompt: "test", Key: "bad", Thread: item.Thread}, 400)
	post(path, token, serviceReviseRequest{Prompt: "test", Key: key}, 400)
	post(path, token, serviceReviseRequest{Prompt: "test", Key: key, Thread: "changed"}, 409)
	post(path, token, serviceReviseRequest{Prompt: "bad\x00text", Key: key, Thread: item.Thread}, 400)
	post(path+"/receipt", token, lookup, 404)

	var receipt serviceReviseResponse
	raw := post(path, token, request, 202)
	if err := json.Unmarshal([]byte(raw), &receipt); err != nil || receipt.MessageID == "" {
		t.Fatalf("receipt %s: %v", raw, err)
	}
	repeated := post(path, token, request, 202)
	if !strings.Contains(repeated, receipt.MessageID) {
		t.Fatalf("changed ID %s", repeated)
	}
	request.Prompt = "another"
	post(path, token, request, 409)
	rows, err := service.OperatorMessagesForTask(ctx, item.ID)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows=%+v err=%v", rows, err)
	}

	// Reopen with no worker and no live workspace registration.
	api.Close()
	service.Close()
	closed = true
	api = newServiceControlTestAPI(t, state)
	post("/coder/v1/tasks/task-other/revise/receipt", token, lookup, 404)
	post(path+"/receipt", token, map[string]string{"idempotency_key": key, "thread_id": "other"}, 409)
	found := post(path+"/receipt", token, lookup, 200)
	if !strings.Contains(found, receipt.MessageID) || !strings.Contains(found, `"operator_prompt":"update once"`) || strings.Contains(found, "untrusted task data") {
		t.Fatalf("bad receipt %s", found)
	}
}
