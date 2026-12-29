package t3

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/threads3/threads3/deep"
	"github.com/threads3/threads3/log"
	"github.com/threads3/threads3/schema"
)

// ProjectHistory is an intermediate, local projection, never a wire payload.
// Only the input receipts may supply user text. The product layer selects,
// redacts and bounds that text before offering it for review.
type ProjectHistory struct {
	verified     bool   // all current outcomes have concrete receipts
	retried      bool   // an acceptance retry was requested during this turn
	currentInput string // only an input with a completed reply at this exact boundary
	Requests     []ServiceOperatorMessage
	Replies      []ProjectReply
	Plan         []ProjectCheck
	Checks       []ProjectCheck
	Shortened    bool
}

// After identifies the latest operator input at this reply, so an incoming
// handoff can be ordered between two replies in the original conversation.
type ProjectReply struct {
	After string
	Text  string
}

type ProjectCheck struct {
	Goal   string `json:"goal"`
	Status string `json:"status"`
	Method string `json:"method,omitempty"`
}

// ProjectHistoryAt reads exactly one completed branch prefix. A stored turn
// without its conversation boundary is not evidence for a different turn.
func (s *Service) ProjectHistoryAt(ctx context.Context, task, thread, boundary string) (ProjectHistory, error) {
	var history ProjectHistory
	if boundary == "" || !taskOwnsThread(task, thread) {
		return history, errors.New("invalid project conversation")
	}
	h, err := s.store.Threads.Open(ctx, thread, log.ReadOnly)
	if err != nil {
		return history, err
	}
	defer h.Close()
	all, err := log.All(ctx, h)
	if err != nil {
		return history, err
	}
	path, err := log.Path(all, h.Leaf())
	if err != nil {
		return history, err
	}
	ids, err := history.project(path, boundary)
	if err != nil || len(ids) == 0 {
		return history, err
	}
	threads := map[string]bool{thread: true}
	for parent := h.Header().Parent; parent != "" && !threads[parent] && len(threads) < 9; {
		threads[parent] = true
		info, err := s.store.Threads.Stat(ctx, parent)
		if err != nil {
			break
		}
		parent = info.Header.Parent
	}
	rows, err := s.store.messages.forkMessages(ctx, ids, threads)
	if err != nil {
		return history, err
	}
	for _, id := range ids {
		for _, row := range rows {
			if row.ID == id && row.State == ServiceOperatorMessageAdmitted {
				history.Requests = append(history.Requests, row)
				break
			}
		}
	}
	history.Shortened = history.Shortened || len(history.Requests) != len(ids)
	return history, nil
}

func (h *ProjectHistory) project(path []log.Entry, boundary string) ([]string, error) {
	var ids []string
	seen := map[string]bool{}
	var candidate string
	found := false
	turnStart := 0
	input := ""
	for i, e := range path {
		if found {
			if log.Message.Is(e) || forkReceipt(e) != "" || log.Await.Is(e) {
				return nil, errors.New("conversation advanced past the project version")
			}
			continue
		}
		if id := forkReceipt(e); id != "" && !seen[id] {
			seen[id] = true
			ids = append(ids, id)
			input = id
		}
		// Only the last assistant text immediately preceding an input wait
		// is a completed reply. Exclude thinking, tool calls, results, inbox
		// payloads and internal agent messages, even when they contain text.
		if log.Message.Is(e) {
			m, err := log.Message.Decode(e)
			if err != nil {
				return nil, err
			}
			candidate = ""
			if m.Role == schema.RoleAssistant {
				var parts []string
				for _, b := range m.Content {
					if b.Type == schema.BlockToolUse || b.Type == schema.BlockToolResult {
						parts = nil
						break
					}
					if b.Type == schema.BlockText && !internalTurn(b.Source) && b.Text != "" {
						parts = append(parts, b.Text)
					}
				}
				candidate = strings.TrimSpace(strings.Join(parts, "\n"))
			}
		}
		if !log.Await.Is(e) {
			continue
		}
		a, err := log.Await.Decode(e)
		if err != nil {
			return nil, err
		}
		if !strings.HasPrefix(a.Key, "agent/input/") {
			continue
		}
		if candidate != "" {
			reply := ProjectReply{Text: candidate}
			if len(ids) > 0 {
				reply.After = ids[len(ids)-1]
			}
			h.Replies = append(h.Replies, reply)
			if e.ID == boundary {
				h.currentInput = input
			}
		}
		candidate = ""
		if e.ID != boundary {
			turnStart = i + 1
			input = ""
			continue
		}
		found = true
		// Only a successfully persisted plan from this turn is current. Older
		// lists may already have been superseded by a handoff or correction.
		todos, _, err := deep.Todos.Get(path[turnStart : i+1])
		if err != nil {
			return nil, err
		}
		for _, todo := range todos {
			if strings.TrimSpace(todo.Content) == "" {
				continue
			}
			if len(h.Plan) == 12 {
				h.Shortened = true
				break
			}
			h.Plan = append(h.Plan, ProjectCheck{Goal: todo.Content, Status: todo.Status})
		}
		state, err := projectAcceptance(path[:i+1])
		if err != nil {
			return nil, err
		}
		h.retried = state.retries > 0
		h.verified = state.passed() && !state.proof.uncertain && state.proof.problem == "" && state.unverified == "" && (state.review == nil || state.review.Status == "verified")
		for _, row := range state.rows {
			if len(row.Receipts) == 0 || slices.ContainsFunc(row.Receipts, func(r receipt) bool { return r.Status != "passed" || r.Entry == "" }) {
				h.verified = false
			}
			status := row.Status
			if state.waitingReview() && status == "passed" {
				status = "pending"
			}
			h.Checks = append(h.Checks, ProjectCheck{Goal: row.Goal, Status: status, Method: row.Method})
		}
		// Carry bounded obligations only. A correction retires an earlier
		// outcome. No observations or file fingerprints cross machines.
		prior := state.prior
		if state.contract != nil {
			prior = state.contract.Keep
		}
		for _, g := range prior {
			if slices.ContainsFunc(h.Checks, func(r ProjectCheck) bool { return r.Goal == g.Goal }) {
				continue
			}
			if len(h.Checks) >= 8 {
				h.Shortened = true
				break
			}
			h.Checks = append(h.Checks, ProjectCheck{Goal: g.Goal, Method: g.Method, Status: "pending"})
		}
	}
	if !found {
		return nil, errors.New("project turn not found on the active branch")
	}
	// Preserve the original request even in a long conversation. Order by
	// actual occurrence, including steering messages, not wall-clock time.
	if len(ids) > 5 {
		ids = append(ids[:1], ids[len(ids)-4:]...)
		h.Shortened = true
	}
	if len(h.Replies) > 2 {
		h.Replies = h.Replies[len(h.Replies)-2:]
		h.Shortened = true
	}
	return ids, nil
}
