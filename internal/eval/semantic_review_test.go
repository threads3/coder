package eval

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/threads3/coder/internal/t3"
)

func semanticTaskCall(output string) t3.ToolCall {
	return t3.ToolCall{
		ID:         "review-1",
		Name:       "task",
		Input:      json.RawMessage(`{"description":"Review the candidate diff","subagent_type":"semantic_review"}`),
		OutputText: output,
	}
}

func TestAnalyzeSemanticReviewEvidenceParsesStrictReports(t *testing.T) {
	pass := semanticTaskCall(`{"verdict":"pass","summary":"no material concern","findings":[]}`)
	concern := semanticTaskCall(`{"verdict":"concerns","summary":"edge case remains","findings":[{"severity":"blocker","category":"api_contract","evidence":"pkg/widget.go: Widget.id_for_label documents None","recommendation":"return the documented sentinel and test it","confidence":"high"},{"severity":"verification_gap","category":"edge_matrix","evidence":"pkg/matrix.go only tests homogeneous input","recommendation":"run a mixed-shape verification case","confidence":"medium"}]}`)

	got := AnalyzeSemanticReviewEvidence([]t3.ToolCall{pass, concern})
	if got.Invocations != 2 || got.Completed != 2 || got.Failed != 0 || got.Malformed != 0 || got.Incomplete != 0 {
		t.Fatalf("counts %+v", got)
	}
	if got.Findings != 2 || got.BlockingFindings != 1 {
		t.Fatalf("finding counts %+v", got)
	}
	if len(got.Reports) != 2 || got.Reports[1].Findings[0].Category != "api_contract" {
		t.Fatalf("reports %+v", got.Reports)
	}
}

func TestAnalyzeSemanticReviewEvidencePartitionsBadOutcomes(t *testing.T) {
	validInput := `{"description":"Review the candidate diff","subagent_type":"semantic_review"}`
	calls := []t3.ToolCall{
		{ID: "rejected", Name: "task", Input: json.RawMessage(validInput), IsError: true, OutputText: t3.SemanticReviewRejectionPrefix + " description is missing required heading CANDIDATE_DIFF:"},
		{ID: "failed", Name: "task", Input: json.RawMessage(validInput), IsError: true, OutputText: "reviewer failed"},
		{ID: "incomplete", Name: "task", Input: json.RawMessage(validInput)},
		{ID: "prose", Name: "task", Input: json.RawMessage(validInput), OutputText: `I reviewed it and it looks fine.`},
		{ID: "wrong-agent", Name: "task", Input: json.RawMessage(`{"description":"Explore","subagent_type":"explore"}`), OutputText: `{"verdict":"pass","findings":[]}`},
		{ID: "child", Name: "task", Input: json.RawMessage(validInput), SubtaskID: "review-1", OutputText: `{"verdict":"pass","findings":[]}`},
	}
	got := AnalyzeSemanticReviewEvidence(calls)
	if got.Invocations != 3 || got.Failed != 1 || got.Incomplete != 1 || got.Malformed != 1 || got.Completed != 0 {
		t.Fatalf("counts %+v", got)
	}
	if got.ContractRejections != 1 {
		t.Fatalf("contract rejection count %+v", got)
	}
}

func TestParseSemanticReviewReportRejectsContradictions(t *testing.T) {
	for name, text := range map[string]string{
		"pass with findings":       `{"verdict":"pass","findings":[{"severity":"concern","category":"other","evidence":"x","recommendation":"y","confidence":"low"}]}`,
		"more than three findings": `{"verdict":"concerns","summary":"checked","findings":[{"severity":"concern","category":"other","evidence":"x","recommendation":"y","confidence":"low"},{"severity":"concern","category":"other","evidence":"x","recommendation":"y","confidence":"low"},{"severity":"concern","category":"other","evidence":"x","recommendation":"y","confidence":"low"},{"severity":"concern","category":"other","evidence":"x","recommendation":"y","confidence":"low"}]}`,
		"unknown field":            `{"verdict":"pass","findings":[],"extra":true}`,
		"missing findings":         `{"verdict":"pass"}`,
		"bad enum":                 `{"verdict":"pass","findings":[{"severity":"critical","category":"other","evidence":"x","recommendation":"y","confidence":"low"}]}`,
		"empty inconclusive":       `{"verdict":"inconclusive","findings":[]}`,
		"missing summary":          `{"verdict":"pass","findings":[]}`,
		"capitalized key":          `{"Verdict":"pass","summary":"checked","findings":[]}`,
		"duplicate key":            `{"verdict":"concerns","verdict":"pass","summary":"checked","findings":[]}`,
		"capitalized finding key":  `{"verdict":"concerns","summary":"checked","findings":[{"Severity":"concern","category":"other","evidence":"x","recommendation":"y","confidence":"low"}]}`,
		"duplicate finding key":    `{"verdict":"concerns","summary":"checked","findings":[{"severity":"verification_gap","severity":"concern","category":"other","evidence":"x","recommendation":"y","confidence":"low"}]}`,
		"trailing prose":           `{"verdict":"pass","findings":[]} done`,
		"markdown fence":           "```json\n{\"verdict\":\"pass\",\"findings\":[]}\n```",
	} {
		t.Run(name, func(t *testing.T) {
			if _, ok := parseSemanticReviewReport(text); ok {
				t.Fatalf("accepted malformed report %q", text)
			}
		})
	}
}

func TestMergeSemanticReviewEvidenceAggregatesCountersOnly(t *testing.T) {
	var total SemanticReviewEvidence
	total.CostKnown = true
	mergeSemanticReviewEvidence(&total, SemanticReviewEvidence{Invocations: 2, Completed: 1, Failed: 1, Findings: 3, BlockingFindings: 2, ContractRejections: 4, ModelCalls: 20, CostUSD: 0.02, CostKnown: true, Reports: []SemanticReviewReport{{Verdict: "concerns"}}})
	mergeSemanticReviewEvidence(&total, SemanticReviewEvidence{Invocations: 1, Malformed: 1, ContractRejections: 2, ModelCalls: 5, CostUSD: 0.01, CostKnown: true})
	if total.Invocations != 3 || total.Completed != 1 || total.Failed != 1 || total.Malformed != 1 || total.Findings != 3 || total.BlockingFindings != 2 || total.ContractRejections != 6 || total.ModelCalls != 25 || total.CostUSD != 0.03 || !total.CostKnown {
		t.Fatalf("merged %+v", total)
	}
	if len(total.Reports) != 0 {
		t.Fatalf("top-level aggregate copied per-case reports: %+v", total.Reports)
	}
}

func TestSummarizeIncludesSemanticReviewEvidence(t *testing.T) {
	summary := summarize([]CaseReport{{
		InstanceID: "case-1",
		SemanticReview: SemanticReviewEvidence{
			Invocations: 2, Completed: 1, Malformed: 1, Findings: 3, BlockingFindings: 1, ContractRejections: 4, ModelCalls: 11, CostUSD: 0.0125, CostKnown: true,
		},
	}}, Options{RunID: "semantic-review-test"})
	if summary.SemanticReview.Invocations != 2 || summary.SemanticReview.Completed != 1 || summary.SemanticReview.Malformed != 1 || summary.SemanticReview.Findings != 3 || summary.SemanticReview.BlockingFindings != 1 || summary.SemanticReview.ContractRejections != 4 || summary.SemanticReview.ModelCalls != 11 || summary.SemanticReview.CostUSD != 0.0125 || !summary.SemanticReview.CostKnown {
		t.Fatalf("summary semantic review %+v", summary.SemanticReview)
	}
	if markdown := renderMarkdown(summary); !strings.Contains(markdown, "semantic review | 2 invocations, 1 completed, 1 malformed") || !strings.Contains(markdown, "4 contract rejections, 11 child calls, $0.0125 child cost") {
		t.Fatalf("markdown missing semantic review summary:\n%s", markdown)
	}

	unknown := summarize([]CaseReport{{InstanceID: "case-1", SemanticReview: SemanticReviewEvidence{Invocations: 1, Completed: 1, CostKnown: true}}, {InstanceID: "case-2", SemanticReview: SemanticReviewEvidence{Invocations: 1, Completed: 1, CostKnown: false}}}, Options{RunID: "semantic-review-test"})
	if unknown.SemanticReview.CostKnown {
		t.Fatalf("one unpriced semantic review child must make the run-level cost unknown: %+v", unknown.SemanticReview)
	}
}
