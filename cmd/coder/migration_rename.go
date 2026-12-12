package main

import "os"

// replaceMigrationPackageFile uses os.Root's same-directory rename replacement.
// Go's Windows root implementation uses the kernel replace-if-existing rename
// information operation rather than requiring a user-space remove first; do not
// reintroduce a remove+rename fallback here. Migration workspace metadata and
// audit merging rely on there being no crash window in which neither the old
// nor the replacement record exists.
func replaceMigrationPackageFile(root *os.Root, oldname, newname string) error {
	return root.Rename(oldname, newname)
}
