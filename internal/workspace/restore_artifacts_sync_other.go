//go:build !windows

package workspace

import "os"

// POSIX directory handles opened read-only can still be fsynced, so the
// portable handle is sufficient on every non-Windows target supported here.
func syncRestoreArtifactDirectory(dir *os.File) error {
	return dir.Sync()
}
