package team

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"golang.org/x/oauth2"
)

type accountServerConfig struct {
	Origin string `json:"origin"`
	CAFile string `json:"ca_file,omitempty"`
}

// The issuer is set by the operator in a private config file. An invitation,
// a browser parameter or a model reply can never change this destination.
func accountServer(c accountServerConfig) (*provider, error) {
	if !strings.HasPrefix(c.Origin, "https://") || (Config{Name: "Coder", Origin: c.Origin}).Validate() != nil {
		return nil, errors.New("account_server requires a canonical HTTPS origin")
	}
	transport, err := identityTransport(c.CAFile)
	if err != nil {
		return nil, err
	}
	base := c.Origin + devicePrefix
	return &provider{issuer: c.Origin, client: &http.Client{Transport: transport, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		oauth: oauth2.Config{ClientID: deviceClient, Scopes: strings.Fields(deviceScope), Endpoint: oauth2.Endpoint{
			DeviceAuthURL: base + "authorize", TokenURL: base + "token", AuthStyle: oauth2.AuthStyleInParams,
		}}}, nil
}

type deviceLink struct {
	cancel  context.CancelFunc
	session *accountSession
	spaces  []remoteSpace
}

// Called under d.mu. A canceled or superseded flow cannot activate a device.
func (d *Directory) drop(ticket string) {
	if c := d.challenges[ticket]; c != nil && c.remote != nil {
		c.remote.cancel()
	}
	delete(d.challenges, ticket)
}

func (d *Directory) cancelChallenge(w http.ResponseWriter, r *http.Request) error {
	var in struct {
		Ticket string `json:"ticket"`
	}
	if !parse(w, r, &in) {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	s := d.lookup(r, "X-Coder-Client")
	if c := d.challenges[in.Ticket]; c != nil && c.browser == client(r) && s == c.link && (s == nil || tagMatches(r, s)) {
		d.drop(in.Ticket)
	}
	respond(w, 200, map[string]bool{"ok": true})
	return nil
}

func (d *Directory) requestDevice(r *http.Request, ticket string, c *challenge, w http.ResponseWriter) error {
	p := d.server
	auth, err := p.oauth.DeviceAuth(context.WithValue(r.Context(), oauth2.HTTPClient, p.client))
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed || d.challenges[ticket] != c {
		return errAuth
	}
	if err != nil || len(auth.DeviceCode) != 43 || len(auth.UserCode) != 9 || auth.VerificationURI != p.issuer+"/coder/console/#connect" || auth.Interval != 3 {
		d.drop(ticket)
		return errAuth
	}
	ctx, cancel := context.WithCancel(context.Background())
	c.remote = &deviceLink{cancel: cancel}
	d.workers.Add(1)
	go d.awaitDevice(ctx, ticket, c, auth)
	respond(w, 200, map[string]string{"url": auth.VerificationURI, "ticket": ticket, "code": auth.UserCode})
	return nil
}

func (p *provider) deviceRequest(ctx context.Context, token *oauth2.Token, endpoint string) (deviceProfile, error) {
	req, err := http.NewRequestWithContext(ctx, "POST", p.issuer+devicePrefix+endpoint, nil)
	if err != nil {
		return deviceProfile{}, errAuth
	}
	token.SetAuthHeader(req)
	reply, err := p.client.Do(req)
	if err != nil {
		return deviceProfile{}, errAuth
	}
	defer reply.Body.Close()
	if reply.StatusCode != 200 {
		return deviceProfile{}, errAuth
	}
	if endpoint == "revoke" {
		return deviceProfile{}, nil
	}
	var profile deviceProfile
	dec := json.NewDecoder(io.LimitReader(reply.Body, 1<<18))
	if dec.Decode(&profile) != nil || dec.Decode(new(any)) != io.EOF || len(profile.Subject) != 22 || !label(profile.Name) {
		return deviceProfile{}, errAuth
	}
	for _, s := range profile.Spaces {
		if s.ID != "" && !spaceID.MatchString(s.ID) || !label(s.Name) {
			return deviceProfile{}, errAuth
		}
	}
	return profile, nil
}

// The app token stays in this goroutine. It is never persisted, passed to
// the renderer or used for task access. The first failed lease check closes
// only the local sessions derived from this identity.
func (d *Directory) awaitDevice(ctx context.Context, ticket string, c *challenge, auth *oauth2.DeviceAuthResponse) {
	defer d.workers.Done()
	defer c.remote.cancel()
	p := d.server
	attempt, stop := context.WithDeadline(context.WithValue(ctx, oauth2.HTTPClient, p.client), c.until)
	token, err := p.oauth.DeviceAccessToken(attempt, auth)
	var profile deviceProfile
	if err == nil {
		if len(token.AccessToken) != 43 || !token.Valid() || !strings.EqualFold(token.Type(), "bearer") || token.Extra("scope") != deviceScope {
			err = errAuth
		} else {
			defer func() {
				short, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				_, _ = p.deviceRequest(short, token, "revoke")
			}()
			profile, err = p.deviceRequest(attempt, token, "profile")
		}
	}
	stop()
	d.mu.Lock()
	if ctx.Err() != nil || d.closed || d.challenges[ticket] != c {
		d.mu.Unlock()
		return
	}
	c.failed, c.ready = err != nil, true
	if err != nil {
		d.mu.Unlock()
		return
	}
	c.result = credential{kind: "coder", issuer: p.issuer, subject: profile.Subject, label: profile.Name}
	c.remote.spaces = profile.Spaces
	d.mu.Unlock()
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			next, err := p.deviceRequest(ctx, token, "profile")
			d.mu.Lock()
			d.prune()
			if err != nil || next.Subject != profile.Subject {
				if s := c.remote.session; s != nil {
					d.end(s)
				} else {
					d.drop(ticket)
				}
				d.mu.Unlock()
				return
			}
			c.remote.spaces = next.Spaces
			d.mu.Unlock()
		}
	}
}
