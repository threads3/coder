package team

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

func TestProfileReverificationAndPasswordReplacement(t *testing.T) {
	d := testDirectory(t)
	now := time.Now()
	d.store.now = func() time.Time { return now }
	a := testDirectoryBrowser(t, d, "a")
	b := testDirectoryBrowser(t, d, "b")
	a.login("alex", true)
	b.login("alex", false)
	id := a.summary.Person.ID
	_, salt, err := d.passwordLogin(t.Context(), "alex", testPassword)
	if err != nil {
		t.Fatal(err)
	}
	a.run("name", map[string]string{"name": "bad\nname"}, 400)
	a.run("name", map[string]string{"name": "Alex"}, 200)
	a.run("device-name", map[string]string{"name": "Office"}, 200)
	b.reload()
	if b.summary.Person.Name != "Alex" {
		t.Fatal("profile not shared")
	}
	w := b.run("session", nil, 200)
	var info struct {
		Devices []directoryDevice
		Fresh   bool
	}
	if json.Unmarshal(w.Body.Bytes(), &info) != nil || len(info.Devices) != 2 || info.Devices[1].Name != "Office" || info.Devices[0].Name != "" || strings.Contains(w.Body.String(), a.client) {
		t.Fatal("unexpected device identity")
	}
	now = now.Add(11 * time.Minute)
	a.run("unlink", map[string]string{"provider": "email"}, 400)
	in := map[string]string{"login": "alex", "current": "invalid"}
	a.run("verify", in, 401)
	in["current"] = testPassword
	a.run("verify", in, 200)
	if json.Unmarshal(a.run("session", nil, 200).Body.Bytes(), &info) != nil || !info.Fresh {
		t.Fatal("fresh proof not recorded")
	}
	in["password"] = testPassword + "-changed"
	a.run("set-password", in, 200)
	if d.passwordCurrent(t.Context(), id, salt) {
		t.Fatal("stale proof still valid")
	}
	b.reload()
	if b.summary.Session != "" {
		t.Fatal("stale device")
	}
	a.reload()
	if a.summary.Person.ID != id {
		t.Fatal("changed person")
	}
	now = now.Add(2 * time.Minute)
	b.run("password", map[string]string{"login": "alex", "password": testPassword}, 401)
	b.run("password", map[string]string{"login": "alex", "password": in["password"]}, 200)
	b.reload()
	if b.summary.Person.ID != id {
		t.Fatal("password login lost account")
	}
}

func TestRevokeOtherAccountDevices(t *testing.T) {
	d := testDirectory(t)
	a := testDirectoryBrowser(t, d, "a")
	b := testDirectoryBrowser(t, d, "b")
	c := testDirectoryBrowser(t, d, "c")
	unrelated := testDirectoryBrowser(t, d, "d")
	a.login("alex", true)
	b.login("alex", false)
	c.login("alex", false)
	unrelated.login("blair", true)
	current, separate := a.summary.Session, unrelated.summary.Session
	in := map[string]string{}
	a.run("revoke-others", in, 403, func(r *http.Request) { r.Header.Set("X-Coder-Account", "stale") })
	a.reload()
	if len(a.summary.Devices) != 3 {
		t.Fatal("stale page ended a session")
	}
	a.run("revoke-others", in, 200)
	a.run("revoke-others", in, 200)
	for _, device := range []*directoryBrowser{a, b, c, unrelated} {
		device.reload()
	}
	if len(a.summary.Devices) != 1 || a.summary.Session != current || unrelated.summary.Session != separate {
		t.Fatal("current or unrelated account affected")
	}
	if b.summary.Session != "" || c.summary.Session != "" {
		t.Fatal("other sessions still valid")
	}
}

func TestDirectoryOwnerActivationAndRecovery(t *testing.T) {
	h, home, code := testTeam(t)
	d := testDirectory(t)
	d.Attach(h)
	a := testDirectoryBrowser(t, d, "a")
	a.login("new-owner", true)
	c := a.team(h)
	c.call(t, prefix+"account", map[string]string{"action": "accept", "code": code}, 200, nil)
	c.session(t)
	if c.me.Role != Admin {
		t.Fatal("initial activation did not grant administrator role")
	}
	file := InvitePath(home, c.me.Login)
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatal("consumed activation link kept")
	}
	if err := h.Recover(c.me.Login); err != nil {
		t.Fatal(err)
	}
	a.reload()
	if len(a.summary.Spaces) != 0 {
		t.Fatal("recovery left a binding")
	}
	link, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	_, code, _ = strings.Cut(strings.TrimSpace(string(link)), "#join=")
	b := testDirectoryBrowser(t, d, "b")
	b.login("someone-else", true)
	b.team(h).call(t, prefix+"account", map[string]string{"action": "accept", "code": code}, 400, nil)
}
