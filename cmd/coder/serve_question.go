package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/workspace"
)

type serviceQuestion struct {
	Thread   string `json:"thread_id"`
	Model    string `json:"model"`
	Question string `json:"question"`
	Quote    string `json:"quoted_context,omitempty"`
}

// This endpoint can incur a separate provider charge. It accepts the exact
// text reviewed by the operator and uses only the task's configured model.
// There is intentionally no queue, fallback model or retry on task failure.
func (c serviceControl) askQuestion(w http.ResponseWriter, r *http.Request) {
	var input serviceQuestion
	if !decodeServiceJSONLimit(w, r, &input, 96<<10) {
		return
	}
	if strings.TrimSpace(input.Question) == "" || utf8.RuneCountInString(input.Question) > 4000 ||
		utf8.RuneCountInString(input.Quote) > 8000 || input.Thread == "" || input.Model == "" {
		writeServiceError(w, http.StatusBadRequest, errors.New("invalid question, context or task identity"))
		return
	}
	item, err := workspace.ReadMetadata(c.state, r.PathValue("id"))
	if err != nil {
		writeServiceError(w, http.StatusNotFound, errors.New("local task unavailable"))
		return
	}
	if item.Thread != input.Thread || item.Model != input.Model || item.SessionBackend != workspace.SessionBackendSharedSQL {
		writeServiceError(w, http.StatusConflict, errors.New("task or model changed, review the question again"))
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 90*time.Second)
	defer cancel()
	// Negotiate on the same POST. A previous server ignores the query and
	// returns its original JSON answer, without a second billable request.
	var preview func(string)
	var started bool
	encoder := json.NewEncoder(w)
	if r.URL.Query().Get("stream") == "1" {
		output := http.NewResponseController(w)
		preview = func(text string) {
			if ctx.Err() != nil {
				return
			}
			if !started {
				w.Header().Set("Content-Type", "application/x-ndjson")
				w.Header().Set("Cache-Control", "no-store")
				w.Header().Set("X-Accel-Buffering", "no")
				started = true
			}
			if encoder.Encode(map[string]string{"type": "delta", "text": text}) != nil || output.Flush() != nil {
				cancel()
			}
		}
	}
	answer, err := t3.StreamQuestion(ctx, c.modelConfigDir(), item.Model, input.Question, input.Quote, preview)
	if started {
		// Once a delta is on the wire, an error cannot change HTTP status.
		// EOF without an authoritative answer also means interruption.
		if err != nil || ctx.Err() != nil {
			_ = encoder.Encode(map[string]string{"type": "error"})
		} else {
			_ = encoder.Encode(map[string]any{"type": "answer", "answer": answer})
		}
		return
	}
	if err != nil || ctx.Err() != nil {
		// Do not reflect raw upstream errors, credentials or the quoted text.
		if ctx.Err() != nil {
			writeServiceError(w, http.StatusGatewayTimeout, errors.New("question interrupted"))
			return
		}
		writeServiceError(w, http.StatusBadGateway, errors.New("model returned no usable text answer"))
		return
	}
	writeServiceJSON(w, http.StatusOK, answer)
}
