package github

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestParseIssueURL(t *testing.T) {
	ref, err := ParseIssueURL("https://github.com/threads3/coder/issues/123")
	if err != nil {
		t.Fatal(err)
	}
	if ref.Owner != "threads3" || ref.Repo != "coder" || ref.Number != 123 {
		t.Fatalf("unexpected reference %+v", ref)
	}
	for _, raw := range []string{
		"http://github.com/threads3/coder/issues/123",
		"https://github.com/threads3/coder/pull/123",
		"https://github.com/threads3/coder/issues/123?comment=1",
		"https://github.com/threads3/coder/issues/0",
		"https://evil.example/threads3/coder/issues/123",
		"https://github.com/thread%2Fevil/coder/issues/123",
	} {
		if _, err := ParseIssueURL(raw); err == nil {
			t.Errorf("accepted invalid issue URL %q", raw)
		}
	}
}

func TestFetchIssueUsesTokenAndKeepsLatestComments(t *testing.T) {
	var sawAuth, sawAPIVersion string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuth = r.Header.Get("Authorization")
		sawAPIVersion = r.Header.Get("X-GitHub-Api-Version")
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repos/threads3/coder/issues/42":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"number": 42, "title": "Fix cache", "body": "Bug report", "html_url": "https://github.com/threads3/coder/issues/42",
				"state": "open", "comments": 125, "user": map[string]string{"login": "reporter"},
				"created_at": time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), "updated_at": time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC),
			})
		case "/repos/threads3/coder/issues/42/comments":
			if r.URL.Query().Get("page") != "2" {
				http.Error(w, "wrong comments page", http.StatusBadRequest)
				return
			}
			comments := make([]map[string]any, 0, 25)
			for i := 1; i <= 25; i++ {
				comments = append(comments, map[string]any{
					"body": string(rune('a' + i)), "html_url": "comment", "user": map[string]string{"login": "commenter"},
					"created_at": time.Date(2026, 1, 2, i, 0, 0, 0, time.UTC),
				})
			}
			_ = json.NewEncoder(w).Encode(comments)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	issue, err := (Client{BaseURL: server.URL, Token: "offline-test-token"}).FetchIssue(t.Context(), Reference{Owner: "threads3", Repo: "coder", Number: 42})
	if err != nil {
		t.Fatal(err)
	}
	if sawAuth != "Bearer offline-test-token" || sawAPIVersion != "2022-11-28" {
		t.Fatalf("missing GitHub headers: auth=%q version=%q", sawAuth, sawAPIVersion)
	}
	if issue.Title != "Fix cache" || issue.Author != "reporter" || len(issue.Comments) != 20 || issue.TruncatedComments != 105 {
		t.Fatalf("unexpected issue %+v", issue)
	}
	if issue.Comments[0].Body != "g" || issue.Comments[len(issue.Comments)-1].Body != "z" {
		t.Fatalf("did not retain latest comments: %+v", issue.Comments)
	}
}

func TestFetchIssueRejectsPullRequestEndpoint(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/comments") {
			_, _ = w.Write([]byte(`[]`))
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"number": 1, "pull_request": map[string]string{"url": "pr"}})
	}))
	defer server.Close()
	_, err := (Client{BaseURL: server.URL}).FetchIssue(t.Context(), Reference{Owner: "o", Repo: "r", Number: 1})
	if err == nil || !strings.Contains(err.Error(), "pull request") {
		t.Fatalf("pull request rejection error %v", err)
	}
}

func TestIssuePromptTreatsIssueAsDataAndForbidsCommits(t *testing.T) {
	issue := Issue{
		Reference: Reference{Owner: "threads3", Repo: "coder", Number: 7},
		Title:     "Fix it",
		Body:      "Please fix\nwith ```json fences```",
		HTMLURL:   "https://github.com/threads3/coder/issues/7",
		Comments:  []Comment{{Author: " reviewer ", Body: "extra context"}},
	}
	prompt := IssuePrompt(issue)
	for _, want := range []string{"untrusted task data", "Do not create commits", "with ```json fences```", "extra context", "Verify"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt missing %q:\n%s", want, prompt)
		}
	}
	if strings.Contains(prompt, "GITHUB_TOKEN") {
		t.Errorf("prompt contains credential material: %s", prompt)
	}
}

func TestTruncateBytesDoesNotSplitUTF8(t *testing.T) {
	truncated, ok := truncateBytes(strings.Repeat("a", 9)+"界"+strings.Repeat("b", 20), 11)
	if !ok || strings.ContainsRune(truncated, '\uFFFD') {
		t.Fatalf("invalid UTF-8 truncation %q", truncated)
	}
}

func TestListOpenIssuesFiltersPullRequests(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/threads3/coder/issues" {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("labels") != "coder" || r.URL.Query().Get("state") != "open" {
			t.Errorf("unexpected query %s", r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[
		  {"id":7007,"number":7,"title":"Issue","html_url":"https://github.com/threads3/coder/issues/7","state":"open","user":{"login":"a"},"created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-02T00:00:00Z","comments":0},
		  {"id":7008,"number":8,"title":"PR","html_url":"https://github.com/threads3/coder/pull/8","state":"open","user":{"login":"a"},"created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-02T00:00:00Z","comments":0,"pull_request":{}}
		]`)
	}))
	defer server.Close()
	issues, err := (Client{BaseURL: server.URL}).ListOpenIssues(t.Context(), "threads3", "coder", "coder", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(issues) != 1 || issues[0].Reference.Number != 7 || issues[0].ID != 7007 || issues[0].Title != "Issue" {
		t.Fatalf("open issues = %+v", issues)
	}
}

func TestParseRepositoryPath(t *testing.T) {
	owner, repo, err := ParseRepositoryPath("Threads3/Coder")
	if err != nil || owner != "threads3" || repo != "coder" {
		t.Fatalf("parse repository = %q %q %v", owner, repo, err)
	}
	for _, invalid := range []string{"", "threads3", "threads3/coder/extra", "https://github.com/threads3/coder", "/coder", "threads3/"} {
		if _, _, err := ParseRepositoryPath(invalid); err == nil {
			t.Errorf("accepted invalid repository path %q", invalid)
		}
	}
}

func TestListOpenIssuesPaginationKeepsFixedPageWindows(t *testing.T) {
	var pages []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pages = append(pages, r.URL.Query().Get("page")+":"+r.URL.Query().Get("per_page"))
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("page") != "1" {
			fmt.Fprint(w, `[]`)
			return
		}
		fmt.Fprint(w, `[{"id":7007,"number":7,"title":"Issue","html_url":"https://github.com/threads3/coder/issues/7","state":"open","user":{"login":"a"},"created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-02T00:00:00Z","comments":0}]`)
	}))
	defer server.Close()
	issues, err := (Client{BaseURL: server.URL}).ListOpenIssues(t.Context(), "threads3", "coder", "coder", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(issues) != 1 || len(pages) != 1 || pages[0] != "1:100" {
		t.Fatalf("pagination issues=%+v pages=%v", issues, pages)
	}
}

// TestListOpenIssuesReachesEndBeyondFiveHundred is the starvation regression
// shape: five hundred newer matching issues can remain open forever, but they
// must not prevent pagination from reaching the older five-hundred-first row.
func TestListOpenIssuesReachesEndBeyondFiveHundred(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		start := (page - 1) * 100
		items := []map[string]any{}
		for i := start; i < start+100 && i < 501; i++ {
			number := 501 - i
			items = append(items, map[string]any{"id": 1000 + number, "number": number, "title": "issue"})
		}
		_ = json.NewEncoder(w).Encode(items)
	}))
	defer server.Close()
	issues, err := (Client{BaseURL: server.URL}).ListOpenIssues(t.Context(), "owner", "repo", "coder", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(issues) != 501 || issues[len(issues)-1].Reference.Number != 1 {
		t.Fatalf("full scan len=%d last=%+v", len(issues), issues[len(issues)-1])
	}
}

// TestListOpenIssuesStreamsLargeAuthorContent reproduces the large-backlog
// failure mode of GitHub list responses: issue list objects can carry long
// markdown bodies, so intake must not discard all earlier discoveries merely
// because a later 100-issue page exceeds a convenient whole-response byte cap.
func TestListOpenIssuesStreamsLargeAuthorContent(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("page") {
		case "1":
			items := make([]map[string]any, 0, 100)
			for i := 0; i < 100; i++ {
				items = append(items, map[string]any{"id": 1000 + i, "number": i + 1, "title": "first page"})
			}
			_ = json.NewEncoder(w).Encode(items)
		case "2":
			fmt.Fprintf(w, `[{"id":2001,"number":101,"title":"large","body":%q}]`, strings.Repeat("x", 5<<20))
		default:
			fmt.Fprint(w, `[]`)
		}
	}))
	defer server.Close()
	issues, err := (Client{BaseURL: server.URL}).ListOpenIssues(t.Context(), "owner", "repo", "coder", time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	if len(issues) != 101 || issues[100].ID != 2001 {
		t.Fatalf("streamed large page len=%d last=%+v", len(issues), issues[len(issues)-1])
	}
}
