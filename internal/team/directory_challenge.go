package team

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

var (
	errRecent   = errors.New("recent_login_required")
	errCode     = errors.New("invalid_code")
	errProvider = errors.New("provider_unavailable")
	errAuth     = errors.New("verification_failed")
)

type oauthClient struct {
	ClientID string `json:"client_id"`
	Secret   string `json:"client_secret"`
}

func accountProvider(origin, kind string, c oauthClient, transport http.RoundTripper) (*provider, error) {
	if strings.TrimSpace(c.ClientID) == "" || strings.TrimSpace(c.Secret) == "" {
		return nil, errors.New("missing OAuth client ID or secret")
	}
	p := &provider{client: &http.Client{Transport: transport, Timeout: 12 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	p.oauth = oauth2.Config{ClientID: c.ClientID, ClientSecret: c.Secret, RedirectURL: origin + accountPrefix + "callback/" + kind}
	switch kind {
	case "google":
		// Fixed endpoints avoid a discovery request when starting offline.
		p.issuer = "https://accounts.google.com"
		p.oauth.Endpoint = oauth2.Endpoint{AuthURL: "https://accounts.google.com/o/oauth2/v2/auth", TokenURL: "https://oauth2.googleapis.com/token", AuthStyle: oauth2.AuthStyleInParams}
		p.oauth.Scopes = []string{oidc.ScopeOpenID, "profile"}
		keys := oidc.NewRemoteKeySet(oidc.ClientContext(context.Background(), p.client), "https://www.googleapis.com/oauth2/v3/certs")
		p.verifier = oidc.NewVerifier(p.issuer, keys, &oidc.Config{ClientID: c.ClientID})
	case "github":
		p.issuer = "https://github.com"
		p.oauth.Endpoint = oauth2.Endpoint{AuthURL: p.issuer + "/login/oauth/authorize", TokenURL: p.issuer + "/login/oauth/access_token", AuthStyle: oauth2.AuthStyleInParams}
		// An empty scope on a dedicated OAuth app requests public identity.
	default:
		return nil, errInvalid
	}
	return p, nil
}

func githubIdentity(ctx context.Context, p *provider, f flow, code string) (string, string, error) {
	token, err := p.oauth.Exchange(context.WithValue(ctx, oauth2.HTTPClient, p.client), code, oauth2.VerifierOption(f.verifier))
	if err != nil || !token.Valid() || !strings.EqualFold(token.Type(), "bearer") {
		return "", "", errAuth
	}
	// Reusing a broader OAuth app may return its earlier grants. Never use
	// a repository-capable token for sign-in, even for a profile lookup.
	if scope := token.Extra("scope"); scope != nil && scope != "" && scope != "read:user" {
		return "", "", errAuth
	}
	req, err := http.NewRequestWithContext(ctx, "GET", "https://api.github.com/user", nil)
	if err != nil {
		return "", "", errAuth
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	token.SetAuthHeader(req)
	res, err := p.client.Do(req)
	if err != nil {
		return "", "", errAuth
	}
	defer res.Body.Close()
	var user struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
	}
	dec := json.NewDecoder(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode != 200 || dec.Decode(&user) != nil || dec.Decode(new(any)) != io.EOF || user.ID <= 0 || !label(user.Login) {
		return "", "", errAuth
	}
	return strconv.FormatInt(user.ID, 10), "@" + user.Login, nil
}

// State goes to the provider. A different ticket stays in the initiating
// tab's memory. Only that tab can finish the operation, including linking.
type challenge struct {
	flow
	kind, state, address, hash string
	external, verify           bool
	launch, authorize          string
	link                       *accountSession
	tries                      int
	ready, failed              bool
	result                     credential
	remote                     *deviceLink
}

func (d *Directory) start(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Provider string `json:"provider"`
		Link     bool   `json:"link"`
		External bool   `json:"external"`
		Verify   bool   `json:"verify"`
		Email    string `json:"email"`
	}
	if !parse(w, r, &in) {
		return nil
	}
	kind := in.Provider
	p := d.oauth[kind]
	mail := kind == "email" && d.send != nil
	remote := kind == "coder" && d.server != nil
	if !mail && !remote && p == nil {
		return errAbsent
	}
	key := ""
	code := ""
	c := &challenge{kind: kind, flow: flow{browser: client(r), until: d.store.now().Add(5 * time.Minute)}}
	if mail {
		address := strings.TrimSpace(in.Email)
		if !validMailbox(address) {
			return errInvalid
		}
		// Do not collapse a provider's case-sensitive local part or aliases.
		local, domain, _ := strings.Cut(address, "@")
		c.address = local + "@" + strings.ToLower(domain)
		key = "mail/" + strings.ToLower(c.address)
		n, err := rand.Int(rand.Reader, big.NewInt(100000000))
		if err != nil {
			return errProvider
		}
		code = fmt.Sprintf("%08d", n)
		c.hash = digest(code)
		c.tries = 5
		c.until = d.store.now().Add(10 * time.Minute)
	}
	if !d.allow(r, key, 2) {
		return errSlow
	}
	ticket, proof := opaque(32), opaque(32)
	out := map[string]string{"ticket": ticket}
	if !mail && !remote {
		c.proof = digest(proof)
		c.state, c.nonce, c.verifier = opaque(32), opaque(32), oauth2.GenerateVerifier()
		opts := []oauth2.AuthCodeOption{oauth2.S256ChallengeOption(c.verifier)}
		if kind != "github" {
			opts = append(opts, oidc.Nonce(c.nonce))
		}
		if kind == "google" {
			opts = append(opts, oauth2.SetAuthURLParam("prompt", "select_account"))
		}
		out["url"] = p.oauth.AuthCodeURL(c.state, opts...)
		if in.External {
			c.external = true
			c.launch, c.authorize = opaque(32), out["url"]
			out["url"] = d.origin.String() + accountPrefix + "external/" + c.launch
		}
	}
	d.mu.Lock()
	s := d.lookup(r, "X-Coder-Client")
	if in.Link != (s != nil) || (in.Link && !tagMatches(r, s)) || (!in.Link && r.Header.Get("X-Coder-Account") != "") {
		d.mu.Unlock()
		return errDenied
	}
	if in.Verify {
		if s == nil || s.method != kind {
			d.mu.Unlock()
			return errDenied
		}
		if mail {
			var address string
			if d.store.db.QueryRowContext(r.Context(), "SELECT subject FROM methods WHERE person=? AND provider='email'", s.ID).Scan(&address) != nil || address != c.address {
				d.mu.Unlock()
				return errDenied
			}
		}
		c.verify = true
	}
	if in.Link && !in.Verify && !d.fresh(s) {
		d.mu.Unlock()
		return errRecent
	}
	if d.closed || len(d.challenges) >= 256 {
		d.mu.Unlock()
		return errSlow
	}
	c.link = s
	for id, old := range d.challenges {
		if old.browser == c.browser && (kind == old.kind || !mail && old.kind != "email") {
			d.drop(id)
		}
	}
	d.challenges[ticket] = c
	d.mu.Unlock()
	if remote {
		return d.requestDevice(r, ticket, c, w)
	}
	if mail {
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		defer cancel()
		if err := d.send(ctx, c.address, code); err != nil {
			d.mu.Lock()
			delete(d.challenges, ticket)
			d.mu.Unlock()
			return errProvider
		}
	} else if !c.external {
		d.cookie(w, "_flow", proof, 300, http.SameSiteLaxMode)
	}
	respond(w, 200, out)
	return nil
}

// Native clients cannot share their browser cookies with the system
// browser. Launch once, require its cookie at callback, then ask for a
// second, short-lived proof in the original window.
func (d *Directory) launch(w http.ResponseWriter, r *http.Request, id string) {
	d.mu.Lock()
	d.prune()
	var target string
	proof := opaque(32)
	if len(id) == 43 {
		for _, c := range d.challenges {
			if c.external && c.launch == id {
				target = c.authorize
				c.proof = digest(proof)
				c.launch, c.authorize = "", ""
				break
			}
		}
	}
	d.mu.Unlock()
	if target == "" {
		failure(w, errCode)
		return
	}
	d.cookie(w, "_flow", proof, 300, http.SameSiteLaxMode)
	http.Redirect(w, r, target, http.StatusSeeOther)
}

func (d *Directory) takeFlow(r *http.Request, kind string) *challenge {
	q := r.URL.Query()
	cookies := r.CookiesNamed(d.cookieName() + "_flow")
	if len(cookies) != 1 || len(q["state"]) != 1 || len(q.Get("state")) != 43 {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	d.prune()
	for _, c := range d.challenges {
		if c.kind == kind && c.state == q.Get("state") && c.proof == digest(cookies[0].Value) {
			c.state = ""
			return c
		}
	}
	return nil
}

func (d *Directory) callback(w http.ResponseWriter, r *http.Request, kind string) {
	p := d.oauth[kind]
	if p == nil {
		failure(w, errAbsent)
		return
	}
	c := d.takeFlow(r, kind)
	if c == nil {
		failure(w, errDenied)
		return
	}
	d.cookie(w, "_flow", "", -1, http.SameSiteLaxMode)
	q := r.URL.Query()
	var sub, name string
	err := errAuth
	if !q.Has("error") && len(q["code"]) == 1 && q.Get("code") != "" && len(q.Get("code")) <= 4096 &&
		(!q.Has("iss") || len(q["iss"]) == 1 && q.Get("iss") == p.issuer) {
		ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
		defer cancel()
		if kind == "github" {
			sub, name, err = githubIdentity(ctx, p, c.flow, q.Get("code"))
		} else {
			sub, name, err = p.identity(ctx, c.flow, q.Get("code"))
		}
	}
	if !label(name) {
		name = "Coder"
	}
	var code string
	if c.external && err == nil {
		var n *big.Int
		n, err = rand.Int(rand.Reader, big.NewInt(100000000))
		if err == nil {
			code = fmt.Sprintf("%08d", n)
		}
	}
	d.mu.Lock()
	if c.external {
		c.hash = digest(code)
		c.tries = 5
	}
	c.failed = err != nil
	c.ready = true
	c.result = credential{kind: kind, issuer: p.issuer, subject: sub, label: name}
	d.mu.Unlock()
	if c.external {
		externalPage(w, code)
		return
	}
	// A callback never issues a session. Drop the code from the URL before
	// showing a fixed, credential-free page in the authorization window.
	http.Redirect(w, r, accountPrefix+"return", http.StatusSeeOther)
}

func externalPage(w http.ResponseWriter, code string) {
	nonce := opaque(16)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; base-uri 'none'; style-src 'nonce-"+nonce+"'; script-src 'nonce-"+nonce+"'")
	// Both interpolated values are generated locally; no user or provider text.
	fmt.Fprintf(w, `<!doctype html><html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Coder</title><style nonce="%[1]s">body{font:16px/1.6 system-ui;color:#22243a;background:#f5f6fb;margin:0;padding:8vh 20px}main{max-width:390px;background:white;border:1px solid #dce0ef;border-radius:20px;margin:auto;padding:32px}strong{font-size:22px;color:#484fca}code{display:block;color:#252c80;letter-spacing:.12em;font:bold 32px monospace;padding:12px 0}</style>
<main><strong>coder</strong><p>Enter the code only in the Coder window where you started signing in. Never share it.</p><code>%[2]s</code></main>
<script nonce="%[1]s">history.replaceState(null,'','/coder/account/return');const zh=navigator.language.startsWith('zh');if (zh) document.documentElement.lang='zh';
if (!document.querySelector('code').textContent) document.querySelector('p').textContent=zh?'未完成登录，请返回 Coder 重试。':'Sign-in incomplete. Return to Coder and try again.';
else if (zh) document.querySelector('p').textContent='请仅在发起登录的 Coder 窗口输入此验证码，切勿分享给他人。'</script></html>`, nonce, code)
}

func finishPage(w http.ResponseWriter) {
	nonce := opaque(16)
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; frame-ancestors 'none'; base-uri 'none'; script-src 'nonce-"+nonce+"'")
	fmt.Fprintf(w, `<!doctype html><html lang="en"><meta charset="utf-8"><title>Coder</title><p>Return to Coder to finish signing in.</p><script nonce="%s">if (navigator.language.startsWith('zh')) document.querySelector('p').textContent='请返回 Coder 完成登录。'; window.close()</script></html>`, nonce)
}

func (d *Directory) finish(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Ticket string `json:"ticket"`
		Code   string `json:"code"`
	}
	if !parse(w, r, &in) {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	s := d.lookup(r, "X-Coder-Client")
	c := d.challenges[in.Ticket]
	if c == nil || c.browser != client(r) || s != c.link || s != nil && !tagMatches(r, s) {
		return errCode
	}
	if c.external && (!c.ready || c.failed) {
		return errAuth
	}
	if c.kind == "email" || c.external {
		if len(in.Code) != 8 || subtle.ConstantTimeCompare([]byte(c.hash), []byte(digest(in.Code))) != 1 {
			c.tries--
			if c.tries <= 0 {
				delete(d.challenges, in.Ticket)
			}
			return errCode
		}
		if !c.external {
			c.result = credential{kind: c.kind, subject: c.address, label: c.address}
		}
	} else if !c.ready {
		respond(w, 202, map[string]bool{"pending": true})
		return nil
	}
	delete(d.challenges, in.Ticket)
	if c.remote != nil {
		defer func() {
			if c.remote.session == nil {
				c.remote.cancel()
			}
		}()
	}
	if c.failed {
		return errAuth
	}
	if c.verify {
		var id string
		if s == nil || s.method != c.kind || d.store.db.QueryRowContext(r.Context(),
			"SELECT person FROM methods WHERE provider=? AND issuer=? AND subject=?", c.kind, c.result.issuer, c.result.subject).Scan(&id) != nil || id != s.ID {
			return errAuth
		}
		s.verified = d.store.now()
		respond(w, 200, map[string]bool{"ok": true})
		return nil
	}
	if s != nil && !d.fresh(s) {
		return errRecent
	}
	var member Account
	primary := d.teams[""]
	if c.kind == "sso" {
		if primary == nil {
			return errDenied
		}
		var err error
		member, err = primary.ssoMember(r.Context(), s, c.result)
		if err != nil {
			return err
		}
	}
	user, err := d.resolve(r.Context(), c.result, s, false)
	if err != nil {
		return err
	}
	if member.ID != "" {
		if err := primary.ssoMembership(r.Context(), user, member); err != nil {
			return err
		}
	}
	if s == nil {
		if err := d.issue(w, r, user, c.kind, c.remote); err != nil {
			return err
		}
	}
	respond(w, 200, map[string]bool{"ok": true})
	return nil
}
