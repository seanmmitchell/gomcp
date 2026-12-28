package tools

import (
	"bytes"
	"os"
	"syscall"
	"unsafe"
)

// FreeBSD sys/sys/user.h fixes KINFO_FILE_SIZE and places kf_path
// (PATH_MAX bytes) last. F_KINFO requires the caller to set kf_structsize.
func openedPath(f *os.File) (string, bool) {
	const fKinfo = 22 // sys/sys/fcntl.h
	const size = 1392
	var info struct {
		Size int32
		_    [size - 4 - 1024]byte
		Path [1024]byte
	}
	info.Size = size
	c, err := f.SyscallConn()
	if err != nil {
		return "", false
	}
	var errno syscall.Errno
	if err := c.Control(func(fd uintptr) {
		_, _, errno = syscall.Syscall(syscall.SYS_FCNTL, fd, fKinfo, uintptr(unsafe.Pointer(&info)))
	}); err != nil || errno != 0 || info.Size != size {
		return "", false
	}
	n := bytes.IndexByte(info.Path[:], 0)
	if n <= 0 {
		return "", false
	}
	return string(info.Path[:n]), true
}
