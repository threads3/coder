//go:build !windows

package t3

import (
	"fmt"
	"os"
)

// enforceServiceDirMode repairs the owner-only mode of the service-owned leaf
// directory on platforms whose permission bits are meaningful. MkdirAll only
// applies 0700 to directories it creates; an operator-created or restored
// directory may already be broader. Clearing group/other access is required
// because SQLite database bytes inherit the process umask while still holding
// transcripts and approvals.
func enforceServiceDirMode(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if info.Mode().Perm()&0o077 == 0 {
		return nil
	}
	if err := os.Chmod(path, 0o700); err != nil {
		return fmt.Errorf("restrict service store directory permissions: %w", err)
	}
	return nil
}
