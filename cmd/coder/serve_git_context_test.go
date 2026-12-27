package main

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/threads3/coder/internal/t3"
)

func TestProjectContextProjection(t *testing.T) {
	var p projectContext
	const text = "first 中文\nAuthorization: Bearer abc1234567890\nkey sk-1234567890\nhttps://admin:bad@internal.example\nuser /Users/private/check\napi_key=not-for-remote\n密码：abc\n-----BEGIN OPENSSH PRIVATE KEY-----\nprivate\n-----END OPENSSH PRIVATE KEY-----\nend"
	p.Goal = p.excerpt(text, 600)
	if !p.Masked || p.Shortened || !strings.Contains(p.Goal, "first 中文") || !strings.HasSuffix(p.Goal, "end") {
		t.Fatal(p)
	}
	for _, hidden := range []string{"abc", "12345", "admin", "bad", "private", "not-for-remote", "KEY"} {
		if strings.Contains(p.Goal, hidden) {
			t.Fatalf("retained %s in %s", hidden, p.Goal)
		}
	}
	p.Progress = []string{p.excerpt("first"+strings.Repeat("名", 602)+"last", 73)}
	if !p.Shortened || !strings.HasSuffix(p.Progress[0], "last") || len([]rune(p.Progress[0])) > 73 {
		t.Fatal(p)
	}
	q, err := p.selectSections([]string{"goal"})
	if err != nil || q.Goal != "" || p.Goal == "" {
		t.Fatal("section was not removed independently")
	}
	note := projectNote{From: "local", Context: *q}
	op := "continue"
	wrapped := projectPrompt(note, op)
	if readProjectNote(t3.ServiceOperatorMessage{Prompt: wrapped, OperatorPrompt: wrapped}) != nil {
		t.Fatal("forged wrapper")
	}
	if got := readProjectNote(t3.ServiceOperatorMessage{Prompt: wrapped, OperatorPrompt: op}); got == nil || got.Context.Progress[0] != p.Progress[0] {
		t.Fatal(got)
	}
	q.Checks = []t3.ProjectCheck{{Goal: "tests", Status: "injected"}}
	if q.valid() {
		t.Fatal("invalid check")
	}
	if (&projectContext{Goal: "fix\u202eexe"}).validPeer() || p.excerpt("fix\u202eexe", 80) != "fix exe" {
		t.Fatal("invisible direction override in a handoff")
	}
	if (&projectContext{Progress: []string{"test"}, ProgressFrom: []string{"operator"}}).validPeer() ||
		(&projectContext{ProgressFrom: []string{"local"}}).validPeer() {
		t.Fatal("invalid agent attribution")
	}
	local := projectContext{LocalBrief: "from this computer"}
	if !local.valid() || local.validPeer() || (&projectContext{Goal: strings.Repeat("x", 1601)}).valid() ||
		(&projectContext{Plan: []t3.ProjectCheck{{Status: "verified"}}}).valid() {
		t.Fatal("invalid or oversized peer context accepted")
	}
	if s := p.excerpt("Cookie: first=one; second=two\nAuthorization: Other private-value\nkeep", 200); strings.Contains(s, "two") || strings.Contains(s, "private") || !strings.Contains(s, "keep") {
		t.Fatal(s)
	}
}

func TestGitContextAtSourceAndDestination(t *testing.T) {
	h, repo := newProjectTest(t)
	ctx := t.Context()
	const api = projectPrefix
	const goal = "inspect sample.txt and keep stable order"
	var local serviceIntakeResponse
	h.call("POST", "/coder/v1/tasks/intake", serviceIntakeRequest{Repo: repo, Prompt: goal}, 201, &local)
	turn := waitProjectTurn(t, h.local, local.TaskID)
	brief, err := h.local.service.SaveTaskBrief(ctx, local.TaskID, local.Thread, "keep priority; example token=hidden-credential", 0)
	if err != nil {
		t.Fatal(err)
	}
	req := projectRequest{projectSelection: projectSelection{Task: local.TaskID, Turn: turn, Model: "openai:fixture", Destination: h.there, WithContext: true}}
	var plan projectManifest
	raw := h.call("POST", api+"prepare", req, 200, &plan)
	if plan.Context == nil || plan.Context.Goal != goal || !strings.Contains(plan.Context.Brief, "keep priority") || !plan.Context.Masked || len(plan.Context.Progress) != 1 || !strings.Contains(plan.Context.Progress[0], "unverified") || strings.Contains(plan.Context.Progress[0], "Tests passed.") || len(plan.Context.Checks) != 0 || bytes.Contains(raw, []byte("hidden-credential")) {
		t.Fatalf("missing or overstated context %s", raw)
	}
	req.Prompt = "inspect sample.txt once more"
	req.Proof = plan.Proof
	if _, err := h.local.service.SaveTaskBrief(ctx, local.TaskID, local.Thread, "revised requirement", brief.Revision); err != nil {
		t.Fatal(err)
	}
	h.call("POST", api+"send", req, 409, nil)
	h.call("POST", api+"prepare", req, 200, &plan)
	req.Proof = plan.Proof
	req.Omit = []string{"brief"}
	var remote serviceIntakeResponse
	h.call("POST", api+"send", req, 201, &remote)
	replay := req
	replay.Omit = nil
	h.call("POST", api+"send", replay, 409, nil)
	cloudTurn := waitProjectTurn(t, h.remote, remote.TaskID)
	rows, err := h.remote.service.OperatorMessagesForTask(ctx, remote.TaskID)
	if err != nil || len(rows) != 1 {
		t.Fatal(err)
	}
	if rows[0].OperatorPrompt != req.Prompt || !strings.Contains(rows[0].Prompt, goal) || !strings.Contains(rows[0].Prompt, "unverified") || strings.Contains(rows[0].Prompt, "Tests passed.") || strings.Contains(rows[0].Prompt, "revised requirement") || !strings.HasSuffix(rows[0].Prompt, req.Prompt) {
		t.Fatalf("incorrect model input %+v", rows[0])
	}
	var detail serviceTaskDetailResponse
	h.call("GET", "/coder/v1/targets/"+h.there+"/api/coder/v1/tasks/"+remote.TaskID, nil, 200, &detail)
	if note := detail.ProjectNotes[remote.OperatorMessageID]; note == nil || note.Context.Goal != goal || note.From != "local" {
		t.Fatalf("missing visible note %v", detail.ProjectNotes)
	}
	back := projectReturnRequest{Destination: h.there, projectResultRequest: projectResultRequest{Key: req.Proof.Key, Task: remote.TaskID, Turn: cloudTurn, WithContext: true}}
	var review projectReview
	h.call("POST", api+"review", back, 200, &review)
	if review.Context == nil || review.Context.Goal != goal || strings.Join(review.Context.ProgressFrom, "|") != "local|cloud" || len(review.Context.Requests) == 0 || review.Context.Requests[0] != req.Prompt || len(review.Entries) != 0 {
		t.Fatalf("wrong review %+v", review)
	}
	back.Proof = review.Proof
	var result struct {
		Status  string          `json:"status"`
		Context *projectContext `json:"context"`
	}
	h.call("POST", api+"merge", back, 200, &result)
	if result.Status != "merged" || result.Context == nil || result.Context.Goal != goal {
		t.Fatal("context only receipt")
	}
	var original serviceTaskDetailResponse
	h.call("GET", "/coder/v1/tasks/"+local.TaskID, nil, 200, &original)
	if original.ProjectReturn == nil || original.ProjectReturn.Turn != cloudTurn || original.ProjectReturn.Attempt != nil {
		t.Fatalf("no local reminder %+v", original.ProjectReturn)
	}
	raw = h.call("POST", api+"review", back, 200, nil)
	if !json.Valid(raw) || !bytes.Contains(raw, []byte(goal)) {
		t.Fatal("context missing from saved receipt")
	}
	resume := projectResumeRequest{projectResultRequest: back.projectResultRequest, Destination: h.there, Prompt: "inspect sample.txt locally"}
	for _, action := range []string{"resume-preview", "resume"} {
		h.call("POST", "/coder/v1/targets/"+h.there+"/api"+api+action, resume, 404, nil)
	}
	var next projectResumePreview
	h.call("POST", api+"resume-preview", resume, 200, &next)
	if next.Target != local.TaskID || next.Note.From != "cloud" || next.Note.Context.LocalBrief != "revised requirement" || next.Note.Context.Goal != goal || len(next.Changes) != 0 {
		t.Fatal(next)
	}
	resume.Proof = next.Proof
	putProjectFile(t, repo, "sample.txt", "editor while cloud was busy\n")
	h.call("POST", api+"resume", resume, 409, nil)
	putProjectFile(t, local.Workspace, "keep.txt", "in the task only\n")
	h.call("POST", api+"resume-preview", resume, 409, nil)
	if got, _ := os.ReadFile(filepath.Join(local.Workspace, "keep.txt")); string(got) != "in the task only\n" {
		t.Fatal("local task was overwritten")
	}
	fallback := resume
	fallback.Separate = true
	var split projectResumePreview
	h.call("POST", api+"resume-preview", fallback, 200, &split)
	if split.Target != "" || split.Approval != "ask" || split.Note.Context.LocalBrief != "" {
		t.Fatalf("new conversation inherited local permissions or private requirements: %+v", split)
	}
	fallback.Proof = next.Proof
	h.call("POST", api+"resume", fallback, 409, nil)
	putProjectFile(t, local.Workspace, "keep.txt", "unchanged\n")
	h.call("POST", api+"resume-preview", resume, 200, &next)
	if !strings.Contains(next.Diff, "+editor while cloud was busy") {
		t.Fatal(next)
	}
	resume.Proof = next.Proof
	var applied, again serviceIntakeResponse
	h.call("POST", api+"resume", resume, 202, &applied)
	h.call("POST", api+"resume-preview", resume, 200, &again)
	if applied.TaskID != local.TaskID || applied.Thread != local.Thread || applied.OperatorMessageID == "" || again.OperatorMessageID != applied.OperatorMessageID {
		t.Fatal(applied, again)
	}
	if got, _ := os.ReadFile(filepath.Join(local.Workspace, "sample.txt")); string(got) != "editor while cloud was busy\n" {
		t.Fatal("old workspace")
	}
	rows, err = h.local.service.OperatorMessagesForTask(ctx, local.TaskID)
	if err != nil || len(rows) != 2 || rows[1].OperatorPrompt != resume.Prompt || !strings.Contains(rows[1].Prompt, req.Prompt) {
		t.Fatalf("wrong local context: %+v %v", rows, err)
	}
	h.call("POST", api+"resume", resume, 200, &again)
	if applied.OperatorMessageID != again.OperatorMessageID {
		t.Fatal("duplicated resume")
	}
	var refreshed serviceTaskDetailResponse
	h.call("GET", "/coder/v1/tasks/"+local.TaskID, nil, 200, &refreshed)
	if refreshed.ProjectReturn != nil || refreshed.ProjectNotes[applied.OperatorMessageID] == nil ||
		!strings.Contains(rows[1].Prompt, "revised requirement") {
		t.Fatal("missing note or stale reminder")
	}
}

func TestGitContextFromEditor(t *testing.T) {
	h, repo := newProjectTest(t)
	const api = projectPrefix
	putProjectFile(t, repo, "sample.txt", "unstaged\n")
	putProjectFile(t, repo, "include.txt", "reviewed")
	putProjectFile(t, repo, "unrelated.txt", "exclude")
	req := projectRequest{projectSelection: projectSelection{Repo: repo, Extra: []string{"include.txt"}, Model: "openai:fixture", Destination: h.there, WithContext: true}}
	var plan projectManifest
	h.call("POST", api+"prepare", req, 200, &plan)
	if plan.Context == nil || plan.Context.Changed != 2 || plan.Context.Goal != "" {
		t.Fatal(plan)
	}
	req.Proof = plan.Proof
	req.Prompt = "inspect sample.txt from editor"
	var cloud serviceIntakeResponse
	h.call("POST", api+"send", req, 201, &cloud)
	turn := waitProjectTurn(t, h.remote, cloud.TaskID)
	back := projectReturnRequest{Destination: h.there, projectResultRequest: projectResultRequest{Key: plan.Proof.Key, Task: cloud.TaskID, Turn: turn, WithContext: true}}
	var review projectReview
	h.call("POST", api+"review", back, 200, &review)
	back.Proof = review.Proof
	h.call("POST", api+"merge", back, 200, nil)
	get := httptest.NewRequest("GET", "/", nil)
	if reminder := h.local.projectReminder(get, ""); reminder == nil || reminder.Key != back.Key {
		t.Fatal("missing home reminder")
	}
	resume := projectResumeRequest{projectResultRequest: back.projectResultRequest, Destination: h.there, Prompt: "inspect sample.txt again locally"}
	// A confirmed failure before queue admission may be retried, while
	// an uncertain receipt can only be checked and must keep its key.
	record, err := h.local.loadProject(back.Key)
	if err != nil {
		t.Fatal(err)
	}
	first := serviceIntakeRequest{RequestID: newProjectKey(), Prompt: resume.Prompt}
	const failedID = "task-preparation"
	if !h.local.reserveIntake(httptest.NewRecorder(), get, first, failedID) {
		t.Fatal("reservation")
	}
	record.Last.Resume = &projectAttempt{Key: first.RequestID}
	if err := h.local.storeProject(record); err != nil {
		t.Fatal(err)
	}
	h.call("POST", api+"resume-preview", resume, 202, nil)
	h.call("POST", api+"resume", resume, 202, nil)
	h.local.failIntake(first, failedID)
	h.call("POST", api+"resume", resume, 409, nil)
	var next projectResumePreview
	h.call("POST", api+"resume-preview", resume, 200, &next)
	if next.Target != "" || next.Note.Context.Goal != req.Prompt || len(next.Changes) != 2 {
		t.Fatal(next)
	}
	resume.Proof = next.Proof
	var applied, again serviceIntakeResponse
	h.call("POST", api+"resume", resume, 201, &applied)
	h.call("POST", api+"resume-preview", resume, 200, &again)
	if applied.TaskID == "" || applied.TaskID == cloud.TaskID || applied.OperatorMessageID == "" || again.OperatorMessageID != applied.OperatorMessageID {
		t.Fatal(applied, again)
	}
	if got, _ := os.ReadFile(filepath.Join(applied.Workspace, "sample.txt")); string(got) != "unstaged\n" {
		t.Fatal("lost WIP")
	}
	if got, _ := os.ReadFile(filepath.Join(applied.Workspace, "include.txt")); string(got) != "reviewed" {
		t.Fatal("missing selected path")
	}
	if _, err := os.Stat(filepath.Join(applied.Workspace, "unrelated.txt")); !os.IsNotExist(err) {
		t.Fatal("copied unrelated file")
	}
	rows, err := h.local.service.OperatorMessagesForTask(t.Context(), applied.TaskID)
	if err != nil || len(rows) != 1 || rows[0].OperatorPrompt != resume.Prompt || !strings.Contains(rows[0].Prompt, req.Prompt) {
		t.Fatal(rows, err)
	}
	if h.local.projectReminder(get, "") != nil {
		t.Fatal("stale home reminder")
	}

	// Round two starts at the imported WIP, not HEAD. A subsequent cloud
	// edit to the very same line must not conflict with our own import.
	againTurn := waitProjectTurn(t, h.local, applied.TaskID)
	second := projectRequest{projectSelection: projectSelection{
		Task: applied.TaskID, Turn: againTurn, Model: "openai:fixture", Destination: h.there, WithContext: true,
	}, Prompt: "WRITE_SAMPLE next"}
	var secondPlan projectManifest
	h.call("POST", api+"prepare", second, 200, &secondPlan)
	if len(secondPlan.Changes) != 0 || secondPlan.Context == nil || secondPlan.Context.Goal != req.Prompt || secondPlan.Context.Changed != 0 {
		t.Fatalf("replayed previous changes: %+v", secondPlan)
	}
	second.Proof = secondPlan.Proof
	var other serviceIntakeResponse
	h.call("POST", api+"send", second, 201, &other)
	endpoint := "/coder/v1/targets/" + h.there + "/api/v1/threads/" + url.PathEscape(t3.ServiceThreadID(other.TaskID))
	deadline := time.Now().Add(60 * time.Second)
	for {
		runs, err := h.remote.service.RunsForAgent(t.Context(), other.TaskID)
		if err != nil {
			t.Fatal(err)
		}
		if len(runs) > 0 && runs[0].Status == "paused" {
			break
		}
		if time.Now().After(deadline) || (len(runs) > 0 && (runs[0].Status == "failed" || runs[0].Status == "done")) {
			t.Fatalf("missing approval %v", runs)
		}
		time.Sleep(50 * time.Millisecond)
	}
	var projection struct {
		Pending []struct {
			Key    string `json:"key"`
			Prompt struct {
				Tool string `json:"tool"`
			} `json:"prompt"`
		} `json:"pending"`
	}
	h.call("GET", endpoint, nil, 200, &projection)
	if len(projection.Pending) != 1 || projection.Pending[0].Prompt.Tool != "write_file" {
		t.Fatalf("unexpected pending decisions %v", projection)
	}
	approval := projection.Pending[0].Key
	h.call("POST", endpoint+"/resume", map[string]any{
		"background": true, "answers": map[string]any{approval: map[string]string{"type": "approve"}},
	}, 202, nil)
	changed := waitProjectTurn(t, h.remote, other.TaskID)
	secondBack := projectReturnRequest{Destination: h.there, projectResultRequest: projectResultRequest{Key: secondPlan.Proof.Key, Task: other.TaskID, Turn: changed, WithContext: true}}
	var comparison projectReview
	h.call("POST", api+"review", secondBack, 200, &comparison)
	if comparison.Conflicts != 0 || len(comparison.Entries) != 1 || !strings.Contains(comparison.Preview, "-unstaged") || !strings.Contains(comparison.Preview, "+approved by console") {
		t.Fatalf("compared to the wrong base %+v", comparison)
	}
	secondBack.Proof = comparison.Proof
	h.call("POST", api+"merge", secondBack, 200, nil)
	nextResume := projectResumeRequest{projectResultRequest: secondBack.projectResultRequest, Destination: h.there, Prompt: "inspect sample.txt on this computer"}
	var same projectResumePreview
	h.call("POST", api+"resume-preview", nextResume, 200, &same)
	if same.Target != applied.TaskID || len(same.Changes) != 1 || same.Changes[0].Path != "sample.txt" {
		t.Fatalf("dropped a previously accepted file: %+v", same)
	}
	nextResume.Proof = same.Proof
	nextResume.Omit = []string{"goal", "requests", "progress", "checks", "files", "plan", "brief", "local_requirements"}
	var admitted serviceIntakeResponse
	h.call("POST", api+"resume", nextResume, 202, &admitted)
	if admitted.Thread != applied.Thread {
		t.Fatal("lost original chat")
	}
	submitted, err := h.local.service.OperatorMessagesForTask(t.Context(), applied.TaskID)
	if err != nil || len(submitted) != 2 || submitted[1].Prompt != t3.ProjectOnlyPreamble+nextResume.Prompt || submitted[1].OperatorPrompt != nextResume.Prompt {
		t.Fatalf("unexpected history after opt out: %+v, %v", submitted, err)
	}
	if got, _ := os.ReadFile(filepath.Join(applied.Workspace, "sample.txt")); string(got) != "approved by console" {
		t.Fatal("missing second edit")
	}
	if got, _ := os.ReadFile(filepath.Join(applied.Workspace, "include.txt")); string(got) != "reviewed" {
		t.Fatal("lost previously included WIP")
	}
}

func TestProjectContextRoundTripOrder(t *testing.T) {
	const local = "first local reply"
	const cloud = "cloud changed the plan"
	const last = "local checked and updated the artifact"
	received := projectNote{From: "cloud", Context: projectContext{
		Goal: "goal", Requests: []string{"fix rounding"}, Progress: []string{local, cloud}, ProgressFrom: []string{"local", "cloud"},
		Checks: []t3.ProjectCheck{{Goal: "round up", Status: "passed"}},
	}}
	h := t3.ProjectHistory{
		Requests: []t3.ServiceOperatorMessage{
			{ID: "first", OperatorPrompt: "goal"},
			{ID: "second", OperatorPrompt: "continue", Prompt: projectPrompt(received, "continue")},
		},
		Replies: []t3.ProjectReply{{After: "first", Text: local}, {After: "second", Text: last}},
		Checks:  []t3.ProjectCheck{{Goal: "check other inputs", Status: "pending"}},
	}
	var note projectContext
	note.fromHistory(h, t3.TaskBrief{}, "local")
	if !note.Shortened || note.Goal != "goal" || strings.Join(note.Requests, "|") != "fix rounding|continue" ||
		strings.Join(note.Progress, "|") != cloud+"|"+last || strings.Join(note.ProgressFrom, "|") != "cloud|local" ||
		len(note.Checks) != 1 || note.Checks[0].Status != "pending" {
		t.Fatalf("history order, nesting or stale checks: %+v", note)
	}
	note.Plan = []t3.ProjectCheck{{Goal: "second pass", Status: "pending"}}
	empty, err := note.selectSections([]string{"goal", "requests", "progress", "plan", "checks", "files", "brief", "local_requirements"})
	if err != nil || empty != nil {
		t.Fatalf("context not excluded: %v %v", empty, err)
	}
}
