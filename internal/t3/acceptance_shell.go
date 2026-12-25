package t3

import (
	"path/filepath"
	"regexp"
	"strings"

	"mvdan.cc/sh/v3/syntax"
)

// A successful exit confirms only the last command by default. Accept simple
// verification commands, && chains and fail-fast scripts. A heredoc that
// writes a test script is setup, not evidence that its tests ran. This
// filter cannot establish the adequacy of a model-written test suite.
var (
	testFailure = regexp.MustCompile(`(?im)^(?:FAIL(?:\s|$)|FAILED(?:\s|$)|Traceback \(most recent call last\)|AssertionError\b|[1-9]\d* (?:tests? )?failed\b|not ok \d+\b)`)
	inlinePrint = regexp.MustCompile(`(?m)^(?:\s*print\s*\(|\s*console\.log\s*\()`)
)

func testCommand(command, output string) bool {
	if testFailure.MatchString(output) {
		return false
	}
	file, err := syntax.NewParser().Parse(strings.NewReader(command), "")
	if err != nil || len(file.Stmts) == 0 {
		return false
	}
	stmts := checkedCommands(file.Stmts, command)
	var run shellChecks
	for i, stmt := range stmts {
		if !run.accept(stmt, i == len(stmts)-1, command) {
			return false
		}
	}
	return run.checked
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
	checked, failFast bool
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
		switch name {
		case "set":
			for _, arg := range cmd.Args[1:] {
				flag := arg.Lit()
				if strings.HasPrefix(flag, "+") {
					return false
				}
				if strings.HasPrefix(flag, "-") && strings.Contains(flag, "e") {
					s.failFast = true
				}
			}
			return true
		case "cat":
			for _, r := range stmt.Redirs {
				if r.Op == syntax.RdrOut && !final {
					return true
				}
			}
			return final || s.failFast
		case "echo", "printf", "true", "head", "tail", "ls", "pwd", "cd", "mkdir", "export", ":":
			return true
		case "false", "exit", ".":
			return false
		case "git":
			if len(cmd.Args) < 2 || cmd.Args[1].Lit() != "diff" || !strings.Contains(input, "--exit-code") {
				return true
			}
		case "node", "python", "python3":
			// Don't let a literal success message stand in for assertions.
			var body string
			for _, r := range stmt.Redirs {
				if r.Hdoc != nil {
					body = r.Hdoc.Lit()
				}
			}
			if len(cmd.Args) >= 3 && (cmd.Args[1].Lit() == "-c" || cmd.Args[1].Lit() == "-e") {
				w := cmd.Args[2]
				body = strings.Trim(input[w.Pos().Offset():w.End().Offset()], "'\"")
			}
			if inlinePrint.MatchString(body) && !strings.Contains(strings.TrimSpace(body), "\n") && !strings.Contains(body, ";") {
				return false
			}
		}
		s.checked = true
		return final || s.failFast
	}
	return false
}
