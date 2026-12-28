package t3

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/threads3/threads3/agent"
	"github.com/threads3/threads3/deep"
	"github.com/threads3/threads3/integrations/model/fake"
	"github.com/threads3/threads3/integrations/model/openai"
	"github.com/threads3/threads3/integrations/model/provider"
	"github.com/threads3/threads3/model"
	"github.com/threads3/threads3/sandbox"
	"github.com/threads3/threads3/schema"
	"github.com/threads3/threads3/x/code"
)

func TestTaskWorkflowPromptWorkspaceContext(t *testing.T) {
	if taskWorkflowPrompt(false, true) != workflowPrompt || !strings.Contains(taskWorkflowPrompt(true, true), "without a project") {
		t.Fatal("only a task launched without a project should receive the managed workspace instructions")
	}
}

func TestWorkflowPromptReachesModel(t *testing.T) {
	s := interactiveFixture(t, func(w http.ResponseWriter, _ *http.Request, req modelRequest) {
		var prompt string
		for _, message := range req.Messages {
			if message.Role == "system" {
				var text string
				if err := json.Unmarshal(message.Content, &text); err != nil {
					t.Errorf("decode system message: %v", err)
				}
				prompt += text
			}
		}
		for _, want := range []string{"general-purpose workspace agent", "coding, writing, file organization, analysis", "Respond in the language of the user", "1. Understand", "Keep the edited destination", "Skip Git history", "Do not invent deadlines", "Do not retry a declined action", "Keep previous corrections", "2. Locate", "3. Plan", "4. Modify", "one-off scripts and expected files", "unrelated temporary files", "5. Verify", "6. Review", "7. Report", "passed, failed, blocked, and not run", "unless you ran it and observed success"} {
			if !strings.Contains(prompt, want) {
				t.Errorf("model system prompt missing %q", want)
			}
		}
		sseReply(w, map[string]any{"content": "Fixture response"}, "stop")
	})
	result, err := s.Run(t.Context(), "workflow-fixture", "Review the workspace", func(Event) error { return nil })
	if err != nil || result.Status != Completed {
		t.Fatalf("run: %+v, %v", result, err)
	}
}

func runDelegation(t *testing.T, steps ...fake.Step) (Result, []Event) {
	t.Helper()
	task := modelTool("delegate-1", "task", `{"description":"Work on a file","subagent_type":"general-purpose"}`)
	model := fake.New(fake.Config{Steps: append([]fake.Step{task}, steps...)})
	a, err := code.New(model, code.Config{
		Workdir: t.TempDir(), ConfigDir: t.TempDir(), ApprovalMode: code.ModeAsk,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	s := session{a: a}
	var events []Event
	res, err := s.Run(t.Context(), "fixture", "Delegate the work", func(ev Event) error {
		events = append(events, ev)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return res, events
}

func modelTool(id, name, args string) fake.Step {
	return fake.Step{Message: &schema.Message{
		Role: schema.RoleAssistant, StopReason: schema.StopToolUse,
		Content: []schema.Block{{Type: schema.BlockToolUse, ToolCallID: id, ToolName: name, Input: json.RawMessage(args)}},
	}}
}

func TestStableScratchKeyPersistsAcrossAdapterReopen(t *testing.T) {
	text := func(value string) fake.Step {
		return fake.Step{Message: &schema.Message{
			Role: schema.RoleAssistant, StopReason: schema.StopEndTurn,
			Content: []schema.Block{{Type: schema.BlockText, Text: value}},
		}}
	}
	var constructions atomic.Int32
	provider.Register("stablescratchfixture", func(_ func(string) string, _ string) (model.Model, error) {
		var steps []fake.Step
		if constructions.Add(1) == 1 {
			steps = []fake.Step{
				modelTool("write-cache", "bash", `{"command":"mkdir -p \"$TMPDIR/dependency-cache\" && printf cached > \"$TMPDIR/dependency-cache/proof\""}`),
				text("cache populated"),
			}
		} else {
			steps = []fake.Step{
				modelTool("reuse-cache", "bash", `{"command":"if [ -f \"$TMPDIR/dependency-cache/proof\" ]; then printf reused > \"$TMPDIR/reused\"; fi"}`),
				text("cache reused"),
			}
		}
		return fake.New(fake.Config{Steps: steps}), nil
	})
	t.Cleanup(func() { provider.Register("stablescratchfixture", nil) })

	cfg := Config{Workdir: t.TempDir(), ConfigDir: t.TempDir(), Model: "stablescratchfixture:main", ApprovalMode: "auto", StableScratchKey: "task-scratch"}
	t.Cleanup(func() { _ = RemoveStableScratch(cfg) })
	first, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if res, err := first.Run(t.Context(), "stable-scratch-first", "populate scratch", func(Event) error { return nil }); err != nil || res.Status != Completed {
		t.Fatalf("first run %+v error %v", res, err)
	}
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}
	stableDir, err := StableScratchDir(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(filepath.Join(stableDir, "dependency-cache", "proof")); err != nil || string(raw) != "cached" {
		t.Fatalf("cache after first close %q error %v", raw, err)
	}

	second, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if res, err := second.Run(t.Context(), "stable-scratch-second", "reuse scratch", func(Event) error { return nil }); err != nil || res.Status != Completed {
		t.Fatalf("second run %+v error %v", res, err)
	}
	if err := second.Close(); err != nil {
		t.Fatal(err)
	}
	if raw, err := os.ReadFile(filepath.Join(stableDir, "reused")); err != nil || string(raw) != "reused" {
		t.Fatalf("reopened adapter did not reuse stable scratch %q error %v", raw, err)
	}
	if got := constructions.Load(); got != 2 {
		t.Fatalf("provider constructions = %d, want one for each reopened session", got)
	}
	if err := RemoveStableScratch(cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stableDir); !os.IsNotExist(err) {
		t.Fatalf("stable scratch after explicit cleanup: %v", err)
	}
}

func TestExploreSubAgentIsRegisteredReadOnly(t *testing.T) {
	workdir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workdir, "notes.txt"), []byte("explore evidence\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var requests atomic.Int32
	var sawParentGuidance, sawChildPrompt, sawFileEvidence atomic.Bool
	var childTools atomic.Value
	s := interactiveFixtureAt(t, workdir, "auto", func(w http.ResponseWriter, _ *http.Request, req modelRequest) {
		switch requests.Add(1) {
		case 1:
			sawParentGuidance.Store(strings.Contains(requestSystemText(req), "read-only explore sub-agent"))
			sseTool(w, "delegate-explore", "task", `{"description":"Inspect notes.txt","subagent_type":"explore"}`)
		case 2:
			sawChildPrompt.Store(strings.Contains(requestSystemText(req), "read-only exploration sub-agent"))
			childTools.Store(requestToolNames(req))
			sseTool(w, "explore-read", "read_file", `{"path":"notes.txt"}`)
		case 3:
			sawFileEvidence.Store(strings.Contains(requestToolText(req), "explore evidence"))
			sseReply(w, map[string]any{"content": "report: notes contain explore evidence"}, "stop")
		case 4:
			if !strings.Contains(requestToolText(req), "report: notes contain explore evidence") {
				t.Errorf("parent did not receive the exploration report: %q", requestToolText(req))
			}
			sseReply(w, map[string]any{"content": "Exploration complete."}, "stop")
		default:
			t.Error("unexpected extra model request")
			http.Error(w, "unexpected extra model request", http.StatusBadRequest)
		}
	})
	result, err := s.Run(t.Context(), "explore-fixture", "Inspect the workspace read-only", func(Event) error { return nil })
	if err != nil || result.Status != Completed {
		t.Fatalf("run: %+v, %v", result, err)
	}
	if requests.Load() != 4 || !sawParentGuidance.Load() || !sawChildPrompt.Load() || !sawFileEvidence.Load() {
		t.Fatalf("requests=%d parentGuidance=%v childPrompt=%v evidence=%v", requests.Load(), sawParentGuidance.Load(), sawChildPrompt.Load(), sawFileEvidence.Load())
	}
	names, ok := childTools.Load().(map[string]bool)
	if !ok {
		t.Fatal("exploration request did not expose its tool set")
	}
	for _, want := range []string{"read_file", "list_dir", "glob", "grep"} {
		if !names[want] {
			t.Errorf("explore missing read-only tool %s in %v", want, names)
		}
	}
	for _, unwanted := range []string{"write_file", "edit_file", "delete", "apply_patch", "bash", "bash_output", "kill_process", "task", "web_fetch", "web_search"} {
		if names[unwanted] {
			t.Errorf("explore exposes unsafe or out-of-scope tool %s in %v", unwanted, names)
		}
	}
}

const validSemanticReviewDescription = `GOAL_AND_CONSTRAINTS:
Implement the documented no-ID sentinel exactly; make the smallest behavioral patch and preserve unrelated work.

CANDIDATE_DIFF:
diff --git a/render.go b/render.go
--- a/render.go
+++ b/render.go
@@ -10,7 +10,7 @@ func id_for_label(label string) string {
-	return ""
+	return None
 }

VERIFICATION:
python -m pytest tests/test_render.py -q -> passed, 1 test.
UNCERTAINTY:
The exact no-ID sentinel semantics still need review against contract.txt.`

func validSemanticReviewTaskInput(t *testing.T) string {
	t.Helper()
	description, err := json.Marshal(validSemanticReviewDescription)
	if err != nil {
		t.Fatal(err)
	}
	return `{"description":` + string(description) + `,"subagent_type":"semantic_review"}`
}

func TestSemanticReviewSubAgentIsRegisteredReadOnly(t *testing.T) {
	workdir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workdir, "contract.txt"), []byte("id_for_label returns None when no ID is available\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reportJSON := `{"verdict":"concerns","summary":"candidate may violate the documented sentinel","findings":[{"severity":"blocker","category":"api_contract","evidence":"contract.txt documents None as the no-ID sentinel","recommendation":"return None and verify the exact sentinel","confidence":"high"}]}`

	var requests atomic.Int32
	var sawParentGuidance, sawChildPrompt, sawFileEvidence, sawSchemaInjection, sawSchemaCorrection atomic.Bool
	var childTools atomic.Value
	s := interactiveFixtureAt(t, workdir, "auto", func(w http.ResponseWriter, _ *http.Request, req modelRequest) {
		switch requests.Add(1) {
		case 1:
			system := requestSystemText(req)
			sawParentGuidance.Store(strings.Contains(system, "semantic_review") && strings.Contains(system, "exactly one self-contained review") && strings.Contains(system, "semantic_review cannot run git") && strings.Contains(system, "exact unified candidate diff") && strings.Contains(system, "report schema is fixed by coder") && strings.Contains(system, "never copy or supply response_schema") && strings.Contains(system, "do not ask semantic_review for another report shape") && strings.Contains(system, "broad or long-running regression matrix before the review") && strings.Contains(system, "unverified assurances"))
			sseTool(w, "delegate-review", "task", validSemanticReviewTaskInput(t))
		case 2:
			system := requestSystemText(req)
			sawChildPrompt.Store(strings.Contains(system, "read-only semantic patch reviewer") && strings.Contains(system, "exactly one JSON object") && strings.Contains(system, "only verification_gap findings means \"inconclusive\"") && strings.Contains(system, "overrides any parent-requested report shape") && strings.Contains(system, "not a mandatory checklist") && strings.Contains(system, "vary both the input and the reference/clock") && strings.Contains(system, "happy path alone") && strings.Contains(system, "unverified hypothesis") && strings.Contains(system, "Report at most three material findings"))
			for _, message := range req.Messages {
				if message.Role == "user" && bytes.Contains(message.Content, []byte("additionalProperties")) && bytes.Contains(message.Content, []byte("confidence")) && bytes.Contains(message.Content, []byte("maxItems")) {
					sawSchemaInjection.Store(true)
				}
			}
			childTools.Store(requestToolNames(req))
			sseTool(w, "review-read", "read_file", `{"path":"contract.txt"}`)
		case 3:
			sawFileEvidence.Store(strings.Contains(requestToolText(req), "returns None"))
			// Deliberately omit confidence from the first report. The parent task
			// input omitted response_schema entirely, so only the host-owned
			// registration can make the delegation boundary reject and repair this
			// answer before the parent sees it.
			sseReply(w, map[string]any{"content": `{"verdict":"concerns","summary":"candidate may violate the documented sentinel","findings":[{"severity":"blocker","category":"api_contract","evidence":"contract.txt documents None as the no-ID sentinel","recommendation":"return None and verify the exact sentinel"}]}`}, "stop")
		case 4:
			for _, message := range req.Messages {
				if message.Role == "user" && bytes.Contains(message.Content, []byte("does not match the response schema")) {
					sawSchemaCorrection.Store(true)
				}
			}
			sseReply(w, map[string]any{"content": reportJSON}, "stop")
		case 5:
			if !strings.Contains(requestToolText(req), `"verdict":"concerns"`) {
				t.Errorf("parent did not receive the semantic review report: %q", requestToolText(req))
			}
			sseReply(w, map[string]any{"content": "Review finding resolved."}, "stop")
		default:
			t.Error("unexpected extra model request")
			http.Error(w, "unexpected extra model request", http.StatusBadRequest)
		}
	})
	result, err := s.Run(t.Context(), "semantic-review-fixture", "Review the behavioral patch", func(Event) error { return nil })
	if err != nil || result.Status != Completed {
		t.Fatalf("run: %+v, %v", result, err)
	}
	if requests.Load() != 5 || !sawParentGuidance.Load() || !sawChildPrompt.Load() || !sawFileEvidence.Load() || !sawSchemaInjection.Load() || !sawSchemaCorrection.Load() {
		t.Fatalf("requests=%d parentGuidance=%v childPrompt=%v evidence=%v schemaInjection=%v schemaCorrection=%v", requests.Load(), sawParentGuidance.Load(), sawChildPrompt.Load(), sawFileEvidence.Load(), sawSchemaInjection.Load(), sawSchemaCorrection.Load())
	}
	names, ok := childTools.Load().(map[string]bool)
	if !ok {
		t.Fatal("semantic review request did not expose its tool set")
	}
	for _, want := range []string{"read_file", "list_dir", "glob", "grep"} {
		if !names[want] {
			t.Errorf("semantic_review missing read-only tool %s in %v", want, names)
		}
	}
	for _, unwanted := range []string{"write_file", "edit_file", "delete", "apply_patch", "bash", "bash_output", "kill_process", "task", "web_fetch", "web_search"} {
		if names[unwanted] {
			t.Errorf("semantic_review exposes unsafe or out-of-scope tool %s in %v", unwanted, names)
		}
	}

	// The benchmark analyzer consumes committed parent task calls rather than
	// streaming lifecycle events. This assertion pins that substrate: the parent
	// call carries both the semantic_review input type and the child's strict
	// JSON report as ordinary durable tool evidence.
	var reviewCall *ToolCall
	for i := range result.ToolCalls {
		if result.ToolCalls[i].Name == "task" && strings.Contains(string(result.ToolCalls[i].Input), `"subagent_type":"semantic_review"`) {
			reviewCall = &result.ToolCalls[i]
		}
	}
	if reviewCall == nil || !strings.Contains(reviewCall.OutputText, `"verdict":"concerns"`) {
		t.Fatalf("committed semantic review call %+v", result.ToolCalls)
	}
}

func TestSemanticReviewBudgetCapsActiveReviewer(t *testing.T) {
	workdir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workdir, "contract.txt"), []byte("id_for_label returns None when no ID is available\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	reportJSON := `{"verdict":"pass","summary":"bounded review found no material semantic concern","findings":[]}`

	var parentRequests, childRequests atomic.Int32
	var sawWrapup, wrapupRemovedTools atomic.Bool
	s := interactiveFixtureAt(t, workdir, "auto", func(w http.ResponseWriter, _ *http.Request, req modelRequest) {
		system := requestSystemText(req)
		if strings.Contains(system, "read-only semantic patch reviewer") {
			n := childRequests.Add(1)
			if n == 1 {
				sseTool(w, "review-plan", "todo_write", `{"todos":[{"content":"plan the review","status":"in_progress"}]}`)
				return
			}
			if n == 2 && !strings.Contains(requestToolText(req), "todo_write is planning overhead") {
				t.Errorf("semantic review child did not receive the deterministic todo_write denial: %q", requestToolText(req))
			}
			if n <= 8 {
				if len(req.Tools) == 0 {
					t.Errorf("semantic review child request %d lost tools before budget exhaustion", n)
				}
				sseTool(w, "review-read-"+strconv.Itoa(int(n)), "read_file", `{"path":"contract.txt"}`)
				return
			}
			if n != 9 {
				t.Errorf("semantic review continued after its bounded wrap-up request: child request %d", n)
				http.Error(w, "unexpected child continuation", http.StatusBadRequest)
				return
			}
			for _, message := range req.Messages {
				if bytes.Contains(message.Content, []byte("run budget is exhausted")) {
					sawWrapup.Store(true)
				}
			}
			wrapupRemovedTools.Store(len(req.Tools) == 0)
			sseReply(w, map[string]any{"content": reportJSON}, "stop")
			return
		}

		n := parentRequests.Add(1)
		switch n {
		case 1:
			sseTool(w, "delegate-review", "task", validSemanticReviewTaskInput(t))
		case 2:
			if !strings.Contains(requestToolText(req), `"verdict":"pass"`) {
				t.Errorf("parent did not receive bounded semantic review report: %q", requestToolText(req))
			}
			sseReply(w, map[string]any{"content": "Bounded review complete."}, "stop")
		default:
			t.Errorf("unexpected extra parent request %d", n)
			http.Error(w, "unexpected extra parent request", http.StatusBadRequest)
		}
	})
	result, err := s.Run(t.Context(), "semantic-review-budget-fixture", "Review the behavioral patch", func(Event) error { return nil })
	if err != nil || result.Status != Completed {
		t.Fatalf("run: %+v, %v", result, err)
	}
	if parentRequests.Load() != 2 || childRequests.Load() != 9 || !sawWrapup.Load() || !wrapupRemovedTools.Load() {
		t.Fatalf("parent=%d child=%d wrapup=%v noTools=%v", parentRequests.Load(), childRequests.Load(), sawWrapup.Load(), wrapupRemovedTools.Load())
	}
}

func TestSemanticReviewInputProblemRequiresDiffEvidenceInCandidateSection(t *testing.T) {
	// The reviewer cannot run git, so a mention of unified-diff syntax outside
	// CANDIDATE_DIFF is not evidence it can inspect. This shape reproduced the
	// contract hole: the empty diff section passed only because VERIFICATION
	// happened to quote a hunk header.
	description := `GOAL_AND_CONSTRAINTS:
Implement the documented behavior with the smallest patch. Preserve every existing caller contract, inspect the relevant edge matrix, keep unrelated files unchanged, and report exactly which verification commands ran before finalizing the behavioral change.

CANDIDATE_DIFF:

VERIFICATION:
The compiler output mentions @@ while explaining an unrelated hunk.
UNCERTAINTY:
The candidate diff still needs review.`
	if problem := semanticReviewInputProblem(semanticReviewTaskInput{Description: description, SubagentType: SemanticReviewSubagent}); problem == "" {
		t.Fatal("empty CANDIDATE_DIFF accepted because another section mentioned unified-diff syntax")
	}
	if problem := semanticReviewInputProblem(semanticReviewTaskInput{Description: validSemanticReviewDescription, SubagentType: SemanticReviewSubagent}); problem != "" {
		t.Fatalf("valid self-contained review input rejected: %s", problem)
	}

	quotedHeading := strings.Replace(validSemanticReviewDescription, "@@ -10,7 +10,7 @@ func id_for_label(label string) string {\n-\treturn \"\"", "@@ -10,7 +10,7 @@ func id_for_label(label string) string {\n VERIFICATION:\n-\treturn \"\"", 1)
	if problem := semanticReviewInputProblem(semanticReviewTaskInput{Description: quotedHeading, SubagentType: SemanticReviewSubagent}); problem != "" {
		t.Fatalf("diff context quoting a later heading rejected: %s", problem)
	}

	modeOnly := strings.Replace(validSemanticReviewDescription, `diff --git a/render.go b/render.go
--- a/render.go
+++ b/render.go
@@ -10,7 +10,7 @@ func id_for_label(label string) string {
-	return ""
+	return None
 }`, `diff --git a/script.sh b/script.sh
old mode 100644
new mode 100755`, 1)
	if problem := semanticReviewInputProblem(semanticReviewTaskInput{Description: modeOnly, SubagentType: SemanticReviewSubagent}); problem != "" {
		t.Fatalf("mode-only executable-bit diff rejected: %s", problem)
	}

	inlineEnd := strings.Replace(validSemanticReviewDescription, "\nVERIFICATION:\npython", "\nVERIFICATION: python", 1)
	if problem := semanticReviewInputProblem(semanticReviewTaskInput{Description: inlineEnd, SubagentType: SemanticReviewSubagent}); problem != "" {
		t.Fatalf("inline VERIFICATION heading rejected: %s", problem)
	}

	crlf := strings.ReplaceAll(validSemanticReviewDescription, "\n", "\r\n")
	if problem := semanticReviewInputProblem(semanticReviewTaskInput{Description: crlf, SubagentType: SemanticReviewSubagent}); problem != "" {
		t.Fatalf("CRLF review input rejected: %s", problem)
	}
}

func TestSemanticReviewDelegationContractRejectsIncompleteAndRepeat(t *testing.T) {
	workdir := t.TempDir()
	reportJSON := `{"verdict":"pass","summary":"contract evidence is sufficient","findings":[]}`
	var parentRequests, childRequests atomic.Int32
	var sawIncompleteRejection, sawRepeatRejection atomic.Bool
	s := interactiveFixtureAt(t, workdir, "auto", func(w http.ResponseWriter, _ *http.Request, req modelRequest) {
		if strings.Contains(requestSystemText(req), "read-only semantic patch reviewer") {
			childRequests.Add(1)
			sseReply(w, map[string]any{"content": reportJSON}, "stop")
			return
		}

		n := parentRequests.Add(1)
		switch n {
		case 1:
			sseTool(w, "incomplete-review", "task", `{"description":"Review the patch","subagent_type":"semantic_review"}`)
		case 2:
			sawIncompleteRejection.Store(strings.Contains(requestToolText(req), "rejected before execution") && strings.Contains(requestToolText(req), "GOAL_AND_CONSTRAINTS"))
			sseTool(w, "valid-review", "task", validSemanticReviewTaskInput(t))
		case 3:
			if !strings.Contains(requestToolText(req), `"verdict":"pass"`) {
				t.Errorf("valid semantic review did not execute: %q", requestToolText(req))
			}
			sseTool(w, "repeat-review", "task", validSemanticReviewTaskInput(t))
		case 4:
			sawRepeatRejection.Store(strings.Contains(requestToolText(req), "already used its one semantic review"))
			sseReply(w, map[string]any{"content": "done"}, "stop")
		default:
			t.Errorf("unexpected extra parent request %d", n)
			http.Error(w, "unexpected extra parent request", http.StatusBadRequest)
		}
	})
	result, err := s.Run(t.Context(), "semantic-review-contract-fixture", "Review the behavioral patch", func(Event) error { return nil })
	if err != nil || result.Status != Completed {
		t.Fatalf("run: %+v, %v", result, err)
	}
	if parentRequests.Load() != 4 || childRequests.Load() != 1 || !sawIncompleteRejection.Load() || !sawRepeatRejection.Load() {
		t.Fatalf("parent=%d child=%d incomplete=%v repeat=%v", parentRequests.Load(), childRequests.Load(), sawIncompleteRejection.Load(), sawRepeatRejection.Load())
	}
}

func TestSemanticReviewDelegationContractRejectsBatchedDuplicate(t *testing.T) {
	reportJSON := `{"verdict":"pass","summary":"contract evidence is sufficient","findings":[]}`
	var parentRequests, childRequests atomic.Int32
	var sawExecutedReport, sawBatchRejection atomic.Bool
	s := interactiveFixtureAt(t, t.TempDir(), "auto", func(w http.ResponseWriter, _ *http.Request, req modelRequest) {
		if strings.Contains(requestSystemText(req), "read-only semantic patch reviewer") {
			childRequests.Add(1)
			sseReply(w, map[string]any{"content": reportJSON}, "stop")
			return
		}

		n := parentRequests.Add(1)
		switch n {
		case 1:
			input := validSemanticReviewTaskInput(t)
			sseReply(w, map[string]any{"tool_calls": []any{
				map[string]any{"index": 0, "id": "review-a", "type": "function", "function": map[string]string{"name": "task", "arguments": input}},
				map[string]any{"index": 1, "id": "review-b", "type": "function", "function": map[string]string{"name": "task", "arguments": input}},
			}}, "tool_calls")
		case 2:
			text := requestToolText(req)
			sawExecutedReport.Store(strings.Contains(text, `"verdict":"pass"`))
			sawBatchRejection.Store(strings.Contains(text, "same assistant reply") || strings.Contains(text, "already used its one semantic review"))
			sseReply(w, map[string]any{"content": "done"}, "stop")
		default:
			t.Errorf("unexpected extra parent request %d", n)
			http.Error(w, "unexpected extra parent request", http.StatusBadRequest)
		}
	})
	result, err := s.Run(t.Context(), "semantic-review-batch-fixture", "Review the behavioral patch", func(Event) error { return nil })
	if err != nil || result.Status != Completed {
		t.Fatalf("run: %+v, %v", result, err)
	}
	if parentRequests.Load() != 2 || childRequests.Load() != 1 || !sawExecutedReport.Load() || !sawBatchRejection.Load() {
		t.Fatalf("parent=%d child=%d report=%v rejection=%v", parentRequests.Load(), childRequests.Load(), sawExecutedReport.Load(), sawBatchRejection.Load())
	}
}

// prepareNonTempLinkedWorktree creates a source repository outside /tmp and
// a linked worktree in the test's ordinary temporary tree. /var/tmp is
// intentional: using t.TempDir for the source would accidentally satisfy the
// old benchmark-only /tmp special case and fail to reproduce repositories in
// a user's home directory. The helper returns the worktree and its absolute
// common Git metadata directory.
func prepareNonTempLinkedWorktree(t *testing.T) (string, string) {
	t.Helper()
	source, err := os.MkdirTemp("/var/tmp", "coder-git-source-")
	if err != nil {
		t.Skipf("/var/tmp is not writable: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(source) })
	runGit := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = source
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %s: %v", args, out, err)
		}
		return string(out)
	}
	runGit("init", "-q")
	runGit("config", "user.email", "coder-test@example.com")
	runGit("config", "user.name", "coder test")
	if err := os.WriteFile(filepath.Join(source, "tracked.txt"), []byte("tracked\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit("add", "tracked.txt")
	runGit("commit", "-qm", "initial")

	worktree := filepath.Join(t.TempDir(), "worktree")
	runGit("worktree", "add", "-q", "-b", "coder-test", worktree, "HEAD")
	common := strings.TrimSpace(runGit("-C", worktree, "rev-parse", "--path-format=absolute", "--git-common-dir"))
	if !strings.HasPrefix(common, source) {
		t.Fatalf("test setup did not create linked metadata outside the worktree: %q", common)
	}
	return worktree, common
}

// TestNetworkedGitInspectionReadsNonTempRepositoryMetadata reproduces the
// default-product topology that matters outside benchmark temporary
// directories: the user's original repository lives somewhere such as their
// home directory, while coder edits a linked worktree. Networked sandboxes
// deliberately restrict host reads, so fixed-argv git inspection needs an
// explicit grant for that repository's common metadata directory. The grant
// must not depend on the repository happening to live under /tmp.
func TestNetworkedGitInspectionReadsNonTempRepositoryMetadata(t *testing.T) {
	if runtime.GOOS != "linux" || !sandbox.Default().Available() {
		t.Skip("linux sandbox unavailable")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}

	worktree, common := prepareNonTempLinkedWorktree(t)

	toolTexts := func(req modelRequest) []string {
		var out []string
		for _, message := range req.Messages {
			if message.Role != "tool" {
				continue
			}
			var text string
			if err := json.Unmarshal(message.Content, &text); err == nil {
				out = append(out, text)
			}
		}
		return out
	}

	var requests atomic.Int32
	const report = "The direct shell read failed. git_status reported the branch coder-test."
	var sawBranch, shellDenied atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req modelRequest
		if r.URL.Path != "/v1/chat/completions" || json.NewDecoder(r.Body).Decode(&req) != nil {
			t.Error("invalid fixture request")
			http.Error(w, "invalid fixture request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		switch requests.Add(1) {
		case 1:
			// The metadata grant belongs only to fixed-argv repository
			// inspection. Arbitrary shell commands must remain unable to read
			// the source repository metadata directly, because shell is the
			// much broader prompt-injection and exfiltration surface.
			args, _ := json.Marshal(map[string]string{"command": "cat " + common + "/config"})
			sseTool(w, "probe-shell", "bash", string(args))
		case 2:
			texts := toolTexts(req)
			if len(texts) == 0 {
				t.Error("bash probe result missing")
			} else {
				shellDenied.Store(!strings.Contains(texts[len(texts)-1], "repositoryformatversion"))
			}
			sseTool(w, "inspect-git", "git_status", `{}`)
		case 3:
			texts := toolTexts(req)
			for _, text := range texts {
				if strings.Contains(text, "## coder-test") {
					sawBranch.Store(true)
				}
			}
			if !sawBranch.Load() {
				t.Errorf("git_status failed in networked linked worktree: %#v", texts)
			}
			// Report the two distinct outcomes. A generic success claim
			// after the failed probe requires another model turn.
			sseReply(w, map[string]any{"content": report}, "stop")
		default:
			t.Error("unexpected extra model request")
			http.Error(w, "unexpected extra model request", http.StatusBadRequest)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("OPENAI_BASE_URL", server.URL+"/v1")
	t.Setenv("OPENAI_API_KEY", "fixture")

	session, err := Open(Config{
		Workdir: worktree, ConfigDir: t.TempDir(), Model: "openai:initial",
		ApprovalMode: "auto", GitCommonDir: common, SandboxNetwork: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	result, err := session.Run(t.Context(), "linked-worktree", "Inspect git status", func(Event) error { return nil })
	if err != nil || result.Status != Completed {
		t.Fatalf("run: %+v, %v", result, err)
	}
	if result.Text != report {
		t.Errorf("lost the distinction between shell access and git_status: %q", result.Text)
	}
	if requests.Load() != 3 || !sawBranch.Load() || !shellDenied.Load() {
		t.Fatalf("requests=%d sawBranch=%v shellDenied=%v", requests.Load(), sawBranch.Load(), shellDenied.Load())
	}
}

// TestOfflineGitInspectionDoesNotRestrictToolchainReads reproduces a Nix-style
// installation: the git executable itself lives outside the small set of
// system roots used by a read-restricted bubblewrap namespace. Offline
// automatic execution must preserve that executable for git_status without
// granting unrelated host reads to either the shim or the general shell.
func TestOfflineGitInspectionDoesNotRestrictToolchainReads(t *testing.T) {
	if runtime.GOOS != "linux" || !sandbox.Default().Available() {
		t.Skip("linux sandbox unavailable")
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git unavailable")
	}
	worktree, common := prepareNonTempLinkedWorktree(t)

	// A shim outside /usr, /bin, /lib and /opt stands in for a Nix store or
	// another user-managed toolchain installation. It delegates to the real git
	// binary, so the test exercises sandbox path visibility rather than reusing
	// the host's normally visible /usr/bin/git by accident.
	toolchain, err := os.MkdirTemp("/var/tmp", "coder-git-toolchain-")
	if err != nil {
		t.Skipf("/var/tmp is not writable: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(toolchain) })
	shim := filepath.Join(toolchain, "git")
	neighbor := filepath.Join(toolchain, "private-data")
	if err := os.WriteFile(neighbor, []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Fail the inspection if the entire toolchain directory was exposed.
	if err := os.WriteFile(shim, []byte("#!/bin/sh\nif [ -r "+neighbor+" ]; then exit 42; fi\nexec "+realGit+" \"$@\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Keep system bin directories out of PATH so the test cannot silently fall
	// back to /usr/bin/git. bwrap itself still has to be discoverable before it
	// creates the namespace, so expose only that launcher beside the shim.
	bwrapPath, err := exec.LookPath("bwrap")
	if err != nil {
		t.Skip("bwrap unavailable")
	}
	if err := os.Symlink(bwrapPath, filepath.Join(toolchain, "bwrap")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", toolchain)

	var requests atomic.Int32
	var sawBranch atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req modelRequest
		if r.URL.Path != "/v1/chat/completions" || json.NewDecoder(r.Body).Decode(&req) != nil {
			t.Error("invalid fixture request")
			http.Error(w, "invalid fixture request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		switch requests.Add(1) {
		case 1:
			sseTool(w, "inspect-git", "git_status", `{}`)
		case 2:
			var outputs []string
			for _, message := range req.Messages {
				if message.Role != "tool" {
					continue
				}
				var text string
				if err := json.Unmarshal(message.Content, &text); err == nil {
					outputs = append(outputs, text)
					if strings.Contains(text, "## coder-test") {
						sawBranch.Store(true)
					}
				}
			}
			if !sawBranch.Load() {
				t.Errorf("offline git_status output: %#v", outputs)
			}
			sseReply(w, map[string]any{"content": "done"}, "stop")
		default:
			t.Error("unexpected extra model request")
			http.Error(w, "unexpected extra model request", http.StatusBadRequest)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("OPENAI_BASE_URL", server.URL+"/v1")
	t.Setenv("OPENAI_API_KEY", "fixture")

	session, err := Open(Config{
		Workdir: worktree, ConfigDir: t.TempDir(), Model: "openai:initial",
		ApprovalMode: "auto", GitCommonDir: common,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = session.Close() })
	result, err := session.Run(t.Context(), "offline-linked-worktree", "Inspect git status", func(Event) error { return nil })
	if err != nil || result.Status != Completed {
		t.Fatalf("run: %+v, %v", result, err)
	}
	if requests.Load() != 2 || !sawBranch.Load() {
		t.Fatalf("requests=%d sawBranch=%v", requests.Load(), sawBranch.Load())
	}
}

func TestResumeCanContinueTurnLimit(t *testing.T) {
	workdir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workdir, "note.txt"), []byte("evidence\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	final := fake.Step{Message: &schema.Message{Role: schema.RoleAssistant, StopReason: schema.StopEndTurn,
		Content: []schema.Block{{Type: schema.BlockText, Text: "continued and done"}}}}
	m := fake.New(fake.Config{Steps: []fake.Step{
		modelTool("read-1", "read_file", `{"path":"note.txt"}`),
		final,
	}})
	a, err := code.New(m, code.Config{
		Workdir: workdir, ConfigDir: t.TempDir(), ApprovalMode: code.ModeAuto,
		DeepOptions: []deep.Option{deep.WithAgentOptions(func(c *agent.Config) { c.MaxTurns = 1 })},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	s := session{a: a}

	first, err := s.Run(t.Context(), "turn-limit-fixture", "inspect the note", func(Event) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if first.Status != Blocked || first.Reason != "turn_limit" || first.TurnLimitKey == "" || first.MaxTurns != 1 {
		t.Fatalf("first result %+v, want a one-turn continuation boundary", first)
	}

	answers, err := json.Marshal(map[string]bool{first.TurnLimitKey: true})
	if err != nil {
		t.Fatal(err)
	}
	resumed, err := s.Resume(t.Context(), "turn-limit-fixture", string(answers), func(Event) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if resumed.Status != Completed || resumed.Text != "continued and done" {
		t.Fatalf("resumed result %+v", resumed)
	}
}

func TestResumeContinuesInterruptedInvocation(t *testing.T) {
	workdir, configDir := t.TempDir(), t.TempDir()
	var requests atomic.Int32
	firstSeen := make(chan struct{})
	releaseFirst := make(chan struct{})
	var firstOnce atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if requests.Add(1) == 1 {
			if firstOnce.CompareAndSwap(false, true) {
				close(firstSeen)
			}
			select {
			case <-r.Context().Done():
			case <-releaseFirst:
			}
			return
		}
		sseReply(w, map[string]any{"content": "recovered original input"}, "stop")
	}))
	t.Cleanup(server.Close)
	t.Setenv("OPENAI_BASE_URL", server.URL+"/v1")
	t.Setenv("OPENAI_API_KEY", "fixture")

	cfg := Config{Workdir: workdir, ConfigDir: configDir, Model: "openai:initial", ApprovalMode: "auto"}
	first, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	runCtx, cancelRun := context.WithCancel(context.Background())
	type runOutcome struct {
		result Result
		err    error
	}
	outcome := make(chan runOutcome, 1)
	go func() {
		result, err := first.Run(runCtx, "cancel-reopen-fixture", "finish the original input", func(Event) error { return nil })
		outcome <- runOutcome{result: result, err: err}
	}()
	select {
	case <-firstSeen:
	case <-time.After(10 * time.Second):
		t.Fatal("model fixture did not receive the first request")
	}
	cancelRun()
	var initial runOutcome
	select {
	case initial = <-outcome:
	case <-time.After(10 * time.Second):
		t.Fatal("canceled run did not finish")
	}
	if initial.err == nil {
		t.Fatalf("canceled run unexpectedly succeeded: %+v", initial.result)
	}
	close(releaseFirst)
	if err := first.Close(); err != nil {
		t.Fatal(err)
	}

	reopened, err := Open(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	resumed, err := reopened.Resume(t.Context(), "cancel-reopen-fixture", "", func(Event) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if resumed.Status != Completed || resumed.Text != "recovered original input" {
		t.Fatalf("interrupted invocation did not continue after reopen: %+v", resumed)
	}
	if requests.Load() != 2 {
		t.Fatalf("model requests = %d, want original attempt plus one recovery attempt", requests.Load())
	}
}

func TestValidateTurnLimitAnswersRejectsNull(t *testing.T) {
	requests := map[string]agent.TurnLimitPrompt{"agent/turn-limit/0/50": {MaxTurns: 50}}
	if _, err := validateTurnLimitAnswers(json.RawMessage(`{"agent/turn-limit/0/50":null}`), requests); err == nil {
		t.Fatal("null turn-limit answer was accepted as an implicit refusal")
	}
	answers, err := validateTurnLimitAnswers(json.RawMessage(`{"agent/turn-limit/0/50":true}`), requests)
	if err != nil {
		t.Fatal(err)
	}
	if answers["agent/turn-limit/0/50"] != true {
		t.Fatalf("answers %#v, want explicit true", answers)
	}
}

func TestApplyPatchRollback(t *testing.T) {
	workdir := t.TempDir()
	readonly := filepath.Join(workdir, "readonly")
	if err := os.Mkdir(readonly, 0o500); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(readonly, 0o500); err != nil {
		t.Fatal(err)
	}
	probe := filepath.Join(readonly, "probe")
	if err := os.WriteFile(probe, []byte("probe"), 0o600); err == nil {
		_ = os.Remove(probe)
		t.Skip("directory permissions are not enforced")
	}

	patch := "*** Begin Patch\n*** Add File: created.txt\n+created\n*** Add File: readonly/blocked.txt\n+blocked\n*** End Patch\n"
	input, err := json.Marshal(map[string]string{"patch": patch})
	if err != nil {
		t.Fatal(err)
	}
	var requests atomic.Int32
	s := interactiveFixtureAt(t, workdir, "auto", func(w http.ResponseWriter, _ *http.Request, req modelRequest) {
		switch requests.Add(1) {
		case 1:
			sseTool(w, "patch-1", "apply_patch", string(input))
		case 2:
			var sawRollback bool
			for _, message := range req.Messages {
				sawRollback = sawRollback || message.Role == "tool" && bytes.Contains(message.Content, []byte("rolled back the whole patch"))
			}
			if !sawRollback {
				t.Errorf("model did not receive rollback evidence: %+v", req.Messages)
			}
			sseReply(w, map[string]any{"content": "Finished."}, "stop")
		case 3:
			if !strings.Contains(requestText(req), "provisional") {
				t.Error("missing repair opportunity")
			}
			sseReply(w, map[string]any{"content": "Finished."}, "stop")
		default:
			t.Error("unexpected extra model request")
			http.Error(w, "unexpected extra model request", http.StatusBadRequest)
		}
	})
	result, err := s.Run(t.Context(), "atomic-patch-fixture", "Apply the patch", func(Event) error { return nil })
	if err != nil || result.Status != Blocked || result.Reason != "result_unverified" || result.Text == "Finished." {
		t.Fatalf("run: %+v, %v", result, err)
	}
	if _, err := os.Stat(filepath.Join(workdir, "created.txt")); !os.IsNotExist(err) {
		t.Fatalf("successful addition was not rolled back: %v", err)
	}
	if requests.Load() != 3 {
		t.Fatalf("model requests = %d, want 3", requests.Load())
	}
}

func TestBackgroundProcessLifecycle(t *testing.T) {
	if !sandbox.Default().Available() {
		t.Skip("exec sandbox unavailable")
	}
	procPattern := regexp.MustCompile(`proc_[0-9a-f]{32}`)
	toolArgs := func(v map[string]any) string {
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}

	var requests atomic.Int32
	var sawOutput, sawKill atomic.Bool
	s := interactiveFixtureMode(t, "auto", func(w http.ResponseWriter, _ *http.Request, req modelRequest) {
		switch requests.Add(1) {
		case 1:
			sseTool(w, "bash-start", "bash", toolArgs(map[string]any{
				"command": "printf 'ready\\n'; sleep 30", "run_in_background": true,
			}))
		case 2:
			procID := procPattern.FindString(requestToolText(req))
			if procID == "" {
				t.Errorf("background start result had no process id: %q", requestToolText(req))
				sseReply(w, map[string]any{"content": "missing process"}, "stop")
				return
			}
			sseTool(w, "bash-output", "bash_output", toolArgs(map[string]any{"process_id": procID}))
		case 3:
			text := requestToolText(req)
			sawOutput.Store(strings.Contains(text, "ready") && strings.Contains(text, "status=running"))
			if !sawOutput.Load() {
				t.Errorf("bash_output did not observe running process output: %q", text)
			}
			procID := procPattern.FindString(text)
			if procID == "" {
				t.Errorf("bash_output request context lost process id: %q", text)
				sseReply(w, map[string]any{"content": "missing process"}, "stop")
				return
			}
			sseTool(w, "bash-kill", "kill_process", toolArgs(map[string]any{"process_id": procID}))
		case 4:
			text := requestToolText(req)
			sawKill.Store(strings.Contains(text, ": killed"))
			if !sawKill.Load() {
				t.Errorf("kill_process did not report killed: %q", text)
			}
			sseReply(w, map[string]any{"content": "Background lifecycle complete."}, "stop")
		default:
			t.Error("unexpected extra model request")
			http.Error(w, "unexpected extra model request", http.StatusBadRequest)
		}
	})
	var events []Event
	result, err := s.Run(t.Context(), "background-process-fixture", "Run and stop a background process", func(ev Event) error {
		events = append(events, ev)
		return nil
	})
	if err != nil || result.Status != Completed {
		t.Fatalf("run: %+v, %v", result, err)
	}
	if requests.Load() != 4 || !sawOutput.Load() || !sawKill.Load() {
		t.Fatalf("requests=%d output=%v kill=%v", requests.Load(), sawOutput.Load(), sawKill.Load())
	}
	seen := map[string]bool{}
	for _, ev := range events {
		if ev.Type == "tool.call" {
			seen[ev.ToolName] = true
		}
	}
	for _, name := range []string{"bash", "bash_output", "kill_process"} {
		if !seen[name] {
			t.Fatalf("missing %s tool event: %+v", name, events)
		}
	}
}

func TestRebuildKeepsBackgroundProcess(t *testing.T) {
	if !sandbox.Default().Available() {
		t.Skip("exec sandbox unavailable")
	}

	// The first agent starts a supervised background process and then finishes
	// its turn. No request is needed from the replacement model: the regression
	// being exercised happens during rebuild itself, when coder constructs the
	// replacement x/code agent and closes the agent that originally started the
	// process.
	var requests atomic.Int32
	s := interactiveFixtureMode(t, "auto", func(w http.ResponseWriter, _ *http.Request, _ modelRequest) {
		switch requests.Add(1) {
		case 1:
			sseTool(w, "bash-start", "bash", `{"command":"printf 'ready\\n'; sleep 30","run_in_background":true}`)
		case 2:
			sseReply(w, map[string]any{"content": "Background process started."}, "stop")
		default:
			t.Error("unexpected extra model request")
			http.Error(w, "unexpected extra model request", http.StatusBadRequest)
		}
	})
	result, err := s.Run(t.Context(), "rebuild-process-fixture", "Start a background process", func(Event) error { return nil })
	if err != nil || result.Status != Completed {
		t.Fatalf("run: %+v, %v", result, err)
	}

	// The process lease is the user-visible lifecycle contract. Reading it is
	// more precise than probing a pid: even if the exact child timing changes,
	// the framework must keep the lease running across a rebuild and must move it
	// to killed only when the final owning agent closes.
	processDir := filepath.Join(s.a.Env.SessionDir, "processes")
	matches, err := filepath.Glob(filepath.Join(processDir, "proc_*.json"))
	if err != nil || len(matches) != 1 {
		t.Fatalf("process leases %v, %v", matches, err)
	}
	readStatus := func() string {
		data, err := os.ReadFile(matches[0])
		if err != nil {
			t.Fatal(err)
		}
		var meta struct {
			Status string `json:"status"`
		}
		if err := json.Unmarshal(data, &meta); err != nil {
			t.Fatal(err)
		}
		return meta.Status
	}
	if status := readStatus(); status != "running" {
		t.Fatalf("initial process lease status %q", status)
	}

	// rebuild is the same code path used by interactive /model. It deliberately
	// constructs the replacement before closing the old agent; the pinned
	// framework uses that overlap to hand the shared process manager from the
	// old x/code agent to the new one without killing supervised work.
	if _, err := s.rebuild("openai:replacement"); err != nil {
		t.Fatal(err)
	}
	if status := readStatus(); status != "running" {
		t.Fatalf("process lease status after rebuild %q", status)
	}

	// The final close still owns cleanup. This assertion prevents the handoff
	// fix from becoming a leak: once no replacement agent remains, closing the
	// session must terminate the process group and publish the terminal state.
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && readStatus() != "killed" {
		time.Sleep(20 * time.Millisecond)
	}
	if status := readStatus(); status != "killed" {
		t.Fatalf("process lease status after final close %q", status)
	}
}

func TestNestedApprovalLinksDelegationCall(t *testing.T) {
	res, events := runDelegation(t, modelTool("write-1", "write_file", `{"path":"sample.txt","content":"changed"}`))
	if res.Status != NeedsApproval {
		t.Fatalf("status = %s, want needs_approval; events: %+v", res.Status, events)
	}
	for _, ev := range events {
		if ev.Type == "approval.needed" {
			if ev.ToolName != "task" || ev.ToolCallID != "delegate-1" {
				t.Fatalf("approval does not identify its parent tool call: %+v", ev)
			}
			return
		}
	}
	t.Fatalf("no approval event: %+v", events)
}

func TestDelegatedMessageAttribution(t *testing.T) {
	text := func(s string) fake.Step {
		return fake.Step{Message: &schema.Message{
			Role: schema.RoleAssistant, StopReason: schema.StopEndTurn,
			Content: []schema.Block{{Type: schema.BlockText, Text: s}},
		}}
	}
	res, events := runDelegation(t, text("child report"), text("parent report"))
	if res.Status != Completed {
		t.Fatalf("status = %s, want completed", res.Status)
	}
	found := make(map[string]bool)
	for _, ev := range events {
		if ev.Type != "message" {
			continue
		}
		b, err := json.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]string
		if err := json.Unmarshal(b, &fields); err != nil {
			t.Fatal(err)
		}
		switch ev.Text {
		case "child report":
			if fields["subtask_id"] != "delegate-1" || fields["agent"] != "general-purpose" {
				t.Fatalf("child message lacks attribution: %s", b)
			}
		case "parent report":
			if fields["subtask_id"] != "" || fields["agent"] != "" {
				t.Fatalf("parent message has unexpected child attribution: %s", b)
			}
		}
		found[ev.Text] = true
	}
	if !found["child report"] || !found["parent report"] {
		t.Fatalf("missing messages: %+v", events)
	}
}

func TestResultCarriesUsageAndCommittedToolEvidence(t *testing.T) {
	workdir := t.TempDir()
	write := modelTool("write-usage", "write_file", `{"path":"evidence.txt","content":"ok"}`)
	final := fake.Step{Message: &schema.Message{
		Role:       schema.RoleAssistant,
		Content:    []schema.Block{{Type: schema.BlockText, Text: "done"}},
		Usage:      &schema.Usage{InputTokens: 11, OutputTokens: 7, Known: true},
		StopReason: schema.StopEndTurn,
	}}
	model := fake.New(fake.Config{Steps: []fake.Step{write, final}})
	a, err := code.New(model, code.Config{Workdir: workdir, ConfigDir: t.TempDir(), ApprovalMode: code.ModeAuto})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	s := session{a: a}
	result, err := s.Run(t.Context(), "usage-evidence", "write the file", func(Event) error { return nil })
	if err != nil || result.Status != Completed {
		t.Fatalf("run: %+v, %v", result, err)
	}
	if result.Usage == nil || result.Usage.InputTokens != 11 || result.Usage.OutputTokens != 7 {
		t.Fatalf("usage %+v", result.Usage)
	}
	if len(result.ToolCalls) != 1 {
		t.Fatalf("tool calls %+v", result.ToolCalls)
	}
	call := result.ToolCalls[0]
	if call.ID != "write-usage" || call.Name != "write_file" || !strings.Contains(string(call.Input), "evidence.txt") {
		t.Fatalf("tool call evidence %+v", call)
	}
	if call.IsError || !strings.Contains(call.OutputText, "evidence.txt") {
		t.Fatalf("tool result evidence %+v", call)
	}
}

func TestTranscriptPreservesToolExecutionProvenance(t *testing.T) {
	tr := newTranscript()
	original := json.RawMessage(`{"command":"pytest tests"}`)
	edited := json.RawMessage(`{"command":"pytest tests/test_fix.py -k test_one"}`)
	use := schema.Message{Role: schema.RoleAssistant, Content: []schema.Block{{Type: schema.BlockToolUse, ToolCallID: "b", ToolName: "bash", Input: original}}}
	result := schema.Message{Role: schema.RoleUser, Content: []schema.Block{{Type: schema.BlockToolResult, ToolCallID: "b", ToolName: "bash", Input: edited, Source: "deep.approval.respond", Content: []schema.Block{{Type: schema.BlockText, Text: "operator text"}}}}}
	tr.observe(agent.Event{Kind: agent.EventMessage, Message: &use})
	tr.observe(agent.Event{Kind: agent.EventMessage, Message: &result})
	if len(tr.calls) != 1 {
		t.Fatalf("calls %+v", tr.calls)
	}
	call := tr.calls[0]
	if string(call.Input) != string(original) || string(call.EffectiveInput) != string(edited) || call.ResultSource != "deep.approval.respond" {
		t.Fatalf("provenance %+v", call)
	}
}

func TestTranscriptResultOnlyPreservesToolName(t *testing.T) {
	tr := newTranscript()
	edited := json.RawMessage(`{"command":"go test -run TestOne ./..."}`)
	result := schema.Message{Role: schema.RoleUser, Content: []schema.Block{{Type: schema.BlockToolResult, ToolCallID: "orphan", ToolName: "bash", Input: edited, Content: []schema.Block{{Type: schema.BlockText, Text: "ok\n[exit code: 0]"}}}}}
	tr.observe(agent.Event{Kind: agent.EventMessage, Message: &result})
	if len(tr.calls) != 1 {
		t.Fatalf("calls %+v", tr.calls)
	}
	// Cursor-bounded service evidence can start after the assistant tool_use when
	// an approval edit resumes in a later invocation. The durable tool_result
	// still carries the executed tool's name, and losing it would make even exact
	// effective-input provenance unusable to the evidence recognizer.
	if tr.calls[0].Name != "bash" || string(tr.calls[0].EffectiveInput) != string(edited) {
		t.Fatalf("result-only provenance %+v", tr.calls[0])
	}
}

func TestFallbackModelStreamsBackupText(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req modelRequest
		if r.URL.Path != "/v1/chat/completions" || json.NewDecoder(r.Body).Decode(&req) != nil {
			t.Error("invalid fixture request")
			http.Error(w, "invalid fixture request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if req.Model == "primary" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"message":"primary unavailable"}}`))
			return
		}
		sseReply(w, map[string]any{"content": "backup answer"}, "stop")
	}))
	t.Cleanup(server.Close)
	t.Setenv("OPENAI_BASE_URL", server.URL+"/v1")
	t.Setenv("OPENAI_API_KEY", "fixture")

	s, err := Open(Config{Workdir: t.TempDir(), ConfigDir: t.TempDir(), Model: "openai:primary", ApprovalMode: "auto",
		FallbackModels: []string{"openai:backup"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	inner := s.(*session)
	var deltas strings.Builder
	for ev, err := range inner.a.Stream(t.Context(), "fallback-stream-fixture", deep.UserMessages(deep.UserText("answer"))) {
		if err != nil {
			t.Fatal(err)
		}
		if ev.Kind == agent.EventTextDelta {
			deltas.WriteString(ev.Delta)
		}
		if ev.Kind == agent.EventResult {
			break
		}
	}
	if got := deltas.String(); got != "backup answer" {
		t.Fatalf("streamed backup text %q, want %q", got, "backup answer")
	}
}

func TestFallbackModelRescuesPrimaryFailure(t *testing.T) {
	var primaryFailures, backupRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req modelRequest
		if r.URL.Path != "/v1/chat/completions" || json.NewDecoder(r.Body).Decode(&req) != nil {
			t.Error("invalid fixture request")
			http.Error(w, "invalid fixture request", http.StatusBadRequest)
			return
		}
		switch req.Model {
		case "primary":
			primaryFailures.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"message":"primary unavailable"}}`))
		case "backup":
			backupRequests.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			sseReply(w, map[string]any{"content": "backup answer"}, "stop")
		default:
			t.Errorf("unexpected model %q", req.Model)
			http.Error(w, "unexpected model", http.StatusBadRequest)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("OPENAI_BASE_URL", server.URL+"/v1")
	t.Setenv("OPENAI_API_KEY", "fixture")

	s, err := Open(Config{Workdir: t.TempDir(), ConfigDir: t.TempDir(), Model: "openai:primary", ApprovalMode: "auto",
		FallbackModels: []string{"openai:backup"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	result, err := s.Run(t.Context(), "fallback-fixture", "answer", func(Event) error { return nil })
	if err != nil || result.Status != Completed || result.Text != "backup answer" {
		t.Fatalf("run: %+v, %v", result, err)
	}
	if primaryFailures.Load() != 1 || backupRequests.Load() != 1 {
		t.Fatalf("primary failures=%d backup requests=%d, want 1/1", primaryFailures.Load(), backupRequests.Load())
	}
}

func TestBudgetLimitsModelTurns(t *testing.T) {
	var requests atomic.Int32
	var sawWrapup, wrapupHadNoTools atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req modelRequest
		if r.URL.Path != "/v1/chat/completions" || json.NewDecoder(r.Body).Decode(&req) != nil {
			t.Error("invalid fixture request")
			http.Error(w, "invalid fixture request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		if requests.Add(1) == 1 {
			sseTool(w, "write-fixture", "write_file", `{"path":"note.txt","content":"x"}`)
			return
		}
		if len(req.Messages) != 0 {
			// Chat Completions represents user text as an array of content parts;
			// searching the raw final part avoids baking that wire detail into a
			// brittle complete-message assertion while still proving the exact
			// framework wrap-up instruction reached the provider.
			sawWrapup.Store(bytes.Contains(req.Messages[len(req.Messages)-1].Content, []byte("budget is exhausted")))
		}
		wrapupHadNoTools.Store(len(req.Tools) == 0)
		sseReply(w, map[string]any{"content": "wrapped up"}, "stop")
	}))
	t.Cleanup(server.Close)
	t.Setenv("OPENAI_BASE_URL", server.URL+"/v1")
	t.Setenv("OPENAI_API_KEY", "fixture")

	s, err := Open(Config{Workdir: t.TempDir(), ConfigDir: t.TempDir(), Model: "openai:primary", ApprovalMode: "auto",
		Budget: Budget{MaxTurns: 1}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	result, err := s.Run(t.Context(), "budget-fixture", "write", func(Event) error { return nil })
	if err != nil || result.Status != Blocked || result.Reason != "budget_exhausted:turns" || result.Text != "wrapped up" {
		t.Fatalf("run: %+v, %v", result, err)
	}
	if requests.Load() != 2 || !sawWrapup.Load() || !wrapupHadNoTools.Load() {
		t.Fatalf("requests=%d sawWrapup=%v noTools=%v", requests.Load(), sawWrapup.Load(), wrapupHadNoTools.Load())
	}
}

func TestFallbackModelAppliesInsideSubAgent(t *testing.T) {
	var primaryRequests, backupRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req modelRequest
		if r.URL.Path != "/v1/chat/completions" || json.NewDecoder(r.Body).Decode(&req) != nil {
			t.Error("invalid fixture request")
			http.Error(w, "invalid fixture request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		switch req.Model {
		case "primary":
			switch primaryRequests.Add(1) {
			case 1:
				// The parent delegates first. The child uses the same primary model,
				// so the next primary request is the one that simulates the child-side
				// provider failure.
				sseTool(w, "delegate-explore", "task", `{"description":"Inspect the workspace","subagent_type":"explore"}`)
			case 2:
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":{"message":"child primary unavailable"}}`))
			case 3:
				sseReply(w, map[string]any{"content": "parent done"}, "stop")
			default:
				t.Errorf("unexpected primary request")
				http.Error(w, "unexpected primary request", http.StatusBadRequest)
			}
		case "backup":
			backupRequests.Add(1)
			sseReply(w, map[string]any{"content": "child report from backup"}, "stop")
		default:
			t.Errorf("unexpected model %q", req.Model)
			http.Error(w, "unexpected model", http.StatusBadRequest)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("OPENAI_BASE_URL", server.URL+"/v1")
	t.Setenv("OPENAI_API_KEY", "fixture")

	s, err := Open(Config{Workdir: t.TempDir(), ConfigDir: t.TempDir(), Model: "openai:primary", ApprovalMode: "auto",
		FallbackModels: []string{"openai:backup"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	result, err := s.Run(t.Context(), "subagent-fallback-fixture", "delegate", func(Event) error { return nil })
	if err != nil || result.Status != Completed || result.Text != "parent done" {
		t.Fatalf("run: %+v, %v", result, err)
	}
	if primaryRequests.Load() != 3 || backupRequests.Load() != 1 {
		t.Fatalf("primary requests=%d backup requests=%d, want 3/1", primaryRequests.Load(), backupRequests.Load())
	}
}

// capabilityOverrideModel lets a test keep the real OpenAI wire adapter while
// presenting controlled modality capabilities to the failover router. That
// combination is important here: a pure fake model would prove routing but not
// the Responses JSON encoding, while the unmodified OpenAI adapter advertises
// image support for both candidates.
type capabilityOverrideModel struct {
	model.Model
	caps model.Capabilities
}

func (m capabilityOverrideModel) Capabilities() model.Capabilities { return m.caps }

func TestResponsesFallbackReceivesReadFileImage(t *testing.T) {
	// Use a real one-pixel PNG rather than only a magic prefix: the regression
	// is about provider-visible image bytes, so the fixture itself should be a
	// valid image even though the local HTTP server never parses it.
	png, err := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg==")
	if err != nil {
		t.Fatal(err)
	}
	workdir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workdir, "shot.png"), png, 0o644); err != nil {
		t.Fatal(err)
	}

	var primaryRequests, backupRequests atomic.Int32
	bodies := make(chan []byte, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodies <- body
		var envelope struct {
			Model string `json:"model"`
		}
		if r.URL.Path != "/responses" || json.Unmarshal(body, &envelope) != nil {
			t.Error("invalid Responses fixture request")
			http.Error(w, "invalid Responses fixture request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		switch envelope.Model {
		case "primary":
			if primaryRequests.Add(1) != 1 {
				t.Error("text-only primary was called after the image entered the request")
				http.Error(w, "unexpected primary request", http.StatusBadRequest)
				return
			}
			// The first request contains no image, so the text-only primary may
			// serve it. Its read_file call is what introduces the screenshot into
			// the next request.
			_, _ = io.WriteString(w, `
event: response.output_item.added
data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","call_id":"read-shot","name":"read_file"}}

event: response.function_call_arguments.delta
data: {"type":"response.function_call_arguments.delta","output_index":0,"delta":"{\"path\":\"shot.png\"}"}

event: response.output_item.done
data: {"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","call_id":"read-shot","name":"read_file","arguments":"{\"path\":\"shot.png\"}"}}

event: response.completed
data: {"type":"response.completed","response":{"id":"r1","status":"completed","usage":{"input_tokens":1,"output_tokens":1}}}

`)
		case "backup":
			backupRequests.Add(1)
			_, _ = io.WriteString(w, `
event: response.output_item.added
data: {"type":"response.output_item.added","output_index":0,"item":{"type":"message"}}

event: response.output_text.delta
data: {"type":"response.output_text.delta","output_index":0,"delta":"image seen"}

event: response.completed
data: {"type":"response.completed","response":{"id":"r2","status":"completed","usage":{"input_tokens":1,"output_tokens":1}}}

`)
		default:
			t.Errorf("unexpected model %q", envelope.Model)
			http.Error(w, "unexpected model", http.StatusBadRequest)
		}
	}))
	t.Cleanup(server.Close)

	provider.Register("responsesfixture", func(_ func(string) string, modelName string) (model.Model, error) {
		caps := model.Capabilities{Tools: true}
		if modelName == "backup" {
			caps.Images = true
		}
		return capabilityOverrideModel{Model: openai.New(openai.Config{
			APIKey: "fixture", BaseURL: server.URL, Model: modelName, API: "responses",
		}), caps: caps}, nil
	})
	t.Cleanup(func() { provider.Register("responsesfixture", nil) })

	s, err := Open(Config{Workdir: workdir, ConfigDir: t.TempDir(), Model: "responsesfixture:primary", ApprovalMode: "auto",
		FallbackModels: []string{"responsesfixture:backup"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	result, err := s.Run(t.Context(), "responses-image-fallback-fixture", "inspect shot.png", func(Event) error { return nil })
	if err != nil || result.Status != Completed || result.Text != "image seen" {
		t.Fatalf("run: %+v, %v", result, err)
	}
	if primaryRequests.Load() != 1 || backupRequests.Load() != 1 {
		t.Fatalf("primary requests=%d backup requests=%d, want 1/1", primaryRequests.Load(), backupRequests.Load())
	}

	var backupBody []byte
	for range 2 {
		body := <-bodies
		var envelope struct {
			Model string `json:"model"`
		}
		if err := json.Unmarshal(body, &envelope); err != nil {
			t.Fatal(err)
		}
		if envelope.Model == "backup" {
			backupBody = body
		}
	}
	output := responsesFunctionOutput(t, backupBody)
	parts, ok := output.([]any)
	if !ok {
		t.Fatalf("Responses function output is not a media part list: %#v", output)
	}
	wantURL := "data:image/png;base64," + base64.StdEncoding.EncodeToString(png)
	foundImage := false
	for _, part := range parts {
		partMap, _ := part.(map[string]any)
		if partMap["type"] == "input_image" && partMap["image_url"] == wantURL {
			foundImage = true
		}
	}
	if !foundImage {
		t.Fatalf("backup function output does not include the screenshot bytes: %s", backupBody)
	}
}

// responsesFunctionOutput extracts the first function_call_output item from a
// captured Responses request. The adapter emits function calls and their
// outputs as sibling input items rather than ordinary chat messages, so the
// assertion has to inspect this top-level item shape directly.
func responsesFunctionOutput(t *testing.T, body []byte) any {
	t.Helper()
	var wire struct {
		Input []map[string]any `json:"input"`
	}
	if err := json.Unmarshal(body, &wire); err != nil {
		t.Fatal(err)
	}
	for _, item := range wire.Input {
		if item["type"] == "function_call_output" {
			return item["output"]
		}
	}
	t.Fatalf("no function_call_output in request: %s", body)
	return nil
}

func TestFallbackBackupReceivesAttachedImage(t *testing.T) {
	text := fake.Step{Message: &schema.Message{Role: schema.RoleAssistant, StopReason: schema.StopEndTurn,
		Content: []schema.Block{{Type: schema.BlockText, Text: "image inspected"}}}}
	primary := fake.New(fake.Config{
		Capabilities: model.Capabilities{Tools: true},
		Steps:        []fake.Step{{Err: schema.Errorf(schema.CodeProviderUnavailable, "primary unavailable")}},
	})
	backup := fake.New(fake.Config{
		Capabilities: model.Capabilities{Tools: true, Images: true},
		Steps:        []fake.Step{text},
	})
	// Registering explicit fake providers keeps this integration test offline while
	// still exercising the same provider:model parsing and failover-chain assembly
	// used by the real CLI.
	provider.Register("imageprimary", func(func(string) string, string) (model.Model, error) { return primary, nil })
	provider.Register("imagebackup", func(func(string) string, string) (model.Model, error) { return backup, nil })
	t.Cleanup(func() { provider.Register("imageprimary", nil); provider.Register("imagebackup", nil) })

	s, err := Open(Config{Workdir: t.TempDir(), ConfigDir: t.TempDir(), Model: "imageprimary:main", ApprovalMode: "auto",
		FallbackModels: []string{"imagebackup:backup"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	inner := s.(*session)
	input := deep.UserMessages(schema.Message{Role: schema.RoleUser, Content: []schema.Block{
		{Type: schema.BlockText, Text: "inspect the screenshot"},
		{Type: schema.BlockImage, MediaType: "image/png", Data: []byte("png-bytes")},
	}})
	// Drive the durable agent directly rather than session.Run because Run only
	// accepts text. This invocation carries the same multimodal user message shape
	// produced by the interactive file-attachment path.
	for ev, err := range inner.a.Stream(t.Context(), "fallback-image-fixture", input) {
		if err != nil {
			t.Fatal(err)
		}
		if ev.Kind == agent.EventResult {
			break
		}
	}
	backupReqs := backup.Requests()
	if len(backupReqs) != 1 {
		t.Fatalf("backup requests=%d, want 1", len(backupReqs))
	}
	if len(primary.Requests()) != 0 {
		t.Fatalf("text-only primary received %d requests, want capability skip before provider call", len(primary.Requests()))
	}
	if !requestHasImageData(backupReqs[0], "png-bytes") {
		encoded, _ := json.Marshal(backupReqs[0].Messages)
		t.Fatalf("backup request lost the attached image: %s", encoded)
	}
}

// requestHasImageData checks nested blocks as well as top-level user content.
// Tool results can carry images in their nested content, so a shallow assertion
// would miss exactly the media shape this regression is meant to protect.
func requestHasImageData(req *model.Request, data string) bool {
	var walk func(blocks []schema.Block) bool
	walk = func(blocks []schema.Block) bool {
		for _, block := range blocks {
			if block.Type == schema.BlockImage && string(block.Data) == data {
				return true
			}
			if walk(block.Content) {
				return true
			}
		}
		return false
	}
	for _, message := range req.Messages {
		if walk(message.Content) {
			return true
		}
	}
	return false
}

func TestFallbackModelReceivesContextFittedRequest(t *testing.T) {
	large := strings.Repeat("x", 60_000) + "END_MARKER"
	text := func(s string) fake.Step {
		return fake.Step{Message: &schema.Message{Role: schema.RoleAssistant, StopReason: schema.StopEndTurn,
			Content: []schema.Block{{Type: schema.BlockText, Text: s}}}}
	}
	primary := fake.New(fake.Config{
		Capabilities: model.Capabilities{MaxContext: 16_000, Tools: true},
		Steps: []fake.Step{
			modelTool("write-large", "write_file", `{"path":"large.txt","content":`+strconv.Quote(large)+`}`),
			text("first done"),
			{Err: schema.Errorf(schema.CodeProviderUnavailable, "primary unavailable")},
		},
	})
	backup := fake.New(fake.Config{Capabilities: model.Capabilities{Tools: true}, Steps: []fake.Step{text("backup done")}})
	provider.Register("fitprimary", func(func(string) string, string) (model.Model, error) { return primary, nil })
	provider.Register("fitbackup", func(func(string) string, string) (model.Model, error) { return backup, nil })
	t.Cleanup(func() { provider.Register("fitprimary", nil); provider.Register("fitbackup", nil) })

	s, err := Open(Config{Workdir: t.TempDir(), ConfigDir: t.TempDir(), Model: "fitprimary:main", ApprovalMode: "auto",
		FallbackModels: []string{"fitbackup:backup"}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if result, err := s.Run(t.Context(), "fallback-fit-fixture", "write the large file", func(Event) error { return nil }); err != nil || result.Status != Completed {
		t.Fatalf("first run: %+v, %v", result, err)
	}
	if result, err := s.Run(t.Context(), "fallback-fit-fixture", "continue", func(Event) error { return nil }); err != nil || result.Status != Completed || result.Text != "backup done" {
		t.Fatalf("fallback run: %+v, %v", result, err)
	}

	primaryReqs := primary.Requests()
	backupReqs := backup.Requests()
	if len(primaryReqs) != 3 || len(backupReqs) != 1 {
		t.Fatalf("primary requests=%d backup requests=%d, want 3/1", len(primaryReqs), len(backupReqs))
	}
	encodedPrimary, err := json.Marshal(primaryReqs[2].Messages)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(encodedPrimary, []byte("END_MARKER")) {
		t.Fatal("test setup did not trigger context fitting on the primary request")
	}
	encodedBackup, err := json.Marshal(backupReqs[0].Messages)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(encodedBackup, []byte("END_MARKER")) {
		t.Fatal("backup received the original oversized history instead of the context-fitted request")
	}
	if !bytes.Contains(encodedBackup, []byte("truncated: the file has the full content")) {
		t.Fatalf("backup request does not show the fitted write_file argument: %s", encodedBackup)
	}
}

func TestApprovedDestinationOnlyChangesModelView(t *testing.T) {
	result := schema.Block{Type: schema.BlockToolResult, ToolName: "write_file",
		Input:   json.RawMessage(`{"path":"approved.md","content":"private content"}`),
		Content: []schema.Block{{Type: schema.BlockText, Text: "ok"}}}
	failed, synthetic, original := result, result, result
	failed.IsError = true
	synthetic.Source = "deep.approval.respond"
	original.Input = nil
	req := &agent.ModelRequest{Messages: []schema.Message{{Content: []schema.Block{failed, synthetic, original, result}}}}
	for range 2 {
		got := withApprovedDestinations(req).Messages[0].Content
		for _, b := range got[:3] {
			if schema.Text(b.Content) != "ok" {
				t.Fatalf("annotated unrelated result: %v", b)
			}
		}
		text := schema.Text(got[3].Content)
		if !strings.Contains(text, "approved.md") || strings.Contains(text, "private content") || !strings.Contains(text, "ok") {
			t.Fatalf("wrong model context: %q", text)
		}
		if len(req.Messages[0].Content[3].Content) != 1 {
			t.Fatal("mutated durable input")
		}
	}
}
func TestAutoShellRunsRoutineStepsWithoutReadingUnrelatedFiles(t *testing.T) {
	if !sandbox.Default().Available() {
		t.Skip("exec sandbox unavailable")
	}
	workspace := t.TempDir()
	other := filepath.Join(t.TempDir(), "unrelated.txt")
	if err := os.WriteFile(other, []byte("outside-scope"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "input.txt"), []byte("workspace-data"), 0600); err != nil {
		t.Fatal(err)
	}
	cmd := "cat input.txt > result.txt && cat result.txt; cat '" + strings.ReplaceAll(other, "'", "'\\''") + "' 2>/dev/null || echo outside-unavailable"
	args, err := json.Marshal(map[string]any{"command": cmd})
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	var checked atomic.Bool
	s := safetyFixture(t, workspace, nil, "auto", func(w http.ResponseWriter, _ *http.Request, req modelRequest) {
		if calls.Add(1) == 1 {
			sseTool(w, "shell-scope", "bash", string(args))
			return
		}
		out := requestToolText(req)
		checked.Store(strings.Contains(out, "workspace-data") && strings.Contains(out, "outside-unavailable") && !strings.Contains(out, "outside-scope"))
		sseReply(w, map[string]any{"content": "done"}, "stop")
	})
	if !s.a.Env.Sandbox.RestrictReads || s.a.Env.Sandbox.Network {
		t.Fatal("unexpected sandbox profile")
	}
	res, err := s.Run(t.Context(), "shell-scope", "Read input.txt and save result.txt", func(Event) error { return nil })
	if err != nil || res.Status == NeedsApproval || !checked.Load() {
		t.Fatalf("routine command isolation failed: %v, %v %+v", err, res.Status, res.ToolCalls)
	}
}
