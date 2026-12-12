package main

import (
	"bytes"
	"context"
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
	taskDir, err := workspace.TaskDir(state, task)
	if err != nil {
		return "", err
	}
	// TaskDir is <state>/tasks/<id>. Deriving the sibling cache from that
	// validated path rather than concatenating state manually preserves the
	// same task-ID and symlink validation rules.
	stateRoot := filepath.Dir(filepath.Dir(taskDir))
	return filepath.Join(stateRoot, "provision-sources", task, "repository"), nil
}

// materializeProvisionClone returns a reusable clone cache path. A complete
// clone is idempotently reused after a worker crash. A partial clone is removed
// only because it is inside the provision-owned cache; the function never
// retries by deleting the operator's original repository.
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
	// cache ancestry before the only destructive reset in provisioning; the
	// worker must never let a pre-planted link redirect RemoveAll outside the
	// provision-owned state subtree.
	for current := cacheDir; ; current = filepath.Dir(current) {
		info, statErr := os.Lstat(current)
		if statErr == nil && info.Mode()&os.ModeSymlink != 0 {
			return "", fmt.Errorf("provision clone cache path %q must not relocate through a symlink", current)
		}
		if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
			return "", statErr
		}
		parent := filepath.Dir(current)
		if parent == current || filepath.Base(current) == "provision-sources" {
			break
		}
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := os.RemoveAll(cacheDir); err != nil {
		return "", fmt.Errorf("reset incomplete provision clone cache: %w", err)
	}
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		return "", err
	}
	if err := workspace.CloneRepository(ctx, source, path); err != nil {
		return "", err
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

// executeServiceProvision performs the worker-local half of remote intake. The
// order is deliberate: materialize and record a constructible workspace first,
// register the factory second, and only then publish the first durable input.
// A crash before admission is therefore recoverable by retry/requeue, while a
// crash after admission is bounded by the provisioning-stable input key.
func executeServiceProvision(ctx context.Context, state string, service *t3.Service, tokenFile string, provision t3.ServiceProvision) (runID, warning string, err error) {
	spec := provision.Spec
	// Validate execution-environment dependent settings before any clone or
	// workspace mutation. A missing worker credential or malformed approval mode
	// is a clean provisioning failure, not a partially materialized checkout that
	// could never have been admitted.
	resolvedModel, err := t3.ResolveModel(spec.Model)
	if err != nil {
		return "", "", fmt.Errorf("resolve target worker model: %w", err)
	}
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
// validateProvisionedLaunchRecord proves that an already published workspace
// record belongs to this exact provisioning specification before recovery
// reuses it. Thread is deliberately absent because operator forking may advance
// that mutable active-thread pointer after admission; all compared fields are
// immutable launch evidence. Most importantly the checkpoint is not recomputed
// here: once queue admission may have happened, user or model edits can already
// exist, and replacing the original pre-run checkpoint would make ordinary undo
// preserve work it is supposed to remove.
func validateProvisionedLaunchRecord(w workspace.Workspace, launch taskLaunchSettings, spec t3.ServiceProvisionSpec) error {
	if w.Model != launch.Model || w.ApprovalMode != launch.ApprovalMode ||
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
				// Do not wait indefinitely for local work to notice cancellation:
				// the renewal ownership conflict is already the terminal truth for
				// this claimant. Every later admission step still uses opCtx, so a
				// genuinely stuck operation cannot use this return as permission to
				// publish new work after losing the SQL claim.
				return "", "", fmt.Errorf("renew provision claim: %w", renewErr)
			}
		case <-opCtx.Done():
			// The result channel gets priority when cancellation and completion
			// race; a successful durable admission must not be re-labelled as a
			// timeout merely because the select observed the deadline first.
			select {
			case result := <-done:
				return result.runID, result.warning, result.err
			default:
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
