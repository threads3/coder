package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

var pullURLPattern = regexp.MustCompile(`^/([^/]+)/([^/]+)/pull/([1-9][0-9]*)/?$`)

// ParsePullRequestURL accepts the canonical pull-request HTML form produced by
// publish. Keeping this parser separate from issue intake prevents a review
// URL from silently becoming task input while still allowing the status
// command to validate the exact durable publication URL.
func ParsePullRequestURL(raw string) (Reference, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return Reference{}, fmt.Errorf("parse pull request URL: %w", err)
	}
	if u.Scheme != "https" || !strings.EqualFold(u.Host, "github.com") {
		return Reference{}, errors.New("pull request URL must be https://github.com/<owner>/<repo>/pull/<number>")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return Reference{}, errors.New("pull request URL must not include a query string or fragment")
	}
	match := pullURLPattern.FindStringSubmatch(u.EscapedPath())
	if match == nil {
		return Reference{}, errors.New("pull request URL must name /pull/<number>, not another GitHub page")
	}
	owner, err := url.PathUnescape(match[1])
	if err != nil {
		return Reference{}, fmt.Errorf("decode owner: %w", err)
	}
	repo, err := url.PathUnescape(match[2])
	if err != nil {
		return Reference{}, fmt.Errorf("decode repository: %w", err)
	}
	if !validGitHubName(owner) || !validGitHubName(repo) {
		return Reference{}, errors.New("pull request URL contains an unsafe owner or repository name")
	}
	number, err := strconv.Atoi(match[3])
	if err != nil {
		return Reference{}, fmt.Errorf("parse pull request number: %w", err)
	}
	return Reference{Owner: owner, Repo: repo, Number: number}, nil
}

const (
	statusFetchLimit  = 100
	statusRetainLimit = 20
)

// CheckRun is the operator-relevant subset of one GitHub check run. The raw
// status and conclusion are preserved because branch protection semantics are
// repository-specific; local summary counts must not pretend to replace them.
type CheckRun struct {
	Name       string `json:"name"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion,omitempty"`
	HTMLURL    string `json:"html_url,omitempty"`
}

// PullRequestReview is a top-level review decision or comment summary.
type PullRequestReview struct {
	Author      string    `json:"author"`
	State       string    `json:"state"`
	Body        string    `json:"body,omitempty"`
	HTMLURL     string    `json:"html_url,omitempty"`
	SubmittedAt time.Time `json:"submitted_at,omitempty"`
}

// PullRequestReviewComment is one inline review comment. Line is zero when
// GitHub no longer maps the comment onto the current diff.
type PullRequestReviewComment struct {
	Author    string    `json:"author"`
	Body      string    `json:"body"`
	HTMLURL   string    `json:"html_url,omitempty"`
	Path      string    `json:"path,omitempty"`
	Line      int       `json:"line,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at,omitempty"`
}

// PullRequestIssueComment is one conversation comment on the pull request's
// issue side. It is kept separate from inline review comments because the two
// feedback channels have different review semantics and API endpoints.
type PullRequestIssueComment struct {
	Author    string    `json:"author"`
	Body      string    `json:"body"`
	HTMLURL   string    `json:"html_url,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at,omitempty"`
}

// PullRequestStatus is a bounded read-only snapshot. The truncated booleans
// deliberately mean "history may be incomplete", not an exact count of hidden
// entries: ordinary REST list responses do not provide a total count.
type PullRequestStatus struct {
	Number                  int                        `json:"number"`
	Title                   string                     `json:"title"`
	HTMLURL                 string                     `json:"html_url"`
	State                   string                     `json:"state"`
	Draft                   bool                       `json:"draft"`
	Merged                  bool                       `json:"merged"`
	HeadSHA                 string                     `json:"head_sha"`
	CreatedAt               time.Time                  `json:"created_at"`
	UpdatedAt               time.Time                  `json:"updated_at"`
	Checks                  []CheckRun                 `json:"checks,omitempty"`
	ChecksTruncated         bool                       `json:"checks_truncated,omitempty"`
	Reviews                 []PullRequestReview        `json:"reviews,omitempty"`
	ReviewsTruncated        bool                       `json:"reviews_truncated,omitempty"`
	ReviewComments          []PullRequestReviewComment `json:"review_comments,omitempty"`
	ReviewCommentsTruncated bool                       `json:"review_comments_truncated,omitempty"`
	IssueComments           []PullRequestIssueComment  `json:"issue_comments,omitempty"`
	IssueCommentsTruncated  bool                       `json:"issue_comments_truncated,omitempty"`
}

type pullRequestStatusResponse struct {
	Number    int       `json:"number"`
	Title     string    `json:"title"`
	HTMLURL   string    `json:"html_url"`
	State     string    `json:"state"`
	Draft     bool      `json:"draft"`
	Merged    bool      `json:"merged"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	Head      struct {
		SHA string `json:"sha"`
	} `json:"head"`
}

type checkRunsResponse struct {
	TotalCount int `json:"total_count"`
	CheckRuns  []struct {
		Name       string `json:"name"`
		Status     string `json:"status"`
		Conclusion string `json:"conclusion"`
		HTMLURL    string `json:"html_url"`
	} `json:"check_runs"`
}

type pullReviewResponse struct {
	Body        string    `json:"body"`
	HTMLURL     string    `json:"html_url"`
	State       string    `json:"state"`
	SubmittedAt time.Time `json:"submitted_at"`
	User        User      `json:"user"`
}

type pullReviewCommentResponse struct {
	Body      string    `json:"body"`
	HTMLURL   string    `json:"html_url"`
	Path      string    `json:"path"`
	Line      int       `json:"line"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	User      User      `json:"user"`
}

// GetPullRequestStatus reads the bounded REST snapshot used by task status.
// Failing closed as one operation is intentional: a partial answer that omits
// reviews or checks could be mistaken for a clean PR, while an error cannot.
func (c Client) GetPullRequestStatus(ctx context.Context, ref Reference) (PullRequestStatus, error) {
	owner, repo := url.PathEscape(ref.Owner), url.PathEscape(ref.Repo)
	var pr pullRequestStatusResponse
	endpoint := fmt.Sprintf("/repos/%s/%s/pulls/%d", owner, repo, ref.Number)
	if err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &pr, http.StatusOK); err != nil {
		return PullRequestStatus{}, err
	}
	if pr.Number == 0 || pr.Head.SHA == "" {
		return PullRequestStatus{}, errors.New("GitHub pull request status response was incomplete")
	}
	status := PullRequestStatus{
		Number: pr.Number, Title: pr.Title, HTMLURL: pr.HTMLURL, State: pr.State,
		Draft: pr.Draft, Merged: pr.Merged, HeadSHA: pr.Head.SHA,
		CreatedAt: pr.CreatedAt, UpdatedAt: pr.UpdatedAt,
	}

	var runs checkRunsResponse
	endpoint = fmt.Sprintf("/repos/%s/%s/commits/%s/check-runs?per_page=%d", owner, repo, url.PathEscape(pr.Head.SHA), statusFetchLimit)
	if err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &runs, http.StatusOK); err != nil {
		return PullRequestStatus{}, fmt.Errorf("read pull request check runs: %w", err)
	}
	checks := make([]CheckRun, 0, len(runs.CheckRuns))
	for _, run := range runs.CheckRuns {
		checks = append(checks, CheckRun{Name: run.Name, Status: run.Status, Conclusion: run.Conclusion, HTMLURL: run.HTMLURL})
	}
	// Checks are current state, not feedback history. Keep the whole fetched page
	// because dropping an arbitrary failing check would make the local summary
	// look healthier than the commit really is; only the hard API page cap can
	// still truncate very large repositories.
	status.Checks = checks
	status.ChecksTruncated = runs.TotalCount > len(runs.CheckRuns) || len(runs.CheckRuns) == statusFetchLimit

	var reviews []pullReviewResponse
	endpoint = fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews?per_page=%d", owner, repo, ref.Number, statusFetchLimit)
	if err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &reviews, http.StatusOK); err != nil {
		return PullRequestStatus{}, fmt.Errorf("read pull request reviews: %w", err)
	}
	reviewItems := make([]PullRequestReview, 0, len(reviews))
	for _, review := range reviews {
		reviewItems = append(reviewItems, PullRequestReview{Author: review.User.Login, State: review.State, Body: review.Body, HTMLURL: review.HTMLURL, SubmittedAt: review.SubmittedAt})
	}
	// The REST documentation does not promise one ordering for every feedback
	// endpoint. Sort by the visible timestamp before applying the retention cap so
	// "latest 20" is semantic rather than an accident of one endpoint's order.
	sort.SliceStable(reviewItems, func(i, j int) bool { return reviewItems[i].SubmittedAt.Before(reviewItems[j].SubmittedAt) })
	status.Reviews, status.ReviewsTruncated = retainStatusItems(reviewItems)

	var reviewComments []pullReviewCommentResponse
	endpoint = fmt.Sprintf("/repos/%s/%s/pulls/%d/comments?per_page=%d", owner, repo, ref.Number, statusFetchLimit)
	if err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &reviewComments, http.StatusOK); err != nil {
		return PullRequestStatus{}, fmt.Errorf("read pull request review comments: %w", err)
	}
	reviewCommentItems := make([]PullRequestReviewComment, 0, len(reviewComments))
	for _, comment := range reviewComments {
		reviewCommentItems = append(reviewCommentItems, PullRequestReviewComment{
			Author: comment.User.Login, Body: comment.Body, HTMLURL: comment.HTMLURL,
			Path: comment.Path, Line: comment.Line, CreatedAt: comment.CreatedAt, UpdatedAt: comment.UpdatedAt,
		})
	}
	sort.SliceStable(reviewCommentItems, func(i, j int) bool { return reviewCommentItems[i].CreatedAt.Before(reviewCommentItems[j].CreatedAt) })
	status.ReviewComments, status.ReviewCommentsTruncated = retainStatusItems(reviewCommentItems)

	var issueComments []commentResponse
	endpoint = fmt.Sprintf("/repos/%s/%s/issues/%d/comments?per_page=%d", owner, repo, ref.Number, statusFetchLimit)
	if err := c.doJSON(ctx, http.MethodGet, endpoint, nil, &issueComments, http.StatusOK); err != nil {
		return PullRequestStatus{}, fmt.Errorf("read pull request conversation comments: %w", err)
	}
	issueCommentItems := make([]PullRequestIssueComment, 0, len(issueComments))
	for _, comment := range issueComments {
		issueCommentItems = append(issueCommentItems, PullRequestIssueComment{
			Author: comment.User.Login, Body: comment.Body, HTMLURL: comment.HTMLURL,
			CreatedAt: comment.CreatedAt, UpdatedAt: comment.UpdatedAt,
		})
	}
	sort.SliceStable(issueCommentItems, func(i, j int) bool { return issueCommentItems[i].CreatedAt.Before(issueCommentItems[j].CreatedAt) })
	status.IssueComments, status.IssueCommentsTruncated = retainStatusItems(issueCommentItems)
	return status, nil
}

// retainStatusItems keeps the latest entries in API order. Reaching the fetch
// page size is also reported as truncation because the REST response has no
// total count for these list endpoints; this conservative flag prevents a
// capped page from looking like a complete audit history.
func retainStatusItems[T any](items []T) ([]T, bool) {
	truncated := len(items) == statusFetchLimit
	if len(items) > statusRetainLimit {
		items = items[len(items)-statusRetainLimit:]
		truncated = true
	}
	return items, truncated
}
