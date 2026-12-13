package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	codereval "github.com/threads3/coder/internal/eval"
	codergithub "github.com/threads3/coder/internal/github"
	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/workspace"
)

func TestTaskPublishCreatesBranchAndPullRequest(t *testing.T) {
	root := coderTestRoot(t)
	seed := filepath.Join(root, "seed")
	remote := filepath.Join(root, "remote.git")
	repo := filepath.Join(root, "repo")
	state := coderTestRoot(t)
	t.Setenv("CODER_HOME", state)

	gitTest(t, root, "init", "-q", "-b", "main", seed)
	if err := os.WriteFile(filepath.Join(seed, "sample.txt"), []byte("broken\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, seed, "add", "sample.txt")
	gitTest(t, seed, "-c", "user.name=Coder Test", "-c", "user.email=coder@test.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")
	gitTest(t, root, "init", "-q", "--bare", remote)
	gitTest(t, root, "--git-dir", remote, "symbolic-ref", "HEAD", "refs/heads/main")
	gitTest(t, seed, "push", "-q", remote, "main:main")
	gitTest(t, root, "clone", "-q", remote, repo)
	gitTest(t, repo, "remote", "set-url", "origin", "https://github.com/acme/project")
	// The API and remote identity remain canonical github.com, while transport
	// is rewritten to the local bare repository. This exercises the real push
	// path offline instead of mocking away Git behavior.
	fileRemote := (&url.URL{Scheme: "file", Path: remote}).String()
	gitTest(t, repo, "config", "url."+fileRemote+".insteadOf", "https://github.com/acme/project")
	gitTest(t, repo, "config", "user.name", "Coder Test")
	gitTest(t, repo, "config", "user.email", "coder@test.invalid")

	w, err := workspace.Prepare(t.Context(), repo, state, false)
	if err != nil {
		t.Fatal(err)
	}
	w.Thread = w.ID
	w.IssueURL = "https://github.com/acme/project/issues/7"
	w.IssueRepository = "acme/project"
	w.IssueNumber = 7
	w.IssueTitle = "Fix sample"
	if err := w.Save(state); err != nil {
		t.Fatal(err)
	}
	if _, err := writeIssueEvidenceArtifact(state, w, t3.Result{ToolCalls: []t3.ToolCall{successfulPytestCall()}}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(w.Path, "sample.txt"), []byte("fixed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	venv := filepath.Join(w.Path, ".venv")
	if err := os.MkdirAll(venv, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(venv, "pyvenv.cfg"), []byte("home = python\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(venv, "generated.py"), []byte("generated\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var posts atomic.Int32
	var payload map[string]any
	var patchPayload map[string]any
	var branchHead atomic.Value
	branchHead.Store("")
	var pullRequestOpen atomic.Bool
	var baseRef atomic.Value
	baseRef.Store("main")
	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/project":
			_ = json.NewEncoder(rw).Encode(map[string]any{"default_branch": "main", "html_url": "https://github.com/acme/project"})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/project/pulls":
			if !pullRequestOpen.Load() {
				_ = json.NewEncoder(rw).Encode([]map[string]any{})
				return
			}
			head, _ := branchHead.Load().(string)
			base, _ := baseRef.Load().(string)
			_ = json.NewEncoder(rw).Encode([]map[string]any{{
				"number": 33, "html_url": "https://github.com/acme/project/pull/33", "draft": true,
				"head": map[string]string{"sha": head}, "base": map[string]string{"ref": base},
			}})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/acme/project/git/ref/heads/"):
			head, _ := branchHead.Load().(string)
			if head == "" {
				rw.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(rw).Encode(map[string]string{"message": "not found"})
				return
			}
			_ = json.NewEncoder(rw).Encode(map[string]any{"object": map[string]string{"sha": head}})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/project/pulls":
			posts.Add(1)
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				http.Error(rw, err.Error(), http.StatusBadRequest)
				return
			}
			pullRequestOpen.Store(true)
			rw.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(rw).Encode(map[string]any{
				"number": 33, "html_url": "https://github.com/acme/project/pull/33", "draft": true,
				"head": map[string]string{"sha": "0000000000000000000000000000000000000000"},
				"base": map[string]string{"ref": "main"},
			})
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/acme/project/pulls/33":
			if err := json.NewDecoder(r.Body).Decode(&patchPayload); err != nil {
				http.Error(rw, err.Error(), http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(rw).Encode(map[string]any{"number": 33, "html_url": "https://github.com/acme/project/pull/33"})
		default:
			http.NotFound(rw, r)
		}
	}))
	defer server.Close()
	oldClient := publishGitHubClient
	defer func() { publishGitHubClient = oldClient }()
	publishGitHubClient = func() codergithub.Client {
		return codergithub.Client{BaseURL: server.URL, Token: "offline-test-token"}
	}

	var stdout, stderr bytes.Buffer
	code := run(t.Context(), []string{"task", "publish", w.ID, "--yes", "--draft", "--include-evidence"}, &stdout, &stderr)
	if code != 0 {
		t.Fatalf("publish exit=%d stderr=%s", code, &stderr)
	}
	var out publishOutput
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &out); err != nil {
		t.Fatalf("publish output %q: %v", &stdout, err)
	}
	if out.PullRequest != "https://github.com/acme/project/pull/33" || out.Commit == "" || out.Branch == "" || out.Base != "main" || !out.Draft {
		t.Fatalf("unexpected publish output %+v", out)
	}
	if out.Evidence == nil || out.EvidenceError != "" || out.Evidence.SuccessfulCommands != 1 || out.Evidence.SHA256 == "" || out.Evidence.File == "" {
		t.Fatalf("publish evidence output missing: %+v error=%q", out.Evidence, out.EvidenceError)
	}
	if payload["head"] != out.Branch || payload["base"] != "main" || payload["draft"] != true {
		t.Fatalf("pull request payload %+v", payload)
	}
	body := payload["body"].(string)
	if strings.Contains(body, "offline-test-token") || strings.Contains(payload["title"].(string), "offline-test-token") {
		t.Fatalf("token leaked into pull request payload %+v", payload)
	}
	if !strings.Contains(body, "pytest -q") || !strings.Contains(body, out.Evidence.SHA256) || strings.Contains(body, out.Evidence.File) {
		t.Fatalf("pull request evidence presentation incorrect:\n%s", body)
	}
	remoteCommit := gitTest(t, root, "--git-dir", remote, "rev-parse", "refs/heads/"+out.Branch)
	if remoteCommit != out.Commit {
		t.Fatalf("remote branch commit %s, want %s", remoteCommit, out.Commit)
	}
	if got := gitTest(t, root, "--git-dir", remote, "show", out.Commit+":sample.txt"); got != "fixed" {
		t.Fatalf("published sample.txt %q", got)
	}
	tree := gitTest(t, root, "--git-dir", remote, "ls-tree", "-r", "--name-only", out.Commit)
	if strings.Contains(tree, ".venv") || strings.Contains(tree, "generated.py") {
		t.Fatalf("hygiene-excluded virtualenv entered published commit:\n%s", tree)
	}
	if got := gitTest(t, w.Path, "rev-parse", "HEAD"); got != w.Base {
		t.Fatalf("publish moved task HEAD to %s", got)
	}
	status := gitTest(t, w.Path, "status", "--porcelain=v1", "--untracked-files=all")
	if !strings.HasPrefix(status, "M sample.txt") || !strings.Contains(status, "?? .venv/generated.py") {
		t.Fatalf("publish mutated original task worktree state:\n%s", status)
	}
	raw, err := os.ReadFile(filepath.Join(state, "tasks", w.ID, "workspace.json"))
	if err != nil {
		t.Fatal(err)
	}
	var record workspace.Workspace
	if err := json.Unmarshal(raw, &record); err != nil {
		t.Fatal(err)
	}
	if record.PublishedURL != out.PullRequest || record.PublishedBranch != out.Branch || record.PublishedCommit != out.Commit || record.PublishedAt.IsZero() {
		t.Fatalf("publication metadata missing: %s", raw)
	}

	stdout.Reset()
	stderr.Reset()
	if code := run(t.Context(), []string{"task", "publish", w.ID, "--yes"}, &stdout, &stderr); code != 0 {
		t.Fatalf("repeat publish exit=%d stderr=%s", code, &stderr)
	}
	var repeat publishOutput
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &repeat); err != nil || !repeat.AlreadyExists || repeat.PullRequest != out.PullRequest {
		t.Fatalf("repeat publish output %q error=%v", &stdout, err)
	}
	if repeat.Evidence == nil || repeat.Evidence.SHA256 != out.Evidence.SHA256 {
		t.Fatalf("repeat publish evidence output missing: %+v", repeat.Evidence)
	}
	if posts.Load() != 1 {
		t.Fatalf("repeat publish created another PR, posts=%d", posts.Load())
	}

	stdout.Reset()
	stderr.Reset()
	if code := run(t.Context(), []string{"task", "publish", w.ID, "--yes", "--update", "--branch=other"}, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "--branch is only valid") {
		t.Fatalf("update accepted replacement branch exit=%d stderr=%s", code, &stderr)
	}
	stderr.Reset()
	if code := run(t.Context(), []string{"task", "publish", w.ID, "--yes", "--update", "--draft"}, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "--draft is only valid") {
		t.Fatalf("update accepted draft change exit=%d stderr=%s", code, &stderr)
	}

	// A revision changes the reviewed patch. Updating must move the same branch
	// with a lease-protected force push and replace the generated PR body rather
	// than creating another pull request or branch identity.
	if err := os.WriteFile(filepath.Join(w.Path, "sample.txt"), []byte("revised\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	branchHead.Store(out.Commit)
	stdout.Reset()
	stderr.Reset()
	if code := run(t.Context(), []string{"task", "publish", w.ID, "--yes", "--update", "--include-evidence"}, &stdout, &stderr); code != 0 {
		t.Fatalf("publish update exit=%d stderr=%s", code, &stderr)
	}
	var updated publishOutput
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &updated); err != nil {
		t.Fatalf("publish update output %q: %v", &stdout, err)
	}
	if !updated.Updated || updated.Commit == out.Commit || updated.PullRequest != out.PullRequest || updated.Branch != out.Branch || updated.UpdatedAt == nil {
		t.Fatalf("unexpected publish update output %+v", updated)
	}
	if updated.PublishedAt != out.PublishedAt {
		t.Fatalf("update rewrote original publication time: %+v", updated)
	}
	remoteCommit = gitTest(t, root, "--git-dir", remote, "rev-parse", "refs/heads/"+out.Branch)
	if remoteCommit != updated.Commit {
		t.Fatalf("remote branch update commit %s, want %s", remoteCommit, updated.Commit)
	}
	if got := gitTest(t, root, "--git-dir", remote, "show", updated.Commit+":sample.txt"); got != "revised" {
		t.Fatalf("updated remote sample.txt = %q", got)
	}
	branchHead.Store(updated.Commit)
	body, _ = patchPayload["body"].(string)
	if strings.Contains(body, "offline-test-token") || !strings.Contains(body, out.Evidence.SHA256) || !strings.Contains(body, "pytest -q") {
		t.Fatalf("updated pull request body missing evidence summary:\n%s", body)
	}
	raw, err = os.ReadFile(filepath.Join(state, "tasks", w.ID, "workspace.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &record); err != nil {
		t.Fatal(err)
	}
	if record.PublishedCommit != updated.Commit || record.PublishUpdatedAt.IsZero() || !record.PublishedAt.Equal(out.PublishedAt) {
		t.Fatalf("publication update metadata missing: %s", raw)
	}

	pullRequestOpen.Store(false)
	stdout.Reset()
	stderr.Reset()
	if code := run(t.Context(), []string{"task", "publish", w.ID, "--yes", "--update"}, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "not open") {
		t.Fatalf("closed pull request update exit=%d stderr=%s", code, &stderr)
	}
	pullRequestOpen.Store(true)

	// Simulate a crash after a successful update push but before workspace
	// metadata was saved: the recorded commit is still the pre-update head while
	// the remote branch already carries the same revised patch. Equal tree and
	// commit message must let the retry adopt that commit instead of failing or
	// force-pushing a timestamp-only duplicate.
	record.PublishedCommit = out.Commit
	record.PublishPendingCommits = []string{updated.Commit}
	record.PublishUpdatedAt = time.Time{}
	raw, err = json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "tasks", w.ID, "workspace.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	baseRef.Store("release")
	stdout.Reset()
	stderr.Reset()
	if code := run(t.Context(), []string{"task", "publish", w.ID, "--yes", "--update"}, &stdout, &stderr); code != 0 {
		t.Fatalf("interrupted update recovery exit=%d stderr=%s", code, &stderr)
	}
	var recovered publishOutput
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &recovered); err != nil {
		t.Fatalf("interrupted update recovery output %q: %v", &stdout, err)
	}
	if recovered.Commit != updated.Commit || recovered.Base != "release" {
		t.Fatalf("interrupted update recovery did not preserve remote commit/base: %+v", recovered)
	}
	if got := gitTest(t, root, "--git-dir", remote, "rev-parse", "refs/heads/"+out.Branch); got != updated.Commit {
		t.Fatalf("interrupted update recovery moved remote branch: %s", got)
	}

	// A retry can race an earlier outcome-unknown push. When the same reviewed
	// patch already has a durable pending candidate, update must reuse that exact
	// object instead of replacing provenance with a timestamp-only commit.
	if err := os.WriteFile(filepath.Join(w.Path, "sample.txt"), []byte("overlap\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_COMMITTER_DATE", "1700000200 +0000")
	pendingCommit, cleanupPending, err := materializeReviewedPatch(t.Context(), state, w)
	if err != nil {
		t.Fatal(err)
	}
	if err := cleanupPending(); err != nil {
		t.Fatal(err)
	}
	raw, err = os.ReadFile(filepath.Join(state, "tasks", w.ID, "workspace.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &record); err != nil {
		t.Fatal(err)
	}
	record.PublishPendingCommits = []string{pendingCommit}
	raw, err = json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "tasks", w.ID, "workspace.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GIT_COMMITTER_DATE", "1700000300 +0000")
	branchHead.Store(updated.Commit)
	stdout.Reset()
	stderr.Reset()
	if code := run(t.Context(), []string{"task", "publish", w.ID, "--yes", "--update"}, &stdout, &stderr); code != 0 {
		t.Fatalf("overlapping pending update exit=%d stderr=%s", code, &stderr)
	}
	var overlap publishOutput
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &overlap); err != nil {
		t.Fatalf("overlapping pending update output %q: %v", &stdout, err)
	}
	if overlap.Commit != pendingCommit {
		t.Fatalf("retry replaced pending provenance: got %s want exact pending %s", overlap.Commit, pendingCommit)
	}
	if got := gitTest(t, root, "--git-dir", remote, "rev-parse", "refs/heads/"+out.Branch); got != pendingCommit {
		t.Fatalf("overlapping pending retry pushed wrong commit: %s", got)
	}
	updated = overlap

	// If a hosting provider rejects the author identity, correcting Git's
	// configured email must produce a fresh candidate. Tree/message equality
	// alone must not reuse the rejected pending object.
	if err := os.WriteFile(filepath.Join(w.Path, "sample.txt"), []byte("email-fix\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "config", "user.email", "rejected@test.invalid")
	t.Setenv("GIT_COMMITTER_DATE", "1700000400 +0000")
	rejectedCommit, cleanupRejected, err := materializeReviewedPatch(t.Context(), state, w)
	if err != nil {
		t.Fatal(err)
	}
	if err := cleanupRejected(); err != nil {
		t.Fatal(err)
	}
	raw, err = os.ReadFile(filepath.Join(state, "tasks", w.ID, "workspace.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &record); err != nil {
		t.Fatal(err)
	}
	record.PublishPendingCommits = []string{rejectedCommit}
	raw, err = json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "tasks", w.ID, "workspace.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "config", "user.email", "corrected@test.invalid")
	t.Setenv("GIT_COMMITTER_DATE", "1700000500 +0000")
	branchHead.Store(updated.Commit)
	stdout.Reset()
	stderr.Reset()
	if code := run(t.Context(), []string{"task", "publish", w.ID, "--yes", "--update"}, &stdout, &stderr); code != 0 {
		t.Fatalf("authorship correction update exit=%d stderr=%s", code, &stderr)
	}
	var corrected publishOutput
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &corrected); err != nil {
		t.Fatalf("authorship correction update output %q: %v", &stdout, err)
	}
	if corrected.Commit == rejectedCommit {
		t.Fatalf("authorship correction reused rejected pending commit %s", rejectedCommit)
	}
	if got := gitTest(t, root, "--git-dir", remote, "show", "-s", "--format=%ae", corrected.Commit); got != "corrected@test.invalid" {
		t.Fatalf("corrected remote commit author email = %q", got)
	}
	updated = corrected

	// A maintainer may sign or recreate the published commit without changing
	// its tree or message. That new object is still external provenance, so
	// update must fail closed and the conditional push lease must leave it
	// intact even though its content exactly matches coder's patch.
	external := filepath.Join(root, "external")
	gitTest(t, root, "clone", "-q", remote, external)
	gitTest(t, external, "checkout", "-q", out.Branch)
	gitTest(t, external, "config", "user.name", "External Test")
	gitTest(t, external, "config", "user.email", "external@test.invalid")
	externalCommit := gitTest(t, external, "commit-tree", updated.Commit+"^{tree}", "-p", updated.Commit, "-m", publishCommitMessage(w))
	if externalCommit == updated.Commit {
		t.Fatal("external commit-tree fixture unexpectedly reused the published commit")
	}
	gitTest(t, external, "push", "-q", "origin", externalCommit+":refs/heads/"+out.Branch)
	branchHead.Store(externalCommit)
	stdout.Reset()
	stderr.Reset()
	if code := run(t.Context(), []string{"task", "publish", w.ID, "--yes", "--update"}, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "refusing to overwrite external work") {
		t.Fatalf("external drift update exit=%d stderr=%s", code, &stderr)
	}
	if got := gitTest(t, root, "--git-dir", remote, "rev-parse", "refs/heads/"+out.Branch); got != externalCommit {
		t.Fatalf("external remote commit was overwritten: %s", got)
	}
}

func TestPublishOutputCountsExactEvidenceCommands(t *testing.T) {
	inputOne := "pytest -q 'tests/test_one.py  '"
	inputTwo := "pytest -q 'tests/test_one.py   '"
	display := "pytest -q 'tests/test_one.py '"
	artifact := issueEvidenceArtifact{
		Version: 1, GeneratedAt: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC),
		AttemptedCommands: []string{display}, SuccessfulCommands: []string{display},
		SuccessfulCommandDetails: []codereval.TestCommandEvidence{{Display: display, Input: inputOne}, {Display: display, Input: inputTwo}},
	}
	out := publishOutput{}
	applyPublishEvidenceOutput(&out, &publishEvidenceInfo{Artifact: artifact}, nil)
	if out.Evidence == nil || out.Evidence.AttemptedCommands != 2 || out.Evidence.SuccessfulCommands != 2 {
		t.Fatalf("local publish evidence output undercounted exact commands: %+v", out.Evidence)
	}
}

func TestPublishBodyEvidenceDataMinimization(t *testing.T) {
	w := workspace.Workspace{ID: "task-evidence", IssueURL: "https://github.com/acme/project/issues/7"}
	info := &publishEvidenceInfo{
		SHA256: "0123456789abcdef",
		Artifact: issueEvidenceArtifact{
			Version: 1, GeneratedAt: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC),
			AttemptedCommands: []string{"pytest -q"}, SuccessfulCommands: []string{"pytest -q"},
			SuccessfulCommandDetails: []codereval.TestCommandEvidence{{Display: "pytest -q", Input: "pytest -q"}},
			Claims:                   []string{"Tests passed."},
		},
	}
	omitted := publishBody(w, info, false)
	if strings.Contains(omitted, "pytest -q") || !strings.Contains(omitted, "0123456789abcdef") || !strings.Contains(omitted, "intentionally omitted") {
		t.Fatalf("default publish body leaked or omitted evidence summary incorrectly:\n%s", omitted)
	}
	included := publishBody(w, info, true)
	if !strings.Contains(included, "pytest -q") || strings.Contains(included, "Tests passed.") {
		t.Fatalf("include-evidence body missing command or leaked claim prose:\n%s", included)
	}
	missing := publishBody(w, nil, true)
	if !strings.Contains(missing, "No readable local evidence artifact") {
		t.Fatalf("missing evidence was not explicit in publish body:\n%s", missing)
	}
}

func TestPublishBodyPreservesExactMultilineEvidenceCommand(t *testing.T) {
	state, w, _ := evidenceTestTask(t)
	call := t3.ToolCall{
		ID:         "multiline-pass",
		Name:       "bash",
		Input:      json.RawMessage(`{"command":"cd tests\npytest -q"}`),
		OutputText: "1 passed\n[exit code: 0]",
	}
	if _, err := writeIssueEvidenceArtifact(state, w, t3.Result{ToolCalls: []t3.ToolCall{call}}); err != nil {
		t.Fatal(err)
	}
	evidence, err := loadPublishEvidence(state, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	body := publishBody(w, evidence, true)
	if !strings.Contains(body, "cd tests\npytest -q") || strings.Contains(body, "cd tests pytest -q") {
		t.Fatalf("publish body did not preserve exact shell separators:\n%s", body)
	}
}

func TestPublishBodyBoundsIncludedEvidenceSize(t *testing.T) {
	w := workspace.Workspace{ID: "task-evidence", IssueURL: "https://github.com/acme/project/issues/7"}
	longCommand := "pytest -q " + strings.Repeat("very_long_test_selection/", 3000)
	info := &publishEvidenceInfo{Artifact: issueEvidenceArtifact{
		Version: 1, GeneratedAt: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC),
		AttemptedCommands: []string{longCommand}, SuccessfulCommands: []string{longCommand},
		SuccessfulCommandDetails: []codereval.TestCommandEvidence{{Display: longCommand, Input: longCommand}},
	}}
	body := publishBody(w, info, true)
	if len(body) > 20000 {
		t.Fatalf("publish body is unbounded: %d bytes", len(body))
	}
	if !strings.Contains(body, "omitted") {
		t.Fatalf("oversized evidence omission is not explicit:\n%s", body)
	}
}

func TestPublishBodySeparatesMultilineEvidenceInvocations(t *testing.T) {
	w := workspace.Workspace{ID: "task-evidence", IssueURL: "https://github.com/acme/project/issues/7"}
	first := "cd tests\npytest -q"
	second := "pytest integration -q"
	info := &publishEvidenceInfo{Artifact: issueEvidenceArtifact{
		Version: 1, GeneratedAt: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC),
		AttemptedCommands: []string{first, second}, SuccessfulCommands: []string{first, second},
		SuccessfulCommandDetails: []codereval.TestCommandEvidence{{Display: first, Input: first}, {Display: second, Input: second}},
	}}
	body := publishBody(w, info, true)
	if strings.Count(body, "```sh") != 2 {
		t.Fatalf("multiline evidence invocations share one ambiguous shell fence:\n%s", body)
	}
}

func TestPublishBodyCountsExactSuccessfulEvidenceCommands(t *testing.T) {
	state, w, _ := evidenceTestTask(t)
	calls := []t3.ToolCall{
		{
			ID:         "quoted-pass-one",
			Name:       "bash",
			Input:      json.RawMessage(`{"command":"pytest -q 'tests/test_one.py  '"}`),
			OutputText: "1 passed\n[exit code: 0]",
		},
		{
			ID:         "quoted-pass-two",
			Name:       "bash",
			Input:      json.RawMessage(`{"command":"pytest -q 'tests/test_one.py   '"}`),
			OutputText: "1 passed\n[exit code: 0]",
		},
	}
	if _, err := writeIssueEvidenceArtifact(state, w, t3.Result{ToolCalls: calls}); err != nil {
		t.Fatal(err)
	}
	evidence, err := loadPublishEvidence(state, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	body := publishBody(w, evidence, true)
	if !strings.Contains(body, "Successful zero-exit test commands: `2`") || !strings.Contains(body, "Test-looking commands attempted: `2`") {
		t.Fatalf("publish body undercounted distinct exact commands:\n%s", body)
	}
}

func TestPublishBodyCountsLegacyAndExactSuccessfulEvidence(t *testing.T) {
	state, w, path := evidenceTestTask(t)
	legacy := issueEvidenceArtifact{
		Version: 1, GeneratedAt: time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC),
		AttemptedCommands: []string{"pytest -q"}, SuccessfulCommands: []string{"pytest -q"},
	}
	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	call := t3.ToolCall{
		ID:         "exact-go-pass",
		Name:       "bash",
		Input:      json.RawMessage(`{"command":"go test ./..."}`),
		OutputText: "ok\texample.com/project\t0.1s\n[exit code: 0]",
	}
	if _, err := writeIssueEvidenceArtifact(state, w, t3.Result{ToolCalls: []t3.ToolCall{call}}); err != nil {
		t.Fatal(err)
	}
	evidence, err := loadPublishEvidence(state, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	body := publishBody(w, evidence, true)
	if !strings.Contains(body, "Successful zero-exit test commands: `2`") {
		t.Fatalf("publish body dropped the legacy successful command:\n%s", body)
	}
}

func TestTaskPublishRequiresYesAndIssueTask(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "offline-test-token")
	repo, state := coderTestRoot(t), coderTestRoot(t)
	t.Setenv("CODER_HOME", state)
	gitTest(t, repo, "init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "sample.txt"), []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "add", "sample.txt")
	gitTest(t, repo, "-c", "user.name=Coder Test", "-c", "user.email=coder@test.invalid", "commit", "-qm", "fixture")
	w, err := workspace.Prepare(t.Context(), repo, state, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Save(state); err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	if code := run(t.Context(), []string{"task", "publish", w.ID}, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "--yes") {
		t.Fatalf("missing --yes exit=%d stderr=%s", code, &stderr)
	}
	stderr.Reset()
	if code := run(t.Context(), []string{"task", "publish", w.ID, "--yes"}, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "created from a GitHub issue") {
		t.Fatalf("non-issue publish exit=%d stderr=%s", code, &stderr)
	}

	w.IssueURL = "https://github.com/acme/project/issues/7"
	w.IssueRepository = "acme/project"
	w.IssueNumber = 7
	w.IssueTitle = "Fix sample"
	if err := w.Save(state); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "remote", "add", "origin", "https://github.com/acme/project")
	gitTest(t, repo, "config", "remote.origin.pushurl", "https://evil.example/acme/project")
	stderr.Reset()
	if code := run(t.Context(), []string{"task", "publish", w.ID, "--yes"}, &stdout, &stderr); code != 1 || !strings.Contains(stderr.String(), "push URL") {
		t.Fatalf("unsafe push URL exit=%d stderr=%s", code, &stderr)
	}
}

func TestTaskPublishAdoptsInterruptedSamePatchBranch(t *testing.T) {
	root := coderTestRoot(t)
	seed := filepath.Join(root, "seed")
	remote := filepath.Join(root, "remote.git")
	repo := filepath.Join(root, "repo")
	state := coderTestRoot(t)
	t.Setenv("CODER_HOME", state)

	gitTest(t, root, "init", "-q", "-b", "main", seed)
	if err := os.WriteFile(filepath.Join(seed, "sample.txt"), []byte("broken\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, seed, "add", "sample.txt")
	gitTest(t, seed, "-c", "user.name=Coder Test", "-c", "user.email=coder@test.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")
	gitTest(t, root, "init", "-q", "--bare", remote)
	gitTest(t, root, "--git-dir", remote, "symbolic-ref", "HEAD", "refs/heads/main")
	gitTest(t, seed, "push", "-q", remote, "main:main")
	gitTest(t, root, "clone", "-q", remote, repo)
	gitTest(t, repo, "remote", "set-url", "origin", "https://github.com/acme/project")
	fileRemote := (&url.URL{Scheme: "file", Path: remote}).String()
	gitTest(t, repo, "config", "url."+fileRemote+".insteadOf", "https://github.com/acme/project")
	gitTest(t, repo, "config", "user.name", "Coder Test")
	gitTest(t, repo, "config", "user.email", "coder@test.invalid")

	w, err := workspace.Prepare(t.Context(), repo, state, false)
	if err != nil {
		t.Fatal(err)
	}
	w.Thread = w.ID
	w.IssueURL = "https://github.com/acme/project/issues/7"
	w.IssueRepository = "acme/project"
	w.IssueNumber = 7
	w.IssueTitle = "Fix sample"
	if err := w.Save(state); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(w.Path, "sample.txt"), []byte("fixed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	branch := defaultPublishBranch(w)
	artifact, err := workspace.WritePatchArtifact(t.Context(), state, w)
	if err != nil {
		t.Fatal(err)
	}
	patch, err := os.ReadFile(artifact.Path)
	if err != nil {
		t.Fatal(err)
	}
	// Force the interrupted attempt and retry onto different committer times.
	// Git timestamps have second precision; otherwise fast tests can accidentally
	// produce the same commit ID and skip the tree/message recovery comparison
	// that real cross-process retries exercise.
	t.Setenv("GIT_COMMITTER_DATE", "1700000000 +0000")
	interruptedCommit, cleanup, err := workspace.MaterializePatchCommit(t.Context(), w, string(patch), publishCommitMessage(w))
	if err != nil {
		t.Fatal(err)
	}
	if err := workspace.PushCommit(t.Context(), w, branch, interruptedCommit, ""); err != nil {
		t.Fatal(err)
	}
	if err := cleanup(); err != nil {
		t.Fatal(err)
	}

	var posts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		rw.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/project":
			_ = json.NewEncoder(rw).Encode(map[string]any{"default_branch": "main"})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/project/pulls":
			_ = json.NewEncoder(rw).Encode([]map[string]any{})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/acme/project/git/ref/heads/"):
			_ = json.NewEncoder(rw).Encode(map[string]any{"object": map[string]string{"sha": interruptedCommit}})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/project/pulls":
			posts.Add(1)
			rw.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(rw).Encode(map[string]any{
				"number": 34, "html_url": "https://github.com/acme/project/pull/34",
				"head": map[string]string{"sha": interruptedCommit},
			})
		default:
			http.NotFound(rw, r)
		}
	}))
	defer server.Close()
	oldClient := publishGitHubClient
	defer func() { publishGitHubClient = oldClient }()
	publishGitHubClient = func() codergithub.Client {
		return codergithub.Client{BaseURL: server.URL, Token: "offline-test-token"}
	}

	t.Setenv("GIT_COMMITTER_DATE", "1700000100 +0000")
	var stdout, stderr bytes.Buffer
	if code := run(t.Context(), []string{"task", "publish", w.ID, "--yes"}, &stdout, &stderr); code != 0 {
		t.Fatalf("recovery publish exit=%d stderr=%s", code, &stderr)
	}
	var out publishOutput
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &out); err != nil {
		t.Fatalf("recovery publish output %q: %v", &stdout, err)
	}
	if out.Commit != interruptedCommit || out.PullRequest != "https://github.com/acme/project/pull/34" || posts.Load() != 1 {
		t.Fatalf("recovery publish did not adopt interrupted commit: %+v posts=%d", out, posts.Load())
	}
	if got := gitTest(t, root, "--git-dir", remote, "rev-parse", "refs/heads/"+branch); got != interruptedCommit {
		t.Fatalf("remote branch moved during recovery: %s", got)
	}
}
