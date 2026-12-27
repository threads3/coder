package t3

import (
	"context"
	"slices"
	"strings"
	"unicode"

	"github.com/threads3/threads3/agent"
	"github.com/threads3/threads3/schema"
)

const verificationGuidance = "Only describe actions, outputs and test results that have current execution evidence. Treat errors, missing exit status and approval changes explicitly. Never infer that every proposed step ran. When a safe check fails, diagnose and fix the cause within the user's scope, then test the saved result again. A prior answer or a zero exit from an unrelated command proves nothing about the requested outcome."

func (s acceptanceState) verificationRequest(req *agent.ModelRequest, enabled bool) *agent.ModelRequest {
	cp := *req
	cp.System += "\n" + verificationGuidance
	if s.handoff != nil {
		if enabled && hasAcceptanceTool(req, checkAcceptance) {
			cp.System += "\n" + handoffGuidance + s.handoff.required()
		} else {
			cp.System += "\nThis is transferred work. Previous claims and checks are unverified here. Respect the current scope and report the missing recheck. Do not claim completion."
		}
	}
	if s.proof.edited {
		cp.System += "\nAn approval changed the proposed arguments. Explicitly distinguish the approved action from omitted steps. Do not try to restore omitted operations or report them as completed."
	}
	if s.retrying {
		note := repairGuidance
		if len(s.rows) == 0 {
			note = "The preceding answer is provisional. Inspect the current state first. If work or validation is requested, call plan_acceptance, verify the actual outcome, fix defects within scope and check the saved result. Do not repeat any side effect, weaken an assertion or use a printed claim as a test. If the operator wants to stop or the required work is unavailable, state what remains unverified."
		}
		if s.retryReason != "" {
			note += " " + verificationMessage(s.retryReason, false)
		}
		cp.Messages = append(slices.Clone(req.Messages), schema.Message{Role: schema.RoleUser, Content: []schema.Block{{Type: schema.BlockText, Text: note}}})
	}
	return &cp
}

// Check before committing the assistant message. Both the console and the
// headless path read the same outcome, including after an approval resume.
// Keep the model usage and the immutable tool history. Do not propagate a
// contradicted answer as a final reply, action instruction or handoff note.
func (s acceptanceState) guardReply(ctx context.Context, req *agent.ModelRequest, resp *agent.ModelResponse, retry bool) {
	if ctx.Err() != nil || resp == nil || !resp.End || resp.Retry || resp.Message.StopReason != schema.StopEndTurn || len(resp.ToolCalls()) > 0 {
		return
	}
	text := schema.Text(resp.Message.Content)
	claims := claimsIn(text)
	reason := s.verificationGap(claims)
	if reason == "" {
		return
	}
	kind := "unverified"
	if retry && s.shouldRetry(req, resp) {
		kind = "retry"
		resp.Retry, resp.End = true, false
	}
	if claims.any() {
		msg := s.verificationSummary(reason, s.chinese || containsHan(text))
		resp.Message.Content = []schema.Block{{Type: schema.BlockText, Text: msg}}
	}
	resp.Entries = append(resp.Entries, acceptanceLog.MustNew(acceptanceEvent{
		Kind: kind, Reason: reason, Withheld: claims.any(),
		WithheldTestClaim: kind == "unverified" && claims.tests && !s.proof.supportsTests(claims),
	}))
}

func containsHan(text string) bool {
	return strings.IndexFunc(text, func(r rune) bool { return unicode.Is(unicode.Han, r) }) >= 0
}

func (s acceptanceState) shouldRetry(req *agent.ModelRequest, resp *agent.ModelResponse) bool {
	if resp == nil || !resp.End || resp.Retry || resp.Message.StopReason != schema.StopEndTurn || len(resp.ToolCalls()) > 0 || req.ToolChoice == "none" || s.retrying || s.declined || s.retries >= 2 || s.supervising || s.proof.uncertain || s.proof.editedShell || !hasAcceptanceTool(req, checkAcceptance) {
		return false
	}
	claims := claimsIn(schema.Text(resp.Message.Content))
	if claims.commit || claims.push || claims.cleanup || s.verificationGap(claims) == "edited" {
		// A missing external action or removal is not a reason to try
		// that action again. Preserve the gap for the operator.
		return false
	}
	if len(s.rows) > 0 {
		return s.unfinished() || s.passed() && s.verificationGap(claims) == "tests"
	}
	// Receiving context, asking for clarification or explaining a project
	// does not by itself authorize another turn of work. The outstanding
	// handoff remains unverified even when no retry is appropriate.
	worked := s.handoff != nil && (s.proof.changed || s.proof.testAttempt)
	return (claims.any() || worked) && s.verificationGap(claims) != "" && hasAcceptanceTool(req, planAcceptance)
}
