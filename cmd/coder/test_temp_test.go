package main

import (
	"os"
	"testing"
	"time"
)

// coderTestRoot returns temporary test state whose cleanup tolerates the small
// SQLite WAL finalization window exposed by the race-enabled full suite:
// zero-length wal/shm entries have been observed for a few milliseconds after
// service Close returns, while the exact driver-internal ordering is not a
// product contract. Go's one-shot t.TempDir removal reports that transient
// state as "directory not empty". Service state can appear in most cmd tests,
// so use this helper uniformly rather than fixing one flaky test at a time.
// Retry only filesystem removal and still fail if the directory does not become
// removable promptly, so a real leaked writer cannot be hidden indefinitely.
func coderTestRoot(t *testing.T) string {
	t.Helper()
	root, err := os.MkdirTemp("", "coder-test-root-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		deadline := time.Now().Add(2 * time.Second)
		for {
			err := os.RemoveAll(root)
			if err == nil {
				return
			}
			if time.Now().After(deadline) {
				t.Errorf("remove coder test root: %v", err)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
	return root
}
