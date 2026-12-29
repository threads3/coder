package team

import (
	"context"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"
)

func (d *Directory) cookieName() string {
	name := "coder_account_" + digest(d.origin.String())[:12]
	if d.origin.Scheme == "https" {
		return "__Host-" + name
	}
	return name
}

func (d *Directory) cookie(w http.ResponseWriter, suffix, value string, age int, policy http.SameSite) {
	http.SetCookie(w, &http.Cookie{Name: d.cookieName() + suffix, Value: value, Path: "/", MaxAge: age, Secure: d.origin.Scheme == "https", HttpOnly: true, SameSite: policy})
}

func (d *Directory) key(r *http.Request) string {
	values := r.CookiesNamed(d.cookieName())
	if len(values) != 1 || len(values[0].Value) != 43 {
		return ""
	}
	return digest(values[0].Value)
}

// Locked helpers. Session IDs never appear in JSON, and the user-facing tag
// fences mutations from old tabs without being a credential on its own.
func (d *Directory) end(s *accountSession) {
	s.cancel()
	delete(d.sessions, s.key)
	for id, c := range d.challenges {
		if c.link == s {
			d.drop(id)
		}
	}
}

func (d *Directory) prune() {
	now := d.store.now()
	for _, s := range d.sessions {
		if s.life.Err() != nil || !now.Before(s.until) {
			d.end(s)
		}
	}
	for id, f := range d.challenges {
		if !now.Before(f.until) {
			d.drop(id)
		}
	}
	for id, g := range d.grants {
		if !now.Before(g.until) {
			delete(d.grants, id)
		}
	}
	for id, a := range d.attempts {
		if !now.Before(a.until) {
			delete(d.attempts, id)
		}
	}
}

func (d *Directory) fresh(s *accountSession) bool {
	return s != nil && d.store.now().Before(s.verified.Add(10*time.Minute))
}

func (d *Directory) lookup(r *http.Request, header string) *accountSession {
	d.prune()
	s := d.sessions[d.key(r)]
	if s == nil || s.application || !validClient(r, header) || s.browser != r.Header.Get(header) {
		return nil
	}
	return s
}

func tagMatches(r *http.Request, s *accountSession) bool {
	return s != nil && len(r.Header.Values("X-Coder-Account")) == 1 && s.tag == r.Header.Get("X-Coder-Account")
}

func (d *Directory) check(r *http.Request) *accountSession {
	s := d.lookup(r, "X-Coder-Device")
	if !tagMatches(r, s) {
		return nil
	}
	return s
}

func (d *Directory) issue(w http.ResponseWriter, r *http.Request, user person, method string, remote *deviceLink) error {
	d.prune()
	if d.closed || len(d.sessions) >= maxSessions {
		return errSlow
	}
	if err := d.store.Audit(r.Context(), user.ID, "account.login", method, "ok"); err != nil {
		return err
	}
	if prior := d.sessions[d.key(r)]; prior != nil {
		d.end(prior)
	}
	now := d.store.now()
	value := opaque(32)
	life, cancel := context.WithTimeout(context.Background(), maxSession)
	s := &accountSession{person: user, key: digest(value), browser: client(r), tag: opaque(16), method: method, life: life, cancel: cancel,
		until: now.Add(maxSession), verified: now, device: signedInDevice{ID: opaque(16), Agent: sessionLabel(r.UserAgent()), SignedIn: now.Unix(), Expires: now.Add(maxSession).Unix()}}
	if remote != nil {
		s.remote = remote
		remote.session = s
		context.AfterFunc(life, remote.cancel)
	}
	d.sessions[s.key] = s
	d.cookie(w, "", value, int(maxSession.Seconds()), http.SameSiteStrictMode)
	return nil
}

func (d *Directory) info(w http.ResponseWriter, r *http.Request) {
	out, err := d.snapshot(r)
	if err != nil {
		failure(w, err)
		return
	}
	respond(w, 200, out)
}

func (d *Directory) snapshot(r *http.Request) (map[string]any, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := map[string]any{"providers": d.providers, "local": d.local, "allow_devices": d.grants != nil}
	if d.publicSite != nil {
		out["public_site"] = true
	}
	if d.server != nil {
		out["account_server"] = d.server.issuer
	}
	s := d.lookup(r, "X-Coder-Client")
	if s != nil {
		if s.remote != nil {
			out["remote_spaces"] = s.remote.spaces
		}
		methods, err := d.methods(r.Context(), s.ID)
		if err != nil {
			return nil, err
		}
		names, err := d.deviceNames(r.Context(), s.ID)
		if err != nil {
			return nil, err
		}
		var devices []directoryDevice
		for _, other := range d.sessions {
			if s.ID != other.ID {
				continue
			}
			dev := other.device
			dev.Current = s == other
			devices = append(devices, directoryDevice{dev, names[digest(other.browser)], other.method, other.application})
		}
		sort.Slice(devices, func(i, j int) bool {
			if devices[i].Current != devices[j].Current {
				return devices[i].Current
			}
			return devices[i].SignedIn > devices[j].SignedIn
		})
		spaces, err := d.memberships(r.Context(), s)
		if err != nil {
			return nil, err
		}
		if d.local {
			bound, err := d.localOwner(r.Context(), s.ID)
			if err != nil {
				return nil, err
			}
			out["linked"] = bound
		}
		out["person"], out["session"], out["method"], out["fresh"] = s.person, s.tag, s.method, d.fresh(s)
		out["methods"], out["devices"], out["spaces"] = methods, devices, spaces
		out["verified_for"] = max(0, int64(s.verified.Add(10*time.Minute).Sub(d.store.now())/time.Second))
	}
	return out, nil
}

func (d *Directory) manage(w http.ResponseWriter, r *http.Request, path string) error {
	var in struct {
		ID       string `json:"id"`
		Name     string `json:"name"`
		Provider string `json:"provider"`
	}
	if !parse(w, r, &in) {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	s := d.lookup(r, "X-Coder-Client")
	if !tagMatches(r, s) {
		return errDenied
	}
	switch path {
	case "name", "device-name":
		if err := d.rename(r.Context(), s, path, strings.TrimSpace(in.Name)); err != nil {
			return err
		}
	case "logout":
		d.end(s)
		d.cookie(w, "", "", -1, http.SameSiteStrictMode)
		_ = d.store.Audit(r.Context(), s.ID, "account.logout", "", "ok")
	case "revoke", "revoke-others":
		all := path == "revoke-others"
		found := false
		for _, other := range d.sessions {
			if s.ID == other.ID && s != other && (all || in.ID == other.device.ID) {
				d.end(other)
				found = true
			}
		}
		if !found && !all {
			return errAbsent
		}
		_ = d.store.Audit(r.Context(), s.ID, "account."+path, "", "ok")
	case "unlink":
		if !d.fresh(s) {
			return errRecent
		}
		if err := d.unlink(r.Context(), s, in.Provider); err != nil {
			return err
		}
		for _, other := range d.sessions {
			if s.ID == other.ID && other.method == in.Provider {
				d.end(other)
			}
		}
	default:
		return errAbsent
	}
	respond(w, 200, map[string]bool{"ok": true})
	return nil
}

func (d *Directory) allow(r *http.Request, key string, n int) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.prune()
	return !d.closed && allowAttempt(d.attempts, d.store.now(), r, key, n)
}

func (d *Directory) password(w http.ResponseWriter, r *http.Request, register bool) error {
	var in struct {
		Login    string `json:"login"`
		Password string `json:"password"`
	}
	if !parse(w, r, &in) {
		return nil
	}
	if !d.enabled("password") {
		return errDenied
	}
	in.Login = strings.ToLower(strings.TrimSpace(in.Login))
	if !d.allow(r, "password/"+in.Login, maxAttempts) {
		return errSlow
	}
	if !username.MatchString(in.Login) || len(in.Password) > 512 {
		return errLogin
	}
	var user person
	var c credential
	var salt []byte
	var err error
	if register {
		c = credential{kind: "password", subject: in.Login, label: in.Login}
		c.salt, c.password, err = newPassword(in.Password)
	} else {
		user, salt, err = d.passwordLogin(r.Context(), in.Login, in.Password)
	}
	if err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.lookup(r, "X-Coder-Client") != nil || r.Header.Get("X-Coder-Account") != "" {
		return errConflict
	}
	if register {
		user, err = d.resolve(r.Context(), c, nil, true)
		if err != nil {
			return err
		}
	} else if !d.passwordCurrent(r.Context(), user.ID, salt) {
		return errLogin
	}
	if err = d.issue(w, r, user, "password", nil); err != nil {
		return err
	}
	respond(w, 200, map[string]bool{"ok": true})
	return nil
}

// Wrap is installed on the public browser listener only. No account route is
// reachable through the personal bearer API or an agent forwarding channel.
func (d *Directory) Wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, accountPrefix) {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; base-uri 'none'")
		if !originOK(d.origin, r) || r.URL.RawPath != "" {
			failure(w, errDenied)
			return
		}
		path := strings.TrimPrefix(r.URL.Path, accountPrefix)
		if endpoint, ok := strings.CutPrefix(path, "device/"); ok && d.grants != nil {
			d.device(w, r, endpoint)
			return
		}
		if len(r.Header.Values("Authorization")) != 0 {
			failure(w, errDenied)
			return
		}
		if d.publicSite != nil && (path == "about" || path == "privacy" || path == "terms") {
			if (r.Method != "GET" && r.Method != "HEAD") || r.URL.RawQuery != "" || r.URL.ForceQuery {
				failure(w, errDenied)
				return
			}
			d.publicSite.serve(w, r, path)
			return
		}
		if id, ok := strings.CutPrefix(path, "external/"); ok && r.Method == "GET" {
			d.launch(w, r, id)
			return
		}
		if path == "return" && r.Method == "GET" {
			finishPage(w)
			return
		}
		if kind, ok := strings.CutPrefix(path, "callback/"); ok && r.Method == "GET" {
			d.callback(w, r, kind)
			return
		}
		if !sameOrigin(d.origin.String(), r) || r.URL.RawQuery != "" || r.URL.ForceQuery {
			failure(w, errDenied)
			return
		}
		var err error
		switch {
		case path == "session" && r.Method == "GET":
			d.info(w, r)
		case path == "register" || path == "password":
			err = d.password(w, r, path == "register")
		case path == "verify" || path == "set-password":
			err = d.updatePassword(w, r, path == "verify")
		case path == "approve-device" && d.grants != nil:
			err = d.approveDevice(w, r)
		case path == "cancel":
			err = d.cancelChallenge(w, r)
		case path == "start":
			err = d.start(w, r)
		case path == "finish":
			err = d.finish(w, r)
		case slices.Contains([]string{"logout", "revoke", "revoke-others", "unlink", "name", "device-name"}, path):
			err = d.manage(w, r, path)
		default:
			err = errAbsent
		}
		if err != nil {
			failure(w, err)
		}
	})
}
