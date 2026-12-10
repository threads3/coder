package github

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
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
