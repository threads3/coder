package t3

import (
	"context"
	"fmt"
)

// Service issue-watch methods are control-plane automation lifecycle
// operations. They mutate durable operator intent, so they use the same store
// rotation fence as intake admission; read-only listing remains available for
// diagnostics while already admitted work drains.
func (s *Service) CreateServiceIssueWatch(ctx context.Context, w ServiceIssueWatch) (ServiceIssueWatch, error) {
	if err := s.CheckStoreConfigCurrent(); err != nil {
		return ServiceIssueWatch{}, err
	}
	return s.store.CreateServiceIssueWatch(ctx, w)
}

func (s *Service) ListServiceIssueWatches(ctx context.Context) ([]ServiceIssueWatch, error) {
	return s.store.ListServiceIssueWatches(ctx)
}

func (s *Service) ListServiceIssueIntakes(ctx context.Context, limit int) ([]ServiceIssueIntake, error) {
	return s.store.ListServiceIssueIntakes(ctx, limit)
}

func (s *Service) PauseServiceIssueWatch(ctx context.Context, id string) (ServiceIssueWatch, error) {
	if err := s.CheckStoreConfigCurrent(); err != nil {
		return ServiceIssueWatch{}, err
	}
	return s.store.SetServiceIssueWatchState(ctx, id, ServiceIssueWatchPaused)
}

func (s *Service) ResumeServiceIssueWatch(ctx context.Context, id string) (ServiceIssueWatch, error) {
	if err := s.CheckStoreConfigCurrent(); err != nil {
		return ServiceIssueWatch{}, err
	}
	return s.store.SetServiceIssueWatchState(ctx, id, ServiceIssueWatchEnabled)
}

func (s *Service) DeleteServiceIssueWatch(ctx context.Context, id string) error {
	if err := s.CheckStoreConfigCurrent(); err != nil {
		return err
	}
	return s.store.DeleteServiceIssueWatch(ctx, id)
}

func (s *Service) RecordServiceIssueWatchPoll(ctx context.Context, id string, pollErr error) error {
	if err := s.CheckStoreConfigCurrent(); err != nil {
		return err
	}
	return s.store.RecordServiceIssueWatchPoll(ctx, id, pollErr)
}

// StartRemoteServiceProvisionForIssue is the atomic admission edge used by the
// GitHub poller. It keeps the normal decommission preflight for clear errors,
// while StartForIssue repeats that check inside the shared lifecycle critical
// section where the dedupe row and provisioning row commit together.
func (s *Service) StartRemoteServiceProvisionForIssue(ctx context.Context, task, target string, spec ServiceProvisionSpec, intake ServiceIssueIntake) (ServiceProvision, bool, error) {
	if err := s.CheckStoreConfigCurrent(); err != nil {
		return ServiceProvision{}, false, err
	}
	retired, err := s.store.ServicePlacementDecommissioned(ctx, target)
	if err != nil {
		return ServiceProvision{}, false, fmt.Errorf("inspect target placement decommission before issue provision admission: %w", err)
	}
	if retired {
		return ServiceProvision{}, false, fmt.Errorf("%w: target placement is decommissioned", ErrServiceWorkerAssignmentConflict)
	}
	return s.store.StartServiceProvisionForIssue(ctx, task, target, spec, intake)
}

func (s *Service) ServiceIssueIntakeExists(ctx context.Context, owner, repo string, number int) (bool, error) {
	return s.store.ServiceIssueIntakeExists(ctx, owner, repo, number)
}
