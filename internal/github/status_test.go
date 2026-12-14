package github

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestParsePullRequestURL(t *testing.T) {
	ref, err := ParsePullRequestURL("https://github.com/threads3/coder/pull/123")
	if err != nil {
		t.Fatal(err)
	}
	if ref.Owner != "threads3" || ref.Repo != "coder" || ref.Number != 123 {
		t.Fatalf("unexpected reference %+v", ref)
	}
	for _, raw := range []string{
		"http://github.com/threads3/coder/pull/123",
		"https://github.com/threads3/coder/issues/123",
		"https://github.com/threads3/coder/pull/123?comment=1",
		"https://github.com/threads3/coder/pull/0",
		"https://evil.example/threads3/coder/pull/123",
		"https://github.com/thread%2Fevil/coder/pull/123",
	} {
		if _, err := ParsePullRequestURL(raw); err == nil {
			t.Errorf("accepted invalid pull request URL %q", raw)
		}
	}
}

func TestCreateIssueCommentPostsExactBody(t *testing.T) {
	var sawAuth, sawBody string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/repos/threads3/coder/issues/12/comments" {
			http.Error(w, "wrong comment endpoint", http.StatusNotFound)
			return
		}
		sawAuth = r.Header.Get("Authorization")
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			t.Errorf("read request body: %v", err)
		}
		var input map[string]string
		if err := json.Unmarshal(raw, &input); err != nil {
			t.Errorf("decode request body: %v", err)
		}
		sawBody = input["body"]
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": 987, "body": input["body"], "html_url": "https://github.com/threads3/coder/pull/12#issuecomment-987",
			"created_at": time.Date(2026, 1, 6, 0, 0, 0, 0, time.UTC), "user": map[string]string{"login": "operator"},
		})
	}))
	defer server.Close()
	body := "Reviewer-facing note\n\n- exact markdown survives"
	comment, err := (Client{BaseURL: server.URL, Token: "offline-test-token"}).CreateIssueComment(t.Context(), Reference{Owner: "threads3", Repo: "coder", Number: 12}, body)
	if err != nil {
		t.Fatal(err)
	}
	if sawAuth != "Bearer offline-test-token" || sawBody != body {
		t.Fatalf("comment request lost auth or exact body auth=%q body=%q", sawAuth, sawBody)
	}
	if comment.ID != 987 || comment.HTMLURL != "https://github.com/threads3/coder/pull/12#issuecomment-987" || comment.Author != "operator" {
		t.Fatalf("unexpected comment response %+v", comment)
	}
}

func TestCreateIssueCommentRejectsEmptyBeforeRequest(t *testing.T) {
	var called atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called.Store(true)
	}))
	defer server.Close()
	if _, err := (Client{BaseURL: server.URL}).CreateIssueComment(t.Context(), Reference{Owner: "threads3", Repo: "coder", Number: 12}, " \n\t"); err == nil {
		t.Fatal("accepted empty issue comment body")
	}
	if called.Load() {
		t.Fatal("empty issue comment reached the HTTP transport")
	}
}

func TestCreateIssueCommentRejectsIncompleteResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 0, "html_url": ""})
	}))
	defer server.Close()
	if _, err := (Client{BaseURL: server.URL}).CreateIssueComment(t.Context(), Reference{Owner: "threads3", Repo: "coder", Number: 12}, "body"); err == nil {
		t.Fatal("accepted incomplete GitHub comment response")
	}
}

func TestGetPullRequestStatusUsesBoundedReadOnlyEndpoints(t *testing.T) {
	var sawAuth string
	var methods []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuth = r.Header.Get("Authorization")
		methods = append(methods, r.Method+" "+r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodGet {
			http.Error(w, "status must be read-only", http.StatusMethodNotAllowed)
			return
		}
		wantsBoundedPage := r.URL.Path != "/repos/threads3/coder/pulls/12"
		hasBoundedPage := r.URL.Query().Get("per_page") == "100"
		if hasBoundedPage != wantsBoundedPage {
			http.Error(w, "missing bounded page size", http.StatusBadRequest)
			return
		}
		switch r.URL.Path {
		case "/repos/threads3/coder/pulls/12":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number": 12, "title": "Fix cache", "html_url": "https://github.com/threads3/coder/pull/12",
				"state": "open", "draft": false, "merged": false,
				"created_at": time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), "updated_at": time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC),
				"head": map[string]string{"sha": "0123456789012345678901234567890123456789"},
			})
		case "/repos/threads3/coder/commits/0123456789012345678901234567890123456789/check-runs":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"total_count": 2,
				"check_runs": []map[string]any{
					{"name": "verify", "status": "completed", "conclusion": "success", "html_url": "check"},
					{"name": "review", "status": "in_progress", "html_url": "review-check"},
				},
			})
		case "/repos/threads3/coder/pulls/12/reviews":
			reviews := make([]map[string]any, 0, 25)
			for i := 0; i < 25; i++ {
				reviews = append(reviews, map[string]any{
					"state": "COMMENTED", "body": fmt.Sprintf("review-%02d", i), "html_url": "review",
					"submitted_at": time.Date(2026, 1, 3, i, 0, 0, 0, time.UTC), "user": map[string]string{"login": "reviewer"},
				})
			}
			_ = json.NewEncoder(w).Encode(reviews)
		case "/repos/threads3/coder/pulls/12/comments":
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"body": "inline", "html_url": "inline", "path": "cmd/coder/status.go", "line": 42,
				"created_at": time.Date(2026, 1, 4, 0, 0, 0, 0, time.UTC), "user": map[string]string{"login": "reviewer"},
			}})
		case "/repos/threads3/coder/issues/12/comments":
			_ = json.NewEncoder(w).Encode([]map[string]any{{
				"body": "conversation", "html_url": "conversation",
				"created_at": time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC), "user": map[string]string{"login": "maintainer"},
			}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	status, err := (Client{BaseURL: server.URL, Token: "offline-test-token"}).GetPullRequestStatus(t.Context(), Reference{Owner: "threads3", Repo: "coder", Number: 12})
	if err != nil {
		t.Fatal(err)
	}
	if sawAuth != "Bearer offline-test-token" {
		t.Fatalf("authorization header %q", sawAuth)
	}
	if status.HeadSHA != "0123456789012345678901234567890123456789" || len(status.Checks) != 2 {
		t.Fatalf("unexpected pull request status %+v", status)
	}
	if len(status.Reviews) != 20 || !status.ReviewsTruncated || status.Reviews[0].Body != "review-05" {
		t.Fatalf("latest bounded reviews incorrect: %+v", status.Reviews)
	}
	if len(status.ReviewComments) != 1 || status.ReviewComments[0].Path != "cmd/coder/status.go" || len(status.IssueComments) != 1 {
		t.Fatalf("feedback comments incorrect: %+v", status)
	}
	for _, method := range methods {
		if !strings.HasPrefix(method, http.MethodGet+" ") {
			t.Fatalf("status used a write method: %v", methods)
		}
	}
}

func TestGetPullRequestStatusFetchesLatestFeedbackPage(t *testing.T) {
	var requestPages []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		requestPages = append(requestPages, r.URL.String())
		if r.URL.Path == "/repos/threads3/coder/pulls/12" {
			_ = json.NewEncoder(w).Encode(map[string]any{"number": 12, "head": map[string]string{"sha": "0123456789012345678901234567890123456789"}})
			return
		}
		if r.URL.Path == "/repos/threads3/coder/commits/0123456789012345678901234567890123456789/check-runs" {
			_ = json.NewEncoder(w).Encode(map[string]any{"total_count": 0, "check_runs": []map[string]any{}})
			return
		}
		page := r.URL.Query().Get("page")
		if page == "" || page == "1" {
			lastURL := strings.Replace(r.URL.String(), "page=1", "page=2", 1)
			w.Header().Set("Link", `<`+lastURL+`>; rel="next", <`+lastURL+`>; rel="last"`)
		}
		body := "older"
		if page == "2" {
			body = "newest"
		}
		user := map[string]string{"login": "reviewer"}
		switch r.URL.Path {
		case "/repos/threads3/coder/pulls/12/reviews":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"state": "COMMENTED", "body": body, "submitted_at": time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC), "user": user}})
		case "/repos/threads3/coder/pulls/12/comments":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"body": body, "created_at": time.Date(2026, 1, 4, 0, 0, 0, 0, time.UTC), "user": user}})
		case "/repos/threads3/coder/issues/12/comments":
			_ = json.NewEncoder(w).Encode([]map[string]any{{"body": body, "created_at": time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC), "user": user}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	status, err := (Client{BaseURL: server.URL}).GetPullRequestStatus(t.Context(), Reference{Owner: "threads3", Repo: "coder", Number: 12})
	if err != nil {
		t.Fatal(err)
	}
	if len(status.Reviews) != 2 || len(status.ReviewComments) != 2 || len(status.IssueComments) != 2 ||
		status.Reviews[1].Body != "newest" || status.ReviewComments[1].Body != "newest" || status.IssueComments[1].Body != "newest" {
		t.Fatalf("status did not combine the latest feedback pages: %+v\nrequests: %v", status, requestPages)
	}
}

func TestGetPullRequestStatusMarksExactLatestWindowTruncated(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/repos/threads3/coder/pulls/12" {
			_ = json.NewEncoder(w).Encode(map[string]any{"number": 12, "head": map[string]string{"sha": "0123456789012345678901234567890123456789"}})
			return
		}
		if r.URL.Path == "/repos/threads3/coder/commits/0123456789012345678901234567890123456789/check-runs" {
			_ = json.NewEncoder(w).Encode(map[string]any{"total_count": 0, "check_runs": []map[string]any{}})
			return
		}
		page := r.URL.Query().Get("page")
		if page == "1" {
			lastURL := strings.Replace(r.URL.String(), "page=1", "page=2", 1)
			w.Header().Set("Link", `<`+lastURL+`>; rel="last"`)
		}
		count := 1
		body := "older"
		if page == "2" {
			count = statusRetainLimit
			body = "newest"
		}
		user := map[string]string{"login": "reviewer"}
		items := make([]map[string]any, 0, count)
		for i := 0; i < count; i++ {
			items = append(items, map[string]any{"state": "COMMENTED", "body": body, "submitted_at": time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC), "created_at": time.Date(2026, 1, 4, 0, 0, 0, 0, time.UTC), "user": user})
		}
		switch r.URL.Path {
		case "/repos/threads3/coder/pulls/12/reviews", "/repos/threads3/coder/pulls/12/comments", "/repos/threads3/coder/issues/12/comments":
			_ = json.NewEncoder(w).Encode(items)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	status, err := (Client{BaseURL: server.URL}).GetPullRequestStatus(t.Context(), Reference{Owner: "threads3", Repo: "coder", Number: 12})
	if err != nil {
		t.Fatal(err)
	}
	if len(status.Reviews) != statusRetainLimit || len(status.ReviewComments) != statusRetainLimit || len(status.IssueComments) != statusRetainLimit {
		t.Fatalf("status did not retain the latest feedback window: %+v", status)
	}
	if !status.ReviewsTruncated || !status.ReviewCommentsTruncated || !status.IssueCommentsTruncated {
		t.Fatalf("status hid older feedback without marking truncation: %+v", status)
	}
}
