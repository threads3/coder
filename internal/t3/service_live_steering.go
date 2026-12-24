package t3

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/threads3/threads3/agent"
	"github.com/threads3/threads3/schema"
)

// activeSteering belongs to the workspace's main agent only. A local writer
// can read the shared input queue while it owns the thread. Never pass the
// operator's display text (without the product prompt) to the model.
func (s *Service) activeSteering(task string) agent.Middleware {
	return agent.PollSteering("coder-active-steering", func(ctx context.Context, thread string) ([]schema.Message, error) {
		queue := s.store.messages
		rows, err := queue.pendingSteering(ctx, task)
		if err != nil || len(rows) == 0 || rows[0].Thread != thread {
			return nil, err
		}
		// Keep the direct admission controller in charge of non-local,
		// migrated, or retired assignments. A retained factory may still
		// be draining an older invocation on this placement.
		if err := s.validateSteeringRoute(ctx, task); err != nil {
			return nil, nil
		}
		var out []schema.Message
		remaining := serviceOperatorMessageMaxPromptBytes
		for _, row := range rows {
			if row.Thread != thread || len(row.Prompt) > remaining {
				break
			}
			frozen, err := queue.freezeSteering(ctx, row)
			if err != nil {
				return nil, err
			}
			if !frozen {
				// An edit, recall or direct admission won the race. Do
				// not pass this predecessor with newer guidance.
				break
			}
			remaining -= len(row.Prompt)
			out = append(out, schema.Message{
				ID: "operator-message/" + row.ID, Role: schema.RoleUser, CreatedAt: row.CreatedAt,
				Content: []schema.Block{{Type: schema.BlockText, Text: row.Prompt}},
			})
		}
		return out, nil
	})
}

// Read only the front of the steering lane. A next-turn input can legitimately
// be older. A different thread in the same workspace must retain its order.
func (s *ServiceOperatorMessageStore) pendingSteering(ctx context.Context, task string) ([]ServiceOperatorMessage, error) {
	q := serviceOperatorMessageSelect + ` WHERE ` + s.store.eq("scope") + ` AND ` + s.store.eq("task_id") +
		` AND message_kind=? AND message_state IN (?,?) ORDER BY message_seq LIMIT 8`
	args := append(s.store.eqArgs(s.store.scope, task), ServiceOperatorMessageKindSteer, ServiceOperatorMessageQueued, ServiceOperatorMessageAdmitting)
	rows, err := s.store.db.QueryContext(ctx, s.store.query(q), args...)
	if err != nil {
		return nil, fmt.Errorf("read pending steering: %w", err)
	}
	defer rows.Close()
	var out []ServiceOperatorMessage
	for rows.Next() {
		row, err := scanServiceOperatorMessage(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// The thread write handle is the live model step's exclusive lease. Mark
// the SQL row admitting with no separate controller lease. It remains
// immediately visible to crash recovery. Only the existing controller can
// acknowledge it, after seeing durable evidence. A leased direct write or
// an uncertain fallback must finish on its own path.
func (s *ServiceOperatorMessageStore) freezeSteering(ctx context.Context, row ServiceOperatorMessage) (bool, error) {
	if row.Kind != ServiceOperatorMessageKindSteer {
		return false, nil
	}
	predicate := s.store.eq("scope") + ` AND ` + s.store.eq("message_id") + ` AND message_kind=? AND claim_owner='' AND claim_until_ms=0`
	keys := append(s.store.eqArgs(s.store.scope, row.ID), ServiceOperatorMessageKindSteer)
	if row.State == ServiceOperatorMessageAdmitting {
		// A failed model request or uncommitted append must be allowed
		// to see exactly the same bytes. No attempt may edit them now.
		var one int
		err := s.store.db.QueryRowContext(ctx, s.store.query(`SELECT 1 FROM coder_service_operator_messages WHERE `+predicate+` AND message_state=?`),
			append(keys, ServiceOperatorMessageAdmitting)...).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		return err == nil, err
	}
	if row.State != ServiceOperatorMessageQueued || row.AttemptCount != 0 {
		return false, nil
	}
	q := `UPDATE coder_service_operator_messages SET message_state=?,attempt_count=1,updated_ms=` + s.store.nowSQL() +
		` WHERE ` + predicate + ` AND message_state=? AND attempt_count=0 AND ` + s.store.eq("prompt") + ` AND ` + s.store.eq("operator_prompt")
	args := concatServiceMessageArgs([]any{ServiceOperatorMessageAdmitting}, keys, []any{ServiceOperatorMessageQueued},
		s.store.eqArgs(row.Prompt, row.OperatorPrompt))
	result, err := s.store.db.ExecContext(ctx, s.store.query(q), args...)
	if err != nil {
		return false, fmt.Errorf("freeze active steering: %w", err)
	}
	changed, err := result.RowsAffected()
	return changed == 1, err
}
