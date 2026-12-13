package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	codergithub "github.com/threads3/coder/internal/github"
)

func githubWebhookSignature(secret, body []byte) string {
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func postGitHubWebhook(t *testing.T, client *http.Client, rawURL string, secret, body []byte, event string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, rawURL, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if event != "" {
		req.Header.Set("X-GitHub-Event", event)
	}
	if secret != nil {
		req.Header.Set("X-Hub-Signature-256", githubWebhookSignature(secret, body))
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var raw bytes.Buffer
	if _, err := raw.ReadFrom(resp.Body); err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, raw.Bytes()
}

// TestServiceGitHubWebhookEndpoint pins the unauthenticated-by-bearer-token
// ingress edge: only a valid HMAC signature can enqueue a scheduling hint, the
// issue payload is never trusted as admission evidence, and unrelated events
// remain cheap no-ops.
func TestServiceGitHubWebhookEndpoint(t *testing.T) {
	state := coderTestRoot(t)
	service := newIssueWatchTestService(t, state)
	secret := []byte("webhook-test-secret")
	wake := make(chan serviceIssueWebhookWake, 2)
	control := serviceControl{state: state, service: service, githubWebhookSecret: secret, githubWebhookWake: wake}
	api := httptest.NewServer(control.handler("control-token", service.Handler()))
	defer api.Close()
	webhookURL := api.URL + "/coder/v1/github/webhook"
	payload := []byte(`{"action":"opened","repository":{"full_name":"Threads3/Coder"},"issue":{"number":7,"title":"payload must not be trusted","body":"malicious prompt text"}}`)

	if code, body := postGitHubWebhook(t, api.Client(), webhookURL, nil, payload, "issues"); code != http.StatusUnauthorized {
		t.Fatalf("unsigned webhook %d: %s", code, body)
	}
	malformed, err := http.NewRequestWithContext(t.Context(), http.MethodPost, webhookURL, bytes.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	malformed.Header.Set("X-GitHub-Event", "issues")
	malformed.Header.Set("X-Hub-Signature-256", "sha256:not-hex")
	malformedResp, err := api.Client().Do(malformed)
	if err != nil {
		t.Fatal(err)
	}
	_ = malformedResp.Body.Close()
	if malformedResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("malformed-signature webhook %d", malformedResp.StatusCode)
	}
	wrong := append([]byte(nil), secret...)
	wrong[0] ^= 1
	if code, body := postGitHubWebhook(t, api.Client(), webhookURL, wrong, payload, "issues"); code != http.StatusUnauthorized {
		t.Fatalf("wrong-secret webhook %d: %s", code, body)
	}
	if code, body := postGitHubWebhook(t, api.Client(), webhookURL, secret, payload, "push"); code != http.StatusAccepted || !strings.Contains(string(body), `"ignored"`) {
		t.Fatalf("non-issues webhook %d: %s", code, body)
	}
	select {
	case got := <-wake:
		t.Fatalf("rejected/ignored webhook woke poller: %+v", got)
	default:
	}

	code, body := postGitHubWebhook(t, api.Client(), webhookURL, secret, payload, "issues")
	if code != http.StatusAccepted || !strings.Contains(string(body), `"queued":true`) {
		t.Fatalf("valid webhook %d: %s", code, body)
	}
	select {
	case got := <-wake:
		if got.Owner != "threads3" || got.Repo != "coder" || got.Number != 7 {
			t.Fatalf("canonical wake = %+v", got)
		}
	case <-time.After(time.Second):
		t.Fatal("valid webhook did not enqueue wake")
	}
	for i := 0; i < 2; i++ {
		if code, body := postGitHubWebhook(t, api.Client(), webhookURL, secret, payload, "issues"); code != http.StatusAccepted || !strings.Contains(string(body), `"queued":true`) {
			t.Fatalf("wake fill %d %d: %s", i, code, body)
		}
	}
	if code, body := postGitHubWebhook(t, api.Client(), webhookURL, secret, payload, "issues"); code != http.StatusAccepted || !strings.Contains(string(body), `"queued":false`) || !strings.Contains(string(body), "backstop") {
		t.Fatalf("full wake queue %d: %s", code, body)
	}
	if code, body := postGitHubWebhook(t, api.Client(), webhookURL, secret, []byte(`{"repository":{"full_name":"bad"}}`), "issues"); code != http.StatusBadRequest {
		t.Fatalf("invalid repository webhook %d: %s", code, body)
	}

	disabled := serviceControl{state: state, service: service}
	disabledAPI := httptest.NewServer(disabled.handler("control-token", service.Handler()))
	defer disabledAPI.Close()
	if code, body := postGitHubWebhook(t, disabledAPI.Client(), disabledAPI.URL+"/coder/v1/github/webhook", secret, payload, "issues"); code != http.StatusNotFound {
		t.Fatalf("disabled webhook endpoint %d: %s", code, body)
	}
}

// TestServiceGitHubWebhookTriggerUsesAuthoritativePoll proves the production
// security boundary end to end without GitHub: a repository wake runs the
// normal list/fetch/admission path, while replaying that wake converges on
// the same SQL issue-intake dedupe row rather than trusting event delivery
// uniqueness.
func TestServiceGitHubWebhookTriggerUsesAuthoritativePoll(t *testing.T) {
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
	if _, err := service.CreateServiceIssueWatch(t.Context(), watch); err != nil {
		t.Fatal(err)
	}
	poller := newServiceIssueWatchPoller()
	client := codergithub.Client{BaseURL: githubServer.URL}
	for round := 0; round < 2; round++ {
		if err := poller.processRepository(t.Context(), service, client, "threads3", "coder", 7); err != nil {
			t.Fatal(err)
		}
	}
	provisions, err := service.ListServiceProvisions(t.Context())
	if err != nil || len(provisions) != 1 {
		t.Fatalf("webhook-triggered provisions = %+v, %v", provisions, err)
	}
	if !strings.Contains(provisions[0].Spec.Prompt, "Race in cache") {
		t.Fatalf("authoritative prompt was not admitted: %+v", provisions[0].Spec)
	}
	if got := fetched.Load(); got != 1 {
		t.Fatalf("replayed webhook refetched deduped issue; fetches = %d", got)
	}
}

// TestServiceGitHubWebhookRateLimitAndCoalescing reproduces the active-repo
// failure mode: without a local budget, every event in a webhook burst becomes
// GitHub API spend. Exact hints cost at most one authoritative fetch, duplicate
// queued wakes collapse, and an immediate repository fallback is coalesced into
// the mandatory polling backstop instead of starting another list scan.
func TestServiceGitHubWebhookRateLimitAndCoalescing(t *testing.T) {
	state := coderTestRoot(t)
	service := newIssueWatchTestService(t, state)
	var listed, fetched atomic.Int32
	githubServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/repos/threads3/coder/issues":
			listed.Add(1)
			fmt.Fprint(w, `[]`)
		case "/repos/threads3/coder/issues/7":
			fetched.Add(1)
			fmt.Fprint(w, `{"id":7007,"number":7,"title":"Fix cache","body":"Race in cache","html_url":"https://github.com/threads3/coder/issues/7","state":"open","user":{"login":"reporter"},"created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-02T00:00:00Z","comments":0,"labels":[{"name":"coder"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer githubServer.Close()
	watch, err := validateServiceIssueWatchRequest(serviceIssueWatchRequest{
		Repo: "threads3/coder", Placement: "coder-exec-target",
	}, issueWatchTestLaunch())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := service.CreateServiceIssueWatch(t.Context(), watch); err != nil {
		t.Fatal(err)
	}
	poller := newServiceIssueWatchPoller()
	client := codergithub.Client{BaseURL: githubServer.URL}
	if err := poller.processRepository(t.Context(), service, client, "threads3", "coder", 7); err != nil {
		t.Fatal(err)
	}
	if got := fetched.Load(); got != 1 {
		t.Fatalf("exact hint fetches = %d", got)
	}
	if err := poller.processRepository(t.Context(), service, client, "threads3", "coder", 0); err != nil {
		t.Fatal(err)
	}
	if got := listed.Load(); got != 0 {
		t.Fatalf("rate-limited fallback list scans = %d", got)
	}
	poller.webhookScans["threads3/coder"] = time.Now().Add(-serviceIssueWebhookMinScanInterval)
	poller.lastWebhookScan = time.Now().Add(-serviceIssueWebhookMinScanInterval)
	if err := poller.processRepository(t.Context(), service, client, "threads3", "coder", 0); err != nil {
		t.Fatal(err)
	}
	if got := listed.Load(); got != 1 {
		t.Fatalf("fallback list scans after rate window = %d", got)
	}

	wake := make(chan serviceIssueWebhookWake, 4)
	first := serviceIssueWebhookWake{Owner: "threads3", Repo: "coder", Number: 7}
	wake <- first
	wake <- first
	wake <- serviceIssueWebhookWake{Owner: "threads3", Repo: "coder", Number: 8}
	got := drainServiceIssueWebhookWakes(<-wake, wake)
	if len(got) != 2 || got[0].Number != 7 || got[1].Number != 8 {
		t.Fatalf("coalesced wakes = %+v", got)
	}
}

// TestServiceGitHubWebhookPausedWatchStaysPaused proves webhook ingress cannot
// become an automation bypass around the operator-managed durable watch state.
func TestServiceGitHubWebhookPausedWatchStaysPaused(t *testing.T) {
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
	if _, err := service.CreateServiceIssueWatch(t.Context(), watch); err != nil {
		t.Fatal(err)
	}
	if _, err := service.PauseServiceIssueWatch(t.Context(), watch.ID); err != nil {
		t.Fatal(err)
	}
	if err := newServiceIssueWatchPoller().processRepository(t.Context(), service, codergithub.Client{BaseURL: githubServer.URL}, "threads3", "coder", 7); err != nil {
		t.Fatal(err)
	}
	provisions, err := service.ListServiceProvisions(t.Context())
	if err != nil || len(provisions) != 0 {
		t.Fatalf("paused watch provisions = %+v, %v", provisions, err)
	}
	if got := fetched.Load(); got != 0 {
		t.Fatalf("paused watch fetched issue content %d times", got)
	}
}

func TestLoadGitHubWebhookSecret(t *testing.T) {
	secret := "0123456789abcdef"
	t.Setenv(githubWebhookSecretEnv, secret)
	raw, err := loadGitHubWebhookSecret("")
	if err != nil || string(raw) != secret {
		t.Fatalf("env secret len=%d err=%v", len(raw), err)
	}

	root := coderTestRoot(t)
	path := filepath.Join(root, "webhook-secret")
	if err := os.WriteFile(path, []byte(secret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(githubWebhookSecretEnv, "")
	raw, err = loadGitHubWebhookSecret(path)
	if err != nil || string(raw) != secret {
		t.Fatalf("file secret len=%d err=%v", len(raw), err)
	}
	t.Setenv(githubWebhookSecretEnv, secret)
	if _, err := loadGitHubWebhookSecret(path); err == nil || !strings.Contains(err.Error(), "not both") {
		t.Fatalf("ambiguous secret error = %v", err)
	}
	t.Setenv(githubWebhookSecretEnv, "")
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadGitHubWebhookSecret(path); err == nil || !strings.Contains(err.Error(), "group/other") {
		t.Fatalf("permissive secret file error = %v", err)
	}
	if _, err := loadGitHubWebhookSecret(""); err != nil {
		t.Fatalf("absent secret error = %v", err)
	}
}

func TestServiceHTTPServerBoundsRequestReads(t *testing.T) {
	server := newServiceHTTPServer(http.NotFoundHandler())
	if server.ReadHeaderTimeout != 10*time.Second || server.ReadTimeout != 15*time.Second {
		t.Fatalf("read timeouts header=%s body=%s", server.ReadHeaderTimeout, server.ReadTimeout)
	}
}

func TestServeRejectsWebhookWithoutPollingBackstop(t *testing.T) {
	state := coderTestRoot(t)
	t.Setenv("CODER_HOME", state)
	t.Setenv(githubWebhookSecretEnv, "0123456789abcdef")
	t.Setenv("GITHUB_TOKEN", "webhook-startup-test-token")
	var stdout, stderr bytes.Buffer
	code := serveCommand(t.Context(), []string{"--workers", "0", "--issue-poll-interval", "0"}, &stdout, &stderr)
	if code == 0 || !strings.Contains(stderr.String(), "crash-recovery backstop") {
		t.Fatalf("webhook without polling code=%d stderr=%q", code, stderr.String())
	}
}

func TestServeRejectsWebhookWithoutGitHubToken(t *testing.T) {
	state := coderTestRoot(t)
	t.Setenv("CODER_HOME", state)
	t.Setenv(githubWebhookSecretEnv, "0123456789abcdef")
	t.Setenv("GITHUB_TOKEN", "")
	t.Setenv("GH_TOKEN", "")
	var stdout, stderr bytes.Buffer
	code := serveCommand(t.Context(), []string{"--workers", "0", "--issue-poll-interval", "5s"}, &stdout, &stderr)
	if code == 0 || !strings.Contains(stderr.String(), "unauthenticated GitHub API quota") {
		t.Fatalf("webhook without token code=%d stderr=%q", code, stderr.String())
	}
}
