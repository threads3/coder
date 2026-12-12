//go:build !windows

package t3

import "os"

// POSIX directory handles opened read-only can still be fsynced, so the
// portable handle is sufficient on every non-Windows target supported here.
func syncServiceDirectoryHandle(dir *os.File) error {
	return dir.Sync()
}
