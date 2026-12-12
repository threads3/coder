package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/workspace"
)

// serviceTransportArtifactNames is the complete fixed review-artifact set
// replicated for remote inspection. It deliberately mirrors the console's
// existing artifact contract instead of becoming a recursive task-directory
// copy: workspace source files, restore snapshots, credentials and unrelated
// operator state never enter the SQL transport. artifact-errors.jsonl is
// included because without it a stale replicated patch would lose exactly the
// diagnostic that explains why it was not refreshed.
var serviceTransportArtifactNames = []string{"patch.diff", "patch.json", "evidence.json", "artifact-errors.jsonl"}

// serviceArtifactSnapshots reads the current fixed artifact set as one desired
// replication snapshot. Missing, non-regular or oversized files become explicit
// tombstones because leaving an older replica visible in those states would
// present stale evidence as current. Ordinary read errors omit only that
// artifact from the transaction instead: a transient local I/O failure must not
// erase the last intact remote copy. The error return aggregates those local
// readability problems even when a partial snapshot can still be replicated.
func serviceArtifactSnapshots(state, id string) ([]t3.ServiceArtifactSnapshot, error) {
	task, err := workspace.TaskDir(state, id)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(task)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	snapshots := make([]t3.ServiceArtifactSnapshot, 0, len(serviceTransportArtifactNames))
	var readErrs error
	for _, name := range serviceTransportArtifactNames {
		file, err := root.Open(name)
		if errors.Is(err, os.ErrNotExist) {
			snapshots = append(snapshots, t3.ServiceArtifactSnapshot{Name: name, Present: false})
			continue
		}
		if err != nil {
			readErrs = errors.Join(readErrs, fmt.Errorf("open %s: %w", name, err))
			continue
		}
		info, statErr := file.Stat()
		if statErr != nil {
			_ = file.Close()
			readErrs = errors.Join(readErrs, fmt.Errorf("stat %s: %w", name, statErr))
			continue
		}
		if !info.Mode().IsRegular() {
			_ = file.Close()
			snapshots = append(snapshots, t3.ServiceArtifactSnapshot{Name: name, Present: false})
			readErrs = errors.Join(readErrs, fmt.Errorf("%s is not a regular artifact file", name))
			continue
		}
		raw, readErr := io.ReadAll(io.LimitReader(file, t3.ServiceArtifactTransportMaxBytes+1))
		closeErr := file.Close()
		if readErr != nil {
			readErrs = errors.Join(readErrs, fmt.Errorf("read %s: %w", name, readErr))
			continue
		}
		if closeErr != nil {
			readErrs = errors.Join(readErrs, fmt.Errorf("close %s: %w", name, closeErr))
			continue
		}
		if len(raw) > t3.ServiceArtifactTransportMaxBytes {
			// Oversize is a deterministic content state rather than a transient
			// read failure, so remove the transport copy. Truncating it would be
			// much worse than absence because reviewers could mistake a partial
			// diff or evidence JSON for the complete artifact.
			snapshots = append(snapshots, t3.ServiceArtifactSnapshot{Name: name, Present: false})
			readErrs = errors.Join(readErrs, fmt.Errorf("%s exceeds the %d byte transport limit", name, t3.ServiceArtifactTransportMaxBytes))
			continue
		}
		snapshots = append(snapshots, t3.ServiceArtifactSnapshot{Name: name, Data: raw, SourceModTime: info.ModTime(), Present: true})
	}
	return snapshots, readErrs
}

// replicateServiceTaskArtifacts publishes the fixed local artifact set through
// one already opened store. Returning both snapshot and replace errors matters:
// the caller records them in artifact-errors.jsonl, but the SQL write must not
// be skipped merely because another artifact in the same set was unreadable.
func replicateServiceTaskArtifacts(ctx context.Context, store *t3.ServiceArtifactStore, state, id string) error {
	snapshots, readErr := serviceArtifactSnapshots(state, id)
	if len(snapshots) == 0 {
		return readErr
	}
	replaceErr := store.Replace(ctx, id, snapshots)
	return errors.Join(readErr, replaceErr)
}

// replicateServiceTaskArtifactsAtConfig is the narrow publication path used by
// the per-run artifact hook. The hook runs in a workspace agent constructed
// before its owning Service exists, so it cannot capture the service object;
// opening the artifact-only store here avoids that circular construction. The
// expected fingerprint is checked first when available so a service-store
// rotation never lets an old worker publish drain artifacts into the
// replacement database. SQLite is skipped because single-host consoles read
// the original task files directly and duplicating large diffs into the local
// database would be pure overhead.
func replicateServiceTaskArtifactsAtConfig(ctx context.Context, state, id, expectedStoreFingerprint string) error {
	cfg, err := t3.LoadServiceStoreConfig(state)
	if err != nil {
		return err
	}
	if cfg.Backend == t3.ServiceStoreBackendSQLite {
		return nil
	}
	if expectedStoreFingerprint != "" && t3.ServiceStoreFingerprint(cfg, t3.ServiceStorePath(state)) != expectedStoreFingerprint {
		return errors.New("service store configuration changed while artifact transport was running")
	}
	store, err := t3.OpenServiceArtifactStore(ctx, cfg, t3.ServiceStorePath(state))
	if err != nil {
		return err
	}
	return errors.Join(replicateServiceTaskArtifacts(ctx, store, state, id), store.Close())
}

// replicateServiceTaskArtifactsThroughService publishes through the service's
// already opened backend generation. Scan paths have the service object and
// therefore must use this rather than reopening service-store.json: after a
// rotation, scans fail closed for new admission, while artifact replication
// must never become a hidden writer into the replacement database.
func replicateServiceTaskArtifactsThroughService(ctx context.Context, service *t3.Service, state, id string) error {
	snapshots, readErr := serviceArtifactSnapshots(state, id)
	if len(snapshots) == 0 {
		return readErr
	}
	replaceErr := service.ReplaceServiceArtifacts(ctx, id, snapshots)
	return errors.Join(readErr, replaceErr)
}

// replicateServiceArtifactsBestEffort records transport failure as artifact
// diagnostics, then retries once. The retry is not vanity: when the first
// failure was transient or was itself caused by reading an artifact, the second
// successful snapshot carries the artifact-errors.jsonl entry describing the
// first failure. Persistent SQL failure still cannot be visible through SQL,
// by definition, and remains a local diagnostic plus scan warning.
func replicateServiceArtifactsBestEffort(parent context.Context, state, id string, replicate func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(parent, serviceArtifactTransportTimeout)
	defer cancel()
	err := replicate(ctx)
	if err == nil {
		return nil
	}
	recordServiceArtifactError(state, id, "transport", err)
	retryCtx, retryCancel := context.WithTimeout(parent, serviceArtifactTransportTimeout)
	defer retryCancel()
	retryErr := replicate(retryCtx)
	// Preserve the first failure even when the retry succeeds: it is already
	// recorded in the diagnostic log and explains a gap in artifact freshness.
	// Joining the retry error keeps persistent replication failures visible to
	// scan warnings instead of being hidden by the best-effort hook contract.
	return errors.Join(err, retryErr)
}

const serviceArtifactTransportTimeout = 10 * time.Second

// transportArtifactsForTask is a small convenience used after service-side
// artifact generation. It is separate so tests can exercise the exact network
// backend gate without invoking a model.
func transportArtifactsForTask(ctx context.Context, state, id, expectedStoreFingerprint string) {
	_ = replicateServiceArtifactsBestEffort(ctx, state, id, func(ctx context.Context) error {
		return replicateServiceTaskArtifactsAtConfig(ctx, state, id, expectedStoreFingerprint)
	})
}

// transportArtifactsForTaskThroughService is the scan-time counterpart used
// when the service's already opened backend is available.
func transportArtifactsForTaskThroughService(ctx context.Context, service *t3.Service, state, id string) error {
	return replicateServiceArtifactsBestEffort(ctx, state, id, func(ctx context.Context) error {
		return replicateServiceTaskArtifactsThroughService(ctx, service, state, id)
	})
}

// serviceArtifactReplicationNeeded is the cheap freshness precheck used by
// frequent worker scans. It compares only fixed-file stat metadata with the
// replicated metadata, so a scan over many large patches does not rehash and
// rewrite unchanged bytes every two seconds. A strictly newer mtime, different
// size, missing replica, absent local file with an old same-publisher replica,
// non-regular file, or unreadable/corrupt metadata all require replication. Equal
// mtimes are compared with the exact source timestamp recorded at publication,
// not with the SQL row update time: mixing filesystem precision with the SQL
// publication clock would either rewrite unchanged artifacts forever or hide a
// legitimate same-size edit. This check is only an optimization, while readers
// still authenticate exact bytes with the SHA-256 metadata.
func serviceArtifactReplicationNeeded(ctx context.Context, state, id, publisher string, metadata func(context.Context, string, string) (t3.ServiceArtifactMeta, error)) (bool, error) {
	task, err := workspace.TaskDir(state, id)
	if err != nil {
		return false, err
	}
	root, err := os.OpenRoot(task)
	if err != nil {
		return false, err
	}
	defer root.Close()
	for _, name := range serviceTransportArtifactNames {
		info, statErr := root.Lstat(name)
		meta, metaErr := metadata(ctx, id, name)
		metaMissing := errors.Is(metaErr, t3.ErrServiceArtifactNotFound)
		if metaErr != nil && !metaMissing {
			// A corrupt or unreadable replica must be replaced even when local
			// stat data looks fresh; readers would otherwise keep failing on the
			// same damaged rows forever.
			return true, nil
		}
		if errors.Is(statErr, os.ErrNotExist) {
			// Only the domain that published a replica may tombstone it. Migration
			// transport is asynchronous, so absence in a new execution domain is not
			// evidence that the old domain's review history
			// vanished; a migration target may also legitimately wait for its checkout
			// package import before those files exist. Treating absence as deletion
			// would erase exactly the remote patch and evidence the operator still
			// needs to inspect.
			if !metaMissing && meta.Publisher == publisher {
				return true, nil
			}
			continue
		}
		if statErr != nil {
			return false, statErr
		}
		if !info.Mode().IsRegular() || metaMissing || info.Size() != meta.Bytes || !info.ModTime().Equal(meta.SourceModTime) {
			return true, nil
		}
	}
	return false, nil
}

// serviceArtifactTransportEnabled reports whether scan should spend time
// reading artifact files for SQL replication. SQLite remains local-file first;
// PostgreSQL/MySQL are the backends that make independent control planes and
// workers meaningful. The config object is passed by callers that already
// loaded it so a scan does not parse the protected file once per task.
func serviceArtifactTransportEnabled(backend string) bool {
	return backend == t3.ServiceStoreBackendPostgres || backend == t3.ServiceStoreBackendMySQL
}
