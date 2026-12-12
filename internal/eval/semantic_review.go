package eval

import (
	"encoding/json"
	"errors"
	"io"
	"strings"

	"github.com/threads3/coder/internal/t3"
)

// SemanticReviewReport is the strict machine-readable answer contract of the
// product's semantic_review sub-agent. The reviewer is prompt-shaped rather
// than schema-enforced in v0, so preserving malformed output as a first-class
// count is part of the experiment: a reviewer that cannot follow its output
// contract is not evidence that semantic review happened.
type SemanticReviewReport struct {
	Verdict  string                  `json:"verdict"`
	Summary  string                  `json:"summary,omitempty"`
	Findings []SemanticReviewFinding `json:"findings"`
}

// SemanticReviewFinding is one actionable review observation. Evidence is a
// required string because the purpose of the loop is to force repository-backed
// semantic reasoning rather than generic style advice or benchmark guesswork.
type SemanticReviewFinding struct {
	Severity       string `json:"severity"`
	Category       string `json:"category"`
	Evidence       string `json:"evidence"`
	Recommendation string `json:"recommendation"`
	Confidence     string `json:"confidence"`
}

// SemanticReviewEvidence summarizes all parent-level delegations to the
// semantic reviewer in one invocation. The count partition is intentional:
// invocations = completed + failed + malformed + incomplete. Evaluators can
// therefore distinguish "the model did not delegate" from "it delegated but
// the reviewer did not produce a trustworthy report".
type SemanticReviewEvidence struct {
	Invocations      int                    `json:"invocations"`
	Completed        int                    `json:"completed"`
	Failed           int                    `json:"failed"`
	Malformed        int                    `json:"malformed"`
	Incomplete       int                    `json:"incomplete"`
	Findings         int                    `json:"findings"`
	BlockingFindings int                    `json:"blocking_findings"`
	Reports          []SemanticReviewReport `json:"reports,omitempty"`
}

// AnalyzeSemanticReviewEvidence reconstructs the semantic-review experiment
// counters from committed parent task calls. Child-file reads are deliberately
// ignored: the parent task result is the review artifact, while child tool use
// is already visible in the durable transcript. Only calls in the parent task
// namespace are counted so a child cannot recursively manufacture reviewer
// evidence.
func AnalyzeSemanticReviewEvidence(calls []t3.ToolCall) SemanticReviewEvidence {
	var out SemanticReviewEvidence
	for _, call := range calls {
		if call.Name != "task" || call.SubtaskID != "" {
			continue
		}
		var input struct {
			SubagentType string `json:"subagent_type"`
		}
		if err := json.Unmarshal(call.Input, &input); err != nil || input.SubagentType != t3.SemanticReviewSubagent {
			continue
		}
		out.Invocations++
		switch {
		case call.IsError:
			out.Failed++
		case strings.TrimSpace(call.OutputText) == "":
			out.Incomplete++
		default:
			report, ok := parseSemanticReviewReport(call.OutputText)
			if !ok {
				out.Malformed++
				continue
			}
			out.Completed++
			out.Findings += len(report.Findings)
			for _, finding := range report.Findings {
				if finding.Severity == "blocker" {
					out.BlockingFindings++
				}
			}
			out.Reports = append(out.Reports, report)
		}
	}
	return out
}

// parseSemanticReviewReport accepts only the exact JSON object promised by the
// reviewer prompt. In particular it does not strip prose or Markdown fences:
// those outputs are measurable contract failures, not evidence to be repaired
// silently. Unknown fields are rejected for the same reason; otherwise a model
// could satisfy the shallow shape while moving the actual content outside the
// auditable schema.
func parseSemanticReviewReport(text string) (SemanticReviewReport, bool) {
	var raw struct {
		Verdict  string                   `json:"verdict"`
		Summary  string                   `json:"summary"`
		Findings *[]SemanticReviewFinding `json:"findings"`
	}
	dec := json.NewDecoder(strings.NewReader(text))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&raw); err != nil {
		return SemanticReviewReport{}, false
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return SemanticReviewReport{}, false
	}
	if raw.Findings == nil || !semanticVerdictValid(raw.Verdict) {
		return SemanticReviewReport{}, false
	}
	findings := *raw.Findings
	for _, finding := range findings {
		if !semanticSeverityValid(finding.Severity) || !semanticCategoryValid(finding.Category) || !semanticConfidenceValid(finding.Confidence) || strings.TrimSpace(finding.Evidence) == "" || strings.TrimSpace(finding.Recommendation) == "" {
			return SemanticReviewReport{}, false
		}
	}
	// The verdict is part of the contract, not merely a label. A pass with
	// findings, concerns without any substantive concern, or an inconclusive
	// report containing a blocker would hide exactly the disagreement the eval
	// is meant to measure.
	switch raw.Verdict {
	case "pass":
		if len(findings) != 0 {
			return SemanticReviewReport{}, false
		}
	case "concerns":
		substantive := false
		for _, finding := range findings {
			if finding.Severity == "blocker" || finding.Severity == "concern" {
				substantive = true
			}
		}
		if !substantive {
			return SemanticReviewReport{}, false
		}
	case "inconclusive":
		hasVerificationGap := false
		for _, finding := range findings {
			if finding.Severity == "verification_gap" {
				hasVerificationGap = true
				continue
			}
			// A concrete blocker or concern means the reviewer did reach a
			// substantive conclusion, so "inconclusive" would contradict the
			// findings rather than summarize uncertainty.
			return SemanticReviewReport{}, false
		}
		if !hasVerificationGap {
			return SemanticReviewReport{}, false
		}
	}
	return SemanticReviewReport{Verdict: raw.Verdict, Summary: raw.Summary, Findings: findings}, true
}

func semanticVerdictValid(v string) bool {
	switch v {
	case "pass", "concerns", "inconclusive":
		return true
	}
	return false
}

func semanticSeverityValid(v string) bool {
	switch v {
	case "blocker", "concern", "verification_gap":
		return true
	}
	return false
}

func semanticCategoryValid(v string) bool {
	switch v {
	case "api_contract", "edge_matrix", "lifecycle_parity", "input_shape", "test_gap", "regression", "other":
		return true
	}
	return false
}

func semanticConfidenceValid(v string) bool {
	switch v {
	case "high", "medium", "low":
		return true
	}
	return false
}
