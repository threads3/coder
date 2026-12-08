package workspace

import (
	"os"
	"path/filepath"
	"testing"
)

func TestPrepareCopiesInitializedSubmodulesWithoutRemotes(t *testing.T) {
	root := t.TempDir()
	newRepo := func(name, content string) string {
		t.Helper()
		path := filepath.Join(root, name)
		mustGit(t, root, "init", "-q", path)
		if err := os.WriteFile(filepath.Join(path, "sample.txt"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		mustGit(t, path, "add", "sample.txt")
		commit(t, path)
		return path
	}
	leaf := newRepo("leaf-origin", "leaf snapshot")
	child := newRepo("child-origin", "child snapshot")
	mustGit(t, child, "-c", "protocol.file.allow=always", "submodule", "add", "--name", "nested-source", leaf, "a b/leaf")
	commit(t, child)
	repo := newRepo("repo", "parent")
	mustGit(t, repo, "-c", "protocol.file.allow=always", "submodule", "add", "--name", "child-source", child, "deps/child")
	commit(t, repo)
	mustGit(t, repo, "-c", "protocol.file.allow=always", "submodule", "update", "--init", "--recursive")
	for _, path := range []string{child, leaf} {
		if err := os.Rename(path, path+"-offline"); err != nil {
			t.Fatal(err)
		}
	}
	file := filepath.Join(repo, "deps/child/sample.txt")
	if err := os.WriteFile(file, []byte("dirty child"), 0o600); err != nil {
		t.Fatal(err)
	}

	w, err := Prepare(t.Context(), repo, filepath.Join(root, "state"), false)
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{
		filepath.Join(w.Path, "deps/child/sample.txt"):          "child snapshot",
		filepath.Join(w.Path, "deps/child/a b/leaf/sample.txt"): "leaf snapshot",
		file: "dirty child",
	} {
		got, err := os.ReadFile(path)
		if err != nil || string(got) != want {
			t.Errorf("read %s: got %q (%v), want %q", path, got, err, want)
		}
	}
}

func mustGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	if _, err := git(t.Context(), dir, args...); err != nil {
		t.Fatal(err)
	}
}

func commit(t *testing.T, dir string) {
	t.Helper()
	mustGit(t, dir, "-c", "user.name=Coder Test", "-c", "user.email=coder@test.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")
}
