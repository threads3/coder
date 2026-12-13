package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	codergithub "github.com/threads3/coder/internal/github"
	"github.com/threads3/coder/internal/workspace"
)

func statusWorkspaceFixture(t *testing.T, state, issueRepository, publishedURL, publishedSHA string) workspace.Workspace {
	t.Helper()
	repo := coderTestRoot(t)
	gitTest(t, repo, "init", "-q")
	if err := os.WriteFile(repo+"/sample.txt", []byte("fixture\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	gitTest(t, repo, "add", "sample.txt")
	gitTest(t, repo, "-c", "user.name=Coder Test", "-c", "user.email=coder@test.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")
	w := workspace.Workspace{
		ID: "task-status", Repository: repo, Path: repo, Base: gitTest(t, repo, "rev-parse", "HEAD"), InPlace: true,
		IssueRepository: issueRepository, IssueURL: "https://github.com/" + issueRepository + "/issues/7",
		PublishedURL: publishedURL, PublishedCommit: publishedSHA,
	}
	task, err := workspace.TaskDir(state, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(task, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := w.Save(state); err != nil {
		t.Fatal(err)
	}
	return w
}

func TestTaskStatusReadsPublishedPullRequest(t *testing.T) {
	state := coderTestRoot(t)
	t.Setenv("CODER_HOME", state)
	const sha = "0123456789012345678901234567890123456789"
	statusWorkspaceFixture(t, state, "threads3/coder", "https://github.com/threads3/coder/pull/12", sha)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repos/threads3/coder/pulls/12":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number": 12, "title": "Fix cache", "html_url": "https://github.com/threads3/coder/pull/12",
				"state": "open", "head": map[string]string{"sha": sha},
			})
		case "/repos/threads3/coder/commits/" + sha + "/check-runs":
			_ = json.NewEncoder(w).Encode(map[string]any{"total_count": 2, "check_runs": []map[string]any{
				{"name": "verify", "status": "completed", "conclusion": "success"},
				{"name": "review", "status": "in_progress"},
			}})
		case "/repos/threads3/coder/pulls/12/reviews":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{"state": "APPROVED", "user": map[string]string{"login": "maintainer"}, "submitted_at": time.Now().UTC()},
				{"state": "CHANGES_REQUESTED", "body": "please cover the edge", "user": map[string]string{"login": "reviewer"}, "submitted_at": time.Now().UTC()},
			})
		case "/repos/threads3/coder/pulls/12/comments":
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"body": "inline feedback", "path": "cmd/coder/status.go", "line": 8,
				"created_at": time.Now().UTC(), "user": map[string]string{"login": "reviewer"},
			}})
		case "/repos/threads3/coder/issues/12/comments":
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"body": "conversation feedback", "created_at": time.Now().UTC(), "user": map[string]string{"login": "maintainer"},
			}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	oldClient := statusGitHubClient
	statusGitHubClient = func() codergithub.Client {
		return codergithub.Client{BaseURL: server.URL, Token: "offline-test-token"}
	}
	defer func() { statusGitHubClient = oldClient }()

	var stdout bytes.Buffer
	if err := manageTask(t.Context(), []string{"status", "task-status"}, &stdout, io.Discard); err != nil {
		t.Fatal(err)
	}
	var out taskStatusOutput
	if err := json.Unmarshal(stdout.Bytes(), &out); err != nil {
		t.Fatalf("invalid status JSON %q: %v", stdout.String(), err)
	}
	if !out.HeadMatchesPublishedCommit || out.CheckSummary.Passed != 1 || out.CheckSummary.Pending != 1 ||
		out.ReviewSummary.Approved != 1 || out.ReviewSummary.ChangesRequested != 1 ||
		len(out.PullRequestStatus.ReviewComments) != 1 || len(out.PullRequestStatus.IssueComments) != 1 {
		t.Fatalf("unexpected task status output: %+v", out)
	}
}

func TestTaskStatusRejectsCrossRepositoryMetadata(t *testing.T) {
	state := coderTestRoot(t)
	t.Setenv("CODER_HOME", state)
	statusWorkspaceFixture(t, state, "threads3/coder", "https://github.com/other/project/pull/12", "0123456789012345678901234567890123456789")
	var stdout bytes.Buffer
	err := manageTask(t.Context(), []string{"status", "task-status"}, &stdout, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("cross-repository status error %v", err)
	}
}
