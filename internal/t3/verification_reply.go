package t3

import (
	"context"
	"slices"
	"strings"
	"unicode"

	"github.com/threads3/threads3/agent"
	"github.com/threads3/threads3/model"
	"github.com/threads3/threads3/schema"
)

const verificationGuidance = "Only describe actions, outputs and test results that have current execution evidence. Treat errors, missing exit status and approval changes explicitly. Never infer that every proposed step ran. When a safe check fails, diagnose and fix the cause within the user's scope, then test the saved result again. A prior answer or a zero exit from an unrelated command proves nothing about the requested outcome."

const provisionalSource = "coder.provisional"

func internalTurn(source string) bool {
	return source == reviewSource || source == invalidCallSource || source == provisionalSource
}

func (s acceptanceState) verificationRequest(req *agent.ModelRequest, enabled bool) *agent.ModelRequest {
	cp := *req
	// Internal, tool-free calls belong to separate conversations. Replaying
	// synthetic assistant turns in the writer's tool conversation can break
	// providers that require their original reasoning state on continuation.
	internal := func(m schema.Message) bool {
		return m.Role == schema.RoleAssistant && len(m.Content) == 1 &&
			internalTurn(m.Content[0].Source)
	}
	if slices.ContainsFunc(req.Messages, internal) {
		cp.Messages = slices.DeleteFunc(slices.Clone(req.Messages), internal)
		if last := req.Messages[len(req.Messages)-1]; internal(last) && last.Content[0].Source == invalidCallSource {
			cp.Messages = append(cp.Messages, quotedMessage("The last response contained invalid JSON. No action from that response ran. Regenerate just the needed call. Respect previous results and decisions."))
		}
	}
	cp.System += "\n" + verificationGuidance
	if s.webDenied {
		cp.System += "\nWeb access was declined for this request. Do not retry it by any route. If this was just a lookup, finish now with a brief limitation in the user’s language. Do not search local files for a substitute, offer workaround commands or repeat a denied URL unless specifically requested. Continue separate requested local work if needed."
		cp.Messages = append(slices.Clone(cp.Messages), quotedMessage("The user declined online access. This decision is final for this request, including command-line clients and delegated requests. For a lookup give one short limitation now. Only continue explicitly requested separate offline work."))
		cp.Tools = slices.DeleteFunc(slices.Clone(cp.Tools), func(t model.ToolDef) bool { return t.Name == "web_fetch" || t.Name == "web_search" })
	} else if s.webFailures > 0 {
		cp.System += "\nA source could not be read. Do not cite that attempt or repeat identical failing calls. If the user limited evidence to one exact URL, a definitive error there (such as HTTP 404) is the finding. Report it without guessing URL variants. Otherwise correct the cause or use another approved source as needed. Explain any remaining gap."
	}
	if s.searched && len(s.sources) == 0 {
		cp.System += "\nOnly search leads are available. Read the original for evidence or explicitly say you could not verify it."
	} else if len(s.sources) > 0 {
		cp.System += "\nOnly link verified claims to successfully retrieved sources from this turn. Use exact URLs and distinguish partial excerpts and retrieval time."
	}
	if enabled {
		if note := s.priorNote(); note != "" {
			cp.Messages = append(slices.Clone(cp.Messages), quotedMessage(note))
		}
		if note := s.missingContext(req.Messages); note != "" {
			cp.Messages = append(slices.Clone(cp.Messages), quotedMessage(note))
		}
		if note := s.reviewHint(); note != "" {
			cp.Messages = append(slices.Clone(cp.Messages), quotedMessage(note))
		}
	}
	if s.handoff != nil {
		if enabled && hasAcceptanceTool(req, checkAcceptance) {
			cp.System += "\n" + handoffGuidance + s.handoff.required()
		} else {
			cp.System += "\nThis is transferred work. Previous claims and checks are unverified here. Respect the current scope and report the missing recheck. Do not claim completion."
		}
	}
	if s.proof.scoped && s.proof.tested {
		cp.System += "\nThe latest check has limited scope. State exactly which examples, tests or files you checked. Do not claim the full suite passed or expand the user's scope."
	}
	if s.proof.edited {
		cp.System += "\nAn approval changed the proposed arguments. Explicitly distinguish the approved action from omitted steps. Do not try to restore omitted operations or report them as completed."
	}
	if s.retrying {
		note := repairGuidance
		if len(s.rows) == 0 {
			note = "The preceding answer is provisional. Inspect the current state first. If work or validation is requested, call plan_acceptance, verify the actual outcome, fix defects within scope and check the saved result. Do not repeat any side effect, weaken an assertion or use a printed claim as a test. If the operator wants to stop or the required work is unavailable, state what remains unverified."
		}
		if s.correctingScope() {
			note = "Correct only the scope of your report. Name the specific checks and state that the full suite was not verified. Do not run any additional operations."
			cp.ToolChoice, cp.Tools = "none", nil
		}
		if s.retryReason != "" {
			note += " " + verificationMessage(s.retryReason, false)
		}
		cp.Messages = append(slices.Clone(cp.Messages), schema.Message{Role: schema.RoleUser, Content: []schema.Block{{Type: schema.BlockText, Text: note}}})
	}
	return &cp
}

func (s acceptanceState) correctingScope() bool {
	return s.retrying && s.retryReason == "scope" && !s.unfinished() && s.handoff.covers(s.rows)
}

// Check before committing the assistant message. Both the console and the
// headless path read the same outcome, including after an approval resume.
// Keep the model usage and the immutable tool history. Do not propagate a
// contradicted answer as a final reply, action instruction or handoff note.
func (s acceptanceState) guardReply(ctx context.Context, req *agent.ModelRequest, resp *agent.ModelResponse, retry bool) {
	if ctx.Err() != nil || resp == nil {
		return
	}
	// Tool choice is a request to the provider. Enforce the reporting-only
	// boundary here too, before the runtime can dispatch an unexpected call.
	if s.correctingScope() && len(resp.ToolCalls()) != 0 {
		resp.End, resp.Retry = true, false
		resp.Message.StopReason = schema.StopEndTurn
		resp.Message.Content = []schema.Block{{Type: schema.BlockText, Text: s.verificationSummary("scope", s.chinese)}}
		resp.Entries = append(resp.Entries, acceptanceLog.MustNew(acceptanceEvent{
			Kind: "unverified", Reason: "scope", Withheld: true, WithheldTestClaim: true,
		}))
		return
	}
	if !resp.End || resp.Retry || resp.Message.StopReason != schema.StopEndTurn || len(resp.ToolCalls()) > 0 {
		return
	}
	text := schema.Text(resp.Message.Content)
	claims := claimsIn(text)
	reason := s.verificationGap(claims)
	if reason == "" {
		// Preserve an honest explanation of the gap. A finished provider
		// turn is not itself evidence that an attempted lookup succeeded.
		if len(s.sources) == 0 && (s.webDenied || s.webFailures > 0 || s.searched) && !s.passed() && !s.proof.changed && !s.proof.tested && len(s.readbacks) == 0 {
			resp.Entries = append(resp.Entries, acceptanceLog.MustNew(acceptanceEvent{Kind: "unverified", Reason: "source"}))
		}
		return
	}
	kind := "unverified"
	if retry && s.shouldRetry(req, resp) {
		kind = "retry"
		resp.Retry, resp.End = true, false
	}
	if claims.any() || kind == "retry" {
		msg := s.verificationSummary(reason, s.chinese || containsHan(text))
		resp.Message.Content = []schema.Block{{Type: schema.BlockText, Text: msg}}
		if kind == "retry" {
			resp.Message.Content[0].Source = provisionalSource
		}
	}
	resp.Entries = append(resp.Entries, acceptanceLog.MustNew(acceptanceEvent{
		Kind: kind, Reason: reason, Withheld: claims.any() || kind == "retry",
		WithheldTestClaim: kind == "unverified" && claims.tests && !s.proof.supportsTests(claims),
	}))
}

func containsHan(text string) bool {
	return strings.IndexFunc(text, func(r rune) bool { return unicode.Is(unicode.Han, r) }) >= 0
}

func (s acceptanceState) shouldRetry(req *agent.ModelRequest, resp *agent.ModelResponse) bool {
	if s.webDenied {
		return false
	}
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
		gap := s.verificationGap(claims)
		return s.unfinished() || s.passed() && (gap == "tests" || gap == "scope")
	}
	// Receiving context, asking for clarification or explaining a project
	// does not by itself authorize another turn of work. The outstanding
	// handoff remains unverified even when no retry is appropriate.
	worked := s.handoff != nil && (s.proof.changed || s.proof.testAttempt)
	return (claims.any() || worked) && s.verificationGap(claims) != "" && hasAcceptanceTool(req, planAcceptance)
}
