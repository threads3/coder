package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/threads3/coder/internal/agentlink"
	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/workspace"
)

func targetFixture(t *testing.T, token string) (serviceControl, *httptest.Server) {
	t.Helper()
	return targetFixtureWorkers(t, token, 0)
}

func targetFixtureWorkers(t *testing.T, token string, workers int) (serviceControl, *httptest.Server) {
	t.Helper()
	state := coderTestRoot(t)
	store, err := t3.OpenServiceStore(t3.ServiceStorePath(state))
	if err != nil {
		t.Fatal(err)
	}
	svc, err := t3.NewService(t3.ServiceConfig{Store: store, Workers: workers, DisableWorkers: workers == 0, Token: token}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	ctrl := serviceControl{state: state, service: svc, links: agentlink.New(state), launch: taskLaunchSettings{Model: "openai:fixture", ApprovalMode: "ask"}}
	s := httptest.NewServer(ctrl.handler(token, svc.Handler()))
	t.Cleanup(s.Close)
	t.Cleanup(ctrl.links.Close)
	return ctrl, s
}

func TestSelfHostedIntakeAndReceipt(t *testing.T) {
	t.Setenv("CODER_MODEL_LOGS", "on")
	t.Setenv("OPENAI_API_KEY", "offline-fixture")
	local, client := targetFixture(t, "local-key")
	remote, host := targetFixture(t, "remote-key")
	request := func(method, path string, body any, status int, out any) {
		t.Helper()
		code, raw := serviceControlRequest(t, client.Client(), method, client.URL+path, "local-key", body)
		if code != status {
			t.Fatalf("%s %s: %d want %d: %.260s", method, path, code, status, raw)
		}
		if out != nil {
			if err := json.Unmarshal(raw, out); err != nil {
				t.Fatal(err)
			}
		}
	}
	code, raw := serviceControlRequest(t, host.Client(), "POST", host.URL+"/coder/v1/targets/invite", "remote-key", map[string]string{"name": "my Mac"})
	var invite struct{ Code string }
	if code != 201 || json.Unmarshal(raw, &invite) != nil || invite.Code == "" {
		t.Fatalf("invite: %d", code)
	}
	var target agentlink.Peer
	request("POST", "/coder/v1/targets", map[string]any{"name": "Linux", "port": host.Listener.Addr().(*net.TCPAddr).Port, "code": invite.Code}, 201, &target)
	prefix := "/coder/v1/targets/" + target.ID + "/api"
	_, raw = serviceControlRequest(t, client.Client(), "GET", client.URL+"/coder/v1/targets", "local-key", nil)
	if bytes.Contains(raw, []byte(invite.Code)) || bytes.Contains(raw, []byte("remote-key")) {
		t.Fatal("private credential in registry")
	}
	request("GET", prefix+"/coder/v1/service", nil, 200, nil)
	request("GET", prefix+"/coder/v1/config/models", nil, 404, nil)
	request("POST", prefix+"/coder/v1/tasks/scan", map[string]string{}, 404, nil)
	request("GET", prefix+"/coder/v1/targets", nil, 404, nil)
	for _, name := range []string{"id_ed25519", "agent.PEM", ".env", "credentials.json", "Cookies", "operator-token"} {
		request("POST", prefix+"/coder/v1/uploads", map[string]string{"name": name, "content_base64": "YWJj"}, 400, nil)
	}
	if _, err := os.Stat(serviceUploadsDir(remote.state)); !os.IsNotExist(err) {
		t.Fatal("protected materials reached remote staging")
	}
	var upload serviceUploadResponse
	request("POST", prefix+"/coder/v1/uploads", map[string]string{"name": "daily.csv", "content_base64": "YWJj"}, 200, &upload)
	if upload.Digest != "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" {
		t.Fatal("digest mismatch")
	}
	key := strings.Repeat("6", 32)
	submission := serviceIntakeRequest{Prompt: "summarize", RequestID: key, Uploads: []serviceUploadResponse{upload}}
	receipt := map[string]string{"request_id": key}
	const start = "/coder/v1/tasks/intake"
	request("POST", prefix+start+"/receipt", receipt, 404, nil)
	for _, bad := range []serviceIntakeRequest{
		{Prompt: "unkeyed"}, {Prompt: "unverified", RequestID: key, UploadIDs: []string{upload.ID}},
		{Prompt: "in place", RequestID: key, Repo: "/project", InPlace: true},
		{Prompt: "missing revision", RequestID: key, Repo: "/project"},
		{Prompt: "another target", RequestID: key, Placement: "worker", Repo: "/project"},
	} {
		request("POST", prefix+start, bad, 400, nil)
	}
	var first, repeat, lookup serviceIntakeResponse
	request("POST", prefix+start, submission, 201, &first)
	request("POST", prefix+start, submission, 200, &repeat)
	request("POST", prefix+start+"/receipt", receipt, 200, &lookup)
	if first.TaskID == "" || first.OperatorMessageID == "" || first.TaskID != repeat.TaskID || first.OperatorMessageID != lookup.OperatorMessageID {
		t.Fatalf("inconsistent receipts: %#v %#v %#v", first, repeat, lookup)
	}
	request("POST", start+"/receipt", receipt, 404, nil)
	submission.Prompt = "different"
	request("POST", prefix+start, submission, 409, nil)
	var tasks serviceTasksResponse
	request("GET", prefix+"/coder/v1/tasks", nil, 200, &tasks)
	if len(tasks.Tasks) != 1 || tasks.Tasks[0].TaskID != first.TaskID {
		t.Fatalf("host tasks: %#v", tasks)
	}
	data, err := os.ReadFile(filepath.Join(first.Workspace, "daily.csv"))
	if err != nil || string(data) != "abc" {
		t.Fatal("wrong workspace material")
	}
	var detail serviceTaskDetailResponse
	detailPath := prefix + "/coder/v1/tasks/" + first.TaskID
	request("GET", detailPath, nil, 200, &detail)
	if len(detail.InputReview) != 0 {
		t.Fatal("unchanged attachment flagged")
	}
	file := filepath.Join(first.Workspace, "daily.csv")
	if err := os.WriteFile(file, []byte("bbc"), 0600); err != nil {
		t.Fatal(err)
	}
	request("GET", detailPath, nil, 200, &detail)
	if len(detail.InputReview) != 1 || detail.InputReview[0] != "daily.csv" {
		t.Fatal("changed input not flagged")
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	detail = serviceTaskDetailResponse{}
	request("GET", detailPath, nil, 200, &detail)
	if len(detail.InputReview) != 1 {
		t.Fatal("missing input not flagged")
	}
	entries, err := remote.service.OperatorMessagesForTask(t.Context(), first.TaskID)
	if err != nil || len(entries) != 1 {
		t.Fatalf("opening messages: %d %v", len(entries), err)
	}
	if _, err := workspace.Open(t.Context(), local.state, first.TaskID); err == nil {
		t.Fatal("cloud intake created local worktree")
	}
	// The session inspector, including its privacy controls, must address
	// the paired host even though the local service has no such workspace.
	var index t3.ModelLogIndex
	request("GET", detailPath+"/logs?thread_id="+url.QueryEscape(first.Thread), nil, 200, &index)
	if !index.Recording || index.Paused || len(index.Calls) != 0 {
		t.Fatal("unexpected initial remote log state")
	}
	request("POST", detailPath+"/logs/pause", map[string]any{"thread_id": first.Thread, "paused": true}, 200, nil)
	index, err = remote.service.ListModelLogs(t.Context(), first.TaskID, first.Thread)
	if err != nil || !index.Paused {
		t.Fatalf("remote pause was not applied: %v", err)
	}
	request("POST", detailPath+"/logs/clear", map[string]string{"thread_id": first.Thread}, 200, nil)
	request("GET", detailPath+"/logs?thread_id=wrong", nil, 409, nil)
	var revised serviceReviseResponse
	request("POST", prefix+"/coder/v1/tasks/"+first.TaskID+"/revise", map[string]string{"thread_id": first.Thread, "prompt": "change the heading", "idempotency_key": strings.Repeat("5", 32)}, http.StatusAccepted, &revised)
	if revised.TaskID != first.TaskID || revised.MessageID == "" {
		t.Fatalf("wrong revision %#v", revised)
	}
	// Changing the forward to the same host in maintenance mode must
	// preserve access to existing tasks, downloads and the original receipt.
	remote.pauseAgentIntake = true
	paused := httptest.NewServer(remote.handler("remote-key", remote.service.Handler()))
	defer paused.Close()
	request("PUT", "/coder/v1/targets/"+target.ID, map[string]int{"port": paused.Listener.Addr().(*net.TCPAddr).Port}, 204, nil)
	request("GET", detailPath, nil, 200, &detail)
	request("POST", prefix+start+"/receipt", receipt, 200, &lookup)
	if lookup.TaskID != first.TaskID {
		t.Fatal("lost existing receipt")
	}
	request("POST", prefix+start, serviceIntakeRequest{RequestID: strings.Repeat("a", 32), Prompt: "paused"}, 409, nil)
	request("POST", prefix+"/coder/v1/uploads", map[string]string{"name": "safe.csv", "content_base64": "YWJj"}, 409, nil)
	request("POST", detailPath+"/branch", map[string]string{}, 409, nil)
	if status, _ := serviceControlRequest(t, paused.Client(), "POST", paused.URL+"/coder/v1/targets/invite", "remote-key", map[string]string{"name": "new device"}); status != 409 {
		t.Fatalf("maintenance device enrollment: %d", status)
	}
	// The same request key at another service is independent.
	request("POST", start, serviceIntakeRequest{Prompt: "local", RequestID: key}, 201, &repeat)
	if repeat.TaskID == first.TaskID {
		t.Fatal("local route reused a cloud task")
	}
}

func TestAgentRouteBoundary(t *testing.T) {
	for _, test := range []struct {
		method, path string
		want         bool
	}{
		{"GET", "/v1/threads/coder%2Foperator%2Ftask-abc/entries/stream?from=0", true},
		{"POST", "/v1/threads/coder%2Foperator%2Ftask-abc/resume", true},
		{"DELETE", "/v1/threads/coder%2Foperator%2Ftask-abc/runs/abc", true},
		{"GET", "/coder/v1/tasks/task-42/files/%E5%91%A8.csv?turn=one", true},
		{"GET", "/coder/v1/tasks/task-42/logs?thread_id=abc", true},
		{"POST", "/coder/v1/tasks/task-42/logs/clear", true},
		{"POST", "/coder/v1/tasks/task-42/logs/pause", true},
		{"GET", "/coder/v1/tasks/task-42/logs/pause", false},
		{"GET", "/coder/v1/tasks/task-42/logs/clear", false},
		{"GET", "/coder/v1/tasks/task-42/logs/../config/models", false},
		{"POST", "/coder/v1/tasks/task-42/publish", false},
		{"GET", "/coder/v1/tasks/task-42/files/%2e%2e/%2e%2e/config/models", false},
		{"GET", "/coder/v1/tasks/task-42%2Ffiles/file", false},
		{"GET", "/coder/v1/tasks/task-42/files/a%2F..%2F..", false},
		{"POST", "/v1/threads/abc/runs", false},
		{"GET", "/coder/v1/targets", false},
		{"GET", "/coder/v1/config/models", false},
		{"DELETE", "/coder/v1/tasks/task-42", false},
	} {
		u, err := url.ParseRequestURI(test.path)
		if err != nil || agentRoute(test.method, u) != test.want {
			t.Errorf("%s %s", test.method, test.path)
		}
	}
}

func TestModifiedStagedFileRejected(t *testing.T) {
	state, target := t.TempDir(), t.TempDir()
	id := "1234567812345678"
	dir := filepath.Join(serviceUploadsDir(state), id)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "input.csv"), []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := copyStagedUploadsIntoWorkspace(state, target, []serviceUploadResponse{{ID: id, Name: "input.csv", Size: 7, Digest: strings.Repeat("0", 64)}}); err == nil {
		t.Fatal("changed file accepted")
	}
	if err := os.WriteFile(filepath.Join(dir, "input.csv"), []byte("abc"), 0600); err != nil {
		t.Fatal(err)
	}
	review := serviceUploadResponse{ID: id, Name: "reviewed.csv", Size: 3, Digest: "ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"}
	if _, err := copyStagedUploadsIntoWorkspace(state, target, []serviceUploadResponse{review}); err == nil {
		t.Fatal("renamed file accepted")
	}
	if _, err := os.Stat(filepath.Join(target, "input.csv")); !os.IsNotExist(err) {
		t.Fatal("copied modified file")
	}
}

func TestLinkUnauthenticated(t *testing.T) {
	_, s := targetFixture(t, "test-token")
	for _, path := range []string{"/coder/v1/targets", "/coder/v1/targets/invite", "/coder/v1/targets/id/api/coder/v1/service"} {
		status, _ := serviceControlRequest(t, s.Client(), http.MethodPost, s.URL+path, "wrong-token", nil)
		if status != 401 {
			t.Errorf("unprotected %s: %d", path, status)
		}
	}
}

// A dropped acknowledgment can race a duplicate browser submission or a
// second server process. Only the winning reservation may create a task.
func TestConcurrentIntakeRetry(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "offline-fixture")
	svc, _ := targetFixture(t, "key")
	request := serviceIntakeRequest{Prompt: "one turn", RequestID: strings.Repeat("2", 32)}
	data, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	start := make(chan struct{})
	result := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() {
			req := httptest.NewRequest("POST", "/coder/v1/tasks/intake", bytes.NewReader(data))
			w := httptest.NewRecorder()
			<-start
			svc.intake(w, req)
			result <- w
		}()
	}
	close(start)
	var task string
	wins := 0
	for range 2 {
		r := <-result
		switch r.Code {
		case 201:
			wins++
			var out serviceIntakeResponse
			if err := json.Unmarshal(r.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
			task = out.TaskID
		case 200, 202:
		default:
			t.Errorf("duplicate intake: %d %.150s", r.Code, r.Body.String())
		}
	}
	if wins != 1 || task == "" {
		t.Fatalf("created %d tasks", wins)
	}
	messages, err := svc.service.OperatorMessagesForTask(t.Context(), task)
	if err != nil || len(messages) != 1 {
		t.Fatalf("%d opening messages: %v", len(messages), err)
	}
	restarted := serviceControl{state: svc.state, service: svc.service}
	w := httptest.NewRecorder()
	restarted.intake(w, httptest.NewRequest("POST", "/coder/v1/tasks/intake", bytes.NewReader(data)))
	var recovered serviceIntakeResponse
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &recovered) != nil || recovered.TaskID != task || recovered.OperatorMessageID != messages[0].ID {
		t.Fatalf("wrong recovery: %d %.150s", w.Code, w.Body.String())
	}
}
func TestPairDeviceFromHostTerminal(t *testing.T) {
	const credential = "private-test-operator-credential-0000"
	host, srv := targetFixture(t, credential)
	port := srv.Listener.Addr().(*net.TCPAddr).Port
	t.Setenv("CODER_HOME", host.state)
	tokenFile := filepath.Join(host.state, "threads3", "sessions", "service", "operator-token")
	if err := os.MkdirAll(filepath.Dir(tokenFile), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tokenFile, []byte(credential+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	issue := func(port int, want bool) string {
		t.Helper()
		var out, errOut bytes.Buffer
		status := run(t.Context(), []string{"pair-device", "--name", "Design laptop", "--port", strconv.Itoa(port)}, &out, &errOut)
		if (status == 0) != want || strings.Contains(out.String()+errOut.String(), credential) || !want && out.Len() != 0 {
			t.Fatalf("invalid invitation result: exit=%d output_length=%d", status, out.Len())
		}
		return strings.TrimSpace(out.String())
	}
	code := issue(port, true)
	if code == "" {
		t.Fatal("no invitation")
	}
	cli := agentlink.New(host.state)
	defer cli.Close()
	if _, err := cli.LocalInvite(t.Context(), port, "wrong", "Laptop"); !errors.Is(err, agentlink.ErrDenied) {
		t.Fatal("wrong credential accepted", err)
	}
	remote, other := targetFixture(t, credential)
	if _, err := remote.links.LocalID(t.Context()); err != nil {
		t.Fatal(err)
	}
	issue(other.Listener.Addr().(*net.TCPAddr).Port, false)
	blocked := host
	blocked.pauseAgentIntake = true
	paused := httptest.NewServer(blocked.handler(credential, host.service.Handler()))
	defer paused.Close()
	if _, err := cli.LocalInvite(t.Context(), paused.Listener.Addr().(*net.TCPAddr).Port, credential, "Laptop"); !errors.Is(err, agentlink.ErrIntakePaused) {
		t.Fatal("pause ignored", err)
	}
	client := agentlink.New(coderTestRoot(t))
	defer client.Close()
	peer, err := client.Pair(t.Context(), "My host", port, code)
	if err != nil || peer.ID == "" {
		t.Fatal("valid host invitation was lost", err)
	}
	if _, err := client.Pair(t.Context(), "Same host", port, code); err == nil {
		t.Fatal("invitation reused")
	}
	if _, err := cli.Pair(t.Context(), "Self", port, code); !errors.Is(err, agentlink.ErrMismatch) {
		t.Fatal("self pairing must remain blocked", err)
	}
	_, devices, err := host.links.List()
	if err != nil || len(devices) != 1 || devices[0].Name != "Design laptop" {
		t.Fatal("incorrect device grant", err)
	}
	if err := os.Chmod(tokenFile, 0644); err != nil {
		t.Fatal(err)
	}
	issue(port, false)
}
