package main

import (
	"bytes"
	"encoding/base64"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/threads3/coder/internal/gitproject"
	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/workspace"
)

func newProjectTest(t *testing.T) (handoffFixture, string) {
	t.Helper()
	provider := simpleServiceProvider(t)
	t.Setenv("OPENAI_BASE_URL", provider.URL+"/v1")
	t.Setenv("THREADS3_OPENAI_API", "chat")
	h := handoffWithWorkers(t, 1)
	repo := filepath.Join(coderTestRoot(t), "operator private project")
	if err := gitproject.Seed(t.Context(), repo, gitproject.Tree{
		"sample.txt": {Data: []byte("initial\n")}, ".gitignore": {Data: []byte("*.log\n")},
		"keep.txt": {Data: []byte("unchanged\n")},
	}); err != nil {
		t.Fatal(err)
	}
	return h, repo
}

func waitProjectTurn(t *testing.T, c serviceControl, id string) string {
	t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		runs, err := c.service.RunsForAgent(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		// A completed approval leaves the pre-approval run paused. Only
		// the latest run of this thread can describe the saved reply.
		if len(runs) == 0 {
			time.Sleep(50 * time.Millisecond)
			continue
		}
		latest := c.service.LatestRunID(t.Context(), runs[0].Thread)
		i := slices.IndexFunc(runs, func(run t3.ServiceRunSummary) bool { return run.ID == latest })
		if i >= 0 && runs[i].Status == "done" {
			rows, err := c.service.TurnSnapshotsForTask(t.Context(), id, 1)
			if err != nil || len(rows) == 0 || rows[0].Error != "" {
				t.Fatalf("checkpoint %v %v", rows, err)
			}
			return rows[0].BoundaryEntry
		}
		if i >= 0 && runs[i].Status == "failed" {
			t.Fatalf("run %+v", runs)
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatal("task did not complete")
	return ""
}

func putProjectFile(t *testing.T, root, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestGitProjectPairedRoundTrip(t *testing.T) {
	h, repo := newProjectTest(t)
	const api = projectPrefix
	ctx := t.Context()
	putProjectFile(t, repo, ".env", "my-private-token")
	putProjectFile(t, repo, "notes.log", "ignored")
	putProjectFile(t, repo, "scratch.txt", "not reviewed")
	putProjectFile(t, repo, "extra.txt", "opt in\n")
	putProjectFile(t, repo, "sample.txt", "staged\n")
	gitTest(t, repo, "add", "sample.txt")
	putProjectFile(t, repo, "sample.txt", "half done\n\noriginal\n\nlast\n")
	head := gitTest(t, repo, "rev-parse", "HEAD")
	staged := gitTest(t, repo, "ls-files", "--stage")
	req := projectRequest{projectSelection: projectSelection{Repo: repo, Model: "openai:fixture", Destination: h.there, Extra: []string{"extra.txt"}}}
	prefix := "/coder/v1/targets/" + h.there + "/api"
	for _, route := range []string{"prepare", "send", "read", "receive", "review", "merge", "patch"} {
		h.call("POST", prefix+api+route, req, 404, nil)
	}
	h.call("POST", projectRead, req, 404, nil)
	h.call("POST", projectReceive, req, 404, nil)
	var plan projectManifest
	raw := h.call("POST", api+"prepare", req, 200, &plan)
	if plan.Count != 4 || len(plan.Changes) != 2 || !slices.Equal(plan.Untracked, []string{"extra.txt", "scratch.txt"}) || bytes.Contains(raw, []byte("my-private-token")) {
		t.Fatalf("unexpected manifest %s", raw)
	}
	var tasks serviceTasksResponse
	h.call("GET", prefix+"/coder/v1/tasks", nil, 200, &tasks)
	if len(tasks.Tasks) != 0 {
		t.Fatal("review should never create a task")
	}
	req.Proof = plan.Proof
	req.Prompt = "inspect sample.txt"
	wrong := req
	wrong.Model = "other"
	h.call("POST", api+"send", wrong, 409, nil)
	wrong = req
	wrong.Extra = []string{"scratch.txt"}
	h.call("POST", api+"send", wrong, 409, nil)
	putProjectFile(t, repo, "extra.txt", "changed\n")
	h.call("POST", api+"send", req, 409, nil)
	putProjectFile(t, repo, "extra.txt", "opt in\n")
	var first, retry serviceIntakeResponse
	h.call("POST", api+"send", req, 201, &first)
	h.call("POST", api+"send", req, 200, &retry)
	if first.TaskID == "" || first.TaskID != retry.TaskID || first.OperatorMessageID != retry.OperatorMessageID {
		t.Fatal("lost receipt")
	}
	wrong = req
	wrong.Prompt = "substitute"
	h.call("POST", api+"send", wrong, 409, nil)
	h.call("POST", prefix+"/coder/v1/tasks/intake/receipt", map[string]string{"request_id": req.Proof.Key}, 200, &retry)
	if first.TaskID != retry.TaskID {
		t.Fatal("wrong destination receipt")
	}
	turn := waitProjectTurn(t, h.remote, first.TaskID)
	item, err := workspace.Open(ctx, h.remote.state, first.TaskID)
	if err != nil || item.ProjectOrigin == nil || item.ProjectOrigin.Key != req.Proof.Key || item.EmptyWorkspace || item.InPlace || item.ApprovalMode != "ask" {
		t.Fatalf("receiver %v %+v", err, item)
	}
	if got := gitTest(t, item.Path, "status", "--porcelain"); got != "" {
		t.Fatalf("dirty seed: %s", got)
	}
	if got := gitTest(t, item.Path, "show", "HEAD:sample.txt"); !strings.HasPrefix(got, "half done") {
		t.Fatal(got)
	}
	if got := gitTest(t, item.Path, "show", "HEAD:extra.txt"); got != "opt in" {
		t.Fatal(got)
	}
	for _, name := range []string{".env", "scratch.txt", "notes.log"} {
		if _, err := os.Stat(filepath.Join(item.Path, name)); !os.IsNotExist(err) {
			t.Fatalf("leaked %s", name)
		}
	}
	raw = h.call("GET", prefix+"/coder/v1/tasks", nil, 200, &tasks)
	if len(tasks.Tasks) != 1 || tasks.Tasks[0].ProjectOrigin == nil || bytes.Contains(raw, []byte(repo)) {
		t.Fatal("origin ownership leaked or missing")
	}
	back := projectReturnRequest{Destination: h.there, projectResultRequest: projectResultRequest{Key: req.Proof.Key, Task: first.TaskID, Turn: turn}}
	var review projectReview
	h.call("POST", api+"review", back, 200, &review)
	if len(review.Entries) != 0 {
		t.Fatal("original WIP credited to remote")
	}
	putProjectFile(t, item.Path, "result.txt", "remote only\n")
	h.call("POST", api+"review", back, 409, nil) // unsaved checkout
	sealHandoffFile(t, h.remote, first.TaskID, "second", "sample.txt", "half done\n\noriginal\n\nremote\n")
	h.call("POST", api+"review", back, 409, nil)
	back.Turn = "second"
	putProjectFile(t, repo, "sample.txt", "local conflict\n")
	h.call("POST", api+"review", back, 200, &review)
	if review.Conflicts == 0 {
		t.Fatal("no conflict")
	}
	back.Proof = review.Proof
	h.call("POST", api+"merge", back, 409, nil)
	if _, err = os.Stat(filepath.Join(repo, "result.txt")); !os.IsNotExist(err) {
		t.Fatal("partial merge")
	}
	choices := back
	choices.Choices = map[string]string{"sample.txt": "local"}
	h.call("POST", api+"merge", choices, 409, nil) // decisions are not a merge proof
	var resolved projectReview
	h.call("POST", api+"review", choices, 200, &resolved)
	if len(resolved.Entries) != 1 || resolved.Entries[0].Path != "result.txt" || resolved.Conflicts != 0 || len(resolved.Kept) != 1 {
		t.Fatal(resolved)
	}
	choices.Proof = resolved.Proof
	choices.Choices["sample.txt"] = "cloud"
	h.call("POST", api+"merge", choices, 409, nil)
	choices.Choices["sample.txt"] = "local"
	putProjectFile(t, repo, "sample.txt", "local later\n\noriginal\n\nlast\n")
	h.call("POST", api+"merge", choices, 409, nil) // changed after choices
	h.call("POST", api+"review", back, 200, &review)
	if review.Conflicts != 0 || len(review.Entries) != 2 || !strings.Contains(review.Preview, "+remote") {
		t.Fatalf("bad review: %+v", review)
	}
	h.call("POST", api+"merge", back, 409, nil) // prior conflict ticket
	back.Proof = review.Proof
	var patch struct{ Patch string }
	h.call("POST", api+"patch", back, 200, &patch)
	data, err := base64.StdEncoding.DecodeString(patch.Patch)
	if err != nil || !bytes.Contains(data, []byte("remote only")) {
		t.Fatal("patch")
	}
	putProjectFile(t, repo, "sample.txt", "local later again\n\noriginal\n\nlast\n")
	h.call("POST", api+"merge", back, 409, nil)
	h.call("POST", api+"review", back, 200, &review)
	back.Proof = review.Proof
	for _, route := range []string{"merge", "merge", "review"} {
		raw = h.call(http.MethodPost, api+route, back, 200, nil)
		if !bytes.Contains(raw, []byte(`"status":"merged"`)) {
			t.Fatalf("missing receipt %s", raw)
		}
	}
	if gitTest(t, repo, "ls-files", "--stage") != staged || gitTest(t, repo, "rev-parse", "HEAD") != head {
		t.Fatal("mutated Git index or HEAD")
	}
	if got, _ := os.ReadFile(filepath.Join(repo, "sample.txt")); string(got) != "local later again\n\noriginal\n\nremote\n" {
		t.Fatalf("lost edits: %s", got)
	}
	sealHandoffFile(t, h.remote, first.TaskID, "third", "result.txt", "revised\n")
	back.Turn = "third"
	h.call("POST", api+"review", back, 200, &review)
	if len(review.Entries) != 1 || review.Entries[0].Path != "result.txt" || review.Conflicts != 0 {
		t.Fatalf("wrong follow-up %+v", review)
	}
	putProjectFile(t, repo, "result.txt", "local decision\n")
	h.call("POST", api+"review", back, 200, &review)
	back.Proof = review.Proof
	back.Choices = map[string]string{"result.txt": "local"}
	h.call("POST", api+"review", back, 200, &resolved)
	if len(resolved.Kept) != 1 || len(resolved.Entries) != 0 || resolved.Preview != "" {
		t.Fatal(resolved)
	}
	back.Proof = resolved.Proof
	raw = h.call("POST", api+"merge", back, 200, nil)
	if !bytes.Contains(raw, []byte(`"kept_count":1`)) || !bytes.Contains(raw, []byte(`"count":0`)) {
		t.Fatalf("missing decision: %s", raw)
	}
	if got, _ := os.ReadFile(filepath.Join(repo, "result.txt")); string(got) != "local decision\n" {
		t.Fatal("keep local was ignored")
	}
	sealHandoffFile(t, h.remote, first.TaskID, "fourth", "result.txt", "new on cloud\n")
	back.Turn, back.Choices = "fourth", nil
	h.call("POST", api+"review", back, 200, &review)
	if review.Conflicts != 1 {
		t.Fatalf("previous decision auto-applied to new work: %+v", review)
	}
	back.Proof = review.Proof
	back.Choices = map[string]string{"result.txt": "cloud"}
	h.call("POST", api+"review", back, 200, &resolved)
	if len(resolved.Entries) != 1 || !resolved.Entries[0].Replace || !strings.Contains(resolved.Preview, "-local decision") {
		t.Fatal(resolved)
	}
	back.Proof = resolved.Proof
	h.call("POST", api+"merge", back, 200, nil)
	if got, _ := os.ReadFile(filepath.Join(repo, "result.txt")); string(got) != "new on cloud\n" {
		t.Fatal("missing choice")
	}
}

func TestGitProjectFromSavedTask(t *testing.T) {
	h, repo := newProjectTest(t)
	var local serviceIntakeResponse
	h.call("POST", "/coder/v1/tasks/intake", serviceIntakeRequest{Repo: repo, Prompt: "inspect sample.txt"}, 201, &local)
	waitProjectTurn(t, h.local, local.TaskID)
	sealHandoffFile(t, h.local, local.TaskID, "local-turn", "sample.txt", "local task output\n")
	req := projectRequest{projectSelection: projectSelection{Task: local.TaskID, Turn: "local-turn", Destination: h.there, Model: "openai:fixture"}}
	var plan projectManifest
	h.call("POST", projectPrefix+"prepare", req, 200, &plan)
	if plan.Root != repo || len(plan.Changes) != 1 {
		t.Fatal(plan)
	}
	req.Proof = plan.Proof
	req.Prompt = "inspect sample.txt again"
	var remote serviceIntakeResponse
	h.call("POST", projectPrefix+"send", req, 201, &remote)
	waitProjectTurn(t, h.remote, remote.TaskID)
	sealHandoffFile(t, h.remote, remote.TaskID, "host-turn", "host.txt", "another change\n")
	back := projectReturnRequest{Destination: h.there, projectResultRequest: projectResultRequest{Key: req.Proof.Key, Task: remote.TaskID, Turn: "host-turn"}}
	var review projectReview
	h.call("POST", projectPrefix+"review", back, 200, &review)
	if !review.FromTask || len(review.Entries) != 2 || !strings.Contains(review.Preview, "+local task output") {
		t.Fatalf("missing isolated local task edits: %+v", review)
	}
	back.Proof = review.Proof
	h.call("POST", projectPrefix+"merge", back, 200, nil)
	if got, _ := os.ReadFile(filepath.Join(repo, "sample.txt")); string(got) != "local task output\n" {
		t.Fatal("missing local changes")
	}
	if got, _ := os.ReadFile(filepath.Join(repo, "host.txt")); string(got) != "another change\n" {
		t.Fatal("missing remote changes")
	}
	if _, err := os.Stat(filepath.Join(local.Workspace, "host.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("original task was changed")
	}
}

// Simulate termination after recording an intent but before recording a
// receipt. No restart path may invoke git apply or erase intervening edits.
func TestGitProjectRecoverPendingWrite(t *testing.T) {
	ctx := t.Context()
	c := serviceControl{state: coderTestRoot(t)}
	repo := filepath.Join(coderTestRoot(t), "project")
	base := gitproject.Tree{"a": {Data: []byte("old\n")}, "b": {Data: []byte("b\n")}}
	next := gitproject.Tree{"a": {Data: []byte("approved\n")}}
	if err := gitproject.Seed(ctx, repo, base); err != nil {
		t.Fatal(err)
	}
	co, err := gitproject.Inspect(ctx, repo)
	if err != nil {
		t.Fatal(err)
	}
	p, err := gitproject.Review(ctx, co, base, next, nil)
	if err != nil {
		t.Fatal(err)
	}
	const key = "1234567890abcdef1234567890abcdef"
	initial := projectRecord{Origin: workspace.ProjectOrigin{Key: key}, Checkout: co, Pending: &projectIntent{Checkout: co, Index: p.Index, Names: p.Before.Names(), Before: p.Before.Digest(), After: p.After.Digest(), Next: projectMerge{Turn: "last", Count: 2}}}
	recoverWrite := func(want error, merged bool) {
		t.Helper()
		if err = c.storeProject(initial); err != nil {
			t.Fatal(err)
		}
		reloaded, err := c.loadProject(key)
		if err != nil {
			t.Fatal(err)
		}
		if err = c.reconcileProject(ctx, &reloaded); !errors.Is(err, want) {
			t.Fatalf("reconcile got %v want %v", err, want)
		}
		saved, err := c.loadProject(key)
		if err != nil || (saved.Pending != nil) != (want != nil) || (saved.Last != nil) != merged {
			t.Fatalf("bad receipt %+v %v", saved, err)
		}
	}
	recoverWrite(nil, false)
	putProjectFile(t, repo, "a", "approved\n")
	recoverWrite(errProjectUnknown, false)
	if err := os.Remove(filepath.Join(repo, "b")); err != nil {
		t.Fatal(err)
	}
	recoverWrite(nil, true)
	putProjectFile(t, repo, "a", "my changes\n")
	recoverWrite(errProjectUnknown, false)
	if got, err := os.ReadFile(filepath.Join(repo, "a")); err != nil || string(got) != "my changes\n" {
		t.Fatal("overwritten")
	}
}
