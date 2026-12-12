//go:build windows

package main

import (
	"errors"
	"os"
)

// replaceMigrationPackageFile is best-effort on Windows because Go's Rename
// refuses to replace an existing file there. Removing first is not atomic, but
// the package is immutable and import is retryable; POSIX production workers
// still receive the atomic rename contract.
func replaceMigrationPackageFile(root *os.Root, oldname, newname string) error {
	if err := root.Remove(newname); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return root.Rename(oldname, newname)
}
