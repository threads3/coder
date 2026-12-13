package t3

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func claimServiceMigrationForTest(t *testing.T, store *ServiceStore, ctx context.Context, task, state, worker string) (ServiceMigration, bool, error) {
	t.Helper()
	migration, err := store.ServiceMigration(ctx, task)
	if err != nil {
		return ServiceMigration{}, false, err
	}
	return store.ClaimServiceMigration(ctx, task, state, worker, migration.Revision)
}

// TestServiceMigrationStoreLifecycle covers the coordination machine rather
// than the filesystem package format. Worker and control-plane transitions are
// deliberately exercised out of the same SQL store because independent coder
// processes must agree on exactly this state sequence.
func TestServiceMigrationStoreLifecycle(t *testing.T) {
	dir := serviceTestRoot(t)
	store, err := OpenServiceStore(filepath.Join(dir, "service", "coder.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := t.Context()

	m, err := store.StartServiceMigration(ctx, "task-move", "coder-exec-source", "coder-exec-target")
	if err != nil || m.State != ServiceMigrationHold || m.Revision != 1 {
		t.Fatalf("start migration = %+v, %v", m, err)
	}
	if _, err := store.StartServiceMigration(ctx, "task-move", "coder-exec-source", "coder-exec-target"); !errors.Is(err, ErrServiceMigrationConflict) {
		t.Fatalf("active duplicate start error = %v", err)
	}
	if m, err = store.ActivateServiceMigration(ctx, "task-move"); err != nil || m.State != ServiceMigrationExport {
		t.Fatalf("activate migration = %+v, %v", m, err)
	}
	claimed, ok, err := claimServiceMigrationForTest(t, store, ctx, "task-move", ServiceMigrationExport, "worker-source")
	if err != nil || !ok || claimed.State != ServiceMigrationExporting || claimed.WorkerID != "worker-source" {
		t.Fatalf("claim export = %+v %v %v", claimed, ok, err)
	}
	if _, ok, err := claimServiceMigrationForTest(t, store, ctx, "task-move", ServiceMigrationExport, "worker-other"); err != nil || ok {
		t.Fatalf("second export claim = %v %v", ok, err)
	}
	exported, err := store.CompleteServiceMigrationExport(ctx, "task-move", "worker-source", "migration-task-move.bin", "0123456789abcdef01234567")
	if err != nil || exported.State != ServiceMigrationExported || exported.ArtifactName == "" {
		t.Fatalf("complete export = %+v, %v", exported, err)
	}
	claimed, ok, err = claimServiceMigrationForTest(t, store, ctx, "task-move", ServiceMigrationExported, "worker-target")
	if err != nil || !ok || claimed.State != ServiceMigrationImporting {
		t.Fatalf("claim import = %+v %v %v", claimed, ok, err)
	}
	imported, err := store.CompleteServiceMigrationImport(ctx, "task-move", "worker-target", "fedcba9876543210fedcba98")
	if err != nil || imported.State != ServiceMigrationImported {
		t.Fatalf("complete import = %+v, %v", imported, err)
	}
	completed, err := store.CompleteServiceMigration(ctx, "task-move")
	if err != nil || completed.State != ServiceMigrationCompleted {
		t.Fatalf("complete migration = %+v, %v", completed, err)
	}
	restarted, err := store.StartServiceMigration(ctx, "task-move", "coder-exec-target", "coder-exec-source")
	if err != nil || restarted.State != ServiceMigrationHold || restarted.Revision <= completed.Revision {
		t.Fatalf("terminal restart = %+v, %v", restarted, err)
	}
}

// TestServiceMigrationCancelAndStaleRequeue pins the two recovery edges that
// make the row safe across worker restarts: cancellation waits for a package
// claim to resolve instead of deleting bytes underneath an active publisher,
// and abandoned claimed steps return to their deterministic input state instead
// of disappearing.
func TestServiceMigrationCancelAndStaleRequeue(t *testing.T) {
	dir := serviceTestRoot(t)
	store, err := OpenServiceStore(filepath.Join(dir, "service", "coder.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := t.Context()
	if _, err := store.StartServiceMigration(ctx, "task-cancel", "coder-exec-source", "coder-exec-target"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ActivateServiceMigration(ctx, "task-cancel"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := claimServiceMigrationForTest(t, store, ctx, "task-cancel", ServiceMigrationExport, "worker-source"); err != nil || !ok {
		t.Fatalf("claim export = %v %v", ok, err)
	}
	if _, err := store.CancelServiceMigration(ctx, "task-cancel"); !errors.Is(err, ErrServiceMigrationConflict) {
		t.Fatalf("cancel claimed export error = %v", err)
	}
	exported, err := store.CompleteServiceMigrationExport(ctx, "task-cancel", "worker-source", "migration.bin", "0123456789abcdef01234567")
	if err != nil || exported.State != ServiceMigrationExported {
		t.Fatalf("complete export after refused cancel = %+v, %v", exported, err)
	}
	cancelling, err := store.CancelServiceMigration(ctx, "task-cancel")
	if err != nil || cancelling.State != ServiceMigrationCancelling {
		t.Fatalf("cancel exported migration = %+v, %v", cancelling, err)
	}
	if _, err := store.CompleteServiceMigrationExport(ctx, "task-cancel", "worker-source", "migration.bin", "0123456789abcdef01234567"); !errors.Is(err, ErrServiceMigrationConflict) {
		t.Fatalf("late duplicate export completion after cancel = %v", err)
	}
	cancelled, err := store.CompleteCancelledServiceMigration(ctx, "task-cancel")
	if err != nil || cancelled.State != ServiceMigrationCancelled {
		t.Fatalf("complete cancel = %+v, %v", cancelled, err)
	}

	m, err := store.StartServiceMigration(ctx, "task-cancel", "coder-exec-source", "coder-exec-target")
	if err != nil || m.State != ServiceMigrationHold {
		t.Fatalf("restart cancelled migration = %+v, %v", m, err)
	}
	if _, err := store.ActivateServiceMigration(ctx, "task-cancel"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := claimServiceMigrationForTest(t, store, ctx, "task-cancel", ServiceMigrationExport, "worker-stale"); err != nil || !ok {
		t.Fatalf("claim stale export = %v %v", ok, err)
	}
	if err := store.RequeueStaleServiceMigrationClaims(ctx, time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	m, err = store.ServiceMigration(ctx, "task-cancel")
	if err != nil || m.State != ServiceMigrationExport || m.WorkerID != "" {
		t.Fatalf("stale export requeue = %+v, %v", m, err)
	}
}

func TestServiceMigrationFailedExportCanCancelBeforePackage(t *testing.T) {
	dir := serviceTestRoot(t)
	store, err := OpenServiceStore(filepath.Join(dir, "service", "coder.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := t.Context()
	if _, err := store.StartServiceMigration(ctx, "task-failed-export", "coder-exec-source", "coder-exec-target"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ActivateServiceMigration(ctx, "task-failed-export"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := claimServiceMigrationForTest(t, store, ctx, "task-failed-export", ServiceMigrationExport, "worker-source"); err != nil || !ok {
		t.Fatalf("claim export = %v %v", ok, err)
	}
	if _, err := store.FailServiceMigration(ctx, "task-failed-export", "worker-source", errors.New("checkpoint failed")); err != nil {
		t.Fatal(err)
	}
	m, err := store.CancelServiceMigration(ctx, "task-failed-export")
	if err != nil || m.State != ServiceMigrationCancelling {
		t.Fatalf("cancel failed export = %+v, %v", m, err)
	}
}

func TestServicePlacementDecommissionRequiresMovedAssignments(t *testing.T) {
	dir := serviceTestRoot(t)
	store, err := OpenServiceStore(filepath.Join(dir, "service", "coder.db"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	service, err := NewService(ServiceConfig{Store: store, DisableWorkers: true, Token: "test-token"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	placement := service.ExecutionPlacement()
	if err := service.DecommissionServicePlacement(ctx, placement); err != nil {
		t.Fatalf("unused placement decommission: %v", err)
	}
	retired, err := service.ServicePlacementDecommissioned(ctx, placement)
	if err != nil || !retired {
		t.Fatalf("decommissioned lookup = %v %v", retired, err)
	}

	other := "coder-exec-other-placement"
	queue, err := storeWorkerAssignmentQueue(store)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := queue.EnsureWorkerAssignment(ctx, "task-decommission", other); err != nil {
		t.Fatal(err)
	}
	if err := service.DecommissionServicePlacement(ctx, other); !errors.Is(err, ErrServiceWorkerAssignmentConflict) {
		t.Fatalf("active placement decommission error = %v", err)
	}
	if _, err := queue.MigrateWorkerAssignment(ctx, "task-decommission", other, "coder-exec-new-placement"); err != nil {
		t.Fatal(err)
	}
	if err := service.DecommissionServicePlacement(ctx, other); err != nil {
		t.Fatalf("migrated placement decommission: %v", err)
	}
}

func TestServiceMigrationClaimRejectsStaleReplacementSnapshot(t *testing.T) {
	dir := serviceTestRoot(t)
	store, err := OpenServiceStore(filepath.Join(dir, "service", "coder.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := t.Context()
	if _, err := store.StartServiceMigration(ctx, "task-replaced", "source", "old-target"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ActivateServiceMigration(ctx, "task-replaced"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := claimServiceMigrationForTest(t, store, ctx, "task-replaced", ServiceMigrationExport, "source-worker"); err != nil || !ok {
		t.Fatalf("claim first export = %v %v", ok, err)
	}
	if _, err := store.CompleteServiceMigrationExport(ctx, "task-replaced", "source-worker", "old-package", "old-checkpoint"); err != nil {
		t.Fatal(err)
	}
	stale, err := store.ServiceMigration(ctx, "task-replaced")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.CancelServiceMigration(ctx, "task-replaced"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CompleteCancelledServiceMigration(ctx, "task-replaced"); err != nil {
		t.Fatal(err)
	}
	// Replacing the cancelled migration can legitimately reuse the same semantic
	// exported state after a fresh export. The revision is the only proof that
	// the worker's scan still names the same target generation.
	if _, err := store.StartServiceMigration(ctx, "task-replaced", "source", "new-target"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ActivateServiceMigration(ctx, "task-replaced"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := claimServiceMigrationForTest(t, store, ctx, "task-replaced", ServiceMigrationExport, "source-worker"); err != nil || !ok {
		t.Fatalf("claim replacement export = %v %v", ok, err)
	}
	if _, err := store.CompleteServiceMigrationExport(ctx, "task-replaced", "source-worker", "new-package", "new-checkpoint"); err != nil {
		t.Fatal(err)
	}
	current, ok, err := store.ClaimServiceMigration(ctx, "task-replaced", ServiceMigrationExported, "old-target-worker", stale.Revision)
	if err != nil || ok {
		t.Fatalf("stale replacement import claim = %+v %v %v", current, ok, err)
	}
	if current.TargetPlacement != "new-target" || current.WorkerID != "source-worker" {
		t.Fatalf("stale claim stole replacement import: %+v", current)
	}
}

func TestServiceMigrationRetryResumesPublishedPackageImport(t *testing.T) {
	dir := serviceTestRoot(t)
	store, err := OpenServiceStore(filepath.Join(dir, "service", "coder.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := t.Context()
	if _, err := store.StartServiceMigration(ctx, "task-retry-import", "source", "target"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ActivateServiceMigration(ctx, "task-retry-import"); err != nil {
		t.Fatal(err)
	}
	if _, claimed, err := claimServiceMigrationForTest(t, store, ctx, "task-retry-import", ServiceMigrationExport, "source-worker"); err != nil || !claimed {
		t.Fatalf("claim export claimed=%v err=%v", claimed, err)
	}
	if _, err := store.CompleteServiceMigrationExport(ctx, "task-retry-import", "source-worker", "package", "checkpoint"); err != nil {
		t.Fatal(err)
	}
	if _, claimed, err := claimServiceMigrationForTest(t, store, ctx, "task-retry-import", ServiceMigrationExported, "target-worker"); err != nil || !claimed {
		t.Fatalf("claim import claimed=%v err=%v", claimed, err)
	}
	if _, err := store.RecordServiceMigrationImportSafety(ctx, "task-retry-import", "target-worker", "target-safety"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.FailServiceMigration(ctx, "task-retry-import", "target-worker", errors.New("extract failed")); err != nil {
		t.Fatal(err)
	}
	retried, err := store.RetryServiceMigration(ctx, "task-retry-import")
	if err != nil {
		t.Fatal(err)
	}
	if retried.State != ServiceMigrationExported || retried.ArtifactName != "package" || retried.CheckpointID != "checkpoint" || retried.TargetSafetyCheckpoint != "target-safety" {
		t.Fatalf("import retry discarded package provenance: %+v", retried)
	}
}

func TestServiceMigrationRetryFailedExportStartsFresh(t *testing.T) {
	dir := serviceTestRoot(t)
	store, err := OpenServiceStore(filepath.Join(dir, "service", "coder.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := t.Context()
	if _, err := store.StartServiceMigration(ctx, "task-retry-export", "source", "target"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ActivateServiceMigration(ctx, "task-retry-export"); err != nil {
		t.Fatal(err)
	}
	if _, claimed, err := claimServiceMigrationForTest(t, store, ctx, "task-retry-export", ServiceMigrationExport, "source-worker"); err != nil || !claimed {
		t.Fatalf("claim export claimed=%v err=%v", claimed, err)
	}
	if _, err := store.FailServiceMigration(ctx, "task-retry-export", "source-worker", errors.New("bundle failed")); err != nil {
		t.Fatal(err)
	}
	retried, err := store.RetryServiceMigration(ctx, "task-retry-export")
	if err != nil {
		t.Fatal(err)
	}
	if retried.State != ServiceMigrationExport || retried.ArtifactName != "" || retried.CheckpointID != "" {
		t.Fatalf("export retry did not restart cleanly: %+v", retried)
	}
}

func TestServiceMigrationFailedImportCanCancelBeforeMutation(t *testing.T) {
	dir := serviceTestRoot(t)
	store, err := OpenServiceStore(filepath.Join(dir, "service", "coder.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := t.Context()
	if _, err := store.StartServiceMigration(ctx, "task-failed-import", "coder-exec-source", "coder-exec-target"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ActivateServiceMigration(ctx, "task-failed-import"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := claimServiceMigrationForTest(t, store, ctx, "task-failed-import", ServiceMigrationExport, "worker-source"); err != nil || !ok {
		t.Fatalf("claim export = %v %v", ok, err)
	}
	if _, err := store.CompleteServiceMigrationExport(ctx, "task-failed-import", "worker-source", "package", "checkpoint"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := claimServiceMigrationForTest(t, store, ctx, "task-failed-import", ServiceMigrationExported, "worker-target"); err != nil || !ok {
		t.Fatalf("claim import = %v %v", ok, err)
	}
	if _, err := store.FailServiceMigration(ctx, "task-failed-import", "worker-target", errors.New("package validation failed")); err != nil {
		t.Fatal(err)
	}
	m, err := store.CancelServiceMigration(ctx, "task-failed-import")
	if err != nil || m.State != ServiceMigrationCancelling {
		t.Fatalf("cancel pre-mutation failed import = %+v, %v", m, err)
	}
}

func TestServiceMigrationFailedImportCannotCancelAfterSafetyCheckpoint(t *testing.T) {
	dir := serviceTestRoot(t)
	store, err := OpenServiceStore(filepath.Join(dir, "service", "coder.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := t.Context()
	if _, err := store.StartServiceMigration(ctx, "task-failed-import-mutating", "coder-exec-source", "coder-exec-target"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ActivateServiceMigration(ctx, "task-failed-import-mutating"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := claimServiceMigrationForTest(t, store, ctx, "task-failed-import-mutating", ServiceMigrationExport, "worker-source"); err != nil || !ok {
		t.Fatalf("claim export = %v %v", ok, err)
	}
	if _, err := store.CompleteServiceMigrationExport(ctx, "task-failed-import-mutating", "worker-source", "package", "checkpoint"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := claimServiceMigrationForTest(t, store, ctx, "task-failed-import-mutating", ServiceMigrationExported, "worker-target"); err != nil || !ok {
		t.Fatalf("claim import = %v %v", ok, err)
	}
	if _, err := store.RecordServiceMigrationImportSafety(ctx, "task-failed-import-mutating", "worker-target", "target-safety"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.FailServiceMigration(ctx, "task-failed-import-mutating", "worker-target", errors.New("restore failed")); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CancelServiceMigration(ctx, "task-failed-import-mutating"); !errors.Is(err, ErrServiceMigrationConflict) {
		t.Fatalf("cancel post-safety failed import error = %v", err)
	}
	retried, err := store.RetryServiceMigration(ctx, "task-failed-import-mutating")
	if err != nil || retried.State != ServiceMigrationExported || retried.TargetSafetyCheckpoint == "" {
		t.Fatalf("retry post-safety import = %+v, %v", retried, err)
	}
	if _, err := store.CancelServiceMigration(ctx, "task-failed-import-mutating"); !errors.Is(err, ErrServiceMigrationConflict) {
		t.Fatalf("cancel requeued post-safety import error = %v", err)
	}
}

func TestServiceMigrationCancelRemovesFailedExportPackageAttempts(t *testing.T) {
	dir := serviceTestRoot(t)
	store, err := OpenServiceStore(filepath.Join(dir, "service", "coder.db"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	service, err := NewService(ServiceConfig{Store: store, DisableWorkers: true, Token: "test-token"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	if _, err := store.StartServiceMigration(ctx, "task-cancel-artifact", "source", "target"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ActivateServiceMigration(ctx, "task-cancel-artifact"); err != nil {
		t.Fatal(err)
	}
	claimed, claimedOK, err := claimServiceMigrationForTest(t, store, ctx, "task-cancel-artifact", ServiceMigrationExport, "worker-source")
	if err != nil || !claimedOK {
		t.Fatalf("claim export claimed=%v err=%v", claimedOK, err)
	}
	artifactName := ServiceMigrationArtifactName(claimed)
	if err := service.ReplaceServiceArtifacts(ctx, "task-cancel-artifact", []ServiceArtifactSnapshot{{Name: artifactName, Data: []byte("orphaned package"), Present: true}}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.FailServiceMigration(ctx, "task-cancel-artifact", "worker-source", errors.New("publish completion lost")); err != nil {
		t.Fatal(err)
	}
	if _, err := service.CancelServiceMigration(ctx, "task-cancel-artifact"); err != nil {
		t.Fatal(err)
	}
	if err := service.ReconcileServiceMigrations(ctx); err != nil {
		t.Fatal(err)
	}
	metadata, err := service.ListServiceArtifactMetadata(ctx, "task-cancel-artifact")
	if err != nil {
		t.Fatal(err)
	}
	for _, meta := range metadata {
		if meta.Name == artifactName {
			t.Fatalf("cancelled migration package artifact survived: %+v", meta)
		}
	}
	migration, err := service.ServiceMigration(ctx, "task-cancel-artifact")
	if err != nil || migration.State != ServiceMigrationCancelled {
		t.Fatalf("cancelled migration = %+v, %v", migration, err)
	}
	// A crashed/exporter racing stale requeue can publish after the cancellation
	// handshake has already run its first cleanup. Terminal reconciliation keeps
	// enforcing the closed prefix so even that narrow window cannot strand bytes.
	if err := service.ReplaceServiceArtifacts(ctx, "task-cancel-artifact", []ServiceArtifactSnapshot{{Name: artifactName, Data: []byte("late orphan"), Present: true}}); err != nil {
		t.Fatal(err)
	}
	if err := service.ReconcileServiceMigrations(ctx); err != nil {
		t.Fatal(err)
	}
	metadata, err = service.ListServiceArtifactMetadata(ctx, "task-cancel-artifact")
	if err != nil {
		t.Fatal(err)
	}
	for _, meta := range metadata {
		if meta.Name == artifactName {
			t.Fatalf("late migration package artifact survived terminal cleanup: %+v", meta)
		}
	}
}

func TestServicePlacementDecommissionRequiresQueueDrain(t *testing.T) {
	ctx := t.Context()
	store, err := OpenServiceStore(filepath.Join(serviceTestRoot(t), "service", "coder.db"))
	if err != nil {
		t.Fatal(err)
	}
	lockFn := func(context.Context) (func() error, error) {
		return func() error { return nil }, nil
	}
	service, err := NewService(ServiceConfig{Store: store, DisableWorkers: true, Token: "test-token"}, []ServiceWorkspace{{Name: "task-decommission-drain", Config: Config{Workdir: t.TempDir()}, Lock: lockFn}})
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	if _, err := service.EnqueuePrompt(ctx, "task-decommission-drain", ServiceThreadID("task-decommission-drain"), "queued drain"); err != nil {
		t.Fatal(err)
	}
	if err := service.DecommissionServicePlacement(ctx, service.ExecutionPlacement()); !errors.Is(err, ErrServiceWorkerAssignmentConflict) {
		t.Fatalf("undrained placement decommission error = %v", err)
	}
	lease, err := store.Queue.Dequeue(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := lease.Done(ctx); err != nil {
		t.Fatal(err)
	}
	// Assignment-aware local admission now creates routing authority on first
	// use even when no explicit remote migration occurred. Retirement therefore
	// remains a separate operator lifecycle step after queue drain; decommission
	// must not silently reinterpret an active assignment as removable.
	if _, err := service.RevokeServiceWorkerAssignment(ctx, "task-decommission-drain"); err != nil {
		t.Fatal(err)
	}
	if err := service.DecommissionServicePlacement(ctx, service.ExecutionPlacement()); err != nil {
		t.Fatalf("drained placement decommission: %v", err)
	}
	if err := service.RegisterWorkspace(ServiceWorkspace{Name: "task-after-decommission", Config: Config{Workdir: t.TempDir()}, Lock: lockFn}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.EnqueuePrompt(ctx, "task-after-decommission", ServiceThreadID("task-after-decommission"), "must not queue"); !errors.Is(err, ErrServiceWorkerAssignmentConflict) {
		t.Fatalf("first-use admission after placement decommission error = %v", err)
	}
}

func TestMigrationSourceInferenceIgnoresControlPlaneConstructibility(t *testing.T) {
	ctx := t.Context()
	lockFn := func(context.Context) (func() error, error) {
		return func() error { return nil }, nil
	}
	workspaceConfig := []ServiceWorkspace{{Name: "task-control-plane-source", Config: Config{Workdir: t.TempDir()}, Lock: lockFn}}

	controlStore, err := OpenServiceStore(filepath.Join(serviceTestRoot(t), "service", "coder.db"))
	if err != nil {
		t.Fatal(err)
	}
	control, err := NewService(ServiceConfig{Store: controlStore, DisableWorkers: true, Token: "test-token"}, workspaceConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer control.Close()
	if _, err := control.migrationSourcePlacement(ctx, "task-control-plane-source"); !errors.Is(err, ErrServiceMigrationSourceNotAdvertised) {
		t.Fatalf("control-plane-only scan became migration source evidence: %v", err)
	}

	executionStore, err := OpenServiceStore(filepath.Join(serviceTestRoot(t), "service", "coder.db"))
	if err != nil {
		t.Fatal(err)
	}
	execution, err := NewService(ServiceConfig{Store: executionStore, Workers: 1, Token: "test-token"}, workspaceConfig)
	if err != nil {
		t.Fatal(err)
	}
	defer execution.Close()
	source, err := execution.migrationSourcePlacement(ctx, "task-control-plane-source")
	if err != nil {
		t.Fatal(err)
	}
	if source != execution.ExecutionPlacement() {
		t.Fatalf("execution-capable local source=%q, want %q", source, execution.ExecutionPlacement())
	}
}

// TestRetargetedSourceHeartbeatRemainsMigrationEvidence pins the reverse-
// migration edge of retained source checkouts. New input must not treat the
// source as its admission placement, but the worker directory still needs an
// explicit, marked scan record proving that the old checkout exists; otherwise
// an operator can never migrate the task back.
func TestRetargetedSourceHeartbeatRemainsMigrationEvidence(t *testing.T) {
	dir := serviceTestRoot(t)
	store, err := OpenServiceStore(filepath.Join(dir, "service", "coder.db"))
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(ServiceConfig{Store: store, Workers: 1, Token: "test-token", WorkerHeartbeatInterval: time.Hour}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	ctx := t.Context()
	agent := "task-reverse-migration"
	thread := ServiceThreadID(agent)
	workdir := filepath.Join(dir, "checkout")
	if err := os.Mkdir(workdir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := service.RegisterWorkspace(ServiceWorkspace{
		Name:   agent,
		Config: Config{Workdir: workdir},
		Metadata: map[string]string{
			ServiceWorkspaceMetadataThread:    thread,
			ServiceWorkspaceMetadataWorkspace: workdir,
		},
		Lock: func(context.Context) (func() error, error) { return func() error { return nil }, nil },
	}); err != nil {
		t.Fatal(err)
	}
	service.NoteWorkspaceScan([]string{agent})
	assignments, err := service.workerAssignments()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := assignments.EnsureWorkerAssignment(ctx, agent, store.placementKey); err != nil {
		t.Fatal(err)
	}
	if _, err := assignments.BeginWorkerAssignmentMigration(ctx, agent, store.placementKey); err != nil {
		t.Fatal(err)
	}
	targetPlacement := "coder-exec-reverse-target"
	if _, err := assignments.CompleteWorkerAssignmentMigration(ctx, agent, store.placementKey, targetPlacement); err != nil {
		t.Fatal(err)
	}
	if err := service.retargetWorkspaceAdmission(agent, targetPlacement); err != nil {
		t.Fatal(err)
	}
	if err := service.PublishWorkerHeartbeatNow(ctx); err != nil {
		t.Fatal(err)
	}
	if err := service.requireAdvertisedAssignmentTarget(ctx, agent, store.placementKey, true); err != nil {
		t.Fatalf("retained source checkout cannot validate reverse migration target: %v", err)
	}
	if _, err := service.RevokeServiceWorkerAssignment(ctx, agent); err != nil {
		t.Fatal(err)
	}
	if _, err := service.ReinstateServiceWorkerAssignment(ctx, agent, store.placementKey); err == nil {
		t.Fatal("reinstatement accepted retained migration evidence without checkout transport")
	}
}

// TestPublishWorkerHeartbeatNowPrioritizesMigrationCutover isolates the
// directory-boundary case that must not strand an imported checkout: unrelated
// scan inventory can exceed the SQL heartbeat bound, but the migrated task
// itself must still be synchronously visible before routing cutover.
func TestPublishWorkerHeartbeatNowPrioritizesMigrationCutover(t *testing.T) {
	dir := serviceTestRoot(t)
	store, err := OpenServiceStore(filepath.Join(dir, "service", "coder.db"))
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(ServiceConfig{Store: store, Workers: 1, Token: "test-token", WorkerHeartbeatInterval: time.Hour}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	lock := func(context.Context) (func() error, error) { return func() error { return nil }, nil }
	names := make([]string, 0, serviceWorkerHeartbeatMaxAgents+1)
	for i := 0; i < serviceWorkerHeartbeatMaxAgents; i++ {
		name := fmt.Sprintf("a%04d", i)
		names = append(names, name)
		if err := service.RegisterWorkspace(ServiceWorkspace{Name: name, Config: Config{Workdir: dir}, Lock: lock}); err != nil {
			t.Fatal(err)
		}
	}
	const required = "zz-migration-cutover"
	names = append(names, required)
	if err := service.RegisterWorkspace(ServiceWorkspace{Name: required, Config: Config{Workdir: dir}, Lock: lock}); err != nil {
		t.Fatal(err)
	}
	service.NoteWorkspaceScan(names)
	if err := service.PublishWorkerHeartbeatNow(t.Context(), required); err != nil {
		t.Fatalf("synchronous migration heartbeat with unrelated omissions: %v", err)
	}
	entries, err := service.WorkerDirectory(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	publishedRequired := false
	for _, entry := range entries {
		for _, capability := range entry.Agents {
			if capability.Name == required {
				publishedRequired = true
			}
		}
	}
	if !publishedRequired {
		t.Fatalf("required migration capability missing from published heartbeat: %+v", entries)
	}
	if _, err := store.StartServiceMigration(t.Context(), required, "coder-exec-previous-source", store.placementKey); err != nil {
		t.Fatal(err)
	}
	preCutover, _ := service.workerHeartbeatSnapshot(t.Context())
	preCutoverHasRequired := false
	for _, capability := range preCutover.Agents {
		if capability.Name == required {
			preCutoverHasRequired = true
		}
	}
	if !preCutoverHasRequired {
		t.Fatal("ordinary heartbeat omitted the migration target before assignment completion")
	}
	assignments, err := service.workerAssignments()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := assignments.EnsureWorkerAssignment(t.Context(), required, store.placementKey); err != nil {
		t.Fatal(err)
	}
	ordinary, _ := service.workerHeartbeatSnapshot(t.Context())
	ordinaryHasRequired := false
	for _, capability := range ordinary.Agents {
		if capability.Name == required {
			ordinaryHasRequired = true
		}
	}
	if !ordinaryHasRequired {
		t.Fatalf("ordinary heartbeat would overwrite the prioritized migration cutover row; bounded agents end with %+v", ordinary.Agents[len(ordinary.Agents)-3:])
	}
}

// TestHeartbeatOmitsDeletedCheckout reproduces the stale reverse-migration
// evidence window: scan results are cached, but checkout deletion must not keep
// advertising physical constructibility until the next scan. Reverse migration
// validates against these rows before freezing new input, so stale rows can
// authorize a target whose bytes no longer exist.
func TestHeartbeatOmitsDeletedCheckout(t *testing.T) {
	dir := serviceTestRoot(t)
	store, err := OpenServiceStore(filepath.Join(dir, "service", "coder.db"))
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(ServiceConfig{Store: store, Workers: 1, Token: "test-token", WorkerHeartbeatInterval: time.Hour}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	workdir := filepath.Join(dir, "deleted-checkout")
	if err := os.Mkdir(workdir, 0o700); err != nil {
		t.Fatal(err)
	}
	const agent = "task-deleted-checkout"
	if err := service.RegisterWorkspace(ServiceWorkspace{
		Name:   agent,
		Config: Config{Workdir: workdir},
		Lock:   func(context.Context) (func() error, error) { return func() error { return nil }, nil },
	}); err != nil {
		t.Fatal(err)
	}
	service.NoteWorkspaceScan([]string{agent})
	if err := os.RemoveAll(workdir); err != nil {
		t.Fatal(err)
	}
	snapshot, _ := service.workerHeartbeatSnapshot(t.Context())
	for _, capability := range snapshot.Agents {
		if capability.Name == agent {
			t.Fatalf("deleted checkout remained advertised as constructible: %+v", capability)
		}
	}
}

// TestServiceMigrationUnlockLifecycle pins the explicit post-mutation recovery
// branch: cancellation cannot guess whether import mutated the target, unlock
// is target-worker work rather than a control-plane filesystem write, and its
// successful completion deliberately reuses the ordinary cancellation
// handshake instead of creating a second routing-release protocol.
func TestServiceMigrationUnlockLifecycle(t *testing.T) {
	dir := serviceTestRoot(t)
	store, err := OpenServiceStore(filepath.Join(dir, "service", "coder.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := t.Context()
	if _, err := store.StartServiceMigration(ctx, "task-unlock", "coder-exec-source", "coder-exec-target"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ActivateServiceMigration(ctx, "task-unlock"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := claimServiceMigrationForTest(t, store, ctx, "task-unlock", ServiceMigrationExport, "worker-source"); err != nil || !ok {
		t.Fatalf("claim export = %v %v", ok, err)
	}
	if _, err := store.CompleteServiceMigrationExport(ctx, "task-unlock", "worker-source", "migration.bin", "0123456789abcdef01234567"); err != nil {
		t.Fatal(err)
	}
	claimed, ok, err := claimServiceMigrationForTest(t, store, ctx, "task-unlock", ServiceMigrationExported, "worker-target")
	if err != nil || !ok || claimed.State != ServiceMigrationImporting {
		t.Fatalf("claim import = %+v %v %v", claimed, ok, err)
	}
	safety := "fedcba9876543210fedcba98"
	if _, err := store.RecordServiceMigrationImportSafety(ctx, "task-unlock", "worker-target", safety); err != nil {
		t.Fatal(err)
	}
	failed, err := store.FailServiceMigration(ctx, "task-unlock", "worker-target", errors.New("import failed after mutation"))
	if err != nil || failed.State != ServiceMigrationFailed {
		t.Fatalf("fail import = %+v, %v", failed, err)
	}
	if _, err := store.CancelServiceMigration(ctx, "task-unlock"); !errors.Is(err, ErrServiceMigrationConflict) {
		t.Fatalf("cancel after safety checkpoint error = %v", err)
	}

	unlock, err := store.RequestServiceMigrationUnlock(ctx, "task-unlock")
	if err != nil || unlock.State != ServiceMigrationUnlock || unlock.TargetSafetyCheckpoint != safety {
		t.Fatalf("request unlock = %+v, %v", unlock, err)
	}
	// Retry is the explicit escape hatch before rollback commits. It returns to
	// the immutable package import while retaining the first pre-import safety
	// checkpoint instead of treating the branch choice itself as destructive.
	retried, err := store.RetryServiceMigration(ctx, "task-unlock")
	if err != nil || retried.State != ServiceMigrationExported || retried.TargetSafetyCheckpoint != safety {
		t.Fatalf("retry unlock branch = %+v, %v", retried, err)
	}
	if _, ok, err := claimServiceMigrationForTest(t, store, ctx, "task-unlock", ServiceMigrationExported, "worker-target"); err != nil || !ok {
		t.Fatalf("reclaim import = %v %v", ok, err)
	}
	if _, err := store.FailServiceMigration(ctx, "task-unlock", "worker-target", errors.New("import failed again")); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RequestServiceMigrationUnlock(ctx, "task-unlock"); err != nil {
		t.Fatal(err)
	}
	claimedUnlock, ok, err := claimServiceMigrationForTest(t, store, ctx, "task-unlock", ServiceMigrationUnlock, "worker-target")
	if err != nil || !ok || claimedUnlock.State != ServiceMigrationUnlocking {
		t.Fatalf("claim unlock = %+v %v %v", claimedUnlock, ok, err)
	}
	if err := store.RequeueStaleServiceMigrationClaims(ctx, time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	requeued, err := store.ServiceMigration(ctx, "task-unlock")
	if err != nil || requeued.State != ServiceMigrationUnlock || requeued.WorkerID != "" {
		t.Fatalf("stale unlock requeue = %+v, %v", requeued, err)
	}
	if _, ok, err := claimServiceMigrationForTest(t, store, ctx, "task-unlock", ServiceMigrationUnlock, "worker-target"); err != nil || !ok {
		t.Fatalf("reclaim unlock = %v %v", ok, err)
	}
	unlockFailed, err := store.FailServiceMigrationUnlock(ctx, "task-unlock", "worker-target", errors.New("target restore failed"))
	if err != nil || unlockFailed.State != ServiceMigrationUnlockFailed {
		t.Fatalf("fail unlock = %+v, %v", unlockFailed, err)
	}
	if _, err := store.RequestServiceMigrationUnlock(ctx, "task-unlock"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := claimServiceMigrationForTest(t, store, ctx, "task-unlock", ServiceMigrationUnlock, "worker-target"); err != nil || !ok {
		t.Fatalf("claim retried unlock = %v %v", ok, err)
	}
	cancelling, err := store.CompleteServiceMigrationUnlock(ctx, "task-unlock", "worker-target")
	if err != nil || cancelling.State != ServiceMigrationCancelling {
		t.Fatalf("complete unlock = %+v, %v", cancelling, err)
	}
	cancelled, err := store.CompleteCancelledServiceMigration(ctx, "task-unlock")
	if err != nil || cancelled.State != ServiceMigrationCancelled {
		t.Fatalf("complete cancellation after unlock = %+v, %v", cancelled, err)
	}
}
