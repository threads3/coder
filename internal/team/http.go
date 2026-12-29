package team

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	prefix      = "/coder/team/"
	maxSession  = 8 * time.Hour
	maxSessions = 512
	maxAttempts = 12
)

type session struct {
	parent   *accountSession
	user     string
	rev      int64
	browser  string
	tag      string
	deviceID string
	agent    string
	expires  time.Time
	lifetime context.Context
	cancel   context.CancelFunc
}

type attempt struct {
	until time.Time
	n     int
}

// The public team listener owns the complete dispatch allowlist. It never
// accepts the personal operator token or a user identity supplied by a proxy.
type Server struct {
	*Store
	directory    *Directory
	singleSignOn *provider
	origin       *url.URL
	mu           sync.Mutex
	sessions     map[string]session
	pending      map[string]flow
	attempts     map[string]attempt
	readers      map[string]map[*http.Request]taskReader
	closed       bool
}

func NewServer(ctx context.Context, s *Store, oidcFile string) (*Server, error) {
	origin, _ := url.Parse(s.Config.Origin)
	h := &Server{Store: s, origin: origin, sessions: make(map[string]session), pending: make(map[string]flow), attempts: make(map[string]attempt), readers: make(map[string]map[*http.Request]taskReader)}
	if oidcFile != "" {
		provider, err := newProvider(ctx, s.Config.Origin, oidcFile)
		if err != nil {
			return nil, err
		}
		h.singleSignOn = provider
		s.issuer = provider.issuer
		s.onlySSO = provider.onlySSO
		if s.onlySSO && s.hasAdmin(ctx, s.db) != nil {
			return nil, errors.New("enable and verify an administrator for this issuer before requiring SSO")
		}
	}
	return h, nil
}

func (h *Server) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closed = true
	for id := range h.sessions {
		h.expire(id)
	}
	clear(h.pending)
}

// The HttpOnly cookie is paired with an origin-specific browser nonce.
// Cookies alone have no port isolation, including on loopback. A separate
// public session tag keeps an old draft from posting as a newly signed-in user.
func (h *Server) cookieName() string {
	name := "coder_team_" + digest(h.Config.Origin + h.Config.Mount())[:12]
	if h.origin.Scheme == "https" && h.Config.Space == "" {
		return "__Host-" + name
	}
	return name
}
func (h *Server) cookie(w http.ResponseWriter, name, value string, age int, policy http.SameSite) {
	http.SetCookie(w, &http.Cookie{Name: name, Value: value, Path: h.Config.Mount() + "/", HttpOnly: true, Secure: h.origin.Scheme == "https",
		SameSite: policy, MaxAge: age})
}
func (h *Server) sessionKey(r *http.Request) string {
	cookies := r.CookiesNamed(h.cookieName())
	if len(cookies) != 1 || len(cookies[0].Value) != 43 {
		return ""
	}
	return digest(cookies[0].Value)
}

func originOK(origin *url.URL, r *http.Request) bool {
	if origin.Host != r.Host || r.URL.IsAbs() || r.URL.Host != "" || r.Method == http.MethodConnect || (r.TLS != nil) != (origin.Scheme == "https") {
		return false
	}
	if r.TLS == nil {
		ip, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil || !net.ParseIP(ip).IsLoopback() {
			return false
		}
	}
	for k := range r.Header {
		if strings.HasPrefix(strings.ToLower(k), "x-forwarded-") || strings.EqualFold(k, "Forwarded") {
			return false
		}
	}
	return true
}

func client(r *http.Request) string { return r.Header.Get("X-Coder-Client") }
func validClient(r *http.Request, header string) bool {
	v := r.Header.Get(header)
	return len(r.Header.Values(header)) == 1 && len(v) == 64 && strings.Trim(v, "0123456789abcdef") == ""
}
func sameOrigin(origin string, r *http.Request) bool {
	if !validClient(r, "X-Coder-Client") ||
		r.Header.Get("Sec-Fetch-Site") != "same-origin" || len(r.Header.Values("Authorization")) != 0 {
		return false
	}
	origins := r.Header.Values("Origin")
	if len(origins) == 0 {
		return r.Method == "GET"
	}
	return len(origins) == 1 && origins[0] == origin
}
func respond(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
func reject(w http.ResponseWriter, status int, code string) {
	respond(w, status, map[string]string{"error": code, "code": code})
}

func failure(w http.ResponseWriter, err error) {
	switch err {
	case errRecent, errCode, errAuth:
		reject(w, 400, err.Error())
	case errProvider:
		reject(w, 503, err.Error())
	case errDenied:
		reject(w, 403, "access_denied")
	case errLogin:
		reject(w, 401, "invalid_login")
	case errExpired, errInvalid, errPassword:
		reject(w, 400, err.Error())
	case errLimit, errSlow:
		reject(w, 429, err.Error())
	case errConflict, errLast:
		reject(w, 409, err.Error())
	case errAbsent:
		reject(w, 404, "not_found")
	default:
		reject(w, 503, "team_unavailable")
	}
}

func parse(w http.ResponseWriter, r *http.Request, dst any) bool {
	if r.Method != "POST" || r.Header.Get("Content-Type") != "application/json" {
		failure(w, errInvalid)
		return false
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
	dec.DisallowUnknownFields()
	if dec.Decode(dst) != nil || dec.Decode(new(any)) != io.EOF {
		failure(w, errInvalid)
		return false
	}
	return true
}

func (h *Server) expire(key string) {
	if s, ok := h.sessions[key]; ok {
		s.cancel()
		delete(h.sessions, key)
	}
}
func (h *Server) prune() {
	now := h.now()
	for k, s := range h.sessions {
		if !s.expires.After(now) || (s.parent != nil && s.parent.life.Err() != nil) {
			h.expire(k)
		}
	}
	for k, f := range h.pending {
		if !f.until.After(now) {
			delete(h.pending, k)
		}
	}
	for k, a := range h.attempts {
		if !a.until.After(now) {
			delete(h.attempts, k)
		}
	}
}

func (h *Server) invalidate(user string, rev int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for key, s := range h.sessions {
		if s.user == user && s.rev <= rev {
			h.expire(key)
		}
	}
}

func (h *Server) throttle(r *http.Request, account string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.prune()
	return allowAttempt(h.attempts, h.now(), r, account, maxAttempts)
}

func allowAttempt(attempts map[string]attempt, now time.Time, r *http.Request, account string, maxPerAccount int) bool {
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	limit := func(key string, max int) bool {
		a, ok := attempts[key]
		if !ok {
			if len(attempts) >= 4096 {
				return false
			}
			a.until = now.Add(time.Minute)
		}
		if a.n >= max {
			return false
		}
		a.n++
		attempts[key] = a
		return true
	}
	if !limit("host:"+ip, 60) {
		return false
	}
	return account == "" || limit("name:"+digest(account), maxPerAccount)
}

func (h *Server) issue(w http.ResponseWriter, r *http.Request, me Account, browser string) error {
	return h.issueFor(w, r, me, browser, nil)
}

func (h *Server) issueFor(w http.ResponseWriter, r *http.Request, me Account, browser string, parent *accountSession) error {
	value := opaque(32)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.prune()
	if h.closed || len(h.sessions) >= maxSessions {
		return errSlow
	}
	// Serialize with invalidation. A password or role change during sign-in
	// must not mint a fresh session with the old revision.
	if err := h.mutate(r.Context(), func(tx *sql.Tx) error {
		if _, err := active(r.Context(), tx, me.ID, me.Revision); err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE accounts SET last_login=? WHERE id=?", h.now().Unix(), me.ID); err != nil {
			return err
		}
		return h.record(tx, me.ID, "session.login", me.Login, "ok")
	}); err != nil {
		return err
	}
	h.expire(h.sessionKey(r))
	ctx := context.Background()
	expires := h.now().Add(maxSession)
	if parent != nil {
		ctx = parent.life
		expires = parent.until
	}
	lifetime, cancel := context.WithCancel(ctx)
	h.sessions[digest(value)] = session{
		user: me.ID, rev: me.Revision, browser: browser, tag: opaque(16),
		deviceID: opaque(16), agent: sessionLabel(r.UserAgent()),
		expires: expires, parent: parent, lifetime: lifetime, cancel: cancel,
	}
	h.cookie(w, h.cookieName(), value, int(maxSession.Seconds()), http.SameSiteStrictMode)
	return nil
}

func (h *Server) current(r *http.Request) (Account, session, error) {
	h.mu.Lock()
	h.prune()
	s, ok := h.sessions[h.sessionKey(r)]
	h.mu.Unlock()
	if !ok || s.browser != client(r) || s.parent != nil && (h.directory == nil || s.parent.key != h.directory.key(r)) {
		return Account{}, session{}, errDenied
	}
	a, err := active(r.Context(), h.db, s.user, s.rev)
	if err == errDenied {
		return Account{}, session{}, errDenied
	}
	return a, s, err
}

func (h *Server) sessionInfo(w http.ResponseWriter, r *http.Request) {
	out := map[string]any{"name": h.Config.Name, "sso": h.singleSignOn != nil, "password": !h.onlySSO}
	me, s, err := h.current(r)
	if err == nil {
		out["user"] = me
		if h.directory != nil {
			out["linked"] = h.linked(r.Context(), me.ID)
			out["via_account"] = s.parent != nil
			out["can_password"] = h.canPassword(r.Context(), me.ID)
		}
		out["session"] = s.tag
		out["expires"] = s.expires.Unix()
		out["server_time"] = h.now().Unix()
		if !IsPersonal(r.Context()) {
			out["projects"] = h.Config.Projects
		}
	} else if err != errDenied {
		failure(w, err)
		return
	}
	respond(w, 200, out)
}

// Show the login associated with the one-use link before the browser offers
// to save a password. Activation rechecks and consumes it atomically.
func (h *Server) invitation(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Code string `json:"code"`
	}
	if !parse(w, r, &body) {
		return
	}
	if !h.throttle(r, "") {
		failure(w, errSlow)
		return
	}
	if len(body.Code) != 43 || h.onlySSO {
		failure(w, errExpired)
		return
	}
	// The initial administrator also starts in "recovering" state.
	// Only an existing account with a previous login is resetting a password.
	var login, purpose string
	err := h.db.QueryRowContext(r.Context(), `SELECT login, CASE WHEN last_login>0 THEN 'reset' WHEN status='invited' THEN 'join' ELSE 'activate' END
		FROM accounts WHERE invitation=? AND expires>? AND issuer='' AND status IN ('invited','recovering')`,
		digest(body.Code), h.now().Unix()).Scan(&login, &purpose)
	if err == sql.ErrNoRows {
		err = errExpired
	}
	if err != nil {
		failure(w, err)
		return
	}
	respond(w, 200, map[string]string{"login": login, "purpose": purpose})
}

func (h *Server) signIn(w http.ResponseWriter, r *http.Request, activate bool) {
	var body struct {
		Login    string `json:"login"`
		Name     string `json:"name"`
		Code     string `json:"code"`
		Password string `json:"password"`
	}
	if !parse(w, r, &body) {
		return
	}
	if !h.throttle(r, body.Login) {
		failure(w, errSlow)
		return
	}
	var me Account
	var err error
	if activate {
		me, err = h.activate(r.Context(), body.Code, body.Name, body.Password)
	} else {
		me, err = h.authenticate(r.Context(), body.Login, body.Password)
	}
	if err == nil {
		err = h.issue(w, r, me, client(r))
		if activate && err != nil {
			// The password change committed before session creation. A retry
			// must use the new password, not replay a consumed link.
			reject(w, http.StatusServiceUnavailable, "activation_saved")
			return
		}
	}
	if err != nil {
		// Keep attempted names, credentials, links and identity tokens out
		// of the audit trail. Successful attempts use stable account IDs.
		if err == errLogin || err == errExpired {
			_ = h.Audit(r.Context(), "guest", "session.login", "", "denied")
		}
		failure(w, err)
		return
	}
	respond(w, 200, map[string]bool{"ok": true})
}
func (h *Server) manage(w http.ResponseWriter, r *http.Request, me Account, path string) {
	ctx := r.Context()
	switch path {
	case "sessions", "end-sessions":
		h.accountSessions(w, r, me, path)
		return
	case "logout":
		var empty struct{}
		if !parse(w, r, &empty) {
			return
		}
		h.mu.Lock()
		h.expire(h.sessionKey(r))
		h.mu.Unlock()
		h.cookie(w, h.cookieName(), "", -1, http.SameSiteStrictMode)
		_ = h.Audit(ctx, me.ID, "session.logout", me.Login, "ok")
	case "password":
		if !h.throttle(r, me.Login) {
			failure(w, errSlow)
			return
		}
		var in struct {
			Current  string `json:"current"`
			Password string `json:"password"`
		}
		if !parse(w, r, &in) {
			return
		}
		if err := h.password(ctx, me, in.Current, in.Password); err != nil {
			failure(w, err)
			return
		}
		h.invalidate(me.ID, me.Revision)
		h.cookie(w, h.cookieName(), "", -1, http.SameSiteStrictMode)
	case "share":
		var in sharing
		if !parse(w, r, &in) {
			return
		}
		access, err := h.share(ctx, me, in)
		if err != nil {
			failure(w, err)
			return
		}
		h.mu.Lock()
		for _, reader := range h.readers[in.Task] {
			// A sharing change never revokes the owner's own stream.
			if reader.user != access.Owner && (access.Sharing == Private || access.Sharing == Read && reader.writing) {
				reader.cancel()
			}
		}
		h.mu.Unlock()
		respond(w, 200, access)
		return
	default:
		if IsPersonal(ctx) || me.Role != Admin {
			failure(w, errDenied)
			return
		}
		var code string
		var err error
		switch path {
		case "members":
			if r.Method != "GET" {
				failure(w, errInvalid)
				return
			}
			users, err := h.members(ctx)
			if err != nil {
				failure(w, err)
				return
			}
			respond(w, 200, map[string]any{"members": users, "issuer": h.issuer})
			return
		case "events":
			if r.Method != "GET" {
				failure(w, errInvalid)
				return
			}
			var cursor int64
			if q := r.URL.Query().Get("before"); q != "" {
				cursor, err = strconv.ParseInt(q, 10, 64)
				if err != nil || cursor <= 0 {
					failure(w, errInvalid)
					return
				}
			}
			rows, err := h.events(ctx, cursor)
			if err != nil {
				failure(w, err)
				return
			}
			respond(w, 200, map[string]any{"events": rows})
			return
		case "invite":
			var in struct {
				Login string `json:"login"`
				Name  string `json:"name"`
				Role  string `json:"role"`
			}
			if !parse(w, r, &in) {
				return
			}
			code, err = h.invite(ctx, me, in.Login, in.Name, in.Role)
		case "member":
			var in change
			if !parse(w, r, &in) {
				return
			}
			code, err = h.changeMember(ctx, me, in)
		default:
			failure(w, errAbsent)
			return
		}
		if err != nil {
			failure(w, err)
			return
		}
		if code != "" {
			respond(w, 200, map[string]string{"invite": h.Config.consoleURL() + "#join=" + code})
			return
		}
	}
	respond(w, 200, map[string]bool{"ok": true})
}

// Authorize every endpoint before crossing into the single-operator runtime.
// Sessions and the operator credential are never forwarded to each other.
func (h *Server) Wrap(console, app http.Handler, identify func(*http.Request) Route) http.Handler {
	serve := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		if !originOK(h.origin, r) {
			failure(w, errDenied)
			return
		}
		escaped := r.URL.EscapedPath()
		if r.Method == "GET" && (escaped == "/coder/console" || strings.HasPrefix(escaped, "/coder/console/") || escaped == "/") {
			if escaped == "/" || escaped == "/coder/console" {
				mount := h.Config.Mount()
				if IsPersonal(r.Context()) {
					mount = personalMount
				}
				http.Redirect(w, r, mount+"/coder/console/", http.StatusSeeOther)
				return
			}
			console.ServeHTTP(w, r)
			return
		}
		if r.Method == "GET" && escaped == prefix+"callback" {
			h.callback(w, r)
			return
		}
		if !sameOrigin(h.Config.Origin, r) {
			failure(w, errDenied)
			return
		}
		switch escaped {
		case prefix + "session":
			if r.Method != "GET" {
				failure(w, errInvalid)
				return
			}
			h.sessionInfo(w, r)
			return
		case prefix + "account":
			h.useAccount(w, r)
			return
		case prefix + "invitation":
			h.invitation(w, r)
			return
		case prefix + "activate", prefix + "login":
			h.signIn(w, r, escaped == prefix+"activate")
			return
		case prefix + "sso":
			h.startSSO(w, r)
			return
		}
		me, ss, err := h.current(r)
		if err != nil && err != errDenied {
			failure(w, err)
			return
		}
		if err != nil || ss.tag != r.Header.Get("X-Coder-Session") {
			reject(w, 401, "session_ended")
			return
		}
		if path, ok := strings.CutPrefix(escaped, prefix); ok {
			h.manage(w, r, me, path)
			return
		}
		route := identify(r)
		var cancel func()
		if r.Method == http.MethodGet || route.Action == "task.question" {
			r, cancel = h.read(r, ss, route.Task)
			defer cancel()
		}
		if err = h.authorize(r.Context(), me, route); err != nil {
			if route.Action != "" && err != errAbsent && r.Method != "GET" {
				_ = h.Audit(r.Context(), me.ID, route.Action, route.Task, "denied")
			}
			failure(w, err)
			return
		}
		if r.Context().Err() != nil {
			return
		}
		if route.Action != "" {
			if err = h.Audit(r.Context(), me.ID, route.Action, route.Task, "requested"); err != nil {
				failure(w, err)
				return
			}
			observed := &observation{ResponseWriter: w}
			defer func() {
				ctx, stop := context.WithTimeout(context.WithoutCancel(r.Context()), 3*time.Second)
				defer stop()
				result := "unknown"
				if observed.status != 0 {
					result = "http_" + strconv.Itoa(observed.status)
				}
				_ = h.Audit(ctx, me.ID, route.Action, route.Task, result)
			}()
			w = observed
		}
		app.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), identity{}, me)))
	})
	if h.Config.Space != "" {
		// The parent Coder already provides a personal space on this origin.
		return serve
	}
	personal := http.StripPrefix(personalMount, serve)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.EscapedPath(), personalMount+"/") {
			personal.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), personalSpace{}, true)))
			return
		}
		serve.ServeHTTP(w, r)
	})
}

const personalMount = "/spaces/personal"

type taskReader struct {
	user    string
	writing bool
	cancel  context.CancelFunc
}

func (h *Server) read(r *http.Request, ss session, task string) (*http.Request, func()) {
	ctx, cancel := context.WithDeadline(r.Context(), ss.expires)
	stop := context.AfterFunc(ss.lifetime, cancel)
	if task != "" {
		h.mu.Lock()
		if h.readers[task] == nil {
			h.readers[task] = map[*http.Request]taskReader{}
		}
		h.readers[task][r] = taskReader{ss.user, r.Method != http.MethodGet, cancel}
		h.mu.Unlock()
	}
	return r.WithContext(ctx), func() {
		stop()
		cancel()
		if task != "" {
			h.mu.Lock()
			delete(h.readers[task], r)
			if len(h.readers[task]) == 0 {
				delete(h.readers, task)
			}
			h.mu.Unlock()
		}
	}
}

type observation struct {
	http.ResponseWriter
	status int
}

func (w *observation) Unwrap() http.ResponseWriter { return w.ResponseWriter }
func (w *observation) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}
func (w *observation) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}
func (w *observation) Flush() { _ = http.NewResponseController(w.ResponseWriter).Flush() }

func (h *Server) RequiresSSO() bool { return h.onlySSO }
