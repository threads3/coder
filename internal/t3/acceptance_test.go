package t3

import (
	"bytes"
	"encoding/json"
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
	"github.com/threads3/threads3/policy"
	"github.com/threads3/threads3/schema"
)

const filePlan = `{"criteria":[{"goal":"Report has the correct total","method":"file"}]}`
const readReport = `{"path":"report.txt"}`
const evidenceOne = `{"checks":[{"id":1,"evidence":1,"match":"Total 17"}]}`

func TestAcceptanceRepairsBeforeDelivery(t *testing.T) {
	workdir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workdir, "report.txt"), []byte("Total 4\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var n atomic.Int32
	s := interactiveFixtureAt(t, workdir, "auto", func(w http.ResponseWriter, _ *http.Request, req modelRequest) {
		step := n.Add(1)
		hasPlan := false
		for _, offered := range req.Tools {
			hasPlan = hasPlan || offered.Function.Name == planAcceptance
		}
		if hasPlan != (step == 1 || step == 10) {
			t.Errorf("plan offer on call %d: %v", step, hasPlan)
		}
		switch step {
		case 1:
			sseTool(w, "plan", planAcceptance, filePlan)
		case 2:
			sseTool(w, "read", "read_file", readReport)
		case 3:
			sseTool(w, "check", checkAcceptance, evidenceOne)
		case 4:
			if strings.Contains(requestToolText(req), "All planned checks have current evidence") {
				t.Error("delivery suggested after a failed check")
			}
			if !bytes.Contains(req.Messages[len(req.Messages)-1].Content, []byte("failed")) {
				t.Errorf("missing failed check: %s", req.Messages[len(req.Messages)-1].Content)
			}
			sseReply(w, map[string]any{"content": "Premature answer"}, "stop")
		case 5:
			if !bytes.Contains(req.Messages[len(req.Messages)-1].Content, []byte("provisional")) {
				t.Error("missing correction")
			}
			sseTool(w, "fix", "write_file", `{"path":"report.txt","content":"Total 17\n"}`)
		case 6:
			sseTool(w, "check", checkAcceptance, evidenceOne)
		case 7:
			if !bytes.Contains(req.Messages[len(req.Messages)-1].Content, []byte("stale")) {
				t.Error("accepted a pre-edit result")
			}
			sseTool(w, "read", "read_file", readReport)
		case 8:
			sseTool(w, "check", checkAcceptance, `{"checks":[{"id":1,"evidence":2,"match":"Total 17"}]}`)
		case 9:
			last := string(req.Messages[len(req.Messages)-1].Content)
			if !strings.Contains(last, "deliver now") || !strings.Contains(last, "invalidates these checks") || !strings.Contains(last, "git_status") {
				t.Error("missing delivery guidance in successful comparison result")
			}
			sseReply(w, map[string]any{"content": "Corrected and verified"}, "stop")
		case 10:
			sseReply(w, map[string]any{"content": "Next question"}, "stop")
		default:
			t.Error("unexpected loop")
			sseReply(w, map[string]any{"content": "stop"}, "stop")
		}
	})
	result, err := s.Run(t.Context(), "report", "Verify the report", func(Event) error { return nil })
	if err != nil || result.Status != Completed || result.Text != "Corrected and verified" {
		t.Fatalf("run: %+v %v", result, err)
	}
	entries, err := s.a.Entries(t.Context(), "report")
	if err != nil {
		t.Fatal(err)
	}
	p, err := projectAcceptance(entries)
	if err != nil || p.retries != 1 || len(p.rows) != 1 || p.rows[0].Status != "passed" || len(p.evidence) != 2 || p.rows[0].Receipts[0].Entry != p.evidence[1].entry {
		t.Fatalf("projection: %+v %v", p, err)
	}
	next, err := s.Run(t.Context(), "report", "Summarize only", func(Event) error { return nil })
	if err != nil || next.Status != Completed || n.Load() != 10 {
		t.Fatalf("next run: %+v %v", next, err)
	}
	entries, err = s.a.Entries(t.Context(), "report")
	if err != nil {
		t.Fatal(err)
	}
	if p, err = projectAcceptance(entries); err != nil || len(p.rows) != 0 || len(p.evidence) != 0 || p.retries != 0 {
		t.Fatalf("inherited stale checks %+v %v", p, err)
	}
}

func TestAcceptanceBoundedAndHonest(t *testing.T) {
	for _, test := range []struct {
		name    string
		blocked bool
		want    int32
	}{
		{"unfinished", false, 3}, {"unavailable", true, 3},
	} {
		t.Run(test.name, func(t *testing.T) {
			var n atomic.Int32
			s := interactiveFixture(t, func(w http.ResponseWriter, _ *http.Request, req modelRequest) {
				if strings.Contains(requestToolText(req), "All planned checks have current evidence") {
					t.Error("missing or blocked evidence cannot trigger a successful handoff")
				}
				switch i := n.Add(1); {
				case i == 1:
					sseTool(w, "plan", planAcceptance, filePlan)
				case i == 2 && test.blocked:
					sseTool(w, "record", checkAcceptance, `{"checks":[{"id":1,"blocked":"Missing input"}]}`)
				default:
					sseReply(w, map[string]any{"content": "No further action"}, "stop")
				}
			})
			got, err := s.Run(t.Context(), "blocked", "Check a report", func(Event) error { return nil })
			if err != nil || got.Status != Blocked || got.Reason != "acceptance_incomplete" || n.Load() != test.want {
				t.Fatalf("%+v %v calls %d", got, err, n.Load())
			}
		})
	}
}

func TestAcceptanceShellAndProvenance(t *testing.T) {
	for _, test := range []struct {
		name, command, output, source string
		isError                       bool
		changed                       []string
		status                        string
	}{
		{"test", "node check.js", "9 passed\n[exit code: 0]", "", false, []string{"call"}, "passed"},
		{"nonzero", "node check.js", "9 passed\n[exit code: 0]\n[exit code: 1]", "", false, nil, "failed"},
		{"no exit", "node check.js", "9 passed", "", false, nil, "failed"},
		{"substring", "node check.js", "19 passed\n[exit code: 0]", "", false, nil, "failed"},
		{"masked by pipeline", "node check.js | tail", "9 passed\n[exit code: 0]", "", false, nil, "failed"},
		{"masked by later success", "node check.js; echo '9 passed'", "9 passed\n[exit code: 0]", "", false, nil, "failed"},
		{"chain", "node check.js && node second.js && git status", "9 passed\n[exit code: 0]", "", false, nil, "passed"},
		{"fail fast", "set -e\nnode check.js\nnode second.js", "9 passed\n[exit code: 0]", "", false, nil, "passed"},
		{"create then run", "cat > check.py <<'PY'\nassert result\nPY\npython3 check.py", "9 passed\n[exit code: 0]", "", false, nil, "passed"},
		{"print only", "python3 -c 'print(1)'", "9 passed\n[exit code: 0]", "", false, nil, "failed"},
		{"claim", "echo '9 passed'", "9 passed\n[exit code: 0]", "", false, nil, "failed"},
		{"masked", "node check.js; echo $?", "9 passed\n[exit code: 0]", "", false, nil, "failed"},
		{"earlier failure", "node check.js; git status", "9 passed\nAssertionError: broken\n[exit code: 0]", "", false, nil, "failed"},
		{"error", "node check.js", "9 passed\n[exit code: 0]", "", true, nil, "failed"},
		{"operator note", "node check.js", "9 passed\n[exit code: 0]", "deep.approval.respond", false, nil, "blocked"},
		{"denied", "node check.js", "tool call denied by policy: bash", "", true, nil, "blocked"},
		{"batch", "node check.js", "9 passed\n[exit code: 0]", "", false, []string{"write", "call"}, "stale"},
	} {
		t.Run(test.name, func(t *testing.T) {
			raw, _ := json.Marshal(map[string]string{"command": test.command})
			s := acceptanceState{rows: []checkRow{{criterion: criterion{Goal: "Tests pass", Method: "test"}, Status: "pending"}}, calls: []schema.Block{{Type: schema.BlockToolUse, ToolName: "bash", ToolCallID: "call", Input: raw}}, changes: test.changed}
			s.results("entry", []schema.Block{{Type: schema.BlockToolResult, ToolName: "bash", ToolCallID: "call", Source: test.source, IsError: test.isError, Content: []schema.Block{{Type: schema.BlockText, Text: test.output}}}})
			if err := s.evaluate([]assertion{{ID: 1, Evidence: 1, Match: "9 passed"}}); err != nil || s.rows[0].Status != test.status {
				t.Fatalf("result: %+v %v", s, err)
			}
		})
	}
}

func TestAcceptancePageAssertions(t *testing.T) {
	raw := `{"ok":true,"width":1024,"initial":{"scrollWidth":1024},"observations":[{"step":1,"action":"resize","viewportWidth":360,"scrollWidth":360},{"step":2,"action":"inspect","viewportWidth":360,"scrollWidth":360,"matches":2,"text":"Alice\nBob"},{"step":3,"action":"download","viewportWidth":360,"scrollWidth":360,"download":{"count":1,"bytes":90,"utf8_bom":true,"sample":"name,total\nAlice,17"}}]}`
	two, zero := 2, 0
	s := acceptanceState{rows: []checkRow{{criterion: criterion{Goal: "Mobile export", Method: "page"}, Status: "pending"}}, evidence: []observation{{entry: "abc", call: "q1", method: "page", text: raw}}}
	checks := []assertion{{ID: 1, Evidence: 1, Step: 2, Count: &two, Match: "Bob", Width: 360}, {ID: 1, Evidence: 1, Step: 3, Match: "Alice,17", BOM: true}}
	if err := s.evaluate(checks); err != nil || s.rows[0].Status != "passed" || len(s.rows[0].Receipts) != 2 {
		t.Fatalf("assertions: %+v %v", s, err)
	}
	for _, a := range []assertion{{Step: 2, Count: &zero}, {Step: 3, Match: "Alice,18"}, {Width: 640}, {Step: 1, Match: "Bob"}, {Step: 2, BOM: true}, {Step: 0}, {Step: 3, Count: &two}} {
		a.ID, a.Evidence = 1, 1
		if err := s.evaluate([]assertion{a, checks[0]}); err != nil || s.rows[0].Status != "failed" {
			t.Fatalf("passed invalid %+v: %+v %v", a, s, err)
		}
	}
	for _, data := range []string{strings.Replace(raw, "true", "false", 1), strings.Replace(raw, `"scrollWidth":360`, `"scrollWidth":900`, 1), strings.Replace(raw, `"count":1`, `"count":2`, 1)} {
		s.evidence[0].text = data
		if err := s.evaluate(checks); err != nil || s.rows[0].Status != "failed" {
			t.Errorf("false positive %s", data)
		}
	}
}

func TestAcceptanceStopConditions(t *testing.T) {
	req := &agent.ModelRequest{Tools: []model.ToolDef{{Name: checkAcceptance}}}
	resp := &agent.ModelResponse{Message: schema.Message{StopReason: schema.StopEndTurn}, End: true}
	s := acceptanceState{rows: []checkRow{{Status: "failed"}}}
	if !s.shouldRetry(req, resp) {
		t.Fatal("no retry for failed checks")
	}
	for _, stop := range []string{schema.StopMaxTokens, schema.StopRefusal, schema.StopToolUse} {
		resp.Message.StopReason = stop
		if s.shouldRetry(req, resp) {
			t.Errorf("retried %s", stop)
		}
	}
	resp.Message.StopReason = schema.StopEndTurn
	for _, state := range []acceptanceState{{rows: s.rows, retries: 2}, {rows: s.rows, retrying: true}, {rows: s.rows, declined: true}, {}, {rows: []checkRow{{Status: "blocked"}}}} {
		if state.shouldRetry(req, resp) {
			t.Error("unsafe retry")
		}
	}
	req.ToolChoice = "none"
	if s.shouldRetry(req, resp) {
		t.Error("retried the wrap-up")
	}
	if _, err := projectAcceptance([]log.Entry{{Type: acceptanceLog.Name(), Data: json.RawMessage("not json")}}); err == nil {
		t.Error("ignored malformed log")
	}
}

func TestAcceptanceVerifiesPageBytesAcrossShell(t *testing.T) {
	dir := t.TempDir()
	const markup = "<p>Test</p>"
	name := filepath.Join(dir, "index.html")
	if err := os.WriteFile(name, []byte(markup), 0600); err != nil {
		t.Fatal(err)
	}
	obs := observation{entry: "r", call: "browser", method: "page", problem: "changed", text: `{"ok":true,"width":360,"initial":{"scrollWidth":360}}`, digests: map[string]string{"index.html": digestOf([]byte(markup))}}
	verify := func(f workspaceFiles, want string) {
		t.Helper()
		s := acceptanceState{retired: 1, rows: []checkRow{{criterion: criterion{Goal: "Download is usable", Method: "test"}}}, evidence: []observation{obs, {entry: "t", call: "suite", method: "test", text: "All tests passed"}}, verifyPage: f.pageVerifier(t.Context())}
		if err := s.evaluate([]assertion{{ID: 1, Match: "All tests passed"}, {ID: 1, Width: 360, Evidence: 1}}); err != nil || s.rows[0].Status != want || len(s.rows[0].Receipts) != 2 {
			t.Fatalf("comparison: %+v %v", s, err)
		}
	}
	base := workspaceFiles{workdir: dir}
	verify(base, "passed")
	verify(workspaceFiles{workdir: dir, hidden: []string{name}}, "stale")
	verify(workspaceFiles{workdir: dir, rules: []policy.Rule{{Tool: "read_file", Decision: policy.DecisionDeny}}}, "stale")
	if err := os.WriteFile(name, []byte("<p>Fail</p>"), 0600); err != nil {
		t.Fatal(err)
	}
	verify(base, "stale")
}

func TestAcceptancePlanningCheckpointBeforeAction(t *testing.T) {
	dir := t.TempDir()
	var n atomic.Int32
	s := interactiveFixtureAt(t, dir, "auto", func(w http.ResponseWriter, _ *http.Request, r modelRequest) {
		switch n.Add(1) {
		case 1, 2:
			sseTool(w, "same", "read_file", readReport)
		case 3:
			if len(r.Tools) != 1 {
				t.Errorf("checkpoint advertised %d tools", len(r.Tools))
			}
			sseTool(w, "bypass", "write_file", `{"path":"should-not-run.txt","content":"bad"}`)
		case 4:
			if !strings.Contains(requestToolText(r), "did not run") {
				t.Error("provider was not told that the action did not run")
			}
			sseTool(w, "plan", planAcceptance, filePlan)
		case 5:
			sseTool(w, "same", "read_file", readReport)
		case 6:
			sseTool(w, "verify", checkAcceptance, `{"checks":[{"id":1,"match":"Total 17"}]}`)
		default:
			sseReply(w, map[string]any{"content": "Checked"}, "stop")
		}
	})
	if err := os.WriteFile(filepath.Join(dir, "report.txt"), []byte("Total 17\n"), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := s.Run(t.Context(), "one", "Verify documents", func(Event) error { return nil })
	if err != nil || got.Status != Completed || n.Load() != 7 {
		t.Fatalf("checkpoint: %+v %v %d", got, err, n.Load())
	}
	if _, err := os.Stat(filepath.Join(dir, "should-not-run.txt")); !os.IsNotExist(err) {
		t.Fatalf("unadvertised action executed: %v", err)
	}
}

func TestAcceptanceNoSubstitutionOrCollateralLoss(t *testing.T) {
	s := acceptanceState{rows: []checkRow{{criterion: criterion{Goal: "First", Method: "test"}}, {criterion: criterion{Goal: "Second", Method: "page"}}}, evidence: []observation{{entry: "r", call: "c", method: "test", text: "ok 7"}}}
	if err := s.evaluate([]assertion{{ID: 1, Match: "ok 7"}, {ID: 2, Evidence: 9, Width: 360}}); err != nil || s.rows[0].Status != "passed" || s.rows[1].Status != "failed" {
		t.Fatalf("isolated comparison: %+v %v", s, err)
	}
	if err := s.evaluate([]assertion{{ID: 2, Evidence: 1, Match: "ok 7"}}); err != nil || s.rows[1].Status != "failed" {
		t.Error("shell text cannot verify browser behavior")
	}
	if err := s.evaluate([]assertion{{ID: 1, Blocked: "explanation"}, {ID: 1, Evidence: 1, Match: "ok 7"}}); err == nil || s.rows[0].Status != "passed" {
		t.Error("accepted contradictory check or lost state on error")
	}
	first := schema.Block{Type: schema.BlockToolResult, ToolName: "bash", ToolCallID: "c", Content: []schema.Block{{Type: schema.BlockText, Text: "ok 7"}}}
	original := []schema.Message{{Role: schema.RoleUser, Content: []schema.Block{first}}}
	labeled := s.labelEvidence(original)
	if len(original[0].Content[0].Content) != 1 || !strings.Contains(schema.Text(labeled[0].Content[0].Content), "evidence:1") {
		t.Fatalf("request-only labels: %+v", labeled)
	}
}

func TestAcceptanceDownloadMustMatchAllBytes(t *testing.T) {
	dir := t.TempDir()
	const name = "明细.csv"
	want := []byte("\xef\xbb\xbfID,Amount\r\n0001,12\r\n0002,25\r\n")
	write := func(data []byte) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(want)
	const html = "<button>Export</button>"
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte(html), 0600); err != nil {
		t.Fatal(err)
	}
	obs := observation{method: "page", entry: "browser-result", call: "a",
		digests: map[string]string{"index.html": digestOf([]byte(html))},
		text:    `{"ok":true,"width":360,"initial":{"scrollWidth":360},"observations":[{"step":1,"action":"download","viewportWidth":360,"scrollWidth":360,"download":{"count":1,"bytes":32,"utf8_bom":true,"sample":"ID,Amount","sha256":"` + digestOf(want) + `"}}]}`}
	files := workspaceFiles{workdir: dir}
	check := func(f workspaceFiles, path, expected string) {
		t.Helper()
		s := acceptanceState{rows: []checkRow{{criterion: criterion{Goal: "Export", Method: "page"}}}, evidence: []observation{obs}, verifyPage: f.pageVerifier(t.Context())}
		if err := s.evaluate([]assertion{{ID: 1, Step: 1, Width: 360}, {ID: 1, Step: 1, BOM: true, ExactFile: path}}); err != nil || s.rows[0].Status != expected || s.rows[0].Receipts[0].Status != "passed" {
			t.Fatalf("result for %q: %+v %v", path, s.rows, err)
		}
	}
	check(files, name, "passed")
	for _, path := range []string{"../明细.csv", ".secret.csv", "index.html", "missing.csv"} {
		check(files, path, "failed")
	}
	check(workspaceFiles{workdir: dir, hidden: []string{filepath.Join(dir, name)}}, name, "failed")
	for _, changed := range [][]byte{want[3:], bytes.ReplaceAll(want, []byte("\r\n"), []byte("\n")), bytes.ReplaceAll(want, []byte("25"), []byte("26"))} {
		write(changed)
		check(files, name, "failed")
	}
}

func TestAcceptanceRetryCannotDropFailedComparison(t *testing.T) {
	raw := `{"ok":true,"width":360,"initial":{"scrollWidth":360},"observations":[{"step":1,"action":"inspect","viewportWidth":360,"scrollWidth":360,"matches":1,"text":"1 booking"}]}`
	s := acceptanceState{rows: []checkRow{{criterion: criterion{Goal: "Mobile booking", Method: "page"}}}, evidence: []observation{{method: "page", entry: "first", call: "a", text: raw}}}
	layout := assertion{ID: 1, Width: 360, Step: 1}
	value := assertion{ID: 1, Step: 1, Match: "2 bookings"}
	expect := func(reason string, a ...assertion) {
		t.Helper()
		if err := s.evaluate(a); err != nil || s.rows[0].Reason != reason || (s.rows[0].Status == "passed") != (reason == "") {
			t.Fatalf("expected %q: %+v %v", reason, s.rows, err)
		}
	}
	expect("match", layout, value)
	expect("partial", layout)
	expect("partial", layout)
	value.Match = "1 booking"
	expect("", layout, value)
	expect("partial", value)
	expect("", value, layout)
}

func TestAcceptanceDoesNotInterruptSupervision(t *testing.T) {
	s := acceptanceState{batches: 2, calls: []schema.Block{{Type: schema.BlockToolUse, ToolName: "bash", ToolCallID: "start", Input: json.RawMessage(`{"command":"sleep 1","run_in_background":true}`)}}}
	s.results("entry", []schema.Block{{Type: schema.BlockToolResult, ToolName: "bash", ToolCallID: "start"}})
	req := &agent.ModelRequest{Tools: []model.ToolDef{{Name: planAcceptance}, {Name: "kill_process"}}}
	if s.offerPlan(req) != req {
		t.Fatal("planner hid controls of a running process")
	}
}

func TestAcceptanceAcrossApproval(t *testing.T) {
	for _, decision := range []string{"approve", "reject"} {
		t.Run(decision, func(t *testing.T) {
			dir := t.TempDir()
			var n atomic.Int32
			s := interactiveFixtureAt(t, dir, "ask", func(w http.ResponseWriter, _ *http.Request, _ modelRequest) {
				switch n.Add(1) {
				case 1:
					sseTool(w, "plan", planAcceptance, filePlan)
				case 2:
					sseTool(w, "write", "write_file", `{"path":"report.txt","content":"Total 17\n"}`)
				case 3:
					if decision == "reject" {
						sseReply(w, map[string]any{"content": "Stopped at request"}, "stop")
						return
					}
					sseTool(w, "read", "read_file", readReport)
				case 4:
					sseTool(w, "verify", checkAcceptance, evidenceOne)
				default:
					sseReply(w, map[string]any{"content": "Done"}, "stop")
				}
			})
			key := ""
			paused, err := s.Run(t.Context(), "approval", "Check my report", func(e Event) error {
				if e.Type == "approval.needed" && e.ToolName == "write_file" {
					key = e.ApprovalKey
				}
				return nil
			})
			if err != nil || paused.Status != NeedsApproval || key == "" || n.Load() != 2 {
				t.Fatalf("pause: %+v %v, calls=%d", paused, err, n.Load())
			}
			answers, _ := json.Marshal(map[string]any{key: map[string]string{"type": decision}})
			got, err := s.Resume(t.Context(), "approval", string(answers), func(Event) error { return nil })
			if err != nil {
				t.Fatal(err)
			}
			_, statErr := os.Stat(filepath.Join(dir, "report.txt"))
			if decision == "reject" {
				if !os.IsNotExist(statErr) || got.Status != Blocked || got.Reason != "acceptance_incomplete" || n.Load() != 3 {
					t.Fatalf("retried after rejection: %+v %v, calls=%d", got, statErr, n.Load())
				}
			} else if statErr != nil || got.Status != Completed || n.Load() != 5 {
				t.Fatalf("resume: %+v %v, calls=%d", got, statErr, n.Load())
			}
		})
	}
}

func TestAcceptanceEnforcesPlannedDownloadAndWidth(t *testing.T) {
	// The first download is a filtered subset. The full export must also
	// match the independent CSV even when only an inspect step is asserted.
	const name = "detail.csv"
	good := digestOf([]byte("ID\r\n001\r\n"))
	bad := digestOf([]byte("ID\r\n002\r\n"))
	raw := `{"ok":true,"width":360,"initial":{"scrollWidth":360},"observations":[{"step":1,"action":"inspect","viewportWidth":360,"scrollWidth":360,"matches":1,"text":"Export"},{"step":2,"action":"download","viewportWidth":360,"scrollWidth":360,"download":{"count":1,"bytes":8,"sample":"id","sha256":"` + bad + `"}},{"step":3,"action":"download","viewportWidth":360,"scrollWidth":360,"download":{"count":1,"bytes":8,"sample":"id","sha256":"` + good + `"}}]}`
	plan := criterion{Goal: "Export on phone", Method: "page", Width: 360, ExportFile: name}
	verify := func(want map[string]string) bool {
		return len(want) == 1 && (want[name] == good || want["index.html"] == "same")
	}
	run := func(c criterion, text string, a assertion, want string) checkRow {
		t.Helper()
		ev := observation{method: "page", text: text, call: "c", entry: "e", digests: map[string]string{"index.html": "same"}}
		s := acceptanceState{rows: []checkRow{{criterion: c}}, evidence: []observation{ev}, verifyPage: verify}
		if err := s.evaluate([]assertion{a}); err != nil || s.rows[0].Reason != want || (s.rows[0].Status == "passed") != (want == "") {
			t.Fatalf("want %q got %+v %v", want, s.rows, err)
		}
		return s.rows[0]
	}
	button := assertion{ID: 1, Step: 1, Match: "Export"}
	got := run(plan, raw, button, "")
	if len(got.Receipts) != 3 || got.Receipts[1].Width != 360 || got.Receipts[2].Step != 3 || got.Receipts[2].ExactFile != name {
		t.Fatalf("missing proof: %+v", got)
	}
	run(plan, raw, assertion{ID: 1}, "")
	run(plan, strings.ReplaceAll(raw, good, bad), button, "different_file")
	run(plan, strings.ReplaceAll(raw, `"download"`, `"click"`), button, "download_required")
	run(plan, strings.Replace(raw, `"scrollWidth":360`, `"scrollWidth":400`, 1), button, "overflow")
	plan.Width = 390
	run(plan, raw, button, "width")
	plan.Width, plan.ExportFile, plan.Download = 0, "", true
	run(plan, raw, button, "download_required")
	run(plan, raw, assertion{ID: 1, Step: 3, Width: 360}, "download_required")
	run(plan, raw, assertion{ID: 1, Step: 2, Match: "id"}, "")
	bom := strings.ReplaceAll(raw, `"sample":"id"`, `"sample":"id","utf8_bom":true`)
	run(plan, bom, assertion{ID: 1, Step: 2, BOM: true}, "")
	plan.ExportScope = "Rows selected in the app. No separate saved CSV."
	run(plan, bom, assertion{ID: 1, Step: 2, BOM: true}, "download_required")
	run(plan, bom, assertion{ID: 1, Step: 2, BOM: true, Match: "id"}, "")
	run(plan, bom, assertion{ID: 1, Step: 3, ExactFile: name}, "")
	for _, bad := range []string{"../x.csv", "/x.csv", "file.txt", ".hidden.csv", "x\n.csv"} {
		if csvName(bad) {
			t.Errorf("invalid comparison file name: %q", bad)
		}
	}
}

func TestAcceptanceLargeComparisonRemainsBounded(t *testing.T) {
	s := acceptanceState{rows: []checkRow{{criterion: criterion{Goal: "Multi-step task", Method: "test"}}}, evidence: []observation{{method: "test", text: "All passed"}}}
	checks := make([]assertion, 65)
	for i := range checks {
		checks[i] = assertion{ID: 1, Match: "All passed"}
	}
	for _, n := range []int{37, 64} {
		if err := s.evaluate(checks[:n]); err != nil || s.rows[0].Status != "passed" || len(s.rows[0].Receipts) != n {
			t.Fatalf("batch of %d: %v", n, err)
		}
	}
	if err := s.evaluate(checks); err == nil || len(s.rows[0].Receipts) != 64 {
		t.Fatal("accepted oversized comparison or replaced a prior valid check")
	}
}

func TestAcceptanceRecordsImmediateDownloadEvidence(t *testing.T) {
	dir := t.TempDir()
	const file = "items.csv"
	raw := []byte("one,two\r\n")
	if err := os.WriteFile(filepath.Join(dir, file), raw, 0600); err != nil {
		t.Fatal(err)
	}
	obs := observation{method: "page", text: `{"ok":true,"observations":[{"step":1,"action":"download","download":{"count":1,"bytes":9,"sha256":"` + digestOf(raw) + `"}}]}`}
	page, ok := obs.pageResult()
	if !ok {
		t.Fatal("bad page fixture")
	}
	rows := []checkRow{{criterion: criterion{Method: "page", ExportFile: file}, Status: "pending"}}
	f := workspaceFiles{workdir: dir}
	obs.comparisons = f.compareDownloads(t.Context(), rows, page)
	if len(obs.comparisons) != 1 || obs.comparisons[0].Status != "matched" || obs.comparisons[0].Step != 1 || rows[0].Status != "pending" {
		t.Fatalf("subcheck changed the verdict or missing proof: %+v %+v", rows, obs.comparisons)
	}
	obs.call = "run"
	s := acceptanceState{rows: rows, evidence: []observation{obs}}
	m := s.labelEvidence([]schema.Message{{Role: schema.RoleUser, Content: []schema.Block{{Type: schema.BlockToolResult, ToolCallID: "run", ToolName: "check_page", Content: []schema.Block{{Type: schema.BlockText, Text: obs.text}}}}}})
	if !strings.Contains(schema.Text(m[0].Content[0].Content), "step 1 matched") {
		t.Fatal("agent did not receive measured match")
	}
	f.hidden = []string{filepath.Join(dir, file)}
	if got := f.compareDownloads(t.Context(), rows, page); len(got) != 1 || got[0].Status != "unavailable" {
		t.Fatal("read hidden file")
	}
	f.hidden = nil
	f.rules = []policy.Rule{{Tool: checkAcceptance, Decision: policy.DecisionAsk}}
	if f.compareDownloads(t.Context(), rows, page) != nil {
		t.Fatal("automatic comparison bypassed approval")
	}
	f.rules = nil
	if err := os.WriteFile(filepath.Join(dir, file), []byte("one,six\r\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if got := f.compareDownloads(t.Context(), rows, page); len(got) != 1 || got[0].Status != "no_match" {
		t.Fatal("old comparison reused")
	}
}

func TestAcceptanceDisabledForPlanModeDenyOrTinyBudget(t *testing.T) {
	for _, tc := range []struct {
		name, mode, policy string
		turns              int
	}{
		{"plan", "plan", "", 0}, {"deny", "auto", `{"version":1,"tool_rules":[{"tool":"check_acceptance","decision":"deny"}]}`, 0}, {"tiny", "auto", "", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := safetyFixture(t, t.TempDir(), json.RawMessage(tc.policy), tc.mode, func(w http.ResponseWriter, _ *http.Request, req modelRequest) {
				for _, def := range req.Tools {
					if name := def.Function.Name; name == planAcceptance || name == checkAcceptance {
						t.Errorf("offered %s", name)
					}
				}
				if strings.Contains(requestSystemText(req), "use plan_acceptance once") {
					t.Error("offered disabled workflow")
				}
				sseReply(w, map[string]any{"content": "Answer"}, "stop")
			})
			if tc.turns > 0 {
				s.cfg.Budget = Budget{MaxTurns: tc.turns}
				if _, err := s.rebuild(s.model); err != nil {
					t.Fatal(err)
				}
			}
			if got, err := s.Run(t.Context(), "read", "Summarize", func(Event) error { return nil }); err != nil || got.Status != Completed {
				t.Fatalf("reply: %+v %v", got, err)
			}
		})
	}
}

func TestAcceptanceLeavesFinalBudgetWrapUpAlone(t *testing.T) {
	var n atomic.Int32
	s := interactiveFixture(t, func(w http.ResponseWriter, _ *http.Request, r modelRequest) {
		switch n.Add(1) {
		case 1:
			sseTool(w, "plan", planAcceptance, filePlan)
		case 2, 3:
			sseTool(w, "read", "read_file", readReport)
		default:
			if len(r.Tools) != 0 || !strings.Contains(requestSystemText(r), "Acceptance is incomplete") {
				t.Error("wrap-up should disclose unfinished checks without tools")
			}
			sseReply(w, map[string]any{"content": "Unverified"}, "stop")
		}
	})
	s.cfg.Budget = Budget{MaxTurns: 3}
	if _, err := s.rebuild(s.model); err != nil {
		t.Fatal(err)
	}
	got, err := s.Run(t.Context(), "turns", "Verify report", func(Event) error { return nil })
	if err != nil || got.Reason != "budget_exhausted:turns" || got.Status != Blocked || n.Load() != 4 {
		t.Fatalf("budget: %+v %v, calls=%d", got, err, n.Load())
	}
}

func TestAcceptancePrioritizeRetestAfterAMismatch(t *testing.T) {
	s := acceptanceState{
		rows:     []checkRow{{criterion: criterion{Goal: "Report", Method: "page", ExportFile: "results.csv"}, Status: "pending"}},
		evidence: []observation{{method: "page", comparisons: []downloadComparison{{ID: 1, Status: "no_match"}}}, {method: "test"}},
		retired:  1,
	}
	req := &agent.ModelRequest{Tools: []model.ToolDef{{Name: "check_page"}, {Name: checkAcceptance}}}
	if !s.previousPageOnly() || !strings.Contains(s.verificationHint(req), "saved version") {
		t.Fatal("missing post-change check")
	}
	req.ToolChoice = "none"
	if s.verificationHint(req) != "" {
		t.Error("suggested a tool during forced wrap-up")
	}
	req.ToolChoice = ""
	s.declined = true
	if s.verificationHint(req) != "" {
		t.Error("asked to repeat a declined action")
	}
	s.declined = false
	s.evidence = append(s.evidence, observation{method: "page"})
	if s.previousPageOnly() {
		t.Error("missed the new observation")
	}
}

func TestAcceptanceReserveTimeForRetest(t *testing.T) {
	s := acceptanceState{
		rows:     []checkRow{{criterion: criterion{Goal: "Report", Method: "page"}, Status: "pending"}},
		evidence: []observation{{method: "page", problem: "concurrent"}, {method: "test"}},
	}
	req := &agent.ModelRequest{Tools: []model.ToolDef{{Name: "check_page"}, {Name: checkAcceptance}}}
	limits := Budget{MaxTurns: 20, MaxInputTokens: 400000}
	usage := deep.BudgetUsage{Turns: 9, InputTokens: 210000}
	if hint := s.finishHint(req, limits, usage); !strings.Contains(hint, "final version") || !strings.Contains(hint, "E1=page(concurrent)") {
		t.Errorf("no reminder to rerun after a shared batch: %s", hint)
	}
	s.retired = 2
	s.evidence = append(s.evidence, observation{method: "page"})
	if hint := s.finishHint(req, limits, usage); strings.Contains(hint, "final version") || !strings.Contains(hint, "E3=page") {
		t.Errorf("wrong evidence after retest: %s", hint)
	}
	if s.finishHint(req, limits, deep.BudgetUsage{Turns: 2}) != "" || s.finishHint(req, Budget{}, usage) != "" {
		t.Error("premature reminder")
	}
	s.declined = true
	if s.finishHint(req, limits, usage) != "" {
		t.Error("retry after a denial")
	}
	s.declined = false
	req.ToolChoice = "none"
	if s.finishHint(req, limits, usage) != "" {
		t.Error("asked for actions in wrap-up")
	}
}

func TestAcceptanceRetryAfterMixedShellCheck(t *testing.T) {
	const validate = `python3 "$TMPDIR/verify.py"`
	const output = "rows checked"
	if !testCommand(validate, output) || testCommand(validate+`; echo "exit=$?"`, output) {
		t.Fatal("validation must propagate its own exit status")
	}
	s := acceptanceState{evidence: []observation{{call: "c", method: "test", problem: "no_test"}}}
	result := schema.Block{Type: schema.BlockToolResult, ToolName: "bash", ToolCallID: "c"}
	messages := s.labelEvidence([]schema.Message{{Role: schema.RoleUser, Content: []schema.Block{result}}})
	note := schema.Text(messages[0].Content[0].Content)
	for _, want := range []string{"Cannot pass: no_test", "existing validator", "trailing commands", "Do not repeat generation"} {
		if !strings.Contains(note, want) {
			t.Errorf("missing retry guidance %q in %q", want, note)
		}
	}
}

func testCommand(command, output string) bool {
	return inspectCommand(command, output).checked
}

func TestAcceptanceSavedTestStatus(t *testing.T) {
	for _, tc := range []struct {
		cmd string
		ok  bool
	}{
		{"python3 - <<'PY'\nassert check_rows()\nprint('rows checked')\nPY\n", true},
		{`python3 check.py; rc=$?; exit "$rc"`, true},
		{`node --test x.mjs; result="$?"; exit ${result}`, true},
		{"cat > \"$TMPDIR/check.py\" <<'PY'\nassert ok\nPY\n" + `python3 "$TMPDIR/check.py"; rc=$?; rm -f "${TMPDIR:-/tmp}/check.py"; exit $rc`, true},
		{`python3 check.py; rc=$?; rm -f /tmp/_check.py; exit "$rc"`, true},
		{`python3 check.py; rc=$?; rm -f report.csv; exit $rc`, false},
		{`python3 check.py; rc=$?; rm -f "/tmp/$(echo x)"; exit $rc`, false},
		{`python3 check.py; rc=$?; rc=0; exit $rc`, false},
		{`python3 check.py; rc=$?; exit $status`, false},
		{`python3 check.py; rc=$?; rm -f /tmp/test.py; exit 0`, false},
		{`python3 check.py; rc=$?; echo ok; exit $rc`, false},
		{`python3 check.py; ls; rc=$?; exit $rc`, false},
		{`python3 check.py | tail; rc=$?; exit $rc`, false},
		{`python3 check.py; rc=$?; exit $rc &`, false},
		{`echo success; rc=$?; exit $rc`, false},
	} {
		if got := testCommand(tc.cmd, "OK"); got != tc.ok {
			t.Errorf("testCommand(%q) = %v, want %v", tc.cmd, got, tc.ok)
		}
	}
}

func TestAcceptanceMalformedPlanKeepsCheckpoint(t *testing.T) {
	var n atomic.Int32
	s := interactiveFixture(t, func(w http.ResponseWriter, _ *http.Request, req modelRequest) {
		switch n.Add(1) {
		case 1:
			sseTool(w, "plan", planAcceptance, `{"criteria":[]}`)
		case 2:
			sseTool(w, "list", "list_dir", `{"path":"."}`)
		case 3:
			if len(req.Tools) != 1 || req.Tools[0].Function.Name != planAcceptance {
				t.Error("invalid planning attempt suppressed the early checkpoint")
			}
			sseTool(w, "retry", planAcceptance, filePlan)
		case 4:
			if len(req.Tools) < 2 {
				t.Error("ordinary tools were not restored")
			}
			sseTool(w, "gap", checkAcceptance, `{"checks":[{"id":1,"blocked":"Need the source"}]}`)
		default:
			sseReply(w, map[string]any{"content": "Missing source"}, "stop")
		}
	})
	got, err := s.Run(t.Context(), "plan-retry", "Verify the supplied report", func(Event) error { return nil })
	if err != nil || got.Reason != "acceptance_incomplete" || n.Load() != 5 {
		t.Fatalf("plan retry: %+v %v calls=%d", got, err, n.Load())
	}
}

func TestAcceptanceMatchedLines(t *testing.T) {
	s := acceptanceState{
		rows:     []checkRow{{criterion: criterion{Method: "test"}}, {criterion: criterion{Method: "file"}}},
		evidence: []observation{{method: "test", text: "setup\n3 checks passed\ncleanup"}, {method: "file", text: "48\tHeading\n49\tMonthly total 44"}},
	}
	if err := s.evaluate([]assertion{{ID: 1, Match: "3 checks passed"}, {ID: 2, Match: "total 44"}}); err != nil {
		t.Fatal(err)
	}
	for _, row := range s.rows {
		if row.Status != "passed" || len(row.Receipts) != 1 || row.Receipts[0].Line != 2 {
			t.Errorf("matched line: %+v", row)
		}
	}
}

func TestAcceptanceReserveTheFinalComparison(t *testing.T) {
	s := acceptanceState{
		rows: []checkRow{
			{criterion: criterion{Goal: "Amounts", Method: "test"}, Status: "pending"},
			{criterion: criterion{Goal: "Download", Method: "page"}, Status: "pending"},
		},
		evidence: []observation{{method: "test"}, {method: "page"}},
		batches:  7,
	}
	req := &agent.ModelRequest{Tools: []model.ToolDef{{Name: "check_page"}, {Name: checkAcceptance}}}
	limits := Budget{MaxInputTokens: 460000}
	usage := deep.BudgetUsage{Turns: 11, InputTokens: 440631}
	if note := s.finishHint(req, limits, usage); !strings.Contains(note, "19369 cumulative input tokens") || !strings.Contains(note, "NOW with check_acceptance") || !strings.Contains(note, "unsupported ids open") {
		t.Errorf("no actionable handoff to the comparison: %q", note)
	}
	s.evidence[1].problem = "changed"
	s.evidence[1].digests = map[string]string{"index.html": "digest"}
	s.evidence = append(s.evidence, observation{method: "test"})
	s.retired = 2
	if note := s.finishHint(req, limits, usage); strings.Contains(note, "NOW with check_acceptance") || !strings.Contains(note, "final version") {
		t.Errorf("steered past a stale browser check: %q", note)
	}
	req.ToolChoice = "none"
	if note := s.finishHint(req, limits, usage); note != "" {
		t.Error("requested an action after budget exhaustion")
	}
}

func TestAcceptanceShowsOnlyMissingBrowserObservations(t *testing.T) {
	req := &agent.ModelRequest{Tools: []model.ToolDef{{Name: "check_page"}, {Name: checkAcceptance}}}
	s := acceptanceState{
		rows: []checkRow{
			{criterion: criterion{Goal: "Desktop", Method: "page", Width: 1280}, Status: "pending"},
			{criterion: criterion{Goal: "Mobile", Method: "page", Width: 360, Download: true}, Status: "pending"},
			{criterion: criterion{Goal: "Report", Method: "page", Width: 360, ExportFile: "rows.csv"}, Status: "pending"},
			{criterion: criterion{Goal: "Blocked", Method: "page", Width: 412}, Status: "blocked"},
			{criterion: criterion{Goal: "Done", Method: "page", Width: 430}, Status: "passed"},
		},
		evidence: []observation{{method: "page", text: `{"ok":true,"width":1280,"observations":[{"step":1,"action":"download","download":{"count":1,"bytes":21}}]}`, comparisons: []downloadComparison{{ID: 3, Status: "no_match"}}}},
	}
	hint := s.focusChecks(req, "generic")
	if !strings.Contains(hint, "[360] px") || !strings.Contains(hint, "ids [3]") || strings.Contains(hint, "1280") || strings.Contains(hint, "412") || strings.Contains(hint, "430") || strings.Contains(hint, "generic") {
		t.Errorf("wrong gap list: %s", hint)
	}
	// Suppressed or unreadable comparisons are not proof of a mismatch.
	s.evidence[0].comparisons[0].Status = "unavailable"
	if strings.Contains(s.pageGaps(), "export") {
		t.Error("suggested repeating a restricted comparison")
	}
	s.evidence[0].comparisons[0].Status = "no_match"
	page := observation{method: "page", text: `{"ok":true,"width":1280,"observations":[{"step":1,"action":"resize","viewportWidth":360},{"step":2,"action":"download","download":{"count":1,"bytes":77}}]}`, comparisons: []downloadComparison{{ID: 3, Status: "matched"}}}
	s.evidence = append(s.evidence, page)
	if s.pageGaps() != "" || s.focusChecks(req, "") != "" || !s.unfinished() {
		t.Error("observations are hints only and must not mark a pass")
	}
	for _, why := range []string{"concurrent", "tool_error", "changed"} {
		s.evidence[1].problem = why
		if !strings.Contains(s.pageGaps(), "[360] px") {
			t.Errorf("counted %s observation", why)
		}
	}
	s.retired = 2
	if gaps := s.pageGaps(); !strings.Contains(gaps, "[1280 360] px") || !strings.Contains(gaps, "did not change") {
		t.Errorf("forgot stale evidence: %s", gaps)
	}
	for _, choice := range []string{"none", "required", "another_tool"} {
		req.ToolChoice = choice
		if s.focusChecks(req, "generic") != "" {
			t.Errorf("interfered with forced choice %s", choice)
		}
	}
	req.ToolChoice = ""
	s.declined = true
	if s.focusChecks(req, "generic") != "" {
		t.Error("encouraged a declined observation")
	}
	s.declined = false
	s.supervising = true
	if s.focusChecks(req, "generic") != "" {
		t.Error("interrupted process supervision")
	}
}

func TestAcceptancePlanStatesExportCoverage(t *testing.T) {
	const scope = "Filtered customers and dates. No saved CSV requested."
	var n atomic.Int32
	s := interactiveFixtureAt(t, t.TempDir(), "auto", func(w http.ResponseWriter, _ *http.Request, req modelRequest) {
		switch n.Add(1) {
		case 1:
			sseTool(w, "scope", planAcceptance, `{"criteria":[{"goal":"Download matching rows","method":"page","download":true}]}`)
		case 2:
			if !strings.Contains(requestToolText(req), "export_scope") {
				t.Error("missing explanation of how to plan a download")
			}
			sseTool(w, "scope", planAcceptance, `{"criteria":[{"goal":"Download matching rows","method":"page","export_scope":"`+scope+`"},{"goal":"All archive rows","method":"page","export_file":"archive.csv"}]}`)
		case 3:
			if !strings.Contains(requestToolText(req), scope) {
				t.Error("saved scope is not visible")
			}
			sseTool(w, "stop", checkAcceptance, `{"checks":[{"id":1,"blocked":"Browser unavailable"},{"id":2,"blocked":"Browser unavailable"}]}`)
		default:
			sseReply(w, map[string]any{"content": "Cannot verify the downloads."}, "stop")
		}
	})
	got, err := s.Run(t.Context(), "coverage", "Check both exports", func(Event) error { return nil })
	if err != nil || got.Status != Blocked || n.Load() != 4 {
		t.Fatalf("run %+v error %v calls %d", got, err, n.Load())
	}
	entries, err := s.a.Entries(t.Context(), "coverage")
	if err != nil {
		t.Fatal(err)
	}
	p, err := projectAcceptance(entries)
	if err != nil || len(p.rows) != 2 || !p.rows[0].Download || p.rows[0].ExportScope != scope || p.rows[1].ExportFile != "archive.csv" {
		t.Fatalf("missing export details %+v %v", p.rows, err)
	}
}

func TestAcceptanceAdviceSeparatesEvidenceFromDataErrors(t *testing.T) {
	s := acceptanceState{rows: []checkRow{
		{criterion: criterion{Method: "test"}, Status: "stale", Reason: "changed"},
		{criterion: criterion{Method: "test"}, Status: "failed", Reason: "no_test"},
		{criterion: criterion{Method: "page"}, Status: "failed", Reason: "step"},
		{criterion: criterion{Method: "page"}, Status: "blocked", Reason: "different_file"},
	}}
	note := s.repairAdvice()
	if strings.Count(note, "ONE bash") != 1 || !strings.Contains(note, "&&") || !strings.Contains(note, "1-based step") || strings.Contains(note, "unfiltered") {
		t.Errorf("misdirected recovery: %s", note)
	}
	s.rows = s.rows[3:]
	s.rows[0].Status = "failed"
	if note = s.repairAdvice(); !strings.Contains(note, "unfiltered") || strings.Contains(note, "ONE bash") || strings.Contains(note, "1-based step") {
		t.Errorf("wrong advice on file mismatch: %s", note)
	}
}

// A current, rectangular CSV carries full record counts even when its
// sample is only the header. A row count is not proof of cell contents.
func TestScopedDownloadRequiresContentAndCSVSize(t *testing.T) {
	const observed = `{"ok":true,"width":1280,"initial":{"scrollWidth":1280},"observations":[{"action":"inspect","step":1,"viewportWidth":1280,"scrollWidth":1280,"text":"ID,Type"},{"action":"download","step":2,"viewportWidth":1280,"scrollWidth":1280,"download":{"count":1,"bytes":6000,"sample":"ID,Type","utf8_bom":true,"csv":{"data_rows":107,"columns":2}}}]}`
	newState := func(data string) acceptanceState {
		return acceptanceState{
			rows:     []checkRow{{criterion: criterion{Goal: "All rows", Method: "page", Download: true, ExportScope: "Eligible rows in two columns."}}},
			evidence: []observation{{entry: "e", call: "p", method: "page", text: data}},
		}
	}
	rows, cols, wrongRows, wrongCols, zero := 107, 2, 108, 3, 0
	fresh := assertion{ID: 1, Step: 2, Match: "ID,Type", CSVRows: &rows, CSVColumns: &cols}
	prefix := assertion{ID: 1, Step: 2, Match: "ID,Type"}
	for _, tc := range []struct {
		name      string
		assertion assertion
		reason    string
	}{
		{"prefix", prefix, "csv_size"},
		{"missing columns", assertion{ID: 1, Step: 2, Match: "ID", CSVRows: &rows}, "csv_size"},
		{"wrong rows", assertion{ID: 1, Step: 2, Match: "ID", CSVRows: &wrongRows, CSVColumns: &cols}, "csv_size"},
		{"wrong columns", assertion{ID: 1, Step: 2, Match: "ID", CSVRows: &rows, CSVColumns: &wrongCols}, "csv_size"},
		{"no content", assertion{ID: 1, Step: 2, BOM: true, CSVRows: &rows, CSVColumns: &cols}, "download_required"},
		{"wrong sample", assertion{ID: 1, Step: 2, Match: "Missing", CSVRows: &rows, CSVColumns: &cols}, "download"},
		{"inspect", assertion{ID: 1, Step: 1, Match: "ID", CSVRows: &rows, CSVColumns: &cols}, "match"},
		{"width alone", assertion{ID: 1, Width: 1280, CSVRows: &rows, CSVColumns: &cols}, "step"},
		{"all", fresh, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newState(observed)
			if err := s.evaluate([]assertion{tc.assertion}); err != nil {
				t.Fatal(err)
			}
			r := s.rows[0]
			if r.Reason != tc.reason || (r.Status == "passed") != (tc.reason == "") {
				t.Fatal(r)
			}
			if tc.reason == "" && (len(r.Receipts) != 1 || r.Receipts[0].CSVRows == nil || *r.Receipts[0].CSVRows != rows || r.Receipts[0].CSVColumns == nil || *r.Receipts[0].CSVColumns != cols) {
				t.Fatal(r)
			}
		})
	}
	empty := newState(strings.Replace(observed, `"data_rows":107`, `"data_rows":0`, 1))
	check := fresh
	check.CSVRows = &zero
	if err := empty.evaluate([]assertion{check}); err != nil || empty.unfinished() {
		t.Fatal(err, empty.rows)
	}
	malformed := newState(strings.Replace(observed, `"data_rows":107`, `"unavailable":true`, 1))
	if err := malformed.evaluate([]assertion{check}); err != nil || malformed.rows[0].Reason != "csv_size" {
		t.Fatal(err, malformed.rows)
	}
	if err := malformed.evaluate([]assertion{prefix}); err != nil || malformed.rows[0].Reason != "csv_size" {
		t.Fatal(err, malformed.rows)
	}
	multi := newState(observed)
	multi.evidence = append(multi.evidence, observation{entry: "e2", call: "p2", method: "page", text: observed})
	full, sample := fresh, prefix
	full.Evidence, sample.Evidence = 1, 2
	if err := multi.evaluate([]assertion{full, sample}); err != nil || multi.rows[0].Reason != "csv_size" {
		t.Fatal(err, multi.rows)
	}
	history := newState(strings.Replace(observed, `,"csv":{"data_rows":107,"columns":2}`, "", 1))
	if err := history.evaluate([]assertion{prefix}); err != nil || history.unfinished() {
		t.Fatal(err, history.rows)
	}
	if err := history.evaluate([]assertion{fresh}); err != nil || history.rows[0].Reason != "csv_size" {
		t.Fatal(err, history.rows)
	}
	if err := history.evaluate([]assertion{prefix}); err != nil || history.rows[0].Reason != "partial" {
		t.Fatal(err, history.rows)
	}
	legacy := newState(observed)
	legacy.rows[0].ExportScope = ""
	if err := legacy.evaluate([]assertion{prefix}); err != nil || legacy.unfinished() {
		t.Fatal(err, legacy.rows)
	}
	s := newState(observed)
	if err := s.evaluate([]assertion{{ID: 1, Blocked: "declined", CSVColumns: &cols}}); err == nil {
		t.Fatal("mixed comparison and blocker")
	}
	check = fresh
	check.CSVRows = &wrongRows
	if err := s.evaluate([]assertion{check}); err != nil || s.rows[0].Reason != "csv_size" {
		t.Fatal(err, s.rows)
	}
	if err := s.evaluate([]assertion{fresh}); err != nil || s.unfinished() {
		t.Fatal(err, s.rows)
	}
	s.evidence[0].problem = "changed"
	if err := s.evaluate([]assertion{fresh}); err != nil || s.rows[0].Status != "stale" {
		t.Fatal(err, s.rows)
	}
}
