package browserauth

import (
	"context"
	"encoding/hex"
	"maps"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
)

// A preset is a default for new, isolated local tasks created by this
// browser. It is never a tool allow-list or an override on an existing task.
// An empty repo and commit refer only to new blank workspaces.
type preset struct {
	ID     string `json:"id,omitempty"`
	Repo   string `json:"repo"`
	Commit string `json:"commit"`
	Mode   string `json:"mode"`
}

func (p preset) valid() bool {
	switch p.Mode {
	case "ask", "plan", "auto":
	default:
		return false
	}
	if p.Repo == "" {
		return p.Commit == ""
	}
	if len(p.Repo) > 1024 || !filepath.IsAbs(p.Repo) || filepath.Clean(p.Repo) != p.Repo ||
		strings.TrimSpace(p.Repo) != p.Repo || strings.ContainsAny(p.Repo, "\n\r\x00") {
		return false
	}
	_, err := hex.DecodeString(p.Commit)
	return err == nil && (len(p.Commit) == 40 || len(p.Commit) == 64) && p.Commit == strings.ToLower(p.Commit)
}

// Never send project names or paths to another browser, even in the
// trusted devices list. Change a preset only if its reviewed ID still matches.
func (s *Server) updatePreset(w http.ResponseWriter, current string, in request) {
	g, ok := s.grants[current]
	if !ok || !g.Remember {
		fail(w, 403, "remembered_browser_required")
		return
	}
	next := slices.Clone(g.Presets)
	if in.Preset == nil {
		i := slices.IndexFunc(next, func(p preset) bool { return p.ID == in.ID })
		if i < 0 {
			fail(w, 409, "preset_changed")
			return
		}
		next = slices.Delete(next, i, i+1)
	} else {
		p := *in.Preset
		if in.ID != "" || !p.valid() {
			fail(w, 400, "invalid_preset")
			return
		}
		i := slices.IndexFunc(next, func(old preset) bool { return old.Repo == p.Repo })
		if (i < 0 && p.ID != "") || (i >= 0 && next[i].ID != p.ID) {
			fail(w, 409, "preset_changed")
			return
		}
		p.ID = randomID()
		if i >= 0 {
			next[i] = p
		} else if len(next) < 12 {
			next = append(next, p)
		} else {
			fail(w, 409, "preset_limit")
			return
		}
	}
	g.Presets = next
	grants := maps.Clone(s.grants)
	grants[current] = g
	if s.persist(grants) != nil {
		fail(w, 503, "browser_storage_unavailable")
		return
	}
	s.grants = grants
	send(w, 200, map[string]any{"presets": next})
}

type identityKey struct{}
type sessionIdentity struct {
	server  *Server
	session [32]byte
}

// MatchesPreset checks the session and exact submitted scope again at
// intake. A stale tab cannot silently apply a revoked or replaced default.
func MatchesPreset(ctx context.Context, id, repo, commit, mode string) bool {
	who, ok := ctx.Value(identityKey{}).(sessionIdentity)
	if !ok || id == "" {
		return false
	}
	s := who.server
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expire()
	ss, ok := s.sessions[who.session]
	return ok && !s.closed && slices.Contains(s.grants[ss.device].Presets, preset{id, repo, commit, mode})
}
