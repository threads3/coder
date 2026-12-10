package workspace

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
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

// localizeGitPath converts Git's slash-separated repository path for filesystem
// use. filepath.Localize is the right portable validation layer, but on Unix it
// also rejects valid existing filenames merely because their bytes are not
// UTF-8. Those names are round-trippable through Go strings and syscalls, so
// Unix falls back to separator conversion after the same repository-relative
// safety check. Windows keeps Localize's stricter result because such byte
// names cannot be represented faithfully through its UTF-16 filesystem APIs.
func localizeGitPath(name string) (string, error) {
	local, err := filepath.Localize(name)
	if err == nil {
		return local, nil
	}
	if runtime.GOOS == "windows" || path.IsAbs(name) || name == ".." || strings.HasPrefix(name, "../") {
		return "", err
	}
	return filepath.FromSlash(name), nil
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
	current, err := indexGitlinks(ctx, dir, index)
	if err != nil {
		return nil, err
	}
	active := map[string]bool{}
	for _, link := range current {
		active[link.Path] = true
	}
	unsupported, err := unsupportedSubmoduleEditsIn(ctx, dir, "", active)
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
	for _, link := range current {
		if !head[link.Path] {
			unsupported = append(unsupported, link.Path+" (new submodule gitlink cannot be transported)")
		}
	}
	return unsupported, nil
}

func unsupportedSubmoduleEditsIn(ctx context.Context, dir, prefix string, active map[string]bool) ([]string, error) {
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
		// A gitlink absent from the ephemeral index has already been removed or
		// replaced. That type change is itself representable in the superproject
		// patch, so any leftover initialized checkout is just worktree residue and
		// must not turn a valid replacement into an export error.
		if active != nil && !active[link.Path] {
			continue
		}
		local, err := localizeGitPath(link.Path)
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
		if !info.IsDir() {
			// A regular file or symlink at the gitlink path is a replacement, not
			// submodule content. Ordinary type-change diff entries represent it.
			continue
		}
		if _, err := os.Lstat(filepath.Join(subdir, ".git")); err != nil {
			if os.IsNotExist(err) {
				// A directory without nested Git metadata is ordinary replacement
				// content (or a never-initialized empty submodule). Its files are
				// captured by normal untracked-file handling, so nothing here is
				// inherently unrepresentable.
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
		nested, err := unsupportedSubmoduleEditsIn(ctx, subdir, fullPath, nil)
		if err != nil {
			return nil, err
		}
		unsupported = append(unsupported, nested...)
	}
	return unsupported, nil
}

var errReplacementSourceFound = errors.New("replacement source found")

// replacementContainsSource reports whether an ordinary-directory replacement
// contains anything other than recognizable disposable Python environments.
// The scan mirrors the patch-hygiene rule instead of guessing from directory
// names: a pyvenv.cfg marker makes its containing directory disposable, while
// every file outside such a marked tree is potential source. Recognition is
// needed before touching the private index; otherwise a virtualenv accidentally
// created inside an uninitialized submodule would be hidden by hygiene
// filtering while the gitlink deletion it triggered remained in the patch.
func replacementContainsSource(root string) (bool, error) {
	err := filepath.WalkDir(root, func(current string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() {
			if _, err := os.Lstat(filepath.Join(current, "pyvenv.cfg")); err == nil {
				return filepath.SkipDir
			} else if err != nil && !os.IsNotExist(err) {
				return err
			}
			return nil
		}
		return errReplacementSourceFound
	})
	if errors.Is(err, errReplacementSourceFound) {
		return true, nil
	}
	return false, err
}

// prepareSubmoduleReplacements normalizes unstaged replacements in the private
// index. While a gitlink remains in the index, Git refuses to look through that
// path for ordinary replacement files, so a directory substitution that the
// user did not stage would otherwise export only the gitlink deletion (or even
// look like a smaller type change) and omit the replacement source. Removing
// the gitlink only in the ephemeral index lets the normal intent-to-add pass
// see the replacement as ordinary worktree content; the real index is never
// changed. Empty directories are left alone because an uninitialized submodule
// commonly appears that way and empty directories are not representable source.
func prepareSubmoduleReplacements(ctx context.Context, dir, index string) error {
	links, err := headGitlinks(ctx, dir)
	if err != nil {
		return err
	}
	current, err := indexGitlinks(ctx, dir, index)
	if err != nil {
		return err
	}
	active := map[string]bool{}
	for _, link := range current {
		active[link.Path] = true
	}
	for _, link := range links {
		if !active[link.Path] {
			continue
		}
		local, err := localizeGitPath(link.Path)
		if err != nil {
			return fmt.Errorf("invalid submodule path %q: %w", link.Path, err)
		}
		fullPath := filepath.Join(dir, local)
		info, err := os.Lstat(fullPath)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return err
		}
		replacement := false
		if !info.IsDir() {
			replacement = true
		} else if _, err := os.Lstat(filepath.Join(fullPath, ".git")); os.IsNotExist(err) {
			if _, err := os.Lstat(filepath.Join(fullPath, "pyvenv.cfg")); err == nil {
				// A pyvenv.cfg at the replacement root makes the whole directory a
				// Python environment. Unlike a nested `.venv`, there is no lossless
				// boundary between generated environment files and source the task may
				// deliberately have placed beside them. Keeping the gitlink would omit
				// that source, while excluding the root would drop it, so fail closed.
				return fmt.Errorf("submodule %s was replaced by a directory that is itself a virtualenv; move the environment outside the checkout or remove it before extracting the patch", link.Path)
			} else if err != nil && !os.IsNotExist(err) {
				return err
			}
			entries, readErr := os.ReadDir(fullPath)
			if readErr != nil && !os.IsNotExist(readErr) {
				return readErr
			}
			if readErr == nil && len(entries) != 0 {
				hasSource, scanErr := replacementContainsSource(fullPath)
				if scanErr != nil {
					return fmt.Errorf("inspect replacement content for submodule %s: %w", link.Path, scanErr)
				}
				replacement = hasSource
			}
		} else if err != nil {
			return err
		}
		if !replacement {
			continue
		}
		literal := ":(literal)" + link.Path
		if _, err := gitIndexedRaw(ctx, dir, index, "rm", "-q", "--cached", "-r", "--ignore-unmatch", "--", literal); err != nil {
			return fmt.Errorf("stage replacement of submodule %s in private index: %w", link.Path, err)
		}
		addArgs := []string{"add", "-N"}
		if !info.IsDir() {
			// An ignored file or symlink that replaces a tracked gitlink is still
			// part of the tracked type change. Force only this exact non-directory
			// replacement; directories remain subject to normal ignore rules so
			// generated caches do not enter the patch wholesale.
			addArgs = append(addArgs, "-f")
		}
		addArgs = append(addArgs, "--", literal)
		if _, err := gitIndexedRaw(ctx, dir, index, addArgs...); err != nil {
			return fmt.Errorf("register replacement files for submodule %s: %w", link.Path, err)
		}
	}
	return nil
}

type indexEntry struct {
	Mode  string
	OID   string
	Stage string
	Path  string
}

func indexEntries(ctx context.Context, dir, index string) ([]indexEntry, error) {
	output, err := gitIndexedRaw(ctx, dir, index, "ls-files", "--stage", "-z")
	if err != nil {
		return nil, fmt.Errorf("list private index entries: %w", err)
	}
	var entries []indexEntry
	for entry := range strings.SplitSeq(output, "\x00") {
		if entry == "" {
			continue
		}
		meta, name, ok := strings.Cut(entry, "\t")
		if !ok {
			return nil, fmt.Errorf("malformed ls-files entry %q", entry)
		}
		fields := strings.Fields(meta)
		if len(fields) >= 3 {
			entries = append(entries, indexEntry{Mode: fields[0], OID: fields[1], Stage: fields[2], Path: name})
		}
	}
	return entries, nil
}

func indexGitlinks(ctx context.Context, dir, index string) ([]headGitlink, error) {
	entries, err := indexEntries(ctx, dir, index)
	if err != nil {
		return nil, err
	}
	var links []headGitlink
	for _, entry := range entries {
		if entry.Mode == "160000" {
			links = append(links, headGitlink{Path: entry.Path, OID: entry.OID})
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

// stagedExecutableModePatches recovers mode changes that exist only in the
// index. `git diff HEAD` is fundamentally a worktree diff: after
// `git add --chmod=+x` without chmodding the file on disk, the worktree mode
// still equals HEAD and the staged executable bit disappears from the export.
// Mode changes commute with textual hunks, so appending a small mode-only diff
// section is valid even when the same file also has content changes. Git apply
// accepts that form; there is no need to rewrite the primary worktree diff.
func stagedExecutableModePatches(ctx context.Context, dir, index string, excludedRoots []string) (sections, paths []string, err error) {
	entries, err := indexEntries(ctx, dir, index)
	if err != nil {
		return nil, nil, err
	}
	for _, entry := range entries {
		if entry.Stage != "0" || entry.Mode != "100644" && entry.Mode != "100755" {
			continue
		}
		if len(excludedArtifactFiles([]string{entry.Path}, excludedRoots)) != 0 {
			continue
		}
		local, err := localizeGitPath(entry.Path)
		if err != nil {
			return nil, nil, fmt.Errorf("invalid executable path %q: %w", entry.Path, err)
		}
		info, err := os.Lstat(filepath.Join(dir, local))
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		indexExecutable := entry.Mode == "100755"
		worktreeExecutable := info.Mode().Perm()&0o100 != 0
		if indexExecutable == worktreeExecutable {
			continue
		}
		headMode, err := headFileMode(ctx, dir, index, entry.Path)
		if err != nil {
			return nil, nil, err
		}
		// When the index mode still equals HEAD, the mismatch is an ordinary
		// unstaged chmod and the primary worktree diff already represents it.
		// Only a staged change (or a newly added file's staged mode) needs the
		// synthetic section.
		if headMode != "" && indexExecutable == (headMode == "100755") {
			continue
		}
		section, err := cachedModeOnlySection(ctx, dir, index, entry.Path)
		if err != nil {
			return nil, nil, err
		}
		if section != "" {
			sections = append(sections, section)
			paths = append(paths, entry.Path)
		}
	}
	return sections, paths, nil
}

func headFileMode(ctx context.Context, dir, index, file string) (string, error) {
	output, err := gitIndexedRaw(ctx, dir, index, "ls-tree", "-z", "HEAD", "--", ":(literal)"+file)
	if err != nil {
		return "", fmt.Errorf("inspect HEAD mode for %s: %w", file, err)
	}
	for entry := range strings.SplitSeq(output, "\x00") {
		if entry == "" {
			continue
		}
		meta, _, ok := strings.Cut(entry, "\t")
		if !ok {
			continue
		}
		fields := strings.Fields(meta)
		if len(fields) >= 1 {
			return fields[0], nil
		}
	}
	return "", nil
}

func cachedModeOnlySection(ctx context.Context, dir, index, file string) (string, error) {
	output, err := gitIndexedRaw(ctx, dir, index, "diff", "--cached", "--binary", "--full-index", "--no-ext-diff", "--no-color", "--no-textconv", "--src-prefix=a/", "--dst-prefix=b/", "HEAD", "--", ":(literal)"+file)
	if err != nil {
		return "", fmt.Errorf("inspect staged mode change for %s: %w", file, err)
	}
	var header, oldMode, newMode string
	for line := range strings.Lines(output) {
		if strings.HasPrefix(line, "diff --git ") && header == "" {
			header = line
		}
		if strings.HasPrefix(line, "old mode ") {
			oldMode = line
		}
		if strings.HasPrefix(line, "new mode ") {
			newMode = line
		}
	}
	if header == "" || oldMode == "" || newMode == "" {
		return "", nil
	}
	// Copy Git's own quoted diff header rather than trying to quote potentially
	// hostile paths ourselves. The mode lines are context-free and therefore
	// remain valid after the primary content patch has been applied.
	return header + oldMode + newMode, nil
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
		if err := prepareSubmoduleReplacements(ctx, dir, index); err != nil {
			return err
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
		modeSections, modeFiles, err := stagedExecutableModePatches(ctx, dir, index, artifactRootsToExclude)
		if err != nil {
			return err
		}
		if len(modeSections) != 0 {
			var combined strings.Builder
			combined.WriteString(patch)
			for i, section := range modeSections {
				// Only the first join can need a separator: every synthetic section
				// itself ends with a newline, so later sections are already bounded.
				if i == 0 && combined.Len() != 0 && !strings.HasSuffix(patch, "\n") {
					combined.WriteByte('\n')
				}
				combined.WriteString(section)
			}
			patch = combined.String()
			present := map[string]bool{}
			for _, file := range files {
				present[file] = true
			}
			for _, file := range modeFiles {
				if !present[file] {
					files = append(files, file)
				}
			}
			sort.Strings(files)
		}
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
