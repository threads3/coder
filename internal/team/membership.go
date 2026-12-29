package team

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"path/filepath"
	"sort"
)

type membership struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Login  string `json:"login"`
	Role   string `json:"role"`
	Status string `json:"status"`
}

func (d *Directory) memberships(ctx context.Context, s *accountSession) ([]membership, error) {
	out := []membership{}
	for id, h := range d.teams {
		a, err := h.member(ctx, s)
		if err == errDenied {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, membership{id, h.Config.Name, a.Login, a.Role, a.Status})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

func (h *Server) member(ctx context.Context, s *accountSession) (Account, error) {
	a, err := scanAccount(h.db.QueryRowContext(ctx, "SELECT "+columns+" FROM accounts WHERE id=(SELECT account FROM account_links WHERE person=?) AND status IN ('active','pending')", s.ID))
	if errors.Is(err, sql.ErrNoRows) {
		return Account{}, errDenied
	}
	if err != nil {
		return Account{}, err
	}
	// An issuer-bound membership must always be entered with that exact
	// provider, including when an organization later enforces SSO.
	if s.revoked[h.Config.Space] {
		return Account{}, errDenied
	}
	if a.Issuer != "" && (s.method != "sso" || a.Issuer != h.issuer) || a.Issuer == "" && h.onlySSO {
		return Account{}, errDenied
	}
	return a, nil
}

func (s *Store) linked(ctx context.Context, id string) bool {
	var ok bool
	return s.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM account_links WHERE account=?)", id).Scan(&ok) == nil && ok
}

func (s *Store) canPassword(ctx context.Context, id string) bool {
	var ok bool
	return !s.onlySSO && s.db.QueryRowContext(ctx, "SELECT password IS NOT NULL FROM accounts WHERE id=?", id).Scan(&ok) == nil && ok
}

func (s *Store) link(tx *sql.Tx, account, person string) error {
	res, err := tx.Exec("INSERT INTO account_links VALUES (?,?) ON CONFLICT DO NOTHING", account, person)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return errConflict
	}
	// A team audit reader doesn't need the user's other identifiers.
	return s.record(tx, account, "account.link", account, "ok")
}

// A team owner may be created with a Coder account only after the operator
// authorized space creation. Login names remain local to each team.
func (d *Directory) InitOwnedSpace(r *http.Request, home string, cfg Config) error {
	if !d.local || !SpaceHome(home) || cfg.Space != filepath.Base(home) || cfg.Origin != d.origin.String() {
		return errDenied
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	s := d.check(r)
	if s == nil {
		return errDenied
	}
	return initialize(home, cfg, "owner", nil, nil, &s.person)
}

// Resolve the issuer-bound member before linking another login. A Coder
// account cannot silently replace an existing membership on the same team.
func (h *Server) ssoMember(ctx context.Context, link *accountSession, c credential) (Account, error) {
	if link != nil {
		var linked bool
		if err := h.db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM account_links WHERE person=?)", link.ID).Scan(&linked); err != nil {
			return Account{}, err
		}
		if linked {
			return Account{}, errConflict
		}
	}
	a, err := h.federate(ctx, c.issuer, c.subject, c.label)
	// On a multi-provider host, disabling one team must not lock a user
	// out of their other teams. SSO-only hosts enforce the tenant policy.
	if err == errDenied && !h.onlySSO && link == nil && a.Status == "disabled" {
		return Account{}, nil
	}
	return a, err
}

func (h *Server) ssoMembership(ctx context.Context, p person, a Account) error {
	return h.mutate(ctx, func(tx *sql.Tx) error {
		var id string
		err := tx.QueryRow("SELECT person FROM account_links WHERE account=?", a.ID).Scan(&id)
		if err == nil && id == p.ID {
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return errDenied
		}
		return h.link(tx, a.ID, p.ID)
	})
}

func (h *Server) accept(ctx context.Context, p person, code string) (a Account, err error) {
	if h.onlySSO || len(code) != 43 {
		return a, errExpired
	}
	err = h.mutate(ctx, func(tx *sql.Tx) error {
		// An initial owner has never signed in. Keep recovery of existing
		// members in its own password-reset flow.
		row := tx.QueryRow(`UPDATE accounts SET status='active',expires=0,invitation=NULL,revision=revision+1
			WHERE (status='invited' OR (status='recovering' AND last_login=0 AND role='admin'))
			AND issuer='' AND invitation=? AND expires>? RETURNING `+columns, digest(code), h.now().Unix())
		var e error
		a, e = scanAccount(row)
		if errors.Is(e, sql.ErrNoRows) {
			return errExpired
		}
		if e != nil {
			return e
		}
		if err := h.link(tx, a.ID, p.ID); err != nil {
			return err
		}
		return h.record(tx, a.ID, "account.activate", a.Login, "ok")
	})
	if err == nil {
		h.clearInvitation(a.Login)
	}
	return a, err
}

func (h *Server) bind(ctx context.Context, a Account, p person, remove bool) error {
	return h.mutate(ctx, func(tx *sql.Tx) error {
		if _, err := active(ctx, tx, a.ID, a.Revision); err != nil {
			return err
		}
		if !remove {
			return h.link(tx, a.ID, p.ID)
		}
		res, err := tx.Exec("DELETE FROM account_links WHERE account=? AND person=?", a.ID, p.ID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return errDenied
		}
		return h.record(tx, a.ID, "account.unlink", a.ID, "ok")
	})
}

func (h *Server) useAccount(w http.ResponseWriter, r *http.Request) {
	d := h.directory
	if d == nil {
		failure(w, errAbsent)
		return
	}
	var in struct {
		Action   string `json:"action"`
		Password string `json:"password"`
		Code     string `json:"code"`
	}
	if !parse(w, r, &in) {
		return
	}
	if !h.throttle(r, "") {
		failure(w, errSlow)
		return
	}
	ctx := r.Context()
	me, ss, err := h.current(r)
	if err != nil && err != errDenied {
		failure(w, err)
		return
	}
	if ss.tag != r.Header.Get("X-Coder-Session") {
		failure(w, errConflict)
		return
	}
	bind := in.Action == "bind" || in.Action == "unbind"
	if bind {
		if me.ID == "" || !h.throttle(r, me.Login) {
			failure(w, errDenied)
			return
		}
		verified, err := h.authenticate(ctx, me.Login, in.Password)
		if err != nil || verified.ID != me.ID || verified.Revision != me.Revision {
			failure(w, errLogin)
			return
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	s := d.check(r)
	if s == nil {
		failure(w, errDenied)
		return
	}
	var user Account
	switch in.Action {
	case "open":
		user, err = h.member(ctx, s)
		if err == nil && user.Status != "active" {
			err = errDenied
		}
	case "accept":
		user, err = h.accept(ctx, s.person, in.Code)
	case "bind", "unbind":
		if !d.fresh(s) {
			failure(w, errRecent)
			return
		}
		if ss.lifetime.Err() != nil {
			failure(w, errDenied)
			return
		}
		err = h.bind(ctx, me, s.person, in.Action == "unbind")
		user = me
		if err == nil && in.Action == "unbind" {
			h.invalidate(me.ID, me.Revision)
			s = nil
		}
	default:
		err = errInvalid
	}
	if err == nil {
		err = h.issueFor(w, r, user, client(r), s)
	}
	if err != nil {
		failure(w, err)
		return
	}
	respond(w, 200, map[string]bool{"ok": true})
}

// Serialize a member change with issuing new sessions from a parent.
func (h *Server) changeMember(ctx context.Context, me Account, in change) (string, error) {
	d := h.directory
	fence := d != nil && (in.Action == "revoke" || in.Action == "disable")
	var p string
	if fence {
		d.mu.Lock()
		defer d.mu.Unlock()
		if err := h.db.QueryRowContext(ctx, "SELECT COALESCE((SELECT person FROM account_links WHERE account=?),'')", in.ID).Scan(&p); err != nil {
			return "", err
		}
	}
	code, err := h.change(ctx, me, in)
	if err != nil {
		return "", err
	}
	h.invalidate(in.ID, in.Revision)
	if p == "" {
		return code, nil
	}
	// A still-valid parent session must not silently undo revocation.
	for _, s := range d.sessions {
		if s.ID == p {
			if s.revoked == nil {
				s.revoked = make(map[string]bool)
			}
			s.revoked[h.Config.Space] = true
		}
	}
	return code, nil
}
