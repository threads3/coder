package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	codergithub "github.com/threads3/coder/internal/github"
	"github.com/threads3/coder/internal/workspace"
)

// statusGitHubClient is a test seam for the same reason as the issue and
// publish clients: CLI tests exercise request/response handling through a
// local httptest server without ever requiring a real GitHub credential.
var statusGitHubClient = codergithub.ClientFromEnv

type taskStatusOutput struct {
	TaskID                     string                        `json:"task_id"`
	PullRequest                string                        `json:"pull_request"`
	PublishedCommit            string                        `json:"published_commit"`
	HeadMatchesPublishedCommit bool                          `json:"head_matches_published_commit"`
	FetchedAt                  time.Time                     `json:"fetched_at"`
	CheckSummary               taskCheckSummary              `json:"check_summary"`
	ReviewSummary              taskReviewSummary             `json:"review_summary"`
	PullRequestStatus          codergithub.PullRequestStatus `json:"pull_request_status"`
}

type taskCheckSummary struct {
	Visible int `json:"visible"`
	Passed  int `json:"passed"`
	Failed  int `json:"failed"`
	Pending int `json:"pending"`
	Neutral int `json:"neutral"`
}

type taskReviewSummary struct {
	Visible          int `json:"visible"`
	Approved         int `json:"approved"`
	ChangesRequested int `json:"changes_requested"`
	Commented        int `json:"commented"`
	Other            int `json:"other"`
}

// taskStatus is deliberately read-only. It gives the human reviewer enough
// remote state to decide whether to inspect feedback or revise the patch, but
// it does not feed untrusted comments back into the model or write anything to
// GitHub. That boundary keeps this command safe to run repeatedly and safe to
// use in scripts that only want machine-readable state.
func taskStatus(ctx context.Context, id string, stdout io.Writer) error {
	if id == "" {
		return errors.New("usage: coder task status <task-id>")
	}
	state, err := workspace.StateDir()
	if err != nil {
		return err
	}
	out, err := taskStatusForWorkspace(ctx, state, id)
	if err != nil {
		return err
	}
	return json.NewEncoder(stdout).Encode(out)
}

// taskStatusForWorkspace is the service/CLI-shared read-only status projection.
// It performs no writes locally or remotely and never feeds untrusted review
// text back into an agent; callers decide how much of it to display.
func taskStatusForWorkspace(ctx context.Context, state, id string) (taskStatusOutput, error) {
	if id == "" {
		return taskStatusOutput{}, errors.New("task status requires a task id")
	}
	w, err := workspace.Open(ctx, state, id)
	if err != nil {
		return taskStatusOutput{}, err
	}
	if w.PublishedURL == "" {
		return taskStatusOutput{}, errors.New("task status requires a task with recorded publication metadata")
	}
	prRef, err := codergithub.ParsePullRequestURL(w.PublishedURL)
	if err != nil {
		return taskStatusOutput{}, fmt.Errorf("recorded publication URL is not a canonical GitHub pull request URL: %w", err)
	}
	if w.IssueRepository != "" && !strings.EqualFold(prRef.Repository(), w.IssueRepository) {
		return taskStatusOutput{}, errors.New("recorded pull request repository does not match task issue repository; refusing to mix feedback across repositories")
	}
	status, err := statusGitHubClient().GetPullRequestStatus(ctx, prRef)
	if err != nil {
		return taskStatusOutput{}, fmt.Errorf("read pull request status: %w", err)
	}
	out := taskStatusOutput{
		TaskID: w.ID, PullRequest: w.PublishedURL, PublishedCommit: w.PublishedCommit,
		HeadMatchesPublishedCommit: w.PublishedCommit != "" && strings.EqualFold(status.HeadSHA, w.PublishedCommit),
		FetchedAt:                  time.Now().UTC(), PullRequestStatus: status,
		CheckSummary: summarizeChecks(status.Checks), ReviewSummary: summarizeReviews(status.Reviews),
	}
	return out, nil
}

// summarizeChecks is only a display convenience. GitHub branch protection may
// treat skipped, neutral, stale or cancelled checks differently by repository
// configuration, so the raw per-check status and conclusion remain authoritative.
func summarizeChecks(checks []codergithub.CheckRun) taskCheckSummary {
	summary := taskCheckSummary{Visible: len(checks)}
	for _, check := range checks {
		switch {
		case !strings.EqualFold(check.Status, "completed"):
			summary.Pending++
		case strings.EqualFold(check.Conclusion, "success"):
			summary.Passed++
		case strings.EqualFold(check.Conclusion, "failure") || strings.EqualFold(check.Conclusion, "cancelled") ||
			strings.EqualFold(check.Conclusion, "timed_out") || strings.EqualFold(check.Conclusion, "action_required"):
			summary.Failed++
		default:
			summary.Neutral++
		}
	}
	return summary
}

func summarizeReviews(reviews []codergithub.PullRequestReview) taskReviewSummary {
	summary := taskReviewSummary{Visible: len(reviews)}
	for _, review := range reviews {
		switch strings.ToUpper(review.State) {
		case "APPROVED":
			summary.Approved++
		case "CHANGES_REQUESTED":
			summary.ChangesRequested++
		case "COMMENTED":
			summary.Commented++
		default:
			summary.Other++
		}
	}
	return summary
}
