package main

import (
	"errors"
	"net/http"
	"strings"

	"github.com/threads3/coder/internal/t3"
)

func validRevisionKey(key, thread string) bool {
	return thread != "" && len(key) == 32 && strings.Trim(key, "0123456789abcdef") == ""
}

// A read-only lookup uses the submission key in a JSON body so the key
// stays out of URL logs. It needs neither a live worker nor the checkout.
// An absent row may still be in flight. Never initiate another operation here.
func (c serviceControl) revisionReceipt(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Thread string `json:"thread_id"`
		Key    string `json:"idempotency_key"`
	}
	if !decodeServiceJSON(w, r, &request) {
		return
	}
	if !validRevisionKey(request.Key, request.Thread) {
		writeServiceError(w, http.StatusBadRequest, errors.New("invalid thread or revision key"))
		return
	}
	if c.team != nil {
		request.Key = teamRevisionKey(r, request.Key)
	}
	row, err := c.service.RevisionReceipt(r.Context(), r.PathValue("id"), request.Key)
	switch {
	case errors.Is(err, t3.ErrServiceOperatorMessageNotFound):
		writeServiceError(w, http.StatusNotFound, errors.New("revision not recorded yet"))
	case err != nil:
		writeServiceError(w, http.StatusInternalServerError, errors.New("unable to read revision receipt"))
	case row.Thread != request.Thread:
		writeServiceError(w, http.StatusConflict, errors.New("receipt belongs to a different task thread"))
	default:
		// Return the operator's own text so the console can preserve a newer
		// draft or an edit made on a second device. Never return the wrapper.
		writeServiceJSON(w, http.StatusOK, struct {
			serviceReviseResponse
			OperatorPrompt string `json:"operator_prompt"`
		}{
			serviceReviseResponse: serviceReviseResponse{TaskID: row.Task, Thread: row.Thread, MessageID: row.ID, RunID: row.RunID, Delivery: row.Kind, Status: row.State},
			OperatorPrompt:        row.OperatorPrompt,
		})
	}
}
