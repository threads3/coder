//go:build !windows

package main

import "os"

// replaceMigrationPackageFile uses the platform's atomic same-directory rename
// replacement. Migration audit merging relies on there being no crash window in
// which neither the old nor the replacement history exists.
func replaceMigrationPackageFile(root *os.Root, oldname, newname string) error {
	return root.Rename(oldname, newname)
}
