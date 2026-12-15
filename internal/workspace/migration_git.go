package workspace

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Windows CreateProcess command lines are limited to roughly 32k characters,
// while 100 checkpoints already produce about 37k characters of fetch
// refspecs. Keep each fetch invocation far below that boundary; Linux/macOS
// also benefit from avoiding single very large argv vectors.
const migrationFetchMaxCommandChars = 8192

func validMigrationGitObjectID(id string) bool {
	if len(id) != 40 && len(id) != 64 {
		return false
	}
	_, err := hex.DecodeString(id)
	return err == nil
}

// resolveMigrationBundleObjects resolves every positive revision in one
// cat-file batch. Checkpoint refs and publication commit IDs are generated
// fixed-vocabulary values, but validate whitespace anyway because batch input
// is line oriented and a malformed revision must never be split into two Git
// commands.
func resolveMigrationBundleObjects(ctx context.Context, dir string, revisions []string) ([]string, error) {
	var input strings.Builder
	for _, revision := range revisions {
		if strings.TrimSpace(revision) == "" || strings.ContainsAny(revision, " \t\r\n") {
			return nil, fmt.Errorf("migration bundle revision %q is not a fixed ref or object ID", revision)
		}
		input.WriteString(revision)
		input.WriteString("^{object}\n")
	}
	out, err := gitOfflineInput(ctx, dir, input.String(), "cat-file", "--batch-check")
	if err != nil {
		return nil, fmt.Errorf("resolve migration bundle revisions: %w", err)
	}
	lines := strings.Split(out, "\n")
	if len(lines) != len(revisions) {
		return nil, fmt.Errorf("resolve migration bundle revisions: got %d responses for %d revisions", len(lines), len(revisions))
	}
	objects := make([]string, 0, len(revisions))
	for i, line := range lines {
		fields := strings.Fields(line)
		if len(fields) < 3 || !validMigrationGitObjectID(fields[0]) {
			return nil, fmt.Errorf("migration bundle revision %q did not resolve to a local object", revisions[i])
		}
		objects = append(objects, fields[0])
	}
	return objects, nil
}

// createMigrationBundleStagingRepo builds an isolated bare repository whose
// object database reads the source through Git alternates. The staging repo is
// what makes fixed-argv bundle creation both exact and scalable: original
// checkpoint refs keep their names, unreferenced publication commits receive
// private synthetic refs, and --all selects exactly those staged refs. In
// particular this avoids git-bundle --stdin: Git 2.30 computes prerequisites in
// a child rev-list before setup_revisions, so that child consumes stdin and the
// parent later sees EOF and writes an empty bundle. Cleanup of the staging root
// is the caller's responsibility.
func createMigrationBundleStagingRepo(ctx context.Context, dir string, revisions []string) (string, string, error) {
	commonDir, err := gitOffline(ctx, dir, "rev-parse", "--git-common-dir")
	if err != nil {
		return "", "", fmt.Errorf("locate migration source Git object database: %w", err)
	}
	if !filepath.IsAbs(commonDir) {
		commonDir = filepath.Join(dir, commonDir)
	}
	objectDir, err := filepath.Abs(filepath.Join(filepath.Clean(commonDir), "objects"))
	if err != nil {
		return "", "", fmt.Errorf("resolve migration source Git object database: %w", err)
	}
	if strings.ContainsAny(objectDir, "\r\n") {
		return "", "", errors.New("migration source Git object database path cannot be represented in alternates")
	}
	info, err := os.Stat(objectDir)
	if err != nil {
		return "", "", fmt.Errorf("migration source Git object database is unavailable: %w", err)
	}
	if !info.IsDir() {
		return "", "", errors.New("migration source Git object database path is not a directory")
	}
	format := "sha1"
	if configured, err := gitOffline(ctx, dir, "config", "--get", "extensions.objectformat"); err == nil && configured != "" {
		format = configured
	}
	if format != "sha1" && format != "sha256" {
		return "", "", fmt.Errorf("migration source uses unsupported Git object format %q", format)
	}

	root, err := os.MkdirTemp("", "coder-migration-git-*")
	if err != nil {
		return "", "", err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(root)
		}
	}()
	repo := filepath.Join(root, "repo")
	if _, err := gitOffline(ctx, root, "init", "--bare", "--quiet", "--object-format="+format, repo); err != nil {
		return "", "", fmt.Errorf("initialize migration bundle staging repository: %w", err)
	}
	alternates := filepath.Join(repo, "objects", "info", "alternates")
	if err := os.MkdirAll(filepath.Dir(alternates), 0o700); err != nil {
		return "", "", err
	}
	if err := os.WriteFile(alternates, []byte(filepath.ToSlash(objectDir)+"\n"), 0o600); err != nil {
		return "", "", fmt.Errorf("write migration bundle object alternates: %w", err)
	}

	objects, err := resolveMigrationBundleObjects(ctx, dir, revisions)
	if err != nil {
		return "", "", err
	}
	var input strings.Builder
	input.WriteString("start\n")
	for i, revision := range revisions {
		name := revision
		if !strings.HasPrefix(name, "refs/") {
			name = fmt.Sprintf("refs/threads3-migration-export/objects/%06d", i)
		}
		if strings.ContainsAny(name, " \t\r\n") {
			return "", "", fmt.Errorf("migration bundle staging ref %q is invalid", name)
		}
		input.WriteString("update ")
		input.WriteString(name)
		input.WriteByte(' ')
		input.WriteString(objects[i])
		input.WriteByte('\n')
	}
	input.WriteString("commit\n")
	if _, err := gitOfflineInput(ctx, repo, input.String(), "update-ref", "--stdin"); err != nil {
		return "", "", fmt.Errorf("stage migration bundle refs: %w", err)
	}
	cleanup = false
	return repo, root, nil
}

// CreateMigrationBundle writes a Git bundle containing exactly the requested
// positive revisions. Refs remain fetchable transport anchors, while additional
// commit IDs make unreferenced publication-recovery objects reachable in the
// bundle. When baseCommit is non-empty it is added as a negative prerequisite
// so transport does not copy repository objects already implied by the
// workspace's recorded base. Positive revisions are staged in an isolated bare
// repository and selected with --all rather than passed as one argv element
// each, so a large but legal checkpoint history cannot hit operating-system
// command-line limits and older Git versions do not hit the bundle --stdin
// ordering bug. The command is offline: bundle transport is a local Git object
// operation, never repository-configured hook execution or a network fetch.
func CreateMigrationBundle(ctx context.Context, dir, output, baseCommit string, refs []string) error {
	if output == "" || len(refs) == 0 {
		return errors.New("migration bundle requires an output path and at least one ref")
	}
	stagingRepo, stagingRoot, err := createMigrationBundleStagingRepo(ctx, dir, refs)
	if err != nil {
		return err
	}
	defer os.RemoveAll(stagingRoot)
	args := []string{"bundle", "create", output, "--all"}
	if baseCommit != "" {
		args = append(args, "^"+baseCommit)
	}
	if _, err := gitOffline(ctx, stagingRepo, args...); err != nil {
		return fmt.Errorf("create migration checkpoint bundle: %w", err)
	}
	return nil
}

// migrationFetchRefBatches groups exact refspecs under a conservative argv
// character budget. maxChars is counted for the mutable part of the migration
// fetch command with 512 characters reserved for the executable, fixed flags,
// bundle path, separators and platform overhead. Individual oversized refs are
// rejected rather than silently reordered or truncated.
func migrationFetchRefBatches(refs []string, maxChars int) ([][]string, error) {
	const fixedOverhead = 512
	if maxChars <= fixedOverhead {
		return nil, errors.New("migration fetch command budget is too small")
	}
	var batches [][]string
	current := make([]string, 0, 32)
	currentChars := fixedOverhead
	flush := func() {
		if len(current) == 0 {
			return
		}
		batches = append(batches, append([]string(nil), current...))
		current = current[:0]
		currentChars = fixedOverhead
	}
	for _, ref := range refs {
		// The ref is passed once as source and once as destination, plus ':' and
		// one argv separator/NUL. Migration refs are ASCII, so bytes and command
		// characters are equivalent for this conservative estimate.
		chars := 2*len(ref) + 2
		if fixedOverhead+chars > maxChars {
			return nil, fmt.Errorf("migration Git ref %q alone exceeds fetch command budget", ref)
		}
		if currentChars+chars > maxChars {
			flush()
		}
		current = append(current, ref)
		currentChars += chars
	}
	flush()
	return batches, nil
}

// FetchMigrationBundleRefs imports exactly refs from bundle into the target
// repository. Batching is not an atomicity contract: import validates every
// required ref after the complete sequence and before destructive undo, while a
// failed or retried batch sequence only leaves content-addressed Git objects.
// Bundle transport uses file-only Git protocol configuration from gitOffline;
// even though the SQL artifact is digest-verified, Git must never interpret its
// contents as permission to contact a network remote.
func FetchMigrationBundleRefs(ctx context.Context, dir, bundle string, refs []string) error {
	if bundle == "" || len(refs) == 0 {
		return errors.New("migration bundle import requires a bundle path and refs")
	}
	batches, err := migrationFetchRefBatches(refs, migrationFetchMaxCommandChars)
	if err != nil {
		return err
	}
	for _, batch := range batches {
		args := []string{"fetch", "--no-tags", bundle}
		for _, ref := range batch {
			// Without a destination half git may only record FETCH_HEAD. The exact
			// namespace is the migration contract, so write each source ref to the
			// same per-worktree destination explicitly.
			args = append(args, ref+":"+ref)
		}
		if _, err := gitOffline(ctx, dir, args...); err != nil {
			return fmt.Errorf("fetch migration checkpoint bundle: %w", err)
		}
	}
	return nil
}

// MigrationObjectExists verifies that one revision expression resolves in the
// target object database. It is used to reject underspecified bundles before
// destructive restore, rather than discovering a missing checkpoint parent only
// after files have been rolled back.
func MigrationObjectExists(ctx context.Context, dir, rev string) error {
	if strings.TrimSpace(rev) == "" {
		return errors.New("migration object revision is empty")
	}
	_, err := gitOffline(ctx, dir, "cat-file", "-e", rev+"^{object}")
	return err
}

// CopyGitRefs copies exact fixed Git refs between two worktrees that share an
// object database. It is used for local branch creation: checkpoint refs are
// per-workspace recovery anchors, while their commit objects already live in
// the common repository. The function deliberately does not rewrite refs or
// fetch anything; a missing object/ref fails closed.
func CopyGitRefs(ctx context.Context, sourceDir, targetDir string, refs []string) error {
	if len(refs) == 0 {
		return errors.New("copy Git refs requires at least one ref")
	}
	for _, ref := range refs {
		if strings.TrimSpace(ref) == "" || strings.ContainsAny(ref, " \t\r\n") {
			return fmt.Errorf("invalid Git ref %q", ref)
		}
		commit, err := gitOffline(ctx, sourceDir, "rev-parse", "--verify", ref+"^{commit}")
		if err != nil {
			return fmt.Errorf("resolve Git ref %s: %w", ref, err)
		}
		if _, err := gitOffline(ctx, targetDir, "update-ref", ref, commit); err != nil {
			return fmt.Errorf("copy Git ref %s: %w", ref, err)
		}
	}
	return nil
}
