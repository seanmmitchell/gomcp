//go:build windows

package tools

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf16"
	"unsafe"
)

// checkLocalPath refuses what the file tools must not open on Windows: a
// network path (\\server\share\..., //server/share/..., or a drive letter
// mapped to a share), which makes the server connect and authenticate to
// that host, and the device namespaces
// (\\.\..., \\?\..., \??\..., DOS device names such as NUL or COM1), where
// named pipes and devices live: Stat and Open connect to a pipe and can
// block for good. A symlink or junction along the path that leads to such
// a path (a junction can lead to \??\pipe\) is refused too. The bash tool
// is not limited: the refusal points to it where it is enabled (bashHint).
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
	return bashHint(fmt.Errorf(`%s is a network (UNC) or device path: the file tools open only local paths such as C:\dir\file`, path),
		"use the bash tool for shares, pipes and devices")
}

// checkLinks follows the symlinks and junctions along path, without
// following any that lead off the local drives (Lstat does not follow the
// link it looks at). A path it cannot check all the way is refused: Windows
// goes through a link that this user may not look at.
//
// Windows cleans up the last name of a path it opens: it cuts trailing
// spaces and dots, and makes a DOS device name such as NUL a device. It
// does that once, for the whole path, and takes the names before the last
// as they are, so a junction may be named "j " or "NUL". checkLinks does
// the same: it cleans up the path as given (hops 0) as Windows would, then
// looks at each part of it by a \\?\ path, which Windows takes as it is. A
// link's target is an NT path, which Windows takes as it is too.
func checkLinks(orig, path string, hops int) error {
	if hops == 0 {
		if full, err := syscall.FullPath(path); err == nil {
			path = full
		}
	}
	vol := volumeName(path)
	if vol == "" {
		return nil // not absolute: callers pass expanded paths
	}
	parts := strings.Split(strings.Trim(path[len(vol):], `\`), `\`)
	cur := vol
	for i, part := range parts {
		if part == "" {
			continue
		}
		cur += `\` + part
		st, err := os.Lstat(literal(cur))
		switch {
		case errors.Is(err, fs.ErrNotExist) || errors.Is(err, errorInvalidName):
			return nil // missing, or no file's name: the tool reports it
		case err != nil:
			return bashHint(fmt.Errorf("%s: cannot check %s for links (%s), and the file tools open no path that could lead to a network (UNC) or device path", orig, cur, errText(err)), "use the bash tool")
		case st.Mode()&(fs.ModeSymlink|fs.ModeIrregular) == 0:
			continue
		case hops >= 40:
			return fmt.Errorf("%s: too many levels of symbolic links", orig)
		}
		t, local, err := reparseTarget(cur)
		switch {
		case err != nil:
			return bashHint(fmt.Errorf("%s: cannot read the link %s (%s), and the file tools open no path that could lead to a network (UNC) or device path", orig, cur, errText(err)), "use the bash tool")
		case t == "":
			continue // leads to no other name
		case !local:
			return bashHint(fmt.Errorf("%s leads through the link %s to %s, a network (UNC) or device path: the file tools open only local paths", orig, cur, t), "use the bash tool")
		}
		return checkLinks(orig, strings.TrimRight(t, `\`)+`\`+strings.Join(parts[i+1:], `\`), hops+1)
	}
	return nil
}

// literal returns path, a full path, as a \\?\ path, which Windows takes
// as it is: no names cleaned up (see checkLinks), and no MAX_PATH limit.
func literal(path string) string {
	if len(filepath.VolumeName(path)) == 2 {
		return `\\?\` + path
	}
	return path // \\?\Volume{...}\...
}

// errorInvalidName is ERROR_INVALID_NAME: a path no file can have.
const errorInvalidName = syscall.Errno(123)

// volumeName is filepath.VolumeName, which also takes a volume by its GUID
// path (\\?\Volume{...}), where a volume mounted in a folder leads.
func volumeName(path string) string {
	if len(path) > 11 && strings.EqualFold(path[:11], `\\?\Volume{`) {
		if i := strings.IndexByte(path, '}'); i > 0 {
			return path[:i+1]
		}
	}
	return filepath.VolumeName(path)
}

// Reparse tags and flags (winnt.h).
const (
	ioReparseTagMountPoint = 0xA0000003 // a junction, or a volume mounted in a folder
	reparseNameSurrogate   = 0x20000000 // the tag leads to another name
	symlinkFlagRelative    = 1
)

// reparseTarget returns where the reparse point at path leads, as Windows
// follows it, and whether that is on a local drive or volume. It returns
// "" for one that leads to no other name, such as a file a cloud or
// deduplication filter keeps. A symlink or junction holds an NT path,
// unless it is a relative symlink: \??\C:\dir is a local path, but
// \??\pipe\, \Device\NamedPipe\ or \GLOBAL??\pipe\ lead to named pipes.
func reparseTarget(path string) (target string, local bool, err error) {
	tag, sub, relative, err := readReparse(path)
	if err != nil {
		return "", false, err
	}
	return linkDest(path, tag, sub, relative)
}

// linkDest is reparseTarget for the reparse point at path, of tag, that
// holds the target sub (relative: see readReparse).
func linkDest(path string, tag uint32, sub string, relative bool) (target string, local bool, err error) {
	switch {
	case tag&reparseNameSurrogate == 0:
		return "", false, nil
	case tag != syscall.IO_REPARSE_TAG_SYMLINK && tag != ioReparseTagMountPoint:
		return "", false, fmt.Errorf("a reparse point of tag %#x, which the file tools do not follow", tag)
	case relative:
		// On the link's volume: from its directory, or from the volume's
		// root for \dir\file. (filepath takes no \\?\Volume{...} root.)
		vol := volumeName(path)
		dir := filepath.Dir(path[len(vol):])
		if sub != "" && os.IsPathSeparator(sub[0]) {
			dir = ""
		}
		target = vol + filepath.Join(`\`, dir, sub)
		return target, strings.HasPrefix(vol, `\\?\`) || localName(target), nil
	}
	rest, nt := strings.CutPrefix(sub, `\??\`)
	switch {
	case nt && len(rest) >= 2 && rest[1] == ':':
		return rest, localName(rest), nil
	case nt && len(rest) > 7 && strings.EqualFold(rest[:7], "Volume{"):
		return `\\?\` + rest, true, nil // a volume mounted in a folder
	case nt && len(rest) > 4 && strings.EqualFold(rest[:4], `UNC\`):
		return `\\` + rest[4:], false, nil
	}
	return sub, false, nil
}

// readReparse reads the reparse point at path: its tag and, for a symlink
// or a junction, its target as stored (relative: a path relative to the
// link's directory).
func readReparse(path string) (tag uint32, target string, relative bool, err error) {
	p, err := syscall.UTF16PtrFromString(literal(path))
	if err != nil {
		return 0, "", false, err
	}
	h, err := syscall.CreateFile(p, 0, syscall.FILE_SHARE_READ|syscall.FILE_SHARE_WRITE|syscall.FILE_SHARE_DELETE, nil,
		syscall.OPEN_EXISTING, syscall.FILE_FLAG_OPEN_REPARSE_POINT|syscall.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return 0, "", false, err
	}
	defer syscall.CloseHandle(h)
	buf := make([]byte, syscall.MAXIMUM_REPARSE_DATA_BUFFER_SIZE)
	var n uint32
	if err := syscall.DeviceIoControl(h, syscall.FSCTL_GET_REPARSE_POINT, nil, 0, &buf[0], uint32(len(buf)), &n, nil); err != nil {
		return 0, "", false, err
	}
	return parseReparse(buf[:n])
}

// parseReparse reads b, a REPARSE_DATA_BUFFER (see readReparse).
func parseReparse(b []byte) (tag uint32, target string, relative bool, err error) {
	bad := errors.New("malformed reparse data")
	if len(b) < 8 {
		return 0, "", false, bad
	}
	tag = binary.LittleEndian.Uint32(b)
	names := 16 // where a junction's names start
	switch tag {
	case syscall.IO_REPARSE_TAG_SYMLINK:
		names = 20 // after its flags
		if len(b) < names {
			return 0, "", false, bad
		}
		relative = binary.LittleEndian.Uint32(b[16:])&symlinkFlagRelative != 0
	case ioReparseTagMountPoint:
		if len(b) < names {
			return 0, "", false, bad
		}
	default:
		return tag, "", false, nil
	}
	off, size := names+int(binary.LittleEndian.Uint16(b[8:])), int(binary.LittleEndian.Uint16(b[10:]))
	if off+size > len(b) || size%2 != 0 {
		return 0, "", false, bad
	}
	u := make([]uint16, size/2)
	for i := range u {
		u[i] = binary.LittleEndian.Uint16(b[off+2*i:])
	}
	return tag, string(utf16.Decode(u)), relative, nil
}

// filterReparse reports whether err, from opening the directory or file at
// path in an os.Root, is Windows refusing one that a file system filter
// presents from elsewhere: an os.Root opens without following any reparse
// (OBJ_DONT_REPARSE), and fails with ELOOP where a filter redirects the
// open, as for the parts of AppData that a packaged (MSIX) app sees in its
// own folder. If path is a plain directory or file, no symlink or junction,
// the walk and write_file open it by path instead, as read_file opens a
// file: after checkLocalPath, and checked once open (checkOpen). That open
// does follow a link that took its place in between.
func filterReparse(err error, path string) bool {
	if !errors.Is(err, syscall.ELOOP) {
		return false
	}
	st, err := os.Lstat(path)
	return err == nil && st.Mode()&(fs.ModeSymlink|fs.ModeIrregular) == 0 && checkLocalPath(path) == nil
}
