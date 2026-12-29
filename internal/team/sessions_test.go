package team

import (
	"encoding/json"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestActivationSavedWhenSessionsFull(t *testing.T) {
	h, _, code := testTeam(t)
	for i := range maxSessions {
		h.sessions[strconv.Itoa(i)] = session{expires: h.now().Add(time.Hour), cancel: func() {}}
	}
	b := clientFor(h, "a")
	credentials := map[string]string{"code": code, "password": testPassword}
	var result struct{ Code string }
	b.call(t, prefix+"activate", credentials, 503, &result)
	if result.Code != "activation_saved" || b.cookie != nil {
		t.Fatal("expected a saved password but no session")
	}
	clear(h.sessions)
	b.call(t, prefix+"activate", credentials, 400, nil)
	b.call(t, prefix+"login", map[string]string{"login": "admin", "password": testPassword}, 200, nil)
	b.session(t)
	if b.me.Login != "admin" || b.tag == "" {
		t.Fatal("the saved password did not work for sign-in")
	}
}

func TestOwnSessions(t *testing.T) {
	h, _, code := testTeam(t)
	owner := clientFor(h, "a")
	owner.activate(t, code)
	me := clientFor(h, "b")
	me.activate(t, owner.invite(t, "reader", Viewer))
	other := clientFor(h, "c")
	third := clientFor(h, "d")
	login := func(b *browser) {
		b.call(t, prefix+"login", map[string]string{"login": "reader", "password": testPassword}, 200, nil)
		b.session(t)
	}
	login(other)
	login(third)
	type result struct{ Devices []signedInDevice }
	list := func(b *browser, n int) []signedInDevice {
		t.Helper()
		var out result
		w := httptest.NewRecorder()
		b.handler.ServeHTTP(w, b.request(prefix+"sessions", nil))
		if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" || json.Unmarshal(w.Body.Bytes(), &out) != nil || len(out.Devices) != n || !out.Devices[0].Current {
			t.Fatal("incorrect list of active sessions")
		}
		for _, client := range []*browser{owner, me, other, third} {
			for _, secret := range []string{client.cookie.Value, client.client, client.tag, digest(client.cookie.Value)} {
				if strings.Contains(w.Body.String(), secret) {
					t.Fatal("authentication data in device list")
				}
			}
		}
		seen := map[string]bool{}
		for i, d := range out.Devices {
			if d.ID == "" || seen[d.ID] || (i == 0) != d.Current || d.Expires-d.SignedIn != int64(maxSession.Seconds()) {
				t.Fatal("invalid session descriptor")
			}
			seen[d.ID] = true
		}
		return out.Devices
	}
	ownID := list(me, 3)[0].ID
	ownerID := list(owner, 1)[0].ID
	otherID := list(other, 3)[0].ID
	_, old, err := h.current(other.request(prefix+"session", nil))
	if err != nil {
		t.Fatal(err)
	}
	route := prefix + "end-sessions"
	for _, id := range []string{ownID, ownerID, "missing"} {
		me.call(t, route, map[string]string{"id": id}, 404, nil)
	}
	me.call(t, route, nil, 400, nil)
	me.call(t, route, struct{}{}, 400, nil)
	me.call(t, route, map[string]any{"id": otherID, "others": true}, 400, nil)
	me.call(t, prefix+"sessions", struct{}{}, 400, nil)
	stale := *me
	stale.tag = ""
	stale.call(t, prefix+"sessions", nil, 401, nil)
	stale.call(t, route, map[string]bool{"others": true}, 401, nil)
	list(me, 3)

	var out result
	me.call(t, route, map[string]string{"id": otherID}, 200, &out)
	if len(out.Devices) != 2 || out.Devices[0].ID != ownID || old.lifetime.Err() == nil {
		t.Fatal("ending a session did not revoke its readers")
	}
	other.call(t, route, map[string]bool{"others": true}, 401, nil)
	list(third, 2)
	login(other)
	list(me, 3)
	me.call(t, route, map[string]bool{"others": true}, 200, &out)
	if len(out.Devices) != 1 || out.Devices[0].ID != ownID {
		t.Fatal("wrong surviving session")
	}
	other.call(t, prefix+"sessions", nil, 401, nil)
	third.call(t, prefix+"sessions", nil, 401, nil)
	list(owner, 1)
	list(me, 1)
	for _, action := range []string{"session.end_other", "session.end_others"} {
		var n int
		if err := h.db.QueryRow("SELECT count(*) FROM audit WHERE action=? AND actor=? AND resource=?", action, me.me.ID, me.me.Login).Scan(&n); err != nil || n != 1 {
			t.Fatal("session change not attributed to account")
		}
	}
}

func TestDeviceLabels(t *testing.T) {
	for ua, want := range map[string]string{
		"untrusted label":                   "",
		"(iPhone) CriOS/0 Safari/0":         "Chrome · iPhone",
		"(Windows) Chrome/0 Safari/0 Edg/0": "Edge · Windows",
		"(Linux; Android) Firefox/0":        "Firefox · Android",
		"(Macintosh) Safari/0":              "Safari · macOS",
	} {
		if sessionLabel(ua) != want {
			t.Errorf("expected %q", want)
		}
	}
}

func TestSessionListPrunesExpiredDevices(t *testing.T) {
	h, _, code := testTeam(t)
	now := time.Now()
	h.now = func() time.Time { return now }
	a, b := clientFor(h, "a"), clientFor(h, "b")
	a.activate(t, code)
	now = now.Add(time.Hour)
	b.call(t, prefix+"login", map[string]string{"login": "admin", "password": testPassword}, 200, nil)
	b.session(t)
	now = now.Add(maxSession - time.Hour)
	var out struct{ Devices []signedInDevice }
	b.call(t, prefix+"sessions", nil, 200, &out)
	if len(out.Devices) != 1 || !out.Devices[0].Current {
		t.Fatal("expired session listed")
	}
}

func TestRecoveryPreview(t *testing.T) {
	h, home, code := testTeam(t)
	b := clientFor(h, "a")
	preview := func(code, purpose string) {
		t.Helper()
		var info map[string]string
		b.call(t, prefix+"invitation", map[string]string{"code": code}, 200, &info)
		if info["purpose"] != purpose || info["login"] != "admin" {
			t.Fatal("wrong link purpose")
		}
	}
	preview(code, "activate")
	b.activate(t, code)
	if err := h.Recover("admin"); err != nil {
		t.Fatal(err)
	}
	reset := ownerCode(t, home)
	preview(reset, "reset")
	b.activate(t, reset)
	b.call(t, prefix+"invitation", map[string]string{"code": reset}, 400, nil)
}
