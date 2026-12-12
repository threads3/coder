package t3

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/threads3/threads3/log"
)

const (
	// ServiceArtifactTransportMaxBytes bounds one replicated review artifact.
	// The SQL copy is a control-plane review transport, not a general object
	// store: an unbounded row set would let one generated patch consume database
	// memory and network bandwidth on every worker/control-plane connection.
	// Sixty-four MiB is deliberately far above ordinary patch/evidence artifacts
	// while still giving readers a fixed allocation bound. Oversized artifacts
	// remain available in the execution domain's local task directory and are
	// explicitly absent from the transport rather than silently truncated.
	ServiceArtifactTransportMaxBytes = 64 << 20
	// serviceArtifactChunkBytes keeps every SQL row comfortably below driver,
	// proxy and max_allowed_packet limits while still making a normal artifact
	// only a handful of rows. Chunking also makes replacement atomic at the
	// artifact-set level instead of depending on non-portable large-object APIs.
	serviceArtifactChunkBytes = 256 << 10
)

// ErrServiceArtifactNotFound means the artifact set has no replicated row for
// this exact task/name pair. It is different from corruption: absence can be
// the correct state before the first successful remote generation, while
// corruption means rows exist but cannot be reassembled into the recorded
// digest and must never be served as partial evidence.
var ErrServiceArtifactNotFound = errors.New("service artifact replica not found")

// ServiceArtifactSnapshot is one desired replicated artifact state. Present
// false is an explicit tombstone inside the same replacement transaction, so a
// missing local file cannot leave an older generation visible merely because a
// later scan happened after cleanup or a failed regeneration.
type ServiceArtifactSnapshot struct {
	Name string
	Data []byte
	// SourceModTime is the exact local artifact modification time at snapshot
	// creation. It is transport freshness metadata, not a correctness proof:
	// readers still authenticate the replicated bytes by SHA-256, and writers
	// use this timestamp only to avoid rewriting a byte-identical artifact on
	// every scan. Tombstones leave it zero because there is no source file.
	SourceModTime time.Time
	Present       bool
}

// ServiceArtifactMeta is the integrity metadata mirrored beside the chunks.
// SHA256 and Bytes are recomputed over the reassembled bytes on every read;
// they are transport consistency evidence, not a security boundary against a
// writer that already controls the shared service database.
type ServiceArtifactMeta struct {
	Task      string
	Name      string
	Bytes     int64
	SHA256    string
	Chunks    int
	UpdatedAt time.Time
	// Publisher is the opaque execution-domain placement that wrote this
	// replica. It is provenance used to prevent another migration target from
	// tombstoning history it never owned; it is not authentication, because the
	// shared SQL writer is already trusted with transcripts and queue rows.
	Publisher string
	// SourceModTime is the source file mtime captured with this replica. It is
	// stored separately from UpdatedAt because UpdatedAt is the SQL publication
	// time used for display and conditional requests; comparing those unlike
	// clocks/precisions would make unchanged artifacts look stale forever.
	SourceModTime time.Time
}

// ServiceArtifact is a fully verified replica. Data is materialized only after
// chunk count, individual chunk sizes, total byte count and digest all agree;
// callers therefore never render a prefix produced by a torn or conflicting
// replication transaction.
type ServiceArtifact struct {
	Meta ServiceArtifactMeta
	Data []byte
}

// serviceArtifactDDL creates the product-owned artifact transport tables in
// the same logical service database as the thread log and queue. They are not
// framework schema because patch/evidence are coder review artifacts; keeping
// the DDL here also avoids teaching x/serve about files, evidence semantics or
// workspace lifecycle. MySQL uses the same bounded utf8mb4 binary collation
// discipline as the queue because task IDs are exact routing identities rather
// than case-insensitive display labels.
func serviceArtifactDDL(d log.SQLDialect) []string {
	key, blob, opts := "TEXT", "BLOB", ""
	if d == log.Postgres {
		blob = "BYTEA"
	}
	if d == log.MySQL {
		key, blob, opts = "VARCHAR(191)", "LONGBLOB", " ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin"
	}
	meta := `CREATE TABLE IF NOT EXISTS coder_service_artifacts (
    scope ` + key + ` NOT NULL,
    task_id ` + key + ` NOT NULL,
    name ` + key + ` NOT NULL,
    publisher ` + key + ` NOT NULL,
    bytes BIGINT NOT NULL,
    sha256 VARCHAR(64) NOT NULL,
    chunk_count BIGINT NOT NULL,
    updated_ms BIGINT NOT NULL,
    source_mtime_ns BIGINT NOT NULL,
    PRIMARY KEY (scope, task_id, name)
)` + opts
	chunks := `CREATE TABLE IF NOT EXISTS coder_service_artifact_chunks (
    scope ` + key + ` NOT NULL,
    task_id ` + key + ` NOT NULL,
    name ` + key + ` NOT NULL,
    chunk_index BIGINT NOT NULL,
    data ` + blob + ` NOT NULL,
    PRIMARY KEY (scope, task_id, name, chunk_index)
)` + opts
	return []string{meta, chunks}
}

// serviceArtifactStore is the small SQL repository behind ServiceArtifactStore.
// It intentionally uses only portable transactions and fixed-shape rows. The
// shared database already carries transcripts and approvals, so artifact bytes
// do not cross a new trust boundary; the schema's job is consistency and exact
// replication, not tenant isolation.
type serviceArtifactStore struct {
	db        *sql.DB
	d         log.SQLDialect
	scope     string
	publisher string
	pg        bool
	closer    io.Closer
}

// ServiceArtifactStore is a handle to coder's replicated review-artifact
// tables. Handles returned by OpenServiceArtifactStore own a small backend
// connection and must be closed. Handles embedded in ServiceStore borrow the
// service connection and are closed with it; callers interact with those
// through ServiceStore's delegate methods and do not close them separately.
type ServiceArtifactStore struct {
	store *serviceArtifactStore
}

func newServiceArtifactStore(ctx context.Context, db *sql.DB, d log.SQLDialect, scope, publisher string, closer io.Closer) (*ServiceArtifactStore, error) {
	if db == nil {
		return nil, errors.New("service artifact store database is required")
	}
	if err := validateServiceArtifactKey("scope", scope); err != nil {
		return nil, err
	}
	if err := validateServiceArtifactKey("publisher", publisher); err != nil {
		return nil, err
	}
	store := &serviceArtifactStore{db: db, d: d, scope: scope, publisher: publisher, pg: d == log.Postgres, closer: closer}
	for _, ddl := range serviceArtifactDDL(d) {
		if _, err := db.ExecContext(ctx, ddl); err != nil {
			if closer != nil {
				_ = closer.Close()
			}
			return nil, fmt.Errorf("initialize service artifact transport schema: %w", err)
		}
	}
	return &ServiceArtifactStore{store: store}, nil
}

// OpenServiceArtifactStore opens only the artifact transport half of a
// configured service backend. Artifact publication uses this narrow opening
// for the same reason evidence reconstruction uses a narrow thread-store open:
// creating or refreshing a review artifact must not create queue rows or a new
// execution-domain identity as an accidental side effect.
func OpenServiceArtifactStore(ctx context.Context, cfg ServiceStoreConfig, sqlitePath string) (*ServiceArtifactStore, error) {
	openCtx, cancel := context.WithTimeout(ctx, serviceStoreOpenTimeout)
	defer cancel()
	backend, err := openServiceSQLBackend(openCtx, cfg, sqlitePath)
	if err != nil {
		return nil, err
	}
	if sqlitePath == "" {
		_ = backend.closer.Close()
		return nil, errors.New("service artifact transport requires the local service store path for placement identity")
	}
	host, err := ensureServicePlacementHostInDir(filepath.Dir(sqlitePath))
	if err != nil {
		_ = backend.closer.Close()
		return nil, err
	}
	return newServiceArtifactStore(openCtx, backend.writer, backend.dialect, serviceSQLScope, executionPlacementKey(host), backend.closer)
}

// Close releases an independently opened artifact backend. It is a no-op for
// the borrowed handle embedded in ServiceStore, whose backend lifetime is
// owned by ServiceStore.Close.
func (s *ServiceArtifactStore) Close() error {
	if s == nil || s.store == nil || s.store.closer == nil {
		return nil
	}
	return s.store.closer.Close()
}

func validateServiceArtifactKey(label, value string) error {
	if value == "" {
		return fmt.Errorf("service artifact %s is empty", label)
	}
	if len(value) > 191 {
		return fmt.Errorf("service artifact %s exceeds 191 bytes", label)
	}
	if !utf8.ValidString(value) {
		return fmt.Errorf("service artifact %s must be valid UTF-8", label)
	}
	if strings.ContainsRune(value, '\x00') {
		return fmt.Errorf("service artifact %s must not contain NUL", label)
	}
	return nil
}

func validateServiceArtifactName(name string) error {
	return validateServiceArtifactKey("name", name)
}

func validateServiceArtifactTask(task string) error {
	return validateServiceArtifactKey("task", task)
}

// eq renders exact equality for one identifier column. New artifact tables are
// created with a binary MySQL collation, but keeping the explicit comparison
// also protects deployments where a database administrator recreated them with
// a case-insensitive default. The first ordinary predicate preserves index use;
// the second performs the authoritative character-exact comparison.
func (s *serviceArtifactStore) eq(column string) string {
	if s.d == log.MySQL {
		exactColumn := "CONVERT(" + column + " USING utf8mb4) COLLATE utf8mb4_0900_bin"
		return column + " = ? AND " + exactColumn + " = CONVERT(? USING utf8mb4) COLLATE utf8mb4_0900_bin"
	}
	return column + " = ?"
}

// eqArgs expands identifier values in predicate order because the MySQL exact
// equality spelling uses two wire placeholders per logical value.
func (s *serviceArtifactStore) eqArgs(values ...any) []any {
	out := make([]any, 0, len(values)*2)
	for _, value := range values {
		out = append(out, value)
		if s.d == log.MySQL {
			out = append(out, value)
		}
	}
	return out
}

func (s *serviceArtifactStore) query(query string) string {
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

func (s *serviceArtifactStore) identityWhere() string {
	return s.eq("scope") + " AND " + s.eq("task_id") + " AND " + s.eq("name")
}

func (s *serviceArtifactStore) identityArgs(task, name string) []any {
	return s.eqArgs(s.scope, task, name)
}

func validateServiceArtifactSnapshots(task string, snapshots []ServiceArtifactSnapshot) error {
	if err := validateServiceArtifactTask(task); err != nil {
		return err
	}
	seen := make(map[string]bool, len(snapshots))
	for _, snapshot := range snapshots {
		if err := validateServiceArtifactName(snapshot.Name); err != nil {
			return err
		}
		if seen[snapshot.Name] {
			return fmt.Errorf("service artifact %q is duplicated in one snapshot", snapshot.Name)
		}
		seen[snapshot.Name] = true
		if snapshot.Present && len(snapshot.Data) > ServiceArtifactTransportMaxBytes {
			return fmt.Errorf("service artifact %q exceeds transport limit of %d bytes", snapshot.Name, ServiceArtifactTransportMaxBytes)
		}
		if !snapshot.Present && (len(snapshot.Data) != 0 || !snapshot.SourceModTime.IsZero()) {
			return fmt.Errorf("service artifact %q tombstone must not carry source bytes or freshness metadata", snapshot.Name)
		}
	}
	return nil
}

// Replace writes the desired artifact states atomically for one task. Every
// artifact is represented either by a complete chunk set plus matching metadata
// or by no rows at all. A single transaction matters operationally: patch.diff
// and patch.json describe one generation, and a control plane must never render
// the diff from generation N together with metadata from generation N+1 merely
// because a worker crashed or another same-domain scanner replicated halfway
// through the set.
func (s *ServiceArtifactStore) Replace(ctx context.Context, task string, snapshots []ServiceArtifactSnapshot) error {
	if s == nil || s.store == nil {
		return errors.New("service artifact store is closed")
	}
	if err := validateServiceArtifactSnapshots(task, snapshots); err != nil {
		return err
	}
	// Sorting gives concurrent publishers for the same task one deterministic
	// row-lock order. The content itself is not merged: the later committed
	// transaction is the complete visible generation.
	ordered := append([]ServiceArtifactSnapshot(nil), snapshots...)
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Name < ordered[j].Name })
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, snapshot := range ordered {
		args := s.store.identityArgs(task, snapshot.Name)
		if _, err := tx.ExecContext(ctx, s.store.query("DELETE FROM coder_service_artifact_chunks WHERE "+s.store.identityWhere()), args...); err != nil {
			return fmt.Errorf("replace service artifact chunks: %w", err)
		}
		if _, err := tx.ExecContext(ctx, s.store.query("DELETE FROM coder_service_artifacts WHERE "+s.store.identityWhere()), args...); err != nil {
			return fmt.Errorf("replace service artifact metadata: %w", err)
		}
		if !snapshot.Present {
			continue
		}
		digest := sha256.Sum256(snapshot.Data)
		chunks := (len(snapshot.Data) + serviceArtifactChunkBytes - 1) / serviceArtifactChunkBytes
		for index := 0; index < chunks; index++ {
			start := index * serviceArtifactChunkBytes
			end := start + serviceArtifactChunkBytes
			if end > len(snapshot.Data) {
				end = len(snapshot.Data)
			}
			if _, err := tx.ExecContext(ctx, s.store.query("INSERT INTO coder_service_artifact_chunks (scope,task_id,name,chunk_index,data) VALUES (?,?,?,?,?)"), s.store.scope, task, snapshot.Name, index, snapshot.Data[start:end]); err != nil {
				return fmt.Errorf("write service artifact chunk: %w", err)
			}
		}
		if _, err := tx.ExecContext(ctx, s.store.query("INSERT INTO coder_service_artifacts (scope,task_id,name,publisher,bytes,sha256,chunk_count,updated_ms,source_mtime_ns) VALUES (?,?,?,?,?,?,?,?,?)"), s.store.scope, task, snapshot.Name, s.store.publisher, len(snapshot.Data), hex.EncodeToString(digest[:]), chunks, time.Now().UnixMilli(), snapshot.SourceModTime.UnixNano()); err != nil {
			return fmt.Errorf("write service artifact metadata: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit service artifact snapshot: %w", err)
	}
	return nil
}

// Metadata returns only the integrity/size projection for one artifact. It is
// used by task detail responses so listing a large patch does not copy its
// bytes into every console refresh.
func (s *ServiceArtifactStore) Metadata(ctx context.Context, task, name string) (ServiceArtifactMeta, error) {
	if s == nil || s.store == nil {
		return ServiceArtifactMeta{}, errors.New("service artifact store is closed")
	}
	if err := validateServiceArtifactTask(task); err != nil {
		return ServiceArtifactMeta{}, err
	}
	if err := validateServiceArtifactName(name); err != nil {
		return ServiceArtifactMeta{}, err
	}
	var meta ServiceArtifactMeta
	var updatedMS, sourceNS int64
	var chunks int64
	err := s.store.db.QueryRowContext(ctx, s.store.query("SELECT publisher,bytes,sha256,chunk_count,updated_ms,source_mtime_ns FROM coder_service_artifacts WHERE "+s.store.identityWhere()+" LIMIT 1"), s.store.identityArgs(task, name)...).Scan(&meta.Publisher, &meta.Bytes, &meta.SHA256, &chunks, &updatedMS, &sourceNS)
	if errors.Is(err, sql.ErrNoRows) {
		return ServiceArtifactMeta{}, ErrServiceArtifactNotFound
	}
	if err != nil {
		return ServiceArtifactMeta{}, fmt.Errorf("read service artifact metadata: %w", err)
	}
	if meta.Bytes < 0 || meta.Bytes > ServiceArtifactTransportMaxBytes || chunks < 0 || chunks != (meta.Bytes+serviceArtifactChunkBytes-1)/serviceArtifactChunkBytes {
		return ServiceArtifactMeta{}, errors.New("service artifact metadata is corrupt")
	}
	meta.Task = task
	meta.Name = name
	meta.Chunks = int(chunks)
	meta.UpdatedAt = time.UnixMilli(updatedMS).UTC()
	meta.SourceModTime = time.Unix(0, sourceNS).UTC()
	return meta, nil
}

// ListMetadata returns the integrity projection for every replicated artifact
// belonging to one task. Migration cleanup uses this bounded product-owned
// listing because crash recovery must remove older package attempts as well as
// the exact revision that ultimately committed; ordinary console reads still
// use the fixed single-artifact Metadata/Read paths.
func (s *ServiceArtifactStore) ListMetadata(ctx context.Context, task string) ([]ServiceArtifactMeta, error) {
	if s == nil || s.store == nil {
		return nil, errors.New("service artifact store is closed")
	}
	if err := validateServiceArtifactTask(task); err != nil {
		return nil, err
	}
	where := s.store.eq("scope") + " AND " + s.store.eq("task_id")
	args := s.store.eqArgs(s.store.scope, task)
	rows, err := s.store.db.QueryContext(ctx, s.store.query("SELECT name,publisher,bytes,sha256,chunk_count,updated_ms,source_mtime_ns FROM coder_service_artifacts WHERE "+where+" ORDER BY name"), args...)
	if err != nil {
		return nil, fmt.Errorf("list service artifact metadata: %w", err)
	}
	defer rows.Close()
	out := []ServiceArtifactMeta{}
	for rows.Next() {
		var meta ServiceArtifactMeta
		var updatedMS, sourceNS int64
		var chunks int64
		if err := rows.Scan(&meta.Name, &meta.Publisher, &meta.Bytes, &meta.SHA256, &chunks, &updatedMS, &sourceNS); err != nil {
			return nil, fmt.Errorf("scan service artifact metadata: %w", err)
		}
		if meta.Bytes < 0 || meta.Bytes > ServiceArtifactTransportMaxBytes || chunks < 0 || chunks != (meta.Bytes+serviceArtifactChunkBytes-1)/serviceArtifactChunkBytes {
			return nil, errors.New("service artifact metadata is corrupt")
		}
		meta.Task = task
		meta.Chunks = int(chunks)
		meta.UpdatedAt = time.UnixMilli(updatedMS).UTC()
		meta.SourceModTime = time.Unix(0, sourceNS).UTC()
		out = append(out, meta)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate service artifact metadata: %w", err)
	}
	return out, nil
}

// Read reassembles and verifies one artifact. The digest check is deliberately
// part of the read rather than only of publication: SQL operational state can
// be repaired or copied by hand, and serving bytes whose hash differs from the
// metadata would make transport corruption indistinguishable from genuine
// review evidence.
func (s *ServiceArtifactStore) Read(ctx context.Context, task, name string) (ServiceArtifact, error) {
	meta, err := s.Metadata(ctx, task, name)
	if err != nil {
		return ServiceArtifact{}, err
	}
	rows, err := s.store.db.QueryContext(ctx, s.store.query("SELECT chunk_index,data FROM coder_service_artifact_chunks WHERE "+s.store.identityWhere()+" ORDER BY chunk_index"), s.store.identityArgs(task, name)...)
	if err != nil {
		return ServiceArtifact{}, fmt.Errorf("read service artifact chunks: %w", err)
	}
	defer rows.Close()
	var data bytes.Buffer
	data.Grow(int(meta.Bytes))
	seen := 0
	for rows.Next() {
		var index int64
		var chunk []byte
		if err := rows.Scan(&index, &chunk); err != nil {
			return ServiceArtifact{}, fmt.Errorf("scan service artifact chunk: %w", err)
		}
		if index != int64(seen) {
			return ServiceArtifact{}, fmt.Errorf("service artifact chunk sequence is corrupt at index %d", index)
		}
		// Interior chunks have one exact size. Enforcing it prevents a manually
		// corrupted row from bypassing the bounded allocation implied by meta.
		if index < int64(meta.Chunks-1) && len(chunk) != serviceArtifactChunkBytes {
			return ServiceArtifact{}, fmt.Errorf("service artifact chunk %d has invalid interior size", index)
		}
		if len(chunk) > serviceArtifactChunkBytes {
			return ServiceArtifact{}, fmt.Errorf("service artifact chunk %d exceeds the transport chunk size", index)
		}
		data.Write(chunk)
		seen++
	}
	if err := rows.Err(); err != nil {
		return ServiceArtifact{}, fmt.Errorf("read service artifact chunks: %w", err)
	}
	if seen != meta.Chunks {
		return ServiceArtifact{}, fmt.Errorf("service artifact has %d chunks, metadata requires %d", seen, meta.Chunks)
	}
	assembled := data.Bytes()
	if int64(len(assembled)) != meta.Bytes {
		return ServiceArtifact{}, fmt.Errorf("service artifact has %d bytes, metadata requires %d", len(assembled), meta.Bytes)
	}
	digest := sha256.Sum256(assembled)
	if hex.EncodeToString(digest[:]) != meta.SHA256 {
		return ServiceArtifact{}, errors.New("service artifact bytes do not match their replicated digest")
	}
	return ServiceArtifact{Meta: meta, Data: assembled}, nil
}

// ReplaceServiceArtifacts delegates to the backend-owned artifact transport.
// ServiceStore owns the SQL connection; this method exists so product code can
// use the already authenticated/configured backend without knowing whether it
// is SQLite, PostgreSQL or MySQL.
func (s *ServiceStore) ReplaceServiceArtifacts(ctx context.Context, task string, snapshots []ServiceArtifactSnapshot) error {
	if s == nil || s.artifacts == nil {
		return errors.New("service artifact transport is unavailable")
	}
	return s.artifacts.Replace(ctx, task, snapshots)
}

// ServiceArtifactMetadata delegates metadata reads to the backend-owned
// transport. Control planes use it for remote summary projections.
func (s *ServiceStore) ServiceArtifactMetadata(ctx context.Context, task, name string) (ServiceArtifactMeta, error) {
	if s == nil || s.artifacts == nil {
		return ServiceArtifactMeta{}, errors.New("service artifact transport is unavailable")
	}
	return s.artifacts.Metadata(ctx, task, name)
}

// ListServiceArtifactMetadata delegates per-task metadata listing to the
// backend-owned transport. It is intended for bounded lifecycle cleanup, not
// as a general object-store browser API.
func (s *ServiceStore) ListServiceArtifactMetadata(ctx context.Context, task string) ([]ServiceArtifactMeta, error) {
	if s == nil || s.artifacts == nil {
		return nil, errors.New("service artifact transport is unavailable")
	}
	return s.artifacts.ListMetadata(ctx, task)
}

// ReadServiceArtifact delegates verified reads to the backend-owned transport.
func (s *ServiceStore) ReadServiceArtifact(ctx context.Context, task, name string) (ServiceArtifact, error) {
	if s == nil || s.artifacts == nil {
		return ServiceArtifact{}, errors.New("service artifact transport is unavailable")
	}
	return s.artifacts.Read(ctx, task, name)
}
