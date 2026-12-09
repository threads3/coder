package eval

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// ExtractPatch converts the final checkout state into the patch format expected
// by SWE-bench predictions. The HEAD guard is part of the correctness contract:
// a model-created commit must never collapse the diff to empty and be mistaken
// for "no patch". `git add -N` is deliberate: it registers untracked files in
// the index without staging their bytes, allowing plain `git diff` to represent
// new files while still comparing everything against the checkout's detached
// base commit.
func ExtractPatch(ctx context.Context, dir, base string) (string, []string, error) {
	rawHead, err := gitOutput(ctx, dir, "rev-parse", "HEAD")
	if err != nil {
		return "", nil, fmt.Errorf("resolve final HEAD: %w", err)
	}
	head := strings.TrimSpace(rawHead)
	if head != base {
		return "", nil, fmt.Errorf("final HEAD %s does not match base commit %s; evaluation patches must remain uncommitted in the worktree", head, base)
	}
	if _, err := gitOutput(ctx, dir, "add", "-N", "."); err != nil {
		return "", nil, fmt.Errorf("register untracked files: %w", err)
	}
	patch, err := gitOutput(ctx, dir, "-c", "core.fileMode=false", "diff", "--binary", "--full-index", "--no-ext-diff", "HEAD", "--")
	if err != nil {
		return "", nil, fmt.Errorf("extract final diff: %w", err)
	}
	files, err := gitOutput(ctx, dir, "diff", "--name-only", "-z", "HEAD", "--")
	if err != nil {
		return "", nil, fmt.Errorf("list final diff files: %w", err)
	}
	return patch, splitNUL(files), nil
}

func splitNUL(s string) []string {
	if s == "" {
		return nil
	}
	parts := strings.Split(strings.TrimSuffix(s, "\x00"), "\x00")
	out := parts[:0]
	for _, part := range parts {
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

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
