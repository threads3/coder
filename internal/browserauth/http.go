package browserauth

import (
	"context"
	"crypto/ecdsa"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"math/big"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"
)

const (
	prefix = "/coder/v1/browser/"
	scheme = "CoderBrowser "
)

func loopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	return err == nil && net.ParseIP(host).IsLoopback()
}

func (s *Server) local(r *http.Request) bool {
	if r.Host != s.addr || !loopback(s.addr) || !loopback(r.RemoteAddr) || r.TLS != nil || r.URL.IsAbs() || r.Method == http.MethodConnect {
		return false
	}
	for key := range r.Header {
		if strings.HasPrefix(strings.ToLower(key), "x-forwarded-") || strings.EqualFold(key, "Forwarded") {
			return false
		}
	}
	return true
}

func (s *Server) sameOrigin(r *http.Request) bool {
	if !s.local(r) || r.Header.Get("Sec-Fetch-Site") != "same-origin" {
		return false
	}
	origins := r.Header.Values("Origin")
	if len(origins) == 0 {
		return r.Method == http.MethodGet || r.Method == http.MethodHead
	}
	return len(origins) == 1 && origins[0] == "http://"+s.addr
}

func send(w http.ResponseWriter, code int, value any) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(value)
}

func fail(w http.ResponseWriter, status int, code string) {
	send(w, status, map[string]string{"error": code})
}

func denied(w http.ResponseWriter) {
	// Only this verdict precedes dispatch. A client may renew and retry
	// this request, never an ambiguous network error or an upstream 401.
	w.Header().Set("X-Coder-Browser-Auth", "expired")
	fail(w, 401, "browser_session_expired")
}

// Wrap only the external listener. Paired agent connections reenter the
// restricted inner handler and cannot mint or administer browser grants.
func (s *Server) Wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, prefix) {
			s.handle(w, r)
			return
		}
		auth := r.Header.Get("Authorization")
		secret, ok := strings.CutPrefix(auth, scheme)
		if !ok {
			next.ServeHTTP(w, r)
			return
		}
		if len(r.Header.Values("Authorization")) != 1 || !s.sameOrigin(r) ||
			(!strings.HasPrefix(r.URL.Path, "/coder/v1/") && !strings.HasPrefix(r.URL.Path, "/v1/")) {
			fail(w, 403, "local_browser_required")
			return
		}
		s.mu.Lock()
		s.expire()
		sessionID := sha256.Sum256([]byte(secret))
		ss, ok := s.sessions[sessionID]
		s.mu.Unlock()
		if !ok {
			denied(w)
			return
		}

		// Close streaming reads on expiry and revocation. A mutation already
		// admitted has its own cancellation and receipt semantics.
		ctx := context.WithValue(r.Context(), identityKey{}, sessionIdentity{s, sessionID})
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			read, cancel := context.WithDeadline(ctx, ss.until)
			stop := context.AfterFunc(ss.ctx, cancel)
			defer stop()
			defer cancel()
			ctx = read
		}
		req := r.WithContext(ctx)
		req.Header = r.Header.Clone()
		req.Header.Set("Authorization", "Bearer "+s.operator)
		next.ServeHTTP(w, req)
	})
}

type request struct {
	ID        string  `json:"id"`
	Public    string  `json:"public_key"`
	Remember  bool    `json:"remember"`
	Nonce     string  `json:"nonce"`
	Signature string  `json:"signature"`
	Language  string  `json:"language"`
	Preset    *preset `json:"preset,omitempty"`
}

func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, prefix)
	if r.Method != http.MethodPost || r.URL.RawQuery != "" || r.URL.RawPath != "" || !s.local(r) ||
		(path != "approve" && !s.sameOrigin(r)) ||
		r.Header.Get("Content-Type") != "application/json" || len(r.Header.Values("Authorization")) > 1 {
		fail(w, 403, "local_browser_required")
		return
	}
	var in request
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2048))
	dec.DisallowUnknownFields()
	if dec.Decode(&in) != nil || dec.Decode(new(any)) != io.EOF {
		fail(w, 400, "invalid_request")
		return
	}
	if path == "options" {
		send(w, 200, map[string]any{"native": s.confirm != nil, "days": int(deviceLife / (24 * time.Hour))})
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.load() != nil {
		fail(w, 503, "browser_storage_unavailable")
		return
	}
	s.expire()
	switch path {
	case "challenge":
		s.begin(w, r, in)
	case "verify":
		s.verify(w, r, in)
	case "approve":
		// The CLI never sends its operator token to a supplied port.
		c := s.pending[in.Nonce]
		if c == nil || c.confirmed || c.approved == nil || s.confirm != nil || c.Remember != in.Remember ||
			!hmac.Equal([]byte(in.Signature), []byte(approvalMAC(s.operator, s.addr, in.Nonce, in.Remember))) {
			fail(w, 403, "not_pending")
			return
		}
		select {
		case c.approved <- struct{}{}:
			c.confirmed = true
			send(w, 200, map[string]bool{"approved": true})
		default:
			fail(w, 409, "not_pending")
		}
	case "devices", "revoke", "release", "preset":
		s.manage(w, r, path, in)
	default:
		fail(w, 404, "not_found")
	}
}

func (s *Server) begin(w http.ResponseWriter, r *http.Request, in request) {
	if len(s.pending) >= maxChallenges || len(s.sessions) >= maxSessions {
		fail(w, 429, "browser_busy")
		return
	}
	now := s.now()
	c := &challenge{until: now.Add(challengeLife)}
	if in.ID != "" {
		g, ok := s.grants[in.ID]
		if !ok {
			fail(w, 401, "not_trusted")
			return
		}
		c.grant = g
	} else {
		if _, err := parseKey(in.Public); err != nil {
			fail(w, 400, "invalid_key")
			return
		}
		if len(s.grants) >= maxDevices {
			fail(w, 409, "browser_limit")
			return
		}
		if s.confirm != nil && (s.prompting || now.Before(s.promptAfter)) {
			fail(w, 429, "browser_busy")
			return
		}
		n, err := rand.Int(rand.Reader, big.NewInt(1000000))
		if err != nil {
			fail(w, 503, "browser_unavailable")
			return
		}
		c.approved = make(chan struct{}, 1)
		c.approval = Approval{browserName(r.UserAgent()), fmt.Sprintf("%06d", n), in.Remember, in.Language == "zh-CN"}
		c.PublicKey = in.Public
		c.Name = c.approval.Browser
		c.Remember = in.Remember
	}
	nonce := "b_" + randomID()
	s.pending[nonce] = c
	send(w, 200, map[string]any{"nonce": nonce, "code": c.approval.Code, "native": s.confirm != nil, "expires_in": int(challengeLife.Seconds())})
}

// The nonce is random and bound to exactly one grant or new public key.
// No confirmation can change the registration duration or replace a key.
func signedMessage(addr, nonce string) []byte {
	return []byte("coder/browser/v1\nhttp://" + addr + "\n" + nonce)
}

// verify runs under mu except during the human confirmation. Neither a slow
// browser nor a waiting operator may block unrelated authenticated requests.
func (s *Server) verify(w http.ResponseWriter, r *http.Request, in request) {
	c := s.pending[in.Nonce]
	if c == nil || c.used {
		fail(w, 401, "expired_challenge")
		return
	}
	c.used = true
	defer s.dropChallenge(in.Nonce)
	pk, err := parseKey(c.PublicKey)
	sig, decodeErr := encoding.DecodeString(in.Signature)
	digest := sha256.Sum256(signedMessage(s.addr, in.Nonce))
	if err != nil || decodeErr != nil || len(sig) != 64 || !ecdsa.Verify(pk, digest[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		fail(w, 401, "bad_proof")
		return
	}

	if c.approved != nil {
		if s.confirm != nil && (s.prompting || s.now().Before(s.promptAfter)) {
			fail(w, 429, "browser_busy")
			return
		}
		s.prompting = s.confirm != nil
		wait, cancel := context.WithDeadline(r.Context(), c.until)
		c.cancel = cancel
		s.mu.Unlock()
		approved := false
		if s.confirm != nil {
			approved = s.confirm(wait, c.approval)
		} else {
			select {
			case <-c.approved:
				approved = true
			case <-wait.Done():
			}
		}
		cancel()
		s.mu.Lock()
		s.prompting = false
		if s.confirm != nil {
			s.promptAfter = s.now().Add(2 * time.Second)
		}
		s.expire()
		if s.closed || s.pending[in.Nonce] != c || r.Context().Err() != nil || !s.now().Before(c.until) {
			fail(w, 401, "expired_challenge")
			return
		}
		if !approved {
			fail(w, 403, "not_approved")
			return
		}
	}
	// Capacity can change during the operator's decision. Never save a new
	// grant without room to give the requesting tab its session.
	if len(s.sessions) >= maxSessions {
		fail(w, 429, "browser_busy")
		return
	}
	if c.approved != nil {
		if len(s.grants) >= maxDevices {
			fail(w, 409, "browser_limit")
			return
		}
		c.ID = randomID()
		c.Added = s.now().UTC()
		c.Expires = c.Added.Add(temporaryLife)
		if c.Remember {
			c.Expires = c.Added.Add(deviceLife)
			next := maps.Clone(s.grants)
			next[c.ID] = c.grant
			if err := s.persist(next); err != nil {
				fail(w, 503, "browser_storage_unavailable")
				return
			}
		}
		s.grants[c.ID] = c.grant
	}
	secret := randomID()
	until := s.now().Add(sessionLife)
	if c.Expires.Before(until) {
		until = c.Expires
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.sessions[sha256.Sum256([]byte(secret))] = session{c.ID, until, ctx, cancel}
	send(w, 200, map[string]any{"session": secret, "device": c.Device, "presets": s.grants[c.ID].Presets, "lifetime": int(until.Sub(s.now()).Seconds())})
}

func (s *Server) manage(w http.ResponseWriter, r *http.Request, action string, in request) {
	id := in.ID
	auth := r.Header.Get("Authorization")
	current := ""
	if secret, ok := strings.CutPrefix(auth, scheme); ok {
		ss, valid := s.sessions[sha256.Sum256([]byte(secret))]
		if !valid {
			denied(w)
			return
		}
		current = ss.device
		if action == "release" {
			// A closing tab relinquishes only its session. Temporary keys
			// are tab-local, so remove those grants and their renewals too.
			if s.grants[current].Remember {
				ss.cancel()
				delete(s.sessions, sha256.Sum256([]byte(secret)))
			} else if err := s.revoke(current); err != nil {
				fail(w, 503, "browser_storage_unavailable")
				return
			}
			send(w, 200, map[string]bool{"released": true})
			return
		}
	} else if action == "release" || !hmac.Equal([]byte(auth), []byte("Bearer "+s.operator)) {
		fail(w, 401, "unauthorized")
		return
	}
	if action == "preset" {
		s.updatePreset(w, current, in)
		return
	}
	if action == "revoke" {
		if id == "" {
			fail(w, 400, "invalid_device")
			return
		}
		if err := s.revoke(id); err != nil {
			fail(w, 503, "browser_storage_unavailable")
			return
		}
		send(w, 200, map[string]bool{"revoked": true})
		return
	}
	devices := make([]Device, 0, len(s.grants))
	for _, g := range s.grants {
		devices = append(devices, g.Device)
	}
	slices.SortFunc(devices, func(a, b Device) int { return b.Added.Compare(a.Added) })
	send(w, 200, map[string]any{"devices": devices, "current": current, "presets": s.grants[current].Presets})
}
