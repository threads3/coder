package workspace

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/threads3/threads3/log"
)

var threadID = regexp.MustCompile(`^[A-Za-z0-9_-]+(/[A-Za-z0-9_-]+){0,15}$`)

func taskPath(state, id string) (string, error) {
	suffix, ok := strings.CutPrefix(id, "task-")
	if !ok || suffix == "" || strings.ContainsFunc(suffix, func(r rune) bool {
		return !(r >= '0' && r <= '9' || r >= 'a' && r <= 'z')
	}) {
		return "", fmt.Errorf("invalid task ID %q", id)
	}
	state, err := resolvePath(state)
	if err != nil {
		return "", err
	}
	path := filepath.Join(state, "tasks", id)
	resolved, err := resolvePath(path)
	if err != nil {
		return "", err
	}
	if path != resolved {
		return "", errors.New("task directory must not relocate through a symlink")
	}
	return path, nil
}

// TaskDir returns the validated durable directory for one task ID. Artifact
// writers outside this package need the same symlink and ID validation as the
// workspace record itself; they must not reconstruct state/tasks/<id> by hand.
func TaskDir(state, id string) (string, error) {
	return taskPath(state, id)
}

// CanonicalStateDir returns one caller-supplied worker state root after the
// same symlink resolution used for task paths. It is intentionally separate
// from StateDir, which discovers the default state home; provisioning cache
// siblings must validate the explicit root they were given rather than
// rediscovering process-global configuration.
func CanonicalStateDir(state string) (string, error) {
	return resolvePath(state)
}

// ProvisionSourceRepositoryPath returns the worker-managed source repository
// for one remote-intake or empty-workspace task. The layout is owned here
// rather than in the provisioning command because workspace cleanup must later
// prove that a repository being deleted is exactly this provision-owned cache
// and not an operator checkout that merely happens to be nearby.
func ProvisionSourceRepositoryPath(state, id string) (string, error) {
	task, err := taskPath(state, id)
	if err != nil {
		return "", err
	}
	stateRoot := filepath.Dir(filepath.Dir(task))
	return filepath.Join(stateRoot, "provision-sources", id, "repository"), nil
}

// provisionSourceCacheForRepository recognizes any repository whose exact
// layout is provision-sources/<owner>/repository under this worker state. The
// current task is deliberately not part of recognition: shared cleanup must
// also understand a cache created for another task, because coder workspaces
// can legally share one parent repository through linked worktrees.
func provisionSourceCacheForRepository(state, repository string) (owner, cacheRoot, cacheRepository string, owned bool, err error) {
	stateRoot, err := resolvePath(state)
	if err != nil {
		return "", "", "", false, err
	}
	repository, err = resolvePath(repository)
	if err != nil {
		return "", "", "", false, err
	}
	sourcesRoot := filepath.Join(stateRoot, "provision-sources")
	rel, err := filepath.Rel(sourcesRoot, repository)
	if err != nil || !filepath.IsLocal(rel) {
		return "", "", "", false, nil
	}
	owner, leaf, ok := strings.Cut(rel, string(os.PathSeparator))
	if !ok || leaf != "repository" || strings.Contains(leaf, string(os.PathSeparator)) {
		return "", "", "", false, nil
	}
	if _, err := taskPath(state, owner); err != nil {
		return "", "", "", false, nil
	}
	return owner, filepath.Join(sourcesRoot, owner), repository, true, nil
}

// lockProvisionSourceCache serializes preparation and cleanup for tasks that
// share one provision-owned parent repository. The owner task lock cannot
// express this relationship: a second task has its own ID, while the object at
// risk is the shared cache. The cache lock is held across Git worktree
// registration/removal and the sharing scan, so cleanup cannot delete metadata
// between observing "no users" and a concurrent task adding itself as a user.
func lockProvisionSourceCache(ctx context.Context, state, repository string) (func() error, bool, error) {
	owner, _, _, owned, err := provisionSourceCacheForRepository(state, repository)
	if err != nil {
		return nil, false, err
	}
	if !owned {
		return nil, false, nil
	}
	// Task IDs contain a hyphen, while cache lock keys deliberately stay in the
	// narrower portable alphanumeric alphabet. The numeric suffix is already
	// unique; the lowercase source prefix merely avoids collisions with digest-
	// shaped mirror cache keys sharing the same lock namespace.
	key := "source" + strings.TrimPrefix(owner, "task-")
	unlock, err := LockProvisioningCache(ctx, state, key)
	if err != nil {
		return nil, false, err
	}
	return unlock, true, nil
}

// provisionSourceCacheInUse is the fail-closed sharing check before cache
// deletion. Linked worktree registration catches non-coder Git users of the
// repository, while workspace records catch in-place tasks whose checkout is
// the repository root itself and therefore do not add a second worktree entry.
// Corrupt inventory records are treated as possible sharing evidence: preserving
// a cache is a bounded disk leak, while deleting shared metadata is data loss.
func provisionSourceCacheInUse(ctx context.Context, state, currentTask, repository string) (bool, error) {
	repository, err := resolvePath(repository)
	if err != nil {
		return false, err
	}
	list, err := git(ctx, repository, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return false, fmt.Errorf("inspect provision source worktree registrations: %w", err)
	}
	for item := range strings.SplitSeq(list, "\x00") {
		entry, ok := strings.CutPrefix(item, "worktree ")
		if !ok {
			continue
		}
		entry, err = resolvePath(entry)
		if err != nil {
			return false, err
		}
		if entry != repository {
			return true, nil
		}
	}
	tasks, warnings := ListPartial(state)
	if len(warnings) != 0 {
		return true, nil
	}
	for _, item := range tasks {
		if item.ID == currentTask {
			continue
		}
		if item.Repository == repository {
			return true, nil
		}
		resolved, err := resolvePath(item.Repository)
		if err == nil && resolved == repository {
			return true, nil
		}
	}
	return false, nil
}

// cleanupProvisionSourceCache removes a per-task source cache only when no
// workspace or registered Git worktree still depends on it. Ownership usually
// belongs to the task being cleaned, but shared-repository recovery is
// deliberately possible: when the original owner's record has already been
// removed, cleanup of the last dependent task may collect the cache. Unknown
// or corrupt sharing evidence preserves the cache because a bounded disk leak
// is recoverable while deleting shared Git metadata is not.
func cleanupProvisionSourceCache(ctx context.Context, state, id, repository string) error {
	_, cacheRoot, _, owned, err := provisionSourceCacheForRepository(state, repository)
	if err != nil {
		return err
	}
	if !owned {
		return nil
	}
	inUse, err := provisionSourceCacheInUse(ctx, state, id, repository)
	if err != nil {
		return err
	}
	if inUse {
		return nil
	}
	for current := cacheRoot; ; current = filepath.Dir(current) {
		info, statErr := os.Lstat(current)
		if statErr == nil && info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("provision source cache path %q must not relocate through a symlink", current)
		}
		if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
			return statErr
		}
		parent := filepath.Dir(current)
		if parent == current || filepath.Base(current) == "provision-sources" {
			break
		}
	}
	return os.RemoveAll(cacheRoot)
}

func record(state, id string) (Workspace, error) {
	task, err := taskPath(state, id)
	if err != nil {
		return Workspace{}, err
	}
	path := filepath.Join(task, "workspace.json")
	info, err := os.Lstat(path)
	if err != nil {
		return Workspace{}, err
	}
	if !info.Mode().IsRegular() {
		return Workspace{}, errors.New("task record is not a regular file")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return Workspace{}, err
	}
	var w Workspace
	if err := json.Unmarshal(raw, &w); err != nil {
		return Workspace{}, err
	}
	if err := validateRecord(w, id, task); err != nil {
		return Workspace{}, err
	}
	w.RecordUpdatedMS = info.ModTime().UnixMilli()
	return w, nil
}

func validateRecord(w Workspace, id, task string) error {
	expected := filepath.Join(task, "worktree")
	if w.InPlace {
		expected = w.Repository
	}
	// Backend-family literals are duplicated deliberately: workspace is the
	// lower durable-record layer and must not import the t3 adapter merely for
	// validation constants. t3 remains the owner of backend construction.
	if w.ID != id || w.Path != expected || !filepath.IsAbs(w.Repository) || w.Base == "" ||
		(w.Thread != "" && (len(w.Thread) > 256 || !threadID.MatchString(w.Thread))) ||
		(w.SessionBackend != "" && w.SessionBackend != SessionBackendSharedSQL) ||
		(w.SessionStoreBackend != "" && (w.SessionBackend != SessionBackendSharedSQL ||
			(w.SessionStoreBackend != "sqlite" && w.SessionStoreBackend != "postgres" && w.SessionStoreBackend != "mysql"))) ||
		(w.SessionStoreEndpoint != "" && !validSessionStoreEndpoint(w.SessionStoreBackend, w.SessionStoreEndpoint)) {
		return errors.New("invalid task workspace record")
	}
	return nil
}

// validSessionStoreEndpoint rejects corrupted endpoint metadata without
// imposing a false length ceiling. PostgreSQL multi-host DSNs can legitimately
// exceed a few hundred bytes; the important invariants are that the marker is
// the canonical JSON string-array shape produced by t3.ServiceStoreEndpoint
// and that its backend element agrees with the recorded backend family. The
// comparison itself remains exact and fail-closed in taskConfig.
func validSessionStoreEndpoint(backend, marker string) bool {
	if backend != "postgres" && backend != "mysql" {
		return false
	}
	var parts []string
	if err := json.Unmarshal([]byte(marker), &parts); err != nil {
		return false
	}
	return len(parts) != 0 && parts[0] == backend
}

// ReadMetadata verifies the stored task record without invoking Git or
// opening its checkout. Use Open for any operation on workspace files.
func ReadMetadata(state, id string) (Workspace, error) {
	return record(state, id)
}

// checkoutPaths asks the same Git process about the worktree and its common
// directory. These checks run on every open, including read-only task views.
// Paths may contain line breaks, so only split an unambiguous two-line result.
func checkoutPaths(ctx context.Context, path string) (string, string, error) {
	out, err := git(ctx, path, "rev-parse", "--show-toplevel", "--path-format=absolute", "--git-common-dir")
	if err != nil {
		return "", "", err
	}
	root, common, ok := strings.Cut(out, "\n")
	if ok && !strings.Contains(common, "\n") && filepath.IsAbs(root) && filepath.IsAbs(common) {
		return root, common, nil
	}
	// Preserve Git's exact spelling on unusual filesystems without assuming
	// the stored paths are still accurate.
	root, err = git(ctx, path, "rev-parse", "--show-toplevel")
	if err != nil {
		return "", "", err
	}
	common, err = git(ctx, path, "rev-parse", "--path-format=absolute", "--git-common-dir")
	return root, common, err
}

func Open(ctx context.Context, state, id string) (Workspace, error) {
	w, err := record(state, id)
	if err != nil {
		return Workspace{}, err
	}
	paths := []string{w.Repository}
	if w.Path != w.Repository {
		paths = append(paths, w.Path)
	}
	for _, path := range paths {
		root, common, err := checkoutPaths(ctx, path)
		if err != nil {
			return Workspace{}, err
		}
		root, err = resolvePath(root)
		if err != nil || root != path {
			return Workspace{}, fmt.Errorf("task checkout %q no longer matches its recorded path", path)
		}
		common, err = resolvePath(common)
		if err != nil || (w.GitCommonDir != "" && common != w.GitCommonDir) {
			return Workspace{}, fmt.Errorf("git metadata for %q no longer matches the task", path)
		}
		w.GitCommonDir = common
	}
	return w, nil
}

// ListPartial returns every valid task record plus one warning per malformed
// candidate. Service registration uses this tolerant form because operator
// recovery depends on the healthy majority remaining visible even when one
// task directory is corrupt; interactive task listing keeps the strict List
// behavior below so corruption is not silently hidden.
func ListPartial(state string) ([]Workspace, []error) {
	state, err := resolvePath(state)
	if err != nil {
		return nil, []error{err}
	}
	items, err := os.ReadDir(filepath.Join(state, "tasks"))
	tasks := []Workspace{}
	if errors.Is(err, os.ErrNotExist) {
		return tasks, nil
	}
	if err != nil {
		return nil, []error{err}
	}
	var warnings []error
	for _, item := range items {
		if !item.IsDir() || !strings.HasPrefix(item.Name(), "task-") {
			continue
		}
		w, err := record(state, item.Name())
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			warnings = append(warnings, fmt.Errorf("%s: %w", item.Name(), err))
			continue
		}
		tasks = append(tasks, w)
	}
	return tasks, warnings
}

func List(state string) ([]Workspace, error) {
	tasks, warnings := ListPartial(state)
	if len(warnings) != 0 {
		return nil, warnings[0]
	}
	return tasks, nil
}

func (w Workspace) Save(state string) error {
	path, err := taskPath(state, w.ID)
	if err != nil {
		return err
	}
	return w.save(path)
}

// LockRecord serializes mutable task-record operations without blocking task
// execution. It is exported inside coder for control-plane transitions whose
// correctness depends on observing record mutations in a strict order (notably
// checkout migration versus permission-policy changes). The lock is a short
// crash-released log mutex, not a general transaction across SQL and files.
func LockRecord(ctx context.Context, state, id string) (func() error, error) {
	if _, err := taskPath(state, id); err != nil {
		return nil, err
	}
	for {
		unlock, err := lockWithID(ctx, state, id, "record-"+id)
		if !LockInUse(err) {
			return unlock, err
		}
		timer := time.NewTimer(10 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

// Update atomically applies one bounded mutation to the durable task record.
// It exists for operator-mutable fields such as approval mode: atomic rename
// alone only makes one write non-torn, it does not stop a read-modify-write
// writer from discarding another field committed between its read and write.
// The mutation is therefore re-applied to the freshest record while a short
// crash-released record mutex is held. The mutex is deliberately separate from
// the checkout execution lock: permission changes must remain possible while a
// run is active, and they take effect at the next agent construction rather
// than by mutating that in-flight invocation underneath the model.
//
// Save remains the lower-level primitive for initial record creation and
// legacy callers. Production mutation paths that may overlap with other task
// metadata writes should use Update so they merge into current durable state
// instead of serializing a stale snapshot.
func Update(ctx context.Context, state, id string, mutate func(*Workspace) error) (Workspace, error) {
	if mutate == nil {
		return Workspace{}, errors.New("workspace update mutation is required")
	}
	task, err := taskPath(state, id)
	if err != nil {
		return Workspace{}, err
	}
	unlock, err := LockRecord(ctx, state, id)
	if err != nil {
		return Workspace{}, err
	}
	locked := true
	defer func() {
		if locked {
			_ = unlock()
		}
	}()
	current, err := record(state, id)
	if err != nil {
		return Workspace{}, err
	}
	next := current
	if err := mutate(&next); err != nil {
		return Workspace{}, err
	}
	if err := validateRecord(next, id, task); err != nil {
		return Workspace{}, err
	}
	if err := next.save(task); err != nil {
		return Workspace{}, err
	}
	locked = false
	return next, unlock()
}

// LockInUse reports the expected contention outcome of Lock. Control-plane
// callers use it to distinguish another live operation (a retryable conflict)
// from corrupted or unavailable lock storage (an internal error) without
// matching user-facing prose.
func LockInUse(err error) bool {
	return errors.Is(err, log.ErrAlreadyOwned)
}

// Lock serializes coder operations with a crash-released local file lock.
func Lock(ctx context.Context, state, id string) (func() error, error) {
	task, err := taskPath(state, id)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(filepath.Join(task, "workspace.json")); err != nil {
		return nil, err
	}
	w, err := record(state, id)
	if err != nil {
		return nil, err
	}
	lockID := id
	if w.InPlace {
		resolved, err := resolvePath(w.Path)
		if err != nil {
			return nil, err
		}
		// In-place tasks derive no isolation from their task ID: two records can
		// intentionally name the same checkout. The execution mutex must therefore
		// be checkout-scoped. Hashing the canonical path keeps the JSONL lock ID
		// inside the framework's portable filename alphabet while avoiding any
		// workspace-path disclosure in the task-locks directory.
		sum := sha256.Sum256([]byte(resolved))
		lockID = "checkout-" + base64.RawURLEncoding.EncodeToString(sum[:])
	}
	return lockWithID(ctx, state, id, lockID)
}

// LockProvisioning serializes worker-side materialization for one preallocated
// remote-intake task before workspace.json exists. The normal task lock cannot
// be used yet because it deliberately requires published workspace evidence.
// The provisioning lease is SQL-wide, while this lock is the narrower local
// filesystem mutex for the stale-claim recovery window: two same-domain worker
// processes may transiently believe they own the row, but they must never reset
// or populate the same clone cache/worktree concurrently.
func LockProvisioning(ctx context.Context, state, id string) (func() error, error) {
	if _, err := taskPath(state, id); err != nil {
		return nil, err
	}
	return lockWithID(ctx, state, id, "provision-"+id)
}

// LockProvisioningCache serializes use and garbage collection of one worker-
// local provisioning cache object that is shared across task IDs (currently a
// clone mirror keyed by exact source URL). The key must already be a bounded
// alphanumeric digest supplied by the provisioning implementation; accepting
// raw URLs here would either violate the portable log-ID alphabet or disclose
// source path spellings in the lock directory. Like other task locks this is a
// crash-released local filesystem mutex, not the SQL ownership authority.
func LockProvisioningCache(ctx context.Context, state, key string) (func() error, error) {
	if len(key) == 0 || len(key) > 128 || strings.ContainsFunc(key, func(r rune) bool {
		return !(r >= '0' && r <= '9' || r >= 'a' && r <= 'z')
	}) {
		return nil, fmt.Errorf("invalid provisioning cache lock key %q", key)
	}
	if _, err := resolvePath(filepath.Join(state, "tasks")); err != nil {
		return nil, err
	}
	return lockWithID(ctx, state, "task-provisioning-cache", "provision-cache-"+key)
}

func lockWithID(ctx context.Context, state, taskID, lockID string) (func() error, error) {
	tasks, err := resolvePath(filepath.Join(state, "tasks"))
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(filepath.Dir(tasks), "task-locks")
	resolved, err := resolvePath(dir)
	if err != nil {
		return nil, err
	}
	if dir != resolved {
		return nil, errors.New("task lock directory must not relocate through a symlink")
	}
	store := log.NewJSONL(dir)
	h, err := store.Create(ctx, log.Header{ID: lockID})
	if errors.Is(err, log.ErrExists) {
		// JSONL creation publishes the thread directory before its first
		// generation file. A racing creator already owns the write lock while it
		// writes that file, so waiting briefly here is not a semantic retry of a
		// legitimately held task lock; it only closes the publication window. Once
		// the generation exists, Open's ErrAlreadyOwned remains the non-blocking
		// conflict contract used by service admission.
		deadline := time.Now().Add(2 * time.Second)
		for {
			// Do not contend for ownership before the generation exists. Its
			// file can be visible just before the creator writes its header,
			// so a read-only Stat may report ErrCorrupt. Open takes the writer
			// lock first, then validates again: a live creator is contention
			// and an abandoned or damaged header still fails closed.
			if _, statErr := store.Stat(ctx, lockID); statErr == nil || errors.Is(statErr, log.ErrCorrupt) {
				h, err = store.Open(ctx, lockID, log.ReadWrite)
				break
			} else if !errors.Is(statErr, log.ErrNotFound) {
				err = statErr
				break
			} else if time.Now().After(deadline) {
				err = statErr
				break
			}
			timer := time.NewTimer(time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
		}
	}
	if errors.Is(err, log.ErrAlreadyOwned) {
		return nil, fmt.Errorf("task %s is in use: %w", taskID, err)
	}
	if err != nil {
		return nil, err
	}
	return h.Close, nil
}

func Cleanup(ctx context.Context, state, id string) error {
	return CleanupWithHook(ctx, state, id, nil)
}

// validateProvisionSourcePreservedRefs detects operator-controlled refs whose
// commits would disappear with a provision-owned source cache. A stash or
// saved branch makes both porcelain status and HEAD look clean after the
// operator returns to the base commit, even though the ref deliberately
// preserves work. Remote-tracking refs are restorable clone metadata and
// framework checkpoint refs are coder-owned recovery state; local heads and
// the stash are the operator-controlled refs that can hide unique commits in
// this cache. Recognition deliberately uses the same cache-layout rule as the
// later deletion path rather than guessing ownership from the current task ID.
func validateProvisionSourcePreservedRefs(ctx context.Context, state, repository, base string) error {
	_, _, _, cacheOwned, err := provisionSourceCacheForRepository(state, repository)
	if err != nil {
		return err
	}
	if !cacheOwned {
		return nil
	}
	preservedRefs, err := git(ctx, repository, "for-each-ref", "--format=%(refname)%00%(objectname)", "refs/heads", "refs/stash")
	if err != nil {
		return fmt.Errorf("inspect provision source preserved refs: %w", err)
	}
	for _, line := range strings.Split(strings.TrimSpace(preservedRefs), "\n") {
		if line == "" {
			continue
		}
		parts := strings.SplitN(line, "\x00", 2)
		if len(parts) != 2 {
			return fmt.Errorf("parse provision source preserved ref %q", line)
		}
		// A branch that still points exactly at the immutable base carries no
		// unique work. The clone/empty-source default branch has that shape, so
		// allowing it preserves normal cleanup while any advanced branch or stash
		// fails closed before repository deletion.
		if parts[1] != base {
			return fmt.Errorf("task repository contains preserved ref %s; restore or drop it before cleanup", parts[0])
		}
	}
	return nil
}

// CleanupWithHook runs retire exactly once after the initial non-destructive
// cleanliness validation and before the first destructive removal. The ordering
// matters for shared-SQL service tasks: if retirement itself fails, cleanup
// must fail closed before deleting either the worktree or workspace.json.
// Preserved Git refs are validated both before and after retirement: the first
// check prevents a pre-existing branch from causing a retired-but-present
// task, while the second catches operator refs created during the retirement
// window. The inverse ordering cannot be atomic because files and SQL are
// separate systems, so a later filesystem failure may still leave the task
// retired but recoverable only through explicit reinstatement.
func CleanupWithHook(ctx context.Context, state, id string, retire func(context.Context) error) error {
	w, err := Open(ctx, state, id)
	if err != nil {
		return err
	}
	// Serialize the whole cleanliness validation/removal/cache-deletion sequence
	// with any concurrent preparation that uses the same provision-owned parent
	// repository. Acquiring before the first mutation is important: contention
	// must fail closed while the worktree is still intact, not after removal has
	// already made cleanup non-atomic.
	cacheUnlock, cacheLocked, err := lockProvisionSourceCache(ctx, state, w.Repository)
	if err != nil {
		return fmt.Errorf("lock shared provision source cache before cleanup: %w", err)
	}
	if cacheLocked {
		defer func() { _ = cacheUnlock() }()
	}
	if !w.InPlace {
		dirty, err := git(ctx, w.Path, "status", "--porcelain=v1", "--untracked-files=all", "--ignored", "--ignore-submodules=none")
		if err != nil {
			return err
		}
		head, err := git(ctx, w.Path, "rev-parse", "HEAD")
		if err != nil {
			return err
		}
		if dirty != "" || head != w.Base {
			return errors.New("task worktree contains changes, ignored files, or commits; preserve them before cleanup")
		}
		// Validate before retirement so a pre-existing saved branch cannot turn
		// cleanup into a revoked-but-still-present task. Retirement may perform
		// shared-SQL operations and is not instantaneous, so validate again after
		// it before the first destructive filesystem operation; a branch or stash
		// created during that window must still fail closed rather than be
		// deleted as cache contents.
		if err := validateProvisionSourcePreservedRefs(ctx, state, w.Repository, w.Base); err != nil {
			return err
		}
		if retire != nil {
			if err := retire(ctx); err != nil {
				return err
			}
		}
		if err := validateProvisionSourcePreservedRefs(ctx, state, w.Repository, w.Base); err != nil {
			return err
		}
		if _, err := git(ctx, w.Repository, "worktree", "remove", "--", w.Path); err != nil {
			return err
		}
		// Clone-backed remote intake and empty-workspace intake keep their parent
		// repository inside worker state solely so the task worktree has Git
		// metadata. Once Git has removed that worktree registration and checkout,
		// retaining the clone is
		// pure disk pressure rather than recovery evidence. Delete it before the
		// workspace record disappears. File deletion and record removal cannot be
		// one atomic operation, so a failure here remains operator-visible through
		// the surviving record even though the checkout removal itself cannot be
		// rolled back.
		if err := cleanupProvisionSourceCache(ctx, state, id, w.Repository); err != nil {
			return fmt.Errorf("remove provision source cache: %w", err)
		}
	} else if retire != nil {
		if err := retire(ctx); err != nil {
			return err
		}
	}
	task, err := taskPath(state, id)
	if err != nil {
		return err
	}
	// Record deletion must participate in the same mutex as Update even though
	// the checkout execution lock has already serialized destructive work. The
	// two locks protect different invariants: a permission/metadata mutation may
	// legitimately read the record while cleanup is validating the checkout, but
	// it must not serialize that pre-cleanup snapshot back into the surviving
	// task directory after workspace.json has been removed.
	unlock, err := LockRecord(ctx, state, id)
	if err != nil {
		return fmt.Errorf("lock task record before cleanup deletion: %w", err)
	}
	locked := true
	defer func() {
		if locked {
			_ = unlock()
		}
	}()
	if err := os.Remove(filepath.Join(task, "workspace.json")); err != nil {
		return err
	}
	locked = false
	return unlock()
}
