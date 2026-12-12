//go:build windows

package t3

// enforceServiceDirMode is a no-op on Windows: Go's portable permission bits
// do not represent NTFS ACLs, so rejecting or rewriting them would either make
// the backend unusable or provide a false security signal. The fixed path is
// still kept below the protected sessions subtree for the shell policy model.
func enforceServiceDirMode(string) error { return nil }
