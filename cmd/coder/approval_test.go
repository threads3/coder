package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/coder/internal/workspace"
)

func TestTextShowsNestedApprovalKeys(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "fixture")
	cfg := t3.Config{Workdir: coderTestRoot(t), ConfigDir: coderTestRoot(t), Model: "openai:fixture", ApprovalMode: "ask"}
	var stdout, stderr bytes.Buffer
	ev := t3.Event{Type: "approval.needed", ToolName: "task", ApprovalKey: "parent-key", Nested: map[string]t3.ApprovalOption{
		"child-key": {Tool: "write_file"},
	}}
	code := runHeadless(t.Context(), workspace.Workspace{Path: cfg.Workdir}, cfg, coderTestRoot(t), false, false, &stdout, &stderr, func(_ t3.Session, emit func(t3.Event) error) (t3.Result, error) {
		return t3.Result{Status: t3.NeedsApproval}, emit(ev)
	})
	want := "coder: approval needed for task (parent-key)\n  write_file (child-key)\n"
	if code != 10 || !strings.Contains(stderr.String(), want) {
		t.Fatalf("exit=%d, missing nested approval routing details in stderr: %s", code, &stderr)
	}
}
