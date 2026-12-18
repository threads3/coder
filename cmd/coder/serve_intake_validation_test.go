package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/threads3/coder/internal/t3"
)

// The intake validation contract is the console's inline-error surface: every
// operator-correctable repo input failure must carry the machine field/code
// pair so the form can attach it to the exact input instead of a toast.
func TestServiceControlIntakeRepoValidation(t *testing.T) {
	state := coderTestRoot(t)
	store, err := t3.OpenServiceStore(t3.ServiceStorePath(state))
	if err != nil {
		t.Fatal(err)
	}
	service, err := t3.NewService(t3.ServiceConfig{Store: store, DisableWorkers: true, Token: "control-token"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer service.Close()
	control := serviceControl{state: state, service: service}
	api := httptest.NewServer(control.handler("control-token", service.Handler()))
	defer api.Close()

	cases := []struct {
		name string
		repo string
		code string
	}{
		{"relative path", "relative/path", "repo_not_absolute"},
		{"missing absolute path", filepath.Join(t.TempDir(), "does-not-exist"), "repo_not_found"},
	}
	fileRepo := filepath.Join(t.TempDir(), "a-file")
	if err := os.WriteFile(fileRepo, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases = append(cases, struct {
		name string
		repo string
		code string
	}{"repo is a file", fileRepo, "repo_not_directory"})

	for _, tc := range cases {
		code, body := serviceControlRequest(t, api.Client(), "POST", api.URL+"/coder/v1/tasks/intake", "control-token", map[string]string{"repo": tc.repo, "prompt": "run"})
		if code != http.StatusBadRequest {
			t.Fatalf("%s: status %d: %s", tc.name, code, body)
		}
		var payload map[string]string
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Fatalf("%s: decode error body: %v", tc.name, err)
		}
		if payload["code"] != tc.code || payload["field"] != "repo" {
			t.Fatalf("%s: field/code = %q/%q, want repo/%q in %s", tc.name, payload["field"], payload["code"], tc.code, body)
		}
		if strings.TrimSpace(payload["error"]) == "" {
			t.Fatalf("%s: validation error must carry operator-readable copy: %s", tc.name, body)
		}
	}
}
