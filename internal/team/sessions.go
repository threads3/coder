package team

import (
	"database/sql"
	"net/http"
	"sort"
	"strings"
)

// Keep only coarse, display-only labels. A user agent is supplied by the
// client and is never used to establish a session's identity or authority.
func sessionLabel(ua string) string {
	match := func(options ...string) string {
		for i := 0; i < len(options); i += 2 {
			if strings.Contains(ua, options[i]) {
				return options[i+1]
			}
		}
		return ""
	}
	browser := match("Edg/", "Edge", "EdgiOS/", "Edge", "EdgA/", "Edge", "Firefox/", "Firefox",
		"FxiOS/", "Firefox", "Chrome/", "Chrome", "CriOS/", "Chrome", "Safari/", "Safari")
	os := match("iPhone", "iPhone", "iPad", "iPad", "Android", "Android", "Windows", "Windows",
		"Macintosh", "macOS", "CrOS", "ChromeOS", "Linux", "Linux")
	if browser != "" && os != "" {
		return browser + " · " + os
	}
	return browser + os
}

// The public ID is independent of the session cookie, the browser binding and
// the tag used to fence writes from old tabs. It has no authentication role.
type signedInDevice struct {
	ID       string `json:"id"`
	Agent    string `json:"agent"`
	Current  bool   `json:"current"`
	SignedIn int64  `json:"signed_in"`
	Expires  int64  `json:"expires"`
}

func (h *Server) accountSessions(w http.ResponseWriter, r *http.Request, me Account, path string) {
	var in struct {
		ID     string `json:"id"`
		Others bool   `json:"others"`
	}
	end := path == "end-sessions"
	if end {
		if !parse(w, r, &in) {
			return
		}
		if (in.ID != "") == in.Others {
			failure(w, errInvalid)
			return
		}
	} else if r.Method != http.MethodGet {
		failure(w, errInvalid)
		return
	}

	// Re-check the caller under the same lock as issue and invalidate. A
	// canceled request from another browser cannot sign out the survivor.
	current := h.sessionKey(r)
	h.mu.Lock()
	h.prune()
	caller, ok := h.sessions[current]
	if !ok || caller.user != me.ID || caller.rev != me.Revision ||
		caller.browser != client(r) || caller.tag != r.Header.Get("X-Coder-Session") {
		h.mu.Unlock()
		reject(w, http.StatusUnauthorized, "session_ended")
		return
	}
	var targets []string
	var devices []signedInDevice
	for key, s := range h.sessions {
		if s.user != me.ID || s.rev != me.Revision {
			continue
		}
		if end && key != current && (in.Others || s.deviceID == in.ID) {
			targets = append(targets, key)
			continue
		}
		devices = append(devices, signedInDevice{
			ID: s.deviceID, Agent: s.agent, Current: key == current,
			SignedIn: s.expires.Add(-maxSession).Unix(), Expires: s.expires.Unix(),
		})
	}
	if end && len(targets) == 0 && !in.Others {
		h.mu.Unlock()
		failure(w, errAbsent)
		return
	}
	if len(targets) > 0 {
		action := "session.end_other"
		if in.Others {
			action = "session.end_others"
		}
		ctx := r.Context()
		err := h.mutate(ctx, func(tx *sql.Tx) error {
			if _, err := active(ctx, tx, me.ID, me.Revision); err != nil {
				return err
			}
			return h.record(tx, me.ID, action, me.Login, "ok")
		})
		if err != nil {
			h.mu.Unlock()
			failure(w, err)
			return
		}
		for _, key := range targets {
			h.expire(key)
		}
	}
	h.mu.Unlock()
	sort.Slice(devices, func(i, j int) bool {
		a, b := devices[i], devices[j]
		if a.Current != b.Current {
			return a.Current
		}
		if a.SignedIn != b.SignedIn {
			return a.SignedIn > b.SignedIn
		}
		return a.ID < b.ID
	})
	respond(w, http.StatusOK, map[string]any{"devices": devices})
}
