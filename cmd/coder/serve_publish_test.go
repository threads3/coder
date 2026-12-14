package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	codergithub "github.com/threads3/coder/internal/github"
	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/workspace"
)

func newServiceControlTestAPI(t *testing.T, state string) *httptest.Server {
	t.Helper()
	store, err := t3.OpenServiceStore(t3.ServiceStorePath(state))
	if err != nil {
		t.Fatal(err)
	}
	service, err := t3.NewService(t3.ServiceConfig{Store: store, DisableWorkers: true, Token: "control-token"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	control := serviceControl{state: state, service: service}
	api := httptest.NewServer(control.handler("control-token", service.Handler()))
	t.Cleanup(func() {
		api.Close()
		service.Close()
	})
	return api
}

func TestServicePublishAndStatusConsoleAPI(t *testing.T) {
	root := coderTestRoot(t)
	seed := filepath.Join(root, "seed")
	remote := filepath.Join(root, "remote.git")
	repo := filepath.Join(root, "repo")
	state := coderTestRoot(t)
	// Deliberately point CODER_HOME elsewhere: the service endpoint must use the
	// state root captured at service startup rather than resolving process env
	// again inside the shared CLI implementation.
	t.Setenv("CODER_HOME", coderTestRoot(t))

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
	// Publication materializes a real commit in the temporary worktree. Hosted
	// CI images intentionally have no operator identity, so the disposable clone
	// carries the same local test identity used by the CLI publish fixtures.
	gitTest(t, repo, "config", "user.name", "Coder Test")
	gitTest(t, repo, "config", "user.email", "coder@test.invalid")

	item, err := workspace.Prepare(t.Context(), repo, state, false)
	if err != nil {
		t.Fatal(err)
	}
	item.Thread = item.ID
	item.IssueURL = "https://github.com/acme/project/issues/7"
	item.IssueRepository = "acme/project"
	item.IssueNumber = 7
	item.IssueTitle = "Fix sample"
	if err := item.Save(state); err != nil {
		t.Fatal(err)
	}
	if _, err := writeIssueEvidenceArtifact(state, item, t3.Result{ToolCalls: []t3.ToolCall{successfulPytestCall()}}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(item.Path, "sample.txt"), []byte("fixed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeReviewedPatch := func() string {
		artifact, err := workspace.WritePatchArtifact(t.Context(), state, item)
		if err != nil {
			t.Fatal(err)
		}
		patch, err := os.ReadFile(artifact.Path)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(patch)
		return fmt.Sprintf("%x", sum)
	}
	reviewedPatchSHA := writeReviewedPatch()
	reviewedEvidence, err := loadPublishEvidence(state, item.ID)
	if err != nil {
		t.Fatal(err)
	}
	reviewedEvidenceSHA := reviewedEvidence.SHA256

	var createPosts atomic.Int32
	var commentPosts atomic.Int32
	var commentBody atomic.Value
	var pullRequestOpen atomic.Bool
	publishedHead := func() string {
		published, readErr := workspace.Open(context.Background(), state, item.ID)
		if readErr != nil {
			return ""
		}
		return published.PublishedCommit
	}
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
			_ = json.NewEncoder(rw).Encode([]map[string]any{{
				"number": 33, "html_url": "https://github.com/acme/project/pull/33", "draft": true,
				"head": map[string]string{"sha": publishedHead()}, "base": map[string]string{"ref": "main"},
			}})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/repos/acme/project/git/ref/heads/"):
			head := publishedHead()
			if head == "" {
				rw.WriteHeader(http.StatusNotFound)
				_ = json.NewEncoder(rw).Encode(map[string]string{"message": "not found"})
				return
			}
			_ = json.NewEncoder(rw).Encode(map[string]any{"object": map[string]string{"sha": head}})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/project/pulls":
			createPosts.Add(1)
			pullRequestOpen.Store(true)
			rw.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(rw).Encode(map[string]any{
				"number": 33, "html_url": "https://github.com/acme/project/pull/33", "draft": true,
				"head": map[string]string{"sha": "0000000000000000000000000000000000000000"},
				"base": map[string]string{"ref": "main"},
			})
		case r.Method == http.MethodPatch && r.URL.Path == "/repos/acme/project/pulls/33":
			_ = json.NewEncoder(rw).Encode(map[string]any{"number": 33, "html_url": "https://github.com/acme/project/pull/33"})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/project/pulls/33":
			published, readErr := workspace.Open(r.Context(), state, item.ID)
			head := ""
			if readErr == nil {
				head = published.PublishedCommit
			}
			_ = json.NewEncoder(rw).Encode(map[string]any{
				"number": 33, "title": "Fix sample", "html_url": "https://github.com/acme/project/pull/33",
				"state": "open", "draft": true, "head": map[string]string{"sha": head},
			})
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/check-runs"):
			_ = json.NewEncoder(rw).Encode(map[string]any{"total_count": 2, "check_runs": []map[string]any{
				{"name": "verify", "status": "completed", "conclusion": "success", "html_url": "https://github.com/acme/project/checks/1"},
				{"name": "review", "status": "in_progress"},
			}})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/project/pulls/33/reviews":
			_ = json.NewEncoder(rw).Encode([]map[string]any{{
				"state": "CHANGES_REQUESTED", "body": "please cover the edge", "html_url": "https://github.com/acme/project/pull/33#review",
				"user": map[string]string{"login": "reviewer"}, "submitted_at": time.Now().UTC(),
			}})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/project/pulls/33/comments":
			_ = json.NewEncoder(rw).Encode([]map[string]any{{
				"body": "inline feedback", "path": "sample.txt", "line": 1, "html_url": "https://github.com/acme/project/pull/33#comment",
				"created_at": time.Now().UTC(), "user": map[string]string{"login": "reviewer"},
			}})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/acme/project/issues/33/comments":
			comments := []map[string]any{}
			if body, ok := commentBody.Load().(string); ok && body != "" {
				comments = append(comments, map[string]any{
					"body": body, "html_url": "https://github.com/acme/project/pull/33#issuecomment-77",
					"created_at": time.Now().UTC(), "user": map[string]string{"login": "operator"},
				})
			}
			_ = json.NewEncoder(rw).Encode(comments)
		case r.Method == http.MethodPost && r.URL.Path == "/repos/acme/project/issues/33/comments":
			commentPosts.Add(1)
			var input struct {
				Body string `json:"body"`
			}
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
				rw.WriteHeader(http.StatusBadRequest)
				return
			}
			commentBody.Store(input.Body)
			rw.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(rw).Encode(map[string]any{
				"id": 77, "body": input.Body, "html_url": "https://github.com/acme/project/pull/33#issuecomment-77",
				"created_at": time.Now().UTC(), "user": map[string]string{"login": "operator"},
			})
		default:
			http.NotFound(rw, r)
		}
	}))
	defer server.Close()
	oldPublishClient := publishGitHubClient
	oldStatusClient := statusGitHubClient
	oldCommentClient := publicationCommentGitHubClient
	publishGitHubClient = func() codergithub.Client {
		return codergithub.Client{BaseURL: server.URL, Token: "offline-test-token"}
	}
	statusGitHubClient = func() codergithub.Client {
		return codergithub.Client{BaseURL: server.URL, Token: "offline-test-token"}
	}
	publicationCommentGitHubClient = func() codergithub.Client {
		return codergithub.Client{BaseURL: server.URL, Token: "offline-test-token"}
	}
	defer func() {
		publishGitHubClient = oldPublishClient
		statusGitHubClient = oldStatusClient
		publicationCommentGitHubClient = oldCommentClient
	}()

	api := newServiceControlTestAPI(t, state)
	publishURL := api.URL + "/coder/v1/tasks/" + url.PathEscape(item.ID) + "/publish"
	if code, body := serviceControlRequest(t, api.Client(), "POST", publishURL, "", map[string]any{"confirm": true}); code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated publish %d: %s", code, body)
	}
	if code, body := serviceControlRequest(t, api.Client(), "POST", publishURL, "control-token", map[string]any{"draft": true}); code != http.StatusBadRequest {
		t.Fatalf("unconfirmed publish %d: %s", code, body)
	}
	if createPosts.Load() != 0 {
		t.Fatalf("unconfirmed publish reached GitHub")
	}

	code, body := serviceControlRequest(t, api.Client(), "POST", publishURL, "control-token", map[string]any{"confirm": true})
	if code != http.StatusBadRequest || !bytes.Contains(body, []byte("reviewed patch")) {
		t.Fatalf("digestless publish %d: %s", code, body)
	}
	code, body = serviceControlRequest(t, api.Client(), "POST", publishURL, "control-token", map[string]any{"confirm": true, "reviewed_patch_sha256": "not-hex"})
	if code != http.StatusBadRequest {
		t.Fatalf("malformed digest publish %d: %s", code, body)
	}
	if createPosts.Load() != 0 {
		t.Fatalf("invalid publish input reached GitHub")
	}

	code, body = serviceControlRequest(t, api.Client(), "POST", publishURL, "control-token", map[string]any{"confirm": true, "reviewed_patch_sha256": reviewedPatchSHA, "reviewed_evidence_sha256": strings.Repeat("0", 64)})
	if code != http.StatusConflict || !bytes.Contains(body, []byte("evidence digest mismatch")) {
		t.Fatalf("stale reviewed evidence digest publish %d: %s", code, body)
	}
	if createPosts.Load() != 0 {
		t.Fatalf("stale reviewed evidence digest reached GitHub")
	}

	// Omitting evidence must not be a bypass when a valid evidence artifact
	// exists. This is the server-side boundary behind the console control state:
	// even a stale or programmatically invoked browser action cannot publish
	// patch bytes while leaving their accompanying evidence unreviewed.
	code, body = serviceControlRequest(t, api.Client(), "POST", publishURL, "control-token", map[string]any{"confirm": true, "reviewed_patch_sha256": reviewedPatchSHA})
	if code != http.StatusConflict || !bytes.Contains(body, []byte("reviewed evidence digest is required")) {
		t.Fatalf("evidence-digestless publish %d: %s", code, body)
	}
	if createPosts.Load() != 0 {
		t.Fatalf("missing reviewed evidence digest reached GitHub")
	}

	// Change the worktree after the digest was captured. The service must
	// materialize the current patch, detect that it is not what the reviewer
	// loaded, and stop before any GitHub mutation.
	if err := os.WriteFile(filepath.Join(item.Path, "sample.txt"), []byte("changed after review\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	code, body = serviceControlRequest(t, api.Client(), "POST", publishURL, "control-token", map[string]any{"confirm": true, "draft": true, "reviewed_patch_sha256": reviewedPatchSHA, "reviewed_evidence_sha256": reviewedEvidenceSHA})
	if code != http.StatusConflict || !bytes.Contains(body, []byte("digest mismatch")) {
		t.Fatalf("stale reviewed digest publish %d: %s", code, body)
	}
	if createPosts.Load() != 0 {
		t.Fatalf("stale reviewed digest reached GitHub")
	}
	reviewedPatchSHA = writeReviewedPatch()

	code, body = serviceControlRequest(t, api.Client(), "POST", publishURL, "control-token", map[string]any{"confirm": true, "draft": true, "reviewed_patch_sha256": reviewedPatchSHA, "reviewed_evidence_sha256": reviewedEvidenceSHA})
	if code != http.StatusOK {
		t.Fatalf("publish %d: %s", code, body)
	}
	var published servicePublishResponse
	if err := json.Unmarshal(body, &published); err != nil {
		t.Fatalf("publish response JSON %q: %v", body, err)
	}
	if published.PullRequest != "https://github.com/acme/project/pull/33" || published.Commit == "" || !published.Draft {
		t.Fatalf("unexpected publish response %+v", published)
	}
	if published.Evidence == nil || published.Evidence.SuccessfulCommands != 1 || published.Evidence.SHA256 == "" {
		t.Fatalf("publish response lost evidence digest/counts: %+v", published)
	}
	if bytes.Contains(body, []byte(filepath.Join(state, "tasks"))) || bytes.Contains(body, []byte("evidence.json")) {
		t.Fatalf("service publish response leaked local artifact path or filename: %s", body)
	}
	if createPosts.Load() != 1 {
		t.Fatalf("GitHub create count %d", createPosts.Load())
	}

	code, body = serviceControlRequest(t, api.Client(), "POST", publishURL, "control-token", map[string]any{"confirm": true, "reviewed_patch_sha256": reviewedPatchSHA, "reviewed_evidence_sha256": reviewedEvidenceSHA})
	if code != http.StatusOK {
		t.Fatalf("idempotent publish retry %d: %s", code, body)
	}
	var retry servicePublishResponse
	if err := json.Unmarshal(body, &retry); err != nil {
		t.Fatal(err)
	}
	if !retry.AlreadyExists || retry.PullRequest != published.PullRequest || createPosts.Load() != 1 {
		t.Fatalf("publish retry duplicated outward work: %+v createPosts=%d", retry, createPosts.Load())
	}

	code, body = serviceControlRequest(t, api.Client(), "GET", api.URL+"/coder/v1/tasks/"+url.PathEscape(item.ID)+"/publication", "control-token", nil)
	if code != http.StatusOK {
		t.Fatalf("publication metadata %d: %s", code, body)
	}
	var publication servicePublicationResponse
	if err := json.Unmarshal(body, &publication); err != nil {
		t.Fatal(err)
	}
	if publication.PublishedURL != published.PullRequest || publication.PublishedCommit != published.Commit || !publication.CanPublish {
		t.Fatalf("unexpected publication metadata %+v", publication)
	}

	if err := os.WriteFile(filepath.Join(item.Path, "sample.txt"), []byte("updated after review\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reviewedPatchSHA = writeReviewedPatch()
	code, body = serviceControlRequest(t, api.Client(), "POST", publishURL, "control-token", map[string]any{"confirm": true, "update": true, "reviewed_patch_sha256": reviewedPatchSHA, "reviewed_evidence_sha256": reviewedEvidenceSHA})
	if code != http.StatusOK {
		t.Fatalf("publish update %d: %s", code, body)
	}
	var update servicePublishResponse
	if err := json.Unmarshal(body, &update); err != nil {
		t.Fatal(err)
	}
	if !update.Updated || update.PullRequest != published.PullRequest || update.Commit == "" || update.Commit == published.Commit {
		t.Fatalf("unexpected publish update response %+v", update)
	}
	if got := gitTest(t, root, "--git-dir", remote, "rev-parse", "refs/heads/"+update.Branch); got != update.Commit {
		t.Fatalf("updated remote branch head %s, want %s", got, update.Commit)
	}
	published = update

	code, body = serviceControlRequest(t, api.Client(), "GET", api.URL+"/coder/v1/tasks/"+url.PathEscape(item.ID)+"/publication/status", "control-token", nil)
	if code != http.StatusOK {
		t.Fatalf("publication status %d: %s", code, body)
	}
	var status taskStatusOutput
	if err := json.Unmarshal(body, &status); err != nil {
		t.Fatal(err)
	}
	if !status.HeadMatchesPublishedCommit || status.CheckSummary.Passed != 1 || status.CheckSummary.Pending != 1 ||
		status.ReviewSummary.ChangesRequested != 1 || len(status.PullRequestStatus.ReviewComments) != 1 {
		t.Fatalf("unexpected service publication status %+v", status)
	}

	commentURL := api.URL + "/coder/v1/tasks/" + url.PathEscape(item.ID) + "/publication/comment"
	if code, body := serviceControlRequest(t, api.Client(), "POST", commentURL, "", map[string]any{"confirm": true, "body": "unauthenticated"}); code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated publication comment %d: %s", code, body)
	}
	if code, body := serviceControlRequest(t, api.Client(), "POST", commentURL, "control-token", map[string]any{"body": "unconfirmed"}); code != http.StatusBadRequest {
		t.Fatalf("unconfirmed publication comment %d: %s", code, body)
	}
	if code, body := serviceControlRequest(t, api.Client(), "POST", commentURL, "control-token", map[string]any{"confirm": true, "body": " \n\t"}); code != http.StatusBadRequest {
		t.Fatalf("empty publication comment %d: %s", code, body)
	}
	malformedJSON := []byte(`{"confirm":true,"body":"bad`)
	malformedJSON = append(malformedJSON, 0xff)
	malformedJSON = append(malformedJSON, '"', '}')
	malformedReq, err := http.NewRequestWithContext(t.Context(), http.MethodPost, commentURL, bytes.NewReader(malformedJSON))
	if err != nil {
		t.Fatal(err)
	}
	malformedReq.Header.Set("Content-Type", "application/json")
	malformedReq.Header.Set("Authorization", "Bearer control-token")
	malformedResp, err := api.Client().Do(malformedReq)
	if err != nil {
		t.Fatal(err)
	}
	malformedBody, err := io.ReadAll(malformedResp.Body)
	_ = malformedResp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if malformedResp.StatusCode != http.StatusBadRequest || !bytes.Contains(malformedBody, []byte("valid UTF-8")) {
		t.Fatalf("malformed UTF-8 publication comment %d: %s", malformedResp.StatusCode, malformedBody)
	}
	if commentPosts.Load() != 0 {
		t.Fatalf("invalid publication comments reached GitHub")
	}
	commentText := "Validation is green.\n\n- exact operator markdown\n- no automatic model text"
	code, body = serviceControlRequest(t, api.Client(), "POST", commentURL, "control-token", map[string]any{"confirm": true, "body": commentText})
	if code != http.StatusOK {
		t.Fatalf("publication comment %d: %s", code, body)
	}
	var comment servicePublicationCommentResponse
	if err := json.Unmarshal(body, &comment); err != nil {
		t.Fatal(err)
	}
	if comment.CommentID != 77 || comment.HTMLURL != "https://github.com/acme/project/pull/33#issuecomment-77" || commentPosts.Load() != 1 {
		t.Fatalf("unexpected publication comment response %+v posts=%d", comment, commentPosts.Load())
	}
	if got, _ := commentBody.Load().(string); got != commentText {
		t.Fatalf("GitHub comment body %q, want exact %q", got, commentText)
	}

	code, body = serviceControlRequest(t, api.Client(), "GET", api.URL+"/coder/v1/tasks/"+url.PathEscape(item.ID)+"/publication/status", "control-token", nil)
	if code != http.StatusOK {
		t.Fatalf("publication status after comment %d: %s", code, body)
	}
	if err := json.Unmarshal(body, &status); err != nil {
		t.Fatal(err)
	}
	if len(status.PullRequestStatus.IssueComments) != 1 || status.PullRequestStatus.IssueComments[0].Body != commentText {
		t.Fatalf("posted comment missing from refreshed status %+v", status.PullRequestStatus.IssueComments)
	}
}
