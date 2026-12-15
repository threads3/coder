package t3

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testProvisionSpec() ServiceProvisionSpec {
	return ServiceProvisionSpec{
		Version:      1,
		SourceKind:   ServiceProvisionSourcePath,
		Source:       "/srv/repos/example",
		Prompt:       "implement the reviewed fix",
		Model:        "deepseek-chat",
		ApprovalMode: "ask",
	}
}

// TestServiceProvisionStoreLifecycle pins the one-shot distributed intake
// machine. Unlike migration, there is no resume-from-the-middle operator edge:
// pending rows can be cancelled, claimed rows finish or fail, and only failed
// rows can be retried explicitly.
func TestServiceProvisionStoreLifecycle(t *testing.T) {
	dir := serviceTestRoot(t)
	store, err := OpenServiceStore(filepath.Join(dir, "service", "coder.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := t.Context()

	p, err := store.StartServiceProvision(ctx, "task-provision", "coder-exec-target", testProvisionSpec())
	if err != nil || p.State != ServiceProvisionPending || p.Revision != 1 {
		t.Fatalf("start provision = %+v, %v", p, err)
	}
	pending, err := store.ListPendingServiceProvisionsForPlacement(ctx, "coder-exec-target", 8)
	if err != nil || len(pending) != 1 || pending[0].Task != "task-provision" {
		t.Fatalf("target pending = %+v, %v", pending, err)
	}
	other, err := store.ListPendingServiceProvisionsForPlacement(ctx, "coder-exec-other", 8)
	if err != nil || len(other) != 0 {
		t.Fatalf("other pending = %+v, %v", other, err)
	}
	claimed, ok, err := store.ClaimServiceProvision(ctx, "task-provision", "worker-target", p.Revision)
	if err != nil || !ok || claimed.State != ServiceProvisionProvisioning || claimed.WorkerID != "worker-target" {
		t.Fatalf("claim provision = %+v %v %v", claimed, ok, err)
	}
	if _, ok, err := store.ClaimServiceProvision(ctx, "task-provision", "worker-other", p.Revision); err != nil || ok {
		t.Fatalf("second claim = %v %v", ok, err)
	}
	if err := store.RenewServiceProvisionClaim(ctx, "task-provision", "worker-target"); err != nil {
		t.Fatalf("renew claim: %v", err)
	}
	if _, err := store.CompleteServiceProvision(ctx, "task-provision", "worker-target", "", "", claimed.Revision); err == nil || !strings.Contains(err.Error(), "requires a run ID") {
		t.Fatalf("ordinary provision completion without run error = %v", err)
	}
	completed, err := store.CompleteServiceProvision(ctx, "task-provision", "worker-target", "run-provision", "", claimed.Revision)
	if err != nil || completed.State != ServiceProvisionCompleted || completed.RunID != "run-provision" {
		t.Fatalf("complete provision = %+v, %v", completed, err)
	}
	if _, err := store.RetryServiceProvision(ctx, "task-provision"); !errors.Is(err, ErrServiceProvisionConflict) {
		t.Fatalf("retry completed error = %v", err)
	}
}

// TestServiceProvisionCancelRetryAndStaleRequeue covers the recovery edges a
// control plane can safely offer. Claimed work is not cancellable because the
// worker may already be mutating provision-owned files or publishing the first
// durable input; an abandoned claim is requeued instead so the stable input key
// can deduplicate the exact logical prompt.
func TestServiceProvisionCancelRetryAndStaleRequeue(t *testing.T) {
	dir := serviceTestRoot(t)
	store, err := OpenServiceStore(filepath.Join(dir, "service", "coder.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := t.Context()

	if _, err := store.StartServiceProvision(ctx, "task-cancel", "coder-exec-target", testProvisionSpec()); err != nil {
		t.Fatal(err)
	}
	cancelled, err := store.CancelPendingServiceProvision(ctx, "task-cancel")
	if err != nil || cancelled.State != ServiceProvisionCancelled {
		t.Fatalf("cancel pending = %+v, %v", cancelled, err)
	}

	started, err := store.StartServiceProvision(ctx, "task-retry", "coder-exec-target", testProvisionSpec())
	if err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := store.ClaimServiceProvision(ctx, "task-retry", "worker-target", started.Revision)
	if err != nil || !ok {
		t.Fatalf("claim retry row = %v %v", ok, err)
	}
	if _, err := store.CancelPendingServiceProvision(ctx, "task-retry"); !errors.Is(err, ErrServiceProvisionConflict) {
		t.Fatalf("cancel claimed error = %v", err)
	}
	failed, err := store.FailServiceProvision(ctx, "task-retry", "worker-target", claimed.Revision, errors.New("clone failed"))
	if err != nil || failed.State != ServiceProvisionFailed || failed.Error == "" {
		t.Fatalf("fail provision = %+v, %v", failed, err)
	}
	retried, err := store.RetryServiceProvision(ctx, "task-retry")
	if err != nil || retried.State != ServiceProvisionPending || retried.WorkerID != "" || retried.Error != "" {
		t.Fatalf("retry provision = %+v, %v", retried, err)
	}

	reclaimed, ok, err := store.ClaimServiceProvision(ctx, "task-retry", "worker-stale", retried.Revision)
	if err != nil || !ok {
		t.Fatalf("reclaim retry row = %v %v", ok, err)
	}
	if err := store.RequeueStaleServiceProvisionClaims(ctx, time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	requeued, err := store.ServiceProvision(ctx, "task-retry")
	if err != nil || requeued.State != ServiceProvisionPending || requeued.Revision <= reclaimed.Revision {
		t.Fatalf("requeued provision = %+v, %v", requeued, err)
	}
	// A stale requeue returns the row to the same pending spelling as fresh
	// intake, but it is not cancellation-safe: the earlier claimant may already
	// have mutated provision-owned files or reached queue admission before its
	// process stopped renewing. The row must therefore remember that it was
	// claimed at least once instead of using state alone as cancellation proof.
	if _, err := store.CancelPendingServiceProvision(ctx, "task-retry"); !errors.Is(err, ErrServiceProvisionConflict) {
		t.Fatalf("cancel stale-requeued claimed provision error = %v", err)
	}
}

// TestServiceProvisionBlocksPlacementDecommission pins the lifecycle ordering
// between preallocated intake and permanent execution-domain retirement. Before
// first queue admission there is deliberately no assignment row, so assignment
// drain alone cannot see this future work; the provisioning row itself is the
// durable evidence that must keep decommission fail-closed.
func TestServiceProvisionBlocksPlacementDecommission(t *testing.T) {
	dir := serviceTestRoot(t)
	store, err := OpenServiceStore(filepath.Join(dir, "service", "coder.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	service, err := NewService(ServiceConfig{Store: store, DisableWorkers: true, Token: "test-token"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	ctx := t.Context()
	if _, err := service.StartRemoteServiceProvision(ctx, "task-provision-retire", "coder-exec-retire", testProvisionSpec()); err != nil {
		t.Fatal(err)
	}
	if err := service.DecommissionServicePlacement(ctx, "coder-exec-retire"); !errors.Is(err, ErrServiceWorkerAssignmentConflict) {
		t.Fatalf("decommission with pending provision error = %v", err)
	}
	if _, err := service.CancelPendingServiceProvision(ctx, "task-provision-retire"); err != nil {
		t.Fatal(err)
	}
	if err := service.DecommissionServicePlacement(ctx, "coder-exec-retire"); err != nil {
		t.Fatalf("decommission after cancellation: %v", err)
	}
}

// TestServiceProvisionPromptBoundMatchesIssueIntake reproduces the oversized
// real intake case: GitHub issue bodies plus the product's instructions can be
// much larger than a small hand-written prompt. The provisioning row must keep
// a deterministic bound for SQL/memory safety, but that bound has to match the
// supported issue-intake product surface instead of rejecting ordinary long
// issues before the prompt ever reaches durable queue input.
func TestServiceProvisionPromptBoundMatchesIssueIntake(t *testing.T) {
	spec := testProvisionSpec()
	// Non-ASCII text is intentional: the limit is byte-based durable storage,
	// not a character count that would look larger in an ASCII-only test.
	spec.Prompt = strings.Repeat("边界", 40_000)
	if err := validateServiceProvisionSpec(spec); err != nil {
		t.Fatalf("realistic long issue prompt rejected: %v", err)
	}
}

// TestServiceProvisionRetryRejectedAfterDecommission reproduces the terminal-
// history loophole in placement retirement. Failed provisioning rows are audit
// history and intentionally do not block decommission forever, but retrying
// one is a new admission decision. Without rechecking the durable placement
// tombstone inside that admission edge, the operator can resurrect intake onto
// a placement that no worker is allowed to serve.
func TestServiceProvisionRetryRejectedAfterDecommission(t *testing.T) {
	dir := serviceTestRoot(t)
	store, err := OpenServiceStore(filepath.Join(dir, "service", "coder.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	service, err := NewService(ServiceConfig{Store: store, DisableWorkers: true, Token: "test-token"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	ctx := t.Context()
	started, err := service.StartRemoteServiceProvision(ctx, "task-retired-retry", "coder-exec-retire", testProvisionSpec())
	if err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := store.ClaimServiceProvision(ctx, "task-retired-retry", "worker-retired", started.Revision)
	if err != nil || !ok {
		t.Fatalf("claim retired retry row = %v %v", ok, err)
	}
	if _, err := store.FailServiceProvision(ctx, "task-retired-retry", "worker-retired", claimed.Revision, errors.New("clone failed")); err != nil {
		t.Fatal(err)
	}
	if err := service.DecommissionServicePlacement(ctx, "coder-exec-retire"); err != nil {
		t.Fatalf("decommission with terminal failed intake history: %v", err)
	}
	if _, err := service.RetryServiceProvision(ctx, "task-retired-retry"); !errors.Is(err, ErrServiceWorkerAssignmentConflict) {
		t.Fatalf("retry after placement decommission error = %v", err)
	}
}

// TestRemoteBranchProvisionRetryCanRetargetAfterMove pins the difference
// between ordinary random intake and deterministic branch identity: a failed
// branch row may be retargeted only through the explicit POST retry edge after
// migration, while an in-flight row must remain pinned to the worker that may
// already be mutating it.
func TestRemoteBranchProvisionRetryCanRetargetAfterMove(t *testing.T) {
	dir := serviceTestRoot(t)
	store, err := OpenServiceStore(filepath.Join(dir, "service", "coder.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	service, err := NewService(ServiceConfig{Store: store, DisableWorkers: true, Token: "test-token"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	ctx := t.Context()
	spec := ServiceProvisionSpec{
		Version:             1,
		SourceKind:          ServiceProvisionSourceBranch,
		Source:              "task-source",
		BranchBoundaryEntry: "0123456789abcdef",
		BranchCheckpoint:    "0123456789abcdef01234567",
		BranchSourceThread:  ServiceThreadID("task-source"),
	}
	assignments, err := service.workerAssignments()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := assignments.EnsureWorkerAssignment(ctx, "task-source", "coder-exec-old"); err != nil {
		t.Fatal(err)
	}
	if _, err := assignments.MigrateWorkerAssignment(ctx, "task-source", "coder-exec-old", "coder-exec-new"); err != nil {
		t.Fatal(err)
	}
	started, created, err := service.StartRemoteBranchProvision(ctx, "task-branch", "coder-exec-old", spec)
	if err != nil || !created || started.State != ServiceProvisionPending {
		t.Fatalf("start branch provision = %+v %v %v", started, created, err)
	}
	claimed, ok, err := store.ClaimServiceProvision(ctx, "task-branch", "worker-old", started.Revision)
	if err != nil || !ok {
		t.Fatalf("claim branch provision = %v %v", ok, err)
	}
	if _, err := store.FailServiceProvision(ctx, "task-branch", "worker-old", claimed.Revision, errors.New("source moved before execution")); err != nil {
		t.Fatal(err)
	}
	existing, created, err := service.StartRemoteBranchProvision(ctx, "task-branch", "coder-exec-new", spec)
	if err != nil || created || existing.State != ServiceProvisionFailed || existing.TargetPlacement != "coder-exec-old" {
		t.Fatalf("failed branch idempotency lookup = %+v %v %v", existing, created, err)
	}
	retried, err := service.RetryServiceProvisionForControl(ctx, "task-branch")
	if err != nil || retried.State != ServiceProvisionPending || retried.TargetPlacement != "coder-exec-new" {
		t.Fatalf("retargeted branch retry = %+v, %v", retried, err)
	}
	if pending, err := store.ListPendingServiceProvisionsForPlacement(ctx, "coder-exec-new", 8); err != nil || len(pending) != 1 {
		t.Fatalf("new target pending = %+v, %v", pending, err)
	}
}

// TestRemoteBranchProvisionCompletedReplaySurvivesSourceMove pins terminal
// idempotency: once the deterministic branch exists, replaying the same key is
// a read of that logical mutation, not a request to materialize it again on the
// source's new placement.
func TestRemoteBranchProvisionCompletedReplaySurvivesSourceMove(t *testing.T) {
	dir := serviceTestRoot(t)
	store, err := OpenServiceStore(filepath.Join(dir, "service", "coder.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	service, err := NewService(ServiceConfig{Store: store, DisableWorkers: true, Token: "test-token"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	ctx := t.Context()
	spec := ServiceProvisionSpec{
		Version:             1,
		SourceKind:          ServiceProvisionSourceBranch,
		Source:              "task-source-complete",
		BranchBoundaryEntry: "0123456789abcdef",
		BranchCheckpoint:    "0123456789abcdef01234567",
		BranchSourceThread:  ServiceThreadID("task-source-complete"),
	}
	started, created, err := service.StartRemoteBranchProvision(ctx, "task-branch-complete", "coder-exec-old", spec)
	if err != nil || !created {
		t.Fatalf("start completed branch fixture = %+v %v %v", started, created, err)
	}
	claimed, ok, err := store.ClaimServiceProvision(ctx, "task-branch-complete", "worker-old", started.Revision)
	if err != nil || !ok {
		t.Fatalf("claim completed branch fixture = %v %v", ok, err)
	}
	if _, err := store.CompleteServiceProvision(ctx, "task-branch-complete", "worker-old", "", "", claimed.Revision); err != nil {
		t.Fatal(err)
	}
	existing, created, err := service.StartRemoteBranchProvision(ctx, "task-branch-complete", "coder-exec-new", spec)
	if err != nil || created || existing.State != ServiceProvisionCompleted || existing.TargetPlacement != "coder-exec-old" {
		t.Fatalf("completed branch replay after source move = %+v created=%v err=%v", existing, created, err)
	}

	pendingSpec := spec
	pendingSpec.Source = "task-source-pending"
	pendingSpec.BranchSourceThread = ServiceThreadID("task-source-pending")
	if _, created, err := service.StartRemoteBranchProvision(ctx, "task-branch-pending", "coder-exec-old", pendingSpec); err != nil || !created {
		t.Fatalf("start pending branch fixture created=%v err=%v", created, err)
	}
	pending, created, err := service.StartRemoteBranchProvision(ctx, "task-branch-pending", "coder-exec-new", pendingSpec)
	if err != nil || created || pending.State != ServiceProvisionPending || pending.TargetPlacement != "coder-exec-old" {
		t.Fatalf("pending branch replay after source move = %+v created=%v err=%v", pending, created, err)
	}

	cancelledSpec := spec
	cancelledSpec.Source = "task-source-cancelled"
	cancelledSpec.BranchSourceThread = ServiceThreadID("task-source-cancelled")
	if _, created, err := service.StartRemoteBranchProvision(ctx, "task-branch-cancelled", "coder-exec-old", cancelledSpec); err != nil || !created {
		t.Fatalf("start cancelled branch fixture created=%v err=%v", created, err)
	}
	if _, err := service.CancelPendingServiceProvision(ctx, "task-branch-cancelled"); err != nil {
		t.Fatal(err)
	}
	cancelled, created, err := service.StartRemoteBranchProvision(ctx, "task-branch-cancelled", "coder-exec-new", cancelledSpec)
	if err != nil || created || cancelled.State != ServiceProvisionCancelled || cancelled.TargetPlacement != "coder-exec-old" {
		t.Fatalf("cancelled branch replay after source move = %+v created=%v err=%v", cancelled, created, err)
	}
}
