package workspace

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// Windows CreateProcess command lines are limited to roughly 32k characters,
// while 100 checkpoints already produce about 37k characters of fetch
// refspecs. Keep each fetch invocation far below that boundary; Linux/macOS
// also benefit from avoiding single very large argv vectors.
const migrationFetchMaxCommandChars = 8192

// CreateMigrationBundle writes a Git bundle containing exactly the requested
// positive revisions. Refs remain fetchable transport anchors, while additional
// commit IDs make unreferenced publication-recovery objects reachable in the
// bundle. When baseCommit is non-empty it is added as a negative prerequisite
// so transport does not copy repository objects already implied by the
// workspace's recorded base. Positive revisions are streamed through rev-list
// --stdin rather than argv so a large but legal checkpoint history cannot hit
// operating-system command-line limits. The command is offline: bundle
// transport is a local Git object operation, never repository-configured hook
// execution or a network fetch.
func CreateMigrationBundle(ctx context.Context, dir, output, baseCommit string, refs []string) error {
	if output == "" || len(refs) == 0 {
		return errors.New("migration bundle requires an output path and at least one ref")
	}
	args := []string{"bundle", "create", output, "--stdin"}
	if baseCommit != "" {
		args = append(args, "^"+baseCommit)
	}
	input := strings.Join(refs, "\n") + "\n"
	_, err := gitOfflineInput(ctx, dir, input, args...)
	if err != nil {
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
