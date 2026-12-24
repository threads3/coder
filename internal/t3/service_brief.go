package t3

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/threads3/threads3/log"
)

// TaskBrief contains operator-authored text only. Saving it never submits an
// input. Clients may include the reviewed text in a subsequent user message.
type TaskBrief struct {
	Revision int64  `json:"revision"`
	Text     string `json:"text"`
}

var ErrBriefChanged = errors.New("task brief changed since review")

func taskBriefDDL(d log.SQLDialect) string {
	key, opts := "TEXT", ""
	if d == log.MySQL {
		key, opts = "VARCHAR(191)", " ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_0900_bin"
	}
	return `CREATE TABLE IF NOT EXISTS coder_task_briefs (
    scope ` + key + ` NOT NULL,
    task_id ` + key + ` NOT NULL,
    thread_key ` + key + ` NOT NULL,
    thread_id TEXT NOT NULL,
    revision BIGINT NOT NULL,
    brief_text TEXT NOT NULL,
    PRIMARY KEY(scope,task_id,thread_key)
)` + opts
}

func ValidateTaskBrief(text string) error {
	if err := validateServiceOperatorMessageText("task brief", text, 8000, false); err != nil {
		return err
	}
	if utf8.RuneCountInString(text) > 2000 {
		return errors.New("task brief exceeds 2000 characters")
	}
	return nil
}

// The thread ID is not bounded by the MySQL index key limit. The fixed-size
// index is only a locator. Also verify the full thread ID on every read.
func briefKey(thread string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(thread)))
}

func (s *serviceOperatorMessageStore) briefWhere() string {
	return s.eq("scope") + " AND " + s.eq("task_id") + " AND " + s.eq("thread_key")
}

func (s *serviceOperatorMessageStore) readBrief(ctx context.Context, reader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, task, thread string) (TaskBrief, error) {
	var brief TaskBrief
	var recorded string
	q := s.query("SELECT thread_id, revision, brief_text FROM coder_task_briefs WHERE " + s.briefWhere())
	err := reader.QueryRowContext(ctx, q, s.eqArgs(s.scope, task, briefKey(thread))...).Scan(&recorded, &brief.Revision, &brief.Text)
	if errors.Is(err, sql.ErrNoRows) {
		return TaskBrief{}, nil
	}
	if err != nil {
		return TaskBrief{}, fmt.Errorf("read task brief: %w", err)
	}
	if recorded != thread || brief.Revision <= 0 {
		return TaskBrief{}, errors.New("inconsistent task brief record")
	}
	return brief, nil
}

func (s *Service) TaskBrief(ctx context.Context, task, thread string) (TaskBrief, error) {
	if s == nil || s.store == nil || s.store.messages == nil {
		return TaskBrief{}, errors.New("task brief store unavailable")
	}
	store := s.store.messages.store
	return store.readBrief(ctx, store.db, task, thread)
}

// SaveTaskBrief shares the short SQL critical section used for operator
// message allocation. An accepted message keeps its original text. Clearing
// a brief advances the revision to invalidate outstanding editors.
func (s *Service) SaveTaskBrief(ctx context.Context, task, thread, text string, base int64) (TaskBrief, error) {
	if s == nil || s.store == nil || s.store.messages == nil {
		return TaskBrief{}, errors.New("task brief store unavailable")
	}
	if err := validateServiceMigrationKey("task", task); err != nil {
		return TaskBrief{}, err
	}
	if err := validateServiceOperatorMessageText("thread", thread, serviceOperatorMessageMaxTextBytes, true); err != nil {
		return TaskBrief{}, err
	}
	if err := ValidateTaskBrief(text); err != nil {
		return TaskBrief{}, err
	}
	text = strings.TrimSpace(text)
	store := s.store.messages.store
	tx, err := store.db.BeginTx(ctx, nil)
	if err != nil {
		return TaskBrief{}, err
	}
	defer tx.Rollback()
	if err := store.lockMessages(ctx, tx); err != nil {
		return TaskBrief{}, err
	}
	current, err := store.readBrief(ctx, tx, task, thread)
	if err != nil {
		return TaskBrief{}, err
	}
	if base != current.Revision {
		return TaskBrief{}, ErrBriefChanged
	}
	if current.Text == text {
		return current, nil
	}
	next := TaskBrief{Revision: current.Revision + 1, Text: text}
	if current.Revision == 0 {
		q := store.query("INSERT INTO coder_task_briefs (scope,task_id,thread_key,thread_id,revision,brief_text) VALUES (?,?,?,?,?,?)")
		_, err = tx.ExecContext(ctx, q, store.scope, task, briefKey(thread), thread, next.Revision, text)
	} else {
		q := store.query("UPDATE coder_task_briefs SET revision=?,brief_text=? WHERE " + store.briefWhere())
		args := append([]any{next.Revision, text}, store.eqArgs(store.scope, task, briefKey(thread))...)
		_, err = tx.ExecContext(ctx, q, args...)
	}
	if err != nil {
		return TaskBrief{}, fmt.Errorf("save task brief: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return TaskBrief{}, err
	}
	return next, nil
}
