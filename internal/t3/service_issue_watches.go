package t3

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/threads3/threads3/log"
)

const (
	// Issue watches are operator-managed automation configuration. Enabled is
	// intentionally an explicit durable state rather than inferred from row
	// existence so a control-plane restart cannot resume polling after the
	// operator paused it in another process.
	ServiceIssueWatchEnabled = "enabled"
	ServiceIssueWatchPaused  = "paused"
)

var (
	// ErrServiceIssueWatchNotFound means the durable automation row does not
	// exist in this service-store scope.
	ErrServiceIssueWatchNotFound = errors.New("service issue watch not found")
	// ErrServiceIssueWatchConflict means the requested lifecycle edge conflicts
	// with the durable row state or with another control-plane writer.
	ErrServiceIssueWatchConflict = errors.New("service issue watch state conflict")
)

// ServiceIssueWatch is durable operator intent for polling one canonical
// GitHub repository/label into remote intake. Template is a partial
// ServiceProvisionSpec: prompt and issue identity fields are filled only after
// the poller fetches the exact issue snapshot. The row contains no token or
// credential material; GitHub read credentials stay in the control-plane
// process environment and clone credentials stay on the target worker.
type ServiceIssueWatch struct {
	ID              string               `json:"id"`
	State           string               `json:"state"`
	Owner           string               `json:"owner"`
	Repo            string               `json:"repo"`
	Label           string               `json:"label"`
	TargetPlacement string               `json:"target_placement"`
	Template        ServiceProvisionSpec `json:"template"`
	LastPollAt      time.Time            `json:"last_poll_at,omitempty"`
	Error           string               `json:"error,omitempty"`
	Revision        int64                `json:"revision"`
	CreatedAt       time.Time            `json:"created_at"`
	UpdatedAt       time.Time            `json:"updated_at"`
}

// ServiceIssueIntake is the dedupe authority linking one GitHub issue identity
// to the preallocated task/provision row. It is deliberately small audit
// metadata; the exact prompt snapshot lives in the provisioning spec and the
// durable thread input, not in a second mutable copy here.
type ServiceIssueIntake struct {
	Key           string    `json:"key"`
	Owner         string    `json:"owner"`
	Repo          string    `json:"repo"`
	Number        int       `json:"number"`
	WatchID       string    `json:"watch_id"`
	WatchRevision int64     `json:"watch_revision"`
	Task          string    `json:"task"`
	IssueURL      string    `json:"issue_url"`
	IssueTitle    string    `json:"issue_title"`
	CreatedAt     time.Time `json:"created_at"`
}

func serviceIssueWatchDDL(d log.SQLDialect) string {
	key, specType, opts := "TEXT", "TEXT", ""
	if d == log.MySQL {
		key, opts = "VARCHAR(191)", " ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin"
		specType = "MEDIUMTEXT"
	}
	return `CREATE TABLE IF NOT EXISTS coder_service_issue_watches (
    scope ` + key + ` NOT NULL,
    watch_id ` + key + ` NOT NULL,
    watch_state VARCHAR(16) NOT NULL,
    repository_owner ` + key + ` NOT NULL,
    repository_name ` + key + ` NOT NULL,
    issue_label ` + key + ` NOT NULL,
    target_placement ` + key + ` NOT NULL,
    template_json ` + specType + ` NOT NULL,
    last_poll_ms BIGINT NOT NULL,
    watch_error VARCHAR(4096) NOT NULL,
    revision BIGINT NOT NULL,
    created_ms BIGINT NOT NULL,
    updated_ms BIGINT NOT NULL,
    PRIMARY KEY (scope, watch_id)
)` + opts
}

func serviceIssueIntakeDDL(d log.SQLDialect) string {
	key, opts := "TEXT", ""
	if d == log.MySQL {
		key, opts = "VARCHAR(191)", " ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin"
	}
	return `CREATE TABLE IF NOT EXISTS coder_service_issue_intakes (
    scope ` + key + ` NOT NULL,
    issue_key ` + key + ` NOT NULL,
    repository_owner ` + key + ` NOT NULL,
    repository_name ` + key + ` NOT NULL,
    issue_number BIGINT NOT NULL,
    watch_id ` + key + ` NOT NULL,
    watch_revision BIGINT NOT NULL,
    task_id ` + key + ` NOT NULL,
    issue_url VARCHAR(4096) NOT NULL,
    issue_title VARCHAR(2048) NOT NULL,
    created_ms BIGINT NOT NULL,
    PRIMARY KEY (scope, issue_key)
)` + opts
}

// ServiceIssueIntakeKey is the deterministic dedupe identity for one issue.
// Hashing keeps the SQL primary key bounded and portable across MySQL index
// limits without putting repository punctuation rules into the schema. The
// exact owner/repo/number are stored beside it and compared before reuse, so
// a theoretical collision is corrupt evidence rather than silent aliasing.
func ServiceIssueIntakeKey(owner, repo string, number int) string {
	// github.com repository identity is case-insensitive. Canonicalizing the
	// dedupe key prevents Threads3/Coder and threads3/coder watch spellings
	// from becoming two automation tasks for one issue, while the stored exact
	// fields still make corruption/collision evidence explicit.
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s/%s#%d", strings.ToLower(owner), strings.ToLower(repo), number)))
	return hex.EncodeToString(sum[:])
}

func validateServiceIssueWatchState(state string) error {
	switch state {
	case ServiceIssueWatchEnabled, ServiceIssueWatchPaused:
		return nil
	default:
		return fmt.Errorf("service issue watch state %q is invalid", state)
	}
}

func validateServiceIssueWatch(w ServiceIssueWatch) error {
	for label, value := range map[string]string{
		"watch ID":         w.ID,
		"repository owner": w.Owner,
		"repository name":  w.Repo,
		"issue label":      w.Label,
		"target placement": w.TargetPlacement,
	} {
		if err := validateServiceMigrationKey(label, value); err != nil {
			return err
		}
	}
	if err := validateServiceIssueWatchState(w.State); err != nil {
		return err
	}
	if w.Owner != strings.ToLower(w.Owner) || w.Repo != strings.ToLower(w.Repo) {
		return errors.New("service issue watch repository identity must use canonical lowercase github.com spelling")
	}
	// A template deliberately has no prompt or issue identity yet. Validate the
	// launch policy by temporarily supplying prompt-shaped data, then separately
	// pin the fields that must not be operator-prefilled: otherwise one corrupted
	// watch row could turn later unrelated issues into stale prompt input.
	template := w.Template
	if template.Prompt != "" || template.IssueURL != "" || template.IssueRepository != "" || template.IssueNumber != 0 || template.IssueTitle != "" {
		return errors.New("service issue watch template must not contain prompt or issue identity")
	}
	template.Prompt = "template validation prompt"
	return validateServiceProvisionSpec(template)
}

func validateServiceIssueIntake(row ServiceIssueIntake) error {
	if row.Number <= 0 {
		return errors.New("service issue intake number must be positive")
	}
	if row.Key != ServiceIssueIntakeKey(row.Owner, row.Repo, row.Number) {
		return errors.New("service issue intake key does not match issue identity")
	}
	if row.Owner != strings.ToLower(row.Owner) || row.Repo != strings.ToLower(row.Repo) {
		return errors.New("service issue intake repository identity must use canonical lowercase github.com spelling")
	}
	if row.WatchRevision <= 0 {
		return errors.New("service issue intake must carry the positive watch revision that authorized polling")
	}
	for label, value := range map[string]string{
		"repository owner": row.Owner,
		"repository name":  row.Repo,
		"watch ID":         row.WatchID,
		"task":             row.Task,
	} {
		if err := validateServiceMigrationKey(label, value); err != nil {
			return err
		}
	}
	if err := validateServiceProvisionText("issue URL", row.IssueURL, serviceProvisionMaxFieldBytes, true); err != nil {
		return err
	}
	return validateServiceProvisionText("issue title", row.IssueTitle, 2048, false)
}

func scanServiceIssueWatch(scanner interface {
	Scan(dest ...any) error
}) (ServiceIssueWatch, error) {
	var w ServiceIssueWatch
	var templateJSON string
	var lastPollMS, createdMS, updatedMS int64
	if err := scanner.Scan(&w.ID, &w.State, &w.Owner, &w.Repo, &w.Label, &w.TargetPlacement, &templateJSON, &lastPollMS, &w.Error, &w.Revision, &createdMS, &updatedMS); err != nil {
		return ServiceIssueWatch{}, err
	}
	if err := json.Unmarshal([]byte(templateJSON), &w.Template); err != nil {
		return ServiceIssueWatch{}, fmt.Errorf("stored service issue watch template is corrupt: %w", err)
	}
	if lastPollMS != 0 {
		w.LastPollAt = time.UnixMilli(lastPollMS).UTC()
	}
	w.CreatedAt = time.UnixMilli(createdMS).UTC()
	w.UpdatedAt = time.UnixMilli(updatedMS).UTC()
	if err := validateServiceIssueWatch(w); err != nil {
		return ServiceIssueWatch{}, fmt.Errorf("stored service issue watch is corrupt: %w", err)
	}
	return w, nil
}

const serviceIssueWatchColumns = "watch_id,watch_state,repository_owner,repository_name,issue_label,target_placement,template_json,last_poll_ms,watch_error,revision,created_ms,updated_ms"

// CreateIssueWatch inserts one explicit operator watch. Duplicate rows are not
// upserted because silently changing target placement or launch policy would
// make automation behavior depend on whichever writer happened to be last.
func (s *ServiceProvisionStore) CreateIssueWatch(ctx context.Context, w ServiceIssueWatch) (ServiceIssueWatch, error) {
	if s == nil || s.store == nil {
		return ServiceIssueWatch{}, errors.New("service issue watch store is closed")
	}
	if w.State == "" {
		w.State = ServiceIssueWatchEnabled
	}
	if err := validateServiceIssueWatch(w); err != nil {
		return ServiceIssueWatch{}, err
	}
	templateJSON, err := json.Marshal(w.Template)
	if err != nil {
		return ServiceIssueWatch{}, err
	}
	insert := "INSERT INTO coder_service_issue_watches (scope," + serviceIssueWatchColumns + ") VALUES (?,?,?,?,?,?,?,?,0,'',1," + s.store.nowSQL() + "," + s.store.nowSQL() + ")"
	args := []any{s.store.scope, w.ID, w.State, w.Owner, w.Repo, w.Label, w.TargetPlacement, string(templateJSON)}
	if _, err := s.store.db.ExecContext(ctx, s.store.query(insert), args...); err != nil {
		return ServiceIssueWatch{}, fmt.Errorf("create service issue watch: %w", err)
	}
	return s.GetIssueWatch(ctx, w.ID)
}

// GetIssueWatch reads one row for control-plane lifecycle operations.
func (s *ServiceProvisionStore) GetIssueWatch(ctx context.Context, id string) (ServiceIssueWatch, error) {
	if s == nil || s.store == nil {
		return ServiceIssueWatch{}, errors.New("service issue watch store is closed")
	}
	query := "SELECT " + serviceIssueWatchColumns + " FROM coder_service_issue_watches WHERE " + s.store.eq("scope") + " AND " + s.store.eq("watch_id")
	args := append(s.store.eqArgs(s.store.scope), s.store.eqArgs(id)...)
	row := s.store.db.QueryRowContext(ctx, s.store.query(query), args...)
	w, err := scanServiceIssueWatch(row)
	if errors.Is(err, sql.ErrNoRows) {
		return ServiceIssueWatch{}, ErrServiceIssueWatchNotFound
	}
	return w, err
}

// ListIssueWatches returns every durable watch for console rendering and the
// control-plane poller. Rows are small operator configuration, so a full list
// is intentional in v0 rather than an unbounded user-content scan.
func (s *ServiceProvisionStore) ListIssueWatches(ctx context.Context) ([]ServiceIssueWatch, error) {
	if s == nil || s.store == nil {
		return nil, errors.New("service issue watch store is closed")
	}
	query := "SELECT " + serviceIssueWatchColumns + " FROM coder_service_issue_watches WHERE " + s.store.eq("scope") + " ORDER BY created_ms,watch_id"
	rows, err := s.store.db.QueryContext(ctx, s.store.query(query), s.store.eqArgs(s.store.scope)...)
	if err != nil {
		return nil, fmt.Errorf("list service issue watches: %w", err)
	}
	defer rows.Close()
	out := []ServiceIssueWatch{}
	for rows.Next() {
		w, err := scanServiceIssueWatch(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// SetIssueWatchState pauses or resumes polling. The transition is deliberately
// idempotent: repeating the operator action after a network retry must not
// create a second lifecycle event or resurrect a deleted row.
func (s *ServiceProvisionStore) SetIssueWatchState(ctx context.Context, id, state string) (ServiceIssueWatch, error) {
	if err := validateServiceIssueWatchState(state); err != nil {
		return ServiceIssueWatch{}, err
	}
	update := "UPDATE coder_service_issue_watches SET watch_state=?,revision=revision+1,updated_ms=" + s.store.nowSQL() + " WHERE " + s.store.eq("scope") + " AND " + s.store.eq("watch_id")
	args := []any{state}
	args = append(args, s.store.eqArgs(s.store.scope)...)
	args = append(args, s.store.eqArgs(id)...)
	// Pause/resume shares the admission lifecycle critical section. Without this,
	// StartForIssue could observe the old enabled row, wait behind the pause
	// write, and then commit a brand-new issue after the operator's pause had
	// already returned success.
	err := s.store.lifecycleTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, s.store.query(update), args...)
		if err != nil {
			return fmt.Errorf("set service issue watch state: %w", err)
		}
		if affected, err := res.RowsAffected(); err != nil {
			return err
		} else if affected != 1 {
			return ErrServiceIssueWatchNotFound
		}
		return nil
	})
	if err != nil {
		return ServiceIssueWatch{}, err
	}
	return s.GetIssueWatch(ctx, id)
}

// DeleteIssueWatch removes automation configuration only while paused. Intake
// dedupe rows are retained as audit evidence and, more importantly, as the
// authority preventing a recreated watch from duplicating an already admitted
// issue task.
func (s *ServiceProvisionStore) DeleteIssueWatch(ctx context.Context, id string) error {
	deleteSQL := "DELETE FROM coder_service_issue_watches WHERE " + s.store.eq("scope") + " AND " + s.store.eq("watch_id") + " AND watch_state='paused'"
	args := append(s.store.eqArgs(s.store.scope), s.store.eqArgs(id)...)
	conflict := false
	err := s.store.lifecycleTx(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, s.store.query(deleteSQL), args...)
		if err != nil {
			return fmt.Errorf("delete service issue watch: %w", err)
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if affected == 1 {
			return nil
		}
		conflict = true
		return fmt.Errorf("%w: only a paused issue watch can be deleted", ErrServiceIssueWatchConflict)
	})
	if err != nil {
		if !conflict {
			return err
		}
		if _, readErr := s.GetIssueWatch(ctx, id); errors.Is(readErr, ErrServiceIssueWatchNotFound) {
			return readErr
		}
		return err
	}
	return nil
}

// RecordIssueWatchPoll stores the last operational poll result. Errors are
// diagnostics only; they do not disable the watch because a transient GitHub
// failure must not silently stop automation after the network recovers.
func (s *ServiceProvisionStore) RecordIssueWatchPoll(ctx context.Context, id string, pollErr error) error {
	diagnostic := ""
	if pollErr != nil {
		diagnostic = truncateServiceProvisionDiagnostic(pollErr.Error())
	}
	update := "UPDATE coder_service_issue_watches SET last_poll_ms=" + s.store.nowSQL() + ",watch_error=?,updated_ms=" + s.store.nowSQL() + " WHERE " + s.store.eq("scope") + " AND " + s.store.eq("watch_id")
	args := []any{diagnostic}
	args = append(args, s.store.eqArgs(s.store.scope)...)
	args = append(args, s.store.eqArgs(id)...)
	res, err := s.store.db.ExecContext(ctx, s.store.query(update), args...)
	if err != nil {
		return fmt.Errorf("record service issue watch poll: %w", err)
	}
	if affected, err := res.RowsAffected(); err != nil {
		return err
	} else if affected != 1 {
		return ErrServiceIssueWatchNotFound
	}
	return nil
}

func scanServiceIssueIntake(scanner interface {
	Scan(dest ...any) error
}) (ServiceIssueIntake, error) {
	var row ServiceIssueIntake
	var createdMS int64
	if err := scanner.Scan(&row.Key, &row.Owner, &row.Repo, &row.Number, &row.WatchID, &row.WatchRevision, &row.Task, &row.IssueURL, &row.IssueTitle, &createdMS); err != nil {
		return ServiceIssueIntake{}, err
	}
	row.CreatedAt = time.UnixMilli(createdMS).UTC()
	if err := validateServiceIssueIntake(row); err != nil {
		return ServiceIssueIntake{}, fmt.Errorf("stored service issue intake is corrupt: %w", err)
	}
	return row, nil
}

const serviceIssueIntakeColumns = "issue_key,repository_owner,repository_name,issue_number,watch_id,watch_revision,task_id,issue_url,issue_title,created_ms"

// IssueIntakeExists is the poller's cheap preflight before fetching prompt
// content. It is an optimization only; StartForIssue remains the atomic
// authority because another control plane can admit the same issue after this
// read and before the insertion transaction.
func (s *ServiceProvisionStore) IssueIntakeExists(ctx context.Context, owner, repo string, number int) (bool, error) {
	if s == nil || s.store == nil {
		return false, errors.New("service issue watch store is closed")
	}
	key := ServiceIssueIntakeKey(owner, repo, number)
	query := "SELECT " + serviceIssueIntakeColumns + " FROM coder_service_issue_intakes WHERE " + s.store.eq("scope") + " AND " + s.store.eq("issue_key")
	args := append(s.store.eqArgs(s.store.scope), s.store.eqArgs(key)...)
	existing, err := scanServiceIssueIntake(s.store.db.QueryRowContext(ctx, s.store.query(query), args...))
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect service issue intake dedupe: %w", err)
	}
	if existing.Owner != owner || existing.Repo != repo || existing.Number != number {
		return false, errors.New("service issue intake key collides with different issue identity")
	}
	return true, nil
}

// ListIssueIntakes exposes the dedupe/audit mapping to the console. The list is
// bounded by operator request rather than silently loading an unbounded issue
// history into one response.
func (s *ServiceProvisionStore) ListIssueIntakes(ctx context.Context, limit int) ([]ServiceIssueIntake, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	query := "SELECT " + serviceIssueIntakeColumns + " FROM coder_service_issue_intakes WHERE " + s.store.eq("scope") + " ORDER BY created_ms DESC LIMIT ?"
	rows, err := s.store.db.QueryContext(ctx, s.store.query(query), append(s.store.eqArgs(s.store.scope), limit)...)
	if err != nil {
		return nil, fmt.Errorf("list service issue intakes: %w", err)
	}
	defer rows.Close()
	out := []ServiceIssueIntake{}
	for rows.Next() {
		row, err := scanServiceIssueIntake(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// StartForIssue atomically writes the dedupe mapping and the provisioning row.
// The lifecycle lock serializes this with placement retirement and with other
// pollers using the same method. That transaction is the important exactly-once
// boundary: GitHub polling is at-least-once and process crash recovery must not
// create two task identities for the same issue.
func (s *ServiceProvisionStore) StartForIssue(ctx context.Context, task, target string, spec ServiceProvisionSpec, intake ServiceIssueIntake) (ServiceProvision, bool, error) {
	p := ServiceProvision{Task: task, State: ServiceProvisionPending, TargetPlacement: target, Spec: spec}
	if err := validateServiceProvision(p); err != nil {
		return ServiceProvision{}, false, err
	}
	if intake.Task != task || intake.Key == "" {
		return ServiceProvision{}, false, errors.New("service issue intake must reference the provisioned task")
	}
	if err := validateServiceIssueIntake(intake); err != nil {
		return ServiceProvision{}, false, err
	}
	specJSON, err := json.Marshal(spec)
	if err != nil {
		return ServiceProvision{}, false, err
	}
	duplicate := false
	err = s.store.lifecycleTx(ctx, func(tx *sql.Tx) error {
		retired, err := s.store.placementDecommissionedTx(ctx, tx, target)
		if err != nil {
			return err
		}
		if retired {
			return fmt.Errorf("%w: target placement is decommissioned", ErrServiceWorkerAssignmentConflict)
		}
		// The watch row is part of admission authority, not merely diagnostic
		// configuration. Checking it in this lifecycle critical section makes pause
		// or delete a real ordering boundary for a poll snapshot that was listed
		// before the operator changed the row.
		watchQuery := "SELECT watch_state,revision FROM coder_service_issue_watches WHERE " + s.store.eq("scope") + " AND " + s.store.eq("watch_id")
		watchArgs := append(s.store.eqArgs(s.store.scope), s.store.eqArgs(intake.WatchID)...)
		var watchState string
		var currentRevision int64
		if err := tx.QueryRowContext(ctx, s.store.query(watchQuery), watchArgs...).Scan(&watchState, &currentRevision); errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: issue watch no longer exists", ErrServiceIssueWatchConflict)
		} else if err != nil {
			return fmt.Errorf("inspect service issue watch before admission: %w", err)
		}
		if watchState != ServiceIssueWatchEnabled {
			return fmt.Errorf("%w: issue watch is not enabled", ErrServiceIssueWatchConflict)
		}
		if currentRevision != intake.WatchRevision {
			return fmt.Errorf("%w: issue watch changed after polling snapshot", ErrServiceIssueWatchConflict)
		}
		// Read the dedupe identity inside the same write-critical section. The
		// exact identity comparison catches hash collisions or corrupt rows instead
		// of treating two different issues as one automation input.
		existingQuery := "SELECT " + serviceIssueIntakeColumns + " FROM coder_service_issue_intakes WHERE " + s.store.eq("scope") + " AND " + s.store.eq("issue_key")
		existingArgs := append(s.store.eqArgs(s.store.scope), s.store.eqArgs(intake.Key)...)
		existing, readErr := scanServiceIssueIntake(tx.QueryRowContext(ctx, s.store.query(existingQuery), existingArgs...))
		switch {
		case readErr == nil:
			if existing.Owner != intake.Owner || existing.Repo != intake.Repo || existing.Number != intake.Number {
				return errors.New("service issue intake key collides with different issue identity")
			}
			duplicate = true
			return nil
		case errors.Is(readErr, sql.ErrNoRows):
			// No dedupe row exists yet. Any other error is database failure or
			// corrupt stored identity and must fail admission closed.
		default:
			return readErr
		}
		if _, err := s.getFrom(ctx, tx, task); err == nil {
			return fmt.Errorf("%w: provision already exists", ErrServiceProvisionConflict)
		} else if !errors.Is(err, ErrServiceProvisionNotFound) {
			return err
		}
		nowSQL := s.store.nowSQL()
		insertProvision := "INSERT INTO coder_service_provisions (scope,task_id,provision_state,target_placement,spec_json,worker_id,run_id,provision_error,provision_warning,claim_count,revision,created_ms,updated_ms) VALUES (?,?,'pending',?,?,'','','','',0,1," + nowSQL + "," + nowSQL + ")"
		provisionArgs := []any{s.store.scope, task, target, string(specJSON)}
		if _, err := tx.ExecContext(ctx, s.store.query(insertProvision), provisionArgs...); err != nil {
			return fmt.Errorf("start issue service provision: %w", err)
		}
		insertIntake := "INSERT INTO coder_service_issue_intakes (scope," + serviceIssueIntakeColumns + ") VALUES (?,?,?,?,?,?,?,?,?,?," + nowSQL + ")"
		intakeArgs := []any{s.store.scope, intake.Key, intake.Owner, intake.Repo, intake.Number, intake.WatchID, intake.WatchRevision, intake.Task, intake.IssueURL, intake.IssueTitle}
		if _, err := tx.ExecContext(ctx, s.store.query(insertIntake), intakeArgs...); err != nil {
			return fmt.Errorf("record service issue intake dedupe: %w", err)
		}
		return nil
	})
	if err != nil {
		return ServiceProvision{}, false, err
	}
	if duplicate {
		return ServiceProvision{}, false, nil
	}
	row, err := s.Get(ctx, task)
	return row, true, err
}

// ServiceStore wrappers keep all issue automation rows behind the same lazy
// backend-generation guard as provisioning. Poller, console and worker must not
// observe different SQL generations after a protected configuration rotation.
func (s *ServiceStore) CreateServiceIssueWatch(ctx context.Context, w ServiceIssueWatch) (ServiceIssueWatch, error) {
	store, err := s.serviceProvisions()
	if err != nil {
		return ServiceIssueWatch{}, err
	}
	return store.CreateIssueWatch(ctx, w)
}

func (s *ServiceStore) ServiceIssueWatch(ctx context.Context, id string) (ServiceIssueWatch, error) {
	store, err := s.serviceProvisions()
	if err != nil {
		return ServiceIssueWatch{}, err
	}
	return store.GetIssueWatch(ctx, id)
}

func (s *ServiceStore) ListServiceIssueWatches(ctx context.Context) ([]ServiceIssueWatch, error) {
	store, err := s.serviceProvisions()
	if err != nil {
		return nil, err
	}
	return store.ListIssueWatches(ctx)
}

func (s *ServiceStore) SetServiceIssueWatchState(ctx context.Context, id, state string) (ServiceIssueWatch, error) {
	store, err := s.serviceProvisions()
	if err != nil {
		return ServiceIssueWatch{}, err
	}
	return store.SetIssueWatchState(ctx, id, state)
}

func (s *ServiceStore) DeleteServiceIssueWatch(ctx context.Context, id string) error {
	store, err := s.serviceProvisions()
	if err != nil {
		return err
	}
	return store.DeleteIssueWatch(ctx, id)
}

func (s *ServiceStore) RecordServiceIssueWatchPoll(ctx context.Context, id string, pollErr error) error {
	store, err := s.serviceProvisions()
	if err != nil {
		return err
	}
	return store.RecordIssueWatchPoll(ctx, id, pollErr)
}

func (s *ServiceStore) ServiceIssueIntakeExists(ctx context.Context, owner, repo string, number int) (bool, error) {
	store, err := s.serviceProvisions()
	if err != nil {
		return false, err
	}
	return store.IssueIntakeExists(ctx, owner, repo, number)
}

func (s *ServiceStore) ListServiceIssueIntakes(ctx context.Context, limit int) ([]ServiceIssueIntake, error) {
	store, err := s.serviceProvisions()
	if err != nil {
		return nil, err
	}
	return store.ListIssueIntakes(ctx, limit)
}

func (s *ServiceStore) StartServiceProvisionForIssue(ctx context.Context, task, target string, spec ServiceProvisionSpec, intake ServiceIssueIntake) (ServiceProvision, bool, error) {
	store, err := s.serviceProvisions()
	if err != nil {
		return ServiceProvision{}, false, err
	}
	return store.StartForIssue(ctx, task, target, spec, intake)
}
