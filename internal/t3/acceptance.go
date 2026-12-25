package t3

import (
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/threads3/threads3/agent"
	"github.com/threads3/threads3/log"
	"github.com/threads3/threads3/tool"
)

// Only these tools can define or attest to criteria. Neither tool can run a
// command, approve a call or accept a claimed verdict. A browser comparison
// may re-read already declared assets to validate the version.
const (
	planAcceptance  = "plan_acceptance"
	checkAcceptance = "check_acceptance"
)

type criterion struct {
	Goal       string `json:"goal" desc:"A concise, observable final outcome in the user's language, not a process step."`
	Method     string `json:"method" desc:"test (shell assertion or test suite), page (check_page), or file (read_file)."`
	Width      int    `json:"width,omitempty" desc:"Page goal only. Required viewport width if requested (320 to 1920)."`
	Download   bool   `json:"download,omitempty" desc:"Page goal only. Require an actual checked download, not just a visible button."`
	ExportFile string `json:"export_file,omitempty" desc:"Page goal only. When a report mirrors a CSV, name that workspace-root CSV. The unfiltered download must match every byte."`
}

type acceptancePlan struct {
	Criteria []criterion `json:"criteria" desc:"1 to 8 distinct outcomes. Do not include id. Coder assigns ids in order from 1."`
}

type assertion struct {
	ID        int    `json:"id" desc:"Criterion id, starting at 1. Repeat the id to require several assertions together."`
	Evidence  int    `json:"evidence,omitempty" desc:"Omit for automatic matching to the only current result of this method. Otherwise use the exact number from the result, e.g. 7 for E7."`
	Match     string `json:"match,omitempty" desc:"Exact trimmed test output line, literal file text, or literal inspect text/download sample at step. Never copy a hash."`
	Step      int    `json:"step,omitempty" desc:"1-based check_page step for inspect or download."`
	Count     *int   `json:"count,omitempty" desc:"Expected number of matched elements in an inspect step."`
	Width     int    `json:"width,omitempty" desc:"Require a page that fits this observed viewport width in CSS pixels."`
	ExactFile string `json:"exact_file,omitempty" desc:"For a download step only. Compare all bytes with a saved workspace-root CSV, including BOM and line endings."`
	BOM       bool   `json:"bom,omitempty" desc:"Require a single nonempty download with UTF-8 BOM at the specified step."`
	Blocked   string `json:"blocked,omitempty" desc:"Only for a genuine blocker. State why verification cannot run safely. Never a pass."`
}

type acceptanceCheck struct {
	Checks []assertion `json:"checks" desc:"Give all assertions for each id together. Omitted ids retain their state. Up to 64 assertions. Prefer a few decisive ones per goal."`
}

// A receipt links to the immutable result occurrence, not just a provider
// call id (which can be reused). Never copy raw tool output into a new log.
type receipt struct {
	Entry     string `json:"entry"`
	Call      string `json:"call"`
	Step      int    `json:"step,omitempty"`
	Width     int    `json:"width,omitempty"`
	Count     *int   `json:"count,omitempty"`
	BOM       bool   `json:"bom,omitempty"`
	ExactFile string `json:"exact_file,omitempty"`
	Status    string `json:"status"`
	Issue     string `json:"issue,omitempty"`
	Line      int    `json:"line,omitempty"` // 1-based line in the trimmed tool output.
	Text      bool   `json:"text,omitempty"`
}

type checkRow struct {
	criterion
	Status   string         `json:"status"`
	Reason   string         `json:"reason,omitempty"`
	Receipts []receipt      `json:"receipts,omitempty"`
	Required map[string]int `json:"required,omitempty"`
}

type acceptanceEvent struct {
	Kind string     `json:"kind"`
	Call string     `json:"call,omitempty"`
	Rows []checkRow `json:"rows,omitempty"`
}

var acceptanceLog = log.Register[acceptanceEvent]("coder.acceptance", func(e acceptanceEvent) error {
	switch e.Kind {
	case "change", "retry", "defer":
		if len(e.Rows) == 0 {
			return nil
		}
	case "plan", "check":
		if len(e.Rows) > 0 && len(e.Rows) <= 8 {
			return nil
		}
	}
	return fmt.Errorf("invalid acceptance event %q", e.Kind)
})

func planTool() tool.Tool {
	return tool.Typed(tool.Spec{Name: planAcceptance, Version: "1", Effect: tool.EffectReadOnly, Description: "Before implementing multi-step work, define observable acceptance criteria from the user request. Once per user message. Replaces todo planning for these tasks."}, func(ctx context.Context, c tool.Call, in acceptancePlan) (tool.Result, error) {
		s, err := stateForCheck(ctx, c)
		if err != nil {
			return tool.TextResult(err.Error(), true), nil
		}
		if len(s.rows) > 0 {
			return tool.TextResult("Criteria already exist for this user turn. Use check_acceptance on their ids.", true), nil
		}
		if len(in.Criteria) == 0 || len(in.Criteria) > 8 {
			return tool.TextResult("Supply 1 to 8 observable criteria.", true), nil
		}
		seen := map[string]bool{}
		for _, row := range in.Criteria {
			row.Goal = strings.TrimSpace(row.Goal)
			if !shortLabel(row.Goal) || seen[row.Goal] || !slices.Contains([]string{"test", "page", "file"}, row.Method) {
				return tool.TextResult("Use distinct single-line goals up to 200 characters and a method of test, page or file.", true), nil
			}
			if row.Width != 0 && (row.Width < 320 || row.Width > 1920) ||
				row.ExportFile != "" && !csvName(row.ExportFile) ||
				row.Method != "page" && (row.Download || row.ExportFile != "" || row.Width != 0) {
				return tool.TextResult("Use width (320 to 1920), download and export_file (a workspace-root CSV) only on page goals.", true), nil
			}
			seen[row.Goal] = true
			s.rows = append(s.rows, checkRow{criterion: row, Status: "pending"})
		}
		return s.commit(ctx, "plan")
	})
}

func csvName(name string) bool {
	return shortLabel(name) && workspaceBaseName(name) && strings.EqualFold(filepath.Ext(name), ".csv")
}

func shortLabel(v string) bool {
	return v != "" && utf8.RuneCountInString(v) <= 200 && strings.IndexFunc(v, unicode.IsControl) < 0
}

func (f workspaceFiles) checkTool() tool.Tool {
	return tool.Typed(tool.Spec{Name: checkAcceptance, Version: "1", Effect: tool.EffectReadOnly, Description: "Compare planned outcomes against current, already executed tool results. Use after the results arrive, alone. No verdict field. Resolve failures and recheck."}, func(ctx context.Context, c tool.Call, in acceptanceCheck) (tool.Result, error) {
		s, err := stateForCheck(ctx, c)
		if err != nil {
			return tool.TextResult(err.Error(), true), nil
		}
		s.verifyPage = f.forCall(c).pageVerifier(ctx)
		if err := s.evaluate(in.Checks); err != nil {
			return tool.TextResult(err.Error()+s.summary(), true), nil
		}
		return s.commit(ctx, "check")
	})
}

func stateForCheck(ctx context.Context, c tool.Call) (acceptanceState, error) {
	rt := agent.RuntimeOf(ctx)
	if rt == nil {
		return acceptanceState{}, fmt.Errorf("missing execution history")
	}
	s, err := projectAcceptance(rt.Entries)
	if err != nil {
		return s, err
	}
	if len(s.calls) != 1 || s.calls[0].ToolCallID != c.CallID {
		for _, call := range s.calls {
			if call.ToolCallID == c.CallID && call.ToolName == planAcceptance {
				return s, fmt.Errorf("this plan was not saved. Read the requirements first, then send plan_acceptance alone before editing")
			}
		}
		return s, fmt.Errorf("call the acceptance tool alone, after all other tool results return")
	}
	return s, nil
}

// A parsed assertion about a file can be stronger than a text excerpt.
func (s acceptanceState) onlyTest() bool {
	hasTest := false
	for _, ev := range s.evidence[s.retired:] {
		if ev.method == "file" {
			return false
		}
		if ev.method == "test" {
			hasTest = true
		}
	}
	return hasTest
}

func (s *acceptanceState) evaluate(checks []assertion) error {
	if len(s.rows) == 0 {
		return fmt.Errorf("call plan_acceptance first")
	}
	if len(checks) == 0 || len(checks) > 64 {
		return fmt.Errorf("supply 1 to 64 assertions per call. Split by criterion id, one group at a time")
	}
	rows := slices.Clone(s.rows)
	seen := map[int]map[string]int{}
	pages := map[int][]observation{}
	for _, a := range checks {
		if a.ID < 1 || a.ID > len(rows) {
			return fmt.Errorf("use a criterion id from 1 to %d", len(rows))
		}
		row := &rows[a.ID-1]
		if seen[a.ID] == nil {
			*row = checkRow{criterion: row.criterion, Status: "passed", Required: maps.Clone(row.Required)}
			seen[a.ID] = map[string]int{}
		}
		if a.Blocked != "" {
			reason := strings.TrimSpace(a.Blocked)
			if !shortLabel(reason) || len(row.Receipts) > 0 || row.Status == "blocked" || a.Evidence != 0 || a.Step != 0 || a.Match != "" || a.Width != 0 || a.ExactFile != "" || a.BOM || a.Count != nil {
				return fmt.Errorf("for a blocked criterion give just id and a short reason")
			}
			row.Status, row.Reason = "blocked", reason
			continue
		}
		method := row.Method
		if method == "test" && (a.Step > 0 || a.Count != nil || a.BOM || a.Width > 0 || a.ExactFile != "") {
			method = "page"
		}
		if method == "file" && a.Evidence > 0 && a.Evidence <= len(s.evidence) && s.evidence[a.Evidence-1].method == "test" {
			method = "test"
		}
		if a.Evidence == 0 {
			if method == "file" && s.onlyTest() {
				method = "test"
			}
			for j := s.retired; j < len(s.evidence); j++ {
				if s.evidence[j].method == method {
					if a.Evidence != 0 {
						a.Evidence = 0
						break
					}
					a.Evidence = j + 1
				}
			}
		}
		if row.Status == "blocked" {
			return fmt.Errorf("do not mix a blocked reason with checks for the same id")
		}
		if a.Evidence <= 0 || a.Evidence > len(s.evidence) || s.evidence[a.Evidence-1].method != method {
			row.Status, row.Reason = "failed", "evidence"
			continue
		}
		ev := s.evidence[a.Evidence-1]
		if method == "page" && (ev.problem == "" || ev.problem == "changed") && s.verifyPage != nil {
			if s.verifyPage(ev.digests) {
				ev.problem = ""
			} else {
				ev.problem = "changed"
			}
		}
		ev.verifyPage = s.verifyPage
		if ev.method == "page" && ev.problem == "" {
			pages[a.ID] = append(pages[a.ID], ev)
			if a.Step == 0 && a.Count == nil && a.Match == "" && a.Width == 0 && !a.BOM && a.ExactFile == "" {
				// A bare reference can satisfy a concrete, predeclared check.
				// Without an explicit comparison it is never a pass.
				if row.Width != 0 || row.ExportFile != "" {
					continue
				}
			}
		}
		status, reason, line := ev.evaluate(a)
		row.Receipts = append(row.Receipts, receipt{
			Entry: ev.entry, Call: ev.call, Step: a.Step, Width: a.Width, Count: a.Count, Line: line,
			BOM: a.BOM, Text: strings.TrimSpace(a.Match) != "", ExactFile: a.ExactFile, Status: status, Issue: reason,
		})
		if status == "passed" || reason == "different_file" || reason == "overflow" || reason == "match" || reason == "count" || reason == "download" {
			a.coverage(method, seen[a.ID])
		}
		if status != "passed" && row.Status == "passed" {
			row.Status, row.Reason = status, reason
		}
	}
	// Keep previously exercised kinds of assertions across failures and
	// edits. A corrected line, evidence number or step is fine. A retry
	// cannot drop e.g. the export comparison and just check screen width.
	for id, actual := range seen {
		row := &rows[id-1]
		if row.Status == "passed" && row.Method == "page" {
			row.checkPlannedPage(pages[id], actual)
		}
		for k, n := range row.Required {
			if actual[k] < n && row.Status == "passed" {
				row.Status, row.Reason = "failed", "partial"
			}
		}
		if row.Required == nil {
			row.Required = actual
		} else if row.Reason != "partial" {
			for k, n := range actual {
				row.Required[k] = max(row.Required[k], n)
			}
		}
	}
	s.rows = rows
	return nil
}

func (a assertion) coverage(method string, counts map[string]int) {
	if a.Width > 0 {
		counts["width"]++
	}
	if a.Count != nil {
		counts["count"]++
	}
	if strings.TrimSpace(a.Match) != "" {
		if method == "page" {
			counts["page text"]++
		} else {
			counts["output"]++
		}
	}
	if a.BOM {
		counts["BOM"]++
	}
	if a.ExactFile != "" {
		counts["exact_file"]++
	}
}

func (s acceptanceState) commit(ctx context.Context, kind string) (tool.Result, error) {
	e, err := acceptanceLog.New(acceptanceEvent{Kind: kind, Rows: s.rows})
	if err != nil {
		return tool.Result{}, err
	}
	if err := agent.WriteEntries(ctx, e); err != nil {
		return tool.Result{}, err
	}
	var b strings.Builder
	for i, row := range s.rows {
		fmt.Fprintf(&b, "%d %s %s", i+1, row.Method, row.Status)
		if row.Reason != "" && row.Status != "blocked" {
			fmt.Fprintf(&b, " (%s)", row.Reason)
		}
		b.WriteByte('\n')
		for j, ref := range row.Receipts {
			if ref.Issue != "" && row.Status != "stale" {
				fmt.Fprintf(&b, "  assertion %d", j+1)
				if ref.Step > 0 {
					fmt.Fprintf(&b, " at browser step %d", ref.Step)
				}
				fmt.Fprintf(&b, ": %s\n", ref.Issue)
			}
		}
		if row.Width > 0 || row.Download || row.ExportFile != "" {
			b.WriteString("  Required browser evidence:")
			if row.Width > 0 {
				fmt.Fprintf(&b, " width %d", row.Width)
			}
			if row.ExportFile != "" {
				fmt.Fprintf(&b, " full download identical to %q after reset", row.ExportFile)
			} else if row.Download {
				b.WriteString(" check a download step with match or bom. For companion files, use exact_file on the unfiltered download and compare scope to the independent saved detail file, even if the page currently shows more")
			}
			b.WriteByte('\n')
		}
		if row.Reason == "no_test" {
			fmt.Fprintln(&b, "  Could not verify the test exit. Run an assertion script or test suite as a single command with no trailing ls, pipe, or echo. Use available tools, no new dependency is needed. Compare its exact final output line.")
		}
		if row.Reason == "partial" {
			fmt.Fprintln(&b, "  Recheck all previous assertions for this id together. Required:", row.Required)
		}
	}
	if kind == "check" && s.unfinished() {
		b.WriteString(s.summary() + "\nUse the correct E number for each item. A changed result requires a fresh check. For different_file compare the complete unfiltered download against the named file. Diagnose scope, columns, order and encoding. Check again after fixing. A failed evidence lookup needs the correct number, not new work. Omit evidence to use the only current result of the method. Inspect the mismatch. Fix the cause and repeat the affected check. Do not weaken requirements. If unsafe or impossible give a blocked reason.")
	}
	if kind == "plan" {
		b.WriteString("Perform the work now. Do one combined assertion run at the end, before page checks. Use git_status/git_diff for inspection. Every bash retires test and file evidence. Page results can be rechecked if unchanged.")
	}
	return tool.TextResult(strings.TrimSpace(b.String()), false), nil
}
