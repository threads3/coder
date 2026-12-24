package t3

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/threads3/threads3/deep"
	"github.com/threads3/threads3/tool"
)

func TestWriteReview(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "document.txt")
	write := func(text string) {
		t.Helper()
		if err := os.WriteFile(file, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	args := json.RawMessage(`{"path":"./document.txt","content":"hello\n"}`)
	review, err := PreviewWrite(dir, nil, deep.ToolWriteFile, args)
	if err != nil || review.Condition.Before != "absent" || review.Condition.Path != "document.txt" || review.Proposed != "hello\n" {
		t.Fatalf("new file: %+v %v", review, err)
	}
	checks := writeApprovalChecks(nil)
	check := func(name string, input json.RawMessage, review WriteReview, accept bool) {
		t.Helper()
		b, err := json.Marshal(review.Condition)
		if err != nil {
			t.Fatal(err)
		}
		err = checks[name](t.Context(), tool.Call{Workdir: dir, Input: input}, b)
		if (err == nil) != accept {
			t.Fatalf("condition %+v got %v want accepted=%v", review.Condition, err, accept)
		}
	}
	check(deep.ToolWriteFile, args, review, true)
	check(deep.ToolWriteFile, json.RawMessage(`{"path":"other.txt","content":"hello\n"}`), review, false)
	check(deep.ToolWriteFile, json.RawMessage(`{"path":"document.txt","content":"different"}`), review, false)
	write("")
	check(deep.ToolWriteFile, args, review, false)
	write("one\r\none\r\n")
	edit := json.RawMessage(`{"path":"document.txt","old_string":"one","new_string":"一","replace_all":true}`)
	preview, err := PreviewWrite(dir, nil, deep.ToolEditFile, edit)
	if err != nil || preview.Original != "one\r\none\r\n" || preview.Proposed != "一\r\n一\r\n" || preview.Replacements != 2 {
		t.Fatalf("edit: %+v %v", preview, err)
	}
	check(deep.ToolEditFile, edit, preview, true)
	write("one\r\ntwo\r\n")
	check(deep.ToolEditFile, edit, preview, false)
	write(strings.Repeat("x", reviewLimit))
	for _, tc := range []struct {
		tool, raw string
		want      error
	}{
		{"bash", `{"path":"document.txt"}`, errReviewArgs},
		{"write_file", `{"path":"document.txt"}`, errReviewArgs},
		{"write_file", `{"path":".GIT/config","content":"x"}`, errReviewPath},
		{"write_file", `{"path":"../different","content":"x"}`, errReviewPath},
		{"write_file", `{"path":"x/../document.txt","content":"x"}`, errReviewPath},
		{"write_file", `{"path":"/unrelated/secret","content":"x"}`, errReviewPath},
		{"write_file", `{"path":"id_ed25519","content":"x"}`, errReviewPolicy},
		{"write_file", `{"path":"test/.env.dev","content":"x"}`, errReviewPolicy},
		{"edit_file", `{"path":"document.txt","old_string":"x","new_string":"y"}`, errReviewAmbiguous},
		{"edit_file", `{"path":"document.txt","old_string":"z","new_string":"y"}`, errReviewMissing},
		{"edit_file", `{"path":"document.txt","old_string":"x","new_string":"yy","replace_all":true}`, errReviewSize},
	} {
		if _, err := PreviewWrite(dir, nil, tc.tool, json.RawMessage(tc.raw)); !errors.Is(err, tc.want) {
			t.Errorf("review %s got %v, want %v", tc.raw, err, tc.want)
		}
	}
	policy := json.RawMessage(`{"version":1,"file_rules":[{"decision":"deny","operations":["read"],"paths":["document.txt"]}]}`)
	if _, err := PreviewWrite(dir, policy, deep.ToolWriteFile, args); !errors.Is(err, errReviewPolicy) {
		t.Fatalf("policy ignored: %v", err)
	}
	for _, text := range []string{strings.Repeat("x", reviewLimit+1), "\xff", "a\x00b"} {
		write(text)
		if _, err := PreviewWrite(dir, nil, deep.ToolWriteFile, args); !errors.Is(err, errReviewSize) {
			t.Fatalf("invalid text: %v", err)
		}
	}
}

func TestWriteReviewRefusesLinks(t *testing.T) {
	dir := t.TempDir()
	if err := os.Symlink(t.TempDir(), filepath.Join(dir, "link")); err != nil {
		t.Skip(err)
	}
	for _, target := range []string{"link", "link/nested.txt"} {
		args, _ := json.Marshal(map[string]string{"path": target, "content": "x"})
		if _, err := PreviewWrite(dir, nil, deep.ToolWriteFile, args); !errors.Is(err, errReviewPath) {
			t.Fatalf("reviewed %q: %v", target, err)
		}
	}
}

func TestConditionalApprovalAnswers(t *testing.T) {
	requests := map[string]deep.ApprovalRequest{"key": {Allowed: []deep.DecisionType{deep.EditIf, deep.ApproveIf, deep.Approve}}}
	for _, tc := range []struct {
		answer string
		valid  bool
	}{
		{`{"type":"approve_if","condition":{"path":"doc","before":"absent","after":"digest"}}`, true},
		{`{"type":"edit_if","args":{"content":"x","path":"doc"},"condition":{"path":"doc","before":"absent","after":"digest"}}`, true},
		{`{"type":"edit_if","condition":{"path":"doc","before":"absent","after":"digest"}}`, false},
		{`{"type":"approve_if","condition":null}`, false},
		{`{"type":"approve","condition":{"path":"doc","before":"absent","after":"digest"}}`, false},
	} {
		_, err := validateAnswers(json.RawMessage(`{"key":`+tc.answer+`}`), requests)
		if (err == nil) != tc.valid {
			t.Errorf("validation %s got %v", tc.answer, err)
		}
	}
}

func TestCLIProjectionPreservesConditionalServicePrompt(t *testing.T) {
	nested := deep.ApprovalRequest{
		Tool:    "write_file",
		Allowed: []deep.DecisionType{deep.Approve, deep.Edit, deep.Reject, deep.Respond, deep.ApproveIf, deep.EditIf},
	}
	event := approvalEvent("parent", deep.ApprovalRequest{
		Tool: "task", Nested: map[string]deep.ApprovalRequest{"write": nested},
	})
	got := event.Nested["write"].Allowed
	if len(got) != 4 || got[3] != deep.Respond || nested.Allowed[4] != deep.ApproveIf || nested.Allowed[5] != deep.EditIf {
		t.Fatalf("unexpected CLI or service prompt: %+v %+v", got, nested.Allowed)
	}
}
