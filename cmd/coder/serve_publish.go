package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/threads3/coder/internal/workspace"
)

// servicePublishTimeout bounds one outward publication attempt. The operation
// intentionally does not use the browser request context: publication is
// crash/idempotence safe, and a disconnected operator must be able to refresh
// and retry rather than have client teardown decide which external write was
// interrupted. The timeout is an operational bound, not a correctness rule.
const servicePublishTimeout = 5 * time.Minute

type servicePublishRequest struct {
	Confirm                bool   `json:"confirm"`
	Draft                  bool   `json:"draft,omitempty"`
	IncludeEvidence        bool   `json:"include_evidence,omitempty"`
	Update                 bool   `json:"update,omitempty"`
	Branch                 string `json:"branch,omitempty"`
	ReviewedPatchSHA256    string `json:"reviewed_patch_sha256,omitempty"`
	ReviewedEvidenceSHA256 string `json:"reviewed_evidence_sha256,omitempty"`
}

type servicePublishEvidence struct {
	SHA256             string    `json:"sha256"`
	AttemptedCommands  int       `json:"attempted_commands"`
	SuccessfulCommands int       `json:"successful_commands"`
	Claims             int       `json:"claims"`
	FalseClaims        int       `json:"false_claims"`
	GeneratedAt        time.Time `json:"generated_at"`
}

type servicePublishResponse struct {
	TaskID        string                  `json:"task_id"`
	PullRequest   string                  `json:"pull_request"`
	Branch        string                  `json:"branch"`
	Commit        string                  `json:"commit"`
	Base          string                  `json:"base"`
	Issue         string                  `json:"issue"`
	Draft         bool                    `json:"draft"`
	PublishedAt   time.Time               `json:"published_at"`
	Updated       bool                    `json:"updated,omitempty"`
	UpdatedAt     *time.Time              `json:"updated_at,omitempty"`
	AlreadyExists bool                    `json:"already_exists,omitempty"`
	Evidence      *servicePublishEvidence `json:"evidence,omitempty"`
	EvidenceError string                  `json:"evidence_error,omitempty"`
	Notice        string                  `json:"notice"`
}

type servicePublicationResponse struct {
	TaskID               string     `json:"task_id"`
	IssueURL             string     `json:"issue_url,omitempty"`
	IssueRepository      string     `json:"issue_repository,omitempty"`
	PublishedURL         string     `json:"published_url,omitempty"`
	PublishedBranch      string     `json:"published_branch,omitempty"`
	PublishedCommit      string     `json:"published_commit,omitempty"`
	PublishedAt          *time.Time `json:"published_at,omitempty"`
	PublishUpdatedAt     *time.Time `json:"publish_updated_at,omitempty"`
	PendingUpdateCommits int        `json:"pending_update_commits"`
	CanPublish           bool       `json:"can_publish"`
	PublishReason        string     `json:"publish_reason,omitempty"`
}

func servicePublishResponseFromOutput(out publishOutput, state string) servicePublishResponse {
	response := servicePublishResponse{
		TaskID: out.TaskID, PullRequest: out.PullRequest, Branch: out.Branch,
		Commit: out.Commit, Base: out.Base, Issue: out.Issue, Draft: out.Draft,
		PublishedAt: out.PublishedAt, Updated: out.Updated, UpdatedAt: out.UpdatedAt,
		AlreadyExists: out.AlreadyExists, EvidenceError: out.EvidenceError,
	}
	if response.EvidenceError != "" && state != "" {
		response.EvidenceError = strings.ReplaceAll(response.EvidenceError, state, "<coder-state>")
	}
	if out.Evidence != nil {
		// Evidence.File is intentionally local-only. The browser already has an
		// artifact endpoint when it needs content; the publication response keeps
		// only the digest/counts that are meaningful outside the workstation.
		response.Evidence = &servicePublishEvidence{
			SHA256: out.Evidence.SHA256, AttemptedCommands: out.Evidence.AttemptedCommands,
			SuccessfulCommands: out.Evidence.SuccessfulCommands, Claims: out.Evidence.Claims,
			FalseClaims: out.Evidence.FalseClaims, GeneratedAt: out.Evidence.GeneratedAt,
		}
	}
	if response.Updated {
		response.Notice = "reviewed patch published as an update to the existing pull request"
	} else if response.AlreadyExists {
		response.Notice = "publication already recorded; no duplicate branch or pull request was created"
	} else {
		response.Notice = "reviewed patch published to a new pull request"
	}
	return response
}

// publication exposes the durable publication metadata without contacting
// GitHub. The console uses this cheap projection on ordinary refreshes and
// reserves the live status endpoint for an explicit operator refresh.
func (c serviceControl) publication(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeServiceError(w, http.StatusMethodNotAllowed, errors.New("publication requires GET"))
		return
	}
	id := r.PathValue("id")
	item, err := workspace.Open(r.Context(), c.state, id)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			writeServiceError(w, http.StatusNotFound, fmt.Errorf("open task: %w", err))
			return
		}
		writeServiceError(w, http.StatusConflict, err)
		return
	}
	response := servicePublicationResponse{
		TaskID: item.ID, IssueURL: item.IssueURL, IssueRepository: item.IssueRepository,
		PublishedURL: item.PublishedURL, PublishedBranch: item.PublishedBranch,
		PublishedCommit: item.PublishedCommit, PendingUpdateCommits: len(item.PublishPendingCommits),
	}
	if !item.PublishedAt.IsZero() {
		publishedAt := item.PublishedAt
		response.PublishedAt = &publishedAt
	}
	if !item.PublishUpdatedAt.IsZero() {
		updatedAt := item.PublishUpdatedAt
		response.PublishUpdatedAt = &updatedAt
	}
	response.CanPublish, response.PublishReason = servicePublishable(item)
	writeServiceJSON(w, http.StatusOK, response)
}

func servicePublishable(item workspace.Workspace) (bool, string) {
	switch {
	case item.IssueURL == "" || item.IssueNumber == 0 || item.IssueRepository == "":
		return false, "publication requires a task created from a GitHub issue"
	case item.InPlace:
		return false, "publication requires an isolated task worktree"
	case item.PublishedURL != "":
		return true, "published; updates reuse the recorded branch and pull request"
	default:
		return true, "review the exact patch and evidence before publishing"
	}
}

// publish is the console's explicit outward-write boundary. The request's
// Confirm bit is not authorization by itself; operator bearer authentication is
// still required. It exists so a passive form POST, prefetch, or UI wiring bug
// cannot turn a routine request into a GitHub write, matching the CLI's --yes.
func (c serviceControl) publish(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeServiceError(w, http.StatusMethodNotAllowed, errors.New("publish requires POST"))
		return
	}
	var request servicePublishRequest
	if !decodeServiceJSON(w, r, &request) {
		return
	}
	if !request.Confirm {
		writeServiceError(w, http.StatusBadRequest, errors.New("publish requires explicit confirm=true after reviewing the patch"))
		return
	}
	if len(request.ReviewedPatchSHA256) != 64 {
		writeServiceError(w, http.StatusBadRequest, errors.New("publish requires the SHA-256 digest of the reviewed patch.diff bytes"))
		return
	}
	if _, err := hex.DecodeString(request.ReviewedPatchSHA256); err != nil {
		writeServiceError(w, http.StatusBadRequest, errors.New("reviewed patch digest must be lowercase or uppercase hexadecimal SHA-256"))
		return
	}
	if request.ReviewedEvidenceSHA256 != "" {
		if len(request.ReviewedEvidenceSHA256) != 64 {
			writeServiceError(w, http.StatusBadRequest, errors.New("reviewed evidence digest must be a SHA-256 hex digest when supplied"))
			return
		}
		if _, err := hex.DecodeString(request.ReviewedEvidenceSHA256); err != nil {
			writeServiceError(w, http.StatusBadRequest, errors.New("reviewed evidence digest must be lowercase or uppercase hexadecimal SHA-256"))
			return
		}
	}
	id := r.PathValue("id")
	var stdout bytes.Buffer
	publishCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), servicePublishTimeout)
	err := publishTaskWithOptions(publishCtx, c.state, id, publishTaskOptions{
		Yes: true, Draft: request.Draft, IncludeEvidence: request.IncludeEvidence,
		Update: request.Update, Branch: request.Branch, ReviewedPatchSHA256: request.ReviewedPatchSHA256, ReviewedEvidenceSHA256: request.ReviewedEvidenceSHA256,
		RequireReviewedEvidence: true,
	}, &stdout)
	cancel()
	if err != nil {
		writeServiceError(w, http.StatusConflict, err)
		return
	}
	var out publishOutput
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &out); err != nil {
		writeServiceError(w, http.StatusInternalServerError, fmt.Errorf("decode publication result: %w", err))
		return
	}
	writeServiceJSON(w, http.StatusOK, servicePublishResponseFromOutput(out, c.state))
}

// publicationStatus is deliberately read-only. Review and comment bodies are
// untrusted input transported as JSON for operator display; the service never
// feeds them back into an agent or writes them to GitHub.
func (c serviceControl) publicationStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeServiceError(w, http.StatusMethodNotAllowed, errors.New("publication status requires GET"))
		return
	}
	out, err := taskStatusForWorkspace(r.Context(), c.state, r.PathValue("id"))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			writeServiceError(w, http.StatusNotFound, err)
			return
		}
		writeServiceError(w, http.StatusConflict, err)
		return
	}
	writeServiceJSON(w, http.StatusOK, out)
}
