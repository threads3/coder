package team

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// The directory owns sign-in, not execution. A person has no role until a
// particular team grants one. Never use an email or display name as a join key.
const directorySchema = `
CREATE TABLE IF NOT EXISTS people (id TEXT PRIMARY KEY, name TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS methods (
    person TEXT NOT NULL REFERENCES people(id), provider TEXT NOT NULL, issuer TEXT NOT NULL,
    subject TEXT NOT NULL, label TEXT NOT NULL, salt BLOB, password BLOB,
    PRIMARY KEY(provider,issuer,subject), UNIQUE(person,provider));
CREATE TABLE IF NOT EXISTS named_devices (
    person TEXT NOT NULL REFERENCES people(id), device TEXT NOT NULL,
    name TEXT NOT NULL, PRIMARY KEY(person,device));
CREATE TABLE IF NOT EXISTS local_owner (
    singleton INTEGER PRIMARY KEY CHECK(singleton=1), person TEXT NOT NULL REFERENCES people(id));
CREATE TABLE IF NOT EXISTS audit (
    seq INTEGER PRIMARY KEY AUTOINCREMENT, at INTEGER NOT NULL, actor TEXT NOT NULL,
    action TEXT NOT NULL, resource TEXT NOT NULL, result TEXT NOT NULL);
`

const accountPrefix = "/coder/account/"

type directoryConfig struct {
	Origin        string               `json:"origin"`
	Password      *bool                `json:"password,omitempty"`
	AccountServer *accountServerConfig `json:"account_server,omitempty"`
	AllowDevices  bool                 `json:"allow_devices,omitempty"`
	Google        *oauthClient         `json:"google,omitempty"`
	GitHub        *oauthClient         `json:"github,omitempty"`
	Email         *mailConfig          `json:"email,omitempty"`
	PublicSite    *publicSite          `json:"public_site,omitempty"`
}

type person struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// A verified identity never includes a provider access or refresh token.
type credential struct {
	kind, issuer, subject, label string
	salt, password               []byte
}

type signInMethod struct {
	Provider string `json:"provider"`
	Label    string `json:"label"`
}

type accountSession struct {
	person
	key, tag, browser, method string
	revoked                   map[string]bool
	device                    signedInDevice
	remote                    *deviceLink
	application               bool
	until, verified           time.Time
	life                      context.Context
	cancel                    context.CancelFunc
}

type Directory struct {
	store      *Store
	origin     *url.URL
	local      bool
	providers  []string
	publicSite *publicSite
	oauth      map[string]*provider
	send       func(context.Context, string, string) error
	mu         sync.Mutex
	closed     bool
	sessions   map[string]*accountSession
	attempts   map[string]attempt
	challenges map[string]*challenge
	teams      map[string]*Server
	grants     map[string]*deviceGrant
	server     *provider
	workers    sync.WaitGroup
}

func readDirectoryConfig(file, origin string) (directoryConfig, error) {
	var cfg directoryConfig
	if file == "" {
		return cfg, nil
	}
	if err := managed(file, false); err != nil {
		return cfg, err
	}
	b, err := os.ReadFile(file)
	if err != nil || len(b) > 16384 {
		return cfg, errors.New("cannot read identity configuration")
	}
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if dec.Decode(&cfg) != nil || dec.Decode(new(any)) != io.EOF || cfg.Origin != origin {
		return cfg, errors.New("invalid identity configuration or origin does not match the service")
	}
	return cfg, nil
}

// OpenDirectory uses a separate private database even on a personal server.
// No team password, provider secret or operator token is imported.
func OpenDirectory(state, origin, file string, primary *Server) (*Directory, error) {
	if err := (Config{Name: "Coder", Origin: origin}).Validate(); err != nil {
		return nil, err
	}
	cfg, err := readDirectoryConfig(file, origin)
	if err != nil {
		return nil, err
	}
	u, _ := url.Parse(origin)
	d := &Directory{origin: u, local: primary == nil, sessions: map[string]*accountSession{}, attempts: map[string]attempt{},
		challenges: map[string]*challenge{}, teams: map[string]*Server{}, oauth: map[string]*provider{}}
	if primary != nil && primary.Config.Origin != origin {
		return nil, errors.New("invalid identity service origin")
	}
	if cfg.PublicSite != nil {
		if d.local || u.Scheme != "https" || !cfg.PublicSite.valid() {
			return nil, errors.New("public_site requires an HTTPS team service and complete public information")
		}
		d.publicSite = cfg.PublicSite
	}
	if cfg.AllowDevices {
		if d.local || u.Scheme != "https" {
			return nil, errors.New("device sign-in requires an HTTPS team host")
		}
		d.grants = make(map[string]*deviceGrant)
	}
	if cfg.AccountServer != nil {
		if !d.local {
			return nil, errors.New("account_server is only supported on a local installation")
		}
		d.server, err = accountServer(*cfg.AccountServer)
		if err != nil {
			return nil, err
		}
		d.providers = append(d.providers, "coder")
	}
	if primary != nil && primary.singleSignOn != nil {
		sso := *primary.singleSignOn
		sso.oauth.RedirectURL = origin + accountPrefix + "callback/sso"
		d.oauth["sso"] = &sso
	}
	if primary != nil && primary.onlySSO {
		if cfg.Google != nil || cfg.GitHub != nil || cfg.Email != nil || cfg.Password != nil && *cfg.Password {
			return nil, errors.New("additional login methods cannot be enabled when SSO is required")
		}
	} else {
		for name, c := range map[string]*oauthClient{"google": cfg.Google, "github": cfg.GitHub} {
			if c == nil {
				continue
			}
			p, err := accountProvider(origin, name, *c, http.DefaultTransport)
			if err != nil {
				return nil, err
			}
			d.oauth[name] = p
		}
		if cfg.Email != nil {
			if !cfg.Email.valid() {
				return nil, errors.New("invalid SMTP configuration")
			}
			d.send = cfg.Email.deliver
		}
		if cfg.Password != nil && *cfg.Password || cfg.Password == nil && d.local {
			d.providers = append(d.providers, "password")
		}
	}
	for _, name := range []string{"google", "github", "sso"} {
		if d.oauth[name] != nil {
			d.providers = append(d.providers, name)
		}
	}
	if d.send != nil {
		d.providers = append(d.providers, "email")
	}
	if len(d.providers) == 0 {
		return nil, errors.New("enable at least one sign-in method for Coder accounts")
	}
	home := filepath.Join(state, "identity")
	if err := os.Mkdir(home, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	if err := managed(home, true); err != nil {
		return nil, err
	}
	const db = "accounts.db"
	f, err := os.OpenFile(filepath.Join(home, db), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err == nil {
		err = f.Close()
	}
	if err != nil && !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	d.store, err = privateDB(home, db)
	if err != nil {
		return nil, err
	}
	if _, err = d.store.db.Exec(directorySchema); err != nil {
		d.store.Close()
		return nil, errors.New("cannot open Coder account directory")
	}
	if primary != nil {
		d.Attach(primary)
	}
	return d, nil
}

// Attach runs before the space starts accepting requests.
func (d *Directory) Attach(h *Server) {
	d.mu.Lock()
	defer d.mu.Unlock()
	h.directory = d
	d.teams[h.Config.Space] = h
}

func (d *Directory) Close() error {
	d.mu.Lock()
	d.closed = true
	for _, s := range d.sessions {
		d.end(s)
	}
	for id := range d.challenges {
		d.drop(id)
	}
	clear(d.grants)
	d.mu.Unlock()
	d.workers.Wait()
	return d.store.Close()
}

func (d *Directory) enabled(provider string) bool {
	return slices.Contains(d.providers, provider)
}

// Creating an account and adding another login to an existing one use the
// same unique constraints. Association never merges two existing accounts.
func (d *Directory) resolve(ctx context.Context, c credential, link *accountSession, register bool) (person, error) {
	var user person
	if !d.enabled(c.kind) || c.subject == "" || len(c.subject) > 320 || !label(c.label) && c.kind != "email" {
		return user, errInvalid
	}
	err := d.store.mutate(ctx, func(tx *sql.Tx) error {
		row := tx.QueryRow(`SELECT p.id,p.name FROM methods m JOIN people p ON p.id=m.person
			WHERE provider=? AND issuer=? AND subject=?`, c.kind, c.issuer, c.subject)
		err := row.Scan(&user.ID, &user.Name)
		if err == nil {
			if link != nil || register {
				return errConflict
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if link != nil {
			user = link.person
		} else {
			user = person{opaque(16), c.label}
			// A profile name may become a team's display name later. Do
			// not publish an email address as a side effect of team creation.
			if c.kind == "email" || strings.Contains(user.Name, "@") && c.kind != "github" || !label(user.Name) {
				user.Name = "Coder"
			}
			if _, err := tx.Exec("INSERT INTO people(id,name) VALUES(?,?)", user.ID, user.Name); err != nil {
				return err
			}
		}
		res, err := tx.Exec(`INSERT INTO methods(person,provider,issuer,subject,label,salt,password)
			VALUES(?,?,?,?,?,?,?) ON CONFLICT DO NOTHING`, user.ID, c.kind, c.issuer, c.subject, c.label, c.salt, c.password)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return errConflict
		}
		action := "account.create"
		if link != nil {
			action = "method.link"
		}
		return d.store.record(tx, user.ID, action, c.kind, "ok")
	})
	return user, err
}

func (d *Directory) passwordLogin(ctx context.Context, login, password string) (person, []byte, error) {
	var user person
	var salt, want []byte
	err := d.store.db.QueryRowContext(ctx, `SELECT p.id,p.name,m.salt,m.password FROM methods m
		JOIN people p ON p.id=m.person WHERE m.provider='password' AND m.issuer='' AND m.subject=?`, login).Scan(&user.ID, &user.Name, &salt, &want)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return person{}, nil, err
	}
	if len(salt) != 16 {
		salt = make([]byte, 16)
	}
	got, err := derive(password, salt)
	if err != nil {
		return person{}, nil, err
	}
	if subtle.ConstantTimeCompare(got, want) != 1 || user.ID == "" {
		return person{}, nil, errLogin
	}
	return user, salt, nil
}

func (d *Directory) methods(ctx context.Context, id string) ([]signInMethod, error) {
	rows, err := d.store.db.QueryContext(ctx, "SELECT provider,label FROM methods WHERE person=? ORDER BY provider", id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []signInMethod
	for rows.Next() {
		var m signInMethod
		if err := rows.Scan(&m.Provider, &m.Label); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (d *Directory) unlink(ctx context.Context, s *accountSession, kind string) error {
	// Always keep the working login that was used to confirm this session.
	if kind == s.method || kind == "sso" {
		return errDenied
	}
	return d.store.mutate(ctx, func(tx *sql.Tx) error {
		res, err := tx.Exec("DELETE FROM methods WHERE person=? AND provider=?", s.ID, kind)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return errAbsent
		}
		return d.store.record(tx, s.ID, "method.unlink", kind, "ok")
	})
}

func (d *Directory) localOwner(ctx context.Context, id string) (bool, error) {
	var bound bool
	err := d.store.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM local_owner WHERE person=?)", id).Scan(&bound)
	return bound, err
}

// BindLocal is called only behind the host operator boundary. It remembers
// the association without issuing any operator or browser grant.
func (d *Directory) BindLocal(r *http.Request, remove bool) error {
	if !d.local {
		return errDenied
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	s := d.check(r)
	if s == nil || !d.fresh(s) {
		return errDenied
	}
	return d.store.mutate(r.Context(), func(tx *sql.Tx) error {
		action, q := "device.link", "INSERT INTO local_owner VALUES (1,?) ON CONFLICT DO NOTHING"
		if remove {
			action, q = "device.unlink", "DELETE FROM local_owner WHERE person=?"
		}
		res, err := tx.Exec(q, s.ID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return errConflict
		}
		return d.store.record(tx, s.ID, action, "host", "ok")
	})
}
