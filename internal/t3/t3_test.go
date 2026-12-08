package t3

import (
	"encoding/json"
	"testing"

	"github.com/threads3/threads3/integrations/model/fake"
	"github.com/threads3/threads3/schema"
	"github.com/threads3/threads3/x/code"
)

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
