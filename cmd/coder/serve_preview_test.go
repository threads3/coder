package main

import (
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

func TestConsolePreviewStylePolicyIsPerDocument(t *testing.T) {
	var previous string
	for _, path := range []string{"/coder/console/", "/coder/console/console.html"} {
		resp := httptest.NewRecorder()
		serviceControl{}.serveConsoleAsset(resp, httptest.NewRequest("GET", path, nil))
		policy := resp.Header().Get("Content-Security-Policy")
		match := regexp.MustCompile(`style-src 'self' 'nonce-([a-f0-9]{32})'`).FindStringSubmatch(policy)
		if len(match) != 2 || match[1] == previous || !strings.Contains(resp.Body.String(), `nonce="`+match[1]+`"`) {
			t.Fatalf("missing or reused document style nonce %q", policy)
		}
		if strings.Contains(policy, "unsafe-inline") || strings.Contains(policy, "unsafe-eval") ||
			!strings.Contains(policy, "script-src 'self';") || resp.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("unexpected console policy %q", policy)
		}
		previous = match[1]
	}
	js := httptest.NewRecorder()
	serviceControl{}.serveConsoleAsset(js, httptest.NewRequest("GET", "/coder/console/console_preview.js", nil))
	if js.Code != 200 || js.Header().Get("Content-Security-Policy") != consoleCSP ||
		!strings.HasPrefix(js.Header().Get("Content-Type"), "text/javascript") || js.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("unexpected preview asset response %d %+v", js.Code, js.Header())
	}
}
