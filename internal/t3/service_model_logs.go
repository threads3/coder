package t3

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/threads3/threads3/log"
	"github.com/threads3/threads3/schema"
)

// Logs are operator diagnostics, separate from the durable conversation,
// review artifacts, task exports and the input to any subsequent model call.
// Keep the index small and read at most one pair of bodies on demand.
const (
	modelLogTTL         = 7 * 24 * time.Hour
	modelLogPerThread   = 40
	modelLogThreadBytes = 16 << 20
	modelLogTotal       = 256
	modelLogTotalBytes  = 64 << 20
	// Leave room for JSON escaping of two 2 MiB wire bodies plus their
	// public text projection. This is also a hard decompression bound.
	modelLogMaxDetail = 24 << 20
)

// ModelLogSummary describes one HTTP attempt, including unsuccessful retries.
// Received means a final model message arrived, not that the task succeeded.
type ModelLogSummary struct {
	ID                string        `json:"id"`
	StartedAt         time.Time     `json:"started_at"`
	DurationMS        int64         `json:"duration_ms"`
	Provider          string        `json:"provider"`
	Model             string        `json:"model"`
	Agent             string        `json:"agent,omitempty"`
	Attempt           int           `json:"attempt"`
	HTTPStatus        int           `json:"http_status,omitempty"`
	State             string        `json:"state"`
	Tool              string        `json:"tool,omitempty"`
	StopReason        string        `json:"stop_reason,omitempty"`
	Usage             *schema.Usage `json:"usage,omitempty"`
	RequestBytes      int           `json:"request_bytes"`
	ResponseBytes     int           `json:"response_bytes"`
	RequestTruncated  bool          `json:"request_truncated,omitempty"`
	ResponseTruncated bool          `json:"response_truncated,omitempty"`
	RequestFiltered   bool          `json:"request_filtered,omitempty"`
	ResponseFiltered  bool          `json:"response_filtered,omitempty"`
}

type ModelLogBodies struct {
	Request  string `json:"request"`
	Response string `json:"response"`
	// Final contains only public text and tool calls, captured before
	// middleware can revise the answer. It never replaces the wire response.
	Final string `json:"final,omitempty"`
}

type ModelLogIndex struct {
	Recording bool              `json:"recording"`
	Paused    bool              `json:"paused"`
	Calls     []ModelLogSummary `json:"calls"`
}

var ErrModelLogsUnavailable = errors.New("model logs unavailable")

type serviceModelLogs struct {
	*serviceOperatorMessageStore
	recording bool
}

// Reuse the shared writer, dialect, namespace and database clock. A worker
// and the web process need not run on the same host. An older read-only
// schema must not make the service or the execution queue unavailable.
func newServiceModelLogs(ctx context.Context, db *serviceOperatorMessageStore) *serviceModelLogs {
	key, blob, opts := "TEXT", "BLOB", ""
	switch db.d {
	case log.MySQL:
		key, blob, opts = "VARCHAR(191)", "MEDIUMBLOB", " ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin"
	case log.Postgres:
		blob = "BYTEA"
	}
	_, err := db.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS coder_service_model_logs (
        scope `+key+` NOT NULL, task_id `+key+` NOT NULL, thread_id TEXT NOT NULL,
        call_id VARCHAR(64) NOT NULL, recorded_ms BIGINT NOT NULL, body_size BIGINT NOT NULL,
        summary TEXT NOT NULL, bodies `+blob+` NOT NULL, PRIMARY KEY (scope, task_id, call_id)
    )`+opts)
	if err != nil {
		return nil
	}
	// Pauses must outlive ordinary log eviction and clearing. Use a bounded
	// index key because a service thread ID can be several KiB.
	_, err = db.db.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS coder_service_model_log_pauses (
		scope `+key+` NOT NULL, task_id `+key+` NOT NULL, thread_hash VARCHAR(64) NOT NULL,
		PRIMARY KEY (scope,task_id,thread_hash)
	)`+opts)
	if err != nil {
		return nil
	}
	enabled := !strings.EqualFold(strings.TrimSpace(os.Getenv("CODER_MODEL_LOGS")), "off")
	store := &serviceModelLogs{serviceOperatorMessageStore: db, recording: enabled}
	_, _ = db.db.ExecContext(ctx, db.query("DELETE FROM coder_service_model_logs WHERE scope=? AND recorded_ms <= "+db.nowSQL()+"-?"), db.scope, modelLogTTL.Milliseconds())
	return store
}

func (s *Service) modelLogStore() (*serviceModelLogs, error) {
	if s == nil || s.store == nil || s.store.modelLogs == nil {
		return nil, ErrModelLogsUnavailable
	}
	return s.store.modelLogs, nil
}

func (db *serviceModelLogs) session(task, thread string) (string, []any) {
	return " WHERE scope=? AND task_id=? AND thread_id=?", []any{db.scope, task, thread}
}

const modelLogPaused = `SELECT 1 FROM coder_service_model_log_pauses WHERE scope=? AND task_id=? AND thread_hash=?`

func modelLogThreadKey(thread string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(thread)))
}

// SetModelLogsPaused is idempotent and applies to calls saved by any worker
// sharing this service store. A session cannot override a service-wide opt-out.
func (s *Service) SetModelLogsPaused(ctx context.Context, task, thread string, paused bool) error {
	db, err := s.modelLogStore()
	if err != nil || !db.recording {
		return ErrModelLogsUnavailable
	}
	query := `DELETE FROM coder_service_model_log_pauses WHERE scope=? AND task_id=? AND thread_hash=?`
	if paused {
		query = `INSERT INTO coder_service_model_log_pauses (scope,task_id,thread_hash) VALUES (?,?,?)`
		if db.d == log.MySQL {
			query += " ON DUPLICATE KEY UPDATE thread_hash=thread_hash"
		} else {
			query += " ON CONFLICT DO NOTHING"
		}
	}
	_, err = db.db.ExecContext(ctx, db.query(query), db.scope, task, modelLogThreadKey(thread))
	return err
}

func (db *serviceModelLogs) paused(ctx context.Context, task, thread string) (bool, error) {
	var paused bool
	err := db.db.QueryRowContext(ctx, db.query("SELECT EXISTS("+modelLogPaused+")"), db.scope, task, modelLogThreadKey(thread)).Scan(&paused)
	return paused, err
}

func (s *Service) ListModelLogs(ctx context.Context, task, thread string) (ModelLogIndex, error) {
	db, err := s.modelLogStore()
	if err != nil {
		return ModelLogIndex{}, err
	}
	paused, err := db.paused(ctx, task, thread)
	if err != nil {
		return ModelLogIndex{}, err
	}
	list := ModelLogIndex{Recording: db.recording, Paused: paused, Calls: []ModelLogSummary{}}
	where, args := db.session(task, thread)
	rows, err := db.db.QueryContext(ctx, db.query("SELECT summary FROM coder_service_model_logs"+where+
		" AND recorded_ms > "+db.nowSQL()+"-? ORDER BY recorded_ms DESC,call_id DESC LIMIT ?"), append(args, modelLogTTL.Milliseconds(), modelLogPerThread)...)
	if err != nil {
		return list, err
	}
	defer rows.Close()
	for rows.Next() {
		var raw []byte
		var summary ModelLogSummary
		if err := rows.Scan(&raw); err != nil {
			return list, err
		}
		if err := json.Unmarshal(raw, &summary); err != nil {
			return list, err
		}
		list.Calls = append(list.Calls, summary)
	}
	// Multiple attempts can be saved within a single database millisecond.
	sort.SliceStable(list.Calls, func(i, j int) bool { return list.Calls[i].StartedAt.After(list.Calls[j].StartedAt) })
	return list, rows.Err()
}

func (s *Service) ReadModelLog(ctx context.Context, task, thread, id string) (ModelLogBodies, error) {
	db, err := s.modelLogStore()
	if err != nil {
		return ModelLogBodies{}, err
	}
	where, args := db.session(task, thread)
	var data []byte
	if err := db.db.QueryRowContext(ctx, db.query("SELECT bodies FROM coder_service_model_logs"+where+
		" AND call_id=? AND recorded_ms > "+db.nowSQL()+"-?"), append(args, id, modelLogTTL.Milliseconds())...).Scan(&data); err != nil {
		return ModelLogBodies{}, err
	}
	z, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return ModelLogBodies{}, err
	}
	defer z.Close()
	raw, err := io.ReadAll(io.LimitReader(z, modelLogMaxDetail+1))
	if err != nil || len(raw) > modelLogMaxDetail {
		return ModelLogBodies{}, ErrModelLogsUnavailable
	}
	var detail ModelLogBodies
	err = json.Unmarshal(raw, &detail)
	return detail, err
}

func (s *Service) ClearModelLogs(ctx context.Context, task, thread string) error {
	db, err := s.modelLogStore()
	if err != nil {
		return err
	}
	where, args := db.session(task, thread)
	_, err = db.db.ExecContext(ctx, db.query("DELETE FROM coder_service_model_logs"+where), args...)
	return err
}

func (db *serviceModelLogs) save(ctx context.Context, task, thread string, entry ModelLogSummary, detail ModelLogBodies) error {
	if !db.recording {
		return nil
	}
	entry.ID = rand.Text()
	summary, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	z, _ := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	enc := json.NewEncoder(z)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(detail); err != nil {
		return err
	}
	if err := z.Close(); err != nil {
		return err
	}
	tx, err := db.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Check the pause at write time, including for an HTTP request that
	// started before the operator pressed Pause. No setting is cached.
	result, err := tx.ExecContext(ctx, db.query(`INSERT INTO coder_service_model_logs
        (scope,task_id,thread_id,call_id,recorded_ms,body_size,summary,bodies)
        SELECT ?,?,?,?,`+db.nowSQL()+`,?,?,? WHERE NOT EXISTS (`+modelLogPaused+`)`),
		db.scope, task, thread, entry.ID, buf.Len(), string(summary), buf.Bytes(),
		db.scope, task, modelLogThreadKey(thread))
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil || n == 0 {
		return err
	}
	if err := db.prune(ctx, tx, task, thread); err != nil {
		return err
	}
	return tx.Commit()
}

// Only scan the bounded metadata index. Per-session eviction must not evict
// unrelated sessions until the shared byte/count budget is also exhausted.
func (db *serviceModelLogs) prune(ctx context.Context, tx *sql.Tx, task, thread string) error {
	rows, err := tx.QueryContext(ctx, db.query(`SELECT task_id,thread_id,call_id,body_size,
        recorded_ms <= `+db.nowSQL()+`-? FROM coder_service_model_logs
        WHERE scope=? ORDER BY recorded_ms DESC,call_id DESC`), modelLogTTL.Milliseconds(), db.scope)
	if err != nil {
		return err
	}
	defer rows.Close()
	var expired []string
	var count, size, localCount, localSize int
	for rows.Next() {
		var t, th, id string
		var n int
		var old bool
		if err := rows.Scan(&t, &th, &id, &n, &old); err != nil {
			return err
		}
		if !old && t == task && th == thread {
			localCount++
			localSize += n
			old = localCount > modelLogPerThread || localSize > modelLogThreadBytes
		}
		if !old {
			count++
			size += n
			old = count > modelLogTotal || size > modelLogTotalBytes
		}
		if old {
			expired = append(expired, id)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range expired {
		if _, err := tx.ExecContext(ctx, db.query("DELETE FROM coder_service_model_logs WHERE scope=? AND call_id=?"), db.scope, id); err != nil {
			return err
		}
	}
	return nil
}
