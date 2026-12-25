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

func TestTablePreviewEmbeddedReportAndFollowUp(t *testing.T) {
	dataset := `const data = {"Columns":["number"],"Rows":[` + strings.Repeat(`["0123"],`, 1200) + `["1201"]]};`
	const exit = "\n[exit code: 0]"
	user := func(text string) schema.Message {
		return schema.Message{Role: schema.RoleUser, Content: []schema.Block{{Type: schema.BlockText, Text: text}}}
	}
	result := func(tool, text string) schema.Message {
		return schema.Message{Role: schema.RoleUser, Content: []schema.Block{{Type: schema.BlockToolResult, ToolName: tool, ToolCallID: "c", Content: []schema.Block{{Type: schema.BlockText, Text: text, Taint: schema.TaintUntrusted}}}}}
	}
	data := strings.Repeat("订单", 1000)
	script := "<script>\n" + dataset + "\n</script>" + exit
	req := &agent.ModelRequest{Messages: []schema.Message{
		user("Report"), {Role: schema.RoleAssistant, Content: []schema.Block{{Type: schema.BlockToolUse, ToolName: planAcceptance}}},
		result("bash", data+exit), result("check_page", data),
		result("bash", data+"\n[exit code: 1]"), user("Revise"),
		result("check_page", data), result("bash", script), result("bash", data+exit),
	}}
	got := withTablePreviews(req)
	for _, i := range []int{2, 3, 4, 6, 7, 8} {
		v := got.Messages[i].Content[0].Content[0]
		orig := req.Messages[i].Content[0].Content[0].Text
		if !utf8.ValidString(v.Text) || v.Taint != schema.TaintUntrusted || len(orig) < 5000 {
			t.Fatalf("unexpected data or taint in %d", i)
		}
		switch i {
		case 2, 3:
			if len(v.Text) > 1500 || !strings.Contains(v.Text, "Earlier turn excerpt") {
				t.Fatalf("missing earlier excerpt at %d", i)
			}
		case 7:
			if !strings.Contains(v.Text, "embedded report dataset omitted") || !strings.HasSuffix(v.Text, "</script>"+exit) || len(v.Text) > 300 {
				t.Fatal("lost script context")
			}
		default:
			if v.Text != orig {
				t.Fatalf("clipped failure or current tool at %d", i)
			}
		}
	}
}

func TestTablePreviewRepeatedRowsDuringPlannedTasks(t *testing.T) {
	const exit = "\n[exit code: 0]"
	table := `<table id="detail"><tbody>` + strings.Repeat("<tr><td>123456 会议室</td></tr>", 300) + "</tbody></table>"
	raw := "first header\n" + strings.Repeat("row 访客\n", 5300) + "last" + exit
	if got := reportOutputPreview("header\n" + table + exit); len(got) > 1500 || !strings.Contains(got, "Partial HTML preview") || !strings.HasSuffix(got, exit) {
		t.Fatalf("preview has %d bytes", len(got))
	}
	plan := schema.Message{Role: schema.RoleAssistant, Content: []schema.Block{{Type: schema.BlockToolUse, ToolCallID: "p", ToolName: planAcceptance}}}
	output := schema.Message{Role: schema.RoleUser, Content: []schema.Block{{Type: schema.BlockToolResult, ToolCallID: "a", ToolName: "bash", Content: []schema.Block{{Type: schema.BlockText, Text: raw}}}}}
	prompt := schema.Message{Role: schema.RoleUser, Content: []schema.Block{{Type: schema.BlockText, Text: "next"}}}
	req := &agent.ModelRequest{Messages: []schema.Message{plan, output}}
	got := withTablePreviews(req).Messages[1].Content[0].Content[0].Text
	if !utf8.ValidString(got) || len(got) > 4800 || !strings.HasPrefix(got, "first header") || !strings.Contains(got, "Partial successful") || !strings.HasSuffix(got, "last"+exit) || output.Content[0].Content[0].Text != raw {
		t.Errorf("preview length %d", len(got))
	}
	for _, messages := range [][]schema.Message{{output}, {plan, prompt, output}} {
		if v := withTablePreviews(&agent.ModelRequest{Messages: messages}); v.Messages[len(messages)-1].Content[0].Content[0].Text != raw {
			t.Error("clipped unplanned turn")
		}
	}
	output.Content[0].Content[0].Text = "FAIL suite\n" + raw
	if withTablePreviews(req) != req {
		t.Error("clipped hidden failure")
	}
}

func TestTablePreviewKeepsNewExplicitReportRead(t *testing.T) {
	const reportHeader = `<table id="detail">`
	long := reportHeader + strings.Repeat("data", 3700) + `const data = {"Columns":[]}`
	req := &agent.ModelRequest{Messages: []schema.Message{
		{Role: schema.RoleAssistant, Content: []schema.Block{{Type: schema.BlockToolUse, ToolName: planAcceptance, ToolCallID: "p"}}},
		{Role: schema.RoleAssistant, Content: []schema.Block{{Type: schema.BlockToolUse, ToolName: "read_file", ToolCallID: "a", Input: json.RawMessage(`{"path":"result.html","limit":320}`)}}},
		{Role: schema.RoleUser, Content: []schema.Block{{Type: schema.BlockToolResult, ToolName: "read_file", ToolCallID: "a", Content: []schema.Block{{Type: schema.BlockText, Text: long}}}}},
	}}
	if withTablePreviews(req) != req {
		t.Error("clipped a fresh explicit read")
	}
	req.Messages = append(req.Messages, make([]schema.Message, 4)...)
	got := withTablePreviews(req)
	if !strings.Contains(got.Messages[2].Content[0].Content[0].Text, "Earlier report source excerpt") || req.Messages[2].Content[0].Content[0].Text != long {
		t.Error("previous report excerpt lost original data")
	}
}

func TestPlannedPreviewsKeepFreshAndFailedEvidence(t *testing.T) {
	const exit = "\n[exit code: 0]"
	raw := "headers\n" + strings.Repeat("0123456789,商品\n", 235) + "final value" + exit
	result := func(id string, text string) schema.Message {
		return schema.Message{Role: schema.RoleUser, Content: []schema.Block{{
			Type: schema.BlockToolResult, ToolName: "bash", ToolCallID: id,
			Content: []schema.Block{{Type: schema.BlockText, Text: text, Taint: schema.TaintUntrusted}},
		}}}
	}
	plan := schema.Message{Role: schema.RoleAssistant, Content: []schema.Block{{Type: schema.BlockToolUse, ToolCallID: "p", ToolName: planAcceptance}}}
	edited := result("edited", raw)
	edited.Content[0].Input = json.RawMessage(`{"command":"user command"}`)
	messages := []schema.Message{
		plan, result("old", raw), result("failure", "FAIL suite\n"+raw), result("nonzero", raw+"\n[exit code: 1]"),
		edited, result("last", raw), {}, {}, {}, {},
	}
	req := &agent.ModelRequest{Messages: messages}
	got := withTablePreviews(req)
	for i, original := range messages {
		if len(original.Content) == 0 || i == 0 {
			continue
		}
		if text := got.Messages[i].Content[0].Content[0].Text; i == 1 {
			b := got.Messages[i].Content[0].Content[0]
			if len(b.Text) > 1650 || !utf8.ValidString(b.Text) || !strings.HasPrefix(b.Text, "headers") || !strings.Contains(b.Text, "Earlier command excerpt") || !strings.HasSuffix(b.Text, "final value"+exit) || b.Taint != schema.TaintUntrusted {
				t.Errorf("unexpected previous command preview (%d bytes)", len(b.Text))
			}
		} else if text != original.Content[0].Content[0].Text {
			t.Errorf("changed %d", i)
		}
	}
	if messages[1].Content[0].Content[0].Text != raw {
		t.Fatal("changed original command output")
	}
	recent := &agent.ModelRequest{Messages: []schema.Message{plan, result("a", raw), {}, result("b", raw)}}
	if withTablePreviews(recent) != recent {
		t.Error("shortened recent command output")
	}
}

func TestPlannedPagePreviewKeepsStepsAndOriginalDownload(t *testing.T) {
	large := strings.Repeat("明细", 450)
	page := `{"ok":true,"width":360,"blocked":0,"errors":[],"initial":{"scrollWidth":360,"text":"` + large + `"},"observations":[{"action":"inspect","step":1,"matches":12,"text":"12 rows"},{"action":"download","step":2,"download":{"count":1,"sha256":"abc","bytes":7123,"utf8_bom":true,"sample":"` + large + `"}}]}`
	plan := schema.Message{Role: schema.RoleAssistant, Content: []schema.Block{{Type: schema.BlockToolUse, ToolCallID: "p", ToolName: planAcceptance}}}
	result := schema.Message{Role: schema.RoleUser, Content: []schema.Block{{
		Type: schema.BlockToolResult, ToolName: "check_page", ToolCallID: "browser", Content: []schema.Block{{Type: schema.BlockText, Text: page, Taint: schema.TaintUntrusted}},
	}}}
	req := &agent.ModelRequest{Messages: []schema.Message{plan, result}}
	if withTablePreviews(req) != req {
		t.Error("shortened a fresh browser result")
	}
	req.Messages = append(req.Messages, make([]schema.Message, 4)...)
	got := withTablePreviews(req).Messages[1].Content[0].Content[0]
	if !json.Valid([]byte(got.Text)) || len(got.Text)*2 > len(page) || got.Taint != schema.TaintUntrusted || !strings.Contains(got.Text, "earlier sample shortened") || result.Content[0].Content[0].Text != page {
		t.Fatalf("unexpected page preview (%d bytes)", len(got.Text))
	}
	for _, literal := range []string{`"matches":12`, `"text":"12 rows"`, `"scrollWidth":360`, `"step":2`, `"bytes":7123`, `"sha256":"abc"`, `"utf8_bom":true`} {
		if !strings.Contains(got.Text, literal) {
			t.Errorf("lost %s", literal)
		}
	}
	for _, input := range []string{page + "?", strings.Replace(page, "true", "false", 1), strings.Replace(page, `"blocked":0`, `"blocked":1`, 1), strings.Replace(page, "[]", `["failure"]`, 1)} {
		if earlierPagePreview(input) != input {
			t.Error("changed failed or incomplete page result")
		}
	}
}

func TestReportPreviewKeepsLegacySettingsOutsideTableJSON(t *testing.T) {
	// The marker text in a cell must not be mistaken for the end of a
	// declaration. Both old and new reports can include a large summary.
	row := `["escaped \" } , summary = text , zh = false, 订单"]`
	big := `{"Columns":["id"],"Rows":[` + strings.Repeat(row+",", 320) + row + `]}`
	small := `{"Columns":["total"],"Rows":[["37"]]}`
	const prefix = "const data = "
	const tail = ", index = 1 , zh = true ;"
	const exit = "\n[exit code: 0]"
	for _, tc := range []struct{ name, text, keep string }{
		{"legacy", prefix + big + ", summary = " + small + tail, ", summary = " + small + tail},
		{"large summary", prefix + small + ", summary = " + big + tail, prefix + small + ", summary = [table omitted]" + tail},
		{"both", prefix + big + ", summary = " + big + tail, "const data = [table omitted], summary = [table omitted]" + tail},
		{"separate", "const index = 1;\nconst zh = true;\nconst summary = " + big + ";\n" + prefix + big + ";", "const index = 1;\nconst zh = true;\nconst summary = [table omitted];\nconst data = [table omitted];"},
		{"truncated", prefix + big[:len(big)-5], "trailing code unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := reportOutputPreview(tc.text + exit)
			if len(out) > 650 || !strings.Contains(out, tc.keep) || !strings.Contains(out, "never the whole line") || strings.Contains(out, "escaped") || !strings.HasSuffix(out, exit) {
				t.Fatalf("unexpected preview (%d bytes): %.410s", len(out), out)
			}
		})
	}
	long := strings.Repeat("text\n", 1700) + prefix + big + ", summary = " + small + tail + "\n" + strings.Repeat("text\n", 1300) + exit
	if out := plannedExcerpt(reportOutputPreview(long)); !strings.Contains(out, "index and zh") || !strings.HasSuffix(out, exit) {
		t.Fatal("lost legacy warning during head/tail clipping")
	}
	ordinary := prefix + small + ";\n" + strings.Repeat("hello", 2100) + exit
	if reportOutputPreview(ordinary) != ordinary {
		t.Fatal("changed a small table")
	}
}
