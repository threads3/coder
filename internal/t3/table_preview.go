package t3

import (
	"context"
	"encoding/json"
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
	pending := make(map[string]bool)
	for i, m := range req.Messages {
		copied := false
		for j, b := range m.Content {
			if b.ToolCallID == "" {
				continue
			}
			if b.Type == schema.BlockToolUse {
				pending[b.ToolCallID] = b.ToolName == "read_file" && implicitTableRead(b.Input)
				continue
			}
			if b.Type != schema.BlockToolResult {
				continue
			}
			preview := pending[b.ToolCallID]
			delete(pending, b.ToolCallID)
			if !preview || b.ToolName != "read_file" || b.IsError || b.Source != "" || len(b.Input) != 0 ||
				len(b.Content) != 1 || b.Content[0].Type != schema.BlockText {
				continue
			}
			text := b.Content[0].Text
			if len(text) <= 6144 && strings.Count(text, "\n") <= 96 {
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
			data.Text = tableSample(text)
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
