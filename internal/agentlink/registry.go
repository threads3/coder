// Package agentlink joins two single-operator Coder services over an existing
// SSH forward. Port numbers are routing hints, never the identity of a host.
package agentlink

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/threads3/coder/internal/workspace"
)

const (
	serviceName   = "agent.coder.invalid"
	invitationTTL = 5 * time.Minute
	grantTTL      = 30 * 24 * time.Hour
	maxPeers      = 12
)

var (
	ErrInvalid     = errors.New("invalid name, local port or pairing code")
	ErrUnavailable = errors.New("agent link unavailable")
	ErrUnknown     = errors.New("unknown agent")
	ErrDenied      = errors.New("pairing expired or revoked")
	ErrMismatch    = errors.New("the forwarded service identity does not match")
)

type Peer struct {
	ID      string    `json:"id"`
	Name    string    `json:"name"`
	Port    int       `json:"port,omitempty"`
	Expires time.Time `json:"expires_at"`
}

type registry struct {
	Targets []Peer `json:"targets"`
	Devices []Peer `json:"devices"`
	// Public certificates only. A client private key never leaves this service.
	Certificates map[string][]byte `json:"certificates"`
}

type invitation struct {
	name, secret string
	expires      time.Time
}

type Links struct {
	state      string
	mu         sync.Mutex
	identity   *tls.Certificate
	offer      invitation
	transports map[string]*outgoing
	sessions   map[*connection]struct{}
	closing    bool
}

func New(state string) *Links {
	return &Links{state: state, transports: make(map[string]*outgoing), sessions: make(map[*connection]struct{})}
}

func fingerprint(cert []byte) string {
	hash := sha256.Sum256(cert)
	return hex.EncodeToString(hash[:])
}

// LocalID exposes the same public identity used in the peer list. Merely
// visiting a local-only console must not create a device key.
func (l *Links) LocalID(ctx context.Context) (string, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.identity == nil {
		if _, err := os.Stat(filepath.Join(l.dir(), "identity.json")); os.IsNotExist(err) {
			return "", nil
		}
	}
	cert, err := l.certificate(ctx)
	if err != nil {
		return "", err
	}
	return fingerprint(cert.Certificate[0]), nil
}

func validName(name string) bool {
	return strings.TrimSpace(name) != "" && utf8.RuneCountInString(name) <= 48 && !strings.ContainsFunc(name, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) })
}

func (l *Links) dir() string {
	return filepath.Join(l.state, "threads3", "sessions", "service", "agent-links")
}

// Both the key and registry are private, outside every task worktree. Use the
// existing cross-process state lock even when two consoles start together.
func (l *Links) withLock(ctx context.Context, f func() error) error {
	if l.state == "" || l.closing {
		return ErrUnavailable
	}
	unlock, err := workspace.LockProvisioningCache(ctx, l.state, "agentlinks")
	if err != nil {
		return err
	}
	defer func() { _ = unlock() }()
	if err := os.MkdirAll(l.dir(), 0700); err != nil {
		return err
	}
	info, err := os.Lstat(l.dir())
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return ErrUnavailable
	}
	return f()
}

func readPrivate(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 256<<10 {
		return nil, ErrUnavailable
	}
	return os.ReadFile(path)
}

// Called under mu. Keep one stable device identity across SSH reconnects,
// changes of the forwarding port, and restarts of either service.
func (l *Links) certificate(ctx context.Context) (*tls.Certificate, error) {
	if l.identity != nil {
		return l.identity, nil
	}
	var identity struct {
		Key         ed25519.PrivateKey
		Certificate []byte
	}
	err := l.withLock(ctx, func() error {
		path := filepath.Join(l.dir(), "identity.json")
		data, err := readPrivate(path)
		if err == nil {
			return json.Unmarshal(data, &identity)
		}
		if !os.IsNotExist(err) {
			return err
		}
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return err
		}
		now := time.Now()
		template := &x509.Certificate{
			SerialNumber: big.NewInt(1), DNSNames: []string{serviceName},
			NotBefore: now.Add(-5 * time.Minute), NotAfter: now.AddDate(5, 0, 0),
			KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		}
		cert, err := x509.CreateCertificate(rand.Reader, template, template, pub, priv)
		if err != nil {
			return err
		}
		identity.Key, identity.Certificate = priv, cert
		data, err = json.Marshal(identity)
		if err != nil {
			return err
		}
		return workspace.WriteFileAtomic(path, data)
	})
	if err != nil {
		return nil, err
	}
	cert, err := x509.ParseCertificate(identity.Certificate)
	if err != nil || len(identity.Key) != ed25519.PrivateKeySize {
		return nil, ErrUnavailable
	}
	pub, ok := cert.PublicKey.(ed25519.PublicKey)
	if !ok || !pub.Equal(identity.Key.Public()) {
		return nil, ErrUnavailable
	}
	l.identity = &tls.Certificate{Certificate: [][]byte{identity.Certificate}, PrivateKey: identity.Key, Leaf: cert}
	return l.identity, nil
}

func (l *Links) read() (registry, error) {
	var r registry
	data, err := readPrivate(filepath.Join(l.dir(), "registry.json"))
	if os.IsNotExist(err) {
		return registry{}, nil
	}
	if err != nil {
		return r, err
	}
	if err = json.Unmarshal(data, &r); err != nil {
		return r, err
	}
	return r, nil
}

func (l *Links) update(ctx context.Context, change func(*registry) error) error {
	return l.withLock(ctx, func() error {
		r, err := l.read()
		if err != nil {
			return err
		}
		if r.Certificates == nil {
			r.Certificates = make(map[string][]byte)
		}
		if err = change(&r); err != nil {
			return err
		}
		data, err := json.Marshal(r)
		if err != nil {
			return err
		}
		return workspace.WriteFileAtomic(filepath.Join(l.dir(), "registry.json"), data)
	})
}

func (l *Links) List() (targets, devices []Peer, err error) {
	r, err := l.read()
	return r.Targets, r.Devices, err
}

func find(peers []Peer, id string) (Peer, bool) {
	for _, p := range peers {
		if p.ID == id {
			return p, true
		}
	}
	return Peer{}, false
}

func store(peers *[]Peer, p Peer) error {
	for i, old := range *peers {
		if old.ID == p.ID {
			(*peers)[i] = p
			return nil
		}
	}
	if len(*peers) >= maxPeers {
		return ErrInvalid
	}
	*peers = append(*peers, p)
	return nil
}

// Invite replaces the single outstanding ticket. Only a signed-in operator
// on the machine granting access can create it. Never persist ticket bytes.
func (l *Links) Invite(ctx context.Context, name string) (string, time.Time, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !validName(name) {
		return "", time.Time{}, ErrInvalid
	}
	cert, err := l.certificate(ctx)
	if err != nil {
		return "", time.Time{}, err
	}
	l.offer = invitation{name: strings.TrimSpace(name), secret: rand.Text(), expires: time.Now().Add(invitationTTL)}
	return base64.RawURLEncoding.EncodeToString(cert.Certificate[0]) + "." + l.offer.secret, l.offer.expires, nil
}

func (l *Links) accept(ctx context.Context, id, secret string) (Peer, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !time.Now().Before(l.offer.expires) || subtle.ConstantTimeCompare([]byte(l.offer.secret), []byte(secret)) != 1 {
		return Peer{}, ErrDenied
	}
	p := Peer{ID: id, Name: l.offer.name, Expires: time.Now().Add(grantTTL)}
	if err := l.update(ctx, func(r *registry) error { return store(&r.Devices, p) }); err != nil {
		return Peer{}, err
	}
	l.offer = invitation{}
	return p, nil
}

// Remove revokes inbound authority on the granting host, or forgets an
// outbound route locally. Neither operation cancels a durable run.
func (l *Links) Remove(ctx context.Context, id string, inbound bool) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	err := l.update(ctx, func(r *registry) error {
		peers := &r.Targets
		if inbound {
			peers = &r.Devices
		} else {
			delete(r.Certificates, id)
		}
		for i, p := range *peers {
			if p.ID == id {
				*peers = append((*peers)[:i], (*peers)[i+1:]...)
				return nil
			}
		}
		return ErrUnknown
	})
	if err == nil {
		l.drop(id, inbound)
	}
	return err
}

func (l *Links) drop(id string, inbound bool) {
	if inbound {
		for conn := range l.sessions {
			if conn.device == id {
				_ = conn.Close()
			}
		}
	} else if client := l.transports[id]; client != nil {
		client.cancel()
		client.CloseIdleConnections()
		delete(l.transports, id)
	}
}
