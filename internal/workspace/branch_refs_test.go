package workspace

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestCopyGitRefsIsolatedAndTransactional(t *testing.T) {
	repo, first := createPatchSourceRepo(t)
	source, target := filepath.Join(t.TempDir(), "source"), filepath.Join(t.TempDir(), "target")
	for _, dir := range []string{source, target} {
		runPatchGitTest(t, repo, "worktree", "add", "-q", "--detach", dir, first)
	}
	// Keep the order distinct from Git's sort order, with different commits.
	refs := []string{"refs/worktree/test/turn", "refs/worktree/test/turn-meta", "refs/worktree/test/turn-index"}
	ids := []string{first}
	for _, name := range []string{"meta", "index"} {
		runPatchGitTest(t, source, "-c", "user.name=test", "-c", "user.email=test@example.invalid", "commit", "--allow-empty", "-qm", name)
		ids = append(ids, strings.TrimSpace(runPatchGitTest(t, source, "rev-parse", "HEAD")))
	}
	for i, ref := range refs[:2] {
		runPatchGitTest(t, source, "update-ref", ref, ids[i])
	}
	assertAbsent := func() {
		t.Helper()
		for _, ref := range refs {
			if _, err := gitOffline(t.Context(), target, "show-ref", "--verify", ref); err == nil {
				t.Fatalf("partial copy of %q", ref)
			}
		}
	}
	if err := CopyGitRefs(t.Context(), source, target, refs); err == nil {
		t.Fatal("copied a missing ref")
	}
	assertAbsent()
	// A non-commit at the end must not leave earlier updates behind.
	runPatchGitTest(t, source, "update-ref", refs[2], "HEAD^{tree}")
	if err := CopyGitRefs(t.Context(), source, target, refs); err == nil {
		t.Fatal("copied a tree")
	}
	assertAbsent()
	runPatchGitTest(t, source, "update-ref", refs[2], ids[2])
	// A conflicting target namespace makes an otherwise valid transaction fail.
	runPatchGitTest(t, target, "update-ref", refs[2]+"/child", first)
	if err := CopyGitRefs(t.Context(), source, target, refs); err == nil {
		t.Fatal("updated through target namespace conflict")
	}
	assertAbsent()
	runPatchGitTest(t, target, "update-ref", "-d", refs[2]+"/child")
	for range 2 {
		if err := CopyGitRefs(t.Context(), source, target, refs); err != nil {
			t.Fatal(err)
		}
		for i, ref := range refs {
			if got := strings.TrimSpace(runPatchGitTest(t, target, "show-ref", "--verify", "--hash", ref)); got != ids[i] {
				t.Fatalf("%s resolved to %q, want %q", ref, got, ids[i])
			}
		}
	}
}

func TestVerifyCheckpointRefsRequiresDirectLocalCommits(t *testing.T) {
	repo, id := createPatchSourceRepo(t)
	ref := "refs/worktree/test/turn"
	runPatchGitTest(t, repo, "update-ref", ref, id)
	if err := VerifyCheckpointRefs(t.Context(), repo, []string{ref}); err != nil {
		t.Fatal(err)
	}
	runPatchGitTest(t, repo, "update-ref", "refs/heads/"+ref+"-shadow", id)
	runPatchGitTest(t, repo, "symbolic-ref", ref+"-link", ref)
	runPatchGitTest(t, repo, "update-ref", ref+"-tree", "HEAD^{tree}")
	for _, bad := range [][]string{
		nil, {ref, ref}, {"HEAD"}, {"refs/heads/main"},
		{"refs/worktree/test"}, {ref + "-tree"}, {ref + "-shadow"}, {ref + "-link"},
		{ref + "\x00"}, {ref + "\n" + ref}, {ref + "*"},
	} {
		if err := VerifyCheckpointRefs(t.Context(), repo, bad); err == nil {
			t.Fatalf("accepted %q", bad)
		}
	}
}
