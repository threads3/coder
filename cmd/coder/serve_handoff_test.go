package main

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/threads3/coder/internal/agentlink"
	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/workspace"
)

type handoffFixture struct {
	t             *testing.T
	local, remote serviceControl
	console       *httptest.Server
	here, there   string
}

func (h handoffFixture) call(method, route string, body any, want int, out any) []byte {
	h.t.Helper()
	status, data := serviceControlRequest(h.t, h.console.Client(), method, h.console.URL+route, "controller", body)
	if status != want {
		h.t.Fatalf("%s %s: got %d want %d: %.300q", method, route, status, want, data)
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			h.t.Fatal(err)
		}
	}
	return data
}

func newHandoffFixture(t *testing.T) handoffFixture {
	t.Helper()
	return handoffWithWorkers(t, 0)
}

func handoffWithWorkers(t *testing.T, workers int) handoffFixture {
	t.Helper()
	t.Setenv("OPENAI_API_KEY", "offline-fixture")
	local, console := targetFixtureWorkers(t, "controller", workers)
	remote, host := targetFixtureWorkers(t, "host", workers)
	h := handoffFixture{t: t, local: local, remote: remote, console: console}
	const targets = "/coder/v1/targets"
	var info struct {
		ID string `json:"service_id"`
	}
	h.call("GET", targets, nil, 200, &info)
	if info.ID != "" {
		t.Fatal("a local-only console created a pairing identity")
	}
	code, _, err := remote.links.Invite(t.Context(), "controller")
	if err != nil {
		t.Fatal(err)
	}
	var peer agentlink.Peer
	h.call("POST", targets, map[string]any{"name": "host", "port": host.Listener.Addr().(*net.TCPAddr).Port, "code": code}, 201, &peer)
	h.call("GET", targets, nil, 200, &info)
	h.here, h.there = info.ID, peer.ID
	if h.here == h.there || !handoffID(h.here) || !handoffID(h.there) {
		t.Fatal("missing installation identity")
	}
	return h
}

func sealHandoffFile(t *testing.T, ctrl serviceControl, id, turn, name, text string) string {
	t.Helper()
	item, err := workspace.Open(t.Context(), ctrl.state, id)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(item.Path, name)
	if err = os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(file, []byte(text), 0600); err != nil {
		t.Fatal(err)
	}
	checkpoint, err := t3.CreateCheckpoint(t.Context(), item.Path)
	if err != nil {
		t.Fatal(err)
	}
	if err = ctrl.service.RecordTurnSnapshot(t.Context(), t3.ServiceTurnSnapshot{Task: id, Thread: item.Thread, BoundaryEntry: turn, Checkpoint: checkpoint}); err != nil {
		t.Fatal(err)
	}
	ref, _, _, err := t3.CheckpointRefs(checkpoint)
	if err != nil {
		t.Fatal(err)
	}
	return ref
}

func TestHandoffRoundTrip(t *testing.T) {
	h := newHandoffFixture(t)
	var src serviceIntakeResponse
	const intake = "/coder/v1/tasks/intake"
	const prompt = "unrelated conversation must stay on the controller"
	h.call("POST", intake, serviceIntakeRequest{Prompt: prompt}, 201, &src)
	const rel = "origin-secret-dir/汇总.csv"
	const report = "solved,total\n324,400\n"
	const edited = "solved,total\n339,400\n"
	sealHandoffFile(t, h.local, src.TaskID, "one", rel, report)
	sealHandoffFile(t, h.local, src.TaskID, "two", rel, edited)
	plan := handoffRequest{Model: "openai:fixture", Source: h.here, Destination: h.there, Selection: handoffSelection{Task: src.TaskID, Turn: "one", Path: rel}}
	var approval handoffReview
	raw := h.call("POST", handoffReviewPath, plan, 200, &approval)
	if approval.Origin.Size != len(report) || approval.Origin.Name != "汇总.csv" || approval.Origin.Saved.IsZero() || bytes.Contains(raw, []byte("data\"")) {
		t.Fatalf("unexpected review: %s", raw)
	}
	prefix := "/coder/v1/targets/" + h.there + "/api"
	var tasks serviceTasksResponse
	h.call("GET", prefix+"/coder/v1/tasks", nil, 200, &tasks)
	if len(tasks.Tasks) != 0 {
		t.Fatal("review created a task")
	}
	for _, route := range []string{handoffReadPath, handoffReceivePath, handoffReviewPath, handoffSendPath} {
		h.call("POST", prefix+route, plan, 404, nil)
	}
	h.call("POST", handoffReadPath, plan.Selection, 404, nil)
	h.call("POST", handoffReceivePath, plan, 404, nil)
	plan.Prompt, plan.RequestID = "compute the difference", strings.Repeat("a", 32)
	h.call("POST", handoffSendPath, plan, 400, nil)
	plan.Review = &approval
	bad := plan
	bad.Selection.Turn = "two"
	h.call("POST", handoffSendPath, bad, 409, nil)
	bad = plan
	bad.Destination = h.here
	h.call("POST", handoffSendPath, bad, 409, nil)
	expired := approval
	expired.Expires = time.Now().Add(-time.Hour)
	bad = plan
	bad.Review = &expired
	h.call("POST", handoffSendPath, bad, 409, nil)
	expired.Expires = time.Now().Add(time.Hour)
	h.call("POST", handoffSendPath, bad, 409, nil)
	bad = plan
	bad.Model = "openai:other"
	h.call("POST", handoffSendPath, bad, 409, nil)
	changed := approval
	changed.Model = bad.Model
	bad.Review = &changed
	h.call("POST", handoffSendPath, bad, 409, nil)
	// A legitimate ticket for an outdated default still fails at admission.
	h.call("POST", handoffReviewPath, bad, 200, &changed)
	if !bytes.Contains(h.call("POST", handoffSendPath, bad, 409, nil), []byte("handoff_model_changed")) {
		t.Fatal("destination did not verify its current model")
	}
	h.call("POST", prefix+intake+"/receipt", map[string]string{"request_id": plan.RequestID}, 404, nil)
	var first, replay, receipt serviceIntakeResponse
	h.call("POST", handoffSendPath, plan, 201, &first)
	h.call("POST", handoffSendPath, plan, 200, &replay)
	h.call("POST", prefix+intake+"/receipt", map[string]string{"request_id": plan.RequestID}, 200, &receipt)
	if first.TaskID == "" || first.TaskID != replay.TaskID || first.OperatorMessageID == "" || first.OperatorMessageID != receipt.OperatorMessageID {
		t.Fatalf("inconsistent receipts %#v %#v %#v", first, replay, receipt)
	}
	bad = plan
	bad.Prompt = "different edit"
	h.call("POST", handoffSendPath, bad, 409, nil)
	bad = plan
	bad.Selection.Turn = "two"
	var other handoffReview
	h.call("POST", handoffReviewPath, bad, 200, &other)
	bad.Review = &other
	h.call("POST", handoffSendPath, bad, 409, nil)
	raw = h.call("GET", prefix+"/coder/v1/tasks", nil, 200, &tasks)
	if len(tasks.Tasks) != 1 || tasks.Tasks[0].FileOrigin == nil || *tasks.Tasks[0].FileOrigin != approval.Origin || bytes.Contains(raw, []byte(prompt)) || bytes.Contains(raw, []byte("origin-secret-dir")) {
		t.Fatalf("missing or over-broad source attribution: %.1000s", raw)
	}
	entries, err := h.remote.service.OperatorMessagesForTask(t.Context(), first.TaskID)
	if err != nil || len(entries) != 1 {
		t.Fatalf("opening prompts %d: %v", len(entries), err)
	}
	if entries[0].OperatorPrompt != plan.Prompt+"\n\nAttached files copied into the workspace: 汇总.csv." ||
		!strings.Contains(entries[0].Prompt, "Verify it again") {
		t.Fatal("the attachment must be visible without attributing internal instructions to the user")
	}
	msg, _ := json.Marshal(entries)
	if bytes.Contains(msg, []byte(prompt)) || bytes.Contains(msg, []byte(src.TaskID)) || !bytes.Contains(msg, []byte(plan.Prompt)) {
		t.Fatal("unselected source data in the model input")
	}
	check := func(ctrl serviceControl, id, expected string, origin workspace.FileOrigin) {
		t.Helper()
		item, err := workspace.Open(t.Context(), ctrl.state, id)
		if err != nil {
			t.Fatal(err)
		}
		if !item.EmptyWorkspace || item.InPlace || item.ApprovalMode != "ask" || item.FileOrigin == nil || *item.FileOrigin != origin ||
			len(item.InputFiles) != 1 || item.InputFiles[0] != origin.Name || item.InputDigests[origin.Name] != origin.Digest {
			t.Fatalf("invalid isolated copy %q %+v", item.ApprovalMode, item.FileOrigin)
		}
		data, err := os.ReadFile(filepath.Join(item.Path, origin.Name))
		if err != nil || string(data) != expected {
			t.Fatalf("file %q: %v", data, err)
		}
		if names, _ := os.ReadDir(serviceUploadsDir(ctrl.state)); len(names) != 0 {
			t.Fatal("staging data left over")
		}
	}
	check(h.remote, first.TaskID, report, approval.Origin)
	sealHandoffFile(t, h.remote, first.TaskID, "revised", "result.csv", edited)
	back := handoffRequest{Model: "openai:fixture", Source: h.there, Destination: h.here, Selection: handoffSelection{Task: first.TaskID, Turn: "revised", Path: "汇总.csv"}}
	h.call("POST", handoffReviewPath, back, 409, nil) // original attachment
	back.Selection.Path = "result.csv"
	var receive handoffReview
	h.call("POST", handoffReviewPath, back, 200, &receive)
	back.Review = &receive
	back.Prompt, back.RequestID = "double check", strings.Repeat("b", 32)
	var local serviceIntakeResponse
	h.call("POST", handoffSendPath, back, 201, &local)
	check(h.local, local.TaskID, edited, receive.Origin)
	if local.TaskID == src.TaskID {
		t.Fatal("reused source")
	}
	data, err := os.ReadFile(filepath.Join(src.Workspace, rel))
	if err != nil || string(data) != edited {
		t.Fatal("original file changed")
	}
	if err := h.remote.links.Remove(t.Context(), h.here, true); err != nil {
		t.Fatal(err)
	}
	h.call("POST", handoffReviewPath, back, 403, nil)
	h.call("POST", handoffSendPath, plan, 403, nil)
}

func TestHandoffRejectsChangedOrUnsafeFiles(t *testing.T) {
	h := newHandoffFixture(t)
	var task serviceIntakeResponse
	h.call("POST", "/coder/v1/tasks/intake", serviceIntakeRequest{Prompt: "create a report"}, 201, &task)
	first := sealHandoffFile(t, h.local, task.TaskID, "a", "report.csv", "001")
	second := sealHandoffFile(t, h.local, task.TaskID, "b", "report.csv", "002")
	plan := handoffRequest{Model: "openai:fixture", Source: h.here, Destination: h.there, Selection: handoffSelection{Task: task.TaskID, Turn: "a", Path: "report.csv"}}
	var review handoffReview
	h.call("POST", handoffReviewPath, plan, 200, &review)
	plan.RequestID, plan.Prompt, plan.Review = strings.Repeat("c", 32), "review it", &review
	gitTest(t, task.Workspace, "update-ref", first, second)
	h.call("POST", handoffSendPath, plan, 409, nil)
	if _, err := os.Stat(h.remote.intakePath(plan.RequestID)); !os.IsNotExist(err) {
		t.Fatal("file drift reached destination")
	}
	sealHandoffFile(t, h.local, task.TaskID, "c", "long.csv", strings.Repeat("a", serviceUploadMaxBytes+1))
	for _, name := range []string{"long.csv", "access.pem", "../report.csv", "C:report.csv", "id_rsa", "foo/.git/config", "a/credentials", "foo\u202E.csv", "a//report.csv"} {
		plan.Selection.Turn, plan.Selection.Path = "c", name
		h.call("POST", handoffReviewPath, plan, 409, nil)
	}
	f, err := h.local.savedOutput(t.Context(), h.here, handoffSelection{Task: task.TaskID, Turn: "b", Path: "report.csv"})
	if err != nil || !f.valid() {
		t.Fatal("fixture missing", err)
	}
	d := handoffDelivery{handoffFile: f, Destination: h.there, RequestID: plan.RequestID, Model: plan.Model, Prompt: plan.Prompt}
	d.Data = []byte("003")
	status, _, err := h.local.handoffPost(t.Context(), h.there, handoffReceivePath, d)
	if err != nil || status != 400 {
		t.Fatalf("changed bytes: %d %v", status, err)
	}
	d.Data = f.Data
	d.Origin.Service = strings.Repeat("e", 64)
	status, _, err = h.local.handoffPost(t.Context(), h.there, handoffReceivePath, d)
	if err != nil || status != 409 {
		t.Fatalf("wrong device: %d %v", status, err)
	}
	if _, err := os.Stat(h.remote.intakePath(plan.RequestID)); !os.IsNotExist(err) {
		t.Fatal("bad file was reserved")
	}
}
