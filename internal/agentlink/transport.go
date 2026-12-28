package agentlink

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The local operator already controls an SSH -L port. CONNECT switches that
// same socket to an authenticated TLS session with *this* process. No socket
// is ever opened to the requested CONNECT destination. The inner listener is
// not bound to TCP and cannot access the ordinary admin mux.
const authority = serviceName + ":443"

type connection struct {
	net.Conn
	device string // protected by Links.mu
	done   chan struct{}
	once   sync.Once
}

func (c *connection) Close() error {
	var err error
	c.once.Do(func() { err = c.Conn.Close(); close(c.done) })
	return err
}

type singleListener struct {
	conn   *connection
	served bool
}

func (s *singleListener) Accept() (net.Conn, error) {
	if !s.served {
		s.served = true
		return s.conn, nil
	}
	<-s.conn.done
	return nil, net.ErrClosed
}
func (s *singleListener) Close() error   { return s.conn.Close() }
func (s *singleListener) Addr() net.Addr { return s.conn.LocalAddr() }

func (l *Links) Channel(w http.ResponseWriter, r *http.Request, next, localInvite http.Handler) {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil || !net.ParseIP(host).IsLoopback() || r.Method != http.MethodConnect || r.RequestURI != authority || r.Host != authority || r.ProtoMajor != 1 || r.ContentLength != 0 || len(r.TransferEncoding) > 0 || r.Header.Get("Origin") != "" {
		http.NotFound(w, r)
		return
	}
	l.mu.Lock()
	// Keep answering as this host after the last revocation, so callers
	// receive an authenticated denial instead of an ambiguous outage.
	// Never generate an identity in response to an unsolicited connection.
	_, err = os.Stat(filepath.Join(l.dir(), "identity.json"))
	if l.closing || err != nil || len(l.sessions) >= 64 {
		l.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	cert, err := l.certificate(r.Context())
	if err != nil {
		l.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	raw, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		l.mu.Unlock()
		return
	}
	c := &connection{Conn: raw, done: make(chan struct{})}
	l.sessions[c] = struct{}{}
	l.mu.Unlock()
	defer func() {
		_ = c.Close()
		l.mu.Lock()
		delete(l.sessions, c)
		l.mu.Unlock()
	}()
	if rw.Reader.Buffered() != 0 {
		return
	}
	if _, err := rw.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil || rw.Flush() != nil {
		return
	}
	config := &tls.Config{
		Certificates: []tls.Certificate{*cert}, MinVersion: tls.VersionTLS13,
		// TLS verifies possession. The operator's explicit device list (or an
		// unused short-lived invitation during enrollment) supplies trust.
		ClientAuth: tls.RequireAnyClientCert, SessionTicketsDisabled: true,
	}
	server := &http.Server{
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, IdleTimeout: 45 * time.Second, MaxHeaderBytes: 32 << 10,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.TLS == nil || len(r.TLS.PeerCertificates) != 1 || r.Host != serviceName || r.URL.IsAbs() {
				http.NotFound(w, r)
				return
			}
			id := fingerprint(r.TLS.PeerCertificates[0].Raw)
			l.mu.Lock()
			c.device = id
			l.mu.Unlock()
			// Only the host's own CLI can present this exact identity. It
			// still needs operator authentication and only gets the single
			// invite handler. Never proxy this request to a paired host.
			if id == fingerprint(cert.Certificate[0]) {
				if localInvite != nil && r.Method == http.MethodPost && r.RequestURI == "/local-invite" {
					localInvite.ServeHTTP(w, r)
				} else {
					http.NotFound(w, r)
				}
				return
			}
			if r.URL.Path == "/local-invite" {
				http.NotFound(w, r)
				return
			}
			if r.Method == "POST" && r.URL.Path == "/pair" {
				ticket, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 128))
				if err != nil {
					http.NotFound(w, r)
					return
				}
				peer, err := l.accept(r.Context(), id, string(ticket))
				if err != nil {
					http.Error(w, "pairing denied", http.StatusForbidden)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(peer)
				return
			}
			_, devices, err := l.List()
			device, ok := find(devices, id)
			if err != nil || !ok || !time.Now().Before(device.Expires) {
				w.Header().Set("X-Coder-Access", "denied")
				http.Error(w, "device not authorized", http.StatusForbidden)
				return
			}
			// Test a new forwarding port without sending a task identifier
			// or interrupting the currently working transport.
			if r.Method == "GET" && r.URL.Path == "/ready" {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			// Active streams must also stop at expiration. Closing the browser
			// or revoking a device does not stop work already in the durable queue.
			stop := time.AfterFunc(time.Until(device.Expires), func() { _ = c.Close() })
			defer stop.Stop()
			next.ServeHTTP(w, r)
		}),
	}
	_ = server.Serve(tls.NewListener(&singleListener{conn: c}, config))
}

func (l *Links) Close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closing = true
	for c := range l.sessions {
		_ = c.Close()
	}
	for id := range l.transports {
		l.drop(id, false)
	}
}

// Authenticate the target before sending any code or user data. The trust
// store contains exactly the service certificate from the invitation, not
// the system roots. The only dial destination is a numeric loopback port.
func (l *Links) transport(ctx context.Context, p Peer, der []byte) (*http.Transport, error) {
	if p.Port < 1024 || p.Port > 65535 || p.ID != fingerprint(der) {
		return nil, ErrInvalid
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil || cert.IsCA || cert.VerifyHostname(serviceName) != nil {
		return nil, ErrInvalid
	}
	identity, err := l.certificate(ctx)
	if err != nil {
		return nil, err
	}
	if bytes.Equal(identity.Certificate[0], der) {
		return nil, ErrMismatch
	}
	return pinnedTransport(identity, cert, p.Port), nil
}

func pinnedTransport(identity *tls.Certificate, cert *x509.Certificate, port int) *http.Transport {
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	proxy := &url.URL{Scheme: "http", Host: "127.0.0.1:" + strconv.Itoa(port)}
	return &http.Transport{
		Proxy:       http.ProxyURL(proxy),
		DialContext: (&net.Dialer{Timeout: 4 * time.Second}).DialContext,
		TLSClientConfig: &tls.Config{
			ServerName: serviceName, RootCAs: pool, MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{*identity},
			VerifyConnection: func(cs tls.ConnectionState) error {
				if len(cs.PeerCertificates) != 1 || !bytes.Equal(cs.PeerCertificates[0].Raw, cert.Raw) {
					return ErrMismatch
				}
				return nil
			},
		},
		DisableCompression: true, MaxConnsPerHost: 12, MaxIdleConnsPerHost: 4, IdleConnTimeout: 30 * time.Second,
		TLSHandshakeTimeout: 5 * time.Second, ResponseHeaderTimeout: 45 * time.Second, MaxResponseHeaderBytes: 32 << 10,
	}
}

func (l *Links) Pair(ctx context.Context, name string, port int, code string) (Peer, error) {
	encoded, secret, ok := strings.Cut(strings.TrimSpace(code), ".")
	if !ok || !validName(name) || len(encoded) > 2048 || len(secret) < 20 || len(secret) > 128 {
		return Peer{}, ErrInvalid
	}
	der, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return Peer{}, ErrInvalid
	}
	p := Peer{ID: fingerprint(der), Name: strings.TrimSpace(name), Port: port}
	l.mu.Lock()
	client, err := l.transport(ctx, p, der)
	l.mu.Unlock()
	if err != nil {
		return Peer{}, err
	}
	defer client.CloseIdleConnections()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+serviceName+"/pair", strings.NewReader(secret))
	if err != nil {
		return Peer{}, err
	}
	resp, err := client.RoundTrip(req)
	if err != nil {
		return Peer{}, linkError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return Peer{}, ErrDenied
	}
	var device Peer
	if json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&device) != nil || !device.Expires.After(time.Now()) {
		return Peer{}, ErrDenied
	}
	p.Expires = device.Expires
	l.mu.Lock()
	defer l.mu.Unlock()
	if device.ID != fingerprint(l.identity.Certificate[0]) {
		return Peer{}, ErrMismatch
	}
	err = l.update(ctx, func(r *registry) error {
		r.Certificates[p.ID] = der
		return store(&r.Targets, p)
	})
	if err != nil {
		return Peer{}, err
	}
	l.drop(p.ID, false)
	return p, nil
}

func linkError(err error) error {
	var verify *tls.CertificateVerificationError
	if errors.As(err, &verify) || errors.Is(err, ErrMismatch) {
		return ErrMismatch
	}
	return ErrUnavailable
}

// Verify the new endpoint before saving it. In particular, a typo or a
// different host on that port must not break a working session.
func (l *Links) candidate(ctx context.Context, id string, port int) (Peer, *http.Transport, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, err := l.read()
	if err != nil {
		return Peer{}, nil, err
	}
	original, ok := find(r.Targets, id)
	if !ok {
		return Peer{}, nil, ErrUnknown
	}
	if !time.Now().Before(original.Expires) {
		return Peer{}, nil, ErrDenied
	}
	next := original
	next.Port = port
	client, err := l.transport(ctx, next, r.Certificates[id])
	return original, client, err
}

func (l *Links) Remap(ctx context.Context, id string, port int) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	original, client, err := l.candidate(ctx, id, port)
	if err != nil {
		return err
	}
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, "GET", "https://"+serviceName+"/ready", nil)
	if err != nil {
		return err
	}
	resp, err := client.RoundTrip(req)
	if err != nil {
		return linkError(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return ErrDenied
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	err = l.update(ctx, func(r *registry) error {
		p, ok := find(r.Targets, id)
		if !ok || p != original {
			return ErrUnknown
		}
		p.Port = port
		return store(&r.Targets, p)
	})
	if err == nil {
		l.drop(id, false)
	}
	return err
}

// Cancel active responses on local disconnect, remap and shutdown as
// well as closing idle connections. Accepted work lives on the peer.
type outgoing struct {
	*http.Transport
	ctx    context.Context
	cancel context.CancelFunc
}

type responseBody struct {
	io.ReadCloser
	release func()
}

func (b responseBody) Close() error {
	b.release()
	return b.ReadCloser.Close()
}

func (l *Links) client(ctx context.Context, id string) (*outgoing, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closing {
		return nil, ErrUnavailable
	}
	r, err := l.read()
	if err != nil {
		return nil, err
	}
	target, ok := find(r.Targets, id)
	if !ok {
		return nil, ErrUnknown
	}
	if !target.Expires.After(time.Now()) {
		return nil, ErrDenied
	}
	if l.transports[id] == nil {
		client, err := l.transport(ctx, target, r.Certificates[id])
		if err != nil {
			return nil, err
		}
		lifetime, cancel := context.WithDeadline(context.Background(), target.Expires)
		l.transports[id] = &outgoing{Transport: client, ctx: lifetime, cancel: cancel}
	}
	return l.transports[id], nil
}

// Requests here have already passed the product route allowlist. Build an
// independent request without cookies, operator headers, or proxy settings.
func (l *Links) Send(ctx context.Context, id, method, path string, body io.Reader) (*http.Response, error) {
	client, err := l.client(ctx, id)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(client.ctx, cancel)
	release := func() { stop(); cancel() }
	req, err := http.NewRequestWithContext(ctx, method, "https://"+serviceName+path, body)
	if err != nil || req.URL.Host != serviceName || req.URL.User != nil || !strings.HasPrefix(path, "/") {
		release()
		return nil, ErrInvalid
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.RoundTrip(req)
	if err != nil {
		release()
		return nil, linkError(err)
	}
	resp.Body = responseBody{ReadCloser: resp.Body, release: release}
	if resp.StatusCode == http.StatusForbidden && resp.Header.Get("X-Coder-Access") == "denied" {
		resp.Body.Close()
		return nil, ErrDenied
	}
	return resp, nil
}
