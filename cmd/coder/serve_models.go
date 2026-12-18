package main

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/threads3/coder/internal/t3"
)

// Console model configuration endpoints. The operator token already gates
// every write; the additional boundary enforced here is secrecy of key
// material in the read direction: configured keys never leave the service in
// response bodies, only their presence and a short preview do. Writes use
// key-preserving merge semantics so a settings form round-tripping masked
// values cannot silently erase credentials it never saw.

type serviceModelProviderView struct {
	Configured bool   `json:"configured"`
	KeyPreview string `json:"key_preview,omitempty"`
	BaseURL    string `json:"base_url,omitempty"`
	// EnvKeySet/EnvBaseURLSet tell the operator when the service process
	// environment overrides the file: real environment variables win during
	// resolution, so editing the file for such a provider has no effect on
	// that value until the variable is unset.
	EnvKeySet     bool `json:"env_key_set"`
	EnvBaseURLSet bool `json:"env_base_url_set"`
}

type serviceModelsView struct {
	DefaultModel string                              `json:"default_model,omitempty"`
	Providers    map[string]serviceModelProviderView `json:"providers"`
	// EnvDefault warns when the service process environment would satisfy
	// provider auto-selection even with no configured default, because the
	// launch settings then silently differ from what the file suggests.
	ConfigError string `json:"config_error,omitempty"`
}

// serviceModelProviderWrite is the write shape for one provider. APIKey is a
// pointer so absent (preserve the stored key), empty (explicitly clear) and
// non-empty (replace) remain distinguishable across the JSON boundary.
type serviceModelProviderWrite struct {
	APIKey  *string `json:"api_key"`
	BaseURL string  `json:"base_url"`
}

type serviceModelsWriteRequest struct {
	DefaultModel string                               `json:"default_model"`
	Providers    map[string]serviceModelProviderWrite `json:"providers"`
}

func modelKeyPreview(key string) string {
	if key == "" {
		return ""
	}
	if len(key) <= 8 {
		return key[:1] + "…"
	}
	return key[:4] + "…" + key[len(key)-4:]
}

func (c serviceControl) modelConfigDir() string {
	return filepath.Join(c.state, "threads3")
}

func (c serviceControl) modelsConfigView() serviceModelsView {
	loaded, err := t3.LoadModelConfig(c.modelConfigDir())
	view := serviceModelsView{Providers: map[string]serviceModelProviderView{}}
	if err != nil {
		// A malformed configuration must remain visible and repairable through
		// the console: resolution already fails closed on it, hiding it here
		// would additionally strand the operator without an explanation.
		view.ConfigError = err.Error()
		return view
	}
	view.DefaultModel = loaded.DefaultModel
	names := map[string]struct{}{}
	for name := range loaded.Providers {
		names[name] = struct{}{}
	}
	if provider, _, _ := strings.Cut(loaded.DefaultModel, ":"); provider != "" {
		names[strings.ToLower(provider)] = struct{}{}
	}
	for name := range names {
		cfg := loaded.Providers[name]
		prefix := strings.ToUpper(strings.Map(func(r rune) rune {
			switch {
			case r >= 'a' && r <= 'z':
				return r - 'a' + 'A'
			case r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
				return r
			}
			return '_'
		}, name))
		view.Providers[name] = serviceModelProviderView{
			Configured:    cfg.APIKey != "" || cfg.BaseURL != "",
			KeyPreview:    modelKeyPreview(cfg.APIKey),
			BaseURL:       cfg.BaseURL,
			EnvKeySet:     os.Getenv(prefix+"_API_KEY") != "",
			EnvBaseURLSet: os.Getenv(prefix+"_BASE_URL") != "",
		}
	}
	return view
}

func (c serviceControl) getModelsConfig(w http.ResponseWriter, r *http.Request) {
	writeServiceJSON(w, http.StatusOK, c.modelsConfigView())
}

func (c serviceControl) putModelsConfig(w http.ResponseWriter, r *http.Request) {
	var request serviceModelsWriteRequest
	if !decodeServiceJSON(w, r, &request) {
		return
	}
	loaded, err := t3.LoadModelConfig(c.modelConfigDir())
	if err != nil {
		// Replacing a malformed file wholesale is the recovery path, so the
		// write proceeds from a clean slate instead of chaining the parse error.
		loaded = t3.ModelConfig{}
	}
	merged := t3.ModelConfig{
		DefaultModel: strings.TrimSpace(request.DefaultModel),
		Providers:    map[string]t3.ModelProviderConfig{},
	}
	for name, write := range request.Providers {
		key := strings.ToLower(strings.TrimSpace(name))
		if err := t3.ValidateModelProviderName(key); err != nil {
			writeServiceError(w, http.StatusBadRequest, err)
			return
		}
		entry := t3.ModelProviderConfig{BaseURL: strings.TrimSpace(write.BaseURL)}
		switch {
		case write.APIKey == nil:
			// Preserve whatever the file already holds for this provider; the
			// settings form round-trips previews rather than key material.
			entry.APIKey = loaded.Providers[key].APIKey
		case *write.APIKey == "":
			entry.APIKey = ""
		default:
			entry.APIKey = strings.TrimSpace(*write.APIKey)
		}
		if entry.APIKey == "" && entry.BaseURL == "" {
			// An empty entry is indistinguishable from deletion; dropping it
			// keeps the file honest instead of accumulating keyless stubs.
			continue
		}
		merged.Providers[key] = entry
	}
	if err := t3.WriteModelConfig(c.modelConfigDir(), merged); err != nil {
		writeServiceError(w, http.StatusBadRequest, err)
		return
	}
	writeServiceJSON(w, http.StatusOK, c.modelsConfigView())
}

// serviceModelsTestRequest/Probe run one minimal completion against the
// operator-selected provider. The probe is intentionally a real network call:
// format validation alone cannot distinguish a mistyped key from a working
// one, and the first task failure otherwise surfaces minutes later inside a
// workspace transcript rather than next to the form being edited.
type serviceModelsTestRequest struct {
	Model   string `json:"model"`
	APIKey  string `json:"api_key,omitempty"`
	BaseURL string `json:"base_url,omitempty"`
}

type serviceModelsTestResponse struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

func (c serviceControl) testModelsConfig(w http.ResponseWriter, r *http.Request) {
	var request serviceModelsTestRequest
	if !decodeServiceJSON(w, r, &request) {
		return
	}
	spec := strings.TrimSpace(request.Model)
	if spec == "" {
		writeServiceError(w, http.StatusBadRequest, errors.New("model must be in provider:model form"))
		return
	}
	providerName, _, _ := strings.Cut(spec, ":")
	if providerName == "" {
		writeServiceError(w, http.StatusBadRequest, errors.New("model must be in provider:model form"))
		return
	}
	err := t3.ProbeModelConfig(r.Context(), c.modelConfigDir(), spec, request.APIKey, strings.TrimSpace(request.BaseURL))
	response := serviceModelsTestResponse{OK: err == nil}
	if err != nil {
		response.Error = err.Error()
	}
	writeServiceJSON(w, http.StatusOK, response)
}
