package t3

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/threads3/threads3/log"
)

const (
	// Service provisioning states coordinate creation of a workspace on the
	// worker that will execute it. Unlike migration rows, they are intentionally
	// one-shot intake lifecycle rows: pending work may be cancelled before a
	// worker claim, claimed work is either completed or failed, and a failed row
	// can become pending again only through an explicit operator retry.
	ServiceProvisionPending      = "pending"
	ServiceProvisionProvisioning = "provisioning"
	ServiceProvisionCompleted    = "completed"
	ServiceProvisionFailed       = "failed"
	ServiceProvisionCancelled    = "cancelled"
)

const (
	ServiceProvisionSourcePath   = "path"
	ServiceProvisionSourceClone  = "clone"
	ServiceProvisionSourceBranch = "branch"
)

var (
	// ErrServiceProvisionNotFound means the control plane has no intake
	// coordination row for this preallocated task identity.
	ErrServiceProvisionNotFound = errors.New("service provision not found")
	// ErrServiceProvisionConflict means a compare-and-swap transition lost to
	// another worker/control-plane operation or the requested edge is illegal.
	ErrServiceProvisionConflict = errors.New("service provision state conflict")
)

const (
	serviceProvisionMaxSpecBytes  = 384 * 1024
	serviceProvisionMaxErrorBytes = 4096
	serviceProvisionMaxFieldBytes = 4096
	// Claim renewal uses the same operational cadence as migration package
	// work. Clone and worktree creation can legitimately take longer than a scan
	// interval, so a claimed row is requeued only after the worker has missed
	// several renewal opportunities.
	serviceProvisionWorkerStaleAfter = 30 * time.Second
)

// ServiceProvisionSpec is the versioned, non-secret intake specification copied
// into shared SQL before any worker-local files exist. It deliberately contains
// no credential material: clone authentication must come from the target
// worker's own Git/SSH configuration, never from user-info embedded in the URL.
// The exact prompt and launch policy are already durable queue/thread input;
// duplicating them here is what lets provisioning recover across control-plane
// and worker restarts without introducing a second input authority.
type ServiceProvisionSpec struct {
	Version    int    `json:"version"`
	SourceKind string `json:"source_kind"`
	Source     string `json:"source"`
	// BranchBoundaryEntry and BranchCheckpoint are populated only when
	// SourceKind is branch. They pin the exact post-turn snapshot the owning
	// worker must materialize; recomputing on the worker could silently branch
	// a different reply after migration, pruning or operator correction.
	BranchBoundaryEntry string          `json:"branch_boundary_entry,omitempty"`
	BranchCheckpoint    string          `json:"branch_checkpoint,omitempty"`
	BranchSourceThread  string          `json:"branch_source_thread,omitempty"`
	Prompt              string          `json:"prompt"`
	Model               string          `json:"model,omitempty"`
	ApprovalMode        string          `json:"approval_mode,omitempty"`
	Budget              Budget          `json:"budget,omitempty"`
	FallbackModels      []string        `json:"fallback_models,omitempty"`
	SandboxNetwork      bool            `json:"sandbox_network,omitempty"`
	SandboxReadRoots    []string        `json:"sandbox_read_roots,omitempty"`
	Policy              json.RawMessage `json:"policy,omitempty"`
	IssueURL            string          `json:"issue_url,omitempty"`
	IssueRepository     string          `json:"issue_repository,omitempty"`
	IssueNumber         int             `json:"issue_number,omitempty"`
	IssueTitle          string          `json:"issue_title,omitempty"`
}

// ServiceProvision is the current SQL coordination row for remote intake. It
// is lifecycle metadata, not proof that a checkout exists: completed means the
// worker reached durable queue admission, while the workspace record and the
// thread log remain the authoritative execution evidence.
type ServiceProvision struct {
	Task            string               `json:"task"`
	State           string               `json:"state"`
	TargetPlacement string               `json:"target_placement"`
	Spec            ServiceProvisionSpec `json:"spec"`
	WorkerID        string               `json:"worker_id,omitempty"`
	RunID           string               `json:"run_id,omitempty"`
	Error           string               `json:"error,omitempty"`
	Warning         string               `json:"warning,omitempty"`
	Revision        int64                `json:"revision"`
	// ClaimCount is durable ever-claimed evidence. Pending alone is ambiguous:
	// fresh intake has never touched a worker, while stale-claim recovery also
	// returns to pending after filesystem mutation or queue admission may have
	// begun. Cancellation uses this counter to remain fail-closed in the second
	// case even though the state string is identical.
	ClaimCount int64     `json:"claim_count"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

func serviceProvisionDDL(d log.SQLDialect) string {
	key, specType, opts := "TEXT", "TEXT", ""
	if d == log.MySQL {
		key, opts = "VARCHAR(191)", " ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin"
		// MySQL TEXT is far smaller than the portable multi-hundred-KiB spec
		// bound; MEDIUMTEXT keeps validation rather than the database as the boundary.
		specType = "MEDIUMTEXT"
	}
	return `CREATE TABLE IF NOT EXISTS coder_service_provisions (
    scope ` + key + ` NOT NULL,
    task_id ` + key + ` NOT NULL,
    provision_state VARCHAR(32) NOT NULL,
    target_placement ` + key + ` NOT NULL,
    spec_json ` + specType + ` NOT NULL,
    worker_id ` + key + ` NOT NULL,
    run_id ` + key + ` NOT NULL,
    provision_error VARCHAR(4096) NOT NULL,
    provision_warning VARCHAR(4096) NOT NULL,
    claim_count BIGINT NOT NULL,
    revision BIGINT NOT NULL,
    created_ms BIGINT NOT NULL,
    updated_ms BIGINT NOT NULL,
    PRIMARY KEY (scope, task_id)
)` + opts
}

// serviceLifecycleLockDDL is one deliberately tiny row-level mutex shared by
// provisioning admission and placement retirement. The important property is
// not the revision value; updating the scope row inside a transaction gives
// portable writers a serialization point in SQLite, PostgreSQL and MySQL.
// Holding that transaction only around check+write keeps rare lifecycle control
// operations atomic without turning the lock into a long-running admission
// bottleneck or requiring a second database connection pool.
func serviceLifecycleLockDDL(d log.SQLDialect) string {
	key, opts := "TEXT", ""
	if d == log.MySQL {
		key, opts = "VARCHAR(191)", " ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin"
	}
	return `CREATE TABLE IF NOT EXISTS coder_service_lifecycle_locks (
    scope ` + key + ` NOT NULL PRIMARY KEY,
    revision BIGINT NOT NULL
)` + opts
}

type serviceProvisionStore struct {
	db    *sql.DB
	d     log.SQLDialect
	scope string
	pg    bool
}

// ServiceProvisionStore coordinates remote intake across control-plane and
// worker processes. All ownership changes are SQL compare-and-swaps keyed by
// exact scope/task identity; process-local caches are deliberately absent
// because either side may restart between filesystem and queue-admission
// steps.
type ServiceProvisionStore struct {
	store *serviceProvisionStore
}

func newServiceProvisionStore(ctx context.Context, db *sql.DB, d log.SQLDialect, scope string) (*ServiceProvisionStore, error) {
	if db == nil {
		return nil, errors.New("service provision store database is required")
	}
	if err := validateServiceMigrationKey("scope", scope); err != nil {
		return nil, err
	}
	store := &serviceProvisionStore{db: db, d: d, scope: scope, pg: d == log.Postgres}
	if _, err := db.ExecContext(ctx, serviceProvisionDDL(d)); err != nil {
		return nil, fmt.Errorf("initialize service provision schema: %w", err)
	}
	if _, err := db.ExecContext(ctx, serviceLifecycleLockDDL(d)); err != nil {
		return nil, fmt.Errorf("initialize service lifecycle lock schema: %w", err)
	}
	if _, err := db.ExecContext(ctx, serviceIssueWatchDDL(d)); err != nil {
		return nil, fmt.Errorf("initialize service issue watch schema: %w", err)
	}
	if _, err := db.ExecContext(ctx, serviceIssueIntakeDDL(d)); err != nil {
		return nil, fmt.Errorf("initialize service issue intake schema: %w", err)
	}
	insert := "INSERT INTO coder_service_lifecycle_locks (scope,revision) VALUES (?,0)"
	if d == log.MySQL {
		insert = "INSERT IGNORE" + insert[len("INSERT"):]
	} else {
		insert += " ON CONFLICT(scope) DO NOTHING"
	}
	if _, err := db.ExecContext(ctx, store.query(insert), scope); err != nil {
		return nil, fmt.Errorf("initialize service lifecycle lock row: %w", err)
	}
	return &ServiceProvisionStore{store: store}, nil
}

func validateServiceProvisionState(state string) error {
	switch state {
	case ServiceProvisionPending, ServiceProvisionProvisioning, ServiceProvisionCompleted, ServiceProvisionFailed, ServiceProvisionCancelled:
		return nil
	default:
		return fmt.Errorf("service provision state %q is invalid", state)
	}
}

func validateServiceProvisionText(label, value string, max int, required bool) error {
	if value == "" {
		if required {
			return fmt.Errorf("service provision %s is empty", label)
		}
		return nil
	}
	if len(value) > max {
		return fmt.Errorf("service provision %s exceeds %d bytes", label, max)
	}
	if !utf8.ValidString(value) {
		return fmt.Errorf("service provision %s must be valid UTF-8", label)
	}
	if strings.ContainsRune(value, '\x00') {
		return fmt.Errorf("service provision %s must not contain NUL", label)
	}
	return nil
}

func validateServiceProvisionSpec(spec ServiceProvisionSpec) error {
	if spec.Version != 1 {
		return fmt.Errorf("service provision spec version %d is unsupported", spec.Version)
	}
	branch := spec.SourceKind == ServiceProvisionSourceBranch
	if spec.SourceKind != ServiceProvisionSourcePath && spec.SourceKind != ServiceProvisionSourceClone && !branch {
		return fmt.Errorf("service provision source kind %q is invalid", spec.SourceKind)
	}
	if err := validateServiceProvisionText("source", spec.Source, serviceProvisionMaxFieldBytes, true); err != nil {
		return err
	}
	if branch {
		if err := validateServiceMigrationKey("branch source task", spec.Source); err != nil {
			return err
		}
		if err := validateServiceProvisionText("branch boundary entry", spec.BranchBoundaryEntry, 128, true); err != nil {
			return err
		}
		if _, _, _, err := CheckpointRefs(spec.BranchCheckpoint); err != nil {
			return fmt.Errorf("service provision branch checkpoint is invalid: %w", err)
		}
		if err := validateServiceProvisionText("branch source thread", spec.BranchSourceThread, serviceTurnSnapshotMaxThreadBytes, true); err != nil {
			return err
		}
		// Branch workspaces inherit immutable launch policy from the source
		// workspace record. Accepting intake-only fields here would create a
		// second, ignored policy authority inside the control row.
		if spec.Prompt != "" || spec.Model != "" || spec.ApprovalMode != "" || spec.Budget != (Budget{}) ||
			len(spec.FallbackModels) != 0 || spec.SandboxNetwork || len(spec.SandboxReadRoots) != 0 || len(spec.Policy) != 0 ||
			spec.IssueURL != "" || spec.IssueRepository != "" || spec.IssueNumber != 0 || spec.IssueTitle != "" {
			return errors.New("branch service provision must inherit launch and issue metadata from its source workspace")
		}
	} else {
		if spec.BranchBoundaryEntry != "" || spec.BranchCheckpoint != "" || spec.BranchSourceThread != "" {
			return errors.New("non-branch service provision must not carry branch snapshot metadata")
		}
		if err := validateServiceProvisionText("prompt", spec.Prompt, 256*1024, true); err != nil {
			return err
		}
		// Model and approval mode are part of the exact launch snapshot. Missing
		// values must not turn a corrupted provisioning row into an implicit
		// worker-environment provider choice.
		if err := validateServiceProvisionText("model", spec.Model, serviceProvisionMaxFieldBytes, true); err != nil {
			return err
		}
		if err := validateServiceProvisionText("approval mode", spec.ApprovalMode, serviceProvisionMaxFieldBytes, true); err != nil {
			return err
		}
	}
	if err := spec.Budget.validate(); err != nil {
		return fmt.Errorf("service provision budget: %w", err)
	}
	for label, value := range map[string]string{
		"model":            spec.Model,
		"approval mode":    spec.ApprovalMode,
		"issue URL":        spec.IssueURL,
		"issue repository": spec.IssueRepository,
		"issue title":      spec.IssueTitle,
	} {
		if err := validateServiceProvisionText(label, value, serviceProvisionMaxFieldBytes, false); err != nil {
			return err
		}
	}
	if len(spec.FallbackModels) > 16 {
		return errors.New("service provision fallback model list exceeds 16 entries")
	}
	for _, model := range spec.FallbackModels {
		if err := validateServiceProvisionText("fallback model", model, 191, true); err != nil {
			return err
		}
	}
	if len(spec.SandboxReadRoots) > 64 {
		return errors.New("service provision sandbox read-root list exceeds 64 entries")
	}
	for _, root := range spec.SandboxReadRoots {
		if err := validateServiceProvisionText("sandbox read root", root, serviceProvisionMaxFieldBytes, true); err != nil {
			return err
		}
	}
	if spec.IssueNumber < 0 {
		return errors.New("service provision issue number must not be negative")
	}
	if len(spec.Policy) != 0 && !json.Valid(spec.Policy) {
		return errors.New("service provision policy is not valid JSON")
	}
	encoded, err := json.Marshal(spec)
	if err != nil {
		return err
	}
	if len(encoded) > serviceProvisionMaxSpecBytes {
		return fmt.Errorf("service provision spec exceeds %d bytes", serviceProvisionMaxSpecBytes)
	}
	return nil
}

func validateServiceProvision(p ServiceProvision) error {
	if err := validateServiceMigrationKey("task", p.Task); err != nil {
		return err
	}
	if err := validateServiceProvisionState(p.State); err != nil {
		return err
	}
	if err := validateServiceMigrationKey("target placement", p.TargetPlacement); err != nil {
		return err
	}
	if err := validateServiceProvisionSpec(p.Spec); err != nil {
		return err
	}
	if p.WorkerID != "" {
		if err := validateServiceMigrationKey("worker", p.WorkerID); err != nil {
			return err
		}
	}
	if err := validateServiceProvisionText("run ID", p.RunID, 191, false); err != nil {
		return err
	}
	if err := validateServiceProvisionText("error", p.Error, serviceProvisionMaxErrorBytes, false); err != nil {
		return err
	}
	if err := validateServiceProvisionText("warning", p.Warning, serviceProvisionMaxErrorBytes, false); err != nil {
		return err
	}
	if p.ClaimCount < 0 {
		return errors.New("service provision claim count must not be negative")
	}
	return nil
}

func truncateServiceProvisionDiagnostic(text string) string {
	// Diagnostics originate as Go error strings and are normally UTF-8, but the
	// row is also portable relational data. Replace invalid bytes before the
	// byte-bound truncation so PostgreSQL/MySQL never become the validation
	// layer for a worker-local failure string.
	text = strings.ToValidUTF8(text, "�")
	text = strings.ReplaceAll(text, "\x00", "�")
	if len(text) <= serviceProvisionMaxErrorBytes {
		return text
	}
	for len(text) > serviceProvisionMaxErrorBytes {
		_, size := utf8.DecodeLastRuneInString(text)
		text = text[:len(text)-size]
	}
	return text
}

// nowSQL uses the database server's clock for every lifecycle timestamp.
// Control plane and target workers may be different machines; client clocks
// are not a safe fencing/stallness reference even in the loopback-operator v0
// trust model. The fixed expressions intentionally return integer milliseconds
// because the schema and all compare-and-swap callers already use that unit.
func (s *serviceProvisionStore) nowSQL() string {
	switch s.d {
	case log.Postgres:
		return "(EXTRACT(EPOCH FROM clock_timestamp()) * 1000)::BIGINT"
	case log.MySQL:
		return "CAST(UNIX_TIMESTAMP(NOW(3)) * 1000 AS SIGNED)"
	default:
		return "CAST(strftime('%s','now') AS INTEGER) * 1000"
	}
}

func (s *serviceProvisionStore) dbNow(ctx context.Context) (time.Time, error) {
	var ms int64
	if err := s.db.QueryRowContext(ctx, "SELECT "+s.nowSQL()).Scan(&ms); err != nil {
		return time.Time{}, fmt.Errorf("read service provision database clock: %w", err)
	}
	return time.UnixMilli(ms).UTC(), nil
}

func (s *serviceProvisionStore) eq(column string) string {
	if s.d == log.MySQL {
		exactColumn := "CONVERT(" + column + " USING utf8mb4) COLLATE utf8mb4_0900_bin"
		return column + " = ? AND " + exactColumn + " = CONVERT(? USING utf8mb4) COLLATE utf8mb4_0900_bin"
	}
	return column + " = ?"
}

func (s *serviceProvisionStore) eqArgs(values ...any) []any {
	out := make([]any, 0, len(values)*2)
	for _, value := range values {
		out = append(out, value)
		if s.d == log.MySQL {
			out = append(out, value)
		}
	}
	return out
}

func (s *serviceProvisionStore) query(query string) string {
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

func (s *serviceProvisionStore) taskWhere() string {
	return s.eq("scope") + " AND " + s.eq("task_id")
}

func (s *serviceProvisionStore) taskArgs(task string) []any {
	return s.eqArgs(s.scope, task)
}

func scanServiceProvision(scanner interface{ Scan(...any) error }, task string) (ServiceProvision, error) {
	var p ServiceProvision
	var specJSON string
	var createdMS, updatedMS int64
	if err := scanner.Scan(&p.State, &p.TargetPlacement, &specJSON, &p.WorkerID, &p.RunID, &p.Error, &p.Warning, &p.ClaimCount, &p.Revision, &createdMS, &updatedMS); err != nil {
		return ServiceProvision{}, err
	}
	if len(specJSON) > serviceProvisionMaxSpecBytes {
		return ServiceProvision{}, errors.New("stored service provision spec exceeds fixed bounds")
	}
	if err := json.Unmarshal([]byte(specJSON), &p.Spec); err != nil {
		return ServiceProvision{}, fmt.Errorf("stored service provision spec is corrupt: %w", err)
	}
	p.Task = task
	p.CreatedAt = time.UnixMilli(createdMS).UTC()
	p.UpdatedAt = time.UnixMilli(updatedMS).UTC()
	if err := validateServiceProvision(p); err != nil {
		return ServiceProvision{}, fmt.Errorf("stored service provision is corrupt: %w", err)
	}
	return p, nil
}

const serviceProvisionColumns = "provision_state,target_placement,spec_json,worker_id,run_id,provision_error,provision_warning,claim_count,revision,created_ms,updated_ms"

func (s *ServiceProvisionStore) getFrom(ctx context.Context, queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, task string) (ServiceProvision, error) {
	row := queryer.QueryRowContext(ctx, s.store.query("SELECT "+serviceProvisionColumns+" FROM coder_service_provisions WHERE "+s.store.taskWhere()+" LIMIT 1"), s.store.taskArgs(task)...)
	p, err := scanServiceProvision(row, task)
	if errors.Is(err, sql.ErrNoRows) {
		return ServiceProvision{}, ErrServiceProvisionNotFound
	}
	if err != nil {
		return ServiceProvision{}, fmt.Errorf("read service provision: %w", err)
	}
	return p, nil
}

// Get reads one row without taking ownership. Every claimant must still use a
// revisioned compare-and-swap because this snapshot is immediately stale in a
// multi-process fleet.
func (s *ServiceProvisionStore) Get(ctx context.Context, task string) (ServiceProvision, error) {
	if s == nil || s.store == nil {
		return ServiceProvision{}, errors.New("service provision store is closed")
	}
	if err := validateServiceMigrationKey("task", task); err != nil {
		return ServiceProvision{}, err
	}
	return s.getFrom(ctx, s.store.db, task)
}

// List returns every provisioning row in scope for operator diagnostics. Rows
// are bounded by explicit intake requests; this is not a worker heartbeat or a
// high-cardinality event log.
func (s *ServiceProvisionStore) List(ctx context.Context) ([]ServiceProvision, error) {
	if s == nil || s.store == nil {
		return nil, errors.New("service provision store is closed")
	}
	rows, err := s.store.db.QueryContext(ctx, s.store.query("SELECT task_id,"+serviceProvisionColumns+" FROM coder_service_provisions WHERE "+s.store.eq("scope")+" ORDER BY created_ms,task_id"), s.store.eqArgs(s.store.scope)...)
	if err != nil {
		return nil, fmt.Errorf("list service provisions: %w", err)
	}
	defer rows.Close()
	out := []ServiceProvision{}
	for rows.Next() {
		var task string
		var p ServiceProvision
		var specJSON string
		var createdMS, updatedMS int64
		if err := rows.Scan(&task, &p.State, &p.TargetPlacement, &specJSON, &p.WorkerID, &p.RunID, &p.Error, &p.Warning, &p.ClaimCount, &p.Revision, &createdMS, &updatedMS); err != nil {
			return nil, fmt.Errorf("scan service provision: %w", err)
		}
		if len(specJSON) > serviceProvisionMaxSpecBytes {
			return nil, errors.New("stored service provision spec exceeds fixed bounds")
		}
		if err := json.Unmarshal([]byte(specJSON), &p.Spec); err != nil {
			return nil, fmt.Errorf("stored service provision spec is corrupt: %w", err)
		}
		p.Task = task
		p.CreatedAt = time.UnixMilli(createdMS).UTC()
		p.UpdatedAt = time.UnixMilli(updatedMS).UTC()
		if err := validateServiceProvision(p); err != nil {
			return nil, fmt.Errorf("stored service provision is corrupt: %w", err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate service provisions: %w", err)
	}
	return out, nil
}

// ListPendingForPlacement returns unclaimed rows targeted at one execution
// domain. The scan is deliberately small and ordered so a worker drains intake
// requests in operator submission order instead of letting a large clone starve
// newer small tasks indefinitely.
func (s *ServiceProvisionStore) ListPendingForPlacement(ctx context.Context, placement string, limit int) ([]ServiceProvision, error) {
	if s == nil || s.store == nil {
		return nil, errors.New("service provision store is closed")
	}
	if err := validateServiceMigrationKey("target placement", placement); err != nil {
		return nil, err
	}
	if limit <= 0 || limit > 32 {
		limit = 8
	}
	rows, err := s.store.db.QueryContext(ctx, s.store.query("SELECT task_id,"+serviceProvisionColumns+" FROM coder_service_provisions WHERE "+s.store.eq("scope")+" AND "+s.store.eq("target_placement")+" AND provision_state='pending' ORDER BY created_ms,task_id LIMIT ?"), append(s.store.eqArgs(s.store.scope, placement), limit)...)
	if err != nil {
		return nil, fmt.Errorf("list pending service provisions: %w", err)
	}
	defer rows.Close()
	out := []ServiceProvision{}
	for rows.Next() {
		var task string
		var p ServiceProvision
		var specJSON string
		var createdMS, updatedMS int64
		if err := rows.Scan(&task, &p.State, &p.TargetPlacement, &specJSON, &p.WorkerID, &p.RunID, &p.Error, &p.Warning, &p.ClaimCount, &p.Revision, &createdMS, &updatedMS); err != nil {
			return nil, fmt.Errorf("scan pending service provision: %w", err)
		}
		if err := json.Unmarshal([]byte(specJSON), &p.Spec); err != nil {
			return nil, fmt.Errorf("stored service provision spec is corrupt: %w", err)
		}
		p.Task = task
		p.CreatedAt = time.UnixMilli(createdMS).UTC()
		p.UpdatedAt = time.UnixMilli(updatedMS).UTC()
		if err := validateServiceProvision(p); err != nil {
			return nil, fmt.Errorf("stored service provision is corrupt: %w", err)
		}
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate pending service provisions: %w", err)
	}
	return out, nil
}

// lifecycleTx executes one short lifecycle critical section. Every participant
// first updates the same scope row and keeps that write transaction open while
// checking its opposing tombstone/intake predicate. Because the check and the
// mutation use this same connection, the fixed single-writer pools cannot
// deadlock behind the lock; because competing implementations use the same row,
// control-plane admission cannot interleave with retirement between check and
// write even when they are different OS processes.
func (s *serviceProvisionStore) lifecycleTx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	// Rollback after a successful commit is a harmless sql.ErrTxDone. The
	// increment's durable value is irrelevant; it exists only to take the write
	// lock. On success Commit is still required for the caller's lifecycle
	// mutation, while on failure this deferred rollback releases that lock.
	defer func() { _ = tx.Rollback() }()
	update := "UPDATE coder_service_lifecycle_locks SET revision=revision+1 WHERE " + s.eq("scope")
	res, err := tx.ExecContext(ctx, s.query(update), s.eqArgs(s.scope)...)
	if err != nil {
		return fmt.Errorf("acquire service lifecycle lock: %w", err)
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected != 1 {
		return errors.New("service lifecycle lock row is missing")
	}
	if err := fn(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit service lifecycle transition: %w", err)
	}
	return nil
}

// placementDecommissionedTx reads the product placement tombstone inside the
// lifecycle critical section. Provisioning and decommission tables are separate
// because their rows mean different things, but lifecycle decisions that span
// them must be serialized rather than merely consistent at two independent
// instants.
func (s *serviceProvisionStore) placementDecommissionedTx(ctx context.Context, tx *sql.Tx, placement string) (bool, error) {
	query := "SELECT COUNT(*) FROM coder_service_decommissioned_placements WHERE " + s.eq("scope") + " AND " + s.eq("placement")
	args := append(s.eqArgs(s.scope), s.eqArgs(placement)...)
	var count int
	if err := tx.QueryRowContext(ctx, s.query(query), args...).Scan(&count); err != nil {
		return false, fmt.Errorf("inspect placement decommission inside lifecycle lock: %w", err)
	}
	return count != 0, nil
}

// Start publishes one remote intake request. The task ID is generated before
// this call and becomes both the workspace identity and the input idempotency
// namespace; there is no hidden upsert because duplicate identity means two
// operators would otherwise merge unrelated checkouts.
func (s *ServiceProvisionStore) Start(ctx context.Context, task, target string, spec ServiceProvisionSpec) (ServiceProvision, error) {
	if s == nil || s.store == nil {
		return ServiceProvision{}, errors.New("service provision store is closed")
	}
	p := ServiceProvision{Task: task, State: ServiceProvisionPending, TargetPlacement: target, Spec: spec}
	if err := validateServiceProvision(p); err != nil {
		return ServiceProvision{}, err
	}
	specJSON, err := json.Marshal(spec)
	if err != nil {
		return ServiceProvision{}, err
	}
	nowSQL := s.store.nowSQL()
	insert := "INSERT INTO coder_service_provisions (scope,task_id,provision_state,target_placement,spec_json,worker_id,run_id,provision_error,provision_warning,claim_count,revision,created_ms,updated_ms) VALUES (?,?,'pending',?,?,'','','','',0,1," + nowSQL + "," + nowSQL + ")"
	args := []any{s.store.scope, task, target, string(specJSON)}
	if err := s.store.lifecycleTx(ctx, func(tx *sql.Tx) error {
		// Retiring a placement and admitting intake for it span two product
		// tables. Rechecking the tombstone inside the shared lifecycle critical
		// section is what makes this more than a best-effort preflight: either
		// this insertion wins first and decommission observes the active row, or
		// the tombstone wins first and admission fails here.
		retired, err := s.store.placementDecommissionedTx(ctx, tx, target)
		if err != nil {
			return err
		}
		if retired {
			return fmt.Errorf("%w: target placement is decommissioned", ErrServiceWorkerAssignmentConflict)
		}
		if _, err := s.getFrom(ctx, tx, task); err == nil {
			return fmt.Errorf("%w: provision already exists", ErrServiceProvisionConflict)
		} else if !errors.Is(err, ErrServiceProvisionNotFound) {
			return err
		}
		if _, err := tx.ExecContext(ctx, s.store.query(insert), args...); err != nil {
			return fmt.Errorf("start service provision: %w", err)
		}
		return nil
	}); err != nil {
		return ServiceProvision{}, err
	}
	return s.Get(ctx, task)
}

// transitionOwnedRevision is the shared SQL compare-and-swap primitive. The
// expected revision prevents a scanner from completing work for a stale row
// generation after retry/requeue has already changed ownership.
func (s *ServiceProvisionStore) transitionOwnedRevision(ctx context.Context, task, worker string, expectedRevision int64, setSQL, unavailable string, setArgs []any, expectedStates ...string) (ServiceProvision, error) {
	if len(expectedStates) == 0 {
		return ServiceProvision{}, errors.New("service provision transition requires an expected state")
	}
	stateFilter := ""
	for i, state := range expectedStates {
		if err := validateServiceProvisionState(state); err != nil {
			return ServiceProvision{}, err
		}
		if i != 0 {
			stateFilter += ","
		}
		stateFilter += "'" + state + "'"
	}
	update := "UPDATE coder_service_provisions SET " + setSQL + ",revision=revision+1,updated_ms=" + s.store.nowSQL() + " WHERE " + s.store.taskWhere() + " AND revision=? AND provision_state IN (" + stateFilter + ")"
	args := append([]any{}, setArgs...)
	args = append(args, s.store.taskArgs(task)...)
	args = append(args, expectedRevision)
	if worker != "" {
		update += " AND " + s.store.eq("worker_id")
		args = append(args, s.store.eqArgs(worker)...)
	}
	res, err := s.store.db.ExecContext(ctx, s.store.query(update), args...)
	if err != nil {
		return ServiceProvision{}, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return ServiceProvision{}, err
	}
	if affected != 1 {
		current, readErr := s.Get(ctx, task)
		if readErr != nil {
			return ServiceProvision{}, readErr
		}
		return current, fmt.Errorf("%w: %s", ErrServiceProvisionConflict, unavailable)
	}
	return s.Get(ctx, task)
}

// Claim moves a pending row to the claiming worker. The returned row revision
// is the worker's fencing token for all terminal transitions.
func (s *ServiceProvisionStore) Claim(ctx context.Context, task, worker string, expectedRevision int64) (ServiceProvision, bool, error) {
	if expectedRevision <= 0 {
		return ServiceProvision{}, false, errors.New("service provision claim requires the scanned row revision")
	}
	if err := validateServiceMigrationKey("worker", worker); err != nil {
		return ServiceProvision{}, false, err
	}
	p, err := s.transitionOwnedRevision(ctx, task, "", expectedRevision, "provision_state='provisioning',worker_id=?,provision_error='',claim_count=claim_count+1", "provision is no longer pending", []any{worker}, ServiceProvisionPending)
	if errors.Is(err, ErrServiceProvisionConflict) {
		current, readErr := s.Get(ctx, task)
		if readErr != nil {
			return ServiceProvision{}, false, readErr
		}
		return current, false, nil
	}
	if err != nil {
		return ServiceProvision{}, false, err
	}
	return p, true, nil
}

// RenewClaim refreshes the liveness timestamp while clone/materialization is
// still running. It intentionally does not increment the semantic revision:
// renewal is proof of life for the same generation, not a state transition.
func (s *ServiceProvisionStore) RenewClaim(ctx context.Context, task, worker string) error {
	if err := validateServiceMigrationKey("worker", worker); err != nil {
		return err
	}
	update := "UPDATE coder_service_provisions SET updated_ms=" + s.store.nowSQL() + " WHERE " + s.store.taskWhere() + " AND provision_state='provisioning' AND " + s.store.eq("worker_id")
	args := append([]any{}, s.store.taskArgs(task)...)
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
		return fmt.Errorf("%w: provision claim ownership changed", ErrServiceProvisionConflict)
	}
	return nil
}

// Complete records that the worker finished task materialization. Ordinary
// remote intake must additionally reach durable queue admission; branch
// provisioning has no first run by design and therefore completes with an
// empty run ID only after workspace/thread/checkpoint publication. Queue input
// is additionally keyed by the provisioning identity because completion cannot
// be atomically committed with framework queue publication; a crash or stale
// claimant may therefore publish an at-least-once duplicate row, but durable
// replay must not execute the logical prompt twice.
func (s *ServiceProvisionStore) Complete(ctx context.Context, task, worker, runID, warning string, expectedRevision int64) (ServiceProvision, error) {
	if len(runID) > 191 {
		return ServiceProvision{}, errors.New("service provision completion requires a bounded run ID")
	}
	if runID == "" {
		current, err := s.Get(ctx, task)
		if err != nil {
			return ServiceProvision{}, err
		}
		if current.Spec.SourceKind != ServiceProvisionSourceBranch {
			return ServiceProvision{}, errors.New("non-branch service provision completion requires a run ID")
		}
	}
	if err := validateServiceMigrationKey("worker", worker); err != nil {
		return ServiceProvision{}, err
	}
	return s.transitionOwnedRevision(ctx, task, worker, expectedRevision, "provision_state='completed',run_id=?,provision_error='',provision_warning=?", "provision completion ownership changed", []any{runID, truncateServiceProvisionDiagnostic(warning)}, ServiceProvisionProvisioning)
}

// Fail records an operator-visible terminal error. Automatic failure retry is
// deliberately absent: filesystem corruption and ambiguous queue publication
// need the explicit retry edge, whose recovery logic knows how to clean only
// provision-owned partial state.
func (s *ServiceProvisionStore) Fail(ctx context.Context, task, worker string, expectedRevision int64, cause error) (ServiceProvision, error) {
	if cause == nil {
		return ServiceProvision{}, errors.New("service provision failure requires a cause")
	}
	if err := validateServiceMigrationKey("worker", worker); err != nil {
		return ServiceProvision{}, err
	}
	return s.transitionOwnedRevision(ctx, task, worker, expectedRevision, "provision_state='failed',provision_error=?", "provision failure ownership changed", []any{truncateServiceProvisionDiagnostic(cause.Error())}, ServiceProvisionProvisioning)
}

// Retry moves a failed row back to pending and clears stale worker/run evidence.
// It does not delete worker-local files; the claiming worker decides whether a
// valid exact workspace can be reused or a provision-owned partial directory
// must be reset before materialization.
func (s *ServiceProvisionStore) Retry(ctx context.Context, task string) (ServiceProvision, error) {
	return s.RetryToTarget(ctx, task, "")
}

// RetryToTarget is the explicit operator retry edge for placements that may
// have moved since the failed row was written. An empty target preserves the
// existing target; a non-empty target is validated and atomically becomes the
// retried row's only delivery placement inside the lifecycle critical section.
func (s *ServiceProvisionStore) RetryToTarget(ctx context.Context, task, target string) (ServiceProvision, error) {
	current, err := s.Get(ctx, task)
	if err != nil {
		return ServiceProvision{}, err
	}
	if target == "" {
		target = current.TargetPlacement
	}
	if err := validateServiceMigrationKey("target placement", target); err != nil {
		return ServiceProvision{}, err
	}
	var outcome ServiceProvision
	var transitionErr error
	err = s.store.lifecycleTx(ctx, func(tx *sql.Tx) error {
		// Retrying terminal failure history is new intake admission, not merely
		// editing history. The tombstone check therefore belongs in the same
		// serialized critical section as the failed→pending compare-and-swap;
		// otherwise decommission can win between the check and this update and
		// leave undeliverable pending work on a retired execution domain.
		retired, err := s.store.placementDecommissionedTx(ctx, tx, target)
		if err != nil {
			return err
		}
		if retired {
			outcome = current
			transitionErr = fmt.Errorf("%w: target placement is decommissioned", ErrServiceWorkerAssignmentConflict)
			return transitionErr
		}
		update := "UPDATE coder_service_provisions SET provision_state='pending',target_placement=?,worker_id='',run_id='',provision_error='',provision_warning='',revision=revision+1,updated_ms=" + s.store.nowSQL() + " WHERE " + s.store.taskWhere() + " AND revision=? AND provision_state='failed'"
		args := []any{target}
		args = append(args, s.store.taskArgs(task)...)
		args = append(args, current.Revision)
		res, err := tx.ExecContext(ctx, s.store.query(update), args...)
		if err != nil {
			return err
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if affected != 1 {
			latest, readErr := s.getFrom(ctx, tx, task)
			if readErr != nil {
				return readErr
			}
			outcome = latest
			transitionErr = fmt.Errorf("%w: only a failed provision can be retried", ErrServiceProvisionConflict)
			return transitionErr
		}
		return nil
	})
	if err != nil {
		if transitionErr != nil {
			return outcome, transitionErr
		}
		return ServiceProvision{}, err
	}
	return s.Get(ctx, task)
}

// CancelPending is the only cancellation edge. Once a worker claims the row it
// may already be mutating a clone or reaching queue admission, so cancelling
// then would risk reporting cancellation while execution still starts.
func (s *ServiceProvisionStore) CancelPending(ctx context.Context, task string) (ServiceProvision, error) {
	current, err := s.Get(ctx, task)
	if err != nil {
		return ServiceProvision{}, err
	}
	if current.State == ServiceProvisionPending && current.ClaimCount != 0 {
		// This pending row is stale-claim recovery, not never-started intake.
		// The original claimant may have died after clone/filesystem mutation or
		// after queue admission but before completion; declaring cancellation now
		// would be a false lifecycle statement even if no second worker has yet
		// reclaimed the row.
		return current, fmt.Errorf("%w: provision was already claimed and may have begun execution", ErrServiceProvisionConflict)
	}
	return s.transitionOwnedRevision(ctx, task, "", current.Revision, "provision_state='cancelled',provision_error=''", "only a never-claimed pending provision can be cancelled", nil, ServiceProvisionPending)
}

// RequeueStaleClaims returns abandoned claimed rows to pending. Retry is safe
// because every execution step is either before first admission or protected by
// the provisioning-stable input key after admission.
func (s *ServiceProvisionStore) RequeueStaleClaims(ctx context.Context, before time.Time) error {
	if s == nil || s.store == nil {
		return errors.New("service provision store is closed")
	}
	update := "UPDATE coder_service_provisions SET provision_state='pending',worker_id='',revision=revision+1,updated_ms=" + s.store.nowSQL() + " WHERE " + s.store.eq("scope") + " AND provision_state='provisioning' AND updated_ms<?"
	args := append([]any{}, s.store.eqArgs(s.store.scope)...)
	args = append(args, before.UnixMilli())
	if _, err := s.store.db.ExecContext(ctx, s.store.query(update), args...); err != nil {
		return fmt.Errorf("requeue stale service provision claim: %w", err)
	}
	return nil
}

// decommissionPlacementGuarded writes the permanent placement tombstone while
// holding the same lifecycle critical section used by provisioning admission.
// Service still performs the richer assignment/migration/drain preflight so it
// can report the exact blocking task; this final transaction is the atomicity
// boundary for the provisioning half of that decision. Without it, a pending
// intake row could be inserted or resurrected between the preflight scan and
// the tombstone write even though every individual SQL statement was correct.
func (s *serviceProvisionStore) decommissionPlacementGuarded(ctx context.Context, placement string) error {
	if err := validateServiceMigrationKey("placement", placement); err != nil {
		return err
	}
	return s.lifecycleTx(ctx, func(tx *sql.Tx) error {
		query := "SELECT COUNT(*) FROM coder_service_provisions WHERE " + s.eq("scope") + " AND " + s.eq("target_placement") + " AND provision_state IN ('pending','provisioning')"
		args := append(s.eqArgs(s.scope), s.eqArgs(placement)...)
		var active int
		if err := tx.QueryRowContext(ctx, s.query(query), args...).Scan(&active); err != nil {
			return fmt.Errorf("inspect active provisions inside lifecycle lock: %w", err)
		}
		if active != 0 {
			return fmt.Errorf("%w: remote intake is still active on this placement", ErrServiceWorkerAssignmentConflict)
		}
		insert := "INSERT INTO coder_service_decommissioned_placements (scope,placement,created_ms) VALUES (?,?,?)"
		if s.d == log.MySQL {
			insert = "INSERT IGNORE" + insert[len("INSERT"):]
		} else {
			insert += " ON CONFLICT(scope,placement) DO NOTHING"
		}
		if _, err := tx.ExecContext(ctx, s.query(insert), s.scope, placement, time.Now().UnixMilli()); err != nil {
			return fmt.Errorf("decommission service placement: %w", err)
		}
		return nil
	})
}

// ServiceProvisionStaleBefore exposes the fixed claim timeout shared by
// controllers and tests without making it a second operator configuration
// surface.
func ServiceProvisionStaleBefore(now time.Time) time.Time {
	return now.Add(-serviceProvisionWorkerStaleAfter)
}

func (s *ServiceStore) serviceProvisions() (*ServiceProvisionStore, error) {
	if s == nil || s.provisions == nil {
		return nil, errors.New("service provision coordination is unavailable for this store")
	}
	return s.provisions, nil
}

func (s *ServiceStore) serviceProvisionDatabaseTime(ctx context.Context) (time.Time, error) {
	store, err := s.serviceProvisions()
	if err != nil {
		return time.Time{}, err
	}
	return store.store.dbNow(ctx)
}

// ServiceProvision reads the current provisioning row for diagnostics and
// console rendering. It is not an ownership token.
func (s *ServiceStore) ServiceProvision(ctx context.Context, task string) (ServiceProvision, error) {
	store, err := s.serviceProvisions()
	if err != nil {
		return ServiceProvision{}, err
	}
	return store.Get(ctx, task)
}

func (s *ServiceStore) ListServiceProvisions(ctx context.Context) ([]ServiceProvision, error) {
	store, err := s.serviceProvisions()
	if err != nil {
		return nil, err
	}
	return store.List(ctx)
}

func (s *ServiceStore) StartServiceProvision(ctx context.Context, task, target string, spec ServiceProvisionSpec) (ServiceProvision, error) {
	store, err := s.serviceProvisions()
	if err != nil {
		return ServiceProvision{}, err
	}
	return store.Start(ctx, task, target, spec)
}

func (s *ServiceStore) ListPendingServiceProvisionsForPlacement(ctx context.Context, placement string, limit int) ([]ServiceProvision, error) {
	store, err := s.serviceProvisions()
	if err != nil {
		return nil, err
	}
	return store.ListPendingForPlacement(ctx, placement, limit)
}

func (s *ServiceStore) ClaimServiceProvision(ctx context.Context, task, worker string, expectedRevision int64) (ServiceProvision, bool, error) {
	store, err := s.serviceProvisions()
	if err != nil {
		return ServiceProvision{}, false, err
	}
	return store.Claim(ctx, task, worker, expectedRevision)
}

func (s *ServiceStore) RenewServiceProvisionClaim(ctx context.Context, task, worker string) error {
	store, err := s.serviceProvisions()
	if err != nil {
		return err
	}
	return store.RenewClaim(ctx, task, worker)
}

func (s *ServiceStore) CompleteServiceProvision(ctx context.Context, task, worker, runID, warning string, expectedRevision int64) (ServiceProvision, error) {
	store, err := s.serviceProvisions()
	if err != nil {
		return ServiceProvision{}, err
	}
	return store.Complete(ctx, task, worker, runID, warning, expectedRevision)
}

func (s *ServiceStore) FailServiceProvision(ctx context.Context, task, worker string, expectedRevision int64, cause error) (ServiceProvision, error) {
	store, err := s.serviceProvisions()
	if err != nil {
		return ServiceProvision{}, err
	}
	return store.Fail(ctx, task, worker, expectedRevision, cause)
}

func (s *ServiceStore) RetryServiceProvision(ctx context.Context, task string) (ServiceProvision, error) {
	store, err := s.serviceProvisions()
	if err != nil {
		return ServiceProvision{}, err
	}
	return store.Retry(ctx, task)
}

func (s *ServiceStore) RetryServiceProvisionToTarget(ctx context.Context, task, target string) (ServiceProvision, error) {
	store, err := s.serviceProvisions()
	if err != nil {
		return ServiceProvision{}, err
	}
	return store.RetryToTarget(ctx, task, target)
}

func (s *ServiceStore) CancelPendingServiceProvision(ctx context.Context, task string) (ServiceProvision, error) {
	store, err := s.serviceProvisions()
	if err != nil {
		return ServiceProvision{}, err
	}
	return store.CancelPending(ctx, task)
}

func (s *ServiceStore) RequeueStaleServiceProvisionClaims(ctx context.Context, before time.Time) error {
	store, err := s.serviceProvisions()
	if err != nil {
		return err
	}
	return store.RequeueStaleClaims(ctx, before)
}
