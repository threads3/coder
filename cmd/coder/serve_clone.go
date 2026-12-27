package main

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"unicode"

	"github.com/threads3/coder/internal/workspace"
)

var gitShortURL = regexp.MustCompile("^git@([a-zA-Z0-9._-]+):([a-zA-Z0-9._-]+/[a-zA-Z0-9._/-]+)$")

// A clone belongs to the selected service. Validate both before forwarding
// to a peer and on the receiving host. A paired caller must use the existing
// checked path flow for host files, never a file URL to bypass that review.
func directCloneURL(raw string, paired bool) string {
	if len(raw) > 4096 || strings.ContainsAny(raw, "\\?#") || strings.IndexFunc(raw, unicode.IsSpace) >= 0 {
		return ""
	}
	if match := gitShortURL.FindStringSubmatch(raw); match != nil {
		raw = "ssh://git@" + match[1] + "/" + match[2]
	}
	if validateProvisionCloneSource(raw) != nil {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Path == "/" || strings.Contains(u.Path, "\\") || strings.IndexFunc(u.Path, unicode.IsControl) >= 0 {
		return ""
	}
	if u.Scheme == "file" {
		if paired || !strings.HasPrefix(raw, "file:///") || strings.HasPrefix(u.Path, "//") {
			return ""
		}
	} else if !strings.HasPrefix(raw, u.Scheme+"://") || u.Hostname() == "" || strings.HasPrefix(u.Hostname(), "-") {
		return ""
	}
	if u.User != nil && (u.User.Username() == "" || strings.HasPrefix(u.User.Username(), "-") ||
		strings.ContainsAny(u.User.Username(), "\\/@:") || strings.IndexFunc(u.User.Username(), func(r rune) bool {
		return unicode.IsControl(r) || unicode.IsSpace(r)
	}) >= 0) {
		return ""
	}
	return raw
}

func validateDirectClone(w http.ResponseWriter, req serviceIntakeRequest, paired bool) (string, bool) {
	if req.CloneURL == "" || !paired && strings.TrimSpace(req.Placement) != "" {
		return "", true
	}
	if req.Repo != "" || req.InPlace || req.Placement != "" || req.BaseCommit != "" || req.BaseBranch != "" {
		writeServiceFieldError(w, 400, "clone_url", "clone_conflict", "choose a Git URL or an existing project, not both")
		return "", false
	}
	source := directCloneURL(req.CloneURL, paired)
	if source == "" {
		writeServiceFieldError(w, 400, "clone_url", "clone_invalid", "use an HTTPS or SSH Git URL without credentials, query or fragment")
		return "", false
	}
	return source, true
}

func writeCloneError(w http.ResponseWriter, ctx context.Context, err error) {
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		writeServiceFieldError(w, 408, "clone_url", "clone_timeout", "project preparation timed out on the selected host")
	case errors.Is(err, workspace.ErrCloneHead):
		writeServiceFieldError(w, 422, "clone_url", "clone_empty", "check that the default branch has a commit")
	case errors.Is(err, workspace.ErrCloneFailed):
		writeServiceFieldError(w, 422, "clone_url", "clone_failed", "check the repository URL, network and Git access on the selected host")
	default:
		writeServiceFieldError(w, 422, "clone_url", "clone_workspace", "could not prepare the checkout on the selected host")
	}
}
