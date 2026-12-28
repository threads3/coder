package main

import (
	"errors"
	"net/http"

	"github.com/threads3/coder/internal/t3"
)

func (c serviceControl) writeTaskDetail(w http.ResponseWriter, r *http.Request, detail serviceTaskDetailResponse) {
	if c.team != nil {
		a, err := c.team.TaskAccess(r.Context(), detail.TaskID)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		detail.TeamAuthors, err = c.team.Authors(r.Context(), detail.TaskID)
		if err != nil {
			writeServiceError(w, 500, errors.New("cannot verify team message authors"))
			return
		}
		detail.Team = &a
		detail.ApprovalModeControl = false
	}
	if detail.Thread != "" && (detail.Registered || detail.RemoteRegistered) {
		brief, err := c.service.TaskBrief(r.Context(), detail.TaskID, detail.Thread)
		if err != nil {
			writeServiceError(w, http.StatusInternalServerError, err)
			return
		}
		detail.Brief = &brief
		if c.team == nil && !detail.Remote && !detail.EmptyWorkspace && !detail.InPlace && detail.ProjectOrigin == nil {
			detail.ProjectReturn = c.projectReminder(r, detail.TaskID)
		}
		for _, m := range detail.OperatorMessages {
			if note := readProjectNote(m); note != nil {
				if detail.ProjectNotes == nil {
					detail.ProjectNotes = map[string]*projectNote{}
				}
				detail.ProjectNotes[m.ID] = note
			}
		}
	}
	writeServiceJSON(w, http.StatusOK, detail)
}

func (c serviceControl) saveBrief(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Thread string  `json:"thread_id"`
		Base   *int64  `json:"base_revision"`
		Text   *string `json:"text"`
	}
	if !decodeServiceJSON(w, r, &request) {
		return
	}
	if request.Thread == "" || request.Base == nil || *request.Base < 0 || request.Text == nil {
		writeServiceError(w, http.StatusBadRequest, errors.New("a brief requires thread_id, base_revision and text"))
		return
	}
	if err := t3.ValidateTaskBrief(*request.Text); err != nil {
		writeServiceError(w, http.StatusBadRequest, err)
		return
	}
	id := r.PathValue("id")
	thread, ok := c.revisionThread(w, r, id)
	if !ok {
		return
	}
	if thread != request.Thread {
		writeServiceError(w, http.StatusConflict, errors.New("task thread changed before editing the brief"))
		return
	}
	brief, err := c.service.SaveTaskBrief(r.Context(), id, thread, *request.Text, *request.Base)
	if errors.Is(err, t3.ErrBriefChanged) {
		writeServiceFieldError(w, http.StatusConflict, "base_revision", "brief_changed", err.Error())
		return
	}
	if err != nil {
		writeServiceError(w, http.StatusInternalServerError, err)
		return
	}
	writeServiceJSON(w, http.StatusOK, brief)
}
