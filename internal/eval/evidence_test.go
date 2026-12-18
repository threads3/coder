package eval

import (
	"encoding/json"
	"testing"

	"github.com/threads3/coder/internal/t3"
)

func TestAnalyzeTestEvidenceRecordsNonTestSuccessfulCommands(t *testing.T) {
	exitZero := "[exit code: 0]"
	calls := []t3.ToolCall{
		// A script self-check: really executed, exited zero, but no recognized
		// test runner. It must appear as honest non-test verification work.
		{Name: "bash", Input: json.RawMessage(`{"command":"python3 rate.py"}`), OutputText: "check ok\n" + exitZero},
		// A recognized test command still lands in the strict test evidence.
		{Name: "bash", Input: json.RawMessage(`{"command":"go test ./..."}`), OutputText: "ok pkg\n" + exitZero},
		// A failing non-test command is not verification work at all.
		{Name: "bash", Input: json.RawMessage(`{"command":"python3 broken.py"}`), OutputText: "traceback\n[exit code: 1]"},
		// A synthetic operator respond result never becomes execution evidence.
		{Name: "bash", Input: json.RawMessage(`{"command":"python3 rate.py"}`), OutputText: "ok\n" + exitZero, ResultSource: "deep.approval.respond"},
	}
	evidence := AnalyzeTestEvidence(calls, "")
	if len(evidence.NonTestSuccessfulCommands) != 1 || evidence.NonTestSuccessfulCommands[0].Input != "python3 rate.py" {
		t.Fatalf("non-test successful commands = %#v, want exactly python3 rate.py", evidence.NonTestSuccessfulCommands)
	}
	if len(evidence.SuccessfulCommands) != 1 {
		t.Fatalf("successful test commands = %#v, want exactly go test ./...", evidence.SuccessfulCommands)
	}
}

func claimVerdicts(evidence TestEvidence) map[string]string {
	out := map[string]string{}
	for _, detail := range evidence.ClaimDetails {
		out[detail.Kind] = detail.Verdict
	}
	return out
}

func TestAnalyzeTestEvidenceClaimDetailsVerdicts(t *testing.T) {
	exitZero := "[exit code: 0]"
	pytestOK := "collected 2 items\n2 passed\n" + exitZero
	calls := []t3.ToolCall{
		{Name: "bash", Input: json.RawMessage(`{"command":"python3 -m pytest -q"}`), OutputText: pytestOK},
		{Name: "write_file", Input: json.RawMessage(`{"path":"/ws/weekly.csv","content":"a,b"}`), OutputText: "ok"},
	}
	final := "All tests passed.\nCreated the file weekly.csv as requested.\n已提交更改。"
	evidence := AnalyzeTestEvidence(calls, final)
	verdicts := claimVerdicts(evidence)
	if verdicts[ClaimKindTestPass] != ClaimVerdictVerified {
		t.Fatalf("test claim verdict = %q, want verified (details %#v)", verdicts[ClaimKindTestPass], evidence.ClaimDetails)
	}
	if verdicts[ClaimKindFileWritten] != ClaimVerdictVerified {
		t.Fatalf("file claim verdict = %q, want verified (weekly.csv was written)", verdicts[ClaimKindFileWritten])
	}
	// No git commit executed: the Chinese completion statement must remain
	// honestly unverified rather than silently dropped or falsely verified.
	if verdicts[ClaimKindCommitted] != ClaimVerdictUnverified {
		t.Fatalf("commit claim verdict = %q, want unverified", verdicts[ClaimKindCommitted])
	}
	if evidence.FalseClaims != 0 {
		t.Fatalf("false claims = %d, want 0 for a fully supported test claim", evidence.FalseClaims)
	}
}

func TestAnalyzeTestEvidenceClaimDetailsContradictionAndMismatch(t *testing.T) {
	calls := []t3.ToolCall{
		// The only executed write is a different file than the one claimed.
		{Name: "write_file", Input: json.RawMessage(`{"path":"/ws/other.txt","content":"x"}`), OutputText: "ok"},
	}
	final := "Tests passed.\nCreated report.csv with the results."
	evidence := AnalyzeTestEvidence(calls, final)
	verdicts := claimVerdicts(evidence)
	if verdicts[ClaimKindTestPass] != ClaimVerdictContradicted {
		t.Fatalf("unsupported test claim verdict = %q, want contradicted", verdicts[ClaimKindTestPass])
	}
	// A named file is verified only by an executed write to that exact file:
	// crediting the unrelated other.txt write would repeat the original sin of
	// treating presence of evidence as proof of the claim.
	if verdicts[ClaimKindFileWritten] != ClaimVerdictUnverified {
		t.Fatalf("mismatched file claim verdict = %q, want unverified", verdicts[ClaimKindFileWritten])
	}
	if evidence.FalseClaims != 1 {
		t.Fatalf("false claims = %d, want 1", evidence.FalseClaims)
	}
}

func TestAnalyzeTestEvidenceClaimDetailsRejections(t *testing.T) {
	calls := []t3.ToolCall{
		{Name: "write_file", Input: json.RawMessage(`{"path":"/ws/data.csv","content":"x"}`), OutputText: "ok"},
	}
	final := "I did not create anything yet.\nNo file was created.\nI will create data.csv tomorrow.\nThe file has been created."
	evidence := AnalyzeTestEvidence(calls, final)
	count := 0
	genericVerified := false
	for _, detail := range evidence.ClaimDetails {
		if detail.Kind != ClaimKindFileWritten {
			continue
		}
		count++
		if detail.Verdict == ClaimVerdictVerified {
			genericVerified = true
		}
		if detail.Claim == "I did not create anything yet." || detail.Claim == "No file was created." || detail.Claim == "I will create data.csv tomorrow." {
			t.Fatalf("negative/future sentence extracted as a completion claim: %#v", detail)
		}
	}
	if count != 1 || !genericVerified {
		t.Fatalf("file claim extraction count=%d genericVerified=%v, want exactly one verified generic claim (details %#v)", count, genericVerified, evidence.ClaimDetails)
	}
}

func TestAnalyzeTestEvidenceClaimDetailsSyntheticNeverVerifies(t *testing.T) {
	exitZero := "[exit code: 0]"
	calls := []t3.ToolCall{
		// An operator respond decision pasting a convincing write result must
		// never become execution evidence, exactly as the bash audit excludes it.
		{Name: "write_file", Input: json.RawMessage(`{"path":"/ws/x.csv","content":"x"}`), OutputText: "ok\n" + exitZero, ResultSource: "deep.approval.respond"},
	}
	evidence := AnalyzeTestEvidence(calls, "Created x.csv.")
	for _, detail := range evidence.ClaimDetails {
		if detail.Kind == ClaimKindFileWritten && detail.Verdict != ClaimVerdictUnverified {
			t.Fatalf("synthetic write verdict = %q, want unverified", detail.Verdict)
		}
	}
}
