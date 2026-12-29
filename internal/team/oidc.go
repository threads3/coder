package team

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

type providerConfig struct {
	Issuer   string `json:"issuer"`
	ClientID string `json:"client_id"`
	Secret   string `json:"client_secret"`
	Method   string `json:"token_endpoint_auth_method,omitempty"`
	Only     bool   `json:"sso_only,omitempty"`
	CAFile   string `json:"ca_file,omitempty"`
}

type provider struct {
	issuer   string
	onlySSO  bool
	oauth    oauth2.Config
	verifier *oidc.IDTokenVerifier
	client   *http.Client
}

type flow struct {
	browser, proof, nonce, verifier, task string
	until                                 time.Time
}

func newProvider(ctx context.Context, origin, file string) (*provider, error) {
	if err := managed(file, false); err != nil {
		return nil, err
	}
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var cfg providerConfig
	dec := json.NewDecoder(io.LimitReader(f, 16384))
	dec.DisallowUnknownFields()
	if dec.Decode(&cfg) != nil || dec.Decode(new(any)) != io.EOF {
		return nil, errors.New("invalid OIDC configuration")
	}
	transport, err := identityTransport(cfg.CAFile)
	if err != nil {
		return nil, err
	}
	return discover(ctx, origin, cfg, transport)
}

func identityTransport(caFile string) (http.RoundTripper, error) {
	transport := http.DefaultTransport
	if caFile != "" {
		// A private enterprise CA is scoped to this identity provider. It
		// never changes system trust or the clients used by task agents.
		if !filepath.IsAbs(caFile) {
			return nil, errors.New("OIDC ca_file must be an absolute path")
		}
		pool := x509.NewCertPool()
		pem, err := os.ReadFile(caFile)
		base, ok := transport.(*http.Transport)
		if err != nil || !pool.AppendCertsFromPEM(pem) || !ok {
			return nil, errors.New("unable to load OIDC trust bundle")
		}
		tr := base.Clone()
		tr.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
		transport = tr
	}
	return transport, nil
}

func secureEndpoint(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" && u.User == nil && u.Fragment == ""
}

func discover(ctx context.Context, origin string, cfg providerConfig, transport http.RoundTripper) (*provider, error) {
	if !secureEndpoint(cfg.Issuer) || strings.ContainsAny(cfg.Issuer, "?#") || strings.TrimSpace(cfg.ClientID) == "" || strings.TrimSpace(cfg.Secret) == "" {
		return nil, errors.New("OIDC needs an HTTPS issuer, client ID and client secret")
	}
	// Discovery, signing keys and token exchange never follow redirects.
	// Keep provider diagnostics and exchanged credentials off the console.
	client := &http.Client{Transport: transport, Timeout: 12 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	p, err := oidc.NewProvider(oidc.ClientContext(ctx, client), cfg.Issuer)
	if err != nil {
		return nil, errors.New("OIDC discovery failed; check the issuer, network and TLS trust")
	}
	ep := p.Endpoint()
	var info struct {
		Keys string `json:"jwks_uri"`
	}
	if p.Claims(&info) != nil || !secureEndpoint(info.Keys) || !secureEndpoint(ep.AuthURL) || !secureEndpoint(ep.TokenURL) {
		return nil, errors.New("OIDC requires HTTPS authorization, token and key endpoints")
	}
	switch cfg.Method {
	case "", "client_secret_basic":
		ep.AuthStyle = oauth2.AuthStyleInHeader
	case "client_secret_post":
		ep.AuthStyle = oauth2.AuthStyleInParams
	default:
		return nil, errors.New("unknown token endpoint authentication method")
	}
	return &provider{
		issuer: cfg.Issuer, onlySSO: cfg.Only,
		oauth: oauth2.Config{Endpoint: ep, ClientID: cfg.ClientID, ClientSecret: cfg.Secret,
			Scopes: []string{oidc.ScopeOpenID, "profile"}, RedirectURL: origin + prefix + "callback"},
		verifier: p.Verifier(&oidc.Config{ClientID: cfg.ClientID}), client: client,
	}, nil
}

func (h *Server) startSSO(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Task string `json:"task_id"`
	}
	if !parse(w, r, &in) {
		return
	}
	// Carry a task ID, never a return URL. No task information is sent
	// to the identity provider, even through the opaque state parameter.
	if in.Task != "" {
		id, ok := strings.CutPrefix(in.Task, "task-")
		if !ok || len(id) != 24 || strings.Trim(id, "abcdef0123456789") != "" {
			failure(w, errInvalid)
			return
		}
	}
	p := h.singleSignOn
	if p == nil {
		failure(w, errAbsent)
		return
	}
	if !h.throttle(r, "") {
		failure(w, errSlow)
		return
	}
	state, proof := opaque(32), opaque(32)
	f := flow{task: in.Task, browser: client(r), proof: digest(proof), nonce: opaque(32), verifier: oauth2.GenerateVerifier(), until: h.now().Add(5 * time.Minute)}
	h.mu.Lock()
	if len(h.pending) >= 256 || h.closed {
		h.mu.Unlock()
		failure(w, errSlow)
		return
	}
	h.pending[state] = f
	h.mu.Unlock()
	h.cookie(w, h.cookieName()+"_flow", proof, 300, http.SameSiteLaxMode)
	respond(w, 200, map[string]string{"url": p.oauth.AuthCodeURL(state, oidc.Nonce(f.nonce), oauth2.S256ChallengeOption(f.verifier))})
}

func (p *provider) identity(ctx context.Context, f flow, code string) (string, string, error) {
	token, err := p.oauth.Exchange(oidc.ClientContext(ctx, p.client), code, oauth2.VerifierOption(f.verifier))
	if err != nil {
		return "", "", errDenied
	}
	raw, _ := token.Extra("id_token").(string)
	id, err := p.verifier.Verify(ctx, raw)
	if err != nil || id.Issuer != p.issuer || id.Nonce != f.nonce || id.Subject == "" || id.IssuedAt.IsZero() ||
		id.IssuedAt.After(time.Now().Add(time.Minute)) || id.IssuedAt.Before(f.until.Add(-6*time.Minute)) {
		return "", "", errDenied
	}
	var claims struct {
		Name  string `json:"name"`
		Party string `json:"azp"`
	}
	if id.Claims(&claims) != nil || (len(id.Audience) > 1 || claims.Party != "") && claims.Party != p.oauth.ClientID {
		return "", "", errDenied
	}
	if id.AccessTokenHash != "" && id.VerifyAccessToken(token.AccessToken) != nil {
		return "", "", errDenied
	}
	return id.Subject, claims.Name, nil
}

func (h *Server) callback(w http.ResponseWriter, r *http.Request) {
	redirect := func(flag string) { http.Redirect(w, r, "/coder/console/"+flag, http.StatusSeeOther) }
	fail := func() { redirect("#sso=failed") }
	p := h.singleSignOn
	if p == nil {
		fail()
		return
	}
	q := r.URL.Query()
	cookies := r.CookiesNamed(h.cookieName() + "_flow")
	if len(cookies) != 1 || len(q["state"]) != 1 || len(q.Get("state")) != 43 {
		fail()
		return
	}
	h.mu.Lock()
	h.prune()
	f, ok := h.pending[q.Get("state")]
	if !ok || digest(cookies[0].Value) != f.proof {
		h.mu.Unlock()
		fail()
		return
	}
	delete(h.pending, q.Get("state"))
	h.mu.Unlock()
	h.cookie(w, h.cookieName()+"_flow", "", -1, http.SameSiteLaxMode)
	if q.Has("error") || len(q["code"]) != 1 || q.Get("code") == "" || len(q.Get("code")) > 4096 ||
		q.Has("iss") && (len(q["iss"]) != 1 || q.Get("iss") != p.issuer) {
		fail()
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	sub, name, err := p.identity(ctx, f, q.Get("code"))
	if err != nil {
		fail()
		return
	}
	user, err := h.federate(ctx, p.issuer, sub, name)
	if err != nil {
		fail()
		return
	}
	if user.Status == "pending" {
		redirect("#sso=pending")
		return
	}
	if h.issue(w, r, user, f.browser) != nil {
		fail()
		return
	}
	if f.task != "" {
		if _, err := permission(ctx, h.db, user, f.task); err == nil {
			redirect("#tasks/" + f.task)
			return
		}
	}
	redirect("")
}
