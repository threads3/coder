package main

import (
	"database/sql"
	"errors"
	"net/http"
	"os"

	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/workspace"
)

// Resolve the same authoritative thread as the task header, including a
// migrated checkout. Reading diagnostics does not require a healthy worker
// or permission to enqueue another run.
func (c serviceControl) logSession(w http.ResponseWriter, r *http.Request, thread string) bool {
	id := r.PathValue("id")
	if thread == "" || len(thread) > 4096 {
		writeServiceError(w, http.StatusBadRequest, errors.New("session thread required"))
		return false
	}
	if c.service == nil || c.service.CheckStoreConfigCurrent() != nil {
		writeServiceError(w, http.StatusServiceUnavailable, t3.ErrModelLogsUnavailable)
		return false
	}
	var current string
	item, err := workspace.ReadMetadata(c.state, id)
	if err == nil {
		current = c.summarizeLocalServiceTask(r.Context(), item, false).Thread
	} else if errors.Is(err, os.ErrNotExist) {
		remote, ok, err := c.remoteWorkspace(r.Context(), id)
		if err == nil && ok {
			current = t3.ServiceWorkspaceRoutingThread(remote.Metadata)
		}
	}
	if current == "" {
		writeServiceError(w, http.StatusNotFound, errors.New("session unavailable"))
		return false
	}
	if current != thread {
		writeServiceError(w, http.StatusConflict, errors.New("session thread changed"))
		return false
	}
	return true
}

func (c serviceControl) taskLogs(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	query := r.URL.Query()
	task, thread := r.PathValue("id"), query.Get("thread_id")
	if !c.logSession(w, r, thread) {
		return
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if id := query.Get("call_id"); id != "" {
		if len(id) > 64 {
			writeServiceError(w, http.StatusBadRequest, errors.New("invalid call ID"))
			return
		}
		detail, err := c.service.ReadModelLog(r.Context(), task, thread, id)
		if errors.Is(err, sql.ErrNoRows) {
			writeServiceError(w, http.StatusNotFound, errors.New("model log not found"))
		} else if err != nil {
			writeServiceError(w, http.StatusServiceUnavailable, t3.ErrModelLogsUnavailable)
		} else if query.Get("view") == "final" {
			// The console needs the captured input and the provider's assembled
			// public output. Avoid sending the (often much larger) event stream.
			writeServiceJSON(w, http.StatusOK, map[string]string{"request": detail.Request, "final": detail.Final})
		} else {
			writeServiceJSON(w, http.StatusOK, detail)
		}
		return
	}
	index, err := c.service.ListModelLogs(r.Context(), task, thread)
	if err != nil {
		writeServiceError(w, http.StatusServiceUnavailable, t3.ErrModelLogsUnavailable)
		return
	}
	writeServiceJSON(w, http.StatusOK, index)
}

func (c serviceControl) pauseTaskLogs(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Thread string `json:"thread_id"`
		Paused *bool  `json:"paused"`
	}
	if !decodeServiceJSON(w, r, &req) || !c.logSession(w, r, req.Thread) {
		return
	}
	if req.Paused == nil {
		writeServiceError(w, http.StatusBadRequest, errors.New("paused state required"))
		return
	}
	if err := c.service.SetModelLogsPaused(r.Context(), r.PathValue("id"), req.Thread, *req.Paused); err != nil {
		writeServiceError(w, http.StatusServiceUnavailable, t3.ErrModelLogsUnavailable)
		return
	}
	writeServiceJSON(w, http.StatusOK, map[string]bool{"paused": *req.Paused})
}

func (c serviceControl) clearTaskLogs(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Thread string `json:"thread_id"`
	}
	if !decodeServiceJSON(w, r, &req) || !c.logSession(w, r, req.Thread) {
		return
	}
	if err := c.service.ClearModelLogs(r.Context(), r.PathValue("id"), req.Thread); err != nil {
		writeServiceError(w, http.StatusServiceUnavailable, t3.ErrModelLogsUnavailable)
		return
	}
	writeServiceJSON(w, http.StatusOK, map[string]bool{"cleared": true})
}
