package t3

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/threads3/threads3/log"
	"github.com/threads3/threads3/x/serve"
)

// ErrServiceMigrationSourceNotAdvertised means neither local construction nor
// worker discovery can identify the execution domain that owns the checkout.
// Migration transport never guesses a source from the task name alone because
// copying the wrong inventory would be worse than leaving routing frozen.
var ErrServiceMigrationSourceNotAdvertised = errors.New("source execution domain has not advertised this workspace")

func (s *Service) BeginServiceWorkerAssignmentMigration(ctx context.Context, agent, source string) (ServiceWorkerAssignment, error) {
	queue, err := s.workerAssignments()
	if err != nil {
		return ServiceWorkerAssignment{}, err
	}
	assignment, err := queue.BeginWorkerAssignmentMigration(ctx, agent, source)
	return finishServiceAssignmentMutation(s, agent, convertServiceWorkerAssignment(assignment), err)
}

func (s *Service) CompleteServiceWorkerAssignmentMigration(ctx context.Context, agent, source, target string) (ServiceWorkerAssignment, error) {
	queue, err := s.workerAssignments()
	if err != nil {
		return ServiceWorkerAssignment{}, err
	}
	assignment, err := queue.CompleteWorkerAssignmentMigration(ctx, agent, source, target)
	return finishServiceAssignmentMutation(s, agent, convertServiceWorkerAssignment(assignment), err)
}

func (s *Service) AbortServiceWorkerAssignmentMigration(ctx context.Context, agent, source string) (ServiceWorkerAssignment, error) {
	queue, err := s.workerAssignments()
	if err != nil {
		return ServiceWorkerAssignment{}, err
	}
	assignment, err := queue.AbortWorkerAssignmentMigration(ctx, agent, source)
	return finishServiceAssignmentMutation(s, agent, convertServiceWorkerAssignment(assignment), err)
}

// ServiceMigrationArtifactName is the deterministic transport name for one
// migration revision. Keeping the naming rule beside the coordination row lets
// completion/cancellation clean even a package whose publisher crashed after
// upload but before export completion metadata committed.
func ServiceMigrationArtifactName(migration ServiceMigration) string {
	return fmt.Sprintf("%sr%d.pkg", serviceMigrationArtifactPrefix(migration.Task), migration.Revision)
}

// serviceMigrationArtifactPrefix is collision-resistant and fixed-length even
// for a maximum-size task ID. Embedding the raw task ID could exceed the
// artifact transport's 191-byte name bound, which would make migration fail
// only for the longest otherwise valid task identities.
func serviceMigrationArtifactPrefix(task string) string {
	digest := sha256.Sum256([]byte(task))
	return fmt.Sprintf("migration-%x-", digest[:8])
}

// ServiceCanonicalThreadWorkdir exposes the immutable workspace binding stored
// in the root durable thread, if execution history exists. Migration workers
// must recheck this binding immediately before export/import: scan evidence at
// migration start is necessary but not sufficient because workspace records are
// operator-editable files while thread header metadata is immutable.
func (s *Service) ServiceCanonicalThreadWorkdir(ctx context.Context, agent string) (string, bool, error) {
	threadInfo, err := s.store.Threads.Stat(ctx, ServiceThreadID(agent))
	if errors.Is(err, log.ErrNotFound) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("inspect canonical thread workspace binding: %w", err)
	}
	return threadInfo.Header.Meta["workdir"], true, nil
}

// migrationSourcePlacement identifies the execution domain that currently owns
// routing/constructibility evidence. A durable assignment is authoritative when
// present. Before first use there may be no assignment row, so fall back to
// exact scan evidence: a locally constructible workspace means this service's
// execution domain, otherwise the unique remote candidate supplies its domain.
func (s *Service) migrationSourcePlacement(ctx context.Context, agent string) (string, error) {
	assignment, err := s.WorkerAssignment(ctx, agent)
	if err == nil && assignment.Placement != "" {
		return assignment.Placement, nil
	}
	if err != nil && !errors.Is(err, ErrServiceWorkerAssignmentNotFound) {
		return "", err
	}
	s.bindingsMu.RLock()
	_, locallyConstructible := s.bindings[agent]
	s.bindingsMu.RUnlock()
	// A zero-worker control plane scans inventory for console visibility and
	// migration coordination, but it is deliberately not an execution domain
	// that may export a checkout. Do not let that read-only constructibility
	// evidence outrank the real worker advertisement when inferring first-use
	// migration provenance.
	if locallyConstructible && !s.controlPlaneOnly {
		return s.store.placementKey, nil
	}
	discovery, discoveryErr := s.DiscoverRemoteWorkspaces(ctx)
	if discoveryErr != nil {
		return "", discoveryErr
	}
	for _, workspace := range discovery.Workspaces {
		if workspace.Name == agent && workspace.Placement != "" {
			return workspace.Placement, nil
		}
	}
	return "", fmt.Errorf("%w: %s", ErrServiceMigrationSourceNotAdvertised, agent)
}

// StartServiceCheckoutMigration starts the product-owned transport workflow.
// The framework assignment hold freezes new input before drain is evaluated;
// already admitted work is then allowed to finish at the source. Export is a
// separate state so workers cannot race ahead while those rows drain.
func (s *Service) StartServiceCheckoutMigration(ctx context.Context, agent, target, explicitSource string) (ServiceMigration, error) {
	s.migrationLifecycleMu.Lock()
	defer s.migrationLifecycleMu.Unlock()
	if err := validateServiceWorkerAssignmentPlacement(target); err != nil {
		return ServiceMigration{}, err
	}
	source := explicitSource
	if source != "" {
		if err := validateServiceWorkerAssignmentPlacement(source); err != nil {
			return ServiceMigration{}, err
		}
	} else {
		var err error
		source, err = s.migrationSourcePlacement(ctx, agent)
		if err != nil {
			return ServiceMigration{}, err
		}
	}
	if source == target {
		return ServiceMigration{}, fmt.Errorf("%w: migration target is already the source placement", ErrServiceMigrationConflict)
	}
	if assignment, err := s.WorkerAssignment(ctx, agent); err == nil {
		if assignment.State == ServiceWorkerAssignmentRevoked {
			return ServiceMigration{}, fmt.Errorf("%w: explicit reinstatement is required before migration", ErrServiceWorkerAssignmentRevoked)
		}
		if assignment.Placement != source {
			return ServiceMigration{}, fmt.Errorf("%w: explicit source does not match the durable assignment", ErrServiceWorkerAssignmentConflict)
		}
	} else if !errors.Is(err, ErrServiceWorkerAssignmentNotFound) {
		return ServiceMigration{}, err
	}
	if err := s.requireAdvertisedAssignmentTarget(ctx, agent, source, true); err != nil {
		// Export is not an abstract routing label: exactly one source execution
		// domain must have fresh same-task checkout evidence before it can freeze,
		// drain and serialize the worktree. A mistyped explicit source otherwise
		// strands a durable migration row with no worker capable of claiming it.
		return ServiceMigration{}, fmt.Errorf("%w: source evidence invalid: %v", ErrServiceMigrationSourceNotAdvertised, err)
	}
	if err := s.requireAdvertisedAssignmentTarget(ctx, agent, target, true); err != nil {
		return ServiceMigration{}, err
	}
	if existing, err := s.store.ServiceMigration(ctx, agent); err == nil && existing.State == ServiceMigrationFailed {
		// A failed row may carry the only durable pointer to a target safety
		// checkpoint recorded before partial mutation. Restarting it as a brand
		// new migration would erase that provenance; the operator must choose
		// the explicit retry/cancel recovery edge instead of casually reusing
		// the migrate button as a reset button.
		return existing, fmt.Errorf("%w: failed migration requires explicit retry or cancellation", ErrServiceMigrationConflict)
	} else if err != nil && !errors.Is(err, ErrServiceMigrationNotFound) {
		return ServiceMigration{}, err
	}
	migration, err := s.store.StartServiceMigration(ctx, agent, source, target)
	if err != nil {
		return ServiceMigration{}, err
	}
	if err := s.advanceServiceMigrationHold(ctx, migration.Task); err != nil {
		// The row is durable and the reconciliation loop will retry transient
		// backend/scan failures. Return the workflow conflict/error honestly rather
		// than pretending that the endpoint successfully activated export.
		current, readErr := s.store.ServiceMigration(ctx, migration.Task)
		if readErr == nil {
			migration = current
		}
		return migration, err
	}
	return s.store.ServiceMigration(ctx, migration.Task)
}

// advanceServiceMigrationHold performs the control-plane half of the hold
// state. It is safe to call repeatedly after a crash: first-use assignment
// creation, BeginWorkerAssignmentMigration and migration-row activation are all
// exact compare-and-swap or idempotent operations.
func (s *Service) advanceServiceMigrationHold(ctx context.Context, agent string) error {
	migration, err := s.store.ServiceMigration(ctx, agent)
	if err != nil {
		return err
	}
	if migration.State != ServiceMigrationHold {
		return nil
	}
	queue, err := s.workerAssignments()
	if err != nil {
		return err
	}
	assignment, err := queue.WorkerAssignment(ctx, agent)
	switch {
	case errors.Is(err, serve.ErrWorkerAssignmentNotFound):
		if _, err = queue.EnsureWorkerAssignment(ctx, agent, migration.SourcePlacement); err != nil && !errors.Is(err, serve.ErrWorkerAssignmentMigrating) {
			return fmt.Errorf("create migration source assignment: %w", err)
		}
	case err != nil:
		return err
	}
	assignment, err = queue.WorkerAssignment(ctx, agent)
	if err != nil {
		return err
	}
	if assignment.State == serve.SQLWorkerAssignmentRevoked {
		return fmt.Errorf("%w: explicit reinstatement is required before migration", ErrServiceWorkerAssignmentRevoked)
	}
	if assignment.Placement != migration.SourcePlacement {
		return fmt.Errorf("%w: durable assignment no longer matches migration source", ErrServiceWorkerAssignmentConflict)
	}
	if assignment.State == serve.SQLWorkerAssignmentActive {
		if _, err := queue.BeginWorkerAssignmentMigration(ctx, agent, migration.SourcePlacement); err != nil && !errors.Is(err, serve.ErrWorkerAssignmentMigrating) {
			return fmt.Errorf("freeze migration source admission: %w", err)
		}
	}
	// A restarted migration reuses the same task-scoped artifact prefix. Clean
	// abandoned packages while the row is still in hold—before any exporter for
	// the new revision can legitimately publish—so a late publication/crash from
	// the prior terminal workflow cannot survive by hiding behind the restart.
	if err := s.removeServiceMigrationPackageArtifacts(ctx, migration); err != nil {
		return fmt.Errorf("remove stale migration package artifacts: %w", err)
	}
	// Existing rows are drain, not a failure. Because Begin is committed before
	// this read and assignment-aware admission locks the routing row, any row
	// visible here was admitted before the freeze and may finish at the source;
	// no new row can appear behind the scan. outcome_unknown also blocks export
	// because its side effect may still need an operator verdict before the
	// workspace is serialized as final migration input.
	runs, err := s.RunsForAgent(ctx, agent)
	if err != nil {
		return fmt.Errorf("inspect migration drain: %w", err)
	}
	for _, run := range runs {
		switch run.Status {
		case "done", "paused", "failed", "cancelled":
		default:
			return nil
		}
	}
	_, err = s.store.ActivateServiceMigration(ctx, agent)
	if errors.Is(err, ErrServiceMigrationConflict) {
		// Cancellation or a concurrent control-plane transition won after the
		// drain scan. That is a valid race outcome; the reconciler will consume
		// the newer state rather than treating the lost activation as corruption.
		return nil
	}
	return err
}

// serviceMigrationArtifactRevision extracts the coordination-row revision
// embedded in one migration package name. Malformed prefix collisions are
// treated as abandoned transport garbage rather than evidence: artifact names
// in this namespace are generated only by migration export and are never
// operator-authored review data.
func serviceMigrationArtifactRevision(name, prefix string) (int64, bool) {
	if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, ".pkg") {
		return 0, false
	}
	digits := strings.TrimSuffix(strings.TrimPrefix(name, prefix), ".pkg")
	revision, err := strconv.ParseInt(digits, 10, 64)
	if err != nil || revision < 1 || fmt.Sprintf("%d", revision) != digits {
		return 0, false
	}
	return revision, true
}

// removeServiceMigrationPackageArtifacts removes package attempts belonging
// to the migration generation represented by this row snapshot, not merely the
// exact revision that happened to commit. The revision bound matters across
// processes: a stale terminal-row cleanup may race an operator restarting the
// next migration, and must never delete the newer generation's package merely
// because both generations share the same task hash prefix. Malformed names in
// the private prefix are removed because no valid future exporter can own them.
func (s *Service) removeServiceMigrationPackageArtifacts(ctx context.Context, migration ServiceMigration) error {
	metadata, err := s.store.ListServiceArtifactMetadata(ctx, migration.Task)
	if err != nil {
		return err
	}
	prefix := serviceMigrationArtifactPrefix(migration.Task) + "r"
	tombstones := make([]ServiceArtifactSnapshot, 0, len(metadata))
	for _, meta := range metadata {
		if !strings.HasPrefix(meta.Name, prefix) {
			continue
		}
		revision, valid := serviceMigrationArtifactRevision(meta.Name, prefix)
		if valid && revision > migration.Revision {
			continue
		}
		tombstones = append(tombstones, ServiceArtifactSnapshot{Name: meta.Name, Present: false})
	}
	if len(tombstones) == 0 {
		return nil
	}
	return s.store.ReplaceServiceArtifacts(ctx, migration.Task, tombstones)
}

// finishCancelledMigration releases the framework routing freeze back to the
// source and only then records the product workflow as cancelled. The ordering
// preserves the invariant that a cancelled migration never leaves new-input
// admission frozen without an active migration row explaining why.
func (s *Service) finishCancelledMigration(ctx context.Context, migration ServiceMigration) error {
	assignment, err := s.WorkerAssignment(ctx, migration.Task)
	if err != nil && !errors.Is(err, ErrServiceWorkerAssignmentNotFound) {
		return err
	}
	if err == nil && assignment.State == serve.SQLWorkerAssignmentMigrating && assignment.Placement == migration.SourcePlacement {
		if _, err := s.AbortServiceWorkerAssignmentMigration(ctx, migration.Task, migration.SourcePlacement); err != nil && !errors.Is(err, serve.ErrWorkerAssignmentRevoked) {
			return fmt.Errorf("abort migration routing hold: %w", err)
		}
	}
	// Cancellation means no target may consume the package anymore. Remove the
	// deterministic transport object before closing the row so a failed export
	// cannot leave a 64 MiB orphan merely because it crashed between artifact
	// publication and export completion. A tombstone replacement is idempotent
	// when the package never existed.
	if err := s.removeServiceMigrationPackageArtifacts(ctx, migration); err != nil {
		return fmt.Errorf("remove cancelled migration package artifacts: %w", err)
	}
	_, err = s.store.CompleteCancelledServiceMigration(ctx, migration.Task)
	if errors.Is(err, ErrServiceMigrationConflict) {
		return nil
	}
	return err
}

// retargetWorkspaceAdmission replaces only the admission placement metadata of
// a retained local factory. The factory itself must remain registered so rows
// admitted before migration can drain in the source domain, but after routing
// authority moves away new input must carry the target placement. x/serve's
// worker placement filter prevents this process from leasing those target rows;
// constructing them locally would be exactly the stale-checkout bug migration
// exists to prevent.
func (s *Service) retargetWorkspaceAdmission(agent, placement string) error {
	if err := validateServiceMigrationKey("placement", placement); err != nil {
		return err
	}
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	if s.closed {
		return errors.New("service is closed")
	}
	s.factoriesMu.Lock()
	var factory *workspaceAgentFactory
	for _, candidate := range s.factories {
		if candidate.name == agent {
			factory = candidate
			break
		}
	}
	s.factoriesMu.Unlock()
	if factory == nil {
		return nil
	}
	var info serve.AgentInfo
	for _, candidate := range s.registry.Catalog() {
		if candidate.Name == agent && !candidate.Remote {
			info = candidate
			break
		}
	}
	if info.Name == "" {
		return nil
	}
	info.Placement = placement
	s.registry.RegisterInfo(info, factory.build)
	s.bindingsMu.Lock()
	if placement == s.store.placementKey {
		delete(s.admissionRetargets, agent)
		if s.scanInitialized {
			if s.scanConstructible == nil {
				s.scanConstructible = map[string]bool{}
			}
			// Restoration means migration authority returned to this execution
			// domain. The next scan remains authoritative for deletion, but the
			// checkout was constructible enough to complete that migration.
			s.scanConstructible[agent] = true
		}
	} else {
		// Do not rewrite scanConstructible here: it must continue to mean whether
		// the physical checkout was observed. Reverse migration validation depends
		// on that distinction, while admissionRetargets separately prevents the
		// retained copy from being treated as current routing authority.
		s.admissionRetargets[agent] = placement
	}
	s.bindingsMu.Unlock()
	return nil
}

// reconcileMigratedWorkspaceAdmission derives process-local registration
// retargeting from the durable assignment row after migration completion. This
// recovery is intentionally repeatable because service processes can restart or
// be different machines from the controller that completed the assignment.
func (s *Service) reconcileMigratedWorkspaceAdmission(ctx context.Context, migration ServiceMigration) error {
	if migration.State != ServiceMigrationImported && migration.State != ServiceMigrationCompleted {
		return nil
	}
	assignment, err := s.WorkerAssignment(ctx, migration.Task)
	if errors.Is(err, ErrServiceWorkerAssignmentNotFound) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read migrated assignment admission placement: %w", err)
	}
	if assignment.State != ServiceWorkerAssignmentActive {
		return nil
	}
	return s.retargetWorkspaceAdmission(migration.Task, assignment.Placement)
}

// finishImportedMigration moves routing authority only after the target worker
// has committed the imported state. Completing the framework migration first is
// deliberate: if this process crashes between the two compare-and-swaps, the
// imported row remains durable evidence and the next controller can repeat this
// exact completion without repeating destructive checkout import.
func (s *Service) finishImportedMigration(ctx context.Context, migration ServiceMigration) error {
	assignment, err := s.WorkerAssignment(ctx, migration.Task)
	if err != nil {
		return err
	}
	if assignment.State == serve.SQLWorkerAssignmentMigrating && assignment.Placement == migration.SourcePlacement {
		if _, err := s.CompleteServiceWorkerAssignmentMigration(ctx, migration.Task, migration.SourcePlacement, migration.TargetPlacement); err != nil {
			return fmt.Errorf("complete migration routing authority: %w", err)
		}
	} else if assignment.State != serve.SQLWorkerAssignmentActive || assignment.Placement != migration.TargetPlacement {
		return fmt.Errorf("%w: durable assignment is not the migration hold or completed target", ErrServiceWorkerAssignmentConflict)
	}
	if err := s.retargetWorkspaceAdmission(migration.Task, migration.TargetPlacement); err != nil {
		return fmt.Errorf("retarget local admission after migration: %w", err)
	}
	// The package is transport, not long-term evidence: once import committed,
	// the checkpoint lives in the target Git repository and review bytes live in
	// the target task directory. Remove the large SQL object before closing the
	// migration. Reconciliation may repeat this deletion idempotently if the
	// process crashes before the final row transition.
	if err := s.removeServiceMigrationPackageArtifacts(ctx, migration); err != nil {
		return fmt.Errorf("remove completed migration package artifacts: %w", err)
	}
	_, err = s.store.CompleteServiceMigration(ctx, migration.Task)
	if errors.Is(err, ErrServiceMigrationConflict) {
		return nil
	}
	return err
}

// ReconcileServiceMigrations is the small shared control loop for migration
// rows. It deliberately runs in every service process: duplicate execution is
// safe because every step is a database compare-and-swap, and a control-plane
// restart must not strand a cancellation or a completed import forever.
func (s *Service) ReconcileServiceMigrations(ctx context.Context) error {
	if err := s.store.RequeueStaleServiceMigrationClaims(ctx, ServiceMigrationStaleBefore(time.Now())); err != nil {
		return err
	}
	migrations, err := s.store.ListServiceMigrations(ctx)
	if err != nil {
		return err
	}
	var out error
	for _, migration := range migrations {
		var stepErr error
		if migration.State == ServiceMigrationCompleted || migration.State == ServiceMigrationCancelled {
			// Package cleanup is normally part of the completion handshake, but a
			// crashed exporter can publish bytes after that handshake if its claim
			// was first requeued as stale. Terminal rows are immutable workflow
			// history until an operator explicitly starts a new migration, so
			// repeat the bounded prefix cleanup opportunistically instead of
			// letting that narrow crash window strand large SQL objects forever.
			stepErr = s.removeServiceMigrationPackageArtifacts(ctx, migration)
		}
		if stepErr == nil {
			stepErr = s.reconcileMigratedWorkspaceAdmission(ctx, migration)
		}
		if stepErr == nil {
			switch migration.State {
			case ServiceMigrationHold:
				stepErr = s.advanceServiceMigrationHold(ctx, migration.Task)
			case ServiceMigrationCancelling:
				stepErr = s.finishCancelledMigration(ctx, migration)
			case ServiceMigrationImported:
				stepErr = s.finishImportedMigration(ctx, migration)
			}
		}
		if stepErr != nil {
			out = errors.Join(out, fmt.Errorf("migration %s: %w", migration.Task, stepErr))
		}
	}
	return out
}

// requireNoUnresolvedServiceMigration rejects lifecycle operations that would
// otherwise erase routing authority while migration still owns recovery.
// Completed/cancelled rows are history; failed rows are deliberately unresolved
// because their target safety metadata may be required for rollback.
func (s *Service) requireNoUnresolvedServiceMigration(ctx context.Context, task string) error {
	migration, err := s.store.ServiceMigration(ctx, task)
	if errors.Is(err, ErrServiceMigrationNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if migration.State != ServiceMigrationCompleted && migration.State != ServiceMigrationCancelled {
		return fmt.Errorf("%w: checkout migration is %s", ErrServiceMigrationConflict, migration.State)
	}
	return nil
}

// ServiceMigration reads one product workflow row through the service boundary.
func (s *Service) ServiceMigration(ctx context.Context, task string) (ServiceMigration, error) {
	return s.store.ServiceMigration(ctx, task)
}

// ListServiceMigrations exposes current migration workflow rows for console
// projection. These rows are coordination state, not a complete audit history;
// immutable artifacts and restore history remain in their own product stores.
func (s *Service) ListServiceMigrations(ctx context.Context) ([]ServiceMigration, error) {
	return s.store.ListServiceMigrations(ctx)
}

// RequireNoUnresolvedServiceMigration exposes the lifecycle guard to coder's
// authenticated product endpoints without letting cmd manipulate migration SQL.
func (s *Service) RequireNoUnresolvedServiceMigration(ctx context.Context, task string) error {
	return s.requireNoUnresolvedServiceMigration(ctx, task)
}

func (s *Service) RetryServiceMigration(ctx context.Context, task string) (ServiceMigration, error) {
	s.migrationLifecycleMu.Lock()
	defer s.migrationLifecycleMu.Unlock()
	migration, err := s.store.RetryServiceMigration(ctx, task)
	if err == nil {
		s.registry.UnregisterRemote(task)
	}
	return migration, err
}

func (s *Service) CancelServiceMigration(ctx context.Context, task string) (ServiceMigration, error) {
	s.migrationLifecycleMu.Lock()
	defer s.migrationLifecycleMu.Unlock()
	migration, err := s.store.CancelServiceMigration(ctx, task)
	if err == nil {
		s.registry.UnregisterRemote(task)
	}
	return migration, err
}

// RequestServiceMigrationUnlock is the operator decision edge that abandons a
// failed destructive import without guessing how much of it ran. The actual
// rollback is deliberately performed by the target worker after it claims the
// durable row; the control plane only records that irreversible branch choice.
func (s *Service) RequestServiceMigrationUnlock(ctx context.Context, task string) (ServiceMigration, error) {
	s.migrationLifecycleMu.Lock()
	defer s.migrationLifecycleMu.Unlock()
	migration, err := s.store.RequestServiceMigrationUnlock(ctx, task)
	if err == nil {
		s.registry.UnregisterRemote(task)
	}
	return migration, err
}

func (s *Service) startMigrationReconciliation() {
	if s == nil || s.store == nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.migrationCancel = cancel
	s.migrationDone = make(chan struct{})
	go func() {
		defer close(s.migrationDone)
		ticker := time.NewTicker(s.workerHeartbeatInterval)
		defer ticker.Stop()
		for {
			// Reconciliation errors are transient operational diagnostics surfaced
			// through migration rows/heartbeat scans; the loop must keep running
			// because a SQL network partition is exactly when restart recovery is
			// most important. Each transition is independently idempotent.
			_ = s.ReconcileServiceMigrations(ctx)
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

// WorkerID returns the process-instance identity used in heartbeat and
// migration diagnostics. It is not stable routing authority; placement remains
// the execution-domain equality token.
func (s *Service) WorkerID() string {
	if s == nil {
		return ""
	}
	return s.workerID
}

func (s *Service) ClaimServiceMigration(ctx context.Context, task, state, worker string, expectedRevision int64) (ServiceMigration, bool, error) {
	return s.store.ClaimServiceMigration(ctx, task, state, worker, expectedRevision)
}

func (s *Service) RenewServiceMigrationClaim(ctx context.Context, task, worker, state string) error {
	return s.store.RenewServiceMigrationClaim(ctx, task, worker, state)
}

func (s *Service) CompleteServiceMigrationExport(ctx context.Context, task, worker, artifactName, checkpointID string) (ServiceMigration, error) {
	return s.store.CompleteServiceMigrationExport(ctx, task, worker, artifactName, checkpointID)
}

func (s *Service) RecordServiceMigrationImportSafety(ctx context.Context, task, worker, targetSafetyCheckpoint string) (ServiceMigration, error) {
	return s.store.RecordServiceMigrationImportSafety(ctx, task, worker, targetSafetyCheckpoint)
}

func (s *Service) CompleteServiceMigrationImport(ctx context.Context, task, worker, targetSafetyCheckpoint string) (ServiceMigration, error) {
	return s.store.CompleteServiceMigrationImport(ctx, task, worker, targetSafetyCheckpoint)
}

func (s *Service) CompleteServiceMigrationUnlock(ctx context.Context, task, worker string) (ServiceMigration, error) {
	return s.store.CompleteServiceMigrationUnlock(ctx, task, worker)
}

func (s *Service) FailServiceMigration(ctx context.Context, task, worker string, cause error) (ServiceMigration, error) {
	return s.store.FailServiceMigration(ctx, task, worker, cause)
}

func (s *Service) FailServiceMigrationUnlock(ctx context.Context, task, worker string, cause error) (ServiceMigration, error) {
	return s.store.FailServiceMigrationUnlock(ctx, task, worker, cause)
}

// ServicePlacementDecommissioned exposes the permanent execution-domain
// tombstone. Worker processes consult it on startup and every scan tick; the
// control plane consults it before accepting migration/reinstatement targets.
func (s *Service) ServicePlacementDecommissioned(ctx context.Context, placement string) (bool, error) {
	if err := validateServiceMigrationKey("placement", placement); err != nil {
		return false, err
	}
	return s.store.ServicePlacementDecommissioned(ctx, placement)
}

// ListServicePlacementDecommissions returns all permanent placement tombstones
// in this service scope for operator visibility.
func (s *Service) ListServicePlacementDecommissions(ctx context.Context) ([]ServicePlacementDecommission, error) {
	return s.store.ListServicePlacementDecommissions(ctx)
}

// DecommissionServicePlacement permanently retires an execution-domain token
// after all routing authority has been moved away. The assignment table is the
// authority for that precondition: active and migration-hold rows are durable
// even when every worker is offline, so discovery or local inventory alone can
// never prove decommission safety. Revoked rows have no placement and therefore
// do not block retirement of the old execution domain.
func (s *Service) DecommissionServicePlacement(ctx context.Context, placement string) error {
	s.migrationLifecycleMu.Lock()
	defer s.migrationLifecycleMu.Unlock()
	if err := validateServiceMigrationKey("placement", placement); err != nil {
		return err
	}
	assignments, err := s.ListWorkerAssignments(ctx)
	if err != nil {
		return err
	}
	for _, assignment := range assignments {
		if assignment.Placement == placement && (assignment.State == ServiceWorkerAssignmentActive || assignment.State == ServiceWorkerAssignmentMigrating) {
			return fmt.Errorf("%w: task %s still routes to this placement", ErrServiceWorkerAssignmentConflict, assignment.Agent)
		}
	}
	migrations, err := s.store.ListServiceMigrations(ctx)
	if err != nil {
		return err
	}
	for _, migration := range migrations {
		if migration.State == ServiceMigrationCompleted || migration.State == ServiceMigrationCancelled {
			continue
		}
		if migration.SourcePlacement == placement || migration.TargetPlacement == placement {
			return fmt.Errorf("%w: migration for task %s still involves this placement", ErrServiceMigrationConflict, migration.Task)
		}
	}
	// Assignment migration intentionally does not rewrite rows that were already
	// admitted with their original placement. Retirement would strand those rows
	// forever because replacement workers correctly refuse the decommissioned
	// placement token, so every assignment-bearing task must first drain to an
	// operational terminal state. Terminal paused/failed rows have no executing
	// worker; outcome_unknown stays blocking because its side effect may still
	// require the original execution domain for inspection or continuation.
	tasks := make(map[string]bool, len(assignments))
	for _, assignment := range assignments {
		tasks[assignment.Agent] = true
	}
	// Local product admissions predate per-task assignment rows and may remain
	// queued even after the workspace record disappears from scans. Their
	// canonical service thread is nevertheless durable evidence of the task
	// identity, so include it in the drain inventory instead of treating the
	// lifecycle table as the only possible source of placed work.
	threadInfos, err := s.store.Threads.List(ctx)
	if err != nil {
		return fmt.Errorf("list service threads before decommission: %w", err)
	}
	threadPrefix := serviceTenant + "/" + serviceUser + "/"
	for _, info := range threadInfos {
		if strings.HasPrefix(info.Header.ID, threadPrefix) {
			tasks[strings.TrimPrefix(info.Header.ID, threadPrefix)] = true
		}
	}
	// x/serve intentionally retains local factories for already admitted drain
	// even after a workspace disappears from later scans. Those registrations
	// are therefore evidence of task identities that may still own queue rows;
	// include them whether or not first-use admission created an assignment row.
	s.bindingsMu.RLock()
	for name := range s.bindings {
		tasks[name] = true
	}
	s.bindingsMu.RUnlock()
	// Remote intake rows are durable future admissions even though no task
	// assignment exists yet: the task identity is preallocated precisely so it
	// can be created on the target after migration/decommission decisions. A
	// pending or claimed row targeted at the retired placement would otherwise
	// become permanently undeliverable without any operator-visible conflict at
	// the lifecycle decision point.
	provisions, err := s.store.ListServiceProvisions(ctx)
	if err != nil {
		return fmt.Errorf("list service provisions before decommission: %w", err)
	}
	for _, provision := range provisions {
		if provision.TargetPlacement != placement {
			continue
		}
		if provision.State == ServiceProvisionPending || provision.State == ServiceProvisionProvisioning {
			return fmt.Errorf("%w: remote intake for task %s is still %s on this placement", ErrServiceWorkerAssignmentConflict, provision.Task, provision.State)
		}
	}
	for task := range tasks {
		runs, err := s.RunsForAgent(ctx, task)
		if err != nil {
			return fmt.Errorf("inspect assignment drain before decommission: %w", err)
		}
		for _, run := range runs {
			switch run.Status {
			case "done", "paused", "failed", "cancelled":
			default:
				return fmt.Errorf("%w: task %s still has undrained work in status %s", ErrServiceWorkerAssignmentConflict, task, run.Status)
			}
		}
	}
	return s.store.DecommissionServicePlacement(ctx, placement)
}
