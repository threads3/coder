package t3

import (
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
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

func TestBrowserPolicyShapesModelRequest(t *testing.T) {
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("browser discovery requires Node")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CODER_BROWSER_PLAYWRIGHT", t.TempDir())
	t.Setenv("CODER_BROWSER_EXECUTABLE", exe)
	for _, tc := range []struct {
		mode, decision string
		offered        bool
	}{
		{"plan", "allow", false},
		{"auto", "deny", false},
		{"auto", "ask", true},
		{"ask", "allow", true},
	} {
		t.Run(tc.mode+"-"+tc.decision, func(t *testing.T) {
			rules := json.RawMessage(`{"version":1,"tool_rules":[{"tool":"check_page","decision":"` + tc.decision + `"}]}`)
			s := safetyFixture(t, t.TempDir(), rules, tc.mode, func(w http.ResponseWriter, _ *http.Request, req modelRequest) {
				var offered bool
				for _, decl := range req.Tools {
					if decl.Function.Name == "check_page" {
						offered = true
					}
				}
				text := requestText(req)
				blocked := strings.Contains(text, "Browser checks are blocked by policy")
				if offered != tc.offered || blocked == tc.offered || strings.Contains(text, "use check_page with the HTML filename") != tc.offered {
					t.Errorf("offered=%v, blocked=%v, want offered=%v", offered, blocked, tc.offered)
				}
				sseReply(w, map[string]any{"content": "ok"}, "stop")
			})
			r, err := s.Run(t.Context(), "browser-policy", "Inspect the local page", func(Event) error { return nil })
			if err != nil || r.Status != Completed {
				t.Fatalf("status %v: %v", r.Status, err)
			}
		})
	}
}
