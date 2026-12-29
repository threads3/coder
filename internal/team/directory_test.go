package team

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type directoryBrowser struct {
	t *testing.T
	*browser
	summary struct {
		Person          person
		Session, Method string
		Spaces          []membership
		Devices         []signedInDevice
		Methods         []signInMethod
		Linked          bool
	}
}

func testDirectory(t *testing.T) *Directory {
	t.Helper()
	d, err := OpenDirectory(t.TempDir(), testOrigin, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d
}
func testDirectoryBrowser(t *testing.T, d *Directory, letter string) *directoryBrowser {
	return &directoryBrowser{t: t, browser: &browser{client: strings.Repeat(letter, 64), handler: d.Wrap(http.NotFoundHandler())}}
}
func (b *directoryBrowser) run(path string, body any, status int, modify ...func(*http.Request)) *httptest.ResponseRecorder {
	b.t.Helper()
	r := b.request(accountPrefix+path, body)
	if b.summary.Session != "" {
		r.Header.Set("X-Coder-Account", b.summary.Session)
	}
	for _, f := range modify {
		f(r)
	}
	w := httptest.NewRecorder()
	b.handler.ServeHTTP(w, r)
	if w.Code != status || w.Header().Get("Cache-Control") != "no-store" {
		b.t.Fatalf("account %s: got %d want %d", strings.Split(path, "?")[0], w.Code, status)
	}
	for _, c := range w.Result().Cookies() {
		if !c.HttpOnly || c.Path != "/" || c.Domain != "" {
			b.t.Fatal("invalid account cookie")
		}
		if !strings.HasSuffix(c.Name, "_flow") {
			if c.SameSite != http.SameSiteStrictMode {
				b.t.Fatal("invalid cookie policy")
			}
			b.cookie = c
		}
	}
	return w
}
func (b *directoryBrowser) reload() {
	b.t.Helper()
	w := b.run("session", nil, 200)
	// A missing property on a logged-out response must clear stored data.
	clearSummary(&b.summary)
	if json.Unmarshal(w.Body.Bytes(), &b.summary) != nil {
		b.t.Fatal("missing session metadata")
	}
	if b.cookie != nil && b.cookie.Value != "" && strings.Contains(w.Body.String(), b.cookie.Value) {
		b.t.Fatal("cookie disclosed")
	}
}
func clearSummary[T any](v *T) { var zero T; *v = zero }
func (b *directoryBrowser) login(name string, register bool) {
	b.t.Helper()
	path := "password"
	if register {
		path = "register"
	}
	b.run(path, map[string]string{"login": name, "password": testPassword}, 200)
	b.reload()
	if b.summary.Person.ID == "" || b.summary.Session == "" || b.summary.Method != "password" {
		b.t.Fatal("missing account session")
	}
}
func (b *directoryBrowser) team(h *Server) *browser {
	c := clientFor(h, "f")
	next := c.handler
	c.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if b.cookie != nil {
			r.AddCookie(b.cookie)
		}
		r.Header.Set("X-Coder-Account", b.summary.Session)
		r.Header.Set("X-Coder-Device", b.client)
		next.ServeHTTP(w, r)
	})
	return c
}

func TestDirectoryLinkMembershipDevices(t *testing.T) {
	h, _, code := testTeam(t)
	d := testDirectory(t)
	d.Attach(h)
	a := testDirectoryBrowser(t, d, "a")
	c := a.team(h)
	c.activate(t, code)
	owner := c.me
	if err := h.Reserve(t.Context(), owner, "task", nil); err != nil {
		t.Fatal(err)
	}
	a.login("admin", true)
	if len(a.summary.Spaces) != 0 {
		t.Fatal("name claimed existing team")
	}
	enter := map[string]string{"action": "open"}
	c.call(t, prefix+"account", enter, 403, nil)
	c.call(t, prefix+"account", map[string]string{"action": "bind", "password": "wrong"}, 401, nil)
	c.call(t, prefix+"account", map[string]string{"action": "bind", "password": testPassword}, 200, nil)
	c.session(t)
	c.call(t, "/own", nil, 204, nil)
	a.reload()
	if c.me.ID != owner.ID || len(a.summary.Spaces) != 1 || a.summary.Spaces[0].Role != Admin {
		t.Fatal("existing team owner changed")
	}
	second := testDirectoryBrowser(t, d, "b")
	second.login("admin", false)
	if a.summary.Person != second.summary.Person || a.summary.Session == second.summary.Session {
		t.Fatal("account not shared or session reused")
	}
	other := second.team(h)
	other.call(t, prefix+"account", enter, 200, nil)
	other.session(t)
	other.call(t, "/own", nil, 204, nil)
	if other.me.ID != owner.ID {
		t.Fatal("did not preserve owner")
	}
	ssr := other.request("/read", nil)
	ssr.AddCookie(second.cookie)
	_, ss, err := h.current(ssr)
	if err != nil {
		t.Fatal(err)
	}
	stream, cancel := h.read(ssr, ss, "task")
	defer cancel()
	a.reload()
	if len(a.summary.Devices) != 2 || !a.summary.Devices[0].Current {
		t.Fatal("unknown devices")
	}
	intruder := testDirectoryBrowser(t, d, "c")
	intruder.login("another", true)
	if len(intruder.summary.Spaces) != 0 {
		t.Fatal("team leaked to unrelated person")
	}
	revoke := map[string]string{"id": a.summary.Devices[1].ID}
	intruder.run("revoke", revoke, 404)
	a.run("revoke", revoke, 403, func(r *http.Request) { r.Header.Set("X-Coder-Account", "stale") })
	a.run("revoke", revoke, 200)
	select {
	case <-stream.Context().Done():
	case <-time.After(time.Second):
		t.Fatal("derived stream survived device revocation")
	}
	second.reload()
	if second.summary.Session != "" {
		t.Fatal("revoked session persisted")
	}
	other.call(t, "/own", nil, 401, nil)
	c.call(t, "/own", nil, 204, nil)
	// A conflicting account cannot consume an invitation even with a valid link.
	invite := c.invite(t, "new-reader", Viewer)
	accept := map[string]string{"action": "accept", "code": invite}
	c.call(t, prefix+"account", accept, 409, nil)
	guest := intruder.team(h)
	guest.call(t, prefix+"account", accept, 200, nil)
	guest.session(t)
	guest.call(t, prefix+"account", accept, 400, nil)
	guest.call(t, "/create", struct{}{}, 403, nil)
	guest.call(t, "/own", nil, 404, nil)
	guest.call(t, prefix+"members", nil, 403, nil)
	if h.canPassword(t.Context(), guest.me.ID) {
		t.Fatal("unrequested password")
	}
	c.call(t, prefix+"member", change{ID: guest.me.ID, Revision: guest.me.Revision, Action: "role", Role: Member}, 200, nil)
	guest.call(t, "/create", struct{}{}, 401, nil)
	guest.session(t)
	guest.call(t, prefix+"account", enter, 200, nil)
	guest.session(t)
	guest.call(t, "/create", struct{}{}, 204, nil)
	c.call(t, prefix+"member", change{ID: guest.me.ID, Revision: guest.me.Revision, Action: "disable"}, 200, nil)
	guest.call(t, "/create", struct{}{}, 401, nil)
	intruder.reload()
	if len(intruder.summary.Spaces) != 0 {
		t.Fatal("disabled account still listed")
	}
	a.run("logout", struct{}{}, 200)
	a.reload()
	c.call(t, "/own", nil, 401, nil)
	a.login("admin", false)
	c.session(t)
	c.call(t, prefix+"account", enter, 200, nil)
	c.session(t)
	c.call(t, prefix+"account", map[string]string{"action": "unbind", "password": testPassword}, 200, nil)
	a.reload()
	if len(a.summary.Spaces) != 0 {
		t.Fatal("unlinked team still listed")
	}
	c.session(t)
	c.call(t, "/own", nil, 204, nil)
}

func TestDirectoryOriginAndConfiguration(t *testing.T) {
	d := testDirectory(t)
	a := testDirectoryBrowser(t, d, "a")
	login := map[string]string{"login": "owner", "password": testPassword}
	for _, edit := range []func(*http.Request){
		func(r *http.Request) { r.Host = "fake.invalid" },
		func(r *http.Request) { r.RemoteAddr = "192.0.2.4:7788" },
		func(r *http.Request) { r.Header.Del("Sec-Fetch-Site") },
		func(r *http.Request) { r.Header.Set("X-Forwarded-Host", "localhost") },
		func(r *http.Request) { r.Header.Set("Origin", "https://example.org") },
		func(r *http.Request) { r.Header.Del("Origin") },
		func(r *http.Request) { r.Header.Add("X-Coder-Client", a.client) },
		func(r *http.Request) { r.Header.Set("Authorization", "Bearer unavailable") },
	} {
		a.run("register", login, 403, edit)
	}
	a.run("register?test", login, 403)
	a.run("register", map[string]string{"login": "owner", "password": "test"}, 400)
	a.login("owner", true)
	b := testDirectoryBrowser(t, d, "b")
	b.run("register", login, 409)
	b.run("password", map[string]string{"login": "owner", "password": "not a password"}, 401)
	b.cookie = a.cookie
	b.reload()
	if b.summary.Session != "" {
		t.Fatal("cookie alone admitted a client")
	}
	b.run("logout", struct{}{}, 403)
	a.run("unlink", map[string]string{"provider": "password"}, 403)
	a.run("start", map[string]any{"provider": "google", "link": true}, 404)
	f := filepath.Join(t.TempDir(), "id.json")
	for _, invalid := range []string{
		`{"origin":"https://elsewhere.invalid"}`,
		`{"origin":"` + testOrigin + `","password":false}`,
		`{"origin":"` + testOrigin + `","google":{}}`,
		`{"origin":"` + testOrigin + `","unrecognized":true}`,
		`{"origin":"` + testOrigin + `","email":{"host":"smtp.example.org","from":"a@example.org\r\nBcc: b@example.org","port":587}}`,
	} {
		if err := os.WriteFile(f, []byte(invalid), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := OpenDirectory(t.TempDir(), testOrigin, f, nil); err == nil {
			t.Fatal("accepted invalid config")
		}
	}
	if err := os.WriteFile(f, []byte(`{"origin":"`+testOrigin+`"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(f, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenDirectory(t.TempDir(), testOrigin, f, nil); err == nil {
		t.Fatal("public identity config")
	}
}

func TestDirectoryEmailVerification(t *testing.T) {
	d := testDirectory(t)
	now := time.Now()
	d.store.now = func() time.Time { return now }
	d.providers = append(d.providers, "email")
	var code string
	d.send = func(_ context.Context, to, value string) error {
		if to != "person@example.org" || len(value) != 8 {
			t.Error("invalid recipient or verification code")
		}
		code = value
		return nil
	}
	a := testDirectoryBrowser(t, d, "a")
	b := testDirectoryBrowser(t, d, "b")
	start := func(b *directoryBrowser, link bool) map[string]string {
		t.Helper()
		w := b.run("start", map[string]any{"provider": "email", "email": "person@EXAMPLE.org", "link": link}, 200)
		var result struct{ Ticket string }
		if json.Unmarshal(w.Body.Bytes(), &result) != nil || len(result.Ticket) != 43 || strings.Contains(w.Body.String(), code) {
			t.Fatal("invalid email challenge")
		}
		return map[string]string{"ticket": result.Ticket, "code": code}
	}
	a.run("start", map[string]string{"provider": "email", "email": "a@example.org\nx@y"}, 400)
	verify := start(a, false)
	b.run("finish", verify, 400)
	wrong := map[string]string{"ticket": verify["ticket"], "code": "invalid"}
	for range 5 {
		a.run("finish", wrong, 400)
	}
	a.run("finish", verify, 400)
	verify = start(a, false)
	a.run("start", map[string]string{"provider": "email", "email": "person@example.org"}, 429)
	now = now.Add(11 * time.Minute)
	a.run("finish", verify, 400)
	a.login("first-person", true)
	id := a.summary.Person.ID
	verify = start(a, true)
	a.run("finish", verify, 200)
	a.run("finish", verify, 400)
	a.reload()
	if len(a.summary.Methods) != 2 {
		t.Fatal("email not linked")
	}
	b.run("finish", start(b, false), 200)
	b.reload()
	if b.summary.Person.ID != id || b.summary.Method != "email" {
		t.Fatal("linked email created another account")
	}
	now = now.Add(time.Minute)
	c := testDirectoryBrowser(t, d, "c")
	c.login("third-person", true)
	c.run("finish", start(c, true), 409)
	c.reload()
	if len(c.summary.Methods) != 1 {
		t.Fatal("cross-account identity attached")
	}
	a.run("unlink", map[string]string{"provider": "email"}, 200)
	b.reload()
	if b.summary.Session != "" {
		t.Fatal("detached method left active sessions")
	}
	now = now.Add(11 * time.Minute)
	a.run("start", map[string]any{"provider": "email", "email": "person@example.org", "link": true}, 400)
	now = now.Add(maxSession)
	a.reload()
	if a.summary.Person.ID != "" {
		t.Fatal("expired session")
	}
}
