package workspace

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// SessionBackendSharedSQL marks tasks whose durable conversation lives in the
// single-host service SQL database rather than a per-project JSONL directory.
const SessionBackendSharedSQL = "shared-sql"

// Workspace identifies a task's checkout and its starting revision.
type Workspace struct {
	ID           string `json:"task_id"`
	Repository   string `json:"repository"`
	Path         string `json:"workspace"`
	Base         string `json:"base_commit"`
	InPlace      bool   `json:"in_place"`
	GitCommonDir string `json:"git_common_dir,omitempty"`
	Thread       string `json:"thread_id,omitempty"`
	// SessionBackend records which durable thread backend this task was
	// launched against. Empty means the original per-project JSONL layout and is
	// kept for pre-service task records; shared-sql means the service database
	// under the coder state directory. The marker is essential migration
	// metadata: opening an old JSONL thread through the SQL service store (or
	// the reverse) would look like a missing conversation rather than a backend
	// mismatch.
	SessionBackend string `json:"session_backend,omitempty"`
	// SessionStoreBackend is the non-secret SQL backend family selected when a
	// shared-sql task was launched. Empty means the original SQLite service
	// database because network backends did not exist for pre-backend-selection
	// records. The credential-bearing DSN is deliberately not duplicated here;
	// this marker only prevents a later operator configuration change from
	// making resume silently search the wrong database family.
	SessionStoreBackend string `json:"session_store_backend,omitempty"`
	// SessionStoreEndpoint is the non-secret logical network endpoint (host or
	// socket plus database/schema identity, never the password) selected at
	// launch. It lets resume and restore distinguish credential rotation on the
	// same database from pointing the same backend family at a different
	// database. SQLite leaves it empty because the fixed service path is already
	// part of the local state layout.
	SessionStoreEndpoint string `json:"session_store_endpoint,omitempty"`
	Model                string `json:"model,omitempty"`
	ApprovalMode         string `json:"approval_mode,omitempty"`
	Checkpoint           string `json:"checkpoint_id,omitempty"`
	// Budget and fallback settings are launch-time product policy. They must
	// live in the durable task record rather than only in the first CLI process:
	// coder resume reconstructs the session in a new process and would otherwise
	// silently continue with unlimited spend or without the configured backups.
	// Duration is encoded by encoding/json as nanoseconds, exact but compact.
	BudgetMaxTurns        int           `json:"budget_max_turns,omitempty"`
	BudgetMaxInputTokens  int           `json:"budget_max_input_tokens,omitempty"`
	BudgetMaxOutputTokens int           `json:"budget_max_output_tokens,omitempty"`
	BudgetMaxDuration     time.Duration `json:"budget_max_duration_ns,omitempty"`
	BudgetMaxCostUSD      float64       `json:"budget_max_cost_usd,omitempty"`
	FallbackModels        []string      `json:"fallback_models,omitempty"`
	// SandboxNetwork and SandboxReadRoots are also launch-time product policy.
	// Persisting them keeps resume semantics exact: a task approved for
	// dependency installation does not silently lose network access after a
	// restart, and a task launched offline does not gain it merely because the
	// user later changes CLI defaults. Read roots are already canonical host
	// paths validated by the CLI; they are not user-controlled workspace input.
	SandboxNetwork   bool     `json:"sandbox_network,omitempty"`
	SandboxReadRoots []string `json:"sandbox_read_roots,omitempty"`
	// Policy is the exact merged user policy snapshot selected at launch. It is
	// stored as raw canonical JSON so workspace does not depend on the adapter or
	// framework layers; resume passes the bytes back to the same parser instead
	// of rereading mutable user policy files.
	Policy json.RawMessage `json:"policy,omitempty"`
	// Issue metadata is reproducibility and review context, not a credential or
	// a mutable prompt snapshot. The durable thread log remains the source of
	// truth for the exact issue content the model received; these fields make
	// task listing, patch artifacts, and future GitHub automation auditable
	// without parsing model prompts.
	IssueURL        string `json:"issue_url,omitempty"`
	IssueRepository string `json:"issue_repository,omitempty"`
	IssueNumber     int    `json:"issue_number,omitempty"`
	IssueTitle      string `json:"issue_title,omitempty"`
	// Publication metadata is written only after the operator explicitly runs
	// task publish. It makes retries idempotent and leaves a durable audit trail
	// without storing any credential. PublishedCommit is the exact commit whose
	// tree was materialized from the reviewed patch artifact.
	PublishedURL    string    `json:"published_url,omitempty"`
	PublishedBranch string    `json:"published_branch,omitempty"`
	PublishedCommit string    `json:"published_commit,omitempty"`
	PublishedAt     time.Time `json:"published_at,omitempty"`
	// PublishPendingCommits are candidates recorded locally immediately before
	// update pushes. They are outcome-unknown recovery state: after a crash, an
	// exact remote match proves the commit object is coder's interrupted update
	// even though timestamps prevented the retry from deriving the same ID. A
	// list is required because a retry can start another conditional push while
	// an earlier interrupted push is still in flight.
	PublishPendingCommits []string `json:"publish_pending_commits,omitempty"`
	// PublishUpdatedAt records the latest explicit publish --update completion.
	// It is separate from PublishedAt so the original publication audit time is
	// not rewritten by later reviewed revisions.
	PublishUpdatedAt time.Time `json:"publish_updated_at,omitempty"`
}

func StateDir() (string, error) {
	if dir := os.Getenv("CODER_HOME"); dir != "" {
		return filepath.Abs(dir)
	}
	if dir := os.Getenv("XDG_STATE_HOME"); filepath.IsAbs(dir) {
		return filepath.Join(dir, "coder"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "state", "coder"), nil
}

// Prepare retains the task directory and worktree for review after the run.
func Prepare(ctx context.Context, dir, state string, inPlace bool) (Workspace, error) {
	root, err := git(ctx, dir, "rev-parse", "--show-toplevel")
	if err != nil {
		return Workspace{}, fmt.Errorf("find Git worktree: %w", err)
	}
	base, err := git(ctx, root, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return Workspace{}, fmt.Errorf("resolve starting commit: %w", err)
	}
	common, err := git(ctx, root, "rev-parse", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return Workspace{}, fmt.Errorf("resolve Git metadata: %w", err)
	}
	common, err = resolvePath(common)
	if err != nil {
		return Workspace{}, fmt.Errorf("resolve Git metadata: %w", err)
	}
	list, err := git(ctx, root, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return Workspace{}, err
	}
	state, err = resolvePath(state)
	if err != nil {
		return Workspace{}, fmt.Errorf("resolve state directory: %w", err)
	}
	for item := range strings.SplitSeq(list, "\x00") {
		path, ok := strings.CutPrefix(item, "worktree ")
		if !ok {
			continue
		}
		path, err = resolvePath(path)
		if err != nil {
			return Workspace{}, err
		}
		if rel, err := filepath.Rel(path, state); err == nil && filepath.IsLocal(rel) {
			return Workspace{}, fmt.Errorf("coder state directory %q must be outside Git worktree %q", state, path)
		}
	}
	tasks, err := resolvePath(filepath.Join(state, "tasks"))
	if err != nil {
		return Workspace{}, err
	}
	if tasks != filepath.Join(state, "tasks") {
		return Workspace{}, errors.New("coder tasks directory must not relocate through a symlink")
	}
	if err := os.MkdirAll(tasks, 0o700); err != nil {
		return Workspace{}, err
	}
	task, err := os.MkdirTemp(tasks, "task-")
	if err != nil {
		return Workspace{}, err
	}
	w := Workspace{ID: filepath.Base(task), Repository: root, Path: root, Base: base, InPlace: inPlace, GitCommonDir: common}
	if !inPlace {
		w.Path = filepath.Join(task, "worktree")
		if _, err := git(ctx, root, "worktree", "add", "--detach", "--", w.Path, base); err != nil {
			return Workspace{}, fmt.Errorf("create task worktree: %w", err)
		}
		if err := populateSubmodules(ctx, root, w.Path); err != nil {
			return Workspace{}, err
		}
	}
	if err := w.save(task); err != nil {
		return Workspace{}, fmt.Errorf("record task workspace: %w", err)
	}
	return w, nil
}

func (w Workspace) save(task string) error {
	b, err := json.MarshalIndent(w, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(task, ".workspace-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(append(b, '\n'))
	if err == nil {
		err = f.Sync()
	}
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), filepath.Join(task, "workspace.json")); err != nil {
		return err
	}
	// Rename alone does not guarantee that the new directory entry survives a
	// host crash. Publication recovery depends on pre-push metadata being
	// durable before the outward write, so sync the containing directory as the
	// final half of the atomic file replacement.
	dir, err := os.Open(task)
	if err != nil {
		return err
	}
	syncErr := dir.Sync()
	closeErr := dir.Close()
	return errors.Join(syncErr, closeErr)
}

func resolvePath(path string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err == nil {
		return resolved, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	if _, statErr := os.Lstat(path); !errors.Is(statErr, os.ErrNotExist) {
		return "", err
	}
	resolved, err = resolvePath(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	return filepath.Join(resolved, filepath.Base(path)), nil
}

func git(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := runGit(ctx, dir, false, args...)
	return strings.TrimSuffix(out, "\n"), err
}

func gitOffline(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := runGit(ctx, dir, true, args...)
	return strings.TrimSuffix(out, "\n"), err
}

// runGit returns stdout byte-for-byte; callers that display scalar values use
// the git/gitOffline wrappers to remove one trailing newline.
func runGit(ctx context.Context, dir string, offline bool, args ...string) (string, error) {
	return runGitEnv(ctx, dir, offline, nil, args...)
}

func runGitEnv(ctx context.Context, dir string, offline bool, extraEnv []string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.hooksPath=" + os.DevNull}, args...)...)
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
	if offline {
		cmd.Env = append(cmd.Env, "GIT_ALLOW_PROTOCOL=file", "GIT_NO_LAZY_FETCH=1")
	}
	cmd.Env = append(cmd.Env, extraEnv...)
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
