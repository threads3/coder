package team

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
)

// Exercise the standard discovery, TLS, code exchange, JWKS and ID token
// verifier with an isolated provider. Only the provider is a fixture.
func TestOIDCLoginAndMembership(t *testing.T) {
	h, _, invite := testTeam(t)
	root := clientFor(h, "a")
	root.activate(t, invite)
	b := clientFor(h, "b")
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, (&jose.SignerOptions{}).WithHeader("kid", "local"))
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	states := map[string]url.Values{}
	var issuer string
	idp := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/.well-known/openid-configuration":
			respond(w, 200, map[string]any{"issuer": issuer, "authorization_endpoint": issuer + "/authorize", "token_endpoint": issuer + "/token",
				"jwks_uri": issuer + "/keys", "id_token_signing_alg_values_supported": []string{"RS256"}})
		case "/keys":
			respond(w, 200, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "local", Algorithm: "RS256", Use: "sig"}}})
		case "/token":
			id, secret, ok := r.BasicAuth()
			code := r.FormValue("code")
			q := states[code]
			callback := testOrigin + prefix + "callback"
			if strings.HasPrefix(code, "directory-") {
				callback = testOrigin + accountPrefix + "callback/sso"
			}
			delete(states, code)
			if !ok || id != "team-client" || secret != "test-only" || r.Method != "POST" || q == nil ||
				r.FormValue("redirect_uri") != callback || digest(r.FormValue("code_verifier")) != q.Get("code_challenge") {
				t.Error("incorrect client authentication, redirect or PKCE")
				w.WriteHeader(400)
				return
			}
			claims := map[string]any{"iss": issuer, "aud": "team-client", "sub": "unique-42", "name": "admin", "email": "admin@example.org",
				"nonce": q.Get("nonce"), "iat": time.Now().Unix(), "exp": time.Now().Add(time.Minute).Unix()}
			switch code {
			case "nonce":
				claims["nonce"] = "wrong"
			case "aud":
				claims["aud"] = "someone-else"
			case "azp":
				claims["azp"] = "other"
			case "multi":
				claims["aud"] = []string{"team-client", "other"}
			case "exp":
				claims["exp"] = time.Now().Add(-time.Minute).Unix()
			case "iss":
				claims["iss"] = "https://elsewhere.example"
			case "iat":
				claims["iat"] = time.Now().Add(-time.Hour).Unix()
			case "sub":
				claims["sub"] = ""
			case "second":
				claims["sub"] = "another-identity"
			}
			raw, _ := json.Marshal(claims)
			signature, err := signer.Sign(raw)
			if err != nil {
				t.Error(err)
				return
			}
			signed, err := signature.CompactSerialize()
			if err != nil {
				t.Error(err)
				return
			}
			if code == "bad-signature" {
				signed += "AAA"
			}
			respond(w, 200, map[string]any{"access_token": "test-access", "token_type": "Bearer", "id_token": signed})
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(idp.Close)
	mu.Lock()
	issuer = idp.URL
	mu.Unlock()
	dir := t.TempDir()
	ca := filepath.Join(dir, "issuer.pem")
	if err = os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: idp.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "oidc.json")
	configure := func(cfg providerConfig) {
		t.Helper()
		data, err := json.Marshal(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(file, data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := providerConfig{Issuer: issuer, ClientID: "team-client", Secret: "test-only", CAFile: "relative.pem"}
	configure(cfg)
	if _, err := newProvider(t.Context(), testOrigin, file); err == nil {
		t.Fatal("relative trust bundle accepted")
	}
	cfg.CAFile = ca
	configure(cfg)
	h.singleSignOn, err = newProvider(t.Context(), testOrigin, file)
	if err != nil {
		t.Fatal(err)
	}
	h.issuer = issuer
	b.call(t, prefix+"sso", map[string]string{"task_id": "https://elsewhere.invalid"}, 400, nil)
	const linked = "task-123456781234567812345678"
	if err = h.Reserve(t.Context(), root.me, linked, nil); err != nil {
		t.Fatal(err)
	}
	start := func(code string) *http.Request {
		t.Helper()
		w := httptest.NewRecorder()
		b.handler.ServeHTTP(w, b.request(prefix+"sso", map[string]string{"task_id": linked}))
		var auth struct{ URL string }
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &auth) != nil {
			t.Fatalf("start: %d", w.Code)
		}
		u, err := url.Parse(auth.URL)
		if err != nil {
			t.Fatal(err)
		}
		q := u.Query()
		if q.Get("redirect_uri") != testOrigin+prefix+"callback" || q.Get("response_type") != "code" || q.Get("nonce") == "" ||
			q.Get("state") == "" || q.Get("code_challenge_method") != "S256" || len(q.Get("code_challenge")) != 43 || q.Has("client_secret") || strings.Contains(auth.URL, linked) {
			t.Fatal("bad authorization parameters")
		}
		mu.Lock()
		states[code] = q
		mu.Unlock()
		r := b.request(prefix+"callback?state="+q.Get("state")+"&code="+code, nil)
		r.Header.Del("X-Coder-Client")
		r.Header.Del("Origin")
		r.Header.Set("Sec-Fetch-Site", "cross-site")
		cookies := w.Result().Cookies()
		if len(cookies) != 1 || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteLaxMode {
			t.Fatal("missing flow binding")
		}
		r.AddCookie(cookies[0])
		return r
	}
	callback := func(r *http.Request, flag string) {
		t.Helper()
		w := httptest.NewRecorder()
		b.handler.ServeHTTP(w, r)
		if w.Code != 303 || w.Header().Get("Location") != "/coder/console/"+flag {
			t.Fatalf("callback %s status %d, redirect %q", r.URL.Query().Get("code"), w.Code, w.Header().Get("Location"))
		}
		wantSession := flag == "" || flag == "#tasks/"+linked
		issued := false
		for _, cookie := range w.Result().Cookies() {
			if cookie.Name == h.cookieName() {
				if issued || cookie.Value == "" {
					t.Fatal("invalid session cookie")
				}
				issued = true
				b.cookie = cookie
			}
		}
		if issued != wantSession {
			t.Fatalf("session issued for %q = %t, want %t", flag, issued, wantSession)
		}
	}
	for _, code := range []string{"nonce", "aud", "azp", "multi", "exp", "iss", "iat", "sub", "bad-signature"} {
		callback(start(code), "#sso=failed")
	}
	r := start("wrong-browser")
	r.Header.Del("Cookie")
	callback(r, "#sso=failed")
	r = start("wrong-issuer")
	r.URL.RawQuery += "&iss=" + url.QueryEscape("https://other.example")
	callback(r, "#sso=failed")
	r = start("first")
	callback(r, "#sso=pending")
	callback(r, "#sso=failed")
	callback(start("retry"), "#sso=pending")
	b.session(t)
	users, err := h.members(t.Context())
	if b.me.ID != "" || err != nil || len(users) != 2 || users[0].Status != "pending" || users[0].Login == root.me.Login || users[0].Subject != "unique-42" {
		t.Fatal("SSO account incorrectly linked or auto-approved")
	}
	pending := users[0]
	d, err := OpenDirectory(t.TempDir(), testOrigin, "", h)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	acct := testDirectoryBrowser(t, d, "c")
	signIn := func(code string) {
		t.Helper()
		w := acct.run("start", map[string]string{"provider": "sso"}, 200)
		var info struct{ Ticket, URL string }
		if json.Unmarshal(w.Body.Bytes(), &info) != nil {
			t.Fatal("account SSO challenge")
		}
		u, err := url.Parse(info.URL)
		if err != nil || u.Query().Get("redirect_uri") != testOrigin+accountPrefix+"callback/sso" {
			t.Fatal("account callback URL")
		}
		mu.Lock()
		states[code] = u.Query()
		mu.Unlock()
		acct.run("callback/sso?state="+u.Query().Get("state")+"&code="+code, nil, 303, func(r *http.Request) {
			r.Header.Del("Origin")
			r.Header.Set("Sec-Fetch-Site", "cross-site")
			r.AddCookie(w.Result().Cookies()[0])
		})
		acct.run("finish", map[string]string{"ticket": info.Ticket}, 200)
		acct.reload()
	}
	signIn("directory-pending")
	if acct.summary.Method != "sso" || len(acct.summary.Spaces) != 1 || acct.summary.Spaces[0].Status != "pending" {
		t.Fatal("account skipped SSO approval")
	}
	personID := acct.summary.Person.ID
	space := acct.team(h)
	open := map[string]string{"action": "open"}
	space.call(t, prefix+"account", open, 403, nil)
	root.call(t, prefix+"member", change{pending.ID, pending.Revision, "approve", Member}, 200, nil)
	space.call(t, prefix+"account", open, 200, nil)
	space.session(t)
	if space.me.ID != pending.ID || space.me.Role != Member {
		t.Fatal("account did not reuse the approved enterprise member")
	}
	acct.run("logout", struct{}{}, 200)
	acct.reload()
	space.session(t)
	if space.me.ID != "" {
		t.Fatal("SSO team kept a session after sign-out")
	}
	callback(start("approved"), "")
	b.session(t)
	if b.me.ID != pending.ID || b.me.Role != Member || b.me.Issuer != issuer {
		t.Fatal("approved SSO session")
	}
	b.call(t, prefix+"logout", struct{}{}, 200, nil)
	root.call(t, prefix+"share", sharing{linked, 1, Read}, 200, nil)
	callback(start("linked"), "#tasks/"+linked)
	b.session(t)
	b.call(t, prefix+"logout", struct{}{}, 200, nil)
	callback(start("second"), "#sso=pending")
	cfg.Only = true
	configure(cfg)
	if server, err := NewServer(t.Context(), h.Store, file); err == nil {
		server.Close()
		t.Fatal("SSO-only startup without an administrator")
	}
	if !errors.Is(h.hasAdmin(t.Context(), h.db), errLast) {
		t.Fatal("unusable administrator in SSO-only mode")
	}
	root.call(t, prefix+"login", map[string]string{"login": "admin", "password": testPassword}, 403, nil)
	h.onlySSO = false
	root.call(t, prefix+"member", change{b.me.ID, b.me.Revision, "disable", ""}, 200, nil)
	callback(start("disabled"), "#sso=failed")
	signIn("directory-disabled")
	if acct.summary.Person.ID != personID || len(acct.summary.Spaces) != 0 {
		t.Fatal("disabled team affected the wrong account")
	}
	space.call(t, prefix+"account", open, 403, nil)
	rows, _ := h.events(t.Context(), 0)
	raw, _ := json.Marshal(rows)
	for _, secret := range []string{"test-only", "unique-42", "test-access", "admin@example.org"} {
		if strings.Contains(string(raw), secret) {
			t.Error("sensitive SSO details in audit")
		}
	}
}
