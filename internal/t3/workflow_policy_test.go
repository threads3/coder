package t3

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestDelegationPolicyShapesModelRequest(t *testing.T) {
	for _, tc := range []struct {
		name, rules string
		enabled     bool
	}{
		{"default", "[]", true},
		{"approval", `[{"tool":"task","decision":"ask"}]`, true},
		{"other tool", `[{"tool":"check_page","decision":"deny"}]`, true},
		{"disabled", `[{"tool":"task","decision":"deny"}]`, false},
		{"strictest rule", `[{"tool":"task","decision":"allow"},{"tool":"ta*","decision":"deny"}]`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			policy := json.RawMessage(`{"version":1,"tool_rules":` + tc.rules + `}`)
			s := safetyFixture(t, t.TempDir(), policy, "auto", func(w http.ResponseWriter, _ *http.Request, req modelRequest) {
				offered := false
				for _, decl := range req.Tools {
					if decl.Function.Name == "task" {
						offered = true
					}
				}
				text := requestText(req)
				review := strings.Contains(text, "semantic_review")
				delegate := strings.Contains(text, "delegate exactly one")
				solo := strings.Contains(text, "Review the patch yourself")
				if offered != tc.enabled || review != tc.enabled || delegate != tc.enabled || solo == tc.enabled {
					t.Errorf("requested delegation=%v, offered=%v review=%v delegate=%v self-review=%v", tc.enabled, offered, review, delegate, solo)
				}
				if !strings.Contains(text, "7. Report") || !strings.Contains(text, "Inspect actual output") {
					t.Error("lost verification requirements")
				}
				sseReply(w, map[string]any{"content": "ok"}, "stop")
			})
			r, err := s.Run(t.Context(), "policy-request", "Check this project", func(Event) error { return nil })
			if err != nil || r.Status != Completed {
				t.Fatalf("status %v: %v", r.Status, err)
			}
		})
	}
}
