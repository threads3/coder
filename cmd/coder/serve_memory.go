package main

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"

	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/team"
	"github.com/threads3/coder/internal/workspace"
)

// Personal tasks in a hosted account can never be made collaborative. A
// paired device, shared team task and a different service are not entitled
// to an operator's notes, even if they may submit ordinary task messages.
func (c serviceControl) memoryOwner(r *http.Request) string {
	if c.controlOnly || r.Context().Value(pairedDeviceKey{}) == true {
		return ""
	}
	if c.team == nil {
		return "operator"
	}
	if me, ok := team.Actor(r.Context()); ok && team.IsPersonal(r.Context()) && me.Role != team.Viewer && me.ID != "" {
		return "personal/" + me.ID
	}
	return ""
}

// A local worktree shares the repository's canonical common Git directory.
// Clones use the validated original URL, not the throwaway checkout path.
// Neither the filesystem path nor the full URL is sent to the model.
func memoryTask(item workspace.Workspace) t3.MemoryTask {
	t := t3.MemoryTask{ID: item.ID, Thread: item.Thread}
	if item.EmptyWorkspace {
		return t
	}
	var key, label string
	if item.CloneURL != "" {
		u, err := url.Parse(item.CloneURL)
		if err != nil || u.Path == "" {
			return t
		}
		label = strings.TrimSuffix(filepath.Base(u.Path), ".git")
		key = "clone/" + item.CloneURL
	} else if item.GitCommonDir != "" && filepath.IsAbs(item.GitCommonDir) {
		key = "git/" + filepath.Clean(item.GitCommonDir)
		label = filepath.Base(item.Repository)
	} else {
		return t
	}
	hash := sha256.Sum256([]byte(key))
	var mask projectContext
	label = mask.excerpt(label, 60)
	if mask.Masked || label == "" {
		label = "Git"
	}
	t.Project = t3.MemoryProject{Key: hex.EncodeToString(hash[:]), Name: label}
	return t
}

func writeMemoryError(w http.ResponseWriter, err error) {
	status, code := 400, "memory_invalid"
	switch {
	case errors.Is(err, t3.ErrMemoryChanged):
		status, code = 409, "memory_changed"
	case errors.Is(err, t3.ErrMemoryConflict):
		status, code = 409, "memory_conflict"
	case errors.Is(err, t3.ErrMemoryBusy):
		status, code = 409, "memory_busy"
	case errors.Is(err, t3.ErrMemoryKeywords):
		code = "memory_keywords"
	case errors.Is(err, t3.ErrMemorySensitive):
		code = "memory_sensitive"
	case errors.Is(err, t3.ErrMemorySource):
		code = "memory_source"
	case errors.Is(err, t3.ErrMemoryProof):
		code = "memory_proof"
	case errors.Is(err, t3.ErrMemoryModel):
		status, code = 502, "memory_model"
	case errors.Is(err, t3.ErrMemoryFull):
		code = "memory_full"
	case errors.Is(err, t3.ErrMemoryInvalid):
	default:
		status, code, err = 503, "memory_unavailable", t3.ErrMemoryUnavailable
	}
	writeServiceFieldError(w, status, "memory", code, err.Error())
}

func (c serviceControl) memories(w http.ResponseWriter, r *http.Request) {
	owner := c.memoryOwner(r)
	if owner == "" {
		http.NotFound(w, r)
		return
	}
	ctx := r.Context()
	q := r.URL.Query()
	var task t3.MemoryTask
	var item workspace.Workspace
	if id := q.Get("task_id"); id != "" {
		if c.team != nil {
			a, err := c.team.TaskAccess(ctx, id)
			if err != nil || !a.Mine || !a.Write {
				http.NotFound(w, r)
				return
			}
		}
		var err error
		item, err = workspace.ReadMetadata(c.state, id)
		if err != nil || item.ID != id || item.Thread != t3.ServiceThreadID(id) || item.Thread != q.Get("thread_id") ||
			item.SessionBackend != workspace.SessionBackendSharedSQL || item.ProjectOrigin != nil || item.FileOrigin != nil || item.IssueURL != "" {
			http.NotFound(w, r)
			return
		}
		task = memoryTask(item)
	}
	if r.Method == http.MethodPost {
		var input struct {
			t3.MemoryChange
			Model  string `json:"model,omitempty"`
			Sample string `json:"sample,omitempty"`
		}
		if !decodeServiceJSONLimit(w, r, &input, 12<<10) {
			return
		}
		if input.Action == "preview" {
			match, err := input.MemoryText.MatchExample(input.Sample)
			if err != nil {
				writeMemoryError(w, err)
				return
			}
			writeServiceJSON(w, http.StatusOK, map[string]string{"match": match})
			return
		}
		if input.Sample != "" {
			writeMemoryError(w, t3.ErrMemoryInvalid)
			return
		}
		var err error
		if input.Action == "reflect" {
			if task.ID == "" || input.Model == "" || input.Model != item.Model {
				writeMemoryError(w, t3.ErrMemoryChanged)
				return
			}
			err = c.service.ReflectMemory(ctx, owner, task, c.modelConfigDir(), item.Model, input.MemoryChange)
		} else {
			err = c.service.ChangeMemory(ctx, owner, task, input.MemoryChange)
		}
		if err != nil {
			writeMemoryError(w, err)
			return
		}
	}
	view, err := c.service.Memories(ctx, owner, task)
	if err != nil {
		writeMemoryError(w, err)
		return
	}
	if q.Get("summary") == "1" {
		// Passive UI refreshes never download rule text or history.
		pending := 0
		for _, d := range view.Suggestions {
			if task.ID == "" || d.Source.Task == task.ID || slices.Contains(d.AlsoSeen, task.ID) {
				pending++
			}
		}
		writeServiceJSON(w, 200, map[string]any{
			"paused": view.Paused, "automatic": view.Automatic, "saved": len(view.Items), "pending": pending, "session": view.Session,
			"automatic_limited": c.launch.Budget != (t3.Budget{}),
		})
		return
	}
	// Automatic reflection is an extra provider call and is never run
	// under an existing task budget. Surface that distinction before opt-in.
	limited := c.launch.Budget != (t3.Budget{})
	if task.ID != "" {
		limited = item.BudgetMaxTurns != 0 || item.BudgetMaxInputTokens != 0 || item.BudgetMaxOutputTokens != 0 ||
			item.BudgetMaxDuration != 0 || item.BudgetMaxCostUSD != 0
	}
	writeServiceJSON(w, 200, struct {
		t3.MemoryView
		AutomaticLimited bool `json:"automatic_limited,omitempty"`
	}{view, limited})
}
