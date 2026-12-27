package t3

import (
	"fmt"
	"reflect"
	"testing"

	"github.com/threads3/threads3/deep"
	"github.com/threads3/threads3/log"
	"github.com/threads3/threads3/schema"
	"github.com/threads3/threads3/tools/coding"
)

func TestProjectHistoryBoundaryAndScope(t *testing.T) {
	user := func(i int) log.Entry {
		return log.Message.MustNew(schema.Message{ID: fmt.Sprintf("operator-message/request-%d", i), Role: schema.RoleUser,
			Content: []schema.Block{{Type: schema.BlockText, Text: "internal wrapper"}}})
	}
	assistant := func(blocks ...schema.Block) log.Entry {
		return log.Message.MustNew(schema.Message{Role: schema.RoleAssistant, Content: blocks})
	}
	wait := func(n int) log.Entry {
		e := log.Await.MustNew(log.AwaitData{Key: "agent/input/main"})
		e.ID = fmt.Sprintf("saved-%d", n)
		return e
	}
	plan, err := deep.Todos.Entry([]coding.TodoItem{{Status: "completed", Content: "fix rounding"}, {Status: "pending", Content: "retry edge case"}})
	if err != nil {
		t.Fatal(err)
	}
	var path []log.Entry
	for i := 1; i <= 6; i++ {
		path = append(path, user(i), assistant(schema.Block{Type: schema.BlockText, Text: fmt.Sprintf("reply-%d", i)}), wait(i))
	}
	path = append(path, user(7), user(7), assistant(schema.Block{Type: schema.BlockText, Text: "tool preamble"}, schema.Block{Type: schema.BlockToolUse, ToolName: "bash"}),
		log.Await.MustNew(log.AwaitData{Key: "approval/request"}),
		log.Message.MustNew(schema.Message{Role: schema.RoleUser, Content: []schema.Block{{Type: schema.BlockToolResult, Text: "tool credentials"}}}),
		plan,
		acceptanceLog.MustNew(acceptanceEvent{Kind: "check", Rows: []checkRow{
			{criterion: criterion{Goal: "works"}, Status: "passed", Reason: "private"},
			{criterion: criterion{Goal: "verify windows"}, Status: "blocked", Reason: "private"},
		}}),
		acceptanceLog.MustNew(acceptanceEvent{Kind: "change"}),
		assistant(schema.Block{Type: schema.BlockThinking, Text: "private thinking"}, schema.Block{Type: schema.BlockText, Text: "tried once"}, schema.Block{Type: schema.BlockText, Text: "still needs review"}), wait(7))
	var h ProjectHistory
	ids, err := h.project(path, "saved-7")
	if err != nil {
		t.Fatal(err)
	}
	if !h.Shortened || !reflect.DeepEqual(ids, []string{"request-1", "request-4", "request-5", "request-6", "request-7"}) ||
		!reflect.DeepEqual(h.Replies, []ProjectReply{{"request-6", "reply-6"}, {"request-7", "tried once\nstill needs review"}}) ||
		!reflect.DeepEqual(h.Plan, []ProjectCheck{{Goal: "fix rounding", Status: "completed"}, {Goal: "retry edge case", Status: "pending"}}) ||
		!reflect.DeepEqual(h.Checks, []ProjectCheck{{Goal: "works", Status: "stale"}, {Goal: "verify windows", Status: "blocked"}}) {
		t.Fatalf("unexpected history: %v %#v", ids, h)
	}
	for _, boundary := range []string{"missing", "saved-2"} {
		if _, err := new(ProjectHistory).project(path, boundary); err == nil {
			t.Fatalf("accepted %s", boundary)
		}
	}
	next := new(ProjectHistory)
	path = append(path, user(8), assistant(schema.Block{Type: schema.BlockText, Text: "intermediate"}, schema.Block{Type: schema.BlockToolUse, ToolName: "read_file"}), wait(8))
	if _, err := next.project(path, "saved-8"); err != nil || len(next.Plan) != 0 || len(next.Replies) != 2 || next.Replies[1].Text != "tried once\nstill needs review" {
		t.Fatalf("leaked an old plan or unfinished answer: %v %#v", err, next)
	}
}
