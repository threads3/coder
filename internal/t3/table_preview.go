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
	boundary, planned := 0, false
	for i, m := range req.Messages {
		if isSemanticReviewUserBoundary(m) && planned {
			boundary = i
		}
		for _, b := range m.Content {
			if b.Type == schema.BlockToolUse && b.ToolName == planAcceptance {
				planned = true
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
				if i < boundary && len(sample) > 2400 {
					sample = priorExcerpt(sample)
				} else if activePlan && len(sample) > 8192 && !testFailure.MatchString(sample) {
					sample = plannedExcerpt(sample)
				}
			case activePlan && i+4 < len(req.Messages) && b.ToolName == "read_file" && len(text) > 10000 &&
				strings.Contains(text, `<table id="detail"`) && strings.Contains(text, `const data = {"Columns":`):
				// First show the requested source normally. Bound the repeated
				// report dump once the agent has had time to inspect it.
				sample = commandExcerpt(text, 1400, 1500, "Earlier report source excerpt. Use read_file for exact lines. Inspect the live page with check_page.")
			case b.ToolName == "check_page" && i < boundary && len(text) > 2400:
				sample = priorExcerpt(text)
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

func reportOutputPreview(text string) string {
	if len(text) <= 4096 || !strings.Contains(text, `const data = {"Columns":`) && !strings.Contains(text, `<table id="detail"`) {
		return text
	}
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		if len(line) > 4096 && strings.Contains(line, `const data = {"Columns":`) && strings.Contains(line, `"Rows":`) {
			lines[i] = "[Coder preview only: embedded report dataset omitted here. The original HTML still contains all rows. Compare its download with the source CSV using check_page.]"
		} else if len(line) > 4096 && strings.Contains(line, `<table id="detail"`) && strings.Count(line, "<tr>") > 10 {
			lines[i] = commandExcerpt(line, 660, 240, "Partial HTML preview. The original report is unchanged.")
		}
	}
	return strings.Join(lines, "\n")
}
