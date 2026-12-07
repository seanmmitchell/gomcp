package tools

import (
	"os"
	"strings"
	"syscall"
	"unsafe"
)

var procGetFinalPathNameByHandleW = syscall.NewLazyDLL("kernel32.dll").NewProc("GetFinalPathNameByHandleW")

// openedPath returns the path of the open file f as Windows has it
// (GetFinalPathNameByHandle), with the junctions, symlinks, short names
// and drive letters that led to it resolved. It fails for a volume
// without a drive letter.
func openedPath(f *os.File) (string, bool) {
	c, err := f.SyscallConn()
	if err != nil {
		return "", false
	}
	var path string
	if err := c.Control(func(h uintptr) {
		buf := make([]uint16, 512)
		for {
			// 0: FILE_NAME_NORMALIZED, VOLUME_NAME_DOS.
			n, _, _ := procGetFinalPathNameByHandleW.Call(h, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)), 0)
			switch {
			case n == 0:
				return
			case n >= uintptr(len(buf)): // the size it needs
				buf = make([]uint16, n)
				continue
			}
			path = syscall.UTF16ToString(buf[:n])
			return
		}
	}); err != nil || path == "" {
		return "", false
	}
	switch {
	case strings.HasPrefix(path, `\\?\UNC\`):
		path = `\\` + path[len(`\\?\UNC\`):]
	case strings.HasPrefix(path, `\\?\`):
		path = path[len(`\\?\`):]
	}
	return path, true
}
