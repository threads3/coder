package browserauth

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"strings"
	"time"
)

func approvalMAC(operator, addr, nonce string, remember bool) string {
	return mac(operator, "approve", addr, []byte(fmt.Sprintf("%s\n%t", nonce, remember)))
}

// Approve confirms just one visible terminal request. The argument identifies
// a pending public key and the MAC binds this service and the user's selected
// lifetime. Even a process occupying the port never receives a bearer token.
func Approve(ctx context.Context, addr, operator, nonce string, remember bool) error {
	ap, err := netip.ParseAddrPort(addr)
	encoded, ok := strings.CutPrefix(nonce, "b_")
	raw, keyErr := encoding.DecodeString(encoded)
	if err != nil || !ap.Addr().IsLoopback() || ap.Addr().Zone() != "" || ap.Port() == 0 || ap.String() != addr ||
		!ok || keyErr != nil || len(raw) != 32 || encoded != encoding.EncodeToString(raw) || len(operator) < 32 {
		return errors.New("expected a literal loopback address, service credential and current browser request")
	}
	b, err := json.Marshal(request{Nonce: nonce, Remember: remember, Signature: approvalMAC(operator, addr, nonce, remember)})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+addr+prefix+"approve", bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	client := http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("cannot reach the local Coder service")
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return errors.New("browser request expired or did not match this service or duration")
	}
	return nil
}
