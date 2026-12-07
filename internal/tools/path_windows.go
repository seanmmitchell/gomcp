//go:build windows

package tools

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unsafe"
)

// checkLocalPath refuses what the file tools must not open on Windows: a
// network path (\\server\share\..., //server/share/..., or a drive letter
// mapped to a share), which makes the server connect and authenticate to
// that host, and the device namespaces
// (\\.\..., \\?\..., \??\..., DOS device names such as NUL or COM1), where
// named pipes and devices live: Stat and Open connect to a pipe and can
// block for good. A symlink along the path that leads to such a path is
// refused too. The bash tool is not limited.
func checkLocalPath(path string) error {
	if !localName(path) {
		return notLocal(path)
	}
	return checkLinks(path, path, 0)
}

// localName reports whether Windows reads path as a path on a local drive.
func localName(path string) bool {
	p := strings.ReplaceAll(path, "/", `\`)
	if strings.HasPrefix(p, `\\`) || strings.HasPrefix(p, `\??\`) {
		return false
	}
	// GetFullPathName turns DOS device names (NUL, COM1, CONIN$, ...)
	// into \\.\ paths, as CreateFile would. It does not touch the disk.
	full, err := syscall.FullPath(p)
	if err != nil {
		full = p
	}
	if strings.HasPrefix(full, `\\`) {
		return false
	}
	// A drive letter mapped to a share (net use Z: \\server\share).
	if vol := filepath.VolumeName(full); len(vol) == 2 && getDriveType(vol+`\`) == driveRemote {
		return false
	}
	return true
}

// driveRemote is GetDriveType's DRIVE_REMOTE: a network drive.
const driveRemote = 4

var procGetDriveTypeW = syscall.NewLazyDLL("kernel32.dll").NewProc("GetDriveTypeW")

// getDriveType is GetDriveType, which tells how a drive letter is mapped
// without going to the network (a variable for tests).
var getDriveType = func(root string) uint32 {
	p, err := syscall.UTF16PtrFromString(root)
	if err != nil {
		return 0
	}
	r, _, _ := procGetDriveTypeW.Call(uintptr(unsafe.Pointer(p)))
	return uint32(r)
}

func notLocal(path string) error {
	return fmt.Errorf(`%s is a network (UNC) or device path: the file tools open only local paths such as C:\dir\file; use the bash tool for shares, pipes and devices`, path)
}

// checkLinks follows the symlinks along path, without following any that
// lead off the local drives (Lstat does not follow the link it looks at).
func checkLinks(orig, path string, hops int) error {
	vol := filepath.VolumeName(path)
	if vol == "" {
		return nil // not absolute: callers pass expanded paths
	}
	parts := strings.Split(strings.Trim(path[len(vol):], `\`), `\`)
	cur := vol + `\`
	for i, part := range parts {
		if part == "" {
			continue
		}
		cur = filepath.Join(cur, part)
		st, err := os.Lstat(cur)
		if err != nil {
			return nil // missing: the tool reports it
		}
		if st.Mode()&fs.ModeSymlink == 0 {
			continue
		}
		if hops >= 40 {
			return fmt.Errorf("%s: too many levels of symbolic links", orig)
		}
		t, err := os.Readlink(cur)
		if err != nil {
			return nil
		}
		if !filepath.IsAbs(t) {
			if filepath.VolumeName(t) == "" && t != "" && os.IsPathSeparator(t[0]) {
				t = vol + t // \dir\file: on the link's drive
			} else {
				t = filepath.Join(filepath.Dir(cur), t)
			}
		}
		if !localName(t) {
			return fmt.Errorf("%s leads through the link %s to %s, a network (UNC) or device path: the file tools open only local paths; use the bash tool", orig, cur, t)
		}
		return checkLinks(orig, filepath.Join(append([]string{t}, parts[i+1:]...)...), hops+1)
	}
	return nil
}
