package team

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

type Access struct {
	Owner    string `json:"owner"`
	Name     string `json:"name"`
	Sharing  string `json:"sharing"`
	Revision int64  `json:"revision"`
	Mine     bool   `json:"mine"`
	Write    bool   `json:"write"`
	Approve  bool   `json:"approve"`
	Manage   bool   `json:"manage"`
}

func (a *Access) project(user Account) bool {
	a.Mine = user.ID == a.Owner
	a.Write = user.Role != Viewer && (a.Mine || a.Sharing == Edit)
	a.Approve = a.Write && (a.Mine || user.Role == Admin)
	a.Manage = a.Mine && user.Role != Viewer
	return a.Mine || a.Sharing == Read || a.Sharing == Edit
}

type personalSpace struct{}

// IsPersonal identifies a member's private area on a shared server. Host
// privileges, account checks and sandbox policy are independent of this flag.
func IsPersonal(ctx context.Context) bool { return ctx.Value(personalSpace{}) == true }

// Apply the same owner/space boundary to list, individual, stream and
// author lookups. A personal task can never be shared with another account.
const inSpace = ` AND (EXISTS(SELECT 1 FROM personal_tasks p WHERE p.id=t.id))=?
    AND (t.owner=? OR (?=0 AND t.sharing IN ('read','edit')))`

const selectAccess = `SELECT t.owner,u.name,t.sharing,t.revision FROM tasks t JOIN accounts u ON t.owner=u.id`

func permission(ctx context.Context, q queryer, me Account, task string) (Access, error) {
	var a Access
	err := q.QueryRowContext(ctx, selectAccess+" WHERE t.id=?"+inSpace, task, IsPersonal(ctx), me.ID, IsPersonal(ctx)).Scan(&a.Owner, &a.Name, &a.Sharing, &a.Revision)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !a.project(me) {
		return Access{}, errAbsent
	}
	return a, err
}

func (s *Store) TaskAccess(ctx context.Context, task string) (Access, error) {
	me, ok := Actor(ctx)
	if !ok {
		return Access{}, errDenied
	}
	return permission(ctx, s.db, me, task)
}

func (s *Store) Visible(ctx context.Context, me Account) (map[string]Access, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT t.id,t.owner,u.name,t.sharing,t.revision FROM tasks t
        JOIN accounts u ON t.owner=u.id WHERE 1=1`+inSpace, IsPersonal(ctx), me.ID, IsPersonal(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]Access{}
	for rows.Next() {
		var id string
		var a Access
		if err := rows.Scan(&id, &a.Owner, &a.Name, &a.Sharing, &a.Revision); err != nil {
			return nil, err
		}
		if a.project(me) {
			out[id] = a
		}
	}
	return out, rows.Err()
}

type sharing struct {
	Task     string `json:"task_id"`
	Revision int64  `json:"revision"`
	Sharing  string `json:"sharing"`
}

func (s *Store) share(ctx context.Context, me Account, change sharing) (Access, error) {
	var out Access
	err := s.mutate(ctx, func(tx *sql.Tx) error {
		me, err := active(ctx, tx, me.ID, me.Revision)
		if err != nil {
			return err
		}
		a, err := permission(ctx, tx, me, change.Task)
		if err != nil {
			return err
		}
		if IsPersonal(ctx) || !a.Manage {
			return errDenied
		}
		if a.Revision != change.Revision {
			return errConflict
		}
		if change.Sharing != Private && change.Sharing != Read && change.Sharing != Edit {
			return errInvalid
		}
		if _, err = tx.Exec("UPDATE tasks SET sharing=?,revision=revision+1 WHERE id=?", change.Sharing, change.Task); err != nil {
			return err
		}
		out, err = permission(ctx, tx, me, change.Task)
		if err != nil {
			return err
		}
		return s.record(tx, me.ID, "task.share."+change.Sharing, change.Task, "ok")
	})
	return out, err
}

func (s *Store) RecordUpload(ctx context.Context, me Account, id string) error {
	return s.mutate(ctx, func(tx *sql.Tx) error {
		actor, err := active(ctx, tx, me.ID, me.Revision)
		if err != nil {
			return err
		}
		if actor.Role == Viewer {
			return errDenied
		}
		if _, err = tx.Exec("DELETE FROM uploads WHERE created<=?", s.now().Add(-24*time.Hour).Unix()); err != nil {
			return err
		}
		_, err = tx.Exec("INSERT INTO uploads(id,owner,created) VALUES(?,?,?)", id, actor.ID, s.now().Unix())
		if err == nil && IsPersonal(ctx) {
			_, err = tx.Exec("INSERT INTO personal_uploads(id) VALUES(?)", id)
		}
		return err
	})
}

// Reserve before creating any checkout or scheduling any work. An interrupted
// admission can leave an unused private ID, never an unowned visible task.
func (s *Store) Reserve(ctx context.Context, me Account, task string, uploadIDs []string) error {
	return s.mutate(ctx, func(tx *sql.Tx) error {
		actor, err := active(ctx, tx, me.ID, me.Revision)
		if err != nil {
			return err
		}
		if actor.Role == Viewer {
			return errDenied
		}
		for _, id := range uploadIDs {
			res, err := tx.Exec(`DELETE FROM uploads WHERE id=? AND owner=? AND created>?
                AND (EXISTS(SELECT 1 FROM personal_uploads p WHERE p.id=uploads.id))=?`, id, me.ID, s.now().Add(-24*time.Hour).Unix(), IsPersonal(ctx))
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n != 1 {
				return errDenied
			}
		}
		if _, err = tx.Exec("INSERT INTO tasks(id,owner) VALUES(?,?)", task, me.ID); err != nil {
			return err
		}
		if IsPersonal(ctx) {
			if _, err = tx.Exec("INSERT INTO personal_tasks(id) VALUES(?)", task); err != nil {
				return err
			}
			return s.record(tx, me.ID, "task.reserve", task, "personal")
		}
		return s.record(tx, me.ID, "task.reserve", task, "private")
	})
}

func (s *Store) Audit(ctx context.Context, actor, action, target, result string) error {
	return s.mutate(ctx, func(tx *sql.Tx) error { return s.record(tx, actor, action, target, result) })
}

type identity struct{}

func Actor(ctx context.Context) (Account, bool) {
	a, ok := ctx.Value(identity{}).(Account)
	return a, ok
}

// Capabilities are selected by the HTTP adapter, never by request fields.
type Capability uint8

const (
	Deny Capability = iota
	List
	Create
	View
	Work
	Decide
	Own
	Inspect
	EditOwnMessage
)

type Route struct {
	Capability Capability
	Task       string
	Action     string
	Message    string
}

func (s *Store) authorize(ctx context.Context, me Account, route Route) error {
	switch route.Capability {
	case List:
		return nil
	case Create:
		if me.Role != Viewer {
			return nil
		}
		return errDenied
	case View, Work, Decide, Own, Inspect, EditOwnMessage:
		if route.Task == "" {
			return errDenied
		}
		a, err := permission(ctx, s.db, me, route.Task)
		if err != nil {
			return err
		}
		if route.Capability == EditOwnMessage && a.Write {
			var own bool
			err := s.db.QueryRowContext(ctx, "SELECT account=? FROM speakers WHERE task=? AND message=?", me.ID, route.Task, route.Message).Scan(&own)
			if err == nil && own {
				return nil
			}
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			return errDenied
		}
		if route.Capability == View || route.Capability == Work && a.Write || route.Capability == Decide && a.Approve ||
			route.Capability == Own && a.Manage || route.Capability == Inspect && a.Mine {
			return nil
		}
	}
	return errDenied
}

// Bind the authenticated sender before publishing the input. A retry can
// reuse its original receipt, but can never relabel another person's message.
func (s *Store) BindSender(ctx context.Context, task, message string) error {
	me, ok := Actor(ctx)
	if !ok || message == "" {
		return errDenied
	}
	return s.mutate(ctx, func(tx *sql.Tx) error {
		current, err := active(ctx, tx, me.ID, me.Revision)
		if err != nil {
			return err
		}
		a, err := permission(ctx, tx, current, task)
		if err != nil {
			return err
		}
		if !a.Write {
			return errDenied
		}
		res, err := tx.Exec("INSERT INTO speakers(task,message,account) VALUES(?,?,?) ON CONFLICT(task,message) DO NOTHING", task, message, current.ID)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n == 1 {
			return err
		}
		var existing string
		if err := tx.QueryRow("SELECT account FROM speakers WHERE task=? AND message=?", task, message).Scan(&existing); err != nil {
			return err
		}
		if existing != current.ID {
			return errDenied
		}
		return nil
	})
}

type Author struct {
	Name  string `json:"name"`
	Login string `json:"login"`
	Mine  bool   `json:"mine"`
}

// Authors omits credentials, federation subjects and unrelated members.
func (s *Store) Authors(ctx context.Context, task string) (map[string]Author, error) {
	me, ok := Actor(ctx)
	if !ok {
		return nil, errDenied
	}
	rows, err := s.db.QueryContext(ctx, `SELECT s.message,u.name,u.login,s.account=? FROM speakers s
      JOIN accounts u ON u.id=s.account JOIN tasks t ON t.id=s.task
      WHERE s.task=?`+inSpace, me.ID, task, IsPersonal(ctx), me.ID, IsPersonal(ctx))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	m := map[string]Author{}
	for rows.Next() {
		var msg string
		var a Author
		if err := rows.Scan(&msg, &a.Name, &a.Login, &a.Mine); err != nil {
			return nil, err
		}
		m[msg] = a
	}
	return m, rows.Err()
}
