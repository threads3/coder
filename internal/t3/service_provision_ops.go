package t3

import (
	"context"
	"errors"
	"fmt"
	"reflect"
)

// StartRemoteServiceProvision is the control-plane admission boundary for
// distributed intake. It validates only durable routing preconditions; the
// target worker revalidates source/clone syntax at execution time because path
// meaning is machine-local and a control plane must not pretend that its own
// filesystem view proves target constructibility.
func (s *Service) StartRemoteServiceProvision(ctx context.Context, task, target string, spec ServiceProvisionSpec) (ServiceProvision, error) {
	if err := s.CheckStoreConfigCurrent(); err != nil {
		return ServiceProvision{}, err
	}
	retired, err := s.store.ServicePlacementDecommissioned(ctx, target)
	if err != nil {
		return ServiceProvision{}, fmt.Errorf("inspect target placement decommission before provision admission: %w", err)
	}
	if retired {
		return ServiceProvision{}, fmt.Errorf("%w: target placement is decommissioned", ErrServiceWorkerAssignmentConflict)
	}
	return s.store.StartServiceProvision(ctx, task, target, spec)
}

// StartRemoteBranchProvision is the idempotent control-plane edge for one
// deterministic branch identity. Ordinary intake deliberately treats a duplicate
// task ID as unrelated evidence because its ID is random; branch IDs are instead
// derived from the source/boundary/idempotency key, so an exact spec+target match
// is the same logical mutation after an uncertain network result and must be
// returned rather than rejected.
func (s *Service) StartRemoteBranchProvision(ctx context.Context, task, target string, spec ServiceProvisionSpec) (ServiceProvision, bool, error) {
	if spec.SourceKind != ServiceProvisionSourceBranch {
		return ServiceProvision{}, false, errors.New("StartRemoteBranchProvision requires a branch source spec")
	}
	provision, err := s.StartRemoteServiceProvision(ctx, task, target, spec)
	if err == nil {
		return provision, true, nil
	}
	existing, readErr := s.store.ServiceProvision(ctx, task)
	if readErr == nil && reflect.DeepEqual(existing.Spec, spec) &&
		(existing.TargetPlacement == target || existing.State == ServiceProvisionFailed || existing.State == ServiceProvisionCompleted) {
		// Completed branch rows are terminal idempotency evidence: replaying the
		// same key after migration must report that exact branch rather than
		// confusing its original materialization placement with a request to
		// create it again. Failed rows are also returned across placements because
		// the explicit POST retry is the only safe point that may retarget that
		// preallocated identity. Pending or in-flight rows must never silently
		// move because their worker may already be materializing the original target.
		return existing, false, nil
	}
	return ServiceProvision{}, false, err
}

func (s *Service) ServiceProvision(ctx context.Context, task string) (ServiceProvision, error) {
	return s.store.ServiceProvision(ctx, task)
}

func (s *Service) ListServiceProvisions(ctx context.Context) ([]ServiceProvision, error) {
	return s.store.ListServiceProvisions(ctx)
}

func (s *Service) RetryServiceProvision(ctx context.Context, task string) (ServiceProvision, error) {
	if err := s.CheckStoreConfigCurrent(); err != nil {
		return ServiceProvision{}, err
	}
	return s.store.RetryServiceProvision(ctx, task)
}

// RetryServiceProvisionForControl is the explicit operator retry used by the
// control-plane API. Ordinary intake keeps its original target because the
// source bytes are immutable input. A branch, by contrast, must be materialized
// beside its source checkout; after migration the old target may be offline or
// decommissioned even though the source is healthy elsewhere. The retry edge is
// therefore the one place that may re-read the source's current assignment and
// atomically move the still-failed branch row to that placement.
func (s *Service) RetryServiceProvisionForControl(ctx context.Context, task string) (ServiceProvision, error) {
	if err := s.CheckStoreConfigCurrent(); err != nil {
		return ServiceProvision{}, err
	}
	provision, err := s.store.ServiceProvision(ctx, task)
	if err != nil {
		return ServiceProvision{}, err
	}
	if provision.Spec.SourceKind != ServiceProvisionSourceBranch {
		return s.store.RetryServiceProvision(ctx, task)
	}
	assignment, err := s.WorkerAssignment(ctx, provision.Spec.Source)
	if err != nil {
		if errors.Is(err, ErrServiceWorkerAssignmentNotFound) {
			return provision, fmt.Errorf("%w: branch source has no active owning placement", ErrServiceWorkerAssignmentConflict)
		}
		return provision, fmt.Errorf("read branch source assignment before provision retry: %w", err)
	}
	if assignment.State != ServiceWorkerAssignmentActive || assignment.Placement == "" {
		return provision, fmt.Errorf("%w: branch source has no active owning placement", ErrServiceWorkerAssignmentConflict)
	}
	return s.store.RetryServiceProvisionToTarget(ctx, task, assignment.Placement)
}

// RetryServiceProvisionToTarget is restricted to control-plane operations whose
// task identity preexists independently of placement, currently branch rows.
// Ordinary intake still uses RetryServiceProvision so a source-path task cannot
// silently move execution domains after its original admission.
func (s *Service) RetryServiceProvisionToTarget(ctx context.Context, task, target string) (ServiceProvision, error) {
	if err := s.CheckStoreConfigCurrent(); err != nil {
		return ServiceProvision{}, err
	}
	provision, err := s.store.ServiceProvision(ctx, task)
	if err != nil {
		return ServiceProvision{}, err
	}
	if provision.Spec.SourceKind != ServiceProvisionSourceBranch {
		return ServiceProvision{}, errors.New("only branch service provisions can be retargeted across placements")
	}
	return s.store.RetryServiceProvisionToTarget(ctx, task, target)
}

func (s *Service) CancelPendingServiceProvision(ctx context.Context, task string) (ServiceProvision, error) {
	if err := s.CheckStoreConfigCurrent(); err != nil {
		return ServiceProvision{}, err
	}
	return s.store.CancelPendingServiceProvision(ctx, task)
}

// ClaimableServiceProvisions first requeues abandoned claims and then returns
// pending rows for this exact execution domain. Stale requeue is intentionally
// part of every scan rather than a separate controller so a single-worker fleet
// recovers after process restart without an additional daemon.
func (s *Service) ClaimableServiceProvisions(ctx context.Context) ([]ServiceProvision, error) {
	// The cutoff is derived from the shared database clock rather than the
	// worker's local clock. Remote intake is specifically a multi-machine
	// control protocol; otherwise clock skew could either requeue a healthy
	// claim or keep an abandoned claim invisible for the full skew interval.
	dbNow, err := s.store.serviceProvisionDatabaseTime(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.store.RequeueStaleServiceProvisionClaims(ctx, ServiceProvisionStaleBefore(dbNow)); err != nil {
		return nil, err
	}
	return s.store.ListPendingServiceProvisionsForPlacement(ctx, s.store.placementKey, 8)
}

func (s *Service) ClaimServiceProvision(ctx context.Context, task string, expectedRevision int64) (ServiceProvision, bool, error) {
	return s.store.ClaimServiceProvision(ctx, task, s.workerID, expectedRevision)
}

func (s *Service) RenewServiceProvisionClaim(ctx context.Context, task string) error {
	return s.store.RenewServiceProvisionClaim(ctx, task, s.workerID)
}

func (s *Service) CompleteServiceProvision(ctx context.Context, task, runID, warning string, expectedRevision int64) (ServiceProvision, error) {
	return s.store.CompleteServiceProvision(ctx, task, s.workerID, runID, warning, expectedRevision)
}

func (s *Service) FailServiceProvision(ctx context.Context, task string, expectedRevision int64, cause error) (ServiceProvision, error) {
	return s.store.FailServiceProvision(ctx, task, s.workerID, expectedRevision, cause)
}

// ServiceProvisionInputKey is the stable idempotency key for the first durable
// input admitted by provisioning. It is deliberately not a secret and not a
// random token: every recovery attempt for the same preallocated task must
// converge on the same logical input rather than merely produce unique rows.
func ServiceProvisionInputKey(task string) (string, error) {
	if err := validateServiceMigrationKey("task", task); err != nil {
		return "", err
	}
	return "coder-provision/" + task, nil
}
