package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/threads3/coder/internal/t3"
)

type replyFrame struct {
	ID    string `json:"id"`
	From  int64  `json:"from"`
	Delta string `json:"delta"`
}

// This optional, read-only follower never invokes a model. The durable entries
// stream remains the only source of final messages, including after reconnect.
func (c serviceControl) replyStream(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	task, thread := r.PathValue("id"), r.URL.Query().Get("thread_id")
	if task == "" || thread == "" || len(thread) > 4096 {
		writeServiceError(w, http.StatusBadRequest, errors.New("task and thread required"))
		return
	}
	if !c.service.LiveRepliesEnabled() {
		writeServiceError(w, http.StatusNotFound, errors.New("live reply previews unavailable"))
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	output := http.NewResponseController(w)
	var previous t3.LiveReply
	var flushed time.Time
	for {
		current, err := c.service.CurrentReply(r.Context(), task, thread)
		if err != nil {
			return
		}
		if previous != current {
			delta := current.Text
			if previous.ID == current.ID {
				delta = strings.TrimPrefix(delta, previous.Text)
			}
			data, err := json.Marshal(replyFrame{ID: current.ID, From: current.From, Delta: delta})
			if err != nil {
				return
			}
			if _, err = fmt.Fprintf(w, "event: reply\ndata: %s\n\n", data); err != nil {
				return
			}
			previous = current
			flushed = time.Time{}
		} else if time.Since(flushed) > 10*time.Second {
			if _, err = fmt.Fprint(w, ": listening\n\n"); err != nil {
				return
			}
			flushed = time.Time{}
		}
		if flushed.IsZero() {
			if output.Flush() != nil {
				return
			}
			flushed = time.Now()
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(current.RefreshInterval()):
		}
	}
}
