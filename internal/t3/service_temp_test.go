package t3

import (
	"os"
	"testing"
	"time"
)

// serviceTestRoot returns temporary state whose cleanup tolerates the small
// SQLite connection-drain window exposed by race-enabled service tests: WAL
// and SHM entries have been observed briefly after Service.Close returns when
// x/serve still has an in-flight operation finishing on a database/sql
// connection. Go's one-shot t.TempDir removal reports that transient state as
// "directory not empty". Retry only filesystem removal and still fail if the
// directory does not become removable promptly, so a real leaked writer cannot
// be hidden indefinitely.
func serviceTestRoot(t *testing.T) string {
	t.Helper()
	root, err := os.MkdirTemp("", "coder-service-test-")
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
				t.Errorf("remove service test root: %v", err)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	})
	return root
}
