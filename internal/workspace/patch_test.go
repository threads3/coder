package workspace

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
)

func createPatchSourceRepo(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	runPatchGitTest(t, dir, "init", "-q")
	if err := os.MkdirAll(filepath.Join(dir, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "pkg", "fix.py"), []byte("broken\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tool.sh"), []byte("#!/bin/sh\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runPatchGitTest(t, dir, "add", ".")
	runPatchGitTest(t, dir, "-c", "user.name=coder-test", "-c", "user.email=coder-test@example.invalid", "commit", "-qm", "initial")
	base := strings.TrimSpace(runPatchGitTest(t, dir, "rev-parse", "HEAD"))
	return dir, base
}

func runPatchGitTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return string(out)
}

func TestExtractPatchExcludesVirtualenvArtifacts(t *testing.T) {
	source, _ := createPatchSourceRepo(t)
	checkout := filepath.Join(t.TempDir(), "checkout")
	// Make one root-level virtualenv-shaped directory tracked source. A later
	// generated bin/pip file inside it must be excluded without discarding edits
	// to the tracked module merely because the directory contains pyvenv.cfg.
	if err := os.MkdirAll(filepath.Join(source, "venv"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "venv", "pyvenv.cfg"), []byte("home = python\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, "venv", "module.py"), []byte("source = False\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(source, ".gitignore"), []byte("pyvenv.cfg\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runPatchGitTest(t, source, "add", "-f", ".gitignore", "venv/pyvenv.cfg", "venv/module.py")
	runPatchGitTest(t, source, "-c", "user.name=coder-test", "-c", "user.email=coder-test@example.invalid", "commit", "-qm", "tracked venv source")
	base := strings.TrimSpace(runPatchGitTest(t, source, "rev-parse", "HEAD"))
	runPatchGitTest(t, "", "clone", "--no-hardlinks", "--", source, checkout)
	runPatchGitTest(t, checkout, "checkout", "--detach", base)
	if err := os.WriteFile(filepath.Join(checkout, "pkg", "fix.py"), []byte("fixed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Permission changes are part of the source fix just like content changes;
	// extraction must not normalize them away as checkout noise.
	if err := os.Chmod(filepath.Join(checkout, "tool.sh"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, root := range []string{".venv-py39", ".venv-x[y]", ".venv-staged", "pkg/.venv"} {
		binDir := filepath.Join(checkout, root, "bin")
		if err := os.MkdirAll(binDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(checkout, root, "pyvenv.cfg"), []byte("home = python\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(binDir, "pip"), []byte("generated\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Staging without committing must not bypass hygiene: even though the issue
	// prompt forbids git metadata changes, extraction is the last line of defense
	// and treats a staged but HEAD-absent environment the same as an untracked one.
	runPatchGitTest(t, checkout, "add", "-f", ".venv-staged/pyvenv.cfg", ".venv-staged/bin/pip")

	// The marker itself may be ignored while generated dependencies remain
	// unignored. The ignored-marker scan must still classify the directory as a
	// virtualenv; otherwise one narrow ignore rule reintroduces the original
	// dependency pollution.
	ignoredEnv := filepath.Join(checkout, ".venv-ignored")
	if err := os.MkdirAll(filepath.Join(ignoredEnv, "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ignoredEnv, "pyvenv.cfg"), []byte("home = python\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ignoredEnv, "bin", "pip"), []byte("generated\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// The tracked venv-shaped source directory must remain patchable even though
	// it contains pyvenv.cfg; only newly generated untracked files inside it are
	// artifact noise.
	if err := os.WriteFile(filepath.Join(checkout, "venv", "module.py"), []byte("source = True\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(checkout, "venv", "bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checkout, "venv", "bin", "pip"), []byte("generated\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	patch, files, excluded, err := ExtractPatch(t.Context(), checkout, base)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(patch, "pkg/fix.py") || !strings.Contains(patch, "venv/module.py") || !strings.Contains(patch, "new mode 100755") {
		t.Fatalf("patch missing source files:\n%s", patch)
	}
	if strings.Contains(patch, ".venv-py39") || strings.Contains(patch, ".venv-x[y]") || strings.Contains(patch, ".venv-staged") || strings.Contains(patch, "pkg/.venv") || strings.Contains(patch, ".venv-ignored") {
		t.Fatalf("patch contains generated virtualenv artifacts:\n%s", patch)
	}
	joinedFiles := strings.Join(files, "\n")
	if strings.Contains(joinedFiles, ".venv-py39") || strings.Contains(joinedFiles, ".venv-x[y]") || strings.Contains(joinedFiles, ".venv-staged") || strings.Contains(joinedFiles, "pkg/.venv") || strings.Contains(joinedFiles, ".venv-ignored") {
		t.Fatalf("model files contain generated virtualenv artifacts: %+v", files)
	}
	if len(excluded) != 6 {
		t.Fatalf("excluded artifact files %+v", excluded)
	}
}

func TestExtractPatchIgnoresDisplayConfiguration(t *testing.T) {
	source, base := createPatchSourceRepo(t)
	checkout := filepath.Join(t.TempDir(), "checkout")
	runPatchGitTest(t, "", "clone", "--no-hardlinks", "--", source, checkout)
	runPatchGitTest(t, checkout, "checkout", "--detach", base)
	if err := os.WriteFile(filepath.Join(checkout, "pkg", "fix.py"), []byte("fixed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// These settings are legitimate terminal preferences but destructive patch
	// formats: noprefix removes a/ and b/, while color output inserts terminal
	// control bytes into what git apply expects to be plain text.
	runPatchGitTest(t, checkout, "config", "diff.noprefix", "true")
	runPatchGitTest(t, checkout, "config", "color.diff", "always")

	patch, _, _, err := ExtractPatch(t.Context(), checkout, base)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(patch, "diff --git a/pkg/fix.py b/pkg/fix.py") || strings.Contains(patch, "\x1b[") {
		t.Fatalf("display configuration corrupted patch:\n%q", patch)
	}
}

func nonUTF8PatchFixture(t *testing.T) (string, string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Windows cannot round-trip arbitrary non-UTF-8 byte filenames")
	}
	source, _ := createPatchSourceRepo(t)
	name := string(append([]byte{'r', 'a', 'w', 0xff}, ".txt"...))
	if err := os.WriteFile(filepath.Join(source, name), []byte("unchanged\n"), 0o644); err != nil {
		if runtime.GOOS == "darwin" && errors.Is(err, syscall.EILSEQ) {
			t.Skip("the temporary filesystem cannot create the non-UTF-8 test filename")
		}
		t.Fatal(err)
	}
	return source, name
}

func TestExtractPatchAllowsNonUTF8UnchangedFilename(t *testing.T) {
	source, name := nonUTF8PatchFixture(t)
	runPatchGitTest(t, source, "add", "--", name)
	runPatchGitTest(t, source, "-c", "user.name=coder-test", "-c", "user.email=coder-test@example.invalid", "commit", "-qm", "add non-UTF8 filename")
	base := strings.TrimSpace(runPatchGitTest(t, source, "rev-parse", "HEAD"))
	checkout := filepath.Join(t.TempDir(), "checkout")
	runPatchGitTest(t, "", "clone", "--no-hardlinks", "--", source, checkout)
	runPatchGitTest(t, checkout, "checkout", "--detach", base)

	// The file is untouched. Even when extraction has no reason to inspect its
	// mode, filename decoding must not make an otherwise valid empty patch fail.
	patch, files, _, err := ExtractPatch(t.Context(), checkout, base)
	if err != nil {
		t.Fatal(err)
	}
	if patch != "" || len(files) != 0 {
		t.Fatalf("unchanged checkout produced patch %q files %+v", patch, files)
	}
}

func TestWritePatchArtifactRejectsEditedNonUTF8Filename(t *testing.T) {
	source, name := nonUTF8PatchFixture(t)
	runPatchGitTest(t, source, "add", "--", name)
	runPatchGitTest(t, source, "-c", "user.name=coder-test", "-c", "user.email=coder-test@example.invalid", "commit", "-qm", "add non-UTF8 filename")
	base := strings.TrimSpace(runPatchGitTest(t, source, "rev-parse", "HEAD"))
	checkout := filepath.Join(t.TempDir(), "checkout")
	runPatchGitTest(t, "", "clone", "--no-hardlinks", "--", source, checkout)
	runPatchGitTest(t, checkout, "checkout", "--detach", base)
	if err := os.WriteFile(filepath.Join(checkout, name), []byte("edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	state := t.TempDir()
	if err := os.MkdirAll(filepath.Join(state, "tasks", "task-abc123"), 0o700); err != nil {
		t.Fatal(err)
	}
	w := Workspace{ID: "task-abc123", Path: checkout, Base: base}
	_, err := WritePatchArtifact(t.Context(), state, w)
	if err == nil || !strings.Contains(err.Error(), "non-UTF-8") {
		t.Fatalf("non-UTF-8 artifact error %v", err)
	}
	if _, statErr := os.Lstat(filepath.Join(state, "tasks", "task-abc123", "patch.diff")); !os.IsNotExist(statErr) {
		t.Fatalf("corruptible patch artifact was written, stat error %v", statErr)
	}
}

func TestExtractPatchPreservesStagedExecutableBit(t *testing.T) {
	source, base := createPatchSourceRepo(t)
	checkout := filepath.Join(t.TempDir(), "checkout")
	runPatchGitTest(t, "", "clone", "--no-hardlinks", "--", source, checkout)
	runPatchGitTest(t, checkout, "checkout", "--detach", base)
	// `git add --chmod=+x` deliberately changes only the index: the file on
	// disk remains 0644. This is the case a HEAD-to-worktree diff cannot see.
	runPatchGitTest(t, checkout, "add", "--chmod=+x", "tool.sh")

	patch, files, _, err := ExtractPatch(t.Context(), checkout, base)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(patch, "old mode 100644") || !strings.Contains(patch, "new mode 100755") {
		t.Fatalf("staged executable bit missing:\n%s", patch)
	}
	if len(files) != 1 || files[0] != "tool.sh" {
		t.Fatalf("mode-only file list %+v", files)
	}
	// Validate the serialized artifact rather than merely inspecting strings:
	// a fresh checkout must be able to apply it and observe the executable bit.
	replay := filepath.Join(t.TempDir(), "replay")
	runPatchGitTest(t, "", "clone", "--no-hardlinks", "--", source, replay)
	runPatchGitTest(t, replay, "checkout", "--detach", base)
	patchFile := filepath.Join(t.TempDir(), "patch.diff")
	if err := os.WriteFile(patchFile, []byte(patch), 0o600); err != nil {
		t.Fatal(err)
	}
	runPatchGitTest(t, replay, "apply", patchFile)
	info, err := os.Stat(filepath.Join(replay, "tool.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o100 == 0 {
		t.Fatalf("replayed patch did not set executable bit: %v", info.Mode())
	}
}

func TestExtractPatchRejectsUnrepresentableSubmoduleEdits(t *testing.T) {
	root := t.TempDir()
	child := filepath.Join(root, "child")
	runPatchGitTest(t, root, "init", "-q", child)
	if err := os.WriteFile(filepath.Join(child, "sample.txt"), []byte("child\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runPatchGitTest(t, child, "add", "sample.txt")
	runPatchGitTest(t, child, "-c", "user.name=coder-test", "-c", "user.email=coder-test@example.invalid", "commit", "-qm", "child")

	source, _ := createPatchSourceRepo(t)
	runPatchGitTest(t, source, "-c", "protocol.file.allow=always", "submodule", "add", "-q", child, "deps/child")
	runPatchGitTest(t, source, "-c", "user.name=coder-test", "-c", "user.email=coder-test@example.invalid", "commit", "-qm", "add submodule")
	base := strings.TrimSpace(runPatchGitTest(t, source, "rev-parse", "HEAD"))
	checkout := filepath.Join(t.TempDir(), "checkout")
	runPatchGitTest(t, "", "clone", "--no-hardlinks", "--", source, checkout)
	runPatchGitTest(t, checkout, "checkout", "--detach", base)

	// An empty, uninitialized submodule directory is not itself patch damage:
	// removal/type-change patches can still be represented, and forcing every
	// consumer to initialize submodules merely to export source edits would be
	// needless coupling.
	if _, _, _, err := ExtractPatch(t.Context(), checkout, base); err != nil {
		t.Fatalf("uninitialized clean submodule rejected: %v", err)
	}
	runPatchGitTest(t, checkout, "-c", "protocol.file.allow=always", "submodule", "update", "--init", "deps/child")
	if err := os.WriteFile(filepath.Join(checkout, "deps", "child", "sample.txt"), []byte("edited\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := ExtractPatch(t.Context(), checkout, base); err == nil ||
		!strings.Contains(err.Error(), "deps/child") || !strings.Contains(err.Error(), "uncommitted edits") {
		t.Fatalf("submodule edit rejection error %v", err)
	}
}

func TestExtractPatchAllowsSubmoduleReplacement(t *testing.T) {
	root := t.TempDir()
	child := filepath.Join(root, "child")
	runPatchGitTest(t, root, "init", "-q", child)
	if err := os.WriteFile(filepath.Join(child, "sample.txt"), []byte("child\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runPatchGitTest(t, child, "add", "sample.txt")
	runPatchGitTest(t, child, "-c", "user.name=coder-test", "-c", "user.email=coder-test@example.invalid", "commit", "-qm", "child")

	source, _ := createPatchSourceRepo(t)
	runPatchGitTest(t, source, "-c", "protocol.file.allow=always", "submodule", "add", "-q", child, "deps/child")
	runPatchGitTest(t, source, "-c", "user.name=coder-test", "-c", "user.email=coder-test@example.invalid", "commit", "-qm", "add submodule")
	base := strings.TrimSpace(runPatchGitTest(t, source, "rev-parse", "HEAD"))
	checkout := filepath.Join(t.TempDir(), "checkout")
	runPatchGitTest(t, "", "clone", "--no-hardlinks", "--", source, checkout)
	runPatchGitTest(t, checkout, "checkout", "--detach", base)
	runPatchGitTest(t, checkout, "-c", "protocol.file.allow=always", "submodule", "update", "--init", "deps/child")

	// Replacing a submodule with ordinary source is representable: the patch
	// removes the gitlink and adds the replacement files. The leftover nested
	// .git directory is not part of that logical replacement, so remove the
	// whole checkout before creating ordinary files, then stage the type change.
	if err := os.RemoveAll(filepath.Join(checkout, "deps", "child")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(checkout, "deps", "child"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checkout, "deps", "child", "replacement.py"), []byte("replacement\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	assertReplacementPatch := func(state string) {
		patch, files, _, err := ExtractPatch(t.Context(), checkout, base)
		if err != nil {
			t.Fatalf("%s replacement extraction: %v", state, err)
		}
		if !strings.Contains(patch, "deleted file mode 160000") || !strings.Contains(patch, "replacement.py") {
			t.Fatalf("%s submodule replacement missing from patch:\n%s", state, patch)
		}
		if len(files) == 0 {
			t.Fatalf("%s submodule replacement produced an empty file list", state)
		}
	}
	// The unstaged form is the important artifact-extraction case: the private
	// index must be normalized because Git otherwise refuses to descend through
	// the recorded gitlink and silently omits replacement.py.
	assertReplacementPatch("unstaged")
	runPatchGitTest(t, checkout, "rm", "-q", "--cached", "-r", "deps/child")
	runPatchGitTest(t, checkout, "add", "deps/child/replacement.py")
	assertReplacementPatch("staged")
}

func TestExtractPatchIgnoresVirtualenvInsideUninitializedSubmodule(t *testing.T) {
	root := t.TempDir()
	child := filepath.Join(root, "child")
	runPatchGitTest(t, root, "init", "-q", child)
	if err := os.WriteFile(filepath.Join(child, "sample.txt"), []byte("child\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runPatchGitTest(t, child, "add", "sample.txt")
	runPatchGitTest(t, child, "-c", "user.name=coder-test", "-c", "user.email=coder-test@example.invalid", "commit", "-qm", "child")

	source, _ := createPatchSourceRepo(t)
	runPatchGitTest(t, source, "-c", "protocol.file.allow=always", "submodule", "add", "-q", child, "deps/child")
	runPatchGitTest(t, source, "-c", "user.name=coder-test", "-c", "user.email=coder-test@example.invalid", "commit", "-qm", "add submodule")
	base := strings.TrimSpace(runPatchGitTest(t, source, "rev-parse", "HEAD"))
	checkout := filepath.Join(t.TempDir(), "checkout")
	runPatchGitTest(t, "", "clone", "--no-hardlinks", "--", source, checkout)
	runPatchGitTest(t, checkout, "checkout", "--detach", base)

	// Dependency installation sometimes creates an environment inside a path
	// that happens to be an uninitialized submodule. That disposable content is
	// not evidence that the task intentionally replaced the submodule.
	venv := filepath.Join(checkout, "deps", "child", ".venv")
	if err := os.MkdirAll(venv, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(venv, "pyvenv.cfg"), []byte("home = python\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(venv, "generated.py"), []byte("generated\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	patch, files, _, err := ExtractPatch(t.Context(), checkout, base)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(patch, "deleted file mode 160000") {
		t.Fatalf("generated virtualenv caused false submodule deletion:\n%s", patch)
	}
	if patch != "" || len(files) != 0 {
		t.Fatalf("generated-only submodule content produced patch %q files %+v", patch, files)
	}

	// When pyvenv.cfg is at the replacement root, generated files and possible
	// replacement source share one inseparable tree. Extraction must fail closed
	// rather than silently keeping the gitlink and dropping that source.
	if err := os.RemoveAll(venv); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checkout, "deps", "child", "pyvenv.cfg"), []byte("home = python\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checkout, "deps", "child", "fix.py"), []byte("source\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := ExtractPatch(t.Context(), checkout, base); err == nil ||
		!strings.Contains(err.Error(), "itself a virtualenv") {
		t.Fatalf("root virtualenv replacement error %v", err)
	}
}

func TestExtractPatchAllowsIgnoredFileReplacingSubmodule(t *testing.T) {
	root := t.TempDir()
	child := filepath.Join(root, "child")
	runPatchGitTest(t, root, "init", "-q", child)
	if err := os.WriteFile(filepath.Join(child, "sample.txt"), []byte("child\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runPatchGitTest(t, child, "add", "sample.txt")
	runPatchGitTest(t, child, "-c", "user.name=coder-test", "-c", "user.email=coder-test@example.invalid", "commit", "-qm", "child")

	source, _ := createPatchSourceRepo(t)
	runPatchGitTest(t, source, "-c", "protocol.file.allow=always", "submodule", "add", "-q", child, "deps/child")
	if err := os.WriteFile(filepath.Join(source, ".gitignore"), []byte("/deps/child\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runPatchGitTest(t, source, "add", ".gitignore")
	runPatchGitTest(t, source, "-c", "user.name=coder-test", "-c", "user.email=coder-test@example.invalid", "commit", "-qm", "track submodule and ignore path")
	base := strings.TrimSpace(runPatchGitTest(t, source, "rev-parse", "HEAD"))
	checkout := filepath.Join(t.TempDir(), "checkout")
	runPatchGitTest(t, "", "clone", "--no-hardlinks", "--", source, checkout)
	runPatchGitTest(t, checkout, "checkout", "--detach", base)
	runPatchGitTest(t, checkout, "-c", "protocol.file.allow=always", "submodule", "update", "--init", "deps/child")

	if err := os.RemoveAll(filepath.Join(checkout, "deps", "child")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(checkout, "deps", "child"), []byte("ordinary replacement\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	patch, _, _, err := ExtractPatch(t.Context(), checkout, base)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(patch, "deleted file mode 160000") || !strings.Contains(patch, "ordinary replacement") {
		t.Fatalf("ignored file replacement missing from patch:\n%s", patch)
	}
}

func TestExtractPatchRejectsNewEmbeddedGitlink(t *testing.T) {
	source, base := createPatchSourceRepo(t)
	checkout := filepath.Join(t.TempDir(), "checkout")
	runPatchGitTest(t, "", "clone", "--no-hardlinks", "--", source, checkout)
	runPatchGitTest(t, checkout, "checkout", "--detach", base)
	embedded := filepath.Join(checkout, "embedded")
	runPatchGitTest(t, checkout, "init", "-q", embedded)
	if err := os.WriteFile(filepath.Join(embedded, "sample.txt"), []byte("embedded\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runPatchGitTest(t, embedded, "add", "sample.txt")
	runPatchGitTest(t, embedded, "-c", "user.name=coder-test", "-c", "user.email=coder-test@example.invalid", "commit", "-qm", "embedded")

	// `git add -N` itself notices an embedded repository and records an
	// intent-to-add gitlink. Extraction must reject that untransportable object
	// instead of serializing an empty or unresolvable gitlink into the artifact.
	if _, _, _, err := ExtractPatch(t.Context(), checkout, base); err == nil ||
		!strings.Contains(err.Error(), "embedded") || !strings.Contains(err.Error(), "new submodule gitlink") {
		t.Fatalf("embedded gitlink rejection error %v", err)
	}
}

func TestExtractPatchRejectsAgentCreatedCommit(t *testing.T) {
	source, base := createPatchSourceRepo(t)
	checkout := filepath.Join(t.TempDir(), "checkout")
	runPatchGitTest(t, "", "clone", "--no-hardlinks", "--", source, checkout)
	runPatchGitTest(t, checkout, "checkout", "--detach", base)
	if err := os.WriteFile(filepath.Join(checkout, "pkg", "fix.py"), []byte("fixed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runPatchGitTest(t, checkout, "add", ".")
	runPatchGitTest(t, checkout, "-c", "user.name=coder-test", "-c", "user.email=coder-test@example.invalid", "commit", "-qm", "agent commit")
	if _, _, _, err := ExtractPatch(t.Context(), checkout, base); err == nil || !strings.Contains(err.Error(), "uncommitted worktree changes") {
		t.Fatalf("ExtractPatch committed HEAD error %v", err)
	}
}
