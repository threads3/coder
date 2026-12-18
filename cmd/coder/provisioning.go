package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/workspace"
)

// remoteAbsolutePathAdmission is intentionally broader than filepath.IsAbs on
// the control-plane machine. Placement is opaque and does not encode the target
// worker's OS; rejecting every spelling foreign to the control plane would make
// valid heterogeneous intake impossible. This is only admission validation:
// the claiming worker still applies filepath.IsAbs with its own local semantics
// before any filesystem mutation, so a wrong-OS path becomes an operator-visible
// provisioning failure rather than a relative-path mutation.
func remoteAbsolutePathAdmission(path string) bool {
	if path == "" || strings.ContainsRune(path, '\x00') {
		return false
	}
	if filepath.IsAbs(path) || strings.HasPrefix(path, "/") {
		return true
	}
	if len(path) >= 3 && ((path[0] >= 'a' && path[0] <= 'z') || (path[0] >= 'A' && path[0] <= 'Z')) && path[1] == ':' && (path[2] == '/' || path[2] == '\\') {
		return true
	}
	return strings.HasPrefix(path, `\\`) && len(path) > 2
}

// validateProvisionCloneSource accepts only clone spellings that cannot smuggle
// credentials into durable SQL. Authentication is intentionally worker-local:
// HTTPS credential helpers or SSH agent/configuration may exist on the target
// machine, but the control plane never stores passwords, tokens or private-key
// material in the provisioning row. file URLs are useful for operator-controlled
// mirrors and offline tests; they add no privilege beyond the already accepted
// remote absolute-path source form because both execute as the target worker.
func validateProvisionCloneSource(raw string) error {
	if raw == "" || len(raw) > 4096 || !utf8.ValidString(raw) || strings.IndexFunc(raw, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 {
		return errors.New("clone URL must be bounded printable UTF-8")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return errors.New("clone URL is not a valid URL")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return errors.New("clone URL must not contain query or fragment components")
	}
	switch u.Scheme {
	case "https":
		// HTTPS userinfo is commonly exactly where a token or password is hidden,
		// even when the password field itself is empty. Reject it wholesale rather
		// than trying to classify which username is merely decorative.
		if u.User != nil {
			return errors.New("https clone URL must not contain userinfo or credentials")
		}
		if u.Host == "" || u.Path == "" {
			return errors.New("network clone URL requires a host and repository path")
		}
	case "ssh":
		// SSH spellings conventionally carry a login such as git@host. That user
		// name is routing metadata rather than a secret, but a password component
		// still must never enter durable SQL.
		if u.User != nil {
			if _, hasPassword := u.User.Password(); hasPassword {
				return errors.New("ssh clone URL must not contain a password")
			}
		}
		if u.Host == "" || u.Path == "" {
			return errors.New("network clone URL requires a host and repository path")
		}
	case "file":
		if u.User != nil {
			return errors.New("file clone URL must not contain userinfo")
		}
		if u.Host != "" || u.Path == "" {
			return errors.New("file clone URL requires an empty host and a repository path")
		}
	default:
		return errors.New("clone URL scheme must be https, ssh, or file")
	}
	return nil
}

// provisionClonePath returns the worker-managed source cache for one
// preallocated task. Keeping clones under the worker's state directory makes
// ownership unambiguous: only this provisioning lifecycle may reset that
// directory, and user repositories outside the state tree are never deleted.
func provisionClonePath(state, task string) (string, error) {
	// Keep the command-layer spelling delegated to workspace storage ownership:
	// cleanup must recognize this exact path later before it is allowed to
	// delete anything, so duplicating the derivation here would create a
	// dangerous layout drift point.
	return workspace.ProvisionSourceRepositoryPath(state, task)
}

// provisionMirrorRetention bounds how long an idle source mirror may occupy
// worker disk. Seven days keeps repeated intake of the same large repository
// fast across ordinary operator iteration without making the cache effectively
// permanent. Because task clones are created with --dissociate, deleting an
// expired mirror cannot invalidate any checkout that already borrowed objects
// from it during clone construction.
const provisionMirrorRetention = 7 * 24 * time.Hour

type provisionMirrorCache struct {
	key        string
	root       string
	repository string
	sourceFile string
	usedFile   string
}

// provisionMirrorForSource derives the worker-local mirror identity from the
// exact validated source spelling. A SHA-256 digest avoids putting repository
// paths or hostnames in filesystem names; the exact source is still stored in
// source.txt and checked before reuse so an astronomically unlikely digest
// collision is fail-closed cache corruption rather than cross-repository
// object reuse.
func provisionMirrorForSource(state, source string) (provisionMirrorCache, error) {
	stateRoot, err := workspace.CanonicalStateDir(state)
	if err != nil {
		return provisionMirrorCache{}, err
	}
	sum := sha256.Sum256([]byte(source))
	key := hex.EncodeToString(sum[:])
	root := filepath.Join(stateRoot, "provision-mirrors", key)
	return provisionMirrorCache{
		key:        key,
		root:       root,
		repository: filepath.Join(root, "repository.git"),
		sourceFile: filepath.Join(root, "source.txt"),
		usedFile:   filepath.Join(root, "last-used"),
	}, nil
}

// validateProvisionCacheAncestry refuses symlink relocation before any cache
// reset. The collection directory itself (provision-sources or
// provision-mirrors) is the trusted boundary; every existing component below
// it must be a real directory/file path component, never a symlink selected
// by a local attacker or a corrupted previous run.
func validateProvisionCacheAncestry(cacheDir, collection string) error {
	for current := cacheDir; ; current = filepath.Dir(current) {
		info, statErr := os.Lstat(current)
		if statErr == nil && info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("provision cache path %q must not relocate through a symlink", current)
		}
		if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
			return statErr
		}
		parent := filepath.Dir(current)
		if parent == current || filepath.Base(current) == collection {
			break
		}
	}
	return nil
}

// lockProvisionMirror waits for the cache mutex. Unlike task materialization,
// where contention proves another owner is making progress and the loser can
// simply abandon its stale SQL claim, mirror contention has no per-task lock
// to fall back to. The operation context is still the fixed provisioning
// deadline, so a wedged owner cannot queue this worker forever.
func lockProvisionMirror(ctx context.Context, state, key string) (func() error, error) {
	for {
		unlock, err := workspace.LockProvisioningCache(ctx, state, key)
		if err == nil {
			return unlock, nil
		}
		if !workspace.LockInUse(err) {
			return nil, err
		}
		timer := time.NewTimer(100 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

// provisionMirrorShapeValid checks cache object types without following
// symlinks. This is distinct from ancestry validation: RemoveAll never follows
// a child symlink during reset, but fetch/source-marker/last-used operations
// would follow one during reuse. Treating such a cache as invalid makes the
// subsequent reset safe and prevents worker-state corruption from redirecting
// Git or file writes outside provision-mirrors.
func provisionMirrorShapeValid(mirror provisionMirrorCache) bool {
	repository, err := os.Lstat(mirror.repository)
	if err != nil || !repository.IsDir() || repository.Mode()&os.ModeSymlink != 0 {
		return false
	}
	for _, path := range []string{mirror.sourceFile, mirror.usedFile} {
		info, err := os.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			// source.txt is validated separately because it is required for exact
			// reuse; last-used may legitimately be absent in a cache written by an
			// interrupted or older implementation.
			if path == mirror.usedFile {
				continue
			}
		}
		if err != nil || !info.Mode().IsRegular() || info.Mode()&os.ModeSymlink != 0 {
			return false
		}
	}
	return true
}

// ensureProvisionMirror creates or refreshes the exact-source mirror and
// returns with its mutex still held. The caller must keep that mutex through
// the reference clone: cleanup uses the same mutex, so the mirror cannot be
// deleted while Git is reading objects from it. The mirror is an availability
// cache only. A corrupt or foreign cache is reset inside the provision-owned
// directory. A fetch failure is returned instead of silently reusing a stale
// source snapshot; the caller may still choose a direct clone that contacts the
// authoritative source rather than the mirror.
func ensureProvisionMirror(ctx context.Context, state, source string) (provisionMirrorCache, func() error, error) {
	mirror, err := provisionMirrorForSource(state, source)
	if err != nil {
		return provisionMirrorCache{}, nil, err
	}
	unlock, err := lockProvisionMirror(ctx, state, mirror.key)
	if err != nil {
		return provisionMirrorCache{}, nil, fmt.Errorf("lock provision mirror cache: %w", err)
	}
	usable := provisionMirrorShapeValid(mirror) && workspace.IsBareGitRepository(ctx, mirror.repository)
	if usable {
		stored, readErr := os.ReadFile(mirror.sourceFile)
		usable = readErr == nil && string(stored) == source
	}
	if !usable {
		if err := validateProvisionCacheAncestry(mirror.root, "provision-mirrors"); err != nil {
			_ = unlock()
			return provisionMirrorCache{}, nil, err
		}
		if err := os.RemoveAll(mirror.root); err != nil {
			_ = unlock()
			return provisionMirrorCache{}, nil, fmt.Errorf("reset invalid provision mirror cache: %w", err)
		}
		if err := os.MkdirAll(mirror.root, 0o700); err != nil {
			_ = unlock()
			return provisionMirrorCache{}, nil, err
		}
		if err := workspace.CloneMirrorRepository(ctx, source, mirror.repository); err != nil {
			_ = unlock()
			return provisionMirrorCache{}, nil, err
		}
		if err := os.WriteFile(mirror.sourceFile, []byte(source), 0o600); err != nil {
			_ = unlock()
			return provisionMirrorCache{}, nil, fmt.Errorf("record provision mirror source: %w", err)
		}
	} else if err := workspace.FetchMirrorRepository(ctx, mirror.repository); err != nil {
		_ = unlock()
		return provisionMirrorCache{}, nil, fmt.Errorf("refresh provision mirror: %w", err)
	}
	// last-used is operational cache metadata, not evidence needed for clone
	// correctness. Updating it while holding the cache mutex gives cleanup a
	// stable retention decision without a second write-serialization protocol.
	now := time.Now()
	if err := os.WriteFile(mirror.usedFile, []byte(now.UTC().Format(time.RFC3339Nano)), 0o600); err != nil {
		_ = unlock()
		return provisionMirrorCache{}, nil, fmt.Errorf("record provision mirror use: %w", err)
	}
	return mirror, unlock, nil
}

func validProvisionMirrorKey(key string) bool {
	if len(key) != sha256.Size*2 {
		return false
	}
	for _, r := range key {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return false
		}
	}
	return true
}

// cleanupProvisionMirrors deletes invalid or retention-expired mirror caches.
// It deliberately uses non-blocking lock acquisition: an active clone is a
// reason to leave the mirror untouched, not a scan failure. Deletion is safe
// for completed clones because reference cloning always uses --dissociate;
// the mirror never remains an alternate object dependency of a task checkout.
func cleanupProvisionMirrors(ctx context.Context, state string) error {
	stateRoot, err := workspace.CanonicalStateDir(state)
	if err != nil {
		return err
	}
	root := filepath.Join(stateRoot, "provision-mirrors")
	entries, err := os.ReadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var errs []error
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		key := entry.Name()
		mirrorRoot := filepath.Join(root, key)
		if !validProvisionMirrorKey(key) {
			// Foreign names cannot participate in the implementation's lock
			// namespace because cache locks deliberately accept only digest-shaped
			// keys. They are still inside the provision-owned collection, so remove
			// them after ancestry validation rather than emitting the same scan
			// warning forever.
			if err := validateProvisionCacheAncestry(mirrorRoot, "provision-mirrors"); err != nil {
				errs = append(errs, err)
			} else if err := os.RemoveAll(mirrorRoot); err != nil {
				errs = append(errs, fmt.Errorf("remove invalid provision mirror cache %s: %w", key, err))
			}
			continue
		}
		unlock, lockErr := workspace.LockProvisioningCache(ctx, state, key)
		if lockErr != nil {
			if workspace.LockInUse(lockErr) {
				continue
			}
			errs = append(errs, fmt.Errorf("lock provision mirror %s for cleanup: %w", key, lockErr))
			continue
		}
		remove := false
		repository := filepath.Join(mirrorRoot, "repository.git")
		sourceFile := filepath.Join(mirrorRoot, "source.txt")
		usedFile := filepath.Join(mirrorRoot, "last-used")
		storedSource, sourceErr := os.ReadFile(sourceFile)
		used, usedErr := os.Stat(usedFile)
		switch {
		case !provisionMirrorShapeValid(provisionMirrorCache{root: mirrorRoot, repository: repository, sourceFile: sourceFile, usedFile: usedFile}) || !workspace.IsBareGitRepository(ctx, repository) || sourceErr != nil || len(storedSource) == 0:
			// A crash between clone --mirror and source publication leaves a
			// structurally ambiguous cache. It is provision-owned and not yet
			// proven exact-source, so retaining it has no recovery value.
			remove = true
		case usedErr == nil && time.Since(used.ModTime()) > provisionMirrorRetention:
			remove = true
		case usedErr != nil && errors.Is(usedErr, os.ErrNotExist):
			// Old or interrupted caches may predate the marker. Use the mirror
			// directory timestamp as the last observable activity; if that is
			// also unreadable, fail closed and remove the provision-owned cache.
			activity, activityErr := os.Stat(repository)
			remove = activityErr != nil || time.Since(activity.ModTime()) > provisionMirrorRetention
		}
		if remove {
			if err := validateProvisionCacheAncestry(mirrorRoot, "provision-mirrors"); err != nil {
				errs = append(errs, err)
			} else if err := os.RemoveAll(mirrorRoot); err != nil {
				errs = append(errs, fmt.Errorf("remove provision mirror cache %s: %w", key, err))
			}
		}
		if err := unlock(); err != nil {
			errs = append(errs, fmt.Errorf("release provision mirror cleanup lock %s: %w", key, err))
		}
	}
	return errors.Join(errs...)
}

// materializeProvisionClone returns a reusable clone cache path. A complete
// clone is idempotently reused after a worker crash. A partial clone is removed
// only because it is inside the provision-owned cache; the function never
// retries by deleting the operator's original repository. New clones first try
// the exact-source worker mirror so repeated intake of a large repository does
// not copy the full object database over the network for every task. Mirror
// use is opportunistic rather than a second source authority: the final clone
// still reads refs from the requested source, and fallback to a direct clone
// preserves intake availability if the local cache is corrupt or unavailable.
func materializeProvisionClone(ctx context.Context, state, task, source string) (string, error) {
	if err := validateProvisionCloneSource(source); err != nil {
		return "", err
	}
	path, err := provisionClonePath(state, task)
	if err != nil {
		return "", err
	}
	if workspace.IsGitWorktree(ctx, path) {
		if _, err := workspace.RepositoryHead(ctx, path); err == nil {
			return path, nil
		}
		// An empty upstream clone is a Git worktree but not a usable coder base:
		// it has no immutable starting commit for the task worktree. The cache is
		// provision-owned, so reset and clone again instead of pinning that unborn
		// state forever after the upstream gains its first commit.
	}
	// Cancellation is never evidence that the cache is incomplete. This matters
	// even before workspace.json publication, and it is critical after first
	// admission: the task worktree may use this clone as its shared Git metadata
	// directory, so deleting it merely because a deadline interrupted the probe
	// would destroy the published checkout's recovery evidence.
	if err := ctx.Err(); err != nil {
		return "", err
	}
	cacheDir := filepath.Dir(path)
	// TaskDir validates the canonical state root but not this sibling cache,
	// because the cache does not exist on ordinary tasks. Refuse symlinked
	// cache ancestry before the destructive reset; the worker must never let a
	// pre-planted link redirect RemoveAll outside the provision-owned subtree.
	if err := validateProvisionCacheAncestry(cacheDir, "provision-sources"); err != nil {
		return "", err
	}
	resetCache := func() error {
		if err := os.RemoveAll(cacheDir); err != nil {
			return fmt.Errorf("reset incomplete provision clone cache: %w", err)
		}
		if err := os.MkdirAll(cacheDir, 0o700); err != nil {
			return err
		}
		return nil
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := resetCache(); err != nil {
		return "", err
	}
	// The mirror is only an object cache. Even when it is healthy, Git still
	// contacts the original source for the authoritative ref advertisement;
	// --dissociate then copies the selected objects into the task clone. Thus a
	// later mirror cleanup cannot invalidate a published task checkout, and a
	// corrupt mirror cannot silently choose different repository content.
	mirror, unlockMirror, mirrorErr := ensureProvisionMirror(ctx, state, source)
	cloneErr := mirrorErr
	if mirrorErr == nil {
		cloneErr = workspace.CloneRepositoryWithReference(ctx, source, mirror.repository, path)
		if err := unlockMirror(); err != nil && cloneErr == nil {
			cloneErr = fmt.Errorf("release provision mirror cache lock: %w", err)
		}
	}
	if cloneErr != nil {
		// Cancellation ends this attempt's ownership of the per-task cache shape.
		// The outer worker may make the row visible to a retry before this helper's
		// goroutine has fully unwound, so a post-cancellation fallback must never
		// begin another destructive reset of the shared directory. Keeping the
		// partial cache is safe: a later non-cancelled attempt still performs its
		// own pre-clone reset before mutation.
		if err := ctx.Err(); err != nil {
			return "", err
		}
		// A mirror failure is operational cache state, not proof that the source
		// itself is unusable. Remove only the partial per-task clone and retry
		// once without the reference. This preserves availability for the first
		// intake on a worker with corrupt cache state while keeping every error
		// visible if the source itself is genuinely unreachable.
		if resetErr := resetCache(); resetErr != nil {
			return "", fmt.Errorf("mirror-assisted clone failed: %v; reset partial task clone: %v", cloneErr, resetErr)
		}
		if directErr := workspace.CloneRepository(ctx, source, path); directErr != nil {
			return "", fmt.Errorf("mirror-assisted clone failed: %v; direct clone failed: %w", cloneErr, directErr)
		}
	}
	if !workspace.IsGitWorktree(ctx, path) {
		return "", errors.New("clone completed but did not produce the expected worktree")
	}
	return path, nil
}

// resetIncompleteProvisionWorkspace removes only a task directory that never
// reached workspace.json publication. Once the record exists, corruption or a
// missing source checkout is operator-visible evidence: provisioning must fail
// rather than silently deleting a workspace that may already have reached queue
// admission in a previous crashed attempt.
func resetIncompleteProvisionWorkspace(ctx context.Context, repository, state, task string) error {
	taskDir, err := workspace.TaskDir(state, task)
	if err != nil {
		return err
	}
	if _, err := os.Lstat(filepath.Join(taskDir, "workspace.json")); err == nil {
		return errors.New("existing task record is not reusable; refusing to delete published workspace evidence")
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("inspect incomplete task record: %w", err)
	}
	// Git keeps worktree registration in the repository's common metadata, not
	// inside the task directory. Remove that registration before deleting the
	// provision-owned files; reversing the order strands the exact path and
	// makes every later retry fail before it can reach the corrected setup step.
	if err := workspace.RemoveWorktreeRegistration(ctx, repository, filepath.Join(taskDir, "worktree")); err != nil {
		return err
	}
	if err := os.RemoveAll(taskDir); err != nil {
		return fmt.Errorf("reset incomplete provision task directory: %w", err)
	}
	return nil
}

func serviceMigrationRecord(ctx context.Context, service *t3.Service, task string) (*t3.ServiceMigration, error) {
	migration, err := service.ServiceMigration(ctx, task)
	if errors.Is(err, t3.ErrServiceMigrationNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &migration, nil
}

// executeServiceBranchProvision materializes a control-plane branch on the
// worker that owns the source execution domain. The row is only a claim: all
// placement, migration, snapshot and Git-object facts are re-read here after
// claiming because a browser response cannot be a transaction with either the
// remote checkout or lifecycle changes.
func executeServiceBranchProvision(ctx context.Context, state string, service *t3.Service, tokenFile string, provision t3.ServiceProvision) (string, error) {
	spec := provision.Spec
	if service.ExecutionPlacement() != provision.TargetPlacement {
		return "", fmt.Errorf("branch provision target %q is not this execution placement %q", provision.TargetPlacement, service.ExecutionPlacement())
	}
	if err := service.CheckStoreConfigCurrent(); err != nil {
		return "", err
	}
	item, err := workspace.Open(ctx, state, spec.Source)
	if err != nil {
		return "", fmt.Errorf("open branch source workspace: %w", err)
	}
	assignment, err := service.WorkerAssignment(ctx, spec.Source)
	hasAssignment := true
	if errors.Is(err, t3.ErrServiceWorkerAssignmentNotFound) || errors.Is(err, t3.ErrServiceWorkerAssignmentUnavailable) {
		hasAssignment = false
	} else if err != nil {
		return "", fmt.Errorf("read branch source worker assignment: %w", err)
	}
	// Remote branch rows are routing claims, not first-use placement ownership.
	// They are valid only while the exact preallocated target remains the active
	// assignment; otherwise migration/decommission could make a control-plane
	// worker mutate a checkout it no longer owns.
	if !hasAssignment || assignment.State != t3.ServiceWorkerAssignmentActive || assignment.Placement != provision.TargetPlacement || assignment.Placement != service.ExecutionPlacement() {
		return "", fmt.Errorf("branch source task is no longer actively assigned to target placement %q", provision.TargetPlacement)
	}
	migration, err := serviceMigrationRecord(ctx, service, spec.Source)
	if err != nil {
		return "", fmt.Errorf("read branch source migration state: %w", err)
	}
	if err := branchControlBlock(item, assignment, hasAssignment, migration, service.ExecutionPlacement()); err != nil {
		return "", err
	}
	// The pinned source thread remains valid even if the operator later forks
	// the source task onto a new active branch: threads are immutable
	// conversation branches, and the provision must never silently retarget to
	// whichever branch happens to be active when the worker claims it.
	boundary := spec.BranchBoundaryEntry
	if boundary == "" {
		return "", errors.New("branch provision has an empty boundary entry")
	}
	snapshot, err := service.TurnSnapshot(ctx, spec.Source, boundary)
	if err != nil {
		return "", fmt.Errorf("read pinned branch turn snapshot: %w", err)
	}
	if snapshot.Error != "" || snapshot.Checkpoint == "" {
		return "", fmt.Errorf("%w: %s", errBranchSnapshotUnhealthy, snapshot.Error)
	}
	if snapshot.Checkpoint != spec.BranchCheckpoint {
		return "", fmt.Errorf("branch turn snapshot checkpoint changed from pinned %q to %q", spec.BranchCheckpoint, snapshot.Checkpoint)
	}
	_, _, warning, err := createServiceBranchWorkspaceWithCreationLock(ctx, state, service, tokenFile, item, spec.BranchSourceThread, boundary, snapshot, provision.Task)
	return warning, err
}

// executeServiceProvision performs the worker-local half of remote intake. The
// order is deliberate: materialize and record a constructible workspace first,
// register the factory second, and only then publish the first durable input.
// A crash before admission is therefore recoverable by retry/requeue, while a
// crash after admission is bounded by the provisioning-stable input key.
func executeServiceProvision(ctx context.Context, state string, service *t3.Service, tokenFile string, provision t3.ServiceProvision) (runID, warning string, err error) {
	spec := provision.Spec
	if spec.SourceKind == t3.ServiceProvisionSourceBranch {
		warning, err := executeServiceBranchProvision(ctx, state, service, tokenFile, provision)
		return "", warning, err
	}
	// Validate execution-environment dependent settings before any clone or
	// workspace mutation. A missing worker credential or malformed approval mode
	// is a clean provisioning failure, not a partially materialized checkout that
	// could never have been admitted.
	resolvedModel, err := t3.ResolveModelWithConfig(filepath.Join(state, "threads3"), spec.Model)
	if err != nil {
		return "", "", fmt.Errorf("resolve target worker model: %w", err)
	}
	spec.ApprovalMode = t3.CanonicalApprovalMode(spec.ApprovalMode)
	if err := t3.ValidateApprovalMode(spec.ApprovalMode); err != nil {
		return "", "", fmt.Errorf("validate provision approval mode: %w", err)
	}
	repository := ""
	switch spec.SourceKind {
	case t3.ServiceProvisionSourcePath:
		if !filepath.IsAbs(spec.Source) {
			return "", "", errors.New("remote repository source must be an absolute path on the target worker")
		}
		repository = spec.Source
	case t3.ServiceProvisionSourceClone:
		repository, err = materializeProvisionClone(ctx, state, provision.Task, spec.Source)
		if err != nil {
			return "", "", err
		}
	default:
		return "", "", fmt.Errorf("unsupported provision source kind %q", spec.SourceKind)
	}

	repositoryRoot, err := workspace.RepositoryRoot(ctx, repository)
	if err != nil {
		return "", "", err
	}
	taskWorkspace, openErr := workspace.Open(ctx, state, provision.Task)
	if openErr != nil {
		// A directory without workspace.json is necessarily an incomplete attempt
		// by this same one-shot provision because task IDs are preallocated random
		// identities. A directory with the record is evidence and is never reset
		// here, even if opening it currently fails.
		if resetErr := resetIncompleteProvisionWorkspace(ctx, repository, state, provision.Task); resetErr != nil {
			return "", "", fmt.Errorf("open existing provision workspace: %w; reset incomplete state: %v", openErr, resetErr)
		}
		taskWorkspace, err = workspace.PrepareWithID(ctx, repository, state, false, provision.Task)
		if err != nil {
			return "", "", fmt.Errorf("prepare remote workspace: %w", err)
		}
	} else if taskWorkspace.ID != provision.Task || taskWorkspace.InPlace || taskWorkspace.Repository != repositoryRoot {
		// A preallocated ID is random, but random collision is not the only way
		// this branch can occur: an operator may have scanned or created local
		// state while a provision was retrying. Published workspace evidence is
		// never rewritten to fit the provisioning spec, because doing so would
		// destroy the audit boundary between two different task definitions.
		return "", "", fmt.Errorf("existing task record does not match provisioned repository %q", repositoryRoot)
	}
	launch := taskLaunchSettings{
		Model:            resolvedModel,
		ApprovalMode:     spec.ApprovalMode,
		Budget:           spec.Budget,
		FallbackModels:   append([]string(nil), spec.FallbackModels...),
		SandboxNetwork:   spec.SandboxNetwork,
		SandboxReadRoots: append([]string(nil), spec.SandboxReadRoots...),
		Policy:           append([]byte(nil), spec.Policy...),
	}
	// PrepareWithID publishes workspace.json before launch.apply has run, so
	// the file alone cannot distinguish "crash before launch capture" from
	// "fully admitted provisioning record". Model and approval mode are required
	// launch fields and are written only by the atomic post-launch Save: neither
	// means pre-launch recovery may still apply them; both means the initial
	// checkpoint is already frozen evidence and must never be recaptured after
	// the first queue admission. A lone field is impossible through the atomic
	// write path and therefore indicates tampered or corrupt evidence.
	hasModel := taskWorkspace.Model != ""
	hasApprovalMode := taskWorkspace.ApprovalMode != ""
	switch {
	case hasModel && hasApprovalMode:
		if err := validateProvisionedLaunchRecord(taskWorkspace, launch, spec); err != nil {
			return "", "", err
		}
	case hasModel || hasApprovalMode:
		return "", "", errors.New("existing task record has incomplete launch evidence")
	default:
		checkpointErr := launch.apply(ctx, &taskWorkspace)
		if checkpointErr != nil {
			warning = checkpointErr.Error()
		}
		taskWorkspace.SessionBackend = workspace.SessionBackendSharedSQL
		storeCfg, err := t3.LoadServiceStoreConfig(state)
		if err != nil {
			return "", "", fmt.Errorf("load target service store config: %w", err)
		}
		taskWorkspace.SessionStoreBackend = storeCfg.Backend
		taskWorkspace.SessionStoreEndpoint, err = t3.ServiceStoreEndpoint(storeCfg)
		if err != nil {
			return "", "", fmt.Errorf("parse target service store endpoint: %w", err)
		}
		taskWorkspace.IssueURL = spec.IssueURL
		taskWorkspace.IssueRepository = spec.IssueRepository
		taskWorkspace.IssueNumber = spec.IssueNumber
		taskWorkspace.IssueTitle = spec.IssueTitle
		if err := taskWorkspace.Save(state); err != nil {
			return "", "", fmt.Errorf("save provisioned task record: %w", err)
		}
	}

	exported, err := serviceWorkspaceFor(ctx, state, provision.Task)
	if err != nil {
		return "", "", fmt.Errorf("build provisioned workspace agent: %w", err)
	}
	if err := validateDynamicServiceToken(tokenFile, exported); err != nil {
		return "", "", err
	}
	if err := service.RegisterWorkspace(exported); err != nil && !errors.Is(err, t3.ErrServiceWorkspaceExists) {
		return "", "", fmt.Errorf("register provisioned workspace agent: %w", err)
	}
	key, err := t3.ServiceProvisionInputKey(provision.Task)
	if err != nil {
		return "", "", err
	}
	runID, err = service.EnqueuePromptWithKey(ctx, provision.Task, taskWorkspace.Thread, spec.Prompt, key)
	if err != nil {
		return "", "", fmt.Errorf("queue provisioned intake run: %w", err)
	}
	return runID, warning, nil
}

// provisionPolicyDocumentsEqual compares JSON documents rather than raw byte
// spellings. workspace.Save uses MarshalIndent for the whole task record, so a
// compact policy admitted in the provisioning spec can legitimately reappear
// with insignificant whitespace after workspace.Open; rejecting that spelling
// would make every corrected retry fail against unchanged launch evidence.
func provisionPolicyDocumentsEqual(saved, launch json.RawMessage) bool {
	if len(saved) == 0 || len(launch) == 0 {
		return len(saved) == len(launch)
	}
	var compactSaved, compactLaunch bytes.Buffer
	if err := json.Compact(&compactSaved, saved); err != nil {
		return false
	}
	if err := json.Compact(&compactLaunch, launch); err != nil {
		return false
	}
	return bytes.Equal(compactSaved.Bytes(), compactLaunch.Bytes())
}

// validateProvisionedLaunchRecord proves that an already published workspace
// record belongs to this exact provisioning specification before recovery
// reuses it. Approval mode is compared in x/code's case-insensitive policy
// space: records written before the service canonicalized durable spellings
// must remain retryable after upgrade, while plan/ask/auto/yolo remain distinct
// launch evidence. Thread is deliberately absent because operator forking may advance
// that mutable active-thread pointer after admission; all compared fields are
// immutable launch evidence. Most importantly the checkpoint is not recomputed
// here: once queue admission may have happened, user or model edits can already
// exist, and replacing the original pre-run checkpoint would make ordinary undo
// preserve work it is supposed to remove.
func validateProvisionedLaunchRecord(w workspace.Workspace, launch taskLaunchSettings, spec t3.ServiceProvisionSpec) error {
	if w.Model != launch.Model || t3.CanonicalApprovalMode(w.ApprovalMode) != t3.CanonicalApprovalMode(launch.ApprovalMode) ||
		w.BudgetMaxTurns != launch.Budget.MaxTurns || w.BudgetMaxInputTokens != launch.Budget.MaxInputTokens ||
		w.BudgetMaxOutputTokens != launch.Budget.MaxOutputTokens || w.BudgetMaxDuration != launch.Budget.MaxDuration ||
		w.BudgetMaxCostUSD != launch.Budget.MaxCostUSD ||
		!slices.Equal(w.FallbackModels, launch.FallbackModels) ||
		w.SandboxNetwork != launch.SandboxNetwork || !slices.Equal(w.SandboxReadRoots, launch.SandboxReadRoots) ||
		!provisionPolicyDocumentsEqual(w.Policy, launch.Policy) ||
		w.SessionBackend != workspace.SessionBackendSharedSQL ||
		w.IssueURL != spec.IssueURL || w.IssueRepository != spec.IssueRepository ||
		w.IssueNumber != spec.IssueNumber || w.IssueTitle != spec.IssueTitle {
		return fmt.Errorf("existing task record does not match provisioned launch specification")
	}
	return nil
}

// executeServiceProvisionWithRenewal keeps the SQL claim alive while clone or
// worktree creation is in progress. Losing renewal ownership cancels local work
// before completion: continuing after another worker owns the row could turn a
// legitimate stale-claim recovery into two racing materializations.
func executeServiceProvisionWithRenewal(ctx context.Context, state string, service *t3.Service, tokenFile string, provision t3.ServiceProvision) (runID, warning string, err error) {
	return executeServiceProvisionWithRenewalDeadline(ctx, state, service, tokenFile, provision, serviceProvisionExecutionTimeout)
}

// serviceProvisionExecutionTimeout is deliberately not an operator setting in
// v0. A large clone may legitimately take minutes, but an unreachable SSH
// endpoint or credential prompt must not renew its SQL claim forever and block
// every later intake row behind it. Fifteen minutes is a conservative material
// upper bound for the worker-local phase; expiry is recorded as a provisioning
// failure so the operator can correct the source and explicitly retry.
const serviceProvisionExecutionTimeout = 15 * time.Minute

func executeServiceProvisionWithRenewalDeadline(ctx context.Context, state string, service *t3.Service, tokenFile string, provision t3.ServiceProvision, timeout time.Duration) (runID, warning string, err error) {
	type result struct {
		runID   string
		warning string
		err     error
	}
	opCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	done := make(chan result, 1)
	go func() {
		runID, warning, err := executeServiceProvision(opCtx, state, service, tokenFile, provision)
		done <- result{runID: runID, warning: warning, err: err}
	}()
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case result := <-done:
			return result.runID, result.warning, result.err
		case <-ticker.C:
			if renewErr := service.RenewServiceProvisionClaim(ctx, provision.Task); renewErr != nil {
				cancel()
				// Ownership loss is terminal for this claimant, but returning before
				// the local operation unwinds would release the provisioning lock while
				// stale filesystem mutation is still in flight. Git execution is
				// context-cancelled (including a bounded wait for orphaned transport
				// pipes), so waiting here is the correctness-preserving tradeoff: a
				// wedged local operation keeps the task lock and blocks conflicting
				// mutation rather than racing a retry.
				<-done
				return "", "", fmt.Errorf("renew provision claim: %w", renewErr)
			}
		case <-opCtx.Done():
			// The result channel gets priority when cancellation and completion
			// race; a successful durable admission must not be re-labelled as a
			// timeout merely because the select observed the deadline first. If the
			// result is not ready, still wait for the local operation to unwind
			// before returning. The caller releases the task provisioning lock on
			// this return path, and asynchronous reset/removal must never outlive
			// that lock where a retry can reuse the same directory.
			select {
			case result := <-done:
				return result.runID, result.warning, result.err
			default:
			}
			result := <-done
			if result.err == nil {
				return result.runID, result.warning, nil
			}
			if ctx.Err() == nil && errors.Is(opCtx.Err(), context.DeadlineExceeded) {
				return "", "", fmt.Errorf("provision execution exceeded fixed %s deadline", timeout)
			}
			return "", "", opCtx.Err()
		}
	}
}

// processServiceProvisions is the scan-driven remote-intake worker loop. It is
// intentionally separate from workspace scanning because the row names a task
// that does not yet exist locally. SQL compare-and-swap claims make overlapping
// same-domain workers safe; only the winner performs clone/materialization.
func processServiceProvisions(ctx context.Context, state string, service *t3.Service, tokenFile string) error {
	// Provisioning is new execution admission even though its first phase is
	// filesystem materialization. A rotated service store must fail closed before
	// a worker creates new checkout state that the replacement backend cannot
	// honestly route or audit.
	if err := service.CheckStoreConfigCurrent(); err != nil {
		return err
	}
	// Mirror garbage collection is deliberately best-effort scan maintenance:
	// a corrupt cache must not block direct-clone fallback or admission of new
	// work. Any cleanup error is joined into the scan warning set after the
	// provisioning rows themselves have been processed.
	mirrorCleanupErr := cleanupProvisionMirrors(ctx, state)
	retired, err := service.ServicePlacementDecommissioned(ctx, service.ExecutionPlacement())
	if err != nil {
		return fmt.Errorf("inspect provision target decommission: %w", err)
	}
	if retired {
		return nil
	}
	rows, err := service.ClaimableServiceProvisions(ctx)
	if err != nil {
		return fmt.Errorf("list claimable service provisions: %w", err)
	}
	var errs []error
	if mirrorCleanupErr != nil {
		errs = append(errs, fmt.Errorf("clean provision mirror caches: %w", mirrorCleanupErr))
	}
	for _, row := range rows {
		claimed, ok, err := service.ClaimServiceProvision(ctx, row.Task, row.Revision)
		if err != nil {
			errs = append(errs, fmt.Errorf("claim provision %s: %w", row.Task, err))
			continue
		}
		if !ok {
			continue
		}
		var runID, warning string
		var executeErr error
		// SQL claim recovery is deliberately conservative: a renewal stall can
		// make a still-running first claimant look stale before cancellation has
		// propagated. The local provisioning mutex closes the filesystem race in
		// that overlap window for workers sharing this execution domain; SQL still
		// remains the cross-process ownership authority and renewal cancellation
		// still decides which claimant may complete the row.
		unlock, lockErr := workspace.LockProvisioning(ctx, state, claimed.Task)
		if lockErr != nil {
			if workspace.LockInUse(lockErr) {
				// Lock contention means another same-domain process is still
				// materializing this exact preallocated task even though SQL stale-
				// claim recovery made this process the current row owner. Do not turn
				// that overlap into a terminal failure: leave the SQL claim to expire,
				// after which requeue recovery can complete from whatever workspace
				// evidence the active materializer managed to publish.
				continue
			}
			executeErr = fmt.Errorf("lock provision workspace materialization: %w", lockErr)
		} else {
			runID, warning, executeErr = executeServiceProvisionWithRenewal(ctx, state, service, tokenFile, claimed)
			if unlockErr := unlock(); unlockErr != nil && executeErr == nil {
				executeErr = fmt.Errorf("release provision workspace materialization lock: %w", unlockErr)
			}
		}
		if executeErr != nil {
			if _, failErr := service.FailServiceProvision(ctx, claimed.Task, claimed.Revision, executeErr); failErr != nil && !errors.Is(failErr, t3.ErrServiceProvisionConflict) {
				errs = append(errs, fmt.Errorf("record provision %s failure: %w", claimed.Task, failErr))
			}
			continue
		}
		if _, err := service.CompleteServiceProvision(ctx, claimed.Task, runID, warning, claimed.Revision); err != nil {
			if errors.Is(err, t3.ErrServiceProvisionConflict) {
				current, readErr := service.ServiceProvision(ctx, claimed.Task)
				if readErr == nil && current.State == t3.ServiceProvisionCompleted {
					continue
				}
			}
			errs = append(errs, fmt.Errorf("complete provision %s: %w", claimed.Task, err))
		}
	}
	return errors.Join(errs...)
}
