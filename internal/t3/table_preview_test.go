package t3

import (
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/threads3/threads3/agent"
	"github.com/threads3/threads3/schema"
)

func TestTablePreviewOnlyChangesImplicitReadsInModelView(t *testing.T) {
	body := "1\tdate,item\n" + strings.Repeat("2\t2026-12-01,商品\n", 180) + "last record"
	use := func(id, args string) schema.Block {
		return schema.Block{Type: schema.BlockToolUse, ToolCallID: id, ToolName: "read_file", Input: json.RawMessage(args)}
	}
	result := func(id string) schema.Block {
		return schema.Block{Type: schema.BlockToolResult, ToolCallID: id, ToolName: "read_file", Taint: schema.TaintUntrusted, Content: []schema.Block{
			{Type: schema.BlockText, Text: body, Taint: schema.TaintUntrusted},
		}}
	}
	useA := use("a", `{"path":"data/ledger.CSV"}`)
	useB := use("b", `{"file_path":"events.jsonl"}`)
	calls := []schema.Block{useA, useB}
	results := []schema.Block{result("b"), result("a")}
	for _, args := range []string{`{"path":"notes.md"}`, `{"path":"ledger.csv","offset":1}`,
		`{"path":"ledger.csv","limit":250}`, `{"path":"ledger.csv","limit":"invalid"}`, `{`} {
		id := string(rune('a' + len(calls)))
		calls = append(calls, use(id, args))
		results = append(results, result(id))
	}
	req := &agent.ModelRequest{Messages: []schema.Message{{Content: calls}, {Content: results},
		{Content: []schema.Block{use("a", `{"path":"new.txt"}`)}}, {Content: []schema.Block{result("a")}}}}
	for range 2 {
		got := withTablePreviews(req)
		for i, b := range got.Messages[1].Content {
			text := schema.Text(b.Content)
			if i < 2 {
				if !strings.Contains(text, "Table preview only") || !strings.Contains(text, "date,item") || strings.Contains(text, "last record") ||
					b.Content[0].Taint != schema.TaintUntrusted || len(text) > 500 {
					t.Fatalf("missing sample boundary or taint for %s", b.ToolCallID)
				}
			} else if text != body {
				t.Errorf("explicit or unrelated read %s was clipped", b.ToolCallID)
			}
			if schema.Text(results[i].Content) != body {
				t.Fatal("changed durable result")
			}
		}
		if schema.Text(got.Messages[3].Content[0].Content) != body {
			t.Fatal("reused id inherited a table sample")
		}
	}

	for _, kind := range []string{"small", "edited", "operator", "error", "other tool", "missing call", "multiple blocks"} {
		b := result("a")
		switch kind {
		case "small":
			b.Content[0].Text = "a,b\nc,d"
		case "edited":
			b.Input = json.RawMessage(`{"path":"approved.csv"}`)
		case "operator":
			b.Source = "deep.approval.respond"
		case "error":
			b.IsError = true
		case "other tool":
			b.ToolName = "bash"
		case "missing call":
			b.ToolCallID = "unrelated"
		case "multiple blocks":
			b.Content = append(b.Content, schema.Block{Type: schema.BlockText, Text: "extra"})
		}
		req := &agent.ModelRequest{Messages: []schema.Message{{Content: calls}, {Content: []schema.Block{b}}}}
		if withTablePreviews(req) != req {
			t.Errorf("%s result was replaced", kind)
		}
	}
}

func TestTablePreviewBoundsVeryWideLines(t *testing.T) {
	got := tableSample(strings.Repeat("值", 3000))
	if !utf8.ValidString(got) || len(got) > 2400 || !strings.Contains(got, "omitted") {
		t.Fatalf("invalid or oversized preview of %d bytes", len(got))
	}
}
