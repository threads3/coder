package t3

import (
	"encoding/json"
	"path"
	"strings"

	"github.com/threads3/coder/internal/claims"
	"github.com/threads3/threads3/schema"
)

// turnProof is rebuilt from paired calls and durable results in this turn.
// Even when the model skipped planning, a proposal, a previous agent's
// narrative and an operator's substitute answer are never executions.
type turnProof struct {
	observed, changed, edited, editedShell bool
	tested, removed, testAttempt, scoped   bool
	commit, push, uncertain                bool
	written                                []string
	otherWrites                            bool
	runners                                []string
	problem, failedExit                    string
}

func mayInvalidateTest(name string, input json.RawMessage) bool {
	switch name {
	case "bash", "execute", "write_file", "edit_file", "apply_patch", "delete", "create_table_report":
		return true
	case "task":
		return !readOnlyTask(input)
	}
	return false
}

func (p *turnProof) observe(result schema.Block, input json.RawMessage, ran shellResult, declined bool) {
	switch result.ToolName {
	case planAcceptance, checkAcceptance, "todo_write":
		return
	}
	if declined {
		p.problem = "not_run"
		return
	}
	shell := result.ToolName == "bash" || result.ToolName == "execute"
	if len(result.Input) > 0 {
		p.edited = true
		p.editedShell = p.editedShell || shell
	}
	modifies := mayInvalidateTest(result.ToolName, input)
	if result.ToolName == "task" && !modifies {
		// A returned review is an observation for a review-only request.
		// It cannot prove an edit, a test run, or a handoff check. Ignore
		// rejected duplicates without losing an earlier valid report.
		if !result.IsError && reviewReturned(input, schema.Text(result.Content)) {
			p.observed = true
		}
		return
	}
	if modifies {
		// A failed command can still change a file. A prior successful
		// validation does not cover the resulting version.
		p.tested, p.removed = false, false
	}
	if result.IsError {
		p.problem, p.failedExit = "failed", ""
		return
	}
	if result.ToolName == "task" {
		// A delegated agent's text cannot prove a write or test. Require
		// independent evidence from the workspace the parent can inspect.
		return
	}
	if shell {
		p.testAttempt = p.testAttempt || ran.attempted
		switch ran.problem {
		case "exit":
			p.problem, p.failedExit = "failed", ran.exit
			return
		case "unknown":
			p.uncertain = true
			p.problem = "unknown"
			return
		}
		p.tested, p.removed = ran.tested, ran.removed
		p.scoped = ran.tested && !ran.suite
		p.commit, p.push = p.commit || ran.commit, p.push || ran.push
		p.runners = ran.runners
		p.changed = p.changed || ran.wrote
		p.otherWrites = p.otherWrites || ran.wrote
		if p.tested {
			p.problem = ""
		}
		if !ran.checked && !ran.wrote && !ran.commit && !ran.push {
			return
		}
	} else if modifies {
		p.changed = true
		p.removed = result.ToolName == "delete"
		switch result.ToolName {
		case "write_file", "edit_file":
			var dest struct{ Path string }
			if json.Unmarshal(input, &dest) == nil && dest.Path != "" {
				p.written = append(p.written, path.Clean(dest.Path))
			}
		case "apply_patch", "create_table_report":
			// The result may span multiple files. A single path is not
			// sufficient to disprove a named write in that case.
			p.otherWrites = true
		}
	}
	p.observed = true
}

func reviewReturned(input json.RawMessage, output string) bool {
	var in semanticReviewTaskInput
	var report struct {
		Verdict, Summary string
		Findings         []json.RawMessage
	}
	if json.Unmarshal(input, &in) != nil || in.SubagentType != SemanticReviewSubagent ||
		json.Unmarshal([]byte(output), &report) != nil || strings.TrimSpace(report.Summary) == "" || report.Findings == nil {
		return false
	}
	return report.Verdict == "pass" || report.Verdict == "concerns" || report.Verdict == "inconclusive"
}

// Completion checks can withhold a claim but cannot confer a checklist
// pass. Only check_acceptance and matching, current receipts can do that.
func (s acceptanceState) verificationGap(c completionClaims) string {
	p := s.proof
	if s.waitingReview() || len(s.rows) == 0 && s.review != nil && s.review.Status != "verified" {
		return "incomplete"
	}
	if len(s.prior) > 0 && p.changed && len(s.rows) == 0 && s.review == nil && c.any() {
		return "incomplete"
	}
	if len(s.sources) == 0 && (s.webDenied || s.webFailures > 0 || s.searched) && (c.verified || c.complete && !p.observed) {
		if s.webDenied {
			return "not_run"
		}
		return "incomplete"
	}
	if c.any() && p.uncertain {
		return "unknown"
	}
	if c.cleanup && !p.removed {
		if p.editedShell {
			return "edited"
		}
		return "cleanup"
	}
	if c.any() && p.problem == "not_run" {
		return "not_run"
	}
	if c.any() && p.problem == "failed" && !s.passed() {
		return "failed"
	}
	if c.complete && p.testAttempt && !p.tested && !s.passed() {
		return "tests"
	}
	if c.tests && !p.supportsTests(c) {
		if c.allTests && p.tested && p.scoped {
			return "scope"
		}
		return "tests"
	}
	// A reviewed readback can support a scoped verification statement.
	// Claims about running tests still require test evidence above.
	inspected := len(s.rows) == 0 && s.readback != nil && s.review != nil && s.review.Status == "verified"
	if c.verified && !p.tested && !s.passed() && !inspected && (len(s.sources) == 0 || p.changed || len(s.rows) != 0) {
		return "incomplete"
	}
	if c.commit && !p.commit || c.push && !p.push {
		return "git"
	}
	if c.write && (!p.changed || !p.supportsWrites(c.files)) {
		if p.edited {
			return "edited"
		}
		return "change"
	}
	if s.handoff != nil && !s.handoff.covers(s.rows) {
		return "handoff"
	}
	for _, r := range s.rows {
		if r.Status != "passed" {
			return "incomplete"
		}
	}
	if c.complete && p.editedShell && !s.passed() {
		return "edited"
	}
	if c.complete && !p.observed && len(s.sources) == 0 {
		return "unobserved"
	}
	return ""
}

func (s acceptanceState) passed() bool {
	if len(s.rows) == 0 || s.waitingReview() {
		return false
	}
	for _, r := range s.rows {
		if r.Status != "passed" {
			return false
		}
	}
	return true
}

func (s acceptanceState) needsVerification() bool {
	return s.inspectRevision() || s.review != nil && s.review.Status != "verified" || (s.handoff != nil || len(s.rows) > 0) && !s.passed() || len(s.prior) > 0 && s.proof.changed || s.proof.edited || s.proof.uncertain || s.proof.problem != ""
}

func (p turnProof) supportsTests(c completionClaims) bool {
	if !p.tested || c.allTests && p.scoped {
		return false
	}
	for _, required := range c.runners {
		if required == "" {
			continue
		}
		matched := false
		for _, runner := range p.runners {
			if claims.TestRunnerSatisfiesClaim(runner, required) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

// Reject a concrete destination that disagrees with every successful
// write. An approval edit must not leave the proposed path in the proof.
func (p turnProof) supportsWrites(files []string) bool {
	if p.otherWrites {
		return true
	}
	for _, file := range files {
		matched := false
		for _, actual := range p.written {
			if actual == path.Clean(file) || !strings.Contains(file, "/") && path.Base(actual) == file {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}
