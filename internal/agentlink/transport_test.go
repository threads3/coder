package agentlink

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func root(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func host(t *testing.T, l *Links) int {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		l.Channel(w, r, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" || r.TLS == nil {
				t.Error("credentials escaped")
			}
			_, _ = w.Write([]byte(r.URL.RequestURI()))
			if r.URL.Path == "/live" {
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}
		}), nil)
	}))
	t.Cleanup(s.Close)
	t.Cleanup(l.Close)
	return s.Listener.Addr().(*net.TCPAddr).Port
}

func TestPairedServiceLifecycle(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	local, remote := New(root(t)), New(root(t))
	t.Cleanup(local.Close)
	port := host(t, remote)
	code, _, err := remote.Invite(ctx, "My laptop")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := local.Pair(ctx, "Cloud", port, ""); !errors.Is(err, ErrInvalid) {
		t.Fatal(err)
	}
	pair, err := local.Pair(ctx, "Cloud", port, code)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = New(root(t)).Pair(ctx, "Replay", port, code); !errors.Is(err, ErrDenied) {
		t.Fatalf("replay: %v", err)
	}
	if _, err = remote.Pair(ctx, "Self", port, code); !errors.Is(err, ErrMismatch) {
		t.Fatal(err)
	}
	check := func(l *Links) {
		t.Helper()
		r, err := l.Send(ctx, pair.ID, "GET", "/ping?q=red", nil)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Body.Close()
		data, err := io.ReadAll(r.Body)
		if err != nil || string(data) != "/ping?q=red" {
			t.Fatalf("ping = %q %v", data, err)
		}
	}
	check(local)
	local.Close()
	fresh := New(local.state)
	defer fresh.Close()
	check(fresh)
	wrong := New(root(t))
	wrongPort := host(t, wrong)
	if _, _, err := wrong.Invite(ctx, "Another"); err != nil {
		t.Fatal(err)
	}
	if err := fresh.Remap(ctx, pair.ID, wrongPort); !errors.Is(err, ErrMismatch) {
		t.Fatalf("wrong identity: %v", err)
	}
	// A failed port change preserves both the live connection and the
	// stored address. Neither is allowed to switch to the wrong service.
	check(fresh)
	afterFailure := New(local.state)
	check(afterFailure)
	afterFailure.Close()
	remote.Close()
	restarted := New(remote.state)
	if err := fresh.Remap(ctx, pair.ID, host(t, restarted)); err != nil {
		t.Fatal(err)
	}
	check(fresh)
	live, err := fresh.Send(ctx, pair.ID, "GET", "/live", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := fresh.Remove(ctx, pair.ID, false); err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(live.Body)
	live.Body.Close()
	if ctx.Err() != nil {
		t.Fatal("forgetting the host left a live response")
	}
	code, _, err = restarted.Invite(ctx, "My laptop")
	if err != nil {
		t.Fatal(err)
	}
	peer, err := fresh.Pair(ctx, "Cloud", host(t, restarted), code)
	if err != nil || peer.ID != pair.ID {
		t.Fatalf("re-pair: %v", err)
	}
	_, devices, err := restarted.List()
	if err != nil || len(devices) != 1 || devices[0].Name != "My laptop" {
		t.Fatalf("devices %v: %v", devices, err)
	}
	stream, err := fresh.Send(ctx, pair.ID, "GET", "/live", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Body.Close()
	if err := restarted.Remove(ctx, devices[0].ID, true); err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(stream.Body)
	if ctx.Err() != nil {
		t.Fatal("revocation did not terminate the stream")
	}
	if _, err := fresh.Send(ctx, pair.ID, "GET", "/ping", nil); !errors.Is(err, ErrDenied) {
		t.Fatalf("revocation must be distinct from an outage: %v", err)
	}
	if err := fresh.Remove(ctx, pair.ID, false); err != nil {
		t.Fatal(err)
	}
	if _, err := fresh.Send(ctx, pair.ID, "GET", "/ping", nil); !errors.Is(err, ErrUnknown) {
		t.Fatal(err)
	}
}

func TestExpiredInvitationAndUnsafeState(t *testing.T) {
	l := New(root(t))
	defer l.Close()
	ctx := t.Context()
	if _, _, err := l.Invite(ctx, "laptop"); err != nil {
		t.Fatal(err)
	}
	l.offer.expires = time.Now().Add(-time.Second)
	if _, err := l.accept(ctx, "other", l.offer.secret); !errors.Is(err, ErrDenied) {
		t.Fatal("expired code admitted")
	}
	if err := os.Chmod(filepath.Join(l.dir(), "identity.json"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := New(l.state).Invite(ctx, "laptop"); err == nil {
		t.Fatal("insecure key permissions")
	}
}
