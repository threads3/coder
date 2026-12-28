package team

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"errors"
	"strings"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
)

// Passwords are only used for deliberately invited local accounts.
// Limit concurrent memory-hard derivations regardless of the client address.
var errPassword = errors.New("password_length")
var slots = make(chan struct{}, 3)
var errSlow = errors.New("try_later")

func validPassword(password string) bool {
	return utf8.RuneCountInString(password) >= 12 && len(password) <= 512 && strings.TrimSpace(password) != ""
}

func derive(password string, salt []byte) ([]byte, error) {
	select {
	case slots <- struct{}{}:
		defer func() { <-slots }()
	default:
		return nil, errSlow
	}
	return argon2.IDKey([]byte(password), salt, 2, 19*1024, 1, 32), nil
}

func newPassword(password string) ([]byte, []byte, error) {
	if !validPassword(password) {
		return nil, nil, errPassword
	}
	salt := make([]byte, 16)
	rand.Read(salt)
	key, err := derive(password, salt)
	return salt, key, err
}

func (s *Store) authenticate(ctx context.Context, login, password string) (Account, error) {
	if s.onlySSO {
		return Account{}, errDenied
	}
	if !username.MatchString(login) || len(password) > 512 {
		return Account{}, errLogin
	}
	var id string
	var rev int64
	var salt, want []byte
	err := s.db.QueryRowContext(ctx, "SELECT id,revision,salt,password FROM accounts WHERE login=? AND status='active' AND issuer=''", login).Scan(&id, &rev, &salt, &want)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return Account{}, err
	}
	if len(salt) != 16 {
		salt = make([]byte, 16)
	}
	got, err := derive(password, salt)
	if err != nil {
		return Account{}, err
	}
	if subtle.ConstantTimeCompare(want, got) != 1 || id == "" {
		return Account{}, errLogin
	}
	return active(ctx, s.db, id, rev)
}

func (s *Store) activate(ctx context.Context, code, name, password string) (a Account, err error) {
	if s.onlySSO {
		return a, errDenied
	}
	if len(code) != 43 {
		return a, errExpired
	}
	if name != "" && !label(name) {
		return a, errInvalid
	}
	salt, key, err := newPassword(password)
	if err != nil {
		return a, err
	}
	err = s.mutate(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRow(`UPDATE accounts SET name=CASE WHEN ?='' THEN name ELSE ? END, salt=?,password=?,invitation=NULL,
            expires=0,status='active',revision=revision+1 WHERE invitation=? AND expires>? AND issuer='' AND status IN ('invited','recovering') RETURNING `+columns,
			name, name, salt, key, digest(code), s.now().Unix())
		user, err := scanAccount(row)
		if errors.Is(err, sql.ErrNoRows) {
			return errExpired
		}
		if err != nil {
			return err
		}
		a = user
		return s.record(tx, a.ID, "account.activate", a.Login, "ok")
	})
	if err == nil {
		s.clearInvitation(a.Login)
	}
	return a, err
}

func (s *Store) password(ctx context.Context, me Account, current, password string) error {
	user, err := s.authenticate(ctx, me.Login, current)
	if err != nil {
		return err
	}
	if user.ID != me.ID || user.Revision != me.Revision {
		return errDenied
	}
	salt, key, err := newPassword(password)
	if err != nil {
		return err
	}
	return s.mutate(ctx, func(tx *sql.Tx) error {
		if _, err := active(ctx, tx, me.ID, me.Revision); err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE accounts SET salt=?,password=?,revision=revision+1 WHERE id=?", salt, key, me.ID); err != nil {
			return err
		}
		return s.record(tx, me.ID, "account.password", me.Login, "ok")
	})
}

func (s *Store) members(ctx context.Context) ([]Account, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+columns+" FROM accounts ORDER BY status='pending' DESC, status='disabled', login")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	list := []Account{}
	for rows.Next() {
		user, err := scanAccount(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, user)
	}
	return list, rows.Err()
}

func (s *Store) invite(ctx context.Context, me Account, login, name, role string) (string, error) {
	if s.onlySSO {
		return "", errDenied
	}
	if name == "" {
		name = login
	}
	if !username.MatchString(login) || !ValidRole(role) || !label(name) {
		return "", errInvalid
	}
	code := opaque(32)
	err := s.mutate(ctx, func(tx *sql.Tx) error {
		if err := admin(ctx, tx, me); err != nil {
			return err
		}
		res, err := tx.Exec(`INSERT INTO accounts(id,login,name,role,status,invitation,expires)
          VALUES(?,?,?,?,'invited',?,?) ON CONFLICT(login) DO NOTHING`, opaque(16), login, name, role, digest(code), s.now().Add(inviteLife).Unix())
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return errConflict
		}
		return s.record(tx, me.ID, "invite."+role, login, "ok")
	})
	if err != nil {
		return "", err
	}
	return code, nil
}

// A successful identity provider login proves an issuer/subject pair. It
// cannot claim an existing local account or grant membership. Display names
// and email addresses have no part in identity or authorization decisions.
func (s *Store) federate(ctx context.Context, issuer, sub, name string) (a Account, err error) {
	if issuer == "" || issuer != s.issuer || sub == "" || len(sub) > 255 || strings.TrimSpace(sub) != sub {
		return a, errDenied
	}
	if !label(name) {
		name = "SSO"
	}
	err = s.mutate(ctx, func(tx *sql.Tx) error {
		user, err := scanAccount(tx.QueryRow("SELECT "+columns+" FROM accounts WHERE issuer=? AND subject=?", issuer, sub))
		if err == nil {
			a = user
			if user.Status != "active" && user.Status != "pending" {
				return errDenied
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var n int
		if err = tx.QueryRow("SELECT count(*) FROM accounts WHERE status='pending'").Scan(&n); err != nil {
			return err
		}
		if n >= 100 {
			return errLimit
		}
		id := opaque(16)
		login := "sso-" + strings.ToLower(opaque(10))
		a, err = scanAccount(tx.QueryRow(`INSERT INTO accounts(id,login,name,role,status,issuer,subject)
          VALUES(?,?,?,'viewer','pending',?,?) RETURNING `+columns, id, login, name, issuer, sub))
		if err != nil {
			return err
		}
		return s.record(tx, id, "sso.request", login, "ok")
	})
	return a, err
}

type change struct {
	ID       string `json:"id"`
	Revision int64  `json:"revision"`
	Action   string `json:"action"`
	Role     string `json:"role,omitempty"`
}

func (s *Store) hasAdmin(ctx context.Context, q queryer) error {
	var n int
	err := q.QueryRowContext(ctx, `SELECT count(*) FROM accounts WHERE role='admin' AND status='active' AND
        ((issuer='' AND NOT ?) OR (issuer<>'' AND issuer=?))`, s.onlySSO, s.issuer).Scan(&n)
	if err != nil {
		return err
	}
	if n == 0 {
		return errLast
	}
	return nil
}

// Compare the reviewed revision inside the same transaction as the last
// administrator constraint, access change and audit entry.
func (s *Store) change(ctx context.Context, me Account, c change) (string, error) {
	var code string
	err := s.mutate(ctx, func(tx *sql.Tx) error {
		if err := admin(ctx, tx, me); err != nil {
			return err
		}
		a, err := scanAccount(tx.QueryRow("SELECT "+columns+" FROM accounts WHERE id=? AND revision=?", c.ID, c.Revision))
		if errors.Is(err, sql.ErrNoRows) {
			return errConflict
		}
		if err != nil {
			return err
		}
		action := "member." + c.Action
		switch c.Action {
		case "renew":
			if a.Status != "invited" || s.onlySSO {
				return errInvalid
			}
			code = opaque(32)
			_, err = tx.Exec("UPDATE accounts SET revision=revision+1,invitation=?,expires=? WHERE id=?", digest(code), s.now().Add(inviteLife).Unix(), c.ID)
		case "cancel":
			if a.Status != "invited" {
				return errInvalid
			}
			_, err = tx.Exec("DELETE FROM accounts WHERE id=?", c.ID)
		case "approve", "role", "enable":
			if !ValidRole(c.Role) || c.Action == "approve" && a.Status != "pending" || c.Action == "role" && a.Status != "active" || c.Action == "enable" && a.Status != "disabled" ||
				a.Issuer != "" && a.Issuer != s.issuer || a.Issuer == "" && s.onlySSO {
				return errInvalid
			}
			action += "." + c.Role
			_, err = tx.Exec("UPDATE accounts SET revision=revision+1,status='active',role=? WHERE id=?", c.Role, c.ID)
		case "disable":
			if a.Status != "active" && a.Status != "pending" {
				return errInvalid
			}
			_, err = tx.Exec("UPDATE accounts SET revision=revision+1,status='disabled' WHERE id=?", c.ID)
		case "revoke":
			if a.Status != "active" {
				return errInvalid
			}
			_, err = tx.Exec("UPDATE accounts SET revision=revision+1 WHERE id=?", c.ID)
		default:
			return errInvalid
		}
		if err != nil {
			return err
		}
		if err = s.hasAdmin(ctx, tx); err != nil {
			return err
		}
		return s.record(tx, me.ID, action, a.Login, "ok")
	})
	if err != nil {
		return "", err
	}
	return code, nil
}
