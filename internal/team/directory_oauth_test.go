package team

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-jose/go-jose/v4"
)

// Keep the production authorization endpoints and token formats intact.
// Only route outbound requests into the test provider.
type localIDP struct {
	t      *testing.T
	target *url.URL
	http.RoundTripper
}

func (p localIDP) RoundTrip(r *http.Request) (*http.Response, error) {
	p.t.Helper()
	switch r.URL.Host {
	case "github.com", "api.github.com", "oauth2.googleapis.com", "www.googleapis.com":
	default:
		p.t.Fatal("unexpected provider endpoint")
	}
	q := r.Clone(r.Context())
	q.URL.Host = p.target.Host
	return p.RoundTripper.RoundTrip(q)
}

func TestAccountProviderLoginAndLink(t *testing.T) {
	d := testDirectory(t)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: key}, (&jose.SignerOptions{}).WithHeader("kid", "test"))
	if err != nil {
		t.Fatal(err)
	}
	auth := map[string]url.Values{}
	var mu sync.Mutex
	userRequests := 0
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/oauth2/v3/certs":
			respond(w, 200, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "test", Algorithm: "RS256", Use: "sig"}}})
		case "/user":
			if r.Header.Get("Authorization") != "Bearer github-private" {
				t.Error("incorrect github token")
			}
			userRequests++
			respond(w, 200, map[string]any{"login": "alice", "id": 123456, "email": "other@example.org", "private_repos": 9})
		case "/token", "/login/oauth/access_token":
			code := r.FormValue("code")
			q := auth[code]
			delete(auth, code)
			if r.Method != "POST" || r.FormValue("client_id") != "app" || r.FormValue("client_secret") != "secret-private" ||
				r.FormValue("redirect_uri") != q.Get("redirect_uri") || digest(r.FormValue("code_verifier")) != q.Get("code_challenge") {
				t.Error("missing PKCE, secret or callback binding")
				http.Error(w, "test-only", 400)
				return
			}
			if r.URL.Path != "/token" {
				scope := ""
				if code == "broad" {
					scope = "repo"
				}
				w.Header().Set("Content-Type", "application/x-www-form-urlencoded")
				io.WriteString(w, "access_token=github-private&token_type=bearer&scope="+scope)
				return
			}
			claims := map[string]any{"iss": "https://accounts.google.com", "sub": "stable-123", "aud": "app", "nonce": q.Get("nonce"),
				"name": "Alice", "email": "other@example.org", "iat": time.Now().Unix(), "exp": time.Now().Add(time.Minute).Unix()}
			if code == "nonce" {
				claims["nonce"] = "wrong"
			}
			if code == "audience" {
				claims["aud"] = "another-app"
			}
			raw, _ := json.Marshal(claims)
			signature, e := signer.Sign(raw)
			if e != nil {
				t.Error(e)
				return
			}
			signed, _ := signature.CompactSerialize()
			respond(w, 200, map[string]any{"access_token": "google-private", "token_type": "Bearer", "id_token": signed})
		default:
			t.Error("unexpected path")
		}
	}))
	defer srv.Close()
	target, _ := url.Parse(srv.URL)
	for _, kind := range []string{"google", "github"} {
		provider, e := accountProvider(testOrigin, kind, oauthClient{"app", "secret-private"}, localIDP{t, target, srv.Client().Transport})
		if e != nil {
			t.Fatal(e)
		}
		d.oauth[kind] = provider
		d.providers = append(d.providers, kind)
	}
	a := testDirectoryBrowser(t, d, "a")
	begin := func(b *directoryBrowser, kind, code string, link bool) map[string]string {
		t.Helper()
		external := code == "native"
		w := b.run("start", map[string]any{"provider": kind, "link": link, "external": external}, 200)
		var result struct{ Ticket, URL string }
		if json.Unmarshal(w.Body.Bytes(), &result) != nil {
			t.Fatal("authorization URL")
		}
		u, err := url.Parse(result.URL)
		if err != nil {
			t.Fatal(err)
		}
		if external {
			if !strings.HasPrefix(result.URL, testOrigin+accountPrefix+"external/") || strings.Contains(result.URL, result.Ticket) || len(w.Result().Cookies()) != 0 {
				t.Fatal("insecure external launch")
			}
			launch := strings.TrimPrefix(u.Path, accountPrefix)
			w = b.run(launch, nil, 303)
			b.run(launch, nil, 400)
			u, err = url.Parse(w.Header().Get("Location"))
			if err != nil {
				t.Fatal("invalid launch")
			}
		}
		q := u.Query()
		if q.Get("redirect_uri") != testOrigin+accountPrefix+"callback/"+kind || len(q.Get("state")) != 43 || q.Get("code_challenge_method") != "S256" ||
			kind == "github" && q.Get("scope") != "" || kind == "google" && q.Get("nonce") == "" || strings.Contains(result.URL, "secret-private") || strings.Contains(result.URL, result.Ticket) {
			t.Fatal("unsafe authorization URL")
		}
		verify := map[string]string{"ticket": result.Ticket}
		if external {
			b.run("finish", verify, 400)
		} else {
			b.run("finish", verify, 202)
		}
		mu.Lock()
		auth[code] = q
		mu.Unlock()
		path := "callback/" + kind + "?state=" + q.Get("state") + "&code=" + code
		proof := w.Result().Cookies()[0]
		if proof.SameSite != http.SameSiteLaxMode || !proof.HttpOnly {
			t.Fatal("missing proof")
		}
		withProof := func(r *http.Request) {
			r.Header.Del("Origin")
			r.Header.Set("Sec-Fetch-Site", "cross-site")
			r.AddCookie(proof)
		}
		b.run(path, nil, 403)
		other := "google"
		if kind == "google" {
			other = "github"
		}
		b.run(strings.Replace(path, kind, other, 1), nil, 403, withProof)
		if external {
			resp := b.run(path, nil, 200, withProof)
			capture := regexp.MustCompile(`<code>([0-9]{8})</code>`).FindStringSubmatch(resp.Body.String())
			if len(capture) != 2 || strings.Contains(resp.Body.String(), result.Ticket) {
				t.Fatal("missing one-time code")
			}
			b.run(path, nil, 403, withProof)
			b.run("finish", map[string]string{"ticket": result.Ticket, "code": "wrong"}, 400)
			verify["code"] = capture[1]
			return verify
		}
		resp := b.run(path, nil, 303, withProof)
		if resp.Header().Get("Location") != accountPrefix+"return" || strings.Contains(resp.Body.String(), "private") {
			t.Fatal("callback leaked data")
		}
		b.run(path, nil, 403, withProof)
		return verify
	}
	for _, bad := range []string{"nonce", "audience"} {
		a.run("finish", begin(a, "google", bad, false), 400)
	}
	a.run("finish", begin(a, "github", "broad", false), 400)
	mu.Lock()
	if userRequests != 0 {
		t.Error("used an excessive grant")
	}
	mu.Unlock()
	verify := begin(a, "google", "login", false)
	b := testDirectoryBrowser(t, d, "b")
	b.run("finish", verify, 400)
	a.run("finish", verify, 200)
	a.run("finish", verify, 400)
	a.reload()
	id := a.summary.Person.ID
	if len(id) != 22 || a.summary.Method != "google" {
		t.Fatal("google sign-in failed")
	}
	// A pending link cannot be finished after signing out or by a new session.
	expired := begin(a, "github", "abandoned", true)
	a.run("logout", struct{}{}, 200)
	a.reload()
	a.run("finish", expired, 400)
	a.run("finish", begin(a, "google", "again", false), 200)
	a.reload()
	a.run("finish", begin(a, "github", "link", true), 200)
	a.reload()
	if len(a.summary.Methods) != 2 {
		t.Fatal("missing link")
	}
	b.run("finish", begin(b, "github", "login", false), 200)
	b.reload()
	if b.summary.Person.ID != id || b.summary.Method != "github" {
		t.Fatal("linked user did not survive provider change")
	}
	c := testDirectoryBrowser(t, d, "c")
	native := begin(c, "google", "native", false)
	a.run("finish", native, 400)
	c.run("finish", native, 200)
	c.run("finish", native, 400)
	c.reload()
	if c.summary.Person.ID != id || c.summary.Method != "google" {
		t.Fatal("external sign-in")
	}
	for _, s := range []string{"google-private", "github-private", "secret-private", "other@example.org", "stable-123"} {
		if strings.Contains(b.run("session", nil, 200).Body.String(), s) {
			t.Error("sensitive provider field in UI")
		}
	}
}
