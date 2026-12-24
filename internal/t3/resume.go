package t3

import (
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"maps"
	"slices"
	"strings"

	"github.com/threads3/threads3/agent"
	"github.com/threads3/threads3/deep"
)

type ApprovalOption struct {
	ToolCallID string                    `json:"tool_call_id,omitempty"`
	Tool       string                    `json:"tool_name"`
	Allowed    []deep.DecisionType       `json:"allowed,omitempty"`
	Nested     map[string]ApprovalOption `json:"nested,omitempty"`
}

func approvalOption(req deep.ApprovalRequest) ApprovalOption {
	// JSONL v1 exposes the command-line choices. Conditional decisions need
	// an authenticated workspace preview from the service. Leave them on
	// the durable request so the same thread can be resumed in the console.
	allowed := slices.DeleteFunc(slices.Clone(req.Allowed), func(d deep.DecisionType) bool {
		return d == deep.ApproveIf || d == deep.EditIf
	})
	opt := ApprovalOption{ToolCallID: req.CallID, Tool: req.Tool, Allowed: allowed}
	if len(req.Nested) > 0 {
		opt.Nested = make(map[string]ApprovalOption, len(req.Nested))
		for key, nested := range req.Nested {
			opt.Nested[key] = approvalOption(nested)
		}
	}
	return opt
}

func approvalEvent(key string, req deep.ApprovalRequest) Event {
	opt := approvalOption(req)
	if opt.ToolCallID == "" && req.Tool == "task" && len(req.Nested) > 0 {
		opt.ToolCallID = delegationCallID(key)
	}
	return Event{Type: "approval.needed", ApprovalKey: key, ToolCallID: opt.ToolCallID,
		ToolName: opt.Tool, Allowed: opt.Allowed, Nested: opt.Nested}
}

func (s *session) Resume(ctx context.Context, thread, raw string, emit func(Event) error) (Result, error) {
	state, err := readThread(ctx, s.a.Env.Store, thread)
	if err != nil {
		return Result{}, err
	}
	if len(state.effects) != 0 {
		return Result{Status: Blocked, Reason: "outcome_unknown"}, nil
	}
	requests := map[string]deep.ApprovalRequest{}
	turnLimits := map[string]agent.TurnLimitPrompt{}
	for key, pending := range state.awaits {
		if strings.HasPrefix(key, "agent/turn-limit/") {
			var prompt agent.TurnLimitPrompt
			if err := json.Unmarshal(pending.Prompt, &prompt); err != nil {
				return Result{}, fmt.Errorf("decode turn limit %q: %w", key, err)
			}
			turnLimits[key] = prompt
			continue
		}
		// Filesystem permission prompts are durable approvals too. They use a
		// distinct key prefix because they are raised inside deep's filesystem
		// gate rather than by policy middleware; omitting that prefix would make
		// sensitive-file approvals impossible to answer in headless resume.
		if !strings.HasPrefix(key, "deep/policy-approval/") && !strings.HasPrefix(key, "deep/approval/") && !strings.HasPrefix(key, "deep/task-approval/") && !strings.HasPrefix(key, "deep/fs-approval/") {
			continue
		}
		var req deep.ApprovalRequest
		if err := json.Unmarshal(pending.Prompt, &req); err != nil {
			return Result{}, fmt.Errorf("decode approval %q: %w", key, err)
		}
		if req.Tool != "" {
			requests[key] = req
		}
	}
	if len(requests) == 0 && len(turnLimits) == 0 {
		ready, err := s.a.InputReady(ctx, thread)
		if err != nil {
			return Result{}, err
		}
		if !ready && len(state.awaits) != 0 {
			// Unknown pending checkpoints are not safe to bypass with an empty-input
			// stream. The recognized approval and turn-limit keys were decoded above;
			// anything else must wait for an adapter version which understands it.
			return Result{Status: Blocked, Reason: "no_pending_approval"}, nil
		}
		if !ready {
			// Cancellation or process loss can leave an invocation with no durable
			// approval await even though it has not reached the input loop again.
			// The framework's recovery contract is to drive that original input
			// forward with an empty-input stream; a replacement prompt would fork
			// the work and is therefore not implicit recovery. Answers are still
			// rejected here because there is no pending decision they could mean.
			if raw != "" {
				return Result{}, fmt.Errorf("thread has an interrupted invocation but no pending approval accepts answers")
			}
			return s.Continue(ctx, thread, emit)
		}
		return Result{Status: Blocked, Reason: "no_pending_approval"}, nil
	}
	if len(turnLimits) != 0 && len(requests) != 0 {
		// The durable agent loop normally exposes exactly one await at a time.
		// Refuse an impossible mixed state rather than guessing which reviewer
		// decision a partial answers object was meant to authorize.
		return Result{}, fmt.Errorf("thread has mixed turn-limit and tool approvals")
	}
	if raw == "" {
		for _, key := range slices.Sorted(maps.Keys(requests)) {
			if err := emit(approvalEvent(key, requests[key])); err != nil {
				return Result{}, err
			}
		}
		if len(turnLimits) != 0 {
			result := Result{Status: NeedsApproval, Reason: "turn_limit"}
			if len(turnLimits) == 1 {
				for key, prompt := range turnLimits {
					// Callers need the exact durable key to answer the checkpoint.
					// The framework normally exposes one turn-limit await at a time;
					// an impossible multi-key state is still reported as needing a
					// decision, but no single key is guessed for it.
					result.TurnLimitKey = key
					result.MaxTurns = prompt.MaxTurns
				}
			}
			return result, nil
		}
		return Result{Status: NeedsApproval}, nil
	}
	var answers map[string]any
	if len(turnLimits) != 0 {
		answers, err = validateTurnLimitAnswers(json.RawMessage(raw), turnLimits)
	} else {
		answers, err = validateAnswers(json.RawMessage(raw), requests)
	}
	if err != nil {
		return Result{}, err
	}
	return s.consume(ctx, emit, func(ctx context.Context) iter.Seq2[agent.Event, error] {
		return s.a.ResumeStream(ctx, thread, answers)
	})
}

// validateTurnLimitAnswers validates boolean continuation answers keyed by the
// exact durable turn-limit await keys. Turn limits are deliberately not shaped
// as deep approvals: no tool is being authorized, only another bounded block of
// model turns. Keeping the types distinct prevents a tool approval decision
// from accidentally satisfying a run-continuation checkpoint.
func validateTurnLimitAnswers(raw json.RawMessage, requests map[string]agent.TurnLimitPrompt) (map[string]any, error) {
	var input map[string]json.RawMessage
	if err := json.Unmarshal(raw, &input); err != nil || len(input) == 0 {
		return nil, fmt.Errorf("answers must be a non-empty JSON object keyed by pending turn-limit key")
	}
	answers := make(map[string]any, len(input))
	for key, rawAnswer := range input {
		if _, ok := requests[key]; !ok {
			return nil, fmt.Errorf("turn-limit key %q is not pending", key)
		}
		var decoded any
		if err := json.Unmarshal(rawAnswer, &decoded); err != nil {
			return nil, fmt.Errorf("decode turn-limit answer %q: %w", key, err)
		}
		answer, ok := decoded.(bool)
		if !ok {
			// null is especially dangerous here: unmarshalling directly into a
			// bool would convert it to false, durably recording a refusal the
			// caller never explicitly chose and leaving no checkpoint to retry.
			return nil, fmt.Errorf("turn-limit answer %q must be true or false", key)
		}
		answers[key] = answer
	}
	return answers, nil
}

func validateAnswers(raw json.RawMessage, requests map[string]deep.ApprovalRequest) (map[string]any, error) {
	var input map[string]json.RawMessage
	if err := json.Unmarshal(raw, &input); err != nil || len(input) == 0 {
		return nil, fmt.Errorf("answers must be a non-empty JSON object keyed by pending approval key")
	}
	answers := make(map[string]any, len(input))
	for _, key := range slices.Sorted(maps.Keys(input)) {
		req, ok := requests[key]
		if !ok {
			return nil, fmt.Errorf("approval key %q is not pending", key)
		}
		if len(req.Nested) > 0 {
			nested, err := validateAnswers(input[key], req.Nested)
			if err != nil {
				return nil, fmt.Errorf("approval %q: %w", key, err)
			}
			answers[key] = nested
			continue
		}
		var answer deep.Decision
		dec := json.NewDecoder(strings.NewReader(string(input[key])))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&answer); err != nil {
			return nil, fmt.Errorf("invalid decision for approval %q", key)
		}
		if !slices.Contains(req.Allowed, answer.Type) {
			return nil, fmt.Errorf("decision %q is not allowed for approval %q", answer.Type, key)
		}
		if answer.Type == deep.ApproveIf || answer.Type == deep.EditIf {
			var condition WriteCondition
			if json.Unmarshal(answer.Condition, &condition) != nil || condition.Path == "" || condition.Before == "" || condition.After == "" {
				return nil, fmt.Errorf("a write review is required for approval %q", key)
			}
		} else if len(answer.Condition) != 0 {
			return nil, fmt.Errorf("a condition requires approve_if or edit_if for approval %q", key)
		}
		if answer.Type == deep.Edit || answer.Type == deep.EditIf {
			var args map[string]json.RawMessage
			if err := json.Unmarshal(answer.Args, &args); err != nil || args == nil {
				return nil, fmt.Errorf("edit for approval %q requires an args object", key)
			}
		} else if len(answer.Args) > 0 {
			return nil, fmt.Errorf("args may only be sent with edit or edit_if for approval %q", key)
		}
		answers[key] = answer
	}
	return answers, nil
}
