package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	codergithub "github.com/threads3/coder/internal/github"
	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/workspace"
)

func issueWatchTestLaunch() taskLaunchSettings {
	return taskLaunchSettings{Model: "openai:coder-fixture", ApprovalMode: "auto"}
}

func newIssueWatchTestService(t *testing.T, state string) *t3.Service {
	t.Helper()
	store, err := t3.OpenServiceStore(t3.ServiceStorePath(state))
	if err != nil {
		t.Fatal(err)
	}
	service, err := t3.NewService(t3.ServiceConfig{Store: store, DisableWorkers: true, Token: "control-token"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = service.Close() })
	return service
}

func newGitHubIssueFixture(t *testing.T, fetched *atomic.Int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/repos/threads3/coder/issues":
			if got := r.URL.Query().Get("labels"); got != "coder" {
				t.Errorf("label query = %q", got)
			}
			fmt.Fprint(w, `[
			  {"id":7007,"number":7,"title":"Fix cache","html_url":"https://github.com/threads3/coder/issues/7","state":"open","user":{"login":"reporter"},"created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-02T00:00:00Z","comments":0,"labels":[{"name":"coder"}]},
			  {"id":7008,"number":8,"title":"Review PR","html_url":"https://github.com/threads3/coder/pull/8","state":"open","user":{"login":"reporter"},"created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-02T00:00:00Z","comments":0,"pull_request":{}}
			]`)
		case r.URL.Path == "/repos/threads3/coder/issues/7":
			fetched.Add(1)
			fmt.Fprint(w, `{"id":7007,"number":7,"title":"Fix cache","body":"Race in cache","html_url":"https://github.com/threads3/coder/issues/7","state":"open","user":{"login":"reporter"},"created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-02T00:00:00Z","comments":0,"labels":[{"name":"coder"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
}

// TestServiceIssueWatchPollingDedupesAdmission proves the core hosted-intake
// loop without GitHub or a model provider: an enabled watch discovers only the
// open issue, fills the immutable issue snapshot into a remote provisioning
// row, and a repeated poll converges through the SQL dedupe key rather than
// allocating another task or refetching prompt content.
func TestServiceIssueWatchPollingDedupesAdmission(t *testing.T) {
	state := coderTestRoot(t)
	service := newIssueWatchTestService(t, state)
	var fetched atomic.Int32
	githubServer := newGitHubIssueFixture(t, &fetched)
	defer githubServer.Close()

	watch, err := validateServiceIssueWatchRequest(serviceIssueWatchRequest{
		Repo: "threads3/coder", Placement: "coder-exec-target",
	}, issueWatchTestLaunch())
	if err != nil {
		t.Fatal(err)
	}
	watch, err = service.CreateServiceIssueWatch(t.Context(), watch)
	if err != nil {
		t.Fatal(err)
	}
	client := codergithub.Client{BaseURL: githubServer.URL}
	if err := processServiceIssueWatches(t.Context(), service, client); err != nil {
		t.Fatal(err)
	}
	provisions, err := service.ListServiceProvisions(t.Context())
	if err != nil || len(provisions) != 1 {
		t.Fatalf("provisions after first poll = %+v, %v", provisions, err)
	}
	provision := provisions[0]
	if provision.State != t3.ServiceProvisionPending || provision.TargetPlacement != "coder-exec-target" {
		t.Fatalf("provision state = %+v", provision)
	}
	if provision.Spec.IssueNumber != 7 || provision.Spec.IssueRepository != "threads3/coder" || !strings.Contains(provision.Spec.Prompt, "Race in cache") {
		t.Fatalf("issue snapshot not admitted: %+v", provision.Spec)
	}
	intakes, err := service.ListServiceIssueIntakes(t.Context(), 10)
	if err != nil || len(intakes) != 1 || intakes[0].Task != provision.Task || intakes[0].WatchID != watch.ID {
		t.Fatalf("intake mapping = %+v, %v", intakes, err)
	}
	if got := fetched.Load(); got != 1 {
		t.Fatalf("full issue fetches after first poll = %d", got)
	}

	if err := processServiceIssueWatches(t.Context(), service, client); err != nil {
		t.Fatal(err)
	}
	provisions, err = service.ListServiceProvisions(t.Context())
	if err != nil || len(provisions) != 1 {
		t.Fatalf("provisions after repeated poll = %+v, %v", provisions, err)
	}
	if got := fetched.Load(); got != 1 {
		t.Fatalf("deduplicated issue was refetched; fetches = %d", got)
	}
	updated, err := service.ListServiceIssueWatches(t.Context())
	if err != nil || len(updated) != 1 || updated[0].LastPollAt.IsZero() || updated[0].Error != "" {
		t.Fatalf("watch poll metadata = %+v, %v", updated, err)
	}
}

// TestServiceIssueWatchAPI exercises the operator lifecycle through the real
// authenticated control plane. Delete intentionally requires pause because
// automation configuration is destructive operational intent, while dedupe
// rows remain durable evidence even after configuration removal.
func TestServiceIssueWatchAPI(t *testing.T) {
	state := coderTestRoot(t)
	service := newIssueWatchTestService(t, state)
	control := serviceControl{state: state, service: service, launch: issueWatchTestLaunch()}
	api := httptest.NewServer(control.handler("control-token", service.Handler()))
	defer api.Close()

	request := map[string]string{
		"repo": "threads3/coder", "placement": "coder-exec-target",
		"model": "openai:coder-fixture", "approval_mode": "auto",
	}
	if code, body := serviceControlRequest(t, api.Client(), "POST", api.URL+"/coder/v1/issue-watches", "", request); code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated create %d: %s", code, body)
	}
	code, body := serviceControlRequest(t, api.Client(), "POST", api.URL+"/coder/v1/issue-watches", "control-token", request)
	if code != http.StatusCreated {
		t.Fatalf("create watch %d: %s", code, body)
	}
	var created serviceIssueWatchResponse
	if err := json.Unmarshal(body, &created); err != nil {
		t.Fatal(err)
	}
	if created.Watch.ID == "" || created.Watch.Template.Source != "https://github.com/threads3/coder.git" || created.Watch.Label != "coder" {
		t.Fatalf("created watch = %+v", created.Watch)
	}
	if code, body := serviceControlRequest(t, api.Client(), "DELETE", api.URL+"/coder/v1/issue-watches/"+created.Watch.ID, "control-token", nil); code != http.StatusConflict {
		t.Fatalf("delete enabled watch %d: %s", code, body)
	}
	if code, body := serviceControlRequest(t, api.Client(), "POST", api.URL+"/coder/v1/issue-watches/"+created.Watch.ID+"/pause", "control-token", nil); code != http.StatusOK {
		t.Fatalf("pause watch %d: %s", code, body)
	}
	if code, body := serviceControlRequest(t, api.Client(), "DELETE", api.URL+"/coder/v1/issue-watches/"+created.Watch.ID, "control-token", nil); code != http.StatusOK {
		t.Fatalf("delete paused watch %d: %s", code, body)
	}
	code, body = serviceControlRequest(t, api.Client(), "GET", api.URL+"/coder/v1/issue-watches", "control-token", nil)
	if code != http.StatusOK || !strings.Contains(string(body), `"watches":[]`) {
		t.Fatalf("list after delete %d: %s", code, body)
	}
}

func TestServiceIssueWatchAPIRejectsMissingModel(t *testing.T) {
	state := coderTestRoot(t)
	service := newIssueWatchTestService(t, state)
	launch := issueWatchTestLaunch()
	launch.Model = ""
	control := serviceControl{state: state, service: service, launch: launch}
	api := httptest.NewServer(control.handler("control-token", service.Handler()))
	defer api.Close()
	code, body := serviceControlRequest(t, api.Client(), "POST", api.URL+"/coder/v1/issue-watches", "control-token", map[string]string{
		"repo": "threads3/coder", "placement": "coder-exec-target",
	})
	if code != http.StatusBadRequest || !strings.Contains(string(body), "model is required") {
		t.Fatalf("missing model create %d: %s", code, body)
	}
}

// TestValidateServiceIssueWatchRequiresRemotePlacement pins the v0 safety
// boundary: hosted untrusted issue input must target an explicitly advertised
// execution domain rather than silently executing wherever the control plane
// happens to run.
func TestValidateServiceIssueWatchRequiresRemotePlacement(t *testing.T) {
	if _, err := validateServiceIssueWatchRequest(serviceIssueWatchRequest{Repo: "threads3/coder"}, issueWatchTestLaunch()); err == nil || !strings.Contains(err.Error(), "placement") {
		t.Fatalf("missing placement error = %v", err)
	}
	if _, err := validateServiceIssueWatchRequest(serviceIssueWatchRequest{Repo: "https://github.com/threads3/coder", Placement: "coder-exec-target"}, issueWatchTestLaunch()); err == nil {
		t.Fatal("non owner/name repository accepted")
	}
	if _, err := validateServiceIssueWatchRequest(serviceIssueWatchRequest{Repo: "threads3/coder", Placement: "coder-exec-target", CloneURL: "https://token@github.com/threads3/coder.git"}, issueWatchTestLaunch()); err == nil || !strings.Contains(err.Error(), "credential") {
		t.Fatalf("credential-bearing clone URL error = %v", err)
	}
}

func TestValidateServiceIssueWatchRequiresModel(t *testing.T) {
	launch := issueWatchTestLaunch()
	launch.Model = ""
	if _, err := validateServiceIssueWatchRequest(serviceIssueWatchRequest{Repo: "threads3/coder", Placement: "coder-exec-target"}, launch); err == nil || !strings.Contains(err.Error(), "model") {
		t.Fatalf("missing model error = %v", err)
	}
}

// TestServiceIssueWatchCloneEndToEnd closes the hosted-intake loop offline:
// GitHub polling creates the dedupe/provisioning row, and the target worker
// materializes that exact row through the ordinary clone provisioning path.
// The test uses a file URL fixture so no GitHub credential or network access
// is required, while still exercising the same worker-side clone/mirror code.
func TestServiceIssueWatchCloneEndToEnd(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "offline-fixture")
	ctx := t.Context()
	root := coderTestRoot(t)
	repo := provisionTestRepo(t, root, "watch-origin")
	control, target, targetPlacement, targetState := provisionTestServices(t, root)
	var fetched atomic.Int32
	githubServer := newGitHubIssueFixture(t, &fetched)
	defer githubServer.Close()
	cloneURL := (&url.URL{Scheme: "file", Path: repo}).String()

	watch, err := validateServiceIssueWatchRequest(serviceIssueWatchRequest{
		Repo: "threads3/coder", Placement: targetPlacement, CloneURL: cloneURL,
	}, issueWatchTestLaunch())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := control.CreateServiceIssueWatch(ctx, watch); err != nil {
		t.Fatal(err)
	}
	if err := processServiceIssueWatches(ctx, control, codergithub.Client{BaseURL: githubServer.URL}); err != nil {
		t.Fatal(err)
	}
	provisions, err := control.ListServiceProvisions(ctx)
	if err != nil || len(provisions) != 1 {
		t.Fatalf("watch provisions = %+v, %v", provisions, err)
	}
	if err := processServiceProvisions(ctx, targetState, target, ""); err != nil {
		t.Fatal(err)
	}
	completed, err := control.ServiceProvision(ctx, provisions[0].Task)
	if err != nil || completed.State != t3.ServiceProvisionCompleted {
		t.Fatalf("completed watched provision = %+v, %v", completed, err)
	}
	item, err := workspace.Open(ctx, targetState, provisions[0].Task)
	if err != nil {
		t.Fatal(err)
	}
	if item.IssueNumber != 7 || item.IssueRepository != "threads3/coder" || item.IssueTitle != "Fix cache" {
		t.Fatalf("provisioned issue metadata = %+v", item)
	}
	content, err := os.ReadFile(filepath.Join(item.Path, "sample.txt"))
	if err != nil || string(content) != "provisioned\n" {
		t.Fatalf("watched clone content = %q, %v", content, err)
	}
}

// TestServiceIssueWatchReachesOlderIssueBehindDedupedNewer reproduces the
// starvation case that a capped discovery page cannot see: the newest 500
// matching issues are already admitted but remain open, and the 501st older
// issue must still reach the atomic intake boundary instead of being hidden
// behind them on every later poll.
func TestServiceIssueWatchReachesOlderIssueBehindDedupedNewer(t *testing.T) {
	state := coderTestRoot(t)
	service := newIssueWatchTestService(t, state)
	watch, err := validateServiceIssueWatchRequest(serviceIssueWatchRequest{
		Repo: "threads3/coder", Placement: "coder-exec-target",
	}, issueWatchTestLaunch())
	if err != nil {
		t.Fatal(err)
	}
	watch, err = service.CreateServiceIssueWatch(t.Context(), watch)
	if err != nil {
		t.Fatal(err)
	}
	spec := watch.Template
	spec.Prompt = "already admitted newer issue"
	for number := 2; number <= 501; number++ {
		task := fmt.Sprintf("task-prefill-%d", number)
		issueID := int64(1000 + number)
		intake := t3.ServiceIssueIntake{
			Key: t3.ServiceIssueIntakeKey(issueID), Owner: "threads3", Repo: "coder", Number: number, IssueID: issueID,
			WatchID: watch.ID, WatchRevision: watch.Revision, Task: task,
			IssueURL: fmt.Sprintf("https://github.com/threads3/coder/issues/%d", number), IssueTitle: "prefilled",
		}
		if _, created, err := service.StartRemoteServiceProvisionForIssue(t.Context(), task, watch.TargetPlacement, spec, intake); err != nil || !created {
			t.Fatalf("prefill %d created=%v err=%v", number, created, err)
		}
	}

	var detailFetches atomic.Int32
	githubServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/repos/threads3/coder/issues":
			page, _ := strconv.Atoi(r.URL.Query().Get("page"))
			start := (page - 1) * 100
			items := make([]map[string]any, 0, 100)
			for i := start; i < start+100 && i < 501; i++ {
				number := 501 - i
				items = append(items, map[string]any{
					"id": 1000 + number, "number": number, "title": "issue", "state": "open",
					"html_url":   fmt.Sprintf("https://github.com/threads3/coder/issues/%d", number),
					"user":       map[string]string{"login": "reporter"},
					"created_at": "2026-01-01T00:00:00Z", "updated_at": "2026-01-02T00:00:00Z",
				})
			}
			_ = json.NewEncoder(w).Encode(items)
		case r.URL.Path == "/repos/threads3/coder/issues/1":
			detailFetches.Add(1)
			fmt.Fprint(w, `{"id":1001,"number":1,"title":"Oldest","body":"fix oldest","html_url":"https://github.com/threads3/coder/issues/1","state":"open","user":{"login":"reporter"},"created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-02T00:00:00Z","comments":0,"labels":[{"name":"coder"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer githubServer.Close()

	if err := processServiceIssueWatches(t.Context(), service, codergithub.Client{BaseURL: githubServer.URL}); err != nil {
		t.Fatal(err)
	}
	provisions, err := service.ListServiceProvisions(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(provisions) != 501 {
		t.Fatalf("provisions after scan = %d, want 501", len(provisions))
	}
	oldest := false
	for _, provision := range provisions {
		if provision.Spec.IssueNumber == 1 {
			oldest = true
		}
	}
	if !oldest || detailFetches.Load() != 1 {
		t.Fatalf("oldest admitted=%v detail fetches=%d", oldest, detailFetches.Load())
	}
}

// TestServiceIssueWatchPollerUsesOverlapHighWater pins the in-memory rate
// optimization: a completed scan may use GitHub's inclusive `since` filter,
// but only after the first full scan has established durable dedupe coverage.
// Restarting the process intentionally discards this optimization and scans
// fully again rather than risking permanent omission.
func TestServiceIssueWatchPollerUsesOverlapHighWater(t *testing.T) {
	state := coderTestRoot(t)
	service := newIssueWatchTestService(t, state)
	watch, err := validateServiceIssueWatchRequest(serviceIssueWatchRequest{
		Repo: "threads3/coder", Placement: "coder-exec-target",
	}, issueWatchTestLaunch())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.CreateServiceIssueWatch(t.Context(), watch); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	sinceQueries := []string{}
	githubServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repos/threads3/coder/issues":
			mu.Lock()
			sinceQueries = append(sinceQueries, r.URL.Query().Get("since"))
			mu.Unlock()
			fmt.Fprint(w, `[{"id":7007,"number":7,"title":"Fix cache","html_url":"https://github.com/threads3/coder/issues/7","state":"open","user":{"login":"reporter"},"created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-02T00:00:00Z","comments":0}]`)
		case "/repos/threads3/coder/issues/7":
			fmt.Fprint(w, `{"id":7007,"number":7,"title":"Fix cache","body":"Race in cache","html_url":"https://github.com/threads3/coder/issues/7","state":"open","user":{"login":"reporter"},"created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-02T00:00:00Z","comments":0,"labels":[{"name":"coder"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer githubServer.Close()
	poller := newServiceIssueWatchPoller()
	client := codergithub.Client{BaseURL: githubServer.URL}
	if err := poller.process(t.Context(), service, client); err != nil {
		t.Fatal(err)
	}
	if err := poller.process(t.Context(), service, client); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if len(sinceQueries) != 2 || sinceQueries[0] != "" || sinceQueries[1] == "" {
		mu.Unlock()
		t.Fatalf("since queries = %v", sinceQueries)
	}
	mu.Unlock()
	scan := poller.scans[watch.ID]
	scan.lastFull = time.Now().Add(-2 * time.Hour)
	poller.scans[watch.ID] = scan
	if err := poller.process(t.Context(), service, client); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(sinceQueries) != 3 || sinceQueries[2] != "" {
		t.Fatalf("periodic full-scan since queries = %v", sinceQueries)
	}
}
