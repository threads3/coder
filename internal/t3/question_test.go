package t3

import (
	"strings"
	"testing"

	"github.com/threads3/threads3/schema"
)

func TestQuestionText(t *testing.T) {
	usage := &schema.Usage{Known: true, InputTokens: 14, OutputTokens: 8}
	message := schema.Message{Role: schema.RoleAssistant, StopReason: schema.StopMaxTokens, Usage: usage, Content: []schema.Block{
		{Type: schema.BlockThinking, Text: "private"},
		{Type: schema.BlockText, Text: "visible"},
	}}
	result, err := questionText(&message)
	if err != nil || result.Text != "visible" || !result.Truncated || result.Usage != usage {
		t.Fatalf("answer=%+v err=%v", result, err)
	}
	message.StopReason = schema.StopRefusal
	result, err = questionText(&message)
	if err != nil || !result.Refused || result.Truncated {
		t.Fatalf("refusal=%+v err=%v", result, err)
	}
	for _, blocked := range []schema.Message{
		{Role: schema.RoleAssistant, Content: message.Content[:1]},
		{Role: schema.RoleUser, Content: message.Content},
		{Role: schema.RoleAssistant, StopReason: schema.StopToolUse, Content: message.Content},
		{Role: schema.RoleAssistant, Content: append(message.Content, schema.Block{Type: schema.BlockToolUse})},
		{Role: schema.RoleAssistant, Content: []schema.Block{{Type: schema.BlockText, Text: strings.Repeat("a", 65537)}}},
	} {
		if _, err := questionText(&blocked); err == nil {
			t.Error("accepted invalid answer")
		}
	}
}
