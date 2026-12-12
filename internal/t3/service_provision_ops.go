package t3

import (
	"context"
	"fmt"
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
