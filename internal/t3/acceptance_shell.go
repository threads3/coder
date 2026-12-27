package t3

import (
	"encoding/json"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// A successful exit confirms only the last command by default. Accept simple
// verification commands, && chains and fail-fast scripts. A heredoc that
// writes a test script is setup, not evidence that its tests ran. This
// filter cannot establish the adequacy of a model-written test suite.
var (
	testFailure      = regexp.MustCompile(`(?im)^(?:FAIL(?:\s|$)|FAILED(?:\s|$)|Traceback \(most recent call last\)|AssertionError\b|[1-9]\d* (?:tests? )?failed\b|not ok \d+\b)`)
	emptyTests       = regexp.MustCompile(`(?im)^(?:Ran 0 tests?\b|no tests? (?:ran|found|collected)|.*\[no (?:tests to run|test files)\]\s*$|# tests 0$)`)
	testOutput       = regexp.MustCompile(`(?im)^(?:Ran [1-9]\d* tests?\b|ok\s+\S+\s+(?:[0-9.]+s|\(cached\))|[= ]*[1-9]\d* passed\b|# pass [1-9]\d*\b|test result: ok\. [1-9])`)
	inlineAssertion  = regexp.MustCompile(`(?m)(?:^|[;\n])[ \t]*(?:assert\b|if\s+.*\b(?:raise|throw)\b|raise\s+|throw\s+|(?:[a-zA-Z_$][\w$]*\.)?assert\w*\s*\(|(?:sys|process)\.exit\()`)
	trivialAssertion = regexp.MustCompile(`(?im)(?:^|[;\n])[ \t]*(?:assert\s*\(?\s*(?:true|1(?:\s*==\s*1)?)\s*\)?|(?:sys|process)\.exit\(\s*0?\s*\))\s*(?:;|$)`)
	absenceAssertion = regexp.MustCompile(`(?m)(?:^|[;\n])[ \t]*assert\s+not\s+[^\n;]*(?:exists|is_dir|is_file)\(`)
	inlineWrite      = regexp.MustCompile(`\.write(?:_text|_bytes|File|FileSync)?\(|\bopen\([^)\n]*['"](?:w|a|x)`)
	pythonVersion    = regexp.MustCompile(`^python3\.\d+$`)
	validatorScript  = regexp.MustCompile(`(?i)(?:^|[._-])(?:tests?|verify|checks?|validate|validation|specs?)(?:[._-]|$)`)
	exitLine         = regexp.MustCompile(`^\[exit code: -?[0-9]+\]$`)
)

// Inspect the executed command once. A shell exit marker alone is only
// process evidence, and only the last line is supplied by the host.
type shellResult struct {
	text, problem, exit                        string
	checked, tested, removed, wrote, attempted bool
	commit, push, suite                        bool
	runners                                    []string
}

func inspectShell(input json.RawMessage, output string) shellResult {
	var in struct {
		Command    string `json:"command"`
		Background bool   `json:"run_in_background"`
	}
	i := strings.LastIndexByte(output, '\n')
	last := output[i+1:]
	if json.Unmarshal(input, &in) != nil || in.Background || !exitLine.MatchString(last) {
		return shellResult{problem: "unknown"}
	}
	text := ""
	if i >= 0 {
		text = output[:i]
	}
	run := inspectCommand(in.Command, text)
	if last != "[exit code: 0]" {
		run.problem = "exit"
		run.exit = strings.TrimSuffix(strings.TrimPrefix(last, "[exit code: "), "]")
	} else if !run.checked {
		run.problem = "no_test"
	}
	return run
}

func inspectCommand(command, output string) shellResult {
	result := shellResult{text: output}
	file, err := syntax.NewParser().Parse(strings.NewReader(command), "")
	if err != nil || len(file.Stmts) == 0 {
		return result
	}
	stmts := checkedCommands(file.Stmts, command)
	var run shellChecks
	for i, stmt := range stmts {
		if !run.accept(stmt, i == len(stmts)-1, command) {
			return result
		}
	}
	result.attempted = run.tested
	result.wrote = run.wrote
	result.commit, result.push = run.commit, run.push
	result.runners = run.runners
	if testFailure.MatchString(output) || emptyTests.MatchString(output) && !testOutput.MatchString(output) {
		return result
	}
	result.checked = run.checked
	result.tested = run.checked && run.tested
	result.suite = result.tested && run.suite
	result.removed = run.removed
	return result
}

// A common test wrapper saves the test status, removes its temporary
// script and exits with exactly that status. Recognize only this narrow
// form. Reassignments, substitutions and intervening commands could mask
// the test failure or change the artifact after the check.
var (
	saveExit    = regexp.MustCompile(`^([a-zA-Z][a-zA-Z0-9_]*)=(?:\$\?|"\$\?")$`)
	cleanScript = regexp.MustCompile(`^rm[ \t]+-f[ \t]+(?:--[ \t]+)?"?(?:/tmp|\$TMPDIR|\$\{TMPDIR(?::-/tmp)?\})/[a-zA-Z0-9_-][a-zA-Z0-9_.-]*"?$`)
)

func checkedCommands(stmts []*syntax.Stmt, command string) []*syntax.Stmt {
	n := len(stmts)
	if n < 3 {
		return stmts
	}
	simple := func(stmt *syntax.Stmt) string {
		cmd, ok := stmt.Cmd.(*syntax.CallExpr)
		if !ok || stmt.Background || stmt.Negated || stmt.Coprocess || stmt.Disown || len(stmt.Redirs) > 0 {
			return ""
		}
		return command[cmd.Pos().Offset():cmd.End().Offset()]
	}
	i := n - 2
	if i >= 2 && cleanScript.MatchString(simple(stmts[i])) {
		i--
	}
	m := saveExit.FindStringSubmatch(simple(stmts[i]))
	if m == nil {
		return stmts
	}
	last := simple(stmts[n-1])
	for _, variable := range []string{"$" + m[1], "${" + m[1] + "}"} {
		if last == "exit "+variable || last == "exit \""+variable+"\"" {
			return stmts[:i]
		}
	}
	return stmts
}

type shellChecks struct {
	checked, failFast      bool
	tested, removed, wrote bool
	commit, push, suite    bool
	runners                []string
}

func (s *shellChecks) accept(stmt *syntax.Stmt, final bool, input string) bool {
	if stmt.Background || stmt.Negated || stmt.Coprocess || stmt.Disown {
		return false
	}
	switch cmd := stmt.Cmd.(type) {
	case *syntax.BinaryCmd:
		// In a non-final AND list, errexit need not propagate failure.
		return final && cmd.Op == syntax.AndStmt && s.accept(cmd.X, true, input) && s.accept(cmd.Y, true, input)
	case *syntax.CallExpr:
		if len(cmd.Args) == 0 {
			return len(cmd.Assigns) > 0 && !final
		}
		name := filepath.Base(cmd.Args[0].Lit())
		var args []string
		for _, w := range cmd.Args[1:] {
			args = append(args, strings.Trim(input[w.Pos().Offset():w.End().Offset()], "'\""))
		}
		if pythonVersion.MatchString(name) {
			name = "python3"
		}
		var body string
		for _, r := range stmt.Redirs {
			if r.Hdoc != nil {
				body = r.Hdoc.Lit()
			}
			if (r.Op == syntax.RdrOut || r.Op == syntax.AppOut) && r.Word != nil && r.Word.Lit() != "/dev/null" {
				if s.checked {
					return false
				}
				s.wrote = true
			}
		}
		switch name {
		case "set":
			for _, flag := range args {
				if strings.HasPrefix(flag, "+") {
					return false
				}
				if strings.HasPrefix(flag, "-") && strings.Contains(flag, "e") {
					s.failFast = true
				}
			}
			return true
		case "cat":
			return body != "" || final || s.failFast
		case "echo", "printf", "true", "head", "tail", "ls", "pwd", "cd", "export", ":", "date", "uname", "which", "wc", "sleep":
			return true
		case "env":
			// env can run any command, including a mutating one.
			return len(args) == 0
		case "touch", "mkdir", "mv", "cp", "tee", "rm", "rmdir", "install", "patch":
			// A later mutation in this command retires even a real
			// successful test. The combined output cannot be attributed
			// to just the updated files.
			if s.checked {
				return false
			}
			s.wrote = true
			return final || s.failFast
		case "false", "exit", ".":
			return false
		case "git":
			if len(args) > 0 && (args[0] == "commit" || args[0] == "push") {
				if !final && !s.failFast || slices.Contains(args, "--dry-run") || slices.Contains(args, "-n") || slices.Contains(args, "--help") {
					return false
				}
				s.commit = s.commit || args[0] == "commit"
				s.push = s.push || args[0] == "push"
				return true
			}
			if len(args) < 2 || args[0] != "diff" || !slices.Contains(args, "--exit-code") {
				// Do not carry test evidence across a possible checkout,
				// restore or any other change to the tree.
				return !s.checked || len(args) > 0 && (args[0] == "diff" || args[0] == "status" || args[0] == "log")
			}
		case "test", "[":
			if len(args) < 2 {
				return false
			}
			s.removed = s.removed || len(args) >= 3 && args[0] == "!" && args[1] == "-e"
		case "sh", "bash", "zsh", "python", "python3", "node":
			if len(args) == 0 && body == "" {
				return false
			}
			for i, a := range args {
				if (a == "-c" || a == "-e" || a == "--eval") && i+1 < len(args) {
					body = args[i+1]
					break
				}
			}
			if body != "" {
				if name == "python" || name == "python3" {
					// Optimized Python can skip every assert in the script.
					for _, assign := range cmd.Assigns {
						if assign.Name != nil && assign.Name.Value == "PYTHONOPTIMIZE" {
							return false
						}
					}
					for _, arg := range args {
						if arg == "-c" || arg == "-" || !strings.HasPrefix(arg, "-") {
							break
						}
						if strings.Contains(arg, "O") {
							return false
						}
					}
				}
				if inlineWrite.MatchString(body) {
					if s.checked {
						return false
					}
					s.wrote = true
				}
				if !inlineAssertion.MatchString(trivialAssertion.ReplaceAllString(body, "\n")) {
					return false
				}
				s.tested = true
				s.removed = s.removed || absenceAssertion.MatchString(body)
			} else {
				if skipsExecution(args) {
					return false
				}
				// Inspect the interpreter entry point, not a test-looking
				// argument to a compiler, generator or unrelated script.
				for i, a := range args {
					if a == "-m" && (name == "python" || name == "python3") {
						if i+1 < len(args) && (args[i+1] == "pytest" || args[i+1] == "unittest") {
							s.runners = append(s.runners, args[i+1])
							s.tested = true
						}
						break
					}
					if name == "node" && (a == "--check" || a == "--test") {
						s.tested = s.tested || a == "--test"
						break
					}
					if strings.HasPrefix(a, "-") {
						continue
					}
					s.tested = s.tested || validatorScript.MatchString(filepath.Base(a))
					break
				}
			}
		case "go", "cargo", "dotnet", "npm", "bun", "pnpm", "yarn", "make", "mvn", "gradle", "uv":
			if !testInvocation(name, args) {
				return false
			}
			if name == "go" {
				s.runners = append(s.runners, "go")
			}
			if name == "uv" && slices.Contains(args, "pytest") {
				s.runners = append(s.runners, "pytest")
			}
			s.tested = true
		case "pytest", "py.test", "jest", "vitest", "rspec":
			if skipsExecution(args) {
				return false
			}
			if name == "pytest" || name == "py.test" {
				s.runners = append(s.runners, "pytest")
			}
			s.tested = true
		default:
			// Custom project commands can be compared against a planned
			// observation. Require a recognizable validator for an unsolicited
			// claim about tests.
			s.tested = s.tested || validatorScript.MatchString(name)
		}
		s.checked = true
		s.suite = s.suite || s.tested && suiteInvocation(name, args)
		return final || s.failFast
	}
	return false
}

// A targeted run can verify a criterion without covering the project.
// Look for a conventional suite entry point with no explicit selector.
// This cannot prove what an underlying project script actually covers.
func suiteInvocation(name string, args []string) bool {
	switch name {
	case "python", "python3":
		i := slices.Index(args, "-m")
		if i < 0 || i+1 >= len(args) || args[i+1] != "unittest" && args[i+1] != "pytest" {
			return false
		}
		name, args = args[i+1], args[i+2:]
		if name == "unittest" && len(args) > 0 && args[0] == "discover" {
			args = args[1:]
		}
	case "go":
		if !slices.Contains(args, "./...") {
			return false
		}
		args = args[1:]
	case "npm", "pnpm", "bun", "yarn", "cargo", "dotnet", "make", "gradle", "mvn":
		i := slices.Index(args, "test")
		if i < 0 || i > 0 && args[0] != "run" && args[0] != "run-script" {
			return false
		}
		args = args[i+1:]
	case "uv":
		return len(args) > 1 && args[1] == "pytest" && suiteInvocation("pytest", args[2:])
	case "node":
		if !slices.Contains(args, "--test") {
			return false
		}
	case "pytest", "py.test", "jest", "vitest", "rspec":
	default:
		return false
	}
	for _, arg := range args {
		if arg == "." || arg == "./" || name == "go" && arg == "./..." {
			continue
		}
		flag, _, _ := strings.Cut(arg, "=")
		switch flag {
		case "-k", "-m", "-run", "-skip", "-short", "-p", "--ignore", "--deselect",
			"--filter", "--test", "--test-name-pattern", "--testPathPattern", "--onlyChanged":
			if !(name == "node" && flag == "--test") {
				return false
			}
		}
		if !strings.HasPrefix(arg, "-") || strings.HasPrefix(arg, "-k") {
			return false
		}
	}
	return true
}

// Match the action, not an arbitrary dependency or filename named test.
func testInvocation(name string, args []string) bool {
	if len(args) == 0 || skipsExecution(args) {
		return false
	}
	switch name {
	case "go":
		return args[0] == "test" && !slices.Contains(args, "-c") && !slices.Contains(args, "-n")
	case "cargo", "dotnet":
		return args[0] == "test"
	case "npm", "pnpm", "yarn", "bun":
		if args[0] == "run" || args[0] == "run-script" {
			args = args[1:]
		}
		return len(args) > 0 && (args[0] == "test" || args[0] == "check")
	case "uv":
		return len(args) > 1 && args[0] == "run" && (args[1] == "pytest" || args[1] == "test")
	case "make", "mvn", "gradle":
		return !slices.Contains(args, "-n") && (slices.Contains(args, "test") || slices.Contains(args, "check"))
	}
	return false
}

func skipsExecution(args []string) bool {
	for _, a := range args {
		flag, value, _ := strings.Cut(a, "=")
		switch flag {
		case "-DskipTests", "-Dmaven.test.skip":
			if value != "false" {
				return true
			}
		case "--version", "--help", "-h", "--co", "--collect-only", "--collectonly", "--dry-run", "--no-run", "--list", "--listTests", "--showConfig", "-list":
			return true
		}
	}
	return false
}
