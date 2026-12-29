// Package team owns the identity and authorization boundary for one
// dedicated, self-hosted Coder team and its optional account directory.
package team

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	_ "modernc.org/sqlite"
)

const (
	Admin      = "admin"
	Member     = "member"
	Viewer     = "viewer"
	Private    = "private"
	Read       = "read"
	Edit       = "edit"
	inviteLife = 24 * time.Hour
	dbName     = "team.db"
)

var (
	errInvalid  = errors.New("invalid_request")
	errConflict = errors.New("account_changed")
	errDenied   = errors.New("access_denied")
	errLast     = errors.New("last_admin")
	errAbsent   = errors.New("not_found")
	errLimit    = errors.New("member_limit")
	errLogin    = errors.New("invalid_login")
	errExpired  = errors.New("invalid_invitation")
	username    = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{1,47}$`)
)

type Config struct {
	Name     string   `json:"name"`
	Origin   string   `json:"origin"`
	Projects []string `json:"projects,omitempty"`
	Space    string   `json:"space,omitempty"`
}

var spaceID = regexp.MustCompile(`^[a-f0-9]{32}$`)

// The mount is part of a space's identity. It is never selected by an
// incoming header, a task identifier or a team member's display name.
func (c Config) Mount() string {
	if c.Space == "" {
		return ""
	}
	return "/spaces/" + c.Space
}

func (c Config) consoleURL() string { return c.Origin + c.Mount() + "/coder/console/" }

// SpaceHome also identifies the model configuration boundary before a
// workspace's agent is constructed, even if its model file is absent.
func SpaceHome(home string) bool {
	return filepath.Base(filepath.Dir(home)) == "spaces" && spaceID.MatchString(filepath.Base(home))
}

// A service has one public origin, one authorization database and one
// dedicated task store. Never upgrade an existing personal directory in place.
func (c Config) Validate() error {
	u, err := url.Parse(c.Origin)
	if err != nil || u.Hostname() == "" || u.Hostname() != strings.ToLower(u.Hostname()) ||
		(u.Scheme != "http" && u.Scheme != "https") || c.Origin != u.Scheme+"://"+u.Host || strings.HasSuffix(u.Host, ":") ||
		u.Scheme == "http" && !net.ParseIP(u.Hostname()).IsLoopback() ||
		u.Scheme == "https" && u.Port() == "443" || u.Scheme == "http" && u.Port() == "80" {
		return errors.New("set a canonical HTTPS origin without a path or default port, or use numeric loopback HTTP")
	}
	if !label(c.Name) || len(c.Projects) > 64 || c.Space != "" && !spaceID.MatchString(c.Space) {
		return errors.New("invalid team name or project list")
	}
	for _, p := range c.Projects {
		addr, err := url.Parse(p)
		if err != nil || addr.Scheme != "https" || addr.Hostname() == "" || addr.User != nil ||
			addr.String() != p || addr.RawQuery != "" || addr.Fragment != "" || addr.Path == "" || strings.ContainsAny(p, "?#\\") {
			return errors.New("team projects must be credential-free HTTPS Git URLs")
		}
	}
	return nil
}

func label(s string) bool {
	return s != "" && strings.TrimSpace(s) == s && utf8.RuneCountInString(s) <= 60 &&
		strings.IndexFunc(s, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r) }) < 0
}

func ValidRole(r string) bool { return r == Admin || r == Member || r == Viewer }

func opaque(n int) string {
	b := make([]byte, n)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func digest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

type Account struct {
	ID       string `json:"id"`
	Login    string `json:"login"`
	Name     string `json:"name"`
	Role     string `json:"role"`
	Status   string `json:"status"`
	Issuer   string `json:"issuer,omitempty"`
	Subject  string `json:"subject,omitempty"`
	Revision int64  `json:"revision"`
	Expires  int64  `json:"expires,omitempty"`
	LastSeen int64  `json:"last_login,omitempty"`
}

type Store struct {
	home   string
	db     *sql.DB
	Config Config
	now    func() time.Time
	// Set once at startup. Last-admin checks count only usable identities.
	issuer  string
	onlySSO bool
}

const schema = `
CREATE TABLE workspace (singleton INTEGER PRIMARY KEY CHECK (singleton=1), version INTEGER NOT NULL, config TEXT NOT NULL);
CREATE TABLE accounts (
    id TEXT PRIMARY KEY, login TEXT NOT NULL UNIQUE, name TEXT NOT NULL,
    role TEXT NOT NULL CHECK(role IN ('admin','member','viewer')),
    status TEXT NOT NULL CHECK(status IN ('active','disabled','invited','pending','recovering')),
    issuer TEXT NOT NULL DEFAULT '', subject TEXT NOT NULL DEFAULT '',
    revision INTEGER NOT NULL DEFAULT 1, salt BLOB, password BLOB,
    invitation TEXT UNIQUE, expires INTEGER NOT NULL DEFAULT 0, last_login INTEGER NOT NULL DEFAULT 0);
CREATE UNIQUE INDEX federation ON accounts(issuer,subject) WHERE issuer<>'';
CREATE TABLE tasks (
    id TEXT PRIMARY KEY, owner TEXT NOT NULL REFERENCES accounts(id),
    sharing TEXT NOT NULL DEFAULT 'private' CHECK(sharing IN ('private','read','edit')),
    revision INTEGER NOT NULL DEFAULT 1);
CREATE TABLE speakers (
    task TEXT NOT NULL REFERENCES tasks(id), message TEXT NOT NULL,
    account TEXT NOT NULL REFERENCES accounts(id), PRIMARY KEY(task,message));
CREATE TABLE uploads (id TEXT PRIMARY KEY,owner TEXT NOT NULL REFERENCES accounts(id),created INTEGER NOT NULL);
CREATE TABLE audit (seq INTEGER PRIMARY KEY AUTOINCREMENT, at INTEGER NOT NULL,
    actor TEXT NOT NULL, action TEXT NOT NULL, resource TEXT NOT NULL, result TEXT NOT NULL);
`

func managed(path string, dir bool) error {
	st, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if st.Mode().Perm()&0077 != 0 || dir && !st.IsDir() || !dir && !st.Mode().IsRegular() {
		return fmt.Errorf("%s must be private and not a symlink", filepath.Base(path))
	}
	return nil
}

// Markers are checked even when unreadable. An incorrectly configured team
// must not fall back to the single-operator server.
func IsHome(home string) bool {
	_, err := os.Lstat(filepath.Join(home, dbName))
	return !errors.Is(err, os.ErrNotExist)
}

func connect(home string) (*Store, error) {
	return privateDB(home, dbName)
}

func privateDB(home, fileName string) (*Store, error) {
	file := filepath.Join(home, fileName)
	if err := managed(home, true); err != nil {
		return nil, err
	}
	if err := managed(file, false); err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(file), RawQuery: "mode=rw&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_txlock=immediate"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return &Store{home: home, db: db, now: time.Now}, nil
}

func Init(home string, cfg Config, login string) error {
	return initialize(home, cfg, login, nil, nil, nil)
}

// InitSpace creates a new owner with their own password. Opening a space
// later always requires a team session, including for the host operator.
func InitSpace(home string, cfg Config, login, password string) error {
	if !SpaceHome(home) || cfg.Space != filepath.Base(home) {
		return errInvalid
	}
	salt, key, err := newPassword(password)
	if err != nil {
		return err
	}
	return initialize(home, cfg, login, salt, key, nil)
}

func initialize(home string, cfg Config, login string, salt, key []byte, owner *person) error {
	if !filepath.IsAbs(home) || !username.MatchString(login) {
		return errors.New("choose a new absolute home and a 2-48 character lowercase admin login")
	}
	if err := cfg.Validate(); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(home), 0700); err != nil {
		return err
	}
	if err := os.Mkdir(home, 0700); err != nil {
		return fmt.Errorf("team initialization needs a new directory: %w", err)
	}
	if err := os.WriteFile(filepath.Join(home, dbName), nil, 0600); err != nil {
		return err
	}
	store, err := connect(home)
	if err != nil {
		return err
	}
	defer store.Close()
	b, _ := json.Marshal(cfg)
	if _, err = store.db.Exec(schema); err != nil {
		return err
	}
	if _, err = store.db.Exec("INSERT INTO workspace VALUES(1,1,?)", string(b)); err != nil {
		return err
	}
	id := opaque(16)
	if owner != nil {
		if _, err = store.db.Exec(personalSchema); err != nil {
			return err
		}
		return store.mutate(context.Background(), func(tx *sql.Tx) error {
			if _, err := tx.Exec("INSERT INTO accounts(id,login,name,role,status) VALUES(?,?,?,'admin','active')", id, login, owner.Name); err != nil {
				return err
			}
			if err := store.link(tx, id, owner.ID); err != nil {
				return err
			}
			return store.record(tx, id, "space.create", cfg.Name, "ok")
		})
	}
	if len(key) != 0 {
		return store.mutate(context.Background(), func(tx *sql.Tx) error {
			if _, err := tx.Exec("INSERT INTO accounts(id,login,name,role,status,salt,password) VALUES(?,?,?,'admin','active',?,?)", id, login, login, salt, key); err != nil {
				return err
			}
			return store.record(tx, id, "space.create", cfg.Name, "ok")
		})
	}
	if _, err = store.db.Exec("INSERT INTO accounts(id,login,name,role,status) VALUES(?,?,?,'admin','recovering')", id, login, login); err != nil {
		return err
	}
	store.Config = cfg
	return store.Recover(login)
}

// Existing tasks and uploads stay in the team space. These additive indexes
// mark only new account-owned work. A missing or failed migration must stop
// startup instead of silently mixing the two views.
const personalSchema = `
CREATE TABLE IF NOT EXISTS account_links (
    account TEXT PRIMARY KEY REFERENCES accounts(id) ON DELETE CASCADE, person TEXT UNIQUE NOT NULL);
CREATE TRIGGER IF NOT EXISTS detach_on_recovery AFTER UPDATE OF status ON accounts
WHEN NEW.status = 'recovering'
BEGIN DELETE FROM account_links WHERE account=NEW.id; END;
CREATE TABLE IF NOT EXISTS personal_tasks (id TEXT PRIMARY KEY REFERENCES tasks(id) ON DELETE CASCADE);
CREATE TABLE IF NOT EXISTS personal_uploads (id TEXT PRIMARY KEY REFERENCES uploads(id) ON DELETE CASCADE);
CREATE TRIGGER IF NOT EXISTS prevent_personal_share BEFORE UPDATE OF sharing ON tasks
WHEN NEW.sharing <> 'private' AND EXISTS(SELECT 1 FROM personal_tasks WHERE id = NEW.id)
BEGIN SELECT RAISE(ABORT, 'personal task'); END;
`

func Open(home string) (*Store, error) {
	s, err := connect(home)
	if err != nil {
		return nil, err
	}
	var raw string
	if err := s.db.QueryRow("SELECT config FROM workspace WHERE singleton=1 AND version=1").Scan(&raw); err != nil ||
		json.Unmarshal([]byte(raw), &s.Config) != nil || s.Config.Validate() != nil {
		s.Close()
		return nil, errors.New("invalid or uninitialized team home")
	}
	if _, err := s.db.Exec(personalSchema); err != nil {
		s.Close()
		return nil, errors.New("cannot open personal space index")
	}
	return s, nil
}
func (s *Store) Close() error { return s.db.Close() }

// InvitePath is a private file on the host, never served over HTTP.
func InvitePath(home, login string) string { return filepath.Join(home, "activate-"+login+".url") }

// Recover is only called offline under the service lock. Even another team
// admin must not be able to reissue this link and inherit private tasks.
func (s *Store) Recover(login string) error {
	if !username.MatchString(login) {
		return errors.New("invalid local login")
	}
	code := opaque(32)
	tmp, err := os.CreateTemp(s.home, ".invite-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.WriteString(s.Config.consoleURL() + "#join=" + code + "\n")
	closeErr := tmp.Close()
	if err != nil || closeErr != nil {
		return errors.New("could not write activation link")
	}
	return s.mutate(context.Background(), func(tx *sql.Tx) error {
		res, err := tx.Exec("UPDATE accounts SET status='recovering',password=NULL,salt=NULL,invitation=?,expires=?,revision=revision+1 WHERE login=? AND status IN ('active','recovering') AND issuer=''", digest(code), s.now().Add(inviteLife).Unix(), login)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return errors.New("no active or recovering local account with this login")
		}
		if err = s.record(tx, "host", "account.recover", login, "ok"); err != nil {
			return err
		}
		return os.Rename(tmp.Name(), InvitePath(s.home, login))
	})
}

// A consumed link is unusable even if cleanup fails. A subsequent recovery
// uses a new random code and atomically replaces any stale file.
func (s *Store) clearInvitation(login string) {
	if username.MatchString(login) {
		_ = os.Remove(InvitePath(s.home, login))
	}
}

func (s *Store) mutate(ctx context.Context, f func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = f(tx); err != nil {
		return err
	}
	return tx.Commit()
}

type queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

const columns = "id,login,name,role,status,issuer,subject,revision,expires,last_login"

func scanAccount(row interface{ Scan(...any) error }) (Account, error) {
	var a Account
	err := row.Scan(&a.ID, &a.Login, &a.Name, &a.Role, &a.Status, &a.Issuer, &a.Subject, &a.Revision, &a.Expires, &a.LastSeen)
	return a, err
}

func active(ctx context.Context, q queryer, id string, rev int64) (Account, error) {
	a, err := scanAccount(q.QueryRowContext(ctx, "SELECT "+columns+" FROM accounts WHERE id=? AND revision=? AND status='active'", id, rev))
	if errors.Is(err, sql.ErrNoRows) {
		return Account{}, errDenied
	}
	return a, err
}

func admin(ctx context.Context, tx *sql.Tx, me Account) error {
	user, err := active(ctx, tx, me.ID, me.Revision)
	if err != nil {
		return err
	}
	if user.Role != Admin {
		return errDenied
	}
	return nil
}

func (s *Store) record(tx *sql.Tx, actor, action, target, result string) error {
	_, err := tx.Exec("INSERT INTO audit(at,actor,action,resource,result) VALUES(?,?,?,?,?)", s.now().Unix(), actor, action, target, result)
	return err
}

type Event struct {
	Seq      int64  `json:"seq"`
	At       int64  `json:"at"`
	Actor    string `json:"actor"`
	Account  bool   `json:"account,omitempty"`
	Action   string `json:"action"`
	Resource string `json:"resource"`
	Result   string `json:"result"`
}

func (s *Store) events(ctx context.Context, before int64) ([]Event, error) {
	const q = `SELECT seq,at,COALESCE(a.login,e.actor),action,resource,result,a.id IS NOT NULL FROM audit e LEFT JOIN accounts a ON a.id=e.actor
    WHERE (?=0 OR seq<?) ORDER BY seq DESC LIMIT 50`
	rows, err := s.db.QueryContext(ctx, q, before, before)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Event{}
	for rows.Next() {
		var e Event
		if err = rows.Scan(&e.Seq, &e.At, &e.Actor, &e.Action, &e.Resource, &e.Result, &e.Account); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}
