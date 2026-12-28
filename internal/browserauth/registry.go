// Package browserauth issues short-lived local console sessions. A new
// browser needs approval outside the page even if it can reach loopback.
package browserauth

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/threads3/coder/internal/workspace"
)

const (
	challengeLife    = 2 * time.Minute
	sessionLife      = 15 * time.Minute
	temporaryLife    = 8 * time.Hour
	deviceLife       = 30 * 24 * time.Hour
	maxDevices       = 32
	maxChallenges    = 64
	maxSessions      = 256
	maxRegistryBytes = 512 << 10
)

// Approval is displayed by a trusted OS prompt. All fields are drawn from
// fixed choices or server randomness, never free-form strings from the page.
type Approval struct {
	Browser  string
	Code     string
	Remember bool
	Chinese  bool
}

type Confirm func(context.Context, Approval) bool

type Device struct {
	ID       string    `json:"id"`
	Name     string    `json:"name"`
	Added    time.Time `json:"added"`
	Expires  time.Time `json:"expires"`
	Remember bool      `json:"remember"`
}

type grant struct {
	Device
	PublicKey string   `json:"public_key"`
	Presets   []preset `json:"presets,omitempty"`
}

type challenge struct {
	grant
	until           time.Time
	approval        Approval
	approved        chan struct{}
	cancel          context.CancelFunc
	used, confirmed bool
}

type session struct {
	device string
	until  time.Time
	ctx    context.Context
	cancel context.CancelFunc
}

// Each literal loopback listener owns one registry. Only one process can
// bind that address. TLS, forwarded and wildcard listeners don't participate.
type Server struct {
	addr, path, operator string
	confirm              Confirm
	now                  func() time.Time

	mu          sync.Mutex
	grants      map[string]grant
	pending     map[string]*challenge
	sessions    map[[32]byte]session
	promptAfter time.Time
	prompting   bool
	closed      bool
}

var (
	encoding    = base64.RawURLEncoding.Strict()
	errRegistry = errors.New("trusted browser storage unavailable")
)

func randomID() string {
	var b [32]byte
	rand.Read(b[:])
	return encoding.EncodeToString(b[:])
}

func parseKey(s string) (*ecdsa.PublicKey, error) {
	raw, err := encoding.DecodeString(s)
	if err != nil || len(raw) != 65 || encoding.EncodeToString(raw) != s {
		return nil, errors.New("invalid browser key")
	}
	return ecdsa.ParseUncompressedPublicKey(elliptic.P256(), raw)
}

// The desktop service proof only accepts a 32-byte input. Use distinct,
// longer domain prefixes for the two local protocols. No MAC here is an
// API credential or interchangeable with a desktop proof.
func mac(operator, purpose, addr string, data []byte) string {
	h := hmac.New(sha256.New, []byte(operator))
	fmt.Fprintf(h, "coder/local-browser-auth/v1/%s\n%s\n", purpose, addr)
	h.Write(data)
	return encoding.EncodeToString(h.Sum(nil))
}

func New(state, addr, operator string, confirm Confirm) *Server {
	digest := sha256.Sum256([]byte(addr))
	return &Server{
		addr: addr, operator: operator, confirm: confirm, now: time.Now,
		path:    filepath.Join(state, "threads3", "sessions", "service", "trusted-browsers-"+hex.EncodeToString(digest[:12])+".json"),
		pending: make(map[string]*challenge), sessions: make(map[[32]byte]session),
	}
}

type fileRecord struct {
	Grants json.RawMessage
	MAC    string
}

// Lazy loading means that a read-only state directory, an invalid registry
// or an unsupported browser never prevents the operator from using the CLI.
func (s *Server) load() error {
	if s.grants != nil {
		return nil
	}
	info, err := os.Lstat(s.path)
	if os.IsNotExist(err) {
		s.grants = map[string]grant{}
		return nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > maxRegistryBytes {
		return errRegistry
	}
	b, err := os.ReadFile(s.path)
	var f fileRecord
	if err != nil || json.Unmarshal(b, &f) != nil {
		return errRegistry
	}
	// An operator credential rotation untrusts every previous device.
	if !hmac.Equal([]byte(f.MAC), []byte(mac(s.operator, "registry", s.addr, f.Grants))) {
		// Do not resurrect an old device if the previous token is later restored.
		if err := s.persist(nil); err != nil {
			return err
		}
		s.grants = map[string]grant{}
		return nil
	}
	var grants map[string]grant
	if json.Unmarshal(f.Grants, &grants) != nil || grants == nil || len(grants) > maxDevices {
		return errRegistry
	}
	for id, g := range grants {
		if _, err := parseKey(g.PublicKey); err != nil || id != g.ID || !g.Remember {
			return errRegistry
		}
	}
	s.grants = grants
	return nil
}

func (s *Server) persist(grants map[string]grant) error {
	saved := make(map[string]grant)
	for id, g := range grants {
		if g.Remember {
			saved[id] = g
		}
	}
	data, err := json.Marshal(saved)
	if err != nil {
		return errRegistry
	}
	b, err := json.Marshal(fileRecord{Grants: data, MAC: mac(s.operator, "registry", s.addr, data)})
	if err != nil || len(b) > maxRegistryBytes {
		return errRegistry
	}
	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return errRegistry
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0022 != 0 {
		return errRegistry
	}
	if err := workspace.WriteFileAtomic(s.path, b); err != nil {
		return errRegistry
	}
	return nil
}

func (s *Server) dropChallenge(id string) {
	if c := s.pending[id]; c != nil && c.cancel != nil {
		c.cancel()
	}
	delete(s.pending, id)
}

func (s *Server) expire() {
	now := s.now()
	for id, c := range s.pending {
		if !now.Before(c.until) {
			s.dropChallenge(id)
		}
	}
	for id, g := range s.grants {
		if !now.Before(g.Expires) {
			delete(s.grants, id)
		}
	}
	for id, ss := range s.sessions {
		if _, ok := s.grants[ss.device]; !ok || !now.Before(ss.until) {
			ss.cancel()
			delete(s.sessions, id)
		}
	}
}

// Complete the durable write first. On a failed write the UI must keep
// offering a retry instead of reporting a successful sign-out.
func (s *Server) revoke(id string) error {
	next := maps.Clone(s.grants)
	persistent := id == "all" || next[id].Remember
	if id == "all" {
		clear(next)
	} else {
		delete(next, id)
	}
	if persistent {
		if err := s.persist(next); err != nil {
			return err
		}
	}
	s.grants = next
	for key, c := range s.pending {
		if id == "all" || c.ID == id {
			s.dropChallenge(key)
		}
	}
	s.expire()
	return nil
}

func (s *Server) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	clear(s.grants)
	for id := range s.pending {
		s.dropChallenge(id)
	}
	s.expire()
}

func browserName(userAgent string) string {
	for _, v := range [][2]string{{"Edg/", "Edge"}, {"Firefox/", "Firefox"}, {"FxiOS/", "Firefox"}, {"Chrome/", "Chrome"}, {"CriOS/", "Chrome"}, {"Safari/", "Safari"}} {
		if strings.Contains(userAgent, v[0]) {
			return v[1]
		}
	}
	return "Browser"
}
