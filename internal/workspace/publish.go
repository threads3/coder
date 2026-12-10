package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ValidatePublishBranch validates a branch name with Git's own ref rules.
// Publish never derives ref syntax through shell interpolation, but explicit
// validation is still important because the branch becomes part of a refspec
// and of same-repository pull-request head metadata.
func ValidatePublishBranch(ctx context.Context, repository, branch string) error {
	if strings.TrimSpace(branch) != branch || branch == "" || len(branch) > 200 {
		return fmt.Errorf("invalid publish branch %q", branch)
	}
	if _, err := gitOffline(ctx, repository, "check-ref-format", "--branch", branch); err != nil {
		return fmt.Errorf("invalid publish branch %q: %w", branch, err)
	}
	return nil
}

// MaterializePatchCommit turns the reviewed patch artifact into one commit in
// the task repository without mutating the original task worktree or index.
// The temporary worktree shares the repository object database, so the pushed
// commit remains available after cleanup. Applying the serialized patch—rather
// than running git add in the task worktree—is the integrity boundary: files
// excluded by patch hygiene cannot re-enter the published commit.
func MaterializePatchCommit(ctx context.Context, w Workspace, patch, message string) (commit string, cleanup func() error, err error) {
	if patch == "" {
		return "", nil, errors.New("cannot publish an empty patch")
	}
	if strings.TrimSpace(message) == "" {
		return "", nil, errors.New("cannot publish with an empty commit message")
	}
	head, err := git(ctx, w.Path, "rev-parse", "HEAD")
	if err != nil {
		return "", nil, err
	}
	if head != w.Base {
		return "", nil, fmt.Errorf("task HEAD %s does not match base commit %s; publish only supports the reviewed uncommitted patch", head, w.Base)
	}
	tmp, err := os.MkdirTemp("", "coder-publish-*")
	if err != nil {
		return "", nil, err
	}
	worktree := filepath.Join(tmp, "worktree")
	cleanupWorktree := func() error {
		_, removeErr := gitOffline(context.Background(), w.Repository, "worktree", "remove", "--force", "--", worktree)
		return errors.Join(removeErr, os.RemoveAll(tmp))
	}
	success := false
	defer func() {
		if !success {
			_ = cleanupWorktree()
		}
	}()
	if _, err := gitOffline(ctx, w.Repository, "worktree", "add", "--detach", "--", worktree, w.Base); err != nil {
		return "", nil, fmt.Errorf("create publish worktree: %w", err)
	}
	patchPath := filepath.Join(tmp, "patch.diff")
	if err := os.WriteFile(patchPath, []byte(patch), 0o600); err != nil {
		return "", nil, err
	}
	if _, err := git(ctx, worktree, "apply", "--", patchPath); err != nil {
		return "", nil, fmt.Errorf("apply reviewed patch in publish worktree: %w", err)
	}
	if _, err := git(ctx, worktree, "add", "-f", "-A", "--", "."); err != nil {
		return "", nil, fmt.Errorf("stage reviewed patch in publish worktree: %w", err)
	}
	name, nameErr := git(ctx, worktree, "config", "--get", "user.name")
	email, emailErr := git(ctx, worktree, "config", "--get", "user.email")
	if nameErr != nil || emailErr != nil || strings.TrimSpace(name) == "" || strings.TrimSpace(email) == "" {
		return "", nil, errors.New("git user.name and user.email must be configured before publishing; coder does not invent the operator's identity")
	}
	if _, err := git(ctx, worktree, "-c", "commit.gpgSign=false", "commit", "-q", "-m", message); err != nil {
		return "", nil, fmt.Errorf("commit reviewed patch: %w", err)
	}
	commit, err = git(ctx, worktree, "rev-parse", "HEAD")
	if err != nil {
		return "", nil, err
	}
	success = true
	return commit, cleanupWorktree, nil
}

// OriginURL reads the task repository's origin for repository identity
// validation. Publish compares this URL itself instead of trusting paths or
// issue text: a same-named local mirror must not silently receive the branch.
func OriginURL(ctx context.Context, w Workspace) (string, error) {
	// Read configuration rather than `git remote get-url`: url.insteadOf rules
	// are a transport rewrite, not the repository identity the operator chose.
	// Expanding them here would make a local mirror look like the canonical
	// GitHub remote (or, as in offline tests, hide the canonical remote).
	remote, err := git(ctx, w.Repository, "config", "--get", "remote.origin.url")
	if err != nil {
		return "", fmt.Errorf("read origin remote: %w", err)
	}
	return strings.TrimSpace(remote), nil
}

// PushURL reads the exact URL git push will use. A fetch URL that names the
// canonical repository does not make a separate pushurl safe, so publish must
// validate this value independently before offering credentials.
func PushURL(ctx context.Context, w Workspace) (string, error) {
	pushURL, err := git(ctx, w.Repository, "config", "--get", "remote.origin.pushurl")
	if err != nil || strings.TrimSpace(pushURL) == "" {
		return OriginURL(ctx, w)
	}
	return strings.TrimSpace(pushURL), nil
}

// CommitTree returns the tree object for a commit in the task repository.
// Publish compares trees rather than commit IDs when recovering an existing
// remote branch: committer timestamps make re-materialized commits differ even
// when they encode exactly the same reviewed patch.
func CommitTree(ctx context.Context, w Workspace, commit string) (string, error) {
	if !validCommitID(commit) {
		return "", fmt.Errorf("invalid commit id %q", commit)
	}
	tree, err := gitOffline(ctx, w.Repository, "rev-parse", commit+"^{tree}")
	if err != nil {
		return "", fmt.Errorf("resolve publish commit tree: %w", err)
	}
	return strings.TrimSpace(tree), nil
}

// CommitAuthorship is the non-time identity metadata which affects whether a
// generated commit is acceptable to the operator and hosting provider. Dates
// intentionally remain outside this value: publish recovery must tolerate a
// retry in a later second, while an author/committer correction must produce
// a fresh candidate rather than reusing a rejected pending object.
type CommitAuthorship struct {
	AuthorName     string
	AuthorEmail    string
	CommitterName  string
	CommitterEmail string
}

// ReadCommitAuthorship reads exact author and committer identities from the
// commit object itself rather than pretty-printed log output. Display output
// is subject to i18n.logOutputEncoding (including UTF-16/UTF-32), while the
// object header preserves the identity bytes whose correction must force a
// fresh publish candidate.
func ReadCommitAuthorship(ctx context.Context, w Workspace, commit string) (CommitAuthorship, error) {
	if !validCommitID(commit) {
		return CommitAuthorship{}, fmt.Errorf("invalid commit id %q", commit)
	}
	raw, err := runGit(ctx, w.Repository, true, "cat-file", "commit", commit)
	if err != nil {
		return CommitAuthorship{}, fmt.Errorf("read publish commit object: %w", err)
	}
	headers, _, found := strings.Cut(raw, "\n\n")
	if !found {
		return CommitAuthorship{}, errors.New("publish commit object is missing its header/message separator")
	}
	var authorLine, committerLine string
	for line := range strings.Lines(headers) {
		if strings.HasPrefix(line, "author ") {
			authorLine = line
		} else if strings.HasPrefix(line, "committer ") {
			committerLine = line
		}
	}
	if authorLine == "" || committerLine == "" {
		return CommitAuthorship{}, errors.New("publish commit object is missing author or committer identity")
	}
	authorName, authorEmail, err := parseCommitIdentity(authorLine, "author")
	if err != nil {
		return CommitAuthorship{}, err
	}
	committerName, committerEmail, err := parseCommitIdentity(committerLine, "committer")
	if err != nil {
		return CommitAuthorship{}, err
	}
	return CommitAuthorship{AuthorName: authorName, AuthorEmail: authorEmail, CommitterName: committerName, CommitterEmail: committerEmail}, nil
}

func parseCommitIdentity(line, kind string) (name, email string, err error) {
	value, found := strings.CutPrefix(line, kind+" ")
	if !found {
		return "", "", fmt.Errorf("commit identity does not use %s header", kind)
	}
	open := strings.LastIndexByte(value, '<')
	close := strings.LastIndexByte(value, '>')
	if open < 0 || close < open {
		return "", "", fmt.Errorf("commit %s identity is malformed", kind)
	}
	stamp := strings.Fields(value[close+1:])
	if len(stamp) != 2 || !decimalDigits(stamp[0]) || !gitTimezone(stamp[1]) {
		return "", "", fmt.Errorf("commit %s identity timestamp is malformed", kind)
	}
	return strings.TrimSuffix(value[:open], " "), value[open+1 : close], nil
}

func decimalDigits(value string) bool {
	if value == "" {
		return false
	}
	for _, r := range value {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

func gitTimezone(value string) bool {
	if len(value) != 5 || value[0] != '+' && value[0] != '-' {
		return false
	}
	return decimalDigits(value[1:])
}

// CommitMessage returns the byte-exact commit message. `git show --format=%B`
// is display output and appends formatting newlines, which would make two
// otherwise identical generated commits compare unequal after timestamps make
// their IDs differ. Reading the commit object preserves the reviewed message
// exactly instead of comparing presentation text.
func CommitMessage(ctx context.Context, w Workspace, commit string) (string, error) {
	if !validCommitID(commit) {
		return "", fmt.Errorf("invalid commit id %q", commit)
	}
	raw, err := runGit(ctx, w.Repository, true, "cat-file", "commit", commit)
	if err != nil {
		return "", fmt.Errorf("read publish commit object: %w", err)
	}
	_, message, found := strings.Cut(raw, "\n\n")
	if !found {
		return "", errors.New("publish commit object is missing its header/message separator")
	}
	// Git canonicalizes commit objects to end in one newline even when the
	// `-m` input does not. Publish messages are generated in that canonical
	// input form, so remove the storage terminator without hiding any further
	// intentional blank lines.
	return strings.TrimSuffix(message, "\n"), nil
}

func validCommitID(commit string) bool {
	if len(commit) != 40 && len(commit) != 64 {
		return false
	}
	for _, r := range commit {
		if r >= '0' && r <= '9' || r >= 'a' && r <= 'f' {
			continue
		}
		return false
	}
	return true
}

// githubCredentialHelperScript answers only canonical github.com HTTPS
// credential requests. Git may rewrite even a canonical configured URL through
// url.insteadOf or remote.pushurl before asking for credentials; echoing the
// token unconditionally would turn those rewrite features into a token
// exfiltration path. Returning no credentials is fail-closed: the push fails
// instead of authenticating an unexpected host with a GitHub token.
func githubCredentialHelperScript() string {
	return `#!/bin/sh
protocol=
host=
while IFS='=' read -r key value; do
  case "$key" in
    protocol) protocol=$value ;;
    host) host=$value ;;
  esac
done
host=$(printf '%s' "$host" | tr '[:upper:]' '[:lower:]')
if [ "$protocol" = https ] && [ "$host" = github.com ]; then
  printf '%s\n' 'username=x-access-token'
  printf '%s\n' "password=$CODER_GITHUB_TOKEN"
fi
`
}

// PushCommit pushes exactly one already-materialized commit to a new remote
// branch. Its conditional lease permits creation only and never overwrites an
// existing ref. HTTPS authentication uses a temporary
// credential helper that reads the token from this process's environment; the
// helper file contains no secret and the token never appears in argv, task
// records, patch metadata, or the PR body.
func PushCommit(ctx context.Context, w Workspace, branch, commit, token string) error {
	return pushCommit(ctx, w, branch, commit, "", token)
}

// UpdateCommit force-updates an existing publish branch, but only if the
// remote ref still equals expected. The expected value is the head observed
// after validating that it matches the locally recorded publication. This is
// a compare-and-swap boundary: reviewer or operator commits racing with the
// lookup make the push fail instead of being overwritten.
func UpdateCommit(ctx context.Context, w Workspace, branch, commit, expected, token string) error {
	if !validCommitID(expected) {
		return fmt.Errorf("invalid expected publish branch commit %q", expected)
	}
	return pushCommit(ctx, w, branch, commit, expected, token)
}

func pushCommit(ctx context.Context, w Workspace, branch, commit, expected, token string) error {
	if err := ValidatePublishBranch(ctx, w.Repository, branch); err != nil {
		return err
	}
	if !validCommitID(commit) {
		return fmt.Errorf("invalid publish commit %q", commit)
	}
	if _, err := gitOffline(ctx, w.Repository, "cat-file", "-e", commit+"^{commit}"); err != nil {
		return fmt.Errorf("publish commit is not present in the task repository: %w", err)
	}
	remote, err := PushURL(ctx, w)
	if err != nil {
		return err
	}
	args := []string{}
	env := []string{"GIT_TERMINAL_PROMPT=0"}
	if strings.HasPrefix(strings.ToLower(remote), "https://") && token != "" {
		if strings.TrimSpace(token) != token || strings.ContainsAny(token, "\r\n\x00") {
			return errors.New("GitHub token contains whitespace or control characters")
		}
		helper, err := os.CreateTemp("", "coder-git-credential-*")
		if err != nil {
			return err
		}
		helperPath := helper.Name()
		script := githubCredentialHelperScript()
		_, writeErr := helper.WriteString(script)
		closeErr := helper.Close()
		if err := errors.Join(writeErr, closeErr); err != nil {
			_ = os.Remove(helperPath)
			return err
		}
		if err := os.Chmod(helperPath, 0o700); err != nil {
			_ = os.Remove(helperPath)
			return err
		}
		defer os.Remove(helperPath)
		// The empty helper first clears inherited configuration; the temporary
		// helper then becomes the only credential source for this one process.
		args = append(args, "-c", "credential.helper=", "-c", "credential.helper="+helperPath)
		env = append(env, "CODER_GITHUB_TOKEN="+token)
	}
	// The lease with an empty expected value means "create only": it wins the
	// race with another writer who creates the branch after our API lookup, but
	// it never overwrites an existing ref. Update mode instead supplies the
	// exact observed head, making publication a compare-and-swap rather than a
	// blind force push. --no-follow-tags likewise keeps the publication surface
	// exactly one branch even when the operator enables push.followTags globally.
	args = append(args, "push", "--no-follow-tags", "--force-with-lease=refs/heads/"+branch+":"+expected, "--", "origin", commit+":refs/heads/"+branch)
	if _, err := runGitEnv(ctx, w.Repository, false, env, args...); err != nil {
		return fmt.Errorf("push publish branch: %w", err)
	}
	return nil
}
