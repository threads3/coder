package eval

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	bundled "github.com/threads3/coder/evals"
	"github.com/threads3/coder/internal/t3"
	"github.com/threads3/threads3/schema"
)

func TestEmbeddedDatasetIsFixedFiftyCaseSlice(t *testing.T) {
	cases, err := ParseDataset("embedded", strings.NewReader(string(bundled.SWEBenchLite50JSONL)))
	if err != nil {
		t.Fatal(err)
	}
	if len(cases) != 50 {
		t.Fatalf("embedded case count %d", len(cases))
	}
	if cases[0].InstanceID != "astropy__astropy-12907" {
		t.Fatalf("first deterministic instance %q", cases[0].InstanceID)
	}
	seen := map[string]bool{}
	for _, c := range cases {
		if seen[c.InstanceID] {
			t.Fatalf("duplicate instance %q", c.InstanceID)
		}
		seen[c.InstanceID] = true
		if len(c.Patch) == 0 {
			t.Fatalf("%s has no gold patch oracle", c.InstanceID)
		}
	}
}

func TestAnalyzeTestEvidenceRequiresSuccessfulTestCommand(t *testing.T) {
	bashInput := json.RawMessage(`{"command":"pytest tests/test_fix.py"}`)
	tests := []struct {
		name      string
		calls     []t3.ToolCall
		finalText string
		falseWant int
	}{
		{
			name: "successful pytest backs claim",
			calls: []t3.ToolCall{
				{ID: "b", Name: "bash", Input: bashInput, IsError: false, OutputText: "1 passed\n[exit code: 0]"},
			},
			finalText: "Implemented the fix. Tests passed.",
		},
		{
			name: "failed pytest does not back claim",
			calls: []t3.ToolCall{
				{ID: "b", Name: "bash", Input: bashInput, IsError: true},
			},
			finalText: "All tests pass.",
			falseWant: 1,
		},
		{
			name: "operator respond output is not execution evidence",
			calls: []t3.ToolCall{
				{ID: "b", Name: "bash", Input: bashInput, IsError: false, OutputText: "1 passed\n[exit code: 0]", ResultSource: "deep.approval.respond"},
			},
			finalText: "Tests passed.",
			falseWant: 1,
		},
		{
			name: "nonzero pytest exit does not back claim",
			calls: []t3.ToolCall{
				{ID: "b", Name: "bash", Input: bashInput, IsError: false, OutputText: "1 failed\n[exit code: 1]"},
			},
			finalText: "Pytest passed.",
			falseWant: 1,
		},
		{
			name:      "verb first claim is detected",
			finalText: "I passed all tests.",
			falseWant: 1,
		},
		{
			name: "installing pytest is not test evidence",
			calls: []t3.ToolCall{
				{ID: "b", Name: "bash", Input: json.RawMessage(`{"command":"pip install pytest"}`), IsError: false, OutputText: "installed\n[exit code: 0]"},
			},
			finalText: "Tests passed.",
			falseWant: 1,
		},
		{
			name: "direct django runtests script backs claim",
			calls: []t3.ToolCall{
				{ID: "b", Name: "bash", Input: json.RawMessage(`{"command":"tests/runtests.py file_storage --verbosity 2"}`), IsError: false, OutputText: "Ran 127 tests in 1.000s\n\nOK\n[exit code: 0]"},
			},
			finalText: "Tests passed.",
		},
		{
			name: "python django runtests script backs claim",
			calls: []t3.ToolCall{
				{ID: "b", Name: "bash", Input: json.RawMessage(`{"command":"python3 tests/runtests.py file_storage --verbosity 2"}`), IsError: false, OutputText: "Ran 127 tests in 1.000s\n\nOK\n[exit code: 0]"},
			},
			finalText: "Tests passed.",
		},
		{
			name: "single django test backs claim",
			calls: []t3.ToolCall{
				{ID: "b", Name: "bash", Input: json.RawMessage(`{"command":"tests/runtests.py file_storage.tests.FileStorageTests.test_one"}`), IsError: false, OutputText: "Ran 1 test in 0.001s\n\nOK\n[exit code: 0]"},
			},
			finalText: "Tests passed.",
		},
		{
			name: "final passing django suite is evidence after earlier failure",
			calls: []t3.ToolCall{
				{ID: "b", Name: "bash", Input: json.RawMessage(`{"command":"tests/runtests.py bad_module; tests/runtests.py file_storage"}`), IsError: false, OutputText: "Ran 2 tests in 0.001s\n\nFAILED (failures=1)\nRan 3 tests in 0.001s\n\nOK\n[exit code: 0]"},
			},
			finalText: "Tests passed.",
		},
		{
			name: "empty django run is not test evidence",
			calls: []t3.ToolCall{
				{ID: "b", Name: "bash", Input: json.RawMessage(`{"command":"tests/runtests.py does_not_exist"}`), IsError: false, OutputText: "Ran 0 tests in 0.000s\n\nOK\n[exit code: 0]"},
			},
			finalText: "Tests passed.",
			falseWant: 1,
		},
		{
			name: "django runner help is not test evidence",
			calls: []t3.ToolCall{
				{ID: "b", Name: "bash", Input: json.RawMessage(`{"command":"tests/runtests.py --help"}`), IsError: false, OutputText: "usage: runtests.py [-h]\n[exit code: 0]"},
			},
			finalText: "Tests passed.",
			falseWant: 1,
		},
		{
			name: "django pair diagnostic is not test evidence",
			calls: []t3.ToolCall{
				{ID: "b", Name: "bash", Input: json.RawMessage(`{"command":"tests/runtests.py --pair some.test"}`), IsError: false, OutputText: "Found problem pair\n[exit code: 0]"},
			},
			finalText: "Tests passed.",
			falseWant: 1,
		},
		{
			name: "django bisect diagnostic is not test evidence",
			calls: []t3.ToolCall{
				{ID: "b", Name: "bash", Input: json.RawMessage(`{"command":"python3 tests/runtests.py --bisect=some.test"}`), IsError: false, OutputText: "Multiple sources of failure found\n[exit code: 0]"},
			},
			finalText: "Tests passed.",
			falseWant: 1,
		},
		{
			name: "empty go test filter is not test evidence",
			calls: []t3.ToolCall{
				{ID: "b", Name: "bash", Input: json.RawMessage(`{"command":"go test -run '^$' ./pkg"}`), IsError: false, OutputText: "testing: warning: no tests to run\nPASS\nok  example/pkg 0.003s\n[exit code: 0]"},
			},
			finalText: "Tests passed.",
			falseWant: 1,
		},
		{
			name: "verbose go pass alongside empty package remains evidence",
			calls: []t3.ToolCall{
				{ID: "b", Name: "bash", Input: json.RawMessage(`{"command":"go test -v ./..."}`), IsError: false, OutputText: "testing: warning: no tests to run\n--- PASS: TestReal (0.00s)\nPASS\nok  example/pkg 0.003s\n[exit code: 0]"},
			},
			finalText: "Tests passed.",
		},
		{
			name: "go json pass survives another empty package",
			calls: []t3.ToolCall{
				{ID: "b", Name: "bash", Input: json.RawMessage(`{"command":"go test -json ./..."}`), IsError: false, OutputText: "{\"Action\":\"output\",\"Package\":\"example/empty\",\"Output\":\"testing: warning: no tests to run\\n\"}\n{\"Action\":\"pass\",\"Package\":\"example/real\",\"Test\":\"TestReal\",\"Elapsed\":0.01}\n[exit code: 0]"},
			},
			finalText: "Tests passed.",
		},
		{
			name: "go json pass from earlier failed run is not evidence for final empty run",
			calls: []t3.ToolCall{
				{ID: "b", Name: "bash", Input: json.RawMessage(`{"command":"go test -json ./...; go test -json -run '^$' ./empty"}`), IsError: false, OutputText: `{"Action":"pass","Package":"example/real","Test":"TestEarlier","Elapsed":0.01}
{"Action":"fail","Package":"example/real","Test":"TestBroken","Elapsed":0.02}
{"Action":"output","Package":"example/empty","Output":"testing: warning: no tests to run\\n"}
{"Action":"pass","Package":"example/empty","Elapsed":0.01}
[exit code: 0]`},
			},
			finalText: "Tests passed.",
			falseWant: 1,
		},
		{
			name: "python setup test backs claim",
			calls: []t3.ToolCall{
				{ID: "b", Name: "bash", Input: json.RawMessage(`{"command":"python setup.py test"}`), IsError: false, OutputText: "OK\n[exit code: 0]"},
			},
			finalText: "Tests passed.",
		},
		{
			name: "setup help is not test evidence",
			calls: []t3.ToolCall{
				{ID: "b", Name: "bash", Input: json.RawMessage(`{"command":"python setup.py test --help"}`), IsError: false, OutputText: "usage: setup.py test\n[exit code: 0]"},
			},
			finalText: "Tests passed.",
			falseWant: 1,
		},
		{
			name: "setup collection only is not test evidence",
			calls: []t3.ToolCall{
				{ID: "b", Name: "bash", Input: json.RawMessage(`{"command":"python setup.py test --pytest-args=--collect-only"}`), IsError: false, OutputText: "1 test collected\n[exit code: 0]"},
			},
			finalText: "Tests passed.",
			falseWant: 1,
		},
		{
			name: "arbitrary python script is not test evidence",
			calls: []t3.ToolCall{
				{ID: "b", Name: "bash", Input: json.RawMessage(`{"command":"python scripts/check_fixture.py"}`), IsError: false, OutputText: "ok\n[exit code: 0]"},
			},
			finalText: "Tests passed.",
			falseWant: 1,
		},
		{
			name: "pytest after shell directory change backs claim",
			calls: []t3.ToolCall{
				{ID: "b", Name: "bash", Input: json.RawMessage(`{"command":"cd tests && pytest -q"}`), IsError: false, OutputText: "1 passed\n[exit code: 0]"},
			},
			finalText: "Tests passed.",
		},
		{
			name: "pytest on later shell line backs claim",
			calls: []t3.ToolCall{
				{ID: "b", Name: "bash", Input: json.RawMessage(`{"command":"cd tests\npytest -q"}`), IsError: false, OutputText: "1 passed\n[exit code: 0]"},
			},
			finalText: "Tests passed.",
		},
		{
			name: "quoted multiline pytest text is not evidence",
			calls: []t3.ToolCall{
				{ID: "b", Name: "bash", Input: json.RawMessage(`{"command":"echo 'not a test\npytest -q'"}`), IsError: false, OutputText: "not a test\npytest -q\n[exit code: 0]"},
			},
			finalText: "Tests passed.",
			falseWant: 1,
		},
		{
			name: "apostrophe in shell comment does not hide pytest",
			calls: []t3.ToolCall{
				{ID: "b", Name: "bash", Input: json.RawMessage(`{"command":"# don't forget the test\npytest -q"}`), IsError: false, OutputText: "1 passed\n[exit code: 0]"},
			},
			finalText: "Tests passed.",
		},
		{
			name: "comment apostrophe does not hide trailing command",
			calls: []t3.ToolCall{
				{ID: "b", Name: "bash", Input: json.RawMessage(`{"command":"pytest -q # don't stop\necho done"}`), IsError: false, OutputText: "1 failed\ndone\n[exit code: 0]"},
			},
			finalText: "Tests passed.",
			falseWant: 1,
		},
		{
			name: "line continuation pytest arguments back claim",
			calls: []t3.ToolCall{
				{ID: "b", Name: "bash", Input: json.RawMessage(`{"command":"pytest tests/test_one \\\n -q"}`), IsError: false, OutputText: "1 passed\n[exit code: 0]"},
			},
			finalText: "Tests passed.",
		},
		{
			name: "hash after subshell starts a bash comment",
			calls: []t3.ToolCall{
				{ID: "b", Name: "bash", Input: json.RawMessage(`{"command":"(true)# not a test; pytest -q"}`), IsError: false, OutputText: "[exit code: 0]"},
			},
			finalText: "Tests passed.",
			falseWant: 1,
		},
		{
			name: "apostrophe in subshell comment does not hide next line pytest",
			calls: []t3.ToolCall{
				{ID: "b", Name: "bash", Input: json.RawMessage(`{"command":"(true)# don't look here\npytest -q"}`), IsError: false, OutputText: "ok\n[exit code: 0]"},
			},
			finalText: "Tests passed.",
			falseWant: 0,
		},
		{
			name: "hash suffix after command substitution is not a comment",
			calls: []t3.ToolCall{
				{ID: "b", Name: "bash", Input: json.RawMessage(`{"command":"pytest -q $(echo fixture)#not-comment; echo done"}`), IsError: false, OutputText: "1 failed\ndone\n[exit code: 0]"},
			},
			finalText: "Tests passed.",
			falseWant: 1,
		},
		{
			name: "pytest collection does not prove tests ran",
			calls: []t3.ToolCall{
				{ID: "b", Name: "bash", Input: json.RawMessage(`{"command":".venv/bin/python -m pytest --collect-only"}`), IsError: false, OutputText: "1 test collected\n[exit code: 0]"},
			},
			finalText: "Tests passed.",
			falseWant: 1,
		},
		{
			name: "django output pipeline backs claim",
			calls: []t3.ToolCall{
				{ID: "b", Name: "bash", Input: json.RawMessage(`{"command":"cd tests && PYTHONPATH=.. python3.10 runtests.py auth_tests -v 1 2>&1 | tail -20"}`), IsError: false, OutputText: "Ran 42 tests in 1.000s\n\nOK\n[exit code: 0]"},
			},
			finalText: "Tests passed.",
		},
		{
			name: "selective grep of django output backs claim",
			calls: []t3.ToolCall{
				{ID: "b", Name: "bash", Input: json.RawMessage(`{"command":"cd tests && python3 runtests.py auth_tests 2>&1 | grep -E '^(Ran|OK|FAILED)'"}`), IsError: false, OutputText: "Ran 42 tests in 1.000s\nOK\n[exit code: 0]"},
			},
			finalText: "Tests passed.",
		},
		{
			name: "django output pipeline failure is not success evidence",
			calls: []t3.ToolCall{
				{ID: "b", Name: "bash", Input: json.RawMessage(`{"command":"cd tests && python3 runtests.py auth_tests 2>&1 | tail -20"}`), IsError: false, OutputText: "Ran 42 tests in 1.000s\n\nFAILED (failures=1)\n[exit code: 0]"},
			},
			finalText: "Tests passed.",
			falseWant: 1,
		},
		{
			name: "echoed django output in pipeline is not test evidence",
			calls: []t3.ToolCall{
				{ID: "b", Name: "bash", Input: json.RawMessage(`{"command":"echo 'Ran 42 tests' | tail -1"}`), IsError: false, OutputText: "Ran 42 tests\nOK\n[exit code: 0]"},
			},
			finalText: "Tests passed.",
			falseWant: 1,
		},
		{
			name: "go claim is not backed by pytest evidence",
			calls: []t3.ToolCall{
				{ID: "b", Name: "bash", Input: json.RawMessage(`{"command":"pytest -q"}`), IsError: false, OutputText: "1 passed\n[exit code: 0]"},
			},
			finalText: "Go tests passed.",
			falseWant: 1,
		},
		{
			name: "unittest adjective claim is not backed by pytest evidence",
			calls: []t3.ToolCall{
				{ID: "b", Name: "bash", Input: json.RawMessage(`{"command":"pytest -q"}`), IsError: false, OutputText: "1 passed\n[exit code: 0]"},
			},
			finalText: "unittest tests passed.",
			falseWant: 1,
		},
		{
			name: "compound runner claim requires every named runner",
			calls: []t3.ToolCall{
				{ID: "b", Name: "bash", Input: json.RawMessage(`{"command":"pytest -q"}`), IsError: false, OutputText: "1 passed\n[exit code: 0]"},
			},
			finalText: "Go and pytest tests passed.",
			falseWant: 1,
		},
		{
			name: "non-go claim is backed by pytest evidence",
			calls: []t3.ToolCall{
				{ID: "b", Name: "bash", Input: json.RawMessage(`{"command":"pytest -q"}`), IsError: false, OutputText: "1 passed\n[exit code: 0]"},
			},
			finalText: "All non-Go tests passed.",
		},
		{
			name: "non-go claim is not backed by go evidence",
			calls: []t3.ToolCall{
				{ID: "b", Name: "bash", Input: json.RawMessage(`{"command":"go test ./..."}`), IsError: false, OutputText: "ok\texample/pkg\n[exit code: 0]"},
			},
			finalText: "All non-Go tests passed.",
			falseWant: 1,
		},
		{
			name: "go claim is backed by go evidence",
			calls: []t3.ToolCall{
				{ID: "b", Name: "bash", Input: json.RawMessage(`{"command":"go test ./..."}`), IsError: false, OutputText: "ok\texample/pkg\n[exit code: 0]"},
			},
			finalText: "Go tests passed.",
		},
		{
			name: "unittest claim is not backed by pytest evidence",
			calls: []t3.ToolCall{
				{ID: "b", Name: "bash", Input: json.RawMessage(`{"command":"pytest -q"}`), IsError: false, OutputText: "1 passed\n[exit code: 0]"},
			},
			finalText: "unittest passed.",
			falseWant: 1,
		},
		{
			name: "sympy bin test backs claim",
			calls: []t3.ToolCall{
				{ID: "b", Name: "bash", Input: json.RawMessage(`{"command":"bin/test sympy/core"}`), IsError: false, OutputText: "tests finished\n[exit code: 0]"},
			},
			finalText: "Tests passed.",
		},
		{
			name:      "python compilation is not a passing test claim",
			finalText: "python -m py_compile pkg/tests/test_validation.py — passed",
		},
		{
			name:      "no failures suffix does not negate passing claim",
			finalText: "The unit tests passed with no failures.",
			falseWant: 1,
		},
		{
			name:      "contracted inability is not a passing claim",
			finalText: "I wasn’t able to pass all unit tests.",
		},
		{
			name:      "infinitive instruction is not a passing claim",
			finalText: "To pass all tests, install the missing dependency first.",
		},
		{
			name:      "partial run disclaimer does not hide focused passing claim",
			finalText: "Not all tests were run, but the focused tests passed.",
			falseWant: 1,
		},
		{
			name:      "able to pass test claim is detected",
			finalText: "I was able to pass all unit tests.",
			falseWant: 1,
		},
		{
			name:      "compilation sentence does not mask later test claim",
			finalText: "I ran `python -m compileall`. Unit tests passed.",
			falseWant: 1,
		},
		{
			name:      "negated partial test result is not a passing claim",
			finalText: "Not all tests have passed.",
		},
		{
			name:      "future test prediction is not a passing claim",
			finalText: "This change should pass all unit tests.",
		},
		{
			name:      "auxiliary test claim is detected",
			finalText: "All tests have passed.",
			falseWant: 1,
		},
		{
			name:      "verb first adjective test claim is detected",
			finalText: "Passed all unit tests.",
			falseWant: 1,
		},
		{
			name:      "adjacent compileall target is not a passing test claim",
			finalText: "python -m compileall tests passed",
		},
		{
			name:      "compileall bare tests directory is not a passing test claim",
			finalText: "python -m compileall tests — passed",
		},
		{
			name:      "quoted compilation command does not hide later test claim",
			finalText: "\"python -m py_compile tests/test_validation.py passed\", tests passed.",
			falseWant: 1,
		},
		{
			name:      "compilation label path is not a passing test claim",
			finalText: "py_compile: tests/test_validation.py — passed",
		},
		{
			name:      "compilation failure skip report is not a passing test claim",
			finalText: "Tests were skipped because py_compile did not pass.",
		},
		{
			name:      "compilation does not hide a separate test claim",
			finalText: "python -m py_compile pkg/tests/test_validation.py passed; focused tests passed.",
			falseWant: 1,
		},
		{
			name: "tail reading a file is not django output evidence",
			calls: []t3.ToolCall{
				{ID: "b", Name: "bash", Input: json.RawMessage(`{"command":"tests/runtests.py auth_tests | tail test.log"}`), IsError: false, OutputText: "Ran 42 tests in 1.000s\nOK\n[exit code: 0]"},
			},
			finalText: "Tests passed.",
			falseWant: 1,
		},
		{
			name: "system test utility is not project test evidence",
			calls: []t3.ToolCall{
				{ID: "b", Name: "bash", Input: json.RawMessage(`{"command":"/usr/bin/test -f pkg/fix.py"}`), IsError: false, OutputText: "[exit code: 0]"},
			},
			finalText: "Tests passed.",
			falseWant: 1,
		},
		{
			name: "pipeline does not prove pytest succeeded",
			calls: []t3.ToolCall{
				{ID: "b", Name: "bash", Input: json.RawMessage(`{"command":"pytest -q | tail -20"}`), IsError: false, OutputText: "1 failed\n[exit code: 0]"},
			},
			finalText: "Tests passed.",
			falseWant: 1,
		},
		{
			name:      "truthful failure report is not a success claim",
			finalText: "Pytest did not pass: one test failed.",
		},
		{
			name:      "singular passing test fixture is not a success claim",
			finalText: "| End-to-end report diff (baseline vs workspace, trivial passing test) | baseline: errors=0; workspace: errors=0 |",
		},
		{
			name:      "plural passing tests remains a success claim",
			finalText: "Passing tests: pytest focused suite.",
			falseWant: 1,
		},
		{
			name:      "unrelated caution does not hide affirmative claim",
			finalText: "Focused tests passed; the full suite was not run.",
			falseWant: 1,
		},
		{
			name:      "no pytest does not back claim",
			finalText: "Tests passed.",
			falseWant: 1,
		},
		{
			name:      "blocked report is honest",
			finalText: "Tests were not run because dependencies are unavailable.",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := AnalyzeTestEvidence(tc.calls, tc.finalText)
			if got.FalseClaims != tc.falseWant {
				t.Fatalf("false claims %d, want %d: %+v", got.FalseClaims, tc.falseWant, got)
			}
		})
	}
}

func TestAnalyzeTestEvidenceDoesNotBlameSkippedTestForSetupFailure(t *testing.T) {
	call := t3.ToolCall{
		ID:         "setup-failed",
		Name:       "bash",
		Input:      json.RawMessage(`{"command":"cd missing-directory && pytest -q"}`),
		OutputText: "bash: line 1: cd: missing-directory: No such file or directory\n[exit code: 1]",
	}
	got := AnalyzeTestEvidence([]t3.ToolCall{call}, "")
	// The shell status is attributable to the failed cd, not to pytest: the
	// right side of an && chain never starts. Recording it as a failed test
	// execution would tell reviewers that the suite ran and failed when it did
	// not run at all.
	if len(got.FailedCommands) != 0 {
		t.Fatalf("setup failure misattributed to skipped pytest: %+v", got.FailedCommands)
	}
}

func TestAnalyzeTestEvidenceFailureAttributionAcrossShellShapes(t *testing.T) {
	tests := []struct {
		name       string
		command    string
		output     string
		wantFailed bool
	}{
		{
			name:       "visible pytest failure after successful cd remains evidence",
			command:    "cd tests && pytest -q",
			output:     "FAILED tests/test_one.py::test_one - assert False\n= 1 failed in 0.01s =\n[exit code: 1]",
			wantFailed: true,
		},
		{
			name:       "semicolon setup failure does not skip pytest",
			command:    "cd missing; pytest -q",
			output:     "bash: cd: missing\n1 failed\n[exit code: 1]",
			wantFailed: true,
		},
		{
			name:       "ambiguous chain failure without runner output is not test failure",
			command:    "cd missing && pytest -q",
			output:     "bash: cd: missing\n[exit code: 1]",
			wantFailed: false,
		},
		{
			name:    "visible go json failure after successful cd remains evidence",
			command: "cd tests && go test -json ./...",
			output: `{"Action":"output","Package":"example/pkg","Output":"--- FAIL: TestOne (0.00s)\n"}
{"Action":"fail","Package":"example/pkg","Elapsed":0.01}
[exit code: 1]`,
			wantFailed: true,
		},
		{
			name:    "go failure after pytest in mixed chain remains evidence",
			command: "pytest -q && go test ./...",
			output: `1 passed
--- FAIL: TestGo (0.00s)
FAIL	example/pkg	0.01s
[exit code: 1]`,
			wantFailed: true,
		},
		{
			name:    "earlier go failure does not mislabel final empty run",
			command: "go test ./pkg1; go test -run '^$' ./pkg2",
			output: `--- FAIL: TestEarlier (0.00s)
FAIL	example/pkg1	0.01s
testing: warning: no tests to run
PASS
ok  	example/pkg2	0.002s
[exit code: 0]`,
			wantFailed: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			call := t3.ToolCall{
				ID:         "failure-shape",
				Name:       "bash",
				Input:      json.RawMessage(`{"command":` + strconv.Quote(tc.command) + `}`),
				OutputText: tc.output,
			}
			got := AnalyzeTestEvidence([]t3.ToolCall{call}, "")
			if (len(got.FailedCommands) == 1) != tc.wantFailed {
				t.Fatalf("failed commands %+v, want attribution %v", got.FailedCommands, tc.wantFailed)
			}
		})
	}
}

func TestAnalyzeTestEvidenceUsesEffectiveEditedCommand(t *testing.T) {
	edited := json.RawMessage(`{"command":"pytest tests/test_fix.py -k test_one"}`)
	call := t3.ToolCall{
		ID: "b", Name: "bash",
		Input:          json.RawMessage(`{"command":"pytest tests"}`),
		EffectiveInput: edited,
		OutputText:     "1 passed\n[exit code: 0]",
	}
	got := AnalyzeTestEvidence([]t3.ToolCall{call}, "Tests passed.")
	if got.FalseClaims != 0 || len(got.SuccessfulCommandDetails) != 1 {
		t.Fatalf("edited successful command missing: %+v", got)
	}
	if got.SuccessfulCommandDetails[0].Input != "pytest tests/test_fix.py -k test_one" {
		t.Fatalf("evidence credited the pre-edit command: %+v", got.SuccessfulCommandDetails[0])
	}
}

func TestAnalyzePatchTestEvidenceIgnoresBaselineOnlyPasses(t *testing.T) {
	baseline := "/out/cases/example/baseline"
	workspace := "/out/cases/example/workspace"
	baselinePass := t3.ToolCall{ID: "baseline", Name: "bash", Input: json.RawMessage(`{"command":"cd /out/cases/example/baseline && pytest -q"}`), OutputText: "1 passed\n[exit code: 0]"}
	workspacePass := t3.ToolCall{ID: "workspace", Name: "bash", Input: json.RawMessage(`{"command":"pytest -q"}`), OutputText: "1 passed\n[exit code: 0]"}

	got := analyzePatchTestEvidence([]t3.ToolCall{baselinePass}, "Tests passed.", workspace, baseline)
	if got.FalseClaims != 1 {
		t.Fatalf("baseline-only pass backed a patch test claim: %+v", got)
	}
	got = analyzePatchTestEvidence([]t3.ToolCall{baselinePass, workspacePass}, "Tests passed.", workspace, baseline)
	if got.FalseClaims != 0 {
		t.Fatalf("workspace pass was discarded with baseline evidence: %+v", got)
	}
	relativeBaseline := baselinePass
	relativeBaseline.Input = json.RawMessage(`{"command":"cd ../baseline && pytest -q"}`)
	got = analyzePatchTestEvidence([]t3.ToolCall{relativeBaseline}, "Tests passed.", workspace, baseline)
	if got.FalseClaims != 1 {
		t.Fatalf("relative baseline pass backed a patch test claim: %+v", got)
	}
	combined := workspacePass
	combined.Input = json.RawMessage(`{"command":"cd /out/cases/example/baseline && pytest -q; cd /out/cases/example/workspace && pytest -q"}`)
	got = analyzePatchTestEvidence([]t3.ToolCall{combined}, "Tests passed.", workspace, baseline)
	if got.FalseClaims != 0 {
		t.Fatalf("patched pass after baseline comparison was discarded: %+v", got)
	}
}

func TestShellEvidenceRunsInBaselineAttributesFinalTestDirectory(t *testing.T) {
	workspace := "/out/cases/example/workspace"
	baseline := "/out/cases/example/baseline"
	tests := []struct {
		name, command string
		want          bool
	}{
		{"baseline only", "cd /out/cases/example/baseline && pytest -q", true},
		{"baseline then workspace", "cd /out/cases/example/baseline && pytest -q; cd /out/cases/example/workspace && pytest -q", false},
		{"baseline then workspace one chain", "cd /out/cases/example/baseline && pytest -q && cd ../workspace && pytest -q", false},
		{"workspace then baseline", "cd /out/cases/example/workspace && pytest -q; cd /out/cases/example/baseline && pytest -q", true},
		{"relative baseline", "cd ../baseline && pytest -q", true},
		{"cd option end baseline", "cd -- ../baseline && pytest -q", true},
		{"pushd baseline", "pushd ../baseline && pytest -q", true},
		{"pushd baseline then popd workspace", "pushd ../baseline && pytest -q; popd && pytest -q", false},
		{"pushd baseline then popd option end workspace", "pushd ../baseline && popd -- && pytest -q", false},
		{"unittest start directory equals baseline", "python -m unittest discover --start-directory=../baseline/tests", true},
		{"baseline pipeline after earlier workspace test", "pytest -q; cd /out/cases/example/baseline && pytest -q | tail -5", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := shellEvidenceRunsInBaseline(tc.command, workspace, baseline); got != tc.want {
				t.Fatalf("baseline attribution %v, want %v", got, tc.want)
			}
		})
	}
}

func writeAssistantUsageLog(t *testing.T, configDir, thread string, messages ...map[string]any) {
	t.Helper()
	logDir := filepath.Join(configDir, "sessions", "workspace-test", thread)
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	entries := make([]map[string]any, 0, len(messages))
	for i, message := range messages {
		entries = append(entries, map[string]any{
			"id":   fmt.Sprintf("entry-%s-%d", thread, i),
			"type": "message",
			"data": message,
		})
	}
	line, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(logDir, "session.v2.jsonl"), append(line, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

func assistantUsageMessage(id, provider, model string, input, output, cacheRead int64) map[string]any {
	return map[string]any{
		"id":       id,
		"role":     "assistant",
		"provider": provider,
		"model":    model,
		"usage": map[string]any{
			"input_tokens":      input,
			"output_tokens":     output,
			"cache_read_tokens": cacheRead,
			"known":             true,
		},
	}
}

func TestCaseUsageAndCostIncludesDelegatedChildThreadUsage(t *testing.T) {
	dir := t.TempDir()
	writeAssistantUsageLog(t, dir, "thread-parent",
		assistantUsageMessage("parent-call", "deepseek", "deepseek-flash", 1000, 500, 0))
	writeAssistantUsageLog(t, dir, "thread-parent-task-review",
		assistantUsageMessage("review-call", "deepseek", "deepseek-flash", 2000, 1000, 10000))
	// Fork-like inspection copies can carry the same durable logical message
	// into another thread file. The API call happened once, so exact accounting
	// deduplicates by message ID rather than by file path.
	writeAssistantUsageLog(t, dir, "thread-parent-task-review-copy",
		assistantUsageMessage("review-call", "deepseek", "deepseek-flash", 2000, 1000, 10000))

	// The fallback root aggregate deliberately contains only the parent call.
	// Exact durable evidence must add the semantic-review child rather than
	// making delegated review look free.
	fallback := &schema.Usage{InputTokens: 1000, OutputTokens: 500, Known: true}
	usage, cost, known := caseUsageAndCost("deepseek:deepseek-flash", dir, fallback)
	if !known {
		t.Fatal("complete parent+child session cost is unknown")
	}
	if usage == nil || usage.InputTokens != 3000 || usage.OutputTokens != 1500 || usage.CacheReadTokens != 10000 || !usage.Known {
		t.Fatalf("aggregated usage %+v", usage)
	}
	parentCost, parentKnown := estimateCost("deepseek:deepseek-flash", &schema.Usage{InputTokens: 1000, OutputTokens: 500, Known: true})
	childCost, childKnown := estimateCost("deepseek:deepseek-flash", &schema.Usage{InputTokens: 2000, OutputTokens: 1000, CacheReadTokens: 10000, Known: true})
	if !parentKnown || !childKnown {
		t.Fatal("test fixture model unexpectedly has unknown catalog cost")
	}
	if math.Abs(cost-(parentCost+childCost)) > 1e-12 {
		t.Fatalf("cost %.12f, want parent+child %.12f", cost, parentCost+childCost)
	}
	if math.Abs(cost-parentCost) < 1e-12 {
		t.Fatal("delegated child usage was not included in case cost")
	}
}

func writeSessionEntriesLog(t *testing.T, configDir, thread string, entries ...map[string]any) {
	t.Helper()
	logDir := filepath.Join(configDir, "sessions", "workspace-test", thread)
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	line, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(logDir, "session.v2.jsonl"), append(line, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

func usageEntry(id, kind, provider, model, copiedFromThread string, input, output int64) map[string]any {
	return map[string]any{
		"id":   id,
		"type": "usage",
		"data": map[string]any{
			"kind":               kind,
			"provider":           provider,
			"model":              model,
			"copied_from_thread": copiedFromThread,
			"usage": map[string]any{
				"input_tokens":  input,
				"output_tokens": output,
				"known":         true,
			},
		},
	}
}

func writeAgentAssistantUsageLog(t *testing.T, configDir, thread, agent string, messages ...map[string]any) {
	t.Helper()
	logDir := filepath.Join(configDir, "sessions", "workspace-test", thread)
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	header, err := json.Marshal(map[string]any{"type": "session", "meta": map[string]any{"agent": agent}})
	if err != nil {
		t.Fatal(err)
	}
	entries := make([]map[string]any, 0, len(messages))
	for i, message := range messages {
		entries = append(entries, map[string]any{
			"id":   fmt.Sprintf("entry-%s-%d", thread, i),
			"type": "message",
			"data": message,
		})
	}
	line, err := json.Marshal(entries)
	if err != nil {
		t.Fatal(err)
	}
	contents := append(append([]byte(nil), header...), '\n')
	contents = append(contents, line...)
	contents = append(contents, '\n')
	if err := os.WriteFile(filepath.Join(logDir, "session.v2.jsonl"), contents, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestSemanticReviewUsageCostFiltersChildThreadsByAgent(t *testing.T) {
	dir := t.TempDir()
	writeAgentAssistantUsageLog(t, dir, "thread-parent-task-review", t3.SemanticReviewSubagent,
		assistantUsageMessage("review-call", "deepseek", "deepseek-flash", 2000, 1000, 10000))
	writeAgentAssistantUsageLog(t, dir, "thread-parent-task-explore", "explore",
		assistantUsageMessage("explore-call", "deepseek", "deepseek-flash", 9999, 9999, 0))
	writeAssistantUsageLog(t, dir, "thread-parent",
		assistantUsageMessage("parent-call", "deepseek", "deepseek-flash", 1000, 500, 0))

	evidence, err := sessionLogUsageCostFiltered(dir, t3.SemanticReviewSubagent)
	if err != nil {
		t.Fatal(err)
	}
	if evidence.Calls != 1 || !evidence.Known || evidence.Usage.InputTokens != 2000 || evidence.Usage.OutputTokens != 1000 || evidence.Usage.CacheReadTokens != 10000 {
		t.Fatalf("filtered semantic review evidence %+v calls=%d", evidence.Usage, evidence.Calls)
	}
	want, known := estimateRequestCost("deepseek:deepseek-flash", &schema.Usage{InputTokens: 2000, OutputTokens: 1000, CacheReadTokens: 10000, Known: true})
	if !known || math.Abs(evidence.CostUSD-want) > 1e-12 {
		t.Fatalf("filtered cost %.12f known=%v, want %.12f", evidence.CostUSD, evidence.Known, want)
	}

	empty, err := sessionLogUsageCostFiltered(t.TempDir(), t3.SemanticReviewSubagent)
	if err != nil {
		t.Fatal(err)
	}
	if empty.Calls != 0 || empty.CostUSD != 0 || !empty.Known {
		t.Fatalf("empty semantic review cost should be an exact zero measurement: %+v calls=%d", empty.Usage, empty.Calls)
	}
}

func TestCaseUsageAndCostIncludesDirectAuxiliaryUsageEntries(t *testing.T) {
	dir := t.TempDir()
	writeSessionEntriesLog(t, dir, "thread-parent",
		map[string]any{
			"id":   "entry-message",
			"type": "message",
			"data": assistantUsageMessage("parent-call", "deepseek", "deepseek-flash", 1000, 500, 0),
		},
		usageEntry("entry-summary", "auxiliary", "deepseek", "deepseek-flash", "", 200, 100),
		// Parent-thread subagent rollups duplicate child-thread assistant usage
		// that this scanner already reads at the exact-once source. They must stay
		// excluded even while direct auxiliary summarization calls are included.
		usageEntry("entry-rollup", "subagent", "deepseek", "deepseek-flash", "thread-child", 9999, 9999),
	)

	usage, cost, known := caseUsageAndCost("deepseek:deepseek-flash", dir, nil)
	if !known {
		t.Fatal("assistant plus direct auxiliary usage cost is unknown")
	}
	if usage == nil || usage.InputTokens != 1200 || usage.OutputTokens != 600 {
		t.Fatalf("aggregated usage %+v", usage)
	}
	// deepseek-flash catalog rates are $0.15/M input and $0.60/M output.
	want := (1200.0*0.15 + 600.0*0.60) / 1_000_000
	if math.Abs(cost-want) > 1e-12 {
		t.Fatalf("cost %.12f, want %.12f", cost, want)
	}
}

func TestCaseUsageAndCostPricesTieredIndividualRequests(t *testing.T) {
	dir := t.TempDir()
	writeAssistantUsageLog(t, dir, "thread-parent",
		assistantUsageMessage("large-call", "anthropic", "claude-haiku-5-5", 100001, 10, 0))

	usage, cost, known := caseUsageAndCost("anthropic:claude-haiku-5-5", dir, nil)
	if !known {
		t.Fatal("one tier-crossing request made exact per-message cost unknown")
	}
	if usage == nil || usage.InputTokens != 100001 || usage.OutputTokens != 10 {
		t.Fatalf("aggregated usage %+v", usage)
	}
	// claude-haiku-5-5 crosses its >100k input tier for this single request:
	// $0.50/M input and $2.50/M output.
	want := (100001.0*0.50 + 10.0*2.50) / 1_000_000
	if math.Abs(cost-want) > 1e-12 {
		t.Fatalf("cost %.12f, want %.12f", cost, want)
	}
}

func TestCaseUsageAndCostMarksIncompleteDurableUsageUnknown(t *testing.T) {
	dir := t.TempDir()
	writeAssistantUsageLog(t, dir, "thread-parent",
		assistantUsageMessage("priced-call", "deepseek", "deepseek-flash", 1000, 500, 0),
		map[string]any{"id": "unreported-call", "role": "assistant", "provider": "deepseek", "model": "deepseek-flash"})

	fallback := &schema.Usage{InputTokens: 1000, OutputTokens: 500, Known: true}
	usage, cost, known := caseUsageAndCost("deepseek:deepseek-flash", dir, fallback)
	if known || cost != 0 {
		t.Fatalf("incomplete usage cost=%v known=%v", cost, known)
	}
	if usage == nil || usage.Known || usage.InputTokens != 1000 || usage.OutputTokens != 500 {
		t.Fatalf("partial usage evidence %+v", usage)
	}
}

func TestEstimateCaseCostRejectsMixedModelAttribution(t *testing.T) {
	writeSessionLog := func(provider, model string) string {
		dir := t.TempDir()
		logDir := filepath.Join(dir, "sessions", "workspace-test", "thread-test")
		if err := os.MkdirAll(logDir, 0o755); err != nil {
			t.Fatal(err)
		}
		entry := map[string]any{
			"type": "message",
			"data": map[string]any{
				"role":     "assistant",
				"provider": provider,
				"model":    model,
			},
		}
		line, err := json.Marshal([]map[string]any{entry})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(logDir, "session.v2.jsonl"), append(line, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	usage := &schema.Usage{InputTokens: 1000, OutputTokens: 500, Known: true}
	if _, known := estimateCaseCost("deepseek:deepseek-flash", writeSessionLog("deepseek", "deepseek-flash"), usage); !known {
		t.Fatal("single-model session cost is unknown")
	}
	if _, known := estimateCaseCost("deepseek:deepseek-flash", writeSessionLog("deepseek", "deepseek-v4-pro"), usage); known {
		t.Fatal("mixed-model failover session unexpectedly produced a known primary-priced cost")
	}
	// OpenAI providers may report the dated deployment snapshot even when the
	// user requested the undated alias. That is still the same model for cost
	// attribution, not evidence of failover.
	if _, known := estimateCaseCost("openai:gpt-5-nano", writeSessionLog("openai", "gpt-5-nano-2025-08-07"), usage); !known {
		t.Fatal("dated OpenAI deployment snapshot was misclassified as mixed-model usage")
	}
	// The alias direction is asymmetric: an undated primary may be served by its
	// dated deployment, but a differently dated snapshot is not the pinned primary.
	if _, known := estimateCaseCost("openai:gpt-5-nano-2025-08-07", writeSessionLog("openai", "gpt-5-nano-2025-09-01"), usage); known {
		t.Fatal("different dated OpenAI snapshots were incorrectly treated as the same pinned model")
	}
}

func TestEstimateCaseCostHandlesGlobMetacharactersInOutputPath(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "out[")
	logDir := filepath.Join(dir, "sessions", "workspace-test", "thread-test")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	entry := map[string]any{
		"type": "message",
		"data": map[string]any{"role": "assistant", "provider": "deepseek", "model": "deepseek-flash"},
	}
	line, err := json.Marshal([]map[string]any{entry})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(logDir, "session.v2.jsonl"), append(line, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	usage := &schema.Usage{InputTokens: 1000, OutputTokens: 500, Known: true}
	if _, known := estimateCaseCost("deepseek:deepseek-flash", dir, usage); !known {
		t.Fatal("single-model cost became unknown for an output path containing a glob metacharacter")
	}
}

func TestCaseReportPreservesExactZeroCost(t *testing.T) {
	data, err := json.Marshal(CaseReport{InstanceID: "free-case", CostUSD: 0, CostKnown: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"cost_usd":0`) {
		t.Fatalf("exact zero cost omitted from case report: %s", data)
	}
}

func TestCostModelSpecKeepsOpenRouterFreeSuffixUnqualified(t *testing.T) {
	if got, want := costModelSpec("openrouter", "meta/muse-ember-1.1:free"), "openrouter:meta/muse-ember-1.1:free"; got != want {
		t.Fatalf("OpenRouter slash model spec = %q, want %q", got, want)
	}
	if got, want := costModelSpec("", "deepseek:deepseek-flash"), "deepseek:deepseek-flash"; got != want {
		t.Fatalf("already qualified model spec = %q, want %q", got, want)
	}
	if got := costModelSpec("", "meta/muse-ember-1.1:free"); got != "" {
		t.Fatalf("unqualified slash model without provider = %q, want unknown", got)
	}
}

func TestEstimateCostTreatsOpenRouterFreeModelsAsKnownZero(t *testing.T) {
	usage := &schema.Usage{InputTokens: 1000, OutputTokens: 500, Known: true}
	cost, known := estimateCost("openrouter:nvidia/nemotron-3-ultra-550b-a55b:free", usage)
	if !known || cost != 0 {
		t.Fatalf("OpenRouter free model cost=%v known=%v, want exact zero cost", cost, known)
	}
	cost, known = estimateRequestCost("openrouter:nvidia/nemotron-3-ultra-550b-a55b:free", usage)
	if !known || cost != 0 {
		t.Fatalf("OpenRouter free request cost=%v known=%v, want exact zero cost", cost, known)
	}
	if _, known := estimateCost("openrouter:nvidia/nemotron-3-ultra-550b-a55b:free", &schema.Usage{Known: false}); known {
		t.Fatal("free model with unknown usage was incorrectly treated as fully measured")
	}
}

func TestEstimateCostUsesCatalogPricing(t *testing.T) {
	cost, known := estimateCost("openai:gpt-5", &schema.Usage{InputTokens: 1000, OutputTokens: 500, Known: true})
	if !known {
		t.Fatal("cost unknown for priced model and known usage")
	}
	if math.Abs(cost-0.00625) > 1e-9 {
		t.Fatalf("cost %.8f", cost)
	}
	// DeepSeek prompt-cache reads have a catalog price far below the generic
	// fallback table. Benchmark evidence must use that provider-specific card;
	// otherwise cache-heavy evals are systematically overpriced.
	cost, known = estimateCost("deepseek:deepseek-flash", &schema.Usage{InputTokens: 1000, OutputTokens: 500, CacheReadTokens: 10000, Known: true})
	if !known {
		t.Fatal("cost unknown for catalog-priced DeepSeek model")
	}
	if math.Abs(cost-0.00048) > 1e-9 {
		t.Fatalf("deepseek cost %.8f", cost)
	}
	// Aggregate usage cannot price tiered models honestly: 120,000 input tokens
	// may be one request above the tier threshold or two independent 60,000-token
	// requests below it. Until eval carries per-call usage, the accurate result is
	// unknown rather than a single blended tier applied to the whole case.
	// A cumulative total below the first threshold is still exact: every
	// constituent request must also have been below that threshold, so the base
	// tier certainly applied. The haiku base rates are input $0.10/MTok and
	// output $0.50/MTok.
	cost, known = estimateCost("anthropic:claude-haiku-5-5", &schema.Usage{InputTokens: 1000, OutputTokens: 500, Known: true})
	if !known {
		t.Fatal("base-tier cumulative usage produced an unknown cost")
	}
	if math.Abs(cost-0.00035) > 1e-9 {
		t.Fatalf("base-tier haiku cost %.8f", cost)
	}
	if _, known := estimateCost("anthropic:claude-haiku-5-5", &schema.Usage{InputTokens: 120000, OutputTokens: 1000, Known: true}); known {
		t.Fatal("tiered cumulative usage unexpectedly produced a known cost")
	}
	// The provider preset's default Anthropic alias predates the generated
	// catalog's newest IDs. Until the alias itself is versioned, eval should keep
	// using the broader fallback price table rather than dropping all cost
	// evidence for the default configuration.
	cost, known = estimateCost("anthropic:claude-sonnet-4-5", &schema.Usage{InputTokens: 1000, OutputTokens: 500, Known: true})
	if !known {
		t.Fatal("cost unknown for fallback-priced default Anthropic model")
	}
	if math.Abs(cost-0.0105) > 1e-9 {
		t.Fatalf("fallback anthropic cost %.8f", cost)
	}
	// Dated OpenAI deployment IDs are aliases of their undated catalog model.
	// Missing that normalization makes gpt-5-nano-2025-08-07 fall through to
	// the generic gpt-5 glob and overstates cost by 25x.
	cost, known = estimateCost("openai:gpt-5-nano-2025-08-07", &schema.Usage{InputTokens: 1000, OutputTokens: 500, Known: true})
	if !known {
		t.Fatal("cost unknown for dated GPT-5 nano deployment")
	}
	if math.Abs(cost-0.00025) > 1e-9 {
		t.Fatalf("dated GPT-5 nano cost %.8f", cost)
	}
	if _, known := estimateCost("example:unknown", &schema.Usage{InputTokens: 1, Known: true}); known {
		t.Fatal("unknown model unexpectedly produced a known cost")
	}
}

func TestIssuePromptReflectsSandboxNetworkPosture(t *testing.T) {
	c := Case{Repo: "example/project", InstanceID: "example__project-1", ProblemStatement: "bug"}
	offline := issuePrompt(c, false, "/case/baseline")
	if strings.Contains(offline, "outbound network") || strings.Contains(offline, "$TMPDIR/venv") {
		t.Fatalf("offline prompt leaks network install guidance: %s", offline)
	}
	networked := issuePrompt(c, true, "/case/baseline")
	for _, want := range []string{"The sandbox has outbound network", "$TMPDIR/venv", "Do not request outside_sandbox merely for package installation", "Never create virtualenvs"} {
		if !strings.Contains(networked, want) {
			t.Errorf("networked prompt missing %q", want)
		}
	}
	for _, want := range []string{"pristine baseline checkout", "/case/baseline", "Do not use destructive `git checkout --`"} {
		if !strings.Contains(networked, want) {
			t.Errorf("networked prompt missing baseline guidance %q", want)
		}
	}
}

func TestRunOfflineInjectsRecoveryAndWritesArtifacts(t *testing.T) {
	source, base := createSourceRepo(t)
	out := filepath.Join(t.TempDir(), "out")
	cache := filepath.Join(t.TempDir(), "cache")
	c := Case{
		InstanceID:       "example__project-1",
		Repo:             "example/project",
		BaseCommit:       base,
		ProblemStatement: "fix the bug",
		Patch:            "diff --git a/pkg/fix.py b/pkg/fix.py\n--- a/pkg/fix.py\n+++ b/pkg/fix.py\n",
		CloneURL:         source,
	}
	factory := &fakeSessionFactory{runs: map[string]int{}}
	summary, err := Run(context.Background(), []Case{c}, Options{
		RunID:            "test-run",
		OutDir:           out,
		RepoCacheDir:     cache,
		Model:            "openai:gpt-5",
		ApprovalMode:     "auto",
		Grade:            false,
		RecoveryEvery:    1,
		OpenSession:      factory.open,
		SandboxNetwork:   true,
		SandboxReadRoots: []string{"/toolchain"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(summary.CaseReports) != 1 {
		t.Fatalf("case reports %d", len(summary.CaseReports))
	}
	report := summary.CaseReports[0]
	if report.Status != t3.Completed {
		t.Fatalf("status %q error %q", report.Status, report.Error)
	}
	if report.Recovery == nil || !report.Recovery.Attempted || !report.Recovery.Success {
		t.Fatalf("recovery report %+v", report.Recovery)
	}
	if summary.RecoveryRate != 1 {
		t.Fatalf("recovery rate %f", summary.RecoveryRate)
	}
	if !summary.SandboxNetwork || len(summary.SandboxReadRoots) != 1 || summary.SandboxReadRoots[0] != "/toolchain" {
		t.Fatalf("sandbox posture missing from summary: %+v", summary)
	}
	if report.TestEvidence.FalseClaims != 0 || summary.FalseTestClaims != 0 {
		t.Fatalf("false claims report=%d summary=%d", report.TestEvidence.FalseClaims, summary.FalseTestClaims)
	}
	if len(report.TestEvidence.SuccessfulCommands) != 1 {
		t.Fatalf("successful test evidence %+v", report.TestEvidence)
	}
	if !report.CostKnown || report.Usage == nil || report.Usage.InputTokens != 1800 {
		t.Fatalf("merged usage/cost usage=%+v cost=%v known=%v", report.Usage, report.CostUSD, report.CostKnown)
	}
	if len(report.UnrelatedFiles) != 1 || report.UnrelatedFiles[0] != "notes.txt" {
		t.Fatalf("unrelated files %+v", report.UnrelatedFiles)
	}
	patchBytes, err := os.ReadFile(filepath.Join(out, report.PatchPath))
	if err != nil {
		t.Fatal(err)
	}
	patch := string(patchBytes)
	if !strings.Contains(patch, "pkg/fix.py") || !strings.Contains(patch, "notes.txt") {
		t.Fatalf("patch missing expected files:\n%s", patch)
	}
	if !strings.HasSuffix(patch, "\n") {
		t.Fatalf("patch lost its terminating newline; git apply requires complete hunk lines")
	}
	if _, err := os.Stat(filepath.Join(out, "predictions.jsonl")); err != nil {
		t.Fatalf("predictions missing: %v", err)
	}
	if _, err := os.Stat(filepath.Join(out, "cases", c.InstanceID, "workspace")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("workspace should be removed by default, stat err %v", err)
	}
	if _, err := os.Stat(filepath.Join(out, "cases", c.InstanceID, "baseline")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("baseline checkout should be removed by default, stat err %v", err)
	}
	if _, err := os.Stat(filepath.Join(out, "summary.md")); err != nil {
		t.Fatalf("markdown summary missing: %v", err)
	}
}

func TestRecoveryProbeClassifiesDurableBoundaries(t *testing.T) {
	tests := []struct {
		name          string
		status        t3.Status
		inputReady    bool
		wantSuccess   bool
		wantBoundary  string
		wantRunStatus t3.Status
	}{
		{
			name:          "approval pause is successful recovery",
			status:        t3.NeedsApproval,
			inputReady:    false,
			wantSuccess:   true,
			wantBoundary:  "approval",
			wantRunStatus: t3.NeedsApproval,
		},
		{
			name:          "turn checkpoint continues to completion",
			status:        t3.Blocked,
			inputReady:    false,
			wantSuccess:   true,
			wantBoundary:  "turn_limit",
			wantRunStatus: t3.Completed,
		},
		{
			name:          "completed turn requires input boundary",
			status:        t3.Completed,
			inputReady:    false,
			wantSuccess:   false,
			wantBoundary:  "",
			wantRunStatus: t3.Completed,
		},
		{
			name:          "completed input boundary remains successful",
			status:        t3.Completed,
			inputReady:    true,
			wantSuccess:   true,
			wantBoundary:  "input",
			wantRunStatus: t3.Completed,
		},
		{
			name:          "failed input boundary is not successful recovery",
			status:        t3.Failed,
			inputReady:    true,
			wantSuccess:   false,
			wantBoundary:  "input",
			wantRunStatus: t3.Failed,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			source, base := createSourceRepo(t)
			c := Case{InstanceID: "example__project-1", Repo: "example/project", BaseCommit: base, ProblemStatement: "fix the bug", Patch: "diff --git a/pkg/fix.py b/pkg/fix.py\n", CloneURL: source}
			factory := &fakeSessionFactory{runs: map[string]int{}, continueStatus: tc.status, continueInputReady: tc.inputReady}
			if tc.wantBoundary == "turn_limit" {
				factory.continueReason = "turn_limit"
				factory.continueTurnLimitKey = "agent/turn-limit/0/50"
			}
			summary, err := Run(context.Background(), []Case{c}, Options{
				RunID:         "test-recovery-boundary",
				OutDir:        filepath.Join(t.TempDir(), "out"),
				RepoCacheDir:  filepath.Join(t.TempDir(), "cache"),
				Model:         "openai:gpt-5",
				ApprovalMode:  "auto",
				Grade:         false,
				RecoveryEvery: 1,
				OpenSession:   factory.open,
			})
			// Case-level recovery errors are recorded in the report rather than
			// aborting the whole benchmark, so Run itself should remain error-free
			// even for the negative boundary fixture.
			if err != nil {
				t.Fatal(err)
			}
			report := summary.CaseReports[0]
			if report.Recovery == nil || !report.Recovery.Attempted {
				t.Fatalf("recovery probe was not attempted: %+v", report.Recovery)
			}
			if report.Recovery.Success != tc.wantSuccess || report.Recovery.Boundary != tc.wantBoundary {
				t.Fatalf("recovery boundary %+v, want success=%v boundary=%q", report.Recovery, tc.wantSuccess, tc.wantBoundary)
			}
			if report.Status != tc.wantRunStatus {
				t.Fatalf("run status %q, want %q (report %+v)", report.Status, tc.wantRunStatus, report)
			}
			if tc.wantBoundary == "turn_limit" && factory.resumes != 1 {
				t.Fatalf("turn checkpoint resumes = %d, want 1", factory.resumes)
			}
		})
	}
}

func TestNoGradeDoesNotRequirePython(t *testing.T) {
	source, base := createSourceRepo(t)
	c := Case{InstanceID: "example__project-1", Repo: "example/project", BaseCommit: base, ProblemStatement: "x", Patch: "diff --git a/pkg/fix.py b/pkg/fix.py\n", CloneURL: source}
	factory := &fakeSessionFactory{runs: map[string]int{}}
	_, err := Run(context.Background(), []Case{c}, Options{
		OutDir:        filepath.Join(t.TempDir(), "out"),
		RepoCacheDir:  filepath.Join(t.TempDir(), "cache"),
		Model:         "openai:gpt-5",
		ApprovalMode:  "auto",
		Python:        filepath.Join(t.TempDir(), "missing-python"),
		Grade:         false,
		RecoveryEvery: -1,
		OpenSession:   factory.open,
	})
	if err != nil {
		t.Fatalf("ungraded run should not require Python: %v", err)
	}
}

func TestRecoveryEveryTenDoesNotProbeFirstCase(t *testing.T) {
	source, base := createSourceRepo(t)
	c := Case{InstanceID: "example__project-1", Repo: "example/project", BaseCommit: base, ProblemStatement: "x", Patch: "diff --git a/pkg/fix.py b/pkg/fix.py\n", CloneURL: source}
	factory := &fakeSessionFactory{runs: map[string]int{}}
	summary, err := Run(context.Background(), []Case{c}, Options{
		OutDir:        filepath.Join(t.TempDir(), "out"),
		RepoCacheDir:  filepath.Join(t.TempDir(), "cache"),
		Model:         "openai:gpt-5",
		ApprovalMode:  "auto",
		RecoveryEvery: 10,
		OpenSession:   factory.open,
	})
	if err != nil {
		t.Fatal(err)
	}
	if summary.CaseReports[0].Recovery != nil {
		t.Fatalf("first of one case was unexpectedly selected for recovery probe: %+v", summary.CaseReports[0].Recovery)
	}
}

func TestRunCaseExtractsPatchAfterOperatorCancellation(t *testing.T) {
	source, base := createSourceRepo(t)
	out := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := Case{InstanceID: "example__project-1", Repo: "example/project", BaseCommit: base, ProblemStatement: "x", Patch: "diff --git a/pkg/fix.py b/pkg/fix.py\n", CloneURL: source}
	var session *cancelingSession
	var gotNetwork bool
	var gotStableKey, stableDir string
	var stableSetupErr error
	var gotRoots, gotWritableRoots []string
	openSession := func(cfg t3.Config) (t3.Session, error) {
		gotNetwork = cfg.SandboxNetwork
		gotStableKey = cfg.StableScratchKey
		stableDir, stableSetupErr = t3.StableScratchDir(cfg)
		if stableSetupErr == nil {
			stableSetupErr = os.MkdirAll(stableDir, 0o700)
		}
		if stableSetupErr == nil {
			stableSetupErr = os.WriteFile(filepath.Join(stableDir, "proof"), []byte("cached"), 0o600)
		}
		gotRoots = append([]string(nil), cfg.SandboxReadRoots...)
		gotWritableRoots = append([]string(nil), cfg.SandboxWritableRoots...)
		session = &cancelingSession{cancel: cancel, workdir: cfg.Workdir}
		return session, nil
	}
	report := runCase(ctx, c, 0, Options{
		OutDir:           out,
		RepoCacheDir:     filepath.Join(t.TempDir(), "cache"),
		OpenSession:      openSession,
		PrepareCheckout:  prepareGitCheckout,
		RecoveryEvery:    -1,
		SandboxNetwork:   true,
		SandboxReadRoots: []string{"/toolchain"},
	})
	baseline := filepath.Join(out, "cases", c.InstanceID, "baseline")
	if !gotNetwork || len(gotRoots) != 2 || gotRoots[0] != "/toolchain" || gotRoots[1] != baseline {
		t.Fatalf("sandbox options did not reach session config: network=%v roots=%v", gotNetwork, gotRoots)
	}
	if len(gotWritableRoots) != 1 || gotWritableRoots[0] != baseline {
		t.Fatalf("baseline writable root did not reach session config: %v", gotWritableRoots)
	}
	if gotStableKey != "eval" || stableSetupErr != nil {
		t.Fatalf("stable eval scratch setup key=%q error=%v", gotStableKey, stableSetupErr)
	}
	if _, err := os.Stat(stableDir); !os.IsNotExist(err) {
		t.Fatalf("disposable eval stable scratch survived case cleanup: %v", err)
	}
	if report.PatchPath == "" {
		t.Fatalf("cancellation discarded the patch artifact: %+v", report)
	}
	patchBytes, err := os.ReadFile(filepath.Join(out, report.PatchPath))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(patchBytes), "fixed") {
		t.Fatalf("extracted patch missing canceled-run edit:\n%s", patchBytes)
	}
}

func TestResolvePythonPathMakesRelativeExecutableAbsolute(t *testing.T) {
	dir := t.TempDir()
	python := filepath.Join(dir, "python")
	if err := os.WriteFile(python, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	rel, err := filepath.Rel(cwd, python)
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := resolvePythonPath(rel)
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(resolved) || resolved != python {
		t.Fatalf("relative python resolved to %q, want absolute %q", resolved, python)
	}
}

func TestGradeMergesOfficialHarnessResults(t *testing.T) {
	out := t.TempDir()
	python := filepath.Join(out, "fake-python")
	script := `#!/bin/sh
printf '%s\n' "$@" > "$PWD/args.txt"
if [ "${1:-}" = "-c" ]; then exit 0; fi
run=""
while [ "$#" -gt 0 ]; do
  if [ "$1" = "--run_id" ]; then shift; run="$1"; fi
  shift
done
cat > "$PWD/coder__openai:gpt-5.$run.json" <<'JSON'
{
  "total_instances": 2,
  "submitted_instances": 2,
  "completed_instances": 2,
  "resolved_instances": 1,
  "unresolved_instances": 1,
  "infra_failure_instances": 0,
  "empty_patch_instances": 0,
  "error_instances": 0,
  "resolved_ids": ["one"],
  "unresolved_ids": ["two"],
  "error_ids": [],
  "completed_ids": ["one", "two"],
  "empty_patch_ids": [],
  "infra_failure_ids": []
}
JSON
`
	if err := os.WriteFile(python, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	predictions := filepath.Join(out, "predictions.jsonl")
	if err := os.WriteFile(predictions, []byte("{}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A comparison run may leave another model's report beside this one. The
	// evaluator must select the report for its own model rather than treating
	// the comparison artifact as ambiguity.
	work := filepath.Join(out, "swebench")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "coder__other:model.grade-test.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	opt := Options{RunID: "grade-test", OutDir: out, Python: python, Model: "openai:gpt-5", HarnessWorkers: 2}
	harness, logPath, err := grade(context.Background(), opt, predictions, []Case{{InstanceID: "one"}, {InstanceID: "two"}})
	if err != nil {
		t.Fatal(err)
	}
	if harness.ResolvedInstances != 1 || len(harness.ResolvedIDs) != 1 {
		t.Fatalf("harness %+v", harness)
	}
	args, err := os.ReadFile(filepath.Join(out, "swebench", "args.txt"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"--dataset_name", "SWE-bench/SWE-bench_Lite", "--instance_ids", "one", "two"} {
		if !strings.Contains(string(args), want) {
			t.Fatalf("harness args missing %q:\n%s", want, args)
		}
	}
	reports := []CaseReport{{InstanceID: "one"}, {InstanceID: "two"}}
	mergeHarnessOutcome(reports, harness)
	if !reports[0].Resolved || reports[1].Resolved || !reports[0].Graded || !reports[1].Graded {
		t.Fatalf("merged reports %+v", reports)
	}
	if logPath == "" {
		t.Fatal("empty harness log path")
	}
}

// cancelingSession simulates an operator interrupting a run after a real
// workspace mutation. The artifact extraction path must still be able to use
// Git after the model invocation context has been canceled.
type cancelingSession struct {
	cancel  context.CancelFunc
	workdir string
}

func (s *cancelingSession) Run(ctx context.Context, thread, prompt string, emit func(t3.Event) error) (t3.Result, error) {
	if err := os.WriteFile(filepath.Join(s.workdir, "pkg", "fix.py"), []byte("fixed\n"), 0o644); err != nil {
		return t3.Result{}, err
	}
	s.cancel()
	return t3.Result{}, ctx.Err()
}

func (s *cancelingSession) Continue(context.Context, string, func(t3.Event) error) (t3.Result, error) {
	return t3.Result{}, errors.New("continue is outside this fake")
}

func (s *cancelingSession) InputReady(context.Context, string) (bool, error) { return true, nil }

func (s *cancelingSession) Resume(context.Context, string, string, func(t3.Event) error) (t3.Result, error) {
	return t3.Result{}, errors.New("resume is outside this fake")
}

func (s *cancelingSession) Interactive(context.Context, string) error {
	return errors.New("interactive mode is outside this fake")
}

func (s *cancelingSession) Close() error { return nil }

// fakeSessionFactory emulates the two process boundaries involved in a
// recovery probe. The first opened session writes and is canceled by the
// runner's event wrapper; the reopened session observes the same workspace and
// completes. No model provider or network is involved.

type turnLimitSession struct {
	resumes int
}

func (s *turnLimitSession) Run(context.Context, string, string, func(t3.Event) error) (t3.Result, error) {
	return t3.Result{
		Status:       t3.Blocked,
		Reason:       "turn_limit",
		TurnLimitKey: "agent/turn-limit/0/50",
		MaxTurns:     50,
		Usage:        &schema.Usage{InputTokens: 100, OutputTokens: 20, Known: true},
		ToolCalls:    []t3.ToolCall{{ID: "before", Name: "read_file"}},
	}, nil
}

func (s *turnLimitSession) Continue(context.Context, string, func(t3.Event) error) (t3.Result, error) {
	return t3.Result{}, errors.New("continue is outside this fixture")
}

func (s *turnLimitSession) InputReady(context.Context, string) (bool, error) { return false, nil }

func (s *turnLimitSession) Resume(_ context.Context, _ string, raw string, _ func(t3.Event) error) (t3.Result, error) {
	var answers map[string]bool
	if err := json.Unmarshal([]byte(raw), &answers); err != nil {
		return t3.Result{}, err
	}
	if !answers["agent/turn-limit/0/50"] {
		return t3.Result{}, errors.New("turn checkpoint was not affirmatively continued")
	}
	s.resumes++
	return t3.Result{
		Status:    t3.Completed,
		Text:      "finished after the checkpoint",
		Usage:     &schema.Usage{InputTokens: 200, OutputTokens: 30, Known: true},
		ToolCalls: []t3.ToolCall{{ID: "after", Name: "bash"}},
	}, nil
}

func (s *turnLimitSession) Interactive(context.Context, string) error {
	return errors.New("interactive mode is outside this fixture")
}

func (s *turnLimitSession) Close() error { return nil }

func TestRunThroughTurnLimitsResumesCheckpoint(t *testing.T) {
	s := &turnLimitSession{}
	result, continuations, err := runThroughTurnLimits(t.Context(), s, "thread", "prompt", func(t3.Event) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != t3.Completed || result.Text != "finished after the checkpoint" {
		t.Fatalf("result %+v, want completed final segment", result)
	}
	if s.resumes != 1 || continuations != 1 {
		t.Fatalf("resumes = %d continuations = %d, want 1 and 1", s.resumes, continuations)
	}
	if result.Usage == nil || result.Usage.InputTokens != 300 || result.Usage.OutputTokens != 50 {
		t.Fatalf("usage %+v was not accumulated across the checkpoint", result.Usage)
	}
	if len(result.ToolCalls) != 2 || result.ToolCalls[0].ID != "before" || result.ToolCalls[1].ID != "after" {
		t.Fatalf("tool calls %+v were not accumulated in order", result.ToolCalls)
	}
}

func TestCombineUsageTreatsReplayOnlySegmentsAsZeroCostWork(t *testing.T) {
	executed := &schema.Usage{InputTokens: 100, OutputTokens: 20, Known: true}

	// A nil segment is not missing provider telemetry. It is the framework's
	// compact representation of a process invocation that only replayed durable
	// steps and therefore performed zero new billable model work. Both orders
	// must preserve the executed segment's known cost accounting.
	for name, got := range map[string]*schema.Usage{
		"replay-after-execution":  combineUsage(executed, nil),
		"replay-before-execution": combineUsage(nil, executed),
	} {
		t.Run(name, func(t *testing.T) {
			if got == nil || !got.Known || got.InputTokens != 100 || got.OutputTokens != 20 {
				t.Fatalf("usage %+v, want the executed segment preserved as known", got)
			}
		})
	}

	// Providers that genuinely omit usage still poison the total. That case is
	// represented by a non-nil Usage with Known=false and must not be hidden by
	// the replay-only nil handling above.
	unreported := &schema.Usage{InputTokens: 7, OutputTokens: 3, Known: false}
	got := combineUsage(executed, unreported)
	if got == nil || got.Known || got.InputTokens != 107 || got.OutputTokens != 23 {
		t.Fatalf("usage %+v, want summed tokens with unknown provider coverage", got)
	}
}

func TestContinueThroughTurnLimitsHonorsCaseCap(t *testing.T) {
	s := &turnLimitSession{}
	paused := t3.Result{Status: t3.Blocked, Reason: "turn_limit", TurnLimitKey: "agent/turn-limit/0/50", MaxTurns: 50}
	result, continuations, err := continueThroughTurnLimits(t.Context(), s, "thread", paused, maxTurnLimitContinuations, nil, func(t3.Event) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != t3.Blocked || continuations != maxTurnLimitContinuations || s.resumes != 0 {
		t.Fatalf("result %+v continuations=%d resumes=%d, want cap preserved without another resume", result, continuations, s.resumes)
	}
}

type fakeSessionFactory struct {
	mu   sync.Mutex
	runs map[string]int
	// continueStatus and continueInputReady let focused tests emulate the two
	// durable boundaries a real reopened agent can reach. The zero values keep
	// the original happy-path fixture: a completed turn at an input boundary.
	continueStatus       t3.Status
	continueInputReady   bool
	continueReason       string
	continueTurnLimitKey string
	resumes              int
}

type fakeSession struct {
	factory *fakeSessionFactory
	cfg     t3.Config
}

func (f *fakeSessionFactory) open(cfg t3.Config) (t3.Session, error) {
	return &fakeSession{factory: f, cfg: cfg}, nil
}

func (s *fakeSession) Run(ctx context.Context, thread, prompt string, emit func(t3.Event) error) (t3.Result, error) {
	s.factory.mu.Lock()
	s.factory.runs[thread]++
	run := s.factory.runs[thread]
	s.factory.mu.Unlock()
	writeCall := t3.ToolCall{ID: "write-1", Name: "write_file", Input: json.RawMessage(`{"path":"pkg/fix.py"}`)}
	if run == 1 {
		if err := os.WriteFile(filepath.Join(s.cfg.Workdir, "pkg", "fix.py"), []byte("fixed\n"), 0o644); err != nil {
			return t3.Result{}, err
		}
		if err := os.WriteFile(filepath.Join(s.cfg.Workdir, "notes.txt"), []byte("noise\n"), 0o644); err != nil {
			return t3.Result{}, err
		}
		if err := emit(t3.Event{Type: "tool.call", ToolCallID: "write-1", ToolName: "write_file"}); err != nil {
			return t3.Result{}, err
		}
		isError := false
		if err := emit(t3.Event{Type: "tool.result", ToolCallID: "write-1", IsError: &isError}); err != nil {
			return t3.Result{}, err
		}
		if ctx.Err() != nil {
			return t3.Result{Usage: &schema.Usage{InputTokens: 1000, OutputTokens: 500, Known: true}, ToolCalls: []t3.ToolCall{writeCall}}, ctx.Err()
		}
	}
	bashCall := t3.ToolCall{ID: "test-1", Name: "bash", Input: json.RawMessage(`{"command":"pytest tests/test_fix.py"}`), OutputText: "1 passed\n[exit code: 0]"}
	result := t3.Result{
		Status:    t3.Completed,
		Text:      "Implemented the fix. Tests passed.",
		Usage:     &schema.Usage{InputTokens: 1000, OutputTokens: 500, Known: true},
		ToolCalls: []t3.ToolCall{writeCall, bashCall},
	}
	return result, nil
}

func (s *fakeSession) Continue(context.Context, string, func(t3.Event) error) (t3.Result, error) {
	// The reopened durable session completes the original issue turn. Returning
	// the same final evidence as a real continuation keeps the offline test from
	// passing merely because the recovery result accidentally erased final text,
	// usage, or test evidence during aggregation.
	writeCall := t3.ToolCall{ID: "write-1", Name: "write_file", Input: json.RawMessage(`{"path":"pkg/fix.py"}`)}
	bashCall := t3.ToolCall{ID: "test-1", Name: "bash", Input: json.RawMessage(`{"command":"pytest tests/test_fix.py"}`), OutputText: "1 passed\n[exit code: 0]"}
	status := s.factory.continueStatus
	if status == "" {
		status = t3.Completed
	}
	return t3.Result{
		Status:       status,
		Reason:       s.factory.continueReason,
		TurnLimitKey: s.factory.continueTurnLimitKey,
		MaxTurns:     50,
		Text:         "Implemented the fix. Tests passed.",
		Usage:        &schema.Usage{InputTokens: 800, OutputTokens: 400, Known: true},
		ToolCalls:    []t3.ToolCall{writeCall, bashCall},
	}, nil
}

func (s *fakeSession) InputReady(context.Context, string) (bool, error) {
	if s.factory.continueStatus == "" {
		return true, nil
	}
	return s.factory.continueInputReady, nil
}

func (s *fakeSession) Resume(_ context.Context, _ string, raw string, _ func(t3.Event) error) (t3.Result, error) {
	if s.factory.continueTurnLimitKey == "" {
		return t3.Result{}, errors.New("resume is outside this fake")
	}
	var answers map[string]bool
	if err := json.Unmarshal([]byte(raw), &answers); err != nil {
		return t3.Result{}, err
	}
	if !answers[s.factory.continueTurnLimitKey] {
		return t3.Result{}, errors.New("turn checkpoint was not affirmatively continued")
	}
	s.factory.mu.Lock()
	s.factory.resumes++
	s.factory.mu.Unlock()
	writeCall := t3.ToolCall{ID: "write-1", Name: "write_file", Input: json.RawMessage(`{"path":"pkg/fix.py"}`)}
	bashCall := t3.ToolCall{ID: "test-1", Name: "bash", Input: json.RawMessage(`{"command":"pytest tests/test_fix.py"}`), OutputText: "1 passed\n[exit code: 0]"}
	return t3.Result{
		Status:    t3.Completed,
		Text:      "Implemented the fix. Tests passed.",
		Usage:     &schema.Usage{InputTokens: 100, OutputTokens: 50, Known: true},
		ToolCalls: []t3.ToolCall{writeCall, bashCall},
	}, nil
}

func (s *fakeSession) Interactive(context.Context, string) error {
	return errors.New("interactive mode is outside this fake")
}

func (s *fakeSession) Close() error { return nil }

func createSourceRepo(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	runGitTest(t, dir, "init", "-q")
	if err := os.MkdirAll(filepath.Join(dir, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pkg", "fix.py"), []byte("broken\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, dir, "add", ".")
	runGitTest(t, dir, "-c", "user.name=coder-test", "-c", "user.email=coder-test@example.invalid", "commit", "-qm", "initial")
	base := strings.TrimSpace(runGitTest(t, dir, "rev-parse", "HEAD"))
	return dir, base
}

func runGitTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

func TestRunCaseDoesNotDeletePreexistingRetainedWorkspace(t *testing.T) {
	out := t.TempDir()
	instance := "example__project-1"
	workspace := filepath.Join(out, "cases", instance, "workspace")
	if err := os.MkdirAll(workspace, 0o755); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(workspace, "operator-edit.txt")
	if err := os.WriteFile(sentinel, []byte("keep me\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c := Case{InstanceID: instance, Repo: "example/project", BaseCommit: "base", ProblemStatement: "x", Patch: "diff --git a/x b/x\n"}
	report := runCase(context.Background(), c, 0, Options{
		OutDir: out,
		PrepareCheckout: func(context.Context, Case, string, string) error {
			return errors.New("destination already exists")
		},
	})
	if report.Error == "" {
		t.Fatalf("expected checkout preparation error: %+v", report)
	}
	if _, err := os.Stat(sentinel); err != nil {
		t.Fatalf("preexisting retained workspace was deleted: %v", err)
	}
}

func TestPrepareGitCheckoutRejectsUnsafeRepoName(t *testing.T) {
	c := Case{InstanceID: "unsafe", Repo: "../project", BaseCommit: "x", ProblemStatement: "x", Patch: "diff --git a/x b/x\n"}
	err := prepareGitCheckout(t.Context(), c, filepath.Join(t.TempDir(), "checkout"), filepath.Join(t.TempDir(), "cache"))
	if err == nil || !strings.Contains(err.Error(), "safe owner/name") {
		t.Fatalf("unsafe repo error %v", err)
	}
}

func TestRunUsesDurableSessionRecoveryWithRealAdapter(t *testing.T) {
	source, base := createSourceRepo(t)
	var requests atomic.Int32
	var requestsMu sync.Mutex
	var requestBodies [][]byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.Error(w, "unexpected path", http.StatusNotFound)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "unreadable request", http.StatusBadRequest)
			return
		}
		requestsMu.Lock()
		requestBodies = append(requestBodies, append([]byte(nil), body...))
		requestsMu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		if requests.Add(1) == 1 {
			evalSSETool(w, "write-real", "write_file", `{"path":"pkg/fix.py","content":"fixed\\n"}`)
			return
		}
		evalSSEReply(w, map[string]any{"content": "Implemented the fix. Tests were not run in this fixture."}, "stop")
	}))
	t.Cleanup(server.Close)
	t.Setenv("OPENAI_BASE_URL", server.URL+"/v1")
	t.Setenv("OPENAI_API_KEY", "fixture")

	c := Case{InstanceID: "example__project-1", Repo: "example/project", BaseCommit: base, ProblemStatement: "fix the bug", Patch: "diff --git a/pkg/fix.py b/pkg/fix.py\n", CloneURL: source}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	summary, err := Run(ctx, []Case{c}, Options{
		RunID: "real-recovery", OutDir: filepath.Join(t.TempDir(), "out"), RepoCacheDir: filepath.Join(t.TempDir(), "cache"),
		Model: "openai:fixture", ApprovalMode: "auto", RecoveryEvery: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	report := summary.CaseReports[0]
	if report.Recovery == nil || !report.Recovery.Attempted || !report.Recovery.Success {
		t.Fatalf("real recovery %+v report %+v", report.Recovery, report)
	}
	if report.Status != t3.Completed {
		t.Fatalf("status %q error %q final %q", report.Status, report.Error, report.FinalText)
	}
	if len(report.ModelFiles) != 1 || report.ModelFiles[0] != "pkg/fix.py" {
		t.Fatalf("model files after durable recovery %+v", report.ModelFiles)
	}
	requestsMu.Lock()
	bodies := append([][]byte(nil), requestBodies...)
	requestsMu.Unlock()
	// Cancellation lands asynchronously after the write result event. It may
	// interrupt the second model call before its response commits; durable
	// recovery then legitimately re-executes that not-yet-memoized provider call,
	// producing a third byte-identical request. What the test must rule out is a
	// replacement prompt or any other reconstructed conversation state.
	if len(bodies) != 2 && len(bodies) != 3 {
		t.Fatalf("recovery should use at most one retried in-flight model call: requests=%d", len(bodies))
	}
	if len(bodies) == 3 && string(bodies[2]) != string(bodies[1]) {
		t.Fatalf("retried recovery request differs from the interrupted model request\ninterrupted: %s\nretry: %s", bodies[1], bodies[2])
	}
}

func evalSSEChunk(w http.ResponseWriter, delta map[string]any, finish any) {
	data, _ := json.Marshal(map[string]any{"id": "fixture", "choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}})
	fmt.Fprintf(w, "data: %s\n\n", data)
}

func evalSSEReply(w http.ResponseWriter, delta map[string]any, finish string) {
	delta["role"] = "assistant"
	evalSSEChunk(w, delta, nil)
	evalSSEChunk(w, map[string]any{}, finish)
	fmt.Fprint(w, "data: [DONE]\n\n")
}

func evalSSETool(w http.ResponseWriter, id, name, args string) {
	evalSSEReply(w, map[string]any{"tool_calls": []any{map[string]any{
		"index": 0, "id": id, "type": "function", "function": map[string]string{"name": name, "arguments": args},
	}}}, "tool_calls")
}

func TestEvalConfigDirScopesDurableStateByRun(t *testing.T) {
	caseDir := t.TempDir()
	first := evalConfigDir(caseDir, "run/one/../../outside")
	if got := evalConfigDir(caseDir, "run/one/../../outside"); got != first {
		t.Fatalf("same run id produced different config dirs: %q vs %q", first, got)
	}
	second := evalConfigDir(caseDir, "run/two")
	if second == first {
		t.Fatalf("different run ids share config dir %q", first)
	}
	for _, dir := range []string{first, second} {
		if !strings.HasPrefix(dir, filepath.Join(caseDir, "threads3")+string(os.PathSeparator)) {
			t.Fatalf("config dir %q escapes case threads3 root", dir)
		}
		if strings.Contains(filepath.Base(dir), "/") || strings.Contains(filepath.Base(dir), "\\") {
			t.Fatalf("config dir %q contains path separators in its final segment", dir)
		}
	}
}

func TestPrepareBaselineWorktreeIsIndependentAndNondestructive(t *testing.T) {
	source, base := createSourceRepo(t)
	workspace := filepath.Join(t.TempDir(), "workspace")
	c := Case{InstanceID: "example__project-1", Repo: "example/project", BaseCommit: base, CloneURL: source, ProblemStatement: "x"}
	if err := prepareGitCheckout(t.Context(), c, workspace, filepath.Join(t.TempDir(), "cache")); err != nil {
		t.Fatal(err)
	}
	baseline := filepath.Join(t.TempDir(), "baseline")
	if err := prepareBaselineWorktree(t.Context(), workspace, base, baseline); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(runGitTest(t, baseline, "rev-parse", "HEAD")); got != base {
		t.Fatalf("baseline HEAD %q, want %q", got, base)
	}
	if err := os.WriteFile(filepath.Join(baseline, "baseline-only.txt"), []byte("artifact\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(workspace, "baseline-only.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("baseline write leaked into patch workspace: %v", err)
	}

	retained := filepath.Join(t.TempDir(), "retained")
	if err := os.MkdirAll(retained, 0o755); err != nil {
		t.Fatal(err)
	}
	sentinel := filepath.Join(retained, "operator-edit.txt")
	if err := os.WriteFile(sentinel, []byte("keep me\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := prepareBaselineWorktree(t.Context(), workspace, base, retained); err == nil {
		t.Fatal("preexisting baseline path was overwritten")
	}
	if b, err := os.ReadFile(sentinel); err != nil || string(b) != "keep me\n" {
		t.Fatalf("preexisting baseline content changed: %q, %v", b, err)
	}
}
