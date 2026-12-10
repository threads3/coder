package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/workspace"
)

func evidenceTestTask(t *testing.T) (string, workspace.Workspace, string) {
	t.Helper()
	state := t.TempDir()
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
