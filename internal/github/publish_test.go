package github

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestParseRepositoryURL(t *testing.T) {
	for _, raw := range []string{
		"https://github.com/threads3/coder",
		"https://github.com/threads3/coder.git",
		"git@github.com:threads3/coder.git",
		"ssh://git@github.com/threads3/coder.git",
		"ssh://git@github.com:22/threads3/coder.git",
	} {
		ref, err := ParseRepositoryURL(raw)
		if err != nil {
			t.Errorf("%s: %v", raw, err)
			continue
		}
		if ref.Owner != "threads3" || ref.Repo != "coder" {
			t.Errorf("%s parsed as %+v", raw, ref)
		}
	}
	for _, raw := range []string{
		"https://evil.example/threads3/coder",
		"http://github.com/threads3/coder",
		"git@evil.example:threads3/coder",
		"https://github.com/threads3",
		"https://user:pass@github.com/threads3/coder",
		"ssh://git:pass@github.com/threads3/coder",
		"https://github.com/thread%2Fevil/coder",
		"ssh://git@github.com:2222/threads3/coder",
	} {
		if _, err := ParseRepositoryURL(raw); err == nil {
			t.Errorf("accepted unsafe remote %q", raw)
		}
	}
}

func TestPublishAPIRequests(t *testing.T) {
	var sawAuth string
	var createPayload map[string]any
	var headQuery string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/repos/threads3/coder":
			_ = json.NewEncoder(w).Encode(map[string]any{"default_branch": "main", "html_url": "https://github.com/threads3/coder"})
		case r.Method == http.MethodGet && r.URL.Path == "/repos/threads3/coder/pulls":
			headQuery = r.URL.Query().Get("head")
			_ = json.NewEncoder(w).Encode([]map[string]any{})
		case r.Method == http.MethodPost && r.URL.Path == "/repos/threads3/coder/pulls":
			if err := json.NewDecoder(r.Body).Decode(&createPayload); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"number": 12, "html_url": "https://github.com/threads3/coder/pull/12", "head": map[string]string{"sha": "0123456789012345678901234567890123456789"}})
		case r.Method == http.MethodGet && strings.HasPrefix(r.URL.EscapedPath(), "/repos/threads3/coder/git/ref/heads/"):
			if !strings.Contains(r.URL.EscapedPath(), "x%23y") {
				http.Error(w, "branch escaping lost", http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusNotFound)
			_ = json.NewEncoder(w).Encode(map[string]string{"message": "not found"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client := Client{BaseURL: server.URL, Token: "offline-test-token"}
	ref := RepositoryReference{Owner: "threads3", Repo: "coder"}
	repo, err := client.GetRepository(t.Context(), ref)
	if err != nil || repo.DefaultBranch != "main" {
		t.Fatalf("repository %+v error %v", repo, err)
	}
	_, found, err := client.FindOpenPullRequest(t.Context(), ref, "coder/issue-1-fix")
	if err != nil || found {
		t.Fatalf("find open PR found=%v error=%v", found, err)
	}
	if headQuery != "threads3:coder/issue-1-fix" {
		t.Fatalf("head query %q", headQuery)
	}
	pr, err := client.CreatePullRequest(t.Context(), ref, PullRequestInput{Title: "Fix #1", Head: "coder/issue-1-fix", Base: "main", Body: "body", Draft: true})
	if err != nil {
		t.Fatal(err)
	}
	if pr.Number != 12 || pr.HeadSHA == "" {
		t.Fatalf("pull request %+v", pr)
	}
	if createPayload["head"] != "coder/issue-1-fix" || createPayload["base"] != "main" || createPayload["draft"] != true {
		t.Fatalf("create payload %+v", createPayload)
	}
	_, exists, err := client.BranchHead(t.Context(), ref, "feature/x#y")
	if err != nil || exists {
		t.Fatalf("branch exists=%v error=%v", exists, err)
	}
	if sawAuth != "Bearer offline-test-token" {
		t.Fatalf("authorization header %q", sawAuth)
	}
}
