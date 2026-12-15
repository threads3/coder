package workspace

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// CreateMigrationBundle writes a Git bundle containing exactly the requested
// positive revisions. Refs remain fetchable transport anchors, while additional
// commit IDs make unreferenced publication-recovery objects reachable in the
// bundle. When baseCommit is non-empty it is added as a negative prerequisite
// so transport does not copy repository objects already implied by the
// workspace's recorded base. The command is fixed-argv and offline: bundle transport is a
// local Git object operation, never repository-configured hook execution or a
// network fetch.
func CreateMigrationBundle(ctx context.Context, dir, output, baseCommit string, refs []string) error {
	if output == "" || len(refs) == 0 {
		return errors.New("migration bundle requires an output path and at least one ref")
	}
	args := []string{"bundle", "create", output}
	args = append(args, refs...)
	if baseCommit != "" {
		args = append(args, "^"+baseCommit)
	}
	_, err := gitOffline(ctx, dir, args...)
	if err != nil {
		return fmt.Errorf("create migration checkpoint bundle: %w", err)
	}
	return nil
}

// FetchMigrationBundleRefs imports exactly refs from bundle into the target
// repository. Bundle transport uses file-only Git protocol configuration from
// gitOffline; even though the SQL artifact is digest-verified, Git must never
// interpret its contents as permission to contact a network remote.
func FetchMigrationBundleRefs(ctx context.Context, dir, bundle string, refs []string) error {
	if bundle == "" || len(refs) == 0 {
		return errors.New("migration bundle import requires a bundle path and refs")
	}
	args := []string{"fetch", "--no-tags", bundle}
	for _, ref := range refs {
		// Without a destination half git may only record FETCH_HEAD. The exact
		// namespace is the migration contract, so write each source ref to the
		// same per-worktree destination explicitly.
		args = append(args, ref+":"+ref)
	}
	_, err := gitOffline(ctx, dir, args...)
	if err != nil {
		return fmt.Errorf("fetch migration checkpoint bundle: %w", err)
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
