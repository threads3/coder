package t3

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/threads3/threads3/agent"
	"github.com/threads3/threads3/durable"
	"github.com/threads3/threads3/log"
	"github.com/threads3/threads3/schema"
	"github.com/threads3/threads3/tool"
)

type acceptanceState struct {
	sources                       []webSource
	fetches                       map[string]webSource
	webDenied, searched           bool
	declinedHosts                 []string
	webFailures                   int
	revisions, supplied           []revision
	diverged                      []string
	batchRevisions                []revision
	previous                      []string
	readbacks                     map[string]string
	baseline                      []inspection
	readback                      *observation
	reference, testFiles          []fileReading
	lost                          []string
	request                       string
	prior                         []priorGoal
	contract                      *acceptanceContract
	details                       []string
	review                        *outcomeReview
	reviews                       int
	handoff                       *handoffChecks
	proof                         turnProof
	retryReason, unverified       string
	withheldTestClaim, chinese    bool
	rows                          []checkRow
	pages                         map[string]pageInputs
	verifyPage                    func(map[string]string) bool
	evidence                      []observation
	calls                         []schema.Block
	changes                       []string
	retired                       int
	retries                       int
	declined                      bool
	retrying                      bool
	batches, edits, reads         int
	deferred, compared, recovered bool
	complex, supervising          bool
}

type observation struct {
	entry, call, method, text, problem string
	path, command, retrieved           string
	scoped                             bool
	verifyPage                         func(map[string]string) bool
	digests                            map[string]string
	comparisons                        []downloadComparison
}

// Project only the active path of the current user turn. Model-visible
// compaction, repeated provider IDs, resume and branch forks cannot turn a
// receipt from another tool occurrence into fresh evidence.
func projectAcceptance(entries []log.Entry) (acceptanceState, error) {
	var s acceptanceState
	start := 0
	for i := len(entries) - 1; i >= 0; i-- {
		if !log.Message.Is(entries[i]) {
			continue
		}
		m, err := log.Message.Decode(entries[i])
		if err != nil {
			return s, err
		}
		if isSemanticReviewUserBoundary(m) {
			start = i + 1
			text := schema.Text(m.Content)
			if _, current, ok := strings.Cut(text, ProjectHandoffInstruction); ok {
				text = current
			}
			s.chinese = containsHan(text)
			s.request = schema.Text(m.Content)
			s.prior, err = previousGoals(entries[:i])
			if err != nil {
				return s, err
			}
			s.previous = previousRequests(entries[:i])
			break
		}
	}
	for _, e := range entries[start:] {
		switch e.Type {
		case sourceLog.Name():
			src, err := sourceLog.Decode(e)
			if err != nil {
				return s, err
			}
			if s.fetches == nil {
				s.fetches = map[string]webSource{}
			}
			s.fetches[src.Call] = src
		case revisionLog.Name():
			change, err := revisionLog.Decode(e)
			if err != nil {
				return s, err
			}
			if change.Before == "" {
				// A file the model supplied verbatim is context for a test,
				// never proof of a change to an existing document.
				if len(s.supplied) < contractFiles {
					s.supplied = append(s.supplied, change)
				}
				continue
			}
			s.diverged = slices.DeleteFunc(s.diverged, func(path string) bool { return path == change.Path })
			if change.Recheck {
				if change.Before != change.After {
					s.diverged = append(s.diverged, change.Path)
				}
				continue
			}
			s.batchRevisions = append(s.batchRevisions, change)
			if len(s.revisions) < 64 {
				s.revisions = append(s.revisions, change)
			}
		case pageInputLog.Name():
			snapshot, err := pageInputLog.Decode(e)
			if err != nil {
				return s, err
			}
			if s.pages == nil {
				s.pages = map[string]pageInputs{}
			}
			s.pages[snapshot.Call] = snapshot
		case acceptanceLog.Name():
			event, err := acceptanceLog.Decode(e)
			if err != nil {
				return s, err
			}
			switch event.Kind {
			case "handoff":
				s.handoff = event.Handoff
				if event.Handoff == nil {
					return s, fmt.Errorf("missing handoff requirements")
				}
				s.previous = handoffRequests(s.request)
				s.prior = event.Handoff.Prior
				if _, current, ok := strings.Cut(s.request, ProjectHandoffInstruction); ok {
					s.request = current
				}
			case "unverified":
				s.unverified = event.Reason
				s.withheldTestClaim = event.WithheldTestClaim
			case "inspection":
				s.review = event.Review
				s.reviews++
			case "plan", "check":
				s.rows = event.Rows
				s.lost = event.Lost
				s.compared = event.Kind == "check"
				if event.Kind == "plan" {
					s.contract = event.Contract
				}
				s.review = event.Review
				if event.Review != nil && event.Review.Status != "pending" {
					s.reviews++
				}
			case "retry":
				s.retries++
				s.retryReason = event.Reason
				s.retrying = true
			case "change":
				s.readback = nil
				if len(s.rows) > 0 || s.review != nil && s.review.Status == "verified" {
					s.review = nil
				}
				for i := range s.rows {
					row := &s.rows[i]
					if row.Method != "web" && (row.Status == "passed" || row.Status == "failed") {
						row.Status, row.Reason = "stale", "changed"
					}
				}
				s.changes = append(s.changes, event.Call)
				s.retired = len(s.evidence)
				s.compared = false
			}
		case log.Message.Name():
			m, err := log.Message.Decode(e)
			if err != nil {
				return s, err
			}
			if m.Role == schema.RoleAssistant {
				s.calls = nil
				for _, b := range m.Content {
					if b.Source == invalidCallSource {
						s.recovered = true
					}
					if b.Type == schema.BlockToolUse {
						s.calls = append(s.calls, b)
					}
				}
				if len(s.calls) > 0 {
					s.retrying = false
				}
			} else if m.Role == schema.RoleUser {
				s.results(e.ID, m.Content)
				if len(s.calls) > 0 {
					s.batches++
				}
				s.calls = nil
				s.changes = nil
				s.batchRevisions = nil
				s.pages = nil
				s.fetches = nil
			}
		}
	}
	for i := 0; i < s.retired; i++ {
		if s.evidence[i].method != "web" && s.evidence[i].problem == "" {
			s.evidence[i].problem = "changed"
		}
	}
	return s, nil
}

func (s *acceptanceState) results(entry string, blocks []schema.Block) {
	possibleChanges := 0
	// Multiple file reads in one batch do not invalidate each other.
	// Never use this shortcut for an unordered read and edit.
	ordered := len(blocks) == 1 || len(blocks) == len(s.calls) && !slices.ContainsFunc(s.calls, func(c schema.Block) bool { return c.ToolName != "read_file" })
	for i, b := range blocks {
		if b.Type != schema.BlockToolResult {
			continue
		}
		if b.Source == deferredSource {
			s.deferred = true
			continue
		}
		switch b.ToolName {
		case "bash", "execute", "check_page", "create_table_report", "apply_patch":
			s.complex = true
			if b.ToolName == "bash" && i < len(s.calls) {
				var args struct {
					Background bool `json:"run_in_background"`
				}
				input := s.calls[i].Input
				if len(b.Input) > 0 {
					input = b.Input
				}
				if json.Unmarshal(input, &args) == nil && args.Background {
					s.supervising = true
				}
			}
		case "write_file", "edit_file", "delete":
			s.edits++
		case "read_file":
			s.reads++
		case planAcceptance:
			// A plan submitted in a batch may fail before it is saved.
			// Keep the normal early checkpoint available in that case.
			s.complex = true
		case "bash_output", "kill_process", "list_processes":
			// Never interrupt supervision or termination of an active process.
			s.supervising = true
		}
		output := strings.TrimSpace(schema.Text(b.Content))
		declined := b.Source != "" || b.IsError && (strings.HasPrefix(output, "tool call rejected") || strings.HasPrefix(output, "tool call denied by policy"))
		if declined && b.ToolName != "web_fetch" && b.ToolName != "web_search" {
			s.declined = true
		}
		if i >= len(s.calls) {
			continue
		}
		call := s.calls[i]
		if call.ToolCallID == "" || call.ToolCallID != b.ToolCallID || call.ToolName != b.ToolName {
			continue
		}
		input := call.Input
		if len(b.Input) > 0 {
			input = b.Input
		}
		var shell shellResult
		if (b.ToolName == "bash" || b.ToolName == "execute") && !declined && !b.IsError {
			shell = inspectShell(input, output)
			if !s.proof.changed && !shell.wrote && !shell.tested && shell.exit == "" && shell.problem != "unknown" &&
				len(s.baseline) < 2 && strings.TrimSpace(shell.text) != "" {
				var args struct{ Command string }
				if json.Unmarshal(input, &args) == nil {
					s.baseline = append(s.baseline, inspection{reviewExcerpt(args.Command), reviewExcerpt(shell.text)})
				}
			}
		}
		if !declined && mayInvalidateTest(b.ToolName, input) {
			possibleChanges++
		}
		if b.ToolName == "web_fetch" || b.ToolName == "web_search" {
			s.observeWeb(entry, b, input, declined)
			continue
		}
		s.proof.observe(b, input, shell, declined)
		if (b.ToolName == "bash" || b.ToolName == "execute") && !declined && !b.IsError && (shell.problem == "" || shell.problem == "no_test") {
			for _, r := range s.batchRevisions {
				if r.Call == b.ToolCallID && r.After != "" && r.Before != r.After {
					s.proof.changed = true
					s.proof.written = append(s.proof.written, r.Path)
				}
			}
		}
		if !declined && !b.IsError && b.ToolName == "read_file" {
			s.rememberRead(observedPath(input), output)
		}
		if len(s.rows) == 0 {
			s.captureReadback(entry, b, input, output, shell, declined, ordered)
			continue
		}
		ev := observation{entry: entry, call: b.ToolCallID, text: output}
		switch b.ToolName {
		case "bash", "execute":
			ev.method = "test"
			var args struct{ Command string }
			if json.Unmarshal(input, &args) == nil {
				ev.command = args.Command
			}
		case "read_file":
			ev.method = "file"
			ev.path = observedPath(input)
		case "check_page":
			ev.method = "page"
			ev.digests = s.pages[b.ToolCallID].Digests
			ev.comparisons = s.pages[b.ToolCallID].Comparisons
		default:
			continue
		}
		switch {
		case declined:
			ev.problem = "not_run"
		case b.IsError:
			ev.problem = "tool_error"
		case len(s.changes) > 1 || len(s.changes) == 1 && s.changes[0] != b.ToolCallID:
			ev.problem = "concurrent"
		case ev.method == "test":
			ev.text, ev.problem = shell.text, shell.problem
			if ev.problem == "unknown" {
				ev.problem = "exit"
			} else if ev.problem == "" && s.handoff != nil && !shell.tested {
				// A readback or shell status cannot stand in for an
				// independent behavior check on the receiving machine.
				ev.problem = "no_test"
			}
		}
		s.evidence = append(s.evidence, ev)
	}
	if possibleChanges > 1 {
		// Calls in one batch have no ordering guarantee. This also
		// applies when no plan was saved and no change events exist.
		s.proof.tested, s.proof.removed = false, false
	}
}

// Record potential mutations at the actual execution boundary. Decisions
// that stop before execution (including approval notes) never get here.
// Shell commands can edit arbitrary files, even on nonzero exit. Keep the
// last isolated shell result and observations collected after it.
func observeChanges(next agent.ToolHandler) agent.ToolHandler {
	return func(c durable.Ctx, call *agent.ToolCall) (agent.ToolOutcome, error) {
		out, err := next(c, call)
		if err != nil || out.ResultSource != "" || !mayChange(call) {
			return out, err
		}
		rt := agent.RuntimeOf(c)
		if rt == nil {
			return out, nil
		}
		for i := len(rt.Entries) - 1; i >= 0; i-- {
			e := rt.Entries[i]
			if log.Message.Is(e) {
				m, err := log.Message.Decode(e)
				if err != nil {
					return out, err
				}
				if isSemanticReviewUserBoundary(m) {
					break
				}
			}
			if acceptanceLog.Is(e) {
				event, err := acceptanceLog.Decode(e)
				if err != nil {
					return out, err
				}
				if event.Kind == "defer" {
					break
				}
				out.Entries = append(out.Entries, acceptanceLog.MustNew(acceptanceEvent{Kind: "change", Call: call.ID}))
				break
			}
		}
		return out, nil
	}
}

func readOnlyTask(input json.RawMessage) bool {
	var in semanticReviewTaskInput
	return json.Unmarshal(input, &in) == nil && (in.SubagentType == SemanticReviewSubagent || in.SubagentType == "explore")
}

func mayChange(call *agent.ToolCall) bool {
	switch call.Name {
	case "check_page", "git_status", "git_diff", "git_log", "todo_write":
		return false
	case "task":
		return !readOnlyTask(call.Input)
	}
	return call.Tool != nil && call.Tool.Spec().Effect != tool.EffectReadOnly
}

func (ev observation) evaluate(a assertion) (string, string, int) {
	switch ev.problem {
	case "changed", "concurrent":
		return "stale", ev.problem, 0
	case "not_run":
		return "blocked", ev.problem, 0
	case "":
	default:
		return "failed", ev.problem, 0
	}
	match := strings.TrimSpace(a.Match)
	if utf8.RuneCountInString(match) > 300 {
		return "failed", "match", 0
	}
	if ev.method == "page" {
		status, issue := ev.pageAssertion(a, match)
		return status, issue, 0
	}
	if a.Step != 0 || a.Width != 0 || a.BOM || a.ExactFile != "" || a.Count != nil || a.checksCSVSize() || match == "" || strings.ContainsAny(match, "\n\r") {
		return "failed", "match", 0
	}
	n := 0
	for line := range strings.SplitSeq(ev.text, "\n") {
		n++
		if ev.method == "web" && literalMatch(line, match) {
			return "passed", "", n
		}
		if ev.method == "file" {
			// read_file numbers lines. The line number is not file content.
			if _, value, ok := strings.Cut(line, "\t"); ok && literalMatch(value, match) {
				return "passed", "", n
			}
		} else if ev.method == "test" && strings.TrimSpace(line) == match && !strings.HasPrefix(match, "[exit code:") {
			return "passed", "", n
		}
	}
	return "failed", "match", 0
}

type pageObservation struct {
	Step, ViewportWidth, ScrollWidth int
	Action, Text                     string
	Matches                          *int
	Download                         *struct {
		Count, Bytes   int
		BOM            bool `json:"utf8_bom"`
		Sample, SHA256 string
		CSV            *struct {
			Rows    *int `json:"data_rows"`
			Columns int
		}
	}
}

type pageResult struct {
	OK             bool
	Width, Blocked int
	Initial        pageObservation
	Observations   []pageObservation
	Errors         []string
}

func (ev observation) pageResult() (pageResult, bool) {
	var page pageResult
	err := json.Unmarshal([]byte(ev.text), &page)
	return page, err == nil && page.OK && page.Blocked == 0 && len(page.Errors) == 0
}

func (ev observation) pageAssertion(a assertion, match string) (string, string) {
	page, ok := ev.pageResult()
	if !ok {
		return "failed", "tool_error"
	}
	if a.Width < 0 {
		return "failed", "width"
	}
	if a.Width != 0 {
		seen := false
		fits := func(width, scroll int) bool {
			if width != a.Width {
				return true
			}
			seen = true
			return scroll > 0 && scroll <= width
		}
		if !fits(page.Width, page.Initial.ScrollWidth) {
			return "failed", "overflow"
		}
		for _, o := range page.Observations {
			if !fits(o.ViewportWidth, o.ScrollWidth) {
				return "failed", "overflow"
			}
		}
		if !seen {
			return "failed", "width"
		}
		if a.Step == 0 && match == "" && a.Count == nil && !a.checksCSVSize() && !a.BOM && a.ExactFile == "" {
			return "passed", ""
		}
	}
	if a.Step < 1 || a.Step > len(page.Observations) {
		return "failed", "step"
	}
	step := page.Observations[a.Step-1]
	if step.Step != a.Step || a.Width != 0 && step.ViewportWidth != a.Width {
		return "failed", "step"
	}
	// A width-only assertion can name the action after which layout matters.
	// It checks the measured viewport, not the text or bytes of that action.
	if a.Width > 0 && match == "" && a.Count == nil && !a.checksCSVSize() && !a.BOM && a.ExactFile == "" {
		return "passed", ""
	}
	switch step.Action {
	case "inspect":
		if a.BOM || a.checksCSVSize() || a.ExactFile != "" || match == "" && a.Count == nil {
			return "failed", "match"
		}
		if a.Count != nil && (step.Matches == nil || *step.Matches != *a.Count) {
			return "failed", "count"
		}
		if !literalMatch(step.Text, match) {
			return "failed", "match"
		}
	case "download":
		d := step.Download
		if d == nil || d.Count != 1 || d.Bytes <= 0 || a.Count != nil || a.BOM && !d.BOM || match == "" && !a.BOM && a.ExactFile == "" || !literalMatch(d.Sample, match) {
			return "failed", "download"
		}
		// A sample and its totals must refer to the same download. Never
		// infer zero rows from an unparseable CSV or an older observation.
		scopedSample := ev.scoped && d.CSV != nil && match != "" && a.ExactFile == ""
		if (scopedSample || a.checksCSVSize()) && (d.CSV == nil || d.CSV.Rows == nil ||
			a.CSVRows == nil || a.CSVColumns == nil || *d.CSV.Rows < 0 || d.CSV.Columns < 1 ||
			*a.CSVRows != *d.CSV.Rows || *a.CSVColumns != d.CSV.Columns) {
			return "failed", "csv_size"
		}
		if a.ExactFile != "" && (!csvName(a.ExactFile) || len(d.SHA256) != 64 || ev.verifyPage == nil || !ev.verifyPage(map[string]string{a.ExactFile: d.SHA256})) {
			return "failed", "different_file"
		}
	default:
		return "failed", "step"
	}
	return "passed", ""
}

func (s acceptanceState) unfinished() bool {
	for _, r := range s.rows {
		if r.Status != "passed" && r.Status != "blocked" {
			return true
		}
	}
	return false
}

func (s acceptanceState) summary() string {
	var b strings.Builder
	b.WriteString("\nCurrent acceptance ids:")
	for i, r := range s.rows {
		fmt.Fprintf(&b, " %d=%s/%s", i+1, r.Method, r.Status)
		if r.Reason != "" && r.Status != "blocked" {
			fmt.Fprintf(&b, "(%s)", r.Reason)
		}
	}
	b.WriteString(". Evidence numbers since the last possible edit:")
	for i := 0; i < len(s.evidence); i++ {
		if i < s.retired && s.evidence[i].method == "web" {
			fmt.Fprintf(&b, " E%d=web", i+1)
		}
		if i < s.retired && s.evidence[i].method == "page" && s.evidence[i].problem == "changed" && len(s.evidence[i].digests) > 0 {
			fmt.Fprintf(&b, " E%d=page(if unchanged)", i+1)
		}
	}
	for i := s.retired; i < len(s.evidence); i++ {
		ev := s.evidence[i]
		fmt.Fprintf(&b, " E%d=%s", i+1, ev.method)
		if ev.problem != "" {
			fmt.Fprintf(&b, "(%s)", ev.problem)
		}
	}
	return b.String()
}
