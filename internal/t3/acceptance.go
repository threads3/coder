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
	Window      *sourceWindow `json:"window,omitempty" desc:"Optional web goal check of source coverage or publication date. Use for time-sensitive checks."`
	Derive      *derivation   `json:"derive,omitempty" desc:"Optional independent calculation for a file goal. Recompute one report value from a raw table on each check."`
	Goal        string        `json:"goal" desc:"A concise, observable final outcome in the user's language, not a process step."`
	Method      string        `json:"method" desc:"test (shell assertion or test suite), page (check_page), file (read_file), or web (web_fetch body, not search snippets)."`
	Width       int           `json:"width,omitempty" desc:"Page goal only. Required viewport width if requested (320 to 1920)."`
	Download    bool          `json:"download,omitempty" desc:"Page goal only. Require an actual checked download, not just a visible button."`
	ExportFile  string        `json:"export_file,omitempty" desc:"Page goal only. For download:true alongside a detail CSV, give its workspace-root filename. Compare the full download after reset, every byte."`
	ExportScope string        `json:"export_scope,omitempty" desc:"For download:true without a companion file, describe the row selection, columns and why no saved CSV applies, in the user's language. Do not guess counts before computing them."`
}

type acceptancePlan struct {
	Criteria  []criterion   `json:"criteria" desc:"1 to 8 distinct outcomes. Do not include id. Coder assigns ids in order from 1."`
	Preserve  []string      `json:"preserve,omitempty" desc:"Existing source, independent test or other workspace-relative files that must stay byte-identical throughout this change."`
	Edits     []exactEdit   `json:"edits,omitempty" desc:"For a precise local edit, predict the only allowed text replacements in order. This checks the file, it does not edit it."`
	Supersede []replacement `json:"supersede,omitempty" desc:"Earlier outcomes replaced by the new instruction. Other requirements stay in context by default."`
	Review    bool          `json:"review,omitempty" desc:"Request an isolated second reading of the evidence for complex logic, ambiguity or high-impact changes."`
}

type assertion struct {
	ID         int    `json:"id" desc:"Criterion id, starting at 1. Repeat the id to require several assertions together."`
	Evidence   int    `json:"evidence,omitempty" desc:"Omit for automatic matching to the only current result of this method. Otherwise use the exact number from the result, e.g. 7 for E7."`
	Match      string `json:"match,omitempty" desc:"Exact trimmed test output line, literal file or source text, or literal inspect text/download sample at step. Never copy a hash."`
	Step       int    `json:"step,omitempty" desc:"1-based check_page step for inspect or download."`
	Count      *int   `json:"count,omitempty" desc:"Expected number of matched elements in an inspect step."`
	CSVRows    *int   `json:"csv_rows,omitempty" desc:"Expected CSV data records after the header. Use with csv_columns and match on the same download step. Derive from independent inputs."`
	CSVColumns *int   `json:"csv_columns,omitempty" desc:"Expected number of fields in each CSV record, including the header. Supply with csv_rows."`
	Width      int    `json:"width,omitempty" desc:"Require a page that fits this observed viewport width in CSS pixels."`
	ExactFile  string `json:"exact_file,omitempty" desc:"For a download step only. Compare all bytes with a saved workspace-root CSV, including BOM and line endings."`
	BOM        bool   `json:"bom,omitempty" desc:"Require a single nonempty download with UTF-8 BOM at the specified step."`
	Blocked    string `json:"blocked,omitempty" desc:"Only for a genuine blocker. State why verification cannot run safely. Never a pass."`
}

func (a assertion) checksCSVSize() bool {
	return a.CSVRows != nil || a.CSVColumns != nil
}

type acceptanceCheck struct {
	Checks []assertion `json:"checks" desc:"Give all assertions for each id together. Omitted ids retain their state. Up to 64 assertions. Prefer a few decisive ones per goal."`
}

// A receipt links to the immutable result occurrence, not just a provider
// call id (which can be reused). Never copy raw tool output into a new log.
type receipt struct {
	Anchor     *fileAnchor `json:"anchor,omitempty"`
	Entry      string      `json:"entry"`
	Call       string      `json:"call"`
	Step       int         `json:"step,omitempty"`
	Width      int         `json:"width,omitempty"`
	Count      *int        `json:"count,omitempty"`
	CSVRows    *int        `json:"csv_rows,omitempty"`
	CSVColumns *int        `json:"csv_columns,omitempty"`
	BOM        bool        `json:"bom,omitempty"`
	ExactFile  string      `json:"exact_file,omitempty"`
	Status     string      `json:"status"`
	Issue      string      `json:"issue,omitempty"`
	Line       int         `json:"line,omitempty"` // 1-based line in the trimmed tool output.
	Text       bool        `json:"text,omitempty"`
}

type checkRow struct {
	criterion
	Status   string         `json:"status"`
	Reason   string         `json:"reason,omitempty"`
	Receipts []receipt      `json:"receipts,omitempty"`
	Required map[string]int `json:"required,omitempty"`
}

type acceptanceEvent struct {
	Lost              []string            `json:"changed_requirements,omitempty"`
	Contract          *acceptanceContract `json:"contract,omitempty"`
	Review            *outcomeReview      `json:"review,omitempty"`
	Kind              string              `json:"kind"`
	Call              string              `json:"call,omitempty"`
	Rows              []checkRow          `json:"rows,omitempty"`
	Reason            string              `json:"reason,omitempty"`
	Handoff           *handoffChecks      `json:"handoff,omitempty"`
	Withheld          bool                `json:"withheld,omitempty"`
	WithheldTestClaim bool                `json:"withheld_test_claim,omitempty"`
}

var acceptanceLog = log.Register[acceptanceEvent]("coder.acceptance", func(e acceptanceEvent) error {
	switch e.Kind {
	case "handoff":
		if e.Handoff != nil && len(e.Rows) == 0 {
			return nil
		}
	case "unverified":
		if e.Reason != "" && len(e.Rows) == 0 {
			return nil
		}
	case "inspection":
		if e.Review != nil && len(e.Rows) == 0 {
			return nil
		}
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

func (f workspaceFiles) planTool() tool.Tool {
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
			row.ExportScope = strings.TrimSpace(row.ExportScope)
			if row.ExportScope != "" {
				if !shortLabel(row.ExportScope) {
					return tool.TextResult("Use a single line of at most 200 characters for export_scope.", true), nil
				}
				row.Download = true
			}
			if !shortLabel(row.Goal) || seen[row.Goal] || !slices.Contains([]string{"test", "page", "file", "web"}, row.Method) {
				return tool.TextResult("Use distinct single-line goals up to 200 characters and a method of test, page, web or file.", true), nil
			}
			if row.Window != nil {
				if row.Method != "web" {
					return tool.TextResult("Only web goals can have a source window.", true), nil
				}
				if err := row.Window.validate(); err != nil {
					return tool.TextResult(err.Error(), true), nil
				}
			}
			if row.Width != 0 && (row.Width < 320 || row.Width > 1920) ||
				row.ExportFile != "" && !csvName(row.ExportFile) ||
				row.Method != "page" && (row.Download || row.ExportFile != "" || row.Width != 0) {
				return tool.TextResult("Use width (320 to 1920), download and export_file (a workspace-root CSV) or export_scope only on page goals.", true), nil
			}
			if row.Download && row.ExportFile == "" && row.ExportScope == "" {
				return tool.TextResult("Plan not saved. Define the export coverage for every download. When a companion detail CSV is part of the deliverables, use its name as export_file and test the full export after reset. Otherwise supply export_scope with the intended rows, columns and why the scope differs. Derive this from the request and independent inputs. Resend the full plan alone.", true), nil
			}
			seen[row.Goal] = true
			s.rows = append(s.rows, checkRow{criterion: row, Status: "pending"})
		}
		if !s.handoff.covers(s.rows) {
			return tool.TextResult("Plan not saved. Keep the transferred verification methods for the applicable outcomes."+s.handoff.required()+" Resend the complete plan, or explain the scope change without claiming verification.", true), nil
		}
		if err := s.setContract(ctx, f.forCall(c), in); err != nil {
			return tool.TextResult("Plan not saved. "+err.Error()+". Revise the check or use ordinary tools under the existing permissions.", true), nil
		}
		return s.commit(ctx, "plan")
	})
}

func csvName(name string) bool {
	return shortLabel(name) && workspaceBaseName(name) && strings.EqualFold(filepath.Ext(name), ".csv")
}

func compactLabel(v string, n int) string {
	r := []rune(strings.Join(strings.Fields(v), " "))
	return string(r[:min(n, len(r))])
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
		s.checkContract(ctx, f.forCall(c))
		s.scheduleReview()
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
			if !shortLabel(reason) || len(row.Receipts) > 0 || row.Status == "blocked" || a.Evidence != 0 || a.Step != 0 || a.Match != "" || a.checksCSVSize() || a.Width != 0 || a.ExactFile != "" || a.BOM || a.Count != nil {
				return fmt.Errorf("for a blocked criterion give just id and a short reason")
			}
			row.Status, row.Reason = "blocked", reason
			continue
		}
		method := row.Method
		if method == "test" && s.handoff == nil && (a.Step > 0 || a.Count != nil || a.checksCSVSize() || a.BOM || a.Width > 0 || a.ExactFile != "") {
			method = "page"
		}
		if method == "file" && a.Evidence > 0 && a.Evidence <= len(s.evidence) && s.evidence[a.Evidence-1].method == "test" {
			method = "test"
		}
		if a.Evidence == 0 {
			if method == "file" && s.onlyTest() {
				method = "test"
			}
			start := s.retired
			if method == "web" {
				start = 0
			}
			for j := start; j < len(s.evidence); j++ {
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
		ev.scoped = row.ExportScope != ""
		if ev.method == "page" && ev.problem == "" {
			pages[a.ID] = append(pages[a.ID], ev)
			if a.Step == 0 && a.Count == nil && !a.checksCSVSize() && a.Match == "" && a.Width == 0 && !a.BOM && a.ExactFile == "" {
				// A bare reference can satisfy a concrete, predeclared check.
				// Without an explicit comparison it is never a pass.
				if row.Width != 0 || row.ExportFile != "" {
					continue
				}
			}
		}
		status, reason, line := ev.evaluate(a)
		if status == "passed" && row.Window != nil {
			if issue, detail := row.Window.check(ev.text, ev.retrieved); issue != "" {
				status, reason = "failed", issue
				s.details = append(s.details, fmt.Sprintf("Goal %d: %s", a.ID, detail))
			}
		}
		row.Receipts = append(row.Receipts, receipt{
			Anchor: anchorFor(ev, line),
			Entry:  ev.entry, Call: ev.call, Step: a.Step, Width: a.Width, Count: a.Count, Line: line,
			CSVRows: a.CSVRows, CSVColumns: a.CSVColumns,
			BOM: a.BOM, Text: strings.TrimSpace(a.Match) != "", ExactFile: a.ExactFile, Status: status, Issue: reason,
		})
		if status == "passed" || reason == "different_file" || reason == "overflow" || reason == "match" || reason == "count" || reason == "download" || reason == "csv_size" {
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
	if a.checksCSVSize() {
		counts["CSV size"]++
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
	event := acceptanceEvent{Kind: kind, Rows: s.rows}
	if kind == "plan" {
		event.Contract = s.contract
	} else {
		event.Review = s.review
		event.Lost = s.lost
	}
	e, err := acceptanceLog.New(event)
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
			} else if row.ExportScope != "" {
				fmt.Fprintf(&b, " scope %q. Use exact_file or match sample content. For a download with csv metadata include expected csv_rows (excluding header) and csv_columns in that match. State the limits of a sample.", row.ExportScope)
			} else if row.Download {
				b.WriteString(" check a download step with match or bom. For companion files, use exact_file on the unfiltered download and compare scope to the independent saved detail file, even if the page currently shows more")
			}
			b.WriteByte('\n')
		}
		if row.Reason == "csv_size" {
			b.WriteString("  Check the expected data rows (exclude header) and columns against independent inputs for this filter. Supply csv_rows and csv_columns together with match on the download step. Correct the work or the reference if needed. A sample cannot prove the size.\n")
		}
		if row.Reason == "partial" {
			fmt.Fprintln(&b, "  Recheck all previous assertions for this id together. Required:", row.Required)
		}
	}
	if kind == "plan" {
		for i, ev := range s.evidence {
			if ev.method == "web" {
				fmt.Fprintf(&b, "Web source E%d: %s\n", i+1, ev.path)
			}
		}
	}
	for _, detail := range s.details {
		fmt.Fprintln(&b, detail)
	}
	if kind == "check" && s.waitingReview() {
		b.WriteString("Observations matched. An independent check against the original requirements is pending.")
	} else if kind == "check" && s.unfinished() {
		b.WriteString(s.summary() + s.repairAdvice())
	} else if kind == "check" && !slices.ContainsFunc(s.rows, func(row checkRow) bool { return row.Status != "passed" }) {
		// A long run can put the system guidance far from the actual
		// decision. Explain the cost of another command at the decision
		// point, without suppressing tools needed for any remaining work.
		b.WriteString("All planned checks have current evidence. If the request is fulfilled, deliver now and state any limits. A new shell command (even git status or another test) invalidates these checks. For requested Git inspection use git_status or git_diff if available. If further edits are required, verify the saved version again.")
	}
	if kind == "plan" {
		b.WriteString("Perform the work now. For a one-off data check, prefer a single direct interpreter invocation with assertions that read back the saved output (e.g. python3 - with a quoted heredoc). Avoid shell setup, cd, and trailing echo in this check. Run all final tests in ONE command joined by && before page checks. Cite their separate output lines from that same E number. Use git_status/git_diff for inspection. Every bash retires test and file evidence. Page results can be rechecked if unchanged.")
	}
	return tool.TextResult(strings.TrimSpace(b.String()), false), nil
}

// Distinguish an invalid comparison from a failed deliverable. In
// particular, running each missing test separately retires the last one.
func (s acceptanceState) repairAdvice() string {
	var tests, step, file bool
	for _, row := range s.rows {
		switch row.Status {
		case "failed", "stale":
			tests = tests || row.Reason == "no_test" || row.Method == "test" && row.Status == "stale"
			step = step || row.Reason == "step"
			file = file || row.Reason == "different_file"
		}
	}
	var b strings.Builder
	for _, row := range s.rows {
		switch row.Reason {
		case "match":
			b.WriteString("\nUse one exact trimmed output line for each test comparison. For a saved file, use a short literal excerpt from read_file. Do not rerun an already successful validator just to change the assertion.")
		case "value":
			b.WriteString("\nThe saved value differs from an independent calculation. Check the source filter and units, correct the result if in scope, read it and compare again.")
		case "source":
			b.WriteString("\nA pinned input or independent test changed or is inaccessible. Inspect the difference. Never overwrite user changes to force a pass.")
		case "target":
			b.WriteString("\nRead the saved target via read_file and check its actual value. The planned capture must identify exactly one complete number.")
		case "scope_change":
			b.WriteString("\nThe result differs outside the planned replacement or the edit is incomplete. Check the current diff and preserve unrelated user changes.")
		}
	}
	if tests {
		b.WriteString("\nRun all safe final tests in ONE bash call, e.g. suiteA && suiteB. Separate calls invalidate one another. No trailing listing, hash command, pipe or echo. Cite each actual output line using the SAME new evidence number. Do not repeat side effects.")
	}
	if step {
		b.WriteString("\nSpecify the exact 1-based step within the recorded browser result for each inspect or download assertion. A missing step alone does not require another browser run.")
	}
	if file {
		b.WriteString("\nCompare the unfiltered download after reset against the named file. Check scope, columns, order and encoding.")
	}
	b.WriteString("\nFix the cause and recheck affected ids without weakening requirements. If only a reference was wrong, correct it using existing evidence. For unchanged browser inputs reuse the page evidence number. The host will check the files. If unsafe or impossible, give a blocked reason.")
	return b.String()
}
