package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	codergithub "github.com/threads3/coder/internal/github"
)

const (
	// githubWebhookSecretEnv is intentionally separate from the operator bearer
	// token. GitHub must be able to sign webhook requests without gaining any
	// authority over the local control-plane API.
	githubWebhookSecretEnv = "CODER_GITHUB_WEBHOOK_SECRET"
	githubWebhookMaxBody   = 1 << 20
	githubWebhookWakeDepth = 32
)

// serviceIssueWebhookWake is only a scheduling hint. The repository identity
// selects which operator-configured watches deserve an immediate authoritative
// GitHub API poll; it is never treated as evidence about the issue itself.
type serviceIssueWebhookWake struct {
	Owner string
	Repo  string
	// Number is only a lookup hint copied from the authenticated webhook
	// envelope. It never authorizes intake by itself; the poller still fetches
	// authoritative issue state before applying the ordinary open/label/dedupe
	// admission gate. Zero means the payload had no usable number and requires
	// the normal repository scan fallback.
	Number int
}

// drainServiceIssueWebhookWakes coalesces identical deliveries already present
// in the bounded queue. It is deliberately non-blocking: the wake channel is a
// latency optimization, not a durable inbox, and the consumer must never wait
// for more webhook traffic while a mandatory periodic poll is pending.
func drainServiceIssueWebhookWakes(first serviceIssueWebhookWake, wake <-chan serviceIssueWebhookWake) []serviceIssueWebhookWake {
	type key struct {
		owner  string
		repo   string
		number int
	}
	seen := map[key]bool{{owner: first.Owner, repo: first.Repo, number: first.Number}: true}
	out := []serviceIssueWebhookWake{first}
	for {
		select {
		case next := <-wake:
			k := key{owner: next.Owner, repo: next.Repo, number: next.Number}
			if seen[k] {
				continue
			}
			seen[k] = true
			out = append(out, next)
		default:
			return out
		}
	}
}

// loadGitHubWebhookSecret resolves the optional webhook HMAC key without ever
// printing it. Environment and file configuration are mutually exclusive so an
// operator cannot accidentally rotate one source while the process silently
// continues using the other. File mode/ownership shape follows the service
// token boundary: the file must be regular and inaccessible to group/other.
func loadGitHubWebhookSecret(secretFile string) ([]byte, error) {
	envSecret := os.Getenv(githubWebhookSecretEnv)
	if secretFile != "" && envSecret != "" {
		return nil, errors.New("GitHub webhook secret must come from either the environment or a file, not both")
	}
	var raw []byte
	if secretFile != "" {
		abs, err := filepath.Abs(secretFile)
		if err != nil {
			return nil, err
		}
		info, err := os.Lstat(abs)
		if err != nil {
			return nil, fmt.Errorf("inspect GitHub webhook secret file: %w", err)
		}
		if !info.Mode().IsRegular() {
			return nil, fmt.Errorf("GitHub webhook secret file %q is not a regular file", abs)
		}
		if info.Mode().Perm()&0o077 != 0 {
			return nil, fmt.Errorf("GitHub webhook secret file %q must not be readable or writable by group/other users", abs)
		}
		if info.Size() > 4096 {
			return nil, errors.New("GitHub webhook secret file exceeds 4096 bytes")
		}
		raw, err = os.ReadFile(abs)
		if err != nil {
			return nil, fmt.Errorf("read GitHub webhook secret file: %w", err)
		}
		// Credential files conventionally end in one newline. Trimming only line
		// terminators preserves spaces if an operator deliberately uses them,
		// while still accepting the normal `printf secret > file` shape.
		raw = []byte(strings.TrimRight(string(raw), "\r\n"))
	} else if envSecret != "" {
		raw = []byte(envSecret)
	} else {
		return nil, nil
	}
	if len(raw) < 16 {
		return nil, errors.New("GitHub webhook secret must be at least 16 bytes")
	}
	if len(raw) > 4096 || !utf8.Valid(raw) || strings.IndexFunc(string(raw), func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
		return nil, errors.New("GitHub webhook secret must be bounded printable UTF-8")
	}
	return append([]byte(nil), raw...), nil
}

func validGitHubWebhookSignature(secret, body []byte, signature string) bool {
	if !strings.HasPrefix(signature, "sha256=") {
		return false
	}
	got, err := hex.DecodeString(strings.TrimPrefix(signature, "sha256="))
	if err != nil || len(got) != sha256.Size {
		return false
	}
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write(body)
	return hmac.Equal(got, mac.Sum(nil))
}

// githubWebhook authenticates GitHub's shared-secret signature and converts a
// valid issues event into a bounded in-memory wake. The handler deliberately
// performs no issue admission itself: even a correctly signed payload is only
// untrusted input until the normal poller rereads authoritative GitHub state.
func (c serviceControl) githubWebhook(w http.ResponseWriter, r *http.Request) {
	if len(c.githubWebhookSecret) == 0 {
		writeServiceError(w, http.StatusNotFound, errors.New("GitHub webhook endpoint is not configured"))
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, githubWebhookMaxBody))
	if err != nil {
		writeServiceError(w, http.StatusBadRequest, errors.New("read bounded GitHub webhook body"))
		return
	}
	if !validGitHubWebhookSignature(c.githubWebhookSecret, body, r.Header.Get("X-Hub-Signature-256")) {
		writeServiceError(w, http.StatusUnauthorized, errors.New("missing or invalid GitHub webhook signature"))
		return
	}
	if r.Header.Get("X-GitHub-Event") != "issues" {
		writeServiceJSON(w, http.StatusAccepted, map[string]any{
			"status": "ignored",
			"notice": "only GitHub issues events trigger coder issue intake",
		})
		return
	}
	var payload struct {
		Repository struct {
			FullName string `json:"full_name"`
		} `json:"repository"`
		Issue struct {
			Number int `json:"number"`
		} `json:"issue"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		writeServiceError(w, http.StatusBadRequest, errors.New("decode GitHub webhook repository identity"))
		return
	}
	owner, repo, err := codergithub.ParseRepositoryPath(payload.Repository.FullName)
	if err != nil {
		writeServiceError(w, http.StatusBadRequest, errors.New("GitHub webhook repository identity must use owner/name form"))
		return
	}
	queued := false
	if c.githubWebhookWake != nil {
		select {
		case c.githubWebhookWake <- serviceIssueWebhookWake{Owner: owner, Repo: repo, Number: payload.Issue.Number}:
			queued = true
		default:
		}
	}
	notice := "authoritative GitHub issue poll scheduled"
	if !queued {
		notice = "webhook wake queue is full or unavailable; periodic polling remains the correctness backstop"
	}
	writeServiceJSON(w, http.StatusAccepted, map[string]any{
		"status":     "accepted",
		"repository": owner + "/" + repo,
		"queued":     queued,
		"notice":     notice,
	})
}
