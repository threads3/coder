package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/threads3/coder/internal/agentlink"
	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/team"
	"github.com/threads3/coder/internal/workspace"
)

// A local Coder can host teams on the existing listener. Its catalog is an
// operator API. Each space runs the same restricted team handler as a
// standalone deployment, with its own database, cookie and worker kernel.
// No arbitrary proxy destination or filesystem path is accepted from a UI.
type spaceHub struct {
	directory    *team.Directory
	model        string
	root, origin string
	writes       sync.Mutex // slow password hashing must not stall unrelated traffic
	mu           sync.RWMutex
	spaces       map[string]*hostedSpace
	unavailable  map[string]spaceEntry
	closed       bool
}

type hostedSpace struct {
	identity *team.Server
	control  serviceControl
	handler  http.Handler
	unlock   func() error
}

type spaceEntry struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Model       string `json:"model,omitempty"`
	Unavailable bool   `json:"unavailable,omitempty"`
}

type spaceSetup struct {
	Account  bool     `json:"account,omitempty"`
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	Login    string   `json:"login"`
	Password string   `json:"password"`
	Projects []string `json:"projects,omitempty"`
}

func newSpaceHub(ctx context.Context, state, addr string, diagnostic io.Writer) *spaceHub {
	return openSpaceHub(ctx, state, "http://"+addr, nil, "", diagnostic)
}

func openSpaceHub(ctx context.Context, state, origin string, accounts *team.Directory, model string, diagnostic io.Writer) *spaceHub {
	h := &spaceHub{root: filepath.Join(state, "spaces"), origin: origin, directory: accounts, model: model, spaces: make(map[string]*hostedSpace), unavailable: make(map[string]spaceEntry)}
	if err := h.privateRoot(false); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			fmt.Fprintln(diagnostic, "coder: cannot open private spaces directory")
		}
		return h
	}
	entries, err := os.ReadDir(h.root)
	if err != nil {
		fmt.Fprintln(diagnostic, "coder: cannot list spaces")
		return h
	}
	// Reopen even spaces without a connected browser so accepted work can
	// resume. A broken space must not take the operator or other teams down.
	for _, e := range entries {
		home := filepath.Join(h.root, e.Name())
		if !e.IsDir() || !team.SpaceHome(home) {
			continue
		}
		s, err := h.open(ctx, home, diagnostic)
		if err != nil {
			fmt.Fprintf(diagnostic, "coder: space %s unavailable: %v\n", e.Name(), err)
			continue
		}
		h.spaces[e.Name()] = s
	}
	return h
}

func (h *spaceHub) privateRoot(create bool) error {
	if create {
		if err := os.Mkdir(h.root, 0700); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
	}
	st, err := os.Lstat(h.root)
	if err != nil {
		return err
	}
	if !st.IsDir() || st.Mode().Perm()&0077 != 0 {
		return errors.New("invalid spaces directory")
	}
	return nil
}

func (h *spaceHub) open(ctx context.Context, home string, diagnostic io.Writer) (_ *hostedSpace, err error) {
	id := filepath.Base(home)
	entry := spaceEntry{ID: id, Unavailable: true}
	defer func() {
		if err != nil {
			h.mu.Lock()
			h.unavailable[id] = entry
			h.mu.Unlock()
		}
	}()
	store, err := team.Open(home)
	if err != nil {
		return nil, err
	}
	entry.Name = store.Config.Name
	s := &hostedSpace{}
	defer func() {
		if err != nil {
			if s.identity == nil {
				_ = store.Close()
			}
			s.close()
		}
	}()
	if store.Config.Space != filepath.Base(home) || store.Config.Origin != h.origin {
		return nil, errors.New("unexpected space ID or host address")
	}
	s.unlock, err = workspace.LockProvisioningCache(ctx, home, "teamserver")
	if err != nil {
		return nil, err
	}
	s.identity, err = team.NewServer(ctx, store, "")
	if err != nil {
		return nil, err
	}
	policy, err := teamPolicy()
	if err != nil {
		return nil, err
	}
	token, err := ephemeralWorkerToken()
	if err != nil {
		return nil, err
	}
	config, err := t3.LoadServiceStoreConfig(home)
	if err != nil || config.Backend != t3.ServiceStoreBackendSQLite {
		return nil, errors.New("spaces require dedicated SQLite storage")
	}
	tasks, warnings := serviceWorkspaces(ctx, home)
	if len(warnings) != 0 {
		// As on the main service, a broken checkout cannot block unrelated tasks.
		fmt.Fprintf(diagnostic, "coder: space %s skipped %d unavailable workspaces\n", id, len(warnings))
	}
	db, err := t3.OpenServiceStoreForState(ctx, home)
	if err != nil {
		return nil, err
	}
	kernel, err := t3.NewService(t3.ServiceConfig{Store: db, Workers: 1, Token: token,
		CurrentStoreFingerprint: func() (string, error) { return currentServiceStoreFingerprint(home) }}, tasks)
	if err != nil {
		return nil, err
	}
	s.control = serviceControl{
		state: home, team: store, directory: h.directory, service: kernel, links: agentlink.New(home), detachedWork: newServiceWorkTracker(),
		launch: taskLaunchSettings{Model: h.model, ApprovalMode: "ask", Policy: policy},
	}
	if h.directory != nil {
		h.directory.Attach(s.identity)
	}
	c := s.control
	s.handler = http.StripPrefix(store.Config.Mount(), c.teamHandler(s.identity, token, c.handler(token, kernel.Handler())))
	return s, nil
}

func (s *hostedSpace) close() {
	if s.identity != nil {
		s.identity.Close()
		defer s.identity.Store.Close()
	}
	if s.control.service != nil {
		s.control.closeWorkForShutdown()
		s.control.links.Close()
		s.control.waitForWork()
		_ = s.control.service.Close()
	}
	if s.unlock != nil {
		s.unlock()
	}
}

func (h *spaceHub) close() {
	h.writes.Lock()
	defer h.writes.Unlock()
	h.mu.Lock()
	h.closed = true
	spaces := h.spaces
	h.spaces = nil
	h.mu.Unlock()
	for _, s := range spaces {
		s.close()
	}
}

func (s *hostedSpace) entry() spaceEntry {
	cfg := s.identity.Config
	model, _ := t3.DefaultModel(s.control.modelConfigDir())
	return spaceEntry{ID: cfg.Space, Name: cfg.Name, Model: model}
}

// Match the exact escaped mount before the ordinary ServeMux can clean
// paths. Unknown mounts cannot fall through to the personal task APIs.
func (h *spaceHub) wrap(next http.Handler, token string) http.Handler {
	manage := operatorAuth(token, http.HandlerFunc(h.manage))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token == "" && strings.HasPrefix(r.URL.EscapedPath(), "/spaces/personal/") {
			next.ServeHTTP(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/spaces/") {
			raw, ok := strings.CutPrefix(r.URL.EscapedPath(), "/spaces/")
			id, _, slash := strings.Cut(raw, "/")
			h.mu.RLock()
			s := h.spaces[id]
			h.mu.RUnlock()
			if !ok || !slash || s == nil {
				http.NotFound(w, r)
				return
			}
			s.handler.ServeHTTP(w, r)
			return
		}
		if token != "" && (r.URL.EscapedPath() == "/coder/v1/spaces" || r.URL.EscapedPath() == "/coder/v1/spaces/model" || r.URL.EscapedPath() == "/coder/v1/spaces/device") {
			if r.TLS != nil || r.URL.IsAbs() || r.URL.RawQuery != "" || "http://"+r.Host != h.origin ||
				len(r.Header.Values("Authorization")) > 1 || len(r.Header.Values("Origin")) > 1 ||
				(r.Header.Get("Origin") != "" && r.Header.Get("Origin") != h.origin) ||
				validateLoopbackAddr(r.RemoteAddr) != nil || r.Header.Get("Sec-Fetch-Site") != "same-origin" ||
				(r.Method != "GET" && (r.Header.Get("Origin") != h.origin || r.Header.Get("Content-Type") != "application/json")) {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			manage.ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (h *spaceHub) entries() []spaceEntry {
	h.mu.RLock()
	defer h.mu.RUnlock()
	list := make([]spaceEntry, 0, len(h.spaces)+len(h.unavailable))
	for _, s := range h.spaces {
		list = append(list, s.entry())
	}
	for _, e := range h.unavailable {
		list = append(list, e)
	}
	return list
}

func (h *spaceHub) manage(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet && r.URL.Path == "/coder/v1/spaces" {
		list := h.entries()
		slices.SortFunc(list, func(a, b spaceEntry) int { return strings.Compare(a.Name, b.Name) })
		writeServiceJSON(w, 200, map[string]any{"spaces": list})
		return
	}
	if r.Method != "POST" {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	if r.URL.Path == "/coder/v1/spaces/device" {
		var in struct {
			Remove bool `json:"remove"`
		}
		if !decodeServiceJSONLimit(w, r, &in, 512) {
			return
		}
		if h.directory == nil || h.directory.BindLocal(r, in.Remove) != nil {
			writeServiceFieldError(w, 403, "device", "device_conflict", "check account and local device ownership")
			return
		}
		writeServiceJSON(w, 200, map[string]bool{"ok": true})
		return
	}
	if r.URL.Path == "/coder/v1/spaces/model" {
		h.configure(w, r)
		return
	}
	var req spaceSetup
	if !decodeServiceJSONLimit(w, r, &req, 64<<10) {
		return
	}
	cfg := team.Config{Name: strings.TrimSpace(req.Name), Origin: h.origin, Space: req.ID, Projects: req.Projects}
	if req.ID == "" || cfg.Validate() != nil {
		writeServiceFieldError(w, 400, "name", "invalid_space", "choose a valid space name and project list")
		return
	}
	for _, p := range cfg.Projects {
		if directCloneURL(p, true) != p || p == "" {
			writeServiceFieldError(w, 400, "project", "invalid_project", "invalid team project")
			return
		}
	}
	h.writes.Lock()
	defer h.writes.Unlock()
	if h.closed || h.privateRoot(true) != nil {
		writeServiceError(w, 503, errors.New("spaces unavailable"))
		return
	}
	for _, entry := range h.entries() {
		if entry.ID == req.ID || strings.EqualFold(entry.Name, cfg.Name) {
			writeServiceFieldError(w, 409, "name", "space_exists", "space already exists")
			return
		}
	}
	// Publish a fully initialized directory atomically. Never remove an
	// existing space if a request is repeated or the host is interrupted.
	stage, err := os.MkdirTemp(h.root, ".setup-")
	if err != nil {
		writeServiceError(w, 503, errors.New("space storage unavailable"))
		return
	}
	defer os.RemoveAll(stage)
	pending := filepath.Join(stage, "spaces", cfg.Space)
	if req.Account {
		if h.directory == nil || req.Login != "" || req.Password != "" || h.directory.InitOwnedSpace(r, pending, cfg) != nil {
			writeServiceFieldError(w, 403, "account", "account_changed", "sign in to Coder again")
			return
		}
	} else if err = team.InitSpace(pending, cfg, req.Login, req.Password); err != nil {
		writeServiceFieldError(w, 400, "login", "space_init_failed", "check the owner credentials and space storage")
		return
	}
	home := filepath.Join(h.root, cfg.Space)
	if _, err = os.Lstat(home); !errors.Is(err, os.ErrNotExist) || os.Rename(pending, home) != nil {
		writeServiceError(w, 409, errors.New("could not publish space"))
		return
	}
	s, err := h.open(context.WithoutCancel(r.Context()), home, io.Discard)
	if err != nil {
		writeServiceFieldError(w, 503, "name", "space_offline", "space saved but could not start")
		return
	}
	h.mu.Lock()
	h.spaces[req.ID] = s
	h.mu.Unlock()
	writeServiceJSON(w, 201, s.entry())
}

// Only the operator can set provider credentials. Never disclose stored
// key previews to a team, or send an old key to a newly supplied endpoint.
func (h *spaceHub) configure(w http.ResponseWriter, r *http.Request) {
	var req struct {
		ID    string `json:"id"`
		Model string `json:"model"`
		Key   string `json:"api_key"`
		Base  string `json:"base_url"`
	}
	if !decodeServiceJSONLimit(w, r, &req, 16<<10) {
		return
	}
	h.writes.Lock()
	defer h.writes.Unlock()
	s := h.spaces[req.ID]
	if s == nil {
		http.NotFound(w, r)
		return
	}
	provider, name, _ := strings.Cut(req.Model, ":")
	if name == "" || t3.ValidateModelProviderName(provider) != nil || (req.Base == "" && req.Key == "") {
		writeServiceFieldError(w, 400, "model", "invalid_model", "provide a team model and credential or endpoint")
		return
	}
	if req.Base != "" {
		u, err := url.Parse(req.Base)
		if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
			(u.Scheme != "https" && (u.Scheme != "http" || validateLoopbackAddr(u.Host) != nil)) {
			writeServiceFieldError(w, 400, "model", "invalid_endpoint", "invalid team model endpoint")
			return
		}
	}
	dir := s.control.modelConfigDir()
	cfg, err := t3.LoadModelConfig(dir)
	if err != nil {
		writeServiceError(w, 503, errors.New("team model configuration unavailable"))
		return
	}
	if cfg.Providers == nil {
		cfg.Providers = map[string]t3.ModelProviderConfig{}
	}
	cfg.DefaultModel = req.Model
	cfg.Providers[provider] = t3.ModelProviderConfig{APIKey: req.Key, BaseURL: req.Base}
	if _, err = t3.ResolveModelSettings(dir, cfg, req.Model); err != nil {
		writeServiceFieldError(w, 400, "model", "invalid_model", "check the provider settings for this team")
		return
	}
	if err = t3.WriteModelConfig(dir, cfg); err != nil {
		writeServiceFieldError(w, 400, "model", "invalid_model", "cannot save team model")
		return
	}
	writeServiceJSON(w, 200, s.entry())
}
