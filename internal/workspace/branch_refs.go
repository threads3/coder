package workspace

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// resolveCheckpointRefs reads the per-worktree refs in one local Git process.
// Match full names exactly: for-each-ref can also return descendants, and
// revision lookup can fall back to a branch named after a missing ref.
// Only direct references to commits are valid checkpoint anchors.
func resolveCheckpointRefs(ctx context.Context, dir string, refs []string) (map[string]string, error) {
	if len(refs) == 0 {
		return nil, errors.New("expected at least one checkpoint ref")
	}
	commits := make(map[string]string, len(refs))
	for _, ref := range refs {
		if !strings.HasPrefix(ref, "refs/worktree/") || strings.ContainsAny(ref, " \t\r\n\x00*?[") {
			return nil, fmt.Errorf("invalid checkpoint ref %q", ref)
		}
		if _, ok := commits[ref]; ok {
			return nil, fmt.Errorf("duplicate checkpoint ref %q", ref)
		}
		commits[ref] = ""
	}
	args := []string{"--no-replace-objects", "for-each-ref", "--format=%(refname) %(objectname) %(objecttype) %(symref)", "--"}
	out, err := gitOffline(ctx, dir, append(args, refs...)...)
	if err != nil {
		return nil, fmt.Errorf("read checkpoint refs: %w", err)
	}
	for line := range strings.SplitSeq(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 3 || fields[2] != "commit" || !validGitObjectID(fields[1]) {
			continue
		}
		if _, ok := commits[fields[0]]; ok {
			commits[fields[0]] = fields[1]
		}
	}
	for _, ref := range refs {
		if commits[ref] == "" {
			return nil, fmt.Errorf("checkpoint ref %q is missing or does not directly name a commit", ref)
		}
	}
	return commits, nil
}

// VerifyCheckpointRefs checks the local checkpoint without changing any refs.
func VerifyCheckpointRefs(ctx context.Context, dir string, refs []string) error {
	_, err := resolveCheckpointRefs(ctx, dir, refs)
	return err
}

// CopyGitRefs copies checkpoint commits between worktrees sharing an object
// database. Resolve all sources before preparing a single ref transaction.
// A conflicting destination must not leave only part of the checkpoint.
func CopyGitRefs(ctx context.Context, sourceDir, targetDir string, refs []string) error {
	commits, err := resolveCheckpointRefs(ctx, sourceDir, refs)
	if err != nil {
		return err
	}
	var input strings.Builder
	for _, ref := range refs {
		// With -z an empty old OID leaves the previous value unconstrained.
		fmt.Fprintf(&input, "update %s\x00%s\x00\x00", ref, commits[ref])
	}
	if _, err := gitOfflineInput(ctx, targetDir, input.String(), "update-ref", "--no-deref", "--stdin", "-z"); err != nil {
		return fmt.Errorf("copy checkpoint refs: %w", err)
	}
	return nil
}
