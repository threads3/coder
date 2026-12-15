package workspace

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestMigrationFetchRefBatchesStayWithinWindowsCommandBudget(t *testing.T) {
	refs := make([]string, 0, 540)
	for i := 0; i < 180; i++ {
		base := "refs/worktree/threads3/checkpoints/" + fmt.Sprintf("%024x", i)
		refs = append(refs, base, base+"-index", base+"-meta")
	}
	unsplitChars := 0
	for _, ref := range refs {
		unsplitChars += 2*len(ref) + 2
	}
	if unsplitChars < 32767 {
		t.Fatalf("test fixture no longer reproduces the Windows argv overflow: %d chars", unsplitChars)
	}
	batches, err := migrationFetchRefBatches(refs, migrationFetchMaxCommandChars)
	if err != nil {
		t.Fatal(err)
	}
	if len(batches) < 2 {
		t.Fatalf("Windows-sized refspec set was not split: %d batch", len(batches))
	}
	count := 0
	for _, batch := range batches {
		chars := 512
		for _, ref := range batch {
			chars += 2*len(ref) + 2
		}
		if chars > migrationFetchMaxCommandChars {
			t.Fatalf("batch exceeds command budget: %d chars", chars)
		}
		count += len(batch)
	}
	if count != len(refs) {
		t.Fatalf("batching dropped refs: got %d want %d", count, len(refs))
	}
}

func TestFetchMigrationBundleRefsHandlesWindowsSizedRefSet(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	source := filepath.Join(root, "source")
	target := filepath.Join(root, "target")
	mustGit(t, root, "init", "-q", source)
	if err := os.WriteFile(filepath.Join(source, "sample.txt"), []byte("base\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mustGit(t, source, "add", "sample.txt")
	commit(t, source)
	head := mustGit(t, source, "rev-parse", "HEAD")
	mustGit(t, root, "init", "-q", target)

	refs := make([]string, 0, 540)
	for i := 0; i < 180; i++ {
		base := "refs/worktree/threads3/checkpoints/" + fmt.Sprintf("%024x", i)
		for _, ref := range []string{base, base + "-index", base + "-meta"} {
			mustGit(t, source, "update-ref", ref, head)
			refs = append(refs, ref)
		}
	}
	positiveChars := 0
	for _, ref := range refs {
		positiveChars += len(ref) + 1
	}
	if positiveChars < 32767 {
		t.Fatalf("test fixture no longer reproduces bundle-create argv overflow: %d chars", positiveChars)
	}
	bundle := filepath.Join(root, "migration.bundle")
	if err := CreateMigrationBundle(ctx, source, bundle, "", refs); err != nil {
		t.Fatal(err)
	}
	if err := FetchMigrationBundleRefs(ctx, target, bundle, refs); err != nil {
		t.Fatal(err)
	}
	for _, ref := range []string{refs[0], refs[len(refs)/2], refs[len(refs)-1]} {
		if err := MigrationObjectExists(ctx, target, ref); err != nil {
			t.Fatalf("target missing fetched ref %s: %v", ref, err)
		}
	}
}
