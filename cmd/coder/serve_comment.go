package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	codergithub "github.com/threads3/coder/internal/github"
	"github.com/threads3/coder/internal/workspace"
)

// publicationCommentGitHubClient is a test seam with the same credential
// boundary as publish/status: production resolves only GITHUB_TOKEN/GH_TOKEN
// in process memory, while tests substitute a loopback httptest client.
var publicationCommentGitHubClient = codergithub.ClientFromEnv

const (
	servicePublicationCommentMaxBytes = 60000
	// The write itself must not depend on browser teardown. Cancellation after
	// the network write starts cannot prove that GitHub did not create the
	// comment, so detaching the context is not weaker than cancellation; it only
	// keeps the single attempted write bounded and consistent.
	servicePublicationCommentTimeout = 30 * time.Second
)

type servicePublicationCommentRequest struct {
	Confirm bool   `json:"confirm"`
	Body    string `json:"body"`
}

type servicePublicationCommentResponse struct {
	TaskID    string `json:"task_id"`
	HTMLURL   string `json:"html_url"`
	CommentID int64  `json:"comment_id"`
	Notice    string `json:"notice"`
}

func validateServicePublicationCommentBody(body string) error {
	if strings.TrimSpace(body) == "" {
		return errors.New("pull request comment body must not be empty")
	}
	if len(body) > servicePublicationCommentMaxBytes {
		return fmt.Errorf("pull request comment body exceeds %d bytes", servicePublicationCommentMaxBytes)
	}
	if !utf8.ValidString(body) {
		return errors.New("pull request comment body must be valid UTF-8")
	}
	if strings.IndexFunc(body, func(r rune) bool {
		return r < 0x20 && r != '\n' && r != '\r' && r != '\t' || r == 0x7f
	}) >= 0 {
		return errors.New("pull request comment body contains unsupported control characters")
	}
	return nil
}

// publicationComment is the narrow human writeback counterpart to the
// read-only publication status endpoint. It writes exactly the operator-visible
// textarea body to the recorded pull request's conversation. There is no
// automatic retry: GitHub has no idempotency key for comment creation, so an
// outcome-unknown network failure must surface as an error and the operator can
// inspect the pull request before choosing to submit again. Confirm mirrors
// publish's explicit outward-write bit and is not a replacement for bearer
// authentication.
func (c serviceControl) publicationComment(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeServiceError(w, http.StatusMethodNotAllowed, errors.New("publication comment requires POST"))
		return
	}
	var request servicePublicationCommentRequest
	if !decodeServiceJSON(w, r, &request) {
		return
	}
	if !request.Confirm {
		writeServiceError(w, http.StatusBadRequest, errors.New("publication comment requires explicit confirm=true after reviewing the exact comment body"))
		return
	}
	if err := validateServicePublicationCommentBody(request.Body); err != nil {
		writeServiceError(w, http.StatusBadRequest, err)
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
	if item.PublishedURL == "" {
		writeServiceError(w, http.StatusConflict, errors.New("pull request comment requires a task with recorded publication metadata"))
		return
	}
	prRef, err := codergithub.ParsePullRequestURL(item.PublishedURL)
	if err != nil {
		writeServiceError(w, http.StatusConflict, fmt.Errorf("recorded publication URL is not a canonical GitHub pull request URL: %w", err))
		return
	}
	if item.IssueRepository != "" && !strings.EqualFold(prRef.Repository(), item.IssueRepository) {
		writeServiceError(w, http.StatusConflict, errors.New("recorded pull request repository does not match task issue repository; refusing to write feedback across repositories"))
		return
	}
	client := publicationCommentGitHubClient()
	if client.Token == "" {
		writeServiceError(w, http.StatusConflict, errors.New("pull request comment requires GITHUB_TOKEN or GH_TOKEN with issue-comment permission"))
		return
	}
	commentCtx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), servicePublicationCommentTimeout)
	comment, err := client.CreateIssueComment(commentCtx, prRef, request.Body)
	cancel()
	if err != nil {
		writeServiceError(w, http.StatusBadGateway, fmt.Errorf("write pull request comment: %w", err))
		return
	}
	writeServiceJSON(w, http.StatusOK, servicePublicationCommentResponse{
		TaskID: item.ID, HTMLURL: comment.HTMLURL, CommentID: comment.ID,
		Notice: "pull request comment posted",
	})
}
