package main

import (
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestGuidedConsoleLoginCommand(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for _, tc := range []struct {
		dir, token string
		guided     bool
	}{
		{".coder-agent-17823", "operator-token", true},
		{".coder-agent-17823", "custom-token", false},
		{"other/.coder-agent-17823", "operator-token", false},
		{".coder-agent-017823", "operator-token", false},
		{".coder-agent-99999", "operator-token", false},
		{".coder-agent-443", "operator-token", false},
		{".coder-agent-17823$HOME", "operator-token", false},
		{"personal-service", "operator-token", false},
	} {
		state := filepath.Join(home, tc.dir, "state")
		c := serviceControl{state: state, tokenFile: filepath.Join(state, "threads3", "sessions", "service", tc.token)}
		res := httptest.NewRecorder()
		c.serveConsoleAsset(res, httptest.NewRequest("GET", "/coder/console/?via=ssh&port=9999", nil))
		page := res.Body.String()
		if strings.Contains(page, home) || strings.Contains(page, "custom-token") || strings.Contains(page, ".coder-agent-9999/") {
			t.Errorf("exposed a private path or query parameter in the login page for %q", tc.dir)
		}
		cmd := `cat "$HOME/.coder-agent-17823/state/threads3/sessions/service/operator-token"`
		if strings.Contains(page, `data-token-source="custom"`) != (tc.token != "operator-token") {
			t.Errorf("unexpected custom file hint for %q with token %q", tc.dir, tc.token)
		}
		if strings.Contains(page, cmd) != tc.guided || strings.Contains(page, `cat "${CODER_HOME:-`) == tc.guided {
			t.Errorf("wrong operator token hint for %q with token %q", tc.dir, tc.token)
		}
	}
}

func TestLocalLaunchLoginCommand(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for _, dir := range []string{"coder-local", "coder", "coder-local-other", "test/coder-local"} {
		state := filepath.Join(home, ".local", "state", dir)
		c := serviceControl{state: state, tokenFile: filepath.Join(state, "threads3", "sessions", "service", "operator-token")}
		res := httptest.NewRecorder()
		c.serveConsoleAsset(res, httptest.NewRequest("GET", "/coder/console/", nil))
		page := res.Body.String()
		cmd := `cat "$HOME/.local/state/coder-local/threads3/sessions/service/operator-token"`
		if strings.Contains(page, cmd) != (dir == "coder-local") || strings.Contains(page, home) {
			t.Fatalf("incorrect local launcher hint for %q", dir)
		}
	}
}
