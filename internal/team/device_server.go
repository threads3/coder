package team

import (
	"context"
	"crypto/rand"
	"math/big"
	"net/http"
	"strings"
	"time"
)

// This single public client has a read-only identity scope. Device tokens
// live in a different key namespace from cookies. They cannot open a browser
// session, call the task APIs or authorize a workspace on either computer.
const (
	deviceClient   = "coder-local"
	deviceScope    = "profile spaces"
	devicePrefix   = accountPrefix + "device/"
	deviceAlphabet = "BCDFGHJKLMNPQRSTVWXZ23456789"
)

type deviceGrant struct {
	code        string
	until, next time.Time
	owner       *accountSession
	name        string
}

type remoteSpace struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type deviceProfile struct {
	Subject string        `json:"sub"`
	Name    string        `json:"name"`
	Spaces  []remoteSpace `json:"spaces"`
}

func deviceCode() string {
	var b [8]byte
	for i := range b {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(deviceAlphabet))))
		if err != nil {
			return ""
		}
		b[i] = deviceAlphabet[n.Int64()]
	}
	return string(b[:4]) + "-" + string(b[4:])
}

// OAuth device endpoints are HTTPS server-to-server only. Browser approval
// travels through the ordinary authenticated, same-origin account endpoint.
func (d *Directory) device(w http.ResponseWriter, r *http.Request, endpoint string) {
	if r.Method != "POST" || r.URL.RawQuery != "" || r.URL.ForceQuery || len(r.Header.Values("Origin")) != 0 || len(r.Header.Values("Cookie")) != 0 || len(r.Header.Values("Sec-Fetch-Site")) != 0 {
		failure(w, errDenied)
		return
	}
	if endpoint == "profile" || endpoint == "revoke" {
		value, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || len(value) != 43 || len(r.Header.Values("Authorization")) != 1 {
			failure(w, errDenied)
			return
		}
		profile, err := d.readDevice(r.Context(), digest(value), endpoint == "revoke")
		if err != nil {
			failure(w, err)
			return
		}
		respond(w, 200, profile)
		return
	}
	if len(r.Header.Values("Authorization")) != 0 || r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" {
		failure(w, errDenied)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 2048)
	if r.ParseForm() != nil || r.PostForm.Get("client_id") != deviceClient || r.PostForm.Get("scope") != deviceScope {
		reject(w, 400, "invalid_request")
		return
	}
	for _, values := range r.PostForm {
		if len(values) != 1 {
			reject(w, 400, "invalid_request")
			return
		}
	}
	switch endpoint {
	case "authorize":
		if !d.allow(r, "", 0) {
			failure(w, errSlow)
			return
		}
		d.authorizeDevice(w)
	case "token":
		if r.PostForm.Get("grant_type") != "urn:ietf:params:oauth:grant-type:device_code" || len(r.PostForm.Get("device_code")) != 43 {
			reject(w, 400, "invalid_grant")
			return
		}
		d.exchangeDevice(w, r, digest(r.PostForm.Get("device_code")))
	default:
		failure(w, errAbsent)
	}
}

func (d *Directory) authorizeDevice(w http.ResponseWriter) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed || len(d.grants) >= 128 {
		failure(w, errSlow)
		return
	}
	value, code := opaque(32), deviceCode()
	if len(code) != 9 {
		failure(w, errSlow)
		return
	}
	for _, g := range d.grants {
		if g.code == code {
			failure(w, errSlow)
			return
		}
	}
	d.grants[digest(value)] = &deviceGrant{code: code, until: d.store.now().Add(5 * time.Minute)}
	respond(w, 200, map[string]any{"user_code": code, "device_code": value, "verification_uri": d.origin.String() + "/coder/console/#connect", "expires_in": 300, "interval": 3})
}

func (d *Directory) approveDevice(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Code string `json:"code"`
		Name string `json:"name"`
	}
	if !parse(w, r, &in) {
		return nil
	}
	in.Name = strings.TrimSpace(in.Name)
	if !label(in.Name) || len(in.Code) != 9 {
		return errInvalid
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	me := d.lookup(r, "X-Coder-Client")
	if !tagMatches(r, me) {
		return errDenied
	}
	if !d.fresh(me) {
		return errRecent
	}
	if !allowAttempt(d.attempts, d.store.now(), r, "approve/"+me.ID, 5) {
		return errSlow
	}
	for _, g := range d.grants {
		if g.owner == nil && g.code == in.Code {
			g.owner = me
			g.name = in.Name
			respond(w, 200, map[string]bool{"ok": true})
			return nil
		}
	}
	return errCode
}

func (d *Directory) exchangeDevice(w http.ResponseWriter, r *http.Request, id string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.prune()
	now := d.store.now()
	g := d.grants[id]
	if g == nil {
		reject(w, 400, "expired_token")
		return
	}
	if now.Before(g.next) {
		reject(w, 400, "slow_down")
		return
	}
	if g.owner == nil {
		g.next = now.Add(2 * time.Second)
		reject(w, 400, "authorization_pending")
		return
	}
	delete(d.grants, id)
	owner := g.owner
	if d.sessions[owner.key] != owner || len(d.sessions) >= maxSessions {
		reject(w, 400, "access_denied")
		return
	}
	if err := d.store.Audit(r.Context(), owner.ID, "device.authorize", "coder-local", "ok"); err != nil {
		failure(w, err)
		return
	}
	value := opaque(32)
	life, cancel := context.WithTimeout(context.Background(), maxSession)
	s := &accountSession{person: owner.person, method: owner.method, key: "app:" + digest(value), application: true,
		device: signedInDevice{ID: opaque(16), Agent: g.name, SignedIn: now.Unix(), Expires: now.Add(maxSession).Unix()},
		until:  now.Add(maxSession), life: life, cancel: cancel}
	d.sessions[s.key] = s
	respond(w, 200, map[string]any{"access_token": value, "token_type": "Bearer", "scope": deviceScope, "expires_in": int(maxSession.Seconds())})
}

func (d *Directory) readDevice(ctx context.Context, key string, revoke bool) (deviceProfile, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.prune()
	s := d.sessions["app:"+key]
	if s == nil || !s.application {
		return deviceProfile{}, errDenied
	}
	if revoke {
		d.end(s)
		return deviceProfile{}, nil
	}
	memberships, err := d.memberships(ctx, s)
	if err != nil {
		return deviceProfile{}, err
	}
	out := deviceProfile{Subject: s.ID, Name: s.Name}
	for _, m := range memberships {
		if m.Status == "active" {
			out.Spaces = append(out.Spaces, remoteSpace{m.ID, m.Name})
		}
	}
	return out, nil
}
