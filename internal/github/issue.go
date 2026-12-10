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

type issueResponse struct {
	Number    int       `json:"number"`
	Title     string    `json:"title"`
	Body      string    `json:"body"`
	HTMLURL   string    `json:"html_url"`
	State     string    `json:"state"`
	User      User      `json:"user"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	Comments  int       `json:"comments"`
	// PullRequest is the API's discriminator between issues and pull requests.
	// Pull-request URLs share the /issues API endpoint, so accepting them here
	// would silently turn review metadata into an issue-intake prompt.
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
	Title     string
	Body      string
	HTMLURL   string
	State     string
	Author    string
	CreatedAt time.Time
	UpdatedAt time.Time
	Comments  []Comment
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
	return Issue{
		Reference:         ref,
		Title:             issueJSON.Title,
		Body:              issueJSON.Body,
		HTMLURL:           issueJSON.HTMLURL,
		State:             issueJSON.State,
		Author:            issueJSON.User.Login,
		CreatedAt:         issueJSON.CreatedAt,
		UpdatedAt:         issueJSON.UpdatedAt,
		Comments:          comments,
		TruncatedComments: truncated,
	}, nil
}

func (c Client) getJSON(ctx context.Context, endpoint string, out any) error {
	client := c.HTTPClient
	if client == nil {
		// CLI intake must fail rather than occupy a task forever when GitHub or
		// the local network stalls. Callers with stricter service-level needs can
		// inject their own client in tests or future embedding code.
		client = &http.Client{Timeout: 20 * time.Second}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("read GitHub issue: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("read GitHub issue: %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	decoder := json.NewDecoder(io.LimitReader(resp.Body, 4<<20))
	if err := decoder.Decode(out); err != nil {
		return fmt.Errorf("decode GitHub issue response: %w", err)
	}
	return nil
}
