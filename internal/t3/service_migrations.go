package t3

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/threads3/threads3/log"
)

const (
	// Service migration states are a small product-owned coordination machine.
	// They deliberately complement rather than replace the framework routing
	// hold: the queue assignment only freezes admission, while these rows tell
	// workers which checkout-package step is currently safe to perform.
	ServiceMigrationHold      = "hold"
	ServiceMigrationExport    = "export"
	ServiceMigrationExporting = "exporting"
	ServiceMigrationExported  = "exported"
	ServiceMigrationImporting = "importing"
	ServiceMigrationImported  = "imported"
	// Unlock states are the explicit recovery branch after a destructive import
	// failure. They are separate from retry because the two operations make
	// opposite irreversible choices: retry reapplies the migration package,
	// while unlock rolls the target back to the first pre-import safety
	// checkpoint and then reuses the ordinary cancellation handshake to restore
	// routing authority to the source.
	ServiceMigrationUnlock       = "unlock"
	ServiceMigrationUnlocking    = "unlocking"
	ServiceMigrationUnlockFailed = "unlock_failed"
	ServiceMigrationCancelling   = "cancelling"
	ServiceMigrationCompleted    = "completed"
	ServiceMigrationFailed       = "failed"
	ServiceMigrationCancelled    = "cancelled"
)

var (
	// ErrServiceMigrationNotFound means no operator migration has been started
	// for this task. It is distinct from a missing durable assignment row: a
	// migration row is created only by the explicit migration endpoint.
	ErrServiceMigrationNotFound = errors.New("service migration not found")
	// ErrServiceMigrationConflict means another transition reached the shared
	// row first or the requested transition is not legal from its current
	// state. Callers must re-read instead of guessing which worker won.
	ErrServiceMigrationConflict = errors.New("service migration state conflict")
)

const (
	serviceMigrationMaxErrorBytes      = 4096
	serviceMigrationMaxCheckpointBytes = 128
	// serviceMigrationWorkerStaleAfter is intentionally longer than ordinary
	// scan/heartbeat intervals. Export and import perform Git and filesystem
	// work that can legitimately take seconds on large checkouts; a row is
	// stale only when no worker completed the claimed step for several scan
	// intervals, in which case retrying the deterministic step is safer than
	// leaving the migration frozen forever.
	serviceMigrationWorkerStaleAfter = 30 * time.Second
)

// ServiceMigration is the current coordination row for one explicit checkout
// migration. It is operational lifecycle metadata, not a general object store:
// the package bytes themselves live in the bounded artifact transport, while
// this row records only which worker may perform the next deterministic step.
// Revision increments on every mutation so an operator can distinguish a fresh
// attempt from a stale snapshot even when the same state name recurs.
type ServiceMigration struct {
	Task                   string    `json:"task"`
	State                  string    `json:"state"`
	SourcePlacement        string    `json:"source_placement"`
	TargetPlacement        string    `json:"target_placement"`
	WorkerID               string    `json:"worker_id,omitempty"`
	ArtifactName           string    `json:"artifact_name,omitempty"`
	CheckpointID           string    `json:"checkpoint_id,omitempty"`
	TargetSafetyCheckpoint string    `json:"target_safety_checkpoint,omitempty"`
	Error                  string    `json:"error,omitempty"`
	Revision               int64     `json:"revision"`
	CreatedAt              time.Time `json:"created_at"`
	UpdatedAt              time.Time `json:"updated_at"`
}

// serviceMigrationDDL creates the product-owned migration coordination table
// beside the log, queue and artifact transport. MySQL identifier columns use
// the same exact binary collation discipline as the artifact tables because
// placements and task IDs are routing tokens, not display labels.
func serviceMigrationDDL(d log.SQLDialect) []string {
	key, opts := "TEXT", ""
	if d == log.MySQL {
		key, opts = "VARCHAR(191)", " ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin"
	}
	return []string{`CREATE TABLE IF NOT EXISTS coder_service_migrations (
    scope ` + key + ` NOT NULL,
    task_id ` + key + ` NOT NULL,
    migration_state VARCHAR(32) NOT NULL,
    source_placement ` + key + ` NOT NULL,
    target_placement ` + key + ` NOT NULL,
    worker_id ` + key + ` NOT NULL,
    artifact_name ` + key + ` NOT NULL,
    checkpoint_id VARCHAR(128) NOT NULL,
    target_safety_checkpoint VARCHAR(128) NOT NULL,
    migration_error VARCHAR(4096) NOT NULL,
    revision BIGINT NOT NULL,
    created_ms BIGINT NOT NULL,
    updated_ms BIGINT NOT NULL,
    PRIMARY KEY (scope, task_id)
)` + opts}
}

type serviceMigrationStore struct {
	db    *sql.DB
	d     log.SQLDialect
	scope string
	pg    bool
}

// ServiceMigrationStore coordinates explicit migration work across independent
// worker processes. Every mutating method is compare-and-swap over the durable
// row state; there is intentionally no process-local ownership cache because a
// worker or control plane may restart at any point in the protocol.
type ServiceMigrationStore struct {
	store *serviceMigrationStore
}

func newServiceMigrationStore(ctx context.Context, db *sql.DB, d log.SQLDialect, scope string) (*ServiceMigrationStore, error) {
	if db == nil {
		return nil, errors.New("service migration store database is required")
	}
	if err := validateServiceMigrationKey("scope", scope); err != nil {
		return nil, err
	}
	store := &serviceMigrationStore{db: db, d: d, scope: scope, pg: d == log.Postgres}
	for _, ddl := range serviceMigrationDDL(d) {
		if _, err := db.ExecContext(ctx, ddl); err != nil {
			return nil, fmt.Errorf("initialize service migration schema: %w", err)
		}
	}
	if _, err := db.ExecContext(ctx, servicePlacementDecommissionDDL(d)); err != nil {
		return nil, fmt.Errorf("initialize service placement decommission schema: %w", err)
	}
	return &ServiceMigrationStore{store: store}, nil
}

func validateServiceMigrationKey(label, value string) error {
	if value == "" {
		return fmt.Errorf("service migration %s is empty", label)
	}
	if len(value) > 191 {
		return fmt.Errorf("service migration %s exceeds 191 bytes", label)
	}
	if !utf8.ValidString(value) {
		return fmt.Errorf("service migration %s must be valid UTF-8", label)
	}
	if strings.ContainsRune(value, '\x00') {
		return fmt.Errorf("service migration %s must not contain NUL", label)
	}
	return nil
}

func validateServiceMigrationTask(task string) error {
	return validateServiceMigrationKey("task", task)
}

func validateServiceMigrationState(state string) error {
	switch state {
	case ServiceMigrationHold, ServiceMigrationExport, ServiceMigrationExporting, ServiceMigrationExported,
		ServiceMigrationImporting, ServiceMigrationImported,
		ServiceMigrationUnlock, ServiceMigrationUnlocking, ServiceMigrationUnlockFailed,
		ServiceMigrationCancelling, ServiceMigrationCompleted, ServiceMigrationFailed, ServiceMigrationCancelled:
		return nil
	default:
		return fmt.Errorf("service migration state %q is invalid", state)
	}
}

func validateServiceMigration(m ServiceMigration) error {
	if err := validateServiceMigrationTask(m.Task); err != nil {
		return err
	}
	if err := validateServiceMigrationState(m.State); err != nil {
		return err
	}
	if err := validateServiceMigrationKey("source placement", m.SourcePlacement); err != nil {
		return err
	}
	if err := validateServiceMigrationKey("target placement", m.TargetPlacement); err != nil {
		return err
	}
	if m.WorkerID != "" {
		if err := validateServiceMigrationKey("worker", m.WorkerID); err != nil {
			return err
		}
	}
	if len(m.ArtifactName) > 191 || len(m.CheckpointID) > serviceMigrationMaxCheckpointBytes || len(m.TargetSafetyCheckpoint) > serviceMigrationMaxCheckpointBytes {
		return errors.New("service migration artifact/checkpoint metadata exceeds fixed bounds")
	}
	if len(m.Error) > serviceMigrationMaxErrorBytes {
		return errors.New("service migration error exceeds fixed bounds")
	}
	return nil
}

func truncateServiceMigrationError(err error) string {
	if err == nil {
		return ""
	}
	text := err.Error()
	if len(text) <= serviceMigrationMaxErrorBytes {
		return text
	}
	// Byte-truncate at a UTF-8 boundary so stored operational diagnostics never
	// split a character merely because a backend or Git error was verbose.
	for len(text) > serviceMigrationMaxErrorBytes {
		_, size := utf8.DecodeLastRuneInString(text)
		text = text[:len(text)-size]
	}
	return text
}

func (s *serviceMigrationStore) eq(column string) string {
	if s.d == log.MySQL {
		exactColumn := "CONVERT(" + column + " USING utf8mb4) COLLATE utf8mb4_0900_bin"
		return column + " = ? AND " + exactColumn + " = CONVERT(? USING utf8mb4) COLLATE utf8mb4_0900_bin"
	}
	return column + " = ?"
}

func (s *serviceMigrationStore) eqArgs(values ...any) []any {
	out := make([]any, 0, len(values)*2)
	for _, value := range values {
		out = append(out, value)
		if s.d == log.MySQL {
			out = append(out, value)
		}
	}
	return out
}

func (s *serviceMigrationStore) query(query string) string {
	if !s.pg {
		return query
	}
	var b strings.Builder
	n := 0
	for _, r := range query {
		if r == '?' {
			n++
			b.WriteString(fmt.Sprintf("$%d", n))
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

func (s *serviceMigrationStore) taskWhere() string {
	return s.eq("scope") + " AND " + s.eq("task_id")
}

func (s *serviceMigrationStore) taskArgs(task string) []any {
	return s.eqArgs(s.scope, task)
}

func scanServiceMigration(scanner interface{ Scan(...any) error }, task string) (ServiceMigration, error) {
	var m ServiceMigration
	var createdMS, updatedMS int64
	if err := scanner.Scan(&m.State, &m.SourcePlacement, &m.TargetPlacement, &m.WorkerID, &m.ArtifactName, &m.CheckpointID, &m.TargetSafetyCheckpoint, &m.Error, &m.Revision, &createdMS, &updatedMS); err != nil {
		return ServiceMigration{}, err
	}
	m.Task = task
	m.CreatedAt = time.UnixMilli(createdMS).UTC()
	m.UpdatedAt = time.UnixMilli(updatedMS).UTC()
	if err := validateServiceMigration(m); err != nil {
		return ServiceMigration{}, fmt.Errorf("stored service migration is corrupt: %w", err)
	}
	return m, nil
}

const serviceMigrationColumns = "migration_state,source_placement,target_placement,worker_id,artifact_name,checkpoint_id,target_safety_checkpoint,migration_error,revision,created_ms,updated_ms"

func (s *ServiceMigrationStore) getFrom(ctx context.Context, queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, task string) (ServiceMigration, error) {
	row := queryer.QueryRowContext(ctx, s.store.query("SELECT "+serviceMigrationColumns+" FROM coder_service_migrations WHERE "+s.store.taskWhere()+" LIMIT 1"), s.store.taskArgs(task)...)
	m, err := scanServiceMigration(row, task)
	if errors.Is(err, sql.ErrNoRows) {
		return ServiceMigration{}, ErrServiceMigrationNotFound
	}
	if err != nil {
		return ServiceMigration{}, fmt.Errorf("read service migration: %w", err)
	}
	return m, nil
}

// Get reads the current migration row without taking ownership. Controllers
// and workers always re-read after a failed compare-and-swap rather than using
// this snapshot as proof that a transition is still valid.
func (s *ServiceMigrationStore) Get(ctx context.Context, task string) (ServiceMigration, error) {
	if s == nil || s.store == nil {
		return ServiceMigration{}, errors.New("service migration store is closed")
	}
	if err := validateServiceMigrationTask(task); err != nil {
		return ServiceMigration{}, err
	}
	return s.getFrom(ctx, s.store.db, task)
}

// List returns every migration row in this service scope. The table is bounded
// by explicit operator migrations rather than worker heartbeats, so a full
// projection is appropriate for the single-operator console.
func (s *ServiceMigrationStore) List(ctx context.Context) ([]ServiceMigration, error) {
	if s == nil || s.store == nil {
		return nil, errors.New("service migration store is closed")
	}
	rows, err := s.store.db.QueryContext(ctx, s.store.query("SELECT task_id,"+serviceMigrationColumns+" FROM coder_service_migrations WHERE "+s.store.eq("scope")+" ORDER BY task_id"), s.store.eqArgs(s.store.scope)...)
	if err != nil {
		return nil, fmt.Errorf("list service migrations: %w", err)
	}
	defer rows.Close()
	out := []ServiceMigration{}
	for rows.Next() {
		var task string
		var m ServiceMigration
		var createdMS, updatedMS int64
		if err := rows.Scan(&task, &m.State, &m.SourcePlacement, &m.TargetPlacement, &m.WorkerID, &m.ArtifactName, &m.CheckpointID, &m.TargetSafetyCheckpoint, &m.Error, &m.Revision, &createdMS, &updatedMS); err != nil {
			return nil, fmt.Errorf("scan service migration: %w", err)
		}
		m.Task = task
		m.CreatedAt = time.UnixMilli(createdMS).UTC()
		m.UpdatedAt = time.UnixMilli(updatedMS).UTC()
		if err := validateServiceMigration(m); err != nil {
			return nil, fmt.Errorf("stored service migration is corrupt: %w", err)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate service migrations: %w", err)
	}
	return out, nil
}

// Start creates or restarts an explicit migration request. Completed/cancelled
// rows may be reused because the table records current coordination state rather
// than a complete audit history; immutable before/after review bytes remain in
// the artifact transport and restore-history files. Failed rows are excluded:
// they may carry target-safety provenance, so recovery must use the explicit
// retry/cancel edges instead of looking like a fresh start. An already active migration is
// a conflict even if its placements match, because retrying the endpoint must
// not silently discard a worker's in-flight package step.
func (s *ServiceMigrationStore) Start(ctx context.Context, task, source, target string) (ServiceMigration, error) {
	if s == nil || s.store == nil {
		return ServiceMigration{}, errors.New("service migration store is closed")
	}
	m := ServiceMigration{Task: task, State: ServiceMigrationHold, SourcePlacement: source, TargetPlacement: target}
	if err := validateServiceMigration(m); err != nil {
		return ServiceMigration{}, err
	}
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return ServiceMigration{}, err
	}
	defer tx.Rollback()
	now := time.Now().UnixMilli()
	current, readErr := s.getFrom(ctx, tx, task)
	switch {
	case errors.Is(readErr, ErrServiceMigrationNotFound):
		insert := "INSERT INTO coder_service_migrations (scope,task_id,migration_state,source_placement,target_placement,worker_id,artifact_name,checkpoint_id,target_safety_checkpoint,migration_error,revision,created_ms,updated_ms) VALUES (?,?,'hold',?,?,'','','','','',1,?,?)"
		// INSERT arguments are wire values rather than exact-equality predicates,
		// so every identifier column receives exactly one placeholder even on MySQL.
		insertArgs := []any{s.store.scope, task, source, target, now, now}
		if _, err := tx.ExecContext(ctx, s.store.query(insert), insertArgs...); err != nil {
			// Two control planes can race first creation. The database unique key is
			// the authority; duplicate dialect error codes are deliberately not
			// parsed because either loser must simply treat the winner as active.
			return ServiceMigration{}, fmt.Errorf("%w: migration already exists or cannot be inserted", ErrServiceMigrationConflict)
		}
	case readErr != nil:
		return ServiceMigration{}, readErr
	default:
		if current.State == ServiceMigrationFailed {
			// Failed rows are provenance, not a clean restart point. They may name
			// an exported package, an in-flight import, or the target safety
			// checkpoint recorded before destructive undo; only explicit retry or
			// cancellation may choose which of those bytes is still authoritative.
			return current, fmt.Errorf("%w: failed migration requires explicit retry or cancel", ErrServiceMigrationConflict)
		}
		if current.State != ServiceMigrationCompleted && current.State != ServiceMigrationCancelled {
			return current, fmt.Errorf("%w: migration already active", ErrServiceMigrationConflict)
		}
		update := "UPDATE coder_service_migrations SET migration_state='hold',source_placement=?,target_placement=?,worker_id='',artifact_name='',checkpoint_id='',target_safety_checkpoint='',migration_error='',revision=revision+1,updated_ms=? WHERE " + s.store.taskWhere() + " AND migration_state IN ('completed','cancelled')"
		args := append([]any{source, target, now}, s.store.taskArgs(task)...)
		res, err := tx.ExecContext(ctx, s.store.query(update), args...)
		if err != nil {
			return ServiceMigration{}, err
		}
		if affected, rowsErr := res.RowsAffected(); rowsErr != nil || affected != 1 {
			return current, fmt.Errorf("%w: migration restart lost a concurrent transition", ErrServiceMigrationConflict)
		}
	}
	if err := tx.Commit(); err != nil {
		return ServiceMigration{}, err
	}
	return s.Get(ctx, task)
}

func (s *ServiceMigrationStore) transition(ctx context.Context, task, setSQL, conflictMessage string, args []any, from ...string) (ServiceMigration, error) {
	return s.transitionOwned(ctx, task, "", setSQL, conflictMessage, args, from...)
}

func (s *ServiceMigrationStore) transitionOwned(ctx context.Context, task, worker, setSQL, conflictMessage string, args []any, from ...string) (ServiceMigration, error) {
	return s.transitionOwnedRevision(ctx, task, worker, 0, setSQL, conflictMessage, args, from...)
}

func (s *ServiceMigrationStore) transitionOwnedRevision(ctx context.Context, task, worker string, expectedRevision int64, setSQL, conflictMessage string, args []any, from ...string) (ServiceMigration, error) {
	if len(from) == 0 {
		return ServiceMigration{}, errors.New("service migration transition requires a source state")
	}
	for _, state := range from {
		if err := validateServiceMigrationState(state); err != nil {
			return ServiceMigration{}, err
		}
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(from)), ",")
	where := s.store.taskWhere() + " AND migration_state IN (" + placeholders + ")"
	now := time.Now().UnixMilli()
	allArgs := append(append([]any{}, args...), now)
	allArgs = append(allArgs, s.store.taskArgs(task)...)
	for _, state := range from {
		allArgs = append(allArgs, state)
	}
	if worker != "" {
		// Stale claims can be requeued while their original worker is still
		// finishing nondeterministic filesystem/Git work. Ownership is therefore
		// part of the same SQL predicate as the state transition; otherwise the
		// old worker could overwrite the retrying worker merely by completing late.
		where += " AND " + s.store.eq("worker_id")
		allArgs = append(allArgs, s.store.eqArgs(worker)...)
	}
	if expectedRevision != 0 {
		// Workers act on a migration snapshot obtained from a scan. Comparing the
		// row revision in the same SQL update makes that snapshot part of the
		// fencing contract: a cancelled/replaced migration can otherwise return
		// to the same semantic state with a different target before a stale scan
		// claims it.
		where += " AND revision=?"
		allArgs = append(allArgs, expectedRevision)
	}
	update := "UPDATE coder_service_migrations SET " + setSQL + ",revision=revision+1,updated_ms=? WHERE " + where
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return ServiceMigration{}, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, s.store.query(update), allArgs...)
	if err != nil {
		return ServiceMigration{}, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return ServiceMigration{}, err
	}
	current, readErr := s.getFrom(ctx, tx, task)
	if readErr != nil {
		return ServiceMigration{}, readErr
	}
	if affected != 1 {
		return current, fmt.Errorf("%w: %s", ErrServiceMigrationConflict, conflictMessage)
	}
	if err := tx.Commit(); err != nil {
		return ServiceMigration{}, err
	}
	return current, nil
}

// Activate moves a routing hold into the export queue after the control plane
// has finished preflight validation. Keeping this as a separate transition
// prevents workers from racing the control plane's no-active-run check.
func (s *ServiceMigrationStore) Activate(ctx context.Context, task string) (ServiceMigration, error) {
	return s.transition(ctx, task, "migration_state='export'", "migration is not waiting for export activation", nil, ServiceMigrationHold)
}

// Claim assigns one pending step to a worker. Worker identity is diagnostic
// and fencing metadata only: the conditional SQL transition, not the process
// ID, is what prevents two scanners from owning the same step.
func (s *ServiceMigrationStore) Claim(ctx context.Context, task, expectedState, worker string, expectedRevision int64) (ServiceMigration, bool, error) {
	if expectedRevision <= 0 {
		return ServiceMigration{}, false, errors.New("service migration claim requires the scanned row revision")
	}
	if expectedState != ServiceMigrationExport && expectedState != ServiceMigrationExported && expectedState != ServiceMigrationUnlock {
		return ServiceMigration{}, false, errors.New("service migration can only claim export, import, or unlock work")
	}
	if err := validateServiceMigrationKey("worker", worker); err != nil {
		return ServiceMigration{}, false, err
	}
	next := ServiceMigrationExporting
	switch expectedState {
	case ServiceMigrationExported:
		next = ServiceMigrationImporting
	case ServiceMigrationUnlock:
		next = ServiceMigrationUnlocking
	}
	m, err := s.transitionOwnedRevision(ctx, task, "", expectedRevision, "migration_state='"+next+"',worker_id=?", "migration step is no longer available", []any{worker}, expectedState)
	if errors.Is(err, ErrServiceMigrationConflict) {
		current, readErr := s.Get(ctx, task)
		if readErr != nil {
			return ServiceMigration{}, false, readErr
		}
		return current, false, nil
	}
	if err != nil {
		return ServiceMigration{}, false, err
	}
	return m, true, nil
}

// RenewClaim refreshes the liveness timestamp of an owned long-running step
// without changing its semantic revision. Export/import of a bounded but large
// checkout can legitimately exceed the crash-requeue interval; renewal keeps a
// live worker from being raced by a duplicate scanner while preserving exact
// ownership fencing if the process actually stops renewing.
func (s *ServiceMigrationStore) RenewClaim(ctx context.Context, task, worker, state string) error {
	if state != ServiceMigrationExporting && state != ServiceMigrationImporting && state != ServiceMigrationUnlocking {
		return errors.New("service migration renewal requires a claimed working state")
	}
	if err := validateServiceMigrationKey("worker", worker); err != nil {
		return err
	}
	update := "UPDATE coder_service_migrations SET updated_ms=? WHERE " + s.store.taskWhere() + " AND migration_state=? AND " + s.store.eq("worker_id")
	args := append([]any{time.Now().UnixMilli()}, s.store.taskArgs(task)...)
	args = append(args, state)
	args = append(args, s.store.eqArgs(worker)...)
	res, err := s.store.db.ExecContext(ctx, s.store.query(update), args...)
	if err != nil {
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected != 1 {
		return fmt.Errorf("%w: migration claim ownership changed", ErrServiceMigrationConflict)
	}
	return nil
}

// CompleteExport records the immutable package artifact and checkpoint chosen
// by the exporting worker. The artifact/checkpoint names are metadata only;
// artifact digest verification happens when the package is read.
func (s *ServiceMigrationStore) CompleteExport(ctx context.Context, task, worker, artifactName, checkpointID string) (ServiceMigration, error) {
	if artifactName == "" || len(artifactName) > 191 || checkpointID == "" || len(checkpointID) > serviceMigrationMaxCheckpointBytes {
		return ServiceMigration{}, errors.New("service migration export completion requires bounded artifact and checkpoint metadata")
	}
	if err := validateServiceMigrationKey("worker", worker); err != nil {
		return ServiceMigration{}, err
	}
	return s.transitionOwned(ctx, task, worker, "migration_state='exported',artifact_name=?,checkpoint_id=?,migration_error=''", "export was cancelled, retried, or completed by another transition", []any{artifactName, checkpointID}, ServiceMigrationExporting)
}

// CompleteImport records that the target worker finished restore-package
// application. The target safety checkpoint is mandatory because import is a
// destructive workspace operation even when it exactly reproduces the source
// bytes; operators must always have a local rollback point on the target.
func (s *ServiceMigrationStore) CompleteImport(ctx context.Context, task, worker, targetSafetyCheckpoint string) (ServiceMigration, error) {
	if targetSafetyCheckpoint == "" || len(targetSafetyCheckpoint) > serviceMigrationMaxCheckpointBytes {
		return ServiceMigration{}, errors.New("service migration import completion requires a target safety checkpoint")
	}
	if err := validateServiceMigrationKey("worker", worker); err != nil {
		return ServiceMigration{}, err
	}
	return s.transitionOwned(ctx, task, worker, "migration_state='imported',target_safety_checkpoint=?,migration_error=''", "import was failed or completed by another transition", []any{targetSafetyCheckpoint}, ServiceMigrationImporting)
}

// RecordImportSafety persists the target rollback checkpoint before any file
// mutation. If the worker crashes during restore, retry or operator inspection
// can still identify the exact pre-import target state even though the step has
// not yet completed.
func (s *ServiceMigrationStore) RecordImportSafety(ctx context.Context, task, worker, targetSafetyCheckpoint string) (ServiceMigration, error) {
	if targetSafetyCheckpoint == "" || len(targetSafetyCheckpoint) > serviceMigrationMaxCheckpointBytes {
		return ServiceMigration{}, errors.New("service migration import safety checkpoint is required")
	}
	if err := validateServiceMigrationKey("worker", worker); err != nil {
		return ServiceMigration{}, err
	}
	return s.transitionOwned(ctx, task, worker, "target_safety_checkpoint=?", "import safety checkpoint cannot be recorded after ownership changed", []any{targetSafetyCheckpoint}, ServiceMigrationImporting)
}

// MarkFailed turns a worker-reported step failure into an operator-visible
// retryable terminal state. The migration does not automatically retry forever:
// transport corruption, missing Git objects and destructive-restore preflights
// need deterministic operator visibility instead of a hot failure loop.
func (s *ServiceMigrationStore) MarkFailed(ctx context.Context, task, worker string, cause error) (ServiceMigration, error) {
	if err := validateServiceMigrationKey("worker", worker); err != nil {
		return ServiceMigration{}, err
	}
	text := truncateServiceMigrationError(cause)
	return s.transitionOwned(ctx, task, worker, "migration_state='failed',migration_error=?", "migration is no longer in a failure-reportable step", []any{text}, ServiceMigrationExporting, ServiceMigrationImporting)
}

// RequestUnlock turns a post-mutation import failure into an explicit target
// rollback branch. The safety checkpoint is the durable proof that import had
// a pre-mutation target state worth returning to; without it cancellation is
// already legal and unlock would be meaningless. The original import error is
// deliberately preserved while the branch waits/runs so operators can still
// see why recovery was needed. A failed unlock can be requested again through
// the same idempotent edge after the operator fixes the local obstacle.
func (s *ServiceMigrationStore) RequestUnlock(ctx context.Context, task string) (ServiceMigration, error) {
	current, err := s.Get(ctx, task)
	if err != nil {
		return ServiceMigration{}, err
	}
	switch current.State {
	case ServiceMigrationUnlock, ServiceMigrationUnlocking:
		return current, nil
	case ServiceMigrationFailed, ServiceMigrationUnlockFailed:
		if current.ArtifactName == "" || current.CheckpointID == "" || current.TargetSafetyCheckpoint == "" {
			return current, fmt.Errorf("%w: migration unlock requires the exported package checkpoint and pre-import target safety checkpoint", ErrServiceMigrationConflict)
		}
		return s.transition(ctx, task, "migration_state='unlock',worker_id=''", "migration is not waiting for unlock recovery", nil, current.State)
	default:
		return current, fmt.Errorf("%w: only a failed post-mutation import or failed unlock can be unlocked", ErrServiceMigrationConflict)
	}
}

// CompleteUnlock means the target worker has restored both the checkout and
// its pre-import workspace metadata. Entering the ordinary cancelling state
// reuses the existing control-plane handshake that aborts the framework hold,
// removes package bytes and marks the migration cancelled; duplicating that
// routing logic here would create a second cancellation protocol.
func (s *ServiceMigrationStore) CompleteUnlock(ctx context.Context, task, worker string) (ServiceMigration, error) {
	if err := validateServiceMigrationKey("worker", worker); err != nil {
		return ServiceMigration{}, err
	}
	return s.transitionOwned(ctx, task, worker, "migration_state='cancelling',worker_id='',migration_error=''", "unlock was failed or completed by another transition", nil, ServiceMigrationUnlocking)
}

// MarkUnlockFailed is distinct from MarkFailed because the recovery branches
// are not interchangeable: retrying import after the operator chose unlock
// would apply exactly the destructive package the operator asked to discard.
func (s *ServiceMigrationStore) MarkUnlockFailed(ctx context.Context, task, worker string, cause error) (ServiceMigration, error) {
	if err := validateServiceMigrationKey("worker", worker); err != nil {
		return ServiceMigration{}, err
	}
	text := truncateServiceMigrationError(cause)
	return s.transitionOwned(ctx, task, worker, "migration_state='unlock_failed',migration_error=?", "migration is no longer in an unlock step", []any{text}, ServiceMigrationUnlocking)
}

// Retry requeues a failed migration at the last step whose inputs are still
// well-defined. Export failures start a fresh package generation; failures
// after export completion resume target import with the already committed
// immutable package so retry cannot silently change the bytes being applied.
// Retry is also the deliberate escape from an unlock branch before that branch
// commits: import is already specified as re-enterable over a partially
// restored target, while the first pre-import safety/metadata evidence remains
// intact for any future recovery decision.
func (s *ServiceMigrationStore) Retry(ctx context.Context, task string) (ServiceMigration, error) {
	current, err := s.Get(ctx, task)
	if err != nil {
		return ServiceMigration{}, err
	}
	if current.State == ServiceMigrationUnlock || current.State == ServiceMigrationUnlockFailed {
		if current.ArtifactName == "" || current.CheckpointID == "" || current.TargetSafetyCheckpoint == "" {
			return current, fmt.Errorf("%w: migration unlock recovery metadata is incomplete", ErrServiceMigrationConflict)
		}
		return s.transition(ctx, task, "migration_state='exported',worker_id='',migration_error=''", "migration unlock recovery is no longer retryable", nil, current.State)
	}
	if current.State != ServiceMigrationFailed {
		return current, fmt.Errorf("%w: only a failed migration or unlock recovery branch can be retried", ErrServiceMigrationConflict)
	}
	// Export failure and import failure need different retries. A missing
	// artifact/checkpoint pair means export never committed its immutable
	// package, so the source can safely publish a fresh one. Once both fields
	// exist, failure necessarily happened after export completion; restarting at
	// exported preserves that exact package and, crucially, any target safety
	// checkpoint already recorded before a partial destructive import.
	if current.ArtifactName != "" && current.CheckpointID != "" {
		return s.transition(ctx, task, "migration_state='exported',worker_id='',migration_error=''", "only a failed migration can be retried", nil, ServiceMigrationFailed)
	}
	if current.ArtifactName == "" && current.CheckpointID == "" {
		return s.transition(ctx, task, "migration_state='export',worker_id='',artifact_name='',checkpoint_id='',target_safety_checkpoint='',migration_error=''", "only a failed migration can be retried", nil, ServiceMigrationFailed)
	}
	return current, fmt.Errorf("%w: migration package metadata is partially corrupt", ErrServiceMigrationConflict)
}

// RequestCancel freezes migration progress before a worker owns a package
// step. Export/import claims are deliberately excluded: export is read-only
// but may still be publishing its large artifact, so cancelling underneath it
// could orphan bytes after the control plane's cleanup; import is destructive
// and cannot be undone atomically. The operator can retry cancellation as soon
// as the deterministic claim completes, fails, or is requeued as abandoned.
func (s *ServiceMigrationStore) RequestCancel(ctx context.Context, task string) (ServiceMigration, error) {
	currentBefore, readBeforeErr := s.Get(ctx, task)
	if readBeforeErr != nil {
		return ServiceMigration{}, readBeforeErr
	}
	if currentBefore.State == ServiceMigrationExported && currentBefore.TargetSafetyCheckpoint != "" {
		// A row can return to exported through stale-claim requeue or retry after
		// import already recorded its pre-destructive safety checkpoint. The state
		// name alone no longer proves a clean package-only stage, so cancellation
		// must fail closed instead of restoring source routing over a possibly
		// partially replaced target checkout.
		return currentBefore, fmt.Errorf("%w: migration import mutation may already have begun", ErrServiceMigrationConflict)
	}
	m, err := s.transition(ctx, task, "migration_state='cancelling',migration_error=''", "migration can be cancelled only while no worker owns a package step", nil, ServiceMigrationHold, ServiceMigrationExport, ServiceMigrationExported)
	if errors.Is(err, ErrServiceMigrationConflict) {
		current, readErr := s.Get(ctx, task)
		if readErr != nil {
			return ServiceMigration{}, readErr
		}
		if current.State == ServiceMigrationCancelling || current.State == ServiceMigrationCancelled {
			return current, nil
		}
		exportFailedBeforePackage := current.State == ServiceMigrationFailed && current.ArtifactName == "" && current.CheckpointID == ""
		importFailedBeforeMutation := current.State == ServiceMigrationFailed && current.ArtifactName != "" && current.CheckpointID != "" && current.TargetSafetyCheckpoint == ""
		if exportFailedBeforePackage || importFailedBeforeMutation {
			// The destructive import contract records the target safety checkpoint
			// before Undo. Absence of that field is therefore proof—not merely a
			// heuristic—that no target mutation began, even though a package had
			// already been published. Cancellation remains forbidden once the
			// safety checkpoint exists because undo may already be half applied.
			return s.transition(ctx, task, "migration_state='cancelling',migration_error=''", "migration can be cancelled only before import mutation", nil, ServiceMigrationFailed)
		}
		return current, err
	}
	return m, err
}

// MarkCancelled completes the cancellation handshake after the control plane
// has released the framework routing hold back to the source placement.
func (s *ServiceMigrationStore) MarkCancelled(ctx context.Context, task string) (ServiceMigration, error) {
	return s.transition(ctx, task, "migration_state='cancelled',worker_id=''", "migration is not waiting for cancellation completion", nil, ServiceMigrationCancelling)
}

// MarkCompleted completes the migration after the framework routing authority
// is already active at the target. Ordering is deliberate: a crash before this
// final row update merely leaves an imported row that the controller can finish
// idempotently, while admitting work to the target never happens before the
// package application transition has committed.
func (s *ServiceMigrationStore) MarkCompleted(ctx context.Context, task string) (ServiceMigration, error) {
	return s.transition(ctx, task, "migration_state='completed',migration_error=''", "migration package import has not completed", nil, ServiceMigrationImported)
}

// RequeueStaleClaims returns abandoned claimed steps to their deterministic
// pre-claim state. Exporting goes back to export because package publication
// may never have committed; importing goes back to exported because import is
// written to be re-runnable from the same immutable package. Unclaimed states
// and terminal/cancellation states are untouched.
func (s *ServiceMigrationStore) RequeueStaleClaims(ctx context.Context, before time.Time) error {
	if s == nil || s.store == nil {
		return errors.New("service migration store is closed")
	}
	cutoff := before.UnixMilli()
	for _, pair := range [][2]string{{ServiceMigrationExporting, ServiceMigrationExport}, {ServiceMigrationImporting, ServiceMigrationExported}, {ServiceMigrationUnlocking, ServiceMigrationUnlock}} {
		update := "UPDATE coder_service_migrations SET migration_state=?,worker_id='',revision=revision+1,updated_ms=? WHERE " + s.store.eq("scope") + " AND migration_state=? AND updated_ms<?"
		args := append([]any{pair[1], time.Now().UnixMilli()}, s.store.eqArgs(s.store.scope)...)
		args = append(args, pair[0], cutoff)
		if _, err := s.store.db.ExecContext(ctx, s.store.query(update), args...); err != nil {
			return fmt.Errorf("requeue stale service migration claim: %w", err)
		}
	}
	return nil
}

// ServiceMigrationStaleBefore exposes the fixed claim timeout for controllers
// without making the duration a second independent configuration surface.
func ServiceMigrationStaleBefore(now time.Time) time.Time {
	return now.Add(-serviceMigrationWorkerStaleAfter)
}

func (s *ServiceStore) serviceMigrations() (*ServiceMigrationStore, error) {
	if s == nil || s.migrations == nil {
		return nil, errors.New("service migration coordination is unavailable for this store")
	}
	return s.migrations, nil
}

// ServiceMigration delegates the embedded coordination store while preserving
// the same closed/unavailable error shape as the other ServiceStore-backed
// product transports.
func (s *ServiceStore) ServiceMigration(ctx context.Context, task string) (ServiceMigration, error) {
	store, err := s.serviceMigrations()
	if err != nil {
		return ServiceMigration{}, err
	}
	return store.Get(ctx, task)
}

func (s *ServiceStore) ListServiceMigrations(ctx context.Context) ([]ServiceMigration, error) {
	store, err := s.serviceMigrations()
	if err != nil {
		return nil, err
	}
	return store.List(ctx)
}

func (s *ServiceStore) StartServiceMigration(ctx context.Context, task, source, target string) (ServiceMigration, error) {
	store, err := s.serviceMigrations()
	if err != nil {
		return ServiceMigration{}, err
	}
	return store.Start(ctx, task, source, target)
}

func (s *ServiceStore) ActivateServiceMigration(ctx context.Context, task string) (ServiceMigration, error) {
	store, err := s.serviceMigrations()
	if err != nil {
		return ServiceMigration{}, err
	}
	return store.Activate(ctx, task)
}

func (s *ServiceStore) ClaimServiceMigration(ctx context.Context, task, state, worker string, expectedRevision int64) (ServiceMigration, bool, error) {
	store, err := s.serviceMigrations()
	if err != nil {
		return ServiceMigration{}, false, err
	}
	return store.Claim(ctx, task, state, worker, expectedRevision)
}

func (s *ServiceStore) CompleteServiceMigrationExport(ctx context.Context, task, worker, artifactName, checkpointID string) (ServiceMigration, error) {
	store, err := s.serviceMigrations()
	if err != nil {
		return ServiceMigration{}, err
	}
	return store.CompleteExport(ctx, task, worker, artifactName, checkpointID)
}

func (s *ServiceStore) CompleteServiceMigrationImport(ctx context.Context, task, worker, targetSafetyCheckpoint string) (ServiceMigration, error) {
	store, err := s.serviceMigrations()
	if err != nil {
		return ServiceMigration{}, err
	}
	return store.CompleteImport(ctx, task, worker, targetSafetyCheckpoint)
}

func (s *ServiceStore) RecordServiceMigrationImportSafety(ctx context.Context, task, worker, targetSafetyCheckpoint string) (ServiceMigration, error) {
	store, err := s.serviceMigrations()
	if err != nil {
		return ServiceMigration{}, err
	}
	return store.RecordImportSafety(ctx, task, worker, targetSafetyCheckpoint)
}

func (s *ServiceStore) FailServiceMigration(ctx context.Context, task, worker string, cause error) (ServiceMigration, error) {
	store, err := s.serviceMigrations()
	if err != nil {
		return ServiceMigration{}, err
	}
	return store.MarkFailed(ctx, task, worker, cause)
}

func (s *ServiceStore) RequestServiceMigrationUnlock(ctx context.Context, task string) (ServiceMigration, error) {
	store, err := s.serviceMigrations()
	if err != nil {
		return ServiceMigration{}, err
	}
	return store.RequestUnlock(ctx, task)
}

func (s *ServiceStore) CompleteServiceMigrationUnlock(ctx context.Context, task, worker string) (ServiceMigration, error) {
	store, err := s.serviceMigrations()
	if err != nil {
		return ServiceMigration{}, err
	}
	return store.CompleteUnlock(ctx, task, worker)
}

func (s *ServiceStore) FailServiceMigrationUnlock(ctx context.Context, task, worker string, cause error) (ServiceMigration, error) {
	store, err := s.serviceMigrations()
	if err != nil {
		return ServiceMigration{}, err
	}
	return store.MarkUnlockFailed(ctx, task, worker, cause)
}

func (s *ServiceStore) RetryServiceMigration(ctx context.Context, task string) (ServiceMigration, error) {
	store, err := s.serviceMigrations()
	if err != nil {
		return ServiceMigration{}, err
	}
	return store.Retry(ctx, task)
}

func (s *ServiceStore) CancelServiceMigration(ctx context.Context, task string) (ServiceMigration, error) {
	store, err := s.serviceMigrations()
	if err != nil {
		return ServiceMigration{}, err
	}
	return store.RequestCancel(ctx, task)
}

func (s *ServiceStore) CompleteCancelledServiceMigration(ctx context.Context, task string) (ServiceMigration, error) {
	store, err := s.serviceMigrations()
	if err != nil {
		return ServiceMigration{}, err
	}
	return store.MarkCancelled(ctx, task)
}

func (s *ServiceStore) CompleteServiceMigration(ctx context.Context, task string) (ServiceMigration, error) {
	store, err := s.serviceMigrations()
	if err != nil {
		return ServiceMigration{}, err
	}
	return store.MarkCompleted(ctx, task)
}

func (s *ServiceStore) RenewServiceMigrationClaim(ctx context.Context, task, worker, state string) error {
	store, err := s.serviceMigrations()
	if err != nil {
		return err
	}
	return store.RenewClaim(ctx, task, worker, state)
}

func (s *ServiceStore) RequeueStaleServiceMigrationClaims(ctx context.Context, before time.Time) error {
	store, err := s.serviceMigrations()
	if err != nil {
		return err
	}
	return store.RequeueStaleClaims(ctx, before)
}

// ServicePlacementDecommission is a permanent product tombstone for one opaque
// execution-domain identity. Placement identities are random scheduling tokens,
// not operator-owned names, so retirement deliberately has no "undecommission"
// transition: recovery means creating or choosing a fresh execution domain and
// migrating task assignments there explicitly.
type ServicePlacementDecommission struct {
	Placement string    `json:"placement"`
	CreatedAt time.Time `json:"created_at"`
}

func servicePlacementDecommissionDDL(d log.SQLDialect) string {
	key, opts := "TEXT", ""
	if d == log.MySQL {
		key, opts = "VARCHAR(191)", " ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin"
	}
	return `CREATE TABLE IF NOT EXISTS coder_service_decommissioned_placements (
    scope ` + key + ` NOT NULL,
    placement ` + key + ` NOT NULL,
    created_ms BIGINT NOT NULL,
    PRIMARY KEY (scope, placement)
)` + opts
}

// DecommissionPlacement records the durable tombstone idempotently. The safe
// assignment precondition is enforced by Service because the framework owns the
// assignment table; this store method deliberately performs only the atomic
// product tombstone write.
func (s *ServiceMigrationStore) DecommissionPlacement(ctx context.Context, placement string) error {
	if err := validateServiceMigrationKey("placement", placement); err != nil {
		return err
	}
	query := "INSERT INTO coder_service_decommissioned_placements (scope,placement,created_ms) VALUES (?,?,?)"
	args := []any{s.store.scope, placement, time.Now().UnixMilli()}
	if s.store.d == log.MySQL {
		query = "INSERT IGNORE" + query[len("INSERT"):]
	} else {
		query += " ON CONFLICT(scope,placement) DO NOTHING"
	}
	_, err := s.store.db.ExecContext(ctx, s.store.query(query), args...)
	if err != nil {
		return fmt.Errorf("decommission service placement: %w", err)
	}
	return nil
}

// PlacementDecommissioned reports whether the exact execution-domain identity
// is permanently retired. Equality remains exact/case-sensitive, matching the
// framework placement contract.
func (s *ServiceMigrationStore) PlacementDecommissioned(ctx context.Context, placement string) (bool, error) {
	if err := validateServiceMigrationKey("placement", placement); err != nil {
		return false, err
	}
	query := "SELECT COUNT(*) FROM coder_service_decommissioned_placements WHERE " + s.store.eq("scope") + " AND " + s.store.eq("placement")
	args := append(s.store.eqArgs(s.store.scope), s.store.eqArgs(placement)...)
	var count int
	if err := s.store.db.QueryRowContext(ctx, s.store.query(query), args...).Scan(&count); err != nil {
		return false, fmt.Errorf("inspect service placement decommission: %w", err)
	}
	return count != 0, nil
}

// ListPlacementDecommissions exposes tombstones for console inspection. They
// are intentionally small operational rows, not an audit of every worker stop.
func (s *ServiceMigrationStore) ListPlacementDecommissions(ctx context.Context) ([]ServicePlacementDecommission, error) {
	query := "SELECT placement,created_ms FROM coder_service_decommissioned_placements WHERE " + s.store.eq("scope") + " ORDER BY placement"
	args := s.store.eqArgs(s.store.scope)
	rows, err := s.store.db.QueryContext(ctx, s.store.query(query), args...)
	if err != nil {
		return nil, fmt.Errorf("list service placement decommissions: %w", err)
	}
	defer rows.Close()
	var out []ServicePlacementDecommission
	for rows.Next() {
		var row ServicePlacementDecommission
		var ms int64
		if err := rows.Scan(&row.Placement, &ms); err != nil {
			return nil, err
		}
		row.CreatedAt = time.UnixMilli(ms).UTC()
		out = append(out, row)
	}
	return out, rows.Err()
}

func (s *ServiceStore) DecommissionServicePlacement(ctx context.Context, placement string) error {
	// The tombstone table belongs to the migration lifecycle, while future
	// remote-intake rows belong to provisioning. Routing the write through the
	// provisioning store is intentional: both admission and retirement share
	// its short lifecycle critical section, closing the cross-table race that
	// either table-specific store could not close on its own.
	store, err := s.serviceProvisions()
	if err != nil {
		return err
	}
	return store.store.decommissionPlacementGuarded(ctx, placement)
}

func (s *ServiceStore) ServicePlacementDecommissioned(ctx context.Context, placement string) (bool, error) {
	store, err := s.serviceMigrations()
	if err != nil {
		return false, err
	}
	return store.PlacementDecommissioned(ctx, placement)
}

func (s *ServiceStore) ListServicePlacementDecommissions(ctx context.Context) ([]ServicePlacementDecommission, error) {
	store, err := s.serviceMigrations()
	if err != nil {
		return nil, err
	}
	return store.ListPlacementDecommissions(ctx)
}
