package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// Never return a Git transport's stderr to a browser or a paired device.
// It can include URLs rewritten by the host, credential helper output and
// local paths. Only the selected machine's Git configuration is used.
var (
	ErrCloneFailed = errors.New("could not clone the project on the selected host")
	ErrCloneHead   = errors.New("the repository has no readable default branch commit")
)

// StageClone creates a private source and one detached checkout. The caller
// validates the credential-free URL and reserves the request before entry.
// Unlike a retryable pool provision this is always a new task: never reset
// an existing directory, reuse an old HEAD, or initiate a second transfer.
func StageClone(ctx context.Context, state, id, source string) (Workspace, func(), error) {
	repo, err := ProvisionSourceRepositoryPath(state, id)
	if err != nil {
		return Workspace{}, nil, err
	}
	dir := filepath.Dir(repo)
	if real, err := resolvePath(dir); err != nil || real != dir {
		return Workspace{}, nil, errors.New("clone directory unavailable")
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		return Workspace{}, nil, err
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return Workspace{}, nil, err
	}
	staged := false
	defer func() {
		if !staged {
			_ = os.RemoveAll(dir)
		}
	}()

	protocols := "https:ssh"
	if strings.HasPrefix(source, "file:///") {
		protocols = "file"
	}
	env := []string{"GIT_TERMINAL_PROMPT=0", "GIT_ALLOW_PROTOCOL=" + protocols, "GCM_INTERACTIVE=never"}
	if os.Getenv("GIT_SSH_COMMAND") == "" && os.Getenv("GIT_SSH") == "" {
		env = append(env, "GIT_SSH_COMMAND=ssh -oBatchMode=yes -oStrictHostKeyChecking=yes")
	}
	// No checkout here: create the files once, in the task worktree. Do
	// not recursively fetch arbitrary submodule URLs from the repository.
	if _, err := runGitEnv(ctx, dir, false, env, "clone", "--no-checkout", "--no-recurse-submodules", "--", source, repo); err != nil {
		return Workspace{}, nil, ErrCloneFailed
	}
	branch, commit, err := InspectBranch(ctx, repo, "")
	if err != nil {
		return Workspace{}, nil, ErrCloneHead
	}
	w, err := prepare(ctx, repo, state, false, id, "", commit, false)
	if err != nil {
		return Workspace{}, nil, err
	}
	w.CloneURL, w.CloneBranch = source, branch
	staged = true
	// Before workspace.json publication both directories belong only to
	// this request, including the worktree registration in the source.
	discard := func() {
		_ = os.RemoveAll(filepath.Dir(w.Path))
		_ = os.RemoveAll(dir)
	}
	return w, discard, nil
}
