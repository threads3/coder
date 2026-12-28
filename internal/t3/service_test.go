package t3

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/threads3/threads3/agent"

	"github.com/threads3/threads3/log"
	"github.com/threads3/threads3/schema"
	"github.com/threads3/threads3/x/serve"
)

// TestLoadServiceStoreConfigValidation covers the protected operator-owned
// backend contract without opening a network connection. Network DSNs may be
// credentials, so validation errors must never quote their value.
func TestLoadServiceStoreConfigValidation(t *testing.T) {
	state := serviceTestRoot(t)
	if cfg, err := LoadServiceStoreConfig(state); err != nil || cfg.Backend != ServiceStoreBackendSQLite || cfg.DSN != "" {
		t.Fatalf("default config %+v err %v", cfg, err)
	}
	dir := ServiceDir(state)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := ServiceStoreConfigPath(state)
	const dsn = "postgres://user:secret@example.invalid/db"
	if err := os.WriteFile(path, []byte(`{"backend":"postgres","dsn":"`+dsn+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadServiceStoreConfig(state)
	if err != nil || cfg.Backend != ServiceStoreBackendPostgres || cfg.DSN != dsn {
		t.Fatalf("postgres config %+v err %v", cfg, err)
	}
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadServiceStoreConfig(state); err == nil || !strings.Contains(err.Error(), "group/other") || strings.Contains(err.Error(), "secret") {
		t.Fatalf("permissive config error %v", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(`{"backend":"sqlite","dsn":"`+dsn+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadServiceStoreConfig(state); err == nil || !strings.Contains(err.Error(), "must not contain a DSN") || strings.Contains(err.Error(), "secret") {
		t.Fatalf("sqlite dsn config error %v", err)
	}
	if err := os.WriteFile(path, []byte(`{"backend":"postgres","dsn":"`+dsn+`","extra":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadServiceStoreConfig(state); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("unknown field config error %v", err)
	}
}

// TestOpenServiceStoreForStateUsesExplicitSQLiteConfig proves the fixed
// service-store.json path is honored even when it selects the historical
// backend; this is the same loading path network backends use.
func TestOpenServiceStoreForStateUsesExplicitSQLiteConfig(t *testing.T) {
	state := serviceTestRoot(t)
	if err := os.MkdirAll(ServiceDir(state), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ServiceStoreConfigPath(state), []byte(`{"backend":"sqlite"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(ServiceDir(state), 0o755); err != nil {
		t.Fatal(err)
	}
	store, err := OpenServiceStoreForState(context.Background(), state)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(store.placementKey, "coder-exec-") {
		t.Fatalf("placement key %q", store.placementKey)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(ServiceStorePath(state)); err != nil {
		t.Fatalf("sqlite service database missing: %v", err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(ServiceDir(state))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm()&0o077 != 0 {
			t.Fatalf("service dir mode %v", info.Mode().Perm())
		}
	}
}

// TestServiceStoreEndpointIsNonSecretAndTargetSensitive proves the migration
// marker does not persist the password while still distinguishing the logical
// database targets that determine where unqualified schema tables live.
func TestServiceStoreEndpointIsNonSecretAndTargetSensitive(t *testing.T) {
	cfg := ServiceStoreConfig{Backend: ServiceStoreBackendPostgres, DSN: "postgres://user:secret-password@db.example.internal:5433/coder?search_path=agent"}
	first, err := ServiceStoreEndpoint(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(first, "secret-password") {
		t.Fatalf("endpoint leaked password: %q", first)
	}
	rotated, err := ServiceStoreEndpoint(ServiceStoreConfig{Backend: ServiceStoreBackendPostgres, DSN: "postgres://user:rotated-password@db.example.internal:5433/coder?search_path=agent"})
	if err != nil {
		t.Fatal(err)
	}
	if first != rotated {
		t.Fatalf("password-only rotation changed endpoint %q vs %q", first, rotated)
	}
	other, err := ServiceStoreEndpoint(ServiceStoreConfig{Backend: ServiceStoreBackendPostgres, DSN: "postgres://user:rotated-password@db.example.internal:5433/other?search_path=agent"})
	if err != nil {
		t.Fatal(err)
	}
	if first == other {
		t.Fatalf("different database produced same endpoint %q", first)
	}
}

func TestServiceStoreEndpointPostgreSQLOptionsAndTLS(t *testing.T) {
	endpoint := func(dsn string) string {
		t.Helper()
		got, err := ServiceStoreEndpoint(ServiceStoreConfig{Backend: ServiceStoreBackendPostgres, DSN: dsn})
		if err != nil {
			t.Fatalf("endpoint for %q: %v", dsn, err)
		}
		return got
	}
	plain := endpoint("postgres://user:password@db.example.internal/coder")
	for _, dsn := range []string{
		"postgres://user:password@db.example.internal/coder?sslmode=disable",
		"postgres://user:password@db.example.internal/coder?sslmode=verify-full",
		"postgres://user:password@db.example.internal/coder?sslmode=require",
		// Transport/TLS negotiation can create same-host fallback entries in pgx,
		// and unrelated server runtime options do not move the logical schema.
		"postgres://user:password@db.example.internal/coder?options=-c%20statement_timeout%3D1000",
	} {
		if got := endpoint(dsn); got != plain {
			t.Fatalf("credential/transport-only edit changed endpoint\nfirst %q\ngot   %q", plain, got)
		}
	}

	withoutSearchPath := plain
	for _, dsn := range []string{
		"postgres://user:password@db.example.internal/coder?options=-c%20search_path%3Dagent",
		"postgres://user:password@db.example.internal/coder?options=-csearch_path%3Dagent",
		"postgres://user:password@db.example.internal/coder?options=--search_path%3Dagent",
		"postgres://user:password@db.example.internal/coder?options=-c%20SEARCH_PATH%3Dagent",
		"postgres://user:password@db.example.internal/coder?options=-c%20search-path%3Dagent",
		"postgres://user:password@db.example.internal/coder?options=-csearch-path%3Dagent",
		"postgres://user:password@db.example.internal/coder?options=--search-path%3Dagent",
	} {
		got := endpoint(dsn)
		if got == withoutSearchPath {
			t.Fatalf("options search_path invisible in endpoint for %q: %q", dsn, got)
		}
		if want := endpoint("postgres://user:password@db.example.internal/coder?search_path=agent"); got != want {
			t.Fatalf("canonical options endpoint %q differs from direct endpoint %q", got, want)
		}
	}

	if got, want := endpoint("postgres://user:password@db.example.internal/coder?SEARCH_PATH=agent"), endpoint("postgres://user:password@db.example.internal/coder?search_path=agent"); got != want {
		t.Fatalf("case-insensitive direct search_path mismatch: got %q want %q", got, want)
	}
	if _, err := ServiceStoreEndpoint(ServiceStoreConfig{Backend: ServiceStoreBackendPostgres, DSN: "postgres://user:password@db.example.internal/coder?search_path=one&SEARCH_PATH=two"}); err == nil {
		t.Fatal("conflicting duplicate search_path spellings unexpectedly accepted")
	}
	// PostgreSQL options are not shell syntax: quote characters remain part of
	// the GUC value. Preserve them so a quoted schema search path canonicalizes
	// to the same value the server actually reports rather than to shell-stripped
	// text.
	quoted := endpoint("postgres://user:password@db.example.internal/coder?options=-c%20search_path%3D%27quoted%27")
	if want := endpoint("postgres://user:password@db.example.internal/coder?search_path=%27quoted%27"); quoted != want {
		t.Fatalf("quoted options search_path mismatch: got %q want %q", quoted, want)
	}

	// PostgreSQL startup parameters follow last-assignment-wins inside options,
	// while a direct search_path parameter has precedence over options. These
	// comparisons are what keep a genuine schema move fail-closed without
	// blocking password/TLS rotation on the same database.
	last := endpoint("postgres://user:password@db.example.internal/coder?options=-c%20search_path%3Done%20-c%20search_path%3Dtwo")
	if want := endpoint("postgres://user:password@db.example.internal/coder?search_path=two"); last != want {
		t.Fatalf("last options assignment mismatch: got %q want %q", last, want)
	}
	direct := endpoint("postgres://user:password@db.example.internal/coder?search_path=direct&options=-c%20search_path%3Doptions")
	if want := endpoint("postgres://user:password@db.example.internal/coder?search_path=direct"); direct != want {
		t.Fatalf("direct search_path precedence mismatch: got %q want %q", direct, want)
	}
}

// TestNetworkStoreOpenErrorRedactsQueryPassword reproduces pgx's valid-URL
// parse diagnostic for a query-string password. Startup prints backend errors
// to stderr, so the credential must not survive in that operational text.
func TestNetworkStoreOpenErrorRedactsQueryPassword(t *testing.T) {
	const secret = "secret-query-password"
	_, err := openServiceSQLBackend(context.Background(), ServiceStoreConfig{
		Backend: ServiceStoreBackendPostgres,
		DSN:     "postgres://example.invalid/db?password=" + secret + "&sslmode=bogus",
	}, "")
	if err == nil {
		t.Fatal("invalid postgres TLS mode unexpectedly succeeded")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("backend error leaked query password: %v", err)
	}
	if !strings.Contains(err.Error(), "redacted service store DSN") {
		t.Fatalf("backend error lacks redaction marker: %v", err)
	}
}

// TestOpenServiceStoreNetworkIntegration is an opt-in smoke test for the two
// network backends. Offline CI skips it because operator credentials and a
// database server are intentionally not part of the standard test contract;
// threads3's own integration suites cover the deeper store behavior.
func mustServiceMigrationRevisionForTest(t *testing.T, store *ServiceStore, ctx context.Context, task string) int64 {
	t.Helper()
	migration, err := store.ServiceMigration(ctx, task)
	if err != nil {
		t.Fatal(err)
	}
	return migration.Revision
}

func TestOpenServiceStoreNetworkIntegration(t *testing.T) {
	t.Setenv("CODER_MODEL_LOGS", "on")
	for _, tc := range []struct {
		name   string
		env    string
		driver string
	}{
		{name: "postgres", env: "CODER_TEST_POSTGRES_DSN", driver: ServiceStoreBackendPostgres},
		{name: "mysql", env: "CODER_TEST_MYSQL_DSN", driver: ServiceStoreBackendMySQL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dsn := os.Getenv(tc.env)
			if dsn == "" {
				t.Skip(tc.env + " is not set")
			}
			ctx := context.Background()
			store, err := openConfiguredServiceStore(ctx, ServiceStoreConfig{Backend: tc.driver, DSN: dsn}, "", t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			thread := ServiceThreadID(fmt.Sprintf("task-smoke-%d", time.Now().UnixNano()))
			handle, err := store.Threads.Create(ctx, log.Header{ID: thread})
			if err != nil {
				t.Fatal(err)
			}
			entry, err := log.Message.New(schema.Message{Role: schema.RoleUser, Content: []schema.Block{{Type: schema.BlockText, Text: "hello"}}})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := handle.Append(ctx, entry); err != nil {
				t.Fatal(err)
			}
			entries, err := handle.Read(ctx, 0, 0)
			if err != nil || len(entries) != 1 {
				t.Fatalf("network thread entries len=%d err=%v", len(entries), err)
			}
			if err := handle.Close(); err != nil {
				t.Fatal(err)
			}
			task := serve.Task{ID: fmt.Sprintf("run-network-store-smoke-%d", time.Now().UnixNano()), Agent: "task-smoke", Thread: thread, Placement: store.placementKey, Input: agent.Prompt("hello")}
			if err := store.Queue.Enqueue(ctx, task); err != nil {
				t.Fatal(err)
			}
			wait, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			lease, err := store.Queue.Dequeue(wait)
			if err != nil {
				t.Fatal(err)
			}
			if got := lease.Task(); got.ID != task.ID || got.Placement != store.placementKey {
				t.Fatalf("network queue task %+v", got)
			}
			if err := lease.Done(ctx); err != nil {
				t.Fatal(err)
			}
			// Chat-first input admission is product-owned SQL beside the queue.
			// Exercise sequence allocation, exact-collation lookups, claim CAS and
			// terminal projection here because placeholder expansion and MySQL
			// collation behavior differ materially from SQLite.
			messageTask := fmt.Sprintf("task-message-smoke-%d", time.Now().UnixNano())
			checkNetworkModelLogs(t, store, messageTask, thread)
			firstMessage, err := store.messages.CreateOperatorMessage(ctx, messageTask, thread, "wrapped first", "first")
			if err != nil {
				t.Fatal(err)
			}
			secondMessage, err := store.messages.CreateOperatorMessage(ctx, messageTask, thread, "wrapped second", "second")
			if err != nil {
				t.Fatal(err)
			}
			if secondMessage.Sequence <= firstMessage.Sequence {
				t.Fatalf("network operator message sequence first=%d second=%d", firstMessage.Sequence, secondMessage.Sequence)
			}
			messageRows, err := store.messages.OperatorMessagesForTask(ctx, messageTask, 10)
			if err != nil {
				t.Fatal(err)
			}
			if len(messageRows) != 2 || messageRows[0].ID != firstMessage.ID || messageRows[1].ID != secondMessage.ID {
				t.Fatalf("network operator message order %+v", messageRows)
			}
			openingRows, err := store.messages.OpeningOperatorPrompts(ctx, []string{messageTask})
			if err != nil {
				t.Fatal(err)
			}
			seenOpening := false
			for _, row := range openingRows {
				if row.Task == messageTask {
					seenOpening = row.OperatorPrompt == "first"
				}
			}
			if !seenOpening {
				t.Fatalf("network opening operator prompts %+v", openingRows)
			}
			admittable, err := store.messages.AdmittableOperatorMessages(ctx, 20)
			if err != nil {
				t.Fatal(err)
			}
			seenAdmittable := false
			for _, row := range admittable {
				seenAdmittable = seenAdmittable || row.ID == firstMessage.ID
			}
			if !seenAdmittable {
				t.Fatalf("first network operator message not admittable: %+v", admittable)
			}
			if err := store.messages.ClaimOperatorMessage(ctx, firstMessage, "worker-network-smoke", time.Second); err != nil {
				t.Fatal(err)
			}
			if err := store.messages.MarkOperatorMessageAdmitted(ctx, firstMessage.ID, "worker-network-smoke", task.ID); err != nil {
				t.Fatal(err)
			}
			// Queued editing uses the same exact-collation compare-and-swap as
			// cancellation. Exercise it before cancellation on every network
			// backend because placeholder numbering and MySQL binary collation
			// are materially different from SQLite.
			if err := store.messages.UpdateQueuedOperatorMessage(ctx, messageTask, secondMessage.ID, "wrapped second", "second", "wrapped second edited", "second edited"); err != nil {
				t.Fatal(err)
			}
			editedMessage, err := store.messages.OperatorMessage(ctx, secondMessage.ID)
			if err != nil {
				t.Fatal(err)
			}
			if editedMessage.Prompt != "wrapped second edited" || editedMessage.OperatorPrompt != "second edited" || editedMessage.Sequence != secondMessage.Sequence {
				t.Fatalf("network edited operator message %+v", editedMessage)
			}
			// Cancellation is terminal only while the row is still queued and has
			// never crossed the uncertain queue-publication boundary. Smoke the
			// exact-collation compare-and-swap and attempt-count guard on every
			// network backend; an admitted row such as firstMessage must remain
			// untouched by it.
			if err := store.messages.CancelQueuedOperatorMessage(ctx, messageTask, secondMessage.ID); err != nil {
				t.Fatal(err)
			}
			cancelledMessage, err := store.messages.OperatorMessage(ctx, secondMessage.ID)
			if err != nil {
				t.Fatal(err)
			}
			if cancelledMessage.State != ServiceOperatorMessageCancelled {
				t.Fatalf("network cancelled operator message %+v", cancelledMessage)
			}
			thirdMessage, err := store.messages.CreateOperatorMessage(ctx, messageTask, thread, "wrapped third", "third")
			if err != nil {
				t.Fatal(err)
			}
			if err := store.messages.ClaimOperatorMessage(ctx, thirdMessage, "worker-network-smoke", time.Second); err != nil {
				t.Fatal(err)
			}
			if err := store.messages.ReleaseOperatorMessageClaim(ctx, thirdMessage.ID, "worker-network-smoke", "publication outcome unknown", 0); err != nil {
				t.Fatal(err)
			}
			if err := store.messages.CancelQueuedOperatorMessage(ctx, messageTask, thirdMessage.ID); !errors.Is(err, ErrServiceOperatorMessageConflict) {
				t.Fatalf("network requeued cancellation err=%v", err)
			}
			if err := store.messages.UpdateQueuedOperatorMessage(ctx, messageTask, thirdMessage.ID, "wrapped third", "third", "wrapped too late", "too late"); !errors.Is(err, ErrServiceOperatorMessageConflict) {
				t.Fatalf("network requeued edit err=%v", err)
			}
			// The release above intentionally exercises the outcome-unknown
			// publication state, but the smoke database is a shared long-lived
			// service rather than a fresh schema for every process. Drive that
			// row to a terminal admitted state after the cancellation assertion
			// so repeated local smoke runs cannot accumulate an artificial
			// admission backlog and starve the bounded admissibility query.
			if err := store.messages.ClaimOperatorMessage(ctx, thirdMessage, "worker-network-smoke", time.Second); err != nil {
				t.Fatal(err)
			}
			if err := store.messages.MarkOperatorMessageAdmitted(ctx, thirdMessage.ID, "worker-network-smoke", task.ID); err != nil {
				t.Fatal(err)
			}
			// Branch snapshot indexing is likewise product-owned SQL. Exercise
			// insert/replace, exact task collation and the bounded newest-first
			// projection on network dialects because its MySQL equality clause
			// deliberately duplicates parameters and PostgreSQL uses numbered
			// placeholders.
			snapshotTask := fmt.Sprintf("task-snapshot-smoke-%d", time.Now().UnixNano())
			snapshotBoundary := fmt.Sprintf("boundary-%d", time.Now().UnixNano())
			snapshotRow := ServiceTurnSnapshot{Task: snapshotTask, Thread: thread, BoundaryEntry: snapshotBoundary, Checkpoint: "0123456789abcdef01234567"}
			if err := store.turnSnapshots.Record(ctx, snapshotRow); err != nil {
				t.Fatal(err)
			}
			gotSnapshot, err := store.turnSnapshots.Lookup(ctx, snapshotTask, snapshotBoundary)
			if err != nil {
				t.Fatal(err)
			}
			if gotSnapshot.Thread != thread || gotSnapshot.Checkpoint != snapshotRow.Checkpoint || gotSnapshot.Error != "" {
				t.Fatalf("network turn snapshot %+v", gotSnapshot)
			}
			snapshotRows, err := store.turnSnapshots.List(ctx, snapshotTask, 4)
			if err != nil || len(snapshotRows) != 1 {
				t.Fatalf("network turn snapshot list rows=%+v err=%v", snapshotRows, err)
			}
			snapshotIDs, err := store.turnSnapshots.CheckpointIDs(ctx, snapshotTask, 4)
			if err != nil || len(snapshotIDs) != 1 || snapshotIDs[0] != snapshotRow.Checkpoint {
				t.Fatalf("network turn snapshot checkpoint ids=%+v err=%v", snapshotIDs, err)
			}
			if _, err := store.turnSnapshots.Lookup(ctx, strings.ToUpper(snapshotTask), snapshotBoundary); !errors.Is(err, ErrServiceTurnSnapshotNotFound) {
				t.Fatalf("network turn snapshot case-folded lookup err=%v", err)
			}

			// Branch provisioning reuses the same SQL coordination table but has
			// two dialect-sensitive edges ordinary intake does not: retargeting a
			// failed deterministic row writes target_placement inside the retry
			// compare-and-swap, and successful completion deliberately has no first
			// run ID. Smoke both on network backends instead of only proving SQLite.
			branchTask := fmt.Sprintf("task-branch-provision-smoke-%d", time.Now().UnixNano())
			branchSpec := ServiceProvisionSpec{
				Version:             1,
				SourceKind:          ServiceProvisionSourceBranch,
				Source:              snapshotTask,
				BranchBoundaryEntry: snapshotBoundary,
				BranchCheckpoint:    snapshotRow.Checkpoint,
				BranchSourceThread:  thread,
			}
			branchProvision, err := store.provisions.Start(ctx, branchTask, "coder-exec-network-old", branchSpec)
			if err != nil {
				t.Fatal(err)
			}
			branchClaim, branchClaimed, err := store.provisions.Claim(ctx, branchTask, "worker-network-smoke", branchProvision.Revision)
			if err != nil || !branchClaimed {
				t.Fatalf("network branch provision claim claimed=%v err=%v", branchClaimed, err)
			}
			if _, err := store.provisions.Fail(ctx, branchTask, "worker-network-smoke", branchClaim.Revision, errors.New("network branch failure")); err != nil {
				t.Fatal(err)
			}
			branchRetry, err := store.provisions.RetryToTarget(ctx, branchTask, store.placementKey)
			if err != nil {
				t.Fatal(err)
			}
			if branchRetry.State != ServiceProvisionPending || branchRetry.TargetPlacement != store.placementKey {
				t.Fatalf("network retargeted branch provision %+v", branchRetry)
			}
			branchClaim, branchClaimed, err = store.provisions.Claim(ctx, branchTask, "worker-network-smoke", branchRetry.Revision)
			if err != nil || !branchClaimed {
				t.Fatalf("network retargeted branch claim claimed=%v err=%v", branchClaimed, err)
			}
			branchCompleted, err := store.provisions.Complete(ctx, branchTask, "worker-network-smoke", "", "network warning", branchClaim.Revision)
			if err != nil {
				t.Fatal(err)
			}
			if branchCompleted.State != ServiceProvisionCompleted || branchCompleted.RunID != "" || branchCompleted.Warning != "network warning" {
				t.Fatalf("network completed branch provision %+v", branchCompleted)
			}

			// Artifact transport is product-owned SQL beside the queue. Exercise a
			// multi-chunk binary payload here because SQLite unit tests cannot catch
			// PostgreSQL BYTEA/MySQL LONGBLOB driver and placeholder differences.
			artifactTask := fmt.Sprintf("task-artifact-smoke-%d", time.Now().UnixNano())
			artifactBytes := bytes.Repeat([]byte{0, 1, 2, 3, 255}, serviceArtifactChunkBytes/5+101)
			if err := store.ReplaceServiceArtifacts(ctx, artifactTask, []ServiceArtifactSnapshot{{Name: "patch.diff", Data: artifactBytes, Present: true}}); err != nil {
				t.Fatal(err)
			}
			artifact, err := store.ReadServiceArtifact(ctx, artifactTask, "patch.diff")
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(artifact.Data, artifactBytes) || artifact.Meta.Chunks < 2 {
				t.Fatalf("network artifact replica len=%d chunks=%d", len(artifact.Data), artifact.Meta.Chunks)
			}
			// Worker discovery is the cross-machine piece layered on the shared
			// backend, so smoke it here too rather than only in SQLite unit tests.
			// The small metadata object must round-trip byte-exactly; it is how
			// coder carries canonical thread identity without teaching x/serve
			// product semantics.
			heartbeatQueue := store.Queue.(interface {
				HeartbeatWorker(context.Context, string, serve.SQLWorkerHeartbeat) error
				ListWorkers(context.Context) ([]serve.SQLWorkerDirectoryEntry, error)
				RemoveWorker(context.Context, string) error
			})
			metadata := json.RawMessage(`{"thread":"` + thread + `"}`)
			if err := heartbeatQueue.HeartbeatWorker(ctx, "worker-network-smoke", serve.SQLWorkerHeartbeat{
				Placements: []string{store.placementKey},
				Agents:     []serve.SQLWorkerAgent{{Name: "task-smoke", Placement: store.placementKey, Metadata: metadata}},
			}); err != nil {
				t.Fatal(err)
			}
			workers, err := heartbeatQueue.ListWorkers(ctx)
			if err != nil {
				t.Fatal(err)
			}
			seen := false
			for _, worker := range workers {
				if worker.ID != "worker-network-smoke" {
					continue
				}
				seen = true
				if len(worker.Agents) != 1 || string(worker.Agents[0].Metadata) != string(metadata) {
					t.Fatalf("network worker heartbeat %+v", worker)
				}
			}
			if !seen {
				t.Fatalf("network worker heartbeat missing: %+v", workers)
			}
			if err := heartbeatQueue.RemoveWorker(ctx, "worker-network-smoke"); err != nil {
				t.Fatal(err)
			}
			// Migration coordination and placement tombstones are likewise
			// product-owned SQL. Exercise one owned export transition and one exact
			// placement lookup because MySQL identifier collation/placeholder
			// expansion differs materially from SQLite even when the state machine
			// itself is backend-independent.
			migrationTask := fmt.Sprintf("task-migration-smoke-%d", time.Now().UnixNano())
			if _, err := store.StartServiceMigration(ctx, migrationTask, store.placementKey, "coder-exec-target-smoke"); err != nil {
				t.Fatal(err)
			}
			if _, err := store.ActivateServiceMigration(ctx, migrationTask); err != nil {
				t.Fatal(err)
			}
			if _, claimed, err := store.ClaimServiceMigration(ctx, migrationTask, ServiceMigrationExport, "worker-network-smoke", mustServiceMigrationRevisionForTest(t, store, ctx, migrationTask)); err != nil || !claimed {
				t.Fatalf("network migration claim claimed=%v err=%v", claimed, err)
			}
			if err := store.RenewServiceMigrationClaim(ctx, migrationTask, "worker-network-smoke", ServiceMigrationExporting); err != nil {
				t.Fatalf("network migration renewal: %v", err)
			}
			if _, err := store.CompleteServiceMigrationExport(ctx, migrationTask, "worker-network-smoke", "migration-smoke.pkg", "0123456789abcdef01234567"); err != nil {
				t.Fatal(err)
			}
			if _, claimed, err := store.ClaimServiceMigration(ctx, migrationTask, ServiceMigrationExported, "worker-network-smoke", mustServiceMigrationRevisionForTest(t, store, ctx, migrationTask)); err != nil || !claimed {
				t.Fatalf("network migration import claim claimed=%v err=%v", claimed, err)
			}
			if _, err := store.RecordServiceMigrationImportSafety(ctx, migrationTask, "worker-network-smoke", "0123456789abcdef01234568"); err != nil {
				t.Fatal(err)
			}
			if _, err := store.CompleteServiceMigrationImport(ctx, migrationTask, "worker-network-smoke", "0123456789abcdef01234568"); err != nil {
				t.Fatal(err)
			}
			if _, err := store.CompleteServiceMigration(ctx, migrationTask); err != nil {
				t.Fatal(err)
			}
			// Remote provisioning uses a separate product-owned coordination table.
			// Exercise its exact-collation lookup, JSON spec round trip, ownership
			// renewal and terminal compare-and-swap on both network dialects; SQLite
			// alone cannot catch placeholder or MySQL collation mistakes in these
			// hand-written queries.
			provisionTask := fmt.Sprintf("task-provision-smoke-%d", time.Now().UnixNano())
			spec := ServiceProvisionSpec{Version: 1, SourceKind: ServiceProvisionSourceClone, Source: "https://example.invalid/owner/repo.git", Prompt: "provision 网络 smoke", Model: "openai:test", ApprovalMode: "ask"}
			started, err := store.StartServiceProvision(ctx, provisionTask, store.placementKey, spec)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.serviceProvisionDatabaseTime(ctx); err != nil {
				t.Fatalf("network provision database clock: %v", err)
			}
			pending, err := store.ListPendingServiceProvisionsForPlacement(ctx, store.placementKey, 8)
			if err != nil {
				t.Fatal(err)
			}
			seenPending := false
			for _, row := range pending {
				if row.Task == provisionTask && row.Spec.Prompt == spec.Prompt {
					seenPending = true
				}
			}
			if !seenPending {
				t.Fatalf("network pending provisions %+v", pending)
			}
			claimed, ok, err := store.ClaimServiceProvision(ctx, provisionTask, "worker-network-smoke", started.Revision)
			if err != nil || !ok {
				t.Fatalf("network provision claim claimed=%v err=%v", ok, err)
			}
			if err := store.RenewServiceProvisionClaim(ctx, provisionTask, "worker-network-smoke"); err != nil {
				t.Fatalf("network provision renewal: %v", err)
			}
			completedProvision, err := store.CompleteServiceProvision(ctx, provisionTask, "worker-network-smoke", "run-provision-smoke", "checkpoint warning", claimed.Revision)
			if err != nil || completedProvision.State != ServiceProvisionCompleted || completedProvision.Warning != "checkpoint warning" {
				t.Fatalf("network provision completion %+v err=%v", completedProvision, err)
			}
			// Hosted issue polling adds two more product-owned tables. Exercise the
			// exact primary-key lookup, JSON template round trip, atomic issue dedupe
			// insertion, and duplicate no-op on both network dialects; these queries
			// use MySQL's binary collation expansion and PostgreSQL placeholder
			// rebinding paths that SQLite cannot fully validate.
			suffix := fmt.Sprintf("%d", time.Now().UnixNano())
			watch := ServiceIssueWatch{
				ID: "watch-network-smoke-" + suffix, State: ServiceIssueWatchEnabled,
				Owner: "threads3", Repo: "coder", Label: "coder",
				TargetPlacement: store.placementKey,
				Template:        ServiceProvisionSpec{Version: 1, SourceKind: ServiceProvisionSourceClone, Source: "https://github.com/threads3/coder.git", Model: "openai:test", ApprovalMode: "ask"},
			}
			createdWatch, err := store.CreateServiceIssueWatch(ctx, watch)
			if err != nil {
				t.Fatal(err)
			}
			watch = createdWatch
			if err := store.RecordServiceIssueWatchPoll(ctx, watch.ID, errors.New("network smoke")); err != nil {
				t.Fatal(err)
			}
			issueNumber := int(time.Now().UnixNano()%2000000000 + 1)
			issueTask := "task-issue-smoke-" + suffix
			issueSpec := spec
			issueSpec.Prompt = "issue 网络 smoke"
			issueSpec.IssueURL = fmt.Sprintf("https://github.com/threads3/coder/issues/%d", issueNumber)
			issueSpec.IssueRepository = "threads3/coder"
			issueSpec.IssueNumber = issueNumber
			intake := ServiceIssueIntake{
				Key: ServiceIssueIntakeKey(int64(issueNumber) + 10000000), Owner: "threads3", Repo: "coder", Number: issueNumber, IssueID: int64(issueNumber) + 10000000,
				WatchID: watch.ID, WatchRevision: watch.Revision, Task: issueTask, IssueURL: issueSpec.IssueURL, IssueTitle: "network smoke",
			}
			if _, created, err := store.StartServiceProvisionForIssue(ctx, issueTask, store.placementKey, issueSpec, intake); err != nil || !created {
				t.Fatalf("network issue admission created=%v err=%v", created, err)
			}
			duplicateIntake := intake
			duplicateIntake.Task = issueTask + "-duplicate"
			if _, created, err := store.StartServiceProvisionForIssue(ctx, duplicateIntake.Task, store.placementKey, issueSpec, duplicateIntake); err != nil || created {
				t.Fatalf("network duplicate issue admission created=%v err=%v", created, err)
			}

			// Restarting a terminal row exercises the update-shaped start path
			// rather than only initial INSERT; cancellation then covers the
			// non-worker control transition on both network dialects.
			if _, err := store.StartServiceMigration(ctx, migrationTask, store.placementKey, "coder-exec-target-smoke"); err != nil {
				t.Fatal(err)
			}
			if _, err := store.CancelServiceMigration(ctx, migrationTask); err != nil {
				t.Fatal(err)
			}
			if _, err := store.CompleteCancelledServiceMigration(ctx, migrationTask); err != nil {
				t.Fatal(err)
			}
			// Unlock recovery adds a second worker-claimed write path on top of the
			// ordinary cancellation handshake. Exercise the exact dialect-specific
			// compare-and-swap sequence here: post-mutation failure, operator unlock,
			// target claim/renewal, completion into cancelling, and terminal cancel.
			if _, err := store.StartServiceMigration(ctx, migrationTask, store.placementKey, "coder-exec-target-smoke"); err != nil {
				t.Fatal(err)
			}
			if _, err := store.ActivateServiceMigration(ctx, migrationTask); err != nil {
				t.Fatal(err)
			}
			if _, claimed, err := store.ClaimServiceMigration(ctx, migrationTask, ServiceMigrationExport, "worker-network-smoke", mustServiceMigrationRevisionForTest(t, store, ctx, migrationTask)); err != nil || !claimed {
				t.Fatalf("network unlock export claim claimed=%v err=%v", claimed, err)
			}
			if _, err := store.CompleteServiceMigrationExport(ctx, migrationTask, "worker-network-smoke", "migration-unlock-smoke.pkg", "0123456789abcdef01234569"); err != nil {
				t.Fatal(err)
			}
			if _, claimed, err := store.ClaimServiceMigration(ctx, migrationTask, ServiceMigrationExported, "worker-network-smoke", mustServiceMigrationRevisionForTest(t, store, ctx, migrationTask)); err != nil || !claimed {
				t.Fatalf("network unlock import claim claimed=%v err=%v", claimed, err)
			}
			if _, err := store.RecordServiceMigrationImportSafety(ctx, migrationTask, "worker-network-smoke", "0123456789abcdef01234570"); err != nil {
				t.Fatal(err)
			}
			if _, err := store.FailServiceMigration(ctx, migrationTask, "worker-network-smoke", errors.New("post-mutation network smoke failure")); err != nil {
				t.Fatal(err)
			}
			if _, err := store.RequestServiceMigrationUnlock(ctx, migrationTask); err != nil {
				t.Fatal(err)
			}
			if _, claimed, err := store.ClaimServiceMigration(ctx, migrationTask, ServiceMigrationUnlock, "worker-network-smoke", mustServiceMigrationRevisionForTest(t, store, ctx, migrationTask)); err != nil || !claimed {
				t.Fatalf("network unlock claim claimed=%v err=%v", claimed, err)
			}
			if err := store.RenewServiceMigrationClaim(ctx, migrationTask, "worker-network-smoke", ServiceMigrationUnlocking); err != nil {
				t.Fatalf("network unlock renewal: %v", err)
			}
			if _, err := store.CompleteServiceMigrationUnlock(ctx, migrationTask, "worker-network-smoke"); err != nil {
				t.Fatal(err)
			}
			if _, err := store.CompleteCancelledServiceMigration(ctx, migrationTask); err != nil {
				t.Fatal(err)
			}
			if err := store.DecommissionServicePlacement(ctx, "coder-exec-retired-smoke"); err != nil {
				t.Fatal(err)
			}
			retired, err := store.ServicePlacementDecommissioned(ctx, "coder-exec-retired-smoke")
			if err != nil || !retired {
				t.Fatalf("network placement decommission lookup=%v err=%v", retired, err)
			}
		})
	}
}

// TestServiceRejectsChangedStoreFingerprint reproduces the split-brain hazard
// of editing service-store.json while a long-lived service still holds the old
// pool: registration of not-yet-registered workspaces must fail closed rather
// than attach new records to the process-old database. Already admitted rows
// drain through that old database; new admissions are rejected at HTTP edges.
func TestServiceRejectsChangedStoreFingerprint(t *testing.T) {
	path := filepath.Join(serviceTestRoot(t), "sessions", "service", "coder.db")
	store, err := OpenServiceStore(path)
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(ServiceConfig{Store: store, DisableWorkers: true, Token: "test-token"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	lockFn := func(context.Context) (func() error, error) {
		return func() error { return nil }, nil
	}
	cfg := ServiceStoreConfig{Backend: ServiceStoreBackendSQLite}
	changed := Config{Workdir: t.TempDir(), ExpectedServiceStoreFingerprint: ServiceStoreFingerprint(cfg, filepath.Join(t.TempDir(), "other.db"))}
	err = service.RegisterWorkspace(ServiceWorkspace{Name: "task-changed-store", Config: changed, Lock: lockFn})
	if err == nil || !strings.Contains(err.Error(), "configuration changed") || strings.Contains(err.Error(), store.fingerprint) {
		t.Fatalf("changed fingerprint registration error %v", err)
	}
	matching := Config{Workdir: t.TempDir(), ExpectedServiceStoreFingerprint: ServiceStoreFingerprint(cfg, path)}
	if err := service.RegisterWorkspace(ServiceWorkspace{Name: "task-matching-store", Config: matching, Lock: lockFn}); err != nil {
		t.Fatal(err)
	}
}

// TestWorkspaceFactoryDrainsAdmittedRowsAfterRotation reproduces the terminal
// queue-loss case from credential rotation: x/serve invokes build only after a
// row has already been admitted to this process's old backend. That row must
// execute through the same old store instead of becoming a terminal failure
// that deletes durable work. New admissions and registrations remain guarded.
func TestWorkspaceFactoryDrainsAdmittedRowsAfterRotation(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "fixture")
	path := filepath.Join(serviceTestRoot(t), "sessions", "service", "coder.db")
	store, err := OpenServiceStore(path)
	if err != nil {
		t.Fatal(err)
	}
	lockFn := func(context.Context) (func() error, error) {
		return func() error { return nil }, nil
	}
	original := Config{
		Workdir: t.TempDir(), ConfigDir: t.TempDir(), Model: "openai:fixture", ApprovalMode: "auto",
		ExpectedServiceStoreFingerprint: ServiceStoreFingerprint(ServiceStoreConfig{Backend: ServiceStoreBackendSQLite}, path),
	}
	reloaded := original
	reloaded.ExpectedServiceStoreFingerprint = ServiceStoreFingerprint(ServiceStoreConfig{Backend: ServiceStoreBackendSQLite}, filepath.Join(t.TempDir(), "rotated.db"))
	service, err := NewService(ServiceConfig{Store: store, DisableWorkers: true, Token: "test-token"}, []ServiceWorkspace{{
		Name: "task-rotation-drain", Config: original, Lock: lockFn,
		Reload: func(context.Context) (Config, error) { return reloaded, nil },
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	if len(service.factories) != 1 {
		t.Fatalf("factories %d", len(service.factories))
	}
	built, err := service.factories[0].build(t.Context())
	if err != nil {
		t.Fatalf("already-admitted row did not drain on the process store: %v", err)
	}
	if built == nil {
		t.Fatal("factory returned no workspace agent")
	}
}

// TestStoreRotationBlocksFrameworkAdmission proves the complementary half of
// drain-and-restart rotation semantics: after the protected config no longer
// matches this process's open pool, new durable HTTP writes fail closed while
// reads and DELETE cancellation remain available for draining existing work.
func TestStoreRotationBlocksFrameworkAdmission(t *testing.T) {
	store, err := OpenServiceStore(filepath.Join(serviceTestRoot(t), "sessions", "service", "coder.db"))
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(ServiceConfig{Store: store, DisableWorkers: true, Token: "test-token", CurrentStoreFingerprint: func() (string, error) {
		return "rotated", nil
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	if _, err := service.EnqueuePrompt(t.Context(), "task-rotated", ServiceThreadID("task-rotated"), "new work"); !errors.Is(err, ErrServiceStoreConfigChanged) {
		t.Fatalf("direct admission after rotation error = %v", err)
	}
	api := httptest.NewServer(service.Handler())
	defer api.Close()

	post, err := http.NewRequestWithContext(t.Context(), "POST", api.URL+"/v1/threads", strings.NewReader(`{"agent":"missing"}`))
	if err != nil {
		t.Fatal(err)
	}
	post.Header.Set("Authorization", "Bearer test-token")
	resp, err := api.Client().Do(post)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("rotated thread admission status = %d", resp.StatusCode)
	}

	unauthenticated, err := http.NewRequestWithContext(t.Context(), "POST", api.URL+"/v1/threads", strings.NewReader(`{"agent":"missing"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp, err = api.Client().Do(unauthenticated)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated rotation probe status = %d", resp.StatusCode)
	}

	get, err := http.NewRequestWithContext(t.Context(), "GET", api.URL+"/v1/agents", nil)
	if err != nil {
		t.Fatal(err)
	}
	get.Header.Set("Authorization", "Bearer test-token")
	resp, err = api.Client().Do(get)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("read after rotation status = %d", resp.StatusCode)
	}
}

// TestProductionStoreFingerprintReloadMatchesOpenStore guards the small but
// important SQLite canonicalization contract behind the production rotation
// hook: an unchanged default configuration must compare equal after the store
// open has materialized and canonicalized its protected directory.
func TestProductionStoreFingerprintReloadMatchesOpenStore(t *testing.T) {
	state := serviceTestRoot(t)
	store, err := OpenServiceStoreForState(t.Context(), state)
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(ServiceConfig{Store: store, DisableWorkers: true, Token: "test-token", CurrentStoreFingerprint: func() (string, error) {
		cfg, err := LoadServiceStoreConfig(state)
		if err != nil {
			return "", err
		}
		return ServiceStoreFingerprint(cfg, ServiceStorePath(state)), nil
	}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	if err := service.CheckStoreConfigCurrent(); err != nil {
		t.Fatalf("unchanged sqlite service store reported rotation: %v", err)
	}
}

// TestServicePlacementScopesWorkspaceAdmission proves the product boundary
// behind workspace-aware queue placement: rows for another execution domain
// stay invisible, while every workspace admitted by this control plane carries
// the stable local domain key and remains visible without a per-workspace
// filter update. Using one domain key is deliberate because coder workers scan
// the same operator inventory; per-workspace keys would add unbounded filter
// cardinality without adding a capability distinction inside that scan domain.
func TestServicePlacementScopesWorkspaceAdmission(t *testing.T) {
	ctx := context.Background()
	store, err := OpenServiceStore(filepath.Join(serviceTestRoot(t), "sessions", "service", "coder.db"))
	if err != nil {
		t.Fatal(err)
	}
	lockFn := func(context.Context) (func() error, error) {
		return func() error { return nil }, nil
	}
	workspaceA := ServiceWorkspace{Name: "task-a", Config: Config{Workdir: t.TempDir()}, Lock: lockFn}
	service, err := NewService(ServiceConfig{Store: store, DisableWorkers: true, Token: "test-token"}, []ServiceWorkspace{workspaceA})
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()

	foreign := serve.Task{
		ID: "run-foreign-placement", Agent: "task-foreign", Thread: ServiceThreadID("task-foreign"),
		Placement: "coder-exec-" + strings.Repeat("f", 64), Input: agent.Prompt("foreign"),
	}
	if err := store.Queue.Enqueue(ctx, foreign); err != nil {
		t.Fatal(err)
	}
	wait, cancel := context.WithTimeout(ctx, 60*time.Millisecond)
	if _, err := store.Queue.Dequeue(wait); !errors.Is(err, context.DeadlineExceeded) {
		cancel()
		t.Fatalf("foreign execution-domain visibility error %v", err)
	}
	cancel()

	// Admission must copy the registered execution-domain key rather than
	// letting work through as legacy unconstrained queue state.
	admittedID, err := service.EnqueuePrompt(ctx, "task-a", ServiceThreadID("task-a"), "hello")
	if err != nil {
		t.Fatal(err)
	}
	wait, cancel = context.WithTimeout(ctx, time.Second)
	defer cancel()
	lease, err := store.Queue.Dequeue(wait)
	if err != nil {
		t.Fatalf("local execution-domain row was not visible: %v", err)
	}
	if got := lease.Task(); got.ID != admittedID || got.Placement != store.placementKey {
		t.Fatalf("admitted workspace lease %+v, want id %q placement %q", got, admittedID, store.placementKey)
	}
	if err := lease.Done(ctx); err != nil {
		t.Fatal(err)
	}

	// Dynamic scan/intake registers additional workspaces in the same scan
	// domain. They intentionally share that domain key, so adding a task never
	// changes SQL filter cardinality or competes with already queued work for
	// one of a bounded number of placement slots.
	if err := service.RegisterWorkspace(ServiceWorkspace{Name: "task-b", Config: Config{Workdir: t.TempDir()}, Lock: lockFn}); err != nil {
		t.Fatal(err)
	}
	admittedID, err = service.EnqueuePrompt(ctx, "task-b", ServiceThreadID("task-b"), "hello again")
	if err != nil {
		t.Fatal(err)
	}
	lease, err = store.Queue.Dequeue(wait)
	if err != nil {
		t.Fatal(err)
	}
	if got := lease.Task(); got.ID != admittedID || got.Placement != store.placementKey {
		t.Fatalf("dynamic workspace lease %+v, want id %q placement %q", got, admittedID, store.placementKey)
	}
	if err := lease.Done(ctx); err != nil {
		t.Fatal(err)
	}
}

// TestServicePlacementHostIsStableAndFailClosed covers the local execution
// identity that makes placement keys meaningful across process restarts. The
// random file must be stable for every service/worker opening the same
// database, while corruption must stop startup rather than silently moving to
// a new identity and stranding already placed queue rows.
func TestServicePlacementHostIsStableAndFailClosed(t *testing.T) {
	path := filepath.Join(serviceTestRoot(t), "sessions", "service", "coder.db")
	store, err := OpenServiceStore(path)
	if err != nil {
		t.Fatal(err)
	}
	first := store.placementHost
	if len(first) != 64 {
		t.Fatalf("placement host length %d", len(first))
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store, err = OpenServiceStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if store.placementHost != first {
		t.Fatalf("placement host changed from %q to %q", first, store.placementHost)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	identityPath := filepath.Join(filepath.Dir(path), "placement-host-id")
	if err := os.WriteFile(identityPath, []byte("corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenServiceStore(path); err == nil || !strings.Contains(err.Error(), "placement host identity") {
		t.Fatalf("corrupt placement host error %v", err)
	}
}

// TestServicePlacementHostConcurrentFirstOpen exercises the creation race that
// previously could expose an empty final file: every simultaneous creator must
// either win publication or read the complete winner, and all must agree on
// one stable identity.
func TestServicePlacementHostConcurrentFirstOpen(t *testing.T) {
	path := filepath.Join(serviceTestRoot(t), "sessions", "service", "coder.db")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	const creators = 8
	ids := make(chan string, creators)
	errs := make(chan error, creators)
	var wg sync.WaitGroup
	for i := 0; i < creators; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id, err := ensureServicePlacementHost(path)
			if err != nil {
				errs <- err
				return
			}
			ids <- id
		}()
	}
	wg.Wait()
	close(ids)
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	var first string
	count := 0
	for id := range ids {
		count++
		if first == "" {
			first = id
		} else if id != first {
			t.Fatalf("concurrent placement identities %q and %q", first, id)
		}
	}
	if count != creators || len(first) != 64 {
		t.Fatalf("concurrent placement identity count=%d first=%q", count, first)
	}
}

// TestServiceInputReadyEmptyThread reproduces the service-console boundary for
// a thread created by opening and immediately quitting the terminal UI. The
// framework projects such a log as ready because no invocation has ever been
// interrupted; the absence of an input await means only that the first input
// has not started yet, not that the thread is busy.
func TestServiceInputReadyEmptyThread(t *testing.T) {
	store, err := OpenServiceStore(filepath.Join(serviceTestRoot(t), "sessions", "service", "coder.db"))
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(ServiceConfig{Store: store, Workers: 1, Token: "test-token"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	thread := ServiceThreadID("task-empty")
	h, err := store.Threads.Create(t.Context(), log.Header{ID: thread, Meta: map[string]string{
		"agent": "task-empty", "thread": thread, "workdir": t.TempDir(),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	ready, err := service.InputReady(t.Context(), thread)
	if err != nil || !ready {
		t.Fatalf("empty thread input readiness = %v, err=%v", ready, err)
	}
}

// TestServiceOperatorMessageAdmissionMissingThread reproduces cancellation of
// queue-first intake before the first worker creates its thread log. The
// operator's follow-up must become the replacement first durable input instead
// of staying queued forever behind a log that no run remains to create.
func TestServiceOperatorMessageAdmissionMissingThread(t *testing.T) {
	store, err := OpenServiceStore(ServiceStorePath(serviceTestRoot(t)))
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(ServiceConfig{Store: store, DisableWorkers: true, Token: "test-token"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	service.registry.RegisterInfo(serve.AgentInfo{Name: "task-cancelled"}, func(context.Context) (serve.Agent, error) { return nil, nil })
	thread := ServiceThreadID("task-cancelled")
	message, err := store.messages.CreateOperatorMessage(t.Context(), "task-cancelled", thread, "wrapped follow-up", "follow-up")
	if err != nil {
		t.Fatal(err)
	}
	if err := service.admitOperatorMessage(t.Context(), message); err != nil {
		t.Fatal(err)
	}
	admitted, err := store.messages.OperatorMessage(t.Context(), message.ID)
	if err != nil {
		t.Fatal(err)
	}
	if admitted.State != ServiceOperatorMessageAdmitted || admitted.RunID == "" {
		t.Fatalf("missing-thread operator message %+v", admitted)
	}
}

// TestServiceRunUsesSharedSQLStoreAndWorkspaceLock exercises the product
// boundary end to end without a provider: REST thread creation, metadata
// binding, queued execution, workspace locking and SQL persistence must all
// agree. The provider fixture is an httptest OpenAI-compatible endpoint, so
// the test remains offline and credential-free.
func TestServiceRunUsesSharedSQLStoreAndWorkspaceLock(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.Error(w, "unexpected provider path", http.StatusNotFound)
			return
		}
		var req modelRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		sseReply(w, map[string]any{"content": "service response"}, "stop")
	}))
	defer provider.Close()
	t.Setenv("OPENAI_BASE_URL", provider.URL+"/v1")
	t.Setenv("OPENAI_API_KEY", "fixture")

	workdir := t.TempDir()
	storePath := filepath.Join(serviceTestRoot(t), "sessions", "service", "coder.db")
	store, err := OpenServiceStore(storePath)
	if err != nil {
		t.Fatal(err)
	}
	var lockCount, unlockCount atomic.Int32
	lockFn := func(ctx context.Context) (func() error, error) {
		lockCount.Add(1)
		return func() error {
			unlockCount.Add(1)
			return nil
		}, nil
	}
	service, err := NewService(ServiceConfig{Store: store, Workers: 1, Token: "test-token"}, []ServiceWorkspace{{
		Name: "task-service",
		Config: Config{
			Workdir: workdir, ConfigDir: t.TempDir(), Model: "openai:fixture", ApprovalMode: "auto",
		},
		Lock: lockFn,
	}})
	if err != nil {
		t.Fatal(err)
	}
	api := httptest.NewServer(service.Handler())
	defer api.Close()

	request := func(method, path string, body any, token string) (int, []byte) {
		t.Helper()
		var reader *bytes.Reader
		if body == nil {
			reader = bytes.NewReader(nil)
		} else {
			raw, err := json.Marshal(body)
			if err != nil {
				t.Fatal(err)
			}
			reader = bytes.NewReader(raw)
		}
		req, err := http.NewRequestWithContext(t.Context(), method, api.URL+path, reader)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := api.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, raw
	}

	if code, _ := request("GET", "/v1/agents", nil, ""); code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated agents status = %d", code)
	}
	code, body := request("POST", "/v1/threads", map[string]string{"agent": "task-service"}, "test-token")
	if code != http.StatusCreated {
		t.Fatalf("create thread %d: %s", code, body)
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(body, &created); err != nil || !strings.HasPrefix(created.ID, "local/operator/") {
		t.Fatalf("created thread %q err=%v", created.ID, err)
	}
	runPath := "/v1/threads/" + url.PathEscape(created.ID) + "/runs"
	code, body = request("POST", runPath, map[string]any{"agent": "task-service", "prompt": "say hello"}, "test-token")
	if code != http.StatusOK {
		t.Fatalf("run %d: %s", code, body)
	}
	var run struct {
		Status string `json:"status"`
		Error  string `json:"error"`
	}
	if err := json.Unmarshal(body, &run); err != nil {
		t.Fatal(err)
	}
	if run.Status != "done" || run.Error != "" {
		t.Fatalf("run result %+v body=%s", run, body)
	}
	if lockCount.Load() != 1 || unlockCount.Load() != 1 {
		t.Fatalf("workspace lock/unlock = %d/%d", lockCount.Load(), unlockCount.Load())
	}
	info, err := store.Threads.Stat(t.Context(), created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if info.Header.Meta["workdir"] != workdir || info.Header.Meta["agent"] != "task-service" {
		t.Fatalf("thread metadata %#v", info.Header.Meta)
	}
	if err := service.Close(); err != nil {
		t.Fatal(err)
	}

	// Reopen the database as a standalone CLI process would. The exact thread
	// must survive service shutdown rather than being process-local runtime
	// state, and it must still carry the workspace binding checked by x/code.
	reopened, closeStore, err := openSQLThreadStore(storePath)
	if err != nil {
		t.Fatal(err)
	}
	defer closeStore.Close()
	info, err = reopened.Stat(t.Context(), created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if info.Header.Meta["workdir"] != workdir {
		t.Fatalf("reopened metadata %#v", info.Header.Meta)
	}
}

// TestStandaloneSessionStorePathRoundTrip covers the CLI half of the same
// migration: a task record can name the shared SQL database by path, and a
// later process can reopen exactly that database without a service-owned
// store object. This is what makes resume/revise safe after the original CLI
// process exits.
func TestStandaloneSessionStorePathRoundTrip(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		sseReply(w, map[string]any{"content": "standalone response"}, "stop")
	}))
	defer provider.Close()
	t.Setenv("OPENAI_BASE_URL", provider.URL+"/v1")
	t.Setenv("OPENAI_API_KEY", "fixture")

	storePath := filepath.Join(serviceTestRoot(t), "sessions", "service", "coder.db")
	workdir := t.TempDir()
	cfg := Config{
		Workdir: workdir, ConfigDir: t.TempDir(), Model: "openai:fixture", ApprovalMode: "auto",
		SessionStorePath: storePath,
	}
	session, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	thread := ServiceThreadID("task-standalone")
	result, err := session.Run(t.Context(), thread, "answer briefly", func(Event) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != Completed {
		t.Fatalf("status %q reason %q", result.Status, result.Reason)
	}
	if err := session.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, closeStore, err := openSQLThreadStore(storePath)
	if err != nil {
		t.Fatal(err)
	}
	defer closeStore.Close()
	info, err := reopened.Stat(t.Context(), thread)
	if err != nil {
		t.Fatal(err)
	}
	if info.Header.Meta["workdir"] != workdir {
		t.Fatalf("metadata %#v", info.Header.Meta)
	}
}

// TestServiceCanContinueCLIStartedSharedThread is the migration invariant that
// motivated the shared store: a headless CLI process may start a task thread,
// exit, and the service can continue that exact thread because the workspace's
// durable agent identity, workspace binding and SQL log all agree.
func TestServiceCanContinueCLIStartedSharedThread(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		sseReply(w, map[string]any{"content": "continued"}, "stop")
	}))
	defer provider.Close()
	t.Setenv("OPENAI_BASE_URL", provider.URL+"/v1")
	t.Setenv("OPENAI_API_KEY", "fixture")

	storePath := filepath.Join(serviceTestRoot(t), "sessions", "service", "coder.db")
	workdir := t.TempDir()
	configDir := t.TempDir()
	thread := ServiceThreadID("task-shared")
	cli, err := Open(Config{
		Workdir: workdir, ConfigDir: configDir, Model: "openai:fixture", ApprovalMode: "auto",
		AgentName: "task-shared", SessionStorePath: storePath,
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := cli.Run(t.Context(), thread, "start", func(Event) error { return nil })
	if err != nil || result.Status != Completed {
		t.Fatalf("cli result %+v err=%v", result, err)
	}
	if err := cli.Close(); err != nil {
		t.Fatal(err)
	}

	store, err := OpenServiceStore(storePath)
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(ServiceConfig{Store: store, Workers: 1, Token: "test-token"}, []ServiceWorkspace{{
		Name: "task-shared",
		Config: Config{
			Workdir: workdir, ConfigDir: configDir, Model: "openai:fixture", ApprovalMode: "auto", AgentName: "task-shared",
		},
		Lock: func(context.Context) (func() error, error) { return func() error { return nil }, nil },
	}})
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()

	raw, _ := json.Marshal(map[string]any{"agent": "task-shared", "prompt": "continue"})
	req := httptest.NewRequest("POST", "/v1/threads/"+url.PathEscape(thread)+"/runs", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer test-token")
	w := httptest.NewRecorder()
	service.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"status":"done"`) {
		t.Fatalf("service continuation %d: %s", w.Code, w.Body)
	}
}

// TestWorkspaceFactoryRebuildsWhenApprovalModeTightens proves that a persisted
// operator policy change is honored by the next service operation even though
// workspace agents are otherwise cached for process-manager continuity.
func TestWorkspaceFactoryRebuildsWhenApprovalModeTightens(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "fixture")
	mode := "auto"
	base := Config{
		Workdir: t.TempDir(), ConfigDir: t.TempDir(), Model: "openai:fixture", ApprovalMode: mode,
	}
	factory := &workspaceAgentFactory{
		cfg:  base,
		name: "task-dynamic",
		lock: func(context.Context) (func() error, error) { return func() error { return nil }, nil },
		reload: func(context.Context) (Config, error) {
			next := base
			next.ApprovalMode = mode
			return next, nil
		},
		store: log.NewMemory(),
	}
	if _, err := factory.build(t.Context()); err != nil {
		t.Fatal(err)
	}
	first := factory.a
	mode = "plan"
	if _, err := factory.build(t.Context()); err != nil {
		t.Fatal(err)
	}
	if factory.a == first {
		t.Fatal("tightened approval mode reused the stale workspace agent")
	}
	if len(factory.retired) != 1 || factory.retired[0] != first {
		t.Fatalf("retired agents = %#v", factory.retired)
	}
	if err := factory.close(); err != nil {
		t.Fatal(err)
	}
}

// TestRestoreCheckpointScansPausedServiceThreads reproduces the service-only
// rollback hazard: REST can create a second thread in the same workspace while
// the task record still names the CLI thread. Restore must see that paused
// service conversation before discarding checkout edits.
func TestRestoreCheckpointScansPausedServiceThreads(t *testing.T) {
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		sseTool(w, "service-write", "write_file", `{"path":"changed.txt","content":"changed"}`)
	}))
	defer provider.Close()
	t.Setenv("OPENAI_BASE_URL", provider.URL+"/v1")
	t.Setenv("OPENAI_API_KEY", "fixture")

	workdir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = workdir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	git("init", "-q")
	git("-c", "user.name=Test", "-c", "user.email=test@example.com", "-c", "commit.gpgsign=false", "commit", "--allow-empty", "-qm", "fixture")
	checkpoint, err := CreateCheckpoint(t.Context(), workdir)
	if err != nil {
		t.Fatal(err)
	}

	cfg := Config{
		Workdir: workdir, ConfigDir: t.TempDir(), Model: "openai:fixture", ApprovalMode: "ask",
		AgentName: "task-service", SessionStorePath: filepath.Join(serviceTestRoot(t), "sessions", "service", "coder.db"),
	}
	session, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	serviceThread := "local/operator/rest-thread"
	result, err := session.Run(t.Context(), serviceThread, "write a file", func(Event) error { return nil })
	if err != nil || result.Status != NeedsApproval {
		t.Fatalf("service thread result %+v err=%v", result, err)
	}

	// Reproduce the pre-service task-record split: the record still selects the
	// legacy per-project JSONL backend, while service threads for the same
	// workspace live in the shared SQL database. Restore receives that database
	// as an additional inspection path and must not treat the empty JSONL view
	// as proof that no approval is pending.
	restoreCfg := cfg
	restoreCfg.SessionStorePath = ""
	serviceStorePath := cfg.SessionStorePath
	serviceStore, closer, err := openSQLThreadStore(serviceStorePath)
	if err != nil {
		t.Fatal(err)
	}
	defer closer.Close()
	// Network service backends cannot be represented as a SQLite path. Passing
	// a missing SQLite compatibility path plus the caller-owned store mirrors
	// restoreTaskCheckpointWithArtifactHistory: before the Store source existed,
	// the empty/missing path view was all restore inspected and this pending
	// service-only approval was invisible.
	missingSQLite := filepath.Join(t.TempDir(), "missing-service.db")
	_, err = RestoreCheckpoint(t.Context(), restoreCfg, ServiceThreadID("task-service"), checkpoint,
		RestoreStoreSource{Path: missingSQLite}, RestoreStoreSource{Store: serviceStore})
	if err == nil || !strings.Contains(err.Error(), "waiting for an answer") {
		t.Fatalf("restore error = %v", err)
	}
}

// TestWorkspaceLockContentionWaits reproduces the queued-worker case in which
// another coder process holds the checkout when a service run starts. The run
// must wait for execution instead of being acknowledged as a terminal failure
// without ever touching the workspace.
func TestWorkspaceLockContentionWaits(t *testing.T) {
	var calls atomic.Int32
	locked := lockedWorkspaceAgent{lock: func(context.Context) (func() error, error) {
		if calls.Add(1) == 1 {
			return nil, fmt.Errorf("task is in use: %w", log.ErrAlreadyOwned)
		}
		return func() error { return nil }, nil
	}}
	ran := false
	if err := locked.withLock(t.Context(), func() error { ran = true; return nil }); err != nil {
		t.Fatal(err)
	}
	if !ran || calls.Load() != 2 {
		t.Fatalf("ran=%v lock calls=%d", ran, calls.Load())
	}
}

func TestOpenServiceStoreAllowsSymlinkedStateRoot(t *testing.T) {
	real := t.TempDir()
	linkParent := t.TempDir()
	link := filepath.Join(linkParent, "coder-home")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	store, err := OpenServiceStore(filepath.Join(link, "threads3", "sessions", "service", "coder.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(real, "threads3", "sessions", "service", "coder.db")); err != nil {
		t.Fatal(err)
	}
	cfg := ServiceStoreConfig{Backend: ServiceStoreBackendSQLite}
	linked := ServiceStoreFingerprint(cfg, filepath.Join(link, "threads3", "sessions", "service", "coder.db"))
	canonical := ServiceStoreFingerprint(cfg, filepath.Join(real, "threads3", "sessions", "service", "coder.db"))
	if linked != canonical || store.fingerprint != canonical {
		t.Fatalf("symlinked state root changed service store fingerprint")
	}
}

func TestOpenServiceStoreRejectsSessionsSymlink(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "threads3"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "threads3", "sessions")); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenServiceStore(filepath.Join(root, "threads3", "sessions", "service", "coder.db")); err == nil ||
		!strings.Contains(err.Error(), "must not relocate") {
		t.Fatalf("err %v", err)
	}
}

func TestOpenServiceStoreRejectsThreads3Symlink(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	if err := os.Symlink(outside, filepath.Join(root, "threads3")); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenServiceStore(filepath.Join(root, "threads3", "sessions", "service", "coder.db")); err == nil ||
		!strings.Contains(err.Error(), "must not relocate") {
		t.Fatalf("err %v", err)
	}
}

func TestReadServiceTranscriptReconstructsCommittedAndDelegatedTools(t *testing.T) {
	store := log.NewMemory()
	root := "local/operator/task-evidence"
	writeMessages := func(thread string, messages ...schema.Message) {
		t.Helper()
		h, err := store.Create(t.Context(), log.Header{ID: thread})
		if err != nil {
			t.Fatal(err)
		}
		entries := make([]log.Entry, 0, len(messages))
		for _, message := range messages {
			entry, err := log.Message.New(message)
			if err != nil {
				t.Fatal(err)
			}
			entries = append(entries, entry)
		}
		if _, err := h.Append(t.Context(), entries...); err != nil {
			t.Fatal(err)
		}
		if err := h.Close(); err != nil {
			t.Fatal(err)
		}
	}
	toolUse := func(id, command string) schema.Message {
		return schema.Message{Role: schema.RoleAssistant, Content: []schema.Block{{
			Type: schema.BlockToolUse, ToolCallID: id, ToolName: "bash", Input: json.RawMessage(`{"command":` + strconv.Quote(command) + `}`),
		}}}
	}
	toolResult := func(id, output string) schema.Message {
		return schema.Message{Role: schema.RoleUser, Content: []schema.Block{{
			Type: schema.BlockToolResult, ToolCallID: id, Content: []schema.Block{{Type: schema.BlockText, Text: output}},
		}}}
	}

	// Reusing one provider-style call ID across invocations is deliberate:
	// ordered reconstruction must pair each result with its own use even when
	// the ID is not globally unique in the durable thread.
	writeMessages(root,
		toolUse("run-tests", "go test ./..."),
		toolResult("run-tests", "first pass"),
		toolUse("run-tests", "go test ./..."),
		toolResult("run-tests", "second pass"),
	)
	writeMessages(root+"/task/explore", toolUse("delegated", "go test ./pkg/..."), toolResult("delegated", "delegated pass"))

	transcript, err := ReadServiceTranscript(t.Context(), store, root, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(transcript.Calls) != 3 {
		t.Fatalf("calls %#v", transcript.Calls)
	}
	if transcript.Calls[0].OutputText != "first pass" || transcript.Calls[1].OutputText != "second pass" {
		t.Fatalf("reused ID pairing %#v", transcript.Calls)
	}
	if transcript.Calls[2].SubtaskID != "explore" || transcript.Calls[2].OutputText != "delegated pass" {
		t.Fatalf("delegated call %#v", transcript.Calls[2])
	}
}

func TestReadServiceTranscriptHonorsArtifactCursors(t *testing.T) {
	store := log.NewMemory()
	root := "local/operator/task-cursors"
	write := func(thread string, messages ...schema.Message) {
		t.Helper()
		h, err := store.Open(t.Context(), thread, log.ReadWrite)
		if errors.Is(err, log.ErrNotFound) {
			h, err = store.Create(t.Context(), log.Header{ID: thread})
		}
		if err != nil {
			t.Fatal(err)
		}
		entries := make([]log.Entry, 0, len(messages))
		for _, message := range messages {
			entry, err := log.Message.New(message)
			if err != nil {
				t.Fatal(err)
			}
			entries = append(entries, entry)
		}
		if _, err := h.Append(t.Context(), entries...); err != nil {
			t.Fatal(err)
		}
		if err := h.Close(); err != nil {
			t.Fatal(err)
		}
	}
	toolUse := func(id, command string) schema.Message {
		return schema.Message{Role: schema.RoleAssistant, Content: []schema.Block{{
			Type: schema.BlockToolUse, ToolCallID: id, ToolName: "bash", Input: json.RawMessage(`{"command":` + strconv.Quote(command) + `}`),
		}}}
	}
	toolResult := func(id, output string) schema.Message {
		return schema.Message{Role: schema.RoleUser, Content: []schema.Block{{
			Type: schema.BlockToolResult, ToolCallID: id, Content: []schema.Block{{Type: schema.BlockText, Text: output}},
		}}}
	}

	write(root, toolUse("run-tests", "go test ./..."), toolResult("run-tests", "first pass"))
	write(root+"/task/explore", toolUse("delegated", "go test ./pkg/..."), toolResult("delegated", "delegated first pass"))
	first, err := ReadServiceTranscript(t.Context(), store, root, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Calls) != 2 || first.Cursors[root] == 0 || first.Cursors[root+"/task/explore"] == 0 {
		t.Fatalf("first transcript %#v", first)
	}

	write(root, toolUse("run-tests", "go test ./..."), toolResult("run-tests", "failed rerun"))
	write(root+"/task/explore", toolUse("delegated", "go test ./pkg/..."), toolResult("delegated", "delegated failed rerun"))
	second, err := ReadServiceTranscript(t.Context(), store, root, first.Cursors)
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Calls) != 2 {
		t.Fatalf("cursor-bounded transcript %#v", second.Calls)
	}
	if second.Calls[0].OutputText != "failed rerun" || second.Calls[1].OutputText != "delegated failed rerun" {
		t.Fatalf("stale passes contaminated bounded transcript %#v", second.Calls)
	}
	if second.Cursors[root] <= first.Cursors[root] || second.Cursors[root+"/task/explore"] <= first.Cursors[root+"/task/explore"] {
		t.Fatalf("cursors did not advance: first=%v second=%v", first.Cursors, second.Cursors)
	}
}

func TestReadServiceTranscriptResultOnlyEditKeepsExecutionIdentity(t *testing.T) {
	store := log.NewMemory()
	root := "local/operator/task-result-only-edit"
	write := func(messages ...schema.Message) {
		t.Helper()
		h, err := store.Open(t.Context(), root, log.ReadWrite)
		if errors.Is(err, log.ErrNotFound) {
			h, err = store.Create(t.Context(), log.Header{ID: root})
		}
		if err != nil {
			t.Fatal(err)
		}
		entries := make([]log.Entry, 0, len(messages))
		for _, message := range messages {
			entry, err := log.Message.New(message)
			if err != nil {
				t.Fatal(err)
			}
			entries = append(entries, entry)
		}
		if _, err := h.Append(t.Context(), entries...); err != nil {
			t.Fatal(err)
		}
		if err := h.Close(); err != nil {
			t.Fatal(err)
		}
	}
	use := schema.Message{Role: schema.RoleAssistant, Content: []schema.Block{{
		Type: schema.BlockToolUse, ToolCallID: "edit-tests", ToolName: "bash", Input: json.RawMessage(`{"command":"echo before"}`),
	}}}
	write(use)
	first, err := ReadServiceTranscript(t.Context(), store, root, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Calls) != 1 || len(first.Calls[0].Input) == 0 {
		t.Fatalf("initial transcript %#v", first)
	}

	// The original non-test input is not a pending test command, so the artifact's
	// cross-invocation join table cannot help this result. Production provenance
	// must stand on its own when the artifact cursor starts at the later result.
	edited := json.RawMessage(`{"command":"go test -run TestOne ./..."}`)
	result := schema.Message{Role: schema.RoleUser, Content: []schema.Block{{
		Type: schema.BlockToolResult, ToolCallID: "edit-tests", ToolName: "bash", Input: edited,
		Content: []schema.Block{{Type: schema.BlockText, Text: "ok\n[exit code: 0]"}},
	}}}
	write(result)
	second, err := ReadServiceTranscript(t.Context(), store, root, first.Cursors)
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Calls) != 1 {
		t.Fatalf("result-only transcript %#v", second.Calls)
	}
	call := second.Calls[0]
	if call.Name != "bash" || string(call.EffectiveInput) != string(edited) {
		t.Fatalf("result-only edit lost execution identity %#v", call)
	}
}

func TestControlPlaneDirectExecutionClassification(t *testing.T) {
	tests := []struct {
		name   string
		method string
		path   string
		body   string
		direct bool
	}{
		{name: "streaming run", method: http.MethodPost, path: "/v1/threads/thread/runs?stream=true", body: `{"prompt":"x"}`, direct: true},
		{name: "streaming encoded thread run", method: http.MethodPost, path: "/v1/threads/local%2Foperator%2Fthread/runs?stream=true", body: `{"prompt":"x"}`, direct: true},
		{name: "encoded fixed run segment", method: http.MethodPost, path: "/v1/threads/thread/r%75ns?stream=true", body: `{"prompt":"x"}`, direct: true},
		{name: "encoded fixed collection segment", method: http.MethodPost, path: "/v1/thr%65ads/thread/runs?stream=true", body: `{"prompt":"x"}`, direct: true},
		{name: "extra path segment", method: http.MethodPost, path: "/v1/threads/thread/extra/runs?stream=true", body: `{"prompt":"x"}`},
		{name: "queued run", method: http.MethodPost, path: "/v1/threads/thread/runs", body: `{"prompt":"x"}`},
		{name: "streaming resume", method: http.MethodPost, path: "/v1/threads/thread/resume?stream=true", body: `{"answers":{}}`, direct: true},
		{name: "mutually exclusive resume", method: http.MethodPost, path: "/v1/threads/thread/resume?stream=true&background=true", body: `{"answers":{}}`},
		{name: "synchronous resume", method: http.MethodPost, path: "/v1/threads/thread/resume", body: `{"answers":{}}`, direct: true},
		{name: "body background resume", method: http.MethodPost, path: "/v1/threads/thread/resume", body: `{"answers":{},"background":true}`},
		{name: "query background resume", method: http.MethodPost, path: "/v1/threads/thread/resume?background=true", body: `{"answers":{}}`},
		{name: "malformed resume", method: http.MethodPost, path: "/v1/threads/thread/resume", body: `{"background":true`, direct: true},
		{name: "reconcile", method: http.MethodPost, path: "/v1/threads/thread/reconcile", body: `{"key":"effect","verdict":{"applied":true}}`, direct: true},
		{name: "body background reconcile", method: http.MethodPost, path: "/v1/threads/thread/reconcile", body: `{"key":"effect","background":true,"verdict":{"applied":true}}`},
		{name: "query background reconcile", method: http.MethodPost, path: "/v1/threads/thread/reconcile?background=true", body: `{"key":"effect","verdict":{"applied":true}}`},
		{name: "malformed reconcile", method: http.MethodPost, path: "/v1/threads/thread/reconcile", body: `{"background":true`, direct: true},
		{name: "read request", method: http.MethodGet, path: "/v1/threads/thread/resume", body: `{"answers":{}}`},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			request := httptest.NewRequest(test.method, test.path, strings.NewReader(test.body))
			if got := controlPlaneDirectExecution(request); got != test.direct {
				t.Fatalf("direct execution classification = %v, want %v", got, test.direct)
			}
			// Classification runs before the framework decoder. Even when the
			// request is admitted as durable background work, the middleware must
			// not consume or rewrite the operator's exact JSON bytes.
			restored, err := io.ReadAll(request.Body)
			if err != nil {
				t.Fatal(err)
			}
			if string(restored) != test.body {
				t.Fatalf("request body changed from %q to %q", test.body, restored)
			}
		})
	}
}

func TestServiceWorkerDirectoryLifecycle(t *testing.T) {
	state := serviceTestRoot(t)
	store, err := OpenServiceStore(ServiceStorePath(state))
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(ServiceConfig{
		Store:                   store,
		Workers:                 1,
		Token:                   "worker-directory-test",
		WorkerHeartbeatInterval: 10 * time.Millisecond,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = service.Close()
		}
	}()

	waitForEntry := func(match func(ServiceWorkerDirectoryEntry) bool) ServiceWorkerDirectoryEntry {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			entries, err := service.WorkerDirectory(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			for _, entry := range entries {
				if match(entry) {
					return entry
				}
			}
			time.Sleep(5 * time.Millisecond)
		}
		entries, _ := service.WorkerDirectory(t.Context())
		t.Fatalf("worker directory entry did not appear: %+v", entries)
		return ServiceWorkerDirectoryEntry{}
	}

	initial := waitForEntry(func(entry ServiceWorkerDirectoryEntry) bool { return len(entry.Agents) == 0 })
	if !strings.HasPrefix(initial.ID, "worker-") || len(initial.Placements) != 1 || initial.Placements[0] == "" {
		t.Fatalf("initial worker heartbeat %+v", initial)
	}
	if age := time.Since(initial.HeartbeatAt); age < 0 || age > 5*time.Second {
		t.Fatalf("worker heartbeat age %s for %+v", age, initial)
	}

	lock := func(context.Context) (func() error, error) {
		return func() error { return nil }, nil
	}
	if err := service.RegisterWorkspace(ServiceWorkspace{
		Name:   "task-remote",
		Config: Config{Workdir: t.TempDir()},
		Lock:   lock,
		Metadata: map[string]string{
			ServiceWorkspaceMetadataThread:     ServiceThreadID("task-remote"),
			ServiceWorkspaceMetadataRepository: "/remote/repo",
		},
	}); err != nil {
		t.Fatal(err)
	}
	// Remote admission entries are control-plane routing metadata only. The
	// local worker heartbeat must not claim that it can construct them.
	if err := service.registry.RegisterRemote(serve.AgentInfo{Name: "task-elsewhere", Placement: "coder-exec-elsewhere"}); err != nil {
		t.Fatal(err)
	}
	registered := waitForEntry(func(entry ServiceWorkerDirectoryEntry) bool {
		for _, agent := range entry.Agents {
			if agent.Name == "task-remote" {
				return true
			}
		}
		return false
	})
	if len(registered.Agents) != 1 || registered.Agents[0].Placement != initial.Placements[0] {
		t.Fatalf("registered worker capabilities %+v", registered)
	}
	var advertised map[string]string
	if err := json.Unmarshal(registered.Agents[0].Metadata, &advertised); err != nil {
		t.Fatalf("worker metadata is not JSON: %v", err)
	}
	if advertised[ServiceWorkspaceMetadataThread] != ServiceThreadID("task-remote") || advertised[ServiceWorkspaceMetadataRepository] != "/remote/repo" {
		t.Fatalf("worker metadata %+v", advertised)
	}
	if errText, errAt := service.WorkerHeartbeatError(); errText != "" || !errAt.IsZero() {
		t.Fatalf("worker heartbeat error %q at %s", errText, errAt)
	}
	workerID := registered.ID
	if err := service.Close(); err != nil {
		t.Fatalf("close service with worker unregister: %v", err)
	}
	closed = true

	// A control-plane-only reader must still be able to inspect the shared
	// directory, and graceful worker shutdown must have removed its row rather
	// than leaving a false live executor advertisement behind.
	readerStore, err := OpenServiceStore(ServiceStorePath(state))
	if err != nil {
		t.Fatal(err)
	}
	reader, err := NewService(ServiceConfig{Store: readerStore, DisableWorkers: true, Token: "worker-directory-test"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	entries, err := reader.WorkerDirectory(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.ID == workerID {
			t.Fatalf("gracefully closed worker remained registered: %+v", entries)
		}
	}
}

func TestServiceRemoteWorkspaceDiscoveryAndAdmission(t *testing.T) {
	state := serviceTestRoot(t)
	store, err := OpenServiceStore(ServiceStorePath(state))
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(ServiceConfig{
		Store:                   store,
		DisableWorkers:          true,
		Token:                   "remote-discovery-test",
		WorkerHeartbeatInterval: 10 * time.Millisecond,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	queue, ok := store.Queue.(interface {
		HeartbeatWorker(context.Context, string, serve.SQLWorkerHeartbeat) error
	})
	if !ok {
		t.Fatal("service store queue does not expose worker heartbeats")
	}
	metadata := json.RawMessage(`{"thread":"` + ServiceThreadID("task-remote") + `","repository":"/remote/repo"}`)
	if err := queue.HeartbeatWorker(t.Context(), "worker-remote", serve.SQLWorkerHeartbeat{
		Placements: []string{"coder-exec-remote-domain"},
		Agents: []serve.SQLWorkerAgent{{
			Name: "task-remote", Placement: "coder-exec-remote-domain", Metadata: metadata,
		}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := service.SyncRemoteWorkspaces(t.Context()); err != nil {
		t.Fatal(err)
	}
	discovery, err := service.DiscoverRemoteWorkspaces(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(discovery.Warnings) != 0 || len(discovery.Workspaces) != 1 {
		t.Fatalf("remote discovery %+v", discovery)
	}
	remote := discovery.Workspaces[0]
	if remote.Name != "task-remote" || remote.Placement != "coder-exec-remote-domain" || len(remote.Workers) != 1 || remote.Workers[0] != "worker-remote" {
		t.Fatalf("remote workspace %+v", remote)
	}
	if remote.Metadata[ServiceWorkspaceMetadataThread] != ServiceThreadID("task-remote") || remote.Metadata[ServiceWorkspaceMetadataRepository] != "/remote/repo" {
		t.Fatalf("remote metadata %+v", remote.Metadata)
	}
	if service.WorkspaceRegistered("task-remote") {
		t.Fatal("remote capability was misreported as locally constructible")
	}
	if !service.RemoteWorkspaceRegistered("task-remote") {
		t.Fatal("remote capability was not imported for admission")
	}

	runID, err := service.EnqueuePrompt(t.Context(), "task-remote", ServiceThreadID("task-remote"), "continue remotely")
	if err != nil {
		t.Fatal(err)
	}
	// The control plane's own SQLQueue correctly cannot dequeue the foreign
	// placement because its worker filter is local even though workers are
	// disabled. Inspect the durable side table directly instead: admission must
	// have pinned the remote equality token there for the owning worker domain.
	db, err := sql.Open("sqlite", "file:"+ServiceStorePath(state)+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var placement, agentName string
	if err := db.QueryRowContext(t.Context(), `SELECT serve_queue.agent, serve_queue_placement.placement FROM serve_queue JOIN serve_queue_placement ON serve_queue.scope=serve_queue_placement.scope AND serve_queue.id=serve_queue_placement.id WHERE serve_queue.scope=? AND serve_queue.id=?`, serviceSQLScope, runID).Scan(&agentName, &placement); err != nil {
		t.Fatal(err)
	}
	if agentName != "task-remote" || placement != "coder-exec-remote-domain" {
		t.Fatalf("remote admission side table agent=%q placement=%q, want run %q", agentName, placement, runID)
	}
}

func TestServiceRemoteWorkspaceRejectsPlacementConflict(t *testing.T) {
	state := serviceTestRoot(t)
	store, err := OpenServiceStore(ServiceStorePath(state))
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(ServiceConfig{Store: store, DisableWorkers: true, Token: "remote-conflict-test"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	queue := store.Queue.(interface {
		HeartbeatWorker(context.Context, string, serve.SQLWorkerHeartbeat) error
	})
	// Registration is optimistic because directory rows can be observed
	// incrementally. First admit the sole visible placement, then introduce the
	// contradictory row: synchronization must revoke the earlier admission
	// instead of letting observation order become a routing decision.
	if err := queue.HeartbeatWorker(t.Context(), "worker-0", serve.SQLWorkerHeartbeat{
		Placements: []string{"coder-exec-a"},
		Agents:     []serve.SQLWorkerAgent{{Name: "task-conflict", Placement: "coder-exec-a"}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := service.SyncRemoteWorkspaces(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !service.RemoteWorkspaceRegistered("task-conflict") {
		t.Fatal("single-placement remote workspace was not initially admitted")
	}
	if err := queue.HeartbeatWorker(t.Context(), "worker-1", serve.SQLWorkerHeartbeat{
		Placements: []string{"coder-exec-b"},
		Agents:     []serve.SQLWorkerAgent{{Name: "task-conflict", Placement: "coder-exec-b"}},
	}); err != nil {
		t.Fatal(err)
	}
	discovery, err := service.DiscoverRemoteWorkspaces(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(discovery.Workspaces) != 0 || len(discovery.Conflicts) != 1 || len(discovery.Warnings) == 0 {
		t.Fatalf("conflicting discovery %+v", discovery)
	}
	if err := service.SyncRemoteWorkspaces(t.Context()); err != nil {
		t.Fatal(err)
	}
	if service.RemoteWorkspaceRegistered("task-conflict") {
		t.Fatal("conflicting remote workspace was admitted")
	}
}

func TestServiceRemoteWorkspaceRejectsBorrowedThreadMetadata(t *testing.T) {
	state := serviceTestRoot(t)
	store, err := OpenServiceStore(ServiceStorePath(state))
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(ServiceConfig{Store: store, DisableWorkers: true, Token: "remote-thread-test"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	queue := store.Queue.(interface {
		HeartbeatWorker(context.Context, string, serve.SQLWorkerHeartbeat) error
	})
	metadata := json.RawMessage(`{"thread":"` + ServiceThreadID("task-other") + `"}`)
	if err := queue.HeartbeatWorker(t.Context(), "worker-borrowed", serve.SQLWorkerHeartbeat{
		Placements: []string{"coder-exec-remote"},
		Agents:     []serve.SQLWorkerAgent{{Name: "task-borrowed", Placement: "coder-exec-remote", Metadata: metadata}},
	}); err != nil {
		t.Fatal(err)
	}
	discovery, err := service.DiscoverRemoteWorkspaces(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(discovery.Workspaces) != 0 || len(discovery.Warnings) == 0 {
		t.Fatalf("borrowed-thread discovery %+v", discovery)
	}
	if err := service.SyncRemoteWorkspaces(t.Context()); err != nil {
		t.Fatal(err)
	}
	if service.RemoteWorkspaceRegistered("task-borrowed") {
		t.Fatal("borrowed thread metadata was admitted for assignment")
	}
}

func TestServiceRemoteWorkspacePlacementChangeRequiresMigration(t *testing.T) {
	state := serviceTestRoot(t)
	store, err := OpenServiceStore(ServiceStorePath(state))
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(ServiceConfig{Store: store, DisableWorkers: true, Token: "remote-migration-test"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	queue := store.Queue.(interface {
		HeartbeatWorker(context.Context, string, serve.SQLWorkerHeartbeat) error
	})
	heartbeat := func(placement string) {
		t.Helper()
		if err := queue.HeartbeatWorker(t.Context(), "worker-moving", serve.SQLWorkerHeartbeat{
			Placements: []string{placement},
			Agents:     []serve.SQLWorkerAgent{{Name: "task-moving", Placement: placement}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	heartbeat("coder-exec-before")
	if err := service.SyncRemoteWorkspaces(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !service.RemoteWorkspaceRegistered("task-moving") {
		t.Fatal("initial remote workspace was not admitted")
	}
	heartbeat("coder-exec-after")
	err = service.SyncRemoteWorkspaces(t.Context())
	if err == nil || !strings.Contains(err.Error(), "explicit migration is required") {
		t.Fatalf("placement migration sync error %v", err)
	}
	if service.RemoteWorkspaceRegistered("task-moving") {
		t.Fatal("placement migration silently retargeted remote admission")
	}
}

func TestServiceRemoteWorkspaceAssignmentLifecycle(t *testing.T) {
	state := serviceTestRoot(t)
	store, err := OpenServiceStore(ServiceStorePath(state))
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(ServiceConfig{Store: store, DisableWorkers: true, Token: "remote-assignment-lifecycle-test"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	queue := store.Queue.(interface {
		HeartbeatWorker(context.Context, string, serve.SQLWorkerHeartbeat) error
	})
	metadata := json.RawMessage(`{"thread":"` + ServiceThreadID("task-moving") + `"}`)
	heartbeat := func(placement string) {
		t.Helper()
		if err := queue.HeartbeatWorker(t.Context(), "worker-moving", serve.SQLWorkerHeartbeat{
			Placements: []string{placement},
			Agents:     []serve.SQLWorkerAgent{{Name: "task-moving", Placement: placement, Metadata: metadata}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	heartbeat("coder-exec-before")
	if err := service.SyncRemoteWorkspaces(t.Context()); err != nil {
		t.Fatal(err)
	}
	assignment, err := service.WorkerAssignment(t.Context(), "task-moving")
	if err != nil {
		t.Fatal(err)
	}
	if assignment.State != ServiceWorkerAssignmentActive || assignment.Placement != "coder-exec-before" || assignment.Revision != 1 {
		t.Fatalf("initial assignment %+v", assignment)
	}

	heartbeat("coder-exec-after")
	if err := service.SyncRemoteWorkspaces(t.Context()); err == nil {
		t.Fatal("unauthorized placement migration was accepted")
	}
	if service.RemoteWorkspaceRegistered("task-moving") {
		t.Fatal("replacement placement was admitted before explicit migration")
	}
	if _, err := service.MigrateServiceWorkerAssignment(t.Context(), "task-moving", "coder-exec-unscanned"); !errors.Is(err, ErrServiceWorkerAssignmentTargetNotAdvertised) {
		t.Fatalf("migration without target scan evidence: %v", err)
	}
	migrated, err := service.MigrateServiceWorkerAssignment(t.Context(), "task-moving", "coder-exec-after")
	if err != nil {
		t.Fatal(err)
	}
	if migrated.State != ServiceWorkerAssignmentActive || migrated.Placement != "coder-exec-after" || migrated.Revision != assignment.Revision+1 {
		t.Fatalf("migrated assignment %+v from %+v", migrated, assignment)
	}
	if service.RemoteWorkspaceRegistered("task-moving") {
		t.Fatal("stale pre-migration remote registration survived assignment mutation")
	}
	if err := service.SyncRemoteWorkspaces(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !service.RemoteWorkspaceRegistered("task-moving") {
		t.Fatal("explicitly migrated placement was not re-imported")
	}

	revoked, err := service.RevokeServiceWorkerAssignment(t.Context(), "task-moving")
	if err != nil {
		t.Fatal(err)
	}
	if revoked.State != ServiceWorkerAssignmentRevoked || revoked.Revision != migrated.Revision+1 {
		t.Fatalf("revoked assignment %+v from %+v", revoked, migrated)
	}
	if err := service.SyncRemoteWorkspaces(t.Context()); err != nil {
		t.Fatalf("revoked rediscovery should be a valid retired state, not a sync failure: %v", err)
	}
	if service.RemoteWorkspaceRegistered("task-moving") {
		t.Fatal("heartbeat rediscovery resurrected a revoked assignment")
	}
	if _, err := service.MigrateServiceWorkerAssignment(t.Context(), "task-moving", "coder-exec-after"); !errors.Is(err, ErrServiceWorkerAssignmentRevoked) {
		t.Fatalf("migration of revoked assignment: %v", err)
	}
	reinstated, err := service.ReinstateServiceWorkerAssignment(t.Context(), "task-moving", "coder-exec-after")
	if err != nil {
		t.Fatal(err)
	}
	if reinstated.State != ServiceWorkerAssignmentActive || reinstated.Placement != "coder-exec-after" || reinstated.Revision != revoked.Revision+1 {
		t.Fatalf("reinstated assignment %+v from %+v", reinstated, revoked)
	}
	if err := service.SyncRemoteWorkspaces(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !service.RemoteWorkspaceRegistered("task-moving") {
		t.Fatal("explicitly reinstated placement was not admitted")
	}
}

func TestServiceRemoteWorkspaceRevokeBeforeDiscoveryTombstone(t *testing.T) {
	state := serviceTestRoot(t)
	store, err := OpenServiceStore(ServiceStorePath(state))
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(ServiceConfig{Store: store, DisableWorkers: true, Token: "remote-assignment-tombstone-test"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	// Revocation before the first heartbeat creates an empty-placement durable
	// tombstone. This is the cleanup race the lifecycle table exists to close:
	// first discovery must lose to an already recorded retirement instead of
	// recreating routing authority after the operator removed the task.
	if _, err := service.RevokeServiceWorkerAssignment(t.Context(), "task-retired"); err != nil {
		t.Fatal(err)
	}
	queue := store.Queue.(interface {
		HeartbeatWorker(context.Context, string, serve.SQLWorkerHeartbeat) error
	})
	if err := queue.HeartbeatWorker(t.Context(), "worker-retired", serve.SQLWorkerHeartbeat{
		Placements: []string{"coder-exec-remote"},
		Agents:     []serve.SQLWorkerAgent{{Name: "task-retired", Placement: "coder-exec-remote"}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := service.SyncRemoteWorkspaces(t.Context()); err != nil {
		t.Fatalf("retired first discovery should be suppressed without a sync failure: %v", err)
	}
	assignment, err := service.WorkerAssignment(t.Context(), "task-retired")
	if err != nil {
		t.Fatal(err)
	}
	if assignment.State != ServiceWorkerAssignmentRevoked || assignment.Placement != "" {
		t.Fatalf("first discovery mutated retirement tombstone %+v", assignment)
	}
	if service.RemoteWorkspaceRegistered("task-retired") {
		t.Fatal("first discovery resurrected a retired assignment")
	}
}

func TestReadServiceTranscriptSkipsEvidenceCopiedIntoFork(t *testing.T) {
	store := log.NewMemory()
	root := "local/operator/task-fork-evidence"
	message := func(id, command, output string) []log.Entry {
		use := schema.Message{Role: schema.RoleAssistant, Content: []schema.Block{{
			Type: schema.BlockToolUse, ToolCallID: id, ToolName: "bash", Input: json.RawMessage(`{"command":` + strconv.Quote(command) + `}`),
		}}}
		result := schema.Message{Role: schema.RoleUser, Content: []schema.Block{{
			Type: schema.BlockToolResult, ToolCallID: id, Content: []schema.Block{{Type: schema.BlockText, Text: output}},
		}}}
		useEntry, err := log.Message.New(use)
		if err != nil {
			t.Fatal(err)
		}
		resultEntry, err := log.Message.New(result)
		if err != nil {
			t.Fatal(err)
		}
		return []log.Entry{useEntry, resultEntry}
	}
	appendEntries := func(thread string, entries ...log.Entry) {
		t.Helper()
		h, err := store.Open(t.Context(), thread, log.ReadWrite)
		if errors.Is(err, log.ErrNotFound) {
			h, err = store.Create(t.Context(), log.Header{ID: thread})
		}
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.Append(t.Context(), entries...); err != nil {
			t.Fatal(err)
		}
		if err := h.Close(); err != nil {
			t.Fatal(err)
		}
	}

	appendEntries(root, message("run-tests", "go test ./...", "copied pass")...)
	first, err := ReadServiceTranscript(t.Context(), store, root, nil)
	if err != nil || len(first.Calls) != 1 {
		t.Fatalf("initial transcript %#v err=%v", first.Calls, err)
	}
	src, err := store.Open(t.Context(), root, log.ReadOnly)
	if err != nil {
		t.Fatal(err)
	}
	forkHandle, err := log.Fork(t.Context(), store, src, "", log.Header{ID: root + "/fork/review"})
	if err != nil {
		t.Fatal(err)
	}
	if err := src.Close(); err != nil {
		t.Fatal(err)
	}
	if err := forkHandle.Close(); err != nil {
		t.Fatal(err)
	}
	appendEntries(root+"/fork/review", message("run-tests", "go test ./...", "failed rerun")...)

	second, err := ReadServiceTranscript(t.Context(), store, root+"/fork/review", first.Cursors)
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Calls) != 1 || second.Calls[0].OutputText != "failed rerun" {
		t.Fatalf("copied fork evidence contaminated transcript %#v", second.Calls)
	}
}

func TestServiceForkThreadIDMapping(t *testing.T) {
	shared := Config{AgentName: "task-fork", SessionStorePath: "coder.db"}
	if got := serviceForkThreadID(Config{}, "task-fork", "bare"); got != "bare" {
		t.Fatalf("legacy fork mapping changed exact framework ID: %q", got)
	}
	if got := serviceForkThreadID(shared, ServiceThreadID("task-fork"), "bare"); got != ServiceThreadID("task-fork")+"/fork/bare" {
		t.Fatalf("bare service fork mapped to %q", got)
	}
	explicit := ServiceThreadID("other-task") + "/custom"
	if got := serviceForkThreadID(shared, ServiceThreadID("task-fork"), explicit); got != explicit {
		t.Fatalf("explicit service fork rewritten to %q", got)
	}
	generated := serviceForkThreadID(shared, ServiceThreadID("task-fork")+"/fork/one", "")
	if !strings.HasPrefix(generated, ServiceThreadID("task-fork")+"/fork/fork-") || len(generated) <= len(ServiceThreadID("task-fork")+"/fork/fork-") {
		t.Fatalf("plain fork did not generate a nested random service ID: %q", generated)
	}
}

func TestServiceRemoteWorkspaceMigrationAllowsOverlappingTargetEvidence(t *testing.T) {
	state := serviceTestRoot(t)
	store, err := OpenServiceStore(ServiceStorePath(state))
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(ServiceConfig{Store: store, DisableWorkers: true, Token: "remote-overlap-migration-test"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	queue := store.Queue.(interface {
		HeartbeatWorker(context.Context, string, serve.SQLWorkerHeartbeat) error
		RemoveWorker(context.Context, string) error
	})
	metadata := json.RawMessage(`{"thread":"` + ServiceThreadID("task-overlap") + `"}`)
	heartbeat := func(worker, placement string) {
		t.Helper()
		if err := queue.HeartbeatWorker(t.Context(), worker, serve.SQLWorkerHeartbeat{
			Placements: []string{placement},
			Agents:     []serve.SQLWorkerAgent{{Name: "task-overlap", Placement: placement, Metadata: metadata}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	heartbeat("worker-before", "coder-exec-before")
	if err := service.SyncRemoteWorkspaces(t.Context()); err != nil {
		t.Fatal(err)
	}
	heartbeat("worker-after", "coder-exec-after")
	discovery, err := service.DiscoverRemoteWorkspaces(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(discovery.Conflicts) != 1 {
		t.Fatalf("overlapping discovery %+v", discovery)
	}
	// The merged discovery conflict must not make deliberate migration impossible:
	// target-side raw evidence is exact and consistent, while synchronization will
	// remain fail-closed until the source scan disappears.
	migrated, err := service.MigrateServiceWorkerAssignment(t.Context(), "task-overlap", "coder-exec-after")
	if err != nil {
		t.Fatal(err)
	}
	if migrated.Placement != "coder-exec-after" {
		t.Fatalf("overlapping migration %+v", migrated)
	}
	if err := service.SyncRemoteWorkspaces(t.Context()); err != nil {
		t.Fatalf("conflicting heartbeat suppression should not be a synchronization failure: %v", err)
	}
	if service.RemoteWorkspaceRegistered("task-overlap") {
		t.Fatal("conflicting post-migration discovery was admitted")
	}
	if err := queue.RemoveWorker(t.Context(), "worker-before"); err != nil {
		t.Fatal(err)
	}
	if err := service.SyncRemoteWorkspaces(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !service.RemoteWorkspaceRegistered("task-overlap") {
		t.Fatal("target placement was not admitted after source overlap disappeared")
	}
}

func TestServiceRemoteWorkspaceMigrationRequiresThreadWorkspacePath(t *testing.T) {
	state := serviceTestRoot(t)
	store, err := OpenServiceStore(ServiceStorePath(state))
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(ServiceConfig{Store: store, DisableWorkers: true, Token: "remote-migration-workdir-test"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	const agent = "task-workdir-migration"
	thread := ServiceThreadID(agent)
	boundWorkdir := t.TempDir()
	handle, err := store.Threads.Create(t.Context(), log.Header{ID: thread, Meta: map[string]string{
		"agent": agent, "thread": thread, "workdir": boundWorkdir,
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := handle.Close(); err != nil {
		t.Fatal(err)
	}
	queue := store.Queue.(interface {
		HeartbeatWorker(context.Context, string, serve.SQLWorkerHeartbeat) error
	})
	heartbeat := func(placement, workspacePath string) {
		t.Helper()
		metadata, err := json.Marshal(map[string]string{
			ServiceWorkspaceMetadataThread:    thread,
			ServiceWorkspaceMetadataWorkspace: workspacePath,
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := queue.HeartbeatWorker(t.Context(), "worker-workdir", serve.SQLWorkerHeartbeat{
			Placements: []string{placement},
			Agents:     []serve.SQLWorkerAgent{{Name: agent, Placement: placement, Metadata: metadata}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	heartbeat("coder-exec-before", boundWorkdir)
	if err := service.SyncRemoteWorkspaces(t.Context()); err != nil {
		t.Fatal(err)
	}
	heartbeat("coder-exec-after", t.TempDir())
	if _, err := service.MigrateServiceWorkerAssignment(t.Context(), agent, "coder-exec-after"); !errors.Is(err, ErrServiceWorkerAssignmentTargetNotAdvertised) {
		t.Fatalf("migration to a different checkout path: %v", err)
	}
	heartbeat("coder-exec-after", boundWorkdir)
	migrated, err := service.MigrateServiceWorkerAssignment(t.Context(), agent, "coder-exec-after")
	if err != nil {
		t.Fatal(err)
	}
	if migrated.Placement != "coder-exec-after" {
		t.Fatalf("matching-workdir migration %+v", migrated)
	}
}

func TestServiceEnqueuePromptRejectsRevokedLocalAssignment(t *testing.T) {
	state := serviceTestRoot(t)
	store, err := OpenServiceStore(ServiceStorePath(state))
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(ServiceConfig{Store: store, DisableWorkers: true, Token: "local-retired-revision-test"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	lock := func(context.Context) (func() error, error) {
		return func() error { return nil }, nil
	}
	if err := service.RegisterWorkspace(ServiceWorkspace{
		Name:   "task-retired-local",
		Config: Config{Workdir: t.TempDir()},
		Lock:   lock,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.RevokeServiceWorkerAssignment(t.Context(), "task-retired-local"); err != nil {
		t.Fatal(err)
	}
	// The local factory intentionally remains registered for already admitted
	// drain, but new product input must observe the tombstone before queueing.
	if _, err := service.EnqueuePrompt(t.Context(), "task-retired-local", ServiceThreadID("task-retired-local"), "must not queue"); !errors.Is(err, ErrServiceWorkerAssignmentRevoked) {
		t.Fatalf("revoked local revision admission error %v", err)
	}
}

func TestServiceRegistrationAfterScanRemainsHeartbeatVisible(t *testing.T) {
	state := serviceTestRoot(t)
	store, err := OpenServiceStore(ServiceStorePath(state))
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(ServiceConfig{Store: store, DisableWorkers: true, Token: "post-scan-registration-test"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	// Embedded workers do not rescan automatically. An empty completed scan
	// followed by explicit intake must therefore be unioned into the scan's
	// constructibility evidence instead of being filtered forever.
	service.NoteWorkspaceScan(nil)
	lock := func(context.Context) (func() error, error) {
		return func() error { return nil }, nil
	}
	if err := service.RegisterWorkspace(ServiceWorkspace{Name: "task-intake-after-scan", Config: Config{Workdir: t.TempDir()}, Lock: lock}); err != nil {
		t.Fatal(err)
	}
	heartbeat, _ := service.workerHeartbeatSnapshot(t.Context())
	for _, capability := range heartbeat.Agents {
		if capability.Name == "task-intake-after-scan" {
			return
		}
	}
	t.Fatalf("post-scan intake missing from heartbeat %+v", heartbeat.Agents)
}

// TestAuthoritativeRoutingThreadRejectsForkEvidenceConflict reproduces the
// multi-worker cutover race in which the importing worker has already learned
// the fork while another worker at the same placement still publishes its
// cached pre-import workspace metadata. Heartbeat recency is not metadata
// freshness, so choosing the newest row can route input into the obsolete fork.
func TestAuthoritativeRoutingThreadRejectsForkEvidenceConflict(t *testing.T) {
	state := serviceTestRoot(t)
	store, err := OpenServiceStore(ServiceStorePath(state))
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(ServiceConfig{Store: store, DisableWorkers: true, Token: "routing-conflict-test"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	ctx := t.Context()
	const agent = "task-fork-routing-conflict"
	const placement = "coder-exec-fork-target"
	thread := ServiceThreadID(agent)
	assignments, err := service.workerAssignments()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := assignments.EnsureWorkerAssignment(ctx, agent, placement); err != nil {
		t.Fatal(err)
	}
	queue := store.Queue.(interface {
		HeartbeatWorker(context.Context, string, serve.SQLWorkerHeartbeat) error
	})
	heartbeat := func(worker string, metadata map[string]string) {
		t.Helper()
		raw, err := json.Marshal(metadata)
		if err != nil {
			t.Fatal(err)
		}
		if err := queue.HeartbeatWorker(ctx, worker, serve.SQLWorkerHeartbeat{
			Placements: []string{placement},
			Agents:     []serve.SQLWorkerAgent{{Name: agent, Placement: placement, Metadata: raw}},
		}); err != nil {
			t.Fatal(err)
		}
	}
	heartbeat("worker-imported", map[string]string{
		ServiceWorkspaceMetadataThread:       thread,
		ServiceWorkspaceMetadataActiveThread: thread + "-fork",
	})
	// Make the stale cached scan strictly newer than the correct importing scan;
	// heartbeat write time must not be confused with workspace-file scan time.
	time.Sleep(25 * time.Millisecond)
	heartbeat("worker-cached", map[string]string{
		ServiceWorkspaceMetadataThread: thread,
	})
	got, remoteAuthority, err := service.AssignedRemoteWorkspaceRoutingThread(ctx, agent)
	if !remoteAuthority {
		t.Fatal("remote assignment did not engage routing authority")
	}
	if err == nil {
		t.Fatalf("conflicting target heartbeats selected routing thread %q instead of failing closed", got)
	}
}
