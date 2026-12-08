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
