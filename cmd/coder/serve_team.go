package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/team"
	"github.com/threads3/coder/internal/workspace"
)

var teamTaskID = regexp.MustCompile(`^task-[a-f0-9]{24}$`)

// Keep policy separate from the kernel mux. A new personal, agent-link or
// framework route must be opted into the team service explicitly. Authorize
// the same escaped path the Go mux will consume, including the thread prefix.
func teamRoute(r *http.Request) team.Route {
	// Memory is scoped to the authenticated private area, never to the
	// paired-host allowlist or a shareable team task.
	if team.IsPersonal(r.Context()) && r.URL.EscapedPath() == "/coder/v1/memories" {
		switch r.Method {
		case "GET":
			return team.Route{Capability: team.List}
		case "POST":
			return team.Route{Capability: team.Create, Action: "personal.memory"}
		}
	}
	if !agentRoute(r.Method, r.URL) {
		return team.Route{}
	}
	p := r.URL.EscapedPath()
	switch p {
	case "/coder/v1/tasks", "/coder/v1/service":
		return team.Route{Capability: team.List}
	case "/coder/v1/uploads":
		return team.Route{Capability: team.Create, Action: "task.upload"}
	case "/coder/v1/tasks/intake":
		return team.Route{Capability: team.Create, Action: "task.create"}
	case "/coder/v1/tasks/intake/receipt":
		return team.Route{Capability: team.Create}
	}
	if tail, ok := strings.CutPrefix(p, "/v1/threads/"); ok {
		escaped, op, _ := strings.Cut(tail, "/")
		task, ok := strings.CutPrefix(escaped, url.PathEscape(t3.ServiceThreadID("")))
		if !ok || !teamTaskID.MatchString(task) {
			return team.Route{}
		}
		switch r.Method {
		case "GET":
			switch op {
			case "", "entries", "entries/stream", "runs":
				return team.Route{Task: task, Capability: team.View}
			}
			return team.Route{}
		case "DELETE":
			if strings.HasPrefix(op, "runs/") {
				return team.Route{Task: task, Capability: team.Decide, Action: "task.stop"}
			}
			return team.Route{}
		case "POST":
			if op == "resume" || op == "reconcile" {
				return team.Route{Task: task, Capability: team.Decide, Action: "task." + op}
			}
			return team.Route{}
		}
	}
	tail, ok := strings.CutPrefix(p, "/coder/v1/tasks/")
	task, op, _ := strings.Cut(tail, "/")
	if !ok || !teamTaskID.MatchString(task) {
		return team.Route{}
	}
	if r.Method == "GET" {
		if (op == "reply-stream" || op == "logs") && r.URL.Query().Get("thread_id") != t3.ServiceThreadID(task) {
			return team.Route{}
		}
		if op == "logs" {
			return team.Route{Task: task, Capability: team.Inspect}
		}
		if op == "" || op == "reply-stream" || op == "bundle" || strings.HasPrefix(op, "files/") || strings.HasPrefix(op, "artifacts/") || strings.HasPrefix(op, "restore-artifacts/") {
			return team.Route{Task: task, Capability: team.View}
		}
		return team.Route{}
	}
	switch op {
	case "write-preview", "bundle":
		return team.Route{Task: task, Capability: team.View}
	case "revise/receipt":
		return team.Route{Task: task, Capability: team.Work}
	case "revise", "brief", "question":
		return team.Route{Task: task, Capability: team.Work, Action: "task." + op}
	case "logs/pause", "logs/clear", "archive", "unarchive":
		return team.Route{Task: task, Capability: team.Own, Action: "task." + strings.ReplaceAll(op, "/", ".")}
	}
	if agentMessagePath.MatchString("/" + op) {
		parts := strings.Split(op, "/")
		return team.Route{Task: task, Capability: team.EditOwnMessage, Message: parts[1], Action: "task.message." + parts[2]}
	}
	return team.Route{}
}

func (c serviceControl) teamHandler(h *team.Server, token string, next http.Handler) http.Handler {
	return h.Wrap(http.HandlerFunc(c.serveConsoleAsset), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "POST" && strings.HasPrefix(r.URL.EscapedPath(), "/v1/threads/") {
			// Use only the registered thread's agent. Preserve the original
			// bytes for pending answers with large integer tool arguments.
			raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
			var req struct {
				Agent      string
				Background bool
			}
			if err != nil || json.Unmarshal(raw, &req) != nil || req.Agent != "" || !req.Background {
				writeServiceError(w, 400, errors.New("use the registered task agent and background execution"))
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(raw))
		}
		r.Header = http.Header{"Content-Type": []string{"application/json"}, "Authorization": []string{"Bearer " + token}}
		next.ServeHTTP(w, r)
	}), teamRoute)
}

// The receipt's storage key must not be interchangeable between two
// workspaces belonging to the same authenticated account.
func teamReceiptOwner(r *http.Request, me team.Account) string {
	if team.IsPersonal(r.Context()) {
		return "personal/" + me.ID
	}
	return me.ID
}

func (c serviceControl) teamIntake(r *http.Request, req *serviceIntakeRequest) bool {
	me, ok := team.Actor(r.Context())
	if !ok || req.RequestID == "" || req.Repo != "" || req.InPlace || req.IssueURL != "" || req.Model != "" ||
		req.Placement != "" || req.BrowserPreset != "" || req.BaseCommit != "" || req.BaseBranch != "" || len(req.UploadIDs) > 0 ||
		req.ApprovalMode != "" && req.ApprovalMode != "ask" || req.CloneURL != "" && (team.IsPersonal(r.Context()) || !slices.Contains(c.team.Config.Projects, req.CloneURL)) {
		return false
	}
	req.teamOwner = teamReceiptOwner(r, me)
	req.ApprovalMode = "ask"
	return true
}

// Scope inventory before resolving titles, artifacts or workspace metadata.
// Host discovery warnings and names of unrelated projects stay off the wire.
func (c serviceControl) teamTasks(w http.ResponseWriter, r *http.Request) {
	me, ok := team.Actor(r.Context())
	if !ok {
		writeServiceError(w, 403, errors.New("team identity required"))
		return
	}
	visible, err := c.team.Visible(r.Context(), me)
	if err != nil {
		writeServiceError(w, 500, errors.New("team inventory unavailable"))
		return
	}
	out := serviceTasksResponse{Tasks: make([]serviceTaskSummary, 0, len(visible))}
	for _, id := range slices.Sorted(maps.Keys(visible)) {
		item, err := workspace.ReadMetadata(c.state, id)
		if err != nil {
			continue
		} // an intake can still be preparing
		a := visible[id]
		summary := summarizeServiceTask(item, c.service.WorkspaceRegistered(id))
		summary.Team = &a
		summary.ArtifactFiles = serviceArtifactFileNames(c.state, id, 30, item.InputFiles)
		out.Tasks = append(out.Tasks, summary)
	}
	c.writeTaskList(w, r, out)
}

// Namespace browser-selected retry keys by account, including when two
// collaborators submit the same instruction from a restored tab.
func teamRevisionKey(r *http.Request, key string) string {
	me, _ := team.Actor(r.Context())
	return intakeStorageKey("revision:"+me.ID, key)[:32]
}
