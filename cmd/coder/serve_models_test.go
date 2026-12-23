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

func newModelsTestAPI(t *testing.T) (*httptest.Server, string) {
	t.Helper()
	state := t.TempDir()
	// Model routes use the real operator middleware and configuration files.
	// They do not need a worker or a background queue writing into TempDir.
	control := serviceControl{state: state}
	api := httptest.NewServer(control.handler("control-token", http.NotFoundHandler()))
	t.Cleanup(api.Close)
	return api, state
}

func TestModelsConfigRoundTripMasksKeys(t *testing.T) {
	api, state := newModelsTestAPI(t)
	url := api.URL + "/coder/v1/config/models"

	code, body := serviceControlRequest(t, api.Client(), "GET", url, "control-token", nil)
	if code != http.StatusOK {
		t.Fatalf("initial get %d: %s", code, body)
	}
	var initial serviceModelsView
	if err := json.Unmarshal(body, &initial); err != nil {
		t.Fatal(err)
	}
	if len(initial.Providers) != 0 || initial.DefaultModel != "" {
		t.Fatalf("fresh state must be empty: %+v", initial)
	}

	key := "sk-test1234567890abcdef"
	write := map[string]any{
		"default_model": "openai:gpt-5-mini",
		"providers": map[string]any{
			"openai": map[string]any{"api_key": key, "base_url": ""},
		},
	}
	code, body = serviceControlRequest(t, api.Client(), "PUT", url, "control-token", write)
	if code != http.StatusOK {
		t.Fatalf("put %d: %s", code, body)
	}
	if strings.Contains(string(body), key) {
		t.Fatal("response must never echo raw key material")
	}
	var view serviceModelsView
	if err := json.Unmarshal(body, &view); err != nil {
		t.Fatal(err)
	}
	openai := view.Providers["openai"]
	if !openai.Configured || openai.KeyPreview == "" || strings.Contains(openai.KeyPreview, key[6:20]) {
		t.Fatalf("key preview must be masked: %+v", openai)
	}
	if view.DefaultModel != "openai:gpt-5-mini" {
		t.Fatalf("default model = %q", view.DefaultModel)
	}

	// The file itself must hold the real key with owner-only permissions below
	// the protected sessions subtree.
	raw, err := os.ReadFile(t3.ModelConfigPath(filepath.Join(state, "threads3")))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), key) {
		t.Fatal("file must persist the real key")
	}
	info, err := os.Lstat(t3.ModelConfigPath(filepath.Join(state, "threads3")))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("file perm = %o", info.Mode().Perm())
	}
}

func TestModelsConfigKeyPreservationSemantics(t *testing.T) {
	api, state := newModelsTestAPI(t)
	url := api.URL + "/coder/v1/config/models"
	configPath := t3.ModelConfigPath(filepath.Join(state, "threads3"))
	key := "sk-preserve-me"
	put := func(body map[string]any) (int, []byte) {
		return serviceControlRequest(t, api.Client(), "PUT", url, "control-token", body)
	}
	readKey := func() string {
		loaded, err := t3.LoadModelConfig(filepath.Join(state, "threads3"))
		if err != nil {
			t.Fatal(err)
		}
		return loaded.Providers["openai"].APIKey
	}
	if code, body := put(map[string]any{
		"default_model": "openai:gpt-5-mini",
		"providers":     map[string]any{"openai": map[string]any{"api_key": key}},
	}); code != http.StatusOK {
		t.Fatalf("seed put %d: %s", code, body)
	}
	if got := readKey(); got != key {
		t.Fatalf("seed key = %q", got)
	}
	// Absent api_key preserves the stored credential: the settings form only
	// ever round-trips masked previews, so preservation is the safe default
	// for edits that touch other fields.
	if code, body := put(map[string]any{
		"default_model": "openai:gpt-5-mini",
		"providers":     map[string]any{"openai": map[string]any{"base_url": "https://proxy.example.com/v1"}},
	}); code != http.StatusOK {
		t.Fatalf("preserve put %d: %s", code, body)
	}
	if got := readKey(); got != key {
		t.Fatalf("absent api_key must preserve the stored key, got %q", got)
	}
	// An explicit empty key clears the credential; an entry left without key
	// and without base URL is dropped entirely rather than accumulating a
	// keyless stub.
	empty := ""
	if code, body := put(map[string]any{
		"default_model": "openai:gpt-5-mini",
		"providers":     map[string]any{"openai": map[string]any{"api_key": &empty}},
	}); code != http.StatusOK {
		t.Fatalf("clear put %d: %s", code, body)
	}
	if got := readKey(); got != "" {
		t.Fatalf("explicit empty key must clear, got %q", got)
	}
	loaded, err := t3.LoadModelConfig(filepath.Join(state, "threads3"))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := loaded.Providers["openai"]; ok {
		t.Fatal("keyless and url-less entries must be dropped")
	}
	if raw, err := os.ReadFile(configPath); err != nil || strings.Contains(string(raw), key) {
		t.Fatalf("cleared key must not persist: err=%v", err)
	}
}

func TestModelsConfigRejectsUnauthenticated(t *testing.T) {
	api, _ := newModelsTestAPI(t)
	url := api.URL + "/coder/v1/config/models"
	if code, _ := serviceControlRequest(t, api.Client(), "GET", url, "", nil); code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated get = %d", code)
	}
	if code, _ := serviceControlRequest(t, api.Client(), "PUT", url, "", map[string]any{}); code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated put = %d", code)
	}
}

func TestModelsConfigRejectsInvalidProvider(t *testing.T) {
	api, _ := newModelsTestAPI(t)
	url := api.URL + "/coder/v1/config/models"
	code, body := serviceControlRequest(t, api.Client(), "PUT", url, "control-token", map[string]any{
		"default_model": "",
		"providers":     map[string]any{"Bad Name": map[string]any{"api_key": "x"}},
	})
	if code != http.StatusBadRequest {
		t.Fatalf("invalid provider name %d: %s", code, body)
	}
}

func TestModelsTestEndpointValidation(t *testing.T) {
	api, _ := newModelsTestAPI(t)
	url := api.URL + "/coder/v1/config/models/test"
	if code, _ := serviceControlRequest(t, api.Client(), "POST", url, "", map[string]string{"model": "openai:gpt-5"}); code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated test = %d", code)
	}
	code, body := serviceControlRequest(t, api.Client(), "POST", url, "control-token", map[string]string{"model": ""})
	if code != http.StatusBadRequest {
		t.Fatalf("empty model %d: %s", code, body)
	}
}

func TestLiveModelDefaults(t *testing.T) {
	for _, name := range []string{"THREADS3_PROVIDER", "OPENAI_API_KEY", "GEMINI_API_KEY", "GOOGLE_API_KEY", "ANTHROPIC_API_KEY"} {
		t.Setenv(name, "")
	}
	api, state := newModelsTestAPI(t)
	check := func(want, source string, needsSetup bool) {
		t.Helper()
		code, body := serviceControlRequest(t, api.Client(), "GET", api.URL+"/coder/v1/service", "control-token", nil)
		var info struct {
			Source string `json:"model_source"`
			Model  string `json:"default_model"`
			Setup  bool   `json:"model_setup_required"`
		}
		if code != http.StatusOK || json.Unmarshal(body, &info) != nil || info.Model != want || info.Source != source || info.Setup != needsSetup {
			t.Fatalf("service defaults %d: %s", code, body)
		}
	}
	check("", "auto", true)
	c := serviceControl{state: state}
	for _, model := range []string{"openai:first", "openai:second"} {
		code, body := serviceControlRequest(t, api.Client(), "PUT", api.URL+"/coder/v1/config/models", "control-token", map[string]any{
			"default_model": model, "providers": map[string]any{"openai": map[string]any{"api_key": "local-fixture"}},
		})
		if code != http.StatusOK {
			t.Fatalf("saving config %d: %s", code, body)
		}
		check(model, "saved", false)
		if got, err := c.modelForNewTask(""); err != nil || got != model {
			t.Fatalf("new session model %q: %v", got, err)
		}
	}
	c.launch.Model = "openai:pinned"
	rec := httptest.NewRecorder()
	c.serviceInfo(rec, httptest.NewRequest(http.MethodGet, "/coder/v1/service", nil))
	var info map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &info); err != nil || info["model_source"] != "launch" || info["default_model"] != c.launch.Model {
		t.Fatalf("pinned model source: %s", rec.Body)
	}
	if got, err := c.modelForNewTask(""); err != nil || got != c.launch.Model {
		t.Fatalf("service model %q: %v", got, err)
	}
	if got, err := c.modelForNewTask("openai:task"); err != nil || got != "openai:task" {
		t.Fatalf("task model %q: %v", got, err)
	}
}
