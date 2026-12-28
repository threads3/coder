package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/threads3/coder/internal/agentlink"
	"github.com/threads3/coder/internal/workspace"
)

// A target is a separate personal service with its own state and credentials.
// The shared SQL worker/placement API remains local administration only.
func (c serviceControl) installTargets(mux *http.ServeMux, token string) {
	register := func(pattern string, handler http.HandlerFunc) { mux.Handle(pattern, operatorAuth(token, handler)) }
	register("GET /coder/v1/targets", c.targets)
	c.installProjectHandoff(register)
	handoff := c.handoffHandler()
	register("POST "+handoffReviewPath, handoff)
	register("POST "+handoffSendPath, handoff)
	register("POST "+handoffReadPath, c.handoffRead)
	register("POST "+handoffReceivePath, c.handoffReceive)
	register("POST /coder/v1/targets/invite", c.targetInvite)
	register("POST /coder/v1/targets", c.targetPair)
	register("PUT /coder/v1/targets/{target}", c.targetPort)
	register("DELETE /coder/v1/targets/{target}", c.targetRemove)
	register("DELETE /coder/v1/devices/{device}", c.targetRemove)
	for _, method := range []string{"GET", "POST", "DELETE"} {
		register(method+" /coder/v1/targets/{target}/api/{path...}", c.targetAPI)
	}
}

func (c serviceControl) targets(w http.ResponseWriter, r *http.Request) {
	targets, devices, err := c.links.List()
	if err != nil {
		writeLinkError(w, err)
		return
	}
	id, err := c.links.LocalID(r.Context())
	if err != nil {
		writeLinkError(w, err)
		return
	}
	writeServiceJSON(w, 200, map[string]any{"service_id": id, "targets": targets, "devices": devices, "independent": c.independent, "has_workers": !c.controlOnly})
}

func writeIntakePaused(w http.ResponseWriter) {
	writeServiceFieldError(w, http.StatusConflict, "target", "agent_intake_paused", "new paired tasks are paused on this host")
}

func (c serviceControl) targetInvite(w http.ResponseWriter, r *http.Request) {
	if c.pauseAgentIntake {
		writeIntakePaused(w)
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	if !decodeServiceJSONLimit(w, r, &req, 1024) {
		return
	}
	code, expires, err := c.links.Invite(r.Context(), req.Name)
	if err != nil {
		writeLinkError(w, err)
		return
	}
	writeServiceJSON(w, 201, map[string]any{"code": code, "expires_at": expires})
}

func (c serviceControl) targetPair(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"name"`
		Port int    `json:"port"`
		Code string `json:"code"`
	}
	if !decodeServiceJSONLimit(w, r, &req, 4096) {
		return
	}
	peer, err := c.links.Pair(r.Context(), req.Name, req.Port, req.Code)
	if err != nil {
		writeLinkError(w, err)
		return
	}
	writeServiceJSON(w, 201, peer)
}

func (c serviceControl) targetPort(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Port int `json:"port"`
	}
	if !decodeServiceJSONLimit(w, r, &req, 256) {
		return
	}
	if err := c.links.Remap(r.Context(), r.PathValue("target"), req.Port); err != nil {
		writeLinkError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (c serviceControl) targetRemove(w http.ResponseWriter, r *http.Request) {
	device := r.PathValue("device")
	id := r.PathValue("target")
	if device != "" {
		id = device
	}
	if err := c.links.Remove(r.Context(), id, device != ""); err != nil {
		writeLinkError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func writeLinkError(w http.ResponseWriter, err error) {
	status, code, message := http.StatusBadGateway, "host_offline", "Cannot reach the paired service. Check the SSH forward."
	switch {
	case errors.Is(err, agentlink.ErrDenied):
		status, code, message = http.StatusForbidden, "host_denied", "Device access expired or was revoked. Pair again."
	case errors.Is(err, agentlink.ErrMismatch):
		status, code, message = http.StatusConflict, "host_mismatch", "Wrong host. Check the forwarded port before sending anything."
	case errors.Is(err, agentlink.ErrUnknown):
		status, code, message = http.StatusNotFound, "host_unknown", "Host is no longer paired."
	case errors.Is(err, agentlink.ErrInvalid):
		status, code, message = http.StatusBadRequest, "host_invalid", "Check the name, local port and pairing code."
	}
	writeServiceFieldError(w, status, "target", code, message)
}

// Authenticate the encrypted device connection separately from operator
// authentication. Route a deliberately small set of operations to the local
// handlers; no callbacks, administration, repository publication or proxying
// through a second host. Both endpoints enforce this independent of the UI.
var (
	agentTaskPath    = regexp.MustCompile(`^/coder/v1/tasks/task-[a-z0-9]+(/.*)?$`)
	agentThreadPath  = regexp.MustCompile(`^/v1/threads/[A-Za-z0-9_-]+(/[A-Za-z0-9_-]+){0,15}$`)
	agentMessagePath = regexp.MustCompile(`^/operator-messages/[a-zA-Z0-9_-]+/(edit|cancel)$`)
)

func agentRoute(method string, u *url.URL) bool {
	if u.IsAbs() || u.Host != "" || u.Fragment != "" || strings.ContainsAny(u.Path, "\\\x00\r\n") {
		return false
	}
	for _, part := range strings.Split(strings.TrimPrefix(u.Path, "/"), "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	// Preserve the escaped slash inside a thread ID. Do not let a segment
	// encoded as data on one mux become an operation on the next.
	p := u.EscapedPath()
	if strings.HasPrefix(p, "/v1/threads/") {
		thread, suffix, _ := strings.Cut(strings.TrimPrefix(p, "/v1/threads/"), "/")
		raw, err := url.PathUnescape(thread)
		if err != nil || !agentThreadPath.MatchString("/v1/threads/"+raw) {
			return false
		}
		switch method {
		case "GET":
			return suffix == "" || suffix == "runs" || suffix == "entries" || suffix == "entries/stream"
		case "POST":
			return suffix == "resume" || suffix == "reconcile"
		case "DELETE":
			return strings.HasPrefix(suffix, "runs/") && strings.Count(suffix, "/") == 1 && !strings.Contains(suffix, "%")
		}
		return false
	}
	if method == "GET" && (p == "/coder/v1/tasks" || p == "/coder/v1/service") {
		return true
	}
	if method == "POST" && (p == "/coder/v1/projects/inspect" || p == "/coder/v1/uploads" || p == "/coder/v1/tasks/intake" || p == "/coder/v1/tasks/intake/receipt") {
		return true
	}
	parts := agentTaskPath.FindStringSubmatch(p)
	if parts == nil {
		return false
	}
	suffix := parts[1]
	switch method {
	case "GET":
		switch suffix {
		case "", "/reply-stream", "/logs", "/bundle", "/publication":
			return true
		}
		return strings.HasPrefix(suffix, "/files/") || strings.HasPrefix(suffix, "/artifacts/") || strings.HasPrefix(suffix, "/restore-artifacts/")
	case "POST":
		switch suffix {
		case "/logs/pause", "/logs/clear", "/revise", "/revise/receipt", "/brief", "/write-preview", "/question", "/bundle", "/archive", "/unarchive", "/approval-mode", "/branch":
			return true
		}
		return agentMessagePath.MatchString(suffix)
	}
	return false
}

type pairedDeviceKey struct{}

func (c serviceControl) agentAccess(next http.Handler, token string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Only a paired coordinator can use the direct transfer routes.
		// None is exposed by the browser proxy or permits another hop.
		direct := r.Method == "POST" && (r.URL.EscapedPath() == handoffReadPath || r.URL.EscapedPath() == handoffReceivePath || r.URL.EscapedPath() == projectReceive || r.URL.EscapedPath() == projectRead)
		if !direct && !agentRoute(r.Method, r.URL) {
			http.NotFound(w, r)
			return
		}
		if c.pauseAgentIntake && r.Method == "POST" && (r.URL.Path == "/coder/v1/uploads" || strings.HasSuffix(r.URL.Path, "/branch")) {
			writeIntakePaused(w)
			return
		}
		// Never let a remote request carry its own authorization, cookies, or
		// forwarding headers into our service or nest a CONNECT request.
		r = r.WithContext(context.WithValue(r.Context(), pairedDeviceKey{}, true))
		r.Header = http.Header{"Authorization": []string{"Bearer " + token}, "Content-Type": []string{"application/json"}}
		next.ServeHTTP(w, r)
	})
}

type flushedResponse struct{ http.ResponseWriter }

func (w flushedResponse) Write(b []byte) (int, error) {
	n, err := w.ResponseWriter.Write(b)
	if err == nil {
		err = http.NewResponseController(w.ResponseWriter).Flush()
	}
	return n, err
}

func (c serviceControl) targetAPI(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("target")
	path, ok := strings.CutPrefix(r.URL.EscapedPath(), "/coder/v1/targets/"+id+"/api")
	if !ok || len(id) != 64 || strings.Trim(id, "0123456789abcdef") != "" {
		http.NotFound(w, r)
		return
	}
	u, err := url.ParseRequestURI(path)
	if err != nil || !agentRoute(r.Method, u) {
		http.NotFound(w, r)
		return
	}
	u.RawQuery = r.URL.RawQuery
	var body io.Reader
	if r.Method == "POST" {
		body = http.MaxBytesReader(w, r.Body, 3<<20)
	}
	if path == "/coder/v1/tasks/intake" {
		// Reject embedded credentials before any upload to another machine.
		var req serviceIntakeRequest
		if !decodeServiceJSON(w, r, &req) {
			return
		}
		if _, valid := validateDirectClone(w, req, true); !valid {
			return
		}
		data, _ := json.Marshal(req)
		body = bytes.NewReader(data)
	}
	if path == "/coder/v1/uploads" {
		// Reject known sensitive filenames locally, before any file bytes
		// reach the tunnel. Forward only the two public upload fields.
		var file serviceUploadRequest
		if !decodeServiceJSONLimit(w, r, &file, 3<<20) {
			return
		}
		if !allowedAgentFile(file.Name) {
			writeServiceFieldError(w, 400, "file", "protected_attachment", "remove the protected attachment before sending")
			return
		}
		data, _ := json.Marshal(file)
		body = bytes.NewReader(data)
	}
	ctx := r.Context()
	stream := strings.HasSuffix(path, "/entries/stream") || strings.HasSuffix(path, "/reply-stream") || strings.HasSuffix(path, "/question")
	if !stream {
		timeout := 60 * time.Second
		if path == "/coder/v1/service" || path == "/coder/v1/tasks" {
			timeout = 8 * time.Second
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	response, err := c.links.Send(ctx, id, r.Method, u.RequestURI(), body)
	if err != nil {
		writeLinkError(w, err)
		return
	}
	defer response.Body.Close()
	if response.StatusCode == 401 || response.StatusCode >= 300 && response.StatusCode < 400 {
		writeLinkError(w, agentlink.ErrDenied)
		return
	}
	for _, key := range []string{"Content-Type", "Content-Length", "Content-Disposition", "X-Coder-File-Check"} {
		if val := response.Header.Get(key); val != "" {
			w.Header().Set(key, val)
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	w.WriteHeader(response.StatusCode)
	var dst io.Writer = w
	if stream {
		_ = http.NewResponseController(w).Flush()
		dst = flushedResponse{w}
	}
	// Do not end a truncated transfer as a successful chunked download.
	if _, err := io.Copy(dst, response.Body); err != nil {
		panic(http.ErrAbortHandler)
	}
}

// The review step sends only the explicit machine-local path and branch.
// Never receive credentials, clone a repository or fetch refs here.
func (c serviceControl) inspectProject(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Repo   string `json:"repo"`
		Branch string `json:"branch"`
	}
	if !decodeServiceJSONLimit(w, r, &req, 8192) {
		return
	}
	if !filepath.IsAbs(req.Repo) {
		writeServiceFieldError(w, 400, "repo", "repo_not_absolute", "use the full path on the host")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 8*time.Second)
	defer cancel()
	branch, commit, err := workspace.InspectBranch(ctx, req.Repo, req.Branch)
	if errors.Is(err, workspace.ErrProjectSubfolder) {
		writeServiceFieldError(w, 400, "repo", "project_subfolder", err.Error())
		return
	}
	if err != nil {
		writeServiceFieldError(w, 400, "repo", "project_unavailable", "check the repository and branch on the host")
		return
	}
	writeServiceJSON(w, 200, map[string]string{"branch": branch, "commit": commit})
}
