package github

import (
	"bytes"
	"context"
	"encoding/json"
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
	ID        int64     `json:"id,omitempty"`
	Author    string    `json:"author"`
	Body      string    `json:"body"`
	HTMLURL   string    `json:"html_url,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at,omitempty"`
}

type createIssueCommentResponse struct {
	ID        int64     `json:"id"`
	Body      string    `json:"body"`
	HTMLURL   string    `json:"html_url"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	User      User      `json:"user"`
}

// CreateIssueComment writes one human-authored conversation comment to the
// issue side of a pull request. GitHub provides no idempotency key for this
// endpoint, so callers must not silently retry after an outcome-unknown error;
// the response ID and URL are returned only after GitHub acknowledged the
// write. The method accepts no author, labels, review state, or mutation of
// inline review threads because this product boundary is deliberately limited
// to explicit operator-visible text.
func (c Client) CreateIssueComment(ctx context.Context, ref Reference, body string) (PullRequestIssueComment, error) {
	if strings.TrimSpace(body) == "" {
		return PullRequestIssueComment{}, errors.New("GitHub issue comment body must not be empty")
	}
	input := struct {
		Body string `json:"body"`
	}{Body: body}
	endpoint := fmt.Sprintf("/repos/%s/%s/issues/%d/comments", url.PathEscape(ref.Owner), url.PathEscape(ref.Repo), ref.Number)
	var response createIssueCommentResponse
	if err := c.doJSON(ctx, http.MethodPost, endpoint, input, &response, http.StatusCreated); err != nil {
		return PullRequestIssueComment{}, err
	}
	if response.ID <= 0 || response.HTMLURL == "" {
		return PullRequestIssueComment{}, errors.New("GitHub issue comment response was incomplete")
	}
	return PullRequestIssueComment{
		ID: response.ID, Author: response.User.Login, Body: response.Body, HTMLURL: response.HTMLURL,
		CreatedAt: response.CreatedAt, UpdatedAt: response.UpdatedAt,
	}, nil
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

	endpoint = fmt.Sprintf("/repos/%s/%s/pulls/%d/reviews?per_page=%d", owner, repo, ref.Number, statusFetchLimit)
	reviews, err := fetchStatusFeedback[pullReviewResponse](ctx, c, endpoint)
	if err != nil {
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

	endpoint = fmt.Sprintf("/repos/%s/%s/pulls/%d/comments?per_page=%d", owner, repo, ref.Number, statusFetchLimit)
	reviewComments, err := fetchStatusFeedback[pullReviewCommentResponse](ctx, c, endpoint)
	if err != nil {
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

	endpoint = fmt.Sprintf("/repos/%s/%s/issues/%d/comments?per_page=%d", owner, repo, ref.Number, statusFetchLimit)
	issueComments, err := fetchStatusFeedback[commentResponse](ctx, c, endpoint)
	if err != nil {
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

// fetchStatusFeedback follows GitHub's rel="last" pagination link and then
// walks backward far enough to retain a complete latest window. This matters
// when the final page has fewer entries than the retention limit: returning
// only that page would show one newest comment but erase the preceding
// nineteen, while reading only page one would miss the newest feedback
// entirely. Fetching stops only after the window is overfull (or page one is
// reached): an exactly-full window still needs one older entry to distinguish
// "complete history" from "older feedback was omitted". Pages are prepended in
// ascending order; the later retention cap still decides how much of this
// bounded window is exposed.
func fetchStatusFeedback[T any](ctx context.Context, c Client, endpoint string) ([]T, error) {
	first, err := statusPageEndpoint(endpoint, 1)
	if err != nil {
		return nil, err
	}
	firstBody, headers, err := c.doJSONResponse(ctx, http.MethodGet, first, nil, http.StatusOK)
	if err != nil {
		return nil, err
	}
	last := gitHubLastPage(headers.Get("Link"))
	if last <= 1 {
		var items []T
		if err := json.NewDecoder(bytes.NewReader(firstBody)).Decode(&items); err != nil {
			return nil, fmt.Errorf("decode GitHub API response: %w", err)
		}
		return items, nil
	}

	items := make([]T, 0, statusRetainLimit)
	for page := last; page >= 1 && len(items) <= statusRetainLimit; page-- {
		body := firstBody
		if page != 1 {
			pageEndpoint, err := statusPageEndpoint(endpoint, page)
			if err != nil {
				return nil, err
			}
			body, _, err = c.doJSONResponse(ctx, http.MethodGet, pageEndpoint, nil, http.StatusOK)
			if err != nil {
				return nil, err
			}
		}
		var pageItems []T
		if err := json.NewDecoder(bytes.NewReader(body)).Decode(&pageItems); err != nil {
			return nil, fmt.Errorf("decode GitHub API response: %w", err)
		}
		items = append(pageItems, items...)
	}
	return items, nil
}

// statusPageEndpoint sets the page as a real query parameter. String
// replacement is not safe here because the parameter name "page" is also a
// suffix of "per_page"; replacing text would corrupt the page size rather than
// follow GitHub's pagination link.
func statusPageEndpoint(endpoint string, page int) (string, error) {
	u, err := url.Parse(endpoint)
	if err != nil {
		return "", fmt.Errorf("parse GitHub API endpoint: %w", err)
	}
	query := u.Query()
	query.Set("page", strconv.Itoa(page))
	u.RawQuery = query.Encode()
	return u.String(), nil
}

// gitHubLastPage extracts the page number from a standard RFC 5988 Link
// header. GitHub generates these URLs itself; a missing or malformed rel=last
// entry means there is no later page to follow, not a reason to fail the whole
// status read.
func gitHubLastPage(linkHeader string) int {
	for _, part := range strings.Split(linkHeader, ",") {
		if !strings.Contains(part, `rel="last"`) {
			continue
		}
		start := strings.Index(part, "<")
		end := strings.Index(part, ">")
		if start < 0 || end <= start+1 {
			return 0
		}
		link, err := url.Parse(part[start+1 : end])
		if err != nil {
			return 0
		}
		page, err := strconv.Atoi(link.Query().Get("page"))
		if err != nil {
			return 0
		}
		return page
	}
	return 0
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
