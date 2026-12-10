package workspace

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func publishTestWorkspace(t *testing.T) (string, Workspace) {
	t.Helper()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	mustGit(t, root, "init", "-q", "-b", "main", repo)
	write := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, path), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("sample.txt", "before\n")
	mustGit(t, repo, "add", "sample.txt")
	commit(t, repo)
	mustGit(t, repo, "config", "user.name", "Coder Test")
	mustGit(t, repo, "config", "user.email", "coder@test.invalid")
	base := mustGit(t, repo, "rev-parse", "HEAD")
	return repo, Workspace{Path: repo, Repository: repo, Base: base}
}

func TestMaterializePatchCommitMissingIdentityCleansUp(t *testing.T) {
	// Empty environment-scoped configuration wins over the user configuration
	// that may exist on a developer machine, while the fixture commit itself
	// still uses explicit -c identity flags.
	t.Setenv("GIT_CONFIG_COUNT", "2")
	t.Setenv("GIT_CONFIG_KEY_0", "user.name")
	t.Setenv("GIT_CONFIG_VALUE_0", "")
	t.Setenv("GIT_CONFIG_KEY_1", "user.email")
	t.Setenv("GIT_CONFIG_VALUE_1", "")
	repo, w := publishTestWorkspace(t)
	if err := os.WriteFile(filepath.Join(repo, "sample.txt"), []byte("after\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	patch := mustGit(t, repo, "diff", "--binary", "--full-index", "HEAD") + "\n"
	_, cleanup, err := MaterializePatchCommit(t.Context(), w, patch, "publish message")
	if err == nil || !strings.Contains(err.Error(), "user.name") {
		t.Fatalf("missing identity error = %v", err)
	}
	if cleanup != nil {
		t.Fatal("failed materialization returned a cleanup responsibility")
	}
	worktrees := mustGit(t, repo, "worktree", "list", "--porcelain")
	if strings.Count(worktrees, "worktree ") != 1 {
		t.Fatalf("temporary publish worktree was not cleaned up:\n%s", worktrees)
	}
}

func TestMaterializePatchCommitStagesIgnoredPatchFile(t *testing.T) {
	repo, w := publishTestWorkspace(t)
	if err := os.WriteFile(filepath.Join(repo, ".gitignore"), []byte("generated.txt\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", ".gitignore")
	commit(t, repo)
	w.Base = mustGit(t, repo, "rev-parse", "HEAD")
	if err := os.WriteFile(filepath.Join(repo, "sample.txt"), []byte("after\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "generated.txt"), []byte("generated\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// The source patch represents an intentionally reviewed generated file that
	// was force-added in the task worktree. Publish must preserve that decision;
	// hygiene exclusions never exist in the temporary worktree, so force-add is
	// safe there.
	mustGit(t, repo, "add", "sample.txt")
	mustGit(t, repo, "add", "-f", "generated.txt")
	patch := mustGit(t, repo, "diff", "--binary", "--full-index", "HEAD") + "\n"
	commitID, cleanup, err := MaterializePatchCommit(t.Context(), w, patch, "publish message")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	tree := mustGit(t, repo, "ls-tree", "-r", "--name-only", commitID)
	if !strings.Contains(tree, "generated.txt") || !strings.Contains(tree, "sample.txt") {
		t.Fatalf("published commit incomplete:\n%s", tree)
	}
	if got := mustGit(t, repo, "show", commitID+":generated.txt"); got != "generated" {
		t.Fatalf("generated.txt content %q", got)
	}
}

func TestCommitMessageIsByteExact(t *testing.T) {
	repo, _ := publishTestWorkspace(t)
	message := "subject\n\nbody without a trailing newline"
	mustGit(t, repo, "commit", "--allow-empty", "-q", "-m", message)
	head := mustGit(t, repo, "rev-parse", "HEAD")
	got, err := CommitMessage(t.Context(), Workspace{Repository: repo}, head)
	if err != nil {
		t.Fatal(err)
	}
	if got != message {
		t.Fatalf("commit message = %q, want %q", got, message)
	}
}

func TestPushCommitCreatesOnlyBranchAndDoesNotFollowTags(t *testing.T) {
	repo, w := publishTestWorkspace(t)
	remote := filepath.Join(filepath.Dir(repo), "remote.git")
	mustGit(t, filepath.Dir(repo), "init", "-q", "--bare", remote)
	mustGit(t, repo, "remote", "add", "origin", remote)
	mustGit(t, repo, "config", "push.followTags", "true")
	if err := os.WriteFile(filepath.Join(repo, "sample.txt"), []byte("after\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "sample.txt")
	commit(t, repo)
	publishCommit := mustGit(t, repo, "rev-parse", "HEAD")
	mustGit(t, repo, "tag", "-a", "v1", "-m", "reachable tag")

	if err := PushCommit(t.Context(), w, "publish/test", publishCommit, ""); err != nil {
		t.Fatal(err)
	}
	refs := mustGit(t, repo, "ls-remote", "--tags", "origin")
	if strings.Contains(refs, "refs/tags/v1") {
		t.Fatalf("reachable annotated tag followed publish push:\n%s", refs)
	}

	// A branch created at the base after publish's lookup is a collision, not a
	// fast-forward opportunity. The create-only lease must reject it and leave
	// the existing branch untouched.
	mustGit(t, repo, "push", "-q", "origin", w.Base+":refs/heads/publish/race")
	if err := PushCommit(t.Context(), w, "publish/race", publishCommit, ""); err == nil {
		t.Fatal("publish overwrote a concurrently created branch")
	}
	if got := mustGit(t, repo, "--git-dir", remote, "rev-parse", "refs/heads/publish/race"); got != w.Base {
		t.Fatalf("collision branch moved to %s, want %s", got, w.Base)
	}
}

func TestGitHubCredentialHelperOnlyAnswersCanonicalHost(t *testing.T) {
	helper := filepath.Join(t.TempDir(), "credential-helper")
	if err := os.WriteFile(helper, []byte(githubCredentialHelperScript()), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		host      string
		wantToken bool
	}{
		{"github.com", true},
		{"GitHub.com", true},
		{"evil.example", false},
		{"github.com.evil.example", false},
	} {
		cmd := exec.Command(helper, "get")
		cmd.Stdin = strings.NewReader("protocol=https\nhost=" + test.host + "\n\n")
		cmd.Env = append(os.Environ(), "CODER_GITHUB_TOKEN=offline-secret")
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s: %v", test.host, err)
		}
		if got := strings.Contains(string(out), "offline-secret"); got != test.wantToken {
			t.Fatalf("%s token presence = %v, output %q", test.host, got, out)
		}
	}
}

func TestReadCommitAuthorshipIgnoresLogOutputEncoding(t *testing.T) {
	repo, _ := publishTestWorkspace(t)
	mustGit(t, repo, "config", "i18n.logOutputEncoding", "UTF-16")
	head := mustGit(t, repo, "rev-parse", "HEAD")
	authorship, err := ReadCommitAuthorship(t.Context(), Workspace{Repository: repo}, head)
	if err != nil {
		t.Fatal(err)
	}
	if authorship.AuthorName != "Coder Test" || authorship.AuthorEmail != "coder@test.invalid" ||
		authorship.CommitterName != "Coder Test" || authorship.CommitterEmail != "coder@test.invalid" {
		t.Fatalf("unexpected authorship %+v", authorship)
	}
}
