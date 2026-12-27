package main

import (
	"bytes"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/threads3/coder/internal/gitproject"
	"github.com/threads3/coder/internal/workspace"
)

func TestDirectCloneURLs(t *testing.T) {
	for _, raw := range []string{"https://git.example/team/project.git", "ssh://git@git.example:2222/team/project", "git@git.example:team/project.git"} {
		if got := directCloneURL(raw, true); got == "" || got == raw && strings.HasPrefix(raw, "git@") {
			t.Errorf("bad normalization for %q: %q", raw, got)
		}
	}
	for _, raw := range []string{
		"git@-host:group/repo.git", "git@host:group/" + strings.Repeat("a", 4077) + ".git",
		"git://host/project", "https://host", "https://host/", "ssh://-option/r", "ssh://user:secret@host/r",
		"https://token@host/repo.git", "https://host/repo?token=hidden", "https://host/r?", "https://host/r#",
		"https://host/abc%00", "https://host/repo%0d%0a", "https://host/repo\\data", "https://host/a b",
		"ext::invalid", "file://host/path", "file:relative", "git@example:repo?token=secret", "ssh://@host/x",
		"ssh://a%3Ab@host/x", "ssh://--username@host/x", "https://host/" + strings.Repeat("a", 4100),
	} {
		if directCloneURL(raw, false) != "" || directCloneURL(raw, true) != "" {
			t.Errorf("accepted %.90q", raw)
		}
	}
	if directCloneURL("file:///tmp/repo", false) == "" || directCloneURL("file:///tmp/repo", true) != "" {
		t.Error("a paired device may not use file URLs")
	}
}

func TestDirectCloneIntake(t *testing.T) {
	h := newHandoffFixture(t)
	repo := filepath.Join(coderTestRoot(t), "demo repository")
	if err := gitproject.Seed(t.Context(), repo, gitproject.Tree{"sample.txt": {Data: []byte("committed\n")}}); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "branch", "-M", "feature/default")
	head := gitTest(t, repo, "rev-parse", "HEAD")
	putProjectFile(t, repo, "sample.txt", "work in progress")
	fileURL := (&url.URL{Scheme: "file", Path: repo}).String()
	const remoteURL = "ssh://git@git.invalid/demo/repo.git"
	const start = "/coder/v1/tasks/intake"
	prefix := "/coder/v1/targets/" + h.there + "/api"
	// Real Git protocol and worktrees, replacing only the SSH transport.
	// No credentials or network are involved.
	dir := coderTestRoot(t)
	putProjectFile(t, dir, "ssh", "set -eu\ntest \"$GIT_TERMINAL_PROMPT\" = 0\necho connect >> \"$FIXTURE_DIR/calls\"\nexec git-upload-pack \"$FIXTURE_REPO\"\n")
	t.Setenv("FIXTURE_DIR", dir)
	t.Setenv("FIXTURE_REPO", repo)
	t.Setenv("GIT_SSH_COMMAND", "sh \"$FIXTURE_DIR/ssh\"")
	t.Setenv("GIT_SSH_VARIANT", "ssh")

	for _, pair := range []struct{ prefix, source, state string }{
		{"", fileURL, h.local.state},
		{prefix, remoteURL, h.remote.state},
	} {
		var info map[string]any
		h.call("GET", pair.prefix+"/coder/v1/service", nil, 200, &info)
		if info["git_clone"] != true {
			t.Fatal("direct clone not advertised")
		}
		key := strings.Repeat("5", 32)
		var file serviceUploadResponse
		h.call("POST", pair.prefix+"/coder/v1/uploads", map[string]string{"name": "input.md", "content_base64": "b2s="}, 200, &file)
		req := serviceIntakeRequest{CloneURL: pair.source, Prompt: "Review both files", RequestID: key, Uploads: []serviceUploadResponse{file}}
		var first, repeat, lookup serviceIntakeResponse
		h.call("POST", pair.prefix+start, req, 201, &first)
		h.call("POST", pair.prefix+start, req, 200, &repeat)
		h.call("POST", pair.prefix+start+"/receipt", map[string]string{"request_id": key}, 200, &lookup)
		if first.TaskID == "" || first.OperatorMessageID == "" || first.TaskID != repeat.TaskID || first.OperatorMessageID != lookup.OperatorMessageID || first.TargetPlacement != "" || first.ApprovalMode != "ask" {
			t.Fatalf("bad direct intake %+v / %+v", first, repeat)
		}
		req.CloneURL = "https://different.invalid/repo.git"
		h.call("POST", pair.prefix+start, req, 409, nil)
		item, err := workspace.Open(t.Context(), pair.state, first.TaskID)
		if err != nil {
			t.Fatal(err)
		}
		if item.EmptyWorkspace || item.InPlace || item.CloneURL != pair.source || item.CloneBranch != "feature/default" ||
			item.Base != head || item.Path == item.Repository || !strings.HasPrefix(item.Repository, pair.state+string(os.PathSeparator)) {
			t.Fatalf("wrong repository or base: %+v", item)
		}
		if got := gitTest(t, item.Path, "rev-parse", "HEAD"); got != head {
			t.Fatal(got)
		}
		for name, want := range map[string]string{"sample.txt": "committed\n", "input.md": "ok"} {
			if data, err := os.ReadFile(filepath.Join(item.Path, name)); err != nil || string(data) != want {
				t.Fatalf("%s: %s %v", name, data, err)
			}
		}
		var tasks serviceTasksResponse
		h.call("GET", pair.prefix+"/coder/v1/tasks", nil, 200, &tasks)
		if len(tasks.Tasks) != 1 || tasks.Tasks[0].CloneURL != pair.source || tasks.Tasks[0].CloneBranch != "feature/default" {
			t.Fatalf("task provenance missing: %+v", tasks)
		}
	}
	if calls, err := os.ReadFile(filepath.Join(dir, "calls")); err != nil || string(calls) != "connect\n" {
		t.Fatalf("duplicate clone: %s %v", calls, err)
	}
	if got, _ := os.ReadFile(filepath.Join(repo, "sample.txt")); string(got) != "work in progress" {
		t.Fatal("source was changed")
	}
}

func TestDirectCloneFailures(t *testing.T) {
	h := newHandoffFixture(t)
	const start = "/coder/v1/tasks/intake"
	prefix := "/coder/v1/targets/" + h.there + "/api"
	key := strings.Repeat("b", 32)
	empty := coderTestRoot(t)
	gitTest(t, empty, "init", "-q")
	source := (&url.URL{Scheme: "file", Path: empty}).String()
	for _, req := range []serviceIntakeRequest{
		{CloneURL: "https://token-private@example.org/r"},
		{CloneURL: "https://example.org/r", Repo: empty},
		{CloneURL: "https://example.org/r", InPlace: true},
		{CloneURL: "https://example.org/r", BaseBranch: "main"},
		{CloneURL: "https://example.org/r", BaseCommit: strings.Repeat("d", 40)},
	} {
		req.Prompt = "review"
		req.RequestID = key
		for _, host := range []string{"", prefix} {
			if raw := h.call("POST", host+start, req, 400, nil); bytes.Contains(raw, []byte("token-private")) {
				t.Fatal("echoed credentials")
			}
		}
	}
	req := serviceIntakeRequest{CloneURL: source, RequestID: key, Prompt: "test"}
	h.call("POST", prefix+start, req, 400, nil)
	h.call("POST", prefix+start+"/receipt", map[string]string{"request_id": key}, 404, nil)
	if raw := h.call("POST", start, req, 422, nil); !bytes.Contains(raw, []byte("clone_empty")) {
		t.Fatalf("%s", raw)
	}
	h.call("POST", start+"/receipt", map[string]string{"request_id": key}, 409, nil)
	req.RequestID = strings.Repeat("e", 32)
	req.CloneURL = source + "/missing"
	if raw := h.call("POST", start, req, 422, nil); !bytes.Contains(raw, []byte("clone_failed")) || bytes.Contains(raw, []byte(empty)) {
		t.Fatalf("%s", raw)
	}
	// Attachment collisions fail after a successful clone. Neither a task
	// visible to a scanner nor its private source should remain.
	putProjectFile(t, empty, "same.txt", "owned by project")
	gitTest(t, empty, "add", "same.txt")
	gitTest(t, empty, "-c", "user.name=Test", "-c", "user.email=test@example.org", "-c", "commit.gpgsign=false", "commit", "-qm", "initial")
	var file serviceUploadResponse
	h.call("POST", "/coder/v1/uploads", map[string]string{"name": "same.txt", "content_base64": "b2s="}, 200, &file)
	req.RequestID = strings.Repeat("a", 32)
	req.CloneURL = source
	req.Uploads = []serviceUploadResponse{file}
	h.call("POST", start, req, 400, nil)
	for _, state := range []string{h.local.state, h.remote.state} {
		for _, name := range []string{"tasks", "provision-sources"} {
			if entries, err := os.ReadDir(filepath.Join(state, name)); err != nil && !os.IsNotExist(err) || len(entries) != 0 {
				t.Fatalf("orphaned %s: %v %v", name, entries, err)
			}
		}
	}
}

func TestDirectCloneReceiptDuringSlowTransfer(t *testing.T) {
	h := newHandoffFixture(t)
	const path = "/coder/v1/tasks/intake"
	req := serviceIntakeRequest{
		Prompt: "review", RequestID: strings.Repeat("a", 32),
		CloneURL: "https://git.invalid/example.git",
	}
	// A dropped connection may force the browser to recover the receipt
	// well after a normal folder check would have timed out. Polling and
	// duplicate submissions must never reissue a transfer.
	file := h.local.intakePath(req.RequestID)
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		age     time.Duration
		cloning bool
		want    string
	}{
		{4 * time.Minute, true, "preparing"},
		{4 * time.Minute, false, "unknown"},
		{12 * time.Minute, true, "unknown"},
	} {
		record := intakeReservation{Task: "task-123", Digest: intakeDigest(req), Created: time.Now().Add(-step.age), Cloning: step.cloning}
		data, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		if err := workspace.WriteFileAtomic(file, data); err != nil {
			t.Fatal(err)
		}
		var receipt, retry serviceIntakeResponse
		h.call("POST", path+"/receipt", map[string]string{"request_id": req.RequestID}, 202, &receipt)
		h.call("POST", path, req, 202, &retry)
		if receipt.Status != step.want || retry.Status != step.want || retry.TaskID != "" {
			t.Fatalf("mismatched receipt for %+v: %+v / %+v", step, receipt, retry)
		}
	}
}

func TestDirectClonePreservesExistingDirectories(t *testing.T) {
	state, outside := coderTestRoot(t), coderTestRoot(t)
	const id = "task-cloneexisting"
	cache := filepath.Join(state, "provision-sources")
	if err := os.Symlink(outside, cache); err != nil {
		t.Fatal(err)
	}
	if _, _, err := workspace.StageClone(t.Context(), state, id, "file:///missing"); err == nil {
		t.Fatal("followed a redirected cache")
	}
	if items, err := os.ReadDir(outside); err != nil || len(items) != 0 {
		t.Fatalf("wrote outside cache %v %v", items, err)
	}
	if err := os.Remove(cache); err != nil {
		t.Fatal(err)
	}
	existing := filepath.Join(cache, id)
	if err := os.MkdirAll(existing, 0700); err != nil {
		t.Fatal(err)
	}
	putProjectFile(t, existing, "keep", "untouched")
	if _, _, err := workspace.StageClone(t.Context(), state, id, "file:///missing"); err == nil {
		t.Fatal("reused existing cache")
	}
	if data, err := os.ReadFile(filepath.Join(existing, "keep")); err != nil || string(data) != "untouched" {
		t.Fatal("affected existing directory")
	}
}
