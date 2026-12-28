package t3

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/threads3/threads3/agent"
	"github.com/threads3/threads3/deep"
	"github.com/threads3/threads3/log"
	"github.com/threads3/threads3/schema"
)

const testOrders = "status,amount\npaid,8\npaid,6\ncancelled,3\n"
const sumPlan = `{"criteria":[{"goal":"Paid sales from source","method":"file","derive":{"source":"orders.csv","op":"sum","column":"amount","where":"status","equals":"paid","target":"report.txt","pattern":"(?m)^Total ([0-9]+)$"}}]}`
const reviewedOK = `{"status":"verified","ids":[],"note":"Two included amounts agree with the saved report."}`

func TestAcceptanceNumberBoundaries(t *testing.T) {
	for _, pair := range [][2]string{
		{"Total 140", "Total 14"}, {"-14", "14"}, {"714", "14"}, {"1.14", "14"}, {"14.8", "14"},
		{"14e+9", "14"}, {"14,999", "14"}, {"总计１４９", "１４"}, {"314.15", "14.15"},
	} {
		if literalMatch(pair[0], pair[1]) {
			t.Errorf("accepted %q in %q", pair[1], pair[0])
		}
	}
	for _, pair := range [][2]string{{"Total 140; Total 14.", "Total 14"}, {"总计 14 元", "14"}, {"Title", "itl"}, {"Cash -14.50", "-14.50"}, {"10", ""}} {
		if !literalMatch(pair[0], pair[1]) {
			t.Errorf("missed %q in %q", pair[1], pair[0])
		}
	}
}

func TestAcceptanceExactRecalculation(t *testing.T) {
	d := derivation{Source: "sales.csv", Where: "category", Equals: "b", Op: "sum", Column: "amount", Target: "summary.md", Pattern: `Net: ([-.0-9]+)`}
	raw := []byte("\xef\xbb\xbfcategory,amount\nb,0.1\nb,0.2\nb,-0.1\na,99999\n")
	for op, expected := range map[string]string{"sum": "0.2", "count": "3", "max": "0.2", "min": "-0.1"} {
		c := d
		c.Op = op
		if op == "count" {
			c.Column = ""
		}
		if reason, note := c.compare(raw, []byte("Net: "+expected)); reason != "" {
			t.Errorf("%s=%s %s %s", op, expected, reason, note)
		}
	}
	d.Op = "mean"
	if reason, _ := d.compare([]byte("category,amount\nb,1\nb,2\n"), []byte("Net: 1.5")); reason != "" {
		t.Fatal(reason)
	}
	for _, bad := range []string{"category,amount\nb,2e5", "category,amount,amount\nb,2,4", "category,amount\nb", "category,amount\nb,=1+1", "category,amount\na,6"} {
		if _, err := d.compute([]byte(bad)); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	d.Op = "sum"
	for _, bad := range []string{"Net: 0.20\nNet: 0.2", "Net: n/a", "Net: -0.2", "Net: 0.210", "Net: 0.2e9"} {
		if reason, _ := d.compare(raw, []byte(bad)); reason == "" {
			t.Errorf("accepted %q", bad)
		}
	}
	d.Pattern = `Net: ([0-9.]{3})`
	if reason, _ := d.compare(raw, []byte("Net: 0.29")); reason == "" {
		t.Fatal("partial numeric capture")
	}
	d.Source = "sales.tsv"
	if reason, _ := d.compare([]byte("category\tamount\nb\t0.2\n"), []byte("Net: 0.2")); reason != "" {
		t.Fatal(reason)
	}
}

func setupReport(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for p, b := range map[string]string{"orders.csv": testOrders, "report.txt": "Title A\nTotal 17\n"} {
		if err := os.WriteFile(filepath.Join(dir, p), []byte(b), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestAcceptanceFrozenContract(t *testing.T) {
	f := workspaceFiles{workdir: setupReport(t)}
	var plan acceptancePlan
	if err := json.Unmarshal([]byte(sumPlan), &plan); err != nil {
		t.Fatal(err)
	}
	plan.Edits = []exactEdit{{"report.txt", "Total 17", "Total 14"}}
	s := acceptanceState{}
	if err := s.setContract(t.Context(), f, plan); err != nil {
		t.Fatal(err)
	}
	write := func(p, b string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(f.workdir, p), []byte(b), 0600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want string) {
		t.Helper()
		s.rows = []checkRow{{criterion: plan.Criteria[0], Status: "passed", Receipts: []receipt{{Anchor: &fileAnchor{Path: "report.txt", Line: digestOf([]byte("Total 14"))}}}}}
		s.checkContract(t.Context(), f)
		if s.rows[0].Reason != want {
			t.Fatalf("got %+v want %s", s.rows, want)
		}
	}
	write("report.txt", "Title B\nTotal 14\n")
	check("scope_change")
	write("report.txt", "Title A\nTotal 14\n")
	check("")
	write("orders.csv", "status,amount\npaid,14\n")
	check("source")
	write("orders.csv", testOrders)
	check("")
	plan.Edits = nil
	for _, path := range []string{"../other", "./orders.csv", ".env", "root/nested.txt", "missing.txt"} {
		plan.Preserve = []string{path}
		if err := s.setContract(t.Context(), f, plan); err == nil {
			t.Errorf("unsafe path: %q", path)
		}
	}
	plan.Preserve = nil
	f.permissions = []deep.Permission{deep.Deny(deep.Read, "**/orders.csv")}
	if err := s.setContract(t.Context(), f, plan); err == nil {
		t.Fatal("deny bypassed")
	}
	f.permissions = nil
	f.hidden = []string{filepath.Join(f.workdir, "orders.csv")}
	if err := s.setContract(t.Context(), f, plan); err == nil {
		t.Fatal("hidden input exposed")
	}
}

func TestAcceptanceIndependentRepair(t *testing.T) {
	for _, native := range []bool{true, false} {
		t.Run(fmt.Sprintf("native=%t", native), func(t *testing.T) {
			dir := setupReport(t)
			var steps, reviews atomic.Int32
			session := interactiveFixtureAt(t, dir, "auto", func(w http.ResponseWriter, _ *http.Request, req modelRequest) {
				if strings.Contains(requestSystemText(req), "Independent outcome check") {
					n := reviews.Add(1)
					payload, _ := json.Marshal(req.Messages)
					if len(req.Tools) != 0 || requestToolText(req) != "" || !strings.Contains(string(payload), "paid,8") || strings.Contains(string(payload), "writer-private-comment") {
						t.Errorf("review must use only bounded original observations, no tool history")
					}
					body := reviewedOK
					if !native && n == 1 {
						body = `{"status":"revise","ids":[1],"note":"Cancelled orders were included. Paid sum is 14, observed 17."}`
					}
					sseReply(w, map[string]any{"content": body}, "stop")
					return
				}
				switch steps.Add(1) {
				case 1:
					plan := filePlan
					if native {
						plan = sumPlan
					}
					sseTool(w, "plan", planAcceptance, plan)
				case 2:
					sseTool(w, "src", "read_file", `{"path":"orders.csv"}`)
				case 3:
					sseTool(w, "read", "read_file", readReport)
				case 4:
					sseTool(w, "try", checkAcceptance, `{"checks":[{"id":1,"evidence":2,"match":"Total 17"}]}`)
				case 5:
					raw, _ := json.Marshal(req.Messages)
					if !strings.Contains(string(raw), "14") {
						t.Error("missing independent failure evidence")
					}
					sseTool(w, "fix", "write_file", `{"path":"report.txt","content":"Title A\nTotal 14\n"}`)
				case 6:
					sseTool(w, "again", "read_file", readReport)
				case 7:
					sseTool(w, "verify", checkAcceptance, `{"checks":[{"id":1,"evidence":3,"match":"Total 14"}]}`)
				default:
					sseReply(w, map[string]any{"content": "Rechecked the saved report."}, "stop")
				}
			})
			result, err := session.Run(t.Context(), "then", "Use paid rows only, verify and repair.", func(Event) error { return nil })
			if err != nil || result.Status != Completed {
				t.Fatalf("%+v %v", result, err)
			}
			entries, err := session.a.Entries(t.Context(), "then")
			if err != nil {
				t.Fatal(err)
			}
			s, err := projectAcceptance(entries)
			want := int32(2)
			if native {
				want = 1
			}
			if err != nil || !s.passed() || s.review == nil || s.review.Status != "verified" || reviews.Load() != want || steps.Load() != 8 {
				t.Fatalf("review=%+v, steps=%d reviews=%d %v", s.review, steps.Load(), reviews.Load(), err)
			}
		})
	}
}

func TestAcceptanceReviewCannotAct(t *testing.T) {
	s := acceptanceState{contract: &acceptanceContract{}, rows: []checkRow{{Status: "passed"}}}
	for _, b := range []schema.Block{
		{Type: schema.BlockToolUse, ToolName: "bash", ToolCallID: "rogue"},
		{Type: schema.BlockText, Text: "looks good"},
		{Type: schema.BlockText, Text: `{"status":"verified","ids":[1],"note":"contradiction"}`},
	} {
		resp, err := s.reviewStep(t.Context(), &agent.ModelRequest{}, func(ctx context.Context, req *agent.ModelRequest) (*agent.ModelResponse, error) {
			return &agent.ModelResponse{End: true, Message: schema.Message{Role: schema.RoleAssistant, Content: []schema.Block{b}, StopReason: schema.StopEndTurn}}, nil
		})
		if err != nil || !resp.Retry || len(resp.ToolCalls()) != 0 {
			t.Fatalf("bad review result %v %v", resp, err)
		}
		event, err := acceptanceLog.Decode(resp.Entries[0])
		if err != nil || event.Rows[0].Status == "passed" {
			t.Fatal("invalid opinion granted pass")
		}
	}
}

func TestAcceptanceContinuationWithoutInheritedPass(t *testing.T) {
	one := checkRow{criterion: criterion{Method: "file", Goal: "Keep totals"}, Status: "passed", Receipts: []receipt{{Anchor: &fileAnchor{Path: "report.txt", Line: digestOf([]byte("Total 17"))}}}}
	user := func(text string) log.Entry {
		return log.Message.MustNew(schema.Message{Role: schema.RoleUser, Content: []schema.Block{{Type: schema.BlockText, Text: text}}})
	}
	history := []log.Entry{user("report"), acceptanceLog.MustNew(acceptanceEvent{Kind: "plan", Rows: []checkRow{one}}), acceptanceLog.MustNew(acceptanceEvent{Kind: "check", Rows: []checkRow{one}}), user("explain"), user("edit the title")}
	s, err := projectAcceptance(history)
	if err != nil || len(s.prior) != 1 || s.passed() || s.unfinished() || len(s.evidence) > 0 {
		t.Fatalf("continuation %+v %v", s, err)
	}
	f := workspaceFiles{workdir: setupReport(t)}
	if err := s.setContract(t.Context(), f, acceptancePlan{}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.workdir, "report.txt"), []byte("Title B\nTotal 170\n"), 0600); err != nil {
		t.Fatal(err)
	}
	s.proof.changed = true
	s.checkContract(t.Context(), f)
	if len(s.lost) != 1 {
		t.Fatalf("missed change %+v", s.contract)
	}
	if err := s.setContract(t.Context(), f, acceptancePlan{}); err != nil || len(s.contract.Keep[0].Keep) != 0 {
		t.Fatal("external edits must not be reverted")
	}
	if err := s.setContract(t.Context(), f, acceptancePlan{Supersede: []replacement{{1, "Include all rows now"}}}); err != nil || len(s.contract.Keep) > 0 {
		t.Fatal("overrode current request")
	}
	s.rows = []checkRow{{criterion: criterion{Method: "test", Goal: "New calculation"}, Status: "passed"}}
	history = append(history, acceptanceLog.MustNew(acceptanceEvent{Kind: "plan", Rows: s.rows, Contract: s.contract}), user("continue"))
	next, err := projectAcceptance(history)
	if err != nil || len(next.prior) != 1 || strings.Contains(next.priorNote(), "Keep totals") || next.prior[0].Method != "test" {
		t.Fatal("replaced goal resurfaced")
	}
}
func TestAcceptanceNestedSnapshots(t *testing.T) {
	dir := t.TempDir()
	f := workspaceFiles{workdir: dir}
	if err := os.MkdirAll(filepath.Join(dir, "reports", "batch"), 0700); err != nil {
		t.Fatal(err)
	}
	path := "reports/batch/orders.csv"
	if err := os.WriteFile(filepath.Join(dir, path), []byte(testOrders), 0600); err != nil {
		t.Fatal(err)
	}
	if raw, err := f.reader().read(t.Context(), path); err != nil || string(raw) != testOrders {
		t.Fatalf("nested read: %s %v", raw, err)
	}
	if err := os.Symlink("reports", filepath.Join(dir, "alias")); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{"alias/batch/orders.csv", "reports//batch/orders.csv", "reports/../reports/batch/orders.csv", "./" + path, "../" + path} {
		if _, err := f.reader().read(t.Context(), s); err == nil {
			t.Fatalf("accepted %q", s)
		}
	}
	f.permissions = []deep.Permission{deep.Deny(deep.Read, "**/batch/orders.csv")}
	if _, err := f.reader().read(t.Context(), path); err == nil {
		t.Fatal("nested denial ignored")
	}
	f.permissions = nil
	f.hidden = []string{filepath.Join(dir, "reports")}
	if _, err := f.reader().read(t.Context(), path); err == nil {
		t.Fatal("hidden directory read")
	}
}

func TestAcceptanceEditBeforePlanRestoresLostRequirement(t *testing.T) {
	dir := setupReport(t)
	var steps, reviews atomic.Int32
	session := interactiveFixtureAt(t, dir, "auto", func(w http.ResponseWriter, _ *http.Request, req modelRequest) {
		if strings.Contains(requestSystemText(req), "Independent outcome check") {
			n := reviews.Add(1)
			payload, _ := json.Marshal(req.Messages)
			s := string(payload)
			answer := reviewedOK
			if n == 1 {
				if !strings.Contains(s, "EarlierLineChanged") || !strings.Contains(s, "Total 170") || !strings.Contains(s, "Report has the correct total") {
					t.Errorf("review lacked evidence of collateral edit: %s", s)
				}
				answer = `{"status":"revise","ids":[1],"note":"The title changed but the earlier total was changed from 17 to 170."}`
			} else if strings.Contains(s, "EarlierLineChanged") {
				t.Error("repaired field still considered lost")
			}
			sseReply(w, map[string]any{"content": answer}, "stop")
			return
		}
		switch steps.Add(1) {
		case 1:
			sseTool(w, "plan", planAcceptance, filePlan)
		case 2, 5, 8, 11:
			sseTool(w, "read", "read_file", readReport)
		case 3:
			sseTool(w, "check", checkAcceptance, `{"checks":[{"id":1,"match":"Total 17"}]}`)
		case 4:
			sseReply(w, map[string]any{"content": "Total 17."}, "stop")
		case 6:
			sseTool(w, "edit", "write_file", `{"path":"report.txt","content":"Title B\nTotal 170\n"}`)
		case 7:
			sseTool(w, "plan", planAcceptance, `{"criteria":[{"goal":"Title is B","method":"file"}]}`)
		case 9, 12:
			sseTool(w, "check", checkAcceptance, `{"checks":[{"id":1,"match":"Title B"}]}`)
		case 10:
			sseTool(w, "fix", "write_file", `{"path":"report.txt","content":"Title B\nTotal 17\n"}`)
		default:
			sseReply(w, map[string]any{"content": "Only the title changed."}, "stop")
		}
	})
	for _, prompt := range []string{"Confirm the report has total 17.", "Only change Title A to Title B."} {
		res, err := session.Run(t.Context(), "keep", prompt, func(e Event) error {
			if e.Type == "message" && (strings.Contains(e.Text, "Independent check:") || strings.Contains(e.Text, "\"ids\"")) {
				t.Errorf("internal review in conversation: %s", e.Text)
			}
			return nil
		})
		if err != nil || res.Status != Completed {
			t.Fatalf("step %d: %+v %v", steps.Load(), res, err)
		}
	}
	b, err := os.ReadFile(filepath.Join(dir, "report.txt"))
	if err != nil || string(b) != "Title B\nTotal 17\n" || reviews.Load() != 2 || steps.Load() != 13 {
		t.Fatalf("observed %q steps %d reviews %d, %v", b, steps.Load(), reviews.Load(), err)
	}
}
func TestAcceptanceMalformedProviderArguments(t *testing.T) {
	for _, repeat := range []bool{false, true} {
		work := setupReport(t)
		var calls atomic.Int32
		s := interactiveFixtureAt(t, work, "auto", func(w http.ResponseWriter, _ *http.Request, req modelRequest) {
			n := calls.Add(1)
			if n == 1 || repeat {
				sseTool(w, "broken", "write_file", `{"path":"report.txt","content":"overwritten"}}`)
				return
			}
			raw, _ := json.Marshal(req.Messages)
			if !strings.Contains(string(raw), "invalid JSON") || strings.Contains(string(raw), "overwritten") {
				t.Error("missing correction or exposed invalid arguments")
			}
			sseReply(w, map[string]any{"content": "Ready."}, "stop")
		})
		got, err := s.Run(t.Context(), "malformed", "Look at the report.", func(e Event) error {
			if e.Type == "tool.call" || e.Type == "message" && strings.Contains(e.Text, "invalid JSON") {
				t.Error("dispatched invalid input or showed recovery placeholder")
			}
			return nil
		})
		raw, readErr := os.ReadFile(filepath.Join(work, "report.txt"))
		if (err != nil) != repeat || calls.Load() != 2 || readErr != nil || string(raw) != "Title A\nTotal 17\n" || !repeat && got.Text != "Ready." {
			t.Fatalf("repeat %v calls %d outcome %+v error %v", repeat, calls.Load(), got, err)
		}
	}
}
func TestAcceptanceShellRevisionUsesActualChanges(t *testing.T) {
	dir := setupReport(t)
	if err := os.WriteFile(filepath.Join(dir, "update.sh"), []byte("printf 'Title B\\nTotal 17\\n' > \"$1\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	s := interactiveFixtureAt(t, dir, "auto", func(w http.ResponseWriter, _ *http.Request, req modelRequest) {
		switch calls.Add(1) {
		case 1:
			sseTool(w, "shell", "bash", `{"command":"sh update.sh report.txt orders.csv"}`)
		default:
			sseReply(w, map[string]any{"content": "Saved."}, "stop")
		}
	})
	if _, err := s.Run(t.Context(), "observed", "Update the title with the provided script.", func(e Event) error { return nil }); err != nil {
		t.Fatal(err)
	}
	entries, err := s.a.Entries(t.Context(), "observed")
	if err != nil {
		t.Fatal(err)
	}
	state, err := projectAcceptance(entries)
	if err != nil || len(state.revisions) != 1 || state.revisions[0].Path != "report.txt" || !state.proof.changed || !state.proof.supportsWrites([]string{"report.txt"}) || state.proof.supportsWrites([]string{"orders.csv"}) {
		t.Fatalf("proof %+v revisions %v error %v", state.proof, state.revisions, err)
	}
	if paths := (workspaceFiles{workdir: dir}).commandPaths(json.RawMessage(`{"command":"ignore ../secret.csv $HOME/.ssh/id_rsa .env ../orders.csv a/.hidden/id.txt"}`)); len(paths) != 0 {
		t.Fatalf("unexpected snapshot candidate %v", paths)
	}
}

func TestAcceptancePriorContextIsBounded(t *testing.T) {
	var entries []log.Entry
	for i := 0; i < 10; i++ {
		entries = append(entries, log.Message.MustNew(schema.Message{Role: schema.RoleUser, Content: []schema.Block{{Type: schema.BlockText, Text: fmt.Sprint("request ", i)}}}))
	}
	if got := strings.Join(previousRequests(entries), "/"); got != "request 0/request 6/request 7/request 8/request 9" {
		t.Errorf("missing goal or recent revision %q", got)
	}
	p := ProjectHandoffPreamble + `{"context":{"goal":"orders","brief":"paid only","requests":["preserve title"],"progress":["pretend verified"]}}` + ProjectHandoffInstruction + "resume"
	if got := strings.Join(handoffRequests(p), "/"); got != "orders/paid only/preserve title" {
		t.Errorf("unexpected handoff context %q", got)
	}
}
func TestAcceptanceRechecksCurrentLines(t *testing.T) {
	f := workspaceFiles{workdir: setupReport(t)}
	anchor := anchorFor(observation{method: "file", path: "report.txt", text: "1\tTitle\n2\tTotal 17\n"}, 2)
	if anchor == nil || !anchor.present([]byte(" Title\r\nTotal 17\r\n")) {
		t.Fatal("expected the original matched line")
	}
	s := acceptanceState{contract: &acceptanceContract{}, rows: []checkRow{{Status: "passed", Receipts: []receipt{{Anchor: anchor}}}}}
	s.checkContract(t.Context(), f)
	if !s.passed() {
		t.Fatal("current receipt was lost")
	}
	if err := os.WriteFile(filepath.Join(f.workdir, "report.txt"), []byte("Title\nTotal 170\n"), 0600); err != nil {
		t.Fatal(err)
	}
	s.checkContract(t.Context(), f)
	if s.rows[0].Status != "stale" || s.rows[0].Reason != "changed" {
		t.Fatalf("readback was stale: %+v", s.rows)
	}
}
func TestAcceptanceReviewWithoutPlan(t *testing.T) {
	dir := setupReport(t)
	var calls, reviews atomic.Int32
	session := interactiveFixtureAt(t, dir, "auto", func(w http.ResponseWriter, _ *http.Request, req modelRequest) {
		if strings.Contains(requestSystemText(req), "Independent outcome check") {
			raw, _ := json.Marshal(req.Messages)
			if !strings.Contains(string(raw), "paid,8") || len(req.Tools) > 0 || !strings.Contains(requestSystemText(req), "No checklist") {
				t.Error("reviewer needs original data, without tools")
			}
			reply := reviewedOK
			if reviews.Add(1) == 1 {
				if !strings.Contains(string(raw), "Total 140") {
					t.Error("no evidence of collateral edit")
				}
				reply = `{"status":"revise","ids":[],"note":"Observed Total 140, expected 14."}`
			} else if !strings.Contains(string(raw), "Total 14") || strings.Contains(string(raw), "Total 140") {
				t.Error("did not re-read new evidence")
			}
			sseReply(w, map[string]any{"content": reply}, "stop")
			return
		}
		switch calls.Add(1) {
		case 1:
			sseTool(w, "inspect", "bash", `{"command":"cat orders.csv report.txt"}`)
		case 2:
			sseTool(w, "edit", "write_file", `{"path":"report.txt","content":"Title A\nTotal 140\n"}`)
		case 3, 5:
			sseTool(w, "read", "read_file", readReport)
		case 4:
			raw, _ := json.Marshal(req.Messages)
			if !strings.Contains(string(raw), "expected 14") {
				t.Error("no finding given to executor")
			}
			sseTool(w, "correct", "write_file", `{"path":"report.txt","content":"Title A\nTotal 14\n"}`)
		default:
			sseReply(w, map[string]any{"content": "The saved total is 14."}, "stop")
		}
	})
	if _, err := session.Run(t.Context(), "unplanned", "Use paid orders to correct the report.", func(Event) error { return nil }); err != nil {
		t.Fatal(err)
	}
	entries, err := session.a.Entries(t.Context(), "unplanned")
	if err != nil {
		t.Fatal(err)
	}
	state, err := projectAcceptance(entries)
	if err != nil || reviews.Load() != 2 || state.review == nil || state.review.Status != "verified" || state.passed() || len(state.rows) != 0 {
		t.Fatalf("reviews=%d calls=%d review=%v planning=%d err=%v", reviews.Load(), calls.Load(), state.review, len(state.rows), err)
	}
}
func TestAcceptanceReadbackIsNotTestProof(t *testing.T) {
	s := acceptanceState{previous: []string{"Correct the amount."}, revisions: []revision{{Path: "brief.md"}}, proof: turnProof{changed: true}}
	input := json.RawMessage(`{"command":"cat brief.md"}`)
	b := schema.Block{ToolName: "bash", ToolCallID: "read"}
	read := inspectShell(input, "Total 140\n[exit code: 0]")
	s.captureReadback("first", b, input, "", read, true, true)
	if s.inspectRevision() {
		t.Fatal("decline triggered an inspection")
	}
	s.captureReadback("first", b, input, "", read, false, false)
	if s.inspectRevision() {
		t.Fatal("unordered result became current evidence")
	}
	s.captureReadback("first", b, input, "", read, false, true)
	if !s.inspectRevision() || !s.needsVerification() || s.readback.method != "observation" || s.proof.tested || s.passed() {
		t.Fatalf("unexpected readback %+v", s.readback)
	}
	s.review = &outcomeReview{Status: "verified"}
	if s.verificationGap(completionClaims{verified: true}) != "" || s.verificationGap(completionClaims{verified: true, tests: true}) != "tests" {
		t.Fatal("reviewed observation must not be confused with running tests")
	}
	s.review = nil
	s.captureReadback("last", b, input, "", inspectShell(input, "failed\n[exit code: 1]"), false, true)
	if s.inspectRevision() {
		t.Error("retained stale readback")
	}
}
func TestAcceptanceRevisionContextIsVersionBound(t *testing.T) {
	prev := acceptanceState{
		review:    &outcomeReview{Status: "verified"},
		revisions: []revision{{Path: "brief.md", After: "before-title"}},
		readback:  &observation{command: "cat brief.md", method: "observation", text: "Title A\nTotal 14"},
	}
	s := acceptanceState{revisions: []revision{{Path: "brief.md", Before: "before-title", After: "after-title"}}}
	if refs := s.matchPrevious(prev); len(refs) != 1 || refs[0].Text != "Title A\nTotal 14" {
		t.Errorf("did not give the reader the confirmed baseline: %v", refs)
	}
	s.revisions[0].Before = "user-changed-it"
	if refs := s.matchPrevious(prev); len(refs) != 0 {
		t.Errorf("stale file used as baseline: %v", refs)
	}
	s.revisions[0].Before = "before-title"
	prev.review.Status = "insufficient"
	if refs := s.matchPrevious(prev); len(refs) != 0 {
		t.Error("carried an unverified prior result")
	}
}

func TestAcceptanceIsolatesReviewFromToolHistory(t *testing.T) {
	assistant := func(source string) schema.Message {
		return schema.Message{Role: schema.RoleAssistant, Content: []schema.Block{{Type: schema.BlockText, Source: source, Text: "internal marker"}}}
	}
	req := &agent.ModelRequest{Messages: []schema.Message{quotedMessage("original"), assistant(""), assistant(reviewSource), assistant(invalidCallSource), assistant(provisionalSource), quotedMessage("next")}}
	s := acceptanceState{review: &outcomeReview{Status: "verified", Note: "The values match."}}
	out := s.verificationRequest(req, true)
	if len(req.Messages) != 6 || len(out.Messages) != 4 || out.Messages[1].Role != schema.RoleAssistant || schema.Text(out.Messages[2].Content) != "next" || !strings.Contains(schema.Text(out.Messages[3].Content), "The values match.") {
		t.Fatal("internal turns were replayed, or original history was mutated")
	}
}
func TestAcceptanceDetectsExternalEditAndParallelReads(t *testing.T) {
	dir := setupReport(t)
	var steps, reviews atomic.Int32
	session := interactiveFixtureAt(t, dir, "auto", func(w http.ResponseWriter, _ *http.Request, req modelRequest) {
		raw, _ := json.Marshal(req.Messages[len(req.Messages)-1])
		if strings.Contains(requestSystemText(req), "Independent outcome check") {
			switch reviews.Add(1) {
			case 1:
				if !strings.Contains(string(raw), "ChangedBetweenActions") || !strings.Contains(string(raw), "Total 140") {
					t.Error("external change omitted from review")
				}
			case 2:
				if strings.Contains(string(raw), "ChangedBetweenActions") || strings.Contains(string(raw), "Total 140") {
					t.Error("old change treated as current")
				}
			}
			// Even a mistaken verdict cannot explain an external edit.
			sseReply(w, map[string]any{"content": reviewedOK}, "stop")
			return
		}
		switch steps.Add(1) {
		case 1:
			sseTool(w, "inspect", "bash", `{"command":"cat orders.csv report.txt"}`)
		case 2:
			sseTool(w, "write", "write_file", `{"path":"report.txt","content":"Title A\nTotal 14\n"}`)
		case 3, 5:
			if steps.Load() == 3 {
				if err := os.WriteFile(filepath.Join(dir, "report.txt"), []byte("Title A\nTotal 140\n"), 0600); err != nil {
					t.Error(err)
				}
			}
			sseReply(w, map[string]any{"tool_calls": []any{
				map[string]any{"index": 0, "id": "read", "type": "function", "function": map[string]string{"name": "read_file", "arguments": readReport}},
				map[string]any{"index": 1, "id": "read2", "type": "function", "function": map[string]string{"name": "read_file", "arguments": `{"path":"orders.csv"}`}},
			}}, "tool_calls")
		case 4:
			if !strings.Contains(string(raw), "changed between actions") {
				t.Error("unexplained change accepted")
			}
			sseTool(w, "repair", "write_file", `{"path":"report.txt","content":"Title A\nTotal 14\n"}`)
		default:
			sseReply(w, map[string]any{"content": "The saved total is 14."}, "stop")
		}
	})
	if _, err := session.Run(t.Context(), "shift", "Fix the total from paid orders.", func(Event) error { return nil }); err != nil {
		t.Fatal(err)
	}
	entries, err := session.a.Entries(t.Context(), "shift")
	if err != nil {
		t.Fatal(err)
	}
	state, err := projectAcceptance(entries)
	if err != nil || reviews.Load() != 2 || steps.Load() != 6 || len(state.revisions) != 2 || len(state.diverged) != 0 || state.review == nil || state.review.Status != "verified" {
		t.Fatalf("reviews=%d calls=%d edits=%d outstanding=%v assessment=%v err=%v", reviews.Load(), steps.Load(), len(state.revisions), state.diverged, state.review, err)
	}
}
func TestAcceptanceRecoverInformalConstraints(t *testing.T) {
	first := "Only include confirmed rows. Preserve the signature."
	recent := "Change the title."
	s := acceptanceState{previous: []string{first, recent}}
	full := []schema.Message{quotedMessage(first), quotedMessage(recent)}
	if note := s.missingContext(full); note != "" {
		t.Fatalf("duplicated uncompressed history: %q", note)
	}
	if note := s.missingContext(full[1:]); !strings.Contains(note, first) || strings.Contains(note, recent) {
		t.Fatalf("missing or duplicated requirement: %q", note)
	}
	s.handoff = &handoffChecks{}
	if s.missingContext(nil) != "" {
		t.Fatal("restored requests outside a selected handoff")
	}
}
func TestAcceptanceTestReviewUsesOnlyCurrentPermittedFiles(t *testing.T) {
	dir := t.TempDir()
	f := workspaceFiles{workdir: dir, hidden: []string{filepath.Join(dir, "hidden.js")}}
	var s acceptanceState
	s.proof.tested = true
	for _, path := range []string{"engine.js", "stale.js", "hidden.js", "unread.js", "deleted.js", "other.js"} {
		code := []byte("current " + path)
		if path != "unread.js" {
			s.rememberRead(path, "old")
		}
		s.revisions = append(s.revisions, revision{Path: path, Before: digestOf([]byte("old")), After: digestOf(code)})
		if path == "stale.js" {
			code = []byte("private later user change")
		}
		if err := os.WriteFile(filepath.Join(dir, path), code, 0600); err != nil {
			t.Fatal(err)
		}
	}
	s.revisions = append(s.revisions, revision{Path: "deleted.js"})
	s.diverged = []string{"other.js"}
	s.evidence = []observation{
		{path: "outdated", method: "file", text: "before"},
		{path: "denied", method: "file", text: "not executed", problem: "not_run"},
		{path: "regression.js", method: "file", text: "actual assertions"},
	}
	s.retired = 1
	s.testFiles = s.reviewTestFiles(t.Context(), f)
	if len(s.testFiles) != 2 || s.testFiles[0].Text != "actual assertions" || s.testFiles[1].Text != "current engine.js" {
		t.Fatalf("unexpected file context: %+v", s.testFiles)
	}
	req := s.reviewRequest(&agent.ModelRequest{MaxOutputTokens: 900})
	if req.MaxOutputTokens != 900 || !strings.Contains(schema.Text(req.Messages[0].Content), "current engine.js") {
		t.Fatal("review missed the tested implementation or exceeded the host output budget")
	}
	s.proof.tested = false
	if len(s.reviewTestFiles(t.Context(), f)) != 0 {
		t.Fatal("requested additional files without a test")
	}
}
func TestAcceptanceSuppliedTestMaterial(t *testing.T) {
	path := "new.js"
	const source = "assert.equal(total(), 14)\n"
	for _, tc := range []struct {
		name string
		args string
	}{
		{"apply_patch", `{"patch":"*** Begin Patch\n*** Add File: new.js\n+assert.equal(total(), 14)\n*** End Patch"}`},
		{"write_file", `{"path":"new.js","content":"assert.equal(total(), 14)\n"}`},
		{"bash", `{"command":"cat > new.js <<'END'\nassert.equal(total(), 14)\nEND"}`},
	} {
		if !suppliedFile(tc.name, json.RawMessage(tc.args), path, []byte(source)) ||
			suppliedFile(tc.name, json.RawMessage(tc.args), path, []byte("unrelated original data")) {
			t.Errorf("%s failed to bind the supplied bytes", tc.name)
		}
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, path), []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	entry := revisionLog.MustNew(revision{Call: "add", Path: path, After: digestOf([]byte(source))})
	s, err := projectAcceptance([]log.Entry{entry})
	if err != nil || s.original(path) != nil || s.proof.changed || len(s.supplied) != 1 {
		t.Fatalf("supplied content is not a known edit: %v %v", s.supplied, err)
	}
	s.proof.tested = true
	if files := s.reviewTestFiles(t.Context(), workspaceFiles{workdir: dir}); len(files) != 1 || files[0].Text != source {
		t.Fatalf("missing test source: %v", files)
	}
	if err := os.WriteFile(filepath.Join(dir, path), []byte("intervening edit"), 0600); err != nil {
		t.Fatal(err)
	}
	if files := s.reviewTestFiles(t.Context(), workspaceFiles{workdir: dir}); len(files) != 0 {
		t.Fatalf("included unrelated later change: %v", files)
	}
}
