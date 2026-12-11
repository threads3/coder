//go:build windows

package workspace

import (
	"errors"
	"fmt"
	"os"
	"syscall"
)

var reopenFile = syscall.NewLazyDLL("kernel32.dll").NewProc("ReOpenFile")

// syncRestoreArtifactDirectory proves directory-metadata durability on Windows.
// The portable os.Root API opens directories read-only, but FlushFileBuffers
// requires a write-capable handle. ReOpening the same validated handle keeps
// the traversal guarantee of os.Root: no path is reinterpreted, so a corrupted
// restore-artifacts symlink cannot redirect this operation after validation.
func syncRestoreArtifactDirectory(dir *os.File) error {
	err := dir.Sync()
	if !errors.Is(err, syscall.ERROR_ACCESS_DENIED) {
		return err
	}
	writeable, reopenErr := reopenWindowsDirectoryForSync(dir)
	if reopenErr != nil {
		return errors.Join(err, fmt.Errorf("reopen directory for sync: %w", reopenErr))
	}
	defer writeable.Close()
	return writeable.Sync()
}

func reopenWindowsDirectoryForSync(dir *os.File) (*os.File, error) {
	// File.Fd has additional Windows side effects around I/O completion-port
	// association. SyscallConn is the supported way to borrow the live handle;
	// the original file remains open for the whole ReOpenFile call, so the
	// handle cannot be recycled while the kernel object is being re-opened.
	conn, err := dir.SyscallConn()
	if err != nil {
		return nil, fmt.Errorf("borrow directory handle: %w", err)
	}
	var original uintptr
	if err := conn.Control(func(fd uintptr) { original = fd }); err != nil {
		return nil, fmt.Errorf("read directory handle: %w", err)
	}
	handle, _, callErr := reopenFile.Call(
		original,
		uintptr(syscall.GENERIC_READ|syscall.GENERIC_WRITE),
		uintptr(syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE),
		uintptr(syscall.FILE_FLAG_BACKUP_SEMANTICS),
	)
	if syscall.Handle(handle) == syscall.InvalidHandle {
		return nil, fmt.Errorf("ReOpenFile: %w", callErr)
	}
	file := os.NewFile(handle, dir.Name())
	if file == nil {
		_ = syscall.Close(syscall.Handle(handle))
		return nil, errors.New("ReOpenFile returned an invalid handle")
	}
	return file, nil
}
