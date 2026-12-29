package t3

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/threads3/coder/internal/team"
	"github.com/threads3/threads3/integrations/model/provider"
	"github.com/threads3/threads3/model"
	"github.com/threads3/threads3/schema"
)

// Model configuration is operator-owned durable state living below the
// sessions subtree so agent shell commands cannot read the provider keys it
// contains (x/code denies shell reads there). Every coder entry point —
// interactive CLI, headless CLI, service workers — resolves provider
// credentials through it: real environment variables win, configured values
// fill the gaps. The file is optional; absence preserves the historical
// env-only resolution exactly.

// ModelConfigPath is the fixed model configuration location inside the
// threads3 config dir. A fixed path matters for the same reason as the
// service store config: a configurable path could relocate credentials
// outside the protected sessions subtree.
func ModelConfigPath(configDir string) string {
	return filepath.Join(configDir, "sessions", "models.json")
}

const modelConfigMaxBytes = 64 * 1024

// ModelProviderConfig carries one provider's operator-configured endpoint
// settings. APIKey is write-only over the wire: the console API never returns
// it, it round-trips only when the operator explicitly sets a new one.
type ModelProviderConfig struct {
	APIKey  string `json:"api_key,omitempty"`
	BaseURL string `json:"base_url,omitempty"`
}

// ModelConfig is the durable operator model configuration.
type ModelConfig struct {
	DefaultModel string                         `json:"default_model,omitempty"`
	Providers    map[string]ModelProviderConfig `json:"providers,omitempty"`
}

// ValidateModelProviderName reports whether a provider name is safe as a
// configuration key. It must synthesize a valid environment variable prefix
// and must not confuse the spec parser (which splits provider:model on the
// first colon).
func ValidateModelProviderName(name string) error {
	if name == "" {
		return errors.New("provider name must not be empty")
	}
	if len(name) > 64 {
		return fmt.Errorf("provider name %q exceeds 64 characters", name)
	}
	for i, r := range name {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
		case r == '-' || r == '_':
			if i == 0 {
				return fmt.Errorf("provider name %q must start with a letter or digit", name)
			}
		default:
			return fmt.Errorf("provider name %q may contain only lowercase letters, digits, '-' and '_'", name)
		}
	}
	return nil
}

// validateModelConfig enforces the structural contract before anything is
// persisted or applied. Error text never echoes key material.
func validateModelConfig(cfg ModelConfig) error {
	for name, provider := range cfg.Providers {
		if err := ValidateModelProviderName(name); err != nil {
			return err
		}
		if len(provider.APIKey) > 4096 {
			return fmt.Errorf("provider %q api key exceeds 4096 bytes", name)
		}
		if len(provider.BaseURL) > 2048 {
			return fmt.Errorf("provider %q base URL exceeds 2048 bytes", name)
		}
		if provider.BaseURL != "" && !strings.Contains(provider.BaseURL, "://") {
			return fmt.Errorf("provider %q base URL must be an absolute URL with a scheme", name)
		}
	}
	if cfg.DefaultModel != "" {
		// Deliberately shallow validation: full resolution requires provider
		// credentials, which this very file may be supplying for the first
		// time, and provider-only specs ("openai") are legitimate. What can be
		// rejected honestly is whitespace, which no provider or model name
		// contains, and excessive length. The console's test button surfaces
		// real resolution errors against live credentials instead.
		if strings.ContainsAny(cfg.DefaultModel, " \t\n") {
			return errors.New("default model must not contain whitespace")
		}
		if len(cfg.DefaultModel) > 256 {
			return errors.New("default model exceeds 256 characters")
		}
	}
	return nil
}

// LoadModelConfig reads the optional operator model configuration. Absence is
// not an error and yields the zero configuration. A present file is strict in
// the same way as the service store config: owner-only, regular, one JSON
// object, no unknown fields.
func LoadModelConfig(configDir string) (ModelConfig, error) {
	path := ModelConfigPath(configDir)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return ModelConfig{}, nil
	}
	if err != nil {
		return ModelConfig{}, fmt.Errorf("inspect model config: %w", err)
	}
	if !info.Mode().IsRegular() {
		return ModelConfig{}, fmt.Errorf("model config %q is not a regular file", path)
	}
	if info.Mode().Perm()&0o077 != 0 {
		return ModelConfig{}, fmt.Errorf("model config %q must not be readable or writable by group/other users", path)
	}
	if info.Size() > modelConfigMaxBytes {
		return ModelConfig{}, fmt.Errorf("model config %q exceeds %d bytes", path, modelConfigMaxBytes)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return ModelConfig{}, fmt.Errorf("read model config: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var cfg ModelConfig
	if err := decoder.Decode(&cfg); err != nil {
		return ModelConfig{}, fmt.Errorf("parse model config: %w", err)
	}
	var extra json.RawMessage
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return ModelConfig{}, errors.New("model config must contain exactly one JSON object")
	}
	if err := validateModelConfig(cfg); err != nil {
		return ModelConfig{}, fmt.Errorf("model config: %w", err)
	}
	return cfg, nil
}

// WriteModelConfig validates and atomically replaces the model configuration
// with owner-only permissions. The write goes through a sibling temporary
// file plus rename so a crash never leaves a truncated credential file that
// could later be mistaken for intentional configuration.
func WriteModelConfig(configDir string, cfg ModelConfig) error {
	if err := validateModelConfig(cfg); err != nil {
		return fmt.Errorf("model config: %w", err)
	}
	path := ModelConfigPath(configDir)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create model config directory: %w", err)
	}
	raw, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return fmt.Errorf("encode model config: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".models-*.tmp")
	if err != nil {
		return fmt.Errorf("create model config temporary file: %w", err)
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("protect model config temporary file: %w", err)
	}
	if _, err := tmp.Write(append(raw, '\n')); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write model config temporary file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close model config temporary file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("replace model config: %w", err)
	}
	return nil
}

// modelConfigFingerprint identifies the on-disk configuration revision. Agent
// construction caches include it so that rotating a key or editing an endpoint
// rebuilds affected agents even when the provider:model spec itself did not
// change. Absence fingerprints as the empty string.
func modelConfigFingerprint(configDir string) string {
	info, err := os.Lstat(ModelConfigPath(configDir))
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%d:%d", info.ModTime().UnixNano(), info.Size())
}

// modelEnvName replicates the provider package's environment variable prefix
// mapping: lowercase letters uppercase, digits keep, everything else becomes
// an underscore. Keeping the derivation identical matters because the overlay
// below synthesizes exactly the variables provider resolution reads.
func modelEnvName(provider string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z':
			return r - 'a' + 'A'
		case r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			return r
		}
		return '_'
	}, provider)
}

// modelConfigGetenv overlays the operator model configuration onto the
// environment for one provider. Real environment variables always win;
// configured values fill gaps under the exact variable names the provider
// package reads. The overlay is scoped to the spec's own provider so a
// deepseek key can never leak into an openai request merely because both are
// configured.
func modelConfigGetenv(loaded ModelConfig, providerName string, getenv func(string) string) func(string) string {
	base := getenv
	if base == nil {
		base = os.Getenv
	}
	providerCfg, ok := loaded.Providers[strings.ToLower(providerName)]
	if !ok {
		return base
	}
	prefix := modelEnvName(providerName)
	return func(key string) string {
		if value := base(key); value != "" {
			return value
		}
		switch key {
		case prefix + "_API_KEY":
			return providerCfg.APIKey
		case prefix + "_BASE_URL":
			return providerCfg.BaseURL
		}
		return ""
	}
}

// openModel resolves and opens one provider:model spec with the operator
// model configuration applied. A malformed configuration is an error rather
// than silently ignored env-only resolution: the operator edited a credential
// file and must not be misled into thinking it is in effect when it is not.
func openModel(cfg Config, spec string) (model.Model, error) {
	loaded, err := LoadModelConfig(cfg.ConfigDir)
	if err != nil {
		return nil, err
	}
	return openModelLoaded(cfg, spec, loaded)
}

// A hosted team shares a process with its operator, never the operator's
// provider keys or endpoint overrides. Apply this even to a missing file,
// to a side question and to a model probe, not just to task creation.
func modelLookup(dir string, loaded ModelConfig, providerName string) func(string) string {
	var env func(string) string
	if team.SpaceHome(filepath.Dir(dir)) {
		env = func(string) string { return "" }
	}
	return modelConfigGetenv(loaded, providerName, env)
}

func openModelLoaded(cfg Config, spec string, loaded ModelConfig) (model.Model, error) {
	providerName, _, _ := strings.Cut(strings.TrimSpace(spec), ":")
	getenv := modelLookup(cfg.ConfigDir, loaded, providerName)
	if cfg.SessionStore == nil {
		return provider.OpenWith(spec, provider.Options{Getenv: getenv})
	}
	// Only the service invocation wrapper sets a log scope. A model probe,
	// an independent side question and a local CLI session have no such scope.
	keys := new(modelLogCredentials)
	m, err := provider.OpenWith(spec, provider.Options{Getenv: keys.observe(getenv)})
	if err != nil {
		return nil, err
	}
	return withModelCapture(m, keys), nil
}

// DefaultModel resolves the model spec an entry point should use when its
// --model flag was left empty: the operator-configured default first, then
// the historical empty string meaning environment-based provider selection.
func DefaultModel(configDir string) (string, error) {
	loaded, err := LoadModelConfig(configDir)
	if err != nil {
		return "", err
	}
	return loaded.DefaultModel, nil
}

// ResolveModelWithConfig normalizes a provider:model spec the way ResolveModel
// does, except provider resolution reads credentials through the operator
// model configuration overlay. The distinction matters for first-run setup:
// an anthropic spec must not fail validation with "ANTHROPIC_API_KEY not set"
// when the operator has just configured that very key in models.json instead
// of the environment.
func ResolveModelWithConfig(configDir, spec string) (string, error) {
	loaded, err := LoadModelConfig(configDir)
	if err != nil {
		return "", err
	}
	return ResolveModelSettings(configDir, loaded, spec)
}

// ResolveModelSettings validates a proposed setting under the destination
// space's actual credential policy without making a request or writing it.
func ResolveModelSettings(configDir string, loaded ModelConfig, spec string) (string, error) {
	providerName, modelName, _ := strings.Cut(strings.TrimSpace(spec), ":")
	resolved, err := provider.Resolve(modelLookup(configDir, loaded, providerName), providerName, modelName, "", "")
	if err != nil {
		return "", err
	}
	return resolved.ProviderName + ":" + resolved.Model, nil
}

// ProbeModelConfig opens spec through the operator configuration overlay and
// runs one minimal completion. It backs the console's connection test: format
// validation alone cannot distinguish a mistyped key from a working one, and
// surfacing the provider's own error here beats discovering it minutes later
// inside a workspace transcript. Provider clients never echo key material in
// errors, so the error text is safe to return to the console.
func ProbeModelConfig(ctx context.Context, configDir, spec, overrideKey, overrideBaseURL string) error {
	cfg := Config{ConfigDir: configDir}
	loaded, err := LoadModelConfig(configDir)
	if err != nil {
		return err
	}
	providerName, _, _ := strings.Cut(strings.TrimSpace(spec), ":")
	if (overrideBaseURL != "" || overrideKey != "") && loaded.Providers == nil {
		loaded.Providers = make(map[string]ModelProviderConfig)
	}
	if overrideKey != "" {
		// A key typed into the settings form but not yet saved must still reach
		// the probe: testing before saving is exactly the operator flow the
		// console's test button exists for.
		entry := loaded.Providers[strings.ToLower(providerName)]
		entry.APIKey = overrideKey
		loaded.Providers[strings.ToLower(providerName)] = entry
	}
	if overrideBaseURL != "" {
		entry := loaded.Providers[strings.ToLower(providerName)]
		entry.BaseURL = overrideBaseURL
		loaded.Providers[strings.ToLower(providerName)] = entry
	}
	m, err := openModelLoaded(cfg, spec, loaded)
	if err != nil {
		return err
	}
	stream, err := m.Stream(ctx, &model.Request{
		Messages:        []schema.Message{{Role: schema.RoleUser, Content: []schema.Block{{Type: schema.BlockText, Text: "ping"}}}},
		MaxOutputTokens: 1,
	})
	if err != nil {
		return err
	}
	for {
		_, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
	}
}
