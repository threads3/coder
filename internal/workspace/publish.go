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
	cleanup = func() error {
		_, removeErr := gitOffline(context.Background(), w.Repository, "worktree", "remove", "--force", "--", worktree)
		return errors.Join(removeErr, os.RemoveAll(tmp))
	}
	success := false
	defer func() {
		if !success {
			_ = cleanup()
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
	if _, err := git(ctx, worktree, "add", "-A", "--", "."); err != nil {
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
	return commit, cleanup, nil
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

// CommitTree returns the tree object for a commit in the task repository.
// Publish compares trees rather than commit IDs when recovering an existing
// remote branch: committer timestamps make re-materialized commits differ even
// when they encode exactly the same reviewed patch.
func CommitTree(ctx context.Context, w Workspace, commit string) (string, error) {
	tree, err := gitOffline(ctx, w.Repository, "rev-parse", commit+"^{tree}")
	if err != nil {
		return "", fmt.Errorf("resolve publish commit tree: %w", err)
	}
	return strings.TrimSpace(tree), nil
}

// CommitMessage returns the complete commit message. Recovery compares it in
// addition to the tree so an unrelated branch cannot be adopted merely by
// copying the same source content into a differently labeled commit.
func CommitMessage(ctx context.Context, w Workspace, commit string) (string, error) {
	message, err := gitOffline(ctx, w.Repository, "show", "-s", "--format=%B", commit)
	if err != nil {
		return "", fmt.Errorf("read publish commit message: %w", err)
	}
	return message, nil
}

// PushCommit pushes exactly one already-materialized commit to a new remote
// branch. It is intentionally non-forced. HTTPS authentication uses a temporary
// credential helper that reads the token from this process's environment; the
// helper file contains no secret and the token never appears in argv, task
// records, patch metadata, or the PR body.
func PushCommit(ctx context.Context, w Workspace, branch, commit, token string) error {
	if err := ValidatePublishBranch(ctx, w.Repository, branch); err != nil {
		return err
	}
	if strings.TrimSpace(commit) != commit || len(commit) < 40 {
		return fmt.Errorf("invalid publish commit %q", commit)
	}
	if _, err := gitOffline(ctx, w.Repository, "cat-file", "-e", commit+"^{commit}"); err != nil {
		return fmt.Errorf("publish commit is not present in the task repository: %w", err)
	}
	remote, err := OriginURL(ctx, w)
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
		script := "#!/bin/sh\nprintf '%s\\n' 'username=x-access-token'\nprintf '%s\\n' \"password=$CODER_GITHUB_TOKEN\"\n"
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
	args = append(args, "push", "--", "origin", commit+":refs/heads/"+branch)
	if _, err := runGitEnv(ctx, w.Repository, false, env, args...); err != nil {
		return fmt.Errorf("push publish branch: %w", err)
	}
	return nil
}
