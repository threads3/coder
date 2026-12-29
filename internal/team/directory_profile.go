package team

import (
	"context"
	"database/sql"
	"net/http"
	"strings"
)

// A label is scoped to one account, even on shared computers. Browser
// bindings never leave the service in a list of signed-in devices.
type directoryDevice struct {
	signedInDevice
	Name        string `json:"name,omitempty"`
	Method      string `json:"method"`
	Application bool   `json:"application,omitempty"`
}

func (d *Directory) deviceNames(ctx context.Context, personID string) (map[string]string, error) {
	rows, err := d.store.db.QueryContext(ctx, "SELECT device,name FROM named_devices WHERE person=?", personID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names := map[string]string{}
	for rows.Next() {
		var id, name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		names[id] = name
	}
	return names, rows.Err()
}

func (d *Directory) rename(ctx context.Context, s *accountSession, path, name string) error {
	if !label(name) {
		return errInvalid
	}
	err := d.store.mutate(ctx, func(tx *sql.Tx) error {
		var err error
		if path == "name" {
			_, err = tx.Exec("UPDATE people SET name=? WHERE id=?", name, s.ID)
		} else {
			_, err = tx.Exec(`INSERT INTO named_devices(person,device,name) VALUES(?,?,?)
				ON CONFLICT(person,device) DO UPDATE SET name=excluded.name`, s.ID, digest(s.browser), name)
		}
		if err != nil {
			return err
		}
		return d.store.record(tx, s.ID, "account."+path, "", "ok")
	})
	if err == nil && path == "name" {
		for _, other := range d.sessions {
			if other.ID == s.ID {
				other.Name = name
			}
		}
	}
	return err
}

// The slow password check runs outside the directory lock. Fence its result
// against a password replacement or an unlink before granting any access.
func (d *Directory) passwordCurrent(ctx context.Context, id string, salt []byte) bool {
	var active bool
	return d.store.db.QueryRowContext(ctx,
		"SELECT EXISTS(SELECT 1 FROM methods WHERE person=? AND provider='password' AND salt=?)", id, salt).Scan(&active) == nil && active
}

func (d *Directory) updatePassword(w http.ResponseWriter, r *http.Request, verify bool) error {
	var in struct {
		Login    string `json:"login"`
		Current  string `json:"current"`
		Password string `json:"password"`
	}
	if !parse(w, r, &in) {
		return nil
	}
	if !d.enabled("password") {
		return errDenied
	}
	d.mu.Lock()
	s := d.lookup(r, "X-Coder-Client")
	ok := tagMatches(r, s)
	d.mu.Unlock()
	if !ok || verify && s.method != "password" {
		return errDenied
	}
	login := strings.ToLower(strings.TrimSpace(in.Login))
	if !username.MatchString(login) || len(in.Current) > 512 {
		return errInvalid
	}
	if !d.allow(r, "password/"+login, maxAttempts) {
		return errSlow
	}
	ctx := r.Context()
	var old []byte
	if s.method == "password" {
		var err error
		var user person
		user, old, err = d.passwordLogin(ctx, login, in.Current)
		if err != nil {
			return err
		}
		if user.ID != s.ID {
			return errLogin
		}
	}
	var c credential
	if !verify {
		if s.method == "password" && in.Password == in.Current {
			return errInvalid
		}
		var err error
		c = credential{kind: "password", subject: login, label: login}
		c.salt, c.password, err = newPassword(in.Password)
		if err != nil {
			return err
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.lookup(r, "X-Coder-Client") != s {
		return errDenied
	}
	if s.method == "password" {
		if !d.passwordCurrent(ctx, s.ID, old) {
			return errLogin
		}
		s.verified = d.store.now()
	}
	if verify {
		respond(w, 200, map[string]bool{"ok": true})
		return nil
	}
	if !d.fresh(s) {
		return errRecent
	}
	err := d.store.mutate(ctx, func(tx *sql.Tx) error {
		// A second, freshly verified method can recover a forgotten
		// password but cannot take another user's login name.
		res, err := tx.Exec(`INSERT INTO methods (person,provider,issuer,subject,label,salt,password) VALUES(?,'password','',?,?,?,?)
			ON CONFLICT(person,provider) DO UPDATE SET salt=excluded.salt,password=excluded.password
			WHERE subject=excluded.subject
			ON CONFLICT DO NOTHING`, s.ID, login, login, c.salt, c.password)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return errConflict
		}
		return d.store.record(tx, s.ID, "account.password", "password", "ok")
	})
	if err != nil {
		return err
	}
	for _, other := range d.sessions {
		if s.ID == other.ID && s != other {
			d.end(other)
		}
	}
	respond(w, 200, map[string]bool{"ok": true})
	return nil
}
