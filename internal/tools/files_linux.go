package tools

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// pseudoMagic are the magic numbers of file systems whose files are kernel
// interfaces, not stored content: a write acts at once, and there is no
// old content to keep or put back.
var pseudoMagic = map[uint32]bool{
	0x9fa0:     true, // proc
	0x62656572: true, // sysfs
	0x74726163: true, // tracefs
	0x64626720: true, // debugfs
	0x27e0eb:   true, // cgroup
	0x63677270: true, // cgroup2
	0x73636673: true, // securityfs
	0x62656570: true, // configfs
	0xde5e81e4: true, // efivarfs
	0x6165676c: true, // pstore
	0xf97cff8c: true, // selinuxfs
	0x43415d53: true, // smackfs
	0x42494e4d: true, // binfmt_misc
	0xcafe4a11: true, // bpf
	0x65735543: true, // fusectl
	0x07655821: true, // resctrl
	0x6e667364: true, // nfsd
	0x67596969: true, // rpc_pipefs
	0x19800202: true, // mqueue
}

// pseudoPath reports whether path is on a pseudo file system, before it
// is opened (isPseudo checks the open file).
func pseudoPath(path string) bool {
	var s syscall.Statfs_t
	return syscall.Statfs(path, &s) == nil && pseudoMagic[uint32(s.Type)]
}

// isPseudo reports whether the open file f is on a pseudo file system.
func isPseudo(f *os.File) bool {
	var s syscall.Statfs_t
	return statfs("", f, &s) == nil && pseudoMagic[uint32(s.Type)]
}

// isFuse reports whether the open file f, or path if f is nil, is on a
// FUSE file system.
func isFuse(path string, f *os.File) bool {
	var s syscall.Statfs_t
	return statfs(path, f, &s) == nil && uint32(s.Type) == 0x65735546
}

// statfs is statfs(2) of the open file f, or of path if f is nil.
func statfs(path string, f *os.File, s *syscall.Statfs_t) error {
	if f == nil {
		return syscall.Statfs(path, s)
	}
	c, err := f.SyscallConn()
	if err != nil {
		return err
	}
	err = errors.ErrUnsupported
	if cerr := c.Control(func(fd uintptr) { err = syscall.Fstatfs(int(fd), s) }); cerr != nil {
		return cerr
	}
	return err
}

// mayTrunc reports whether truncWrite may write the file path leads to
// with O_TRUNC: whether it is on FUSE (openTrunc checks the file again).
func mayTrunc(path string, _ privateState) bool {
	return onFuse(path, nil)
}

// openTrunc opens the file was that path leads to with O_WRONLY|O_TRUNC,
// for truncWrite, if it is on FUSE, after giving it a requested mode
// (truncMode). O_TRUNC acts as the file opens, so the file is checked
// first through an O_PATH descriptor, which does not open it, and then
// that descriptor is opened (/proc/self/fd/N), as openPseudo does: path
// itself could lead elsewhere by then.
func openTrunc(ctx context.Context, path string, was fs.FileInfo, opts writeOpts) (*os.File, error) {
	o, err := os.OpenFile(path, oPath, 0)
	if err != nil {
		return nil, pathErr(err)
	}
	defer o.Close()
	if !onFuse(path, o) {
		return nil, errNoTrunc
	}
	st, err := o.Stat()
	switch {
	case err != nil:
		return nil, pathErr(err)
	case !os.SameFile(was, st):
		return nil, movedErr(path)
	}
	if err := opts.private.checkOpen(o); err != nil {
		return nil, err
	}
	name := "/proc/self/fd/" + strconv.Itoa(int(o.Fd()))
	if err := truncMode(path, name, st, opts); err != nil {
		return nil, err
	}
	f, _, err := openRegularCtx(ctx, name, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return nil, fmt.Errorf("write %s: %w", path, err)
	}
	return f, nil
}

// mayFollow refuses to follow the symlink p (st) where the kernel's
// fs.protected_symlinks would: a link in a sticky, world-writable directory
// such as /tmp, owned neither by this user nor by the directory's owner.
// writeTarget asks before it reads a link: the kernel's own check
// (kernelFollows) cannot refuse a dangling link that is gone again by
// then, and the file it pointed to would be created all the same. A link's
// owner cannot change, and in a sticky directory no one else may replace
// it, so the answer holds until the write.
func mayFollow(p string, st fs.FileInfo) error {
	l, ok := st.Sys().(*syscall.Stat_t)
	if !ok || l.Uid == uint32(os.Geteuid()) {
		return nil
	}
	dir, err := os.Stat(filepath.Dir(p))
	if err != nil {
		return pathErr(err)
	}
	const open = fs.ModeSticky | 0o002
	if d, ok := dir.Sys().(*syscall.Stat_t); !ok || dir.Mode()&open != open || d.Uid == l.Uid || !protectedSymlinks() {
		return nil
	}
	return fmt.Errorf("%s: %w (fs.protected_symlinks: no one, root included, follows a symlink another user owns in a sticky directory such as /tmp)", p, syscall.EACCES)
}

// protectedSymlinks reports whether fs.protected_symlinks is on, as it is
// by default; one that cannot be read is taken to be.
func protectedSymlinks() bool {
	b, err := os.ReadFile("/proc/sys/fs/protected_symlinks")
	return err != nil || strings.TrimSpace(string(b)) != "0"
}
