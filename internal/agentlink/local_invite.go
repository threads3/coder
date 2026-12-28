package agentlink

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"
)

var ErrIntakePaused = errors.New("host is not accepting new devices")

// LocalInvite is for an authenticated terminal on the host. The CLI pins
// this state's on-disk service certificate before sending the operator
// credential. No request or credential can be redirected to a peer.
func (l *Links) LocalInvite(ctx context.Context, port int, operator, name string) (string, error) {
	if port < 1024 || port > 65535 || !validName(name) || operator == "" {
		return "", ErrInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	l.mu.Lock()
	identity, err := l.certificate(ctx)
	l.mu.Unlock()
	if err != nil {
		return "", ErrUnavailable
	}
	cert, err := x509.ParseCertificate(identity.Certificate[0])
	if err != nil {
		return "", ErrUnavailable
	}
	tr := pinnedTransport(identity, cert, port)
	defer tr.CloseIdleConnections()
	body, err := json.Marshal(map[string]string{"name": name})
	if err != nil {
		return "", ErrInvalid
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+serviceName+"/local-invite", bytes.NewReader(body))
	if err != nil {
		return "", ErrInvalid
	}
	req.Header.Set("Authorization", "Bearer "+operator)
	req.Header.Set("Content-Type", "application/json")
	res, err := tr.RoundTrip(req)
	if err != nil {
		return "", linkError(err)
	}
	defer res.Body.Close()
	switch res.StatusCode {
	case http.StatusUnauthorized:
		return "", ErrDenied
	case http.StatusConflict:
		return "", ErrIntakePaused
	case http.StatusCreated:
	default:
		return "", ErrUnavailable
	}
	var reply struct{ Code string }
	data, err := io.ReadAll(io.LimitReader(res.Body, 4097))
	if err != nil || len(data) > 4096 || json.Unmarshal(data, &reply) != nil {
		return "", ErrUnavailable
	}
	// Accept only an invitation to the same host. Never print arbitrary
	// response text or terminal control characters to the SSH session.
	encoded, secret, ok := strings.Cut(reply.Code, ".")
	if !ok || encoded != base64.RawURLEncoding.EncodeToString(cert.Raw) || len(secret) < 20 || len(secret) > 128 ||
		strings.Trim(secret, "ABCDEFGHIJKLMNOPQRSTUVWXYZ234567") != "" {
		return "", ErrMismatch
	}
	return reply.Code, nil
}
