package main

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestTaskBriefUpdatesDoNotSendMessages(t *testing.T) {
	const token = "control-token"
	_, item, service, api := newRevisionAPI(t)
	defer service.Close()
	defer api.Close()
	url := api.URL + "/coder/v1/tasks/" + item.ID
	request := func(method, endpoint, auth string, payload any, expected int) []byte {
		t.Helper()
		code, data := serviceControlRequest(t, api.Client(), method, endpoint, auth, payload)
		if code != expected {
			t.Fatalf("%s %s: got %d want %d: %s", method, endpoint, code, expected, data)
		}
		return data
	}
	if !controlStoreMutation(httptest.NewRequest("POST", url+"/brief", nil)) {
		t.Fatal("brief update bypasses service-store rotation guard")
	}
	update := func(auth, thread string, base int64, text string, code int) {
		t.Helper()
		request("POST", url+"/brief", auth, map[string]any{"thread_id": thread, "base_revision": base, "text": text}, code)
	}
	update("", item.Thread, 0, "x", 401)
	update(token, "other", 0, "x", 409)
	request("POST", url+"/brief", token, map[string]any{"thread_id": item.Thread, "base_revision": 0}, 400)
	update(token, item.Thread, 0, strings.Repeat("x", 2001), 400)
	update(token, item.Thread, 0, "a\x00b", 400)
	update(token, item.Thread, 0, "only the current quarter", 200)
	update(token, item.Thread, 0, "stale", 409)
	var detail serviceTaskDetailResponse
	if err := json.Unmarshal(request("GET", url, token, nil, 200), &detail); err != nil {
		t.Fatal(err)
	}
	if detail.Brief == nil || detail.Brief.Text != "only the current quarter" || detail.Brief.Revision != 1 ||
		len(detail.OperatorMessages) != 0 || detail.LatestRunID != "" {
		t.Fatalf("unexpected brief or execution: %+v", detail)
	}
	body := map[string]any{"prompt": "summary\nonly the current quarter", "thread_id": item.Thread,
		"brief_revision": 1, "idempotency_key": strings.Repeat("c", 32)}
	first := request("POST", url+"/revise", token, body, 202)
	update(token, item.Thread, 1, "only last quarter", 200)
	var original, repeated serviceReviseResponse
	if json.Unmarshal(first, &original) != nil || json.Unmarshal(request("POST", url+"/revise", token, body, 202), &repeated) != nil ||
		original.MessageID == "" || original.MessageID != repeated.MessageID {
		t.Fatalf("lost accepted message: %s", first)
	}
	body["idempotency_key"] = strings.Repeat("d", 32)
	if resp := request("POST", url+"/revise", token, body, 409); !strings.Contains(string(resp), "brief_changed") {
		t.Fatalf("missing conflict code: %s", resp)
	}
	delete(body, "brief_revision")
	request("POST", url+"/revise", token, body, 202)
}
