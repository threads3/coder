// Package github implements coder's small GitHub issue intake boundary. It is
// deliberately limited to public github.com issue reads: broader project
// automation, pull-request creation, and enterprise host support are separate
// product decisions rather than accidental consequences of a generic client.
package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const defaultBaseURL = "https://api.github.com"

var (
	issueURLPattern = regexp.MustCompile(`^/([^/]+)/([^/]+)/issues/([1-9][0-9]*)/?$`)
	namePattern     = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
)

// Reference identifies one GitHub issue without carrying credentials.
type Reference struct {
	Owner  string
	Repo   string
	Number int
}

func (r Reference) Repository() string { return r.Owner + "/" + r.Repo }

// ParseIssueURL accepts canonical github.com issue URLs. Rejecting shortcut
// forms is intentional for this first product slice: an explicit URL avoids
// ambiguity between repositories, pull requests, discussions, and enterprise
// hosts, all of which need different semantics.
func ParseIssueURL(raw string) (Reference, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return Reference{}, fmt.Errorf("parse issue URL: %w", err)
	}
	if u.Scheme != "https" || !strings.EqualFold(u.Host, "github.com") {
		return Reference{}, errors.New("issue URL must be https://github.com/<owner>/<repo>/issues/<number>")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return Reference{}, errors.New("issue URL must not include a query string or fragment")
	}
	match := issueURLPattern.FindStringSubmatch(u.EscapedPath())
	if match == nil {
		return Reference{}, errors.New("issue URL must name /issues/<number>, not another GitHub page")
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
		return Reference{}, errors.New("issue URL contains an unsafe owner or repository name")
	}
	number, err := strconv.Atoi(match[3])
	if err != nil {
		return Reference{}, fmt.Errorf("parse issue number: %w", err)
	}
	return Reference{Owner: owner, Repo: repo, Number: number}, nil
}

func validGitHubName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.HasPrefix(name, "-") && namePattern.MatchString(name)
}

// ParseRepositoryPath validates the operator-facing owner/repository spelling
// used by polling watches. It is deliberately not a URL parser: automation only
// supports canonical github.com repositories in v0, and keeping host/scheme out
// of this identity prevents a token configured for GitHub from being reflected
// toward an operator-supplied enterprise or lookalike host.
func ParseRepositoryPath(raw string) (string, string, error) {
	parts := strings.Split(strings.TrimSpace(raw), "/")
	if len(parts) != 2 || !validGitHubName(parts[0]) || !validGitHubName(parts[1]) {
		return "", "", errors.New("repository must use owner/name form on github.com")
	}
	return strings.ToLower(parts[0]), strings.ToLower(parts[1]), nil
}

// Client reads the GitHub REST API. Token is never written to task records,
// prompts, logs, or artifacts; it exists only in the CLI process memory and is
// scrubbed from model-controlled shell subprocesses by the normal coder safety
// boundary.
type Client struct {
	BaseURL    string
	Token      string
	HTTPClient *http.Client
}

// ClientFromEnv uses the standard GitHub token environment variables. Neither
// variable is required for public issues. Coder intentionally has no token
// command-line flag because command lines are visible to local process listing
// and shell history.
func ClientFromEnv() Client {
	token := os.Getenv("GITHUB_TOKEN")
	if token == "" {
		token = os.Getenv("GH_TOKEN")
	}
	return Client{BaseURL: defaultBaseURL, Token: token}
}

type User struct {
	Login string `json:"login"`
}

type labelResponse struct {
	Name string `json:"name"`
}

type issueResponse struct {
	ID        int64           `json:"id"`
	Number    int             `json:"number"`
	Title     string          `json:"title"`
	Body      string          `json:"body"`
	HTMLURL   string          `json:"html_url"`
	State     string          `json:"state"`
	User      User            `json:"user"`
	CreatedAt time.Time       `json:"created_at"`
	UpdatedAt time.Time       `json:"updated_at"`
	Comments  int             `json:"comments"`
	Labels    []labelResponse `json:"labels"`
	// PullRequest is the API's discriminator between issues and pull requests.
	// Pull-request URLs share the /issues API endpoint, so accepting them here
	// would silently turn review metadata into an issue-intake prompt.
	PullRequest *json.RawMessage `json:"pull_request"`
}

// issueSummaryResponse is the streaming list-page shape. Unlike issueResponse
// it deliberately omits body and other long author-controlled fields: intake
// only needs immutable identity/discovery metadata here, and buffering a whole
// 100-issue page just to discard those strings can make one large page hide
// every later issue behind a fixed response-size cutoff.
type issueSummaryResponse struct {
	ID          int64            `json:"id"`
	Number      int              `json:"number"`
	Title       string           `json:"title"`
	HTMLURL     string           `json:"html_url"`
	UpdatedAt   time.Time        `json:"updated_at"`
	PullRequest *json.RawMessage `json:"pull_request"`
}

type commentResponse struct {
	Body      string    `json:"body"`
	HTMLURL   string    `json:"html_url"`
	User      User      `json:"user"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Issue is the small, prompt-relevant subset of GitHub issue data coder uses.
type Issue struct {
	Reference Reference
	// ID is GitHub's immutable numeric issue object ID. Owner/repo/number are
	// routing/display identity and can change across repository renames; intake
	// dedupe must therefore use this object ID rather than the mutable spelling.
	ID        int64
	Title     string
	Body      string
	HTMLURL   string
	State     string
	Author    string
	CreatedAt time.Time
	UpdatedAt time.Time
	Comments  []Comment
	// Labels are retained only for intake admission rechecks. They are not
	// prompt content because label membership is operator routing policy rather
	// than issue-author task data.
	Labels []string
	// TruncatedComments counts comments omitted by the intake cap. It is part
	// of the prompt so the model knows the visible thread is not necessarily
	// complete instead of silently treating a slice as the whole conversation.
	TruncatedComments int
}

type Comment struct {
	Author    string
	Body      string
	HTMLURL   string
	CreatedAt time.Time
	UpdatedAt time.Time
}

// OpenIssueSummary is the small discovery result needed before deciding
// whether a durable intake row already exists. Body and comments are deliberately
// absent: polling must not fetch untrusted prompt content for issues that are
// already deduplicated, and list output is not the input authority.
type OpenIssueSummary struct {
	Reference Reference
	ID        int64
	Title     string
	HTMLURL   string
	UpdatedAt time.Time
}

// ListOpenIssues discovers every open non-pull-request issue carrying one
// label. A bounded first page cannot be the intake authority: already admitted
// newer issues remain open and would otherwise fill every later poll forever,
// starving older matching issues. The optional since timestamp is only a
// caller-owned incremental-scan optimization; because it is inclusive and SQL
// dedupe remains authoritative, overlap is safe while omission is not.
// GitHub's issues endpoint also returns pull requests, so the pull_request
// discriminator is filtered here before any automation can treat review input
// as issue intake.
func (c Client) ListOpenIssues(ctx context.Context, owner, repo, label string, since time.Time) ([]OpenIssueSummary, error) {
	if !validGitHubName(owner) || !validGitHubName(repo) {
		return nil, errors.New("invalid GitHub owner or repository name")
	}
	if label == "" || len(label) > 1024 || strings.IndexFunc(label, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
		return nil, errors.New("invalid GitHub issue label")
	}
	if strings.TrimSpace(c.BaseURL) == "" {
		c.BaseURL = defaultBaseURL
	}
	base := strings.TrimRight(c.BaseURL, "/")
	out := []OpenIssueSummary{}
	for page := 1; ; page++ {
		// Keep GitHub's maximum page size constant. Shrinking per_page near a
		// caller's desired count would change what page N means and can overlap
		// earlier items while skipping later ones; intake correctness depends on
		// reaching the end of the matching set instead.
		const perPage = 100
		query := url.Values{}
		query.Set("state", "open")
		query.Set("labels", label)
		query.Set("per_page", strconv.Itoa(perPage))
		query.Set("page", strconv.Itoa(page))
		query.Set("sort", "created")
		query.Set("direction", "desc")
		if !since.IsZero() {
			query.Set("since", since.UTC().Format(time.RFC3339))
		}
		endpoint := fmt.Sprintf("%s/repos/%s/%s/issues?%s", base, url.PathEscape(owner), url.PathEscape(repo), query.Encode())
		items, err := c.getIssueSummaryPage(ctx, endpoint)
		if err != nil {
			return nil, err
		}
		for _, item := range items {
			if item.PullRequest != nil {
				continue
			}
			out = append(out, OpenIssueSummary{
				Reference: Reference{Owner: owner, Repo: repo, Number: item.Number},
				ID:        item.ID,
				Title:     item.Title,
				HTMLURL:   item.HTMLURL,
				UpdatedAt: item.UpdatedAt,
			})
		}
		if len(items) < perPage {
			break
		}
	}
	return out, nil
}

// FetchIssue reads an issue and up to 100 comments, retaining the latest 20
// comments for the prompt. The cap is a context-size boundary, not a semantic
// claim that earlier comments are irrelevant; the prompt reports how many were
// omitted so the agent can decide whether to ask a human for more context.
func (c Client) FetchIssue(ctx context.Context, ref Reference) (Issue, error) {
	if strings.TrimSpace(c.BaseURL) == "" {
		c.BaseURL = defaultBaseURL
	}
	base := strings.TrimRight(c.BaseURL, "/")
	var issueJSON issueResponse
	path := fmt.Sprintf("/repos/%s/%s/issues/%d", url.PathEscape(ref.Owner), url.PathEscape(ref.Repo), ref.Number)
	if err := c.getJSON(ctx, base+path, &issueJSON); err != nil {
		return Issue{}, err
	}
	if issueJSON.PullRequest != nil {
		return Issue{}, errors.New("URL resolves to a pull request, not an issue")
	}
	var commentsJSON []commentResponse
	if issueJSON.Comments > 0 {
		// Comments are returned oldest-first. Fetching only page one and then
		// retaining the "latest" 20 would be wrong for long threads, so use the
		// issue's total comment count to jump directly to the final page.
		lastPage := (issueJSON.Comments + 99) / 100
		commentsURL := fmt.Sprintf("%s/repos/%s/%s/issues/%d/comments?per_page=100&page=%d", base, url.PathEscape(ref.Owner), url.PathEscape(ref.Repo), ref.Number, lastPage)
		if err := c.getJSON(ctx, commentsURL, &commentsJSON); err != nil {
			return Issue{}, err
		}
	}
	comments := make([]Comment, 0, len(commentsJSON))
	for _, item := range commentsJSON {
		comments = append(comments, Comment{
			Author:    item.User.Login,
			Body:      item.Body,
			HTMLURL:   item.HTMLURL,
			CreatedAt: item.CreatedAt,
			UpdatedAt: item.UpdatedAt,
		})
	}
	if len(comments) > 20 {
		comments = comments[len(comments)-20:]
	}
	truncated := issueJSON.Comments - len(comments)
	if truncated < 0 {
		truncated = 0
	}
	labels := make([]string, 0, len(issueJSON.Labels))
	for _, label := range issueJSON.Labels {
		labels = append(labels, label.Name)
	}
	return Issue{
		Reference:         ref,
		ID:                issueJSON.ID,
		Title:             issueJSON.Title,
		Body:              issueJSON.Body,
		HTMLURL:           issueJSON.HTMLURL,
		State:             issueJSON.State,
		Author:            issueJSON.User.Login,
		CreatedAt:         issueJSON.CreatedAt,
		UpdatedAt:         issueJSON.UpdatedAt,
		Comments:          comments,
		Labels:            labels,
		TruncatedComments: truncated,
	}, nil
}

func (c Client) getJSON(ctx context.Context, endpoint string, out any) error {
	resp, err := c.doGet(ctx, endpoint)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	decoder := json.NewDecoder(io.LimitReader(resp.Body, 4<<20))
	if err := decoder.Decode(out); err != nil {
		return fmt.Errorf("decode GitHub issue response: %w", err)
	}
	return nil
}

func (c Client) doGet(ctx context.Context, endpoint string) (*http.Response, error) {
	client := c.HTTPClient
	if client == nil {
		// CLI intake must fail rather than occupy a task forever when GitHub or
		// the local network stalls. Callers with stricter service-level needs can
		// inject their own client in tests or future embedding code.
		client = &http.Client{Timeout: 20 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("read GitHub issue: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("read GitHub issue: %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	return resp, nil
}

// getIssueSummaryPage decodes one array element at a time. GitHub issue list
// objects can include long markdown bodies even though polling needs only the
// immutable object ID and discovery metadata; a whole-page byte cap therefore
// turns one large later page into permanent intake starvation. RawMessage is
// scoped to one element, not the page, so memory use stays proportional to the
// largest issue object rather than cumulative page bytes while unknown fields
// such as body are discarded.
func (c Client) getIssueSummaryPage(ctx context.Context, endpoint string) ([]issueSummaryResponse, error) {
	resp, err := c.doGet(ctx, endpoint)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	decoder := json.NewDecoder(resp.Body)
	token, err := decoder.Token()
	if err != nil {
		return nil, fmt.Errorf("decode GitHub issue list start: %w", err)
	}
	if delim, ok := token.(json.Delim); !ok || delim != '[' {
		return nil, errors.New("decode GitHub issue list start: response is not an array")
	}
	items := []issueSummaryResponse{}
	for decoder.More() {
		var raw json.RawMessage
		if err := decoder.Decode(&raw); err != nil {
			return nil, fmt.Errorf("decode GitHub issue list item: %w", err)
		}
		var item issueSummaryResponse
		if err := json.Unmarshal(raw, &item); err != nil {
			return nil, fmt.Errorf("decode GitHub issue list item fields: %w", err)
		}
		items = append(items, item)
		if len(items) > 100 {
			return nil, errors.New("decode GitHub issue list: page exceeds requested 100 items")
		}
	}
	token, err = decoder.Token()
	if err != nil {
		return nil, fmt.Errorf("decode GitHub issue list end: %w", err)
	}
	if delim, ok := token.(json.Delim); !ok || delim != ']' {
		return nil, errors.New("decode GitHub issue list end: array is not closed")
	}
	var trailing any
	if err := decoder.Decode(&trailing); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, errors.New("decode GitHub issue list: trailing data after array")
		}
		return nil, fmt.Errorf("decode GitHub issue list trailing data: %w", err)
	}
	return items, nil
}
