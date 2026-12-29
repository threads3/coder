package team

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestHostedPublicSite(t *testing.T) {
	const origin = "https://login.example.test"
	h, _, _ := testTeam(t)
	h.Config.Origin = origin
	home := t.TempDir()
	config := filepath.Join(home, "identity.json")
	site := publicSite{
		Name: "Acme Coder", Language: "en", Contact: "help@example.test",
		Description: "Collaborate <script>alert(1)</script>", Privacy: "First line\nSecond line",
		Terms: "Only for team members.",
	}
	write := func(value *publicSite) {
		t.Helper()
		raw, err := json.Marshal(directoryConfig{Origin: origin, PublicSite: value,
			Google: &oauthClient{ClientID: "private-client-id", Secret: "private-client-secret"}})
		if err != nil || os.WriteFile(config, raw, 0600) != nil {
			t.Fatal("write site configuration")
		}
	}
	write(&site)
	if d, err := OpenDirectory(home, origin, config, nil); err == nil {
		d.Close()
		t.Fatal("a personal installation exposed the site")
	}
	for _, bad := range []func(*publicSite){
		func(s *publicSite) { s.Privacy = " " },
		func(s *publicSite) { s.Language = "invalid" },
		func(s *publicSite) { s.Contact = "no mailbox" },
		func(s *publicSite) { s.Terms = "" },
	} {
		copy := site
		bad(&copy)
		write(&copy)
		if d, err := OpenDirectory(home, origin, config, h); err == nil {
			d.Close()
			t.Fatal("incomplete site was accepted")
		}
	}
	serve := func(profile *publicSite) http.Handler {
		t.Helper()
		write(profile)
		d, err := OpenDirectory(home, origin, config, h)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { d.Close() })
		return d.Wrap(http.NotFoundHandler())
	}
	request := func(handler http.Handler, method, path string, want int, headers ...string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, origin+accountPrefix+path, nil)
		r.URL.Host, r.URL.Scheme = "", ""
		for _, name := range headers {
			r.Header.Set(name, "private-value")
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s returned %d, want %d", method, path, w.Code, want)
		}
		return w
	}
	request(serve(nil), "GET", "about", 403)
	handler := serve(&site)
	nonce := regexp.MustCompile(`<style nonce="([A-Za-z0-9_-]+)">`)
	for path, want := range map[string]string{"about": "&lt;script&gt;", "terms": site.Terms, "privacy": site.Privacy} {
		w := request(handler, "GET", path, 200, "Cookie")
		body := w.Body.String()
		style := nonce.FindStringSubmatch(body)
		if !strings.Contains(body, want) || !strings.Contains(body, site.Contact) ||
			strings.Contains(body, "<script>") || strings.Contains(body, "private-") || w.Header().Get("Set-Cookie") != "" ||
			len(style) != 2 || !strings.Contains(w.Header().Get("Content-Security-Policy"), "'nonce-"+style[1]+"'") {
			t.Fatalf("unsafe response for %s", path)
		}
		for _, link := range []string{"about", "privacy", "terms"} {
			if !strings.Contains(body, `href="/coder/account/`+link+`"`) {
				t.Fatal("missing link", link)
			}
		}
	}
	if request(handler, "HEAD", "privacy", 200).Body.Len() != 0 {
		t.Fatal("HEAD returned content")
	}
	request(handler, "GET", "about?next=http", 403)
	request(handler, "GET", "%61bout", 403)
	request(handler, "GET", "about", 403, "Authorization")
	request(handler, "GET", "about", 403, "X-Forwarded-Host")
	request(handler, "POST", "terms", 403)
	request(handler, "GET", "identity.json", 403)
	request(handler, "GET", "session", 403)
	site.Language = "zh-CN"
	if !strings.Contains(request(serve(&site), "GET", "terms", 200).Body.String(), "服务条款") {
		t.Fatal("missing localized navigation")
	}
}
