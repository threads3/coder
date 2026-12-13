package eval

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"

	"github.com/threads3/coder/internal/t3"
)

// SemanticReviewReport is the strict machine-readable answer contract of the
// product's semantic_review sub-agent. The delegation boundary enforces the
// same shape, while eval still preserves malformed output as a first-class
// count: a reviewer that cannot follow its output contract is not evidence
// that semantic review happened.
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
	// ContractRejections counts parent task calls rejected by coder's delegation
	// middleware before a reviewer thread started. These are useful evidence of
	// prompt/contract friction, but they are deliberately outside Invocations so
	// they cannot be mistaken for completed independent reviews.
	ContractRejections int `json:"contract_rejections"`
	// ModelCalls and CostUSD measure the semantic_review child threads only.
	// They are first-class eval evidence because fixed-50 showed that the child
	// review is a material cost center rather than a free prompt decoration.
	// CostUSD must remain explicit even when an OpenRouter free model makes it
	// exactly zero; CostKnown is the authority for whether pricing telemetry is
	// complete.
	ModelCalls int     `json:"model_calls"`
	CostUSD    float64 `json:"cost_usd"`
	CostKnown  bool    `json:"cost_known"`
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
		// Contract middleware answers invalid delegations before starting the
		// child. Those parent-visible corrections are useful transcript evidence,
		// but counting them as reviewer invocations would make "the model needed
		// several retries to supply the diff" indistinguishable from "several
		// reviewers actually ran".
		if strings.HasPrefix(strings.TrimSpace(call.OutputText), t3.SemanticReviewRejectionPrefix) {
			out.ContractRejections++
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
// silently. The object keys themselves are decoded manually because
// encoding/json intentionally accepts case-insensitive struct matches and
// collapses duplicate object keys; both would make a non-conforming review
// look like a clean completed report in the experiment counters.
func parseSemanticReviewReport(text string) (SemanticReviewReport, bool) {
	dec := json.NewDecoder(strings.NewReader(text))
	fields, ok := decodeExactJSONObject(dec, map[string]bool{
		"verdict":  true,
		"summary":  true,
		"findings": true,
	})
	if !ok {
		return SemanticReviewReport{}, false
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return SemanticReviewReport{}, false
	}
	for _, required := range []string{"verdict", "summary", "findings"} {
		if fields[required] == nil {
			return SemanticReviewReport{}, false
		}
	}

	var verdict, summary string
	if err := json.Unmarshal(fields["verdict"], &verdict); err != nil || !semanticVerdictValid(verdict) {
		return SemanticReviewReport{}, false
	}
	if err := json.Unmarshal(fields["summary"], &summary); err != nil || strings.TrimSpace(summary) == "" {
		return SemanticReviewReport{}, false
	}

	// JSON null unmarshals into a nil slice without an error, but the contract
	// requires an array even when the reviewer passes with zero findings.
	// Checking the first token preserves that distinction without repairing
	// the value into a schema the reviewer did not actually emit.
	findingsJSON := bytes.TrimSpace(fields["findings"])
	if len(findingsJSON) == 0 || findingsJSON[0] != '[' {
		return SemanticReviewReport{}, false
	}
	var findingValues []json.RawMessage
	if err := json.Unmarshal(findingsJSON, &findingValues); err != nil {
		return SemanticReviewReport{}, false
	}
	// Keep the evaluator aligned with the host-enforced bounded-review schema.
	// A reviewer that floods the parent with low-value observations has not
	// performed the requested materiality triage, even if every individual
	// finding object is syntactically valid.
	if len(findingValues) > 3 {
		return SemanticReviewReport{}, false
	}

	findings := make([]SemanticReviewFinding, 0, len(findingValues))
	for _, value := range findingValues {
		finding, ok := parseSemanticReviewFinding(value)
		if !ok {
			return SemanticReviewReport{}, false
		}
		findings = append(findings, finding)
	}

	// The verdict is part of the contract, not merely a label. A pass with
	// findings, concerns without any substantive concern, or an inconclusive
	// report containing a blocker would hide exactly the disagreement the eval
	// is meant to measure.
	switch verdict {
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
	return SemanticReviewReport{Verdict: verdict, Summary: summary, Findings: findings}, true
}

// parseSemanticReviewFinding validates one nested finding object with the
// same exact-key rule as the root report. Every field is required: missing
// evidence or a missing concrete recommendation would make the result look
// actionable while removing the audit trail the loop exists to produce.
func parseSemanticReviewFinding(value json.RawMessage) (SemanticReviewFinding, bool) {
	dec := json.NewDecoder(bytes.NewReader(value))
	fields, ok := decodeExactJSONObject(dec, map[string]bool{
		"severity":       true,
		"category":       true,
		"evidence":       true,
		"recommendation": true,
		"confidence":     true,
	})
	if !ok {
		return SemanticReviewFinding{}, false
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return SemanticReviewFinding{}, false
	}
	for _, required := range []string{"severity", "category", "evidence", "recommendation", "confidence"} {
		if fields[required] == nil {
			return SemanticReviewFinding{}, false
		}
	}
	var finding SemanticReviewFinding
	if err := json.Unmarshal(value, &finding); err != nil {
		return SemanticReviewFinding{}, false
	}
	if !semanticSeverityValid(finding.Severity) || !semanticCategoryValid(finding.Category) || !semanticConfidenceValid(finding.Confidence) || strings.TrimSpace(finding.Evidence) == "" || strings.TrimSpace(finding.Recommendation) == "" {
		return SemanticReviewFinding{}, false
	}
	return finding, true
}

// decodeExactJSONObject consumes exactly one JSON object from dec and returns
// its values keyed by their exact decoded object names. It rejects unknown
// keys, duplicate keys (including duplicates written with JSON string escape
// spellings), non-object values, and malformed input. Values remain raw so the
// caller can enforce both presence and the precise type/shape of each field.
func decodeExactJSONObject(dec *json.Decoder, allowed map[string]bool) (map[string]json.RawMessage, bool) {
	token, err := dec.Token()
	if err != nil {
		return nil, false
	}
	open, ok := token.(json.Delim)
	if !ok || open != '{' {
		return nil, false
	}
	fields := make(map[string]json.RawMessage, len(allowed))
	for dec.More() {
		token, err = dec.Token()
		if err != nil {
			return nil, false
		}
		key, ok := token.(string)
		if !ok || !allowed[key] {
			return nil, false
		}
		if _, duplicate := fields[key]; duplicate {
			return nil, false
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, false
		}
		fields[key] = value
	}
	token, err = dec.Token()
	if err != nil {
		return nil, false
	}
	close, ok := token.(json.Delim)
	if !ok || close != '}' {
		return nil, false
	}
	return fields, true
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
