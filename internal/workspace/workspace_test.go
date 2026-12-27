package workspace

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/threads3/threads3/log"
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

func TestPreparePreservesConfiguredSubmoduleGitDir(t *testing.T) {
	root := t.TempDir()
	commands, err := git(t.Context(), root, "help", "-c")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(commands, "init.defaultSubmodulePathConfig") {
		t.Skip("Git does not support the submodulePathConfig extension")
	}
	repo, child := filepath.Join(root, "parent"), filepath.Join(root, "child")
	mustGit(t, root, "-c", "init.defaultSubmodulePathConfig=true", "init", "-q", repo)
	mustGit(t, root, "init", "-q", child)
	write := func(path, content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join(child, "sample.txt"), "committed")
	mustGit(t, child, "add", "sample.txt")
	commit(t, child)
	mustGit(t, repo, "-c", "protocol.file.allow=always", "submodule", "add", "--name", "child", child, "deps/child")
	commit(t, repo)
	src := filepath.Join(repo, "deps", "child")
	gitdir := mustGit(t, src, "rev-parse", "--absolute-git-dir")
	mustGit(t, repo, "config", "submodule.child.gitdir", gitdir)
	write(filepath.Join(src, "sample.txt"), "staged")
	mustGit(t, src, "add", "sample.txt")
	write(filepath.Join(src, "sample.txt"), "unstaged")
	wantWorktree := mustGit(t, src, "rev-parse", "--show-toplevel")

	w, err := Prepare(t.Context(), repo, filepath.Join(root, "state"), false)
	if err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(w.Path, "deps", "child")
	if got := mustGit(t, dst, "rev-parse", "--absolute-git-dir"); got == gitdir {
		t.Errorf("task submodule shares the source Git directory %q", gitdir)
	}
	if got := mustGit(t, src, "rev-parse", "--show-toplevel"); got != wantWorktree {
		t.Errorf("source worktree = %q, want %q", got, wantWorktree)
	}
	if got, err := git(t.Context(), src, "show", ":sample.txt"); err != nil || got != "staged" {
		t.Errorf("source index content = %q (%v), want staged", got, err)
	}
	for path, want := range map[string]string{
		filepath.Join(src, "sample.txt"): "unstaged",
		filepath.Join(dst, "sample.txt"): "committed",
	} {
		got, err := os.ReadFile(path)
		if err != nil || string(got) != want {
			t.Errorf("read %s: got %q (%v), want %q", path, got, err, want)
		}
	}
}

func TestPrepareHydratesPartialClone(t *testing.T) {
	root := t.TempDir()
	origin, repo := filepath.Join(root, "origin"), filepath.Join(root, "partial")
	mustGit(t, root, "init", "-q", origin)
	mustGit(t, origin, "config", "uploadpack.allowFilter", "true")
	const content = "a blob available only from the promisor remote"
	if err := os.WriteFile(filepath.Join(origin, "sample.txt"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	mustGit(t, origin, "add", "sample.txt")
	commit(t, origin)
	remote := (&url.URL{Scheme: "file", Path: "/" + strings.TrimPrefix(filepath.ToSlash(origin), "/")}).String()
	mustGit(t, root, "-c", "protocol.file.allow=always", "clone", "--filter=blob:none", "--no-checkout", remote, repo)
	if objects := mustGit(t, repo, "rev-list", "--objects", "--missing=print", "HEAD"); !strings.Contains(objects, "\n?") {
		t.Fatal("fixture already has the blob; cannot exercise lazy fetching")
	}

	w, err := Prepare(t.Context(), repo, filepath.Join(root, "state"), false)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(w.Path, "sample.txt"))
	if err != nil || string(got) != content {
		t.Errorf("read task file: got %q (%v), want %q", got, err, content)
	}
}

func mustGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := git(t.Context(), dir, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func commit(t *testing.T, dir string) {
	t.Helper()
	mustGit(t, dir, "-c", "user.name=Coder Test", "-c", "user.email=coder@test.invalid", "-c", "commit.gpgsign=false", "commit", "-qm", "fixture")
}

func TestRecordRejectsUnknownSessionBackend(t *testing.T) {
	state := t.TempDir()
	id := "task-backend"
	task, err := taskPath(state, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(task, 0o700); err != nil {
		t.Fatal(err)
	}
	w := Workspace{
		ID: id, Path: filepath.Join(task, "worktree"), Repository: t.TempDir(), Base: "base",
		SessionBackend: "future-backend",
	}
	if err := w.Save(state); err != nil {
		t.Fatal(err)
	}
	if _, err := record(state, id); err == nil || !strings.Contains(err.Error(), "invalid task workspace record") {
		t.Fatalf("record error = %v", err)
	}
}

func TestRecordRejectsUnknownSessionStoreBackend(t *testing.T) {
	state := t.TempDir()
	id := "task-storebackend"
	task, err := taskPath(state, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(task, 0o700); err != nil {
		t.Fatal(err)
	}
	w := Workspace{
		ID: id, Path: filepath.Join(task, "worktree"), Repository: t.TempDir(), Base: "base",
		SessionBackend: SessionBackendSharedSQL, SessionStoreBackend: "future-store",
	}
	if err := w.Save(state); err != nil {
		t.Fatal(err)
	}
	if _, err := record(state, id); err == nil || !strings.Contains(err.Error(), "invalid task workspace record") {
		t.Fatalf("record error = %v", err)
	}
}

func TestProvisioningLockDuringHeaderPublication(t *testing.T) {
	state := t.TempDir()
	key := "intake" + strings.Repeat("a", 32)
	owner, err := LockProvisioningCache(t.Context(), state, key)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = owner() }()

	// Reproduce the gap between creating a generation and writing its first
	// line. The creator already holds the file lock throughout that window.
	files, err := filepath.Glob(filepath.Join(state, "task-locks", "*", "*.jsonl"))
	if err != nil || len(files) != 1 {
		t.Fatalf("lock generation: %v, %v", files, err)
	}
	if err := os.Truncate(files[0], 0); err != nil {
		t.Fatal(err)
	}
	if other, err := LockProvisioningCache(t.Context(), state, key); !LockInUse(err) {
		if other != nil {
			_ = other()
		}
		t.Fatalf("expected contention while the creator holds the lock, got %v", err)
	}
	if err := owner(); err != nil {
		t.Fatal(err)
	}
	// An abandoned generation with no writer is still real corruption.
	if other, err := LockProvisioningCache(t.Context(), state, key); !errors.Is(err, log.ErrCorrupt) {
		if other != nil {
			_ = other()
		}
		t.Fatalf("expected corruption after the creator left, got %v", err)
	}
}

func TestInPlaceTasksShareCheckoutLock(t *testing.T) {
	repo, state := t.TempDir(), t.TempDir()
	mustGit(t, repo, "init", "-q")
	if err := os.WriteFile(filepath.Join(repo, "sample.txt"), []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "sample.txt")
	commit(t, repo)
	first, err := Prepare(t.Context(), repo, state, true)
	if err != nil {
		t.Fatal(err)
	}
	second, err := Prepare(t.Context(), repo, state, true)
	if err != nil {
		t.Fatal(err)
	}
	unlock, err := Lock(t.Context(), state, first.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if _, err := Lock(t.Context(), state, second.ID); !errors.Is(err, log.ErrAlreadyOwned) {
		t.Fatalf("second in-place lock err = %v", err)
	}
}

func TestRecordRejectsInvalidSessionStoreEndpoint(t *testing.T) {
	for _, tc := range []struct {
		name     string
		backend  string
		endpoint string
	}{
		{name: "sqlite marker", backend: "sqlite", endpoint: `["sqlite"]`},
		{name: "oversized malformed marker", backend: "postgres", endpoint: strings.Repeat("x", 513)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := t.TempDir()
			id := "task-storeendpoint"
			task, err := taskPath(state, id)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(task, 0o700); err != nil {
				t.Fatal(err)
			}
			w := Workspace{
				ID: id, Path: filepath.Join(task, "worktree"), Repository: t.TempDir(), Base: "base",
				SessionBackend: SessionBackendSharedSQL, SessionStoreBackend: tc.backend, SessionStoreEndpoint: tc.endpoint,
			}
			if err := w.Save(state); err != nil {
				t.Fatal(err)
			}
			if _, err := record(state, id); err == nil || !strings.Contains(err.Error(), "invalid task workspace record") {
				t.Fatalf("record error = %v", err)
			}
		})
	}
}

func TestRecordAcceptsLongValidSessionStoreEndpoint(t *testing.T) {
	state := t.TempDir()
	id := "task-longendpoint"
	task, err := taskPath(state, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(task, 0o700); err != nil {
		t.Fatal(err)
	}
	// Multi-host PostgreSQL endpoints are legitimate operator infrastructure and
	// can exceed the original arbitrary 512-byte record ceiling. Validation must
	// reject malformed corruption without stranding a valid endpoint merely for
	// describing several failover targets.
	endpoint := `["postgres","` + strings.Repeat("x", 600) + `"]`
	w := Workspace{
		ID: id, Path: filepath.Join(task, "worktree"), Repository: t.TempDir(), Base: "base",
		SessionBackend: SessionBackendSharedSQL, SessionStoreBackend: "postgres", SessionStoreEndpoint: endpoint,
	}
	if err := w.Save(state); err != nil {
		t.Fatal(err)
	}
	got, err := record(state, id)
	if err != nil {
		t.Fatalf("valid long endpoint rejected: %v", err)
	}
	if got.SessionStoreEndpoint != endpoint {
		t.Fatalf("endpoint round trip mismatch: %q vs %q", got.SessionStoreEndpoint, endpoint)
	}
}

func TestUpdateMergesConcurrentIndependentRecordFields(t *testing.T) {
	state := t.TempDir()
	id := "task-updatemerge"
	task, err := taskPath(state, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(task, 0o700); err != nil {
		t.Fatal(err)
	}
	w := Workspace{ID: id, Path: filepath.Join(task, "worktree"), Repository: t.TempDir(), Base: "base", ApprovalMode: "ask"}
	if err := w.Save(state); err != nil {
		t.Fatal(err)
	}
	// Permission and publication metadata are independent operator-produced
	// fields. If either writer serializes its stale whole-record snapshot, one
	// of these fields disappears; the correct contract is a fresh merge under
	// the record mutex regardless of goroutine ordering.
	start := make(chan struct{})
	errs := make(chan error, 2)
	go func() {
		<-start
		_, err := Update(t.Context(), state, id, func(next *Workspace) error {
			next.ApprovalMode = "auto"
			return nil
		})
		errs <- err
	}()
	go func() {
		<-start
		_, err := Update(t.Context(), state, id, func(next *Workspace) error {
			next.PublishedURL = "https://github.com/owner/repo/pull/1"
			return nil
		})
		errs <- err
	}()
	close(start)
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	got, err := record(state, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.ApprovalMode != "auto" || got.PublishedURL == "" {
		t.Fatalf("concurrent update lost metadata: %+v", got)
	}
}

func TestUpdateRejectsInvalidMutationWithoutWriting(t *testing.T) {
	state := t.TempDir()
	id := "task-updateinvalid"
	task, err := taskPath(state, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(task, 0o700); err != nil {
		t.Fatal(err)
	}
	w := Workspace{ID: id, Path: filepath.Join(task, "worktree"), Repository: t.TempDir(), Base: "base", ApprovalMode: "ask"}
	if err := w.Save(state); err != nil {
		t.Fatal(err)
	}
	if _, err := Update(t.Context(), state, id, func(next *Workspace) error {
		next.Thread = "../invalid"
		return nil
	}); err == nil || !strings.Contains(err.Error(), "invalid task workspace record") {
		t.Fatalf("invalid update error = %v", err)
	}
	got, err := record(state, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Thread != "" {
		t.Fatalf("invalid mutation was written: %+v", got)
	}
}

func TestCleanupWaitsForRecordMutation(t *testing.T) {
	state := t.TempDir()
	repo := filepath.Join(t.TempDir(), "repo")
	mustGit(t, t.TempDir(), "init", "-q", repo)
	if err := os.WriteFile(filepath.Join(repo, "sample.txt"), []byte("sample"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "sample.txt")
	commit(t, repo)
	w := Workspace{ID: "task-cleanupupdate", Repository: repo, Path: repo, Base: mustGit(t, repo, "rev-parse", "HEAD"), InPlace: true, ApprovalMode: "ask"}
	if err := os.MkdirAll(filepath.Join(state, "tasks", w.ID), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := w.Save(state); err != nil {
		t.Fatal(err)
	}

	mutationStarted := make(chan struct{})
	allowMutation := make(chan struct{})
	updateDone := make(chan error, 1)
	go func() {
		_, err := Update(t.Context(), state, w.ID, func(next *Workspace) error {
			close(mutationStarted)
			<-allowMutation
			next.ApprovalMode = "auto"
			return nil
		})
		updateDone <- err
	}()
	<-mutationStarted

	cleanupDone := make(chan error, 1)
	go func() {
		cleanupDone <- CleanupWithHook(t.Context(), state, w.ID, nil)
	}()
	select {
	case err := <-cleanupDone:
		close(allowMutation)
		t.Fatalf("cleanup deleted the record while Update held its mutation critical section: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(allowMutation)
	if err := <-updateDone; err != nil {
		t.Fatalf("update blocked by cleanup: %v", err)
	}
	if err := <-cleanupDone; err != nil {
		t.Fatalf("cleanup after update: %v", err)
	}
	if _, err := os.Stat(filepath.Join(state, "tasks", w.ID, "workspace.json")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("workspace record after cleanup/update serialization: %v", err)
	}
}

func TestCleanupWithHookRunsAfterValidationAndBlocksDeletion(t *testing.T) {
	state := t.TempDir()
	repo := filepath.Join(t.TempDir(), "repo")
	mustGit(t, t.TempDir(), "init", "-q", repo)
	if err := os.WriteFile(filepath.Join(repo, "sample.txt"), []byte("sample"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "sample.txt")
	commit(t, repo)
	w := Workspace{ID: "task-cleanuphook", Repository: repo, Path: repo, Base: mustGit(t, repo, "rev-parse", "HEAD"), InPlace: true}
	if err := os.MkdirAll(filepath.Join(state, "tasks", w.ID), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := w.Save(state); err != nil {
		t.Fatal(err)
	}
	recordPath := filepath.Join(state, "tasks", w.ID, "workspace.json")
	hookErr := errors.New("retirement unavailable")
	called := 0
	if err := CleanupWithHook(t.Context(), state, w.ID, func(context.Context) error {
		called++
		return hookErr
	}); !errors.Is(err, hookErr) {
		t.Fatalf("cleanup hook error %v", err)
	}
	if called != 1 {
		t.Fatalf("cleanup hook called %d times", called)
	}
	if _, err := os.Stat(recordPath); err != nil {
		t.Fatalf("failed retirement still removed workspace record: %v", err)
	}
	if err := CleanupWithHook(t.Context(), state, w.ID, func(context.Context) error {
		called++
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if called != 2 {
		t.Fatalf("successful cleanup hook calls = %d", called)
	}
	if _, err := os.Stat(recordPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("workspace record after cleanup: %v", err)
	}
}

func TestPrepareBranchFailureCleansUnpublishedWorktree(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	mustGit(t, root, "init", "-q", repo)
	if err := os.WriteFile(filepath.Join(repo, "sample.txt"), []byte("base"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustGit(t, repo, "add", "sample.txt")
	commit(t, repo)
	state := filepath.Join(root, "state")
	source, err := Prepare(t.Context(), repo, state, false)
	if err != nil {
		t.Fatal(err)
	}
	branchID, err := GenerateTaskID()
	if err != nil {
		t.Fatal(err)
	}
	branchThread := "local/operator/" + branchID
	_, err = PrepareBranch(t.Context(), state, source, branchID, branchThread, func(context.Context, string, *Workspace) error {
		return errors.New("injected materialization failure")
	})
	if err == nil || !strings.Contains(err.Error(), "injected materialization failure") {
		t.Fatalf("PrepareBranch err=%v", err)
	}
	if _, statErr := os.Stat(filepath.Join(state, "tasks", branchID)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("failed branch left task directory stat=%v", statErr)
	}
	worktrees := mustGit(t, repo, "worktree", "list", "--porcelain")
	if strings.Contains(worktrees, branchID) {
		t.Fatalf("failed branch left registered worktree:\n%s", worktrees)
	}
}

func TestCleanupProvisionSourcePreservesSavedBranch(t *testing.T) {
	state := t.TempDir()
	id := "task-cleanupbranch"
	source, err := ProvisionSourceRepositoryPath(state, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := InitializeEmptyRepository(t.Context(), source); err != nil {
		t.Fatal(err)
	}
	w, err := PrepareWithID(t.Context(), source, state, false, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(w.Path, "saved.txt"), []byte("saved work"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustGit(t, w.Path, "checkout", "-q", "-b", "saved-work")
	mustGit(t, w.Path, "add", "saved.txt")
	commit(t, w.Path)
	mustGit(t, w.Path, "checkout", "-q", "--detach", w.Base)

	hookCalls := 0
	if err := CleanupWithHook(t.Context(), state, id, func(context.Context) error {
		hookCalls++
		return nil
	}); err == nil {
		t.Fatal("cleanup succeeded while the provision repository held a saved branch")
	}
	if hookCalls != 0 {
		t.Fatalf("cleanup retirement hook ran %d times before preserved-ref validation failed", hookCalls)
	}
	if !IsGitWorktree(t.Context(), source) {
		t.Fatal("cleanup deleted the provision source repository despite the saved branch")
	}
	if got := mustGit(t, source, "rev-parse", "refs/heads/saved-work"); got == w.Base {
		t.Fatalf("saved branch still points at base %q", got)
	}

	mustGit(t, source, "branch", "-D", "saved-work")
	if err := Cleanup(t.Context(), state, id); err != nil {
		t.Fatalf("cleanup after dropping saved branch: %v", err)
	}
	if _, err := os.Stat(source); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("provision source after clean cleanup: %v", err)
	}
}

func TestCleanupDetectsBranchCreatedDuringRetirement(t *testing.T) {
	state := t.TempDir()
	id := "task-latebranch"
	source, err := ProvisionSourceRepositoryPath(state, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := InitializeEmptyRepository(t.Context(), source); err != nil {
		t.Fatal(err)
	}
	w, err := PrepareWithID(t.Context(), source, state, false, id)
	if err != nil {
		t.Fatal(err)
	}
	retire := func(context.Context) error {
		if err := os.WriteFile(filepath.Join(w.Path, "late.txt"), []byte("created during retirement"), 0o600); err != nil {
			return err
		}
		mustGit(t, w.Path, "checkout", "-q", "-b", "late-work")
		mustGit(t, w.Path, "add", "late.txt")
		commit(t, w.Path)
		mustGit(t, w.Path, "checkout", "-q", "--detach", w.Base)
		return nil
	}
	if err := CleanupWithHook(t.Context(), state, id, retire); err == nil {
		t.Fatal("cleanup deleted a branch created while retirement was in progress")
	}
	if !IsGitWorktree(t.Context(), source) {
		t.Fatal("cleanup deleted the provision source repository despite the late saved branch")
	}
	if got := mustGit(t, source, "rev-parse", "refs/heads/late-work"); got == w.Base {
		t.Fatalf("late branch still points at base %q", got)
	}
	mustGit(t, source, "branch", "-D", "late-work")
	if err := Cleanup(t.Context(), state, id); err != nil {
		t.Fatalf("cleanup after dropping late branch: %v", err)
	}
}

func TestCleanupSharedProvisionSourcePreservesSavedBranch(t *testing.T) {
	state := t.TempDir()
	ownerID := "task-cacheowner"
	dependentID := "task-cachedependent"
	source, err := ProvisionSourceRepositoryPath(state, ownerID)
	if err != nil {
		t.Fatal(err)
	}
	if err := InitializeEmptyRepository(t.Context(), source); err != nil {
		t.Fatal(err)
	}
	owner, err := PrepareWithID(t.Context(), source, state, false, ownerID)
	if err != nil {
		t.Fatal(err)
	}
	dependent, err := PrepareWithID(t.Context(), source, state, false, dependentID)
	if err != nil {
		t.Fatal(err)
	}
	if err := Cleanup(t.Context(), state, owner.ID); err != nil {
		t.Fatalf("owner cleanup while dependent worktree remains: %v", err)
	}

	if err := os.WriteFile(filepath.Join(dependent.Path, "saved.txt"), []byte("saved work"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustGit(t, dependent.Path, "checkout", "-q", "-b", "saved-work")
	mustGit(t, dependent.Path, "add", "saved.txt")
	commit(t, dependent.Path)
	mustGit(t, dependent.Path, "checkout", "-q", "--detach", dependent.Base)
	if err := Cleanup(t.Context(), state, dependent.ID); err == nil {
		t.Fatal("last dependent cleanup succeeded while the shared provision repository held a saved branch")
	}
	if !IsGitWorktree(t.Context(), source) {
		t.Fatal("dependent cleanup deleted the shared provision source despite the saved branch")
	}
	mustGit(t, source, "branch", "-D", "saved-work")
	if err := Cleanup(t.Context(), state, dependent.ID); err != nil {
		t.Fatalf("dependent cleanup after dropping saved branch: %v", err)
	}
	if _, err := os.Stat(source); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("shared provision source after final cleanup: %v", err)
	}
}

func TestInitializeEmptyRepositoryIgnoresInheritedSigningConfig(t *testing.T) {
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "commit.gpgsign")
	t.Setenv("GIT_CONFIG_VALUE_0", "true")
	path := filepath.Join(t.TempDir(), "signed-empty-source")
	if err := InitializeEmptyRepository(t.Context(), path); err != nil {
		t.Fatal(err)
	}
	if _, err := RepositoryHead(t.Context(), path); err != nil {
		t.Fatal(err)
	}
}

func TestInitializeEmptyRepository(t *testing.T) {
	path := filepath.Join(t.TempDir(), "empty-source")
	if err := InitializeEmptyRepository(t.Context(), path); err != nil {
		t.Fatal(err)
	}
	if !IsGitWorktree(t.Context(), path) {
		t.Fatalf("%q is not a non-bare Git worktree", path)
	}
	head, err := RepositoryHead(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	if len(head) != 40 {
		t.Fatalf("empty repository head %q", head)
	}
	state := t.TempDir()
	item, err := Prepare(t.Context(), path, state, false)
	if err != nil {
		t.Fatal(err)
	}
	if item.Base != head || item.Repository != path || item.Path == path {
		t.Fatalf("prepared empty workspace %+v head %q", item, head)
	}
	if err := InitializeEmptyRepository(t.Context(), path); err == nil {
		t.Fatal("initializing over an existing repository unexpectedly succeeded")
	}
}

func TestOpenChecksBothCheckoutPaths(t *testing.T) {
	repo, _ := createPatchSourceRepo(t)
	state := t.TempDir()
	w, err := Prepare(t.Context(), repo, state, false)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Open(t.Context(), state, w.ID)
	if err != nil || got.GitCommonDir != w.GitCommonDir || got.Path != w.Path {
		t.Fatalf("open linked task: %+v, %v", got, err)
	}
	// The same absolute worktree path now belongs to a different repository.
	if err := os.Rename(w.Path, w.Path+".previous"); err != nil {
		t.Fatal(err)
	}
	runPatchGitTest(t, "", "init", "-q", w.Path)
	if _, err := Open(t.Context(), state, w.ID); err == nil || !strings.Contains(err.Error(), "metadata") {
		t.Fatalf("accepted replacement repository or wrong error: %v", err)
	}
}

func TestOpenInPlaceWithLineBreakInPath(t *testing.T) {
	parent, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(parent, "two\nlines with spaces")
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Skipf("cannot create a directory containing a newline: %v", err)
	}
	runPatchGitTest(t, path, "init", "-q")
	runPatchGitTest(t, path, "-c", "user.name=test", "-c", "user.email=test@example.invalid", "commit", "-qm", "initial", "--allow-empty")
	state := t.TempDir()
	w, err := Prepare(t.Context(), path, state, true)
	if err != nil {
		t.Fatal(err)
	}
	got, err := Open(t.Context(), state, w.ID)
	if err != nil || got.GitCommonDir != filepath.Join(path, ".git") || got.Path != path {
		t.Fatalf("open in place: %+v, %v", got, err)
	}
}

func TestReviewedBranchPinsCommitWithoutWorkingCopy(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	repo, state := filepath.Join(root, "repo"), filepath.Join(root, "state")
	mustGit(t, root, "init", "-q", "-b", "main", repo)
	path := filepath.Join(repo, "source")
	write := func(text string) {
		if err := os.WriteFile(path, []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("base")
	mustGit(t, repo, "add", "source")
	commit(t, repo)
	mustGit(t, repo, "branch", "release/a")
	ctx := t.Context()
	branch, head, err := InspectBranch(ctx, repo, "")
	if err != nil || branch != "main" || head == "" {
		t.Fatalf("head %q %q: %v", branch, head, err)
	}
	// A child checkout can lose its .git metadata between selection and
	// launch. Even if the parent has the same HEAD, its scope is different.
	child := filepath.Join(repo, "child")
	mustGit(t, repo, "clone", "-q", "--local", repo, child)
	if _, got, err := InspectBranch(ctx, child, ""); err != nil || got != head {
		t.Fatalf("nested checkout: %s, %v", got, err)
	}
	if err := os.Rename(filepath.Join(child, ".git"), filepath.Join(root, "moved-metadata")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := InspectBranch(ctx, child, ""); !errors.Is(err, ErrProjectSubfolder) {
		t.Fatalf("review used the parent repository: %v", err)
	}
	if _, err := PrepareReviewed(ctx, child, state, "task-child", "", head); !errors.Is(err, ErrProjectSubfolder) {
		t.Fatalf("parent with the same commit accepted: %v", err)
	}
	if _, err := os.Stat(filepath.Join(state, "tasks", "task-child")); !os.IsNotExist(err) {
		t.Error("subfolder review created a workspace")
	}
	if got, err := RepositoryRoot(ctx, child); err != nil || got != repo {
		t.Fatalf("CLI root discovery changed: %q, %v", got, err)
	}
	if _, got, err := InspectBranch(ctx, repo+string(filepath.Separator), ""); err != nil || got != head {
		t.Fatalf("root alias: %s, %v", got, err)
	}
	for _, ref := range []string{"--help", "main~1", "main^{}", "../other", "refs/heads/main", "hidden", "bad\x00key"} {
		if _, _, err := InspectBranch(ctx, repo, ref); err == nil {
			t.Errorf("accepted ref %q", ref)
		}
	}
	write("moved")
	mustGit(t, repo, "add", "source")
	commit(t, repo)
	write("uncommitted")
	if _, err := PrepareReviewed(ctx, repo, state, "task-older", "", head); !errors.Is(err, ErrBaseChanged) {
		t.Fatalf("stale review: %v", err)
	}
	if _, err := os.Stat(filepath.Join(state, "tasks", "task-older")); !os.IsNotExist(err) {
		t.Error("stale review created a workspace")
	}
	branch, base, err := InspectBranch(ctx, repo, "release/a")
	if err != nil || branch != "release/a" || base != head {
		t.Fatalf("branch %s %s: %v", branch, base, err)
	}
	item, err := PrepareReviewed(ctx, repo, state, "task-ready", branch, head)
	if err != nil || item.Base != head || item.InPlace {
		t.Fatalf("reviewed task: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(item.Path, "source"))
	if err != nil || string(data) != "base" {
		t.Fatalf("worktree %q: %v", data, err)
	}
	if data, err = os.ReadFile(path); err != nil || string(data) != "uncommitted" {
		t.Fatal("host checkout changed")
	}
}
