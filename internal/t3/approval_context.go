package t3

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/threads3/threads3/agent"
	"github.com/threads3/threads3/schema"
)

// Providers normally serialize the original tool request and just the result
// text. Make an approval edit visible to the next model call.
// Keep the audit trail intact and never echo file contents or edited commands.
func approvalContext() agent.Middleware {
	return agent.MiddlewareFuncs("coder_approval_context", agent.MiddlewareOptions{
		WrapModel: func(next agent.ModelHandler) agent.ModelHandler {
			return func(ctx context.Context, req *agent.ModelRequest) (*agent.ModelResponse, error) {
				return next(ctx, withApprovedDestinations(req))
			}
		},
	})
}

func withApprovedDestinations(req *agent.ModelRequest) *agent.ModelRequest {
	out := req
	for i, message := range req.Messages {
		copied := false
		for j, b := range message.Content {
			if b.Type != schema.BlockToolResult || len(b.Input) == 0 || b.Source != "" || b.IsError {
				continue
			}
			text := "Approval edit: the operator changed this tool's arguments. Only the edited request reached the tool. The proposed input is not evidence. Do not repeat omitted steps or claim their effects. Verify only the approved scope and explicitly state any gaps."
			if b.ToolName == "write_file" {
				var dest struct{ Path string }
				if json.Unmarshal(b.Input, &dest) == nil && dest.Path != "" {
					text += fmt.Sprintf(" The approved path was %q. Keep that path and use it for verification. Do not rename it back or recreate the original file.", dest.Path)
				}
			}
			if out == req {
				cp := *req
				cp.Messages = slices.Clone(req.Messages)
				out = &cp
			}
			if !copied {
				out.Messages[i].Content = slices.Clone(message.Content)
				copied = true
			}
			note := schema.Block{Type: schema.BlockText, Taint: schema.TaintUntrusted,
				Text: text}
			out.Messages[i].Content[j].Content = append([]schema.Block{note}, b.Content...)
		}
	}
	return out
}
