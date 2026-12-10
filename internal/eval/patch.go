package eval

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
// base commit. The third return value is the audit list of generated artifact
// files intentionally omitted from the prediction patch; those files remain in
// the worktree but must not be graded as part of the source fix.
func ExtractPatch(ctx context.Context, dir, base string) (string, []string, []string, error) {
	rawHead, err := gitOutput(ctx, dir, "rev-parse", "HEAD")
	if err != nil {
		return "", nil, nil, fmt.Errorf("resolve final HEAD: %w", err)
	}
	head := strings.TrimSpace(rawHead)
	if head != base {
		return "", nil, nil, fmt.Errorf("final HEAD %s does not match base commit %s; evaluation patches must remain uncommitted in the worktree", head, base)
	}
	artifactRoots, err := virtualenvArtifactRoots(dir)
	if err != nil {
		return "", nil, nil, err
	}
	artifactPathspecs, artifactRootsToExclude, err := virtualenvArtifactExclusions(ctx, dir, artifactRoots)
	if err != nil {
		return "", nil, nil, err
	}
	if _, err := gitOutput(ctx, dir, "add", "-N", "."); err != nil {
		return "", nil, nil, fmt.Errorf("register untracked files: %w", err)
	}
	excluded, err := virtualenvExcludedFiles(ctx, dir, artifactRootsToExclude)
	if err != nil {
		return "", nil, nil, err
	}

	// Git pathspec exclusions are used instead of deleting the generated
	// environment. The workspace remains inspectable when --keep-workspaces is
	// selected, while the prediction patch stays applicable in the clean grading
	// container. literal pathspec magic is important because directory names are
	// model-controlled and may contain fnmatch metacharacters.
	pathspecs := []string{"."}
	pathspecs = append(pathspecs, artifactPathspecs...)
	diffArgs := []string{"-c", "core.fileMode=false", "diff", "--binary", "--full-index", "--no-ext-diff", "HEAD", "--"}
	diffArgs = append(diffArgs, pathspecs...)
	patch, err := gitOutput(ctx, dir, diffArgs...)
	if err != nil {
		return "", nil, nil, fmt.Errorf("extract final diff: %w", err)
	}
	filesArgs := []string{"diff", "--name-only", "-z", "HEAD", "--"}
	filesArgs = append(filesArgs, pathspecs...)
	filesOutput, err := gitOutput(ctx, dir, filesArgs...)
	if err != nil {
		return "", nil, nil, fmt.Errorf("list final diff files: %w", err)
	}
	files := splitNUL(filesOutput)
	return patch, files, excluded, nil
}

// virtualenvArtifactRoots recognizes disposable Python environments created at
// the root of the evaluation checkout. pyvenv.cfg is the defining marker of a
// virtualenv; matching on names such as "venv" alone would incorrectly erase a
// legitimate source directory in repositories that themselves ship a venv
// package. The scan is intentionally limited to the root because that is where
// agents create ad-hoc environments, and because a recursive scan of a large
// dependency tree would make patch extraction depend on the size of the very
// artifact it is trying to exclude.
func virtualenvArtifactRoots(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("scan workspace artifact roots: %w", err)
	}
	var roots []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		marker := filepath.Join(dir, entry.Name(), "pyvenv.cfg")
		if _, err := os.Lstat(marker); err == nil {
			roots = append(roots, entry.Name())
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("inspect virtualenv marker %s: %w", marker, err)
		}
	}
	sort.Strings(roots)
	return roots, nil
}

// virtualenvArtifactExclusions chooses lossless exclusions for generated
// environments. A `.venv` directory wholly absent from HEAD can be excluded as
// one recursive directory pathspec whether the agent left it untracked or
// staged it without committing; both states are outside the base source tree.
// If the directory already contains tracked source files, virtualenv files and
// legitimate new source files are indistinguishable by path alone. The audit
// therefore leaves that mixed root intact rather than silently dropping part of
// the candidate fix. This ordering is deliberate: patch hygiene is
// best-effort, but losing model-produced source edits would corrupt the
// benchmark result.
func virtualenvArtifactExclusions(ctx context.Context, dir string, roots []string) (pathspecs, rootsToExclude []string, err error) {
	for _, root := range roots {
		literalRoot := ":(literal)" + root
		trackedOutput, err := gitOutput(ctx, dir, "ls-tree", "-r", "--name-only", "-z", "HEAD", "--", literalRoot)
		if err != nil {
			return nil, nil, fmt.Errorf("inspect tracked files under %s: %w", root, err)
		}
		if len(splitNUL(trackedOutput)) != 0 {
			continue
		}
		pathspecs = append(pathspecs, ":(exclude,literal)"+root)
		rootsToExclude = append(rootsToExclude, root)
	}
	return pathspecs, rootsToExclude, nil
}

// virtualenvExcludedFiles records exactly which HEAD-relative diff files were
// omitted. It runs after git add -N so wholly new environments are represented
// the same way whether the agent left them untracked or staged them. Keeping
// this audit list separate from ModelFiles is important: exclusion is a
// harness hygiene decision and must remain visible rather than silent.
func virtualenvExcludedFiles(ctx context.Context, dir string, roots []string) ([]string, error) {
	var excluded []string
	for _, root := range roots {
		output, err := gitOutput(ctx, dir, "diff", "--name-only", "-z", "HEAD", "--", ":(literal)"+root)
		if err != nil {
			return nil, fmt.Errorf("list excluded virtualenv files under %s: %w", root, err)
		}
		excluded = append(excluded, splitNUL(output)...)
	}
	sort.Strings(excluded)
	return excluded, nil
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
