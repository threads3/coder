package workspace

import (
	"context"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// withEphemeralIndex runs the extraction commands against a private copy of
// the repository index. `git add -N` is required to represent untracked files
// in a normal HEAD diff, but writing that intent-to-add state into the real
// index would make patch extraction mutate the checkout it is merely supposed
// to inspect. Copying the index preserves staged state exactly while keeping
// the product artifact command read-only with respect to Git metadata.
func withEphemeralIndex(ctx context.Context, dir string, use func(index string) error) error {
	indexPath, err := git(ctx, dir, "rev-parse", "--path-format=absolute", "--git-path", "index")
	if err != nil {
		return fmt.Errorf("resolve repository index: %w", err)
	}
	tmp, err := os.CreateTemp("", "coder-index-*")
	if err != nil {
		return err
	}
	index := tmp.Name()
	if err := tmp.Close(); err != nil {
		_ = os.Remove(index)
		return err
	}
	defer os.Remove(index)
	if raw, err := os.ReadFile(indexPath); err == nil {
		if err := os.WriteFile(index, raw, 0o600); err != nil {
			return err
		}
	} else if os.IsNotExist(err) {
		// Remove the empty placeholder so git creates a valid index itself.
		if err := os.Remove(index); err != nil {
			return err
		}
		if _, err := gitIndexedRaw(ctx, dir, index, "read-tree", "HEAD"); err != nil {
			return fmt.Errorf("initialize private index: %w", err)
		}
	} else {
		return err
	}
	return use(index)
}

func gitIndexedRaw(ctx context.Context, dir, index string, args ...string) (string, error) {
	return runGitEnv(ctx, dir, false, []string{"GIT_INDEX_FILE=" + index}, args...)
}

type headGitlink struct {
	Path string
	OID  string
}

// unsupportedSubmoduleEdits identifies initialized submodule work that a
// single superproject patch cannot faithfully transport. Git can represent a
// gitlink change, but it cannot embed the submodule commit objects or the
// submodule's uncommitted file diffs in a way that git apply can reproduce in
// every clean checkout. Failing extraction is deliberately safer than emitting
// a plausible-looking patch that silently omits part of the fix.
func unsupportedSubmoduleEdits(ctx context.Context, dir, index string) ([]string, error) {
	unsupported, err := unsupportedSubmoduleEditsIn(ctx, dir, "")
	if err != nil {
		return nil, err
	}
	// A submodule first added after the base commit is absent from the HEAD
	// tree by definition. Even when Git can serialize the new gitlink, the
	// referenced commit object is not part of the patch, so a clean consumer
	// cannot necessarily resolve it. Treat every newly introduced root-level
	// gitlink as unsupported rather than only the ones that happen to look
	// dirty. Nested additions still dirty their containing submodule and are
	// rejected through that parent.
	head := map[string]bool{}
	links, err := headGitlinks(ctx, dir)
	if err != nil {
		return nil, err
	}
	for _, link := range links {
		head[link.Path] = true
	}
	current, err := indexGitlinks(ctx, dir, index)
	if err != nil {
		return nil, err
	}
	for _, link := range current {
		if !head[link.Path] {
			unsupported = append(unsupported, link.Path+" (new submodule gitlink cannot be transported)")
		}
	}
	return unsupported, nil
}

func unsupportedSubmoduleEditsIn(ctx context.Context, dir, prefix string) ([]string, error) {
	links, err := headGitlinks(ctx, dir)
	if err != nil {
		return nil, err
	}
	var unsupported []string
	seen := map[string]bool{}
	add := func(path, reason string) {
		if !seen[path] {
			unsupported = append(unsupported, path+" ("+reason+")")
			seen[path] = true
		}
	}
	for _, link := range links {
		local, err := filepath.Localize(link.Path)
		if err != nil {
			return nil, fmt.Errorf("invalid submodule path %q: %w", link.Path, err)
		}
		fullPath := path.Join(prefix, link.Path)
		subdir := filepath.Join(dir, local)
		info, statErr := os.Lstat(subdir)
		if statErr != nil {
			if os.IsNotExist(statErr) {
				// An uninitialized or intentionally removed submodule does not by
				// itself create unrepresentable file edits.
				continue
			}
			return nil, statErr
		}
		if info.Mode()&os.ModeSymlink != 0 {
			add(fullPath, "submodule path was replaced by a symlink")
			continue
		}
		if _, err := os.Lstat(filepath.Join(subdir, ".git")); err != nil {
			if os.IsNotExist(err) {
				entries, readErr := os.ReadDir(subdir)
				if readErr == nil && len(entries) == 0 {
					continue
				}
				if readErr != nil && !os.IsNotExist(readErr) {
					return nil, readErr
				}
				add(fullPath, "submodule path is occupied but not initialized")
				continue
			}
			return nil, err
		}
		head, err := git(ctx, subdir, "rev-parse", "HEAD")
		if err != nil {
			return nil, fmt.Errorf("resolve submodule %s HEAD: %w", fullPath, err)
		}
		if head != link.OID {
			add(fullPath, "submodule HEAD differs from the recorded gitlink")
		}
		status, err := git(ctx, subdir, "status", "--porcelain=v1", "--untracked-files=all")
		if err != nil {
			return nil, fmt.Errorf("inspect submodule %s: %w", fullPath, err)
		}
		if status != "" {
			add(fullPath, "submodule worktree contains uncommitted edits")
		}
		nested, err := unsupportedSubmoduleEditsIn(ctx, subdir, fullPath)
		if err != nil {
			return nil, err
		}
		unsupported = append(unsupported, nested...)
	}
	return unsupported, nil
}

func indexGitlinks(ctx context.Context, dir, index string) ([]headGitlink, error) {
	output, err := gitIndexedRaw(ctx, dir, index, "ls-files", "--stage", "-z")
	if err != nil {
		return nil, fmt.Errorf("list index submodule gitlinks: %w", err)
	}
	var links []headGitlink
	for entry := range strings.SplitSeq(output, "\x00") {
		if entry == "" {
			continue
		}
		meta, name, ok := strings.Cut(entry, "\t")
		if !ok {
			return nil, fmt.Errorf("malformed ls-files entry %q", entry)
		}
		fields := strings.Fields(meta)
		if len(fields) >= 2 && fields[0] == "160000" {
			links = append(links, headGitlink{Path: name, OID: fields[1]})
		}
	}
	return links, nil
}

// headGitlinks parses NUL-terminated ls-tree output rather than line-oriented
// porcelain because submodule paths may contain spaces or other shell-hostile
// bytes. The tree is repository content, so paths are additionally localized
// before ever being used as host filesystem paths.
func headGitlinks(ctx context.Context, dir string) ([]headGitlink, error) {
	output, err := git(ctx, dir, "ls-tree", "-rz", "HEAD")
	if err != nil {
		return nil, fmt.Errorf("list submodule gitlinks: %w", err)
	}
	var links []headGitlink
	for entry := range strings.SplitSeq(output, "\x00") {
		if entry == "" {
			continue
		}
		meta, name, ok := strings.Cut(entry, "\t")
		if !ok {
			return nil, fmt.Errorf("malformed ls-tree entry %q", entry)
		}
		fields := strings.Fields(meta)
		if len(fields) >= 3 && fields[0] == "160000" {
			links = append(links, headGitlink{Path: name, OID: fields[2]})
		}
	}
	return links, nil
}

// ExtractPatch converts the checkout state into a reviewable patch artifact.
// The HEAD guard is part of the correctness contract: a model-created commit
// must never collapse the diff to empty and be mistaken for "no patch".
// `git add -N` is deliberate: it registers untracked files in the private
// index without staging their bytes, allowing plain `git diff` to represent
// new files while still comparing everything against the checkout's base
// commit. The third return value is the audit list of generated artifact files
// intentionally omitted from the patch; those files remain in the worktree but
// must not be presented as part of the source fix.
func ExtractPatch(ctx context.Context, dir, base string) (string, []string, []string, error) {
	var patch string
	var files, excluded []string
	err := withEphemeralIndex(ctx, dir, func(index string) error {
		rawHead, err := gitIndexedRaw(ctx, dir, index, "rev-parse", "HEAD")
		if err != nil {
			return fmt.Errorf("resolve final HEAD: %w", err)
		}
		head := strings.TrimSpace(rawHead)
		if head != base {
			return fmt.Errorf("final HEAD %s does not match base commit %s; patch artifacts must be extracted from uncommitted worktree changes", head, base)
		}
		if _, err := gitIndexedRaw(ctx, dir, index, "add", "-N", "."); err != nil {
			return fmt.Errorf("register untracked files: %w", err)
		}
		unsupported, err := unsupportedSubmoduleEdits(ctx, dir, index)
		if err != nil {
			return err
		}
		if len(unsupported) != 0 {
			return fmt.Errorf("submodule edits cannot be represented faithfully in one patch artifact: %s", strings.Join(unsupported, "; "))
		}
		allFilesOutput, err := gitIndexedRaw(ctx, dir, index, "diff", "--name-only", "-z", "HEAD", "--")
		if err != nil {
			return fmt.Errorf("list unfiltered final diff files: %w", err)
		}
		allFiles := splitNUL(allFilesOutput)
		ignoredMarkersOutput, err := gitIndexedRaw(ctx, dir, index, "ls-files", "--others", "--ignored", "--exclude-standard", "-z", "--", "pyvenv.cfg", "**/pyvenv.cfg")
		if err != nil {
			return fmt.Errorf("list ignored virtualenv markers: %w", err)
		}
		artifactRoots := virtualenvArtifactRoots(append(allFiles, splitNUL(ignoredMarkersOutput)...))
		artifactPathspecs, artifactRootsToExclude, err := virtualenvArtifactExclusions(ctx, dir, index, artifactRoots)
		if err != nil {
			return err
		}
		excluded = excludedArtifactFiles(allFiles, artifactRootsToExclude)

		// Git pathspec exclusions are used instead of deleting the generated
		// environment. The workspace remains inspectable after extraction, while
		// the patch stays applicable to a clean checkout. literal pathspec magic
		// is important because directory names are model-controlled and may
		// contain fnmatch metacharacters.
		pathspecs := []string{"."}
		pathspecs = append(pathspecs, artifactPathspecs...)
		// Patch artifacts are machine input for git apply, not terminal output.
		// Explicitly pin color, text conversion, and path prefixes so a user's
		// display-oriented Git configuration cannot corrupt the serialized diff.
		diffArgs := []string{"diff", "--binary", "--full-index", "--no-ext-diff", "--no-color", "--no-textconv", "--src-prefix=a/", "--dst-prefix=b/", "HEAD", "--"}
		diffArgs = append(diffArgs, pathspecs...)
		patch, err = gitIndexedRaw(ctx, dir, index, diffArgs...)
		if err != nil {
			return fmt.Errorf("extract final diff: %w", err)
		}
		filesArgs := []string{"diff", "--name-only", "-z", "HEAD", "--"}
		filesArgs = append(filesArgs, pathspecs...)
		filesOutput, err := gitIndexedRaw(ctx, dir, index, filesArgs...)
		if err != nil {
			return fmt.Errorf("list final diff files: %w", err)
		}
		files = splitNUL(filesOutput)
		return nil
	})
	if err != nil {
		return "", nil, nil, err
	}
	return patch, files, excluded, nil
}

// virtualenvArtifactRoots recognizes disposable Python environments by the
// pyvenv.cfg marker in files that would otherwise enter the reviewable patch.
// Deriving candidates from the HEAD-relative diff avoids a recursive scan of
// large dependency trees and handles staged and unstaged environments alike.
// The caller also supplies ignored pyvenv.cfg paths: a repository may ignore
// only that marker while leaving dependency files unignored, and the marker is
// still the strongest evidence that those files form a disposable environment.
// A root-level pyvenv.cfg means the agent created an environment in the
// checkout itself; that layout cannot be separated from the source tree without
// guessing, so it is intentionally left intact rather than risking source loss.
func virtualenvArtifactRoots(files []string) []string {
	seen := map[string]bool{}
	for _, file := range files {
		if path.Base(file) != "pyvenv.cfg" {
			continue
		}
		root := path.Dir(file)
		if root != "." {
			seen[root] = true
		}
	}
	roots := make([]string, 0, len(seen))
	for root := range seen {
		roots = append(roots, root)
	}
	sort.Strings(roots)
	return roots
}

// virtualenvArtifactExclusions chooses lossless exclusions for generated
// environments. A `.venv` directory wholly absent from HEAD can be excluded as
// one recursive directory pathspec whether it is at the checkout root or nested
// under a source directory. If the directory already contains tracked source
// files, virtualenv files and legitimate new source files are indistinguishable
// by path alone. The audit therefore leaves that mixed root intact rather than
// silently dropping part of the candidate fix. This ordering is deliberate:
// patch hygiene is best-effort, but losing model-produced source edits would
// corrupt the review artifact.
func virtualenvArtifactExclusions(ctx context.Context, dir, index string, roots []string) (pathspecs, rootsToExclude []string, err error) {
	for _, root := range roots {
		literalRoot := ":(literal)" + root
		trackedOutput, err := gitIndexedRaw(ctx, dir, index, "ls-tree", "-r", "--name-only", "-z", "HEAD", "--", literalRoot)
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

func excludedArtifactFiles(files, roots []string) []string {
	var excluded []string
	for _, file := range files {
		for _, root := range roots {
			if file == root || strings.HasPrefix(file, root+"/") {
				excluded = append(excluded, file)
				break
			}
		}
	}
	return excluded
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
