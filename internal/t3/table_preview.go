package t3

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/threads3/threads3/agent"
	"github.com/threads3/threads3/schema"
)

// Large implicit table reads can consume the input budget again on every
// model call. Only change the model view. The durable result, tool outcome,
// user-approved arguments and the file used by calculation tools stay intact.
func tablePreview() agent.Middleware {
	return agent.MiddlewareFuncs("coder_table_preview", agent.MiddlewareOptions{
		WrapModel: func(next agent.ModelHandler) agent.ModelHandler {
			return func(ctx context.Context, req *agent.ModelRequest) (*agent.ModelResponse, error) {
				return next(ctx, withTablePreviews(req))
			}
		},
	})
}

func implicitTableRead(raw json.RawMessage) bool {
	var in struct {
		Path     string `json:"path"`
		FilePath string `json:"file_path"`
		Offset   *int   `json:"offset"`
		Limit    *int   `json:"limit"`
	}
	if json.Unmarshal(raw, &in) != nil || in.Offset != nil || in.Limit != nil {
		return false
	}
	name := in.Path
	if name == "" {
		name = in.FilePath
	}
	switch strings.ToLower(path.Ext(name)) {
	case ".csv", ".tsv", ".jsonl", ".ndjson":
		return true
	}
	return false
}

func withTablePreviews(req *agent.ModelRequest) *agent.ModelRequest {
	out := req
	// An HTML table report can put a full dataset on one JavaScript line.
	// Keep the terminal evidence intact but do not replay that entire line
	// on every later decision. In a follow-up, also bound long successful
	// command and browser transcripts from earlier planned work.
	boundary, lastShell, planned := 0, -1, false
	for i, m := range req.Messages {
		if isSemanticReviewUserBoundary(m) && planned {
			boundary = i
		}
		for _, b := range m.Content {
			if b.Type == schema.BlockToolUse && b.ToolName == planAcceptance {
				planned = true
			}
			if planned && b.Type == schema.BlockToolResult && b.ToolName == "bash" && !b.IsError && b.Source == "" &&
				len(b.Input) == 0 && len(b.Content) == 1 && b.Content[0].Type == schema.BlockText &&
				strings.HasSuffix(strings.TrimSpace(b.Content[0].Text), "[exit code: 0]") {
				lastShell = i
			}
		}
	}
	pending := make(map[string]bool)
	activePlan := false
	for i, m := range req.Messages {
		if isSemanticReviewUserBoundary(m) {
			activePlan = false
		}
		copied := false
		for j, b := range m.Content {
			if b.ToolCallID == "" {
				continue
			}
			if b.Type == schema.BlockToolUse {
				activePlan = activePlan || b.ToolName == planAcceptance
				pending[b.ToolCallID] = b.ToolName == "read_file" && implicitTableRead(b.Input)
				continue
			}
			if b.Type != schema.BlockToolResult {
				continue
			}
			preview := pending[b.ToolCallID]
			delete(pending, b.ToolCallID)
			if b.IsError || b.Source != "" || len(b.Input) != 0 || len(b.Content) != 1 || b.Content[0].Type != schema.BlockText {
				continue
			}
			text := b.Content[0].Text
			var sample string
			switch {
			case preview && b.ToolName == "read_file" && (len(text) > 6144 || strings.Count(text, "\n") > 96):
				sample = tableSample(text)
			case b.ToolName == "bash" && strings.HasSuffix(strings.TrimSpace(text), "[exit code: 0]"):
				sample = reportOutputPreview(text)
				if i < boundary && len(sample) > 2400 && !testFailure.MatchString(text) {
					sample = priorExcerpt(sample)
				} else if activePlan && !testFailure.MatchString(text) {
					// A later command has already retired this result for
					// acceptance. Keep the latest result and recent context.
					if i < lastShell && i+4 < len(req.Messages) && len(sample) > 2400 {
						sample = commandExcerpt(sample, 800, 550, "Earlier command excerpt. Do not repeat side effects. Use fresh evidence after changes.")
					} else if len(sample) > 8192 {
						sample = plannedExcerpt(sample)
					}
				}
			case activePlan && i+4 < len(req.Messages) && b.ToolName == "read_file" && len(text) > 10000 &&
				strings.Contains(text, `<table id="detail"`) && strings.Contains(text, `const data = {"Columns":`):
				// First show the requested source normally. Bound the repeated
				// report dump once the agent has had time to inspect it.
				sample = commandExcerpt(reportOutputPreview(text), 1400, 1500, "Earlier report source excerpt. Use read_file for exact lines. Inspect the live page with check_page.")
			case b.ToolName == "check_page" && i < boundary && len(text) > 2400:
				sample = priorExcerpt(text)
			case activePlan && b.ToolName == "check_page" && i+4 < len(req.Messages) && len(text) > 4096:
				sample = earlierPagePreview(text)
			}
			if sample == "" || sample == text {
				continue
			}
			if out == req {
				cp := *req
				cp.Messages = slices.Clone(req.Messages)
				out = &cp
			}
			if !copied {
				out.Messages[i].Content = slices.Clone(m.Content)
				copied = true
			}
			data := b.Content[0]
			data.Text = sample
			out.Messages[i].Content[j].Content = []schema.Block{data}
		}
	}
	return out
}

func tableSample(text string) string {
	end := min(len(text), 2048)
	for end < len(text) && !utf8.RuneStart(text[end]) {
		end--
	}
	lines := strings.SplitN(text[:end], "\n", 9)
	if len(lines) > 1 {
		// Keep whole physical lines. Quoted CSV fields may span several.
		lines = lines[:len(lines)-1]
	}
	return "[Table preview only. Use a local parser on the original file for all calculations. " +
		"For exact text, call read_file with an explicit offset or limit.]\n" +
		strings.Join(lines, "\n") + "\n[Remaining content omitted from this preview.]"
}

func priorExcerpt(text string) string {
	return commandExcerpt(text, 800, 500, "Earlier turn excerpt. Recheck current files if needed. Do not repeat side effects.")
}

// Verbose exploratory commands can consume a whole run by replaying a
// dataset at every step. Preserve both ends and the actual exit marker.
// Only successful commands during planned work receive this preview.
func plannedExcerpt(text string) string {
	return commandExcerpt(text, 2400, 1800, "Partial successful command output. The full result is in the run log. Use a focused read or assertion for missing details. Do not repeat side effects.")
}

func commandExcerpt(text string, first, last int, note string) string {
	if len(text) <= first+last+512 || !utf8.ValidString(text) {
		return text
	}
	head, tail := first, len(text)-last
	for !utf8.RuneStart(text[head]) {
		head--
	}
	for !utf8.RuneStart(text[tail]) {
		tail++
	}
	return text[:head] + fmt.Sprintf("\n[Coder omitted %d bytes. %s]\n", tail-head, note) + text[tail:]
}

// Reports created by earlier releases put the detail table, summary,
// filter index and language flag on one line. A field can itself contain
// quotes, braces and declaration-like text. Decode exactly one JSON value
// so that hiding the data never implies the rest of the line is disposable.
func reportLinePreview(line, assignment string) (string, bool) {
	before, literal, ok := strings.Cut(line, assignment)
	if !ok || len(literal) <= 4096 || !strings.HasPrefix(literal, `{"Columns":`) || !strings.Contains(literal, `"Rows":`) {
		return line, false
	}
	dec := json.NewDecoder(strings.NewReader(literal))
	var table json.RawMessage
	if dec.Decode(&table) != nil {
		// A truncated observation does not tell us where the data ends.
		return before + assignment + "[incomplete table preview, trailing code unknown]", true
	}
	if len(table) <= 4096 {
		return line, false
	}
	return before + assignment + "[table omitted]" + literal[dec.InputOffset():], true
}

func reportOutputPreview(text string) string {
	if len(text) <= 4096 || !strings.Contains(text, `const data = {"Columns":`) && !strings.Contains(text, `const summary = {"Columns":`) && !strings.Contains(text, `<table id="detail"`) {
		return text
	}
	lines := strings.Split(text, "\n")
	omitted := false
	for i, line := range lines {
		if len(line) <= 4096 {
			continue
		}
		if strings.Contains(line, `<table id="detail"`) && strings.Count(line, "<tr>") > 10 {
			lines[i] = commandExcerpt(line, 660, 240, "Partial HTML preview. The original report is unchanged.")
			continue
		}
		for _, prefix := range []string{"const data = ", "const summary = ", ", summary = "} {
			var clipped bool
			line, clipped = reportLinePreview(line, prefix)
			omitted = omitted || clipped
		}
		lines[i] = line
	}
	preview := strings.Join(lines, "\n")
	if omitted {
		// Keep this warning before any downstream head/tail truncation.
		const note = "[Coder preview: embedded report dataset omitted. Read the original. Replace only the JSON value, never the whole line. Preserve any trailing summary, index and zh declarations. Verify with check_page.]\n"
		preview = note + preview
	}
	return preview
}

// Do not replay the full body and the same table on every later call.
// Keep the step numbers, selectors, counts, dimensions, download metadata
// and short observations. Assertions are always resolved against the
// original tool result in the run history, never against these excerpts.
func earlierPagePreview(text string) string {
	var page map[string]any
	if !utf8.ValidString(text) || json.Unmarshal([]byte(text), &page) != nil || page["ok"] != true || page["blocked"] != float64(0) {
		return text
	}
	errs, valid := page["errors"].([]any)
	if !valid || len(errs) != 0 {
		return text
	}
	shortened := false
	clip := func(item map[string]any, key string) {
		if value, ok := item[key].(string); ok && utf8.RuneCountInString(value) > 360 {
			item[key] = string([]rune(value)[:320]) + "… [earlier sample shortened]"
			shortened = true
		}
	}
	initial, _ := page["initial"].(map[string]any)
	clip(initial, "text")
	steps, _ := page["observations"].([]any)
	for _, raw := range steps {
		step, _ := raw.(map[string]any)
		clip(step, "text")
		download, _ := step["download"].(map[string]any)
		clip(download, "sample")
	}
	if shortened {
		if data, err := json.Marshal(page); err == nil && len(data) < len(text) {
			return string(data)
		}
	}
	return text
}
