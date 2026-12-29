package team

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/oauth2"
)

func TestConnectedLocalComputer(t *testing.T) {
	host := testDirectory(t)
	host.local = false
	host.grants = map[string]*deviceGrant{}
	server := httptest.NewUnstartedServer(host.Wrap(http.NotFoundHandler()))
	host.origin, _ = url.Parse("https://" + server.Listener.Addr().String())
	server.StartTLS()
	t.Cleanup(server.Close)
	b := testDirectoryBrowser(t, host, "a")
	regular := b.handler
	b.handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Host = host.origin.Host
		r.TLS = &tls.ConnectionState{}
		r.Header.Set("Origin", host.origin.String())
		regular.ServeHTTP(w, r)
	})
	b.login("anna", true)
	h, _, code := testTeam(t)
	host.Attach(h)
	c := b.team(h)
	c.call(t, prefix+"account", map[string]string{"action": "accept", "code": code}, 200, nil)
	b.reload()
	ca := filepath.Join(t.TempDir(), "test-ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	for _, origin := range []string{"http://127.0.0.1:7790", "https://user@server.example", "https://server.example/other", "https://server.example?query"} {
		if _, err := accountServer(accountServerConfig{Origin: origin}); err == nil {
			t.Fatal("unsafe account server")
		}
	}
	p, err := accountServer(accountServerConfig{Origin: server.URL, CAFile: ca})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(t.Context(), oauth2.HTTPClient, p.client)
	auth, err := p.oauth.DeviceAuth(ctx)
	if err != nil || auth.VerificationURI != server.URL+"/coder/console/#connect" || auth.Interval != 3 {
		t.Fatal("device grant initiation")
	}
	approve := map[string]string{"name": "Laptop", "code": auth.UserCode}
	b.run("approve-device", approve, 403, func(r *http.Request) { r.Header.Del("X-Coder-Account") })
	b.run("approve-device", approve, 200)
	b.run("approve-device", approve, 400)
	form := url.Values{"client_id": {deviceClient}, "scope": {deviceScope}, "grant_type": {"urn:ietf:params:oauth:grant-type:device_code"}, "device_code": {auth.DeviceCode}}
	exchange := func(browser bool, status int) *oauth2.Token {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, "POST", p.oauth.Endpoint.TokenURL, strings.NewReader(form.Encode()))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		if browser {
			req.Header.Set("Origin", server.URL)
		}
		resp, err := p.client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != status {
			t.Fatalf("exchange status %d", resp.StatusCode)
		}
		if status != 200 {
			return nil
		}
		var token oauth2.Token
		if json.NewDecoder(resp.Body).Decode(&token) != nil || len(token.AccessToken) != 43 {
			t.Fatal("device token")
		}
		return &token
	}
	exchange(true, 403)
	token := exchange(false, 200)
	exchange(false, 400)
	profile, err := p.deviceRequest(ctx, token, "profile")
	if err != nil || profile.Subject != b.summary.Person.ID || len(profile.Spaces) != 1 || profile.Spaces[0].Name != h.Config.Name {
		t.Fatal("device profile")
	}
	// Neither a cookie with the app token nor an Authorization header can
	// turn this read-only application into a browser or a team login.
	b.run("session", nil, 403, func(r *http.Request) { token.SetAuthHeader(r) })
	w := b.run("session", nil, 200, func(r *http.Request) {
		r.Header.Del("Cookie")
		r.AddCookie(&http.Cookie{Name: host.cookieName(), Value: token.AccessToken})
	})
	if strings.Contains(w.Body.String(), "person") {
		t.Fatal("app token treated as browser credential")
	}
	b.reload()
	if len(b.summary.Devices) != 2 || b.summary.Devices[1].Agent != "Laptop" {
		t.Fatal("missing computer")
	}
	b.run("revoke", map[string]string{"id": b.summary.Devices[1].ID}, 200)
	if _, err = p.deviceRequest(ctx, token, "profile"); err == nil {
		t.Fatal("revoked app token worked")
	}

	// Exercise the actual local polling client and host. No client secret
	// or hosted membership is accepted as a local operator credential.
	local := testDirectory(t)
	local.server = p
	local.providers = []string{"coder"}
	m := testDirectoryBrowser(t, local, "b")
	start := func() map[string]string {
		r := m.run("start", map[string]string{"provider": "coder"}, 200)
		var out map[string]string
		if json.Unmarshal(r.Body.Bytes(), &out) != nil || len(out["ticket"]) != 43 || len(out["code"]) != 9 || len(out) != 3 {
			t.Fatal("unexpected client payload")
		}
		return out
	}
	first := start()
	m.run("cancel", map[string]string{"ticket": first["ticket"]}, 200)
	m.run("finish", map[string]string{"ticket": first["ticket"]}, 400)
	next := start()
	b.run("approve-device", map[string]string{"name": "Desktop", "code": next["code"]}, 200)
	until := time.Now().Add(12 * time.Second)
	for {
		local.mu.Lock()
		ready := local.challenges[next["ticket"]].ready
		local.mu.Unlock()
		if ready {
			break
		}
		if time.Now().After(until) {
			t.Fatal("device sign-in timed out")
		}
		time.Sleep(20 * time.Millisecond)
	}
	finish := map[string]string{"ticket": next["ticket"]}
	m.run("finish", finish, 200)
	m.run("finish", finish, 400)
	m.reload()
	if m.summary.Method != "coder" || m.summary.Person.ID == b.summary.Person.ID || len(m.summary.Spaces) != 0 || m.summary.Linked {
		t.Fatal("host identity leaked into local access")
	}
	raw := m.run("session", nil, 200).Body.String()
	if !strings.Contains(raw, "remote_spaces") || strings.Contains(raw, "access_token") || strings.Contains(raw, b.summary.Person.ID) {
		t.Fatal("incorrect exposed profile")
	}
	m.run("logout", struct{}{}, 200)
	local.workers.Wait()
	b.reload()
	if len(b.summary.Devices) != 1 {
		t.Fatal("local logout left a device session")
	}
}

func TestDeviceEndpointsRequireOptIn(t *testing.T) {
	d := testDirectory(t)
	b := testDirectoryBrowser(t, d, "a")
	b.run("device/authorize", nil, 404)
	b.run("approve-device", struct{}{}, 404)
	b.run("start", map[string]string{"provider": "coder"}, 404)
	file := filepath.Join(t.TempDir(), "identity.json")
	if err := os.WriteFile(file, []byte(`{"origin":"`+testOrigin+`","allow_devices":true}`), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenDirectory(t.TempDir(), testOrigin, file, nil); err == nil {
		t.Fatal("non-HTTPS approval")
	}
}
