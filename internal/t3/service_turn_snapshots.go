package t3

import (
	"context"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/threads3/threads3/log"
)

const (
	serviceTurnSnapshotMaxBoundaryBytes = 128
	serviceTurnSnapshotMaxThreadBytes   = 1024
	serviceTurnSnapshotMaxErrorBytes    = 4096
)

// ErrServiceTurnSnapshotNotFound means no service-side completed-turn file
// snapshot was recorded for this exact durable input boundary. Absence is a
// correctness boundary for branching, not something the console may paper over
// by copying the mutable current checkout.
var ErrServiceTurnSnapshotNotFound = errors.New("service turn snapshot not found")

// ServiceTurnSnapshot associates one completed input boundary with the
// whole-worktree checkpoint captured while the workspace execution lock was
// still held. Checkpoint is empty only when Error explains why capture failed;
// branch creation treats both absent rows and error rows as unavailable.
type ServiceTurnSnapshot struct {
	Task          string    `json:"task"`
	Thread        string    `json:"thread"`
	BoundaryEntry string    `json:"boundary_entry"`
	Checkpoint    string    `json:"checkpoint,omitempty"`
	Error         string    `json:"error,omitempty"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

func serviceTurnSnapshotDDL(d log.SQLDialect) string {
	key, text, opts := "TEXT", "TEXT", ""
	if d == log.MySQL {
		key, text, opts = "VARCHAR(191)", "TEXT", " ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin"
	}
	return `CREATE TABLE IF NOT EXISTS coder_service_turn_snapshots (
    scope ` + key + ` NOT NULL,
    task_id ` + key + ` NOT NULL,
    thread_id ` + text + ` NOT NULL,
    boundary_entry VARCHAR(128) NOT NULL,
    checkpoint_id VARCHAR(24) NOT NULL,
    snapshot_error VARCHAR(4096) NOT NULL,
    created_ms BIGINT NOT NULL,
    updated_ms BIGINT NOT NULL,
    PRIMARY KEY (scope, task_id, boundary_entry)
)` + opts
}

type serviceTurnSnapshotStore struct {
	db    *sql.DB
	d     log.SQLDialect
	scope string
	pg    bool
}

// ServiceTurnSnapshotStore is the product-owned SQL index for branchable
// file snapshots. The Git objects remain in the execution domain's repository;
// this table is routing/discovery metadata and never a remote-file transport.
type ServiceTurnSnapshotStore struct {
	store *serviceTurnSnapshotStore
}

func newServiceTurnSnapshotStore(ctx context.Context, db *sql.DB, d log.SQLDialect, scope string) (*ServiceTurnSnapshotStore, error) {
	if db == nil {
		return nil, errors.New("service turn snapshot store database is required")
	}
	if err := validateServiceMigrationKey("scope", scope); err != nil {
		return nil, err
	}
	store := &serviceTurnSnapshotStore{db: db, d: d, scope: scope, pg: d == log.Postgres}
	if _, err := db.ExecContext(ctx, serviceTurnSnapshotDDL(d)); err != nil {
		return nil, fmt.Errorf("initialize service turn snapshot schema: %w", err)
	}
	return &ServiceTurnSnapshotStore{store: store}, nil
}

// truncateServiceTurnSnapshotError enforces the byte budget without splitting
// a UTF-8 rune. Git/tool errors often include operator-controlled filenames,
// and a byte-sliced partial rune would fail validation so hard that even the
// failure evidence row disappeared.
func truncateServiceTurnSnapshotError(value string) string {
	for len(value) > serviceTurnSnapshotMaxErrorBytes && value != "" {
		_, size := utf8.DecodeLastRuneInString(value)
		value = value[:len(value)-size]
	}
	return value
}

func validateServiceTurnSnapshotText(label, value string, limit int, required bool) error {
	if value == "" {
		if required {
			return fmt.Errorf("service turn snapshot %s is empty", label)
		}
		return nil
	}
	if len(value) > limit {
		return fmt.Errorf("service turn snapshot %s exceeds %d bytes", label, limit)
	}
	if !utf8.ValidString(value) {
		return fmt.Errorf("service turn snapshot %s must be valid UTF-8", label)
	}
	if strings.ContainsRune(value, '\x00') {
		return fmt.Errorf("service turn snapshot %s must not contain NUL", label)
	}
	return nil
}

func validateServiceTurnSnapshot(snapshot ServiceTurnSnapshot) error {
	if err := validateServiceMigrationKey("task", snapshot.Task); err != nil {
		return err
	}
	if err := validateServiceTurnSnapshotText("thread", snapshot.Thread, serviceTurnSnapshotMaxThreadBytes, true); err != nil {
		return err
	}
	if err := validateServiceTurnSnapshotText("boundary entry", snapshot.BoundaryEntry, serviceTurnSnapshotMaxBoundaryBytes, true); err != nil {
		return err
	}
	if err := validateServiceTurnSnapshotText("error", snapshot.Error, serviceTurnSnapshotMaxErrorBytes, false); err != nil {
		return err
	}
	if snapshot.Error != "" {
		if snapshot.Checkpoint != "" {
			return errors.New("service turn snapshot cannot contain both checkpoint and error")
		}
		return nil
	}
	if len(snapshot.Checkpoint) != 24 {
		return errors.New("service turn snapshot checkpoint must be 24 hex characters")
	}
	if _, err := hex.DecodeString(snapshot.Checkpoint); err != nil {
		return errors.New("service turn snapshot checkpoint must be hex")
	}
	return nil
}

func (s *serviceTurnSnapshotStore) eq(column string) string {
	if s.d == log.MySQL {
		exactColumn := "CONVERT(" + column + " USING utf8mb4) COLLATE utf8mb4_0900_bin"
		return column + " = ? AND " + exactColumn + " = CONVERT(? USING utf8mb4) COLLATE utf8mb4_0900_bin"
	}
	return column + " = ?"
}

func (s *serviceTurnSnapshotStore) eqArgs(values ...any) []any {
	out := make([]any, 0, len(values)*2)
	for _, value := range values {
		out = append(out, value)
		if s.d == log.MySQL {
			out = append(out, value)
		}
	}
	return out
}

func (s *serviceTurnSnapshotStore) query(query string) string {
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

func scanServiceTurnSnapshot(scanner interface{ Scan(...any) error }) (ServiceTurnSnapshot, error) {
	var snapshot ServiceTurnSnapshot
	var createdMS, updatedMS int64
	if err := scanner.Scan(&snapshot.Thread, &snapshot.BoundaryEntry, &snapshot.Checkpoint, &snapshot.Error, &createdMS, &updatedMS); err != nil {
		return ServiceTurnSnapshot{}, err
	}
	snapshot.CreatedAt = time.UnixMilli(createdMS).UTC()
	snapshot.UpdatedAt = time.UnixMilli(updatedMS).UTC()
	return snapshot, nil
}

// Record replaces the row for one immutable input boundary in a transaction.
// Replacement is deliberate: a checkpoint creation failure may be retryable on
// a later completion/replay. Callers that must preserve a successful immutable
// checkpoint check it before recording, as captureTurnSnapshot does; making the
// store itself silently ignore writes would hide genuine replacement mistakes.
func (s *ServiceTurnSnapshotStore) Record(ctx context.Context, snapshot ServiceTurnSnapshot) error {
	if s == nil || s.store == nil {
		return errors.New("service turn snapshot store is required")
	}
	if err := validateServiceTurnSnapshot(snapshot); err != nil {
		return err
	}
	if snapshot.CreatedAt.IsZero() {
		snapshot.CreatedAt = time.Now().UTC()
	}
	snapshot.UpdatedAt = time.Now().UTC()
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	where := " WHERE scope = ? AND " + s.store.eq("task_id") + " AND " + s.store.eq("boundary_entry")
	deleteArgs := append([]any{s.store.scope}, s.store.eqArgs(snapshot.Task, snapshot.BoundaryEntry)...)
	if _, err := tx.ExecContext(ctx, s.store.query("DELETE FROM coder_service_turn_snapshots"+where), deleteArgs...); err != nil {
		return fmt.Errorf("replace service turn snapshot: %w", err)
	}
	insert := "INSERT INTO coder_service_turn_snapshots (scope,task_id,thread_id,boundary_entry,checkpoint_id,snapshot_error,created_ms,updated_ms) VALUES (?,?,?,?,?,?,?,?)"
	if _, err := tx.ExecContext(ctx, s.store.query(insert), s.store.scope, snapshot.Task, snapshot.Thread, snapshot.BoundaryEntry, snapshot.Checkpoint, snapshot.Error, snapshot.CreatedAt.UnixMilli(), snapshot.UpdatedAt.UnixMilli()); err != nil {
		return fmt.Errorf("record service turn snapshot: %w", err)
	}
	return tx.Commit()
}

// Lookup returns the exact snapshot row for one durable input-await entry.
func (s *ServiceTurnSnapshotStore) Lookup(ctx context.Context, task, boundary string) (ServiceTurnSnapshot, error) {
	if s == nil || s.store == nil {
		return ServiceTurnSnapshot{}, errors.New("service turn snapshot store is required")
	}
	where := " WHERE scope = ? AND " + s.store.eq("task_id") + " AND " + s.store.eq("boundary_entry")
	args := append([]any{s.store.scope}, s.store.eqArgs(task, boundary)...)
	row := s.store.db.QueryRowContext(ctx, s.store.query("SELECT thread_id,boundary_entry,checkpoint_id,snapshot_error,created_ms,updated_ms FROM coder_service_turn_snapshots"+where), args...)
	snapshot, err := scanServiceTurnSnapshot(row)
	if errors.Is(err, sql.ErrNoRows) {
		return ServiceTurnSnapshot{}, ErrServiceTurnSnapshotNotFound
	}
	if err != nil {
		return ServiceTurnSnapshot{}, err
	}
	snapshot.Task = task
	return snapshot, nil
}

// List returns newest-first snapshot metadata for one task. Limit is applied
// by the caller because portable SQL top/N spelling differs. Rows are small
// metadata, but the default is still bounded so corrupt or runaway history
// cannot turn one detail projection into an unbounded SQL read.
func (s *ServiceTurnSnapshotStore) List(ctx context.Context, task string, limit int) ([]ServiceTurnSnapshot, error) {
	if s == nil || s.store == nil {
		return nil, errors.New("service turn snapshot store is required")
	}
	if limit <= 0 {
		limit = 10000
	}
	where := " WHERE scope = ? AND " + s.store.eq("task_id") + " ORDER BY created_ms DESC,boundary_entry DESC"
	args := append([]any{s.store.scope}, s.store.eqArgs(task)...)
	rows, err := s.store.db.QueryContext(ctx, s.store.query("SELECT thread_id,boundary_entry,checkpoint_id,snapshot_error,created_ms,updated_ms FROM coder_service_turn_snapshots"+where), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]ServiceTurnSnapshot, 0, limit)
	for rows.Next() {
		snapshot, err := scanServiceTurnSnapshot(rows)
		if err != nil {
			return nil, err
		}
		snapshot.Task = task
		out = append(out, snapshot)
		if len(out) >= limit {
			break
		}
	}
	return out, rows.Err()
}

// CheckpointIDs returns the distinct successful snapshot checkpoint IDs for one
// task in deterministic order. Error rows and empty checkpoints are excluded
// because they are already unavailable branch state and have no Git refs to
// transport. The limit is a transport/conservation bound enforced by the
// caller; SQL LIMIT keeps the scan bounded instead of materializing an
// unbounded history merely to learn that the bound was exceeded. Exactly limit
// rows may mean truncation, so callers that need certainty should ask for
// their maximum plus one and fail when it is reached.
func (s *ServiceTurnSnapshotStore) CheckpointIDs(ctx context.Context, task string, limit int) ([]string, error) {
	if s == nil || s.store == nil {
		return nil, errors.New("service turn snapshot store is required")
	}
	if limit <= 0 {
		limit = 10000
	}
	where := " WHERE scope = ? AND " + s.store.eq("task_id") + " AND checkpoint_id <> '' AND snapshot_error = '' ORDER BY checkpoint_id LIMIT ?"
	args := append(append([]any{s.store.scope}, s.store.eqArgs(task)...), limit)
	rows, err := s.store.db.QueryContext(ctx, s.store.query("SELECT DISTINCT checkpoint_id FROM coder_service_turn_snapshots"+where), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]string, 0, limit)
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

// Delete removes the exact product metadata row for one unpublished failed
// branch creation. It is deliberately not used for ordinary task cleanup: once
// a workspace record is visible, snapshot rows are audit/evidence metadata even
// if the local Git refs later become unavailable.
func (s *ServiceTurnSnapshotStore) Delete(ctx context.Context, task, boundary string) error {
	if s == nil || s.store == nil {
		return errors.New("service turn snapshot store is required")
	}
	where := " WHERE scope = ? AND " + s.store.eq("task_id") + " AND " + s.store.eq("boundary_entry")
	args := append([]any{s.store.scope}, s.store.eqArgs(task, boundary)...)
	if _, err := s.store.db.ExecContext(ctx, s.store.query("DELETE FROM coder_service_turn_snapshots"+where), args...); err != nil {
		return fmt.Errorf("delete service turn snapshot: %w", err)
	}
	return nil
}
