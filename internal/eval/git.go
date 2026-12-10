package eval

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

// mirrorFetchMu serializes mirror creation and fetch updates. Several cases
// can share one repository in a concurrent run; allowing them to fetch into
// the same bare mirror concurrently would make git compete for refs and object
// locks. Cloning out of an already updated mirror is safe and remains parallel.
var mirrorFetchMu sync.Mutex

// prepareGitCheckout materializes one base-commit checkout. The mirror cache
// is shared across runs, while the returned checkout is a normal independent
// clone whose object database does not hardlink back into the cache.
func prepareGitCheckout(ctx context.Context, c Case, dest, cacheDir string) error {
	if cacheDir == "" {
		return errors.New("repository cache directory is required")
	}
	repoParts := strings.Split(c.Repo, "/")
	if len(repoParts) != 2 || !safeGitHubName(repoParts[0]) || !safeGitHubName(repoParts[1]) {
		return fmt.Errorf("repo %q must have safe owner/name form", c.Repo)
	}
	mirror := filepath.Join(cacheDir, repoParts[0]+"__"+repoParts[1]+".git")
	cloneURL := c.CloneURL
	if cloneURL == "" {
		cloneURL = "https://github.com/" + c.Repo + ".git"
	}

	mirrorFetchMu.Lock()
	_, statErr := os.Stat(mirror)
	if errors.Is(statErr, os.ErrNotExist) {
		if err := os.MkdirAll(cacheDir, 0o755); err != nil {
			mirrorFetchMu.Unlock()
			return err
		}
		// Clone to a temporary sibling first. A failed or interrupted clone must
		// never look like a valid cache entry to a later evaluation run.
		tmp, err := os.MkdirTemp(cacheDir, ".clone-")
		if err != nil {
			mirrorFetchMu.Unlock()
			return err
		}
		_ = os.Remove(tmp)
		_, err = gitOutput(ctx, "", "clone", "--mirror", "--", cloneURL, tmp)
		if err == nil {
			err = os.Rename(tmp, mirror)
		}
		if err != nil {
			_ = os.RemoveAll(tmp)
			mirrorFetchMu.Unlock()
			return fmt.Errorf("mirror %s: %w", c.Repo, err)
		}
	} else if statErr != nil {
		mirrorFetchMu.Unlock()
		return statErr
	} else {
		// Base commits are immutable content-addressed objects. If the mirror
		// already has this one, fetching every case would only serialize workers
		// and add network time without changing the checkout. Fetch only when the
		// object is absent (for example a partial or interrupted cache).
		if _, err := gitOutput(ctx, mirror, "cat-file", "-e", c.BaseCommit+"^{commit}"); err != nil {
			if _, err := gitOutput(ctx, mirror, "fetch", "--prune", "origin"); err != nil {
				mirrorFetchMu.Unlock()
				return fmt.Errorf("update mirror %s: %w", c.Repo, err)
			}
		}
	}
	mirrorFetchMu.Unlock()

	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	if _, err := gitOutput(ctx, "", "clone", "--no-hardlinks", "--", mirror, dest); err != nil {
		return fmt.Errorf("clone mirror for %s: %w", c.InstanceID, err)
	}
	if _, err := gitOutput(ctx, dest, "checkout", "--detach", c.BaseCommit); err != nil {
		return fmt.Errorf("checkout %s at %s: %w", c.InstanceID, c.BaseCommit, err)
	}
	return nil
}

// prepareBaselineWorktree materializes a second checkout of the same base
// commit for before/after test comparison. It is a git worktree rather than a
// full clone, so large repository objects remain shared while test execution
// still gets an independent mutable working directory. Like the primary
// workspace, an existing path is never cleaned or overwritten: output
// directories are operator artifacts and may contain inspection edits.
func prepareBaselineWorktree(ctx context.Context, workspace, baseCommit, dest string) error {
	if _, err := os.Lstat(dest); err == nil {
		return fmt.Errorf("baseline checkout %q already exists", dest)
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect baseline checkout: %w", err)
	}
	if _, err := gitOutput(ctx, workspace, "worktree", "add", "--detach", dest, baseCommit); err != nil {
		return fmt.Errorf("create baseline worktree at %s: %w", baseCommit, err)
	}
	return nil
}

// gitOutput runs git with repository-hostile environment variables removed.
// Stdout is returned byte-for-byte; callers that expect a scalar must trim it
// themselves. Patch extraction depends on this distinction because removing
// the final newline corrupts the last hunk line in a unified diff.
// In particular, a caller invoking coder from inside another git operation must
// not leak GIT_DIR or GIT_WORK_TREE into benchmark checkouts.
func gitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	cmd.Env = slices.DeleteFunc(cmd.Environ(), func(entry string) bool {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "GIT_DIR", "GIT_COMMON_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_PREFIX":
			return true
		default:
			return false
		}
	})
	// Evaluation must never block on a hidden credential prompt. Missing access
	// should become an error in the report, not a hung benchmark worker.
	cmd.Env = append(cmd.Env, "GIT_TERMINAL_PROMPT=0")
	out, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return "", fmt.Errorf("git %s: %w: %s", args[0], err, strings.TrimSpace(string(exit.Stderr)))
		}
		return "", fmt.Errorf("git %s: %w", args[0], err)
	}
	return string(out), nil
}

// safeGitHubName is deliberately stricter than GitHub's exact repository
// rules. Besides rejecting malformed input, it prevents a custom dataset row
// such as "../x" from escaping the mirror cache through filepath.Join.
func safeGitHubName(part string) bool {
	if part == "" || part == "." || part == ".." {
		return false
	}
	for _, r := range part {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.' {
			continue
		}
		return false
	}
	return true
}
