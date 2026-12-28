package audit

import (
	"errors"
	"os"

	"golang.org/x/sys/windows"
)

// Observers must share deletion so the worker can remove a completed call's
// lock file while another process is still checking it.
func openActivityProbe(path string) (windows.Handle, error) {
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return windows.InvalidHandle, err
	}
	return windows.CreateFile(name, windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
}

// Lstat and DirEntry.Info defer looking up a Windows file ID until SameFile,
// when the path may already refer to a replacement. Capture it by handle.
func activityFileInfo(path string) (os.FileInfo, error) {
	handle, err := openActivityProbe(path)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(handle), path)
	defer f.Close()
	return f.Stat()
}

func activityFileLocked(path string) bool {
	handle, err := openActivityProbe(path)
	if err != nil {
		return false
	}
	defer windows.CloseHandle(handle)
	var offset windows.Overlapped
	err = windows.LockFileEx(handle, windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, &offset)
	if err == nil {
		windows.UnlockFileEx(handle, 0, 1, 0, &offset)
	}
	return errors.Is(err, windows.ERROR_LOCK_VIOLATION)
}
