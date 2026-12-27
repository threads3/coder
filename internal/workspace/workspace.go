package workspace

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

// FileOrigin identifies one saved output copied into a new, independent
// workspace. Never persist an access token, source path or transcript here.
type FileOrigin struct {
	Service string    `json:"service_id"`
	Task    string    `json:"task_id"`
	Turn    string    `json:"turn"`
	Saved   time.Time `json:"saved_at"`
	Name    string    `json:"name"`
	Size    int       `json:"size"`
	Digest  string    `json:"sha256"`
}

// ProjectOrigin is a return address for a reviewed project. The local
// checkout path and branch never become part of a remote task record.
type ProjectOrigin struct {
	Service string `json:"service_id"`
	Key     string `json:"key"`
	Digest  string `json:"sha256"`
	Task    string `json:"task_id,omitempty"`
	Turn    string `json:"turn,omitempty"`
}

// ProjectSync records the exact, reviewed working tree last imported into
// this local conversation. It never changes the task's initial Git base or
// rollback checkpoint. Git worktrees share the immutable tree objects.
type ProjectSync struct {
	Head   string `json:"head"`
	Branch string `json:"branch"`
	Tree   string `json:"tree"`
	Digest string `json:"digest"`
}

// Workspace identifies a task's checkout and its starting revision.
type Workspace struct {
	// RecordUpdatedMS is read from the existing workspace.json stat for
	// listing recency only. It is neither persisted nor a revision check.
	RecordUpdatedMS int64 `json:"-"`

	ID           string `json:"task_id"`
	Repository   string `json:"repository"`
	CloneURL     string `json:"clone_url,omitempty"`
	CloneBranch  string `json:"clone_branch,omitempty"`
	Path         string `json:"workspace"`
	Base         string `json:"base_commit"`
	InPlace      bool   `json:"in_place"`
	GitCommonDir string `json:"git_common_dir,omitempty"`
	Thread       string `json:"thread_id,omitempty"`
	// InputFiles preserves the names materialized by task intake, even on a
	// branch. The current content may have changed since the original upload.
	InputFiles    []string          `json:"input_files,omitempty"`
	InputDigests  map[string]string `json:"input_digests,omitempty"`
	FileOrigin    *FileOrigin       `json:"file_origin,omitempty"`
	ProjectOrigin *ProjectOrigin    `json:"project_origin,omitempty"`
	ProjectSync   *ProjectSync      `json:"project_sync,omitempty"`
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
	// EmptyWorkspace marks a worker-owned source repository created without an
	// operator-provided project. It is immutable launch provenance rather than a
	// UI hint: service completion must produce local patch/evidence artifacts
	// for these tasks because the operator has no pre-existing project checkout
	// in which the result can be inspected, while routine repository tasks keep
	// the historical issue-only automatic extraction cost boundary.
	EmptyWorkspace bool `json:"empty_workspace,omitempty"`
	// OpeningTitle is immutable display metadata for forked/branch tasks whose
	// opening input was inherited rather than admitted as a new operator-message
	// row. Ordinary tasks leave it empty so the SQL operator-message lifecycle
	// projection remains the sole title authority; changing a queued opening
	// input cannot invalidate this field because it is populated only after a
	// branch's conversation history has already become immutable.
	OpeningTitle string `json:"opening_title,omitempty"`
	// BranchSourceTaskID/BranchBoundaryEntry are immutable provenance for a
	// branch task. They are display/audit metadata only; the log fork header
	// remains the canonical conversation provenance and the checkpoint snapshot
	// remains the file-state authority.
	BranchSourceTaskID  string `json:"branch_source_task_id,omitempty"`
	BranchBoundaryEntry string `json:"branch_boundary_entry,omitempty"`
	// Publication metadata is written only after the operator explicitly runs
	// task publish. It makes retries idempotent and leaves a durable audit trail
	// without storing any credential. PublishedCommit is the exact commit whose
	// tree was materialized from the reviewed patch artifact.
	PublishedURL    string    `json:"published_url,omitempty"`
	PublishedBranch string    `json:"published_branch,omitempty"`
	PublishedCommit string    `json:"published_commit,omitempty"`
	PublishedAt     time.Time `json:"published_at,omitempty"`
	// ArchivedAt is operator housekeeping only: archiving hides a session
	// from the default list without touching execution, routing, or files.
	// It must never be read as a lifecycle signal by control-plane code.
	ArchivedAt time.Time `json:"archived_at,omitempty"`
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

// GenerateTaskID returns a fresh collision-resistant task identifier. Remote
// provisioning needs the identifier before the target worker has created any
// local filesystem state: the control plane can then show one stable task row
// while clone/materialization is still in progress, and the worker can use the
// same identifier as the idempotency boundary for recovery. The suffix stays
// inside the lowercase alphanumeric alphabet already enforced by taskPath.
func GenerateTaskID() (string, error) {
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return "task-" + hex.EncodeToString(raw[:]), nil
}

// Prepare retains the task directory and worktree for review after the run.
func Prepare(ctx context.Context, dir, state string, inPlace bool) (Workspace, error) {
	for range 8 {
		id, err := GenerateTaskID()
		if err != nil {
			return Workspace{}, err
		}
		w, err := PrepareWithID(ctx, dir, state, inPlace, id)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		return w, err
	}
	return Workspace{}, errors.New("allocate unique task ID")
}

// RepositoryRoot returns Git's top-level spelling for a non-bare worktree.
// Provisioning compares this exact spelling with published workspace evidence
// before reusing a partially completed task; it must not silently adopt an
// unrelated directory that happens to sit under the preallocated task ID.
func RepositoryRoot(ctx context.Context, path string) (string, error) {
	root, err := git(ctx, path, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", fmt.Errorf("find Git worktree: %w", err)
	}
	return root, nil
}

// PrepareWithID is Prepare with an operator-invisible but externally chosen
// task identifier. Normal interactive intake still uses Prepare; distributed
// provisioning uses this form because control-plane and worker processes must
// agree on the task identity before the workspace exists on the worker. The
// exact task directory is created with no-replace semantics, so a duplicate ID
// fails rather than merging two independent task records.
func PrepareWithID(ctx context.Context, dir, state string, inPlace bool, id string) (Workspace, error) {
	return prepare(ctx, dir, state, inPlace, id, "", "", true)
}

// PrepareReviewed uses only a commit on the selected local branch. It neither
// moves that branch nor includes uncommitted contents from its checkout.
func PrepareReviewed(ctx context.Context, dir, state, id, branch, commit string) (Workspace, error) {
	if commit == "" {
		return Workspace{}, ErrBaseChanged
	}
	return prepare(ctx, dir, state, false, id, branch, commit, true)
}

var ErrBaseChanged = errors.New("the project revision changed since review")

var ErrProjectSubfolder = errors.New("select the root folder of the Git project")

// A user reviewing an explicit project path must see the actual scope of
// the checkout. Git also resolves arbitrary children of a worktree, even
// when the enclosing worktree is a home directory. Accept path aliases
// that refer to the same directory, including those on macOS.
func checkProjectRoot(dir, root string) error {
	if dir == root {
		return nil
	}
	selected, err := os.Stat(dir)
	if err != nil {
		return err
	}
	top, err := os.Stat(root)
	if err != nil {
		return err
	}
	if !os.SameFile(selected, top) {
		return ErrProjectSubfolder
	}
	return nil
}

func prepare(ctx context.Context, dir, state string, inPlace bool, id, branch, expected string, publish bool) (Workspace, error) {
	if _, err := taskPath(state, id); err != nil {
		return Workspace{}, err
	}
	root, err := RepositoryRoot(ctx, dir)
	if err != nil {
		return Workspace{}, err
	}
	if expected != "" {
		// A matching commit alone is insufficient if a nested checkout
		// disappeared after review. Never fall back to its parent.
		if err := checkProjectRoot(dir, root); err != nil {
			return Workspace{}, err
		}
	}
	// A provision clone can be the parent repository for more than one linked
	// workspace. Serialize registration with cleanup of that cache before any
	// Git mutation; otherwise cleanup could scan an apparently unused cache and
	// delete it while this preparation is between worktree registration and
	// workspace.json publication.
	cacheUnlock, cacheLocked, err := lockProvisionSourceCache(ctx, state, root)
	if err != nil {
		return Workspace{}, fmt.Errorf("lock shared provision source cache: %w", err)
	}
	if cacheLocked {
		defer func() { _ = cacheUnlock() }()
	}
	base, err := resolveBranch(ctx, root, branch)
	if err != nil {
		return Workspace{}, err
	}
	if expected != "" && base != expected {
		return Workspace{}, ErrBaseChanged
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
	task := filepath.Join(tasks, id)
	if err := os.Mkdir(task, 0o700); err != nil {
		return Workspace{}, err
	}
	// The clone owner removes its private source too. Until intake has
	// validated all attachments, no other worker should see this task.
	staged := false
	if !publish {
		defer func() {
			if !staged {
				_ = os.RemoveAll(task)
			}
		}()
	}
	w := Workspace{ID: id, Repository: root, Path: root, Base: base, InPlace: inPlace, GitCommonDir: common}
	if !inPlace {
		w.Path = filepath.Join(task, "worktree")
		if _, err := git(ctx, root, "worktree", "add", "--detach", "--", w.Path, base); err != nil {
			return Workspace{}, fmt.Errorf("create task worktree: %w", err)
		}
		if err := populateSubmodules(ctx, root, w.Path); err != nil {
			return Workspace{}, err
		}
	}
	if !publish {
		staged = true
		return w, nil
	}
	if err := w.save(task); err != nil {
		return Workspace{}, fmt.Errorf("record task workspace: %w", err)
	}
	return w, nil
}

// PrepareBranch creates an independent task worktree whose Git HEAD remains
// the original task base while initialize materializes an already validated
// checkpoint as uncommitted work. Keeping HEAD at Base is deliberate: patch
// artifacts diff the worktree against HEAD, so inherited branch-point changes
// must remain visible in review instead of becoming the new baseline.
//
// The workspace record is written only after initialize succeeds. initialize
// is the product seam that applies checkpoint bytes and forks the durable
// conversation; internal/workspace deliberately knows neither threads3 nor
// checkpoint semantics. Failure before the record write is cleaned up as
// creation scratch. A crash can still leave an unreferenced Git worktree or
// thread fork because SQL and Git are not one transaction, but no operator
// visible workspace record is published before initialization succeeds.
func PrepareBranch(ctx context.Context, state string, source Workspace, id, thread string, initialize func(context.Context, string, *Workspace) error) (Workspace, error) {
	if source.ID == "" || source.Repository == "" || source.Path == "" || source.Base == "" {
		return Workspace{}, errors.New("source workspace record is incomplete")
	}
	if thread == "" {
		return Workspace{}, errors.New("branch workspace thread is required")
	}
	if len(thread) > 256 || !threadID.MatchString(thread) {
		return Workspace{}, errors.New("branch workspace thread is invalid")
	}
	if id == "" {
		var err error
		id, err = GenerateTaskID()
		if err != nil {
			return Workspace{}, err
		}
	}
	if _, err := taskPath(state, id); err != nil {
		return Workspace{}, err
	}
	root, err := RepositoryRoot(ctx, source.Repository)
	if err != nil {
		return Workspace{}, err
	}
	if root != source.Repository {
		return Workspace{}, fmt.Errorf("source repository moved from %q to %q", source.Repository, root)
	}
	cacheUnlock, cacheLocked, err := lockProvisionSourceCache(ctx, state, root)
	if err != nil {
		return Workspace{}, fmt.Errorf("lock shared provision source cache: %w", err)
	}
	if cacheLocked {
		defer func() { _ = cacheUnlock() }()
	}
	state, err = resolvePath(state)
	if err != nil {
		return Workspace{}, fmt.Errorf("resolve state directory: %w", err)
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
	task := filepath.Join(tasks, id)
	if err := os.Mkdir(task, 0o700); err != nil {
		return Workspace{}, err
	}
	created := false
	cleanup := func() {
		if created {
			return
		}
		worktree := filepath.Join(task, "worktree")
		// The branch intentionally contains uncommitted inherited changes before
		// the first operator input. --force is safe only inside this creation
		// cleanup path because the workspace record has not been published and
		// no operator can have added independent work to it.
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		_, _ = git(cleanupCtx, root, "worktree", "remove", "--force", "--", worktree)
		_ = os.RemoveAll(task)
	}
	worktree := filepath.Join(task, "worktree")
	// Branch creation starts from an empty checkout even though HEAD already
	// points at the source base. The initialize hook then materializes an exact
	// checkpoint. Checking out the base first would make framework recovery
	// mistake tracked base bytes for post-checkpoint operator work whenever a
	// file became a directory (or vice versa), while this fresh worktree cannot
	// contain operator work before the record is published.
	if _, err := git(ctx, root, "worktree", "add", "--detach", "--no-checkout", "--", worktree, source.Base); err != nil {
		cleanup()
		return Workspace{}, fmt.Errorf("create branch task worktree: %w", err)
	}
	branch := source
	branch.ID = id
	branch.Path = worktree
	branch.InPlace = false
	branch.Thread = thread
	branch.BranchSourceTaskID = source.ID
	branch.ProjectSync = nil
	branch.ProjectOrigin = nil // Only the receiving task may return a project.
	branch.FileOrigin = nil    // Only the first task received the cross-host file.
	// A branch has not published anything. Copying the source publication
	// fields would make a later publish look like an update to the source PR and
	// could overwrite review state the operator never chose to reuse.
	branch.PublishedURL = ""
	branch.PublishedBranch = ""
	branch.PublishedCommit = ""
	branch.PublishedAt = time.Time{}
	branch.PublishPendingCommits = nil
	branch.PublishUpdatedAt = time.Time{}
	if initialize != nil {
		if err := initialize(ctx, worktree, &branch); err != nil {
			cleanup()
			return Workspace{}, err
		}
	}
	if err := branch.save(task); err != nil {
		cleanup()
		return Workspace{}, fmt.Errorf("record branch workspace: %w", err)
	}
	created = true
	return branch, nil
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
	var resolved string
	for attempt := 0; ; attempt++ {
		resolved, err = filepath.EvalSymlinks(path)
		if err == nil {
			return resolved, nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		info, statErr := os.Lstat(path)
		if errors.Is(statErr, os.ErrNotExist) {
			break
		}
		if statErr != nil {
			return "", err
		}
		// A concurrent creator can publish the path between EvalSymlinks and
		// Lstat. Retry that race instead of returning the stale first error. A
		// dangling symlink also Lstat's successfully but must not spin forever:
		// it is precisely the relocation primitive this helper refuses.
		if info.Mode()&os.ModeSymlink != 0 || attempt == 9 {
			return "", err
		}
	}
	resolved, err = resolvePath(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	return filepath.Join(resolved, filepath.Base(path)), nil
}

// RepositoryHead resolves the starting commit of a non-bare worktree. Clone
// provisioning treats this as part of materialization completeness: an empty
// upstream still produces a valid Git worktree, but it cannot anchor a coder
// task and must not be reused as if it were a completed source clone.
func RepositoryHead(ctx context.Context, path string) (string, error) {
	root, err := RepositoryRoot(ctx, path)
	if err != nil {
		return "", err
	}
	return resolveBranch(ctx, root, "")
}

// InspectBranch resolves an existing project on this machine. Empty branch
// means the current checkout, including detached HEAD. No raw revisions,
// flags, remote URLs or path expressions are accepted as branch names.
func InspectBranch(ctx context.Context, dir, branch string) (string, string, error) {
	root, err := RepositoryRoot(ctx, dir)
	if err != nil {
		return "", "", err
	}
	if err := checkProjectRoot(dir, root); err != nil {
		return "", "", err
	}
	head, err := resolveBranch(ctx, root, branch)
	if err != nil {
		return "", "", err
	}
	if branch == "" {
		branch, _ = git(ctx, root, "symbolic-ref", "--quiet", "--short", "HEAD")
	}
	return branch, head, nil
}

func resolveBranch(ctx context.Context, root, branch string) (string, error) {
	ref := "HEAD"
	if branch != "" {
		if len(branch) > 255 || strings.HasPrefix(branch, "-") || strings.ContainsAny(branch, "\r\n\x00") {
			return "", errors.New("invalid branch name")
		}
		ref = "refs/heads/" + branch
		if _, err := git(ctx, root, "check-ref-format", ref); err != nil {
			return "", errors.New("invalid branch name")
		}
	}
	head, err := git(ctx, root, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("resolve starting commit: %w", err)
	}
	return head, nil
}

// RemoveWorktreeRegistration removes one exact registered worktree when its
// parent lifecycle has already proved the checkout is disposable. Provisioning
// needs this before deleting an unpublished partial task: RemoveAll alone
// leaves Git's registration behind, and a later retry then cannot recreate the
// same preallocated worktree path. The exact-path check prevents this helper
// from pruning unrelated registrations for the same repository.
func RemoveWorktreeRegistration(ctx context.Context, root, path string) error {
	list, err := git(ctx, root, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return err
	}
	expected, err := resolvePath(path)
	if err != nil {
		return err
	}
	registered := false
	for item := range strings.SplitSeq(list, "\x00") {
		entry, ok := strings.CutPrefix(item, "worktree ")
		if !ok {
			continue
		}
		entry, err = resolvePath(entry)
		if err != nil {
			return err
		}
		if entry == expected {
			registered = true
			break
		}
	}
	if !registered {
		return nil
	}
	if _, err := git(ctx, root, "worktree", "remove", "--force", "--", path); err != nil {
		return fmt.Errorf("remove incomplete registered worktree %q: %w", path, err)
	}
	return nil
}

// IsGitWorktree reports whether path is a usable non-bare Git worktree. Remote
// provisioning uses this as an idempotence check for its managed clone cache:
// a completely cloned repository may be reused after a worker crash, while a
// partial or corrupt directory is reset inside that provision-owned cache.
func IsGitWorktree(ctx context.Context, path string) bool {
	root, err := git(ctx, path, "rev-parse", "--show-toplevel")
	if err != nil {
		return false
	}
	root, err = resolvePath(root)
	return err == nil && root == path
}

// InitializeEmptyRepository creates a worker-owned non-bare repository with
// one empty root commit. General-purpose tasks can therefore start without an
// existing coding project while preserving coder's normal checkpoint/patch
// invariant: every file the agent later creates is reviewable as a diff against
// that immutable root commit. The repository content is empty, so using fixed
// test identity here is not authorship spoofing; it only satisfies Git's commit
// metadata requirement without depending on machine-global git config.
func InitializeEmptyRepository(ctx context.Context, path string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("empty repository path %q must be absolute", path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	// Creation is intentionally no-replace. Empty-workspace intake generates a
	// fresh task identity rather than retrying a previously chosen one, so an
	// existing directory is evidence of a collision or recovery leftover that a
	// human must inspect; git init must never adopt it silently.
	if err := os.Mkdir(path, 0o700); err != nil {
		return err
	}
	if _, err := git(ctx, "", "init", "--", path); err != nil {
		return err
	}
	_, err := git(ctx, path,
		"-c", "user.name=coder",
		"-c", "user.email=coder@localhost",
		// This root commit is synthetic workspace metadata, not operator
		// authorship. Inherit neither machine signing policy nor a requirement
		// for a private key that may not exist on a beginner's machine.
		"-c", "commit.gpgsign=false",
		"commit", "--allow-empty", "-m", "Initialize workspace",
	)
	return err
}

// CloneRepository performs one fixed-argv Git clone. URL policy belongs to the
// caller; this helper deliberately keeps hooks disabled and never invokes a
// shell so validating/quoting the source is not confused with shell escaping.
func CloneRepository(ctx context.Context, source, dest string) error {
	_, err := git(ctx, "", "clone", "--", source, dest)
	return err
}

// CloneMirrorRepository creates a bare mirror of source at dest. Provisioning
// uses mirrors only as worker-local object caches; the mirror is never the
// task checkout and its refs are not routing or audit evidence. Keeping this
// as a fixed-argv helper preserves the same no-shell/no-hooks execution rule
// as ordinary clones while letting callers reuse one large upstream object
// store across multiple remote-intake tasks.
func CloneMirrorRepository(ctx context.Context, source, dest string) error {
	_, err := git(ctx, "", "clone", "--mirror", "--", source, dest)
	return err
}

// FetchMirrorRepository refreshes an existing bare mirror from its origin.
// The caller is responsible for cache locking and for deciding whether stale
// mirror contents are acceptable; this helper intentionally fails rather than
// silently converting an unreachable upstream into a successful reuse.
func FetchMirrorRepository(ctx context.Context, mirror string) error {
	_, err := git(ctx, mirror, "fetch", "--prune", "origin")
	return err
}

// IsBareGitRepository reports whether path is a structurally readable bare
// repository. It is deliberately weaker than a full object-database fsck:
// provisioning treats the mirror as an opportunistic cache, while the exact
// object requirements are still proved by the subsequent task clone.
func IsBareGitRepository(ctx context.Context, path string) bool {
	bare, err := git(ctx, path, "rev-parse", "--is-bare-repository")
	return err == nil && strings.TrimSpace(bare) == "true"
}

// CloneRepositoryWithReference clones source while using reference as an
// object cache. `--dissociate` is mandatory rather than optional: after the
// clone completes, the task repository must own copies of every object it can
// reach so cache garbage collection or mirror corruption can never invalidate
// a published checkout underneath durable execution evidence.
func CloneRepositoryWithReference(ctx context.Context, source, reference, dest string) error {
	_, err := git(ctx, "", "clone", "--reference", reference, "--dissociate", "--", source, dest)
	return err
}

func git(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := runGit(ctx, dir, false, args...)
	return strings.TrimSuffix(out, "\n"), err
}

func gitOffline(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := runGit(ctx, dir, true, args...)
	return strings.TrimSuffix(out, "\n"), err
}

func gitOfflineInput(ctx context.Context, dir, input string, args ...string) (string, error) {
	out, err := runGitEnvInput(ctx, dir, true, nil, strings.NewReader(input), args...)
	return strings.TrimSuffix(out, "\n"), err
}

// runGit returns stdout byte-for-byte; callers that display scalar values use
// the git/gitOffline wrappers to remove one trailing newline.
func runGit(ctx context.Context, dir string, offline bool, args ...string) (string, error) {
	return runGitEnv(ctx, dir, offline, nil, args...)
}

func runGitEnv(ctx context.Context, dir string, offline bool, extraEnv []string, args ...string) (string, error) {
	return runGitEnvInput(ctx, dir, offline, extraEnv, nil, args...)
}

func runGitEnvInput(ctx context.Context, dir string, offline bool, extraEnv []string, stdin io.Reader, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.hooksPath=" + os.DevNull}, args...)...)
	cmd.Dir = dir
	cmd.Stdin = stdin
	// Git can spawn transport helpers such as ssh that inherit its output pipes.
	// Killing the direct git process on cancellation does not always close those
	// grandchildren immediately, and cmd.Output would otherwise wait for pipe EOF
	// forever. A short WaitDelay keeps cancellation bounded without changing
	// successful command semantics; Git operations here do not intentionally
	// delegate output to long-lived helper processes.
	cmd.WaitDelay = 2 * time.Second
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

// SnapshotFile reads a regular file from a host-selected checkpoint ref without
// checking it out. Use the exact object id from the tree for the second read,
// so a concurrent ref update cannot change the bytes after the size check.
func SnapshotFile(ctx context.Context, dir, ref, name string) (string, error) {
	if !filepath.IsLocal(name) || filepath.Clean(name) != name || name == "." || !strings.HasPrefix(ref, "refs/") {
		return "", os.ErrNotExist
	}
	for _, part := range strings.Split(name, "/") {
		if strings.EqualFold(part, ".git") {
			return "", os.ErrNotExist
		}
	}
	entries, err := snapshotEntries(ctx, dir, ref, []string{name})
	file, found := entries[name]
	if err != nil || !found || len(entries) != 1 {
		return "", os.ErrNotExist
	}
	return file.Read(ctx)
}
