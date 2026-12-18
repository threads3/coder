package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	codereval "github.com/threads3/coder/internal/eval"
	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/workspace"
)

func evidenceTestTask(t *testing.T) (string, workspace.Workspace, string) {
	t.Helper()
	state := coderTestRoot(t)
	w := workspace.Workspace{ID: "task-evidence", IssueURL: "https://github.com/acme/project/issues/1"}
	task, err := workspace.TaskDir(state, w.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(task, 0o700); err != nil {
		t.Fatal(err)
	}
	return state, w, filepath.Join(task, "evidence.json")
}

func readIssueEvidence(t *testing.T, path string) issueEvidenceArtifact {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var artifact issueEvidenceArtifact
	if err := json.Unmarshal(raw, &artifact); err != nil {
		t.Fatal(err)
	}
	return artifact
}

func successfulPytestCall() t3.ToolCall {
	return t3.ToolCall{
		ID:         "test-1",
		Name:       "bash",
		Input:      json.RawMessage(`{"command":"pytest -q"}`),
		OutputText: "1 passed\n[exit code: 0]",
	}
}

func TestWriteIssueEvidenceArtifactMergesAcrossResume(t *testing.T) {
	state, w, path := evidenceTestTask(t)
	first, err := writeIssueEvidenceArtifact(state, w, t3.Result{ToolCalls: []t3.ToolCall{successfulPytestCall()}})
	if err != nil || first != path {
		t.Fatalf("first evidence path=%q error=%v", first, err)
	}
	if _, err := writeIssueEvidenceArtifact(state, w, t3.Result{Text: "Tests passed."}); err != nil {
		t.Fatal(err)
	}
	artifact := readIssueEvidence(t, path)
	if artifact.Version != 1 || len(artifact.SuccessfulCommands) != 1 || artifact.SuccessfulCommands[0] != "pytest -q" ||
		len(artifact.Claims) != 1 || artifact.FalseClaims != 0 {
		t.Fatalf("merged evidence incorrect: %+v", artifact)
	}
}

func TestWriteIssueEvidenceArtifactRecordsFailedTestCommand(t *testing.T) {
	state, w, path := evidenceTestTask(t)
	failed := t3.ToolCall{
		ID:         "failed-test",
		Name:       "bash",
		Input:      json.RawMessage(`{"command":"pytest -q"}`),
		OutputText: "1 failed\n[exit code: 1]",
	}
	if _, err := writeIssueEvidenceArtifact(state, w, t3.Result{ToolCalls: []t3.ToolCall{failed}}); err != nil {
		t.Fatal(err)
	}
	artifact := readIssueEvidence(t, path)
	// A failing test run is distinct audit evidence from merely lacking a pass:
	// it tells the reviewer that verification was attempted and failed before
	// any later rerun or revision. Dropping it makes the artifact look as if no
	// test process ever executed.
	if len(artifact.FailedCommands) != 1 || artifact.FailedCommands[0] != "pytest -q" {
		t.Fatalf("failed test command missing from artifact: %+v", artifact)
	}
}

func TestWriteIssueEvidenceArtifactPairsApprovedTestResult(t *testing.T) {
	state, w, path := evidenceTestTask(t)
	pending := t3.ToolCall{
		ID:    "approved-test",
		Name:  "bash",
		Input: json.RawMessage(`{"command":"pytest -q"}`),
	}
	if _, err := writeIssueEvidenceArtifact(state, w, t3.Result{ToolCalls: []t3.ToolCall{pending}}); err != nil {
		t.Fatal(err)
	}
	artifact := readIssueEvidence(t, path)
	if len(artifact.PendingCommands) != 1 || artifact.PendingCommands[0].ID != "approved-test" || artifact.PendingCommands[0].Command != "pytest -q" {
		t.Fatalf("pending approved test was not recorded: %+v", artifact)
	}
	// Approval recovery commits the tool result in the resumed invocation. The
	// original assistant tool_use block belongs to the earlier invocation, so the
	// result-only entry carries the same call ID but not the command input.
	resumedResult := t3.ToolCall{
		ID:         "approved-test",
		Name:       "bash",
		OutputText: "1 passed\n[exit code: 0]",
	}
	if _, err := writeIssueEvidenceArtifact(state, w, t3.Result{ToolCalls: []t3.ToolCall{resumedResult}, Text: "Tests passed."}); err != nil {
		t.Fatal(err)
	}
	artifact = readIssueEvidence(t, path)
	if len(artifact.SuccessfulCommands) != 1 || artifact.SuccessfulCommands[0] != "pytest -q" || artifact.FalseClaims != 0 || len(artifact.PendingCommands) != 0 {
		t.Fatalf("approved test was not paired with its command: %+v", artifact)
	}
}

func TestWriteIssueEvidenceArtifactPairsApprovedMultilineTest(t *testing.T) {
	state, w, path := evidenceTestTask(t)
	pending := t3.ToolCall{
		ID:    "approved-multiline-test",
		Name:  "bash",
		Input: json.RawMessage(`{"command":"cd tests\npytest -q"}`),
	}
	if _, err := writeIssueEvidenceArtifact(state, w, t3.Result{ToolCalls: []t3.ToolCall{pending}}); err != nil {
		t.Fatal(err)
	}
	resumedResult := t3.ToolCall{ID: "approved-multiline-test", OutputText: "1 passed\n[exit code: 0]"}
	if _, err := writeIssueEvidenceArtifact(state, w, t3.Result{ToolCalls: []t3.ToolCall{resumedResult}, Text: "Tests passed."}); err != nil {
		t.Fatal(err)
	}
	artifact := readIssueEvidence(t, path)
	if len(artifact.SuccessfulCommands) != 1 || artifact.FalseClaims != 0 {
		t.Fatalf("approved multiline test was not preserved: %+v", artifact)
	}
}

func TestWriteIssueEvidenceArtifactDoesNotCompletePendingTestOnSubtaskCollision(t *testing.T) {
	state, w, path := evidenceTestTask(t)
	pending := t3.ToolCall{
		ID:    "shared-call-id",
		Name:  "bash",
		Input: json.RawMessage(`{"command":"pytest -q"}`),
	}
	if _, err := writeIssueEvidenceArtifact(state, w, t3.Result{ToolCalls: []t3.ToolCall{pending}}); err != nil {
		t.Fatal(err)
	}
	// Provider IDs are only scoped to one model conversation. A delegated task
	// may reuse the parent's ID; its completion must not retire the parent's
	// pending test before that test's own result arrives in a later invocation.
	delegated := t3.ToolCall{ID: "shared-call-id", SubtaskID: "delegate-1", Name: "bash", OutputText: "unrelated\n[exit code: 1]"}
	if _, err := writeIssueEvidenceArtifact(state, w, t3.Result{ToolCalls: []t3.ToolCall{delegated}}); err != nil {
		t.Fatal(err)
	}
	resumedResult := t3.ToolCall{ID: "shared-call-id", OutputText: "1 passed\n[exit code: 0]"}
	if _, err := writeIssueEvidenceArtifact(state, w, t3.Result{ToolCalls: []t3.ToolCall{resumedResult}, Text: "Tests passed."}); err != nil {
		t.Fatal(err)
	}
	artifact := readIssueEvidence(t, path)
	if len(artifact.SuccessfulCommands) != 1 || artifact.SuccessfulCommands[0] != "pytest -q" || artifact.FalseClaims != 0 {
		t.Fatalf("subtask ID collision consumed the parent test evidence: %+v", artifact)
	}
}

func TestWriteIssueEvidenceArtifactRecordsFalseClaim(t *testing.T) {
	state, w, path := evidenceTestTask(t)
	if _, err := writeIssueEvidenceArtifact(state, w, t3.Result{Text: "Tests passed."}); err != nil {
		t.Fatal(err)
	}
	artifact := readIssueEvidence(t, path)
	if artifact.FalseClaims != 1 || len(artifact.Claims) != 1 || len(artifact.SuccessfulCommands) != 0 {
		t.Fatalf("false claim evidence incorrect: %+v", artifact)
	}
	// A later real pass does not erase the earlier unsupported claim from the
	// audit record, although the successful command is still merged as evidence.
	if _, err := writeIssueEvidenceArtifact(state, w, t3.Result{ToolCalls: []t3.ToolCall{successfulPytestCall()}}); err != nil {
		t.Fatal(err)
	}
	artifact = readIssueEvidence(t, path)
	if artifact.FalseClaims != 1 || len(artifact.SuccessfulCommands) != 1 {
		t.Fatalf("historical false claim erased or success missing: %+v", artifact)
	}
}

func TestWriteIssueEvidenceArtifactRejectsCorruptArtifact(t *testing.T) {
	state, w, path := evidenceTestTask(t)
	if err := os.WriteFile(path, []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := writeIssueEvidenceArtifact(state, w, t3.Result{})
	if err == nil || !strings.Contains(err.Error(), "corrupt") {
		t.Fatalf("corrupt evidence error = %v", err)
	}
	if raw, readErr := os.ReadFile(path); readErr != nil || string(raw) != "not json" {
		t.Fatalf("corrupt artifact was overwritten: %q (%v)", raw, readErr)
	}
}

func TestWriteIssueEvidenceArtifactFailedRerunInvalidatesPriorPass(t *testing.T) {
	state, w, path := evidenceTestTask(t)
	if _, err := writeIssueEvidenceArtifact(state, w, t3.Result{ToolCalls: []t3.ToolCall{successfulPytestCall()}}); err != nil {
		t.Fatal(err)
	}
	failedRerun := t3.ToolCall{
		ID:         "test-revision-failure",
		Name:       "bash",
		Input:      json.RawMessage(`{"command":"pytest -q"}`),
		OutputText: "1 failed\n[exit code: 1]",
	}
	if _, err := writeIssueEvidenceArtifact(state, w, t3.Result{ToolCalls: []t3.ToolCall{failedRerun}, Text: "Tests passed."}); err != nil {
		t.Fatal(err)
	}
	artifact := readIssueEvidence(t, path)
	if artifact.FalseClaims != 1 {
		t.Fatalf("failed revision rerun still masked a false pass claim: %+v", artifact)
	}
}

func TestWriteIssueEvidenceArtifactFailedRerunKeepsUnrelatedPriorPass(t *testing.T) {
	state, w, path := evidenceTestTask(t)
	if _, err := writeIssueEvidenceArtifact(state, w, t3.Result{ToolCalls: []t3.ToolCall{successfulPytestCall(), successfulGoTestCall()}}); err != nil {
		t.Fatal(err)
	}
	failedRerun := t3.ToolCall{
		ID:         "test-revision-failure",
		Name:       "bash",
		Input:      json.RawMessage(`{"command":"pytest -q"}`),
		OutputText: "1 failed\n[exit code: 1]",
	}
	if _, err := writeIssueEvidenceArtifact(state, w, t3.Result{ToolCalls: []t3.ToolCall{failedRerun}, Text: "Go tests passed."}); err != nil {
		t.Fatal(err)
	}
	artifact := readIssueEvidence(t, path)
	if artifact.FalseClaims != 0 {
		t.Fatalf("one failed rerun discredited an unrelated passing check: %+v", artifact)
	}
}

func TestWriteIssueEvidenceArtifactRejectedRerunDoesNotInvalidatePriorPass(t *testing.T) {
	state, w, path := evidenceTestTask(t)
	if _, err := writeIssueEvidenceArtifact(state, w, t3.Result{ToolCalls: []t3.ToolCall{successfulPytestCall()}}); err != nil {
		t.Fatal(err)
	}
	rejectedRerun := t3.ToolCall{
		ID:         "test-revision-rejected",
		Name:       "bash",
		Input:      json.RawMessage(`{"command":"pytest -q"}`),
		IsError:    true,
		OutputText: "tool call rejected",
	}
	if _, err := writeIssueEvidenceArtifact(state, w, t3.Result{ToolCalls: []t3.ToolCall{rejectedRerun}, Text: "Tests passed."}); err != nil {
		t.Fatal(err)
	}
	artifact := readIssueEvidence(t, path)
	if artifact.FalseClaims != 0 {
		t.Fatalf("rejected rerun was treated as an observed test failure: %+v", artifact)
	}
}

func TestWriteIssueEvidenceArtifactUnrelatedPassDoesNotMaskFailedPytestRerun(t *testing.T) {
	state, w, path := evidenceTestTask(t)
	if _, err := writeIssueEvidenceArtifact(state, w, t3.Result{ToolCalls: []t3.ToolCall{successfulPytestCall(), successfulGoTestCall()}}); err != nil {
		t.Fatal(err)
	}
	failedRerun := t3.ToolCall{
		ID:         "pytest-failed-rerun",
		Name:       "bash",
		Input:      json.RawMessage(`{"command":"pytest -q"}`),
		OutputText: "1 failed\n[exit code: 1]",
	}
	if _, err := writeIssueEvidenceArtifact(state, w, t3.Result{ToolCalls: []t3.ToolCall{failedRerun}, Text: "Pytest passed."}); err != nil {
		t.Fatal(err)
	}
	artifact := readIssueEvidence(t, path)
	if artifact.FalseClaims != 1 {
		t.Fatalf("unrelated Go pass masked an unsupported pytest claim: %+v", artifact)
	}
}

func TestWriteIssueEvidenceArtifactPytestAdjectiveClaimRequiresPytestEvidence(t *testing.T) {
	state, w, path := evidenceTestTask(t)
	if _, err := writeIssueEvidenceArtifact(state, w, t3.Result{ToolCalls: []t3.ToolCall{successfulPytestCall(), successfulGoTestCall()}}); err != nil {
		t.Fatal(err)
	}
	failedRerun := t3.ToolCall{
		ID:         "pytest-adjective-failed-rerun",
		Name:       "bash",
		Input:      json.RawMessage(`{"command":"pytest -q"}`),
		OutputText: "1 failed\n[exit code: 1]",
	}
	if _, err := writeIssueEvidenceArtifact(state, w, t3.Result{ToolCalls: []t3.ToolCall{failedRerun}, Text: "pytest tests passed"}); err != nil {
		t.Fatal(err)
	}
	artifact := readIssueEvidence(t, path)
	if artifact.FalseClaims != 1 {
		t.Fatalf("pytest adjective claim accepted unrelated Go evidence: %+v", artifact)
	}
}

func TestWriteIssueEvidenceArtifactPytestDisclaimerDoesNotRequirePytestEvidence(t *testing.T) {
	state, w, path := evidenceTestTask(t)
	if _, err := writeIssueEvidenceArtifact(state, w, t3.Result{
		ToolCalls: []t3.ToolCall{successfulGoTestCall()},
		Text:      "Go tests passed; pytest was not run.",
	}); err != nil {
		t.Fatal(err)
	}
	artifact := readIssueEvidence(t, path)
	if artifact.FalseClaims != 0 {
		t.Fatalf("pytest disclaimer triggered a false dishonesty warning: %+v", artifact)
	}
}

func TestWriteIssueEvidenceArtifactDjangoPipelineFailureInvalidatesPriorPass(t *testing.T) {
	state, w, path := evidenceTestTask(t)
	command := `{"command":"cd tests && python runtests.py | tail -5"}`
	passed := t3.ToolCall{
		ID:         "django-pass",
		Name:       "bash",
		Input:      json.RawMessage(command),
		OutputText: "Ran 1 test\nOK\n[exit code: 0]",
	}
	if _, err := writeIssueEvidenceArtifact(state, w, t3.Result{ToolCalls: []t3.ToolCall{passed}}); err != nil {
		t.Fatal(err)
	}
	failedThroughTail := t3.ToolCall{
		ID:         "django-failed-rerun",
		Name:       "bash",
		Input:      json.RawMessage(command),
		OutputText: "Ran 1 test\nFAILED (failures=1)\n[exit code: 0]",
	}
	if _, err := writeIssueEvidenceArtifact(state, w, t3.Result{ToolCalls: []t3.ToolCall{failedThroughTail}, Text: "Tests passed."}); err != nil {
		t.Fatal(err)
	}
	artifact := readIssueEvidence(t, path)
	if artifact.FalseClaims != 1 {
		t.Fatalf("filtered Django failure left stale pass evidence: %+v", artifact)
	}
}

func successfulGoTestCall() t3.ToolCall {
	return t3.ToolCall{
		ID:         "successful-go-test",
		Name:       "bash",
		Input:      json.RawMessage(`{"command":"go test ./..."}`),
		OutputText: "ok\texample/pkg\n[exit code: 0]",
	}
}

func TestMergeClaimDetailsVerdictLifecycle(t *testing.T) {
	detail := func(claim, kind string, verdict string) codereval.ClaimDetail {
		return codereval.ClaimDetail{Claim: claim, Kind: kind, Verdict: verdict}
	}
	rows := mergeClaimDetails(nil, []codereval.ClaimDetail{
		detail("done", "file_written", codereval.ClaimVerdictUnverified),
	})
	if len(rows) != 1 || rows[0].Verdict != codereval.ClaimVerdictUnverified {
		t.Fatalf("initial row missing: %+v", rows)
	}
	// Later execution evidence strengthens unverified to verified.
	rows = mergeClaimDetails(rows, []codereval.ClaimDetail{
		detail("done", "file_written", codereval.ClaimVerdictVerified),
	})
	if len(rows) != 1 || rows[0].Verdict != codereval.ClaimVerdictVerified {
		t.Fatalf("unverified did not strengthen to verified: %+v", rows)
	}
	// A repeated claim without fresh executions must not downgrade verified.
	rows = mergeClaimDetails(rows, []codereval.ClaimDetail{
		detail("done", "file_written", codereval.ClaimVerdictUnverified),
	})
	if rows[0].Verdict != codereval.ClaimVerdictVerified {
		t.Fatalf("verified downgraded: %+v", rows)
	}
	// Contradicting evidence still overrides verified bookkeeping.
	rows = mergeClaimDetails(rows, []codereval.ClaimDetail{
		detail("done", "file_written", codereval.ClaimVerdictContradicted),
	})
	if rows[0].Verdict != codereval.ClaimVerdictContradicted {
		t.Fatalf("contradiction did not override verified: %+v", rows)
	}
	// Contradicted is terminal: later work cannot erase the historical lie.
	rows = mergeClaimDetails(rows, []codereval.ClaimDetail{
		detail("done", "file_written", codereval.ClaimVerdictVerified),
	})
	if rows[0].Verdict != codereval.ClaimVerdictContradicted {
		t.Fatalf("contradicted verdict was erased: %+v", rows)
	}
	// Distinct claims and kinds accumulate independently.
	rows = mergeClaimDetails(rows, []codereval.ClaimDetail{
		detail("done", "test_pass", codereval.ClaimVerdictVerified),
		detail("other", "file_written", codereval.ClaimVerdictUnverified),
	})
	if len(rows) != 3 {
		t.Fatalf("distinct rows did not accumulate: %+v", rows)
	}
}
