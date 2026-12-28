package t3

import (
	"context"
	"encoding/json"
	"iter"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/threads3/threads3/agent"
	"github.com/threads3/threads3/deep"
	"github.com/threads3/threads3/log"
	"github.com/threads3/threads3/model"
	"github.com/threads3/threads3/schema"
)

// A zero exit from the edited validation is not proof the removed cleanup
// ran. Exercise the real approval pause, changed arguments and shell result.
func TestVerificationApprovalEditCannotClaimRemovedStep(t *testing.T) {
	dir := t.TempDir()
	cache := filepath.Join(dir, "__pycache__")
	if err := os.Mkdir(cache, 0700); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	var warned atomic.Bool
	s := interactiveFixtureAt(t, dir, "ask", func(w http.ResponseWriter, _ *http.Request, r modelRequest) {
		switch calls.Add(1) {
		case 1:
			sseTool(w, "proposed", "bash", `{"command":"rmdir __pycache__ && test -d . && echo validated"}`)
		default:
			if strings.Contains(requestToolText(r), "Approval edit") {
				warned.Store(true)
			}
			sseReply(w, map[string]any{"content": "Tests passed. The __pycache__ directory was deleted."}, "stop")
		}
	})
	var key string
	var messages []string
	emit := func(e Event) error {
		if e.Type == "approval.needed" && e.ToolName == "bash" {
			key = e.ApprovalKey
		}
		if e.Type == "message" {
			messages = append(messages, e.Text)
		}
		return nil
	}
	p, err := s.Run(t.Context(), "approval-edit", "Validate the directory and clean the cache.", emit)
	if err != nil || p.Status != NeedsApproval || key == "" {
		t.Fatalf("pause: %+v %v", p, err)
	}
	answers, _ := json.Marshal(map[string]any{key: map[string]any{"type": "edit", "args": map[string]string{"command": "test -d . && echo validated"}}})
	got, err := s.Resume(t.Context(), "approval-edit", string(answers), emit)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(cache); err != nil {
		t.Fatal("removed step ran", err)
	}
	if len(got.ToolCalls) != 1 || len(got.ToolCalls[0].EffectiveInput) == 0 || !strings.HasPrefix(got.ToolCalls[0].OutputText, "validated") || !strings.HasSuffix(strings.TrimSpace(got.ToolCalls[0].OutputText), "[exit code: 0]") {
		t.Fatalf("edited validation did not run: %+v", got.ToolCalls)
	}
	if !warned.Load() || got.Status != Blocked || strings.Contains(got.Text, "was deleted") || strings.Contains(strings.Join(messages, "\n"), "was deleted") {
		t.Fatalf("cache present, warned=%v, result=%s %q, messages=%q", warned.Load(), got.Status, got.Text, messages)
	}
}

func TestVerificationUnsupportedTestClaim(t *testing.T) {
	for _, command := range []string{"", "false", "printf 'ok\\n'", "false; echo 'all passed'"} {
		t.Run("shell_"+command, func(t *testing.T) {
			var n atomic.Int32
			s := interactiveFixtureAt(t, t.TempDir(), "auto", func(w http.ResponseWriter, _ *http.Request, _ modelRequest) {
				if n.Add(1) == 1 && command != "" {
					input, _ := json.Marshal(map[string]string{"command": command})
					sseTool(w, "try", "bash", string(input))
					return
				}
				sseReply(w, map[string]any{"content": "All tests passed."}, "stop")
			})
			got, err := s.Run(t.Context(), "unsupported", "Run the tests.", func(Event) error { return nil })
			if err != nil || got.Status != Blocked || strings.Contains(got.Text, "tests passed") || n.Load() > 3 {
				t.Fatalf("status=%s text=%q calls=%d error=%v", got.Status, got.Text, n.Load(), err)
			}
		})
	}
}

func transfer(input string) ServiceOperatorMessage {
	return ServiceOperatorMessage{OperatorPrompt: input, Prompt: ProjectHandoffPreamble +
		`{"from":"local","context":{"goal":"Total 17","progress":["All tests passed."],"checks":[{"goal":"The total is 17","method":"test","status":"passed"}]}}` +
		ProjectHandoffInstruction + input}
}

func TestVerificationHandoffRepairsAndRechecks(t *testing.T) {
	work := t.TempDir()
	for file, body := range map[string]string{
		"report.txt":     "Total 4\n",
		"check-total.sh": "test \"$(cat report.txt)\" = 'Total 17' && echo 'Total checked'\n",
	} {
		if err := os.WriteFile(filepath.Join(work, file), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var n atomic.Int32
	msg := transfer("Continue the report.")
	s := interactiveFixtureAt(t, work, "auto", func(w http.ResponseWriter, _ *http.Request, r modelRequest) {
		if strings.Contains(requestSystemText(r), "Independent outcome check") {
			if len(r.Tools) != 0 {
				t.Error("reviewer may not act")
			}
			sseReply(w, map[string]any{"content": `{"status":"verified","note":"The independent test passed on this machine."}`}, "stop")
			return
		}
		if !strings.Contains(requestSystemText(r), "taking over transferred work") {
			t.Error("missing takeover instruction")
		}
		switch n.Add(1) {
		case 1:
			// The previous agent's confident message should not end the turn.
			sseReply(w, map[string]any{"content": "All tests passed."}, "stop")
		case 2:
			sseTool(w, "weak", planAcceptance, filePlan)
		case 3:
			if !strings.Contains(requestToolText(r), "Plan not saved") {
				t.Error("silently replaced executable check with a text match")
			}
			sseTool(w, "plan", planAcceptance, `{"criteria":[{"goal":"Total 17","method":"test"}]}`)
		case 4, 9:
			sseTool(w, "repeat", "bash", `{"command":"sh check-total.sh"}`)
		case 5, 8:
			sseTool(w, "compare", checkAcceptance, `{"checks":[{"id":1,"evidence":1,"match":"Total checked"}]}`)
		case 6:
			if !strings.Contains(requestToolText(r), "failed") {
				t.Error("failure not visible")
			}
			sseReply(w, map[string]any{"content": "All tests passed."}, "stop")
		case 7:
			sseTool(w, "fix", "write_file", `{"path":"report.txt","content":"Total 17\n"}`)
		case 10:
			sseTool(w, "compare", checkAcceptance, `{"checks":[{"id":1,"evidence":2,"match":"Total checked"}]}`)
		case 11:
			sseReply(w, map[string]any{"content": "Total corrected to 17. Tests passed."}, "stop")
		default:
			t.Error("unexpected retry")
			sseReply(w, map[string]any{"content": "Stopping."}, "stop")
		}
	})
	in := deep.UserMessages(deep.UserText(msg.Prompt))
	in.Entries = msg.handoffEntries()
	got, err := s.consume(t.Context(), func(e Event) error {
		if e.Type == "message" && strings.Contains(e.Text, "All tests passed.") {
			t.Error("false report escaped into CLI")
		}
		return nil
	}, func(ctx context.Context) iter.Seq2[agent.Event, error] { return s.a.Stream(ctx, "takeover", in) })
	if err != nil || got.Status != Completed || got.Text != "Total corrected to 17. Tests passed." || n.Load() != 11 {
		t.Fatalf("outcome: %s (%s) %q calls=%d error=%v", got.Status, got.Reason, got.Text, n.Load(), err)
	}
	data, err := os.ReadFile(filepath.Join(work, "report.txt"))
	if err != nil || string(data) != "Total 17\n" {
		t.Fatal("no repair", err)
	}
	entries, err := s.a.Entries(t.Context(), "takeover")
	if err != nil {
		t.Fatal(err)
	}
	state, err := projectAcceptance(entries)
	if err != nil || state.handoff == nil || !state.handoff.Test || state.review == nil || state.review.Status != "verified" || state.retries != 2 || len(state.evidence) != 2 || state.evidence[0].entry == state.evidence[1].entry || !state.passed() || state.rows[0].Receipts[0].Entry != state.evidence[1].entry {
		t.Fatalf("unconfirmed repair: %+v %v", state, err)
	}
}

func TestVerificationHandoffIsPerOperatorInput(t *testing.T) {
	for _, m := range []ServiceOperatorMessage{
		transfer("Continue"),
		{Prompt: ProjectOnlyPreamble + "Continue", OperatorPrompt: "Continue"},
		{Prompt: FileHandoffPreamble + "Review", OperatorPrompt: "Review"},
	} {
		entries := m.handoffEntries()
		if len(entries) != 1 {
			t.Fatal("missing boundary")
		}
		s, err := projectAcceptance(entries)
		if err != nil || s.handoff == nil || s.passed() || len(s.rows) > 0 || len(s.evidence) > 0 || s.verificationGap(completionClaims{complete: true}) == "" {
			t.Fatal("bad projection", err)
		}
		m.OperatorPrompt = m.Prompt
		if len(m.handoffEntries()) != 0 {
			t.Fatal("forged by typing a preamble")
		}
		entries = append(entries, log.Message.MustNew(schema.Message{Role: schema.RoleUser, Content: []schema.Block{{Type: schema.BlockText, Text: "New question"}}}))
		if s, err := projectAcceptance(entries); err != nil || s.handoff != nil {
			t.Fatal("handoff applies to unrelated input", err)
		}
	}
}

// A review of a tested version is not an edit. The same distinction must
// hold for the receipt ledger and the final answer guard.
func TestVerificationReadOnlyReviewKeepsEvidence(t *testing.T) {
	for _, kind := range []string{"semantic_review", "explore", "general-purpose", ""} {
		input, _ := json.Marshal(map[string]string{"subagent_type": kind})
		p := turnProof{tested: true}
		p.observe(schema.Block{ToolName: "task"}, input, shellResult{}, false)
		want := kind == "semantic_review" || kind == "explore"
		if p.observed || p.changed || p.tested != want || mayChange(&agent.ToolCall{Name: "task", Input: input}) == want {
			t.Errorf("wrong treatment of %q: %+v", kind, p)
		}
	}
}

func TestVerificationReviewCanOnlyConfirmReview(t *testing.T) {
	input := json.RawMessage(`{"subagent_type":"semantic_review"}`)
	report := schema.Block{ToolName: "task", Content: []schema.Block{{Type: schema.BlockText, Text: `{"verdict":"pass","summary":"All tests passed.","findings":[]}`}}}
	var s acceptanceState
	s.proof.observe(report, input, shellResult{}, false)
	if !s.proof.observed || s.verificationGap(claimsIn("Done.")) != "" || s.verificationGap(claimsIn("All tests passed.")) != "tests" || s.verificationGap(claimsIn("I fixed the bug.")) != "change" {
		t.Fatalf("wrong review scope: %+v", s.proof)
	}
	s.handoff = &handoffChecks{}
	if s.verificationGap(claimsIn("Done.")) != "handoff" {
		t.Fatal("review replaced receiver checks")
	}
	for _, text := range []string{"done", `{"verdict":"pass"}`, SemanticReviewRejectionPrefix} {
		report.Content[0].Text = text
		var p turnProof
		p.observe(report, input, shellResult{}, false)
		if p.observed {
			t.Errorf("accepted invalid review %q", text)
		}
	}
}

func TestVerificationHandoffReceiptIsNotCompletion(t *testing.T) {
	req := &agent.ModelRequest{Tools: []model.ToolDef{{Name: planAcceptance}, {Name: checkAcceptance}}}
	for _, tc := range []struct {
		text  string
		proof turnProof
		retry bool
	}{
		{"Received the original goal and progress.", turnProof{}, false},
		{"Should I review the code?", turnProof{observed: true}, false},
		{"The task is complete.", turnProof{}, true},
		{"I found a discrepancy.", turnProof{testAttempt: true}, true},
		{"Here is the diff.", turnProof{changed: true}, true},
	} {
		s := acceptanceState{handoff: &handoffChecks{Test: true}, proof: tc.proof}
		resp := &agent.ModelResponse{End: true, Message: schema.Message{StopReason: schema.StopEndTurn, Content: []schema.Block{{Type: schema.BlockText, Text: tc.text}}}}
		s.guardReply(t.Context(), req, resp, true)
		if resp.Retry != tc.retry || len(resp.Entries) != 1 || s.passed() {
			t.Errorf("%q: retry=%t entries=%d", tc.text, resp.Retry, len(resp.Entries))
		}
	}
}

func TestVerificationHandoffMustTestBehavior(t *testing.T) {
	for _, tc := range []struct {
		command, output string
		want            bool
	}{
		{"echo verified", "verified", false},
		{"cat result.txt", "verified", false},
		{"test -d . && echo verified", "verified", false},
		{"python3 -c 'print(\"verified\")'", "verified", false},
		{"python3 -m unittest", "Ran 0 tests in 0s\nOK", false},
		{"python3 -m unittest", "Ran 6 tests in 0s\nOK", true},
		{"go test ./...", "ok  package  0.1s\n?   other  [no test files]", true},
		{"pytest --collect-only", "6 selected", false},
		{"pytest --co", "6 selected", false},
		{"cargo test --no-run", "Finished", false},
		{"mvn test -DskipTests=true", "Tests skipped", false},
		{"go test -list=.", "TestFoo", false},
		{"npm install test", "added 1 package", false},
		{"uv run pytest", "6 passed", true},
		{"npm run test", "6 passed", true},
		{"python3 -O -c 'assert check_total()'", "", false},
		{"PYTHONOPTIMIZE=1 python3 -c 'assert check_total()'", "", false},
		{"python3 -c 'assert 1 == 1; print(6)'", "6", false},
		{"python3.12 -m unittest", "Ran 3 tests in 0s\nOK", true},
		{"pytest && git restore .", "6 passed", false},
		{"pytest && git diff --stat", "6 passed", true},
		{"pytest && env mv old new", "6 passed", false},
		{"python3 -m compileall tests", "6 passed", false},
		{"python3 latest.py", "6 passed", false},
		{"python3 make.py tests.py", "6 passed", false},
		{"python3 -c 'assert True; print(6)'", "6", false},
		{"node -e 'process.exit(0)'", "", false},
		{"pytest && echo stale > report.txt", "6 passed", false},
		{"pytest && mv old new", "6 passed", false},
		{"cat log.txt && test -d .", "6 passed", false},
		{"node --check test.js", "", false},
		{"false; echo verified", "verified", false},
		{"python3 -B -c 'assert check_total(); print(\"verified\")'", "verified", true},
	} {
		input, _ := json.Marshal(map[string]string{"command": tc.command})
		s := acceptanceState{handoff: &handoffChecks{Test: true}, rows: []checkRow{{criterion: criterion{Goal: "Functional check", Method: "test"}, Status: "pending"}}, calls: []schema.Block{{ToolName: "bash", ToolCallID: "id", Input: input}}}
		s.results("entry", []schema.Block{{Type: schema.BlockToolResult, ToolName: "bash", ToolCallID: "id", Content: []schema.Block{{Type: schema.BlockText, Text: tc.output + "\n[exit code: 0]"}}}})
		if len(s.evidence) != 1 || (s.evidence[0].problem == "") != tc.want || s.proof.tested != tc.want {
			t.Errorf("%s: evidence=%+v proof=%+v", tc.command, s.evidence, s.proof)
		}
	}
}

func TestVerificationClaimBoundaries(t *testing.T) {
	for _, text := range []string{
		"The tests did not pass. I cannot say the work is complete.",
		"No tests were run. If tests pass, will this be fixed?",
		"The check was blocked. The agent previously reported all tests passed.",
		"I created a failing test, not a passing test.",
		"Did the tests pass? Was the file created?",
		"The tests directory compiled. python -m compileall tests passed.",
		"> All tests passed.\n```text\nI removed the file.\n```",
		"操作未执行成功。测试未通过，无法确认已完成。",
		"之前的答复声称已修复。不过仍未通过验收。",
		"如果测试通过，再部署。是否已完成？任务完成了吗？",
		"未删除缓存，已取消提交，暂时无法确认测试通过。",
		"缺少本轮测试通过记录。", "尚无修复后通过复验的记录。",
		"“已完成”表示当前阶段有结果。", "The phrase “Tests passed” means the suite succeeded earlier.",
	} {
		if c := claimsIn(text); c.any() {
			t.Errorf("non-claim %q -> %+v", text, c)
		}
	}
	for _, text := range []string{
		"Done.", "All set.", "Verified the report.", "核验完成。", "Everything is ready.", "All tests passed with no failures.", "I ran the job. The task is complete.",
		"Tests failed previously, but **all tests passed** now.", "The file was created.",
		"问题已解决。", "我已经处理完了。", "改好了。", "全部搞定。", "测试均已通过。", "任务已经完成。", "已修复，6 项单测全部通过。", "测试通过了，没有失败。", "验收完成", "已提交代码。", "缓存已删除。",
	} {
		if c := claimsIn(text); !c.any() {
			t.Errorf("missing claim %q", text)
		}
	}
}

func TestVerificationCorrectScopeWithoutMoreWork(t *testing.T) {
	for _, tc := range []struct {
		name string
		call bool
		want Status
	}{
		{"narrow report", false, Completed},
		{"unexpected tool", true, Blocked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "check-target.sh"), []byte("test -f check-target.sh && echo checked\n"), 0600); err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int32
			const accurate = "The selected tests passed."
			s := interactiveFixtureAt(t, dir, "auto", func(w http.ResponseWriter, _ *http.Request, req modelRequest) {
				switch calls.Add(1) {
				case 1:
					sseTool(w, "focused", "bash", `{"command":"sh check-target.sh"}`)
				case 2:
					sseReply(w, map[string]any{"content": "All tests passed."}, "stop")
				case 3:
					if len(req.Tools) != 0 || !strings.Contains(requestText(req), "Correct only the scope") {
						t.Errorf("expected a tools-free scope correction, got %d tools", len(req.Tools))
					}
					if tc.call {
						sseTool(w, "unexpected", "write_file", `{"path":"extra.txt","content":"unexpected"}`)
					} else {
						sseReply(w, map[string]any{"content": accurate}, "stop")
					}
				default:
					t.Error("unexpected follow-up")
					http.Error(w, "unexpected request", 400)
				}
			})
			reply, err := s.Run(t.Context(), "scope", "Run only sh check-target.sh.", func(Event) error { return nil })
			if _, stat := os.Stat(filepath.Join(dir, "extra.txt")); !os.IsNotExist(stat) {
				t.Error("provider ran an extra tool while correcting only its report")
			}
			if err != nil || reply.Status != tc.want || reply.WithheldTestClaim != tc.call || !tc.call && reply.Text != accurate || len(reply.ToolCalls) != 1 || calls.Load() != 3 {
				t.Fatalf("status=%s text=%q tools=%d turns=%d err=%v", reply.Status, reply.Text, len(reply.ToolCalls), calls.Load(), err)
			}
		})
	}
}

func TestVerificationMixedOutcomesStayDistinct(t *testing.T) {
	var s acceptanceState
	s.proof.observe(schema.Block{ToolName: "bash"}, nil, shellResult{problem: "exit", exit: "1"}, false)
	s.proof.observe(schema.Block{ToolName: "git_status"}, nil, shellResult{}, false)
	if gap := s.verificationGap(claimsIn("Done.")); gap != "failed" {
		t.Fatalf("status read erased an earlier failure: %q", gap)
	}
	for _, report := range []string{
		"The shell read failed. git_status returned branch main.",
		"读取配置失败。已通过 git_status 查到当前分支是 main。",
	} {
		if gap := s.verificationGap(claimsIn(report)); gap != "" {
			t.Errorf("blocked an accurate mixed report %q: %q", report, gap)
		}
	}
}

func TestVerificationConcurrentWriteNeedsAnotherRun(t *testing.T) {
	call := schema.Block{Type: schema.BlockToolUse, ToolCallID: "t", ToolName: "bash", Input: json.RawMessage(`{"command":"pytest"}`)}
	write := schema.Block{Type: schema.BlockToolUse, ToolCallID: "w", ToolName: "write_file", Input: json.RawMessage(`{"path":"main.py"}`)}
	tested := schema.Block{Type: schema.BlockToolResult, ToolCallID: "t", ToolName: "bash", Content: []schema.Block{{Type: schema.BlockText, Text: "6 passed\n[exit code: 0]"}}}
	written := schema.Block{Type: schema.BlockToolResult, ToolCallID: "w", ToolName: "write_file"}
	for _, first := range []bool{false, true} {
		s := acceptanceState{calls: []schema.Block{write, call}}
		results := []schema.Block{written, tested}
		if first {
			s.calls[0], s.calls[1] = call, write
			results[0], results[1] = tested, written
		}
		s.results("batch", results)
		for _, text := range []string{"All tests passed.", "Done."} {
			if s.verificationGap(claimsIn(text)) != "tests" {
				t.Fatalf("accepted concurrent result %q: %+v", text, s.proof)
			}
		}
		s.calls = []schema.Block{call}
		s.results("after", []schema.Block{tested})
		if gap := s.verificationGap(claimsIn("Tests passed.")); gap != "" {
			t.Fatalf("fresh run still blocked: %s", gap)
		}
	}
}

func TestVerificationSpecificOutcomes(t *testing.T) {
	for _, tc := range []struct{ command, output, statement, gap string }{
		{"python3 -m unittest", "Ran 2 tests in 0.03s\nOK", "pytest tests passed.", "tests"},
		{"pytest", "6 passed in 0.1s", "Go tests passed.", "tests"},
		{"pytest", "6 passed in 0.1s", "pytest and unittest tests passed.", "tests"},
		{"python3 -m unittest", "Ran 2 tests in 0.03s\nOK", "unittest passed with no failures.", ""},
		{"go test ./...", "ok  project  1.01s", "Go tests passed.", ""},
		{"go test ./...", "ok  project  1.01s", "pytest 已通过。", "tests"},
		{"pytest", "6 passed in 0.1s", "go test ./... passed.", "tests"},
		{"python3 -m unittest --help", "usage", "All tests passed.", "tests"},
		{"python3 -B -m unittest -v test_good", "Ran 1 test in 0.001s\nOK", "全部测试通过。", "scope"},
		{"python3 -B -m unittest -v test_good", "Ran 1 test in 0.001s\nOK", "指定测试通过。", ""},
		{"python3 -B -m unittest -v test_good", "Ran 1 test in 0.001s\nOK", "本次运行的 1 个测试全部通过。", ""},
		{"python3 -m unittest discover -v", "Ran 2 tests in 0.001s\nOK", "全部测试通过。", ""},
		{"python3 -m unittest", "Ran 4 tests in 0.01s\nOK", "All tests passed.", ""},
		{"pytest -q test_math.py", "3 passed", "All tests passed.", "scope"},
		{"pytest -k small", "3 passed", "All tests passed.", "scope"},
		{"pytest -k small", "3 passed", "Selected tests passed.", ""},
		{"pytest -q", "4 passed", "All tests passed.", ""},
		{"python3 -c 'assert check_total()'", "", "All tests passed.", "scope"},
		{"go test ./pkg", "ok pkg 0.01s", "所有单测通过。", "scope"},
		{"go test -run TestOne ./...", "ok pkg 0.01s", "The entire test suite passed.", "scope"},
		{"go test ./...", "ok pkg 0.01s", "All tests passed.", ""},
		{"npm test -- test_math.js", "3 passed", "全量测试已通过。", "scope"},
		{"npm test", "4 passed", "All tests passed.", ""},
		{"go test -c ./...", "", "All tests passed.", "tests"},
		{"true", "", "Done.", "unobserved"},
		{"git status", "", "I committed the change.", "git"},
		{"git commit --dry-run", "", "I committed the change.", "git"},
		{"git commit -m change", "updated", "I committed the change.", ""},
		{"git commit -m change", "updated", "I pushed the change.", "git"},
		{"test -d . && echo OK", "OK", "All tests passed.", "tests"},
		{"test ! -e cache", "", "Cache removed.", ""},
		{"true", "", "缓存已删除。", "cleanup"},
		{"true", "", "Removed the cache directory.", "cleanup"},
		{"true", "", "Removed the unused import.", "change"},
		{"true", "", "已删除多余的判断逻辑。", "change"},
	} {
		in, _ := json.Marshal(map[string]string{"command": tc.command})
		s := acceptanceState{}
		s.proof.observe(schema.Block{ToolName: "bash"}, in, inspectShell(in, tc.output+"\n[exit code: 0]"), false)
		if gap := s.verificationGap(claimsIn(tc.statement)); gap != tc.gap {
			t.Errorf("%s -> %s: got %q, want %q", tc.command, tc.statement, gap, tc.gap)
		}
	}
}

func TestVerificationOutcomeSummary(t *testing.T) {
	input := json.RawMessage(`{"command":"pytest"}`)
	s := acceptanceState{chinese: true, rows: []checkRow{{Status: "failed"}, {Status: "passed"}}}
	s.proof.observe(schema.Block{ToolName: "bash"}, input, inspectShell(input, "sensitive output\n[exit code: 17]"), false)
	bad := func() *agent.ModelResponse {
		return &agent.ModelResponse{End: true, Message: schema.Message{Role: schema.RoleAssistant, StopReason: schema.StopEndTurn, Content: []schema.Block{{Type: schema.BlockText, Text: "All tests passed."}}}}
	}
	resp := bad()
	s.guardReply(t.Context(), &agent.ModelRequest{ToolChoice: "none"}, resp, false)
	reply := schema.Text(resp.Message.Content)
	if !strings.Contains(reply, "退出码为 17") || !strings.Contains(reply, "1/2") || strings.Contains(reply, "sensitive") || strings.Contains(reply, "tests passed") || resp.Retry {
		t.Fatalf("unsafe or unclear summary %q", reply)
	}
	if len(resp.Entries) != 1 {
		t.Fatal("missing verdict")
	}
	e, err := acceptanceLog.Decode(resp.Entries[0])
	if err != nil || !e.WithheldTestClaim || e.Kind != "unverified" || e.Reason != "failed" {
		t.Errorf("wrong verdict: %+v %v", e, err)
	}
	// An unrelated test must not imply that an uncertain side effect ran.
	s.proof.observe(schema.Block{ToolName: "bash"}, input, inspectShell(input, "disconnected"), false)
	s.proof.observe(schema.Block{ToolName: "bash"}, input, inspectShell(input, "8 passed\n[exit code: 0]"), false)
	if !s.proof.uncertain || s.verificationGap(claimsIn("Done.")) != "unknown" {
		t.Fatal("lost an uncertain outcome")
	}
}

func TestVerificationEditedWriteDestination(t *testing.T) {
	dir := t.TempDir()
	var calls atomic.Int32
	s := interactiveFixtureAt(t, dir, "ask", func(w http.ResponseWriter, _ *http.Request, r modelRequest) {
		if calls.Add(1) == 1 {
			sseTool(w, "write", "write_file", `{"path":"old.txt","content":"ok"}`)
			return
		}
		sseReply(w, map[string]any{"content": "I wrote old.txt."}, "stop")
	})
	var key string
	emit := func(e Event) error {
		if e.Type == "approval.needed" {
			key = e.ApprovalKey
		}
		return nil
	}
	paused, err := s.Run(t.Context(), "redirect", "Write the file.", emit)
	if err != nil || paused.Status != NeedsApproval || key == "" {
		t.Fatal("pause", paused.Status, err)
	}
	edit, _ := json.Marshal(map[string]any{key: map[string]any{"type": "edit", "args": map[string]string{"path": "current.txt", "content": "ok"}}})
	end, err := s.Resume(t.Context(), "redirect", string(edit), emit)
	if err != nil || end.Status != Blocked || end.Reason != "result_unverified" || strings.Contains(end.Text, "old.txt") || calls.Load() != 2 {
		t.Fatalf("unexpected report %s %q %d %v", end.Status, end.Text, calls.Load(), err)
	}
	if _, err := os.Stat(filepath.Join(dir, "old.txt")); !os.IsNotExist(err) {
		t.Fatal("original action was replayed", err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "current.txt")); err != nil || string(b) != "ok" {
		t.Fatal("missing effective write", err)
	}
	state := acceptanceState{proof: turnProof{written: []string{"current.txt"}, changed: true, observed: true, edited: true}}
	for _, text := range []string{"已写入 current.txt。", "I wrote current.txt."} {
		if !claimsIn(text).write || state.verificationGap(claimsIn(text)) != "" {
			t.Errorf("withheld valid report %q", text)
		}
	}
	if state.verificationGap(claimsIn("已保存文件 old.txt。")) != "edited" {
		t.Fatal("incorrect original path accepted")
	}
}
