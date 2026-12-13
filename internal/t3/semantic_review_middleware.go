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

// semanticReviewNoPlanningMiddleware enforces the one-shot nature of the
// reviewer inside the child agent. Fixed-50 transcripts showed the model
// spending whole budgeted turns on todo_write before reading the diff; those
// entries are useful for a long-running parent task but are pure overhead for
// a bounded second opinion. The prompt still asks for direct evidence-first
// review, while this guard removes the escape hatch deterministically instead
// of relying on prompt compliance.
type semanticReviewNoPlanningMiddleware struct{}

func (semanticReviewNoPlanningMiddleware) Name() string { return "semantic_review_no_planning" }

func (semanticReviewNoPlanningMiddleware) WrapTool(next agent.ToolHandler) agent.ToolHandler {
	return func(c durable.Ctx, call *agent.ToolCall) (agent.ToolOutcome, error) {
		if call.Name == "todo_write" {
			text := "tool call denied by semantic review boundary: todo_write is planning overhead for this one-shot review; inspect the diff evidence directly"
			return agent.ToolOutcome{Result: tool.TextResult(text, true)}, nil
		}
		return next(c, call)
	}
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
				firstInBatch, err := semanticReviewFirstInCurrentBatch(c, call)
				if err != nil {
					return agent.ToolOutcome{}, err
				}
				if !firstInBatch {
					return agent.ToolOutcome{Result: tool.TextResult(
						SemanticReviewRejectionPrefix+" another semantic_review task appears earlier in the same assistant reply; use that one review instead of batching duplicates",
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
	// The reviewer can inspect files but cannot execute git. Diff markers in
	// GOAL_AND_CONSTRAINTS, VERIFICATION or UNCERTAINTY do not tell it which
	// uncommitted lines changed, so the evidence must be inside the actual
	// CANDIDATE_DIFF section. Require both a hunk/diff marker and payload
	// evidence: either added/removed text lines or explicit metadata-only patch
	// content such as an executable-bit transition. A bare "@@" mention is still
	// just prose about a diff, not the candidate patch itself. This is a guardrail,
	// not a parser for the patch; the reviewer remains responsible for judging whether
	// the copied evidence is complete.
	candidate := semanticReviewSection(description, "CANDIDATE_DIFF:", "VERIFICATION:")
	if strings.TrimSpace(candidate) == "" {
		return "CANDIDATE_DIFF is empty"
	}
	if !strings.Contains(candidate, "diff --git") && !strings.Contains(candidate, "@@") {
		return "CANDIDATE_DIFF does not contain recognizable unified-diff evidence"
	}
	if !semanticReviewHasPatchPayload(candidate) {
		return "CANDIDATE_DIFF does not contain patch content or metadata changes"
	}
	return ""
}

func semanticReviewSection(description, start, end string) string {
	// Headings are prompt syntax only when they begin at column zero. They may
	// still carry content after the colon on the same line: model output often
	// uses "VERIFICATION: passed ..." instead of putting the first result on the
	// next line. Column-zero anchoring is the important safety property for
	// unified diffs because context, addition and removal lines are prefixed by
	// a space, plus or minus; a quoted heading inside the patch therefore cannot
	// terminate the parent's real CANDIDATE_DIFF section.
	description = strings.ReplaceAll(description, "\r\n", "\n")
	inSection := false
	found := false
	terminated := false
	var lines []string
	for _, line := range strings.Split(description, "\n") {
		if !inSection {
			if rest, ok := semanticReviewHeadingLine(line, start); ok {
				inSection = true
				found = true
				if rest != "" {
					lines = append(lines, rest)
				}
			}
			continue
		}
		if _, ok := semanticReviewHeadingLine(line, end); ok {
			terminated = true
			break
		}
		lines = append(lines, line)
	}
	if !found || !terminated {
		return ""
	}
	return strings.Join(lines, "\n")
}

func semanticReviewHeadingLine(line, heading string) (string, bool) {
	if !strings.HasPrefix(line, heading) {
		return "", false
	}
	// Trim the separator whitespace after an inline heading. This validation
	// only needs the payload text; the original untruncated description is still
	// what the delegated reviewer receives.
	return strings.TrimSpace(strings.TrimPrefix(line, heading)), true
}

func semanticReviewHasPatchPayload(diff string) bool {
	for _, line := range strings.Split(diff, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "+") && !strings.HasPrefix(line, "+++") {
			return true
		}
		if strings.HasPrefix(line, "-") && !strings.HasPrefix(line, "---") {
			return true
		}
		// Executable-bit, rename/copy and binary patches are real behavioral
		// diffs even though they may contain no added or removed text lines.
		// Accept their explicit git metadata as patch evidence; a bare header or
		// index line by itself still does not prove that the parent copied a
		// candidate change.
		for _, prefix := range []string{
			"old mode ", "new mode ",
			"similarity index ", "dissimilarity index ",
			"rename from ", "rename to ", "copy from ", "copy to ",
			"Binary files ", "GIT binary patch",
		} {
			if strings.HasPrefix(line, prefix) {
				return true
			}
		}
	}
	return false
}

// semanticReviewFirstInCurrentBatch determines whether this call is the first
// semantic_review delegation in the assistant message that requested it. The
// agent executes all tool calls from one reply against the same pre-tool branch
// snapshot and commits their outcome entries in one batch. Without this check,
// two batched calls would both observe semanticReviewUsed=false before either
// outcome had a chance to commit. The scan is deterministic under replay
// because the tool branch snapshot is cut at the exact assistant message being
// executed rather than at the current thread leaf.
func semanticReviewFirstInCurrentBatch(c durable.Ctx, call *agent.ToolCall) (bool, error) {
	rt := agent.RuntimeOf(c)
	if rt == nil {
		// Direct middleware unit use has no assistant batch snapshot. Production
		// agent execution always does; absence here means there is no batch to
		// police rather than evidence of a duplicate.
		return true, nil
	}
	for i := len(rt.Entries) - 1; i >= 0; i-- {
		entry := rt.Entries[i]
		if !log.Message.Is(entry) {
			continue
		}
		message, err := log.Message.Decode(entry)
		if err != nil {
			return false, fmt.Errorf("decode semantic review batch message: %w", err)
		}
		if message.Role != schema.RoleAssistant {
			continue
		}
		containsCall := false
		firstSemanticReview := ""
		for _, block := range message.Content {
			if block.Type != schema.BlockToolUse || block.ToolName != "task" {
				continue
			}
			var in semanticReviewTaskInput
			if err := json.Unmarshal(block.Input, &in); err != nil || in.SubagentType != SemanticReviewSubagent {
				continue
			}
			if firstSemanticReview == "" {
				firstSemanticReview = block.ToolCallID
			}
			if block.ToolCallID == call.ID {
				containsCall = true
			}
		}
		if containsCall {
			return firstSemanticReview == call.ID, nil
		}
	}
	// The framework's tool snapshot contract guarantees that the calling
	// assistant message is present. If an older or foreign log layout does not
	// provide it, there is still no evidence of a same-batch duplicate; the
	// durable used marker remains the authoritative cross-turn guard.
	return true, nil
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
