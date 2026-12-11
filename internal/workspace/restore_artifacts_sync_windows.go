//go:build windows

package workspace

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/windows"
)

const (
	// ReOpenFile takes the Win32 generic access constants. x/sys deliberately
	// exposes the expanded file access bits rather than these two legacy masks,
	// while FlushFileBuffers documents its requirement in terms of GENERIC_WRITE.
	windowsGenericRead  = 0x80000000
	windowsGenericWrite = 0x40000000
)

var reopenFile = windows.NewLazySystemDLL("kernel32.dll").NewProc("ReOpenFile")

// syncRestoreArtifactDirectory proves directory-metadata durability on Windows.
// The portable os.Root API opens directories read-only, but FlushFileBuffers
// requires a write-capable handle. ReOpening the same validated handle keeps
// the traversal guarantee of os.Root: no path is reinterpreted, so a corrupted
// restore-artifacts symlink cannot redirect this operation after validation.
func syncRestoreArtifactDirectory(dir *os.File) error {
	err := dir.Sync()
	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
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
		uintptr(windowsGenericRead|windowsGenericWrite),
		uintptr(windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE),
		uintptr(windows.FILE_FLAG_BACKUP_SEMANTICS),
	)
	if windows.Handle(handle) == windows.InvalidHandle {
		return nil, fmt.Errorf("ReOpenFile: %w", callErr)
	}
	file := os.NewFile(handle, dir.Name())
	if file == nil {
		_ = windows.CloseHandle(windows.Handle(handle))
		return nil, errors.New("ReOpenFile returned an invalid handle")
	}
	return file, nil
}
