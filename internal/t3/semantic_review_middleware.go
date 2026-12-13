package t3

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/threads3/threads3/agent"
	"github.com/threads3/threads3/durable"
	"github.com/threads3/threads3/log"
	"github.com/threads3/threads3/schema"
	"github.com/threads3/threads3/tool"
)

// semanticReviewUsed records whether the current user run has already spent
// its one semantic review delegation. It is durable agent state rather than an
// in-memory boolean so cancellation, process restart and replay all preserve
// the same contract instead of silently allowing a second review after
// recovery.
var semanticReviewUsed = agent.NewState[bool]("coder.semantic_review_used")

// SemanticReviewRejectionPrefix identifies middleware rejections that happened
// before the child reviewer was started. Eval evidence uses this exact prefix
// to separate contract-correction attempts from real reviewer invocations;
// changing it therefore requires updating the evaluator in the same commit.
const SemanticReviewRejectionPrefix = "semantic_review delegation rejected before execution:"

type semanticReviewTaskInput struct {
	Description         string          `json:"description"`
	SubagentType        string          `json:"subagent_type"`
	ResponseSchema      json.RawMessage `json:"response_schema"`
	ResponseSchemaCamel json.RawMessage `json:"responseSchema"`
}

// semanticReviewDelegationMiddleware enforces the product contract that the
// workflow prompt only explains. This matters because modern tool-using models
// are otherwise prone to two expensive failure modes: delegating with a vague
// description (the reviewer cannot run git and therefore cannot reconstruct
// which uncommitted lines changed), or copying a large model-invented response
// schema into the task input even though the host-owned schema is authoritative.
// The middleware deliberately answers before execution: an invalid attempt is
// visible to the parent as a correctable tool error and does not consume the
// one real review.
func semanticReviewDelegationMiddleware() agent.Middleware {
	return agent.MiddlewareFuncs("coder_semantic_review_contract", agent.MiddlewareOptions{
		WrapTool: func(next agent.ToolHandler) agent.ToolHandler {
			return func(c durable.Ctx, call *agent.ToolCall) (agent.ToolOutcome, error) {
				if call.Name != "task" {
					return next(c, call)
				}
				var in semanticReviewTaskInput
				if err := json.Unmarshal(call.Input, &in); err != nil || in.SubagentType != SemanticReviewSubagent {
					// Malformed task JSON and delegations to other sub-agents are
					// owned by the ordinary task validation/delegation path.
					return next(c, call)
				}
				if problem := semanticReviewInputProblem(in); problem != "" {
					return agent.ToolOutcome{Result: tool.TextResult(
						SemanticReviewRejectionPrefix+" "+problem+
							". This rejected attempt did not use the review; retry once with GOAL_AND_CONSTRAINTS, CANDIDATE_DIFF, VERIFICATION and UNCERTAINTY sections and no response_schema.",
						true)}, nil
				}
				used, err := semanticReviewUsedInCurrentRun(c)
				if err != nil {
					return agent.ToolOutcome{}, err
				}
				if used {
					return agent.ToolOutcome{Result: tool.TextResult(
						SemanticReviewRejectionPrefix+" this user run already used its one semantic review; use the existing report instead of delegating again",
						true)}, nil
				}

				out, err := next(c, call)
				if err != nil {
					return out, err
				}
				entry, entryErr := semanticReviewUsed.Entry(true)
				if entryErr != nil {
					return agent.ToolOutcome{}, entryErr
				}
				// Middleware-owned outcome entries commit in the same atomic batch
				// as the child report. A crash before commit therefore replays the
				// unfinished delegation, while a committed report can never be
				// followed by a second review after restart.
				out.Entries = append(out.Entries, entry)
				return out, nil
			}
		},
	})
}

func semanticReviewInputProblem(in semanticReviewTaskInput) string {
	if len(in.ResponseSchema) != 0 || len(in.ResponseSchemaCamel) != 0 {
		return "response_schema is host-owned and must not be supplied by the parent"
	}
	description := strings.TrimSpace(in.Description)
	if len(description) < 240 {
		return "description is too short to contain the goal, exact diff, verification evidence and uncertainty"
	}
	for _, heading := range []string{"GOAL_AND_CONSTRAINTS:", "CANDIDATE_DIFF:", "VERIFICATION:", "UNCERTAINTY:"} {
		if !strings.Contains(description, heading) {
			return "description is missing required heading " + heading
		}
	}
	// The reviewer can inspect files but cannot execute git. A heading alone is
	// not enough: require evidence that a unified diff or hunk body was actually
	// copied into the prompt. This is a workflow guardrail, not a parser for the
	// patch itself; the human-readable reviewer remains responsible for judging
	// whether the copied evidence is complete.
	if !strings.Contains(description, "diff --git") && !strings.Contains(description, "@@") && !strings.Contains(description, "+++") {
		return "CANDIDATE_DIFF does not contain recognizable unified-diff evidence"
	}
	return ""
}

// semanticReviewUsedInCurrentRun projects the marker only after the latest
// real user input. Interactive sessions can reuse one durable thread for many
// independent tasks, so a review spent on an earlier task must not suppress the
// required review for the next user run. Tool results are user-role messages in
// the wire conversation but are not user-input boundaries.
func semanticReviewUsedInCurrentRun(c durable.Ctx) (bool, error) {
	rt := agent.RuntimeOf(c)
	if rt == nil {
		return false, nil
	}
	entries := rt.Entries
	start := 0
	for i, entry := range entries {
		if !log.Message.Is(entry) {
			continue
		}
		message, err := log.Message.Decode(entry)
		if err != nil {
			return false, fmt.Errorf("decode semantic review boundary message: %w", err)
		}
		if isSemanticReviewUserBoundary(message) {
			start = i + 1
		}
	}
	used, found, err := semanticReviewUsed.Get(entries[start:])
	if err != nil {
		return false, fmt.Errorf("decode semantic review state: %w", err)
	}
	return found && used, nil
}

func isSemanticReviewUserBoundary(message schema.Message) bool {
	if message.Role != schema.RoleUser || agent.IsInternalUserMessage(message) {
		return false
	}
	for _, block := range message.Content {
		if block.Type != schema.BlockToolResult {
			return true
		}
	}
	return false
}
