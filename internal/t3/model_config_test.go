package t3

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeModelConfigFile(t *testing.T, configDir, body string, perm os.FileMode) string {
	t.Helper()
	path := ModelConfigPath(configDir)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), perm); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadModelConfigAbsentIsZero(t *testing.T) {
	cfg, err := LoadModelConfig(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DefaultModel != "" || len(cfg.Providers) != 0 {
		t.Fatalf("absent config must be zero, got %+v", cfg)
	}
}

func TestModelConfigRoundTrip(t *testing.T) {
	dir := t.TempDir()
	want := ModelConfig{
		DefaultModel: "openai:gpt-5-mini",
		Providers: map[string]ModelProviderConfig{
			"openai":   {APIKey: "sk-test", BaseURL: "https://example.com/v1"},
			"deepseek": {APIKey: "ds-test"},
		},
	}
	if err := WriteModelConfig(dir, want); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(ModelConfigPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("config file perm = %o, want 600", info.Mode().Perm())
	}
	got, err := LoadModelConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	if got.DefaultModel != want.DefaultModel {
		t.Fatalf("default model = %q", got.DefaultModel)
	}
	if got.Providers["openai"].APIKey != "sk-test" || got.Providers["deepseek"].APIKey != "ds-test" {
		t.Fatalf("providers mismatch: %+v", got.Providers)
	}
}

func TestLoadModelConfigRejectsGroupReadable(t *testing.T) {
	dir := t.TempDir()
	writeModelConfigFile(t, dir, `{}`, 0o644)
	if _, err := LoadModelConfig(dir); err == nil || !strings.Contains(err.Error(), "group/other") {
		t.Fatalf("expected permission error, got %v", err)
	}
}

func TestLoadModelConfigRejectsUnknownFields(t *testing.T) {
	dir := t.TempDir()
	writeModelConfigFile(t, dir, `{"default_model":"openai:gpt-5","surprise":1}`, 0o600)
	if _, err := LoadModelConfig(dir); err == nil {
		t.Fatal("unknown fields must be rejected")
	}
}

func TestValidateModelConfigRejectsBadInput(t *testing.T) {
	invalid := []ModelConfig{
		{Providers: map[string]ModelProviderConfig{"Bad Name": {APIKey: "x"}}},
		{Providers: map[string]ModelProviderConfig{"up": {BaseURL: "no-scheme"}}},
		{DefaultModel: "openai: gpt-5"}, // whitespace can never be correct
	}
	for i, cfg := range invalid {
		if err := validateModelConfig(cfg); err == nil {
			t.Fatalf("case %d must fail validation", i)
		}
	}
	valid := []ModelConfig{
		{DefaultModel: ""},                  // empty means no default
		{DefaultModel: "openai"},            // provider-only uses its default model
		{DefaultModel: "openai:gpt-5-mini"}, // full form
	}
	for i, cfg := range valid {
		if err := validateModelConfig(cfg); err != nil {
			t.Fatalf("valid case %d must pass: %v", i, err)
		}
	}
}

func TestModelConfigGetenvEnvWins(t *testing.T) {
	loaded := ModelConfig{Providers: map[string]ModelProviderConfig{
		"openai": {APIKey: "file-key", BaseURL: "https://file.example.com/v1"},
	}}
	base := func(key string) string {
		if key == "OPENAI_API_KEY" {
			return "env-key"
		}
		return ""
	}
	getenv := modelConfigGetenv(loaded, "openai", base)
	if got := getenv("OPENAI_API_KEY"); got != "env-key" {
		t.Fatalf("environment must win, got %q", got)
	}
	if got := getenv("OPENAI_BASE_URL"); got != "https://file.example.com/v1" {
		t.Fatalf("file fills gaps, got %q", got)
	}
	if got := getenv("UNRELATED"); got != "" {
		t.Fatalf("unrelated keys must stay empty, got %q", got)
	}
}

func TestModelConfigGetenvScopedToOwnProvider(t *testing.T) {
	loaded := ModelConfig{Providers: map[string]ModelProviderConfig{
		"deepseek": {APIKey: "ds-key"},
	}}
	getenv := modelConfigGetenv(loaded, "openai", func(string) string { return "" })
	if got := getenv("DEEPSEEK_API_KEY"); got != "" {
		t.Fatalf("another provider's key must never leak, got %q", got)
	}
}

func TestResolveModelWithConfigUsesFileKey(t *testing.T) {
	dir := t.TempDir()
	// Anthropic resolution errors without ANTHROPIC_API_KEY in the environment;
	// the configured key must satisfy it instead.
	t.Setenv("ANTHROPIC_API_KEY", "")
	if err := WriteModelConfig(dir, ModelConfig{
		Providers: map[string]ModelProviderConfig{"anthropic": {APIKey: "ant-file"}},
	}); err != nil {
		t.Fatal(err)
	}
	resolved, err := ResolveModelWithConfig(dir, "anthropic:claude-sonnet-5")
	if err != nil {
		t.Fatal(err)
	}
	if resolved != "anthropic:claude-sonnet-5" {
		t.Fatalf("resolved = %q", resolved)
	}
}

func TestProbeModelConfigAgainstFakeOpenAI(t *testing.T) {
	var sawAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuth = r.Header.Get("Authorization")
		w.Header().Set("content-type", "text/event-stream")
		chunk := `{"id":"x","model":"m","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"},"finish_reason":null}]}`
		_, _ = w.Write([]byte("data: " + chunk + "\n\n"))
		_, _ = w.Write([]byte("data: {\"id\":\"x\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer server.Close()
	dir := t.TempDir()
	if err := WriteModelConfig(dir, ModelConfig{
		Providers: map[string]ModelProviderConfig{
			"openai": {APIKey: "sk-probe", BaseURL: server.URL + "/v1"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := ProbeModelConfig(context.Background(), dir, "openai:gpt-5-mini", "", ""); err != nil {
		t.Fatal(err)
	}
	if sawAuth != "Bearer sk-probe" {
		t.Fatalf("authorization = %q", sawAuth)
	}
}

func TestProbeModelBeforeFirstSaveWithEndpointOnly(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "fixture")
	t.Setenv("OPENAI_BASE_URL", "")
	t.Setenv("THREADS3_OPENAI_API", "chat")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"id\":\"x\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer server.Close()
	if err := ProbeModelConfig(t.Context(), t.TempDir(), "openai:gpt-5-mini", "", server.URL+"/v1"); err != nil {
		t.Fatal(err)
	}
}

func TestProbeModelConfigOverrideKeyWins(t *testing.T) {
	var sawAuth string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuth = r.Header.Get("Authorization")
		w.Header().Set("content-type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"id\":\"x\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer server.Close()
	dir := t.TempDir()
	if err := WriteModelConfig(dir, ModelConfig{
		Providers: map[string]ModelProviderConfig{
			"openai": {APIKey: "sk-stored", BaseURL: server.URL + "/v1"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	// The unsaved form key overrides the stored one for the probe, but the env
	// var still outranks both (tested implicitly by absence here).
	if err := ProbeModelConfig(context.Background(), dir, "openai:gpt-5-mini", "sk-unsaved", ""); err != nil {
		t.Fatal(err)
	}
	if sawAuth != "Bearer sk-unsaved" {
		t.Fatalf("authorization = %q", sawAuth)
	}
}

func TestModelConfigFingerprintChangesOnWrite(t *testing.T) {
	dir := t.TempDir()
	if got := modelConfigFingerprint(dir); got != "" {
		t.Fatalf("absent config fingerprint = %q", got)
	}
	if err := WriteModelConfig(dir, ModelConfig{DefaultModel: "openai:gpt-5"}); err != nil {
		t.Fatal(err)
	}
	first := modelConfigFingerprint(dir)
	if first == "" {
		t.Fatal("present config must fingerprint non-empty")
	}
	if err := WriteModelConfig(dir, ModelConfig{DefaultModel: "openai:gpt-5-mini"}); err != nil {
		t.Fatal(err)
	}
	if modelConfigFingerprint(dir) == first {
		t.Fatal("rewrite must change the fingerprint")
	}
}

func TestWriteModelConfigAtomicPermissions(t *testing.T) {
	dir := t.TempDir()
	if err := WriteModelConfig(dir, ModelConfig{DefaultModel: "openai:gpt-5"}); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Dir(ModelConfigPath(dir)))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".models-") {
			t.Fatalf("temporary file %q left behind", entry.Name())
		}
	}
	raw, err := os.ReadFile(ModelConfigPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	var probe json.RawMessage
	if err := json.Unmarshal(raw, &probe); err != nil {
		t.Fatalf("written file is not json: %v", err)
	}
}

func TestSpaceModelLookup(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "operator-key")
	t.Setenv("OPENAI_BASE_URL", "https://personal.invalid/v1")
	root := t.TempDir()
	dir := filepath.Join(root, "spaces", strings.Repeat("a", 32), "threads3")
	if _, err := ResolveModelWithConfig(dir, "openai:new"); err == nil {
		t.Fatal("team unexpectedly used operator credentials")
	}
	if _, err := ResolveModelWithConfig(filepath.Join(root, "threads3"), "openai:new"); err != nil {
		t.Fatalf("personal credentials no longer work: %v", err)
	}
	model := ModelConfig{DefaultModel: "openai:team", Providers: map[string]ModelProviderConfig{"openai": {APIKey: "team-key", BaseURL: "https://team.invalid/v1"}}}
	if err := WriteModelConfig(dir, model); err != nil {
		t.Fatal(err)
	}
	lookup := modelLookup(dir, model, "openai")
	if lookup("OPENAI_API_KEY") != "team-key" || lookup("OPENAI_BASE_URL") != "https://team.invalid/v1" || lookup("HOME") != "" {
		t.Fatal("operator environment leaked into mounted space")
	}
	if _, err := ResolveModelWithConfig(dir, model.DefaultModel); err != nil {
		t.Fatal(err)
	}
}
