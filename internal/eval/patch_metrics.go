package eval

import (
	"regexp"
	"sort"
	"strings"
)

var diffGitHeader = regexp.MustCompile(`^diff --git a/(.*?) b/(.*?)$`)

// PatchFiles extracts the destination path of each file touched by a unified
// git patch. It is intentionally a heuristic rather than a complete git path
// decoder: SWE-bench Python repositories overwhelmingly use plain ASCII paths,
// and v0 uses this list only for the advisory unrelated-modification metric.
func PatchFiles(patch string) []string {
	seen := map[string]bool{}
	for line := range strings.Lines(patch) {
		match := diffGitHeader.FindStringSubmatch(strings.TrimSuffix(line, "\n"))
		if len(match) == 3 {
			seen[match[2]] = true
		}
	}
	out := make([]string, 0, len(seen))
	for file := range seen {
		out = append(out, file)
	}
	sort.Strings(out)
	return out
}

// UnrelatedFiles returns the deterministic set difference model - gold. Test
// files in the gold implementation patch remain gold files; they are not
// automatically unrelated merely because tests usually should not be edited.
// The metric is deliberately transparent and easy to audit.
func UnrelatedFiles(modelFiles, goldFiles []string) []string {
	gold := map[string]bool{}
	for _, file := range goldFiles {
		gold[file] = true
	}
	var out []string
	for _, file := range modelFiles {
		if !gold[file] {
			out = append(out, file)
		}
	}
	sort.Strings(out)
	return out
}
