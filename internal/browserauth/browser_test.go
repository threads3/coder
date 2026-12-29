package browserauth

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	local = "127.0.0.1:7788"
	token = "fixture-private-operator-credential"
)

type result struct {
	Nonce, Code, Error, Session, Current string
	Device                               Device
	Devices                              []Device
	Presets                              []preset
	ExpiresIn                            int `json:"expires_in"`
}

func run(t *testing.T, s *Server, route, cred string, q request) result {
	t.Helper()
	body, err := json.Marshal(q)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", prefix+route, bytes.NewReader(body))
	r.Host = s.addr
	r.RemoteAddr = "127.0.0.1:3214"
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	r.Header.Set("Origin", "http://"+s.addr)
	r.Header.Set("User-Agent", "Mozilla Chrome/120")
	if cred != "" {
		r.Header.Set("Authorization", cred)
	}
	rr := httptest.NewRecorder()
	s.Wrap(http.NotFoundHandler()).ServeHTTP(rr, r)
	var v result
	if err := json.Unmarshal(rr.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	if rr.Header().Get("Cache-Control") != "no-store" || (rr.Code == 200) != (v.Error == "") || strings.Contains(rr.Body.String(), token) {
		t.Fatal("invalid response or leaked credential")
	}
	return v
}

func identity(t *testing.T) (*ecdsa.PrivateKey, string) {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	b, err := k.PublicKey.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	return k, encoding.EncodeToString(b)
}

func proof(t *testing.T, key *ecdsa.PrivateKey, addr, nonce string) request {
	t.Helper()
	h := sha256.Sum256(signedMessage(addr, nonce))
	r, s, err := ecdsa.Sign(rand.Reader, key, h[:])
	if err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 64)
	r.FillBytes(b[:32])
	s.FillBytes(b[32:])
	return request{Nonce: nonce, Signature: encoding.EncodeToString(b)}
}

func connect(t *testing.T, s *Server, remember bool) (*ecdsa.PrivateKey, result) {
	t.Helper()
	k, pub := identity(t)
	c := run(t, s, "challenge", "", request{Public: pub, Remember: remember})
	if len(c.Code) != 6 || c.Nonce == "" || c.ExpiresIn != int(challengeLife.Seconds()) {
		t.Fatal("no comparison number", c.Error)
	}
	req := proof(t, k, s.addr, c.Nonce)
	out := run(t, s, "verify", "", req)
	if out.Session == "" || out.Device.Remember != remember || out.Device.ID == "" {
		t.Fatal("enrollment failed", out.Error)
	}
	if repeat := run(t, s, "verify", "", req); repeat.Error != "expired_challenge" {
		t.Fatal("proof accepted twice")
	}
	return k, out
}

func allow(context.Context, Approval) bool { return true }

func TestConsentThenRestartAndRevoke(t *testing.T) {
	state := t.TempDir()
	s := New(state, local, token, allow)
	k, first := connect(t, s, true)
	listing := run(t, s, "devices", scheme+first.Session, request{})
	if len(listing.Devices) != 1 || listing.Current != first.Device.ID || listing.Devices[0].Name != "Chrome" {
		t.Fatal("missing device")
	}
	data, err := os.ReadFile(s.path)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(s.path)
	if err != nil || info.Mode().Perm()&0077 != 0 || bytes.Contains(data, []byte(first.Session)) || bytes.Contains(data, []byte(token)) {
		t.Fatal("unsafe registry")
	}
	s.Close()
	s = New(state, local, token, nil)
	defer s.Close()
	if run(t, s, "devices", scheme+first.Session, request{}).Error == "" {
		t.Fatal("session survived restart")
	}
	challenge := run(t, s, "challenge", "", request{ID: first.Device.ID})
	if challenge.Code != "" || challenge.Nonce == "" {
		t.Fatal("expected silent challenge")
	}
	resumed := run(t, s, "verify", "", proof(t, k, s.addr, challenge.Nonce))
	if resumed.Device.ID != first.Device.ID || resumed.Session == "" || resumed.Session == first.Session {
		t.Fatal("reconnect failed")
	}
	signed := proof(t, k, local, run(t, s, "challenge", "", request{ID: first.Device.ID}).Nonce)
	if out := run(t, s, "revoke", scheme+resumed.Session, request{ID: first.Device.ID}); out.Error != "" {
		t.Fatal(out.Error)
	}
	if run(t, s, "devices", scheme+resumed.Session, request{}).Error == "" || run(t, s, "verify", "", signed).Session != "" {
		t.Fatal("revocation left a session or challenge valid")
	}
	fresh := New(state, local, token, nil)
	if run(t, fresh, "challenge", "", request{ID: first.Device.ID}).Error != "not_trusted" {
		t.Fatal("revocation lost after restart")
	}
}

func TestExpiryRotationAndTransientDevice(t *testing.T) {
	state := t.TempDir()
	now := time.Now()
	s := New(state, local, token, allow)
	s.now = func() time.Time { return now }
	defer s.Close()
	_, temporary := connect(t, s, false)
	if _, err := os.Stat(s.path); !os.IsNotExist(err) {
		t.Fatal("temporary grant persisted")
	}
	now = now.Add(3 * time.Second)
	k, saved := connect(t, s, true)
	for _, fresh := range []*Server{New(state, local, token+"-new", allow), New(state, "127.0.0.1:7789", token, allow)} {
		if run(t, fresh, "challenge", "", request{ID: saved.Device.ID}).Error != "not_trusted" {
			t.Fatal("trust crossed service boundary")
		}
	}
	if run(t, New(state, local, token, nil), "challenge", "", request{ID: saved.Device.ID}).Error != "not_trusted" {
		t.Fatal("restoring a rotated credential resurrected an old grant")
	}
	if run(t, New(state, local, token, nil), "challenge", "", request{ID: temporary.Device.ID}).Error != "not_trusted" {
		t.Fatal("temporary key survived restart")
	}
	pending := run(t, s, "challenge", "", request{ID: saved.Device.ID})
	now = now.Add(sessionLife + time.Second)
	if run(t, s, "verify", "", proof(t, k, local, pending.Nonce)).Session != "" || run(t, s, "devices", scheme+saved.Session, request{}).Error == "" {
		t.Fatal("expired session or challenge worked")
	}
	c := run(t, s, "challenge", "", request{ID: saved.Device.ID})
	if run(t, s, "verify", "", proof(t, k, local, c.Nonce)).Session == "" {
		t.Fatal("automatic renewal failed")
	}
	now = now.Add(temporaryLife)
	if run(t, s, "challenge", "", request{ID: temporary.Device.ID}).Error != "not_trusted" {
		t.Fatal("temporary session retained")
	}
	now = now.Add(deviceLife)
	if run(t, s, "challenge", "", request{ID: saved.Device.ID}).Error != "not_trusted" {
		t.Fatal("absolute trust expiry extended by use")
	}
}

func TestRejectAndInvalidProof(t *testing.T) {
	called := 0
	s := New(t.TempDir(), local, token, func(_ context.Context, a Approval) bool {
		called++
		if a.Browser != "Chrome" || !a.Remember || !a.Chinese {
			t.Error("incorrect request")
		}
		return false
	})
	defer s.Close()
	if run(t, s, "challenge", "", request{Public: "bad"}).Error != "invalid_key" {
		t.Fatal("accepted malformed key")
	}
	k, pub := identity(t)
	wrong, _ := identity(t)
	for _, key := range []*ecdsa.PrivateKey{wrong, k} {
		c := run(t, s, "challenge", "", request{Public: pub, Remember: true, Language: "zh-CN"})
		out := run(t, s, "verify", "", proof(t, key, local, c.Nonce))
		if out.Session != "" || (key == k && out.Error != "not_approved") || (key != k && out.Error != "bad_proof") {
			t.Fatal("unexpected verdict", out.Error)
		}
	}
	if called != 1 || len(s.grants) != 0 || len(s.sessions) != 0 {
		t.Fatal("unexpected approval or stored grant")
	}
}

func TestLoopbackOriginAndDispatch(t *testing.T) {
	s := New(t.TempDir(), local, token, allow)
	defer s.Close()
	_, d := connect(t, s, true)
	cred := scheme + d.Session
	requests := 0
	h := s.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if r.Header.Get("Authorization") != "Bearer "+token {
			t.Error("wrong upstream auth")
		}
		w.WriteHeader(204)
	}))
	cases := []func(*http.Request){
		func(r *http.Request) { r.Host = "localhost:7788" },
		func(r *http.Request) { r.Header.Set("Origin", "http://127.0.0.1:9999") },
		func(r *http.Request) { r.Header.Set("Origin", "null") },
		func(r *http.Request) { r.Header.Del("Origin") },
		func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") },
		func(r *http.Request) { r.Header.Set("X-Forwarded-For", "127.0.0.1") },
		func(r *http.Request) { r.RemoteAddr = "192.0.2.1:4321" },
		func(r *http.Request) { r.Header.Add("Authorization", cred) },
	}
	for _, path := range []string{prefix + "devices", "/coder/v1/tasks/intake"} {
		for _, change := range cases {
			r := httptest.NewRequest("POST", path, strings.NewReader("{}"))
			r.Host = local
			r.RemoteAddr = "127.0.0.1:7012"
			r.Header.Set("Authorization", cred)
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Origin", "http://"+local)
			r.Header.Set("Sec-Fetch-Site", "same-origin")
			change(r)
			rr := httptest.NewRecorder()
			h.ServeHTTP(rr, r)
			if rr.Code != 403 {
				t.Fatalf("untrusted request reached %s (%d)", path, rr.Code)
			}
		}
	}
	if requests != 0 {
		t.Fatal("untrusted console made a change")
	}
	for _, auth := range []string{"Bearer " + token, cred, scheme + "expired"} {
		r := httptest.NewRequest("GET", "/coder/v1/tasks", nil)
		r.RemoteAddr = "127.0.0.1:1554"
		r.Host = local
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		r.Header.Set("Authorization", auth)
		rr := httptest.NewRecorder()
		h.ServeHTTP(rr, r)
		if r.Header.Get("Authorization") != auth {
			t.Fatal("credential leaked to request")
		}
		if auth == scheme+"expired" {
			if rr.Code != 401 || rr.Header().Get("X-Coder-Browser-Auth") != "expired" {
				t.Fatal("missing pre-dispatch verdict")
			}
		} else if rr.Code != 204 {
			t.Fatal("compatible method failed")
		}
	}
	if requests != 2 {
		t.Fatal("unexpected dispatch count")
	}
}
func TestTerminalApprovalBoundToRequest(t *testing.T) {
	server := httptest.NewUnstartedServer(nil)
	addr := server.Listener.Addr().String()
	s := New(t.TempDir(), addr, token, nil)
	defer s.Close()
	server.Config.Handler = s.Wrap(http.NotFoundHandler())
	server.Start()
	defer server.Close()
	k, pub := identity(t)
	c := run(t, s, "challenge", "", request{Public: pub, Remember: true})
	for _, params := range []struct {
		secret, nonce string
		remember      bool
	}{{token, c.Nonce, false}, {token + "x", c.Nonce, true}, {token, "b_" + randomID(), true}} {
		if err := Approve(t.Context(), addr, params.secret, params.nonce, params.remember); err == nil {
			t.Fatal("incorrect approval accepted")
		}
	}
	if err := Approve(t.Context(), addr, token, c.Nonce, true); err != nil {
		t.Fatal(err)
	}
	if err := Approve(t.Context(), addr, token, c.Nonce, true); err == nil {
		t.Fatal("approval replay")
	}
	if run(t, s, "verify", "", proof(t, k, addr, c.Nonce)).Session == "" {
		t.Fatal("terminal sign-in failed")
	}
	if err := Approve(t.Context(), "example.invalid:7788", token, c.Nonce, true); err == nil {
		t.Fatal("accepted remote address")
	}
}

func TestRevokeAllStopsOpenReadsAndPendingEnrollment(t *testing.T) {
	started, finish := make(chan struct{}), make(chan struct{})
	s := New(t.TempDir(), local, token, allow)
	defer s.Close()
	_, existing := connect(t, s, true)
	s.promptAfter = time.Time{}
	s.confirm = func(context.Context, Approval) bool { close(started); <-finish; return true }
	k, pub := identity(t)
	nonce := run(t, s, "challenge", "", request{Public: pub, Remember: true}).Nonce
	verify := proof(t, k, local, nonce)
	var wg sync.WaitGroup
	wg.Go(func() {
		if run(t, s, "verify", "", verify).Session != "" {
			t.Error("pending registration survived revocation")
		}
	})
	<-started
	ready, closed := make(chan struct{}), make(chan struct{})
	h := s.Wrap(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(ready)
		<-r.Context().Done()
		close(closed)
	}))
	r := httptest.NewRequest("GET", "/v1/threads/x/entries/stream", nil)
	r.Host = local
	r.RemoteAddr = "127.0.0.1:7899"
	r.Header.Set("Authorization", scheme+existing.Session)
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	wg.Go(func() { h.ServeHTTP(httptest.NewRecorder(), r) })
	select {
	case <-ready:
	case <-time.After(3 * time.Second):
		t.Fatal("stream never reached handler")
	}
	if v := run(t, s, "revoke", "Bearer "+token, request{ID: "all"}); v.Error != "" {
		t.Fatal(v.Error)
	}
	close(finish)
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("stream survived revoke all")
	}
	wg.Wait()
}

func TestFailedRemovalIsVisible(t *testing.T) {
	s := New(t.TempDir(), local, token, allow)
	defer s.Close()
	_, d := connect(t, s, true)
	auth := scheme + d.Session
	s.path = t.TempDir()
	if run(t, s, "revoke", auth, request{ID: d.Device.ID}).Error != "browser_storage_unavailable" {
		t.Fatal("false sign-out success")
	}
	if len(run(t, s, "devices", auth, request{}).Devices) != 1 {
		t.Fatal("failure discarded the session before retry")
	}
}
func TestReleaseOnlyEndsThisTab(t *testing.T) {
	s := New(t.TempDir(), local, token, allow)
	defer s.Close()
	key, one := connect(t, s, true)
	other := run(t, s, "challenge", "", request{ID: one.Device.ID})
	two := run(t, s, "verify", "", proof(t, key, local, other.Nonce))
	if two.Session == "" || two.Session == one.Session {
		t.Fatal("expected a distinct tab session")
	}
	if run(t, s, "release", "Bearer "+token, request{}).Error == "" {
		t.Fatal("only a tab can release its own session")
	}
	if run(t, s, "release", scheme+one.Session, request{}).Error != "" ||
		run(t, s, "devices", scheme+one.Session, request{}).Error == "" ||
		run(t, s, "devices", scheme+two.Session, request{}).Current != one.Device.ID {
		t.Fatal("release affected another tab or retained its session")
	}
	s.promptAfter = time.Time{}
	_, temp := connect(t, s, false)
	if run(t, s, "release", scheme+temp.Session, request{ID: "all"}).Error != "" ||
		run(t, s, "challenge", "", request{ID: temp.Device.ID}).Error != "not_trusted" ||
		len(run(t, s, "devices", scheme+two.Session, request{}).Devices) != 1 {
		t.Fatal("temporary grant outlived its tab or revoked other browsers")
	}
}

func TestClosedServiceCancelsConfirmation(t *testing.T) {
	started := make(chan struct{})
	s := New(t.TempDir(), local, token, func(ctx context.Context, _ Approval) bool {
		close(started)
		<-ctx.Done()
		return true
	})
	k, key := identity(t)
	c := run(t, s, "challenge", "", request{Public: key, Remember: true})
	input := proof(t, k, local, c.Nonce)
	done := make(chan result, 1)
	go func() { done <- run(t, s, "verify", "", input) }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("confirmation never started")
	}
	s.Close()
	select {
	case res := <-done:
		if res.Session != "" || res.Error != "expired_challenge" {
			t.Fatal("confirmation succeeded after service shutdown")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("confirmation still open after shutdown")
	}
}

func TestNoGrantAtSessionCapacity(t *testing.T) {
	var s *Server
	s = New(t.TempDir(), local, token, func(_ context.Context, _ Approval) bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.grants["existing"] = grant{Device: Device{ID: "existing", Expires: time.Now().Add(deviceLife)}}
		for i := range maxSessions {
			ctx, cancel := context.WithCancel(context.Background())
			id := sha256.Sum256([]byte{byte(i), byte(i >> 8)})
			s.sessions[id] = session{"existing", time.Now().Add(sessionLife), ctx, cancel}
		}
		return true
	})
	defer s.Close()
	k, key := identity(t)
	c := run(t, s, "challenge", "", request{Public: key, Remember: true})
	if result := run(t, s, "verify", "", proof(t, k, local, c.Nonce)); result.Error != "browser_busy" || len(s.grants) != 1 {
		t.Fatal("unusable grant created")
	}
	if _, err := os.Stat(s.path); !os.IsNotExist(err) {
		t.Fatal("unusable key persisted")
	}
}
func TestRememberPermissionsOnlyForThisBrowserAndExactScope(t *testing.T) {
	state := t.TempDir()
	s := New(state, local, token, allow)
	k, first := connect(t, s, true)
	user := scheme + first.Session
	repo := t.TempDir()
	commit := strings.Repeat("a", 40)
	for _, p := range []preset{
		{Mode: "yolo"}, {Mode: "invalid"}, {Repo: "relative", Commit: commit, Mode: "auto"}, {Repo: repo, Mode: "auto"},
		{Commit: commit, Mode: "auto"}, {Repo: repo, Commit: "main", Mode: "auto"},
	} {
		if run(t, s, "preset", user, request{Preset: &p}).Error != "invalid_preset" {
			t.Fatal("accepted unsafe preset", p)
		}
	}
	input := request{Preset: &preset{Repo: repo, Commit: commit, Mode: "auto"}}
	// Ordinary API tokens and temporary tabs do not inherit these defaults.
	if run(t, s, "preset", "Bearer "+token, input).Error != "remembered_browser_required" {
		t.Fatal("operator wrote browser settings")
	}
	s.promptAfter = time.Time{}
	_, other := connect(t, s, false)
	if run(t, s, "preset", scheme+other.Session, input).Error != "remembered_browser_required" {
		t.Fatal("temporary tab saved settings")
	}
	out := run(t, s, "preset", user, input)
	if out.Error != "" || len(out.Presets) != 1 || out.Presets[0].ID == "" {
		t.Fatal("save", out.Error)
	}
	if run(t, s, "preset", user, input).Error != "preset_changed" {
		t.Fatal("stale write accepted")
	}
	old := out.Presets[0]
	if len(run(t, s, "devices", scheme+other.Session, request{}).Presets) != 0 {
		t.Fatal("another browser saw a project")
	}
	if len(run(t, s, "preset", user, request{Preset: &preset{Mode: "plan"}}).Presets) != 2 {
		t.Fatal("blank scope not saved")
	}
	s.Close()
	s = New(state, local, token, nil)
	defer s.Close()
	ch := run(t, s, "challenge", "", request{ID: first.Device.ID})
	again := run(t, s, "verify", "", proof(t, k, local, ch.Nonce))
	if len(again.Presets) != 2 || again.Presets[0] != old || again.Presets[1].Repo != "" {
		t.Fatal("preset lost on restart")
	}
	user = scheme + again.Session
	r := httptest.NewRequest("POST", "/coder/v1/tasks/intake", nil)
	r.Host = local
	r.RemoteAddr = "127.0.0.1:3214"
	r.Header.Set("Origin", "http://"+local)
	r.Header.Set("Sec-Fetch-Site", "same-origin")
	r.Header.Set("Authorization", user)
	called := false
	s.Wrap(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		called = true
		matches := func(p preset) bool { return MatchesPreset(r.Context(), p.ID, p.Repo, p.Commit, p.Mode) }
		if !matches(old) || !matches(again.Presets[1]) || matches(preset{old.ID, repo, strings.Repeat("b", 40), "auto"}) ||
			matches(preset{old.ID, repo, commit, "yolo"}) || matches(preset{old.ID, repo + "2", commit, "auto"}) || matches(preset{old.ID, "", "", "auto"}) {
			t.Fatal("approval not scoped")
		}
		p := old
		p.Mode = "ask"
		updated := run(t, s, "preset", user, request{Preset: &p})
		if matches(old) || len(updated.Presets) != 2 || !matches(updated.Presets[0]) {
			t.Fatal("substitution not invalidated")
		}
		if run(t, s, "preset", user, request{ID: old.ID}).Error != "preset_changed" {
			t.Fatal("stale removal accepted")
		}
		if len(run(t, s, "preset", user, request{ID: updated.Presets[0].ID}).Presets) != 1 || matches(updated.Presets[0]) {
			t.Fatal("removal not enforced")
		}
		if run(t, s, "revoke", user, request{ID: first.Device.ID}).Error != "" || matches(again.Presets[1]) {
			t.Fatal("preset survived sign-out")
		}
	})).ServeHTTP(httptest.NewRecorder(), r)
	if !called {
		t.Fatal("authenticated request not dispatched")
	}
}
