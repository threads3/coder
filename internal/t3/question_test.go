package t3

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/threads3/threads3/model"
	"github.com/threads3/threads3/schema"
)

func TestQuestionPreviewOnlyForwardsText(t *testing.T) {
	for _, interrupted := range []bool{false, true} {
		stream := model.NewStream(t.Context(), func(_ context.Context, emit func(model.StreamEvent) error) (*schema.Message, error) {
			for _, ev := range []model.StreamEvent{
				{Type: model.EventThinkingDelta, Delta: "private reasoning"},
				{Type: model.EventTextDelta, Delta: "preview"},
				{Type: model.EventToolCallDelta, Delta: "private tool arguments"},
			} {
				if err := emit(ev); err != nil {
					return nil, err
				}
			}
			if interrupted {
				return nil, errors.New("provider disconnected")
			}
			return &schema.Message{Role: schema.RoleAssistant, StopReason: schema.StopRefusal,
				Content: []schema.Block{{Type: schema.BlockText, Text: "authoritative answer"}}}, nil
		})
		var text strings.Builder
		answer, err := collectQuestion(stream, func(s string) { text.WriteString(s) })
		if text.String() != "preview" || (err != nil) != interrupted {
			t.Fatalf("preview=%q interrupted=%t err=%v", text.String(), interrupted, err)
		}
		if interrupted && answer.Text != "" || !interrupted && (answer.Text != "authoritative answer" || !answer.Refused) {
			t.Fatalf("unexpected final answer %+v", answer)
		}
	}
}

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
