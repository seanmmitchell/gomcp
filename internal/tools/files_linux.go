package tools

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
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
	c, err := f.SyscallConn()
	if err != nil {
		return false
	}
	var s syscall.Statfs_t
	err = errors.ErrUnsupported
	if cerr := c.Control(func(fd uintptr) { err = syscall.Fstatfs(int(fd), &s) }); cerr != nil {
		return false
	}
	return err == nil && pseudoMagic[uint32(s.Type)]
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
