package team

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const testOrigin = "http://127.0.0.1:7790"
const testPassword = "local test passphrase"

func testTeam(t *testing.T) (*Server, string, string) {
	t.Helper()
	home := filepath.Join(t.TempDir(), "team")
	if err := Init(home, Config{Name: "Test", Origin: testOrigin}, "admin"); err != nil {
		t.Fatal(err)
	}
	if !IsHome(home) {
		t.Fatal("team marker missing")
	}
	for _, f := range []string{home, filepath.Join(home, dbName), InvitePath(home, "admin")} {
		if err := managed(f, f == home); err != nil {
			t.Fatal(err)
		}
	}
	s, err := Open(home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	h, err := NewServer(t.Context(), s, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.Close)
	return h, home, ownerCode(t, home)
}

func ownerCode(t *testing.T, home string) string {
	t.Helper()
	b, err := os.ReadFile(InvitePath(home, "admin"))
	if err != nil {
		t.Fatal(err)
	}
	_, code, ok := strings.Cut(strings.TrimSpace(string(b)), "#join=")
	if !ok || len(code) != 43 {
		t.Fatal("missing private invitation")
	}
	return code
}

type browser struct {
	client, tag string
	cookie      *http.Cookie
	me          Account
	handler     http.Handler
}

func clientFor(h *Server, letter string) *browser {
	app := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := Actor(r.Context()); !ok {
			w.WriteHeader(500)
			return
		}
		w.WriteHeader(204)
	})
	return &browser{client: strings.Repeat(letter, 64), handler: h.Wrap(http.NotFoundHandler(), app, func(r *http.Request) Route {
		switch r.URL.Path {
		case "/create":
			return Route{Capability: Create, Action: "task.create"}
		case "/read":
			return Route{Capability: View, Task: "task"}
		case "/write":
			return Route{Capability: Work, Task: "task", Action: "task.revise"}
		case "/decide":
			return Route{Capability: Decide, Task: "task", Action: "task.resume"}
		case "/logs":
			return Route{Capability: Inspect, Task: "task"}
		case "/own":
			return Route{Capability: Own, Task: "task", Action: "task.archive"}
		}
		return Route{}
	})}
}

func (b *browser) request(path string, body any) *http.Request {
	method, data := "GET", ""
	if body != nil {
		method = "POST"
		raw, _ := json.Marshal(body)
		data = string(raw)
	}
	r := httptest.NewRequest(method, path, strings.NewReader(data))
	r.Host = "127.0.0.1:7790"
	r.RemoteAddr = "127.0.0.1:9876"
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	r.Header.Set("Origin", testOrigin)
	r.Header.Set("X-Coder-Client", b.client)
	r.Header.Set("X-Coder-Session", b.tag)
	if b.cookie != nil {
		r.AddCookie(b.cookie)
	}
	return r
}
func (b *browser) call(t *testing.T, path string, body any, status int, out any) {
	t.Helper()
	w := httptest.NewRecorder()
	b.handler.ServeHTTP(w, b.request(path, body))
	if w.Code != status {
		t.Fatalf("%s status %d, want %d", path, w.Code, status)
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("team response is cacheable")
	}
	for _, c := range w.Result().Cookies() {
		if !c.HttpOnly || c.SameSite != http.SameSiteStrictMode || c.Domain != "" || c.Path != "/" {
			t.Fatal("session cookie attributes")
		}
		b.cookie = c
	}
	if out != nil {
		if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
			t.Fatal(err)
		}
	}
}
func (b *browser) session(t *testing.T) {
	t.Helper()
	var result struct {
		User       Account
		Session    string
		Expires    int64
		ServerTime int64 `json:"server_time"`
	}
	b.call(t, prefix+"session", nil, 200, &result)
	if left := result.Expires - result.ServerTime; result.Session != "" && (left <= 0 || left > int64(maxSession.Seconds())) {
		t.Fatalf("unexpected session lifetime %ds", left)
	}
	b.me, b.tag = result.User, result.Session
}
func (b *browser) activate(t *testing.T, code string) {
	t.Helper()
	b.call(t, prefix+"activate", map[string]string{"code": code, "password": testPassword}, 200, nil)
	b.session(t)
	if b.me.ID == "" || b.tag == "" || b.me.Status != "active" {
		t.Fatal("no session after activation")
	}
}
func (b *browser) invite(t *testing.T, login, role string) string {
	t.Helper()
	var response struct{ Invite string }
	b.call(t, prefix+"invite", map[string]string{"login": login, "role": role}, 200, &response)
	if !strings.HasPrefix(response.Invite, testOrigin+"/coder/console/#join=") {
		t.Fatal("incorrect invitation origin")
	}
	return strings.Split(response.Invite, "#join=")[1]
}

func TestAccountLoginLogoutAndRevocation(t *testing.T) {
	h, _, code := testTeam(t)
	b := clientFor(h, "a")
	b.call(t, "/create", struct{}{}, 401, nil)
	b.call(t, prefix+"activate", map[string]string{"code": code, "password": "tiny"}, 400, nil)
	b.activate(t, code)
	if b.me.Role != Admin {
		t.Fatal("missing bootstrap admin")
	}
	b.call(t, prefix+"activate", map[string]string{"code": code, "password": testPassword}, 400, nil)
	b.call(t, prefix+"member", change{b.me.ID, b.me.Revision, "disable", ""}, 409, nil)
	b.call(t, prefix+"member", change{b.me.ID, b.me.Revision, "role", Member}, 409, nil)
	b.call(t, "/no-such-operation", nil, 403, nil)
	b.call(t, "/create", struct{}{}, 204, nil)
	for _, modify := range []func(*http.Request){
		func(r *http.Request) { r.Host = "other.test" },
		func(r *http.Request) { r.Header.Set("X-Forwarded-Host", r.Host) },
		func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "same-site") },
		func(r *http.Request) { r.Header.Set("Authorization", "Bearer invalid") },
		func(r *http.Request) { r.Header.Del("Origin") },
		func(r *http.Request) { r.Header.Add("Origin", testOrigin) },
		func(r *http.Request) { r.Header.Set("Origin", "http://127.0.0.1:7791") },
		func(r *http.Request) { r.Header.Set("X-Coder-Client", strings.Repeat("b", 64)) },
		func(r *http.Request) { r.Header.Del("X-Coder-Session") },
		func(r *http.Request) { r.AddCookie(b.cookie) },
		func(r *http.Request) { r.RemoteAddr = "192.0.2.4:8080" },
	} {
		r := b.request("/create", struct{}{})
		modify(r)
		w := httptest.NewRecorder()
		b.handler.ServeHTTP(w, r)
		if w.Code != 401 && w.Code != 403 {
			t.Fatalf("malformed request got %d", w.Code)
		}
	}
	other := clientFor(h, "b")
	creds := map[string]string{"login": "admin", "password": testPassword}
	other.call(t, prefix+"login", creds, 200, nil)
	other.session(t)
	b.call(t, prefix+"password", map[string]string{"current": testPassword, "password": "a new secret phrase"}, 200, nil)
	b.call(t, "/create", struct{}{}, 401, nil)
	other.call(t, "/create", struct{}{}, 401, nil)
	other.call(t, prefix+"login", creds, 401, nil)
	creds["password"] = "a new secret phrase"
	other.call(t, prefix+"login", creds, 200, nil)
	other.call(t, "/create", struct{}{}, 401, nil) // stale tab
	other.session(t)
	before := *other
	other.call(t, prefix+"logout", struct{}{}, 200, nil)
	before.call(t, "/create", struct{}{}, 401, nil)
	rows, err := h.events(t.Context(), 0)
	if err != nil || len(rows) < 6 {
		t.Fatalf("audit trail: %v", err)
	}
	encoded, _ := json.Marshal(rows)
	for _, secret := range []string{code, testPassword, creds["password"], before.cookie.Value, b.client, b.tag} {
		if strings.Contains(string(encoded), secret) {
			t.Fatal("sensitive data in audit")
		}
	}
}

func TestTaskPermissionsAndLiveChanges(t *testing.T) {
	h, _, code := testTeam(t)
	root, owner, reader, peer := clientFor(h, "a"), clientFor(h, "b"), clientFor(h, "c"), clientFor(h, "d")
	root.activate(t, code)
	owner.activate(t, root.invite(t, "owner", Member))
	peer.activate(t, root.invite(t, "peer", Member))
	reader.activate(t, root.invite(t, "reader", Viewer))
	owner.call(t, prefix+"members", nil, 403, nil)
	peer.call(t, prefix+"events", nil, 403, nil)
	reader.call(t, "/create", struct{}{}, 403, nil)
	ctx := t.Context()
	if err := h.RecordUpload(ctx, owner.me, "file"); err != nil {
		t.Fatal(err)
	}
	if err := h.Reserve(ctx, peer.me, "other", []string{"file"}); !errors.Is(err, errDenied) {
		t.Fatal("cross-account upload")
	}
	if err := h.Reserve(ctx, owner.me, "task", []string{"file"}); err != nil {
		t.Fatal(err)
	}
	if err := h.Reserve(ctx, owner.me, "other", []string{"file"}); !errors.Is(err, errDenied) {
		t.Fatal("upload reuse")
	}
	owner.call(t, "/decide", struct{}{}, 204, nil)
	owner.call(t, "/logs", nil, 204, nil)
	root.call(t, "/read", nil, 404, nil)
	peer.call(t, "/read", nil, 404, nil)
	if all, err := h.Visible(ctx, root.me); err != nil || len(all) != 0 {
		t.Fatal("private task visible")
	}
	owner.call(t, prefix+"share", sharing{"task", 1, Read}, 200, nil)
	owner.call(t, prefix+"share", sharing{"task", 1, Edit}, 409, nil)
	for _, b := range []*browser{reader, peer, root} {
		b.call(t, "/read", nil, 204, nil)
		b.call(t, "/logs", nil, 403, nil)
		b.call(t, "/write", struct{}{}, 403, nil)
		b.call(t, "/decide", struct{}{}, 403, nil)
		b.call(t, prefix+"share", sharing{"task", 2, Edit}, 403, nil)
	}
	owner.call(t, prefix+"share", sharing{"task", 2, Edit}, 200, nil)
	root.call(t, "/decide", struct{}{}, 204, nil)
	peer.call(t, "/decide", struct{}{}, 403, nil)
	peer.call(t, "/write", struct{}{}, 204, nil)
	reader.call(t, "/write", struct{}{}, 403, nil)
	root.call(t, "/own", struct{}{}, 403, nil)
	read := follow(t, h, peer)
	owner.call(t, prefix+"share", sharing{"task", 3, Private}, 200, nil)
	read()
	peer.call(t, "/read", nil, 404, nil)
	owner.call(t, prefix+"share", sharing{"task", 4, Edit}, 200, nil)
	read = follow(t, h, peer)
	root.call(t, prefix+"member", change{peer.me.ID, peer.me.Revision, "role", Viewer}, 200, nil)
	read()
	peer.call(t, "/read", nil, 401, nil)
	root.call(t, prefix+"member", change{peer.me.ID, peer.me.Revision, "role", Admin}, 409, nil)
	peer.call(t, prefix+"login", map[string]string{"login": "peer", "password": testPassword}, 200, nil)
	peer.session(t)
	peer.call(t, "/write", struct{}{}, 403, nil)
	root.call(t, prefix+"member", change{peer.me.ID, peer.me.Revision, "disable", ""}, 200, nil)
	peer.call(t, prefix+"login", map[string]string{"login": "peer", "password": testPassword}, 401, nil)
}

// Exercise the actual cancellation path used by both thread and reply streams.
func follow(t *testing.T, h *Server, b *browser) func() {
	t.Helper()
	started, done := make(chan struct{}), make(chan struct{})
	handler := h.Wrap(http.NotFoundHandler(), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
	}), func(*http.Request) Route { return Route{Capability: View, Task: "task"} })
	request := b.request("/stream", nil)
	go func() { defer close(done); handler.ServeHTTP(httptest.NewRecorder(), request) }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("stream did not start")
	}
	return func() {
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("stream not revoked")
		}
	}
}

func TestTimeLimitsAndOfflineRecovery(t *testing.T) {
	h, home, code := testTeam(t)
	root := clientFor(h, "a")
	root.activate(t, code)
	invite := root.invite(t, "pending", Viewer)
	now := time.Now()
	h.now = func() time.Time { return now }
	now = now.Add(maxSession)
	root.call(t, "/create", struct{}{}, 401, nil)
	now = now.Add(inviteLife)
	root.call(t, prefix+"activate", map[string]string{"code": invite, "password": testPassword}, 400, nil)
	if err := h.Recover("admin"); err != nil {
		t.Fatal(err)
	}
	root.activate(t, ownerCode(t, home))
	for range maxAttempts {
		root.call(t, prefix+"login", map[string]string{"login": "bad!", "password": "x"}, 401, nil)
	}
	root.call(t, prefix+"login", map[string]string{"login": "bad!", "password": "x"}, 429, nil)
	if err := Init(home, h.Config, "admin"); err == nil {
		t.Fatal("cannot initialize over team state")
	}
	for _, origin := range []string{"http://localhost:7790", "http://0.0.0.0:7790", "http://example.org", "https://example.org/", "https://u@example.org", "https://EXAMPLE.org", "https://example.org:443"} {
		if (Config{Name: "Test", Origin: origin}).Validate() == nil {
			t.Errorf("accepted %s", origin)
		}
	}
}

func TestConcurrentLastAdmin(t *testing.T) {
	h, _, code := testTeam(t)
	a, b := clientFor(h, "a"), clientFor(h, "b")
	a.activate(t, code)
	b.activate(t, a.invite(t, "second", Admin))
	results := make(chan error, 2)
	for _, me := range []Account{a.me, b.me} {
		go func(ctx context.Context) {
			_, err := h.change(ctx, me, change{me.ID, me.Revision, "role", Member})
			results <- err
		}(t.Context())
	}
	first, second := <-results, <-results
	if (first == nil) == (second == nil) || !errors.Is(errors.Join(first, second), errLast) {
		t.Fatalf("concurrent admin changes: %v / %v", first, second)
	}
}
func TestOfflineRecoveryCannotBeClaimedByAnotherAdministrator(t *testing.T) {
	h, home, code := testTeam(t)
	admin, member := clientFor(h, "a"), clientFor(h, "b")
	admin.activate(t, code)
	if _, err := os.Stat(InvitePath(home, "admin")); !os.IsNotExist(err) {
		t.Fatal("consumed bootstrap file remains")
	}
	member.activate(t, admin.invite(t, "member", Member))
	id := member.me.ID
	if err := h.Reserve(t.Context(), member.me, "mine", nil); err != nil {
		t.Fatal(err)
	}
	if h.Recover("../member") == nil || h.Recover("unknown") == nil {
		t.Fatal("invalid recovery")
	}
	if err := h.Recover("member"); err != nil {
		t.Fatal(err)
	}
	member.call(t, "/create", struct{}{}, 401, nil)
	member.call(t, prefix+"login", map[string]string{"login": "member", "password": testPassword}, 401, nil)
	f := InvitePath(home, "member")
	link, err := os.ReadFile(f)
	if err != nil {
		t.Fatal(err)
	}
	_, first, _ := strings.Cut(strings.TrimSpace(string(link)), "#join=")
	for _, op := range []string{"renew", "cancel", "role", "enable"} {
		admin.call(t, prefix+"member", change{id, member.me.Revision + 1, op, Admin}, 400, nil)
	}
	if err := h.Recover("member"); err != nil {
		t.Fatal(err)
	}
	member.call(t, prefix+"invitation", map[string]string{"code": first}, 400, nil)
	link, err = os.ReadFile(f)
	if err != nil {
		t.Fatal(err)
	}
	_, second, _ := strings.Cut(strings.TrimSpace(string(link)), "#join=")
	member.activate(t, second)
	if member.me.ID != id || member.me.Role != Member {
		t.Fatal("recovery changed identity or role")
	}
	visible, err := h.Visible(t.Context(), member.me)
	if err != nil || !visible["mine"].Manage {
		t.Fatal("lost private work after recovery")
	}
	if _, err := os.Stat(f); !os.IsNotExist(err) {
		t.Fatal("consumed recovery link remains")
	}
}
